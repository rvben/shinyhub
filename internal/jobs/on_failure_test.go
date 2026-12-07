package jobs_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/process"
)

// A failed run of a data-publishing schedule stops the app's consumers unless
// the schedule declares on_failure=keep_serving. Both policies run the same
// failing producer through the real store, so the quarantine case is the
// control proving the run reaches the unsafe-publication handler at all.
func TestFailedProducerStopsConsumersOnlyUnderQuarantine(t *testing.T) {
	for _, tc := range []struct {
		policy      string
		wantCleanup int32
		wantStatus  string
	}{
		{db.ScheduleOnFailureKeepServing, 0, "running"},
		{db.ScheduleOnFailureQuarantine, 1, "failed"},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			store, app, scheduleID := publicationHandoffFixture(t)
			policy := tc.policy
			if err := store.UpdateSchedule(scheduleID, db.UpdateScheduleParams{OnFailure: &policy}); err != nil {
				t.Fatal(err)
			}
			sharedData := t.TempDir()
			manager, err := jobs.NewManager(process.NewManager(t.TempDir(), &fakeRuntime{exitInfo: process.ExitInfo{Code: 1}}),
				nil, process.DefaultTier, store, nil, sharedData, sharedData)
			if err != nil {
				t.Fatal(err)
			}
			var cleanups atomic.Int32
			manager.SetUnsafePublicationHandler(func(int64, string, string) { cleanups.Add(1) })

			runID, err := manager.Run(scheduleID, "manual", nil)
			if err != nil {
				t.Fatal(err)
			}
			waitPublicationRun(t, store, runID, "failed")
			// The handler runs after the terminal row is written. Stop joins
			// the run, so by then it has either run or never will.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if !manager.Stop(ctx) {
				t.Fatal("manager did not join its run")
			}

			run, err := store.GetScheduleRun(runID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != "failed" || run.OnFailure != tc.policy {
				t.Fatalf("run status=%q on_failure=%q, want failed under %s", run.Status, run.OnFailure, tc.policy)
			}
			if got := cleanups.Load(); got != tc.wantCleanup {
				t.Errorf("consumer cleanups = %d, want %d", got, tc.wantCleanup)
			}
			state, err := store.GetAppByID(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if state.Status != tc.wantStatus {
				t.Errorf("app status = %q, want %q", state.Status, tc.wantStatus)
			}
		})
	}
}
