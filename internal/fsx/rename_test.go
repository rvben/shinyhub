package fsx

import (
	"os"
	"path/filepath"
	"testing"
)

// A directory its owner made read-only can still be moved to another parent,
// with what it holds.
func TestRenameMovesReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root is not bound by directory permissions")
	}
	root := t.TempDir()
	src, parent := filepath.Join(root, "src"), filepath.Join(root, "parent")
	for _, dir := range []string{src, parent} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(src, 0o755) })

	dst := filepath.Join(parent, "dst")
	if err := Rename(src, dst); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "file")); err != nil {
		t.Errorf("moved directory: %v", err)
	}
}

// A refusal of the containing directory is not Rename's to lift.
func TestRenameLeavesParentPermissionsAlone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root is not bound by directory permissions")
	}
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	src := filepath.Join(parent, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	if err := Rename(src, filepath.Join(root, "dst")); err == nil {
		t.Fatal("Rename moved an entry out of a read-only directory")
	}
	if fi, err := os.Stat(parent); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("parent mode = %v (%v), want it unchanged", fi.Mode(), err)
	}
}
