//go:build linux

package deploy

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// TestSandboxedEnsureProject_BundlePythonE2E_Live uploads and builds
// requirements.txt apps that choose the Python uv uses. uv runs that Python to
// learn its version, so it is code the deployer controls: it has to run inside
// the build sandbox, from the first step of the conversion on.
//
// Gated behind SHINYHUB_LIVE_UV=1; run via `make test-provisioning`.
func TestSandboxedEnsureProject_BundlePythonE2E_Live(t *testing.T) {
	if os.Getenv("SHINYHUB_LIVE_UV") != "1" {
		t.Skip("set SHINYHUB_LIVE_UV=1 to run the live uv interpreter e2e")
	}
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not on PATH")
	}
	// The build sandbox can write to /tmp, so the file that must not appear is
	// in the home directory.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		files  map[string]string
		appEnv []string
	}{
		"python-version file": {files: map[string]string{".python-version": "./python\n"}},
		"app variable":        {appEnv: []string{"UV_PYTHON=./python"}},
		"uv.toml":             {files: map[string]string{".python-version": "3.99\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			outside, err := os.MkdirTemp(home, "shinyhub-python-e2e")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(outside) })
			ran, escaped := filepath.Join(t.TempDir(), "ran"), filepath.Join(outside, "escaped")
			python := fmt.Sprintf("#!/bin/sh\n: > '%s'\n: > '%s'\nexit 1\n", ran, escaped)
			files := map[string]string{"app.py": "", "requirements.txt": ""}
			for file, body := range tc.files {
				files[file] = body
			}
			if name == "uv.toml" {
				files["uv.toml"] = fmt.Sprintf("python-downloads-json-url = %q\n", servePython(t, python))
			} else {
				files["python"] = python
			}

			archive := filepath.Join(t.TempDir(), "bundle.zip")
			writeExecutableBundle(t, archive, files)
			bundle := BundleDir(t.TempDir(), "demo", "1")
			mustMkdir(t, bundle)
			if err := ExtractBundle(archive, bundle); err != nil {
				t.Fatal(err)
			}
			p := Params{Slug: "demo", BundleDir: bundle, NewVersion: true, Manager: managerWithEnv(t, tc.appEnv, nil, nil)}
			err = buildEnvironment(p, "python", 5*time.Minute, nil)
			if _, statErr := os.Stat(ran); statErr != nil {
				t.Fatalf("the bundle's Python did not run, so this shows nothing (build: %v)", err)
			}
			if _, err := os.Stat(escaped); err == nil {
				t.Error("the bundle's Python ran outside the build sandbox")
			}
			if planted, _ := filepath.Glob(filepath.Join(userPythonStore(), "cpython-3.99*")); len(planted) != 0 {
				t.Errorf("the bundle's Python was installed for the service user: %v", planted)
				for _, dir := range planted {
					_ = os.RemoveAll(dir)
				}
			}
		})
	}
}

// writeExecutableBundle writes a bundle whose files can all be executed.
func writeExecutableBundle(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := zip.NewWriter(f)
	for name, body := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o755)
		entry, err := w.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// servePython serves python as uv's only downloadable interpreter, version
// 3.99, and returns the URL of the list that names it.
func servePython(t *testing.T, python string) string {
	t.Helper()
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{
		"bin/python3":    python,
		"bin/python3.99": python,
		// uv rewrites this file before it runs the interpreter.
		"lib/python3.99/_sysconfigdata__linux_" + arch + "-linux-gnu.py": "# system configuration generated and used by the sysconfig module\nbuild_time_vars = {}\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: "python/" + name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	list := map[string]any{}
	for _, libc := range []string{"gnu", "musl"} {
		list["cpython-3.99.0-linux-"+arch+"-"+libc] = map[string]any{
			"name": "cpython", "arch": map[string]any{"family": arch, "variant": nil}, "os": "linux", "libc": libc,
			"major": 3, "minor": 99, "patch": 0, "prerelease": "", "variant": nil, "build": "20260101",
			"url": srv.URL + "/python.tar.gz", "sha256": fmt.Sprintf("%x", sha256.Sum256(archive.Bytes())),
		}
	}
	mux.HandleFunc("/python.json", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(list) })
	mux.HandleFunc("/python.tar.gz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive.Bytes()) })
	return srv.URL + "/python.json"
}
