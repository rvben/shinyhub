package db_test

import (
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// Deleting an app records it for every worker, up or not, until the worker
// confirms or is itself gone.
func TestDeletedAppIsRecordedForTheWorkers(t *testing.T) {
	store := dbtest.New(t)
	owner := joinTokenAdmin(t, store)
	for node, addr := range map[string]string{"up": "192.0.2.1:9443", "down": "192.0.2.2:9443", "revoked": "192.0.2.3:9443", "purged": "192.0.2.4:9443"} {
		if _, err := store.RegisterWorker(joiningWorker(node, "remote", addr), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.TouchWorkerHeartbeat("up", "fingerprint", "up"); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeWorker("revoked"); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, slug := range []string{"report", "other"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner, Access: "private"}); err != nil {
			t.Fatal(err)
		}
		app, err := store.GetAppBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		ids[slug] = app.ID
	}
	if err := store.DeleteApp("report"); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteWorker("purged"); err != nil {
		t.Fatalf("a worker with work left cannot be deleted: %v", err)
	}

	owed := func(node string) int {
		t.Helper()
		removals, err := store.ListWorkerAppRemovals(node)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range removals {
			if r != (db.WorkerAppRemoval{NodeID: node, AppID: ids["report"], Slug: "report"}) {
				t.Errorf("recorded %+v", r)
			}
		}
		return len(removals)
	}
	for node, want := range map[string]int{"up": 1, "down": 1, "revoked": 0, "purged": 0} {
		if got := owed(node); got != want {
			t.Errorf("%s has %d removals, want %d", node, got, want)
		}
	}
	if due, err := store.ListDueWorkerAppRemovals(); err != nil || len(due) != 1 || due[0].NodeID != "up" {
		t.Errorf("due = %v, %v; want the one of the worker that is up", due, err)
	}
	if err := store.CompleteWorkerAppRemoval("up", ids["report"]); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeWorker("down"); err != nil {
		t.Fatal(err)
	}
	if a, b := owed("up"), owed("down"); a != 0 || b != 0 {
		t.Errorf("left after confirming and revoking: %d, %d", a, b)
	}
	if err := store.DeleteApp("missing"); err != db.ErrNotFound {
		t.Errorf("delete of an unknown app = %v", err)
	}
}
