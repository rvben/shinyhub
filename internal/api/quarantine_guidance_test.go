package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// restartRejection restarts the app through the API and returns the refusal.
func (a onFailureAPI) restartRejection(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	a.srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodPost, "/api/apps/reports/restart", nil, a.token))
	if rec.Code < 400 {
		t.Fatalf("restart of a quarantined app = %d %s, want a refusal", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error == "" {
		t.Fatalf("restart refusal = %s, want an error message", rec.Body.String())
	}
	return body.Error
}

// failProducerRun records a failed data-publishing run of the schedule under
// the policy and trigger given, after it attempted a write.
func (a onFailureAPI) failProducerRun(t *testing.T, scheduleID int64, trigger, onFailure string) {
	t.Helper()
	runID, err := a.store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleID, Status: "running", Trigger: trigger, StartedAt: time.Now().UTC(),
		OnSuccess: "roll", RollFallback: "defer", OnFailure: onFailure, PublishesData: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
		RunID: runID, Status: "failed", FinishedAt: time.Now().UTC(), DataWriteAttempted: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func (a onFailureAPI) appDetail(t *testing.T) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	a.srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/apps/reports", nil, a.token))
	if rec.Code != http.StatusOK {
		t.Fatalf("app detail = %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// A cron failure under the default policy is the quarantine a keep_serving
// declaration would have prevented, so the detail reply names the schedule and
// the start guard tells the operator about the policy next to the rerun.
func TestQuarantineGuidance_NamesKeepServingForACronFailure(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := a.do(t, http.MethodPost, "", rollingSchedule(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	schedule := decodeOnFailureSchedule(t, rec)

	if names, ok := a.appDetail(t)["producer_repair_avoidable_schedules"].([]any); !ok || len(names) != 0 {
		t.Fatalf("before any run: %#v, want an empty array", a.appDetail(t)["producer_repair_avoidable_schedules"])
	}
	a.failProducerRun(t, schedule.ID, "schedule", "quarantine")

	names, _ := a.appDetail(t)["producer_repair_avoidable_schedules"].([]any)
	if len(names) != 1 || names[0] != "refresh" {
		t.Fatalf("producer_repair_avoidable_schedules = %v, want [refresh]", names)
	}
	guard := a.restartRejection(t)
	for _, want := range []string{
		"shinyhub schedule run reports refresh --follow",
		`declare on_failure = "keep_serving" on refresh if the job publishes atomically`,
	} {
		if !strings.Contains(guard, want) {
			t.Errorf("guard = %q, missing %q", guard, want)
		}
	}

	rec = a.do(t, http.MethodGet, "", nil)
	var list struct {
		Schedules []struct {
			Name      string `json:"name"`
			Required  bool   `json:"producer_repair_required"`
			Avoidable bool   `json:"producer_repair_avoidable"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Schedules) != 1 || !list.Schedules[0].Required || !list.Schedules[0].Avoidable {
		t.Fatalf("schedule list = %s, want refresh in avoidable repair", rec.Body.String())
	}
}

// A deploy-triggered run quarantines under either policy, so recommending
// keep_serving for it would promise something the declaration cannot deliver.
func TestQuarantineGuidance_SilentForADeployRun(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := a.do(t, http.MethodPost, "", rollingSchedule(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	schedule := decodeOnFailureSchedule(t, rec)
	a.failProducerRun(t, schedule.ID, "deploy", "quarantine")

	body := a.appDetail(t)
	if names, _ := body["producer_repair_schedules"].([]any); len(names) != 1 {
		t.Fatalf("producer_repair_schedules = %v, want the failed schedule", body["producer_repair_schedules"])
	}
	if names, ok := body["producer_repair_avoidable_schedules"].([]any); !ok || len(names) != 0 {
		t.Fatalf("producer_repair_avoidable_schedules = %#v, want an empty array", body["producer_repair_avoidable_schedules"])
	}
	guard := a.restartRejection(t)
	if !strings.Contains(guard, "shinyhub schedule run reports refresh --follow") {
		t.Fatalf("guard = %q, want the rerun", guard)
	}
	if strings.Contains(guard, "keep_serving") {
		t.Fatalf("guard = %q, must not recommend keep_serving for a deploy run", guard)
	}
}

// A quarantine whose cause was never recorded has no answer to "would
// keep_serving have helped", and the API must not present one: the schedule
// list and the fleet status both carry null, never false or a missing field.
func TestQuarantineGuidance_UnknownCauseIsNotReportedAsFalse(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := a.do(t, http.MethodPost, "", rollingSchedule(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	schedule := decodeOnFailureSchedule(t, rec)
	a.failProducerRun(t, schedule.ID, "schedule", "quarantine")
	if _, err := a.store.DB().Exec(`UPDATE schedule_data_uncertainty SET avoidable = NULL WHERE schedule_id = ?`, schedule.ID); err != nil {
		t.Fatal(err)
	}

	if names, _ := a.appDetail(t)["producer_repair_avoidable_schedules"].([]any); len(names) != 0 {
		t.Fatalf("producer_repair_avoidable_schedules = %v, want none for an unknown cause", names)
	}
	hash, _ := testHashPassword("pass")
	if err := a.store.CreateUser(db.CreateUserParams{Username: "ops", PasswordHash: hash, Role: "operator"}); err != nil {
		t.Fatal(err)
	}
	ops, _ := auth.IssueJWT(2, "ops", "operator", "test-secret")
	for _, c := range []struct {
		path  string
		token string
	}{
		{"/api/apps/reports/schedules", a.token},
		{"/api/fleet/schedules/status?slug=reports", ops},
	} {
		rec := httptest.NewRecorder()
		a.srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, c.path, nil, c.token))
		var list struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Items) != 1 {
			t.Fatalf("%s = %d %s, want one item", c.path, rec.Code, rec.Body.String())
		}
		item := list.Items[0]
		if item["producer_repair_required"] != true {
			t.Fatalf("%s: producer_repair_required = %v, want true", c.path, item["producer_repair_required"])
		}
		value, present := item["producer_repair_avoidable"]
		if !present || value != nil {
			t.Errorf("%s: producer_repair_avoidable present=%v value=%v, want an explicit null", c.path, present, value)
		}
	}
}
