package deploy

import (
	"strings"
	"testing"
)

const onFailureNotesManifest = `
[[schedule]]
name = "undeclared"
cron = "0 2 * * *"
cmd = "python refresh.py"
deploy_trigger = "first_deploy"

[[schedule]]
name = "rolling"
cron = "0 3 * * *"
cmd = "python refresh.py"
on_success = "roll"

[[schedule]]
name = "confirmed"
cron = "0 4 * * *"
cmd = "python refresh.py"
deploy_trigger = "first_deploy"
on_failure = "quarantine"

[[schedule]]
name = "atomic"
cron = "0 5 * * *"
cmd = "python refresh.py"
on_success = "roll"
on_failure = "keep_serving"

[[schedule]]
name = "housekeeping"
cron = "0 6 * * *"
cmd = "python cleanup.py"
`

// Only a schedule that publishes data and leaves on_failure unstated gets the
// advisory: declaring either policy is the decision the note asks for, and a
// schedule that publishes nothing has no policy to choose.
func TestOnFailureDefaultNotes(t *testing.T) {
	m, err := ParseManifest([]byte(onFailureNotesManifest))
	if err != nil {
		t.Fatal(err)
	}
	notes := m.OnFailureDefaultNotes()
	if len(notes) != 2 {
		t.Fatalf("notes = %q, want one each for undeclared and rolling", notes)
	}
	for i, name := range []string{"undeclared", "rolling"} {
		if !strings.HasPrefix(notes[i], `schedule "`+name+`": `) {
			t.Errorf("note %d = %q, want it to name %s", i, notes[i], name)
		}
		for _, want := range []string{"stops this app", `on_failure = "keep_serving"`, "publishes atomically", `on_failure = "quarantine"`} {
			if !strings.Contains(notes[i], want) {
				t.Errorf("note %d = %q, missing %q", i, notes[i], want)
			}
		}
	}
	for _, s := range m.Schedules {
		if s.OnFailure == "" {
			t.Errorf("schedule %s: on_failure not normalized", s.Name)
		}
	}
	var none *Manifest
	if got := none.OnFailureDefaultNotes(); got != nil {
		t.Errorf("nil manifest notes = %q, want none", got)
	}
}
