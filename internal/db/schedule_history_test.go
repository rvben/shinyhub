package db_test

import (
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

var historyStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func createHistorySchedule(t *testing.T, store *db.Store, appID int64, name string) int64 {
	t.Helper()
	id, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: appID, Name: name, CronExpr: "0 5 * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		DeployTrigger: "never", OnSuccess: "roll", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func execAll(t *testing.T, store *db.Store, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatalf("%v\n%s", err, statement)
		}
	}
}

type historyRun struct {
	id        int64
	status    string
	started   time.Time
	finished  *time.Time
	publishes bool
}

type historyActivation struct {
	id         int64
	scheduleID int64 // 0 when no schedule caused it
	status     string
}

// The history lookups are written for speed, one status at a time. This checks
// them against the plain definition of each answer, computed from the rows. The
// rows include equal start times and runs that start in a different order than
// they were recorded, because an id and a start time then disagree on which run
// is the newest.
func TestScheduleHistoryLookupsMatchTheRows(t *testing.T) {
	store := newScheduleStore(t)
	rng := rand.New(rand.NewSource(1))
	statuses := []string{"succeeded", "failed", "timed_out", "interrupted", "cancelled", "skipped_overlap", "running"}
	activationStatuses := []string{"succeeded", "failed", "pending", "superseded", "running", "repairing"}

	runs := map[int64][]historyRun{}
	activations := map[int64][]historyActivation{}
	var appIDs []int64
	for a := range 3 {
		appID := newScheduleAppFixture(t, store, fmt.Sprintf("history-%d", a))
		appIDs = append(appIDs, appID)
		var scheduleIDs []int64
		for i := range 12 {
			id := createHistorySchedule(t, store, appID, fmt.Sprintf("s%02d", i))
			scheduleIDs = append(scheduleIDs, id)
			// Each schedule draws from its own subset of outcomes, so that some
			// never succeed, never fail or never ran.
			var pool []string
			for _, status := range statuses {
				if rng.Intn(2) == 0 {
					pool = append(pool, status)
				}
			}
			if len(pool) == 0 {
				continue
			}
			for range rng.Intn(12) {
				run := historyRun{
					status:    pool[rng.Intn(len(pool))],
					started:   historyStart.Add(time.Duration(rng.Intn(8)) * time.Hour),
					publishes: rng.Intn(3) > 0,
				}
				if run.status != "running" && rng.Intn(5) > 0 {
					finished := run.started.Add(time.Duration(rng.Intn(180)) * time.Minute)
					run.finished = &finished
				}
				publishes := 0
				if run.publishes {
					publishes = 1
				}
				if err := store.DB().QueryRow(`INSERT INTO schedule_runs
					(schedule_id, status, trigger, started_at, finished_at, publishes_data, provenance_admission)
					VALUES (?, ?, 'schedule', ?, ?, ?, 1) RETURNING id`,
					id, run.status, run.started, run.finished, publishes).Scan(&run.id); err != nil {
					t.Fatal(err)
				}
				runs[id] = append(runs[id], run)
			}
		}
		// 0 is a rolling restart; the last id is a schedule that is deleted below.
		deleted := createHistorySchedule(t, store, appID, "deleted")
		sources := append([]int64{0, deleted}, scheduleIDs...)
		for range 60 {
			act := historyActivation{
				scheduleID: sources[rng.Intn(len(sources))],
				status:     activationStatuses[rng.Intn(len(activationStatuses))],
			}
			var scheduleID *int64
			if act.scheduleID != 0 {
				scheduleID = &act.scheduleID
			}
			if err := store.DB().QueryRow(`INSERT INTO schedule_activations
				(app_id, app_slug, schedule_id, schedule_name, action, target_generation, status, due_at)
				VALUES (?, 'history', ?, 'refresh', 'roll', 1, ?, ?) RETURNING id`,
				appID, scheduleID, act.status, historyStart).Scan(&act.id); err != nil {
				t.Fatal(err)
			}
			activations[appID] = append(activations[appID], act)
		}
		if _, err := store.DB().Exec(`DELETE FROM app_schedules WHERE id = ?`, deleted); err != nil {
			t.Fatal(err)
		}
	}

	fleet, err := store.ScheduleFreshness()
	if err != nil {
		t.Fatal(err)
	}
	if len(fleet) != 36 {
		t.Fatalf("%d schedules reported, want 36", len(fleet))
	}
	appOf := map[string]int64{}
	for i, appID := range appIDs {
		appOf[fmt.Sprintf("history-%d", i)] = appID
	}
	for _, got := range fleet {
		name := got.Slug + "/" + got.Name
		rows := runs[got.ScheduleID]
		byStart := func(statuses ...string) *historyRun {
			return newestRun(rows, statuses, func(a, b historyRun) bool {
				return a.started.After(b.started) || a.started.Equal(b.started) && a.id > b.id
			})
		}
		byID := func(statuses ...string) *historyRun {
			return newestRun(rows, statuses, func(a, b historyRun) bool { return a.id > b.id })
		}

		last := byStart(statuses...)
		if (last == nil) != (got.LastRunID == nil) || last != nil && (*got.LastRunID != last.id || got.LastRunStatus != last.status) {
			t.Errorf("%s: last run %v %q, want %+v", name, got.LastRunID, got.LastRunStatus, last)
		}
		active := byStart("running")
		if (active == nil) != (got.ActiveRunID == nil) || active != nil && *got.ActiveRunID != active.id {
			t.Errorf("%s: active run %v, want %+v", name, got.ActiveRunID, active)
		}
		sameFinish(t, name+": last success", got.LastSuccessAt, byStart("succeeded"))
		sameFinish(t, name+": last failure", got.LastFailureAt, byID("failed", "timed_out"))
		sameFinish(t, name+": last interruption", got.LastInterruptedAt, byID("interrupted"))

		failures, lastOK := 0, byID("succeeded")
		for _, run := range rows {
			if (run.status == "failed" || run.status == "timed_out") && (lastOK == nil || run.id > lastOK.id) {
				failures++
			}
		}
		if got.ConsecutiveFailures != failures {
			t.Errorf("%s: %d consecutive failures, want %d", name, got.ConsecutiveFailures, failures)
		}

		ended := func(r historyRun) time.Time {
			if r.finished != nil {
				return *r.finished
			}
			return r.started
		}
		var publications []historyRun
		for _, run := range rows {
			if run.publishes {
				publications = append(publications, run)
			}
		}
		latest := newestRun(publications, []string{"succeeded", "failed", "timed_out", "interrupted", "cancelled"},
			func(a, b historyRun) bool {
				return ended(a).After(ended(b)) || ended(a).Equal(ended(b)) && a.id > b.id
			})
		refresh := ""
		if latest != nil {
			refresh = db.DataRefreshFailed
			if latest.status == "succeeded" {
				refresh = db.DataRefreshOK
			}
		}
		if got.DataRefresh != refresh {
			t.Errorf("%s: data refresh %q, want %q (%+v)", name, got.DataRefresh, refresh, latest)
		}

		activation := ""
		if act := relevantActivation(activations[appOf[got.Slug]], got.ScheduleID); act != nil {
			activation = act.status
		}
		if got.ActivationStatus != activation {
			t.Errorf("%s: activation %q, want %q", name, got.ActivationStatus, activation)
		}
	}

	for _, appID := range appIDs {
		var want []int64
		seen := map[int64]bool{}
		for _, act := range activations[appID] {
			if act.scheduleID == 0 {
				want = append(want, act.id)
			} else if !seen[act.scheduleID] {
				seen[act.scheduleID] = true
				want = append(want, relevantActivation(activations[appID], act.scheduleID).id)
			}
		}
		slices.Sort(want)
		slices.Reverse(want)
		list, err := store.LatestScheduleActivationsByApp(appID)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, act := range list {
			got = append(got, act.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("app %d: latest activations %v, want %v", appID, got, want)
		}
	}
}

func newestRun(rows []historyRun, statuses []string, newer func(a, b historyRun) bool) *historyRun {
	var best *historyRun
	for i := range rows {
		if slices.Contains(statuses, rows[i].status) && (best == nil || newer(rows[i], *best)) {
			best = &rows[i]
		}
	}
	return best
}

func relevantActivation(rows []historyActivation, scheduleID int64) *historyActivation {
	busy := func(a historyActivation) bool { return a.status == "running" || a.status == "repairing" }
	var best *historyActivation
	for i, act := range rows {
		if act.scheduleID != scheduleID {
			continue
		}
		if best == nil || busy(act) && !busy(*best) || busy(act) == busy(*best) && act.id > best.id {
			best = &rows[i]
		}
	}
	return best
}

func sameFinish(t *testing.T, what string, got *time.Time, run *historyRun) {
	t.Helper()
	var want *time.Time
	if run != nil {
		want = run.finished
	}
	if (got == nil) != (want == nil) || got != nil && !got.Equal(*want) {
		t.Errorf("%s: %v, want %v (%+v)", what, got, want, run)
	}
}

func TestLatestAutoscaleEventForSlugsMatchesTheRows(t *testing.T) {
	store := newScheduleStore(t)
	rng := rand.New(rand.NewSource(2))
	type event struct {
		id      int64
		created time.Time
	}
	want := map[string]event{}
	slugs := []string{"none"}
	for i := range 20 {
		slugs = append(slugs, fmt.Sprintf("app-%02d", i))
	}
	actions := []string{"autoscale_scale_up", "autoscale_scale_down", "deploy"}
	for range 300 {
		slug, action := slugs[1+rng.Intn(20)], actions[rng.Intn(3)]
		kind := []string{"app", "app", "app", "worker"}[rng.Intn(4)]
		ev := event{created: historyStart.Add(time.Duration(rng.Intn(6)) * time.Hour)}
		if err := store.DB().QueryRow(`INSERT INTO audit_events (action, resource_type, resource_id, created_at)
			VALUES (?, ?, ?, ?) RETURNING id`, action, kind, slug, ev.created).Scan(&ev.id); err != nil {
			t.Fatal(err)
		}
		if action == "deploy" || kind != "app" {
			continue
		}
		if best, ok := want[slug]; !ok || !ev.created.Before(best.created) {
			want[slug] = ev
		}
	}
	got, err := store.LatestAutoscaleEventForSlugs(slugs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Errorf("%d apps have an event, want %d", len(got), len(want))
	}
	for slug, ev := range want {
		if got[slug].ID != ev.id {
			t.Errorf("%s: event %d, want %d", slug, got[slug].ID, ev.id)
		}
		single, ok, err := store.LatestAutoscaleEvent(slug)
		if err != nil || !ok || single.ID != ev.id {
			t.Errorf("%s alone: event %d %v %v, want %d", slug, single.ID, ok, err, ev.id)
		}
	}
}

// wholeHistoryRead reports the plan steps that read the runs or activations of
// a schedule, or the events of an app, in full. A step may seek one status or
// use an index made for the question, but not visit rows only to sort or reject
// them.
func wholeHistoryRead(plan string) []string {
	history := regexp.MustCompile(`^(SCAN|SEARCH) (schedule_runs|r|fr|ok|schedule_activations|active|a|audit_events|ae)\b`)
	lines := strings.Split(plan, "\n")
	var bad []string
	for i, line := range lines {
		if !history.MatchString(line) || strings.Contains(line, "sqlite_autoindex_apps") {
			continue
		}
		sorted := i+1 < len(lines) && lines[i+1] == "USE TEMP B-TREE FOR ORDER BY"
		var ok bool
		switch {
		case strings.HasPrefix(line, "SCAN"):
		case strings.Contains(line, "INTEGER PRIMARY KEY"), strings.Contains(line, "(schedule_run_id=?)"):
			ok = true // one row; a sort that follows is over the rows of the outer steps
		case sorted:
		case strings.Contains(line, "idx_schedule_runs_schedule"):
			ok = strings.Contains(line, "(schedule_id=?)") // newest first
		case strings.Contains(line, "idx_schedule_runs_unsuccessful"):
			ok = strings.Contains(line, "status=?")
		case strings.Contains(line, "idx_audit_resource_lookup"):
			ok = strings.Contains(line, "resource_id=? AND action=?")
		case strings.Contains(line, "idx_schedule_activations_schedule"):
			ok = strings.Contains(line, "COVERING INDEX")
		default:
			ok = regexp.MustCompile(`idx_schedule_(runs_(succeeded|succeeded_id|running|publishing)|activations_active)\b`).MatchString(line)
		}
		if !ok {
			bad = append(bad, line)
		}
	}
	return bad
}

// History is kept until a retention count is set, so a lookup that reads all of
// it gets slower for as long as the server runs. The planner chooses by its
// statistics, which every server collects at startup and then hourly, so the
// plans are checked without statistics and with those of a skewed history.
func TestHistoryLookupsDoNotReadTheWholeHistory(t *testing.T) {
	t.Parallel()
	dbtest.SkipIfPostgres(t)
	store := newScheduleStore(t)
	appID := newScheduleAppFixture(t, store, "history")
	other := newScheduleAppFixture(t, store, "other")
	first := createHistorySchedule(t, store, appID, "first")
	for i := range 8 {
		createHistorySchedule(t, store, other, fmt.Sprintf("s%d", i))
	}

	check := func(t *testing.T) {
		t.Helper()
		lookups := []struct {
			name string
			run  func() error
			args []any
		}{
			{"fleet freshness", func() error { _, err := store.ScheduleFreshness(); return err }, nil},
			{"app freshness", func() error { _, err := store.ScheduleFreshnessByApp(appID); return err }, []any{appID}},
			{"activations", func() error { _, err := store.LatestScheduleActivationsByApp(appID); return err }, []any{appID, appID, appID}},
			{"compatibility", func() error { _, err := store.ProducerCompatibilityForApps([]int64{appID, other}); return err }, []any{appID, other}},
			{"last success", func() error {
				_, err := store.LastSuccessfulRun(first)
				if errors.Is(err, db.ErrNotFound) {
					return nil
				}
				return err
			}, []any{first}},
			{"failed refreshes", func() error { _, err := store.FailedDataRefreshSchedules(appID); return err }, []any{appID}},
			{"autoscale events", func() error { _, err := store.LatestAutoscaleEventForSlugs([]string{"history", "other"}); return err }, []any{"history", "other"}},
			{"autoscale event", func() error { _, _, err := store.LatestAutoscaleEvent("history"); return err }, []any{"history"}},
		}
		for _, lookup := range lookups {
			plan := deploymentQueryPlan(t, store, lookup.run, lookup.args...)
			if bad := wholeHistoryRead(plan); len(bad) > 0 {
				t.Errorf("%s reads the whole history:\n  %s\nplan:\n%s", lookup.name, strings.Join(bad, "\n  "), plan)
			}
		}
	}

	t.Run("without statistics", check)

	execAll(t, store,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 4000)
		INSERT INTO schedule_runs (schedule_id, status, trigger, started_at, finished_at, publishes_data)
		SELECT sc.id, CASE WHEN i % 97 = 0 THEN 'failed' WHEN i % 400 = 1 THEN 'interrupted' ELSE 'succeeded' END,
		  'schedule', datetime('2026-01-01', '+' || (i*5) || ' minutes'), datetime('2026-01-01', '+' || (i*5+1) || ' minutes'), 1
		FROM n JOIN app_schedules sc`,
		`INSERT INTO schedule_runs (schedule_id, status, trigger, started_at, provenance_admission)
		SELECT MAX(id), 'running', 'schedule', '2026-02-01', 1 FROM app_schedules`,
		`INSERT INTO schedule_activations (app_id, app_slug, schedule_id, schedule_name, schedule_run_id, action, target_generation, status, due_at)
		SELECT sc.app_id, 'x', sc.id, sc.name, r.id, 'roll', 1, 'succeeded', '2026-01-01'
		FROM schedule_runs r JOIN app_schedules sc ON sc.id = r.schedule_id WHERE r.status = 'succeeded'`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 20000)
		INSERT INTO audit_events (action, resource_type, resource_id, created_at)
		SELECT CASE i % 3 WHEN 0 THEN 'autoscale_scale_up' WHEN 1 THEN 'autoscale_scale_down' ELSE 'deploy' END, 'app',
		  CASE WHEN i % 500 = 0 THEN 'other' ELSE 'history' END, datetime('2026-01-01', '+' || i || ' minutes') FROM n`,
		`ANALYZE`)
	t.Run("with statistics", check)

	execAll(t, store,
		`UPDATE schedule_runs SET status = CASE id % 3 WHEN 0 THEN 'timed_out' ELSE 'failed' END
		WHERE status = 'succeeded' AND id % 50 <> 0`,
		`ANALYZE`)
	t.Run("with statistics of runs that mostly fail", check)
}
