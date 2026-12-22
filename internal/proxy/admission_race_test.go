package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
)

// holdFirst returns a hook that keeps the first n callers waiting until all n
// have arrived, so each has decided on a snapshot taken before any other acted.
// Later callers pass straight through.
func holdFirst(n int) func() {
	var mu sync.Mutex
	arrived := 0
	ready := make(chan struct{})
	return func() {
		mu.Lock()
		arrived++
		if arrived == n {
			close(ready)
		}
		mu.Unlock()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
		}
	}
}

// Two new visitors that both chose the same ready per_session worker must not
// share it: the one that binds second is placed on a worker of its own.
func TestElasticRouting_ConcurrentNewClientsNeverShareAPerSessionWorker(t *testing.T) {
	const slug = "solo"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	p := New()
	p.SetPoolMode(slug, config.IsolationPerSession, 0, 2)
	p.SetSpawnFunc(func(string, int) {})
	if err := p.RegisterElasticWorker(slug, 0, backend.URL, nil, 1); err != nil {
		t.Fatal(err)
	}
	p.beforeElasticBind = holdFirst(2)

	codes := make(chan int, 2)
	for range 2 {
		go func() { codes <- coldGet(p, slug).Code }()
	}
	got := map[int]int{}
	for range 2 {
		got[<-codes]++
	}
	if got[http.StatusNoContent] != 1 || got[http.StatusOK] != 1 {
		t.Errorf("responses = %v, want one served by the worker and one loading page", got)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if len(pool.workers) != 2 {
		t.Errorf("workers = %d, want 2", len(pool.workers))
	}
	for id, w := range pool.workers {
		if w.assignedClients != 1 {
			t.Errorf("worker %d serves %d clients, want 1", id, w.assignedClients)
		}
	}
}

// Requests that all saw a free place on the same replica must not all take it:
// the cap holds however the requests interleave.
func TestProxy_SessionCapHoldsForConcurrentNewSessions(t *testing.T) {
	const slug = "capped"
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	p := New()
	p.SetPoolSize(slug, 1)
	if err := p.RegisterReplica(slug, 0, backend.URL, nil, 1); err != nil {
		t.Fatal(err)
	}
	p.SetPoolCap(slug, 1)
	p.beforeReplicaReserve = holdFirst(2)
	refused := make(chan AccessLogEntry, 2)
	p.SetAccessLogger(func(entry AccessLogEntry) {
		if entry.Status == http.StatusServiceUnavailable {
			refused <- entry
		}
	})

	codes := make(chan int, 2)
	for range 2 {
		go func() { codes <- coldGet(p, slug).Code }()
	}
	// The refused request answers while the admitted one still runs.
	select {
	case code := <-codes:
		if code != http.StatusServiceUnavailable {
			t.Errorf("first answer = %d, want the 503 of the request over the cap", code)
		}
	case <-time.After(5 * time.Second):
		t.Error("both requests were admitted to a replica with one place")
	}
	close(release)
	if t.Failed() {
		return
	}
	if code := <-codes; code != http.StatusNoContent {
		t.Errorf("admitted request = %d, want 204", code)
	}
	if entry := <-refused; entry.ReplicaIndex != -1 || entry.DeploymentID != 0 {
		t.Errorf("refused request logged for replica %d of deployment %d, want neither", entry.ReplicaIndex, entry.DeploymentID)
	}
}
