package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/identity"
)

func TestPlatformProbe_CarriesNoIdentity(t *testing.T) {
	srv, got := startEchoBackend(t)
	p := newIdentityProxy(t, srv.URL, true)
	user := &auth.ContextUser{ID: 5, Username: "ana", Role: "admin"}

	r := httptest.NewRequest("GET", "/app/demo/", nil)
	r.Header.Set(identity.HeaderRole, "admin")
	r = r.WithContext(WithPlatformProbe(auth.WithUser(r.Context(), user)))
	p.ServeHTTP(httptest.NewRecorder(), r)

	h := got()
	if h == nil {
		t.Fatal("the probe did not reach the app")
	}
	for name := range h {
		if len(name) >= len(identity.HeaderPrefix) && http.CanonicalHeaderKey(name[:len(identity.HeaderPrefix)]) == http.CanonicalHeaderKey(identity.HeaderPrefix) {
			t.Errorf("a platform probe carried %s: %q", name, h.Get(name))
		}
	}

	// The same request without the mark is a visitor and is identified.
	doIdentityReq(t, p, user, nil)
	if got().Get(identity.HeaderUser) != "ana" {
		t.Fatal("control: an ordinary request lost its identity headers")
	}
}

func TestPlatformProbe_NeverWakesAnApp(t *testing.T) {
	woke := make(chan string, 4)
	newProxy := func() *Proxy {
		p := New()
		p.SetWakeTrigger(func(_ context.Context, slug string) { woke <- slug })
		return p
	}

	p := newProxy()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/app/asleep/mcp", nil)
	start := time.Now()
	p.ServeHTTP(rec, r.WithContext(WithPlatformProbe(r.Context())))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("X-Shinyhub-Reject") != string(ReasonAppNotReady) {
		t.Fatalf("probe of a sleeping app = %d, reject %q; want a 503 the platform owns",
			rec.Code, rec.Header().Get("X-Shinyhub-Reject"))
	}
	if held := time.Since(start); held > time.Second {
		t.Fatalf("the probe was held %s waiting for a wake", held)
	}
	select {
	case slug := <-woke:
		t.Fatalf("a platform probe woke %q", slug)
	case <-time.After(200 * time.Millisecond):
	}

	// Control: the same request from a visitor does wake the app.
	p = newProxy()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/app/asleep/mcp", nil).WithContext(ctx))
	select {
	case <-woke:
	case <-time.After(2 * time.Second):
		t.Fatal("control: an ordinary request did not wake the app")
	}
}

// A page the platform serves in an app's place is not the app's answer.
func TestPlatformProbe_GetsNoPlatformPage(t *testing.T) {
	p := New()
	p.SetPoolSize("demo", 1)
	p.SetAppStatusLookup(func(string) (string, string) { return "deploying", "" })

	// Control: a visitor's page load does get the platform's page.
	page := httptest.NewRecorder()
	p.serveMissPage(page, httptest.NewRequest("GET", "/app/demo/", nil), "demo", nil)
	if page.Code != http.StatusOK || page.Header().Get("X-Shinyhub-Reject") != "" {
		t.Fatalf("control: a visitor got %d, reject %q; want the deploying page", page.Code, page.Header().Get("X-Shinyhub-Reject"))
	}

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/app/demo/", nil)
	p.serveMissPage(rec, r.WithContext(WithPlatformProbe(r.Context())), "demo", nil)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("X-Shinyhub-Reject") != string(ReasonAppNotReady) {
		t.Fatalf("probe = %d, reject %q; want a refusal the platform owns", rec.Code, rec.Header().Get("X-Shinyhub-Reject"))
	}
}

func TestHasRunningBackends(t *testing.T) {
	p := New()
	if p.HasRunningBackends("none") {
		t.Fatal("an unknown app is running")
	}

	p.SetPoolSize("plain", 1)
	if p.HasRunningBackends("plain") {
		t.Fatal("a pool without replicas is running")
	}
	if err := p.RegisterReplica("plain", 0, "http://127.0.0.1:9", nil, 1); err != nil {
		t.Fatal(err)
	}
	if !p.HasRunningBackends("plain") {
		t.Fatal("a registered replica is not running")
	}

	// A frozen spare has a route but would have to be thawed to answer.
	p.SetPoolMode("warm", config.IsolationPerSession, 1, 3)
	p.SetPoolWarmSpares("warm", 1)
	p.SetSpawnFunc(func(string, int) {})
	p.ReconcileElasticWarmSpares("warm")
	if !p.BeginElasticSpareSuspend("warm", 0) {
		t.Fatal("failed to claim the spare for suspend")
	}
	if err := p.RegisterSuspendedElasticWorker("warm", 0, "http://127.0.0.1:9", nil, 7); err != nil {
		t.Fatal(err)
	}
	if !p.HasServingBackends("warm") {
		t.Fatal("control: the frozen spare is not a serving backend")
	}
	if p.HasRunningBackends("warm") {
		t.Fatal("a frozen spare counts as running")
	}

	p.SetPoolMode("live", config.IsolationPerSession, 1, 3)
	if err := p.RegisterElasticWorker("live", 0, "http://127.0.0.1:9", nil, 7); err != nil {
		t.Fatal(err)
	}
	if !p.HasRunningBackends("live") {
		t.Fatal("a running elastic worker is not running")
	}
}

// A probe of an isolated app is no client: it borrows a running worker and
// leaves the pool as it found it.
func TestPlatformProbe_TakesNoElasticWorker(t *testing.T) {
	var served atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served.Add(1) }))
	defer backend.Close()

	spawned := make(chan int, 4)
	p := New()
	p.SetPoolMode("iso", config.IsolationPerSession, 1, 2)
	p.SetSpawnFunc(func(_ string, slot int) { spawned <- slot })

	// No worker is running yet: the probe is refused and starts nothing.
	probe := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/app/iso/mcp", nil)
		p.ServeHTTP(rec, r.WithContext(WithPlatformProbe(r.Context())))
		return rec
	}
	if rec := probe(); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("X-Shinyhub-Reject") != string(ReasonAppNotReady) {
		t.Fatalf("probe of an idle pool = %d, reject %q", rec.Code, rec.Header().Get("X-Shinyhub-Reject"))
	}

	// One worker, taken by a visitor; a second slot is free.
	if err := p.RegisterElasticWorker("iso", 0, backend.URL, nil, 7); err != nil {
		t.Fatal(err)
	}
	visitor := httptest.NewRecorder()
	p.ServeHTTP(visitor, httptest.NewRequest("GET", "/app/iso/", nil))
	if served.Load() != 1 {
		t.Fatalf("setup: the visitor was not served by the worker (status %d)", visitor.Code)
	}

	rec := probe()
	if rec.Code != http.StatusOK || served.Load() != 2 {
		t.Fatalf("probe = %d, served %d; want the running worker to answer", rec.Code, served.Load())
	}
	if cookies := rec.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("the probe was given cookies %v; it is not a client", cookies)
	}
	select {
	case slot := <-spawned:
		t.Fatalf("a platform probe started worker %d", slot)
	case <-time.After(200 * time.Millisecond):
	}

	// Control: a second visitor does take the free slot.
	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/app/iso/", nil))
	select {
	case <-spawned:
	case <-time.After(2 * time.Second):
		t.Fatal("control: a new visitor did not start a worker")
	}
}

// Where a worker without clients is running, the probe asks that one rather
// than a worker holding a visitor's session, and leaves it unassigned.
func TestPlatformProbe_PrefersAWorkerWithoutClients(t *testing.T) {
	var busy, idle atomic.Int32
	busyBackend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { busy.Add(1) }))
	defer busyBackend.Close()
	idleBackend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { idle.Add(1) }))
	defer idleBackend.Close()

	p := New()
	p.SetPoolMode("iso", config.IsolationPerSession, 1, 3)
	p.SetSpawnFunc(func(string, int) {})
	if err := p.RegisterElasticWorker("iso", 0, busyBackend.URL, nil, 7); err != nil {
		t.Fatal(err)
	}
	p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/app/iso/", nil))
	if busy.Load() != 1 {
		t.Fatal("setup: the visitor was not served by worker 0")
	}
	if err := p.RegisterElasticWorker("iso", 1, idleBackend.URL, nil, 7); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("POST", "/app/iso/mcp", nil)
	p.ServeHTTP(httptest.NewRecorder(), r.WithContext(WithPlatformProbe(r.Context())))
	if busy.Load() != 1 || idle.Load() != 1 {
		t.Fatalf("probe went to the visitor's worker (busy %d, idle %d)", busy.Load(), idle.Load())
	}
	p.mu.RLock()
	assigned := p.pools["iso"].workers[1].assignedClients
	p.mu.RUnlock()
	if assigned != 0 {
		t.Fatalf("the probe was bound to the worker it asked (%d clients)", assigned)
	}
}

// A probe answered by a running replica is not traffic: counted as activity it
// would wake a warm-parked replica (the watcher reads LastSeen as resumed
// demand) and postpone hibernation. Both pool kinds are checked.
func TestPlatformProbe_IsNotActivity(t *testing.T) {
	probe := func(p *Proxy, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("POST", path, nil)
		p.ServeHTTP(rec, r.WithContext(WithPlatformProbe(r.Context())))
		return rec
	}

	t.Run("replica pool", func(t *testing.T) {
		srv, got := startEchoBackend(t)
		p := newIdentityProxy(t, srv.URL, true)
		rec := probe(p, "/app/demo/mcp")
		if got() == nil {
			t.Fatalf("setup: the probe did not reach the replica (status %d)", rec.Code)
		}
		if seen := p.LastSeen("demo"); !seen.IsZero() {
			t.Fatalf("a platform probe was recorded as activity at %s", seen)
		}
		if cookies := rec.Result().Cookies(); len(cookies) != 0 {
			t.Fatalf("the probe was given cookies %v; it is not a client", cookies)
		}
		// Control: a visitor is activity.
		p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/app/demo/", nil))
		if p.LastSeen("demo").IsZero() {
			t.Fatal("control: a visitor was not recorded as activity")
		}
	})

	t.Run("elastic pool", func(t *testing.T) {
		var served atomic.Int32
		backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served.Add(1) }))
		defer backend.Close()
		p := New()
		p.SetPoolMode("iso", config.IsolationPerSession, 1, 2)
		p.SetSpawnFunc(func(string, int) {})
		if err := p.RegisterElasticWorker("iso", 0, backend.URL, nil, 7); err != nil {
			t.Fatal(err)
		}
		if rec := probe(p, "/app/iso/mcp"); served.Load() != 1 {
			t.Fatalf("setup: the probe did not reach the worker (status %d)", rec.Code)
		}
		if seen := p.LastSeen("iso"); !seen.IsZero() {
			t.Fatalf("a platform probe was recorded as activity at %s", seen)
		}
		p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/app/iso/", nil))
		if served.Load() != 2 || p.LastSeen("iso").IsZero() {
			t.Fatal("control: a visitor was not served or not recorded as activity")
		}
	})
}
