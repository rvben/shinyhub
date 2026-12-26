package db_test

import (
	"errors"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

func newScheduleStore(t *testing.T) *db.Store {
	t.Helper()
	return dbtest.New(t)
}

func newScheduleAppFixture(t *testing.T, store *db.Store, slug string) int64 {
	t.Helper()
	if err := store.CreateUser(db.CreateUserParams{
		Username: "owner-" + slug, PasswordHash: "h", Role: "developer",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	u, err := store.GetUserByUsername("owner-" + slug)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{
		Slug: slug, Name: slug, OwnerID: u.ID,
	}); err != nil {
		t.Fatalf("create app: %v", err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	return app.ID
}

func TestSchedules_CreateGetUpdateDelete(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "fetch")

	id, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "daily-fetch", CronExpr: "0 6 * * *",
		CommandJSON: `["python","fetch.py"]`, Enabled: true, TimeoutSeconds: 600,
		OverlapPolicy: "skip", MissedPolicy: "run_once",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if id == 0 {
		t.Fatal("expected non-zero id")
	}

	got, err := store.GetSchedule(id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "daily-fetch" || got.CronExpr != "0 6 * * *" || !got.Enabled {
		t.Fatalf("unexpected: %+v", got)
	}

	if err := store.UpdateSchedule(id, db.UpdateScheduleParams{
		CronExpr: ptrString("*/5 * * * *"), Enabled: ptrBool(false),
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	again, _ := store.GetSchedule(id)
	if again.CronExpr != "*/5 * * * *" || again.Enabled {
		t.Fatalf("update did not stick: %+v", again)
	}

	if err := store.DeleteSchedule(id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.GetSchedule(id); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestSchedules_ListByApp_AndAllEnabled(t *testing.T) {
	store := newScheduleStore(t)
	a1 := newScheduleAppFixture(t, store, "fetch")
	a2 := newScheduleAppFixture(t, store, "report")

	mustCreate := func(appID int64, name string, enabled bool) {
		_, err := store.CreateSchedule(db.CreateScheduleParams{
			AppID: appID, Name: name, CronExpr: "* * * * *",
			CommandJSON: `["true"]`, Enabled: enabled, TimeoutSeconds: 60,
			OverlapPolicy: "skip", MissedPolicy: "skip",
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	mustCreate(a1, "a", true)
	mustCreate(a1, "b", false)
	mustCreate(a2, "c", true)

	list, err := store.ListSchedulesByApp(a1)
	if err != nil {
		t.Fatalf("list app: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 schedules for app1, got %d", len(list))
	}

	enabled, err := store.ListEnabledSchedules()
	if err != nil {
		t.Fatalf("list enabled: %v", err)
	}
	if len(enabled) != 2 { // a + c
		t.Fatalf("expected 2 enabled across all apps, got %d", len(enabled))
	}
}

// A tombstoned app keeps its schedule rows until startup reconciliation
// finishes its deletion; the scheduler must not load them in the meantime.
func TestSchedules_ListEnabledSkipsATombstonedApp(t *testing.T) {
	store := newScheduleStore(t)
	live := newScheduleAppFixture(t, store, "fetch")
	gone := newScheduleAppFixture(t, store, "report")
	for _, appID := range []int64{live, gone} {
		if _, err := store.CreateSchedule(db.CreateScheduleParams{
			AppID: appID, Name: "nightly", CronExpr: "* * * * *",
			CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 60,
			OverlapPolicy: "skip", MissedPolicy: "skip",
		}); err != nil {
			t.Fatalf("create schedule: %v", err)
		}
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "report", Status: "deleting"}); err != nil {
		t.Fatalf("tombstone: %v", err)
	}

	enabled, err := store.ListEnabledSchedules()
	if err != nil {
		t.Fatalf("list enabled: %v", err)
	}
	if len(enabled) != 1 || enabled[0].AppID != live {
		t.Fatalf("enabled schedules = %+v, want only app %d's", enabled, live)
	}
}

func TestScheduleRuns_InsertUpdateList(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "fetch")
	schedID, _ := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "x", CronExpr: "* * * * *",
		CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 10,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})

	started := time.Now().UTC().Truncate(time.Second)
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "running", Trigger: "schedule",
		StartedAt: started, LogPath: "/var/log/x/run-1.log",
	})
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}

	finished := started.Add(2 * time.Second)
	if err := store.FinishScheduleRun(db.FinishScheduleRunParams{
		RunID: runID, Status: "succeeded", ExitCode: ptrInt(0), FinishedAt: finished,
	}); err != nil {
		t.Fatalf("finish: %v", err)
	}

	runs, err := store.ListScheduleRuns(schedID, 10, 0)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || runs[0].Status != "succeeded" || runs[0].ExitCode == nil || *runs[0].ExitCode != 0 {
		t.Fatalf("unexpected run: %+v", runs)
	}
}

// TestCountScheduleRuns verifies the run counter used to report an accurate
// total alongside a server-paginated page of run history.
func TestCountScheduleRuns(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "counter")
	schedID, _ := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "x", CronExpr: "* * * * *",
		CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 10,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})

	if n, err := store.CountScheduleRuns(schedID); err != nil || n != 0 {
		t.Fatalf("empty count = %d, err %v; want 0", n, err)
	}

	started := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 3; i++ {
		if _, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
			ScheduleID: schedID, Status: "running", Trigger: "schedule",
			StartedAt: started, LogPath: "/var/log/x/run.log",
		}); err != nil {
			t.Fatalf("insert run %d: %v", i, err)
		}
	}

	if n, err := store.CountScheduleRuns(schedID); err != nil || n != 3 {
		t.Fatalf("count = %d, err %v; want 3", n, err)
	}
	// A schedule with no runs (unknown id) counts zero, not an error.
	if n, err := store.CountScheduleRuns(schedID + 999); err != nil || n != 0 {
		t.Fatalf("unknown-schedule count = %d, err %v; want 0", n, err)
	}
}

// TestScheduleRuns_ExitCodeNullableLifecycle asserts exit_code is NULL (nil)
// for a run that has not reached a terminal state, and is populated only once
// the run finishes. A still-running run with exit_code defaulted to 0 reads as
// "succeeded" to any caller that checks the code without also checking status.
func TestScheduleRuns_ExitCodeNullableLifecycle(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "fetch")
	schedID, _ := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "x", CronExpr: "* * * * *",
		CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 10,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})

	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "running", Trigger: "register",
		StartedAt: time.Now().UTC(), LogPath: "x.log",
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	// While running: exit_code must be nil via both Get and List.
	got, err := store.GetScheduleRun(runID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ExitCode != nil {
		t.Fatalf("running run exit_code must be nil, got %d", *got.ExitCode)
	}
	runs, _ := store.ListScheduleRuns(schedID, 10, 0)
	if len(runs) != 1 || runs[0].ExitCode != nil {
		t.Fatalf("running run exit_code must be nil in list, got %+v", runs)
	}

	// Finishing with a real non-zero code populates it.
	if err := store.FinishScheduleRun(db.FinishScheduleRunParams{
		RunID: runID, Status: "failed", ExitCode: ptrInt(2), FinishedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	got, _ = store.GetScheduleRun(runID)
	if got.ExitCode == nil || *got.ExitCode != 2 {
		t.Fatalf("finished run exit_code must be 2, got %+v", got.ExitCode)
	}
}

func TestLatestDeployRunIDIsScopedToBundle(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "fetch")
	schedID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "warm", CronExpr: "0 5 * * *",
		CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}

	if got, err := store.LatestDeployRunID(schedID, "sha256:new"); err != nil || got != 0 {
		t.Fatalf("no runs: LatestDeployRunID = %d, %v; want 0, nil", got, err)
	}
	if got, err := store.LatestDeployRunID(schedID+999, "sha256:new"); err != nil || got != 0 {
		t.Fatalf("unknown schedule: LatestDeployRunID = %d, %v; want 0, nil", got, err)
	}

	// A cron run and a deploy run for another bundle do not move this marker.
	if _, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "interrupted", Trigger: "schedule",
		StartedAt: time.Now().UTC(), LogPath: "x",
	}); err != nil {
		t.Fatalf("insert cron run: %v", err)
	}
	if _, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "interrupted", Trigger: "deploy",
		ContentDigest: "sha256:old", StartedAt: time.Now().UTC(), LogPath: "x",
	}); err != nil {
		t.Fatalf("insert old-bundle run: %v", err)
	}
	if got, err := store.LatestDeployRunID(schedID, "sha256:new"); err != nil || got != 0 {
		t.Fatalf("unrelated runs: LatestDeployRunID = %d, %v; want 0, nil", got, err)
	}

	// Each deploy run for this digest moves the marker, whatever its status.
	var prev int64
	for _, status := range []string{"running", "failed"} {
		rid, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
			ScheduleID: schedID, Status: status, Trigger: "deploy",
			ContentDigest: "sha256:new", StartedAt: time.Now().UTC(), LogPath: "x",
		})
		if err != nil {
			t.Fatalf("insert register run: %v", err)
		}
		got, err := store.LatestDeployRunID(schedID, "sha256:new")
		if err != nil {
			t.Fatalf("LatestDeployRunID: %v", err)
		}
		if got != rid {
			t.Fatalf("LatestDeployRunID = %d, want the just-inserted run id %d", got, rid)
		}
		if got <= prev {
			t.Fatalf("marker did not move forward: %d after %d", got, prev)
		}
		prev = got
	}
}

func TestScheduleFreshnessReportsBundleProvenanceAndRollbackReuse(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "provenance")
	promote := func(version, digest string) *db.Deployment {
		t.Helper()
		dep, err := store.BeginDeployment(appID, version, "/b/"+version)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetDeploymentDigest(dep.ID, digest); err != nil {
			t.Fatal(err)
		}
		if err := store.PromoteDeployment(dep.ID); err != nil {
			t.Fatal(err)
		}
		dep.ContentDigest = digest
		return dep
	}
	finish := func(scheduleID int64, dep *db.Deployment) int64 {
		t.Helper()
		canonical, fingerprint, err := schedulespec.ProducerIdentity(`["true"]`)
		if err != nil {
			t.Fatal(err)
		}
		runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
			ScheduleID: scheduleID, Status: "running", Trigger: "deploy",
			DeploymentID: &dep.ID, AppVersion: dep.Version, ContentDigest: dep.ContentDigest,
			ProducerFingerprint: fingerprint, ProducerCommandJSON: canonical,
			StartedAt: time.Now().UTC(), LogPath: "x", PublishesData: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		zero := 0
		if _, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
			RunID: runID, Status: "succeeded", ExitCode: &zero, FinishedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		return runID
	}

	v1 := promote("v1", "sha256:v1")
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "cache", CronExpr: "0 5 * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: "bundle_change",
	})
	if err != nil {
		t.Fatal(err)
	}
	finish(scheduleID, v1)

	v2 := promote("v2", "sha256:v2")
	rows, err := store.ScheduleFreshnessByApp(appID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("freshness = %+v, %v", rows, err)
	}
	fr := rows[0]
	if fr.DeployTriggerSatisfied || fr.CurrentContentDigest != "sha256:v2" ||
		fr.ProducerContentDigest != "sha256:v1" || fr.ProducerAppVersion != "v1" {
		t.Fatalf("new bundle provenance = %+v", fr)
	}
	finish(scheduleID, v2)

	// A rollback creates a new deployment row but restores v1's digest. The
	// v2 producer remains the authoritative last writer, so historical v1
	// success must not satisfy the rollback.
	rollback := promote("v1-rollback", "sha256:v1")
	rows, err = store.ScheduleFreshnessByApp(appID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rollback freshness = %+v, %v", rows, err)
	}
	fr = rows[0]
	if fr.DeployTriggerSatisfied || fr.CurrentDeploymentID == nil || *fr.CurrentDeploymentID != rollback.ID ||
		fr.CurrentContentDigest != "sha256:v1" {
		t.Fatalf("rollback incorrectly reused historical digest success: %+v", fr)
	}
}

func TestScheduleRuns_MarkInterrupted(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "fetch")
	schedID, _ := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "x", CronExpr: "* * * * *",
		CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 10,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	_, _ = store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "running", Trigger: "schedule",
		StartedAt: time.Now().UTC(), LogPath: "x.log",
	})
	got, err := store.MarkRunningSchedulesInterrupted()
	if err != nil {
		t.Fatalf("mark interrupted: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 transition, got %+v", got)
	}
	runs, _ := store.ListScheduleRuns(schedID, 10, 0)
	if runs[0].Status != "interrupted" {
		t.Fatalf("expected interrupted, got %s", runs[0].Status)
	}
	// An interrupted run never observed a process exit, so its exit_code is NULL.
	if runs[0].ExitCode != nil {
		t.Fatalf("interrupted run exit_code must be nil, got %d", *runs[0].ExitCode)
	}
}

func TestSharedData_GrantAndList(t *testing.T) {
	store := newScheduleStore(t)
	consumer := newScheduleAppFixture(t, store, "report")
	source := newScheduleAppFixture(t, store, "fetch")

	if err := store.GrantSharedData(consumer, source); err != nil {
		t.Fatalf("grant: %v", err)
	}
	list, err := store.ListSharedDataSources(consumer)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].SourceAppID != source {
		t.Fatalf("unexpected list: %+v", list)
	}

	if err := store.RevokeSharedData(consumer, source); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	list, _ = store.ListSharedDataSources(consumer)
	if len(list) != 0 {
		t.Fatalf("expected empty list, got %+v", list)
	}
}

func TestSharedData_RejectsSelfMount(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "report")
	if err := store.GrantSharedData(appID, appID); err == nil {
		t.Fatal("expected error for self-mount, got nil")
	}
}

func TestScheduleRuns_FinishMissing_ReturnsErrNotFound(t *testing.T) {
	store := newScheduleStore(t)
	err := store.FinishScheduleRun(db.FinishScheduleRunParams{
		RunID: 999, Status: "succeeded", ExitCode: ptrInt(0), FinishedAt: time.Now().UTC(),
	})
	if !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestScheduleRuns_SetLogPath(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "fetch")
	schedID, _ := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "x", CronExpr: "* * * * *",
		CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 10,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "running", Trigger: "schedule",
		StartedAt: time.Now().UTC(), LogPath: "",
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	if err := store.SetScheduleRunLogPath(runID, "/var/log/x/run-1.log"); err != nil {
		t.Fatalf("set log path: %v", err)
	}
	got, _ := store.GetScheduleRun(runID)
	if got.LogPath != "/var/log/x/run-1.log" {
		t.Fatalf("expected /var/log/x/run-1.log, got %q", got.LogPath)
	}

	if err := store.SetScheduleRunLogPath(999, "x"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing row, got %v", err)
	}
}

// TestSchedules_CreateDuplicate_ReturnsErrScheduleNameExists verifies that
// inserting a second schedule with the same (app_id, name) returns
// ErrScheduleNameExists and that errors.Is matches the sentinel.
func TestSchedules_CreateDuplicate_ReturnsErrScheduleNameExists(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "dup")

	params := db.CreateScheduleParams{
		AppID: appID, Name: "daily", CronExpr: "0 6 * * *",
		CommandJSON: `["python","run.py"]`, Enabled: true, TimeoutSeconds: 300,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	}
	if _, err := store.CreateSchedule(params); err != nil {
		t.Fatalf("first create: %v", err)
	}

	_, err := store.CreateSchedule(params)
	if err == nil {
		t.Fatal("expected error on duplicate name, got nil")
	}
	if !errors.Is(err, db.ErrScheduleNameExists) {
		t.Fatalf("expected errors.Is(err, ErrScheduleNameExists), got: %v", err)
	}
}

func TestSchedules_RenameToAUsedName_ReturnsErrScheduleNameExists(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "rename")
	ids := map[string]int64{}
	for _, name := range []string{"daily", "weekly"} {
		id, err := store.CreateSchedule(db.CreateScheduleParams{
			AppID: appID, Name: name, CronExpr: "0 6 * * *",
			CommandJSON: `["python","run.py"]`, Enabled: true, TimeoutSeconds: 300,
			OverlapPolicy: "skip", MissedPolicy: "skip",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
	}
	err := store.UpdateSchedule(ids["weekly"], db.UpdateScheduleParams{Name: ptrString("daily")})
	if !errors.Is(err, db.ErrScheduleNameExists) {
		t.Fatalf("rename to a used name: %v, want ErrScheduleNameExists", err)
	}
	if err := store.UpdateSchedule(ids["weekly"], db.UpdateScheduleParams{Name: ptrString("weekly")}); err != nil {
		t.Fatalf("a schedule keeps its own name: %v", err)
	}
}

func ptrString(s string) *string { return &s }
func ptrBool(b bool) *bool       { return &b }

func TestUpsertScheduleByName_InsertsWhenAbsent(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "alpha")

	id, created, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appID, Name: "daily", CronExpr: "0 6 * * *",
		CommandJSON: `["echo","hi"]`, Enabled: true,
		TimeoutSeconds: 600, OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Errorf("expected created=true on first insert")
	}
	if id == 0 {
		t.Errorf("expected non-zero id")
	}

	sc, err := store.GetSchedule(id)
	if err != nil {
		t.Fatal(err)
	}
	if sc.CronExpr != "0 6 * * *" || sc.CommandJSON != `["echo","hi"]` ||
		!sc.Enabled || sc.TimeoutSeconds != 600 ||
		sc.OverlapPolicy != "skip" || sc.MissedPolicy != "skip" {
		t.Errorf("inserted row mismatch: %+v", sc)
	}
}

func TestUpsertSchedulesByName_RollsBackWholeManifestBatch(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "batch-app")
	base := db.UpsertScheduleByNameParams{
		AppID: appID, Name: "first", CronExpr: "0 * * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 30, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: "never", OnSuccess: "none", RollFallback: "defer",
	}
	invalid := base
	invalid.AppID = appID + 999999
	invalid.Name = "second"
	if _, err := store.UpsertSchedulesByName([]db.UpsertScheduleByNameParams{base, invalid}); err == nil {
		t.Fatal("batch unexpectedly succeeded")
	}
	rows, err := store.ListSchedulesByApp(appID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("partial manifest schedule batch became visible: %+v", rows)
	}
}

func TestUpsertScheduleByName_UpdatesWhenPresent(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "alpha")

	first, createdFirst, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appID, Name: "daily", CronExpr: "0 6 * * *",
		CommandJSON: `["echo","v1"]`, Enabled: true,
		TimeoutSeconds: 600, OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !createdFirst {
		t.Fatal("first call should report created=true")
	}

	second, created, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appID, Name: "daily", CronExpr: "0 7 * * *",
		CommandJSON: `["echo","v2"]`, Enabled: false,
		TimeoutSeconds: 900, OverlapPolicy: "queue", MissedPolicy: "run_once",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Errorf("expected created=false on update")
	}
	if second != first {
		t.Errorf("expected same id on upsert; got %d -> %d", first, second)
	}

	sc, err := store.GetSchedule(second)
	if err != nil {
		t.Fatal(err)
	}
	if sc.CronExpr != "0 7 * * *" || sc.OverlapPolicy != "queue" ||
		sc.MissedPolicy != "run_once" || sc.TimeoutSeconds != 900 ||
		sc.CommandJSON != `["echo","v2"]` || sc.Enabled {
		t.Errorf("update did not stick: %+v", sc)
	}
}

func TestUpsertScheduleByName_ScopedPerApp(t *testing.T) {
	store := newScheduleStore(t)
	appA := newScheduleAppFixture(t, store, "a")
	appB := newScheduleAppFixture(t, store, "b")

	idA, _, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appA, Name: "daily", CronExpr: "0 6 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatal(err)
	}
	idB, createdB, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appB, Name: "daily", CronExpr: "0 7 * * *",
		CommandJSON: `["y"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !createdB {
		t.Errorf("same name on a different app should be a create, not collide")
	}
	if idA == idB {
		t.Errorf("expected distinct ids across apps; both = %d", idA)
	}
}

func TestSchedules_Timezone_NullRoundTrip(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "tz-null")

	// Create with no timezone (nil = inherit).
	id, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "no-tz", CronExpr: "0 6 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
		Timezone: nil,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := store.GetSchedule(id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Timezone != nil {
		t.Errorf("Timezone: got %v, want nil (inherit)", got.Timezone)
	}
}

func TestSchedules_Timezone_ExplicitRoundTrip(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "tz-explicit")

	tz := "Europe/Amsterdam"
	id, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "with-tz", CronExpr: "0 6 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
		Timezone: &tz,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := store.GetSchedule(id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Timezone == nil || *got.Timezone != "Europe/Amsterdam" {
		t.Errorf("Timezone: got %v, want Europe/Amsterdam", got.Timezone)
	}
}

func TestSchedules_Timezone_UpsertRoundTrip(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "tz-upsert")

	tz := "America/New_York"
	// Insert with explicit timezone.
	id, created, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appID, Name: "tz-sched", CronExpr: "0 9 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
		Timezone: &tz,
	})
	if err != nil {
		t.Fatalf("upsert insert: %v", err)
	}
	if !created {
		t.Error("expected created=true on first upsert")
	}
	got, _ := store.GetSchedule(id)
	if got.Timezone == nil || *got.Timezone != "America/New_York" {
		t.Errorf("after insert: Timezone = %v, want America/New_York", got.Timezone)
	}

	// Update to a different timezone via upsert.
	tz2 := "Asia/Tokyo"
	id2, created2, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appID, Name: "tz-sched", CronExpr: "0 9 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
		Timezone: &tz2,
	})
	if err != nil {
		t.Fatalf("upsert update: %v", err)
	}
	if created2 {
		t.Error("expected created=false on second upsert (update)")
	}
	if id2 != id {
		t.Errorf("upsert update changed id: got %d, want %d", id2, id)
	}
	updated, _ := store.GetSchedule(id)
	if updated.Timezone == nil || *updated.Timezone != "Asia/Tokyo" {
		t.Errorf("after update: Timezone = %v, want Asia/Tokyo", updated.Timezone)
	}

	// Upsert with nil clears to NULL (inherit).
	id3, _, err := store.UpsertScheduleByName(db.UpsertScheduleByNameParams{
		AppID: appID, Name: "tz-sched", CronExpr: "0 9 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
		Timezone: nil,
	})
	if err != nil {
		t.Fatalf("upsert clear: %v", err)
	}
	cleared, _ := store.GetSchedule(id3)
	if cleared.Timezone != nil {
		t.Errorf("after clear: Timezone = %v, want nil", cleared.Timezone)
	}
}

func TestSchedules_Timezone_UpdateClearsToInherit(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "tz-update")

	tz := "Pacific/Auckland"
	id, _ := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "tz-sched", CronExpr: "0 9 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
		Timezone: &tz,
	})

	// Patch to clear timezone (empty string = set to NULL).
	empty := ""
	if err := store.UpdateSchedule(id, db.UpdateScheduleParams{
		SetTimezone: true,
		Timezone:    &empty,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _ := store.GetSchedule(id)
	if got.Timezone != nil {
		t.Errorf("after clear: Timezone = %v, want nil", got.Timezone)
	}
}

func TestSchedule_EffectiveLocation_Inherit(t *testing.T) {
	amsterdam, _ := time.LoadLocation("Europe/Amsterdam")
	sched := &db.Schedule{Timezone: nil}
	loc := sched.EffectiveLocation(amsterdam)
	if loc != amsterdam {
		t.Errorf("expected Amsterdam, got %v", loc)
	}
}

func TestSchedule_EffectiveLocation_Explicit(t *testing.T) {
	tz := "America/New_York"
	sched := &db.Schedule{Timezone: &tz}
	loc := sched.EffectiveLocation(time.UTC)
	if loc.String() != "America/New_York" {
		t.Errorf("expected New_York, got %v", loc)
	}
}

func TestSchedule_EffectiveLocation_EmptyStringInherits(t *testing.T) {
	empty := ""
	sched := &db.Schedule{Timezone: &empty}
	loc := sched.EffectiveLocation(time.UTC)
	if loc != time.UTC {
		t.Errorf("empty string should inherit UTC, got %v", loc)
	}
}

func TestSchedule_EffectiveLocation_NilDefaultFallsBackToUTC(t *testing.T) {
	sched := &db.Schedule{Timezone: nil}
	loc := sched.EffectiveLocation(nil)
	if loc != time.UTC {
		t.Errorf("nil default should fall back to UTC, got %v", loc)
	}
}

// TestSchedules_Timezone_UpdateSchedule_SetTimezoneFalse_LeavesUnchanged asserts
// that calling UpdateSchedule with SetTimezone=false on a schedule that has a
// stored timezone leaves the stored timezone intact. Pins the "field not provided
// in PATCH" path through the SetTimezone sentinel.
func TestSchedules_Timezone_UpdateSchedule_SetTimezoneFalse_LeavesUnchanged(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "tz-setfalse")

	tz := "Europe/Amsterdam"
	id, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "tz-sched", CronExpr: "0 9 * * *",
		CommandJSON: `["x"]`, Enabled: true, TimeoutSeconds: 60,
		OverlapPolicy: "skip", MissedPolicy: "skip",
		Timezone: &tz,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// Update only Enabled; SetTimezone=false means timezone must be untouched.
	enabled := false
	if err := store.UpdateSchedule(id, db.UpdateScheduleParams{
		Enabled:     &enabled,
		SetTimezone: false, // explicit: do not touch timezone column
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	got, err := store.GetSchedule(id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Enabled {
		t.Errorf("expected Enabled=false after update")
	}
	if got.Timezone == nil || *got.Timezone != "Europe/Amsterdam" {
		t.Errorf("Timezone should be unchanged: got %v, want Europe/Amsterdam", got.Timezone)
	}
}

func TestDeploymentScheduleSnapshot_RestoresExactHistoricalDeclarations(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "schedule-snapshot")
	tz := "Europe/Amsterdam"
	oldID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "refresh", CronExpr: "0 5 * * *",
		CommandJSON: `["python","old.py"]`, Enabled: true, TimeoutSeconds: 91,
		OverlapPolicy: "queue_one", MissedPolicy: "catch_up_once", Timezone: &tz,
		DeployTrigger: schedulespec.DeployTriggerBundleChange, OnSuccess: "roll",
		MinRollIntervalSeconds: 17, RollFallback: "defer", MaxDeferAgeSeconds: 43,
	})
	if err != nil {
		t.Fatal(err)
	}
	v1, err := store.BeginDeployment(appID, "v1", "/b/v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordDeploymentScheduleSnapshot(v1.ID, appID); err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(v1.ID); err != nil {
		t.Fatal(err)
	}

	newCommand := `["python","new.py"]`
	newCron := "30 6 * * *"
	disabled := false
	if err := store.UpdateSchedule(oldID, db.UpdateScheduleParams{
		CommandJSON: &newCommand, CronExpr: &newCron, Enabled: &disabled,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: "v2-only", CronExpr: "0 1 * * *", CommandJSON: `["new"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: schedulespec.DeployTriggerBundleChange,
	}); err != nil {
		t.Fatal(err)
	}

	restored, err := store.RestoreDeploymentScheduleSnapshot(v1.ID, appID)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]*db.Schedule, len(restored))
	for _, schedule := range restored {
		byName[schedule.Name] = schedule
	}
	got := byName["refresh"]
	if got == nil || got.ID != oldID || got.CommandJSON != `["python","old.py"]` ||
		got.CronExpr != "0 5 * * *" || !got.Enabled || got.TimeoutSeconds != 91 ||
		got.OverlapPolicy != "queue_one" || got.MissedPolicy != "catch_up_once" ||
		got.Timezone == nil || *got.Timezone != tz ||
		got.DeployTrigger != schedulespec.DeployTriggerBundleChange || got.OnSuccess != "roll" ||
		got.MinRollIntervalSeconds != 17 || got.RollFallback != "defer" || got.MaxDeferAgeSeconds != 43 {
		t.Fatalf("restored historical declaration=%+v", got)
	}
	extra := byName["v2-only"]
	if extra == nil || extra.Enabled || extra.DeployTrigger != schedulespec.DeployTriggerNever {
		t.Fatalf("extra current declaration must be retained inert, got %+v", extra)
	}
}

func TestDeploymentScheduleSnapshot_RecordedEmptySetIsDistinctFromLegacyMissingSnapshot(t *testing.T) {
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "empty-snapshot")
	v1, err := store.BeginDeployment(appID, "v1", "/b/v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordDeploymentScheduleSnapshot(v1.ID, appID); err != nil {
		t.Fatal(err)
	}
	if got, err := store.DeploymentScheduleSnapshot(v1.ID); err != nil || len(got) != 0 {
		t.Fatalf("recorded empty snapshot=%+v err=%v", got, err)
	}
	legacy, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: appID, Version: "legacy", BundleDir: "/b/legacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeploymentScheduleSnapshot(legacy.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("legacy snapshot error=%v, want ErrNotFound", err)
	}
}
