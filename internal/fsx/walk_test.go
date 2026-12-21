package fsx_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rvben/shinyhub/internal/fsx"
)

func writeTree(t *testing.T, files ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range files {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// Entries are listed per directory before they are visited, so removing later
// siblings from the first callback reproduces a writer deleting files mid-walk.
func TestWalkLiveContinuesPastVanishedEntries(t *testing.T) {
	root := writeTree(t, "a", "gone-dir/inner", "gone-file", "z")
	var sized []string
	err := fsx.WalkLive(root, func(path string, d fs.DirEntry) error {
		if d.Name() == "a" {
			if err := os.RemoveAll(filepath.Join(root, "gone-dir")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(root, "gone-file")); err != nil {
				t.Fatal(err)
			}
		}
		if d.IsDir() {
			return nil
		}
		if _, err := d.Info(); err != nil {
			return err
		}
		sized = append(sized, d.Name())
		return nil
	})
	if err != nil {
		t.Fatalf("WalkLive: %v", err)
	}
	if want := []string{"a", "z"}; !slices.Equal(sized, want) {
		t.Errorf("visited %v, want %v", sized, want)
	}
}

func TestWalkLiveMissingRootIsEmpty(t *testing.T) {
	err := fsx.WalkLive(filepath.Join(t.TempDir(), "never"), func(string, fs.DirEntry) error {
		t.Error("callback ran for a missing root")
		return nil
	})
	if err != nil {
		t.Errorf("missing root: %v", err)
	}
}

func TestWalkLiveReportsOtherErrors(t *testing.T) {
	root := writeTree(t, "a")
	want := errors.New("stop")
	if err := fsx.WalkLive(root, func(string, fs.DirEntry) error { return want }); !errors.Is(err, want) {
		t.Errorf("err = %v, want the callback's error", err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := fsx.WalkLive(root, func(string, fs.DirEntry) error { return nil }); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("err = %v, want a permission error for an unreadable directory", err)
	}
}
