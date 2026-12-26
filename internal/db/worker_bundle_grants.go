package db

import (
	"fmt"
	"log/slog"
	"time"
)

// A bundle grant lets one worker download one app bundle for a short time. It
// is written before the worker is told to run the app, and it is in the database
// because the worker may ask any instance for the bundle. Its times come from
// the database, so they do not depend on the instances' clocks agreeing.

// GrantWorkerBundle lets a worker download the bundle with digest for ttl from
// now, extending a grant it already has.
func (s *Store) GrantWorkerBundle(nodeID, digest string, ttl time.Duration) error {
	seconds := int(ttl / time.Second)
	if nodeID == "" || digest == "" || seconds <= 0 {
		return fmt.Errorf("invalid bundle grant for worker %q, digest %q, %s", nodeID, digest, ttl)
	}
	if _, err := s.db.Exec(`
		INSERT INTO worker_bundle_grants (node_id, content_digest, expires_at)
		VALUES (?, ?, `+s.d.nowPlusSeconds(seconds)+`)
		ON CONFLICT(node_id, content_digest) DO UPDATE SET expires_at = excluded.expires_at`,
		nodeID, digest); err != nil {
		return fmt.Errorf("grant bundle to worker %q: %w", nodeID, err)
	}
	// An expired row grants nothing, so one that stays is only a wasted row.
	if _, err := s.db.Exec(`DELETE FROM worker_bundle_grants WHERE expires_at <= ` + s.d.now()); err != nil {
		slog.Warn("remove expired bundle grants", "err", err)
	}
	return nil
}

// WorkerMayFetchBundle reports whether a worker holds a grant for digest that
// has not expired.
func (s *Store) WorkerMayFetchBundle(nodeID, digest string) (bool, error) {
	var granted bool
	if err := s.db.QueryRow(`
		SELECT EXISTS (SELECT 1 FROM worker_bundle_grants
		               WHERE node_id = ? AND content_digest = ? AND expires_at > `+s.d.now()+`)`,
		nodeID, digest).Scan(&granted); err != nil {
		return false, fmt.Errorf("read bundle grant of worker %q: %w", nodeID, err)
	}
	return granted, nil
}
