package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const onFailureCapableServer = `{"version":"v0.27.0","protocol_version":2,"capabilities":{"schedule_on_failure":true}}`

func TestScheduleAdd_OnFailureIsSentAfterTheCapabilityProbe(t *testing.T) {
	_, reqs := setupCLITestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/server-info":
			fmt.Fprint(w, onFailureCapableServer)
		case "/api/apps/reports/schedules":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":7,"name":"refresh"}`)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	cmd := newScheduleAddCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"reports", "--name", "refresh", "--cron", "0 5 * * *", "--cmd", "true",
		"--on-success", "roll", "--on-failure", "keep_serving"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(*reqs) != 2 || (*reqs)[0].Path != "/api/server-info" {
		t.Fatalf("requests = %+v, want the capability probe then the create", *reqs)
	}
	var body map[string]any
	if err := json.Unmarshal((*reqs)[1].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["on_failure"] != "keep_serving" {
		t.Errorf("on_failure in body = %v, want keep_serving", body["on_failure"])
	}
}

// Without the flag the field is left out entirely, so the command still works
// against a server that rejects fields it does not know.
func TestScheduleAdd_OnFailureIsOmittedUnlessAsked(t *testing.T) {
	_, reqs := setupCLITestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/apps/reports/schedules" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":7,"name":"refresh"}`)
	})

	cmd := newScheduleAddCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"reports", "--name", "refresh", "--cron", "0 5 * * *", "--cmd", "true"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(*reqs) != 1 {
		t.Fatalf("requests = %+v, want only the create", *reqs)
	}
	var body map[string]any
	if err := json.Unmarshal((*reqs)[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if _, sent := body["on_failure"]; sent {
		t.Errorf("on_failure sent without --on-failure: %v", body["on_failure"])
	}
}

func TestScheduleOnFailure_RejectsServerWithoutTheCapability(t *testing.T) {
	for name, run := range map[string]func() error{
		"add": func() error {
			cmd := newScheduleAddCmd()
			cmd.SetArgs([]string{"reports", "--name", "refresh", "--cron", "0 5 * * *", "--cmd", "true",
				"--on-success", "roll", "--on-failure", "keep_serving"})
			return cmd.Execute()
		},
		"update": func() error {
			cmd := newScheduleUpdateCmd()
			cmd.SetArgs([]string{"reports", "refresh", "--on-failure", "keep_serving"})
			return cmd.Execute()
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, reqs := setupCLITestHandler(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/server-info" {
					t.Fatalf("unsupported server must not receive a schedule lookup or mutation: %s %s", r.Method, r.URL.Path)
				}
				fmt.Fprint(w, `{"version":"v0.26.2","protocol_version":2,"capabilities":{"schedule_deploy_convergence":true}}`)
			})
			err := run()
			if err == nil || !strings.Contains(err.Error(), "does not support --on-failure=keep_serving") ||
				!strings.Contains(err.Error(), "upgrade the ShinyHub server") {
				t.Fatalf("error = %v, want an actionable unsupported-capability error", err)
			}
			if kind, _ := classify(err); kind != KindValidation {
				t.Errorf("error kind = %v, want validation", kind)
			}
			if len(*reqs) != 1 {
				t.Fatalf("requests = %+v, want only the read-only capability probe", *reqs)
			}
		})
	}
}

func TestScheduleUpdate_SendsOnFailure(t *testing.T) {
	_, reqs := setupCLITestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/server-info":
			fmt.Fprint(w, onFailureCapableServer)
		case r.Method == http.MethodGet && r.URL.Path == "/api/apps/reports/schedules":
			fmt.Fprint(w, `{"items":[{"id":7,"name":"refresh","on_success":"roll","on_failure":"quarantine"}],"total":1}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/apps/reports/schedules/7":
			fmt.Fprint(w, `{"id":7,"name":"refresh","on_failure":"keep_serving"}`)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})

	cmd := newScheduleUpdateCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"reports", "refresh", "--on-failure", "keep_serving"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	var patch map[string]any
	for _, req := range *reqs {
		if req.Method == http.MethodPatch {
			if err := json.Unmarshal(req.Body, &patch); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(patch) != 1 || patch["on_failure"] != "keep_serving" {
		t.Errorf("patch body = %v, want only on_failure=keep_serving", patch)
	}
}

// The DATA cell must not call data "ready" when the latest refresh failed
// without requiring repair: the app serves older data. The server computes
// data_refresh from the latest finished publishing run, so the cell follows it
// whatever the run's status or the schedule's current policy.
func TestScheduleDataState(t *testing.T) {
	for _, tc := range []struct {
		name string
		item map[string]any
		want string
	}{
		{"no data role", map[string]any{"deploy_trigger": "never", "on_failure": "quarantine", "data_refresh": ""}, "-"},
		{"repair required", map[string]any{"producer_repair_required": true, "deploy_trigger": "bundle_change", "data_refresh": "failed"}, "repair"},
		{"ready", map[string]any{"deploy_trigger": "bundle_change", "deploy_trigger_satisfied": true, "data_refresh": "ok"}, "ready"},
		{"needs run", map[string]any{"deploy_trigger": "bundle_change", "deploy_trigger_satisfied": false}, "needs run"},
		{"refresh failed before the deploy obligation was ever met", map[string]any{"deploy_trigger": "first_deploy", "deploy_trigger_satisfied": false, "on_failure": "keep_serving", "data_refresh": "failed"}, "needs run"},
		{"refresh failed, deploy trigger proven", map[string]any{"deploy_trigger": "bundle_change", "deploy_trigger_satisfied": true, "on_failure": "keep_serving", "data_refresh": "failed"}, "previous"},
		{"refresh failed, roll only", map[string]any{"deploy_trigger": "never", "on_failure": "keep_serving", "data_refresh": "failed"}, "previous"},
		{"cancelled refresh reported by the server", map[string]any{"deploy_trigger": "never", "on_failure": "keep_serving", "last_run_status": "cancelled", "data_refresh": "failed"}, "previous"},
		{"policy edited back after a keep_serving failure", map[string]any{"deploy_trigger": "bundle_change", "deploy_trigger_satisfied": true, "on_failure": "quarantine", "data_refresh": "failed"}, "previous"},
		{"a later non-publishing failure does not hide good data", map[string]any{"deploy_trigger": "bundle_change", "deploy_trigger_satisfied": true, "on_failure": "keep_serving", "last_run_status": "failed", "data_refresh": "ok"}, "ready"},
	} {
		if got := scheduleDataState(tc.item).text; got != tc.want {
			t.Errorf("%s: DATA = %q, want %q", tc.name, got, tc.want)
		}
	}
}
