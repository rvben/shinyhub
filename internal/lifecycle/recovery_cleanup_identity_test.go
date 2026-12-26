package lifecycle_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/worker"
)

type cleanupIdentityRuntime struct {
	*fakeDockerRuntime
	done     chan struct{}
	once     sync.Once
	signals  chan process.RunHandle
	onSignal func()
}

func (r *cleanupIdentityRuntime) Signal(handle process.RunHandle, _ syscall.Signal) error {
	r.signals <- handle
	if r.onSignal != nil {
		r.onSignal()
	}
	r.once.Do(func() { close(r.done) })
	return nil
}
func (r *cleanupIdentityRuntime) Wait(ctx context.Context, _ process.RunHandle) error {
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	return nil
}

func TestRecoveryCleanupTargetsRecordedContainerIdentity(t *testing.T) {
	for _, oldPresent := range []bool{false, true} {
		t.Run(strconv.FormatBool(oldPresent), func(t *testing.T) {
			store := mustOpenStore(t)
			app := mustCreateApp(t, store, "container-cleanup")
			dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.PromoteDeployment(dep.ID); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Status: "stopped", DesiredState: "running", Provider: "docker", WorkerID: "recorded-container", EndpointURL: "http://127.0.0.1:20100", DeploymentID: &dep.ID}); err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)}
			rt := &cleanupIdentityRuntime{fakeDockerRuntime: &fakeDockerRuntime{containers: []process.ContainerInfo{{ID: "replacement-container", State: "running", Labels: labels}}}, done: make(chan struct{}), signals: make(chan process.RunHandle, 10)}
			if oldPresent {
				rt.containers = append(rt.containers, process.ContainerInfo{ID: "recorded-container", State: "running", Labels: labels})
			}
			mgr := process.NewManager(t.TempDir(), rt)
			t.Cleanup(func() { _ = mgr.StopAll() })
			lifecycle.RecoverProcesses(store, mgr, proxy.New(), 0, false, "multiplex", nil, mustPrepareRecovery(t, store))
			select {
			case handle := <-rt.signals:
				if !oldPresent || handle.ContainerID != "recorded-container" {
					t.Fatalf("cleanup stopped an unowned replacement: %+v", handle)
				}
			default:
				if oldPresent {
					t.Fatal("same-labeled replacement prevented cleanup of the recorded container")
				}
			}
			rows, err := store.ListReplicas(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].WorkerID != "" || rows[0].EndpointURL != "" {
				t.Fatalf("confirmed cleanup retained stale identity: %+v", rows)
			}
		})
	}
}

func TestRecoveryCleanupPreservesReplacementWrittenDuringStop(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "cleanup-replacement-race")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Status: "stopped", DesiredState: "running", Provider: "docker", WorkerID: "retiring-container", EndpointURL: "http://127.0.0.1:20100", DeploymentID: &dep.ID}); err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("replacement consumer")) }))
	t.Cleanup(backend.Close)
	prx := proxy.New()
	labels := map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)}
	rt := &cleanupIdentityRuntime{fakeDockerRuntime: &fakeDockerRuntime{containers: []process.ContainerInfo{{ID: "retiring-container", State: "running", Labels: labels}}}, done: make(chan struct{}), signals: make(chan process.RunHandle, 10)}
	rt.onSignal = func() {
		if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Status: "running", DesiredState: "running", Provider: "docker", WorkerID: "replacement-container", EndpointURL: backend.URL, DeploymentID: &dep.ID, ConsumerBooted: true}); err != nil {
			t.Error(err)
		}
		if err := prx.RegisterReplica(app.Slug, 0, backend.URL, nil, dep.ID, app.ID); err != nil {
			t.Error(err)
		}
	}
	mgr := process.NewManager(t.TempDir(), rt)
	t.Cleanup(func() { _ = mgr.StopAll() })
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "multiplex", nil, mustPrepareRecovery(t, store))
	rows, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != "running" || rows[0].WorkerID != "replacement-container" || rows[0].EndpointURL != backend.URL {
		t.Fatalf("old cleanup erased the replacement identity: %+v", rows)
	}
	rec := httptest.NewRecorder()
	prx.ServeHTTP(rec, httptest.NewRequest("GET", "/app/"+app.Slug+"/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "replacement consumer" {
		t.Fatalf("old cleanup removed the replacement route: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestInterruptedScaleUpPreservesReplacementDuringCleanup(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "interrupted-growth")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	started := db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, DeploymentID: &dep.ID, Provider: "docker",
		Status: "starting", DesiredState: db.ReplicaDesiredGrowing, WorkerID: "original",
	}
	if err := store.UpsertReplica(started); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("read staged worker: rows=%d err=%v", len(rows), err)
	}
	labels := map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "1", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)}
	rt := &cleanupIdentityRuntime{
		fakeDockerRuntime: &fakeDockerRuntime{containers: []process.ContainerInfo{
			{ID: "original", State: "running", Labels: labels},
			{ID: "replacement", State: "running", Labels: labels},
		}},
		done: make(chan struct{}), signals: make(chan process.RunHandle, 10),
	}
	rt.onSignal = func() {
		started.WorkerID = "replacement"
		if err := store.UpsertReplica(started); err != nil {
			t.Error(err)
		}
	}
	mgr := process.NewManager(t.TempDir(), rt)
	t.Cleanup(func() { _ = mgr.StopAll() })
	if err := lifecycle.DiscardInterruptedResize(store, mgr, app, rows[0]); err == nil {
		t.Error("slot reported free while replacement occupies it")
	}
	select {
	case h := <-rt.signals:
		if h.ContainerID != "original" {
			t.Fatalf("cleanup stopped %q", h.ContainerID)
		}
	default:
		t.Fatal("original worker was not stopped")
	}
	rows, err = store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].WorkerID != "replacement" {
		t.Fatalf("lost replacement: rows=%+v err=%v", rows, err)
	}
}

type inventoryDialer struct{ *httptest.Server }

func (d inventoryDialer) DialWorker(db.Worker) (*http.Client, string, error) {
	return d.Client(), d.URL, nil
}
func (d inventoryDialer) Transport(db.Worker) (http.RoundTripper, error) {
	return d.Client().Transport, nil
}

func TestInterruptedShrinkNeedsInventoryFromOwner(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "remote-shrink")
	reg, err := worker.NewRegistry(store)
	if err != nil {
		t.Fatal(err)
	}
	join := func(addr string) db.Worker {
		t.Helper()
		node, err := reg.Register(worker.RegisterParams{AdvertiseAddr: addr, Tier: "remote"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := reg.Heartbeat(node.NodeID, node.Fingerprint, node.Incarnation); err != nil {
			t.Fatal(err)
		}
		return node
	}
	owner := join("owner:8443")
	sibling := join("sibling:8443")
	if err := reg.MarkDown(owner.NodeID); err != nil {
		t.Fatal(err)
	}
	if up := reg.WorkersForTier("remote"); len(up) != 1 || up[0].NodeID != sibling.NodeID {
		t.Fatalf("expected only sibling up: %+v", up)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, Status: "running", DesiredState: "draining", WorkerID: owner.NodeID, Provider: "remote_docker", Tier: "remote",
	}); err != nil {
		t.Fatal(err)
	}
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/inventory" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer agent.Close()
	mgr := process.NewManager(t.TempDir(), worker.NewRemoteRuntime(reg, "remote", inventoryDialer{agent}, store))
	rows, err := store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("initial rows=%d err=%v", len(rows), err)
	}
	if err := lifecycle.DiscardInterruptedResize(store, mgr, app, rows[0]); err == nil {
		t.Error("an empty inventory from a sibling cannot prove the stopped worker is gone")
	}
	rows, err = store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].WorkerID != owner.NodeID {
		t.Fatalf("lost runtime identity: rows=%d err=%v", len(rows), err)
	}
	if _, _, err := reg.Heartbeat(owner.NodeID, owner.Fingerprint, owner.Incarnation); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.DiscardInterruptedResize(store, mgr, app, rows[0]); err != nil {
		t.Fatal(err)
	}
	if rows, err = store.ListReplicas(app.ID); err != nil || len(rows) != 0 {
		t.Fatalf("cleanup after owner returned: rows=%d err=%v", len(rows), err)
	}
}

func TestInterruptedShrinkRecoversNativeWorkers(t *testing.T) {
	for _, stage := range []string{"draining", "queued", "failed"} {
		t.Run(stage, func(t *testing.T) {
			testInterruptedNativeShrink(t, stage)
		})
	}
}

func testInterruptedNativeShrink(t *testing.T, stage string) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "native-shrink")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	desired := "draining"
	if stage != "draining" {
		desired = "running"
		if err := store.UpdateAppReplicas(app.ID, 2); err != nil {
			t.Fatal(err)
		}
	}
	survivor, _ := startNativeProcess(t, dep.BundleDir)
	victim, done := startNativeProcess(t, dep.BundleDir)
	for i, pid := range []int{survivor, victim} {
		port := liveListener(t)
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: i, PID: &pid, Port: &port, DeploymentID: &dep.ID,
			Status: "running", DesiredState: desired, Provider: "native", WorkerID: strconv.Itoa(pid),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if stage != "draining" {
		patch, err := store.PatchAppSettings(db.PatchAppSettingsParams{
			Slug: app.Slug, SetReplicas: true, Replicas: 1, PreserveReplicaRows: true, ArmRedeploy: true,
		})
		if err != nil || patch.RedeploySeq == 0 {
			t.Fatalf("save shrink: %+v err=%v", patch, err)
		}
		if stage == "failed" {
			ctx := context.Background()
			if ok, err := store.ClaimRedeploy(ctx, nil, app.Slug, patch.RedeploySeq); !ok || err != nil {
				t.Fatalf("claim: %v %v", ok, err)
			}
			if ok, err := store.RecordRedeployOutcome(ctx, nil, app.Slug, patch.RedeploySeq, db.RedeployFailed, "drain failed"); !ok || err != nil {
				t.Fatalf("record failure: %v %v", ok, err)
			}
		}
	}
	inputs := mustPrepareRecovery(t, store)
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	px := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, px, 32, false, "multiplex", nil, inputs)
	if w, ok := mgr.GetReplica(app.Slug, 0); !ok || w.PID != survivor || px.ReplicaTargetURL(app.Slug, 0) == "" {
		t.Fatal("in-pool worker lost on restart")
	}
	if stage != "draining" {
		if w, ok := mgr.GetReplica(app.Slug, 1); !ok || w.PID != victim || px.ReplicaTargetURL(app.Slug, 1) == "" {
			t.Fatal("unmarked worker must stay available until the resize drains its sessions")
		}
		return
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("out-of-pool worker still alive")
	}
	rows, err := store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].Index != 0 || rows[0].DesiredState != "running" {
		t.Fatalf("surviving worker must accept new sessions: rows=%+v err=%v", rows, err)
	}
}
