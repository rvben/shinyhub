package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/rvben/shinyhub/internal/fsx"
)

func TestReadBundleFile(t *testing.T) {
	root := t.TempDir()
	mine := filepath.Join(root, "mine", "versions", "v1")
	other := filepath.Join(root, "other", "versions", "v1")
	project := filepath.Join(root, "project")
	for _, dir := range []string{mine, other, project} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("content"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("file", filepath.Join(dir, "inner")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(other, "file"), filepath.Join(dir, "outer")); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		dir, name string
		limit     int64
		want      error // any error for errAny
	}{
		{mine, "file", 7, nil},
		{mine, "file", 6, fsx.ErrTooLarge},
		{mine, "inner", 7, nil},
		{mine, "outer", 7, errAny},
		{mine, "fifo", 7, fsx.ErrNotRegular},
		{mine, "missing", 7, fs.ErrNotExist},
		{filepath.Join(root, "missing", "versions", "v1"), "file", 7, fs.ErrNotExist},
		{project, "file", 7, nil},
		{project, "inner", 7, nil},
		{project, "outer", 7, nil},
		{project, "fifo", 7, fsx.ErrNotRegular},
		{project, "missing", 7, fs.ErrNotExist},
		{filepath.Join(root, "missing"), "file", 7, fs.ErrNotExist},
	} {
		data, err := ReadBundleFile(c.dir, c.name, c.limit)
		if c.want == errAny {
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s in %s: read %q, error %v, want it refused", c.name, c.dir, data, err)
			}
			continue
		}
		if !errors.Is(err, c.want) || (c.want == nil) != (string(data) == "content") {
			t.Errorf("%s in %s: read %q, error %v, want %v", c.name, c.dir, data, err, c.want)
		}
	}
}

var errAny = errors.New("any error")
