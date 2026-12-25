package worker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// The agent listener is reachable from the network, and the TLS handshake and
// request headers come before the client certificate is checked. A peer that
// connects and then sends nothing must be dropped, or enough of them exhaust
// the worker's file descriptors.
func TestAgentServer_DropsSilentPeer(t *testing.T) {
	const timeout = 300 * time.Millisecond
	saved := agentReadHeaderTimeout
	agentReadHeaderTimeout = timeout
	t.Cleanup(func() { agentReadHeaderTimeout = saved })

	ca, err := OpenCA(t.TempDir(), []string{"tok"})
	if err != nil {
		t.Fatalf("OpenCA: %v", err)
	}
	serverCert, err := ca.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatalf("ServerCertificate: %v", err)
	}
	caSource, err := NewCAHolder(ca.CertPEM())
	if err != nil {
		t.Fatalf("NewCAHolder: %v", err)
	}
	srv := NewAgentServer(AgentServerConfig{
		ListenAddr: "127.0.0.1:0",
		CertSource: NewCertHolder(serverCert),
		CASource:   caSource,
		NodeID:     "node-a",
	})
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.ServeListener(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("ServeListener: %v", err)
		}
	})

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	start := time.Now()
	_ = conn.SetReadDeadline(start.Add(timeout + 5*time.Second))
	_, err = conn.Read(make([]byte, 1))
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("silent peer still connected after %v", time.Since(start).Round(time.Millisecond))
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && err == nil {
		t.Fatalf("read from silent connection returned data, want it closed")
	}
}

// The data plane proxies long-running responses and WebSockets through the
// agent listener, so no deadline may cover a whole request.
func TestAgentServer_LeavesRequestsWithoutDeadline(t *testing.T) {
	s := newAgentHTTPServer(http.NotFoundHandler())
	if s.ReadTimeout != 0 || s.WriteTimeout != 0 {
		t.Errorf("ReadTimeout = %v, WriteTimeout = %v, want both unset", s.ReadTimeout, s.WriteTimeout)
	}
	if s.ReadHeaderTimeout <= 0 || s.IdleTimeout <= 0 || s.MaxHeaderBytes <= 0 {
		t.Errorf("ReadHeaderTimeout = %v, IdleTimeout = %v, MaxHeaderBytes = %d, want all set",
			s.ReadHeaderTimeout, s.IdleTimeout, s.MaxHeaderBytes)
	}
}
