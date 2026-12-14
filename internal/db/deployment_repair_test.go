package db_test

import (
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

func TestPendingSettingsExceptionIsLimitedToCandidate(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "owner", "developer")
	app := mustCreateApp(t, store, "settings", owner.ID)
	prior := promoteConvergenceDeployment(t, store, app.ID, "prior", "sha256:prior")
	dep, err := store.BeginDeployment(app.ID, "candidate", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyAppManifestSettings(db.ApplyAppManifestSettingsParams{
		AppID: app.ID, Slug: app.Slug, PendingDeploymentID: dep.ID, SetMaxSessionsPerReplica: true, MaxSessionsPerReplica: 5,
	}); err != nil {
		t.Fatal(err)
	}
	check := func(id int64, want bool) {
		t.Helper()
		if blocked, err := store.CandidateBootQuarantined(app.ID, id); err != nil || blocked != want {
			t.Fatalf("deployment %d blocked=%t want=%t err=%v", id, blocked, want, err)
		}
	}
	check(prior.ID, true)
	check(dep.ID, false)
	if err := store.MarkDeploymentProducerBarrierEntered(dep.ID); err != nil {
		t.Fatal(err)
	}
	check(dep.ID, true)
}

func TestDeploymentRepairBatchMatchesAdmission(t *testing.T) {
	for _, scenario := range []string{"healthy", "failed-without-barrier", "failed-barrier", "pending-barrier", "legacy", "later-success"} {
		t.Run(scenario, func(t *testing.T) {
			store := mustOpenDB(t)
			owner := mustCreateUser(t, store, "owner", "developer")
			app := mustCreateApp(t, store, "repair", owner.ID)
			promoteConvergenceDeployment(t, store, app.ID, "good", "sha256:good")
			if scenario != "healthy" {
				dep, err := store.BeginDeployment(app.ID, "attempt", t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if scenario != "failed-without-barrier" && scenario != "legacy" {
					if err := store.MarkDeploymentProducerBarrierEntered(dep.ID); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "legacy" {
					if _, err := store.DB().Exec(`UPDATE deployments SET prior_schedule_snapshot_recorded = 0 WHERE id = ?`, dep.ID); err != nil {
						t.Fatal(err)
					}
				}
				if scenario != "pending-barrier" {
					if err := store.FailDeployment(dep.ID); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "later-success" {
					promoteConvergenceDeployment(t, store, app.ID, "repaired", "sha256:good")
				}
			}
			// Equal timestamps must still respect the deployment-ID fence.
			if _, err := store.DB().Exec(`UPDATE deployments SET created_at = '2026-10-08 08:00:00' WHERE app_id = ?`, app.ID); err != nil {
				t.Fatal(err)
			}
			batch, err := store.DeploymentRepairRequiredForApps([]int64{app.ID})
			if err != nil {
				t.Fatal(err)
			}
			scalar, err := store.AppDeploymentCompatibilityQuarantined(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := scenario == "failed-barrier" || scenario == "pending-barrier" || scenario == "legacy"
			if batch[app.ID] != want || scalar != want {
				t.Fatalf("batch=%v scalar=%v want=%v", batch, scalar, want)
			}
			stored, err := store.GetAppBySlug(app.Slug)
			if err != nil || stored.DeploymentRepairRequired != nil {
				t.Fatalf("hot-path read computed API-only repair state: app=%+v err=%v", stored, err)
			}
		})
	}
}

func TestDeploymentRepairBatchExcludesPhysicalWriters(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "writer-only")
	dep := promoteConvergenceDeployment(t, store, appID, "good", "sha256:good")
	id := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	runID := insertProducerRun(t, store, id, dep, `["producer"]`)
	for _, state := range []string{"running", "failed"} {
		if state == "failed" {
			finishProducerRun(t, store, runID, "failed")
		}
		if err := store.EnforceCompatibilityQuarantines(); err != nil {
			t.Fatal(err)
		}
		batch, err := store.DeploymentRepairRequiredForApps([]int64{appID})
		if err != nil || batch[appID] {
			t.Fatalf("writer %s creates deployment repair: %v, %v", state, batch, err)
		}
		quarantined, err := store.AppCompatibilityQuarantined(appID)
		if err != nil || !quarantined {
			t.Fatalf("writer %s lost aggregate fence: %v, %v", state, quarantined, err)
		}
	}
	if empty, err := store.DeploymentRepairRequiredForApps(nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty batch=%v err=%v", empty, err)
	}
}

func TestProducerCompatibilityBatchNamesIndependentBlockers(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "compatibility")
	dep := promoteConvergenceDeployment(t, store, appID, "good", "sha256:good")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	runID := insertProducerRun(t, store, scheduleID, dep, `["producer"]`)
	for _, failed := range []bool{false, true} {
		if failed {
			finishProducerRun(t, store, runID, "failed")
		}
		states, err := store.ProducerCompatibilityForApps([]int64{appID, 999999})
		if err != nil {
			t.Fatal(err)
		}
		state := states[appID]
		if failed && (len(state.RepairProducers) != 1 || len(state.RunningProducers) != 0) {
			t.Fatalf("failed state=%+v", state)
		}
		if !failed && (len(state.RunningProducers) != 1 || len(state.RepairProducers) != 0) {
			t.Fatalf("running state=%+v", state)
		}
		schedule, err := store.GetSchedule(scheduleID)
		if err != nil {
			t.Fatal(err)
		}
		names := state.RunningProducers
		if failed {
			names = state.RepairProducers
		}
		if names[0] != schedule.Name {
			t.Fatalf("names=%v", names)
		}
		other := states[999999]
		if len(other.RepairProducers)+len(other.RunningProducers) != 0 {
			t.Fatal("state leaked across apps")
		}
	}
}

func TestDeploymentRepairBlockerTracksOriginalUntilSuccess(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "owner", "developer")
	app := mustCreateApp(t, store, "cause", owner.ID)
	promoteConvergenceDeployment(t, store, app.ID, "good", "sha256:good")
	if blocker, err := store.AppDeploymentRepairBlocker(app.ID); err != nil || blocker != nil {
		t.Fatalf("healthy blocker=%+v err=%v", blocker, err)
	}
	first, err := store.BeginDeployment(app.ID, "original", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeploymentProducerBarrierEntered(first.ID); err != nil {
		t.Fatal(err)
	}
	if blocker, err := store.AppDeploymentRepairBlocker(app.ID); err != nil || blocker == nil || blocker.ID != first.ID || blocker.Status != "pending" {
		t.Fatalf("pending blocker=%+v err=%v", blocker, err)
	}
	if err := store.FailDeploymentWithReason(first.ID, "candidate wrote data"); err != nil {
		t.Fatal(err)
	}
	later, err := store.BeginDeployment(app.ID, "refusal", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeploymentProducerBarrierEntered(later.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.FailDeploymentWithReason(later.ID, "refused before mutation"); err != nil {
		t.Fatal(err)
	}
	blocker, err := store.AppDeploymentRepairBlocker(app.ID)
	if err != nil || blocker == nil || blocker.ID != first.ID || blocker.FailureReason != "candidate wrote data" || blocker.CreatedAt.IsZero() {
		t.Fatalf("causal blocker=%+v err=%v", blocker, err)
	}
	promoteConvergenceDeployment(t, store, app.ID, "repaired", "sha256:good")
	if blocker, err := store.AppDeploymentRepairBlocker(app.ID); err != nil || blocker != nil {
		t.Fatalf("repaired blocker=%+v err=%v", blocker, err)
	}
}

func TestCompatibilitySnapshotKeepsCausesTogether(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "snapshot-owner", "developer")
	app := mustCreateApp(t, store, "snapshot", owner.ID)
	dep := promoteConvergenceDeployment(t, store, app.ID, "v1", "sha256:v1")
	schedule := createConvergenceSchedule(t, store, app.ID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	run := insertProducerRun(t, store, schedule, dep, `["producer"]`)
	check := func(running, repair, deployment bool) {
		t.Helper()
		state, err := store.AppCompatibilityState(app.ID)
		if err != nil {
			t.Fatal(err)
		}
		if (len(state.RunningProducers) > 0) != running || (len(state.RepairProducers) > 0) != repair || (state.DeploymentRepair != nil) != deployment || state.Quarantined() != (running || repair || deployment) {
			t.Fatalf("snapshot=%+v", state)
		}
		if deployment && (state.DeploymentRepair.Version != "broken" || state.DeploymentRepair.CreatedAt.IsZero()) {
			t.Fatalf("deployment=%+v", state.DeploymentRepair)
		}
	}
	check(true, false, false)
	finishProducerRun(t, store, run, "failed")
	check(false, true, false)
	repair := insertProducerRun(t, store, schedule, dep, `["producer"]`)
	check(true, true, false)
	finishProducerRun(t, store, repair, "succeeded")
	check(false, false, false)
	broken, err := store.BeginDeployment(app.ID, "broken", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDeploymentProducerBarrierEntered(broken.ID); err != nil {
		t.Fatal(err)
	}
	check(false, false, true)
}
