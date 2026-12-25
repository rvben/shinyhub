package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/worker"
)

// workerRevocationSweepInterval bounds how long a process that did not handle
// the revocation itself keeps serving visitors from the revoked worker.
const workerRevocationSweepInterval = 5 * time.Second

func runWorkerRevocationSweep(ctx context.Context, store *db.Store, cutter worker.WorkerCutter, prx *proxy.Proxy) {
	ticker := time.NewTicker(workerRevocationSweepInterval)
	defer ticker.Stop()
	for {
		if err := sweepRevokedWorkers(store, cutter, prx); err != nil && ctx.Err() == nil {
			slog.Warn("worker revocation sweep failed; retrying", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweepRevokedWorkers ends what this process still has with every revoked
// worker. Repeating it for a worker that has nothing left does nothing.
func sweepRevokedWorkers(store *db.Store, cutter worker.WorkerCutter, prx *proxy.Proxy) error {
	workers, err := store.ListWorkers()
	if err != nil {
		return err
	}
	for _, w := range workers {
		if !w.Revoked() {
			continue
		}
		connections := cutter.CutWorker(w.NodeID)
		routes := prx.DropWorkerBackends(w.NodeID)
		if connections+routes > 0 {
			slog.Info("ended the traffic of a revoked worker", "node", w.NodeID, "connections", connections, "routes", routes)
		}
	}
	return nil
}
