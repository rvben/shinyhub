package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/process"
)

// mountLister reports containers with the given mounts. onList, when set, runs
// while the containers are being listed.
type mountLister struct {
	containers []process.ContainerInfo
	err        error
	onList     func()
}

func (l *mountLister) ListByLabel(filter string) ([]process.ContainerInfo, error) {
	if filter != process.ManagedContainerFilterJSON {
		return nil, errors.New("unexpected filter " + filter)
	}
	if l.onList != nil {
		l.onList()
	}
	return l.containers, l.err
}

func mounting(sources ...string) *mountLister {
	l := &mountLister{}
	for _, source := range sources {
		// Exited, because such a container can be started again.
		l.containers = append(l.containers, process.ContainerInfo{ID: "c", State: "exited", MountSources: []string{source, "/data"}})
	}
	return l
}

type sweepFixture struct {
	t       *testing.T
	root    string
	cache   *BundleCache
	digest  string
	fetches int
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	zipBytes, digest := makeZip(t, map[string]string{"app.py": "original"})
	f := &sweepFixture{t: t, root: filepath.Join(t.TempDir(), "bundles"), digest: digest}
	f.cache = NewBundleCache(f.root, func(context.Context, string) (io.ReadCloser, error) {
		f.fetches++
		return io.NopCloser(bytes.NewReader(zipBytes)), nil
	})
	return f
}

// ensure makes app's tree present and leaves it last used age ago.
func (f *sweepFixture) ensure(app string, age time.Duration) string {
	f.t.Helper()
	dir, release, err := f.cache.Ensure(context.Background(), app, f.digest)
	if err != nil {
		f.t.Fatal(err)
	}
	release()
	f.age(dir, age)
	return dir
}

func (f *sweepFixture) age(path string, age time.Duration) {
	f.t.Helper()
	then := time.Now().Add(-age)
	if err := os.Chtimes(path, then, then); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sweepFixture) mkdir(path string) string {
	f.t.Helper()
	path = filepath.Join(f.root, path)
	if err := os.MkdirAll(path, 0o755); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *sweepFixture) zipPath() string {
	return filepath.Join(f.root, "zips", strings.ReplaceAll(f.digest, ":", "_")+".zip")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

const longAgo = bundleMaxIdle + time.Hour

// A sweep removes what nothing uses and has not been used for a week, and
// nothing else.
func TestSweepRemovesOnlyIdleBundles(t *testing.T) {
	f := newSweepFixture(t)
	mounted, pinned := f.ensure("mounted-1", longAgo), f.ensure("pinned-2", longAgo)
	recent, idle := f.ensure("recent-3", bundleMaxIdle-time.Hour), f.ensure("idle-4", longAgo)
	// Build tools leave directories nothing can be unlinked from.
	sealed := filepath.Join(idle, "sealed")
	if err := os.Mkdir(sealed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sealed, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sealed, 0o555); err != nil {
		t.Fatal(err)
	}
	f.age(idle, longAgo)

	_, release, err := f.cache.Ensure(context.Background(), "pinned-2", f.digest)
	if err != nil {
		t.Fatal(err)
	}
	f.age(pinned, longAgo)
	f.age(f.zipPath(), longAgo)

	hex := strings.Repeat("a", 64)
	sharedMounted, sharedIdle := f.mkdir("sha256_"+hex), f.mkdir("sha256_"+strings.Repeat("b", 64))
	foreign := f.mkdir("something-else")
	f.age(foreign, longAgo)

	// Containers name their mounts through another path to the same place.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.root, link); err != nil {
		t.Fatal(err)
	}
	alias := func(path string) string { return filepath.Join(link, strings.TrimPrefix(path, f.root)) }
	if err := f.cache.Sweep(context.Background(), mounting(alias(mounted), alias(sharedMounted))); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]bool{
		mounted: true, pinned: true, recent: true, idle: false, filepath.Dir(idle): false,
		f.zipPath(): false, sharedMounted: true, sharedIdle: false, foreign: true,
	} {
		if exists(path) != want {
			t.Errorf("after the sweep, %s exists = %v, want %v", path, !want, want)
		}
	}
	if left, err := os.ReadDir(filepath.Join(f.root, trashDir)); err != nil || len(left) != 0 {
		t.Errorf("trash holds %v (%v), want nothing", left, err)
	}

	// What went is pulled again, and what was in use a moment ago is not idle.
	before := f.fetches
	if again := f.ensure("idle-4", 0); again != idle || f.fetches != before+1 {
		t.Errorf("a swept app starts from %q after %d pulls, want %q after 1", again, f.fetches-before, idle)
	}
	release()
	if err := f.cache.Sweep(context.Background(), &mountLister{}); err != nil {
		t.Fatal(err)
	}
	if !exists(mounted) || !exists(pinned) {
		t.Errorf("a tree was removed as soon as its use ended (mounted %v, pinned %v)", exists(mounted), exists(pinned))
	}
}

// Without knowing what every container mounts, nothing is removed.
func TestSweepRemovesNothingWithoutTheMounts(t *testing.T) {
	for name, lister := range map[string]*mountLister{
		"failed list":    {err: errors.New("daemon down")},
		"mounts missing": {containers: []process.ContainerInfo{{ID: "c", State: "running"}}},
		"mounts empty":   {containers: []process.ContainerInfo{{ID: "c", State: "running", MountSources: []string{}}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSweepFixture(t)
			idle, shared := f.ensure("idle-1", longAgo), f.mkdir("sha256_"+strings.Repeat("c", 64))
			f.age(f.zipPath(), longAgo)
			if err := f.cache.Sweep(context.Background(), lister); err == nil {
				t.Error("the sweep reports success")
			}
			if !exists(idle) || !exists(shared) || !exists(f.zipPath()) {
				t.Error("the sweep removed something")
			}
		})
	}
}

// A replica that starts after the containers were listed is in no list. The
// bundle it runs from was used after the sweep began, so it stays.
func TestSweepKeepsBundleOfContainerCreatedMeanwhile(t *testing.T) {
	f := newSweepFixture(t)
	dir := f.ensure("app-1", longAgo)
	if err := f.cache.Sweep(context.Background(), &mountLister{onList: func() { f.ensureNow("app-1") }}); err != nil {
		t.Fatal(err)
	}
	if !exists(dir) {
		t.Error("the bundle of a container that was being created is gone")
	}
}

func (f *sweepFixture) ensureNow(app string) {
	f.t.Helper()
	_, release, err := f.cache.Ensure(context.Background(), app, f.digest)
	if err != nil {
		f.t.Fatal(err)
	}
	release()
}

// Starts and sweeps overlap. A tree is never swept while a start holds it.
func TestSweepAndEnsureOverlap(t *testing.T) {
	zipBytes, digest := makeZip(t, map[string]string{"app.py": "original"})
	cache := NewBundleCache(filepath.Join(t.TempDir(), "bundles"), func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(zipBytes)), nil
	})
	done := make(chan struct{})
	var sweeper, starts sync.WaitGroup
	sweeper.Add(1)
	go func() {
		defer sweeper.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			// Everything counts as old, so only the holds protect a tree.
			if err := cache.discardIdle(nil, time.Now().Add(time.Hour)); err != nil {
				t.Error(err)
			}
			if err := cache.emptyTrash(context.Background()); err != nil {
				t.Error(err)
			}
		}
	}()
	for _, app := range []string{"a-1", "a-1", "b-2"} {
		starts.Add(1)
		go func() {
			defer starts.Done()
			for range 50 {
				dir, release, err := cache.Ensure(context.Background(), app, digest)
				if err != nil {
					t.Errorf("ensure %s: %v", app, err)
					return
				}
				if !exists(filepath.Join(dir, "app.py")) {
					t.Errorf("%s: the bundle is gone while it is held", app)
				}
				release()
			}
		}()
	}
	starts.Wait()
	close(done)
	sweeper.Wait()
}

// Partial downloads and extractions of a worker that stopped are removed by the
// next one. Finished ones stay.
func TestDiscardLeftoversRemovesUnfinishedWork(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.ensure("app-1", 0)
	leftovers := []string{
		f.mkdir("apps/app-1/extract-1"), f.mkdir("extract-2"), f.mkdir("trash/3"),
		filepath.Join(f.root, "zips", "pull-4"), filepath.Join(f.root, "pull-5.zip"),
	}
	for _, file := range leftovers[3:] {
		if err := os.WriteFile(file, []byte("part"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.cache.DiscardLeftovers(); err != nil {
		t.Fatal(err)
	}
	if err := f.cache.Sweep(context.Background(), &mountLister{}); err != nil {
		t.Fatal(err)
	}
	for _, path := range leftovers {
		if exists(path) {
			t.Errorf("%s is still there", path)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(f.root, trashDir)); len(left) != 0 {
		t.Errorf("trash holds %v, want nothing", left)
	}
	if !exists(tree) || !exists(f.zipPath()) {
		t.Error("a finished bundle is gone")
	}
}

// The first sweep does not wait for the interval, and the loop ends with its
// context.
func TestSweepEverySweepsAtOnceAndStops(t *testing.T) {
	f := newSweepFixture(t)
	idle := f.ensure("idle-1", longAgo)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.cache.SweepEvery(ctx, &mountLister{}, time.Hour) }()
	for deadline := time.Now().Add(10 * time.Second); exists(idle); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the bundle was not swept at startup")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop goes on after its context ended")
	}
}
