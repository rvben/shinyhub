package worker

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

// TestMTLSDialer_RefusesRevokedWorker asserts the control plane refuses to dial
// a revoked worker, so a control->worker connection is rejected immediately even
// while the worker's certificate is still within its TTL. This is defense in
// depth: routing already excludes revoked (down) workers, but a caller holding a
// stale db.Worker must not be able to reach a revoked node.
func TestMTLSDialer_RefusesRevokedWorker(t *testing.T) {
	mint := func() (tls.Certificate, error) {
		return selfSignedCert(t, time.Now().Add(-time.Minute), time.Now().Add(time.Hour)), nil
	}
	d, err := NewMTLSDialer(mint, nil)
	if err != nil {
		t.Fatalf("NewMTLSDialer: %v", err)
	}
	w := db.Worker{NodeID: "node-a", AdvertiseAddr: "10.0.0.5:8443", RevokedAt: "2026-01-01 00:00:00"}

	if _, _, err := d.DialWorker(w); err == nil {
		t.Fatal("DialWorker dialed a revoked worker")
	}
	if _, err := d.Transport(w); err == nil {
		t.Fatal("Transport returned a transport for a revoked worker")
	}
}

// Cutting a worker reaches what a transport handed out earlier still does: a
// response that is streaming ends, and a new request no longer gets there. A
// transport to another worker is not affected.
func TestMTLSDialer_CutWorkerEndsStreamsAndRefusesNewConnections(t *testing.T) {
	mint := func() (tls.Certificate, error) {
		return selfSignedCert(t, time.Now().Add(-time.Minute), time.Now().Add(time.Hour)), nil
	}
	d, err := NewMTLSDialer(mint, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()
	open := func(nodeID string) (http.RoundTripper, io.ReadCloser) {
		t.Helper()
		tr, err := d.Transport(db.Worker{NodeID: nodeID, AdvertiseAddr: srv.Listener.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(httptest.NewRequest(http.MethodGet, srv.URL, nil))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		return tr, resp.Body
	}
	ended := func(body io.Reader) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := body.Read(make([]byte, 1))
			done <- err
		}()
		return done
	}
	badTransport, badBody := open("bad")
	goodTransport, goodBody := open("good")
	bad, good := ended(badBody), ended(goodBody)

	if n := d.(WorkerCutter).CutWorker("bad"); n != 1 {
		t.Errorf("closed %d connections, want 1", n)
	}
	select {
	case err := <-bad:
		if err == nil {
			t.Error("the stream delivered data after the cut")
		}
	case <-time.After(5 * time.Second):
		t.Error("the stream is still open after the cut")
	}
	if resp, err := badTransport.RoundTrip(httptest.NewRequest(http.MethodGet, srv.URL, nil)); err == nil {
		resp.Body.Close()
		t.Error("an existing transport still reaches the worker")
	}
	select {
	case err := <-good:
		t.Errorf("the stream of another worker ended: %v", err)
	default:
	}
	resp, err := goodTransport.RoundTrip(httptest.NewRequest(http.MethodGet, srv.URL, nil))
	if err != nil {
		t.Fatalf("another worker is refused: %v", err)
	}
	resp.Body.Close()
}
