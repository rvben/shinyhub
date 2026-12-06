package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
)

func TestAnalyticsCallStartsAndReusesIsolatedWorkerWithoutCookies(t *testing.T) {
	var spawns atomic.Int32
	p := New()
	p.SetPoolMode("reports", config.IsolationPerSession, 1, 2)
	p.SetPoolAppID("reports", 42)
	p.SetSpawnFunc(func(slug string, slot int) {
		spawns.Add(1)
		if err := p.RegisterElasticWorker(slug, slot, "http://worker.invalid", groupedVersionTransport(strconv.Itoa(slot)), 7, 42); err != nil {
			t.Errorf("register worker: %v", err)
		}
	})
	call := func(userID int64) string {
		req := httptest.NewRequest(http.MethodPost, "/app/reports/mcp", nil)
		ctx := auth.WithUser(req.Context(), &auth.ContextUser{ID: userID, Role: "viewer"})
		req = req.WithContext(WithExpectedDeployment(ctx, 42, 7))
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		return fmt.Sprintf("%d:%s", w.Code, w.Body.String())
	}
	for i, userID := range []int64{12, 12, 15, 12} {
		got := call(userID)
		want := "200:0"
		if userID == 15 {
			want = "200:1"
		}
		if got != want {
			t.Fatalf("call %d for user %d returned %.80q, want %s", i+1, userID, got, want)
		}
	}
	if got := spawns.Load(); got != 2 {
		t.Fatalf("spawned %d workers, want one per caller", got)
	}
}

func TestDelegatedCallRetainsSelectedElasticBackendDuringReregistration(t *testing.T) {
	p := New()
	p.SetPoolMode("reports", config.IsolationGrouped, 4, 1)
	p.SetPoolAppID("reports", 42)
	slot := p.reserveWorker("reports", "")
	register := func(target string) error {
		return p.RegisterElasticWorker("reports", slot, "http://worker.invalid", groupedVersionTransport(target), 7, 42)
	}
	if err := register("first"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/app/reports/mcp", nil)
	ctx := auth.WithUser(req.Context(), &auth.ContextUser{ID: 5, Role: "viewer"})
	req = req.WithContext(WithExpectedDeployment(ctx, 42, 7))
	w := &routeLockPausingWriter{ResponseRecorder: httptest.NewRecorder(), paused: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ServeHTTP(w, req)
	}()
	select {
	case <-w.paused:
	case <-time.After(5 * time.Second):
		close(w.release)
		t.Fatal("proxy did not reach cookie write after selecting worker")
	}
	err := register("replacement")
	close(w.release)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Body.String(); got != "first" {
		t.Fatalf("request for the selected worker was sent to %q", got)
	}
}
