// Package storage owns ShinyHub's on-disk and pluggable storage concerns: the
// on-disk lifecycle helpers shared by the API and CLI (the slug-keyed
// convention for per-app directories, one under Storage.AppsDir for code and
// one under Storage.AppDataDir for persistent data), plus the DataVolume
// abstraction that provisions per-app mutable data on a single host's local
// disk (or, in a later phase, a shared backend).
package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/fsx"
)

// ErrSlugInUse is returned by RequireFreeSlug when a leftover directory exists
// for the given slug. Callers should surface this as 409 Conflict.
var ErrSlugInUse = errors.New("slug already has on-disk state")

// LockDirName is the platform-owned directory ShinyHub creates at the top of
// AppsDir and AppDataDir to hold its own operation-fence lock files. It shares
// the namespace with per-app slug directories but is never one, so every
// consumer of that namespace has to agree on the name. It lives here, beside
// the sweep that must skip it, so the writers and the reader cannot drift.
const LockDirName = ".shinyhub-locks"

// BuildCacheDirName is the directory in an app's code dir that keeps the
// packages its dependency builds fetched. Everything in it can be rebuilt, so a
// backup leaves it out.
const BuildCacheDirName = "build-cache"

// RequireFreeSlug returns ErrSlugInUse (wrapped with the offending path) if
// either the per-app code dir or per-app data dir already exists for slug.
// Callers must invoke this before creating the DB row so a partial-failure
// recreate cannot inherit the prior app's bytes.
func RequireFreeSlug(cfg *config.Config, slug string) error {
	for _, p := range slugPaths(cfg, slug) {
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("%w at %s", ErrSlugInUse, p)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat %s: %w", p, err)
		}
	}
	return nil
}

// OnAppDelete is the post-DB-delete filesystem cleanup. Failures are joined
// and returned so the caller can attach them to the audit detail; they do
// not invalidate the delete itself (the DB row is already gone).
//
// Removal goes through fsx.RemoveAll because a build leaves directories the
// standard remove cannot descend into (renv's sandbox is mode 0555), and a
// delete that cannot finish leaves the slug occupied forever.
func OnAppDelete(cfg *config.Config, slug string) error {
	var errs []error
	for _, p := range deletePaths(cfg, slug) {
		if err := fsx.RemoveAll(p); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", p, err))
		}
	}
	return errors.Join(errs...)
}

// SweepOrphanDirs returns slug directories under AppsDir/AppDataDir that have
// no owning row in known. It deliberately does NOT delete anything: a
// directory with no DB row may also be operator-managed state or the result
// of a bug, and auto-deleting user bytes on boot is unacceptable. Callers log
// the result so an operator can investigate and reclaim space deliberately.
// The platform-owned upload-temp dir name is treated as part of an app's data
// dir, not a top-level slug, so it is never reported. LockDirName sits at the
// top of both roots and is skipped for the same reason: ShinyHub creates it on
// every boot, so reporting it makes the very first log of a fresh install warn
// about state the server itself just wrote. The .reload-relays directory under
// AppDataDir likewise holds platform-owned session leases.
//
// Anything else keeps being reported even when the name could not be a slug.
// The sweep exists to surface bytes nobody owns, and an operator's stray
// directory is exactly that.
func SweepOrphanDirs(cfg *config.Config, known map[string]bool) ([]string, error) {
	var orphans []string
	var errs []error
	pidRoot := ""
	if cfg.Server.PIDFile != "" {
		if absolute, err := filepath.Abs(cfg.Server.PIDFile); err == nil {
			pidRoot = filepath.Dir(absolute)
		}
	}
	for _, base := range []string{cfg.Storage.AppsDir, cfg.Storage.AppDataDir} {
		entries, err := os.ReadDir(base)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("read %s: %w", base, err))
			continue
		}
		absoluteBase, _ := filepath.Abs(base)
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if known[e.Name()] || e.Name() == LockDirName || (base == cfg.Storage.AppDataDir && e.Name() == ".reload-relays") || (e.Name() == ".reload" && pidRoot != "" && absoluteBase == pidRoot) {
				continue
			}
			orphans = append(orphans, filepath.Join(base, e.Name()))
		}
	}
	return orphans, errors.Join(errs...)
}

// slugPaths lists the durable per-app directories: a leftover one blocks
// reusing the slug, since a new app must not inherit the old one's bytes.
func slugPaths(cfg *config.Config, slug string) []string {
	return []string{
		filepath.Join(cfg.Storage.AppsDir, slug),
		filepath.Join(cfg.Storage.AppDataDir, slug),
	}
}

// deletePaths is everything an app owns on disk. The result cache is not in
// slugPaths: it is disposable, so a leftover one is discarded when the slug
// is reused (DiscardLeftoverCache) rather than blocking the new app.
func deletePaths(cfg *config.Config, slug string) []string {
	paths := slugPaths(cfg, slug)
	if cfg.Storage.AppCacheDir != "" {
		paths = append(paths, filepath.Join(cfg.Storage.AppCacheDir, slug))
	}
	return paths
}

// DiscardLeftoverCache removes a result cache left behind by an earlier app
// with the same slug, whose delete could not finish. Callers invoke it when
// creating an app, before any process of the new app can exist.
func DiscardLeftoverCache(cfg *config.Config, slug string) error {
	if cfg.Storage.AppCacheDir == "" {
		return nil
	}
	return RemoveAppCache(cfg.Storage.AppCacheDir, slug)
}
