// internal/worker/agent/bundlecache.go
package agent

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/bundle"
	"github.com/rvben/shinyhub/internal/deploy"
)

// FetchFunc streams the bundle zip for a digest from the control plane.
type FetchFunc func(ctx context.Context, digest string) (io.ReadCloser, error)

// inflight tracks work in progress on one cache path so concurrent callers wait
// for the first one and share its result.
type inflight struct {
	done chan struct{}
	err  error
}

// BundleCache stores app bundles on local disk. The verified zip is kept once
// per content digest at <root>/zips/<digest>.zip. Every app gets its own tree,
// extracted from that zip, at <root>/apps/<app>/<digest>: a replica can write to
// the tree it runs from, so apps with identical content must not share one.
// Both are put in place by atomic rename, so partial content is never a hit.
//
// The modification time of a zip or tree is the last time it was used, which is
// what Sweep goes by when it removes the ones nothing needs any more.
type BundleCache struct {
	root  string
	fetch FetchFunc

	mu   sync.Mutex
	keys map[string]*inflight // work in progress, by path
	pins map[string]int       // uses that Sweep must respect, by path

	// testHookAfterStatMiss, when non-nil, runs after the initial cache stat
	// misses but before the coordination lock is taken. Tests use it to force
	// the stat-miss-then-lock interleaving deterministically; nil in production.
	testHookAfterStatMiss func()
}

func NewBundleCache(root string, fetch FetchFunc) *BundleCache {
	return &BundleCache{root: root, fetch: fetch, keys: map[string]*inflight{}, pins: map[string]int{}}
}

// cacheName maps an app key or digest to a single path element, replacing the
// ':' that "sha256:" digests carry so the path is portable. It rejects a value
// that would name anything but a direct child of its parent directory.
func cacheName(value string) (string, error) {
	name := strings.ReplaceAll(value, ":", "_")
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid cache key %q", value)
	}
	return name, nil
}

func (c *BundleCache) paths(app, digest string) (dir, zipPath string, err error) {
	appName, err := cacheName(app)
	if err != nil {
		return "", "", err
	}
	digestName, err := cacheName(digest)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(c.root, "apps", appName, digestName),
		filepath.Join(c.root, "zips", digestName+".zip"), nil
}

// pin keeps Sweep away from path until the returned func is called, and records
// both moments as uses. It is taken before the first look at path: a sweep in
// between would remove what was just found.
func (c *BundleCache) pin(path string) (unpin func()) {
	c.mu.Lock()
	c.pins[path]++
	c.mu.Unlock()
	touch(path)
	var once sync.Once
	return func() {
		once.Do(func() {
			touch(path)
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.pins[path]--; c.pins[path] == 0 {
				delete(c.pins, path)
			}
		})
	}
}

// touch records that path is in use now. When it cannot, path is at worst
// removed early and pulled again.
func touch(path string) {
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("bundle: cannot record use", "path", path, "err", err)
	}
}

// Ensure returns app's own extracted bundle dir for digest, pulling and
// verifying the bundle when no app on this worker has needed it before. The dir
// is not swept before release is called. By then a container has to mount it, or
// it counts as idle from that moment.
func (c *BundleCache) Ensure(ctx context.Context, app, digest string) (dir string, release func(), err error) {
	dir, zipPath, err := c.paths(app, digest)
	if err != nil {
		return "", nil, err
	}
	release = c.pin(dir)
	defer c.pin(zipPath)()
	hit, err := c.once(ctx, dir, func() error {
		pulled, err := c.once(ctx, zipPath, func() error { return c.pull(ctx, digest, zipPath) })
		if err != nil {
			return err
		}
		if !pulled {
			slog.Info("bundle: pulled", "digest", digest)
		}
		return extractInto(zipPath, dir)
	})
	if err != nil {
		release()
		return "", nil, err
	}
	if hit {
		slog.Info("bundle: cache hit", "app", app, "digest", digest)
	}
	return dir, release, nil
}

// once makes path exist by running create unless it is already there, and
// reports whether it was. Concurrent calls for the same path share one create.
func (c *BundleCache) once(ctx context.Context, path string, create func() error) (hit bool, retErr error) {
	if _, err := os.Stat(path); err == nil {
		return true, nil
	}

	if c.testHookAfterStatMiss != nil {
		c.testHookAfterStatMiss()
	}

	c.mu.Lock()
	if p, ok := c.keys[path]; ok {
		c.mu.Unlock()
		select {
		case <-p.done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		// p.err was written before close(p.done), so the channel close provides
		// the happens-before guarantee and it is safe to read.
		return true, p.err
	}
	// Re-check while holding the lock. The first caller renames its result into
	// place before deleting its inflight entry, so once the entry is gone the
	// path exists. Between the stat miss above and acquiring this lock, such a
	// winner could have finished; re-checking here turns that into a hit instead
	// of redundant work (the os.Stat is brief and misses are infrequent, so
	// holding the lock across it is fine).
	if _, err := os.Stat(path); err == nil {
		c.mu.Unlock()
		return true, nil
	}
	p := &inflight{done: make(chan struct{})}
	c.keys[path] = p
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.keys, path)
		p.err = retErr
		close(p.done)
		c.mu.Unlock()
	}()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("cache dir: %w", err)
	}
	return false, create()
}

// pull streams the bundle zip for digest from the control plane and installs it
// at zipPath once its content matches the digest.
func (c *BundleCache) pull(ctx context.Context, digest, zipPath string) error {
	tmpZip, err := os.CreateTemp(filepath.Dir(zipPath), "pull-*")
	if err != nil {
		return fmt.Errorf("temp zip: %w", err)
	}
	tmpZipPath := tmpZip.Name()
	defer os.Remove(tmpZipPath)

	rc, err := c.fetch(ctx, digest)
	if err != nil {
		tmpZip.Close()
		return fmt.Errorf("fetch %s: %w", digest, err)
	}
	if _, err := io.Copy(tmpZip, rc); err != nil {
		rc.Close()
		tmpZip.Close()
		return fmt.Errorf("write pulled bundle: %w", err)
	}
	rc.Close()
	if err := tmpZip.Close(); err != nil {
		return fmt.Errorf("close temp zip: %w", err)
	}

	// Verify the content digest matches before trusting the bundle.
	zr, err := zip.OpenReader(tmpZipPath)
	if err != nil {
		return fmt.Errorf("open pulled zip: %w", err)
	}
	got, derr := bundle.DigestZipReader(&zr.Reader)
	zr.Close()
	if derr != nil {
		return fmt.Errorf("digest pulled bundle: %w", derr)
	}
	if got != digest {
		return fmt.Errorf("bundle digest mismatch: got %s want %s", got, digest)
	}
	if err := os.Rename(tmpZipPath, zipPath); err != nil {
		return fmt.Errorf("install bundle zip: %w", err)
	}
	return nil
}

// extractInto extracts zipPath into a temp dir beside dir and renames it into
// place.
func extractInto(zipPath, dir string) error {
	tmpDir, err := os.MkdirTemp(filepath.Dir(dir), "extract-*")
	if err != nil {
		return fmt.Errorf("temp extract dir: %w", err)
	}
	if err := deploy.ExtractBundle(zipPath, tmpDir); err != nil {
		os.RemoveAll(tmpDir)
		return fmt.Errorf("extract bundle: %w", err)
	}
	if err := os.Rename(tmpDir, dir); err != nil {
		os.RemoveAll(tmpDir)
		return fmt.Errorf("install bundle dir: %w", err)
	}
	return nil
}
