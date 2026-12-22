package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

// Reasons a manual run cannot start now are conflicts the caller can act on,
// not server failures.
func TestRunSchedule_RefusalsAreConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		block      func(t *testing.T, srv *Server, store *db.Store, appID, schedID int64)
	}{
		{"required producer owns the schedule", "try again when it finishes",
			func(t *testing.T, srv *Server, _ *db.Store, _, schedID int64) {
				t.Cleanup(srv.jobs.AcquireProducerGates([]int64{schedID}))
			}},
		{"a deploy holds the app", "another operation on this app is in progress",
			func(t *testing.T, srv *Server, _ *db.Store, _, _ int64) {
				setManualRunAdmissionWait(t, 50*time.Millisecond)
				release := sync.OnceFunc(srv.acquireDeployLock("busy-run"))
				t.Cleanup(release)
				// Lets a handler that waits for the lock finish and fail the test.
				timer := time.AfterFunc(10*time.Second, release)
				t.Cleanup(func() { timer.Stop() })
			}},
		{"another schedule's data write is unconfirmed", "compatibility-quarantined",
			func(t *testing.T, _ *Server, store *db.Store, appID, _ int64) {
				writer, err := store.CreateSchedule(db.CreateScheduleParams{
					AppID: appID, Name: "writer", CronExpr: "0 0 * * *", CommandJSON: `["true"]`,
					Enabled: true, TimeoutSeconds: 10, OverlapPolicy: "skip", MissedPolicy: "skip",
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.DB().Exec(`INSERT INTO schedule_data_uncertainty (schedule_id, data_write_sequence, schedule_run_id, status) VALUES (?, 1, 1, 'interrupted')`, writer); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, token, _ := newManifestE2EServerWithJobs(t)
			t.Cleanup(func() { srv.jobs.Stop(context.Background()); _ = srv.manager.StopAll(); srv.Close() })
			if _, err := store.CreateApp(db.CreateAppParams{Slug: "busy-run", Name: "busy-run", OwnerID: 1, Access: "private"}); err != nil {
				t.Fatal(err)
			}
			app, err := store.GetAppBySlug("busy-run")
			if err != nil {
				t.Fatal(err)
			}
			schedID, err := store.CreateSchedule(db.CreateScheduleParams{
				AppID: app.ID, Name: "nightly", CronExpr: "0 0 * * *", CommandJSON: `["true"]`,
				Enabled: true, TimeoutSeconds: 10, OverlapPolicy: "skip", MissedPolicy: "skip",
			})
			if err != nil {
				t.Fatal(err)
			}
			tc.block(t, srv, store, app.ID, schedID)

			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/apps/busy-run/schedules/%d/run", schedID), nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rr := httptest.NewRecorder()
			srv.Router().ServeHTTP(rr, req)
			if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), tc.want) {
				t.Fatalf("run = %d %s, want 409 mentioning %q", rr.Code, rr.Body.String(), tc.want)
			}
			runs, err := store.ListScheduleRuns(schedID, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 0 {
				t.Fatalf("refused run recorded %d runs", len(runs))
			}
		})
	}
}
