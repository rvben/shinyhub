package db_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
)

// avoidable reads, from each query that reports it, whether keep_serving
// would have kept the fixture's required repair from quarantining the app.
func (f onFailureFixture) avoidable(t *testing.T) (snapshot, list []string, freshness *bool) {
	t.Helper()
	state, err := f.store.AppCompatibilityState(f.appID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(state.RepairProducers, []string{"producer"}) {
		t.Fatalf("repair producers = %v, want [producer]", state.RepairProducers)
	}
	byApp, err := f.store.ProducerCompatibilityForApps([]int64{f.appID})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.ScheduleFreshnessByApp(f.appID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].ProducerRepairRequired {
		t.Fatalf("freshness rows = %+v, want one requiring repair", rows)
	}
	return state.AvoidableRepairProducers, byApp[f.appID].AvoidableRepairProducers, rows[0].ProducerRepairAvoidable
}

func (f onFailureFixture) wantAvoidable(t *testing.T, want bool) {
	t.Helper()
	names := []string{}
	if want {
		names = []string{"producer"}
	}
	snapshot, list, freshness := f.avoidable(t)
	if freshness == nil {
		t.Fatalf("avoidable: freshness is unknown, want a known %v", want)
	}
	if !reflect.DeepEqual(snapshot, names) || !reflect.DeepEqual(list, names) || *freshness != want {
		t.Errorf("avoidable: snapshot=%v list=%v freshness=%v, want %v", snapshot, list, *freshness, want)
	}
}

// wantUnknown asserts the cause is reported as unknown: no surface names the
// schedule, and the per-schedule answer is absent rather than false.
func (f onFailureFixture) wantUnknown(t *testing.T) {
	t.Helper()
	snapshot, list, freshness := f.avoidable(t)
	if len(snapshot) != 0 || len(list) != 0 || freshness != nil {
		t.Errorf("avoidable: snapshot=%v list=%v freshness=%v, want none and an unknown answer", snapshot, list, freshness)
	}
}

func TestProducerRepairAvoidable_CronOrManualRunUnderQuarantine(t *testing.T) {
	for _, trigger := range []string{"cron", "manual"} {
		t.Run(trigger, func(t *testing.T) {
			f := newOnFailureFixture(t, "avoidable-"+trigger, db.ScheduleOnFailureQuarantine)
			f.finish(t, f.run(t, trigger), "failed")
			f.wantAvoidable(t, true)
		})
	}
}

// A run that proves a deployment quarantines under either policy, so
// keep_serving would not have helped.
func TestProducerRepairAvoidable_NotForDeployRuns(t *testing.T) {
	for _, policy := range []string{db.ScheduleOnFailureQuarantine, db.ScheduleOnFailureKeepServing} {
		t.Run(policy, func(t *testing.T) {
			f := newOnFailureFixture(t, "deploy-"+policy, policy)
			f.finish(t, f.run(t, "deploy"), "failed")
			f.wantAvoidable(t, false)
		})
	}
}

// Once the schedule declares keep_serving there is nothing left to suggest,
// even though the earlier quarantine still needs its repair.
func TestProducerRepairAvoidable_NotOnceKeepServingIsDeclared(t *testing.T) {
	f := newOnFailureFixture(t, "declared", db.ScheduleOnFailureQuarantine)
	f.finish(t, f.run(t, "manual"), "failed")
	if _, err := f.store.DB().Exec(`UPDATE app_schedules SET on_failure = 'keep_serving' WHERE id = ?`, f.schedule); err != nil {
		t.Fatal(err)
	}
	f.wantAvoidable(t, false)
}

// The uncertainty outlives run history, and so does its recorded cause.
func TestProducerRepairAvoidable_SurvivesRunPruning(t *testing.T) {
	f := newOnFailureFixture(t, "pruned", db.ScheduleOnFailureQuarantine)
	runID := f.run(t, "manual")
	f.finish(t, runID, "failed")
	if _, err := f.store.DB().Exec(`DELETE FROM schedule_runs WHERE id = ?`, runID); err != nil {
		t.Fatal(err)
	}
	f.wantAvoidable(t, true)
}

// A failed manual retry replaces the recorded run of a quarantine that a
// deployment run started. keep_serving leaves the deployment run's uncertainty
// in place, so it would not have kept the app serving and must not be named.
func TestProducerRepairAvoidable_NotAfterAFailedRetryOfADeployRun(t *testing.T) {
	f := newOnFailureFixture(t, "retry", db.ScheduleOnFailureQuarantine)
	f.finish(t, f.run(t, "deploy"), "failed")
	f.finish(t, f.run(t, "manual"), "failed")
	f.wantAvoidable(t, false)
}

// A success clears the uncertainty and with it the earlier cause, so a later
// cron failure is judged on its own.
func TestProducerRepairAvoidable_AgainAfterASuccessClearsADeployFailure(t *testing.T) {
	f := newOnFailureFixture(t, "cleared", db.ScheduleOnFailureQuarantine)
	f.finish(t, f.run(t, "deploy"), "failed")
	f.finish(t, f.run(t, "manual"), "succeeded")
	f.finish(t, f.run(t, "cron"), "failed")
	f.wantAvoidable(t, true)
}

// An uncertainty recorded before the cause was tracked reads as unknown, not
// as a known "would not have helped", and a later failed retry cannot settle
// a cause nobody recorded.
func TestProducerRepairAvoidable_UnknownForARowWithoutARecordedCause(t *testing.T) {
	f := newOnFailureFixture(t, "legacy", db.ScheduleOnFailureQuarantine)
	f.finish(t, f.run(t, "manual"), "failed")
	if _, err := f.store.DB().Exec(`UPDATE schedule_data_uncertainty SET avoidable = NULL WHERE schedule_id = ?`, f.schedule); err != nil {
		t.Fatal(err)
	}
	f.wantUnknown(t)
	f.finish(t, f.run(t, "manual"), "failed")
	f.wantUnknown(t)
}

// A deployment run settles the cause whatever came before it, an unknown one
// included: it quarantines under either policy.
func TestProducerRepairAvoidable_ADeployRunSettlesAnyEarlierCause(t *testing.T) {
	for _, earlier := range []string{"1", "NULL"} {
		t.Run(earlier, func(t *testing.T) {
			f := newOnFailureFixture(t, "mixed-"+strings.ToLower(earlier), db.ScheduleOnFailureQuarantine)
			f.finish(t, f.run(t, "manual"), "failed")
			if _, err := f.store.DB().Exec(`UPDATE schedule_data_uncertainty SET avoidable = `+earlier+` WHERE schedule_id = ?`, f.schedule); err != nil {
				t.Fatal(err)
			}
			f.finish(t, f.run(t, "deploy"), "failed")
			f.wantAvoidable(t, false)
		})
	}
}

// keep_serving is rejected on a schedule that publishes nothing, so it is not
// suggested once the schedule stops publishing, though the earlier write
// still needs its repair.
func TestProducerRepairAvoidable_NotOnceTheScheduleStopsPublishing(t *testing.T) {
	f := newOnFailureFixture(t, "unpublished", db.ScheduleOnFailureQuarantine)
	f.finish(t, f.run(t, "manual"), "failed")
	f.wantAvoidable(t, true)
	if _, err := f.store.DB().Exec(`UPDATE app_schedules SET deploy_trigger = 'never', on_success = 'none' WHERE id = ?`, f.schedule); err != nil {
		t.Fatal(err)
	}
	f.wantAvoidable(t, false)
}
