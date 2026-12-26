package lifecycle

import (
	"errors"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

// lastUpsertStatus returns the most recent UpsertReplica status recorded for the
// given replica index.
func lastUpsertStatus(st *fakeStore, index int) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i := len(st.upsertedReplicas) - 1; i >= 0; i-- {
		if st.upsertedReplicas[i].Index == index {
			return st.upsertedReplicas[i].Status, true
		}
	}
	return "", false
}

func TestHandleIdle_Suspends_WhenFreed(t *testing.T) {
	st := newFakeStore(map[string]*db.App{"app": {ID: 1, Slug: "app", Status: "running", Replicas: 1}}, nil)
	mgr := &fakeManager{suspendFreed: true}
	prx := newFakeProxy()
	prx.seen["app"] = time.Now().Add(-2 * time.Hour)
	prx.hibernateAlways = true
	w := newTestWatcher(Config{HibernateTimeout: time.Minute}, mgr, prx, st, nil)

	w.handleIdle("app", 1)

	if mgr.suspendCalls != 1 {
		t.Fatalf("suspendCalls = %d, want 1", mgr.suspendCalls)
	}
	if len(mgr.stopped) != 0 {
		t.Fatalf("Stop must not be called when suspend freed RAM, got %v", mgr.stopped)
	}
	if got, ok := lastUpsertStatus(st, 0); !ok || got != db.ReplicaStatusSuspended {
		t.Fatalf("replica 0 status = %q ok=%v, want suspended", got, ok)
	}
	if st.appStatus["app"] != "hibernated" {
		t.Fatalf("app status = %q, want hibernated", st.appStatus["app"])
	}
}

func TestHandleIdle_FallsBackToStop_WhenNotFreed(t *testing.T) {
	st := newFakeStore(map[string]*db.App{"app": {ID: 1, Slug: "app", Status: "running", Replicas: 1}}, nil)
	mgr := &fakeManager{suspendFreed: false}
	prx := newFakeProxy()
	prx.seen["app"] = time.Now().Add(-2 * time.Hour)
	prx.hibernateAlways = true
	w := newTestWatcher(Config{HibernateTimeout: time.Minute}, mgr, prx, st, nil)

	w.handleIdle("app", 1)

	if len(mgr.stopped) != 1 {
		t.Fatalf("stopped = %v, want exactly one Stop (fallback)", mgr.stopped)
	}
	if got, ok := lastUpsertStatus(st, 0); !ok || got != "stopped" {
		t.Fatalf("replica 0 status = %q ok=%v, want stopped", got, ok)
	}
}

// A wake looks at the rows to choose between resuming and starting, so a frozen
// process whose row could not be written must not be left behind.
func TestHandleIdle_StopsAFrozenAppItCouldNotRecord(t *testing.T) {
	st := newFakeStore(map[string]*db.App{"app": {ID: 1, Slug: "app", Status: "running", Replicas: 2}}, nil)
	st.upsertHook = func(p db.UpsertReplicaParams) {
		st.upsertErr = nil
		if p.Status == db.ReplicaStatusSuspended && p.Index == 1 {
			st.upsertErr = errors.New("disk full")
		}
	}
	mgr := &fakeManager{suspendFreed: true}
	prx := newFakeProxy()
	prx.seen["app"] = time.Now().Add(-2 * time.Hour)
	prx.hibernateAlways = true
	w := newTestWatcher(Config{HibernateTimeout: time.Minute}, mgr, prx, st, nil)

	w.handleIdle("app", 2)

	if len(mgr.stopped) != 1 {
		t.Fatalf("stopped = %v, want the frozen app stopped once", mgr.stopped)
	}
	for i := range 2 {
		if got, _ := lastUpsertStatus(st, i); got != "stopped" {
			t.Errorf("replica %d status = %q, want stopped", i, got)
		}
	}
	if got := appStatusOf(st, "app"); got != "hibernated" {
		t.Errorf("app status = %q, want hibernated", got)
	}
}
