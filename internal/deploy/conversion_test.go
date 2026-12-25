package deploy

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every uv step of the conversion can run code of the bundle: uv executes the
// Python the bundle names, and a package's build backend to resolve it. So each
// goes to the runner that confines builds, and none starts uv any other way. The
// steps that choose the Python look in the service user's store first, when there
// is one that builds cannot write, and may not download there.
func TestSandboxedEnsureProject_RunsInBuildSteps(t *testing.T) {
	const (
		initStep = "uv init --bare --name shinyhub-app"
		venvStep = "uv venv"
		inStore  = " --no-python-downloads (service user's Pythons)"
	)
	adds := []string{"uv add --no-sync --requirements requirements.txt", "uv add --no-sync pydantic"}
	for name, tc := range map[string]struct {
		store, operatorStore, sandboxed bool
		missing                         bool // the service user has no Python for the app
		want                            []string
	}{
		"no service user's Pythons": {want: []string{initStep, venvStep}},
		"service user's Python": {
			store: true, sandboxed: true,
			want: []string{initStep + inStore, venvStep + inStore},
		},
		"none for this app": {
			store: true, sandboxed: true, missing: true,
			want: []string{initStep + inStore, initStep, venvStep + inStore, venvStep},
		},
		"operator's store": {store: true, operatorStore: true, want: []string{initStep, venvStep}},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.sandboxed && !buildSandboxApplies() {
				t.Skip("no build sandbox on this platform")
			}
			bin, dir, data := t.TempDir(), t.TempDir(), t.TempDir()
			started := filepath.Join(t.TempDir(), "started")
			if err := os.WriteFile(filepath.Join(bin, "uv"), []byte("#!/bin/sh\n: > '"+started+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("XDG_DATA_HOME", data)
			t.Setenv("UV_PYTHON_INSTALL_DIR", "")
			if tc.operatorStore {
				t.Setenv("UV_PYTHON_INSTALL_DIR", t.TempDir())
			}
			if tc.store {
				mustMkdir(t, filepath.Join(data, "uv", "python"))
			}
			writeFile(t, dir, "requirements.txt", "shiny\n")

			var got []string
			prev := buildStepRunner
			buildStepRunner = func(ctx context.Context, d string, argv, _ []string) ([]byte, error) {
				if d != dir {
					t.Errorf("step runs in %q, want %q", d, dir)
				}
				step := strings.Join(argv, " ")
				if store, ok := ctx.Value(pythonStoreKey{}).(string); ok {
					if store != userPythonStore() {
						t.Errorf("%s looks in %q, want %q", step, store, userPythonStore())
					}
					step += " (service user's Pythons)"
				}
				got = append(got, step)
				if tc.missing && strings.HasSuffix(step, inStore) {
					return nil, errors.New("exit status 2")
				}
				return nil, nil
			}
			t.Cleanup(func() { buildStepRunner = prev })

			if err := ensureProjectFn(context.Background(), dir, nil); err != nil {
				t.Fatalf("ensureProjectFn: %v", err)
			}
			if want := slices.Concat(tc.want, adds); !slices.Equal(got, want) {
				t.Errorf("build steps = %q, want %q", got, want)
			}
			if _, err := os.Stat(started); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("uv ran outside the build steps (%v)", err)
			}
		})
	}
}

// The conversion resolves an app's requirements against the current index, also
// when the build cache holds earlier answers, and asks it only once.
func TestSandboxedEnsureProject_RefreshesTheRequirements(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "requirements.txt", "shiny\n")
	var adds []string
	prev := buildStepRunner
	buildStepRunner = func(_ context.Context, _ string, argv, _ []string) ([]byte, error) {
		if argv[1] == "add" {
			adds = append(adds, strings.Join(argv, " "))
		}
		return nil, nil
	}
	t.Cleanup(func() { buildStepRunner = prev })

	if err := ensureProjectFn(withBuildCache(context.Background(), &buildCache{}), dir, nil); err != nil {
		t.Fatalf("ensureProjectFn: %v", err)
	}
	want := []string{
		"uv add --no-sync --requirements requirements.txt --refresh",
		"uv add --no-sync pydantic",
	}
	if !slices.Equal(adds, want) {
		t.Errorf("adds = %q, want %q", adds, want)
	}
}

// Without a build sandbox uv installs from the cache that all apps share, so the
// copy setting must hold there too, and against an app variable.
func TestRunSandboxedBuildStep_NeverHardlinksPackages(t *testing.T) {
	out, err := runSandboxedBuildStep(context.Background(), t.TempDir(),
		[]string{"sh", "-c", `printf %s "$UV_LINK_MODE"`}, []string{"UV_LINK_MODE=hardlink"})
	if err != nil {
		t.Fatalf("build step: %v\n%s", err, out)
	}
	if string(out) != "copy" {
		t.Errorf("UV_LINK_MODE = %q, want \"copy\"", out)
	}
}
