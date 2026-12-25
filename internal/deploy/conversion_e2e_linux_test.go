//go:build linux

package deploy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/sandbox"
)

const (
	gitProbeUser   = "user"
	gitProbeSecret = "probe-secret"
)

// startGitProbe serves a Git repository over HTTP behind basic auth and returns
// the requirement for it, credentials included. The repository holds the package
// git-probe, which carries its own build backend. Only that backend can tell the
// package's dependencies, so uv runs it to resolve them. When it runs, it tries to
// create canary.
func startGitProbe(t *testing.T, canary string) string {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "probe")
	backend := fmt.Sprintf(`import os, zipfile

try:
    open(%q, "w").close()
except OSError:
    pass

def build_wheel(directory, config_settings=None, metadata_directory=None):
    name = "git_probe-1.0-py3-none-any.whl"
    info = "git_probe-1.0.dist-info/"
    with zipfile.ZipFile(os.path.join(directory, name), "w") as wheel:
        wheel.writestr("git_probe.py", "MARKER = 1\n")
        wheel.writestr(info + "METADATA", "Metadata-Version: 2.1\nName: git-probe\nVersion: 1.0\n")
        wheel.writestr(info + "WHEEL", "Wheel-Version: 1.0\nGenerator: shinyhub-e2e\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
        wheel.writestr(info + "RECORD", "")
    return name
`, canary)
	files := map[string]string{
		"backend.py": backend,
		"pyproject.toml": `[project]
name = "git-probe"
version = "1.0"
dynamic = ["dependencies"]

[build-system]
requires = []
backend-path = ["."]
build-backend = "backend"
`,
	}
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "backend.py", "pyproject.toml"},
		{"-c", "user.name=probe", "-c", "user.email=probe@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "probe"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backendCGI := &cgi.Handler{
		Path: git,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, secret, ok := r.BasicAuth(); !ok || user != gitProbeUser || secret != gitProbeSecret {
			w.Header().Set("WWW-Authenticate", `Basic realm="probe"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backendCGI.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return fmt.Sprintf("git-probe @ git+http://%s:%s@%s/probe/.git\n", gitProbeUser, gitProbeSecret, strings.TrimPrefix(srv.URL, "http://"))
}

// TestSandboxedEnsureProject_PrivateGitE2E_Live deploys the dependencies of a
// requirements.txt app the way a deploy does, with a real uv: the conversion, then
// the sync. uv leaves the credentials of a Git requirement out of the project, so
// the sync can install the package only from the uv cache that the conversion
// filled. The package's build backend is code the deployer controls, and uv runs it
// in the conversion already, so that has to happen inside the build sandbox.
//
// Gated behind SHINYHUB_LIVE_UV=1 (needs uv and git on PATH, and a Python or
// network to download one); run via `make test-provisioning`.
func TestSandboxedEnsureProject_PrivateGitE2E_Live(t *testing.T) {
	if os.Getenv("SHINYHUB_LIVE_UV") != "1" {
		t.Skip("set SHINYHUB_LIVE_UV=1 to run the live uv private Git e2e")
	}
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	for _, tool := range []string{"uv", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not on PATH")
		}
	}

	// The build sandbox can write to /tmp, so the file that must not appear is
	// in the home directory.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	outside, err := os.MkdirTemp(home, "shinyhub-conversion-e2e")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outside) })
	canary := filepath.Join(outside, "canary")

	bundle := filepath.Join(t.TempDir(), "gitapp", "versions", "v1")
	if err := os.MkdirAll(bundle, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "requirements.txt"), []byte(startGitProbe(t, canary)), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := ensureProjectFn(ctx, bundle, nil); err != nil {
		t.Fatalf("conversion: %v", err)
	}
	if _, err := os.Stat(canary); err == nil {
		t.Error("the package's build backend ran outside the build sandbox")
	}
	for _, name := range []string{"pyproject.toml", "uv.lock"} {
		body, err := os.ReadFile(filepath.Join(bundle, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), gitProbeSecret) {
			t.Errorf("%s holds the credentials of the requirement", name)
		}
	}
	if err := pythonSyncFn(ctx, bundle, nil); err != nil {
		t.Fatalf("sync: %v", err)
	}
	installed, err := filepath.Glob(filepath.Join(bundle, ".venv", "lib", "python*", "site-packages", "git_probe.py"))
	if err != nil || len(installed) != 1 {
		t.Errorf("git-probe not installed in the app's environment: %v (%v)", installed, err)
	}
}
