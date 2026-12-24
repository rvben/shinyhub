//go:build linux

package worker

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rvben/shinyhub/internal/db"
)

func userTimeout(t *testing.T, c net.Conn) time.Duration {
	t.Helper()
	raw, err := c.(*tls.Conn).NetConn().(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var ms int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		ms, sockErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	}); err != nil {
		t.Fatal(err)
	}
	if sockErr != nil {
		t.Fatal(sockErr)
	}
	return time.Duration(ms) * time.Millisecond
}

// TestMTLSDialer_BoundsADeadWorkerOnlyUntilTheResponseBegins checks the socket
// rather than a real outage, which needs privileges to stage. A request on a
// connection to a vanished host otherwise waits out the 120s header timeout,
// and a bound that outlived the headers would cut the start, run-once and wait
// streams on a short network interruption. It covers the transport of
// control-plane calls and the one visitor requests are proxied over.
func TestMTLSDialer_BoundsADeadWorkerOnlyUntilTheResponseBegins(t *testing.T) {
	small := strings.Repeat("x", deadPeerMaxBody)
	requests := []struct {
		name string
		body func() io.Reader
		want time.Duration
	}{
		{"no body", func() io.Reader { return nil }, workerDeadPeerTimeout},
		{"small body", func() io.Reader { return strings.NewReader(small) }, workerDeadPeerTimeout},
		// A live app that is slow to read an upload must not be cut off.
		{"large body", func() io.Reader { return strings.NewReader(small + "x") }, 0},
		{"body of unknown length", func() io.Reader { return struct{ io.Reader }{strings.NewReader(small)} }, 0},
	}
	for _, path := range []string{"control plane call", "visitor request"} {
		t.Run(path, func(t *testing.T) {
			ca, err := OpenCA(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			cert, err := ca.ServerCertificate("node-a" + nodeIDSANSuffix)
			if err != nil {
				t.Fatal(err)
			}
			ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
			if err != nil {
				t.Fatal(err)
			}
			received := make(chan struct{})
			respond := make(chan struct{})
			finish := make(chan struct{})
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				received <- struct{}{}
				<-respond
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-finish
			})}
			go func() { _ = srv.Serve(ln) }()
			defer srv.Close()

			dialer := buildTestDialer(t, ca)
			node := db.Worker{NodeID: "node-a", AdvertiseAddr: ln.Addr().String(), Status: "up"}
			builder := NewReplicaTransportBuilder(dialer, newStubWorkerStore(node))
			var first net.Conn
			for _, tc := range requests {
				var transport http.RoundTripper
				if path == "visitor request" {
					transport, err = builder.TransportForReplica(&db.Replica{Provider: ProviderRemoteDocker, WorkerID: "node-a"})
				} else {
					var client *http.Client
					if client, _, err = dialer.DialWorker(node); err == nil {
						transport = client.Transport
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				conns := make(chan net.Conn, 1)
				ctx, cancel := context.WithTimeout(httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) { conns <- info.Conn },
				}), 30*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+node.AdvertiseAddr+"/", tc.body())
				if err != nil {
					t.Fatal(err)
				}
				type result struct {
					resp *http.Response
					err  error
				}
				done := make(chan result, 1)
				go func() {
					resp, err := transport.RoundTrip(req)
					done <- result{resp, err}
				}()
				select {
				case <-received:
				case res := <-done:
					t.Fatalf("%s: ended before the worker saw it: %v", tc.name, res.err)
				}
				conn := <-conns
				if got := userTimeout(t, conn); got != tc.want {
					t.Errorf("%s: bound while waiting for headers = %v, want %v", tc.name, got, tc.want)
				}
				respond <- struct{}{}
				res := <-done
				if res.err != nil {
					t.Fatal(res.err)
				}
				if got := userTimeout(t, conn); got != 0 {
					t.Errorf("%s: bound while streaming the response = %v, want none", tc.name, got)
				}
				finish <- struct{}{}
				_, _ = io.Copy(io.Discard, res.resp.Body)
				res.resp.Body.Close()

				if first == nil {
					first = conn
				} else if conn != first {
					t.Errorf("%s: did not reuse the pooled connection", tc.name)
				}
			}
		})
	}
}
