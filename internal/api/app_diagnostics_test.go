package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

// Crash diagnostics end with the app's log tail. Every endpoint that reports
// them to people who may see an app but not read its logs has to leave the text
// out, and has to keep it for the people who manage the app.
func TestCrashDiagnosticsAreForManagers(t *testing.T) {
	srv, store := newTestServer(t)
	const logLine = "connecting with key s3cret-value"
	ownerID, owner := mkUser(t, store, "owner", "developer")
	managerID, manager := mkUser(t, store, "manager", "viewer")
	memberID, member := mkUser(t, store, "member", "developer")
	_, outsider := mkUser(t, store, "outsider", "viewer")
	_, operator := mkUser(t, store, "operator", "operator")

	if _, err := store.CreateApp(db.CreateAppParams{Slug: "down", Name: "down", OwnerID: ownerID, Access: "shared"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("down")
	if err != nil {
		t.Fatal(err)
	}
	for id, role := range map[int64]string{managerID: "manager", memberID: "viewer"} {
		if err := store.GrantAppAccessWithRole("down", id, role); err != nil {
			t.Fatal(err)
		}
	}
	diagnostic := "health check failed\n\n" + logLine
	if err := store.MarkAppCrashed("down", diagnostic); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordReplicaCrash(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Reason: diagnostic}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.DB().Exec(`UPDATE apps SET last_redeploy_seq = 1, last_redeploy_outcome = 'failed', last_redeploy_reason = ?, last_redeploy_at = 1 WHERE id = ?`, "resize "+logLine, app.ID); err != nil {
		t.Fatal(err)
	}
	failed, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FailDeploymentWithReason(failed.ID, "dependency build failed: "+logLine); err != nil {
		t.Fatal(err)
	}

	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "0 5 * * *", CommandJSON: `["python","refresh.py"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip", OnSuccess: "roll",
	})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{ScheduleID: scheduleID, Status: "succeeded", Trigger: "schedule", StartedAt: time.Now(), OnSuccess: "roll"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO schedule_activations
		(app_id, app_slug, schedule_id, schedule_name, schedule_run_id, action, target_generation, status, phase, due_at, last_error, defer_reason)
		VALUES (?, 'down', ?, 'refresh', ?, 'roll', 1, 'repairing', 'recovering', ?, ?, ?)`,
		app.ID, scheduleID, runID, time.Now().UTC().Add(time.Hour), "boot replacement 0: "+logLine, "retry: "+logLine); err != nil {
		t.Fatal(err)
	}

	marker := "fleet:prod"
	if err := store.SetAppManagedBy("down", &marker); err != nil {
		t.Fatal(err)
	}
	registerFleetStateRun(t, srv.Router(), operator)
	req := authedRequest(t, http.MethodPut, "/api/apps/down/fleet-state", []byte(`{"status":"incomplete","desired_content_digest":"sha256:x","declaration":[],"error":"deploy failed: `+logLine+`"}`), operator)
	req.Header.Set("X-Shinyhub-Run-Id", fleetStateRunID)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("record fleet state = %d %s", rec.Code, rec.Body)
	}

	// Nothing but the text goes missing: a reader still learns what is wrong.
	schedules := "/api/apps/down/schedules"
	runs := fmt.Sprintf("%s/%d/runs", schedules, scheduleID)
	for path, visible := range map[string]string{
		"/api/apps": `"crashed"`, "/api/apps/down": `"crashed"`,
		"/api/apps/down/metrics": `"crashed"`, "/api/apps/metrics": `"crashed"`,
		"/api/apps/down/deployments": `"failed"`,
		schedules:                    `"repairing"`, runs: `"repairing"`, fmt.Sprintf("%s/%d", runs, runID): `"repairing"`,
	} {
		for _, caller := range []struct {
			name, token string
			manages     bool
		}{
			{"owner", owner, true},
			{"app manager", manager, true},
			{"operator", operator, true},
			{"viewer member", member, false},
			{"unrelated user", outsider, false},
		} {
			if caller.name == "unrelated user" && strings.HasPrefix(path, schedules) {
				continue // schedules are for people with a role on the app
			}
			rec := do(t, srv, http.MethodGet, path, caller.token, nil)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, visible) {
				t.Fatalf("%s GET %s = %d %s", caller.name, path, rec.Code, body)
			}
			if got := strings.Contains(body, logLine); got != caller.manages {
				t.Errorf("%s GET %s shows the log text = %v, want %v", caller.name, path, got, caller.manages)
			}
		}
	}
}
