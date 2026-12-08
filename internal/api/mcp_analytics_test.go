package api

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func TestMCPAnalyticsRejectsIncompleteUpstreamResponses(t *testing.T) {
	store := dbtest.New(t)
	if err := store.CreateUser(db.CreateUserParams{Username: "mcp-owner", Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.GetUserByUsername("mcp-owner")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateApp(db.CreateAppParams{Slug: "metrics", Name: "Metrics", OwnerID: owner.ID, Access: "private"})
	if err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("metrics")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shinyhub.toml"), []byte("[app]\nmcp=true\nmcp_tools=['summary']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v1", BundleDir: dir}); err != nil {
		t.Fatal(err)
	}
	const valid = `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"value":0}}}`
	for _, tc := range []struct {
		name, body, media string
		status            int
		wantOK            bool
	}{
		{"complete", valid, "application/json; charset=utf-8", 200, true},
		{"wrong response ID", strings.Replace(valid, `"id":1`, `"id":2`, 1), "application/json", 200, false},
		{"RPC error", `{"jsonrpc":"2.0","id":1,"error":{"code":-1}}`, "application/json", 200, false},
		{"HTML loading page", valid, "text/html", 200, false},
		{"redirect", valid, "application/json", 307, false},
		{"oversized", valid + strings.Repeat(" ", 1<<20), "application/json", 200, false},
		{"truncated", valid[:len(valid)-1], "application/json", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: &config.Config{}, store: store}
			s.SetAnalyticsHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.media)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			u := &auth.ContextUser{ID: owner.ID, Role: "developer"}
			target, err := s.authorizedAnalyticsTarget(u, "metrics")
			if err != nil {
				t.Fatal(err)
			}
			_, err = target.call(context.Background(), u, "summary", nil)
			if (err == nil) != tc.wantOK {
				t.Fatalf("expected success %v, got %v", tc.wantOK, err)
			}
		})
	}
}
