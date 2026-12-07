package api

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
)

func TestForwardAuthIntegration_DefaultViewerCannotCreateApps(t *testing.T) {
	t.Setenv("SHINYHUB_AUTH_SECRET", strings.Repeat("a", 32))
	t.Setenv("SHINYHUB_FORWARD_AUTH_ENABLED", "true")
	t.Setenv("SHINYHUB_FORWARD_AUTH_SHARED_SECRET", strings.Repeat("p", 32))
	t.Setenv("SHINYHUB_FORWARD_AUTH_DEFAULT_ROLE", "")
	t.Setenv("SHINYHUB_FORWARD_AUTH_USER_HEADER", "X-Forwarded-User")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Storage.AppsDir = t.TempDir()
	cfg.Storage.AppDataDir = t.TempDir()
	store := newTestStore(t)
	srv := NewStandalone(cfg, store, nil, nil)
	handler := auth.ForwardAuthMiddleware(store, auth.ForwardAuthConfig{
		Enabled: true, UserHeader: cfg.Auth.ForwardAuth.UserHeader,
		SharedSecret: cfg.Auth.ForwardAuth.SharedSecret, SecretHeader: cfg.Auth.ForwardAuth.SecretHeader,
		DefaultRole: cfg.Auth.ForwardAuth.DefaultRole,
	}, cfg.TrustedProxyNets)(srv.Router())

	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://example.com"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set(cfg.Auth.ForwardAuth.UserHeader, "new-viewer")
		req.Header.Set(cfg.Auth.ForwardAuth.SecretHeader, cfg.Auth.ForwardAuth.SharedSecret)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	if response := request("GET", "/api/auth/me", ""); response.Code != http.StatusOK {
		t.Fatalf("sign in: status=%d body=%s", response.Code, response.Body.String())
	}
	user, err := store.GetUserByUsername("new-viewer")
	if err != nil || user.Role != "viewer" {
		t.Fatalf("new forward-auth account must be a viewer: user=%v err=%v", user, err)
	}
	if response := request("POST", "/api/apps", `{"slug":"forbidden-app","name":"Forbidden app"}`); response.Code != http.StatusForbidden {
		t.Fatalf("viewer app creation: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestForwardAuthIntegration_TrustedPeerAuthenticates(t *testing.T) {
	_, loopback, err := net.ParseCIDR("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Auth: config.AuthConfig{
			Secret: "test-secret-xxxxxxxxxxxxxxxxxxxxxxxx",
			ForwardAuth: config.ForwardAuthConfig{
				Enabled:     true,
				UserHeader:  "X-Forwarded-User",
				DefaultRole: "developer",
			},
		},
		Storage:          config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
		TrustedProxyNets: []*net.IPNet{loopback},
	}

	store := newTestStore(t) // defined in workers_test.go (package api)
	srv := NewStandalone(cfg, store, nil, nil)

	// Mirror the main.go wiring: ForwardAuthMiddleware wraps the chi router at
	// the top-level mux so it covers all paths (/api and /app/*). The chi
	// router itself no longer carries forward-auth middleware.
	faCfg := auth.ForwardAuthConfig{
		Enabled:     true,
		UserHeader:  cfg.Auth.ForwardAuth.UserHeader,
		DefaultRole: cfg.Auth.ForwardAuth.DefaultRole,
	}
	handler := auth.ForwardAuthMiddleware(store, faCfg, cfg.TrustedProxyNets)(srv.Router())

	ts := httptest.NewServer(handler)
	defer ts.Close()

	// GET /api/auth/me requires authentication. With forward-auth enabled, a
	// trusted (loopback) peer, and the username header, the middleware
	// auto-provisions the user and BearerMiddleware passes through.
	req, _ := http.NewRequest("GET", ts.URL+"/api/auth/me", nil)
	req.Header.Set("X-Forwarded-User", "alice")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d body=%s", resp.StatusCode, b)
	}

	// The user should now exist in the store.
	if _, err := store.GetUserByUsername("alice"); err != nil {
		t.Fatalf("user not provisioned: %v", err)
	}
}

func TestForwardAuthAuditSessionRefusalAndRole(t *testing.T) {
	_, network, err := net.ParseCIDR("192.0.2.0/24")
	if err != nil {
		t.Fatal(err)
	}
	trusted := []*net.IPNet{network}
	store := newTestStore(t)
	srv := NewStandalone(&config.Config{TrustedProxyNets: trusted}, store, nil, nil)
	cfg := auth.ForwardAuthConfig{
		Enabled: true, UserHeader: "Remote-User", GroupsHeader: "Remote-Groups", RequireGroupsHeader: true,
		SecretHeader: "X-Proxy-Credential", SharedSecret: "test-gateway", SessionSecret: "test-session",
		DefaultRole: "viewer", GroupRoleMappings: []auth.GroupRoleMapping{{Group: "ops", Role: "operator"}}, Audit: srv.RecordForwardAuth,
	}
	handler := auth.ForwardAuthMiddleware(store, cfg, trusted)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	run := func(secret, groups string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "https://example.com/", nil)
		r.RemoteAddr = "192.0.2.4:4444"
		r.Header.Set("Sec-Fetch-Dest", "document")
		r.Header.Set(cfg.UserHeader, "viewer")
		r.Header.Set(cfg.SecretHeader, secret)
		r.Header.Set("X-Forwarded-For", "198.51.100.5")
		if groups != "" {
			r.Header.Set(cfg.GroupsHeader, groups)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("HTTP status %d, want %d: %s", w.Code, want, w.Body.String())
		}
		return w
	}
	run("incorrect", "ops", nil, http.StatusServiceUnavailable)
	run("incorrect", "ops", nil, http.StatusServiceUnavailable)
	run("test-gateway", "", nil, 403)
	first := run("test-gateway", "ops", nil, 200)
	run("test-gateway", "ops", first.Result().Cookies()[0], 200)
	events, _, _, err := store.AuditFeed(t.Context(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 5 {
		t.Fatalf("expected five local decisions: %+v", events)
	}
	if e := events[0]; e.Action != "forward_auth.refused" || e.UserID != nil || e.IPAddress != "192.0.2.4" || !strings.Contains(e.Detail, "proxy_secret_mismatch") {
		t.Fatalf("gateway refusal: %+v", e)
	}
	if events[1].Action != events[0].Action || events[1].Detail != events[0].Detail || events[1].UserID != nil {
		t.Fatalf("repeat refusal: %+v", events[1])
	}
	if e := events[2]; e.Action != "forward_auth.refused" || e.UserID == nil || e.IPAddress != "198.51.100.5" || !strings.Contains(e.Detail, "missing_required_groups") {
		t.Fatalf("required groups: %+v", e)
	}
	if e := events[3]; e.Action != "forward_auth.role_changed" || !strings.Contains(e.Detail, `"role":"operator"`) || !strings.Contains(e.Detail, `"previous":"viewer"`) {
		t.Fatalf("effective role: %+v", e)
	}
	if e := events[4]; e.Action != "forward_auth.session_start" || e.UserID == nil {
		t.Fatalf("local session: %+v", e)
	}
}
