package backup

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// archiveTree runs addTree over root and returns the archived file contents.
func archiveTree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	original, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := addTree(tw, root, "app-data/", original, nil); err != nil {
		t.Fatalf("addTree: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	got := map[string][]byte{}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = body
	}
}

// An app keeps writing its data while it is archived. Whatever happens to one
// file between the size going into its header and its bytes being read, the
// rest of the tree must still be archived.
func TestAddTreeSurvivesAppWrites(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(path string) error
		want   []byte // nil: absent from the archive
	}{
		"file grows": {
			func(p string) error { return os.WriteFile(p, []byte("0123456789+more"), 0o644) },
			[]byte("0123456789"),
		},
		"file shrinks": {
			func(p string) error { return os.Truncate(p, 4) },
			[]byte("0123\x00\x00\x00\x00\x00\x00"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			live := filepath.Join(root, "live.csv")
			for p, body := range map[string]string{live: "0123456789", filepath.Join(root, "z.csv"): "kept"} {
				if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			testHookAfterFileHeader = func(src string) {
				if src == live {
					if err := tc.change(live); err != nil {
						t.Error(err)
					}
				}
			}
			t.Cleanup(func() { testHookAfterFileHeader = nil })
			got := archiveTree(t, root)
			if !bytes.Equal(got["app-data/live.csv"], tc.want) {
				t.Errorf("live.csv = %q, want %q", got["app-data/live.csv"], tc.want)
			}
			if string(got["app-data/z.csv"]) != "kept" {
				t.Errorf("the file after it was not archived: %q", got["app-data/z.csv"])
			}
		})
	}
}

func TestAddTreeSkipsVanishedEntries(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "gone-dir", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a", "gone-dir/inner", "gone-file", "z"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testHookAfterFileHeader = func(src string) {
		if filepath.Base(src) == "a" {
			_ = os.RemoveAll(filepath.Join(root, "gone-dir"))
			_ = os.Remove(filepath.Join(root, "gone-file"))
		}
	}
	t.Cleanup(func() { testHookAfterFileHeader = nil })
	got := archiveTree(t, root)
	if len(got) != 2 || string(got["app-data/a"]) != "a" || string(got["app-data/z"]) != "z" {
		t.Errorf("archived %q, want exactly a and z", got)
	}
}

// A root that existed when the backup started must not become an empty tree.
func TestAddTreeStillFailsWhenTheRootVanishes(t *testing.T) {
	root := filepath.Join(t.TempDir(), "app-data")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := addTree(tar.NewWriter(io.Discard), root, "app-data/", original, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want not-exist", err)
	}
}

// Losing the root halfway, as when its volume is unmounted, makes every
// remaining entry look like one the app deleted.
func TestAddTreeFailsWhenTheRootVanishesMidWalk(t *testing.T) {
	root := filepath.Join(t.TempDir(), "app-data")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a", "z"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	original, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	testHookAfterFileHeader = func(string) { _ = os.RemoveAll(root) }
	t.Cleanup(func() { testHookAfterFileHeader = nil })
	if err := addTree(tar.NewWriter(io.Discard), root, "app-data/", original, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want not-exist", err)
	}
}

// An app can swap a file for a link or a pipe right after the walk saw it. The
// link's target may lie outside the tree, a link inside it would archive one
// file under another's name, and opening a pipe waits for a writer.
func TestAddTreeLeavesOutAFileReplacedByALinkOrPipe(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside the tree"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, replace := range map[string]func(p string) error{
		"symlink":                 func(p string) error { return os.Symlink(outside, p) },
		"symlink inside the tree": func(p string) error { return os.Symlink("z.csv", p) },
		"pipe":                    func(p string) error { return syscall.Mkfifo(p, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			live := filepath.Join(root, "live.csv")
			for _, p := range []string{live, filepath.Join(root, "z.csv")} {
				if err := os.WriteFile(p, []byte("kept"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			testHookBeforeFileOpen = func(src string) {
				if src != live {
					return
				}
				if err := os.Remove(live); err != nil {
					t.Error(err)
				}
				if err := replace(live); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { testHookBeforeFileOpen = nil })
			done := make(chan map[string][]byte, 1)
			go func() { done <- archiveTree(t, root) }()
			select {
			case got := <-done:
				if len(got) != 1 || string(got["app-data/z.csv"]) != "kept" {
					t.Errorf("archived %q, want only z.csv", got)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the backup is still waiting on the replaced file")
			}
		})
	}
}

// swapForLink replaces the directory dir with a symlink to target, keeping
// the directory itself at moved.
func swapForLink(t *testing.T, dir, moved, target string) {
	t.Helper()
	if err := os.Rename(dir, moved); err != nil {
		t.Error(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Error(err)
	}
}

// liveTreeWithSwapTargets builds root/sub/live.csv, root/z.csv and two
// directories holding a live.csv of their own, one outside the tree and one
// inside it, that an app could point a link at.
func liveTreeWithSwapTargets(t *testing.T) (root string, targets map[string]string) {
	t.Helper()
	root = t.TempDir()
	outside := t.TempDir()
	inside := filepath.Join(root, "a-other")
	for p, body := range map[string]string{
		filepath.Join(root, "sub", "live.csv"): "app data",
		filepath.Join(root, "z.csv"):           "kept",
		filepath.Join(outside, "live.csv"):     "CONTROLLER SECRET",
		filepath.Join(inside, "live.csv"):      "other app data",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root, map[string]string{"outside the tree": outside, "inside the tree": inside}
}

// An app can swap a directory for a link to anywhere after the walk saw it.
// Opening a file below it by path then follows the link, so the archive must
// hold the file the walk found, never the one the link leads to.
func TestAddTreeDoesNotFollowAParentReplacedByALink(t *testing.T) {
	for _, name := range []string{"outside the tree", "inside the tree"} {
		t.Run(name, func(t *testing.T) {
			root, targets := liveTreeWithSwapTargets(t)
			sub := filepath.Join(root, "sub")
			live := filepath.Join(sub, "live.csv")
			testHookBeforeFileOpen = func(src string) {
				if src == live {
					swapForLink(t, sub, filepath.Join(root, "moved"), targets[name])
				}
			}
			t.Cleanup(func() { testHookBeforeFileOpen = nil })
			got := archiveTree(t, root)
			if body, ok := got["app-data/sub/live.csv"]; ok && string(body) != "app data" {
				t.Errorf("sub/live.csv = %q, want the file the walk found or nothing", body)
			}
			if string(got["app-data/z.csv"]) != "kept" {
				t.Errorf("the file after it was not archived: %q", got["app-data/z.csv"])
			}
		})
	}
}

// The same swap can land between the walk seeing a directory and listing it.
// Listing it by path then archives the directory the link leads to.
func TestAddTreeDoesNotDescendIntoADirectoryReplacedByALink(t *testing.T) {
	for _, name := range []string{"outside the tree", "inside the tree"} {
		t.Run(name, func(t *testing.T) {
			root, targets := liveTreeWithSwapTargets(t)
			sub := filepath.Join(root, "sub")
			testHookBeforeDirOpen = func(dir string) {
				if dir == sub {
					swapForLink(t, sub, filepath.Join(root, "moved"), targets[name])
				}
			}
			t.Cleanup(func() { testHookBeforeDirOpen = nil })
			got := archiveTree(t, root)
			if body, ok := got["app-data/sub/live.csv"]; ok && string(body) != "app data" {
				t.Errorf("sub/live.csv = %q, want the file the walk found or nothing", body)
			}
			if string(got["app-data/z.csv"]) != "kept" {
				t.Errorf("the file after it was not archived: %q", got["app-data/z.csv"])
			}
		})
	}
}
