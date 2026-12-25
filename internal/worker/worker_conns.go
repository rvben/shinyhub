package worker

import (
	"context"
	"fmt"
	"net"
	"sync"
)

// WorkerCutter is an AgentDialer that can end all contact with one worker.
type WorkerCutter interface {
	// CutWorker closes the open connections to the worker, whatever they
	// carry, refuses new ones and returns how many it closed.
	CutWorker(nodeID string) int
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// workerConns knows the open connections to each worker, so that a revocation
// can end a response that is still streaming or an upgrade that is still being
// answered. Neither can be found from the routes, and a transport handed out
// earlier, for example to a replica that is still starting, keeps dialing.
type workerConns struct {
	mu   sync.Mutex
	open map[string]map[*workerConn]struct{}
	cuts map[string]bool
}

func newWorkerConns() *workerConns {
	return &workerConns{open: map[string]map[*workerConn]struct{}{}, cuts: map[string]bool{}}
}

// workerConn is a connection that workerConns forgets once it is closed.
type workerConn struct {
	net.Conn
	forget func()
}

func (c *workerConn) Close() error {
	c.forget()
	return c.Conn.Close()
}

// NetConn returns the connection to the worker's host, for its socket options.
func (c *workerConn) NetConn() net.Conn { return c.Conn }

func (t *workerConns) dialer(nodeID string, dial dialFunc) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		raw, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		conn := &workerConn{Conn: raw}
		conn.forget = func() { t.forget(nodeID, conn) }
		if !t.add(nodeID, conn) {
			_ = raw.Close()
			return nil, fmt.Errorf("worker %q is revoked", nodeID)
		}
		return conn, nil
	}
}

func (t *workerConns) add(nodeID string, conn *workerConn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cuts[nodeID] {
		return false
	}
	if t.open[nodeID] == nil {
		t.open[nodeID] = map[*workerConn]struct{}{}
	}
	t.open[nodeID][conn] = struct{}{}
	return true
}

func (t *workerConns) forget(nodeID string, conn *workerConn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.open[nodeID], conn)
	if len(t.open[nodeID]) == 0 {
		delete(t.open, nodeID)
	}
}

func (t *workerConns) cut(nodeID string) int {
	t.mu.Lock()
	t.cuts[nodeID] = true
	conns := t.open[nodeID]
	delete(t.open, nodeID)
	t.mu.Unlock()
	for conn := range conns {
		_ = conn.Conn.Close()
	}
	return len(conns)
}
