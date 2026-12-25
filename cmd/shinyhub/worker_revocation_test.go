package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/worker"
)

// A process that did not handle the revocation reads it from the store. It has
// to end the response it is streaming from that worker and take the worker's
// routes out, and leave another worker at the same address alone.
func TestSweepRevokedWorkersEndsTheirTrafficInThisProcess(t *testing.T) {
	store := dbtest.New(t)
	ca, err := worker.OpenCA(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	dialer, err := worker.NewMTLSDialer(ca.ControlClientCertificate, ca.Pool())
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		if strings.HasSuffix(r.URL.Path, "/stream") {
			<-r.Context().Done()
		}
	}))
	defer backend.Close()
	defer backend.CloseClientConnections()
	address := backend.Listener.Addr().String()

	prx := proxy.New()
	for _, node := range []string{"revoked", "successor"} {
		w := db.Worker{NodeID: node, Tier: node, AdvertiseAddr: address, Status: "up"}
		if err := store.UpsertWorker(w); err != nil {
			t.Fatal(err)
		}
		transport, err := dialer.Transport(w)
		if err != nil {
			t.Fatal(err)
		}
		prx.SetPoolSize("fixed-"+node, 1)
		if err := prx.RegisterReplica("fixed-"+node, 0, backend.URL, transport, 1); err != nil {
			t.Fatal(err)
		}
		// A route that recovery adopted after a restart sits behind a readiness gate.
		prx.SetPoolSize("adopted-"+node, 1)
		gated := prx.NewReadinessTransport(transport, func(context.Context) error { return nil })
		if err := prx.RegisterReplica("adopted-"+node, 0, backend.URL, gated, 1); err != nil {
			t.Fatal(err)
		}
		prx.SetPoolMode("elastic-"+node, config.IsolationGrouped, 4, 1)
		if err := prx.RegisterElasticWorker("elastic-"+node, 0, backend.URL, transport, 1); err != nil {
			t.Fatal(err)
		}
	}
	front := httptest.NewServer(prx)
	defer front.Close()
	streams := map[string]chan struct{}{}
	for _, node := range []string{"revoked", "successor"} {
		resp, err := http.Get(front.URL + "/app/fixed-" + node + "/stream")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_, _ = resp.Body.Read(make([]byte, 1))
		}()
		streams[node] = ended
	}

	if err := store.RevokeWorker("revoked"); err != nil {
		t.Fatal(err)
	}
	cutter, ok := dialer.(worker.WorkerCutter)
	if !ok {
		t.Fatal("the dialer cannot cut a worker")
	}
	for range 2 { // repeating it is harmless
		if err := sweepRevokedWorkers(store, cutter, prx); err != nil {
			t.Fatal(err)
		}
	}
	// An unroutable worker and a removed route look the same to a visitor, but
	// only a removed route lets the app start a replica elsewhere.
	for _, slug := range []string{"fixed-revoked", "adopted-revoked"} {
		if target := prx.ReplicaTargetURL(slug, 0); target != "" {
			t.Errorf("%s still has a route to %s", slug, target)
		}
	}

	select {
	case <-streams["revoked"]:
	case <-time.After(5 * time.Second):
		t.Error("the response from the revoked worker is still streaming")
	}
	select {
	case <-streams["successor"]:
		t.Error("the response from the other worker ended")
	default:
	}
	for slug, want := range map[string]bool{
		"fixed-revoked": false, "adopted-revoked": false, "elastic-revoked": false,
		"fixed-successor": true, "adopted-successor": true, "elastic-successor": true,
	} {
		rec := httptest.NewRecorder()
		prx.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app/"+slug+"/", nil))
		if got := rec.Body.String() == "a"; got != want {
			t.Errorf("%s: a new visitor reaches the worker = %v, want %v", slug, got, want)
		}
	}
}
