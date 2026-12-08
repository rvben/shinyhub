package proxy_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/proxy"
)

// A probe shed by a degraded pool must not ask the pool to grow; a visitor
// shed the same way does.
func TestPlatformProbe_DegradedPoolIsNotExpanded(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer backend.Close()

	p := proxy.New()
	p.SetPoolSize("demo", 2)
	p.SetPoolCap("demo", 1)
	if err := p.RegisterReplica("demo", 0, backend.URL, nil, 0); err != nil {
		t.Fatal(err)
	}
	held := make(chan struct{})
	go func() {
		defer close(held)
		p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/app/demo/", nil))
	}()
	defer func() { close(release); <-held }()
	waitForCount(p, "demo", func(c []int64) bool { return len(c) > 0 && c[0] >= 1 })

	woke := make(chan string, 4)
	p.SetWakeTrigger(func(_ context.Context, slug string) { woke <- slug })

	shed := func(ctx context.Context) {
		t.Helper()
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app/demo/", nil).WithContext(ctx))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want the degraded pool to shed", rec.Code)
		}
	}

	shed(proxy.WithPlatformProbe(context.Background()))
	select {
	case <-woke:
		t.Fatal("a platform probe asked a degraded pool to expand")
	case <-time.After(200 * time.Millisecond):
	}

	shed(context.Background())
	select {
	case <-woke:
	case <-time.After(time.Second):
		t.Fatal("control: a visitor shed by a degraded pool did not trigger expansion")
	}
}
