package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// onFailureAPI drives the schedule endpoints of one app as its owner.
type onFailureAPI struct {
	srv   *api.Server
	store *db.Store
	token string
}

func newOnFailureAPI(t *testing.T) onFailureAPI {
	t.Helper()
	srv, store, _ := newManagerTestServer(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	token, _ := auth.IssueJWT(1, "owner", "developer", "test-secret")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "reports", Name: "Reports", OwnerID: 1}); err != nil {
		t.Fatal(err)
	}
	return onFailureAPI{srv: srv, store: store, token: token}
}

func (a onFailureAPI) do(t *testing.T, method, path string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	a.srv.Router().ServeHTTP(rec, authedRequest(t, method, "/api/apps/reports/schedules"+path, raw, a.token))
	return rec
}

// rollingSchedule publishes data through on_success=roll, which needs no
// deployment and starts no convergence run.
func rollingSchedule(extra map[string]any) map[string]any {
	body := map[string]any{
		"name": "refresh", "cron_expr": "0 5 * * *", "command": []string{"true"},
		"timeout_seconds": 60, "overlap_policy": "skip", "missed_policy": "skip",
		"on_success": "roll",
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

type onFailureSchedule struct {
	ID        int64  `json:"id"`
	OnFailure string `json:"on_failure"`
}

func decodeOnFailureSchedule(t *testing.T, rec *httptest.ResponseRecorder) onFailureSchedule {
	t.Helper()
	var s onFailureSchedule
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return s
}

func (a onFailureAPI) stored(t *testing.T, id int64) string {
	t.Helper()
	s, err := a.store.GetSchedule(id)
	if err != nil {
		t.Fatal(err)
	}
	return s.OnFailure
}

func TestScheduleOnFailure_CreateDefaultsToQuarantine(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := a.do(t, http.MethodPost, "", rollingSchedule(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeOnFailureSchedule(t, rec)
	if got.OnFailure != "quarantine" || a.stored(t, got.ID) != "quarantine" {
		t.Errorf("response on_failure = %q, stored = %q; want quarantine", got.OnFailure, a.stored(t, got.ID))
	}
}

func TestScheduleOnFailure_CreateKeepServing(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := a.do(t, http.MethodPost, "", rollingSchedule(map[string]any{"on_failure": "keep_serving"}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeOnFailureSchedule(t, rec)
	if got.OnFailure != "keep_serving" || a.stored(t, got.ID) != "keep_serving" {
		t.Fatalf("response on_failure = %q, stored = %q; want keep_serving", got.OnFailure, a.stored(t, got.ID))
	}

	// The list endpoint is what the CLI and the dashboard read.
	rec = a.do(t, http.MethodGet, "", nil)
	var list struct {
		Items []onFailureSchedule `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].OnFailure != "keep_serving" {
		t.Errorf("list = %s, want one schedule with on_failure keep_serving", rec.Body.String())
	}

	events, err := a.store.ListAuditEvents("schedule_create", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !strings.Contains(events[0].Detail, `"on_failure":"keep_serving"`) {
		t.Errorf("schedule_create audit = %+v, want the policy recorded", events)
	}
}

// The same body twice is one schedule; the same name with another policy is a
// different declaration and must not be reported as already present.
func TestScheduleOnFailure_CreateIdempotencyComparesThePolicy(t *testing.T) {
	a := newOnFailureAPI(t)
	body := rollingSchedule(map[string]any{"on_failure": "keep_serving"})
	if rec := a.do(t, http.MethodPost, "", body); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.do(t, http.MethodPost, "", body); rec.Code != http.StatusOK {
		t.Errorf("identical create = %d %s, want 200 unchanged", rec.Code, rec.Body.String())
	}
	if rec := a.do(t, http.MethodPost, "", rollingSchedule(nil)); rec.Code != http.StatusConflict {
		t.Errorf("create with another policy = %d %s, want 409", rec.Code, rec.Body.String())
	}
}

func TestScheduleOnFailure_CreateRejectsInvalid(t *testing.T) {
	a := newOnFailureAPI(t)
	for name, tc := range map[string]struct {
		body map[string]any
		want string
	}{
		"unknown value": {rollingSchedule(map[string]any{"on_failure": "ignore"}), "quarantine|keep_serving"},
		"schedule that publishes nothing": {rollingSchedule(map[string]any{"on_success": "none", "on_failure": "keep_serving"}),
			"keep_serving requires"},
	} {
		rec := a.do(t, http.MethodPost, "", tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want 400 containing %q", name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	schedules, err := a.store.ListSchedulesByApp(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(schedules) != 0 {
		t.Errorf("a rejected create stored %d schedules", len(schedules))
	}
}

func TestScheduleOnFailure_Patch(t *testing.T) {
	a := newOnFailureAPI(t)
	created := decodeOnFailureSchedule(t, a.do(t, http.MethodPost, "", rollingSchedule(nil)))
	path := fmt.Sprintf("/%d", created.ID)

	rec := a.do(t, http.MethodPatch, path, map[string]any{"on_failure": "keep_serving"})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch = %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeOnFailureSchedule(t, rec).OnFailure; got != "keep_serving" || a.stored(t, created.ID) != "keep_serving" {
		t.Fatalf("after patch: response %q, stored %q; want keep_serving", got, a.stored(t, created.ID))
	}
	events, err := a.store.ListAuditEvents("schedule_update", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !strings.Contains(events[0].Detail, `"on_failure":{"after":"keep_serving","before":"quarantine"}`) {
		t.Errorf("schedule_update audit = %+v, want the policy change recorded", events)
	}

	// An unrelated patch leaves the policy alone.
	if rec := a.do(t, http.MethodPatch, path, map[string]any{"timeout_seconds": 120}); rec.Code != http.StatusOK {
		t.Fatalf("unrelated patch = %d %s", rec.Code, rec.Body.String())
	}
	if got := a.stored(t, created.ID); got != "keep_serving" {
		t.Errorf("unrelated patch changed on_failure to %q", got)
	}

	if rec := a.do(t, http.MethodPatch, path, map[string]any{"on_failure": "ignore"}); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid patch = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if got := a.stored(t, created.ID); got != "keep_serving" {
		t.Errorf("rejected patch changed on_failure to %q", got)
	}
}

// keep_serving only means something while the schedule publishes data. A patch
// that makes it stop publishing drops the claim; one that also asks to keep it
// is contradictory and is refused.
func TestScheduleOnFailure_PatchThatStopsPublishing(t *testing.T) {
	a := newOnFailureAPI(t)
	created := decodeOnFailureSchedule(t, a.do(t, http.MethodPost, "", rollingSchedule(map[string]any{"on_failure": "keep_serving"})))
	path := fmt.Sprintf("/%d", created.ID)

	rec := a.do(t, http.MethodPatch, path, map[string]any{"on_success": "none", "on_failure": "keep_serving"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "keep_serving requires") {
		t.Errorf("contradictory patch = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if got := a.stored(t, created.ID); got != "keep_serving" {
		t.Fatalf("rejected patch changed on_failure to %q", got)
	}

	rec = a.do(t, http.MethodPatch, path, map[string]any{"on_success": "none"})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch = %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeOnFailureSchedule(t, rec).OnFailure; got != "quarantine" || a.stored(t, created.ID) != "quarantine" {
		t.Errorf("after the schedule stopped publishing: response %q, stored %q; want quarantine", got, a.stored(t, created.ID))
	}
}

func TestServerInfo_AdvertisesScheduleOnFailure(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := httptest.NewRecorder()
	a.srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/server-info", nil))
	var info struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Capabilities["schedule_on_failure"] != true {
		t.Errorf("capabilities = %v, want schedule_on_failure true", info.Capabilities)
	}
}

// The app detail names the schedules behind a failed refresh, and an app whose
// refreshes are fine gets an empty list rather than a missing field.
func TestAppDetail_ListsFailedDataRefreshSchedules(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := a.do(t, http.MethodPost, "", rollingSchedule(map[string]any{"on_failure": "keep_serving"}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	schedule := decodeOnFailureSchedule(t, rec)

	failed := func() []any {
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
		names, ok := body["data_refresh_failed_schedules"].([]any)
		if !ok {
			t.Fatalf("data_refresh_failed_schedules = %#v, want an array", body["data_refresh_failed_schedules"])
		}
		return names
	}
	if names := failed(); len(names) != 0 {
		t.Fatalf("before any run: %v, want none", names)
	}

	runID, err := a.store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedule.ID, Status: "running", Trigger: "schedule", StartedAt: time.Now().UTC(),
		OnSuccess: "roll", RollFallback: "defer", OnFailure: "keep_serving", PublishesData: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
		RunID: runID, Status: "failed", FinishedAt: time.Now().UTC(), DataWriteAttempted: true,
	}); err != nil {
		t.Fatal(err)
	}
	if names := failed(); len(names) != 1 || names[0] != "refresh" {
		t.Fatalf("after a failed refresh: %v, want [refresh]", names)
	}
}

// The schedule list and the fleet status carry the server's per-schedule
// data_refresh, which the CLI DATA column and the dashboard render.
func TestScheduleEndpoints_ReportDataRefresh(t *testing.T) {
	a := newOnFailureAPI(t)
	rec := a.do(t, http.MethodPost, "", rollingSchedule(map[string]any{"on_failure": "keep_serving"}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	schedule := decodeOnFailureSchedule(t, rec)

	hash, _ := testHashPassword("pass")
	if err := a.store.CreateUser(db.CreateUserParams{Username: "ops", PasswordHash: hash, Role: "operator"}); err != nil {
		t.Fatal(err)
	}
	operator, _ := auth.IssueJWT(2, "ops", "operator", "test-secret")
	get := func(path, token string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		a.srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, path, nil, token))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	first := func(body map[string]any, key string) map[string]any {
		t.Helper()
		items, _ := body[key].([]any)
		if len(items) != 1 {
			t.Fatalf("%s = %#v, want one schedule", key, body[key])
		}
		item, _ := items[0].(map[string]any)
		return item
	}
	refresh := func() (list, status any) {
		t.Helper()
		list = first(get("/api/apps/reports/schedules", a.token), "items")["data_refresh"]
		status = first(get("/api/fleet/schedules/status", operator), "items")["data_refresh"]
		return
	}
	finish := func(status string) {
		t.Helper()
		runID, err := a.store.InsertScheduleRun(db.InsertScheduleRunParams{
			ScheduleID: schedule.ID, Status: "running", Trigger: "schedule", StartedAt: time.Now().UTC(),
			OnSuccess: "roll", RollFallback: "defer", OnFailure: "keep_serving", PublishesData: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.store.CompleteScheduleRun(db.CompleteScheduleRunParams{
			RunID: runID, Status: status, FinishedAt: time.Now().UTC(), DataWriteAttempted: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	if list, status := refresh(); list != "" || status != "" {
		t.Fatalf("before any run: list=%#v status=%#v, want empty strings", list, status)
	}
	finish("cancelled")
	if list, status := refresh(); list != "failed" || status != "failed" {
		t.Fatalf("after a cancelled refresh: list=%#v status=%#v, want failed", list, status)
	}
}
