package db_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

// onFailureFixture is a running app with one data-publishing schedule that
// carries the given on_failure policy.
type onFailureFixture struct {
	store    *db.Store
	slug     string
	appID    int64
	schedule int64
	dep      *db.Deployment
}

func newOnFailureFixture(t *testing.T, slug, policy string) onFailureFixture {
	t.Helper()
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, slug)
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	schedule, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "producer", CronExpr: "0 5 * * *", CommandJSON: `["producer"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: schedulespec.DeployTriggerBundleChange, OnSuccess: "none", RollFallback: "defer",
		OnFailure: policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	return onFailureFixture{store: store, slug: slug, appID: appID, schedule: schedule, dep: dep}
}

// run admits a producer run the way the job manager does: the run carries the
// schedule's current policy and the trigger decides whether it applies.
func (f onFailureFixture) run(t *testing.T, trigger string) int64 {
	t.Helper()
	sched, err := f.store.GetSchedule(f.schedule)
	if err != nil {
		t.Fatal(err)
	}
	canonical, fingerprint, err := schedulespec.ProducerIdentity(sched.CommandJSON)
	if err != nil {
		t.Fatal(err)
	}
	deploymentID := f.dep.ID
	runID, err := f.store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: f.schedule, Status: "running", Trigger: trigger, StartedAt: time.Now().UTC(),
		OnSuccess: sched.OnSuccess, RollFallback: sched.RollFallback, OnFailure: sched.OnFailure,
		DeploymentID: &deploymentID, AppVersion: f.dep.Version, ContentDigest: f.dep.ContentDigest,
		ProducerFingerprint: fingerprint, ProducerCommandJSON: canonical, PublishesData: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return runID
}

func (f onFailureFixture) finish(t *testing.T, runID int64, status string) *db.ScheduleRunCompletion {
	t.Helper()
	var exitCode *int
	if status == "succeeded" {
		zero := 0
		exitCode = &zero
	}
	completion, err := f.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
		RunID: runID, Status: status, ExitCode: exitCode, FinishedAt: time.Now().UTC(),
		DataWriteAttempted: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return completion
}

func (f onFailureFixture) appStatus(t *testing.T) string {
	t.Helper()
	app, err := f.store.GetAppByID(f.appID)
	if err != nil {
		t.Fatal(err)
	}
	return app.Status
}

func (f onFailureFixture) uncertainRun(t *testing.T) int64 {
	t.Helper()
	rows, err := f.store.DB().Query(`SELECT schedule_run_id FROM schedule_data_uncertainty WHERE schedule_id = ?`, f.schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var runID int64
	for rows.Next() {
		if err := rows.Scan(&runID); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return runID
}

func (f onFailureFixture) statusChanges(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.store.DB().QueryRow(`SELECT COUNT(*) FROM audit_events WHERE action = 'app_status_changed'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOnFailure_KeepServingLeavesAppServing(t *testing.T) {
	for _, status := range []string{"failed", "timed_out", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			f := newOnFailureFixture(t, "keep-"+status, db.ScheduleOnFailureKeepServing)
			runID := f.run(t, "cron")
			completion := f.finish(t, runID, status)

			if completion.UnsafeWrite {
				t.Error("keep_serving run reported an unsafe write, which stops the app's consumers")
			}
			if got := f.appStatus(t); got != "running" {
				t.Errorf("app status = %q, want running", got)
			}
			if got := f.uncertainRun(t); got != 0 {
				t.Errorf("uncertainty recorded for run %d, want none", got)
			}
			if got := f.statusChanges(t); got != 0 {
				t.Errorf("app_status_changed events = %d, want 0", got)
			}
			blocked, err := f.store.AppCompatibilityQuarantined(f.appID)
			if err != nil {
				t.Fatal(err)
			}
			if blocked {
				t.Error("app is compatibility-quarantined after a keep_serving failure")
			}
			run, err := f.store.GetScheduleRun(runID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != status || run.OnFailure != db.ScheduleOnFailureKeepServing {
				t.Errorf("run status=%q on_failure=%q", run.Status, run.OnFailure)
			}
		})
	}
}

// The default policy is the control for the test above: the same run, under
// quarantine, must still stop the app.
func TestOnFailure_QuarantineIsTheDefault(t *testing.T) {
	for _, policy := range []string{"", db.ScheduleOnFailureQuarantine} {
		t.Run("policy="+policy, func(t *testing.T) {
			f := newOnFailureFixture(t, "quarantine-default", policy)
			sched, err := f.store.GetSchedule(f.schedule)
			if err != nil {
				t.Fatal(err)
			}
			if sched.OnFailure != db.ScheduleOnFailureQuarantine {
				t.Fatalf("stored on_failure = %q, want quarantine", sched.OnFailure)
			}
			runID := f.run(t, "cron")
			completion := f.finish(t, runID, "failed")
			if !completion.UnsafeWrite {
				t.Error("quarantine run did not report an unsafe write")
			}
			if got := f.appStatus(t); got != "failed" {
				t.Errorf("app status = %q, want failed", got)
			}
			if got := f.uncertainRun(t); got != runID {
				t.Errorf("uncertainty run = %d, want %d", got, runID)
			}
		})
	}
}

// A run that proves a deployment publishes the data the new code needs, so an
// earlier publication cannot stand in for it whatever the schedule says.
func TestOnFailure_DeployRunsAlwaysQuarantine(t *testing.T) {
	f := newOnFailureFixture(t, "deploy-run", db.ScheduleOnFailureKeepServing)
	runID := f.run(t, "deploy")
	run, err := f.store.GetScheduleRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.OnFailure != db.ScheduleOnFailureQuarantine {
		t.Fatalf("deploy run admitted with on_failure = %q, want quarantine", run.OnFailure)
	}
	completion := f.finish(t, runID, "failed")
	if !completion.UnsafeWrite || f.appStatus(t) != "failed" || f.uncertainRun(t) != runID {
		t.Errorf("deploy run failure: unsafe=%v status=%q uncertain=%d",
			completion.UnsafeWrite, f.appStatus(t), f.uncertainRun(t))
	}
}

// keep_serving says a failed run changed nothing. It therefore cannot repair
// an earlier uncertain write either: only a success clears that.
func TestOnFailure_KeepServingFailureDoesNotClearEarlierUncertainty(t *testing.T) {
	f := newOnFailureFixture(t, "keep-uncertain", db.ScheduleOnFailureKeepServing)
	unsafe := f.run(t, "deploy")
	f.finish(t, unsafe, "failed")
	if f.appStatus(t) != "failed" || f.uncertainRun(t) != unsafe {
		t.Fatalf("setup: status=%q uncertain=%d", f.appStatus(t), f.uncertainRun(t))
	}

	retry := f.run(t, "manual")
	f.finish(t, retry, "failed")
	if got := f.uncertainRun(t); got != unsafe {
		t.Errorf("uncertainty run = %d after a keep_serving failure, want the original %d", got, unsafe)
	}
	if got := f.appStatus(t); got != "failed" {
		t.Errorf("app status = %q, want failed", got)
	}

	repair := f.run(t, "manual")
	f.finish(t, repair, "succeeded")
	if got := f.uncertainRun(t); got != 0 {
		t.Errorf("uncertainty run = %d after a success, want none", got)
	}
	if got := f.appStatus(t); got != "running" {
		t.Errorf("app status = %q after repair, want running", got)
	}
}

// The policy travels with the run, so a schedule edited while its run is in
// flight does not change what that run's failure means.
func TestOnFailure_RunKeepsThePolicyItWasAdmittedWith(t *testing.T) {
	f := newOnFailureFixture(t, "keep-snapshot", db.ScheduleOnFailureKeepServing)
	runID := f.run(t, "cron")
	strict := db.ScheduleOnFailureQuarantine
	if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{OnFailure: &strict}); err != nil {
		t.Fatal(err)
	}
	f.finish(t, runID, "failed")
	if got := f.appStatus(t); got != "running" {
		t.Errorf("app status = %q, want running", got)
	}
}

func TestOnFailure_RestartInterruptedRun(t *testing.T) {
	for _, tc := range []struct {
		policy     string
		wantStatus string
		uncertain  bool
	}{
		{db.ScheduleOnFailureKeepServing, "running", false},
		{db.ScheduleOnFailureQuarantine, "failed", true},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			f := newOnFailureFixture(t, "restart-"+tc.policy, tc.policy)
			runID := f.run(t, "cron")
			transitions, err := f.store.MarkRunningSchedulesInterrupted()
			if err != nil {
				t.Fatal(err)
			}
			if len(transitions) != 1 || transitions[0].RunID != runID || transitions[0].Status != "interrupted" {
				t.Fatalf("transitions = %+v", transitions)
			}
			if err := f.store.EnforceCompatibilityQuarantines(); err != nil {
				t.Fatal(err)
			}
			if got := f.uncertainRun(t) != 0; got != tc.uncertain {
				t.Errorf("uncertainty recorded = %v, want %v", got, tc.uncertain)
			}
			if got := f.appStatus(t); got != tc.wantStatus {
				t.Errorf("app status = %q, want %q", got, tc.wantStatus)
			}
		})
	}
}

// Every path that copies a schedule declaration must carry the policy, or a
// rollback or redeploy silently returns the schedule to quarantine.
func TestOnFailure_SurvivesEveryDeclarationCopy(t *testing.T) {
	f := newOnFailureFixture(t, "copies", db.ScheduleOnFailureKeepServing)
	policyOf := func(t *testing.T) string {
		t.Helper()
		sched, err := f.store.GetScheduleByName(f.appID, "producer")
		if err != nil {
			t.Fatal(err)
		}
		return sched.OnFailure
	}
	setLive := func(t *testing.T, policy string) {
		t.Helper()
		if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{OnFailure: &policy}); err != nil {
			t.Fatal(err)
		}
		if got := policyOf(t); got != policy {
			t.Fatalf("live on_failure = %q, want %q", got, policy)
		}
	}

	t.Run("list", func(t *testing.T) {
		for name, list := range map[string]func() ([]*db.Schedule, error){
			"by app":  func() ([]*db.Schedule, error) { return f.store.ListSchedulesByApp(f.appID) },
			"enabled": f.store.ListEnabledSchedules,
		} {
			schedules, err := list()
			if err != nil {
				t.Fatal(err)
			}
			if len(schedules) != 1 || schedules[0].OnFailure != db.ScheduleOnFailureKeepServing {
				t.Errorf("%s: %+v", name, schedules)
			}
		}
	})

	t.Run("upsert by name", func(t *testing.T) {
		params := db.UpsertScheduleByNameParams{
			AppID: f.appID, Name: "producer", CronExpr: "0 5 * * *", CommandJSON: `["producer"]`,
			Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
			DeployTrigger: schedulespec.DeployTriggerBundleChange, OnSuccess: "none", RollFallback: "defer",
			OnFailure: db.ScheduleOnFailureQuarantine,
		}
		if _, err := f.store.UpsertSchedulesByName([]db.UpsertScheduleByNameParams{params}); err != nil {
			t.Fatal(err)
		}
		if got := policyOf(t); got != db.ScheduleOnFailureQuarantine {
			t.Errorf("after update: on_failure = %q, want quarantine", got)
		}
		params.Name, params.OnFailure = "second", db.ScheduleOnFailureKeepServing
		if _, err := f.store.UpsertSchedulesByName([]db.UpsertScheduleByNameParams{params}); err != nil {
			t.Fatal(err)
		}
		second, err := f.store.GetScheduleByName(f.appID, "second")
		if err != nil {
			t.Fatal(err)
		}
		if second.OnFailure != db.ScheduleOnFailureKeepServing {
			t.Errorf("after insert: on_failure = %q, want keep_serving", second.OnFailure)
		}
		setLive(t, db.ScheduleOnFailureKeepServing)
	})

	t.Run("deployment snapshots", func(t *testing.T) {
		// BeginDeployment captures the prior declarations; the candidate
		// snapshot is recorded explicitly.
		next, err := f.store.BeginDeployment(f.appID, "v2", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.RecordDeploymentScheduleSnapshot(next.ID, f.appID); err != nil {
			t.Fatal(err)
		}
		setLive(t, db.ScheduleOnFailureQuarantine)

		snapshot, err := f.store.DeploymentScheduleSnapshot(next.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot) == 0 {
			t.Fatal("empty deployment snapshot")
		}
		for _, sched := range snapshot {
			if sched.Name == "producer" && sched.OnFailure != db.ScheduleOnFailureKeepServing {
				t.Errorf("deployment snapshot on_failure = %q, want keep_serving", sched.OnFailure)
			}
		}
		if _, err := f.store.RestoreDeploymentScheduleSnapshot(next.ID, f.appID); err != nil {
			t.Fatal(err)
		}
		if got := policyOf(t); got != db.ScheduleOnFailureKeepServing {
			t.Errorf("after restoring the deployment snapshot: on_failure = %q, want keep_serving", got)
		}

		setLive(t, db.ScheduleOnFailureQuarantine)
		if _, err := f.store.RestoreDeploymentPriorScheduleSnapshot(next.ID, f.appID); err != nil {
			t.Fatal(err)
		}
		if got := policyOf(t); got != db.ScheduleOnFailureKeepServing {
			t.Errorf("after restoring the prior snapshot: on_failure = %q, want keep_serving", got)
		}
	})
}

// The availability snapshot reports a failed refresh separately from whether
// the app serves, so a monitor can tell "older data" from "down".
func TestOnFailure_AvailabilityReportsDataRefresh(t *testing.T) {
	availabilityOf := func(t *testing.T, f onFailureFixture) *db.AppAvailability {
		t.Helper()
		a, err := f.store.GetAppAvailability(context.Background(), f.slug)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	failedOf := func(t *testing.T, f onFailureFixture) []string {
		t.Helper()
		names, err := f.store.FailedDataRefreshSchedules(f.appID)
		if err != nil {
			t.Fatal(err)
		}
		return names
	}

	t.Run("keep_serving", func(t *testing.T) {
		f := newOnFailureFixture(t, "refresh-keep", db.ScheduleOnFailureKeepServing)
		if a := availabilityOf(t, f); a.DataRefresh != "" {
			t.Fatalf("no finished run: data refresh = %q, want empty", a.DataRefresh)
		}
		f.finish(t, f.run(t, "schedule"), "succeeded")
		if a := availabilityOf(t, f); a.DataRefresh != db.DataRefreshOK || a.ServingBlocked {
			t.Fatalf("after success: %+v", a)
		}
		if got := failedOf(t, f); len(got) != 0 {
			t.Errorf("after success: failed schedules = %v, want none", got)
		}
		f.finish(t, f.run(t, "schedule"), "failed")
		a := availabilityOf(t, f)
		if a.DataRefresh != db.DataRefreshFailed {
			t.Errorf("after failure: data refresh = %q, want failed", a.DataRefresh)
		}
		if got := failedOf(t, f); len(got) != 1 || got[0] != "producer" {
			t.Errorf("after failure: failed schedules = %v, want [producer]", got)
		}
		if a.ServingBlocked {
			t.Error("a keep_serving failure blocked serving")
		}
		// A run still in flight says nothing yet about the data.
		inFlight := f.run(t, "schedule")
		if a := availabilityOf(t, f); a.DataRefresh != db.DataRefreshFailed {
			t.Errorf("during the repair run: data refresh = %q, want failed", a.DataRefresh)
		}
		f.finish(t, inFlight, "succeeded")
		if a := availabilityOf(t, f); a.DataRefresh != db.DataRefreshOK {
			t.Errorf("after repair: data refresh = %q, want ok", a.DataRefresh)
		}
		if got := failedOf(t, f); len(got) != 0 {
			t.Errorf("after repair: failed schedules = %v, want none", got)
		}
	})

	t.Run("quarantine", func(t *testing.T) {
		f := newOnFailureFixture(t, "refresh-quarantine", db.ScheduleOnFailureQuarantine)
		f.finish(t, f.run(t, "schedule"), "failed")
		a := availabilityOf(t, f)
		if a.DataRefresh != db.DataRefreshFailed || !a.ServingBlocked {
			t.Fatalf("quarantined failure: %+v, want failed refresh and blocked serving", a)
		}
	})

	t.Run("schedule that no longer publishes", func(t *testing.T) {
		f := newOnFailureFixture(t, "refresh-retargeted", db.ScheduleOnFailureKeepServing)
		f.finish(t, f.run(t, "schedule"), "failed")
		never, quarantine := schedulespec.DeployTriggerNever, db.ScheduleOnFailureQuarantine
		if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{DeployTrigger: &never, OnFailure: &quarantine}); err != nil {
			t.Fatal(err)
		}
		if a := availabilityOf(t, f); a.DataRefresh != "" {
			t.Errorf("data refresh = %q after the schedule stopped publishing, want empty", a.DataRefresh)
		}
	})

	t.Run("fleet snapshot carries it", func(t *testing.T) {
		f := newOnFailureFixture(t, "refresh-fleet", db.ScheduleOnFailureKeepServing)
		f.finish(t, f.run(t, "schedule"), "failed")
		apps, err := f.store.ListAppAvailability(context.Background(), []string{f.slug}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(apps) != 1 || apps[0].DataRefresh != db.DataRefreshFailed {
			t.Fatalf("fleet snapshot = %+v, want one app with a failed refresh", apps)
		}
	})
}

// The job manager reads the schedule before it inserts the run. An edit to
// quarantine that commits in between must govern the run: a stale keep_serving
// snapshot would leave the app serving a write the operator asked to fence.
func TestOnFailure_StaleKeepServingSnapshotLosesToLiveQuarantine(t *testing.T) {
	f := newOnFailureFixture(t, "stale-snapshot", db.ScheduleOnFailureKeepServing)
	stale, err := f.store.GetSchedule(f.schedule)
	if err != nil {
		t.Fatal(err)
	}
	strict := db.ScheduleOnFailureQuarantine
	if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{OnFailure: &strict}); err != nil {
		t.Fatal(err)
	}
	canonical, fingerprint, err := schedulespec.ProducerIdentity(stale.CommandJSON)
	if err != nil {
		t.Fatal(err)
	}
	deploymentID := f.dep.ID
	runID, err := f.store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: f.schedule, Status: "running", Trigger: "cron", StartedAt: time.Now().UTC(),
		OnSuccess: stale.OnSuccess, RollFallback: stale.RollFallback, OnFailure: stale.OnFailure,
		DeploymentID: &deploymentID, AppVersion: f.dep.Version, ContentDigest: f.dep.ContentDigest,
		ProducerFingerprint: fingerprint, ProducerCommandJSON: canonical, PublishesData: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.finish(t, runID, "failed")
	if got := f.uncertainRun(t); got != runID {
		t.Errorf("uncertain run = %d, want %d: the live quarantine policy must govern", got, runID)
	}
	if got := f.appStatus(t); got != "failed" {
		t.Errorf("app status = %q, want failed", got)
	}
}

// Replacing the schedule set first disables every schedule and clears its
// deploy trigger. A schedule left out of the restored set must not keep
// keep_serving once it no longer publishes data.
func TestOnFailure_RestoreResetsPolicyOfSchedulesThatStopPublishing(t *testing.T) {
	f := newOnFailureFixture(t, "restore-reset", db.ScheduleOnFailureKeepServing)
	roller, err := f.store.CreateSchedule(db.CreateScheduleParams{
		AppID: f.appID, Name: "roller", CronExpr: "0 6 * * *", CommandJSON: `["roller"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: schedulespec.DeployTriggerNever, OnSuccess: "roll", RollFallback: "defer",
		OnFailure: db.ScheduleOnFailureKeepServing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RestoreScheduleDeclarations(f.appID, nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]string{
		f.schedule: db.ScheduleOnFailureQuarantine,  // deploy trigger cleared, on_success none
		roller:     db.ScheduleOnFailureKeepServing, // still publishes through on_success=roll
	} {
		sched, err := f.store.GetSchedule(id)
		if err != nil {
			t.Fatal(err)
		}
		if sched.OnFailure != want {
			t.Errorf("%s: on_failure = %q, want %q", sched.Name, sched.OnFailure, want)
		}
		if sched.OnFailure == db.ScheduleOnFailureKeepServing && !schedulespec.PublishesData(sched.DeployTrigger, sched.OnSuccess) {
			t.Errorf("%s keeps keep_serving without publishing data", sched.Name)
		}
	}
}

// Run history is pruned to the newest N. The data refresh state reads the
// latest finished publishing run, so pruning must never remove it: a failed
// refresh followed by many overlap skips would otherwise turn green.
func TestOnFailure_PruneKeepsTheRunBehindTheRefreshState(t *testing.T) {
	f := newOnFailureFixture(t, "prune-refresh", db.ScheduleOnFailureKeepServing)
	failed := f.run(t, "cron")
	f.finish(t, failed, "failed")
	for i := 0; i < 3; i++ {
		if _, err := f.store.InsertScheduleRun(db.InsertScheduleRunParams{
			ScheduleID: f.schedule, Status: "skipped", Trigger: "cron",
			StartedAt: time.Now().UTC().Add(time.Duration(i+1) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := f.store.PruneScheduleRuns(f.schedule, 2)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Errorf("pruned %d runs, want 1 (the oldest skip)", removed)
	}
	if _, err := f.store.GetScheduleRun(failed); err != nil {
		t.Fatalf("the failed publishing run was pruned: %v", err)
	}
	a, err := f.store.GetAppAvailability(context.Background(), f.slug)
	if err != nil {
		t.Fatal(err)
	}
	if a.DataRefresh != db.DataRefreshFailed {
		t.Errorf("data refresh = %q after pruning, want failed", a.DataRefresh)
	}
}

// "Latest" means latest to finish. A run that started later but ended first
// (cancelled while queued behind the gate) must not mask the earlier-started
// run that finished after it.
func TestOnFailure_RefreshStateFollowsFinishOrder(t *testing.T) {
	f := newOnFailureFixture(t, "finish-order", db.ScheduleOnFailureKeepServing)
	base := time.Now().UTC().Add(-time.Hour)
	insert := func(startedAt time.Time) int64 {
		t.Helper()
		deploymentID := f.dep.ID
		id, err := f.store.InsertScheduleRun(db.InsertScheduleRunParams{
			ScheduleID: f.schedule, Status: "running", Trigger: "cron", StartedAt: startedAt,
			OnSuccess: "none", RollFallback: "defer", OnFailure: db.ScheduleOnFailureKeepServing,
			DeploymentID: &deploymentID, AppVersion: f.dep.Version, ContentDigest: f.dep.ContentDigest,
			PublishesData: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	complete := func(id int64, status string, at time.Time) {
		t.Helper()
		var exitCode *int
		if status == "succeeded" {
			zero := 0
			exitCode = &zero
		}
		if _, err := f.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
			RunID: id, Status: status, ExitCode: exitCode, FinishedAt: at, DataWriteAttempted: status == "succeeded",
		}); err != nil {
			t.Fatal(err)
		}
	}
	first := insert(base)
	second := insert(base.Add(time.Minute))
	complete(second, "cancelled", base.Add(2*time.Minute))
	complete(first, "succeeded", base.Add(10*time.Minute))

	a, err := f.store.GetAppAvailability(context.Background(), f.slug)
	if err != nil {
		t.Fatal(err)
	}
	if a.DataRefresh != db.DataRefreshOK {
		t.Errorf("data refresh = %q, want ok: the success finished last", a.DataRefresh)
	}
	freshness, err := f.store.ScheduleFreshnessByApp(f.appID)
	if err != nil {
		t.Fatal(err)
	}
	if len(freshness) != 1 || freshness[0].DataRefresh != db.DataRefreshOK {
		t.Errorf("schedule freshness = %+v, want data refresh ok", freshness)
	}
}

// The per-schedule state is what the schedule tables and the dashboard render.
func TestOnFailure_ScheduleFreshnessReportsDataRefresh(t *testing.T) {
	f := newOnFailureFixture(t, "per-schedule", db.ScheduleOnFailureKeepServing)
	refreshOf := func(t *testing.T) string {
		t.Helper()
		freshness, err := f.store.ScheduleFreshnessByApp(f.appID)
		if err != nil {
			t.Fatal(err)
		}
		if len(freshness) != 1 {
			t.Fatalf("freshness rows = %d, want 1", len(freshness))
		}
		return freshness[0].DataRefresh
	}
	if got := refreshOf(t); got != "" {
		t.Fatalf("no finished run: data refresh = %q, want empty", got)
	}
	f.finish(t, f.run(t, "cron"), "succeeded")
	if got := refreshOf(t); got != db.DataRefreshOK {
		t.Errorf("after success: data refresh = %q, want ok", got)
	}
	for _, status := range []string{"failed", "timed_out", "interrupted", "cancelled"} {
		f.finish(t, f.run(t, "cron"), status)
		if got := refreshOf(t); got != db.DataRefreshFailed {
			t.Errorf("after %s: data refresh = %q, want failed", status, got)
		}
	}
	never, quarantine := schedulespec.DeployTriggerNever, db.ScheduleOnFailureQuarantine
	if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{DeployTrigger: &never, OnFailure: &quarantine}); err != nil {
		t.Fatal(err)
	}
	if got := refreshOf(t); got != "" {
		t.Errorf("schedule that no longer publishes: data refresh = %q, want empty", got)
	}
}

// A run finished by the job manager and one closed by restart recovery within
// the same second still order by the instant each ended.
func TestOnFailure_RestartInterruptionOrdersAfterSameSecondFinish(t *testing.T) {
	// The two finishes must share a wall-clock second for the order to be in
	// question, so an attempt that crossed into the next one is repeated.
	for attempt := 0; attempt < 20; attempt++ {
		f := newOnFailureFixture(t, fmt.Sprintf("same-second-%d", attempt), db.ScheduleOnFailureKeepServing)
		finished := f.run(t, "cron")
		f.run(t, "cron")
		zero := 0
		// One nanosecond into the current second: later as text than a
		// whole-second stamp of that second, earlier than any instant recovery
		// can observe.
		second := time.Now().UTC().Truncate(time.Second)
		if _, err := f.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
			RunID: finished, Status: "succeeded", ExitCode: &zero, FinishedAt: second.Add(time.Nanosecond), DataWriteAttempted: true,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.MarkRunningSchedulesInterrupted(); err != nil {
			t.Fatal(err)
		}
		if !time.Now().UTC().Truncate(time.Second).Equal(second) {
			continue
		}
		a, err := f.store.GetAppAvailability(context.Background(), f.slug)
		if err != nil {
			t.Fatal(err)
		}
		if a.DataRefresh != db.DataRefreshFailed {
			t.Errorf("data refresh = %q, want failed: the interrupted run ended last", a.DataRefresh)
		}
		return
	}
	t.Fatal("no attempt finished both runs within one second")
}

// DataRefreshBlocksStart answers one question for the wait page: is a running
// data refresh what keeps this app from starting. Another app's refresh, a
// finished one and an unknown slug are all "no", not errors.
func TestDataRefreshBlocksStart(t *testing.T) {
	f := newOnFailureFixture(t, "refresh-blocks", schedulespec.OnFailureQuarantine)
	newScheduleAppFixture(t, f.store, "refresh-bystander")
	check := func(when, slug string, want bool) {
		t.Helper()
		got, err := f.store.DataRefreshBlocksStart(slug)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if got != want {
			t.Errorf("%s: DataRefreshBlocksStart(%q) = %v, want %v", when, slug, got, want)
		}
	}
	check("before any run", f.slug, false)
	runID := f.run(t, "schedule")
	check("while the run is running", f.slug, true)
	check("while another app's run is running", "refresh-bystander", false)
	check("unknown app", "refresh-nobody", false)
	f.finish(t, runID, "succeeded")
	check("after the run", f.slug, false)
}
