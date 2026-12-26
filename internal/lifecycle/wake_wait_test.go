package lifecycle

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// leaseGate is a per-app lifecycle lock that counts how often it is tried.
type leaseGate struct {
	mu    sync.Mutex
	tries atomic.Int64
}

func (g *leaseGate) try(string) (func(), bool) {
	g.tries.Add(1)
	if !g.mu.TryLock() {
		return nil, false
	}
	return g.mu.Unlock, true
}

func newWakeWaitWatcher(status string) (*Watcher, *fakeStore, *leaseGate, *atomic.Int64) {
	st := newFakeStore(
		map[string]*db.App{"app": {ID: 1, Slug: "app", Status: status, Replicas: 1}},
		[]*db.Deployment{{ID: 5, AppID: 1, Version: "v1", BundleDir: "/bundles/v1"}},
	)
	boots := &atomic.Int64{}
	w := newTestWatcher(Config{}, &fakeManager{}, newFakeProxy(), st,
		func(_ context.Context, _, _ string, idx int) (*deploy.Result, error) {
			boots.Add(1)
			return &deploy.Result{Index: idx, PID: 11, Port: 20011}, nil
		})
	gate := &leaseGate{}
	w.SetTryAppOperation(gate.try)
	return w, st, gate, boots
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A visitor can arrive while the app is on its way to sleep: its pool is gone,
// but the sleep still holds the app's lock and the row still says running. The
// proxy asks for a wake once per held request, so that one request has to
// survive until the sleep is done.
func TestWakeTrigger_WakesAnAppThatWasGoingToSleep(t *testing.T) {
	w, st, gate, boots := newWakeWaitWatcher("running")
	release, _ := gate.try("app") // the sleep holds the lock

	done := make(chan struct{})
	go func() { defer close(done); w.WakeTrigger(context.Background(), "app") }()
	waitFor(t, "the trigger to find the lock taken", func() bool { return gate.tries.Load() >= 2 })

	if err := st.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "app", Status: "hibernated"}); err != nil {
		t.Fatal(err)
	}
	release()

	waitFor(t, "the app to run", func() bool { return appStatusOf(st, "app") == "running" })
	<-done
	w.wakeWG.Wait()
	if got := boots.Load(); got != 1 {
		t.Fatalf("boots = %d, want 1", got)
	}
}

// The production lock is also visible through the in-flight predicate, which
// the trigger consults before it tries the lock itself.
func TestWakeTrigger_WaitsForAnOperationInFlight(t *testing.T) {
	w, st, _, _ := newWakeWaitWatcher("running")
	var inFlight atomic.Bool
	var asked atomic.Int64
	inFlight.Store(true)
	w.SetOperationInFlight(func(string) bool { asked.Add(1); return inFlight.Load() })

	go w.WakeTrigger(context.Background(), "app")
	waitFor(t, "the trigger to see the operation", func() bool { return asked.Load() >= 1 })
	if err := st.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "app", Status: "hibernated"}); err != nil {
		t.Fatal(err)
	}
	inFlight.Store(false)

	waitFor(t, "the app to run", func() bool { return appStatusOf(st, "app") == "running" })
	w.wakeWG.Wait()
}

// The operation the trigger waits for can also stop, delete or deploy the app.
// Waiting must not turn any of those into a wake.
func TestWakeTrigger_LeavesAnAppThatDidNotGoToSleep(t *testing.T) {
	for _, status := range []string{"stopped", "running", "deleting", "crashed"} {
		t.Run(status, func(t *testing.T) {
			w, st, gate, boots := newWakeWaitWatcher("running")
			release, _ := gate.try("app")
			done := make(chan struct{})
			go func() { defer close(done); w.WakeTrigger(context.Background(), "app") }()
			waitFor(t, "the trigger to find the lock taken", func() bool { return gate.tries.Load() >= 2 })
			if err := st.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "app", Status: status}); err != nil {
				t.Fatal(err)
			}
			release()

			<-done
			w.wakeWG.Wait()
			if got := appStatusOf(st, "app"); got != status || boots.Load() != 0 {
				t.Fatalf("status = %q with %d boots, want %q untouched", got, boots.Load(), status)
			}
		})
	}
}

// Every held request fires the trigger, so a crowd that arrives during a long
// operation must not leave a crowd of goroutines trying the lock.
func TestWakeTrigger_OneRequestWaitsForTheCrowd(t *testing.T) {
	w, st, gate, boots := newWakeWaitWatcher("running")
	release, _ := gate.try("app")

	const crowd = 50
	returned := make(chan struct{}, crowd)
	for range crowd {
		go func() { w.WakeTrigger(context.Background(), "app"); returned <- struct{}{} }()
	}
	for range crowd - 1 {
		select {
		case <-returned:
		case <-time.After(3 * time.Second):
			t.Fatal("more than one trigger is waiting for the lock")
		}
	}

	if err := st.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "app", Status: "hibernated"}); err != nil {
		t.Fatal(err)
	}
	release()
	<-returned
	w.wakeWG.Wait()
	if got := appStatusOf(st, "app"); got != "running" || boots.Load() != 1 {
		t.Fatalf("status = %q after %d boots, want running after 1", got, boots.Load())
	}
}

// The wait is for the visitor who asked last: each request renews it, and it
// ends once nobody has asked for a while.
func TestWakeTrigger_StopsWaitingWhenNobodyAsksAnymore(t *testing.T) {
	w, _, gate, _ := newWakeWaitWatcher("running")
	w.wakeLeaseWait = 300 * time.Millisecond
	release, _ := gate.try("app")
	defer release()

	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); w.WakeTrigger(context.Background(), "app") }()
	waitFor(t, "the trigger to find the lock taken", func() bool { return gate.tries.Load() >= 2 })
	time.Sleep(150 * time.Millisecond)
	renewed := time.Now()
	w.WakeTrigger(context.Background(), "app")

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the trigger waits without a limit")
	}
	if time.Since(renewed) < w.wakeLeaseWait {
		t.Fatalf("gave up %s after the last request, want at least %s", time.Since(renewed), w.wakeLeaseWait)
	}
	if time.Since(start) < w.wakeLeaseWait {
		t.Fatal("gave up before its limit")
	}
	if len(w.wakeWaiting) != 0 {
		t.Fatalf("still registered as waiting: %v", w.wakeWaiting)
	}
}

func TestWakeTrigger_StopsWaitingOnShutdown(t *testing.T) {
	w, _, gate, _ := newWakeWaitWatcher("running")
	release, _ := gate.try("app")
	defer release()
	done := make(chan struct{})
	go func() { defer close(done); w.WakeTrigger(context.Background(), "app") }()
	waitFor(t, "the trigger to find the lock taken", func() bool { return gate.tries.Load() >= 2 })

	w.drainWakes()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the trigger keeps waiting after shutdown")
	}
}
