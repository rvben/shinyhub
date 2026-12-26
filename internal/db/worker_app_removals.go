package db

import "fmt"

// WorkerAppRemoval is a deleted app whose files a worker has not yet confirmed
// to be gone. Rows are written with the deletion, for every worker, because a
// worker keeps the files of an app that ran on it long ago. They are removed
// when the worker confirms, or with the worker.
type WorkerAppRemoval struct {
	NodeID string
	AppID  int64
	Slug   string
}

// insertWorkerAppRemovals records the app with slug for every worker that is
// not revoked. It runs in the transaction that deletes the app.
const insertWorkerAppRemovals = `
	INSERT INTO worker_app_removals (node_id, app_id, slug)
	SELECT w.node_id, a.id, a.slug FROM workers w, apps a
	WHERE a.slug = ? AND w.revoked_at = ''
	ON CONFLICT (node_id, app_id) DO NOTHING`

// ListWorkerAppRemovals returns what the worker still has to remove.
func (s *Store) ListWorkerAppRemovals(nodeID string) ([]WorkerAppRemoval, error) {
	return s.queryWorkerAppRemovals(`SELECT node_id, app_id, slug FROM worker_app_removals WHERE node_id = ? ORDER BY app_id`, nodeID)
}

// ListDueWorkerAppRemovals returns what the workers that are up still have to
// remove.
func (s *Store) ListDueWorkerAppRemovals() ([]WorkerAppRemoval, error) {
	return s.queryWorkerAppRemovals(`
		SELECT r.node_id, r.app_id, r.slug
		FROM worker_app_removals r JOIN workers w ON w.node_id = r.node_id
		WHERE w.status = 'up' AND w.revoked_at = ''
		ORDER BY r.node_id, r.app_id`)
}

func (s *Store) queryWorkerAppRemovals(query string, args ...any) ([]WorkerAppRemoval, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list worker app removals: %w", err)
	}
	defer rows.Close()
	var out []WorkerAppRemoval
	for rows.Next() {
		var r WorkerAppRemoval
		if err := rows.Scan(&r.NodeID, &r.AppID, &r.Slug); err != nil {
			return nil, fmt.Errorf("list worker app removals: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CompleteWorkerAppRemoval records that the worker has no files of the app.
func (s *Store) CompleteWorkerAppRemoval(nodeID string, appID int64) error {
	if _, err := s.db.Exec(`DELETE FROM worker_app_removals WHERE node_id = ? AND app_id = ?`, nodeID, appID); err != nil {
		return fmt.Errorf("complete removal of app %d from worker %q: %w", appID, nodeID, err)
	}
	return nil
}
