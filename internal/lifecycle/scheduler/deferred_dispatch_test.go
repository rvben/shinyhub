package scheduler

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	jobspkg "github.com/rvben/shinyhub/internal/jobs"
)

// deployingJobs rejects every run while the app is being deployed, as the job
// manager does.
type deployingJobs struct {
	fakeJobs
	mu        sync.Mutex
	deploying bool
	started   []string
}

func (j *deployingJobs) RunScheduled(_ context.Context, id int64, trigger string) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.deploying {
		return 0, fmt.Errorf("run: %w", jobspkg.ErrAppDeploying)
	}
	if err := j.err; err != nil {
		return 0, err
	}
	j.started = append(j.started, fmt.Sprintf("%d/%s", id, trigger))
	return int64(len(j.started)), nil
}

func (j *deployingJobs) finishDeploy(err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.deploying, j.err = false, err
}

func (j *deployingJobs) runs() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.started...)
}

// lockedStore lets a test change a schedule while the scheduler reads it.
type lockedStore struct {
	fakeStore
	mu sync.Mutex
}

func (s *lockedStore) GetSchedule(id int64) (*db.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sched, err := s.fakeStore.GetSchedule(id)
	if err != nil {
		return nil, err
	}
	c := *sched
	return &c, nil
}

func (s *lockedStore) change(f func(*fakeStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.fakeStore)
}

func startDuringDeploy(t *testing.T, sched *db.Schedule, last *db.ScheduleRun) (*Scheduler, *deployingJobs, *lockedStore, *fakeMetrics) {
	t.Helper()
	store := &lockedStore{fakeStore: fakeStore{enabled: []*db.Schedule{sched}}}
	if last != nil {
		store.lastSucc = map[int64]*db.ScheduleRun{sched.ID: last}
	}
	j := &deployingJobs{deploying: true}
	m := &fakeMetrics{}
	s := New(j, store, time.UTC)
	s.SetMetrics(m)
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		cancel()
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { cancel(); s.Stop() })
	return s, j, store, m
}

func (s *Scheduler) waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.deferred)
}

// retryNow makes one round of retries and waits until none is under way.
func (s *Scheduler) retryNow(t *testing.T) {
	t.Helper()
	s.retryDeferred()
	eventually(t, "the retries return", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, d := range s.deferred {
			if d.running {
				return false
			}
		}
		return true
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func weekly() *db.Schedule {
	return &db.Schedule{ID: 3, AppID: 4, Name: "weekly", CronExpr: "@every 168h", Enabled: true, MissedPolicy: "skip"}
}

var weeklyTarget = dispatchTarget{scheduleID: 3, name: "weekly", slug: "app-4"}

// A boundary that falls in a deployment is owed one run, however many
// boundaries the deployment spans.
func TestScheduler_BoundaryDuringDeployRunsOnceAfterIt(t *testing.T) {
	s, j, _, m := startDuringDeploy(t, weekly(), nil)

	s.dispatch(weeklyTarget, TriggerSchedule)
	s.dispatch(weeklyTarget, TriggerSchedule)
	if err := s.Reload(3); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	s.retryNow(t)
	if got := j.runs(); len(got) != 0 {
		t.Fatalf("runs during the deployment = %v, want none", got)
	}

	j.finishDeploy(nil)
	eventually(t, "a run after the deployment", func() bool { return len(j.runs()) > 0 })
	eventually(t, "nothing waits", func() bool { return s.waiting() == 0 })
	s.retryNow(t)
	if got := fmt.Sprint(j.runs()); got != "[3/schedule]" {
		t.Fatalf("runs = %s, want one scheduled run", got)
	}
	want := fmt.Sprint([]dispatchFailure{{"app-4", "weekly", DispatchRejectAppDeploying}})
	if _, got := m.snapshot(); fmt.Sprint(got) != want {
		t.Fatalf("dispatch failures = %v, want %s: only the second boundary has no run", got, want)
	}
}

// A catch-up run that meets a deployment keeps its trigger.
func TestScheduler_CatchUpDuringDeployRunsAfterIt(t *testing.T) {
	sched := &db.Schedule{ID: 3, AppID: 4, Name: "daily", CronExpr: "@every 24h", Enabled: true, MissedPolicy: "run_once"}
	last := &db.ScheduleRun{ID: 9, ScheduleID: 3, StartedAt: time.Now().Add(-25 * time.Hour), Status: "succeeded"}
	s, j, _, _ := startDuringDeploy(t, sched, last)

	eventually(t, "the catch-up run waits", func() bool { return s.waiting() == 1 })
	j.finishDeploy(nil)
	eventually(t, "a run after the deployment", func() bool { return len(j.runs()) > 0 })
	if got := fmt.Sprint(j.runs()); got != "[3/missed]" {
		t.Fatalf("runs = %s, want one missed run", got)
	}
}

func TestScheduler_DeferredRunIsDroppedWithItsSchedule(t *testing.T) {
	for name, change := range map[string]func(*fakeStore){
		"disabled": func(f *fakeStore) {
			c := *f.enabled[0]
			c.Enabled = false
			f.enabled = []*db.Schedule{&c}
		},
		"deleted": func(f *fakeStore) { f.enabled = nil },
	} {
		t.Run(name, func(t *testing.T) {
			s, j, store, _ := startDuringDeploy(t, weekly(), nil)
			s.dispatch(weeklyTarget, TriggerSchedule)
			if s.waiting() != 1 {
				t.Fatal("the dispatch does not wait")
			}
			store.change(change)
			j.finishDeploy(nil)
			eventually(t, "nothing waits", func() bool { return s.waiting() == 0 })
			if got := j.runs(); len(got) != 0 {
				t.Fatalf("runs = %v, want none", got)
			}
		})
	}
}

// Waiting solves only the deployment: any other rejection after it is final and
// reported under the name the schedule has by then.
func TestScheduler_DeferredRunRejectedAfterDeployIsReported(t *testing.T) {
	s, j, store, m := startDuringDeploy(t, weekly(), nil)
	s.dispatch(weeklyTarget, TriggerSchedule)
	store.change(func(f *fakeStore) {
		c := *f.enabled[0]
		c.Name = "renamed"
		f.enabled = []*db.Schedule{&c}
	})
	j.finishDeploy(jobspkg.ErrAppCompatibilityQuarantined)
	eventually(t, "nothing waits", func() bool { return s.waiting() == 0 })
	want := fmt.Sprint([]dispatchFailure{{"app-4", "renamed", DispatchRejectQuarantined}})
	if _, got := m.snapshot(); fmt.Sprint(got) != want {
		t.Fatalf("dispatch failures = %v, want %s", got, want)
	}
}

func TestScheduler_StopDropsDeferredRuns(t *testing.T) {
	s, j, _, _ := startDuringDeploy(t, weekly(), nil)
	s.dispatch(weeklyTarget, TriggerSchedule)
	s.Stop()
	j.finishDeploy(nil)
	s.dispatch(weeklyTarget, TriggerSchedule) // a callback that outlived the cron loop
	s.retryNow(t)
	if n := s.waiting(); n != 0 {
		t.Fatalf("%d dispatches wait after Stop", n)
	}
}
