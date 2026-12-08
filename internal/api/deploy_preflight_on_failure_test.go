package api

import (
	"encoding/json"
	"strings"
	"testing"
)

// The preflight carries the advisory for a publishing schedule that leaves
// on_failure unstated, and drops it once the manifest states either policy.
func TestDeployPreflight_NotesUndeclaredOnFailure(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "reporting", "stopped", 0)

	warnings := func(manifest string) []string {
		t.Helper()
		rec := postDeployPreflight(t, srv, token, "reporting", preflightBody(t, manifest, nil, "python"))
		var reply struct {
			Valid    bool     `json:"valid"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		if !reply.Valid {
			t.Fatalf("preflight = %s, want valid", rec.Body.String())
		}
		var notes []string
		for _, w := range reply.Warnings {
			if strings.Contains(w, "on_failure") {
				notes = append(notes, w)
			}
		}
		return notes
	}

	notes := warnings(groupedProducerManifest)
	if len(notes) != 1 || !strings.Contains(notes[0], `on_failure = "keep_serving"`) {
		t.Fatalf("undeclared policy notes = %q, want one advisory", notes)
	}
	for _, policy := range []string{"quarantine", "keep_serving"} {
		declared := strings.Replace(groupedProducerManifest, `deploy_trigger = "first_deploy"`,
			"deploy_trigger = \"first_deploy\"\non_failure = \""+policy+"\"", 1)
		if declared == groupedProducerManifest {
			t.Fatal("fixture no longer declares deploy_trigger = first_deploy")
		}
		if notes := warnings(declared); len(notes) != 0 {
			t.Errorf("on_failure = %s notes = %q, want none", policy, notes)
		}
	}
}

// The deploy that stores the schedule carries the same advisory in its
// manifest block, which the CLI prints as a note.
func TestDeploy_NotesUndeclaredOnFailure(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "noted", "stopped", 0)

	const schedule = `
[[schedule]]
name = "refresh"
cron = "0 2 * * *"
cmd = "python refresh.py"
on_success = "roll"
`
	notes := func(resp map[string]any) []string {
		var out []string
		for _, w := range manifestWarnings(resp) {
			if strings.Contains(w, "on_failure") {
				out = append(out, w)
			}
		}
		return out
	}
	got := notes(deployManifestBundle(t, srv, token, "noted", schedule))
	if len(got) != 1 || !strings.HasPrefix(got[0], `schedule "refresh": `) {
		t.Fatalf("manifest.warnings = %q, want one on_failure advisory naming refresh", got)
	}
	if got := notes(deployManifestBundle(t, srv, token, "noted", schedule+"on_failure = \"quarantine\"\n")); len(got) != 0 {
		t.Fatalf("declared policy notes = %q, want none", got)
	}
}
