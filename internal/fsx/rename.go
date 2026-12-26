package fsx

import (
	"errors"
	"io/fs"
	"os"
)

// Rename moves path to newPath on the same filesystem, including a directory
// whose own permissions block the move.
//
// Giving a directory another parent rewrites its ".." entry, so the kernel
// refuses the move with EACCES when the directory lacks the owner write bit.
// Whoever owns the directory can take that bit away, an app from its own data
// directory for example. On a permission failure this restores owner rwx on
// path itself, when it is a directory, and retries once.
func Rename(path, newPath string) error {
	err := os.Rename(path, newPath)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	fi, serr := os.Lstat(path)
	if serr != nil || !fi.IsDir() || fi.Mode().Perm()&0o700 == 0o700 {
		return err
	}
	if cerr := os.Chmod(path, fi.Mode().Perm()|0o700); cerr != nil {
		return errors.Join(err, cerr)
	}
	return os.Rename(path, newPath)
}
