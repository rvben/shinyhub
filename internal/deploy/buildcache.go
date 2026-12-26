package deploy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/sandbox"
	"github.com/rvben/shinyhub/internal/storage"
	"golang.org/x/sys/unix"
)

// The build cache keeps the packages an app's dependency builds downloaded and
// compiled, so a redeploy installs them from disk instead of fetching or
// compiling every one again. It lives at buildCacheDir, outside the version
// directories, and is per app: a build runs deployer-controlled code, which
// must not be able to plant a package another app installs.
//
// Only the dependency build and the post-deploy hooks of a new version can write
// it (Params.stepContext); the running app has no write access to it. Installed
// files are copies, never links into the cache, so the app gets no writable path
// to a cached file and a version keeps working when the cache is dropped.
//
// A version that has run gets no more than a copy of it (seedBuildCaches), also
// when its environment has to be built again: the app can write its version's
// directory, so such a build runs what the app left there.
//
// Everything in it can be rebuilt. It is dropped when two deploys in a row
// fail (NoteDeployOutcome), when it outgrows its bound (trimBuildCache), and
// when the app's disk quota needs the room (ReclaimBuildCache). It is not
// backed up.
const (
	buildCacheUV   = "uv"
	buildCacheRenv = "renv"
	// buildCacheBytecode holds compiled Python modules. Unlike the package
	// caches it is not writable for builds and hooks, only for
	// precompileModules.
	buildCacheBytecode = "bytecode"
	// buildCacheLock is held shared by every step that uses the cache and
	// exclusively to drop it. A file lock, because two server processes overlap
	// during a reload.
	buildCacheLock = ".lock"
	// buildCacheFailed is there while the app's last deploy is a failed one
	// (NoteDeployOutcome).
	buildCacheFailed = ".deploy-failed"
	// buildCacheRestored holds the hash of the renv.lock that was restored last,
	// when that succeeded (reuseRepositoryIndex).
	buildCacheRestored = ".renv-restored"
	buildCacheTrash    = ".trash-"
)

// repositoryIndexDir is where renv keeps the indexes of the package
// repositories, in its part of the build cache.
const repositoryIndexDir = "repository-index"

// buildCacheMinBound is the size below which a build cache is never trimmed.
const buildCacheMinBound = 512 * MiB

// buildCache is an app's build cache, held open for one build step or hook.
// The nil value means the step has none and keeps its caches in the bundle.
type buildCache struct {
	dir                string
	uv, renv, bytecode string
	release            func()
}

func (c *buildCache) close() {
	if c != nil {
		c.release()
	}
}

type buildCacheKey struct{}

// withBuildCache gives the build steps and hooks that run with the returned
// context the use of cache, which has to stay open for as long. Without one they
// keep their caches in the bundle.
func withBuildCache(ctx context.Context, cache *buildCache) context.Context {
	return context.WithValue(ctx, buildCacheKey{}, cache)
}

// stepBuildCache is the build cache a step that runs with ctx may use, or nil.
func stepBuildCache(ctx context.Context) *buildCache {
	cache, _ := ctx.Value(buildCacheKey{}).(*buildCache)
	return cache
}

type newVersionKey struct{}

// stepContext is the context for the build steps and hooks that prepare p's
// version. Only those of a new version may write what later versions of the app
// use: its build cache, which done closes, and its managed Pythons (see
// stepPythonStore). Any other version has run, or may have.
func (p Params) stepContext(ctx context.Context) (_ context.Context, done func()) {
	if !p.NewVersion || p.Preparation != PrepareRequired {
		return ctx, func() {}
	}
	cache := openBuildCache(p.BundleDir)
	return withBuildCache(context.WithValue(ctx, newVersionKey{}, true), cache), cache.close
}

// preparesNewVersion reports whether a step that runs with ctx prepares a new
// version (see Params.stepContext).
func preparesNewVersion(ctx context.Context) bool {
	return ctx.Value(newVersionKey{}) != nil
}

// openBuildCache opens the build cache of the app whose version is in bundleDir,
// and keeps it from being dropped until it is closed. It returns nil when there
// is none to use: outside the server layout, without the build sandbox (the
// package tools then use the service user's own caches), and when the cache
// cannot be opened, which costs the build time but must not fail it.
func openBuildCache(bundleDir string) *buildCache {
	if !buildSandboxApplies() {
		return nil
	}
	abs, err := filepath.Abs(bundleDir)
	if err != nil {
		return nil
	}
	dir := buildCacheDir(abs)
	if dir == "" {
		return nil
	}
	cache, err := openBuildCacheAt(dir)
	if err != nil {
		slog.Warn("build cache unavailable; packages are fetched again for this step", "dir", dir, "err", err)
		return nil
	}
	return cache
}

func openBuildCacheAt(dir string) (*buildCache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	release, err := lockBuildCache(root, unix.LOCK_SH)
	if err != nil {
		return nil, err
	}
	cache := &buildCache{
		dir:      dir,
		uv:       filepath.Join(dir, buildCacheUV),
		renv:     filepath.Join(dir, buildCacheRenv),
		bytecode: filepath.Join(dir, buildCacheBytecode),
		release:  release,
	}
	// Created under the lock, so a drop cannot remove them again, and before
	// the sandbox starts, because a write rule for a missing directory is
	// silently dropped and its parent is not writable inside the sandbox.
	for _, sub := range []string{cache.uv, cache.renv, cache.bytecode} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			release()
			return nil, err
		}
	}
	return cache, nil
}

// lockBuildCache takes the lock of the build cache in root in the given flock
// mode.
func lockBuildCache(root *os.Root, mode int) (release func(), err error) {
	f, err := root.OpenFile(buildCacheLock, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), mode)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock build cache: %w", err)
	}
	return sync.OnceFunc(func() { _ = f.Close() }), nil
}

// dropBuildCache empties the build cache at dir and reports whether it did. It
// leaves a cache that a build step or hook is using alone.
func dropBuildCache(dir string) (bool, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	release, err := lockBuildCache(root, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = discardBuildCache(root)
	release()
	if err != nil {
		return false, err
	}
	return true, sweepBuildCacheTrash(dir)
}

// discardBuildCache renames the contents of the locked build cache in root
// away. They are deleted after, so an interrupted deletion leaves no
// half-deleted package behind for a later build to install.
//
// It renames in the directory that is locked, not by path: a quota check drops
// a cache without the app's deploy lock, so the app can be deleted meanwhile
// and another one with its name can be building in a new cache at that path.
func discardBuildCache(root *os.Root) error {
	for _, sub := range []string{buildCacheUV, buildCacheRenv, buildCacheBytecode} {
		err := root.Rename(sub, buildCacheTrash+sub+"-"+rand.Text())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// sweepBuildCacheTrash deletes what dropBuildCache renamed away, including the
// remains of a deletion that was interrupted.
func sweepBuildCacheTrash(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), buildCacheTrash) {
			errs = append(errs, fsx.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	return errors.Join(errs...)
}

// NoteDeployOutcome takes the result of a deploy of the new version in
// bundleDir, and drops the app's build cache once two in a row have failed. A
// damaged package in the cache would otherwise fail every later deploy the same
// way, while one failure alone is usually the bundle's own mistake, and dropping
// the cache for it would make the corrected deploy slow.
//
// A deploy that still fails after the drop does not fail because of the cache,
// so until one succeeds the cache is only kept within its bound.
//
// It is for the deploy as a whole. A version that was built but not started
// yet, or an older one that was started again, says nothing about the packages
// this deploy installed.
func NoteDeployOutcome(bundleDir string, deployErr error) {
	abs, err := filepath.Abs(bundleDir)
	if err != nil {
		return
	}
	dir := buildCacheDir(abs)
	if dir == "" {
		return
	}
	if _, err := os.Stat(dir); err != nil {
		return
	}
	if err := noteDeployOutcomeAt(dir, abs, deployErr); err != nil {
		slog.Warn("build cache upkeep failed", "dir", dir, "err", err)
	}
}

func noteDeployOutcomeAt(dir, bundleDir string, deployErr error) error {
	const dropped = "dropped"
	marker := filepath.Join(dir, buildCacheFailed)
	if deployErr == nil {
		if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if errors.Is(deployErr, context.Canceled) {
		return nil
	}
	state, err := os.ReadFile(marker)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return os.WriteFile(marker, nil, 0o640)
	case err != nil:
		return err
	case string(state) == dropped:
		return trimBuildCache(dir, bundleDir)
	}
	ok, err := dropBuildCache(dir)
	if !ok {
		return err
	}
	slog.Info("build cache dropped after two failed deploys in a row", "dir", dir)
	return errors.Join(err, os.WriteFile(marker, []byte(dropped), 0o640))
}

// trimBuildCache drops the build cache at dir when it has outgrown three times
// what the version in bundleDir installed from it. Packages of earlier versions
// pile up in the cache, and neither uv nor renv removes them.
func trimBuildCache(dir, bundleDir string) error {
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := sweepBuildCacheTrash(dir); err != nil {
		return err
	}
	size, err := DirSize(dir)
	if err != nil || size <= buildCacheMinBound {
		return err
	}
	var installed int64
	// renv/library is where a bundle that activates renv itself has its packages.
	for _, tree := range []string{".venv", process.RProjectLibraryDir, filepath.Join("renv", "library")} {
		n, err := DirSize(filepath.Join(bundleDir, tree))
		if err != nil {
			return err
		}
		installed += n
	}
	if size <= 3*installed {
		return nil
	}
	dropped, err := dropBuildCache(dir)
	if dropped {
		slog.Info("build cache dropped: it outgrew the installed packages", "dir", dir, "bytes", size, "installed_bytes", installed)
	}
	return err
}

// ReclaimBuildCache takes an app's build cache out of its disk usage when that
// makes at least need bytes of room, and returns by how much the usage shrinks.
// A quota check calls it before refusing a write: the cache counts towards the
// app's usage, but it must never be what keeps the app from storing something.
//
// The cache is dropped, unless a build step or hook is using it. Then its bytes
// are only left out, and a later quota check that needs the room drops it.
func ReclaimBuildCache(appsDir, slug string, need int64) int64 {
	freed, err := reclaimBuildCache(appBuildCacheDir(appsDir, slug), need)
	if err != nil {
		slog.Warn("build cache could not be dropped to make room", "slug", slug, "err", err)
	}
	return freed
}

func reclaimBuildCache(dir string, need int64) (int64, error) {
	size, err := DirSize(dir)
	if err != nil || size < need {
		return 0, err
	}
	dropped, err := dropBuildCache(dir)
	if err != nil && !dropped {
		return 0, err
	}
	if !dropped {
		slog.Info("build cache is in use, so the disk quota check leaves it out", "dir", dir, "bytes", size)
		return size, nil
	}
	slog.Info("build cache dropped to keep the app within its disk quota", "dir", dir, "bytes", size)
	left, sizeErr := DirSize(dir)
	if sizeErr != nil {
		return 0, errors.Join(err, sizeErr)
	}
	return size - left, err
}

// uvCacheDirName is the uv cache in a version's directory: the one its app and
// its scheduled jobs use, and builds without a build cache.
const uvCacheDirName = ".uv-cache"

// renvRootDirName is renv's root in a version's directory. renv keeps its cache
// of installed packages in "cache" there, unless it is told another place.
const renvRootDirName = ".renv-cache"

// SeedUVCache copies the packages the app's builds cached into the uv cache of
// the version in bundleDir, which its app and scheduled jobs use, and reports
// whether it added any. Those have no access to the build cache, so this is how
// an environment whose packages a build or hook already fetched is built without
// the package index.
//
// The app can write its version's directory and may have put a symlink
// anywhere in the uv cache, so nothing here is written outside the version's
// directory.
func SeedUVCache(ctx context.Context, bundleDir string) bool {
	return seedCaches(ctx, bundleDir, false)
}

// seedBuildCaches does the same for a build in bundleDir that may not use the
// build cache itself, with renv's packages too.
func seedBuildCaches(ctx context.Context, bundleDir string) {
	seedCaches(ctx, bundleDir, true)
}

func seedCaches(ctx context.Context, bundleDir string, withRenv bool) (added bool) {
	cache := openBuildCache(bundleDir)
	if cache == nil {
		return false
	}
	defer cache.close()
	added, err := copyCache(ctx, cache.uv, bundleDir, uvCacheDirName)
	if withRenv {
		addedRenv, renvErr := copyCache(ctx, cache.renv, bundleDir, filepath.Join(renvRootDirName, "cache"))
		added, err = added || addedRenv, errors.Join(err, renvErr)
	}
	if err != nil && ctx.Err() == nil {
		slog.Warn("build cache could not be copied into the version's own cache", "bundle", bundleDir, "err", err)
	}
	return added
}

// copyCache copies the package cache at from into the directory to in bundleDir,
// except what is there already.
func copyCache(ctx context.Context, from, bundleDir, to string) (added bool, err error) {
	src, err := os.OpenRoot(from)
	if err != nil {
		return false, err
	}
	defer src.Close()
	dst, err := os.OpenRoot(bundleDir)
	if err != nil {
		return false, err
	}
	defer dst.Close()
	// WalkDir visits archive-v0, which holds the unpacked packages, before the
	// buckets that link to it, so no link is there before its target is whole.
	err = fs.WalkDir(src.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		target := filepath.Join(to, path)
		if d.IsDir() {
			// uv unpacks into temporary directories at the top of its cache.
			if strings.HasPrefix(path, ".tmp") {
				return fs.SkipDir
			}
			return dst.MkdirAll(target, 0o755)
		}
		if _, err := dst.Lstat(target); err == nil {
			return nil
		}
		switch d.Type() {
		case 0:
			err = copyRootFile(src, dst, path, target)
		case fs.ModeSymlink:
			var link string
			if link, err = src.Readlink(path); err == nil {
				err = dst.Symlink(link, target)
			}
			// Another job of this version can be copying the same packages.
			if errors.Is(err, fs.ErrExist) {
				err = nil
			}
		default:
			return nil
		}
		added = added || err == nil
		return err
	})
	return added, err
}

// copyRootFile copies one file between two roots. The copy appears under its
// name only once it is complete.
func copyRootFile(src, dst *os.Root, from, to string) error {
	in, err := src.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	partial := to + ".partial-" + rand.Text()
	out, err := dst.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm()|0o200)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Close()); err == nil {
		err = dst.Rename(partial, to)
	}
	if err != nil {
		_ = dst.Remove(partial)
	}
	return err
}

// reuseRepositoryIndex lets renv::restore use the package repositories' indexes
// that the app's last restore saved, when that one succeeded with the same
// lockfile. renv 1.2 and newer look every package up in them, also the ones in
// the package cache, and fetching them takes seconds. renv itself trusts a saved
// index for an hour, but its age does not matter for a package that the lockfile
// has a version for: renv takes a version that has left a repository's index
// from the repository's archive. Any other package stays at the version it got
// until the lockfile changes.
//
// The index of any other restore is not used, because a restore can fail over
// what is in it, such as a mirror that did not have a package version yet.
//
// It returns the environment for the restore, and what to call when the restore
// has succeeded. When the restore's environment has either variable already, the
// index is left to whoever set it.
func (c *buildCache) reuseRepositoryIndex(lockfile string, appEnv []string) (env []string, restored func()) {
	const dirVar, maxAgeVar = "RENV_PATHS_INDEX", "R_AVAILABLE_PACKAGES_CACHE_CONTROL_MAX_AGE"
	set := append(process.SanitizedEnv(), appEnv...)
	if c == nil || envSets(set, dirVar) || envSets(set, maxAgeVar) {
		return nil, func() {}
	}
	index := filepath.Join(c.renv, repositoryIndexDir)
	marker := filepath.Join(c.dir, buildCacheRestored)
	hash, err := func() (string, error) {
		h := sha256.New()
		if err := hashLockfile(h, filepath.Dir(lockfile), filepath.Base(lockfile)); err != nil {
			return "", err
		}
		hash := fmt.Sprintf("%x", h.Sum(nil))
		last, err := os.ReadFile(marker)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// Gone until this restore has succeeded, however it ends.
		if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if string(last) == hash {
			return hash, nil
		}
		return hash, fsx.RemoveAll(index)
	}()
	if err != nil {
		slog.Warn("package repository index is fetched again for this restore", "dir", c.dir, "err", err)
		return nil, func() {}
	}
	const tenYears = "315360000"
	return []string{dirVar + "=" + index, maxAgeVar + "=" + tenYears}, func() {
		if err := os.WriteFile(marker, []byte(hash), 0o640); err != nil {
			slog.Warn("package repository index is not kept for the next restore", "dir", c.dir, "err", err)
		}
	}
}

// buildSandboxApplies reports whether dependency builds and hooks run in this
// server's own build sandbox.
func buildSandboxApplies() bool {
	return !process.HostUserIsolationEnabled() && sandbox.Supported()
}

// envSets reports whether env gives name a value.
func envSets(env []string, name string) bool {
	return slices.ContainsFunc(env, func(kv string) bool {
		v, ok := strings.CutPrefix(kv, name+"=")
		return ok && v != ""
	})
}

// lockfileMaxBytes is far above the size of any real lockfile.
const lockfileMaxBytes = 64 * MiB

// hashLockfile adds the lockfile called name in bundleDir to hash.
func hashLockfile(hash hash.Hash, bundleDir, name string) error {
	f, err := storage.OpenBundleFile(bundleDir, name)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := io.Copy(hash, io.LimitReader(f, lockfileMaxBytes+1))
	if err != nil {
		return err
	}
	if n > lockfileMaxBytes {
		return fmt.Errorf("%s: %w for a lockfile", f.Name(), fsx.ErrTooLarge)
	}
	return nil
}
