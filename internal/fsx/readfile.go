package fsx

import (
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// App-supplied code also decides what the server finds when it reads: a pipe
// makes an ordinary open wait for a writer that never comes, and a device or
// an enormous file never stops giving data. The functions here open only
// regular files, without waiting, and read no more than the caller can hold.

// ErrNotRegular reports a name that must be a regular file and is something
// else. A link counts as what it points to.
var ErrNotRegular = errors.New("not a regular file")

// ErrTooLarge reports a file that is larger than the caller reads.
var ErrTooLarge = errors.New("file too large")

// OpenRegular opens the regular file at path for reading.
func OpenRegular(path string) (*os.File, error) {
	return checkRegular(os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0))
}

// OpenRegularIn opens the regular file called name in dir for reading. A link
// that leaves dir is an error.
func OpenRegularIn(dir *os.Root, name string) (*os.File, error) {
	return checkRegular(dir.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK, 0))
}

func checkRegular(f *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", f.Name(), ErrNotRegular)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// ReadLimited reads all of f, which may hold at most limit bytes.
func ReadLimited(f *os.File, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: %w: more than %d bytes", f.Name(), ErrTooLarge, limit)
	}
	return data, nil
}
