package api

import (
	"testing"

	"github.com/rvben/shinyhub/internal/deploy"
)

// The schedule table counts whole seconds. A shorter setting in shinyhub.toml
// must not be stored as 0, which means that there is no setting.
func TestManifestDurationsBelowASecondAreKept(t *testing.T) {
	manifest, err := deploy.ParseManifest([]byte(`
[[schedule]]
name = "refresh"
cron = "0 * * * *"
cmd = "python refresh.py"
on_success = "roll"
min_roll_interval = "500ms"
max_defer_age = "1500ms"
`))
	if err != nil {
		t.Fatal(err)
	}
	params, err := manifestScheduleParams(1, manifest.Schedules[0], "never")
	if err != nil {
		t.Fatal(err)
	}
	if params.MinRollIntervalSeconds != 1 || params.MaxDeferAgeSeconds != 2 {
		t.Errorf("stored min_roll_interval = %d s, max_defer_age = %d s, want 1 and 2",
			params.MinRollIntervalSeconds, params.MaxDeferAgeSeconds)
	}
}
