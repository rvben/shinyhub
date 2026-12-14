package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/worker"
)

// liveListener opens a real loopback listener and returns its port. Native
// recovery now validates that the recorded port is actually serving before
// adopting a replica, so tests that exercise the "alive replica" path must
// have something listening — a bare PID is no longer sufficient.
func liveListener(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// startNativeProcess launches a real process-group leader in bundleDir. The
// recovery tests use it to exercise PID/CWD ownership checks and physical
// termination rather than only database projection logic.
func startNativeProcess(t *testing.T, bundleDir string) (int, <-chan error) {
	t.Helper()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("sleep unavailable: %v", err)
	}
	cmd := exec.Command(sleep, "30")
	cmd.Dir = bundleDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start native test process: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Errorf("native test process %d did not exit", cmd.Process.Pid)
		}
	})
	return cmd.Process.Pid, done
}

// fakeDockerRuntime is a process.Runtime that also implements
// lifecycle.ContainerLister, so a Manager can be constructed with it (as the
// default tier) or have it registered to a tier. Recovery routes a replica to
// the container path when its tier's runtime is a ContainerLister.
type fakeDockerRuntime struct {
	containers []process.ContainerInfo
	pids       map[string]int // containerID → host PID
	removed    []string       // container IDs passed to RemoveContainer
	listErr    error
	removeErr  error
}

type scopedDockerSweeper struct {
	runtime *process.DockerRuntime
	slug    string
}

func (s scopedDockerSweeper) ListByLabel(string) ([]process.ContainerInfo, error) {
	return s.runtime.ListByLabel(`{"label":["` + process.LabelSlug + `=` + s.slug + `"]}`)
}

func (s scopedDockerSweeper) RemoveHandle(handle process.RunHandle) error {
	return s.runtime.RemoveContainer(handle.ContainerID)
}

func (f *fakeDockerRuntime) Start(context.Context, process.StartParams, io.Writer) (process.ReplicaEndpoint, error) {
	return process.ReplicaEndpoint{}, nil
}
func (f *fakeDockerRuntime) Signal(process.RunHandle, syscall.Signal) error { return nil }
func (f *fakeDockerRuntime) Wait(context.Context, process.RunHandle) error  { return nil }
func (f *fakeDockerRuntime) Stats(context.Context, process.RunHandle) (*float64, uint64, error) {
	return nil, 0, nil
}
func (f *fakeDockerRuntime) RunOnce(context.Context, process.StartParams, io.Writer) (process.ExitInfo, error) {
	return process.ExitInfo{}, nil
}
func (f *fakeDockerRuntime) HostPreparesDeps() bool    { return false }
func (f *fakeDockerRuntime) AppBindHost() string       { return "0.0.0.0" }
func (f *fakeDockerRuntime) HostProvidesAppData() bool { return true }

func (f *fakeDockerRuntime) ListByLabel(_ string) ([]process.ContainerInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.containers, nil
}

func (f *fakeDockerRuntime) InspectPID(id string) (int, error) {
	if pid, ok := f.pids[id]; ok {
		return pid, nil
	}
	return 0, fmt.Errorf("container %s not found", id)
}

func (f *fakeDockerRuntime) RemoveContainer(id string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removed = append(f.removed, id)
	return nil
}

func (f *fakeDockerRuntime) RemoveHandle(handle process.RunHandle) error {
	return f.RemoveContainer(handle.ContainerID)
}

// mustCreateApp creates a test app and returns it.
func mustCreateApp(t *testing.T, store *db.Store, slug string) *db.App {
	t.Helper()
	if err := store.CreateUser(db.CreateUserParams{Username: "u-" + slug, PasswordHash: "h", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	u, err := store.GetUserByUsername("u-" + slug)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: u.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// mustOpenStore creates an in-memory store with migrations applied.
func mustOpenStore(t *testing.T) *db.Store {
	t.Helper()
	return dbtest.New(t)
}

// mustPrepareRecovery resolves the inputs RecoverProcesses now requires,
// failing the test if the read-only prepare step itself errors. Tests that
// need to exercise a failing prepare step call lifecycle.PrepareRecovery
// directly instead of this helper.
func mustPrepareRecovery(t *testing.T, store *db.Store) *lifecycle.RecoveryInputs {
	t.Helper()
	inputs, err := lifecycle.PrepareRecovery(store)
	if err != nil {
		t.Fatalf("PrepareRecovery: %v", err)
	}
	return inputs
}

func seedRecoveryReplica(t *testing.T, store *db.Store, app *db.App, deployment *db.Deployment) {
	t.Helper()
	deploymentID := deployment.ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running", Provider: "native",
		AppVersion: deployment.Version, DeploymentID: &deploymentID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverProcesses_GenerationCrashBeforePromotePreservesActiveProjection(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "generation-before-promote")
	active, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(active.ID); err != nil {
		t.Fatal(err)
	}
	seedRecoveryReplica(t, store, app, active)

	candidate, err := store.BeginDeployment(app.ID, "v2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
		AppID: app.ID, DeploymentID: candidate.ID, Index: 0, Status: "running", Provider: "native",
	}); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	lifecycle.RecoverProcesses(store, mgr, proxy.New(), 0, false, "", nil, mustPrepareRecovery(t, store))

	replicas, err := store.ListReplicas(app.ID)
	if err != nil || len(replicas) != 1 {
		t.Fatalf("active projection after recovery = %+v, err=%v", replicas, err)
	}
	if replicas[0].DeploymentID == nil || *replicas[0].DeploymentID != active.ID {
		t.Fatalf("active projection deployment = %v, want %d", replicas[0].DeploymentID, active.ID)
	}
	generationRows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil || len(generationRows) != 0 {
		t.Fatalf("PID-less candidate cleanup ledger = %+v, err=%v; want empty even without adopted authority", generationRows, err)
	}
}

func TestRecoverProcesses_GenerationCrashAfterPromotePublishesCandidateProjection(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "generation-after-promote")
	old, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(old.ID); err != nil {
		t.Fatal(err)
	}
	seedRecoveryReplica(t, store, app, old)

	candidate, err := store.BeginDeployment(app.ID, "v2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, deployment := range []*db.Deployment{old, candidate} {
		if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
			AppID: app.ID, DeploymentID: deployment.ID, Index: 0, Status: "running", Provider: "native",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PromoteDeployment(candidate.ID); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	lifecycle.RecoverProcesses(store, mgr, proxy.New(), 0, false, "", nil, mustPrepareRecovery(t, store))

	replicas, err := store.ListReplicas(app.ID)
	if err != nil || len(replicas) != 1 {
		t.Fatalf("candidate projection after recovery = %+v, err=%v", replicas, err)
	}
	if replicas[0].DeploymentID == nil || *replicas[0].DeploymentID != candidate.ID {
		t.Fatalf("candidate projection deployment = %v, want %d", replicas[0].DeploymentID, candidate.ID)
	}
	if replicas[0].AppVersion != candidate.Version {
		t.Fatalf("candidate projection version = %q, want %q", replicas[0].AppVersion, candidate.Version)
	}
	generationRows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil || len(generationRows) != 0 {
		t.Fatalf("PID-less old generation cleanup ledger = %+v, err=%v; want empty even without adopted authority", generationRows, err)
	}
}

func TestRecoverProcesses_GenerationCrashAfterPromoteStopsRealOldProcessAndAdoptsCandidate(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "generation-real-processes")
	oldBundle := t.TempDir()
	old, err := store.BeginDeployment(app.ID, "v1", oldBundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(old.ID); err != nil {
		t.Fatal(err)
	}
	candidateBundle := t.TempDir()
	candidate, err := store.BeginDeployment(app.ID, "v2", candidateBundle)
	if err != nil {
		t.Fatal(err)
	}

	oldPID, oldDone := startNativeProcess(t, oldBundle)
	candidatePID, _ := startNativeProcess(t, candidateBundle)
	oldPort, candidatePort := liveListener(t), liveListener(t)
	oldID := old.ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &oldPID, Port: &oldPort,
		Status: db.ReplicaStatusRunning, Provider: "native",
		AppVersion: old.Version, DesiredState: "running", DeploymentID: &oldID,
	}); err != nil {
		t.Fatal(err)
	}
	for _, replica := range []db.UpsertDeploymentReplicaParams{
		{AppID: app.ID, DeploymentID: old.ID, Index: 0, PID: &oldPID, Port: &oldPort, Status: db.ReplicaStatusRunning, Provider: "native"},
		{AppID: app.ID, DeploymentID: candidate.ID, Index: 0, PID: &candidatePID, Port: &candidatePort, Status: db.ReplicaStatusRunning, Provider: "native"},
	} {
		if err := store.UpsertDeploymentReplica(replica); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(candidate.ID); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	t.Cleanup(func() { _ = mgr.Stop(app.Slug) })

	select {
	case <-oldDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("old generation process %d survived recovery", oldPID)
	}
	info, ok := mgr.GetReplica(app.Slug, 0)
	if !ok || info.PID != candidatePID || info.DeploymentID != candidate.ID || info.AppVersion != candidate.Version {
		t.Fatalf("adopted replica = %+v, ok=%v; want candidate PID %d deployment %d", info, ok, candidatePID, candidate.ID)
	}
	if got := prx.ReplicaTargetURL(app.Slug, 0); got != "http://127.0.0.1:"+strconv.Itoa(candidatePort) {
		t.Fatalf("proxy target = %q, want candidate port %d", got, candidatePort)
	}
	rows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("reconciled generation identities = %+v, err=%v", rows, err)
	}
}

func TestRecoverProcesses_PreCommitCleanupFailureStillRoutesAuthoritativeGeneration(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "generation-precommit-cleanup-fails")
	oldBundle := t.TempDir()
	old, err := store.BeginDeployment(app.ID, "v1", oldBundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(old.ID); err != nil {
		t.Fatal(err)
	}
	candidate, err := store.BeginDeployment(app.ID, "v2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldPID, _ := startNativeProcess(t, oldBundle)
	oldPort := liveListener(t)
	oldID := old.ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &oldPID, Port: &oldPort,
		Status: db.ReplicaStatusRunning, Provider: "native", AppVersion: old.Version,
		DesiredState: "running", DeploymentID: &oldID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
		AppID: app.ID, DeploymentID: old.ID, Index: 0, PID: &oldPID, Port: &oldPort,
		Status: db.ReplicaStatusRunning, Provider: "native",
	}); err != nil {
		t.Fatal(err)
	}
	wrongPID, wrongPort := os.Getpid(), 29991
	if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
		AppID: app.ID, DeploymentID: candidate.ID, Index: 0, PID: &wrongPID, Port: &wrongPort,
		Status: db.ReplicaStatusRunning, Provider: "native",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	t.Cleanup(func() { _ = mgr.Stop(app.Slug) })
	if info, ok := mgr.GetReplica(app.Slug, 0); !ok || info.PID != oldPID || info.DeploymentID != old.ID {
		t.Fatalf("authoritative old generation not adopted: info=%+v ok=%v", info, ok)
	}
	if got := prx.ReplicaTargetURL(app.Slug, 0); got == "" {
		t.Fatal("authoritative old generation was not routed")
	}
	rows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].DeploymentID != candidate.ID {
		t.Fatalf("failed cleanup ledger = %+v, err=%v; want candidate retained", rows, err)
	}
}

func TestRecoverProcesses_PostCommitCleanupFailureStillRoutesAuthoritativeGeneration(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "generation-postcommit-cleanup-fails")
	old, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(old.ID); err != nil {
		t.Fatal(err)
	}
	candidateBundle := t.TempDir()
	candidate, err := store.BeginDeployment(app.ID, "v2", candidateBundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(candidate.ID); err != nil {
		t.Fatal(err)
	}
	candidatePID, _ := startNativeProcess(t, candidateBundle)
	candidatePort := liveListener(t)
	candidateID := candidate.ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &candidatePID, Port: &candidatePort,
		Status: db.ReplicaStatusRunning, Provider: "native", AppVersion: candidate.Version,
		DesiredState: "running", DeploymentID: &candidateID,
	}); err != nil {
		t.Fatal(err)
	}
	wrongPID, wrongPort := os.Getpid(), 29992
	if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
		AppID: app.ID, DeploymentID: old.ID, Index: 0, PID: &wrongPID, Port: &wrongPort,
		Status: db.ReplicaStatusRunning, Provider: "native",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	t.Cleanup(func() { _ = mgr.Stop(app.Slug) })
	if info, ok := mgr.GetReplica(app.Slug, 0); !ok || info.PID != candidatePID || info.DeploymentID != candidate.ID {
		t.Fatalf("authoritative candidate not adopted: info=%+v ok=%v", info, ok)
	}
	if got := prx.ReplicaTargetURL(app.Slug, 0); got == "" {
		t.Fatal("authoritative candidate was not routed")
	}
	rows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].DeploymentID != old.ID {
		t.Fatalf("failed cleanup ledger = %+v, err=%v; want old generation retained", rows, err)
	}
}

func TestRecoverProcesses_DeferredRetirementStopsOldAfterRoutingCandidate(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "generation-deferred-retirement")
	oldBundle := t.TempDir()
	old, err := store.BeginDeployment(app.ID, "v1", oldBundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(old.ID); err != nil {
		t.Fatal(err)
	}
	candidateBundle := t.TempDir()
	candidate, err := store.BeginDeployment(app.ID, "v2", candidateBundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(candidate.ID); err != nil {
		t.Fatal(err)
	}
	oldPID, oldDone := startNativeProcess(t, oldBundle)
	candidatePID, _ := startNativeProcess(t, candidateBundle)
	oldPort, candidatePort := liveListener(t), liveListener(t)
	candidateID := candidate.ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &candidatePID, Port: &candidatePort,
		Status: db.ReplicaStatusRunning, Provider: "native", AppVersion: candidate.Version,
		DesiredState: "running", DeploymentID: &candidateID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
		AppID: app.ID, DeploymentID: old.ID, Index: 0, PID: &oldPID, Port: &oldPort,
		Status: db.ReplicaStatusRunning, Provider: "native",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	t.Cleanup(func() { _ = mgr.Stop(app.Slug) })
	if info, ok := mgr.GetReplica(app.Slug, 0); !ok || info.PID != candidatePID {
		t.Fatalf("candidate not adopted before cleanup: info=%+v ok=%v", info, ok)
	}
	if got := prx.ReplicaTargetURL(app.Slug, 0); got == "" {
		t.Fatal("candidate was not routed")
	}
	select {
	case <-oldDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("deferred old process %d survived recovery", oldPID)
	}
	rows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("deferred cleanup ledger = %+v, err=%v; want cleared", rows, err)
	}
}

func TestRecoverProcesses_DeadPID(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "myapp")

	release, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(release.ID); err != nil {
		t.Fatal(err)
	}
	const runID = "11111111-1111-4111-8111-111111111111"
	if err := store.CreateAppLogRun(db.CreateAppLogRunParams{RunID: runID, AppID: app.ID, DeploymentID: &release.ID, ReplicaIndex: 0, Status: "running", StartedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	// Set up a replica with a dead PID.
	port, pid := 20001, 99999999
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pid, Port: &port, Status: "running", DeploymentID: &release.ID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='myapp'`)

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	run, err := store.GetAppLogRun(app.ID, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "crashed" || run.FinishedAt == nil {
		t.Errorf("dead run left open: %+v", run)
	}

	// A running app whose process did not survive the restart is marked
	// "hibernated" (not "stopped") so the warm-restore pass re-boots it - it
	// survives the restart instead of being stranded down.
	a, err := store.GetAppBySlug("myapp")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != "hibernated" {
		t.Errorf("expected status=hibernated after recovery of dead PID, got %s", a.Status)
	}
}

func TestRecoverProcesses_DockerActivationSurgeRealDaemon(t *testing.T) {
	runtime, err := process.NewDockerRuntime("/var/run/docker.sock", "alpine:3", "alpine:3", "host")
	if err != nil {
		t.Skipf("Docker daemon unavailable: %v", err)
	}
	store := mustOpenStore(t)
	slug := fmt.Sprintf("activation-docker-%d", time.Now().UnixNano())
	app := mustCreateApp(t, store, slug)
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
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
	exit := 0
	activation, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
		RunID: runID, Status: "succeeded", ExitCode: &exit, FinishedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	start := func(deploymentID int64, version string, port int) process.ReplicaEndpoint {
		t.Helper()
		endpoint, startErr := runtime.Start(context.Background(), process.StartParams{
			Slug: slug, Index: 1, Dir: dep.BundleDir, Port: port, Tier: "local",
			Command: []string{"sh", "-c", "sleep 120"}, DeploymentID: deploymentID, AppVersion: version,
		}, io.Discard)
		if startErr != nil {
			t.Skipf("Docker image/runtime precondition unavailable: %v", startErr)
		}
		return endpoint
	}
	owned := start(dep.ID, dep.Version, 22301)
	t.Cleanup(func() { _ = runtime.RemoveContainer(owned.WorkerID) })
	orphan := start(dep.ID+999, "wrong-deployment", 22302)
	t.Cleanup(func() { _ = runtime.RemoveContainer(orphan.WorkerID) })
	pid, err := runtime.InspectPID(owned.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	port := 22301
	if err := store.UpsertActivationReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, PID: &pid, Port: &port, Status: db.ReplicaStatusRunning,
		Provider: "docker", Tier: "local", EndpointURL: owned.URL, WorkerID: owned.WorkerID,
		AppVersion: dep.Version, DesiredState: "running", DeploymentID: &dep.ID,
	}, activation.TargetGeneration, activation.ID); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), runtime)
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	info, ok := mgr.GetReplica(slug, 1)
	if !ok || info.WorkerID != owned.WorkerID || info.DeploymentID != dep.ID || info.AppVersion != dep.Version {
		t.Fatalf("recovered Docker surge=%+v ok=%v, want exact owned container %s", info, ok, owned.WorkerID)
	}

	lifecycle.SweepOrphanContainers(mgr, scopedDockerSweeper{runtime: runtime, slug: slug})
	if _, err := runtime.InspectPID(owned.WorkerID); err != nil {
		t.Fatalf("owned activation container removed by sweep: %v", err)
	}
	if _, err := runtime.InspectPID(orphan.WorkerID); err == nil {
		t.Fatal("same-slot wrong-deployment orphan survived sweep")
	}
}

func TestRecoverProcesses_QuarantinesActivationPIDWithMismatchedBundleIdentity(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "activation-quarantine")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
		t.Fatal(err)
	}
	pid, port, activationID := os.Getpid(), 21300, int64(99)
	if err := store.UpsertActivationReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, PID: &pid, Port: &port, Status: "starting",
		Provider: "native", Tier: "local", EndpointURL: "http://127.0.0.1:21300",
		AppVersion: dep.Version, DesiredState: "running", DeploymentID: &dep.ID,
	}, 1, activationID); err != nil {
		t.Fatal(err)
	}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	rows, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Index == 1 {
			if row.Status != "starting" || row.PID == nil || *row.PID != pid {
				t.Fatalf("quarantined activation identity changed: %+v", row)
			}
			if _, ok := mgr.GetReplica(app.Slug, 1); ok {
				t.Fatal("mismatched PID was adopted despite failing bundle identity")
			}
			return
		}
	}
	t.Fatal("recovery deleted activation row whose PID identity was unverifiable")
}

func TestRecoverProcesses_NoPID(t *testing.T) {
	store := mustOpenStore(t)
	mustCreateApp(t, store, "myapp")

	// Simulate status=running with no replicas (corrupted state).
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='myapp'`)

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store)) // must not panic

	a, err := store.GetAppBySlug("myapp")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != "stopped" {
		t.Errorf("expected stopped, got %s", a.Status)
	}
}

func TestRecoverProcesses_AlivePID(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "myapp")

	port, pid := liveListener(t), os.Getpid() // alive PID + a real listener
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pid, Port: &port, Status: "running",
	}); err != nil {
		t.Fatal(err)
	}
	runID := "11111111-1111-4111-8111-111111111111"
	if err := store.CreateAppLogRun(db.CreateAppLogRunParams{
		RunID: runID, AppID: app.ID, ReplicaIndex: 0,
		Status: "running", StartedAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='myapp'`)

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	// App should still be running in the DB.
	a, err := store.GetAppBySlug("myapp")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != "running" {
		t.Errorf("expected status=running for alive PID, got %s", a.Status)
	}

	// Manager should have the replica entry.
	info, ok := mgr.GetReplica("myapp", 0)
	if !ok {
		t.Error("expected manager to have myapp replica 0 after recovery")
	} else if info.AppID != app.ID || info.PID != pid || info.LogRunID != runID {
		t.Errorf("recovered process = %+v, want app %d, PID %d, and log run %s", info, app.ID, pid, runID)
	}
}

func TestRecovery_PartialPool(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "partial-pool")

	// Give app 2 replicas in DB.
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=2 WHERE slug='partial-pool'`); err != nil {
		t.Fatal(err)
	}

	// Replica 0: alive (current process PID) with a real listener.
	pidAlive, port0 := os.Getpid(), liveListener(t)
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pidAlive, Port: &port0, Status: "running",
	}); err != nil {
		t.Fatal(err)
	}

	// Replica 1: dead PID.
	pidDead, port1 := 99999999, 20012
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, PID: &pidDead, Port: &port1, Status: "running",
	}); err != nil {
		t.Fatal(err)
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	// Replica 0 adopted, replica 1 not.
	if _, ok := mgr.GetReplica("partial-pool", 0); !ok {
		t.Error("expected replica 0 adopted")
	}
	if _, ok := mgr.GetReplica("partial-pool", 1); ok {
		t.Error("expected replica 1 NOT adopted")
	}

	// App stays running (at least one replica alive).
	a, _ := store.GetAppBySlug("partial-pool")
	if a.Status != "running" {
		t.Errorf("expected app running, got %s", a.Status)
	}

	// Replica 1 marked crashed in the replica table.
	reps, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	var rep1 *db.Replica
	for _, r := range reps {
		if r.Index == 1 {
			rep1 = r
			break
		}
	}
	if rep1 == nil || rep1.Status != "crashed" {
		t.Errorf("expected replica 1 status=crashed, got %+v", rep1)
	}
}

func TestRecoverDockerProcesses(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()

	app := mustCreateApp(t, store, "docker-app")
	port := 20500
	pid := 99001
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pid, Port: &port, Status: "running",
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='docker-app'`)

	rt := &fakeDockerRuntime{
		containers: []process.ContainerInfo{
			{ID: "cont-abc", Labels: map[string]string{
				process.LabelSlug:         "docker-app",
				process.LabelReplicaIndex: "0",
			}},
		},
		pids: map[string]int{"cont-abc": 99001},
	}
	mgr := process.NewManager(t.TempDir(), rt)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	info, ok := mgr.GetReplica("docker-app", 0)
	if !ok {
		t.Fatal("expected docker-app to be adopted after recovery")
	}
	if info.Port != port {
		t.Errorf("expected port %d, got %d", port, info.Port)
	}
	if info.PID != pid {
		t.Errorf("expected pid %d, got %d", pid, info.PID)
	}
}

func TestRecoverDockerProcesses_ExitedContainerIsRejectedThenSwept(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "docker-exited")
	port, pid := 20510, 99002
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pid, Port: &port, Status: "running",
		Provider: "docker", Tier: "default", WorkerID: "cont-exited",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='docker-exited'`); err != nil {
		t.Fatal(err)
	}
	rt := &fakeDockerRuntime{
		containers: []process.ContainerInfo{{
			ID: "cont-exited", State: "exited", Labels: map[string]string{
				process.LabelManaged: "true", process.LabelSlug: "docker-exited", process.LabelReplicaIndex: "0",
			},
		}},
		pids: map[string]int{"cont-exited": 0},
	}
	mgr := process.NewManager(t.TempDir(), rt)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	if _, adopted := mgr.GetReplica("docker-exited", 0); adopted {
		t.Fatal("exited container was adopted and exposed as running")
	}
	if target := prx.ReplicaTargetURL("docker-exited", 0); target != "" {
		t.Fatalf("exited container was routed at %q", target)
	}
	lifecycle.SweepOrphanContainers(mgr, rt)
	if len(rt.removed) != 1 || rt.removed[0] != "cont-exited" {
		t.Fatalf("exited container sweep=%v, want [cont-exited]", rt.removed)
	}
}

// TestRecoverProcesses_ReapsFrozenWarmContainer: a suspended/warm container that
// survived a restart is force-removed (it cannot be re-adopted warm) and its row
// downgraded to stopped/warm so a later expansion cold-boots a fresh container.
func TestRecoverProcesses_ReapsFrozenWarmContainer(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()

	app := mustCreateApp(t, store, "docker-app")
	port := 20500
	pid := 99001
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pid, Port: &port, Status: "suspended",
		DesiredState: db.ReplicaDesiredWarm,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='docker-app'`)

	rt := &fakeDockerRuntime{
		containers: []process.ContainerInfo{
			{ID: "cont-abc", Labels: map[string]string{
				process.LabelSlug:         "docker-app",
				process.LabelReplicaIndex: "0",
			}},
		},
		pids: map[string]int{"cont-abc": 99001},
	}
	mgr := process.NewManager(t.TempDir(), rt)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	if len(rt.removed) != 1 || rt.removed[0] != "cont-abc" {
		t.Fatalf("removed = %v, want [cont-abc] (paused container reaped)", rt.removed)
	}
	reps, err := store.ListReplicas(app.ID)
	if err != nil || len(reps) != 1 {
		t.Fatalf("ListReplicas = %v, %v", reps, err)
	}
	if reps[0].Status != "stopped" || reps[0].DesiredState != db.ReplicaDesiredWarm {
		t.Fatalf("row = %s/%s, want stopped/%s", reps[0].Status, reps[0].DesiredState, db.ReplicaDesiredWarm)
	}
	if _, ok := mgr.GetReplica("docker-app", 0); ok {
		t.Error("frozen warm container must not be adopted as running")
	}
}

func TestRecoverDockerProcesses_OrphanMarkedStopped(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()

	if err := store.CreateUser(db.CreateUserParams{
		Username: "u2", PasswordHash: "x", Role: "developer",
	}); err != nil {
		t.Fatal(err)
	}
	user, _ := store.GetUserByUsername("u2")

	// Create two apps both marked as running in the DB.
	for _, slug := range []string{"alive-app", "orphan-app"} {
		if _, err := store.CreateApp(db.CreateAppParams{
			Slug: slug, Name: slug, OwnerID: user.ID,
		}); err != nil {
			t.Fatal(err)
		}
		a, _ := store.GetAppBySlug(slug)
		port := 20600
		pid := 99002
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID: a.ID, Index: 0, PID: &pid, Port: &port, Status: "running",
		}); err != nil {
			t.Fatal(err)
		}
		store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug=?`, slug)
	}

	// Only "alive-app" has a running container.
	rt := &fakeDockerRuntime{
		containers: []process.ContainerInfo{
			{ID: "cont-alive", Labels: map[string]string{
				process.LabelSlug:         "alive-app",
				process.LabelReplicaIndex: "0",
			}},
		},
		pids: map[string]int{"cont-alive": 99002},
	}
	mgr := process.NewManager(t.TempDir(), rt)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	// "alive-app" should be adopted.
	if _, ok := mgr.GetReplica("alive-app", 0); !ok {
		t.Error("expected alive-app to be adopted")
	}

	// "orphan-app" should NOT be in the manager.
	if _, ok := mgr.GetReplica("orphan-app", 0); ok {
		t.Error("expected orphan-app to not be adopted (no container found)")
	}

	// "orphan-app" (its container vanished) is marked "hibernated" so the
	// warm-restore pass re-boots it, rather than being stranded "stopped".
	orphan, err := store.GetApp("orphan-app")
	if err != nil {
		t.Fatalf("GetApp: %v", err)
	}
	if orphan.Status != "hibernated" {
		t.Errorf("expected orphan-app status=hibernated, got %s", orphan.Status)
	}
}

func TestRecoverDockerProcesses_MultiReplica(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "multi-docker")

	// Two replicas in DB.
	port0, pid0, port1, pid1 := 20700, 99010, 20701, 99011
	if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, PID: &pid0, Port: &port0, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 1, PID: &pid1, Port: &port1, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=2 WHERE slug='multi-docker'`)

	rt := &fakeDockerRuntime{
		containers: []process.ContainerInfo{
			{ID: "c0", Labels: map[string]string{process.LabelSlug: "multi-docker", process.LabelReplicaIndex: "0"}},
			{ID: "c1", Labels: map[string]string{process.LabelSlug: "multi-docker", process.LabelReplicaIndex: "1"}},
		},
		pids: map[string]int{"c0": pid0, "c1": pid1},
	}
	mgr := process.NewManager(t.TempDir(), rt)
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	if _, ok := mgr.GetReplica("multi-docker", 0); !ok {
		t.Error("want replica 0 adopted")
	}
	if _, ok := mgr.GetReplica("multi-docker", 1); !ok {
		t.Error("want replica 1 adopted")
	}
}

func TestRecovery_NilPIDBecomesWakeable(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "nil-pid")

	port := 20099
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: nil, Port: &port, Status: "running",
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='nil-pid'`)

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	reps, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reps) != 1 || reps[0].Status != "stopped" || reps[0].DesiredState != "stopped" {
		t.Fatalf("replica after nil-PID recovery = %+v, want stopped/stopped", reps)
	}
	if reps[0].LastExit == nil || reps[0].LastExit.Reason != "no PID recorded" || reps[0].LastExit.CrashCount != 1 {
		t.Fatalf("last exit after nil-PID recovery = %+v, want preserved diagnostic", reps[0].LastExit)
	}
	recovered, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Status != "hibernated" {
		t.Fatalf("app after nil-PID recovery = %q, want hibernated", recovered.Status)
	}
}

func TestRecoverDockerProcesses_IdxBeyondPool(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "shrunk-docker")

	// The app was scaled down to 1 replica, but a stale replica row and its
	// container at index 1 survive from before the scale-down. Both indexes
	// still have a live container; recovery must adopt idx 0 (within the pool)
	// and skip idx 1 (r.Index >= app.Replicas).
	port0, pid0 := 20800, 99020
	port1, pid1 := 20801, 99021
	if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, PID: &pid0, Port: &port0, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 1, PID: &pid1, Port: &port1, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='shrunk-docker'`)

	rt := &fakeDockerRuntime{
		containers: []process.ContainerInfo{
			{ID: "c0", Labels: map[string]string{process.LabelSlug: "shrunk-docker", process.LabelReplicaIndex: "0"}},
			{ID: "c1", Labels: map[string]string{process.LabelSlug: "shrunk-docker", process.LabelReplicaIndex: "1"}},
		},
		pids: map[string]int{"c0": pid0, "c1": pid1},
	}
	mgr := process.NewManager(t.TempDir(), rt)
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	// idx 0 is within the pool of 1 → adopted.
	if _, ok := mgr.GetReplica("shrunk-docker", 0); !ok {
		t.Error("expected in-pool replica 0 to be adopted")
	}
	// idx 1 is beyond the pool of 1 → skipped despite a live container.
	if _, ok := mgr.GetReplica("shrunk-docker", 1); ok {
		t.Error("expected out-of-pool replica 1 to be skipped")
	}
	// One replica adopted, so the app stays running.
	a, _ := store.GetAppBySlug("shrunk-docker")
	if a.Status != "running" {
		t.Errorf("expected running, got %s", a.Status)
	}
}

// TestRecoverProcesses_MixedTier exercises an app whose replicas span a native
// default tier and a container-backed burst tier. Recovery must route each
// replica to its tier's runtime: the native replica through the PID path and
// the burst replica through the container path, adopting both.
func TestRecoverProcesses_MixedTier(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "mixed-tier")

	// Replica 0 on the native default tier: alive PID + a real listener.
	pidNative, portNative := os.Getpid(), liveListener(t)
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pidNative, Port: &portNative,
		Status: "running", Provider: "native", Tier: "local",
	}); err != nil {
		t.Fatal(err)
	}
	// Replica 1 on the container-backed "burst" tier.
	pidBurst, portBurst := 99030, 20900
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, PID: &pidBurst, Port: &portBurst,
		Status: "running", Provider: "docker", Tier: "burst",
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=2 WHERE slug='mixed-tier'`)

	burst := &fakeDockerRuntime{
		containers: []process.ContainerInfo{
			{ID: "cb1", Labels: map[string]string{process.LabelSlug: "mixed-tier", process.LabelReplicaIndex: "1"}},
		},
		pids: map[string]int{"cb1": pidBurst},
	}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("burst", burst)
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	if info, ok := mgr.GetReplica("mixed-tier", 0); !ok {
		t.Error("expected native replica 0 to be adopted")
	} else if info.PID != pidNative {
		t.Errorf("native replica: expected pid %d, got %d", pidNative, info.PID)
	}
	if info, ok := mgr.GetReplica("mixed-tier", 1); !ok {
		t.Error("expected burst replica 1 to be adopted")
	} else if info.PID != pidBurst {
		t.Errorf("burst replica: expected pid %d, got %d", pidBurst, info.PID)
	}

	a, _ := store.GetAppBySlug("mixed-tier")
	if a.Status != "running" {
		t.Errorf("expected running, got %s", a.Status)
	}
}

func TestRecoverProcesses_MixedTierStartingActivationPreservesDockerIdentityUntilRemoval(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "mixed-tier-starting-activation")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, app.ID); err != nil {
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

	pid, port := 99100, 21910
	const containerID = "burst-starting"
	if err := store.UpsertActivationReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, PID: &pid, Port: &port, Status: "starting",
		Provider: "docker", Tier: "burst", EndpointURL: "http://127.0.0.1:21910", WorkerID: containerID,
		AppVersion: dep.Version, DesiredState: "running", DeploymentID: &dep.ID,
	}, activation.TargetGeneration, activation.ID); err != nil {
		t.Fatal(err)
	}
	burst := &fakeDockerRuntime{
		containers: []process.ContainerInfo{{
			ID: containerID, State: "running", Labels: map[string]string{
				process.LabelManaged: "true", process.LabelSlug: app.Slug,
				process.LabelReplicaIndex: "1", process.LabelTier: "burst",
			},
		}},
		pids: map[string]int{containerID: pid},
	}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("burst", burst)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
	rows, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	var recovered *db.Replica
	for _, row := range rows {
		if row.Index == 1 {
			recovered = row
			break
		}
	}
	if recovered == nil {
		t.Fatal("starting activation row disappeared during recovery")
	}
	if recovered.Status != "crashed" || recovered.Tier != "burst" || recovered.WorkerID != containerID ||
		recovered.PID == nil || *recovered.PID != pid || recovered.ActivationID == nil || *recovered.ActivationID != activation.ID {
		t.Fatalf("recovery erased activation container identity: %+v", recovered)
	}
	if _, adopted := mgr.GetReplica(app.Slug, 1); adopted {
		t.Fatal("pre-health activation container was adopted into routing")
	}

	burst.removeErr = errors.New("daemon unavailable")
	lifecycle.SweepOrphanContainersForTiers(mgr, []string{"local", "burst"})
	if len(burst.removed) != 0 {
		t.Fatalf("failed removal reported success: %v", burst.removed)
	}
	rows, err = store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Index == 1 && (row.Tier != "burst" || row.WorkerID != containerID) {
			t.Fatalf("best-effort sweep failure erased durable ownership: %+v", row)
		}
	}

	burst.removeErr = nil
	lifecycle.SweepOrphanContainersForTiers(mgr, []string{"local", "burst"})
	if len(burst.removed) != 1 || burst.removed[0] != containerID {
		t.Fatalf("cross-tier sweep removed=%v, want [%s]", burst.removed, containerID)
	}
}

// TestRecoveryRegistersPersistedEndpointURL verifies that when a replica row
// carries a non-empty endpoint_url, recovery registers that exact URL with the
// proxy rather than constructing a fresh localhost URL from the port alone.
func TestRecoveryRegistersPersistedEndpointURL(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "rec-endpoint")

	pid := os.Getpid()
	port := liveListener(t) // real listener so validateNativeProcess passes
	endpoint := fmt.Sprintf("http://worker-host.internal:%d", port)

	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID:        app.ID,
		Index:        0,
		PID:          &pid,
		Port:         &port,
		Status:       "running",
		Provider:     "native",
		Tier:         "local",
		EndpointURL:  endpoint,
		WorkerID:     strconv.Itoa(pid),
		DesiredState: "running",
	}); err != nil {
		t.Fatalf("seed replica: %v", err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='rec-endpoint'`)

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	if got := prx.ReplicaTargetURL("rec-endpoint", 0); got != endpoint {
		t.Fatalf("recovered replica registered %q; want stored endpoint %q", got, endpoint)
	}
}

// fakeRemoteRuntime is a process.Runtime that also implements
// process.ReplicaInventory, standing in for a remote tier whose replicas live
// on a separate worker and are reconciled from the agent inventory.
type fakeRemoteRuntime struct {
	items []process.InventoryItem
	err   error
}

func (f *fakeRemoteRuntime) Start(context.Context, process.StartParams, io.Writer) (process.ReplicaEndpoint, error) {
	return process.ReplicaEndpoint{}, nil
}
func (f *fakeRemoteRuntime) Signal(process.RunHandle, syscall.Signal) error { return nil }
func (f *fakeRemoteRuntime) Wait(context.Context, process.RunHandle) error  { return nil }
func (f *fakeRemoteRuntime) Stats(context.Context, process.RunHandle) (*float64, uint64, error) {
	return nil, 0, nil
}
func (f *fakeRemoteRuntime) RunOnce(context.Context, process.StartParams, io.Writer) (process.ExitInfo, error) {
	return process.ExitInfo{}, nil
}
func (f *fakeRemoteRuntime) HostPreparesDeps() bool    { return false }
func (f *fakeRemoteRuntime) AppBindHost() string       { return "0.0.0.0" }
func (f *fakeRemoteRuntime) HostProvidesAppData() bool { return true }
func (f *fakeRemoteRuntime) Inventory(context.Context) ([]process.InventoryItem, error) {
	return f.items, f.err
}

func TestRecoverProcesses_RemoteTierAdoptsByDeploymentID(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "remote-app")

	depID := mustCreateDeploymentInDir(t, store, app.ID, t.TempDir()).ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running",
		Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-a", DeploymentID: &depID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='remote-app'`)

	remote := &fakeRemoteRuntime{items: []process.InventoryItem{
		{ContainerID: "c-1", Running: true, URL: "https://w:8443/v1/data/tok", WorkerID: "node-a",
			Labels: map[string]string{
				process.LabelSlug: "remote-app", process.LabelReplicaIndex: "0",
				process.LabelDeploymentID: strconv.FormatInt(depID, 10),
			}},
	}}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("remote", remote)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	info, ok := mgr.GetReplica("remote-app", 0)
	if !ok {
		t.Fatal("expected remote replica 0 adopted from inventory")
	}
	if info.EndpointURL != "https://w:8443/v1/data/tok" {
		t.Errorf("adopted EndpointURL = %q, want inventory URL", info.EndpointURL)
	}
	if got := prx.ReplicaTargetURL("remote-app", 0); got != "https://w:8443/v1/data/tok" {
		t.Errorf("proxy target = %q, want inventory URL", got)
	}
	a, _ := store.GetAppBySlug("remote-app")
	if a.Status != "running" {
		t.Errorf("expected app running, got %s", a.Status)
	}
}

// TestRecoverProcesses_UnreachableUpWorkerLeavesReplicaRunning asserts that when
// a tier's inventory is only partial (one worker could not be queried) but that
// worker is still up in the registry, the replica it owns is left running rather
// than marked lost. A still-up worker is merely unreachable for this one-shot
// startup scan (a transient blip); marking it lost would let the watcher's
// tier-gated healing re-place the slot onto a sibling worker while the original
// container keeps running, orphaning it. The WorkerDownMonitor owns the up->down
// transition and will lose the replica only if the heartbeat genuinely goes
// stale. The app must still be kept out of stopped.
func TestRecoverProcesses_UnreachableUpWorkerLeavesReplicaRunning(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "partial-app")

	// node-b owns the replica and is still up in the registry (its inventory
	// request merely failed for this scan); node-a is a healthy sibling on the
	// same tier, which is exactly the multi-worker case where premature healing
	// would orphan node-b's container.
	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-b", AdvertiseAddr: "b:8443", Tier: "remote", Status: "up",
	}); err != nil {
		t.Fatal(err)
	}
	depID := mustCreateDeploymentInDir(t, store, app.ID, t.TempDir()).ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running",
		Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-b", DeploymentID: &depID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='partial-app'`)

	remote := &fakeRemoteRuntime{
		items: nil,
		err:   &process.PartialInventoryError{Workers: []string{"node-b"}},
	}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("remote", remote)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	a, _ := store.GetAppBySlug("partial-app")
	if a.Status == "stopped" {
		t.Errorf("app marked stopped; an unreachable worker must not stop a live app")
	}
	reps, _ := store.ListReplicas(app.ID)
	if len(reps) != 1 || reps[0].Status != db.ReplicaStatusRunning {
		t.Errorf("replica status = %+v, want %q (still-up worker must not be healed)", reps, db.ReplicaStatusRunning)
	}
}

// TestRecoverProcesses_UnreachableDownWorkerMarksReplicaLost asserts that when
// the owning worker has already been declared down, recovery marks its
// indeterminate replica lost so the watcher re-places it. This is necessary
// because ListWorkersStale skips rows already marked down, so the
// WorkerDownMonitor never re-loses an already-down worker's replicas; recovery is
// the one pass that enters them into the lost-healing path.
func TestRecoverProcesses_UnreachableDownWorkerMarksReplicaLost(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "down-worker-app")

	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-b", AdvertiseAddr: "b:8443", Tier: "remote", Status: "down",
	}); err != nil {
		t.Fatal(err)
	}
	depID := mustCreateDeploymentInDir(t, store, app.ID, t.TempDir()).ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running",
		Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-b", DeploymentID: &depID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='down-worker-app'`)

	remote := &fakeRemoteRuntime{
		items: nil,
		err:   &process.PartialInventoryError{Workers: []string{"node-b"}},
	}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("remote", remote)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	a, _ := store.GetAppBySlug("down-worker-app")
	if a.Status == "stopped" {
		t.Errorf("app marked stopped; an indeterminate replica must not stop a live app")
	}
	reps, _ := store.ListReplicas(app.ID)
	if len(reps) != 1 || reps[0].Status != db.ReplicaStatusLost {
		t.Errorf("replica status = %+v, want %q so the watcher re-places a down worker's slot", reps, db.ReplicaStatusLost)
	}
	// The lost replica must keep its tier and worker identity: the watcher's
	// lost-replica healing is gated on the replica's tier.
	if len(reps) == 1 && (reps[0].Tier != "remote" || reps[0].WorkerID != "node-b") {
		t.Errorf("lost replica tier/worker = %q/%q, want %q/%q preserved for healing",
			reps[0].Tier, reps[0].WorkerID, "remote", "node-b")
	}
}

// TestRecoverProcesses_TotalInventoryOutageLeavesUpWorkerRunning asserts that
// when a tier's inventory fails wholesale (a plain, non-partial error) but the
// replica's owning worker is still up in the registry, recovery neither stops
// the app nor marks the replica lost. A full-tier inventory outage at
// control-plane startup is treated like any other transient unreachability: a
// still-up worker is left for the WorkerDownMonitor to lose only if its
// heartbeat genuinely goes stale, so the watcher cannot orphan its container by
// re-placing the slot onto a sibling worker.
func TestRecoverProcesses_TotalInventoryOutageLeavesUpWorkerRunning(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "outage-app")

	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-a", AdvertiseAddr: "a:8443", Tier: "remote", Status: "up",
	}); err != nil {
		t.Fatal(err)
	}
	depID := mustCreateDeploymentInDir(t, store, app.ID, t.TempDir()).ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running",
		Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-a", DeploymentID: &depID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='outage-app'`)

	// Whole-tier failure: a plain joined error, not a PartialInventoryError.
	remote := &fakeRemoteRuntime{items: nil, err: errors.New("all workers failed")}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("remote", remote)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	a, _ := store.GetAppBySlug("outage-app")
	if a.Status == "stopped" {
		t.Errorf("app marked stopped; a total inventory outage must not stop a live app")
	}
	reps, _ := store.ListReplicas(app.ID)
	if len(reps) != 1 || reps[0].Status != db.ReplicaStatusRunning {
		t.Errorf("replica status = %+v, want %q (still-up worker must not be healed)", reps, db.ReplicaStatusRunning)
	}
}

// TestRecoverProcesses_DownSiblingWorkerReplicaMarkedLost asserts that a replica
// owned by an already-down worker is marked lost even when a sibling worker on
// the same tier is up and reachable. A down worker is never queried, so it
// appears in neither the allDown flag nor the partial-inventory unreachable set;
// without explicit handling its replica would fall through unadopted and
// unhealed, stranding capacity while the app still looks alive via the sibling.
func TestRecoverProcesses_DownSiblingWorkerReplicaMarkedLost(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "sibling-app")

	// node-a (the replica's owner) was persisted down before this restart;
	// node-b is an up sibling on the same tier whose inventory query succeeds.
	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-a", AdvertiseAddr: "a:8443", Tier: "remote", Status: "down",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-b", AdvertiseAddr: "b:8443", Tier: "remote", Status: "up",
	}); err != nil {
		t.Fatal(err)
	}
	depID := mustCreateDeploymentInDir(t, store, app.ID, t.TempDir()).ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running",
		Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-a", DeploymentID: &depID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='sibling-app'`)

	// The reachable sibling reports no container for this app (node-a's
	// container is unreachable), and the query itself succeeds (no error).
	remote := &fakeRemoteRuntime{items: nil, err: nil}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("remote", remote)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	reps, _ := store.ListReplicas(app.ID)
	if len(reps) != 1 || reps[0].Status != db.ReplicaStatusLost {
		t.Errorf("replica status = %+v, want %q so the watcher re-places a down worker's slot", reps, db.ReplicaStatusLost)
	}
	if len(reps) == 1 && (reps[0].Tier != "remote" || reps[0].WorkerID != "node-a") {
		t.Errorf("lost replica tier/worker = %q/%q, want %q/%q preserved for healing",
			reps[0].Tier, reps[0].WorkerID, "remote", "node-a")
	}
	// Marking the only replica lost must NOT drive the app to stopped: the
	// lost-replica healer only scans running/degraded apps, so a stopped app
	// would strand the slot it just queued for healing until a manual restart.
	a, _ := store.GetAppBySlug("sibling-app")
	if a.Status == "stopped" {
		t.Errorf("app status = %q, want it kept reconcilable so the watcher can re-place the lost slot", a.Status)
	}
}

func TestRecoverProcesses_RemoteStaleDeploymentNotAdopted(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "stale-app")

	// The owning worker is up and reachable (it is the one reporting the
	// inventory); only the container it reports is from a superseded deployment.
	// An up owner must not be force-lost by recovery, so this isolates the test
	// to deployment staleness rather than worker liveness.
	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-a", AdvertiseAddr: "a:8443", Tier: "remote", Status: "up",
	}); err != nil {
		t.Fatal(err)
	}

	old := mustCreateDeploymentInDir(t, store, app.ID, t.TempDir())
	current, err := store.BeginDeployment(app.ID, "v2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(current.ID); err != nil {
		t.Fatal(err)
	}
	depID := current.ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running",
		Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-a", DeploymentID: &depID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='stale-app'`)

	// Inventory has a container for slug+index but from a superseded deployment.
	remote := &fakeRemoteRuntime{items: []process.InventoryItem{
		{ContainerID: "c-old", Running: true, URL: "https://w:8443/v1/data/old",
			Labels: map[string]string{
				process.LabelSlug: "stale-app", process.LabelReplicaIndex: "0",
				process.LabelDeploymentID: strconv.FormatInt(old.ID, 10),
			}},
	}}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("remote", remote)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	if _, ok := mgr.GetReplica("stale-app", 0); ok {
		t.Error("stale-deployment container must not be adopted as current")
	}
}

func TestRecoverProcesses_RemoteLostReplicaSkipped(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "lost-app")

	depID := mustCreateDeploymentInDir(t, store, app.ID, t.TempDir()).ID
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: db.ReplicaStatusLost,
		Provider: "remote_docker", Tier: "remote",
		WorkerID: "node-a", DeploymentID: &depID,
	}); err != nil {
		t.Fatal(err)
	}
	store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE slug='lost-app'`)

	// A matching live container exists, but a lost replica must be skipped.
	remote := &fakeRemoteRuntime{items: []process.InventoryItem{
		{ContainerID: "c-1", Running: true, URL: "https://w:8443/v1/data/tok",
			Labels: map[string]string{
				process.LabelSlug: "lost-app", process.LabelReplicaIndex: "0",
				process.LabelDeploymentID: strconv.FormatInt(depID, 10),
			}},
	}}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	mgr.RegisterRuntime("remote", remote)

	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	if _, ok := mgr.GetReplica("lost-app", 0); ok {
		t.Error("lost replica must not be adopted")
	}
}

// TestRecoverProcesses_SkipsWarmRows is the recovery pin for warm-shrunk apps.
// After a server restart: replica 0 is a live native process that should be
// adopted; replicas 1 and 2 are warm-parked (status=stopped, desired_state='warm').
// Recovery must NOT crash-mark warm rows and must NOT register them into the
// proxy pool. Only slot 0 should be adopted; the app stays running.
func TestRecoverProcesses_SkipsWarmRows(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "warm-shrunk")

	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=3 WHERE slug='warm-shrunk'`); err != nil {
		t.Fatal(err)
	}

	// Replica 0: alive (current process PID) with a real listener.
	pidAlive, port0 := os.Getpid(), liveListener(t)
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, PID: &pidAlive, Port: &port0,
		Status: "running", DesiredState: "running",
	}); err != nil {
		t.Fatal(err)
	}

	// Replicas 1 and 2: warm-parked — status=stopped, desired_state='warm', no PID.
	for _, idx := range []int{1, 2} {
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: idx,
			Status: "stopped", DesiredState: db.ReplicaDesiredWarm,
		}); err != nil {
			t.Fatal(err)
		}
	}

	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	prx := proxy.New()
	lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))

	// Only replica 0 should be adopted by the manager.
	if _, ok := mgr.GetReplica("warm-shrunk", 0); !ok {
		t.Error("expected replica 0 to be adopted")
	}
	if _, ok := mgr.GetReplica("warm-shrunk", 1); ok {
		t.Error("replica 1 was adopted; warm rows must not be adopted")
	}
	if _, ok := mgr.GetReplica("warm-shrunk", 2); ok {
		t.Error("replica 2 was adopted; warm rows must not be adopted")
	}

	// Warm rows must retain their status=stopped/desired_state='warm'; they must
	// NOT be crash-marked. A crashed mark would cause the watcher to restart them,
	// defeating the pre-warming feature.
	reps, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatalf("ListReplicas: %v", err)
	}
	for _, r := range reps {
		switch r.Index {
		case 1, 2:
			if r.Status != "stopped" {
				t.Errorf("warm replica %d: status = %q, want stopped (must not be crash-marked)", r.Index, r.Status)
			}
			if r.DesiredState != db.ReplicaDesiredWarm {
				t.Errorf("warm replica %d: desired_state = %q, want %q", r.Index, r.DesiredState, db.ReplicaDesiredWarm)
			}
		}
	}

	// App stays running (replica 0 is alive).
	a, err := store.GetAppBySlug("warm-shrunk")
	if err != nil {
		t.Fatalf("GetAppBySlug: %v", err)
	}
	if a.Status != "running" {
		t.Errorf("app status = %q, want running (at least one live replica)", a.Status)
	}
}

// TestReconcileInflightDeployments verifies a deploy interrupted before
// promotion is failed at startup so the previous good deployment remains the
// authoritative live bundle.
func TestReconcileInflightDeployments(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "app")

	if _, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: app.ID, Version: "v1", BundleDir: "/b/v1",
	}); err != nil {
		t.Fatalf("seed v1: %v", err)
	}
	// Simulate a server crash mid-deploy: a pending row was written but never
	// promoted.
	if _, err := store.BeginDeployment(app.ID, "v2", "/b/v2"); err != nil {
		t.Fatalf("BeginDeployment: %v", err)
	}

	lifecycle.ReconcileInflightDeployments(store)

	if in, err := store.ListInflightDeployments(); err != nil || len(in) != 0 {
		t.Fatalf("after reconcile, inflight = %+v err=%v, want none", in, err)
	}
	live, err := store.ListDeployments(app.ID)
	if err != nil {
		t.Fatalf("ListDeployments: %v", err)
	}
	if len(live) != 1 || live[0].Version != "v1" {
		t.Fatalf("after reconcile, live = %+v, want only v1", live)
	}
}

func TestReconcileInflightDeploymentsRestoresPriorScheduleDeclarations(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "declaration-crash")
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "job", CronExpr: "0 5 * * *", CommandJSON: `["old"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: "never", OnSuccess: "none", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.BeginDeployment(app.ID, "v2", "/b/v2")
	if err != nil {
		t.Fatal(err)
	}
	changed := `["candidate"]`
	if err := store.UpdateSchedule(scheduleID, db.UpdateScheduleParams{CommandJSON: &changed}); err != nil {
		t.Fatal(err)
	}

	if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSchedule(scheduleID)
	if err != nil || got.CommandJSON != `["old"]` {
		t.Fatalf("schedule after interrupted deployment=%+v err=%v", got, err)
	}
	var status string
	err = store.DB().QueryRow(`SELECT status FROM deployments WHERE id = ?`, pending.ID).Scan(&status)
	if err != nil || status != db.DeploymentFailed {
		t.Fatalf("pending deployment status after reconcile=%q err=%v", status, err)
	}
}

func TestReconcileInflightLegacyDeploymentDoesNotInventEmptyPriorDeclarations(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "legacy-declaration-crash")
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "job", CronExpr: "0 5 * * *", CommandJSON: `["old"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: "never", OnSuccess: "none", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.BeginDeployment(app.ID, "v2", "/b/v2")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a pending deployment created before migration 070. Zero snapshot
	// rows are ambiguous in that state and must never be interpreted as an
	// authoritative empty declaration set.
	if _, err := store.DB().Exec(`UPDATE deployments SET prior_schedule_snapshot_recorded = 0 WHERE id = ?`, pending.ID); err != nil {
		t.Fatal(err)
	}
	changed := `["candidate"]`
	if err := store.UpdateSchedule(scheduleID, db.UpdateScheduleParams{CommandJSON: &changed}); err != nil {
		t.Fatal(err)
	}

	if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSchedule(scheduleID)
	if err != nil || got.CommandJSON != changed || !got.Enabled {
		t.Fatalf("legacy declaration was destructively guessed: schedule=%+v err=%v", got, err)
	}
	gotApp, err := store.GetAppBySlug(app.Slug)
	if err != nil || gotApp.Status != "failed" {
		t.Fatalf("legacy interrupted app=%+v err=%v, want failed", gotApp, err)
	}
	var status, reason string
	if err := store.DB().QueryRow(`SELECT status, failure_reason FROM deployments WHERE id = ?`, pending.ID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != db.DeploymentFailed || !strings.Contains(reason, "prior schedule snapshots") {
		t.Fatalf("legacy deployment status=%q reason=%q", status, reason)
	}
	if quarantined, err := store.AppCompatibilityQuarantined(app.ID); err != nil || !quarantined {
		t.Fatalf("legacy unknown-declaration deployment quarantine=%v err=%v, want durable", quarantined, err)
	}
	// Soft app status is repairable state. Prove startup enforcement cannot be
	// bypassed by a stale writer or recovery path setting it back to running.
	if _, err := store.DB().Exec(`UPDATE apps SET status = 'running' WHERE id = ?`, app.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.EnforceCompatibilityQuarantines(); err != nil {
		t.Fatal(err)
	}
	gotApp, err = store.GetAppBySlug(app.Slug)
	if err != nil || gotApp.Status != "failed" {
		t.Fatalf("legacy quarantine enforcement app=%+v err=%v, want failed", gotApp, err)
	}
}

func TestReconcileInflightProducerDeploymentQuarantinesApp(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "producer-crash")
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: app.ID, Version: "v1", BundleDir: "/b/v1",
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := store.BeginDeployment(app.ID, "v2", "/b/v2")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeploymentProducerBarrierEntered(pending.ID); err != nil {
		t.Fatal(err)
	}
	if quarantined, err := store.AppCompatibilityQuarantined(app.ID); err != nil || !quarantined {
		t.Fatalf("pending compatibility barrier quarantine=%v err=%v, want true", quarantined, err)
	}
	if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "failed" {
		t.Fatalf("app status=%q, want failed after interrupted producer publication", got.Status)
	}
	if quarantined, err := store.AppCompatibilityQuarantined(app.ID); err != nil || !quarantined {
		t.Fatalf("durable compatibility quarantine=%v err=%v, want true", quarantined, err)
	}
	if inflight, err := store.ListInflightDeployments(); err != nil || len(inflight) != 0 {
		t.Fatalf("inflight=%+v err=%v", inflight, err)
	}
	corrective, err := store.BeginDeployment(app.ID, "v3", "/b/v3")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(corrective.ID); err != nil {
		t.Fatal(err)
	}
	if quarantined, err := store.AppCompatibilityQuarantined(app.ID); err != nil || quarantined {
		t.Fatalf("quarantine after corrective promotion=%v err=%v, want false", quarantined, err)
	}
}

func TestWorkerDownMonitor_ExcludesDownedWorkerFromRouting(t *testing.T) {
	store := mustOpenStore(t)
	reg, err := worker.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	node, err := reg.Register(worker.RegisterParams{AdvertiseAddr: "w:8443", Tier: "remote"})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	// A worker is routable only after its first heartbeat (Register -> joining).
	if _, _, err := reg.Heartbeat(node.NodeID, "", 0); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if _, ok := reg.WorkerForTier("remote"); !ok {
		t.Fatal("worker not routable after its first heartbeat")
	}
	stale := time.Now().Add(-10 * time.Minute).UTC().Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE workers SET last_heartbeat = ? WHERE node_id = ?`, stale, node.NodeID); err != nil {
		t.Fatal(err)
	}

	monitor := lifecycle.NewWorkerDownMonitor(store, time.Minute, time.Hour, reg.MarkDown, func(string, int, string) {}, nil, reg.Forget)
	monitor.Sweep(time.Now())

	if _, ok := reg.WorkerForTier("remote"); ok {
		t.Fatal("downed worker still routable: monitor did not update the in-memory registry index")
	}
}

func TestWorkerDownMonitor_TransitionsReplicasToLostAndDeregisters(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "wd-app")

	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-a", AdvertiseAddr: "w:8443", Tier: "remote", Status: "up",
	}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute).UTC().Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE workers SET last_heartbeat = ? WHERE node_id = ?`, old, "node-a"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: db.ReplicaStatusRunning,
		Provider: "remote_docker", Tier: "remote", WorkerID: "node-a",
		EndpointURL: "https://w:8443/v1/data/tok",
	}); err != nil {
		t.Fatal(err)
	}
	prx.SetPoolSize("wd-app", 1)
	if err := prx.RegisterReplica("wd-app", 0, "https://w:8443/v1/data/tok", nil, 0); err != nil {
		t.Fatal(err)
	}

	deregistered := false
	monitor := lifecycle.NewWorkerDownMonitor(store, time.Minute, time.Hour,
		func(nodeID string) error { return store.SetWorkerStatus(nodeID, "down") },
		func(slug string, index int, expectURL string) {
			deregistered = true
			prx.DeregisterReplicaIfTarget(slug, index, expectURL)
		},
		nil, nil)
	monitor.Sweep(time.Now())

	if w, _ := store.GetWorker("node-a"); w == nil || w.Status != "down" {
		t.Errorf("worker status = %+v, want down", w)
	}
	reps, _ := store.ListReplicas(app.ID)
	if len(reps) != 1 || reps[0].Status != db.ReplicaStatusLost {
		t.Errorf("replica status = %+v, want lost", reps)
	}
	if !deregistered {
		t.Error("lost replica was not deregistered from the proxy")
	}
	if got := prx.ReplicaTargetURL("wd-app", 0); got != "" {
		t.Errorf("replica still routable after deregister: %q", got)
	}
}

func TestWorkerDownMonitor_RetriesLoseReplicasForAlreadyDownWorker(t *testing.T) {
	// Reproduces the aftermath of a transient LoseWorkerReplicas failure: a
	// prior sweep already marked the worker down (so ListWorkersStale
	// permanently excludes it from now on) but never got to transition its
	// replicas, leaving one stranded as running. Without a retry path this
	// worker's row can never be revisited: it is no longer stale, and its
	// live replica also blocks DeleteStaleWorkers from reaping the row (see
	// that query's NOT EXISTS clause), so the replica would stay running
	// forever.
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "wd-stuck-app")

	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-stuck", AdvertiseAddr: "w:8443", Tier: "remote", Status: "down",
	}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute).UTC().Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE workers SET last_heartbeat = ? WHERE node_id = ?`, old, "node-stuck"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: db.ReplicaStatusRunning,
		Provider: "remote_docker", Tier: "remote", WorkerID: "node-stuck",
		EndpointURL: "https://w:8443/v1/data/tok",
	}); err != nil {
		t.Fatal(err)
	}
	prx.SetPoolSize("wd-stuck-app", 1)
	if err := prx.RegisterReplica("wd-stuck-app", 0, "https://w:8443/v1/data/tok", nil, 0); err != nil {
		t.Fatal(err)
	}

	deregistered := false
	monitor := lifecycle.NewWorkerDownMonitor(store, time.Minute, time.Hour,
		func(nodeID string) error { return store.SetWorkerStatus(nodeID, "down") },
		func(slug string, index int, expectURL string) {
			deregistered = true
			prx.DeregisterReplicaIfTarget(slug, index, expectURL)
		},
		nil, nil)
	monitor.Sweep(time.Now())

	reps, _ := store.ListReplicas(app.ID)
	if len(reps) != 1 || reps[0].Status != db.ReplicaStatusLost {
		t.Errorf("replica status = %+v, want lost", reps)
	}
	if !deregistered {
		t.Error("stranded replica was not deregistered from the proxy")
	}
	if got := prx.ReplicaTargetURL("wd-stuck-app", 0); got != "" {
		t.Errorf("replica still routable after deregister: %q", got)
	}
}

// TestLoseWorkerReplicas asserts the loss pass transitions the running and
// crashed replicas genuinely owned by the worker and deregisters exactly those,
// leaving replicas re-placed onto another worker and replicas already in a
// terminal state untouched. (The atomic ownership guard that protects against a
// concurrent re-placement landing mid-pass is covered by the DB-layer
// MarkReplicaLostIfOwnedBy test.)
func TestLoseWorkerReplicas(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "lose-app")

	seed := func(idx int, status, workerID string) {
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: idx, Status: status,
			Provider: "remote_docker", Tier: "remote", WorkerID: workerID,
		}); err != nil {
			t.Fatalf("seed replica %d: %v", idx, err)
		}
	}
	// idx0: re-placed onto a healthy worker -> not in node-dead's set.
	seed(0, db.ReplicaStatusRunning, "node-healthy")
	// idx1: genuinely owned by the dead worker and running -> lost + deregistered.
	seed(1, db.ReplicaStatusRunning, "node-dead")
	// idx2: owned by the dead worker but already terminal -> skipped.
	seed(2, "stopped", "node-dead")
	// idx3: crashed in place on the dead worker (crash detection beats the
	// heartbeat sweep when a worker dies) -> lost + deregistered.
	seed(3, db.ReplicaStatusCrashed, "node-dead")

	deregistered := map[int]bool{}
	if err := lifecycle.LoseWorkerReplicas(store, "node-dead", func(_ string, idx int, _ string) {
		deregistered[idx] = true
	}, nil); err != nil {
		t.Fatalf("LoseWorkerReplicas: %v", err)
	}

	reps, _ := store.ListReplicas(app.ID)
	byIdx := map[int]*db.Replica{}
	for _, r := range reps {
		byIdx[r.Index] = r
	}
	if byIdx[0].Status != db.ReplicaStatusRunning || deregistered[0] {
		t.Errorf("replica on a different worker was touched: status=%q deregistered=%v", byIdx[0].Status, deregistered[0])
	}
	if byIdx[1].Status != db.ReplicaStatusLost || !deregistered[1] {
		t.Errorf("dead worker's running replica not lost/deregistered: status=%q deregistered=%v", byIdx[1].Status, deregistered[1])
	}
	if byIdx[2].Status != "stopped" || deregistered[2] {
		t.Errorf("terminal replica was touched: status=%q deregistered=%v", byIdx[2].Status, deregistered[2])
	}
	if byIdx[3].Status != db.ReplicaStatusLost || !deregistered[3] {
		t.Errorf("dead worker's crashed replica not lost/deregistered: status=%q deregistered=%v", byIdx[3].Status, deregistered[3])
	}
}

// TestLoseWorkerReplicas_EvictsManagerEntry asserts the loss pass invokes the
// evict callback for exactly the slots it transitions to lost, so the process
// manager drops the dead worker's entry and a re-placement Start at the same
// slug+index is not rejected as already running. Terminal slots are not evicted.
func TestLoseWorkerReplicas_EvictsManagerEntry(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "evict-app")

	seed := func(idx int, status, workerID string) {
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: idx, Status: status,
			Provider: "remote_docker", Tier: "remote", WorkerID: workerID,
		}); err != nil {
			t.Fatalf("seed replica %d: %v", idx, err)
		}
	}
	seed(0, db.ReplicaStatusRunning, "node-dead") // changed -> evict
	seed(1, "stopped", "node-dead")               // terminal -> no evict
	seed(2, db.ReplicaStatusCrashed, "node-dead") // changed -> evict

	evicted := map[int]bool{}
	if err := lifecycle.LoseWorkerReplicas(store, "node-dead",
		func(_ string, _ int, _ string) {},
		func(slug string, idx int, workerID string) {
			if slug != "evict-app" {
				t.Errorf("evict slug = %q, want evict-app", slug)
			}
			if workerID != "node-dead" {
				t.Errorf("evict workerID = %q, want node-dead", workerID)
			}
			evicted[idx] = true
		},
	); err != nil {
		t.Fatalf("LoseWorkerReplicas: %v", err)
	}

	if !evicted[0] {
		t.Error("expected evict for the lost replica slot 0")
	}
	if evicted[1] {
		t.Error("terminal slot 1 must not be evicted")
	}
	if !evicted[2] {
		t.Error("expected evict for the crashed-then-lost replica slot 2")
	}
}

// TestWorkerDownMonitor_TransitionsCrashedReplicaToLost models the ordering a
// worker death actually produces: the manager notices the dropped connection
// within seconds and records the replica as crashed, while the heartbeat sweep
// fires only after the (much longer) timeout. The sweep must still transition
// the crashed row to lost and deregister its route; the sweep runs once per
// worker (on the up->down edge), so a skipped row would stay stranded on the
// dead worker forever.
func TestWorkerDownMonitor_TransitionsCrashedReplicaToLost(t *testing.T) {
	store := mustOpenStore(t)
	prx := proxy.New()
	app := mustCreateApp(t, store, "wd-crashed-app")

	if err := store.UpsertWorker(db.Worker{
		NodeID: "node-a", AdvertiseAddr: "w:8443", Tier: "remote", Status: "up",
	}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute).UTC().Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE workers SET last_heartbeat = ? WHERE node_id = ?`, old, "node-a"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: db.ReplicaStatusRunning,
		Provider: "remote_docker", Tier: "remote", WorkerID: "node-a",
		EndpointURL: "https://w:8443/v1/data/tok",
	}); err != nil {
		t.Fatal(err)
	}
	// Crash detection ran first: the production write path preserves the row's
	// placement (worker_id, endpoint_url) while flipping status to crashed.
	if err := store.RecordReplicaCrash(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Reason: "connection to worker lost",
	}); err != nil {
		t.Fatal(err)
	}
	prx.SetPoolSize("wd-crashed-app", 1)
	if err := prx.RegisterReplica("wd-crashed-app", 0, "https://w:8443/v1/data/tok", nil, 0); err != nil {
		t.Fatal(err)
	}

	deregistered := false
	monitor := lifecycle.NewWorkerDownMonitor(store, time.Minute, time.Hour,
		func(nodeID string) error { return store.SetWorkerStatus(nodeID, "down") },
		func(slug string, index int, expectURL string) {
			deregistered = true
			prx.DeregisterReplicaIfTarget(slug, index, expectURL)
		},
		nil, nil)
	monitor.Sweep(time.Now())

	reps, _ := store.ListReplicas(app.ID)
	if len(reps) != 1 || reps[0].Status != db.ReplicaStatusLost {
		t.Errorf("replica status = %+v, want lost", reps)
	}
	if !deregistered {
		t.Error("crashed replica on the downed worker was not deregistered from the proxy")
	}
	if got := prx.ReplicaTargetURL("wd-crashed-app", 0); got != "" {
		t.Errorf("replica still routable after deregister: %q", got)
	}
}

// TestWorkerDownMonitor_ReapsLongDeadWorkers asserts the sweep reaps worker rows
// that have been down past the retention window (dropping them from both the
// store and the in-memory registry), while leaving a worker that only just went
// down (stale for the timeout but within retention) in place.
func TestWorkerDownMonitor_ReapsLongDeadWorkers(t *testing.T) {
	store := mustOpenStore(t)
	reg, err := worker.NewRegistry(store)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	// ancient: down well past retention -> reaped.
	ancient, err := reg.Register(worker.RegisterParams{AdvertiseAddr: "old:8443", Tier: "remote"})
	if err != nil {
		t.Fatalf("register ancient: %v", err)
	}
	if err := reg.MarkDown(ancient.NodeID); err != nil {
		t.Fatalf("mark ancient down: %v", err)
	}
	longAgo := time.Now().Add(-48 * time.Hour).UTC().Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE workers SET last_heartbeat = ? WHERE node_id = ?`, longAgo, ancient.NodeID); err != nil {
		t.Fatal(err)
	}

	// recent: down but within retention -> kept. A distinct tier avoids the
	// single-up-per-tier supersede interfering with the assertion.
	recent, err := reg.Register(worker.RegisterParams{AdvertiseAddr: "new:8443", Tier: "base"})
	if err != nil {
		t.Fatalf("register recent: %v", err)
	}
	if err := reg.MarkDown(recent.NodeID); err != nil {
		t.Fatalf("mark recent down: %v", err)
	}
	withinRetention := time.Now().Add(-30 * time.Minute).UTC().Format("2006-01-02 15:04:05")
	if _, err := store.DB().Exec(`UPDATE workers SET last_heartbeat = ? WHERE node_id = ?`, withinRetention, recent.NodeID); err != nil {
		t.Fatal(err)
	}

	monitor := lifecycle.NewWorkerDownMonitor(store, time.Minute, time.Hour,
		reg.MarkDown, func(string, int, string) {}, nil, reg.Forget)
	monitor.Sweep(time.Now())

	if w, err := store.GetWorker(ancient.NodeID); err != db.ErrNotFound {
		t.Errorf("ancient worker not reaped from store: %+v err=%v", w, err)
	}
	if _, ok := reg.Worker(ancient.NodeID); ok {
		t.Error("ancient worker still in the in-memory registry after reap")
	}
	if _, err := store.GetWorker(recent.NodeID); err != nil {
		t.Errorf("recently-downed worker wrongly reaped: %v", err)
	}
}

func TestRecoverProcesses_ElasticGenerationsAreReapedWithoutFixedReplicaAdoption(t *testing.T) {
	for _, isolation := range []string{"grouped", "per_session"} {
		for _, inherit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/inherit=%t", isolation, inherit), func(t *testing.T) {
				store := mustOpenStore(t)
				app := mustCreateApp(t, store, "grouped-recovery")
				mode := isolation
				if inherit {
					mode = ""
				}
				if _, err := store.DB().Exec("UPDATE apps SET status='running', worker_isolation=?, worker_grouped_size=4, worker_max_workers=2 WHERE id=?", mode, app.ID); err != nil {
					t.Fatal(err)
				}
				var exits []<-chan error
				for index, version := range []string{"old", "new"} {
					bundle := t.TempDir()
					dep, err := store.BeginDeployment(app.ID, version, bundle)
					if err != nil {
						t.Fatal(err)
					}
					if err := store.PromoteDeployment(dep.ID); err != nil {
						t.Fatal(err)
					}
					pid, done := startNativeProcess(t, bundle)
					exits = append(exits, done)
					if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{AppID: app.ID, DeploymentID: dep.ID, Index: index, PID: &pid, Status: "running", Provider: "native"}); err != nil {
						t.Fatal(err)
					}
				}
				mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
				defer mgr.StopAll()
				lifecycle.RecoverProcesses(store, mgr, proxy.New(), 0, false, isolation, nil, mustPrepareRecovery(t, store))
				for _, done := range exits {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Fatal("grouped survivor was not stopped")
					}
				}
				rows, err := store.ListDeploymentReplicas(app.ID)
				if err != nil || len(rows) != 0 {
					t.Fatalf("cleanup ledger: %v %v", rows, err)
				}
				replicas, err := store.ListReplicas(app.ID)
				if err != nil || len(replicas) != 0 {
					t.Fatalf("elastic workers projected as fixed replicas: %v %v", replicas, err)
				}
				if mgr.HasRunning(app.Slug) {
					t.Fatal("elastic workers were adopted without their client bindings")
				}
			})
		}
	}
}

// TestPrepareRecovery_FailsClosedOnCorruptedDeploymentRow is the recovery-level
// regression guard: PrepareRecovery must fail the whole snapshot when even one
// app's bundle-directory lookup errors, rather than resolving that app to an
// unset bundle directory while the rest of the snapshot looks complete. A
// caller that got a snapshot with an unresolved bundle dir for this app would
// hand RecoverProcesses exactly the input that lets validateNativeProcessIdentity
// skip its cwd check and adopt a reused PID on port evidence alone (a real,
// still-running, wrong-cwd process is seeded below to make that concrete).
func TestPrepareRecovery_FailsClosedOnCorruptedDeploymentRow(t *testing.T) {
	dbtest.SkipIfPostgres(t) // corrupts a row through SQLite type affinity, which Postgres rejects on write
	store := mustOpenStore(t)

	// A second, healthy app confirms the failure is attributable to the
	// corrupted app and is not just "the store has no running apps at all".
	healthy := mustCreateApp(t, store, "prepare-recovery-healthy")
	healthyDep, err := store.BeginDeployment(healthy.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(healthyDep.ID); err != nil {
		t.Fatal(err)
	}
	seedRecoveryReplica(t, store, healthy, healthyDep)

	corrupt := mustCreateApp(t, store, "prepare-recovery-corrupt")
	trueBundleDir := t.TempDir()
	corruptDep, err := store.BeginDeployment(corrupt.ID, "v1", trueBundleDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(corruptDep.ID); err != nil {
		t.Fatal(err)
	}

	// A process whose cwd does NOT match the recorded bundle dir, with a live
	// port: exactly the PID-reuse shape validateNativeProcessIdentity exists
	// to reject, and exactly what an unresolved ("") bundle dir would wave
	// through on port evidence alone.
	mismatchedDir := t.TempDir()
	pid, _ := startNativeProcess(t, mismatchedDir)
	port := liveListener(t)
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: corrupt.ID, Index: 0, PID: &pid, Port: &port,
		Status: "running", DesiredState: "running", Provider: "native",
		AppVersion: corruptDep.Version,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET status='running', replicas=1 WHERE id=?`, corrupt.ID); err != nil {
		t.Fatal(err)
	}

	// SQLite's type affinity lets an INTEGER column hold non-numeric TEXT: the
	// write below succeeds, but ListRecentDeployments's later Scan of that
	// column into a Go int fails for this app only.
	if _, err := store.DB().Exec(`UPDATE deployments SET prepared = 'not-a-number' WHERE id = ?`, corruptDep.ID); err != nil {
		t.Fatal(err)
	}

	inputs, err := lifecycle.PrepareRecovery(store)
	if err == nil {
		t.Fatalf("PrepareRecovery: want error because app %q has a corrupted deployment row, got nil error and inputs=%+v - "+
			"a lookup failure must fail the whole recovery snapshot, not silently resolve this app to an unset bundle dir",
			corrupt.Slug, inputs)
	}
	if inputs != nil {
		t.Fatalf("PrepareRecovery: want nil inputs on error, got %+v", inputs)
	}
}

func TestReconcileInflightProducerDeploymentPreservesDeletingApp(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "deleting-barrier")
	pending, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeploymentProducerBarrierEntered(pending.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "deleting"}); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
		t.Fatal(err)
	}
	app, err = store.GetAppByID(app.ID)
	if err != nil || app.Status != "deleting" {
		t.Fatalf("startup lost deletion: app=%+v err=%v", app, err)
	}
}

func TestRecoverProcessesStopFirstPublication(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(fmt.Sprintf("published=%t", published), func(t *testing.T) {
			store := mustOpenStore(t)
			app := mustCreateApp(t, store, "interrupted")
			old, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.PromoteDeployment(old.ID); err != nil {
				t.Fatal(err)
			}
			seedRecoveryReplica(t, store, app, old)
			dep, err := store.BeginDeployment(app.ID, "v2", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			port := 20500
			if err := store.UpsertReplica(db.UpsertReplicaParams{
				AppID: app.ID, Index: 0, Port: &port, Status: "running", Provider: "docker",
				WorkerID: "candidate", DeploymentID: &dep.ID, AppVersion: dep.Version,
				DesiredState: "running", ConsumerBooted: true,
			}); err != nil {
				t.Fatal(err)
			}
			if published {
				if err := store.PromoteDeployment(dep.ID); err != nil {
					t.Fatal(err)
				}
			}
			rt := &fakeDockerRuntime{
				containers: []process.ContainerInfo{{ID: "candidate", State: "running", Labels: map[string]string{
					process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0",
					process.LabelDeploymentID: strconv.FormatInt(dep.ID, 10), process.LabelAppVersion: dep.Version,
				}}},
				pids: map[string]int{"candidate": 99000001},
			}
			prx := proxy.New()
			mgr := process.NewManager(t.TempDir(), rt)
			if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
				t.Fatal(err)
			}
			lifecycle.RecoverProcesses(store, mgr, prx, 0, false, "", nil, mustPrepareRecovery(t, store))
			if prx.PoolHasAny(app.Slug) != published {
				t.Errorf("published=%v routed=%v", published, prx.PoolHasAny(app.Slug))
			}
			rows, err := store.ListReplicas(app.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("recovered replicas: %+v %v", rows, err)
			}
			if !published && (rows[0].Status != "stopped" || rows[0].WorkerID != "") {
				t.Errorf("interrupted candidate still live: %+v", rows[0])
			}
		})
	}
}

func TestRecoverProcesses_ConcurrentDeploymentRuns(t *testing.T) {
	store := mustOpenStore(t)
	app := mustCreateApp(t, store, "myapp")
	serving, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(serving.ID); err != nil {
		t.Fatal(err)
	}
	candidate, err := store.BeginDeployment(app.ID, "v2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := startNativeProcess(t, serving.BundleDir)
	port := liveListener(t)
	if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, PID: &pid, Port: &port, Status: "running", Provider: "native", AppVersion: serving.Version, DesiredState: "running", DeploymentID: &serving.ID}); err != nil {
		t.Fatal(err)
	}
	const runID = "11111111-1111-4111-8111-111111111111"
	for _, run := range []db.CreateAppLogRunParams{
		{RunID: runID, AppID: app.ID, DeploymentID: &serving.ID, ReplicaIndex: 0, Status: "running", StartedAt: time.Now().Add(-time.Minute)},
		{RunID: "22222222-2222-4222-8222-222222222222", AppID: app.ID, DeploymentID: &candidate.ID, ReplicaIndex: 0, Status: "starting", StartedAt: time.Now()},
	} {
		if err := store.CreateAppLogRun(run); err != nil {
			t.Fatal(err)
		}
	}
	current, err := store.GetAppLogRun(app.ID, runID)
	if err != nil {
		t.Fatal(err)
	}
	if current.FinishedAt != nil || current.Status != "running" {
		t.Errorf("live run marked %s", current.Status)
	}
	if _, err := store.DB().Exec("UPDATE apps SET status='running', replicas=1 WHERE slug='myapp'"); err != nil {
		t.Fatal(err)
	}
	mgr := process.NewManager(t.TempDir(), process.NewNativeRuntime())
	lifecycle.RecoverProcesses(store, mgr, proxy.New(), 0, false, "", nil, mustPrepareRecovery(t, store))
	if info, ok := mgr.GetReplica("myapp", 0); !ok || info.LogRunID != runID {
		t.Errorf("recovered process = %+v, want serving log run %s", info, runID)
	}
}
