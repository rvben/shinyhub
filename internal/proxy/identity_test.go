package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/identity"
)

// startEchoBackend returns a backend that records the headers it received.
func startEchoBackend(t *testing.T) (*httptest.Server, func() http.Header) {
	t.Helper()
	var mu sync.Mutex
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, func() http.Header {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

type staticGroups struct{ g []string }

type identityRoundTripFunc func(*http.Request) (*http.Response, error)

func (f identityRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (s staticGroups) GetUserGroups(int64) ([]string, error) { return s.g, nil }

// The test user is a plain member with the manager role on every app.
func (s staticGroups) AppMembershipForUser(string, int64) (bool, string, error) {
	return false, "manager", nil
}

func newIdentityProxy(t *testing.T, backendURL string, enabled bool) *Proxy {
	t.Helper()
	p := New()
	p.SetPoolSize("demo", 1)
	p.SetPoolAppID("demo", 42)
	p.SetPoolIdentityHeaders("demo", enabled)
	prov := identity.NewProvider("test-secret", staticGroups{[]string{"eng", "a,b"}})
	p.SetIdentityProvider(prov.PayloadFor)
	if err := p.RegisterReplica("demo", 0, backendURL, nil, 1); err != nil {
		t.Fatal(err)
	}
	return p
}

func doIdentityReq(t *testing.T, p *Proxy, user *auth.ContextUser, hdr map[string]string) {
	t.Helper()
	r := httptest.NewRequest("GET", "/app/demo/", nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	if user != nil {
		r = r.WithContext(auth.WithUser(r.Context(), user))
	}
	p.ServeHTTP(httptest.NewRecorder(), r)
}

func TestIdentityHeaders_InjectedForAuthenticatedUser(t *testing.T) {
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	doIdentityReq(t, p, &auth.ContextUser{ID: 5, Username: "ana", Role: "developer", Email: "ana@example.com"}, nil)
	h := got()
	if h.Get(identity.HeaderUser) != "ana" || h.Get(identity.HeaderUserID) != "5" ||
		h.Get(identity.HeaderRole) != "developer" {
		t.Fatalf("headers = %v", h)
	}
	if h.Get(identity.HeaderEmail) != "ana@example.com" {
		t.Fatalf("email header = %q, want ana@example.com", h.Get(identity.HeaderEmail))
	}
	if h.Get(identity.HeaderGroups) != "eng" { // "a,b" omitted from the plain header
		t.Fatalf("groups header = %q", h.Get(identity.HeaderGroups))
	}
	if h.Get(identity.HeaderToken) == "" {
		t.Fatal("identity token must be injected")
	}
	if h.Get(identity.HeaderAppRole) != "manager" {
		t.Fatalf("app-role header = %q, want manager (per-app capability forwarded)", h.Get(identity.HeaderAppRole))
	}
}

func TestIdentityHeadersExposeSupportActorSeparately(t *testing.T) {
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	user := &auth.ContextUser{ID: 5, Username: "ana", Role: "developer",
		SupportSession: &auth.SupportSessionContext{ID: "support-id", ActorID: 2, ActorUsername: "admin", AppID: 42, AppSlug: "demo"}}
	doIdentityReq(t, p, user, nil)
	h := got()
	if h.Get(identity.HeaderUser) != "ana" || h.Get(identity.HeaderSupportSession) != "true" ||
		h.Get(identity.HeaderActorID) != "2" || h.Get(identity.HeaderActor) != "admin" {
		t.Fatalf("support identity headers = %v", h)
	}
}

func TestIdentityHeaders_EmailOmittedWhenAbsent(t *testing.T) {
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	doIdentityReq(t, p, &auth.ContextUser{ID: 5, Username: "ana", Role: "developer"}, nil)
	if v := got().Get(identity.HeaderEmail); v != "" {
		t.Fatalf("email header = %q, want absent when the user has no email", v)
	}
}

func TestIdentityHeaders_InboundSpoofStrippedAlways(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		srv, got := startEchoBackend(t)
		p := newIdentityProxy(t, srv.URL, enabled)
		doIdentityReq(t, p, nil, map[string]string{
			"X-Shinyhub-User": "forged-admin",
			"x-shinyhub-role": "admin", // case variation; Go canonicalizes
		})
		h := got()
		if h.Get(identity.HeaderUser) != "" || h.Get(identity.HeaderRole) != "" {
			t.Fatalf("enabled=%v: spoofed headers must be stripped, got %v", enabled, h)
		}
	}

	// Non-canonical direct map write (cannot arrive from the wire; guards
	// against in-binary middleware inserting a bypass key).
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	r := httptest.NewRequest("GET", "/app/demo/", nil)
	r.Header["x-shinyhub-bypass"] = []string{"internal-set"}
	p.ServeHTTP(httptest.NewRecorder(), r)
	for k := range got() {
		if strings.HasPrefix(strings.ToLower(k), "x-shinyhub-") {
			t.Fatalf("header %q reached the backend", k)
		}
	}
}

func TestIdentityHeaders_AnonymousGetsNone(t *testing.T) {
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	doIdentityReq(t, p, nil, nil)
	h := got()
	if h.Get(identity.HeaderToken) != "" || h.Get(identity.HeaderUser) != "" {
		t.Fatal("anonymous request must carry no identity headers")
	}
}

func TestIdentityHeaders_OptedOutPoolGetsNoneButStillStrips(t *testing.T) {
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, false)
	doIdentityReq(t, p, &auth.ContextUser{ID: 5, Username: "ana", Role: "admin"},
		map[string]string{"X-Shinyhub-Groups": "forged"})
	h := got()
	if h.Get(identity.HeaderUser) != "" || h.Get(identity.HeaderGroups) != "" {
		t.Fatalf("opted-out pool must get no identity headers, got %v", h)
	}
}

func TestSetPoolIdentityHeaders_ConcurrentWithTraffic(t *testing.T) {
	// Data-race guard: live flag flips while requests flow. Run under -race.
	srv, _ := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			p.SetPoolIdentityHeaders("demo", i%2 == 0)
		}
		close(done)
	}()
	for i := 0; i < 200; i++ {
		doIdentityReq(t, p, &auth.ContextUser{ID: 1, Username: "u", Role: "viewer"}, nil)
	}
	<-done
}

func TestIdentityDirectorKeepsRegistrationAppIDAcrossReplacement(t *testing.T) {
	for _, elastic := range []bool{false, true} {
		name := "fixed"
		if elastic {
			name = "elastic"
		}
		t.Run(name, func(t *testing.T) {
			p := New()
			p.SetPoolSize("demo", 1)
			if elastic {
				p.SetPoolMode("demo", "per_session", 1, 2)
			}
			p.SetPoolAppID("demo", 10)
			p.SetPoolIdentityHeaders("demo", true)
			seenAppID := make(chan int64, 1)
			p.SetIdentityProvider(func(user *auth.ContextUser, _ string, appID int64) *identity.Payload {
				seenAppID <- appID
				return &identity.Payload{Username: user.Username, UserID: "5", Role: user.Role}
			})
			transport := identityRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok")), Request: req}, nil
			})
			if elastic {
				if err := p.RegisterElasticWorker("demo", 0, "http://backend.invalid", transport, 1, 10); err != nil {
					t.Fatal(err)
				}
			} else if err := p.RegisterReplica("demo", 0, "http://backend.invalid", transport, 1, 10); err != nil {
				t.Fatal(err)
			}
			p.mu.RLock()
			old := p.pools["demo"].replicas[0]
			if elastic {
				old = p.pools["demo"].workers[0]
			}
			p.mu.RUnlock()
			p.SetPoolAppID("demo", 20)

			req := httptest.NewRequest(http.MethodGet, "/app/demo/", nil)
			req = req.WithContext(auth.WithUser(req.Context(), &auth.ContextUser{ID: 5, Username: "ana", Role: "viewer"}))
			old.rp.ServeHTTP(httptest.NewRecorder(), req)
			if got := <-seenAppID; got != 10 {
				t.Fatalf("old backend received identity derived for app %d, want 10", got)
			}
		})
	}
}

// CGI-style app servers (httpuv for R Shiny, WSGI, Rack, PHP) fold "-" and "_"
// into the same variable, so X_Shinyhub_User lands in the
// HTTP_X_SHINYHUB_USER slot an app reads the platform's identity from.
func TestIdentityHeaders_UnderscoreSpellingsStripped(t *testing.T) {
	viewer := &auth.ContextUser{ID: 5, Username: "ana", Role: "viewer"}
	for _, enabled := range []bool{true, false} {
		for name, user := range map[string]*auth.ContextUser{"anonymous": nil, "signed in": viewer} {
			srv, got := startEchoBackend(t)
			p := newIdentityProxy(t, srv.URL, enabled)
			doIdentityReq(t, p, user, map[string]string{
				"X_Shinyhub_User":     "forged-admin",
				"x_shinyhub_app_role": "manager",
				"X-Shinyhub_Role":     "admin",
				"X_App_Own":           "kept",
			})
			h := got()
			for k := range h {
				if strings.Contains(k, "_") && strings.Contains(strings.ToLower(k), "shinyhub") {
					t.Errorf("enabled=%v %s: %q reached the backend", enabled, name, k)
				}
			}
			if h.Get("X_App_Own") != "kept" {
				t.Errorf("enabled=%v %s: an unrelated underscore header was dropped", enabled, name)
			}
		}
	}
}

// ReverseProxy removes the headers a request's Connection field names after
// the Director has run, so a client must not be able to name injected ones.
func TestIdentityHeaders_ConnectionFieldCannotRemoveThem(t *testing.T) {
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	user := &auth.ContextUser{ID: 5, Username: "ana", Role: "developer",
		SupportSession: &auth.SupportSessionContext{ID: "support-id", ActorID: 2, ActorUsername: "admin", AppID: 42, AppSlug: "demo"}}
	doIdentityReq(t, p, user, map[string]string{
		"Connection":   "keep-alive, X-Shinyhub-User, x-shinyhub-support-session, X-Shinyhub-Actor, X-Real-Ip, X-Client-Hop",
		"X-Client-Hop": "1",
	})
	h := got()
	for name, want := range map[string]string{
		identity.HeaderUser:           "ana",
		identity.HeaderSupportSession: "true",
		identity.HeaderActor:          "admin",
		"X-Real-Ip":                   "192.0.2.1", // httptest's RemoteAddr
		"X-Client-Hop":                "",          // a hop-by-hop header still ends here
	} {
		if v := h.Get(name); v != want {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
}

func TestDropHopByHopHeadersKeepsUpgrade(t *testing.T) {
	h := http.Header{
		"Connection": {"keep-alive, X-Hop", "Upgrade"},
		"Upgrade":    {"websocket"},
		"X-Hop":      {"1"},
		"X-Kept":     {"1"},
	}
	dropHopByHopHeaders(h)
	if h.Get("Connection") != "Upgrade" || h.Get("Upgrade") != "websocket" {
		t.Errorf("upgrade request lost its handshake headers: %v", h)
	}
	if h.Get("X-Hop") != "" || h.Get("X-Kept") != "1" {
		t.Errorf("want only the nominated header dropped: %v", h)
	}
}
