// internal/worker/agent/register_retry_test.go
package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/worker"
	workerapi "github.com/rvben/shinyhub/internal/worker/api"
)

func TestIsRetryableRegister(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"503 unavailable", worker.ErrControlPlaneUnavailable, true},
		{"connection refused", syscall.ECONNREFUSED, true},
		{"connection reset", syscall.ECONNRESET, true},
		{"wrapped refused (real dial-error shape)", fmt.Errorf("register request: %w", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), true},
		{"wrapped reset", fmt.Errorf("register request: %w", &net.OpError{Op: "read", Err: syscall.ECONNRESET}), true},
		{"permanent 401", errors.New("register: 401 Unauthorized: unauthorized"), false},
		{"permanent bad request", errors.New("register: 400 Bad Request"), false},
	}
	for _, c := range cases {
		if got := isRetryableRegister(c.err); got != c.want {
			t.Errorf("%s: isRetryableRegister = %v, want %v", c.name, got, c.want)
		}
	}
}

// newCountingControlPlane is a TLS control plane (cert signed by ca) whose
// register handler returns the status produced by status(callNum) and, on 200,
// signs a real cert so Bootstrap can complete. calls counts register attempts.
func newCountingControlPlane(t *testing.T, ca *worker.CA, status func(call int32) int, calls *int32) *httptest.Server {
	t.Helper()
	serverCert, err := ca.ServerCertificate()
	if err != nil {
		t.Fatalf("server cert: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/workers/register", func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(calls, 1)
		if code := status(n); code != http.StatusOK {
			http.Error(w, "not ready", code)
			return
		}
		var req workerapi.RegisterRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		certPEM, err := ca.SignWorkerCSR("node-retry", []byte(req.CSRPEM), time.Hour)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(workerapi.RegisterResponse{
			NodeID:   "node-retry",
			CertPEM:  string(certPEM),
			CABundle: string(ca.CertPEM()),
		})
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	return srv
}

func retryTestConfig(cp *httptest.Server, ca *worker.CA, dataDir string) Config {
	return Config{
		ServerURL:     cp.URL,
		Token:         "good-token",
		AdvertiseAddr: "127.0.0.1:18443",
		Tier:          "remote",
		DataDir:       dataDir,
		Version:       "test",
		CAPEM:         ca.CertPEM(),
	}
}

func TestRegisterWithRetry_RetriesThenSucceeds(t *testing.T) {
	ca, err := worker.OpenCA(t.TempDir(), []string{"good-token"})
	if err != nil {
		t.Fatalf("open ca: %v", err)
	}
	var calls int32
	cp := newCountingControlPlane(t, ca, func(n int32) int {
		if n == 1 {
			return http.StatusServiceUnavailable // first attempt: not yet owner
		}
		return http.StatusOK
	}, &calls)
	defer cp.Close()

	ag, err := Bootstrap(context.Background(), retryTestConfig(cp, ca, t.TempDir()))
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if ag.NodeID() != "node-retry" {
		t.Fatalf("node id = %q, want node-retry", ag.NodeID())
	}
	if got := atomic.LoadInt32(&calls); got < 2 {
		t.Fatalf("register calls = %d, want >= 2 (a 503 then a successful retry)", got)
	}
}

func TestRegisterWithRetry_FailFastOnBadToken(t *testing.T) {
	ca, err := worker.OpenCA(t.TempDir(), []string{"good-token"})
	if err != nil {
		t.Fatalf("open ca: %v", err)
	}
	var calls int32
	cp := newCountingControlPlane(t, ca, func(int32) int { return http.StatusUnauthorized }, &calls)
	defer cp.Close()

	if _, err := Bootstrap(context.Background(), retryTestConfig(cp, ca, t.TempDir())); err == nil {
		t.Fatal("expected a fatal error on 401")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("register calls = %d, want exactly 1 (no retry on 401)", got)
	}
}

func TestRegisterWithRetry_RespectsContextCancel(t *testing.T) {
	ca, err := worker.OpenCA(t.TempDir(), []string{"good-token"})
	if err != nil {
		t.Fatalf("open ca: %v", err)
	}
	var calls int32
	cp := newCountingControlPlane(t, ca, func(int32) int { return http.StatusServiceUnavailable }, &calls) // never owner
	defer cp.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = Bootstrap(ctx, retryTestConfig(cp, ca, t.TempDir()))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded (retry must honour ctx)", err)
	}
}

// The control plane recognizes a worker that repeats its join by its key, so the
// key must be on disk before the first request and must be used again.
func TestRegister_KeyOutlivesALostAnswer(t *testing.T) {
	ca, err := worker.OpenCA(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("open ca: %v", err)
	}
	dataDir := t.TempDir()
	keyPath := filepath.Join(dataDir, "agent", "client-key.pem")
	var keys []string
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req workerapi.RegisterRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		csr, err := worker.ParseWorkerCSR([]byte(req.CSRPEM))
		if err != nil {
			t.Errorf("csr: %v", err)
			return
		}
		keys = append(keys, string(csr.RawSubjectPublicKeyInfo))
		if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("key at the time of the request: %v, %v; want a file only the owner can read", info, err)
		}
		if len(keys) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		certPEM, err := ca.SignWorkerCSR("node-1", []byte(req.CSRPEM), time.Hour)
		if err != nil {
			t.Errorf("sign: %v", err)
		}
		_ = json.NewEncoder(w).Encode(workerapi.RegisterResponse{NodeID: "node-1", CertPEM: string(certPEM), CABundle: string(ca.CertPEM())})
	}))
	defer cp.Close()
	cfg := Config{ServerURL: cp.URL, Token: "tok", AdvertiseAddr: "192.0.2.1:9443", Tier: "remote", DataDir: dataDir}

	if _, err := Bootstrap(context.Background(), cfg); err == nil {
		t.Fatal("bootstrap succeeded without an answer")
	}
	if _, err := Bootstrap(context.Background(), cfg); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if len(keys) != 2 || keys[0] != keys[1] {
		t.Errorf("the two joins used %d requests with different keys, want the same key twice", len(keys))
	}
}
