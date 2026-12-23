package db_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

func promoteConvergenceDeployment(t *testing.T, store *db.Store, appID int64, version, digest string) *db.Deployment {
	t.Helper()
	dep, err := store.BeginDeployment(appID, version, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetDeploymentDigest(dep.ID, digest); err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	dep.Status = db.DeploymentSucceeded
	dep.ContentDigest = digest
	return dep
}

func createConvergenceSchedule(t *testing.T, store *db.Store, appID int64, command, policy string) int64 {
	t.Helper()
	id, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "producer", CronExpr: "0 5 * * *", CommandJSON: command,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: policy, OnSuccess: "none", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func insertProducerRun(t *testing.T, store *db.Store, scheduleID int64, dep *db.Deployment, command string) int64 {
	t.Helper()
	canonical, fingerprint, err := schedulespec.ProducerIdentity(command)
	if err != nil {
		t.Fatal(err)
	}
	deploymentID := dep.ID
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleID, Status: "running", Trigger: "deploy", StartedAt: time.Now().UTC(),
		OnSuccess: "none", RollFallback: "defer", DeploymentID: &deploymentID,
		AppVersion: dep.Version, ContentDigest: dep.ContentDigest,
		ProducerFingerprint: fingerprint, ProducerCommandJSON: canonical,
		PublishesData: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return runID
}

func finishProducerRun(t *testing.T, store *db.Store, runID int64, status string) {
	t.Helper()
	finishProducerRunAt(t, store, runID, status, time.Now().UTC())
}

func finishProducerRunAt(t *testing.T, store *db.Store, runID int64, status string, finishedAt time.Time) {
	t.Helper()
	zero := 0
	var exitCode *int
	if status == "succeeded" {
		exitCode = &zero
	}
	if _, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
		RunID: runID, Status: status, ExitCode: exitCode, FinishedAt: finishedAt,
		DataWriteAttempted: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCompatibilityQuarantine_TracksUncertainPublisherUntilNewSuccess(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "uncertain-writer")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)

	first := insertProducerRun(t, store, scheduleID, dep, `["producer"]`)
	finishProducerRun(t, store, first, "succeeded")
	if quarantined, err := store.AppCompatibilityQuarantined(appID); err != nil || quarantined {
		t.Fatalf("after successful publication quarantined=%v err=%v", quarantined, err)
	}

	uncertain := insertProducerRun(t, store, scheduleID, dep, `["producer"]`)
	if quarantined, err := store.AppCompatibilityQuarantined(appID); err != nil || !quarantined {
		t.Fatalf("while physical publisher is unaccounted quarantined=%v err=%v", quarantined, err)
	}
	finishProducerRun(t, store, uncertain, "interrupted")
	// Model a serving app. Deliberately stopped apps retain their lifecycle
	// status while the same durable quarantine continues to block starts.
	if _, err := store.DB().Exec(`UPDATE apps SET status = 'running' WHERE id = ?`, appID); err != nil {
		t.Fatal(err)
	}
	if err := store.EnforceCompatibilityQuarantines(); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppByID(appID)
	if err != nil || app.Status != "failed" {
		t.Fatalf("enforced app=%+v err=%v", app, err)
	}

	repair := insertProducerRun(t, store, scheduleID, dep, `["producer"]`)
	finishProducerRun(t, store, repair, "succeeded")
	if quarantined, err := store.AppCompatibilityQuarantined(appID); err != nil || quarantined {
		t.Fatalf("after newer repair publication quarantined=%v err=%v", quarantined, err)
	}
}

func TestCompatibilityQuarantine_UsesPhysicalCompletionNotAdmissionOrder(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "writer-physical-order")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)

	admittedFirst := insertProducerRun(t, store, scheduleID, dep, `["producer"]`)
	admittedSecond := insertProducerRun(t, store, scheduleID, dep, `["producer"]`)
	publicationTime := time.Now().UTC()
	finishProducerRunAt(t, store, admittedSecond, "succeeded", publicationTime)
	finishProducerRunAt(t, store, admittedFirst, "interrupted", publicationTime.Add(time.Second))

	if quarantined, err := store.AppCompatibilityQuarantined(appID); err != nil || !quarantined {
		t.Fatalf("later physical overwrite with lower run id quarantined=%v err=%v", quarantined, err)
	}
}

func TestScheduleUncertainty_IsPerScheduleSurvivesPruningAndBlocksDeletion(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "uncertainty-retention")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleA := createConvergenceSchedule(t, store, appID, `["producer-a"]`, schedulespec.DeployTriggerBundleChange)
	scheduleB, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "producer-b", CronExpr: "0 6 * * *", CommandJSON: `["producer-b"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: schedulespec.DeployTriggerBundleChange, OnSuccess: "none", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}

	failedA := insertProducerRun(t, store, scheduleA, dep, `["producer-a"]`)
	finishProducerRun(t, store, failedA, "failed")
	finishProducerRun(t, store, insertProducerRun(t, store, scheduleB, dep, `["producer-b"]`), "succeeded")
	if quarantined, err := store.AppCompatibilityQuarantined(appID); err != nil || !quarantined {
		t.Fatalf("producer B cleared producer A uncertainty: quarantined=%v err=%v", quarantined, err)
	}
	if deleted, err := store.DeleteScheduleIfIdle(scheduleA); err != nil || deleted {
		t.Fatalf("uncertain schedule deletion: deleted=%v err=%v", deleted, err)
	}

	ordinary, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleA, Status: "running", Trigger: "manual", StartedAt: time.Now().UTC().Add(time.Second),
		OnSuccess: "none", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
		RunID: ordinary, Status: "succeeded", ExitCode: intPtr(0), FinishedAt: time.Now().UTC().Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PruneScheduleRuns(scheduleA, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetScheduleRun(failedA); err != nil {
		t.Fatalf("uncertainty source run was pruned: %v", err)
	}
	rows, err := store.ScheduleFreshnessByApp(appID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ScheduleID == scheduleA && row.DeployTriggerSatisfied {
			t.Fatal("uncertain producer reported deploy-trigger satisfied")
		}
	}

	finishProducerRun(t, store, insertProducerRun(t, store, scheduleA, dep, `["producer-a"]`), "succeeded")
	if required, err := store.ScheduleProducerRepairRequired(scheduleA); err != nil || required {
		t.Fatalf("same-schedule success did not clear uncertainty: required=%v err=%v", required, err)
	}
}

func TestMarkRunningSchedulesInterrupted_MaterializesWriterUncertaintyAfterPriorSuccess(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "startup-interruption")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	finishProducerRun(t, store, insertProducerRun(t, store, scheduleID, dep, `["producer"]`), "succeeded")
	interruptedRun := insertProducerRun(t, store, scheduleID, dep, `["producer"]`)

	transitions, err := store.MarkRunningSchedulesInterrupted()
	if err != nil || len(transitions) != 1 {
		t.Fatalf("MarkRunningSchedulesInterrupted transitions=%+v err=%v", transitions, err)
	}
	run, err := store.GetScheduleRun(interruptedRun)
	var sequence int64
	sequenceErr := store.DB().QueryRow(`SELECT data_write_sequence FROM schedule_runs WHERE id = ?`, interruptedRun).Scan(&sequence)
	if err != nil || sequenceErr != nil || run.Status != "interrupted" || sequence == 0 {
		t.Fatalf("interrupted writer=%+v sequence=%d err=%v sequence_err=%v", run, sequence, err, sequenceErr)
	}
	if quarantined, err := store.AppCompatibilityQuarantined(appID); err != nil || !quarantined {
		t.Fatalf("inherited writer uncertainty missing: quarantined=%v err=%v", quarantined, err)
	}
}

func TestScheduleConvergence_ObsoleteWriterFinishingLastReopensCurrentObligation(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "writer-order")
	v1 := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer-v1"]`, schedulespec.DeployTriggerBundleChange)

	oldRun := insertProducerRun(t, store, scheduleID, v1, `["producer-v1"]`)
	v2 := promoteConvergenceDeployment(t, store, appID, "v2", "sha256:v2")
	newCommand := `["producer-v2"]`
	if err := store.UpdateSchedule(scheduleID, db.UpdateScheduleParams{CommandJSON: &newCommand}); err != nil {
		t.Fatal(err)
	}
	obligations, err := store.ReconcileDeployObligationsForDeployment(appID, v2.ID)
	if err != nil || len(obligations) != 1 || obligations[0].Status != "pending" {
		t.Fatalf("v2 obligation = %+v, %v", obligations, err)
	}

	newRun := insertProducerRun(t, store, scheduleID, v2, newCommand)
	finishProducerRun(t, store, newRun, "succeeded")
	current, err := store.GetDeployObligation(obligations[0].ID)
	if err != nil || current.Status != "satisfied" {
		t.Fatalf("v2 after success = %+v, %v", current, err)
	}

	finishProducerRun(t, store, oldRun, "succeeded")
	state, err := store.GetScheduleProducerState(scheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if state.ContentDigest != "sha256:v1" {
		t.Fatalf("last writer digest = %q, want obsolete v1 writer to be recorded", state.ContentDigest)
	}
	current, err = store.GetDeployObligation(obligations[0].ID)
	if err != nil || current.Status != "pending" {
		t.Fatalf("v2 obligation after obsolete writer = %+v, %v; must reopen", current, err)
	}
}

func TestScheduleConvergence_CallerClockSkewCannotInvertPhysicalCompletionOrder(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "completion-order")
	v1 := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer-v1"]`, schedulespec.DeployTriggerBundleChange)
	olderRun := insertProducerRun(t, store, scheduleID, v1, `["producer-v1"]`)

	v2 := promoteConvergenceDeployment(t, store, appID, "v2", "sha256:v2")
	newCommand := `["producer-v2"]`
	if err := store.UpdateSchedule(scheduleID, db.UpdateScheduleParams{CommandJSON: &newCommand}); err != nil {
		t.Fatal(err)
	}
	obligations, err := store.ReconcileDeployObligationsForDeployment(appID, v2.ID)
	if err != nil || len(obligations) != 1 {
		t.Fatalf("v2 obligation = %+v, %v", obligations, err)
	}
	newerRun := insertProducerRun(t, store, scheduleID, v2, newCommand)
	base := time.Now().UTC().Truncate(time.Microsecond)

	// Completion is called while the physical app-writer fence remains held, so
	// transaction order is physical order. Give the later call an older caller
	// timestamp to prove clock skew cannot make the first call win.
	finishProducerRunAt(t, store, newerRun, "succeeded", base.Add(time.Second))
	finishProducerRunAt(t, store, olderRun, "succeeded", base)
	state, err := store.GetScheduleProducerState(scheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if state.ContentDigest != "sha256:v1" || state.ScheduleRunID == nil || *state.ScheduleRunID != olderRun {
		t.Fatalf("last writer under caller clock skew = %+v, want physically later v1 run %d", state, olderRun)
	}
	current, err := store.GetDeployObligation(obligations[0].ID)
	if err != nil || current.Status != "pending" {
		t.Fatalf("v2 obligation after physically later old writer = %+v, %v", current, err)
	}
}

func TestScheduleConvergence_EqualCompletionTimesUsePhysicalTransactionOrder(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "completion-tie")
	v1 := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer-v1"]`, schedulespec.DeployTriggerBundleChange)
	lowerRun := insertProducerRun(t, store, scheduleID, v1, `["producer-v1"]`)
	v2 := promoteConvergenceDeployment(t, store, appID, "v2", "sha256:v2")
	higherRun := insertProducerRun(t, store, scheduleID, v2, `["producer-v2"]`)
	finishedAt := time.Now().UTC().Truncate(time.Microsecond)

	finishProducerRunAt(t, store, higherRun, "succeeded", finishedAt)
	finishProducerRunAt(t, store, lowerRun, "succeeded", finishedAt)
	state, err := store.GetScheduleProducerState(scheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if state.ScheduleRunID == nil || *state.ScheduleRunID != lowerRun || state.ContentDigest != "sha256:v1" {
		t.Fatalf("equal-time writer = %+v, want physically later lower run id %d", state, lowerRun)
	}
}

func TestScheduleConvergence_CommandChangeOnSameBundleCreatesNewIdentity(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "command-identity")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:same")
	scheduleID := createConvergenceSchedule(t, store, appID, `["old"]`, schedulespec.DeployTriggerBundleChange)
	finishProducerRun(t, store, insertProducerRun(t, store, scheduleID, dep, `["old"]`), "succeeded")

	newCommand := `["new"]`
	if err := store.UpdateSchedule(scheduleID, db.UpdateScheduleParams{CommandJSON: &newCommand}); err != nil {
		t.Fatal(err)
	}
	obligations, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID)
	if err != nil || len(obligations) != 1 {
		t.Fatalf("obligations = %+v, %v", obligations, err)
	}
	if obligations[0].Status != "pending" || obligations[0].ProducerCommandJSON != newCommand {
		t.Fatalf("new command obligation = %+v", obligations[0])
	}
}

func TestScheduleConvergence_RollbackDoesNotReuseHistoricalSuccess(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "rollback-state")
	v1 := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	finishProducerRun(t, store, insertProducerRun(t, store, scheduleID, v1, `["producer"]`), "succeeded")
	v2 := promoteConvergenceDeployment(t, store, appID, "v2", "sha256:v2")
	finishProducerRun(t, store, insertProducerRun(t, store, scheduleID, v2, `["producer"]`), "succeeded")

	rollback := promoteConvergenceDeployment(t, store, appID, "v1-rollback", "sha256:v1")
	obligations, err := store.ReconcileDeployObligationsForDeployment(appID, rollback.ID)
	if err != nil || len(obligations) != 1 || obligations[0].Status != "pending" {
		t.Fatalf("rollback obligation = %+v, %v", obligations, err)
	}
}

func TestScheduleConvergence_FailureRequiresExplicitRetry(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "explicit-retry")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	obligations, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimNextDeployObligation()
	if err != nil {
		t.Fatal(err)
	}
	runID, err := store.InsertDeployScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: claimed.ScheduleID, Status: "running", Trigger: "deploy", StartedAt: time.Now().UTC(),
		OnSuccess: claimed.OnSuccess, RollFallback: claimed.RollFallback,
		DeploymentID: &claimed.DeploymentID, AppVersion: claimed.AppVersion, ContentDigest: claimed.ContentDigest,
		ProducerFingerprint: claimed.ProducerFingerprint, ProducerCommandJSON: claimed.ProducerCommandJSON,
		DeployObligationID: &claimed.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	finishProducerRun(t, store, runID, "failed")
	if _, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID); err != nil {
		t.Fatal(err)
	}
	failed, err := store.GetDeployObligation(obligations[0].ID)
	if err != nil || failed.Status != "failed" {
		t.Fatalf("failed obligation = %+v, %v", failed, err)
	}
	if err := store.RetryDeployObligation(failed.ID); err != nil {
		t.Fatal(err)
	}
	retried, _ := store.GetDeployObligation(failed.ID)
	if retried.Status != "pending" {
		t.Fatalf("retried status = %q", retried.Status)
	}
}

// An obligation can be dispatched long after it was recorded: after an explicit
// retry, or because another publication made it owed again. The run then follows
// the limits the schedule has now, so a raised timeout helps a run that hit it.
func TestScheduleConvergence_DispatchUsesTheCurrentLimits(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "current-limits")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	schedule := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID); err != nil {
		t.Fatal(err)
	}
	timeout, onSuccess, interval, fallback, deferAge := 600, "roll", 120, "restart", 900
	if err := store.UpdateSchedule(schedule, db.UpdateScheduleParams{
		TimeoutSeconds: &timeout, OnSuccess: &onSuccess, MinRollIntervalSeconds: &interval,
		RollFallback: &fallback, MaxDeferAgeSeconds: &deferAge,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.ClaimNextDeployObligationFor(appID, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TimeoutSeconds != timeout || got.OnSuccess != onSuccess || got.MinRollIntervalSeconds != interval ||
		got.RollFallback != fallback || got.MaxDeferAgeSeconds != deferAge {
		t.Errorf("claimed obligation = %+v, want the schedule's current limits", got)
	}
	if got.Status != "dispatching" || got.Attempts != 1 {
		t.Errorf("claimed obligation: status %s after %d attempts, want dispatching after 1", got.Status, got.Attempts)
	}
}

func TestScheduleConvergence_RecoveryRepairsAdmissionWithoutRun(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "admission-recovery")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimNextDeployObligation()
	if err != nil || claimed.Status != "dispatching" {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if err := store.RecoverDeployObligations(); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.GetDeployObligation(claimed.ID)
	if err != nil || recovered.Status != "pending" {
		t.Fatalf("recovered = %+v, %v", recovered, err)
	}
	if _, err := store.ClaimNextDeployObligation(); err != nil && !errors.Is(err, db.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestScheduleConvergence_FirstDeploySurvivesRunHistoryPruning(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "first-deploy-pruned")
	v1 := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	scheduleID := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerFirstDeploy)
	finishProducerRun(t, store, insertProducerRun(t, store, scheduleID, v1, `["producer"]`), "succeeded")

	// A newer publishing run lets bounded history remove the deploy producer
	// row: pruning always retains the latest finished publishing run, so the
	// first one is removable only once a later one has finished. It is
	// cancelled before writing, so it neither proves nor fences any data.
	ordinaryID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleID, Status: "running", Trigger: "manual", StartedAt: time.Now().UTC().Add(time.Second),
		OnSuccess: "none", RollFallback: "defer", PublishesData: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteScheduleRun(db.CompleteScheduleRunParams{
		RunID: ordinaryID, Status: "cancelled", FinishedAt: time.Now().UTC().Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if deleted, err := store.PruneScheduleRuns(scheduleID, 1); err != nil || deleted == 0 {
		t.Fatalf("prune = %d, %v", deleted, err)
	}

	v2 := promoteConvergenceDeployment(t, store, appID, "v2", "sha256:v2")
	obligations, err := store.ReconcileDeployObligationsForDeployment(appID, v2.ID)
	if err != nil || len(obligations) != 1 || obligations[0].Status != "satisfied" {
		t.Fatalf("first_deploy after pruning = %+v, %v", obligations, err)
	}
}

func TestScheduleConvergence_ReconcilesEveryPersistedSchedule(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "all-persisted")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	first := createConvergenceSchedule(t, store, appID, `["manifest-producer"]`, schedulespec.DeployTriggerBundleChange)
	second, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "api-created", CronExpr: "0 6 * * *", CommandJSON: `["api-producer"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: schedulespec.DeployTriggerBundleChange, OnSuccess: "none", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	obligations, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID)
	if err != nil || len(obligations) != 2 {
		t.Fatalf("obligations = %+v, %v", obligations, err)
	}
	seen := map[int64]bool{}
	for _, obligation := range obligations {
		seen[obligation.ScheduleID] = true
	}
	if !seen[first] || !seen[second] {
		t.Fatalf("persisted schedules not fully reconciled: %+v", obligations)
	}
}

func TestScheduleConvergence_ClaimRejectsStaleDesiredState(t *testing.T) {
	t.Run("disabled schedule", func(t *testing.T) {
		store := newScheduleStore(t)
		appID := newScheduleAppFixture(t, store, "claim-disabled")
		dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
		scheduleID := createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
		if _, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID); err != nil {
			t.Fatal(err)
		}
		disabled := false
		if err := store.UpdateSchedule(scheduleID, db.UpdateScheduleParams{Enabled: &disabled}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimNextDeployObligation(); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("claim disabled stale obligation error = %v, want not found", err)
		}
	})

	t.Run("superseded deployment", func(t *testing.T) {
		store := newScheduleStore(t)
		appID := newScheduleAppFixture(t, store, "claim-old-deploy")
		v1 := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
		createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
		if _, err := store.ReconcileDeployObligationsForDeployment(appID, v1.ID); err != nil {
			t.Fatal(err)
		}
		promoteConvergenceDeployment(t, store, appID, "v2", "sha256:v2")
		if _, err := store.ClaimNextDeployObligation(); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("claim old deployment obligation error = %v, want not found", err)
		}
	})
}

func TestScheduleConvergence_ReleasedPoisonWorkDoesNotBlockAnotherApp(t *testing.T) {
	store := newScheduleStore(t)
	firstApp := newScheduleAppFixture(t, store, "poison-first")
	firstDep := promoteConvergenceDeployment(t, store, firstApp, "v1", "sha256:first")
	createConvergenceSchedule(t, store, firstApp, `["first"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(firstApp, firstDep.ID); err != nil {
		t.Fatal(err)
	}

	secondApp := newScheduleAppFixture(t, store, "healthy-second")
	secondDep := promoteConvergenceDeployment(t, store, secondApp, "v1", "sha256:second")
	secondSchedule := createConvergenceSchedule(t, store, secondApp, `["second"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(secondApp, secondDep.ID); err != nil {
		t.Fatal(err)
	}

	poison, err := store.ClaimNextDeployObligation()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseDeployObligation(poison.ID, errors.New("temporary admission failure")); err != nil {
		t.Fatal(err)
	}
	healthy, err := store.ClaimNextDeployObligation()
	if err != nil {
		t.Fatalf("healthy obligation remained head-of-line blocked: %v", err)
	}
	if healthy.ScheduleID != secondSchedule {
		t.Fatalf("claimed schedule %d, want healthy schedule %d", healthy.ScheduleID, secondSchedule)
	}
}

func TestScheduleConvergence_ReleasedWorkWaitsForDatabaseDeadline(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "retry-deadline")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	createConvergenceSchedule(t, store, appID, `["producer"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimNextDeployObligation()
	if err != nil {
		t.Fatal(err)
	}
	// SQLite keeps 'now' fixed for a statement, including its triggers. Check
	// the entire first retry delay even when release falls near a second boundary.
	if !store.IsPostgres() {
		if _, err := store.DB().Exec(`CREATE TEMP TRIGGER check_first_retry
			AFTER UPDATE OF next_attempt_at ON schedule_deploy_obligations
			WHEN OLD.status = 'dispatching' AND NEW.status = 'pending'
			  AND NEW.next_attempt_at IS NOT datetime('now', 'subsec', '+1 second')
			BEGIN SELECT RAISE(ABORT, 'first retry must wait a full second'); END`); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReleaseDeployObligation(claimed.ID, errors.New("retry later")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimNextDeployObligation(); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("released obligation was eligible before DB deadline: %v", err)
	}
	if _, err := store.DB().Exec(`UPDATE schedule_deploy_obligations
		SET next_attempt_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second), claimed.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ClaimNextDeployObligation(); err != nil || got.ID != claimed.ID {
		t.Fatalf("released obligation after DB deadline=%+v err=%v", got, err)
	}
}

func TestScheduleConvergence_ScopedClaimCannotConsumeAnotherRequest(t *testing.T) {
	store := newScheduleStore(t)
	firstApp := newScheduleAppFixture(t, store, "scope-first")
	firstDep := promoteConvergenceDeployment(t, store, firstApp, "v1", "sha256:first")
	createConvergenceSchedule(t, store, firstApp, `["first"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(firstApp, firstDep.ID); err != nil {
		t.Fatal(err)
	}

	secondApp := newScheduleAppFixture(t, store, "scope-second")
	secondDep := promoteConvergenceDeployment(t, store, secondApp, "v1", "sha256:second")
	secondSchedule := createConvergenceSchedule(t, store, secondApp, `["second"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(secondApp, secondDep.ID); err != nil {
		t.Fatal(err)
	}

	claimed, err := store.ClaimNextDeployObligationFor(secondApp, secondDep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ScheduleID != secondSchedule || claimed.DeploymentID != secondDep.ID {
		t.Fatalf("scoped claim crossed request boundary: %+v", claimed)
	}
}

// An app whose deletion is unfinished gets no new deploy obligations and its
// pending ones are never claimed: the jobs manager refuses to run them, so a
// claim would only release and reclaim them until the deletion finishes.
func TestScheduleConvergence_SkipsAnAppWhoseDeletionIsUnfinished(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "tombstoned")
	dep := promoteConvergenceDeployment(t, store, appID, "v1", "sha256:v1")
	createConvergenceSchedule(t, store, appID, `["pending"]`, schedulespec.DeployTriggerBundleChange)
	if _, err := store.ReconcileDeployObligationsForDeployment(appID, dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "unreconciled", CronExpr: "0 6 * * *", CommandJSON: `["unreconciled"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: schedulespec.DeployTriggerBundleChange, OnSuccess: "none", RollFallback: "defer",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "tombstoned", Status: "deleting"}); err != nil {
		t.Fatal(err)
	}

	if err := store.ReconcileAllDeployObligations(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM schedule_deploy_obligations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("obligations after reconciling a tombstoned app = %d, want the 1 admitted before the tombstone", n)
	}
	if got, err := store.ClaimNextDeployObligation(); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("claim for a tombstoned app = %+v, %v; want not found", got, err)
	}
	if got, err := store.ClaimNextDeployObligationFor(appID, dep.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("scoped claim for a tombstoned app = %+v, %v; want not found", got, err)
	}
}

// One app that cannot be reconciled must not stop the others: the scheduler
// reconciles every app in one pass, so the first failure would otherwise leave
// every later app without the runs its deploy owes.
func TestScheduleConvergence_OneUnreconcilableAppDoesNotBlockTheOthers(t *testing.T) {
	store := newScheduleStore(t)
	legacyApp := newScheduleAppFixture(t, store, "legacy")
	legacyDep := promoteConvergenceDeployment(t, store, legacyApp, "v1", "")
	createConvergenceSchedule(t, store, legacyApp, `["legacy"]`, schedulespec.DeployTriggerBundleChange)
	currentApp := newScheduleAppFixture(t, store, "current")
	promoteConvergenceDeployment(t, store, currentApp, "v1", "sha256:v1")
	currentSchedule := createConvergenceSchedule(t, store, currentApp, `["current"]`, schedulespec.DeployTriggerBundleChange)

	err := store.ReconcileAllDeployObligations()
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("deployment %d has no content digest", legacyDep.ID)) {
		t.Errorf("reconcile error = %v, want it to name the deployment without a digest", err)
	}
	got, err := store.ClaimNextDeployObligation()
	if err != nil {
		t.Fatalf("claim after a partial reconcile: %v", err)
	}
	if got.ScheduleID != currentSchedule {
		t.Errorf("claimed schedule %d, want %d", got.ScheduleID, currentSchedule)
	}
}

// A deployment recorded before content digests existed owes nothing when no
// schedule runs on deploy, so it is not an error either.
func TestScheduleConvergence_MissingDigestMattersOnlyToDeployTriggeredSchedules(t *testing.T) {
	store := newScheduleStore(t)
	bare := newScheduleAppFixture(t, store, "bare")
	promoteConvergenceDeployment(t, store, bare, "v1", "")
	cronOnly := newScheduleAppFixture(t, store, "cron-only")
	promoteConvergenceDeployment(t, store, cronOnly, "v1", "")
	createConvergenceSchedule(t, store, cronOnly, `["cron"]`, schedulespec.DeployTriggerNever)

	if err := store.ReconcileAllDeployObligations(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// A keep_serving run that is cut off may have moved its output into place before
// it could be recorded. The recorded publication then no longer proves that the
// data fits the bundle it names, so a return to that bundle has to run the
// producer again.
func TestDeployObligation_StoppedRunOfAnotherBundlePutsPublicationInDoubt(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		exitCode     *int
		otherBundle  bool
		wantDoubt    bool
	}{
		{"interrupted run of another bundle", "interrupted", nil, true, true},
		{"timed out run of another bundle", "timed_out", nil, true, true},
		{"cancelled run of another bundle", "cancelled", nil, true, true},
		{"killed run of another bundle", "failed", nil, true, true},
		// The policy states that a job that ends by itself unsuccessfully has
		// published nothing.
		{"failed run of another bundle", "failed", intPtr(1), true, false},
		{"interrupted run of the same bundle", "interrupted", nil, false, false},
		{"timed out run of the same bundle", "timed_out", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOnFailureFixture(t, "stopped-run", schedulespec.OnFailureKeepServing)
			f.finish(t, f.run(t, "schedule"), "succeeded")
			setEnabled := func(enabled bool) {
				t.Helper()
				if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{Enabled: &enabled}); err != nil {
					t.Fatal(err)
				}
			}
			// A disabled schedule owes the new bundle nothing, but can be run by hand.
			setEnabled(false)
			if tc.otherBundle {
				f.dep = promoteConvergenceDeployment(t, f.store, f.appID, "v2", "sha256:v2")
			}
			run := f.run(t, "manual")
			if tc.status == "interrupted" {
				if _, err := f.store.MarkRunningSchedulesInterrupted(); err != nil {
					t.Fatal(err)
				}
			} else if _, err := f.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
				// A clock that was set back must not hide the run.
				RunID: run, Status: tc.status, ExitCode: tc.exitCode, FinishedAt: time.Now().UTC().Add(-time.Hour),
				DataWriteAttempted: true,
			}); err != nil {
				t.Fatal(err)
			}
			// A later failure publishes nothing, and once history is pruned to it
			// the run that was cut off is no longer on record.
			later := f.run(t, "manual")
			if _, err := f.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
				RunID: later, Status: "failed", ExitCode: intPtr(1), FinishedAt: time.Now().UTC(), DataWriteAttempted: true,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.PruneScheduleRuns(f.schedule, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.GetScheduleRun(run); !errors.Is(err, db.ErrNotFound) {
				t.Fatalf("stopped run after pruning: %v, want it gone", err)
			}
			setEnabled(true)
			back := promoteConvergenceDeployment(t, f.store, f.appID, "v1-again", "sha256:v1")
			check := func(doubt bool) {
				t.Helper()
				status, claim := "satisfied", error(db.ErrNotFound)
				if doubt {
					status, claim = "pending", nil
				}
				got, err := f.store.ReconcileDeployObligationsForDeployment(f.appID, back.ID)
				if err != nil || len(got) != 1 || got[0].Status != status {
					t.Errorf("obligations = %+v, %v; want one %s", got, err, status)
				}
				state, err := f.store.GetScheduleProducerState(f.schedule)
				if err != nil || state.InDoubt != doubt {
					t.Errorf("producer state = %+v, %v; want in doubt = %v", state, err, doubt)
				}
				rows, err := f.store.ScheduleFreshnessByApp(f.appID)
				if err != nil || len(rows) != 1 || rows[0].DeployTriggerSatisfied == doubt {
					t.Errorf("freshness = %+v, %v; want deploy trigger satisfied = %v", rows, err, !doubt)
				}
				if _, err := f.store.ClaimNextDeployObligationFor(f.appID, back.ID); !errors.Is(err, claim) {
					t.Errorf("claim the obligation: %v, want %v", err, claim)
				}
			}
			check(tc.wantDoubt)
			if quarantined, err := f.store.AppCompatibilityQuarantined(f.appID); err != nil || quarantined {
				t.Errorf("quarantined = %v, %v; the policy keeps the app serving", quarantined, err)
			}
			// A new publication is proof again.
			f.dep = back
			f.finish(t, f.run(t, "manual"), "succeeded")
			check(false)
		})
	}
}
