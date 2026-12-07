package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/ui"
)

func TestMCPOAuthClient(t *testing.T) {
	store := dbtest.New(t)
	mux := http.NewServeMux()
	host := httptest.NewTLSServer(mux)
	defer host.Close()
	cfg := &config.Config{Server: config.ServerConfig{BaseURL: host.URL}, Auth: config.AuthConfig{Secret: "test-secret"}, Storage: config.StorageConfig{AppsDir: t.TempDir()}}
	server := api.NewStandalone(cfg, store, nil, nil)
	mux.Handle("/", server.Router())
	// A second node sharing the database and signing secret receives the code exchange.
	peer := api.NewStandalone(cfg, store, nil, nil)
	var exchangeMu sync.Mutex
	var exchanged string
	mux.HandleFunc("/api/mcp/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		exchangeMu.Lock()
		exchanged = string(b)
		exchangeMu.Unlock()
		// Try the SDK's real verifier with the wrong client, redirect and
		// resource on the peer before it receives the valid exchange.
		body, err := url.ParseQuery(string(b))
		if err != nil {
			t.Error(err)
			return
		}
		if body.Get("code_verifier") != strings.Repeat("a", 43) {
			for key, value := range map[string]string{"client_id": "different-client", "redirect_uri": "https://other.example/callback", "resource": "https://other.example/api/mcp"} {
				original := body.Get(key)
				body.Set(key, value)
				bad := httptest.NewRequest(http.MethodPost, r.URL.Path, strings.NewReader(body.Encode()))
				bad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				rec := httptest.NewRecorder()
				peer.Router().ServeHTTP(rec, bad)
				if rec.Code != 400 {
					t.Errorf("peer accepted changed %s: %d", key, rec.Code)
				}
				body.Set(key, original)
			}
		}
		peer.Router().ServeHTTP(w, r)
	})
	mux.Handle("/static/", ui.Handler())
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		shell, err := ui.ShellHTML()
		if err != nil {
			t.Error(err)
			return
		}
		ui.ServeHTML(w, r, shell, "")
	})
	web := *host.Client()
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	token, uid := seedUserAndJWT(t, store, "analytics-reader", "viewer")
	claims, err := auth.ValidateJWT(token, cfg.Auth.Secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	sessionID := claims.ID
	callbacks := make(chan url.Values, 2)
	callbackMux := http.NewServeMux()
	callbackMux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		select {
		case callbacks <- r.URL.Query():
			_, _ = io.WriteString(w, "Returned to the client")
		default:
			http.Error(w, "Unexpected callback", http.StatusBadRequest)
		}
	})
	listener := httptest.NewServer(callbackMux)
	t.Cleanup(listener.Close)
	callback := listener.URL + "/callback"
	request := func(method, path, body, origin string, cookie bool) (int, string, http.Header) {
		t.Helper()
		req, err := http.NewRequest(method, path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if cookie {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := web.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(b), resp.Header
	}
	codeFetcher := func(ctx context.Context, args *mcpauth.AuthorizationArgs) (*mcpauth.AuthorizationResult, error) {
		authorization, err := url.Parse(args.URL)
		if err != nil {
			return nil, err
		}
		p := authorization.Query()
		for key, value := range map[string]string{"redirect_uri": "https://other.example/callback", "code_challenge_method": "plain", "resource": "https://other.example/api/mcp", "scope": "admin", "client_id": p.Get("client_id") + "x"} {
			changed := authorization.Query()
			changed.Set(key, value)
			bad := *authorization
			bad.RawQuery = changed.Encode()
			status, _, header := request("GET", bad.String(), "", "", true)
			if status != 400 || header.Get("Location") != "" {
				t.Fatalf("invalid %s returned %d and %s", key, status, header.Get("Location"))
			}
		}
		status, _, header := request("GET", args.URL, "", "", false)
		if status != 303 || !strings.HasPrefix(header.Get("Location"), "/login?next=") {
			t.Fatalf("sign-in redirect: %d %v", status, header)
		}
		supportReq, _ := http.NewRequest("GET", args.URL, nil)
		supportReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
		supportReq.AddCookie(&http.Cookie{Name: auth.SupportSessionCookieName, Value: "present"})
		support, err := web.Do(supportReq)
		if err != nil {
			t.Fatal(err)
		}
		support.Body.Close()
		if support.StatusCode == 200 {
			t.Fatal("support cookie fell back to the dashboard identity")
		}

		status, page, _ := request("GET", args.URL, "", "", true)
		match := regexp.MustCompile(`name="confirmation" value="([^"]+)"`).FindStringSubmatch(page)
		if status != 200 || len(match) != 2 || !strings.Contains(page, callback) {
			t.Fatalf("missing consent: %d %s", status, page)
		}
		form := url.Values{"choice": {"allow"}, "confirmation": {match[1]}}
		if status, _, _ := request("POST", args.URL, form.Encode(), "https://other.example", true); status != 403 {
			t.Fatalf("cross-origin consent: %d", status)
		}
		if status, _, _ := request("POST", args.URL, "choice=allow", host.URL, true); status != 403 {
			t.Fatalf("missing consent proof: %d", status)
		}
		form.Set("choice", "deny")
		status, _, header = request("POST", args.URL, form.Encode(), host.URL, true)
		loc, err := url.Parse(header.Get("Location"))
		if err != nil {
			return nil, err
		}
		if status != 303 || loc.Query().Get("error") != "access_denied" || loc.Query().Get("code") != "" {
			t.Fatalf("denied consent: %d %v", status, header)
		}
		form.Set("choice", "allow")
		status, _, header = request("POST", args.URL, form.Encode(), host.URL, true)
		loc, err = url.Parse(header.Get("Location"))
		if err != nil {
			return nil, err
		}
		if status != 303 || loc.Query().Get("code") == "" || !strings.HasPrefix(loc.String(), callback+"?") {
			t.Fatalf("consent redirect: %d %v", status, header)
		}
		wrong := url.Values{"code": {loc.Query().Get("code")}, "client_id": {p.Get("client_id")}, "redirect_uri": {callback}, "grant_type": {"authorization_code"}, "resource": {host.URL + "/api/mcp"}, "code_verifier": {strings.Repeat("a", 43)}}
		if status, _, _ := request("POST", host.URL+"/api/mcp/oauth/token", wrong.Encode(), "", false); status != 400 {
			t.Fatalf("wrong verifier: %d", status)
		}
		if os.Getenv("MCP_BROWSER_E2E") == "1" {
			cmd := exec.CommandContext(ctx, "node", "../../scripts/mcp-consent-e2e.mjs", args.URL, callback)
			output, err := cmd.Output()
			if err != nil {
				if e, ok := err.(*exec.ExitError); ok {
					t.Logf("%s", e.Stderr)
				}
				return nil, err
			}
			var result struct {
				SessionID string
			}
			if err := json.Unmarshal(output, &result); err != nil || result.SessionID == "" {
				t.Fatalf("invalid browser result: %v", err)
			}
			sessionID = result.SessionID
			receive := func() url.Values {
				t.Helper()
				select {
				case values := <-callbacks:
					return values
				case <-ctx.Done():
					t.Fatal("browser did not reach the client callback")
					return nil
				}
			}
			denied := receive()
			if denied.Get("error") != "access_denied" || denied.Has("code") || denied.Get("state") != p.Get("state") {
				t.Fatal("unexpected browser denial response")
			}
			allowed := receive()
			if allowed.Get("code") == "" || allowed.Has("error") {
				t.Fatal("unexpected browser approval response")
			}
			loc.RawQuery = allowed.Encode()
		}
		return &mcpauth.AuthorizationResult{Code: loc.Query().Get("code"), State: loc.Query().Get("state"), Iss: loc.Query().Get("iss")}, nil
	}
	handler, err := mcpauth.NewAuthorizationCodeHandler(&mcpauth.AuthorizationCodeHandlerConfig{
		Client: &web, DynamicClientRegistrationConfig: &mcpauth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{RedirectURIs: []string{callback}, ClientName: "Report client", TokenEndpointAuthMethod: "none"}},
		AuthorizationCodeFetcher: codeFetcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: host.URL + "/api/mcp", HTTPClient: &web, OAuthHandler: handler, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	exchangeMu.Lock()
	replay := exchanged
	exchangeMu.Unlock()
	if status, _, _ := request("POST", host.URL+"/api/mcp/oauth/token", replay, "", false); status != 400 {
		t.Fatalf("redeemed code reused: %d", status)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_apps", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("authorized result: %v %v", res, err)
	}
	source, err := handler.TokenSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at, err := source.Token()
	if err != nil {
		t.Fatal(err)
	}
	apiReq, _ := http.NewRequest("GET", host.URL+"/api/apps", nil)
	apiReq.Header.Set("Authorization", "Bearer "+at.AccessToken)
	apiResp, err := web.Do(apiReq)
	if err != nil {
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != 401 {
		t.Fatalf("ordinary API accepted MCP token: %d", apiResp.StatusCode)
	}
	if err := store.RevokeToken(sessionID, uid, claims.ExpiresAt.Time); err != nil {
		t.Fatal(err)
	}
	apiReq, _ = http.NewRequest("POST", host.URL+"/api/mcp", nil)
	apiReq.Header.Set("Authorization", "Bearer "+at.AccessToken)
	apiResp, err = web.Do(apiReq)
	if err != nil {
		t.Fatal(err)
	}
	defer apiResp.Body.Close()
	if apiResp.StatusCode != 401 {
		t.Fatalf("revoked session still authorized: %d", apiResp.StatusCode)
	}
	for _, uri := range []string{"http://public.example/callback", "https://callback.example/#part", "https://*.example/callback", "https://user@callback.example/"} {
		b, _ := json.Marshal(map[string]any{"redirect_uris": []string{uri}})
		resp, err := web.Post(host.URL+"/api/mcp/oauth/register", "application/json", strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("registration accepted %s: %d", uri, resp.StatusCode)
		}
	}
}

func TestMCPOAuthDiscoveryOrigin(t *testing.T) {
	store := dbtest.New(t)
	for _, tc := range []struct{ base, origin string }{
		{"", ""}, {"http://reports.example", ""}, {"https://reports.example/path", ""},
		{"https://Reports.Example:443/", "https://reports.example"},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http://[::1]:80", "http://[::1]"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			cfg := &config.Config{Server: config.ServerConfig{BaseURL: tc.base}, Auth: config.AuthConfig{Secret: "test-secret"}}
			srv := api.NewStandalone(cfg, store, nil, nil)
			req := httptest.NewRequest("GET", "https://other.example/.well-known/oauth-authorization-server", nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			if tc.origin == "" {
				if rec.Code != 404 {
					t.Fatalf("invalid origin advertised OAuth: %d", rec.Code)
				}
				return
			}
			var metadata struct{ Issuer string }
			if err := json.Unmarshal(rec.Body.Bytes(), &metadata); err != nil || rec.Code != 200 || metadata.Issuer != tc.origin {
				t.Fatalf("metadata issuer=%q, status=%d, error=%v", metadata.Issuer, rec.Code, err)
			}
		})
	}
}
