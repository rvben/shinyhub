package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/process"
)

// linkedBundle makes a bundle directory and, outside it, a file of another app.
func linkedBundle(t *testing.T, files map[string]string) (bundle, other string) {
	t.Helper()
	root := t.TempDir()
	bundle, other = filepath.Join(root, "demo", "versions", "1"), filepath.Join(root, "other", "app.py")
	for _, dir := range []string{bundle, filepath.Dir(other)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		path := filepath.Join(bundle, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(other, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return bundle, other
}

func assertUntouched(t *testing.T, path string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != "original\n" {
		t.Errorf("a file outside the bundle = %q, %v; want it untouched", got, err)
	}
}

func noSync(context.Context, string, []string) error { return nil }

const echoHook = "[[hook]]\non = \"post-deploy\"\ncommand = [\"/bin/echo\", \"hook output\"]\n"

// Dependency builds run code of the bundle before the hooks do, so the hook
// log must replace what they left at its name.
func TestHookLogReplacesALinkTheBuildLeftInTheBundle(t *testing.T) {
	bundle, other := linkedBundle(t, map[string]string{"app.py": "", "pyproject.toml": "[project]\n", ManifestFilename: echoHook})
	log := filepath.Join(bundle, "deploy-hooks.log")
	defer SetSyncHooksForTest(func(context.Context, string, []string) error {
		return os.Symlink(other, log)
	}, noSync)()

	if _, err := Run(Params{Slug: "demo", BundleDir: bundle, PrepareOnly: true, Manager: process.NewManager(t.TempDir(), process.NewNativeRuntime())}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	assertUntouched(t, other)
	if info, err := os.Lstat(log); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("hook log = %v, %v; want a regular file", info, err)
	}
	got, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(got), "hook output") {
		t.Errorf("hook log = %q, %v; want the hook's output", got, err)
	}
}

func TestHookLogIsNotCreatedInADirectoryThatReplacedTheBundle(t *testing.T) {
	bundle, other := linkedBundle(t, map[string]string{"app.py": "", "pyproject.toml": "[project]\n", ManifestFilename: echoHook})
	if err := os.WriteFile(filepath.Join(filepath.Dir(other), ManifestFilename), []byte(echoHook), 0o644); err != nil {
		t.Fatal(err)
	}
	defer SetSyncHooksForTest(func(context.Context, string, []string) error {
		if err := os.Rename(bundle, bundle+"-moved"); err != nil {
			return err
		}
		return os.Symlink(filepath.Dir(other), bundle)
	}, noSync)()

	if _, err := Run(Params{Slug: "demo", BundleDir: bundle, PrepareOnly: true, Manager: process.NewManager(t.TempDir(), process.NewNativeRuntime())}); err == nil {
		t.Error("the deploy continued in a directory that is not the bundle")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(other), "deploy-hooks.log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the hook log was created outside the bundle: %v", err)
	}
}

// Build steps run code of the bundle in the staged instrumentation environment,
// so its marker must not be written through a link left there.
func TestInstrumentationMarkerReplacesALinkLeftInTheStagedEnvironment(t *testing.T) {
	const python = "#!/bin/sh\nexit 0\n"
	bundle, other := linkedBundle(t, map[string]string{
		"app.py": "", "pyproject.toml": "[project]\n", "uv.lock": "version = 1\n", ".venv/bin/python": python,
	})
	tools := t.TempDir()
	uv := "#!/bin/sh\n[ \"$1\" = venv ] || exit 0\nfor stage; do :; done\n" +
		"mkdir -p \"$stage/bin\" && cp '" + filepath.Join(bundle, ".venv/bin/python") + "' \"$stage/bin/python\" && ln -s '" + other + "' \"$stage/ready\"\n"
	if err := os.WriteFile(filepath.Join(tools, "uv"), []byte(uv), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))

	packages := []string{"example"}
	if err := preparePythonOverlay(t.Context(), bundle, packages, nil); err != nil {
		t.Fatal(err)
	}
	assertUntouched(t, other)
	dir, err := pythonOverlayDir(bundle, packages)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(dir, "ready")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("marker = %v, %v; want a regular file", info, err)
	}
	if preparedInstrumenter(bundle, packages) == nil {
		t.Error("the prepared environment is not usable")
	}
	left, err := os.ReadDir(filepath.Join(bundle, "../../instrumentation"))
	if err != nil || len(left) != 0 {
		t.Errorf("staging left behind: %v, %v", left, err)
	}
}

// A running app can write in its bundle, also while its instrumentation
// environment is built. Nothing it does there decides where the build writes.
func TestInstrumentationIsBuiltOutOfReachOfTheApp(t *testing.T) {
	const python = "#!/bin/sh\nexit 0\n"
	bundle, _ := linkedBundle(t, map[string]string{
		"app.py": "", "pyproject.toml": "[project]\n", "uv.lock": "version = 1\n", ".venv/bin/python": python,
	})
	abandoned := filepath.Join(bundle, "../../instrumentation/.shinyhub-otel-build-OLD")
	running := filepath.Join(bundle, "../../instrumentation/.shinyhub-otel-build-NEW")
	for _, dir := range []string{abandoned, running} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * abandonedStagingAge)
	if err := os.Chtimes(abandoned, old, old); err != nil {
		t.Fatal(err)
	}
	tools, args := t.TempDir(), filepath.Join(t.TempDir(), "stage")
	uv := "#!/bin/sh\n[ \"$1\" = venv ] || exit 0\nfor stage; do :; done\necho \"$stage\" > '" + args + "'\n" +
		"mkdir -p \"$stage/bin\" && cp '" + filepath.Join(bundle, ".venv/bin/python") + "' \"$stage/bin/python\"\n"
	if err := os.WriteFile(filepath.Join(tools, "uv"), []byte(uv), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))

	packages := []string{"example"}
	if err := preparePythonOverlay(t.Context(), bundle, packages, nil); err != nil {
		t.Fatal(err)
	}
	stage, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(bundle, strings.TrimSpace(string(stage))); err != nil || !strings.HasPrefix(rel, "..") {
		t.Errorf("the environment was built at %s, where the app can write", stage)
	}
	if preparedInstrumenter(bundle, packages) == nil {
		t.Error("the prepared environment is not usable")
	}
	if _, err := os.Lstat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("abandoned staging is still there: %v", err)
	}
	if _, err := os.Lstat(running); err != nil {
		t.Errorf("the staging of another build is gone: %v", err)
	}
}
