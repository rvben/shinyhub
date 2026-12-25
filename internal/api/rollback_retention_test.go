package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// A deploy never prunes the version it replaced, even when a rollback had made
// one of the oldest versions the live one: that version is what the next
// rollback returns to.
func TestDeployKeepsTheVersionItReplaced(t *testing.T) {
	const slug = "retained"
	for _, tc := range []struct {
		keep   int
		asleep bool
	}{{5, true}, {1, true}, {1, false}} {
		t.Run(fmt.Sprintf("keep=%d asleep=%v", tc.keep, tc.asleep), func(t *testing.T) {
			srv, store, token := newManifestE2EServer(t)
			t.Cleanup(srv.Close)
			srv.cfg.Storage.VersionRetention = tc.keep
			app := createGenerationTestApp(t, store, slug, 1, 16)
			deployVersion := func(source string) {
				t.Helper()
				if rec := deployBareGeneration(t, srv, token, slug, source, true); rec.Code != http.StatusOK {
					t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
				}
				waitForNoDrainingReplicas(t, store)
			}
			rollback := func(body string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/rollback", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rec, req)
				return rec
			}
			for i := range tc.keep + 2 {
				deployVersion(fmt.Sprintf("print('v%d')", i+1))
			}
			history, err := store.ListDeploymentsBySlug(slug)
			if err != nil {
				t.Fatal(err)
			}
			var oldest db.DeploymentSummary
			for _, d := range history { // newest first
				if _, err := os.Stat(deploy.BundleDir(srv.cfg.Storage.AppsDir, slug, d.Version)); err == nil {
					oldest = d
				}
			}
			if rec := rollback(fmt.Sprintf(`{"deployment_id":%d}`, oldest.ID)); rec.Code != http.StatusOK {
				t.Fatalf("rollback to the oldest version: %d %s", rec.Code, rec.Body)
			}
			waitForNoDrainingReplicas(t, store)
			replaced, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.asleep {
				if err := srv.manager.Stop(slug); err != nil {
					t.Fatal(err)
				}
				srv.proxy.Deregister(slug)
				if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "hibernated"}); err != nil {
					t.Fatal(err)
				}
			}
			deployVersion("print('new')")
			if _, err := os.Stat(replaced.BundleDir); err != nil {
				t.Errorf("the replaced version was pruned: %v", err)
			}
			if rec := rollback(""); rec.Code != http.StatusOK {
				t.Errorf("rollback to the replaced version: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func waitForNoDrainingReplicas(t *testing.T, store *db.Store) {
	t.Helper()
	for range 10000 {
		var rows int
		if err := store.DB().QueryRow(`SELECT COUNT(*) FROM deployment_replicas`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("replaced replicas are still draining")
}
