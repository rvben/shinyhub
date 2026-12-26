package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/process"
)

// bundleMaxIdle is how long a zip or extracted tree stays after its last use.
// It spares an app that is stopped for a few days the pull and, with the tree,
// the dependencies a container installed into it.
const bundleMaxIdle = 7 * 24 * time.Hour

// trashDir holds, below the cache root, what is being removed. A tree is renamed
// into it in one step and is never seen half removed at its own path.
const trashDir = "trash"

// sharedTreeName matches the trees older workers extracted directly below the
// root and ran every app with that content from. Ensure does not use them.
var sharedTreeName = regexp.MustCompile(`^sha256_[0-9a-f]{64}$`)

// ContainerLister lists the containers on this host. *process.DockerRuntime
// satisfies it.
type ContainerLister interface {
	ListByLabel(filter string) ([]process.ContainerInfo, error)
}

// SweepEvery sweeps now and then once every interval, until ctx ends.
func (c *BundleCache) SweepEvery(ctx context.Context, containers ContainerLister, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := c.Sweep(ctx, containers); err != nil && ctx.Err() == nil {
			slog.Warn("bundle: cleanup incomplete; retrying", "err", err, "retry_in", interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sweep removes the zips and extracted trees that no container mounts, no start
// is using and that were last used longer than bundleMaxIdle ago. It removes
// nothing when it cannot tell what the containers mount.
//
// The containers are listed before anything is selected. One created after that
// has a bundle whose pin is still held, or was released since the sweep began;
// either way the bundle is not old enough to be selected.
func (c *BundleCache) Sweep(ctx context.Context, containers ContainerLister) error {
	started := time.Now()
	listed, err := containers.ListByLabel(process.ManagedContainerFilterJSON)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	mounts, err := newMountSet(listed)
	if err != nil {
		return err
	}
	return errors.Join(c.discardIdle(mounts, started.Add(-bundleMaxIdle)), c.emptyTrash(ctx))
}

// DiscardLeftovers discards the partial downloads and extractions of an earlier
// worker process. It must run before the first Ensure, whose own partial files
// look the same.
func (c *BundleCache) DiscardLeftovers() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []string
	for _, pattern := range []string{"zips/pull-*", "apps/*/extract-*", "pull-*", "extract-*"} {
		matches, err := filepath.Glob(filepath.Join(c.root, pattern))
		if err != nil {
			return err
		}
		found = append(found, matches...)
	}
	return c.discardLocked(found)
}

// discardIdle moves everything that can go to the trash.
func (c *BundleCache) discardIdle(mounts mountSet, cutoff time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var idle []string

	zips, err := readDir(filepath.Join(c.root, "zips"))
	if err != nil {
		return err
	}
	for _, zip := range zips {
		if strings.HasSuffix(zip, ".zip") && c.idleLocked(zip, cutoff) {
			idle = append(idle, zip)
		}
	}

	apps, err := readDir(filepath.Join(c.root, "apps"))
	if err != nil {
		return err
	}
	for _, app := range apps {
		if fi, err := os.Lstat(app); err != nil || !fi.IsDir() {
			continue
		}
		trees, err := readDir(app)
		if err != nil {
			return err
		}
		for _, tree := range trees {
			if strings.HasPrefix(filepath.Base(tree), "extract-") {
				// An Ensure is filling it and renames it when it is done.
				continue
			}
			mounted, err := mounts.hold(tree)
			switch {
			case err != nil:
				return err
			case mounted:
				// The idle time counts from the last moment it was seen in use.
				touch(tree)
			case c.idleLocked(tree, cutoff):
				idle = append(idle, tree)
			}
		}
	}

	shared, err := readDir(c.root)
	if err != nil {
		return err
	}
	for _, tree := range shared {
		if !sharedTreeName.MatchString(filepath.Base(tree)) {
			continue
		}
		mounted, err := mounts.hold(tree)
		if err != nil {
			return err
		}
		if !mounted {
			idle = append(idle, tree)
		}
	}

	err = c.discardLocked(idle)
	for _, app := range apps {
		if !c.pinnedBelowLocked(app) {
			// Fails, as it should, when the app still has a tree.
			_ = os.Remove(app)
		}
	}
	return err
}

// idleLocked reports whether path is unused and was last used before cutoff.
// Caller holds mu.
func (c *BundleCache) idleLocked(path string, cutoff time.Time) bool {
	if c.pins[path] > 0 {
		return false
	}
	fi, err := os.Lstat(path)
	return err == nil && fi.ModTime().Before(cutoff)
}

// pinnedBelowLocked reports whether an Ensure is using a path in dir, possibly
// one it is about to create. Caller holds mu.
func (c *BundleCache) pinnedBelowLocked(dir string) bool {
	for path := range c.pins {
		if filepath.Dir(path) == dir {
			return true
		}
	}
	return false
}

// discardLocked moves paths to the trash. Caller holds mu, so no Ensure can find
// a path it is about to lose.
func (c *BundleCache) discardLocked(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	trash := filepath.Join(c.root, trashDir)
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return err
	}
	batch, err := os.MkdirTemp(trash, "")
	if err != nil {
		return err
	}
	var errs []error
	for i, path := range paths {
		if err := fsx.Rename(path, filepath.Join(batch, strconv.Itoa(i))); err != nil {
			errs = append(errs, err)
			continue
		}
		slog.Info("bundle: removing unused files", "path", path)
	}
	return errors.Join(errs...)
}

// emptyTrash removes what was discarded, by this process or an earlier one.
func (c *BundleCache) emptyTrash(ctx context.Context) error {
	batches, err := readDir(filepath.Join(c.root, trashDir))
	if err != nil {
		return err
	}
	var errs []error
	for _, batch := range batches {
		if ctx.Err() != nil {
			break
		}
		errs = append(errs, fsx.RemoveAll(batch))
	}
	return errors.Join(errs...)
}

// readDir returns the paths of the entries of dir. A missing dir has none.
func readDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	paths := make([]string, len(entries))
	for i, entry := range entries {
		paths[i] = filepath.Join(dir, entry.Name())
	}
	return paths, nil
}

// mountSet holds the host paths that containers mount, each as reported and with
// its symlinks resolved.
type mountSet []string

// newMountSet collects what the containers mount, whatever state they are in:
// one that exited can be started again. Every container the platform creates
// mounts its bundle, so a container without mounts means that the daemon does
// not report them, not that the container uses nothing.
func newMountSet(containers []process.ContainerInfo) (mountSet, error) {
	var set mountSet
	for _, container := range containers {
		if len(container.MountSources) == 0 {
			return nil, fmt.Errorf("the mounts of container %s are not known", container.ID)
		}
		for _, source := range container.MountSources {
			set = append(set, filepath.Clean(source))
			resolved, err := filepath.EvalSymlinks(source)
			if err == nil {
				set = append(set, resolved)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("resolve a mount of container %s: %w", container.ID, err)
			}
		}
	}
	return set, nil
}

// hold reports whether a container mounts path or something in it. A daemon that
// runs in a virtual machine can report a source with a prefix of its own, so the
// path may start anywhere in the source.
func (m mountSet) hold(path string) (bool, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return false, err
	}
	for _, source := range m {
		if strings.Contains(source+"/", abs+"/") || strings.Contains(source+"/", resolved+"/") {
			return true, nil
		}
	}
	return false, nil
}
