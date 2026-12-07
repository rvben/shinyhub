package cli

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/fleet"
)

func TestScheduleReconciliationPreflightPromotesUnchangedPlan(t *testing.T) {
	for _, action := range []fleet.Action{fleet.ActionUnchanged, fleet.ActionUpdateConfig, fleet.ActionAdopt} {
		t.Run(string(action), func(t *testing.T) {
			calls := 0
			ciTestTransport(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "POST" || r.URL.Path != "/api/apps/demo/deploy-preflight" {
					t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
				}
				return ciResponse(200, `{"valid":true,"problems":[],"schedule_changes":[{"name":"old","action":"retired","schedule_id":7}]}`), nil
			})
			manifest := &fleet.Manifest{Apps: []fleet.AppEntry{{Slug: "demo"}}}
			diff := []fleet.AppDiff{{Slug: "demo", Action: action, LocalDigest: "same", ServerDigest: "same"}}
			problems, err := fleetServerPreflight(&cliConfig{Host: "https://hub.example"}, serverCaps{DeployPreflight: true, ScheduleReconciliation: true, FleetPreconditions: true}, manifest, diff, map[string]fleetBundleFacts{"demo": {Dir: t.TempDir()}})
			if err != nil || len(problems) != 0 || calls != 1 {
				t.Fatalf("calls=%d problems=%v err=%v", calls, problems, err)
			}
			want := fleet.ActionUpdateSource
			if action == fleet.ActionUpdateConfig {
				want = fleet.ActionUpdateSourceConfig
			}
			if action == fleet.ActionAdopt {
				want = action
			}
			if diff[0].Action != want || !diff[0].ScheduleDrift || len(diff[0].Warnings) != 1 || !strings.Contains(diff[0].Warnings[0], "history is retained") || ownershipOnlyAdopt(diff[0], true) {
				t.Fatalf("plan=%+v", diff[0])
			}
		})
	}
}

// A schedule edited on the server is reported, not redeployed: the plan keeps
// its action. The question is asked only of a server that knows it, and only
// while the source it runs is the local one; a changed source differs by intent.
func TestScheduleEditedOnServerWarnsWithoutChangingThePlan(t *testing.T) {
	for _, tc := range []struct {
		name          string
		action        fleet.Action
		local, server string
		capable, warn bool
	}{
		{"unchanged", fleet.ActionUnchanged, "same", "same", true, true},
		{"config only", fleet.ActionUpdateConfig, "same", "same", true, true},
		{"adopt of the deployed source", fleet.ActionAdopt, "same", "same", true, true},
		{"redeploy of the deployed source", fleet.ActionUpdateSource, "same", "same", true, true},
		{"changed source", fleet.ActionUpdateSource, "new", "old", true, false},
		{"unknown digest", fleet.ActionUpdateSource, "", "", true, false},
		{"older server", fleet.ActionUnchanged, "same", "same", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ciTestTransport(t, func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if asked := strings.Contains(string(body), `"schedule_edits":true`); asked != tc.warn {
					t.Fatalf("schedule_edits asked=%v, want %v (body %s)", asked, tc.warn, body)
				}
				// The reply carries the entry either way: one that was not asked for is ignored.
				return ciResponse(200, `{"valid":true,"problems":[],"schedule_changes":[{"name":"nightly","action":"edited","schedule_id":7,"fields":["cron","disabled"]}]}`), nil
			})
			manifest := &fleet.Manifest{Apps: []fleet.AppEntry{{Slug: "demo"}}}
			diff := []fleet.AppDiff{{Slug: "demo", Action: tc.action, LocalDigest: tc.local, ServerDigest: tc.server}}
			caps := serverCaps{DeployPreflight: true, ScheduleReconciliation: true, FleetPreconditions: true, ScheduleEditReport: tc.capable}
			problems, err := fleetServerPreflight(&cliConfig{Host: "https://hub.example"}, caps, manifest, diff, map[string]fleetBundleFacts{"demo": {Dir: t.TempDir()}})
			if err != nil || len(problems) != 0 {
				t.Fatalf("problems=%v err=%v", problems, err)
			}
			if diff[0].Action != tc.action || diff[0].ScheduleDrift {
				t.Fatalf("plan changed: %+v", diff[0])
			}
			if !tc.warn {
				if len(diff[0].Warnings) != 0 {
					t.Fatalf("warnings = %v, want none", diff[0].Warnings)
				}
				return
			}
			if len(diff[0].Warnings) != 1 || !strings.Contains(diff[0].Warnings[0], `schedule "nightly" was edited on the server (cron, disabled)`) {
				t.Fatalf("warnings = %v", diff[0].Warnings)
			}
		})
	}
}

func TestScheduleReconciliationVerificationRespectsOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, owner   string
		enabled, fail bool
	}{
		{"manual", "manual", true, false}, {"managed orphan", "bundle", true, true}, {"legacy server", "", true, true}, {"retired", "bundle", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := applyResult{}
			err := verifyScheduleDeclarations([]scheduleDTO{{Name: "extra", Enabled: tc.enabled, ManagedBy: tc.owner}}, map[string]bool{}, &res)
			if (err != nil) != tc.fail {
				t.Fatalf("error=%v wantFailure=%v", err, tc.fail)
			}
		})
	}
}
