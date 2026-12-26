package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/autoscale"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/upgrade"
)

// recordingRuntime wraps any Runtime and records the PID of every SIGTERM
// delivered via Signal. Calls are serialized by mu so the slice is safe to
// read from the test goroutine after WarmShrink returns.
type recordingRuntime struct {
	inner process.Runtime
	mu    sync.Mutex
	pids  []int // PIDs in the order Signal was called
}

func (r *recordingRuntime) Signal(h process.RunHandle, sig syscall.Signal) error {
	if sig == syscall.SIGTERM {
		r.mu.Lock()
		r.pids = append(r.pids, h.PID)
		r.mu.Unlock()
	}
	return r.inner.Signal(h, sig)
}
func (r *recordingRuntime) Start(ctx context.Context, p process.StartParams, w io.Writer) (process.ReplicaEndpoint, error) {
	return r.inner.Start(ctx, p, w)
}
func (r *recordingRuntime) Wait(ctx context.Context, h process.RunHandle) error {
	return r.inner.Wait(ctx, h)
}
func (r *recordingRuntime) Stats(ctx context.Context, h process.RunHandle) (*float64, uint64, error) {
	return r.inner.Stats(ctx, h)
}
func (r *recordingRuntime) RunOnce(ctx context.Context, p process.StartParams, w io.Writer) (process.ExitInfo, error) {
	return r.inner.RunOnce(ctx, p, w)
}
func (r *recordingRuntime) HostPreparesDeps() bool    { return r.inner.HostPreparesDeps() }
func (r *recordingRuntime) AppBindHost() string       { return r.inner.AppBindHost() }
func (r *recordingRuntime) HostProvidesAppData() bool { return r.inner.HostProvidesAppData() }

// stoppedPIDs returns the recorded PIDs, safe to call after WarmShrink returns.
func (r *recordingRuntime) stoppedPIDs() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.pids))
	copy(out, r.pids)
	return out
}

// Use a real manager entry and its matching durable identity for drain and
// rollback tests. The floor worker is outside the operation.
func newIdlePool(t *testing.T, rt process.Runtime) (*Server, *db.App, *process.ProcessInfo) {
	t.Helper()
	s, app := newScaleTestServer(t, "idle", 2, &config.Config{})
	s.SetCluster("owner")
	s.manager.RegisterRuntime("default", rt)
	t.Cleanup(func() { s.Close(); _ = s.manager.Stop(app.Slug) })
	dep, err := s.store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.manager.Start(process.StartParams{
		Slug: app.Slug, AppID: app.ID, DeploymentID: dep.ID, Index: 1, Tier: "default",
		Dir: dep.BundleDir, Command: []string{"sleep", "60"}, Port: 19302,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.proxy.SetPoolSize(app.Slug, 2)
	startIdleWorker(t, s, app, 0)
	if err := s.proxy.RegisterReplica(app.Slug, 1, info.EndpointURL, nil, dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, Status: "running", DesiredState: "running", PID: &info.PID, Port: &info.Port,
		WorkerID: info.WorkerID, Provider: info.Provider, Tier: info.Tier, DeploymentID: &dep.ID, EndpointURL: info.EndpointURL,
	}); err != nil {
		t.Fatal(err)
	}
	return s, app, info
}

func TestWarmShrinkReportsPartialParking(t *testing.T) {
	s, app := newAutoscaleScanPool(t, 3)
	t.Cleanup(s.Close)
	for i := range app.Replicas {
		startIdleWorker(t, s, app, i)
	}
	allow := installDBFailureTrigger(t, s.store, dbFailureTrigger{
		name: "deny_second_drain", table: "replicas", event: "UPDATE",
		condition: "NEW.idx=1 AND NEW.desired_state='draining'",
	})
	changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second)
	allow()
	if err == nil || !strings.Contains(err.Error(), "injected checkpoint failure") {
		t.Fatalf("expected second drain to fail, got %v", err)
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 3 || rows[2].DesiredState != db.ReplicaDesiredWarm || rows[1].DesiredState != "running" {
		t.Fatalf("expected one parked worker after partial failure, got %v, %v", rows, err)
	}
	if !changed {
		t.Fatal("shrink did not report the parked worker")
	}
}

// A peer can accept a session between the idle check and the drain.
func TestWarmShrinkRejectedDrainKeepsServing(t *testing.T) {
	for _, freeze := range []bool{false, true} {
		t.Run(fmt.Sprintf("freeze=%t", freeze), func(t *testing.T) {
			var rt process.Runtime = process.NewNativeRuntime()
			if freeze {
				rt = &retirementSnapshotter{NativeRuntime: process.NewNativeRuntime()}
			}
			s, app, info := newIdlePool(t, rt)
			peer := &Server{proxy: proxy.New()}
			peer.proxy.SetPoolSize(app.Slug, 2)
			peer.proxy.SetPoolAppID(app.Slug, app.ID)
			syncer := proxy.NewPoolSyncer(peer.proxy, s.store, drainTransport{}, slog.Default(), false)
			syncer.RunOnce(t.Context())
			conn, check := resizeSession(t, peer, app.Slug, 1)
			endpoint := peer.proxy.ReplicaTargetURL(app.Slug, 1)
			if err := s.proxy.RegisterReplica(app.Slug, 1, endpoint, nil, info.DeploymentID); err != nil {
				t.Fatal(err)
			}
			if err := s.store.UpdateReplicaEndpoint(app.ID, 1, endpoint); err != nil {
				t.Fatal(err)
			}
			flush := func() {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				proxy.NewSessionReporter(peer.proxy, s.store, "peer", nil).Run(ctx)
			}
			flush()
			if s.clusteredFleetWait(app.ID, 1)() {
				t.Fatal("missing peer session")
			}
			allow := installDBFailureTrigger(t, s.store, dbFailureTrigger{name: "deny_idle_drain", table: "replicas", event: "UPDATE", condition: "NEW.idx=1 AND NEW.desired_state='draining'"})
			changed, err := s.WarmShrink(app.Slug, 1, 50*time.Millisecond)
			allow()
			if changed || err == nil || !strings.Contains(err.Error(), "injected checkpoint failure") {
				t.Errorf("rejected drain: changed=%v err=%v", changed, err)
			}
			worker, ok := s.manager.GetReplica(app.Slug, 1)
			if !ok || worker.Status != process.StatusRunning || worker.PID != info.PID {
				t.Errorf("worker changed with active peer session: %+v", worker)
			}
			if s.proxy.ReplicaTargetURL(app.Slug, 1) != endpoint || s.proxy.IsDraining(app.Slug, 1) {
				t.Error("owner route lost")
			}
			rows, err := s.store.ListReplicas(app.ID)
			if err != nil || len(rows) != 2 || rows[1].Status != "running" || rows[1].DesiredState != "running" {
				t.Fatalf("replica no longer serving: rows=%+v err=%v", rows, err)
			}
			syncer.RunOnce(t.Context())
			check()
			done := make(chan error, 1)
			go func() {
				changed, err := s.WarmShrink(app.Slug, 1, 5*time.Second)
				if err == nil && !changed {
					err = errors.New("retry did not park a worker")
				}
				done <- err
			}()
			waitResize(t, func() bool { return s.proxy.IsDraining(app.Slug, 1) })
			syncer.RunOnce(t.Context())
			if !peer.proxy.IsDraining(app.Slug, 1) {
				t.Error("peer missed committed drain")
			}
			check()
			_ = conn.Close()
			waitResize(t, func() bool { return peer.proxy.ReplicaSessionCounts(app.Slug)[1] == 0 })
			flush()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("retry did not finish after peer drained")
			}
		})
	}
}

func TestWarmShrinkFailedParkRestoresCapacity(t *testing.T) {
	s, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{MaxReplicas: 8})
	rt.serveTraffic = true
	app := createGenerationTestApp(t, store, "park", 2, 16)
	t.Cleanup(func() { s.Close(); _ = mgr.Stop(app.Slug) })
	if rec := deployBareGeneration(t, s, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	app = enablePoolAutoscale(t, s, app.ID)
	victim, ok := mgr.GetReplica(app.Slug, 1)
	if !ok {
		t.Fatal("missing second worker")
	}
	allow := installDBFailureTrigger(t, store, dbFailureTrigger{name: "deny_park", table: "replicas", event: "UPDATE", condition: "NEW.desired_state='warm'"})
	if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); changed || err == nil || !strings.Contains(err.Error(), "injected checkpoint failure") {
		t.Fatalf("expected rejected park, got %v %v", changed, err)
	}
	allow()
	if _, ok := mgr.GetReplica(app.Slug, 1); ok {
		t.Fatal("worker never stopped")
	}
	runScaleRecoveryWatcher(t, s, app)
	worker, ok := mgr.GetReplica(app.Slug, 1)
	if !ok || worker.PID == victim.PID || worker.Status != process.StatusRunning || s.proxy.ReplicaTargetURL(app.Slug, 1) != worker.EndpointURL {
		t.Fatalf("watcher did not restore stopped worker: %+v", worker)
	}
}

func TestWarmShrinkFailedParkThawsWorker(t *testing.T) {
	rt := &retirementSnapshotter{NativeRuntime: process.NewNativeRuntime()}
	s, app, info := newIdlePool(t, rt)
	allow := installDBFailureTrigger(t, s.store, dbFailureTrigger{name: "deny_park", table: "replicas", event: "UPDATE", condition: "NEW.desired_state='warm'"})
	if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); changed || err == nil || !strings.Contains(err.Error(), "injected checkpoint failure") {
		t.Fatalf("expected rejected park, got %v %v", changed, err)
	}
	allow()
	worker, ok := s.manager.GetReplica(app.Slug, 1)
	if !ok || worker.PID != info.PID || worker.Status != process.StatusRunning || rt.resumes != 1 {
		t.Errorf("frozen worker not restored: %+v resumes=%d", worker, rt.resumes)
	}
	if s.proxy.ReplicaTargetURL(app.Slug, 1) != info.EndpointURL || s.proxy.IsDraining(app.Slug, 1) {
		t.Error("original route not restored")
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 || rows[1].Status != "running" || rows[1].DesiredState != "running" {
		t.Errorf("serving intent not restored: %v %v", rows, err)
	}
}

func TestWarmShrinkPreservesReplacementDuringStop(t *testing.T) {
	rt := newDrainingCheckRuntime()
	s, app, _ := newIdlePool(t, rt)
	const replacement = "http://127.0.0.1:19303"
	rt.onSignal = func() {
		if err := s.store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 1, Status: "running", DesiredState: "running", WorkerID: "replacement", EndpointURL: replacement}); err != nil {
			t.Fatal(err)
		}
		if err := s.proxy.RegisterReplica(app.Slug, 1, replacement, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); changed || err == nil {
		t.Errorf("stale shrink succeeded: %v %v", changed, err)
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 || rows[1].WorkerID != "replacement" || rows[1].Status != "running" || s.proxy.ReplicaTargetURL(app.Slug, 1) != replacement {
		t.Errorf("replacement lost: %v %v route=%q", rows, err, s.proxy.ReplicaTargetURL(app.Slug, 1))
	}
}

// Signal delivery does not prove that the worker has exited.
type lateParkExit struct {
	*drainingCheckRuntime
	offline   bool
	signalled chan struct{}
}

func (r lateParkExit) Signal(process.RunHandle, syscall.Signal) error {
	select {
	case <-r.signalled:
	default:
		close(r.signalled)
	}
	return nil
}

func (r lateParkExit) Wait(ctx context.Context, h process.RunHandle) error {
	if r.offline {
		<-r.signalled
		select {
		case <-r.exited:
			return nil
		default:
			return errors.New("worker unreachable")
		}
	}
	return r.drainingCheckRuntime.Wait(ctx, h)
}

func TestWarmShrinkWaitsForExitProof(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(fmt.Sprintf("offline=%t", offline), func(t *testing.T) {
			rt := lateParkExit{newDrainingCheckRuntime(), offline, make(chan struct{})}
			s, app, info := newIdlePool(t, rt)
			s.manager.SetStopGrace(10 * time.Millisecond)
			t.Cleanup(func() { rt.exitOnce.Do(func() { close(rt.exited) }) })
			if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); changed || !errors.Is(err, process.ErrStopUnconfirmed) {
				t.Fatalf("expected unconfirmed stop, got %v %v", changed, err)
			}
			watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 5}, s.manager, s.proxy, s.store, nil)
			watcher.SetTryAppOperation(s.TryAcquireAppOperation)
			watcher.RunOnce()
			rows, err := s.store.ListReplicas(app.ID)
			if err != nil || len(rows) != 2 {
				t.Fatalf("replicas: %v %v", rows, err)
			}
			if rows[1].DesiredState != "draining" || rows[1].WorkerID != info.WorkerID || !s.proxy.IsDraining(app.Slug, 1) {
				t.Errorf("unconfirmed stop: %s/%s draining=%t", rows[1].Status, rows[1].DesiredState, s.proxy.IsDraining(app.Slug, 1))
			}
			rt.exitOnce.Do(func() { close(rt.exited) })
			waitResize(t, func() bool {
				live, ok := s.manager.GetReplica(app.Slug, 1)
				return !ok || live.Status == process.StatusStopped
			})
			watcher.RunOnce()
			rows, err = s.store.ListReplicas(app.ID)
			if err != nil || len(rows) != 2 {
				t.Fatalf("replicas: %v %v", rows, err)
			}
			if rows[1].Status != "stopped" || rows[1].DesiredState != "running" || s.proxy.ReplicaTargetURL(app.Slug, 1) != "" {
				t.Errorf("after exit: %s/%s route=%q", rows[1].Status, rows[1].DesiredState, s.proxy.ReplicaTargetURL(app.Slug, 1))
			}
		})
	}
}

func TestWarmShrinkLeavesManualResizeAlone(t *testing.T) {
	s, app := newScaleTestServer(t, "idle", 2, &config.Config{})
	defer s.Close()
	if err := s.store.UpdateAppReplicas(app.ID, 1); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); changed || err != nil {
		t.Errorf("idle operation took over a manual shrink: %v %v", changed, err)
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 || rows[1].DesiredState != "running" {
		t.Errorf("manual retry lost its slot: rows=%v err=%v", rows, err)
	}
}

// TestWarmShrink_DrainsToFloor proves WarmShrink drains every running replica
// above the floor (indices 1 and 2) in descending index order, deregisters
// their proxy slots, marks the rows stopped/warm, leaves the floor replica
// untouched, does NOT change app.Replicas, and records exactly one audit event
// with the correct from/to values.
func TestWarmShrink_DrainsToFloor(t *testing.T) {
	srv, app := newScaleTestServer(t, "demo", 3, &config.Config{})

	// Replace the default tier's runtime with a recording wrapper so we can
	// observe the order in which StopReplica delivers SIGTERM.
	rec := &recordingRuntime{inner: process.NewNativeRuntime()}
	srv.manager.RegisterRuntime("default", rec)

	srv.proxy.SetPoolSize("demo", 3)
	startIdleWorker(t, srv, app, 0)
	for i := 0; i < 3; i++ {
		if err := srv.proxy.RegisterReplica("demo", i, "http://127.0.0.1:"+itoa10(9000+i), nil, 0); err != nil {
			t.Fatalf("register replica %d: %v", i, err)
		}
	}

	// Start real processes at victim indices and record their PIDs so we can
	// map recorded SIGTERM PIDs back to replica indices.
	pidToIndex := map[int]int{}
	for _, idx := range []int{1, 2} {
		info, err := srv.manager.Start(process.StartParams{
			Slug:    "demo",
			Index:   idx,
			Tier:    "default",
			Dir:     t.TempDir(),
			Command: []string{"sleep", "30"},
			Port:    19400 + idx,
		})
		if err != nil {
			t.Fatalf("seed process %d: %v", idx, err)
		}
		pidToIndex[info.PID] = idx
	}

	shrunk, err := srv.WarmShrink("demo", 1, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("WarmShrink: %v", err)
	}
	if !shrunk {
		t.Fatal("WarmShrink returned false; want true (2 victims above floor)")
	}

	// Descending stop order: index 2 must be stopped before index 1.
	stopped := rec.stoppedPIDs()
	var stoppedIndices []int
	for _, pid := range stopped {
		if idx, ok := pidToIndex[pid]; ok {
			stoppedIndices = append(stoppedIndices, idx)
		}
	}
	if len(stoppedIndices) != 2 {
		t.Fatalf("expected 2 stop calls; got %d (indices %v)", len(stoppedIndices), stoppedIndices)
	}
	if stoppedIndices[0] != 2 || stoppedIndices[1] != 1 {
		t.Errorf("stop order = %v; want [2 1] (descending)", stoppedIndices)
	}

	// app.Replicas must not change — warm state is runtime, not config.
	got, err := srv.store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Replicas != 3 {
		t.Errorf("app.Replicas = %d; want 3 (WarmShrink must not change configured capacity)", got.Replicas)
	}

	// Replica rows: victims stopped/warm, floor untouched.
	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reps {
		switch r.Index {
		case 0:
			if r.Status != "running" || r.DesiredState != "running" {
				t.Errorf("floor replica 0: status=%s desired_state=%s; want running/running", r.Status, r.DesiredState)
			}
		case 1, 2:
			if r.Status != "stopped" {
				t.Errorf("victim replica %d: status=%s; want stopped", r.Index, r.Status)
			}
			if r.DesiredState != db.ReplicaDesiredWarm {
				t.Errorf("victim replica %d: desired_state=%s; want %q", r.Index, r.DesiredState, db.ReplicaDesiredWarm)
			}
		}
	}

	// Proxy slots for victims must be deregistered.
	for _, idx := range []int{1, 2} {
		if url := srv.proxy.ReplicaTargetURL("demo", idx); url != "" {
			t.Errorf("proxy slot %d still has URL %q after WarmShrink; want empty", idx, url)
		}
	}
	// Floor slot must still be live.
	if url := srv.proxy.ReplicaTargetURL("demo", 0); url == "" {
		t.Errorf("proxy slot 0 deregistered; want it still live (floor)")
	}

	// One audit event with action warm_shrink and correct from/to.
	events, err := srv.store.ListAuditEvents("warm_shrink", 10, 0)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("audit events count = %d; want 1", len(events))
	}
	ev := events[0]
	if ev.ResourceType != "app" || ev.ResourceID != "demo" {
		t.Errorf("audit event resource = %s/%s; want app/demo", ev.ResourceType, ev.ResourceID)
	}
	if !strings.Contains(ev.Detail, `"from":3`) {
		t.Errorf("audit detail %q does not contain \"from\":3", ev.Detail)
	}
	if !strings.Contains(ev.Detail, `"to":1`) {
		t.Errorf("audit detail %q does not contain \"to\":1", ev.Detail)
	}
}

// TestWarmShrink_NothingAboveFloor proves WarmShrink returns (false, nil) and
// records no audit event when every running replica is already at or below the
// floor.
func TestWarmShrink_NothingAboveFloor(t *testing.T) {
	srv, _ := newScaleTestServer(t, "demo", 1, &config.Config{})
	srv.proxy.SetPoolSize("demo", 1)

	shrunk, err := srv.WarmShrink("demo", 1, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("WarmShrink: %v", err)
	}
	if shrunk {
		t.Error("WarmShrink returned true; want false (nothing above floor 1)")
	}

	events, err := srv.store.ListAuditEvents("warm_shrink", 10, 0)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("audit events = %d; want 0 (no-op must not audit)", len(events))
	}
}

// TestWarmShrink_FloorClampsToReplicas proves that a floor larger than the
// app's configured replica count is clamped to that count, making the call a
// no-op rather than stopping everything.
func TestWarmShrink_FloorClampsToReplicas(t *testing.T) {
	srv, _ := newScaleTestServer(t, "demo", 2, &config.Config{})
	srv.proxy.SetPoolSize("demo", 2)

	// Floor 5 > replicas 2 => effective floor = 2; no replica is above index 2.
	shrunk, err := srv.WarmShrink("demo", 5, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("WarmShrink: %v", err)
	}
	if shrunk {
		t.Error("WarmShrink returned true; want false (effective floor clamps to replica count)")
	}

	got, _ := srv.store.GetAppBySlug("demo")
	if got.Replicas != 2 {
		t.Errorf("app.Replicas = %d; want 2 untouched", got.Replicas)
	}
}

// TestWarmShrink_SkipsAlreadyStoppedVictims proves that a replica already
// stopped/warm from a prior shrink cycle is not touched again: WarmShrink only
// drains and stops replicas that are currently running above the floor.
func TestWarmShrink_SkipsAlreadyStoppedVictims(t *testing.T) {
	srv, app := newScaleTestServer(t, "demo", 3, &config.Config{})

	// Override row 1 to stopped/warm to simulate a prior shrink cycle.
	if err := srv.store.UpsertReplica(db.UpsertReplicaParams{
		AppID:        app.ID,
		Index:        1,
		Status:       "stopped",
		DesiredState: db.ReplicaDesiredWarm,
	}); err != nil {
		t.Fatalf("seed stopped/warm replica 1: %v", err)
	}

	srv.proxy.SetPoolSize("demo", 3)
	startIdleWorker(t, srv, app, 0)
	// Only register live backends for the floor (0) and the running victim (2).
	// Index 1 is already stopped so it has no backend.
	for _, idx := range []int{0, 2} {
		if err := srv.proxy.RegisterReplica("demo", idx, "http://127.0.0.1:"+itoa10(9000+idx), nil, 0); err != nil {
			t.Fatalf("register replica %d: %v", idx, err)
		}
	}
	if _, err := srv.manager.Start(process.StartParams{
		Slug: "demo", Index: 2, Dir: t.TempDir(),
		Command: []string{"sleep", "30"}, Port: 19200,
	}); err != nil {
		t.Fatalf("seed process 2: %v", err)
	}

	shrunk, err := srv.WarmShrink("demo", 1, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("WarmShrink: %v", err)
	}
	if !shrunk {
		t.Fatal("WarmShrink returned false; want true (index 2 is a running victim)")
	}

	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reps {
		switch r.Index {
		case 0:
			if r.Status != "running" || r.DesiredState != "running" {
				t.Errorf("floor replica 0: status=%s desired_state=%s; want running/running", r.Status, r.DesiredState)
			}
		case 1:
			// Must remain exactly as seeded (stopped/warm).
			if r.Status != "stopped" || r.DesiredState != db.ReplicaDesiredWarm {
				t.Errorf("replica 1: status=%s desired_state=%s; want stopped/%s (must not be re-touched)", r.Status, r.DesiredState, db.ReplicaDesiredWarm)
			}
		case 2:
			if r.Status != "stopped" || r.DesiredState != db.ReplicaDesiredWarm {
				t.Errorf("victim replica 2: status=%s desired_state=%s; want stopped/%s", r.Status, r.DesiredState, db.ReplicaDesiredWarm)
			}
		}
	}
}

// TestWarmShrink_HoldsDeployLock proves WarmShrink holds the per-slug deploy
// lock for the entire duration of the operation. A blocking drain stub keeps
// WarmShrink inside the lock; while blocked, TryLock must fail. After unblocking,
// TryLock must succeed.
func TestWarmShrink_HoldsDeployLock(t *testing.T) {
	srv, app := newScaleTestServer(t, "demo", 2, &config.Config{})

	// A drain-blocking runtime: Signal succeeds but the process never exits
	// until we close the unblock channel, so waitForDrain spins until grace.
	// We use a very short grace so the test does not stall, but we observe the
	// lock state before unblocking by intercepting Signal.
	signaled := make(chan struct{}, 1)
	unblock := make(chan struct{})

	blockingRT := &blockOnWaitRuntime{
		inner:    process.NewNativeRuntime(),
		signaled: signaled,
		unblock:  unblock,
	}
	srv.manager.RegisterRuntime("spy", blockingRT)

	// Start the victim on the spy tier.
	srv.proxy.SetPoolSize("demo", 2)
	startIdleWorker(t, srv, app, 0)
	if err := srv.proxy.RegisterReplica("demo", 1, "http://127.0.0.1:19302", nil, 0); err != nil {
		t.Fatalf("register replica 1: %v", err)
	}
	_, err := srv.manager.Start(process.StartParams{
		Slug: "demo", Index: 1, Tier: "spy", Dir: t.TempDir(),
		Command: []string{"sleep", "30"}, Port: 19302,
	})
	if err != nil {
		t.Fatalf("seed victim process: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Use a short grace so WarmShrink does not block forever after we
		// unblock the spy runtime.
		srv.WarmShrink("demo", 1, 50*time.Millisecond) //nolint:errcheck
	}()

	// Wait until Signal has been called (WarmShrink is inside waitForDrain,
	// holding the deploy lock).
	select {
	case <-signaled:
	case <-time.After(5 * time.Second):
		t.Fatal("WarmShrink never called Signal; lock observation window missed")
	}

	// Deploy lock must be held by WarmShrink right now.
	mu := srv.deployLockFor("demo")
	if mu.TryLock() {
		mu.Unlock()
		t.Error("TryLock succeeded while WarmShrink should be holding the deploy lock")
	}

	// Unblock the spy runtime so WarmShrink can finish.
	close(unblock)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WarmShrink goroutine did not finish within timeout")
	}

	// After completion the lock must be released.
	if !mu.TryLock() {
		t.Error("TryLock failed after WarmShrink completed; lock was not released")
	} else {
		mu.Unlock()
	}
}

// blockOnWaitRuntime wraps a real runtime but blocks Wait until unblock is
// closed. Signal sends on signaled (non-blocking, capacity 1) so the test can
// observe when Signal was called. This pins WarmShrink inside waitForDrain,
// ensuring the deploy lock is observable as held.
type blockOnWaitRuntime struct {
	inner    process.Runtime
	signaled chan<- struct{}
	unblock  <-chan struct{}
}

func (r *blockOnWaitRuntime) Signal(h process.RunHandle, sig syscall.Signal) error {
	err := r.inner.Signal(h, sig)
	// Non-blocking send: only the first SIGTERM notification matters.
	select {
	case r.signaled <- struct{}{}:
	default:
	}
	return err
}
func (r *blockOnWaitRuntime) Wait(ctx context.Context, h process.RunHandle) error {
	select {
	case <-r.unblock:
	case <-ctx.Done():
	}
	return r.inner.Wait(ctx, h)
}
func (r *blockOnWaitRuntime) Start(ctx context.Context, p process.StartParams, w io.Writer) (process.ReplicaEndpoint, error) {
	return r.inner.Start(ctx, p, w)
}
func (r *blockOnWaitRuntime) Stats(ctx context.Context, h process.RunHandle) (*float64, uint64, error) {
	return r.inner.Stats(ctx, h)
}
func (r *blockOnWaitRuntime) RunOnce(ctx context.Context, p process.StartParams, w io.Writer) (process.ExitInfo, error) {
	return r.inner.RunOnce(ctx, p, w)
}
func (r *blockOnWaitRuntime) HostPreparesDeps() bool    { return r.inner.HostPreparesDeps() }
func (r *blockOnWaitRuntime) AppBindHost() string       { return r.inner.AppBindHost() }
func (r *blockOnWaitRuntime) HostProvidesAppData() bool { return r.inner.HostProvidesAppData() }

// itoa10 converts a non-negative int to its decimal string representation.
func itoa10(n int) string {
	if n == 0 {
		return "0"
	}
	buf := [20]byte{}
	pos := len(buf)
	for n > 0 {
		pos--
		buf[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[pos:])
}

// fakeBootRuntime is a minimal Runtime whose Start succeeds and records which
// indices were booted. It also supports configuring a per-index failure so
// partial-failure tests can be exercised without real OS processes.
type fakeBootRuntime struct {
	mu          sync.Mutex
	boostedPIDs []int
	nextPID     int
	failIndex   int // if >= 0, Start returns an error when p.Index == failIndex
}

func (r *fakeBootRuntime) Start(_ context.Context, p process.StartParams, _ io.Writer) (process.ReplicaEndpoint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failIndex >= 0 && p.Index == r.failIndex {
		return process.ReplicaEndpoint{}, fmt.Errorf("simulated boot failure for index %d", p.Index)
	}
	r.nextPID++
	// Seeded slots count up from the base. New boots use distinct IDs below it.
	pid := scaleFixturePIDBase - r.nextPID
	r.boostedPIDs = append(r.boostedPIDs, pid)
	return process.ReplicaEndpoint{
		URL:      fmt.Sprintf("http://127.0.0.1:%d", p.Port),
		Provider: "native",
		WorkerID: fmt.Sprintf("w%d", pid),
		Handle:   process.RunHandle{PID: pid},
	}, nil
}
func (r *fakeBootRuntime) Signal(_ process.RunHandle, _ syscall.Signal) error { return nil }
func (r *fakeBootRuntime) Wait(_ context.Context, _ process.RunHandle) error  { return nil }
func (r *fakeBootRuntime) Stats(_ context.Context, _ process.RunHandle) (*float64, uint64, error) {
	return nil, 0, nil
}
func (r *fakeBootRuntime) RunOnce(_ context.Context, _ process.StartParams, _ io.Writer) (process.ExitInfo, error) {
	return process.ExitInfo{}, nil
}
func (r *fakeBootRuntime) HostPreparesDeps() bool    { return false }
func (r *fakeBootRuntime) AppBindHost() string       { return "127.0.0.1" }
func (r *fakeBootRuntime) HostProvidesAppData() bool { return false }

func (r *fakeBootRuntime) boosted() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.boostedPIDs))
	copy(out, r.boostedPIDs)
	return out
}

// newWarmExpandServer seeds a server with `total` replicas where indices in
// warmIndices are stopped/warm, indices in stoppedIndices are stopped/stopped,
// and the rest are running/running. A current deployment is always present.
func newWarmExpandServer(t *testing.T, slug string, total int, warmIndices, stoppedIndices []int) (*Server, *db.App, *fakeBootRuntime) {
	t.Helper()
	srv, app := newScaleTestServer(t, slug, total, &config.Config{})

	// Preserve the synthetic runtime identities from newScaleTestServer.
	// Cold boots probe the prior PID and process group before replacing it.
	park := func(indices []int, desired string) {
		t.Helper()
		for _, i := range indices {
			if err := srv.store.UpdateReplicaStatus(app.ID, i, "stopped"); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.SetReplicaDesiredState(app.ID, i, desired); err != nil {
				t.Fatal(err)
			}
		}
	}
	park(stoppedIndices, "stopped")
	park(warmIndices, db.ReplicaDesiredWarm)

	// Set the proxy pool size to the total replica count so RegisterReplica
	// calls inside the fake deployReplica closure can succeed.
	srv.proxy.SetPoolSize(slug, total)

	rt := &fakeBootRuntime{failIndex: -1}
	srv.manager.RegisterRuntime("default", rt)

	// Replace deployReplica with a fake that mirrors the production contract:
	// it calls RegisterReplica with the deployment's ID (non-zero) so the proxy
	// slot carries the correct DeploymentID for sticky-cookie matching. This is
	// what bootReplicaAttempt does inside RunReplica; callers must NOT call
	// RegisterReplica again after deployReplica returns.
	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		ep, err := rt.Start(context.Background(), process.StartParams{
			Slug:  slug,
			Index: index,
			Port:  9000 + index,
			Dir:   p.BundleDir,
		}, io.Discard)
		if err != nil {
			return nil, err
		}
		result, err := recordTestReplicaStart(p, deploy.Result{
			Index: index, PID: ep.Handle.PID, Port: 9000 + index,
			Provider: ep.Provider, Tier: "default", EndpointURL: ep.URL, WorkerID: ep.WorkerID,
		})
		if err != nil {
			return nil, err
		}
		// Register with the real DeploymentID so tests can assert the proxy slot
		// was not overwritten by a second nil/0 registration.
		if srv.proxy != nil {
			if regErr := srv.proxy.RegisterReplica(slug, index, ep.URL, nil, p.DeploymentID); regErr != nil {
				return nil, fmt.Errorf("fake deployReplica: register: %w", regErr)
			}
		}
		return result, nil
	}

	return srv, app, rt
}

func TestWarmExpand_KeepsColdVictimParkedUntilMemoryRecovers(t *testing.T) {
	srv, app, rt := newWarmExpandServer(t, "demo", 2, []int{1}, nil)
	var available atomic.Int32
	available.Store(600)
	srv.proxy.SetMemoryGuard(512, func() (int, bool) { return int(available.Load()), true })

	if changed, err := srv.WarmExpand(app.Slug); changed || !errors.Is(err, proxy.ErrStartupMemory) {
		t.Fatalf("WarmExpand = (%v, %v), want a capacity deferral", changed, err)
	}
	if booted := rt.boosted(); len(booted) != 0 {
		t.Fatalf("booted %d replicas, want zero under pressure", len(booted))
	}
	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reps) != 2 || reps[1].Status != "stopped" || reps[1].DesiredState != db.ReplicaDesiredWarm {
		t.Fatalf("replicas = %+v, want the cold victim to remain eligible for a retry", reps)
	}

	available.Store(700)
	if changed, err := srv.WarmExpand(app.Slug); !changed || err != nil {
		t.Fatalf("WarmExpand after recovery = (%v, %v), want (true, nil)", changed, err)
	}
}

// TestWarmExpand_BootsWarmVictims proves WarmExpand boots all stopped/warm
// replicas back to running, writes running/running rows for each, and emits a
// warm_expand audit event with the correct from/to counts. It also asserts
// that the proxy slots for the victims carry a non-zero DeploymentID (set by
// the fake deployReplica which mirrors the production RegisterReplica contract)
// and that WarmExpand does NOT overwrite them with a second nil/0 registration.
func TestWarmExpand_BootsWarmVictims(t *testing.T) {
	srv, app, rt := newWarmExpandServer(t, "demo", 3, []int{1, 2}, nil)

	// Fetch the deployment ID so we can assert it survives on the proxy slot.
	deps, err := srv.store.ListDeployments(app.ID)
	if err != nil || len(deps) == 0 {
		t.Fatal("no deployments")
	}
	wantDepID := deps[0].ID

	expanded, err := srv.WarmExpand("demo")
	if err != nil {
		t.Fatalf("WarmExpand: %v", err)
	}
	if !expanded {
		t.Fatal("WarmExpand returned false; want true (2 warm victims exist)")
	}

	// Both warm indices must have been booted.
	if booted := rt.boosted(); len(booted) != 2 {
		t.Errorf("expected 2 boot calls; got %d", len(booted))
	}

	// Replica rows must be running/running.
	reps, err := srv.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reps {
		if r.Status != "running" || r.DesiredState != "running" {
			t.Errorf("replica %d: status=%s desired_state=%s; want running/running", r.Index, r.Status, r.DesiredState)
		}
	}

	// Proxy slots for the warm victims must carry the deployment's ID, proving
	// WarmExpand did not overwrite the registration with a second nil/0 call.
	for _, idx := range []int{1, 2} {
		if url := srv.proxy.ReplicaTargetURL("demo", idx); url == "" {
			t.Errorf("proxy slot %d has no URL after WarmExpand", idx)
		}
		if got := srv.proxy.ReplicaDeploymentID("demo", idx); got != wantDepID {
			t.Errorf("proxy slot %d DeploymentID = %d; want %d (must not be overwritten with 0)", idx, got, wantDepID)
		}
	}

	// Exactly one warm_expand audit event with from:1 and to:3.
	events, err := srv.store.ListAuditEvents("warm_expand", 10, 0)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("audit events count = %d; want 1", len(events))
	}
	ev := events[0]
	if ev.ResourceType != "app" || ev.ResourceID != "demo" {
		t.Errorf("audit event resource = %s/%s; want app/demo", ev.ResourceType, ev.ResourceID)
	}
	if !strings.Contains(ev.Detail, `"from":1`) {
		t.Errorf("audit detail %q does not contain \"from\":1", ev.Detail)
	}
	if !strings.Contains(ev.Detail, `"to":3`) {
		t.Errorf("audit detail %q does not contain \"to\":3", ev.Detail)
	}
}

// TestWarmExpand_IgnoresManualStops proves WarmExpand does not touch replicas
// with desired_state='stopped' (manual stops), returning (false, nil) and
// recording no audit event.
func TestWarmExpand_IgnoresManualStops(t *testing.T) {
	srv, _, rt := newWarmExpandServer(t, "demo", 2, nil, []int{1})

	expanded, err := srv.WarmExpand("demo")
	if err != nil {
		t.Fatalf("WarmExpand: %v", err)
	}
	if expanded {
		t.Error("WarmExpand returned true; want false (only manual stops, no warm victims)")
	}
	if booted := rt.boosted(); len(booted) != 0 {
		t.Errorf("expected 0 boot calls; got %d", len(booted))
	}
	events, err := srv.store.ListAuditEvents("warm_expand", 10, 0)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("audit events = %d; want 0 (no warm victims, no audit)", len(events))
	}
}

// TestWarmExpand_NoWarmRows proves WarmExpand returns (false, nil) when every
// replica is already running.
func TestWarmExpand_NoWarmRows(t *testing.T) {
	srv, _, rt := newWarmExpandServer(t, "demo", 3, nil, nil)

	expanded, err := srv.WarmExpand("demo")
	if err != nil {
		t.Fatalf("WarmExpand: %v", err)
	}
	if expanded {
		t.Error("WarmExpand returned true; want false (no warm rows)")
	}
	if booted := rt.boosted(); len(booted) != 0 {
		t.Errorf("expected 0 boot calls; got %d", len(booted))
	}
}

// TestWarmExpand_StoppedAppSkipped proves WarmExpand is a no-op when the app
// is not running or degraded (e.g. manually stopped), even when warm rows
// exist. This mirrors the WarmShrink status guard and prevents resurrections
// of a pool the operator tore down.
func TestWarmExpand_StoppedAppSkipped(t *testing.T) {
	srv, _, rt := newWarmExpandServer(t, "demo", 2, []int{1}, nil)

	// Force app status to stopped after seeding the warm row.
	if err := srv.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "demo", Status: "stopped"}); err != nil {
		t.Fatalf("set app status stopped: %v", err)
	}

	expanded, err := srv.WarmExpand("demo")
	if err != nil {
		t.Fatalf("WarmExpand: %v", err)
	}
	if expanded {
		t.Error("WarmExpand returned true; want false (app is stopped)")
	}
	if booted := rt.boosted(); len(booted) != 0 {
		t.Errorf("expected 0 boot calls; got %d (must not boot when app is stopped)", len(booted))
	}
	events, err := srv.store.ListAuditEvents("warm_expand", 10, 0)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("audit events = %d; want 0 (no-op must not audit)", len(events))
	}
}

// TestWarmExpand_PartialBootFailure proves WarmExpand continues booting after a
// single replica failure. The failed victim's row is written as crashed/running
// (watchdog bait), the successful victim's row is running/running, and the
// function returns (true, err) - some capacity was restored and the error is
// surfaced.
func TestWarmExpand_PartialBootFailure(t *testing.T) {
	srv, app, rt := newWarmExpandServer(t, "demo", 3, []int{1, 2}, nil)
	rt.failIndex = 1 // lowest warm index fails

	expanded, err := srv.WarmExpand("demo")
	if err == nil {
		t.Fatal("WarmExpand returned nil error; want an error because replica 1 failed to boot")
	}
	if !expanded {
		t.Error("WarmExpand returned false; want true (replica 2 was restored)")
	}

	reps, err2 := srv.store.ListReplicas(app.ID)
	if err2 != nil {
		t.Fatal(err2)
	}
	for _, r := range reps {
		switch r.Index {
		case 0:
			if r.Status != "running" || r.DesiredState != "running" {
				t.Errorf("floor replica 0: status=%s desired_state=%s; want running/running", r.Status, r.DesiredState)
			}
		case 1:
			// Failed victim: must be watchdog bait (crashed/running).
			if r.Status != "crashed" || r.DesiredState != "running" {
				t.Errorf("failed replica 1: status=%s desired_state=%s; want crashed/running", r.Status, r.DesiredState)
			}
		case 2:
			// Successful victim: must be running.
			if r.Status != "running" || r.DesiredState != "running" {
				t.Errorf("successful replica 2: status=%s desired_state=%s; want running/running", r.Status, r.DesiredState)
			}
		}
	}
}

// TestWarmExpand_HoldsDeployLock proves WarmExpand holds the per-slug deploy
// lock for the entire operation. We install a deployReplica stub that blocks
// until we release it, then verify TryLock fails while WarmExpand is in flight
// and succeeds after it returns.
func TestWarmExpand_HoldsDeployLock(t *testing.T) {
	srv, _, _ := newWarmExpandServer(t, "demo", 2, []int{1}, nil)

	bootStarted := make(chan struct{}, 1)
	unblock := make(chan struct{})

	srv.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		select {
		case bootStarted <- struct{}{}:
		default:
		}
		<-unblock
		return &deploy.Result{
			Index:       index,
			PID:         scaleFixturePIDBase - 1,
			Port:        9000 + index,
			Provider:    "native",
			Tier:        "default",
			EndpointURL: fmt.Sprintf("http://127.0.0.1:%d", 9000+index),
		}, nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.WarmExpand("demo") //nolint:errcheck
	}()

	select {
	case <-bootStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("WarmExpand never entered deployReplica; lock observation window missed")
	}

	mu := srv.deployLockFor("demo")
	if mu.TryLock() {
		mu.Unlock()
		t.Error("TryLock succeeded while WarmExpand should be holding the deploy lock")
	}

	close(unblock)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WarmExpand goroutine did not finish within timeout")
	}

	if !mu.TryLock() {
		t.Error("TryLock failed after WarmExpand completed; lock was not released")
	} else {
		mu.Unlock()
	}
}

// A shrink between autoscale ticks must not strand configured capacity until
// the next visit. Exercise the real controller, store, shrink, and expand paths.
func TestWarmShrink_AutoscaleRetiresParkedReplicasBeforeExpand(t *testing.T) {
	for _, clustered := range []bool{false, true} {
		t.Run(fmt.Sprintf("clustered=%v", clustered), func(t *testing.T) {
			srv, app, rt := newWarmExpandServer(t, "demo", 3, nil, nil)
			if err := srv.store.SetAppAutoscale(db.SetAppAutoscaleParams{
				AppID: app.ID, Enabled: true, MinReplicas: 1, MaxReplicas: 4, Target: 0.6,
			}); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.UpdateAppMinWarmReplicas(app.ID, 1); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				startIdleWorker(t, srv, app, i)
			}
			if changed, err := srv.WarmShrink("demo", 1, time.Millisecond); err != nil || !changed {
				t.Fatalf("WarmShrink = %v, %v; want true, nil", changed, err)
			}
			stored, err := srv.store.GetAppBySlug("demo")
			if err != nil || stored.Replicas != 3 {
				t.Fatalf("after parking: app = %+v, err = %v; want 3 configured replicas", stored, err)
			}

			var signal autoscale.Signal = srv.proxy
			if clustered {
				srv.SetCluster("owner")
				srv.proxy.SetPoolAppID("demo", app.ID)
				if err := srv.store.UpsertReplicaSessions("owner", []db.ReplicaSessionRow{{AppID: app.ID, Idx: 0, Active: 0}}); err != nil {
					t.Fatal(err)
				}
				signal = proxy.NewFleetSignal(srv.proxy, srv.store, nil)
			}
			controller := autoscale.New(autoscale.Config{
				ScanInterval: time.Millisecond, DrainGrace: time.Millisecond,
				DefaultCap: 75, DefaultTarget: 0.6, RuntimeMax: 4,
			}, srv.store, signal, srv, srv.store, srv.store, nil)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				controller.Run(ctx)
			}()
			defer func() { cancel(); <-done }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				stored, err = srv.store.GetAppBySlug("demo")
				if err != nil {
					t.Fatal(err)
				}
				if stored.Replicas == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("autoscale left %d configured replicas after warm shrink; want 1", stored.Replicas)
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			<-done

			rows, err := srv.store.ListReplicas(app.ID)
			if err != nil || len(rows) != 1 || rows[0].Index != 0 || rows[0].Status != "running" {
				t.Fatalf("after retirement: rows = %+v, err = %v; want only running slot 0", rows, err)
			}
			if changed, err := srv.WarmExpand("demo"); err != nil || changed {
				t.Fatalf("WarmExpand = %v, %v; want false, nil after autoscale retirement", changed, err)
			}
			if booted := rt.boosted(); len(booted) != 0 {
				t.Fatalf("booted %v; parked replicas should have been retired without starting", booted)
			}
		})
	}
}

// Commit the same settings as the dashboard after the watcher reads its
// idle policy and before the app operation begins.
func TestIdleSettingsAtLock(t *testing.T) {
	for _, clustered := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			before int
			edit   map[string]any
			want   int
		}{
			{"unchanged", 1, nil, 1},
			{"raise", 1, map[string]any{"min_warm_replicas": 2}, 2},
			{"disable floor", 1, map[string]any{"min_warm_replicas": 0}, 0},
			{"partial floor", 0, map[string]any{"min_warm_replicas": 2}, 2},
			{"enable floor", 0, map[string]any{"min_warm_replicas": 3}, 3},
			{"disable warm idle", 1, map[string]any{"hibernate_timeout_minutes": 0}, 3},
			{"extend cold timeout", 0, map[string]any{"hibernate_timeout_minutes": 60}, 3},
		} {
			t.Run(fmt.Sprintf("cluster=%t/%s", clustered, tc.name), func(t *testing.T) {
				s, app := newAutoscaleScanPool(t, 3)
				t.Cleanup(func() { s.Close(); _ = s.manager.Stop(app.Slug) })
				if clustered {
					s.SetCluster("owner")
				}
				if err := s.store.UpdateAppMinWarmReplicas(app.ID, tc.before); err != nil {
					t.Fatal(err)
				}
				for i := range app.Replicas {
					startIdleWorker(t, s, app, i)
				}
				w := lifecycle.NewStandalone(lifecycle.Config{
					HibernateTimeout: time.Nanosecond, RestartMaxAttempts: 5,
					Clustered: clustered, InstanceID: "owner",
				}, s.manager, s.proxy, s.store, nil)
				w.SetOperationInFlight(s.DeployInFlight)
				edited := false
				w.SetTryAppOperation(func(slug string) (func(), bool) {
					if !edited && tc.edit != nil {
						patchResizeSettings(t, s, app.Slug, tc.edit)
					}
					edited = true
					return s.TryAcquireAppOperation(slug)
				})
				w.SetWarmOps(func(slug string, floor int) (bool, error) {
					if !s.DeployInFlight(slug) {
						t.Fatal("warm shrink outside the app operation")
					}
					return s.WarmShrinkLocked(slug, floor, 30*time.Second)
				}, s.WarmExpand)
				w.RunOnce()
				if !edited {
					t.Fatal("idle operation never reached the settings change")
				}
				rows, err := s.store.ListReplicas(app.ID)
				if err != nil || len(rows) != 3 {
					t.Fatalf("rows: %v %v", rows, err)
				}
				for _, row := range rows {
					_, live := s.manager.GetReplica(app.Slug, row.Index)
					routed := s.proxy.ReplicaTargetURL(app.Slug, row.Index) != ""
					want := row.Index < tc.want
					desired := "running"
					if tc.want == 0 {
						desired = "stopped"
					} else if !want {
						desired = db.ReplicaDesiredWarm
					}
					if live != want || routed != want || (row.Status == "running") != want || row.DesiredState != desired {
						t.Errorf("slot %d: managed=%t routed=%t %s/%s want serving=%t", row.Index, live, routed, row.Status, row.DesiredState, want)
					}
				}
			})
		}
	}
}

func TestRaisedWarmFloorAfterParking(t *testing.T) {
	for _, clustered := range []bool{false, true} {
		t.Run(fmt.Sprintf("cluster=%t", clustered), func(t *testing.T) {
			s, app := newAutoscaleScanPool(t, 3)
			t.Cleanup(func() { s.Close(); _ = s.manager.Stop(app.Slug) })
			if clustered {
				s.SetCluster("owner")
			}
			for i := range app.Replicas {
				startIdleWorker(t, s, app, i)
			}
			s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
				startIdleWorker(t, s, app, index)
				info, _ := s.manager.GetReplica(app.Slug, index)
				return recordTestReplicaStart(p, deploy.Result{
					Index: index, PID: info.PID, Port: info.Port, EndpointURL: info.EndpointURL,
					Provider: "native", Tier: "idle-test",
				})
			}
			patchResizeSettings(t, s, app.Slug, map[string]any{"min_warm_replicas": 1})
			if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); err != nil || !changed {
				t.Fatalf("park workers: changed=%t err=%v", changed, err)
			}
			w := lifecycle.NewStandalone(lifecycle.Config{
				HibernateTimeout: time.Hour, RestartMaxAttempts: 5, Clustered: clustered, InstanceID: "owner",
			}, s.manager, s.proxy, s.store, nil)
			w.SetOperationInFlight(s.DeployInFlight)
			w.SetTryAppOperation(s.TryAcquireAppOperation)
			w.SetWarmOps(func(slug string, floor int) (bool, error) {
				return s.WarmShrinkLocked(slug, floor, 30*time.Second)
			}, s.WarmExpand)
			w.SetWarmFloorReconciler(s.ReconcileWarmFloor)
			check := func(want int) {
				t.Helper()
				rows, err := s.store.ListReplicas(app.ID)
				if err != nil || len(rows) != 3 {
					t.Fatalf("rows: %v %v", rows, err)
				}
				for _, row := range rows {
					_, live := s.manager.GetReplica(app.Slug, row.Index)
					routed := s.proxy.ReplicaTargetURL(app.Slug, row.Index) != ""
					serve := row.Index < want
					desired := db.ReplicaDesiredWarm
					if serve {
						desired = "running"
					}
					if live != serve || routed != serve || (row.Status == "running") != serve || row.DesiredState != desired {
						t.Errorf("floor %d, slot %d: managed=%t routed=%t %s/%s want serving=%t", want, row.Index, live, routed, row.Status, row.DesiredState, serve)
					}
				}
			}
			w.RunOnce()
			check(1)
			patchResizeSettings(t, s, app.Slug, map[string]any{"min_warm_replicas": 2})
			w.RunOnce()
			check(2)
			w.RunOnce()
			check(2)
		})
	}
}

func startIdleWorker(t *testing.T, s *Server, app *db.App, i int) {
	t.Helper()
	// Keep the survivor independent of any fault-injecting runtime on a victim.
	s.manager.RegisterRuntime("idle-test", process.NewNativeRuntime())
	info, err := s.manager.Start(process.StartParams{
		Slug: app.Slug, AppID: app.ID, Index: i, Tier: "idle-test", Dir: t.TempDir(),
		Command: []string{"sleep", "120"}, Port: 9000 + i,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.manager.StopReplica(app.Slug, i) })
	if s.proxy.ReplicaTargetURL(app.Slug, i) == "" {
		if err := s.proxy.RegisterReplica(app.Slug, i, info.EndpointURL, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWarmShrinkCountsServingWorkers(t *testing.T) {
	for _, hole := range []string{"parked", "unrouted", "draining", "missing process"} {
		t.Run(hole, func(t *testing.T) {
			s, app := newAutoscaleScanPool(t, 4)
			t.Cleanup(func() { s.Close(); _ = s.manager.Stop(app.Slug) })
			if err := s.store.UpdateAppMinWarmReplicas(app.ID, 2); err != nil {
				t.Fatal(err)
			}
			for i := 1; i < app.Replicas; i++ {
				startIdleWorker(t, s, app, i)
			}
			if hole == "parked" {
				if err := s.store.UpsertReplica(db.UpsertReplicaParams{
					AppID: app.ID, Index: 0, Status: "stopped", DesiredState: db.ReplicaDesiredWarm,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if hole == "draining" || hole == "unrouted" {
				startIdleWorker(t, s, app, 0)
			}
			switch hole {
			case "draining":
				if !s.proxy.DrainReplica(app.Slug, 0) {
					t.Fatal("mark slot zero draining")
				}
			case "unrouted", "parked":
				if !s.proxy.DeregisterReplicaIfTarget(app.Slug, 0, s.proxy.ReplicaTargetURL(app.Slug, 0)) {
					t.Fatal("remove unavailable route")
				}
			}
			// A stale caller requests one worker. The saved floor still requires two.
			if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); err != nil || !changed {
				t.Fatalf("warm shrink = %t, %v", changed, err)
			}
			for i := 1; i < app.Replicas; i++ {
				_, live := s.manager.GetReplica(app.Slug, i)
				routed := s.proxy.ReplicaTargetURL(app.Slug, i) != ""
				if live != (i <= 2) || routed != (i <= 2) {
					t.Errorf("slot %d: managed=%t routed=%t want serving=%t", i, live, routed, i <= 2)
				}
			}
		})
	}
}

func TestWarmIdlePeerHeartbeat(t *testing.T) {
	s, app := newAutoscaleScanPool(t, 2)
	t.Cleanup(s.Close)
	s.SetCluster("owner")
	for i := range app.Replicas {
		startIdleWorker(t, s, app, i)
		if err := s.store.UpdateReplicaEndpoint(app.ID, i, s.proxy.ReplicaTargetURL(app.Slug, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.UpdateAppMinWarmReplicas(app.ID, 1); err != nil {
		t.Fatal(err)
	}
	peer := proxy.New()
	peer.SetPoolSize(app.Slug, app.Replicas)
	peer.SetPoolAppID(app.Slug, app.ID)
	syncer := proxy.NewPoolSyncer(peer, s.store, drainTransport{}, slog.Default(), false)
	syncer.RunOnce(t.Context())
	reporter := proxy.NewSessionReporter(peer, s.store, "peer", nil)
	flush := func() {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		reporter.Run(ctx)
	}
	const timeout = time.Second
	waitResize(t, func() bool { return time.Since(s.proxy.IdleSince(app.Slug)) >= timeout })
	w := lifecycle.NewStandalone(lifecycle.Config{
		Clustered: true, InstanceID: "owner", HibernateTimeout: timeout,
	}, s.manager, s.proxy, s.store, nil)
	w.SetTryAppOperation(s.TryAcquireAppOperation)
	w.SetWarmOps(func(slug string, floor int) (bool, error) {
		return s.WarmShrinkLocked(slug, floor, 30*time.Second)
	}, s.WarmExpand)
	w.SetWarmFloorReconciler(s.ReconcileWarmFloor)
	checkSlot := func(want string) {
		t.Helper()
		flush()
		w.RunOnce()
		rows, err := s.store.ListReplicas(app.ID)
		if err != nil || len(rows) != 2 {
			t.Fatalf("replica rows=%v err=%v", rows, err)
		}
		if rows[1].DesiredState != want {
			t.Fatalf("slot 1 after peer report = %s, want %s", rows[1].DesiredState, want)
		}
	}
	// A fresh heartbeat must neither prevent parking nor wake the pool
	// on a later tick. Check that the peer actually reported its slot.
	checkSlot(db.ReplicaDesiredWarm)
	window := int64(proxy.ReplicaSessionStaleCutoff.Seconds())
	counts, idle, err := s.store.AppFleetLoad(app.ID, window, "owner")
	if err != nil || len(counts) == 0 || counts[0] != 0 || idle != db.NoFleetActivity {
		t.Fatalf("idle peer: counts=%v idle=%d err=%v", counts, idle, err)
	}
	// Separate the park and the next heartbeat on the database clock.
	if _, err := s.store.DB().Exec("UPDATE replicas SET updated_at=updated_at-60 WHERE app_id=? AND desired_state='warm'", app.ID); err != nil {
		t.Fatal(err)
	}
	syncer.RunOnce(t.Context())
	checkSlot(db.ReplicaDesiredWarm)
	_, check := resizeSession(t, &Server{proxy: peer}, app.Slug, 0)
	checkSlot("running")
	check()
}

func TestWarmIdleKeepsOpenSession(t *testing.T) {
	s, app := newAutoscaleScanPool(t, 2)
	t.Cleanup(s.Close)
	for i := range app.Replicas {
		startIdleWorker(t, s, app, i)
	}
	if err := s.store.UpdateAppMinWarmReplicas(app.ID, 1); err != nil {
		t.Fatal(err)
	}
	conn, check := resizeSession(t, s, app.Slug, 1)
	const timeout = 20 * time.Millisecond
	waitResize(t, func() bool { return time.Since(s.proxy.IdleSince(app.Slug)) >= timeout })
	w := lifecycle.NewStandalone(lifecycle.Config{HibernateTimeout: timeout}, s.manager, s.proxy, s.store, nil)
	w.SetTryAppOperation(s.TryAcquireAppOperation)
	shrinks := 0
	w.SetWarmOps(func(slug string, floor int) (bool, error) {
		shrinks++
		return s.WarmShrinkLocked(slug, floor, 30*time.Second)
	}, s.WarmExpand)
	w.RunOnce()
	if _, ok := s.manager.GetReplica(app.Slug, 1); !ok || shrinks != 0 {
		t.Fatalf("open session on slot 1: worker present=%t shrink calls=%d", ok, shrinks)
	}
	check()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	waitResize(t, func() bool { return s.proxy.PoolIdle(app.Slug, timeout) })
	w.RunOnce()
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 || rows[1].DesiredState != db.ReplicaDesiredWarm {
		t.Fatalf("after close: expected slot 1 parked, got %v, %v", rows, err)
	}
	if _, ok := s.manager.GetReplica(app.Slug, 1); ok || shrinks != 1 {
		t.Fatalf("after close: worker present=%t shrink calls=%d", ok, shrinks)
	}
}

// An app already at its minimum still needs to observe sessions relayed
// by the retiring server, so a later settings edit sees their close time.
func TestWarmIdleTracksRelayAtFloor(t *testing.T) {
	s, app := newAutoscaleScanPool(t, 1)
	t.Cleanup(s.Close)
	startIdleWorker(t, s, app, 0)
	if err := s.store.UpdateAppMinWarmReplicas(app.ID, 1); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir() + "/relay"
	lease, err := upgrade.NewRelayLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.Publish([]upgrade.RelayBackend{{
		Slug: app.Slug, Index: 0, DeploymentID: 1, Sessions: 1, TargetURL: s.proxy.ReplicaTargetURL(app.Slug, 0),
	}}); err != nil {
		t.Fatal(err)
	}
	s.proxy.SetRelayLeases(&upgrade.RelayLeases{Dir: dir})
	w := lifecycle.NewStandalone(lifecycle.Config{HibernateTimeout: time.Hour}, s.manager, s.proxy, s.store, nil)
	w.SetTryAppOperation(s.TryAcquireAppOperation)
	w.SetWarmOps(func(slug string, floor int) (bool, error) {
		return s.WarmShrinkLocked(slug, floor, 30*time.Second)
	}, s.WarmExpand)
	w.RunOnce()
	if err := lease.Publish(nil); err != nil {
		t.Fatal(err)
	}
	closed := time.Now()
	if since := s.proxy.IdleSince(app.Slug); since.Before(closed) {
		t.Fatalf("idle window started at %v before relay closed at %v", since, closed)
	}
}

func TestRaisedWarmFloorLeavesFailedBootToWatchdog(t *testing.T) {
	for _, exhausted := range []bool{false, true} {
		t.Run(fmt.Sprintf("exhausted=%t", exhausted), func(t *testing.T) {
			s, app, rt := newWarmExpandServer(t, "demo", 3, []int{1, 2}, nil)
			t.Cleanup(s.Close)
			startIdleWorker(t, s, app, 0)
			if err := s.store.UpdateAppMinWarmReplicas(app.ID, 2); err != nil {
				t.Fatal(err)
			}
			rt.failIndex = 1
			restarts := 0
			w := lifecycle.NewStandalone(lifecycle.Config{
				HibernateTimeout: time.Hour, RestartMaxAttempts: 1,
			}, s.manager, s.proxy, s.store, func(_ context.Context, slug, _ string, index int) (*deploy.Result, error) {
				restarts++
				if exhausted {
					return nil, errors.New("startup failed")
				}
				if restarts == 1 {
					return nil, process.ErrNoLiveWorker
				}
				startIdleWorker(t, s, app, index)
				info, _ := s.manager.GetReplica(slug, index)
				return &deploy.Result{Index: index, PID: info.PID, Port: info.Port, EndpointURL: info.EndpointURL}, nil
			})
			w.SetTryAppOperation(s.TryAcquireAppOperation)
			w.SetWarmOps(nil, s.WarmExpand)
			w.SetWarmFloorReconciler(s.ReconcileWarmFloor)
			states := []string{"crashed", "crashed", "running"}
			if exhausted {
				states = states[:2]
			}
			for tick, want := range states {
				w.RunOnce()
				rows, err := s.store.ListReplicas(app.ID)
				if err != nil || len(rows) != 3 {
					t.Fatalf("rows: %v %v", rows, err)
				}
				if rows[1].Status != want || rows[1].DesiredState != "running" {
					t.Fatalf("slot 1: %s/%s want %s/running", rows[1].Status, rows[1].DesiredState, want)
				}
				if exhausted && tick == 1 {
					if rows[2].Status != "running" || s.proxy.ReplicaTargetURL(app.Slug, 2) == "" {
						t.Error("exhausted retry budget still reserved the last slot")
					}
					continue
				}
				if rows[2].DesiredState != db.ReplicaDesiredWarm || s.proxy.ReplicaTargetURL(app.Slug, 2) != "" {
					t.Errorf("slot 1 %s, slot 2: %s/%s want parked", want, rows[2].Status, rows[2].DesiredState)
				}
			}
		})
	}
}

type slowEviction struct{ lateParkExit }

func (slowEviction) Suspend(context.Context, process.RunHandle) (bool, error) { return true, nil }
func (slowEviction) Resume(_ context.Context, h process.RunHandle) (process.ReplicaEndpoint, error) {
	return process.ReplicaEndpoint{Handle: h, URL: "http://127.0.0.1:19302"}, nil
}

type parkedSleepRuntime struct {
	slowEviction
	refuse bool
}

func (r parkedSleepRuntime) Signal(h process.RunHandle, sig syscall.Signal) error {
	if r.refuse {
		return syscall.EPERM
	}
	return r.slowEviction.Signal(h, sig)
}

func TestFailedSleepKeepsParkedWorkerResumable(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%t", refuse), func(t *testing.T) {
			rt := parkedSleepRuntime{slowEviction{lateParkExit{newDrainingCheckRuntime(), false, make(chan struct{})}}, refuse}
			s, app, info := newIdlePool(t, rt)
			t.Cleanup(func() { rt.exitOnce.Do(func() { close(rt.exited) }) })
			s.manager.SetStopGrace(20 * time.Millisecond)
			s.proxy.SetPoolAppID(app.Slug, app.ID)
			if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); err != nil || !changed {
				t.Fatalf("park worker: changed=%t err=%v", changed, err)
			}
			w := lifecycle.NewStandalone(lifecycle.Config{}, s.manager, s.proxy, s.store, nil)
			if err := w.SleepNow(app.Slug); !errors.Is(err, lifecycle.ErrSleepTeardownFailed) {
				t.Fatalf("SleepNow = %v, want ErrSleepTeardownFailed", err)
			}
			s.resumeReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
				p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
				return deploy.ResumeReplica(p, index)
			}
			s.deployReplica = func(deploy.Params, int) (*deploy.Result, error) {
				return nil, errors.New("cold boot attempted while the parked worker still exists")
			}
			expanded, err := s.WarmExpand(app.Slug)
			if expanded != refuse || (refuse && err != nil) || (!refuse && !errors.Is(err, process.ErrReplicaStopPending)) {
				t.Errorf("WarmExpand = %t, %v, want expansion only after a refused signal", expanded, err)
			}
			rows, err := s.store.ListReplicas(app.ID)
			if err != nil || len(rows) != 2 || rows[1].PID == nil || *rows[1].PID != info.PID || rows[1].CrashCount != 0 {
				t.Errorf("lost parked worker identity or recorded a crash: %v, %v", rows, err)
			}
		})
	}
}

func TestRaisedWarmFloorThawSafety(t *testing.T) {
	for _, state := range []string{"ready", "not ready", "evicting"} {
		t.Run(state, func(t *testing.T) {
			evicting := state == "evicting"
			var rt process.Runtime = &fakeSnapshotter{NativeRuntime: process.NewNativeRuntime(), suspendFreed: true}
			slow := slowEviction{lateParkExit{newDrainingCheckRuntime(), false, make(chan struct{})}}
			if evicting {
				rt = slow
			}
			s, app, _ := newIdlePool(t, rt)
			s.proxy.SetPoolAppID(app.Slug, app.ID)
			if changed, err := s.WarmShrink(app.Slug, 1, 30*time.Second); err != nil || !changed {
				t.Fatalf("park worker: changed=%t err=%v", changed, err)
			}
			if evicting {
				s.manager.SetStopGrace(10 * time.Millisecond)
				t.Cleanup(func() { slow.exitOnce.Do(func() { close(slow.exited) }) })
				if err := s.manager.StopReplicaConfirmed(app.Slug, 1); !errors.Is(err, process.ErrStopUnconfirmed) {
					t.Fatalf("expected a pending eviction, got %v", err)
				}
			}
			s.proxy.SetMemoryGuard(512, func() (int, bool) { return 600, true })
			probed := false
			s.resumeReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
				p.HealthCheck = func(string, time.Duration, http.RoundTripper) error {
					probed = true
					if state != "not ready" {
						return nil
					}
					return errors.New("not ready")
				}
				return deploy.ResumeReplica(p, index)
			}
			if err := s.store.UpdateAppMinWarmReplicas(app.ID, 2); err != nil {
				t.Fatal(err)
			}
			w := lifecycle.NewStandalone(lifecycle.Config{HibernateTimeout: time.Hour}, s.manager, s.proxy, s.store, nil)
			w.SetWarmOps(nil, s.WarmExpand)
			w.SetWarmFloorReconciler(s.ReconcileWarmFloor)
			w.RunOnce()
			if routed := s.proxy.ReplicaTargetURL(app.Slug, 1) != ""; routed != (state == "ready") {
				t.Errorf("slot routed=%t during %s", routed, state)
			}
			if probed == evicting {
				t.Errorf("readiness probe ran=%t while eviction pending=%t", probed, evicting)
			}
			if info, ok := s.manager.GetReplica(app.Slug, 1); state == "not ready" && ok && info.Status == process.StatusRunning {
				t.Error("failed readiness left an unrouted worker running")
			}
			if evicting {
				slow.exitOnce.Do(func() { close(slow.exited) })
				waitResize(t, func() bool {
					info, ok := s.manager.GetReplica(app.Slug, 1)
					return !ok || info.Status == process.StatusStopped
				})
				s.proxy.SetMemoryGuard(512, func() (int, bool) { return 8192, true })
				s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
					startIdleWorker(t, s, app, index)
					info, _ := s.manager.GetReplica(app.Slug, index)
					return recordTestReplicaStart(p, deploy.Result{Index: index, PID: info.PID, Port: info.Port, EndpointURL: info.EndpointURL})
				}
				w.RunOnce()
				if s.proxy.ReplicaTargetURL(app.Slug, 1) == "" {
					t.Error("confirmed exit still blocked a cold replacement")
				}
			}
		})
	}
}
