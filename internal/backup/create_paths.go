package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
)

// Capture source identities before the snapshot. A directory that goes
// missing during backup is different from one that never existed.
type backupPaths struct {
	destination string
	database    os.FileInfo
	apps, data  os.FileInfo
}

func checkBackupPaths(cfg *config.Config, outPath string) (backupPaths, error) {
	var paths backupPaths
	out, err := archiveDestination(outPath)
	if err != nil {
		return paths, err
	}
	paths.destination = out
	dest, err := os.Lstat(out)
	if err != nil && !os.IsNotExist(err) {
		return paths, err
	}
	if dest != nil && !dest.Mode().IsRegular() {
		return paths, fmt.Errorf("--out %q must name a regular file or a new file", outPath)
	}
	if !db.IsPostgresDSN(cfg.Database.DSN) {
		paths.database, err = checkSQLitePaths(cfg.Database.DSN, out, dest)
		if err != nil {
			return paths, err
		}
	}
	paths.apps, err = checkStorageRoot(cfg.Storage.AppsDir, out)
	if err != nil {
		return paths, err
	}
	paths.data, err = checkStorageRoot(cfg.Storage.AppDataDir, out)
	return paths, err
}

// Getwd can report a symlink from PWD. Preserve ".." until EvalSymlinks
// has followed that link, just as opening a relative path does.
func physicalPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(os.PathSeparator) + path
	}
	return filepath.EvalSymlinks(path)
}

// Only the parent must already exist. Rename replaces the final entry.
func archiveDestination(outPath string) (string, error) {
	dir, name := filepath.Split(outPath)
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("--out %q must name a file", outPath)
	}
	dir, err := physicalPath(dir)
	if err != nil {
		return "", fmt.Errorf("resolve --out %q: %w", outPath, err)
	}
	return filepath.Join(dir, name), nil
}

// Opening a missing SQLite file creates a database. Check the source before
// opening it, and reserve recovery files even while no writer is active.
func checkSQLitePaths(dsn, out string, dest os.FileInfo) (os.FileInfo, error) {
	path, ok := dbFilePath(dsn)
	if !ok {
		return nil, fmt.Errorf("database is in-memory; nothing to back up")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat SQLite database: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return nil, fmt.Errorf("SQLite database %q must be a non-empty regular file", path)
	}
	realDB, err := physicalPath(path)
	if err != nil {
		return nil, err
	}
	if os.SameFile(fi, dest) {
		return nil, fmt.Errorf("--out %q would replace SQLite database %q", out, path)
	}
	dbDir, err := os.Stat(filepath.Dir(realDB))
	if err != nil {
		return nil, err
	}
	outDir, err := os.Stat(filepath.Dir(out))
	if err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		sidecar := realDB + suffix
		// Two mounts of the same directory have different absolute paths.
		// Reserve the name there even before SQLite creates the file.
		reserved := os.SameFile(dbDir, outDir) && strings.EqualFold(filepath.Base(out), filepath.Base(sidecar))
		var info os.FileInfo
		if dest != nil {
			info, err = os.Stat(sidecar)
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
		if reserved || os.SameFile(info, dest) {
			return nil, fmt.Errorf("--out %q conflicts with SQLite recovery file %q", out, sidecar)
		}
	}
	return fi, nil
}

// SQLite interprets URI options itself. Even an existing file can be
// named by a URI that actually opens an in-memory database.
func openedSQLitePath(store *db.Store, expected os.FileInfo) (string, error) {
	var path string
	if err := store.DB().QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
		return "", fmt.Errorf("resolve SQLite database: %w", err)
	}
	if path == "" {
		return "", fmt.Errorf("database is in-memory; nothing to back up")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !os.SameFile(fi, expected) {
		return "", fmt.Errorf("SQLite database %q changed during backup", path)
	}
	return path, nil
}

// A staging file in a source tree would become part of its own archive.
// Compare directory identities so aliases of a source directory count too.
func checkStorageRoot(root, out string) (os.FileInfo, error) {
	root = filepath.Clean(root)
	fi, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return nil, checkMissingRoot(root, out)
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("storage root %q must be a directory (set the path directly, without a symlink)", root)
	}
	for dir := filepath.Dir(out); ; dir = filepath.Dir(dir) {
		parent, err := os.Stat(dir)
		if err != nil {
			return nil, err
		}
		if os.SameFile(fi, parent) {
			return nil, fmt.Errorf("--out %q is inside backed-up dir %q; write the archive elsewhere", out, root)
		}
		if dir == filepath.Dir(dir) {
			return fi, nil
		}
	}
}

// A fresh installation can have no application data yet. Keep the first
// missing path component available for the server to create as a directory.
func checkMissingRoot(root, out string) error {
	for dir := root; ; dir = filepath.Dir(dir) {
		parent := filepath.Dir(dir)
		info, err := os.Stat(parent)
		if os.IsNotExist(err) && dir != parent {
			continue
		}
		if err != nil {
			return err
		}
		destDir, err := os.Stat(filepath.Dir(out))
		if err != nil {
			return err
		}
		if os.SameFile(info, destDir) && strings.EqualFold(filepath.Base(dir), filepath.Base(out)) {
			return fmt.Errorf("--out %q would block creation of storage root %q", out, root)
		}
		return nil
	}
}
