package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// sharedDataLockKey serializes all shared-data grants on Postgres so opposing
// grants (a->b and b->a) cannot both pass the cycle check before either inserts.
// The value is an arbitrary fixed advisory-lock key unique to this invariant.
const sharedDataLockKey int64 = 0x53484152 // "SHAR"

// ErrScheduleNameExists is returned by CreateSchedule and UpdateSchedule when
// another schedule of the given app has the name. Callers that want idempotent
// create behaviour (e.g. --if-not-exists) should check with errors.Is.
var ErrScheduleNameExists = errors.New("schedule with that name already exists for this app")

// --- app_schedules ---

const ScheduleManagedByBundle = "bundle"
const ScheduleManagedByManual = "manual"

func normalizeScheduleManager(value string) string {
	if value == "" {
		return ScheduleManagedByManual
	}
	return value
}

type Schedule struct {
	ManagedBy              string
	Retired                bool
	ID                     int64
	AppID                  int64
	Name                   string
	CronExpr               string
	InputsJSON             string
	CommandJSON            string
	Enabled                bool
	TimeoutSeconds         int
	OverlapPolicy          string
	MissedPolicy           string
	DeployTrigger          string
	OnSuccess              string
	MinRollIntervalSeconds int
	RollFallback           string
	MaxDeferAgeSeconds     int
	OnFailure              string
	// Timezone is the optional per-schedule IANA timezone. nil means "inherit
	// the server default". A non-nil pointer to an empty string is normalised
	// to nil at the API layer before reaching the DB (empty = inherit).
	Timezone  *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// resolveLocation resolves an optional per-entity IANA timezone against a
// server default. nil/empty or an unloadable zone falls back to def (UTC if
// def is nil). Single source of truth for schedule timezone inheritance.
func resolveLocation(tz *string, def *time.Location) *time.Location {
	loc, _ := resolveLocationChecked(tz, def)
	return loc
}

func resolveLocationChecked(tz *string, def *time.Location) (*time.Location, error) {
	if def == nil {
		def = time.UTC
	}
	if tz != nil && *tz != "" {
		loc, err := time.LoadLocation(*tz)
		if err != nil {
			return def, fmt.Errorf("load schedule timezone %q: %w", *tz, err)
		}
		return loc, nil
	}
	return def, nil
}

// EffectiveLocation resolves the schedule's timezone with the given server
// default. Returns the resolved *time.Location.
//
// Resolution order:
//  1. s.Timezone (non-nil, non-empty) - use that IANA zone.
//  2. Otherwise return def (the server-configured default or UTC).
//
// If a stored timezone fails to load (corrupted DB row), def is used as a
// safe fallback. Delegates to resolveLocation, the single source of truth for
// this inherit/fallback logic.
func (s *Schedule) EffectiveLocation(def *time.Location) *time.Location {
	return resolveLocation(s.Timezone, def)
}

type CreateScheduleParams struct {
	AppID                  int64
	Name                   string
	CronExpr               string
	InputsJSON             string
	CommandJSON            string
	Enabled                bool
	TimeoutSeconds         int
	OverlapPolicy          string
	MissedPolicy           string
	DeployTrigger          string
	Timezone               *string
	OnSuccess              string
	MinRollIntervalSeconds int
	RollFallback           string
	MaxDeferAgeSeconds     int
	OnFailure              string
}

type UpdateScheduleParams struct {
	Name                   *string
	CronExpr               *string
	InputsJSON             *string
	CommandJSON            *string
	Enabled                *bool
	TimeoutSeconds         *int
	OverlapPolicy          *string
	MissedPolicy           *string
	DeployTrigger          *string
	OnSuccess              *string
	MinRollIntervalSeconds *int
	RollFallback           *string
	MaxDeferAgeSeconds     *int
	OnFailure              *string
	// Timezone uses a sentinel to distinguish three states:
	//   nil       - field not provided; leave as-is.
	//   non-nil pointer to empty string - clear to NULL (inherit).
	//   non-nil pointer to non-empty string - set to that zone.
	// The API layer is responsible for normalising empty-string client input
	// to a non-nil pointer before calling UpdateSchedule.
	Timezone *string
	// SetTimezone must be true for the Timezone field to be included in the
	// UPDATE, allowing nil (inherit/clear) to be distinguished from "not provided".
	SetTimezone bool
}

func (s *Store) CreateSchedule(p CreateScheduleParams) (int64, error) {
	var tz sql.NullString
	if p.Timezone != nil && *p.Timezone != "" {
		tz = sql.NullString{String: *p.Timezone, Valid: true}
	}
	var id int64
	err := s.db.QueryRow(`
		INSERT INTO app_schedules
			(app_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds, overlap_policy, missed_policy, deploy_trigger, timezone,
			 on_success, min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, on_failure)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		p.AppID, p.Name, p.CronExpr, p.CommandJSON, p.InputsJSON, boolToInt(p.Enabled), p.TimeoutSeconds, p.OverlapPolicy, p.MissedPolicy,
		normalizeDeployTrigger(p.DeployTrigger), tz,
		normalizeScheduleAction(p.OnSuccess), p.MinRollIntervalSeconds, normalizeRollFallback(p.RollFallback), p.MaxDeferAgeSeconds,
		normalizeOnFailure(p.OnFailure),
	).Scan(&id)
	if err != nil {
		if s.d.isUniqueViolation(err) {
			return 0, fmt.Errorf("create schedule: %w", ErrScheduleNameExists)
		}
		return 0, fmt.Errorf("create schedule: %w", err)
	}
	return id, nil
}

func (s *Store) GetSchedule(id int64) (*Schedule, error) {
	row := s.db.QueryRow(`
		SELECT id, app_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success, min_roll_interval_seconds,
		       roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure, created_at, updated_at
		FROM app_schedules WHERE id = ?`, id)
	return scanSchedule(row)
}

// GetScheduleByName returns the schedule with the given name for the given app,
// or ErrNotFound when no such schedule exists.
func (s *Store) GetScheduleByName(appID int64, name string) (*Schedule, error) {
	row := s.db.QueryRow(`
		SELECT id, app_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success, min_roll_interval_seconds,
		       roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure, created_at, updated_at
		FROM app_schedules WHERE app_id = ? AND name = ?`, appID, name)
	return scanSchedule(row)
}

func (s *Store) ListSchedulesByApp(appID int64) ([]*Schedule, error) {
	rows, err := s.db.Query(`
		SELECT id, app_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success, min_roll_interval_seconds,
		       roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure, created_at, updated_at
		FROM app_schedules WHERE app_id = ? ORDER BY name`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Schedule{}
	for rows.Next() {
		sched, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sched)
	}
	return out, rows.Err()
}

// ListEnabledSchedules returns the enabled schedules the scheduler loads. A
// tombstoned app's schedules are left out: they stay until startup
// reconciliation finishes the deletion, and must not fire meanwhile.
func (s *Store) ListEnabledSchedules() ([]*Schedule, error) {
	rows, err := s.db.Query(`
		SELECT id, app_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success, min_roll_interval_seconds,
		       roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure, created_at, updated_at
		FROM app_schedules
		WHERE enabled = 1
		  AND app_id NOT IN (SELECT id FROM apps WHERE status = 'deleting')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Schedule{}
	for rows.Next() {
		sched, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sched)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSchedule(id int64, p UpdateScheduleParams) error {
	sets := []string{}
	args := []any{}
	if p.Name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *p.Name)
	}
	if p.CronExpr != nil {
		sets = append(sets, "cron_expr = ?")
		args = append(args, *p.CronExpr)
	}
	if p.InputsJSON != nil {
		sets = append(sets, "inputs_json = ?")
		args = append(args, *p.InputsJSON)
	}
	if p.CommandJSON != nil {
		sets = append(sets, "command_json = ?")
		args = append(args, *p.CommandJSON)
	}
	if p.Enabled != nil {
		sets = append(sets, "enabled = ?")
		args = append(args, boolToInt(*p.Enabled))
	}
	if p.TimeoutSeconds != nil {
		sets = append(sets, "timeout_seconds = ?")
		args = append(args, *p.TimeoutSeconds)
	}
	if p.OverlapPolicy != nil {
		sets = append(sets, "overlap_policy = ?")
		args = append(args, *p.OverlapPolicy)
	}
	if p.MissedPolicy != nil {
		sets = append(sets, "missed_policy = ?")
		args = append(args, *p.MissedPolicy)
	}
	if p.DeployTrigger != nil {
		sets = append(sets, "deploy_trigger = ?")
		args = append(args, normalizeDeployTrigger(*p.DeployTrigger))
	}
	if p.OnSuccess != nil {
		sets = append(sets, "on_success = ?")
		args = append(args, normalizeScheduleAction(*p.OnSuccess))
	}
	if p.MinRollIntervalSeconds != nil {
		sets = append(sets, "min_roll_interval_seconds = ?")
		args = append(args, *p.MinRollIntervalSeconds)
	}
	if p.RollFallback != nil {
		sets = append(sets, "roll_fallback = ?")
		args = append(args, normalizeRollFallback(*p.RollFallback))
	}
	if p.MaxDeferAgeSeconds != nil {
		sets = append(sets, "max_defer_age_seconds = ?")
		args = append(args, *p.MaxDeferAgeSeconds)
	}
	if p.OnFailure != nil {
		sets = append(sets, "on_failure = ?")
		args = append(args, normalizeOnFailure(*p.OnFailure))
	}
	if p.SetTimezone {
		sets = append(sets, "timezone = ?")
		if p.Timezone != nil && *p.Timezone != "" {
			args = append(args, sql.NullString{String: *p.Timezone, Valid: true})
		} else {
			args = append(args, sql.NullString{})
		}
	}
	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at = CURRENT_TIMESTAMP")
	args = append(args, id)
	q := "UPDATE app_schedules SET " + strings.Join(sets, ", ") + " WHERE id = ?"
	res, err := s.db.Exec(q, args...)
	if err != nil {
		if s.d.isUniqueViolation(err) {
			return fmt.Errorf("update schedule: %w", ErrScheduleNameExists)
		}
		return fmt.Errorf("update schedule: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteSchedule(id int64) error {
	res, err := s.db.Exec(`DELETE FROM app_schedules WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM schedule_data_uncertainty WHERE schedule_id = ?)`, id, id)
	if err != nil {
		return fmt.Errorf("delete schedule: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteScheduleIfIdle atomically preserves an executing run and any durable
// activation outcome that has not reached a terminal state. Keeping both
// predicates in this DELETE is important: a run completion changes its run to
// terminal and inserts the activation in one transaction, so every statement
// snapshot sees at least one blocker. A separate preflight query would leave a
// check-then-delete window that could cascade the source run out from under the
// newly-created activation.
func (s *Store) DeleteScheduleIfIdle(id int64) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM app_schedules
		WHERE id = ? AND NOT EXISTS (
			SELECT 1 FROM schedule_runs WHERE schedule_id = ? AND status = 'running'
		) AND NOT EXISTS (
			SELECT 1 FROM schedule_activations
			WHERE schedule_id = ? AND status IN (
				'pending', 'deferred_interval', 'deferred_capacity', 'repairing', 'running'
			)
		) AND NOT EXISTS (
			SELECT 1 FROM schedule_data_uncertainty WHERE schedule_id = ?
		)`, id, id, id, id)
	if err != nil {
		return false, fmt.Errorf("delete idle schedule: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteSchedulePlaceholderIfUnused removes only a disabled planning row that
// never admitted a run. A terminal failed candidate run is intentionally a
// blocker: deleting its placeholder would cascade away the only diagnostic
// run/provenance record for a failed first deploy.
func (s *Store) DeleteSchedulePlaceholderIfUnused(id int64) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM app_schedules
		WHERE id = ? AND enabled = 0 AND deploy_trigger = 'never'
		  AND NOT EXISTS (SELECT 1 FROM schedule_runs WHERE schedule_id = ?)`, id, id)
	if err != nil {
		return false, fmt.Errorf("delete unused schedule placeholder: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// --- schedule_runs ---

type ScheduleRun struct {
	ID                int64      `json:"id"`
	ScheduleID        int64      `json:"schedule_id"`
	Status            string     `json:"status"`
	Trigger           string     `json:"trigger"`
	TriggeredByUserID *int64     `json:"triggered_by_user_id"`
	StartedAt         time.Time  `json:"started_at"`
	FinishedAt        *time.Time `json:"finished_at"`
	// ExitCode is the scheduled command's process exit code. It is nil (JSON
	// null) until the run reaches a terminal state, and stays nil for an
	// interrupted run that never observed a process exit. A non-nil value is
	// always the real exit status, so a caller can trust exit_code == 0 to mean
	// "succeeded" without also inspecting Status.
	ExitCode *int `json:"exit_code"`
	// LogPath is the server-side filesystem path of the run's log file. It
	// is an internal detail consumed only by the log-streaming handler and
	// must never be serialized to API clients.
	LogPath string `json:"-"`
	// Activation fields keep the job outcome and its serving-data outcome
	// attributable on the same history row without conflating their states.
	OnSuccess              string `json:"on_success"`
	MinRollIntervalSeconds int    `json:"min_roll_interval_seconds"`
	RollFallback           string `json:"roll_fallback"`
	MaxDeferAgeSeconds     int    `json:"max_defer_age_seconds"`
	// OnFailure is the policy this run was admitted with, not the schedule's
	// current one.
	OnFailure           string `json:"on_failure"`
	DeploymentID        *int64 `json:"deployment_id"`
	AppVersion          string `json:"app_version"`
	ContentDigest       string `json:"content_digest"`
	ProducerFingerprint string `json:"producer_fingerprint"`
	ProducerCommandJSON string `json:"-"`
	PublishesData       bool   `json:"publishes_data"`
	DeployObligationID  *int64 `json:"deploy_obligation_id,omitempty"`
	TargetGeneration    *int64 `json:"target_generation,omitempty"`
	ActivationID        *int64 `json:"activation_id,omitempty"`
	ActivationStatus    string `json:"activation_status,omitempty"`
	ActivationPhase     string `json:"activation_phase,omitempty"`
	ActivationError     string `json:"activation_error,omitempty"`
}

type InsertScheduleRunParams struct {
	ScheduleID             int64
	Status                 string
	Trigger                string
	TriggeredByUserID      *int64
	StartedAt              time.Time
	LogPath                string
	OnSuccess              string
	MinRollIntervalSeconds int
	RollFallback           string
	MaxDeferAgeSeconds     int
	OnFailure              string
	DeploymentID           *int64
	AppVersion             string
	ContentDigest          string
	ProducerFingerprint    string
	ProducerCommandJSON    string
	PublishesData          bool
	DeployObligationID     *int64
}

type FinishScheduleRunParams struct {
	RunID  int64
	Status string
	// ExitCode is the process exit code to record. nil writes SQL NULL, used
	// for a run that finished without observing a process exit (interrupted by
	// a service restart).
	ExitCode   *int
	FinishedAt time.Time
}

func (s *Store) InsertScheduleRun(p InsertScheduleRunParams) (int64, error) {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), scheduleConvergenceLockKey)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	var liveOnFailure string
	// A pending deployment may revive a retired name through its immutable
	// candidate declaration. Ordinary and queued runs must use the live policy.
	err = tx.QueryRow(`SELECT sc.on_failure FROM app_schedules sc WHERE sc.id=? AND
		(sc.retired=0 OR (?='deploy' AND EXISTS (SELECT 1 FROM deployments d WHERE d.id=? AND d.app_id=sc.app_id AND d.status='pending')))`, p.ScheduleID, p.Trigger, p.DeploymentID).Scan(&liveOnFailure)
	if err != nil {
		return 0, fmt.Errorf("schedule %d is retired or unavailable: %w", p.ScheduleID, err)
	}
	// The caller read the schedule before this transaction. keep_serving holds
	// only if the schedule still declares it, so an edit to quarantine that
	// commits in between governs the run.
	onFailure := runOnFailure(p)
	if normalizeOnFailure(liveOnFailure) != ScheduleOnFailureKeepServing {
		onFailure = ScheduleOnFailureQuarantine
	}
	var uid sql.NullInt64
	if p.TriggeredByUserID != nil {
		uid = sql.NullInt64{Int64: *p.TriggeredByUserID, Valid: true}
	}
	var id int64
	err = tx.QueryRow(`
		INSERT INTO schedule_runs (schedule_id, status, trigger, triggered_by_user_id, started_at, log_path,
		                           on_success, min_roll_interval_seconds, roll_fallback, max_defer_age_seconds,
		                           deployment_id, app_version, content_digest,
		                           producer_fingerprint, producer_command_json, publishes_data, deploy_obligation_id,
		                           on_failure, provenance_admission)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		RETURNING id`,
		p.ScheduleID, p.Status, p.Trigger, uid, p.StartedAt, p.LogPath,
		normalizeScheduleAction(p.OnSuccess), p.MinRollIntervalSeconds,
		normalizeRollFallback(p.RollFallback), p.MaxDeferAgeSeconds,
		p.DeploymentID, p.AppVersion, p.ContentDigest,
		p.ProducerFingerprint, p.ProducerCommandJSON, boolToInt(p.PublishesData), p.DeployObligationID,
		onFailure,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert schedule run: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) FinishScheduleRun(p FinishScheduleRunParams) error {
	var ec sql.NullInt64
	if p.ExitCode != nil {
		ec = sql.NullInt64{Int64: int64(*p.ExitCode), Valid: true}
	}
	res, err := s.db.Exec(`
		UPDATE schedule_runs SET status = ?, exit_code = ?, finished_at = ? WHERE id = ?`,
		p.Status, ec, p.FinishedAt, p.RunID,
	)
	if err != nil {
		return fmt.Errorf("finish schedule run: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetScheduleRunLogPath updates the log_path column on a schedule_runs row.
// Returns ErrNotFound if no row matches.
func (s *Store) SetScheduleRunLogPath(runID int64, logPath string) error {
	res, err := s.db.Exec(`UPDATE schedule_runs SET log_path = ? WHERE id = ?`, logPath, runID)
	if err != nil {
		return fmt.Errorf("set schedule run log path: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAllScheduleIDs returns the IDs of every schedule across all apps. Used by
// the maintenance loop to bound each schedule's run history.
func (s *Store) ListAllScheduleIDs() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM app_schedules`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// PruneScheduleRuns keeps the newest keep completed runs for the given schedule,
// returning the number removed. Active runs, records referenced by activations
// or write uncertainty, and the latest finished data-publishing run (the data
// refresh state reads it) are always retained. A non-positive keep disables pruning.
func (s *Store) PruneScheduleRuns(scheduleID int64, keep int) (int64, error) {
	if keep <= 0 {
		return 0, nil
	}
	res, err := s.db.Exec(`
		DELETE FROM schedule_runs
		WHERE schedule_id = ?
		  AND status <> 'running'
		  AND id NOT IN (
		    SELECT schedule_run_id FROM schedule_activations
		    WHERE schedule_run_id IS NOT NULL
		  )
		  AND id NOT IN (
		    SELECT schedule_run_id FROM schedule_data_uncertainty
		    WHERE schedule_run_id IS NOT NULL
		  )
		  AND id NOT IN (
		    SELECT r.id FROM schedule_runs r
		    WHERE r.schedule_id = ? AND r.publishes_data = 1
		      AND r.status IN ('succeeded','failed','timed_out','interrupted','cancelled')
		    ORDER BY COALESCE(r.finished_at, r.started_at) DESC, r.id DESC
		    LIMIT 1
		  )
		  AND id NOT IN (
		    SELECT id FROM schedule_runs
		    WHERE schedule_id = ? AND status <> 'running'
		    ORDER BY started_at DESC, id DESC
		    LIMIT ?
		  )`, scheduleID, scheduleID, scheduleID, keep)
	if err != nil {
		return 0, fmt.Errorf("prune schedule runs: %w", err)
	}
	return res.RowsAffected()
}

// CountScheduleRuns returns the total number of run rows for a schedule,
// independent of any limit/offset page. Used to report an accurate total
// alongside a server-paginated page of run history.
func (s *Store) CountScheduleRuns(scheduleID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM schedule_runs WHERE schedule_id = ?`, scheduleID).Scan(&n)
	return n, err
}

const scheduleRunSelectColumns = `
	r.id, r.schedule_id, r.status, r.trigger, r.triggered_by_user_id, r.started_at,
	r.finished_at, r.exit_code, r.log_path, r.on_success, r.min_roll_interval_seconds,
	r.roll_fallback, r.max_defer_age_seconds, r.deployment_id, r.app_version, r.content_digest,
	r.producer_fingerprint, r.producer_command_json, r.publishes_data, r.deploy_obligation_id,
	r.target_generation, r.on_failure, a.id, COALESCE(a.status, ''), COALESCE(a.phase, ''), COALESCE(a.last_error, '')`

func (s *Store) ListScheduleRuns(scheduleID int64, limit, offset int) ([]*ScheduleRun, error) {
	rows, err := s.db.Query(`SELECT `+scheduleRunSelectColumns+`
		FROM schedule_runs r LEFT JOIN schedule_activations a ON a.schedule_run_id = r.id
		WHERE r.schedule_id = ?
		ORDER BY r.started_at DESC, r.id DESC LIMIT ? OFFSET ?`, scheduleID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ScheduleRun{}
	for rows.Next() {
		r, err := scanScheduleRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetScheduleRun(runID int64) (*ScheduleRun, error) {
	row := s.db.QueryRow(`SELECT `+scheduleRunSelectColumns+`
		FROM schedule_runs r LEFT JOIN schedule_activations a ON a.schedule_run_id = r.id
		WHERE r.id = ?`, runID)
	return scanScheduleRun(row)
}

// MarkRunningSchedulesInterrupted terminalizes inherited rows after runtime
// orphan fencing. Every potential data writer is conservatively assigned a
// physical write sequence, because a crashed owner cannot prove whether that
// process reached its mutable-data command before disappearing. A run admitted
// with on_failure=keep_serving is exempt: its producer publishes atomically, so
// a process that died mid-run left one complete publication in place, although
// not necessarily the recorded one (see markPublicationInDoubtTx).
//
// It returns one transition per run it terminalized, with each run's
// schedule_run_interrupted audit event committed in the same transaction, so
// a run lost to a crash or restart is reported like any other outcome.
func (s *Store) MarkRunningSchedulesInterrupted() ([]ScheduleRunTransition, error) {
	ctx := context.Background()
	tx, err := s.d.beginWrite(ctx, s.rawDB(), scheduleConvergenceLockKey)
	if err != nil {
		return nil, fmt.Errorf("mark interrupted: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	type inheritedRun struct {
		transition ScheduleRunTransition
		writer     bool
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT r.id, r.schedule_id, sc.name, sc.app_id, a.slug, r.trigger,
		       r.triggered_by_user_id, r.publishes_data, r.on_failure
		FROM schedule_runs r
		JOIN app_schedules sc ON sc.id = r.schedule_id
		JOIN apps a ON a.id = sc.app_id
		WHERE r.status = 'running'
		ORDER BY sc.app_id, r.id`)
	if err != nil {
		return nil, fmt.Errorf("mark interrupted: list running: %w", err)
	}
	var inherited []inheritedRun
	for rows.Next() {
		var run inheritedRun
		var triggeredBy sql.NullInt64
		var publishesData int
		var onFailure string
		t := &run.transition
		if err := rows.Scan(&t.RunID, &t.ScheduleID, &t.ScheduleName, &t.AppID, &t.AppSlug,
			&t.Trigger, &triggeredBy, &publishesData, &onFailure); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("mark interrupted: scan run: %w", err)
		}
		t.Status = "interrupted"
		if triggeredBy.Valid {
			uid := triggeredBy.Int64
			t.TriggeredByUserID = &uid
		}
		run.writer = publishesData != 0 && onFailure != ScheduleOnFailureKeepServing
		inherited = append(inherited, run)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("mark interrupted: close running: %w", err)
	}
	transitions := make([]ScheduleRunTransition, 0, len(inherited))
	audits := make([]AuditEventParams, 0, len(inherited))
	// A bound instant has the precision of the finish time a completing run
	// records, so the two order by when each run ended.
	interruptedAt := time.Now().UTC()
	for _, run := range inherited {
		t := run.transition
		sequence := int64(0)
		if run.writer {
			if err := tx.QueryRowContext(ctx, `
				UPDATE apps SET data_write_sequence = data_write_sequence + 1,
				                updated_at = CURRENT_TIMESTAMP
				WHERE id = ? RETURNING data_write_sequence`, t.AppID).Scan(&sequence); err != nil {
				return nil, fmt.Errorf("mark interrupted: allocate app %d write sequence: %w", t.AppID, err)
			}
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE schedule_runs
			SET status = 'interrupted', finished_at = ?,
			    data_write_sequence = CASE WHEN ? > 0 THEN ? ELSE data_write_sequence END
			WHERE id = ? AND status = 'running'`, interruptedAt, sequence, sequence, t.RunID)
		if err != nil {
			return nil, fmt.Errorf("mark interrupted: terminalize run %d: %w", t.RunID, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, fmt.Errorf("mark interrupted: rows affected: %w", err)
		} else if n != 1 {
			return nil, fmt.Errorf("mark interrupted: run %d left running state concurrently", t.RunID)
		}
		if run.writer {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO schedule_data_uncertainty
					(schedule_id, data_write_sequence, schedule_run_id, status, recorded_at, avoidable)
				VALUES (?, ?, ?, 'interrupted', CURRENT_TIMESTAMP, `+uncertaintyAvoidableSQL+`)
				ON CONFLICT(schedule_id) DO UPDATE SET
					data_write_sequence = excluded.data_write_sequence,
					schedule_run_id = excluded.schedule_run_id,
					status = excluded.status,
					recorded_at = excluded.recorded_at,
					`+uncertaintyKeepUnavoidableSQL, t.ScheduleID, sequence, t.RunID, t.RunID); err != nil {
				return nil, fmt.Errorf("mark interrupted: record writer %d uncertainty: %w", t.RunID, err)
			}
		}
		if err := markPublicationInDoubtTx(ctx, tx, t.RunID); err != nil {
			return nil, fmt.Errorf("mark interrupted: put publication of run %d in doubt: %w", t.RunID, err)
		}
		audit, err := s.insertScheduleRunAuditTx(ctx, tx, t)
		if err != nil {
			return nil, fmt.Errorf("mark interrupted: %w", err)
		}
		transitions = append(transitions, t)
		audits = append(audits, audit)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("mark interrupted: commit: %w", err)
	}
	for _, audit := range audits {
		s.emitAuditLog(audit, nil)
	}
	return transitions, nil
}

func (s *Store) CountLegacyUnfencedScheduleRuns() (int64, error) {
	var count int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM legacy_unfenced_schedule_runs`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count legacy unfenced schedule runs: %w", err)
	}
	return count, nil
}

// LegacyUnfencedScheduleRun identifies a process admitted by a pre-provenance
// server and captured during migration. Its process tree cannot be recovered
// safely from the database alone.
type LegacyUnfencedScheduleRun struct {
	RunID        int64
	RunStatus    string
	ScheduleID   int64
	ScheduleName string
	AppID        int64
	AppSlug      string
}

// ListLegacyUnfencedScheduleRuns returns the exact operator-facing identities
// behind the startup fence. It is used by the offline recovery command while
// the server is stopped.
func (s *Store) ListLegacyUnfencedScheduleRuns() ([]LegacyUnfencedScheduleRun, error) {
	rows, err := s.db.Query(`
		SELECT r.id, r.status, sc.id, sc.name, a.id, a.slug
		FROM legacy_unfenced_schedule_runs legacy
		JOIN schedule_runs r ON r.id = legacy.run_id
		JOIN app_schedules sc ON sc.id = r.schedule_id
		JOIN apps a ON a.id = sc.app_id
		ORDER BY a.slug, sc.name, r.id`)
	if err != nil {
		return nil, fmt.Errorf("list legacy unfenced schedule runs: %w", err)
	}
	defer rows.Close()
	var out []LegacyUnfencedScheduleRun
	for rows.Next() {
		var run LegacyUnfencedScheduleRun
		if err := rows.Scan(&run.RunID, &run.RunStatus, &run.ScheduleID, &run.ScheduleName, &run.AppID, &run.AppSlug); err != nil {
			return nil, fmt.Errorf("scan legacy unfenced schedule run: %w", err)
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list legacy unfenced schedule runs: %w", err)
	}
	return out, nil
}

// ResolveLegacyUnfencedScheduleRuns is the only supported way to clear the
// legacy process fence. The caller must first establish that every old process
// tree is gone. Clearing evidence and materializing conservative data-write
// uncertainty are one transaction, so a crash can never make consumers
// runnable between those operations.
func (s *Store) ResolveLegacyUnfencedScheduleRuns() (int64, error) {
	ctx := context.Background()
	tx, err := s.d.beginWrite(ctx, s.rawDB(), scheduleConvergenceLockKey)
	if err != nil {
		return 0, fmt.Errorf("resolve legacy schedule writers: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	type legacyWriter struct {
		runID, scheduleID, appID int64
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT r.id, r.schedule_id, sc.app_id
		FROM legacy_unfenced_schedule_runs legacy
		JOIN schedule_runs r ON r.id = legacy.run_id
		JOIN app_schedules sc ON sc.id = r.schedule_id
		ORDER BY sc.app_id, r.id`)
	if err != nil {
		return 0, fmt.Errorf("resolve legacy schedule writers: list: %w", err)
	}
	var writers []legacyWriter
	for rows.Next() {
		var writer legacyWriter
		if err := rows.Scan(&writer.runID, &writer.scheduleID, &writer.appID); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("resolve legacy schedule writers: scan: %w", err)
		}
		writers = append(writers, writer)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("resolve legacy schedule writers: close: %w", err)
	}

	// Bound for the same reason as in MarkRunningSchedulesInterrupted.
	interruptedAt := time.Now().UTC()
	for _, writer := range writers {
		var sequence int64
		if err := tx.QueryRowContext(ctx, `
			UPDATE apps SET data_write_sequence = data_write_sequence + 1,
			                updated_at = CURRENT_TIMESTAMP
			WHERE id = ? RETURNING data_write_sequence`, writer.appID).Scan(&sequence); err != nil {
			return 0, fmt.Errorf("resolve legacy schedule writer %d: allocate write sequence: %w", writer.runID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE schedule_runs
			SET status = CASE WHEN status = 'running' THEN 'interrupted' ELSE status END,
			    finished_at = CASE WHEN status = 'running' THEN ? ELSE finished_at END,
			    data_write_sequence = ?
			WHERE id = ?`, interruptedAt, sequence, writer.runID); err != nil {
			return 0, fmt.Errorf("resolve legacy schedule writer %d: terminalize: %w", writer.runID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO schedule_data_uncertainty
				(schedule_id, data_write_sequence, schedule_run_id, status, recorded_at)
			VALUES (?, ?, ?, 'legacy_unfenced', CURRENT_TIMESTAMP)
			ON CONFLICT(schedule_id) DO UPDATE SET
				data_write_sequence = excluded.data_write_sequence,
				schedule_run_id = excluded.schedule_run_id,
				status = excluded.status,
				recorded_at = excluded.recorded_at,
				avoidable = CASE WHEN schedule_data_uncertainty.avoidable = 0 THEN 0 ELSE NULL END`, writer.scheduleID, sequence, writer.runID); err != nil {
			return 0, fmt.Errorf("resolve legacy schedule writer %d: record uncertainty: %w", writer.runID, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM legacy_unfenced_schedule_runs`); err != nil {
		return 0, fmt.Errorf("resolve legacy schedule writers: clear fence: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("resolve legacy schedule writers: commit: %w", err)
	}
	return int64(len(writers)), nil
}

// LastSuccessfulRun returns the most recent succeeded run for a schedule, used
// by missed-run catch-up. Returns ErrNotFound if there's never been one.
func (s *Store) LastSuccessfulRun(scheduleID int64) (*ScheduleRun, error) {
	row := s.db.QueryRow(`SELECT `+scheduleRunSelectColumns+`
		FROM schedule_runs r LEFT JOIN schedule_activations a ON a.schedule_run_id = r.id
		WHERE r.schedule_id = ? AND r.status = 'succeeded'
		ORDER BY r.started_at DESC, r.id DESC LIMIT 1`, scheduleID)
	return scanScheduleRun(row)
}

// LatestDeployRunID returns the highest deploy-triggered run for one exact
// bundle digest, regardless of status; 0 when there is none.
func (s *Store) LatestDeployRunID(scheduleID int64, contentDigest string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`
		SELECT COALESCE(MAX(id), 0) FROM schedule_runs
		WHERE schedule_id = ? AND trigger = 'deploy' AND content_digest = ?`, scheduleID, contentDigest).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("latest deploy run for schedule %d digest %q: %w", scheduleID, contentDigest, err)
	}
	return id, nil
}

type UpsertScheduleByNameParams struct {
	ManagedBy              string
	Retired                bool
	AppID                  int64
	Name                   string
	CronExpr               string
	InputsJSON             string
	CommandJSON            string
	Enabled                bool
	TimeoutSeconds         int
	OverlapPolicy          string
	MissedPolicy           string
	DeployTrigger          string
	Timezone               *string
	OnSuccess              string
	MinRollIntervalSeconds int
	RollFallback           string
	MaxDeferAgeSeconds     int
	OnFailure              string
}

type UpsertScheduleByNameResult struct {
	ID      int64
	Created bool
}

// UpsertSchedulesByName atomically applies a complete manifest schedule batch.
// No caller can observe a partially new declaration set if a later row fails.
func (s *Store) UpsertSchedulesByName(params []UpsertScheduleByNameParams) ([]UpsertScheduleByNameResult, error) {
	return s.ReconcileManifestSchedules(0, params, nil)
}

// ReconcileManifestSchedules commits declarations and retirements together.
// The shared admission lock also serializes retirement with cross-process runs.
func (s *Store) ReconcileManifestSchedules(appID int64, params []UpsertScheduleByNameParams, retire []*Schedule, ownershipClaims ...[]*Schedule) ([]UpsertScheduleByNameResult, error) {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), scheduleConvergenceLockKey)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, claims := range ownershipClaims {
		for _, sc := range claims {
			if sc.AppID != appID || sc.ManagedBy != ScheduleManagedByBundle {
				return nil, errors.New("schedule ownership claim mismatch")
			}
			if _, err := tx.Exec("UPDATE app_schedules SET managed_by='bundle' WHERE id=? AND app_id=?", sc.ID, appID); err != nil {
				return nil, err
			}
		}
	}
	for _, p := range params {
		if appID != 0 && p.AppID != appID {
			return nil, errors.New("schedule declaration app mismatch")
		}
	}
	for _, sc := range retire {
		if sc.ManagedBy != ScheduleManagedByBundle {
			return nil, errors.New("cannot retire a manually managed schedule")
		}
		for _, p := range params {
			if p.Name == sc.Name {
				return nil, errors.New("schedule cannot be declared and retired together")
			}
		}
		if sc.AppID != appID {
			return nil, fmt.Errorf("retire schedule: app mismatch")
		}
		if err := retireScheduleTx(tx, appID, sc.ID); err != nil {
			return nil, err
		}
	}
	results, err := upsertSchedulesByNameTx(tx, params)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return results, nil
}

func upsertSchedulesByNameTx(tx writeTx, params []UpsertScheduleByNameParams) ([]UpsertScheduleByNameResult, error) {
	results := make([]UpsertScheduleByNameResult, 0, len(params))
	for _, p := range params {
		var tz sql.NullString
		if p.Timezone != nil && *p.Timezone != "" {
			tz = sql.NullString{String: *p.Timezone, Valid: true}
		}
		var id int64
		scanErr := tx.QueryRow(`
INSERT INTO app_schedules
  (app_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds, overlap_policy, missed_policy, deploy_trigger, timezone,
   on_success, min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(app_id, name) DO NOTHING
RETURNING id`,
			p.AppID, p.Name, p.CronExpr, p.CommandJSON, p.InputsJSON, boolToInt(p.Enabled),
			p.TimeoutSeconds, p.OverlapPolicy, p.MissedPolicy, normalizeDeployTrigger(p.DeployTrigger), tz,
			normalizeScheduleAction(p.OnSuccess), p.MinRollIntervalSeconds,
			normalizeRollFallback(p.RollFallback), p.MaxDeferAgeSeconds, normalizeScheduleManager(p.ManagedBy), boolToInt(p.Retired),
			normalizeOnFailure(p.OnFailure)).Scan(&id)
		created := scanErr == nil
		if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return nil, fmt.Errorf("insert schedule %q: %w", p.Name, scanErr)
		}
		if !created {
			if err := tx.QueryRow(`
UPDATE app_schedules
   SET cron_expr = ?, command_json = ?, inputs_json = ?, enabled = ?, timeout_seconds = ?,
	   overlap_policy = ?, missed_policy = ?, deploy_trigger = ?, timezone = ?, on_success = ?,
	   min_roll_interval_seconds = ?, roll_fallback = ?, max_defer_age_seconds = ?, managed_by = ?, retired = ?, on_failure = ?, updated_at = CURRENT_TIMESTAMP
 WHERE app_id = ? AND name = ?
RETURNING id`,
				p.CronExpr, p.CommandJSON, p.InputsJSON, boolToInt(p.Enabled), p.TimeoutSeconds,
				p.OverlapPolicy, p.MissedPolicy, normalizeDeployTrigger(p.DeployTrigger), tz,
				normalizeScheduleAction(p.OnSuccess), p.MinRollIntervalSeconds,
				normalizeRollFallback(p.RollFallback), p.MaxDeferAgeSeconds, normalizeScheduleManager(p.ManagedBy), boolToInt(p.Retired),
				normalizeOnFailure(p.OnFailure), p.AppID, p.Name).Scan(&id); err != nil {
				return nil, fmt.Errorf("update schedule (app=%d, name=%q): %w", p.AppID, p.Name, err)
			}
		}
		results = append(results, UpsertScheduleByNameResult{ID: id, Created: created})
	}
	return results, nil
}

// ScheduleDeclarationDrift names the manifest keys whose value in row differs
// from what an upsert of p would store, in manifest order. It applies the
// upsert's own normalization, so a row the upsert wrote reports no drift.
func ScheduleDeclarationDrift(row *Schedule, p UpsertScheduleByNameParams) []string {
	rowTZ, declaredTZ := "", ""
	if row.Timezone != nil {
		rowTZ = *row.Timezone
	}
	if p.Timezone != nil {
		declaredTZ = *p.Timezone
	}
	var fields []string
	differs := func(key string, changed bool) {
		if changed {
			fields = append(fields, key)
		}
	}
	differs("cron", row.CronExpr != p.CronExpr)
	differs("cmd", !sameJSON(row.CommandJSON, p.CommandJSON))
	differs("inputs", !sameJSON(row.InputsJSON, p.InputsJSON))
	differs("disabled", row.Enabled != p.Enabled)
	differs("timeout_seconds", row.TimeoutSeconds != p.TimeoutSeconds)
	differs("overlap", row.OverlapPolicy != p.OverlapPolicy)
	differs("missed", row.MissedPolicy != p.MissedPolicy)
	differs("deploy_trigger", normalizeDeployTrigger(row.DeployTrigger) != normalizeDeployTrigger(p.DeployTrigger))
	differs("timezone", rowTZ != declaredTZ)
	differs("on_success", normalizeScheduleAction(row.OnSuccess) != normalizeScheduleAction(p.OnSuccess))
	differs("min_roll_interval", row.MinRollIntervalSeconds != p.MinRollIntervalSeconds)
	differs("roll_fallback", normalizeRollFallback(row.RollFallback) != normalizeRollFallback(p.RollFallback))
	differs("max_defer_age", row.MaxDeferAgeSeconds != p.MaxDeferAgeSeconds)
	differs("on_failure", normalizeOnFailure(row.OnFailure) != normalizeOnFailure(p.OnFailure))
	return fields
}

// sameJSON compares two stored JSON lists by value, so an absent list, null
// and [] are one declaration however each writer spelled it.
func sameJSON(a, b string) bool {
	var x, y []any
	if strings.TrimSpace(a) != "" && json.Unmarshal([]byte(a), &x) != nil {
		return a == b
	}
	if strings.TrimSpace(b) != "" && json.Unmarshal([]byte(b), &y) != nil {
		return a == b
	}
	if len(x) == 0 && len(y) == 0 {
		return true
	}
	return reflect.DeepEqual(x, y)
}

// CheckScheduleRetirement is an advisory, read-only preflight. Publication
// repeats the same checks under the admission lock in retireScheduleTx.
func (s *Store) CheckScheduleRetirement(id int64) error {
	var blocked int
	err := s.db.QueryRow(`SELECT CASE WHEN
 EXISTS (SELECT 1 FROM schedule_runs WHERE schedule_id=? AND status='running') OR
 EXISTS (SELECT 1 FROM schedule_activations WHERE schedule_id=? AND status IN ('pending','deferred_interval','deferred_capacity','repairing','running')) OR
 EXISTS (SELECT 1 FROM schedule_data_uncertainty WHERE schedule_id=?)
 THEN 1 ELSE 0 END`, id, id, id).Scan(&blocked)
	if err != nil {
		return err
	}
	if blocked != 0 {
		return fmt.Errorf("cannot retire schedule %d: finish or cancel its active run, settle its pending activation, and repair any unresolved producer write before retrying", id)
	}
	return nil
}

// Retirement retains stable IDs, run history and producer provenance. Never
// erase or hide an active writer, pending activation, or uncertain data write.
func retireScheduleTx(tx writeTx, appID, id int64) error {
	res, err := tx.Exec(`UPDATE app_schedules SET enabled=0, retired=1, managed_by='bundle', updated_at=CURRENT_TIMESTAMP
        WHERE id=? AND app_id=?
        AND NOT EXISTS (SELECT 1 FROM schedule_runs WHERE schedule_id=? AND status='running')
        AND NOT EXISTS (SELECT 1 FROM schedule_activations WHERE schedule_id=? AND status IN ('pending','deferred_interval','deferred_capacity','repairing','running'))
        AND NOT EXISTS (SELECT 1 FROM schedule_data_uncertainty WHERE schedule_id=?)`, id, appID, id, id, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("cannot retire schedule %d: an active run, pending activation, or unresolved producer write requires attention", id)
	}
	return nil
}

// RecordDeploymentScheduleSnapshot stores the complete effective declaration
// set for one candidate deployment. The recorded bit distinguishes a genuine
// empty set from a deployment created before snapshot support.
func (s *Store) RecordDeploymentScheduleSnapshot(deploymentID, appID int64) error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("record deployment schedule snapshot: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`DELETE FROM deployment_schedule_snapshots WHERE deployment_id = ?`, deploymentID); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO deployment_schedule_snapshots
			(deployment_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
			 overlap_policy, missed_policy, deploy_trigger, timezone, on_success,
			 min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure)
		SELECT ?, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success,
		       min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure
		FROM app_schedules WHERE app_id = ?`, deploymentID, appID); err != nil {
		return fmt.Errorf("record deployment schedule snapshot rows: %w", err)
	}
	res, err := tx.Exec(`UPDATE deployments SET schedule_snapshot_recorded = 1
		WHERE id = ? AND app_id = ? AND status = ?`, deploymentID, appID, DeploymentPending)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("record deployment schedule snapshot: deployment %d is not pending", deploymentID)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// DeploymentScheduleSnapshot returns immutable declarations captured for a
// deployment. ErrNotFound means the deployment predates snapshot support; an
// empty slice with nil error is an explicitly recorded empty declaration set.
func (s *Store) DeploymentScheduleSnapshot(deploymentID int64) ([]*Schedule, error) {
	var recorded int
	if err := s.db.QueryRow(`SELECT schedule_snapshot_recorded FROM deployments WHERE id = ?`, deploymentID).Scan(&recorded); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if recorded == 0 {
		return nil, ErrNotFound
	}
	rows, err := s.db.Query(`
		SELECT name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success,
		       min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure
		FROM deployment_schedule_snapshots WHERE deployment_id = ? ORDER BY name`, deploymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Schedule
	for rows.Next() {
		var schedule Schedule
		var enabled, retired int
		var timezone sql.NullString
		if err := rows.Scan(&schedule.Name, &schedule.CronExpr, &schedule.CommandJSON, &schedule.InputsJSON, &enabled,
			&schedule.TimeoutSeconds, &schedule.OverlapPolicy, &schedule.MissedPolicy,
			&schedule.DeployTrigger, &timezone, &schedule.OnSuccess,
			&schedule.MinRollIntervalSeconds, &schedule.RollFallback,
			&schedule.MaxDeferAgeSeconds, &schedule.ManagedBy, &retired, &schedule.OnFailure); err != nil {
			return nil, err
		}
		schedule.Enabled = enabled != 0
		schedule.Retired = retired != 0
		if timezone.Valid {
			v := timezone.String
			schedule.Timezone = &v
		}
		out = append(out, &schedule)
	}
	return out, rows.Err()
}

// RestoreDeploymentPriorScheduleSnapshot rolls declarations back to the exact
// set captured atomically when a deployment intent was created. Startup uses
// this before failing an interrupted pending deployment, closing the crash
// window between declaration publication and deployment promotion.
func (s *Store) RestoreDeploymentPriorScheduleSnapshot(deploymentID, appID int64) ([]*Schedule, error) {
	var recorded int
	if err := s.db.QueryRow(`SELECT prior_schedule_snapshot_recorded FROM deployments WHERE id = ?`, deploymentID).Scan(&recorded); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if recorded == 0 {
		return nil, ErrNotFound
	}
	rows, err := s.db.Query(`
		SELECT name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
		       overlap_policy, missed_policy, deploy_trigger, timezone, on_success,
		       min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure
		FROM deployment_prior_schedule_snapshots WHERE deployment_id = ? ORDER BY name`, deploymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var snapshots []*Schedule
	for rows.Next() {
		var schedule Schedule
		var enabled, retired int
		var timezone sql.NullString
		if err := rows.Scan(&schedule.Name, &schedule.CronExpr, &schedule.CommandJSON, &schedule.InputsJSON, &enabled,
			&schedule.TimeoutSeconds, &schedule.OverlapPolicy, &schedule.MissedPolicy,
			&schedule.DeployTrigger, &timezone, &schedule.OnSuccess,
			&schedule.MinRollIntervalSeconds, &schedule.RollFallback,
			&schedule.MaxDeferAgeSeconds, &schedule.ManagedBy, &retired, &schedule.OnFailure); err != nil {
			return nil, err
		}
		schedule.Enabled = enabled != 0
		schedule.Retired = retired != 0
		if timezone.Valid {
			v := timezone.String
			schedule.Timezone = &v
		}
		snapshots = append(snapshots, &schedule)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.RestoreScheduleDeclarations(appID, snapshots)
}

// RestoreDeploymentScheduleSnapshot atomically replaces the app's effective
// declaration set with a rollback target's snapshot. Extra current schedules
// are retained for history but disabled; matching names preserve stable IDs.
func (s *Store) RestoreDeploymentScheduleSnapshot(deploymentID, appID int64) ([]*Schedule, error) {
	snapshots, err := s.DeploymentScheduleSnapshot(deploymentID)
	if err != nil {
		return nil, err
	}
	return s.RestoreScheduleDeclarations(appID, snapshots)
}

// RestoreScheduleDeclarations atomically replaces an app's effective schedule
// set from a caller-held pre-mutation snapshot. Deploy failure recovery uses it
// while producer gates are held, including for an app with no prior deployment.
func (s *Store) RestoreScheduleDeclarations(appID int64, snapshots []*Schedule) ([]*Schedule, error) {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), scheduleConvergenceLockKey)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`
		UPDATE app_schedules SET enabled = 0, retired = CASE WHEN managed_by = 'bundle' THEN 1 ELSE retired END, deploy_trigger = 'never',
		       on_failure = CASE WHEN on_success = 'roll' THEN on_failure ELSE 'quarantine' END, updated_at = CURRENT_TIMESTAMP
		WHERE app_id = ?`, appID); err != nil {
		return nil, err
	}
	for _, schedule := range snapshots {
		var timezone sql.NullString
		if schedule.Timezone != nil && *schedule.Timezone != "" {
			timezone = sql.NullString{String: *schedule.Timezone, Valid: true}
		}
		if _, err := tx.Exec(`
			INSERT INTO app_schedules
				(app_id, name, cron_expr, command_json, inputs_json, enabled, timeout_seconds,
				 overlap_policy, missed_policy, deploy_trigger, timezone, on_success,
				 min_roll_interval_seconds, roll_fallback, max_defer_age_seconds, managed_by, retired, on_failure)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(app_id, name) DO UPDATE SET
				cron_expr = excluded.cron_expr, command_json = excluded.command_json, inputs_json = excluded.inputs_json,
				enabled = excluded.enabled, timeout_seconds = excluded.timeout_seconds,
				overlap_policy = excluded.overlap_policy, missed_policy = excluded.missed_policy,
				deploy_trigger = excluded.deploy_trigger, timezone = excluded.timezone,
				on_success = excluded.on_success,
				min_roll_interval_seconds = excluded.min_roll_interval_seconds,
				roll_fallback = excluded.roll_fallback,
				max_defer_age_seconds = excluded.max_defer_age_seconds,
 managed_by = excluded.managed_by, retired = excluded.retired, on_failure = excluded.on_failure,
				updated_at = CURRENT_TIMESTAMP`,
			appID, schedule.Name, schedule.CronExpr, schedule.CommandJSON, schedule.InputsJSON, boolToInt(schedule.Enabled),
			schedule.TimeoutSeconds, schedule.OverlapPolicy, schedule.MissedPolicy,
			schedule.DeployTrigger, timezone, schedule.OnSuccess,
			schedule.MinRollIntervalSeconds, schedule.RollFallback,
			schedule.MaxDeferAgeSeconds, normalizeScheduleManager(schedule.ManagedBy), boolToInt(schedule.Retired),
			normalizeOnFailure(schedule.OnFailure)); err != nil {
			return nil, fmt.Errorf("restore schedule %q: %w", schedule.Name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.ListSchedulesByApp(appID)
}

// UpsertScheduleByName performs an atomic insert-or-update keyed on
// (app_id, name). Returns the row id and whether a new row was created.
//
// SQLite has no built-in way to tell INSERT from UPDATE in a single
// UPSERT (no equivalent to Postgres's xmax check), and callers need
// that signal to emit schedule_create vs schedule_update audit events.
// The implementation issues `INSERT ... ON CONFLICT DO NOTHING` first:
// SQLite acquires the database write lock at that point and resolves
// the unique-constraint check inside the engine, so a concurrent caller
// cannot observe the same gap and race into a duplicate insert. The
// follow-up UPDATE...RETURNING runs in the same transaction under the
// same write lock.
func (s *Store) UpsertScheduleByName(p UpsertScheduleByNameParams) (int64, bool, error) {
	results, err := s.UpsertSchedulesByName([]UpsertScheduleByNameParams{p})
	if err != nil {
		return 0, false, err
	}
	return results[0].ID, results[0].Created, nil
}

// --- app_shared_data ---

type SharedDataMount struct {
	ID          int64
	AppID       int64
	SourceAppID int64
	SourceSlug  string // joined from apps.slug at query time
	CreatedAt   time.Time
}

// SharedDataConsumer is an app that mounts another app's data.
type SharedDataConsumer struct {
	AppID     int64
	Slug      string
	CreatedAt time.Time
}

// Shared-data grant errors. These are typed so the API layer can map them to
// precise status codes (400/409) instead of leaking a raw 500.
var (
	// ErrSelfMount is returned when an app tries to mount its own data dir.
	ErrSelfMount = errors.New("cannot mount data from self")
	// ErrDuplicateMount is returned when the same source is already mounted.
	ErrDuplicateMount = errors.New("data already mounted from this source")
	// ErrSharedDataCycle is returned when a grant would close a read cycle.
	ErrSharedDataCycle = errors.New("mount would create a circular dependency")
)

func (s *Store) GrantSharedData(consumerAppID, sourceAppID int64) error {
	if consumerAppID == sourceAppID {
		return ErrSelfMount
	}
	ctx := context.Background()

	// A grant means "consumer reads source". A cycle forms if the source can
	// already (transitively) read the consumer, so adding this edge closes a
	// loop. The cycle check and the insert must be atomic: beginWrite takes
	// the write lock up front (BEGIN IMMEDIATE on SQLite; a transaction plus
	// pg_advisory_xact_lock on Postgres) so two opposing grants (a->b and
	// b->a) serialize here instead of both passing the check before either
	// inserts.
	tx, err := s.d.beginWrite(ctx, s.rawDB(), sharedDataLockKey)
	if err != nil {
		return fmt.Errorf("grant shared data: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	cyclic, err := sharedDataReaches(ctx, tx, sourceAppID, consumerAppID)
	if err != nil {
		return fmt.Errorf("grant shared data: %w", err)
	}
	if cyclic {
		return ErrSharedDataCycle
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO app_shared_data (app_id, source_app_id) VALUES (?, ?)`,
		consumerAppID, sourceAppID,
	); err != nil {
		if s.d.isUniqueViolation(err) {
			return ErrDuplicateMount
		}
		return fmt.Errorf("grant shared data: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("grant shared data: commit: %w", err)
	}
	committed = true
	return nil
}

// sharedDataQuerier is the read-only subset of both writeTx and *boundDB used
// by the reachability probe, so it can run standalone or inside a grant transaction.
type sharedDataQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// sharedDataReaches reports whether startAppID can reach targetAppID by following
// "reads" edges (app_id -> source_app_id) transitively.
func (s *Store) sharedDataReaches(startAppID, targetAppID int64) (bool, error) {
	return sharedDataReaches(context.Background(), s.db, startAppID, targetAppID)
}

func sharedDataReaches(ctx context.Context, q sharedDataQuerier, startAppID, targetAppID int64) (bool, error) {
	var hit int
	err := q.QueryRowContext(ctx, `
		WITH RECURSIVE reach(id) AS (
			SELECT source_app_id FROM app_shared_data WHERE app_id = ?
			UNION
			SELECT sd.source_app_id FROM app_shared_data sd
			JOIN reach r ON sd.app_id = r.id
		)
		SELECT 1 FROM reach WHERE id = ? LIMIT 1`,
		startAppID, targetAppID,
	).Scan(&hit)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// HasActiveAppScheduleRuns also covers inherited running rows not registered
// in this owner's in-memory jobs manager. Call while new admissions are fenced.
func (s *Store) HasActiveAppScheduleRuns(appID int64) (bool, error) {
	var active bool
	err := s.db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM schedule_runs r JOIN app_schedules sc ON sc.id = r.schedule_id
		WHERE sc.app_id = ? AND r.status = 'running'
	)`, appID).Scan(&active)
	return active, err
}

func (s *Store) RevokeSharedData(consumerAppID, sourceAppID int64) error {
	res, err := s.db.Exec(`
		DELETE FROM app_shared_data WHERE app_id = ? AND source_app_id = ?`,
		consumerAppID, sourceAppID,
	)
	if err != nil {
		return fmt.Errorf("revoke shared data: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListSharedDataSources(consumerAppID int64) ([]*SharedDataMount, error) {
	rows, err := s.db.Query(`
		SELECT sd.id, sd.app_id, sd.source_app_id, a.slug, sd.created_at
		FROM app_shared_data sd
		JOIN apps a ON a.id = sd.source_app_id
		WHERE sd.app_id = ? ORDER BY a.slug`, consumerAppID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*SharedDataMount{}
	for rows.Next() {
		var m SharedDataMount
		if err := rows.Scan(&m.ID, &m.AppID, &m.SourceAppID, &m.SourceSlug, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// ListSharedDataConsumers returns the mounts other apps have of sourceAppID's
// data, by the slug of the app that reads it.
func (s *Store) ListSharedDataConsumers(sourceAppID int64) ([]*SharedDataConsumer, error) {
	rows, err := s.db.Query(`
		SELECT sd.app_id, a.slug, sd.created_at
		FROM app_shared_data sd
		JOIN apps a ON a.id = sd.app_id
		WHERE sd.source_app_id = ? ORDER BY a.slug`, sourceAppID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*SharedDataConsumer{}
	for rows.Next() {
		var c SharedDataConsumer
		if err := rows.Scan(&c.AppID, &c.Slug, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// ScheduleFreshness is one row of the cross-fleet freshness view: a schedule
// joined to its app, plus the last run and last successful run. It feeds the
// Prometheus collector, the `schedule status` CLI, and the admin banner.
type ScheduleFreshness struct {
	ScheduleID             int64
	Slug                   string
	Name                   string
	Enabled                bool
	CronExpr               string
	Timezone               *string
	CreatedAt              time.Time
	TimeoutSeconds         int
	DeployTrigger          string
	OnFailure              string
	CurrentDeploymentID    *int64
	CurrentAppVersion      string
	CurrentContentDigest   string
	LastRunID              *int64     // id of the most recent run, nil if never run
	LastRunAt              *time.Time // started_at of the most recent run, nil if never run
	LastRunStatus          string     // status of that run, "" if never run
	LastSuccessAt          *time.Time // finished_at of the most recent succeeded run, nil if never
	ProducerDeploymentID   *int64
	ProducerAppVersion     string
	ProducerContentDigest  string
	ActiveRunID            *int64     // newest status=running row, nil when none is active
	ActiveRunAt            *time.Time // started_at for ActiveRunID
	ActiveRunContentDigest string
	DeployTriggerSatisfied bool
	ProducerRepairRequired bool
	// ProducerRepairAvoidable reports whether on_failure=keep_serving would
	// have kept the required repair from quarantining the app. Nil when a
	// repair is required and nothing recorded which runs caused it.
	ProducerRepairAvoidable *bool
	// DataRefresh is the outcome of the schedule's latest finished
	// data-publishing run: DataRefreshOK, DataRefreshFailed, or empty when the
	// schedule publishes no data, is retired, or has no such run yet.
	DataRefresh             string
	ProducerFingerprint     string
	ProducerPublishedAt     *time.Time
	ConvergenceObligationID *int64
	ConvergenceStatus       string
	ConvergenceRunID        *int64
	ConvergenceError        string
	ActivationStatus        string
	ActivationPhase         string
	ActivationCreatedAt     *time.Time
	ActivationUpdatedAt     *time.Time
	ActivationDueAt         *time.Time
	ActivationGeneration    *int64
	ActivationError         string

	ActivationCapacityDeferredAt *time.Time
	ActivationCapacityDeferrals  int

	// ConsecutiveFailures counts failed and timed_out runs started after the
	// latest succeeded run (in run-id order), within retained run history.
	// interrupted, cancelled and superseded runs neither count nor reset it.
	ConsecutiveFailures int
	// LastFailureAt is finished_at of the newest failed or timed_out run,
	// nil when the schedule has none in retained history.
	LastFailureAt *time.Time
	// LastInterruptedAt is finished_at of the newest interrupted run, nil
	// when the schedule has none in retained history. Interruptions are most
	// often recorded at startup, before any counter has been scraped, so this
	// database-backed value is what makes them reliably alertable.
	LastInterruptedAt *time.Time
}

// EffectiveLocation resolves this schedule's timezone against the server
// default, mirroring Schedule.EffectiveLocation.
func (f *ScheduleFreshness) EffectiveLocation(def *time.Location) *time.Location {
	return resolveLocation(f.Timezone, def)
}

// EffectiveLocationChecked preserves an invalid stored timezone as unknown for
// strict health/convergence consumers. Runtime scheduling retains the tolerant
// fallback above so one corrupted row cannot crash scheduler startup.
func (f *ScheduleFreshness) EffectiveLocationChecked(def *time.Location) (*time.Location, error) {
	return resolveLocationChecked(f.Timezone, def)
}

// ScheduleFreshness returns one row per schedule across all apps, with the last
// run, last success, authoritative producer, and current convergence
// obligation resolved via correlated subqueries (SQLite has no LATERAL).
// Last success uses finished_at so a slow-but-recently-finished job reads as
// fresh; producer provenance is deliberately independent of bounded history.
func (s *Store) ScheduleFreshness() ([]ScheduleFreshness, error) {
	return s.scheduleFreshness("")
}

// ScheduleFreshnessByApp returns the same freshness rows as ScheduleFreshness
// restricted to one app, so the per-app schedule list can report last run and
// staleness without scanning the fleet. Both share one query body, so the two
// views can never disagree about what "last success" means.
func (s *Store) ScheduleFreshnessByApp(appID int64) ([]ScheduleFreshness, error) {
	return s.scheduleFreshness("WHERE sc.app_id = ?", appID)
}

// scheduleFreshness runs the freshness query with an optional WHERE clause.
// The clause is a constant supplied by the callers above, never user input.
//
// Every history lookup asks for one status at a time so that it is a single
// index seek. A list of statuses ordered by id reads and sorts all their runs.
func (s *Store) scheduleFreshness(where string, args ...any) ([]ScheduleFreshness, error) {
	rows, err := s.db.Query(`
		SELECT sc.id, a.slug, sc.name, CASE WHEN sc.enabled = 1 THEN 1 ELSE 0 END,
		  sc.cron_expr, sc.timezone, sc.created_at, sc.timeout_seconds, sc.deploy_trigger, sc.on_failure,
		  (SELECT id FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1),
		  (SELECT version FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1),
		  (SELECT content_digest FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1),
		  (SELECT id          FROM schedule_runs WHERE schedule_id=sc.id ORDER BY started_at DESC, id DESC LIMIT 1),
		  (SELECT started_at  FROM schedule_runs WHERE schedule_id=sc.id ORDER BY started_at DESC, id DESC LIMIT 1),
		  (SELECT status      FROM schedule_runs WHERE schedule_id=sc.id ORDER BY started_at DESC, id DESC LIMIT 1),
		  (SELECT finished_at FROM schedule_runs WHERE schedule_id=sc.id AND status='succeeded' ORDER BY started_at DESC, id DESC LIMIT 1),
		  (SELECT deployment_id FROM schedule_producer_state WHERE schedule_id=sc.id),
		  (SELECT app_version FROM schedule_producer_state WHERE schedule_id=sc.id),
		  (SELECT content_digest FROM schedule_producer_state WHERE schedule_id=sc.id),
		  (SELECT id         FROM schedule_runs WHERE schedule_id=sc.id AND status='running' ORDER BY started_at DESC, id DESC LIMIT 1),
		  (SELECT started_at FROM schedule_runs WHERE schedule_id=sc.id AND status='running' ORDER BY started_at DESC, id DESC LIMIT 1),
		  (SELECT content_digest FROM schedule_runs WHERE schedule_id=sc.id AND status='running' ORDER BY started_at DESC, id DESC LIMIT 1),
		  CASE
		    WHEN sc.deploy_trigger = 'never' AND NOT EXISTS (
		      SELECT 1 FROM schedule_data_uncertainty uncertainty WHERE uncertainty.schedule_id=sc.id
		    ) THEN 1
		    WHEN sc.deploy_trigger = 'first_deploy' AND EXISTS (
		      SELECT 1 FROM schedule_producer_state ps WHERE ps.schedule_id=sc.id
		    ) AND NOT EXISTS (
		      SELECT 1 FROM schedule_data_uncertainty uncertainty
		      WHERE uncertainty.schedule_id=sc.id
		    ) THEN 1
		    WHEN sc.deploy_trigger = 'bundle_change' AND EXISTS (
		      SELECT 1 FROM schedule_producer_state ps
		      WHERE ps.schedule_id=sc.id AND ps.in_doubt=0 AND ((sc.inputs_json IN ('','[]','null') AND ps.content_digest=(
              SELECT content_digest FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1
            )) OR EXISTS (
              SELECT 1 FROM schedule_deploy_obligations scoped
              WHERE scoped.schedule_id=sc.id AND scoped.deployment_id=(SELECT id FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1)
                AND scoped.producer_fingerprint LIKE 'inputs:%' AND scoped.producer_fingerprint=ps.producer_fingerprint AND scoped.producer_inputs_json=sc.inputs_json
            )) AND ps.producer_command_json=sc.command_json
		    ) AND NOT EXISTS (
		      SELECT 1 FROM schedule_data_uncertainty uncertainty
		      WHERE uncertainty.schedule_id=sc.id
		    ) THEN 1
		    ELSE 0
		  END,
		  CASE WHEN `+avoidableRepairConditionSQL+` THEN 2 WHEN `+unknownRepairCauseConditionSQL+` THEN 3 WHEN EXISTS (
		    SELECT 1 FROM schedule_data_uncertainty uncertainty WHERE uncertainty.schedule_id=sc.id
		  ) THEN 1 ELSE 0 END,
		  (SELECT producer_fingerprint FROM schedule_producer_state WHERE schedule_id=sc.id),
		  (SELECT published_at FROM schedule_producer_state WHERE schedule_id=sc.id),
		  (SELECT id FROM schedule_deploy_obligations o
		   WHERE o.schedule_id=sc.id
		     AND o.deployment_id=(SELECT id FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1)
		     AND o.producer_command_json=sc.command_json ORDER BY o.id DESC LIMIT 1),
		  (SELECT status FROM schedule_deploy_obligations o
		   WHERE o.schedule_id=sc.id
		     AND o.deployment_id=(SELECT id FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1)
		     AND o.producer_command_json=sc.command_json ORDER BY o.id DESC LIMIT 1),
		  (SELECT schedule_run_id FROM schedule_deploy_obligations o
		   WHERE o.schedule_id=sc.id
		     AND o.deployment_id=(SELECT id FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1)
		     AND o.producer_command_json=sc.command_json ORDER BY o.id DESC LIMIT 1),
		  (SELECT last_error FROM schedule_deploy_obligations o
		   WHERE o.schedule_id=sc.id
		     AND o.deployment_id=(SELECT id FROM deployments WHERE app_id=sc.app_id AND status='succeeded' ORDER BY id DESC LIMIT 1)
		     AND o.producer_command_json=sc.command_json ORDER BY o.id DESC LIMIT 1),
		  sa.status, sa.phase, sa.created_at, sa.updated_at, sa.due_at, sa.target_generation,
		  sa.capacity_deferred_at, sa.capacity_deferrals,
		  CASE WHEN sa.last_error <> '' THEN sa.last_error ELSE sa.defer_reason END,
		  (SELECT COUNT(*) FROM schedule_runs fr
		   WHERE fr.schedule_id=sc.id AND (fr.status = 'failed' OR fr.status = 'timed_out')
		     AND fr.id > COALESCE((SELECT MAX(ok.id) FROM schedule_runs ok
		                           WHERE ok.schedule_id=sc.id AND ok.status='succeeded'), 0)),
		  (SELECT finished_at FROM schedule_runs WHERE id = (
		     SELECT MAX(newest.id) FROM (
		       SELECT MAX(id) AS id FROM schedule_runs WHERE schedule_id=sc.id AND status='failed'
		       UNION ALL
		       SELECT MAX(id) AS id FROM schedule_runs WHERE schedule_id=sc.id AND status='timed_out'
		     ) newest)),
		  (SELECT finished_at FROM schedule_runs
		   WHERE schedule_id=sc.id AND status='interrupted' ORDER BY id DESC LIMIT 1),
		  `+scheduleDataRefreshSQL+`
		FROM app_schedules sc JOIN apps a ON a.id = sc.app_id
		LEFT JOIN schedule_activations sa ON sa.id = COALESCE(
			(SELECT MAX(id) FROM schedule_activations
			 WHERE app_id = sc.app_id AND schedule_id = sc.id AND status IN ('running', 'repairing')),
			(SELECT MAX(id) FROM schedule_activations
			 WHERE app_id = sc.app_id AND schedule_id = sc.id)
		)
		`+where+`
		ORDER BY a.slug, sc.name`, args...)
	if err != nil {
		return nil, fmt.Errorf("schedule freshness: %w", err)
	}
	defer rows.Close()
	var out []ScheduleFreshness
	for rows.Next() {
		var fr ScheduleFreshness
		var enabled int // SQLite stores BOOLEAN as INTEGER; database/sql has no int->bool scan
		var tz sql.NullString
		var currentDeploymentID sql.NullInt64
		var currentVersion, currentDigest sql.NullString
		var lastRunID sql.NullInt64
		var lastRunAt sql.NullTime
		var lastStatus sql.NullString
		var lastSuccess sql.NullTime
		var producerDeploymentID sql.NullInt64
		var producerVersion, producerDigest sql.NullString
		var activeRunID sql.NullInt64
		var activeRunAt sql.NullTime
		var activeRunDigest sql.NullString
		var deploySatisfied int
		var producerRepairRequired int
		var producerFingerprint sql.NullString
		var producerPublishedAt sql.NullTime
		var obligationID, obligationRunID sql.NullInt64
		var convergenceStatus, convergenceError sql.NullString
		var activationStatus, activationPhase, activationError sql.NullString
		var activationCreated, activationUpdated, activationDue sql.NullTime
		var activationGeneration, activationCapacityDeferrals sql.NullInt64
		var activationCapacityDeferred sql.NullTime
		var lastFailure, lastInterrupted sql.NullTime
		if err := rows.Scan(&fr.ScheduleID, &fr.Slug, &fr.Name, &enabled, &fr.CronExpr, &tz,
			&fr.CreatedAt, &fr.TimeoutSeconds, &fr.DeployTrigger, &fr.OnFailure, &currentDeploymentID, &currentVersion, &currentDigest,
			&lastRunID, &lastRunAt, &lastStatus, &lastSuccess, &producerDeploymentID, &producerVersion, &producerDigest,
			&activeRunID, &activeRunAt, &activeRunDigest, &deploySatisfied, &producerRepairRequired,
			&producerFingerprint, &producerPublishedAt, &obligationID, &convergenceStatus, &obligationRunID, &convergenceError,
			&activationStatus, &activationPhase, &activationCreated,
			&activationUpdated, &activationDue, &activationGeneration, &activationCapacityDeferred, &activationCapacityDeferrals, &activationError,
			&fr.ConsecutiveFailures, &lastFailure, &lastInterrupted, &fr.DataRefresh); err != nil {
			return nil, err
		}
		fr.Enabled = enabled != 0
		if lastFailure.Valid {
			v := lastFailure.Time
			fr.LastFailureAt = &v
		}
		if lastInterrupted.Valid {
			v := lastInterrupted.Time
			fr.LastInterruptedAt = &v
		}
		fr.DeployTriggerSatisfied = deploySatisfied != 0
		fr.ProducerRepairRequired = producerRepairRequired != 0
		if producerRepairRequired != 3 {
			avoidable := producerRepairRequired == 2
			fr.ProducerRepairAvoidable = &avoidable
		}
		fr.ProducerFingerprint = producerFingerprint.String
		if producerPublishedAt.Valid {
			v := producerPublishedAt.Time
			fr.ProducerPublishedAt = &v
		}
		if obligationID.Valid {
			v := obligationID.Int64
			fr.ConvergenceObligationID = &v
		}
		fr.ConvergenceStatus = convergenceStatus.String
		if obligationRunID.Valid {
			v := obligationRunID.Int64
			fr.ConvergenceRunID = &v
		}
		fr.ConvergenceError = convergenceError.String
		if currentDeploymentID.Valid {
			v := currentDeploymentID.Int64
			fr.CurrentDeploymentID = &v
		}
		fr.CurrentAppVersion = currentVersion.String
		fr.CurrentContentDigest = currentDigest.String
		if tz.Valid && tz.String != "" {
			v := tz.String
			fr.Timezone = &v
		}
		if lastRunID.Valid {
			v := lastRunID.Int64
			fr.LastRunID = &v
		}
		if lastRunAt.Valid {
			v := lastRunAt.Time
			fr.LastRunAt = &v
		}
		if lastStatus.Valid {
			fr.LastRunStatus = lastStatus.String
		}
		if lastSuccess.Valid {
			v := lastSuccess.Time
			fr.LastSuccessAt = &v
		}
		if producerDeploymentID.Valid {
			v := producerDeploymentID.Int64
			fr.ProducerDeploymentID = &v
		}
		fr.ProducerAppVersion = producerVersion.String
		fr.ProducerContentDigest = producerDigest.String
		if activeRunID.Valid {
			v := activeRunID.Int64
			fr.ActiveRunID = &v
		}
		if activeRunAt.Valid {
			v := activeRunAt.Time
			fr.ActiveRunAt = &v
		}
		fr.ActiveRunContentDigest = activeRunDigest.String
		fr.ActivationCapacityDeferrals = int(activationCapacityDeferrals.Int64)
		if activationCapacityDeferred.Valid {
			v := activationCapacityDeferred.Time
			fr.ActivationCapacityDeferredAt = &v
		}
		fr.ActivationStatus = activationStatus.String
		fr.ActivationPhase = activationPhase.String
		fr.ActivationError = activationError.String
		if activationCreated.Valid {
			v := activationCreated.Time
			fr.ActivationCreatedAt = &v
		}
		if activationUpdated.Valid {
			v := activationUpdated.Time
			fr.ActivationUpdatedAt = &v
		}
		if activationDue.Valid {
			v := activationDue.Time
			fr.ActivationDueAt = &v
		}
		if activationGeneration.Valid {
			v := activationGeneration.Int64
			fr.ActivationGeneration = &v
		}
		out = append(out, fr)
	}
	return out, rows.Err()
}

// --- helpers ---

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSchedule(s rowScanner) (*Schedule, error) {
	var sched Schedule
	var enabled, retired int
	var tz sql.NullString
	err := s.Scan(&sched.ID, &sched.AppID, &sched.Name, &sched.CronExpr, &sched.CommandJSON, &sched.InputsJSON,
		&enabled, &sched.TimeoutSeconds, &sched.OverlapPolicy, &sched.MissedPolicy,
		&sched.DeployTrigger, &tz, &sched.OnSuccess, &sched.MinRollIntervalSeconds, &sched.RollFallback,
		&sched.MaxDeferAgeSeconds, &sched.ManagedBy, &retired, &sched.OnFailure, &sched.CreatedAt, &sched.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sched.Enabled = enabled != 0
	sched.Retired = retired != 0
	if tz.Valid {
		sched.Timezone = &tz.String
	}
	return &sched, nil
}

func scanScheduleRun(s rowScanner) (*ScheduleRun, error) {
	var r ScheduleRun
	var uid, deploymentID, deployObligationID, targetGeneration, activationID sql.NullInt64
	var publishesData int
	var fin sql.NullTime
	var ex sql.NullInt64
	err := s.Scan(&r.ID, &r.ScheduleID, &r.Status, &r.Trigger, &uid,
		&r.StartedAt, &fin, &ex, &r.LogPath, &r.OnSuccess, &r.MinRollIntervalSeconds,
		&r.RollFallback, &r.MaxDeferAgeSeconds, &deploymentID, &r.AppVersion, &r.ContentDigest,
		&r.ProducerFingerprint, &r.ProducerCommandJSON, &publishesData, &deployObligationID,
		&targetGeneration, &r.OnFailure, &activationID, &r.ActivationStatus, &r.ActivationPhase, &r.ActivationError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if uid.Valid {
		v := uid.Int64
		r.TriggeredByUserID = &v
	}
	r.PublishesData = publishesData != 0
	if deploymentID.Valid {
		v := deploymentID.Int64
		r.DeploymentID = &v
	}
	if deployObligationID.Valid {
		v := deployObligationID.Int64
		r.DeployObligationID = &v
	}
	if fin.Valid {
		v := fin.Time
		r.FinishedAt = &v
	}
	if ex.Valid {
		v := int(ex.Int64)
		r.ExitCode = &v
	}
	if targetGeneration.Valid {
		v := targetGeneration.Int64
		r.TargetGeneration = &v
	}
	if activationID.Valid {
		v := activationID.Int64
		r.ActivationID = &v
	}
	return &r, nil
}

func normalizeScheduleAction(action string) string {
	if strings.TrimSpace(action) == "" {
		return "none"
	}
	return strings.TrimSpace(action)
}

func normalizeRollFallback(fallback string) string {
	if strings.TrimSpace(fallback) == "" {
		return "defer"
	}
	return strings.TrimSpace(fallback)
}

const (
	// ScheduleOnFailureQuarantine treats a failed data-publishing run as a
	// possibly partial write: the app stops serving until a run succeeds.
	ScheduleOnFailureQuarantine = "quarantine"
	// ScheduleOnFailureKeepServing records the operator's declaration that the
	// producer publishes atomically, so a failed run leaves the earlier data
	// intact and the app keeps serving it.
	ScheduleOnFailureKeepServing = "keep_serving"
)

func normalizeOnFailure(policy string) string {
	if strings.TrimSpace(policy) == "" {
		return ScheduleOnFailureQuarantine
	}
	return strings.TrimSpace(policy)
}

// runOnFailure is the policy a run is admitted with. A run that proves a
// deployment always quarantines on failure: its data is what makes the new
// code safe to serve, so an earlier publication is no substitute for it.
func runOnFailure(p InsertScheduleRunParams) string {
	if p.Trigger == "deploy" || p.DeployObligationID != nil {
		return ScheduleOnFailureQuarantine
	}
	return normalizeOnFailure(p.OnFailure)
}

func normalizeDeployTrigger(trigger string) string {
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		return "never"
	}
	return trigger
}
