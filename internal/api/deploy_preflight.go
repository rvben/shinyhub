package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/availability"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

// deployPreflightRequest describes a deploy that has not happened yet: the
// bundle manifest that would be uploaded, the app type the bundle detects as,
// and the fleet-layer settings a `fleet apply` would PATCH after the deploy.
type deployPreflightRequest struct {
	Manifest string                   `json:"manifest"`
	AppType  string                   `json:"app_type"`
	Settings *deployPreflightSettings `json:"settings"`
	// ScheduleEdits asks for the bundle-owned schedules whose stored fields
	// differ from the manifest. A client sets it when the manifest belongs to
	// the bundle the server already runs, where a difference is an edit made
	// on the server.
	ScheduleEdits bool `json:"schedule_edits"`
}

// deployPreflightSettings is the subset of fleet [app.config] the server
// validates against its own policy (replica and autoscale ceilings). Keys the
// server has no policy for are rejected by the strict decoder rather than
// silently accepted, so a client never mistakes "ignored" for "checked".
type deployPreflightSettings struct {
	Availability *string `json:"availability"`
	Replicas     *int    `json:"replicas"`
	Autoscale    *struct {
		Enabled     *bool    `json:"enabled"`
		MinReplicas *int     `json:"min_replicas"`
		MaxReplicas *int     `json:"max_replicas"`
		Target      *float64 `json:"target"`
	} `json:"autoscale"`
}

func (p *deployPreflightSettings) appSettings() deploy.AppSettings {
	var m deploy.AppSettings
	if p == nil {
		return m
	}
	m.Availability = p.Availability
	m.Replicas = p.Replicas
	if p.Autoscale != nil {
		as := &deploy.AutoscaleSettings{Enabled: p.Autoscale.Enabled}
		if p.Autoscale.MinReplicas != nil {
			as.MinReplicas = *p.Autoscale.MinReplicas
		}
		if p.Autoscale.MaxReplicas != nil {
			as.MaxReplicas = *p.Autoscale.MaxReplicas
		}
		if p.Autoscale.Target != nil {
			as.Target = *p.Autoscale.Target
		}
		m.Autoscale = as
	}
	return m
}

// deployPreflightProblem is one rejection the deploy would produce. Stage
// "deploy" carries the exact message POST /api/apps/{slug}/deploy would return;
// stage "settings" is the post-deploy fleet config PATCH judged against the
// same server policy.
type deployPreflightProblem struct {
	Stage   string `json:"stage"`
	Message string `json:"message"`
}

type deployPreflightResponse struct {
	AvailabilityExposure *availability.Exposure   `json:"availability_exposure,omitempty"`
	Warnings             []string                 `json:"warnings,omitempty"`
	ScheduleChanges      []ManifestScheduleResult `json:"schedule_changes,omitempty"`
	Valid                bool                     `json:"valid"`
	Isolation            string                   `json:"isolation"`
	Problems             []deployPreflightProblem `json:"problems"`
}

// rOnFargateDeployMsg is the 400 body for an R bundle placed on a Fargate
// tier. The reference Fargate runner image is Python-only and the runtime does
// not prepare dependencies on the host, so the task would start and fail at
// exec with no R interpreter or restored renv.
const rOnFargateDeployMsg = "R apps are not supported on Fargate tiers: the Fargate runner image is Python-only. Place this app on a native or docker tier."

// handleDeployPreflight answers "would this deploy be accepted?" without
// changing anything. It runs the validators the deploy handler runs, in the
// same order and against the same stored app, so a rejection here is the
// rejection the deploy would have produced. A slug that does not exist yet is
// judged as the app `POST /api/apps` would create, so a fleet plan can vet a
// bundle before the app is created.
func (s *Server) handleDeployPreflight(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	slug := chi.URLParam(r, "slug")
	app, err := s.loadApp(slug)
	switch {
	case err == nil:
		existing, ok := s.requireManageApp(w, r, slug)
		if !ok {
			return
		}
		app = existing
	case errors.Is(err, db.ErrNotFound):
		if !canCreateApps(u) || !u.AppInScope(slug) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		app = &db.App{Slug: slug, Replicas: 1, Availability: "inherit"}
		if s.cfg.Runtime.DefaultReplicas > 1 {
			app.Replicas = s.cfg.Runtime.DefaultReplicas
		}
	default:
		writeInternal(w, r, "load app", err)
		return
	}

	name, _ := admittedPublisher(r)
	if !s.allowPublisherAdmission(w, r, slug, name != "") {
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	var req deployPreflightRequest
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	reply, err := s.deployPreflight(app, req)
	if err != nil {
		writeInternal(w, r, "deploy preflight failed", err)
		return
	}
	writeJSON(w, http.StatusOK, reply)
}

// deployPreflight is the handler body without HTTP concerns. Validation stops
// at the first problem, exactly as the deploy stops at its first rejection,
// so the reply never lists a settings problem the deploy would never reach.
func (s *Server) deployPreflight(app *db.App, req deployPreflightRequest) (deployPreflightResponse, error) {
	reply := deployPreflightResponse{Problems: []deployPreflightProblem{}}
	projected := *app

	var manifest *deploy.Manifest
	if req.Manifest != "" {
		m, err := deploy.ParseManifest([]byte(req.Manifest))
		if err != nil {
			reply.Problems = append(reply.Problems, deployPreflightProblem{Stage: "deploy", Message: "shinyhub.toml: " + err.Error()})
			reply.Isolation = deploy.ResolveWorkerIsolation(app.WorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation)
			return reply, nil
		}
		manifest = m
	}

	deployProblem := func() (string, error) {
		if manifest != nil {
			if ve := s.validateManifestForServer(app, manifest.App); ve != nil {
				return ve.Error(), nil
			}
			if ve := s.validateManifestActivationTopology(app, manifest); ve != nil {
				return ve.Error(), nil
			}
		}
		if req.AppType == "r" && s.appTargetsFargate(app) {
			return rOnFargateDeployMsg, nil
		}
		tier, blocked, err := s.ephemeralDataDeployBlock(app, manifestCommand(manifest))
		if err != nil {
			return "", err
		}
		if blocked {
			return ephemeralDataDeployMsg(tier), nil
		}
		// Colocated shared data is judged on the stored app, as the deploy
		// does: a consumer on a remote node whose shared source lives on
		// another node is refused before the pool is touched. The check only
		// reads placement and grants; a new slug has no grants yet.
		if err := s.checkColocatedShared(app.ID, s.tiersForApp(app)); err != nil {
			return err.Error(), nil
		}
		if app.ID != 0 {
			repair, err := s.store.AppDeploymentCompatibilityQuarantined(app.ID)
			if err != nil {
				return "", err
			}
			if repair {
				canRepair, err := s.targetHasRepairProducer(app.ID, manifest)
				if err != nil {
					return "", err
				}
				if !canRepair {
					return deploymentRepairNoProducerMessage, nil
				}
			}
		}
		return "", nil
	}
	msg, err := deployProblem()
	if err != nil {
		return reply, err
	}
	if manifest != nil {
		projectManifestSettings(&projected, manifest.App)
	}
	if msg != "" {
		reply.Problems = append(reply.Problems, deployPreflightProblem{Stage: "deploy", Message: msg})
	} else if req.Settings != nil {
		if ve := s.validateManifestForServer(&projected, req.Settings.appSettings()); ve != nil {
			reply.Problems = append(reply.Problems, deployPreflightProblem{Stage: "settings", Message: ve.Error()})
		}
	}
	if req.Settings != nil {
		projectManifestSettings(&projected, req.Settings.appSettings())
	}
	exposure := s.availabilityExposure(projected.Slug, projected.Availability)
	reply.AvailabilityExposure = &exposure
	if exposure.PolicySuppressed && len(reply.Problems) == 0 {
		reply.Warnings = append(reply.Warnings, "app availability opt-in is suppressed by server policy")
	}
	if len(reply.Problems) == 0 {
		reply.Warnings = append(reply.Warnings, manifest.OnFailureDefaultNotes()...)
	}
	if app.ID != 0 {
		existing, err := s.store.ListSchedulesByApp(app.ID)
		if err != nil {
			return reply, err
		}
		projected, retirements, err := s.projectScheduleRetirements(app.ID, manifest, existing)
		if err != nil {
			return reply, err
		}
		for _, schedule := range retirements {
			reply.ScheduleChanges = append(reply.ScheduleChanges, ManifestScheduleResult{Name: schedule.Name, Action: "retired", ScheduleID: schedule.ID})
			if err := s.store.CheckScheduleRetirement(schedule.ID); err != nil {
				reply.Problems = append(reply.Problems, deployPreflightProblem{Stage: "deploy", Message: err.Error()})
			}
		}
		if req.ScheduleEdits {
			reply.ScheduleChanges = append(reply.ScheduleChanges, editedBundleSchedules(app.ID, manifest, projected)...)
		}
	}
	reply.Valid = len(reply.Problems) == 0
	reply.Isolation = deploy.ResolveWorkerIsolation(projected.WorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation)
	return reply, nil
}

// editedBundleSchedules reports each live, bundle-owned schedule whose stored
// fields differ from its declaration in manifest. Against the bundle that is
// already deployed, a difference is an edit made on the server, which the next
// deploy overwrites. existing carries the ownership the retirement projection
// established. A declaration that cannot be read is skipped: the deploy
// validators report it.
func editedBundleSchedules(appID int64, manifest *deploy.Manifest, existing []*db.Schedule) []ManifestScheduleResult {
	if manifest == nil {
		return nil
	}
	rows := make(map[string]*db.Schedule, len(existing))
	for _, schedule := range existing {
		rows[schedule.Name] = schedule
	}
	var edited []ManifestScheduleResult
	for _, spec := range manifest.Schedules {
		row := rows[spec.Name]
		if row == nil || row.Retired || row.ManagedBy != db.ScheduleManagedByBundle {
			continue
		}
		deployTrigger, err := schedulespec.NormalizeDeployTrigger(spec.DeployTrigger)
		if err != nil {
			continue
		}
		declared, err := manifestScheduleParams(appID, spec, deployTrigger)
		if err != nil {
			continue
		}
		fields := db.ScheduleDeclarationDrift(row, declared)
		if spec.CmdJSON != "" {
			// Name the key the declaration spells its command with.
			for i, field := range fields {
				if field == "cmd" {
					fields[i] = "cmd_json"
				}
			}
		}
		if len(fields) > 0 {
			edited = append(edited, ManifestScheduleResult{Name: spec.Name, Action: "edited", ScheduleID: row.ID, Fields: fields})
		}
	}
	return edited
}

// targetHasRepairProducer mirrors the declaration overlay in
// planPrestartSchedules without creating placeholder rows or scheduling work.
// Only manually managed schedules and sparse overlays retain omitted declarations.
func (s *Server) targetHasRepairProducer(appID int64, manifest *deploy.Manifest) (bool, error) {
	schedules, err := s.store.ListSchedulesByApp(appID)
	if err != nil {
		return false, err
	}
	schedules, _, err = s.projectScheduleRetirements(appID, manifest, schedules)
	if err != nil {
		return false, err
	}
	byName := make(map[string]*db.Schedule, len(schedules))
	for _, schedule := range schedules {
		byName[schedule.Name] = schedule
	}
	if manifest != nil {
		for _, spec := range manifest.Schedules {
			candidate, err := projectedManifestSchedule(appID, byName[spec.Name], spec)
			if err != nil {
				return false, err
			}
			byName[spec.Name] = candidate
		}
	}
	for _, schedule := range byName {
		if schedule.Enabled && schedule.DeployTrigger != schedulespec.DeployTriggerNever {
			return true, nil
		}
	}
	return false, nil
}

// projectManifestSettings overlays the [app] settings a deploy would persist
// onto app, mirroring applyManifestAppSettings without writing anything. Only
// the columns the server-policy validators read are projected.
func projectManifestSettings(app *db.App, m deploy.AppSettings) {
	if m.Availability != nil {
		app.Availability = *m.Availability
	}
	if m.Replicas != nil {
		app.Replicas = *m.Replicas
	}
	if m.MemoryLimitMB != nil {
		app.MemoryLimitMB = m.MemoryLimitMB
	}
	if m.CPUQuotaPercent != nil {
		app.CPUQuotaPercent = m.CPUQuotaPercent
	}
	if m.UsageIdentityMode != nil {
		app.UsageIdentityMode = m.UsageIdentityMode
	}
	if m.Worker != nil {
		if m.Worker.Isolation != nil {
			app.WorkerIsolation = *m.Worker.Isolation
		}
		if m.Worker.GroupedSize != nil {
			app.WorkerGroupedSize = *m.Worker.GroupedSize
		}
		if m.Worker.MaxWorkers != nil {
			app.WorkerMaxWorkers = *m.Worker.MaxWorkers
		}
		if m.Worker.WarmSpares != nil {
			app.WorkerWarmSpares = *m.Worker.WarmSpares
		}
		if m.Worker.MaxSessionLifetimeSecs != nil {
			app.WorkerMaxSessionLifetimeSecs = *m.Worker.MaxSessionLifetimeSecs
		}
	}
}
