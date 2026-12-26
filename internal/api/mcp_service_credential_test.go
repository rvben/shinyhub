package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rvben/shinyhub/internal/access"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// A service credential calls the published functions of the apps in its
// allowlist, private ones included, through the access rule app traffic
// passes, and gets the same answer as from the REST API.
func TestMCPServiceCredentialCallsAppsInItsAllowlist(t *testing.T) {
	srv, store := newTestServer(t)
	owner, _ := mkUser(t, store, "report-owner", "developer")
	account, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	for slug, vis := range map[string]string{"private-report": "private", "public-report": "public"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner, Access: vis}); err != nil {
			t.Fatal(err)
		}
		app, err := store.GetAppBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		bundle := t.TempDir()
		if err := os.WriteFile(filepath.Join(bundle, "shinyhub.toml"), []byte("[app]\nmcp = true\nmcp_tools = [\"latest_report\"]\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "live", BundleDir: bundle}); err != nil {
			t.Fatal(err)
		}
	}
	var reached atomic.Int32
	app := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"value":1}}}`)
	})
	srv.SetAnalyticsHandler(access.Middleware(store, "test-secret", store.IsTokenRevoked, store.LookupContextUser)(app))
	host := httptest.NewServer(srv.Router())
	defer host.Close()

	for _, tc := range []struct {
		role         string
		scope        []string
		unrestricted bool
		want         []string
	}{
		{"viewer", []string{"private-report"}, false, []string{"private-report"}},
		{"developer", []string{"private-report"}, false, []string{"private-report"}},
		{"admin", []string{"other"}, false, nil},
		{"viewer", nil, true, []string{"private-report", "public-report"}},
		{"admin", nil, true, []string{"private-report", "public-report"}},
	} {
		name := tc.role + "/" + strings.Join(tc.scope, ",")
		t.Run(name, func(t *testing.T) {
			raw := "shk_" + strings.Repeat("d", 40) + strings.ReplaceAll(strings.ReplaceAll(name, "/", "_"), "-", "_")
			if _, _, err := store.CreateAPIKey(db.CreateAPIKeyParams{UserID: account.ID, KeyHash: auth.HashAPIKey(raw), Name: "team " + name,
				CredentialType: "service", CredentialRole: tc.role, AppScope: tc.scope, Unrestricted: tc.unrestricted}); err != nil {
				t.Fatal(err)
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: host.URL + "/api/mcp", HTTPClient: &http.Client{Transport: mcpAuthTransport{raw}}, DisableStandaloneSSE: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			for _, slug := range []string{"private-report", "public-report"} {
				want := false
				for _, s := range tc.want {
					want = want || s == slug
				}
				reached.Store(0)
				res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "call_app_tool", Arguments: map[string]any{"slug": slug, "tool": "latest_report"}})
				if err != nil {
					t.Fatal(err)
				}
				if got := !res.IsError; got != want || (reached.Load() == 1) != want {
					body, _ := json.Marshal(res)
					t.Errorf("%s: answered %v and reached the app %d times, want %v: %s", slug, got, reached.Load(), want, body)
				}
				req := httptest.NewRequest(http.MethodGet, "/api/apps/"+slug, nil)
				req.Header.Set("Authorization", "Token "+raw)
				rec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rec, req)
				if (rec.Code == http.StatusOK) != want {
					t.Errorf("%s: REST API answered %d, want access %v", slug, rec.Code, want)
				}
			}
		})
	}
}
