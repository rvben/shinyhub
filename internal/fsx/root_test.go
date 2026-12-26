package fsx_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/rvben/shinyhub/internal/fsx"
)

// tree makes a directory the server writes to and, next to it, a directory
// with a file no write or removal may reach.
func tree(t *testing.T) (dir, outside, victim string) {
	t.Helper()
	root := t.TempDir()
	dir, outside = filepath.Join(root, "bundle"), filepath.Join(root, "outside")
	for _, d := range []string{dir, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	victim = filepath.Join(outside, "file")
	if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, outside, victim
}

func openDir(t *testing.T, path string) *os.Root {
	t.Helper()
	dir, err := fsx.OpenDir(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	return dir
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Errorf("%s = %q, %v; want %q", path, got, err, want)
	}
}

func TestWriteFileReplacesWhateverHasTheName(t *testing.T) {
	for name, plant := range map[string]func(path, victim string) error{
		"nothing":       func(string, string) error { return nil },
		"regular file":  func(path, _ string) error { return os.WriteFile(path, []byte("longer than the new content"), 0o600) },
		"symlink":       func(path, victim string) error { return os.Symlink(victim, path) },
		"inner symlink": func(path, _ string) error { return os.Symlink("app.py", path) },
		"dangling link": func(path, victim string) error { return os.Symlink(victim+"-new", path) },
		"hard link":     func(path, victim string) error { return os.Link(victim, path) },
		"fifo":          func(path, _ string) error { return syscall.Mkfifo(path, 0o600) },
		"directory": func(path, _ string) error {
			return os.MkdirAll(filepath.Join(path, "nested"), 0o755)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, outside, victim := tree(t)
			app := filepath.Join(dir, "app.py")
			if err := os.WriteFile(app, []byte("app"), 0o644); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "marker")
			if err := plant(path, victim); err != nil {
				t.Fatal(err)
			}
			if err := fsx.WriteFile(openDir(t, dir), "marker", []byte("new"), 0o644); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				t.Fatalf("marker = %v, %v; want a regular file", info, err)
			}
			assertContent(t, path, "new")
			assertContent(t, victim, "original")
			assertContent(t, app, "app")
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
				t.Errorf("outside holds %v, %v; want only its own file", entries, err)
			}
		})
	}
}

func TestOpenDirRefusesEverythingButARealDirectory(t *testing.T) {
	dir, outside, victim := tree(t)
	for name, plant := range map[string]func(path string) error{
		"link to a directory": func(path string) error { return os.Symlink(outside, path) },
		"link inside":         func(path string) error { return os.Symlink("real", path) },
		"link to a file":      func(path string) error { return os.Symlink(victim, path) },
		"fifo":                func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"file":                func(path string) error { return os.WriteFile(path, nil, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Mkdir(filepath.Join(dir, "real"), 0o755)
			path := filepath.Join(dir, "sub")
			t.Cleanup(func() { _ = os.Remove(path) })
			if err := plant(path); err != nil {
				t.Fatal(err)
			}
			if d, err := fsx.OpenDir(path); !errors.Is(err, fsx.ErrNotDirectory) {
				t.Errorf("OpenDir = %v, %v; want ErrNotDirectory", d, err)
			}
			if d, err := fsx.EnsureDirIn(openDir(t, dir), "sub", 0o755); !errors.Is(err, fsx.ErrNotDirectory) {
				t.Errorf("EnsureDirIn = %v, %v; want ErrNotDirectory", d, err)
			}
		})
	}
	if _, err := fsx.OpenDir(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("absent directory: %v, want ErrNotExist", err)
	}
}

// A directory that is held open stays the one it was when something else takes
// its name.
func TestHeldDirectoryKeepsWritesWhenItsNameIsTaken(t *testing.T) {
	dir, outside, _ := tree(t)
	held := openDir(t, dir)
	moved := dir + "-moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	if err := fsx.WriteFile(held, "marker", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(moved, "marker"), "new")
	if _, err := os.Lstat(filepath.Join(outside, "marker")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the write reached the directory that took the name: %v", err)
	}
}

func TestRemoveAllInRemovesALinkAndNotItsTarget(t *testing.T) {
	skipIfRoot(t)
	dir, outside, victim := tree(t)
	locked := filepath.Join(dir, "build", "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "build", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o755) })
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := fsx.RemoveAllIn(openDir(t, dir), "build"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "build")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("build is still there: %v", err)
	}
	assertContent(t, victim, "original")
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Errorf("mode of the link's target = %v, %v; want it unchanged", info, err)
	}
}
