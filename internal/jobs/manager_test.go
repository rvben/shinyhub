package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/process"
)

// fakeRuntime records RunOnce calls and supports a block channel to simulate
// slow runs. It embeds process.Runtime so unused interface methods compile.
type fakeRuntime struct {
	process.Runtime

	mu         sync.Mutex
	calls      int
	lastParams process.StartParams

	// deadlinesAtEntry records, for each RunOnce invocation, the time
	// remaining on ctx's deadline at the moment RunOnce was entered. A
	// value of -1 means no deadline was set on the context. Tests use
	// this to verify that timeouts begin at execution time, not earlier.
	deadlinesAtEntry []time.Duration

	// block, when non-nil, is received by RunOnce before returning.
	// Set to a non-nil channel to simulate a long-running process.
	block chan struct{}
	// entered, when non-nil, is notified immediately after RunOnce acquires
	// execution. It makes publication-fence tests deterministic without polling.
	entered chan struct{}

	exitInfo process.ExitInfo
	err      error

	// remote controls HostProvidesAppData: true means the host does NOT
	// provide app data (remote runtime behavior).
	remote bool
}

type unfencedRuntime struct{ *fakeRuntime }

func (u *unfencedRuntime) InheritsLifetimeFiles() bool { return false }

// HostProvidesAppData reports whether the host provides app data. Remote
// fakes return false; local fakes return true (default).
func (f *fakeRuntime) HostProvidesAppData() bool   { return !f.remote }
func (f *fakeRuntime) HostPreparesDeps() bool      { return !f.remote }
func (f *fakeRuntime) InheritsLifetimeFiles() bool { return true }

func (f *fakeRuntime) RunOnce(ctx context.Context, p process.StartParams, _ io.Writer) (process.ExitInfo, error) {
	f.mu.Lock()
	if d, ok := ctx.Deadline(); ok {
		f.deadlinesAtEntry = append(f.deadlinesAtEntry, time.Until(d))
	} else {
		f.deadlinesAtEntry = append(f.deadlinesAtEntry, -1)
	}
	f.mu.Unlock()
	if f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			f.mu.Lock()
			f.calls++
			f.lastParams = p
			f.mu.Unlock()
			return process.ExitInfo{Code: -1, Signaled: true}, nil
		}
	}
	f.mu.Lock()
	f.calls++
	f.lastParams = p
	f.mu.Unlock()
	return f.exitInfo, f.err
}

// waitForCalls polls until rt.calls >= want or timeout expires.
func waitForCalls(t *testing.T, rt *fakeRuntime, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rt.mu.Lock()
		c := rt.calls
		rt.mu.Unlock()
		if c >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	rt.mu.Lock()
	got := rt.calls
	rt.mu.Unlock()
	t.Fatalf("waitForCalls: wanted %d calls, got %d after %v", want, got, timeout)
}

// fakeStore implements jobs.Store in-memory.
type fakeStore struct {
	mu sync.Mutex

	schedule       *db.Schedule
	app            *db.App
	envVars        []db.AppEnvVar
	mounts         []*db.SharedDataMount
	deployments    []*db.Deployment
	pending        bool
	quarantined    bool
	repairRequired bool
	cacheRetention *db.CacheRetention

	runs             map[int64]*db.ScheduleRun
	nextRunID        int64
	finishCalls      []db.FinishScheduleRunParams
	terminalFailures int
	terminalAttempts int
	inserted         chan struct{}
	releaseInsert    <-chan struct{}
	logPaths         []struct {
		RunID int64
		Path  string
	}
}

func newFakeStore(sched *db.Schedule, app *db.App) *fakeStore {
	return &fakeStore{
		schedule: sched,
		app:      app,
		// One deployment by default so tests don't have to wire one up unless
		// they care about the bundle dir specifically.
		deployments: []*db.Deployment{{ID: 1, AppID: app.ID, Version: "v1", BundleDir: "/tmp/fake-bundle"}},
		runs:        make(map[int64]*db.ScheduleRun),
		nextRunID:   1,
	}
}

func (f *fakeStore) GetSchedule(id int64) (*db.Schedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.schedule != nil && f.schedule.ID == id {
		copy := *f.schedule
		return &copy, nil
	}
	return nil, db.ErrNotFound
}

func (f *fakeStore) GetAppByID(id int64) (*db.App, error) {
	if f.app != nil && f.app.ID == id {
		return f.app, nil
	}
	return nil, db.ErrNotFound
}

func (f *fakeStore) ListDeployments(appID int64) ([]*db.Deployment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*db.Deployment, len(f.deployments))
	for i, deployment := range f.deployments {
		copy := *deployment
		out[i] = &copy
	}
	return out, nil
}

func (f *fakeStore) ListRecentDeployments(appID int64, n int) ([]*db.Deployment, error) {
	all, err := f.ListDeployments(appID)
	if err != nil {
		return nil, err
	}
	if len(all) > n {
		all = all[:n]
	}
	return all, nil
}

func (f *fakeStore) GetServingDeployment(appID int64) (*db.Deployment, error) {
	deps, err := f.ListRecentDeployments(appID, 1)
	if err != nil {
		return nil, err
	}
	if len(deps) == 0 {
		return nil, db.ErrNotFound
	}
	return deps[0], nil
}

func (f *fakeStore) GetDeploymentByID(id int64) (*db.Deployment, error) {
	deps, err := f.ListDeployments(0)
	if err != nil {
		return nil, err
	}
	for _, dep := range deps {
		if dep.ID == id {
			return dep, nil
		}
	}
	return nil, db.ErrNotFound
}

func (f *fakeStore) HasPendingDeployment(appID int64) (bool, error) {
	return f.pending, nil
}

func (f *fakeStore) CacheRetention(appID int64) (db.CacheRetention, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cacheRetention != nil {
		return *f.cacheRetention, nil
	}
	return db.CacheRetention{Retained: map[int64]bool{}}, nil
}

func (f *fakeStore) AppCompatibilityQuarantined(appID int64) (bool, error) {
	return f.quarantined, nil
}
func (f *fakeStore) AppCompatibilityQuarantinedExceptRun(appID, runID int64) (bool, error) {
	return f.quarantined, nil
}
func (f *fakeStore) ServingStartQuarantined(appID int64) (bool, error) {
	return f.quarantined, nil
}
func (f *fakeStore) ScheduleRunAllowsStarts(runID int64) (bool, error) {
	return false, nil
}
func (f *fakeStore) ScheduleProducerRepairRequired(scheduleID int64) (bool, error) {
	return f.repairRequired, nil
}

func (f *fakeStore) ListAppEnvVars(appID int64) ([]db.AppEnvVar, error) {
	return f.envVars, nil
}

func (f *fakeStore) ListSharedDataSources(consumerAppID int64) ([]*db.SharedDataMount, error) {
	return f.mounts, nil
}

func (f *fakeStore) InsertScheduleRun(p db.InsertScheduleRunParams) (int64, error) {
	f.mu.Lock()
	id := f.nextRunID
	f.nextRunID++
	run := &db.ScheduleRun{
		ID:                id,
		ScheduleID:        p.ScheduleID,
		Status:            p.Status,
		Trigger:           p.Trigger,
		TriggeredByUserID: p.TriggeredByUserID,
		DeploymentID:      p.DeploymentID,
		AppVersion:        p.AppVersion,
		ContentDigest:     p.ContentDigest,
		PublishesData:     p.PublishesData,
		StartedAt:         p.StartedAt,
		LogPath:           p.LogPath,
		OnFailure:         p.OnFailure,
	}
	if p.Trigger == "deploy" || p.DeployObligationID != nil {
		run.OnFailure = db.ScheduleOnFailureQuarantine
	}
	f.runs[id] = run
	inserted := f.inserted
	release := f.releaseInsert
	f.mu.Unlock()
	if inserted != nil {
		select {
		case inserted <- struct{}{}:
		default:
		}
	}
	if release != nil {
		<-release
	}
	return id, nil
}

func (f *fakeStore) InsertDeployScheduleRun(p db.InsertScheduleRunParams) (int64, error) {
	return f.InsertScheduleRun(p)
}

func (f *fakeStore) GetScheduleRun(id int64) (*db.ScheduleRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.runs[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	copy := *run
	return &copy, nil
}

func (f *fakeStore) SetScheduleRunLogPath(runID int64, logPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logPaths = append(f.logPaths, struct {
		RunID int64
		Path  string
	}{RunID: runID, Path: logPath})
	return nil
}

func (f *fakeStore) FinishScheduleRun(p db.FinishScheduleRunParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[p.RunID]
	if !ok {
		return db.ErrNotFound
	}
	r.Status = p.Status
	r.ExitCode = p.ExitCode
	t := p.FinishedAt
	r.FinishedAt = &t
	f.finishCalls = append(f.finishCalls, p)
	return nil
}

// CompleteScheduleRun mirrors the real store's contract: only the call that
// finds the run still running moves it and returns a transition; completing an
// already-terminal run is an idempotent no-op that reports nothing.
func (f *fakeStore) CompleteScheduleRun(p db.CompleteScheduleRunParams) (*db.ScheduleRunCompletion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminalAttempts++
	if f.terminalFailures > 0 {
		f.terminalFailures--
		return nil, fmt.Errorf("temporary store outage")
	}
	r, ok := f.runs[p.RunID]
	if !ok {
		return nil, db.ErrNotFound
	}
	if r.Status != "running" {
		return &db.ScheduleRunCompletion{}, nil
	}
	r.Status = p.Status
	r.ExitCode = p.ExitCode
	t := p.FinishedAt
	r.FinishedAt = &t
	f.finishCalls = append(f.finishCalls, db.FinishScheduleRunParams{
		RunID: p.RunID, Status: p.Status, ExitCode: p.ExitCode, FinishedAt: p.FinishedAt,
	})
	unsafe := p.DataWriteAttempted && p.Status != "succeeded" && r.OnFailure != db.ScheduleOnFailureKeepServing
	return &db.ScheduleRunCompletion{UnsafeWrite: unsafe, Transition: &db.ScheduleRunTransition{
		RunID: r.ID, ScheduleID: f.schedule.ID, ScheduleName: f.schedule.Name,
		AppID: f.app.ID, AppSlug: f.app.Slug, Status: p.Status, Trigger: r.Trigger,
		TriggeredByUserID: r.TriggeredByUserID, ExitCode: p.ExitCode,
	}}, nil
}

func TestManager_RetriesTerminalPersistenceUntilStoreRecovers(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	st.terminalFailures = 6 // exceeds the former five-attempt/~1s retry window
	m := newTestManager(t, rt, st)

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		finished, attempts := len(st.finishCalls), st.terminalAttempts
		st.mu.Unlock()
		if finished == 1 {
			if attempts != 7 {
				t.Fatalf("terminal attempts=%d, want 7", attempts)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("terminal outcome was not persisted after the store recovered")
}

func TestManager_AppDeleteBetweenRunInsertAndAdmissionDoesNotHang(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	st.inserted = make(chan struct{}, 1)
	release := make(chan struct{})
	st.releaseInsert = release
	m := newTestManager(t, rt, st)

	runResult := make(chan error, 1)
	go func() {
		_, err := m.Run(1, "schedule", nil)
		runResult <- err
	}()
	select {
	case <-st.inserted:
	case <-time.After(time.Second):
		t.Fatal("run row was not inserted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.BlockAndDrainApp(ctx, st.app.ID); err != nil {
		t.Fatalf("BlockAndDrainApp: %v", err)
	}
	// Model the app/schedule/run FK cascade before InsertScheduleRun returns to
	// the caller and attempts its now-rejected active admission.
	st.mu.Lock()
	delete(st.runs, 1)
	st.schedule = nil
	st.app = nil
	st.mu.Unlock()
	close(release)

	select {
	case err := <-runResult:
		if !errors.Is(err, jobs.ErrManagerStopped) {
			t.Fatalf("Run error = %v, want ErrManagerStopped", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run hung retrying terminal persistence after cascade deletion")
	}
}

func TestManager_OrdinaryAdmissionRejectedDuringDeployment(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	st.pending = true
	m := newTestManager(t, rt, st)

	if _, err := m.Run(1, "manual", nil); !errors.Is(err, jobs.ErrAppDeploying) {
		t.Fatalf("Run error=%v, want ErrAppDeploying", err)
	}
	st.mu.Lock()
	runCount := len(st.runs)
	st.mu.Unlock()
	if runCount != 0 {
		t.Fatalf("ordinary admission created %d runs during deployment", runCount)
	}
}

func TestManager_CandidateProducerRunsSynchronouslyAgainstPendingBundle(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	schedule := makeSchedule("concurrent", 30)
	app := makeApp()
	st := newFakeStore(schedule, app)
	pending := &db.Deployment{ID: 9, AppID: app.ID, Version: "v2", BundleDir: t.TempDir(), ContentDigest: "sha256:v2", Status: db.DeploymentPending}
	m := newTestManager(t, rt, st)
	release := m.AcquireProducerGates([]int64{schedule.ID})
	// A reload pause must allow producers belonging to an admitted deploy to
	// complete; the fleet operation fence excludes handoff until it returns.
	resume := m.PauseAdmissions()
	defer resume()
	runID, err := m.RunCandidateProducerLocked(schedule, app, pending)
	release()
	if err != nil {
		t.Fatalf("RunCandidateProducerLocked: %v", err)
	}
	run, err := st.GetScheduleRun(runID)
	if err != nil || run.Status != "succeeded" || run.DeploymentID == nil || *run.DeploymentID != pending.ID || run.ContentDigest != pending.ContentDigest {
		t.Fatalf("candidate run=%+v err=%v", run, err)
	}
	rt.mu.Lock()
	calls := rt.calls
	rt.mu.Unlock()
	if calls != 1 {
		t.Fatalf("RunOnce calls=%d, want synchronous producer execution", calls)
	}
}

func TestManager_ProducerBarrierCannotOvertakeAdmittedOrdinaryRun(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{block: block, exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatal(err)
	}

	barrierAcquired := make(chan func(), 1)
	go func() { barrierAcquired <- m.AcquireProducerGates([]int64{1}) }()
	select {
	case release := <-barrierAcquired:
		release()
		t.Fatal("exclusive producer barrier overtook an admitted ordinary writer")
	case <-time.After(50 * time.Millisecond):
	}
	close(block)
	select {
	case release := <-barrierAcquired:
		release()
	case <-time.After(2 * time.Second):
		t.Fatal("producer barrier did not acquire after ordinary run completed")
	}
}

func TestManager_AdmittedProducerSurvivesSameBundleServingRoll(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	schedule := makeSchedule("concurrent", 30)
	schedule.OnSuccess = "roll"
	st := newFakeStore(schedule, makeApp())
	m := newTestManager(t, rt, st)
	release, err := m.AcquireConsumerBootGate(st.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := m.Run(schedule.ID, "manual", nil)
	if err != nil {
		release()
		t.Fatal(err)
	}
	st.mu.Lock()
	replacement := *st.deployments[0]
	replacement.ID++
	st.deployments = []*db.Deployment{&replacement, st.deployments[0]}
	st.mu.Unlock()
	release()
	waitForCalls(t, rt, 1, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for {
		run, err := st.GetScheduleRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != "running" {
			if run.Status != "succeeded" {
				t.Fatalf("same-bundle producer status=%q", run.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("producer did not complete")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestManager_RecoveryDeadlineInterruptsConsumerBootWait(t *testing.T) {
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, &fakeRuntime{}, st)
	release, err := m.AcquireConsumerBootGate(st.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		unlock, err := m.AcquirePublicationRecoveryFences(ctx, []int64{st.app.ID})
		if unlock != nil {
			unlock()
		}
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("recovery ignored deadline: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ownership recovery hung behind consumer boot after its deadline")
	}
}

func TestManager_HandoffInterruptsCandidateWaitingForConsumers(t *testing.T) {
	sched := makeSchedule("concurrent", 30)
	sched.DeployTrigger = "bundle_change"
	st := newFakeStore(sched, makeApp())
	st.inserted = make(chan struct{}, 1)
	m := newTestManager(t, &fakeRuntime{}, st)
	release, _, err := m.AcquireConsumerLifetime(st.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		m.Stop(ctx)
	}()
	dep := &db.Deployment{ID: 2, AppID: st.app.ID, BundleDir: t.TempDir(), Version: "v2"}
	done := make(chan int64, 1)
	go func() { id, _ := m.RunCandidateProducerLocked(sched, st.app, dep); done <- id }()
	select {
	case <-st.inserted:
	case <-time.After(time.Second):
		t.Fatal("candidate was not admitted")
	}
	time.Sleep(30 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.InterruptAndDrain(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-done:
		run, err := st.GetScheduleRun(id)
		if err != nil || run.Status != "interrupted" {
			t.Fatalf("candidate cancelled before writing must be interrupted: %+v, %v", run, err)
		}
	case <-time.After(time.Second):
		t.Fatal("candidate did not return after handoff")
	}
}

func TestManager_CancelProducerWaitingForConsumerBoot(t *testing.T) {
	for _, separateManager := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate_manager=%t", separateManager), func(t *testing.T) {
			sched := makeSchedule("concurrent", 30)
			sched.DeployTrigger = "first_deploy"
			st := newFakeStore(sched, makeApp())
			dir := t.TempDir()
			m, err := jobs.NewManager(process.NewManager(dir, &fakeRuntime{}), nil, process.DefaultTier, st, nil, dir, dir)
			if err != nil {
				t.Fatal(err)
			}
			holder := m
			if separateManager {
				holder, err = jobs.NewManager(process.NewManager(dir, &fakeRuntime{}), nil, process.DefaultTier, st, nil, dir, dir)
				if err != nil {
					t.Fatal(err)
				}
			}
			release, err := holder.AcquireConsumerBootGate(st.app.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				release()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				m.Stop(ctx)
			}()
			runID, err := m.Run(sched.ID, "manual", nil)
			if err != nil {
				t.Fatal(err)
			}
			// Let the admitted execution reach the publication fence held above.
			time.Sleep(30 * time.Millisecond)
			bootDone := make(chan error, 1)
			if !separateManager {
				go func() {
					unlock, err := holder.AcquireConsumerBootGate(st.app.ID)
					if unlock != nil {
						unlock()
					}
					bootDone <- err
				}()
				select {
				case err := <-bootDone:
					t.Fatalf("new consumer overtook waiting producer: %v", err)
				case <-time.After(30 * time.Millisecond):
				}
			}
			if err := m.Cancel(runID); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for {
				run, err := st.GetScheduleRun(runID)
				if err != nil {
					t.Fatal(err)
				}
				if run.Status == "cancelled" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("producer cancellation did not finalize behind consumer boot: status %s", run.Status)
				}
				time.Sleep(time.Millisecond)
			}
			if !separateManager {
				select {
				case err := <-bootDone:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					t.Fatal("cancelled writer still blocked new consumer boot")
				}
			}
		})
	}
}

func TestManager_PublicationGateSerializesProducerAndConsumerBoot(t *testing.T) {
	t.Run("pre-admitted old writer is superseded after waiting behind new consumer", func(t *testing.T) {
		rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
		schedule := makeSchedule("concurrent", 30)
		schedule.OnSuccess = "roll"
		st := newFakeStore(schedule, makeApp())
		sharedData := t.TempDir()
		oldManager, err := jobs.NewManager(
			process.NewManager(t.TempDir(), rt), nil, process.DefaultTier, st, nil, sharedData, sharedData,
		)
		if err != nil {
			t.Fatal(err)
		}
		newManager, err := jobs.NewManager(
			process.NewManager(t.TempDir(), &fakeRuntime{}), nil, process.DefaultTier, st, nil, sharedData, sharedData,
		)
		if err != nil {
			t.Fatal(err)
		}
		releaseConsumer, err := newManager.AcquireConsumerBootGate(st.app.ID)
		if err != nil {
			t.Fatal(err)
		}
		runID, err := oldManager.Run(schedule.ID, "manual", nil)
		if err != nil {
			releaseConsumer()
			t.Fatal(err)
		}
		// The run is admitted against deployment 1 but cannot reach RunOnce while
		// the successor holds the shared consumer fence. Promote deployment 2 in
		// that window, then let the stale writer reach the definitive EX fence.
		time.Sleep(50 * time.Millisecond)
		st.mu.Lock()
		st.deployments = []*db.Deployment{{
			ID: 2, AppID: st.app.ID, Version: "v2", BundleDir: "/tmp/fake-bundle-v2", ContentDigest: "sha256:v2",
		}, st.deployments[0]}
		st.mu.Unlock()
		releaseConsumer()

		deadline := time.Now().Add(time.Second)
		for {
			run, getErr := st.GetScheduleRun(runID)
			if getErr == nil && run.Status != "running" {
				if run.Status != "superseded" {
					t.Fatalf("stale writer status=%q, want superseded", run.Status)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("stale writer did not terminalize")
			}
			time.Sleep(5 * time.Millisecond)
		}
		rt.mu.Lock()
		calls := rt.calls
		rt.mu.Unlock()
		if calls != 0 {
			t.Fatalf("stale old-bundle writer executed %d times after new consumer", calls)
		}
	})

	t.Run("file fence serializes producer and consumer across managers", func(t *testing.T) {
		block := make(chan struct{})
		entered := make(chan struct{}, 1)
		rt := &fakeRuntime{block: block, entered: entered, exitInfo: process.ExitInfo{Code: 0}}
		schedule := makeSchedule("concurrent", 30)
		schedule.OnSuccess = "roll"
		st := newFakeStore(schedule, makeApp())
		sharedData := t.TempDir()
		producerManager, err := jobs.NewManager(
			process.NewManager(t.TempDir(), rt), nil, process.DefaultTier, st, nil, sharedData, sharedData,
		)
		if err != nil {
			t.Fatal(err)
		}
		consumerManager, err := jobs.NewManager(
			process.NewManager(t.TempDir(), &fakeRuntime{}), nil, process.DefaultTier, st, nil, sharedData, sharedData,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := producerManager.Run(schedule.ID, "manual", nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("cross-manager producer never entered RunOnce")
		}

		acquired := make(chan func(), 1)
		gateErr := make(chan error, 1)
		go func() {
			release, err := consumerManager.AcquireConsumerBootGate(st.app.ID)
			if err != nil {
				gateErr <- err
				return
			}
			acquired <- release
		}()
		select {
		case release := <-acquired:
			release()
			t.Fatal("consumer on a second manager crossed the producer publication fence")
		case err := <-gateErr:
			t.Fatalf("consumer gate failed: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		close(block)
		select {
		case release := <-acquired:
			release()
		case err := <-gateErr:
			t.Fatalf("consumer gate failed after producer completion: %v", err)
		case <-time.After(time.Second):
			t.Fatal("consumer on a second manager did not acquire after producer completion")
		}
	})

	t.Run("producer excludes consumer until terminal state is durable", func(t *testing.T) {
		block := make(chan struct{})
		entered := make(chan struct{}, 1)
		rt := &fakeRuntime{block: block, entered: entered, exitInfo: process.ExitInfo{Code: 0}}
		schedule := makeSchedule("concurrent", 30)
		schedule.OnSuccess = "roll" // designated serving-data publisher
		st := newFakeStore(schedule, makeApp())
		m := newTestManager(t, rt, st)

		runID, err := m.Run(schedule.ID, "manual", nil)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("producer never entered RunOnce")
		}

		consumerAcquired := make(chan struct{})
		consumerRelease := make(chan func(), 1)
		go func() {
			release, err := m.AcquireConsumerBootGate(st.app.ID)
			if err != nil {
				t.Errorf("acquire consumer gate: %v", err)
				return
			}
			close(consumerAcquired)
			consumerRelease <- release
		}()
		select {
		case <-consumerAcquired:
			t.Fatal("consumer boot gate acquired while producer was still running")
		case <-time.After(50 * time.Millisecond):
		}

		close(block)
		select {
		case <-consumerAcquired:
		case <-time.After(time.Second):
			t.Fatal("consumer boot gate did not acquire after producer completion")
		}
		run, err := st.GetScheduleRun(runID)
		if err != nil || run.Status != "succeeded" || run.FinishedAt == nil {
			t.Fatalf("consumer gate opened before durable terminal state: run=%+v err=%v", run, err)
		}
		(<-consumerRelease)()
	})

	t.Run("consumer excludes producer execution until boot persistence window closes", func(t *testing.T) {
		block := make(chan struct{})
		entered := make(chan struct{}, 1)
		rt := &fakeRuntime{block: block, entered: entered, exitInfo: process.ExitInfo{Code: 0}}
		schedule := makeSchedule("concurrent", 30)
		schedule.OnSuccess = "roll"
		st := newFakeStore(schedule, makeApp())
		m := newTestManager(t, rt, st)

		releaseConsumer, err := m.AcquireConsumerBootGate(st.app.ID)
		if err != nil {
			t.Fatal(err)
		}
		runID, err := m.Run(schedule.ID, "manual", nil)
		if err != nil {
			releaseConsumer()
			t.Fatal(err)
		}
		select {
		case <-entered:
			releaseConsumer()
			t.Fatal("producer entered RunOnce while consumer boot gate was held")
		case <-time.After(50 * time.Millisecond):
		}
		releaseConsumer()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("producer did not enter RunOnce after consumer boot gate released")
		}
		close(block)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			run, getErr := st.GetScheduleRun(runID)
			if getErr == nil && run.Status == "succeeded" {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("producer did not finish after consumer boot gate released")
	})
}

func TestManager_OrdinaryRunSnapshotsScheduleInsideProducerFence(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	release := m.AcquireProducerGates([]int64{1})
	done := make(chan error, 1)
	go func() {
		_, err := m.Run(1, "manual", nil)
		done <- err
	}()
	select {
	case err := <-done:
		release()
		t.Fatalf("run crossed held producer fence early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	updated := *st.schedule
	updated.CommandJSON = `["echo","new-producer"]`
	st.schedule = &updated
	st.deployments = []*db.Deployment{{ID: 2, AppID: st.app.ID, Version: "v2", BundleDir: "/tmp/v2", ContentDigest: "sha256:v2"}}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, rt, 1, time.Second)
	rt.mu.Lock()
	command := append([]string(nil), rt.lastParams.Command...)
	rt.mu.Unlock()
	if len(command) != 2 || command[1] != "new-producer" {
		t.Fatalf("runtime command=%v, want declaration loaded after deploy fence", command)
	}
}

// helpers

func makeSchedule(overlapPolicy string, timeoutSeconds int) *db.Schedule {
	return &db.Schedule{
		ID:             1,
		AppID:          10,
		Name:           "test-schedule",
		CronExpr:       "0 * * * *",
		CommandJSON:    `["echo","hello"]`,
		Enabled:        true,
		TimeoutSeconds: timeoutSeconds,
		OverlapPolicy:  overlapPolicy,
		MissedPolicy:   "skip",
	}
}

func makeApp() *db.App {
	return &db.App{
		ID:   10,
		Slug: "test-app",
		Name: "Test App",
	}
}

func newTestManager(t *testing.T, rt process.Runtime, st *fakeStore) *jobs.Manager {
	t.Helper()
	dir := t.TempDir()
	pm := process.NewManager(dir, rt)
	m, err := jobs.NewManager(pm, nil, process.DefaultTier, st, nil, dir, dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m
}

func TestManager_PhysicalBoundaryRejectsUnfencedProducerRuntime(t *testing.T) {
	base := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	rt := &unfencedRuntime{fakeRuntime: base}
	schedule := makeSchedule("concurrent", 30)
	schedule.DeployTrigger = "bundle_change"
	app := makeApp()
	st := newFakeStore(schedule, app)
	pending := &db.Deployment{ID: 9, AppID: app.ID, Version: "v2", BundleDir: t.TempDir(), ContentDigest: "sha256:v2", Status: db.DeploymentPending}
	m := newTestManager(t, rt, st)
	release := m.AcquireProducerGates([]int64{schedule.ID})
	runID, err := m.RunCandidateProducerLocked(schedule, app, pending)
	release()
	if err == nil {
		t.Fatal("unfenced producer runtime was accepted")
	}
	run, getErr := st.GetScheduleRun(runID)
	if getErr != nil || run.Status != "failed" {
		t.Fatalf("rejected producer run=%+v err=%v", run, getErr)
	}
	base.mu.Lock()
	calls := base.calls
	base.mu.Unlock()
	if calls != 0 {
		t.Fatalf("unfenced runtime executed producer %d times", calls)
	}
}

func TestManager_ConsumerLifetimeFenceBlocksCandidateExclusion(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	releaseConsumer, inheritedFile, err := m.AcquireConsumerLifetime(st.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inheritedFile == nil {
		t.Fatal("shared consumer lifetime lock did not return an inheritable file")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if releaseExclusive, err := m.AcquireExclusiveConsumerLifetime(ctx, st.app.ID); err == nil {
		releaseExclusive()
		t.Fatal("exclusive candidate fence entered while a consumer lifetime was active")
	}
	releaseConsumer()
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	releaseExclusive, err := m.AcquireExclusiveConsumerLifetime(ctx2, st.app.ID)
	if err != nil {
		t.Fatalf("exclusive candidate fence remained blocked after consumer exit: %v", err)
	}
	releaseExclusive()
}

// The probe answers at once in both directions and never keeps the lock: a
// held consumer lifetime reads as not free, a released one reads as free, and
// the exclusive fence is still available right after a free probe.
func TestManager_ConsumerLifetimeFreeObservesInheritedLockWithoutWaiting(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	releaseConsumer, _, err := m.AcquireConsumerLifetime(st.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	free, err := m.ConsumerLifetimeFree(st.app.ID)
	if err != nil || free {
		t.Fatalf("held consumer lifetime probed as free=%v err=%v", free, err)
	}
	if waited := time.Since(started); waited > 500*time.Millisecond {
		t.Fatalf("probe waited %v for a held lock instead of answering at once", waited)
	}
	releaseConsumer()
	free, err = m.ConsumerLifetimeFree(st.app.ID)
	if err != nil || !free {
		t.Fatalf("released consumer lifetime probed as free=%v err=%v", free, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	releaseExclusive, err := m.AcquireExclusiveConsumerLifetime(ctx, st.app.ID)
	if err != nil {
		t.Fatalf("probe left the consumer-lifetime lock held: %v", err)
	}
	releaseExclusive()
}

// The physical write boundary judges the runtime, not the app's worker
// isolation: a producer for an elastic pool runs as long as its processes
// inherit the server's lifetime locks.
func TestManager_PhysicalBoundaryAcceptsElasticProducerOnInheritingRuntime(t *testing.T) {
	runtime := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	schedule := makeSchedule("concurrent", 30)
	schedule.DeployTrigger = "bundle_change"
	app := makeApp()
	app.WorkerIsolation = "grouped"
	store := newFakeStore(schedule, app)
	pending := &db.Deployment{ID: 9, AppID: app.ID, Version: "v2", BundleDir: t.TempDir(), ContentDigest: "sha256:v2", Status: db.DeploymentPending}
	manager := newTestManager(t, runtime, store)
	release := manager.AcquireProducerGates([]int64{schedule.ID})
	runID, err := manager.RunCandidateProducerLocked(schedule, app, pending)
	release()
	if err != nil {
		t.Fatalf("grouped producer was refused at the physical boundary: %v", err)
	}
	run, getErr := store.GetScheduleRun(runID)
	if getErr != nil || run.Status != "succeeded" {
		t.Fatalf("grouped producer run=%+v err=%v", run, getErr)
	}
	runtime.mu.Lock()
	calls := runtime.calls
	runtime.mu.Unlock()
	if calls != 1 {
		t.Fatalf("grouped producer executed %d times, want 1", calls)
	}
}

func TestManager_InterruptAndDrainKeepsRetiringOwnerClosed(t *testing.T) {
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	rt := &fakeRuntime{block: block, entered: entered, exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("run did not enter runtime")
	}
	if err := m.InterruptAndDrain(context.Background()); err != nil {
		t.Fatalf("interrupt and drain: %v", err)
	}
	if _, err := m.Run(1, "manual", nil); !errors.Is(err, jobs.ErrManagerStopped) {
		t.Fatalf("retiring manager admitted run after drain: %v", err)
	}

	// Only the next completed owner-startup recovery may reopen admissions.
	m.ResumeAdmissions()
	close(block)
	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("run after explicit resume: %v", err)
	}
	if err := m.InterruptAndDrain(context.Background()); err != nil {
		t.Fatalf("drain resumed manager: %v", err)
	}
}

// TestManager_NormalizesRelativeAppDataDir guards the contract that
// jobs.Manager normalizes appDataDir to an absolute path at construction
// time. When a relative value flows through from shinyhub.yaml, scheduled
// runs would otherwise receive a relative SHINYHUB_APP_DATA value that
// resolves through the bundle-dir-side `data` symlink and lands in a
// doubly-nested path inside the persistent data dir.
//
// process.Manager already normalizes via SetAppDataRoot; the two managers
// must agree on this contract.
func TestManager_NormalizesRelativeAppDataDir(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())

	// Use a relative path under an isolated working directory so constructor
	// side effects (the publication lock directory) never touch the source tree.
	t.Chdir(t.TempDir())
	relative := "./relative-data-dir"
	pm := process.NewManager(t.TempDir(), rt)
	m, err := jobs.NewManager(pm, nil, process.DefaultTier, st, nil, t.TempDir(), relative)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)

	rt.mu.Lock()
	got := rt.lastParams.AppDataPath
	rt.mu.Unlock()

	if !filepath.IsAbs(got) {
		t.Errorf("StartParams.AppDataPath = %q, want absolute path", got)
	}
}

// TestManager_Run_AppliesResourceLimits guards that a scheduled run inherits the
// app's resolved per-replica memory/CPU ceiling and carries a JobRunID so the
// native runtime can cap it in its OWN cgroup (not a live replica's). Without
// this a heavy refresh-data job runs uncapped and can starve co-located apps.
func TestManager_Run_AppliesResourceLimits(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	m.SetResourceResolver(func(_ *db.App) (int, int) { return 1024, 200 })

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)

	rt.mu.Lock()
	p := rt.lastParams
	rt.mu.Unlock()
	if p.MemoryLimitMB != 1024 {
		t.Errorf("StartParams.MemoryLimitMB = %d, want 1024 (resolved app limit)", p.MemoryLimitMB)
	}
	if p.CPUQuotaPercent != 200 {
		t.Errorf("StartParams.CPUQuotaPercent = %d, want 200 (resolved app limit)", p.CPUQuotaPercent)
	}
	if p.JobRunID == 0 {
		t.Error("StartParams.JobRunID = 0, want the run id (namespaces the job cgroup)")
	}
}

// TestManager_Run_PassesAppDataPathToRuntime guards the contract between
// jobs.Manager and the runtime: every scheduled run must hand StartParams a
// per-app AppDataPath. The runtime turns that into SHINYHUB_APP_DATA in the
// child env (verified at the process-package layer); the jobs-package
// responsibility is just to compute and pass the path. Without this guard a
// future refactor could silently drop the field again — as happened pre-fix
// when only Manager.Start (long-running) injected the var and RunOnce
// (schedules) did not.
func TestManager_Run_PassesAppDataPathToRuntime(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	dir := t.TempDir()
	pm := process.NewManager(dir, rt)
	m, err := jobs.NewManager(pm, nil, process.DefaultTier, st, nil, dir, dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)

	rt.mu.Lock()
	got := rt.lastParams.AppDataPath
	rt.mu.Unlock()

	want := filepath.Join(dir, "test-app")
	if got != want {
		t.Errorf("RunOnce StartParams.AppDataPath = %q, want %q", got, want)
	}
}

// TestManager_Run_HappyPath verifies that a successful run (exit code 0)
// inserts a run row, invokes RunOnce, and marks it succeeded.
func TestManager_Run_HappyPath(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)

	runID, err := m.Run(1, "manual", nil)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if runID <= 0 {
		t.Fatalf("expected positive runID, got %d", runID)
	}

	waitForCalls(t, rt, 1, 2*time.Second)

	// Give manager time to finish the run
	time.Sleep(50 * time.Millisecond)

	st.mu.Lock()
	defer st.mu.Unlock()

	if len(st.finishCalls) == 0 {
		t.Fatal("expected FinishScheduleRun to be called")
	}
	fc := st.finishCalls[0]
	if fc.Status != "succeeded" {
		t.Errorf("expected status 'succeeded', got %q", fc.Status)
	}
	if fc.ExitCode == nil || *fc.ExitCode != 0 {
		t.Errorf("expected exit code 0, got %v", fc.ExitCode)
	}
}

func TestManager_ManualRunOfDisabledProducerExecutesForQuarantineRepair(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	schedule := makeSchedule("concurrent", 30)
	schedule.Enabled = false
	schedule.OnSuccess = "roll" // a successful manual run repairs shared data
	st := newFakeStore(schedule, makeApp())
	st.quarantined = true
	m := newTestManager(t, rt, st)

	runID, err := m.Run(schedule.ID, "manual", nil)
	if err != nil {
		t.Fatalf("Run disabled producer repair: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		run, getErr := st.GetScheduleRun(runID)
		if getErr == nil && run.Status == "succeeded" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	run, _ := st.GetScheduleRun(runID)
	t.Fatalf("disabled manual producer run=%+v, want succeeded", run)
}

func TestManager_ManualRunRepairsLegacyWriterWithoutProducerPolicy(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	schedule := makeSchedule("concurrent", 30)
	schedule.Enabled = false
	schedule.DeployTrigger = "never"
	schedule.OnSuccess = "none"
	st := newFakeStore(schedule, makeApp())
	st.quarantined = true
	st.repairRequired = true
	m := newTestManager(t, rt, st)

	runID, err := m.Run(schedule.ID, "manual", nil)
	if err != nil {
		t.Fatalf("Run legacy producer repair: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		run, getErr := st.GetScheduleRun(runID)
		if getErr == nil && run.Status == "succeeded" {
			if !run.PublishesData {
				t.Fatal("legacy repair run was not admitted as a fenced publisher")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	run, _ := st.GetScheduleRun(runID)
	t.Fatalf("legacy manual repair run=%+v, want succeeded publisher", run)
}

func TestManager_Run_RejectsCompatibilityQuarantineBeforeRecordingRun(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	schedule := makeSchedule("concurrent", 30)
	schedule.DeployTrigger = "never"
	st := newFakeStore(schedule, makeApp())
	st.quarantined = true
	m := newTestManager(t, rt, st)

	if runID, err := m.Run(1, "manual", nil); !errors.Is(err, jobs.ErrAppCompatibilityQuarantined) || runID != 0 {
		t.Fatalf("Run() = %d, %v; want zero and compatibility quarantine", runID, err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.runs) != 0 {
		t.Fatalf("quarantined schedule recorded runs: %+v", st.runs)
	}
}

// A deletion whose cleanup failed leaves the app tombstoned. After a restart
// its schedules are loaded again and the manager's in-memory deletion block is
// gone, so admission itself must refuse the app on every path that launches a
// run.
func TestManager_RefusesRunsForATombstonedApp(t *testing.T) {
	cases := map[string]func(m *jobs.Manager, st *fakeStore) (int64, error){
		"Run": func(m *jobs.Manager, _ *fakeStore) (int64, error) {
			return m.Run(1, "cron", nil)
		},
		"RunForDeployment": func(m *jobs.Manager, st *fakeStore) (int64, error) {
			return m.RunForDeployment(1, "deploy", nil, st.deployments[0])
		},
		"RunDeployObligation": func(m *jobs.Manager, st *fakeStore) (int64, error) {
			return m.RunDeployObligation(&db.ScheduleDeployObligation{
				ID: 9, ScheduleID: 1, DeploymentID: st.deployments[0].ID,
				AppVersion: "v1", ProducerCommandJSON: st.schedule.CommandJSON,
				TimeoutSeconds: 30, OnSuccess: "none", RollFallback: "defer", Status: "dispatching",
			})
		},
	}
	for name, admit := range cases {
		t.Run(name, func(t *testing.T) {
			rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
			schedule := makeSchedule("concurrent", 30)
			app := makeApp()
			app.Status = "deleting"
			st := newFakeStore(schedule, app)
			m := newTestManager(t, rt, st)

			if runID, err := admit(m, st); !errors.Is(err, jobs.ErrAppDeleting) || runID != 0 {
				t.Fatalf("admission = %d, %v; want zero and ErrAppDeleting", runID, err)
			}
			st.mu.Lock()
			defer st.mu.Unlock()
			if len(st.runs) != 0 {
				t.Fatalf("tombstoned app recorded runs: %+v", st.runs)
			}
		})
	}
}

func TestManager_RequiredConvergenceSerializesWithConcurrentPolicy(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: block}
	schedule := makeSchedule("concurrent", 30)
	store := newFakeStore(schedule, makeApp())
	store.deployments[0].ContentDigest = "sha256:v1"
	m := newTestManager(t, rt, store)

	if _, err := m.Run(schedule.ID, "manual", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rt.mu.Lock()
		entries := len(rt.deadlinesAtEntry)
		rt.mu.Unlock()
		if entries == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	obligation := &db.ScheduleDeployObligation{
		ID: 9, ScheduleID: schedule.ID, DeploymentID: store.deployments[0].ID,
		AppVersion: "v1", ContentDigest: "sha256:v1",
		ProducerFingerprint: "fingerprint", ProducerCommandJSON: schedule.CommandJSON,
		TimeoutSeconds: 30, OnSuccess: "none", RollFallback: "defer", Status: "dispatching",
	}
	if _, err := m.RunDeployObligation(obligation); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	rt.mu.Lock()
	entriesWhileOrdinaryBlocked := len(rt.deadlinesAtEntry)
	rt.mu.Unlock()
	if entriesWhileOrdinaryBlocked != 1 {
		t.Fatalf("RunOnce entries=%d, want 1: required producer overlapped ordinary concurrent run", entriesWhileOrdinaryBlocked)
	}

	close(block)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rt.mu.Lock()
		entries := len(rt.deadlinesAtEntry)
		rt.mu.Unlock()
		if entries == 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("required convergence run did not execute after ordinary writer completed")
}

// TestManager_Run_SpawnError_CapturesErrorInLog guards that when the runtime
// returns an error (e.g. the command binary is not on PATH, so the process
// never starts), the error text is written to the run log. Otherwise
// `schedule logs --run N` shows an empty file and the failure is undiagnosable.
func TestManager_Run_SpawnError_CapturesErrorInLog(t *testing.T) {
	rt := &fakeRuntime{err: fmt.Errorf(`start one-shot: exec: "python": executable file not found in $PATH`)}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)

	runID, err := m.Run(1, "manual", nil)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)
	time.Sleep(50 * time.Millisecond)

	st.mu.Lock()
	defer st.mu.Unlock()

	if len(st.finishCalls) == 0 || st.finishCalls[0].Status != "failed" {
		t.Fatalf("expected a failed run, got finishCalls=%+v", st.finishCalls)
	}
	// The process never launched, so no exit code was observed: exit_code is null.
	if st.finishCalls[0].ExitCode != nil {
		t.Errorf("spawn-error run exit_code must be nil, got %v", *st.finishCalls[0].ExitCode)
	}
	var logPath string
	for _, lp := range st.logPaths {
		if lp.RunID == runID {
			logPath = lp.Path
		}
	}
	if logPath == "" {
		t.Fatalf("no run-log path recorded for run %d", runID)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read run log %s: %v", logPath, err)
	}
	if !strings.Contains(string(b), "executable file not found") {
		t.Errorf("failed run log must surface the runtime error; got %q", string(b))
	}
}

// TestManager_Run_NonZeroExit_StatusFailed verifies that a non-zero exit code
// marks the run as failed with the correct exit code.
func TestManager_Run_NonZeroExit_StatusFailed(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 2}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)

	runID, err := m.Run(1, "manual", nil)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if runID <= 0 {
		t.Fatalf("expected positive runID, got %d", runID)
	}

	waitForCalls(t, rt, 1, 2*time.Second)
	time.Sleep(50 * time.Millisecond)

	st.mu.Lock()
	defer st.mu.Unlock()

	if len(st.finishCalls) == 0 {
		t.Fatal("expected FinishScheduleRun to be called")
	}
	fc := st.finishCalls[0]
	if fc.Status != "failed" {
		t.Errorf("expected status 'failed', got %q", fc.Status)
	}
	if fc.ExitCode == nil || *fc.ExitCode != 2 {
		t.Errorf("expected exit code 2, got %v", fc.ExitCode)
	}
}

// TestManager_Stop_InFlightRunMarkedInterrupted verifies that a run cancelled
// by service shutdown (Stop) is finalised as "interrupted" with a null exit
// code - distinct from an operator Cancel, which stays "cancelled". The startup
// reconcile re-fires an interrupted deploy-triggered run, so a run killed
// by a restart must be told apart from one an operator deliberately cancelled.
func TestManager_Stop_InFlightRunMarkedInterrupted(t *testing.T) {
	rt := &fakeRuntime{block: make(chan struct{})}
	st := newFakeStore(makeSchedule("concurrent", 0), makeApp())
	m := newTestManager(t, rt, st)

	runID, err := m.Run(1, "register", nil)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Wait until the run is actually executing (RunOnce entered and blocking)
	// so Stop cancels an in-flight run, the case the restart bug hit.
	deadline := time.Now().Add(2 * time.Second)
	for {
		rt.mu.Lock()
		entered := len(rt.deadlinesAtEntry) >= 1
		rt.mu.Unlock()
		if entered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("RunOnce never entered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Service shutdown cancels the in-flight run and waits for it to finalise.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	m.Stop(ctx)

	st.mu.Lock()
	defer st.mu.Unlock()
	run := st.runs[runID]
	if run == nil {
		t.Fatal("run not recorded")
	}
	if run.Status != "interrupted" {
		t.Fatalf("shutdown-cancelled run status = %q, want interrupted", run.Status)
	}
	if run.ExitCode != nil {
		t.Fatalf("interrupted run exit_code must be nil, got %d", *run.ExitCode)
	}
}

func TestManager_ShutdownWaitsForAdmissionAlreadyInsertingRun(t *testing.T) {
	for _, mode := range []string{"stop", "handoff"} {
		t.Run(mode, func(t *testing.T) {
			st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
			st.inserted = make(chan struct{}, 1)
			release := make(chan struct{})
			st.releaseInsert = release
			m := newTestManager(t, &fakeRuntime{}, st)
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			runDone := make(chan error, 1)
			go func() { _, err := m.Run(1, "schedule", nil); runDone <- err }()
			select {
			case <-st.inserted:
			case <-time.After(time.Second):
				t.Fatal("run did not reach insertion")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if mode == "stop" {
				if m.Stop(ctx) {
					t.Fatal("shutdown reported durable completion while a run was still inserting")
				}
			} else if err := m.InterruptAndDrain(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("handoff returned before pending admission finalized: %v", err)
			}
			unblock()
			select {
			case err := <-runDone:
				if !errors.Is(err, jobs.ErrManagerStopped) {
					t.Fatalf("retired owner admitted a run: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("rejected admission did not finalize")
			}
			if mode == "handoff" {
				if err := m.InterruptAndDrain(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestManager_ReloadPauseRejectsAdmissionAlreadyInsertingRun(t *testing.T) {
	rt := &fakeRuntime{}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	st.inserted = make(chan struct{}, 1)
	release := make(chan struct{})
	st.releaseInsert = release
	m := newTestManager(t, rt, st)
	t.Cleanup(func() { m.Stop(context.Background()) })
	result := make(chan error, 1)
	go func() { _, err := m.Run(1, "schedule", nil); result <- err }()
	select {
	case <-st.inserted:
	case <-time.After(time.Second):
		t.Fatal("run did not reach insertion")
	}
	resume := m.PauseAdmissions()
	defer resume()
	if blockers, err := m.ReloadBlockers(); err != nil || len(blockers) == 0 {
		t.Fatalf("handoff ignored pending insertion: %v, %v", blockers, err)
	}
	close(release)
	select {
	case err := <-result:
		if !errors.Is(err, jobs.ErrManagerStopped) {
			t.Fatalf("admission crossed reload fence: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("admission did not return")
	}
	if blockers, err := m.ReloadBlockers(); err != nil || len(blockers) != 0 {
		t.Fatalf("rejected run remained active: %v, %v", blockers, err)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.calls != 0 {
		t.Fatalf("rejected run started a producer: %d calls", rt.calls)
	}
}

func TestManager_ReloadPauseFinishesProducerWithoutInterrupting(t *testing.T) {
	rt := &fakeRuntime{block: make(chan struct{}), entered: make(chan struct{}, 1)}
	sched := makeSchedule("concurrent", 30)
	sched.DeployTrigger, sched.OnSuccess = "first_deploy", "roll"
	st := newFakeStore(sched, makeApp())
	m := newTestManager(t, rt, st)
	t.Cleanup(func() { m.Stop(context.Background()) })
	runID, err := m.Run(1, "schedule", nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-rt.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("producer did not start")
	}
	resume := m.PauseAdmissions()
	resumeNested := m.PauseAdmissions()
	if blockers, err := m.ReloadBlockers(); err != nil || len(blockers) != 1 || !strings.Contains(blockers[0], "test-schedule") {
		t.Fatalf("blockers = %v, %v", blockers, err)
	}
	if _, err := m.Run(1, "schedule", nil); !errors.Is(err, jobs.ErrManagerStopped) {
		t.Fatalf("paused admission: %v", err)
	}
	resumeNested()
	resumeNested()
	if _, err := m.Run(1, "schedule", nil); !errors.Is(err, jobs.ErrManagerStopped) {
		t.Fatalf("nested pause released outer pause: %v", err)
	}
	close(rt.block)
	deadline := time.Now().Add(2 * time.Second)
	for {
		blockers, err := m.ReloadBlockers()
		if err != nil {
			t.Fatal(err)
		}
		if len(blockers) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("producer never finalized")
		}
		time.Sleep(time.Millisecond)
	}
	run, err := st.GetScheduleRun(runID)
	if err != nil || run.Status != "succeeded" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	resume()
	resume()
	if _, err := m.Run(1, "schedule", nil); err != nil {
		t.Fatalf("failed reload resume: %v", err)
	}
}

// TestManager_Run_OverlapSkip_DropsConcurrent verifies that when a run is
// already in-flight with overlap=skip, a second concurrent Run records a
// skipped_overlap row and returns without calling RunOnce again.
func TestManager_Run_OverlapSkip_DropsConcurrent(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{
		exitInfo: process.ExitInfo{Code: 0},
		block:    block,
	}
	st := newFakeStore(makeSchedule("skip", 30), makeApp())
	m := newTestManager(t, rt, st)

	// Start first run — it blocks until we close block.
	runID1, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("first Run() error: %v", err)
	}
	if runID1 <= 0 {
		t.Fatalf("expected positive runID for first run, got %d", runID1)
	}

	// Give goroutine time to acquire the lock before we try the second.
	time.Sleep(20 * time.Millisecond)

	// Second run should be skipped.
	runID2, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("second Run() error: %v", err)
	}
	if runID2 <= 0 {
		t.Fatalf("expected positive runID for skipped run, got %d", runID2)
	}

	// Verify that the skipped run was finished as skipped_overlap.
	st.mu.Lock()
	var skippedFinish *db.FinishScheduleRunParams
	for i := range st.finishCalls {
		if st.finishCalls[i].Status == "skipped_overlap" {
			skippedFinish = &st.finishCalls[i]
			break
		}
	}
	st.mu.Unlock()

	if skippedFinish == nil {
		t.Fatal("expected a FinishScheduleRun call with status 'skipped_overlap'")
	}

	// Unblock the first run.
	close(block)
	waitForCalls(t, rt, 1, 2*time.Second)
}

// TestManager_Run_OverlapQueue_QueuesOneAndSkipsRest exercises the
// overlap=queue policy: while a run is in flight, exactly one further run
// must be queued behind it; only the third (and beyond) must be recorded as
// skipped_overlap. Previously the per-schedule semaphore had capacity 1, so
// queue behaved identically to skip — every concurrent run was dropped
// instead of waiting for its turn.
func TestManager_Run_OverlapQueue_QueuesOneAndSkipsRest(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: block}
	st := newFakeStore(makeSchedule("queue", 30), makeApp())
	m := newTestManager(t, rt, st)

	// Run #1 — starts, blocks inside RunOnce.
	if _, err := m.Run(1, "cron", nil); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	// Let the goroutine reach RunOnce so the per-schedule lock is held.
	time.Sleep(50 * time.Millisecond)

	// Run #2 — must queue (sits waiting on the per-schedule lock).
	if _, err := m.Run(1, "cron", nil); err != nil {
		t.Fatalf("second Run: %v", err)
	}

	// Run #3 — semaphore is full (1 active + 1 queued), so this must skip.
	if _, err := m.Run(1, "cron", nil); err != nil {
		t.Fatalf("third Run: %v", err)
	}

	// Snapshot the inserted run statuses while #1 is still blocked.
	st.mu.Lock()
	var running, skipped int
	for _, r := range st.runs {
		switch r.Status {
		case "running":
			running++
		case "skipped_overlap":
			skipped++
		}
	}
	st.mu.Unlock()

	if running != 2 || skipped != 1 {
		t.Fatalf("queue policy must accept 1 active + 1 queued and skip the rest; got running=%d skipped=%d",
			running, skipped)
	}

	// Drain: closing the block channel releases the active run; the queued
	// run then acquires the lock, hits the (already-closed) block, and runs.
	close(block)
	waitForCalls(t, rt, 2, 2*time.Second)
}

// TestManager_Run_OverlapQueue_CancelOfQueuedRunSkipsExecution verifies that
// cancelling a queued (not-yet-running) overlap is honored: the run must be
// finalized as "cancelled" without ever invoking RunOnce. Prior to the fix,
// registerActive only happened inside execute, so a queued goroutine blocked
// on the per-schedule mutex had no entry in m.active and Cancel silently
// no-op'd; once the active run finished the queued run executed anyway.
func TestManager_Run_OverlapQueue_CancelOfQueuedRunSkipsExecution(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: block}
	st := newFakeStore(makeSchedule("queue", 30), makeApp())
	m := newTestManager(t, rt, st)

	// Run #1 — starts and blocks inside RunOnce, holding the per-schedule lock.
	id1, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	_ = id1
	// Let the goroutine reach RunOnce so the per-schedule lock is held.
	// We can't waitForCalls here — fakeRuntime only increments calls
	// after the block channel closes.
	time.Sleep(50 * time.Millisecond)

	// Run #2 — queues behind #1 (semaphore admits, mu.Lock blocks).
	id2, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}

	// Cancel the queued run BEFORE the active run finishes. The cancel
	// must reach the queued goroutine via its registered context.
	if err := m.Cancel(id2); err != nil {
		t.Fatalf("Cancel queued run: %v", err)
	}

	// Release run #1. With cancel-aware slot acquisition, run #2 may
	// finalise as cancelled before run #1's RunOnce ever returns; wait
	// for BOTH to finalise before asserting on rt.calls so the count
	// includes run #1's completion.
	close(block)

	// Read FinishedAt and Status under the same lock that
	// FinishScheduleRun writes under to keep -race happy.
	deadline := time.Now().Add(2 * time.Second)
	var (
		r1Done   bool
		r2Done   bool
		r2Status string
	)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		r1 := st.runs[id1]
		if r1 != nil && r1.FinishedAt != nil {
			r1Done = true
		}
		r2 := st.runs[id2]
		if r2 != nil && r2.FinishedAt != nil {
			r2Done = true
			r2Status = r2.Status
		}
		st.mu.Unlock()
		if r1Done && r2Done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !r1Done {
		t.Fatal("active run #1 never finalised after release")
	}
	if !r2Done {
		t.Fatal("queued run #2 never finalised after cancel + release")
	}
	if r2Status != "cancelled" {
		t.Errorf("queued run after cancel: status=%q, want %q", r2Status, "cancelled")
	}

	rt.mu.Lock()
	calls := rt.calls
	rt.mu.Unlock()
	if calls != 1 {
		t.Errorf("RunOnce calls=%d, want 1 — queued run must not execute after cancel", calls)
	}
}

// TestManager_Run_OverlapQueue_TimeoutStartsAfterDequeue verifies that for
// the queue policy a queued run's timeout window begins when the runtime
// actually starts — not when the run was admitted to the queue. Previously
// the timeout context was created up-front, so a queued run's deadline ate
// into its execution window: a run that waited 700ms in queue with a 1s
// timeout would only have ~300ms left when it finally executed, even
// though the user expected a full 1s.
func TestManager_Run_OverlapQueue_TimeoutStartsAfterDequeue(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: block}
	st := newFakeStore(makeSchedule("queue", 1), makeApp()) // 1s per-run timeout
	m := newTestManager(t, rt, st)

	// Run #1 — starts and blocks holding the per-schedule lock.
	if _, err := m.Run(1, "cron", nil); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	// Run #2 — queues behind #1.
	if _, err := m.Run(1, "cron", nil); err != nil {
		t.Fatalf("second Run: %v", err)
	}

	// Spend most of the 1s timeout waiting in the queue.
	time.Sleep(700 * time.Millisecond)

	// Release #1 so #2 dequeues and runs. The block channel is closed,
	// so #2's RunOnce returns immediately after recording its deadline.
	close(block)

	waitForCalls(t, rt, 2, 3*time.Second)

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.deadlinesAtEntry) < 2 {
		t.Fatalf("expected 2 captured deadlines, got %d", len(rt.deadlinesAtEntry))
	}
	// Run #2 must enter RunOnce with close to a full 1s of timeout left,
	// not the residue (~300ms) left after queuing for 700ms.
	if rt.deadlinesAtEntry[1] < 600*time.Millisecond {
		t.Errorf("queued run entered RunOnce with %v left on deadline; want > 600ms — timeout must start at execute, not queue admission",
			rt.deadlinesAtEntry[1])
	}
}

// TestManager_Run_OverlapQueue_CancelledQueuedRunFreesSlotImmediately
// verifies that cancelling a queued run releases its queue slot without
// waiting for the active run to finish. Previously the queued goroutine
// was blocked on a sync.Mutex.Lock that ignored ctx cancellation, so its
// queue-semaphore slot stayed occupied until the active run released the
// per-schedule lock. Until then a new Run() correctly admittable into
// the queue was wrongly recorded as skipped_overlap.
func TestManager_Run_OverlapQueue_CancelledQueuedRunFreesSlotImmediately(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: block}
	st := newFakeStore(makeSchedule("queue", 30), makeApp())
	m := newTestManager(t, rt, st)

	// Run #1 — starts and blocks holding the per-schedule lock.
	if _, err := m.Run(1, "cron", nil); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	// Run #2 — queues behind #1 (sem now full: 1 active + 1 queued).
	id2, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}

	// Cancel the queued run. The cancellation must propagate to the
	// schedule-lock acquisition and free the queue slot immediately.
	if err := m.Cancel(id2); err != nil {
		t.Fatalf("Cancel queued run: %v", err)
	}

	// Wait for #2 to be finalised as cancelled. With the bug, this never
	// happens until run #1 finishes; assert a tight bound so the failure
	// mode is obvious.
	deadline := time.Now().Add(500 * time.Millisecond)
	var r2Status string
	for time.Now().Before(deadline) {
		st.mu.Lock()
		r := st.runs[id2]
		var done bool
		if r != nil && r.FinishedAt != nil {
			done = true
			r2Status = r.Status
		}
		st.mu.Unlock()
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if r2Status != "cancelled" {
		t.Fatalf("queued run #2 not finalised as cancelled within 500ms (got %q) — cancellation must release the queue slot synchronously",
			r2Status)
	}

	// Run #3 — must be admittable now that #2's slot has been freed.
	id3, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("third Run: %v", err)
	}
	st.mu.Lock()
	r3 := st.runs[id3]
	var r3Status string
	if r3 != nil {
		r3Status = r3.Status
	}
	st.mu.Unlock()
	if r3Status != "running" {
		t.Errorf("third run after cancelling queued #2: status=%q, want %q — cancellation must free the queue slot",
			r3Status, "running")
	}

	// Drain.
	close(block)
	waitForCalls(t, rt, 2, 2*time.Second)
}

// TestManager_Run_OverlapQueue_PreservesAdmissionOrder verifies that for
// back-to-back Run() calls under the queue policy, the run admitted first
// is the one that actually executes first. Without synchronous slot
// acquisition, two goroutines launched in quick succession race for the
// per-schedule lock and the later-admitted run can win — breaking
// admission order and confusing cancellation semantics.
//
// The test distinguishes which run entered RunOnce by cancelling the
// first-admitted run while the active one is blocked. If the first run
// is the active run (correct order), cancelling it makes RunOnce return
// (ctx.Done branch) and rt.calls increments to 1. If the second run
// happened to win the lock instead, cancelling the first (queued) run
// finalises it without ever entering RunOnce, so rt.calls stays at 0.
func TestManager_Run_OverlapQueue_PreservesAdmissionOrder(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: block}
	st := newFakeStore(makeSchedule("queue", 30), makeApp())
	m := newTestManager(t, rt, st)

	// Back-to-back admissions with no sleep between them so the launched
	// goroutines race.
	id1, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	id2, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}

	// Give goroutines time to schedule and at least one to enter RunOnce.
	time.Sleep(50 * time.Millisecond)

	// Cancel the first-admitted run. With correct ordering it is the
	// active one (in RunOnce); cancellation drives RunOnce to its
	// ctx.Done branch and increments rt.calls. With wrong ordering it
	// is queued and rt.calls stays at zero.
	if err := m.Cancel(id1); err != nil {
		t.Fatalf("Cancel id1: %v", err)
	}

	// Poll for run #1 to finalise — bounds the wait.
	deadline := time.Now().Add(2 * time.Second)
	var r1Status string
	for time.Now().Before(deadline) {
		st.mu.Lock()
		r := st.runs[id1]
		var done bool
		if r != nil && r.FinishedAt != nil {
			done = true
			r1Status = r.Status
		}
		st.mu.Unlock()
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if r1Status != "cancelled" {
		t.Fatalf("first run status=%q, want cancelled", r1Status)
	}

	rt.mu.Lock()
	calls := rt.calls
	rt.mu.Unlock()
	if calls != 1 {
		t.Fatalf("after cancelling first-admitted run: rt.calls=%d, want 1 — first-admitted run must have been the active one (entered RunOnce)", calls)
	}

	// Drain: release the second run.
	close(block)
	waitForCalls(t, rt, 2, 2*time.Second)

	deadline = time.Now().Add(2 * time.Second)
	var r2Status string
	for time.Now().Before(deadline) {
		st.mu.Lock()
		r := st.runs[id2]
		var done bool
		if r != nil && r.FinishedAt != nil {
			done = true
			r2Status = r.Status
		}
		st.mu.Unlock()
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if r2Status != "succeeded" {
		t.Errorf("second run status=%q, want succeeded", r2Status)
	}
}

// TestManager_Run_OverlapQueue_QueueSlotFreedWhenDequeued verifies that
// promoting a queued run to active releases its queue-semaphore slot, so
// a fresh trigger can take its place behind the now-active run.
// Otherwise the queue policy collapses to a one-active-only policy:
// every trigger that arrives while a formerly-queued run is executing is
// recorded as skipped_overlap even though no run is actually waiting.
func TestManager_Run_OverlapQueue_QueueSlotFreedWhenDequeued(t *testing.T) {
	block := make(chan struct{})
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: block}
	st := newFakeStore(makeSchedule("queue", 30), makeApp())
	m := newTestManager(t, rt, st)

	// Run #1 — active, blocks in RunOnce.
	id1, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	// Run #2 — queues behind #1.
	if _, err := m.Run(1, "cron", nil); err != nil {
		t.Fatalf("second Run: %v", err)
	}

	// Cancel #1 so it exits RunOnce. The queued #2 will then acquire
	// the slot and itself block in RunOnce on the same channel.
	if err := m.Cancel(id1); err != nil {
		t.Fatalf("Cancel id1: %v", err)
	}

	// Wait for #2 to enter RunOnce. deadlinesAtEntry length is the
	// count of RunOnce entries (incremented before block).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rt.mu.Lock()
		entries := len(rt.deadlinesAtEntry)
		rt.mu.Unlock()
		if entries >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	rt.mu.Lock()
	entries := len(rt.deadlinesAtEntry)
	rt.mu.Unlock()
	if entries < 2 {
		t.Fatal("Run #2 never entered RunOnce after Run #1 was cancelled")
	}

	// Run #2 is now the active run. The queue slot must have been
	// freed when #2 was promoted, so #3 must queue (status="running"),
	// not be rejected.
	id3, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("third Run: %v", err)
	}
	st.mu.Lock()
	r3 := st.runs[id3]
	var r3Status string
	if r3 != nil {
		r3Status = r3.Status
	}
	st.mu.Unlock()
	if r3Status != "running" {
		t.Errorf("after Run #2 became active, Run #3 status=%q, want %q — queue slot must be freed when a queued run starts executing",
			r3Status, "running")
	}

	// Drain. Wait for both #2 and #3 to complete RunOnce before returning,
	// otherwise the in-flight goroutines keep writing to t.TempDir() while
	// t.Cleanup tries to remove the directory — surfaces as a flaky
	// "directory not empty" failure under -race.
	close(block)
	waitForCalls(t, rt, 3, 2*time.Second)
}

// TestManager_Run_PersistsLogPath verifies that Manager calls SetScheduleRunLogPath
// with a non-empty path after opening the log file for a run.
func TestManager_Run_PersistsLogPath(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)

	if _, err := m.Run(1, "schedule", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)
	time.Sleep(50 * time.Millisecond)

	st.mu.Lock()
	defer st.mu.Unlock()

	if len(st.logPaths) != 1 {
		t.Fatalf("expected 1 SetScheduleRunLogPath call, got %d", len(st.logPaths))
	}
	got := st.logPaths[0].Path
	if !strings.Contains(got, "run-") || !strings.HasSuffix(got, ".log") {
		t.Fatalf("expected log path containing run- and ending .log, got %q", got)
	}
}

// TestManager_Run_TimeoutMarksTimedOut verifies that when a run exceeds its
// timeout, RunOnce receives a cancelled context and the run is marked timed_out.
func TestManager_Run_TimeoutMarksTimedOut(t *testing.T) {
	// block is never closed; RunOnce will block until ctx expires.
	block := make(chan struct{})
	rt := &fakeRuntime{
		block: block,
		// exitInfo is not used — fakeRuntime returns Signaled=true on ctx.Done().
	}
	// TimeoutSeconds=1 so the context expires after 1 second.
	st := newFakeStore(makeSchedule("concurrent", 1), makeApp())
	m := newTestManager(t, rt, st)

	runID, err := m.Run(1, "cron", nil)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if runID <= 0 {
		t.Fatalf("expected positive runID, got %d", runID)
	}

	// Wait for RunOnce to be called (ctx expires after 1s, then RunOnce returns).
	waitForCalls(t, rt, 1, 3*time.Second)
	time.Sleep(50 * time.Millisecond)

	st.mu.Lock()
	defer st.mu.Unlock()

	if len(st.finishCalls) == 0 {
		t.Fatal("expected FinishScheduleRun to be called")
	}
	fc := st.finishCalls[0]
	if fc.Status != "timed_out" {
		t.Errorf("expected status 'timed_out', got %q", fc.Status)
	}
	// A timed-out run was killed, not exited on its own: exit_code is null.
	if fc.ExitCode != nil {
		t.Errorf("timed_out run exit_code must be nil, got %v", *fc.ExitCode)
	}
}

// TestManager_Run_UsesLatestDeploymentBundleDir guards against regressing to a
// hardcoded "<appsDir>/<slug>/current" path; bundles are addressed via the
// deployment row's BundleDir, not a symlink that doesn't exist.
func TestManager_Run_UsesLatestDeploymentBundleDir(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	st.deployments = []*db.Deployment{
		// Newest first — Manager should pick deployments[0].
		{ID: 2, AppID: 10, Version: "v2", BundleDir: "/tmp/bundles/v2"},
		{ID: 1, AppID: 10, Version: "v1", BundleDir: "/tmp/bundles/v1"},
	}
	m := newTestManager(t, rt, st)

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.lastParams.Dir != "/tmp/bundles/v2" {
		t.Fatalf("expected StartParams.Dir from latest deployment, got %q", rt.lastParams.Dir)
	}
}

func TestManager_RunForDeploymentSnapshotsBundleProvenance(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	target := &db.Deployment{
		ID: 22, AppID: 10, Version: "v22", BundleDir: "/tmp/bundles/v22", ContentDigest: "sha256:22",
	}
	st.deployments = []*db.Deployment{target}
	runID, err := m.RunForDeployment(1, "deploy", nil, target)
	if err != nil {
		t.Fatalf("RunForDeployment: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)
	st.mu.Lock()
	run := st.runs[runID]
	st.mu.Unlock()
	if run == nil || run.DeploymentID == nil || *run.DeploymentID != target.ID ||
		run.AppVersion != target.Version || run.ContentDigest != target.ContentDigest {
		t.Fatalf("run provenance = %+v, want deployment %+v", run, target)
	}
	rt.mu.Lock()
	dir := rt.lastParams.Dir
	rt.mu.Unlock()
	if dir != target.BundleDir {
		t.Fatalf("runtime dir = %q, want %q", dir, target.BundleDir)
	}
}

// TestManager_Run_FailsWhenNoDeployments verifies admission fails before a run
// row exists when no immutable bundle can be snapshotted.
func TestManager_Run_FailsWhenNoDeployments(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	st.deployments = nil
	m := newTestManager(t, rt, st)

	if _, err := m.Run(1, "manual", nil); err == nil {
		t.Fatal("Run error = nil, want missing deployment error")
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.finishCalls) != 0 {
		t.Fatalf("finish calls = %d, want none before admission", len(st.finishCalls))
	}
	if rt.calls != 0 {
		t.Errorf("expected RunOnce not to be called when no deployments, got %d calls", rt.calls)
	}
}

// TestJobsManager_RoutesToLowestIndexedTier verifies that a job runs on the
// lowest-indexed placement tier. When the placement map assigns replica 0 to
// "remote" and replica 1 to "local", the lowest-indexed tier is "remote" and
// the remote runtime must be invoked. Because the remote runtime does not
// provide host-side app data, AppDataPath and every SharedMounts HostPath must
// be stripped from the params while SourceSlug is preserved.
func TestJobsManager_RoutesToLowestIndexedTier(t *testing.T) {
	dir := t.TempDir()

	defaultRT := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	remote := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, remote: true}

	pm := process.NewManager(dir, defaultRT)
	pm.RegisterRuntime("remote", remote)

	app := makeApp()
	app.ReplicaPlacement = `{"remote":1,"local":1}`

	sched := makeSchedule("skip", 0)
	st := newFakeStore(sched, app)
	st.mounts = []*db.SharedDataMount{{SourceSlug: "shared-src", SourceAppID: 41}}

	m, err := jobs.NewManager(pm, []string{"remote", "local"}, "local", st, nil, dir, dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, remote, 1, 2*time.Second)

	defaultRT.mu.Lock()
	localCalls := defaultRT.calls
	defaultRT.mu.Unlock()
	if localCalls != 0 {
		t.Errorf("local runtime calls = %d, want 0 - job must not run on local when remote is lowest-indexed tier", localCalls)
	}

	remote.mu.Lock()
	remoteCalls := remote.calls
	params := remote.lastParams
	remote.mu.Unlock()

	if remoteCalls != 1 {
		t.Errorf("remote runtime calls = %d, want 1", remoteCalls)
	}
	if params.Tier != "remote" {
		t.Errorf("StartParams.Tier = %q, want %q", params.Tier, "remote")
	}
	if params.AppDataPath != "" {
		t.Errorf("StartParams.AppDataPath = %q, want empty - remote runtime must not receive host app-data path", params.AppDataPath)
	}
	for i, sm := range params.SharedMounts {
		if sm.HostPath != "" {
			t.Errorf("SharedMounts[%d].HostPath = %q, want empty - remote runtime must not receive host mount paths", i, sm.HostPath)
		}
		if sm.SourceSlug == "" {
			t.Errorf("SharedMounts[%d].SourceSlug is empty, want preserved", i)
		}
	}
	if len(params.SharedMounts) == 0 {
		t.Error("SharedMounts is empty, want at least one entry with SourceSlug=shared-src")
	} else if params.SharedMounts[0].SourceSlug != "shared-src" {
		t.Errorf("SharedMounts[0].SourceSlug = %q, want %q", params.SharedMounts[0].SourceSlug, "shared-src")
	} else if params.SharedMounts[0].SourceAppID != 41 {
		t.Errorf("SharedMounts[0].SourceAppID = %d, want 41", params.SharedMounts[0].SourceAppID)
	}
}

type fakeScheduleRecorder struct {
	mu    sync.Mutex
	calls []scheduleRunCall
}

type scheduleRunCall struct{ Slug, Schedule, Status string }

func (f *fakeScheduleRecorder) RecordScheduleRun(slug, schedule, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, scheduleRunCall{slug, schedule, status})
}

// TestManager_Run_RecordsScheduleMetric verifies finishRun pushes a terminal
// run to the injected recorder with {app slug, schedule name, status}.
func TestManager_Run_RecordsScheduleMetric(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	rec := &fakeScheduleRecorder{}
	m.SetScheduleMetrics(rec)

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)

	// finishRun (and the metric push) runs asynchronously after the run
	// goroutine exits, so poll the recorder rather than sleeping a fixed amount.
	deadline := time.Now().Add(2 * time.Second)
	for {
		rec.mu.Lock()
		n := len(rec.calls)
		rec.mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.calls) == 0 {
		t.Fatal("expected RecordScheduleRun to be called")
	}
	c := rec.calls[0]
	if c.Slug != "test-app" || c.Schedule != "test-schedule" || c.Status != "succeeded" {
		t.Fatalf("RecordScheduleRun = %+v, want {test-app test-schedule succeeded}", c)
	}
}

// A scheduled run shares its activation's result cache, so a refresh job can
// warm what the app's sessions will read.
func TestManager_Run_ProvisionsTheActivationCache(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	cacheRoot := t.TempDir()
	pm := process.NewManager(t.TempDir(), rt)
	if err := pm.SetAppCache(cacheRoot, 48); err != nil {
		t.Fatal(err)
	}
	m, err := jobs.NewManager(pm, nil, process.DefaultTier, st, nil, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)

	rt.mu.Lock()
	p := rt.lastParams
	rt.mu.Unlock()
	want := filepath.Join(cacheRoot, "test-app", "d1")
	if p.AppCachePath != want || p.AppCacheMaxMB != 48 {
		t.Fatalf("RunOnce cache = %q/%d MB, want %q/48 MB", p.AppCachePath, p.AppCacheMaxMB, want)
	}
	if st, err := os.Stat(want); err != nil || !st.IsDir() {
		t.Fatalf("namespace not created before the run: %v", err)
	}
}

func TestManager_Run_NoCacheWhenUnwired(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitForCalls(t, rt, 1, 2*time.Second)

	rt.mu.Lock()
	p := rt.lastParams
	rt.mu.Unlock()
	if p.AppCachePath != "" || p.AppCacheMaxMB != 0 {
		t.Fatalf("RunOnce cache = %q/%d MB with no cache configured", p.AppCachePath, p.AppCacheMaxMB)
	}
}

// A run can pin a deployment the app has moved past; when it ends, namespaces
// nothing retains are released and the ones still retained survive.
func TestManager_Run_PrunesReleasedNamespacesWhenItEnds(t *testing.T) {
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	st.deployments[0].ID = 5
	st.cacheRetention = &db.CacheRetention{Retained: map[int64]bool{5: true}, MaxID: 5}
	cacheRoot := t.TempDir()
	released := filepath.Join(cacheRoot, "test-app", "d3")
	if err := os.MkdirAll(released, 0o750); err != nil {
		t.Fatal(err)
	}
	pm := process.NewManager(t.TempDir(), rt)
	if err := pm.SetAppCache(cacheRoot, 48); err != nil {
		t.Fatal(err)
	}
	m, err := jobs.NewManager(pm, nil, process.DefaultTier, st, nil, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := m.Run(1, "manual", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(released); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the released namespace survived the end of the run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(cacheRoot, "test-app", "d5")); err != nil {
		t.Fatalf("the run's own retained namespace was pruned: %v", err)
	}
}

func TestManager_RequiredProducerAdmissionDoesNotBlockDispatcher(t *testing.T) {
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, &fakeRuntime{}, st)
	defer m.Stop(context.Background())
	release := m.AcquireProducerGates([]int64{st.schedule.ID})
	obligation := &db.ScheduleDeployObligation{ID: 1, ScheduleID: st.schedule.ID, DeploymentID: st.deployments[0].ID, ProducerCommandJSON: st.schedule.CommandJSON}
	// The first dispatcher reserves admission and waits asynchronously for the
	// producer barrier. A second dispatcher must return rather than queue on it.
	if _, err := m.RunDeployObligation(obligation); err != nil {
		release()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := m.RunDeployObligation(obligation); done <- err }()
	select {
	case err := <-done:
		release()
		if err == nil {
			t.Fatal("busy producer admission succeeded")
		}
	case <-time.After(time.Second):
		release()
		<-done
		t.Fatal("busy producer admission blocked the durable dispatcher")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.runs) != 1 {
		t.Fatalf("busy admission inserted another run: %d", len(st.runs))
	}
}

// noTransitionStore completes runs like fakeStore but reports, as the real
// store does for a run that was already terminal, that this call made no
// transition.
type noTransitionStore struct{ *fakeStore }

func (s noTransitionStore) CompleteScheduleRun(p db.CompleteScheduleRunParams) (*db.ScheduleRunCompletion, error) {
	completion, err := s.fakeStore.CompleteScheduleRun(p)
	if err != nil {
		return nil, err
	}
	return &db.ScheduleRunCompletion{UnsafeWrite: completion.UnsafeWrite}, nil
}

// captureSlog routes the default logger to a JSON buffer for one test and
// returns a function decoding every record carrying msg.
func captureSlog(t *testing.T) func(msg string) []map[string]any {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(lockedWriter{&mu, &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func(msg string) []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		var out []map[string]any
		for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var rec map[string]any
			if json.Unmarshal([]byte(raw), &rec) == nil && rec["msg"] == msg {
				out = append(out, rec)
			}
		}
		return out
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// runToCompletion runs schedule 1 and returns once its goroutine, including
// finishRun's reporting, has fully returned.
func runToCompletion(t *testing.T, m *jobs.Manager, attempts func() int) {
	t.Helper()
	if _, err := m.Run(1, "schedule", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for attempts() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("run never reached terminal persistence")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !m.Stop(ctx) {
		t.Fatal("manager did not join the run goroutine")
	}
}

func (f *fakeStore) attempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.terminalAttempts
}

// A completion that made no transition (the run was already terminal) must
// report nothing: the writer that did make it already reported the outcome.
func TestManager_FinishRun_ReportsOnlyCommittedTransitions(t *testing.T) {
	logs := captureSlog(t)
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 1}}
	base := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	dir := t.TempDir()
	m, err := jobs.NewManager(process.NewManager(dir, rt), nil, process.DefaultTier, noTransitionStore{base}, nil, dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := &fakeScheduleRecorder{}
	m.SetScheduleMetrics(rec)

	runToCompletion(t, m, base.attempts)

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.calls) != 0 {
		t.Fatalf("RecordScheduleRun called without a transition: %+v", rec.calls)
	}
	if got := logs("schedule_run_finished"); len(got) != 0 {
		t.Fatalf("schedule_run_finished logged without a transition: %v", got)
	}
}

func TestManager_FinishRun_LogsNamedOutcome(t *testing.T) {
	logs := captureSlog(t)
	rt := &fakeRuntime{exitInfo: process.ExitInfo{Code: 7}}
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, rt, st)
	rec := &fakeScheduleRecorder{}
	m.SetScheduleMetrics(rec)

	runToCompletion(t, m, st.attempts)

	got := logs("schedule_run_finished")
	if len(got) != 1 {
		t.Fatalf("schedule_run_finished lines = %v, want exactly 1", got)
	}
	line := got[0]
	if line["level"] != "WARN" || line["app"] != "test-app" || line["schedule"] != "test-schedule" ||
		line["schedule_id"] != float64(1) || line["status"] != "failed" ||
		line["exit_code"] != float64(7) || line["trigger"] != "schedule" {
		t.Fatalf("schedule_run_finished = %v", line)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.calls) != 1 || rec.calls[0] != (scheduleRunCall{"test-app", "test-schedule", "failed"}) {
		t.Fatalf("RecordScheduleRun calls = %+v", rec.calls)
	}
}

func TestManager_ReportScheduleRunTransitions_InheritedInterruptions(t *testing.T) {
	logs := captureSlog(t)
	m := newTestManager(t, &fakeRuntime{}, newFakeStore(makeSchedule("concurrent", 30), makeApp()))
	rec := &fakeScheduleRecorder{}
	m.SetScheduleMetrics(rec)

	m.ReportScheduleRunTransitions(
		db.ScheduleRunTransition{RunID: 41, ScheduleID: 5, ScheduleName: "extract", AppSlug: "app-a", Status: "interrupted", Trigger: "schedule"},
		db.ScheduleRunTransition{RunID: 42, ScheduleID: 6, ScheduleName: "publish", AppSlug: "app-b", Status: "succeeded", Trigger: "manual", ExitCode: intPtrTest(0)},
	)

	got := logs("schedule_run_finished")
	if len(got) != 2 {
		t.Fatalf("schedule_run_finished lines = %v, want 2", got)
	}
	// interrupted needs an operator; succeeded does not.
	if got[0]["level"] != "WARN" || got[0]["schedule"] != "extract" || got[0]["exit_code"] != nil {
		t.Fatalf("interrupted line = %v", got[0])
	}
	if v, present := got[0]["exit_code"]; !present || v != nil {
		t.Fatalf("interrupted exit_code must be logged as null, got present=%v value=%v", present, v)
	}
	if got[1]["level"] != "INFO" || got[1]["schedule"] != "publish" || got[1]["exit_code"] != float64(0) {
		t.Fatalf("succeeded line = %v", got[1])
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := []scheduleRunCall{{"app-a", "extract", "interrupted"}, {"app-b", "publish", "succeeded"}}
	if len(rec.calls) != 2 || rec.calls[0] != want[0] || rec.calls[1] != want[1] {
		t.Fatalf("RecordScheduleRun calls = %+v, want %+v", rec.calls, want)
	}
}

func intPtrTest(i int) *int { return &i }

// A person who presses "run now" while a required producer run owns the
// schedule gets an answer. The request holds the app's deploy lock, so waiting
// for the producer would also block every deploy and restart of the app.
func TestManager_ManualRunIsRefusedWhileARequiredProducerOwnsTheSchedule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		waiting bool // the producer is still waiting for the barrier
	}{{"running", false}, {"waiting", true}} {
		t.Run(tc.name, func(t *testing.T) {
			jobs.SetManualAdmissionBudget(t, 50*time.Millisecond)
			st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
			m := newTestManager(t, &fakeRuntime{}, st)
			defer m.Stop(context.Background())
			release := sync.OnceFunc(m.AcquireProducerGates([]int64{st.schedule.ID}))
			defer release()
			want := 0
			if tc.waiting {
				if _, err := m.RunDeployObligation(&db.ScheduleDeployObligation{
					ID: 1, ScheduleID: st.schedule.ID, DeploymentID: st.deployments[0].ID,
					ProducerCommandJSON: st.schedule.CommandJSON,
				}); err != nil {
					t.Fatal(err)
				}
				want = 1
			}
			done := make(chan error, 1)
			go func() { _, err := m.Run(st.schedule.ID, "manual", nil); done <- err }()
			select {
			case err := <-done:
				if !errors.Is(err, jobs.ErrScheduleBusy) {
					t.Fatalf("Run = %v, want ErrScheduleBusy", err)
				}
			case <-time.After(3 * time.Second):
				release()
				<-done
				t.Fatal("a manual run waited for the producer")
			}
			st.mu.Lock()
			defer st.mu.Unlock()
			if len(st.runs) != want {
				t.Fatalf("refused run left %d rows, want %d", len(st.runs), want)
			}
		})
	}
}

// A cron boundary has nobody waiting for an answer and queues as before.
func TestManager_CronRunWaitsForARequiredProducer(t *testing.T) {
	jobs.SetManualAdmissionBudget(t, 20*time.Millisecond)
	st := newFakeStore(makeSchedule("concurrent", 30), makeApp())
	m := newTestManager(t, &fakeRuntime{}, st)
	defer m.Stop(context.Background())
	release := sync.OnceFunc(m.AcquireProducerGates([]int64{st.schedule.ID}))
	defer release()
	done := make(chan error, 1)
	go func() { _, err := m.Run(st.schedule.ID, "schedule", nil); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("cron run returned %v while the producer owned the schedule", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("cron run after the producer finished: %v", err)
	}
}
