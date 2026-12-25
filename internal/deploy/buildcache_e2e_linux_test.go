//go:build linux

package deploy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/sandbox"
)

// TestSandboxedPythonSync_BuildCacheE2E_Live redeploys an app with a real uv
// through the production build path. A redeploy must install what an earlier
// one downloaded without fetching it again, and with a lockfile even without
// the index. A project without a lockfile must still get a version published
// since: the index allows its answers to be cached for ten minutes, as PyPI
// does, and the build cache outlives the version that asked. Like PyPI, it also
// answers that a package has not changed instead of sending it again.
//
// Gated behind SHINYHUB_LIVE_UV=1; run via `make test-provisioning`.
func TestSandboxedPythonSync_BuildCacheE2E_Live(t *testing.T) {
	newest, downloads, index := probeIndex(t)
	appsDir := t.TempDir()
	extra := ""
	deploy := func(version string, lock []byte) (installed string, dir string) {
		t.Helper()
		dir = BundleDir(appsDir, "demo", version)
		putFile(t, filepath.Join(dir, "pyproject.toml"), `[project]
name = "cache-e2e"
version = "0.0.1"
requires-python = ">=3.9"
dependencies = ["provision-probe"]

[tool.uv]
package = false
`+extra)
		if lock != nil {
			putFile(t, filepath.Join(dir, "uv.lock"), string(lock))
		}
		if err := buildEnvironment(Params{Slug: "demo", BundleDir: dir, NewVersion: true}, "python", 5*time.Minute, nil); err != nil {
			t.Fatalf("deploy %s: %v", version, err)
		}
		return installedProbe(t, dir), dir
	}

	if got, _ := deploy("1", nil); got != "0.0.1" {
		t.Fatalf("first deploy installed %s, want 0.0.1", got)
	}
	fetched := downloads.Load()
	if fetched == 0 {
		t.Fatal("the first deploy downloaded nothing, so the index is not what it installs from")
	}
	if got, _ := deploy("2", nil); got != "0.0.1" || downloads.Load() != fetched {
		t.Errorf("redeploy installed %s with %d more downloads, want 0.0.1 from the build cache", got, downloads.Load()-fetched)
	}
	newest.Store(2)
	got, dir := deploy("3", nil)
	if got != "0.0.2" {
		t.Errorf("redeploy installed %s, want the version published since", got)
	}
	lock, err := os.ReadFile(filepath.Join(dir, "uv.lock"))
	if err != nil {
		t.Fatal(err)
	}
	index.Close()
	if got, _ := deploy("4", lock); got != "0.0.2" {
		t.Errorf("locked redeploy without the index installed %s, want 0.0.2", got)
	}

	// An app can bring its packages and keep uv off the network.
	wheels := t.TempDir()
	putFile(t, filepath.Join(wheels, "provision_probe-0.0.3-py3-none-any.whl"), string(probeWheel(t, "0.0.3")))
	extra = fmt.Sprintf("offline = true\nno-index = true\nfind-links = [%q]\n", wheels)
	if got, _ := deploy("5", nil); got != "0.0.3" {
		t.Errorf("offline deploy installed %s, want the app's own 0.0.3", got)
	}
}

// probeIndex serves the package provision-probe as versions 0.0.1 up to
// 0.0.<newest>, makes it uv's index, and counts the downloads.
func probeIndex(t *testing.T) (newest, downloads *atomic.Int32, index *httptest.Server) {
	t.Helper()
	if os.Getenv("SHINYHUB_LIVE_UV") != "1" {
		t.Skip("set SHINYHUB_LIVE_UV=1 to run the live uv build cache e2e")
	}
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not on PATH")
	}

	newest, downloads = new(atomic.Int32), new(atomic.Int32)
	newest.Store(1)
	mux := http.NewServeMux()
	mux.HandleFunc("/simple/provision-probe/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "max-age=600")
		for patch := range newest.Load() {
			fmt.Fprintf(w, `<a href="/wheels/%[1]s">%[1]s</a>`, fmt.Sprintf("provision_probe-0.0.%d-py3-none-any.whl", patch+1))
		}
	})
	mux.HandleFunc("/wheels/", func(w http.ResponseWriter, r *http.Request) {
		version, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(r.URL.Path), "provision_probe-"), "-")
		// uv asks whether a cached package is still current when it refreshes.
		w.Header().Set("ETag", `"`+version+`"`)
		if r.Header.Get("If-None-Match") == `"`+version+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		downloads.Add(1)
		_, _ = w.Write(probeWheel(t, version))
	})
	index = httptest.NewServer(mux)
	t.Cleanup(index.Close)
	t.Setenv("UV_DEFAULT_INDEX", index.URL+"/simple")
	return newest, downloads, index
}

// installedProbe is the version of provision-probe in dir's environment.
func installedProbe(t *testing.T, dir string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dir, ".venv", "lib", "python*", "site-packages", "provision_probe-*.dist-info"))
	if err != nil || len(found) != 1 {
		t.Fatalf("installed in %s: %v (%v)", dir, found, err)
	}
	return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(found[0]), "provision_probe-"), ".dist-info")
}

// A requirements.txt is resolved by the `uv add` that turns it into a project,
// before the sync. That must see a version published since the last deploy too.
//
// Gated behind SHINYHUB_LIVE_UV=1; run via `make test-provisioning`.
func TestRequirements_BuildCacheE2E_Live(t *testing.T) {
	newest, downloads, _ := probeIndex(t)
	appsDir := t.TempDir()
	deploy := func(version string) string {
		t.Helper()
		dir := BundleDir(appsDir, "demo", version)
		putFile(t, filepath.Join(dir, "requirements.txt"), "provision-probe\n")
		if err := buildEnvironment(Params{Slug: "demo", BundleDir: dir, NewVersion: true}, "python", 5*time.Minute, nil); err != nil {
			t.Fatalf("deploy %s: %v", version, err)
		}
		return installedProbe(t, dir)
	}
	if got := deploy("1"); got != "0.0.1" {
		t.Fatalf("first deploy installed %s, want 0.0.1", got)
	}
	fetched := downloads.Load()
	if got := deploy("2"); got != "0.0.1" || downloads.Load() != fetched {
		t.Errorf("redeploy installed %s with %d more downloads, want 0.0.1 from the build cache", got, downloads.Load()-fetched)
	}
	newest.Store(2)
	if got := deploy("3"); got != "0.0.2" {
		t.Errorf("redeploy installed %s, want the version published since", got)
	}
}
