package jobs_test

import (
	"testing"

	"github.com/rvben/shinyhub/internal/process"
)

// A run that a deploy owes can wait behind an ordinary run. If another
// deployment begins meanwhile, the producer is not started for the old bundle.
// When that deployment fails, the old bundle stays current and is still owed
// the run, without anyone asking for a retry.
func TestDeployObligation_OvertakenByAFailedDeploymentStaysOwed(t *testing.T) {
	store, app, schedule := publicationHandoffFixture(t)
	runtime := &fakeRuntime{exitInfo: process.ExitInfo{Code: 0}}
	m := publicationHandoffManager(t, store, t.TempDir(), runtime)
	serving, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReconcileDeployObligationsForDeployment(app.ID, serving.ID); err != nil {
		t.Fatal(err)
	}
	dispatch := func() int64 {
		t.Helper()
		obligation, err := store.ClaimNextDeployObligationFor(app.ID, serving.ID)
		if err != nil {
			t.Fatalf("claim the owed run: %v", err)
		}
		runID, err := m.RunDeployObligation(obligation)
		if err != nil {
			t.Fatal(err)
		}
		return runID
	}

	release := m.AcquireProducerGates([]int64{schedule})
	overtaken := dispatch()
	next, err := store.BeginDeployment(app.ID, "v2", t.TempDir())
	release()
	if err != nil {
		t.Fatal(err)
	}
	waitPublicationRun(t, store, overtaken, "interrupted")
	runtime.mu.Lock()
	calls := runtime.calls
	runtime.mu.Unlock()
	if calls != 0 {
		t.Errorf("producer started %d times during the new deployment, want 0", calls)
	}
	if err := store.FailDeployment(next.ID); err != nil {
		t.Fatal(err)
	}
	waitPublicationRun(t, store, dispatch(), "succeeded")
}
