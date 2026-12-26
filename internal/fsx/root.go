package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// The server and app-supplied code (build steps, hooks, the app itself) write
// into the same directories. A path the server built can therefore name
// something else by the time the server uses it: the code may have put a
// symlink at the final name or at a directory on the way to it. The functions
// here reach an entry through directories that are held open and are known not
// to be links, so a link can never send a server-owned write, or a removal,
// out of the tree it belongs to.

// ErrNotDirectory reports a name that must be a real directory and is
// something else, a symlink to a directory included.
var ErrNotDirectory = errors.New("not a directory")

// OpenDir opens the directory at path, which must not itself be a symlink.
// The directories above path are the caller's to trust.
func OpenDir(path string) (*os.Root, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	parent, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	return OpenDirIn(parent, filepath.Base(abs))
}

// OpenDirIn opens the directory called name in parent, which must not be a
// symlink. os.Root itself follows a link that stays inside parent, so the
// directory that was opened is compared with the entry that has the name. The
// entry is looked at first because opening a FIFO would block.
func OpenDirIn(parent *os.Root, name string) (*os.Root, error) {
	entry, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !entry.IsDir() {
		return nil, fmt.Errorf("%s: %w", name, ErrNotDirectory)
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat(".")
	if err == nil && !os.SameFile(entry, opened) {
		err = fmt.Errorf("%s: %w: replaced while it was opened", name, ErrNotDirectory)
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// EnsureDirIn opens the directory called name in parent, creating it when
// nothing has that name. Like OpenDirIn it refuses anything but a real
// directory.
func EnsureDirIn(parent *os.Root, name string, perm fs.FileMode) (*os.Root, error) {
	if err := parent.Mkdir(name, perm); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return OpenDirIn(parent, name)
}

// createAttempts bounds how often CreateFile starts over when something else
// takes the name between its removal and its creation.
const createAttempts = 10

// CreateFile creates an empty regular file called name in dir and opens it for
// writing. Whatever has the name already (a file, a link, a directory) is
// removed first, never written to or followed.
func CreateFile(dir *os.Root, name string, perm fs.FileMode) (*os.File, error) {
	var err error
	for range createAttempts {
		if err = dir.RemoveAll(name); err != nil {
			return nil, err
		}
		var f *os.File
		if f, err = dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm); err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, err
}

// WriteFile writes data to a new file called name in dir, replacing whatever
// has the name the way CreateFile does.
func WriteFile(dir *os.Root, name string, data []byte, perm fs.FileMode) error {
	f, err := CreateFile(dir, name, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
