package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

// A manual run authorized before the app's deletion tombstoned it, and
// admitted after, is refused as a conflict rather than reported as a server
// failure, and starts nothing.
func TestRunSchedule_TombstonedWhileQueuedIsAConflict(t *testing.T) {
	srv, store, token, _ := newManifestE2EServerWithJobs(t)
	t.Cleanup(func() { srv.jobs.Stop(context.Background()); _ = srv.manager.StopAll(); srv.Close() })
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "queued-run", Name: "queued-run", OwnerID: 1, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("queued-run")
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

	setManualRunAdmissionWait(t, time.Minute)
	release := sync.OnceFunc(srv.acquireDeployLock("queued-run"))
	defer release()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/apps/queued-run/schedules/%d/run", schedID), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		done <- rr
	}()
	// The run reaches the lock only after authorization has read the app,
	// so the tombstone lands after that read.
	waitForGoroutineIn(t, done, "(*Server).handleRunSchedule", "(*Server).waitAppOperation")
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "queued-run", Status: "deleting"}); err != nil {
		t.Fatal(err)
	}
	release()

	rr := <-done
	if rr.Code != http.StatusConflict {
		t.Fatalf("run of an app tombstoned while it queued = %d %s, want 409", rr.Code, rr.Body.String())
	}
	runs, err := store.ListScheduleRuns(schedID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("refused run recorded %d runs: %+v", len(runs), runs)
	}
}

func setManualRunAdmissionWait(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := manualRunAdmissionWait
	manualRunAdmissionWait = wait
	t.Cleanup(func() { manualRunAdmissionWait = previous })
}
