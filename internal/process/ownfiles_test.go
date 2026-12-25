package process

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/sandbox"
)

// linkedVersion returns a version directory whose .venv holds a package file
// that is linked from outside it, and the outside path of that file.
func linkedVersion(t *testing.T) (dir, name, shared string) {
	t.Helper()
	base := t.TempDir()
	dir = filepath.Join(base, "apps", "demo", "versions", "1")
	name = filepath.Join(dir, ".venv", "lib", "pkg", "__init__.py")
	shared = filepath.Join(base, "cache", "pkg", "__init__.py")
	writeOwnFile(t, shared, "shared = 1\n", 0o644)
	mustMkdirAll(t, filepath.Dir(name))
	mustLink(t, shared, name)
	return dir, name, shared
}

func writeOwnFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func mustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustLink(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Link(from, to); err != nil {
		t.Fatal(err)
	}
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(ai, bi)
}

func TestSeparatePackageFiles(t *testing.T) {
	dir, name, shared := linkedVersion(t)
	compiled := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chmod(shared, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(shared, compiled, compiled); err != nil {
		t.Fatal(err)
	}
	// A copy that a stopped server left behind.
	writeOwnFile(t, name+".shinyhub-copy", "half", 0o600)
	// A file the version links to its own cache.
	ownCache := filepath.Join(dir, ".uv-cache", "archive", "own.py")
	own := filepath.Join(dir, ".venv", "lib", "own.py")
	writeOwnFile(t, ownCache, "own = 1\n", 0o644)
	mustLink(t, ownCache, own)
	python := filepath.Join(dir, ".venv", "bin", "python")
	mustMkdirAll(t, filepath.Dir(python))
	if err := os.Symlink(shared, python); err != nil {
		t.Fatal(err)
	}

	SeparatePackageFiles(dir)

	if sameFile(t, name, shared) {
		t.Error("the version still shares a package file with the cache")
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o555 || !info.ModTime().Equal(compiled) {
		t.Errorf("copy has mode %v and time %v, want %v and %v", info.Mode().Perm(), info.ModTime(), os.FileMode(0o555), compiled)
	}
	if body, err := os.ReadFile(name); err != nil || string(body) != "shared = 1\n" {
		t.Errorf("copy holds %q, %v", body, err)
	}
	if !sameFile(t, own, ownCache) {
		t.Error("a file linked only to the version's own cache was copied")
	}
	if target, err := os.Readlink(python); err != nil || target != shared {
		t.Errorf("symlink now points to %q, %v", target, err)
	}
	entries, err := os.ReadDir(filepath.Dir(name))
	if err != nil || len(entries) != 1 {
		t.Errorf("package dir holds %v, %v; want only the package file", entries, err)
	}

	// The packages of a directory are walked once.
	later := filepath.Join(dir, ".venv", "lib", "later.py")
	mustLink(t, shared, later)
	SeparatePackageFiles(dir)
	if !sameFile(t, later, shared) {
		t.Error("the version was walked a second time")
	}
}

// A file with links both in the version's cache and outside is still shared.
func TestSeparatePackageFiles_LinkedInsideAndOutside(t *testing.T) {
	dir, name, shared := linkedVersion(t)
	cached := filepath.Join(dir, ".uv-cache", "archive", "pkg.py")
	mustMkdirAll(t, filepath.Dir(cached))
	mustLink(t, shared, cached)
	SeparatePackageFiles(dir)
	for _, path := range []string{name, cached} {
		if sameFile(t, path, shared) {
			t.Errorf("%s is still shared", path)
		}
	}
}

// SeparateFiles is for what a command linked anywhere in the version, also after
// SeparatePackageFiles is done with it.
func TestSeparateFiles(t *testing.T) {
	dir, _, shared := linkedVersion(t)
	SeparatePackageFiles(dir)
	hidden := filepath.Join(dir, "vendor", "pkg.py")
	mustMkdirAll(t, filepath.Dir(hidden))
	mustLink(t, shared, hidden)
	own, ownLink := filepath.Join(dir, "own.txt"), filepath.Join(dir, "sub", "own.txt")
	writeOwnFile(t, own, "own", 0o644)
	mustMkdirAll(t, filepath.Dir(ownLink))
	mustLink(t, own, ownLink)

	if err := SeparateFiles(dir); err != nil {
		t.Fatal(err)
	}
	if sameFile(t, hidden, shared) {
		t.Error("a file outside the package directories is still shared")
	}
	if body, err := os.ReadFile(hidden); err != nil || string(body) != "shared = 1\n" {
		t.Errorf("copy = %q (%v), want the content of the shared file", body, err)
	}
	if !sameFile(t, own, ownLink) {
		t.Error("two names of the version's own file were separated")
	}
}

func TestSeparatePackageFiles_RetriesAfterFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	dir, name, shared := linkedVersion(t)
	second := filepath.Join(dir, ".venv", "lib", "zz", "second.py")
	mustMkdirAll(t, filepath.Dir(second))
	mustLink(t, shared, second)
	if err := os.Chmod(filepath.Dir(name), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(name), 0o755) })

	SeparatePackageFiles(dir)
	if !sameFile(t, name, shared) {
		t.Fatal("the test expects a file that cannot be replaced")
	}
	if sameFile(t, second, shared) {
		t.Error("one file that cannot be replaced kept the next one shared")
	}

	if err := os.Chmod(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	SeparatePackageFiles(dir)
	if sameFile(t, name, shared) {
		t.Error("a failed separation was not tried again")
	}
}

// The app can write to its version, so .venv can be a symlink to another app.
func TestSeparatePackageFiles_StaysInsideTheVersion(t *testing.T) {
	other, otherFile, shared := linkedVersion(t)
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(other, ".venv"), filepath.Join(dir, ".venv")); err != nil {
		t.Fatal(err)
	}
	SeparatePackageFiles(dir)
	if !sameFile(t, otherFile, shared) {
		t.Error("a file outside the version was replaced")
	}
	SeparatePackageFiles(filepath.Join(dir, "missing"))
}

// The app can still run while its version is separated for another start.
func TestReplaceByCopy_FileReplacedAfterTheWalk(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(path string) error
	}{
		{"by a FIFO", func(path string) error { return syscall.Mkfifo(path, 0o644) }},
		{"by another file", func(path string) error { return os.WriteFile(path, []byte("own = 1\n"), 0o644) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, path, _ := linkedVersion(t)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })
			name, err := filepath.Rel(dir, path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := root.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := tc.replace(path); err != nil {
				t.Fatal(err)
			}
			replaced, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { result <- replaceByCopy(root, name, info) }()
			select {
			case err := <-result:
				if err == nil {
					t.Error("copied a file that is not the one found by the walk")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("still waiting for the replacement to be written to")
			}
			if now, err := os.Lstat(path); err != nil || !os.SameFile(now, replaced) {
				t.Errorf("the replacement is gone: %v", err)
			}
		})
	}
}

// Replicas, wakes, rollbacks and scheduled jobs all start through sandboxed.
func TestSandboxed_SeparatesPackageFiles(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no sandbox on this platform")
	}
	dir, name, shared := linkedVersion(t)
	r := NewNativeRuntime()
	r.SetIsolation(sandbox.LevelStandard)
	if _, _, _, err := r.sandboxed(StartParams{Dir: dir, Command: []string{"sh", "-c", "true"}}); err != nil {
		t.Fatal(err)
	}
	if sameFile(t, name, shared) {
		t.Error("the app starts with a package file it shares with other apps")
	}
}
