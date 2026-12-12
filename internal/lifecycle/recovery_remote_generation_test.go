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
	"github.com/rvben/shinyhub/internal/fargate"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

type generationRecoveryRuntime struct {
	*fakeRemoteRuntime
	done    chan struct{}
	once    sync.Once
	signals chan process.RunHandle
}

func (r *generationRecoveryRuntime) Signal(handle process.RunHandle, _ syscall.Signal) error {
	if r.signals != nil {
		r.signals <- handle
	}
	r.once.Do(func() { close(r.done) })
	return nil
}

func (r *generationRecoveryRuntime) Wait(ctx context.Context, _ process.RunHandle) error {
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	return nil
}

func TestRemoteRecoveryRetainsGenerationOwnership(t *testing.T) {
	for _, tc := range []struct{ name, workerID, endpoint string }{
		{"remote worker", "node-b", "https://b:8443/live"},
		{"ECS waiting for IP", fargate.WorkerID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := mustOpenStore(t)
			app := mustCreateApp(t, store, "remote-generation")
			dep, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v1", BundleDir: t.TempDir(), Status: db.DeploymentSucceeded})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Status: "running", DesiredState: "running", Provider: "remote_docker", Tier: "remote", WorkerID: tc.workerID, EndpointURL: tc.endpoint, DeploymentID: &dep.ID, AppVersion: dep.Version}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
				t.Fatal(err)
			}
			rt := &generationRecoveryRuntime{done: make(chan struct{}), fakeRemoteRuntime: &fakeRemoteRuntime{items: []process.InventoryItem{{
				ContainerID: "surviving-container", WorkerID: tc.workerID, Running: true, URL: tc.endpoint,
				Labels: map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)},
			}}}}
			mgr := process.NewManager(t.TempDir(), rt)
			t.Cleanup(func() { _ = mgr.StopAll() })
			lifecycle.RecoverProcesses(store, mgr, proxy.New(), 0, false, "multiplex", nil, mustPrepareRecovery(t, store))
			info, ok := mgr.GetGenerationReplica(app.Slug, dep.ID, 0)
			if !ok || info.DeploymentID != dep.ID || info.AppVersion != dep.Version {
				t.Fatalf("recovered container lost generation ownership: info=%+v found=%v; want deployment=%d version=%s", info, ok, dep.ID, dep.Version)
			}
			if err := mgr.StopGeneration(app.Slug, dep.ID); err != nil {
				t.Fatalf("cannot retire recovered generation: %v", err)
			}
		})
	}
}

func TestRemoteRecoveryAdoptsInFlightRollSurge(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "remote-roll-surge")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("surviving roll replica")) }))
	t.Cleanup(backend.Close)
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "0 * * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip", OnSuccess: "roll",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleID, Status: "running", Trigger: "schedule", StartedAt: now, OnSuccess: "roll",
	})
	if err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	activation, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
		RunID: runID, Status: "succeeded", ExitCode: &exitCode, FinishedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if activation == nil {
		t.Fatal("successful roll run did not create an activation")
	}
	claimed, err := store.ClaimNextScheduleActivation(now)
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != activation.ID {
		t.Fatal("roll activation was not claimed")
	}
	if err := store.UpdateScheduleActivationProgress(activation.ID, "draining", 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertActivationReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, Status: "running", DesiredState: "running", Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-b", EndpointURL: backend.URL, DeploymentID: &dep.ID, AppVersion: dep.Version,
	}, activation.TargetGeneration, activation.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	rt := &generationRecoveryRuntime{done: make(chan struct{}), fakeRemoteRuntime: &fakeRemoteRuntime{items: []process.InventoryItem{{
		ContainerID: "surviving-surge", WorkerID: "node-b", Running: true, URL: backend.URL,
		Labels: map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "1", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)},
	}}}}
	mgr := process.NewManager(t.TempDir(), rt)
	t.Cleanup(func() { _ = mgr.StopAll() })
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "multiplex", nil, mustPrepareRecovery(t, store))
	info, ok := mgr.GetGenerationReplica(app.Slug, dep.ID, 1)
	if !ok || info.EndpointURL != backend.URL {
		t.Fatalf("live roll surge was not recovered: info=%+v found=%v", info, ok)
	}
	rec := httptest.NewRecorder()
	prx.ServeHTTP(rec, httptest.NewRequest("GET", "/app/"+app.Slug+"/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "surviving roll replica" {
		t.Fatalf("recovered surge cannot serve visitors: status=%d body=%s", rec.Code, rec.Body.String())
	}
	recovered, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Status != "running" {
		t.Fatalf("serving roll surge was reported as %s", recovered.Status)
	}
}

func TestRemoteRecoveryDoesNotLetStoppedTaskHideLiveReplacement(t *testing.T) {
	for _, status := range []string{"running", "stopped"} {
		t.Run(status, func(t *testing.T) {
			store := mustOpenStore(t)
			app := mustCreateApp(t, store, "remote-replacement")
			dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.PromoteDeployment(dep.ID); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertReplica(db.UpsertReplicaParams{
				AppID: app.ID, Index: 0, Status: status, DesiredState: "running", Provider: "remote_docker", Tier: "remote",
				WorkerID: "node-b", EndpointURL: "https://b:8443/live", DeploymentID: &dep.ID, AppVersion: dep.Version,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)}
			rt := &generationRecoveryRuntime{done: make(chan struct{}), signals: make(chan process.RunHandle, 10), fakeRemoteRuntime: &fakeRemoteRuntime{items: []process.InventoryItem{
				{ContainerID: "terminated-task", WorkerID: "node-b", Running: false, Labels: labels},
				{ContainerID: "live-replacement", WorkerID: "node-b", Running: true, URL: "https://b:8443/live", Labels: labels},
			}}}
			mgr := process.NewManager(t.TempDir(), rt)
			t.Cleanup(func() { _ = mgr.StopAll() })
			lifecycle.RecoverProcesses(store, mgr, proxy.New(), 0, false, "multiplex", nil, mustPrepareRecovery(t, store))
			if status == "running" {
				info, ok := mgr.GetGenerationReplica(app.Slug, dep.ID, 0)
				if !ok || info.EndpointURL != "https://b:8443/live" {
					t.Fatalf("terminated task hid live replacement: info=%+v found=%v", info, ok)
				}
			} else {
				select {
				case <-rt.done:
					handle := <-rt.signals
					if handle.ContainerID != "node-b/live-replacement" {
						t.Fatalf("cleanup stopped the wrong task: %+v", handle)
					}
				default:
					t.Fatal("quarantine cleanup forgot runtime identity without stopping the live replacement")
				}
				rows, err := store.ListReplicas(app.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].WorkerID != "" || rows[0].EndpointURL != "" {
					t.Fatalf("confirmed cleanup retained runtime identity: %+v", rows)
				}
			}
		})
	}
}

func TestRemoteRecoveryPreservesAmbiguousLiveOwnership(t *testing.T) {
	for _, status := range []string{"running", "stopped"} {
		t.Run(status, func(t *testing.T) {
			store := mustOpenStore(t)
			app := mustCreateApp(t, store, "remote-ambiguous")
			dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.PromoteDeployment(dep.ID); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertReplica(db.UpsertReplicaParams{
				AppID: app.ID, Index: 0, Status: status, DesiredState: "running", Provider: "remote_docker", Tier: "remote",
				WorkerID: "node-b", EndpointURL: "https://b:8443/recorded", DeploymentID: &dep.ID, AppVersion: dep.Version,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)}
			rt := &generationRecoveryRuntime{done: make(chan struct{}), fakeRemoteRuntime: &fakeRemoteRuntime{items: []process.InventoryItem{
				{ContainerID: "candidate-a", WorkerID: "node-b", Running: true, URL: "https://b:8443/a", Labels: labels},
				{ContainerID: "candidate-b", WorkerID: "node-b", Running: true, URL: "https://b:8443/b", Labels: labels},
			}}}
			mgr := process.NewManager(t.TempDir(), rt)
			t.Cleanup(func() { _ = mgr.StopAll() })
			prx := proxy.New()
			lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "multiplex", nil, mustPrepareRecovery(t, store))
			if prx.HasLiveReplica(app.Slug) {
				t.Error("ambiguous process was exposed to visitors")
			}
			if _, ok := mgr.GetReplica(app.Slug, 0); ok {
				t.Error("recovery adopted an arbitrary live process with ambiguous ownership")
			}
			select {
			case <-rt.done:
				t.Error("cleanup signalled an arbitrary live process with ambiguous ownership")
			default:
			}
			rows, err := store.ListReplicas(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].WorkerID != "node-b" || rows[0].EndpointURL != "https://b:8443/recorded" {
				t.Fatalf("ambiguous inventory erased durable ownership: %+v", rows)
			}
			recovered, err := store.GetAppBySlug(app.Slug)
			if err != nil {
				t.Fatal(err)
			}
			if recovered.Status != "running" {
				t.Fatalf("ambiguous live inventory allowed app to be treated as down: %s", recovered.Status)
			}
		})
	}
}

type drainInventory struct {
	*generationRecoveryRuntime
}

func (rt drainInventory) InventoryForWorker(ctx context.Context, id string) ([]process.InventoryItem, error) {
	if id != "node-b" {
		return nil, process.ErrNoLiveWorker
	}
	return rt.Inventory(ctx)
}

func TestRemoteRecoveryRestoresInPoolDrain(t *testing.T) {
	for _, state := range []string{"live", "pending", "unreachable", "ambiguous", "unlabelled", "local exited", "local absent", "local replacement", "local unavailable"} {
		t.Run(state, func(t *testing.T) { testInPoolDrain(t, state) })
	}
}

func testInPoolDrain(t *testing.T, state string) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "live-drain")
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
	provider := "remote_docker"
	if state == "local exited" || state == "local absent" || state == "local replacement" || state == "local unavailable" {
		provider = "docker"
	}
	if err := store.UpsertWorker(db.Worker{NodeID: "node-b", AdvertiseAddr: "worker:8443", Tier: "remote", Status: "up"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running", DesiredState: "draining", Provider: provider, Tier: "remote", WorkerID: "node-b", EndpointURL: "https://worker:8443/old", DeploymentID: &dep.ID,
	}); err != nil {
		t.Fatal(err)
	}
	const url = "https://worker:8443/live"
	item := process.InventoryItem{ContainerID: "live", WorkerID: "node-b", Running: true, URL: url,
		Labels: map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10)}}
	inv := &fakeRemoteRuntime{items: []process.InventoryItem{item}}
	var rt process.Runtime = drainInventory{&generationRecoveryRuntime{done: make(chan struct{}), fakeRemoteRuntime: inv}}
	switch state {
	case "unreachable":
		inv.err = process.ErrNoLiveWorker
	case "pending":
		inv.items[0].URL = ""
	case "ambiguous":
		item.ContainerID = "other"
		inv.items = append(inv.items, item)
	case "unlabelled":
		inv.items[0].Labels = nil
	case "local exited":
		rt = &fakeDockerRuntime{containers: []process.ContainerInfo{{ID: "node-b", State: "exited", Labels: item.Labels}}}
	case "local absent":
		rt = &fakeDockerRuntime{containers: []process.ContainerInfo{}}
	case "local replacement":
		rt = &fakeDockerRuntime{containers: []process.ContainerInfo{{ID: "different", State: "running", Labels: item.Labels}}}
	case "local unavailable":
		rt = &fakeDockerRuntime{listErr: process.ErrNoLiveWorker}
	}
	mgr := process.NewManager(t.TempDir(), rt)
	t.Cleanup(func() { _ = mgr.StopAll() })
	px := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, px, 32, false, "multiplex", nil, mustPrepareRecovery(t, store))
	if state != "live" {
		rows, err := store.ListReplicas(app.ID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows=%v err=%v", rows, err)
		}
		got, err := store.GetAppByID(app.ID)
		if err != nil {
			t.Fatal(err)
		}
		r := rows[0]
		if got.Status == "hibernated" || got.Status == "stopped" || px.HasLiveReplica(app.Slug) {
			t.Errorf("app=%s routed=%t", got.Status, px.HasLiveReplica(app.Slug))
		}
		if state == "local exited" || state == "local absent" {
			if r.Status != "stopped" || r.DesiredState != "running" || r.WorkerID != "" {
				t.Errorf("confirmed exit did not enable replacement: %+v", r)
			}
		} else if r.Status != "running" || r.DesiredState != "draining" || r.WorkerID != "node-b" {
			t.Errorf("uncertain worker lost ownership: %+v", r)
		}
		if state == "local unavailable" {
			docker := rt.(*fakeDockerRuntime)
			docker.listErr = nil
			docker.containers = []process.ContainerInfo{}
			watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 5}, mgr, px, store, nil)
			watcher.RunOnce()
			rows, err = store.ListReplicas(app.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows=%v err=%v", rows, err)
			}
			if r := rows[0]; r.Status != "stopped" || r.DesiredState != "running" || r.WorkerID != "" {
				t.Errorf("no retry after local inventory returned: %+v", r)
			}
			return
		}
		if state != "unreachable" {
			return
		}
		inv.err = nil
		watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 5}, mgr, px, store, nil)
		watcher.RunOnce()
	}
	routes, err := store.ListRoutableReplicas()
	if err != nil || len(routes) != 1 {
		t.Fatalf("routes=%v err=%v", routes, err)
	}
	if r := routes[0].Replica; r.DesiredState != "running" || r.EndpointURL != url || px.ReplicaTargetURL(app.Slug, 0) != url {
		t.Fatalf("recovered route would drain at next sync: desired=%s endpoint=%q", r.DesiredState, r.EndpointURL)
	}
}
