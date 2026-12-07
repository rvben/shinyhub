package db_test

import (
	"reflect"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
)

func TestScheduleDeclarationDrift(t *testing.T) {
	zone := "Europe/Amsterdam"
	declared := db.UpsertScheduleByNameParams{
		Name: "nightly", CronExpr: "0 2 * * *", CommandJSON: `["python","run.py"]`, InputsJSON: "null",
		Enabled: true, TimeoutSeconds: 3600, OverlapPolicy: "skip", MissedPolicy: "skip",
	}
	// The row an upsert of declared stores: empty spellings become their defaults.
	stored := func() *db.Schedule {
		return &db.Schedule{
			Name: "nightly", CronExpr: "0 2 * * *", CommandJSON: `["python", "run.py"]`, InputsJSON: "[]",
			Enabled: true, TimeoutSeconds: 3600, OverlapPolicy: "skip", MissedPolicy: "skip",
			DeployTrigger: "never", OnSuccess: "none", RollFallback: "defer", OnFailure: db.ScheduleOnFailureQuarantine,
		}
	}
	if got := db.ScheduleDeclarationDrift(stored(), declared); len(got) != 0 {
		t.Fatalf("matching row drifted: %v", got)
	}
	for _, tc := range []struct {
		field string
		edit  func(*db.Schedule)
	}{
		{"cron", func(s *db.Schedule) { s.CronExpr = "0 3 * * *" }},
		{"cmd", func(s *db.Schedule) { s.CommandJSON = `["python","other.py"]` }},
		{"inputs", func(s *db.Schedule) { s.InputsJSON = `["raw/*.csv"]` }},
		{"disabled", func(s *db.Schedule) { s.Enabled = false }},
		{"timeout_seconds", func(s *db.Schedule) { s.TimeoutSeconds = 60 }},
		{"overlap", func(s *db.Schedule) { s.OverlapPolicy = "queue" }},
		{"missed", func(s *db.Schedule) { s.MissedPolicy = "run_once" }},
		{"deploy_trigger", func(s *db.Schedule) { s.DeployTrigger = "first_deploy" }},
		{"timezone", func(s *db.Schedule) { s.Timezone = &zone }},
		{"on_success", func(s *db.Schedule) { s.OnSuccess = "roll" }},
		{"min_roll_interval", func(s *db.Schedule) { s.MinRollIntervalSeconds = 30 }},
		{"roll_fallback", func(s *db.Schedule) { s.RollFallback = "restart" }},
		{"max_defer_age", func(s *db.Schedule) { s.MaxDeferAgeSeconds = 30 }},
		{"on_failure", func(s *db.Schedule) { s.OnFailure = db.ScheduleOnFailureKeepServing }},
	} {
		row := stored()
		tc.edit(row)
		if got := db.ScheduleDeclarationDrift(row, declared); !reflect.DeepEqual(got, []string{tc.field}) {
			t.Errorf("edit of %s reported %v", tc.field, got)
		}
	}
}
