package worker

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// TestDeadPeerTransport_RepeatsOnlyOnANewConnection fails every connection that
// was in the pool. Working through all of them would take one dead-peer timeout
// each when the worker host is gone.
func TestDeadPeerTransport_RepeatsOnlyOnANewConnection(t *testing.T) {
	const pooled = 4
	var warm sync.WaitGroup
	warm.Add(pooled)
	var old sync.Map
	var broken atomic.Bool
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !broken.Load() {
			// All warm-up requests are in flight at once, one connection each.
			old.Store(r.RemoteAddr, true)
			warm.Done()
			warm.Wait()
			return
		}
		attempts.Add(1)
		if _, ok := old.Load(r.RemoteAddr); ok {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		}
	}))
	defer srv.Close()
	transport := &deadPeerTransport{Transport: &http.Transport{MaxIdleConnsPerHost: pooled}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	get := func() error {
		resp, err := client.Get(srv.URL)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	var wg sync.WaitGroup
	for range pooled {
		wg.Go(func() {
			if err := get(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	broken.Store(true)
	if err := get(); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("attempts = %d, want 2: one pooled connection, then a new one", got)
	}
}
