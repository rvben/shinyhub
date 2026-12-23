package jobs_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

type gateResult struct {
	release func()
	err     error
}

// takeGate acquires in the background, so a test can tell waiting from refusal.
func takeGate(acquire func(int64) (func(), error), appID int64) <-chan gateResult {
	out := make(chan gateResult, 1)
	go func() {
		release, err := acquire(appID)
		out <- gateResult{release, err}
	}()
	return out
}

func mustOpen(t *testing.T, what string, gate <-chan gateResult) func() {
	t.Helper()
	select {
	case got := <-gate:
		if got.err != nil {
			t.Fatalf("%s: %v", what, got.err)
		}
		return got.release
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: still waiting", what)
		return nil
	}
}

func mustWait(t *testing.T, what string, gate <-chan gateResult) {
	t.Helper()
	select {
	case got := <-gate:
		if got.release != nil {
			got.release()
		}
		t.Fatalf("%s: did not wait (err=%v)", what, got.err)
	case <-time.After(150 * time.Millisecond):
	}
}

// publishedApp is an app whose schedule has published once under policy, with a
// second run now inside its command until unblock is closed.
type publishedApp struct {
	store           *db.Store
	app             *db.App
	schedule, runID int64
	writer, other   *jobs.Manager // two managers share only the lock files
	unblock         chan struct{}
	abandoned       bool // the test stopped writer itself, before its run could join
}

func refreshingApp(t *testing.T, policy string) *publishedApp {
	t.Helper()
	store, app, schedule := publicationHandoffFixture(t)
	if err := store.UpdateSchedule(schedule, db.UpdateScheduleParams{OnFailure: &policy}); err != nil {
		t.Fatal(err)
	}
	shared := t.TempDir()
	first := publicationHandoffManager(t, store, shared, &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}})
	id, err := first.Run(schedule, "manual", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitPublicationRun(t, store, id, "succeeded")
	p := &publishedApp{store: store, app: app, schedule: schedule, unblock: make(chan struct{})}
	runtime := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}, block: p.unblock, entered: make(chan struct{}, 4)}
	p.writer, err = jobs.NewManager(process.NewManager(t.TempDir(), runtime), nil, process.DefaultTier, store, nil, shared, shared)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if !p.abandoned && !p.writer.Stop(ctx) {
			t.Error("refreshing manager did not join its runs")
		}
	})
	p.other = publicationHandoffManager(t, store, shared, &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}})
	if p.runID, err = p.writer.Run(schedule, "manual", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not start its command")
	}
	return p
}

func (p *publishedApp) managers() map[string]*jobs.Manager {
	return map[string]*jobs.Manager{"same process": p.writer, "other process": p.other}
}

func TestServingStart_RunsDuringKeepServingRefresh(t *testing.T) {
	p := refreshingApp(t, schedulespec.OnFailureKeepServing)
	for name, m := range p.managers() {
		mustOpen(t, name+" serving start", takeGate(m.AcquireServingConsumerBootGate, p.app.ID))()
		if release, err := m.TryAcquireCompatibleConsumerBootGate(p.app.ID); !errors.Is(err, jobs.ErrConsumerBootBusy) {
			if release != nil {
				release()
			}
			t.Errorf("%s: activation during the refresh = %v, want busy", name, err)
		}
	}
	strict := map[string]<-chan gateResult{}
	for name, m := range p.managers() {
		strict[name] = takeGate(m.AcquireCompatibleConsumerBootGate, p.app.ID)
		mustWait(t, name+" activation", strict[name])
	}
	// A second writer waits for the first, in either process.
	secondID, err := p.other.Run(p.schedule, "manual", nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if run, err := p.store.GetScheduleRun(secondID); err != nil || run.Status != "running" {
		t.Fatalf("second refresh wrote during the first: run=%+v err=%v", run, err)
	}
	// The queued refresh does not hold a serving start back either.
	mustOpen(t, "serving start with a queued refresh", takeGate(p.writer.AcquireServingConsumerBootGate, p.app.ID))()
	close(p.unblock)
	waitPublicationRun(t, p.store, p.runID, "succeeded")
	waitPublicationRun(t, p.store, secondID, "succeeded")
	for name, gate := range strict {
		// Either refresh may still be recorded as running when an activation gets
		// its turn. It must be decided, not left waiting.
		select {
		case got := <-gate:
			if got.release != nil {
				got.release()
			}
			if got.err != nil && !errors.Is(got.err, jobs.ErrAppCompatibilityQuarantined) {
				t.Errorf("%s activation: %v", name, got.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s activation still waits after both refreshes", name)
		}
	}
	assertRecoveryFenceAvailable(t, p.other, []int64{p.app.ID})
}

func TestServingStart_WaitsForQuarantineRefresh(t *testing.T) {
	p := refreshingApp(t, schedulespec.OnFailureQuarantine)
	gates := map[string]<-chan gateResult{}
	for name, m := range p.managers() {
		gates[name] = takeGate(m.AcquireServingConsumerBootGate, p.app.ID)
		mustWait(t, name+" serving start", gates[name])
	}
	close(p.unblock)
	waitPublicationRun(t, p.store, p.runID, "succeeded")
	for name, gate := range gates {
		mustOpen(t, name+" serving start after the refresh", gate)()
	}
}

// A consumer that starts during the refresh registers against the publication
// that was current when it loaded. If the refresh could complete first, the
// consumer would be recorded as holding data it never read.
func TestServingStart_RefreshCompletesOnlyAfterStartingConsumer(t *testing.T) {
	for _, process := range []string{"same process", "other process"} {
		t.Run(process, func(t *testing.T) {
			p := refreshingApp(t, schedulespec.OnFailureKeepServing)
			release := mustOpen(t, "serving start", takeGate(p.managers()[process].AcquireServingConsumerBootGate, p.app.ID))
			before, err := p.store.GetAppDataPublication(p.app.ID)
			if err != nil {
				t.Fatal(err)
			}
			close(p.unblock)
			time.Sleep(200 * time.Millisecond)
			during, err := p.store.GetAppDataPublication(p.app.ID)
			if err != nil {
				t.Fatal(err)
			}
			run, err := p.store.GetScheduleRun(p.runID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != "running" || during.Generation != before.Generation {
				t.Errorf("refresh completed under a starting consumer: status=%s generation %d -> %d", run.Status, before.Generation, during.Generation)
			}
			release()
			waitPublicationRun(t, p.store, p.runID, "succeeded")
			after, err := p.store.GetAppDataPublication(p.app.ID)
			if err != nil || after.Generation != before.Generation+1 {
				t.Fatalf("publication after the refresh = %+v err=%v, want generation %d", after, err, before.Generation+1)
			}
			assertRecoveryFenceAvailable(t, p.other, []int64{p.app.ID})
		})
	}
}

// Canceling after the command has succeeded cannot take the new data back, so
// recording the run as cancelled would deny a publication that happened.
func TestServingStart_CancelAfterTheCommandStillPublishes(t *testing.T) {
	p := refreshingApp(t, schedulespec.OnFailureKeepServing)
	release := mustOpen(t, "serving start", takeGate(p.writer.AcquireServingConsumerBootGate, p.app.ID))
	before, err := p.store.GetAppDataPublication(p.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	close(p.unblock)
	time.Sleep(200 * time.Millisecond)
	if err := p.writer.Cancel(p.runID); err != nil {
		t.Fatal(err)
	}
	release()
	waitPublicationRun(t, p.store, p.runID, "succeeded")
	after, err := p.store.GetAppDataPublication(p.app.ID)
	if err != nil || after.Generation != before.Generation+1 {
		t.Fatalf("publication after the cancel = %+v err=%v, want generation %d", after, err, before.Generation+1)
	}
	assertRecoveryFenceAvailable(t, p.other, []int64{p.app.ID})
}

// Shutdown cannot wait for a consumer that never finishes starting. The run row
// stays for the next owner, and every fence is free for it.
func TestServingStart_ShutdownAbandonsCompletionWithoutPublishing(t *testing.T) {
	p := refreshingApp(t, schedulespec.OnFailureKeepServing)
	release := mustOpen(t, "serving start", takeGate(p.other.AcquireServingConsumerBootGate, p.app.ID))
	before, err := p.store.GetAppDataPublication(p.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	close(p.unblock)
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	p.abandoned = true
	if p.writer.Stop(ctx) {
		t.Fatal("the run joined while a consumer was still starting")
	}
	release()
	assertRecoveryFenceAvailable(t, p.other, []int64{p.app.ID})
	run, err := p.store.GetScheduleRun(p.runID)
	if err != nil || run.Status != "running" {
		t.Fatalf("abandoned run = %+v err=%v, want it left running", run, err)
	}
	after, err := p.store.GetAppDataPublication(p.app.ID)
	if err != nil || after.Generation != before.Generation {
		t.Fatalf("abandoned run published: %+v err=%v", after, err)
	}
}
