package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStepPythonStore(t *testing.T) {
	const shared, own = "shared", "own"
	for _, tc := range []struct {
		name       string
		newVersion bool
		flat       bool // a bundle outside the server's layout, as in `shinyhub run`
		installed  []string
		want       string
		granted    bool
	}{
		{name: "new version", newVersion: true, want: shared, granted: true},
		{name: "new version that brings a store", newVersion: true, installed: []string{own}, want: shared, granted: true},
		{name: "new version outside the layout", newVersion: true, flat: true, want: own},
		{name: "ran", installed: []string{shared}, want: shared},
		{name: "ran, nothing installed", want: own},
		{name: "ran, installed its own", installed: []string{shared, own}, want: own},
		{name: "ran, outside the layout", flat: true, want: own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("UV_PYTHON_INSTALL_DIR", "")
			dir := filepath.Join(t.TempDir(), "demo", "versions", "1")
			if tc.flat {
				dir = t.TempDir()
			}
			stores := map[string]string{shared: pythonInstallDir(dir), own: filepath.Join(dir, ".uv-python")}
			for _, store := range stores {
				// uv keeps these in every store.
				mustMkdir(t, filepath.Join(store, ".temp"))
				writeFile(t, store, ".lock", "")
			}
			for _, name := range tc.installed {
				mustMkdir(t, filepath.Join(stores[name], "cpython-3.99.0"))
			}

			ctx, done := Params{BundleDir: dir, NewVersion: tc.newVersion}.stepContext(context.Background())
			defer done()
			if got, want := stepPythonStore(ctx, dir), (pythonStore{dir: stores[tc.want], granted: tc.granted}); got != want {
				t.Errorf("store = %+v, want %+v", got, want)
			}
			// The app can put a link in the store's place, which a grant would follow.
			spec, _ := buildConfinement(ctx, dir, nil)
			if !tc.flat && slices.Contains(spec.WritePaths, stores[own]) {
				t.Errorf("the step gets a grant for the version's own store: %q", spec.WritePaths)
			}
			if got := slices.Contains(spec.WritePaths, stores[shared]); got != tc.granted {
				t.Errorf("the step may write the app's store: %v, want %v (%q)", got, tc.granted, spec.WritePaths)
			}
		})
	}
}

func TestHasPythons_OnWhatAnAppLeft(t *testing.T) {
	dir := t.TempDir()
	many := filepath.Join(dir, "many")
	mustMkdir(t, many)
	for i := range 300 {
		writeFile(t, many, fmt.Sprintf(".f%d", i), "")
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{many, pipe, filepath.Join(dir, "missing")} {
		answer := make(chan bool, 1)
		go func() { answer <- hasPythons(path) }()
		select {
		case got := <-answer:
			if got {
				t.Errorf("hasPythons(%s) = true, want false", path)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("hasPythons(%s) waits for the app", path)
		}
	}
	mustMkdir(t, filepath.Join(many, "cpython-3.99.0"))
	if !hasPythons(many) {
		t.Error("hasPythons misses the Python after many other files")
	}
}

// A uv step installs a Python only when no store the step can read has one, and
// never where a version that has run must not write.
func TestRunWithPythonStores(t *testing.T) {
	if !buildSandboxApplies() {
		t.Skip("no build sandbox on this platform")
	}
	const user, shared, own = "user", "shared", "own"
	for _, tc := range []struct {
		name       string
		newVersion bool
		installed  bool
		preferred  bool
		has        string // the store with a Python for the app
		want       []string
	}{
		{name: "new version", newVersion: true, installed: true, want: []string{shared}},
		{name: "new version, service user's store first", newVersion: true, preferred: true, want: []string{user, shared}},
		{name: "ran", installed: true, has: shared, want: []string{shared}},
		{name: "ran, needs another Python", installed: true, want: []string{shared, own}},
		{name: "ran, nothing installed", want: []string{own}},
		{name: "ran, service user's store first", installed: true, preferred: true, want: []string{user, shared, own}},
		{name: "ran, service user has it", installed: true, preferred: true, has: user, want: []string{user}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("UV_PYTHON_INSTALL_DIR", "")
			dir := filepath.Join(t.TempDir(), "demo", "versions", "1")
			mustMkdir(t, dir)
			stores := map[string]string{t.TempDir(): user, pythonInstallDir(dir): shared, filepath.Join(dir, ".uv-python"): own}
			preferred := ""
			for path, name := range stores {
				if name == user && tc.preferred {
					preferred = path
				}
				if name == shared && tc.installed {
					mustMkdir(t, filepath.Join(path, "cpython-3.99.0"))
				}
			}
			ctx, done := Params{BundleDir: dir, NewVersion: tc.newVersion}.stepContext(context.Background())
			defer done()

			var got []string
			_, err := runWithPythonStores(ctx, dir, []string{"uv", "sync"}, nil,
				func(ctx context.Context, d string, argv, _ []string) ([]byte, error) {
					store := stepPythonStore(ctx, d)
					name := stores[store.dir]
					got = append(got, name)
					writable := store.granted || name == own
					if noDownloads := strings.Join(argv, " ") == "uv sync --no-python-downloads"; noDownloads == writable {
						t.Errorf("%q with the %s store, which the step may write: %v", argv, name, writable)
					}
					if writable || name == tc.has {
						return nil, nil
					}
					return nil, errors.New("exit status 2")
				}, preferred)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("stores = %q, want %q", got, tc.want)
			}
		})
	}
}

// Out of time is not a missing Python.
func TestRunWithPythonStores_StopsWhenCancelled(t *testing.T) {
	if !buildSandboxApplies() {
		t.Skip("no build sandbox on this platform")
	}
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	_, err := runWithPythonStores(ctx, t.TempDir(), []string{"uv", "sync"}, nil,
		func(context.Context, string, []string, []string) ([]byte, error) {
			runs++
			cancel()
			return nil, os.ErrDeadlineExceeded
		}, t.TempDir())
	if runs != 1 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("%d runs, %v; want one run and its error", runs, err)
	}
}
