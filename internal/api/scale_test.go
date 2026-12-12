package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

// stopFailRuntime is a minimal Runtime whose Start succeeds (registering a
// manager entry) but whose Signal always fails, so Manager.StopReplica returns a
// non-benign error rather than ErrReplicaNotFound. It lets the scale-down abort
// path be exercised against the real Manager.StopReplica code.
type stopFailRuntime struct{ nextPID int }

func (r *stopFailRuntime) Start(_ context.Context, p process.StartParams, _ io.Writer) (process.ReplicaEndpoint, error) {
	r.nextPID++
	pid := 60000 + r.nextPID
	return process.ReplicaEndpoint{
		URL:      fmt.Sprintf("http://127.0.0.1:%d", p.Port),
		Provider: "native",
		WorkerID: fmt.Sprintf("%d", pid),
		Handle:   process.RunHandle{PID: pid},
	}, nil
}

func (r *stopFailRuntime) Signal(process.RunHandle, syscall.Signal) error {
	return errors.New("worker refused SIGTERM")
}
func (r *stopFailRuntime) Wait(context.Context, process.RunHandle) error {
	// Block until the test ends. A real runtime's Wait never returns before
	// the process actually exits, and this fake's whole premise is a process
	// that keeps running because its SIGTERM is refused; returning early here
	// would race the exit-monitor goroutine against the test's explicit stop
	// call. The manager's monitor goroutine leaks, which is acceptable in
	// tests (mirrors process.captureRuntime).
	select {}
}
func (r *stopFailRuntime) Stats(context.Context, process.RunHandle) (*float64, uint64, error) {
	return nil, 0, nil
}
func (r *stopFailRuntime) RunOnce(context.Context, process.StartParams, io.Writer) (process.ExitInfo, error) {
	return process.ExitInfo{}, nil
}
func (r *stopFailRuntime) HostPreparesDeps() bool    { return false }
func (r *stopFailRuntime) AppBindHost() string       { return "127.0.0.1" }
func (r *stopFailRuntime) HostProvidesAppData() bool { return false }

// A synthetic native row can reach process recovery when the manager has
// no worker. Keep these IDs outside the host PID range so an unrelated
// process cannot make a fixture appear to have a live owner.
const scaleFixturePIDBase = 99_999_999

// newScaleTestServer seeds a test store with one admin user, a running
// app at the given replica count, a promoted deployment, and one running
// replica row per index. It returns the server and the app. The server is
// wired with a real native process manager and proxy so scale operations
// exercise the production stop/route paths.
func newScaleTestServer(t *testing.T, slug string, replicas int, cfg *config.Config) (*Server, *db.App) {
	t.Helper()
	store := dbtest.New(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppReplicas(app.ID, replicas); err != nil {
		t.Fatal(err)
	}
	depID := dep.ID
	for i := 0; i < replicas; i++ {
		pid, port := scaleFixturePIDBase+i, 9000+i
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID:        app.ID,
			Index:        i,
			PID:          &pid,
			Port:         &port,
			Status:       "running",
			Provider:     "native",
			Tier:         "default",
			AppVersion:   "v1",
			DesiredState: "running",
			DeploymentID: &depID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	app, err = store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewStandalone(cfg, store, process.NewManager(t.TempDir(), process.NewNativeRuntime()), proxy.New())
	srv.SetAvailableCPUForTest(func() (float64, error) { return 64, nil })
	srv.SetHostCapacity(64, "config", 0, "")
	setTestCPUQuota(srv, 64)
	return srv, app
}

// Keep manual resize and lifecycle fixtures opted out. Tests exercising
// autoscale operations need a real policy so they reach their intended guard.
func newAutoscalePool(t *testing.T, slug string, replicas int, cfg *config.Config) (*Server, *db.App) {
	t.Helper()
	s, app := newScaleTestServer(t, slug, replicas, cfg)
	return s, enablePoolAutoscale(t, s, app.ID)
}

func enablePoolAutoscale(t *testing.T, s *Server, appID int64) *db.App {
	t.Helper()
	if err := s.store.SetAppAutoscale(db.SetAppAutoscaleParams{
		AppID: appID, Enabled: true, MinReplicas: 1, MaxReplicas: 32, Target: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	return autoscaleSnapshot(t, s, appID)
}

func autoscaleSnapshot(t *testing.T, s *Server, appID int64) *db.App {
	t.Helper()
	app, err := s.store.GetAppByID(appID)
	if err != nil || !app.AutoscaleEnabled {
		t.Fatalf("expected enabled autoscale app %d: %v", appID, err)
	}
	return app
}

func TestScaleUp_DefersWhileAnElasticWorkerIsStarting(t *testing.T) {
	srv, app := newAutoscalePool(t, "demo", 2, &config.Config{})
	srv.proxy.SetPoolSize("demo", 2)
	srv.proxy.SetPoolMode("elastic", config.IsolationPerSession, 0, 4)
	srv.proxy.SetMemoryGuard(512, func() (int, bool) { return 700, true })
	stop := make(chan struct{})
	defer close(stop)
	srv.proxy.SetSpawnFunc(func(string, int) { <-stop })
	rec := httptest.NewRecorder()
	srv.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app/elastic/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("elastic admission returned %d, want 200", rec.Code)
	}
	srv.deployReplica = func(deploy.Params, int) (*deploy.Result, error) {
		return nil, errors.New("unexpected launch while memory is reserved")
	}
	if size, err := srv.ScaleUp(app); size != 0 || !errors.Is(err, proxy.ErrStartupMemory) {
		t.Fatalf("ScaleUp = (%v, %v), want a capacity deferral", size, err)
	}
	if slots := len(srv.proxy.ReplicaSessionCounts("demo")); slots != 2 {
		t.Fatalf("replica slots = %d, want 2", slots)
	}
}

func recordTestReplicaStart(p deploy.Params, result deploy.Result) (*deploy.Result, error) {
	if p.ReplicaStarted != nil {
		if err := p.ReplicaStarted(result); err != nil {
			return nil, err
		}
	}
	return &result, nil
}

// TestScaleUp_BootsTrailingIndexAndGrowsPool proves ScaleUp boots only the new
// trailing index, grows the proxy pool by one and persists the new size.
func TestScaleUp_BootsTrailingIndexAndGrowsPool(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)

	var bootedIndex = -1
	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		bootedIndex = index
		return recordTestReplicaStart(p, deploy.Result{
			Index:       index,
			PID:         4242,
			Port:        9100 + index,
			Provider:    "native",
			Tier:        "default",
			EndpointURL: "http://127.0.0.1:9100",
		})
	}
	srv.proxy.SetPoolSize("demo", 2)

	size, err := srv.ScaleUp(app)
	if err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}
	if size != 3 {
		t.Fatalf("ScaleUp reported size %d, want 3", size)
	}
	if bootedIndex != 2 {
		t.Errorf("ScaleUp booted index %d; want the new trailing index 2", bootedIndex)
	}
	if got := srv.proxy.ReplicaSessionCounts("demo"); len(got) != 3 {
		t.Errorf("proxy pool grew to %d slots; want 3", len(got))
	}
	got, err := srv.store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Replicas != 3 {
		t.Errorf("app replica count = %d; want 3", got.Replicas)
	}
	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range reps {
		if r.Index == 2 && r.Status == "running" {
			found = true
		}
	}
	if !found {
		t.Errorf("new replica index 2 not persisted as running; rows=%+v", reps)
	}
}

// TestScaleUp_RollsBackStartedReplicaOnPersistFailure proves that when the
// replica boots successfully but a durable write afterwards fails (a transient
// DB error, disk-full, etc.), ScaleUp does not leave the started process running
// and routable while the app row still advertises the old count. It must stop
// the just-started replica and shrink the proxy pool back, so a persistence
// failure never orphans an unmanaged backend or leaves a permanently nil
// trailing slot the saturation signal would read as degraded.
func TestScaleUp_RollsBackStartedReplicaOnPersistFailure(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)
	srv.proxy.SetPoolSize("demo", 2)

	var startedPID int
	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		// Simulate a real boot: start the trailing replica so the rollback has a
		// live process to terminate (the production deployReplica starts it too).
		info, err := srv.manager.Start(process.StartParams{
			Slug: "demo", Index: index, Dir: t.TempDir(),
			Command: []string{"sleep", "30"}, Port: 19800,
		})
		if err != nil {
			t.Fatalf("seed started replica: %v", err)
		}
		startedPID = info.PID
		result, err := recordTestReplicaStart(p, deploy.Result{
			Index: index, PID: info.PID, Port: 19800, Provider: "native",
			Tier: "default", EndpointURL: "http://127.0.0.1:19800",
		})
		// Fail publication after the startup identity is durable.
		srv.store.Close()
		return result, err
	}

	size, err := srv.ScaleUp(app)
	if err == nil {
		t.Fatal("ScaleUp returned nil error despite the persistence failing")
	}
	if size != 0 {
		t.Error("ScaleUp reported success despite the persistence failing")
	}
	// The started replica must be stopped, not left orphaned/unmanaged.
	if err := syscall.Kill(startedPID, 0); err == nil {
		t.Errorf("started replica (pid %d) still alive after the persist failure; want it rolled back", startedPID)
	}
	// The proxy pool must shrink back so the trailing slot is not left nil.
	if got := srv.proxy.ReplicaSessionCounts("demo"); len(got) != 2 {
		t.Errorf("proxy pool left at %d slots after rollback; want 2", len(got))
	}
}

func interruptedScaleUp(t *testing.T) (*Server, *db.App) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Auth.Secret = "test-secret"
	cfg.Runtime.Tiers = []config.TierConfig{{Name: "burst", Runtime: "native"}}
	s, app := newAutoscalePool(t, "growth", 1, cfg)
	t.Cleanup(func() { _ = s.manager.StopAll() })
	if err := s.store.SetAppPlacement(app.ID, `{"burst":1}`, 1); err != nil {
		t.Fatal(err)
	}
	dep, err := s.store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Tier: "burst", Status: "running", DeploymentID: &dep.ID,
	}); err != nil {
		t.Fatal(err)
	}
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		if target := s.proxy.ReplicaTargetURL(app.Slug, index); target != "" {
			return nil, fmt.Errorf("previous worker still routed during boot: %s", target)
		}
		info, err := s.manager.Start(process.StartParams{
			Slug: app.Slug, Index: index, Dir: dep.BundleDir, Command: []string{"sleep", "30"}, Port: 19800,
		})
		if err != nil {
			return nil, err
		}
		return recordTestReplicaStart(p, deploy.Result{Index: index, Tier: "burst", Provider: "native",
			PID: info.PID, Port: 19800, EndpointURL: info.EndpointURL, WorkerID: info.WorkerID})
	}
	// Leave exactly the durable state a restart sees between recording the
	// worker and committing placement, without allowing compensating deletes.
	unblock := installDBFailureTrigger(t, s.store, dbFailureTrigger{
		name: "reject_growth", table: "apps", event: "UPDATE", condition: "NEW.replicas > OLD.replicas",
	})
	unblockDelete := installDBFailureTrigger(t, s.store, dbFailureTrigger{
		name: "reject_cleanup", table: "replicas", event: "DELETE", condition: "OLD.idx = 1",
	})
	if size, err := s.ScaleUp(app); size != 0 || err == nil || !strings.Contains(err.Error(), "injected checkpoint failure") {
		t.Fatalf("expected rejected growth, got size=%d err=%v", size, err)
	}
	unblock()
	unblockDelete()
	return s, app
}

func TestScaleUpInterruptedBeforePlacementCommit(t *testing.T) {
	s, app := interruptedScaleUp(t)
	inputs, err := lifecycle.PrepareRecovery(s.store)
	if err != nil {
		t.Fatal(err)
	}
	px := proxy.New()
	lifecycle.RecoverProcesses(s.store, process.NewManager(t.TempDir(), process.NewNativeRuntime()), px,
		32, false, "multiplex", nil, inputs)
	got := autoscaleSnapshot(t, s, app.ID)
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || got.Replicas != 1 || got.PlacementMap()["burst"] != 1 || len(rows) != 1 || rows[0].Index != 0 {
		t.Fatalf("after recovery: replicas=%d placement=%s rows=%d err=%v", got.Replicas, got.ReplicaPlacement, len(rows), err)
	}
}

func TestScaleUpRetriesAfterInterruptedCleanup(t *testing.T) {
	for _, path := range []string{"autoscale", "manual"} {
		t.Run(path, func(t *testing.T) {
			s, app := interruptedScaleUp(t)
			// A lost commit response can leave the route installed until
			// the next operation verifies the worker is still unpublished.
			rows, err := s.store.ListReplicas(app.ID)
			if err != nil || len(rows) != 2 {
				t.Fatalf("read interrupted growth: rows=%d err=%v", len(rows), err)
			}
			s.proxy.SetPoolSize(app.Slug, 2)
			if err := s.proxy.RegisterReplica(app.Slug, 1, rows[1].EndpointURL, nil, *rows[1].DeploymentID); err != nil {
				t.Fatal(err)
			}
			if path == "autoscale" {
				if n, err := s.ScaleUp(app); err != nil || n != 2 {
					t.Fatalf("retry: size=%d err=%v", n, err)
				}
			} else {
				patchResizeSettings(t, s, app.Slug, map[string]any{"placement": map[string]int{"burst": 2}})
				waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
			}
			got := autoscaleSnapshot(t, s, app.ID)
			rows, err = s.store.ListReplicas(app.ID)
			worker, ok := s.manager.GetReplica(app.Slug, 1)
			if err != nil || got.Replicas != 2 || got.PlacementMap()["burst"] != 2 || len(rows) != 2 ||
				rows[1].Status != "running" || rows[1].DesiredState != "running" ||
				!ok || rows[1].PID == nil || *rows[1].PID != worker.PID {
				t.Fatalf("retry: size=%d placement=%s rows=%d worker=%+v err=%v", got.Replicas, got.ReplicaPlacement, len(rows), worker, err)
			}
		})
	}
}

func TestScaleUpFailedHealthCheckCanRetry(t *testing.T) {
	for _, mode := range []string{"autoscale", "manual", "placement"} {
		t.Run(mode, func(t *testing.T) {
			s, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{
				MaxReplicas: 8, Tiers: []config.TierConfig{{Name: "local", Runtime: "native"}},
			})
			defer s.Close()
			defer mgr.StopAll()
			rt.serveTraffic = true
			app := createGenerationTestApp(t, store, "grow-health", 1, 16)
			if rec := deployBareGeneration(t, s, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
				t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
			}
			app = enablePoolAutoscale(t, s, app.ID)
			healthErr := errors.New("not ready")
			s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
				p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return healthErr }
				return deploy.RunReplica(p, index)
			}
			grow := func() {
				t.Helper()
				if mode == "autoscale" {
					n, err := s.ScaleUp(app)
					if healthErr != nil && (n != 0 || !errors.Is(err, healthErr)) || healthErr == nil && (n != 2 || err != nil) {
						t.Fatalf("scale up: size=%d err=%v health=%v", n, err, healthErr)
					}
					return
				}
				settings := map[string]any{"replicas": 2}
				if mode == "placement" {
					settings = map[string]any{"placement": map[string]int{"local": 2}}
				}
				patchResizeSettings(t, s, app.Slug, settings)
				waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
				got := liveSettingsApp(t, s, app.Slug).App
				if healthErr != nil && got.ResizeRetrySeq == 0 {
					t.Errorf("missing manual retry after readiness failure: %+v", got.LastRedeploy)
				}
			}
			grow()
			rows, err := store.ListReplicas(app.ID)
			if _, alive := mgr.GetReplica(app.Slug, 1); err != nil || len(rows) != 1 || alive {
				t.Errorf("failed worker still present: rows=%d managed=%v err=%v", len(rows), alive, err)
			}
			healthErr = nil
			grow()
			if worker, ok := mgr.GetReplica(app.Slug, 1); !ok || worker.Status != process.StatusRunning {
				t.Fatalf("missing live worker after retry: %+v", worker)
			}
		})
	}
}

// TestScaleUp_TierPlaced_KeepsPlacementInSync proves that for an app using
// explicit tier placement, ScaleUp grows the tier owning the highest index and
// persists the updated placement, so the booted index maps to a real tier and
// the stored placement still sums to the replica count. Without this the new
// index falls back to the default tier and replica_placement desyncs from
// apps.replicas.
func TestScaleUp_TierPlaced_KeepsPlacementInSync(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	cfg.Runtime.Tiers = []config.TierConfig{
		{Name: "local", Runtime: "native"},
		{Name: "burst", Runtime: "native"},
	}
	srv, app := newAutoscalePool(t, "demo", 2, cfg)
	if err := srv.store.SetAppPlacement(app.ID, `{"burst":2}`, 2); err != nil {
		t.Fatal(err)
	}
	// The existing pool is already placed on burst before autoscaling it.
	rows, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if err := srv.store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: row.Index, PID: row.PID, Port: row.Port, Status: row.Status, Provider: row.Provider, Tier: "burst", EndpointURL: row.EndpointURL, WorkerID: row.WorkerID, DesiredState: row.DesiredState, DeploymentID: row.DeploymentID}); err != nil {
			t.Fatal(err)
		}
	}

	var gotPlacement map[string]int
	bootedIndex := -1
	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		bootedIndex = index
		gotPlacement = p.Placement
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 1, Port: 9100 + index, Provider: "native", Tier: "burst", EndpointURL: "http://127.0.0.1:9100"})
	}
	srv.proxy.SetPoolSize("demo", 2)

	size, err := srv.ScaleUp(app)
	if err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}
	if size != 3 {
		t.Fatalf("ScaleUp reported size %d, want 3", size)
	}
	if bootedIndex != 2 {
		t.Errorf("ScaleUp booted index %d; want 2", bootedIndex)
	}
	// The boot must see burst=3 so global index 2 maps to the burst tier rather
	// than falling back to the default tier.
	if gotPlacement["burst"] != 3 {
		t.Errorf("boot placement burst=%d; want 3 so index 2 lands on burst", gotPlacement["burst"])
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 3 {
		t.Errorf("app replica count = %d; want 3", got.Replicas)
	}
	if pm := got.PlacementMap(); pm["burst"] != 3 {
		t.Errorf("stored placement burst=%d; want 3 (in sync with replica count)", pm["burst"])
	}
}

// TestScaleDown_TierPlaced_KeepsPlacementInSync proves that for a tier-placed
// app, ScaleDown shrinks the tier owning the highest index and persists the
// updated placement, so a later full deploy does not recreate the replica that
// autoscale just removed.
func TestScaleDown_TierPlaced_KeepsPlacementInSync(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	cfg.Runtime.Tiers = []config.TierConfig{
		{Name: "local", Runtime: "native"},
		{Name: "burst", Runtime: "native"},
	}
	srv, app := newAutoscalePool(t, "demo", 2, cfg)
	if err := srv.store.SetAppPlacement(app.ID, `{"burst":2}`, 2); err != nil {
		t.Fatal(err)
	}
	// The existing pool is already placed on burst before autoscaling it.
	rows, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if err := srv.store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: row.Index, PID: row.PID, Port: row.Port, Status: row.Status, Provider: row.Provider, Tier: "burst", EndpointURL: row.EndpointURL, WorkerID: row.WorkerID, DesiredState: row.DesiredState, DeploymentID: row.DeploymentID}); err != nil {
			t.Fatal(err)
		}
	}
	info, err := srv.manager.Start(process.StartParams{
		Slug: "demo", Index: 1, Tier: "burst", Dir: t.TempDir(),
		Command: []string{"sleep", "30"}, Port: 19600,
	})
	if err != nil {
		t.Fatalf("seed victim process: %v", err)
	}
	srv.proxy.SetPoolSize("demo", 2)

	scaled, err := srv.ScaleDown(app, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("ScaleDown: %v", err)
	}
	if !scaled {
		t.Fatal("ScaleDown reported no change for a 2-replica tier-placed app")
	}
	if err := syscall.Kill(info.PID, 0); err == nil {
		t.Errorf("victim process (pid %d) still alive after ScaleDown", info.PID)
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 1 {
		t.Errorf("app replica count = %d; want 1", got.Replicas)
	}
	if pm := got.PlacementMap(); pm["burst"] != 1 {
		t.Errorf("stored placement burst=%d; want 1 (in sync with replica count)", pm["burst"])
	}
}

// TestScaleUp_RefusesAboveMaxReplicas proves ScaleUp is a benign no-op when the
// app is already at the runtime max-replicas ceiling: no boot, no count change.
func TestScaleUp_RefusesAboveMaxReplicas(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 2
	srv, app := newAutoscalePool(t, "demo", 2, cfg)

	called := false
	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		called = true
		return &deploy.Result{Index: index}, nil
	}

	size, err := srv.ScaleUp(app)
	if err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}
	if size != 0 {
		t.Error("ScaleUp grew the pool past the max-replicas ceiling")
	}
	if called {
		t.Error("ScaleUp booted a replica despite being at the ceiling")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("replica count changed to %d at the ceiling; want 2", got.Replicas)
	}
}

// TestScaleUp_RefusesAboveAutoscaleMax proves ScaleUp re-enforces the app's own
// autoscale ceiling under the deploy lock, not just the runtime-wide ceiling. An
// autoscale-enabled app already at its autoscale_max_replicas must be a benign
// no-op even when the runtime ceiling is higher, so a controller decision that
// was clamped earlier cannot add replicas past the per-app cap on a later loop
// iteration racing against a concurrent config change.
func TestScaleUp_RefusesAboveAutoscaleMax(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 3, cfg)
	if err := srv.store.SetAppAutoscale(db.SetAppAutoscaleParams{
		AppID: app.ID, Enabled: true, MinReplicas: 1, MaxReplicas: 3, Target: 0.8,
	}); err != nil {
		t.Fatalf("SetAppAutoscale: %v", err)
	}
	app = autoscaleSnapshot(t, srv, app.ID)

	called := false
	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		called = true
		return &deploy.Result{Index: index}, nil
	}

	size, err := srv.ScaleUp(app)
	if err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}
	if size != 0 {
		t.Error("ScaleUp grew the pool past the app's autoscale_max_replicas")
	}
	if called {
		t.Error("ScaleUp booted a replica despite being at the autoscale ceiling")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 3 {
		t.Errorf("replica count changed to %d at the autoscale ceiling; want 3", got.Replicas)
	}
}

// TestScaleDown_RefusesBelowAutoscaleMin proves ScaleDown re-enforces the app's
// own autoscale floor under the deploy lock, not just the absolute floor of one.
// An autoscale-enabled app already at its autoscale_min_replicas must be a benign
// no-op even when more than one replica remains, so a stale controller decision
// cannot take the pool below the operator's configured minimum.
func TestScaleDown_RefusesBelowAutoscaleMin(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)
	if err := srv.store.SetAppAutoscale(db.SetAppAutoscaleParams{
		AppID: app.ID, Enabled: true, MinReplicas: 2, MaxReplicas: 8, Target: 0.8,
	}); err != nil {
		t.Fatalf("SetAppAutoscale: %v", err)
	}
	app = autoscaleSnapshot(t, srv, app.ID)

	scaled, err := srv.ScaleDown(app, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("ScaleDown: %v", err)
	}
	if scaled {
		t.Error("ScaleDown removed a replica below the app's autoscale_min_replicas")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("replica count changed to %d at the autoscale floor; want 2", got.Replicas)
	}
}

// TestScaleDown_DrainsAndRemovesHighestReplica proves ScaleDown drains and
// stops the highest-index replica, shrinks the proxy pool, deletes the replica
// row, and decrements the app's replica count. The victim is a real native
// process so the stop is exercised end to end.
func TestScaleDown_DrainsAndRemovesHighestReplica(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)

	// Start a real process at the victim index (1) so StopReplica has something
	// to terminate, and size the proxy pool to match.
	info, err := srv.manager.Start(process.StartParams{
		Slug:    "demo",
		Index:   1,
		Dir:     t.TempDir(),
		Command: []string{"sleep", "30"},
		Port:    19500,
	})
	if err != nil {
		t.Fatalf("seed victim process: %v", err)
	}
	srv.proxy.SetPoolSize("demo", 2)

	scaled, err := srv.ScaleDown(app, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("ScaleDown: %v", err)
	}
	if !scaled {
		t.Fatal("ScaleDown reported no change for a 2-replica app")
	}
	if err := syscall.Kill(info.PID, 0); err == nil {
		t.Errorf("victim process (pid %d) still alive after ScaleDown", info.PID)
	}
	if got := srv.proxy.ReplicaSessionCounts("demo"); len(got) != 1 {
		t.Errorf("proxy pool shrank to %d slots; want 1", len(got))
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 1 {
		t.Errorf("app replica count = %d; want 1", got.Replicas)
	}
	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reps {
		if r.Index == 1 {
			t.Errorf("replica row index 1 not deleted after ScaleDown; rows=%+v", reps)
		}
	}
}

func TestScaleDown_PersistFailureRecoversStoppedSlot(t *testing.T) {
	s, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{MaxReplicas: 8})
	defer s.Close()
	rt.serveTraffic = true
	app := createGenerationTestApp(t, store, "shrink", 2, 16)
	if rec := deployBareGeneration(t, s, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
	}
	app = enablePoolAutoscale(t, s, app.ID)
	victim, ok := mgr.GetReplica(app.Slug, 1)
	if !ok {
		t.Fatal("missing second worker before scale-down")
	}
	// A previous attempt can leave drain intent behind if the server exits
	// during the wait. Recovery must still request a running replacement.
	if err := store.SetReplicaDesiredState(app.ID, 1, "draining"); err != nil {
		t.Fatal(err)
	}
	removeFault := installDBFailureTrigger(t, store, dbFailureTrigger{
		name: "reject_shrink", table: "apps", event: "UPDATE", condition: "NEW.replicas < OLD.replicas",
	})
	if changed, err := s.ScaleDown(app, 0); changed || err == nil || !strings.Contains(err.Error(), "injected checkpoint failure") {
		t.Fatalf("expected rejected scale-down, got changed=%v err=%v", changed, err)
	}
	removeFault()
	rows, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := autoscaleSnapshot(t, s, app.ID); got.Replicas != 2 || len(rows) != 2 ||
		rows[1].Status != "stopped" || rows[1].DesiredState != "running" ||
		rows[1].PID != nil || rows[1].Port != nil || rows[1].EndpointURL != "" || rows[1].WorkerID != "" {
		t.Errorf("after failed shrink: replicas=%d rows=%d, want two slots with a stopped, restartable victim", got.Replicas, len(rows))
		if len(rows) == 2 {
			t.Logf("victim state: %s/%s", rows[1].Status, rows[1].DesiredState)
		}
	}
	runScaleRecoveryWatcher(t, s, app)
	worker, ok := mgr.GetReplica(app.Slug, 1)
	counts := s.proxy.ReplicaSessionCounts(app.Slug)
	if !ok || worker.PID == victim.PID || worker.Status != process.StatusRunning || len(counts) != 2 || counts[1] < 0 {
		t.Errorf("watcher did not restore stopped worker: worker=%+v slots=%v", worker, counts)
	}
	runAutoscaleScan(t, s, nil)
	if got := autoscaleSnapshot(t, s, app.ID); got.Replicas != 1 || got.LastAutoscaleAt == 0 {
		t.Fatalf("retry: replicas=%d status=%s cooldown=%d", got.Replicas, got.Status, got.LastAutoscaleAt)
	}
	if status, body := proxyGenerationBody(s, app.Slug, ""); status != http.StatusOK || body != victim.AppVersion {
		t.Fatalf("surviving worker: %d %q, want %q", status, body, victim.AppVersion)
	}
}

func runScaleRecoveryWatcher(t *testing.T, s *Server, app *db.App) {
	t.Helper()
	boot := func(_ context.Context, _, _ string, index int) (*deploy.Result, error) {
		current, err := s.store.GetServingDeployment(app.ID)
		if err != nil {
			return nil, err
		}
		p := s.activationDeployParams(autoscaleSnapshot(t, s, app.ID), current)
		p.AppID = app.ID
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
		return deploy.RunReplica(p, index)
	}
	watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 5}, s.manager, s.proxy, s.store, boot)
	watcher.SetTryAppOperation(s.TryAcquireAppOperation)
	watcher.RunOnce()
}

type autoscaleInventory struct {
	*shrinkInventory
	owner string
}

func (rt *autoscaleInventory) InventoryForWorker(_ context.Context, id string) ([]process.InventoryItem, error) {
	if id != rt.owner {
		return nil, process.ErrNoLiveWorker
	}
	if rt.survivor.WorkerID == id {
		return []process.InventoryItem{rt.survivor}, nil
	}
	return []process.InventoryItem{}, nil
}

type drainTransport struct{}

func (drainTransport) TransportForReplica(*db.Replica) (http.RoundTripper, error) {
	return http.DefaultTransport, nil
}

func TestScaleDownLiveDrainRetriesRoutePublication(t *testing.T) {
	for _, fault := range []string{"NEW.endpoint_url <> OLD.endpoint_url", "NEW.desired_state = 'running'"} {
		t.Run(fault, func(t *testing.T) {
			s, app := newAutoscaleScanPool(t, 1)
			defer s.Close()
			dep, err := s.store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			const oldURL = "https://worker:8443/old"
			const liveURL = "https://worker:8443/live"
			if err := s.store.UpsertReplica(db.UpsertReplicaParams{
				AppID: app.ID, Index: 0, Status: "running", DesiredState: "draining",
				WorkerID: "owner", Tier: "default", Provider: "remote_docker", EndpointURL: oldURL, DeploymentID: &dep.ID,
			}); err != nil {
				t.Fatal(err)
			}
			inv := &shrinkInventory{Runtime: s.manager.RuntimeForTier("default"), done: make(chan struct{}), survivor: process.InventoryItem{
				Running: true, WorkerID: "owner", URL: liveURL, ContainerID: "live",
				Labels: map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: fmt.Sprint(dep.ID)},
			}}
			defer close(inv.done)
			mgr := process.NewManager(t.TempDir(), &autoscaleInventory{inv, "owner"})
			px := proxy.New()
			inputs, err := lifecycle.PrepareRecovery(s.store)
			if err != nil {
				t.Fatal(err)
			}
			allow := installDBFailureTrigger(t, s.store, dbFailureTrigger{name: "deny_route", table: "replicas", event: "UPDATE", condition: fault})
			lifecycle.RecoverProcesses(s.store, mgr, px, 32, false, "multiplex", nil, inputs)
			allow()
			check := func(desired, url string) {
				t.Helper()
				routes, err := s.store.ListRoutableReplicas()
				if err != nil || len(routes) != 1 {
					t.Fatalf("routes=%v err=%v", routes, err)
				}
				if r := routes[0].Replica; r.DesiredState != desired || r.EndpointURL != url {
					t.Errorf("want %s at %s, got %s at %s", desired, url, r.DesiredState, r.EndpointURL)
				}
			}
			check("draining", oldURL)
			syncer := proxy.NewPoolSyncer(px, s.store, drainTransport{}, slog.Default(), false)
			syncer.SetReplicaValidator(func(_ context.Context, rr db.RoutableReplica, _ http.RoundTripper) error {
				if rr.Replica.EndpointURL != liveURL {
					return errors.New("expired worker token")
				}
				return nil
			})
			syncer.RunOnce(context.Background())
			if url := px.ReplicaTargetURL(app.Slug, 0); url != "" {
				t.Fatalf("expected sync to drop unconfirmed route, got %q", url)
			}
			watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 5}, mgr, px, s.store, nil)
			watcher.RunOnce()
			check("running", liveURL)
			syncer.RunOnce(context.Background())
			if url := px.ReplicaTargetURL(app.Slug, 0); url != liveURL || px.IsDraining(app.Slug, 0) {
				t.Fatalf("expected recovered route, got %q draining=%t", url, px.IsDraining(app.Slug, 0))
			}
		})
	}
}

func TestScaleDownRemoteRecoveryAfterInterruptedRepair(t *testing.T) {
	for _, rolled := range []bool{false, true} {
		t.Run(fmt.Sprintf("rolled=%t", rolled), func(t *testing.T) { testInterruptedRemoteShrink(t, rolled, false) })
	}
}

func TestWarmShrinkRemoteRecoveryAfterInterruptedPark(t *testing.T) {
	testInterruptedRemoteShrink(t, false, true)
}

func testInterruptedRemoteShrink(t *testing.T, rolled, idle bool) {
	s, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{MaxReplicas: 8})
	rt.serveTraffic = true
	rt.provider = "remote_docker"
	app := createGenerationTestApp(t, store, "remote-shrink", 2, 16)
	t.Cleanup(func() { s.Close(); _ = mgr.Stop(app.Slug) })
	if rec := deployBareGeneration(t, s, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	app = enablePoolAutoscale(t, s, app.ID)
	survivor, ok := mgr.GetReplica(app.Slug, 0)
	if !ok {
		t.Fatal("missing survivor")
	}
	victim, ok := mgr.GetReplica(app.Slug, 1)
	if !ok {
		t.Fatal("missing worker to shrink")
	}
	for _, w := range []*process.ProcessInfo{survivor, victim} {
		if err := store.UpsertWorker(db.Worker{NodeID: w.WorkerID, AdvertiseAddr: "worker-" + w.WorkerID + ":8443", Tier: w.Tier, Status: "up"}); err != nil {
			t.Fatal(err)
		}
	}
	if rolled {
		dep, err := store.GetServingDeployment(app.ID)
		if err != nil {
			t.Fatal(err)
		}
		activation := seedClaimedActivation(t, store, app)
		if err := s.persistActivationReplica(app, dep, &deploy.Result{Index: 1, PID: victim.PID, Port: victim.Port, Provider: victim.Provider, Tier: victim.Tier, EndpointURL: victim.EndpointURL, WorkerID: victim.WorkerID}, activation); err != nil {
			t.Fatal(err)
		}
		if err := store.FinishScheduleActivation(activation.ID, "succeeded", "", time.Now(), true); err != nil {
			t.Fatal(err)
		}
	}
	allowResize := installDBFailureTrigger(t, store, dbFailureTrigger{
		name: "reject_resize", table: "apps", event: "UPDATE", condition: "NEW.replicas < OLD.replicas",
	})
	allowRepair := installDBFailureTrigger(t, store, dbFailureTrigger{
		name: "reject_repair", table: "replicas", event: "UPDATE", condition: "NEW.status = 'stopped'",
	})
	var changed bool
	var err error
	if idle {
		s.SetCluster("owner")
		changed, err = s.WarmShrink(app.Slug, 1, 30*time.Second)
	} else {
		changed, err = s.ScaleDown(app, 0)
	}
	s.Close()
	allowResize()
	allowRepair()
	if changed || err == nil || !strings.Contains(err.Error(), "record stopped replica") {
		t.Fatalf("expected both writes to fail, got changed=%v err=%v", changed, err)
	}
	if _, ok := mgr.GetReplica(app.Slug, 1); ok {
		t.Fatal("worker never stopped")
	}

	inv := &shrinkInventory{Runtime: rt, done: make(chan struct{}), survivor: process.InventoryItem{
		Running: true, WorkerID: survivor.WorkerID, URL: survivor.EndpointURL, ContainerID: "survivor",
		Labels: map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: fmt.Sprint(survivor.DeploymentID)},
	}}
	defer close(inv.done)
	recovered := process.NewManager(t.TempDir(), &autoscaleInventory{inv, victim.WorkerID})
	px := proxy.New()
	inputs, err := lifecycle.PrepareRecovery(store)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.RecoverProcesses(store, recovered, px, 32, false, "multiplex", nil, inputs)
	restarted := NewStandalone(s.cfg, store, recovered, px)
	defer restarted.Close()
	runScaleRecoveryWatcher(t, restarted, app)
	rows, err := store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	worker, ok := recovered.GetReplica(app.Slug, 1)
	if !ok || worker.WorkerID == victim.WorkerID || px.ReplicaTargetURL(app.Slug, 1) == "" || rows[1].DesiredState != "running" {
		t.Errorf("missing replacement after watcher: app=%s slot=%s/%s managed=%t counts=%v", autoscaleSnapshot(t, restarted, app.ID).Status, rows[1].Status, rows[1].DesiredState, ok, px.ReplicaSessionCounts(app.Slug))
	}
	runAutoscaleScan(t, restarted, nil)
	if got := autoscaleSnapshot(t, restarted, app.ID); got.Replicas != 1 || got.LastAutoscaleAt == 0 || px.ReplicaTargetURL(app.Slug, 0) != survivor.EndpointURL {
		t.Fatalf("next scan: replicas=%d cooldown=%d survivor=%q", got.Replicas, got.LastAutoscaleAt, px.ReplicaTargetURL(app.Slug, 0))
	}
}

func TestScaleDown_PersistFailureRetriesInterruptedRepair(t *testing.T) {
	s, app := newAutoscaleScanPool(t, 2)
	defer s.Close()
	app = enablePoolAutoscale(t, s, app.ID)
	allowResize := installDBFailureTrigger(t, s.store, dbFailureTrigger{
		name: "reject_resize", table: "apps", event: "UPDATE", condition: "NEW.replicas < OLD.replicas",
	})
	allowRepair := installDBFailureTrigger(t, s.store, dbFailureTrigger{
		name: "reject_repair", table: "replicas", event: "UPDATE", condition: "NEW.status = 'stopped'",
	})
	if changed, err := s.ScaleDown(app, 0); changed || err == nil || !strings.Contains(err.Error(), "record stopped replica") {
		t.Fatalf("expected both writes to fail, got changed=%v err=%v", changed, err)
	}
	done := make(chan struct{})
	go func() { s.generationWG.Wait(); close(done) }()
	// Another resize can be between reading the victim and marking it draining.
	// A delayed repair must not change its runtime identity under that lock.
	release := s.acquireDeployLock(app.Slug)
	allowResize()
	allowRepair()
	select {
	case <-done:
		release()
		t.Fatal("repair bypassed the lifecycle lock")
	case <-time.After(1500 * time.Millisecond):
		release()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("repair did not finish after the database recovered")
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("read interrupted shrink: %d rows, err=%v", len(rows), err)
	}
	if rows[1].Status != "stopped" || rows[1].DesiredState != "running" {
		t.Fatalf("after database recovery: %s/%s, want stopped/running", rows[1].Status, rows[1].DesiredState)
	}
}

func TestScaleDown_PersistFailureKeepsWarmIntentAtShutdown(t *testing.T) {
	s, app, _ := newWarmExpandServer(t, "demo", 2, []int{1}, nil)
	app = enableWarmRetirement(t, s, app.ID)
	installDBFailureTrigger(t, s.store, dbFailureTrigger{
		name: "reject_removal", table: "replicas", event: "DELETE", condition: "OLD.idx = 1",
	})
	installDBFailureTrigger(t, s.store, dbFailureTrigger{
		name: "reject_cleanup", table: "replicas", event: "UPDATE", condition: "NEW.pid IS NULL AND OLD.idx = 1",
	})
	changed, err := s.RetireWarmReplica(app)
	s.Close()
	if changed || err == nil || !strings.Contains(err.Error(), "record stopped replica") {
		t.Fatalf("expected rejected retirement and cleanup, got changed=%v err=%v", changed, err)
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("read interrupted retirement: %d rows, err=%v", len(rows), err)
	}
	if rows[1].DesiredState != db.ReplicaDesiredWarm {
		t.Fatalf("intent left for startup recovery = %q, want warm", rows[1].DesiredState)
	}
}

func TestScaleDown_PersistFailurePreservesWarmPlacement(t *testing.T) {
	for _, fault := range []dbFailureTrigger{
		{name: "reject_placement", table: "apps", event: "UPDATE", condition: "NEW.replica_placement <> OLD.replica_placement"},
		{name: "reject_delete", table: "replicas", event: "DELETE", condition: "OLD.idx = 1"},
	} {
		t.Run(fault.name, func(t *testing.T) {
			s, app, rt := newWarmExpandServer(t, "demo", 2, []int{1}, nil)
			s.cfg.Runtime.Tiers = []config.TierConfig{{Name: "local", Runtime: "native"}}
			if err := s.store.SetAppPlacement(app.ID, `{"local":2}`, 2); err != nil {
				t.Fatal(err)
			}
			app = enableWarmRetirement(t, s, app.ID)
			removeFault := installDBFailureTrigger(t, s.store, fault)
			if changed, err := s.RetireWarmReplica(app); changed || err == nil || !strings.Contains(err.Error(), "injected checkpoint failure") {
				t.Fatalf("expected rejected retirement, got changed=%v err=%v", changed, err)
			}
			removeFault()
			got := autoscaleSnapshot(t, s, app.ID)
			if got.Replicas != 2 || got.PlacementMap()["local"] != 2 {
				t.Fatalf("partial shrink: replicas=%d placement=%s", got.Replicas, got.ReplicaPlacement)
			}
			rows, err := s.store.ListReplicas(app.ID)
			if err != nil || len(rows) != 2 || rows[1].Status != "stopped" || rows[1].DesiredState != db.ReplicaDesiredWarm {
				t.Fatalf("parked slot lost: rows=%+v err=%v", rows, err)
			}
			runAutoscaleScan(t, s, nil)
			got = autoscaleSnapshot(t, s, app.ID)
			if got.Replicas != 1 || got.PlacementMap()["local"] != 1 || len(rt.boosted()) != 0 {
				t.Fatalf("retry: replicas=%d placement=%s boots=%v", got.Replicas, got.ReplicaPlacement, rt.boosted())
			}
		})
	}
}

// TestScaleDown_StopFailureKeepsStateIntact proves that when stopping the victim
// replica fails for a reason other than a benign already-gone entry (e.g. a
// remote worker rejects the SIGTERM), ScaleDown aborts and leaves all state
// intact: it returns an error, does not shrink the proxy pool, does not delete
// the replica row, does not decrement the count, and clears the drain flag it
// optimistically set so the still-running replica resumes full service. Without
// this guard a stop failure would orphan a running replica while the control
// plane believes capacity was removed.
func TestScaleDown_StopFailureKeepsStateIntact(t *testing.T) {
	for _, desired := range []string{"running", "draining", db.ReplicaDesiredWarm} {
		t.Run(desired, func(t *testing.T) {
			testScaleDownStopFailure(t, desired)
		})
	}
}

func testScaleDownStopFailure(t *testing.T, desired string) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)

	if err := srv.store.SetReplicaDesiredState(app.ID, 1, desired); err != nil {
		t.Fatal(err)
	}

	// Register a runtime that fails to stop, and start the victim (index 1) on
	// its tier so Manager.StopReplica dispatches to it and returns a real error.
	srv.manager.RegisterRuntime("failstop", &stopFailRuntime{})
	if _, err := srv.manager.Start(process.StartParams{
		Slug: "demo", Index: 1, Tier: "failstop", Dir: t.TempDir(),
		Command: []string{"sleep", "30"}, Port: 19700,
	}); err != nil {
		t.Fatalf("seed victim process: %v", err)
	}

	// Give the proxy a live backend at the victim slot so the drain mark and its
	// rollback are observable.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()
	srv.proxy.SetPoolSize("demo", 2)
	if err := srv.proxy.RegisterReplica("demo", 1, backend.URL, nil, 0); err != nil {
		t.Fatalf("register victim backend: %v", err)
	}

	scaled, err := srv.ScaleDown(app, 100*time.Millisecond)
	if err == nil {
		t.Fatal("ScaleDown returned nil error despite the stop failing")
	}
	if scaled {
		t.Error("ScaleDown reported success despite the stop failing")
	}
	if errors.Is(err, process.ErrReplicaNotFound) {
		t.Errorf("stop failure surfaced as ErrReplicaNotFound (benign); want a real error: %v", err)
	}
	// Proxy pool must not shrink: the replica is still running.
	if got := srv.proxy.ReplicaSessionCounts("demo"); len(got) != 2 {
		t.Errorf("proxy pool shrank to %d slots after a failed stop; want 2 untouched", len(got))
	}
	// Drain flag must be cleared so the surviving replica is back in rotation.
	if srv.proxy.IsDraining("demo", 1) {
		t.Error("victim slot left draining after the scale-down aborted")
	}
	// Replica row must survive and the count stay at 2.
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("app replica count = %d after a failed stop; want 2 untouched", got.Replicas)
	}
	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if desired == "draining" {
		desired = "running"
	}
	if len(reps) != 2 || reps[1].Index != 1 {
		t.Fatal("lost replica 1 after a failed stop")
	}
	if reps[1].DesiredState != desired {
		t.Errorf("expected replica 1 restored to %s after failed stop, got %s", desired, reps[1].DesiredState)
	}
}

// TestScaleDown_ForceStopsAfterGraceWithActiveSessions proves the drain is
// deadline-bounded: when a sticky session never finishes, ScaleDown still
// completes after the grace period rather than blocking forever. This is the
// guarantee that keeps the autoscale controller from stalling under sustained
// long-lived sessions.
func TestScaleDown_ForceStopsAfterGraceWithActiveSessions(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)

	// A backend that blocks until released, holding one active connection open
	// on the victim slot so the drain can never reach zero on its own.
	release := make(chan struct{})
	var once sync.Once
	releaseOnce := func() { once.Do(func() { close(release) }) }
	defer releaseOnce()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer backend.Close()

	srv.proxy.SetPoolSize("demo", 2)
	if err := srv.proxy.RegisterReplica("demo", 1, backend.URL, nil, 0); err != nil {
		t.Fatalf("register victim backend: %v", err)
	}

	// Pin a sticky request to the victim so its activeConns stays at 1.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/app/demo/", nil)
		req.AddCookie(&http.Cookie{Name: "shinyhub_rep_demo", Value: "1"})
		srv.proxy.ServeHTTP(httptest.NewRecorder(), req)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c := srv.proxy.ReplicaSessionCounts("demo")
		if len(c) == 2 && c[1] >= 1 {
			break
		}
		if !time.Now().Before(deadline) {
			releaseOnce()
			wg.Wait()
			t.Fatalf("victim slot never registered an active session: %v", c)
		}
		time.Sleep(5 * time.Millisecond)
	}

	grace := 150 * time.Millisecond
	start := time.Now()
	scaled, err := srv.ScaleDown(app, grace)
	elapsed := time.Since(start)
	if err != nil {
		releaseOnce()
		wg.Wait()
		t.Fatalf("ScaleDown: %v", err)
	}
	if !scaled {
		releaseOnce()
		wg.Wait()
		t.Fatal("ScaleDown reported no change despite a 2-replica app")
	}
	if elapsed < grace {
		t.Errorf("ScaleDown returned in %s, before the %s grace elapsed", elapsed, grace)
	}
	if elapsed > grace+2*time.Second {
		t.Errorf("ScaleDown took %s; it must be bounded near the %s grace, not block on the stuck session", elapsed, grace)
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 1 {
		t.Errorf("app replica count = %d after force scale-down; want 1", got.Replicas)
	}

	releaseOnce()
	wg.Wait()
}

// TestScaleDown_SkipsNonRunningApp proves ScaleDown honours a concurrent
// stop/delete: it must not mutate the DB or fabricate a proxy pool for an app
// the operator has torn down.
func TestScaleDown_SkipsNonRunningApp(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)
	if err := srv.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "demo", Status: "stopped"}); err != nil {
		t.Fatal(err)
	}

	scaled, err := srv.ScaleDown(app, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("ScaleDown: %v", err)
	}
	if scaled {
		t.Error("ScaleDown acted on a stopped app")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("replica count changed to %d for a stopped app; want 2 untouched", got.Replicas)
	}
	if srv.proxy.HasLiveReplica("demo") {
		t.Error("ScaleDown fabricated a proxy pool for a stopped app")
	}
}

// TestScaleDown_RefusesBelowOne proves ScaleDown will not drop the last replica:
// a single-replica app is left untouched.
func TestScaleDown_RefusesBelowOne(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 1, cfg)

	scaled, err := srv.ScaleDown(app, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("ScaleDown: %v", err)
	}
	if scaled {
		t.Error("ScaleDown removed the last replica; the floor is 1")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 1 {
		t.Errorf("replica count changed to %d at the floor; want 1", got.Replicas)
	}
}

// TestScaleDown_RefusesBelowMinWarmReplicas proves ScaleDown treats
// min_warm_replicas as an additional lower bound above the autoscale floor.
// An app at exactly its min_warm_replicas floor must never be shrunk further.
func TestScaleDown_RefusesBelowMinWarmReplicas(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	// Two replicas, min_warm_replicas=2 => floor is 2; ScaleDown must refuse.
	srv, app := newAutoscalePool(t, "demo", 2, cfg)
	if err := srv.store.UpdateAppMinWarmReplicas(app.ID, 2); err != nil {
		t.Fatalf("UpdateAppMinWarmReplicas: %v", err)
	}
	app = autoscaleSnapshot(t, srv, app.ID)

	scaled, err := srv.ScaleDown(app, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("ScaleDown: %v", err)
	}
	if scaled {
		t.Error("ScaleDown removed a replica below min_warm_replicas=2; want refused")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("replica count changed to %d; want 2 (min_warm floor)", got.Replicas)
	}
}

// TestScaleDown_AllowedAboveMinWarmFloor proves ScaleDown allows one removal
// when replicas > min_warm_replicas, then refuses the second attempt (now at the
// floor). This validates the "allowed once then refused" behavior.
func TestScaleDown_AllowedAboveMinWarmFloor(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	// Three replicas, min_warm_replicas=2 => first ScaleDown => 2; second refused.
	srv, app := newAutoscalePool(t, "demo", 3, cfg)
	if err := srv.store.UpdateAppMinWarmReplicas(app.ID, 2); err != nil {
		t.Fatalf("UpdateAppMinWarmReplicas: %v", err)
	}
	app = autoscaleSnapshot(t, srv, app.ID)

	// Start a real process at index 2 (the victim) so StopReplica succeeds.
	if _, err := srv.manager.Start(process.StartParams{
		Slug: "demo", Index: 2, Dir: t.TempDir(),
		Command: []string{"sleep", "30"}, Port: 19900,
	}); err != nil {
		t.Fatalf("seed victim process: %v", err)
	}
	srv.proxy.SetPoolSize("demo", 3)

	scaled, err := srv.ScaleDown(app, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("first ScaleDown: %v", err)
	}
	if !scaled {
		t.Fatal("first ScaleDown refused; want true (3 > min_warm_replicas=2)")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("replica count = %d after first ScaleDown; want 2", got.Replicas)
	}

	// Second ScaleDown: app is now at floor 2; must be refused.
	scaled, err = srv.ScaleDown(got, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("second ScaleDown: %v", err)
	}
	if scaled {
		t.Error("second ScaleDown succeeded; want refused (at min_warm floor 2)")
	}
	got, _ = srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("replica count = %d after second ScaleDown; want 2 (floor)", got.Replicas)
	}
}

// TestScaleDown_MinWarmBeatsAutoscaleMin proves that when both autoscale and
// min_warm_replicas are configured, the effective floor is max(autoscale_min,
// min_warm). An app with autoscale_min=1 and min_warm=2 must refuse at 2.
func TestScaleDown_MinWarmBeatsAutoscaleMin(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)
	if err := srv.store.SetAppAutoscale(db.SetAppAutoscaleParams{
		AppID: app.ID, Enabled: true, MinReplicas: 1, MaxReplicas: 8, Target: 0.8,
	}); err != nil {
		t.Fatalf("SetAppAutoscale: %v", err)
	}
	if err := srv.store.UpdateAppMinWarmReplicas(app.ID, 2); err != nil {
		t.Fatalf("UpdateAppMinWarmReplicas: %v", err)
	}
	app = autoscaleSnapshot(t, srv, app.ID)

	// With autoscale_min=1, the old code would allow removal (floor was 1).
	// With min_warm=2 the effective floor is 2; must be refused.
	scaled, err := srv.ScaleDown(app, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("ScaleDown: %v", err)
	}
	if scaled {
		t.Error("ScaleDown succeeded despite min_warm_replicas=2 floor; want refused")
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("replica count = %d; want 2 (min_warm floor beats autoscale_min=1)", got.Replicas)
	}
}

// A step restores all parked slots before any trailing index can be
// added. The reported count must match the configured pool size.
func TestScaleUp_DefragmentsWarmPoolBeforeAdding(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	// App: 3 configured replicas; index 0 running, indices 1+2 warm (stopped/warm).
	srv, app, rt := newWarmExpandServer(t, "demo", 3, []int{1, 2}, nil)
	app = enablePoolAutoscale(t, srv, app.ID)
	srv.proxy.SetPoolSize("demo", 3)

	// ScaleUp must boot the warm victims (indices 1 and 2) and NOT add index 3.
	size, err := srv.ScaleUp(app)
	if err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}
	if size != 3 {
		t.Fatalf("ScaleUp reported size %d, want 3", size)
	}

	// Exactly 2 boots (indices 1 and 2), NOT a new trailing index 3.
	if booted := rt.boosted(); len(booted) != 2 {
		t.Errorf("ScaleUp booted %d replicas; want 2 (the warm victims, not a new index 3)", len(booted))
	}

	// app.Replicas must remain 3 (no new index was added; pool was defragmented).
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 3 {
		t.Errorf("app.Replicas = %d; want 3 (defrag restores warm rows, does not add)", got.Replicas)
	}

	// Both warm rows must now be running/running (no row left desired_state=warm
	// with a lower index than a running row - contiguity pinned).
	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reps {
		if r.DesiredState == db.ReplicaDesiredWarm && r.Status == "stopped" {
			t.Errorf("replica %d still warm/stopped after ScaleUp defrag; want running/running", r.Index)
		}
	}
}

// TestScaleUp_NoWarmRowsAddsNewIndex pins the existing behavior: when the pool
// has no warm rows, ScaleUp boots a new trailing index as before.
func TestScaleUp_NoWarmRowsAddsNewIndex(t *testing.T) {
	cfg := &config.Config{}
	cfg.Runtime.MaxReplicas = 8
	srv, app := newAutoscalePool(t, "demo", 2, cfg)

	var bootedIndex = -1
	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		bootedIndex = index
		return recordTestReplicaStart(p, deploy.Result{
			Index:       index,
			PID:         4242,
			Port:        9100 + index,
			Provider:    "native",
			Tier:        "default",
			EndpointURL: "http://127.0.0.1:9100",
		})
	}
	srv.proxy.SetPoolSize("demo", 2)

	size, err := srv.ScaleUp(app)
	if err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}
	if size != 3 {
		t.Fatalf("ScaleUp reported size %d, want 3", size)
	}
	// No warm rows => new trailing index 2 booted.
	if bootedIndex != 2 {
		t.Errorf("ScaleUp booted index %d; want trailing index 2 (no warm rows)", bootedIndex)
	}
	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 3 {
		t.Errorf("app.Replicas = %d; want 3", got.Replicas)
	}
}
