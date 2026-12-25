package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/activation"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/storage"
)

// Two failed deploys in a row drop the app's build cache, because a damaged
// package in it would fail every later deploy the same way. Only the deploys
// themselves count: a running app gets its previous version back after each
// failure, and a version can be built well and still fail to start.
func TestDeploy_DropsTheBuildCacheAfterTwoFailedDeploys(t *testing.T) {
	broken := errors.New("bundle is broken")
	full := &activation.CapacityError{Resource: "memory", Reason: "not enough memory"}
	plain := map[string]string{"app.py": "from shiny import App\n"}
	// An app with a schedule is built and started in two steps.
	scheduled := map[string]string{
		"app.py":        plain["app.py"],
		"shinyhub.toml": "[[schedule]]\nname = \"report\"\ncron = \"0 5 * * *\"\ncmd = \"true\"\n",
	}
	for _, tc := range []struct {
		name     string
		files    map[string]string
		outcomes []error
		kept     bool
	}{
		{"one failure", plain, []error{broken}, true},
		{"two failures", plain, []error{broken, broken}, false},
		{"two failures to start what was built", scheduled, []error{broken, broken}, false},
		{"success in between", plain, []error{broken, nil, broken}, true},
		{"no room on the host", plain, []error{full, full}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, token := newManifestE2EServer(t)
			seedStoppedTestApp(t, store, "live", "stopped", 0)
			if rec := postStoppedTestBundle(t, srv, token, "live", ""); rec.Code != http.StatusOK {
				t.Fatalf("first deploy failed: %d %s", rec.Code, rec.Body.String())
			}
			cached := filepath.Join(srv.cfg.Storage.AppsDir, "live", storage.BuildCacheDirName, "uv", "pkg.py")
			if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cached, nil, 0o644); err != nil {
				t.Fatal(err)
			}

			for i, outcome := range tc.outcomes {
				restored := false
				started := outcome == nil
				srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
					p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
					if !p.PrepareOnly && !started {
						started = true
						return nil, outcome
					}
					restored = restored || !p.PrepareOnly
					return deploy.Run(p)
				})
				rec := postTestBundleFiles(t, srv, token, "live", "", tc.files)
				want := http.StatusOK
				if outcome != nil {
					want = http.StatusInternalServerError
				}
				if rec.Code != want {
					t.Fatalf("deploy %d: got %d %s, want %d", i+1, rec.Code, rec.Body.String(), want)
				}
				if !restored {
					t.Fatalf("deploy %d started no version after its outcome %v", i+1, outcome)
				}
			}
			if _, err := os.Stat(cached); (err == nil) != tc.kept {
				t.Errorf("cached package: %v, want kept = %v", err, tc.kept)
			}
		})
	}
}
