package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/lifecycle/scheduler"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/safego"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

type scheduleDTO struct {
	ManagedBy              string   `json:"managed_by"`
	Retired                bool     `json:"retired"`
	Inputs                 []string `json:"inputs,omitempty"`
	ID                     int64    `json:"id"`
	AppID                  int64    `json:"app_id"`
	Name                   string   `json:"name"`
	CronExpr               string   `json:"cron_expr"`
	Command                []string `json:"command"`
	Enabled                bool     `json:"enabled"`
	TimeoutSeconds         int      `json:"timeout_seconds"`
	OverlapPolicy          string   `json:"overlap_policy"`
	MissedPolicy           string   `json:"missed_policy"`
	OnSuccess              string   `json:"on_success"`
	MinRollIntervalSeconds int      `json:"min_roll_interval_seconds"`
	RollFallback           string   `json:"roll_fallback"`
	MaxDeferAgeSeconds     int      `json:"max_defer_age_seconds"`
	DeployTrigger          string   `json:"deploy_trigger"`
	// OnFailure is what a failed run means for the app's data: quarantine
	// stops the app until a run succeeds, keep_serving leaves it serving the
	// earlier publication.
	OnFailure string `json:"on_failure"`
	// Timezone is the raw stored value; null/nil means "inherit server default".
	Timezone *string `json:"timezone"`
	// EffectiveTimezone is the resolved IANA zone name that will actually be
	// used when firing this schedule (after server-default and UTC fallback).
	EffectiveTimezone string `json:"effective_timezone"`
	// TimezoneInherited is true when no per-schedule timezone is stored and
	// the effective zone comes from the server default.
	TimezoneInherited bool    `json:"timezone_inherited"`
	NextFire          *string `json:"next_fire,omitempty"`
	// DSTAdvisory warns when a fixed-hour schedule in a DST-observing zone will
	// fire twice on the fall-back day. Omitted when the schedule is safe.
	DSTAdvisory *string `json:"dst_advisory,omitempty"`
	// RollFeasibilityAdvisory is computed from the same live surge estimate and
	// host floor used by activation admission. It is advisory because available
	// memory can change between configuration and execution.
	RollFeasibilityAdvisory *string `json:"roll_feasibility_advisory,omitempty"`
	// Convergence reports the desired-state result of a write without implying
	// that an idempotent request necessarily admitted a new run.
	Convergence *ScheduleConvergenceResult `json:"convergence,omitempty"`
	Warning     string                     `json:"warning,omitempty"`

	// Freshness, populated only on the list endpoint (where it is computed
	// from run history) and omitted everywhere else. Field names and meanings
	// match GET /api/fleet/schedules/status so a caller reading either surface
	// applies one definition of "stale".
	//
	// Omitted rather than null on create/update responses: null here means
	// "never run", a claim those responses cannot make about an existing
	// schedule. Stale is present on every list row, including never-run
	// schedules, which can themselves be overdue.
	LastRunID               *int64                 `json:"last_run_id,omitempty"`
	LastRunAt               *string                `json:"last_run_at,omitempty"`
	LastRunStatus           *string                `json:"last_run_status,omitempty"`
	LastSuccessAt           *string                `json:"last_success_at,omitempty"`
	LastSuccessAgeS         *int64                 `json:"last_success_age_s,omitempty"`
	Stale                   **bool                 `json:"stale,omitempty"`
	Refreshing              *bool                  `json:"refreshing,omitempty"`
	ActiveRunID             **int64                `json:"active_run_id,omitempty"`
	ActiveRunContentDigest  *string                `json:"active_run_content_digest,omitempty"`
	CurrentDeploymentID     **int64                `json:"current_deployment_id,omitempty"`
	CurrentAppVersion       *string                `json:"current_app_version,omitempty"`
	CurrentContentDigest    *string                `json:"current_content_digest,omitempty"`
	ProducerDeploymentID    **int64                `json:"producer_deployment_id,omitempty"`
	ProducerAppVersion      *string                `json:"producer_app_version,omitempty"`
	ProducerContentDigest   *string                `json:"producer_content_digest,omitempty"`
	DeployTriggerSatisfied  *bool                  `json:"deploy_trigger_satisfied,omitempty"`
	ProducerRepairRequired  *bool                  `json:"producer_repair_required,omitempty"`
	ProducerRepairAvoidable **bool                 `json:"producer_repair_avoidable,omitempty"`
	DataRefresh             *string                `json:"data_refresh,omitempty"`
	ProducerFingerprint     *string                `json:"producer_fingerprint,omitempty"`
	ProducerPublishedAt     **string               `json:"producer_published_at,omitempty"`
	ConvergenceObligationID **int64                `json:"convergence_obligation_id,omitempty"`
	ConvergenceStatus       *string                `json:"convergence_status,omitempty"`
	ConvergenceRunID        **int64                `json:"convergence_run_id,omitempty"`
	ConvergenceError        *string                `json:"convergence_error,omitempty"`
	FreshnessError          *string                `json:"freshness_error,omitempty"`
	LatestActivation        *db.ScheduleActivation `json:"latest_activation,omitempty"`
}

// applyFreshness fills the freshness half of the DTO from a freshness row.
func (d *scheduleDTO) applyFreshness(fr db.ScheduleFreshness, def *time.Location, now time.Time) {
	stale, staleErr := scheduleStale(fr, def, now)
	refreshing := schedulespec.IsRefreshing(scheduleFreshnessPolicy(fr), now)
	freshnessError := ""
	if staleErr != nil {
		freshnessError = "freshness could not be computed"
		var unknown *bool
		d.Stale = &unknown
	} else {
		value := &stale
		d.Stale = &value
	}
	d.Refreshing = &refreshing
	d.ActiveRunID = &fr.ActiveRunID
	d.ActiveRunContentDigest = &fr.ActiveRunContentDigest
	d.CurrentDeploymentID = &fr.CurrentDeploymentID
	d.CurrentAppVersion = &fr.CurrentAppVersion
	d.CurrentContentDigest = &fr.CurrentContentDigest
	d.ProducerDeploymentID = &fr.ProducerDeploymentID
	d.ProducerAppVersion = &fr.ProducerAppVersion
	d.ProducerContentDigest = &fr.ProducerContentDigest
	d.DeployTriggerSatisfied = &fr.DeployTriggerSatisfied
	d.ProducerRepairRequired = &fr.ProducerRepairRequired
	d.ProducerRepairAvoidable = &fr.ProducerRepairAvoidable
	d.DataRefresh = &fr.DataRefresh
	d.ProducerFingerprint = &fr.ProducerFingerprint
	d.ConvergenceObligationID = &fr.ConvergenceObligationID
	d.ConvergenceStatus = &fr.ConvergenceStatus
	d.ConvergenceRunID = &fr.ConvergenceRunID
	d.ConvergenceError = &fr.ConvergenceError
	var publishedAt *string
	if fr.ProducerPublishedAt != nil {
		v := fr.ProducerPublishedAt.UTC().Format(time.RFC3339)
		publishedAt = &v
	}
	d.ProducerPublishedAt = &publishedAt
	d.FreshnessError = &freshnessError
	d.LastRunID = fr.LastRunID
	if fr.LastRunAt != nil {
		v := fr.LastRunAt.UTC().Format(time.RFC3339)
		d.LastRunAt = &v
	}
	if fr.LastRunStatus != "" {
		v := fr.LastRunStatus
		d.LastRunStatus = &v
	}
	if fr.LastSuccessAt != nil {
		v := fr.LastSuccessAt.UTC().Format(time.RFC3339)
		d.LastSuccessAt = &v
		age := int64(now.Sub(*fr.LastSuccessAt).Seconds())
		d.LastSuccessAgeS = &age
	}
}

func toScheduleDTO(sc *db.Schedule, next *time.Time, serverDefaultLoc *time.Location) scheduleDTO {
	var cmd []string
	_ = json.Unmarshal([]byte(sc.CommandJSON), &cmd)
	var inputs []string
	_ = json.Unmarshal([]byte(sc.InputsJSON), &inputs)
	if serverDefaultLoc == nil {
		serverDefaultLoc = time.UTC
	}
	loc := sc.EffectiveLocation(serverDefaultLoc)
	inherited := sc.Timezone == nil || *sc.Timezone == ""
	out := scheduleDTO{
		ManagedBy: sc.ManagedBy, Retired: sc.Retired,
		ID: sc.ID, AppID: sc.AppID, Name: sc.Name, CronExpr: sc.CronExpr,
		Command: cmd, Inputs: inputs, Enabled: sc.Enabled, TimeoutSeconds: sc.TimeoutSeconds,
		OverlapPolicy: sc.OverlapPolicy, MissedPolicy: sc.MissedPolicy,
		DeployTrigger: sc.DeployTrigger,
		OnSuccess:     sc.OnSuccess, MinRollIntervalSeconds: sc.MinRollIntervalSeconds,
		RollFallback: sc.RollFallback, MaxDeferAgeSeconds: sc.MaxDeferAgeSeconds,
		OnFailure:         sc.OnFailure,
		Timezone:          sc.Timezone,
		EffectiveTimezone: loc.String(),
		TimezoneInherited: inherited,
	}
	if next != nil {
		s := next.Format(time.RFC3339)
		out.NextFire = &s
	}
	if advisory := scheduler.DSTAdvisory(sc.CronExpr, loc, time.Now()); advisory != "" {
		out.DSTAdvisory = &advisory
	}
	return out
}

// GET /api/apps/{slug}/schedules
func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	app, u, ok := s.requireExplicitAppAccess(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	canManage := s.effectiveCanManageApp(u, app)
	rows, err := s.store.ListSchedulesByApp(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	// One extra query for the whole list, not one per schedule: freshness is
	// what a caller would otherwise reconstruct from per-schedule run history.
	fresh, err := s.store.ScheduleFreshnessByApp(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	byID := make(map[int64]db.ScheduleFreshness, len(fresh))
	for _, fr := range fresh {
		byID[fr.ScheduleID] = fr
	}
	activations, err := s.store.LatestScheduleActivationsByApp(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	latestActivation := make(map[int64]*db.ScheduleActivation)
	for _, activation := range activations {
		if activation.ScheduleID != nil {
			if _, exists := latestActivation[*activation.ScheduleID]; !exists {
				latestActivation[*activation.ScheduleID] = activation
			}
		}
	}
	def := s.cfg.Scheduler.Location
	now := time.Now()
	out := make([]scheduleDTO, 0, len(rows))
	for _, sc := range rows {
		var next *time.Time
		if s.scheduler != nil {
			if t, err := s.scheduler.NextFire(sc.ID); err == nil {
				next = &t
			}
		}
		dto := toScheduleDTO(sc, next, def)
		dto.RollFeasibilityAdvisory = s.rollFeasibilityAdvisory(app, sc.OnSuccess, sc.RollFallback)
		if fr, ok := byID[sc.ID]; ok {
			if !canManage {
				hideDiagnostic(&fr.ConvergenceError)
			}
			dto.applyFreshness(fr, def, now)
		}
		dto.LatestActivation = latestActivation[sc.ID]
		if !canManage {
			hideActivationFailure(dto.LatestActivation)
		}
		out = append(out, dto)
	}
	limit, offset := parsePagination(r)
	writeList(w, out, limit, offset, nil)
}

// POST /api/apps/{slug}/schedules
func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	release := s.acquireDeployLock(app.Slug)
	defer release()
	app, ok = s.rereadAuthorizedApp(w, r, app.Slug, app.ID)
	if !ok {
		return
	}
	var req struct {
		Name                   string   `json:"name"`
		CronExpr               string   `json:"cron_expr"`
		Command                []string `json:"command"`
		Enabled                *bool    `json:"enabled"`
		TimeoutSeconds         int      `json:"timeout_seconds"`
		OverlapPolicy          string   `json:"overlap_policy"`
		MissedPolicy           string   `json:"missed_policy"`
		Timezone               *string  `json:"timezone"`
		DeployTrigger          string   `json:"deploy_trigger"`
		OnSuccess              string   `json:"on_success"`
		MinRollIntervalSeconds int      `json:"min_roll_interval_seconds"`
		RollFallback           string   `json:"roll_fallback"`
		MaxDeferAgeSeconds     int      `json:"max_defer_age_seconds"`
		OnFailure              string   `json:"on_failure"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	tzStr := ""
	if req.Timezone != nil {
		tzStr = *req.Timezone
	}
	if err := schedulespec.Validate(req.Name, req.CronExpr, tzStr, req.Command, req.TimeoutSeconds, req.OverlapPolicy, req.MissedPolicy); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	deployTrigger, err := schedulespec.NormalizeDeployTrigger(req.DeployTrigger)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	onSuccess, rollFallback, err := schedulespec.ValidateActivationPolicySeconds(
		req.OnSuccess, int64(req.MinRollIntervalSeconds), req.RollFallback, int64(req.MaxDeferAgeSeconds))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	onFailure, err := schedulespec.ValidateOnFailure(req.OnFailure, deployTrigger, onSuccess)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.validateScheduleActivationForApp(app, onSuccess); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := s.dischargeElasticOrphanRisk(app.ID); err != nil {
		reqLog(r).Error("discharge elastic orphan-risk marker", "slug", app.Slug, "err", err)
		writeInternal(w, r, "verify elastic worker lifetime", err)
		return
	}
	if err := s.validateScheduleProducerTopology(app, deployTrigger, onSuccess); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Normalise empty string to nil (inherit server default).
	var storedTZ *string
	if req.Timezone != nil && *req.Timezone != "" {
		storedTZ = req.Timezone
	}
	cmdJSON, _ := json.Marshal(req.Command)
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	id, err := s.store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: req.Name, CronExpr: req.CronExpr,
		CommandJSON: string(cmdJSON), Enabled: enabled,
		TimeoutSeconds: req.TimeoutSeconds, OverlapPolicy: req.OverlapPolicy,
		MissedPolicy: req.MissedPolicy, DeployTrigger: deployTrigger, Timezone: storedTZ,
		OnSuccess: onSuccess, MinRollIntervalSeconds: req.MinRollIntervalSeconds,
		RollFallback: rollFallback, MaxDeferAgeSeconds: req.MaxDeferAgeSeconds,
		OnFailure: onFailure,
	})
	if err != nil {
		if errors.Is(err, db.ErrScheduleNameExists) {
			// A schedule with this name exists. Check whether the config is
			// identical: if so, return 200 no-op; otherwise, 409 Conflict.
			existing, lookupErr := s.store.GetScheduleByName(app.ID, req.Name)
			if lookupErr != nil {
				writeError(w, http.StatusConflict, db.ErrScheduleNameExists.Error())
				return
			}
			if existing.Retired {
				writeError(w, http.StatusConflict, "schedule is retired; redeclare it in shinyhub.toml to revive it")
				return
			}
			tzMatch := (storedTZ == nil && existing.Timezone == nil) ||
				(storedTZ != nil && existing.Timezone != nil && *storedTZ == *existing.Timezone)
			if existing.CronExpr == req.CronExpr &&
				existing.CommandJSON == string(cmdJSON) &&
				existing.Enabled == enabled &&
				existing.TimeoutSeconds == req.TimeoutSeconds &&
				existing.OverlapPolicy == req.OverlapPolicy &&
				existing.MissedPolicy == req.MissedPolicy &&
				existing.DeployTrigger == deployTrigger &&
				existing.OnSuccess == onSuccess &&
				existing.MinRollIntervalSeconds == req.MinRollIntervalSeconds &&
				existing.RollFallback == rollFallback &&
				existing.MaxDeferAgeSeconds == req.MaxDeferAgeSeconds &&
				existing.OnFailure == onFailure &&
				tzMatch {
				// Identical config: idempotent no-op.
				dto := toScheduleDTO(existing, nil, s.cfg.Scheduler.Location)
				dto.RollFeasibilityAdvisory = s.rollFeasibilityAdvisory(app, existing.OnSuccess, existing.RollFallback)
				dto.Convergence, err = s.reconcileCurrentSchedule(app.ID, existing.ID)
				if err != nil {
					dto.Warning = "schedule is unchanged, but convergence reconciliation is pending asynchronous repair: " + err.Error()
				}
				writeJSON(w, http.StatusOK, dto)
				return
			}
			writeError(w, http.StatusConflict, db.ErrScheduleNameExists.Error())
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	postcommitWarning := ""
	if err := s.reloadScheduler(id, app.Slug, req.Name); err != nil {
		postcommitWarning = "schedule was created, but scheduler reload requires asynchronous repair: " + err.Error()
	}
	s.audit(r, "schedule_create", "schedule", fmt.Sprintf("%d", id), db.AuditDetail(map[string]any{
		"app":                       app.Slug,
		"name":                      req.Name,
		"effective_timezone":        effectiveTZLabel(storedTZ, s.cfg.Scheduler.Location),
		"on_success":                onSuccess,
		"min_roll_interval_seconds": req.MinRollIntervalSeconds,
		"roll_fallback":             rollFallback,
		"max_defer_age_seconds":     req.MaxDeferAgeSeconds,
		"on_failure":                onFailure,
	}))

	sc, _ := s.store.GetSchedule(id)
	dto := toScheduleDTO(sc, nil, s.cfg.Scheduler.Location)
	dto.Warning = postcommitWarning
	dto.RollFeasibilityAdvisory = s.rollFeasibilityAdvisory(app, sc.OnSuccess, sc.RollFallback)
	dto.Convergence, err = s.reconcileCurrentSchedule(app.ID, id)
	if err != nil {
		if dto.Warning != "" {
			dto.Warning += "; "
		}
		dto.Warning += "schedule was created, but convergence reconciliation requires asynchronous repair: " + err.Error()
	}
	writeJSON(w, http.StatusCreated, dto)
}

// PATCH /api/apps/{slug}/schedules/{id}
func (s *Server) handlePatchSchedule(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	release := s.acquireDeployLock(app.Slug)
	defer release()
	app, ok = s.rereadAuthorizedApp(w, r, app.Slug, app.ID)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	sc, err := s.store.GetSchedule(id)
	if err != nil || sc.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if sc.Retired {
		writeError(w, http.StatusConflict, "schedule is retired; redeclare it in shinyhub.toml before editing or running it")
		return
	}

	// Decode the body twice: once into a raw map to detect key presence, and
	// once into a typed struct for all other fields. This lets us implement the
	// tri-state timezone contract:
	//   key absent          -> unchanged (do not touch stored value)
	//   key present, null   -> clear to inherit (SetTimezone=true, Timezone=nil)
	//   key present, ""     -> clear to inherit (SetTimezone=true, Timezone=nil)
	//   key present, "<tz>" -> validate and set (SetTimezone=true, Timezone=&v)
	// All other PATCH fields use plain *T + omitempty because they have no
	// "clear to default" semantic — absent and null both mean "unchanged".
	bodyBytes, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &rawFields); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	allowed := map[string]bool{
		"name": true, "cron_expr": true, "command": true, "enabled": true,
		"timeout_seconds": true, "overlap_policy": true, "missed_policy": true,
		"timezone": true, "deploy_trigger": true, "on_success": true,
		"min_roll_interval_seconds": true, "roll_fallback": true,
		"max_defer_age_seconds": true, "on_failure": true,
	}
	for field := range rawFields {
		if !allowed[field] {
			writeError(w, http.StatusBadRequest, "unknown schedule field: "+field)
			return
		}
	}

	var req struct {
		Name                   *string   `json:"name,omitempty"`
		CronExpr               *string   `json:"cron_expr,omitempty"`
		Command                *[]string `json:"command,omitempty"`
		Enabled                *bool     `json:"enabled,omitempty"`
		TimeoutSeconds         *int      `json:"timeout_seconds,omitempty"`
		OverlapPolicy          *string   `json:"overlap_policy,omitempty"`
		MissedPolicy           *string   `json:"missed_policy,omitempty"`
		DeployTrigger          *string   `json:"deploy_trigger,omitempty"`
		OnSuccess              *string   `json:"on_success,omitempty"`
		MinRollIntervalSeconds *int      `json:"min_roll_interval_seconds,omitempty"`
		RollFallback           *string   `json:"roll_fallback,omitempty"`
		MaxDeferAgeSeconds     *int      `json:"max_defer_age_seconds,omitempty"`
		OnFailure              *string   `json:"on_failure,omitempty"`
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}

	// Resolve timezone tri-state from the raw map.
	// tzPresent is true when the key appeared in the JSON body at all.
	// tzValue holds the new stored value (nil = clear to inherit).
	var tzPresent bool
	var tzValue *string // nil = clear to inherit, non-nil = the new IANA zone
	if raw, present := rawFields["timezone"]; present {
		tzPresent = true
		// Unmarshal as *string so JSON null decodes to nil and a string to &v.
		var v *string
		if err := json.Unmarshal(raw, &v); err != nil {
			writeError(w, http.StatusBadRequest, "timezone must be a string or null")
			return
		}
		if v != nil && *v != "" {
			tzValue = v // non-empty string: validate below
		}
		// null or empty string -> tzValue stays nil (clear to inherit)
	}

	// Validate all provided fields by composing against the existing record.
	name := sc.Name
	if req.Name != nil {
		name = *req.Name
	}
	cronExpr := sc.CronExpr
	if req.CronExpr != nil {
		cronExpr = *req.CronExpr
	}
	var cmd []string
	_ = json.Unmarshal([]byte(sc.CommandJSON), &cmd)
	if req.Command != nil {
		cmd = *req.Command
	}
	timeout := sc.TimeoutSeconds
	if req.TimeoutSeconds != nil {
		timeout = *req.TimeoutSeconds
	}
	overlap := sc.OverlapPolicy
	if req.OverlapPolicy != nil {
		overlap = *req.OverlapPolicy
	}
	missed := sc.MissedPolicy
	if req.MissedPolicy != nil {
		missed = *req.MissedPolicy
	}
	deployTrigger := sc.DeployTrigger
	if req.DeployTrigger != nil {
		deployTrigger, err = schedulespec.NormalizeDeployTrigger(*req.DeployTrigger)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		*req.DeployTrigger = deployTrigger
	}
	onSuccess := sc.OnSuccess
	if req.OnSuccess != nil {
		onSuccess = *req.OnSuccess
	}
	minRollInterval := sc.MinRollIntervalSeconds
	if req.MinRollIntervalSeconds != nil {
		minRollInterval = *req.MinRollIntervalSeconds
	} else if req.OnSuccess != nil {
		requested := strings.TrimSpace(*req.OnSuccess)
		if requested == "" || requested == "none" {
			// Disabling rollout also disables its damper. Requiring every PATCH
			// client to discover and explicitly clear a stored dependent field
			// makes a valid state transition needlessly fail.
			minRollInterval = 0
			zero := 0
			req.MinRollIntervalSeconds = &zero
		}
	}
	rollFallback := sc.RollFallback
	if req.RollFallback != nil {
		rollFallback = *req.RollFallback
	}
	maxDeferAge := sc.MaxDeferAgeSeconds
	if req.MaxDeferAgeSeconds != nil {
		maxDeferAge = *req.MaxDeferAgeSeconds
	}
	if req.OnSuccess != nil {
		requested := strings.TrimSpace(*req.OnSuccess)
		if requested == "" || requested == "none" {
			rollFallback = "defer"
			maxDeferAge = 0
			fallback := "defer"
			zero := 0
			req.RollFallback = &fallback
			req.MaxDeferAgeSeconds = &zero
		}
	}
	// Compose timezone for validation: use the incoming value when the key was
	// present (empty string = clear = validate as ""); fall back to the existing
	// stored value when the key was absent (unchanged semantics).
	tzForValidation := ""
	if tzPresent {
		if tzValue != nil {
			tzForValidation = *tzValue
		}
	} else if sc.Timezone != nil {
		tzForValidation = *sc.Timezone
	}
	if err := schedulespec.Validate(name, cronExpr, tzForValidation, cmd, timeout, overlap, missed); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	normalizedAction, normalizedFallback, err := schedulespec.ValidateActivationPolicySeconds(
		onSuccess, int64(minRollInterval), rollFallback, int64(maxDeferAge))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// keep_serving only applies to a schedule that publishes data. A PATCH
	// that ends that (deploy_trigger=never without a roll) returns the policy
	// to its default rather than fail on a field the client did not send.
	onFailure := sc.OnFailure
	if req.OnFailure != nil {
		onFailure = *req.OnFailure
	} else if !schedulespec.PublishesData(deployTrigger, normalizedAction) {
		onFailure = schedulespec.OnFailureQuarantine
	}
	onFailure, err = schedulespec.ValidateOnFailure(onFailure, deployTrigger, normalizedAction)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var onFailureUpdate *string
	if onFailure != sc.OnFailure {
		onFailureUpdate = &onFailure
	}
	if err := s.validateScheduleActivationForApp(app, normalizedAction); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := s.dischargeElasticOrphanRisk(app.ID); err != nil {
		reqLog(r).Error("discharge elastic orphan-risk marker", "slug", app.Slug, "err", err)
		writeInternal(w, r, "verify elastic worker lifetime", err)
		return
	}
	if err := s.validateScheduleProducerTopology(app, deployTrigger, normalizedAction); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if req.OnSuccess != nil {
		*req.OnSuccess = normalizedAction
	}
	if req.RollFallback != nil {
		*req.RollFallback = normalizedFallback
	}

	var cmdJSONPtr *string
	if req.Command != nil {
		b, _ := json.Marshal(*req.Command)
		v := string(b)
		cmdJSONPtr = &v
	}

	updateParams := db.UpdateScheduleParams{
		Name: req.Name, CronExpr: req.CronExpr, CommandJSON: cmdJSONPtr,
		Enabled: req.Enabled, TimeoutSeconds: req.TimeoutSeconds,
		OverlapPolicy: req.OverlapPolicy, MissedPolicy: req.MissedPolicy,
		DeployTrigger: req.DeployTrigger,
		OnSuccess:     req.OnSuccess, MinRollIntervalSeconds: req.MinRollIntervalSeconds,
		RollFallback: req.RollFallback, MaxDeferAgeSeconds: req.MaxDeferAgeSeconds,
		OnFailure: onFailureUpdate,
	}
	if tzPresent {
		// Key was in the body: update the column regardless of value.
		// tzValue=nil -> stored NULL (inherit); tzValue=&v -> store the zone.
		updateParams.SetTimezone = true
		updateParams.Timezone = tzValue
	}

	if err := s.store.UpdateSchedule(id, updateParams); err != nil {
		if errors.Is(err, db.ErrScheduleNameExists) {
			writeError(w, http.StatusConflict, db.ErrScheduleNameExists.Error())
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	// Series are keyed by schedule name, so a rename would otherwise leave the
	// old name's counters exported forever. Forget them before the reload
	// seeds the new name.
	if s.metrics != nil && req.Name != nil && *req.Name != sc.Name {
		s.metrics.ForgetSchedule(app.Slug, sc.Name)
	}
	postcommitWarning := ""
	if err := s.reloadScheduler(id, app.Slug, sc.Name); err != nil {
		postcommitWarning = "schedule was updated, but scheduler reload requires asynchronous repair: " + err.Error()
	}
	fresh, err := s.store.GetSchedule(id)
	if err != nil {
		writeInternal(w, r, "reload updated schedule", err)
		return
	}
	s.audit(r, "schedule_update", "schedule", fmt.Sprintf("%d", id), db.AuditDetail(map[string]any{
		"app":  app.Slug,
		"name": sc.Name,
		"activation_policy": map[string]any{
			"before": activationPolicyDetail(sc.OnSuccess, sc.MinRollIntervalSeconds, sc.RollFallback, sc.MaxDeferAgeSeconds),
			"after":  activationPolicyDetail(fresh.OnSuccess, fresh.MinRollIntervalSeconds, fresh.RollFallback, fresh.MaxDeferAgeSeconds),
		},
		"on_failure": map[string]any{"before": sc.OnFailure, "after": fresh.OnFailure},
	}))
	dto := toScheduleDTO(fresh, nil, s.cfg.Scheduler.Location)
	dto.Warning = postcommitWarning
	dto.RollFeasibilityAdvisory = s.rollFeasibilityAdvisory(app, fresh.OnSuccess, fresh.RollFallback)
	dto.Convergence, err = s.reconcileCurrentSchedule(app.ID, id)
	if err != nil {
		if dto.Warning != "" {
			dto.Warning += "; "
		}
		dto.Warning += "schedule was updated, but convergence reconciliation requires asynchronous repair: " + err.Error()
	}
	writeJSON(w, http.StatusOK, dto)
}

// validateScheduleActivationForApp fails closed for topologies the first
// rollout engine cannot recover safely. This validation belongs at every write
// boundary (REST and manifest), so unsupported intent is never persisted and
// then silently ignored.
// activationPolicyDetail is one side of a schedule_update activation_policy
// before/after pair, keyed as the API spells the fields.
func activationPolicyDetail(onSuccess string, minRollIntervalSeconds int, rollFallback string, maxDeferAgeSeconds int) map[string]any {
	return map[string]any{
		"on_success":                onSuccess,
		"min_roll_interval_seconds": minRollIntervalSeconds,
		"roll_fallback":             rollFallback,
		"max_defer_age_seconds":     maxDeferAgeSeconds,
	}
}

func (s *Server) validateScheduleActivationForApp(app *db.App, action string) error {
	if action != "roll" {
		return nil
	}
	if s.clustered {
		return errors.New("on_success=roll is currently supported only on a single control-plane instance")
	}
	isolation := app.WorkerIsolation
	if isolation == "" {
		isolation = s.cfg.Runtime.DefaultWorkerIsolation
	}
	if isolation == "" {
		isolation = "multiplex"
	}
	if isolation == "grouped" {
		if s.manager == nil {
			return errors.New("grouped roll requires a local process manager")
		}
		if reason := s.groupedHandoffRuntimeReason(app); reason != "" {
			return errors.New(reason)
		}
		return nil
	}
	if isolation != "multiplex" {
		return fmt.Errorf("on_success=roll requires multiplex worker isolation; app uses %s", isolation)
	}
	placement := app.PlacementMap()
	if len(placement) == 0 {
		placement = map[string]int{s.cfg.Runtime.DefaultTierName(): app.Replicas}
	}
	for tier := range placement {
		runtimeName, ok := s.cfg.Runtime.RuntimeForTier(tier)
		if !ok && tier == s.cfg.Runtime.DefaultTierName() && len(s.cfg.Runtime.Tiers) == 0 {
			runtimeName = s.cfg.Runtime.Mode
			if runtimeName == "" {
				runtimeName = "native"
			}
			ok = true
		}
		if !ok {
			return fmt.Errorf("on_success=roll cannot resolve runtime tier %q", tier)
		}
		if runtimeName != "native" && runtimeName != "docker" {
			return fmt.Errorf("on_success=roll supports only local native or Docker tiers; tier %q uses %s", tier, runtimeName)
		}
		if s.nodeForTier != nil && s.nodeForTier(tier) != "" {
			return fmt.Errorf("on_success=roll does not yet support remote worker tier %q", tier)
		}
	}
	return nil
}

// producerTierRequirement opens every producer rejection with the property
// the topology lacks, so an operator learns what to change rather than which
// mode was refused.
const producerTierRequirement = "data-producing schedules need a local native tier, whose processes inherit the server's publication and consumer-lifetime locks"

// validateScheduleProducerTopology decides whether a data-producing schedule
// may exist on this app. A producer publishes behind two physical locks that
// only local native processes inherit: the exclusive candidate-producer fence
// and the consumer-lifetime lock every native worker holds while it runs.
// Any worker isolation qualifies, because native elastic workers record their
// identity before they execute. Container, ECS and remote runtimes have
// acceptance-before-handle-persistence windows that no inventory scan can
// prove empty, so they are refused.
//
// An app that ran elastic workers under a ShinyHub version without durable
// identities carries an orphan-risk marker. Its producers stay refused until
// the consumer-lifetime lock is observed free, which proves that no such
// worker survives on this host. This check is read-only; handlers holding the
// app operation lock discharge the marker through dischargeElasticOrphanRisk
// before validating.
func (s *Server) validateScheduleProducerTopology(app *db.App, deployTrigger, onSuccess string) error {
	if deployTrigger == schedulespec.DeployTriggerNever && onSuccess != "roll" {
		return nil
	}
	for _, tier := range s.producerTiers(app) {
		if s.nodeForTier != nil && s.nodeForTier(tier) != "" {
			return fmt.Errorf("%s; tier %q runs on a remote worker node", producerTierRequirement, tier)
		}
		runtimeName, ok := s.cfg.Runtime.RuntimeForTier(tier)
		if !ok && tier == s.cfg.Runtime.DefaultTierName() && len(s.cfg.Runtime.Tiers) == 0 {
			runtimeName = s.cfg.Runtime.Mode
			if runtimeName == "" {
				runtimeName = "native"
			}
			ok = true
		}
		if !ok {
			return fmt.Errorf("%s; tier %q is not configured", producerTierRequirement, tier)
		}
		if runtimeName != "native" {
			return fmt.Errorf("%s; tier %q uses %s", producerTierRequirement, tier, runtimeName)
		}
	}
	// An unsaved preflight candidate has no past workers to account for.
	if app.ID == 0 {
		return nil
	}
	orphanRisk, err := s.store.AppElasticOrphanRisk(app.ID)
	if err != nil {
		return fmt.Errorf("read elastic orphan-risk marker: %w", err)
	}
	if !orphanRisk {
		return nil
	}
	if s.jobs == nil {
		return errors.New("cannot verify that no elastic worker from an earlier ShinyHub version is still serving this app: consumer-lifetime lock unavailable")
	}
	free, err := s.jobs.ConsumerLifetimeFree(app.ID)
	if err != nil {
		return fmt.Errorf("probe consumer-lifetime lock: %w", err)
	}
	if !free {
		return errors.New("an elastic worker started by an earlier ShinyHub version may still be serving this app and holds its consumer-lifetime lock; stop the app, make sure no worker process of it remains (a host reboot also clears it), then retry")
	}
	return nil
}

// producerTiers lists, in stable order, every tier the app's processes run
// on: the placed replica tiers and, when the app is not multiplex, the tier
// elastic workers spawn on.
func (s *Server) producerTiers(app *db.App) []string {
	placement := app.PlacementMap()
	if len(placement) == 0 {
		placement = map[string]int{s.cfg.Runtime.DefaultTierName(): app.Replicas}
	}
	seen := make(map[string]bool, len(placement)+1)
	for tier := range placement {
		seen[tier] = true
	}
	if deploy.ResolveWorkerIsolation(app.WorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation) != "multiplex" {
		seen[s.elasticSpawnTier()] = true
	}
	tiers := make([]string, 0, len(seen))
	for tier := range seen {
		tiers = append(tiers, tier)
	}
	sort.Strings(tiers)
	return tiers
}

// elasticSpawnTier is the tier elastic workers start on. Spawn uses the
// runtime's default tier and ignores the app's placement.
func (s *Server) elasticSpawnTier() string {
	if tier := s.cfg.Runtime.DefaultTierName(); tier != "" {
		return tier
	}
	return process.DefaultTier
}

// dischargeElasticOrphanRisk clears an app's orphan-risk marker once the
// consumer-lifetime lock proves that no native worker of the app survives.
// The caller holds the app operation lock, which elastic spawn also takes, so
// no worker can start between the probe and the clear. Without a jobs
// manager the marker stays and producer validation keeps refusing.
func (s *Server) dischargeElasticOrphanRisk(appID int64) error {
	if s.jobs == nil {
		return nil
	}
	orphanRisk, err := s.store.AppElasticOrphanRisk(appID)
	if err != nil {
		return fmt.Errorf("read elastic orphan-risk marker: %w", err)
	}
	if !orphanRisk {
		return nil
	}
	free, err := s.jobs.ConsumerLifetimeFree(appID)
	if err != nil {
		return fmt.Errorf("probe consumer-lifetime lock: %w", err)
	}
	if !free {
		return nil
	}
	return s.store.ClearElasticOrphanRisk(appID)
}

// DELETE /api/apps/{slug}/schedules/{id}
func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	release := s.acquireDeployLock(app.Slug)
	defer release()
	app, ok = s.rereadAuthorizedApp(w, r, app.Slug, app.ID)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	sc, err := s.store.GetSchedule(id)
	if err != nil || sc.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if repairRequired, err := s.store.ScheduleProducerRepairRequired(id); err != nil {
		writeInternal(w, r, "check producer repair state", err)
		return
	} else if repairRequired {
		writeError(w, http.StatusConflict, "cannot delete a producer with an unrepaired failed data write; run it successfully before deleting it")
		return
	}
	deleted, err := s.store.DeleteScheduleIfIdle(id)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if !deleted {
		writeError(w, http.StatusConflict, "cannot delete a schedule while a run or data activation is active")
		return
	}
	if s.scheduler != nil {
		_ = s.scheduler.Remove(id)
	}
	if s.metrics != nil {
		s.metrics.ForgetSchedule(app.Slug, sc.Name)
	}
	if s.jobs != nil {
		s.jobs.ForgetSchedule(id)
	}
	// The schedule row is gone by the time anyone reads this event, so the id in
	// resource_id resolves to nothing. Record what identified it - which app,
	// what it was called, and when it ran - or the audit trail says only that
	// some numbered schedule was deleted.
	s.audit(r, "schedule_delete", "schedule", fmt.Sprintf("%d", id), db.AuditDetail(map[string]any{
		"app": app.Slug, "name": sc.Name, "cron": sc.CronExpr,
	}))
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/apps/{slug}/schedules/{id}/activation/cancel
func (s *Server) handleCancelScheduleActivation(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	sc, err := s.store.GetSchedule(id)
	if err != nil || sc.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	a, err := s.store.CancelQueuedScheduleActivation(id, time.Now().UTC())
	switch {
	case errors.Is(err, db.ErrScheduleActivationBusy):
		writeError(w, http.StatusConflict, "activation is already running or repairing and cannot be cancelled safely")
		return
	case errors.Is(err, db.ErrNotFound):
		writeError(w, http.StatusConflict, "no queued activation to cancel")
		return
	case err != nil:
		writeInternal(w, r, "internal server error", err)
		return
	}
	s.audit(r, "schedule_activation_cancel", "schedule", fmt.Sprintf("%d", id), db.AuditDetail(map[string]any{
		"app": app.Slug, "name": sc.Name, "activation_id": a.ID, "target_generation": a.TargetGeneration,
	}))
	writeJSON(w, http.StatusOK, a)
}

// manualRunAdmissionWait bounds how long a manual run waits for another
// operation on the app. A deploy can hold the app for minutes, and a run that
// starts long after the click, or after the caller gave up, is unexpected.
var manualRunAdmissionWait = 2 * time.Second

// POST /api/apps/{slug}/schedules/{id}/run
func (s *Server) handleRunSchedule(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), manualRunAdmissionWait)
	defer cancel()
	release, err := s.waitAppOperation(ctx, app.Slug)
	if err != nil {
		if ctx.Err() == nil {
			writeInternal(w, r, "failed to start run", err)
			return
		}
		writeError(w, http.StatusConflict, "another operation on this app is in progress; try again when it finishes")
		return
	}
	defer release()
	app, ok = s.rereadAuthorizedApp(w, r, app.Slug, app.ID)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	sc, err := s.store.GetSchedule(id)
	if err != nil || sc.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if sc.Retired {
		writeError(w, http.StatusConflict, "schedule is retired; redeclare it in shinyhub.toml before editing or running it")
		return
	}
	user := auth.UserFromContext(r.Context())
	var uid *int64
	if user != nil {
		u := user.ID
		uid = &u
	}
	if s.jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "scheduler unavailable")
		return
	}
	// Run admits the run synchronously (insert row + overlap policy) and
	// executes the command in its own goroutine, so this does not block on
	// the run finishing but does surface admission failures to the caller.
	runID, err := s.jobs.Run(id, scheduler.TriggerManual, uid)
	if err != nil {
		if errors.Is(err, jobs.ErrManagerStopped) {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "schedule admissions are temporarily unavailable; retry after reload or ownership handoff completes")
			return
		}
		// The app was tombstoned after this request was authorized: a
		// deletion that ran while the request waited for the deploy lock.
		if errors.Is(err, jobs.ErrAppDeleting) {
			writeError(w, http.StatusConflict, "app is being deleted")
			return
		}
		// The schedule cannot run right now; each message says what to do.
		if errors.Is(err, jobs.ErrScheduleBusy) || errors.Is(err, jobs.ErrAppDeploying) ||
			errors.Is(err, jobs.ErrAppCompatibilityQuarantined) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeInternal(w, r, "failed to start run", err)
		return
	}
	s.audit(r, "schedule_run_manual", "schedule", fmt.Sprintf("%d", id), db.AuditDetail(map[string]any{
		"app": app.Slug, "name": sc.Name, "run_id": runID,
	}))
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "started", "run_id": runID})
}

// GET /api/apps/{slug}/schedules/{id}/runs
//
// Run metadata (status, exit code, timing, trigger) is intentionally readable by
// any user with explicit access to the app. This is deliberately less restrictive
// than the run LOG endpoint (handleScheduleRunLogs), which requires manage rights
// because log content can echo secret env values; metadata cannot. The two guards
// differ on purpose - do not "tidy" this into requireManageApp. The one field
// that can quote the app's output, why the roll after a run failed, is hidden
// from a caller who does not manage the app.
func (s *Server) handleListScheduleRuns(w http.ResponseWriter, r *http.Request) {
	app, u, ok := s.requireExplicitAppAccess(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	sc, err := s.store.GetSchedule(id)
	if err != nil || sc.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	limit, offset := paginationParams(r, 50, 200)
	runs, err := s.store.ListScheduleRuns(id, limit, offset)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	// Run history can be large, so the page is fetched at the DB layer; report
	// the full count separately for an accurate envelope total.
	total, err := s.store.CountScheduleRuns(id)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if !s.effectiveCanManageApp(u, app) {
		for _, run := range runs {
			hideDiagnostic(&run.ActivationError)
		}
	}
	writeListPage(w, runs, total, limit, offset, nil)
}

// POST /api/apps/{slug}/schedules/{id}/runs/{run_id}/cancel
func (s *Server) handleCancelScheduleRun(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	scheduleID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	runID, err := strconv.ParseInt(chi.URLParam(r, "run_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad run id")
		return
	}
	// Verify the run belongs to a schedule owned by the caller's app.
	run, err := s.store.GetScheduleRun(runID)
	if errors.Is(err, db.ErrNotFound) || err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if run.ScheduleID != scheduleID {
		// The {id} in the URL and the run's schedule must agree.
		writeError(w, http.StatusBadRequest, "run does not belong to the given schedule")
		return
	}
	sched, err := s.store.GetSchedule(run.ScheduleID)
	if errors.Is(err, db.ErrNotFound) || err != nil || sched.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if s.jobs != nil {
		if err := s.jobs.Cancel(runID); err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/apps/{slug}/schedules/{id}/runs/{run_id}
//
// Like handleListScheduleRuns, run metadata uses requireExplicitAppAccess. The
// run's log content (handleScheduleRunLogs) is the only schedule-run read that
// requires manage rights, because logs can leak secret env values; the metadata
// returned here (status, exit code, timing) cannot. The activation error can, and
// is hidden from a caller who does not manage the app.
func (s *Server) handleGetScheduleRun(w http.ResponseWriter, r *http.Request) {
	app, u, ok := s.requireExplicitAppAccess(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	scheduleID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	runID, err := strconv.ParseInt(chi.URLParam(r, "run_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad run id")
		return
	}
	run, err := s.store.GetScheduleRun(runID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if run.ScheduleID != scheduleID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	sched, err := s.store.GetSchedule(run.ScheduleID)
	if err != nil || sched.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !s.effectiveCanManageApp(u, app) {
		hideDiagnostic(&run.ActivationError)
	}
	writeJSON(w, http.StatusOK, run)
}

// GET /api/apps/{slug}/schedules/{id}/runs/{run_id}/logs
//
// Run logs are stderr+stdout of the scheduled command. They can include
// values that the command happened to print which originate from the
// app's secret env vars (e.g. an HTTP client logging an Authorization
// header), so the endpoint requires manage rights — matching the policy
// applied to the live app log stream at GET /api/apps/{slug}/logs.
func (s *Server) handleScheduleRunLogs(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	scheduleID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad schedule id")
		return
	}
	runID, err := strconv.ParseInt(chi.URLParam(r, "run_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad run id")
		return
	}
	run, err := s.store.GetScheduleRun(runID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if run.ScheduleID != scheduleID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	sched, err := s.store.GetSchedule(run.ScheduleID)
	if err != nil || sched.AppID != app.ID {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	// follow selects the response shape, mirroring GET /api/apps/{slug}/logs:
	// follow=false returns a one-shot plain-text body (no SSE framing) for
	// scripted callers; follow=true (the default) returns an event stream.
	// Live following only happens while the run is still running; a finished
	// run's static log is flushed once and the stream closes.
	follow := true
	if raw := r.URL.Query().Get("follow"); raw != "" {
		switch raw {
		case "true", "1":
			follow = true
		case "false", "0":
			follow = false
		default:
			writeError(w, http.StatusBadRequest, "follow must be true or false")
			return
		}
	}
	if follow {
		run = s.awaitRunLog(r.Context(), run)
		// The log may have taken a while to appear, so the caller is authorized
		// for it as a new request would be.
		if credentialExpired(r.Context(), time.Now()) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if app, ok = s.rereadAuthorizedApp(w, r, app.Slug, app.ID); !ok {
			return
		}
	}
	if run.LogPath == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if _, err := os.Stat(run.LogPath); err != nil {
		writeError(w, http.StatusNotFound, "log file not found")
		return
	}
	if !follow {
		writeLogFilePlain(w, run.LogPath, defaultLogTail)
		return
	}
	if run.Status == "running" {
		// Live run: follow the log but stop when the run reaches a terminal
		// state, so the stream is finite and clients can read the final exit
		// code afterwards.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		safego.Go("run log completion watch", func() { s.cancelWhenRunDone(ctx, cancel, runID) })
		if !streamLogFile(w, r.WithContext(ctx), run.LogPath, s.followLog(r, app)) {
			return
		}
	} else {
		// Finished run: a one-shot SSE dump of the static log, then close.
		streamLogFile(w, r, run.LogPath, nil)
	}
	// EventSource treats an ordinary EOF as a dropped connection and retries.
	// Only a terminal run may finish the viewer; disconnects and follower
	// failures must retain their normal reconnect behavior. Empty event data
	// keeps legacy line-oriented CLI readers from printing a synthetic log line.
	if r.Context().Err() == nil {
		finished, err := s.store.GetScheduleRun(runID)
		if err == nil && finished.Status != "running" && finished.Status != "pending" {
			fmt.Fprint(w, "event: complete\ndata:\n\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}
}

// A run row exists, and its id is returned to the caller that triggered it,
// before the job manager has created the log file and recorded its path. For
// a run queued behind another under overlap_policy = "queue" that takes as
// long as the run ahead of it. A follower polls for the log at
// runLogAppearPollInterval, backing off to runLogAppearPollMax.
const (
	runLogAppearPollInterval = 50 * time.Millisecond
	runLogAppearPollMax      = time.Second
)

func runLogReady(run *db.ScheduleRun) bool {
	if run.LogPath == "" {
		return false
	}
	_, err := os.Stat(run.LogPath)
	return err == nil
}

// awaitRunLog returns the run once its log file exists. It waits for as long
// as the run is still starting or running, since an admitted run will execute;
// a finished run without a log never gains one. When the run ends first or the
// request is cancelled it returns the latest row, and the caller reports the
// missing log.
func (s *Server) awaitRunLog(ctx context.Context, run *db.ScheduleRun) *db.ScheduleRun {
	interval := runLogAppearPollInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for !runLogReady(run) && (run.Status == "running" || run.Status == "pending") {
		select {
		case <-ctx.Done():
			return run
		case <-timer.C:
			latest, err := s.store.GetScheduleRun(run.ID)
			if err != nil {
				return run
			}
			run = latest
			interval = min(interval*2, runLogAppearPollMax)
			timer.Reset(interval)
		}
	}
	return run
}

// terminalRunPollInterval is how often a live run-log stream polls the run's
// status to detect completion.
const terminalRunPollInterval = 500 * time.Millisecond

// finalLineDrainGrace gives the log follower a brief window to deliver the
// last lines a process flushed just before exiting, before the stream closes.
const finalLineDrainGrace = 300 * time.Millisecond

// cancelWhenRunDone polls the run's status and cancels ctx once the run leaves
// the "running" state, ending a live log-follow stream.
func (s *Server) cancelWhenRunDone(ctx context.Context, cancel context.CancelFunc, runID int64) {
	ticker := time.NewTicker(terminalRunPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, err := s.store.GetScheduleRun(runID)
			if err != nil {
				continue
			}
			if run.Status != "running" {
				time.Sleep(finalLineDrainGrace)
				cancel()
				return
			}
		}
	}
}

// effectiveTZLabel returns a human-readable label of the timezone that will
// actually be used for a newly created schedule, for audit logging.
func effectiveTZLabel(storedTZ *string, serverDefault *time.Location) string {
	if storedTZ != nil && *storedTZ != "" {
		return *storedTZ
	}
	if serverDefault == nil {
		return "UTC"
	}
	return serverDefault.String() + " (server default)"
}

// paginationParams reads limit + offset query params, applying defaults + caps.
func paginationParams(r *http.Request, defLimit, max int) (limit, offset int) {
	limit = defLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > max {
		limit = max
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
		}
	}
	return
}

// --- Shared data ---

type sharedDataDTO struct {
	SourceSlug string `json:"source_slug"`
	SourceID   int64  `json:"source_id"`
	// Warning is set on grant under the native runtime, where the read-only
	// mount is a convention only (the source data dir is symlinked and the
	// filesystem still permits writes through it). Empty under the Docker
	// runtime, which enforces read-only at the OS level.
	Warning string `json:"warning,omitempty"`
}

// sharedDataNativeWarning explains that the read-only shared-data mount is not
// OS-enforced under the native runtime. Surfaced on grant so operators can
// choose the Docker runtime when they need real enforcement.
const sharedDataNativeWarning = "Read-only is a convention under the native runtime: the source data dir is symlinked and writes through it are not blocked. Switch to the Docker runtime for OS-level read-only enforcement."

// GET /api/apps/{slug}/shared-data
func (s *Server) handleListSharedData(w http.ResponseWriter, r *http.Request) {
	app, _, ok := s.requireExplicitAppAccess(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	rows, err := s.store.ListSharedDataSources(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	out := make([]sharedDataDTO, 0, len(rows))
	u := auth.UserFromContext(r.Context())
	for _, m := range rows {
		if u != nil && !u.AppInScope(m.SourceSlug) {
			continue
		}
		out = append(out, sharedDataDTO{SourceSlug: m.SourceSlug, SourceID: m.SourceAppID})
	}
	limit, offset := parsePagination(r)
	writeList(w, out, limit, offset, nil)
}

// POST /api/apps/{slug}/shared-data
func (s *Server) handleGrantSharedData(w http.ResponseWriter, r *http.Request) {
	app, ok := s.requireManageApp(w, r, chi.URLParam(r, "slug"))
	if !ok {
		return
	}
	release, lockErr := s.acquireAppOperation(app.Slug, false)
	if lockErr != nil {
		writeError(w, http.StatusConflict, lockErr.Error())
		return
	}
	defer release()
	app, ok = s.rereadAuthorizedApp(w, r, app.Slug, app.ID)
	if !ok {
		return
	}
	var req struct {
		SourceSlug string `json:"source_slug"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SourceSlug == "" {
		writeError(w, http.StatusBadRequest, "source_slug required")
		return
	}
	user := auth.UserFromContext(r.Context())
	if user == nil || !user.AppInScope(req.SourceSlug) {
		writeError(w, http.StatusNotFound, "source app not found")
		return
	}
	src, err := s.store.GetApp(req.SourceSlug)
	if err != nil {
		writeError(w, http.StatusNotFound, "source app not found")
		return
	}
	// A mount hands every file of the source app to code the caller controls,
	// and outlasts the caller's own access. So it takes the right that reading
	// those files takes, which is managing the source app. Somebody who may not
	// even see that app learns nothing about it here.
	visible, err := s.canViewApp(user, src)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if !visible {
		writeError(w, http.StatusNotFound, "source app not found")
		return
	}
	manages, err := s.managesApp(user, src)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if !manages {
		writeError(w, http.StatusForbidden, "mounting the data of "+src.Slug+" requires managing that app; ask one of its managers")
		return
	}
	releaseRuns, runErr := s.pauseSharedDataRuns(app.ID)
	if runErr != nil {
		s.sharedDataRunError(w, r, runErr)
		return
	}
	defer releaseRuns()
	if err := s.store.GrantSharedData(app.ID, src.ID); err != nil {
		switch {
		case errors.Is(err, db.ErrSelfMount), errors.Is(err, db.ErrSharedDataCycle):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, db.ErrDuplicateMount):
			// The mount already exists; the outcome is in place. Return 200 with
			// the existing mount descriptor so the caller can act idempotently.
			writeJSON(w, http.StatusOK, sharedDataDTO{SourceSlug: src.Slug, SourceID: src.ID})
		default:
			writeInternal(w, r, "internal server error", err)
		}
		return
	}
	s.audit(r, "shared_data_grant", "app", app.Slug, db.AuditDetail(map[string]any{"source": src.Slug}))
	dto := sharedDataDTO{SourceSlug: src.Slug, SourceID: src.ID}
	if s.cfg.Runtime.Mode != "docker" {
		dto.Warning = sharedDataNativeWarning
	}
	writeJSON(w, http.StatusCreated, dto)
}
