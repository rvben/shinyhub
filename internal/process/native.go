package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	gops "github.com/shirou/gopsutil/v4/process"

	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/sandbox"
)

// nativeChildEnv returns the env slice for a native child process: the
// inherited host env (minus SHINYHUB_*), then the caller-supplied app env,
// then platform-controlled vars (currently SHINYHUB_APP_DATA when set on the
// params). Platform vars are appended last so that a user-supplied
// SHINYHUB_APP_DATA in p.Env cannot shadow the platform value — os/exec
// resolves duplicate keys by last occurrence.
func nativeChildEnv(p StartParams) []string {
	env := append(filteredEnv(), p.Env...)
	// Secret env vars are injected as plaintext alongside Env: native processes
	// share the host trust boundary, so there is no out-of-band channel to
	// deliver them through. Keys are disjoint from Env, so append order is safe.
	env = append(env, p.SecretEnv...)
	if p.AppDataPath != "" {
		env = append(env, "SHINYHUB_APP_DATA="+p.AppDataPath)
	}
	env = append(env, cacheEnv(p.AppCachePath, p.AppCacheMaxMB)...)
	// The host build interpreter policy is authoritative over a per-app UV_PYTHON_*
	// value, so it goes last (its keys are disjoint from the sandbox redirects the
	// callers append after this). Native launches only: the Docker path builds its
	// own env and bakes the interpreter into the image.
	return WithBuildInterpreterPolicy(env)
}

// cacheEnv is the platform env that points an app at its result cache
// namespace. It is empty when the cache is unwired, so a stale value can never
// reach an app whose cache is off.
func cacheEnv(dir string, maxMB int) []string {
	if dir == "" {
		return nil
	}
	return []string{
		"SHINYHUB_CACHE_DIR=" + dir,
		"SHINYHUB_CACHE_MAX_MB=" + strconv.Itoa(maxMB),
	}
}

// openSharedMounts opens the platform-owned shared directory of an app's data
// directory, and returns nil when there is none. It refuses a symlink there:
// the app can write to its data directory at any time, so the links in shared
// are only ever read, made and removed through the directory opened here. The
// data directory itself may be the intentional persistent-data link.
func openSharedMounts(dataDir string, create bool) (*os.Root, error) {
	if create {
		if err := os.MkdirAll(dataDir, 0o750); err != nil {
			return nil, fmt.Errorf("mkdir data: %w", err)
		}
	}
	data, err := os.OpenRoot(dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open data: %w", err)
	}
	defer data.Close()
	open := fsx.OpenDirIn
	if create {
		open = func(parent *os.Root, name string) (*os.Root, error) {
			return fsx.EnsureDirIn(parent, name, 0o750)
		}
	}
	shared, err := open(data, "shared")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case errors.Is(err, fsx.ErrNotDirectory):
		return nil, errors.New("data/shared must be a directory, not a symlink")
	case err != nil:
		return nil, fmt.Errorf("open data/shared: %w", err)
	}
	return shared, nil
}

func validSharedSource(slug string) bool {
	return slug != "" && slug != "." && slug != ".." && !strings.ContainsAny(slug, `/\`)
}

// RemoveSharedMountLink removes only the platform's mount symlink, never a
// source directory or a real file/directory at the target (Docker uses empty
// target directories). Call after every old consumer has been confirmed dead.
func RemoveSharedMountLink(dataDir, sourceSlug string) error {
	if !validSharedSource(sourceSlug) {
		return errors.New("invalid shared source slug")
	}
	shared, err := openSharedMounts(dataDir, false)
	if err != nil || shared == nil {
		return err
	}
	defer shared.Close()
	return removeSharedMountLink(shared, sourceSlug)
}

func removeSharedMountLink(shared *os.Root, sourceSlug string) error {
	info, err := shared.Lstat(sourceSlug)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	if err := shared.Remove(sourceSlug); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove shared mount %s: %w", sourceSlug, err)
	}
	return nil
}

// keepDataEntryAbsent returns what an environment-only launch must run when it
// ends. The launch leaves the bundle's data entry as it found it, and a uv
// configured to cache or build under data/ would otherwise create a real
// directory there, where the first launch with app data needs to place the
// persistent data link. So a data entry that was absent before the launch is
// removed again afterwards; one that existed is left alone, and so is a
// symlink, which is the persistent data link another launch of the bundle
// placed meanwhile.
func keepDataEntryAbsent(p StartParams) func() error {
	if !p.EnvironmentOnly || p.Dir == "" {
		return func() error { return nil }
	}
	entry := filepath.Join(p.Dir, "data")
	if _, err := os.Lstat(entry); !errors.Is(err, fs.ErrNotExist) {
		return func() error { return nil }
	}
	return func() error {
		// The launch ran app-supplied code in the bundle directory, so the
		// entry is reached through the directory itself.
		bundle, err := fsx.OpenDir(p.Dir)
		if err != nil {
			return fmt.Errorf("remove the data entry the environment setup created: %w", err)
		}
		defer bundle.Close()
		if info, err := bundle.Lstat("data"); err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if err := fsx.RemoveAllIn(bundle, "data"); err != nil {
			return fmt.Errorf("remove the data entry the environment setup created: %w", err)
		}
		return nil
	}
}

// applySharedMounts reconciles the complete desired set, including an empty
// set. This also cleans old worker-local links on the next cold start. Native
// read-only remains a convention; Docker enforces it with read-only binds.
func applySharedMounts(p StartParams) error {
	if p.EnvironmentOnly {
		return nil
	}
	dataDir := p.AppDataPath
	if dataDir == "" {
		dataDir = filepath.Join(p.Dir, "data")
	}
	// Jobs call Runtime.RunOnce directly rather than Manager.Start, so they
	// also need the same persistent data link as interactive consumers.
	if p.AppDataPath != "" && p.Dir != "" {
		if err := os.MkdirAll(dataDir, 0o750); err != nil {
			return err
		}
		if err := linkPersistentData(p.Dir, dataDir); err != nil {
			return err
		}
	}
	desired := make(map[string]bool, len(p.SharedMounts))
	for _, mount := range p.SharedMounts {
		if !validSharedSource(mount.SourceSlug) || mount.HostPath == "" {
			return errors.New("invalid shared mount")
		}
		desired[mount.SourceSlug] = true
	}
	shared, err := openSharedMounts(dataDir, len(desired) > 0)
	if err != nil || shared == nil {
		return err
	}
	defer shared.Close()
	entries, err := fs.ReadDir(shared.FS(), ".")
	if err != nil {
		return fmt.Errorf("read data/shared: %w", err)
	}
	for _, entry := range entries {
		if !desired[entry.Name()] && entry.Type()&os.ModeSymlink != 0 {
			if err := removeSharedMountLink(shared, entry.Name()); err != nil {
				return err
			}
		}
	}
	for _, mount := range p.SharedMounts {
		if err := os.MkdirAll(mount.HostPath, 0o750); err != nil {
			return fmt.Errorf("mkdir source data %s: %w", mount.HostPath, err)
		}
		link := mount.SourceSlug
		switch info, err := shared.Lstat(link); {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				if existing, err := shared.Readlink(link); err == nil && existing == mount.HostPath {
					continue
				}
			}
			return fmt.Errorf("data/shared/%s exists and is not a matching symlink (%s)", mount.SourceSlug, info.Mode())
		case !os.IsNotExist(err):
			return fmt.Errorf("lstat data/shared/%s: %w", link, err)
		}
		if err := shared.Symlink(mount.HostPath, link); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("symlink data/shared/%s: %w", link, err)
		} else if errors.Is(err, os.ErrExist) {
			// Concurrent replicas may have installed the same link.
			if target, readErr := shared.Readlink(link); readErr != nil || target != mount.HostPath {
				return fmt.Errorf("shared mount %s changed during startup", mount.SourceSlug)
			}
		}
	}
	return nil
}

// linkPersistentData makes the data entry of the bundle at bundleDir a symlink
// to dataDir, accepting one that is there already.
func linkPersistentData(bundleDir, dataDir string) error {
	bundle, err := fsx.OpenDir(bundleDir)
	if err != nil {
		return fmt.Errorf("link persistent data: %w", err)
	}
	defer bundle.Close()
	if err := bundle.Symlink(dataDir, "data"); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("link persistent data: %w", err)
		}
		if target, readErr := bundle.Readlink("data"); readErr != nil || target != dataDir {
			return errors.New("bundle data entry is not the expected persistent data symlink")
		}
	}
	return nil
}

// compile-time checks that NativeRuntime implements Runtime and Snapshotter.
var (
	_ Runtime     = (*NativeRuntime)(nil)
	_ Snapshotter = (*NativeRuntime)(nil)
)

// NativeRuntime runs app processes as direct OS child processes.
type NativeRuntime struct {
	outputPumpBinary string
	outputPumps      map[int]*outputPump
	observer         WorkloadObserver
	observationEnds  map[int]func()
	mu               sync.Mutex
	cmds             map[int]*exec.Cmd
	procs            map[int]*gops.Process // cached gopsutil handles for CPU delta computation

	// Per-app cgroup state, shared by warm-wake (Snapshotter) and native resource
	// limits. snapshotEnabled is the warm-wake intent; cgroupBaseReady is set once
	// ensureCgroupBase has prepared the delegated cgroup subtree (lazily, on the
	// first Start that needs it - warm-wake on, or a per-app limit set). cgroupBase
	// is the delegated base dir under which per-app cgroups are created; appCgroups
	// maps a running PID to its app cgroup dir so Suspend/Resume/teardown can find
	// it. All are guarded by mu (snapshotEnabled/reclaimMinFraction are set once at
	// startup before any Start, so reads of them need no lock).
	snapshotEnabled    bool
	reclaimMinFraction float64
	cgroupOnce         sync.Once
	cgroupBaseReady    bool
	cgroupBase         string
	appCgroups         map[int]string
	// oomBaseline records each running PID's cgroup oom-kill counter at placement
	// time; oomVerdict records, after exit, whether that counter advanced (a
	// kernel OOM-kill due to the per-app memory limit). Both guarded by mu.
	oomBaseline map[int]uint64
	oomVerdict  map[int]bool
	// limitsMemoryEnforced / limitsCPUEnforced report whether the corresponding
	// cgroup v2 controller is delegated to the service, so a per-app limit is
	// actually enforced (vs silently ignored). Set when ensureCgroupBase succeeds.
	limitsMemoryEnforced bool
	limitsCPUEnforced    bool

	// isolation is the process-isolation dial. When enabled (and the platform
	// supports it), Start/RunOnce launch the app through the re-exec sandbox shim
	// so Landlock confines it. Set once at startup before any Start.
	isolation sandbox.Level
}

// NewNativeRuntime returns a ready-to-use NativeRuntime.
func NewNativeRuntime() *NativeRuntime {
	return &NativeRuntime{
		observationEnds: make(map[int]func()),
		cmds:            make(map[int]*exec.Cmd),
		outputPumps:     make(map[int]*outputPump),
		procs:           make(map[int]*gops.Process),
		appCgroups:      make(map[int]string),
		oomBaseline:     make(map[int]uint64),
		oomVerdict:      make(map[int]bool),
	}
}

// SetOutputPump enables independently owned local stdout. Set before Start.
func (r *NativeRuntime) SetOutputPump(binary string) { r.outputPumpBinary = binary }

// SetSnapshot enables warm-wake (SIGSTOP freeze + per-app cgroup reclaim) and
// sets the reclaim-success threshold. Called once at startup from buildRuntime,
// before any Start. The delegated cgroup base is prepared lazily on the first
// Start that needs it (see ensureCgroupBase); if that preparation fails the
// runtime degrades gracefully and hibernates via Stop as before.
func (r *NativeRuntime) SetSnapshot(enabled bool, reclaimMinFraction float64) {
	r.snapshotEnabled = enabled
	r.reclaimMinFraction = reclaimMinFraction
}

// SetIsolation sets the native process-isolation dial. Called once at startup
// from buildRuntime, before any Start. If isolation is requested on a platform
// with no enforcement backend (non-Linux), it warns and runs without it rather
// than failing to start apps.
func (r *NativeRuntime) SetIsolation(level sandbox.Level) {
	if level.Enabled() && !sandbox.Supported() {
		slog.Warn("native isolation requested but unsupported on this platform; running without it",
			"isolation", string(level))
	}
	r.isolation = level
}

// sandboxWrap wraps the app command in the re-exec sandbox shim when isolation
// is enabled and supported, returning the argv to launch plus extra env (a
// private TMPDIR and the encoded spec). It creates the private temp dir. When
// isolation is off or unsupported it returns the command unchanged.
func (r *NativeRuntime) sandboxWrap(p StartParams) (argv, extraEnv []string, err error) {
	if !r.isolation.Enabled() || !sandbox.Supported() {
		return p.Command, nil, nil
	}
	if len(p.Command) == 0 {
		return nil, nil, fmt.Errorf("command must not be empty")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve self for sandbox: %w", err)
	}
	// The Landlock rules and the resolved command must be absolute. The shim runs
	// with its working dir set to the app dir and re-resolves relative paths
	// against it, so a relative app dir would double-path both the write rules
	// (silently dropped by IgnoreIfMissing, leaving the app unable to write its
	// own dir) and the executable. p.Dir is normally already absolute (config
	// resolves apps_dir at load), but normalize here so any caller passing a
	// relative dir is still confined correctly.
	appDir, err := filepath.Abs(p.Dir)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve app dir %q: %w", p.Dir, err)
	}
	dataDir := p.AppDataPath
	if dataDir != "" {
		if dataDir, err = filepath.Abs(dataDir); err != nil {
			return nil, nil, fmt.Errorf("resolve app data dir %q: %w", p.AppDataPath, err)
		}
	}
	// Resolve the executable to an absolute path in the parent, matching the
	// unsandboxed path's lookup (a bare name via the server PATH, a path with a
	// separator against the app working dir). Passing the resolved absolute path
	// to the shim keeps command resolution identical: the shim does not re-look-up
	// the name against the app-provided PATH, and a missing executable fails the
	// launch synchronously here.
	bin, err := resolveExecutable(p.Command[0], appDir)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve command %q: %w", p.Command[0], err)
	}
	cacheDir := p.AppCachePath
	if cacheDir != "" {
		if cacheDir, err = filepath.Abs(cacheDir); err != nil {
			return nil, nil, fmt.Errorf("resolve app cache dir %q: %w", p.AppCachePath, err)
		}
	}
	spec := sandbox.ComputeSpec(r.isolation, appDir, dataDir, cacheDir)
	enc, err := spec.Encode()
	if err != nil {
		return nil, nil, err
	}
	// A private TMPDIR inside the app dir (already writable) gives a well-behaved
	// app an isolated temp area. If it cannot be created (e.g. a read-only
	// deployment dir), fall back to the default /tmp - which stays writable under
	// standard - rather than failing the launch.
	tmpDir := filepath.Join(appDir, ".sandbox-tmp")
	if err := os.MkdirAll(tmpDir, 0o770); err != nil {
		slog.Warn("sandbox private tmp dir unavailable, leaving TMPDIR at the default", "dir", tmpDir, "err", err)
		tmpDir = ""
	}
	argv = append([]string{self, sandbox.ShimCommand, "--", bin}, p.Command[1:]...)
	extraEnv = sandboxLaunchEnv(appDir, tmpDir, enc)
	return argv, extraEnv, nil
}

// resolveExecutable returns the absolute path of name for a child whose working
// directory is workDir, matching os/exec + native launch semantics: a name
// containing a path separator is resolved relative to workDir (or used as is
// when absolute), otherwise it is looked up on the server PATH. Returning an
// absolute path lets the shim exec it directly without a second, app-PATH-
// dependent lookup.
func resolveExecutable(name, workDir string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(workDir, path)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%s is not an executable file", path)
		}
		return path, nil
	}
	return exec.LookPath(name)
}

// sandboxLaunchEnv builds the extra environment for a sandboxed launch. It
// redirects tool caches into the app's own writable tree: launchers like
// `uv run` must initialize a cache even with --frozen --no-sync, and under the
// read-only root that write would be denied and the app would fail to start, so
// UV_CACHE_DIR / XDG_CACHE_HOME (and TMPDIR, when tmpDir is non-empty) point at
// writable app subdirs. These are appended after the app's own env, so they take
// effect under the sandbox. Pure, so the cache contract is unit-testable on any
// platform.
func sandboxLaunchEnv(appDir, tmpDir, encSpec string) []string {
	env := []string{
		"UV_CACHE_DIR=" + filepath.Join(appDir, ".uv-cache"),
		"XDG_CACHE_HOME=" + filepath.Join(appDir, ".cache"),
		sandbox.EnvVar + "=" + encSpec,
	}
	if tmpDir != "" {
		env = append(env, "TMPDIR="+tmpDir)
	}
	return env
}

// withDelegateHint augments a cgroup-base preparation error with an actionable
// systemd remediation when the underlying failure is a permission / read-only
// class errno - the signature of a systemd unit that omits Delegate=. Without
// delegation systemd leaves the service's cgroup subtree root-owned, so a
// non-root service user cannot create or write it (EACCES/EPERM), the _supervisor
// mkdir fails, and warm-wake plus per-app limits silently degrade. The bare
// "permission denied" errno names nothing the operator can act on; this turns it
// into a one-line fix. Non-permission errors (e.g. the memory controller
// genuinely absent, or a non-linux stub) are returned unchanged, so the more
// specific "need systemd Delegate=memory" message from ensureDelegatedBase is
// never overwritten.
func withDelegateHint(err error) error {
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EROFS) {
		return fmt.Errorf("%w; add \"Delegate=%s\" (or Delegate=yes) to the [Service] "+
			"section of the systemd unit and reload so the service user can manage its cgroup "+
			"subtree (see deploy/systemd/shinyhub.service)", err, RequiredDelegatedControllers)
	}
	return err
}

// ensureCgroupBase prepares the delegated cgroup base exactly once, before the
// first child that needs it is forked, so the child is born in base/_supervisor
// (where shinyhub now lives) rather than base, which must stay empty of
// processes to delegate the memory controller. It backs both warm-wake (reclaim)
// and native resource limits. The caller decides when it is needed (warm-wake
// enabled, or a per-app limit set). Any failure leaves cgroupBaseReady false and
// both features degrade gracefully for the process lifetime.
func (r *NativeRuntime) ensureCgroupBase() {
	r.cgroupOnce.Do(func() {
		base, delegation, err := ensureDelegatedBase()
		if err != nil {
			slog.Warn("native: cgroup base unavailable; warm-wake and resource limits disabled", "err", withDelegateHint(err))
			return
		}
		r.mu.Lock()
		r.cgroupBase = base
		r.cgroupBaseReady = true
		// Memory is required for the base to come up, so it is enforced on success;
		// cpu is enforced only when its controller is also delegated (Delegate=cpu).
		r.limitsMemoryEnforced = true
		r.limitsCPUEnforced = delegation.CPU
		r.mu.Unlock()
		// pids_cap is logged alongside the limits an operator configures because it
		// is the one guard nothing else reports: an app never asks for it, so a
		// host where it does not bind looks identical to one where it does.
		slog.Info("native: cgroup base ready", "cgroup_base", base,
			"memory_enforced", true, "cpu_enforced", delegation.CPU, "pids_cap_enforced", delegation.Pids)
	})
}

// ResourceEnforcement reports whether per-app memory / cpu limits are actually
// enforced on this host (the controller is delegated to the service), preparing
// the cgroup base on first call. The UI/API surface this so an operator is not
// misled into thinking a limit applies when cgroup delegation is absent.
func (r *NativeRuntime) ResourceEnforcement() (memory, cpu bool) {
	r.ensureCgroupBase()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.limitsMemoryEnforced, r.limitsCPUEnforced
}

// unlimitedWithoutController reports whether a failed limit write needs no
// warning: no limit was requested and the controller's file does not exist, so
// no limit (stale or otherwise) can be in force.
func unlimitedWithoutController(limit int, err error) bool {
	return limit <= 0 && errors.Is(err, fs.ErrNotExist)
}

// placeInAppCgroup moves a just-started replica process into its own per-app
// cgroup. The cgroup serves two purposes: isolated memory reclaim on Suspend
// (warm-wake) and resource enforcement (memory.max / cpu.max) when the app sets
// a limit. It is created when the base is ready and either warm-wake is enabled
// or a memory/CPU limit is set. Failures are non-fatal: a setup failure means
// the replica hibernates via Stop instead of warm-freeze and runs uncapped; a
// limit write failure leaves the replica running without that cap (logged). A
// cpu.max write fails when the cpu controller is not delegated (no Delegate=cpu).
func (r *NativeRuntime) placeInAppCgroup(p StartParams, pid int) {
	r.mu.Lock()
	ready := r.cgroupBaseReady
	base := r.cgroupBase
	r.mu.Unlock()
	if !ready || (!r.snapshotEnabled && p.MemoryLimitMB <= 0 && p.CPUQuotaPercent <= 0) {
		return
	}
	cgroupName := appCgroupName(p.Slug, p.Index)
	if p.GenerationScoped {
		cgroupName = generationCgroupName(p.Slug, p.DeploymentID, p.Index)
	}
	dir, err := setupAppCgroup(base, cgroupName, pid)
	if err != nil {
		slog.Warn("native: per-app cgroup setup failed; no warm-wake or resource limits for this replica",
			"slug", p.Slug, "idx", p.Index, "err", err)
		return
	}
	// Fork-bomb guard: cap processes/threads so one app cannot exhaust the host
	// PID table. Applied whenever the cgroup exists, independent of memory/CPU.
	if err := setCgroupPidsMax(dir, defaultNativePidsMax); err != nil {
		slog.Warn("native: pids.max not applied; replica runs without a fork-bomb cap (needs Delegate=pids)",
			"slug", p.Slug, "idx", p.Index, "err", err)
	}
	// Write memory.max and cpu.max on every placement, "max" included.
	// setupAppCgroup reuses a directory whose previous teardown could not rmdir
	// it, so skipping the write for "no limit" would leave the previous
	// occupant's limit in force after the app's limit was lowered to 0.
	if err := setCgroupMemoryMax(dir, p.MemoryLimitMB); err != nil && !unlimitedWithoutController(p.MemoryLimitMB, err) {
		slog.Warn("native: memory limit not applied; replica may run uncapped or with a stale limit",
			"slug", p.Slug, "idx", p.Index, "limit_mb", p.MemoryLimitMB, "err", err)
	} else if err == nil && p.MemoryLimitMB > 0 {
		slog.Info("native: memory limit applied",
			"slug", p.Slug, "idx", p.Index, "limit_mb", p.MemoryLimitMB)
	}
	if err := setCgroupCPUMax(dir, p.CPUQuotaPercent); err != nil && !unlimitedWithoutController(p.CPUQuotaPercent, err) {
		slog.Warn("native: cpu limit not applied; replica may run uncapped or with a stale limit (needs Delegate=cpu)",
			"slug", p.Slug, "idx", p.Index, "quota_percent", p.CPUQuotaPercent, "err", err)
	} else if err == nil && p.CPUQuotaPercent > 0 {
		slog.Info("native: cpu limit applied",
			"slug", p.Slug, "idx", p.Index, "quota_percent", p.CPUQuotaPercent)
	}
	r.mu.Lock()
	r.appCgroups[pid] = dir
	r.oomBaseline[pid] = readAppCgroupOOMCount(dir)
	r.mu.Unlock()
}

// recordOOMVerdict reads the replica's cgroup oom-kill counter at exit and, if it
// advanced past the placement-time baseline, marks the pid OOM-killed. Called from
// Wait before teardown (which removes the cgroup dir). A no-op for untracked pids.
func (r *NativeRuntime) recordOOMVerdict(pid int) {
	r.mu.Lock()
	dir, ok := r.appCgroups[pid]
	base := r.oomBaseline[pid]
	r.mu.Unlock()
	if !ok {
		return
	}
	if cur := readAppCgroupOOMCount(dir); cur > base {
		r.mu.Lock()
		r.oomVerdict[pid] = true
		r.mu.Unlock()
	}
}

// ConsumeOOMKill reports whether the pid's last exit was a kernel OOM-kill and
// clears the per-pid OOM bookkeeping. Implements the manager's oomReporter.
func (r *NativeRuntime) ConsumeOOMKill(pid int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.oomVerdict[pid]
	delete(r.oomVerdict, pid)
	delete(r.oomBaseline, pid)
	return v
}

// ReadoptWarm re-registers the per-app cgroup of a replica adopted from a prior
// process life (after a server restart), so warm-wake (Suspend/Resume) works for
// it again. The cgroup survives the restart on disk; only this runtime's
// in-memory appCgroups mapping is lost, and Adopt - unlike Start - never rebuilds
// it. ReadoptWarm reconstructs the deterministic app-<slug>-<index> directory
// under the delegated base, confirms the adopted PID is still a member, and
// re-registers the mapping. It is the adoption-time analogue of placeInAppCgroup.
//
// Best-effort: ErrRuntimeNotSnapshotter when warm-wake is off or its base never
// came up (the caller stays silent; the replica hibernates via Stop as today);
// any other error means the cgroup is gone or no longer holds the PID (the
// caller logs and degrades).
func (r *NativeRuntime) ReadoptWarm(slug string, index, pid int) error {
	if !r.snapshotEnabled {
		return ErrRuntimeNotSnapshotter
	}
	r.ensureCgroupBase()
	r.mu.Lock()
	ready := r.cgroupBaseReady
	base := r.cgroupBase
	r.mu.Unlock()
	if !ready {
		return ErrRuntimeNotSnapshotter
	}
	dir := appCgroupDir(base, slug, index)
	ok, err := cgroupContainsPID(dir, pid)
	if err != nil {
		return fmt.Errorf("readopt warm %s/%d: %w", slug, index, err)
	}
	if !ok {
		return fmt.Errorf("readopt warm %s/%d: pid %d not in cgroup %s", slug, index, pid, dir)
	}
	r.mu.Lock()
	r.appCgroups[pid] = dir
	r.mu.Unlock()
	return nil
}

func (r *NativeRuntime) ReadoptDeploymentWarm(slug string, deploymentID int64, index, pid int) error {
	if !r.snapshotEnabled {
		return ErrRuntimeNotSnapshotter
	}
	r.ensureCgroupBase()
	r.mu.Lock()
	ready := r.cgroupBaseReady
	base := r.cgroupBase
	r.mu.Unlock()
	if !ready {
		return ErrRuntimeNotSnapshotter
	}
	for _, dir := range deploymentCgroupDirs(base, slug, deploymentID, index) {
		ok, err := cgroupContainsPID(dir, pid)
		if err != nil || !ok {
			continue
		}
		r.mu.Lock()
		r.appCgroups[pid] = dir
		r.mu.Unlock()
		return nil
	}
	return fmt.Errorf("readopt warm %s/%d: pid %d not found in deployment or legacy cgroup", slug, index, pid)
}

// ReadoptCgroup re-registers an adopted replica's per-app cgroup independent of
// warm-wake, so a limited replica adopted after a server restart can still be
// torn down and have its OOM-kills detected. Best-effort and idempotent: it
// no-ops when the delegated base is unavailable or the deterministic cgroup
// either does not exist or no longer holds the pid (i.e. the replica was
// uncapped). It re-seeds the OOM baseline so only post-readopt kills count.
func (r *NativeRuntime) ReadoptCgroup(slug string, index, pid int) error {
	r.ensureCgroupBase()
	r.mu.Lock()
	ready := r.cgroupBaseReady
	base := r.cgroupBase
	r.mu.Unlock()
	if !ready {
		return nil
	}
	dir := appCgroupDir(base, slug, index)
	ok, err := cgroupContainsPID(dir, pid)
	if err != nil || !ok {
		// No per-app cgroup for this replica (uncapped, no warm-wake), or it is
		// gone. Not an error: the replica simply has nothing to re-adopt.
		return nil
	}
	r.mu.Lock()
	r.appCgroups[pid] = dir
	if _, seeded := r.oomBaseline[pid]; !seeded {
		r.oomBaseline[pid] = readAppCgroupOOMCount(dir)
	}
	r.mu.Unlock()
	return nil
}

func (r *NativeRuntime) ReadoptDeploymentCgroup(slug string, deploymentID int64, index, pid int) error {
	r.ensureCgroupBase()
	r.mu.Lock()
	ready := r.cgroupBaseReady
	base := r.cgroupBase
	r.mu.Unlock()
	if !ready {
		return nil
	}
	for _, dir := range deploymentCgroupDirs(base, slug, deploymentID, index) {
		ok, err := cgroupContainsPID(dir, pid)
		if err != nil || !ok {
			continue
		}
		r.mu.Lock()
		r.appCgroups[pid] = dir
		if _, seeded := r.oomBaseline[pid]; !seeded {
			r.oomBaseline[pid] = readAppCgroupOOMCount(dir)
		}
		r.mu.Unlock()
		return nil
	}
	return nil
}

// HostPreparesDeps reports true: native runtime executes app processes on the
// host using its PATH, so bundle dependencies must be installed locally before
// Start.
func (r *NativeRuntime) HostPreparesDeps() bool { return true }

// AppBindHost returns "127.0.0.1": native processes share the host network and
// must only be reachable via the in-process proxy.
func (r *NativeRuntime) AppBindHost() string { return "127.0.0.1" }

// HostProvidesAppData reports that the native runtime provisions app data on
// the local host.
func (r *NativeRuntime) HostProvidesAppData() bool { return true }

func (r *NativeRuntime) Start(_ context.Context, p StartParams, logWriter io.Writer) (ReplicaEndpoint, error) {
	if len(p.Command) == 0 {
		return ReplicaEndpoint{}, fmt.Errorf("command must not be empty")
	}
	if err := applySharedMounts(p); err != nil {
		return ReplicaEndpoint{}, err
	}
	// Prepare the delegated cgroup base before forking (once) so the child is born
	// in base/_supervisor and can be moved into its own app cgroup below. Needed
	// when warm-wake is enabled or the app sets a memory/CPU limit.
	if r.snapshotEnabled || p.MemoryLimitMB > 0 || p.CPUQuotaPercent > 0 {
		r.ensureCgroupBase()
	}
	argv, extraEnv, err := r.sandboxWrap(p)
	if err != nil {
		return ReplicaEndpoint{}, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	var startupGuardReader, startupGuardWriter *os.File
	if p.GuardUntilAcknowledged {
		startupGuardReader, startupGuardWriter, err = os.Pipe()
		if err != nil {
			return ReplicaEndpoint{}, fmt.Errorf("create startup guard: %w", err)
		}
		// Original argv elements are passed as positional arguments and never
		// interpolated by the shell. The supervisor blocks before app code starts,
		// then execs under the same PID after durable acknowledgement. A control-
		// plane crash closes the pipe, so it exits without launching the app.
		guardScript := `if IFS= read -r startup_guard <&3; then exec 3<&-; exec "$@"; fi; exit 125`
		guardArgv := append([]string{"/bin/sh", "-c", guardScript, "shinyhub-startup-guard"}, argv...)
		cmd = exec.Command(guardArgv[0], guardArgv[1:]...)
		cmd.ExtraFiles = []*os.File{startupGuardReader}
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, p.LifetimeFiles...)
	cmd.Dir = p.Dir
	cmd.Env = append(nativeChildEnv(p), extraEnv...)
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter
	var pump *outputPump
	var output *os.File
	if local, ok := logWriter.(*LogFile); ok && r.outputPumpBinary != "" {
		pump, output, err = startOutputPump(r.outputPumpBinary, local)
		if err != nil {
			if startupGuardReader != nil {
				startupGuardReader.Close()
				startupGuardWriter.Close()
			}
			return ReplicaEndpoint{}, err
		}
		defer output.Close()
		cmd.Stdout, cmd.Stderr = output, output
	}

	// logWriter is not an *os.File, so os/exec hands the child a pipe and
	// cmd.Wait blocks until every holder of its write end closes it - not just
	// the leader. A launcher (uv, Rscript, a shell) forks a child that inherits
	// that end, so killing the leader alone left Wait blocked forever: the
	// manager never learned the replica had exited, no crash was recorded, and
	// the orphaned child went on serving on the replica's port with nothing
	// supervising it. WaitDelay bounds that wait, so the leader's death always
	// reaches Wait and the group reaping below can run.
	cmd.WaitDelay = leaderExitPipeGrace
	// Place the child in its own process group so signals can be sent to the
	// entire group, avoiding orphaned sub-processes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		if startupGuardReader != nil {
			_ = startupGuardReader.Close()
			_ = startupGuardWriter.Close()
		}
		if pump != nil {
			_ = pump.command.Process.Kill()
			pump.finish()
		}
		return ReplicaEndpoint{}, fmt.Errorf("start process: %w", err)
	}
	if startupGuardReader != nil {
		_ = startupGuardReader.Close()
	}
	pid := cmd.Process.Pid
	r.mu.Lock()
	r.cmds[pid] = cmd
	if pump != nil {
		r.outputPumps[pid] = pump
	}
	r.mu.Unlock()
	// Move the replica into its own cgroup for isolated warm-wake reclaim and to
	// enforce memory.max / cpu.max when a limit is set. No-op when neither
	// warm-wake nor a limit applies, or when cgroup v2 delegation is unavailable;
	// failures degrade gracefully (stop-hibernate / uncapped).
	r.placeInAppCgroup(p, pid)
	r.ObserveWorkload(p, RunHandle{PID: pid})
	ep := ReplicaEndpoint{
		URL:            fmt.Sprintf("http://127.0.0.1:%d", p.Port),
		Provider:       "native",
		WorkerID:       strconv.Itoa(pid),
		Handle:         RunHandle{PID: pid},
		DetachedOutput: pump != nil,
	}
	// Assign only a concrete non-nil file. Converting a nil *os.File directly
	// into io.WriteCloser would create a non-nil interface and make ordinary,
	// unguarded starts attempt to write through a nil receiver.
	if startupGuardWriter != nil {
		ep.StartupGuard = startupGuardWriter
	}
	return ep, nil
}

func (r *NativeRuntime) Signal(handle RunHandle, sig syscall.Signal) error {
	// ESRCH means the process group is already gone — treat as a no-op so
	// Stop remains idempotent when the process exits before SIGTERM arrives.
	if err := syscall.Kill(-handle.PID, sig); err != nil && err != syscall.ESRCH {
		return fmt.Errorf("signal %v to pgid %d: %w", sig, handle.PID, err)
	}
	return nil
}

func (r *NativeRuntime) Wait(ctx context.Context, handle RunHandle) error {
	r.mu.Lock()
	cmd, ok := r.cmds[handle.PID]
	if ok {
		delete(r.cmds, handle.PID)
	}
	r.mu.Unlock()

	if !ok {
		// Adopted process: this runtime instance never started it, so we have
		// no *exec.Cmd to wait on. Once the recorded leader exits, actively reap
		// the remaining launch group; otherwise an orphan child can keep a dead
		// slot looking live forever.
		err := waitForPIDExit(ctx, handle.PID)
		if err == nil {
			err = killOrphanedProcessGroup(handle.PID, 10*time.Second)
		}
		// Read the OOM counter before teardown removes the cgroup dir.
		r.recordOOMVerdict(handle.PID)
		r.finishObservation(handle.PID)
		r.teardownAppCgroupFor(handle.PID)
		// Stats() lazily caches a gops.Process handle per PID for CPU-delta
		// computation, and the metrics poller calls Stats() for adopted handles
		// exactly like spawned ones. Without this, a PID that only ever exited
		// through this branch would keep its stale handle forever; gopsutil
		// re-reads /proc by PID number with no creation-time identity check, so
		// a later PID reuse would silently attribute the reused PID's CPU/RSS to
		// this dead entry's baseline. Mirrors the delete(r.procs, ...) below for
		// the spawned-process exit path.
		r.mu.Lock()
		delete(r.procs, handle.PID)
		r.mu.Unlock()
		return err
	}

	rootErr := cmd.Wait()
	r.mu.Lock()
	pump := r.outputPumps[handle.PID]
	delete(r.outputPumps, handle.PID)
	r.mu.Unlock()
	if pump != nil {
		defer pump.finish()
	}
	// cmd.Wait observes only the process-group leader. Anything left in its PGID
	// is now orphaned from the serving runtime and must be killed before the
	// manager reports the slot exited or permits replacement/publication.
	groupErr := killOrphanedProcessGroup(handle.PID, 10*time.Second)

	r.mu.Lock()
	delete(r.procs, handle.PID)
	r.mu.Unlock()
	// The process has exited, so its cgroup is now empty and can be removed.
	// Read the OOM counter first: teardown rmdirs the cgroup.
	r.recordOOMVerdict(handle.PID)
	r.finishObservation(handle.PID)
	r.teardownAppCgroupFor(handle.PID)
	if groupErr != nil {
		return groupErr
	}
	return wrapExitError(rootErr)
}

// wrapExitError converts a raw *exec.ExitError into *ProcessExitError so a
// caller can distinguish a genuine, code/signal-carrying exit from a
// transport or timeout failure that proves nothing about whether the process
// is still alive. Any other error (including nil) passes through unchanged.
func wrapExitError(err error) error {
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return err
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return &ProcessExitError{Code: -1, Signal: status.Signal()}
	}
	return &ProcessExitError{Code: exitErr.ExitCode()}
}

// teardownAppCgroupFor removes a replica's per-app cgroup once its process has
// exited and forgets the mapping. A no-op for a pid that was never tracked
// (warm-wake off, setup failed, or an adopted process from a prior instance).
func (r *NativeRuntime) teardownAppCgroupFor(pid int) {
	r.mu.Lock()
	dir, ok := r.appCgroups[pid]
	if ok {
		delete(r.appCgroups, pid)
	}
	r.mu.Unlock()
	if !ok {
		return
	}
	// A replica whose child called setsid() escapes the process group SIGKILL
	// (killOrphanedProcessGroup signals the PGID; a detached child is not a member
	// of it) and can outlive its parent, still holding a membership in this
	// cgroup. Reap any such survivor first, exactly as placeJobInCgroup's teardown
	// does for one-shot jobs, so rmdir does not EBUSY-leak the cgroup (which would
	// then also carry a stale memory.max/cpu.max into whatever replica reuses this
	// directory next).
	killAppCgroupProcs(dir)
	if err := teardownAppCgroup(dir); err != nil {
		slog.Warn("native: app cgroup teardown failed", "pid", pid, "dir", dir, "err", err)
	}
}

// adoptedPollInterval is how often we re-check a PID we don't own. Two seconds
// keeps watcher restart latency tight without measurable CPU overhead.
const adoptedPollInterval = 2 * time.Second

func waitForPIDExit(ctx context.Context, pid int) error {
	ticker := time.NewTicker(adoptedPollInterval)
	defer ticker.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			return nil
		}
		// EPERM means the PID still exists but is owned by another user; any
		// other error (including nil) means we should keep polling.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

const processGroupPollInterval = 25 * time.Millisecond

func waitForProcessGroupExit(ctx context.Context, pgid int) error {
	ticker := time.NewTicker(processGroupPollInterval)
	defer ticker.Stop()
	for {
		err := syscall.Kill(-pgid, 0)
		if err == syscall.ESRCH {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// leaderExitPipeGrace is how long cmd.Wait keeps draining the log pipe after
// the leader has exited. It only ever elapses when something other than the
// leader still holds the write end, which is exactly the orphan case, and the
// group is killed immediately afterwards - so the only output it can cost is
// what an orphan would have written inside the window. Well under the
// watchdog's interval, so an orphaned replica is reaped within one tick
// rather than outliving the server's attention entirely.
const leaderExitPipeGrace = 5 * time.Second

func killOrphanedProcessGroup(pgid int, timeout time.Duration) error {
	if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
		return nil
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := waitForProcessGroupExit(ctx, pgid); err != nil {
		return fmt.Errorf("orphaned process group %d survived SIGKILL: %w", pgid, err)
	}
	return nil
}

// Stats reports the handle's CPU rate and RSS. The cached *gops.Process per PID
// is what makes the rate possible: Percent(0) subtracts the reading it stored on
// that handle last time, so the first call for a PID has no baseline and returns
// a nil rate rather than 0.
func (r *NativeRuntime) Stats(_ context.Context, handle RunHandle) (*float64, uint64, error) {
	r.mu.Lock()
	p, primed := r.procs[handle.PID]
	if !primed {
		var err error
		p, err = gops.NewProcess(int32(handle.PID))
		if err != nil {
			r.mu.Unlock()
			return nil, 0, fmt.Errorf("process %d: %w", handle.PID, err)
		}
		r.procs[handle.PID] = p
	}
	r.mu.Unlock()

	cpu, err := p.Percent(0)
	if err != nil {
		r.mu.Lock()
		delete(r.procs, handle.PID)
		r.mu.Unlock()
		return nil, 0, fmt.Errorf("cpu percent: %w", err)
	}
	mem, err := p.MemoryInfo()
	if err != nil {
		r.mu.Lock()
		delete(r.procs, handle.PID)
		r.mu.Unlock()
		return nil, 0, fmt.Errorf("memory info: %w", err)
	}
	if !primed {
		return nil, mem.RSS, nil
	}
	return &cpu, mem.RSS, nil
}

// jobHasLimit reports whether a one-shot job run carries a per-replica resource
// limit that the native runtime should enforce via a dedicated cgroup.
func jobHasLimit(p StartParams) bool {
	return p.JobRunID != 0 && (p.MemoryLimitMB > 0 || p.CPUQuotaPercent > 0)
}

// placeJobInCgroup moves a one-shot job process into its OWN cgroup
// (job-<slug>-<runID>, never a live replica's app-<slug>-<index>) and applies the
// app's memory/CPU limits, returning a teardown closure for the caller to defer.
// Best-effort: returns a no-op when no limit is set or the delegated base is
// unavailable (the job then runs uncapped, exactly as before this existed).
func (r *NativeRuntime) placeJobInCgroup(p StartParams, pid int) func() {
	noop := func() {}
	if !jobHasLimit(p) {
		return noop
	}
	r.mu.Lock()
	ready := r.cgroupBaseReady
	base := r.cgroupBase
	r.mu.Unlock()
	if !ready {
		return noop
	}
	dir, err := setupAppCgroup(base, jobCgroupName(p.Slug, p.JobRunID), pid)
	if err != nil {
		slog.Warn("native: per-job cgroup setup failed; job runs uncapped",
			"slug", p.Slug, "run_id", p.JobRunID, "err", err)
		return noop
	}
	if err := setCgroupPidsMax(dir, defaultNativePidsMax); err != nil {
		slog.Warn("native: job pids.max not applied; job runs without a fork-bomb cap (needs Delegate=pids)",
			"slug", p.Slug, "run_id", p.JobRunID, "err", err)
	}
	if p.MemoryLimitMB > 0 {
		if err := setCgroupMemoryMax(dir, p.MemoryLimitMB); err != nil {
			slog.Warn("native: job memory limit not applied; job runs uncapped",
				"slug", p.Slug, "run_id", p.JobRunID, "limit_mb", p.MemoryLimitMB, "err", err)
		}
	}
	if p.CPUQuotaPercent > 0 {
		if err := setCgroupCPUMax(dir, p.CPUQuotaPercent); err != nil {
			slog.Warn("native: job cpu limit not applied; job runs uncapped (needs Delegate=cpu)",
				"slug", p.Slug, "run_id", p.JobRunID, "quota_percent", p.CPUQuotaPercent, "err", err)
		}
	}
	r.mu.Lock()
	r.appCgroups[pid] = dir
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.appCgroups, pid)
		r.mu.Unlock()
		// A one-shot job may background children that outlive its main process and
		// stay in this cgroup. Reap them first so rmdir does not EBUSY-leak the
		// cgroup (and the orphans). For a job whose process group is intact this is
		// belt-and-suspenders; for children that escaped the group via setsid the
		// cgroup membership is the authoritative handle.
		killAppCgroupProcs(dir)
		if err := teardownAppCgroup(dir); err != nil {
			slog.Warn("native: job cgroup teardown failed", "slug", p.Slug, "run_id", p.JobRunID, "dir", dir, "err", err)
		}
	}
}

// RunOnce blocks until the process exits or ctx is cancelled. On ctx cancel,
// the process group receives SIGTERM, then SIGKILL after a 10-second grace.
func (r *NativeRuntime) RunOnce(ctx context.Context, p StartParams, logWriter io.Writer) (ExitInfo, error) {
	restore := keepDataEntryAbsent(p)
	info, err := r.runOneShot(ctx, p, logWriter)
	if restoreErr := restore(); err == nil && restoreErr != nil {
		return ExitInfo{}, restoreErr
	}
	return info, err
}

func (r *NativeRuntime) runOneShot(ctx context.Context, p StartParams, logWriter io.Writer) (ExitInfo, error) {
	if len(p.Command) == 0 {
		return ExitInfo{}, fmt.Errorf("command must not be empty")
	}
	if err := applySharedMounts(p); err != nil {
		return ExitInfo{}, err
	}
	// Prepare the delegated cgroup base before forking (once) when this job needs
	// a limit, so the child is born in base/_supervisor and can be moved into its
	// own job cgroup below.
	if jobHasLimit(p) {
		r.ensureCgroupBase()
	}
	// One-shot jobs (e.g. scheduled runs) are app code too, so they get the same
	// isolation as the long-running Start path.
	argv, extraEnv, err := r.sandboxWrap(p)
	if err != nil {
		return ExitInfo{}, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = p.Dir
	cmd.Env = append(nativeChildEnv(p), extraEnv...)
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter
	// Same pipe ownership as Start: a descendant holding the log pipe keeps
	// cmd.Wait blocked past the leader's exit. Here the ctx branch below is the
	// usual rescue, so this bounds only the case where the job runs under a ctx
	// with no deadline and would otherwise never be reported finished.
	cmd.WaitDelay = leaderExitPipeGrace
	cmd.SysProcAttr = oneShotSysProcAttr()
	cmd.ExtraFiles = append(cmd.ExtraFiles, p.LifetimeFiles...)
	if local, ok := logWriter.(*LogFile); ok && r.outputPumpBinary != "" {
		// A run outlives a crash of the controller, so its output cannot
		// depend on a copy loop in here.
		pump, output, err := startOutputPump(r.outputPumpBinary, local)
		if err != nil {
			return ExitInfo{}, err
		}
		// Deferred calls run in reverse: the write end closes first.
		defer pump.drain()
		defer output.Close()
		cmd.Stdout, cmd.Stderr = output, output
	}

	if err := cmd.Start(); err != nil {
		return ExitInfo{}, fmt.Errorf("start one-shot: %w", err)
	}
	// Cap the job in its own cgroup; teardown on every exit path (success,
	// error, ctx timeout/cancel) via defer.
	teardownJob := r.placeJobInCgroup(p, cmd.Process.Pid)
	defer teardownJob()
	if r.observer != nil {
		// Registration and final accounting precede cgroup teardown. Export is
		// asynchronous and cannot hold up the command on a collector outage.
		r.ObserveWorkload(p, RunHandle{PID: cmd.Process.Pid})
		defer r.finishObservation(cmd.Process.Pid)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	var waitErr error
	select {
	case <-ctx.Done():
		if err := terminateOneShotProcessGroup(cmd.Process.Pid, 10*time.Second); err != nil {
			return ExitInfo{}, err
		}
		<-waitDone // reap the group leader after physical group confirmation
		return ExitInfo{Code: -1, Signaled: true}, nil
	case waitErr = <-waitDone:
		// A root process can report success while a background descendant keeps
		// mutating data and holding the inherited publication flock. The one-shot
		// is not physically complete until its entire launch PGID is absent.
		if err := waitForProcessGroupExit(ctx, cmd.Process.Pid); err != nil {
			if ctx.Err() != nil {
				if stopErr := terminateOneShotProcessGroup(cmd.Process.Pid, 10*time.Second); stopErr != nil {
					return ExitInfo{}, stopErr
				}
				return ExitInfo{Code: -1, Signaled: true}, nil
			}
			return ExitInfo{}, fmt.Errorf("wait one-shot process group: %w", err)
		}
		if waitErr == nil {
			return ExitInfo{Code: 0}, nil
		}
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			ws, _ := exitErr.Sys().(syscall.WaitStatus)
			if ws.Signaled() {
				return ExitInfo{Code: -1, Signaled: true}, nil
			}
			return ExitInfo{Code: exitErr.ExitCode()}, nil
		}
		return ExitInfo{}, fmt.Errorf("wait one-shot: %w", waitErr)
	}
}

func terminateOneShotProcessGroup(pgid int, grace time.Duration) error {
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	waitCtx, cancel := context.WithTimeout(context.Background(), grace)
	err := waitForProcessGroupExit(waitCtx, pgid)
	cancel()
	if err == nil {
		return nil
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	waitCtx, cancel = context.WithTimeout(context.Background(), grace)
	err = waitForProcessGroupExit(waitCtx, pgid)
	cancel()
	if err != nil {
		return fmt.Errorf("one-shot process group %d did not terminate after SIGKILL: %w", pgid, err)
	}
	return nil
}

// InheritsLifetimeFiles reports that Start and RunOnce pass
// StartParams.LifetimeFiles through exec to the native command tree.
func (r *NativeRuntime) InheritsLifetimeFiles() bool { return true }

// Suspend freezes a replica's process group (SIGSTOP) and reclaims its resident
// memory to swap via its per-app cgroup's memory.reclaim, returning freed=true
// only when the reclaimed fraction meets the configured threshold. On any
// non-(true,nil) result it sends SIGCONT so the process is left normally
// stoppable. When warm-wake is disabled or its cgroup base never came up it
// reports ErrRuntimeNotSnapshotter so the watcher hibernates via Stop; a replica
// that was started without a per-app cgroup reports (false, nil) for the same
// fallback without flagging the whole runtime as non-snapshotting.
func (r *NativeRuntime) Suspend(_ context.Context, handle RunHandle) (bool, error) {
	if !r.snapshotEnabled {
		return false, ErrRuntimeNotSnapshotter
	}
	r.mu.Lock()
	ready := r.cgroupBaseReady
	dir, tracked := r.appCgroups[handle.PID]
	r.mu.Unlock()
	if !ready {
		return false, ErrRuntimeNotSnapshotter
	}
	if !tracked {
		// This replica has no per-app cgroup (setup failed, or it predates
		// delegation): it cannot be warm-frozen, so cold-stop it.
		return false, nil
	}

	pid := handle.PID
	// Freeze the whole process group so its memory is stable across the reclaim.
	if err := syscall.Kill(-pid, syscall.SIGSTOP); err != nil {
		if err == syscall.ESRCH {
			return false, fmt.Errorf("suspend: process group %d is gone", pid)
		}
		return false, fmt.Errorf("sigstop pgid %d: %w", pid, err)
	}
	cont := func(reason string) {
		if cerr := syscall.Kill(-pid, syscall.SIGCONT); cerr != nil && cerr != syscall.ESRCH {
			slog.Warn("native: sigcont after "+reason, "pid", pid, "err", cerr)
		}
	}
	preMem, err := appCgroupCurrentMemory(dir)
	if err != nil {
		cont("failed pre-measure")
		return false, fmt.Errorf("measure memory before reclaim: %w", err)
	}
	if err := reclaimAppCgroup(dir, preMem); err != nil {
		cont("failed reclaim")
		return false, fmt.Errorf("reclaim: %w", err)
	}
	postMem, err := appCgroupCurrentMemory(dir)
	if err != nil {
		cont("failed post-measure")
		return false, fmt.Errorf("measure memory after reclaim: %w", err)
	}
	if !reclaimFreed(preMem, postMem, r.reclaimMinFraction) {
		// Not enough RAM freed (e.g. no swap): thaw and let the caller Stop, which
		// frees all the RAM. Never leave a frozen-but-resident idle app.
		cont("insufficient reclaim")
		return false, nil
	}
	// Success: leave the process group frozen with its memory reclaimed.
	return true, nil
}

// Resume thaws a previously suspended replica (SIGCONT). It is idempotent:
// SIGCONT on an already-running process group is a no-op. The PID and port are
// preserved, so the route URL is unchanged and the returned endpoint carries an
// empty URL for the Manager to preserve the known route. A vanished process
// group (ESRCH) is a genuine error so the caller cold-boots; its now-empty cgroup
// is reclaimed by the replica's Wait.
func (r *NativeRuntime) Resume(_ context.Context, handle RunHandle) (ReplicaEndpoint, error) {
	pid := handle.PID
	if err := syscall.Kill(-pid, syscall.SIGCONT); err != nil {
		if err == syscall.ESRCH {
			return ReplicaEndpoint{}, fmt.Errorf("resume: process group %d is gone", pid)
		}
		return ReplicaEndpoint{}, fmt.Errorf("sigcont pgid %d: %w", pid, err)
	}
	return ReplicaEndpoint{Provider: "native", WorkerID: strconv.Itoa(pid), Handle: handle}, nil
}

// SupportsGuardedStart advertises that durable identity can precede execution.
func (r *NativeRuntime) SupportsGuardedStart() bool { return true }
