package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/appenv"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/schedulespec"
	"github.com/rvben/shinyhub/internal/spanerr"
	"github.com/rvben/shinyhub/internal/storage"
	"github.com/rvben/shinyhub/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sys/unix"
)

// schedLock is a context-aware mutex used to serialize runs of a single
// schedule. Unlike sync.Mutex it supports cancellable acquisition: a
// caller can give up waiting if its context is cancelled, releasing
// resources (notably the queue-semaphore slot) without first waiting
// for the active run to finish.
//
// Implemented as a 1-buffered channel: send = lock, receive = unlock.
type schedLock struct {
	ch chan struct{}
}

func newSchedLock() *schedLock { return &schedLock{ch: make(chan struct{}, 1)} }

// tryLock acquires the lock without blocking. Returns true on success.
func (l *schedLock) tryLock() bool {
	select {
	case l.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

// lock blocks until the lock is acquired or ctx is cancelled. Returns
// true on acquisition, false if ctx finished first.
//
// Cancellation always wins over acquisition: when the active holder
// releases the lock at the same instant that ctx.Done() fires, Go's
// select picks one of the two ready cases at random. Without the
// post-acquisition re-check, a cancelled queued run would sometimes
// take the slot and execute anyway. Recover by releasing the lock and
// reporting cancellation.
func (l *schedLock) lock(ctx context.Context) bool {
	select {
	case l.ch <- struct{}{}:
		if ctx.Err() != nil {
			<-l.ch
			return false
		}
		return true
	case <-ctx.Done():
		return false
	}
}

// unlock releases the lock. Must only be called by a goroutine that
// previously acquired it via tryLock or lock.
func (l *schedLock) unlock() { <-l.ch }

// scheduleRunRecorder receives terminal scheduled-run outcomes for metrics.
// A local interface keeps the jobs package free of a metrics import.
type scheduleRunRecorder interface {
	RecordScheduleRun(slug, schedule, status string)
}

// Manager orchestrates scheduled command runs end-to-end: enforcing overlap
// policies, building run contexts, recording run rows, invoking the runtime,
// and updating final status.
type Manager struct {
	procMgr     *process.Manager
	tierOrder   []string
	defaultTier string
	store       Store
	metrics     scheduleRunRecorder
	secretsKey  []byte
	appsDir     string
	appDataDir  string

	// resolveResources resolves an app's effective per-replica memory/CPU limits
	// (per-app value over the runtime default) so a scheduled job is capped by the
	// same ceiling as its replicas. nil leaves jobs uncapped (the pre-existing
	// behavior). Set once at startup via SetResourceResolver, before any run.
	resolveResources    func(app *db.App) (memoryMB, cpuPct int)
	onUnsafePublication func(appID int64, slug, status string)

	// globalSem caps the number of schedule runs executing simultaneously
	// across every schedule. overlap_policy "concurrent" otherwise spawns an
	// unbounded goroutine+process per trigger; this bounds the host/container
	// blast radius. Runs in excess of the cap wait (cheap goroutines) rather
	// than starting a process.
	globalSem chan struct{}

	mu                sync.Mutex
	stopped           bool                    // set by Stop; rejects new admissions
	draining          bool                    // owner handoff: rejects admissions until active runs finalize
	admissionPauses   int                     // reload waits reject new work without canceling admitted runs
	pendingAdmissions int                     // callers inserting or finalizing rows before active registration
	locks             map[int64]*schedLock    // per-schedule lock for "skip"/"queue" policies
	queues            map[int64]chan struct{} // per-schedule capacity-2 semaphore for "queue" policy (1 active + 1 queued)
	// admissionLocks order the handoff into producerGates. They let an async
	// required writer reserve its place before returning to the dispatcher, so a
	// later deployment barrier cannot overtake it while preserving async APIs.
	admissionLocks map[int64]*sync.Mutex
	// producerGates allow ordinary concurrent runs to coexist as readers while
	// required convergence work is an exclusive writer. This makes a required
	// producer serialize with every execution regardless of overlap_policy.
	producerGates map[int64]*sync.RWMutex
	// publicationGates serialize every serving-data writer against consumer
	// startup for the app. Writers hold the exclusive side through durable run
	// completion; fresh consumers hold the shared side through replica upsert.
	publicationGates map[int64]*publicationGate
	// writerGates admit one serving-data writer per app at a time and are always
	// taken before publicationGates. A writer that lets consumers start holds its
	// publication gate shared, so only this gate keeps other writers, and every
	// start that changes code or settings, out for the whole run.
	writerGates        map[int64]*publicationGate
	publicationLockDir string
	active             map[int64]context.CancelFunc // in-flight run cancels, keyed by run ID
	activeApps         map[int64]int64              // run ID -> app ID for app-scoped deletion drains
	pausedApps         map[int64]int                // temporary app mount-mutation admission fences
	blockedApps        map[int64]bool               // closes admissions for an app being deleted, until UnblockApp
	appActive          map[int64]int                // active/queued runs per app
	appDrained         map[int64]chan struct{}      // closed when an app's active count reaches zero

	// operatorCancelled records run IDs an operator explicitly cancelled via
	// Cancel, so finishRun can tell an operator cancel ("cancelled", terminal)
	// apart from a service-shutdown cancel ("interrupted", re-fired by the
	// startup reconcile). Entries are cleared in unregisterActive.
	operatorCancelled map[int64]bool

	// wg tracks every launched run goroutine so Stop can wait for them to
	// observe cancellation and finalize their DB rows before the process exits.
	wg sync.WaitGroup
	// terminalCtx bounds durable terminal-state retries only when shutdown's
	// caller gives up. During normal operation a transient store outage can last
	// arbitrarily long without turning a successful run into lost activation.
	terminalCtx    context.Context
	terminalCancel context.CancelFunc

	// traceCfg and tracer enable per-run tracing; set once via SetTracing
	// before any run. A nil tracer or a disabled config means no OTEL_* env,
	// no TRACEPARENT and no span.
	traceCfg config.TracingConfig
	tracer   trace.Tracer
	// runSpans holds the open schedule.run span per run id from row
	// insertion to finishRun, the terminal point every running row reaches.
	runSpans sync.Map // int64 -> trace.Span
}

// ErrManagerStopped is returned by Run once Stop has been called.
var ErrManagerStopped = fmt.Errorf("jobs manager stopped")

// ErrAppDeploying prevents an ordinary cron/manual admission from snapshotting
// the old deployment while a candidate producer barrier is in progress.
var ErrAppDeploying = fmt.Errorf("app deployment is in progress")

// ErrAppCompatibilityQuarantined prevents old-bundle consumers or jobs from
// running after a failed candidate may have published incompatible shared data
// or bundle-relative schedule declarations.
var ErrAppCompatibilityQuarantined = fmt.Errorf("app is compatibility-quarantined; deploy or roll back successfully before running consumers or schedules")

// ErrAppDeleting refuses a run for an app whose deletion is under way or was
// left for startup reconciliation to finish.
var ErrAppDeleting = fmt.Errorf("app is being deleted")

// ErrScheduleBusy refuses a manual run while a required producer run of the
// same schedule is waiting or running. That run holds the schedule for as long
// as its command takes, which can be hours.
var ErrScheduleBusy = fmt.Errorf("a required deployment run of this schedule is waiting or running; try again when it finishes")

// manualAdmissionBudget bounds how long a manual run waits for the schedule.
// It covers another admission's brief hold, not a producer run's execution.
var manualAdmissionBudget = 2 * time.Second

// scheduledAdmissionCheck is how often a waiting cron or catch-up run looks
// whether a deployment has begun.
const scheduledAdmissionCheck = time.Second

// defaultMaxConcurrentRuns bounds total simultaneously executing schedule
// runs across the manager.
const defaultMaxConcurrentRuns = 32

// NewManager constructs a Manager. secretsKey may be nil if no env vars are encrypted.
// tierOrder controls which tier jobs are routed to: the lowest-indexed tier in
// the app's placement is selected. defaultTier is used as a fallback when the
// placement is empty or yields no assignments.
//
// appDataDir is normalized to an absolute path so that scheduled runs always
// hand the runtime an absolute SHINYHUB_APP_DATA value. Without this, a
// relative value (e.g. "./data/app-data" from shinyhub.yaml) would resolve
// through the bundle-dir-side `data` symlink at run time and produce a
// doubly-nested path inside the persistent data dir. process.Manager applies
// the same normalization in SetAppDataRoot — the two must agree.
func NewManager(procMgr *process.Manager, tierOrder []string, defaultTier string, st Store, secretsKey []byte, appsDir, appDataDir string) (*Manager, error) {
	if appDataDir != "" {
		abs, err := filepath.Abs(appDataDir)
		if err != nil {
			return nil, fmt.Errorf("resolve app data dir: %w", err)
		}
		appDataDir = abs
	}
	lockRoot := appDataDir
	if lockRoot == "" {
		lockRoot = appsDir
	}
	publicationLockDir := filepath.Join(lockRoot, storage.LockDirName)
	if err := os.MkdirAll(publicationLockDir, 0o750); err != nil {
		return nil, fmt.Errorf("create publication lock directory: %w", err)
	}
	terminalCtx, terminalCancel := context.WithCancel(context.Background())
	return &Manager{
		procMgr:            procMgr,
		tierOrder:          tierOrder,
		defaultTier:        defaultTier,
		store:              st,
		secretsKey:         secretsKey,
		appsDir:            appsDir,
		appDataDir:         appDataDir,
		globalSem:          make(chan struct{}, defaultMaxConcurrentRuns),
		locks:              make(map[int64]*schedLock),
		queues:             make(map[int64]chan struct{}),
		admissionLocks:     make(map[int64]*sync.Mutex),
		producerGates:      make(map[int64]*sync.RWMutex),
		publicationGates:   make(map[int64]*publicationGate),
		writerGates:        make(map[int64]*publicationGate),
		publicationLockDir: publicationLockDir,
		active:             make(map[int64]context.CancelFunc),
		activeApps:         make(map[int64]int64),
		blockedApps:        make(map[int64]bool),
		pausedApps:         make(map[int64]int),
		appActive:          make(map[int64]int),
		appDrained:         make(map[int64]chan struct{}),
		operatorCancelled:  make(map[int64]bool),
		terminalCtx:        terminalCtx,
		terminalCancel:     terminalCancel,
	}, nil
}

// SetResourceResolver installs the closure that resolves an app's effective
// per-replica memory/CPU limits so scheduled jobs inherit the same ceiling as the
// app's replicas. Call once at startup before any run is dispatched.
func (m *Manager) SetResourceResolver(fn func(app *db.App) (memoryMB, cpuPct int)) {
	m.resolveResources = fn
}

// SetTracing enables per-run tracing: each run gets the fleet OTEL_* env
// (service name = app slug, tagged with the schedule and run id) and a
// schedule.run root span whose context reaches the process as TRACEPARENT,
// so job code that extracts it nests its spans under the run. Call before
// any run; not safe concurrently with runs.
func (m *Manager) SetTracing(cfg config.TracingConfig, tr trace.Tracer) {
	m.traceCfg, m.tracer = cfg, tr
}

// startRunSpan opens runID's schedule.run span. It is called right after the
// running row is inserted, so the span covers the whole admitted lifetime,
// including time spent waiting on the per-schedule lock or execution fences.
func (m *Manager) startRunSpan(sched *db.Schedule, app *db.App, deploymentID, runID int64, trigger string) {
	if m.tracer == nil || !m.traceCfg.Enabled {
		return
	}
	_, span := m.tracer.Start(context.Background(), "schedule.run",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("shinyhub.app.slug", app.Slug),
			attribute.String("shinyhub.schedule.name", sched.Name),
			attribute.Int64("shinyhub.schedule.id", sched.ID),
			attribute.Int64("shinyhub.schedule.run_id", runID),
			attribute.String("shinyhub.schedule.trigger", trigger),
			attribute.Int64("shinyhub.deployment.id", deploymentID),
		))
	m.runSpans.Store(runID, span)
}

// endRunSpan ends runID's span once; later calls are no-ops. persistErr is
// nil when the terminal row was written; otherwise the span records that the
// row was not (it disappeared, or shutdown abandoned the write), so a trace
// never claims a terminal state the database does not hold. The store error is
// reduced by spanerr first, since database error text can carry a connection
// string and run long.
func (m *Manager) endRunSpan(runID int64, status string, exitCode *int, persistErr error) {
	v, ok := m.runSpans.LoadAndDelete(runID)
	if !ok {
		return
	}
	span := v.(trace.Span)
	span.SetAttributes(
		attribute.String("shinyhub.schedule.status", status),
		attribute.Bool("shinyhub.schedule.persisted", persistErr == nil),
	)
	if exitCode != nil {
		span.SetAttributes(attribute.Int("process.exit.code", *exitCode))
	}
	switch {
	case persistErr != nil:
		span.SetStatus(codes.Error, spanerr.Text("terminal status not persisted: "+persistErr.Error()))
	case status != "succeeded":
		span.SetStatus(codes.Error, status)
	}
	span.End()
}

// dropEnvKeys returns env without entries whose key is one of keys.
func dropEnvKeys(env []string, keys ...string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(keys, k) {
			out = append(out, kv)
		}
	}
	return out
}

// SetScheduleMetrics wires the metrics recorder that finishRun pushes terminal
// run outcomes to. Nil-safe: when unset (metrics disabled), no metric is
// recorded. Must be called before runs start.
func (m *Manager) SetScheduleMetrics(rec scheduleRunRecorder) { m.metrics = rec }

// SetUnsafePublicationHandler installs the fail-closed serving hook invoked
// after a physical data writer durably records a non-success outcome.
func (m *Manager) SetUnsafePublicationHandler(fn func(appID int64, slug, status string)) {
	m.onUnsafePublication = fn
}

// lockFor returns the per-schedule lock for the given schedule ID, creating
// it lazily. Must be called with m.mu held.
func (m *Manager) lockFor(schedID int64) *schedLock {
	l, ok := m.locks[schedID]
	if !ok {
		l = newSchedLock()
		m.locks[schedID] = l
	}
	return l
}

// queueChan returns the per-schedule capacity-1 semaphore channel for the
// given schedule ID, creating it lazily. The semaphore counts only queued
// (waiting) runs — the active run is tracked separately by the per-schedule
// schedLock. Capacity one therefore means "at most one waiting run behind
// the active one"; further concurrent runs are recorded as skipped_overlap.
// Must be called with m.mu held.
func (m *Manager) queueChan(schedID int64) chan struct{} {
	ch, ok := m.queues[schedID]
	if !ok {
		ch = make(chan struct{}, 1)
		m.queues[schedID] = ch
	}
	return ch
}

// admissionLockFor must be called with m.mu held. The mutex orders attempts to
// enter the per-schedule producer gate. sync.RWMutex does not promise writer
// preference, so the separate admission mutex is what prevents a later reader
// or deployment barrier from overtaking an already-dispatched required writer.
func (m *Manager) admissionLockFor(scheduleID int64) *sync.Mutex {
	lock := m.admissionLocks[scheduleID]
	if lock == nil {
		lock = &sync.Mutex{}
		m.admissionLocks[scheduleID] = lock
	}
	return lock
}

// ForgetSchedule drops the per-schedule lock/queue/gate entries lazily created
// by lockFor, queueChan, admissionLockFor, and producerGateFor. Call it once a
// schedule is durably deleted (and, by cascade, once for each schedule of a
// deleted app) so a server that creates and deletes many schedules over its
// lifetime does not grow these maps without bound.
//
// Safe with a concurrent holder: deleting a map entry only stops a FUTURE
// lookup from finding it. A goroutine that already fetched the *schedLock,
// channel, or *sync.Mutex/*sync.RWMutex for this ID keeps using that object
// normally. Go's map delete never invalidates a value already handed out.
// The caller must ensure the schedule cannot be admitted again under this ID
// (a deleted schedule row already guarantees that); a stray post-delete
// lookup would simply recreate an entry that nothing ever unblocks and that
// is itself later collected the next time this method runs, so it is a
// bounded, self-correcting leak rather than a hazard.
func (m *Manager) ForgetSchedule(scheduleID int64) {
	m.mu.Lock()
	delete(m.locks, scheduleID)
	delete(m.queues, scheduleID)
	delete(m.admissionLocks, scheduleID)
	delete(m.producerGates, scheduleID)
	m.mu.Unlock()
}

// ForgetApp drops the per-app publication gate lazily created by
// publicationGateFor. Call it once an app is durably deleted, after every
// publication-gate acquisition made as part of that deletion (e.g.
// AcquirePublicationRecoveryFences) has already released it. Deleting the
// map entry does not affect a lock already held by reference, but ordering it
// last keeps the map free of stale entries rather than one this same
// deletion promptly recreates. See ForgetSchedule for why this is safe with a
// concurrent holder.
func (m *Manager) ForgetApp(appID int64) {
	m.mu.Lock()
	delete(m.publicationGates, appID)
	delete(m.writerGates, appID)
	m.mu.Unlock()
}

// commitAdmission is the linearization point between run admission and owner
// handoff/app deletion. WaitGroup.Add and active registration happen while the
// same mutex guards draining, so InterruptAndDrain can never observe zero and
// return before a pre-admitted goroutine registers itself.
func (m *Manager) commitAdmission(runID, appID int64, cancel context.CancelFunc, admittedAppOperation bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.draining || (m.admissionPauses > 0 && !admittedAppOperation) || m.blockedApps[appID] || m.pausedApps[appID] > 0 {
		return ErrManagerStopped
	}
	m.active[runID] = cancel
	m.activeApps[runID] = appID
	if m.appActive[appID] == 0 {
		m.appDrained[appID] = make(chan struct{})
	}
	m.appActive[appID]++
	m.wg.Add(1)
	return nil
}

// appRunsClosed reports whether the app admits no runs for now.
func (m *Manager) appRunsClosed(appID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blockedApps[appID] || m.pausedApps[appID] > 0
}

// unregisterActive removes a completed run from the active set.
func (m *Manager) unregisterActive(runID int64) {
	m.mu.Lock()
	appID := m.activeApps[runID]
	delete(m.active, runID)
	delete(m.activeApps, runID)
	delete(m.operatorCancelled, runID)
	if appID != 0 && m.appActive[appID] > 0 {
		m.appActive[appID]--
		if m.appActive[appID] == 0 {
			delete(m.appActive, appID)
			if drained := m.appDrained[appID]; drained != nil {
				close(drained)
				delete(m.appDrained, appID)
			}
		}
	}
	m.mu.Unlock()
}

// BlockAndDrainApp closes admissions for an app being deleted, cancels its
// queued/running work, and waits for durable terminalization. Admissions stay
// closed until UnblockApp; a recreated slug receives a different app ID and is
// unaffected.
func (m *Manager) BlockAndDrainApp(ctx context.Context, appID int64) error {
	m.mu.Lock()
	m.blockedApps[appID] = true
	cancels := make([]context.CancelFunc, 0)
	for runID, cancel := range m.active {
		if m.activeApps[runID] == appID {
			cancels = append(cancels, cancel)
		}
	}
	drained := m.appDrained[appID]
	active := m.appActive[appID]
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if active == 0 || drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// UnblockApp reopens the admissions BlockAndDrainApp closed, for a deletion
// that stopped before it committed to removing the app. Work the block
// cancelled stays cancelled; the app's schedules admit their next runs.
func (m *Manager) UnblockApp(appID int64) {
	m.mu.Lock()
	delete(m.blockedApps, appID)
	m.mu.Unlock()
}

// ErrAppRunsActive means a mount change must wait for queued/running jobs (or
// an inherited physical job tree) to finish. No job is cancelled by this gate.
var ErrAppRunsActive = errors.New("finish or cancel active scheduled jobs before changing shared mounts")

// TryPauseAppRuns closes admission at the same mutex as commitAdmission and
// holds the cross-owner physical execution fence. Even a pre-admitted launch
// cannot start over a mount mutation, and an orphan native job prevents success.
func (m *Manager) TryPauseAppRuns(appID int64) (func(), error) {
	m.mu.Lock()
	if m.stopped || m.draining || m.blockedApps[appID] {
		m.mu.Unlock()
		return nil, ErrManagerStopped
	}
	if m.appActive[appID] > 0 {
		m.mu.Unlock()
		return nil, ErrAppRunsActive
	}
	if m.pausedApps == nil {
		m.pausedApps = make(map[int64]int)
	}
	m.pausedApps[appID]++
	m.mu.Unlock()
	unpause := func() {
		m.mu.Lock()
		m.pausedApps[appID]--
		if m.pausedApps[appID] == 0 {
			delete(m.pausedApps, appID)
		}
		m.mu.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // one nonblocking attempt: a held lock yields context.Canceled
	releaseFile, _, err := m.acquireJobExecutionFileLockContext(ctx, appID, unix.LOCK_EX)
	if err != nil {
		unpause()
		if errors.Is(err, context.Canceled) {
			return nil, ErrAppRunsActive
		}
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { releaseFile(); unpause() }) }, nil
}

// Cancel signals an in-flight run to terminate. Returns nil even when the run
// has already finished — cancellation is best-effort. The run id is recorded
// as operator-cancelled so it finalises as "cancelled" (terminal) rather than
// "interrupted" (re-fired by the startup reconcile) even if a service shutdown
// cancels it moments later.
func (m *Manager) Cancel(runID int64) error {
	m.mu.Lock()
	cancel, ok := m.active[runID]
	if ok {
		m.operatorCancelled[runID] = true
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	cancel()
	return nil
}

// cancelStatus classifies why an in-flight run's context was cancelled. An
// operator Cancel recorded the run id, yielding "cancelled" (terminal). A
// cancel during Stop (service shutdown) with no operator record yields
// "interrupted", which startup reconciliation may re-fire for deploy-triggered
// work. Any other cancellation defaults to "cancelled".
func (m *Manager) cancelStatus(runID int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.operatorCancelled[runID] {
		return "cancelled"
	}
	if m.stopped || m.draining {
		return "interrupted"
	}
	return "cancelled"
}

// InterruptAndDrain is the owner-handoff counterpart to Stop. It rejects new
// admissions, cancels every active run, and waits for durable terminalization.
// Admissions intentionally remain closed after return: a retiring owner may
// still have pre-admitted HTTP handlers. A later successful owner startup must
// call ResumeAdmissions explicitly after completing recovery fences.
func (m *Manager) InterruptAndDrain(ctx context.Context) error {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return ErrManagerStopped
	}
	m.draining = true
	cancels := make([]context.CancelFunc, 0, len(m.active))
	for _, cancel := range m.active {
		cancels = append(cancels, cancel)
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ResumeAdmissions reopens a manager after a completed ownership-startup
// recovery. It is a no-op for a permanently stopped manager.
func (m *Manager) ResumeAdmissions() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.stopped {
		m.draining = false
	}
}

// PauseAdmissions closes the same gate as commitAdmission without canceling
// admitted writers. A reload must wait for their durable completion before
// retirement, because canceling an in-place producer makes its data uncertain.
func (m *Manager) PauseAdmissions() func() {
	m.mu.Lock()
	m.admissionPauses++
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			m.admissionPauses--
			m.mu.Unlock()
		})
	}
}

func (m *Manager) beginAdmission(admittedAppOperation bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped || m.draining || (m.admissionPauses > 0 && !admittedAppOperation) {
		return ErrManagerStopped
	}
	m.pendingAdmissions++
	// Shutdown must join row insertion and rejection cleanup as well as
	// registered executions. Add while holding the shutdown gate's mutex so
	// no new admission can race a zero-count Wait after retirement begins.
	m.wg.Add(1)
	return nil
}

func (m *Manager) endAdmission() {
	m.mu.Lock()
	m.pendingAdmissions--
	m.mu.Unlock()
	m.wg.Done()
}

// ReloadBlockers includes admitted work waiting for execution or publication
// fences, and stays nonempty through terminal persistence and failure cleanup.
func (m *Manager) ReloadBlockers() ([]string, error) {
	m.mu.Lock()
	ids := make([]int64, 0, len(m.active))
	for id := range m.active {
		ids = append(ids, id)
	}
	pending := m.pendingAdmissions
	m.mu.Unlock()
	slices.Sort(ids)
	var blockers []string
	if pending > 0 {
		blockers = append(blockers, fmt.Sprintf("%d schedule admissions still finalizing", pending))
	}
	for _, id := range ids {
		run, err := m.store.GetScheduleRun(id)
		if err != nil {
			return nil, err
		}
		schedule, err := m.store.GetSchedule(run.ScheduleID)
		if err != nil {
			return nil, err
		}
		app, err := m.store.GetAppByID(schedule.AppID)
		if err != nil {
			return nil, err
		}
		blockers = append(blockers, fmt.Sprintf("%s: schedule %q run %d in progress", app.Slug, schedule.Name, id))
	}
	return blockers, nil
}

// Stop signals all in-flight runs to cancel and waits for their goroutines
// to finalize (update the schedule_runs row) or for ctx to expire. After
// Stop returns, Run rejects new admissions with ErrManagerStopped. ctx
// bounds how long shutdown waits; on expiry the still-running goroutines
// are abandoned (their next startup reconciliation marks them interrupted).
func (m *Manager) Stop(ctx context.Context) bool {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return false // A prior timed-out stop does not prove all runs joined.
	}
	m.stopped = true
	cancels := make([]context.CancelFunc, 0, len(m.active))
	for _, c := range m.active {
		cancels = append(cancels, c)
	}
	m.mu.Unlock()

	for _, c := range cancels {
		c()
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		m.terminalCancel()
		return true
	case <-ctx.Done():
		m.terminalCancel()
		slog.Warn("jobs: shutdown timeout; abandoning in-flight runs")
		return false
	}
}

// Run executes a scheduled run for the given schedule ID. It enforces the
// schedule's overlap policy and returns the run row ID even when a run is
// skipped. The actual command execution happens in a background goroutine;
// Run returns as soon as the run row is inserted (or the skipped row is
// finished).
func (m *Manager) Run(scheduleID int64, trigger string, userID *int64) (int64, error) {
	return m.runAdmitted(context.Background(), scheduleID, trigger, userID, nil)
}

// RunScheduled starts the run a cron boundary or a catch-up asks for. It waits
// as long as it takes for other work on the schedule to finish, but a
// deployment ends the wait with ErrAppDeploying, and ctx ends it too. Once
// admitted, the run no longer depends on ctx.
func (m *Manager) RunScheduled(ctx context.Context, scheduleID int64, trigger string) (int64, error) {
	return m.runAdmitted(ctx, scheduleID, trigger, nil, nil)
}

// waitScheduledAdmission enters a lock of the schedule. A deployment holds the
// producer gate until it is finished, and what is due in that time is one run
// after it, so its boundaries leave instead of lining up behind it.
func (m *Manager) waitScheduledAdmission(ctx context.Context, scheduleID int64, try func() bool) error {
	for !try() {
		sched, err := m.store.GetSchedule(scheduleID)
		if err != nil {
			return fmt.Errorf("get schedule %d: %w", scheduleID, err)
		}
		pending, err := m.store.HasPendingDeployment(sched.AppID)
		if err != nil {
			return fmt.Errorf("check pending deployment for app %d: %w", sched.AppID, err)
		}
		if pending {
			return ErrAppDeploying
		}
		step, cancel := context.WithTimeout(ctx, scheduledAdmissionCheck)
		err = waitAdmission(step, try)
		cancel()
		if err == nil || ctx.Err() != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) runAdmitted(ctx context.Context, scheduleID int64, trigger string, userID *int64, refresh *refreshAdmission) (int64, error) {
	if err := m.beginAdmission(false); err != nil {
		return 0, err
	}
	defer m.endAdmission()
	m.mu.Lock()
	admission := m.admissionLockFor(scheduleID)
	gate := m.producerGateFor(scheduleID)
	m.mu.Unlock()

	// Enter the read fence before loading any mutable declaration or deployment
	// state. Otherwise a caller can snapshot command A, wait behind a deployment
	// that publishes command B, and then execute stale A against B's bundle.
	//
	// A manual caller holds the app's deploy lock while it waits for an answer,
	// so it gets a bounded wait.
	manual := refresh == nil && trigger == "manual"
	scheduled := refresh == nil && !manual
	waitCtx := ctx
	if manual {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, manualAdmissionBudget)
		defer cancel()
	}
	enter := func(try func() bool) error {
		if scheduled {
			return m.waitScheduledAdmission(ctx, scheduleID, try)
		}
		err := waitAdmission(waitCtx, try)
		if err != nil && manual && ctx.Err() == nil {
			return ErrScheduleBusy
		}
		return err
	}
	if err := enter(admission.TryLock); err != nil {
		return 0, err
	}
	// Keep ordinary and recovery admission serialized through durable insertion.
	defer admission.Unlock()
	if refresh != nil {
		if done, id, err := m.checkRefresh(scheduleID, refresh); done || err != nil {
			return id, err
		}
	}
	if err := enter(gate.TryRLock); err != nil {
		return 0, err
	}
	if refresh != nil {
		if done, id, err := m.checkRefresh(scheduleID, refresh); done || err != nil {
			gate.RUnlock()
			return id, err
		}
	}
	sched, err := m.store.GetSchedule(scheduleID)
	if err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("get schedule %d: %w", scheduleID, err)
	}
	if refresh != nil {
		repair, repairErr := m.store.ScheduleProducerRepairRequired(scheduleID)
		if repairErr != nil || repair {
			gate.RUnlock()
			if repairErr != nil {
				return 0, repairErr
			}
			return 0, errors.New("schedule producer requires explicit repair")
		}
	}
	if sched.Retired {
		gate.RUnlock()
		return 0, fmt.Errorf("schedule %q is retired", sched.Name)
	}
	if refresh == nil {
		sched, err = m.asExplicitRepairPublisher(sched, trigger)
		if err != nil {
			gate.RUnlock()
			return 0, err
		}
	}
	app, err := m.store.GetAppByID(sched.AppID)
	if err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("get app %d: %w", sched.AppID, err)
	}
	if app.Status == "deleting" {
		gate.RUnlock()
		return 0, ErrAppDeleting
	}
	if quarantined, err := m.store.AppCompatibilityQuarantined(app.ID); err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("check compatibility quarantine for app %d: %w", app.ID, err)
	} else if quarantined && !schedulePublishesData(sched, trigger) {
		gate.RUnlock()
		return 0, ErrAppCompatibilityQuarantined
	}
	// commitAdmission decides, but only after the run has its record. A caller
	// that tries again until the app admits runs would leave one each time.
	if m.appRunsClosed(app.ID) {
		gate.RUnlock()
		return 0, ErrManagerStopped
	}
	// Hold a read admission fence from the pending-deployment check through
	// transfer to the launched run. A deploy's exclusive producer barrier can
	// therefore never slip between "no pending deployment" and actual run
	// ownership, leaving an old-bundle writer queued behind the new producer.
	if pending, err := m.store.HasPendingDeployment(app.ID); err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("check pending deployment for app %d: %w", app.ID, err)
	} else if pending {
		gate.RUnlock()
		return 0, ErrAppDeploying
	}
	deployment, err := m.store.GetServingDeployment(app.ID)
	if err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("list deployments for app %d: %w", app.ID, err)
	}
	if err := ctx.Err(); err != nil {
		gate.RUnlock()
		return 0, err
	}
	if refresh != nil {
		refresh.result.Status = "started"
		return m.runRefresh(ctx, sched, app, deployment, userID, gate, refresh)
	}
	return m.runForDeployment(sched, app, deployment, trigger, userID, gate)
}

// RunForDeployment admits a schedule run against one exact immutable bundle.
// Deploy convergence uses this path so a queued/asynchronous run cannot drift
// to a newer bundle between admission and execution.
func (m *Manager) RunForDeployment(scheduleID int64, trigger string, userID *int64, deployment *db.Deployment) (int64, error) {
	if deployment == nil {
		return 0, errors.New("schedule run deployment is required")
	}
	if err := m.beginAdmission(false); err != nil {
		return 0, err
	}
	defer m.endAdmission()
	m.mu.Lock()
	admission := m.admissionLockFor(scheduleID)
	gate := m.producerGateFor(scheduleID)
	m.mu.Unlock()
	admission.Lock()
	defer admission.Unlock()
	gate.RLock()
	sched, err := m.store.GetSchedule(scheduleID)
	if err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("get schedule %d: %w", scheduleID, err)
	}
	if sched.Retired {
		gate.RUnlock()
		return 0, fmt.Errorf("schedule %q is retired", sched.Name)
	}
	sched, err = m.asExplicitRepairPublisher(sched, trigger)
	if err != nil {
		gate.RUnlock()
		return 0, err
	}
	app, err := m.store.GetAppByID(sched.AppID)
	if err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("get app %d: %w", sched.AppID, err)
	}
	if app.Status == "deleting" {
		gate.RUnlock()
		return 0, ErrAppDeleting
	}
	if quarantined, err := m.store.AppCompatibilityQuarantined(app.ID); err != nil {
		gate.RUnlock()
		return 0, fmt.Errorf("check compatibility quarantine for app %d: %w", app.ID, err)
	} else if quarantined && !schedulePublishesData(sched, trigger) {
		gate.RUnlock()
		return 0, ErrAppCompatibilityQuarantined
	}
	if deployment.AppID != app.ID {
		gate.RUnlock()
		return 0, fmt.Errorf("deployment %d belongs to app %d, want %d", deployment.ID, deployment.AppID, app.ID)
	}
	return m.runForDeployment(sched, app, deployment, trigger, userID, gate)
}

// RunDeployObligation executes a durable deploy convergence obligation. It
// always serializes behind existing work for the schedule and never applies
// overlap=skip: required desired-state work may wait, but it may not vanish.
func (m *Manager) RunDeployObligation(obligation *db.ScheduleDeployObligation) (int64, error) {
	if obligation == nil {
		return 0, errors.New("deploy obligation is required")
	}
	if err := m.beginAdmission(false); err != nil {
		return 0, err
	}
	defer m.endAdmission()
	sched, err := m.store.GetSchedule(obligation.ScheduleID)
	if err != nil {
		return 0, fmt.Errorf("get schedule %d: %w", obligation.ScheduleID, err)
	}
	app, err := m.store.GetAppByID(sched.AppID)
	if err != nil {
		return 0, fmt.Errorf("get app %d: %w", sched.AppID, err)
	}
	if app.Status == "deleting" {
		return 0, ErrAppDeleting
	}
	deployment, err := m.store.GetDeploymentByID(obligation.DeploymentID)
	if err != nil {
		return 0, fmt.Errorf("list deployments for app %d: %w", app.ID, err)
	}
	if deployment == nil || deployment.AppID != app.ID {
		return 0, fmt.Errorf("deployment %d for obligation %d is unavailable", obligation.DeploymentID, obligation.ID)
	}
	// Execute the immutable obligation snapshot even if the schedule is edited
	// after admission. A subsequent reconciliation creates a new identity.
	snapshot := *sched
	snapshot.CommandJSON = obligation.ProducerCommandJSON
	snapshot.InputsJSON = obligation.ProducerInputsJSON
	snapshot.TimeoutSeconds = obligation.TimeoutSeconds
	snapshot.OnSuccess = obligation.OnSuccess
	snapshot.MinRollIntervalSeconds = obligation.MinRollIntervalSeconds
	snapshot.RollFallback = obligation.RollFallback
	snapshot.MaxDeferAgeSeconds = obligation.MaxDeferAgeSeconds
	return m.runRequired(&snapshot, app, deployment, obligation)
}

func (m *Manager) runRequired(sched *db.Schedule, app *db.App, deployment *db.Deployment, obligation *db.ScheduleDeployObligation) (int64, error) {
	m.mu.Lock()
	gate := m.producerGateFor(sched.ID)
	admission := m.admissionLockFor(sched.ID)
	m.mu.Unlock()

	// Reserve writer admission synchronously, but acquire the potentially
	// long-held writer gate in the run goroutine. The durable dispatcher stays
	// non-blocking while later readers/barriers still cannot overtake this run.
	if !admission.TryLock() {
		return 0, errors.New("producer admission is busy; retry convergence")
	}
	if pending, err := m.store.HasPendingDeployment(app.ID); err != nil {
		admission.Unlock()
		return 0, fmt.Errorf("check pending deployment for app %d: %w", app.ID, err)
	} else if pending {
		admission.Unlock()
		return 0, ErrAppDeploying
	}
	current, err := m.store.GetServingDeployment(app.ID)
	if err != nil {
		admission.Unlock()
		return 0, fmt.Errorf("revalidate deployment for app %d: %w", app.ID, err)
	}
	if !sameServingBundle(current, deployment) {
		admission.Unlock()
		return 0, fmt.Errorf("deployment %d is no longer current", deployment.ID)
	}
	runID, err := m.insertDeployRunRow(sched, app, deployment, obligation)
	if err != nil {
		admission.Unlock()
		return 0, err
	}
	ctx, cancel := m.buildRunContext()
	if err := m.commitAdmission(runID, app.ID, cancel, false); err != nil {
		cancel()
		admission.Unlock()
		m.finishRun(sched, runID, "interrupted", nil, false)
		return runID, err
	}
	go func() {
		defer m.wg.Done()
		defer cancel()
		defer m.unregisterActive(runID)
		gate.Lock()
		admission.Unlock()
		defer gate.Unlock()
		// BeginDeployment is recorded before its producer gates are acquired.
		// Recheck after exclusive admission so a newly pending deployment cannot
		// make this immutable old-bundle writer run inside a deploy barrier. The
		// producer did not run, so the run counts as interrupted: this bundle is
		// still owed one if the deployment that got in between does not replace it.
		if pending, err := m.store.HasPendingDeployment(app.ID); err != nil || pending {
			m.finishRun(sched, runID, "interrupted", nil, false)
			return
		}
		current, err := m.store.GetServingDeployment(app.ID)
		if err != nil || !sameServingBundle(current, deployment) {
			m.finishRun(sched, runID, "interrupted", nil, false)
			return
		}
		if ctx.Err() != nil {
			m.finishRun(sched, runID, m.cancelStatus(runID), nil, false)
			return
		}
		m.execute(ctx, sched, app, deployment, runID, "deploy", nil, false)
	}()
	return runID, nil
}

func (m *Manager) runForDeployment(sched *db.Schedule, app *db.App, deployment *db.Deployment, trigger string, userID *int64, gate *sync.RWMutex) (int64, error) {
	switch sched.OverlapPolicy {
	case "skip":
		return m.runWithSkip(sched, app, deployment, trigger, userID, gate)
	case "queue":
		return m.runWithQueue(sched, app, deployment, trigger, userID, gate)
	case "concurrent":
		return m.runConcurrent(sched, app, deployment, trigger, userID, gate)
	default:
		gate.RUnlock()
		return 0, fmt.Errorf("unknown overlap_policy %q", sched.OverlapPolicy)
	}
}

// runWithSkip launches a run only if no other run for this schedule is active.
// If one is already running, it records a skipped_overlap row and returns.
func (m *Manager) runWithSkip(sched *db.Schedule, app *db.App, deployment *db.Deployment, trigger string, userID *int64, gate *sync.RWMutex) (int64, error) {
	m.mu.Lock()
	slot := m.lockFor(sched.ID)
	acquired := slot.tryLock()
	m.mu.Unlock()

	if !acquired {
		gate.RUnlock()
		return m.recordSkipped(sched, deployment, trigger, userID)
	}

	return m.runWithOwnedSlot(sched, app, deployment, trigger, userID, gate, slot)
}

// runWithOwnedSlot transfers an already-acquired execution slot to the run.
func (m *Manager) runWithOwnedSlot(sched *db.Schedule, app *db.App, deployment *db.Deployment, trigger string, userID *int64, gate *sync.RWMutex, slot *schedLock) (int64, error) {

	runID, err := m.insertRunRow(sched, app, deployment, trigger, userID)
	if err != nil {
		slot.unlock()
		gate.RUnlock()
		return 0, err
	}

	ctx, cancel := m.buildRunContext()
	if err := m.commitAdmission(runID, app.ID, cancel, false); err != nil {
		cancel()
		slot.unlock()
		gate.RUnlock()
		m.finishRun(sched, runID, "interrupted", nil, false)
		return runID, err
	}
	go func() {
		defer m.wg.Done()
		defer slot.unlock()
		defer gate.RUnlock()
		defer cancel()
		defer m.unregisterActive(runID)
		m.executeOrdinary(ctx, sched, app, deployment, runID, trigger, userID)
	}()

	return runID, nil
}

// runWithQueue serializes runs of one schedule with at most one active and
// at most one waiting behind it. Additional concurrent runs are recorded as
// skipped_overlap.
//
// The schedule lock is acquired synchronously inside Run() — never inside
// the launched goroutine — so admission order is preserved across
// back-to-back triggers. If two callers race to admit at the same time,
// the channel send is atomic and one wins cleanly; without synchronous
// acquisition the launched goroutines could run in either order regardless
// of which Run() returned first.
//
// The cancel context is registered up-front, before slot.lock starts to
// wait, so a Cancel() RPC reaches a still-queued run. The acquisition
// itself is context-aware: when Cancel arrives while a run is queued,
// slot.lock returns false and the goroutine frees its semaphore slot and
// finalises the run as cancelled without first waiting for the active run
// to release the lock.
func (m *Manager) runWithQueue(sched *db.Schedule, app *db.App, deployment *db.Deployment, trigger string, userID *int64, gate *sync.RWMutex) (int64, error) {
	m.mu.Lock()
	sem := m.queueChan(sched.ID)
	slot := m.lockFor(sched.ID)
	m.mu.Unlock()

	// Fast path: if the slot is free, become the active run synchronously
	// here in the caller's goroutine. This locks in admission order before
	// any goroutine is launched.
	if slot.tryLock() {
		runID, err := m.insertRunRow(sched, app, deployment, trigger, userID)
		if err != nil {
			slot.unlock()
			gate.RUnlock()
			return 0, err
		}
		ctx, cancel := m.buildRunContext()
		if err := m.commitAdmission(runID, app.ID, cancel, false); err != nil {
			cancel()
			slot.unlock()
			gate.RUnlock()
			m.finishRun(sched, runID, "interrupted", nil, false)
			return runID, err
		}
		go func() {
			defer m.wg.Done()
			defer slot.unlock()
			defer gate.RUnlock()
			defer cancel()
			defer m.unregisterActive(runID)
			m.executeOrdinary(ctx, sched, app, deployment, runID, trigger, userID)
		}()
		return runID, nil
	}

	// Slot is held by an active run. Try to take the single queue slot.
	select {
	case sem <- struct{}{}:
	default:
		gate.RUnlock()
		return m.recordSkipped(sched, deployment, trigger, userID)
	}

	runID, err := m.insertRunRow(sched, app, deployment, trigger, userID)
	if err != nil {
		<-sem
		gate.RUnlock()
		return 0, err
	}

	ctx, cancel := m.buildRunContext()
	if err := m.commitAdmission(runID, app.ID, cancel, false); err != nil {
		cancel()
		<-sem
		gate.RUnlock()
		m.finishRun(sched, runID, "interrupted", nil, false)
		return runID, err
	}
	go func() {
		defer m.wg.Done()
		defer cancel()
		defer m.unregisterActive(runID)
		defer gate.RUnlock()

		if !slot.lock(ctx) {
			// Cancel arrived while waiting in the queue. Free the
			// queue slot first so a new admission can take our place,
			// then finalise as cancelled. We never acquired the slot,
			// so do not call slot.unlock.
			<-sem
			m.finishRun(sched, runID, m.cancelStatus(runID), nil, false)
			return
		}
		// Promoted from queued to active. Free the queue slot now —
		// not at goroutine exit — so one new run can wait behind us
		// during execution. Holding sem through execute would collapse
		// the queue policy to "skip" (one active, no queued).
		<-sem
		defer slot.unlock()
		m.executeOrdinary(ctx, sched, app, deployment, runID, trigger, userID)
	}()

	return runID, nil
}

// runConcurrent allows ordinary runs to overlap one another; the shared
// producer gate still excludes required convergence work.
func (m *Manager) runConcurrent(sched *db.Schedule, app *db.App, deployment *db.Deployment, trigger string, userID *int64, gate *sync.RWMutex) (int64, error) {
	runID, err := m.insertRunRow(sched, app, deployment, trigger, userID)
	if err != nil {
		gate.RUnlock()
		return 0, err
	}

	ctx, cancel := m.buildRunContext()
	if err := m.commitAdmission(runID, app.ID, cancel, false); err != nil {
		cancel()
		gate.RUnlock()
		m.finishRun(sched, runID, "interrupted", nil, false)
		return runID, err
	}
	go func() {
		defer m.wg.Done()
		defer cancel()
		defer m.unregisterActive(runID)
		defer gate.RUnlock()
		m.executeOrdinary(ctx, sched, app, deployment, runID, trigger, userID)
	}()

	return runID, nil
}

// executeOrdinary runs after admission synchronously transferred a producer
// read gate to its goroutine. Required convergence takes the exclusive side.
func (m *Manager) executeOrdinary(ctx context.Context, sched *db.Schedule, app *db.App, deployment *db.Deployment, runID int64, trigger string, userID *int64) {
	if ctx.Err() != nil {
		m.finishRun(sched, runID, m.cancelStatus(runID), nil, false)
		return
	}
	m.execute(ctx, sched, app, deployment, runID, trigger, userID, false)
}

// producerGateFor must be called with m.mu held.
func (m *Manager) producerGateFor(scheduleID int64) *sync.RWMutex {
	gate := m.producerGates[scheduleID]
	if gate == nil {
		gate = &sync.RWMutex{}
		m.producerGates[scheduleID] = gate
	}
	return gate
}

// publicationGate makes writer waits cancellable without allowing newly
// booting consumers to overtake a waiting writer. The admission mutex stays
// held until the writer acquires the RW lock or abandons its wait.
type publicationGate struct {
	sync.RWMutex
	admission sync.Mutex
}

func (g *publicationGate) RLock() {
	g.admission.Lock()
	g.RWMutex.RLock()
	g.admission.Unlock()
}

func (g *publicationGate) TryRLock() bool {
	if !g.admission.TryLock() {
		return false
	}
	defer g.admission.Unlock()
	return g.RWMutex.TryRLock()
}

func (g *publicationGate) lockContext(ctx context.Context) error {
	if err := waitAdmission(ctx, g.admission.TryLock); err != nil {
		return err
	}
	defer g.admission.Unlock()
	return waitAdmission(ctx, g.RWMutex.TryLock)
}

// publicationGateFor must be called with m.mu held.
func (m *Manager) publicationGateFor(appID int64) *publicationGate {
	gate := m.publicationGates[appID]
	if gate == nil {
		gate = &publicationGate{}
		m.publicationGates[appID] = gate
	}
	return gate
}

// writerGateFor must be called with m.mu held.
func (m *Manager) writerGateFor(appID int64) *publicationGate {
	gate := m.writerGates[appID]
	if gate == nil {
		gate = &publicationGate{}
		m.writerGates[appID] = gate
	}
	return gate
}

// AcquireConsumerBootGate prevents a designated producer from publishing while
// a fresh consumer starts, reads startup data, and persists the generation it
// actually loaded. Callers must hold the returned release through UpsertReplica.
// It waits for every running writer, including one that lets the serving
// deployment start consumers.
func (m *Manager) AcquireConsumerBootGate(appID int64) (func(), error) {
	m.mu.Lock()
	gate := m.writerGateFor(appID)
	m.mu.Unlock()
	gate.RLock()
	releaseWriter, _, err := m.acquireWriterFileLockContext(context.Background(), appID, unix.LOCK_SH)
	if err != nil {
		gate.RUnlock()
		return nil, err
	}
	releasePublication, err := m.acquirePublicationReader(appID)
	if err != nil {
		releaseWriter()
		gate.RUnlock()
		return nil, err
	}
	return func() {
		releasePublication()
		releaseWriter()
		gate.RUnlock()
	}, nil
}

// acquirePublicationReader holds off the moment a run's data becomes the app's
// current publication, and every writer that does not let consumers start.
func (m *Manager) acquirePublicationReader(appID int64) (func(), error) {
	m.mu.Lock()
	gate := m.publicationGateFor(appID)
	m.mu.Unlock()
	gate.RLock()
	releaseFile, _, err := m.acquirePublicationFileLock(appID, unix.LOCK_SH)
	if err != nil {
		gate.RUnlock()
		return nil, err
	}
	return func() {
		releaseFile()
		gate.RUnlock()
	}, nil
}

// AcquireServingConsumerBootGate is AcquireCompatibleConsumerBootGate for
// starting another consumer of the deployment that is already serving. It does
// not wait for a run that keeps the previous publication intact until it
// succeeds. The held gate still delays that run's completion until the consumer
// has registered the generation it loaded.
func (m *Manager) AcquireServingConsumerBootGate(appID int64) (func(), error) {
	release, err := m.acquirePublicationReader(appID)
	if err != nil {
		return nil, err
	}
	quarantined, err := m.store.ServingStartQuarantined(appID)
	if err != nil {
		release()
		return nil, fmt.Errorf("check compatibility under consumer publication fence: %w", err)
	}
	if quarantined {
		release()
		return nil, ErrAppCompatibilityQuarantined
	}
	return release, nil
}

// ErrConsumerBootBusy means publication ownership is held or queued elsewhere.
var ErrConsumerBootBusy = errors.New("data publication is in progress")

// TryAcquireCompatibleConsumerBootGate is the nonblocking background-activation
// counterpart. Preserve writer priority at both local admission and flock, and
// check compatibility only after acquiring both publication fences.
func (m *Manager) TryAcquireCompatibleConsumerBootGate(appID int64) (func(), error) {
	m.mu.Lock()
	writerGate, gate := m.writerGateFor(appID), m.publicationGateFor(appID)
	m.mu.Unlock()
	releaseWriter, err := tryReadFence(writerGate, m.lockPath(appID, "writers"))
	if err != nil {
		return nil, err
	}
	releasePublication, err := tryReadFence(gate, m.lockPath(appID, "publication"))
	if err != nil {
		releaseWriter()
		return nil, err
	}
	release := func() { releasePublication(); releaseWriter() }
	quarantined, err := m.store.AppCompatibilityQuarantined(appID)
	if err != nil {
		release()
		return nil, err
	}
	if quarantined {
		release()
		return nil, ErrAppCompatibilityQuarantined
	}
	return release, nil
}

// tryReadFence takes the shared side of a gate and its lock file without
// waiting. ErrConsumerBootBusy means a writer holds or awaits either.
func tryReadFence(gate *publicationGate, path string) (func(), error) {
	if !gate.TryRLock() {
		return nil, ErrConsumerBootBusy
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		gate.RUnlock()
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		_ = f.Close()
		gate.RUnlock()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrConsumerBootBusy
		}
		return nil, err
	}
	return func() { _ = f.Close(); gate.RUnlock() }, nil
}

// AcquireCompatibleConsumerBootGate atomically couples publication exclusion
// with the durable compatibility check ordinary consumer starts require. The
// check runs after both the in-process and cross-process read fences are held,
// so a writer cannot fail and create uncertainty between check and boot.
func (m *Manager) AcquireCompatibleConsumerBootGate(appID int64) (func(), error) {
	release, err := m.AcquireConsumerBootGate(appID)
	if err != nil {
		return nil, err
	}
	quarantined, err := m.store.AppCompatibilityQuarantined(appID)
	if err != nil {
		release()
		return nil, fmt.Errorf("check compatibility under consumer publication fence: %w", err)
	}
	if quarantined {
		release()
		return nil, ErrAppCompatibilityQuarantined
	}
	return release, nil
}

// publicationWriter is a run's hold on the app's serving data. files are the
// lock descriptors the run's process tree inherits.
type publicationWriter struct {
	files  []*os.File
	shared bool // the serving deployment may start consumers during the run

	gate            *publicationGate
	publicationFile *os.File
	unlockGate      func() // releases gate in the mode it is held; nil when not held
	releaseFiles    func()
	releaseWriter   func()
}

// release is idempotent only through its single deferred call in execute.
func (w *publicationWriter) release() {
	w.releaseFiles()
	if w.unlockGate != nil {
		w.unlockGate()
	}
	w.releaseWriter()
}

// acquirePublicationWriter makes the run the app's only data writer. Whether
// the publication itself is locked shared or exclusive is decided once the run
// is the only writer, because an earlier writer's result can change the answer.
func (m *Manager) acquirePublicationWriter(ctx context.Context, appID, runID int64) (*publicationWriter, error) {
	m.mu.Lock()
	writerGate, gate := m.writerGateFor(appID), m.publicationGateFor(appID)
	m.mu.Unlock()
	if err := writerGate.lockContext(ctx); err != nil {
		return nil, err
	}
	releaseWriterFile, writerFile, err := m.acquireWriterFileLockContext(ctx, appID, unix.LOCK_EX)
	if err != nil {
		writerGate.Unlock()
		return nil, err
	}
	w := &publicationWriter{gate: gate, releaseWriter: func() { releaseWriterFile(); writerGate.Unlock() }}
	w.shared, err = m.store.ScheduleRunAllowsStarts(runID)
	if err != nil {
		slog.Warn("schedule run: cannot tell whether the app may start meanwhile; holding starts back", "run", runID, "err", err)
		w.shared = false
	}
	mode := unix.LOCK_EX
	if w.shared {
		mode = unix.LOCK_SH
		gate.RLock()
		w.unlockGate = gate.RUnlock
	} else {
		if err := gate.lockContext(ctx); err != nil {
			w.releaseWriter()
			return nil, err
		}
		w.unlockGate = gate.Unlock
	}
	w.releaseFiles, w.publicationFile, err = m.acquirePublicationFileLockContext(ctx, appID, mode)
	if err != nil {
		w.unlockGate()
		w.releaseWriter()
		return nil, err
	}
	w.files = []*os.File{writerFile, w.publicationFile}
	return w, nil
}

// awaitStartingConsumers makes a shared publication lock exclusive. A consumer
// that starts during the run records the app's current publication as the one it
// loaded, so that publication may not change until the consumer has registered.
// Otherwise a consumer of the previous data would count as up to date and the
// roll that follows would pass it over.
//
// Neither step is atomic: another reader can get in between. That is safe,
// because the caller keeps the writer gate, so the reader can only be one more
// start of the serving deployment, and this waits for it as well.
func (w *publicationWriter) awaitStartingConsumers(ctx context.Context) error {
	if !w.shared {
		return nil
	}
	w.gate.RUnlock()
	w.unlockGate = nil
	if err := w.gate.lockContext(ctx); err != nil {
		return err
	}
	w.unlockGate = w.gate.Unlock
	if err := flockContext(ctx, w.publicationFile, unix.LOCK_EX); err != nil {
		return err
	}
	// The last consumer can let go just after ctx ends, before either wait has
	// noticed. The caller has given up by then, so holding the lock is no longer
	// enough to publish.
	if err := ctx.Err(); err != nil {
		return err
	}
	w.shared = false
	return nil
}

func (m *Manager) acquireJobExecution(ctx context.Context, appID int64) (func(), *os.File, error) {
	return m.acquireJobExecutionFileLockContext(ctx, appID, unix.LOCK_SH)
}

// AcquireConsumerLifetime is wired into process.Manager.Start. A native
// consumer inherits the shared descriptor, so even an untracked survivor
// remains visible to the exclusive candidate-producer fence.
func (m *Manager) AcquireConsumerLifetime(appID int64) (func(), *os.File, error) {
	return m.acquireConsumerLifetimeFileLockContext(context.Background(), appID, unix.LOCK_SH)
}

func (m *Manager) AcquireExclusiveConsumerLifetime(ctx context.Context, appID int64) (func(), error) {
	release, _, err := m.acquireConsumerLifetimeFileLockContext(ctx, appID, unix.LOCK_EX)
	return release, err
}

// ConsumerLifetimeFree reports whether no process holds the app's
// consumer-lifetime lock. Every native consumer inherits that lock for as
// long as it runs, tracked or not, so a free lock proves that no native
// worker of the app survives on this host. The probe never waits: it tries
// one exclusive acquisition and releases it at once.
func (m *Manager) ConsumerLifetimeFree(appID int64) (bool, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, _, err := m.acquireConsumerLifetimeFileLockContext(ctx, appID, unix.LOCK_EX)
	if errors.Is(err, context.Canceled) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	release()
	return true, nil
}

// AcquirePublicationRecoveryFences takes an exclusive physical-writer fence
// for every app in stable order. A successor owner holds these while it
// terminalizes inherited running rows and decides which consumers are safe to
// recover. The context-aware file acquisition lets a process that loses the
// lease while waiting abandon startup cleanly.
func (m *Manager) AcquirePublicationRecoveryFences(ctx context.Context, appIDs []int64) (func(), error) {
	ids := append([]int64(nil), appIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	unique := ids[:0]
	for _, id := range ids {
		if len(unique) == 0 || unique[len(unique)-1] != id {
			unique = append(unique, id)
		}
	}
	releases := make([]func(), 0, 3*len(unique))
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, appID := range unique {
		releaseExecution, _, err := m.acquireJobExecutionFileLockContext(ctx, appID, unix.LOCK_EX)
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, releaseExecution)
		m.mu.Lock()
		writerGate, gate := m.writerGateFor(appID), m.publicationGateFor(appID)
		m.mu.Unlock()
		if err := writerGate.lockContext(ctx); err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, writerGate.Unlock)
		releaseWriterFile, _, err := m.acquireWriterFileLockContext(ctx, appID, unix.LOCK_EX)
		if err != nil {
			releaseAll()
			return nil, err
		}
		if err := gate.lockContext(ctx); err != nil {
			releaseWriterFile()
			releaseAll()
			return nil, err
		}
		releases = append(releases, gate.Unlock)
		releasePublicationFile, _, err := m.acquirePublicationFileLockContext(ctx, appID, unix.LOCK_EX)
		// Holding the publication file exclusively keeps out every writer and
		// consumer, so the writer file is only needed to get there. Startup holds
		// these fences for all apps at once, which makes each descriptor count.
		releaseWriterFile()
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, releasePublicationFile)
	}
	var once sync.Once
	return func() { once.Do(releaseAll) }, nil
}

// acquirePublicationFileLock extends the in-process RW fence across ZDT/HA
// processes on the same data filesystem. A distinct descriptor per acquisition
// is required: flock state is associated with an open file description, so
// sharing one descriptor would let concurrent readers accidentally convert it.
func (m *Manager) acquirePublicationFileLock(appID int64, mode int) (func(), *os.File, error) {
	return m.acquirePublicationFileLockContext(context.Background(), appID, mode)
}

func (m *Manager) acquirePublicationFileLockContext(ctx context.Context, appID int64, mode int) (func(), *os.File, error) {
	return acquireFileLockContext(ctx, m.lockPath(appID, "publication"), mode, fmt.Sprintf("app %d publication", appID))
}

func (m *Manager) acquireWriterFileLockContext(ctx context.Context, appID int64, mode int) (func(), *os.File, error) {
	return acquireFileLockContext(ctx, m.lockPath(appID, "writers"), mode, fmt.Sprintf("app %d publication writer", appID))
}

func (m *Manager) lockPath(appID int64, kind string) string {
	return filepath.Join(m.publicationLockDir, fmt.Sprintf("app-%d.%s.lock", appID, kind))
}

func (m *Manager) acquireJobExecutionFileLockContext(ctx context.Context, appID int64, mode int) (func(), *os.File, error) {
	return acquireFileLockContext(ctx, m.lockPath(appID, "jobs"), mode, fmt.Sprintf("app %d schedule execution", appID))
}

func (m *Manager) acquireConsumerLifetimeFileLockContext(ctx context.Context, appID int64, mode int) (func(), *os.File, error) {
	return acquireFileLockContext(ctx, m.lockPath(appID, "consumers"), mode, fmt.Sprintf("app %d consumer lifetime", appID))
}

// flockContext polls so that a wait can be cancelled. On a descriptor that
// already holds the lock it converts it, which can give up the held lock first.
func flockContext(ctx context.Context, f *os.File, mode int) error {
	for {
		err := unix.Flock(int(f.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func acquireFileLockContext(ctx context.Context, path string, mode int, label string) (func(), *os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s lock: %w", label, err)
	}
	if err := flockContext(ctx, f, mode); err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("acquire %s lock: %w", label, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			// Close rather than LOCK_UN. A native producer inherits this same open
			// file description; an explicit unlock would drop the fence for every
			// inherited reference, including a still-running background writer.
			// Closing our reference leaves flock held until the final descendant
			// closes its copy.
			_ = f.Close()
		})
	}, f, nil
}

func schedulePublishesData(sched *db.Schedule, trigger string) bool {
	return trigger == "deploy" || sched.DeployTrigger != schedulespec.DeployTriggerNever || sched.OnSuccess == "roll"
}

// asExplicitRepairPublisher makes a manual run the authoritative fenced writer
// when this exact schedule owns durable write uncertainty. This is independent
// of its declaration because legacy schedules had no producer policy to
// preserve; without this narrow promotion, the fail-closed upgrade fence would
// be impossible to repair for an on_success=none/deploy_trigger=never job.
func (m *Manager) asExplicitRepairPublisher(sched *db.Schedule, trigger string) (*db.Schedule, error) {
	if trigger != "manual" || schedulePublishesData(sched, trigger) {
		return sched, nil
	}
	repair, err := m.store.ScheduleProducerRepairRequired(sched.ID)
	if err != nil {
		return nil, fmt.Errorf("check schedule %d producer repair: %w", sched.ID, err)
	}
	if !repair {
		return sched, nil
	}
	snapshot := *sched
	// The execution-only policy marker feeds every publication/fencing decision
	// without mutating the persisted declaration or requesting an activation.
	snapshot.DeployTrigger = schedulespec.DeployTriggerBundleChange
	return &snapshot, nil
}

// AcquireProducerGates excludes every ordinary or convergence execution for
// the supplied schedules. Deployment uses this barrier while it prepares and
// publishes candidate-bundle data before any candidate consumer starts. IDs
// are sorted and deduplicated so two callers can never deadlock by choosing a
// different lock order.
func (m *Manager) AcquireProducerGates(scheduleIDs []int64) func() {
	ids := append([]int64(nil), scheduleIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	unique := ids[:0]
	for _, id := range ids {
		if len(unique) == 0 || unique[len(unique)-1] != id {
			unique = append(unique, id)
		}
	}
	gates := make([]*sync.RWMutex, 0, len(unique))
	admissions := make([]*sync.Mutex, 0, len(unique))
	m.mu.Lock()
	for _, id := range unique {
		admissions = append(admissions, m.admissionLockFor(id))
		gates = append(gates, m.producerGateFor(id))
	}
	m.mu.Unlock()
	for _, admission := range admissions {
		admission.Lock()
	}
	for _, gate := range gates {
		gate.Lock()
	}
	for i := len(admissions) - 1; i >= 0; i-- {
		admissions[i].Unlock()
	}
	return func() {
		for i := len(gates) - 1; i >= 0; i-- {
			gates[i].Unlock()
		}
	}
}

// RunCandidateProducerLocked synchronously executes one immutable candidate
// producer while its gate is held by AcquireProducerGates. Completion and
// authoritative producer provenance are durable before this method returns,
// making it suitable as a pre-start deployment barrier.
func (m *Manager) RunCandidateProducerLocked(sched *db.Schedule, app *db.App, deployment *db.Deployment) (int64, error) {
	if sched == nil || app == nil || deployment == nil {
		return 0, errors.New("candidate producer requires schedule, app, and deployment")
	}
	if sched.AppID != app.ID || deployment.AppID != app.ID {
		return 0, errors.New("candidate producer app identity mismatch")
	}
	// This synchronous producer belongs to an already-admitted app operation.
	// The reload's fleet fence waits for that operation, so allow it to finish
	// even while independent schedule admissions are paused.
	if err := m.beginAdmission(true); err != nil {
		return 0, err
	}
	defer m.endAdmission()
	snapshot := *sched
	// Serving activation is unnecessary and unsafe before the candidate app is
	// live. The normal policy remains on the persisted declaration for later
	// cron/manual runs.
	snapshot.OnSuccess = "none"
	runID, err := m.insertRunRow(&snapshot, app, deployment, "deploy", nil)
	if err != nil {
		return 0, err
	}
	ctx, cancel := m.buildRunContext()
	if err := m.commitAdmission(runID, app.ID, cancel, true); err != nil {
		cancel()
		m.finishRun(&snapshot, runID, "interrupted", nil, false)
		return runID, err
	}
	defer m.wg.Done()
	defer cancel()
	defer m.unregisterActive(runID)
	m.execute(ctx, &snapshot, app, deployment, runID, "deploy", nil, true)
	run, err := m.store.GetScheduleRun(runID)
	if err != nil {
		return runID, fmt.Errorf("read candidate producer result: %w", err)
	}
	if run.Status != "succeeded" {
		return runID, fmt.Errorf("candidate producer run %d finished %s", runID, run.Status)
	}
	return runID, nil
}

// buildRunContext returns a cancel-only context used for the lifetime of
// one schedule run from queue admission to completion. The schedule's
// per-run timeout is applied later, inside execute, so the timeout
// window starts when the runtime actually runs — not while the run is
// still waiting in the queue. The caller owns cancel and must defer it
// (the same cancel is registered in m.active so a Cancel() RPC can
// trigger it from outside).
func (m *Manager) buildRunContext() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

// insertRunRow creates a schedule_runs row with status "running", opens the
// run's span, and returns its ID.
func (m *Manager) insertRunRow(sched *db.Schedule, app *db.App, deployment *db.Deployment, trigger string, userID *int64) (int64, error) {
	canonical, fingerprint, err := schedulespec.ProducerBundleIdentity(sched.CommandJSON, sched.InputsJSON, deployment.BundleDir)
	if err != nil {
		return 0, err
	}
	deploymentID := deployment.ID
	runID, err := m.store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID:             sched.ID,
		Status:                 "running",
		Trigger:                trigger,
		TriggeredByUserID:      userID,
		StartedAt:              time.Now().UTC(),
		LogPath:                "", // updated after log file creation
		OnSuccess:              sched.OnSuccess,
		MinRollIntervalSeconds: sched.MinRollIntervalSeconds,
		RollFallback:           sched.RollFallback,
		MaxDeferAgeSeconds:     sched.MaxDeferAgeSeconds,
		OnFailure:              sched.OnFailure,
		DeploymentID:           &deploymentID,
		AppVersion:             deployment.Version,
		ContentDigest:          deployment.ContentDigest,
		ProducerFingerprint:    fingerprint,
		ProducerCommandJSON:    canonical,
		PublishesData:          schedulePublishesData(sched, trigger),
	})
	if err != nil {
		return 0, err
	}
	m.startRunSpan(sched, app, deployment.ID, runID, trigger)
	return runID, nil
}

// insertDeployRunRow creates the running row for a deploy obligation, opens
// the run's span, and returns its ID.
func (m *Manager) insertDeployRunRow(sched *db.Schedule, app *db.App, deployment *db.Deployment, obligation *db.ScheduleDeployObligation) (int64, error) {
	deploymentID := deployment.ID
	obligationID := obligation.ID
	runID, err := m.store.InsertDeployScheduleRun(db.InsertScheduleRunParams{
		ScheduleID:             sched.ID,
		Status:                 "running",
		Trigger:                "deploy",
		StartedAt:              time.Now().UTC(),
		OnSuccess:              obligation.OnSuccess,
		MinRollIntervalSeconds: obligation.MinRollIntervalSeconds,
		RollFallback:           obligation.RollFallback,
		MaxDeferAgeSeconds:     obligation.MaxDeferAgeSeconds,
		DeploymentID:           &deploymentID,
		AppVersion:             deployment.Version,
		ContentDigest:          deployment.ContentDigest,
		ProducerFingerprint:    obligation.ProducerFingerprint,
		ProducerCommandJSON:    obligation.ProducerCommandJSON,
		PublishesData:          true,
		DeployObligationID:     &obligationID,
	})
	if err != nil {
		return 0, err
	}
	m.startRunSpan(sched, app, deployment.ID, runID, "deploy")
	return runID, nil
}

// recordSkipped inserts a run row and immediately finishes it with
// status "skipped_overlap". Returns the run ID.

func (m *Manager) recordSkipped(sched *db.Schedule, deployment *db.Deployment, trigger string, userID *int64) (int64, error) {
	canonical, fingerprint, identityErr := schedulespec.ProducerBundleIdentity(sched.CommandJSON, sched.InputsJSON, deployment.BundleDir)
	if identityErr != nil {
		return 0, identityErr
	}
	deploymentID := deployment.ID
	runID, err := m.store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID:             sched.ID,
		Status:                 "skipped_overlap",
		Trigger:                trigger,
		TriggeredByUserID:      userID,
		StartedAt:              time.Now().UTC(),
		OnSuccess:              sched.OnSuccess,
		MinRollIntervalSeconds: sched.MinRollIntervalSeconds,
		RollFallback:           sched.RollFallback,
		MaxDeferAgeSeconds:     sched.MaxDeferAgeSeconds,
		OnFailure:              sched.OnFailure,
		DeploymentID:           &deploymentID,
		AppVersion:             deployment.Version,
		ContentDigest:          deployment.ContentDigest,
		ProducerFingerprint:    fingerprint,
		ProducerCommandJSON:    canonical,
		PublishesData:          schedulePublishesData(sched, trigger),
	})
	if err != nil {
		return 0, fmt.Errorf("insert skipped run: %w", err)
	}
	if err := m.store.FinishScheduleRun(db.FinishScheduleRunParams{
		RunID:  runID,
		Status: "skipped_overlap",
		// No process ran, so no exit code was observed.
		ExitCode:   nil,
		FinishedAt: time.Now().UTC(),
	}); err != nil {
		return runID, fmt.Errorf("finish skipped run: %w", err)
	}
	return runID, nil
}

// execute performs the actual command run: building params, calling RunOnce,
// and recording the final status. It is always called in a goroutine. ctx
// is owned and cancelled by the caller; execute does not register/unregister
// it, because for the queue policy the cancel must be observable while the
// goroutine is still blocked acquiring the per-schedule lock (see
// runWithQueue).
//
// The schedule's per-run timeout is applied here, deriving runCtx from
// ctx. Timing the timeout from execute (rather than from queue admission)
// guarantees a queued run gets its full configured timeout window once
// it actually starts running.
func (m *Manager) execute(ctx context.Context, sched *db.Schedule, app *db.App, deployment *db.Deployment, runID int64, trigger string, userID *int64, candidate bool) {
	// Global concurrency gate. Wait here (not before goroutine launch) so the
	// per-run timeout below still starts only once the run actually runs. A
	// Cancel() while queued for a slot finalises the run as cancelled instead
	// of hanging.
	select {
	case m.globalSem <- struct{}{}:
		defer func() { <-m.globalSem }()
	case <-ctx.Done():
		m.finishRun(sched, runID, m.cancelStatus(runID), nil, false)
		return
	}
	releaseExecution, executionLifetimeFile, err := m.acquireJobExecution(ctx, app.ID)
	if err != nil {
		slog.Error("schedule run: acquire physical execution fence", "schedule", sched.ID, "run", runID, "err", err)
		status := "failed"
		if ctx.Err() != nil {
			status = m.cancelStatus(runID)
		}
		m.finishRun(sched, runID, status, nil, false)
		return
	}
	defer releaseExecution()
	if ctx.Err() != nil {
		m.finishRun(sched, runID, m.cancelStatus(runID), nil, false)
		return
	}
	if run, err := m.store.GetScheduleRun(runID); err != nil || run.Status != "running" {
		m.finishRun(sched, runID, "superseded", nil, false)
		return
	}
	if !candidate && !m.servingRunStillCurrent(sched, app, deployment, runID, trigger) {
		m.finishRun(sched, runID, "superseded", nil, false)
		return
	}
	var writer *publicationWriter
	var candidateConsumerFenceFile *os.File
	if schedulePublishesData(sched, trigger) {
		writer, err = m.acquirePublicationWriter(ctx, app.ID, runID)
		if err != nil {
			slog.Error("schedule run: acquire publication fence", "schedule", sched.ID, "run", runID, "err", err)
			status := "failed"
			if ctx.Err() != nil {
				status = m.cancelStatus(runID)
			}
			m.finishRun(sched, runID, status, nil, false)
			return
		}
		defer writer.release()
		if candidate {
			releaseConsumers, consumerFile, err := m.acquireConsumerLifetimeFileLockContext(ctx, app.ID, unix.LOCK_EX)
			if err != nil {
				slog.Error("schedule run: acquire candidate consumer lifetime fence", "schedule", sched.ID, "run", runID, "err", err)
				status := "failed"
				if ctx.Err() != nil {
					status = m.cancelStatus(runID)
				}
				m.finishRun(sched, runID, status, nil, false)
				return
			}
			defer releaseConsumers()
			candidateConsumerFenceFile = consumerFile
		}
		select {
		case <-ctx.Done():
			m.finishRun(sched, runID, m.cancelStatus(runID), nil, false)
			return
		default:
		}
		// The writer may have been admitted by a retiring process before a new
		// deployment acquired the shared consumer fence, then waited behind that
		// consumer and reached this exclusive fence only after promotion. Validate
		// at the physical write boundary so an old bundle/command cannot overwrite
		// data after new consumers start. Candidate producers are the deliberate
		// exception: they execute the exact pending deployment while its lifecycle
		// handler owns the app operation fence.
		if !candidate && !m.servingRunStillCurrent(sched, app, deployment, runID, trigger) {
			m.finishRun(sched, runID, "superseded", nil, false)
			return
		}
	}

	runCtx := ctx
	if sched.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(sched.TimeoutSeconds)*time.Second)
		defer cancel()
	}
	// Build log file path and create directory.
	logDir := filepath.Join(m.appsDir, app.Slug, "schedules", fmt.Sprintf("%d", sched.ID))
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		m.finishRun(sched, runID, "failed", nil, false)
		return
	}
	logPath := filepath.Join(logDir, fmt.Sprintf("run-%d.log", runID))

	// The log belongs to this run alone and is kept whole, so it starts empty
	// and is not rotated.
	if err := os.Remove(logPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.finishRun(sched, runID, "failed", nil, false)
		return
	}
	logFile, err := process.OpenLogFile(logPath, math.MaxInt64)
	if err != nil {
		m.finishRun(sched, runID, "failed", nil, false)
		return
	}
	defer logFile.Close()

	if err := m.store.SetScheduleRunLogPath(runID, logPath); err != nil {
		slog.Warn("set schedule run log path", "run", runID, "err", err)
		// Non-fatal — proceed with the run. The streaming endpoint will fall back gracefully.
	}

	// Secret values are partitioned into secretEnv so the runtime can deliver
	// them out of band; non-secret values stay in env.
	plan, err := m.planLaunch(sched, app, deployment)
	if err != nil {
		var setup *launchSetupError
		if errors.As(err, &setup) && setup.logLine != "" {
			fmt.Fprintln(logFile, setup.logLine)
		}
		slog.Error("schedule run: plan launch", "schedule", sched.ID, "run", runID, "err", err)
		m.finishRun(sched, runID, "failed", nil, false)
		return
	}
	env, secretEnv, jobTier, rt := plan.env, plan.secretEnv, plan.tier, plan.rt
	if v, ok := m.runSpans.Load(runID); ok {
		// Platform OTEL_* defaults go first so per-app values win under
		// last-occurrence-wins.
		env = append(tracing.WithDeployment(tracing.JobEnvFor(m.traceCfg, app.Slug, sched.Name, runID), deployment.ID, deployment.Version, deployment.ContentDigest), env...)
		carrier := propagation.MapCarrier{}
		propagation.TraceContext{}.Inject(trace.ContextWithSpan(context.Background(), v.(trace.Span)), carrier)
		// TRACEPARENT goes last: it identifies this run, so a static per-app
		// value would be wrong.
		if tp := carrier.Get("traceparent"); tp != "" {
			env = append(env, "TRACEPARENT="+tp)
		}
		// An empty TRACESTATE overrides a static per-app value, which would
		// otherwise pair a foreign vendor state with this run's trace.
		env = append(env, "TRACESTATE="+carrier.Get("tracestate"))
		// Runtimes inject SecretEnv after Env (native.go, docker.go), so a
		// per-app secret named TRACEPARENT or TRACESTATE would shadow the
		// run's values under last-occurrence-wins. Drop them, mirroring
		// dropReservedKeys in process.Manager.Start, which jobs bypass.
		secretEnv = dropEnvKeys(secretEnv, "TRACEPARENT", "TRACESTATE")
	}

	// Build shared mounts.
	mounts, err := m.store.ListSharedDataSources(app.ID)
	if err != nil {
		m.finishRun(sched, runID, "failed", nil, false)
		return
	}
	sharedMounts := make([]process.SharedMount, 0, len(mounts))
	for _, r := range mounts {
		sharedMounts = append(sharedMounts, process.SharedMount{
			SourceSlug:  r.SourceSlug,
			SourceAppID: r.SourceAppID,
			HostPath:    filepath.Join(m.appDataDir, r.SourceSlug),
		})
	}

	// Build app data dir.
	appDataPath := filepath.Join(m.appDataDir, app.Slug)
	if err := os.MkdirAll(appDataPath, 0o750); err != nil {
		m.finishRun(sched, runID, "failed", nil, false)
		return
	}

	bundleDir := deployment.BundleDir

	cmd, setupErr := m.instrumentCommand(bundleDir, plan.cmd, jobTier)
	if setupErr != nil {
		fmt.Fprintln(logFile, setupErr.logLine)
		m.finishRun(sched, runID, "failed", nil, false)
		return
	}

	if schedulePublishesData(sched, trigger) {
		if err := producerTierError(rt, jobTier); err != nil {
			fmt.Fprintln(logFile, err.logLine)
			m.finishRun(sched, runID, "failed", nil, false)
			return
		}
	}

	params := process.StartParams{
		Slug:          app.Slug,
		AppID:         app.ID,
		Dir:           bundleDir,
		Command:       cmd,
		Env:           env,
		SecretEnv:     secretEnv,
		Tier:          jobTier,
		AppDataPath:   appDataPath,
		SharedMounts:  sharedMounts,
		ContentDigest: deployment.ContentDigest,
		AppVersion:    deployment.Version,
		DeploymentID:  deployment.ID,
		// JobRunID namespaces this one-shot run's own cgroup so a capped job never
		// shares a live replica's. The resolved limits below mirror the per-replica
		// ceiling so a heavy refresh job cannot exceed the app's memory/CPU budget.
		JobRunID: runID,
	}
	if inheritor, ok := rt.(process.LifetimeFileInheritor); ok && inheritor.InheritsLifetimeFiles() {
		// Native descendants inherit the same open file description. If the
		// control-plane process is killed, flock therefore remains held until the
		// physical producer tree exits; a successor cannot boot a consumer over a
		// still-writing orphan. Other runtimes use their durable recovery fence.
		params.LifetimeFiles = append(params.LifetimeFiles, executionLifetimeFile)
		if writer != nil {
			params.LifetimeFiles = append(params.LifetimeFiles, writer.files...)
		}
		if candidateConsumerFenceFile != nil {
			params.LifetimeFiles = append(params.LifetimeFiles, candidateConsumerFenceFile)
		}
	}
	if m.resolveResources != nil {
		params.MemoryLimitMB, params.CPUQuotaPercent = m.resolveResources(app)
	}

	// The job shares its activation's result cache, so a refresh job can warm
	// what the app's sessions will read. Its running row already exists, which
	// is what a cache clear checks, so the fence only has to cover creating the
	// directory.
	if cacheRoot, cacheMaxMB := m.procMgr.AppCache(); cacheRoot != "" && rt.HostProvidesAppData() {
		fence := storage.CacheFence(app.Slug)
		fence.RLock()
		path, err := storage.ProvisionCache(cacheRoot, app.Slug, deployment.ID)
		fence.RUnlock()
		if err != nil {
			fmt.Fprintf(logFile, "shinyhub: result cache unavailable, running without it: %v\n", err)
		} else {
			params.AppCachePath, params.AppCacheMaxMB = path, cacheMaxMB
		}
	}

	// Remote tiers do not have host-side app data. Drop the host-only paths
	// so the remote runtime receives only the source slug and can pull data
	// through its own mechanism.
	if !rt.HostProvidesAppData() {
		params.AppDataPath = ""
		for i := range params.SharedMounts {
			params.SharedMounts[i].HostPath = ""
		}
	}

	params.Env, params.SecretEnv = tracing.MergeResourceAttributes(params.Env, params.SecretEnv)
	params.JobSchedule = sched.Name

	// A `uv run` command gets its environment built before it starts, on a
	// runtime whose uv cache outlives a run and when the command keeps uv's
	// cache, so a dependency that cannot be installed fails a run that has
	// started no command and written nothing.
	if rt.HostPreparesDeps() {
		if probe, ok := process.UVRunEnvironmentProbe(params.Command, slices.Concat(process.SanitizedEnv(), params.Env, params.SecretEnv), bundleDir); ok && probe.NotChecked == "" && probe.OfflineCommand != nil {
			command, status := m.buildRunEnvironment(runCtx, rt, params, probe, logFile, runID)
			if command == nil {
				m.finishRun(sched, runID, status, nil, false)
				m.pruneCacheAfterRun(app)
				return
			}
			params.Command = command
		}
	}

	// Run the command.
	info, runErr := rt.RunOnce(runCtx, params, logFile)

	// A non-nil runErr means the runtime could not run the command (e.g. the
	// binary is not on PATH, so the process never started and emitted no output
	// of its own). Persist the error to the run log so `schedule logs --run N`
	// surfaces the cause instead of an empty file.
	if runErr != nil {
		fmt.Fprintf(logFile, "shinyhub: run failed: %v\n", runErr)
	}

	// Determine final status. exit_code is recorded only when the process ran
	// to completion and we observed its own exit code (a clean success, or a
	// non-zero exit). A run that never launched (runErr), was killed (timeout,
	// operator cancel, or service shutdown), or died of its own signal records
	// a NULL exit_code - status carries the reason in those cases.
	status := "succeeded"
	var exitCode *int
	switch {
	case runErr != nil:
		// The runtime could not launch the process; no exit was observed.
		status = "failed"
	case info.Signaled && runCtx.Err() == context.DeadlineExceeded:
		status = "timed_out"
	case info.Signaled && runCtx.Err() == context.Canceled:
		// Killed by an explicit cancel: an operator Cancel ("cancelled") or a
		// service-shutdown Stop ("interrupted").
		status = m.cancelStatus(runID)
	case info.Signaled:
		// Signaled without our context being cancelled - the process died of
		// its own signal (crash / external kill), which is a failure.
		status = "failed"
	case info.Code != 0:
		status = "failed"
		exitCode = intPtr(info.Code)
	default:
		// Exited 0 on its own.
		exitCode = intPtr(info.Code)
	}

	// Only a successful run changes the publication consumers register against.
	if status == "succeeded" && writer != nil {
		if err := writer.awaitStartingConsumers(m.terminalCtx); err != nil {
			if m.terminalCtx.Err() != nil {
				// The row stays running for the next owner to settle, which
				// records an interrupted run instead of a wrong generation.
				slog.Error("schedule run: completion abandoned at shutdown while consumers were starting", "schedule", sched.ID, "run", runID)
				m.endRunSpan(runID, "interrupted", nil, err)
				return
			}
			slog.Error("schedule run: wait for starting consumers", "schedule", sched.ID, "run", runID, "err", err)
			fmt.Fprintf(logFile, "shinyhub: the refreshed data could not be published: %v\n", err)
			status, exitCode = "failed", nil
		}
	}

	m.finishRun(sched, runID, status, exitCode, schedulePublishesData(sched, trigger))
	m.pruneCacheAfterRun(app)
}

// pruneCacheAfterRun releases the result cache namespaces a finished run may
// have been the last user of: a run can pin a deployment the app has since
// moved past.
func (m *Manager) pruneCacheAfterRun(app *db.App) {
	if cacheRoot, _ := m.procMgr.AppCache(); cacheRoot != "" {
		if removed, err := storage.PruneAppCache(cacheRoot, m.store, app.Slug, app.ID); err != nil {
			slog.Warn("result cache: prune after schedule run failed", "slug", app.Slug, "err", err)
		} else if len(removed) > 0 {
			slog.Info("result cache: released namespaces", "slug", app.Slug, "deployment_ids", removed)
		}
	}
}

// buildRunEnvironment builds the uv environment of a run's `uv run` command
// before the command starts: from uv's cache alone first, and through the
// package index only when the cache lacks something, so a run whose
// environment the deploy already built does not depend on the index being
// up. The setup runs as the command would, but with no app data, shared
// mounts, result cache or publication locks: it starts no app code and can
// write no data. It returns the command to start: offline once an offline
// setup has succeeded, since uv can then serve it from the cache, and as
// declared when only the index could build the environment and the cache
// still cannot serve it (uv configuration can keep it from caching). A nil
// command means none may start, and status is the run's final status.
func (m *Manager) buildRunEnvironment(ctx context.Context, rt process.Runtime, params process.StartParams, probe process.UVRunProbe, log io.Writer, runID int64) (command []string, status string) {
	setup := params
	setup.AppDataPath, setup.SharedMounts, setup.LifetimeFiles = "", nil, nil
	setup.AppCachePath, setup.AppCacheMaxMB = "", 0
	setup.EnvironmentOnly = true
	built := func(info process.ExitInfo, err error) bool {
		return err == nil && !info.Signaled && info.Code == 0
	}

	// The offline attempt's output matters only when it is the last one.
	offlineOut := &tailBuffer{limit: producerCheckOutputLimit}
	online := !slices.Equal(probe.OfflineArgv, probe.Argv)
	setup.Command = probe.OfflineArgv
	var offlineLog io.Writer = log
	if online {
		offlineLog = offlineOut
	}
	info, err := rt.RunOnce(ctx, setup, offlineLog)
	if built(info, err) {
		return probe.OfflineCommand, ""
	}
	if online && ctx.Err() == nil {
		fmt.Fprintln(log, "shinyhub: the uv cache does not hold this command's environment; building it through the package index")
		setup.Command = probe.Argv
		if info, err = rt.RunOnce(ctx, setup, log); built(info, err) {
			setup.Command = probe.OfflineArgv
			if info, err = rt.RunOnce(ctx, setup, io.Discard); built(info, err) {
				return probe.OfflineCommand, ""
			}
			if ctx.Err() == nil {
				fmt.Fprintln(log, "shinyhub: the uv cache cannot serve this command's environment offline; running the command as declared")
				return params.Command, ""
			}
		}
	} else if online {
		_, _ = io.WriteString(log, offlineOut.String())
	}
	if err != nil {
		fmt.Fprintf(log, "shinyhub: environment setup failed: %v\n", err)
	}
	fmt.Fprintln(log, "shinyhub: the command's uv environment could not be built, so the command was not started")
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return nil, "timed_out"
	case context.Canceled:
		return nil, m.cancelStatus(runID)
	}
	return nil, "failed"
}

// launchPlan is the part of a schedule run's launch that depends only on the
// schedule, the app and the deployment: what execute and the candidate
// producer environment check resolve the same way, so the check probes the
// environment the run will get.
type launchPlan struct {
	// cmd is the schedule's command as declared, before instrumentation.
	cmd            []string
	env, secretEnv []string
	tier           string
	rt             process.Runtime
}

// launchSetupError is a launch that failed before any process started.
// logLine is what the run log says about it, empty when it says nothing.
type launchSetupError struct {
	logLine string
	err     error
}

func (e *launchSetupError) Error() string {
	if e.logLine != "" {
		return strings.TrimPrefix(e.logLine, "shinyhub: ")
	}
	return e.err.Error()
}

func (e *launchSetupError) Unwrap() error { return e.err }

// planLaunch resolves the run's environment, with secrets decrypted, its
// command and its tier. Decryption fails closed (see appenv.Resolve): running
// the job with a ciphertext or missing secret would silently misbehave
// instead of surfacing a key/rotation problem, and app startup fails closed
// the same way.
func (m *Manager) planLaunch(sched *db.Schedule, app *db.App, deployment *db.Deployment) (*launchPlan, error) {
	envVars, err := m.store.ListAppEnvVars(app.ID)
	if err != nil {
		return nil, &launchSetupError{err: fmt.Errorf("list app env vars: %w", err)}
	}
	env, secretEnv, err := appenv.Resolve(envVars, m.secretsKey)
	if err != nil {
		return nil, &launchSetupError{logLine: fmt.Sprintf("shinyhub: %v", err), err: err}
	}
	env, secretEnv, err = appenv.WithBundle(env, secretEnv, deployment.BundleDir)
	if err != nil {
		return nil, &launchSetupError{logLine: fmt.Sprintf("shinyhub: resolve bundle env: %v", err), err: err}
	}
	var cmd []string
	if err := json.Unmarshal([]byte(sched.CommandJSON), &cmd); err != nil {
		return nil, &launchSetupError{err: fmt.Errorf("parse schedule command: %w", err)}
	}
	// Jobs run on the lowest-indexed placement tier so they execute on the
	// same runtime that serves replica 0 of the app. A single replica is
	// used as the fallback count so ExpandPlacement never errors on apps
	// with no explicit placement.
	assignments, err := process.ExpandPlacement(app.PlacementMap(), m.tierOrder, 1, m.defaultTier)
	if err != nil {
		return nil, &launchSetupError{logLine: fmt.Sprintf("shinyhub: resolve job tier: %v", err), err: err}
	}
	tier := m.defaultTier
	if len(assignments) > 0 {
		tier = assignments[0].Tier
	}
	return &launchPlan{cmd: cmd, env: env, secretEnv: secretEnv, tier: tier, rt: m.procMgr.RuntimeForTier(tier)}, nil
}

// instrumentCommand adds the platform's Python auto-instrumentation to cmd
// when tracing is on (deploy.InstrumentPythonCommand).
func (m *Manager) instrumentCommand(bundleDir string, cmd []string, tier string) ([]string, *launchSetupError) {
	if !m.traceCfg.Enabled {
		return cmd, nil
	}
	out, _, err := deploy.InstrumentPythonCommand(bundleDir, cmd, m.traceCfg.AutoInstrumentApps,
		m.traceCfg.AutoInstrumentExtraPackages, m.procMgr.HostPreparesDepsFor(tier))
	if err != nil {
		return nil, &launchSetupError{logLine: "shinyhub: resolve job instrumentation: invalid manifest", err: err}
	}
	return out, nil
}

// producerTierError refuses a data-producing run on a tier whose processes
// cannot hold the server's publication and consumer-lifetime locks: a
// producer publishes behind locks that only processes inheriting the
// server's descriptors can honour, whatever the app's worker isolation.
func producerTierError(rt process.Runtime, tier string) *launchSetupError {
	if inheritor, ok := rt.(process.LifetimeFileInheritor); ok && inheritor.InheritsLifetimeFiles() {
		return nil
	}
	line := fmt.Sprintf("shinyhub: data-producing schedules need a local native tier whose processes inherit the server's publication and consumer-lifetime locks; tier %q does not", tier)
	return &launchSetupError{logLine: line, err: errors.New(strings.TrimPrefix(line, "shinyhub: "))}
}

func (m *Manager) servingRunStillCurrent(sched *db.Schedule, app *db.App, deployment *db.Deployment, runID int64, trigger string) bool {
	run, err := m.store.GetScheduleRun(runID)
	if err != nil || run.Status != "running" {
		return false
	}
	if pending, err := m.store.HasPendingDeployment(app.ID); err != nil || pending {
		return false
	}
	current, err := m.store.GetServingDeployment(app.ID)
	if err != nil || !sameServingBundle(current, deployment) {
		return false
	}
	declaration, err := m.store.GetSchedule(sched.ID)
	if err != nil || declaration.AppID != app.ID || declaration.Retired || (!declaration.Enabled && trigger != "manual") {
		return false
	}
	_, admittedFingerprint, err := schedulespec.ProducerBundleIdentity(sched.CommandJSON, sched.InputsJSON, deployment.BundleDir)
	if err != nil {
		return false
	}
	_, currentFingerprint, err := schedulespec.ProducerBundleIdentity(declaration.CommandJSON, declaration.InputsJSON, deployment.BundleDir)
	return err == nil && currentFingerprint == admittedFingerprint
}

// A serving-only activation replaces processes without changing their immutable
// bundle. Such a cutover must not invalidate an already admitted producer.
func sameServingBundle(current, admitted *db.Deployment) bool {
	if current == nil || admitted == nil || current.AppID != admitted.AppID {
		return false
	}
	return current.ID == admitted.ID || (current.BundleDir != "" &&
		current.BundleDir == admitted.BundleDir && current.Version == admitted.Version &&
		current.ContentDigest == admitted.ContentDigest)
}

// intPtr returns a pointer to i, used to pass a concrete exit code where a
// nil pointer means "no observed exit" (an interrupted run).
func intPtr(i int) *int { return &i }

// finishRun persists the run's terminal status, which commits its audit event
// in the same transaction, then reports the transition. A nil exitCode is
// recorded as SQL NULL, used for a run that finished without observing a
// process exit (interrupted by a service restart).
func (m *Manager) finishRun(sched *db.Schedule, runID int64, status string, exitCode *int, dataWriteAttempted bool) {
	finishedAt := time.Now().UTC()
	var completion *db.ScheduleRunCompletion
	var err error
	retryDelay := 50 * time.Millisecond
	for {
		completion, err = m.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
			RunID: runID, Status: status, ExitCode: exitCode, FinishedAt: finishedAt,
			DataWriteAttempted: dataWriteAttempted,
		})
		if err == nil {
			break
		}
		// App deletion cascades schedules and runs. A run row can be inserted
		// immediately before the app admission fence closes, then disappear before
		// commitAdmission rejects it. There is no terminal row left to persist and
		// retrying ErrNotFound would hang scheduler shutdown forever.
		if errors.Is(err, db.ErrNotFound) {
			slog.Info("schedule run: terminal target disappeared", "schedule_id", sched.ID, "run_id", runID)
			m.endRunSpan(runID, status, exitCode, err)
			return
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-timer.C:
			if retryDelay < time.Second {
				retryDelay *= 2
				if retryDelay > time.Second {
					retryDelay = time.Second
				}
			}
		case <-m.terminalCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			slog.Error("schedule run: terminal persistence abandoned at shutdown",
				"schedule_id", sched.ID, "run_id", runID, "status", status, "error", err)
			m.endRunSpan(runID, status, exitCode, err)
			return
		}
	}
	// Ended here, not earlier, so the span's end time is the moment the row
	// turned terminal.
	m.endRunSpan(runID, status, exitCode, nil)
	// The store decides whether the failure invalidated the data: a run
	// admitted with on_failure=keep_serving records no unsafe write, and its
	// app keeps serving the earlier publication.
	if completion != nil && completion.UnsafeWrite && m.onUnsafePublication != nil {
		if app, appErr := m.store.GetAppByID(sched.AppID); appErr == nil {
			m.onUnsafePublication(app.ID, app.Slug, status)
		}
	}

	// Only the call that moved the row out of running reports it. A retry
	// whose earlier attempt committed, or a run another writer already
	// terminalized, carries no transition and reports nothing.
	if completion != nil && completion.Transition != nil {
		m.ReportScheduleRunTransitions(*completion.Transition)
	}
}

// ReportScheduleRunTransitions emits the structured log line and the run
// counter for committed run transitions. The audit event is not written here:
// the store commits it together with the transition.
func (m *Manager) ReportScheduleRunTransitions(transitions ...db.ScheduleRunTransition) {
	for _, t := range transitions {
		logScheduleRunFinished(t)
		if m.metrics != nil {
			m.metrics.RecordScheduleRun(t.AppSlug, t.ScheduleName, t.Status)
		}
	}
}

// logScheduleRunFinished writes one schedule_run_finished line per run
// outcome. Outcomes that need an operator (failed, timed_out, interrupted)
// log at Warn so a level filter alone selects them.
func logScheduleRunFinished(t db.ScheduleRunTransition) {
	level := slog.LevelInfo
	switch t.Status {
	case "failed", "timed_out", "interrupted":
		level = slog.LevelWarn
	}
	var exitCode any // nil logs as null: no process exit was observed
	if t.ExitCode != nil {
		exitCode = *t.ExitCode
	}
	slog.Log(context.Background(), level, "schedule_run_finished",
		"app", t.AppSlug,
		"schedule", t.ScheduleName,
		"schedule_id", t.ScheduleID,
		"run_id", t.RunID,
		"status", t.Status,
		"exit_code", exitCode,
		"trigger", t.Trigger,
	)
}
