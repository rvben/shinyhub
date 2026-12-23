package lifecycle_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

// recordingRuntime is a process.Runtime that records Start invocations and
// returns a configurable endpoint without actually executing a process.
type recordingRuntime struct {
	mu      sync.Mutex
	started []process.StartParams
	// endpointURL is the URL returned by Start. Defaults to "http://127.0.0.1:9000".
	endpointURL  string
	startErr     error
	suspendFreed bool
	suspendCalls int
	resumeCalls  int
	waitCh       chan struct{}
	// signalErr, when set, is returned by Signal so a stop cannot be delivered.
	signalErr error
	signals   []syscall.Signal
	// onStart, when set, runs after each Start is recorded with the 1-based
	// call number; a non-nil return fails that Start.
	onStart func(call int) error
	// exitOnSignal models workers that keep running until they are signalled:
	// each Start gets its own PID, and Wait for that PID returns only after a
	// Signal reaches it (or the test ends).
	exitOnSignal bool
	exits        map[int]chan struct{}
}

// closeExits releases every worker still waiting in exitOnSignal mode, so
// the manager's monitor goroutines end with the test.
func (r *recordingRuntime) closeExits() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for pid, ch := range r.exits {
		close(ch)
		delete(r.exits, pid)
	}
}

func (r *recordingRuntime) Start(_ context.Context, p process.StartParams, _ io.Writer) (process.ReplicaEndpoint, error) {
	r.mu.Lock()
	r.started = append(r.started, p)
	call, onStart := len(r.started), r.onStart
	r.mu.Unlock()
	if onStart != nil {
		if err := onStart(call); err != nil {
			return process.ReplicaEndpoint{}, err
		}
	}
	if r.startErr != nil {
		return process.ReplicaEndpoint{}, r.startErr
	}
	url := r.endpointURL
	if url == "" {
		url = "http://127.0.0.1:9000"
	}
	pid := 12345
	if r.exitOnSignal {
		pid += call
		r.mu.Lock()
		if r.exits == nil {
			r.exits = map[int]chan struct{}{}
		}
		r.exits[pid] = make(chan struct{})
		r.mu.Unlock()
	}
	return process.ReplicaEndpoint{
		URL:      url,
		Provider: "native",
		WorkerID: "test-worker",
		Handle:   process.RunHandle{PID: pid},
	}, nil
}

func (r *recordingRuntime) Signal(h process.RunHandle, sig syscall.Signal) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signals = append(r.signals, sig)
	if r.signalErr == nil {
		if ch, ok := r.exits[h.PID]; ok {
			close(ch)
			delete(r.exits, h.PID)
		}
	}
	return r.signalErr
}
func (r *recordingRuntime) Wait(ctx context.Context, h process.RunHandle) error {
	if r.exitOnSignal {
		r.mu.Lock()
		ch, ok := r.exits[h.PID]
		r.mu.Unlock()
		if !ok {
			return nil
		}
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if r.waitCh == nil {
		return nil
	}
	select {
	case <-r.waitCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (r *recordingRuntime) Stats(_ context.Context, _ process.RunHandle) (*float64, uint64, error) {
	return nil, 0, nil
}
func (r *recordingRuntime) RunOnce(_ context.Context, _ process.StartParams, _ io.Writer) (process.ExitInfo, error) {
	return process.ExitInfo{}, nil
}
func (r *recordingRuntime) HostPreparesDeps() bool    { return false }
func (r *recordingRuntime) AppBindHost() string       { return "127.0.0.1" }
func (r *recordingRuntime) HostProvidesAppData() bool { return true }
func (r *recordingRuntime) Suspend(_ context.Context, _ process.RunHandle) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suspendCalls++
	return r.suspendFreed, nil
}
func (r *recordingRuntime) Resume(_ context.Context, h process.RunHandle) (process.ReplicaEndpoint, error) {
	r.mu.Lock()
	r.resumeCalls++
	url := r.endpointURL
	r.mu.Unlock()
	if url == "" {
		url = "http://127.0.0.1:9000"
	}
	return process.ReplicaEndpoint{URL: url, Provider: "native", WorkerID: "test-worker", Handle: h}, nil
}

// mustCreateElasticApp creates a test app in elastic per_session mode.
func mustCreateElasticApp(t *testing.T, store *db.Store, slug string) *db.App {
	t.Helper()
	app := mustCreateApp(t, store, slug)
	_, err := store.DB().Exec(
		`UPDATE apps SET status='running', worker_isolation='per_session', worker_max_workers=5 WHERE slug=?`, slug)
	if err != nil {
		t.Fatalf("set elastic mode: %v", err)
	}
	app, err = store.GetAppBySlug(slug)
	if err != nil {
		t.Fatalf("reload app: %v", err)
	}
	return app
}

// mustCreateDeploymentInDir creates a deployment row pointing at bundleDir.
func mustCreateDeploymentInDir(t *testing.T, store *db.Store, appID int64, bundleDir string) *db.Deployment {
	t.Helper()
	dep, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID:     appID,
		Version:   "v0.0.1",
		BundleDir: bundleDir,
		Status:    db.DeploymentSucceeded,
	})
	if err != nil {
		t.Fatalf("create deployment: %v", err)
	}
	return dep
}

// mustMinimalBundle creates a temp dir with a minimal app.py so ResolveLaunch
// can detect the app type and build a command.
func mustMinimalBundle(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("# stub\n"), 0o644); err != nil {
		t.Fatalf("write app.py: %v", err)
	}
	return dir
}

// noopHealthCheck is a HealthCheck that always succeeds immediately.
func noopHealthCheck(_ string, _ time.Duration, _ http.RoundTripper) error { return nil }

// TestSpawnElasticWorker_BootsWithCorrectSlotID verifies that Spawn calls
// Manager.Start with StartParams.Index == slotID and applies the per-app
// resource limits, then registers the worker with the proxy.
func TestSpawnElasticWorker_BootsWithCorrectSlotID(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "app1")
	bundleDir := mustMinimalBundle(t)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)

	prx := proxy.New()
	prx.SetPoolAppID("app1", app.ID)
	prx.SetPoolMode("app1", config.IsolationPerSession, 1, 5)

	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store,
		Manager:             mgr,
		Proxy:               prx,
		RuntimeCfg:          config.RuntimeConfig{},
		HealthCheck:         noopHealthCheck,
	}

	const slotID = 7
	reserveDirectSpawn(t, prx, "app1", slotID)
	spawner.Spawn("app1", slotID)

	// Verify Manager.Start was called with the right Index.
	rt.mu.Lock()
	defer rt.mu.Unlock()

	if len(rt.started) != 1 {
		t.Fatalf("expected 1 Start call, got %d", len(rt.started))
	}
	if got := rt.started[0].Index; got != slotID {
		t.Errorf("StartParams.Index = %d, want %d", got, slotID)
	}

	// Verify proxy has a running worker at slotID.
	if prx.ElasticWorkerCount("app1") == 0 {
		t.Error("proxy pool should have a registered worker after Spawn")
	}
}

func TestSpawnElasticWorker_HoldsAppOperationThroughRegistration(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "leased-spawn")
	bundleDir := mustMinimalBundle(t)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)
	prx := proxy.New()
	prx.SetPoolAppID("leased-spawn", app.ID)
	prx.SetPoolMode("leased-spawn", config.IsolationPerSession, 1, 5)
	var appOperation sync.Mutex
	healthEntered := make(chan struct{})
	releaseHealth := make(chan struct{})
	spawner := &lifecycle.ElasticSpawner{
		CanMutate: lifecycle.AlwaysOwner,
		Store:     store, Manager: mgr, Proxy: prx, RuntimeCfg: config.RuntimeConfig{},
		AcquireAppOperation: func(slug string) (func(), error) {
			if slug != "leased-spawn" {
				t.Errorf("operation slug=%q", slug)
			}
			appOperation.Lock()
			return appOperation.Unlock, nil
		},
		HealthCheck: func(_ string, _ time.Duration, _ http.RoundTripper) error {
			close(healthEntered)
			<-releaseHealth
			return nil
		},
	}
	done := make(chan struct{})
	go func() {
		reserveDirectSpawn(t, prx, "leased-spawn", 3)
		spawner.Spawn("leased-spawn", 3)
		close(done)
	}()
	select {
	case <-healthEntered:
	case <-time.After(time.Second):
		t.Fatal("spawn did not reach health check")
	}

	competingOperation := make(chan struct{})
	go func() {
		appOperation.Lock()
		close(competingOperation)
		appOperation.Unlock()
	}()
	select {
	case <-competingOperation:
		t.Fatal("deploy operation acquired while elastic spawn was not yet registered")
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseHealth)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("spawn did not complete")
	}
	select {
	case <-competingOperation:
	case <-time.After(time.Second):
		t.Fatal("app operation lease was not released after registration")
	}
	if prx.ElasticWorkerCount("leased-spawn") != 1 {
		t.Fatal("worker was not registered before app operation lease released")
	}
}

func TestSpawnElasticWorker_RefusesPendingCompatibilityBarrier(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "quarantined-spawn")
	bundleDir := mustMinimalBundle(t)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)
	pending, err := store.BeginDeployment(app.ID, "v0.0.2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeploymentProducerBarrierEntered(pending.ID); err != nil {
		t.Fatal(err)
	}

	rt := &recordingRuntime{}
	prx := proxy.New()
	prx.SetPoolMode("quarantined-spawn", config.IsolationPerSession, 1, 5)
	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store, Manager: process.NewManager(t.TempDir(), rt), Proxy: prx,
		RuntimeCfg: config.RuntimeConfig{}, HealthCheck: noopHealthCheck,
	}
	reserveDirectSpawn(t, prx, "quarantined-spawn", 2)
	spawner.Spawn("quarantined-spawn", 2)
	rt.mu.Lock()
	starts := len(rt.started)
	rt.mu.Unlock()
	if starts != 0 {
		t.Fatalf("elastic spawn started %d consumers behind pending compatibility barrier", starts)
	}
}

func TestElasticWarmSpare_FreezesThenResumesOnDemand(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "warmapp")
	bundleDir := mustMinimalBundle(t)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)

	rt := &recordingRuntime{suspendFreed: true, waitCh: make(chan struct{})}
	t.Cleanup(func() { close(rt.waitCh) })
	mgr := process.NewManager(t.TempDir(), rt)
	prx := proxy.New()
	prx.SetPoolAppID("warmapp", app.ID)
	prx.SetPoolMode("warmapp", config.IsolationPerSession, 1, 3)
	prx.SetPoolWarmSpares("warmapp", 1)
	prx.SetSpawnFunc(func(string, int) {})
	prx.ReconcileElasticWarmSpares("warmapp")

	var appOperation sync.Mutex
	spawner := &lifecycle.ElasticSpawner{
		CanMutate: lifecycle.AlwaysOwner,
		Store:     store, Manager: mgr, Proxy: prx,
		RuntimeCfg: config.RuntimeConfig{Mode: "native"}, HealthCheck: noopHealthCheck,
		AcquireAppOperation: func(string) (func(), error) {
			appOperation.Lock()
			return appOperation.Unlock, nil
		},
	}
	reserveDirectSpawn(t, prx, "warmapp", 0)
	spawner.Spawn("warmapp", 0)
	snap, _ := prx.ElasticWorkersSnapshot("warmapp")
	if len(snap.Workers) != 1 || snap.Workers[0].Status != "suspended" || !snap.Workers[0].WarmSpare {
		t.Fatalf("warm worker snapshot = %+v, want suspended spare", snap)
	}
	if info, ok := mgr.GetReplica("warmapp", 0); !ok || info.Status != process.StatusSuspended {
		t.Fatalf("manager worker = %+v ok=%v, want suspended", info, ok)
	}

	resumeStarted := make(chan struct{})
	resumeDone := make(chan struct{})
	prx.SetResumeFunc(func(slug string, slotID int) {
		close(resumeStarted)
		spawner.Resume(slug, slotID)
		close(resumeDone)
	})
	rec := httptest.NewRecorder()
	requestDone := make(chan struct{})
	appOperation.Lock() // model a deploy/rollback owning the app lifecycle
	go func() {
		prx.ServeHTTP(rec, httptest.NewRequest("GET", "/app/warmapp/", nil))
		close(requestDone)
	}()
	select {
	case <-resumeStarted:
	case <-time.After(time.Second):
		t.Fatal("warm spare resume callback was not dispatched")
	}
	rt.mu.Lock()
	resumeCallsWhileDeploying := rt.resumeCalls
	rt.mu.Unlock()
	if resumeCallsWhileDeploying != 0 {
		t.Fatal("warm spare resumed while deploy owned the app operation")
	}
	appOperation.Unlock()
	select {
	case <-resumeDone:
	case <-time.After(time.Second):
		t.Fatal("warm spare did not resume")
	}
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("request did not complete after warm spare resume")
	}
	snap, _ = prx.ElasticWorkersSnapshot("warmapp")
	var consumed *proxy.ElasticWorkerStatus
	for i := range snap.Workers {
		if snap.Workers[i].SlotID == 0 {
			consumed = &snap.Workers[i]
		}
	}
	if consumed == nil || consumed.Status != "running" || consumed.WarmSpare {
		t.Fatalf("worker snapshot = %+v, want slot 0 running non-spare", snap.Workers)
	}
	rt.mu.Lock()
	suspendCalls, resumeCalls := rt.suspendCalls, rt.resumeCalls
	rt.mu.Unlock()
	if suspendCalls != 1 || resumeCalls != 1 {
		t.Fatalf("snapshot calls suspend/resume = %d/%d, want 1/1", suspendCalls, resumeCalls)
	}
}

// A frozen spare of the serving deployment is resumed during a data refresh
// that keeps the previous publication intact, and during no other.
func TestElasticWarmSpare_ResumesDuringKeepServingRefresh(t *testing.T) {
	for policy, want := range map[string]bool{schedulespec.OnFailureKeepServing: true, schedulespec.OnFailureQuarantine: false} {
		t.Run(policy, func(t *testing.T) {
			const slug = "warm-refresh"
			store := mustOpenStore(t)
			app := mustCreateElasticApp(t, store, slug)
			dep, err := store.BeginDeployment(app.ID, "v0.0.1", mustMinimalBundle(t))
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetDeploymentDigest(dep.ID, "sha256:v1"); err != nil {
				t.Fatal(err)
			}
			if err := store.PromoteDeployment(dep.ID); err != nil {
				t.Fatal(err)
			}
			backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			t.Cleanup(backend.Close)
			rt := &recordingRuntime{suspendFreed: true, exitOnSignal: true, endpointURL: backend.URL}
			t.Cleanup(rt.closeExits)
			mgr := process.NewManager(t.TempDir(), rt)
			prx := proxy.New()
			prx.SetPoolAppID(slug, app.ID)
			prx.SetPoolMode(slug, config.IsolationPerSession, 1, 3)
			prx.SetPoolWarmSpares(slug, 1)
			prx.SetSpawnFunc(func(string, int) {})
			prx.ReconcileElasticWarmSpares(slug)
			spawner := &lifecycle.ElasticSpawner{
				CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence,
				Store: store, Manager: mgr, Proxy: prx,
				RuntimeCfg: config.RuntimeConfig{Mode: "native"}, HealthCheck: noopHealthCheck,
			}
			reserveDirectSpawn(t, prx, slug, 0)
			spawner.Spawn(slug, 0)
			if snap, _ := prx.ElasticWorkersSnapshot(slug); len(snap.Workers) != 1 || snap.Workers[0].Status != "suspended" {
				t.Fatalf("workers = %+v, want one suspended spare", snap.Workers)
			}

			// The recording runtime cannot start workers of an app with a producer
			// schedule, so the schedule arrives once the spare is frozen.
			schedule, err := store.CreateSchedule(db.CreateScheduleParams{
				AppID: app.ID, Name: "refresh", CronExpr: "0 5 * * *", CommandJSON: `["producer"]`, Enabled: true,
				TimeoutSeconds: 60, OverlapPolicy: "concurrent", MissedPolicy: "skip",
				DeployTrigger: schedulespec.DeployTriggerFirstDeploy, OnSuccess: "none", OnFailure: policy, RollFallback: "defer",
			})
			if err != nil {
				t.Fatal(err)
			}
			canonical, fingerprint, err := schedulespec.ProducerIdentity(`["producer"]`)
			if err != nil {
				t.Fatal(err)
			}
			refresh := func() int64 {
				t.Helper()
				id, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
					ScheduleID: schedule, DeploymentID: &dep.ID, Status: "running", Trigger: "schedule", StartedAt: time.Now(),
					AppVersion: dep.Version, ContentDigest: "sha256:v1", OnFailure: policy,
					ProducerFingerprint: fingerprint, ProducerCommandJSON: canonical, PublishesData: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			exitCode := 0
			if _, err := store.CompleteScheduleRun(db.CompleteScheduleRunParams{
				RunID: refresh(), Status: "succeeded", ExitCode: &exitCode, FinishedAt: time.Now(), DataWriteAttempted: true,
			}); err != nil {
				t.Fatal(err)
			}

			refresh()
			resumed := make(chan struct{})
			prx.SetResumeFunc(func(slug string, slotID int) {
				defer close(resumed)
				spawner.Resume(slug, slotID)
			})
			ctx, leave := context.WithCancel(t.Context())
			served := make(chan struct{})
			go func() {
				defer close(served)
				prx.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/app/"+slug+"/", nil))
			}()
			defer func() { leave(); <-served }()
			select {
			case <-resumed:
			case <-time.After(15 * time.Second):
				t.Fatal("the visit did not finish resuming the spare")
			}
			if got := mgr.HasRunning(slug); got != want {
				t.Errorf("spare runs during the refresh = %v, want %v", got, want)
			}
		})
	}
}

func TestElasticWarmSpare_ProvisionFailureRetriesWithoutDemand(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	prx.SetPoolMode("missing", config.IsolationPerSession, 1, 2)
	prx.SetPoolWarmSpares("missing", 1)
	first := make(chan int, 1)
	prx.SetSpawnFunc(func(_ string, slotID int) { first <- slotID })
	prx.ReconcileElasticWarmSpares("missing")
	slotID := <-first

	retried := make(chan int, 1)
	prx.SetSpawnFunc(func(_ string, replacement int) { retried <- replacement })
	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store, Proxy: prx,
		WarmRetryDelay: func(int) time.Duration { return 10 * time.Millisecond },
	}
	// The missing app makes Spawn fail before it needs a process manager. The
	// failed reservation was a warm spare, so the controller must replenish it
	// on its own rather than waiting for a browser request.
	reserveDirectSpawn(t, prx, "missing", slotID)
	spawner.Spawn("missing", slotID)

	select {
	case replacement := <-retried:
		if replacement == slotID {
			t.Fatalf("replacement reused slot %d; slot IDs must remain monotonic", slotID)
		}
	case <-time.After(time.Second):
		t.Fatal("warm-spare provisioning failure was not retried")
	}
}

func TestElasticWarmSpare_RetryCannotCrossPoolGeneration(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	prx.SetPoolMode("missing", config.IsolationPerSession, 1, 2)
	prx.SetPoolWarmSpares("missing", 1)
	first := make(chan int, 1)
	prx.SetSpawnFunc(func(_ string, slotID int) { first <- slotID })
	prx.ReconcileElasticWarmSpares("missing")
	slotID := <-first

	unexpected := make(chan int, 1)
	prx.SetSpawnFunc(func(_ string, replacement int) { unexpected <- replacement })
	replaced := make(chan struct{})
	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store, Proxy: prx,
		// A deploy/stop invalidates the pool while the retry is pending. Reusing
		// the slug for a fresh pool must not let stale delayed work provision into
		// that new generation while its bundle may still be preparing. The delay
		// is asked for once the retry belongs to the old pool and before its timer
		// starts, so replacing the pool here always precedes the retry.
		WarmRetryDelay: func(int) time.Duration {
			prx.Deregister("missing")
			prx.SetPoolMode("missing", config.IsolationPerSession, 1, 2)
			prx.SetPoolWarmSpares("missing", 1)
			close(replaced)
			return time.Millisecond
		},
	}
	reserveDirectSpawn(t, prx, "missing", slotID)
	spawner.Spawn("missing", slotID)
	select {
	case <-replaced:
	default:
		t.Fatal("the failed warm spare scheduled no retry")
	}

	select {
	case replacement := <-unexpected:
		t.Fatalf("stale retry provisioned slot %d in a new pool generation", replacement)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestSpawnElasticWorker_AppliesResourceLimits verifies that Spawn threads the
// per-app memory and CPU limits through to StartParams.
func TestSpawnElasticWorker_AppliesResourceLimits(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "limapp")

	// Set per-app limits via direct DB update.
	mem, cpu := 512, 200
	_, err := store.DB().Exec(
		`UPDATE apps SET memory_limit_mb=?, cpu_quota_percent=? WHERE slug='limapp'`, mem, cpu)
	if err != nil {
		t.Fatal(err)
	}

	bundleDir := mustMinimalBundle(t)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)

	prx := proxy.New()
	prx.SetPoolAppID("limapp", app.ID)
	prx.SetPoolMode("limapp", config.IsolationPerSession, 1, 5)

	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store,
		Manager:             mgr,
		Proxy:               prx,
		RuntimeCfg:          config.RuntimeConfig{},
		HealthCheck:         noopHealthCheck,
	}

	reserveDirectSpawn(t, prx, "limapp", 3)

	spawner.Spawn("limapp", 3)

	rt.mu.Lock()
	defer rt.mu.Unlock()

	if len(rt.started) != 1 {
		t.Fatalf("expected 1 Start call, got %d", len(rt.started))
	}
	if got := rt.started[0].MemoryLimitMB; got != mem {
		t.Errorf("MemoryLimitMB = %d, want %d", got, mem)
	}
	if got := rt.started[0].CPUQuotaPercent; got != cpu {
		t.Errorf("CPUQuotaPercent = %d, want %d", got, cpu)
	}
}

// TestSpawnElasticWorker_MaxSessionLifetimeBackstop verifies that when
// worker_max_session_lifetime_secs > 0, a timer fires and calls Terminate
// after the configured duration.
func TestSpawnElasticWorker_MaxSessionLifetimeBackstop(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "lifeapp")

	// Set a very short lifetime so the test completes quickly.
	_, err := store.DB().Exec(
		`UPDATE apps SET worker_max_session_lifetime_secs=1 WHERE slug='lifeapp'`)
	if err != nil {
		t.Fatal(err)
	}

	bundleDir := mustMinimalBundle(t)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)

	prx := proxy.New()
	prx.SetPoolAppID("lifeapp", app.ID)
	prx.SetPoolMode("lifeapp", config.IsolationPerSession, 1, 5)

	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store,
		Manager:             mgr,
		Proxy:               prx,
		RuntimeCfg:          config.RuntimeConfig{},
		HealthCheck:         noopHealthCheck,
	}

	reserveDirectSpawn(t, prx, "lifeapp", 0)

	spawner.Spawn("lifeapp", 0)

	// Confirm worker is registered.
	if prx.ElasticWorkerCount("lifeapp") == 0 {
		t.Fatal("worker should be in the elastic pool after Spawn")
	}

	// Wait for the lifetime backstop to fire and terminate the worker.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if prx.ElasticWorkerCount("lifeapp") == 0 {
			return // worker was terminated as expected
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("worker was not terminated after max session lifetime elapsed")
}

// TestTerminateElasticWorker_CancelsLifetimeTimer verifies that calling
// Terminate before the max_session_lifetime backstop fires cancels the timer
// so it does not trigger a second Terminate call after the early one.
func TestTerminateElasticWorker_CancelsLifetimeTimer(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "cancelapp")

	// 1 s lifetime so the backstop fires quickly if not cancelled.
	_, err := store.DB().Exec(
		`UPDATE apps SET worker_max_session_lifetime_secs=1 WHERE slug='cancelapp'`)
	if err != nil {
		t.Fatal(err)
	}

	bundleDir := mustMinimalBundle(t)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)

	prx := proxy.New()
	prx.SetPoolAppID("cancelapp", app.ID)
	prx.SetPoolMode("cancelapp", config.IsolationPerSession, 1, 5)

	var terminateCalls int64
	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store,
		Manager:             mgr,
		Proxy:               prx,
		RuntimeCfg:          config.RuntimeConfig{},
		HealthCheck:         noopHealthCheck,
		TerminateHook: func(_ string, _ int) {
			atomic.AddInt64(&terminateCalls, 1)
		},
	}

	reserveDirectSpawn(t, prx, "cancelapp", 0)

	spawner.Spawn("cancelapp", 0)
	if prx.ElasticWorkerCount("cancelapp") == 0 {
		t.Fatal("worker should be registered in the elastic pool after Spawn")
	}

	// Terminate well before the 1 s backstop fires.
	spawner.Terminate("cancelapp", 0)

	// Wait past the 1 s lifetime. If the timer was not cancelled it would fire
	// and invoke Terminate a second time.
	time.Sleep(1500 * time.Millisecond)

	if n := atomic.LoadInt64(&terminateCalls); n != 1 {
		t.Errorf("Terminate called %d time(s), want 1 (backstop timer must be cancelled on early Terminate)", n)
	}
}

// TestTerminateElasticWorker_StopsReplicaAndDeregisters verifies that
// Terminate stops the Manager's entry and removes the worker from the proxy.
func TestTerminateElasticWorker_StopsReplicaAndDeregisters(t *testing.T) {
	store := mustOpenStore(t)
	_ = mustCreateElasticApp(t, store, "termapp")

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)

	// Adopt a fake process into the Manager (simulates an elastic worker that
	// was spawned during a previous call).
	mgr.Adopt("termapp", process.ProcessInfo{
		Slug:         "termapp",
		DeploymentID: 1,
		Index:        2,
		Status:       process.StatusRunning,
	}, process.RunHandle{PID: 99999})

	prx := proxy.New()
	prx.SetPoolMode("termapp", config.IsolationPerSession, 1, 5)
	// Register a running worker so there is something to deregister.
	if err := prx.RegisterElasticWorker("termapp", 2, "http://127.0.0.1:9001", nil, 1); err != nil {
		t.Fatalf("RegisterElasticWorker: %v", err)
	}

	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store,
		Manager:             mgr,
		Proxy:               prx,
		RuntimeCfg:          config.RuntimeConfig{},
	}
	spawner.Terminate("termapp", 2)

	// Verify worker is removed from the proxy.
	if prx.ElasticWorkerCount("termapp") != 0 {
		t.Error("elastic worker map should be empty after Terminate")
	}

	// Verify the Manager no longer has the replica.
	if _, ok := mgr.GetReplica("termapp", 2); ok {
		t.Error("Manager should not have the replica after Terminate")
	}
}

// TestTerminateElasticWorker_Idempotent verifies that calling Terminate twice
// on the same slotID does not panic or error.
func TestTerminateElasticWorker_Idempotent(t *testing.T) {
	store := mustOpenStore(t)
	_ = mustCreateElasticApp(t, store, "idemapp")

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)

	prx := proxy.New()
	prx.SetPoolMode("idemapp", config.IsolationPerSession, 1, 5)

	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store,
		Manager:             mgr,
		Proxy:               prx,
		RuntimeCfg:          config.RuntimeConfig{},
	}

	// Terminate a slot that was never spawned - must be a no-op, not a panic.
	spawner.Terminate("idemapp", 99)
	spawner.Terminate("idemapp", 99)
}

// TestReapElasticOrphans_StopsAdoptedElasticProcess verifies that
// ReapElasticOrphans stops a process in the Manager that belongs to an
// elastic-mode app (a process that was wrongly adopted during RecoverProcesses
// or survived from a previous crash).
func TestReapElasticOrphans_StopsAdoptedElasticProcess(t *testing.T) {
	store := mustOpenStore(t)
	_ = mustCreateElasticApp(t, store, "orphanapp")
	// Add a non-elastic app to confirm it is not touched.
	_ = mustCreateApp(t, store, "normalapp")

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)

	// Simulate an orphaned elastic worker in the Manager.
	mgr.Adopt("orphanapp", process.ProcessInfo{
		Slug:   "orphanapp",
		Index:  0,
		Status: process.StatusRunning,
	}, process.RunHandle{PID: 77777})
	// Add a normal app replica - must NOT be reaped.
	mgr.Adopt("normalapp", process.ProcessInfo{
		Slug:   "normalapp",
		Index:  0,
		Status: process.StatusRunning,
	}, process.RunHandle{PID: 88888})

	lifecycle.ReapElasticOrphans(store, mgr)

	// Elastic orphan should be gone.
	if _, ok := mgr.GetReplica("orphanapp", 0); ok {
		t.Error("elastic orphan should have been reaped; still present in Manager")
	}
	// Normal app replica must be untouched.
	if _, ok := mgr.GetReplica("normalapp", 0); !ok {
		t.Error("non-elastic replica was incorrectly reaped")
	}
}

// TestRecoverProcesses_ElasticAppSetsUpPoolAndStaysRunning verifies that
// RecoverProcesses for a running elastic-mode app (with no replica rows)
// initializes the elastic pool in the proxy and keeps the app status as
// "running", not "stopped".
func TestRecoverProcesses_ElasticAppSetsUpPoolAndStaysRunning(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "elasticpool")

	// Mark the app as running (as it would be after a deploy).
	_, err := store.DB().Exec(`UPDATE apps SET status='running' WHERE slug='elasticpool'`)
	if err != nil {
		t.Fatal(err)
	}

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)
	prx := proxy.New()

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	// App must still be "running" - an empty elastic pool is a valid running state.
	got, err := store.GetAppBySlug("elasticpool")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "running" {
		t.Errorf("elastic app status = %q after recovery, want \"running\"", got.Status)
	}

	_ = app // used for setup
}

// TestRecoverProcesses_FleetDefaultElastic_SetsUpPoolAndStaysRunning verifies
// the bug: an app with an empty per-app WorkerIsolation that inherits an
// elastic fleet default ("per_session") must NOT fall through to the replica-
// adoption loop. Without the fix, isElasticIsolation("") returns false, the
// replica loop runs, finds no rows, and marks the app stopped. With the fix,
// the resolved mode ("per_session") fires the elastic branch, the proxy pool
// is configured, and the app stays "running".
func TestRecoverProcesses_FleetDefaultElastic_SetsUpPoolAndStaysRunning(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "inheritpool")

	// Set worker_isolation to '' (empty = inherit fleet default). The column
	// default is 'multiplex', so we must set it explicitly to simulate an app
	// that defers to the fleet DefaultWorkerIsolation.
	_, err := store.DB().Exec(`UPDATE apps SET status='running', worker_max_workers=5, worker_isolation='' WHERE slug='inheritpool'`)
	if err != nil {
		t.Fatal(err)
	}

	rt := &recordingRuntime{}
	mgr := process.NewManager(t.TempDir(), rt)
	prx := proxy.New()

	// Pass "per_session" as the fleet default; the per-app field is empty.
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "per_session", nil, mustPrepareRecovery(t, store))

	// App must still be "running": the elastic pool is ready, no replicas needed.
	got, err := store.GetAppBySlug("inheritpool")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "running" {
		t.Errorf("fleet-default-elastic app status = %q after recovery, want \"running\"", got.Status)
	}

	_ = app // used for setup
}

// hostDepsRuntime is recordingRuntime with host-side dependency preparation
// enabled, matching the native runtime. The elastic environment guard only
// applies where the host owns the environment, so a test using the default
// recordingRuntime (HostPreparesDeps false) would pass no matter what the guard
// does.
type hostDepsRuntime struct{ recordingRuntime }

func (r *hostDepsRuntime) HostPreparesDeps() bool { return true }

// mustProjectBundle writes a bundle in uv PROJECT mode, whose launch is
// `uv run --frozen --no-sync` and therefore depends on a prebuilt .venv.
func mustProjectBundle(t *testing.T, withVenv bool) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"app.py":         "# stub\n",
		"pyproject.toml": "[project]\nname = \"x\"\nversion = \"0\"\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if withVenv {
		bin := filepath.Join(dir, ".venv", "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatalf("mkdir venv: %v", err)
		}
		if err := os.WriteFile(filepath.Join(bin, "python"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write interpreter: %v", err)
		}
	}
	return dir
}

// TestSpawnElasticWorker_RefusesWhenEnvironmentIsMissing: an elastic worker
// launches with `uv run --frozen --no-sync`, which does no dependency work, so
// it needs the environment the deploy built. Workers spawn on demand long after
// that deploy, and a host reboot with an ephemeral apps dir (or a cache wipe)
// removes it in between. Starting anyway burns the request and reports a
// readiness timeout, which reads as a slow app rather than a missing venv.
func TestSpawnElasticWorker_RefusesWhenEnvironmentIsMissing(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "noenv")
	_ = mustCreateDeploymentInDir(t, store, app.ID, mustProjectBundle(t, false))

	rt := &hostDepsRuntime{}
	prx := proxy.New()
	prx.SetPoolAppID("noenv", app.ID)
	prx.SetPoolMode("noenv", config.IsolationPerSession, 1, 5)

	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store, Manager: process.NewManager(t.TempDir(), rt),
		Proxy: prx, RuntimeCfg: config.RuntimeConfig{}, HealthCheck: noopHealthCheck,
	}
	reserveDirectSpawn(t, prx, "noenv", 3)
	spawner.Spawn("noenv", 3)

	rt.mu.Lock()
	started := len(rt.started)
	rt.mu.Unlock()
	if started != 0 {
		t.Errorf("started %d worker(s) against a missing environment; want 0", started)
	}
	if prx.ElasticWorkerCount("noenv") != 0 {
		t.Error("a worker that cannot run must not be registered with the proxy")
	}
}

// TestSpawnElasticWorker_StartsWhenEnvironmentIsPresent is the control: the
// guard must not block a normal spawn.
func TestSpawnElasticWorker_StartsWhenEnvironmentIsPresent(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "hasenv")
	_ = mustCreateDeploymentInDir(t, store, app.ID, mustProjectBundle(t, true))

	rt := &hostDepsRuntime{}
	prx := proxy.New()
	prx.SetPoolAppID("hasenv", app.ID)
	prx.SetPoolMode("hasenv", config.IsolationPerSession, 1, 5)

	spawner := &lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               store, Manager: process.NewManager(t.TempDir(), rt),
		Proxy: prx, RuntimeCfg: config.RuntimeConfig{}, HealthCheck: noopHealthCheck,
	}
	reserveDirectSpawn(t, prx, "hasenv", 4)
	spawner.Spawn("hasenv", 4)

	rt.mu.Lock()
	started := len(rt.started)
	rt.mu.Unlock()
	if started != 1 {
		t.Errorf("started %d worker(s) with a present environment; want 1", started)
	}
}

// elasticTracingFixture wires a per_session app whose latest deployment is the
// given bundle, a recording runtime and a proxy pool for it.
type elasticTracingFixture struct {
	store *db.Store
	rt    *recordingRuntime
	mgr   *process.Manager
	prx   *proxy.Proxy
}

func newElasticTracingFixture(t *testing.T, slug, bundleDir string, rt *recordingRuntime) *elasticTracingFixture {
	t.Helper()
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, slug)
	_ = mustCreateDeploymentInDir(t, store, app.ID, bundleDir)
	prx := proxy.New()
	prx.SetPoolAppID(slug, app.ID)
	prx.SetPoolMode(slug, config.IsolationPerSession, 1, 5)
	return &elasticTracingFixture{store: store, rt: rt, mgr: process.NewManager(t.TempDir(), rt), prx: prx}
}

// reserveWarmSlot creates a real proxy reservation (a booting warm-spare slot)
// and returns its slot ID, so tests can observe the reservation being held and
// released through Proxy.ElasticWorkerCount.
func (f *elasticTracingFixture) reserveWarmSlot(t *testing.T, slug string) int {
	t.Helper()
	f.prx.SetPoolWarmSpares(slug, 1)
	reserved := make(chan int, 1)
	f.prx.SetSpawnFunc(func(_ string, slotID int) { reserved <- slotID })
	f.prx.ReconcileElasticWarmSpares(slug)
	select {
	case slotID := <-reserved:
		// A later reconcile must not reserve behind the test's back.
		f.prx.SetSpawnFunc(func(string, int) {})
		return slotID
	case <-time.After(time.Second):
		t.Fatal("warm-spare reservation was not dispatched")
		return -1
	}
}

func (f *elasticTracingFixture) startedCommands() []string {
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	cmds := make([]string, len(f.rt.started))
	for i, p := range f.rt.started {
		cmds[i] = strings.Join(p.Command, " ")
	}
	return cmds
}

// failingThenPassingHealth fails its first `failures` calls and passes after.
func failingThenPassingHealth(failures int) func(string, time.Duration, http.RoundTripper) error {
	var calls atomic.Int32
	return func(string, time.Duration, http.RoundTripper) error {
		if int(calls.Add(1)) <= failures {
			return errors.New("not ready")
		}
		return nil
	}
}

func alwaysFailingHealth(string, time.Duration, http.RoundTripper) error {
	return errors.New("not ready")
}

func isInstrumented(cmd string) bool {
	return strings.Contains(cmd, "opentelemetry-instrument ")
}

func TestSpawnElasticWorker_AutoInstrumentsWhenFleetDefaultOn(t *testing.T) {
	f := newElasticTracingFixture(t, "inst", mustMinimalBundle(t), &recordingRuntime{})
	f.mgr.SetAutoInstrumentAppsDefault(true)
	f.mgr.SetAutoInstrumentExtraPackages([]string{"opentelemetry-instrumentation-botocore"})
	reserveDirectSpawn(t, f.prx, "inst", 1)
	(&lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: noopHealthCheck}).Spawn("inst", 1)

	cmds := f.startedCommands()
	if len(cmds) != 1 {
		t.Fatalf("started %d, want 1", len(cmds))
	}
	if !isInstrumented(cmds[0]) || !strings.Contains(cmds[0], "--with opentelemetry-instrumentation-botocore") {
		t.Fatalf("elastic worker not instrumented: %s", cmds[0])
	}
}

func TestSpawnElasticWorker_FleetDefaultOffStaysUninstrumented(t *testing.T) {
	f := newElasticTracingFixture(t, "plain", mustMinimalBundle(t), &recordingRuntime{})
	f.mgr.SetAutoInstrumentExtraPackages([]string{"opentelemetry-instrumentation-botocore"})
	reserveDirectSpawn(t, f.prx, "plain", 1)
	(&lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: noopHealthCheck}).Spawn("plain", 1)

	cmds := f.startedCommands()
	if len(cmds) != 1 {
		t.Fatalf("started %d, want 1", len(cmds))
	}
	if strings.Contains(cmds[0], "opentelemetry") {
		t.Fatalf("fleet default off must launch uninstrumented: %s", cmds[0])
	}
}

func TestSpawnElasticWorker_ManifestTracingAutoOverridesFleet(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		fleet    bool
		want     bool
	}{
		{"manifest off beats fleet on", "[tracing]\nauto = false\n", true, false},
		{"manifest on beats fleet off", "[tracing]\nauto = true\n", false, true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bundle := mustMinimalBundle(t)
			if err := os.WriteFile(filepath.Join(bundle, "shinyhub.toml"), []byte(tc.manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			slug := "manifest-" + strconv.Itoa(i)
			f := newElasticTracingFixture(t, slug, bundle, &recordingRuntime{})
			f.mgr.SetAutoInstrumentAppsDefault(tc.fleet)
			reserveDirectSpawn(t, f.prx, slug, 1)
			(&lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: noopHealthCheck}).Spawn(slug, 1)

			cmds := f.startedCommands()
			if len(cmds) != 1 {
				t.Fatalf("started %d, want 1", len(cmds))
			}
			if got := isInstrumented(cmds[0]); got != tc.want {
				t.Fatalf("instrumented = %v, want %v: %s", got, tc.want, cmds[0])
			}
		})
	}
}

func TestSpawnElasticWorker_InstrumentedHealthFailureRetriesUninstrumented(t *testing.T) {
	const slotID = 2
	// The first worker must still be running when its health check fails, so
	// the retry has a live process to stop; an instantly exiting fake would let
	// the stop find nothing to signal.
	rt := &recordingRuntime{exitOnSignal: true}
	t.Cleanup(rt.closeExits)
	f := newElasticTracingFixture(t, "retry", mustMinimalBundle(t), rt)
	f.mgr.SetAutoInstrumentAppsDefault(true)
	reserveDirectSpawn(t, f.prx, "retry", slotID)
	(&lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: failingThenPassingHealth(1)}).Spawn("retry", slotID)

	cmds := f.startedCommands()
	if len(cmds) != 2 {
		t.Fatalf("started %d, want 2 (instrumented then uninstrumented): %v", len(cmds), cmds)
	}
	if !isInstrumented(cmds[0]) {
		t.Fatalf("first launch must be instrumented: %s", cmds[0])
	}
	if strings.Contains(cmds[1], "opentelemetry") {
		t.Fatalf("retry must be uninstrumented: %s", cmds[1])
	}
	f.rt.mu.Lock()
	indices := []int{f.rt.started[0].Index, f.rt.started[1].Index}
	signals := slices.Clone(f.rt.signals)
	f.rt.mu.Unlock()
	if indices[0] != slotID || indices[1] != slotID {
		t.Fatalf("start indices = %v, want both %d", indices, slotID)
	}
	if !slices.Contains(signals, syscall.SIGTERM) {
		t.Fatalf("first worker was not stopped before the retry (signals %v)", signals)
	}
	snap, _ := f.prx.ElasticWorkersSnapshot("retry")
	registered := false
	for _, w := range snap.Workers {
		if w.SlotID == slotID && w.Status == "running" {
			registered = true
		}
	}
	if !registered {
		t.Fatalf("no running worker registered at slot %d: %+v", slotID, snap.Workers)
	}
}

// A stop that cancels an instrumented worker launch must stay a stop: the
// spawner may not relaunch the worker through the uninstrumented fallback.
func TestSpawnElasticWorker_LaunchCancelledByStopIsNotRetried(t *testing.T) {
	const slotID = 2
	entered, release := make(chan struct{}), make(chan struct{})
	rt := &recordingRuntime{exitOnSignal: true, onStart: func(call int) error {
		if call == 1 {
			close(entered)
			<-release
		}
		return nil
	}}
	t.Cleanup(rt.closeExits)
	f := newElasticTracingFixture(t, "cancelled", mustMinimalBundle(t), rt)
	f.mgr.SetAutoInstrumentAppsDefault(true)
	f.mgr.SetStopGrace(20 * time.Millisecond)
	reserveDirectSpawn(t, f.prx, "cancelled", slotID)

	spawned := make(chan struct{})
	go func() {
		defer close(spawned)
		(&lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: noopHealthCheck}).Spawn("cancelled", slotID)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime never received the instrumented launch")
	}
	// The launch is still in the runtime, so this stop only marks it
	// cancelled and returns once its bound expires.
	if err := f.mgr.StopReplica("cancelled", slotID); err != nil {
		t.Fatalf("StopReplica of the launching worker: %v", err)
	}
	close(release)
	select {
	case <-spawned:
	case <-time.After(10 * time.Second):
		t.Fatal("Spawn did not return after the launch was released")
	}

	if cmds := f.startedCommands(); len(cmds) != 1 {
		t.Fatalf("started %d, want 1: the cancelled launch was relaunched: %v", len(cmds), cmds)
	}
	if f.mgr.HasRunning("cancelled") {
		t.Error("a worker is running after its launch was cancelled by a stop")
	}
}

func TestSpawnElasticWorker_UninstrumentedHealthFailureDoesNotRetry(t *testing.T) {
	f := newElasticTracingFixture(t, "noretry", mustMinimalBundle(t), &recordingRuntime{})
	reserveDirectSpawn(t, f.prx, "noretry", 2)
	(&lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: failingThenPassingHealth(1)}).Spawn("noretry", 2)

	if cmds := f.startedCommands(); len(cmds) != 1 {
		t.Fatalf("started %d, want 1 (nothing instrumented, nothing to retry): %v", len(cmds), cmds)
	}
	if n := f.prx.ElasticWorkerCount("noretry"); n != 0 {
		t.Fatalf("ElasticWorkerCount = %d, want 0 after a failed uninstrumented spawn", n)
	}
}

func TestSpawnElasticWorker_StopFailureAfterInstrumentedHealthFailureDoesNotRetry(t *testing.T) {
	rt := &recordingRuntime{waitCh: make(chan struct{}), signalErr: errors.New("signal refused")}
	t.Cleanup(func() { close(rt.waitCh) })
	f := newElasticTracingFixture(t, "stuck", mustMinimalBundle(t), rt)
	f.mgr.SetAutoInstrumentAppsDefault(true)
	// Manager.Start consults the lifetime resolver before its own
	// already-running guard, so this counts every Start attempt, including a
	// second one the guard would refuse before the runtime ever saw it.
	lifetimeFile, err := os.CreateTemp(t.TempDir(), "lifetime")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lifetimeFile.Close() })
	var startAttempts atomic.Int32
	f.mgr.SetConsumerLifetimeResolver(func(int64) (func(), *os.File, error) {
		startAttempts.Add(1)
		return func() {}, lifetimeFile, nil
	})
	before := f.prx.ElasticWorkerCount("stuck")
	slotID := f.reserveWarmSlot(t, "stuck")
	if n := f.prx.ElasticWorkerCount("stuck"); n != before+1 {
		t.Fatalf("reservation not visible: count %d, want %d", n, before+1)
	}
	(&lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: alwaysFailingHealth,
		WarmRetryDelay: func(int) time.Duration { return time.Hour },
	}).Spawn("stuck", slotID)

	if n := startAttempts.Load(); n != 1 {
		t.Fatalf("Manager.Start attempts = %d, want 1 (a worker that may still hold the port must not be joined)", n)
	}
	if cmds := f.startedCommands(); len(cmds) != 1 {
		t.Fatalf("runtime starts = %d, want 1: %v", len(cmds), cmds)
	}
	if n := f.prx.ElasticWorkerCount("stuck"); n != before {
		t.Fatalf("ElasticWorkerCount = %d after failed spawn, want %d (reservation released)", n, before)
	}
}

func TestSpawnElasticWorker_RetryHoldsReservationAndReleasesOnceOnFinalFailure(t *testing.T) {
	var countAtRetry atomic.Int32
	countAtRetry.Store(-1)
	rt := &recordingRuntime{}
	f := newElasticTracingFixture(t, "held", mustMinimalBundle(t), rt)
	rt.onStart = func(call int) error {
		if call == 2 {
			countAtRetry.Store(int32(f.prx.ElasticWorkerCount("held")))
		}
		return nil
	}
	f.mgr.SetAutoInstrumentAppsDefault(true)
	before := f.prx.ElasticWorkerCount("held")
	slotID := f.reserveWarmSlot(t, "held")
	(&lifecycle.ElasticSpawner{
		CanMutate:           lifecycle.AlwaysOwner,
		AcquireAppOperation: lifecycle.NoAppOperationFence,
		Store:               f.store, Manager: f.mgr, Proxy: f.prx, HealthCheck: alwaysFailingHealth,
		WarmRetryDelay: func(int) time.Duration { return time.Hour },
	}).Spawn("held", slotID)

	cmds := f.startedCommands()
	if len(cmds) != 2 {
		t.Fatalf("started %d, want 2: %v", len(cmds), cmds)
	}
	if !isInstrumented(cmds[0]) || strings.Contains(cmds[1], "opentelemetry") {
		t.Fatalf("want instrumented then uninstrumented, got %v", cmds)
	}
	if got := int(countAtRetry.Load()); got != before+1 {
		t.Fatalf("ElasticWorkerCount during retry Start = %d, want %d (reservation held across the retry)", got, before+1)
	}
	if n := f.prx.ElasticWorkerCount("held"); n != before {
		t.Fatalf("ElasticWorkerCount = %d after final failure, want %d", n, before)
	}
}

// reserveDirectSpawn establishes proxy ownership for direct spawner tests. A
// real request creates this slot before dispatching Spawn; these tests bypass
// request admission to exercise launch behavior and explicit sparse indices.
func reserveDirectSpawn(t *testing.T, p *proxy.Proxy, slug string, slot int) {
	t.Helper()
	if _, exists := p.ElasticWorkerGeneration(slug, slot); exists {
		return
	}
	if err := p.RegisterElasticWorker(slug, slot, "http://127.0.0.1:1", nil, 0); err != nil {
		t.Fatal(err)
	}
}

func TestTerminateGenerationDoesNotSignalSelectedReplacement(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "retained")
	rt := &recordingRuntime{exitOnSignal: true}
	t.Cleanup(rt.closeExits)
	mgr := process.NewManager(t.TempDir(), rt)
	old, err := mgr.Start(process.StartParams{Slug: app.Slug, AppID: app.ID, Index: 0, Port: 23001, Command: []string{"app"}, DeploymentID: 101})
	if err != nil {
		t.Fatal(err)
	}
	next, err := mgr.Start(process.StartParams{Slug: app.Slug, AppID: app.ID, Index: 0, Port: 23002, Command: []string{"app"}, DeploymentID: 202, GenerationScoped: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ActivateGeneration(app.Slug, 202); err != nil {
		t.Fatal(err)
	}
	prx := proxy.New()
	prx.SetPoolMode(app.Slug, config.IsolationGrouped, 1, 5)
	if err := prx.RegisterElasticWorker(app.Slug, 0, old.EndpointURL, nil, 101); err != nil {
		t.Fatal(err)
	}
	s := &lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: store, Manager: mgr, Proxy: prx}
	s.TerminateGeneration(app.Slug, 101, 0)
	info, ok := mgr.GetGenerationReplica(app.Slug, 202, 0)
	if !ok || info.PID != next.PID || info.Status != process.StatusRunning {
		t.Fatal("retired callback changed replacement")
	}
	if _, ok := mgr.GetGenerationReplica(app.Slug, 101, 0); ok {
		t.Fatal("outgoing worker was not retired")
	}
}

func TestReapElasticOrphansPreservesRecordedFixedGeneration(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "recorded-fixed")
	dep := mustCreateDeploymentInDir(t, store, app.ID, mustMinimalBundle(t))
	if err := store.RecordDeploymentWorkerIsolation(app.ID, dep.ID, "multiplex"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec("UPDATE apps SET worker_isolation='grouped' WHERE id=?", app.ID); err != nil {
		t.Fatal(err)
	}
	rt := &recordingRuntime{exitOnSignal: true}
	t.Cleanup(rt.closeExits)
	mgr := process.NewManager(t.TempDir(), rt)
	info, err := mgr.Start(process.StartParams{Slug: app.Slug, AppID: app.ID, Index: 0, Port: 23003, Command: []string{"app"}, DeploymentID: dep.ID})
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.ReapElasticOrphans(store, mgr, "grouped")
	retained, ok := mgr.GetGenerationReplica(app.Slug, dep.ID, 0)
	if !ok || retained.PID != info.PID || retained.Status != process.StatusRunning {
		t.Fatal("desired isolation reinterpreted adopted fixed process")
	}
}

func TestGroupedRecoveryServesFirstRequestWithoutManualRestart(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateElasticApp(t, store, "grouped-recovery")
	if _, err := store.DB().Exec(`UPDATE apps SET worker_isolation='grouped',worker_grouped_size=4 WHERE id=?`, app.ID); err != nil {
		t.Fatal(err)
	}
	mustCreateDeploymentInDir(t, store, app.ID, mustMinimalBundle(t))
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "recovered") }))
	defer backend.Close()
	rt := &recordingRuntime{endpointURL: backend.URL, exitOnSignal: true}
	t.Cleanup(rt.closeExits)
	mgr := process.NewManager(t.TempDir(), rt)
	defer mgr.StopAll()
	p := proxy.New()
	defer p.Deregister(app.Slug)
	spawned := make(chan struct{}, 1)
	spawner := &lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, AcquireAppOperation: lifecycle.NoAppOperationFence, Store: store, Manager: mgr, Proxy: p, HealthCheck: noopHealthCheck}
	p.SetSpawnFunc(func(slug string, slot int) { spawner.Spawn(slug, slot); spawned <- struct{}{} })
	lifecycle.RecoverProcesses(store, mgr, p, 0, false, "", nil, mustPrepareRecovery(t, store))
	request := httptest.NewRequest(http.MethodGet, "/app/"+app.Slug+"/", nil)
	first := httptest.NewRecorder()
	p.ServeHTTP(first, request)
	select {
	case <-spawned:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not spawn grouped worker after recovery")
	}
	retry := httptest.NewRequest(http.MethodGet, request.URL.String(), nil)
	for _, cookie := range first.Result().Cookies() {
		retry.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	p.ServeHTTP(response, retry)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "recovered") {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
}
