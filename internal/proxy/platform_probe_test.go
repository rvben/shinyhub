package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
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

	page := httptest.NewRecorder()
	p.serveMissPage(page, httptest.NewRequest("POST", "/app/demo/mcp", nil), "demo", nil)
	if page.Code != http.StatusOK || page.Header().Get("X-Shinyhub-Reject") != "" {
		t.Fatalf("control: a visitor got %d, reject %q; want the deploying page", page.Code, page.Header().Get("X-Shinyhub-Reject"))
	}

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/app/demo/mcp", nil)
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
