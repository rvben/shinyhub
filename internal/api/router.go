package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/admission"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/history"
	"github.com/rvben/shinyhub/internal/httproute"
	"github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/lifecycle/scheduler"
	"github.com/rvben/shinyhub/internal/metrics"
	"github.com/rvben/shinyhub/internal/oauth"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/servertrace"
	"github.com/rvben/shinyhub/internal/storage"
	"github.com/rvben/shinyhub/internal/tracing"
	"github.com/rvben/shinyhub/internal/trustedpublish"
	"github.com/rvben/shinyhub/internal/usage"
	"github.com/rvben/shinyhub/internal/worker"
	"golang.org/x/sys/unix"
)

// Server holds the dependencies shared by all API handlers.
type Server struct {
	analyticsHandler      atomic.Pointer[http.Handler]
	mcpDiscoveryMu        sync.Mutex
	mcpDiscovery          *mcpDiscoverer
	announcements         announcementCache
	trustedVerifier       *trustedpublish.Verifier
	cfg                   *config.Config
	store                 *db.Store
	manager               *process.Manager
	proxy                 *proxy.Proxy
	github                *oauth.GitHub // nil when GitHub OAuth is not configured
	googleOAuth           *oauth.Google // nil when Google OAuth is not configured
	oidcMissingSIDWarning sync.Once
	oidcProvider          *oauth.OIDCProvider // nil when OIDC SSO is not configured
	sampler               process.Sampler
	loginLimiter          rateLimiter // shared (DB-backed) on Postgres, in-memory on SQLite
	deployLimiter         *keyedRateLimiter
	userLimiter           *keyedRateLimiter
	tokenLimiter          *keyedRateLimiter
	dataLimiter           *keyedRateLimiter // per-user: data uploads
	actionLimiter         *keyedRateLimiter // per-user: restart/rollback/manual schedule run
	oauthLimiter          *keyedRateLimiter // per-IP: GitHub/Google OAuth
	oidcLoginLimiter      *keyedRateLimiter // per-IP: corporate OIDC, independent request stages
	oidcCallbackLimiter   *keyedRateLimiter
	oidcLogoutLimiter     *keyedRateLimiter
	connectLimiter        *keyedRateLimiter // per-IP: pending browser/CLI pairing polls
	authFailLimiter       *keyedRateLimiter // per-IP: FAILED bearer/API-token auth attempts
	jobs                  *jobs.Manager
	scheduler             *scheduler.Scheduler
	secretsKey            []byte
	traceBuffer           *tracing.Buffer
	metrics               *metrics.Registry   // nil when metrics are disabled
	history               *history.Store      // nil when metrics-history collection is disabled
	tracer                *servertrace.Tracer // nil when server tracing is disabled
	providerLogs          *providerLogCoordinator
	usagePolicy           *usage.Policy
	router                chi.Router
	routePolicies         map[string]RoutePolicy // "METHOD pattern" to policy, written once by buildRouter

	// renderPacingCores/renderPacingSource record the effective host cores (and
	// the source that won) used to size the render-pacing cap suggestion
	// returned by PATCH .../render_seconds. Set once at startup via
	// SetRenderPacingCores; zero value until then.
	renderPacingCores  float64
	renderPacingSource string

	// hostCapacity is the size of the box this server runs on, resolved once at
	// startup via SetHostCapacity and published on the batch-metrics response.
	// nil until then, and nil whenever no source could report the host's cores.
	hostCapacity *HostCapacity

	// sleepNow performs an operator-requested hibernation (lifecycle.Watcher's
	// SleepNow). Injected via SetSleepOp because the teardown lives on the
	// watcher, which is constructed after this Server. nil makes the sleep
	// endpoint report 503 rather than silently succeed.
	sleepNow func(slug string) error

	// version is the binary version string advertised by GET /api/server-info,
	// set by the parent binary via SetVersion. Empty until SetVersion is called
	// (e.g. in test contexts that do not wire it).
	version string

	// isOwner reports whether this instance currently holds the control-plane
	// ownership lease. Set via SetOwnership; while nil every mutation is
	// refused, so a boot path that forgets to wire it cannot mutate cluster
	// state without the lease.
	isOwner func() bool

	// ownerLease reports the control-plane lease this instance holds, which
	// fences settings redeploy claims and outcomes. Set via SetOwnerLease; while
	// nil those writes are fenced off (see currentOwnerLease).
	ownerLease func() *db.OwnerLease

	// nodeForTier resolves a tier name to the node identity backing it: a remote
	// worker's node id, or "" for any tier the control plane itself backs (all
	// such tiers share the "" identity, so they are mutually co-located). Nil
	// when worker hosting is disabled; cross-node checks are then a no-op because
	// no remote tiers exist.
	nodeForTier func(tier string) string

	// workerReg is the control plane's view of joined workers, used by the admin
	// fleet endpoints to list and revoke workers. Nil when worker hosting is
	// disabled; the endpoints then report an empty fleet and 404 on revoke.
	workerReg *worker.Registry

	// workerCutter ends the connections to a revoked worker. Nil when worker
	// hosting is disabled.
	workerCutter worker.WorkerCutter

	// workerDialer reaches the workers when a deleted app's files have to go.
	// Nil when worker hosting is disabled.
	workerDialer worker.AgentDialer

	// secretsCleaner removes an app's retained external provider resources on
	// delete. The field name is legacy. Nil when no managed cleanup is needed.
	// Set via SetSecretsCleaner.
	secretsCleaner appSecretsCleaner

	// clustered is true when the server is running against a shared Postgres
	// backend (multiple control-plane instances). When false, all cluster-only
	// code paths (desired_state writes, fleet drain wait) are skipped and the
	// single-node behavior is byte-for-byte identical to the pre-cluster path.
	clustered bool

	// instanceID is the unique identifier of this control-plane instance, used
	// to exclude this instance's own replica_sessions rows from the fleet wait
	// (its exact local count is already handled by the local drain wait).
	instanceID string

	// deployToken is the legacy in-memory adapter used by SetDeployToken. Normal
	// production startup persists the environment credential hash in api_keys.
	deployToken *auth.DeployToken
	deployRun   func(deploy.Params) (*deploy.PoolResult, error)
	// outcomeRetrySleep waits between attempts to record a settings redeploy
	// outcome; nil means time.Sleep. Tests replace it to act between attempts.
	outcomeRetrySleep func(time.Duration)
	// Generation cutover is split into independently testable durable and
	// in-memory publication phases.
	promoteDeployment       func(int64, *db.ManifestGroupAccess) error
	activateProxyGeneration func(string, int64) (int64, error)
	// beforeIdleDeregister runs after a stop-first deploy was admitted because
	// the app was not in use and before the route is removed; nil in production.
	beforeIdleDeregister func(slug string)
	// beforeDeployLock runs after a deploy passed the wait for an earlier
	// version's cleanup and before it takes the app operation lock; nil in
	// production.
	beforeDeployLock  func(slug string)
	availableMemoryMB func() (int, error)
	availableCPUCores func() (float64, error)
	cpuQuotaReader    *admission.CgroupReader
	// deployReplica boots a single replica at one index, used by the autoscale
	// scale-up primitive to grow a pool by one without cycling the whole pool.
	// Defaults to deploy.RunReplica; overridable in tests.
	deployReplica func(deploy.Params, int) (*deploy.Result, error)
	// resumeReplica thaws a single warm-frozen replica at one index (SIGCONT +
	// abbreviated readiness probe + proxy re-register), the fast counterpart of
	// deployReplica used when a warm-parked replica was suspended rather than
	// stopped. Defaults to deploy.ResumeReplica; overridable in tests.
	resumeReplica func(deploy.Params, int) (*deploy.Result, error)

	pythonInstrumentationBuilds sync.Map // deployment ID -> active preparation
	preparePythonOverlay        func(context.Context, deploy.Params, func(func() error) error) error

	// deployLocksMu guards the deployLocks map. Each slug gets its own
	// sync.Mutex which serializes deploy/restart/rollback/stop/delete
	// operations for that app: a deploy in flight blocks a concurrent
	// restart on the same slug. Different slugs are independent. The async
	// redeployApp goroutine waits for this lock so a replica change is always
	// applied even when an HTTP-driven deploy is already running.
	deployLocksMu        sync.Mutex
	deployLocks          map[string]*sync.Mutex
	appOperationLockDir  string
	operationAdmissionMu sync.RWMutex
	operationsPaused     bool
	// deployInFlight tracks slugs whose deploy lock is currently held, so
	// DeployInFlight can answer without a try-lock. Guarded by deployLocksMu.
	deployInFlight map[string]struct{}

	// dataLocksMu guards the dataLocks map. Each slug gets its own
	// sync.Mutex held across the quota-check + write phase of handleDataPut
	// so two concurrent uploads cannot each read the pre-write usage and
	// jointly exceed the per-app quota. This lock is separate from
	// deployLocks so a slow upload does not block deploys/restarts.
	dataLocksMu sync.Mutex
	dataLocks   map[string]*sync.Mutex

	// appMutations holds the striped locks behind appMutationFence.
	appMutations [appMutationStripes]sync.RWMutex

	// dataLockWait, when set, is called as an upload starts waiting for the
	// per-slug data lock. Tests use it to know an upload is past its
	// authorization.
	dataLockWait func(slug string)

	// logHeartbeat is the heartbeat interval of followed logs; tests shorten it.
	logHeartbeat time.Duration

	// appMutationAuthorized, when set, is called once a request that changes
	// an app has been authorized for it, before it writes. Tests use it to
	// hold a mutation in that window.
	appMutationAuthorized func(r *http.Request)

	// redeployMu guards redeployInFlight, a per-slug reference count of pending
	// pool cycles. The PATCH handler increments synchronously before launching
	// each async redeployApp goroutine, so the first GET after the PATCH always
	// observes the redeploy in flight even though the app row still reads
	// "running". Every launched goroutine decrements exactly once on return,
	// whether it performed the restart or skipped because another operation held
	// the deploy lock. Reference counting keeps the marker set while the active
	// pool-cycler is still running (a coalesced skip only drops its own
	// reference) yet guarantees the marker is released even when the lock holder
	// is an unrelated operation that never cycles the pool. handleGetApp surfaces
	// a positive count as redeploy_in_flight so a --wait client polls until the
	// new pool is up.
	redeployMu       sync.Mutex
	redeployInFlight map[string]int

	// A manual resize stops at the first error. Retain its one unrecorded
	// stop so a later resize can finish the write before counting workers.
	pendingManualStops sync.Map // app ID -> *db.Replica

	// Only cleanup writes that could not reach the database. Per-app
	// operations serialize changes to the IDs for a given app.
	pendingUploadCleanup sync.Map // app ID -> []int64 (deployment IDs)

	// Version directories of uploads whose deploy request has not finished.
	// They are on disk before the deploy holds the app operation lock, so
	// retention run by another deploy must be told to leave them alone.
	uploadsInFlight sync.Map // bundle dir -> struct{}

	// Generation retirement is server-owned work. Cancellation prevents cleanup
	// retries from outliving shutdown; durable deployment_replicas rows let the
	// next owner resume safely.
	generationCtx               context.Context
	generationCancel            context.CancelFunc
	generationWG                sync.WaitGroup
	generationRetirements       sync.Map
	unlockedReadinessOperations int

	// failDeploymentRetryBase is the first wait before retrying a failed
	// write that ends a deployment; zero means one second.
	failDeploymentRetryBase time.Duration
}

// markRedeployInFlight adds one reference for slug's pending pool cycle. Each
// mark is balanced by exactly one clearRedeployInFlight in the launched
// redeployApp goroutine.
func (s *Server) markRedeployInFlight(slug string) {
	s.redeployMu.Lock()
	defer s.redeployMu.Unlock()
	if s.redeployInFlight == nil {
		s.redeployInFlight = make(map[string]int)
	}
	s.redeployInFlight[slug]++
}

// clearRedeployInFlight drops one reference for slug, removing the entry when
// the count reaches zero. Never decrements below zero.
func (s *Server) clearRedeployInFlight(slug string) {
	s.redeployMu.Lock()
	defer s.redeployMu.Unlock()
	if s.redeployInFlight[slug] <= 1 {
		delete(s.redeployInFlight, slug)
		return
	}
	s.redeployInFlight[slug]--
}

// isRedeployInFlight reports whether an asynchronous pool reconfiguration
// (resize or restart) is queued or executing.
func (s *Server) isRedeployInFlight(slug string) bool {
	s.redeployMu.Lock()
	defer s.redeployMu.Unlock()
	return s.redeployInFlight[slug] > 0
}

// AlwaysOwner is the ownership predicate of an instance that never contends
// for the control-plane lease.
func AlwaysOwner() bool { return true }

// Unfenced is the lease source of an instance with no elector: lease-checked
// writes run without a fence.
func Unfenced() *db.OwnerLease { return nil }

// NewStandalone constructs a Server that is permanently the control-plane
// owner and writes unfenced. It is for a single process with no elector, which
// is every test server; a server that takes part in leader election uses New
// and wires SetOwnership and SetOwnerLease from its elector.
func NewStandalone(cfg *config.Config, store *db.Store, manager *process.Manager, prx *proxy.Proxy) *Server {
	s := New(cfg, store, manager, prx)
	s.SetOwnership(AlwaysOwner)
	s.SetOwnerLease(Unfenced)
	return s
}

// New constructs a Server and wires up all routes. manager and prx may be nil
// when running in test contexts that exercise only auth/data handlers. The
// returned server refuses every mutation until SetOwnership and SetOwnerLease
// are called.
func New(cfg *config.Config, store *db.Store, manager *process.Manager, prx *proxy.Proxy) *Server {
	appsDir := cfg.Storage.AppsDir
	if appsDir == "" {
		// Production always configures AppsDir. Keep lightweight test servers out
		// of the source tree while retaining a shared fence namespace.
		appsDir = filepath.Join(os.TempDir(), "shinyhub-api")
	}
	appOperationLockDir := filepath.Join(appsDir, storage.LockDirName)
	if err := os.MkdirAll(appOperationLockDir, 0o750); err != nil {
		slog.Error("create app operation lock directory", "path", appOperationLockDir, "err", err)
	}
	generationCtx, generationCancel := context.WithCancel(context.Background())
	s := &Server{
		preparePythonOverlay:    deploy.PrepareExistingPythonInstrumentation,
		trustedVerifier:         trustedpublish.NewVerifier(nil),
		cfg:                     cfg,
		store:                   store,
		manager:                 manager,
		proxy:                   prx,
		sampler:                 &process.GopsutilSampler{},
		loginLimiter:            newLoginLimiter(store, loginRateLimit, loginRateWindow),
		deployLimiter:           newKeyedRateLimiter(10, time.Minute),
		userLimiter:             newKeyedRateLimiter(5, time.Minute),
		tokenLimiter:            newKeyedRateLimiter(20, time.Minute),
		dataLimiter:             newKeyedRateLimiter(120, time.Minute),
		actionLimiter:           newKeyedRateLimiter(30, time.Minute),
		logHeartbeat:            logHeartbeatInterval,
		oauthLimiter:            newKeyedRateLimiter(20, time.Minute),
		oidcLoginLimiter:        newKeyedRateLimiter(600, time.Minute),
		oidcCallbackLimiter:     newKeyedRateLimiter(600, time.Minute),
		oidcLogoutLimiter:       newKeyedRateLimiter(600, time.Minute),
		connectLimiter:          newKeyedRateLimiter(60, time.Minute),
		authFailLimiter:         newKeyedRateLimiter(30, time.Minute),
		deployRun:               deploy.Run,
		deployReplica:           deploy.RunReplica,
		resumeReplica:           deploy.ResumeReplica,
		promoteDeployment:       store.PromoteHandoff,
		activateProxyGeneration: prx.ActivateGeneration,
		availableMemoryMB:       hostAvailableMemoryMB,
		appOperationLockDir:     appOperationLockDir,
		generationCtx:           generationCtx,
		generationCancel:        generationCancel,
	}
	if cfg.OAuth.GitHub.ClientID != "" {
		s.github = oauth.NewGitHub(
			cfg.OAuth.GitHub.ClientID,
			cfg.OAuth.GitHub.ClientSecret,
			cfg.OAuth.GitHub.CallbackURL,
		)
	}
	if cfg.OAuth.Google.ClientID != "" {
		s.googleOAuth = oauth.NewGoogle(
			cfg.OAuth.Google.ClientID,
			cfg.OAuth.Google.ClientSecret,
			cfg.OAuth.Google.CallbackURL,
		)
	}
	s.router = s.buildRouter()
	return s
}

// Close stops and joins server-owned generation cleanup workers. Runtime
// identities remain durable when shutdown interrupts cleanup, so recovery can
// resume without guessing which process belongs to which deployment.
func (s *Server) Close() {
	if s.generationCancel != nil {
		s.generationCancel()
	}
	s.generationWG.Wait()
}

// Router returns the fully-configured http.Handler.
func (s *Server) Router() http.Handler { return s.router }

// SetExternalLogReader enables optional, on-demand reads from provider-owned
// log storage. A nil reader leaves the credential-free console handoff intact.
func (s *Server) SetExternalLogReader(reader process.ExternalLogReader) {
	s.providerLogs = newProviderLogCoordinator(reader)
}

// SetUsagePolicy enables synchronous at-rest scrubbing when an app manager
// chooses a stricter usage identity override.
func (s *Server) SetUsagePolicy(policy *usage.Policy) { s.usagePolicy = policy }

// Config returns the server's configuration. Exposed for tests that need to
// locate temp directories (e.g. AppsDir, AppDataDir) created by the test helper.
func (s *Server) Config() *config.Config { return s.cfg }

// withTierPlacement fills the tier-routing fields (Placement, TierOrder,
// DefaultTier) on p from the app's persisted placement and the server's
// configured tiers. Every deploy/redeploy/rollback site routes its replicas
// through this helper so a single app's placement is applied identically
// regardless of which control-plane action triggered the pool launch.
func (s *Server) withTierPlacement(p deploy.Params, app *db.App) deploy.Params {
	p.AppID = app.ID
	p.StartupSampler = s.sampler
	p.Placement = app.PlacementMap()
	p.TierOrder = s.cfg.Runtime.TierOrder()
	p.DefaultTier = s.cfg.Runtime.DefaultTierName()
	// Worker isolation fields are propagated through every deploy.Params so
	// deploy.Run can call SetPoolMode with the correct mode and parameters.
	p.WorkerIsolation = app.WorkerIsolation
	p.DefaultWorkerIsolation = s.cfg.Runtime.DefaultWorkerIsolation
	p.WorkerGroupedSize = app.WorkerGroupedSize
	p.WorkerMaxWorkers = app.WorkerMaxWorkers
	p.WorkerWarmSpares = app.WorkerWarmSpares
	if p.DeploymentID > 0 {
		deploymentID := p.DeploymentID
		mode := deploy.ResolveWorkerIsolation(p.WorkerIsolation, p.DefaultWorkerIsolation)
		launchApp := *app
		p.RecordRuntimePolicy = func() error {
			return s.recordLaunchIsolation(&launchApp, deploymentID, mode)
		}
	}
	// Pin a shared-mount consumer to the worker(s) hosting its source data so
	// each replica lands beside the data it mounts. resolveColocation returns no
	// pin (and no error) for the common case of no shared mounts or a
	// deterministic single-worker/native placement. An infeasible colocation is
	// surfaced as a 409 by the checkColocatedShared precheck on user-facing deploy
	// paths; the internal recovery paths (restore/redeploy) that reach here
	// without that precheck fall back to unconstrained placement rather than
	// failing the recovery, and an unsatisfiable mount then fails its own health
	// check.
	if pins, err := s.resolveColocation(app.ID, s.tiersForApp(app)); err == nil {
		p.ColocateWorkers = pins
	}
	return p
}

// SetNodeForTier injects the tier-to-node resolver used to reject cross-node
// shared mounts. Wired at startup from the worker registry; left nil when
// worker hosting is disabled. Must be called before the server begins handling
// requests.
func (s *Server) SetNodeForTier(fn func(tier string) string) { s.nodeForTier = fn }

// SetWorkerRegistry injects the worker registry backing the admin fleet
// endpoints (list and revoke). Wired at startup from the worker registry; left
// nil when worker hosting is disabled. Must be called before the server begins
// handling requests.
func (s *Server) SetWorkerRegistry(reg *worker.Registry) { s.workerReg = reg }

// SetWorkerCutter injects the owner of the connections to workers, so a
// revocation can end them. Like SetWorkerRegistry it is wired at startup and
// stays nil when worker hosting is disabled.
func (s *Server) SetWorkerCutter(cutter worker.WorkerCutter) { s.workerCutter = cutter }

// SetWorkerDialer injects the dialer app deletion uses to have the workers
// remove the app's files. Like SetWorkerRegistry it is wired at startup and
// stays nil when worker hosting is disabled.
func (s *Server) SetWorkerDialer(dialer worker.AgentDialer) { s.workerDialer = dialer }

// tiersForApp returns the tiers an app's replicas run on: the keys of its
// placement, or the default tier when no explicit placement is set.
func (s *Server) tiersForApp(app *db.App) []string {
	pm := app.PlacementMap()
	if len(pm) == 0 {
		return []string{s.cfg.Runtime.DefaultTierName()}
	}
	out := make([]string, 0, len(pm))
	for tier := range pm {
		out = append(out, tier)
	}
	return out
}

// checkColocatedShared rejects a boot whose consumer (running on consumerTiers)
// cannot be placed beside every app it mounts shared data from. It is the
// user-facing precheck: it surfaces the same infeasibility resolveColocation
// reports, as an error the deploy handlers turn into a 409.
func (s *Server) checkColocatedShared(appID int64, consumerTiers []string) error {
	_, err := s.resolveColocation(appID, consumerTiers)
	return err
}

// ColocationPins returns the worker node ids a shared-mount consumer must be
// pinned to so each replica co-locates with its source data, or nil when there
// is no colocation constraint or it cannot currently be satisfied. It is the
// best-effort form of resolveColocation (it swallows the infeasibility error)
// exposed so the lifecycle watchdog's single-replica restart pins a recovered
// replica to the same worker set the full deploy uses; an unsatisfiable pin
// falls back to unconstrained placement rather than wedging recovery.
func (s *Server) ColocationPins(app *db.App) []string {
	pins, err := s.resolveColocation(app.ID, s.tiersForApp(app))
	if err != nil {
		return nil
	}
	return pins
}

// resolveColocation determines how a shared-mount consumer must be placed so each
// replica lands on a node that also hosts every source's provisioned data
// (shared mounts resolve to the source's local app-data on whatever node the
// replica runs on, so the source must have a replica there).
//
// It returns:
//   - (nil, nil) when there is no constraint: no tier resolver (single-node
//     operation), no shared mounts, or a deterministic single-worker/native
//     placement that the node-equality check below already governs.
//   - (pins, nil) a sorted, de-duplicated set of worker node ids when the
//     consumer touches a multi-worker tier and a common worker hosts the data;
//     the caller pins the pool to these.
//   - (nil, err) when colocation is infeasible.
func (s *Server) resolveColocation(appID int64, consumerTiers []string) ([]string, error) {
	if s.nodeForTier == nil {
		return nil, nil
	}
	sources, err := s.store.ListSharedDataSources(appID)
	if err != nil {
		return nil, fmt.Errorf("list shared data sources: %w", err)
	}
	if len(sources) == 0 {
		return nil, nil
	}
	sourceTiers := make(map[string][]string, len(sources))
	for _, m := range sources {
		srcApp, err := s.store.GetAppBySlug(m.SourceSlug)
		if err != nil {
			return nil, fmt.Errorf("load shared source %q: %w", m.SourceSlug, err)
		}
		sourceTiers[m.SourceSlug] = s.tiersForApp(srcApp)
	}
	// A multi-worker tier breaks the deterministic tier->node assumption the
	// node-equality check relies on (it maps each tier to one node, but placement
	// may pick any of a tier's workers). When that ambiguity can affect this
	// consumer, resolve the pin from where the source's data actually lives
	// instead.
	if s.workerReg != nil && s.needsColocationPins(consumerTiers, sourceTiers) {
		return s.colocationPins(consumerTiers, sources)
	}
	// Deterministic single-worker/native placement: the node-equality check is
	// sound. No pin is needed (placement has no spread to constrain).
	if err := deploy.CheckColocatedShared(consumerTiers, sourceTiers, s.nodeForTier); err != nil {
		return nil, err
	}
	return nil, nil
}

// needsColocationPins reports whether colocation must be resolved by pinning the
// consumer to specific source-hosting workers rather than by the deterministic
// tier->node equality check.
//
// Pinning is required when:
//   - the consumer is itself placed on a multi-worker tier: its replicas spread
//     across that tier's workers, so we must constrain which worker each lands
//     on; or
//   - the consumer is placed on a worker-backed tier AND a source spans a
//     multi-worker tier: the source's representative tier->node mapping is
//     ambiguous, so node-equality cannot reliably decide whether the consumer's
//     worker hosts the source's data.
//
// A consumer placed entirely on control-plane tiers (no workers) has a fixed
// node, so node-equality soundly matches it against a source's control-plane
// replica regardless of the source's extra multi-worker spread; such a consumer
// must NOT be dragged into the pin path, where it has no worker and would be
// rejected.
func (s *Server) needsColocationPins(consumerTiers []string, sourceTiers map[string][]string) bool {
	if s.anyMultiWorkerTier(consumerTiers) {
		return true
	}
	if !s.anyRemoteTier(consumerTiers) {
		return false
	}
	for _, tiers := range sourceTiers {
		if s.anyMultiWorkerTier(tiers) {
			return true
		}
	}
	return false
}

// anyMultiWorkerTier reports whether any of tiers is backed by more than one up
// worker.
func (s *Server) anyMultiWorkerTier(tiers []string) bool {
	for _, t := range tiers {
		if len(s.workerReg.WorkersForTier(t)) > 1 {
			return true
		}
	}
	return false
}

// anyRemoteTier reports whether any of tiers is backed by at least one up worker
// (i.e. is not a control-plane/native-only tier).
func (s *Server) anyRemoteTier(tiers []string) bool {
	for _, t := range tiers {
		if len(s.workerReg.WorkersForTier(t)) > 0 {
			return true
		}
	}
	return false
}

// colocationPins computes the worker node ids a consumer on consumerTiers must be
// pinned to so each replica co-locates with every source's running data. It
// intersects the workers that host a running replica of every source with the
// workers backing the consumer's tiers. An empty intersection, or a consumer
// that also runs on a native tier (whose replicas cannot reach worker-hosted
// data), is infeasible.
func (s *Server) colocationPins(consumerTiers []string, sources []*db.SharedDataMount) ([]string, error) {
	consumerWorkers := make(map[string]bool)
	nativeConsumerTier := false
	var remoteTiers []string
	for _, t := range consumerTiers {
		ws := s.workerReg.WorkersForTier(t)
		if len(ws) == 0 {
			nativeConsumerTier = true
			continue
		}
		remoteTiers = append(remoteTiers, t)
		for _, w := range ws {
			consumerWorkers[w.NodeID] = true
		}
	}

	// ColocateWorkers is a flat worker set applied round-robin to every tier's
	// replicas, so it can confine at most one worker tier: a worker belonging to
	// one tier would otherwise be stamped onto another tier's replica and
	// rejected as a wrong-tier target. A consumer spanning multiple worker tiers
	// must therefore be rejected rather than deployed onto an unexecutable plan.
	if len(remoteTiers) > 1 {
		sort.Strings(remoteTiers)
		return nil, fmt.Errorf(
			"shared mount cannot be co-located: the consumer is placed on multiple worker tiers %v; place it on a single worker tier so its replicas can pin to the source's worker",
			remoteTiers)
	}

	// common = workers hosting a running replica of every source.
	var common map[string]bool
	for _, m := range sources {
		hosts, err := s.store.RunningReplicaWorkersForSlug(m.SourceSlug)
		if err != nil {
			return nil, fmt.Errorf("running replica workers for %q: %w", m.SourceSlug, err)
		}
		hset := make(map[string]bool, len(hosts))
		for _, h := range hosts {
			hset[h] = true
		}
		if common == nil {
			common = hset
			continue
		}
		for n := range common {
			if !hset[n] {
				delete(common, n)
			}
		}
	}

	pins := make([]string, 0, len(common))
	for n := range common {
		if consumerWorkers[n] {
			pins = append(pins, n)
		}
	}
	sort.Strings(pins)
	if len(pins) == 0 {
		return nil, fmt.Errorf(
			"shared mount cannot be co-located: no worker backing the consumer's tier hosts a running replica of every mounted source; deploy the sources onto a shared worker first")
	}
	if nativeConsumerTier {
		return nil, fmt.Errorf(
			"shared mount cannot be co-located: the consumer also runs on a control-plane tier whose replicas cannot reach worker-hosted source data")
	}
	return pins, nil
}

// SetSampler replaces the metrics sampler. Must be called before the server
// begins handling requests; it is not safe to call concurrently with ServeHTTP.
func (s *Server) SetSampler(sampler process.Sampler) { s.sampler = sampler }

// SetHistory wires the in-memory metrics-history store that serves the Trends
// endpoint. nil (the default) means history collection is disabled: the endpoint
// returns an empty series. Must be called before the server begins handling
// requests.
func (s *Server) SetHistory(h *history.Store) { s.history = h }

// SetOIDCProvider sets the OIDC provider after the server is constructed.
// Must be called before the server begins handling requests.
func (s *Server) SetOIDCProvider(p *oauth.OIDCProvider) {
	s.oidcProvider = p
	if p != nil && s.cfg.OAuth.OIDC.GraphGroups {
		p.EnableEntraGroups()
	}
}

// SetSecretsKey sets the AES-256 key used to decrypt per-app secret env vars.
// Must be called before the server begins handling requests.
func (s *Server) SetSecretsKey(k []byte) { s.secretsKey = k }

// appSecretsCleaner removes an app's retained external resources on delete.
// Managed runtimes implement it; nil disables the step.
type appSecretsCleaner interface {
	CleanupApp(ctx context.Context, appID int64) error
}

// SetSecretsCleaner wires external resource cleanup invoked on app delete.
// The legacy method name is retained for compatibility. Must be called before
// the server handles requests.
func (s *Server) SetSecretsCleaner(c appSecretsCleaner) { s.secretsCleaner = c }

// cleanupAppSecrets runs the external secret-backend cleanup for a deleted app,
// or is a no-op when no cleaner is wired.
func (s *Server) cleanupAppSecrets(ctx context.Context, appID int64) error {
	if s.secretsCleaner == nil {
		return nil
	}
	return s.secretsCleaner.CleanupApp(ctx, appID)
}

// SetJobs wires the schedule-runner and the cron scheduler into the API server.
// Must be called before the server begins handling requests.
func (s *Server) SetJobs(j *jobs.Manager, sc *scheduler.Scheduler) {
	s.jobs = j
	s.scheduler = sc
	if j != nil {
		j.SetUnsafePublicationHandler(func(appID int64, slug, status string) {
			slog.Warn("producer write did not complete; stopping consumers and quarantining app",
				"app_id", appID, "slug", slug, "run_status", status)
			if s.manager != nil {
				consumers := s.manager.AllForSlug(slug)
				if err := s.manager.StopConfirmed(slug); err != nil && !errors.Is(err, process.ErrReplicaNotFound) {
					slog.Error("stop consumers after producer failure", "app_id", appID, "slug", slug, "run_status", status, "err", err)
				} else {
					for _, info := range consumers {
						// Partial deployments and crashed replicas leave empty slots.
						if info == nil {
							continue
						}
						if err := s.store.ClearReplicaRuntimeIdentity(appID, info.Index); err != nil && !errors.Is(err, db.ErrNotFound) {
							slog.Error("clear producer quarantine consumer identity", "slug", slug, "index", info.Index, "err", err)
						}
					}
				}
			}
			if s.proxy != nil {
				s.proxy.Deregister(slug)
			}
		})
	}
}

// SetSleepOp wires the operator-requested hibernation executor
// (lifecycle.Watcher.SleepNow). Call once at startup after the watcher is built;
// leaving it unset makes POST /api/apps/{slug}/sleep report 503.
func (s *Server) SetSleepOp(fn func(slug string) error) {
	s.sleepNow = fn
}

// SetOwnership wires the predicate reporting whether this instance holds the
// control-plane ownership lease. Mutating API requests are rejected with 503 on
// a non-owner so that during a zero-downtime handoff only the lease owner
// mutates cluster state. Call this once during startup before the server begins
// handling requests; it is not safe to call concurrently with live traffic.
func (s *Server) SetOwnership(isOwner func() bool) {
	s.isOwner = isOwner
}

// SetOwnerLease wires the source of this instance's control-plane lease
// (instance ID and fencing epoch; epoch 0 when not the owner). Call it once
// during startup, alongside SetOwnership.
func (s *Server) SetOwnerLease(lease func() *db.OwnerLease) {
	s.ownerLease = lease
}

// SetCluster marks this instance as part of a multi-instance cluster and
// records its unique identity. In clustered mode, ScaleDown also writes
// desired_state to the DB before the drain wait and polls the fleet-wide
// session count (excluding this instance) alongside the local count. Must be
// called before the server begins handling requests; not safe to call
// concurrently with live traffic.
func (s *Server) SetCluster(instanceID string) {
	s.clustered = true
	s.instanceID = instanceID
}

// ownerGuard rejects cluster-state mutations on a non-owner instance with 503.
// Reads (GET/HEAD/OPTIONS) and the auth endpoints always pass so the read-only
// dashboard stays usable and users can still log in/out during a handoff.
func (s *Server) ownerGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		// The authenticated dashboard must stay usable during a handoff so a user
		// can still end their session. Logout is the only mutating auth route in
		// this group; /api/auth/me is a GET already passed above. Keep this an
		// explicit allowlist so any future /api/auth mutation is gated unless
		// deliberately added here.
		switch r.URL.Path {
		case "/api/auth/logout", "/api/auth/me":
			next.ServeHTTP(w, r)
			return
		}
		// Hold the shared fleet mutation fence for the entire request, including
		// upload/extraction and any wait before the per-app lock. Successor startup
		// takes the exclusive side, so a request admitted by a retiring owner cannot
		// resume mutation after recovery has already passed that app.
		releaseMutation, err := s.acquireFleetMutationFence(unix.LOCK_SH)
		if err != nil {
			w.Header().Set("Retry-After", "2")
			writeError(w, http.StatusServiceUnavailable, "control-plane mutation fence unavailable, retry")
			return
		}
		defer releaseMutation()
		if s.isOwner != nil && s.isOwner() {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusServiceUnavailable, "control-plane handoff in progress, retry")
	})
}

// SetLoginLimiterWindowForTest rebuilds the login limiter with a different
// window, keeping the production limit.
//
// The limiter is a FIXED window bucketed on floor(now/window), not a sliding
// one, so a burst of attempts that straddles a window boundary starts a fresh
// count and the over-limit attempt is legitimately allowed. At the production
// window of one minute, a test firing a burst of logins has a real chance of
// crossing a minute tick - roughly the burst duration over sixty seconds. That
// is what made TestLoginRateLimit_BlocksAfterThreshold flaky on Postgres, where
// every attempt pays a database round trip on top of bcrypt.
//
// A long window removes the straddle without changing the behaviour under test:
// the limit, the backend, and the code path are all still the production ones.
// Must be called before the server begins handling requests.
func (s *Server) SetLoginLimiterWindowForTest(window time.Duration) {
	s.loginLimiter = newLoginLimiter(s.store, loginRateLimit, window)
}

// SetDeployRunForTest replaces the deploy.Run hook used by maybeRestartForChange.
// Must be called before the server begins handling requests; intended for tests.
func (s *Server) SetDeployRunForTest(fn func(deploy.Params) (*deploy.PoolResult, error)) {
	s.deployRun = fn
}

// SetGenerationCutoverForTest replaces cutover seams so tests can inject a
// failure between runtime selection, durable publication, and proxy publish.
// It must be called before the server handles requests.
func (s *Server) SetGenerationCutoverForTest(
	promote func(int64, *db.ManifestGroupAccess) error,
	activateProxy func(string, int64) (int64, error),
) {
	if promote != nil {
		s.promoteDeployment = promote
	}
	if activateProxy != nil {
		s.activateProxyGeneration = activateProxy
	}
}

// SetBeforeIdleDeregisterForTest installs a hook that runs between a stop-first
// deploy being admitted for an app that is not in use and the removal of its
// route, so a test can connect a session inside that window. It must be called
// before the server handles requests.
func (s *Server) SetBeforeIdleDeregisterForTest(fn func(slug string)) {
	s.beforeIdleDeregister = fn
}

// SetAvailableMemoryForTest replaces host memory sampling for deterministic
// handoff admission tests. It must be called before serving requests.
func (s *Server) SetAvailableMemoryForTest(fn func() (int, error)) {
	if fn != nil {
		s.availableMemoryMB = fn
	}
}

// SetAvailableCPUForTest replaces node CPU headroom sampling before requests start.
func (s *Server) SetAvailableCPUForTest(fn func() (float64, error)) {
	if fn != nil {
		s.availableCPUCores = fn
	}
}

// SetCPUQuotaReaderForTest models the kernel quota boundary for synthetic
// runtimes. Nil retains the real kernel reader. Call before requests start.
func (s *Server) SetCPUQuotaReaderForTest(reader *admission.CgroupReader) {
	s.cpuQuotaReader = reader
}

// SetDeployToken installs a pre-shared deploy credential. Must be called before
// the server begins handling requests; it is not safe to call concurrently with
// ServeHTTP.
func (s *Server) SetDeployToken(t *auth.DeployToken) { s.deployToken = t }

// SetTraceBuffer wires the proxy's ring buffer of recent slow/error spans into
// the API server so the /api/apps/{slug}/traces handler can surface them. May
// be nil when tracing is disabled — the handler then returns an empty list.
// Must be called before the server begins handling requests.
func (s *Server) SetTraceBuffer(b *tracing.Buffer) { s.traceBuffer = b }

// SetMetrics wires the Prometheus registry whose middleware records per-request
// counters and latencies for the API router. May be nil (the default) to leave
// metrics disabled. Must be called before the server begins handling requests;
// it is not safe to call concurrently with ServeHTTP.
func (s *Server) SetMetrics(m *metrics.Registry) { s.metrics = m }

// SetRenderPacingCores records the effective host cores (and the source that won)
// used to compute the render-pacing cap suggestion. Called once at startup; Detect
// is never invoked on the request path.
func (s *Server) SetRenderPacingCores(cores float64, source string) {
	s.renderPacingCores = cores
	s.renderPacingSource = source
}

// SetHostCapacity records the size of the box this server runs on, so Overview
// can measure fleet usage against something real when no app carries an
// enforced per-replica limit. Called once at startup; the detection reads
// (cgroup files, sysctl) never happen on the request path.
//
// memoryMB is 0 when no source could report the host's memory. That is
// published as an absent key rather than as a host with no memory, so the
// dashboard can say it does not know instead of drawing a full meter.
func (s *Server) SetHostCapacity(cores float64, coresSource string, memoryMB int, memorySource string) {
	if cores <= 0 {
		s.hostCapacity = nil
		return
	}
	hc := &HostCapacity{Cores: cores, CoresSource: coresSource}
	if memoryMB > 0 {
		hc.MemoryMB = memoryMB
		hc.MemorySource = memorySource
	}
	s.hostCapacity = hc
}

// recordDeploy increments the deploy-outcome counter when metrics are enabled.
// result is "success" or "failure". A no-op when metrics are disabled.
func (s *Server) recordDeploy(result string) {
	if s.metrics != nil {
		s.metrics.RecordDeploy(result)
	}
}

// SetTracer wires the OpenTelemetry tracer whose middleware records one server
// span per API request, exported to the configured OTLP endpoint. May be nil
// (the default) to leave server tracing disabled. Must be called before the
// server begins handling requests; it is not safe to call concurrently with
// ServeHTTP.
func (s *Server) SetTracer(t *servertrace.Tracer) { s.tracer = t }

// keyLookup satisfies auth.APIKeyLookup by checking the legacy in-memory
// deploy-token adapter first, then falling back to persisted credentials. New
// production startup paths sync the environment token into api_keys; the
// adapter remains for compatibility tests and embedders using SetDeployToken.
func (s *Server) keyLookup(keyHash string) (*auth.ContextUser, *auth.CredentialInfo, error) {
	if s.deployToken.Matches(keyHash) {
		return s.deployTokenIdentity()
	}
	u, key, err := s.store.AuthenticateAPIKey(keyHash)
	if err != nil {
		return nil, nil, err
	}
	contextUser, credential, err := s.apiKeyIdentity(u, key)
	if err != nil {
		return nil, nil, err
	}
	// Refresh the usage stamp at most about once a minute per key: coarse
	// enough to keep the write off the auth hot path, fresh enough for a
	// credential inventory. Best-effort - a failed touch never fails auth.
	if key.LastUsedAt == nil || time.Since(*key.LastUsedAt) >= time.Minute {
		if err := s.store.TouchAPIKey(key.ID, time.Now().UTC()); err != nil {
			slog.Warn("api key touch failed", "key_id", key.ID, "err", err)
		}
	}
	return contextUser, credential, nil
}

// deployTokenIdentity returns the identity of the legacy in-memory deploy
// token, which the caller has matched.
func (s *Server) deployTokenIdentity() (*auth.ContextUser, *auth.CredentialInfo, error) {
	u := s.deployToken.User()
	if u == nil {
		return nil, nil, fmt.Errorf("deploy token has no associated user")
	}
	// SetDeployToken predates explicit principals, so callers may provide a
	// legacy ContextUser. The credential kind itself is authoritative here:
	// it always represents the platform deployment service account.
	u.PrincipalType = "service_account"
	u.ServiceAccountKey = "deployment"
	u.ManagedBy = "platform"
	return u, &auth.CredentialInfo{Type: "deploy_token", ManagedBy: "configuration"}, nil
}

// apiKeyIdentity returns the identity a stored credential authenticates as. An
// error means the credential authenticates nobody.
func (s *Server) apiKeyIdentity(u *db.User, key db.APIKeyInfo) (*auth.ContextUser, *auth.CredentialInfo, error) {
	var publisher, fingerprint string
	if strings.HasPrefix(key.ExternalID, "trusted:") {
		publisher = s.trustedCredentialPublisher(key)
		if publisher == "" {
			return nil, nil, fmt.Errorf("trusted publisher policy no longer authorizes this credential")
		}
		fingerprint = strings.Split(key.ExternalID, ":")[1]
	}
	if u.PrincipalType == "service_account" {
		if key.CredentialType != "service" && key.CredentialType != "deploy_token" {
			return nil, nil, fmt.Errorf("service account credential has invalid type")
		}
	} else if key.CredentialType != "personal" {
		return nil, nil, fmt.Errorf("service credential is not owned by a service account")
	}
	contextUser := u.ContextUser()
	credentialType := "api_key"
	if u.PrincipalType == "service_account" {
		contextUser.Role = key.CredentialRole
		contextUser.AppScope = key.AppScope
		contextUser.AppScopeRestricted = !key.Unrestricted
		credentialType = key.CredentialType
	}
	if publisher != "" {
		credentialType = "trusted_publishing"
	}
	return contextUser, &auth.CredentialInfo{
		Type:          credentialType,
		PublisherName: publisher, PublisherFingerprint: fingerprint,
		ID:         key.ID,
		Name:       key.Name,
		ManagedBy:  key.ManagedBy,
		CreatedAt:  &key.CreatedAt,
		LastUsedAt: key.LastUsedAt,
		ExpiresAt:  key.ExpiresAt,
	}, nil
}

// userLookup satisfies auth.UserLookup by re-resolving the user against the
// live DB on every JWT-authenticated request. This is what makes role
// downgrades and account deletions take effect immediately, instead of
// remaining in force until the JWT expires.
func (s *Server) userLookup(userID int64) (*auth.ContextUser, error) {
	return s.store.LookupContextUser(userID)
}

// revocationChecker returns an auth.RevocationChecker bound to the server's
// store. Returning nil for the checker (when store is unset) disables the
// revocation path, which matches the behavior expected by tests that construct
// a Server without a database.
func (s *Server) revocationChecker() auth.RevocationChecker {
	if s.store == nil {
		return nil
	}
	return s.store.IsTokenRevoked
}

func (s *Server) buildRouter() chi.Router {
	mux := chi.NewRouter()
	// Every route registered through r records its transport policy. Ordinary
	// endpoints take PolicyStandard; a route that streams, uploads or runs a
	// pool swap says so with withPolicy where it is registered.
	policies := newPolicyRouter(mux, PolicyStandard)
	s.routePolicies = policies.table
	var r chi.Router = policies
	r.Use(s.accessLog)
	r.Use(recoverAPI(slog.Default()))
	r.Use(compressJSON)

	// Public endpoints
	s.registerMCPOAuth(r)
	r.Post("/api/auth/login", s.handleLogin)
	r.With(s.rateLimitByIP(s.tokenLimiter)).Post("/api/auth/trusted-publishing", s.handleTrustedPublishing)
	r.Post("/api/auth/session", s.handleSessionLogin)
	// Server-side handoff used by the access-denied 403 page so a user signed
	// in to the wrong account can switch users in one click. Lives outside the
	// bearer+CSRF group on purpose: it's invoked by an HTML <form> POST from a
	// page that may be opened in a brand-new tab where the SPA hasn't bootstrapped
	// (so there's no CSRF token cookie yet). The handler does its own Origin/Referer
	// same-origin check; see handleSessionHandoff for the reasoning.
	r.Post("/api/auth/handoff", s.handleSessionHandoff)
	r.Post(auth.ForwardAuthResumePath, s.handleForwardAuthResume)
	r.Get(auth.ForwardAuthLogoutPath, s.handleForwardAuthLogout)
	r.With(s.rateLimitByIP(s.oauthLimiter)).Get("/api/auth/github/login", s.handleGitHubLogin)
	r.With(s.rateLimitByIP(s.oauthLimiter)).Get("/api/auth/github/callback", s.handleGitHubCallback)
	r.With(s.rateLimitByIP(s.oauthLimiter)).Get("/api/auth/google/login", s.handleGoogleLogin)
	r.With(s.rateLimitByIP(s.oauthLimiter)).Get("/api/auth/google/callback", s.handleGoogleCallback)
	r.With(s.rateLimitByIP(s.oidcLogoutLimiter)).Get("/api/auth/oidc/frontchannel-logout", s.handleOIDCFrontChannelLogout)
	r.Get("/api/auth/providers", s.handleGetProviders)
	r.With(s.rateLimitByIP(s.tokenLimiter)).Post("/api/auth/invitations/preview", s.handlePublicUserInvitation)
	r.With(s.rateLimitByIP(s.tokenLimiter)).Post("/api/auth/invitations/accept", s.handlePublicUserInvitation)
	r.With(s.rateLimitByIP(s.connectLimiter)).Get("/api/auth/cli-connect/status", s.handleCLIConnectStatus)
	r.With(s.rateLimitByIP(s.connectLimiter)).Post("/api/auth/cli-connect/register", s.handleCLIConnectRegister)
	r.With(s.rateLimitByIP(s.connectLimiter)).Post("/api/auth/cli-connect/complete", s.handleCompleteDesktopCLI)
	r.With(s.rateLimitByIP(s.oidcLoginLimiter)).Get("/api/auth/oidc/login", s.handleOIDCLogin)
	r.With(s.rateLimitByIP(s.oidcCallbackLimiter)).Get("/api/auth/oidc/callback", s.handleOIDCCallback)
	r.Get("/api/server-info", s.handleServerInfo)
	r.Get("/api/announcements/active", s.HandleActiveAnnouncements)

	// All other endpoints require either an auth header or a valid session cookie.
	bearer := auth.BearerMiddleware(s.cfg.Auth.Secret, s.keyLookup, s.userLookup, s.revocationChecker())
	csrf := auth.CSRFMiddleware(s.cfg.TrustedProxyNets)
	// MCP uses POST for read-only RPCs. Keep it outside the mutation fence,
	// but under the same authentication and CSRF rules as the REST API.
	// Registered only when enabled, so server.mcp: false leaves no endpoint
	// that authenticates callers or advertises OAuth.
	if s.cfg.Server.MCPEnabled() {
		r.Group(func(r chi.Router) {
			r.Use(s.rateLimitAuthFailures)
			r.Use(s.mcpOAuth(bearer))
			r.Use(csrf)
			r.Handle("/api/mcp", s.mcpHandler())
		})
	}
	r.Group(func(r chi.Router) {
		r.Use(s.rateLimitAuthFailures) // before bearer: observes and throttles its 401s
		r.Use(bearer)
		r.Use(csrf)
		r.Use(s.ownerGuard)
		r.Use(s.draftMutationGuard)

		// Logout is authenticated so we can revoke the caller's JWT by jti.
		// An unauthenticated logout has nothing to revoke — the client can
		// just discard its own session cookie.
		r.Post("/api/auth/logout", s.handleLogout)
		// "Sign out everywhere", the self-service half of the admin-only
		// /api/users/{id}/revoke-sessions. Logout ends presented session families;
		// this ends every session belonging to the account.
		r.Post("/api/auth/revoke-sessions", s.handleRevokeOwnSessions)
		r.Get("/api/auth/me", s.handleMe)
		r.Get("/api/auth/me/avatar", s.handleGetOwnAvatar)
		// Verifies the caller's current password before accepting a change, so
		// without a limit it is an unthrottled guessing oracle against a
		// bearer-authenticated session. Reuses the existing per-user action
		// limiter rather than adding a new one.
		r.With(rateLimitByUser(s.userLimiter), s.callerAfterBody).Patch("/api/auth/me", s.handlePatchMe) // self-service profile: photo, display name, and own password
		r.Get("/api/apps", s.handleListApps)
		r.With(rateLimitByUser(s.actionLimiter), s.callerAfterBody).Post("/api/fleet/runs", s.handleRegisterFleetRun)
		r.Get("/api/fleet/runs/{id}", s.handleGetFleetRun)
		r.With(rateLimitByUser(s.actionLimiter), s.callerAfterBody).Patch("/api/fleet/runs/{id}", s.handleUpdateFleetRun)
		// Per-user rate limit on app creation so a developer cannot cheaply grow
		// the apps table (and degrade every user's list-view latency). Uses the
		// shared per-user action limiter (30/min) - generous for fleet apply.
		r.With(rateLimitByUser(s.actionLimiter), s.callerAfterBody).Post("/api/apps", s.handleCreateApp)
		// Static metrics routes are registered before the "{slug}" wildcard so chi
		// does not treat "metrics" as an app slug.
		r.Get("/api/apps/metrics", s.handleBatchMetrics)
		r.Get("/api/apps/metrics/history", s.handleBatchMetricsHistory)
		r.Get("/api/apps/{slug}", s.handleGetApp)
		r.Get("/api/runtime-capabilities", s.handleRuntimeCapabilities)
		r.Get("/api/apps/{slug}/capabilities", s.handleRuntimeCapabilities)
		r.Get("/api/apps/{slug}/publisher-policy", s.handlePublisherPolicy)
		r.With(s.callerAfterBody).Put("/api/apps/{slug}/publisher-policy", s.handlePublisherPolicy)
		r.With(s.callerAfterBody).Post("/api/apps/{slug}/deploy-preflight", s.handleDeployPreflight)
		r.Patch("/api/apps/{slug}", s.handlePatchApp)
		r.Delete("/api/apps/{slug}", s.handleDeleteApp)
		withPolicy(r, PolicyUpload).With(rateLimitByUser(s.deployLimiter)).Post("/api/apps/{slug}/deploy", s.handleDeployApp)
		withPolicy(r, PolicyUpload).With(rateLimitByUser(s.deployLimiter)).Post("/api/apps/{slug}/drafts", s.handleCreateDraft)
		r.Get("/api/apps/{slug}/drafts", s.handleListDrafts)
		r.Delete("/api/apps/{slug}/drafts/{draftID}", s.handleDeleteDraft)
		r.With(rateLimitByUser(s.deployLimiter)).Post("/api/apps/{slug}/drafts/{draftID}/preview", s.handlePreviewDraft)
		r.With(rateLimitByUser(s.deployLimiter)).Post("/api/apps/{slug}/drafts/{draftID}/promote", s.handlePromoteDraft)
		r.Post("/api/apps/{slug}/development-sessions/{sessionID}/heartbeat", s.handleHeartbeatDevelopmentSession)
		r.Post("/api/apps/{slug}/development-sessions/{sessionID}/end", s.handleEndDevelopmentSession)
		withPolicy(r, PolicyLongOperation).With(rateLimitByUser(s.actionLimiter), s.authorizeAfterBody).Post("/api/apps/{slug}/rollback", s.handleRollbackApp)
		// Keep PUT for backwards compatibility.
		withPolicy(r, PolicyLongOperation).With(rateLimitByUser(s.actionLimiter), s.authorizeAfterBody).Put("/api/apps/{slug}/rollback", s.handleRollbackApp)
		withPolicy(r, PolicyLongOperation).With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/restart", s.handleRestartApp)
		withPolicy(r, PolicyLongOperation).With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/stop", s.handleStopApp)
		r.With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/sleep", s.handleSleepApp)
		r.Get("/api/apps/{slug}/logs/sources", s.handleLogSources)
		withPolicy(r, PolicyStream).Get("/api/apps/{slug}/logs", s.handleLogs)
		r.Get("/api/apps/{slug}/metrics", s.handleMetrics)
		r.Get("/api/apps/{slug}/metrics/history", s.handleMetricsHistory)
		r.Get("/api/apps/{slug}/usage", s.handleAppUsage)
		r.Get("/api/apps/{slug}/traces", s.handleTraces)
		r.With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/traces/instrumentation", s.handlePreparePythonInstrumentation)
		r.Get("/api/apps/{slug}/members", s.handleGetMembers)
		// These mutations take no deploy lock and write by slug or into the
		// slug's directories, so they run under the slug's appMutationFence:
		// deletion waits for one in flight instead of letting it land on an
		// app that takes the slug afterwards. A data upload takes the fence
		// itself, around its write only, because it then restarts the app
		// under the deploy lock.
		r.With(s.fenceAppMutation).Patch("/api/apps/{slug}/access", s.handleSetAppAccess)
		r.With(s.fenceAppMutationFor(MaxJSONBody, "request body too large", s.precheckOwnershipTransfer)).Post("/api/apps/{slug}/owner", s.handleTransferAppOwnership)
		r.With(s.fenceAppMutation).Post("/api/apps/{slug}/members", s.handleGrantAppAccess)
		r.With(s.fenceAppMutation).Delete("/api/apps/{slug}/members", s.handleRevokeAppAccess)
		r.With(s.fenceAppMutation).Delete("/api/apps/{slug}/members/{user_id}", s.handleRevokeAppAccess)
		r.With(s.fenceAppMutation).Patch("/api/apps/{slug}/members/{user_id}", s.handleSetMemberRole)
		r.Get("/api/apps/{slug}/group-access", s.handleGetAppGroupAccess)
		r.With(s.fenceAppMutation).Post("/api/apps/{slug}/group-access", s.handleGrantAppGroupAccess)
		r.With(s.fenceAppMutation).Delete("/api/apps/{slug}/group-access", s.handleRevokeAppGroupAccess)
		r.With(s.fenceAppMutation).Delete("/api/apps/{slug}/group-access/{group}", s.handleRevokeAppGroupAccess)
		// Handlers that decode a body after authorizing run behind
		// authorizeAfterBody, so they authorize once the body has arrived.
		r.Get("/api/apps/{slug}/entitlements", s.handleListAppEntitlements)
		r.Get("/api/apps/{slug}/entitlements/effective", s.handleEffectiveAppEntitlements)
		r.Get("/api/apps/{slug}/entitlement-grants", s.handleListAppEntitlementGrants)
		r.With(s.authorizeAfterBody).Post("/api/apps/{slug}/entitlement-policy/preview", s.handlePreviewEntitlementPolicy)
		r.With(s.authorizeAfterBody).Put("/api/apps/{slug}/entitlement-policy", s.handleApplyEntitlementPolicy)
		r.With(s.authorizeAfterBody).Post("/api/apps/{slug}/entitlement-policy/relinquish", s.handleRelinquishEntitlementPolicy)
		r.With(s.authorizeAfterBody).Put("/api/apps/{slug}/entitlements/{entitlement}", s.handleDefineAppEntitlement)
		r.Delete("/api/apps/{slug}/entitlements/{entitlement}", s.handleDeleteAppEntitlement)
		r.With(s.authorizeAfterBody).Post("/api/apps/{slug}/entitlements/{entitlement}/grants", s.handleSetAppEntitlementGrant)
		r.With(s.authorizeAfterBody).Delete("/api/apps/{slug}/entitlements/{entitlement}/grants", s.handleSetAppEntitlementGrant)
		r.Get("/api/apps/{slug}/deployments", s.handleListDeployments)
		r.With(s.authorizeAfterBody).Put("/api/apps/{slug}/fleet-state", s.handleRecordAppFleetState)
		r.Get("/api/apps/{slug}/env", s.handleListAppEnv)
		r.With(s.authorizeAfterBody).Post("/api/apps/{slug}/env/apply", s.handleApplyAppEnv)
		r.With(s.authorizeAfterBody).Put("/api/apps/{slug}/env/{key}", s.handleUpsertAppEnv)
		r.Delete("/api/apps/{slug}/env/{key}", s.handleDeleteAppEnv)
		r.Get("/api/apps/{slug}/data", s.handleDataList)
		r.Get("/api/apps/{slug}/data/*", s.handleDataGet)
		withPolicy(r, PolicyUpload).With(rateLimitByUser(s.dataLimiter)).Put("/api/apps/{slug}/data/*", s.handleDataPut)
		// An upload that names no file is refused by the handler, so it stays
		// under the standard bounds instead of matching the wildcard above.
		r.With(rateLimitByUser(s.dataLimiter)).Put("/api/apps/{slug}/data/", s.handleDataPut)
		r.With(s.fenceAppMutation).Delete("/api/apps/{slug}/data/*", s.handleDataDelete)
		r.With(s.fenceAppMutation).Delete("/api/apps/{slug}/cache", s.handleClearAppCache)

		r.Get("/api/projects", s.handleListProjects)
		r.With(rateLimitByUser(s.actionLimiter), s.callerAfterBody).Post("/api/projects", s.handleCreateProject)
		r.With(s.callerAfterBody).Patch("/api/projects/{slug}", s.handlePatchProject)
		r.Delete("/api/projects/{slug}", s.handleDeleteProject)

		r.Get("/api/apps/{slug}/icon", s.handleGetAppIcon)
		r.With(rateLimitByUser(s.dataLimiter), s.fenceAppMutationUpTo(maxAppIconBytes, iconTooLarge)).Put("/api/apps/{slug}/icon", s.handleSetAppIcon)
		r.With(s.fenceAppMutation).Delete("/api/apps/{slug}/icon", s.handleClearAppIcon)
		r.Get("/api/apps/{slug}/icon/state", s.handleGetAppIconState)
		r.With(rateLimitByUser(s.dataLimiter), s.fenceAppMutationUpTo(maxAppIconStateBytes, iconTooLarge)).Put("/api/apps/{slug}/icon/state", s.handlePutAppIconState)

		r.Get("/api/apps/{slug}/schedules", s.handleListSchedules)
		r.With(s.authorizeAfterBody).Post("/api/apps/{slug}/schedules", s.handleCreateSchedule)
		r.With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/schedules/reconcile", s.handleReconcileScheduleConvergence)
		r.With(s.authorizeAfterBody).Patch("/api/apps/{slug}/schedules/{id}", s.handlePatchSchedule)
		r.Delete("/api/apps/{slug}/schedules/{id}", s.handleDeleteSchedule)
		r.With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/schedules/{id}/convergence/retry", s.handleRetryScheduleConvergence)
		r.With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/schedules/{id}/activation/cancel", s.handleCancelScheduleActivation)
		r.Get("/api/apps/{slug}/activations/{id}", s.handleGetAppActivation)
		r.With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/schedules/{id}/run", s.handleRunSchedule)
		r.With(rateLimitByUser(s.actionLimiter)).Post("/api/apps/{slug}/schedules/{id}/refresh-stale", s.handleRefreshStaleSchedule)
		r.Get("/api/apps/{slug}/schedules/{id}/runs", s.handleListScheduleRuns)
		r.Get("/api/apps/{slug}/schedules/{id}/runs/{run_id}", s.handleGetScheduleRun)
		withPolicy(r, PolicyStream).Get("/api/apps/{slug}/schedules/{id}/runs/{run_id}/logs", s.handleScheduleRunLogs)
		r.Post("/api/apps/{slug}/schedules/{id}/runs/{run_id}/cancel", s.handleCancelScheduleRun)

		r.Get("/api/apps/{slug}/shared-data", s.handleListSharedData)
		r.With(s.authorizeAfterBody).Post("/api/apps/{slug}/shared-data", s.handleGrantSharedData)
		r.Delete("/api/apps/{slug}/shared-data/{source_slug}", s.handleRevokeSharedData)
		r.Get("/api/apps/{slug}/shared-data/consumers", s.handleListSharedDataConsumers)
		r.Delete("/api/apps/{slug}/shared-data/consumers/{consumer_slug}", s.handleRevokeSharedDataConsumer)

		r.With(rateLimitByUser(s.tokenLimiter), s.callerAfterBody).Post("/api/tokens", s.handleCreateToken)
		r.With(rateLimitByUser(s.tokenLimiter), s.callerAfterBody).Post("/api/auth/cli-connect/approve", s.handleApproveCLIConnect)
		r.With(rateLimitByUser(s.tokenLimiter), s.callerAfterBody).Post("/api/auth/cli-connect/desktop-approve", s.handleApproveDesktopCLI)
		r.Get("/api/tokens", s.handleListTokens)
		r.Delete("/api/tokens/{id}", s.handleDeleteToken)
		r.Get("/api/service-accounts", s.handleListServiceAccounts)
		r.Get("/api/service-accounts/{key}", s.handleGetServiceAccount)
		r.Get("/api/service-accounts/{key}/credentials", s.handleListServiceCredentials)
		r.With(rateLimitByUser(s.tokenLimiter), s.callerAfterBody).Post("/api/service-accounts/{key}/credentials", s.handleCreateServiceCredential)
		r.Delete("/api/service-accounts/{key}/credentials/{id}", s.handleDeleteServiceCredential)
		r.Get("/api/user-invitations", s.handleListUserInvitations)
		r.With(rateLimitByUser(s.userLimiter), s.callerAfterBody).Post("/api/user-invitations", s.handleCreateUserInvitation)
		r.Delete("/api/user-invitations/{id}", s.handleRevokeUserInvitation)
		r.With(rateLimitByUser(s.userLimiter)).Post("/api/user-invitations/{id}/replace", s.handleReplaceUserInvitation)
		r.Get("/api/users", s.handleListUsers)                                                           // admin: list all users
		r.Get("/api/users/{id}/automatic-role", s.handleAutomaticUserRole)                               // admin: preview group/default role
		r.With(rateLimitByUser(s.userLimiter), s.callerAfterBody).Post("/api/users", s.handleCreateUser) // admin: create user
		r.Get("/api/users/{username}", s.handleGetUser)                                                  // any auth: lookup by username
		r.With(s.callerAfterBody).Patch("/api/users/{id}", s.handlePatchUser)                            // admin: update role
		r.With(s.callerAfterBody).Patch("/api/users/{id}/password", s.handlePatchUserPassword)           // admin: reset password
		r.With(s.callerAfterBody).Post("/api/users/{id}/link-oidc", s.handleLinkOIDCUser)                // admin: preserve an existing SSO account
		r.Post("/api/users/{id}/revoke-sessions", s.handleRevokeUserSessions)                            // admin: force-logout all sessions
		r.Delete("/api/users/{id}", s.handleDeleteUser)                                                  // admin: delete user
		r.Get("/api/users/{id}/support-apps", s.handleListSupportSessionApps)
		r.With(rateLimitByUser(s.actionLimiter), s.callerAfterBody).Post("/api/support-sessions", s.handleCreateSupportSession)
		r.Get("/api/support-sessions/current", s.handleGetCurrentSupportSession)
		r.Delete("/api/support-sessions/current", s.handleDeleteCurrentSupportSession)

		r.Get("/api/announcements", s.handleListAnnouncements)
		r.Get("/api/announcements/{id}", s.handleGetAnnouncement)
		r.With(rateLimitByUser(s.actionLimiter), s.callerAfterBody).Post("/api/announcements", s.handleSaveAnnouncement)
		r.With(rateLimitByUser(s.actionLimiter), s.callerAfterBody).Patch("/api/announcements/{id}", s.handleSaveAnnouncement)
		r.Get("/api/audit/feed/v1", s.handleAuditFeed)
		r.Get("/api/audit", s.handleListAuditEvents) // admin: audit log

		r.Get("/api/workers", s.handleListWorkers)                      // admin: list joined workers
		r.Post("/api/workers/{node_id}/revoke", s.handleRevokeWorker)   // admin: revoke a worker
		r.Get("/api/workers/join-tokens", s.handleListWorkerJoinTokens) // admin: list one-use worker join tokens
		r.With(rateLimitByUser(s.tokenLimiter), s.callerAfterBody).Post("/api/workers/join-tokens", s.handleCreateWorkerJoinToken)
		r.Delete("/api/workers/join-tokens/{id}", s.handleRevokeWorkerJoinToken)
		r.Get("/api/fleet/health", s.handleFleetHealth)                   // admin: aggregate fleet health
		r.Get("/api/fleet/schedules/status", s.handleFleetScheduleStatus) // admin+operator: per-schedule freshness, scope-filtered
	})

	return mux
}

// Observe wraps the API handler chain (timeout handler included) with server
// tracing and Prometheus instrumentation so both record the status and latency
// the client actually observes - covering recovered panics (the inner chi
// Recoverer writes the 500 before observation reads it) and timeout responses
// (http.TimeoutHandler writes the 503 below observation). Both layers are
// no-ops when their dependency (tracer / metrics registry) is nil, so
// observation is opt-in.
//
// The matched route pattern is resolved once, before the inner chain runs, by
// calling Match on a private route context. The resulting pattern string is
// stashed in the request context via httproute.WithPattern so metrics and
// tracing can read it as an immutable value after the inner handler returns.
// This avoids sharing a mutable chi.RouteContext across an http.TimeoutHandler
// boundary: under a timeout, the TimeoutHandler returns (writing the 503)
// while the inner chi mux goroutine is still mutating the same RouteContext's
// RoutePatterns slice, causing a data race on the outer read.
//
// Must be wired before the server begins handling requests.
func (s *Server) Observe(next http.Handler) http.Handler {
	observed := s.trace(s.instrument(next))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pattern := ""
		rc := chi.NewRouteContext()
		if s.router.Match(rc, r.Method, r.URL.Path) {
			pattern = rc.RoutePattern()
		}
		r = r.WithContext(httproute.WithPattern(r.Context(), pattern))
		observed.ServeHTTP(w, r)
	})
}

// trace records one OpenTelemetry server span per request when a tracer is
// wired in. When server tracing is disabled (s.tracer == nil) it is a
// pass-through, so tracing is strictly opt-in.
func (s *Server) trace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.tracer == nil {
			next.ServeHTTP(w, r)
			return
		}
		s.tracer.Middleware(next).ServeHTTP(w, r)
	})
}

// instrument records Prometheus request metrics for the API router when a
// registry is wired in. When metrics are disabled (s.metrics == nil) it is a
// pass-through, so the instrumentation is strictly opt-in.
func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.metrics == nil {
			next.ServeHTTP(w, r)
			return
		}
		s.metrics.Middleware(next).ServeHTTP(w, r)
	})
}

// rateLimitByUser applies the given limiter, keyed by the authenticated user
// ID. Must be placed after the bearer middleware so UserFromContext resolves.
func rateLimitByUser(rl *keyedRateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := auth.UserFromContext(r.Context())
			if u == nil {
				next.ServeHTTP(w, r)
				return
			}
			if !rl.allow(strconv.FormatInt(u.ID, 10)) {
				writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// rateLimitAuthFailures throttles repeated FAILED bearer/API-token
// authentications from a single client IP. It counts only 401s from the
// downstream auth middleware (requests that carried an Authorization header),
// and converts a failing request to 429 only once that IP is over the limit.
//
// A request presenting a VALID credential produces a non-401 status, so it is
// never intercepted and never throttled — even after the failure bucket for its
// IP has filled from a co-located bad actor (e.g. a shared NAT / corporate
// egress IP where one client has a stale token). That is the key difference
// from a pre-auth IP block, which would lock out valid clients on the same IP.
// Unauthenticated (cookie-less) probes carry no Authorization header and fall
// through to the login limiter instead. This dampens token-guessing /
// credential-stuffing floods (256-bit tokens make a successful guess infeasible,
// but the error flood is worth bounding).
func (s *Server) rateLimitAuthFailures(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&authFailWriter{ResponseWriter: w, ip: s.ClientIP(r), lim: s.authFailLimiter}, r)
	})
}

// authFailWriter wraps the response writer for an Authorization-bearing request.
// When the downstream handler emits 401 (auth failed), it consumes one slot in
// the per-IP failure limiter; once that IP is over the limit it rewrites the
// response to a 429 error envelope. Any other status passes straight through, so
// a valid credential (200) is never affected. Flush/Hijack are delegated so SSE
// log streaming and WebSocket proxying through the authenticated group keep
// working.
type authFailWriter struct {
	http.ResponseWriter
	ip        string
	lim       *keyedRateLimiter
	swallow   bool // true once a 401 was converted to 429: drop the handler's body
	wroteHead bool
}

func (w *authFailWriter) WriteHeader(code int) {
	if w.wroteHead {
		return
	}
	w.wroteHead = true
	if code == http.StatusUnauthorized {
		// allow() checks-and-consumes atomically under one lock, so concurrent
		// floods from one IP cannot all slip past a check-then-record gap. It
		// returns false once the IP is at the limit (and stops growing the
		// bucket), which is our 429 signal. Only 401s call it, so a valid
		// credential never consumes a slot.
		if !w.lim.allow(w.ip) {
			w.swallow = true
			writeError(w.ResponseWriter, http.StatusTooManyRequests, "too many failed authentication attempts, try again later")
			return
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *authFailWriter) Write(b []byte) (int, error) {
	if !w.wroteHead {
		w.WriteHeader(http.StatusOK)
	}
	if w.swallow {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *authFailWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *authFailWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not support hijacking")
}

// rateLimitByIP applies the given limiter keyed by the client IP. Used on
// unauthenticated endpoints (OAuth/OIDC login-start) where there is no
// authenticated user yet, to bound provider-redirect and callback-state
// churn from a single source.
func (s *Server) rateLimitByIP(rl *keyedRateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !rl.allow(s.ClientIP(r)) {
				writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AuthMappings converts config group-role mappings into the auth-package type.
func AuthMappings(ms []config.GroupRoleMapping) []auth.GroupRoleMapping {
	out := make([]auth.GroupRoleMapping, 0, len(ms))
	for _, m := range ms {
		out = append(out, auth.GroupRoleMapping{Group: m.Group, Role: m.Role})
	}
	return out
}
