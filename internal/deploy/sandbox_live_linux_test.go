//go:build linux

package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/sandbox"
)

// TestRunSandboxedBuildStep_ConfinesWrites_Live proves, through the actual
// production wiring a build/hook command runs under — runSandboxedBuildStep
// -> sandboxedCommand -> a real re-exec of this test binary with argv[1] ==
// deploySandboxShimArg -> this package's init() -> sandbox.RunShim ->
// Landlock — that the command can write inside its own build dir but is
// denied writing to an unrelated directory (SEC-A1: the dependency-build
// and post-deploy-hook exec phases are now confined the same way the app
// process is, instead of running unsandboxed on the host).
//
// On a kernel without Landlock support, Apply is a graceful no-op (see
// internal/sandbox.Apply) and NO_NEW_PRIVS stays unset, so this test skips
// rather than failing — mirroring internal/sandbox.TestLandlockEnforces_Live,
// which verifies the same enforcement one layer down.
func TestRunSandboxedBuildStep_ConfinesWrites_Live(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir for an off-allowlist target")
	}
	base, err := os.MkdirTemp(home, "shinyhub-deploy-sandbox-live")
	if err != nil {
		t.Skipf("home not writable, cannot stage an off-allowlist target: %v", err)
	}
	defer os.RemoveAll(base)

	appDir := filepath.Join(base, "app")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(appDir, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o770); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "bad")

	// One shell command: report NO_NEW_PRIVS (to detect whether Landlock is
	// actually active on this kernel), write inside the build dir (must
	// succeed), then write outside it (must be denied).
	script := "grep NoNewPrivs /proc/self/status; touch ok.txt; touch " + outsideFile
	out, runErr := runSandboxedBuildStep(context.Background(), appDir, []string{"sh", "-c", script}, nil)

	if !strings.Contains(string(out), "NoNewPrivs:\t1") {
		t.Skipf("Landlock not active on this kernel (NO_NEW_PRIVS not set): %s", out)
	}
	if _, statErr := os.Stat(filepath.Join(appDir, "ok.txt")); statErr != nil {
		t.Errorf("write inside the build dir should have succeeded: %v\noutput:\n%s", statErr, out)
	}
	if _, statErr := os.Stat(outsideFile); statErr == nil {
		t.Error("write outside the build dir must be denied by Landlock, but the file was created")
	}
	if runErr == nil {
		t.Error("expected the sandboxed command to report an error (the outside touch should fail), got nil")
	}
}

// TestRunSandboxedBuildStep_AllowsManagedPythonWrites_Live proves, through the
// same production wiring, that a build step of a new version in the canonical
// server layout (<appsDir>/<slug>/versions/<v>) can provision uv-managed interpreters: the
// child sees UV_PYTHON_INSTALL_DIR pointing at the per-app uv-python dir and
// can write into it under Landlock. Without the per-app dir in the writable
// set, uv falls back to $HOME/.local/share/uv/python, the write is denied, and
// every deploy on a host without a bundle-compatible system Python fails its
// build (the v0.9.6 SEC-A1 regression).
func TestRunSandboxedBuildStep_AllowsManagedPythonWrites_Live(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	// Keep the per-app default-path case independent of setup-uv and any
	// operator environment inherited by the test process.
	t.Setenv("UV_PYTHON_INSTALL_DIR", "")

	base := t.TempDir()
	buildDir := filepath.Join(base, "myapp", "versions", "v1")
	if err := os.MkdirAll(buildDir, 0o770); err != nil {
		t.Fatal(err)
	}

	// Report NO_NEW_PRIVS (Landlock-active detection), then do what uv does
	// when provisioning a managed interpreter: create a version subdir under
	// its install dir and write into it.
	script := `grep NoNewPrivs /proc/self/status; ` +
		`mkdir -p "$UV_PYTHON_INSTALL_DIR/cpython-3.14.0" && touch "$UV_PYTHON_INSTALL_DIR/cpython-3.14.0/ok"`
	var out []byte
	var runErr error
	inNewVersion(context.Background(), buildDir, func(ctx context.Context) {
		out, runErr = runSandboxedBuildStep(ctx, buildDir, []string{"sh", "-c", script}, nil)
	})

	if !strings.Contains(string(out), "NoNewPrivs:\t1") {
		t.Skipf("Landlock not active on this kernel (NO_NEW_PRIVS not set): %s", out)
	}
	if runErr != nil {
		t.Fatalf("managed-Python provisioning writes must be allowed, got %v\noutput:\n%s", runErr, out)
	}
	probe := filepath.Join(base, "myapp", "uv-python", "cpython-3.14.0", "ok")
	if _, err := os.Stat(probe); err != nil {
		t.Errorf("expected the write to land in the per-app uv-python dir: %v", err)
	}
}

// Python packages without a wheel (notably on a new interpreter) can invoke
// Cargo. Its registry cache defaults to HOME/.cargo, outside the build's
// writable roots. Exercise cache writes through the actual confined child,
// including an inherited cache location that must remain protected.
func TestRunSandboxedBuildStep_AllowsCargoCacheWrites_Live(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir for an off-allowlist target")
	}
	base, err := os.MkdirTemp(home, "shinyhub-cargo-cache-test-")
	if err != nil {
		t.Skipf("home not writable, cannot stage an off-allowlist target: %v", err)
	}
	defer os.RemoveAll(base)
	buildDir := filepath.Join(base, "app")
	outside := filepath.Join(base, "operator-cache")
	for _, path := range []string{buildDir, outside} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := `grep NoNewPrivs /proc/self/status;
if ! grep -q '^NoNewPrivs:[[:space:]]*1$' /proc/self/status; then exit 78; fi
mkdir -p "$CARGO_HOME/registry/cache" && printf crate > "$CARGO_HOME/registry/cache/probe"`
	out, runErr := runSandboxedBuildStep(context.Background(), buildDir,
		[]string{"sh", "-c", script}, []string{"CARGO_HOME=" + outside})
	if !strings.Contains(string(out), "NoNewPrivs:\t1") {
		t.Skipf("Landlock not active on this kernel: %s", out)
	}
	if runErr != nil {
		t.Fatalf("Cargo registry writes must succeed inside the build: %v\n%s", runErr, out)
	}
	if _, err := os.Stat(filepath.Join(buildDir, ".cargo", "registry", "cache", "probe")); err != nil {
		t.Fatalf("Cargo cache was not written inside the build: %v", err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("outside cache changed: entries=%v err=%v", entries, err)
	}
}

// A confined build step and a hook fill the app's build cache, which the next
// version's build then finds, and can write nothing else in the app's dir. In
// particular not the cache's lock: a build that could replace it could have the
// cache dropped from under another one.
func TestRunSandboxedBuildStep_BuildCache_Live(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir for an off-allowlist target")
	}
	// Outside /tmp, which every build may write.
	appsDir, err := os.MkdirTemp(home, "shinyhub-build-cache-test-")
	if err != nil {
		t.Skipf("home not writable, cannot stage an off-allowlist target: %v", err)
	}
	defer os.RemoveAll(appsDir)
	v1, v2 := BundleDir(appsDir, "myapp", "v1"), BundleDir(appsDir, "myapp", "v2")
	mustMkdir(t, v1)
	mustMkdir(t, v2)
	cache := appBuildCacheDir(appsDir, "myapp")

	fill := `grep NoNewPrivs /proc/self/status; echo uv > "$UV_CACHE_DIR/probe" && echo renv > "$RENV_PATHS_CACHE/probe"`
	step := func(dir, script string) (out []byte, err error) {
		inNewVersion(context.Background(), dir, func(ctx context.Context) {
			out, err = runSandboxedBuildStep(ctx, dir, []string{"sh", "-c", script}, nil)
		})
		return out, err
	}
	out, err := step(v1, fill)
	if !strings.Contains(string(out), "NoNewPrivs:\t1") {
		t.Skipf("Landlock not active on this kernel (NO_NEW_PRIVS not set): %s", out)
	}
	if err != nil {
		t.Fatalf("a build must be able to fill the build cache: %v\n%s", err, out)
	}
	out, err = step(v2, `cat "$UV_CACHE_DIR/probe" "$RENV_PATHS_CACHE/probe"`)
	if err != nil || string(out) != "uv\nrenv\n" {
		t.Fatalf("the next version's build read %q (%v), want what the first cached", out, err)
	}
	for _, target := range []string{filepath.Join(cache, ".lock"), filepath.Join(cache, "new"), filepath.Join(v1, "new")} {
		if out, err := step(v2, "echo x >> "+target); err == nil {
			t.Errorf("a build of v2 could write %s: %s", target, out)
		}
	}
	if dropped, err := dropBuildCache(cache); !dropped || err != nil {
		t.Errorf("dropped = %v err = %v, want the cache free once its builds ended", dropped, err)
	}
}

// An app can write its version's directory, and a build of that version runs
// what it left there. Such a build has to do with a copy of the build cache, so
// that it cannot change what later versions install.
func TestBuildEnvironment_OnlyANewVersionWritesTheBuildCache_Live(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir for an off-allowlist target")
	}
	bin := t.TempDir()
	putFile(t, filepath.Join(bin, "uv"), "#!/bin/sh\n. ./left-by-the-app\n")
	if err := os.Chmod(filepath.Join(bin, "uv"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name        string
		newVersion  bool
		preparation PreparationMode
		writes      bool
	}{
		{"new version", true, PrepareRequired, true},
		{"new version, started again", true, PrepareSkip, false},
		{"version that ran, started again", false, PrepareSkip, false},
		{"version that ran, built again", false, PrepareRequired, false},
		{"version that ran, repaired", false, PrepareBestEffort, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Outside /tmp, which every build may write.
			appsDir, err := os.MkdirTemp(home, "shinyhub-rebuild-test-")
			if err != nil {
				t.Skipf("home not writable, cannot stage an off-allowlist target: %v", err)
			}
			defer os.RemoveAll(appsDir)
			dir, bundleDir := appBuildCacheDir(appsDir, "demo"), BundleDir(appsDir, "demo", "1")
			fillBuildCache(t, dir)
			for path, content := range map[string]string{"app.py": "", "pyproject.toml": "[project]\nname = \"demo\"\n", "uv.lock": ""} {
				putFile(t, filepath.Join(bundleDir, path), content)
			}
			putFile(t, filepath.Join(bundleDir, "left-by-the-app"), fmt.Sprintf(`
grep NoNewPrivs /proc/self/status >confined
cat "$UV_CACHE_DIR/archive-v0/abc/pkg.py" "${RENV_PATHS_CACHE:-$RENV_PATHS_ROOT/cache}/shiny/DESCRIPTION" >found
for cache in "$UV_CACHE_DIR" "${RENV_PATHS_CACHE:-$RENV_PATHS_ROOT/cache}" '%[1]s/uv' '%[1]s/renv' '%[1]s/bytecode' '%[1]s'; do
	echo planted 2>/dev/null >"$cache/planted"
done
true
`, dir))

			p := Params{Slug: "demo", BundleDir: bundleDir, NewVersion: tc.newVersion, Preparation: tc.preparation, Manager: managerWithEnv(t, nil, nil, nil)}
			if _, _, err := resolveBundleCommand(p, nil, true); err != nil {
				t.Fatal(err)
			}
			if out, err := os.ReadFile(filepath.Join(bundleDir, "confined")); err != nil || !strings.Contains(string(out), "NoNewPrivs:\t1") {
				t.Skipf("Landlock not active on this kernel (NO_NEW_PRIVS not set): %s (%v)", out, err)
			}
			cached := func(path string) string {
				t.Helper()
				body, err := os.ReadFile(filepath.Join(dir, path))
				if err != nil {
					t.Fatal(err)
				}
				return string(body)
			}
			want := cached("uv/archive-v0/abc/pkg.py") + cached("renv/shiny/DESCRIPTION")
			if found, err := os.ReadFile(filepath.Join(bundleDir, "found")); err != nil || string(found) != want {
				t.Errorf("the build found %q (%v), want the cached packages %q", found, err, want)
			}
			for path, writes := range map[string]bool{"uv": tc.writes, "renv": tc.writes, "bytecode": false, "": false} {
				_, err := os.Stat(filepath.Join(dir, path, "planted"))
				if wrote := err == nil; wrote != writes {
					t.Errorf("the build wrote %q in the build cache: %v (%v), want %v", path, wrote, err, writes)
				}
			}
		})
	}
}

// A redeploy with the same renv.lock restores with the repository index that
// the restore before it saved in the build cache. After a restore that failed,
// the index is fetched again.
func TestSandboxedRSync_ReusesTheRepositoryIndex_Live(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	bin := t.TempDir()
	putFile(t, filepath.Join(bin, "Rscript"), `#!/bin/sh
if [ -e "$RENV_PATHS_INDEX/saved" ]; then echo reused; else mkdir -p "$RENV_PATHS_INDEX" && echo x > "$RENV_PATHS_INDEX/saved" && echo fetched; fi > index.txt
[ ! -e fail ]
`)
	if err := os.Chmod(filepath.Join(bin, "Rscript"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	appsDir := t.TempDir()

	for i, deploy := range []struct {
		fails bool
		want  string
	}{{false, "fetched"}, {false, "reused"}, {true, "reused"}, {false, "fetched"}, {false, "reused"}} {
		dir := BundleDir(appsDir, "myapp", fmt.Sprintf("v%d", i+1))
		putFile(t, filepath.Join(dir, "renv.lock"), `{"Packages":{}}`)
		if deploy.fails {
			putFile(t, filepath.Join(dir, "fail"), "")
		}
		inNewVersion(context.Background(), dir, func(ctx context.Context) {
			if err := sandboxedRSync(ctx, dir, nil); (err != nil) != deploy.fails {
				t.Fatalf("deploy %d: err = %v, want a failure: %v", i+1, err, deploy.fails)
			}
		})
		got, err := os.ReadFile(filepath.Join(dir, "index.txt"))
		if err != nil || strings.TrimSpace(string(got)) != deploy.want {
			t.Errorf("deploy %d: the index was %q (%v), want %s", i+1, got, err, deploy.want)
		}
	}
}

func precompileNewVersion(dir string) {
	inNewVersion(context.Background(), dir, func(ctx context.Context) { precompileModules(ctx, dir) })
}

// Modules are compiled inside the build sandbox, which allows writes to the new
// version and the store only: a version's own code can put a link where the
// compiled modules go, and it must not lead out of them.
func TestPrecompileModules_Live(t *testing.T) {
	app := newPythonApp(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir for an off-allowlist target")
	}
	// Outside /tmp, which every build may write.
	if app.appsDir, err = os.MkdirTemp(home, "shinyhub-bytecode-test-"); err != nil {
		t.Skipf("home not writable, cannot stage an off-allowlist target: %v", err)
	}
	defer os.RemoveAll(app.appsDir)
	app.store = filepath.Join(appBuildCacheDir(app.appsDir, "demo"), buildCacheBytecode)
	source := map[string]string{"mod.py": "value = 1\n", "pkg/__init__.py": "", "pkg/inner.py": "value = 2\n"}
	v1 := app.version(t, "1", source)
	out, err := runSandboxedBuildStep(context.Background(), v1.dir, []string{"grep", "NoNewPrivs", "/proc/self/status"}, nil)
	if err != nil || !strings.Contains(string(out), "NoNewPrivs:\t1") {
		t.Skipf("Landlock not active on this kernel (NO_NEW_PRIVS not set): %s (%v)", out, err)
	}
	v1.run(t, "import mod, pkg.inner")

	v2 := app.version(t, "2", source)
	precompileNewVersion(v2.dir)
	for _, module := range []string{"mod", "pkg/inner"} {
		if !v2.loadsCompiled(t, module) {
			t.Errorf("%s is not compiled", module)
		}
	}

	v3 := app.version(t, "3", source)
	outside := filepath.Join(app.appsDir, "other", "versions", "1")
	mustMkdir(t, outside)
	if err := os.Symlink(outside, filepath.Join(v3.packages, "pkg", "__pycache__")); err != nil {
		t.Fatal(err)
	}
	precompileNewVersion(v3.dir)
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("written into another app: %v (%v)", entries, err)
	}

	if dropped, err := dropBuildCache(filepath.Dir(app.store)); !dropped || err != nil {
		t.Errorf("dropped = %v err = %v, want the cache free once the step ended", dropped, err)
	}
	if _, err := os.Stat(app.store); err == nil {
		t.Error("the compiled modules were kept when the build cache was dropped")
	}
}

// The library of the service user's interpreter is compiled by a step that can
// write that installation only, and the step for the app cannot write it. One
// such step serves every app, but a failed one does not count.
func TestPrecompileModules_UserPython_Live(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir for an off-allowlist target")
	}
	// Outside /tmp, which every build may write.
	if home, err = os.MkdirTemp(home, "shinyhub-user-python-test-"); err != nil {
		t.Skipf("home not writable, cannot stage an off-allowlist target: %v", err)
	}
	defer os.RemoveAll(home)
	t.Setenv("UV_PYTHON_INSTALL_DIR", "")
	appsDir := filepath.Join(home, "apps")
	version := func(slug, name string) string { return BundleDir(appsDir, slug, name) }
	// This interpreter reports what it could write, with the way it was called.
	_, root := installUserPython(t, home, `#!/bin/sh
{ echo "$0" >>"$HOME/.local/share/uv/python/cpython-3.99.1-test/ran"; } 2>/dev/null
for dir in "$HOME" "$HOME/.local/share/uv/python" "$HOME"/apps/*/versions/*; do
	{ echo "$0" >>"$dir/written"; } 2>/dev/null
done
[ ! -e "$HOME/fail" ]
`)
	link := filepath.Join(filepath.Dir(root), "cpython-3.99-test", "bin", "python3.99")
	for _, dir := range []string{version("one", "1"), version("one", "2"), version("two", "1")} {
		usePython(t, dir, link)
	}
	out, err := runSandboxedBuildStep(context.Background(), version("one", "1"), []string{"grep", "NoNewPrivs", "/proc/self/status"}, nil)
	if err != nil || !strings.Contains(string(out), "NoNewPrivs:\t1") {
		t.Skipf("Landlock not active on this kernel (NO_NEW_PRIVS not set): %s (%v)", out, err)
	}
	python := filepath.Join(root, "bin", "python3.99") + "\n"
	ran := func() string {
		t.Helper()
		out, err := os.ReadFile(filepath.Join(root, "ran"))
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}

	putFile(t, filepath.Join(home, "fail"), "")
	precompileNewVersion(version("one", "1"))
	if got := ran(); got != python {
		t.Fatalf("interpreters that wrote the installation = %q, want the installed one once", got)
	}
	if err := os.Remove(filepath.Join(home, "fail")); err != nil {
		t.Fatal(err)
	}
	precompileNewVersion(version("one", "2"))
	precompileNewVersion(version("two", "1"))
	if got := ran(); got != python+python {
		t.Errorf("interpreters that wrote the installation = %q, want one more after the failure and none after that", got)
	}

	for _, dir := range []string{home, filepath.Dir(root)} {
		if out, err := os.ReadFile(filepath.Join(dir, "written")); err == nil {
			t.Errorf("%s was written by %s", dir, out)
		}
	}
	// The step for the app runs the app's link, and that one only writes there.
	for _, dir := range []string{version("one", "1"), version("one", "2"), version("two", "1")} {
		if out, err := os.ReadFile(filepath.Join(dir, "written")); err != nil || string(out) != appPython(dir)+"\n" {
			t.Errorf("%s was written by %q (%v), want its own step", dir, out, err)
		}
	}
}
