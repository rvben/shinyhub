package db

import (
	"context"
	"database/sql"
	"fmt"
	"math"
)

// ReplicaSessionRow holds the per-(app_id, replica-index) session data that
// one instance reports for a batch upsert. All timestamp semantics use the
// database clock so the signal is robust to control-plane clock skew.
type ReplicaSessionRow struct {
	AppID  int64
	Idx    int
	Active int64
	// LastActivityAgeSec measures time since the last local request for
	// this app. Nil means no request observed. Zero means recent traffic.
	LastActivityAgeSec *int64
}

// UpsertReplicaSessions refreshes session counts and heartbeat times even for
// idle routers. Convert observed ages to the shared database clock. The
// non-null last_activity column uses -1 for no request, outside the range
// of valid ShinyHub timestamps. Only positive epochs contribute to demand.
func (s *Store) UpsertReplicaSessions(instanceID string, rows []ReplicaSessionRow) error {
	if len(rows) == 0 {
		return nil
	}
	dbNow := s.d.nowEpoch()
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("upsert replica sessions begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, r := range rows {
		q := `
			INSERT INTO replica_sessions (instance_id, app_id, idx, active, last_activity, updated_at)
			VALUES (?, ?, ?, ?, COALESCE(` + dbNow + ` - ?, -1), ` + dbNow + `)
			ON CONFLICT(instance_id, app_id, idx) DO UPDATE SET
				active        = excluded.active,
				last_activity = excluded.last_activity,
				updated_at    = excluded.updated_at`
		if _, err := tx.Exec(q,
			instanceID, r.AppID, r.Idx, r.Active, r.LastActivityAgeSec,
		); err != nil {
			return fmt.Errorf("upsert replica session (instance=%s app=%d idx=%d): %w",
				instanceID, r.AppID, r.Idx, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upsert replica sessions commit: %w", err)
	}
	return nil
}

// NoFleetActivity means no fresh peer reported a request. Callers must
// still check active counts independently before deciding the pool is idle.
const NoFleetActivity = int64(math.MaxInt64)

// AppFleetLoad aggregates the active session counts reported by all non-stale,
// non-excluded instances for the given app. All freshness and idle comparisons
// are on the database clock, so the result is robust to control-plane clock skew.
//
// It considers only rows where:
//   - app_id  = appID
//   - updated_at >= (db_now - staleWindowSec)  (rows older than this window are
//     treated as from a crashed/unreachable instance and are ignored)
//   - instance_id != excludeInstanceID (pass "" to include every instance)
//
// The returned active slice is sized to cover indexes 0..maxIdx (the highest
// replica index seen in the matching rows). active[i] is the sum of Active
// across all contributing instances for replica index i; gaps not reported
// by any instance are zero-filled.
//
// idleSinceSec is the age of the latest request on the database clock,
// or NoFleetActivity when the matching rows contain only heartbeats.
func (s *Store) AppFleetLoad(appID int64, staleWindowSec int64, excludeInstanceID string) (active []int64, idleSinceSec int64, err error) {
	return s.appFleetLoad(appID, staleWindowSec, excludeInstanceID, 0)
}

// AppFleetSessionCounts returns the autoscale signal. Unreported interior slots
// are -1 (unknown), matching the local proxy, rather than zero (known idle).
// Trailing unreported slots are omitted; no fresh reports returns an empty slice.
func (s *Store) AppFleetSessionCounts(appID int64, staleWindowSec int64) ([]int64, error) {
	counts, _, err := s.appFleetLoad(appID, staleWindowSec, "", -1)
	return counts, err
}

func (s *Store) appFleetLoad(appID int64, staleWindowSec int64, excludeInstanceID string, missing int64) (active []int64, idleSinceSec int64, err error) {
	dbNow := s.d.nowEpoch()
	q := `
		SELECT idx, SUM(active), ` + dbNow + ` - MAX(last_activity) FILTER (WHERE last_activity > 0)
		FROM replica_sessions
		WHERE app_id   = ?
		  AND updated_at >= (` + dbNow + ` - ?)
		  AND (? = '' OR instance_id != ?)
		GROUP BY idx
		ORDER BY idx`
	rows, err := s.db.Query(q,
		appID, staleWindowSec, excludeInstanceID, excludeInstanceID,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("app fleet load query: %w", err)
	}
	defer rows.Close()

	idleSinceSec = NoFleetActivity
	active = []int64{}
	for rows.Next() {
		var idx int
		var count int64
		var age sql.NullInt64
		if err := rows.Scan(&idx, &count, &age); err != nil {
			return nil, 0, fmt.Errorf("app fleet load scan: %w", err)
		}
		if age.Valid {
			idleSinceSec = min(idleSinceSec, age.Int64)
		}
		for len(active) < idx {
			active = append(active, missing)
		}
		active = append(active, count)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("app fleet load rows: %w", err)
	}

	return active, idleSinceSec, nil
}

// AppFleetLastActivity returns the latest request on the database clock,
// or nil if no fresh, non-excluded instance has observed a request.
func (s *Store) AppFleetLastActivity(appID int64, staleWindowSec int64, excludeInstanceID string) (*int64, error) {
	dbNow := s.d.nowEpoch()
	q := s.d.rebind(`
		SELECT MAX(last_activity) FILTER (WHERE last_activity > 0)
		FROM replica_sessions
		WHERE app_id   = ?
		  AND updated_at >= (` + dbNow + ` - ?)
		  AND (? = '' OR instance_id != ?)`)
	var maxLastActivity *int64
	err := s.db.QueryRow(q, appID, staleWindowSec, excludeInstanceID, excludeInstanceID).Scan(&maxLastActivity)
	if err != nil {
		return nil, fmt.Errorf("app fleet last activity: %w", err)
	}
	return maxLastActivity, nil
}

// ReapStaleReplicaSessions deletes rows whose updated_at is older than
// staleWindowSec seconds ago on the database clock. This removes the footprint
// of crashed or restarted instances that are no longer reporting. All time
// comparisons are on the database clock so the reaper is not affected by
// control-plane clock skew.
func (s *Store) ReapStaleReplicaSessions(staleWindowSec int64) error {
	dbNow := s.d.nowEpoch()
	q := `DELETE FROM replica_sessions WHERE updated_at < (` + dbNow + ` - ?)`
	if _, err := s.db.Exec(q, staleWindowSec); err != nil {
		return fmt.Errorf("reap stale replica sessions: %w", err)
	}
	return nil
}
