package deploy

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/storage"
)

// PruneOldVersions removes extracted version directories and bundle ZIPs beyond
// the newest `keep` entries for the given app, and drops the app's build cache
// when it has outgrown its bound (see trimBuildCache). The activeDir and every
// pinnedDir are never deleted, even outside the retention window, and never
// count against `keep`: a pinned entry is kept in addition to the newest
// `keep` unpinned ones, not in place of one of them.
//
// inFlight, when not nil, lists the version directories of uploads that are
// waiting to be deployed, and pins them the same way. Uploads arrive while this
// runs, so it is called after each directory is listed: an upload registered
// before it creates its files is then either pinned or not in the listing.
//
// Retention is best-effort against a concurrent `shinyhub backup`: pruning
// takes the backup fence exclusive and non-blocking before touching any file,
// and skips this round entirely (logging it, returning nil rather than an
// error) when a backup is mid-walk over appsDir. Blocking here instead would
// stall the deploy holding this call for as long as the backup's tar walk
// runs; a skipped round is caught up by the next deploy's prune once the
// backup releases the fence.
func PruneOldVersions(appsDir, slug string, keep int, activeDir string, inFlight func() []string, pinnedDirs ...string) error {
	if keep <= 0 {
		keep = 5
	}

	release, ok, err := storage.TryAcquireBackupFence(appsDir)
	if err != nil {
		return err
	}
	if !ok {
		slog.Warn("prune_old_versions_skipped_backup_in_progress", "slug", slug)
		return nil
	}
	defer release()

	versionsDir := filepath.Join(appsDir, slug, "versions")
	bundlesDir := filepath.Join(appsDir, slug, "bundles")

	pinned := func() []string {
		dirs := append([]string{activeDir}, pinnedDirs...)
		if inFlight != nil {
			dirs = append(dirs, inFlight()...)
		}
		return slices.DeleteFunc(dirs, func(dir string) bool { return dir == "" })
	}
	pinnedVersions := func() map[string]bool {
		paths := map[string]bool{}
		for _, dir := range pinned() {
			paths[filepath.Clean(dir)] = true
		}
		return paths
	}
	pinnedBundles := func() map[string]bool {
		paths := map[string]bool{}
		for _, dir := range pinned() {
			paths[filepath.Join(bundlesDir, filepath.Base(dir)+".zip")] = true
		}
		return paths
	}

	if err := pruneDir(versionsDir, keep, pinnedVersions, false); err != nil {
		return err
	}
	if err := pruneDir(bundlesDir, keep, pinnedBundles, true); err != nil {
		return err
	}
	return trimBuildCache(appBuildCacheDir(appsDir, slug), activeDir)
}

// pruneDir removes old entries in dir, keeping the newest `keep` unpinned
// entries. pinnedPaths is called once dir has been listed; the paths it returns
// are never removed and never count against `keep`, so the number of survivors
// can exceed `keep` when pinned entries exist.
// isFiles=true treats entries as files (bundles); false treats them as directories (versions).
func pruneDir(dir string, keep int, pinnedPaths func() map[string]bool, isFiles bool) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	pinned := pinnedPaths()

	// os.ReadDir returns entries sorted by name (ascending = oldest first for timestamp names).
	type candidate struct {
		name string
		path string
	}
	var all []candidate
	unpinnedCount := 0
	for _, e := range entries {
		if isFiles && e.IsDir() {
			continue
		}
		if !isFiles && !e.IsDir() {
			continue
		}
		c := candidate{e.Name(), filepath.Join(dir, e.Name())}
		all = append(all, c)
		if !pinned[filepath.Clean(c.path)] {
			unpinnedCount++
		}
	}

	// Pinned entries are skipped during deletion below without reducing the
	// budget, so basing it on len(all) would let each pinned entry force one
	// extra unpinned deletion beyond keep. Basing it on unpinnedCount keeps
	// exactly `keep` unpinned entries regardless of how many are pinned.
	toDelete := unpinnedCount - keep
	deleted := 0
	for i := 0; deleted < toDelete && i < len(all); i++ {
		c := all[i]
		if pinned[filepath.Clean(c.path)] {
			continue
		}
		if isFiles {
			if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
				return err
			}
		} else {
			// A version dir is a build tree, so it can contain directories the
			// standard remove cannot descend into (renv's sandbox is mode
			// 0555). Failing here would silently stop retention from ever
			// reclaiming space for that app.
			if err := fsx.RemoveAll(c.path); err != nil {
				return err
			}
		}
		deleted++
	}
	return nil
}
