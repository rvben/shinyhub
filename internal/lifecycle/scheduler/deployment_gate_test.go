package scheduler

import (
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	jobspkg "github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/process"
)

// The real store and the real job manager, with the two things handleDeployApp
// holds while a bundle is built: the pending row and the producer gates.
func startWithJobManager(t *testing.T) (s *Scheduler, jm *jobspkg.Manager, store *db.Store, m *fakeMetrics, id int64, deploy func(string) *db.Deployment) {
	t.Helper()
	store = dbtest.New(t)
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: "x", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.GetUserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "demo", OwnerID: owner.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	deploy = func(v string) *db.Deployment {
		d, err := store.BeginDeployment(app.ID, v, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordDeploymentScheduleSnapshot(d.ID, app.ID); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if err := store.PromoteDeployment(deploy("v1").ID); err != nil {
		t.Fatal(err)
	}
	// The tests count the runs of the boundaries they dispatch themselves, so the
	// clock must not add one of its own.
	id, err = store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "@every 168h", CommandJSON: `["/bin/sh","-c","true"]`,
		Enabled: true, TimeoutSeconds: 30, OverlapPolicy: "queue", MissedPolicy: "skip", DeployTrigger: "never", OnSuccess: "none", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	jm, err = jobspkg.NewManager(process.NewManager(dir, process.NewNativeRuntime()), nil, process.DefaultTier, store, nil, dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	s = New(jm, store, time.UTC)
	m = &fakeMetrics{}
	s.SetMetrics(m)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, jm, store, m, id, deploy
}

func TestScheduler_BoundariesWhileADeploymentHoldsTheScheduleRunOnce(t *testing.T) {
	s, jm, store, m, id, deploy := startWithJobManager(t)
	t.Cleanup(s.Stop)
	v2 := deploy("v2")
	release := jm.AcquireProducerGates([]int64{id})
	target := dispatchTarget{scheduleID: id, name: "refresh", slug: "demo"}
	var boundaries sync.WaitGroup
	for range 4 { // each on its own goroutine, as the cron loop does
		boundaries.Go(func() { s.dispatch(target, TriggerSchedule) })
	}
	boundaries.Wait()
	s.retryNow(t)
	if err := store.PromoteDeployment(v2.ID); err != nil {
		t.Fatal(err)
	}
	release()
	var runs []*db.ScheduleRun
	eventually(t, "the run after the deployment ends", func() bool {
		var err error
		if runs, err = store.ListScheduleRuns(id, 50, 0); err != nil {
			t.Fatal(err)
		}
		return len(runs) > 0 && runs[0].Status == "succeeded" && s.waiting() == 0
	})
	if len(runs) != 1 || runs[0].AppVersion != "v2" {
		t.Errorf("%d runs follow the deployment, the first with bundle %q; want one with v2", len(runs), runs[0].AppVersion)
	}
	if _, failures := m.snapshot(); len(failures) != 3 {
		t.Errorf("dispatch failures = %v, want the three boundaries without a run", failures)
	}
}

// A deferred dispatch is retried every second, so it reaches the producer gate
// that a deployment holds until it is finished, and Stop waits for it.
func TestScheduler_StopDoesNotWaitForADeployment(t *testing.T) {
	s, jm, _, _, id, deploy := startWithJobManager(t)
	deploy("v2") // pending: the boundary falls just before the gates are taken
	s.dispatch(dispatchTarget{scheduleID: id, name: "refresh", slug: "demo"}, TriggerSchedule)
	release := jm.AcquireProducerGates([]int64{id})
	time.Sleep(1500 * time.Millisecond) // one retry tick
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("Stop still waits after 5s, for as long as the deployment runs")
	}
	release()
	<-stopped
}
