package api

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/worker"
)

// workerAppRemovalTimeout bounds how long an app deletion waits for the workers.
// A worker that needs longer finishes its removal after the wait has ended.
const workerAppRemovalTimeout = 10 * time.Second

// removeAppFromWorkers has every reachable worker delete the files it keeps for
// app, which can be on a worker the app has not run on for a long time. It is
// best effort: a worker that is offline or fails keeps the files until another
// app with the same slug starts on it, which removes them before it runs.
func (s *Server) removeAppFromWorkers(ctx context.Context, app *db.App) {
	if s.workerDialer == nil {
		return
	}
	workers, err := s.store.ListWorkers()
	if err != nil {
		slog.Warn("app delete: list workers; files on them stay until the slug is used again", "slug", app.Slug, "app", app.ID, "err", err)
		return
	}
	// The deletion goes on when its caller disconnects, and so does this.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerAppRemovalTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, w := range workers {
		if w.Revoked() {
			continue
		}
		if w.Status != "up" {
			slog.Info("app delete: worker is not up; files it has of the app stay until the slug is used again", "slug", app.Slug, "app", app.ID, "node", w.NodeID, "status", w.Status)
			continue
		}
		wg.Add(1)
		go func(w db.Worker) {
			defer wg.Done()
			if err := worker.RemoveAppFiles(ctx, s.workerDialer, w, app.Slug, app.ID); err != nil {
				slog.Warn("app delete: worker did not confirm the removal of the app's files", "slug", app.Slug, "app", app.ID, "node", w.NodeID, "err", err)
			}
		}(*w)
	}
	wg.Wait()
}
