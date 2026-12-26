package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func cookieMap(raw string) map[string]string {
	out := map[string]string{}
	req := &http.Request{Header: http.Header{"Cookie": {raw}}}
	for _, c := range req.Cookies() {
		out[c.Name] = c.Value
	}
	return out
}

// TestStripInternalCookies verifies ShinyHub's own auth/session/sticky cookies
// are removed from the request before it is forwarded to the (developer-
// controlled) app backend, while unrelated app cookies pass through.
func TestStripInternalCookies(t *testing.T) {
	req := httptest.NewRequest("GET", "/app/demo/", nil)
	req.Header.Set("Cookie", "shiny_session=THE_JWT; csrf_token=abc; shiny_oauth_state=xyz; shinyhub_rep_demo=2; shinyhub_switch_demo=auto; theme=dark; sid=keepme")

	stripInternalCookies(req)

	got := cookieMap(req.Header.Get("Cookie"))
	for _, internal := range []string{"shiny_session", "csrf_token", "shiny_oauth_state", "shinyhub_rep_demo", "shinyhub_switch_demo"} {
		if _, present := got[internal]; present {
			t.Errorf("internal cookie %q must be stripped before forwarding, got %v", internal, got)
		}
	}
	if got["theme"] != "dark" || got["sid"] != "keepme" {
		t.Errorf("non-ShinyHub cookies must be preserved, got %v", got)
	}
}

// TestStripInternalCookies_StripsClientIDCookie verifies the per-app elastic
// client-id cookie (shinyhub_cid_<slug>) is stripped before the request reaches
// the app backend, so a backend cannot harvest another visitor's cid value and
// later pin that visitor to a worker it controls.
func TestStripInternalCookies_StripsClientIDCookie(t *testing.T) {
	req := httptest.NewRequest("GET", "/app/demo/", nil)
	req.Header.Set("Cookie", clientCookiePrefix+"demo=abcdef0123456789abcdef0123456789.deadbeefdeadbeef; theme=dark")

	stripInternalCookies(req)

	got := cookieMap(req.Header.Get("Cookie"))
	if _, present := got[clientCookiePrefix+"demo"]; present {
		t.Errorf("client-id cookie must be stripped before forwarding, got %v", got)
	}
	if got["theme"] != "dark" {
		t.Errorf("non-ShinyHub app cookie must be preserved, got %v", got)
	}
}

// TestFilterReservedSetCookies_StripsBackendReservedCookies verifies that a
// backend response cannot set any cookie in ShinyHub's reserved namespaces
// (session/CSRF/oauth-state, sticky-routing, or the elastic client-id cookie).
// Without this a compromised app backend could emit
// Set-Cookie: shinyhub_cid_<slug>=<victim's value> to hijack another visitor's
// dedicated worker. Legitimate app cookies must pass through untouched.
func TestFilterReservedSetCookies_StripsBackendReservedCookies(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Add("Set-Cookie", clientCookiePrefix+"demo=VICTIMVALUE.deadbeefdeadbeef; Path=/app/demo/")
	resp.Header.Add("Set-Cookie", cookiePrefix+"demo=9; Path=/app/demo/")
	resp.Header.Add("Set-Cookie", versionSwitchCookiePrefix+"demo=1; Path=/app/demo/")
	resp.Header.Add("Set-Cookie", "shiny_session=FORGED_JWT; Path=/")
	// A cookie without a name comes back as its bare value, so these read as
	// the reserved cookies too.
	resp.Header.Add("Set-Cookie", "=shiny_session=FORGED_JWT; Path=/")
	resp.Header.Add("Set-Cookie", " = shiny_session=FORGED_JWT; Path=/")
	resp.Header.Add("Set-Cookie", "shiny_session; Path=/; Max-Age=60")
	resp.Header.Add("Set-Cookie", "app_pref=blue; Path=/") // legitimate app cookie
	resp.Header.Add("Set-Cookie", "=nameless=app; Path=/") // legitimate nameless cookie

	if err := filterReservedSetCookies(resp); err != nil {
		t.Fatalf("filterReservedSetCookies: %v", err)
	}

	got := resp.Header["Set-Cookie"]
	if len(got) != 2 || !strings.HasPrefix(got[0], "app_pref=") || !strings.HasPrefix(got[1], "=nameless=") {
		t.Errorf("reserved backend Set-Cookie headers must be stripped, kept: %v", got)
	}
}

// TestStripInternalCookies_AllInternalRemovesHeader verifies the Cookie header
// is removed entirely when nothing remains after stripping.
func TestStripInternalCookies_AllInternalRemovesHeader(t *testing.T) {
	req := httptest.NewRequest("GET", "/app/demo/", nil)
	req.Header.Set("Cookie", "shiny_session=j; shinyhub_rep_demo=0")
	stripInternalCookies(req)
	if v := req.Header.Get("Cookie"); v != "" {
		t.Errorf("Cookie header should be removed when only internal cookies were present, got %q", v)
	}
}

// TestClientID_BoundToUser verifies the elastic client-id cookie is bound to the
// authenticated user: a cid signed for user A is accepted for A but rejected for
// user B (who gets a fresh id). This is what stops a shared/kiosk browser from
// routing a subsequently logged-in user to the previous user's dedicated worker
// - and, unlike a logout-time cookie clear, it works even though the cid cookie
// is path-scoped to /app/<slug>/ (so it is never sent to /api/auth/logout).
func TestClientID_BoundToUser(t *testing.T) {
	p := New()
	key := []byte("test-secret-key-for-client-id")
	p.SetStickySecret(key)
	const slug = "myapp"
	const id = "aabbccddeeff00112233445566778899"

	reqAs := func(uid int64) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/app/"+slug+"/", nil)
		r = r.WithContext(auth.WithUser(r.Context(), &auth.ContextUser{ID: uid, Username: "u", Role: "developer"}))
		return r
	}

	// Sign a cid the way setClientCookie would for user A, then present it.
	signedForA := signClientValue(key, slug, "1", id)

	rA := reqAs(1)
	rA.AddCookie(&http.Cookie{Name: clientCookiePrefix + slug, Value: signedForA})
	if got, isNew := p.clientID(rA, slug); isNew || got != id {
		t.Errorf("user A must keep their own cid: got=%q isNew=%v", got, isNew)
	}

	rB := reqAs(2)
	rB.AddCookie(&http.Cookie{Name: clientCookiePrefix + slug, Value: signedForA})
	if got, isNew := p.clientID(rB, slug); !isNew || got == id {
		t.Errorf("user B must NOT inherit user A's cid: got=%q isNew=%v", got, isNew)
	}
}

// TestStickyCookieAlreadyPins verifies the predicate the elastic route uses to
// skip re-signing and re-Set-Cookie'ing the sticky cookie on every request: it
// is true only when the request already carries a valid cookie pinning exactly
// this (slot, deployment).
func TestStickyCookieAlreadyPins(t *testing.T) {
	p := New()
	key := []byte("sticky-secret-key-0000000000000000")
	p.SetStickySecret(key)
	const slug = "app"
	withCookie := func(idx int, dep int64) *http.Request {
		r := httptest.NewRequest("GET", "/app/"+slug+"/", nil)
		r.AddCookie(&http.Cookie{Name: cookiePrefix + slug, Value: signStickyValue(key, slug, idx, dep)})
		return r
	}
	if !p.stickyCookieAlreadyPins(withCookie(2, 7), slug, 2, 7) {
		t.Error("a cookie pinning the same (slot, deployment) must be recognized as already pinned")
	}
	if p.stickyCookieAlreadyPins(withCookie(2, 7), slug, 3, 7) {
		t.Error("a different slot must not be treated as already pinned")
	}
	if p.stickyCookieAlreadyPins(withCookie(2, 7), slug, 2, 8) {
		t.Error("a different deployment must not be treated as already pinned")
	}
	if p.stickyCookieAlreadyPins(httptest.NewRequest("GET", "/app/"+slug+"/", nil), slug, 2, 7) {
		t.Error("an absent cookie must not be treated as already pinned")
	}
}

// TestApplyForwardingHeaders_UntrustedPeerOverwrites verifies a direct (untrusted)
// client cannot spoof the forwarding headers the app backend sees: client-supplied
// values are discarded and replaced with the proxy's own trusted view.
func TestApplyForwardingHeaders_UntrustedPeerOverwrites(t *testing.T) {
	req := httptest.NewRequest("GET", "/app/demo/", nil)
	req.Host = "shiny.example.com"
	req.RemoteAddr = "198.51.100.7:5000"
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Real-IP", "10.0.0.1")
	req.Header.Set("X-Forwarded-For", "10.0.0.1")
	req.Header.Set("Forwarded", `for="10.0.0.1";host=evil.example.com;proto=https`)

	applyForwardingHeaders(req, "http", "198.51.100.7", false)

	if h := req.Header.Get("X-Forwarded-Host"); h != "shiny.example.com" {
		t.Errorf("X-Forwarded-Host = %q, want the proxy's host (spoof must be overwritten)", h)
	}
	if p := req.Header.Get("X-Forwarded-Proto"); p != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want http (spoof must be overwritten)", p)
	}
	if ip := req.Header.Get("X-Real-IP"); ip != "198.51.100.7" {
		t.Errorf("X-Real-IP = %q, want the real peer IP", ip)
	}
	if xff := req.Header.Get("X-Forwarded-For"); strings.Contains(xff, "10.0.0.1") {
		t.Errorf("spoofed X-Forwarded-For must be cleared, got %q", xff)
	}
	if f := req.Header.Get("Forwarded"); strings.Contains(f, "evil.example.com") {
		t.Errorf("spoofed Forwarded must be overwritten, got %q", f)
	}
}

// An underscore spelling reaches a CGI-style app server as the same variable as
// the real header. No proxy sends one on purpose, so even a trusted edge that
// merely relays it does not make it trustworthy.
func TestApplyForwardingHeaders_UnderscoreSpellingsDropped(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		req := httptest.NewRequest("GET", "/app/demo/", nil)
		for _, k := range []string{"X_Forwarded_For", "X_Forwarded_Host", "X-Forwarded_Proto", "x_real_ip"} {
			req.Header.Set(k, "forged")
		}
		req.Header.Set("X-Forwarded-Proto", "https")
		applyForwardingHeaders(req, "http", "198.51.100.7", trusted)
		for k, v := range req.Header {
			if strings.Contains(k, "_") {
				t.Errorf("trusted=%v: %q = %q survived", trusted, k, v)
			}
		}
		want := map[bool]string{false: "http", true: "https"}[trusted]
		if got := req.Header.Get("X-Forwarded-Proto"); got != want {
			t.Errorf("trusted=%v: X-Forwarded-Proto = %q, want %q", trusted, got, want)
		}
	}
}

func TestStickyCookie_SignRoundTrips(t *testing.T) {
	key := []byte("sticky-test-key-0123456789abcdef")
	v := signStickyValue(key, "demo", 3, 42)
	if v == "3" {
		t.Fatalf("signed value should not be a bare index, got %q", v)
	}
	idx, depID, ok := verifyStickyValue(key, "demo", v)
	if !ok || idx != 3 || depID != 42 {
		t.Errorf("round-trip = (%d,%d,%v), want (3,42,true)", idx, depID, ok)
	}
}

// TestStickyCookie_RejectsForgery verifies a client cannot forge a sticky cookie
// to pin itself to a replica (and bypass the per-replica session cap): a bare
// integer, an old 2-part format, a wrong signature, and a valid cookie replayed
// for another app are all rejected.
func TestStickyCookie_RejectsForgery(t *testing.T) {
	key := []byte("sticky-test-key-0123456789abcdef")
	if _, _, ok := verifyStickyValue(key, "demo", "0"); ok {
		t.Error("bare integer (unsigned) sticky value must be rejected when signing is enabled")
	}
	// Old 2-part format "<idx>.<hmac>" is stale — must not verify.
	if _, _, ok := verifyStickyValue(key, "demo", "0.deadbeefdeadbeef"); ok {
		t.Error("old 2-part cookie must be rejected (stale format)")
	}
	// 3-part format with tampered signature must be rejected.
	if _, _, ok := verifyStickyValue(key, "demo", "0.0.deadbeefdeadbeef"); ok {
		t.Error("forged 3-part signature must be rejected")
	}
	v := signStickyValue(key, "demo", 0, 0)
	if _, _, ok := verifyStickyValue(key, "other", v); ok {
		t.Error("a cookie signed for one app must not verify for another (slug binding)")
	}
}

// TestServeHTTP_UntrustedClientSanitized is the end-to-end check that a direct
// (untrusted) client cannot spoof forwarding headers to the backend and that
// ShinyHub's session cookie never reaches the backend, exercised through the
// real ServeHTTP/Director path rather than the helpers in isolation.
func TestServeHTTP_UntrustedClientSanitized(t *testing.T) {
	var gotFwdHost, gotRealIP, gotCookie string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFwdHost = r.Header.Get("X-Forwarded-Host")
		gotRealIP = r.Header.Get("X-Real-IP")
		gotCookie = r.Header.Get("Cookie")
	}))
	defer backend.Close()

	p := New()
	if err := p.Register("app", backend.URL); err != nil {
		t.Fatal(err)
	}
	// No trusted proxies configured: the client is a direct, untrusted peer.

	req := httptest.NewRequest("GET", "/app/app/", nil)
	req.RemoteAddr = "203.0.113.7:40000"
	req.Host = "shiny.example.com"
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	req.Header.Set("X-Real-IP", "192.0.2.99")
	req.Header.Set("Cookie", "shiny_session=THE_JWT; theme=dark")
	p.ServeHTTP(httptest.NewRecorder(), req)

	if gotFwdHost != "shiny.example.com" {
		t.Errorf("backend X-Forwarded-Host = %q, want shiny.example.com (spoof must be overwritten)", gotFwdHost)
	}
	if gotRealIP != "203.0.113.7" {
		t.Errorf("backend X-Real-IP = %q, want the real peer 203.0.113.7", gotRealIP)
	}
	if strings.Contains(gotCookie, "shiny_session") || strings.Contains(gotCookie, "THE_JWT") {
		t.Errorf("session cookie leaked to backend: %q", gotCookie)
	}
	if !strings.Contains(gotCookie, "theme=dark") {
		t.Errorf("non-ShinyHub cookie should be forwarded, got %q", gotCookie)
	}
}

// TestApplyForwardingHeaders_TrustedPeerPreserves verifies that when ShinyHub
// sits behind a trusted edge proxy (nginx/Caddy), the forwarding headers that
// proxy set are preserved (the edge proxy keeps authority).
func TestApplyForwardingHeaders_TrustedPeerPreserves(t *testing.T) {
	req := httptest.NewRequest("GET", "/app/demo/", nil)
	req.Host = "internal"
	req.RemoteAddr = "127.0.0.1:9000"
	req.Header.Set("X-Forwarded-Host", "shiny.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Real-IP", "203.0.113.9")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")

	applyForwardingHeaders(req, "http", "127.0.0.1", true)

	if h := req.Header.Get("X-Forwarded-Host"); h != "shiny.example.com" {
		t.Errorf("trusted edge proxy's X-Forwarded-Host must be preserved, got %q", h)
	}
	if p := req.Header.Get("X-Forwarded-Proto"); p != "https" {
		t.Errorf("trusted edge proxy's X-Forwarded-Proto must be preserved, got %q", p)
	}
	if ip := req.Header.Get("X-Real-IP"); ip != "203.0.113.9" {
		t.Errorf("trusted edge proxy's X-Real-IP must be preserved, got %q", ip)
	}
}

func TestNewBackendTransport_HasResponseHeaderTimeout(t *testing.T) {
	tr := newBackendTransport()
	if tr.ResponseHeaderTimeout <= 0 {
		t.Errorf("ResponseHeaderTimeout = %v, want > 0 (a hung app must not block the forwarding goroutine forever)", tr.ResponseHeaderTimeout)
	}
	// A single app is one host that may carry many concurrent Shiny sessions;
	// the net/http default of 2 idle conns per host causes connection churn.
	if tr.MaxIdleConnsPerHost <= 2 {
		t.Errorf("MaxIdleConnsPerHost = %d, want > 2", tr.MaxIdleConnsPerHost)
	}
	// Must be a distinct instance so we never mutate the process-wide default.
	if tr == http.DefaultTransport {
		t.Error("newBackendTransport returned the shared http.DefaultTransport; must be a clone")
	}
}

func TestForwardLogoutCookiesReservedInBothDirections(t *testing.T) {
	for _, name := range []string{auth.ForwardAuthSignedOutCookie, auth.SecureForwardAuthSignedOutCookie, auth.ForwardAuthSessionCookie, auth.SecureForwardAuthSessionCookie, auth.LogoutHandoffCookie, auth.SecureLogoutHandoffCookie, "shiny_launch_0123456789abcdef", "__Host-shiny_launch_0123456789abcdef"} {
		request := httptest.NewRequest("GET", "http://example.com/", nil)
		request.AddCookie(&http.Cookie{Name: name, Value: "private"})
		stripInternalCookies(request)
		if request.Header.Get("Cookie") != "" {
			t.Fatalf("forwarded %s to backend", name)
		}
		response := &http.Response{Header: http.Header{}}
		response.Header.Add("Set-Cookie", name+"=forged; Path=/")
		if err := filterReservedSetCookies(response); err != nil {
			t.Fatal(err)
		}
		if len(response.Header.Values("Set-Cookie")) != 0 {
			t.Fatalf("backend controls %s", name)
		}
	}
}

func TestForwardFamilyPreservesProxiedAssetCache(t *testing.T) {
	store := dbtest.New(t)
	if err := store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: "unused", Role: "viewer"}); err != nil {
		t.Fatal(err)
	}
	user, err := store.GetUserByUsername("alice")
	if err != nil {
		t.Fatal(err)
	}
	tracking, _, err := auth.IssueForwardAuthSession(user.ContextUser(), "secret", time.Now().Add(-time.Hour), 12*time.Hour, "asset-family")
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Remote-User") != "" {
			t.Error("internal credentials reached backend")
		}
		w.Header().Set("Cache-Control", "public, max-age=600")
		_, _ = w.Write([]byte("asset"))
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	reverse := httputil.NewSingleHostReverseProxy(target)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth.UserFromContext(r.Context()) == nil || auth.TokenInfoFromContext(r.Context()) == nil {
			t.Fatal("missing forwarded principal")
		}
		stripInternalCookies(r)
		reverse.ServeHTTP(w, r)
	})
	_, trusted, _ := net.ParseCIDR("127.0.0.0/8")
	h := auth.ForwardAuthMiddleware(store, auth.ForwardAuthConfig{Enabled: true, UserHeader: "Remote-User", SessionSecret: "secret", SessionMaxAge: 12 * time.Hour, Revoked: store.IsTokenRevoked}, []*net.IPNet{trusted})(next)
	r := httptest.NewRequest("GET", "https://hub.example/app/demo/asset.js", nil)
	r.RemoteAddr = "127.0.0.1:4"
	r.Header.Set("Remote-User", "alice")
	r.AddCookie(&http.Cookie{Name: auth.SecureForwardAuthSessionCookie, Value: tracking})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != "asset" {
		t.Fatalf("proxy response: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Values("Cache-Control"); len(got) != 1 || got[0] != "public, max-age=600" {
		t.Fatalf("cache policy changed: %v", got)
	}
	if w.Header().Get("Set-Cookie") != "" {
		t.Fatal("cached asset response sets a cookie")
	}
}
