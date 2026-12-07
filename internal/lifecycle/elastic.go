package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/safego"
)

// defaultElasticHealthTimeout is the readiness deadline allowed for a
// demand-spawned elastic worker. 60 seconds is generous for a pre-built venv
// (no uv sync here) while keeping the loading-page wait bounded.
const defaultElasticHealthTimeout = 60 * time.Second

// ElasticSpawner holds the dependencies for spawning and terminating elastic
// workers on demand. Construct once in main.go and wire its methods into the
// proxy callbacks:
//
//	spawner := &lifecycle.ElasticSpawner{...}
//	prx.SetSpawnFunc(func(slug string, slotID int) { go spawner.Spawn(slug, slotID) })
//	prx.SetTerminateFunc(spawner.Terminate)
type ElasticSpawner struct {
	Store               *db.Store
	Manager             *process.Manager
	Proxy               *proxy.Proxy
	RuntimeCfg          config.RuntimeConfig
	StartupSampler      process.Sampler
	CheckLaunchCapacity func(*db.App) error

	// HealthCheck is an optional override for the per-worker readiness probe.
	// When nil the default HTTP poller (waitElasticHealthy) is used.
	// Set in tests to skip real HTTP polling.
	HealthCheck func(endpointURL string, timeout time.Duration, transport http.RoundTripper) error

	// TerminateHook is called at the start of every Terminate invocation. Nil
	// in production; set in tests to count or observe termination calls.
	TerminateHook func(slug string, slotID int)
	// WarmRetryDelay optionally overrides the warm-spare retry backoff. Nil in
	// production; tests use a short deterministic delay.
	WarmRetryDelay func(attempt int) time.Duration
	// AcquireConsumerBootGate serializes startup-data reads with designated
	// schedule publishers. Nil is safe only when no jobs manager is configured.
	AcquireConsumerBootGate func(appID int64) (func(), error)
	// AcquireAppOperation serializes spawn/resume with deploy teardown and
	// promotion. While it is nil no worker is spawned, resumed or expired; a
	// spawner with no other lifecycle actor passes NoAppOperationFence.
	AcquireAppOperation func(slug string) (func(), error)
	// CanMutate is the control-plane owner/readiness gate. Elastic workers are
	// process-local and therefore must never be created or resumed by a standby
	// (including a ZDT successor that is already serving but not yet owner).
	// While it is nil the spawner behaves as a standby; a process with no
	// elector passes AlwaysOwner.
	CanMutate func() bool
	// EnqueuePendingStop, when set, queues a replica whose confirmed stop or
	// identity cleanup could not be finished inline (recoverSpawn's panic
	// cleanup) so the watcher's pending-stop retry loop completes it. Nil in
	// tests that do not exercise that path; production wires it to
	// (*Watcher).QueuePendingStop.
	EnqueuePendingStop func(PendingStopEntry)

	// testPanicAfterReserve, when set, is called at the start of the fenced
	// spawn body (after the CanMutate/AcquireAppOperation checks, before
	// anything is started) so tests can exercise recoverSpawn's cleanup
	// without a real runtime panicking mid-launch. Nil in production.
	testPanicAfterReserve func()

	// lifetimeTimers holds the armed max_session_lifetime backstop timers,
	// keyed by "slug/slotID". Terminate cancels the timer via Stop so that
	// an early client-disconnect does not leave a goroutine for the remaining
	// lifetime duration.
	lifetimeMu     sync.Mutex
	lifetimeTimers sync.Map

	warmRetryMu sync.Mutex
	warmRetries map[string]*elasticWarmRetry
}

type elasticLifetime struct {
	timer        *time.Timer
	epoch        uint64
	started      time.Time
	limit        time.Duration
	slot         int
	deploymentID int64
	incarnation  uint64
}

type elasticWarmRetry struct {
	attempt int
	timer   *time.Timer
	epoch   uint64
}

// NoAppOperationFence is the app-operation fence of a spawner with no other
// lifecycle actor in its process: every acquisition succeeds.
func NoAppOperationFence(string) (release func(), err error) { return func() {}, nil }

var errAppOperationUnwired = errors.New("elastic spawner: app-operation fence is not wired")

// canMutate reports whether this instance may create or resume workers. An
// unwired gate reads as "may not".
func (s *ElasticSpawner) canMutate() bool {
	return s.CanMutate != nil && s.CanMutate()
}

// acquireAppOperation takes the per-app lifecycle fence. An unwired fence
// fails, so nothing runs unserialized against a deploy.
func (s *ElasticSpawner) acquireAppOperation(slug string) (func(), error) {
	if s.AcquireAppOperation == nil {
		return nil, errAppOperationUnwired
	}
	return s.AcquireAppOperation(slug)
}

// Spawn boots one native elastic worker for slug at the given slotID.
// On success it registers the worker with the proxy and arms the session
// lifetime backstop (if configured). On any failure it releases the booting
// reservation so the pool capacity is restored. Must be called from a
// goroutine - the proxy's spawn callback dispatches it with
// `go spawn(slug, slotID)`.
func (s *ElasticSpawner) Spawn(slug string, slotID int) {
	// This deferred recover is Spawn's first statement so it also covers a
	// panic inside CanMutate or AcquireAppOperation, before any fence is
	// held. Nothing can have been started or registered yet at that point, so
	// releasing the workerBooting reservation is the only cleanup needed; the
	// fuller recoverSpawn cleanup below covers the fenced body, where a
	// process may already be running.
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		safego.RepanicFatal(r)
		slog.Error("elastic spawn: recovered panic before app-operation fence",
			"slug", slug, "slotID", slotID, "panic", r, "stack", debug.Stack())
		s.releaseReservation(slug, slotID)
	}()

	if !s.canMutate() {
		s.releaseReservation(slug, slotID)
		return
	}
	releaseAppOperation, operationErr := s.acquireAppOperation(slug)
	if operationErr != nil {
		slog.Error("elastic spawn: acquire app operation fence", "slug", slug, "slotID", slotID, "err", operationErr)
		s.releaseReservation(slug, slotID)
		return
	}
	defer releaseAppOperation()
	s.spawnFenced(slug, slotID)
}

// spawnFenced runs the rest of Spawn once the app-operation fence is held.
// Its first statement defers recoverSpawn so a panic anywhere in this body -
// including inside Manager.Start's own launch-to-publish window, which
// re-panics wrapped as safego.Fatal and is deliberately NOT absorbed here -
// stops and deregisters whatever was started and releases the reservation,
// instead of leaving an orphaned process or a workerBooting slot with
// nothing running it down.
func (s *ElasticSpawner) spawnFenced(slug string, slotID int) {
	defer s.recoverSpawn(slug, slotID)
	if s.testPanicAfterReserve != nil {
		s.testPanicAfterReserve()
	}
	if !s.Proxy.ElasticSlotCanStart(slug, slotID) {
		s.releaseReservation(slug, slotID)
		return
	}
	if !s.canMutate() {
		s.releaseReservation(slug, slotID)
		return
	}

	app, err := s.Store.GetAppBySlug(slug)
	if err != nil {
		slog.Warn("elastic spawn: get app", "slug", slug, "slotID", slotID, "err", err)
		s.releaseReservation(slug, slotID)
		return
	}
	if app.Status != "running" && app.Status != "degraded" {
		slog.Info("elastic spawn: refused, app is not running", "slug", slug, "slotID", slotID, "status", app.Status)
		s.releaseReservation(slug, slotID)
		return
	}
	if quarantined, qerr := s.Store.AppCompatibilityQuarantined(app.ID); qerr != nil || quarantined {
		if qerr != nil {
			slog.Error("elastic spawn: compatibility quarantine unavailable", "slug", slug, "slotID", slotID, "err", qerr)
		}
		s.releaseReservation(slug, slotID)
		return
	}
	releaseConsumerBoot := func() {}
	if s.AcquireConsumerBootGate != nil {
		var gateErr error
		releaseConsumerBoot, gateErr = s.AcquireConsumerBootGate(app.ID)
		if gateErr != nil {
			slog.Error("elastic spawn: acquire startup-data compatibility fence", "slug", slug, "slotID", slotID, "err", gateErr)
			s.releaseReservation(slug, slotID)
			return
		}
	}
	defer releaseConsumerBoot()
	// Recheck after waiting behind an in-flight publisher. A deploy intent may
	// also have appeared while the elastic reservation was queued.
	if pending, perr := s.Store.HasPendingDeployment(app.ID); perr != nil || pending {
		if perr != nil {
			slog.Error("elastic spawn: pending deployment check failed", "slug", slug, "slotID", slotID, "err", perr)
		}
		s.releaseReservation(slug, slotID)
		return
	}
	if quarantined, qerr := s.Store.AppCompatibilityQuarantined(app.ID); qerr != nil || quarantined {
		s.releaseReservation(slug, slotID)
		return
	}

	// Load the atomically published serving deployment.
	dep, err := s.Store.GetServingDeployment(app.ID)
	if err != nil {
		slog.Warn("elastic spawn: no ready deployments", "slug", slug, "slotID", slotID)
		s.releaseReservation(slug, slotID)
		return
	}

	mode, policyErr := s.Store.ServingWorkerIsolation(app, s.RuntimeCfg.DefaultWorkerIsolation)
	if policyErr != nil || !isElasticIsolation(mode) {
		if policyErr != nil {
			slog.Error("elastic spawn: serving worker isolation unavailable", "slug", slug, "slotID", slotID, "err", policyErr)
		} else {
			slog.Info("elastic spawn: refused, serving deployment is not elastic", "slug", slug, "slotID", slotID, "isolation", mode)
		}
		s.releaseReservation(slug, slotID)
		return
	}
	if policyErr = s.Store.RecordDeploymentWorkerIsolation(app.ID, dep.ID, mode); policyErr != nil {
		slog.Error("elastic spawn: record deployment worker isolation", "slug", slug, "slotID", slotID, "err", policyErr)
		s.releaseReservation(slug, slotID)
		return
	}

	// Resolve effective resource limits using the same path as the deploy fn.
	defaultMem, defaultCPU := s.RuntimeCfg.DefaultResourcesForApp(app)
	memMB := deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, defaultMem)
	cpuPct := deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, defaultCPU)

	// Resolve the launch plan (command, launch-coupled env, ready path).
	port := deploy.AllocatePort()
	tier := s.RuntimeCfg.DefaultTierName()
	if tier == "" {
		tier = process.DefaultTier
	}
	bindHost := s.Manager.AppBindHostFor(tier)

	// instrument selects the tracing overlay exactly as a pool replica boot
	// does: the fleet default, overridden by the manifest's [tracing] auto. The
	// uninstrumented fallback (instrument=false) ignores the manifest too, so a
	// bundle whose instrumentation breaks its boot still gets a worker.
	resolve := func(instrument bool) (*deploy.LaunchPlan, error) {
		return deploy.ResolveLaunch(dep.BundleDir, deploy.LaunchOptions{
			AppPath:  "/app/" + slug,
			Port:     port,
			BindHost: bindHost,
			// Do not re-run host dep-prep: the venv was built during the initial
			// deploy and the bundle dir is unchanged between elastic spawns.
			PrepHostDeps:                false,
			CommandHostDeps:             s.Manager.HostPreparesDepsFor(tier),
			AutoInstrumentDefault:       instrument && s.Manager.AutoInstrumentAppsDefault(),
			HonorManifestTracing:        instrument,
			AutoInstrumentExtraPackages: s.Manager.AutoInstrumentExtraPackages(),
		})
	}
	plan, err := resolve(true)
	if err != nil {
		slog.Warn("elastic spawn: resolve launch", "slug", slug, "slotID", slotID, "err", err)
		s.releaseReservation(slug, slotID)
		return
	}

	// The launch above performs no dependency work, so it needs the environment
	// the deploy built. Elastic workers start on demand, potentially long after
	// that deploy, and anything that removes the environment in between - a host
	// reboot with an ephemeral apps dir, a cache wipe, a manual cleanup - leaves
	// every spawn launching against nothing. Without this the failure surfaces as
	// a readiness timeout, which reads as a slow app rather than a missing venv.
	//
	// It deliberately does NOT rebuild. A burst of demand spawns many workers at
	// once against one shared bundle dir, so a self-healing rebuild here would be
	// concurrent builds racing in the same directory. Refusing with a clear cause
	// costs the same failed request and tells the operator what to do.
	if s.Manager.HostPreparesDepsFor(tier) && !deploy.HostEnvironmentReady(dep.BundleDir, plan.AppType) {
		slog.Error("elastic spawn: the app's built environment is missing; redeploy to rebuild it",
			"slug", slug, "slotID", slotID, "bundle", dep.BundleDir,
			"version", dep.Version, "type", plan.AppType)
		s.releaseReservation(slug, slotID)
		return
	}

	// Local native workers cannot execute app code until their identity is durable.
	guardedRuntime, guarded := s.Manager.RuntimeForTier(tier).(interface {
		process.GuardedStartCapable
		process.LifetimeFileInheritor
	})
	guarded = guarded && guardedRuntime.SupportsGuardedStart() && guardedRuntime.InheritsLifetimeFiles()
	if !guarded {
		// A worker the server cannot record before it executes may outlive the
		// server's knowledge of it, and it holds none of the lifetime locks a
		// producer publishes behind. A producer app therefore gets no such
		// worker at all; any other app carries the marker that keeps producers
		// refused until the consumer-lifetime lock proves the worker gone. The
		// schedules are read here rather than trusted from validation time,
		// because the tier's runtime can change without any app or schedule
		// mutation passing through the API validators.
		schedules, schedulesErr := s.Store.ListSchedulesByApp(app.ID)
		if schedulesErr != nil {
			slog.Error("elastic spawn: cannot prove app has no producer schedule", "slug", slug, "slotID", slotID, "err", schedulesErr)
			s.releaseReservation(slug, slotID)
			return
		}
		for _, schedule := range schedules {
			if schedule.Enabled && (schedule.DeployTrigger != "never" || schedule.OnSuccess == "roll") {
				slog.Error("elastic spawn refused: producer schedules need workers with durable identity that inherit the server's lifetime locks; the tier's runtime provides neither",
					"slug", slug, "slotID", slotID, "tier", tier, "schedule", schedule.Name)
				s.releaseReservation(slug, slotID)
				return
			}
		}
		if err := s.Store.MarkElasticOrphanRisk(app.ID); err != nil {
			slog.Error("elastic spawn: persist orphan-risk marker", "slug", slug, "slotID", slotID, "err", err)
			s.releaseReservation(slug, slotID)
			return
		}
	}

	releaseLaunch := func() {}
	if s.Proxy.HasDrainingGeneration(slug) {
		releaseLaunch = s.Manager.AcquireLaunchReservation()
		if s.CheckLaunchCapacity == nil {
			releaseLaunch()
			s.releaseReservation(slug, slotID)
			return
		}
		if capacityErr := s.CheckLaunchCapacity(app); capacityErr != nil {
			releaseLaunch()
			s.releaseReservation(slug, slotID)
			return
		}
	}
	defer releaseLaunch()
	// A failed instrumented boot is retried once without the overlay, on the
	// same slot and port, mirroring bootReplicaAttempt's fallback for pool
	// replicas. The reservation stays held across both attempts and is released
	// exactly once, here, after the final failure.
	info, ok, retryable := s.startAndCheck(app, dep, slug, slotID, tier, port, guarded, memMB, cpuPct, plan)
	if !ok && retryable && plan.Instrumented {
		slog.Warn("elastic spawn: instrumented launch failed; retrying without auto-instrumentation", "slug", slug, "slotID", slotID)
		if plan, err = resolve(false); err == nil {
			info, ok, _ = s.startAndCheck(app, dep, slug, slotID, tier, port, guarded, memMB, cpuPct, plan)
		} else {
			slog.Warn("elastic spawn: resolve uninstrumented launch", "slug", slug, "slotID", slotID, "err", err)
		}
	}
	if !ok {
		s.releaseReservation(slug, slotID)
		return
	}
	transport := s.Manager.TransportForWorker(tier, info.WorkerID)
	// Ownership may be lost while a slow worker boots. A new owner cannot begin
	// a deploy until the lease changes hands, so checking immediately before
	// publication keeps this worker out of the proxy after handoff.
	if !s.canMutate() {
		if stopErr := s.stopWorker(slug, slotID); stopErr != nil {
			slog.Warn("elastic spawn: stop after ownership loss", "slug", slug, "slotID", slotID, "err", stopErr)
		}
		s.releaseReservation(slug, slotID)
		return
	}

	// A pristine warm reservation is frozen after it proves healthy. SuspendReplica
	// reclaims its cgroup memory to swap when the configured runtime supports it;
	// otherwise it remains a running spare, preserving low latency without making
	// snapshot support a correctness requirement.
	registerSuspended := false
	if s.Proxy.BeginElasticSpareSuspend(slug, slotID) {
		freed, suspendErr := s.Manager.SuspendReplica(slug, slotID)
		if freed {
			registerSuspended = true
		} else if suspendErr != nil && !errors.Is(suspendErr, process.ErrRuntimeNotSnapshotter) {
			slog.Warn("elastic warm spare: freeze failed; keeping worker running",
				"slug", slug, "slotID", slotID, "err", suspendErr)
		}
	}
	if !s.canMutate() {
		if stopErr := s.stopWorker(slug, slotID); stopErr != nil {
			slog.Warn("elastic spawn: stop before registration after ownership loss", "slug", slug, "slotID", slotID, "err", stopErr)
		}
		s.releaseReservation(slug, slotID)
		return
	}

	// Register the ready worker with the proxy. slotID ties this process to the
	// reservation created by reserveWorker, and deploymentID is used by the
	// proxy's sticky-pin DeploymentID check.
	var regErr error
	if registerSuspended {
		regErr = s.Proxy.RegisterSuspendedElasticWorker(slug, slotID, info.EndpointURL, transport, dep.ID, app.ID)
	} else {
		regErr = s.Proxy.RegisterElasticWorker(slug, slotID, info.EndpointURL, transport, dep.ID, app.ID)
	}
	if regErr != nil {
		slog.Warn("elastic spawn: proxy register failed", "slug", slug, "slotID", slotID, "err", regErr)
		if stopErr := s.stopWorker(slug, slotID); stopErr != nil {
			slog.Warn("elastic spawn: stop after register failure", "slug", slug, "slotID", slotID, "err", stopErr)
		}
		// The slot is still in workerBooting state; release it so capacity
		// returns to the pool.
		s.releaseReservation(slug, slotID)
		return
	}
	if !s.canMutate() {
		s.Proxy.DeregisterElasticWorker(slug, slotID)
		if stopErr := s.stopWorker(slug, slotID); stopErr != nil {
			slog.Warn("elastic spawn: stop after registration ownership loss", "slug", slug, "slotID", slotID, "err", stopErr)
		}
		return
	}

	slog.Info("elastic spawn: worker ready",
		"slug", slug, "slotID", slotID, "endpoint", info.EndpointURL,
		"warm_spare", s.Proxy.IsUnassignedElasticWarmSpare(slug, slotID),
		"suspended", registerSuspended)
	// The target may have been lowered while this process was booting or being
	// frozen. Reconcile only retires stable ready/suspended spares, so converging
	// here avoids racing Terminate against a process that has not registered yet.
	s.Proxy.ReconcileElasticWarmSpares(slug)

	// Arm the absolute session-lifetime backstop. When configured, the worker
	// is terminated after the deadline regardless of active connections, so a
	// misbehaving or long-running session cannot pin the worker indefinitely.
	// The returned timer is stored so Terminate can cancel it on an early exit
	// and avoid a goroutine lingering for the full remaining lifetime.
	if !s.Proxy.IsUnassignedElasticWarmSpare(slug, slotID) {
		s.armLifetime(app, slug, slotID)
	}
}

// startAndCheck starts one worker for plan at slotID, records and acknowledges
// its durable identity when guarded, and waits for readiness. ok reports a
// healthy worker. On failure, retryable reports whether the slot is provably
// empty again: true when Start itself failed or the failed worker's stop
// succeeded, false when the stop failed and the worker may still hold the
// port. It never releases the proxy reservation; Spawn owns that.
func (s *ElasticSpawner) startAndCheck(app *db.App, dep *db.Deployment, slug string, slotID int, tier string, port int, guarded bool, memMB, cpuPct int, plan *deploy.LaunchPlan) (info *process.ProcessInfo, ok, retryable bool) {
	// Start the worker process. slotID is the replica index so the cgroup is
	// named app-<slug>-<slotID> and the Manager's entry is keyed by it.
	info, err := s.Manager.Start(process.StartParams{
		GuardUntilAcknowledged:       guarded,
		Slug:                         slug,
		AppID:                        app.ID,
		Index:                        slotID,
		Tier:                         tier,
		Dir:                          dep.BundleDir,
		Command:                      plan.Command,
		Port:                         port,
		Env:                          plan.Env, // launch-coupled only (PORT, the renv policy) - per-app env added by Manager's envResolver
		MemoryLimitMB:                memMB,
		CPUQuotaPercent:              cpuPct,
		AppVersion:                   dep.Version,
		DeploymentID:                 dep.ID,
		ContentDigest:                dep.ContentDigest,
		PythonInstrumentationMissing: plan.AppType == "python" && !plan.Instrumented,
	})
	if err != nil {
		slog.Warn("elastic spawn: start process", "slug", slug, "slotID", slotID, "err", err)
		// A launch cancelled by a concurrent stop must not be retried: the stop
		// asked for the worker to be gone.
		return nil, false, !errors.Is(err, process.ErrStartCancelled)
	}

	if guarded {
		var started int64
		if _, native := s.Manager.RuntimeForTier(tier).(*process.NativeRuntime); native {
			started, err = process.NativeProcessStartIdentity(info.PID)
			if err != nil {
				stopErr := s.stopWorker(slug, slotID)
				return nil, false, stopErr == nil
			}
		}
		if err := s.Store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
			AppID: app.ID, DeploymentID: dep.ID, Index: slotID,
			PID: &info.PID, Port: &info.Port, Status: "starting", ProcessStartIdentity: started,
			Provider: info.Provider, Tier: tier, EndpointURL: info.EndpointURL,
			WorkerID: info.WorkerID,
		}); err != nil {
			slog.Error("elastic spawn: record guarded worker", "slug", slug, "slotID", slotID, "err", err)
			stopErr := s.stopWorker(slug, slotID)
			if stopErr != nil {
				slog.Warn("elastic spawn: stop after record failure", "slug", slug, "slotID", slotID, "err", stopErr)
			}
			return nil, false, stopErr == nil
		}
		if err := s.Manager.AcknowledgeReplicaStart(slug, slotID); err != nil {
			slog.Error("elastic spawn: acknowledge durable worker", "slug", slug, "slotID", slotID, "err", err)
			stopErr := s.stopWorker(slug, slotID)
			if stopErr != nil {
				slog.Warn("elastic spawn: stop after acknowledge failure", "slug", slug, "slotID", slotID, "err", stopErr)
			}
			return nil, false, stopErr == nil
		}
	}

	finishObservation := deploy.ObserveWorkerStartupRSS(s.StartupSampler, s.Manager, slug, slotID)
	var startupPeak int64
	defer func() {
		if finishObservation != nil {
			finishObservation()
		}
	}()
	transport := s.Manager.TransportForWorker(tier, info.WorkerID)

	// Health-check the started process (fast-fail on crash, bounded timeout).
	healthTimeout := defaultElasticHealthTimeout
	if plan.Manifest != nil && plan.Manifest.App.StartupTimeoutSeconds != nil {
		healthTimeout = plan.Timeout
	}
	hc := s.HealthCheck
	if hc == nil {
		hc = func(url string, timeout time.Duration, tr http.RoundTripper) error {
			return waitElasticHealthy(url, plan.ReadyPath, plan.ReadyStatus, timeout, tr, func() bool {
				inf, ok := s.Manager.GetReplica(slug, slotID)
				return ok && inf.Status == process.StatusRunning
			})
		}
	}
	if healthErr := hc(info.EndpointURL, healthTimeout, transport); healthErr != nil {
		slog.Warn("elastic spawn: health check failed", "slug", slug, "slotID", slotID, "err", healthErr)
		stopErr := s.stopWorker(slug, slotID)
		if stopErr != nil {
			slog.Warn("elastic spawn: stop after health failure", "slug", slug, "slotID", slotID, "err", stopErr)
		}
		return nil, false, stopErr == nil
	}
	startupPeak = finishObservation()
	finishObservation = nil
	if guarded {
		var generation int64
		if publication, err := s.Store.GetAppDataPublication(app.ID); err == nil {
			generation = publication.Generation
		}
		if err := s.Store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{AppID: app.ID, DeploymentID: dep.ID, Index: slotID, PID: &info.PID, Port: &info.Port, Status: "running", Provider: info.Provider, Tier: tier, EndpointURL: info.EndpointURL, WorkerID: info.WorkerID, DataGeneration: generation, StartupPeakRSSBytes: startupPeak}); err != nil {
			stopErr := s.stopWorker(slug, slotID)
			return nil, false, stopErr == nil
		}
	}
	return info, true, false
}

// recoverSpawn is deferred as the first statement of Spawn's and Resume's
// fenced inner bodies (and used directly as Resume's own pre-fence recover,
// since a slot Resume is asked to wake already owns a process, unlike a
// fresh Spawn's still-booting reservation). A panic past that point must not
// leave a started or suspended process with nothing tracking it, so recovery
// stops it with confirmed semantics, queues any unfinished half for retry,
// and releases the reservation so pool capacity is restored.
func (s *ElasticSpawner) recoverSpawn(slug string, slotID int) {
	r := recover()
	if r == nil {
		return
	}
	safego.RepanicFatal(r)
	slog.Error("elastic worker: recovered panic", "slug", slug, "slotID", slotID, "panic", r, "stack", debug.Stack())
	result := s.TerminateConfirmed(slug, slotID)
	s.enqueuePendingStopIfUnconfirmed(result, "elastic worker: recovered panic; stop or identity cleanup unconfirmed")
	s.releaseReservation(slug, slotID)
}

// enqueuePendingStopIfUnconfirmed queues a TerminateConfirmed result that did
// not finish both halves (confirmed stop and identity clear) so the
// watcher's pending-stop retry loop completes it. A fully-confirmed result,
// or a nil EnqueuePendingStop (tests that do not exercise this path), is a
// no-op.
func (s *ElasticSpawner) enqueuePendingStopIfUnconfirmed(result ElasticTerminateResult, reason string) {
	if result.Stopped && result.IdentityCleared {
		return
	}
	if s.EnqueuePendingStop == nil {
		return
	}
	s.EnqueuePendingStop(PendingStopEntry{
		Kind:         pendingStopElasticHibernate,
		Slug:         result.Slug,
		Index:        result.SlotID,
		AppID:        result.AppID,
		PID:          result.PID,
		Incarnation:  result.Incarnation,
		DeploymentID: result.DeploymentID,
		Native:       result.Native,
		Stopped:      result.Stopped,
		Reason:       reason,
	})
}

// releaseReservation preserves the demand-driven failure behavior for ordinary
// workers, while making a configured warm floor self-healing. At most one retry
// timer exists per app; repeated failures back off to one minute so a broken
// bundle cannot create a tight boot loop.
func (s *ElasticSpawner) releaseReservation(slug string, slotID int) {
	wasWarmSpare := s.Proxy.IsUnassignedElasticWarmSpare(slug, slotID)
	epoch := s.Proxy.PoolEpoch(slug)
	s.Proxy.ReleaseReservation(slug, slotID)
	if !wasWarmSpare {
		return
	}
	s.warmRetryMu.Lock()
	if s.warmRetries == nil {
		s.warmRetries = make(map[string]*elasticWarmRetry)
	}
	state := s.warmRetries[slug]
	if state == nil || state.epoch != epoch {
		if state != nil && state.timer != nil {
			state.timer.Stop()
		}
		state = &elasticWarmRetry{epoch: epoch}
		s.warmRetries[slug] = state
	}
	if state.timer != nil {
		s.warmRetryMu.Unlock()
		return
	}
	state.attempt++
	attempt := state.attempt
	delay := s.warmRetryBackoff(attempt)
	state.timer = safego.AfterFunc(delay, "elastic warm spare retry", func() {
		s.warmRetryMu.Lock()
		if current := s.warmRetries[slug]; current == state {
			state.timer = nil
		}
		s.warmRetryMu.Unlock()
		s.Proxy.ReconcileElasticWarmSparesAtEpoch(slug, epoch)
	})
	s.warmRetryMu.Unlock()
	slog.Warn("elastic warm spare: scheduling provisioning retry",
		"slug", slug, "attempt", attempt, "delay", delay)
}

func (s *ElasticSpawner) warmRetryBackoff(attempt int) time.Duration {
	if s.WarmRetryDelay != nil {
		return s.WarmRetryDelay(attempt)
	}
	delay := 2 * time.Second
	for i := 1; i < attempt && delay < time.Minute; i++ {
		delay *= 2
	}
	if delay > time.Minute {
		return time.Minute
	}
	return delay
}

func (s *ElasticSpawner) armLifetime(app *db.App, slug string, slotID int) {
	if app.WorkerMaxSessionLifetimeSecs <= 0 {
		return
	}
	lifetime := time.Duration(app.WorkerMaxSessionLifetimeSecs) * time.Second
	key := slug + "/" + strconv.Itoa(slotID)
	backstop := &elasticLifetime{epoch: s.Proxy.PoolEpoch(slug), started: time.Now(), limit: lifetime, slot: slotID}
	if s.Manager != nil {
		if info, ok := s.Manager.GetReplica(slug, slotID); ok {
			backstop.deploymentID = info.DeploymentID
			backstop.incarnation, _, _ = s.Manager.GenerationReplicaIncarnation(slug, info.DeploymentID, slotID)
		}
	}
	// Serialize publication with cancellation, including an expiration that
	// runs immediately. Old callbacks cannot consume a replacement backstop.
	s.lifetimeMu.Lock()
	defer s.lifetimeMu.Unlock()
	backstop.timer = safego.AfterFunc(lifetime, "elastic lifetime backstop", func() {
		s.expireLifetime(slug, slotID, backstop)
	})
	if prior, loaded := s.lifetimeTimers.Swap(key, backstop); loaded {
		prior.(*elasticLifetime).timer.Stop()
	}
}

func (s *ElasticSpawner) expireLifetime(slug string, slotID int, backstop *elasticLifetime) {
	release, err := s.acquireAppOperation(slug)
	if err != nil {
		return
	}
	defer release()
	key := slug + "/" + strconv.Itoa(slotID)
	s.lifetimeMu.Lock()
	current := s.lifetimeTimers.CompareAndDelete(key, backstop)
	s.lifetimeMu.Unlock()
	if !current || s.Proxy.PoolEpoch(slug) != backstop.epoch {
		return
	}
	slog.Info("elastic spawn: max session lifetime reached, terminating worker", "slug", slug, "slotID", slotID)
	if backstop.deploymentID > 0 {
		gen, _, ok := s.Manager.GenerationReplicaIncarnation(slug, backstop.deploymentID, slotID)
		if !ok || gen != backstop.incarnation {
			return
		}
	}
	clear := s.Proxy.MarkElasticWorkerLifetime(slug, slotID)
	if err := s.terminateGeneration(slug, backstop.deploymentID, slotID); err != nil {
		if info, ok := s.Manager.GetGenerationReplica(slug, backstop.deploymentID, slotID); ok && info.Status != process.StatusStopped && info.Status != process.StatusCrashed {
			clear()
		}
	}
}

// CancelLifetime invalidates a worker's timer, including callbacks already
// queued behind a deployment operation. It never calls back into the proxy.
func (s *ElasticSpawner) CancelLifetime(slug string, slotID int) {
	s.lifetimeMu.Lock()
	defer s.lifetimeMu.Unlock()
	key := slug + "/" + strconv.Itoa(slotID)
	if v, ok := s.lifetimeTimers.LoadAndDelete(key); ok {
		v.(*elasticLifetime).timer.Stop()
	}
}

// WarmSpareConsumed starts the lifetime backstop for a pristine spare that was
// kept running because snapshotting was unavailable. Frozen spares start the
// same timer in Resume after readiness succeeds.
func (s *ElasticSpawner) WarmSpareConsumed(slug string, slotID int, epoch uint64) {
	release, err := s.acquireAppOperation(slug)
	if err != nil {
		return
	}
	defer release()
	if s.Proxy.PoolEpoch(slug) != epoch || !s.Proxy.ElasticSlotCanStart(slug, slotID) {
		return
	}
	app, err := s.Store.GetAppBySlug(slug)
	if err != nil {
		slog.Warn("elastic warm spare: load lifetime after assignment", "slug", slug, "slotID", slotID, "err", err)
		return
	}
	s.armLifetime(app, slug, slotID)
}

// Resume thaws a frozen warm spare, runs the same readiness contract used for
// a cold elastic start, and only then makes it routable. A failed resume removes
// the client binding and slot so the next request can allocate clean capacity.
func (s *ElasticSpawner) Resume(slug string, slotID int) {
	// This deferred recover is Resume's first statement so it also covers a
	// panic inside CanMutate or AcquireAppOperation, before any fence is
	// held. Unlike Spawn's equivalent, the slot Resume is asked to wake
	// already owns a suspended process at that point (the proxy only calls
	// Resume when one exists), so cleanup uses the same confirmed-stop
	// recovery as the fenced body below rather than a plain releaseReservation.
	defer s.recoverSpawn(slug, slotID)

	if !s.canMutate() {
		s.Terminate(slug, slotID)
		return
	}
	releaseAppOperation, operationErr := s.acquireAppOperation(slug)
	if operationErr != nil {
		slog.Error("elastic warm spare: acquire app operation fence", "slug", slug, "slotID", slotID, "err", operationErr)
		s.Terminate(slug, slotID)
		return
	}
	defer releaseAppOperation()
	s.resumeFenced(slug, slotID)
}

// resumeFenced runs the rest of Resume once the app-operation fence is held.
// Its first statement defers recoverSpawn (the same cleanup used by Resume's
// own pre-fence recover above and by spawnFenced) so a panic anywhere in
// this body stops the worker with confirmed semantics instead of leaving it
// suspended and unreachable with nothing to wake or reclaim it.
func (s *ElasticSpawner) resumeFenced(slug string, slotID int) {
	defer s.recoverSpawn(slug, slotID)
	if !s.Proxy.ElasticSlotCanStart(slug, slotID) {
		return
	}
	if !s.canMutate() {
		s.Terminate(slug, slotID)
		return
	}

	app, appErr := s.Store.GetAppBySlug(slug)
	if appErr != nil || (app.Status != "running" && app.Status != "degraded") {
		slog.Warn("elastic warm spare: app unavailable during resume", "slug", slug, "slotID", slotID, "err", appErr)
		s.Terminate(slug, slotID)
		return
	}
	if pending, pendingErr := s.Store.HasPendingDeployment(app.ID); pendingErr != nil || pending {
		slog.Warn("elastic warm spare: deployment in progress during resume", "slug", slug, "slotID", slotID, "err", pendingErr)
		s.Terminate(slug, slotID)
		return
	}
	if quarantined, quarantineErr := s.Store.AppCompatibilityQuarantined(app.ID); quarantineErr != nil || quarantined {
		slog.Warn("elastic warm spare: compatibility quarantine during resume", "slug", slug, "slotID", slotID, "err", quarantineErr)
		s.Terminate(slug, slotID)
		return
	}
	dep, depsErr := s.Store.GetServingDeployment(app.ID)
	if depsErr != nil {
		slog.Warn("elastic warm spare: load resume deployment failed", "slug", slug, "slotID", slotID, "err", depsErr)
		s.Terminate(slug, slotID)
		return
	}
	workerDeployment, exists := s.Proxy.ElasticWorkerGeneration(slug, slotID)
	if !exists || workerDeployment != dep.ID {
		return
	}
	info, ok := s.Manager.GetGenerationReplica(slug, workerDeployment, slotID)
	if !ok {
		s.Terminate(slug, slotID)
		return
	}
	if info.DeploymentID != dep.ID {
		slog.Info("elastic warm spare: discarding superseded deployment", "slug", slug, "slotID", slotID,
			"worker_deployment", info.DeploymentID, "current_deployment", dep.ID)
		s.Terminate(slug, slotID)
		return
	}
	ep, err := s.Manager.Resume(slug, slotID)
	if err != nil {
		slog.Warn("elastic warm spare: resume failed", "slug", slug, "slotID", slotID, "err", err)
		s.Terminate(slug, slotID)
		return
	}
	endpoint := ep.URL
	if endpoint == "" {
		endpoint = info.EndpointURL
	}
	transport := s.Manager.TransportForWorker(info.Tier, info.WorkerID)

	plan, planErr := deploy.ResolveLaunch(dep.BundleDir, deploy.LaunchOptions{
		AppPath: "/app/" + slug,
		Port:    info.Port, BindHost: s.Manager.AppBindHostFor(info.Tier), PrepHostDeps: false,
		CommandHostDeps: s.Manager.HostPreparesDepsFor(info.Tier),
	})
	if planErr != nil {
		slog.Warn("elastic warm spare: resolve resume readiness", "slug", slug, "slotID", slotID, "err", planErr)
		s.Terminate(slug, slotID)
		return
	}
	hc := s.HealthCheck
	if hc == nil {
		hc = func(url string, timeout time.Duration, tr http.RoundTripper) error {
			return waitElasticHealthy(url, plan.ReadyPath, plan.ReadyStatus, timeout, tr, func() bool {
				inf, exists := s.Manager.GetReplica(slug, slotID)
				return exists && inf.Status == process.StatusRunning
			})
		}
	}
	if err := hc(endpoint, 15*time.Second, transport); err != nil {
		slog.Warn("elastic warm spare: readiness after resume failed", "slug", slug, "slotID", slotID, "err", err)
		s.Terminate(slug, slotID)
		return
	}
	if !s.canMutate() {
		s.Terminate(slug, slotID)
		return
	}
	if !s.Proxy.MarkElasticWorkerResumed(slug, slotID) {
		s.Terminate(slug, slotID)
		return
	}
	if !s.canMutate() {
		s.Terminate(slug, slotID)
		return
	}
	s.armLifetime(app, slug, slotID)
	slog.Info("elastic warm spare: resumed", "slug", slug, "slotID", slotID)
}

// Terminate stops the elastic worker at slotID and removes it from the proxy
// pool. It is idempotent: stop errors (e.g. the process already exited) are
// logged at DEBUG level rather than propagated, so a double-terminate from a
// grace-window race and a lifetime backstop is harmless.
func (s *ElasticSpawner) Terminate(slug string, slotID int) {
	_ = s.terminate(slug, slotID)
}

func (s *ElasticSpawner) TerminateGeneration(slug string, deploymentID int64, slotID int) {
	_ = s.terminateGeneration(slug, deploymentID, slotID)
}
func (s *ElasticSpawner) terminate(slug string, slotID int) error {
	// Published callbacks resolve retained proxy ownership, never the selected
	// manager pool (which may now contain dense multiplex replicas).
	if deploymentID, ok := s.Proxy.ElasticWorkerGeneration(slug, slotID); ok {
		return s.terminateGeneration(slug, deploymentID, slotID)
	}
	return process.ErrReplicaNotFound
}
func (s *ElasticSpawner) terminateGeneration(slug string, deploymentID int64, slotID int) error {
	if s.TerminateHook != nil {
		s.TerminateHook(slug, slotID)
	}
	// Cancel the max_session_lifetime backstop timer if it is still armed.
	// This prevents the timer goroutine from lingering after an early exit.
	// A missing entry (already fired or never armed) is a no-op.
	s.CancelLifetime(slug, slotID)
	stopErr := s.stopGenerationWorker(slug, deploymentID, slotID)
	if stopErr != nil {
		slog.Debug("elastic terminate: stop replica (may already be stopped)",
			"slug", slug, "slotID", slotID, "err", stopErr)
	}
	s.Proxy.DeregisterElasticWorker(slug, slotID)
	s.Proxy.ReconcileElasticWarmSpares(slug)
	return stopErr
}

// ElasticTerminateResult reports the outcome of TerminateConfirmed for one
// elastic worker slot, plus the identity captured before the stop was
// attempted. A caller that could not finish (Stopped or IdentityCleared
// false) needs these fields to retry: once the stop is confirmed the manager
// entry is removed, so a retry can no longer discover them via GetReplica.
type ElasticTerminateResult struct {
	Slug         string
	SlotID       int
	AppID        int64
	DeploymentID int64
	PID          int
	// Incarnation is the manager occupancy the stop targeted, so a retry of
	// an unconfirmed stop signals that exact process and never a later
	// occupant of the same slot. Zero when the slot was already empty.
	Incarnation     uint64
	Native          bool
	Stopped         bool
	IdentityCleared bool
	Err             error
}

// TerminateConfirmed stops the elastic worker at slug/slotID the way
// Terminate does (cancel its lifetime timer, deregister it from the proxy,
// reconcile warm spares), but unlike Terminate it blocks for a CONFIRMED exit
// on every tier and reports the outcome instead of swallowing it. Terminate's
// stopWorker only confirms native workers - a non-native StopReplica can
// return nil before the process has actually exited - so a caller that must
// know the worker is truly gone before proceeding (hibernation, which is
// about to let the pool it belonged to be torn down) cannot use it.
//
// The worker's identity is captured from GetReplica before the stop is
// attempted: once the stop is confirmed the manager entry is
// gone, so a caller retrying an incomplete result must carry the identity
// forward itself rather than looking it up again.
func (s *ElasticSpawner) TerminateConfirmed(slug string, slotID int) ElasticTerminateResult {
	result := ElasticTerminateResult{Slug: slug, SlotID: slotID}

	var info *process.ProcessInfo
	var ok bool
	if deploymentID, exists := s.Proxy.ElasticWorkerGeneration(slug, slotID); exists {
		// An unpublished boot placeholder has no generation yet. Resolve it
		// only while the fenced active elastic slot still permits this boot.
		if deploymentID == 0 && s.Proxy.ElasticSlotCanStart(slug, slotID) {
			if app, err := s.Store.GetApp(slug); err == nil {
				if mode, err := s.Store.ServingWorkerIsolation(app, s.RuntimeCfg.DefaultWorkerIsolation); err == nil && isElasticIsolation(mode) {
					if dep, err := s.Store.GetServingDeployment(app.ID); err == nil {
						deploymentID = dep.ID
					}
				}
			}
		}
		info, ok = s.Manager.GetGenerationReplica(slug, deploymentID, slotID)
	}
	if !ok {
		// Nothing to stop and nothing to clear: either the slot was never
		// occupied, or a previous call already finished both halves.
		result.Stopped = true
		result.IdentityCleared = true
		return result
	}
	result.AppID = info.AppID
	result.DeploymentID = info.DeploymentID
	result.PID = info.PID
	_, result.Native = s.Manager.RuntimeForTier(info.Tier).(*process.NativeRuntime)

	if s.TerminateHook != nil {
		s.TerminateHook(slug, slotID)
	}
	s.CancelLifetime(slug, slotID)

	// The stop, and any retry of it, targets the exact incarnation GetReplica
	// saw. A slot that is empty or holds a different process by now means that
	// one already left it, so there is nothing of ours to signal.
	if gen, pid, ok := s.Manager.GenerationReplicaIncarnation(slug, info.DeploymentID, slotID); !ok || pid != info.PID {
		result.Stopped = true
	} else {
		result.Incarnation = gen
		switch err := s.Manager.StopReplicaIncarnation(slug, slotID, gen); {
		case err == nil, errors.Is(err, process.ErrIncarnationGone):
			result.Stopped = true
		default:
			result.Err = err
		}
	}

	if result.Stopped {
		if result.Native {
			if derr := s.Store.DeleteDeploymentReplicaIdentity(result.AppID, result.DeploymentID, slotID, result.PID); derr != nil {
				result.Err = derr
			} else {
				result.IdentityCleared = true
			}
		} else {
			// Non-native (Docker/Fargate) workers carry no deployment replica
			// identity row by design; their restart durability is the
			// startup orphan sweep, not this row.
			result.IdentityCleared = true
		}
	}

	s.Proxy.DeregisterElasticWorker(slug, slotID)
	s.Proxy.ReconcileElasticWarmSpares(slug)
	return result
}

// ReapElasticOrphans stops any processes the Manager knows about that belong
// to elastic-mode apps. Elastic workers are ephemeral and are not persisted to
// the replicas table, so on a restart the new Manager starts fresh. If any
// process was wrongly adopted during RecoverProcesses (or left from a prior
// crash) it must be cleaned up so the elastic pool starts empty and clients
// trigger fresh spawns on their next request.
//
// Call once on startup after RecoverProcesses.
func ReapElasticOrphans(store *db.Store, mgr *process.Manager, defaultIsolation ...string) {
	def := ""
	if len(defaultIsolation) > 0 {
		def = defaultIsolation[0]
	}
	// Load all apps so we know which slugs are in elastic mode.
	apps, err := store.ListApps(0, 0)
	if err != nil {
		slog.Error("elastic orphan reap: list apps", "err", err)
		return
	}
	elasticSlugs := make(map[string]bool, len(apps))
	for _, app := range apps {
		mode, modeErr := store.ServingWorkerIsolation(app, def)
		if modeErr == nil && isElasticIsolation(mode) {
			elasticSlugs[app.Slug] = true
		}
	}
	if len(elasticSlugs) == 0 {
		return
	}

	// Stop all Manager-known replicas that belong to elastic apps. These must
	// not be re-used: the elastic pool starts empty and clients re-allocate on
	// their next request.
	var reaped int
	for _, info := range mgr.All() {
		if !elasticSlugs[info.Slug] {
			continue
		}
		slog.Warn("elastic orphan reap: stopping leftover worker",
			"slug", info.Slug, "index", info.Index, "pid", info.PID)
		if err := mgr.StopGenerationReplica(info.Slug, info.DeploymentID, info.Index, true); err != nil {
			slog.Warn("elastic orphan reap: stop failed",
				"slug", info.Slug, "index", info.Index, "err", err)
		}
		reaped++
	}
	if reaped > 0 {
		slog.Info("elastic orphan reap: done", "reaped", reaped)
	}
}

// ConsumerLifetimeProber reports whether an app's consumer-lifetime lock is
// free, which proves that no native worker of the app survives on this host.
type ConsumerLifetimeProber interface {
	ConsumerLifetimeFree(appID int64) (bool, error)
}

// DischargeElasticOrphanRisk clears the orphan-risk marker of every app whose
// consumer-lifetime lock is free. The marker records that an elastic worker
// without a durable identity once ran for the app; once recovery has stopped
// every worker it knows about, a free lock proves that no unknown one
// survived either. An app whose lock is still held keeps its marker, and its
// producer schedules stay refused, until that worker exits.
//
// Call once on startup after ReapElasticOrphans and before the scheduler and
// the API admit work, so nothing can spawn between the probe and the clear.
func DischargeElasticOrphanRisk(store *db.Store, prober ConsumerLifetimeProber) {
	apps, err := store.ListApps(0, 0)
	if err != nil {
		slog.Error("elastic orphan-risk discharge: list apps", "err", err)
		return
	}
	for _, app := range apps {
		marked, err := store.AppElasticOrphanRisk(app.ID)
		if err != nil {
			slog.Error("elastic orphan-risk discharge: read marker", "slug", app.Slug, "err", err)
			continue
		}
		if !marked {
			continue
		}
		free, err := prober.ConsumerLifetimeFree(app.ID)
		if err != nil {
			slog.Error("elastic orphan-risk discharge: probe consumer-lifetime lock", "slug", app.Slug, "err", err)
			continue
		}
		if !free {
			slog.Warn("elastic orphan-risk marker kept: a worker from an earlier version still holds the app's consumer-lifetime lock, so producer schedules stay refused until it exits", "slug", app.Slug)
			continue
		}
		if err := store.ClearElasticOrphanRisk(app.ID); err != nil {
			slog.Error("elastic orphan-risk discharge: clear marker", "slug", app.Slug, "err", err)
			continue
		}
		slog.Info("elastic orphan-risk marker discharged: no worker holds the app's consumer-lifetime lock", "slug", app.Slug)
	}
}

// isElasticIsolation reports whether the WorkerIsolation string represents a
// demand-driven (elastic) mode rather than the default multiplex mode.
// Must stay in sync with proxy.poolIsElastic if a new isolation mode is added.
func isElasticIsolation(mode string) bool {
	return mode == string(config.IsolationGrouped) || mode == string(config.IsolationPerSession)
}

// waitElasticHealthy applies the bundle's readiness path/status contract until
// it succeeds, the timeout expires, or alive reports that the process exited.
func waitElasticHealthy(endpointURL, readyPath string, readyStatus int, timeout time.Duration, transport http.RoundTripper, alive func() bool) error {
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if transport != nil {
		client.Transport = transport
	}
	if readyPath == "" {
		readyPath = "/"
	}
	healthURL := strings.TrimSuffix(endpointURL, "/") + "/" + strings.TrimPrefix(readyPath, "/")
	deadline := time.Now().Add(timeout)
	lastStatus := 0
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			cancel()
			return fmt.Errorf("build health request for %s: %w", healthURL, err)
		}
		resp, err := client.Do(req)
		cancel()
		if err == nil {
			resp.Body.Close()
			lastStatus = resp.StatusCode
			if readyStatus > 0 && resp.StatusCode == readyStatus || readyStatus == 0 && resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return nil
			}
		}
		if alive != nil && !alive() {
			return fmt.Errorf("elastic worker at %s crashed before becoming healthy", endpointURL)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if lastStatus != 0 {
		return fmt.Errorf("elastic worker at %s did not become healthy within %s (last readiness status %d)", healthURL, timeout, lastStatus)
	}
	return fmt.Errorf("elastic worker at %s did not become healthy within %s", healthURL, timeout)
}

// stopWorker retains the durable identity until the runtime confirms exit.
// Matching PID and deployment prevents delayed cleanup deleting a replacement.
func (s *ElasticSpawner) stopGenerationWorker(slug string, deploymentID int64, slotID int) error {
	info, ok := s.Manager.GetGenerationReplica(slug, deploymentID, slotID)
	if !ok {
		return process.ErrReplicaNotFound
	}
	gen, pid, ok := s.Manager.GenerationReplicaIncarnation(slug, deploymentID, slotID)
	if !ok || pid != info.PID {
		return process.ErrIncarnationGone
	}
	if err := s.Manager.StopReplicaIncarnation(slug, slotID, gen); err != nil {
		return err
	}
	return s.Store.DeleteDeploymentReplicaIdentity(info.AppID, info.DeploymentID, slotID, info.PID)
}

func (s *ElasticSpawner) stopWorker(slug string, slotID int) error {
	info, ok := s.Manager.GetReplica(slug, slotID)
	if !ok {
		return process.ErrReplicaNotFound
	}
	if _, native := s.Manager.RuntimeForTier(info.Tier).(process.LifetimeFileInheritor); !native {
		return s.Manager.StopGenerationReplica(slug, info.DeploymentID, slotID, false)
	}
	if err := s.Manager.StopGenerationReplica(slug, info.DeploymentID, slotID, true); err != nil {
		return err
	}
	return s.Store.DeleteDeploymentReplicaIdentity(info.AppID, info.DeploymentID, slotID, info.PID)
}
