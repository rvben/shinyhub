package fsx

import (
	"errors"
	"io/fs"
	"path/filepath"
)

// WalkLive is filepath.WalkDir for a tree that other processes keep writing.
// WalkDir lists a directory before it visits the entries, so an entry deleted
// in between surfaces as a not-exist error and, passed on, ends the walk with
// everything after it unvisited. WalkLive skips such an entry and continues,
// whether the walk itself or fn (through d.Info, say) ran into it. A missing
// root is an empty tree. Every other error ends the walk and is returned, and
// fn can return fs.SkipDir and fs.SkipAll as with WalkDir.
func WalkLive(root string, fn func(path string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil {
			err = fn(path, d)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}
