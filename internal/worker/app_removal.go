package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/rvben/shinyhub/internal/db"
)

// AppRemovals keeps which deleted apps a worker may still have files of.
// *db.Store satisfies it.
type AppRemovals interface {
	ListWorkerAppRemovals(nodeID string) ([]db.WorkerAppRemoval, error)
	CompleteWorkerAppRemoval(nodeID string, appID int64) error
}

// FinishAppRemovals has w delete the files of deleted apps that had one of the
// slugs. It comes before anything that lets an app with such a slug use the
// worker: files from before the worker recorded owners look like the new app's.
func FinishAppRemovals(ctx context.Context, dialer ElasticWorkerDialer, store AppRemovals, w db.Worker, slugs ...string) error {
	removals, err := store.ListWorkerAppRemovals(w.NodeID)
	if err != nil {
		return err
	}
	for _, r := range removals {
		if !slices.Contains(slugs, r.Slug) {
			continue
		}
		if err := RemoveAppFiles(ctx, dialer, w, r.Slug, r.AppID); err != nil {
			return fmt.Errorf("worker %q may still have files of a deleted app named %q: %w", w.NodeID, r.Slug, err)
		}
		if err := store.CompleteWorkerAppRemoval(w.NodeID, r.AppID); err != nil {
			return err
		}
	}
	return nil
}

// ErrFilesNotRemoved is a worker's answer that it could not delete the files of
// this one app.
var ErrFilesNotRemoved = errors.New("the worker could not remove them; its log has the reason")

// RemoveAppFiles has a worker delete the files it keeps for a deleted app. The
// worker answers when they are gone, and also when it had none.
func RemoveAppFiles(ctx context.Context, dialer ElasticWorkerDialer, w db.Worker, slug string, appID int64) error {
	client, base, err := dialer.DialWorker(w)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/v1/apps/%s/%d", base, url.PathEscape(slug), appID), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusNotFound:
		return errors.New("the worker is too old to remove them; update it to the version of the hub")
	}
	if resp.StatusCode == http.StatusInternalServerError {
		return ErrFilesNotRemoved
	}
	return fmt.Errorf("worker app removal returned %d", resp.StatusCode)
}
