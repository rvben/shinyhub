package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// driftManifest declares one schedule that leans on every default and one that
// sets every key, so a default the deploy fills in is compared as stored.
const driftManifest = `[[schedule]]
name = "plain"
cron = "0 2 * * *"
cmd = "python plain.py"

[[schedule]]
name = "full"
cron = "15 3 * * 1"
cmd = "python full.py --all"
inputs = ["raw/*.csv"]
timeout_seconds = 120
overlap = "queue"
missed = "run_once"
deploy_trigger = "first_deploy"
timezone = "Europe/Amsterdam"
on_failure = "keep_serving"
disabled = true
`

type scheduleChangesReply struct {
	ScheduleChanges []struct {
		Name   string   `json:"name"`
		Action string   `json:"action"`
		Fields []string `json:"fields"`
	} `json:"schedule_changes"`
}

func editedSchedules(t *testing.T, srv *Server, token, slug, manifest string, ask bool) map[string][]string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"manifest": manifest, "app_type": "python", "schedule_edits": ask})
	if err != nil {
		t.Fatal(err)
	}
	rec := postDeployPreflight(t, srv, token, slug, string(body))
	if rec.Code != 200 {
		t.Fatalf("preflight status=%d body=%s", rec.Code, rec.Body.String())
	}
	var reply scheduleChangesReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	edited := map[string][]string{}
	for _, change := range reply.ScheduleChanges {
		if change.Action == "edited" {
			edited[change.Name] = change.Fields
		}
	}
	return edited
}

func TestDeployPreflight_ReportsSchedulesEditedOnTheServer(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "reporting", "stopped", 1)
	manifest, err := deploy.ParseManifest([]byte(driftManifest))
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Schedules) != 2 {
		t.Fatalf("parsed %d schedules, want 2", len(manifest.Schedules))
	}
	r := newAuthedManifestRequest(t, app.OwnerID, "POST", "/api/apps/reporting/deploy")
	if _, err := srv.applyManifestSchedules(r, app, manifestTestDeployment(app), manifest.Schedules); err != nil {
		t.Fatal(err)
	}

	// What the deploy just stored is not an edit.
	if edited := editedSchedules(t, srv, token, "reporting", driftManifest, true); len(edited) != 0 {
		t.Fatalf("freshly deployed schedules reported as edited: %v", edited)
	}

	schedules, err := store.ListSchedulesByApp(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, schedule := range schedules {
		ids[schedule.Name] = schedule.ID
	}
	cron, enabled, policy := "30 4 * * *", false, db.ScheduleOnFailureQuarantine
	if err := store.UpdateSchedule(ids["plain"], db.UpdateScheduleParams{CronExpr: &cron, Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSchedule(ids["full"], db.UpdateScheduleParams{OnFailure: &policy}); err != nil {
		t.Fatal(err)
	}
	// A schedule made on the server is not the bundle's to compare.
	if _, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "manual", CronExpr: "0 0 * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
	}); err != nil {
		t.Fatal(err)
	}

	want := map[string][]string{"plain": {"cron", "disabled"}, "full": {"on_failure"}}
	if edited := editedSchedules(t, srv, token, "reporting", driftManifest, true); !reflect.DeepEqual(edited, want) {
		t.Fatalf("edited schedules = %v, want %v", edited, want)
	}
	// A client that did not ask gets the reply it always got.
	if edited := editedSchedules(t, srv, token, "reporting", driftManifest, false); len(edited) != 0 {
		t.Fatalf("unrequested edit report: %v", edited)
	}

	// A declaration spelled cmd_json is named by that key.
	command := `["python","other.py"]`
	if err := store.UpdateSchedule(ids["plain"], db.UpdateScheduleParams{CommandJSON: &command}); err != nil {
		t.Fatal(err)
	}
	jsonSpelled := strings.Replace(driftManifest, `cmd = "python plain.py"`, `cmd_json = '["python","plain.py"]'`, 1)
	want["plain"] = []string{"cron", "cmd_json", "disabled"}
	if edited := editedSchedules(t, srv, token, "reporting", jsonSpelled, true); !reflect.DeepEqual(edited, want) {
		t.Fatalf("edited schedules = %v, want %v", edited, want)
	}
}

// A row from before schedules recorded their owner reads as manual. The
// serving bundle declaring its name is what makes it the bundle's.
func TestDeployPreflight_ReportsEditsOfSchedulesOwnedThroughTheServingBundle(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "reporting", "stopped", 1)
	manifest, err := deploy.ParseManifest([]byte(driftManifest))
	if err != nil {
		t.Fatal(err)
	}
	r := newAuthedManifestRequest(t, app.OwnerID, "POST", "/api/apps/reporting/deploy")
	if _, err := srv.applyManifestSchedules(r, app, manifestTestDeployment(app), manifest.Schedules); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE app_schedules SET managed_by = 'manual', enabled = 0 WHERE name = 'plain'`); err != nil {
		t.Fatal(err)
	}
	if edited := editedSchedules(t, srv, token, "reporting", driftManifest, true); len(edited) != 0 {
		t.Fatalf("a manual schedule with no serving declaration was compared: %v", edited)
	}
	serving, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serving.BundleDir, "shinyhub.toml"), []byte(driftManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"plain": {"disabled"}}
	if edited := editedSchedules(t, srv, token, "reporting", driftManifest, true); !reflect.DeepEqual(edited, want) {
		t.Fatalf("edited schedules = %v, want %v", edited, want)
	}
}
