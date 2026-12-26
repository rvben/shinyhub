package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/safego"
	"github.com/rvben/shinyhub/internal/spanerr"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Config controls watchdog and hibernation behaviour. All fields have defaults
// applied in main.go from config.LifecycleConfig.
type Config struct {
	WatchInterval      time.Duration // loop tick period; default 15s
	RestartMaxAttempts int           // max consecutive crash restarts before degraded; default 5
	HibernateTimeout   time.Duration // global idle timeout; 0 = disabled globally
	// DefaultMaxSessionsPerReplica is the runtime-wide session cap fallback
	// applied on wake when an app has max_sessions_per_replica == 0.
	DefaultMaxSessionsPerReplica int
	// IdentityHeadersGlobal is the global auth.identity_headers enabled flag.
	// Used to resolve each app's effective identity-forwarding setting on wake.
	IdentityHeadersGlobal bool
	// Clustered must be true when the deployment uses a shared Postgres
	// database (isClustered). When true the watcher reaps stale
	// replica_sessions rows on every tick and uses the conservative fleet-idle
	// CAS for hibernation. When false (single-node SQLite) the reaper is
	// skipped entirely and single-node behaviour is byte-for-byte unchanged.
	Clustered bool
	// InstanceID is the per-instance identifier used to exclude this
	// instance's own replica_sessions rows from the fleet-idle check, so the
	// active's local idle predicate (BeginHibernate) and the fleet predicate
	// (AppFleetLoad) each cover a disjoint set of sessions.
	InstanceID string
	// MaxSuspended caps how many replicas may stay suspended (warm-wake) at once.
	// When the count exceeds it, the watcher evicts the oldest-suspended replicas
	// (stop them; they cold-boot on next wake). 0 disables the cap.
	MaxSuspended int
	// WakeHold is how long the proxy keeps a visitor's request open while the
	// app wakes. A wake request that finds the app busy, on its way to sleep for
	// example, keeps trying for at least that long.
	WakeHold time.Duration
	// DefaultWorkerIsolation is the fleet-level fallback isolation mode from
	// config.Runtime.DefaultWorkerIsolation, used to resolve each app's
	// effective isolation on wake when the per-app field is empty.
	DefaultWorkerIsolation string
}

// replicaKey uniquely identifies a single replica within a slug.
type replicaKey struct {
	slug  string
	index int
}

// pendingStopKind distinguishes why a replica was queued for a confirmed-stop
// retry, since different origins may need different bookkeeping once the
// retry succeeds. Only one origin exists today.
type pendingStopKind int

const (
	// pendingStopRecoveryUnready queues a replica that startup recovery
	// adopted but could not confirm-stop before it was about to be restarted
	// (an unconfirmed SIGTERM/SIGKILL, or a Wait that proved nothing). Once
	// the retry confirms the exit (or the incarnation is gone, itself proof
	// of exit), the row is marked crashed and its runtime identity cleared.
	pendingStopRecoveryUnready pendingStopKind = iota
	// pendingStopElasticHibernate queues an elastic worker slot that went
	// idle (hibernatePool's elastic branch) but whose stop or deployment
	// replica identity delete had not finished by the time the app's status
	// had to move to hibernated. Unlike pendingStopRecoveryUnready this never
	// writes a replica row (elastic workers have none): the retry only
	// re-attempts the unfinished half via TerminateConfirmed's building
	// blocks, keyed on the identity captured before the stop was first
	// attempted.
	pendingStopElasticHibernate
	// pendingStopElasticRecovery queues a native elastic worker identity that
	// startup recovery found recorded in deployment_replicas from before the
	// restart but could not confirm stopped. Unlike pendingStopRecoveryUnready
	// the worker was never adopted into the manager - it is a ledger row, not
	// a replica row - so the retry re-runs recovery's own PID/bundle-identity
	// checked signal path instead of StopReplicaIncarnation, and on success
	// deletes the deployment replica identity row rather than marking a
	// replica crashed.
	pendingStopElasticRecovery
)

// PendingStopEntry queues one replica whose confirmed stop could not be
// proven at the time it was requested. Every retry is bounded and continues
// the stop's escalation where the previous one left off; see
// processPendingStops for how retries share a tick.
//
// For Kind == pendingStopRecoveryUnready, the watcher retries
// StopReplicaIncarnationWithin against Incarnation each tick until the exit is
// confirmed, or the incarnation is gone (which is itself proof the process
// exited), and then durably records the outcome via
// MarkReplicaCrashedClearingIdentityIfCurrent, conditioned on the runtime
// identity the entry was queued with (replicaIdentity), so a fast restart
// that has since reused the row can never be mistaken for the placement this
// entry meant to stop.
//
// For Kind == pendingStopElasticHibernate, the watcher retries
// StopReplicaIncarnationWithin against Incarnation each tick until the exit is
// confirmed or the incarnation is gone, records that in Stopped, then (when
// Native) deletes the deployment replica identity row keyed by
// AppID/DeploymentID/Index/PID. Once Stopped is set the slot is free and may
// already hold a replacement, so an identity-only retry never signals it
// again. It never re-looks-up the worker via GetReplica: a confirmed stop
// removes the manager entry, so the identity fields captured at queue time
// are the only copy left.
//
// For Kind == pendingStopElasticRecovery, the watcher steps
// stepRecordedNativeStop against PID/DeploymentID each tick, re-running the
// same bundle-identity check recovery used before every signal it sends, and
// once confirmed (recorded in Stopped) deletes the deployment replica identity row
// keyed by AppID/DeploymentID/Index/PID. Like pendingStopElasticHibernate
// this never writes a replica row - the worker was never adopted into the
// manager.
type PendingStopEntry struct {
	Kind                 pendingStopKind
	Slug                 string
	Index                int
	AppID                int64
	PID                  int
	ProcessStartIdentity int64
	Incarnation          uint64
	Reason               string
	LogRunID             string
	DeploymentID         int64
	// Port, EndpointURL and WorkerID complete, with PID and DeploymentID,
	// the replica row identity a pendingStopRecoveryUnready entry was queued
	// for (see replicaIdentity). Container and remote runtimes persist pid 0
	// for every placement, so PID alone cannot tell a replacement apart.
	Port        int
	EndpointURL string
	WorkerID    string
	Native      bool
	// Stopped records that the exit was already confirmed, so a retry that
	// only has the identity row left to clear never signals the slot again.
	Stopped bool

	// lastAttempt is when processPendingStops last started a retry of this
	// entry. Retries run least recently attempted first, so entries a
	// spent tick budget skipped go first on the next tick.
	lastAttempt time.Time
	// nativeStop carries a pendingStopElasticRecovery entry's escalation
	// across ticks, so each bounded retry continues from the last signal
	// sent instead of restarting at SIGTERM.
	nativeStop nativeStopProgress
}

// replicaIdentity is the replica row identity a pendingStopRecoveryUnready
// entry may crash-mark once its stop is confirmed.
func (e PendingStopEntry) replicaIdentity() db.ReplicaRuntimeIdentity {
	return db.ReplicaRuntimeIdentity{
		PID: e.PID, Port: e.Port, EndpointURL: e.EndpointURL,
		WorkerID: e.WorkerID, DeploymentID: e.DeploymentID,
	}
}

// sameQueuedStop reports whether cur is still the queued entry e was copied
// from, so a write-back never lands on an entry that replaced it.
func (e PendingStopEntry) sameQueuedStop(cur PendingStopEntry) bool {
	return cur.Kind == e.Kind && cur.PID == e.PID && cur.Incarnation == e.Incarnation && cur.DeploymentID == e.DeploymentID
}

// pendingStopKey identifies one queued entry. Every kind but
// pendingStopElasticRecovery keys on the slot alone, so re-queueing a slot
// replaces its entry. A pendingStopElasticRecovery entry also carries its
// deployment generation: recovery can find unconfirmed worker identities at
// the same index in several elastic generations, and each one must keep its
// own retry until its row is deleted.
type pendingStopKey struct {
	slug         string
	index        int
	deploymentID int64
}

func (e PendingStopEntry) queueKey() pendingStopKey {
	k := pendingStopKey{slug: e.Slug, index: e.Index}
	if e.Kind == pendingStopElasticRecovery {
		k.deploymentID = e.DeploymentID
	}
	return k
}

// pendingLogFinish is one terminal log-run verdict waiting to be persisted.
type pendingLogFinish struct {
	slug       string
	index      int
	runID      string
	finishedAt time.Time
	oomKilled  bool
	exitCode   *int
	signal     string
	reason     string
}

// manager is the subset of *process.Manager used by the Watcher.
// The interface enables testing with fakes without starting real processes.
type manager interface {
	All() []*process.ProcessInfo
	Stop(slug string) error
	ReplicaDrainSnapshot(slug string, index int, budget time.Duration) (*process.ProcessInfo, uint64, bool)
	StopReplica(slug string, index int) error
	StopReplicaConfirmed(slug string, index int) error
	// Suspend freezes a slug's replicas, freeing host RAM, when the runtime
	// supports it. freed=true means the warmed memory was released and the
	// replicas are resumable; freed=false means the caller must Stop instead.
	Suspend(slug string) (bool, error)
	// LogTail returns the last n lines of a replica's log joined by newlines (or
	// "" if unreadable), used to capture a crash diagnostic.
	LogTail(slug string, index, n int) string
	// LastExit returns the most recent exit verdict for a replica (whether it
	// was OOM-killed and the limit in force), or ok=false when none is recorded.
	LastExit(slug string, index int) (process.ExitVerdict, bool)
	// TransportForWorker returns the HTTP transport for reaching a replica on
	// the given tier/worker (nil selects the default local transport). Used
	// when re-registering a still-live replica's proxy route after a revive.
	TransportForWorker(tier, nodeID string) http.RoundTripper
	// StopReplicaIncarnation makes a full confirmed stop against exactly the
	// incarnation gen identifies, never a replacement that has since taken
	// the slot. Used by an aborted wake to stop the replicas it started.
	StopReplicaIncarnation(slug string, index int, gen uint64) error
	// StopReplicaIncarnationWithin is StopReplicaIncarnation bounded by
	// budget: it sends at most the next signal the escalation is due for,
	// waits up to budget for proof of exit, and otherwise returns
	// ErrStopUnconfirmed so a later call can continue. Used by the
	// pending-stop retry loop so one stuck process cannot stall a tick.
	StopReplicaIncarnationWithin(slug string, index int, gen uint64, budget time.Duration) error
	// ReleaseStopPending removes a stopPending entry once its exit has been
	// durably recorded, clearing the fence that kept Start and the watchdog
	// away from the slot. Used by the pending-stop retry loop once its DB
	// write succeeds.
	ReleaseStopPending(slug string, index int, gen uint64)
	// AllForSlug returns every tracked replica for slug, nil for down slots.
	// Used by hibernatePool's elastic branch to enumerate the live worker
	// slots a hibernating elastic pool must stop.
	AllForSlug(slug string) []*process.ProcessInfo
	// RuntimeForTier returns the runtime backing a replica's tier, falling
	// back to the default tier. Used by hibernateElasticPool's no-terminator
	// fallback to classify a slot as native the same way TerminateConfirmed
	// does, when no ElasticSpawner is wired to ask directly.
	RuntimeForTier(tier string) process.Runtime
	// ReplicaIncarnation returns the current occupant's incarnation and PID
	// for slug/index, or ok=false when the slot is empty. Used by the wake
	// per-replica goroutine to capture enough identity, right after a replica
	// starts, to stop it with confirmed semantics if a later step in the same
	// wake attempt fails or panics.
	ReplicaIncarnation(slug string, index int) (gen uint64, pid int, ok bool)
	// ClaimStopPending marks a stopPending entry's fence as claimed by a retry
	// queue, keyed to the exact incarnation gen identifies; a mismatch is a
	// no-op returning false. Used by the pending-stop retry loop's callers so
	// the exit monitor leaves the fence for ReleaseStopPending instead of
	// clearing it once the process's exit is proven.
	ClaimStopPending(slug string, index int, gen uint64) bool
}

// proxyBackend is the subset of *proxy.Proxy used by the Watcher.
type proxyBackend interface {
	LastSeen(slug string) time.Time
	PoolIdle(slug string, quiet time.Duration) bool
	BeginHibernate(slug string, since time.Time) bool
	Deregister(slug string)
	DeregisterReplicaIfTarget(slug string, index int, expectURL string) bool
	SetPoolSize(slug string, size int)
	SetPoolCap(slug string, max int)
	// SetPoolAppID associates the numeric DB app ID with slug's pool so the
	// session reporter can key replica_sessions rows without a DB lookup.
	// A zero appID is ignored. Called alongside SetPoolSize wherever the app
	// object is available.
	SetPoolAppID(slug string, appID int64)
	// SetPoolIdentityHeaders sets the per-pool identity-forwarding flag.
	// Called alongside SetPoolSize and SetPoolCap wherever the app object is
	// available.
	SetPoolIdentityHeaders(slug string, enabled bool)
	// SetPoolMode configures the worker-isolation mode for slug's pool.
	// groupedSize and maxWorkers are used only when mode is grouped or
	// per_session; they are ignored for multiplex (pass zero). Creates the
	// pool (size 1) if absent, mirroring SetPoolCap.
	SetPoolMode(slug string, mode config.WorkerIsolationMode, groupedSize, maxWorkers int)
	SetPoolWarmSpares(slug string, warmSpares int)
	ReconcileElasticWarmSpares(slug string)
	// RegisterReplica installs the backend route for one replica slot. The
	// watcher uses it to restore routes for replicas that are still live in
	// the process manager when a crashed app is revived (terminalization
	// deregistered the whole pool).
	RegisterReplica(slug string, index int, targetURL string, base http.RoundTripper, deploymentID int64, expectedAppID ...int64) error
}

// MetricsRecorder records lifecycle business metrics. A nil recorder disables
// recording; the metrics package's *Registry satisfies it. Kept as an interface
// so this package does not import Prometheus.
type MetricsRecorder interface {
	RecordStateTransition(event string)
	RecordReplicaRestart()
}

// appStore is the subset of *db.Store used by the Watcher.
type appStore interface {
	GetAppBySlug(slug string) (*db.App, error)
	UpdateAppStatus(p db.UpdateAppStatusParams) error
	// MarkAppCrashed transitions an app to "crashed" and records why (reason: a
	// boot error plus the tail of the app log). Used when an app's replicas
	// cannot be brought up so the dashboard/proxy can show the reason + Restart.
	MarkAppCrashed(slug, reason string) error
	// LogAuditEvent records a system audit event (nil user). Used to write an
	// "app_crashed" row when the watcher gives up on a crash-looping app, so the
	// audit trail has a queryable record of why/when an app went down.
	LogAuditEvent(db.AuditEventParams)
	BeginWake(slug string) (bool, error)
	AbortWake(slug string) error
	FinishWake(slug string) (bool, error)
	ListDeployments(appID int64) ([]*db.Deployment, error)
	GetServingDeployment(appID int64) (*db.Deployment, error)
	UpsertReplica(p db.UpsertReplicaParams) error
	SetReplicaDesiredState(appID int64, idx int, state string) error
	RecordReplicaCrash(p db.UpsertReplicaParams) error
	// RecordReplicaCrashFromLost is the lost-overwriting variant used only for
	// the failure of a restart launched from a lost row; RecordReplicaCrash
	// leaves lost rows untouched.
	RecordReplicaCrashFromLost(p db.UpsertReplicaParams) error
	// MarkReplicaCrashedClearingIdentityIfCurrent atomically marks a
	// replica crashed and clears its runtime identity, conditioned on the row
	// still carrying expect. Used by the pending-stop retry loop once a
	// queued unconfirmed stop is finally confirmed (or proven gone).
	MarkReplicaCrashedClearingIdentityIfCurrent(p db.UpsertReplicaParams, expect db.ReplicaRuntimeIdentity) (bool, error)
	// FinishAppLogRunWithExit closes an app log run with its terminal exit
	// verdict. Used by the pending-stop retry loop to close the log run of a
	// replica whose stop it just confirmed.
	FinishAppLogRunWithExit(runID, status string, finishedAt time.Time, oomKilled bool, exitCode *int, signal, reason string) error
	// DeleteDeploymentReplicaIdentity removes a confirmed-stopped native
	// elastic worker's deployment replica row, conditioned on app/deployment/
	// index/pid so a row already reused by a later worker is left alone. A
	// no-op (nil error) when no row matches. Used by the elastic-hibernate
	// pending-stop retry once TerminateConfirmed's own attempt did not clear
	// it inline.
	DeleteDeploymentReplicaIdentity(appID, deploymentID int64, index, pid int) error
	// GetDeploymentByID loads a deployment's bundle directory so a
	// pendingStopElasticRecovery retry can re-validate a recorded native
	// process's identity exactly as startup recovery did, before signalling
	// it again.
	GetDeploymentByID(id int64) (*db.Deployment, error)
	ListReconcilableApps() ([]*db.App, error)
	// ListCrashedAppsWithLostReplicas returns crashed apps that still have at
	// least one lost replica - apps terminalized by budget spent against a dead
	// worker rather than an app fault. The watcher revives exactly this set.
	ListCrashedAppsWithLostReplicas() ([]*db.App, error)
	// ReviveCrashedApp CAS-transitions a crashed app back to degraded so the
	// reconciler can heal it; reports false when the app is no longer crashed.
	ReviveCrashedApp(slug string) (bool, error)
	ListWakingApps() ([]*db.App, error)
	ListReplicas(appID int64) ([]*db.Replica, error)
	// ListReplicasForApps is the batch form of ListReplicas: it returns every
	// replica for the given app IDs in one query, grouped by app ID. The
	// watchdog tick uses this (instead of one ListReplicas call per app) so a
	// fleet of N apps costs O(1) replica reads per reconcile phase, not O(N).
	ListReplicasForApps(appIDs []int64) (map[int64][]*db.Replica, error)
	// ReapStaleReplicaSessions removes replica_sessions rows whose updated_at
	// is older than staleWindowSec seconds ago on the database clock. Called on
	// every watcher tick (owner-gated) so rows from crashed or restarted
	// instances are pruned promptly.
	ReapStaleReplicaSessions(staleWindowSec int64) error
	// HibernateApp atomically transitions a running app to "hibernated". Used
	// by the clustered hibernation path: the CAS is issued before stopping
	// replicas so any concurrent wake hits the hibernated->waking transition
	// rather than finding the app still "running" but pool-less.
	HibernateApp(slug string) (bool, error)
	AbortHibernate(appID int64) (bool, error)
	RecordInterruptedSleep(slot *db.Replica, target int, exited bool) error
	// AppFleetLoad returns the per-replica active session counts and the
	// number of seconds since the most recent fleet activity (idleSinceSec),
	// both measured on the database clock. Used by the clustered hibernation
	// path to confirm that no other instance is currently serving traffic.
	AppFleetLoad(appID int64, staleWindowSec int64, excludeInstanceID string) (active []int64, idleSinceSec int64, err error)
	// A heartbeat with no observed request contributes no timestamp.
	AppFleetLastActivity(appID int64, staleWindowSec int64, excludeInstanceID string) (*int64, error)
	// ListSuspendedReplicas returns all suspended replicas oldest-first, joined to
	// the app slug. The warm-wake GC evicts the oldest over the configured cap.
	ListSuspendedReplicas() ([]db.SuspendedReplica, error)
	EvictSuspendedReplica(slot *db.Replica) error
	// ListHibernatedApps returns apps whose status is 'hibernated'. The startup
	// warm-restore pass re-boots and re-freezes exactly this set.
	ListHibernatedApps() ([]*db.App, error)
	// ScheduleActivationInFlight reports whether durable activation work owns
	// serving runtime or routing state for the app. Callers hold the shared app
	// lifecycle lease before consulting it, closing check-then-act races.
	ScheduleActivationInFlight(appID int64) (bool, error)
	ServingStartQuarantined(appID int64) (bool, error)
}

// elasticTerminator is the subset of *lifecycle.ElasticSpawner used by the
// Watcher to stop elastic worker slots on hibernate. A separate interface
// (rather than folding TerminateConfirmed into manager) because it is
// implemented by ElasticSpawner, not *process.Manager: the confirmed stop is
// only half of what hibernation needs done per slot (identity cleanup and
// proxy deregistration are the other half), and ElasticSpawner already owns
// all three.
type elasticTerminator interface {
	TerminateConfirmed(slug string, slotID int) ElasticTerminateResult
}

// Compile-time interface satisfaction checks.
var _ manager = (*process.Manager)(nil)
var _ proxyBackend = (*proxy.Proxy)(nil)

// drainingGenerationReporter is implemented by a proxy that tracks drain-first
// generations. It stays outside proxyBackend so a proxy without generations
// satisfies the Watcher unchanged.
type drainingGenerationReporter interface {
	HasDrainingGeneration(slug string) bool
}

// hasDrainingGeneration reports whether an older generation of slug still owns
// open sessions. A proxy that does not track generations has none.
func (w *Watcher) hasDrainingGeneration(slug string) bool {
	p, ok := w.prx.(drainingGenerationReporter)
	return ok && p.HasDrainingGeneration(slug)
}

var _ appStore = (*db.Store)(nil)
var _ elasticTerminator = (*ElasticSpawner)(nil)

// Watcher owns crash-restart and idle-hibernation policy. It runs a background
// loop that inspects process state on each tick and takes corrective action.
type Watcher struct {
	cfg    Config
	mgr    manager
	prx    proxyBackend
	store  appStore
	deploy func(ctx context.Context, slug, bundleDir string, index int) (*deploy.Result, error)

	// tierHealthy reports whether a healthy worker exists for a tier. It gates
	// re-placement of lost replicas: nil disables lost-replica healing entirely;
	// a false result keeps a no-worker replica lost at zero cost. Set once via
	// EnableLostReplicaHealing before Start, then only read.
	tierHealthy func(tier string) bool

	// metrics records lifecycle business metrics. nil disables recording. Set
	// once via SetMetrics before Start, then only read.
	metrics MetricsRecorder

	// tracer emits spans for background operations (wake/restart/hibernate).
	// nil disables tracing. Set once via SetTracer before Start, then only read.
	tracer trace.Tracer

	// isOwner reports whether this instance currently holds the control-plane
	// lease. Set once via SetIsOwner before Start; read on every wake trigger.
	// When nil (tests or unconfigured setups) the instance is treated as owner
	// so single-node behaviour is byte-for-byte unchanged.
	isOwner func() bool

	// operationInFlight reports app lifecycle mutations that own the same
	// per-slug lock as deploy/scale/activation. The watcher must not race those
	// operations with restart, hibernate, wake, or warm-cap maintenance.
	operationInFlight func(slug string) bool
	// tryAppOperation atomically acquires the API's per-slug lifecycle mutex.
	// The predicate above is only a cheap skip hint; mutations use this lease for
	// correctness so a check-then-act race cannot overlap activation/deploy.
	tryAppOperation func(slug string) (release func(), ok bool)

	mu        sync.Mutex
	stopping  bool                     // set when Start's ctx is cancelled; rejects new wakes
	attempts  map[replicaKey]int       // consecutive failed restart attempts (boot failures) per replica
	nextRetry map[replicaKey]time.Time // earliest time to retry a crashed replica
	// crashCount/lastCrash detect a RUNTIME crash loop: a replica that boots fine
	// (so `attempts` keeps resetting) but keeps exiting shortly after. crashCount
	// counts crashes within crashLoopWindow of each other; once it exceeds the
	// restart budget the app is marked crashed. A gap longer than the window
	// starts a fresh incident, so an occasional crash never accumulates.
	crashCount map[replicaKey]int
	lastCrash  map[replicaKey]time.Time
	// lostForgiven marks slots whose current loss episode has already had its
	// restart budget forgiven, so forgiveness happens once per loss event
	// rather than once per drive. Without it, a lost slot whose failed
	// re-placement cannot persist its crash (the lost-to-crashed write errors)
	// stays lost and would be re-forgiven every tick, erasing the backoff and
	// budget recorded one line below the failure for as long as writes fail.
	// The flag is cleared whenever the slot is driven as non-lost or heals,
	// so the next worker death forgives again.
	lostForgiven map[replicaKey]bool
	// seenExitSequence prevents a crashed manager entry from being counted again
	// on every watchdog tick while its restart is still inside backoff.
	seenExitSequence map[replicaKey]int
	// pendingStops holds replicas whose confirmed stop could not be proven
	// when it was requested (currently: recovery adopting a not-yet-healthy
	// process it then failed to confirm-stop). Each tick retries the stop
	// against the exact incarnation queued; see processPendingStops. Entries
	// fence both the crash dispatch loop and reconcileReplicas so nothing
	// else drives the slot while a retry might still be racing the old
	// process. Guarded by mu like the other per-replica maps above.
	pendingStops map[pendingStopKey]PendingStopEntry
	// pendingStopRetry and pendingStopTick override the default per-entry
	// and per-tick pending-stop budgets when positive. Tests only.
	pendingStopRetry time.Duration
	pendingStopTick  time.Duration
	// pendingLogFinishes holds terminal log-run verdicts whose write failed
	// after their stop was already confirmed and recorded, keyed by run ID.
	// Each tick retries them; unlike pendingStops they fence nothing, since
	// the process is provably gone and only the run history is behind.
	// Guarded by mu.
	pendingLogFinishes map[string]pendingLogFinish
	// driving tracks slugs currently being driven by driveWakingApp so a
	// concurrent trigger (e.g. inline from the miss path and from the reconciler)
	// does not spawn two parallel deploys for the same wake. The guard is
	// in-memory only; it prevents the double-drive within one process while
	// BeginWake's DB CAS prevents it across processes.
	driving map[string]bool

	// expandingWarm tracks slugs for which a burst-triggered warm expansion is
	// already in flight. When a pool-degraded reject fires WakeTrigger concurrently
	// from many goroutines, only the first wins the guard; the rest return
	// immediately without issuing store reads or calling warmExpand again.
	expandingWarm map[string]bool

	// wakeWaiting holds, for each slug whose wake request found the app's lock
	// taken, how long to keep trying for it. Every further request moves the time
	// and leaves the waiting to the first. Guarded by mu.
	wakeWaiting map[string]time.Time
	// wakeLeaseWait is how long a wake request keeps trying for the app's lock.
	wakeLeaseWait time.Duration

	// wakeWG tracks in-flight driveWakingApp goroutines so shutdown can wait
	// for them to persist replica/PID rows before the store is closed.
	wakeWG sync.WaitGroup

	// warmShrink and warmExpand are the pre-warming executors injected via
	// SetWarmOps. When warmShrink is non-nil and an app has MinWarmReplicas > 0,
	// the idle path calls warmShrink instead of fully hibernating the app.
	// The watcher holds the app lease for shrink. Expand acquires its own.
	// nil leaves pre-warming disabled: apps hibernate fully regardless of their
	// configured floor (safe degradation for unconfigured setups).
	warmShrink         func(slug string, floor int) (bool, error)
	warmExpand         func(slug string) (bool, error)
	reconcileWarmFloor func(*db.App, []*db.Replica, int) error

	// Only the serial watcher tick uses these local idle cutoffs. The
	// database stores whole seconds, which cannot order nearby requests.
	warmSince map[int64]time.Time

	// resume restores a suspended replica via deploy.ResumeReplica. nil disables
	// the warm-wake path: every wake cold-boots (safe default for unconfigured
	// setups). Set once at startup via SetResume before Start.
	resume func(ctx context.Context, slug, bundleDir string, index int) (*deploy.Result, error)
	// acquireConsumerBootGate serializes fresh consumer startup with serving-data
	// publishers. nil is safe when no jobs manager is configured.
	acquireConsumerBootGate func(appID int64) (func(), error)

	// elasticTerm stops elastic worker slots with a confirmed exit on
	// hibernate. nil leaves an elastic app's hibernatePool branch unable to
	// stop anything (every live slot is queued for retry instead of being
	// terminated inline); production always wires it via
	// SetElasticTerminator. Set once at startup before Start.
	elasticTerm elasticTerminator

	// testPanicAfterWakeStart, when set, is called with a started replica's
	// index from inside the wake per-replica goroutine, after the replica's
	// incarnation is captured but before it is persisted. Test-only hook for
	// exercising the wake panic-recovery path without a runtime that actually
	// crashes mid-launch.
	testPanicAfterWakeStart func(idx int)
}

// wakeDrainTimeout bounds how long Start waits for outstanding wake
// goroutines after its context is cancelled, so a slow app launch cannot
// hang process shutdown indefinitely.
const wakeDrainTimeout = 15 * time.Second

// New constructs a Watcher. deployFn encapsulates deploy.RunReplica with the
// shared Manager and Proxy so wake/restart paths can persist the resulting PID
// and port on a per-replica basis. Its ctx carries the lifecycle span
// (lifecycle.wake or lifecycle.restart) the boot runs under. Startup restores
// also carry owner cancellation; ordinary request wakes use an independent
// context so a visitor disconnect cannot interrupt the shared boot.
func New(cfg Config, mgr *process.Manager, prx *proxy.Proxy, st *db.Store,
	deployFn func(ctx context.Context, slug, bundleDir string, index int) (*deploy.Result, error)) *Watcher {
	return &Watcher{
		cfg:              cfg,
		mgr:              mgr,
		prx:              prx,
		store:            st,
		deploy:           deployFn,
		attempts:         make(map[replicaKey]int),
		nextRetry:        make(map[replicaKey]time.Time),
		crashCount:       make(map[replicaKey]int),
		lastCrash:        make(map[replicaKey]time.Time),
		lostForgiven:     make(map[replicaKey]bool),
		seenExitSequence: make(map[replicaKey]int),
		driving:          make(map[string]bool),
		expandingWarm:    make(map[string]bool),
		wakeWaiting:      make(map[string]time.Time),
		wakeLeaseWait:    max(minWakeLeaseWait, cfg.WakeHold),
		pendingStops:     make(map[pendingStopKey]PendingStopEntry),
	}
}

// AlwaysOwner is the ownership predicate of a watcher in a process that never
// contends for the control-plane lease.
func AlwaysOwner() bool { return true }

// NoAppOperationLock is the per-app lifecycle lock of a watcher with no other
// lifecycle actor in its process: every acquisition succeeds.
func NoAppOperationLock(string) (release func(), ok bool) { return func() {}, true }

// NewStandalone constructs a Watcher that is permanently the control-plane
// owner and shares its per-app lifecycle lock with nobody. It is for a single
// process with no elector and no API server, which is every test watcher; the
// server boot path uses New and wires SetIsOwner and SetTryAppOperation.
func NewStandalone(cfg Config, mgr *process.Manager, prx *proxy.Proxy, st *db.Store,
	deployFn func(ctx context.Context, slug, bundleDir string, index int) (*deploy.Result, error)) *Watcher {
	w := New(cfg, mgr, prx, st, deployFn)
	w.SetIsOwner(AlwaysOwner)
	w.SetTryAppOperation(NoAppOperationLock)
	return w
}

// SetIsOwner wires the predicate that reports whether this instance currently
// holds the control-plane lease. Call once at startup before any traffic
// arrives. Until it is set the watcher behaves as a standby and drives no app
// processes.
func (w *Watcher) SetIsOwner(fn func() bool) {
	w.isOwner = fn
}

// owner reports whether this instance may drive app processes: it holds the
// control-plane lease and has the app-operation lock that excludes a
// concurrent deploy. A watcher missing either wiring reads as "not owner", so
// work that never takes a per-app lease stays idle too.
func (w *Watcher) owner() bool {
	return w.isOwner != nil && w.tryAppOperation != nil && w.isOwner()
}

// SetOperationInFlight wires the app lifecycle exclusion predicate. It is set
// once during startup before the watcher begins running.
func (w *Watcher) SetOperationInFlight(fn func(slug string) bool) {
	w.operationInFlight = fn
}

// SetTryAppOperation wires the shared per-app lifecycle mutex. It is set once
// at startup before background work begins. Until it is set no acquisition
// succeeds, so the watcher changes no app.
func (w *Watcher) SetTryAppOperation(fn func(slug string) (release func(), ok bool)) {
	w.tryAppOperation = fn
}

func (w *Watcher) tryAppLease(slug string) (func(), bool) {
	if w.tryAppOperation == nil {
		return func() {}, false
	}
	return w.tryAppOperation(slug)
}

func (w *Watcher) appOperationInFlight(slug string) bool {
	return w.operationInFlight != nil && w.operationInFlight(slug)
}

func (w *Watcher) activationOwnsRuntime(app *db.App, operation string) bool {
	owned, err := w.store.ScheduleActivationInFlight(app.ID)
	if err != nil {
		// Runtime mutation without a trustworthy fence is unsafe. Fail closed and
		// let the next watcher tick retry after the store recovers.
		slog.Warn("watcher: activation fence unavailable", "slug", app.Slug, "operation", operation, "err", err)
		return true
	}
	return owned
}

// Start launches the background watchdog/hibernation loop. Blocks until ctx is
// cancelled. Safe to call multiple times across ownership spans: resets the
// stopping flag so wakes are admitted again after a previous span drained.
// The wake trigger is wired in main.go at startup on every instance (not inside
// Start) so a standby instance can issue the BeginWake CAS on a miss even when
// it is not the active owner.
func (w *Watcher) Start(ctx context.Context) {
	w.mu.Lock()
	w.stopping = false
	w.mu.Unlock()
	ticker := time.NewTicker(w.cfg.WatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// A successor can park the same app while this watcher is idle.
			w.warmSince = nil
			w.drainWakes()
			return
		case <-ticker.C:
			// Guard the tick: a panic anywhere in reconcile/crash/hibernation must
			// not crash the whole process (it would take down every app's proxy
			// and self-healing). The next tick retries.
			runGuarded("watchdog", w.runOnce)
		}
	}
}

func warnApp(message, slug string, err error) {
	slog.Warn(message, "slug", slug, "err", err)
}

// runGuarded runs fn, recovering and logging any panic so a bug in one
// background loop iteration cannot crash the whole process and take down every
// app's routing and self-healing. The caller's loop continues on the next tick.
// A watchdog restart reaches Manager.Start's launch-to-publish window, so a
// safego.Fatal panic from there is re-panicked instead of absorbed: swallowing
// it would leave a launched process with no entry tracking it.
func runGuarded(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			safego.RepanicFatal(r)
			slog.Error("lifecycle: recovered panic in background loop",
				"loop", name, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	fn()
}

// drainWakes stops admitting new wakes and waits (bounded) for in-flight
// ones to finish so their replica rows are persisted before shutdown
// closes the store.
func (w *Watcher) drainWakes() {
	w.mu.Lock()
	w.stopping = true
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		w.wakeWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wakeDrainTimeout):
		slog.Warn("watcher: shutdown timeout; abandoning in-flight wakes")
	}
}

// RunOnce exposes a single watchdog/hibernation tick for testing.
func (w *Watcher) RunOnce() { w.runOnce() }

// EnableLostReplicaHealing turns on re-placement of lost replicas, gating it on
// the supplied predicate: a lost replica is re-placed only when its tier has a
// healthy worker. Called once at startup before Start; leaving it unset keeps
// lost replicas untouched (crash recovery is unaffected).
func (w *Watcher) EnableLostReplicaHealing(tierHealthy func(tier string) bool) {
	w.tierHealthy = tierHealthy
}

// SetMetrics wires a recorder for lifecycle business metrics. Called once at
// startup before Start; leaving it unset disables recording. The nil-safe
// recordTransition/recordRestart helpers gate every call site.
func (w *Watcher) SetMetrics(m MetricsRecorder) {
	w.metrics = m
}

func (w *Watcher) recordTransition(event string) {
	if w.metrics != nil {
		w.metrics.RecordStateTransition(event)
	}
}

func (w *Watcher) recordRestart() {
	if w.metrics != nil {
		w.metrics.RecordReplicaRestart()
	}
}

// SetTracer wires a tracer for lifecycle background-operation spans. Called once
// at startup before Start; leaving it unset disables tracing. The nil-safe
// traceOp helper gates every call site.
func (w *Watcher) SetTracer(t trace.Tracer) {
	w.tracer = t
}

// SetWarmOps runs shrink under the watcher's app lease. The callback must
// not reacquire that lease. Expand owns its lease because traffic can
// trigger it independently. A nil shrink disables the warm floor.
// Call once at startup before Start.
func (w *Watcher) SetWarmOps(shrink func(slug string, floor int) (bool, error), expand func(slug string) (bool, error)) {
	w.warmShrink = shrink
	w.warmExpand = expand
}

// SetWarmFloorReconciler wires the idle counterpart to traffic-driven expansion.
// The callback owns its app lease and must recheck the supplied snapshot.
func (w *Watcher) SetWarmFloorReconciler(fn func(*db.App, []*db.Replica, int) error) {
	w.reconcileWarmFloor = fn
}

// SetResume wires the warm-wake executor (deploy.ResumeReplica). nil leaves the
// warm-wake path disabled: every wake cold-boots. Call once at startup before Start.
func (w *Watcher) SetResume(fn func(ctx context.Context, slug, bundleDir string, index int) (*deploy.Result, error)) {
	w.resume = fn
}

// SetConsumerBootGate wires the jobs manager's app-level publication fence.
func (w *Watcher) SetConsumerBootGate(fn func(appID int64) (func(), error)) {
	w.acquireConsumerBootGate = fn
}

func (w *Watcher) consumerBootGate(appID int64) (func(), error) {
	if w.acquireConsumerBootGate == nil {
		return func() {}, nil
	}
	return w.acquireConsumerBootGate(appID)
}

// SetElasticTerminator wires the confirmed-stop executor for elastic worker
// slots (*lifecycle.ElasticSpawner). Call once at startup before Start;
// leaving it unset means an idle elastic app's live slots are queued for
// retry without an inline stop attempt (they are still eventually stopped,
// once wired, or reaped by the next process restart's recovery pass).
func (w *Watcher) SetElasticTerminator(t elasticTerminator) {
	w.elasticTerm = t
}

// QueuePendingStop registers a replica whose confirmed stop could not be
// proven, so the watchdog keeps retrying it instead of driving a slot
// that may still be occupied by the process the caller meant to stop. Safe
// to call before Start: recovery calls it during startup, before the
// watchdog loop begins, and the queue is drained by the first tick.
func (w *Watcher) QueuePendingStop(e PendingStopEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingStops == nil {
		w.pendingStops = make(map[pendingStopKey]PendingStopEntry)
	}
	w.pendingStops[e.queueKey()] = e
}

// isPendingStop reports whether any entry for a replica slot is currently
// queued for a confirmed-stop retry. Callers use it to fence the slot away
// from every other path that would otherwise drive or crash-record it. The
// queue holds only stops that could not be confirmed, so the scan stays small.
func (w *Watcher) isPendingStop(key replicaKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k := range w.pendingStops {
		if k.slug == key.slug && k.index == key.index {
			return true
		}
	}
	return false
}

// Pending-stop retries are bounded so a process that ignores its signals, or
// a runtime call that hangs, delays the watchdog tick by seconds rather than
// by a full stop grace per queued entry.
const (
	// defaultPendingStopRetryBudget bounds one entry's retry: the next due
	// signal plus the wait for proof of exit.
	defaultPendingStopRetryBudget = 2 * time.Second
	// defaultPendingStopTickBudget bounds the retries one tick starts. The
	// first entry always runs, so a single entry still makes progress.
	defaultPendingStopTickBudget = 5 * time.Second
)

func (w *Watcher) pendingStopRetryBudget() time.Duration {
	if w.pendingStopRetry > 0 {
		return w.pendingStopRetry
	}
	return defaultPendingStopRetryBudget
}

func (w *Watcher) pendingStopTickBudget() time.Duration {
	if w.pendingStopTick > 0 {
		return w.pendingStopTick
	}
	return defaultPendingStopTickBudget
}

// processPendingStops retries queued unconfirmed stops, at most once per tick
// each, least recently attempted first, and starts no further retry once the
// tick budget is spent. Each retry is itself bounded and resumes its
// escalation where the previous one left off, so an entry skipped this tick
// loses nothing but time and is first in line on the next. Run at the start
// of runOnce, before the manager snapshot is taken, so an entry confirmed
// this tick never appears in that snapshot as StatusCrashed and never needs
// the runOnce/reconcileReplicas fencing at all.
func (w *Watcher) processPendingStops() {
	// Log-run verdicts queued by an earlier tick go first, so one this tick's
	// stops fail to write waits a full tick rather than retrying at once.
	w.retryPendingLogFinishes()

	w.mu.Lock()
	entries := make([]PendingStopEntry, 0, len(w.pendingStops))
	for _, e := range w.pendingStops {
		entries = append(entries, e)
	}
	w.mu.Unlock()

	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if !a.lastAttempt.Equal(b.lastAttempt) {
			return a.lastAttempt.Before(b.lastAttempt)
		}
		if a.Slug != b.Slug {
			return a.Slug < b.Slug
		}
		if a.Index != b.Index {
			return a.Index < b.Index
		}
		return a.DeploymentID < b.DeploymentID
	})

	start := time.Now()
	budget := w.pendingStopTickBudget()
	for i, e := range entries {
		if i > 0 && time.Since(start) >= budget {
			slog.Warn("watcher: pending-stop tick budget spent; deferring remaining retries", "deferred", len(entries)-i)
			return
		}
		e.lastAttempt = time.Now()
		w.mu.Lock()
		if cur, ok := w.pendingStops[e.queueKey()]; ok && e.sameQueuedStop(cur) {
			cur.lastAttempt = e.lastAttempt
			w.pendingStops[e.queueKey()] = cur
		}
		w.mu.Unlock()
		w.retryPendingStop(e)
	}
}

// finishLogRun writes a confirmed exit's terminal verdict to its log run,
// queuing it for retry on a transient failure. A run that no longer exists
// (ErrNotFound) has nothing left to close.
func (w *Watcher) finishLogRun(f pendingLogFinish) {
	err := w.store.FinishAppLogRunWithExit(f.runID, "crashed", f.finishedAt, f.oomKilled, f.exitCode, f.signal, f.reason)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil || errors.Is(err, db.ErrNotFound) {
		delete(w.pendingLogFinishes, f.runID)
		return
	}
	slog.Warn("watcher: close pending-stop log run failed; will retry", "slug", f.slug, "index", f.index, "run_id", f.runID, "err", err)
	if w.pendingLogFinishes == nil {
		w.pendingLogFinishes = make(map[string]pendingLogFinish)
	}
	w.pendingLogFinishes[f.runID] = f
}

// retryPendingLogFinishes makes one write attempt for every queued log-run
// verdict.
func (w *Watcher) retryPendingLogFinishes() {
	w.mu.Lock()
	queued := make([]pendingLogFinish, 0, len(w.pendingLogFinishes))
	for _, f := range w.pendingLogFinishes {
		queued = append(queued, f)
	}
	w.mu.Unlock()
	for _, f := range queued {
		w.finishLogRun(f)
	}
}

// retryPendingStop makes one confirmed-stop attempt for a queued entry,
// dispatching on Kind since the two origins need different follow-up work
// once the stop is confirmed.
func (w *Watcher) retryPendingStop(e PendingStopEntry) {
	switch e.Kind {
	case pendingStopElasticHibernate:
		w.retryElasticHibernateStop(e)
	case pendingStopElasticRecovery:
		w.retryElasticRecoveryStop(e)
	default:
		w.retryRecoveryUnreadyStop(e)
	}
}

// retryElasticHibernateStop retries the unfinished half of an elastic worker
// slot's hibernate teardown: a stop that had not yet been confirmed, or (for
// a native worker) a deployment replica identity delete that had not yet
// succeeded. It never re-looks-up the worker via GetReplica - once the stop
// is confirmed the manager entry is gone, so the identity captured when the
// entry was queued is the only copy left. The entry is dequeued only once
// both halves are done.
func (w *Watcher) retryElasticHibernateStop(e PendingStopEntry) {
	key := e.queueKey()

	if !e.Stopped {
		switch err := w.mgr.StopReplicaIncarnationWithin(e.Slug, e.Index, e.Incarnation, w.pendingStopRetryBudget()); {
		case err == nil, errors.Is(err, process.ErrIncarnationGone), errors.Is(err, process.ErrReplicaNotFound):
			// Confirmed, or that incarnation already left the slot, which is
			// itself proof it exited.
		default:
			slog.Warn("watcher: elastic-hibernate pending stop still unconfirmed", "slug", e.Slug, "index", e.Index, "err", err)
			return // retry next tick
		}
		// The slot is free from here on and may be reused before the identity
		// half finishes, so a later retry must never signal it again.
		e.Stopped = true
		w.mu.Lock()
		if cur, ok := w.pendingStops[key]; ok && e.sameQueuedStop(cur) {
			cur.Stopped = true
			w.pendingStops[key] = cur
		}
		w.mu.Unlock()
	}

	if e.Native {
		if derr := w.store.DeleteDeploymentReplicaIdentity(e.AppID, e.DeploymentID, e.Index, e.PID); derr != nil {
			slog.Warn("watcher: elastic-hibernate pending identity delete failed", "slug", e.Slug, "index", e.Index, "err", derr)
			return // stop confirmed, but identity row not yet cleared: retry next tick
		}
	}

	w.mu.Lock()
	delete(w.pendingStops, key)
	w.mu.Unlock()
}

// retryElasticRecoveryStop retries a pendingStopElasticRecovery entry: a
// native elastic worker identity that startup recovery found recorded in
// deployment_replicas but could not confirm stopped. Unlike a
// pendingStopElasticHibernate entry, this worker was never adopted into the
// manager - elastic identities recovery reconciles are ledger rows, not
// replica rows - so the retry re-runs recovery's own PID/bundle-identity
// checked signal path rather than going through the manager at all. Each
// retry advances that path by one bounded step (stepRecordedNativeStop),
// carrying the escalation on the entry, so a worker that ignores SIGTERM is
// escalated to SIGKILL across ticks without ever blocking one for the full
// grace. Once the stop is confirmed, the identity row is deleted and the
// entry dequeued.
func (w *Watcher) retryElasticRecoveryStop(e PendingStopEntry) {
	key := e.queueKey()
	if !e.Stopped {
		deploymentID := e.DeploymentID
		pid := e.PID
		app := &db.App{Slug: e.Slug}
		progress := e.nativeStop
		result := stepRecordedNativeStop(w.store, app, &pid, "native", &deploymentID, &progress, w.pendingStopRetryBudget(), e.ProcessStartIdentity)
		w.mu.Lock()
		if cur, ok := w.pendingStops[key]; ok && e.sameQueuedStop(cur) {
			cur.nativeStop = progress
			cur.Stopped = result == nativeStopConfirmed
			w.pendingStops[key] = cur
		}
		w.mu.Unlock()
		if result != nativeStopConfirmed {
			return // retry next tick
		}
	}
	if derr := w.store.DeleteDeploymentReplicaIdentity(e.AppID, e.DeploymentID, e.Index, e.PID); derr != nil {
		slog.Warn("watcher: elastic-recovery pending identity delete failed", "slug", e.Slug, "index", e.Index, "err", derr)
		return // stop confirmed, but identity row not yet cleared: retry next tick
	}
	w.mu.Lock()
	delete(w.pendingStops, key)
	w.mu.Unlock()
}

// retryRecoveryUnreadyStop makes one confirmed-stop attempt for a
// pendingStopRecoveryUnready entry. A confirmed exit (nil error) or
// ErrIncarnationGone (itself proof the process is gone - see
// StopReplicaIncarnation) is recorded via
// MarkReplicaCrashedClearingIdentityIfCurrent, conditioned on the replica
// identity the entry was queued with, and the manager's stopPending fence is
// then released. Any other error (still unconfirmed) leaves the entry queued
// for the next tick.
//
// The exit monitor's verdict (LastExit) is used only when it carries the run
// ID the entry was queued with. LastExit is keyed by replica index, and the
// monitor records a verdict for a crash but never for a requested stop, so
// after this stop it can still hold the verdict of an earlier crashed run on
// the same index. Any other verdict describes a different process; the write
// then keeps the queued reason and leaves the exit facts unobserved.
func (w *Watcher) retryRecoveryUnreadyStop(e PendingStopEntry) {
	key := e.queueKey()
	err := w.mgr.StopReplicaIncarnationWithin(e.Slug, e.Index, e.Incarnation, w.pendingStopRetryBudget())
	if err != nil && !errors.Is(err, process.ErrIncarnationGone) {
		// Still unconfirmed (another sigterm failed, or the grace window
		// elapsed without proof). Retry on the next tick.
		return
	}

	reason := e.Reason
	runID := e.LogRunID
	observedAt := time.Now().UTC()
	var exitCode *int
	var signal string
	var oomKilled bool
	if err == nil {
		// A confirmed exit: prefer the exit monitor's own verdict for the
		// stopped run, computed from the runtime's Wait result, over the
		// reason recorded at queue time.
		if v, ok := w.mgr.LastExit(e.Slug, e.Index); ok && e.LogRunID != "" && v.RunID == e.LogRunID {
			exitCode, signal = v.ExitCode, v.Signal
			oomKilled = v.OOMKilled
			if !v.At.IsZero() {
				observedAt = v.At
			}
			if v.Reason != "" {
				reason = v.Reason
			}
		}
	}

	wrote, werr := w.store.MarkReplicaCrashedClearingIdentityIfCurrent(db.UpsertReplicaParams{
		AppID: e.AppID, Index: e.Index, Reason: reason,
		ExitCode: exitCode, Signal: signal, ExitObservedAt: observedAt,
		ExitOOMKilled: oomKilled, ExitRunID: runID,
	}, e.replicaIdentity())
	if werr != nil {
		slog.Warn("watcher: persist pending-stop outcome failed", "slug", e.Slug, "index", e.Index, "err", werr)
		return // retry next tick; the manager entry stays fenced either way
	}

	// Release the manager's fence and drop the queue entry regardless of
	// wrote: false means the row already moved on (an identity mismatch), which is
	// just as much a reason to stop retrying as a successful write. Releasing
	// first lets the manager re-persist its own failed run record before the
	// more specific verdict below is written over it.
	w.mgr.ReleaseStopPending(e.Slug, e.Index, e.Incarnation)
	w.mu.Lock()
	delete(w.pendingStops, key)
	w.mu.Unlock()

	if wrote && runID != "" {
		w.finishLogRun(pendingLogFinish{
			slug: e.Slug, index: e.Index, runID: runID, finishedAt: observedAt,
			oomKilled: oomKilled, exitCode: exitCode, signal: signal, reason: reason,
		})
	}
}

// hibernatePool removes a slug's replicas from host resources on hibernate,
// preferring a memory-preserving Suspend when the runtime supports it and the
// warmed RAM was actually freed. On freed=true the replica rows are marked
// suspended (resumable on wake). Otherwise the manager must confirm shutdown
// before the app can be marked asleep.
//
// It persists the resulting replica state and reports two things: whether the
// replicas are frozen, so that their next wake is a warm resume, and whether the
// pool is parked, meaning it reached a terminal suspended or stopped state. When
// the manager's stop fails (the process refused to die, or the
// runtime call errored) the pool is not parked. Only replicas that actually
// stopped lose their runtime identity. Callers restore routing for survivors
// and leave the app eligible for reconciliation.
//
// Elastic apps (grouped/per_session) never reach the Suspend/Stop path below:
// their live backends are worker slots tracked by the proxy's pool, not
// fixed-index replica rows, so Suspend's freeze and the replica-row loop
// would either do nothing (no manager entries for a multiplex slug) or write
// rows that do not correspond to anything real. See hibernateElasticPool.
func (w *Watcher) hibernatePool(app *db.App, isolation string) (frozen, parked bool) {
	if w.hasDrainingGeneration(app.Slug) {
		return false, false
	}
	if isElasticIsolation(isolation) {
		return false, w.hibernateElasticPool(app)
	}

	// Capture the stored identities under the app lease. Recovery can fill
	// in a container PID or a local endpoint absent from the stored row.
	rows, err := w.store.ListReplicas(app.ID)
	if err != nil {
		warnApp("watcher: list replicas before sleep", app.Slug, err)
		return false, false
	}
	freed, err := w.mgr.Suspend(app.Slug)
	if err != nil && !errors.Is(err, process.ErrRuntimeNotSnapshotter) {
		warnApp("watcher: suspend failed; falling back to stop", app.Slug, err)
	}
	if freed && err == nil {
		perr := w.persistSuspended(app)
		if perr == nil {
			return true, true
		}
		// A wake resumes only what the rows call suspended. It would start a new
		// process beside a frozen one that no row mentions, so stop that one.
		warnApp("watcher: persist suspended replica failed; falling back to stop", app.Slug, perr)
	}
	before := make([]db.Replica, 0, len(rows))
	for _, row := range rows {
		if row.Index >= app.Replicas || (row.Status != db.ReplicaStatusRunning && row.Status != db.ReplicaStatusSuspended) {
			continue
		}
		if _, _, present := w.mgr.ReplicaIncarnation(app.Slug, row.Index); present {
			before = append(before, *row)
		}
	}
	if serr := w.stopForSleep(app.Slug); serr != nil {
		warnApp("watcher: stop on hibernate failed", app.Slug, serr)
		w.recordInterruptedSleep(app, before)
		return false, false
	}
	for i := 0; i < app.Replicas; i++ {
		if uerr := w.store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: i, Status: "stopped", DesiredState: "stopped",
		}); uerr != nil {
			slog.Warn("watcher: persist hibernated replica failed", "slug", app.Slug, "index", i, "err", uerr)
		}
	}
	return false, true
}

// A refused signal must leave the worker free to resume. StopConfirmed
// reserves such slots for a retry, but a failed sleep abandons the stop.
// Stop leaves them usable and tracks workers whose exit is still pending.
func (w *Watcher) stopForSleep(slug string) error {
	if err := w.mgr.Stop(slug); err != nil {
		return err
	}
	for _, info := range w.mgr.AllForSlug(slug) {
		if info == nil {
			continue
		}
		if _, stopping, exited := w.mgr.ReplicaDrainSnapshot(slug, info.Index, 0); stopping != 0 && !exited {
			return process.ErrStopUnconfirmed
		}
	}
	return nil
}

// A refused signal leaves a serving worker. A delivered signal can outlast
// the stop deadline, so keep that worker out of both local and peer routes
// while the reconciler waits for exit before starting its replacement.
func (w *Watcher) recordInterruptedSleep(app *db.App, before []db.Replica) {
	for i := range before {
		slot := &before[i]
		live, stopping, _ := w.mgr.ReplicaDrainSnapshot(app.Slug, slot.Index, 0)
		if live != nil && stopping == 0 {
			continue
		}
		// A parked slot is already outside routing. Resume defers while its
		// stop is pending, whereas a cold boot could race the exiting worker.
		if slot.Status == db.ReplicaStatusSuspended && slot.DesiredState == db.ReplicaDesiredWarm {
			if live == nil {
				if err := w.store.EvictSuspendedReplica(slot); err != nil {
					warnApp("watcher: record evicted warm replica", app.Slug, err)
				}
			}
			continue
		}
		if err := w.store.RecordInterruptedSleep(slot, app.Replicas, live == nil); err != nil {
			slog.Warn("watcher: record interrupted sleep", "slug", app.Slug, "index", slot.Index, "err", err)
		}
	}
}

func (w *Watcher) persistSuspended(app *db.App) error {
	for i := 0; i < app.Replicas; i++ {
		if err := w.store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: i, Status: db.ReplicaStatusSuspended, DesiredState: "stopped",
		}); err != nil {
			return fmt.Errorf("replica %d: %w", i, err)
		}
	}
	return nil
}

// hibernateElasticPool stops every live worker slot of an elastic
// (grouped/per_session) app's pool with a confirmed exit, via
// ElasticSpawner.TerminateConfirmed. Unlike hibernatePool's multiplex path it
// never calls Suspend (elastic workers are not snapshot-and-freeze
// candidates the way fixed replicas are) and never writes app.Replicas
// replica rows (elastic workers have none - their liveness lives in the
// process manager and the proxy's pool, not the replicas table).
//
// It always returns true: by the time this runs, BeginHibernate has already
// removed the pool from the proxy's routing table, so the app is already
// unroutable in its old "running" state. Returning false here would leave it
// stuck there with nothing to trigger a retry or a wake (see handleIdle).
// A slot whose stop or identity cleanup does not finish inline is queued in
// pendingStops and retried on later ticks; the proxy's per-slug slot high-water
// mark (Stage A) guarantees a queued slot ID can never be reissued to a new
// worker while it is still being retried, so leaving it live briefly is safe.
func (w *Watcher) hibernateElasticPool(app *db.App) bool {
	var live []*process.ProcessInfo
	for _, info := range w.mgr.AllForSlug(app.Slug) {
		if info != nil {
			live = append(live, info)
		}
	}
	// Each confirmed stop can take a full stop grace window, and this runs on
	// the watcher tick, so every worker is stopped at once: the tick waits
	// for the slowest worker, not for the sum of them.
	results := make([]ElasticTerminateResult, len(live))
	var wg sync.WaitGroup
	for i, info := range live {
		// Until a terminator reports otherwise, the stop is unconfirmed. This
		// is also what is queued when no terminator is wired, or when the
		// terminator panics before returning a result.
		_, native := w.mgr.RuntimeForTier(info.Tier).(*process.NativeRuntime)
		results[i] = ElasticTerminateResult{
			Slug: app.Slug, SlotID: info.Index,
			AppID: info.AppID, DeploymentID: info.DeploymentID, PID: info.PID,
			Native: native,
		}
		if gen, pid, ok := w.mgr.ReplicaIncarnation(app.Slug, info.Index); ok && pid == info.PID {
			results[i].Incarnation = gen
		}
		if w.elasticTerm == nil {
			// Nothing stops the slot inline, but it is still queued so a later
			// tick (once wired) or the next restart's recovery pass finishes
			// the job.
			continue
		}
		wg.Add(1)
		go func(i, slotID int) {
			defer wg.Done()
			defer safego.Recover("elastic hibernate stop")()
			results[i] = w.elasticTerm.TerminateConfirmed(app.Slug, slotID)
		}(i, info.Index)
	}
	wg.Wait()

	for i, result := range results {
		if result.Stopped && result.IdentityCleared {
			continue
		}
		w.QueuePendingStop(PendingStopEntry{
			Kind:         pendingStopElasticHibernate,
			Slug:         app.Slug,
			Index:        live[i].Index,
			AppID:        result.AppID,
			PID:          result.PID,
			Incarnation:  result.Incarnation,
			DeploymentID: result.DeploymentID,
			Native:       result.Native,
			Stopped:      result.Stopped,
			Reason:       "elastic hibernate: stop or identity cleanup unconfirmed",
		})
	}
	return true
}

// Sentinels returned by SleepNow. The API layer maps each to an HTTP status, so
// they are part of this package's contract rather than internal detail.
var (
	// ErrAppNotRunning reports that sleep was requested for an app whose pool is
	// not up. Sleep is an up -> hibernated transition; every other status is
	// either already down or mid-transition.
	ErrAppNotRunning = errors.New("app is not running")

	// ErrElasticNotSleepable reports that sleep was requested for an app whose
	// worker isolation resolves to grouped or per_session. Those pools hold their
	// live backends in a workers map with no replica rows, so hibernatePool's
	// replica loop cannot release them.
	ErrElasticNotSleepable = errors.New("sleep is not supported for elastic worker isolation")

	// ErrSleepTeardownFailed reports that the pool did not reach a terminal state
	// because the manager's stop errored. The app status is deliberately left
	// unchanged: persisting "hibernated" would assert a state that isn't real and
	// would strand a live manager entry that trips ErrReplicaAlreadyRunning on the
	// next wake.
	ErrSleepTeardownFailed = errors.New("app did not stop")
)

// isUpStatus reports whether an app's status means at least one replica is
// serving. Must stay in sync with UP_STATUSES in
// internal/ui/static/views/app-card-actions.js, which decides whether the card
// offers Stop and Sleep at all.
func isUpStatus(status string) bool {
	return status == "running" || status == "degraded"
}

// SleepNow puts a running app to sleep on operator request. It is the manual
// counterpart to handleIdle: the same terminal state (pool removed from routing,
// replicas suspended or stopped, status "hibernated", wakeable by the next
// request), reached unconditionally instead of after an idle timeout.
//
// Three things handleIdle consults are deliberately skipped, because each
// governs AUTOMATIC hibernation and an operator asking right now overrides it:
//
//   - BeginHibernate, whose CAS refuses while a request is in flight. Sleep is
//     forceful and drops live sessions, matching what the stop handler already
//     does. Honouring the CAS would make the control silently no-op on exactly
//     the busy apps an operator most wants to act on.
//   - hibernate_timeout_minutes, including the 0 that disables idle hibernation.
//   - min_warm_replicas. Sleep means release the resources; the floor is
//     restored on the next wake.
//
// Deregister is used rather than BeginHibernate because it removes the pool from
// routing unconditionally, and is the same call the stop handler makes.
func (w *Watcher) SleepNow(slug string) error {
	app, err := w.store.GetAppBySlug(slug)
	if err != nil {
		return err
	}
	// "degraded" is accepted alongside "running": some replicas are still serving,
	// so there are resources to release and the card offers Sleep for it. Rejecting
	// it would make the control 409 on exactly the apps whose replicas an operator
	// most wants to reclaim. hibernatePool works off the pool, not the status, so
	// a partly-dead pool tears down the same way.
	if !isUpStatus(app.Status) {
		return fmt.Errorf("%w: app is %s", ErrAppNotRunning, app.Status)
	}
	if w.activationOwnsRuntime(app, "sleep") {
		return fmt.Errorf("scheduled data activation owns serving runtime state")
	}
	resolvedIso := w.servingIsolation(app)
	if resolvedIso == "unknown" {
		return fmt.Errorf("serving isolation unavailable")
	}
	if isElasticIsolation(resolvedIso) {
		return ErrElasticNotSleepable
	}

	if w.hasDrainingGeneration(slug) {
		return fmt.Errorf("generation is draining")
	}
	w.prx.Deregister(slug)

	if _, parked := w.hibernatePool(app, resolvedIso); !parked {
		w.restoreProxyPool(app, resolvedIso)
		slog.Warn("sleep: stop failed; leaving app status unchanged", "slug", slug)
		return ErrSleepTeardownFailed
	}
	if err := w.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "hibernated"}); err != nil {
		return fmt.Errorf("persist hibernated status: %w", err)
	}
	w.recordTransition("sleep")
	return nil
}

// RestoreWarm re-boots and re-freezes apps that were hibernated before a server
// restart, so their next access is a warm resume instead of a cold boot. A
// frozen process does not survive a restart, so this re-creates the warm state
// from scratch and lands each app in the exact state an idle hibernation would:
// processes frozen + RAM reclaimed, replica rows suspended, and - crucially - no
// proxy pool, so the next request triggers a normal wake (warm resume) rather
// than routing to a frozen process.
//
// Per app: claim it (BeginWake CAS, hibernated->waking) so a concurrent user
// wake cannot double-boot it; size the pool and cold-boot each replica into a
// fresh per-app cgroup; then remove the pool from routing (gated on no in-flight
// request) and suspend. It runs in the background after recovery, one app at a
// time (so the boots do not all spike the host at once), and is owner-gated and
// ctx-cancellable. Best-effort: a failed boot leaves that app cold - woken on
// first access, exactly as before.
func (w *Watcher) RestoreWarm(ctx context.Context) {
	if w.deploy == nil {
		return
	}
	apps, err := w.store.ListHibernatedApps()
	if err != nil {
		slog.Warn("warm restore: list hibernated apps failed", "err", err)
		return
	}
	restored := 0
	for _, app := range apps {
		if ctx.Err() != nil {
			return
		}
		if !w.owner() {
			return // a standby never drives app processes
		}
		if app.Replicas < 1 {
			continue
		}
		if app.MinWarmReplicas > 0 {
			// Serving floors are restored separately; never freeze one here.
			continue
		}

		// Elastic apps (grouped or per_session) are demand-driven: workers are
		// spawned on the first incoming request and are never pre-warmed. Skip
		// warm restore entirely; the app stays hibernated and wakes on access.
		// Resolve once so the guard and SetPoolMode use the same effective mode
		// (fleet default applies when the per-app field is empty).
		resolvedIso := w.servingIsolation(app)
		release, ok := w.tryAppLease(app.Slug)
		if !ok {
			continue
		}
		var isolationErr error
		resolvedIso, isolationErr = w.prepareColdIsolation(app)
		if isolationErr != nil || isElasticIsolation(resolvedIso) {
			release()
			continue
		}
		if quarantined, qerr := w.store.ServingStartQuarantined(app.ID); qerr != nil || quarantined {
			if qerr != nil {
				slog.Error("warm restore: compatibility quarantine unavailable", "slug", app.Slug, "err", qerr)
			}
			release()
			continue
		}

		// Claim the app so a concurrent user wake (WakeTrigger -> BeginWake) cannot
		// double-boot it. CAS hibernated->waking; if it fails another path already
		// owns the wake (or the app is no longer hibernated) - leave it to them.
		won, werr := w.store.BeginWake(app.Slug)
		if werr != nil {
			warnApp("warm restore: begin wake failed", app.Slug, werr)
			release()
			continue
		}
		if !won {
			release()
			continue
		}

		current, derr := w.store.GetServingDeployment(app.ID)
		if derr != nil {
			warnApp("warm restore: list deployments failed", app.Slug, derr)
			w.abortWarmClaim(app.Slug) // never deployed; release claim, leave cold
			release()
			continue
		}
		bundleDir := current.BundleDir

		// Snapshot the activity mark BEFORE the pool exists so the freeze below can
		// detect any real request that lands on a booted replica during restore.
		sinceMark := w.prx.LastSeen(app.Slug)

		// Hibernated apps have no pool after restart. Configure routing
		// before the first worker registers.
		w.configureProxyPool(app, resolvedIso)

		releaseConsumerBoot, gateErr := w.consumerBootGate(app.ID)
		if gateErr != nil {
			slog.Error("warm restore: acquire startup-data compatibility fence", "slug", app.Slug, "err", gateErr)
			w.abortWarmClaim(app.Slug)
			release()
			continue
		}
		booted := true
		for i := 0; i < app.Replicas; i++ {
			if ctx.Err() != nil {
				booted = false
				break
			}
			result, derr := w.deploy(context.Background(), app.Slug, bundleDir, i)
			if derr != nil {
				slog.Warn("warm restore: boot failed; leaving app cold", "slug", app.Slug, "idx", i, "err", derr)
				booted = false
				break
			}
			pid, port := result.PID, result.Port
			deploymentID := current.ID
			if uerr := w.store.UpsertReplica(db.UpsertReplicaParams{
				AppID: app.ID, Index: i, PID: &pid, Port: &port, Status: "running",
				Provider: result.Provider, Tier: result.Tier, EndpointURL: result.EndpointURL,
				WorkerID: result.WorkerID, AppVersion: current.Version,
				DesiredState: "running", DeploymentID: &deploymentID,
				StartupPeakRSSBytes: result.StartupPeakRSSBytes, ConsumerBooted: true,
			}); uerr != nil {
				slog.Warn("warm restore: persist booted replica failed", "slug", app.Slug, "idx", i, "err", uerr)
				booted = false
				break
			}
		}
		if !booted {
			// A replica failed mid-boot (or shutdown raced in). Take down any that
			// came up so the app is genuinely cold (no orphan replica running under
			// a 'hibernated' app, which the idle watcher would never reap), then
			// release the claim. Warm restore is best-effort pre-warming: a failure
			// here (a transient infra error, or a genuinely-broken app) just leaves
			// the app cold to wake on first access - it must NOT be marked crashed,
			// because a registration/transient error is not the app's fault. A
			// genuinely-broken app surfaces as crashed via the runtime crash-loop
			// guard (handleCrashed) once it is actually run. Mirrors the watcher's
			// Deregister+Stop teardown.
			w.prx.Deregister(app.Slug)
			if serr := w.mgr.Stop(app.Slug); serr != nil {
				warnApp("warm restore: cleanup after partial boot failed", app.Slug, serr)
			}
			releaseConsumerBoot()
			w.abortWarmClaim(app.Slug)
			if ctx.Err() != nil {
				release()
				return
			}
			release()
			continue
		}

		// Park the booted replicas into the frozen warm state, exactly as an idle
		// hibernation does: atomically remove the pool from routing (BeginHibernate
		// aborts if a request raced in during boot), then suspend. Removing the
		// pool is what makes the next access trigger a wake -> warm resume instead
		// of routing to a frozen process.
		if !w.prx.BeginHibernate(app.Slug, sinceMark) {
			// A real request landed on the app during restore; it is serving now.
			// Promote it to running and leave it up - the idle watchdog hibernates
			// it normally later.
			if _, ferr := w.store.FinishWake(app.Slug); ferr != nil {
				warnApp("warm restore: finish wake failed", app.Slug, ferr)
			}
			slog.Info("warm restore: app served a request during restore; left running", "slug", app.Slug)
			releaseConsumerBoot()
			release()
			continue
		}
		frozen, parked := w.hibernatePool(app, resolvedIso)
		releaseConsumerBoot()
		if !parked {
			// The replicas are still running. A hibernated app starts them again
			// on its next wake, which the live ones would refuse, so the app
			// counts as running and gets its routes back. The idle check puts it
			// to sleep like any other running app.
			if _, ferr := w.store.FinishWake(app.Slug); ferr != nil {
				warnApp("warm restore: finish wake failed", app.Slug, ferr)
			}
			w.restoreProxyPool(app, resolvedIso)
			release()
			continue
		}
		// Restore the hibernated status: AbortWake is the waking->hibernated CAS.
		w.abortWarmClaim(app.Slug)
		release()
		if !frozen {
			slog.Warn("warm restore: app could not be frozen; its next wake is a full start", "slug", app.Slug)
			continue
		}
		restored++
		slog.Info("warm restore: re-froze hibernated app", "slug", app.Slug, "replicas", app.Replicas)
	}
	if restored > 0 {
		slog.Info("warm restore complete", "apps", restored)
	}
}

// abortWarmClaim returns a warm-restore claim from "waking" to "hibernated". It
// is the waking->hibernated CAS (AbortWake), used both to release a claim we
// could not fulfil and to park a successfully re-frozen app back to hibernated.
func (w *Watcher) abortWarmClaim(slug string) {
	if aerr := w.store.AbortWake(slug); aerr != nil {
		warnApp("warm restore: release claim failed", slug, aerr)
	}
}

// auditAppCrashed records a system-generated (nil user) "app_crashed" audit
// event so the audit log has a queryable record of an app going down and why,
// not just the app row's transient last_error. Best-effort, like all audit
// writes.
func (w *Watcher) auditAppCrashed(slug, reason string) {
	w.store.LogAuditEvent(db.AuditEventParams{
		Action:       "app_crashed",
		ResourceType: "app",
		ResourceID:   slug,
		Detail:       reason,
	})
}

// crashReason builds a short diagnostic for a crashed app: the boot/restart error
// (when present) followed by the tail of the replica's log, where a Python/R
// traceback lands. The end of the text - the actual error - is preserved when the
// reason is truncated. The combine-and-truncate shape is shared with the deploy
// handler's failure diagnostic (process.BuildCrashDiagnostic); this method adds
// the OOM-specific lead-in, which depends on watcher-only exit-verdict state.
func (w *Watcher) crashReason(slug string, index int, bootErr error, appMemLimitMB int) string {
	tail := w.mgr.LogTail(slug, index, process.CrashDiagnosticTailLines)
	reason := process.BuildCrashDiagnostic(bootErr, tail)
	// When the most recent exit was a kernel OOM-kill, lead with a line that
	// names the memory limit so the operator sees the ceiling was hit rather
	// than reading it as a code bug. The verdict's own limit wins; fall back to
	// the app's stored limit (e.g. for an adopted process where it is unknown).
	if v, ok := w.mgr.LastExit(slug, index); ok && v.OOMKilled && time.Since(v.At) <= crashLoopWindow {
		limit := v.MemoryLimitMB
		if limit == 0 {
			limit = appMemLimitMB
		}
		line := oomCrashReasonLine(limit)
		if reason != "" {
			reason = line + "\n\n" + reason
		} else {
			reason = line
		}
	}
	if len(reason) > process.CrashDiagnosticMaxBytes {
		reason = "...\n" + reason[len(reason)-process.CrashDiagnosticMaxBytes:]
	}
	return reason
}

// oomCrashReasonLine is the leading crash-reason line for an OOM-killed replica.
// It names the memory limit when known so the reason is actionable.
func oomCrashReasonLine(limitMB int) string {
	if limitMB > 0 {
		return fmt.Sprintf("exceeded memory limit: the kernel OOM-killed this replica (memory_limit_mb=%d)", limitMB)
	}
	return "exceeded memory limit: the kernel OOM-killed this replica"
}

// derefIntOr0 returns *p, or 0 when p is nil.
func derefIntOr0(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// wakeReplicaFailure pairs a failed replica's index with the error that
// wakeReplica returned for it, so the caller can build a crash reason naming
// which replica failed and why, once it knows the whole wake failed.
type wakeReplicaFailure struct {
	index int
	err   error
}

// startedWakeReplica captures one replica's identity from the moment a wake
// attempt started it: its manager incarnation and PID, plus the row identity
// the wake persists for it (row), so a later failure
// elsewhere in the same wake attempt (a sibling replica's persistence
// failure, or a panic) can stop it with confirmed semantics even when the
// replica's row was never - or not yet - persisted as running.
type startedWakeReplica struct {
	index       int
	incarnation uint64
	pid         int
	row         db.ReplicaRuntimeIdentity
	logRunID    string
}

// replicaLogRunID returns the log run ID of the replica at slug/index when it
// is still the process with pid, or "" when the manager no longer holds it.
func (w *Watcher) replicaLogRunID(slug string, index, pid int) string {
	for _, info := range w.mgr.AllForSlug(slug) {
		if info != nil && info.Index == index && info.PID == pid {
			return info.LogRunID
		}
	}
	return ""
}

// stopStartedWakeReplicas stops every replica a wake attempt started before
// the attempt was aborted. mgr.Stop(slug) alone is not enough here: it can
// return nil on an unconfirmed exit, after which the wake guard's deferred
// AbortWake would revert the app to hibernated with the process still alive.
// So each replica is stopped individually against the exact incarnation
// captured when it started; a confirmed exit (or an incarnation already gone,
// itself proof of exit) marks its row crashed and clears its identity, the
// same write the pendingStops retry loop performs on its own confirmed
// branch (retryRecoveryUnreadyStop). One that cannot be confirmed is queued
// into pendingStops instead, so isPendingStop keeps both the crash dispatch
// loop and the next wake's boot loop off that index until a later tick
// proves the exit.
func (w *Watcher) stopStartedWakeReplicas(slug string, appID int64, started []startedWakeReplica) {
	for _, sr := range started {
		err := w.mgr.StopReplicaIncarnation(slug, sr.index, sr.incarnation)
		if err != nil && !errors.Is(err, process.ErrIncarnationGone) {
			slog.Warn("watcher: wake cleanup stop unconfirmed; queuing retry",
				"slug", slug, "index", sr.index, "err", err)
			if !w.mgr.ClaimStopPending(slug, sr.index, sr.incarnation) {
				// The slot no longer holds this incarnation - it left some other,
				// safe way between the failed stop above and this claim, so there
				// is nothing left to queue a retry for.
				continue
			}
			w.QueuePendingStop(PendingStopEntry{
				Kind:         pendingStopRecoveryUnready,
				Slug:         slug,
				Index:        sr.index,
				AppID:        appID,
				PID:          sr.row.PID,
				Port:         sr.row.Port,
				EndpointURL:  sr.row.EndpointURL,
				WorkerID:     sr.row.WorkerID,
				DeploymentID: sr.row.DeploymentID,
				Incarnation:  sr.incarnation,
				Reason:       "wake aborted: replica stop could not be confirmed",
				LogRunID:     sr.logRunID,
			})
			continue
		}
		if _, werr := w.store.MarkReplicaCrashedClearingIdentityIfCurrent(db.UpsertReplicaParams{
			AppID: appID, Index: sr.index, Reason: "wake aborted after starting this replica",
		}, sr.row); werr != nil {
			slog.Warn("watcher: persist wake cleanup stop failed", "slug", slug, "index", sr.index, "err", werr)
		}
	}
}

// wakeReplica brings one replica back up. For a replica persisted as suspended it
// tries the warm Resume path first; on any resume error (or when resume is
// unconfigured / the replica was not suspended) it falls back to the existing
// cold RunReplica boot. The fallback guarantees wake is never worse than today.
func (w *Watcher) wakeReplica(ctx context.Context, slug, bundleDir string, index int, suspended bool) (*deploy.Result, bool, error) {
	if suspended && w.resume != nil {
		res, err := w.resume(ctx, slug, bundleDir, index)
		if err == nil {
			return res, false, nil
		}
		slog.Warn("watcher: resume failed; cold-booting", "slug", slug, "idx", index, "err", err)
	}
	res, err := w.deploy(ctx, slug, bundleDir, index)
	return res, err == nil, err
}

// enforceSuspendedCap evicts the oldest suspended replicas when their count
// exceeds Config.MaxSuspended, bounding the swap/disk footprint of warm-wake.
// An evicted worker must exit before its slot can cold-boot. 0 disables the cap.
func (w *Watcher) enforceSuspendedCap() {
	if w.cfg.MaxSuspended <= 0 {
		return
	}
	susp, err := w.store.ListSuspendedReplicas()
	if err != nil {
		slog.Warn("watcher: list suspended replicas failed", "err", err)
		return
	}
	excess := len(susp) - w.cfg.MaxSuspended
	if excess <= 0 {
		return
	}
	for i := 0; i < excess; i++ {
		r := susp[i] // oldest-first
		release, ok := w.tryAppLease(r.Slug)
		if !ok {
			continue
		}
		rows, lerr := w.store.ListReplicas(r.AppID)
		if lerr != nil {
			release()
			continue
		}
		var slot *db.Replica
		for _, current := range rows {
			if current.Index == r.Index && current.Status == db.ReplicaStatusSuspended {
				slot = current
				break
			}
		}
		if slot == nil {
			release()
			continue
		}
		if err := w.mgr.StopReplicaConfirmed(r.Slug, r.Index); err != nil {
			slog.Warn("watcher: evict suspended replica failed", "slug", r.Slug, "index", r.Index, "err", err)
			release()
			continue
		}
		if err := w.store.EvictSuspendedReplica(slot); err != nil {
			slog.Warn("watcher: persist evicted replica failed", "slug", r.Slug, "index", r.Index, "err", err)
		}
		release()
	}
}

// traceOp starts an internal span named op for slug and returns a derived
// context plus an end func that records the operation's error (if any) and ends
// the span. The span carries the error reduced by spanerr (first line,
// credentials masked, bounded), since a boot error can wrap build output. A
// no-op when tracing is disabled. Background operations are unparented unless
// the caller supplies a parent in ctx, so without one the returned context
// carries a root span. attrs are added beside the slug.
func (w *Watcher) traceOp(ctx context.Context, op, slug string, attrs ...attribute.KeyValue) (context.Context, func(err error)) {
	if w.tracer == nil {
		return ctx, func(error) {}
	}
	ctx, span := w.tracer.Start(ctx, op, trace.WithSpanKind(trace.SpanKindInternal))
	span.SetAttributes(attribute.String("shinyhub.app.slug", slug))
	span.SetAttributes(attrs...)
	return ctx, func(err error) {
		if err != nil {
			spanerr.Record(span, err)
		}
		span.End()
	}
}

// runOnce processes all current manager entries for one watchdog/hibernation tick.
// handleIdle is called at most once per slug — since idleness is per-app (not
// per-replica), iterating the whole pool would redundantly hibernate the same app.
// As the active (owner) instance it also reaps stale replica_sessions rows so
// counts from crashed or restarted peers do not linger in the fleet view.
//
// A watcher that does not hold the control-plane lease does nothing: every
// step below drives app processes or rewrites the state that describes them.
func (w *Watcher) runOnce() {
	if !w.owner() {
		w.warmSince = nil
		return
	}
	// Retry any queued confirmed-stop entries first, before the manager
	// snapshot below. An entry confirmed this call is fully removed from the
	// manager (ReleaseStopPending) and the queue, so it never appears in that
	// snapshot as StatusCrashed and never needs the fencing further down.
	w.processPendingStops()

	// Snapshot the manager once and derive both the crash set and the per-slug
	// running count in a single pass. runningCounts feeds the warm-shrink floor
	// guard in handleIdle: when runningCount <= app.MinWarmReplicas the app is
	// already at its floor and the warmShrink call is skipped at zero DB cost.
	all := w.mgr.All()
	runningCounts := make(map[string]int, len(all))
	for _, info := range all {
		if info.Status == process.StatusRunning {
			runningCounts[info.Slug]++
		}
	}

	idleChecked := make(map[string]bool)
	handled := make(map[replicaKey]bool)
	for _, info := range all {
		if w.appOperationInFlight(info.Slug) {
			continue
		}
		key := replicaKey{info.Slug, info.Index}
		if w.isPendingStop(key) {
			// A confirmed-stop retry owns this slot until it durably records
			// the outcome (processPendingStops above already made this
			// tick's attempt). Driving it here would race
			// handleCrashedLocked's unconditional RecordReplicaCrash write
			// against the retry's own atomic, PID-conditional write.
			handled[key] = true
			continue
		}
		switch info.Status {
		case process.StatusCrashed:
			handled[key] = true
			w.handleCrashedGeneration(info.Slug, info.Index, info.DeploymentID)
		case process.StatusRunning:
			if !idleChecked[info.Slug] {
				idleChecked[info.Slug] = true
				w.handleIdle(info.Slug, runningCounts[info.Slug])
			}
		}
	}
	// Return apps that were terminalized against a dying worker to the healing
	// path BEFORE fetching the reconcilable set, so a revived app joins this
	// same tick's reconciliation instead of waiting one interval.
	w.reviveWorkerLossCrashedApps()

	// One ListReconcilableApps call (running+degraded) serves the whole tick:
	// reconcileReplicas, reconcileStatuses, and handleWarmExpand all iterate the
	// same set, and none of them changes an app's Status field directly (only
	// replica rows), so one shared snapshot safely serves all three.
	apps, err := w.store.ListReconcilableApps()
	if err != nil {
		apps = nil
	} else if len(w.warmSince) > 0 {
		// Forget deleted and stopped apps, but retain the cutoff when an
		// app operation temporarily excludes a pool from reconciliation.
		live := make(map[int64]time.Time, len(w.warmSince))
		for _, app := range apps {
			if since, ok := w.warmSince[app.ID]; ok {
				live[app.ID] = since
			}
		}
		w.warmSince = live
	}
	filtered := apps[:0]
	for _, app := range apps {
		if !w.appOperationInFlight(app.Slug) {
			filtered = append(filtered, app)
		}
	}
	apps = filtered
	appIDs := make([]int64, len(apps))
	for i, app := range apps {
		appIDs[i] = app.ID
	}

	// Replica rows are read in one batch (ListReplicasForApps) and fetched
	// TWICE: once before reconcileReplicas, and again before
	// reconcileStatuses/handleWarmExpand. reconcileReplicas can restart a slot
	// (restartSlot -> UpsertReplica) in this same tick, and
	// reconcileStatuses/handleWarmExpand must see that fresh row rather than the
	// pre-restart snapshot - otherwise a just-recovered app would be misreported
	// as still down for one tick.
	repMap, err := w.store.ListReplicasForApps(appIDs)
	if err != nil {
		slog.Warn("watcher: list replicas for apps failed", "err", err)
	} else {
		w.reconcileReplicas(apps, repMap, handled)
	}

	repMap, err = w.store.ListReplicasForApps(appIDs)
	if err != nil {
		slog.Warn("watcher: list replicas for apps failed", "err", err)
	} else {
		w.reconcileStatuses(apps, repMap)
		w.handleWarmExpand(apps, repMap)
	}
	w.enforceSuspendedCap()
	// Reap stale replica_sessions rows only in clustered mode. Single-node
	// deployments never write replica_sessions rows, so this DELETE is both
	// unnecessary and a behavioral change we must avoid.
	if w.cfg.Clustered {
		staleWindowSec := int64(proxy.ReplicaSessionStaleCutoff.Seconds())
		if err := w.store.ReapStaleReplicaSessions(staleWindowSec); err != nil {
			slog.Warn("watcher: reap stale replica sessions failed", "err", err)
		}
	}
	// Drive any apps left in 'waking'. In clustered mode a standby issues
	// BeginWake (hibernated->waking) on a miss but cannot deploy; the active's
	// reconciler picks them up here. In single-node mode this reconcile is the
	// safety net for wakes interrupted by a process handoff (ZDT upgrade): the
	// old process may have died mid-driveWakingApp; BeginWake's CAS prevents
	// re-triggering (status != hibernated); and the inline trigger drive in
	// WakeTrigger does not run across a process boundary. The watcher already
	// runs inside ownerRuntime.run, so this block is owner-gated on both paths.
	wakingApps, err := w.store.ListWakingApps()
	if err != nil {
		slog.Warn("watcher: list waking apps failed", "err", err)
	} else {
		for _, app := range wakingApps {
			if w.appOperationInFlight(app.Slug) {
				continue
			}
			w.driveWakingApp(context.Background(), app.Slug, "reconcile")
		}
	}
}

// reconcileReplicas re-places replica slots the process manager is not actively
// driving: persisted-crashed slots with no live manager entry (the state left
// by a partial-success deploy) and lost slots (whose worker died). Both run over
// running+degraded apps so a degraded app can recover. handled holds the slots
// already driven this tick via the manager loop so they are not driven twice.
// apps and repMap are the tick's shared snapshot fetched once in runOnce (see
// its comment for why the replica map is refetched per phase).
func (w *Watcher) reconcileReplicas(apps []*db.App, repMap map[int64][]*db.Replica, handled map[replicaKey]bool) {
	for _, app := range apps {
		for _, r := range repMap[app.ID] {
			depID := int64(0)
			if r.DeploymentID != nil {
				depID = *r.DeploymentID
			}
			if !w.servingFixedReplica(app, depID) {
				continue
			}
			key := replicaKey{app.Slug, r.Index}
			if r.Index >= app.Replicas || handled[key] || w.isPendingStop(key) {
				continue
			}
			switch r.Status {
			case db.ReplicaStatusRunning:
				if r.DesiredState == "draining" {
					w.retryWorkerDrain(app, r)
				}
			case "stopped":
				// Producer quarantine and partial sleep can stop a serving slot
				// while preserving running intent.
				// An operator-stopped app is outside this pass, and warm parked slots
				// retain their distinct desired state for handleWarmExpand.
				if r.DesiredState == "running" {
					w.restartSlot(app, r.Index, false)
				}
			case "crashed":
				w.restartSlot(app, r.Index, false)
			case db.ReplicaStatusLost:
				// Lost-only gate: a healthy worker must exist for the tier before
				// spending any effort. This is both the cheap fast-path skip and the
				// on/off switch; ErrNoLiveWorker classification in restartSlot is the
				// correctness backstop for the gate-vs-start TOCTOU.
				if w.tierHealthy != nil && w.tierHealthy(r.Tier) {
					w.restartSlot(app, r.Index, true)
				}
			}
		}
	}
}

// An owner unreachable during startup can return before its heartbeat
// expires. Retry adoption or its publication under the restart lease.
func (w *Watcher) retryWorkerDrain(app *db.App, slot *db.Replica) {
	store, sok := w.store.(*db.Store)
	mgr, mok := w.mgr.(*process.Manager)
	prx, pok := w.prx.(*proxy.Proxy)
	if !sok || !mok || !pok {
		return
	}
	release, ok := w.tryAppLease(app.Slug)
	if !ok {
		return
	}
	defer release()
	fresh, err := store.GetAppByID(app.ID)
	if err != nil || fresh.Slug != app.Slug || !isUpStatus(fresh.Status) || w.activationOwnsRuntime(fresh, "drain recovery") {
		return
	}
	rows, err := store.ListReplicas(app.ID)
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.Index != slot.Index || r.WorkerID != slot.WorkerID || r.Tier != slot.Tier ||
			r.DeploymentID == nil || !interruptedPoolDrain(store, fresh, r) || !w.servingFixedReplica(fresh, *r.DeploymentID) {
			continue
		}
		rt := mgr.RuntimeForTier(r.Tier)
		if live, stopping, exited := mgr.ReplicaDrainSnapshot(fresh.Slug, r.Index, w.pendingStopRetryBudget()); live != nil {
			if live.WorkerID != r.WorkerID || live.DeploymentID != *r.DeploymentID || live.AppID != fresh.ID {
				return
			}
			if stopping == 0 {
				retryDrainPublication(store, mgr, prx, fresh, r, live)
				return
			}
			// A stop can outlast its grace period. Keep the route draining
			// until the monitor proves exit, even if status still says running.
			if !exited {
				return
			}
			if err := store.RecoverReplicaDrain(r, fresh.Replicas, true, ""); err != nil {
				slog.Warn("watcher: record drained worker exit", "slug", fresh.Slug, "idx", r.Index, "err", err)
				return
			}
			prx.DeregisterReplicaIfIdentity(fresh.Slug, r.Index, live.EndpointURL, live.DeploymentID)
			if err := mgr.StopReplicaIncarnationWithin(fresh.Slug, r.Index, stopping, w.pendingStopRetryBudget()); err != nil && !errors.Is(err, process.ErrIncarnationGone) {
				slog.Warn("watcher: clean up drained worker", "slug", fresh.Slug, "idx", r.Index, "err", err)
			}
			return
		}
		if lister, ok := rt.(ContainerLister); ok && r.Provider == "docker" {
			containers, err := lister.ListByLabel(`{"label":["` + process.LabelSlug + `"]}`)
			if err == nil {
				recoverDockerDrain(store, mgr, prx, fresh, r, lister, containers, "")
			}
			return
		}
		owner, ok := rt.(workerInventory)
		if !ok || r.WorkerID == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), w.pendingStopRetryBudget())
		defer cancel()
		if _, _, err := recoverWorkerDrain(ctx, store, mgr, prx, owner, fresh, r, ""); err != nil {
			slog.Debug("watcher: drain inventory unavailable", "slug", fresh.Slug, "idx", r.Index, "err", err)
		}
		return
	}
}

// A pool sync can drop the adopted route or restore its old token while
// publication is pending. Never overwrite another deployment or a new target.
func retryDrainPublication(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App, r *db.Replica, live *process.ProcessInfo) {
	if live.Status != process.StatusRunning || live.EndpointURL == "" {
		return
	}
	target := prx.ReplicaTargetURL(app.Slug, r.Index)
	if target != "" && prx.ReplicaDeploymentID(app.Slug, r.Index) != live.DeploymentID {
		return
	}
	if target != live.EndpointURL {
		if target != "" && target != r.EndpointURL {
			return
		}
		if _, ok := mgr.RuntimeForTier(r.Tier).(workerInventory); !ok {
			return
		}
		base := mgr.TransportForWorker(r.Tier, r.WorkerID)
		tr := recoveredRouteTransport(prx, store, r, base, live.EndpointURL)
		if err := prx.RegisterReplica(app.Slug, r.Index, live.EndpointURL, tr, live.DeploymentID, app.ID); err != nil {
			slog.Warn("watcher: restore recovered route", "slug", app.Slug, "idx", r.Index, "err", err)
			return
		}
	}
	if err := store.RecoverReplicaDrain(r, app.Replicas, false, live.EndpointURL); err != nil {
		slog.Warn("watcher: publish recovered replica", "slug", app.Slug, "idx", r.Index, "err", err)
		return
	}
	prx.UndrainReplica(app.Slug, r.Index)
}

func (w *Watcher) prepareColdIsolation(app *db.App) (string, error) {
	store, ok := w.store.(coldIsolationStore)
	manager, mok := w.mgr.(*process.Manager)
	prx, pok := w.prx.(*proxy.Proxy)
	if ok && mok && pok {
		return PrepareColdWorkerIsolation(store, manager, prx, app, w.cfg.DefaultWorkerIsolation)
	}
	mode := w.servingIsolation(app)
	if mode == "unknown" {
		return "", fmt.Errorf("serving isolation unavailable")
	}
	return mode, nil
}

// servingIsolation fails closed on policy-read errors. A store that resolves
// the policy itself is asked directly; one that only exposes the two reads is
// resolved here. The final fallback exists only for narrow test stores that
// predate generation policy persistence.
func (w *Watcher) servingIsolation(app *db.App) string {
	if resolver, ok := w.store.(interface {
		ServingWorkerIsolation(*db.App, string) (string, error)
	}); ok {
		mode, err := resolver.ServingWorkerIsolation(app, w.cfg.DefaultWorkerIsolation)
		if err != nil {
			slog.Error("watcher: serving isolation unavailable", "slug", app.Slug, "err", err)
			return "unknown"
		}
		return mode
	}
	if reader, ok := w.store.(db.ServingWorkerIsolationReader); ok {
		mode, err := db.ResolveServingWorkerIsolation(reader, app, w.cfg.DefaultWorkerIsolation)
		if err != nil {
			slog.Error("watcher: serving isolation unavailable", "slug", app.Slug, "err", err)
			return "unknown"
		}
		return mode
	}
	return deploy.ResolveWorkerIsolation(app.WorkerIsolation, w.cfg.DefaultWorkerIsolation)
}

func (w *Watcher) servingFixedReplica(app *db.App, deploymentID int64) bool {
	if w.servingIsolation(app) != "multiplex" {
		return false
	}
	current, err := w.store.GetServingDeployment(app.ID)
	if err != nil {
		_, realPolicy := w.store.(db.ServingWorkerIsolationReader)
		return !realPolicy && deploymentID == 0 && errors.Is(err, db.ErrNotFound)
	}
	if deploymentID > 0 {
		return current.ID == deploymentID
	}
	if w.hasDrainingGeneration(app.Slug) {
		return false
	}
	return true
}

// servingFixedSlot reports whether index is a slot of app's serving fixed
// pool. A slot at or beyond app.Replicas was removed by a resize, possibly
// after the tick listed it: booting it, or recording a crash for it, would
// leave a row beyond the pool.
func (w *Watcher) servingFixedSlot(app *db.App, index int) bool {
	if index >= app.Replicas {
		return false
	}
	rows, err := w.store.ListReplicas(app.ID)
	if err != nil {
		return false
	}
	for _, row := range rows {
		if row.Index == index {
			depID := int64(0)
			if row.DeploymentID != nil {
				depID = *row.DeploymentID
			}
			return w.servingFixedReplica(app, depID)
		}
	}
	return w.servingFixedReplica(app, 0)
}

// crashLoopWindow bounds how far apart crashes can be and still count toward the
// crash-loop budget. A replica that stays up longer than this between crashes is
// treated as recovered, so an occasional crash never accumulates to "crashed".
const crashLoopWindow = 2 * time.Minute

// handleCrashed restarts a crashed replica reported by the process manager, or -
// when the replica is in a crash loop - gives up and marks the app crashed.
//
// A runtime crash loop (the replica boots fine but keeps exiting shortly after,
// e.g. on a lazy import that fails) never trips restartSlot's boot-failure budget,
// because each successful boot resets it. So this counts crashes within
// crashLoopWindow of each other and, once they exceed the restart budget, stops
// the flapping app and surfaces it as crashed with the log-tail reason. Pure
// boot failures (the replica never starts) are handled by restartSlot's budget +
// reconcileAppStatus instead.
func (w *Watcher) handleCrashed(slug string, index int) { w.handleCrashedGeneration(slug, index, 0) }
func (w *Watcher) handleCrashedGeneration(slug string, index int, deploymentID int64) {
	release, ok := w.tryAppLease(slug)
	if !ok {
		return
	}
	defer release()
	app, err := w.store.GetAppBySlug(slug)
	if err != nil || !w.servingFixedReplica(app, deploymentID) || w.activationOwnsRuntime(app, "crash handling") {
		return
	}
	trackedCrashed := false
	for _, info := range w.mgr.All() {
		if info.Slug == slug && info.Index == index && info.Status == process.StatusCrashed && (deploymentID == 0 || info.DeploymentID == deploymentID) {
			trackedCrashed = true
			break
		}
	}
	if !trackedCrashed {
		return
	}
	w.handleCrashedLocked(slug, index)
}

func (w *Watcher) handleCrashedLocked(slug string, index int) {
	app, err := w.store.GetAppBySlug(slug)
	if err != nil || !w.servingFixedSlot(app, index) {
		return
	}
	// The deterministic exit verdict, when available, is the crash cause and
	// wins over the live log tail: liveReplicaView (internal/api/apps.go)
	// shows exactly verdict.Reason, unadorned, whenever an in-memory verdict
	// exists, so persisting anything else here means the record reads
	// differently once the in-memory verdict is gone (a server restart empties
	// it), even though it describes the same historical crash. The tail
	// remains the only source for a replica the manager never computed a
	// verdict for, e.g. one adopted without having been waited on locally.
	verdict, hasVerdict := w.mgr.LastExit(slug, index)
	reason := verdict.Reason
	if !hasVerdict || reason == "" {
		reason = w.crashReason(slug, index, nil, derefIntOr0(app.MemoryLimitMB))
	}
	if reason == "" {
		reason = "replica process exited unexpectedly"
	}
	k := replicaKey{slug, index}
	newCrash := true
	if hasVerdict && verdict.RestartCount > 0 {
		w.mu.Lock()
		newCrash = w.seenExitSequence[k] != verdict.RestartCount
		if newCrash {
			w.seenExitSequence[k] = verdict.RestartCount
		}
		w.mu.Unlock()
	}
	crash := db.UpsertReplicaParams{AppID: app.ID, Index: index, Reason: reason}
	if hasVerdict {
		crash.ExitCode, crash.Signal = verdict.ExitCode, verdict.Signal
		crash.ExitObservedAt = verdict.At
		crash.ExitOOMKilled = verdict.OOMKilled
		crash.ExitRunID = verdict.RunID
	}
	if newCrash {
		if err := w.store.RecordReplicaCrash(crash); err != nil {
			slog.Warn("watcher: record replica crash failed", "slug", slug, "index", index, "err", err)
		}
	}
	w.mu.Lock()
	now := time.Now()
	if newCrash {
		if last, ok := w.lastCrash[k]; ok && now.Sub(last) > crashLoopWindow {
			w.crashCount[k] = 0 // stable since the last crash; start a fresh incident
		}
		w.lastCrash[k] = now
		w.crashCount[k]++
	}
	count := w.crashCount[k]
	w.mu.Unlock()

	if count > w.cfg.RestartMaxAttempts {
		// A retained outgoing generation still owns routes and workers. Do
		// not tear down the whole slug while its retirement owner is active.
		if w.hasDrainingGeneration(slug) {
			return
		}
		w.prx.Deregister(slug)
		if serr := w.mgr.Stop(slug); serr != nil {
			warnApp("watcher: stop crash-looping app failed", slug, serr)
		}
		if cerr := w.store.MarkAppCrashed(slug, reason); cerr != nil {
			warnApp("watcher: mark crashed failed", slug, cerr)
		}
		w.auditAppCrashed(slug, reason)
		slog.Warn("watcher: app crash-looped; marked crashed", "slug", slug, "index", index, "crashes", count)
		return
	}
	w.restartSlotLocked(app, index, false)
}

// restartSlot is the single deploy+persist+backoff core shared by the crash path
// and lost-replica re-placement. It re-runs the current deployment for one
// replica index and persists the result. A missing worker or a lost race against
// a concurrent redeploy is classified as zero-cost (the restart budget is not
// consumed); any other deploy error consumes one attempt and schedules backoff.
// Status promotion is left to reconcileStatuses (the single status authority).
//
// fromLost says the slot being driven is a lost row. A deploy failure then
// records its crash over the lost state on purpose (the re-placement onto a
// healthy tier failed, an app fault worth surfacing); a failure driving a
// crashed row keeps the lost-preserving default, so a sweep that ruled the
// row lost mid-flight is not undone by the late crash write.
func (w *Watcher) restartSlot(app *db.App, index int, fromLost bool) {
	release, ok := w.tryAppLease(app.Slug)
	if !ok {
		return
	}
	defer release()
	fresh, err := w.store.GetAppBySlug(app.Slug)
	if err != nil || !isUpStatus(fresh.Status) {
		return
	}
	if w.activationOwnsRuntime(fresh, "replica restart") {
		return
	}
	w.restartSlotLocked(fresh, index, fromLost)
}

func (w *Watcher) restartSlotLocked(app *db.App, index int, fromLost bool) {
	if !w.servingFixedSlot(app, index) {
		return
	}
	k := replicaKey{app.Slug, index}

	w.mu.Lock()
	if fromLost {
		// A slot is only ever lost through a worker death, so whatever budget,
		// backoff, or crash-loop count it accumulated was burned against the
		// dying worker, not the app; forgive all of it before the checks below.
		// Without this a slot that spent its budget retrying against the
		// dead-but-not-yet-swept worker is blocked forever once ruled lost: a
		// running sibling keeps the app degraded (never crashed), so the
		// crashed-app reviver's identical forgiveness never fires. Self-limiting
		// by the same trade the reviver documents: a failed re-placement writes
		// the row crashed (leaving the lost state), after which retries
		// accumulate budget normally, so one fresh budget costs one worker
		// death. Forgiveness is once per loss episode (lostForgiven): when the
		// crash write itself fails the row stays lost, and re-forgiving on the
		// next drive would erase the budget and backoff recorded against that
		// failure, retrying every tick unbounded for as long as writes fail.
		if !w.lostForgiven[k] {
			w.lostForgiven[k] = true
			delete(w.attempts, k)
			delete(w.nextRetry, k)
			delete(w.crashCount, k)
			delete(w.lastCrash, k)
		}
	} else {
		// Driving the slot as non-lost means the loss episode is over (the
		// lost state was overwritten); the next loss forgives afresh.
		delete(w.lostForgiven, k)
	}
	if retry, ok := w.nextRetry[k]; ok && time.Now().Before(retry) {
		w.mu.Unlock()
		return // still within backoff window
	}
	if w.attempts[k] >= w.cfg.RestartMaxAttempts {
		w.mu.Unlock()
		return // restart budget spent; stay degraded
	}
	w.mu.Unlock()

	ctx, endSpan := w.traceOp(context.Background(), "lifecycle.restart", app.Slug)
	var opErr error
	defer func() { endSpan(opErr) }()

	current, err := w.store.GetServingDeployment(app.ID)
	if err != nil {
		opErr = err
		return
	}
	if quarantined, qerr := w.store.ServingStartQuarantined(app.ID); qerr != nil || quarantined {
		opErr = qerr
		if qerr != nil {
			slog.Error("watcher: compatibility quarantine unavailable; restart denied", "slug", app.Slug, "err", qerr)
		}
		return
	}
	releaseConsumerBoot, gateErr := w.consumerBootGate(app.ID)
	if gateErr != nil {
		opErr = gateErr
		return
	}
	defer releaseConsumerBoot()
	if quarantined, qerr := w.store.ServingStartQuarantined(app.ID); qerr != nil || quarantined {
		opErr = qerr
		return
	}
	rows, rowErr := w.store.ListReplicas(app.ID)
	if rowErr != nil {
		return
	}
	for _, r := range rows {
		if r.Index != index || r.Status != "stopped" {
			continue
		}
		if store, ok := w.store.(*db.Store); ok {
			if mgr, ok := w.mgr.(*process.Manager); ok {
				// A signalled worker can outlive the sleep deadline. Avoid
				// spending two more stop grace periods on every watcher tick.
				if _, stopping, exited := mgr.ReplicaDrainSnapshot(app.Slug, index, w.pendingStopRetryBudget()); stopping != 0 && !exited {
					return
				}
				if !stopQuarantinedReplica(store, mgr, app, r) {
					return
				}
			}
		}
		// Quarantine removed the pool; ordinary crash restarts must preserve
		// the sizing of any live rolling surge.
		w.configureFixedProxyPool(app)
	}

	res, err := w.deploy(ctx, app.Slug, current.BundleDir, index)
	if err != nil {
		if errors.Is(err, process.ErrNoLiveWorker) || errors.Is(err, process.ErrReplicaAlreadyRunning) {
			return // not the app's fault: retry next tick at zero cost
		}
		opErr = err
		reason := w.crashReason(app.Slug, index, err, derefIntOr0(app.MemoryLimitMB))
		recordCrash := w.store.RecordReplicaCrash
		if fromLost {
			recordCrash = w.store.RecordReplicaCrashFromLost
		}
		if rerr := recordCrash(db.UpsertReplicaParams{
			AppID: app.ID, Index: index, Reason: reason,
		}); rerr != nil {
			slog.Warn("watcher: record replica restart failure", "slug", app.Slug, "index", index, "err", rerr)
		}
		w.mu.Lock()
		w.attempts[k]++
		w.scheduleBackoffLocked(k, w.attempts[k])
		w.mu.Unlock()
		return
	}

	pid, port := res.PID, res.Port
	depID := current.ID
	if err := w.store.UpsertReplica(db.UpsertReplicaParams{
		AppID:               app.ID,
		Index:               index,
		PID:                 &pid,
		Port:                &port,
		Status:              db.ReplicaStatusRunning,
		Provider:            res.Provider,
		Tier:                res.Tier,
		EndpointURL:         res.EndpointURL,
		WorkerID:            res.WorkerID,
		AppVersion:          current.Version,
		DesiredState:        "running",
		DeploymentID:        &depID,
		StartupPeakRSSBytes: res.StartupPeakRSSBytes,
		ConsumerBooted:      true,
	}); err != nil {
		slog.Warn("watcher: persist restarted replica failed", "slug", app.Slug, "index", index, "err", err)
		opErr = err
		if w.prx != nil {
			w.prx.DeregisterReplicaIfTarget(app.Slug, index, res.EndpointURL)
		}
		if stopErr := w.mgr.StopReplica(app.Slug, index); stopErr != nil {
			slog.Warn("watcher: stop unpersisted restarted replica failed", "slug", app.Slug, "index", index, "err", stopErr)
		}
		w.mu.Lock()
		w.attempts[k]++
		w.scheduleBackoffLocked(k, w.attempts[k])
		w.mu.Unlock()
		return
	}

	// Successful restart — reset backoff state for this replica. The slot is
	// healed, so its loss episode (if any) is over too.
	w.mu.Lock()
	delete(w.attempts, k)
	delete(w.nextRetry, k)
	delete(w.lostForgiven, k)
	w.mu.Unlock()
	w.recordRestart()
}

// scheduleBackoffLocked sets the next retry time for k using exponential backoff
// (2^(attempt-1) seconds, capped at 5 minutes). The caller must hold w.mu.
func (w *Watcher) scheduleBackoffLocked(k replicaKey, attempt int) {
	delaySec := 1 << uint(attempt-1)
	if delaySec > 5*60 {
		delaySec = 5 * 60
	}
	w.nextRetry[k] = time.Now().Add(time.Duration(delaySec) * time.Second)
}

// reconcileStatuses is the sole running<->degraded authority. It runs over
// running+degraded apps and reconciles each app's status against its real
// replica health, consistent with "UpdateAppStatus is soft state — the watchdog
// reconciles". apps and repMap are the tick's shared snapshot fetched once in
// runOnce (see its comment for why the replica map is refetched per phase).
func (w *Watcher) reconcileStatuses(apps []*db.App, repMap map[int64][]*db.Replica) {
	for _, app := range apps {
		release, ok := w.tryAppLease(app.Slug)
		if !ok {
			continue
		}
		fresh, err := w.store.GetAppBySlug(app.Slug)
		if err != nil {
			release()
			continue
		}
		reps, err := w.store.ListReplicas(fresh.ID)
		if err != nil {
			release()
			continue
		}
		w.reconcileAppStatus(fresh, reps)
		release()
	}
}

// reconcileAppStatus is isolation-aware: a multiplex app is running iff every
// desired slot is running, while an elastic app with a successful deployment
// is healthy with zero demand-driven workers. It only moves an app between
// running and degraded; it never touches hibernated/deploying/stopped apps.
// reps is the app's current multiplex replica snapshot.
func (w *Watcher) reconcileAppStatus(app *db.App, reps []*db.Replica) {
	if app.Status != "running" && app.Status != "degraded" {
		return
	}
	// Elastic apps are demand-driven and intentionally have no durable replica
	// rows. Their healthy idle state is an empty worker pool, so applying the
	// multiplex replica-count rule below would mechanically mark every grouped
	// or per-session app degraded. Worker spawn failures are surfaced by the
	// elastic admission path; replica rows are not a health signal here.
	isolation := w.servingIsolation(app)
	if isolation == "unknown" {
		return
	}
	if isElasticIsolation(isolation) {
		// Producer quarantine removes the whole pool. Elastic apps have no
		// durable slots for replica healing, so restore demand-driven routing
		// once compatibility is repaired, including on single-node hosts.
		if blocked, err := w.store.ServingStartQuarantined(app.ID); err != nil || blocked {
			return
		}
		if pools, ok := w.prx.(interface {
			ServingMode(string) (config.WorkerIsolationMode, bool)
		}); ok {
			if _, exists := pools.ServingMode(app.Slug); !exists {
				w.configureProxyPool(app, isolation)
				w.prx.ReconcileElasticWarmSpares(app.Slug)
			}
		}
		// Preserve a real deploy/restore failure. The special case below only
		// repairs the false replica-derived degradation of a successfully deployed
		// demand-driven app; it must not erase an independent failure signal.
		if app.Status == "degraded" && (app.LastDeploymentStatus == db.DeploymentFailed || app.LastError != "") {
			return
		}
		if app.Status != "running" {
			if err := w.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
				warnApp("watcher: reconcile elastic app status failed", app.Slug, err)
			}
		}
		return
	}
	running, warm := 0, 0
	downIdx := -1
	for _, r := range reps {
		if r.Index >= app.Replicas {
			continue
		}
		switch {
		case r.Status == db.ReplicaStatusRunning:
			running++
		case r.DesiredState == db.ReplicaDesiredWarm:
			// Warm victims are deliberately stopped capacity, not failures.
			warm++
		default:
			// A down slot that is neither running nor an intentional warm victim:
			// remember one for the crash diagnostic below.
			if downIdx < 0 {
				downIdx = r.Index
			}
		}
	}
	// Nothing is healthy, nothing is intentionally warm, and the restart budget
	// for every slot is spent: the app is down with no recovery in flight. That
	// is "crashed" (a terminal, operator-actionable state), not merely "degraded"
	// (partially up, still self-healing). Record the reason so the dashboard and
	// proxy can show it with a Restart action instead of an endless spinner. The
	// app leaves the reconcilable set, so the watcher stops here until a restart.
	if running == 0 && warm == 0 && downIdx >= 0 && w.allReplicasExhausted(app.Slug, app.Replicas) {
		reason := w.crashReason(app.Slug, downIdx, nil, derefIntOr0(app.MemoryLimitMB))
		if reason == "" {
			reason = "all replicas crashed and the restart budget is exhausted"
		}
		if err := w.store.MarkAppCrashed(app.Slug, reason); err != nil {
			warnApp("watcher: mark crashed failed", app.Slug, err)
		}
		w.auditAppCrashed(app.Slug, reason)
		return
	}
	want := "running"
	if running < app.Replicas-warm {
		want = "degraded"
	} else {
		// Fully healthy: clear any spent restart budget so a later crash gets a
		// fresh set of retries. RestartMaxAttempts counts CONSECUTIVE crashes, so a
		// stretch of health resets the counter. This covers recovery via any path
		// (manual restart, redeploy, self-heal), not just the in-watchdog restart.
		w.clearRestartBudget(app.Slug, app.Replicas)
	}
	if want != app.Status {
		if err := w.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: want}); err != nil {
			slog.Warn("watcher: reconcile app status failed", "slug", app.Slug, "want", want, "err", err)
		}
	}
}

// clearRestartBudget forgets the crash-restart attempts and backoff for every
// slot of an app, giving it a fresh retry budget. Called when the app is fully
// healthy again.
func (w *Watcher) clearRestartBudget(slug string, replicas int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := 0; i < replicas; i++ {
		k := replicaKey{slug, i}
		delete(w.attempts, k)
		delete(w.nextRetry, k)
		delete(w.lostForgiven, k)
	}
}

// reviveWorkerLossCrashedApps returns apps that were terminalized as crashed
// while holding lost replicas to the degraded (reconcilable) state. That
// combination means the restart budget was spent against a dying worker
// (deploy attempts to a dead-but-not-yet-swept worker fail like app faults)
// rather than against the app itself: a crashed app's own replicas end up
// crashed, not lost, because loss requires a worker death. Without the revive
// the app is stranded forever - crashed apps are outside ListReconcilableApps,
// so the lost slots are never re-placed.
func (w *Watcher) reviveWorkerLossCrashedApps() {
	apps, err := w.store.ListCrashedAppsWithLostReplicas()
	if err != nil {
		slog.Warn("watcher: list crashed apps with lost replicas failed", "err", err)
		return
	}
	for _, app := range apps {
		if w.appOperationInFlight(app.Slug) {
			continue
		}
		release, ok := w.tryAppLease(app.Slug)
		if !ok {
			continue
		}
		// Refetch under the lease: the listing ran before it, so every gate
		// in the revive (elastic isolation, activation fence, the pool bound
		// on app.Replicas) must judge the row as it is now, not the listing
		// snapshot. A settings change landing in that window (say multiplex
		// to per_session) would otherwise pass the stale elastic gate and
		// boot a durable replica the app must not have - ReviveCrashedApp's
		// CAS guards only the status.
		fresh, err := w.store.GetAppBySlug(app.Slug)
		if err != nil || fresh.Status != "crashed" {
			release()
			continue
		}
		w.reviveIfHealable(fresh)
		release()
	}
}

// reviveIfHealable revives one crashed app, but only when at least one of its
// lost replicas is actually healable right now - in the current replica pool
// and on a tier with a healthy worker (the same gate reconcileReplicas applies
// before re-placing a lost row) - and that slot's loss episode has not already
// been forgiven (once per episode, see the funded gate below). Reviving on an unhealable lost row would
// trade a stable terminal state for a degraded app that makes no progress,
// and would keep undoing any terminalization a crash-looping sibling slot
// earns; instead the crashed state stands until a healthy worker exists, and
// the tick after that revives and heals together. The forgotten budget and
// crash-loop counters are the LOST slots' only: a lost slot's spent budget
// was burned against the dying worker, but a crashed sibling's verdict is its
// own and survives the revive, so a persistent lost row can never fund extra
// restarts of a genuinely broken replica.
//
// An app terminalized by a runtime crash loop whose worker later dies is
// revived too, on purpose: a crash loop caused by the failing worker itself
// (OOM, disk) is indistinguishable here from an app fault, and refusing to
// revive would strand the worker-caused kind forever. The trade is bounded:
// the revive is funded by that one worker-death event (the heal consumes the
// lost rows, and a further revive needs another death), and a genuine app
// fault re-terminalizes within the restart budget on the new worker. The
// crash verdict being cleared is logged so the prior diagnosis survives in
// the operator's history. The caller holds the app lease.
func (w *Watcher) reviveIfHealable(app *db.App) {
	// Elastic apps are demand-driven with no durable replica pool, so a lost
	// row on a crashed elastic app is a stale multiplex-era leftover (an
	// isolation change on a non-running app neither redeploys nor clears
	// replica rows). Reviving from it would flip a terminal crashed state to
	// reconcilable with no healing event behind it and hand reconcileReplicas
	// a row that boots a durable replica the app must not have.
	if w.servingIsolation(app) != "multiplex" {
		return
	}
	// A durable schedule activation survives a crash as repairing and reclaims
	// the runtime when it resumes, so while one is in flight the app's status
	// and replica rows are the activation's to mutate, same as every other
	// watcher runtime path. Reviving here would hand the activation a degraded
	// app whose pool it believes it owns; the crashed state stands until the
	// activation resolves, and the tick after that revives.
	if w.activationOwnsRuntime(app, "crashed-app revival") {
		return
	}
	repMap, err := w.store.ListReplicasForApps([]int64{app.ID})
	if err != nil {
		warnApp("watcher: list replicas for revive failed", app.Slug, err)
		return
	}
	var lostSlots []int
	var healableSlots []int
	for _, r := range repMap[app.ID] {
		if r.Index >= app.Replicas || r.Status != db.ReplicaStatusLost {
			continue
		}
		lostSlots = append(lostSlots, r.Index)
		if w.tierHealthy != nil && w.tierHealthy(r.Tier) {
			healableSlots = append(healableSlots, r.Index)
		}
	}
	// The revive must be funded by a healable slot whose loss episode has not
	// had its forgiveness yet. A forgiven slot already received this episode's
	// one budget grant (a prior revive, or a fromLost drive while the app was
	// still degraded); re-funding from it would let an app whose failed heal
	// cannot even persist its crash (the rows stay lost, the app
	// re-terminalizes) cycle crashed -> degraded -> crashed with a fresh
	// budget every time - the same unbounded retry restartSlotLocked's
	// once-per-episode forgiveness exists to prevent. The crashed state then
	// stands until a new worker death opens a new episode, or an operator
	// restarts the app.
	funded := false
	w.mu.Lock()
	for _, i := range healableSlots {
		if !w.lostForgiven[replicaKey{app.Slug, i}] {
			funded = true
			break
		}
	}
	w.mu.Unlock()
	if !funded {
		return
	}
	// Normalize BEFORE the revive, and only revive when every rewrite landed.
	// Reviving first would make a failed sibling rewrite unretryable: the app
	// is no longer crashed, so this reviver never selects it again, and the
	// stale running row becomes exactly the permanent debris the normalization
	// exists to clear. Rewriting first is safe on its own: the rows are dead
	// runtimes on a crashed app the reconciler does not drive, so if the
	// revive then fails or loses its CAS the rows merely state that fact, and
	// a retried normalization skips them (no longer running).
	if err := w.normalizeStoppedSiblings(app, repMap[app.ID]); err != nil {
		warnApp("watcher: revive deferred; sibling normalization failed", app.Slug, err)
		return
	}
	revived, err := w.store.ReviveCrashedApp(app.Slug)
	if err != nil {
		warnApp("watcher: revive crashed app failed", app.Slug, err)
		return
	}
	if !revived {
		return
	}
	// Terminalization deregistered the app's entire proxy pool; restore it
	// before the same-tick reconcile heals the lost slots, since RunReplica
	// requires the pool size to be set before it can register a booted
	// replica. This also re-registers any replica the process manager still
	// runs: a sibling whose Stop failed during terminalization is live with a
	// running row (normalizeStoppedSiblings skips live runtimes) and lost its
	// route with the pool.
	w.restoreProxyPool(app, "multiplex")
	w.mu.Lock()
	for _, i := range lostSlots {
		k := replicaKey{app.Slug, i}
		if w.lostForgiven[k] {
			// This slot's loss episode already had its one grant; the budget
			// it re-spent is the recorded verdict against it and survives a
			// revive funded by a sibling's fresh episode.
			continue
		}
		delete(w.attempts, k)
		delete(w.nextRetry, k)
		delete(w.crashCount, k)
		delete(w.lastCrash, k)
		// The revive is this loss episode's forgiveness; the drive that
		// follows must not forgive again if a failed re-placement cannot
		// persist its crash and the row stays lost (see lostForgiven).
		w.lostForgiven[k] = true
	}
	w.mu.Unlock()
	slog.Info("watcher: revived crashed app with lost replicas",
		"slug", app.Slug, "lostSlots", len(lostSlots), "clearedError", app.LastError)
}

func (w *Watcher) configureFixedProxyPool(app *db.App) {
	if w.servingIsolation(app) != "multiplex" {
		return
	}
	w.configureProxyPool(app, "multiplex")
}

func (w *Watcher) configureProxyPool(app *db.App, isolation string) {
	w.prx.SetPoolAppID(app.Slug, app.ID)
	w.prx.SetPoolSize(app.Slug, app.Replicas)
	w.prx.SetPoolCap(app.Slug, deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, w.cfg.DefaultMaxSessionsPerReplica))
	w.prx.SetPoolIdentityHeaders(app.Slug, deploy.ResolveIdentityHeaders(app.IdentityHeaders, w.cfg.IdentityHeadersGlobal))
	w.prx.SetPoolMode(app.Slug, config.WorkerIsolationMode(isolation), app.WorkerGroupedSize, app.WorkerMaxWorkers)
	w.prx.SetPoolWarmSpares(app.Slug, app.WorkerWarmSpares)
}

// restoreProxyPool rebuilds the proxy-side routing state of an app whose pool was
// removed while replicas still run: by crash-loop terminalization
// (handleCrashedLocked deregisters the app's whole pool), or by a failed
// sleep. The configuration mirrors what wake sets, so the healing deploys
// that follow can register their replicas; live replicas the process manager
// still holds are re-registered directly, because in a single-node deployment
// nothing else re-creates their routes. Clustered deployments also converge
// pools from the DB replica table (the pool syncer); these writes derive from
// the same rows and are idempotent, so the two writers agree.
func (w *Watcher) restoreProxyPool(app *db.App, isolation string) {
	if isolation != "multiplex" {
		return
	}
	w.configureProxyPool(app, "multiplex")
	for i := 0; i < app.Replicas; i++ {
		// A signalled worker may still report running until its monitor
		// observes exit. Only a worker that refused the signal can serve.
		info, stopping, _ := w.mgr.ReplicaDrainSnapshot(app.Slug, i, 0)
		if info == nil || stopping != 0 || info.Status != process.StatusRunning {
			continue
		}
		target := info.EndpointURL
		if target == "" && info.Port > 0 {
			target = fmt.Sprintf("http://127.0.0.1:%d", info.Port)
		}
		if target == "" {
			continue
		}
		transport := w.mgr.TransportForWorker(info.Tier, info.WorkerID)
		if err := w.prx.RegisterReplica(app.Slug, info.Index, target, transport, info.DeploymentID, app.ID); err != nil {
			slog.Warn("watcher: re-register live replica failed",
				"slug", app.Slug, "index", info.Index, "err", err)
		}
	}
}

// normalizeStoppedSiblings rewrites as crashed every replica row of an app
// about to be revived that claims to be running but has no live runtime behind
// it. Crash-loop terminalization (handleCrashedLocked) stops the whole pool via
// mgr.Stop and deregisters the proxy, but touches no sibling replica rows, so
// siblings that were healthy at that moment keep status running with dead
// processes. Left alone past a revive they are unreachable debris: the
// reconciler only drives crashed and lost rows, reconcileAppStatus counts them
// as healthy (a false running verdict for an app whose real capacity is lower),
// and in clustered mode the pool syncer keeps routing to their dead endpoints.
// Rewriting them as crashed hands them to the ordinary crashed-row heal path in
// the same tick as the revive, under their own surviving restart budget.
// RecordReplicaCrash preserves the placement identity, so the duplicate-start
// fence still sees the old PID if the terminalization stop never actually
// landed. Returns the first rewrite error so the caller can hold the revive
// back: this runs only while the app is still crashed, and a revive is only
// safe once every dead sibling is reachable by the reconciler.
func (w *Watcher) normalizeStoppedSiblings(app *db.App, reps []*db.Replica) error {
	live := make(map[replicaKey]bool)
	for _, info := range w.mgr.All() {
		switch info.Status {
		case process.StatusStarting, process.StatusRunning, process.StatusSuspended:
			live[replicaKey{info.Slug, info.Index}] = true
		}
	}
	for _, r := range reps {
		if r.Index >= app.Replicas || r.Status != db.ReplicaStatusRunning {
			continue
		}
		if live[replicaKey{app.Slug, r.Index}] {
			continue
		}
		if err := w.store.RecordReplicaCrash(db.UpsertReplicaParams{
			AppID: app.ID, Index: r.Index,
			Reason: "runtime stopped when the app was terminalized; re-placing after revive",
		}); err != nil {
			return fmt.Errorf("normalize stopped sibling %d: %w", r.Index, err)
		}
	}
	return nil
}

// allReplicasExhausted reports whether every replica slot of an app has spent its
// crash-restart budget (so the watchdog will not restart any of them). A slot
// with no recorded attempts is not exhausted, so a transient single-tick dip in
// the running count never trips it.
func (w *Watcher) allReplicasExhausted(slug string, replicas int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := 0; i < replicas; i++ {
		if w.attempts[replicaKey{slug, i}] < w.cfg.RestartMaxAttempts {
			return false
		}
	}
	return true
}

// beginIdleHibernate validates readiness as well as traffic when the proxy
// supports it. Pool synchronization can replace a generation between the idle
// snapshot and this CAS, independently of the local application lease.
func (w *Watcher) beginIdleHibernate(slug string, since time.Time) bool {
	if p, ok := w.prx.(interface{ BeginIdleHibernate(string, time.Time) bool }); ok {
		return p.BeginIdleHibernate(slug, since)
	}
	return w.prx.BeginHibernate(slug, since)
}

// idleSince uses a pool-owned clock when available. The metadata fallback is
// retained for proxy implementations without a local pool (and older adapters).
func (w *Watcher) idleSince(app *db.App) time.Time {
	if p, ok := w.prx.(interface{ IdleSince(string) time.Time }); ok {
		if since := p.IdleSince(app.Slug); !since.IsZero() {
			return since
		}
	}
	if since := w.prx.LastSeen(app.Slug); !since.IsZero() {
		return since
	}
	return app.UpdatedAt
}

// The unlocked check avoids taking the app lease for active pools and
// pools already at their warm floor. Only the locked check authorizes work.
func (w *Watcher) idleCandidate(app *db.App, runningCount int) (time.Time, time.Duration, bool) {
	timeout := w.cfg.HibernateTimeout
	if app.HibernateTimeoutMinutes != nil {
		timeout = time.Duration(*app.HibernateTimeoutMinutes) * time.Minute
	}
	if timeout <= 0 {
		return time.Time{}, 0, false
	}
	// IdleSince also tracks relayed sessions. Keep observing them even at
	// the floor so their final close starts a full idle window.
	since := w.idleSince(app)
	atFloor := w.warmShrink != nil && app.MinWarmReplicas > 0 && runningCount <= app.MinWarmReplicas
	return since, timeout, !atFloor && time.Since(since) >= timeout
}

func (w *Watcher) handleIdle(slug string, runningCount int) {
	observed, err := w.store.GetAppBySlug(slug)
	if err != nil {
		return
	}
	if _, _, idle := w.idleCandidate(observed, runningCount); !idle {
		return
	}
	release, ok := w.tryAppLease(slug)
	if !ok {
		return
	}
	defer release()

	// A settings edit can change the timeout or switch between parking and
	// full hibernation before the lease is acquired. A reused slug identifies
	// a different app whose workers were not in this tick's snapshot.
	app, err := w.store.GetAppBySlug(slug)
	if err != nil || app.ID != observed.ID || !isUpStatus(app.Status) {
		return
	}
	lastActivity, timeout, idle := w.idleCandidate(app, runningCount)
	if !idle {
		return
	}
	isolation := w.servingIsolation(app)
	if isolation == "unknown" || w.activationOwnsRuntime(app, "idle") {
		return
	}
	if w.cfg.Clustered && !w.peersIdle(app, timeout) {
		return
	}
	if app.MinWarmReplicas > 0 && w.warmShrink != nil {
		// An open WebSocket can outlive the timeout without a new request.
		// Parking leaves the pool attached, so BeginIdleHibernate's check
		// for open connections does not run on this path.
		// Count requests admitted during the drain as new demand.
		cutoff := time.Now()
		if !w.prx.PoolIdle(slug, timeout) {
			return
		}
		parked, err := w.warmShrink(slug, app.MinWarmReplicas)
		if parked {
			if w.warmSince == nil {
				w.warmSince = make(map[int64]time.Time)
			}
			w.warmSince[app.ID] = cutoff
		}
		if err != nil {
			warnApp("watcher: warm shrink failed", slug, err)
		}
		return
	}

	// HibernateApp can only claim a running app. A degraded app still serves
	// requests, so leave its pool attached while its replicas recover.
	if w.cfg.Clustered && app.Status != "running" {
		return
	}

	// Remove the pool only if activity has not advanced and no request is in
	// flight. A busy pool gets another chance on the next tick.
	if !w.beginIdleHibernate(slug, lastActivity) {
		return
	}
	if w.cfg.Clustered {
		w.hibernateClustered(app, isolation)
		return
	}

	_, endSpan := w.traceOp(context.Background(), "lifecycle.hibernate", slug)
	defer func() { endSpan(nil) }()

	if _, parked := w.hibernatePool(app, isolation); !parked {
		// The restored pool gets a full idle window before the next attempt.
		w.restoreProxyPool(app, isolation)
		slog.Warn("watcher: hibernate stop failed; leaving app status unchanged for retry", "slug", slug)
		return
	}
	if err := w.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "hibernated"}); err != nil {
		warnApp("watcher: persist hibernated status failed", slug, err)
	}
	w.recordTransition("hibernate")
}

// Check peers on the database clock so control-plane clock skew cannot
// make another router's active or recently used pool look idle.
func (w *Watcher) peersIdle(app *db.App, timeout time.Duration) bool {
	staleWindowSec := int64(proxy.ReplicaSessionStaleCutoff.Seconds())
	active, idleSeconds, err := w.store.AppFleetLoad(app.ID, staleWindowSec, w.cfg.InstanceID)
	if err != nil {
		warnApp("watcher: fleet load for hibernation check failed", app.Slug, err)
		return false
	}
	for _, sessions := range active {
		if sessions > 0 {
			return false
		}
	}
	return idleSeconds >= int64(timeout.Seconds())
}

// Commit the clustered transition before stopping workers so any router
// can wake the app immediately. Only the instance that wins the CAS stops it.
func (w *Watcher) hibernateClustered(app *db.App, isolation string) {
	slug := app.Slug
	won, err := w.store.HibernateApp(slug)
	if err != nil || !won {
		if err != nil {
			warnApp("watcher: hibernate CAS failed", slug, err)
		}
		// Only the winner stops workers. Reattach a detached pool only if
		// the same app is still serving, never over a competing decision.
		fresh, lookupErr := w.store.GetAppBySlug(slug)
		if lookupErr == nil && fresh.ID == app.ID && isUpStatus(fresh.Status) {
			w.restoreProxyPool(fresh, isolation)
		}
		return
	}

	_, endSpan := w.traceOp(context.Background(), "lifecycle.hibernate", slug)
	defer func() { endSpan(nil) }()

	if _, parked := w.hibernatePool(app, isolation); !parked {
		// A router may already have requested a wake. The app lease keeps the
		// wake driver out until we have restored the surviving replicas.
		if restored, err := w.store.AbortHibernate(app.ID); err != nil {
			warnApp("watcher: abort hibernate failed", slug, err)
		} else if restored {
			w.restoreProxyPool(app, isolation)
		}
		return
	}
	// Do NOT call UpdateAppStatus(hibernated) here: the DB CAS (D) already set
	// the status. Calling it again would be redundant and would unconditionally
	// overwrite any concurrent status change (e.g. an immediate wake).
	w.recordTransition("hibernate")
}

// Reserve capacity for workers the watchdog is still retrying. Once a slot
// exhausts its restart budget, a parked worker can take its place.
func (w *Watcher) pendingWarmRestarts(app *db.App, reps []*db.Replica) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	pending := 0
	for _, r := range reps {
		if r.Index < app.Replicas && r.Status == "crashed" && r.DesiredState == "running" &&
			w.attempts[replicaKey{app.Slug, r.Index}] < w.cfg.RestartMaxAttempts {
			pending++
		}
	}
	return pending
}

// handleWarmExpand restores full capacity when traffic resumes. Without
// traffic, a parked pool only needs enough workers to meet its current floor.
//
// apps and repMap are the tick's shared running+degraded snapshot fetched once
// in runOnce; the warm-shrunk subset (apps with at least one warm-parked
// replica) is derived from repMap. That check runs first because it needs no
// database access, while resolving the serving isolation does, and most apps
// have no warm-parked replica.
func (w *Watcher) handleWarmExpand(apps []*db.App, repMap map[int64][]*db.Replica) {
	if w.warmExpand == nil {
		return
	}

	for _, app := range apps {
		reps := repMap[app.ID]

		// Compute the shrink moment as the newest updated_at among warm-parked rows.
		var shrinkMoment time.Time
		for _, r := range reps {
			if r.DesiredState == db.ReplicaDesiredWarm && r.UpdatedAt.After(shrinkMoment) {
				shrinkMoment = r.UpdatedAt
			}
		}
		if shrinkMoment.IsZero() {
			delete(w.warmSince, app.ID)
			continue
		}
		if w.servingIsolation(app) != "multiplex" {
			continue
		}
		if w.hasDrainingGeneration(app.Slug) {
			continue
		}

		// Compare local requests on their own clock. A new owner that
		// inherited parked rows has only the persisted shrink time.
		since, ok := w.warmSince[app.ID]
		if !ok {
			since = shrinkMoment
		}
		shouldExpand := w.prx.LastSeen(app.Slug).After(since)
		if !shouldExpand && w.cfg.Clustered {
			// Peer activity and the parked row share the database clock.
			staleWindowSec := int64(proxy.ReplicaSessionStaleCutoff.Seconds())
			fleetLastActivity, err := w.store.AppFleetLastActivity(app.ID, staleWindowSec, w.cfg.InstanceID)
			if err != nil {
				warnApp("watcher: fleet last activity check failed", app.Slug, err)
				continue
			}
			shouldExpand = fleetLastActivity != nil && *fleetLastActivity > shrinkMoment.Unix()
		}

		if !shouldExpand {
			if app.MinWarmReplicas > 0 && w.reconcileWarmFloor != nil {
				if err := w.reconcileWarmFloor(app, reps, w.pendingWarmRestarts(app, reps)); err != nil {
					warnApp("watcher: warm floor recovery failed", app.Slug, err)
				}
			}
			continue
		}

		if _, err := w.warmExpand(app.Slug); err != nil {
			warnApp("watcher: warm expand failed", app.Slug, err)
		}
	}
}

// WakeTrigger is the callback wired on the proxy as the wake trigger. It runs
// on EVERY instance (active and standby alike). It issues the BeginWake CAS
// (hibernated->waking) so the DB state reflects the wake intent regardless of
// which instance holds the lease. If this instance is the active owner, it also
// drives the wake inline via driveWakingApp; a standby leaves the app in the
// 'waking' state for the active's runOnce reconciler to pick up.
//
// An app that another operation holds, on its way to sleep for example, is woken
// when that operation ends (see wakeLease).
//
// When the BeginWake CAS fails because the app is already running (not
// hibernated), the trigger checks whether any warm-parked replicas exist and
// calls warmExpand immediately. This drives the burst-expand path: a request
// shed with ReasonPoolDegraded fires this trigger so the warm-shrunk pool is
// restored without waiting for the next tick. Duplicate triggers are safe
// because warmExpand is idempotent and deploy-lock-guarded.
//
// ctx is the triggering request's context; only its span context is used, so
// the lifecycle.wake span nests under the request's /app span. A standby only
// records the intent, so a wake the active later drives is not parented on the
// standby's request.
func (w *Watcher) WakeTrigger(ctx context.Context, slug string) {
	release, ok := w.wakeLease(slug)
	if !ok {
		return
	}
	won, err := w.store.BeginWake(slug)
	release()
	if err != nil {
		warnApp("watcher: begin wake failed", slug, err)
		return
	}
	if !won {
		// The app is not hibernated (running, degraded, or another caller
		// already won the CAS). Check for warm-parked replicas and expand
		// immediately if any exist.
		if w.warmExpand == nil {
			return
		}
		// In-flight guard: a pool-degraded 503 burst fires this trigger from
		// many goroutines simultaneously. Only the first winner proceeds to
		// the store reads and warmExpand call; the rest return immediately so
		// the burst does not generate N×(GetAppBySlug+ListReplicas+warmExpand).
		w.mu.Lock()
		if w.expandingWarm[slug] {
			w.mu.Unlock()
			return
		}
		w.expandingWarm[slug] = true
		w.mu.Unlock()

		defer func() {
			w.mu.Lock()
			delete(w.expandingWarm, slug)
			w.mu.Unlock()
		}()

		app, err := w.store.GetAppBySlug(slug)
		if err != nil {
			return // app not found or DB error; safe to skip
		}
		reps, err := w.store.ListReplicas(app.ID)
		if err != nil {
			warnApp("watcher: wake trigger: list replicas failed", slug, err)
			return
		}
		for _, r := range reps {
			if r.DesiredState == db.ReplicaDesiredWarm {
				if _, err := w.warmExpand(slug); err != nil {
					warnApp("watcher: wake trigger: warm expand failed", slug, err)
				}
				return
			}
		}
		return
	}
	// Only the active owner drives the wake inline. A standby leaves the
	// app in 'waking'; the active's runOnce reconciler drives it on the next
	// tick (clustered-gated).
	if !w.owner() {
		return
	}
	w.driveWakingApp(spanParent(ctx), slug, "request")
}

const (
	// minWakeLeaseWait covers a visitor on the loading page, which asks again
	// every few seconds.
	minWakeLeaseWait = 5 * time.Second
	wakeLeasePoll    = 25 * time.Millisecond
)

// wakeLease takes the app's lock for a wake request, waiting for an operation
// that holds it. The app can be on its way to sleep: its pool is gone, so the
// visitor's request misses, but only the end of that operation makes it an app
// that can be woken. One request per app waits; it returns ok=false for the
// others, whose visitors are served by the same wake.
func (w *Watcher) wakeLease(slug string) (release func(), ok bool) {
	try := func() (func(), bool) {
		if w.appOperationInFlight(slug) {
			return nil, false
		}
		return w.tryAppLease(slug)
	}
	if release, ok = try(); ok || w.tryAppOperation == nil {
		return release, ok
	}

	w.mu.Lock()
	_, waiting := w.wakeWaiting[slug]
	w.wakeWaiting[slug] = time.Now().Add(w.wakeLeaseWait)
	w.mu.Unlock()
	if waiting {
		return nil, false
	}
	for {
		time.Sleep(wakeLeasePoll)
		w.mu.Lock()
		if w.stopping || time.Now().After(w.wakeWaiting[slug]) {
			delete(w.wakeWaiting, slug)
			w.mu.Unlock()
			return nil, false
		}
		w.mu.Unlock()
		if release, ok = try(); ok {
			w.mu.Lock()
			delete(w.wakeWaiting, slug)
			w.mu.Unlock()
			return release, true
		}
	}
}

// spanParent keeps only ctx's span context: a wake outlives the request that
// triggered it, so it must never inherit that request's cancellation or
// deadline, only its place in the trace.
func spanParent(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(context.Background(), trace.SpanContextFromContext(ctx))
}

// driveWakingApp deploys all replicas for a slug that is already in the
// 'waking' DB state (the BeginWake CAS was already won by the caller or a peer).
// It MUST NOT call BeginWake itself. An in-memory guard prevents two concurrent
// calls from spawning duplicate deploys for the same slug within this process;
// the DB BeginWake CAS guards across processes.
//
// parent positions the lifecycle.wake span in a trace (it must carry no
// cancellation for request wakes); startup uses the owner's cancellation.
// trigger names what started the wake ("request", "reconcile", or "startup")
// and is recorded as shinyhub.wake.trigger.
func (w *Watcher) driveWakingApp(parent context.Context, slug, trigger string) <-chan struct{} {
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		// We are shutting down; revert so a successor wakes it.
		if aerr := w.store.AbortWake(slug); aerr != nil {
			warnApp("watcher: abort wake on shutdown failed", slug, aerr)
		}
		return nil
	}
	if w.driving[slug] {
		// Another goroutine within this process is already driving this wake.
		// The DB CAS prevents a second process from racing us, so this is safe
		// to skip entirely.
		w.mu.Unlock()
		return nil
	}
	w.driving[slug] = true
	w.wakeWG.Add(1)
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			w.mu.Lock()
			delete(w.driving, slug)
			w.mu.Unlock()
			w.wakeWG.Done()
		}()
		release, ok := w.tryAppLease(slug)
		if !ok {
			// Keep the durable waking intent. The next owner tick retries it after
			// the conflicting deploy/activation releases the app mutex.
			return
		}
		defer release()

		ctx, endSpan := w.traceOp(parent, "lifecycle.wake", slug, attribute.String("shinyhub.wake.trigger", trigger))
		var opErr error
		defer func() { endSpan(opErr) }()

		// finalized is set once the wake reaches a stable terminal state (running,
		// or the app's intent was changed out from under us by a concurrent
		// stop/delete). Until then, the deferred guard reverts waking ->
		// hibernated so the app is NEVER left stuck in the transient waking state -
		// including on a panic. AbortWake is a conditional CAS (only acts while
		// status is still waking), so it never clobbers a newer intent.
		finalized := false
		// elasticPoolConfigured records that this wake gave the proxy an
		// elastic pool for the app.
		elasticPoolConfigured := false
		defer func() {
			r := recover()
			if r != nil {
				opErr = fmt.Errorf("wake panicked: %v", r)
				slog.Error("watcher: wake panicked", "slug", slug, "panic", r)
			}
			if !finalized {
				// An elastic pool routes requests to on-demand spawns, which are
				// refused for an app that is not running. Left behind on a
				// hibernated app it would keep every later request off the wake
				// path, so it goes before the status reverts.
				if elasticPoolConfigured {
					w.prx.Deregister(slug)
				}
				if aerr := w.store.AbortWake(slug); aerr != nil {
					warnApp("watcher: abort wake failed", slug, aerr)
				}
			}
			// A Fatal still reverts the wake first, then keeps unwinding so the
			// process exits.
			safego.RepanicFatal(r)
		}()

		app, err := w.store.GetAppBySlug(slug)
		if err != nil {
			opErr = err
			return
		}
		if app.Status != "waking" {
			// A concurrent stop/delete changed the app's intent after we won the
			// CAS. Abandon the wake and preserve the newer status (do not revert).
			finalized = true
			return
		}
		if quarantined, qerr := w.store.ServingStartQuarantined(app.ID); qerr != nil || quarantined {
			opErr = qerr
			return
		}
		releaseConsumerBoot, gateErr := w.consumerBootGate(app.ID)
		if gateErr != nil {
			opErr = gateErr
			return
		}
		defer releaseConsumerBoot()
		if quarantined, qerr := w.store.ServingStartQuarantined(app.ID); qerr != nil || quarantined {
			opErr = qerr
			return
		}
		current, err := w.store.GetServingDeployment(app.ID)
		if err != nil {
			opErr = err
			return
		}

		resolvedIso, isolationErr := w.prepareColdIsolation(app)
		if isolationErr != nil {
			opErr = isolationErr
			return
		}
		w.configureProxyPool(app, resolvedIso)
		elasticPoolConfigured = isElasticIsolation(resolvedIso)

		// Phase 1: elastic apps (grouped or per_session) are demand-driven. Skip
		// the replica boot loop; FinishWake transitions the app to running and
		// the proxy pool is ready to spawn workers on first request.
		if !isElasticIsolation(resolvedIso) {
			deploymentID := current.ID
			// Replicas persisted as suspended take the warm Resume path; the rest
			// (and any resume failure) cold-boot. Reading the rows once here keeps the
			// per-replica goroutines lock-free.
			suspendedByIdx := make(map[int]bool)
			existingByIdx := make(map[int]bool)
			if reps, lerr := w.store.ListReplicas(app.ID); lerr == nil {
				for _, r := range reps {
					existingByIdx[r.Index] = true
					if r.Status == db.ReplicaStatusSuspended {
						suspendedByIdx[r.Index] = true
					}
				}
			} else {
				warnApp("watcher: list replicas for wake failed", slug, lerr)
				if trigger == "startup" {
					opErr = lerr
					return
				}
			}
			bootCount := app.Replicas
			var bootSlots chan struct{}
			if trigger == "startup" {
				bootCount = min(app.Replicas, app.MinWarmReplicas)
				if app.AutoscaleEnabled {
					bootCount = min(app.Replicas, max(bootCount, app.AutoscaleMinReplicas))
				}
				if bootCount < 1 {
					return
				}
				// Preserve runtime identity for suspended surplus slots, while making
				// the ordinary burst-expansion path own this parked capacity.
				for i := bootCount; i < app.Replicas; i++ {
					var err error
					if existingByIdx[i] {
						err = w.store.SetReplicaDesiredState(app.ID, i, db.ReplicaDesiredWarm)
					} else {
						err = w.store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: i, Status: "stopped", DesiredState: db.ReplicaDesiredWarm})
					}
					if err != nil {
						opErr = err
						return
					}
				}
				bootSlots = make(chan struct{}, 4)
			}
			var wg sync.WaitGroup
			var started atomic.Int32
			var persistenceFailed atomic.Bool
			var cleanupNeeded atomic.Bool
			var firstFailure atomic.Pointer[wakeReplicaFailure]
			var startedMu sync.Mutex
			var startedReplicas []startedWakeReplica
			fenced := 0
			for i := 0; i < bootCount; i++ {
				if w.isPendingStop(replicaKey{slug, i}) {
					fenced++
					// A confirmed-stop retry still owns this slot (queued by an
					// earlier crash, or by this same cleanup below on a previous
					// wake attempt); starting a new process here could race the
					// retry and double-run the index. The retry loop dequeues it
					// once confirmed, and a later wake tick picks the index back up.
					continue
				}
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					if bootSlots != nil {
						select {
						case bootSlots <- struct{}{}:
						case <-ctx.Done():
							return
						}
						defer func() { <-bootSlots }()
						if ctx.Err() != nil {
							return
						}
					}
					res, consumerBooted, err := w.wakeReplica(ctx, slug, current.BundleDir, idx, suspendedByIdx[idx])
					if err != nil {
						slog.Warn("wake replica failed", "slug", slug, "idx", idx, "err", err)
						firstFailure.CompareAndSwap(nil, &wakeReplicaFailure{index: idx, err: err})
						return
					}
					// The replica is now live in the manager. A panic anywhere
					// from here through started.Add(1) below must not leave it
					// untracked: recover before anything else, and capture enough
					// identity up front (incarnation + PID) that cleanup can stop
					// it with confirmed semantics even if the panic lands before
					// persistence below ever runs.
					defer func() {
						if r := recover(); r != nil {
							safego.RepanicFatal(r)
							slog.Error("watcher: wake replica panicked after start",
								"slug", slug, "idx", idx, "panic", r, "stack", string(debug.Stack()))
							firstFailure.CompareAndSwap(nil, &wakeReplicaFailure{index: idx, err: fmt.Errorf("panic: %v", r)})
							cleanupNeeded.Store(true)
						}
					}()
					if gen, pid, ok := w.mgr.ReplicaIncarnation(slug, idx); ok {
						runID := w.replicaLogRunID(slug, idx, pid)
						startedMu.Lock()
						startedReplicas = append(startedReplicas, startedWakeReplica{
							index: idx, incarnation: gen, pid: pid, logRunID: runID,
							row: db.ReplicaRuntimeIdentity{
								PID: res.PID, Port: res.Port, EndpointURL: res.EndpointURL,
								WorkerID: res.WorkerID, DeploymentID: deploymentID,
							},
						})
						startedMu.Unlock()
					}
					if w.testPanicAfterWakeStart != nil {
						w.testPanicAfterWakeStart(idx)
					}
					pid, port := res.PID, res.Port
					if err := w.store.UpsertReplica(db.UpsertReplicaParams{
						AppID:               app.ID,
						Index:               idx,
						PID:                 &pid,
						Port:                &port,
						Status:              "running",
						Provider:            res.Provider,
						Tier:                res.Tier,
						EndpointURL:         res.EndpointURL,
						WorkerID:            res.WorkerID,
						AppVersion:          current.Version,
						DesiredState:        "running",
						DeploymentID:        &deploymentID,
						StartupPeakRSSBytes: res.StartupPeakRSSBytes,
						ConsumerBooted:      consumerBooted,
					}); err != nil {
						slog.Warn("watcher: persist woken replica failed", "slug", slug, "index", idx, "err", err)
						persistenceFailed.Store(true)
						return
					}
					started.Add(1)
				}(i)
			}
			wg.Wait()
			if persistenceFailed.Load() || cleanupNeeded.Load() {
				if persistenceFailed.Load() {
					opErr = errors.New("persist woken consumer provenance")
				} else {
					opErr = errors.New("wake panicked after starting a replica")
				}
				w.prx.Deregister(slug)
				w.stopStartedWakeReplicas(slug, app.ID, startedReplicas)
				return
			}
			if started.Load() == 0 && fenced > 0 && firstFailure.Load() == nil {
				// Every slot this wake could try is fenced by a pending stop, so
				// nothing booted but nothing failed either. Leave the wake
				// unfinalized: the deferred guard reverts the app to hibernated,
				// and a later wake boots the slots once the retry loop confirms
				// the stops.
				opErr = errors.New("wake deferred: every replica slot has a stop pending confirmation")
				slog.Info("watcher: wake deferred; replica stops pending confirmation", "slug", slug, "fenced", fenced)
				return
			}
			if started.Load() == 0 {
				if ctx.Err() != nil {
					opErr = ctx.Err()
					return
				}
				// No replica came up. Reverting silently to hibernated (the deferred
				// guard's default) would make the wake retry forever against a bundle
				// that can never boot, with no signal anywhere an operator would look.
				// Record it as crashed instead, exactly like the steady-state
				// exhausted-restart-budget path below: last_error carries the boot
				// error plus the log tail, and the audit log gets an app_crashed
				// entry. Only do this while the app is still the one we started
				// waking; a concurrent stop/delete already recorded its own newer
				// intent and must not be overwritten with "crashed".
				if cur, gerr := w.store.GetAppBySlug(slug); gerr == nil && cur.Status == "waking" {
					var bootErr error
					idx := 0
					if f := firstFailure.Load(); f != nil {
						bootErr, idx = f.err, f.index
					}
					reason := w.crashReason(slug, idx, bootErr, derefIntOr0(app.MemoryLimitMB))
					if reason == "" {
						reason = "wake failed: no replica could start"
					}
					if err := w.store.MarkAppCrashed(slug, reason); err != nil {
						warnApp("watcher: mark crashed after wake failure failed", slug, err)
					} else {
						finalized = true
					}
					w.auditAppCrashed(slug, reason)
				}
				return
			}
		}
		if isElasticIsolation(resolvedIso) {
			w.prx.ReconcileElasticWarmSpares(slug)
		}
		// Finalize waking -> running via a conditional CAS. If a concurrent
		// stop/delete moved the app off waking during the deploy, FinishWake wins
		// 0 rows and we leave their newer status (the deferred guard's AbortWake is
		// also conditional, so it is a no-op in that case). On a DB error we leave
		// !finalized so the guard reverts to a stable terminal state.
		woke, ferr := w.store.FinishWake(slug)
		if ferr != nil {
			opErr = ferr
			warnApp("watcher: finish wake failed", slug, ferr)
			return
		}
		finalized = true
		if woke {
			w.recordTransition("wake")
			return
		}
		// FinishWake lost: a concurrent stop/delete moved the app off "waking"
		// while this wake was deploying, so it left live replicas behind for an
		// app the operator no longer wants running. Tear down the replicas this
		// wake started (idempotent with the operator's own teardown) when the
		// current intent is stopped/deleting, or when the app row is already gone
		// (a delete that finished). The status gate avoids killing replicas of an
		// app that was stopped then re-started during the wake window. (The fully
		// race-free fix is a shared per-slug lifecycle lock between the API
		// mutators and the watcher; that is a broader hardening that also covers
		// crash-restart.)
		tearDownStarted := func(reason string) {
			slog.Info("watcher: wake superseded; stopping replicas it started", "slug", slug, "reason", reason)
			w.prx.Deregister(slug)
			if serr := w.mgr.Stop(slug); serr != nil {
				warnApp("watcher: stop superseded-wake replicas failed", slug, serr)
			}
		}
		cur, gerr := w.store.GetAppBySlug(slug)
		switch {
		case errors.Is(gerr, db.ErrNotFound):
			tearDownStarted("deleted")
		case gerr == nil && (cur.Status == "stopped" || cur.Status == "deleting" || cur.Status == "crashed"):
			tearDownStarted(cur.Status)
		}
	}()
	return done
}
