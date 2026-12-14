package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// A pending stop-first deployment owns its settings until promotion or
// compensation. Other activation requests must respect that ownership even
// if recording the failure was interrupted. The deploying worker itself may
// boot, and the dashboard only reports settings repair after failure.
const deploymentActivationBlockSQL = `failed.status IN ('pending', 'failed')
 AND (failed.producer_barrier_entered = 1 OR failed.prior_schedule_snapshot_recorded = 0 OR failed.settings_repair_required = 1)
 AND failed.id > COALESCE((
  SELECT MAX(ok.id) FROM deployments ok
  WHERE ok.app_id = failed.app_id AND ok.status = 'succeeded'
 ), 0)`

const producerBarrierSQL = `(failed.producer_barrier_entered = 1 OR failed.prior_schedule_snapshot_recorded = 0)`
const deploymentRepairConditionSQL = deploymentActivationBlockSQL + ` AND (failed.status = 'failed' OR ` + producerBarrierSQL + `)`
const producerRepairConditionSQL = deploymentActivationBlockSQL + ` AND ` + producerBarrierSQL

const settingsRepairReason = "Runtime settings could not be confirmed. Check the app settings and redeploy before resuming traffic."

// FailInterruptedDeployment records an interrupted stop-first deployment
// after schedule recovery. Stopped and already failed apps may never change
// status during reconciliation, so record their diagnostic in the same write.
func (s *Store) FailInterruptedDeployment(id int64) error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var appID int64
	var settings int
	err = tx.QueryRow(`UPDATE deployments SET status='failed',
		failure_reason=CASE WHEN settings_repair_required=1 THEN ? ELSE '' END
		WHERE id=? AND status='pending' RETURNING app_id, settings_repair_required`,
		settingsRepairReason, id).Scan(&appID, &settings)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if settings != 0 {
		if _, err := tx.Exec(`UPDATE apps SET last_error=?, updated_at=CURRENT_TIMESTAMP
			WHERE id=? AND status IN ('stopped','failed')`, settingsRepairReason, appID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeploymentRepairRequiredForApps reports only deployment compatibility fences,
// not running or failed schedule writers. This is a page-sized API read; keeping
// it out of GetAppBySlug avoids adding work to watcher and access hot paths.
func (s *Store) DeploymentRepairRequiredForApps(appIDs []int64) (map[int64]bool, error) {
	result := make(map[int64]bool, len(appIDs))
	if len(appIDs) == 0 {
		return result, nil
	}
	args := make([]any, len(appIDs))
	for i, id := range appIDs {
		args[i] = id
		result[id] = false
	}
	rows, err := s.db.Query(`SELECT DISTINCT failed.app_id FROM deployments failed
		WHERE failed.app_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(appIDs)), ",")+`)
		AND `+deploymentRepairConditionSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("load deployment repair state: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan deployment repair state: %w", err)
		}
		result[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read deployment repair state: %w", err)
	}
	return result, nil
}

// AppProducerCompatibility names independent physical-writer blockers. A
// completed deployment does not imply that these per-schedule facts are repaired.
type AppProducerCompatibility struct {
	RepairProducers  []string
	RunningProducers []string
	// AvoidableRepairProducers is the subset of RepairProducers that
	// on_failure=keep_serving would have kept out of quarantine: the schedule
	// still publishes data under the quarantine policy and every uncertain
	// write since its last successful publication came from a cron or manual
	// run. A run that proves a deployment quarantines under either policy, a
	// write whose cause was never recorded is unknown, and keep_serving is
	// not a valid setting for a schedule that publishes nothing, so none of
	// those is listed.
	AvoidableRepairProducers []string
}

// keepServingApplicableSQL holds for an app_schedules row sc that could
// declare on_failure=keep_serving and has not: it still publishes data, which
// is what schedulespec.ValidateOnFailure requires of that policy.
const keepServingApplicableSQL = `sc.on_failure <> 'keep_serving' AND (sc.deploy_trigger NOT IN ('', 'never') OR sc.on_success = 'roll')`

// avoidableRepairConditionSQL holds for an app_schedules row sc whose recorded
// uncertain write on_failure=keep_serving would not have recorded.
const avoidableRepairConditionSQL = keepServingApplicableSQL + ` AND EXISTS (
   SELECT 1 FROM schedule_data_uncertainty u WHERE u.schedule_id = sc.id AND u.avoidable = 1)`

// unknownRepairCauseConditionSQL holds for an app_schedules row sc where
// keep_serving could apply but nothing recorded which runs made the uncertain
// write, so whether it would have helped cannot be answered.
const unknownRepairCauseConditionSQL = keepServingApplicableSQL + ` AND EXISTS (
   SELECT 1 FROM schedule_data_uncertainty u WHERE u.schedule_id = sc.id AND u.avoidable IS NULL)`

// uncertaintyAvoidableSQL is the avoidable value of a new
// schedule_data_uncertainty row; its one parameter is the id of the run that
// made the uncertain write. It is NULL, unknown, when that run is not on record.
const uncertaintyAvoidableSQL = `(SELECT CASE WHEN r.trigger <> 'deploy' AND r.deploy_obligation_id IS NULL THEN 1 ELSE 0 END
   FROM schedule_runs r WHERE r.id = ?)`

// uncertaintyKeepUnavoidableSQL is the ON CONFLICT assignment that replaces an
// existing row's avoidable value. A deployment run (0) on either side settles
// it as 0, because that run alone quarantines under either policy. Otherwise
// an unrecorded cause (NULL) stays unknown, and only a row whose every
// contribution so far was avoidable takes the new run's value. A later failed
// retry therefore never makes the row avoidable again.
const uncertaintyKeepUnavoidableSQL = `avoidable = CASE
   WHEN schedule_data_uncertainty.avoidable = 0 OR excluded.avoidable = 0 THEN 0
   WHEN schedule_data_uncertainty.avoidable IS NULL THEN NULL
   ELSE excluded.avoidable END`

func (s *Store) ProducerCompatibilityForApps(appIDs []int64) (map[int64]AppProducerCompatibility, error) {
	result := make(map[int64]AppProducerCompatibility, len(appIDs))
	if len(appIDs) == 0 {
		return result, nil
	}
	args := make([]any, len(appIDs))
	for i, id := range appIDs {
		args[i] = id
		result[id] = AppProducerCompatibility{RepairProducers: []string{}, RunningProducers: []string{}, AvoidableRepairProducers: []string{}}
	}
	rows, err := s.db.Query(`SELECT sc.app_id, sc.name,
 CASE WHEN EXISTS (SELECT 1 FROM schedule_data_uncertainty u WHERE u.schedule_id=sc.id) THEN 1 ELSE 0 END,
 CASE WHEN EXISTS (SELECT 1 FROM schedule_runs r WHERE r.schedule_id=sc.id AND r.publishes_data=1 AND r.status='running') THEN 1 ELSE 0 END,
 CASE WHEN `+avoidableRepairConditionSQL+` THEN 1 ELSE 0 END
 FROM app_schedules sc WHERE sc.app_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(appIDs)), ",")+`) ORDER BY sc.app_id, sc.name`, args...)
	if err != nil {
		return nil, fmt.Errorf("load producer compatibility: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var appID int64
		var name string
		var repair, running, avoidable int
		if err := rows.Scan(&appID, &name, &repair, &running, &avoidable); err != nil {
			return nil, err
		}
		state := result[appID]
		if repair != 0 {
			state.RepairProducers = append(state.RepairProducers, name)
			if avoidable != 0 {
				state.AvoidableRepairProducers = append(state.AvoidableRepairProducers, name)
			}
		}
		if running != 0 {
			state.RunningProducers = append(state.RunningProducers, name)
		}
		result[appID] = state
	}
	return result, rows.Err()
}

// AppDeploymentRepairBlocker returns the oldest unresolved producer barrier.
// Settings repair alone must allow a deployment without any data producers.
func (s *Store) AppDeploymentRepairBlocker(appID int64) (*DeploymentSummary, error) {
	var dep DeploymentSummary
	err := s.db.QueryRow(`SELECT failed.id, failed.version, failed.status,
 COALESCE(failed.failure_reason, ''), failed.created_at FROM deployments failed
 WHERE failed.app_id = ? AND `+producerRepairConditionSQL+`
 ORDER BY failed.id LIMIT 1`, appID).Scan(&dep.ID, &dep.Version, &dep.Status, &dep.FailureReason, &dep.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load deployment repair blocker: %w", err)
	}
	return &dep, nil
}

// CompatibilityState is one statement snapshot of all consumer-start fences.
// Separate quarantine and cause queries can straddle a producer completion and
// otherwise report a quarantine with no cause (or omit a newly failed writer).
type CompatibilityState struct {
	AppProducerCompatibility
	DeploymentRepair *DeploymentSummary
}

func (s CompatibilityState) Quarantined() bool {
	return s.DeploymentRepair != nil || len(s.RepairProducers) > 0 || len(s.RunningProducers) > 0
}

func (s *Store) AppCompatibilityState(appID int64) (CompatibilityState, error) {
	return s.appCompatibilityState(appID, deploymentRepairConditionSQL)
}

// AppActivationCompatibilityState includes pending settings owned by another
// deployment. The caller holds the app operation lock before starting workers.
func (s *Store) AppActivationCompatibilityState(appID int64) (CompatibilityState, error) {
	return s.appCompatibilityState(appID, deploymentActivationBlockSQL)
}

func (s *Store) appCompatibilityState(appID int64, deploymentCondition string) (CompatibilityState, error) {
	state := CompatibilityState{AppProducerCompatibility: AppProducerCompatibility{RepairProducers: []string{}, RunningProducers: []string{}, AvoidableRepairProducers: []string{}}}
	rows, err := s.db.Query(`SELECT 'deployment', failed.id, failed.version, failed.status,
 COALESCE(failed.failure_reason, ''), failed.created_at FROM deployments failed
 WHERE failed.app_id = ? AND `+deploymentCondition+`
 UNION ALL
 SELECT 'repair', sc.id, sc.name, CASE WHEN `+avoidableRepairConditionSQL+` THEN 'avoidable' ELSE '' END, '', NULL FROM app_schedules sc
 WHERE sc.app_id = ? AND EXISTS (SELECT 1 FROM schedule_data_uncertainty u WHERE u.schedule_id = sc.id)
 UNION ALL
 SELECT 'running', sc.id, sc.name, '', '', NULL FROM app_schedules sc
 WHERE sc.app_id = ? AND EXISTS (SELECT 1 FROM schedule_runs r WHERE r.schedule_id = sc.id AND r.publishes_data = 1 AND r.status = 'running')`, appID, appID, appID)
	if err != nil {
		return state, fmt.Errorf("load compatibility snapshot: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, name, status, reason string
		var id int64
		var createdAt sql.NullTime
		if err := rows.Scan(&kind, &id, &name, &status, &reason, &createdAt); err != nil {
			return state, fmt.Errorf("scan compatibility snapshot: %w", err)
		}
		switch kind {
		case "deployment":
			if state.DeploymentRepair == nil || id < state.DeploymentRepair.ID {
				state.DeploymentRepair = &DeploymentSummary{ID: id, Version: name, Status: status, FailureReason: reason, CreatedAt: createdAt.Time}
			}
		case "repair":
			state.RepairProducers = append(state.RepairProducers, name)
			if status == "avoidable" {
				state.AvoidableRepairProducers = append(state.AvoidableRepairProducers, name)
			}
		case "running":
			state.RunningProducers = append(state.RunningProducers, name)
		}
	}
	sort.Strings(state.RepairProducers)
	sort.Strings(state.AvoidableRepairProducers)
	sort.Strings(state.RunningProducers)
	return state, rows.Err()
}
