package worker

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"syscall"
	"time"
)

const workerDialTimeout = 10 * time.Second

// workerDeadPeerTimeout bounds how long a request waits on one connection to a
// worker host that has gone away without closing it (power loss, a cut network).
// It matches the dial timeout: a request that finds its pooled connection dead
// is repeated at most once, on a new connection.
const workerDeadPeerTimeout = workerDialTimeout

// deadPeerMaxBody is the largest request body the bound applies to. It fits the
// receive buffer of a live peer. A larger body can fill that buffer while the
// app behind it is slow to read, and the kernel then ends the connection as it
// would for a dead peer.
const deadPeerMaxBody = 32 << 10

// deadPeerTransport is a pooled transport whose requests give up on a dead
// worker host while they wait for the response to begin. The bound is lifted
// once it does: a response can be a long-lived stream, which has to ride out a
// short network interruption. A request with a large or unknown body length gets
// no bound.
type deadPeerTransport struct {
	*http.Transport
	node string
}

// WorkerNodeID names the worker this transport leads to, so the proxy can tell
// which routes are its.
func (t *deadPeerTransport) WorkerNodeID() string { return t.node }

func (t *deadPeerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	hasBody := req.Body != nil && req.Body != http.NoBody
	if hasBody && (req.ContentLength <= 0 || req.ContentLength > deadPeerMaxBody) {
		return t.Transport.RoundTrip(req)
	}
	var mu sync.Mutex
	var conn net.Conn
	attempts := 0
	// GotConn and GotFirstResponseByte run before the connection can return to
	// the pool, so neither can change the bound of another request.
	trace := &httptrace.ClientTrace{
		// The transport repeats a GET whose pooled connection failed. The other
		// pooled connections go to the same host and may each take the full
		// bound to fail, so the repeat gets a new one.
		GetConn: func(string) {
			if attempts++; attempts > 1 {
				t.CloseIdleConnections()
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			defer mu.Unlock()
			conn = info.Conn
			setDeadPeerTimeout(conn, workerDeadPeerTimeout)
		},
		GotFirstResponseByte: func() {
			mu.Lock()
			defer mu.Unlock()
			setDeadPeerTimeout(conn, 0)
		},
	}
	return t.Transport.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
}

// setDeadPeerTimeout closes c once data sent on it has gone unacknowledged for
// d, or lifts that bound when d is zero. A failure is logged and otherwise
// ignored: the response-header timeout still bounds the request.
func setDeadPeerTimeout(c net.Conn, d time.Duration) {
	sc, ok := socketOf(c).(syscall.Conn)
	if !ok {
		return
	}
	raw, err := sc.SyscallConn()
	if err == nil {
		err = setUserTimeout(raw, d)
	}
	if err != nil {
		slog.Debug("worker connection: dead-peer timeout not set", "err", err)
	}
}

// socketOf returns the socket under c. A TLS connection wraps the tracked one,
// which wraps the socket.
func socketOf(c net.Conn) net.Conn {
	for {
		outer, ok := c.(interface{ NetConn() net.Conn })
		if !ok {
			return c
		}
		c = outer.NetConn()
	}
}
