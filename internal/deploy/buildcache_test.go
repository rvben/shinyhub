package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rvben/shinyhub/internal/deployevent"
)

// newBuildCache returns the build cache dir of an app in a fresh apps dir, with
// one file in each package cache, and a version dir of that app.
func newBuildCache(t *testing.T) (appsDir, dir, bundleDir string) {
	t.Helper()
	appsDir = t.TempDir()
	dir = appBuildCacheDir(appsDir, "demo")
	bundleDir = BundleDir(appsDir, "demo", "v1")
	fillBuildCache(t, dir)
	mustMkdir(t, bundleDir)
	return appsDir, dir, bundleDir
}

func fillBuildCache(t *testing.T, dir string) {
	t.Helper()
	putFile(t, filepath.Join(dir, "uv", "archive-v0", "abc", "pkg.py"), "x = 1\n")
	putFile(t, filepath.Join(dir, "renv", "shiny", "DESCRIPTION"), "Package: shiny\n")
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func putFile(t *testing.T, path, body string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// sparseFile makes path report size bytes without writing them.
func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	putFile(t, path, "")
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
}

func buildCacheFilled(t *testing.T, dir string) bool {
	t.Helper()
	_, uvErr := os.Stat(filepath.Join(dir, "uv", "archive-v0", "abc", "pkg.py"))
	_, renvErr := os.Stat(filepath.Join(dir, "renv", "shiny", "DESCRIPTION"))
	if (uvErr == nil) != (renvErr == nil) {
		t.Fatalf("build cache is half there: uv %v, renv %v", uvErr, renvErr)
	}
	return uvErr == nil
}

// inNewVersion runs step the way the preparation of a new version in dir runs its
// build steps and hooks.
func inNewVersion(ctx context.Context, dir string, step func(ctx context.Context)) {
	ctx, done := Params{BundleDir: dir, NewVersion: true}.stepContext(ctx)
	defer done()
	step(ctx)
}

// A build with a build cache writes its packages there, and nowhere else in
// the app's dir beyond what a build without one may write: not the cache's
// own lock, nor another version.
func TestBuildConfinement_BuildCache(t *testing.T) {
	t.Setenv("UV_PYTHON_INSTALL_DIR", "")
	t.Setenv("RENV_PATHS_CACHE", "")
	_, dir, bundleDir := newBuildCache(t)
	cache, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.close()

	without, _ := buildConfinement(context.Background(), bundleDir, nil)
	spec, env := buildConfinement(withBuildCache(context.Background(), cache), bundleDir, nil)
	for name, want := range map[string]string{
		"UV_CACHE_DIR":               filepath.Join(dir, "uv"),
		"UV_LINK_MODE":               "copy",
		"RENV_PATHS_CACHE":           filepath.Join(dir, "renv"),
		"RENV_CONFIG_CACHE_SYMLINKS": "FALSE",
		"XDG_CACHE_HOME":             filepath.Join(bundleDir, ".cache"),
		"RENV_PATHS_ROOT":            filepath.Join(bundleDir, ".renv-cache"),
	} {
		if got := findEnv(env, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	want := append(slices.Clone(without.WritePaths), filepath.Join(dir, "uv"), filepath.Join(dir, "renv"))
	slices.Sort(want)
	if !slices.Equal(spec.WritePaths, want) {
		t.Errorf("WritePaths = %q, want %q", spec.WritePaths, want)
	}
}

// A renv package cache the operator or the app chose is used as before.
func TestBuildConfinement_KeepsAChosenRenvCache(t *testing.T) {
	_, dir, bundleDir := newBuildCache(t)
	cache, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.close()

	check := func(t *testing.T, appEnv []string) {
		_, env := buildConfinement(withBuildCache(context.Background(), cache), bundleDir, appEnv)
		for _, name := range []string{"RENV_PATHS_CACHE", "RENV_CONFIG_CACHE_SYMLINKS"} {
			if got := findEnv(env, name); got != "" {
				t.Errorf("%s = %q, want it left alone", name, got)
			}
		}
	}
	t.Run("app", func(t *testing.T) {
		t.Setenv("RENV_PATHS_CACHE", "")
		check(t, []string{"RENV_PATHS_CACHE=/srv/renv"})
	})
	t.Run("operator", func(t *testing.T) {
		t.Setenv("RENV_PATHS_CACHE", "/srv/renv")
		check(t, nil)
	})
}

// A restore uses the repository index the last one saved only when that one
// succeeded with the same lockfile. A restore can fail over what is in the
// index, so the next must not get that one, whatever its lockfile.
func TestReuseRepositoryIndex(t *testing.T) {
	_, dir, bundleDir := newBuildCache(t)
	cache, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.close()
	lockfile := filepath.Join(bundleDir, "renv.lock")
	saved := filepath.Join(dir, "renv", "repository-index", "linux", "index.json")

	for _, restore := range []struct {
		lock    string
		reuses  bool
		success bool
	}{
		{lock: "a", reuses: false, success: true},
		{lock: "a", reuses: true, success: true},
		{lock: "b", reuses: false, success: true},
		{lock: "b", reuses: true, success: false},
		{lock: "b", reuses: false, success: false},
		{lock: "b", reuses: false, success: true},
		{lock: "a", reuses: false, success: false},
		{lock: "b", reuses: false, success: true},
		{lock: "b", reuses: true, success: true},
	} {
		putFile(t, lockfile, restore.lock)
		env, restored := cache.reuseRepositoryIndex(lockfile, nil)
		if got := findEnv(env, "RENV_PATHS_INDEX"); got != filepath.Join(dir, "renv", "repository-index") {
			t.Fatalf("RENV_PATHS_INDEX = %q (env = %q)", got, env)
		}
		// renv drops an index that is older than this many seconds.
		if age, err := strconv.Atoi(findEnv(env, "R_AVAILABLE_PACKAGES_CACHE_CONTROL_MAX_AGE")); err != nil || age < 365*24*3600 {
			t.Errorf("a saved index is used for %d seconds (%v), want years", age, err)
		}
		if _, err := os.Stat(saved); (err == nil) != restore.reuses {
			t.Errorf("%+v: saved index is there: %v", restore, err == nil)
		}
		putFile(t, saved, "{}")
		if restore.success {
			restored()
		}
	}
	if !buildCacheFilled(t, dir) {
		t.Error("the package cache was dropped with an index")
	}
}

func TestReuseRepositoryIndex_LeavesAChosenIndexAlone(t *testing.T) {
	_, dir, bundleDir := newBuildCache(t)
	cache, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.close()
	lockfile := filepath.Join(bundleDir, "renv.lock")
	putFile(t, lockfile, "{}")
	for _, chosen := range []string{"RENV_PATHS_INDEX=/srv/index", "R_AVAILABLE_PACKAGES_CACHE_CONTROL_MAX_AGE=60"} {
		env, restored := cache.reuseRepositoryIndex(lockfile, []string{chosen})
		if len(env) != 0 {
			t.Errorf("with %s: env = %q, want none", chosen, env)
		}
		restored()
	}
	env, restored := (*buildCache)(nil).reuseRepositoryIndex(lockfile, nil)
	if len(env) != 0 {
		t.Errorf("without a build cache: env = %q, want none", env)
	}
	restored()
}

// A running app can replace the lockfile of its own version. Reading it must not
// block the server or take up its memory.
func TestReuseRepositoryIndex_RefusesWhatIsNoLockfile(t *testing.T) {
	_, dir, bundleDir := newBuildCache(t)
	cache, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.close()
	for name, plant := range map[string]func(path string) error{
		"pipe":   func(path string) error { return unix.Mkfifo(path, 0o600) },
		"device": func(path string) error { return os.Symlink("/dev/null", path) },
		"huge file": func(path string) error {
			f, err := os.Create(path)
			if err != nil {
				return err
			}
			return errors.Join(f.Truncate(lockfileMaxBytes+1), f.Close())
		},
	} {
		t.Run(name, func(t *testing.T) {
			lockfile := filepath.Join(bundleDir, "renv.lock")
			if err := errors.Join(os.RemoveAll(lockfile), plant(lockfile)); err != nil {
				t.Fatal(err)
			}
			done := make(chan []string, 1)
			go func() {
				env, _ := cache.reuseRepositoryIndex(lockfile, nil)
				done <- env
			}()
			select {
			case env := <-done:
				if len(env) != 0 {
					t.Errorf("env = %q, want none", env)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("still reading the lockfile after 10 s")
			}
		})
	}
}

// Dropping the cache takes all of it, but never from under a running build, and
// removes what an interrupted drop left behind.
func TestDropBuildCache(t *testing.T) {
	_, dir, _ := newBuildCache(t)
	first, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatalf("a second step must be able to use the cache at the same time: %v", err)
	}
	first.close()
	if dropped, err := dropBuildCache(dir); dropped || err != nil || !buildCacheFilled(t, dir) {
		t.Fatalf("dropped = %v err = %v, want a cache in use left alone", dropped, err)
	}
	second.close()

	putFile(t, filepath.Join(dir, ".trash-uv-interrupted", "pkg.py"), "x")
	if dropped, err := dropBuildCache(dir); !dropped || err != nil || buildCacheFilled(t, dir) {
		t.Fatalf("dropped = %v err = %v, want an idle cache dropped", dropped, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".lock" {
		t.Errorf("left in the cache dir: %v, want only the lock", entries)
	}

	missing := filepath.Join(t.TempDir(), "build-cache")
	if dropped, err := dropBuildCache(missing); dropped || err != nil {
		t.Errorf("missing cache: dropped = %v err = %v, want nothing to do", dropped, err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("dropping a missing cache created it")
	}
}

// A quota check drops a cache without the app's deploy lock. When the app is
// deleted meanwhile, the cache of a new app with its name must survive.
func TestDropBuildCache_LeavesTheCacheOfALaterApp(t *testing.T) {
	_, dir, _ := newBuildCache(t)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	release, err := lockBuildCache(root, unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	if err := os.RemoveAll(filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	fillBuildCache(t, dir)
	cache, err := openBuildCacheAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.close()

	if err := discardBuildCache(root); err != nil {
		t.Errorf("discard: %v, want nothing left to do", err)
	}
	if !buildCacheFilled(t, dir) {
		t.Error("the later app lost its cache during a build")
	}
}

// A later step installs what an earlier one fetched, so the cache must not be
// dropped between them.
func TestBuildEnvironment_KeepsTheBuildCacheBetweenSteps(t *testing.T) {
	if !buildSandboxApplies() {
		t.Skip("no build cache on this platform")
	}
	_, dir, bundleDir := newBuildCache(t)
	originalProject, originalSync := ensureProjectFn, pythonSyncFn
	defer func() { ensureProjectFn, pythonSyncFn = originalProject, originalSync }()
	ensureProjectFn = func(context.Context, string, []string) error { return nil }
	pythonSyncFn = func(context.Context, string, []string) error {
		if dropped, err := dropBuildCache(dir); dropped || err != nil || !buildCacheFilled(t, dir) {
			t.Fatal("the cache was dropped between two steps of a build")
		}
		return nil
	}
	p := Params{Slug: "demo", BundleDir: bundleDir, NewVersion: true, Manager: managerWithEnv(t, nil, nil, nil)}
	if err := buildEnvironment(p, "python", time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if dropped, err := dropBuildCache(dir); !dropped || err != nil {
		t.Error("the cache is still held after the build")
	}
}

func TestNoteDeployOutcome(t *testing.T) {
	failed := errors.New("import error")
	for _, tc := range []struct {
		name     string
		outcomes []error
		kept     bool
	}{
		{"one failure", []error{failed}, true},
		{"two in a row", []error{failed, failed}, false},
		{"success between failures", []error{failed, nil, failed}, true},
		{"canceled deploys", []error{failed, context.Canceled, context.Canceled}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dir, bundleDir := newBuildCache(t)
			for _, outcome := range tc.outcomes {
				NoteDeployOutcome(bundleDir, outcome)
			}
			if kept := buildCacheFilled(t, dir); kept != tc.kept {
				t.Errorf("cache kept = %v, want %v", kept, tc.kept)
			}
		})
	}

	t.Run("dropped once per series", func(t *testing.T) {
		_, dir, bundleDir := newBuildCache(t)
		for range 2 {
			NoteDeployOutcome(bundleDir, failed)
		}
		fillBuildCache(t, dir)
		for range 3 {
			NoteDeployOutcome(bundleDir, failed)
		}
		if !buildCacheFilled(t, dir) {
			t.Error("cache dropped again although dropping it had not helped")
		}
		for _, outcome := range []error{nil, failed, failed} {
			NoteDeployOutcome(bundleDir, outcome)
		}
		if buildCacheFilled(t, dir) {
			t.Error("cache kept through two failures after a success")
		}
	})

	t.Run("kept within its bound after the drop", func(t *testing.T) {
		_, dir, bundleDir := newBuildCache(t)
		for range 2 {
			NoteDeployOutcome(bundleDir, failed)
		}
		sparseFile(t, filepath.Join(bundleDir, ".venv", "big.so"), 2*buildCacheMinBound)
		for _, tc := range []struct {
			cached int64
			kept   bool
		}{{5 * buildCacheMinBound, true}, {7 * buildCacheMinBound, false}} {
			fillBuildCache(t, dir)
			sparseFile(t, filepath.Join(dir, "uv", "archive-v0", "old", "big.so"), tc.cached)
			NoteDeployOutcome(bundleDir, failed)
			if kept := buildCacheFilled(t, dir); kept != tc.kept {
				t.Errorf("%d MiB cached: cache kept = %v, want %v", tc.cached/MiB, kept, tc.kept)
			}
		}
	})

	t.Run("busy cache is dropped at the next failure", func(t *testing.T) {
		_, dir, bundleDir := newBuildCache(t)
		cache, err := openBuildCacheAt(dir)
		if err != nil {
			t.Fatal(err)
		}
		NoteDeployOutcome(bundleDir, failed)
		NoteDeployOutcome(bundleDir, failed)
		if !buildCacheFilled(t, dir) {
			t.Fatal("cache dropped while a build used it")
		}
		cache.close()
		NoteDeployOutcome(bundleDir, failed)
		if buildCacheFilled(t, dir) {
			t.Error("cache kept after the build that used it finished")
		}
	})

	t.Run("no cache", func(t *testing.T) {
		appsDir := t.TempDir()
		NoteDeployOutcome(BundleDir(appsDir, "demo", "v1"), failed)
		if entries, _ := os.ReadDir(appsDir); len(entries) != 0 {
			t.Errorf("an app without a build cache got %v", entries)
		}
	})
}

// Pruning drops a build cache that holds far more than the active version
// installed, and only then.
func TestPruneOldVersions_TrimsTheBuildCache(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cached, installed int64
		tree              string
		kept              bool
	}{
		{"small", buildCacheMinBound - MiB, 0, ".venv", true},
		{"large but in use", 3 * buildCacheMinBound, 2 * buildCacheMinBound, ".venv", true},
		{"large but in use by R", 3 * buildCacheMinBound, 2 * buildCacheMinBound, ".shinyhub-rlib", true},
		{"large but in use by the project's own renv", 3 * buildCacheMinBound, 2 * buildCacheMinBound, "renv/library", true},
		{"outgrown", 3 * buildCacheMinBound, buildCacheMinBound / 2, ".venv", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appsDir, dir, bundleDir := newBuildCache(t)
			sparseFile(t, filepath.Join(dir, "uv", "archive-v0", "old", "big.so"), tc.cached)
			sparseFile(t, filepath.Join(bundleDir, tc.tree, "big.so"), tc.installed)
			putFile(t, filepath.Join(dir, ".trash-renv-interrupted", "x"), "x")
			if err := PruneOldVersions(appsDir, "demo", 5, bundleDir, nil); err != nil {
				t.Fatal(err)
			}
			if kept := buildCacheFilled(t, dir); kept != tc.kept {
				t.Errorf("cache kept = %v, want %v", kept, tc.kept)
			}
			if _, err := os.Stat(filepath.Join(dir, ".trash-renv-interrupted")); err == nil {
				t.Error("remains of an interrupted drop are still there")
			}
		})
	}
}

// The build cache counts towards the quota, but gives way before the app is
// refused, unless dropping it would not help.
func TestCheckAppQuota_BuildCacheGivesWay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bundle   int64
		building bool // a build of the app is using the cache
		refused  bool
		cached   bool // the cache is still there
		leftOut  bool // the usage is without the cache
	}{
		{"fits with the cache", MiB / 2, false, false, true, false},
		{"fits without the cache", 3 * MiB / 2, false, false, false, false},
		{"does not fit either way", 4 * MiB, false, true, true, false},
		{"fits with the cache of a build", MiB / 2, true, false, true, false},
		{"fits without the cache of a build", 3 * MiB / 2, true, false, true, true},
		{"does not fit either way during a build", 4 * MiB, true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appsDir, dir, bundleDir := newBuildCache(t)
			sparseFile(t, filepath.Join(dir, "uv", "archive-v0", "abc", "big.so"), MiB)
			sparseFile(t, filepath.Join(bundleDir, "big.bin"), tc.bundle)
			if tc.building {
				cache, err := openBuildCacheAt(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer cache.close()
			}
			used, err := CheckAppQuota(appsDir, "", "demo", 2)
			if refused := errors.Is(err, ErrQuotaExceeded); refused != tc.refused || err != nil && !refused {
				t.Fatalf("err = %v, want refused = %v", err, tc.refused)
			}
			if kept := buildCacheFilled(t, dir); kept != tc.cached {
				t.Errorf("cache kept = %v, want %v", kept, tc.cached)
			}
			want, err := DirSize(filepath.Join(appsDir, "demo"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.leftOut {
				cached, err := DirSize(dir)
				if err != nil {
					t.Fatal(err)
				}
				want -= cached
			}
			if used != want {
				t.Errorf("used = %d, want %d", used, want)
			}
		})
	}
}

// An app with its own command builds its environment as it starts, from the uv
// cache in its version's directory. It must find there what the post-deploy
// hooks fetched, also when a quota check wants the room before the copy is made.
// An app that ShinyHub starts itself runs in the environment the build made, so
// it needs no second copy of the packages.
func TestManifestHooks_LeaveTheirPackagesForTheStart(t *testing.T) {
	if !buildSandboxApplies() {
		t.Skip("no build cache on this platform")
	}
	for name, tc := range map[string]struct {
		app    string
		copied bool
	}{
		"own command": {"[app]\ncommand = [\"uv\", \"run\", \"python\", \"serve.py\", \"{port}\"]\n\n", true},
		"inferred":    {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			_, dir, bundleDir := newBuildCache(t)
			putFile(t, filepath.Join(bundleDir, "app.py"), "")
			putFile(t, filepath.Join(bundleDir, ManifestFilename), tc.app+"[[hook]]\non = \"post-deploy\"\ncommand = [\"true\"]\n")
			original := hookRunner
			hookRunner = func(context.Context, string, []string, []string, io.Writer) error {
				putFile(t, filepath.Join(dir, "uv", "archive-v0", "hook", "pkg.py"), "y = 1\n")
				return nil
			}
			defer func() { hookRunner = original }()

			hooked := false
			p := Params{Slug: "demo", BundleDir: bundleDir, NewVersion: true, Manager: managerWithEnv(t, nil, nil, nil)}
			p.Progress = func(e deployevent.Event) {
				if e.Status == deployevent.StatusProgress && strings.Contains(e.Message, "completed") {
					hooked = true
					if dropped, err := dropBuildCache(dir); dropped || err != nil {
						t.Error("the cache was dropped between a hook and the copy for the start")
					}
				}
			}
			if _, run, _, err := runManifestPostDeployHooks(p, true); err != nil || run != 1 || !hooked {
				t.Fatalf("run = %d hooked = %v err = %v", run, hooked, err)
			}
			_, err := os.Stat(filepath.Join(bundleDir, ".uv-cache", "archive-v0", "hook", "pkg.py"))
			if copied := err == nil; copied != tc.copied {
				t.Errorf("the hook's package is in the version's cache: %v (%v), want %v", copied, err, tc.copied)
			}
		})
	}
}

// uvCacheFixture is a uv cache the way uv lays it out: unpacked packages in
// archive-v0, and a bucket that links to them.
func uvCacheFixture(t *testing.T) string {
	t.Helper()
	cache := filepath.Join(t.TempDir(), "uv")
	putFile(t, filepath.Join(cache, "archive-v0", "abc", "bin", "tool"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(cache, "archive-v0", "abc", "bin", "tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(cache, "wheels-v5", "pypi", "six"))
	if err := os.Symlink("../../../archive-v0/abc", filepath.Join(cache, "wheels-v5", "pypi", "six", "six-1.0")); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(cache, ".tmpXYZ", "partial"), "x")
	return cache
}

func TestCopyCache(t *testing.T) {
	cache, bundleDir := uvCacheFixture(t), t.TempDir()
	putFile(t, filepath.Join(bundleDir, ".uv-cache", "archive-v0", "own", "pkg.py"), "own")
	added, err := copyCache(context.Background(), cache, bundleDir, uvCacheDirName)
	if !added || err != nil {
		t.Fatalf("added = %v err = %v", added, err)
	}
	dst := filepath.Join(bundleDir, ".uv-cache")
	tool := filepath.Join(dst, "wheels-v5", "pypi", "six", "six-1.0", "bin", "tool")
	if resolved, err := filepath.EvalSymlinks(tool); err != nil || !strings.HasSuffix(resolved, filepath.Join(".uv-cache", "archive-v0", "abc", "bin", "tool")) {
		t.Errorf("package resolves to %q (%v), want the copy", resolved, err)
	}
	if info, err := os.Stat(tool); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("mode = %v (%v), want the executable bit kept", info, err)
	}
	if body, err := os.ReadFile(filepath.Join(dst, "archive-v0", "own", "pkg.py")); err != nil || string(body) != "own" {
		t.Errorf("the job's own package = %q (%v)", body, err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".tmpXYZ")); err == nil {
		t.Error("uv's temporary directory was copied")
	}
	if added, err := copyCache(context.Background(), cache, bundleDir, uvCacheDirName); added || err != nil {
		t.Errorf("second copy: added = %v err = %v, want nothing left to add", added, err)
	}
}

// Runs of several schedules of one version can seed its uv cache at once. Each
// must end with every package there.
func TestCopyCache_Concurrently(t *testing.T) {
	cache, bundleDir := uvCacheFixture(t), t.TempDir()
	for i := range 300 {
		if err := os.Symlink("../../../archive-v0/abc", filepath.Join(cache, "wheels-v5", "pypi", "six", fmt.Sprintf("six-2.%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	errs := make([]error, 8)
	var start, done sync.WaitGroup
	start.Add(1)
	for i := range errs {
		done.Go(func() {
			start.Wait()
			_, errs[i] = copyCache(context.Background(), cache, bundleDir, uvCacheDirName)
		})
	}
	start.Done()
	done.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Errorf("concurrent copies failed: %v", err)
	}
	links, err := os.ReadDir(filepath.Join(bundleDir, ".uv-cache", "wheels-v5", "pypi", "six"))
	if err != nil || len(links) != 301 {
		t.Errorf("%d links copied (%v), want 301", len(links), err)
	}
}

// The app can replace any directory of its uv cache with a link. The server is
// not confined, so following one would write wherever the app points.
func TestCopyCache_StaysInTheBundle(t *testing.T) {
	for _, planted := range []string{".uv-cache", ".uv-cache/archive-v0", ".uv-cache/archive-v0/abc/bin", ".uv-cache/wheels-v5/pypi"} {
		t.Run(planted, func(t *testing.T) {
			cache, bundleDir, outside := uvCacheFixture(t), t.TempDir(), t.TempDir()
			link := filepath.Join(bundleDir, filepath.FromSlash(planted))
			mustMkdir(t, filepath.Dir(link))
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if _, err := copyCache(context.Background(), cache, bundleDir, uvCacheDirName); err == nil {
				t.Error("a link out of the bundle was not refused")
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Errorf("written outside the bundle: %v (%v)", entries, err)
			}
		})
	}
	// A link planted for a file is not written through either.
	cache, bundleDir := uvCacheFixture(t), t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	putFile(t, victim, "original")
	link := filepath.Join(bundleDir, ".uv-cache", "archive-v0", "abc", "bin", "tool")
	mustMkdir(t, filepath.Dir(link))
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if _, err := copyCache(context.Background(), cache, bundleDir, uvCacheDirName); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(victim); string(body) != "original" {
		t.Errorf("file outside the bundle overwritten: %q", body)
	}
}
