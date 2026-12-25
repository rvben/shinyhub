package proxy

import "net/http"

// workerTransport is a backend transport that leads to one remote worker. The
// node id identifies the worker where an address does not: a machine that
// enrolls again keeps its address and gets a new id.
type workerTransport interface {
	WorkerNodeID() string
}

func workerNodeOf(base http.RoundTripper) string {
	if t, ok := base.(workerTransport); ok {
		return t.WorkerNodeID()
	}
	return ""
}

// DropWorkerBackends removes every route to the worker nodeID, in fixed and
// elastic pools and in generations being prepared or drained, and returns how
// many there were. Connections that are already open are not its concern: they
// belong to the worker's dialer, which knows all of them.
func (p *Proxy) DropWorkerBackends(nodeID string) int {
	if nodeID == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	routes := 0
	for slug, pool := range p.pools {
		clearSlots := func(slots []*replicaBackend) (dropped int) {
			for i, backend := range slots {
				if backend != nil && backend.workerNode == nodeID {
					slots[i] = nil
					dropped++
				}
			}
			return dropped
		}
		if dropped := clearSlots(pool.replicas); dropped > 0 {
			p.clearWSReady(slug)
			routes += dropped
		}
		for _, generation := range pool.candidates {
			routes += clearSlots(generation)
		}
		for _, generation := range pool.drainingGenerations {
			routes += clearSlots(generation)
		}
		for slotID, backend := range pool.workers {
			if backend.workerNode == nodeID {
				p.deregisterElasticWorkerLocked(slug, slotID)
				routes++
			}
		}
	}
	return routes
}
