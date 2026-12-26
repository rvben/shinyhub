package process_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/process"
)

// inTime fails the test when f has not returned after a time that is far more
// than it needs.
func inTime(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("reading the bundle did not end")
	}
}

// serverBundle returns the directory of a version in the server's layout.
func serverBundle(t *testing.T, apps, slug string) string {
	t.Helper()
	dir := filepath.Join(apps, slug, "versions", "v1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

const (
	staleProject = "[project]\nname = 'demo'\ndependencies = ['six', 'attrs']\n"
	staleLock    = "[[package]]\nname = 'demo'\nsource = { virtual = '.' }\n" +
		"[package.metadata]\nrequires-dist = [{ name = 'six' }]\n"
)

// An app can change the version it runs from, and the server compares the two
// files again when it starts that version.
func TestCheckLockCurrentLeavesFilesItCannotReadToUV(t *testing.T) {
	apps := t.TempDir()
	dir, other := serverBundle(t, apps, "app"), serverBundle(t, apps, "other")
	files := map[string]string{"pyproject.toml": staleProject, "uv.lock": staleLock}
	restore := func() {
		for name, content := range files {
			_ = os.Remove(filepath.Join(dir, name))
			writeBundleFile(t, dir, name, content)
			writeBundleFile(t, other, name, content)
		}
	}
	restore()
	if err := process.CheckLockCurrent(dir); !errors.Is(err, process.ErrStaleLock) {
		t.Fatalf("control: error = %v, want ErrStaleLock", err)
	}
	for file, content := range files {
		path := filepath.Join(dir, file)
		for name, plant := range map[string]func() error{
			"fifo": func() error { return syscall.Mkfifo(path, 0o644) },
			// The error of a stale lock lists what the files declare.
			"another app's file": func() error { return os.Symlink(filepath.Join(other, file), path) },
			"deeply nested keys": func() error {
				return os.WriteFile(path, []byte(content+"[x]\n"+strings.Repeat("a.", 8<<10)+"a = 1\n"), 0o644)
			},
			"too large": func() error {
				return os.WriteFile(path, []byte(content+"#"+strings.Repeat("x", 17<<20)), 0o644)
			},
		} {
			t.Run(file+" "+name, func(t *testing.T) {
				restore()
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := plant(); err != nil {
					t.Fatal(err)
				}
				inTime(t, func() {
					if err := process.CheckLockCurrent(dir); err != nil {
						t.Errorf("CheckLockCurrent = %.200v, want nil", err)
					}
				})
			})
		}
	}
}

// Groups that include each other name exponentially many requirements. What
// the groups declare is left out of the comparison, the rest is still compared.
func TestCheckLockFilesBoundsNestedDependencyGroups(t *testing.T) {
	groups := "[dependency-groups]\ng0 = ['six']\n"
	for i := 1; i < 60; i++ {
		groups += fmt.Sprintf("g%d = [{include-group = 'g%d'}, {include-group = 'g%d'}]\n", i, i-1, i-1)
	}
	inTime(t, func() {
		if err := process.CheckLockFiles([]byte(staleProject+groups), []byte(staleLock)); !errors.Is(err, process.ErrStaleLock) || strings.Contains(err.Error(), "group") {
			t.Errorf("error = %v, want ErrStaleLock over the project's own dependencies", err)
		}
	})
}

func TestReadRequirementsIndexIsBounded(t *testing.T) {
	const extra = "--extra-index-url https://a.example/simple\n"
	plants := map[string]func(t *testing.T, dir string){
		"fifo": func(t *testing.T, dir string) {
			if err := syscall.Mkfifo(filepath.Join(dir, "requirements.txt"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"large file": func(t *testing.T, dir string) {
			writeBundleFile(t, dir, "requirements.txt", extra+strings.Repeat("six\n", 5<<20))
		},
		"large file included often": func(t *testing.T, dir string) {
			writeBundleFile(t, dir, "big.txt", strings.Repeat("six\n", 1<<20))
			writeBundleFile(t, dir, "requirements.txt", extra+strings.Repeat("-r big.txt\n", 20))
		},
		"many missing includes": func(t *testing.T, dir string) {
			writeBundleFile(t, dir, "requirements.txt", extra+strings.Repeat("-r missing.txt\n", 5000))
		},
		"long value": func(t *testing.T, dir string) {
			writeBundleFile(t, dir, "requirements.txt", "--extra-index-url https://a.example/"+strings.Repeat("x", 200<<10)+"\n")
		},
		"value that expands": func(t *testing.T, dir string) {
			writeBundleFile(t, dir, "requirements.txt", "--extra-index-url https://a.example/"+strings.Repeat("${LONG}", 1000)+"\n")
		},
		"many options": func(t *testing.T, dir string) {
			var b strings.Builder
			for i := range 20000 {
				fmt.Fprintf(&b, "--extra-index-url https://a.example/%d\n", i)
			}
			writeBundleFile(t, dir, "requirements.txt", b.String())
		},
	}
	long := "LONG=secret" + strings.Repeat("v", 1<<10)
	for name, plant := range plants {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plant(t, dir)
			inTime(t, func() {
				idx, err := process.ReadRequirementsIndex(dir, []string{long})
				if err == nil {
					t.Errorf("no error; %d indexes", len(idx.Indexes))
				} else if len(err.Error()) > 1<<10 || strings.Contains(err.Error(), "secret") {
					t.Errorf("the error repeats the value: %.200s", err)
				}
			})
		})
	}
}

// A requirements file with nothing but continued lines is one logical line.
func TestReadRequirementsIndexReadsManyContinuedLines(t *testing.T) {
	dir := t.TempDir()
	writeBundleFile(t, dir, "requirements.txt", strings.Repeat("\\\n", 4<<20)+"-i \\\r\nhttps://a.example/simple \\")
	inTime(t, func() {
		idx, err := process.ReadRequirementsIndex(dir, nil)
		if err != nil || idx.DefaultIndex != "https://a.example/simple" {
			t.Errorf("DefaultIndex = %q, err = %v", idx.DefaultIndex, err)
		}
	})
}

func TestEnsureProjectRefusesRequirementsItCannotRead(t *testing.T) {
	apps := t.TempDir()
	other := filepath.Join(serverBundle(t, apps, "other"), "requirements.txt")
	if err := os.WriteFile(other, []byte("shiny\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func(path string) error{
		"fifo":               func(path string) error { return syscall.Mkfifo(path, 0o644) },
		"another app's file": func(path string) error { return os.Symlink(other, path) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := serverBundle(t, t.TempDir(), "app")
			if err := plant(filepath.Join(dir, "requirements.txt")); err != nil {
				t.Fatal(err)
			}
			run := func(context.Context, string, []string, []string) ([]byte, error) {
				t.Error("a build step ran")
				return nil, nil
			}
			inTime(t, func() {
				if err := process.EnsureProject(context.Background(), dir, nil, run); err == nil {
					t.Error("no error")
				}
			})
		})
	}
}

// A profile that cannot be read brings up no library of renv's own.
func TestInterposedRLibraryReadsOnlyARegularProfile(t *testing.T) {
	apps := t.TempDir()
	other := filepath.Join(serverBundle(t, apps, "other"), ".Rprofile")
	if err := os.WriteFile(other, []byte("renv::activate()\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func(path string) error{
		"fifo":               func(path string) error { return syscall.Mkfifo(path, 0o644) },
		"another app's file": func(path string) error { return os.Symlink(other, path) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := serverBundle(t, t.TempDir(), "app")
			writeBundleFile(t, dir, "renv.lock", "{}\n")
			if err := plant(filepath.Join(dir, ".Rprofile")); err != nil {
				t.Fatal(err)
			}
			inTime(t, func() {
				if process.InterposedRLibrary(dir) == "" {
					t.Error("the profile was read")
				}
			})
		})
	}
}
