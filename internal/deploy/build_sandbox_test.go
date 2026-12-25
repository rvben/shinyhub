package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// findEnv returns the value of name in env ("NAME=value" entries), or "".
func findEnv(env []string, name string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, name+"="); ok {
			return v
		}
	}
	return ""
}

// buildConfinement must make the per-app uv-python dir writable and point uv
// at it via UV_PYTHON_INSTALL_DIR: uv provisions managed interpreters into a
// DATA dir (UV_PYTHON_INSTALL_DIR / XDG_DATA_HOME), not the already-redirected
// caches, so without this a bundle whose requires-python exceeds every system
// interpreter fails its build with EACCES under the read-only root.
func TestBuildConfinement_PerAppPythonDir(t *testing.T) {
	// Keep the default-path case independent of setup-uv and any operator
	// environment inherited by the test process.
	t.Setenv("UV_PYTHON_INSTALL_DIR", "")

	appRoot := filepath.Join(t.TempDir(), "myapp")
	buildDir := filepath.Join(appRoot, "versions", "v1")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}

	spec, env := buildConfinement(buildDir, nil, nil)

	pyDir := filepath.Join(appRoot, "uv-python")
	if got := findEnv(env, "UV_PYTHON_INSTALL_DIR"); got != pyDir {
		t.Errorf("UV_PYTHON_INSTALL_DIR = %q, want %q", got, pyDir)
	}
	if !slices.Contains(spec.WritePaths, pyDir) {
		t.Errorf("WritePaths %v must include the uv-python dir %q", spec.WritePaths, pyDir)
	}
	if !slices.Contains(spec.WritePaths, buildDir) {
		t.Errorf("WritePaths %v must include the build dir %q", spec.WritePaths, buildDir)
	}
	// Landlock write rules are IgnoreIfMissing: a rule for a dir that does not
	// exist when the ruleset is applied is silently dropped, and the parent app
	// dir is NOT writable, so uv could never create the dir itself. It must
	// exist before the shim starts.
	if info, err := os.Stat(pyDir); err != nil || !info.IsDir() {
		t.Errorf("uv-python dir must be pre-created (err=%v)", err)
	}
	// The cache redirects that predate the uv-python dir must stay intact.
	for _, name := range []string{"UV_CACHE_DIR", "XDG_CACHE_HOME", "RENV_PATHS_ROOT"} {
		if findEnv(env, name) == "" {
			t.Errorf("missing %s in build env %v", name, env)
		}
	}
}

// An operator-set UV_PYTHON_INSTALL_DIR (service environment) is honored: the
// chosen dir becomes the writable managed-Python store instead of the per-app
// default, trading cross-app interpreter isolation for a shared download.
func TestBuildConfinement_OperatorOverride(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-pythons")
	t.Setenv("UV_PYTHON_INSTALL_DIR", shared)

	buildDir := t.TempDir()
	spec, env := buildConfinement(buildDir, nil, nil)

	if got := findEnv(env, "UV_PYTHON_INSTALL_DIR"); got != shared {
		t.Errorf("UV_PYTHON_INSTALL_DIR = %q, want operator override %q", got, shared)
	}
	if !slices.Contains(spec.WritePaths, shared) {
		t.Errorf("WritePaths %v must include the operator dir %q", spec.WritePaths, shared)
	}
	if info, err := os.Stat(shared); err != nil || !info.IsDir() {
		t.Errorf("operator dir must be pre-created (err=%v)", err)
	}
}

// A permission-denied build failure under the sandbox gets an actionable hint
// naming the writable roots, instead of only uv's raw EACCES.
func TestSandboxDenialHint_WrapsPermissionDenied(t *testing.T) {
	base := errors.New("exit status 2")
	out := []byte("error: failed to create directory `/var/lib/shinyhub/.local/share/uv/python`: Permission denied (os error 13)")

	err := sandboxDenialHint(out, base, []string{"/srv/apps/x/versions/v1", "/srv/apps/x/uv-python"})

	if !errors.Is(err, base) {
		t.Fatalf("hint must wrap the original error, got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"build sandbox", "/srv/apps/x/uv-python"} {
		if !strings.Contains(msg, want) {
			t.Errorf("hint %q must mention %q", msg, want)
		}
	}
}

// Failures without a permission signature pass through untouched, and a nil
// error stays nil: the hint must never invent a sandbox problem.
func TestSandboxDenialHint_PassThrough(t *testing.T) {
	base := errors.New("exit status 1")
	if err := sandboxDenialHint([]byte("resolution failed: no matching version"), base, nil); err != base {
		t.Errorf("non-EACCES failure must pass through unchanged, got %v", err)
	}
	if err := sandboxDenialHint([]byte("Permission denied"), nil, nil); err != nil {
		t.Errorf("nil error must stay nil, got %v", err)
	}
}

// Turning a requirements.txt into a uv project builds the packages it lists, so
// every uv step of that conversion must reach the confined runner, with the
// credentials of a private index, and none may start uv any other way.
func TestRequirementsAppBuildsOnlyThroughTheConfinedRunner(t *testing.T) {
	bundle, tools := t.TempDir(), t.TempDir()
	started := filepath.Join(t.TempDir(), "started")
	for path, body := range map[string]string{
		filepath.Join(bundle, "app.py"):           "",
		filepath.Join(bundle, "requirements.txt"): "--index-url https://user:${INDEX_TOKEN}@packages.example/simple\nshiny\n./helper\n",
		filepath.Join(tools, "uv"):                "#!/bin/sh\ntouch '" + started + "'\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Without Pythons of the service user, no step looks for them first.
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	var steps []string
	prev := buildStepRunner
	buildStepRunner = func(_ context.Context, dir string, argv, env []string) ([]byte, error) {
		steps = append(steps, strings.Join(argv, " "))
		if dir != bundle {
			t.Errorf("%v runs in %q, want the bundle %q", argv, dir, bundle)
		}
		if got := findEnv(env, "UV_DEFAULT_INDEX"); got != "https://user:s3cret@packages.example/simple" {
			t.Errorf("%v: UV_DEFAULT_INDEX = %q, want the bundle's index with its credential", argv, got)
		}
		if argv[1] == "init" {
			return nil, os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\n"), 0o644)
		}
		return nil, nil
	}
	defer func() { buildStepRunner = prev }()

	p := Params{Slug: "demo", BundleDir: bundle, Manager: managerWithEnv(t, []string{"INDEX_TOKEN=s3cret"}, nil, nil)}
	if err := buildEnvironment(p, "python", time.Minute, nil); err != nil {
		t.Fatalf("buildEnvironment: %v", err)
	}
	want := []string{
		"uv init --bare --name shinyhub-app",
		"uv venv",
		"uv add --no-sync --requirements requirements.txt",
		"uv add --no-sync pydantic",
		"uv sync",
	}
	if !slices.Equal(steps, want) {
		t.Errorf("confined steps = %q, want %q", steps, want)
	}
	if _, err := os.Stat(started); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("uv ran outside the confined runner (%v)", err)
	}
}

// A build or post-deploy hook in a version that an earlier release installed
// must not start with package files the version shares with other apps.
func TestSandboxedCommand_SeparatesPackageFiles(t *testing.T) {
	if !buildSandboxApplies() {
		t.Skip("no build sandbox on this platform")
	}
	t.Setenv("UV_PYTHON_INSTALL_DIR", "")
	base := t.TempDir()
	dir := filepath.Join(base, "demo", "versions", "v1")
	shared := filepath.Join(base, "cache", "pkg.py")
	pkg := filepath.Join(dir, ".venv", "lib", "pkg.py")
	for _, d := range []string{filepath.Dir(shared), filepath.Dir(pkg)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(shared, []byte("x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(shared, pkg); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := sandboxedCommand(dir, []string{"sh", "-c", "true"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	a, errA := os.Stat(shared)
	b, errB := os.Stat(pkg)
	if errA != nil || errB != nil {
		t.Fatal(errA, errB)
	}
	if os.SameFile(a, b) {
		t.Error("the step starts with a package file the version shares with other apps")
	}
}
