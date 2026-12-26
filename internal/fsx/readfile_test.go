package fsx_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/fsx"
)

// within fails the test when f does not return, as when opening a FIFO waits
// for a writer.
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("did not return")
	}
}

func TestOpenRegularTakesOnlyRegularFiles(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	if err := os.WriteFile(path("file"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path("dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path("fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"link": "file", "dir link": "dir", "fifo link": "fifo", "device link": "/dev/zero", "dangling link": "missing",
	} {
		if err := os.Symlink(target, path(link)); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for name, want := range map[string]error{
		"file": nil, "link": nil,
		"dir": fsx.ErrNotRegular, "dir link": fsx.ErrNotRegular,
		"fifo": fsx.ErrNotRegular, "fifo link": fsx.ErrNotRegular,
		"device link": fsx.ErrNotRegular,
		"missing":     fs.ErrNotExist, "dangling link": fs.ErrNotExist,
	} {
		check := func(kind string, open func() (*os.File, error), want error) {
			t.Run(kind+" "+name, func(t *testing.T) {
				within(t, func() {
					f, err := open()
					if err == nil {
						defer f.Close()
					}
					if !errors.Is(err, want) {
						t.Errorf("error = %v, want %v", err, want)
						return
					}
					if want != nil {
						return
					}
					if data, err := fsx.ReadLimited(f, 7); err != nil || string(data) != "content" {
						t.Errorf("read %q, %v", data, err)
					}
				})
			})
		}
		check("path", func() (*os.File, error) { return fsx.OpenRegular(path(name)) }, want)
		if name != "device link" {
			check("root", func() (*os.File, error) { return fsx.OpenRegularIn(root, name) }, want)
		}
	}
	if f, err := fsx.OpenRegularIn(root, "device link"); err == nil {
		f.Close()
		t.Error("OpenRegularIn followed a link out of the directory")
	}
}

func TestReadLimitedRefusesALargerFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, make([]byte, 9), 0o644); err != nil {
		t.Fatal(err)
	}
	for limit, want := range map[int64]error{0: fsx.ErrTooLarge, 8: fsx.ErrTooLarge, 9: nil, 10: nil} {
		f, err := fsx.OpenRegular(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := fsx.ReadLimited(f, limit)
		f.Close()
		if !errors.Is(err, want) || (want == nil) != (len(data) == 9) {
			t.Errorf("limit %d: read %d bytes, error %v, want %v", limit, len(data), err, want)
		}
	}
}
