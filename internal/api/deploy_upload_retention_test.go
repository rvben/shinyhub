package api

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// An upload is on disk before its deploy holds the app operation lock, so
// deploys that overtake it run retention while its files are waiting there.
func TestDeployRetentionIgnoresUploadsStillInFlight(t *testing.T) {
	var (
		srv   *Server
		store *db.Store
		token string
		root  string
	)
	// Each case gets its own server: together they pass the deploy rate limit.
	setup := func(t *testing.T) {
		t.Helper()
		srv, store, token = newManifestE2EServer(t)
		t.Cleanup(srv.Close)
		srv.cfg.Storage.VersionRetention = 1
		root = srv.cfg.Storage.AppsDir
	}

	deployOK := func(t *testing.T, slug, source string) {
		t.Helper()
		if rec := deployBareGeneration(t, srv, token, slug, source, true); rec.Code != http.StatusOK {
			t.Fatalf("deploy %q: %d %s", source, rec.Code, rec.Body.String())
		}
		// The replaced version stops in the background. Until it has, its
		// files stay and the next deploy is refused. The serving version keeps
		// no row in this ledger, so any row belongs to a replaced one.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			var rows int
			if err := store.DB().QueryRow(`SELECT COUNT(*) FROM deployment_replicas`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d replicas of a replaced version remain after deploy %q", rows, source)
			}
		}
	}
	// whileWaiting deploys an app whose upload has been extracted, and runs
	// overtake before that deploy takes the lock.
	whileWaiting := func(t *testing.T, slug string, overtake func()) {
		t.Helper()
		reached := false
		srv.beforeDeployLock = func(string) {
			if reached {
				return
			}
			reached = true
			overtake()
		}
		defer func() { srv.beforeDeployLock = nil }()
		deployOK(t, slug, "print('waiting')")
		if !reached {
			t.Fatal("the deploy never reached the app operation lock, so the window was not exercised")
		}
	}

	t.Run("a waiting upload is not pruned", func(t *testing.T) {
		setup(t)
		const slug = "retention-waiting"
		createGenerationTestApp(t, store, slug, 1, 16)
		deployOK(t, slug, "print('v1')")
		whileWaiting(t, slug, func() {
			deployOK(t, slug, "print('v2')")
			deployOK(t, slug, "print('v3')")
			deployOK(t, slug, "print('v4')")
		})
	})

	t.Run("a waiting upload does not take a retained version's place", func(t *testing.T) {
		setup(t)
		const slug = "retention-budget"
		app := createGenerationTestApp(t, store, slug, 1, 16)
		deployOK(t, slug, "print('v1')")
		previous, err := store.GetServingDeployment(app.ID)
		if err != nil {
			t.Fatal(err)
		}
		whileWaiting(t, slug, func() {
			deployOK(t, slug, "print('v2')")
			deployOK(t, slug, "print('v3')")
			for _, path := range []string{
				deploy.BundleDir(root, slug, previous.Version),
				filepath.Join(root, slug, "bundles", previous.Version+".zip"),
			} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("the one retained version was pruned: %v", err)
				}
			}
		})
	})

	t.Run("a finished upload is subject to retention again", func(t *testing.T) {
		setup(t)
		const slug = "retention-finished"
		createGenerationTestApp(t, store, slug, 1, 16)
		for _, source := range []string{"print('v1')", "print('v2')", "print('v3')", "print('v4')"} {
			deployOK(t, slug, source)
		}
		for _, dir := range []string{"versions", "bundles"} {
			entries, err := os.ReadDir(filepath.Join(root, slug, dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 3 {
				t.Errorf("%s holds %d entries, want the serving version, its predecessor and one retained", dir, len(entries))
			}
		}
	})
}
