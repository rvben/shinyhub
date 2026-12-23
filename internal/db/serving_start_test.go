package db_test

import (
	"errors"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

// The serving deployment may start consumers during a refresh only when they
// load exactly what one started before the refresh would have loaded.
func TestServingStartDuringRefresh(t *testing.T) {
	exec := func(t *testing.T, f onFailureFixture, query string, args ...any) {
		t.Helper()
		if _, err := f.store.DB().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(t *testing.T, f onFailureFixture) { f.finish(t, f.run(t, "schedule"), "succeeded") }
	for _, tc := range []struct {
		name, policy string
		// arrange leaves a run running and returns it.
		arrange func(t *testing.T, f onFailureFixture) int64
		// runAllows is the run's own answer; appBlocked also counts everything
		// else that is wrong with the app.
		runAllows, appBlocked, refreshBlocks bool
	}{
		{"keep_serving after a publication", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			return f.run(t, "schedule")
		}, true, false, false},
		{"keep_serving after a failed refresh", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			f.finish(t, f.run(t, "schedule"), "failed")
			return f.run(t, "manual")
		}, true, false, false},
		{"catch-up run at startup", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			return f.run(t, "missed")
		}, true, false, false},
		{"quarantine policy", schedulespec.OnFailureQuarantine, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			return f.run(t, "schedule")
		}, false, true, true},
		{"first publication", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			return f.run(t, "schedule")
		}, false, true, true},
		{"started by a deployment", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			id := f.run(t, "schedule")
			exec(t, f, `UPDATE schedule_runs SET trigger = 'deploy' WHERE id = ?`, id)
			return id
		}, false, true, true},
		{"run of another deployment", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			id := f.run(t, "schedule")
			promoteConvergenceDeployment(t, f.store, f.appID, "v2", "sha256:v2")
			return id
		}, false, true, true},
		{"run without a deployment", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			id := f.run(t, "schedule")
			exec(t, f, `UPDATE schedule_runs SET deployment_id = NULL WHERE id = ?`, id)
			return id
		}, false, true, true},
		{"app without an active deployment", schedulespec.OnFailureKeepServing, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			id := f.run(t, "schedule")
			exec(t, f, `UPDATE apps SET active_deployment_id = NULL WHERE id = ?`, f.appID)
			return id
		}, false, true, true},
		{"policy edited after the run started", schedulespec.OnFailureQuarantine, func(t *testing.T, f onFailureFixture) int64 {
			publish(t, f)
			id := f.run(t, "schedule")
			policy := schedulespec.OnFailureKeepServing
			if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{OnFailure: &policy}); err != nil {
				t.Fatal(err)
			}
			return id
		}, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOnFailureFixture(t, "serving-start", tc.policy)
			id := tc.arrange(t, f)
			if got, err := f.store.ScheduleRunAllowsStarts(id); err != nil || got != tc.runAllows {
				t.Errorf("ScheduleRunAllowsStarts = %v, %v; want %v", got, err, tc.runAllows)
			}
			if got, err := f.store.ServingStartQuarantined(f.appID); err != nil || got != tc.appBlocked {
				t.Errorf("ServingStartQuarantined = %v, %v; want %v", got, err, tc.appBlocked)
			}
			if got, err := f.store.DataRefreshBlocksStart(f.slug); err != nil || got != tc.refreshBlocks {
				t.Errorf("DataRefreshBlocksStart = %v, %v; want %v", got, err, tc.refreshBlocks)
			}
			// Deploys, restarts and setting changes wait for every refresh.
			if got, err := f.store.AppCompatibilityQuarantined(f.appID); err != nil || !got {
				t.Errorf("AppCompatibilityQuarantined = %v, %v; want true", got, err)
			}
			availability, err := f.store.GetAppAvailability(t.Context(), f.slug)
			if err != nil {
				t.Fatal(err)
			}
			if availability.ActivationBlocked != tc.appBlocked {
				t.Errorf("ActivationBlocked = %v, want %v", availability.ActivationBlocked, tc.appBlocked)
			}
		})
	}
}

// One refresh that lets the app start does not excuse another that does not.
func TestServingStartBlockedByAnyOtherRun(t *testing.T) {
	f := newOnFailureFixture(t, "serving-start-two", schedulespec.OnFailureKeepServing)
	f.finish(t, f.run(t, "schedule"), "succeeded")
	f.run(t, "schedule")
	blocking := f.run(t, "schedule")
	if _, err := f.store.DB().Exec(`UPDATE schedule_runs SET on_failure = 'quarantine' WHERE id = ?`, blocking); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ServingStartQuarantined(f.appID); err != nil || !got {
		t.Fatalf("ServingStartQuarantined = %v, %v; want true", got, err)
	}
}

// Settings that a pending deployment has not confirmed belong to that candidate,
// so the serving deployment must not start with them, refresh or not.
func TestServingStartBlockedByPendingSettings(t *testing.T) {
	f := newOnFailureFixture(t, "serving-start-settings", schedulespec.OnFailureKeepServing)
	f.finish(t, f.run(t, "schedule"), "succeeded")
	f.run(t, "schedule")
	if got, err := f.store.ServingStartQuarantined(f.appID); err != nil || got {
		t.Fatalf("before the deployment: ServingStartQuarantined = %v, %v; want false", got, err)
	}
	dep, err := f.store.BeginDeployment(f.appID, "v2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ApplyAppManifestSettings(db.ApplyAppManifestSettingsParams{
		AppID: f.appID, Slug: f.slug, PendingDeploymentID: dep.ID, SetMaxSessionsPerReplica: true, MaxSessionsPerReplica: 5,
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ServingStartQuarantined(f.appID); err != nil || !got {
		t.Fatalf("settings pending: ServingStartQuarantined = %v, %v; want true", got, err)
	}
}

func TestServingStartUnknownSubjectsAreErrors(t *testing.T) {
	store := newScheduleStore(t)
	if _, err := store.ServingStartQuarantined(404); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("ServingStartQuarantined(unknown) = %v, want ErrNotFound", err)
	}
	if _, err := store.ScheduleRunAllowsStarts(404); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("ScheduleRunAllowsStarts(unknown) = %v, want ErrNotFound", err)
	}
}
