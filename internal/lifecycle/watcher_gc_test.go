package lifecycle

import (
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/process"
)

func TestEnforceSuspendedCap_EvictsOldestOverCap(t *testing.T) {
	st := newFakeStore(map[string]*db.App{"app": {ID: 1, Slug: "app", Status: "hibernated", Replicas: 5}}, nil)
	// ListSuspendedReplicas returns oldest-first; index 0,1 are the oldest.
	st.suspendedReplicas = []db.SuspendedReplica{
		{Slug: "app", AppID: 1, Index: 0},
		{Slug: "app", AppID: 1, Index: 1},
		{Slug: "app", AppID: 1, Index: 2},
		{Slug: "app", AppID: 1, Index: 3},
		{Slug: "app", AppID: 1, Index: 4},
	}
	// The eviction re-reads each replica under the app lock and only stops one
	// that is still suspended.
	st.replicas = map[int64][]*db.Replica{}
	for i := 0; i < 5; i++ {
		st.replicas[1] = append(st.replicas[1], &db.Replica{AppID: 1, Index: i, Status: db.ReplicaStatusSuspended})
	}
	mgr := &fakeManager{entries: []*process.ProcessInfo{{Slug: "app", Index: 0}, {Slug: "app", Index: 1}}}
	w := newTestWatcher(Config{MaxSuspended: 3}, mgr, newFakeProxy(), st, nil)

	w.enforceSuspendedCap()

	// Excess = 5 - 3 = 2 -> evict the two oldest (index 0 and 1).
	if len(mgr.stopConfirmedCalls) != 2 {
		t.Fatalf("evicted %d replicas, want 2: %v", len(mgr.stopConfirmedCalls), mgr.stopConfirmedCalls)
	}
	if mgr.stopConfirmedCalls[0] != (replicaKey{"app", 0}) || mgr.stopConfirmedCalls[1] != (replicaKey{"app", 1}) {
		t.Fatalf("evicted %v, want oldest-first index 0,1", mgr.stopConfirmedCalls)
	}
	for i, slot := range st.replicas[1] {
		if i < 2 && (slot.Status != "stopped" || slot.DesiredState != "stopped") {
			t.Errorf("evicted slot %d: %s/%s", i, slot.Status, slot.DesiredState)
		}
		if i >= 2 && slot.Status != db.ReplicaStatusSuspended {
			t.Errorf("unexpected eviction of slot %d", i)
		}
	}
}

func TestEnforceSuspendedCap_NoopUnderCapAndWhenDisabled(t *testing.T) {
	st := newFakeStore(map[string]*db.App{"app": {ID: 1, Slug: "app", Status: "hibernated", Replicas: 2}}, nil)
	st.suspendedReplicas = []db.SuspendedReplica{
		{Slug: "app", AppID: 1, Index: 0},
		{Slug: "app", AppID: 1, Index: 1},
	}
	mgr := &fakeManager{}

	// Under the cap: no eviction.
	newTestWatcher(Config{MaxSuspended: 5}, mgr, newFakeProxy(), st, nil).enforceSuspendedCap()
	if len(mgr.stopConfirmedCalls) != 0 {
		t.Fatalf("evicted under cap: %v", mgr.stopConfirmedCalls)
	}

	// Disabled (0): no eviction even when far over.
	newTestWatcher(Config{MaxSuspended: 0}, mgr, newFakeProxy(), st, nil).enforceSuspendedCap()
	if len(mgr.stopConfirmedCalls) != 0 {
		t.Fatalf("evicted when disabled: %v", mgr.stopConfirmedCalls)
	}
}

func TestSuspendedCapWaitsForExitBeforeColdReplacement(t *testing.T) {
	st := newFakeStore(map[string]*db.App{"app": {ID: 1, Slug: "app", Status: "running", Replicas: 3}}, nil)
	st.suspendedReplicas = []db.SuspendedReplica{
		{Slug: "app", AppID: 1, Index: 1},
		{Slug: "app", AppID: 1, Index: 2},
	}
	slot := &db.Replica{AppID: 1, Index: 1, Status: db.ReplicaStatusSuspended, DesiredState: db.ReplicaDesiredWarm}
	st.replicas = map[int64][]*db.Replica{1: {slot}}
	mgr := &fakeManager{
		entries:           []*process.ProcessInfo{{Slug: "app", Index: 1}},
		stopConfirmedErrs: map[replicaKey][]error{{"app", 1}: {process.ErrStopUnconfirmed}},
	}
	w := newTestWatcher(Config{MaxSuspended: 1}, mgr, newFakeProxy(), st, nil)
	w.enforceSuspendedCap()
	if slot.Status != db.ReplicaStatusSuspended {
		t.Fatalf("unconfirmed stop left slot %s/%s", slot.Status, slot.DesiredState)
	}
	w.enforceSuspendedCap()
	if slot.Status != "stopped" || slot.DesiredState != db.ReplicaDesiredWarm {
		t.Fatalf("confirmed stop left slot %s/%s", slot.Status, slot.DesiredState)
	}
}
