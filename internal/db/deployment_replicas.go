package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// DeploymentReplica is one runtime identity scoped to an exact deployment
// generation. It exists alongside the legacy active-replica projection while
// a candidate or previous generation is staged or draining.
type DeploymentReplica struct {
	AppID                int64
	DeploymentID         int64
	Index                int
	PID                  *int
	Port                 *int
	Status               string
	Provider             string
	Tier                 string
	EndpointURL          string
	WorkerID             string
	DataGeneration       int64
	StartupPeakRSSBytes  int64
	ProcessStartIdentity int64
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type UpsertDeploymentReplicaParams struct {
	AppID                int64
	DeploymentID         int64
	Index                int
	PID                  *int
	Port                 *int
	Status               string
	Provider             string
	Tier                 string
	EndpointURL          string
	WorkerID             string
	DataGeneration       int64
	StartupPeakRSSBytes  int64
	ProcessStartIdentity int64
}

func (s *Store) UpsertDeploymentReplica(p UpsertDeploymentReplicaParams) error {
	// Measurements describe a process incarnation, not a reusable deployment
	// slot. Omitted measurements may be retained only while identity matches.
	const sameRuntimeSQL = `COALESCE(deployment_replicas.pid, 0) = COALESCE(excluded.pid, 0)
 AND COALESCE(deployment_replicas.port, 0) = COALESCE(excluded.port, 0)
 AND deployment_replicas.provider = excluded.provider AND deployment_replicas.tier = excluded.tier
 AND deployment_replicas.worker_id = excluded.worker_id AND deployment_replicas.endpoint_url = excluded.endpoint_url
 AND (excluded.process_start_identity = 0 OR deployment_replicas.process_start_identity = 0
      OR deployment_replicas.process_start_identity = excluded.process_start_identity)`
	if p.AppID <= 0 || p.DeploymentID <= 0 || p.Index < 0 {
		return fmt.Errorf("upsert deployment replica: invalid identity")
	}
	var deploymentAppID int64
	if err := s.db.QueryRow(`SELECT app_id FROM deployments WHERE id = ?`, p.DeploymentID).Scan(&deploymentAppID); err != nil {
		return fmt.Errorf("upsert deployment replica: load deployment owner: %w", err)
	}
	if deploymentAppID != p.AppID {
		return fmt.Errorf("upsert deployment replica: deployment %d belongs to app %d, not app %d", p.DeploymentID, deploymentAppID, p.AppID)
	}
	_, err := s.db.Exec(`
		INSERT INTO deployment_replicas
			(app_id, deployment_id, idx, pid, port, status, provider, tier, endpoint_url, worker_id, data_generation, startup_peak_rss_bytes, process_start_identity)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (deployment_id, idx) DO UPDATE SET
			pid = excluded.pid,
			port = excluded.port,
			status = excluded.status,
			provider = excluded.provider,
			tier = excluded.tier,
			endpoint_url = excluded.endpoint_url,
			worker_id = excluded.worker_id,
 process_start_identity = CASE WHEN excluded.process_start_identity > 0 THEN excluded.process_start_identity
   WHEN `+sameRuntimeSQL+` THEN deployment_replicas.process_start_identity ELSE 0 END,
 data_generation = CASE WHEN excluded.data_generation > 0 THEN excluded.data_generation
   WHEN `+sameRuntimeSQL+` THEN deployment_replicas.data_generation ELSE 0 END,
 startup_peak_rss_bytes = CASE WHEN excluded.startup_peak_rss_bytes > 0 THEN excluded.startup_peak_rss_bytes
   WHEN `+sameRuntimeSQL+` THEN deployment_replicas.startup_peak_rss_bytes ELSE 0 END,
			updated_at = CURRENT_TIMESTAMP`,
		p.AppID, p.DeploymentID, p.Index, p.PID, p.Port, p.Status,
		p.Provider, p.Tier, p.EndpointURL, p.WorkerID, p.DataGeneration, p.StartupPeakRSSBytes, p.ProcessStartIdentity)
	if err != nil {
		return fmt.Errorf("upsert deployment replica: %w", err)
	}
	return nil
}

func (s *Store) ListDeploymentReplicas(appID int64) ([]*DeploymentReplica, error) {
	rows, err := s.db.Query(`
		SELECT app_id, deployment_id, idx, pid, port, status, provider, tier,
		       endpoint_url, worker_id, data_generation, startup_peak_rss_bytes, process_start_identity, created_at, updated_at
		FROM deployment_replicas
		WHERE app_id = ?
		ORDER BY deployment_id, idx`, appID)
	if err != nil {
		return nil, fmt.Errorf("list deployment replicas: %w", err)
	}
	defer rows.Close()
	var out []*DeploymentReplica
	for rows.Next() {
		var (
			r    DeploymentReplica
			pid  sql.NullInt64
			port sql.NullInt64
		)
		if err := rows.Scan(&r.AppID, &r.DeploymentID, &r.Index, &pid, &port,
			&r.Status, &r.Provider, &r.Tier, &r.EndpointURL, &r.WorkerID, &r.DataGeneration, &r.StartupPeakRSSBytes, &r.ProcessStartIdentity,
			&r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("list deployment replicas: %w", err)
		}
		if pid.Valid {
			v := int(pid.Int64)
			r.PID = &v
		}
		if port.Valid {
			v := int(port.Int64)
			r.Port = &v
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// DeploymentReplicaMetrics contains the durable measurements displayed for
// a live elastic worker slot.
type DeploymentReplicaMetrics struct {
	DataGeneration      int64
	StartupPeakRSSBytes int64
}

// DeploymentReplicaMetricsForApps indexes measurements by app and slot.
// Deployment order matches ListDeploymentReplicas so the newest generation
// wins when a slot is present in more than one deployment.
func (s *Store) DeploymentReplicaMetricsForApps(ids []int64) (map[int64]map[int]DeploymentReplicaMetrics, error) {
	ph, args := inPlaceholders(ids)
	if ph == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT app_id, idx, data_generation, startup_peak_rss_bytes
		FROM deployment_replicas WHERE app_id IN (`+ph+`)
		ORDER BY app_id, deployment_id, idx`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]map[int]DeploymentReplicaMetrics, len(ids))
	for rows.Next() {
		var id int64
		var slot int
		var m DeploymentReplicaMetrics
		if err := rows.Scan(&id, &slot, &m.DataGeneration, &m.StartupPeakRSSBytes); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = make(map[int]DeploymentReplicaMetrics)
		}
		out[id][slot] = m
	}
	return out, rows.Err()
}

func (s *Store) DeleteDeploymentReplicas(deploymentID int64) error {
	if _, err := s.db.Exec(`DELETE FROM deployment_replicas WHERE deployment_id = ?`, deploymentID); err != nil {
		return fmt.Errorf("delete deployment replicas: %w", err)
	}
	return nil
}

// RepairDeploymentGenerationLedger closes the mixed-version startup window.
// An older owner admitted before the startup mutation fence may finish after
// migrations 073/074 ran, leaving a succeeded row with the legacy empty token
// and without advancing apps.active_deployment_id. The new owner calls this
// only after predecessor handlers have drained behind the exclusive fence.
func (s *Store) RepairDeploymentGenerationLedger() error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("repair deployment generation ledger: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.Query(`SELECT id FROM deployments WHERE activation_token = '' ORDER BY id`)
	if err != nil {
		return fmt.Errorf("repair deployment generation ledger: list empty tokens: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("repair deployment generation ledger: scan deployment: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("repair deployment generation ledger: close deployment rows: %w", err)
	}
	for _, id := range ids {
		token, err := newActivationToken()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE deployments SET activation_token = ? WHERE id = ? AND activation_token = ''`, token, id); err != nil {
			return fmt.Errorf("repair deployment generation ledger: token for deployment %d: %w", id, err)
		}
	}
	if _, err := tx.Exec(`
		UPDATE apps
		SET active_deployment_id = (
			SELECT d.id FROM deployments d
			WHERE d.app_id = apps.id AND d.status = ?
			ORDER BY d.id DESC LIMIT 1
		), updated_at = CURRENT_TIMESTAMP`, DeploymentSucceeded); err != nil {
		return fmt.Errorf("repair deployment generation ledger: recompute active pointers: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("repair deployment generation ledger: commit: %w", err)
	}
	return nil
}

// DeleteDeploymentReplicaIdentity removes only the confirmed process incarnation.
func (s *Store) DeleteDeploymentReplicaIdentity(appID, deploymentID int64, index, pid int) error {
	_, err := s.db.Exec(`DELETE FROM deployment_replicas WHERE app_id = ? AND deployment_id = ? AND idx = ? AND pid = ?`, appID, deploymentID, index, pid)
	return err
}

// DeletePIDlessDeploymentReplica removes a deployment replica row that never
// recorded a PID, and only while it still has none: a row that gained a PID
// in the meantime names a process and is left for a confirmed stop.
func (s *Store) DeletePIDlessDeploymentReplica(appID, deploymentID int64, index int) error {
	_, err := s.db.Exec(`DELETE FROM deployment_replicas WHERE app_id = ? AND deployment_id = ? AND idx = ? AND pid IS NULL`, appID, deploymentID, index)
	return err
}

// ListAppIDsWithDeploymentReplicas returns the distinct app IDs that still
// have at least one deployment_replicas row, regardless of the app's current
// status. Startup recovery uses this to find elastic apps that fell out of
// the running/degraded set (hibernated, crashed, or otherwise) before a
// restart while a durable native worker identity was still recorded for
// them, so that identity can be reconciled instead of left orphaned forever.
func (s *Store) ListAppIDsWithDeploymentReplicas() ([]int64, error) {
	rows, err := s.db.Query(`SELECT DISTINCT app_id FROM deployment_replicas ORDER BY app_id`)
	if err != nil {
		return nil, fmt.Errorf("list app ids with deployment replicas: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list app ids with deployment replicas: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
