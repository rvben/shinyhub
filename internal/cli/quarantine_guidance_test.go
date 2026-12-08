package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const keepServingAdvice = `declare on_failure = "keep_serving" on rebuild to keep the app serving after a failed cron or manual run, if the job publishes atomically`

// apps show adds the policy that would have kept the app serving only for the
// schedules the server reports it for. A deploy-run quarantine, or a server
// that does not report the field, gets the repair command alone.
func TestAppsShow_NamesKeepServingOnlyWhereItApplies(t *testing.T) {
	_, _, setResp := setupCLITest(t)
	const base = `"app":{"slug":"demo","name":"Demo","owner_id":1,"access":"private","status":"failed","replicas":1},"replicas_status":[],"compatibility_quarantined":true,"producer_repair_required":true,"producer_repair_schedules":["rebuild"]`

	setResp(200, `{`+base+`,"producer_repair_avoidable_schedules":["rebuild"]}`)
	out, err := execCLI(t, "apps", "show", "demo", "-o", "table")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  Repair: shinyhub schedule run demo rebuild --follow\n",
		"  Avoid:  " + keepServingAdvice + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("apps show missing %q:\n%s", want, out)
		}
	}

	for name, body := range map[string]string{
		"none avoidable":   `{` + base + `,"producer_repair_avoidable_schedules":[]}`,
		"field unreported": `{` + base + `}`,
	} {
		setResp(200, body)
		out, err := execCLI(t, "apps", "show", "demo", "-o", "table")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "  Repair: shinyhub schedule run demo rebuild --follow\n") {
			t.Fatalf("%s: repair line missing:\n%s", name, out)
		}
		if strings.Contains(out, "keep_serving") || strings.Contains(out, "Avoid:") {
			t.Fatalf("%s: must not recommend keep_serving:\n%s", name, out)
		}
	}
}

func TestPlanQuarantineWarningNamesKeepServingOnlyWhereItApplies(t *testing.T) {
	dir := planTestBundle(t)
	warning := func(avoidable string) string {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/server-info":
				http.NotFound(w, r)
			case "/api/apps/demo":
				_, _ = io.WriteString(w, `{"app":{"slug":"demo","status":"failed","deploy_count":1},"can_manage":true,"compatibility_quarantined":true,"producer_repair_schedules":["rebuild"]`+avoidable+`}`)
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
			}
		}))
		defer server.Close()
		writeTestCLIConfig(t, server.URL)
		stdout, _, err := execCLISplit(t, "plan", dir, "--slug", "demo", "-o", "json")
		if err != nil {
			t.Fatal(err)
		}
		var plan deploymentPlan
		if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
			t.Fatal(err)
		}
		for _, w := range plan.Warnings {
			if strings.Contains(w, "compatibility-quarantined") {
				return w
			}
		}
		t.Fatalf("no quarantine warning in %q", plan.Warnings)
		return ""
	}
	if w := warning(`,"producer_repair_avoidable_schedules":["rebuild"]`); !strings.HasSuffix(w, "rebuild; "+keepServingAdvice) {
		t.Fatalf("warning = %q, want the keep_serving advice after the rerun list", w)
	}
	if w := warning(``); strings.Contains(w, "keep_serving") {
		t.Fatalf("warning = %q, must not recommend keep_serving", w)
	}
}

// plan reads the manifest locally, so it can ask for the failure policy before
// anything is uploaded. Stating either policy answers the question.
func TestPlanNotesUndeclaredOnFailure(t *testing.T) {
	notes := func(policy string) []string {
		t.Helper()
		dir := planTestBundle(t)
		manifest := "[[schedule]]\nname = \"refresh\"\ncron = \"0 2 * * *\"\ncmd = \"python refresh.py\"\non_success = \"roll\"\n" + policy
		if err := os.WriteFile(filepath.Join(dir, "shinyhub.toml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/server-info":
				http.NotFound(w, r)
			case "/api/apps/demo":
				_, _ = io.WriteString(w, `{"app":{"slug":"demo","status":"running","deploy_count":1},"can_manage":true}`)
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
			}
		}))
		defer server.Close()
		writeTestCLIConfig(t, server.URL)
		stdout, _, err := execCLISplit(t, "plan", dir, "--slug", "demo", "-o", "json")
		if err != nil {
			t.Fatal(err)
		}
		var plan deploymentPlan
		if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, w := range plan.Warnings {
			if strings.Contains(w, "on_failure") {
				out = append(out, w)
			}
		}
		return out
	}
	if got := notes(""); len(got) != 1 || !strings.HasPrefix(got[0], `schedule "refresh": `) {
		t.Fatalf("warnings = %q, want one on_failure advisory naming refresh", got)
	}
	for _, policy := range []string{"quarantine", "keep_serving"} {
		if got := notes("on_failure = \"" + policy + "\"\n"); len(got) != 0 {
			t.Errorf("on_failure = %s: warnings = %q, want none", policy, got)
		}
	}
}
