package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/rvben/shinyhub/internal/appenv"
	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/safego"
	"github.com/rvben/shinyhub/internal/storage"
	"github.com/rvben/shinyhub/internal/tracing"
)

// EnvResolver returns the per-app environment for the given slug as two
// "KEY=VALUE" slices: env holds non-secret values, secretEnv holds decrypted
// secret values. They are kept separate so a runtime can deliver secrets out of
// band (e.g. the Fargate task definition's secrets block) instead of as
// plaintext. It is called during Start to inject per-app env before launch.
type EnvResolver func(slug string) (env []string, secretEnv []string, err error)

// dropReservedKeys returns env with every "KEY=VALUE" entry whose key also
// appears in reserved removed. It is used to stop a per-app secret from
// shadowing an authoritative deploy/platform-supplied variable (the reserved
// set) that is injected later in the child environment.
func dropReservedKeys(env, reserved []string) []string {
	if len(env) == 0 || len(reserved) == 0 {
		return env
	}
	reservedKeys := make(map[string]struct{}, len(reserved))
	for _, kv := range reserved {
		if i := strings.IndexByte(kv, '='); i > 0 {
			reservedKeys[kv[:i]] = struct{}{}
		}
	}
	out := env[:0:0]
	for _, kv := range env {
		i := strings.IndexByte(kv, '=')
		if i > 0 {
			if _, ok := reservedKeys[kv[:i]]; ok {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

// PlatformDefaultEnvResolver returns "KEY=VALUE" platform defaults that should
// be set BEFORE the user's per-app env, so user values win on duplicate keys.
// This is the slot for OTEL_* env vars that the operator configures
// platform-wide but each app may still override per-app via the env-var UI.
// Returning nil disables the hook.
type PlatformDefaultEnvResolver func(slug string, replica int) []string

// SharedMountResolver returns the shared mounts for a slug. Empty slice means
// no mounts. Called once per Start; failures abort the start.
type SharedMountResolver func(slug string) ([]SharedMount, error)

type Status string

const (
	StatusStarting  Status = "starting"
	StatusRunning   Status = "running"
	StatusStopped   Status = "stopped"
	StatusCrashed   Status = "crashed"
	StatusLost      Status = "lost"
	StatusUnknown   Status = "unknown"
	StatusSuspended Status = "suspended"
)

// DefaultTier is the tier name a replica runs under when StartParams.Tier is
// empty. Single-node deployments use exactly this one tier.
const DefaultTier = "local"

type ProcessInfo struct {
	Slug         string
	AppID        int64
	Index        int
	PID          int
	Port         int
	Status       Status
	Tier         string
	Provider     string
	EndpointURL  string
	WorkerID     string
	AppVersion   string
	DeploymentID int64
	// PythonInstrumentationMissing is set when an inferred Python command
	// starts without auto-instrumentation. Adopted processes have no launch evidence.
	PythonInstrumentationMissing bool
	// LogRunID identifies this concrete execution. Replica Index identifies a
	// reusable pool slot; LogRunID changes on every cold start.
	LogRunID string
	// OOMKilled is set when this replica's most recent exit was a kernel
	// OOM-kill (it exceeded its memory limit). Used to surface a crash reason
	// that names the limit rather than a generic crash.
	OOMKilled bool
}

// ExitVerdict records how a replica's most recent process exited. It survives
// the entry being replaced on restart so the watcher can still name an OOM-kill
// after the crash-restart budget is spent.
type ExitVerdict struct {
	// RunID binds the verdict to one concrete execution rather than the reusable
	// replica index.
	RunID     string
	OOMKilled bool
	// MemoryLimitMB is the enforced per-replica limit at the time of the exit
	// (0 when unknown, e.g. an adopted process). The watcher falls back to the
	// app's stored limit when this is 0.
	MemoryLimitMB int
	ExitCode      *int
	Signal        string
	Reason        string
	RestartCount  int
	At            time.Time
}

func replicaExitVerdict(waitErr error, oom bool, memoryLimitMB int, prior ExitVerdict) ExitVerdict {
	v := ExitVerdict{
		OOMKilled: oom, MemoryLimitMB: memoryLimitMB,
		RestartCount: prior.RestartCount + 1, At: time.Now(),
	}
	var nativeErr *exec.ExitError
	var runtimeErr *ProcessExitError
	switch {
	case errors.As(waitErr, &nativeErr):
		if ws, ok := nativeErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			v.Signal = exitSignalName(ws.Signal())
		} else {
			code := nativeErr.ExitCode()
			v.ExitCode = &code
		}
	case errors.As(waitErr, &runtimeErr):
		if runtimeErr.Signal != 0 {
			v.Signal = exitSignalName(runtimeErr.Signal)
		} else {
			code := runtimeErr.Code
			v.ExitCode = &code
		}
	case waitErr == nil:
		code := 0
		v.ExitCode = &code
	}

	switch {
	case oom && memoryLimitMB > 0:
		v.Reason = fmt.Sprintf("kernel OOM-killed replica at memory_limit_mb=%d", memoryLimitMB)
	case oom:
		v.Reason = "kernel OOM-killed replica"
	case v.Signal != "":
		v.Reason = "replica terminated by " + v.Signal
	case v.ExitCode != nil:
		v.Reason = fmt.Sprintf("replica exited with code %d", *v.ExitCode)
	case waitErr != nil:
		v.Reason = waitErr.Error()
	default:
		v.Reason = "replica process exited unexpectedly"
	}
	return v
}

func exitSignalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGSEGV:
		return "SIGSEGV"
	case syscall.SIGABRT:
		return "SIGABRT"
	case syscall.SIGHUP:
		return "SIGHUP"
	default:
		return fmt.Sprintf("signal %d", sig)
	}
}

type StartParams struct {
	Slug string
	// AppID is the owning app's numeric DB id. It is used to namespace per-app
	// external resources (e.g. Fargate secret store names and task-definition
	// families) so a delete-then-recreate of the same slug never collides.
	// Zero when unknown (paths that do not touch per-app external resources).
	AppID   int64
	Index   int
	Tier    string // runtime tier; empty => DefaultTier
	Dir     string
	Command []string
	Port    int
	// HostPublishPort, when non-zero, is the host port to publish the
	// in-container bind Port to. The control plane allocates Port (baked into
	// the command and PORT env); a remote worker allocates HostPublishPort on
	// its own host. Zero means publish to the same port as Port (local case).
	HostPublishPort int
	Env             []string
	// SecretEnv carries decrypted secret env vars ("KEY=VALUE"), kept in a slice
	// separate from Env. Every runtime currently injects SecretEnv as plaintext
	// alongside Env (the native, Docker, and Fargate runtimes concatenate the
	// two; a key is either secret or not, so the order is immaterial). The slice
	// is kept distinct so the Fargate runtime can later route these values
	// through the task definition's secrets block instead of plaintext task
	// overrides; until then secret values are NOT hidden from ecs:DescribeTasks.
	SecretEnv   []string
	AppDataPath string // host path to per-app data dir; empty disables data-dir wiring in runtime
	// EnvironmentOnly marks a one-shot launch that only builds the command's
	// environment. It gets no app data and the runtime leaves the bundle's
	// data link and shared mounts as they are: the launch must neither
	// create nor reconcile them, since the bundle's `data` can be the live
	// persistent data dir whose shared links consumers are using.
	EnvironmentOnly bool
	// AppCachePath is the host path of this activation's result cache
	// namespace, and AppCacheMaxMB its size bound. An empty path leaves the
	// cache unwired: the app sees no SHINYHUB_CACHE_DIR and caches in memory.
	AppCachePath                 string
	AppCacheMaxMB                int
	MemoryLimitMB                int           // 0 = no limit
	CPUQuotaPercent              int           // 0 = no limit; 100 = 1 full core
	SharedMounts                 []SharedMount // resolved by caller before Start/RunOnce
	AppVersion                   string        // app version stamped onto labels/metadata
	DeploymentID                 int64         // owning deployment; 0 when unknown
	PythonInstrumentationMissing bool
	// GenerationScoped starts this replica beside the currently active pool.
	// Its deployment ID becomes part of the manager's internal pool identity,
	// while Slug remains the public app identity passed to the runtime.
	GenerationScoped bool
	ContentDigest    string // bundle content digest; "" when unknown (remote runtime pulls by this)
	// TargetWorker pins this replica to a specific worker node id. Deploy
	// pre-plans a multi-replica pool's worker assignments up front (so a
	// concurrent batch spreads instead of every replica self-placing onto the
	// same least-loaded worker against an identical pre-deploy snapshot) and
	// stamps the chosen worker here. Empty means the runtime self-places against
	// live load, which is correct for a single-replica boot (e.g. a watchdog
	// restart). Runtimes that do not route to workers ignore it.
	TargetWorker string
	// MaxSessions is the per-replica active-connection hard cap enforced at the
	// worker data plane. 0 means no cap. Persisted as a Docker label so re-adoption
	// after an agent restart restores the same limit.
	MaxSessions int
	// JobRunID, when non-zero, marks this as a one-shot scheduled-job run (via
	// RunOnce, not Start). It namespaces the job's own cgroup (job-<slug>-<runID>)
	// so a capped job never shares replica 0's app-<slug>-0 cgroup.
	JobRunID int64
	// JobSchedule is the immutable schedule name for workload observability.
	JobSchedule string
	// LifetimeFiles are host descriptors whose open-file lifetime must cover the
	// entire native process tree. Native Start and RunOnce pass them through exec
	// so descendants inherit the same open file descriptions. Other
	// runtimes intentionally ignore them; callers must not place secrets in
	// these descriptors.
	LifetimeFiles []*os.File
	// LaunchReservationHeld tells Manager.Start that the caller already owns the
	// host launch reservation. GuardUntilAcknowledged is used by activation:
	// native app code cannot exec until ReplicaStarted durably records its PID.
	LaunchReservationHeld  bool
	GuardUntilAcknowledged bool
	// LaunchID is a durable launch intent identifier for runtime discovery.
	LaunchID string
}

// LogRun describes the durable lifecycle metadata emitted for one process
// start. The Manager owns identity and timestamps; persistence is injected so
// the process package remains independent of the database implementation.
type LogRun struct {
	RunID        string
	Slug         string
	AppID        int64
	ReplicaIndex int
	DeploymentID int64
	AppVersion   string
	Tier         string
	Provider     string
	ExternalLogs *ExternalLogs
	Status       Status
	StartedAt    time.Time
	FinishedAt   time.Time
	OOMKilled    bool
	ExitCode     *int
	Signal       string
	ExitReason   string
}

type LogRunRecorder struct {
	Begin   func(LogRun) error
	Running func(LogRun) error
	Finish  func(LogRun) error
}

// LogRunSinkFactory creates an additional durable output sink for a run after
// its lifecycle record exists. It is used by clustered deployments to mirror
// local output into shared storage without coupling process management to a
// database implementation.
type LogRunSinkFactory func(LogRun) (io.WriteCloser, error)

// ConsumerLifetimeResolver acquires a shared physical-lifetime fence for one
// app start. Start closes the parent descriptor after Runtime.Start returns;
// native children inherit it until their complete process tree exits.
type ConsumerLifetimeResolver func(appID int64) (release func(), file *os.File, err error)

type entry struct {
	info   *ProcessInfo
	handle RunHandle
	tier   string
	logRun *LogRun
	// finishFailed marks a run whose exit monitor recorded a terminal verdict
	// on logRun but could not persist it (transient store error). The in-memory
	// run is then the only copy of the verdict, so whoever drops this entry
	// must retry the persist first. Guarded by Manager.mu.
	finishFailed bool
	done         chan struct{}
	ownsOutput   bool
	stopped      bool
	startupGuard io.WriteCloser
	// incarnation identifies this exact occupancy of the slot, assigned
	// monotonically by the Manager when Start or Adopt creates the entry. It
	// disambiguates the slot across PID reuse and lets a queued stop retry
	// target the process it originally meant to stop, never a replacement that
	// has since taken the slot.
	incarnation uint64
	// exitObserved is set by the exit-monitor goroutine only once rt.Wait has
	// genuinely proven the process gone (returned nil or a *ProcessExitError),
	// never merely because done closed - done also closes when the monitor
	// itself panics, which proves nothing. Every point that reports a confirmed
	// stop requires this, not just a closed done.
	exitObserved bool
	// stopPending marks an entry whose confirmed stop could not prove the
	// process exited. While set, Start refuses to replace this slot and the
	// watcher skips it for both crash-restart and reconcile driving, so
	// nothing double-starts while the original may still be alive. A claimed
	// fence (stopPendingClaimed) is cleared only by the claiming queue's
	// ReleaseStopPending, once it has durably recorded the exit. An unclaimed
	// fence has no queue watching it, so the exit monitor clears it itself as
	// soon as it proves the process gone - otherwise nothing ever would, and
	// the slot would be fenced forever.
	stopPending bool
	// stopPendingClaimed marks that a retry queue took ownership of this
	// stopPending fence via ClaimStopPending, keyed to this exact incarnation.
	// It only has meaning while stopPending is also set; see stopPending for
	// what it changes.
	stopPendingClaimed bool
	// termSentAt and killSentAt record when a stop of this entry last had
	// SIGTERM and SIGKILL delivered. A bounded retry
	// (StopReplicaIncarnationWithin) reads them to continue the escalation
	// where an earlier attempt left off instead of restarting it. Guarded by
	// Manager.mu.
	termSentAt time.Time
	killSentAt time.Time
	// signalInFlight is set while a bounded stop's signal call is still
	// running, including after the step that issued it gave up waiting, so
	// a retry does not send a second signal on top of one that may yet land.
	// The call records its own delivery when it returns. Guarded by
	// Manager.mu.
	signalInFlight bool
}

// replicaKey identifies a specific replica by slug and index.
type replicaKey struct {
	Slug  string
	Index int
}

// pendingStart is a slot reservation held by a Start while its runtime is
// launching, which happens without Manager.mu. It is kept apart from entries:
// a reader of entries sees the slot as it was before the Start began, which
// is a moment the Start could have been ordered after, so nothing that walks
// entries has to cope with a replica that has no handle yet. What must know
// about the launch (a second Start of the slot, index allocation, liveness
// questions and every stop) consults Manager.starting.
type pendingStart struct {
	key          replicaKey
	slug         string
	deploymentID int64
	// cancelled is set by a stop that targeted the slot during the launch.
	// The Start then publishes what it launched already marked stopped and
	// stops it through the ordinary confirmed stop, so a process whose exit
	// cannot be proven stays tracked and fenced like any other.
	// Guarded by Manager.mu.
	cancelled bool
	// runID is the log run this launch writes, set under Manager.mu before
	// its file is created so log pruning keeps it while the launch runs.
	runID string
	// done closes once the Start has published the replica, or has failed,
	// or has finished stopping a cancelled launch.
	done chan struct{}
}

// Manager tracks running app processes as a pool of replicas per slug.
// entries maps slug → slice indexed by replica index; nil means that slot is down.
type Manager struct {
	mu       sync.Mutex
	launchMu sync.Mutex
	entries  map[string][]*entry
	// activePoolKeys maps a public app slug to the internal pool key selected
	// by an atomic generation activation. Slugs absent from this map use their
	// legacy key directly, preserving all existing manager behavior.
	activePoolKeys map[string]string
	// starting holds the reservation of every slot whose Start is between
	// reserving it and publishing (or abandoning) the launched replica.
	starting                 map[replicaKey]*pendingStart
	logFiles                 map[replicaKey]io.WriteCloser
	lastExit                 map[replicaKey]ExitVerdict
	appsDir                  string
	runtimesMu               sync.RWMutex
	runtimes                 map[string]Runtime
	defaultTier              string
	envResolver              EnvResolver
	platformEnv              PlatformDefaultEnvResolver
	mountResolver            SharedMountResolver
	appDataRoot              string
	appCacheRoot             string
	appCacheMaxMB            int
	stopGrace                time.Duration
	logRunRecorder           LogRunRecorder
	logSinkFactory           LogRunSinkFactory
	consumerLifetimeResolver ConsumerLifetimeResolver
	logMaxSize               int64

	// nextIncarnation assigns a monotonic generation number to every entry
	// Start or Adopt places in a slot, so a queued stop retry (or a stale
	// duplicate of one) can tell the process it targeted apart from whatever
	// later replaced it. Zero is never assigned, so the zero value never reads
	// as a valid incarnation.
	nextIncarnation atomic.Uint64

	autoInstrumentApps          bool
	autoInstrumentExtraPackages []string

	// recoveryPending marks the startup window in which processes that survived
	// a restart have not been re-adopted yet. Until it clears, an absent entry
	// means "not looked at", not "not running", and a reader that cannot tell
	// those apart reports a healthy app as down.
	recoveryPending atomic.Bool
}

// MarkRecoveryPending declares that a startup re-adoption pass is going to run,
// so this Manager's inventory is not yet a complete picture of what is alive.
// Set it before anything can read the Manager; RecoverProcesses clears it.
//
// A Manager nobody schedules recovery for - every test fixture, every embedded
// use - never sets this and is authoritative from the moment it is built, which
// is correct: there is nothing pending to reconcile.
func (m *Manager) MarkRecoveryPending() { m.recoveryPending.Store(true) }

// ClearRecoveryPending records that the startup re-adoption pass has finished.
// Called whichever way recovery ends, including its error paths: once the pass
// is over the Manager is as complete as it is going to get, and the watchdog
// owns reconciliation from there.
func (m *Manager) ClearRecoveryPending() { m.recoveryPending.Store(false) }

// RecoveryPending reports whether startup re-adoption is still outstanding.
// A nil Manager reports false: no Manager means no pending pass.
func (m *Manager) RecoveryPending() bool {
	if m == nil {
		return false
	}
	return m.recoveryPending.Load()
}

func (m *Manager) SetConsumerLifetimeResolver(resolver ConsumerLifetimeResolver) {
	m.consumerLifetimeResolver = resolver
}

// SetLogRunRecorder installs durable run-lifecycle callbacks. Begin failures
// abort the start so a process can never exist without an execution record.
// Running/Finish failures are logged: the process lifecycle remains primary and
// can be reconciled from the immutable file plus current replica state.
func (m *Manager) SetLogRunRecorder(recorder LogRunRecorder) {
	m.logRunRecorder = recorder
}

// RetireControlPlane prevents exit monitors on a retiring relay from writing
// through its old database. The successor owns durable process reconciliation.
// Call only after launches and lifecycle operations have quiesced.
func (m *Manager) RetireControlPlane() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logRunRecorder = LogRunRecorder{}
}

// WaitOwnedOutput keeps native stdout/stderr pipe readers alive after the
// session relay finishes. Adopted backends still write into their launching
// process's pipes; exiting that process would break logs or trigger SIGPIPE.
// No database or lifecycle work runs during this wait. Adopted entries are not
// owned, so repeated reloads without new launches do not accumulate log pumps.
func (m *Manager) WaitOwnedOutput(ctx context.Context) {
	m.mu.Lock()
	var done []<-chan struct{}
	for _, pool := range m.entries {
		for _, entry := range pool {
			if entry != nil && entry.ownsOutput && entry.done != nil {
				select {
				case <-entry.done:
					continue
				default:
				}
				done = append(done, entry.done)
			}
		}
	}
	m.mu.Unlock()
	if len(done) > 0 {
		slog.Info("waiting for replicas launched by this process; keep this process alive to preserve replica logs", "replicas", len(done))
	}
	for _, finished := range done {
		select {
		case <-finished:
		case <-ctx.Done():
			return
		}
	}
}

// SetLogRunSinkFactory installs the shared per-run output sink. Factory
// failures abort launch: clustered mode must not start a process whose output
// can only be read from one control-plane node.
func (m *Manager) SetLogRunSinkFactory(factory LogRunSinkFactory) {
	m.logSinkFactory = factory
}

// SetStopGrace sets how long StopReplica waits after SIGTERM before escalating
// to SIGKILL. Must be called before the manager begins stopping processes; it
// is not safe to call concurrently with StopReplica.
func (m *Manager) SetStopGrace(d time.Duration) {
	if d > 0 {
		m.stopGrace = d
	}
}

// SetLogMaxSize sets the per-replica primary log file size cap in bytes,
// applied to every log file opened by a future Start call. A non-positive
// value is ignored, leaving DefaultLogMaxSize in effect. Must be called
// before the manager begins starting processes; not safe to call
// concurrently with Start.
func (m *Manager) SetLogMaxSize(n int64) {
	if n > 0 {
		m.logMaxSize = n
	}
}

// SetEnvResolver sets the function used to inject per-app environment variables
// during Start. Must be called before the manager begins starting processes; it
// is not safe to call concurrently with Start.
func (m *Manager) SetEnvResolver(r EnvResolver) { m.envResolver = r }

// ResolveAppEnv returns the app's stored per-app environment - non-secret and
// decrypted secret values combined into one KEY=VALUE slice - via the
// configured env resolver. It exists for app-controlled code paths that run
// outside Start (host-side dependency builds and post-deploy hooks) and have
// no out-of-band secret channel. Nil-safe: a nil Manager or unset resolver
// returns (nil, nil). A resolver error propagates so callers fail closed,
// matching Start.
func (m *Manager) ResolveAppEnv(slug string) ([]string, error) {
	if m == nil || m.envResolver == nil {
		return nil, nil
	}
	env, secretEnv, err := m.envResolver(slug)
	if err != nil {
		return nil, err
	}
	return append(append([]string{}, env...), secretEnv...), nil
}

// ResolveBundleAppEnv resolves the deployment's effective environment for builds
// and hooks. It never edits global settings; older bundles retain their values.
func (m *Manager) ResolveBundleAppEnv(slug, dir string) ([]string, error) {
	env, err := m.ResolveAppEnv(slug)
	if err != nil {
		return nil, err
	}
	env, _, err = appenv.WithBundle(env, nil, dir)
	return env, err
}

// SetPlatformDefaultEnvResolver sets the function that supplies platform-wide
// default env vars (currently OTEL_* tracing config). The returned values are
// prepended to the env so user-supplied per-app env wins on duplicate keys.
// Must be called before Start; not safe to call concurrently with Start.
func (m *Manager) SetPlatformDefaultEnvResolver(r PlatformDefaultEnvResolver) {
	m.platformEnv = r
}

// PlatformDefaultEnvFor resolves tracing/identity defaults for one concrete
// launch. A negative Index identifies a hook rather than a serving replica.
// Like SetPlatformDefaultEnvResolver, it is used after startup configuration.
func (m *Manager) PlatformDefaultEnvFor(p StartParams) []string {
	if m.platformEnv == nil {
		return nil
	}
	return tracing.WithDeployment(m.platformEnv(p.Slug, p.Index), p.DeploymentID, p.AppVersion, p.ContentDigest)
}

// SetAutoInstrumentAppsDefault sets the fleet-wide default for launching
// Python apps under opentelemetry-instrument. Wired once at startup from
// tracing.auto_instrument_apps, before any deploys run, like the platform
// default env resolver. Must be called before Start; not safe to call
// concurrently with boots.
func (m *Manager) SetAutoInstrumentAppsDefault(v bool) {
	m.autoInstrumentApps = v
}

// AutoInstrumentAppsDefault reports the fleet-wide auto-instrumentation
// default. Per-app shinyhub.toml [tracing] auto overrides it at boot time.
func (m *Manager) AutoInstrumentAppsDefault() bool {
	return m.autoInstrumentApps
}

// SetAutoInstrumentExtraPackages sets the fleet-wide extra packages layered
// into the auto-instrument overlay after the built-in set, from
// tracing.auto_instrument_extra_packages. Wired once at startup, before any
// deploys run, like SetAutoInstrumentAppsDefault. Must be called before
// Start; not safe to call concurrently with boots.
func (m *Manager) SetAutoInstrumentExtraPackages(pkgs []string) {
	m.autoInstrumentExtraPackages = slices.Clone(pkgs)
}

// AutoInstrumentExtraPackages returns a copy of the fleet-wide extra
// packages layered into the auto-instrument overlay.
func (m *Manager) AutoInstrumentExtraPackages() []string {
	return slices.Clone(m.autoInstrumentExtraPackages)
}

// SetSharedMountResolver sets the function used to resolve shared mounts during
// Start. Must be called before the manager begins starting processes; not safe
// to call concurrently with Start.
func (m *Manager) SetSharedMountResolver(r SharedMountResolver) { m.mountResolver = r }

// SetAppCache sets the root under which each activation's result cache
// namespace lives and the size bound handed to the app. An empty root or a
// non-positive size leaves the cache unwired. Must be called before the
// manager begins starting processes; not safe to call concurrently with Start.
func (m *Manager) SetAppCache(root string, maxMB int) error {
	if root == "" || maxMB <= 0 {
		m.appCacheRoot, m.appCacheMaxMB = "", 0
		return nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve app cache root: %w", err)
	}
	m.appCacheRoot, m.appCacheMaxMB = abs, maxMB
	return nil
}

// AppCache reports the result cache root and size bound set by SetAppCache.
// An empty root means the cache is unwired.
func (m *Manager) AppCache() (root string, maxMB int) {
	return m.appCacheRoot, m.appCacheMaxMB
}

// SetAppDataRoot sets the root directory under which per-app persistent data
// directories live. Each Start resolves <root>/<slug>, ensures it exists,
// stamps it onto StartParams.AppDataPath, and symlinks <bundle_dir>/data to
// it. Injection of SHINYHUB_APP_DATA into the child env is the Runtime's
// responsibility (NativeRuntime uses the host path; DockerRuntime translates
// to the in-container mount path) — the Manager only owns the dir + symlink.
// An empty root disables the feature. Must be called before the manager
// begins starting processes; not safe to call concurrently with Start.
func (m *Manager) SetAppDataRoot(root string) error {
	if root == "" {
		m.appDataRoot = ""
		return nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve app data root: %w", err)
	}
	m.appDataRoot = abs
	return nil
}

// HostPreparesDepsFor proxies to the runtime registered for the named tier so
// deploy code can ask whether host-side dependency installation (uv sync,
// renv::restore) is expected before Start. An empty or unregistered tier falls
// back to the default tier. See Runtime.HostPreparesDeps for the contract.
func (m *Manager) HostPreparesDepsFor(tier string) bool {
	return m.runtimeFor(tier).HostPreparesDeps()
}

// AppBindHostFor proxies to the runtime registered for the named tier so deploy
// code can construct the per-replica command with the right listen address. An
// empty or unregistered tier falls back to the default tier. See
// Runtime.AppBindHost for the contract.
func (m *Manager) AppBindHostFor(tier string) string {
	return m.runtimeFor(tier).AppBindHost()
}

// TierHasDurableDataFor reports whether app-data on the named tier survives task
// restart/hibernation and is shared across replicas. A runtime that does not
// implement DurableDataReporter is treated as durable (native/docker/remote all
// back the data dir with a persistent host directory); only Fargate reports
// ephemeral storage when no durable backend is configured. An empty or
// unregistered tier falls back to the default tier. The durable-data guard uses
// this to block deploying a data-using app onto a tier that would lose its data.
func (m *Manager) TierHasDurableDataFor(tier string) bool {
	if r, ok := m.runtimeFor(tier).(DurableDataReporter); ok {
		return r.TierHasDurableData()
	}
	return true
}

// TransportForWorker returns the HTTP transport a tier's runtime requires for
// reaching replicas hosted by the named worker, or nil to use the default
// transport. Runtimes opt in by implementing ReplicaTransporter; routes are
// keyed per-worker so a replica is always dialed with its host worker's
// transport even when several workers serve the tier.
func (m *Manager) TransportForWorker(tier, nodeID string) http.RoundTripper {
	rt := m.runtimeFor(tier)
	if tr, ok := rt.(ReplicaTransporter); ok {
		return tr.ReplicaTransportForWorker(nodeID)
	}
	return nil
}

// ReplicaPlacer is the optional capability a worker-routing Runtime implements
// to plan where a batch of replicas should land. PlanPlacement returns one
// target worker node id per replica, in assignment order, spreading the batch
// across the tier's workers. Runtimes that do not route to workers (the native
// local tier) do not implement it.
type ReplicaPlacer interface {
	PlanPlacement(slug string, count int) []string
}

// PlanPlacement asks the tier's runtime to plan worker assignments for count
// replicas of slug, returning one target worker node id per replica in
// assignment order. It returns nil when the tier's runtime does not route to
// workers (native local tier), in which case replicas have no target worker and
// the runtime places them itself. Deploy calls this once up front so a
// concurrent pool boot spreads across workers instead of each replica
// self-placing against the same pre-deploy load snapshot.
func (m *Manager) PlanPlacement(tier, slug string, count int) []string {
	rt := m.runtimeFor(tier)
	if pl, ok := rt.(ReplicaPlacer); ok {
		return pl.PlanPlacement(slug, count)
	}
	return nil
}

// NewManager returns an initialized Manager using the given Runtime as the
// default ("local") tier. Additional tiers are added via RegisterRuntime.
func NewManager(appsDir string, rt Runtime) *Manager {
	return &Manager{
		entries:        make(map[string][]*entry),
		activePoolKeys: make(map[string]string),
		starting:       make(map[replicaKey]*pendingStart),
		logFiles:       make(map[replicaKey]io.WriteCloser),
		lastExit:       make(map[replicaKey]ExitVerdict),
		appsDir:        appsDir,
		runtimes:       map[string]Runtime{DefaultTier: rt},
		defaultTier:    DefaultTier,
		stopGrace:      defaultStopGrace,
		logMaxSize:     DefaultLogMaxSize,
	}
}

func generationPoolKey(slug string, deploymentID int64) string {
	return fmt.Sprintf("%s\x00generation:%d", slug, deploymentID)
}

func (m *Manager) activePoolKeyLocked(slug string) string {
	if key := m.activePoolKeys[slug]; key != "" {
		return key
	}
	return slug
}

func (m *Manager) poolKeyForDeploymentLocked(slug string, deploymentID int64) (string, bool) {
	preferred := generationPoolKey(slug, deploymentID)
	if _, ok := m.entries[preferred]; ok {
		return preferred, true
	}
	for key, pool := range m.entries {
		for _, e := range pool {
			if e != nil && e.info.Slug == slug && e.info.DeploymentID == deploymentID {
				return key, true
			}
		}
	}
	return "", false
}

// PoolSelection is an opaque selected-pool identity. It remains valid after
// the pool empties, so compensation can restore an idle grouped predecessor.
type PoolSelection struct{ slug, key string }

func (m *Manager) CapturePoolSelection(slug string) PoolSelection {
	m.mu.Lock()
	defer m.mu.Unlock()
	return PoolSelection{slug: slug, key: m.activePoolKeyLocked(slug)}
}

// RestorePoolSelection restores previous only if nobody changed selection
// since expected was captured. It intentionally does not require a live pool.
func (m *Manager) RestorePoolSelection(slug string, expected, previous PoolSelection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if expected.slug != slug || previous.slug != slug || previous.key == "" || m.activePoolKeyLocked(slug) != expected.key {
		return fmt.Errorf("restore pool selection for %s: selection changed", slug)
	}
	m.activePoolKeys[slug] = previous.key
	return nil
}

// AllGenerationsForSlug includes staged, selected and draining process entries.
func (m *Manager) AllGenerationsForSlug(slug string) []*ProcessInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*ProcessInfo
	for _, pool := range m.entries {
		for _, e := range pool {
			if e != nil && e.info.Slug == slug {
				snap := *e.info
				out = append(out, &snap)
			}
		}
	}
	return out
}

// NextReplicaIndex is a floor above all occupied indices, including stopped
// and stop-pending entries in every generation pool.
func (m *Manager) NextReplicaIndex(slug string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := 0
	for _, pool := range m.entries {
		for i, e := range pool {
			if e != nil && e.info.Slug == slug && i >= next {
				next = i + 1
			}
		}
	}
	for key, ps := range m.starting {
		if ps.slug == slug && key.Index >= next {
			next = key.Index + 1
		}
	}
	return next
}

// GenerationReplicaIncarnation captures occupancy without resolving the
// selected pool, preventing a delayed callback targeting a new generation.
func (m *Manager) GenerationReplicaIncarnation(slug string, deploymentID int64, index int) (uint64, int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.poolKeyForDeploymentLocked(slug, deploymentID)
	if !ok || index < 0 || index >= len(m.entries[key]) {
		return 0, 0, false
	}
	e := m.entries[key][index]
	if e == nil || e.info.DeploymentID != deploymentID {
		return 0, 0, false
	}
	return e.incarnation, e.info.PID, true
}

// defaultStopGrace is the SIGTERM-to-SIGKILL window for a single replica. It is
// generous enough for a Shiny/R or Python app to flush session state and close
// its on-disk stores on shutdown; operators with slower cleanup can raise it via
// SetStopGrace (server.stop_grace).
const defaultStopGrace = 10 * time.Second

// RegisterRuntime adds or replaces the runtime for the named tier. Safe to
// call concurrently with RuntimeForTier lookups.
func (m *Manager) RegisterRuntime(tier string, rt Runtime) {
	m.runtimesMu.Lock()
	defer m.runtimesMu.Unlock()
	m.runtimes[tier] = rt
}

// removeRuntime drops the runtime registered for a tier. Lookups for that tier
// fall back to the default runtime afterward.
func (m *Manager) removeRuntime(tier string) {
	m.runtimesMu.Lock()
	defer m.runtimesMu.Unlock()
	delete(m.runtimes, tier)
}

// SetDefaultTier renames the default tier and rekeys the seed runtime under
// that name. NewManager registers the seed runtime under DefaultTier ("local");
// when the config's first tier is named differently, call this once at startup
// so empty/unknown tiers still resolve to the seed runtime. A no-op when name
// is empty or already the default. Must be called before the manager begins
// starting processes; it is not safe to call concurrently with Start.
func (m *Manager) SetDefaultTier(name string) {
	if name == "" || name == m.defaultTier {
		return
	}
	m.runtimesMu.Lock()
	defer m.runtimesMu.Unlock()
	rt := m.runtimes[m.defaultTier]
	delete(m.runtimes, m.defaultTier)
	m.runtimes[name] = rt
	m.defaultTier = name
}

// RuntimeForTier returns the runtime backing the named tier, falling back to
// the default tier when tier is empty or unregistered. Exposed for recovery,
// which routes each replica's re-adoption to its tier's runtime (so one app's
// replicas can span a native default tier and a container-backed burst tier).
func (m *Manager) RuntimeForTier(tier string) Runtime { return m.runtimeFor(tier) }

// runtimeFor returns the runtime for the named tier, falling back to the
// default tier when tier is empty or unregistered.
func (m *Manager) runtimeFor(tier string) Runtime {
	m.runtimesMu.RLock()
	defer m.runtimesMu.RUnlock()
	if rt, ok := m.runtimes[tier]; ok {
		return rt
	}
	return m.runtimes[m.defaultTier]
}

// Start spawns a new process for the given slug and replica index.
// Returns an error if that replica is already running.
func (m *Manager) Start(p StartParams) (*ProcessInfo, error) {
	if len(p.Command) == 0 {
		return nil, fmt.Errorf("start: command must not be empty")
	}
	// Taken before every other manager lock: a cache clear holds the write
	// side while it asks the manager what is running, so taking it after
	// m.mu would deadlock against that clear.
	fence := storage.CacheFence(p.Slug)
	fence.RLock()
	defer fence.RUnlock()
	if !p.LaunchReservationHeld {
		m.launchMu.Lock()
		defer m.launchMu.Unlock()
	}
	if m.consumerLifetimeResolver != nil && p.AppID > 0 {
		release, lifetimeFile, err := m.consumerLifetimeResolver(p.AppID)
		if err != nil {
			return nil, fmt.Errorf("acquire consumer lifetime fence: %w", err)
		}
		defer release()
		p.LifetimeFiles = append(p.LifetimeFiles, lifetimeFile)
	}
	// The slot is reserved under m.mu, launched without it, and published
	// under it again, so a runtime that waits on a remote resource (a
	// Fargate task acquiring an IP, a worker round trip) does not stall
	// every status read and every stop of every other app while it waits.
	ps, err := m.reserveStart(p)
	if err != nil {
		return nil, err
	}
	defer m.releaseStart(ps)
	info, err := m.launchReserved(p, ps)
	if err != nil && !errors.Is(err, ErrStartCancelled) {
		m.mu.Lock()
		cancelled := ps.cancelled
		m.mu.Unlock()
		// A launch that a stop cancelled stays cancelled when it then fails:
		// callers that retry a failed launch must not undo the stop.
		if cancelled {
			err = fmt.Errorf("%w: %w", ErrStartCancelled, err)
		}
	}
	return info, err
}

// reserveStart validates the target slot and records a pendingStart for it.
func (m *Manager) reserveStart(p StartParams) (*pendingStart, error) {
	if p.Index < 0 {
		return nil, fmt.Errorf("start %s: replica index %d is negative", p.Slug, p.Index)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	poolKey := m.activePoolKeyLocked(p.Slug)
	if p.GenerationScoped {
		if p.DeploymentID <= 0 {
			return nil, fmt.Errorf("start generation for %s: deployment ID is required", p.Slug)
		}
		poolKey = generationPoolKey(p.Slug, p.DeploymentID)
	}
	var existing *entry
	if pool := m.entries[poolKey]; p.Index < len(pool) {
		existing = pool[p.Index]
	}
	if existing != nil {
		if existing.info.Status == StatusRunning {
			return nil, fmt.Errorf("app %s replica %d: %w", p.Slug, p.Index, ErrReplicaAlreadyRunning)
		}
		if existing.stopPending {
			return nil, fmt.Errorf("app %s replica %d: %w", p.Slug, p.Index, ErrReplicaStopPending)
		}
	}
	key := replicaKey{poolKey, p.Index}
	if m.starting[key] != nil {
		return nil, fmt.Errorf("app %s replica %d: %w", p.Slug, p.Index, ErrReplicaStarting)
	}
	if prev, ok := m.logFiles[key]; ok {
		prev.Close()
		delete(m.logFiles, key)
	}
	ps := &pendingStart{
		key: key, slug: p.Slug, deploymentID: p.DeploymentID,
		done: make(chan struct{}),
	}
	m.starting[key] = ps
	return ps, nil
}

// releaseStart drops the slot reservation if the Start did not already hand
// it over to a published entry, then wakes everyone waiting on it.
func (m *Manager) releaseStart(ps *pendingStart) {
	m.mu.Lock()
	if m.starting[ps.key] == ps {
		delete(m.starting, ps.key)
	}
	m.mu.Unlock()
	close(ps.done)
}

// launchReserved runs a reserved Start: everything from provisioning to the
// runtime launch happens without m.mu, then publishStart decides under m.mu
// whether the launched replica takes the slot.
func (m *Manager) launchReserved(p StartParams, ps *pendingStart) (*ProcessInfo, error) {
	poolKey := ps.key.Slug
	tier := p.Tier
	if tier == "" {
		tier = m.defaultTier
	}
	rt := m.runtimeFor(tier)

	if rt.HostProvidesAppData() {
		var appDataPath string
		if m.appDataRoot != "" {
			ref, err := storage.LocalVolume{Root: m.appDataRoot}.Provision(p.Slug)
			if err != nil {
				return nil, fmt.Errorf("provision app data: %w", err)
			}
			appDataPath = ref.Path
			p.AppDataPath = appDataPath

			if err := linkBundleData(p.Slug, filepath.Join(p.Dir, "data"), appDataPath); err != nil {
				return nil, err
			}
		}
		if m.appCacheRoot != "" && p.DeploymentID > 0 {
			// The cache only saves recomputation, so an app that cannot
			// get one still starts, computing every result itself.
			if path, err := storage.ProvisionCache(m.appCacheRoot, p.Slug, p.DeploymentID); err != nil {
				slog.Warn("result cache unavailable; starting without it", "slug", p.Slug, "err", err)
			} else {
				p.AppCachePath, p.AppCacheMaxMB = path, m.appCacheMaxMB
			}
		}
	}

	bundleEnv, err := appenv.LoadBundle(p.Dir)
	if err != nil {
		return nil, fmt.Errorf("resolve bundle env: %w", err)
	}
	// Bundle-owned values are passed before launch-coupled Env (PORT etc.).
	bundleValues := make([]string, 0, len(bundleEnv))
	for key, value := range bundleEnv {
		bundleValues = append(bundleValues, key+"="+value)
	}
	slices.Sort(bundleValues)
	p.SecretEnv = dropReservedKeys(p.SecretEnv, bundleValues)
	p.Env = append(bundleValues, p.Env...)
	if m.envResolver != nil {
		userEnv, userSecretEnv, err := m.envResolver(p.Slug)
		if err != nil {
			return nil, fmt.Errorf("resolve env: %w", err)
		}
		// The env passed into Start (e.g. the allocated PORT from deploy) is
		// authoritative and must win over per-app env. Non-secret user env is
		// prepended below, so the deploy values already beat it under
		// last-occurrence-wins. SecretEnv, however, is injected AFTER Env by the
		// runtimes, so a per-app secret keyed the same as a deploy var would
		// shadow it; drop such secrets to preserve the deploy-wins precedence.
		userSecretEnv = dropReservedKeys(userSecretEnv, p.Env)
		// Prepend the resolved user env; the deploy-supplied env passed into
		// Start stays at the tail so it wins on duplicate keys (os/exec uses
		// last-occurrence-wins).
		p.Env = append(userEnv, p.Env...)
		// Secret env stays in its own slice so a runtime can deliver it out of
		// band; no platform/deploy source contributes secrets, so resolver
		// values are authoritative.
		p.SecretEnv = append(userSecretEnv, p.SecretEnv...)
	}
	if m.platformEnv != nil {
		// Platform defaults (e.g. OTEL_*) go BEFORE the user env above so the
		// user's per-app override wins on duplicate keys. We rebuild p.Env in
		// the order: [defaults, user env, deploy-supplied p.Env] — last write
		// wins, so deploy env beats user env beats defaults.
		if defaults := m.PlatformDefaultEnvFor(p); len(defaults) > 0 {
			p.Env = append(defaults, p.Env...)
		}
	}
	p.Env, p.SecretEnv = tracing.MergeResourceAttributes(p.Env, p.SecretEnv)
	if err := applyRequirementsLaunchEnv(&p); err != nil {
		return nil, err
	}

	if m.mountResolver != nil {
		mounts, err := m.mountResolver(p.Slug)
		if err != nil {
			return nil, fmt.Errorf("resolve shared mounts: %w", err)
		}
		p.SharedMounts = mounts
	}

	if !rt.HostProvidesAppData() {
		for i := range p.SharedMounts {
			p.SharedMounts[i].HostPath = ""
		}
	}

	startedAt := time.Now().UTC()
	run := LogRun{
		RunID: uuid.NewString(), Slug: p.Slug, AppID: p.AppID,
		ReplicaIndex: p.Index, DeploymentID: p.DeploymentID,
		AppVersion: p.AppVersion, Tier: tier, Status: StatusStarting,
		StartedAt: startedAt,
	}
	logPath := logRunPath(m.appsDir, p.Slug, p.Index, run.RunID)
	// Register the run before its file exists, so PruneLogRunFiles, which
	// scans under m.mu, keeps the file of a launch that is not yet published.
	m.mu.Lock()
	ps.runID = run.RunID
	m.mu.Unlock()
	lf, err := OpenLogFile(logPath, m.logMaxSize)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	if m.logRunRecorder.Begin != nil {
		if err := m.logRunRecorder.Begin(run); err != nil {
			_ = lf.Close()
			_ = os.Remove(logPath)
			return nil, fmt.Errorf("record log run: %w", err)
		}
	}
	var logWriter io.WriteCloser = lf
	if m.logSinkFactory != nil {
		shared, err := m.logSinkFactory(run)
		if err != nil {
			_ = lf.Close()
			_ = os.Remove(logPath)
			run.Status = StatusCrashed
			run.FinishedAt = time.Now().UTC()
			run.ExitReason = "open shared log sink: " + err.Error()
			m.finishLogRun(run)
			return nil, fmt.Errorf("open shared log sink: %w", err)
		}
		if shared != nil {
			logWriter = &fanoutLogWriter{local: lf, shared: shared, run: run}
		}
	}
	// From here through publishing the entry below, a launched process can
	// exist with nothing in m.entries pointing at it if this goroutine
	// panics: only the next startup's recovery scan would ever reap it. So,
	// unlike a background task recovered by safego, a panic in this window
	// re-panics wrapped in safego.Fatal instead of being absorbed, so it
	// still crashes the process the way an unrecovered panic would today,
	// even when Start is called from underneath a safego-recovered goroutine.
	defer func() {
		if r := recover(); r != nil {
			panic(safego.Fatal{Value: r, Stack: debug.Stack()})
		}
	}()

	// The runtime gets a context that is never cancelled, even when a stop
	// cancels this launch: a runtime interrupted mid-launch (a Fargate
	// RunTask, a worker round trip) may leave behind a task or container
	// whose handle it never returned, which nothing could then stop. The
	// launch runs to completion and a cancelled one is stopped afterwards.
	ep, err := rt.Start(context.Background(), p, logWriter)
	if err != nil {
		logWriter.Close()
		run.Status = StatusCrashed
		run.FinishedAt = time.Now().UTC()
		run.ExitReason = err.Error()
		m.finishLogRun(run)
		return nil, fmt.Errorf("start process: %w", err)
	}
	handle := ep.Handle
	run.Provider = ep.Provider
	run.ExternalLogs = ep.ExternalLogs
	run.Status = StatusRunning
	if m.logRunRecorder.Running != nil {
		if err := m.logRunRecorder.Running(run); err != nil {
			slog.Error("manager: persist running log run", "slug", p.Slug, "idx", p.Index, "run_id", run.RunID, "err", err)
		}
	}

	info := &ProcessInfo{
		Slug:                         p.Slug,
		AppID:                        p.AppID,
		Index:                        p.Index,
		PID:                          handle.PID,
		Port:                         p.Port,
		Status:                       StatusRunning,
		Tier:                         tier,
		Provider:                     ep.Provider,
		EndpointURL:                  ep.URL,
		WorkerID:                     ep.WorkerID,
		AppVersion:                   p.AppVersion,
		DeploymentID:                 p.DeploymentID,
		LogRunID:                     run.RunID,
		PythonInstrumentationMissing: p.PythonInstrumentationMissing,
	}
	done := make(chan struct{})
	e := &entry{
		info: info, handle: handle, tier: tier, logRun: &run, done: done, ownsOutput: ep.ExternalLogs == nil && !ep.DetachedOutput,
		startupGuard: ep.StartupGuard,
	}
	cancelled := m.publishStart(ps, e, logWriter)

	go m.monitorExit(exitMonitor{
		rt: rt, handle: handle, done: done,
		poolKey: poolKey, slug: p.Slug, index: p.Index,
		memoryLimitMB:   p.MemoryLimitMB,
		closesLogOutput: true,
	})

	if cancelled {
		// A stop arrived while the runtime was launching. The replica is
		// published, so the ordinary confirmed stop owns it from here: a
		// proven exit vacates the slot, and an unproven one leaves the entry
		// fenced stopPending for the next stop to retry, exactly as for a
		// replica that was running before the stop began.
		if err := m.stopReplicaEntry(p.Slug, poolKey, p.Index, e, true); err != nil {
			slog.Warn("manager: stop of a replica whose start was cancelled is unconfirmed",
				"slug", p.Slug, "idx", p.Index, "err", err)
		}
		return nil, fmt.Errorf("app %s replica %d: %w", p.Slug, p.Index, ErrStartCancelled)
	}
	return info, nil
}

// publishStart moves a launched replica from its reservation into the slot
// and hands its log writer to the manager. It reports whether a stop
// cancelled the launch, in which case the entry is published already marked
// stopped so that its exit is never read as a crash.
func (m *Manager) publishStart(ps *pendingStart, e *entry, logWriter io.WriteCloser) (cancelled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pool := m.entries[ps.key.Slug]
	for len(pool) <= ps.key.Index {
		pool = append(pool, nil)
	}
	e.incarnation = m.nextIncarnation.Add(1)
	e.stopped = ps.cancelled
	pool[ps.key.Index] = e
	m.entries[ps.key.Slug] = pool
	m.logFiles[ps.key] = logWriter
	if m.starting[ps.key] == ps {
		delete(m.starting, ps.key)
	}
	return ps.cancelled
}

// exitMonitor names everything that differs between the monitor of a replica
// the manager started and one it adopted after a restart.
type exitMonitor struct {
	rt     Runtime
	handle RunHandle
	// done is closed when the monitor returns, releasing anyone waiting for
	// the replica to stop.
	done chan struct{}
	// poolKey is the m.entries key holding the replica: the app's slug, or a
	// generation pool key for a candidate started beside the active pool.
	poolKey string
	slug    string
	index   int
	// memoryLimitMB is the limit the replica was started with, recorded in the
	// exit verdict. Zero means it is not known.
	memoryLimitMB int
	// closesLogOutput is set when the manager opened a log writer for the
	// replica under m.logFiles, which the monitor then closes on exit.
	closesLogOutput bool
	adopted         bool
}

// monitorExit waits for a replica to exit and records the outcome on its
// entry: status, exit verdict, log run and any fence that the exit resolves.
// It runs as its own goroutine for the life of the replica.
func (m *Manager) monitorExit(mon exitMonitor) {
	// close(done) is deferred so it always fires - even on a panic below -
	// so a concurrent StopReplica waiting on done never hangs. The recover
	// keeps a fault in Wait or the bookkeeping from crashing the whole
	// server. defers run LIFO, so the locked section's Unlock runs first
	// (releasing the mutex even on panic), then recover, then close.
	defer close(mon.done)
	defer func() {
		if rec := recover(); rec != nil {
			msg := "manager: exit-monitor goroutine panicked"
			if mon.adopted {
				msg = "manager: adopt exit-monitor goroutine panicked"
			}
			slog.Error(msg, "slug", mon.slug, "idx", mon.index, "panic", rec)
		}
	}()
	waitErr := mon.rt.Wait(context.Background(), mon.handle)
	// A proven exit is nil or *ProcessExitError; anything else (a transport
	// error, a lost worker) proves nothing about whether the process is
	// still alive, so it must not be treated as an observed exit.
	var exitErr *ProcessExitError
	exitObserved := waitErr == nil || errors.As(waitErr, &exitErr)
	// Consume the OOM verdict from the runtime BEFORE taking m.mu: the
	// runtime read takes its own lock, and the verdict was stashed by Wait
	// before it tore the cgroup down.
	oom := consumeOOM(mon.rt, mon.handle.PID)
	m.mu.Lock()
	defer m.mu.Unlock()
	// Only the entry's current owner reacts to this exit. After an eviction or
	// a replacement Start at the same key, a stale Wait sees a nil or different
	// entry and must touch neither status nor the log file - otherwise it would
	// close the replacement replica's log out from under it.
	pool := m.entries[mon.poolKey]
	if mon.index >= len(pool) {
		return
	}
	e := pool[mon.index]
	if e == nil || e.handle != mon.handle {
		return
	}
	e.exitObserved = exitObserved
	// An unclaimed stopPending fence has no retry queue watching it, so
	// once the exit is proven, clear it here - nothing else ever will,
	// and the slot would otherwise stay fenced forever. A claimed fence
	// is left alone for its owner's ReleaseStopPending.
	if exitObserved && e.stopPending && !e.stopPendingClaimed {
		e.stopPending = false
	}
	key := replicaKey{mon.poolKey, mon.index}
	// Only a replica started by this manager can still hold a startup guard.
	if e.startupGuard != nil {
		_ = e.startupGuard.Close()
		e.startupGuard = nil
	}
	// Record the exit verdict BEFORE flipping Status, so no reader under
	// m.mu can observe the crash without its cause and restart count.
	e.info.OOMKilled = oom
	switch {
	case e.stopped:
		e.info.Status = StatusStopped
	case errors.Is(waitErr, ErrNoLiveWorker):
		// The worker holding this replica is gone, so nothing ever
		// established whether its container exited. That is a different
		// fact from a crash and carries no exit cause, so no verdict is
		// recorded: inventing one would spend the app's restart budget
		// re-placing onto a dead worker and persist a fabricated reason.
		// The worker-down sweep owns the transition and the re-placement.
		e.info.Status = StatusLost
	default:
		verdict := replicaExitVerdict(waitErr, oom, mon.memoryLimitMB, m.lastExit[key])
		if e.logRun != nil {
			verdict.RunID = e.logRun.RunID
		}
		m.lastExit[key] = verdict
		e.info.Status = StatusCrashed
	}
	if mon.closesLogOutput {
		if lf := m.logFiles[key]; lf != nil {
			lf.Close()
			delete(m.logFiles, key)
		}
	}
	// An adopted replica has a log run only when its run ID survived the
	// restart. The run on the entry is mutated in place, not a copy:
	// EvictReplicaIfWorker reads FinishedAt off the entry to tell a finished
	// run from a still-open one, so the terminal record must be visible there.
	if e.logRun == nil {
		return
	}
	e.logRun.Status = e.info.Status
	e.logRun.FinishedAt = time.Now().UTC()
	e.logRun.OOMKilled = oom
	if verdict, ok := m.lastExit[key]; ok && e.logRun.Status == StatusCrashed {
		e.logRun.ExitCode, e.logRun.Signal, e.logRun.ExitReason = verdict.ExitCode, verdict.Signal, verdict.Reason
	}
	if !m.finishLogRun(*e.logRun) {
		e.finishFailed = true
	}
}

// AcknowledgeReplicaStart releases a guarded native child only after its PID
// and activation identity have been durably recorded. The supervisor then
// execs the real app under the same PID, so normal restart adoption still works.
func (m *Manager) AcknowledgeReplicaStart(slug string, index int) error {
	m.mu.Lock()
	pool := m.entries[m.activePoolKeyLocked(slug)]
	if index >= len(pool) || pool[index] == nil {
		m.mu.Unlock()
		return fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaNotFound)
	}
	guard := pool[index].startupGuard
	pool[index].startupGuard = nil
	m.mu.Unlock()
	return acknowledgeStartupGuard(guard)
}

// AcknowledgeGenerationReplicaStart releases a candidate's startup guard
// without changing or consulting the active pool.
func (m *Manager) AcknowledgeGenerationReplicaStart(slug string, deploymentID int64, index int) error {
	m.mu.Lock()
	key, ok := m.poolKeyForDeploymentLocked(slug, deploymentID)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("app %s deployment %d: %w", slug, deploymentID, ErrReplicaNotFound)
	}
	pool := m.entries[key]
	if index < 0 || index >= len(pool) || pool[index] == nil || pool[index].info.DeploymentID != deploymentID {
		m.mu.Unlock()
		return fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaNotFound)
	}
	guard := pool[index].startupGuard
	pool[index].startupGuard = nil
	m.mu.Unlock()
	return acknowledgeStartupGuard(guard)
}

func acknowledgeStartupGuard(guard io.WriteCloser) error {
	if guard == nil {
		return nil
	}
	if _, err := io.WriteString(guard, "ready\n"); err != nil {
		_ = guard.Close()
		return fmt.Errorf("acknowledge guarded start: %w", err)
	}
	if err := guard.Close(); err != nil {
		return fmt.Errorf("close guarded start: %w", err)
	}
	return nil
}

// AcquireLaunchReservation prevents any other Manager.Start from allocating
// host resources until the returned release function is called. Activation
// uses it to make its final capacity sample and surge start one admission
// transaction. Callers must pass LaunchReservationHeld on the nested Start.
func (m *Manager) AcquireLaunchReservation() func() {
	m.launchMu.Lock()
	var once sync.Once
	return func() { once.Do(m.launchMu.Unlock) }
}

// finishLogRun persists a run's terminal record and reports whether it is
// durably recorded (trivially true when no recorder is configured). A false
// return means the in-memory run is the only copy of the verdict; a caller
// about to drop that copy should retry the persist first.
func (m *Manager) finishLogRun(run LogRun) bool {
	if m.logRunRecorder.Finish == nil {
		return true
	}
	if err := m.logRunRecorder.Finish(run); err != nil {
		slog.Error("manager: persist finished log run", "slug", run.Slug, "idx", run.ReplicaIndex, "run_id", run.RunID, "err", err)
		return false
	}
	return true
}

// StopReplica signals a single replica to stop and waits for it to exit.
// If the process does not exit within the stop grace (default defaultStopGrace,
// configurable via SetStopGrace), SIGKILL is sent.
func (m *Manager) StopReplica(slug string, index int) error {
	return m.stopReplica(slug, index, false)
}

// StopReplicaConfirmed is the replacement-safe variant of StopReplica. It
// returns ErrStopUnconfirmed and keeps the manager entry when neither SIGTERM
// nor SIGKILL produces an observed exit. This prevents two processes from
// occupying the same canonical slot during a rollout.
func (m *Manager) StopReplicaConfirmed(slug string, index int) error {
	return m.stopReplica(slug, index, true)
}

func (m *Manager) stopReplica(slug string, index int, requireConfirmed bool) error {
	m.mu.Lock()
	poolKey := m.activePoolKeyLocked(slug)
	m.mu.Unlock()
	return m.stopReplicaByPoolKey(slug, poolKey, index, requireConfirmed)
}

func (m *Manager) stopReplicaByPoolKey(slug, poolKey string, index int, requireConfirmed bool) error {
	return m.stopReplicaEntry(slug, poolKey, index, nil, requireConfirmed)
}

// stopReplicaEntry captures the runtime handle only if the slot still owns the
// expected incarnation. Grouped generations share a pool key, and stop-first
// deployment can reuse their indices while an older retirement is queued.
// A nil expected entry retains ordinary current-slot stop semantics.
func (m *Manager) stopReplicaEntry(slug, poolKey string, index int, expected *entry, requireConfirmed bool) error {
	return m.stopReplicaEntryImpl(slug, poolKey, index, expected, requireConfirmed, false)
}

// stopReplicaEntryImpl is stopReplicaEntry's implementation. viaIncarnation
// reports a stale or already-vacated slot as ErrIncarnationGone instead of
// ErrReplicaNotFound: StopReplicaIncarnation targets one exact incarnation,
// and a mismatch there is itself a real proof of exit (see ErrIncarnationGone),
// not an ordinary not-found.
func (m *Manager) stopReplicaEntryImpl(slug, poolKey string, index int, expected *entry, requireConfirmed, viaIncarnation bool) error {
	if expected == nil {
		proceed, err := m.cancelPendingStart(slug, replicaKey{poolKey, index}, nil, requireConfirmed)
		if err != nil || !proceed {
			return err
		}
	}
	m.mu.Lock()
	pool := m.entries[poolKey]
	if index < 0 || index >= len(pool) || pool[index] == nil || (expected != nil && pool[index] != expected) {
		m.mu.Unlock()
		if viaIncarnation {
			return fmt.Errorf("app %s replica %d: %w", slug, index, ErrIncarnationGone)
		}
		return fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaNotFound)
	}
	e := pool[index]
	tier := e.tier

	// Non-blocking pre-check: an earlier attempt (this call's own caller
	// retrying, or an unrelated stop) may already have signalled and observed
	// the exit while nobody collected the result. done closing alone is not
	// proof - a monitor panic also closes it without the exit ever being
	// observed - so this only fires once exitObserved is set too.
	select {
	case <-e.done:
		if e.exitObserved {
			m.mu.Unlock()
			m.finalizeConfirmedStop(m.runtimeFor(tier), slug, poolKey, index, e)
			return nil
		}
	default:
	}

	done := e.done
	handle := e.handle
	startupGuard := e.startupGuard
	e.startupGuard = nil
	e.stopped = true
	m.mu.Unlock()
	if startupGuard != nil {
		// Close without acknowledgement: the pre-exec supervisor exits and app
		// code never begins.
		_ = startupGuard.Close()
	}

	rt := m.runtimeFor(tier)
	// A container may be frozen - either intentionally suspended, or left paused
	// by a suspend whose unpause failed. SIGTERM (and `docker kill`) do not reach
	// a frozen resource until it is thawed. Resume is idempotent (a no-op on a
	// running, non-paused container), so unconditionally thaw before signalling:
	// this avoids both a hung stop and a leaked paused container, regardless of
	// the entry's recorded status.
	if sn, ok := rt.(Snapshotter); ok {
		if _, err := sn.Resume(context.Background(), handle); err != nil {
			slog.Warn("manager: unfreeze before stop failed", "slug", slug, "idx", index, "err", err)
		}
	}
	grace := m.stopGrace
	if grace <= 0 {
		grace = defaultStopGrace
	}
	if err := rt.Signal(handle, syscall.SIGTERM); err != nil {
		// A monitor that already finished without proof will never report
		// this exit, and a signal that cannot be delivered may mean the
		// process is simply gone, so ask the runtime before fencing.
		// Closing a startup guard also initiates an independent exit. On
		// macOS its dying process group can reject SIGTERM before Wait has
		// reaped the supervisor; give that monitor the same bounded grace.
		if requireConfirmed && (startupGuard != nil || monitorDone(done)) && m.awaitExitProof(rt, handle, done, e, grace) {
			m.finalizeConfirmedStop(rt, slug, poolKey, index, e)
			return nil
		}
		// The signal was not delivered, so this replica is still running. Undo
		// the intentional-stop mark set above so that if it later exits on its
		// own the monitor classifies it as crashed (and the watchdog restarts
		// it) rather than as an intentional stop left dead. A requireConfirmed
		// caller also gets stopPending: the process is provably still there, so
		// nothing may replace this slot until a retry actually observes it exit.
		// The exception is an exit the monitor already observed between the
		// pre-check and the signal: the signal failed because the process is
		// gone, the monitor will not run again to clear a fence set now, so the
		// stop is confirmed instead.
		m.mu.Lock()
		if requireConfirmed && e.exitObserved {
			m.mu.Unlock()
			m.finalizeConfirmedStop(rt, slug, poolKey, index, e)
			return nil
		}
		e.stopped = false
		if requireConfirmed {
			e.stopPending = true
		}
		m.mu.Unlock()
		return fmt.Errorf("sigterm: %w", err)
	}
	m.recordSignal(e, syscall.SIGTERM)
	confirmed := m.awaitExitProof(rt, handle, done, e, grace)
	if !confirmed {
		slog.Warn("manager: replica did not exit within grace; sending SIGKILL",
			"slug", slug, "idx", index, "grace", grace)
		if err := rt.Signal(handle, syscall.SIGKILL); err == nil {
			m.recordSignal(e, syscall.SIGKILL)
		}
		confirmed = m.awaitExitProof(rt, handle, done, e, grace)
		if !confirmed {
			// SIGKILL did not take effect within a second grace window: the
			// process is likely in uninterruptible sleep (e.g. a hung NFS /
			// shared-mount app-data backend). Proceed instead of blocking the
			// caller forever - a blocked Stop here freezes the watchdog and
			// stalls crash-restart/hibernation for the whole fleet. The exit
			// monitor reconciles the entry if the process ever does exit.
			slog.Error("manager: replica did not exit after SIGKILL within grace; proceeding (process may be in uninterruptible sleep)",
				"slug", slug, "idx", index, "grace", grace)
		}
	}
	if requireConfirmed && !confirmed {
		m.mu.Lock()
		if e.exitObserved {
			// The exit landed after the last grace window elapsed but before
			// this lock: the monitor has already run and would never clear a
			// fence set now, so the stop is confirmed after all.
			m.mu.Unlock()
			m.finalizeConfirmedStop(rt, slug, poolKey, index, e)
			return nil
		}
		if pool := m.entries[poolKey]; index < len(pool) && pool[index] == e {
			e.stopPending = true
		}
		m.mu.Unlock()
		return fmt.Errorf("app %s replica %d: %w", slug, index, ErrStopUnconfirmed)
	}

	// An unconfirmed exit means the process may still be running (e.g. stuck in
	// uninterruptible sleep past both grace windows, or a done that closed
	// without the monitor ever proving the exit). Only requireConfirmed
	// callers observe that as an error; plain Stop/StopReplica still return nil
	// here so existing callers are unaffected. But forgetting the entry either
	// way would be wrong: the still-running exit-monitor goroutine spawned by
	// Start (see its handle-identity guard) is the only thing that will ever
	// learn the real outcome, and it can only act on it while the entry is
	// still in place. Dropping the entry now would silently orphan the log
	// file (never closed) and the log run (stuck at StatusRunning forever),
	// and would let a later Start place a second process into a slot this one
	// may still occupy. So leave the entry tracked exactly as
	// StopReplicaConfirmed already does, and let the exit monitor (or a later
	// retry's pre-check) reconcile it once the process actually exits.
	if !confirmed {
		return nil
	}

	m.finalizeConfirmedStop(rt, slug, poolKey, index, e)
	return nil
}

// cancelPendingStart cancels a Start that is still launching the replica at
// key and waits, for as long as an ordinary stop could take, for that Start
// to finish stopping what it launched. proceed reports whether the caller
// should go on to stop whatever the slot now holds: it is true when nothing
// was starting, or when the slot is still occupied after the Start finished
// (a launch whose exit was not proven, left fenced stopPending, or the
// predecessor of a launch that failed). A launch that does not finish in
// time is reported as an unconfirmed stop to a caller that requires one.
//
// When only is non-nil, the cancellation is limited to that exact Start. A caller that
// picked the Start out by its generation passes it, so a later Start that has
// since reserved the same slot for another purpose is left alone; the caller
// then finds the slot as the captured Start left it.
func (m *Manager) cancelPendingStart(slug string, key replicaKey, only *pendingStart, requireConfirmed bool) (proceed bool, err error) {
	m.mu.Lock()
	ps := m.starting[key]
	if ps == nil || (only != nil && ps != only) {
		m.mu.Unlock()
		return true, nil
	}
	ps.cancelled = true
	m.mu.Unlock()

	if !waitClosed(ps.done, 2*m.effectiveStopGrace()) {
		slog.Warn("manager: replica is still launching after the stop grace; it will be stopped when the launch returns",
			"slug", slug, "idx", key.Index)
		if requireConfirmed {
			return false, fmt.Errorf("app %s replica %d: %w", slug, key.Index, ErrStopUnconfirmed)
		}
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pool := m.entries[key.Slug]
	return key.Index < len(pool) && pool[key.Index] != nil, nil
}

// linkBundleData makes <bundle>/data a symlink to the app's data directory.
// Replicas of one bundle start concurrently, so another Start may create the
// same link between the check and the create; a link that already points at
// the right target is the expected result either way, while anything else at
// that path is refused because the platform reserves it.
//
// Code of the app may have run in the bundle before, so the link is made
// through the bundle directory itself, which must not be a symlink.
func linkBundleData(slug, linkPath, target string) error {
	bundle, err := fsx.OpenDir(filepath.Dir(linkPath))
	if err != nil {
		return fmt.Errorf("open bundle: %w", err)
	}
	defer bundle.Close()
	name := filepath.Base(linkPath)
	for attempt := 0; attempt < 2; attempt++ {
		info, err := bundle.Lstat(name)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				if existing, readErr := bundle.Readlink(name); readErr == nil && existing == target {
					return nil
				}
			}
			return fmt.Errorf("bundle %s already contains a 'data' entry (%s); the platform reserves that path", slug, info.Mode())
		case !os.IsNotExist(err):
			return fmt.Errorf("stat %s: %w", linkPath, err)
		}
		err = bundle.Symlink(target, name)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("symlink data: %w", err)
		}
		// Another Start created the path first: inspect what it made.
	}
	return fmt.Errorf("symlink data: %s keeps changing", linkPath)
}

// effectiveStopGrace is the configured stop grace, or defaultStopGrace when
// none is set.
func (m *Manager) effectiveStopGrace() time.Duration {
	if m.stopGrace > 0 {
		return m.stopGrace
	}
	return defaultStopGrace
}

// waitClosed reports whether ch closes within d.
func waitClosed(ch <-chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-t.C:
		return false
	}
}

// recordSignal notes that sig was delivered to e's process, so a later bounded
// retry continues the escalation from here.
func (m *Manager) recordSignal(e *entry, sig syscall.Signal) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordSignalLocked(e, sig)
}

// recordSignalLocked is recordSignal for a caller holding Manager.mu.
func (m *Manager) recordSignalLocked(e *entry, sig syscall.Signal) {
	now := time.Now()
	switch sig {
	case syscall.SIGTERM:
		e.termSentAt = now
	case syscall.SIGKILL:
		e.killSentAt = now
	}
}

// minExitProofWait is the floor on a bounded stop's wait for exit proof. A
// nearly spent budget must still leave the runtime a real chance to answer,
// or an entry whose exit monitor finished without proof could never be
// proven gone and would stay fenced forever.
const minExitProofWait = 250 * time.Millisecond

// StopReplicaIncarnationWithin is the bounded form of StopReplicaIncarnation
// for a retry queue that runs on the watcher tick and must not stall it. It
// advances the stop by at most one step - SIGTERM if none was delivered yet,
// SIGKILL once the stop grace has passed since SIGTERM, otherwise no signal -
// and then waits for exit proof only for what remains of budget (never less
// than minExitProofWait). The runtime calls it makes (thaw, signal, container
// removal) are bounded by the same budget. An unproven exit leaves the entry
// fenced stopPending and returns ErrStopUnconfirmed, so the caller retries on
// a later tick; the targeting and gone semantics match StopReplicaIncarnation.
func (m *Manager) StopReplicaIncarnationWithin(slug string, index int, gen uint64, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	m.mu.Lock()
	poolKey, ok := m.incarnationSlotLocked(slug, index, gen)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("app %s replica %d incarnation %d: %w", slug, index, gen, ErrIncarnationGone)
	}
	e := m.entries[poolKey][index]
	rt := m.runtimeFor(e.tier)
	if monitorDone(e.done) && e.exitObserved {
		m.mu.Unlock()
		m.finalizeConfirmedStopWithin(rt, slug, poolKey, index, e, time.Until(deadline))
		return nil
	}
	grace := m.stopGrace
	if grace <= 0 {
		grace = defaultStopGrace
	}
	var sig syscall.Signal
	switch {
	case e.signalInFlight:
	case e.termSentAt.IsZero():
		sig = syscall.SIGTERM
	case e.killSentAt.IsZero() && time.Since(e.termSentAt) >= grace:
		sig = syscall.SIGKILL
	}
	done := e.done
	handle := e.handle
	startupGuard := e.startupGuard
	e.startupGuard = nil
	e.stopped = true
	if sig != 0 {
		e.signalInFlight = true
	}
	m.mu.Unlock()
	if startupGuard != nil {
		_ = startupGuard.Close()
	}

	var sigErr error
	if sig != 0 {
		// Thaw first for the same reason the unbounded stop does: a frozen
		// container does not receive the signal.
		if sn, ok := rt.(Snapshotter); ok {
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			_, err := runWithin(time.Until(deadline), func() error {
				_, err := sn.Resume(ctx, handle)
				return err
			})
			cancel()
			if err != nil {
				slog.Warn("manager: unfreeze before bounded stop failed", "slug", slug, "idx", index, "err", err)
			}
		}
		sigErr = m.signalEntryWithin(rt, handle, e, sig, time.Until(deadline))
		if sigErr != nil {
			slog.Warn("manager: bounded stop signal failed", "slug", slug, "idx", index, "signal", sig, "err", sigErr)
		}
	}

	wait := time.Until(deadline)
	if wait < minExitProofWait {
		wait = minExitProofWait
	}
	if m.awaitExitProof(rt, handle, done, e, wait) {
		m.finalizeConfirmedStopWithin(rt, slug, poolKey, index, e, time.Until(deadline))
		return nil
	}

	m.mu.Lock()
	if e.exitObserved {
		m.mu.Unlock()
		m.finalizeConfirmedStopWithin(rt, slug, poolKey, index, e, time.Until(deadline))
		return nil
	}
	if pool := m.entries[poolKey]; index < len(pool) && pool[index] == e {
		e.stopPending = true
		if e.termSentAt.IsZero() && !e.signalInFlight {
			// No signal has reached the process yet, nor can one still
			// land, so an exit of its own is a crash, not this stop's doing
			// (see stopReplicaEntryImpl).
			e.stopped = false
		}
	}
	m.mu.Unlock()
	if sigErr != nil {
		return fmt.Errorf("app %s replica %d: %w (signal: %v)", slug, index, ErrStopUnconfirmed, sigErr)
	}
	return fmt.Errorf("app %s replica %d: %w", slug, index, ErrStopUnconfirmed)
}

// errRuntimeCallTimedOut reports a runtime call that did not return within
// its bound. It proves nothing about the process; the call may still land.
var errRuntimeCallTimedOut = errors.New("runtime call timed out")

// runWithin runs fn on its own goroutine and waits at most d for it. A call
// still running at the bound is abandoned, not cancelled: it runs to
// completion in the background with its result discarded and any panic
// recovered, so an abandoned container removal still happens. A d of zero or
// less still starts fn. finished reports whether fn returned in time.
func runWithin(d time.Duration, fn func() error) (finished bool, err error) {
	result := make(chan error, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				result <- fmt.Errorf("runtime call panicked: %v", rec)
			}
		}()
		result <- fn()
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case err := <-result:
		return true, err
	case <-timer.C:
		return false, errRuntimeCallTimedOut
	}
}

// signalEntryWithin delivers sig to e's process through rt, bounded by d. The
// caller has set e.signalInFlight; the call clears it when it returns, and
// records sig as delivered if it succeeded, even when that happens after d
// has run out and the caller has moved on.
func (m *Manager) signalEntryWithin(rt Runtime, handle RunHandle, e *entry, sig syscall.Signal, d time.Duration) error {
	_, err := runWithin(d, func() error {
		delivered := false
		defer func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			e.signalInFlight = false
			if delivered {
				m.recordSignalLocked(e, sig)
			}
		}()
		if err := rt.Signal(handle, sig); err != nil {
			return err
		}
		delivered = true
		return nil
	})
	return err
}

// monitorDone reports whether the exit monitor has finished, without waiting.
func monitorDone(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// awaitExitProof waits up to d for proof that the process behind e exited.
// The exit monitor's verdict is preferred; once the monitor has finished
// without proof (its Wait failed transiently, or it panicked) it will never
// run again, so the runtime is asked directly for the rest of the window. A
// nil or *ProcessExitError result is proof and is recorded on the entry; any
// other outcome, a timeout included, proves nothing.
func (m *Manager) awaitExitProof(rt Runtime, handle RunHandle, done <-chan struct{}, e *entry, d time.Duration) bool {
	deadline := time.Now().Add(d)
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		return false
	}
	if m.exitObservedLocked(e) {
		return true
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	// Bounded as well as cancellable: a runtime's Wait may not honour ctx
	// promptly (the native adopted-process sweep runs its own grace).
	_, waitErr := runWithin(time.Until(deadline), func() error { return waitRecovered(ctx, rt, handle) })
	var exitErr *ProcessExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return false
	}
	m.mu.Lock()
	e.exitObserved = true
	m.mu.Unlock()
	return true
}

// waitRecovered calls rt.Wait, turning a panic into an error so a faulty
// runtime fails the stop's proof instead of crashing the caller, matching the
// exit monitor's own recover.
func waitRecovered(ctx context.Context, rt Runtime, handle RunHandle) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("manager: runtime Wait panicked during stop", "pid", handle.PID, "panic", rec)
			err = fmt.Errorf("runtime wait panicked: %v", rec)
		}
	}()
	return rt.Wait(ctx, handle)
}

// exitObservedLocked reads e.exitObserved under the manager lock, right after
// a signalled done has closed. The exit monitor is the only writer and always
// sets it (or not) under the same lock before done closes, so this cannot race
// ahead of that write.
func (m *Manager) exitObservedLocked(e *entry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.exitObserved
}

// finalizeConfirmedStop runs once a stop is confirmed, whether by the
// non-blocking pre-check or after signalling. It removes the entry from its
// slot unless the entry is stopPending AND its fence is claimed, in which
// case only the claiming queue's ReleaseStopPending may remove it: the entry
// staying in place is what keeps Start and the watcher away from the slot
// until the queue has durably recorded the exit. An unclaimed stopPending
// entry is removed here like any other confirmed stop - no queue owns its
// fence, so there is nothing left to protect once the stop is confirmed. The
// backing container, if any, is always removed - the process is confirmed
// gone either way.
func (m *Manager) finalizeConfirmedStop(rt Runtime, slug, poolKey string, index int, e *entry) {
	m.mu.Lock()
	pool := m.entries[poolKey]
	// Start may replace an exited entry after the monitor marks it stopped but
	// before this waiter reacquires m.mu. Only clear the incarnation we actually
	// signalled; stale cleanup must never orphan a live replacement.
	if index < len(pool) && pool[index] == e && (!e.stopPending || !e.stopPendingClaimed) {
		// A clean stop is not a crash: drop only this incarnation's exit verdict.
		delete(m.lastExit, replicaKey{poolKey, index})
		pool[index] = nil
		for len(pool) > 0 && pool[len(pool)-1] == nil {
			pool = pool[:len(pool)-1]
		}
		if len(pool) == 0 {
			delete(m.entries, poolKey)
		} else {
			m.entries[poolKey] = pool
		}
	}
	m.mu.Unlock()

	// Container runtimes keep the stopped container around (no AutoRemove on
	// long-running apps) so recovery can inspect a crash. Now that the Manager
	// has confirmed this replica exited on an intentional stop/replace, drop
	// it so stopped containers do not accumulate. Native runtime does not
	// implement this capability; the assertion simply fails and is skipped.
	if cr, ok := rt.(containerRemover); ok {
		if err := cr.RemoveHandle(e.handle); err != nil {
			slog.Warn("manager: remove container after stop", "slug", slug, "idx", index, "err", err)
		}
	}
}

// finalizeConfirmedStopWithin is finalizeConfirmedStop for a bounded stop:
// the container removal waits at most d and otherwise finishes in the
// background, so a hung runtime cannot hold the caller past its budget.
func (m *Manager) finalizeConfirmedStopWithin(rt Runtime, slug, poolKey string, index int, e *entry, d time.Duration) {
	m.finalizeConfirmedStop(withoutRemoval{rt}, slug, poolKey, index, e)
	cr, ok := rt.(containerRemover)
	if !ok {
		return
	}
	finished, err := runWithin(d, func() error { return cr.RemoveHandle(e.handle) })
	switch {
	case !finished:
		slog.Warn("manager: container removal after bounded stop still running; continuing in background", "slug", slug, "idx", index)
	case err != nil:
		slog.Warn("manager: remove container after stop", "slug", slug, "idx", index, "err", err)
	}
}

// withoutRemoval hides a runtime's containerRemover capability, so
// finalizeConfirmedStop skips its inline removal and the caller can bound it.
type withoutRemoval struct{ Runtime }

// ReplicaIncarnation returns the current occupant's incarnation and PID for
// slug/index, or ok=false when the slot is empty. A caller queueing a stop
// retry captures this at enqueue time so the retry can target exactly the
// process it meant to stop, never a replacement that has since taken the slot.
func (m *Manager) ReplicaIncarnation(slug string, index int) (gen uint64, pid int, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pool := m.entries[m.activePoolKeyLocked(slug)]
	if index < 0 || index >= len(pool) || pool[index] == nil {
		return 0, 0, false
	}
	e := pool[index]
	return e.incarnation, e.handle.PID, true
}

// incarnationSlotLocked finds the pool holding slug/index's incarnation gen.
// It looks in the active pool first and then in every other generation pool
// of the slug: an activation moves a still-running previous generation out of
// the active pool without stopping it, so a stop queued before the activation
// must still reach that exact process. Incarnations are unique per Manager, so
// a match in any pool is the queued process and never a replacement.
func (m *Manager) incarnationSlotLocked(slug string, index int, gen uint64) (string, bool) {
	holds := func(key string) bool {
		pool := m.entries[key]
		return index >= 0 && index < len(pool) && pool[index] != nil &&
			pool[index].incarnation == gen && pool[index].info.Slug == slug
	}
	active := m.activePoolKeyLocked(slug)
	if holds(active) {
		return active, true
	}
	for key := range m.entries {
		if key != active && holds(key) {
			return key, true
		}
	}
	return "", false
}

// ClaimStopPending marks a stopPending entry's fence as claimed by a retry
// queue, keyed to the exact incarnation gen identifies. Once claimed, the
// exit monitor preserves the fence instead of auto-clearing it when it proves
// the process gone, so only the claiming queue's ReleaseStopPending (once it
// has durably recorded that exit) may then remove the entry. gen must be the
// incarnation ReplicaIncarnation returned for this slot; a mismatch (the slot
// emptied or changed hands between that lookup and this call) is a no-op
// returning false, since there is then no longer an entry for this queue to
// own - the incarnation it meant to fence already left the slot some other,
// safe way (see StopReplicaIncarnation).
func (m *Manager) ClaimStopPending(slug string, index int, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	poolKey, ok := m.incarnationSlotLocked(slug, index, gen)
	if !ok {
		return false
	}
	// Set both: an exit the monitor proved after the unconfirmed stop and
	// before this claim has already cleared the then-unclaimed stopPending,
	// and the fence is what keeps Start off the slot until the queue's
	// ReleaseStopPending.
	e := m.entries[poolKey][index]
	e.stopPending = true
	e.stopPendingClaimed = true
	return true
}

// StopReplicaIncarnation retries a confirmed stop against exactly the
// incarnation gen identifies, never a replacement that has since taken the
// slot. It returns ErrIncarnationGone when the slot no longer holds that
// incarnation. An entry leaves its slot only once its exit was observed (by
// the exit monitor, this call's own pre-check, or an earlier confirmed stop)
// or through an owning teardown such as app delete or eviction; a replacement
// Start refuses a slot still running or fenced stopPending, and a claimed
// fence is removed only by a confirmed stop or ReleaseStopPending. So
// ErrIncarnationGone is itself proof the process is gone; it is not a failure
// to retry.
func (m *Manager) StopReplicaIncarnation(slug string, index int, gen uint64) error {
	m.mu.Lock()
	poolKey, ok := m.incarnationSlotLocked(slug, index, gen)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("app %s replica %d incarnation %d: %w", slug, index, gen, ErrIncarnationGone)
	}
	expected := m.entries[poolKey][index]
	m.mu.Unlock()
	return m.stopReplicaEntryImpl(slug, poolKey, index, expected, true, true)
}

// ReleaseStopPending removes a claimed stopPending entry once its owning
// queue has durably recorded its exit, clearing the fence that kept Start and
// a slot-driving pass away from it. A mismatched or already-cleared
// incarnation is a no-op: an owning teardown (app delete, eviction) may have
// removed the entry first, which is fine since that path leaves no
// stopPending entry for the caller's DB write to correspond to.
func (m *Manager) ReleaseStopPending(slug string, index int, gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	poolKey, ok := m.incarnationSlotLocked(slug, index, gen)
	if !ok {
		return
	}
	pool := m.entries[poolKey]
	// The exit monitor's terminal log-run record lives only on this entry
	// when its persist failed, so retry it before the entry is dropped, as
	// eviction does. A run the monitor never finished is left to the caller,
	// which holds the confirmed exit and writes its own terminal verdict.
	if lr := pool[index].logRun; lr != nil && pool[index].finishFailed {
		m.finishLogRun(*lr)
	}
	delete(m.lastExit, replicaKey{poolKey, index})
	pool[index] = nil
	for len(pool) > 0 && pool[len(pool)-1] == nil {
		pool = pool[:len(pool)-1]
	}
	if len(pool) == 0 {
		delete(m.entries, poolKey)
	} else {
		m.entries[poolKey] = pool
	}
}

// containerRemover is the optional capability a container Runtime implements
// to delete the backing container once a replica has stopped. NativeRuntime
// does not implement it.
type containerRemover interface {
	RemoveHandle(RunHandle) error
}

// EvictReplicaIfWorker removes a replica from the manager's view without
// signaling its runtime, freeing the slug+index slot so a re-placement Start
// succeeds. It is used when the backing worker is already gone (heartbeat
// down-sweep or admin revoke): unlike StopReplica it sends no signal, because
// dialing a dead worker would hang. The evicted entry's log file is closed under
// the lock; the entry's own (now stale) exit-monitor goroutine sees the slot nil
// and is a no-op.
//
// Eviction is gated on the entry still being owned by workerID: a worker-loss
// pass can race a redeploy that already re-placed this slot onto a healthy worker
// (registering its route and starting a new manager entry before persisting the
// new replica row). Evicting unconditionally would drop that live replacement; so
// an entry owned by a different worker is left untouched. A no-op when the slot is
// already empty.
func (m *Manager) EvictReplicaIfWorker(slug string, index int, workerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	poolKey := m.activePoolKeyLocked(slug)
	pool := m.entries[poolKey]
	if index >= len(pool) || pool[index] == nil {
		return
	}
	if pool[index].info.WorkerID != workerID {
		return
	}
	// Close the run's durable record as lost only while it is still open. A
	// replica that crashed on the dying worker before the loss pass got here
	// already has its terminal record (status, exit cause, finish time) written
	// by the exit monitor; the run-history UPDATE is keyed on run_id and
	// unguarded, so re-finishing would silently rewrite that verdict as lost.
	// An in-memory FinishedAt does not prove the record is durable, though: if
	// the monitor's persist failed, this eviction is the last actor holding the
	// verdict, so retry the existing terminal payload (best-effort; a second
	// failure is logged and the verdict is gone with the entry).
	if lr := pool[index].logRun; lr != nil {
		switch {
		case lr.FinishedAt.IsZero():
			run := *lr
			run.Status = StatusLost
			run.FinishedAt = time.Now().UTC()
			m.finishLogRun(run)
		case pool[index].finishFailed:
			m.finishLogRun(*lr)
		}
	}
	pool[index] = nil
	for len(pool) > 0 && pool[len(pool)-1] == nil {
		pool = pool[:len(pool)-1]
	}
	if len(pool) == 0 {
		delete(m.entries, poolKey)
	} else {
		m.entries[poolKey] = pool
	}
	key := replicaKey{poolKey, index}
	if lf := m.logFiles[key]; lf != nil {
		lf.Close()
		delete(m.logFiles, key)
	}
}

// Stop signals all replicas for a slug to stop in parallel and waits for all to exit.
func (m *Manager) Stop(slug string) error {
	return m.stop(slug, false)
}

// StopConfirmed is the publication-safe pool stop. It succeeds only after
// every tracked replica has been observed physically terminated; an
// unconfirmed replica remains tracked so recovery can keep fencing it.
func (m *Manager) StopConfirmed(slug string) error {
	return m.stop(slug, true)
}

func (m *Manager) stop(slug string, requireConfirmed bool) error {
	m.mu.Lock()
	type stopTarget struct {
		poolKey string
		index   int
	}
	var targets []stopTarget
	for poolKey, pool := range m.entries {
		for i, e := range pool {
			if e != nil && e.info.Slug == slug {
				targets = append(targets, stopTarget{poolKey: poolKey, index: i})
			}
		}
	}
	// A replica still launching is stopped too: its slot may hold nothing
	// yet, or only the predecessor the launch is replacing.
	for key, ps := range m.starting {
		if ps.slug != slug {
			continue
		}
		if pool := m.entries[key.Slug]; key.Index < len(pool) && pool[key.Index] != nil && pool[key.Index].info.Slug == slug {
			continue
		}
		targets = append(targets, stopTarget{poolKey: key.Slug, index: key.Index})
	}
	m.mu.Unlock()

	if len(targets) == 0 {
		return fmt.Errorf("app %s: %w", slug, ErrReplicaNotFound)
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(targets))
	for _, target := range targets {
		wg.Add(1)
		go func(target stopTarget) {
			defer wg.Done()
			// A panic here must not vanish silently: the caller would see a
			// false success (nil combined error) for a replica that never
			// actually stopped. Converting it into an error keeps the fan-out
			// pattern below intact instead of crashing the process.
			defer func() {
				if r := recover(); r != nil {
					safego.RepanicFatal(r)
					errs <- fmt.Errorf("replica %d: panic: %v", target.index, r)
				}
			}()
			if err := m.stopReplicaByPoolKey(slug, target.poolKey, target.index, requireConfirmed); err != nil {
				errs <- fmt.Errorf("replica %d: %w", target.index, err)
			}
		}(target)
	}
	wg.Wait()
	close(errs)
	var combined []error
	for e := range errs {
		combined = append(combined, e)
	}
	if len(combined) > 0 {
		return errors.Join(combined...)
	}
	return nil
}

// startingInPoolLocked reports whether a Start is launching a replica into
// poolKey. The caller holds m.mu.
func (m *Manager) startingInPoolLocked(poolKey string) bool {
	for key := range m.starting {
		if key.Slug == poolKey {
			return true
		}
	}
	return false
}

// Suspend freezes every running replica of slug via the tier runtime's
// Snapshotter capability, releasing host RAM. It returns freed=true ONLY when
// every replica's warmed memory was released; in that case each frozen replica's
// in-memory status becomes StatusSuspended (the entry is kept - the process/
// container is paused, not gone). If the runtime is not a Snapshotter, or any
// replica could not be freed, Suspend restores any replicas it had frozen (so
// the whole pool is back to a normal running state the caller can Stop) and
// returns freed=false, so the caller falls back to Stop (which always frees RAM).
func (m *Manager) Suspend(slug string) (bool, error) {
	type target struct {
		index  int
		handle RunHandle
		tier   string
	}
	m.mu.Lock()
	poolKey := m.activePoolKeyLocked(slug)
	pool := m.entries[poolKey]
	targets := make([]target, 0, len(pool))
	for i, e := range pool {
		if e != nil && e.info.Status == StatusRunning {
			targets = append(targets, target{i, e.handle, e.tier})
		}
	}
	launching := m.startingInPoolLocked(poolKey)
	m.mu.Unlock()
	if launching {
		// A replica still launching cannot be frozen with the rest, so the
		// pool cannot be suspended whole; the caller stops it instead, which
		// also cancels the launch.
		return false, nil
	}
	if len(targets) == 0 {
		return false, fmt.Errorf("app %s not running", slug)
	}

	frozen := make([]target, 0, len(targets))
	var firstErr error
	allFreed := true
	for _, t := range targets {
		sn, ok := m.runtimeFor(t.tier).(Snapshotter)
		if !ok {
			allFreed = false
			firstErr = ErrRuntimeNotSnapshotter
			break
		}
		freed, err := sn.Suspend(context.Background(), t.handle)
		switch {
		case err != nil:
			allFreed = false
			if firstErr == nil {
				firstErr = err
			}
		case !freed:
			allFreed = false
		default:
			frozen = append(frozen, t)
		}
		if !allFreed {
			// Abort early: we are falling back to Stop for the whole pool, so
			// freezing the remaining replicas would only be undone below.
			break
		}
	}

	if allFreed {
		m.mu.Lock()
		pool := m.entries[poolKey]
		for _, t := range frozen {
			// Re-check identity under the lock: a concurrent stop/replace may have
			// niled or replaced this slot while Suspend ran unlocked. Only flip the
			// status of the entry we actually froze, never a fresh replacement, and
			// only when it is still the pre-freeze StatusRunning we observed: a Stop
			// that began while Suspend was unlocked (stopped=true) or an unrelated
			// exit that the exit-monitor already classified (StatusCrashed/Lost)
			// must not be overwritten back to StatusSuspended.
			if t.index < len(pool) && pool[t.index] != nil && pool[t.index].handle == t.handle &&
				!pool[t.index].stopped && pool[t.index].info.Status == StatusRunning {
				pool[t.index].info.Status = StatusSuspended
			}
		}
		m.mu.Unlock()
		return true, nil
	}

	// Partial/failed: restore any replicas we froze (Resume is idempotent) so the
	// whole pool is back to a normal running state and the caller's Stop path
	// works without hitting a frozen cgroup.
	for _, t := range frozen {
		if sn, ok := m.runtimeFor(t.tier).(Snapshotter); ok {
			if _, rerr := sn.Resume(context.Background(), t.handle); rerr != nil {
				slog.Warn("manager: restore after partial suspend failed", "slug", slug, "idx", t.index, "err", rerr)
			}
		}
	}
	return false, firstErr
}

// SuspendReplica freezes a single running replica via the tier runtime's
// Snapshotter, releasing its host RAM, and flips the in-memory entry to
// StatusSuspended on success. It is the per-replica analogue of Suspend, mirroring
// Resume's index-addressed shape, used by the warm pool to freeze drained replicas
// while the floor keeps serving.
//
// Returns freed=true ONLY when the warmed memory was actually released. On any
// other result the driver has already restored the replica to a normally stoppable
// state (per the Snapshotter contract), so the entry is left StatusRunning and the
// caller falls back to StopReplica: (false, ErrRuntimeNotSnapshotter) when the tier
// runtime cannot snapshot, (false, nil) when too little was reclaimed, (false, err)
// on a driver error.
func (m *Manager) SuspendReplica(slug string, index int) (bool, error) {
	m.mu.Lock()
	poolKey := m.activePoolKeyLocked(slug)
	pool := m.entries[poolKey]
	if index >= len(pool) || pool[index] == nil {
		m.mu.Unlock()
		return false, fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaNotFound)
	}
	e := pool[index]
	if e.info.Status != StatusRunning {
		m.mu.Unlock()
		return false, fmt.Errorf("app %s replica %d: not running", slug, index)
	}
	handle, tier := e.handle, e.tier
	m.mu.Unlock()

	sn, ok := m.runtimeFor(tier).(Snapshotter)
	if !ok {
		return false, fmt.Errorf("app %s replica %d: %w", slug, index, ErrRuntimeNotSnapshotter)
	}
	freed, err := sn.Suspend(context.Background(), handle)
	if err != nil || !freed {
		// The driver restored the replica per contract; leave it StatusRunning so
		// the caller's StopReplica path operates on a normal, stoppable replica.
		return false, err
	}

	m.mu.Lock()
	// Re-check identity under the lock: a concurrent stop/replace may have niled or
	// replaced this slot while Suspend ran unlocked. Only flip the entry we froze,
	// and only when it is still the pre-freeze StatusRunning we observed: a Stop
	// that began while Suspend was unlocked (stopped=true) or an unrelated exit
	// that the exit-monitor already classified (StatusCrashed/Lost) must not be
	// overwritten back to StatusSuspended.
	if pool := m.entries[poolKey]; index < len(pool) && pool[index] != nil && pool[index].handle == handle &&
		!pool[index].stopped && pool[index].info.Status == StatusRunning {
		pool[index].info.Status = StatusSuspended
	}
	m.mu.Unlock()
	return true, nil
}

// Resume restores a single suspended replica via the tier runtime's Snapshotter
// capability and returns its (possibly updated) route endpoint. The in-memory
// entry returns to StatusRunning with the resumed endpoint's URL/WorkerID/handle.
// Returns a wrapped ErrRuntimeNotSnapshotter, ErrReplicaNotSuspended, or
// ErrReplicaNotFound sentinel when the slot cannot be resumed, so the caller
// cold-boots it instead. ErrReplicaStopPending means the caller must wait
// for exit confirmation before attempting a replacement.
func (m *Manager) Resume(slug string, index int) (ReplicaEndpoint, error) {
	m.mu.Lock()
	poolKey := m.activePoolKeyLocked(slug)
	pool := m.entries[poolKey]
	if index >= len(pool) || pool[index] == nil {
		m.mu.Unlock()
		return ReplicaEndpoint{}, fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaNotFound)
	}
	e := pool[index]
	if e.stopPending || (e.stopped && !e.exitObserved) {
		m.mu.Unlock()
		return ReplicaEndpoint{}, fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaStopPending)
	}
	if e.info.Status != StatusSuspended {
		m.mu.Unlock()
		return ReplicaEndpoint{}, fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaNotSuspended)
	}
	handle, tier := e.handle, e.tier
	m.mu.Unlock()

	sn, ok := m.runtimeFor(tier).(Snapshotter)
	if !ok {
		return ReplicaEndpoint{}, fmt.Errorf("app %s replica %d: %w", slug, index, ErrRuntimeNotSnapshotter)
	}
	ep, err := sn.Resume(context.Background(), handle)
	if err != nil {
		// The driver has torn down the stale resource per contract; the entry is
		// left for the caller's cold-boot (Start) to replace.
		return ReplicaEndpoint{}, fmt.Errorf("resume replica %d: %w", index, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// The driver runs without the manager lock. Only publish its endpoint
	// if the same suspended worker still owns the slot and is free to serve.
	if e.stopPending || (e.stopped && !e.exitObserved) {
		return ReplicaEndpoint{}, fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaStopPending)
	}
	pool = m.entries[poolKey]
	if index >= len(pool) || pool[index] != e || e.handle != handle || e.info.Status != StatusSuspended {
		return ReplicaEndpoint{}, fmt.Errorf("app %s replica %d: %w", slug, index, ErrReplicaNotSuspended)
	}
	if ep.URL == "" {
		// In-place resume preserves the route. Drivers that restore under
		// a new identity return a non-empty URL.
		ep.URL = e.info.EndpointURL
	}
	e.info.Status = StatusRunning
	e.info.EndpointURL = ep.URL
	e.info.WorkerID = ep.WorkerID
	e.handle = ep.Handle
	return ep, nil
}

// StopAll gracefully stops every tracked app across all slugs, concurrently.
// Used on server shutdown when server.shutdown_apps is "stop" so the host is
// left clean instead of with orphaned subprocesses/containers. Errors are
// aggregated; a failure to stop one app does not block the others.
func (m *Manager) StopAll() error {
	m.mu.Lock()
	slugSet := make(map[string]struct{}, len(m.entries))
	for _, pool := range m.entries {
		for _, e := range pool {
			if e != nil {
				slugSet[e.info.Slug] = struct{}{}
				break
			}
		}
	}
	launching := make([]chan struct{}, 0, len(m.starting))
	for _, ps := range m.starting {
		slugSet[ps.slug] = struct{}{}
		launching = append(launching, ps.done)
	}
	m.mu.Unlock()
	// A launch the stops below cancel stops its own replica once the runtime
	// returns, which can take longer than a stop waits. Shutdown waits for
	// those launches so it does not leave behind a replica that is only
	// published after StopAll returned.
	defer func() {
		for _, done := range launching {
			<-done
		}
	}()
	slugs := make([]string, 0, len(slugSet))
	for slug := range slugSet {
		slugs = append(slugs, slug)
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(slugs))
	for _, slug := range slugs {
		wg.Add(1)
		go func(slug string) {
			defer wg.Done()
			// See the matching recover in stop(): a panic must become an
			// error on errs, never a silently-false-successful join.
			defer func() {
				if r := recover(); r != nil {
					safego.RepanicFatal(r)
					errs <- fmt.Errorf("%s: panic: %v", slug, r)
				}
			}()
			if err := m.Stop(slug); err != nil {
				errs <- fmt.Errorf("%s: %w", slug, err)
			}
		}(slug)
	}
	wg.Wait()
	close(errs)
	var combined []error
	for e := range errs {
		combined = append(combined, e)
	}
	return errors.Join(combined...)
}

// Status returns the first running replica, or a synthetic stopped record.
// Callers that need per-replica info should use AllForSlug.
func (m *Manager) Status(slug string) (*ProcessInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries[m.activePoolKeyLocked(slug)] {
		if e != nil && e.info.Status == StatusRunning {
			snap := *e.info
			return &snap, nil
		}
	}
	return &ProcessInfo{Slug: slug, Status: StatusStopped}, nil
}

// RunningContainerIDs returns the set of container IDs the Manager currently
// has adopted across all slugs. Empty for native runtime (handles carry a PID,
// not a container ID). Used by the startup orphan-container sweep to decide
// which ShinyHub-labeled containers have no live owner.
func (m *Manager) RunningContainerIDs() map[string]bool {
	// A launch in flight owns a container whose ID is not known yet, so the
	// answer waits for every launch to publish or fail; otherwise a sweep
	// would read that container as ownerless and remove it.
	m.mu.Lock()
	for len(m.starting) > 0 {
		launching := make([]chan struct{}, 0, len(m.starting))
		for _, ps := range m.starting {
			launching = append(launching, ps.done)
		}
		m.mu.Unlock()
		for _, done := range launching {
			<-done
		}
		m.mu.Lock()
	}
	defer m.mu.Unlock()
	ids := make(map[string]bool)
	for _, pool := range m.entries {
		for _, e := range pool {
			if e != nil && e.handle.ContainerID != "" {
				ids[e.handle.ContainerID] = true
			}
		}
	}
	return ids
}

// All returns a snapshot of all tracked ProcessInfo entries across all slugs.
func (m *Manager) All() []*ProcessInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []*ProcessInfo{}
	for _, pool := range m.entries {
		for _, e := range pool {
			if e != nil {
				snap := *e.info
				out = append(out, &snap)
			}
		}
	}
	return out
}

// AllForSlug returns per-replica info for one slug, preserving index order.
// Slots for down replicas are nil.
func (m *Manager) AllForSlug(slug string) []*ProcessInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	pool := m.entries[m.activePoolKeyLocked(slug)]
	out := make([]*ProcessInfo, len(pool))
	for i, e := range pool {
		if e != nil {
			snap := *e.info
			out[i] = &snap
		}
	}
	return out
}

// GetReplica returns a snapshot of the ProcessInfo for a specific replica.
func (m *Manager) GetReplica(slug string, index int) (*ProcessInfo, bool) {
	info, _, _ := m.ReplicaDrainSnapshot(slug, index, 0)
	return info, info != nil
}

// ReplicaDrainSnapshot reads the occupant and stop progress together. A
// signalled worker can still report running until its exit monitor finishes.
// A nonzero stopping incarnation identifies the exact worker to clean up.
// A positive budget permits a second Wait if the monitor lost contact.
func (m *Manager) ReplicaDrainSnapshot(slug string, index int, budget time.Duration) (info *ProcessInfo, stopping uint64, exited bool) {
	m.mu.Lock()
	pool := m.entries[m.activePoolKeyLocked(slug)]
	if index < 0 || index >= len(pool) || pool[index] == nil {
		m.mu.Unlock()
		return nil, 0, false
	}
	e := pool[index]
	snap := *e.info
	if !e.stopped {
		m.mu.Unlock()
		return &snap, 0, false
	}
	stopping, exited = e.incarnation, e.exitObserved
	handle, tier, done := e.handle, e.tier, e.done
	m.mu.Unlock()
	if budget > 0 && !exited && monitorDone(done) {
		exited = m.awaitExitProof(m.runtimeFor(tier), handle, done, e, budget)
	}
	return &snap, stopping, exited
}

// HoldsLiveProcess reports whether any process of slug, in any pool (active,
// staged or draining generation, elastic), may still be alive. A suspended
// process is alive, and a lost or unknown one is not known to be dead; only
// stopped and crashed entries count as gone.
func (m *Manager) HoldsLiveProcess(slug string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, pool := range m.entries {
		for _, e := range pool {
			if e == nil || e.info.Slug != slug {
				continue
			}
			if e.stopPending || (e.info.Status != StatusStopped && e.info.Status != StatusCrashed) {
				return true
			}
		}
	}
	for _, ps := range m.starting {
		if ps.slug == slug {
			return true
		}
	}
	return false
}

// HasRunning reports whether any replica in the slug's selected active pool is
// still running. Deployment admission must not infer liveness from slot zero:
// a degraded multi-replica pool may still be serving from another slot.
func (m *Manager) HasRunning(slug string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.entries[m.activePoolKeyLocked(slug)] {
		if entry != nil && entry.info.Status == StatusRunning {
			return true
		}
	}
	return false
}

// HandleReplica returns the RunHandle for a specific replica, or false if not tracked.
func (m *Manager) HandleReplica(slug string, index int) (RunHandle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pool := m.entries[m.activePoolKeyLocked(slug)]
	if index >= len(pool) || pool[index] == nil {
		return RunHandle{}, false
	}
	return pool[index].handle, true
}

// GetGenerationReplica returns a replica from one exact deployment generation,
// whether that generation is staged, active, or draining.
func (m *Manager) GetGenerationReplica(slug string, deploymentID int64, index int) (*ProcessInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.poolKeyForDeploymentLocked(slug, deploymentID)
	if !ok {
		return nil, false
	}
	pool := m.entries[key]
	if index < 0 || index >= len(pool) || pool[index] == nil || pool[index].info.DeploymentID != deploymentID {
		return nil, false
	}
	snap := *pool[index].info
	return &snap, true
}

// HandleGenerationReplica returns the runtime handle for one exact generation.
func (m *Manager) HandleGenerationReplica(slug string, deploymentID int64, index int) (RunHandle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.poolKeyForDeploymentLocked(slug, deploymentID)
	if !ok {
		return RunHandle{}, false
	}
	pool := m.entries[key]
	if index < 0 || index >= len(pool) || pool[index] == nil || pool[index].info.DeploymentID != deploymentID {
		return RunHandle{}, false
	}
	return pool[index].handle, true
}

// ActivateGeneration atomically selects a fully staged manager pool for all
// ordinary slug-based operations. It does not stop the previous generation.
func (m *Manager) ActivateGeneration(slug string, deploymentID int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	candidateKey := generationPoolKey(slug, deploymentID)
	candidate := m.entries[candidateKey]
	if len(candidate) == 0 {
		return 0, fmt.Errorf("activate generation %d for %s: %w", deploymentID, slug, ErrReplicaNotFound)
	}
	for i, e := range candidate {
		if e == nil || e.info.Status != StatusRunning {
			return 0, fmt.Errorf("activate generation %d for %s: replica %d is not running", deploymentID, slug, i)
		}
	}
	activeKey := m.activePoolKeyLocked(slug)
	var previous int64
	for _, e := range m.entries[activeKey] {
		if e != nil {
			previous = e.info.DeploymentID
			break
		}
	}
	m.activePoolKeys[slug] = candidateKey
	return previous, nil
}

// SelectGeneration points ordinary slug-based operations at any already
// tracked generation. It is used to compensate a partially completed
// activation; unlike ActivateGeneration it does not require a staged key.
func (m *Manager) SelectGeneration(slug string, deploymentID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.poolKeyForDeploymentLocked(slug, deploymentID)
	if !ok {
		return fmt.Errorf("select generation %d for %s: %w", deploymentID, slug, ErrReplicaNotFound)
	}
	m.activePoolKeys[slug] = key
	return nil
}

// StopGeneration retires one exact generation without disturbing the active
// generation selected for the app.
func (m *Manager) StopGeneration(slug string, deploymentID int64) error {
	m.mu.Lock()
	type launchingStart struct {
		key replicaKey
		ps  *pendingStart
	}
	var launching []launchingStart
	for key, ps := range m.starting {
		if ps.slug == slug && ps.deploymentID == deploymentID {
			launching = append(launching, launchingStart{key, ps})
		}
	}
	poolKey, ok := m.poolKeyForDeploymentLocked(slug, deploymentID)
	if !ok && len(launching) == 0 {
		m.mu.Unlock()
		return fmt.Errorf("app %s deployment %d: %w", slug, deploymentID, ErrReplicaNotFound)
	}
	pool := m.entries[poolKey]
	type generationStopTarget struct {
		index int
		entry *entry
	}
	targets := make([]generationStopTarget, 0, len(pool))
	for i, e := range pool {
		if ok && e != nil && e.info.DeploymentID == deploymentID {
			targets = append(targets, generationStopTarget{index: i, entry: e})
		}
	}
	m.mu.Unlock()
	var errs []error
	// A replica of this generation that is still launching is cancelled
	// first. If its slot still holds a replica of the generation afterwards
	// (a launch whose exit was not proven), that replica is stopped below
	// like any other.
	for _, l := range launching {
		key := l.key
		proceed, err := m.cancelPendingStart(slug, key, l.ps, true)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !proceed {
			continue
		}
		m.mu.Lock()
		var e *entry
		if p := m.entries[key.Slug]; key.Index < len(p) {
			e = p[key.Index]
		}
		m.mu.Unlock()
		if e != nil && e.info.DeploymentID == deploymentID && !slices.ContainsFunc(targets, func(t generationStopTarget) bool { return t.entry == e }) {
			if err := m.stopReplicaEntry(slug, key.Slug, key.Index, e, true); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// A target in a slot whose launch was cancelled above was the replica that
	// launch replaced (a crashed replica it was restarting), so it is gone
	// because this stop already handled the slot. Any other target that has
	// left its slot is still reported, since something else removed it.
	for _, target := range targets {
		superseded := slices.ContainsFunc(launching, func(l launchingStart) bool {
			return l.key.Slug == poolKey && l.key.Index == target.index
		})
		err := m.stopReplicaEntry(slug, poolKey, target.index, target.entry, true)
		if err != nil && !(superseded && errors.Is(err, ErrReplicaNotFound)) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// StopGenerationReplica stops one exact candidate/draining replica without
// resolving through the app's active-generation pointer.
func (m *Manager) StopGenerationReplica(slug string, deploymentID int64, index int, requireConfirmed bool) error {
	m.mu.Lock()
	poolKey, ok := m.poolKeyForDeploymentLocked(slug, deploymentID)
	var expected *entry
	if ok {
		pool := m.entries[poolKey]
		ok = index >= 0 && index < len(pool) && pool[index] != nil && pool[index].info.DeploymentID == deploymentID
		if ok {
			expected = pool[index]
		}
	}
	var launchingKey replicaKey
	var launching *pendingStart
	for key, ps := range m.starting {
		if ps.slug == slug && ps.deploymentID == deploymentID && key.Index == index {
			launchingKey, launching = key, ps
			break
		}
	}
	m.mu.Unlock()
	if launching != nil {
		proceed, err := m.cancelPendingStart(slug, launchingKey, launching, requireConfirmed)
		if err != nil || !proceed {
			return err
		}
		return m.StopGenerationReplica(slug, deploymentID, index, requireConfirmed)
	}
	if !ok {
		return fmt.Errorf("app %s deployment %d replica %d: %w", slug, deploymentID, index, ErrReplicaNotFound)
	}
	return m.stopReplicaEntry(slug, poolKey, index, expected, requireConfirmed)
}

// Adopt re-registers a process that was not started by this Manager instance
// (e.g. recovered after a server restart). It starts the exit-monitoring
// goroutine so crashed processes are detected normally.
func (m *Manager) Adopt(slug string, info ProcessInfo, handle RunHandle) {
	tier := info.Tier
	if tier == "" {
		tier = m.defaultTier
	}
	info.Tier = tier
	done := make(chan struct{})
	var adoptedRun *LogRun
	if info.LogRunID != "" {
		adoptedRun = &LogRun{
			RunID: info.LogRunID, AppID: info.AppID, Slug: slug, ReplicaIndex: info.Index,
			DeploymentID: info.DeploymentID, AppVersion: info.AppVersion,
			Tier: tier, Provider: info.Provider, Status: info.Status,
		}
	}

	// Register the pool slot under the lock, then release it BEFORE the warm
	// re-adopt (file I/O) and the monitoring goroutine. The locked section is a
	// scoped func with its own defer so a panic cannot leak the manager lock.
	var rt Runtime
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		rt = m.runtimeFor(tier)
		pool := m.entries[slug]
		for len(pool) <= info.Index {
			pool = append(pool, nil)
		}
		pool[info.Index] = &entry{
			info: &info, handle: handle, tier: tier, logRun: adoptedRun, done: done,
			incarnation: m.nextIncarnation.Add(1),
		}
		m.entries[slug] = pool
	}()

	// Re-register warm-wake state for an adopted-after-restart replica so it can
	// be warm-frozen and warm-resumed again rather than cold-booting on its next
	// hibernate (Start does this via placeInAppCgroup; Adopt must do the
	// equivalent). Done outside the lock - it touches cgroup files - and
	// best-effort: ErrRuntimeNotSnapshotter (warm-wake off) is silent, and any
	// other error means the warm state is gone, so the replica hibernates via
	// Stop, exactly as before this re-registration existed.
	if rd, ok := rt.(DeploymentWarmReadopter); ok && info.DeploymentID > 0 {
		if err := rd.ReadoptDeploymentWarm(slug, info.DeploymentID, info.Index, handle.PID); err != nil && !errors.Is(err, ErrRuntimeNotSnapshotter) {
			slog.Warn("manager: warm re-adopt failed; replica will hibernate via stop",
				"slug", slug, "idx", info.Index, "err", err)
		}
	} else if rd, ok := rt.(WarmReadopter); ok {
		if err := rd.ReadoptWarm(slug, info.Index, handle.PID); err != nil && !errors.Is(err, ErrRuntimeNotSnapshotter) {
			slog.Warn("manager: warm re-adopt failed; replica will hibernate via stop",
				"slug", slug, "idx", info.Index, "err", err)
		}
	}
	// Re-register the resource-limit cgroup independent of warm-wake so an adopted
	// limited replica can still be torn down and have OOM-kills detected.
	if cr, ok := rt.(DeploymentCgroupReadopter); ok && info.DeploymentID > 0 {
		if err := cr.ReadoptDeploymentCgroup(slug, info.DeploymentID, info.Index, handle.PID); err != nil {
			slog.Warn("manager: resource-limit cgroup re-adopt failed",
				"slug", slug, "idx", info.Index, "err", err)
		}
	} else if cr, ok := rt.(CgroupReadopter); ok {
		if err := cr.ReadoptCgroup(slug, info.Index, handle.PID); err != nil {
			slog.Warn("manager: resource-limit cgroup re-adopt failed",
				"slug", slug, "idx", info.Index, "err", err)
		}
	}

	if observer, ok := rt.(interface{ ObserveRecoveredWorkload(StartParams, RunHandle) }); ok {
		p := StartParams{Slug: slug, Index: info.Index, DeploymentID: info.DeploymentID, AppVersion: info.AppVersion}
		observer.ObserveRecoveredWorkload(p, handle)
	}

	go m.monitorExit(exitMonitor{
		rt: rt, handle: handle, done: done,
		poolKey: slug, slug: slug, index: info.Index,
		// The limit an adopted process was started with is not recorded; the
		// watcher falls back to the app's stored limit when the verdict has 0.
		memoryLimitMB: 0,
		// An adopted process writes its output without the manager, so there is
		// no log writer to close.
		closesLogOutput: false,
		adopted:         true,
	})
}

// oomReporter is the optional runtime capability to report whether a just-exited
// process was OOM-killed (exceeded its cgroup memory limit). Only the native
// runtime implements it; container/remote runtimes report false here (Docker
// surfaces OOM through its own container state).
type oomReporter interface {
	ConsumeOOMKill(pid int) bool
}

// consumeOOM reads-and-clears the OOM verdict for a just-exited pid from the
// runtime, or false when the runtime does not track OOM.
func consumeOOM(rt Runtime, pid int) bool {
	if r, ok := rt.(oomReporter); ok {
		return r.ConsumeOOMKill(pid)
	}
	return false
}

// ResourceEnforcement reports whether per-app memory/CPU limits are actually
// enforced across the given tiers (an app may span several). A limit is reported
// enforced only when enforced on EVERY tier (AND), so an app that runs partly on
// a native host without cgroup delegation is correctly flagged. The native
// runtime is best-effort (gated on cgroup v2 delegation); container/remote
// runtimes apply hard limits, so a runtime that does not implement
// ResourceEnforcer is treated as enforcing both. With no tiers, the default tier
// is used.
func (m *Manager) ResourceEnforcement(tiers ...string) (memory, cpu bool) {
	if len(tiers) == 0 {
		tiers = []string{m.defaultTier}
	}
	memory, cpu = true, true
	for _, tier := range tiers {
		if re, ok := m.runtimeFor(tier).(ResourceEnforcer); ok {
			tm, tc := re.ResourceEnforcement()
			memory = memory && tm
			cpu = cpu && tc
		}
	}
	return memory, cpu
}

// LastExit returns the most recent exit verdict for a replica (whether it was
// OOM-killed and the limit in force), or ok=false when none is recorded.
func (m *Manager) LastExit(slug string, index int) (ExitVerdict, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.lastExit[replicaKey{m.activePoolKeyLocked(slug), index}]
	return v, ok
}

// ForceEntry directly inserts a ProcessInfo without starting an exit-monitoring
// goroutine. Used in tests to inject state without starting a real process.
// For production recovery use Adopt, which starts the monitoring goroutine.
func (m *Manager) ForceEntry(slug string, info ProcessInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	poolKey := m.activePoolKeyLocked(slug)
	pool := m.entries[poolKey]
	for len(pool) <= info.Index {
		pool = append(pool, nil)
	}
	pool[info.Index] = &entry{info: &info, handle: RunHandle{PID: info.PID}, tier: m.defaultTier, done: make(chan struct{})}
	m.entries[poolKey] = pool
}

// LogTail returns the last n lines of a replica's log file joined by newlines,
// or "" when the log cannot be read. Used to capture a crash diagnostic (e.g. a
// Python traceback) when an app transitions to "crashed".
func (m *Manager) LogTail(slug string, index, n int) string {
	r, ok := m.LogReader(slug, index)
	if !ok {
		return ""
	}
	lines, err := r.Tail(n)
	if err != nil {
		return ""
	}
	return strings.Join(lines, "\n")
}

// LogReader returns a LogReader for a specific replica's log file.
// Returns false if no log file exists yet (replica has never been started).
func (m *Manager) LogReader(slug string, index int) (*LogReader, bool) {
	if runs, err := ListLogRuns(m.appsDir, slug); err == nil {
		for _, run := range runs {
			if run.Index == index {
				return NewLogReader(logRunPath(m.appsDir, slug, index, run.RunID)), true
			}
		}
	}
	path := filepath.Join(m.appsDir, slug, fmt.Sprintf("app-%d.log", index))
	if _, err := os.Stat(path); err != nil {
		return nil, false
	}
	return NewLogReader(path), true
}

// LogRunReader opens one immutable execution by replica index and run ID.
func (m *Manager) LogRunReader(slug string, index int, runID string) (*LogReader, bool) {
	if !validLogRunID(runID) {
		return nil, false
	}
	path := logRunPath(m.appsDir, slug, index, runID)
	if _, err := os.Stat(path); err != nil {
		return nil, false
	}
	return NewLogReader(path), true
}

// LegacyLogReader opens the pre-run-history app-N.log file. It exists only so
// upgrades retain access to logs written before immutable run IDs were added.
func (m *Manager) LegacyLogReader(slug string, index int) (*LogReader, bool) {
	path := filepath.Join(m.appsDir, slug, fmt.Sprintf("app-%d.log", index))
	if _, err := os.Stat(path); err != nil {
		return nil, false
	}
	return NewLogReader(path), true
}

// LogRuns returns immutable run files retained for an app, newest first.
func (m *Manager) LogRuns(slug string) ([]LogSource, error) {
	return ListLogRuns(m.appsDir, slug)
}

// PruneLogRunFiles reconciles node-local immutable files with database-retained
// IDs. A run's file can exist before the database records it, so every run
// the manager holds, published or still launching, is kept. Holding m.mu
// across the scan makes that set exact: a launch registers its run ID under
// m.mu before creating the file.
func (m *Manager) PruneLogRunFiles(retained map[string]struct{}) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	keep := make(map[string]struct{}, len(retained)+len(m.entries))
	for runID := range retained {
		keep[runID] = struct{}{}
	}
	for _, pool := range m.entries {
		for _, entry := range pool {
			if entry != nil && entry.logRun != nil {
				keep[entry.logRun.RunID] = struct{}{}
			}
		}
	}
	for _, ps := range m.starting {
		if ps.runID != "" {
			keep[ps.runID] = struct{}{}
		}
	}
	return PruneLogRunFiles(m.appsDir, keep)
}

// LogSources returns every retained primary replica log for an app, including
// logs whose replica row was removed during scale-down.
func (m *Manager) LogSources(slug string) ([]LogSource, error) {
	return ListLogSources(m.appsDir, slug)
}

// appEnvAllowExact / appEnvAllowPrefixes are the allow-list of server-process
// environment variables that may pass through to app-controlled code. Everything
// else (AWS/GCP/Azure credentials, tokens, or any other secret the operator
// happens to have in ShinyHub's own environment) is dropped. Operators whose
// apps need an additional inherited variable name it in SHINYHUB_APP_ENV_ALLOW
// (comma-separated) rather than exposing the whole environment; the intended
// mechanism for app-specific values remains per-app env vars and the manifest.
var appEnvAllowExact = map[string]struct{}{
	"PATH": {}, "HOME": {}, "USER": {}, "LOGNAME": {}, "SHELL": {}, "PWD": {},
	"LANG": {}, "LANGUAGE": {}, "TERM": {}, "TZ": {},
	"TMPDIR": {}, "TMP": {}, "TEMP": {},
	"SSL_CERT_FILE": {}, "SSL_CERT_DIR": {}, "CURL_CA_BUNDLE": {},
	"REQUESTS_CA_BUNDLE": {}, "NODE_EXTRA_CA_CERTS": {},
	"HTTP_PROXY": {}, "HTTPS_PROXY": {}, "NO_PROXY": {}, "ALL_PROXY": {},
	"http_proxy": {}, "https_proxy": {}, "no_proxy": {}, "all_proxy": {},
	"XDG_CACHE_HOME": {}, "XDG_DATA_HOME": {}, "XDG_CONFIG_HOME": {}, "XDG_RUNTIME_DIR": {},
	"UV_CACHE_DIR": {}, "UV_PYTHON_INSTALL_DIR": {}, "PIP_CACHE_DIR": {},
	// Build interpreter provisioning (uv's own knobs). Same class as the index
	// vars below: consumed only by uv when selecting/obtaining the Python that
	// builds and runs an app, never a control-plane secret. Allow-listing them
	// lets the `build:` config section (and an operator-set service env value)
	// steer uv's interpreter provisioning on a host whose egress cannot reach
	// GitHub's python-build-standalone releases. None carry credentials.
	"UV_PYTHON_PREFERENCE": {}, "UV_PYTHON": {}, "UV_PYTHON_INSTALL_MIRROR": {},
	// Package-index configuration (private registries). Same class as the
	// proxy and TLS-trust vars above: its sole purpose is to be consumed by
	// dependency resolution in builds, unlike the control-plane secrets this
	// allow-list blocks. Index credentials set here are server-wide and
	// necessarily visible to every build that uses them (builds execute
	// deployer-controlled code).
	"UV_DEFAULT_INDEX": {}, "UV_INDEX": {}, "UV_INDEX_URL": {}, "UV_EXTRA_INDEX_URL": {},
	"UV_INDEX_STRATEGY": {}, "UV_FIND_LINKS": {},
	"PIP_INDEX_URL": {}, "PIP_EXTRA_INDEX_URL": {},
	"R_LIBS": {}, "R_LIBS_USER": {}, "R_LIBS_SITE": {}, "RENV_PATHS_CACHE": {},
	"RENV_CONFIG_REPOS_OVERRIDE": {},
}

var appEnvAllowPrefixes = []string{"LC_"}

// isUvIndexCredential matches uv's per-named-index credential variables,
// UV_INDEX_{NAME}_USERNAME / UV_INDEX_{NAME}_PASSWORD, without admitting the
// whole UV_INDEX_ namespace: an unrelated server secret that merely shares
// the prefix (e.g. UV_INDEX_TOKEN) must stay blocked.
func isUvIndexCredential(name string) bool {
	rest, ok := strings.CutPrefix(name, "UV_INDEX_")
	if !ok || rest == "" {
		return false
	}
	return strings.HasSuffix(rest, "_USERNAME") || strings.HasSuffix(rest, "_PASSWORD")
}

// SanitizedEnv returns an allow-listed subset of the current process environment.
// It is the single source of truth for the env base of every app-controlled code
// path: app processes, dependency installation (uv/renv), and post-deploy hooks.
// Server secrets (SHINYHUB_AUTH_SECRET, the deploy token, OAuth/OIDC client
// secrets, and cloud credentials such as AWS_SECRET_ACCESS_KEY) must never reach
// code that a deployer can influence, so only known-safe variables pass through.
func SanitizedEnv() []string {
	extra := parseAppEnvAllow(os.Getenv("SHINYHUB_APP_ENV_ALLOW"))
	raw := os.Environ()
	filtered := make([]string, 0, len(raw))
	for _, e := range raw {
		name, _, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		if appEnvVarAllowed(name, extra) {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

// appEnvVarAllowed reports whether an environment variable name is safe to pass
// through to app-controlled code: on the exact allow-list, matching an allowed
// prefix, or explicitly permitted by the operator via SHINYHUB_APP_ENV_ALLOW.
func appEnvVarAllowed(name string, extra map[string]struct{}) bool {
	if _, ok := appEnvAllowExact[name]; ok {
		return true
	}
	if _, ok := extra[name]; ok {
		return true
	}
	for _, p := range appEnvAllowPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return isUvIndexCredential(name)
}

// parseAppEnvAllow parses the comma-separated SHINYHUB_APP_ENV_ALLOW operator
// extension into a set of exact variable names.
func parseAppEnvAllow(v string) map[string]struct{} {
	if v == "" {
		return nil
	}
	out := make(map[string]struct{})
	for _, name := range strings.Split(v, ",") {
		if name = strings.TrimSpace(name); name != "" {
			out[name] = struct{}{}
		}
	}
	return out
}

// filteredEnv is the package-internal alias for SanitizedEnv.
func filteredEnv() []string { return SanitizedEnv() }
