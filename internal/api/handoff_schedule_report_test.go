package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/deploy"
)

// A handoff commits the declared schedules with its cutover, on a different path
// from a stop-first deploy. Both must tell the deployer and the audit log which
// schedules were created, updated and retired.
func TestDeploy_HandoffReportsSchedules(t *testing.T) {
	const settings = "[app]\nreplicas = 1\nmemory_limit_mb = 16\n[app.worker]\nisolation = \"multiplex\"\n"
	schedule := func(name, extra string) string {
		return fmt.Sprintf("[[schedule]]\nname = %q\ncron = \"0 5 * * *\"\ncmd = \"true\"\n%s", name, extra)
	}
	srv, store, token, runtime := newManifestE2EServerWithJobs(t)
	defer srv.Close()
	armAppSessionHold(runtime)
	zeroFloor := 0
	srv.cfg.Server.MinAvailableMemoryMB = &zeroFloor
	srv.SetAvailableMemoryForTest(func() (int, error) { return 1024, nil })
	app := createGenerationTestApp(t, store, "handoff-report", 1, 16)
	handoff := false
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		handoff = p.GenerationScoped
		return deploy.Run(p)
	})
	upload := func(source, manifest string) []ManifestScheduleResult {
		t.Helper()
		body, contentType := buildMultiFileBundleUpload(t, map[string]string{"app.py": source, "shinyhub.toml": manifest})
		req := httptest.NewRequest(http.MethodPost, "/api/apps/"+app.Slug+"/deploy", body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
		}
		var response struct {
			Manifest struct {
				Schedules []ManifestScheduleResult `json:"schedules"`
			} `json:"manifest"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Manifest.Schedules
	}

	// An unchanged producer is already satisfied, so it does not block a handoff.
	producer := schedule("producer", "deploy_trigger = \"first_deploy\"\n")
	upload("print('app') # v1", settings+producer+schedule("kept", "")+schedule("dropped", ""))
	if handoff {
		t.Fatal("first deploy ran as a handoff")
	}
	var before int64
	if err := store.DB().QueryRow(`SELECT COALESCE(MAX(id), 0) FROM audit_events`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	results := upload("print('app') # v2", settings+schedule("added", "timezone = \"Europe/Amsterdam\"\n")+
		producer+schedule("kept", ""))
	if !handoff {
		t.Fatal("second deploy did not run as a handoff")
	}

	var got, want, audited []string
	for _, result := range results {
		got = append(got, result.Name+" "+result.Action)
		if id := scheduleIDByName(t, store, app.ID, result.Name); result.ScheduleID != id {
			t.Errorf("%s: schedule_id = %d, want %d", result.Name, result.ScheduleID, id)
		}
		action := map[string]string{"created": "schedule_create", "updated": "schedule_update", "retired": "schedule_retire"}[result.Action]
		want = append(want, fmt.Sprintf("%s %d", action, result.ScheduleID))
	}
	if expected := []string{"added created", "producer updated", "kept updated", "dropped retired"}; !reflect.DeepEqual(got, expected) {
		t.Fatalf("manifest.schedules = %v, want %v", got, expected)
	}
	rows, err := store.DB().Query(`SELECT action, resource_id, detail FROM audit_events WHERE id > ? AND resource_type = 'schedule' AND action IN ('schedule_create','schedule_update','schedule_retire') ORDER BY id`, before)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var action, id, detail string
		if err := rows.Scan(&action, &id, &detail); err != nil {
			t.Fatal(err)
		}
		audited = append(audited, action+" "+id)
		if len(audited) == 1 && !strings.Contains(detail, "Europe/Amsterdam") {
			t.Errorf("audit detail %s does not name the declared timezone", detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(audited, want) {
		t.Fatalf("audit events = %v, want %v", audited, want)
	}
}
