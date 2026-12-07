package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// A watcher whose ownership predicate and app-operation lock were never wired
// must change nothing: a boot path that forgets either setter has to surface
// as an idle watcher, never as one that restarts apps without the lease or
// without excluding a concurrent deploy.
func TestUnwiredWatcherChangesNoApp(t *testing.T) {
	newCrashed := func() (*Watcher, *int) {
		st := newFakeStore(
			map[string]*db.App{"app": {ID: 1, Slug: "app", Status: "running", Replicas: 1}},
			[]*db.Deployment{{AppID: 1, BundleDir: "/bundles/v1"}},
		)
		boots := 0
		w := newTestWatcher(Config{RestartMaxAttempts: 5}, &fakeManager{entries: crashedEntry("app", 0)}, newFakeProxy(), st,
			func(_ context.Context, _, _ string, idx int) (*deploy.Result, error) {
				boots++
				return &deploy.Result{Index: idx, PID: 1, Port: 2}, nil
			})
		return w, &boots
	}

	wired, wiredBoots := newCrashed()
	wired.handleCrashed("app", 0)
	if *wiredBoots != 1 {
		t.Fatalf("wired watcher boots = %d, want 1 (the control: this crash is restartable)", *wiredBoots)
	}

	unlocked, unlockedBoots := newCrashed()
	unlocked.tryAppOperation = nil
	unlocked.handleCrashed("app", 0)
	if *unlockedBoots != 0 {
		t.Fatalf("watcher without an app-operation lock restarted the replica %d times, want 0", *unlockedBoots)
	}
	if _, ok := unlocked.tryAppLease("app"); ok {
		t.Fatal("tryAppLease succeeded with no lock wired")
	}

	ticked, tickedBoots := newCrashed()
	ticked.RunOnce()
	if *tickedBoots != 1 {
		t.Fatalf("wired watcher tick boots = %d, want 1 (the control: a tick restarts this crash)", *tickedBoots)
	}

	unowned, unownedBoots := newCrashed()
	unowned.isOwner = nil
	if unowned.owner() {
		t.Fatal("watcher with no ownership predicate reports itself owner")
	}
	unowned.RunOnce()
	if *unownedBoots != 0 {
		t.Fatalf("watcher with no ownership predicate restarted the replica %d times in a tick, want 0", *unownedBoots)
	}
}

// The tick and the startup warm-floor pass reach work that takes no per-app
// lease, so a watcher without the app-operation lock must skip them whole
// instead of relying on each acquisition to fail.
func TestWatcherWithoutAppOperationLockSkipsLeaselessWork(t *testing.T) {
	newWarm := func() (*Watcher, *int) {
		st := newFakeStore(
			map[string]*db.App{"warm": {ID: 1, Slug: "warm", Status: "running", Replicas: 2, MinWarmReplicas: 1}},
			[]*db.Deployment{{AppID: 1, BundleDir: "/bundles/v1"}},
		)
		shrunk := time.Now().Add(-time.Minute)
		st.replicas = map[int64][]*db.Replica{1: {
			{AppID: 1, Index: 0, Status: "running", DesiredState: "running"},
			{AppID: 1, Index: 1, Status: "stopped", DesiredState: db.ReplicaDesiredWarm, UpdatedAt: shrunk},
		}}
		prx := newFakeProxy()
		prx.seen["warm"] = time.Now()
		w := newTestWatcher(Config{RestartMaxAttempts: 5}, &fakeManager{}, prx, st,
			func(_ context.Context, _, _ string, idx int) (*deploy.Result, error) {
				return &deploy.Result{Index: idx, PID: 1, Port: 2}, nil
			})
		expands := 0
		w.SetWarmOps(
			func(string, int) (bool, error) { return false, nil },
			func(string) (bool, error) { expands++; return true, nil },
		)
		return w, &expands
	}

	wired, wiredExpands := newWarm()
	wired.RunOnce()
	if *wiredExpands != 1 {
		t.Fatalf("wired watcher tick warm expands = %d, want 1 (the control: this pool has fresh traffic)", *wiredExpands)
	}

	unlocked, unlockedExpands := newWarm()
	unlocked.tryAppOperation = nil
	unlocked.RunOnce()
	if *unlockedExpands != 0 {
		t.Fatalf("watcher without an app-operation lock expanded the warm pool %d times in a tick, want 0", *unlockedExpands)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		unlocked.RestoreWarmFloors(ctx, []*db.App{{ID: 1, Slug: "warm", Status: "running", MinWarmReplicas: 1}})
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("RestoreWarmFloors kept retrying an app-operation lock that is not wired")
	}
}

func TestNewLeavesAuthorityUnwired(t *testing.T) {
	w := New(Config{}, nil, nil, nil, nil)
	if w.isOwner != nil || w.tryAppOperation != nil {
		t.Fatal("New wired ownership or the app-operation lock on its own; the boot path must choose them")
	}
	s := NewStandalone(Config{}, nil, nil, nil, nil)
	if !s.owner() {
		t.Fatal("standalone watcher is not owner")
	}
	if release, ok := s.tryAppLease("app"); !ok {
		t.Fatal("standalone watcher could not take the app-operation lock")
	} else {
		release()
	}
}
