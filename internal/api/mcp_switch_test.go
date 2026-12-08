package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// server.mcp: false removes the instance MCP endpoint and the OAuth surface
// that exists only to serve it. Every route answers 404 to a caller who could
// use it when the switch is on, so off is absent, not an idle endpoint that
// still authenticates and advertises itself.
func TestMCPRoutesExistOnlyWhenEnabled(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{"POST", "/api/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`},
		{"GET", "/.well-known/oauth-protected-resource/api/mcp", ""},
		{"GET", "/.well-known/oauth-authorization-server", ""},
		{"POST", "/api/mcp/oauth/register", `{}`},
		{"GET", "/api/mcp/oauth/authorize", ""},
		{"POST", "/api/mcp/oauth/token", ""},
	}
	off := false
	for _, tc := range []struct {
		name    string
		mcp     *bool
		present bool
	}{
		{"default", nil, true},
		{"disabled", &off, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := dbtest.New(t)
			cfg := &config.Config{
				Server:  config.ServerConfig{BaseURL: "https://hub.example.com", MCP: tc.mcp},
				Auth:    config.AuthConfig{Secret: "test-secret"},
				Storage: config.StorageConfig{AppsDir: t.TempDir()},
			}
			router := api.NewStandalone(cfg, store, nil, nil).Router()
			_, token := mkUser(t, store, "mcp-caller", "viewer")
			for _, route := range routes {
				req := httptest.NewRequest(route.method, "https://hub.example.com"+route.path, strings.NewReader(route.body))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if got := rec.Code != http.StatusNotFound; got != tc.present {
					t.Errorf("%s %s = %d, want present=%v", route.method, route.path, rec.Code, tc.present)
				}
				if !tc.present && rec.Header().Get("WWW-Authenticate") != "" {
					t.Errorf("%s %s advertises OAuth while disabled: %q", route.method, route.path, rec.Header().Get("WWW-Authenticate"))
				}
			}
		})
	}
}
