package api

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/worker"
)

// workerAppRemovalTimeout bounds how long an app deletion waits for the workers.
// A worker that needs longer finishes its removal after the wait has ended.
const workerAppRemovalTimeout = 10 * time.Second

// removeAppFromWorkers has the workers that are up delete the files they keep
// for a deleted app, which can be on a worker the app has not run on for a long
// time. What a worker does not confirm stays recorded: RunWorkerAppRemovals asks
// again, and no app with the same slug starts on that worker before.
func (s *Server) removeAppFromWorkers(ctx context.Context, app *db.App) {
	due, err := s.store.ListDueWorkerAppRemovals()
	if err != nil {
		slog.Warn("app delete: list workers; files on them are removed later", "slug", app.Slug, "app", app.ID, "err", err)
		return
	}
	var removals []db.WorkerAppRemoval
	for _, r := range due {
		if r.AppID == app.ID {
			removals = append(removals, r)
		}
	}
	// The deletion goes on when its caller disconnects, and so does this.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerAppRemovalTimeout)
	defer cancel()
	s.finishWorkerAppRemovals(ctx, removals, slog.LevelWarn)
}

// RunWorkerAppRemovals has workers that come back delete the files of apps that
// were deleted meanwhile, until ctx is done.
func (s *Server) RunWorkerAppRemovals(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		due, err := s.store.ListDueWorkerAppRemovals()
		if err != nil {
			slog.Warn("list files of deleted apps on workers", "err", err)
		}
		// A worker that cannot do it, such as one with an older version, fails
		// every time, so that is not worth a warning each round.
		s.finishWorkerAppRemovals(ctx, due, slog.LevelDebug)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// finishWorkerAppRemovals asks all workers at the same time and returns when
// each has answered or failed. The removals of one worker are done in turn.
func (s *Server) finishWorkerAppRemovals(ctx context.Context, removals []db.WorkerAppRemoval, failed slog.Level) {
	if s.workerDialer == nil {
		return
	}
	perNode := map[string][]db.WorkerAppRemoval{}
	for _, r := range removals {
		perNode[r.NodeID] = append(perNode[r.NodeID], r)
	}
	var wg sync.WaitGroup
	for node, removals := range perNode {
		wg.Go(func() {
			for _, r := range removals {
				if err := s.finishWorkerAppRemoval(ctx, r); err != nil {
					slog.Log(ctx, failed, "worker did not confirm the removal of a deleted app's files; it is asked again", "slug", r.Slug, "app", r.AppID, "node", node, "err", err)
					if errors.Is(err, worker.ErrFilesNotRemoved) {
						continue // it says nothing about the next app's files
					}
					return
				}
				slog.Info("worker removed the files of a deleted app", "slug", r.Slug, "app", r.AppID, "node", node)
			}
		})
	}
	wg.Wait()
}

func (s *Server) finishWorkerAppRemoval(ctx context.Context, r db.WorkerAppRemoval) error {
	w, err := s.store.GetWorker(r.NodeID)
	if err != nil {
		return err
	}
	if err := worker.RemoveAppFiles(ctx, s.workerDialer, *w, r.Slug, r.AppID); err != nil {
		return err
	}
	return s.store.CompleteWorkerAppRemoval(r.NodeID, r.AppID)
}
