package api

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rvben/shinyhub/internal/activation"
	"github.com/rvben/shinyhub/internal/appmetaspec"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/availability"
	"github.com/rvben/shinyhub/internal/bundle"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/deployevent"
	"github.com/rvben/shinyhub/internal/deployfail"
	"github.com/rvben/shinyhub/internal/entitlementpolicy"
	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/safego"
	slugpkg "github.com/rvben/shinyhub/internal/slug"
	"github.com/rvben/shinyhub/internal/storage"
)

// maxStoredReplicas mirrors the CHECK on the autoscale_min_replicas /
// autoscale_max_replicas columns (migration 023). The handler validates against
// it so an out-of-range bound is rejected with a 400 rather than failing the DB
// constraint mid-PATCH after sibling fields were already committed.
const maxStoredReplicas = 1000

// failDeployment ends a pending deployment as failed with reason. The caller
// is already answering the request, so a failed write cannot change the reply.
// It is logged and retried in the background: a row left pending holds off
// elastic workers and schedule admission and can refuse the next deploy as
// "another deployment is pending".
func (s *Server) failDeployment(id int64, reason string) {
	if err := s.store.FailDeploymentWithReason(id, reason); err != nil {
		s.recordDeploymentFailureLater(id, reason, err)
	}
}

func (s *Server) recordDeploymentFailureLater(id int64, reason string, err error) {
	slog.Error("record deployment failure; the deployment stays pending until a retry lands",
		"deployment_id", id, "reason", reason, "err", err)
	if s.generationCtx == nil {
		return
	}
	// A pending row holds off elastic workers, schedule admission and the
	// next deploy. Only startup recovery would clear it otherwise, so keep
	// retrying until the database accepts the write or the server stops. The
	// write only touches a row still pending, so a late success never
	// overrides an outcome another path recorded.
	s.generationWG.Add(1)
	safego.Go("deployment failure retry", func() {
		defer s.generationWG.Done()
		s.retryFailDeployment(s.generationCtx, id, reason)
	})
}

// failDeploymentRetryCap bounds the wait between attempts to record a
// deployment failure.
const failDeploymentRetryCap = time.Minute

func (s *Server) retryFailDeployment(ctx context.Context, id int64, reason string) {
	wait := s.failDeploymentRetryBase
	if wait <= 0 {
		wait = time.Second
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for attempt := 2; ; attempt++ {
		select {
		case <-ctx.Done():
			slog.Error("record deployment failure: gave up at shutdown; startup recovery fails the deployment",
				"deployment_id", id, "attempts", attempt-1)
			return
		case <-timer.C:
		}
		if err := s.store.FailDeploymentWithReasonContext(ctx, id, reason); err != nil {
			slog.Warn("record deployment failure: retry failed", "deployment_id", id, "attempt", attempt, "err", err)
		} else {
			slog.Info("record deployment failure: retry landed", "deployment_id", id, "attempts", attempt)
			return
		}
		wait = min(wait*2, failDeploymentRetryCap)
		timer.Reset(wait)
	}
}

// deferStopFirst refuses a deploy that would have to stop the working version
// first, records the refusal on the deployment, and tells the caller what
// permits it. inUse names the sessions that are the only thing in the way; it
// is empty when the refusal does not depend on who is connected, and then
// waiting for the app to fall idle is not offered as a remedy.
func (s *Server) deferStopFirst(w http.ResponseWriter, deploymentID int64, reason, inUse string) {
	consent := "retry the CLI command with --allow-downtime (or send X-ShinyHub-Allow-Downtime: 1 via the API) to permit a stop-first deployment"
	if inUse != "" {
		reason += "; the app is in use (" + inUse + ")"
		consent = "retry when it is not in use, or " + consent
	}
	s.failDeployment(deploymentID, "no-downtime deployment deferred: "+reason)
	w.Header().Set("X-ShinyHub-Conflict", "generation-handoff-deferred")
	writeError(w, http.StatusConflict, "working version preserved: "+reason+"; "+consent)
}

// markGenerationRetiring labels a 409 as a wait on an earlier version of the
// app. The deferral marker keeps clients from reading it as a revision race;
// the remedy header says that retrying later, not consent to downtime, is what
// clears it.
func markGenerationRetiring(w http.ResponseWriter) {
	w.Header().Set("X-ShinyHub-Conflict", "generation-handoff-deferred")
	w.Header().Set("X-ShinyHub-Conflict-Remedy", "wait")
}

// idleStopFirstQuiet is how long an app must have gone without a request
// before a stop-first deploy treats it as unused. It covers a visitor who has
// loaded the page and has not opened a WebSocket yet.
const idleStopFirstQuiet = 5 * time.Second

// listVisibleApps applies the same role and scope filtering to every app catalog.
func (s *Server) listVisibleApps(u *auth.ContextUser, limit, offset int) (apps []*db.App, total int, err error) {
	// A service credential's scope grants access. For ordinary users the
	// same scope only narrows the apps visible through ownership or grants.
	scoped := u.HasAppScopeRestriction()
	all := u.IsServiceAccount() || isPrivilegedAppOperator(u)
	paged := limit > 0 || offset > 0
	switch {
	case scoped && all:
		apps, err = s.store.ListAppsInSlugs(u.AppScope, limit, offset)
		if err == nil && paged {
			total, err = s.store.CountAppsInSlugs(u.AppScope)
		}
	case scoped:
		apps, err = s.store.ListAppsVisibleToUserInSlugs(u.ID, u.AppScope, limit, offset)
		if err == nil && paged {
			total, err = s.store.CountAppsVisibleToUserInSlugs(u.ID, u.AppScope)
		}
	case all:
		apps, err = s.store.ListApps(limit, offset)
		if err == nil && paged {
			total, err = s.store.CountApps()
		}
	default:
		apps, err = s.store.ListAppsVisibleToUser(u.ID, limit, offset)
		if err == nil && paged {
			total, err = s.store.CountAppsVisibleToUser(u.ID)
		}
	}
	if !paged {
		total = len(apps)
	}
	return apps, total, err
}

func (s *Server) handleListApps(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	limit, offset := parsePagination(r)

	// Only load replica state and decorate apps on the requested page: the
	// page itself, and its total, come from SQL (LIMIT/OFFSET/COUNT) rather
	// than fetching every app and slicing in Go, since that cost scales with
	// the fleet size regardless of how small a page was asked for.
	var (
		apps  []*db.App
		total int
		err   error
	)
	if values, present := r.URL.Query()["availability"]; present {
		if len(values) != 1 || !availability.ValidIntent(values[0]) {
			writeError(w, http.StatusBadRequest, "availability filter must be inherit, off or public")
			return
		}
		if !isPrivilegedAppOperator(u) || u.HasAppScopeRestriction() {
			writeError(w, http.StatusForbidden, "availability filter requires an unscoped operator")
			return
		}
		apps, total, err = s.store.ListAppsWithAvailability(values[0], limit, offset)
	} else {
		apps, total, err = s.listVisibleApps(u, limit, offset)
	}
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if len(apps) == 0 {
		writeListPage(w, apps, total, limit, offset, nil)
		return
	}
	managedSlugs := map[string]struct{}{}
	if !u.IsServiceAccount() && !isPrivilegedAppOperator(u) {
		managedSlugs, err = s.store.ManagedAppSlugsForUser(u.ID)
		if err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
	}
	// One project lookup for the whole page: decorate() is a map read, so the
	// per-app cost stays constant however many apps the page carries.
	appIDs := make([]int64, len(apps))
	for i, a := range apps {
		appIDs[i] = a.ID
	}
	replicasByApp, err := s.store.ListReplicasForApps(appIDs)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	repairByApp, err := s.store.DeploymentRepairRequiredForApps(appIDs)
	if err != nil {
		writeInternal(w, r, "failed to load deployment repair state", err)
		return
	}
	policyByApp, err := s.store.ManagedEntitlementPolicyForApps(appIDs)
	if err != nil {
		writeInternal(w, r, "failed to load entitlement policy ownership", err)
		return
	}
	producerByApp, err := s.store.ProducerCompatibilityForApps(appIDs)
	if err != nil {
		writeInternal(w, r, "failed to load producer compatibility state", err)
		return
	}
	isolation := s.displayWorkerModes(apps)
	disp := s.loadProjectDisplay()
	for _, a := range apps {
		producer := producerByApp[a.ID]
		a.ProducerRepairSchedules = producer.RepairProducers
		a.ProducerRepairAvoidableSchedules = producer.AvoidableRepairProducers
		a.RunningDataProducers = producer.RunningProducers
		a.ProducerRepairRequired = len(producer.RepairProducers) > 0
		a.CompatibilityQuarantined = repairByApp[a.ID] || a.ProducerRepairRequired || len(producer.RunningProducers) > 0
		repair := repairByApp[a.ID]
		a.DeploymentRepairRequired = &repair
		s.decorateAppWithIsolation(a, isolation[a.ID])
		if u.IsServiceAccount() {
			a.CanManage = canManageApp(u, a)
		} else if isPrivilegedAppOperator(u) {
			a.CanManage = true
		} else {
			_, a.CanManage = managedSlugs[a.Slug]
		}
		a.ManagedEntitlementPolicy = a.CanManage && policyByApp[a.ID]
		s.decorateAvailability(a)
		a.ResizeRetrySeq = s.resizeRetrySeq(a, replicasByApp[a.ID], isolation[a.ID])
		replicas := s.liveReplicaView(a.Slug, replicasByApp[a.ID])
		pool := s.elasticObservation(a.Slug)
		// A server built without a process manager (unit tests and API-only
		// embeddings) has no live authority. Preserve the stored status when there
		// are no durable replica facts to contradict it.
		if s.manager != nil || len(replicas) > 0 || pool.Known {
			s.decorateAppObservation(a, replicas, pool)
		}
		a.ProjectName, a.ProjectIconEmoji = disp.decorate(a.ProjectSlug)
	}
	writeListPage(w, apps, total, limit, offset, nil)
}

// replicaStatusReconciling is a presentation-only replica status, never stored.
// It names the startup window in which a process that survived a server restart
// has not been re-adopted yet, so the control plane knows what was recorded but
// has not confirmed it. It exists because the two statuses that would otherwise
// be reported are both assertions the server cannot yet make: "running" claims a
// process was found alive, and "stopped" claims it was found dead.
const replicaStatusReconciling = "reconciling"

// liveReplicaView returns a detached replica slice with the single-node process
// manager overlaid on durable rows. In native/SQLite mode the manager is the
// authority for whether a process exists: a DB row that still says running but
// has no manager entry is reported stopped, not counted as live. Clustered mode
// keeps the shared DB as authority because another server can own the process.
// The one exception is the startup re-adoption window, where the manager is
// empty because it has not looked yet; see replicaStatusReconciling.
func (s *Server) liveReplicaView(slug string, stored []*db.Replica) []*db.Replica {
	byIndex := make(map[int]*db.Replica, len(stored))
	for _, rep := range stored {
		if rep == nil {
			continue
		}
		copy := *rep
		byIndex[copy.Index] = &copy
	}

	if s.manager != nil && !s.clustered {
		live := s.manager.AllForSlug(slug)
		// While startup re-adoption is outstanding the Manager is empty for a
		// reason that has nothing to do with the app: nothing has looked yet. The
		// override below reads that emptiness as proof of death, so during the
		// window it would report every process that survived the restart as
		// stopped and erase the PID that identifies it - a healthy, serving app
		// shown as down, which is the one reading an operator acts on.
		reconciling := s.manager.RecoveryPending()
		for _, rep := range byIndex {
			if rep.Status == db.ReplicaStatusRunning && (rep.Index >= len(live) || live[rep.Index] == nil) {
				if reconciling {
					// Not "stopped" and not "running": unexamined. The recorded PID
					// stays so the row still names the process recovery is about to
					// adjudicate.
					rep.Status = replicaStatusReconciling
					continue
				}
				rep.Status = string(process.StatusStopped)
				rep.PID, rep.Port = nil, nil
			}
		}
		for index, info := range live {
			if info == nil {
				continue
			}
			rep := byIndex[index]
			if rep == nil {
				rep = &db.Replica{Index: index, DesiredState: "running"}
				byIndex[index] = rep
			}
			rep.Status = string(info.Status)
			rep.Provider, rep.Tier = info.Provider, info.Tier
			// Runtime identity must come from one observation. During a roll the
			// live process can be ready before its durable row is checkpointed.
			rep.EndpointURL, rep.WorkerID = info.EndpointURL, info.WorkerID
			if info.PID != 0 {
				pid := info.PID
				rep.PID = &pid
			}
			if info.Port != 0 {
				port := info.Port
				rep.Port = &port
			}
			if verdict, ok := s.manager.LastExit(slug, index); ok {
				rep.ExitCode = verdict.ExitCode
				rep.Signal = verdict.Signal
				rep.ExitSignal = verdict.Signal
				rep.ExitReason = verdict.Reason
				rep.ExitObservedAt = &verdict.At
				rep.ExitOOMKilled = verdict.OOMKilled
				rep.ExitRunID = verdict.RunID
				if verdict.RestartCount > rep.RestartCount {
					rep.RestartCount = verdict.RestartCount
				}
				rep.CrashCount = rep.RestartCount
				rep.LastExit = &db.ReplicaExit{
					Replica: index, ObservedAt: &verdict.At, RunID: verdict.RunID, ExitCode: verdict.ExitCode,
					Signal: verdict.Signal, Reason: verdict.Reason,
					OOMKilled: verdict.OOMKilled, CrashCount: rep.RestartCount,
				}
				if rep.Status == string(process.StatusCrashed) && verdict.Reason != "" {
					rep.Reason = verdict.Reason
				}
			}
		}
	}

	out := make([]*db.Replica, 0, len(byIndex))
	for _, rep := range byIndex {
		if rep.Status == db.ReplicaStatusLost {
			rep.Reason = s.lostReplicaReason(rep.Tier)
			clearReplicaCurrentExit(rep, false)
		} else if rep.Status != string(process.StatusCrashed) {
			// These flat fields describe the current process. Historical exit facts
			// live under last_exit, so a healthy process cannot simultaneously
			// advertise the fatal reason of its predecessor.
			clearReplicaCurrentExit(rep, true)
		}
		out = append(out, rep)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out
}

func clearReplicaCurrentExit(rep *db.Replica, clearReason bool) {
	if clearReason {
		rep.Reason = ""
	}
	rep.ExitCode = nil
	rep.Signal = ""
	rep.ExitSignal = ""
	rep.ExitReason = ""
	rep.RestartCount = 0
	rep.CrashCount = 0
	rep.ExitObservedAt = nil
	rep.ExitOOMKilled = false
	rep.ExitRunID = ""
}

// elasticObservation reads the proxy's live worker view for slug into the
// shape decorateAppObservation consumes. Known stays false when the app is not
// a registered elastic pool.
func (s *Server) elasticObservation(slug string) elasticPool {
	if s.proxy == nil {
		return elasticPool{}
	}
	snap, ok := s.proxy.ElasticWorkersSnapshot(slug)
	if !ok || (snap.Mode != "grouped" && snap.Mode != "per_session") {
		return elasticPool{}
	}
	pool := elasticPool{Known: true}
	for _, worker := range snap.Workers {
		pool.observe(worker.Status)
	}
	return pool
}

type createAppRequest struct {
	Availability string `json:"availability"`
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	ProjectSlug  string `json:"project_slug"`
	// Access sets the initial visibility. When empty the server applies
	// defaults.app_visibility from config (which defaults to "private").
	// Allowed values: "private", "shared", "public".
	Access string `json:"access"`
	// Development fields are sent only by `deploy --watch --create` and
	// `deploy --watch --ephemeral`. Ordinary app creation remains unchanged.
	DevelopmentSessionID string     `json:"development_session_id"`
	DevelopmentTarget    string     `json:"development_target"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
}

func (s *Server) handleCreateApp(w http.ResponseWriter, r *http.Request) {
	var req createAppRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Slug == "" || req.Name == "" {
		writeError(w, http.StatusBadRequest, "slug and name are required")
		return
	}
	if !slugpkg.Valid(req.Slug) {
		writeError(w, http.StatusBadRequest, "slug must be "+slugpkg.HumanRule)
		return
	}
	name, verr := appmetaspec.NormalizeName(req.Name)
	if verr != nil {
		writeError(w, http.StatusBadRequest, verr.Error())
		return
	}
	req.Name = name

	// project_slug is optional: "" means the app belongs to no project. A
	// non-empty value must be a legal slug, because it becomes a projects row
	// and appears in URLs and manifests.
	req.ProjectSlug = strings.TrimSpace(req.ProjectSlug)
	if req.ProjectSlug != "" && !slugpkg.Valid(req.ProjectSlug) {
		writeError(w, http.StatusBadRequest, "project_slug must be "+slugpkg.HumanRule)
		return
	}

	if req.Availability == "" {
		req.Availability = "inherit"
		if req.DevelopmentSessionID != "" || req.DevelopmentTarget != "" || req.ExpiresAt != nil {
			req.Availability = "off"
		}
	}
	if req.Availability != "inherit" && req.Availability != "off" && req.Availability != "public" {
		writeError(w, http.StatusBadRequest, "availability must be inherit, off or public")
		return
	}
	if req.Availability == "public" && s.cfg.Server.AppAvailabilityOptIn != "allow" {
		writeError(w, http.StatusBadRequest, "app availability opt-in is denied by server policy")
		return
	}
	// Resolve effective access: explicit request body > config default > "private".
	access := req.Access
	if access == "" {
		access = s.cfg.Defaults.AppVisibility
	}
	if access == "" {
		access = "private"
	}
	if !db.IsValidAppVisibility(access) {
		writeError(w, http.StatusBadRequest, "access must be one of "+strings.Join(db.ValidAppVisibilities, ", "))
		return
	}
	var development *developmentRequest
	if req.DevelopmentSessionID != "" || req.DevelopmentTarget != "" || req.ExpiresAt != nil {
		dev := developmentRequest{ID: strings.TrimSpace(req.DevelopmentSessionID), Target: strings.ToLower(strings.TrimSpace(req.DevelopmentTarget))}
		if !developmentSessionIDRE.MatchString(dev.ID) || (dev.Target != db.DevelopmentTargetCreated && dev.Target != db.DevelopmentTargetEphemeral) {
			writeError(w, http.StatusBadRequest, "development app creation requires a valid session ID and target created or ephemeral")
			return
		}
		if dev.Target == db.DevelopmentTargetEphemeral {
			if access != "private" {
				writeError(w, http.StatusBadRequest, "ephemeral development apps must be private")
				return
			}
			if req.ExpiresAt == nil {
				writeError(w, http.StatusBadRequest, "ephemeral development apps require expires_at")
				return
			}
			ttl := time.Until(*req.ExpiresAt)
			// expires_at is calculated on the CLI. A small tolerance makes the
			// documented boundary values usable despite request latency and modest
			// clock skew between a workstation and its remote host.
			if ttl < minEphemeralTTL-ephemeralTTLClockSkew || ttl > maxEphemeralTTL+ephemeralTTLClockSkew {
				writeError(w, http.StatusBadRequest, "ephemeral expiry must be between 15m and 7d from now")
				return
			}
		} else if req.ExpiresAt != nil {
			writeError(w, http.StatusBadRequest, "expires_at is only valid for ephemeral development apps")
			return
		}
		development = &dev
	}

	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !canCreateApps(u) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if !u.AppInScope(req.Slug) {
		writeError(w, http.StatusForbidden, "this credential is restricted to specific apps; "+req.Slug+" is not one of them")
		return
	}

	if err := storage.RequireFreeSlug(s.cfg, req.Slug); err != nil {
		if errors.Is(err, storage.ErrSlugInUse) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}

	appParams := db.CreateAppParams{
		Availability: req.Availability,
		Slug:         req.Slug,
		Name:         req.Name,
		ProjectSlug:  req.ProjectSlug,
		OwnerID:      u.ID,
		Access:       access,
	}
	var projectCreated bool
	var createdAppID int64
	var err error
	if development != nil {
		projectCreated, err = s.store.CreateDevelopmentApp(db.CreateDevelopmentAppParams{
			App:             appParams,
			Session:         developmentSessionParams(r, 0, *development, req.ExpiresAt),
			DefaultReplicas: s.cfg.Runtime.DefaultReplicas,
		})
	} else {
		createdAppID, projectCreated, err = s.store.CreateAppWithID(appParams)
	}
	if err != nil {
		if errors.Is(err, db.ErrSlugTaken) {
			writeError(w, http.StatusConflict, "slug already taken")
			return
		}
		if errors.Is(err, db.ErrDevelopmentSessionConflict) {
			writeError(w, http.StatusConflict, "development session is no longer available; start a new session")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	if projectCreated {
		s.audit(r, db.AuditProjectCreate, "project", req.ProjectSlug, `{"implicit":true}`)
	}
	// Only now, with the slug's row committed, does the slug provably belong
	// to this new app, so a cache still on disk is an earlier app's leftover.
	if err := storage.DiscardLeftoverCache(s.cfg, req.Slug); err != nil {
		reqLog(r).Warn("discard leftover result cache", "slug", req.Slug, "err", err)
	}

	// Apply the operator-configured default replica count when it exceeds the
	// SQL DEFAULT of 1. Zero and one are left alone (zero is invalid; one
	// matches the default).
	if development == nil && s.cfg.Runtime.DefaultReplicas > 1 {
		created, err := s.store.GetAppBySlug(req.Slug)
		if err == nil && created.ID == createdAppID {
			if err := s.store.UpdateAppReplicas(created.ID, s.cfg.Runtime.DefaultReplicas); err != nil {
				reqLog(r).Error("set default replicas on create", "slug", req.Slug, "err", err)
			}
		}
	}

	app, err := s.store.GetAppBySlug(req.Slug)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if createdAppID != 0 && app.ID != createdAppID {
		writeError(w, http.StatusConflict, "app was replaced during creation")
		return
	}
	s.logAuditEvent(r, db.AuditEventParams{
		UserID:       &u.ID,
		Action:       "create_app",
		ResourceType: "app",
		ResourceID:   req.Slug,
		Detail: db.AuditDetail(map[string]any{
			"availability": app.Availability,
			"name":         app.Name,
			"access":       app.Access,
			"owner_id":     app.OwnerID,
			"replicas":     app.Replicas,
		}),
		IPAddress: s.ClientIP(r),
		RunID:     s.knownFleetRunID(r),
	})
	s.decorateAppForCaller(u, app)
	w.Header().Set(hdrResourceRevision, appResourceRevision(app))
	writeJSON(w, http.StatusCreated, app)
}

func (s *Server) handleGetApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, u, ok := s.requireViewApp(w, r, slug)
	if !ok {
		return
	}
	// Capture the durable revision before presentation decorators overlay live
	// process observations onto the response model.
	resourceRevision := appResourceRevision(app)
	// Same derived fields the list payload carries, so the detail header agrees
	// with the card.
	servingMode, _ := s.servingIsolation(app)
	s.decorateAppWithIsolation(app, servingMode)
	app.ProjectName, app.ProjectIconEmoji = s.loadProjectDisplay().decorate(app.ProjectSlug)

	replicas, err := s.store.ListReplicas(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if replicas == nil {
		replicas = []*db.Replica{}
	}

	app.ResizeRetrySeq = s.resizeRetrySeq(app, replicas, servingMode)
	replicas = s.liveReplicaView(slug, replicas)

	// Derive a presentation-only reason for replicas lost to a dead worker.
	for i, rep := range replicas {
		if rep.Status == db.ReplicaStatusLost {
			replicas[i].Reason = s.lostReplicaReason(rep.Tier)
		} else if rep.Status == "crashed" && rep.Reason == "" {
			replicas[i].Reason = "replica process exited unexpectedly"
			replicas[i].ExitReason = replicas[i].Reason
		}
	}
	s.decorateAppObservation(app, replicas, s.elasticObservation(slug))

	// effective_max_sessions_per_replica resolves the app's own cap against the
	// runtime default (0 = inherit). Clients use it to render an honest
	// admission ceiling (replicas x effective cap) instead of a bare "0".
	effectiveCap := deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica)
	// effective_autoscale_target resolves the app's own target against the
	// runtime default (0 = inherit), so clients render the figure the controller
	// will actually use without re-deriving the fallback.
	effectiveTarget := app.AutoscaleTarget
	if effectiveTarget <= 0 {
		effectiveTarget = s.cfg.Runtime.Autoscale.DefaultTarget
	}
	// can_manage tells the UI whether this caller may manage the app, including
	// via a per-app member or group manager role (the client cannot derive this
	// from global role + ownership alone). A lookup error degrades to false; the
	// management endpoints enforce authorization regardless.
	canManage := s.effectiveCanManageApp(u, app)
	app.CanManage = canManage
	s.decorateAvailability(app)
	latestActivations, err := s.store.LatestScheduleActivationsByApp(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if latestActivations == nil {
		latestActivations = []*db.ScheduleActivation{}
	}
	activationSources := make(map[int64]*db.ScheduleActivation)
	for _, activation := range latestActivations {
		activationSources[activation.ID] = activation
	}
	for _, replica := range replicas {
		if replica.ActivationID == nil {
			continue
		}
		activation := activationSources[*replica.ActivationID]
		if activation == nil {
			activation, err = s.store.GetScheduleActivation(*replica.ActivationID)
			if err != nil && !errors.Is(err, db.ErrNotFound) {
				writeInternal(w, r, "failed to load replica data provenance", err)
				return
			}
		}
		if activation == nil {
			continue
		}
		replica.DataProducerDeploymentID = activation.SourceDeploymentID
		replica.DataProducerAppVersion = activation.SourceAppVersion
		replica.DataProducerContentDigest = activation.SourceContentDigest
		replica.DataProducerFingerprint = activation.SourceProducerFingerprint
	}
	scheduleFreshness, err := s.store.ScheduleFreshnessByApp(app.ID)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	scheduleConvergenceSatisfied := true
	producerRepairRequired := false
	deployScheduleState := make([]map[string]any, 0)
	for _, fr := range scheduleFreshness {
		if fr.ProducerRepairRequired {
			producerRepairRequired = true
			scheduleConvergenceSatisfied = false
		}
		if (!fr.Enabled || fr.DeployTrigger == "never") && !fr.ProducerRepairRequired {
			continue
		}
		if !fr.DeployTriggerSatisfied {
			scheduleConvergenceSatisfied = false
		}
		deployScheduleState = append(deployScheduleState, map[string]any{
			"schedule_id":              fr.ScheduleID,
			"name":                     fr.Name,
			"deploy_trigger":           fr.DeployTrigger,
			"satisfied":                fr.DeployTriggerSatisfied,
			"producer_repair_required": fr.ProducerRepairRequired,
			"current_deployment_id":    fr.CurrentDeploymentID,
			"current_app_version":      fr.CurrentAppVersion,
			"current_content_digest":   fr.CurrentContentDigest,
			"producer_deployment_id":   fr.ProducerDeploymentID,
			"producer_app_version":     fr.ProducerAppVersion,
			"producer_content_digest":  fr.ProducerContentDigest,
			"producer_fingerprint":     fr.ProducerFingerprint,
			"producer_published_at":    fr.ProducerPublishedAt,
			"obligation_id":            fr.ConvergenceObligationID,
			"convergence_status":       fr.ConvergenceStatus,
			"convergence_run_id":       fr.ConvergenceRunID,
			"convergence_error":        fr.ConvergenceError,
		})
	}
	compatibility, compatibilityErr := s.store.AppCompatibilityState(app.ID)
	if compatibilityErr != nil {
		writeInternal(w, r, "failed to load app compatibility state", compatibilityErr)
		return
	}
	compatibilityQuarantined := compatibility.Quarantined()
	deploymentRepairBlocker := compatibility.DeploymentRepair
	deploymentRepairRequired := deploymentRepairBlocker != nil
	app.DeploymentRepairRequired = &deploymentRepairRequired
	producer := compatibility.AppProducerCompatibility
	producerRepairRequired = len(producer.RepairProducers) > 0
	if producerRepairRequired {
		scheduleConvergenceSatisfied = false
	}
	dataRefreshFailed, err := s.store.FailedDataRefreshSchedules(app.ID)
	if err != nil {
		writeInternal(w, r, "failed to load data refresh state", err)
		return
	}
	app.CompatibilityQuarantined = compatibilityQuarantined
	app.ProducerRepairRequired = producerRepairRequired
	app.ProducerRepairSchedules = producer.RepairProducers
	app.ProducerRepairAvoidableSchedules = producer.AvoidableRepairProducers
	app.RunningDataProducers = producer.RunningProducers

	defaultMemory, defaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	defaultTimezone := "UTC"
	if s.cfg.Scheduler.Location != nil {
		defaultTimezone = s.cfg.Scheduler.Location.String()
	}
	// Return defaults separately from effective values: an explicit override
	// must not be presented as the value that choosing inheritance would use.
	configurationDefaults := map[string]any{
		"hibernate_timeout_minutes": s.cfg.Lifecycle.HibernateTimeout.Minutes(),
		"max_sessions_per_replica":  s.cfg.Runtime.DefaultMaxSessionsPerReplica,
		"autoscale_target":          s.cfg.Runtime.Autoscale.DefaultTarget,
		"worker_isolation":          deploy.ResolveWorkerIsolation("", s.cfg.Runtime.DefaultWorkerIsolation),
		"memory_limit_mb":           defaultMemory,
		"cpu_quota_percent":         defaultCPU,
		"schedule_timezone":         defaultTimezone,
	}
	envelope := map[string]any{
		"configuration_defaults":              configurationDefaults,
		"configuration_sources":               s.configurationSources(app),
		"configuration_host_cpu_cores":        s.configurationHostCPUCores(app),
		"configuration_capacity_scope":        "per_host",
		"app":                                 app,
		"resource_revision":                   resourceRevision,
		"replicas_status":                     replicas,
		"effective_max_sessions_per_replica":  effectiveCap,
		"effective_autoscale_target":          effectiveTarget,
		"effective_autoscale_max_replicas":    s.effectiveAutoscaleMaxReplicas(app, servingMode),
		"effective_hibernate_timeout_minutes": app.EffectiveHibernateTimeoutMinutes,
		"redeploy_in_flight":                  s.isRedeployInFlight(slug),
		"can_manage":                          canManage,
		"latest_schedule_activations":         latestActivations,
		"schedule_convergence_satisfied":      scheduleConvergenceSatisfied,
		"compatibility_quarantined":           compatibilityQuarantined,
		"deployment_repair":                   deploymentRepairBlocker,
		"producer_repair_required":            producerRepairRequired,
		"producer_repair_schedules":           producer.RepairProducers,
		"producer_repair_avoidable_schedules": producer.AvoidableRepairProducers,
		"running_data_producers":              producer.RunningProducers,
		"data_refresh_failed_schedules":       dataRefreshFailed,
		"deploy_trigger_schedules":            deployScheduleState,
		// Schedule capabilities are computed server-side because app-manager
		// membership can come from direct or group grants the browser cannot
		// reconstruct. Run metadata is safe for readers; command logs can contain
		// secret-derived output and remain manager-only.
		"schedule_capabilities": map[string]bool{
			"can_read":      true,
			"can_manage":    canManage,
			"can_read_logs": canManage,
			"can_cancel":    canManage,
		},
		"usage_policy": map[string]any{
			"hub_identity_mode":        s.cfg.Usage.IdentityMode,
			"collection_enabled":       s.cfg.Usage.Enabled,
			"raw_retention_days":       s.cfg.Usage.RawRetentionDays,
			"aggregate_retention_days": s.cfg.Usage.AggregateRetentionDays,
		},
	}
	if update := s.blockedUpdateStatus(slug); update != nil {
		envelope["update_status"] = update
	}
	if fleetState, err := s.appFleetState(app); err == nil && fleetState != nil {
		envelope["fleet_state"] = fleetState
	} else if err != nil {
		reqLog(r).Error("load app fleet state failed", "slug", slug, "err", err)
	}
	if p, err := s.store.CurrentDeploymentProvenance(app.ID); err == nil && p != nil {
		envelope["deployment_provenance"] = p
	}
	// render_pacing is the same advisory block PATCH returns, computed from the
	// app's stored render_seconds. It is here so a client can show the cap
	// suggestion on load rather than only as a side effect of saving: the
	// dashboard's pacing control needs to tell an operator what the current
	// setting implies before they change anything, and a suggestion that only
	// appears after a write is a suggestion nobody sees until it is too late.
	// Omitted when pacing is off, which is the same signal buildRenderPacingBlock
	// gives PATCH.
	if block := s.buildRenderPacingBlock(app.RenderSeconds, effectiveCap); block != nil {
		envelope["render_pacing"] = block
	}
	// rejects_by_reason is a rolling 10-minute rollup of platform rejections for
	// this app, keyed by reason. Omitted entirely when no proxy is wired or when
	// the app has had no rejections in the window.
	if s.proxy != nil {
		if counts := s.proxy.RejectsByReason(slug, 10*time.Minute); len(counts) > 0 {
			byReason := make(map[string]uint64, len(counts))
			for reason, n := range counts {
				byReason[string(reason)] = n
			}
			envelope["rejects_by_reason"] = map[string]any{
				"window_seconds": 600,
				"counts":         byReason,
			}
		}
	}
	// connectivity surfaces the app's realtime (WebSocket) health so the detail
	// page can warn when an app is serving pages but its WebSocket never connects
	// (typically a reverse proxy blocking the upgrade). Only meaningful while the
	// app is running; omitted otherwise so a stopped/hibernated app shows nothing.
	if s.proxy != nil && app.Status == "running" {
		everConnected, servingWithoutWS := s.proxy.ConnectivityHealth(slug)
		envelope["connectivity"] = map[string]any{
			"websocket_ok":       everConnected,
			"serving_without_ws": servingWithoutWS,
		}
	}
	if s.configurationUsesLocalHost(app) {
		envelope["configuration_capacity_scope"] = "local"
	}
	// worker_pool is the live per-worker capacity view for elastic
	// (grouped/per_session) apps: which workers exist, their routing status,
	// and how many sessions each holds - the figures an operator tunes
	// grouped_size and max_workers against. Present only while the proxy holds
	// an elastic pool for this app; multiplex apps have no per-worker view, and
	// an elastic pool with zero workers reports an empty (not absent) array.
	if s.proxy != nil {
		if snap, ok := s.proxy.ElasticWorkersSnapshot(slug); ok {
			envelope["worker_pool"] = s.buildWorkerPool(slug, snap)
		}
	}
	asEvent, asFound, asErr := s.store.LatestAutoscaleEvent(slug)
	if asErr != nil {
		slog.Warn("autoscale status query", "err", asErr)
	}
	asStatus := buildAutoscaleStatus(asEvent, asFound, s.cfg.Runtime.Autoscale.Cooldown)
	envelope["autoscale_status"] = asStatus
	envelope["global_autoscale_enabled"] = s.cfg.Runtime.Autoscale.Enabled
	// runtime_mode + resource_enforcement let the UI render per-app limits
	// honestly. Limits are enforced in BOTH native and docker mode (native applies
	// them as cgroup v2 memory.max / cpu.max), but native enforcement is best-effort
	// and requires the controllers to be delegated to the service. resource_enforcement
	// reports whether each controller is actually delegated, so the Resources controls
	// can warn when a limit would be silently ignored.
	envelope["runtime_mode"] = s.cfg.Runtime.Mode
	if s.manager != nil {
		// Aggregate across the app's actual placement tiers, not just the default
		// tier, so a tier-placed app reports enforcement honestly.
		memEnf, cpuEnf := s.manager.ResourceEnforcement(s.tiersForApp(app)...)
		envelope["resource_enforcement"] = map[string]bool{"memory": memEnf, "cpu": cpuEnf}
	}
	// release_number/released_at drive the header's "vN · date" display (the
	// human-friendly version). Omitted entirely until the app has a succeeded
	// deploy, so the UI hides the version chip rather than showing "v0".
	if rel, releasedAt, relVersion, ok := s.store.CurrentRelease(app.ID); ok {
		envelope["release_number"] = rel
		envelope["released_at"] = releasedAt
		// The live succeeded bundle's epoch id, for the "bundle …" hover. NOT
		// current_version, which is the newest row regardless of status.
		envelope["released_version"] = relVersion
	}
	w.Header().Set(hdrResourceRevision, resourceRevision)
	writeJSON(w, http.StatusOK, envelope)
}

func (s *Server) handlePatchApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	authorized, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}

	var raw map[string]json.RawMessage
	if len(body) > 0 {
		if err := json.Unmarshal(body, &raw); err != nil {
			writeError(w, http.StatusBadRequest, "bad request")
			return
		}
	}

	// Parse and validate all fields first so a bad request never causes a
	// partial write (e.g. hibernate_timeout persisted while name rejected).
	var (
		hibernateTimeout     *int
		setHibernateTimeout  bool
		newName              string
		setName              bool
		newDescription       string
		setDescription       bool
		newIconEmoji         string
		setIconEmoji         bool
		newProjectSlug       string
		setProjectSlug       bool
		memoryLimitMB        *int
		setMemoryLimitMB     bool
		cpuQuotaPercent      *int
		setCPUQuotaPercent   bool
		newReplicas          int
		setReplicas          bool
		newMaxSessions       int
		setMaxSessions       bool
		newRenderSeconds     float64
		setRenderSeconds     bool
		newAvailability      string
		setAvailability      bool
		newIdentityHeaders   *bool
		setIdentityHeaders   bool
		newUsageIdentityMode *string
		setUsageIdentityMode bool
		newMinWarmReplicas   int
		setMinWarmReplicas   bool
		newManagedBy         *string
		setManagedBy         bool
		placementKeyPresent  bool
		setPlacement         bool // a non-null placement object was provided
		clearPlacement       bool // an explicit null placement was provided
		placementJSON        string
		placementTotal       int
		newPlacementTiers    []string       // tiers (count>0) the new placement would run on
		newPlacementMap      map[string]int // the new placement object provided (nil when clearing or unset)
		setAutoscale         bool
		autoEnabled          bool
		autoMin              int
		autoMax              int
		autoTarget           float64

		newWorkerIsolation          string
		setWorkerIsolation          bool
		newWorkerGroupedSize        int
		setWorkerGroupedSize        bool
		newWorkerMaxWorkers         int
		setWorkerMaxWorkers         bool
		newWorkerWarmSpares         int
		setWorkerWarmSpares         bool
		newWorkerMaxSessionLifetime int
		setWorkerMaxSessionLifetime bool

		newEphemeralDataAck bool
		setEphemeralDataAck bool
	)

	if rawVal, present := raw["hibernate_timeout_minutes"]; present {
		var timeout *int
		if err := json.Unmarshal(rawVal, &timeout); err != nil {
			writeError(w, http.StatusBadRequest, "hibernate_timeout_minutes must be an integer or null")
			return
		}
		if timeout != nil && *timeout < 0 {
			writeError(w, http.StatusBadRequest, "hibernate_timeout_minutes must be >= 0")
			return
		}
		hibernateTimeout, setHibernateTimeout = timeout, true
	}

	if rawVal, present := raw["name"]; present {
		var name string
		if err := json.Unmarshal(rawVal, &name); err != nil {
			writeError(w, http.StatusBadRequest, "name must be a string")
			return
		}
		normalized, verr := appmetaspec.NormalizeName(name)
		if verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		newName, setName = normalized, true
	}

	if rawVal, present := raw["description"]; present {
		var desc string
		if err := json.Unmarshal(rawVal, &desc); err != nil {
			writeError(w, http.StatusBadRequest, "description must be a string")
			return
		}
		normalized, verr := appmetaspec.NormalizeDescription(desc)
		if verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		newDescription, setDescription = normalized, true
	}

	if rawVal, present := raw["icon_emoji"]; present {
		if err := json.Unmarshal(rawVal, &newIconEmoji); err != nil {
			writeError(w, http.StatusBadRequest, "icon_emoji must be a string")
			return
		}
		// "" means clear; only a non-empty value is validated as an emoji.
		if newIconEmoji != "" {
			if verr := deploy.ValidateIconEmoji(newIconEmoji); verr != nil {
				writeError(w, http.StatusBadRequest, verr.Error())
				return
			}
		}
		setIconEmoji = true
	}

	if rawVal, present := raw["project_slug"]; present {
		var projectSlug string
		if err := json.Unmarshal(rawVal, &projectSlug); err != nil {
			writeError(w, http.StatusBadRequest, "project_slug must be a string")
			return
		}
		newProjectSlug, setProjectSlug = strings.TrimSpace(projectSlug), true
		// Same rule as create: "" clears the project, anything else must be a
		// legal slug. Without this the PATCH path is a hole through which any
		// free text reaches the grouping key and the projects table.
		if newProjectSlug != "" && !slugpkg.Valid(newProjectSlug) {
			writeError(w, http.StatusBadRequest, "project_slug must be "+slugpkg.HumanRule)
			return
		}
	}

	if rawVal, present := raw["memory_limit_mb"]; present {
		var v *int
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "memory_limit_mb must be an integer or null")
			return
		}
		// Keep the historical >=0 floor (no breaking change; the stricter >=16
		// floor is manifest/UI-only) but bound the top so an absurd value cannot
		// overflow when a runtime multiplies MiB into bytes.
		if v != nil && (*v < 0 || *v > deploy.MaxMemoryLimitMB) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("memory_limit_mb must be between 0 and %d", deploy.MaxMemoryLimitMB))
			return
		}
		memoryLimitMB, setMemoryLimitMB = v, true
	}

	if rawVal, present := raw["cpu_quota_percent"]; present {
		var v *int
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "cpu_quota_percent must be an integer or null")
			return
		}
		if v != nil {
			if err := deploy.ValidateCPUQuotaPercent(*v); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		cpuQuotaPercent, setCPUQuotaPercent = v, true
	}

	if rawVal, present := raw["replicas"]; present {
		var n int
		if err := json.Unmarshal(rawVal, &n); err != nil {
			writeError(w, http.StatusBadRequest, "replicas must be an integer")
			return
		}
		if n < 1 {
			writeError(w, http.StatusBadRequest, "replicas must be >= 1")
			return
		}
		if s.cfg.Runtime.MaxReplicas > 0 && n > s.cfg.Runtime.MaxReplicas {
			writeError(w, http.StatusBadRequest,
				fmt.Sprintf("replicas must be between 1 and %d", s.cfg.Runtime.MaxReplicas))
			return
		}
		newReplicas, setReplicas = n, true
	}

	if rawVal, present := raw["max_sessions_per_replica"]; present {
		var n int
		if err := json.Unmarshal(rawVal, &n); err != nil {
			writeError(w, http.StatusBadRequest, "max_sessions_per_replica must be an integer")
			return
		}
		// 0 explicitly means "fall back to the runtime default"; upper bound
		// mirrors the DB CHECK constraint (migration 012).
		if n < 0 || n > 1000 {
			writeError(w, http.StatusBadRequest, "max_sessions_per_replica must be between 0 and 1000")
			return
		}
		newMaxSessions, setMaxSessions = n, true
	}

	if rawVal, present := raw["availability"]; present {
		if err := json.Unmarshal(rawVal, &newAvailability); err != nil || (newAvailability != "inherit" && newAvailability != "off" && newAvailability != "public") {
			writeError(w, http.StatusBadRequest, "availability must be inherit, off or public")
			return
		}
		setAvailability = true
	}
	if rawVal, present := raw["render_seconds"]; present {
		var v float64
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "render_seconds must be a number")
			return
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			writeError(w, http.StatusBadRequest, "render_seconds must be a finite number")
			return
		}
		if v < 0 || v > 600 {
			writeError(w, http.StatusBadRequest, "render_seconds must be between 0 and 600")
			return
		}
		newRenderSeconds, setRenderSeconds = v, true
	}

	if rawVal, present := raw["identity_headers"]; present {
		var v *bool
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "identity_headers must be a boolean or null")
			return
		}
		newIdentityHeaders, setIdentityHeaders = v, true
	}
	if rawVal, present := raw["usage_identity_mode"]; present {
		var v *string
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "usage_identity_mode must be a string or null")
			return
		}
		if v != nil {
			mode := config.UsageIdentityMode(*v)
			if *v != "disabled" && !mode.Valid() {
				writeError(w, http.StatusBadRequest, "usage_identity_mode must be disabled, unattributed, pseudonymous, identified, or null")
				return
			}
			if *v != "disabled" && config.UsageIdentityRank(mode) > config.UsageIdentityRank(s.cfg.Usage.IdentityMode) {
				writeError(w, http.StatusBadRequest, "usage_identity_mode cannot collect more identity than the hub policy")
				return
			}
		}
		newUsageIdentityMode, setUsageIdentityMode = v, true
	}

	if rawVal, present := raw["min_warm_replicas"]; present {
		var n int
		if err := json.Unmarshal(rawVal, &n); err != nil {
			writeError(w, http.StatusBadRequest, "min_warm_replicas must be an integer")
			return
		}
		if n < 0 || n > 1000 {
			writeError(w, http.StatusBadRequest, "min_warm_replicas must be between 0 and 1000")
			return
		}
		newMinWarmReplicas, setMinWarmReplicas = n, true
	}
	if rawVal, present := raw["ephemeral_data_ack"]; present {
		var b bool
		if err := json.Unmarshal(rawVal, &b); err != nil {
			writeError(w, http.StatusBadRequest, "ephemeral_data_ack must be a boolean")
			return
		}
		newEphemeralDataAck, setEphemeralDataAck = b, true
	}

	if rawVal, present := raw["managed_by"]; present {
		var v *string
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "managed_by must be a string or null")
			return
		}
		newManagedBy, setManagedBy = v, true
	}

	// Read the body before taking the lock so a slow upload cannot stall
	// deployments. Merge and validate against the locked row: a deployment
	// or another PATCH can change omitted settings during the upload.
	releaseSettings := s.acquireDeployLock(slug)
	defer releaseSettings()
	app, ok := s.rereadAuthorizedApp(w, r, slug, authorized.ID)
	if !ok {
		return
	}
	if checkAppPreconditions(w, r, app) {
		return
	}

	if rawVal, present := raw["autoscale"]; present {
		var patch struct {
			Enabled     *bool    `json:"enabled"`
			MinReplicas *int     `json:"min_replicas"`
			MaxReplicas *int     `json:"max_replicas"`
			Target      *float64 `json:"target"`
		}
		if err := json.Unmarshal(rawVal, &patch); err != nil {
			writeError(w, http.StatusBadRequest, "autoscale must be an object")
			return
		}
		// Merge over the current values so a caller can update fields one at a
		// time; the DB write replaces all four columns atomically.
		autoEnabled = app.AutoscaleEnabled
		autoMin = app.AutoscaleMinReplicas
		autoMax = app.AutoscaleMaxReplicas
		autoTarget = app.AutoscaleTarget
		if patch.Enabled != nil {
			autoEnabled = *patch.Enabled
		}
		if patch.MinReplicas != nil {
			autoMin = *patch.MinReplicas
		}
		if patch.MaxReplicas != nil {
			autoMax = *patch.MaxReplicas
		}
		if patch.Target != nil {
			autoTarget = *patch.Target
		}
		// target is validated regardless of enabled so a stored value is never
		// out of range; 0 means "inherit the runtime default".
		if autoTarget < 0 || autoTarget > 1 {
			writeError(w, http.StatusBadRequest, "autoscale.target must be in [0,1] (0 inherits the runtime default)")
			return
		}
		// Bounds are persisted even while disabled (so a re-enable restores the
		// operator's last choice), so they must satisfy the stored column range
		// regardless of the enabled flag. Without this a value outside [0,1000]
		// would pass the handler and only fail the DB CHECK, returning a 500 after
		// sibling fields in the same PATCH were already committed.
		if autoMin < 0 || autoMin > maxStoredReplicas {
			writeError(w, http.StatusBadRequest,
				fmt.Sprintf("autoscale.min_replicas must be between 0 and %d", maxStoredReplicas))
			return
		}
		if autoMax < 0 || autoMax > maxStoredReplicas {
			writeError(w, http.StatusBadRequest,
				fmt.Sprintf("autoscale.max_replicas must be between 0 and %d", maxStoredReplicas))
			return
		}
		if autoEnabled {
			if autoMin < 1 {
				writeError(w, http.StatusBadRequest, "autoscale.min_replicas must be >= 1 when enabled")
				return
			}
			if autoMax < autoMin {
				writeError(w, http.StatusBadRequest, "autoscale.max_replicas must be >= min_replicas")
				return
			}
			if s.cfg.Runtime.MaxReplicas > 0 && autoMax > s.cfg.Runtime.MaxReplicas {
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("autoscale.max_replicas must be <= %d", s.cfg.Runtime.MaxReplicas))
				return
			}
		}
		setAutoscale = true
	}

	if rawVal, present := raw["worker_isolation"]; present {
		var v string
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "worker_isolation must be a string")
			return
		}
		newWorkerIsolation, setWorkerIsolation = v, true
	}

	if rawVal, present := raw["worker_grouped_size"]; present {
		var n int
		if err := json.Unmarshal(rawVal, &n); err != nil {
			writeError(w, http.StatusBadRequest, "worker_grouped_size must be an integer")
			return
		}
		newWorkerGroupedSize, setWorkerGroupedSize = n, true
	}

	if rawVal, present := raw["worker_max_workers"]; present {
		var n int
		if err := json.Unmarshal(rawVal, &n); err != nil {
			writeError(w, http.StatusBadRequest, "worker_max_workers must be an integer")
			return
		}
		newWorkerMaxWorkers, setWorkerMaxWorkers = n, true
	}

	if rawVal, present := raw["worker_warm_spares"]; present {
		var n int
		if err := json.Unmarshal(rawVal, &n); err != nil {
			writeError(w, http.StatusBadRequest, "worker_warm_spares must be an integer")
			return
		}
		newWorkerWarmSpares, setWorkerWarmSpares = n, true
	}

	if rawVal, present := raw["worker_max_session_lifetime_secs"]; present {
		var n int
		if err := json.Unmarshal(rawVal, &n); err != nil {
			writeError(w, http.StatusBadRequest, "worker_max_session_lifetime_secs must be an integer")
			return
		}
		newWorkerMaxSessionLifetime, setWorkerMaxSessionLifetime = n, true
	}

	// Validate the fully-resolved worker settings when any worker field was set.
	// orString/orInt merge the incoming value (when set) with the app's current
	// value so the validator sees the complete dial even when only one field is
	// being changed. A memory-limit change re-runs the same math: on an elastic
	// app it moves the per-worker budget term (multiplex no-ops inside the
	// validator), so a raise that busts the host budget cannot slip in alone.
	// Advisories are collected here and attached only to the success response:
	// a header set before a later validation step would ride along on the
	// error reply that step writes.
	var warnings []string
	if setWorkerIsolation || setWorkerGroupedSize || setWorkerMaxWorkers || setWorkerWarmSpares || setWorkerMaxSessionLifetime || setMemoryLimitMB {
		ws := config.WorkerSettings{
			// Resolve through the fleet default exactly like the runtime does
			// (SetPoolMode below): an app with empty stored isolation inherits
			// an elastic fleet default and must be budget-checked as elastic.
			Isolation: config.WorkerIsolationMode(deploy.ResolveWorkerIsolation(
				orString(newWorkerIsolation, setWorkerIsolation, app.WorkerIsolation),
				s.cfg.Runtime.DefaultWorkerIsolation)),
			GroupedSize:        orInt(newWorkerGroupedSize, setWorkerGroupedSize, app.WorkerGroupedSize),
			MaxWorkers:         orInt(newWorkerMaxWorkers, setWorkerMaxWorkers, app.WorkerMaxWorkers),
			WarmSpares:         orInt(newWorkerWarmSpares, setWorkerWarmSpares, app.WorkerWarmSpares),
			MaxSessionLifetime: orInt(newWorkerMaxSessionLifetime, setWorkerMaxSessionLifetime, app.WorkerMaxSessionLifetimeSecs),
		}
		memMB, _ := s.cfg.Runtime.DefaultResourcesForApp(app)
		// Validate and warn against the POST-patch memory limit: a combined
		// request can change the limit and the worker dial together, and the
		// budget math must see the state the patch is about to persist.
		patchedLimit := app.MemoryLimitMB
		if setMemoryLimitMB {
			patchedLimit = memoryLimitMB
		}
		effMemMB := deploy.ResolveMemoryLimitMB(patchedLimit, memMB)
		if err := config.ValidateWorkerSettings(ws, s.clustered, effMemMB, s.cfg.HostBudgetMB()); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		// Valid but unguarded elastic isolation is accepted with a warning so
		// the operator learns the host has no memory backstop (the CLI relays
		// this header to stderr).
		if warn := config.WorkerBudgetWarning(ws, effMemMB, s.cfg.HostBudgetMB(), s.cfg.MinAvailableMemoryMB()); warn != "" {
			warnings = append(warnings, warn)
		}
	}

	// A keep-warm floor on an elastic pool is accepted but inert (see
	// config.MinWarmReplicasInertWarning). Warn on the change that produces the
	// combination, whichever side of it this request sets, and evaluate the
	// post-patch state so a request that sets both is judged as a whole.
	if setMinWarmReplicas || setWorkerIsolation {
		iso := config.WorkerIsolationMode(deploy.ResolveWorkerIsolation(
			orString(newWorkerIsolation, setWorkerIsolation, app.WorkerIsolation),
			s.cfg.Runtime.DefaultWorkerIsolation))
		if warn := config.MinWarmReplicasInertWarning(orInt(newMinWarmReplicas, setMinWarmReplicas, app.MinWarmReplicas), iso); warn != "" {
			warnings = append(warnings, warn)
		}
	}

	if rawVal, present := raw["placement"]; present {
		placementKeyPresent = true
		if string(rawVal) == "null" {
			// Explicit null clears placement: all replicas fall back to the
			// default tier, keeping the current replica count.
			clearPlacement = true
		} else {
			var pm map[string]int
			if err := json.Unmarshal(rawVal, &pm); err != nil {
				writeError(w, http.StatusBadRequest,
					"placement must be an object mapping tier names to replica counts, or null")
				return
			}
			known := make(map[string]bool)
			for _, name := range s.cfg.Runtime.TierOrder() {
				known[name] = true
			}
			total := 0
			for tier, count := range pm {
				if !known[tier] {
					writeError(w, http.StatusBadRequest,
						fmt.Sprintf("placement: %q is not a configured tier", tier))
					return
				}
				if count < 0 {
					writeError(w, http.StatusBadRequest,
						fmt.Sprintf("placement: tier %q count must be >= 0", tier))
					return
				}
				total += count
			}
			if total < 1 {
				writeError(w, http.StatusBadRequest, "placement: total replica count must be >= 1")
				return
			}
			if s.cfg.Runtime.MaxReplicas > 0 && total > s.cfg.Runtime.MaxReplicas {
				writeError(w, http.StatusBadRequest,
					fmt.Sprintf("placement: total replicas must be between 1 and %d", s.cfg.Runtime.MaxReplicas))
				return
			}
			b, _ := json.Marshal(pm)
			placementJSON, placementTotal, setPlacement = string(b), total, true
			newPlacementMap = pm
			for tier, count := range pm {
				if count > 0 {
					newPlacementTiers = append(newPlacementTiers, tier)
				}
			}
		}
	}

	// replicas and placement both describe the pool shape, so a single request
	// may carry only one of them.
	if placementKeyPresent && setReplicas {
		writeError(w, http.StatusBadRequest, "set either replicas or placement, not both")
		return
	}

	// Durable-data guard: a placement change must not move a data-using app onto
	// an ephemeral tier — SetAppPlacement + the async redeploy it triggers would
	// otherwise silently move the live pool (and its data) onto storage that is
	// lost on restart. Evaluated against the NEW tiers, before any write.
	if setPlacement || clearPlacement {
		newTiers := newPlacementTiers
		if clearPlacement {
			newTiers = []string{s.cfg.Runtime.DefaultTierName()}
		}
		if tier, blocked, gerr := s.ephemeralDataBlockForTiers(app, nil, newTiers); gerr != nil {
			writeInternal(w, r, "internal server error", gerr)
			return
		} else if blocked {
			writeError(w, http.StatusUnprocessableEntity, ephemeralDataDeployMsg(tier))
			return
		}
	}
	// Changing the bare replica count on an app that already uses tier placement
	// would drift the stored placement from the replica count. Require the caller
	// to update (or clear) placement instead.
	if setReplicas && len(app.PlacementMap()) > 0 {
		writeError(w, http.StatusBadRequest, "app uses tier placement; update placement instead of replicas")
		return
	}

	// In native mode, memory_limit_mb and cpu_quota_percent are enforced via a
	// per-app cgroup v2 (memory.max / cpu.max). Enforcement requires the relevant
	// controller to be delegated (systemd Delegate=memory / Delegate=cpu); the
	// runtime logs a warning and runs the replica uncapped if a controller is not
	// delegated. Both are also enforced by the Docker runtime. No native-mode
	// rejection is needed.

	// Write-time rejection when a per-app memory/CPU limit exceeds the Fargate
	// task ceiling (gated on allTiersFargate, the platform's single-ceiling rule;
	// mixed-tier deployments are guarded at RunTask). Without it the limit would
	// persist and Fargate silently clamp it, leaving the DB/UI/audit claiming a
	// higher limit than is enforced. The manifest deploy path runs the same check.
	{
		var memArg, cpuArg *int
		if setMemoryLimitMB {
			memArg = memoryLimitMB
		}
		if setCPUQuotaPercent {
			cpuArg = cpuQuotaPercent
		}
		if msg := s.fargateLimitViolation(memArg, cpuArg); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	}

	// An unchanged public declaration may survive deny policy, but judge that
	// against the locked row so a queued request cannot undo a revocation.
	if setAvailability && newAvailability == "public" && s.cfg.Server.AppAvailabilityOptIn != "allow" && app.Availability != "public" {
		writeError(w, http.StatusBadRequest, "app availability opt-in is denied by server policy")
		return
	}
	// A retry carries only the failed sequence. Check the same app revision
	// and saved target under the operation lock before arming another resize.
	retry, retryResize := raw["retry_resize_seq"]
	if retryResize {
		var seq int64
		if len(raw) != 1 || json.Unmarshal(retry, &seq) != nil || seq <= 0 || r.Header.Get(hdrIfResourceRevision) == "" {
			writeError(w, http.StatusBadRequest, "retry_resize_seq requires a positive sequence, the app revision and no other fields")
			return
		}
		rows, err := s.store.ListReplicas(app.ID)
		if err != nil {
			writeInternal(w, r, "read replicas for retry", err)
			return
		}
		mode, err := s.servingIsolation(app)
		if err != nil {
			writeInternal(w, r, "read worker isolation for retry", err)
			return
		}
		if s.resizeRetrySeq(app, rows, mode) != seq {
			writeError(w, http.StatusConflict, "the failed resize is no longer current")
			return
		}
	}
	lifecycleMutation := retryResize || setReplicas || setPlacement || clearPlacement || setMemoryLimitMB || setCPUQuotaPercent ||
		setMinWarmReplicas || setAutoscale || setWorkerIsolation || setWorkerGroupedSize ||
		setWorkerMaxWorkers || setWorkerWarmSpares || setWorkerMaxSessionLifetime
	if lifecycleMutation {
		if err := s.guardActivationLifecycle(app.ID, "update app "+slug); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
	}

	// Validate the projected topology under the same per-app operation lock
	// elastic spawn takes. A stale orphan-risk marker is discharged first, so
	// an app whose pre-upgrade elastic workers are provably gone is judged on
	// the topology it is about to have.
	if setWorkerIsolation || setPlacement || clearPlacement {
		if err := s.dischargeElasticOrphanRisk(app.ID); err != nil {
			reqLog(r).Error("discharge elastic orphan-risk marker", "slug", slug, "err", err)
			writeInternal(w, r, "verify elastic worker lifetime", err)
			return
		}
		projected := *app
		if setWorkerIsolation {
			projected.WorkerIsolation = newWorkerIsolation
		}
		if setPlacement {
			projected.ReplicaPlacement = placementJSON
			projected.Replicas = placementTotal
		} else if clearPlacement {
			projected.ReplicaPlacement = ""
		}
		schedules, err := s.store.ListSchedulesByApp(app.ID)
		if err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
		for _, schedule := range schedules {
			if err := s.validateScheduleActivationForApp(&projected, schedule.OnSuccess); err != nil {
				writeError(w, http.StatusUnprocessableEntity,
					fmt.Sprintf("app topology would invalidate schedule %q: %v", schedule.Name, err))
				return
			}
			if err := s.validateScheduleProducerTopology(&projected, schedule.DeployTrigger, schedule.OnSuccess); err != nil {
				writeError(w, http.StatusUnprocessableEntity,
					fmt.Sprintf("app topology would invalidate schedule %q: %v", schedule.Name, err))
				return
			}
		}
	}

	// Capture old worker values before the update so the audit record can include
	// old/new pairs, consistent with how memory_limit_mb and cpu_quota_percent are
	// recorded. The app object still holds the pre-update state at this point.
	metadataChanges := map[string]any{}
	availabilityChanged := setAvailability && newAvailability != app.Availability
	if availabilityChanged {
		metadataChanges["availability"] = map[string]any{"old": app.Availability, "new": newAvailability}
	}
	if setName && newName != app.Name {
		metadataChanges["name"] = map[string]any{"old": app.Name, "new": newName}
	}
	if setDescription && newDescription != app.Description {
		metadataChanges["description"] = map[string]any{"old": app.Description, "new": newDescription}
	}
	oldWorkerIsolation := app.WorkerIsolation
	oldWorkerGroupedSize := app.WorkerGroupedSize
	oldWorkerMaxWorkers := app.WorkerMaxWorkers
	oldWorkerWarmSpares := app.WorkerWarmSpares
	oldWorkerMaxSessionLifetime := app.WorkerMaxSessionLifetimeSecs
	oldProjectSlug := app.ProjectSlug
	oldUsageIdentityMode := app.UsageIdentityMode
	oldMaxSessions := app.MaxSessionsPerReplica
	oldPlacementMap := app.PlacementMap()
	if setUsageIdentityMode && s.usagePolicy == nil {
		writeError(w, http.StatusServiceUnavailable, "usage privacy policy unavailable")
		return
	}

	// Apply core settings in a single transaction so a storage failure mid-write
	// never leaves the row half-updated. The managed_by marker is a separate
	// follow-up write (SetAppManagedBy) that runs after this transaction commits;
	// the post-patch refetch exposes the final consistent state to the caller.
	patched, err := s.store.PatchAppSettings(db.PatchAppSettingsParams{
		Slug:                         slug,
		SetHibernate:                 setHibernateTimeout,
		HibernateMinutes:             hibernateTimeout,
		SetName:                      setName,
		Name:                         newName,
		SetProjectSlug:               setProjectSlug,
		ProjectSlug:                  newProjectSlug,
		SetMemoryLimitMB:             setMemoryLimitMB,
		MemoryLimitMB:                memoryLimitMB,
		SetCPUQuotaPercent:           setCPUQuotaPercent,
		CPUQuotaPercent:              cpuQuotaPercent,
		SetReplicas:                  setReplicas,
		Replicas:                     newReplicas,
		PreserveReplicaRows:          app.Status == "running" || app.Status == "degraded",
		SetMaxSessions:               setMaxSessions,
		MaxSessions:                  newMaxSessions,
		SetAvailability:              setAvailability,
		Availability:                 newAvailability,
		SetRenderSeconds:             setRenderSeconds,
		RenderSeconds:                newRenderSeconds,
		SetIdentityHeaders:           setIdentityHeaders,
		IdentityHeaders:              newIdentityHeaders,
		SetUsageIdentityMode:         setUsageIdentityMode,
		UsageIdentityMode:            newUsageIdentityMode,
		SetMinWarmReplicas:           setMinWarmReplicas,
		MinWarmReplicas:              newMinWarmReplicas,
		SetWorkerIsolation:           setWorkerIsolation,
		WorkerIsolation:              newWorkerIsolation,
		SetWorkerGroupedSize:         setWorkerGroupedSize,
		WorkerGroupedSize:            newWorkerGroupedSize,
		SetWorkerMaxWorkers:          setWorkerMaxWorkers,
		WorkerMaxWorkers:             newWorkerMaxWorkers,
		SetWorkerWarmSpares:          setWorkerWarmSpares,
		WorkerWarmSpares:             newWorkerWarmSpares,
		SetWorkerMaxSessionLifetime:  setWorkerMaxSessionLifetime,
		WorkerMaxSessionLifetimeSecs: newWorkerMaxSessionLifetime,
		SetPlacement:                 setPlacement || clearPlacement,
		Placement:                    placementJSON,
		PlacementTotal:               placementTotal,
		ArmRedeploy:                  true,
		RetryResize:                  retryResize,
		RetryResourceUpdate:          app.Status == "degraded" && strings.HasPrefix(app.LastError, "apply resource limits:") && (setMemoryLimitMB || setCPUQuotaPercent),
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		reqLog(r).Error("patch app settings failed", "slug", slug, "err", err)
		writeInternal(w, r, "internal server error", err)
		return
	}
	priorStatus, priorReplicas := patched.PriorStatus, patched.PriorReplicas
	// The settings and the owed redeploy committed together, so the redeploy
	// is launched on every return path from here, the late-write 500s below
	// included: a committed pool change always gets its cycle. The in-flight
	// marker is set synchronously so the first GET after this PATCH observes
	// the redeploy even though the row still reads "running"; the goroutine
	// clears it. Deferred after releaseSettings, so it runs first and the
	// goroutine then waits for this handler to release the deploy lock.
	launchRedeploy := true
	if seq := patched.RedeploySeq; seq > 0 {
		s.markRedeployInFlight(slug)
		defer func() {
			if launchRedeploy {
				safego.Go("settings redeploy", func() { s.redeployApp(slug, seq) })
			} else {
				s.clearRedeployInFlight(slug)
			}
		}()
	}
	if setUsageIdentityMode {
		newOverride := ""
		if newUsageIdentityMode != nil {
			newOverride = *newUsageIdentityMode
		}
		if _, err := s.usagePolicy.ApplyCommittedAppPolicy(s.store, app.ID, slug, newOverride); err != nil {
			reqLog(r).Error("reconcile committed usage privacy policy", "slug", slug, "err", err)
			writeInternal(w, r, "usage privacy policy committed but retained-data reconciliation failed", err)
			return
		}
	}
	if setManagedBy {
		var err error
		if newManagedBy != nil && entitlementpolicy.ValidOwner(*newManagedBy) {
			err = s.store.SetAppFleetOwner(app.ID, *newManagedBy)
		} else {
			err = s.store.SetAppManagedBy(slug, newManagedBy)
		}
		if errors.Is(err, db.ErrEntitlementOwnership) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeInternal(w, r, "internal server error", err)
			return
		}
	}

	if setDescription {
		if err := s.store.SetAppDescription(slug, newDescription); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeInternal(w, r, "internal server error", err)
			return
		}
	}

	if setIconEmoji {
		// Non-empty is explicit intent to replace any uploaded image; "" clears
		// the emoji only, so a retained image resurfaces in the display order.
		var ierr error
		if newIconEmoji == "" {
			ierr = s.store.SetAppIconEmoji(slug, "")
		} else {
			ierr = s.store.SetAppIconEmojiExclusive(slug, newIconEmoji)
		}
		if ierr != nil {
			writeInternal(w, r, "internal error", ierr)
			return
		}
		s.auditIcon(r, db.AuditAppIconEmoji, slug, map[string]any{"emoji": newIconEmoji})
	}

	if setEphemeralDataAck {
		if err := s.store.UpdateAppEphemeralDataAck(app.ID, newEphemeralDataAck); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeInternal(w, r, "internal server error", err)
			return
		}
	}

	// Autoscale config is independent of the pool shape, so it never triggers a
	// redeploy; the controller picks up the change on its next scan.
	if setAutoscale {
		if err := s.store.SetAppAutoscale(db.SetAppAutoscaleParams{
			AppID:       app.ID,
			Enabled:     autoEnabled,
			MinReplicas: autoMin,
			MaxReplicas: autoMax,
			Target:      autoTarget,
		}); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			writeInternal(w, r, "internal server error", err)
			return
		}
	}

	// A resource-limit change must reach running replicas, either live or via
	// draining replacement when the runtime requires it. The prior
	// values come from inside PatchAppSettings'
	// transaction (not the pre-write app snapshot), so detection is free of a
	// time-of-check/time-of-use race with a concurrent PATCH. Per-field "changed"
	// (not merely "present in the PATCH") gates both the redeploy and the audit
	// entry, so a no-op PATCH neither restarts nor logs a phantom change.
	oldMemoryLimitMB, oldCPUQuotaPercent := patched.PriorMem, patched.PriorCPU
	memChanged := setMemoryLimitMB && !intPtrEqual(oldMemoryLimitMB, memoryLimitMB)
	cpuChanged := setCPUQuotaPercent && !intPtrEqual(oldCPUQuotaPercent, cpuQuotaPercent)
	resourceDefaultMem, resourceDefaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	resourceChanged := (memChanged && deploy.ResolveMemoryLimitMB(oldMemoryLimitMB, resourceDefaultMem) != deploy.ResolveMemoryLimitMB(memoryLimitMB, resourceDefaultMem)) ||
		(cpuChanged && deploy.ResolveCPUQuotaPercent(oldCPUQuotaPercent, resourceDefaultCPU) != deploy.ResolveCPUQuotaPercent(cpuQuotaPercent, resourceDefaultCPU))

	// Same "changed", not merely "present", rule as the resource limits above:
	// requesting the pool's current shape or a worker dial's current value is a
	// no-op that must not restart the app or write a phantom audit entry.
	replicasChanged := setReplicas && newReplicas != priorReplicas
	maxSessionsChanged := setMaxSessions && newMaxSessions != oldMaxSessions
	placementChanged := (setPlacement && !maps.Equal(oldPlacementMap, newPlacementMap)) ||
		(clearPlacement && len(oldPlacementMap) > 0)
	workerIsolationChanged := setWorkerIsolation && oldWorkerIsolation != newWorkerIsolation
	isolationModeChanged := setWorkerIsolation &&
		deploy.ResolveWorkerIsolation(oldWorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation) !=
			deploy.ResolveWorkerIsolation(newWorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation)
	workerGroupedSizeChanged := setWorkerGroupedSize && oldWorkerGroupedSize != newWorkerGroupedSize
	workerMaxWorkersChanged := setWorkerMaxWorkers && oldWorkerMaxWorkers != newWorkerMaxWorkers
	workerWarmSparesChanged := setWorkerWarmSpares && oldWorkerWarmSpares != newWorkerWarmSpares
	workerMaxSessionLifetimeChanged := setWorkerMaxSessionLifetime && oldWorkerMaxSessionLifetime != newWorkerMaxSessionLifetime

	// Post-commit side effects. These only take effect once the settings are
	// durably persisted.
	if setMaxSessions && s.proxy != nil {
		s.proxy.SetPoolCap(slug,
			deploy.ResolveMaxSessionsPerReplica(newMaxSessions, s.cfg.Runtime.DefaultMaxSessionsPerReplica))
	}
	if setRenderSeconds && s.proxy != nil {
		s.proxy.ApplyRenderPacing(slug, newRenderSeconds)
	}
	if setIdentityHeaders && s.proxy != nil {
		s.proxy.SetPoolIdentityHeaders(slug,
			deploy.ResolveIdentityHeaders(newIdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled()))
	}
	// Admission changes update the serving pool in place. An actual mode change
	// waits for draining replacement: resetting an elastic pool here would
	// discard bindings before its established sessions have finished. An app
	// that is not serving has no pool to update, and its settings stay
	// metadata until it starts: a pool created here in an elastic mode would
	// claim the next request for an on-demand spawn, which is refused for an
	// app that is not running, instead of leaving it to the wake path.
	servingPool := priorStatus == "running" || priorStatus == "degraded"
	if (setWorkerIsolation || setWorkerGroupedSize || setWorkerMaxWorkers || setWorkerWarmSpares) && s.proxy != nil &&
		servingPool && !isolationModeChanged {
		effectiveIsolation := app.WorkerIsolation
		if setWorkerIsolation {
			effectiveIsolation = newWorkerIsolation
		}
		effectiveGroupedSize := app.WorkerGroupedSize
		if setWorkerGroupedSize {
			effectiveGroupedSize = newWorkerGroupedSize
		}
		effectiveMaxWorkers := app.WorkerMaxWorkers
		if setWorkerMaxWorkers {
			effectiveMaxWorkers = newWorkerMaxWorkers
		}
		effectiveWarmSpares := app.WorkerWarmSpares
		if setWorkerWarmSpares {
			effectiveWarmSpares = newWorkerWarmSpares
		}
		s.proxy.SetPoolMode(slug,
			config.WorkerIsolationMode(deploy.ResolveWorkerIsolation(effectiveIsolation, s.cfg.Runtime.DefaultWorkerIsolation)),
			effectiveGroupedSize, effectiveMaxWorkers)
		s.proxy.SetPoolWarmSpares(slug, effectiveWarmSpares)
		// Admission limits are hot: preserve assigned workers, including those
		// above a lowered ceiling, and converge only pristine warm spares.
		if setWorkerWarmSpares || setWorkerMaxWorkers || setWorkerGroupedSize {
			s.proxy.ReconcileElasticWarmSpares(slug)
		}
	}
	if setWorkerMaxSessionLifetime && !isolationModeChanged && s.proxy != nil {
		s.proxy.ApplyElasticLifetime(slug, newWorkerMaxSessionLifetime)
	}
	workerChanged := isolationModeChanged
	retryResources := priorStatus == "degraded" && strings.HasPrefix(app.LastError, "apply resource limits:") && (setMemoryLimitMB || setCPUQuotaPercent)
	var resourceUpdateErr error
	if (resourceChanged || retryResources) && !isolationModeChanged && !placementChanged && s.manager != nil &&
		(priorStatus == "running" || priorStatus == "degraded") {
		updatedMemory := app.MemoryLimitMB
		if setMemoryLimitMB {
			updatedMemory = memoryLimitMB
		}
		updatedCPU := app.CPUQuotaPercent
		if setCPUQuotaPercent {
			updatedCPU = cpuQuotaPercent
		}
		resourceUpdateErr = s.applyLiveResources(r.Context(), app, oldMemoryLimitMB, updatedMemory, oldCPUQuotaPercent, updatedCPU, retryResources)

		if resourceUpdateErr == nil {
			resourceChanged = false
			if retryResources {
				_ = s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "running"})
			}
		} else if errors.Is(resourceUpdateErr, process.ErrLiveResourcesUnsupported) {
			resourceChanged = true
		} else {
			// A transient update failure must not kill sessions. Keep the saved
			// target visible with an application error for an operator retry.
			resourceChanged = false
			warnings = append(warnings, "Resource limits saved, but live application failed: "+resourceUpdateErr.Error())
			_ = s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "degraded", LastError: "apply resource limits: " + resourceUpdateErr.Error()})
		}
	}
	if patched.RedeploySeq > 0 && !resourceChanged && !workerChanged {
		needsResize := placementChanged || replicasChanged || patched.RetryResize
		if retryResources && resourceUpdateErr == nil && deploy.ResolveWorkerIsolation(app.WorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation) == "multiplex" {
			target, err := s.store.GetAppBySlug(slug)
			if err != nil {
				writeInternal(w, r, "read saved settings for resource retry", err)
				return
			}
			rows, err := s.store.ListReplicas(app.ID)
			if err != nil {
				writeInternal(w, r, "read replicas for resource retry", err)
				return
			}
			needsResize = needsResize || !s.replicaRowsMatchTarget(target, rows)
		}
		outcome, reason := "", ""
		if resourceUpdateErr != nil {
			outcome, reason = db.RedeployFailed, resourceUpdateErr.Error()
		} else if !needsResize {
			outcome = db.RedeployCompleted
		}
		// The settings have committed and live application has finished. A
		// disconnected client must not turn bookkeeping into a replacement.
		lease := s.currentOwnerLease()
		resolved, err := s.retryRedeployStore(func() (bool, error) {
			return s.store.ResolveLiveSettingsRedeploy(context.Background(), lease, slug, patched, outcome, reason)
		})
		if err != nil {
			writeInternal(w, r, "settings saved but recording live application failed", err)
			return
		}
		if resolved && outcome != "" {
			launchRedeploy = false
		}
	}

	var fetchErr error
	app, fetchErr = s.store.GetAppBySlug(slug)
	if fetchErr != nil {
		if errors.Is(fetchErr, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeInternal(w, r, "internal server error", fetchErr)
		return
	}
	// Audit any non-resource field touch exactly as before (these log even with
	// an empty detail). For resource limits, the pool shape (replicas/placement),
	// worker dials and the session cap, audit only a real change, so a no-op
	// PATCH (e.g. --replicas set to the value it already is) neither redeploys
	// nor logs a phantom update_app event.
	nonResourceTouched := availabilityChanged || setHibernateTimeout || setName || setDescription || setProjectSlug || setIdentityHeaders || setUsageIdentityMode ||
		replicasChanged || maxSessionsChanged || setRenderSeconds || setMinWarmReplicas || setManagedBy ||
		placementChanged || setAutoscale ||
		workerIsolationChanged || workerGroupedSizeChanged || workerMaxWorkersChanged || workerWarmSparesChanged || workerMaxSessionLifetimeChanged ||
		setEphemeralDataAck
	if u := auth.UserFromContext(r.Context()); u != nil && (nonResourceTouched || memChanged || cpuChanged) {
		detail := patchAppAuditDetail(
			setMinWarmReplicas, newMinWarmReplicas,
			setRenderSeconds, newRenderSeconds,
			memChanged, oldMemoryLimitMB, memoryLimitMB,
			cpuChanged, oldCPUQuotaPercent, cpuQuotaPercent,
			workerIsolationChanged, oldWorkerIsolation, newWorkerIsolation,
			workerGroupedSizeChanged, oldWorkerGroupedSize, newWorkerGroupedSize,
			workerMaxWorkersChanged, oldWorkerMaxWorkers, newWorkerMaxWorkers,
			workerWarmSparesChanged, oldWorkerWarmSpares, newWorkerWarmSpares,
			workerMaxSessionLifetimeChanged, oldWorkerMaxSessionLifetime, newWorkerMaxSessionLifetime,
			setProjectSlug, oldProjectSlug, newProjectSlug,
			setUsageIdentityMode, oldUsageIdentityMode, newUsageIdentityMode,
			replicasChanged, priorReplicas, newReplicas,
			placementChanged, oldPlacementMap, newPlacementMap,
			maxSessionsChanged, oldMaxSessions, newMaxSessions, metadataChanges)
		s.logAuditEvent(r, db.AuditEventParams{
			UserID: &u.ID, Action: "update_app", ResourceType: "app",
			ResourceID: slug, Detail: detail, IPAddress: s.ClientIP(r), RunID: s.knownFleetRunID(r),
		})
	}
	if patched.ProjectCreated {
		s.audit(r, db.AuditProjectCreate, "project", newProjectSlug, `{"implicit":true}`)
	}
	effectiveRenderSeconds := app.RenderSeconds
	if setRenderSeconds {
		effectiveRenderSeconds = newRenderSeconds
	}
	effectiveCap := deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica)
	s.decorateAppForCaller(auth.UserFromContext(r.Context()), app)
	resp := map[string]any{"app": app}
	if patched.RedeploySeq > 0 {
		resp["redeploy_seq"] = patched.RedeploySeq
	}
	if resourceUpdateErr != nil && !errors.Is(resourceUpdateErr, process.ErrLiveResourcesUnsupported) {
		resp["resource_update_error"] = resourceUpdateErr.Error()
	}
	if block := s.buildRenderPacingBlock(effectiveRenderSeconds, effectiveCap); block != nil {
		resp["render_pacing"] = block
	}
	// Judged on the refetched app, so the effective limit and the placement
	// tiers are both the post-patch state this request just produced.
	if (setMemoryLimitMB || setCPUQuotaPercent) && s.manager != nil {
		defMemMB, defCPUPct := s.cfg.Runtime.DefaultResourcesForApp(app)
		memEnforced, cpuEnforced := s.manager.ResourceEnforcement(s.tiersForApp(app)...)
		if warn := unenforcedLimitWarning(
			setMemoryLimitMB, deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, defMemMB), memEnforced,
			setCPUQuotaPercent, deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, defCPUPct), cpuEnforced,
		); warn != "" {
			warnings = append(warnings, warn)
		}
	}
	for _, warn := range warnings {
		addWarningHeader(w, warn)
	}
	writeJSON(w, http.StatusOK, resp)
}

// intPtrEqual reports whether two *int hold the same nullness and value.
func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// orString returns newVal when set is true, otherwise returns fallback.
// Used to merge a PATCH field with the app's current value so a validator
// that needs the full dial sees the resolved setting even when only one
// field in a group was changed.
func orString(newVal string, set bool, fallback string) string {
	if set {
		return newVal
	}
	return fallback
}

// orInt returns newVal when set is true, otherwise returns fallback.
func orInt(newVal int, set bool, fallback int) int {
	if set {
		return newVal
	}
	return fallback
}

// addWarningHeader attaches msg to the response's X-ShinyHub-Warning header,
// the advisory channel for a request that succeeded but deserves a heads-up.
// The CLI and the dashboard read the header with Get, which returns only the
// first value, so a second warning on the same response is joined onto the
// first rather than sent as a separate value they would never see.
func addWarningHeader(w http.ResponseWriter, msg string) {
	if prev := w.Header().Get("X-ShinyHub-Warning"); prev != "" {
		msg = prev + "; " + msg
	}
	w.Header().Set("X-ShinyHub-Warning", msg)
}

// unenforcedLimitWarning reports that a per-app resource limit this request
// sets will not actually be applied, or "" when every limit it sets is
// enforced. Native mode applies limits as cgroup v2 memory.max / cpu.max, which
// requires the controllers to be delegated to the service; where they are not,
// the value is stored and displayed but nothing constrains the process, and an
// operator who reads "memory-limit set to 512 MiB" has been told something
// false. Only an effective limit above zero is warned about: clearing a limit
// or setting it to unlimited asks the runtime to enforce nothing, so there is
// nothing to fail to enforce.
func unenforcedLimitWarning(setMem bool, effMemMB int, memEnforced bool, setCPU bool, effCPUPct int, cpuEnforced bool) string {
	var unenforced []string
	if setMem && effMemMB > 0 && !memEnforced {
		unenforced = append(unenforced, "memory")
	}
	if setCPU && effCPUPct > 0 && !cpuEnforced {
		unenforced = append(unenforced, "CPU")
	}
	if len(unenforced) == 0 {
		return ""
	}
	subject, verb, tail := unenforced[0]+" limit", "is", "for the limit to take effect"
	if len(unenforced) == 2 {
		subject, verb, tail = "memory and CPU limits", "are", "for the limits to take effect"
	}
	return "the " + subject + " " + verb + " recorded but not enforced on this host: the native runtime applies limits through cgroup v2, and the controllers are not delegated to the ShinyHub service. Delegate them (systemd Delegate=yes), or run the app under the Docker runtime, " + tail
}

// patchAppAuditDetail builds a JSON detail blob for the update_app audit event,
// recording only the fields that were actually changed in this PATCH. Resource
// limits, the pool shape (replicas/placement), worker dials and the session cap
// are recorded as {old,new} (nil renders as JSON null = inherit/unset).
func patchAppAuditDetail(
	setMinWarmReplicas bool, minWarmReplicas int,
	setRenderSeconds bool, renderSeconds float64,
	setMemoryLimitMB bool, oldMem, newMem *int,
	setCPUQuotaPercent bool, oldCPU, newCPU *int,
	setWorkerIsolation bool, oldWorkerIsolation, newWorkerIsolation string,
	setWorkerGroupedSize bool, oldWorkerGroupedSize, newWorkerGroupedSize int,
	setWorkerMaxWorkers bool, oldWorkerMaxWorkers, newWorkerMaxWorkers int,
	setWorkerWarmSpares bool, oldWorkerWarmSpares, newWorkerWarmSpares int,
	setWorkerMaxSessionLifetime bool, oldWorkerMaxSessionLifetime, newWorkerMaxSessionLifetime int,
	setProjectSlug bool, oldProject, newProject string,
	setUsageIdentityMode bool, oldUsageIdentityMode, newUsageIdentityMode *string,
	replicasChanged bool, oldReplicas, newReplicas int,
	placementChanged bool, oldPlacement, newPlacement map[string]int,
	maxSessionsChanged bool, oldMaxSessions, newMaxSessions int,
	metadataChanges ...map[string]any,
) string {
	d := map[string]any{}
	for _, fields := range metadataChanges {
		for key, value := range fields {
			d[key] = value
		}
	}
	if setMinWarmReplicas {
		d["min_warm_replicas"] = minWarmReplicas
	}
	if setRenderSeconds {
		d["render_seconds"] = renderSeconds
	}
	if setMemoryLimitMB {
		d["memory_limit_mb"] = map[string]any{"old": oldMem, "new": newMem}
	}
	if setCPUQuotaPercent {
		d["cpu_quota_percent"] = map[string]any{"old": oldCPU, "new": newCPU}
	}
	if setWorkerIsolation {
		d["worker_isolation"] = map[string]any{"old": oldWorkerIsolation, "new": newWorkerIsolation}
	}
	if setWorkerGroupedSize {
		d["worker_grouped_size"] = map[string]any{"old": oldWorkerGroupedSize, "new": newWorkerGroupedSize}
	}
	if setWorkerMaxWorkers {
		d["worker_max_workers"] = map[string]any{"old": oldWorkerMaxWorkers, "new": newWorkerMaxWorkers}
	}
	if setWorkerWarmSpares {
		d["worker_warm_spares"] = map[string]any{"old": oldWorkerWarmSpares, "new": newWorkerWarmSpares}
	}
	if setWorkerMaxSessionLifetime {
		d["worker_max_session_lifetime_secs"] = map[string]any{"old": oldWorkerMaxSessionLifetime, "new": newWorkerMaxSessionLifetime}
	}
	if setProjectSlug {
		d["project_slug"] = map[string]any{"old": oldProject, "new": newProject}
	}
	if setUsageIdentityMode {
		d["usage_identity_mode"] = map[string]any{"old": oldUsageIdentityMode, "new": newUsageIdentityMode}
	}
	if replicasChanged {
		d["replicas"] = map[string]any{"old": oldReplicas, "new": newReplicas}
	}
	if placementChanged {
		d["placement"] = map[string]any{"old": oldPlacement, "new": newPlacement}
	}
	if maxSessionsChanged {
		d["max_sessions_per_replica"] = map[string]any{"old": oldMaxSessions, "new": newMaxSessions}
	}
	if len(d) == 0 {
		return ""
	}
	b, _ := json.Marshal(d)
	return string(b)
}

// restorePreviousPool brings the previous live bundle back up after a failed
// deploy/rollback that already tore down the running pool. prev is the
// deployment that was authoritative before the attempt (nil if the app had
// never been deployed). Best-effort: a restore failure marks the app degraded
// rather than masking the original error. failureDiagnostic explains why the
// deploy/rollback attempt that triggered this restore failed; it is recorded
// as apps.last_error only when prev is nil, since a first deploy has no other
// diagnostic and nothing else will ever explain the "stopped" status it is
// left in. Once prev is non-nil, a failure below is a RESTORE failure - a
// more proximate cause than failureDiagnostic - so those branches record
// their own local reason instead.
func (s *Server) restorePreviousPool(r *http.Request, slug string, app *db.App, prev *db.Deployment, failureDiagnostic string) {
	ctx := r.Context()
	if prev == nil {
		if err := s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "stopped", LastError: failureDiagnostic}); err != nil {
			slog.Error("restore: mark stopped (no previous deployment)", "slug", slug, "err", err)
		}
		// A first deploy has no previous pool to fall back to, so every durable
		// replica row for this app belongs to the attempt that just failed its
		// health check. bootReplicaAttempt already stopped that process; confirm
		// the stop and clear the row's pid/port/status the same way activation
		// recovery does, so the row does not keep reporting "starting" forever.
		// liveReplicaView only downgrades a *running* row when the manager has no
		// live entry for it, so a "starting" row with no live entry would
		// otherwise pass straight through into the API response unchanged.
		rows, err := s.store.ListReplicas(app.ID)
		if err != nil {
			slog.Error("restore: list replicas (no previous deployment)", "slug", slug, "err", err)
			return
		}
		for _, row := range rows {
			if row.Status == "stopped" {
				continue
			}
			if cerr := s.confirmActivationReplicaStopped(app, row.Index); cerr != nil {
				slog.Error("restore: confirm replica stopped (no previous deployment)", "slug", slug, "idx", row.Index, "err", cerr)
			}
		}
		return
	}
	if info, err := os.Stat(prev.BundleDir); err != nil || !info.IsDir() {
		slog.Error("restore: previous bundle missing; cannot recover pool", "slug", slug, "bundle", prev.BundleDir)
		if uerr := s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "degraded",
			LastError: "the previous deployment's bundle is missing on disk, so it could not be restored after the failed deploy"}); uerr != nil {
			slog.Error("restore: mark degraded", "slug", slug, "err", uerr)
		}
		return
	}
	defaultMem, defaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	// Restoring is an activation, not a promotion: this bundle already served,
	// so its hooks must not run again and a rebuild must not be able to fail the
	// recovery. A deployment recorded as prepared skips preparation outright; one
	// whose state predates that record (including an elastic bundle from before
	// elastic apps were prepared at all) gets a best-effort build that is logged
	// but never fatal.
	preparation := deploy.PrepareBestEffort
	if prev.Prepared {
		preparation = deploy.PrepareSkip
	}
	releaseConsumerBoot, gateErr := s.acquireConsumerBootGate(app.ID)
	if gateErr != nil {
		slog.Error("restore: acquire publication fence", "slug", slug, "err", gateErr)
		_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "degraded",
			LastError: fmt.Sprintf("could not restore the previous deployment: %v", gateErr)})
		return
	}
	defer releaseConsumerBoot()
	if s.proxy != nil {
		if activeGeneration, err := s.store.GetActiveDeploymentGeneration(app.ID); err == nil {
			s.proxy.SetGenerationActivationToken(slug, activeGeneration.DeploymentID, activeGeneration.ActivationToken)
		}
	}
	params := s.withTierPlacement(deploy.Params{
		Slug:                  slug,
		BundleDir:             prev.BundleDir,
		Replicas:              app.Replicas,
		Manager:               s.manager,
		Proxy:                 s.proxy,
		MemoryLimitMB:         deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, defaultMem),
		CPUQuotaPercent:       deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, defaultCPU),
		MaxSessionsPerReplica: deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica),
		IdentityHeaders:       deploy.ResolveIdentityHeaders(app.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled()),
		ContentDigest:         prev.ContentDigest,
		DeploymentID:          prev.ID,
		AppVersion:            prev.Version,
		Preparation:           preparation,
	}, app)
	params.GuardUntilAcknowledged = true
	params.ReplicaStarted = func(result deploy.Result) error {
		return s.persistStartingDeploymentReplica(app, prev, result)
	}
	params = s.traceDeploy(ctx, params)
	result, err := s.deployRun(params)
	if err != nil {
		slog.Error("restore: previous pool failed to start; app is down", "slug", slug, "err", err)
		if uerr := s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "degraded",
			LastError: s.deployFailureDiagnostic(slug, err)}); uerr != nil {
			slog.Error("restore: mark degraded", "slug", slug, "err", uerr)
		}
		return
	}
	persisted := true
	for _, rep := range result.Replicas {
		pid, port := rep.PID, rep.Port
		depID := prev.ID
		if uerr := s.store.UpsertReplica(db.UpsertReplicaParams{
			AppID:               app.ID,
			Index:               rep.Index,
			PID:                 &pid,
			Port:                &port,
			Status:              "running",
			Provider:            rep.Provider,
			Tier:                rep.Tier,
			EndpointURL:         rep.EndpointURL,
			WorkerID:            rep.WorkerID,
			AppVersion:          prev.Version,
			DesiredState:        "running",
			DeploymentID:        &depID,
			StartupPeakRSSBytes: rep.StartupPeakRSSBytes,
			ConsumerBooted:      true,
		}); uerr != nil {
			slog.Error("restore: upsert replica", "slug", slug, "idx", rep.Index, "err", uerr)
			persisted = false
		}
	}
	if !persisted {
		_ = s.manager.Stop(slug)
		if s.proxy != nil {
			s.proxy.Deregister(slug)
		}
		_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "degraded",
			LastError: "the previous deployment restarted, but its replica state could not be saved"})
		return
	}
	if uerr := s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "running"}); uerr != nil {
		slog.Error("restore: persist running status", "slug", slug, "err", uerr)
	}
	slog.Info("restore: rolled back to previous deployment after failed attempt", "slug", slug, "version", prev.Version)
}

// restoreAfterFailedDeploy recovers from a failed deploy, except for an app the
// operator had stopped. Booting the previous bundle to recover from a bad new
// one would put a deliberately withdrawn app back into service on the old
// version, which is the exact outcome stopping it was meant to prevent - and a
// failing CI pipeline would be the thing that did it. Nothing was serving for a
// kept-stopped deploy, so the recovery is to record that it is still down.
func (s *Server) restoreAfterFailedDeploy(r *http.Request, slug string, app *db.App, prev *db.Deployment, keepStopped, keepHibernated bool, failureDiagnostic string) {
	// A refused/broken candidate has not repaired the original producer
	// failure. Preserve its quarantine, diagnostic, and recovery intent even
	// if its original serving deployment is no longer available.
	if keepHibernated {
		return
	}
	if keepStopped {
		if err := s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "stopped", LastError: failureDiagnostic}); err != nil {
			slog.Error("deploy: persist stopped status after failed deploy", "slug", slug, "err", err)
		}
		return
	}
	s.restorePreviousPool(r, slug, app, prev, failureDiagnostic)
}

func (s *Server) persistStartingDeploymentReplica(app *db.App, deployment *db.Deployment, result deploy.Result) error {
	return s.persistStartingReplica(app, deployment, result, "running")
}

func (s *Server) persistStartingReplica(app *db.App, deployment *db.Deployment, result deploy.Result, desired string) error {
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil {
		return fmt.Errorf("check prior replica identity: %w", err)
	}
	for _, prior := range rows {
		if prior.Index != result.Index || prior.PID == nil || *prior.PID <= 0 || *prior.PID == result.PID {
			continue
		}
		// Native PID is also its launch PGID. Never overwrite a durable identity
		// while any member of that old group may still exist: doing so would make
		// a later producer barrier unable to find the old consumer.
		groupProbeErr := syscall.Kill(-*prior.PID, 0)
		pidProbeErr := syscall.Kill(*prior.PID, 0)
		if !errors.Is(groupProbeErr, syscall.ESRCH) || !errors.Is(pidProbeErr, syscall.ESRCH) {
			return fmt.Errorf("replica %d still has unconfirmed prior native process group %d", result.Index, *prior.PID)
		}
		if err := s.store.ClearReplicaRuntimeIdentity(app.ID, result.Index); err != nil && !errors.Is(err, db.ErrNotFound) {
			return fmt.Errorf("clear confirmed-absent prior replica identity: %w", err)
		}
		break
	}
	pid, port, deploymentID := result.PID, result.Port, deployment.ID
	return s.store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: result.Index, PID: &pid, Port: &port, Status: "starting",
		Provider: result.Provider, Tier: result.Tier, EndpointURL: result.EndpointURL,
		WorkerID: result.WorkerID, AppVersion: deployment.Version,
		DesiredState: desired, DeploymentID: &deploymentID, ConsumerBooted: true,
	})
}

func (s *Server) persistStartingGenerationReplica(app *db.App, deployment *db.Deployment, result deploy.Result) error {
	pid, port := result.PID, result.Port
	var started int64
	if _, native := s.manager.RuntimeForTier(result.Tier).(*process.NativeRuntime); native {
		var err error
		started, err = process.NativeProcessStartIdentity(pid)
		if err != nil {
			return fmt.Errorf("record native start identity: %w", err)
		}
	}
	return s.store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
		AppID: app.ID, DeploymentID: deployment.ID, Index: result.Index,
		PID: &pid, Port: &port, Status: "starting", Provider: result.Provider, ProcessStartIdentity: started,
		Tier: result.Tier, EndpointURL: result.EndpointURL, WorkerID: result.WorkerID,
	})
}

// persistDrainingGeneration snapshots the currently serving legacy projection
// before a parallel candidate is started. These identities remain durable until
// the old processes are confirmed stopped, closing crash/stop/delete windows.
func (s *Server) persistDrainingGeneration(app *db.App, deployment *db.Deployment) error {
	if app == nil || deployment == nil {
		return errors.New("missing active deployment")
	}
	active, err := s.store.GetActiveDeploymentGeneration(app.ID)
	if err != nil {
		return fmt.Errorf("load durable active generation: %w", err)
	}
	if active.DeploymentID != deployment.ID {
		return fmt.Errorf("deployment history points to %d while active generation is %d", deployment.ID, active.DeploymentID)
	}
	mode, policyErr := s.servingIsolation(app)
	if policyErr != nil {
		return policyErr
	}
	if mode == "grouped" {
		return s.persistGroupedGeneration(app, deployment)
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil {
		return fmt.Errorf("list active replicas: %w", err)
	}
	if len(rows) == 0 {
		return errors.New("active deployment has no durable replica identities")
	}
	for _, replica := range rows {
		if replica.DeploymentID == nil || *replica.DeploymentID != deployment.ID {
			return fmt.Errorf("replica %d does not belong to active deployment %d", replica.Index, deployment.ID)
		}
		if replica.Provider != "" && replica.Provider != "native" {
			return fmt.Errorf("replica %d uses provider %q; v1 handoff supports native replicas only", replica.Index, replica.Provider)
		}
		if err := s.store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
			AppID: app.ID, DeploymentID: deployment.ID, Index: replica.Index,
			PID: replica.PID, Port: replica.Port, Status: replica.Status,
			Provider: replica.Provider, Tier: replica.Tier,
			EndpointURL: replica.EndpointURL, WorkerID: replica.WorkerID,
		}); err != nil {
			return fmt.Errorf("record active replica %d: %w", replica.Index, err)
		}
	}
	return nil
}

func (s *Server) persistDeployedPool(app *db.App, deployment *db.Deployment, result *deploy.PoolResult) error {
	var combined error
	for _, replica := range result.Replicas {
		pid, port, deploymentID := replica.PID, replica.Port, deployment.ID
		if err := s.store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: replica.Index, PID: &pid, Port: &port,
			Status: "running", Provider: replica.Provider, Tier: replica.Tier,
			EndpointURL: replica.EndpointURL, WorkerID: replica.WorkerID,
			AppVersion: deployment.Version, DesiredState: "running",
			DeploymentID: &deploymentID, StartupPeakRSSBytes: replica.StartupPeakRSSBytes,
			ConsumerBooted: true,
		}); err != nil {
			slog.Error("deploy_upsert_replica_failed", "slug", app.Slug, "index", replica.Index, "err", err)
			combined = errors.Join(combined, fmt.Errorf("replica %d: %w", replica.Index, err))
		}
	}
	return combined
}

// stopAndForgetCandidate removes an unpublished route immediately, but erases
// its durable runtime ledger only after the manager confirms physical stop.
// A missing manager entry is not proof that a persisted PID/container is gone;
// startup recovery owns that identity-safe cleanup path.
func (s *Server) stopAndForgetCandidate(slug string, deploymentID int64) bool {
	s.proxy.AbortGeneration(slug, deploymentID)
	if err := s.stopGenerationForCleanup(slug, deploymentID); err != nil {
		slog.Warn("deploy: retaining candidate identity for startup cleanup",
			"slug", slug, "deployment_id", deploymentID, "err", err)
		return false
	}
	if err := s.store.DeleteDeploymentReplicas(deploymentID); err != nil {
		slog.Warn("deploy: candidate stopped but durable cleanup ledger could not be cleared",
			"slug", slug, "deployment_id", deploymentID, "err", err)
		s.startGenerationLedgerCleanup(slug, deploymentID)
		return false
	}
	return true
}

// retireGenerationWhenIdle retires as soon as all already-open requests and
// WebSockets drain, with DrainTimeout as the operator's hard upper bound. New
// requests never enter a draining generation. Runtime stop is retried and its
// durable identities are retained until physical termination is confirmed.
func (s *Server) retireGenerationWhenIdle(ctx context.Context, slug string, deploymentID int64) {
	started := time.Now()
	lastSessions := 0
	if s.metrics != nil {
		s.metrics.BeginGenerationDrain()
		defer func() { s.metrics.EndGenerationDrain(lastSessions, time.Since(started)) }()
	}
	deadlineAfter := s.generationDrainTimeout()
	poll := deadlineAfter / 20
	if poll > 5*time.Second {
		poll = 5 * time.Second
	}
	if poll < 100*time.Millisecond {
		poll = 100 * time.Millisecond
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	deadline := time.NewTimer(deadlineAfter)
	defer deadline.Stop()
	routeRetired := false
	processStopped := false
	cleanupFailures := 0
	for {
		if sessions, ok := s.proxy.GenerationDrainingSessions(slug, deploymentID); ok && sessions != lastSessions {
			if s.metrics != nil {
				s.metrics.UpdateGenerationDrainSessions(sessions - lastSessions)
			}
			lastSessions = sessions
		}
		if !routeRetired && !s.proxy.IsGenerationDraining(slug, deploymentID) {
			routeRetired = true
		}
		if !routeRetired && s.proxy.TryRetireGeneration(slug, deploymentID) {
			routeRetired = true
		}
		if routeRetired {
			if !processStopped {
				if err := s.stopGenerationForCleanup(slug, deploymentID); err != nil {
					cleanupFailures++
					slog.Warn("deploy: retrying retired generation process cleanup", "slug", slug, "deployment_id", deploymentID, "err", err)
					if cleanupFailures >= 8 {
						if s.metrics != nil {
							s.metrics.RecordGenerationHandoff("cleanup_deferred")
						}
						slog.Error("deploy: generation cleanup deferred to durable startup recovery", "slug", slug, "deployment_id", deploymentID, "attempts", cleanupFailures)
						return
					}
				} else {
					processStopped = true
					cleanupFailures = 0
				}
			}
			if processStopped {
				if err := s.store.DeleteDeploymentReplicas(deploymentID); err != nil {
					cleanupFailures++
					slog.Warn("deploy: retrying retired generation ledger cleanup", "slug", slug, "deployment_id", deploymentID, "err", err)
					if cleanupFailures >= 8 {
						if s.metrics != nil {
							s.metrics.RecordGenerationHandoff("cleanup_deferred")
						}
						slog.Error("deploy: generation cleanup deferred to durable startup recovery", "slug", slug, "deployment_id", deploymentID, "attempts", cleanupFailures)
						return
					}
				} else {
					slog.Info("deploy: retired drained generation", "slug", slug, "deployment_id", deploymentID)
					if app, err := s.store.GetAppBySlug(slug); err == nil {
						s.pruneAppCache(slug, app.ID)
					}
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			slog.Info("deploy: generation cleanup interrupted by server shutdown; durable identity retained", "slug", slug, "deployment_id", deploymentID)
			return
		case <-ticker.C:
		case <-deadline.C:
			if !routeRetired {
				s.proxy.RetireGeneration(slug, deploymentID)
				routeRetired = true
				if s.metrics != nil {
					s.metrics.RecordGenerationHandoff("forced_retirement")
				}
				slog.Warn("deploy: generation drain deadline reached; forcing retirement", "slug", slug, "deployment_id", deploymentID)
			}
		}
	}
}

func (s *Server) retryGenerationLedgerCleanup(ctx context.Context, slug string, deploymentID int64) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for attempt := 1; attempt <= 8; attempt++ {
		if err := s.store.DeleteDeploymentReplicas(deploymentID); err == nil {
			slog.Info("deploy: cleared projected generation ledger", "slug", slug, "deployment_id", deploymentID)
			return
		} else if attempt == 8 {
			if s.metrics != nil {
				s.metrics.RecordGenerationHandoff("cleanup_deferred")
			}
			slog.Error("deploy: projected generation ledger cleanup deferred to startup recovery",
				"slug", slug, "deployment_id", deploymentID, "attempts", attempt, "err", err)
			return
		} else {
			slog.Warn("deploy: retrying projected generation ledger cleanup",
				"slug", slug, "deployment_id", deploymentID, "attempt", attempt, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) startGenerationLedgerCleanup(slug string, deploymentID int64) {
	s.generationWG.Add(1)
	safego.Go("generation ledger cleanup", func() {
		defer s.generationWG.Done()
		s.retryGenerationLedgerCleanup(s.generationCtx, slug, deploymentID)
	})
}

func (s *Server) startGenerationRetirement(slug string, deploymentID int64) {
	key := fmt.Sprintf("%s/%d", slug, deploymentID)
	if _, loaded := s.generationRetirements.LoadOrStore(key, true); loaded {
		return
	}
	s.generationWG.Add(1)
	safego.Go("generation retirement", func() {
		defer s.generationRetirements.Delete(key)
		defer s.generationWG.Done()
		s.retireGenerationWhenIdle(s.generationCtx, slug, deploymentID)
	})
}

// guardDeploymentConsumerStart closes the native exec-before-checkpoint window
// for every way the server can cold-start an existing deployment (restart,
// scale, warm expansion, configuration restart, and background redeploy). The
// child waits behind an inherited pipe until the exact PID and deployment are
// durable. If the control plane dies first, EOF terminates the guard instead of
// releasing untracked app code.
func (s *Server) guardDeploymentConsumerStart(app *db.App, deployment *db.Deployment, params deploy.Params) deploy.Params {
	params.GuardUntilAcknowledged = true
	params.ReplicaStarted = func(result deploy.Result) error {
		return s.persistStartingDeploymentReplica(app, deployment, result)
	}
	return params
}

func (s *Server) handleDeployApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")

	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	runID := s.knownFleetRunID(r)
	origin := deploymentOriginForRequest(r, runID, false)
	origin.PublisherName, origin.PublisherFingerprint = admittedPublisher(r)
	if !s.allowPublisherAdmission(w, r, slug, origin.PublisherName != "") {
		return
	}
	dev, err := s.registerDevelopmentSession(r, app.ID, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if dev.ID != "" {
		origin.DevelopmentSessionID = dev.ID
	}

	if s.manager == nil {
		writeError(w, http.StatusServiceUnavailable, "process manager not available")
		return
	}

	// A stopped app stays stopped through a deploy: the operator took it out of
	// service and a deploy must not silently override that. ?start=true is the
	// explicit override for a pipeline that wants deploy to mean "make it live".
	// Read before the upload so the decision reflects the state the caller
	// deployed against, not one a concurrent start changed mid-upload. Whether
	// the app was ever successfully deployed is resolved further down, from the
	// deployments table.
	stoppedByOperator := false

	maxSize := maxBundleUploadSize
	if cap := int64(s.cfg.Storage.MaxBundleMB); cap > 0 {
		maxSize = cap * 1024 * 1024
	}
	// deploy.receive covers the upload read and the zip write; each early
	// return below ends it with that return's cause.
	endReceive := s.phase(r.Context(), "deploy.receive")
	file, cleanup, err := readBundleUpload(w, r, maxSize)
	defer cleanup()
	if err != nil {
		endReceive(err)
		switch err {
		case errBundleTooLarge:
			capMB := s.cfg.Storage.MaxBundleMB
			if capMB == 0 {
				capMB = 128
			}
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("bundle exceeds %d MiB cap", capMB))
		case errBundleMissing:
			writeError(w, http.StatusBadRequest, "bundle file required")
		default:
			writeError(w, http.StatusBadRequest, "bad request")
		}
		return
	}

	// Compute paths up front so a single defer can clean up the on-disk
	// artefacts on any failure path before the deploy is committed.
	version := fmt.Sprintf("%d", time.Now().UnixMilli())
	bundleZip := filepath.Join(s.cfg.Storage.AppsDir, slug, "bundles", version+".zip")
	bundleDir := deploy.BundleDir(s.cfg.Storage.AppsDir, slug, version)

	// keepFiles is flipped to true only once deploy.Run succeeds and the new
	// pool is actually serving the bundle. Any earlier failure — write,
	// extract, quota, deploy — leaves the apps tree as we found it.
	// Removal goes through fsx.RemoveAll: a failed deploy can leave build
	// output the standard remove cannot descend into (renv's sandbox is mode
	// 0555), which would leak the whole version dir against the app's quota.
	keepFiles := false
	dropUncommitted := func() {
		if !keepFiles {
			_ = fsx.RemoveAll(bundleDir)
			_ = os.Remove(bundleZip)
		}
	}
	defer dropUncommitted()

	// A store failure here is the operator's to fix (out of space, read-only
	// mount, wrong ownership on apps_dir) and looks identical to a broken bundle
	// from the client side, so name the cause rather than answering "internal
	// error" to a deployer who would otherwise keep re-uploading a good bundle.
	// The full error, host paths included, stays in the server log.
	storeFailed := func(stage string, err error) {
		if status, msg, ok := bundleStorageFailure(err); ok {
			slog.Error("deploy_store_bundle_failed", "slug", slug, "stage", stage, "err", err)
			writeError(w, status, msg)
			return
		}
		writeInternal(w, r, "could not "+stage, err)
	}
	if err := os.MkdirAll(filepath.Dir(bundleZip), 0o750); err != nil {
		endReceive(err)
		storeFailed("create bundle directory", err)
		return
	}
	out, err := os.OpenFile(bundleZip, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		endReceive(err)
		storeFailed("create bundle file", err)
		return
	}
	if _, err := io.Copy(out, file); err != nil {
		out.Close()
		endReceive(err)
		storeFailed("write bundle file", err)
		return
	}
	out.Close()
	endReceive(nil)

	endExtract := s.phase(r.Context(), "deploy.extract")
	extractErr := deploy.ExtractBundle(bundleZip, bundleDir)
	endExtract(extractErr)
	if err := extractErr; err != nil {
		slog.Error("deploy_extract_bundle_failed", "slug", slug, "err", err)
		if errors.Is(err, deploy.ErrBundleRejected) {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if errors.Is(err, deploy.ErrBundleTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "bundle extracted size exceeds limit")
			return
		}
		// deploy.ExtractBundle has already stripped host paths from the
		// filesystem errors it raises, so the cause survives as an errno and can
		// be named for the deployer.
		if status, msg, ok := bundleStorageFailure(err); ok {
			writeError(w, status, msg)
			return
		}
		writeInternal(w, r, "internal error", err)
		return
	}

	// Wait outside the app operation lock only for unowned or unconfirmed
	// process cleanup. Known generations retain independent retirement owners;
	// grouped spawn must remain available throughout these waits.
	if s.proxy != nil {
		// The serving deployment is resolved as the check under the lock
		// resolves it, so the two judge the same version.
		if active, err := s.store.GetServingDeployment(app.ID); err == nil {
			rows, err := s.store.ListDeploymentReplicas(app.ID)
			mode, policyErr := s.servingIsolation(app)
			// Elastic workers of the serving deployment are recorded in the
			// ledger while they run, so only rows of other deployments are
			// cleanup still owed.
			elastic := mode == "grouped" || mode == "per_session"
			if policyErr != nil {
				writeInternal(w, r, "inspect serving policy", policyErr)
				return
			}
			if err != nil {
				writeInternal(w, r, "inspect generation cleanup", err)
				return
			}
			if s.hasUnownedGenerationRows(r.Context(), slug, rows, active.ID, elastic) {
				if pending, err := s.store.HasPendingDeployment(app.ID); err != nil || pending {
					writeError(w, http.StatusConflict, "another deployment is pending; working version preserved")
					return
				}
				if err := s.waitForPreviousGeneration(r.Context(), app, active.ID, elastic); err != nil {
					if !errors.Is(err, errGenerationWaitExpired) && r.Context().Err() == nil {
						writeInternal(w, r, "inspect generation cleanup", err)
						return
					}
					markGenerationRetiring(w)
					writeError(w, http.StatusConflict, "working version preserved: "+err.Error())
					return
				}
			}
		}
	}
	if s.beforeDeployLock != nil {
		s.beforeDeployLock(slug)
	}
	// Serialize the mutation phase so a concurrent restart/rollback/stop on
	// the same slug can't tear down the pool we are about to bring up.
	release := s.acquireDeployLock(slug)
	defer release()

	// Registered AFTER the lock defer so LIFO order removes uncommitted
	// files before the lock is released. The broad defer above only covers
	// pre-lock failures; without this one a quota-rejected deploy's files
	// would still be on disk, counted by DirSize against a concurrent
	// same-slug deploy that takes the lock the instant we release it.
	defer dropUncommitted()

	// Refresh and fence the resource under the same lock that protects every
	// deployment mutation. Uploading and extracting above only touched temporary
	// candidate files; a stale saved plan is rejected here before quota checks,
	// manifest settings, deployment rows, or the running pool can change.
	app, ok = s.rereadAuthorizedApp(w, r, slug, app.ID)
	if !ok {
		return
	}
	if !s.allowPublisherAdmission(w, r, slug, origin.PublisherName != "") {
		return
	}
	// Runs on every exit, success or failure, while the lock is still held:
	// a superseded activation, or a candidate that failed and was confirmed
	// stopped, no longer needs its result cache.
	defer s.pruneAppCache(slug, app.ID)
	if err := s.guardActivationLifecycleWithDrain(app.ID, "deploy "+slug, true); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if checkAppPreconditions(w, r, app) {
		return
	}
	startRequested := r.URL.Query().Get("start") == "true"
	stoppedByOperator = app.Status == "stopped" && !startRequested
	// The settings redeploy this deploy's boot supersedes, read under the lock
	// so a redeploy launched after it stays owed and reports on its own.
	bootedSeq := app.RedeploySeqLaunched

	// Enforce per-app disk quota INSIDE the lock: the new extracted version
	// has already been written, so DirSize now reflects the post-deploy
	// footprint. Two concurrent same-slug deploys must not both observe a
	// pre-commit footprint and both pass; serializing the check makes the
	// quota authoritative. The defer above rolls the new files back if we
	// reject here.
	if s.cfg.Storage.AppQuotaMB > 0 {
		used, qErr := deploy.CheckAppQuota(s.cfg.Storage.AppsDir, s.cfg.Storage.AppDataDir, slug, s.cfg.Storage.AppQuotaMB)
		if qErr != nil {
			if errors.Is(qErr, deploy.ErrQuotaExceeded) {
				s.logQuotaRejected(r, slug, used)
				writeQuotaExceeded(w, used, s.cfg.Storage.AppQuotaMB)
				return
			}
			writeInternal(w, r, "quota check failed", qErr)
			return
		}
	}

	// Load + server-policy-validate the manifest BEFORE tearing down the
	// running pool. A manifest rejected by policy (e.g. replicas > MaxReplicas)
	// returns 400 with the live pool undisturbed. manifest is kept in scope so
	// Phase B can apply [[schedule]] rows after CreateDeployment commits.
	//
	// deploy.validate spans this block through the colocated-shared check; each
	// rejection ends it with the reason the deployer is told.
	endValidate := s.phase(r.Context(), "deploy.validate")
	manifest, err := deploy.LoadManifest(bundleDir)
	if err != nil {
		endValidate(err)
		writeError(w, http.StatusBadRequest, "shinyhub.toml: "+err.Error())
		return
	}
	if manifest != nil {
		if ve := s.validateManifestForServer(app, manifest.App); ve != nil {
			endValidate(ve)
			writeError(w, http.StatusBadRequest, ve.Error())
			return
		}
		if err := s.dischargeElasticOrphanRisk(app.ID); err != nil {
			endValidate(err)
			reqLog(r).Error("discharge elastic orphan-risk marker", "slug", slug, "err", err)
			writeInternal(w, r, "verify elastic worker lifetime", err)
			return
		}
		if ve := s.validateManifestActivationTopology(app, manifest); ve != nil {
			endValidate(ve)
			writeError(w, http.StatusBadRequest, ve.Error())
			return
		}
	}

	// Reject an R app placed on a Fargate tier before the running pool is
	// touched. The reference Fargate runner image is Python-only and
	// HostPreparesDeps() is false for the fargate runtime, so the task would
	// start and fail at exec with no R interpreter or restored renv. A clear
	// 400 here beats a cryptic task-startup failure later.
	if deploy.DetectAppType(bundleDir) == "r" && s.appTargetsFargate(app) {
		endValidate(errors.New(rOnFargateDeployMsg))
		writeError(w, http.StatusBadRequest, rOnFargateDeployMsg)
		return
	}

	// A shipped uv.lock is installed with --frozen, which never compares it with
	// pyproject.toml, so a lock that demonstrably no longer records what the
	// project declares is refused here, where a bundle is first accepted and
	// before the running pool is touched. Every runtime installs the lock (the
	// managed-container runner even under an explicit command), so the check
	// does not depend on either. Restarts, rollbacks, restores and replica
	// recovery bring back a bundle that was already accepted and never pass
	// through here.
	if err := process.CheckLockCurrent(bundleDir); err != nil {
		endValidate(err)
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	// Durable-data guard: refuse to deploy a data-using app onto a tier whose
	// storage is ephemeral (bare Fargate with no durable backend) unless the
	// operator explicitly acknowledged it, before the running pool is torn down.
	// Otherwise app-data would be silently lost on restart/hibernation and not
	// shared across replicas.
	if tier, blocked, gerr := s.ephemeralDataDeployBlock(app, manifestCommand(manifest)); gerr != nil {
		endValidate(gerr)
		writeInternal(w, r, "durable-data guard check failed", gerr)
		return
	} else if blocked {
		endValidate(errors.New(ephemeralDataDeployMsg(tier)))
		writeError(w, http.StatusUnprocessableEntity, ephemeralDataDeployMsg(tier))
		return
	}

	// Colocated-shared placement check, like every validation above, runs
	// BEFORE the pending row is recorded and the pool is torn down: a
	// rejected deploy leaves no deployment record and no state change.
	if err := s.checkColocatedShared(app.ID, s.tiersForApp(app)); err != nil {
		endValidate(err)
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	endValidate(nil)

	// Capture the current live deployment so a failed deploy can restore the
	// previous pool, then durably record the new deployment as 'pending'
	// BEFORE the running pool is touched. ListDeployments excludes pending
	// rows, so recovery/watcher/scheduler/rollback keep pointing at the
	// previous bundle until PromoteDeployment confirms the new pool is live.
	var prevActive *db.Deployment
	if existing, lerr := s.store.GetServingDeployment(app.ID); lerr == nil {
		prevActive = existing
	}
	preexistingDeploymentQuarantine, err := s.store.AppDeploymentCompatibilityQuarantined(app.ID)
	if err != nil {
		writeInternal(w, r, "check compatibility quarantine", err)
		return
	}
	// Capture sleeping intent before candidate producers can reconcile the
	// quarantine. Explicit --start overrides both sleeping and stopped intent.
	keepHibernated := !startRequested &&
		app.Status == "failed" && app.ProducerRecoveryStatus == "hibernated"
	// A never-deployed app is stopped by default, rather than by an operator.
	// Only preserve down intent when a successful serving deployment exists;
	// deploy_count is soft state and cannot reliably distinguish first deploys.
	keepDown := (stoppedByOperator || keepHibernated) && prevActive != nil

	pendingDep, err := s.store.BeginDeploymentWithOrigin(app.ID, version, bundleDir, runID, nil, origin)
	if err != nil {
		writeInternal(w, r, "could not record the deployment; the running app is untouched", err)
		return
	}
	// Only an existing deployment fence is inherited. Running writers and
	// failed schedule writes have independent fences; copying either would turn
	// a refused, untouched attempt into a deployment that requires repair.
	// A corrective attempt carries a previous failed deployment barrier onto
	// the new pending row
	// before any path can stop or restore consumers; otherwise a failure before
	// this attempt runs its own producer could resurrect the old incompatible
	// bundle merely because the local producerBarrierEntered flag started false.
	producerBarrierEntered := preexistingDeploymentQuarantine
	if producerBarrierEntered {
		if err := s.store.MarkDeploymentProducerBarrierEntered(pendingDep.ID); err != nil {
			s.failDeployment(pendingDep.ID, "compatibility quarantine could not be inherited")
			writeInternal(w, r, "inherit compatibility quarantine", err)
			return
		}
	}

	// Record the content digest on the pending deployment. Computed from the
	// same accepted entries the extractor validates, so it matches the digest
	// the CLI computes from the produced bundle. Becomes authoritative only
	// once PromoteDeployment runs; a failed deploy never exposes it.
	// digest is hoisted so deploy.Params can carry it to the runtime.
	var digest string
	zr, digestErr := zip.OpenReader(bundleZip)
	if digestErr == nil {
		digest, digestErr = bundle.DigestZipReader(&zr.Reader)
		closeErr := zr.Close()
		if digestErr == nil && closeErr != nil {
			digestErr = closeErr
		}
	}
	if digestErr != nil || digest == "" {
		s.failDeployment(pendingDep.ID, "bundle content digest could not be established")
		slog.Error("deploy: content digest is required before runtime mutation",
			"slug", slug, "version", version, "err", digestErr)
		writeError(w, http.StatusUnprocessableEntity, "bundle content digest could not be established")
		return
	}
	if expected, _ := r.Context().Value(draftDigestKey{}).(string); expected != "" && digest != expected {
		s.failDeployment(pendingDep.ID, "draft bundle changed while copying")
		writeError(w, http.StatusConflict, "draft bundle changed while copying; upload a new draft")
		return
	}
	if err := s.store.SetDeploymentDigest(pendingDep.ID, digest); err != nil {
		s.failDeployment(pendingDep.ID, "bundle content digest could not be persisted")
		slog.Error("deploy: content digest persistence is required before runtime mutation",
			"slug", slug, "version", version, "err", err)
		writeInternal(w, r, "bundle content digest could not be persisted", err)
		return
	}
	pendingDep.ContentDigest = digest
	pendingDep.Status = db.DeploymentPending

	prestartPlan, err := s.planPrestartSchedules(app, manifest, digest, bundleDir)
	if err != nil {
		s.failDeployment(pendingDep.ID, "")
		writeInternal(w, r, "plan schedule convergence", err)
		return
	}
	placeholdersCommitted := false
	defer func() {
		if !placeholdersCommitted {
			s.removePrestartPlaceholders(prestartPlan)
		}
	}()
	var releaseProducerGates func()
	if s.jobs != nil && len(prestartPlan.gateIDs) > 0 {
		releaseProducerGates = s.jobs.AcquireProducerGates(prestartPlan.gateIDs)
		defer releaseProducerGates()
	}
	if err := s.revalidatePrestartPlan(prestartPlan, digest); err != nil {
		s.failDeployment(pendingDep.ID, "")
		writeInternal(w, r, "revalidate schedule convergence", err)
		return
	}
	if len(prestartPlan.producers) > 0 && s.jobs == nil {
		s.failDeployment(pendingDep.ID, "")
		writeError(w, http.StatusServiceUnavailable, "deploy-triggered producer runner unavailable")
		return
	}

	currentIsolation, policyErr := s.servingIsolation(app)
	if policyErr != nil {
		s.failDeployment(pendingDep.ID, "")
		writeInternal(w, r, "inspect serving policy", policyErr)
		return
	}
	targetIsolation := deploy.ResolveWorkerIsolation(app.WorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation)
	if manifest != nil && manifest.App.Worker != nil && manifest.App.Worker.Isolation != nil {
		targetIsolation = *manifest.App.Worker.Isolation
	}
	activeRows, err := s.store.ListReplicas(app.ID)
	if err != nil {
		s.failDeployment(pendingDep.ID, "current replica state could not be inspected")
		writeInternal(w, r, "inspect current replica state", err)
		return
	}
	durableGenerationRows, err := s.store.ListDeploymentReplicas(app.ID)
	if err != nil {
		s.failDeployment(pendingDep.ID, "generation cleanup state could not be inspected")
		writeInternal(w, r, "inspect generation cleanup state", err)
		return
	}
	activeProcessPresent := s.manager != nil && s.manager.HasRunning(slug)
	activeRoutePresent := s.proxy != nil && s.proxy.PoolHasAny(slug)
	durableServingState := app.Status == "running" || app.Status == "degraded" || app.Status == "suspended"
	// Cluster peers may own the serving process and route, so a succeeded
	// deployment on a non-stopped clustered app is conservatively treated as
	// live even when this node has no local runtime entry.
	liveUpgrade := prevActive != nil && !keepDown &&
		(activeProcessPresent || activeRoutePresent || durableServingState || s.clustered)
	previousGrouped := currentIsolation == "grouped"
	// Elastic workers of the serving deployment keep ledger rows while they
	// run; those rows are not cleanup owed by an earlier version.
	previousElastic := previousGrouped || currentIsolation == "per_session"
	groupedHandoff := targetIsolation == "grouped"
	generationHandoff := liveUpgrade
	unsupportedReason := ""
	// The wait before the lock made this check without holding it, so a worker
	// can have lost its owner since. It is repeated here on the same terms,
	// whatever the app's state: a deploy that only prepares a stopped app still
	// clears the worker ledger before it publishes.
	cleanupPending := prevActive != nil && s.proxy != nil &&
		s.hasUnownedGenerationRows(r.Context(), slug, durableGenerationRows, prevActive.ID, previousElastic)
	if liveUpgrade {
		switch {
		case s.clustered:
			unsupportedReason = "parallel generation handoff is not yet supported in clustered mode"
		case s.proxy == nil || s.manager == nil:
			unsupportedReason = "parallel generation handoff is unavailable"
		case cleanupPending:
			unsupportedReason = "a previous generation still has pending process cleanup"
		case producerBarrierEntered || prestartPlan.deploymentRepairRequired || len(prestartPlan.producers) > 0:
			unsupportedReason = prestartPlan.downtimeReason(manifest, slug)
		case !supportedHandoffIsolation(currentIsolation) || !supportedHandoffIsolation(targetIsolation):
			unsupportedReason = fmt.Sprintf("worker isolation is %q (target: %q); parallel handoff supports grouped and multiplex isolation only", currentIsolation, targetIsolation)
		case manifest != nil && !s.manifestHandoffSafe(app, prevActive, manifest):
			// Manifest reconciliation has deliberate omitted-key reset semantics
			// (identity/privacy/access included). Multiplex and grouped handoffs
			// admit safe declaration changes with settings staged until cutover;
			// producer state is checked independently above.
			unsupportedReason = s.manifestHandoffReason(app, prevActive, manifest)
		}
		if unsupportedReason == "" {
			if previousGrouped || groupedHandoff {
				unsupportedReason = s.groupedHandoffRuntimeReason(app)
			}
			if unsupportedReason == "" && !previousGrouped && len(activeRows) == 0 {
				unsupportedReason = "the current generation has no durable replica identities"
			} else if unsupportedReason == "" && !previousGrouped {
				for _, replica := range activeRows {
					if replica.Provider != "" && replica.Provider != "native" {
						unsupportedReason = fmt.Sprintf("the current generation uses provider %q; v1 handoff supports native replicas only", replica.Provider)
						break
					}
				}
			}
		}
	}
	var capacityBlock *activation.CapacityError
	capacityRefused := false
	var releaseGenerationLaunch func()
	if generationHandoff && unsupportedReason == "" {
		// Hold the host-wide launch reservation from the final capacity sample
		// through candidate boot so two apps cannot both admit the same memory.
		releaseGenerationLaunch = s.manager.AcquireLaunchReservation()
		defer releaseGenerationLaunch()
		projected := *app
		if manifest != nil {
			projected = *projectHandoffApp(app, manifest.App)
		}
		if manifest != nil && manifest.App.Replicas != nil {
			projected.Replicas = *manifest.App.Replicas
		}
		if groupedHandoff {
			projected.Replicas = groupedCandidateWorkers(&projected)
		}
		if capacityErr := s.generationHandoffCapacityCheck(&projected); capacityErr != nil {
			unsupportedReason = capacityErr.Error()
			capacityRefused = true
			errors.As(capacityErr, &capacityBlock)
		}
	}
	// Admission above is advisory until preparation finishes. Release the
	// host launch gate while building; reserve again immediately before boot.
	if releaseGenerationLaunch != nil {
		releaseGenerationLaunch()
	}
	generationHandoff = generationHandoff && unsupportedReason == ""
	groupedHandoff = groupedHandoff && generationHandoff
	if !generationHandoff && releaseGenerationLaunch != nil {
		releaseGenerationLaunch()
	}
	allowDowntime := r.Header.Get("X-ShinyHub-Allow-Downtime") == "1"
	// Consent to downtime protects connected sessions. An app nobody is
	// connected to has none to lose, so its stop-first deploy needs no consent.
	// Refusals that protect something other than sessions stay in force: a
	// capacity refusal is the host declining the update and has its own wait
	// and retry state; an open producer barrier, a pending producer repair, or a
	// running or unrepaired schedule writer means shared data is not known to
	// be safe to publish; and another cluster node may hold sessions this proxy
	// cannot see. A previous generation whose processes are not confirmed
	// stopped has cleanup that an idle routing table says nothing about. An
	// app marked stopped that still has a live process is an inconsistent
	// state and keeps the explicit decision.
	idleStopFirst := liveUpgrade && !generationHandoff && !allowDowntime &&
		!s.clustered && !capacityRefused && !cleanupPending && app.Status != "stopped" &&
		!producerBarrierEntered && !prestartPlan.deploymentRepairRequired &&
		s.proxy != nil
	// inUse is why consent is still needed when sessions are the only thing
	// in the way. It stays empty when another refusal applies, so the caller
	// is never told that waiting for visitors to leave would be enough.
	inUse := ""
	// predecessorRetiring is set when the ledger still lists a previous version
	// that had a retirement owner when it was read. That version can lose its
	// route before the draining check below while its process is still being
	// stopped, so its ledger rows count as a version still retiring. It clears
	// by itself: it is answered as a wait whether or not the caller consented
	// to downtime, and never as a request for consent.
	predecessorRetiring := liveUpgrade && !generationHandoff && !cleanupPending && s.proxy != nil &&
		hasBlockingGenerationRows(durableGenerationRows, prevActive.ID, previousElastic)
	if predecessorRetiring {
		idleStopFirst = false
	}
	if idleStopFirst {
		// An unreadable answer is treated as uncertain data. This is settled
		// before sessions are counted, so uncertain data is never reported as
		// an app that only needs its visitors to leave.
		uncertain, err := s.store.AppDataCompatibilityQuarantined(app.ID)
		idleStopFirst = err == nil && !uncertain
		switch {
		case err != nil:
			unsupportedReason += "; the state of this app's schedule writers could not be read, so its shared data is not known to be safe"
		case uncertain:
			unsupportedReason += "; a schedule writer for this app is running or was left unrepaired, so its shared data is not known to be safe"
		}
	}
	if idleStopFirst {
		inUse = s.proxy.PoolInUse(slug, idleStopFirstQuiet)
		idleStopFirst = inUse == ""
	}
	mustDrain := predecessorRetiring || cleanupPending ||
		!generationHandoff && s.proxy != nil && (s.proxy.HasDrainingGeneration(slug) || s.proxy.HasRelaySessions(slug, 0))
	if liveUpgrade && !generationHandoff && !allowDowntime && !idleStopFirst {
		if s.metrics != nil {
			s.metrics.RecordGenerationHandoff("deferred")
		}
		if capacityBlock != nil {
			if err := s.recordCapacityBlock(pendingDep.ID, capacityBlock); err != nil {
				writeInternal(w, r, "could not persist capacity refusal; inspect server logs before retrying", err)
				return
			}
			w.Header().Set("X-ShinyHub-Conflict", "generation-handoff-deferred")
			writeCapacityConflict(w, capacityBlock)
			return
		}
		// Consent cannot replace a version that is still draining, so that
		// case is answered as a wait and never as a request for the flag.
		if !mustDrain {
			s.deferStopFirst(w, pendingDep.ID, unsupportedReason, inUse)
			return
		}
	}
	if mustDrain {
		reason := "stop-first deploy cannot replace independently draining generations"
		message := "working versions preserved: a stop-first deploy must wait for all previous generations to retire"
		if cleanupPending {
			// A worker left without an owner after the wait above is held
			// back here the same way the wait holds it: retry once it stops.
			reason = "a previous generation still has pending process cleanup"
			message = "working version preserved: " + reason + "; retry once its processes have stopped"
		}
		s.failDeployment(pendingDep.ID, reason)
		// Nothing changed under the caller and a later retry succeeds, so this
		// carries the deferral marker: without it a client reads the 409 as a
		// revision race and tells the operator to re-plan.
		markGenerationRetiring(w)
		writeError(w, http.StatusConflict, message)
		return
	}
	if liveUpgrade && !generationHandoff && !idleStopFirst {
		if s.metrics != nil {
			s.metrics.RecordGenerationHandoff("explicit_downtime")
		}
		slog.Warn("deploy: explicit stop-first deployment permitted", "slug", slug, "reason", unsupportedReason)
	}
	drainingRowsStaged := false
	if generationHandoff {
		// Draining grouped workers on a tier without durable identity may
		// outlive the server's knowledge of them; record that before the
		// handoff. Native workers are recorded before they execute, so a
		// native handoff leaves no marker.
		if _, native := s.manager.RuntimeForTier(s.elasticSpawnTier()).(*process.NativeRuntime); groupedHandoff && !native {
			if err := s.store.MarkElasticOrphanRisk(app.ID); err != nil {
				s.failDeployment(pendingDep.ID, "persist grouped worker lifetime fence")
				writeInternal(w, r, "persist grouped worker lifetime fence", err)
				return
			}
		}
		if err := s.recordServingIsolation(app, prevActive); err != nil {
			s.failDeployment(pendingDep.ID, err.Error())
			writeError(w, http.StatusConflict, "working version preserved: "+err.Error())
			return
		}
		if err := s.persistDrainingGeneration(app, prevActive); err != nil {
			s.failDeployment(pendingDep.ID, "record current generation before handoff: "+err.Error())
			writeError(w, http.StatusConflict, "working version preserved: current generation could not be recorded safely")
			return
		}
		drainingRowsStaged = true
		defer func() {
			// Fixed replicas retain their legacy projection on failure. Grouped
			// workers have no such projection, so keep their active identities.
			if drainingRowsStaged && !previousGrouped {
				if err := s.store.DeleteDeploymentReplicas(prevActive.ID); err != nil {
					slog.Warn("deploy: staged generation ledger copy could not be cleared; the next confirmed stop clears it",
						"slug", slug, "deployment_id", prevActive.ID, "err", err)
				}
			}
		}()
		if activeGeneration, activeErr := s.store.GetActiveDeploymentGeneration(app.ID); activeErr == nil {
			s.proxy.SetGenerationActivationToken(slug, activeGeneration.DeploymentID, activeGeneration.ActivationToken)
		}
	}
	// Admission is complete. Clear intentional downtime before the first
	// runtime mutation; refused, untouched attempts above preserve it.
	if !keepDown && app.Status == "stopped" {
		if err := s.store.ClearAppOperatorStopIntent(app.ID); err != nil {
			s.failDeployment(pendingDep.ID, "")
			writeInternal(w, r, "record activation intent", err)
			return
		}
	}
	if idleStopFirst {
		// The idle sample above is advisory. Removing the route only if the pool
		// is still idle makes the decision atomic with the first runtime
		// mutation: a session that connected in between keeps its backend.
		if s.beforeIdleDeregister != nil {
			s.beforeIdleDeregister(slug)
		}
		if inUse := s.proxy.DeregisterIfIdle(slug, idleStopFirstQuiet); inUse != "" {
			if s.metrics != nil {
				s.metrics.RecordGenerationHandoff("deferred")
			}
			s.deferStopFirst(w, pendingDep.ID, unsupportedReason, inUse+", seen while the deployment was being admitted")
			return
		}
		if s.metrics != nil {
			s.metrics.RecordGenerationHandoff("idle_stop_first")
		}
		slog.Info("deploy: stop-first deployment of an app with no connected session", "slug", slug, "reason", unsupportedReason)
	} else if !generationHandoff && s.proxy != nil {
		s.proxy.Deregister(slug)
	}
	// Deregister removes all proxy-local generation metadata. Install the
	// candidate token afterwards (and for first deploys) so every page served by
	// the new pool can later distinguish itself from the next active version.
	if s.proxy != nil {
		s.proxy.SetGenerationActivationToken(slug, pendingDep.ID, pendingDep.ActivationToken)
	}
	// A producer may mutate data that old consumers have mapped or are still
	// reading. Do not cross that publication boundary until every old process is
	// observed dead. ErrReplicaNotFound is the expected first-deploy case.
	if !generationHandoff {
		if err := s.confirmAppConsumersStopped(app); err != nil {
			const consumersReason = "existing consumers could not be confirmed stopped before data publication"
			s.failDeployment(pendingDep.ID, consumersReason)
			_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{PreserveRecoveryIntent: keepHibernated, Slug: slug, Status: "failed", LastError: consumersReason})
			writeError(w, http.StatusConflict, "existing consumers could not be confirmed stopped; no producer was run")
			return
		}
	}

	// Snapshot the pre-manifest [app] settings. If Phase A applies manifest
	// changes but the new pool then fails to start, restorePreviousPool brings
	// the OLD bundle back; the persisted settings (replicas / max_sessions /
	// hibernate) must be reverted to match it, otherwise the running old
	// bundle is governed by the new bundle's intended settings.
	preManifestApp := *app
	manifestApplied := false

	// Phase A: apply [app] manifest settings atomically before starting the new
	// pool. Handoff admission proved these settings already match; otherwise
	// manager.Stop ran so no process holds a replica index that may be pruned.
	// Validation already passed above; any error here is a
	// storage failure that leaves the app in an inconsistent state — mark it
	// degraded so the operator notices.
	var manifestSummary ManifestApplied
	if manifest != nil {
		// applyManifestAppSettings reconciles identity_headers unconditionally
		// (even when manifest.App.IsZero()) so that removing the key from the
		// manifest reverts the column to NULL. The other fields (hibernate,
		// replicas, max_sessions) keep declared-only semantics inside the
		// function; IsZero manifests produce no DB writes for those fields and
		// no audit event.
		if err := func() error {
			if generationHandoff {
				app = projectHandoffApp(app, manifest.App)
				return nil
			}
			return s.applyManifestAppSettings(r, app, manifest.App)
		}(); err != nil {
			slog.Error("manifest [app] apply failed", "slug", slug, "err", err)
			s.failDeployment(pendingDep.ID, "")
			if producerBarrierEntered {
				_ = s.manager.Stop(slug)
			} else if !generationHandoff {
				s.restoreAfterFailedDeploy(r, slug, app, prevActive, keepDown, keepHibernated, fmt.Sprintf("manifest apply failed: %v", err))
			}
			writeInternal(w, r, "manifest apply failed", err)
			return
		}
		manifestApplied = !generationHandoff
		manifestSummary.App = manifestAppliedSummary(manifest.App)
		manifestSummary.Warnings = append(manifestSummary.Warnings, manifest.OnFailureDefaultNotes()...)
		// Read from preManifestApp, not the post-Phase-A refresh below: this
		// must reflect whether an image was uploaded BEFORE this deploy, and
		// the refresh could in principle observe a value the manifest write
		// itself just changed.
		manifestSummary.IconShadowedUpload = manifest.App.Icon != nil &&
			*manifest.App.Icon != "" && preManifestApp.IconMime != ""
		// Refresh so deploy.Run sees the updated replicas / max_sessions.
		if fresh, ferr := s.store.GetAppBySlug(slug); !generationHandoff && ferr == nil {
			app = fresh
		}
		// A manifest that declares a keep-warm floor or the isolation mode
		// may have just produced a floor that elastic isolation ignores. The
		// check runs against the refreshed row so it sees the manifest's
		// value combined with whatever the other knob already held, and it
		// is scoped to manifests that touch one of the two so an unrelated
		// redeploy does not repeat the advisory forever.
		if manifest.App.MinWarmReplicas != nil || (manifest.App.Worker != nil && manifest.App.Worker.Isolation != nil) {
			iso := config.WorkerIsolationMode(deploy.ResolveWorkerIsolation(app.WorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation))
			if warn := config.MinWarmReplicasInertWarning(app.MinWarmReplicas, iso); warn != "" {
				manifestSummary.Warnings = append(manifestSummary.Warnings, warn)
			}
		}
	}

	if generationHandoff {
		desired := make([]*db.Schedule, 0, len(prestartPlan.candidates))
		for _, candidate := range prestartPlan.candidates {
			desired = append(desired, candidate)
		}
		sort.Slice(desired, func(i, j int) bool { return desired[i].Name < desired[j].Name })
		if err := s.store.StageHandoffSettings(pendingDep.ID, &preManifestApp, app, prestartPlan.previousDeclarations, desired); err != nil {
			s.failDeployment(pendingDep.ID, err.Error())
			writeInternal(w, r, "stage handoff configuration", err)
			return
		}
	}
	deployDefaultMem, deployDefaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	deployResponse := newDeployResponder(w, r)
	if liveUpgrade && !generationHandoff {
		if idleStopFirst {
			deployResponse.event(deployevent.Phase("handoff", deployevent.StatusCompleted, "Stop-first deployment, no session was connected: "+unsupportedReason))
		} else {
			deployResponse.event(deployevent.Phase("handoff", deployevent.StatusWarning, "Stop-first deployment: "+unsupportedReason))
		}
	}
	if generationHandoff {
		deployResponse.event(deployevent.Phase("handoff", deployevent.StatusStarted, "Preparing the new version while the current version stays available"))
	}
	deployParams := s.withTierPlacement(deploy.Params{
		Slug:                  slug,
		BundleDir:             bundleDir,
		Replicas:              app.Replicas,
		Manager:               s.manager,
		Proxy:                 s.proxy,
		MemoryLimitMB:         deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, deployDefaultMem),
		CPUQuotaPercent:       deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, deployDefaultCPU),
		MaxSessionsPerReplica: deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica),
		IdentityHeaders:       deploy.ResolveIdentityHeaders(app.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled()),
		ContentDigest:         digest,
		DeploymentID:          pendingDep.ID,
		AppVersion:            version,
		GenerationScoped:      generationHandoff,
		GroupedHandoff:        groupedHandoff,
		LaunchReservationHeld: false,
		// An app staying down is built and validated but not booted, so a broken
		// bundle is still rejected here rather than at start time.
		PrepareOnly:       keepDown,
		PreparationIntent: deploy.PrepareKeepStopped,
		Progress:          deployResponse.event,
	}, app)
	if keepHibernated {
		deployParams.PreparationIntent = deploy.PrepareKeepHibernated
	}
	if groupedHandoff {
		floor, floorErr := s.generationSlotFloor(app)
		if floorErr != nil {
			s.failDeployment(pendingDep.ID, "")
			writeInternal(w, r, "inspect grouped slot identities", floorErr)
			return
		}
		deployParams.GroupedSlotFloor = floor
	}
	deployParams.GuardUntilAcknowledged = true
	var generationStarts atomic.Int32
	targetGenerationStarts := app.Replicas
	if groupedHandoff {
		targetGenerationStarts = 1
	}
	deployParams.ReplicaStarted = func(result deploy.Result) error {
		if generationHandoff {
			err := s.persistStartingGenerationReplica(app, pendingDep, result)
			if generationStarts.Add(1) == int32(targetGenerationStarts) {
				releaseGenerationLaunch()
			}
			return err
		}
		return s.persistStartingDeploymentReplica(app, pendingDep, result)
	}
	// The prepared and activate copies below derive from deployParams, so both
	// runs parent their phase spans under this request.
	deployParams = s.traceDeploy(r.Context(), deployParams)
	var result *deploy.PoolResult
	// Any schedule gate requires split prepare/activate. Even a producer that is
	// satisfied now can be invalidated by a writer admitted on a retiring server;
	// activation therefore revalidates after acquiring the cross-process
	// publication fence and may need to republish before consumer startup.
	needsPreactivationConfig := generationHandoff || prestartPlan.deploymentRepairRequired || len(prestartPlan.gateIDs) > 0 || (manifest != nil && len(manifest.Schedules) > 0)
	if needsPreactivationConfig {
		prepared := deployParams
		prepared.PrepareOnly = true
		prepared.PreparationIntent = deploy.PrepareActivateNext
		if generationHandoff {
			prepared.PreparationIntent = deploy.PrepareWhileServing
		} else if keepDown {
			prepared.PreparationIntent = deployParams.PreparationIntent
		}
		result, err = s.deployRun(prepared)
		if err == nil && len(prestartPlan.producers) > 0 {
			// Fail a producer whose environment cannot be built while the
			// failure path still restores the previous release: past the
			// barrier its failure quarantines the app.
			var warnings []string
			warnings, err = s.checkCandidateProducerEnvironments(r.Context(), prestartPlan.producers, app, pendingDep, deployResponse.event)
			manifestSummary.Warnings = append(manifestSummary.Warnings, warnings...)
		}
		if err == nil && len(prestartPlan.producers) > 0 {
			// Commit the crash-recovery fence before admitting any producer. A hard
			// process loss from this point must quarantine the app rather than boot
			// the previous consumer against potentially replaced shared data.
			if markErr := s.store.MarkDeploymentProducerBarrierEntered(pendingDep.ID); markErr != nil {
				err = fmt.Errorf("record pre-start producer barrier: %w", markErr)
			} else {
				producerBarrierEntered = true
			}
		}
		if err == nil {
			for _, producer := range prestartPlan.producers {
				if _, runErr := s.jobs.RunCandidateProducerLocked(producer, app, pendingDep); runErr != nil {
					err = fmt.Errorf("pre-start producer %q: %w", producer.Name, runErr)
					break
				}
			}
			if err == nil && len(prestartPlan.producers) > 0 {
				prestartPlan.deploymentRepairComplete = true
			}
		}
		if err == nil && !generationHandoff && ((manifest != nil && len(manifest.Schedules) > 0) || len(prestartPlan.retirements) > 0 || len(prestartPlan.ownershipClaims) > 0) {
			if err == nil {
				deployResponse.event(deployevent.Phase("configuration", deployevent.StatusStarted, "Applying manifest configuration"))
				targetDeployment := &db.Deployment{
					ID: pendingDep.ID, AppID: app.ID, Version: version, BundleDir: bundleDir,
					Status: db.DeploymentPending, ContentDigest: digest,
				}
				var specs []deploy.ScheduleSpec
				if manifest != nil {
					specs = manifest.Schedules
				}
				manifestSummary.Schedules, err = s.applyManifestScheduleReconciliation(r, app, targetDeployment, specs, prestartPlan.retirements, prestartPlan.ownershipClaims, prestartPlan.placeholder)
				if err != nil {
					err = fmt.Errorf("manifest schedule apply: %w", err)
				} else {
					placeholdersCommitted = true
				}
			}
		}
		if err == nil && !generationHandoff {
			if snapshotErr := s.store.RecordDeploymentScheduleSnapshot(pendingDep.ID, app.ID); snapshotErr != nil {
				err = fmt.Errorf("record deployment schedule snapshot: %w", snapshotErr)
			}
		}
		if err == nil {
			releaseConsumerBoot, convergenceErr := s.convergePrestartAndFenceConsumer(
				prestartPlan, digest, app, pendingDep, &producerBarrierEntered, !generationHandoff,
			)
			if convergenceErr != nil {
				err = convergenceErr
			} else if keepDown {
				// Keep compatible data fenced through promotion even without a
				// consumer boot. A concurrent writer must not re-quarantine the app
				// between this proof and restoring its sleeping lifecycle intent.
				defer releaseConsumerBoot()
			} else {
				defer releaseConsumerBoot()
				if generationHandoff {
					releaseGenerationLaunch = s.manager.AcquireLaunchReservation()
					defer releaseGenerationLaunch()
					projected := *app
					if groupedHandoff {
						projected.Replicas = groupedCandidateWorkers(&projected)
					}
					if capacityErr := s.generationHandoffCapacityCheck(&projected); capacityErr != nil {
						releaseGenerationLaunch()
						err = capacityErr
					}
				}
				activate := deployParams
				activate.Preparation = deploy.PrepareSkip
				activate.PrepareOnly = false
				activate.LaunchReservationHeld = generationHandoff
				var activated *deploy.PoolResult
				if err == nil {
					activated, err = s.deployRun(activate)
				}
				if err == nil {
					activated.HooksDeclared = result.HooksDeclared
					activated.HooksRun = result.HooksRun
					activated.HooksSkipped = result.HooksSkipped
					result = activated
				}
			}
		}
	} else {
		if err = s.store.RecordDeploymentScheduleSnapshot(pendingDep.ID, app.ID); err == nil {
			if !keepDown {
				releaseConsumerBoot, gateErr := s.acquireConsumerBootGate(app.ID)
				if gateErr != nil {
					err = fmt.Errorf("acquire consumer publication fence: %w", gateErr)
				} else {
					defer releaseConsumerBoot()
				}
			}
			if err == nil {
				result, err = s.deployRun(deployParams)
			}
		} else {
			err = fmt.Errorf("record deployment schedule snapshot: %w", err)
		}
	}
	if err != nil {
		if generationHandoff {
			if s.metrics != nil {
				s.metrics.RecordGenerationHandoff("candidate_failure")
			}
			s.stopAndForgetCandidate(slug, pendingDep.ID)
		}
		declarationRestoreErr := s.restorePrestartDeclarations(prestartPlan, app)
		if declarationRestoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore previous schedule declarations: %w", declarationRestoreErr))
		}
		reason := deployFailureMessage(err)
		var lateCapacity *activation.CapacityError
		preservedCapacityBlock := generationHandoff && !producerBarrierEntered && declarationRestoreErr == nil && errors.As(err, &lateCapacity)
		if preservedCapacityBlock {
			reason = capacityFailureReason(lateCapacity)
		}
		// diagnostic is apps.last_error: the raw boot error plus the tail of the
		// app's own log, not deployFailureMessage's generic classification text.
		// deployments.failure_reason (reason, above) is a separate column the
		// failed-first-deploy Overview box does not read.
		diagnostic := s.deployFailureDiagnostic(slug, err)
		kind := deployfail.Classify(err)
		if kind == deployfail.Capacity && !preservedCapacityBlock {
			kind = deployfail.ServerError
		}
		slog.Error("deploy_run_failed", "slug", slug, "err", err)
		if producerBarrierEntered {
			quarantineStatus := "failed"
			if keepDown && !keepHibernated {
				quarantineStatus = "stopped"
			}
			if qerr := s.store.QuarantineAndFailDeploymentWithAppStatus(pendingDep.ID, reason, diagnostic, quarantineStatus, s.auditParams(r, "app_status_changed", "app", slug, "")); qerr != nil {
				// Leave the row pending. Pending deployment admission is itself a
				// durable fail-closed fence, and startup retries atomic quarantine.
				slog.Error("deploy: persist compatibility quarantine; leaving deployment pending", "slug", slug, "err", qerr)
			}
		} else if preservedCapacityBlock {
			if persistErr := s.recordCapacityBlock(pendingDep.ID, lateCapacity); persistErr != nil {
				preservedCapacityBlock = false
				reason = "could not persist capacity refusal; inspect server logs before retrying"
				kind = deployfail.ServerError
			}
		} else {
			s.failDeployment(pendingDep.ID, reason)
			if declarationRestoreErr != nil {
				_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{PreserveRecoveryIntent: keepHibernated, Slug: slug, Status: "failed", LastError: diagnostic})
			}
		}
		// Revert manifest [app] settings so the restored old pool runs under
		// the settings it was deployed with, not the failed bundle's.
		if manifestApplied {
			if _, rerr := s.store.PatchAppSettings(db.PatchAppSettingsParams{
				Slug:                         slug,
				SetHibernate:                 true,
				HibernateMinutes:             preManifestApp.HibernateTimeoutMinutes,
				SetReplicas:                  true,
				Replicas:                     preManifestApp.Replicas,
				SetMaxSessions:               true,
				MaxSessions:                  preManifestApp.MaxSessionsPerReplica,
				SetMemoryLimitMB:             true,
				MemoryLimitMB:                preManifestApp.MemoryLimitMB,
				SetCPUQuotaPercent:           true,
				CPUQuotaPercent:              preManifestApp.CPUQuotaPercent,
				SetWorkerIsolation:           true,
				WorkerIsolation:              preManifestApp.WorkerIsolation,
				SetWorkerGroupedSize:         true,
				WorkerGroupedSize:            preManifestApp.WorkerGroupedSize,
				SetWorkerMaxWorkers:          true,
				WorkerMaxWorkers:             preManifestApp.WorkerMaxWorkers,
				SetWorkerWarmSpares:          true,
				WorkerWarmSpares:             preManifestApp.WorkerWarmSpares,
				SetWorkerMaxSessionLifetime:  true,
				WorkerMaxSessionLifetimeSecs: preManifestApp.WorkerMaxSessionLifetimeSecs,
			}); rerr != nil {
				slog.Error("deploy: revert manifest [app] settings after failed deploy", "slug", slug, "err", rerr)
			}
			if s.proxy != nil {
				s.proxy.SetPoolCap(slug,
					deploy.ResolveMaxSessionsPerReplica(preManifestApp.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica))
				// Restore the pre-manifest pool mode so a revert brings the proxy
				// back to the mode the old pool was running under.
				s.proxy.SetPoolMode(slug,
					config.WorkerIsolationMode(deploy.ResolveWorkerIsolation(preManifestApp.WorkerIsolation, s.cfg.Runtime.DefaultWorkerIsolation)),
					preManifestApp.WorkerGroupedSize, preManifestApp.WorkerMaxWorkers)
				s.proxy.SetPoolWarmSpares(slug, preManifestApp.WorkerWarmSpares)
			}
			if _, rerr := s.store.ApplyAppManifestSettings(db.ApplyAppManifestSettingsParams{
				AppID: preManifestApp.ID, Slug: slug,
				SetIdentityHeaders: true, IdentityHeaders: preManifestApp.IdentityHeaders,
				SetUsageIdentityMode: true, UsageIdentityMode: preManifestApp.UsageIdentityMode,
				// Restore the pre-manifest autoscale policy. Unconditional like
				// identity_headers: a no-op when the failed manifest declared no
				// autoscale (writes back the same values), correct when it did.
				SetAutoscale:         true,
				AutoscaleEnabled:     preManifestApp.AutoscaleEnabled,
				AutoscaleMinReplicas: preManifestApp.AutoscaleMinReplicas,
				AutoscaleMaxReplicas: preManifestApp.AutoscaleMaxReplicas,
				AutoscaleTarget:      preManifestApp.AutoscaleTarget,
				// Restore the pre-manifest render pacing. Unconditional like
				// identity_headers/autoscale: a no-op when the failed manifest
				// declared no render_seconds, correct when it did.
				SetRenderSeconds: true,
				RenderSeconds:    preManifestApp.RenderSeconds,
			}); rerr != nil {
				slog.Error("deploy: revert identity_headers after failed deploy", "slug", slug, "err", rerr)
			} else if s.usagePolicy != nil {
				override := ""
				if preManifestApp.UsageIdentityMode != nil {
					override = *preManifestApp.UsageIdentityMode
				}
				if _, perr := s.usagePolicy.ApplyCommittedAppPolicy(s.store, preManifestApp.ID, slug, override); perr != nil {
					slog.Error("deploy: reconcile restored usage privacy policy", "slug", slug, "err", perr)
				}
			}
			if s.proxy != nil {
				s.proxy.SetPoolIdentityHeaders(slug,
					deploy.ResolveIdentityHeaders(preManifestApp.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled()))
				// Restore the pre-manifest render pacing on the live pool so the
				// rolled-back bundle is governed by its own pacing, not the
				// failed manifest's.
				s.proxy.ApplyRenderPacing(slug, preManifestApp.RenderSeconds)
			}
		}
		recoveryMessage := "Recovery finished"
		if producerBarrierEntered || declarationRestoreErr != nil {
			// A producer may have replaced shared data. Restoring the previous
			// consumer would recreate code/data skew.
			// Fail closed with no serving replicas and require a corrected deploy.
			_ = s.manager.Stop(slug)
			recoveryMessage = "App left stopped because data or schedule-declaration compatibility could not be proven"
		} else if generationHandoff {
			recoveryMessage = "Previous deployment remained available"
		} else {
			deployResponse.event(deployevent.Phase("recovery", deployevent.StatusStarted, "Restoring the previous deployment"))
			s.restoreAfterFailedDeploy(r, slug, &preManifestApp, prevActive, keepDown, keepHibernated, diagnostic)
			if recovered, rerr := s.store.GetAppBySlug(slug); rerr == nil {
				switch recovered.Status {
				case "running":
					recoveryMessage = "Previous deployment restored and running"
				case "stopped":
					recoveryMessage = "App remains safely stopped"
				case "failed":
					if keepDown && keepHibernated {
						recoveryMessage = "App remains quarantined; sleeping intent is preserved for a corrective deploy"
					} else {
						recoveryMessage = "Previous deployment could not be fully restored; app is failed"
					}
				case "degraded", "crashed":
					recoveryMessage = "Previous deployment could not be fully restored; app is " + recovered.Status
				}
			}
		}
		deployResponse.event(deployevent.Phase("recovery", deployevent.StatusCompleted, recoveryMessage))
		s.recordDeploy("failure")
		if preservedCapacityBlock {
			if deployResponse.stream {
				deployResponse.capacityFailure(lateCapacity)
			} else {
				w.Header().Set("X-ShinyHub-Conflict", "generation-handoff-deferred")
				writeCapacityConflict(w, lateCapacity)
			}
		} else {
			deployResponse.fail(http.StatusInternalServerError, reason, kind, "deploy")
		}
		return
	}
	// The pool is now serving the new bundle; from here onwards the on-disk
	// artefacts must survive any subsequent error so a follow-up rollback or
	// recovery still has the directory to point at.
	keepFiles = true
	deployResponse.event(deployevent.Phase("commit", deployevent.StatusStarted, "Recording the new deployment"))

	var replicaPersistenceErr error
	if groupedHandoff {
		publication, _ := s.store.GetAppDataPublication(app.ID)
		for _, rep := range result.Replicas {
			var generation int64
			if publication != nil {
				generation = publication.Generation
			}
			pid, port := rep.PID, rep.Port
			if err := s.store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{AppID: app.ID, DeploymentID: pendingDep.ID, Index: rep.Index, PID: &pid, Port: &port, Status: "running", Provider: rep.Provider, Tier: rep.Tier, EndpointURL: rep.EndpointURL, WorkerID: rep.WorkerID, DataGeneration: generation, StartupPeakRSSBytes: rep.StartupPeakRSSBytes}); err != nil {
				s.stopAndForgetCandidate(slug, pendingDep.ID)
				s.failDeployment(pendingDep.ID, err.Error())
				deployResponse.fail(http.StatusInternalServerError, "candidate identity could not be recorded; working version preserved", "", "commit")
				return
			}
		}
	}
	if !generationHandoff {
		replicaPersistenceErr = s.persistDeployedPool(app, pendingDep, result)
	}
	if replicaPersistenceErr != nil {
		reason := "deployment consumer provenance could not be persisted: " + replicaPersistenceErr.Error()
		_ = s.manager.Stop(slug)
		if s.proxy != nil {
			s.proxy.Deregister(slug)
		}
		if producerBarrierEntered {
			if qerr := s.store.QuarantineAndFailDeployment(pendingDep.ID, reason, s.auditParams(r, "app_status_changed", "app", slug, "")); qerr != nil {
				slog.Error("deploy: quarantine after replica provenance failure", "slug", slug, "err", qerr)
			}
		} else {
			s.failDeployment(pendingDep.ID, reason)
			failedStatus := "stopped"
			if keepHibernated {
				failedStatus = "failed"
			}
			_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{PreserveRecoveryIntent: keepHibernated, Slug: slug, Status: failedStatus, LastError: reason})
		}
		s.recordDeploy("failure")
		deployResponse.fail(http.StatusInternalServerError, reason, "", "commit")
		return
	}
	// Persist indices that failed to boot as crashed (no PID/port) so the
	// watchdog reconciles the pool back up to the desired replica count
	// instead of leaving the app silently under-replicated.
	for _, idx := range result.Failed {
		if err := s.store.UpsertReplica(db.UpsertReplicaParams{
			AppID:  app.ID,
			Index:  idx,
			Status: "crashed",
		}); err != nil {
			slog.Error("deploy_upsert_failed_replica", "slug", slug, "index", idx, "err", err)
		}
	}

	// The deploy counter is soft state. Durable promotion below controls the
	// bundle selected by restart/wake/schedule paths and must succeed before
	// lifecycle recovery intent can be cleared.

	if err := s.store.IncrementDeployCount(slug); err != nil {
		slog.Error("deploy: increment deploy_count failed; bundle is deployed", "slug", slug, "err", err)
	}

	var deployWarning string
	deploymentPromoted := false

	if generationHandoff {
		// deploy.handoff covers the cutover from validation through proxy
		// publication; every failed cutover ends it with its cause.
		endHandoff := s.phase(r.Context(), "deploy.handoff")
		// The manager performs the final all-replicas-running validation before
		// any durable or proxy publication. A candidate that died after readiness
		// therefore cannot become the authority on a later restart.
		managerBefore := s.manager.CapturePoolSelection(slug)
		_, activateErr := s.activateDeployManagerGeneration(app, pendingDep.ID, prevActive.ID, result, groupedHandoff)
		managerSelected := s.manager.CapturePoolSelection(slug)
		if activateErr != nil {
			endHandoff(activateErr)
			s.failDeployment(pendingDep.ID, "candidate failed final activation validation: "+activateErr.Error())
			s.stopAndForgetCandidate(slug, pendingDep.ID)
			if s.metrics != nil {
				s.metrics.RecordGenerationHandoff("candidate_failure")
			}
			s.recordDeploy("failure")
			deployResponse.fail(http.StatusInternalServerError, "new version became unavailable before cutover; working version preserved", "", "readiness")
			return
		}

		defer s.reconcileHandoffPolicy(slug, app.ID)
		promoteErr := s.promoteDeployment(pendingDep.ID)
		if promoteErr != nil {
			// A database commit acknowledgement may be lost after the transaction
			// became durable. Re-read the authority before deciding which runtime
			// can be stopped; uncertainty always preserves both identity ledgers.
			active, activeErr := s.store.GetActiveDeploymentGeneration(app.ID)
			switch {
			case activeErr == nil && active.DeploymentID == pendingDep.ID:
				deploymentPromoted = true
				slog.Warn("deploy: promotion returned an error but durable candidate authority was confirmed",
					"slug", slug, "deployment_id", pendingDep.ID, "err", promoteErr)
			case activeErr == nil && active.DeploymentID != pendingDep.ID:
				if selectErr := s.manager.RestorePoolSelection(slug, managerSelected, managerBefore); selectErr != nil {
					drainingRowsStaged = false
					_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{PreserveRecoveryIntent: keepHibernated, Slug: slug, Status: "degraded"})
					slog.Error("deploy: promotion failed and manager rollback requires startup repair; preserving both generations",
						"slug", slug, "deployment_id", pendingDep.ID, "err", errors.Join(promoteErr, selectErr))
					endHandoff(errors.Join(promoteErr, selectErr))
					s.recordDeploy("failure")
					deployResponse.fail(http.StatusInternalServerError, "working route was preserved but runtime selection requires startup repair", "", "commit")
					return
				}
				s.failDeployment(pendingDep.ID, "new generation could not be published: "+promoteErr.Error())
				s.stopAndForgetCandidate(slug, pendingDep.ID)
				endHandoff(promoteErr)
				s.recordDeploy("failure")
				deployResponse.fail(http.StatusInternalServerError, "new version could not be recorded; working version preserved", "", "commit")
				return
			default:
				drainingRowsStaged = false
				_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{PreserveRecoveryIntent: keepHibernated, Slug: slug, Status: "degraded"})
				slog.Error("deploy: promotion outcome is ambiguous; preserving both generations",
					"slug", slug, "deployment_id", pendingDep.ID, "promote_err", promoteErr, "read_err", activeErr)
				endHandoff(errors.Join(promoteErr, activeErr))
				s.recordDeploy("failure")
				deployResponse.fail(http.StatusInternalServerError, "deployment commit outcome is uncertain; both versions were preserved for safe recovery", "", "commit")
				return
			}
		} else {
			deploymentPromoted = true
		}

		proxyPrevious, activateErr := s.activateProxyGeneration(slug, pendingDep.ID)
		if activateErr != nil {
			revertErr := s.store.RevertDeploymentActivation(pendingDep.ID, prevActive.ID, "proxy publication failed: "+activateErr.Error())
			var selectErr error
			if revertErr == nil {
				selectErr = s.manager.RestorePoolSelection(slug, managerSelected, managerBefore)
			}
			if revertErr == nil && selectErr == nil {
				deploymentPromoted = false
				s.stopAndForgetCandidate(slug, pendingDep.ID)
				endHandoff(activateErr)
				if s.metrics != nil {
					s.metrics.RecordGenerationHandoff("candidate_failure")
				}
				s.recordDeploy("failure")
				deployResponse.fail(http.StatusInternalServerError, "new version could not be published; working version preserved", "", "commit")
				return
			}
			// Reversion was not durably confirmed. The proxy still serves the old
			// route and both runtime ledgers remain for deterministic startup repair.
			drainingRowsStaged = false
			if s.metrics != nil {
				s.metrics.RecordGenerationHandoff("cutover_repair")
			}
			_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{PreserveRecoveryIntent: keepHibernated, Slug: slug, Status: "degraded"})
			slog.Error("deploy: proxy publication failed and compensation requires startup repair; preserving both generations",
				"slug", slug, "deployment_id", pendingDep.ID, "activate_err", activateErr,
				"revert_err", revertErr, "manager_select_err", selectErr)
			endHandoff(errors.Join(activateErr, revertErr, selectErr))
			s.recordDeploy("failure")
			deployResponse.fail(http.StatusInternalServerError, "working route was preserved but deployment cutover requires startup repair", "", "commit")
			return
		}
		for _, schedule := range prestartPlan.retirements {
			s.audit(r, "schedule_retire", "schedule", fmt.Sprintf("%d", schedule.ID), db.AuditDetail(map[string]any{"app": app.Slug, "name": schedule.Name}))
			manifestSummary.Schedules = append(manifestSummary.Schedules, ManifestScheduleResult{Name: schedule.Name, Action: "retired", ScheduleID: schedule.ID})
		}
		s.applyHandoffProxySettings(app)
		if manifest != nil && !manifest.App.IsZero() {
			s.audit(r, "update_app", "app", slug, manifestAppDetail(manifest.App))
		}
		placeholdersCommitted = true
		if schedules, reloadErr := s.store.ListSchedulesByApp(app.ID); reloadErr != nil {
			deployWarning = "deployment is serving but schedule reload requires reconciliation: " + reloadErr.Error()
		} else {
			for _, schedule := range schedules {
				if reloadErr := s.reloadScheduler(schedule.ID, slug, schedule.Name); reloadErr != nil {
					deployWarning = "deployment is serving but schedule reload requires reconciliation: " + reloadErr.Error()
				}
			}
		}
		// The candidate is now the durable and routed authority. Keep the old
		// generation ledger until its sessions drain and physical stop succeeds.
		drainingRowsStaged = false
		// Elastic workers retain their deployment ledger until confirmed stopped.
		if !groupedHandoff {
			if err := s.persistDeployedPool(app, pendingDep, result); err != nil {
				slog.Error("deploy: active generation projection will require reconciliation", "slug", slug, "err", err)
			} else {
				if err := s.store.DeleteDeploymentReplicas(pendingDep.ID); err != nil {
					slog.Warn("deploy: active generation ledger cleanup will retry",
						"slug", slug, "deployment_id", pendingDep.ID, "err", err)
					s.startGenerationLedgerCleanup(slug, pendingDep.ID)
				}
			}
		}
		if proxyPrevious != 0 {
			s.startGenerationRetirement(slug, proxyPrevious)
		}
		if groupedHandoff {
			// Cutover drains the old warm spares too. Replenish the new
			// generation now, even when no clients arrive after deployment.
			// Spawn callbacks wait for this app operation to finish.
			s.proxy.ReconcileElasticWarmSpares(slug)
		}
		if s.metrics != nil {
			s.metrics.RecordGenerationHandoff("success")
		}
		deployResponse.event(deployevent.Phase("handoff", deployevent.StatusCompleted, fmt.Sprintf("New version is ready; existing sessions remain on their current version for up to %s, then termination of remaining sessions begins", s.generationDrainTimeout())))
		endHandoff(nil)
	}

	deployedStatus := "running"
	if keepDown {
		deployedStatus = "stopped"
		if keepHibernated {
			deployedStatus = "hibernated"
		}
	}
	statusUpdate := db.UpdateAppStatusParams{Slug: slug, Status: deployedStatus, Reason: "deploy_succeeded", Audit: s.auditParams(r, "app_status_changed", "app", slug, "")}
	if !deploymentPromoted {
		if err := s.store.PromoteDeploymentWithAppStatus(pendingDep.ID, statusUpdate); err != nil {
			// A booted pool must not survive under a parked/failed status, which
			// the idle watcher cannot reap. Leave the pending compatibility fence
			// and previous serving digest intact for a safe retry.
			if !keepDown && app.Status != "running" && app.Status != "degraded" {
				if s.proxy != nil {
					s.proxy.Deregister(slug)
				}
				if stopErr := s.confirmAppConsumersStopped(app); stopErr != nil {
					slog.Error("deploy: uncommitted consumer cleanup requires reconciliation", "slug", slug, "err", stopErr)
				}
			}
			slog.Error("deploy: promote deployment failed; retaining the previous serving bundle for retry", "slug", slug, "version", version, "err", err)
			s.recordDeploy("failure")
			deployResponse.fail(http.StatusInternalServerError, "deploy succeeded but recording it failed; retry to commit", "", "commit")
			return
		}
	}

	// Once promoted, the pool is on its new bundle and the stored settings
	// whatever the request does next, so the boot outcome is recorded here:
	// ahead of manifest configuration that can still fail the request, and
	// ahead of the read of the row the response carries, which would otherwise
	// show the outcome this boot replaced.
	s.recordPoolBoot(app.ID, slug, bootedSeq, "deploy", result, keepDown)

	// Record that this bundle's environment is built and its post-deploy hooks
	// have run, so restoring it later is an activation rather than a rebuild.
	// Soft state: a failure here only costs a future restore its fast path,
	// which then re-attempts the build best-effort instead of skipping it.
	if err := s.store.MarkDeploymentPrepared(pendingDep.ID); err != nil {
		slog.Warn("deploy: recording preparation state failed; a later restore will rebuild best-effort",
			"slug", slug, "version", version, "err", err)
	}
	if deploymentPromoted {
		// Authority is already published; audit storage must not suppress the
		// truthful status projection of a serving handoff.
		statusUpdate.BestEffortAudit = true
		if err := s.store.UpdateAppStatus(statusUpdate); err != nil {
			slog.Error("deploy: published handoff status requires reconciliation", "slug", slug, "err", err)
			warning := "deployment is serving; app status could not be recorded and will be reconciled"
			if deployWarning == "" {
				deployWarning = warning
			} else {
				deployWarning += "; " + warning
			}
		}
	}
	deployResponse.event(deployevent.Phase("commit", deployevent.StatusCompleted, "Deployment recorded"))
	// Materialize convergence only after every manifest upsert has landed, and
	// always across the complete persisted schedule set. This same boundary is
	// used by rollback and direct schedule writes.

	scheduleConvergence, err := s.reconcileAndDispatchScheduleConvergence(app.ID, pendingDep.ID)
	if err != nil {
		slog.Error("schedule convergence reconciliation failed", "slug", slug, "err", err)
		deployWarning = "deployment committed; schedule convergence will repair asynchronously: " + err.Error()
		scheduleConvergence = nil
	}
	for i := range scheduleConvergence {
		// Candidate consumers were admitted only after the entire desired producer
		// set was proven. This remains true when a matching durable publication was
		// already satisfied and no process needed to run in this request.
		scheduleConvergence[i].Prestart = scheduleConvergence[i].Status == "satisfied"
	}
	bySchedule := make(map[int64]ScheduleConvergenceResult, len(scheduleConvergence))
	for _, item := range scheduleConvergence {
		bySchedule[item.ScheduleID] = item
	}
	for i := range manifestSummary.Schedules {
		if item, ok := bySchedule[manifestSummary.Schedules[i].ScheduleID]; ok && item.RunID != nil && !item.Prestart {
			manifestSummary.Schedules[i].DeployRun = &DeployRunRef{RunID: *item.RunID}
		}
	}
	// The new pool is healthy and sampleable at this point. Compare every
	// configured roll schedule with the same live surge estimate and host floor
	// used by activation admission, so deploy is the earliest reliable place to
	// reveal a roll that cannot currently fit.
	if configuredSchedules, listErr := s.store.ListSchedulesByApp(app.ID); listErr == nil {
		for _, schedule := range configuredSchedules {
			if schedule.Retired {
				continue
			}
			if advisory := s.rollFeasibilityAdvisory(app, schedule.OnSuccess, schedule.RollFallback); advisory != nil {
				manifestSummary.Warnings = append(manifestSummary.Warnings,
					fmt.Sprintf("schedule %q: %s", schedule.Name, *advisory))
			}
		}
	} else {
		slog.Warn("deploy: roll feasibility preflight failed", "slug", slug, "err", listErr)
	}

	// Phase C: reconcile manifest-declared per-app group access. Runs whenever a
	// manifest is present so a removed [access] block drops its manifest rules
	// (declarative); manual rules are preserved by the store.
	if manifest != nil && !manifest.Sparse {
		agResults, err := s.applyManifestAccessGroups(app, manifest.Access)
		if err != nil {
			slog.Error("manifest [access] apply failed", "slug", slug, "err", err)
			s.recordDeploy("failure")
			deployResponse.fail(http.StatusInternalServerError, "manifest access apply failed", "", "configuration")
			return
		}
		if len(agResults) > 0 {
			manifestSummary.AccessGroups = agResults
		}
		if u := auth.UserFromContext(r.Context()); u != nil && len(agResults) > 0 {
			applied := 0
			for _, ag := range agResults {
				if !ag.Skipped {
					applied++
				}
			}
			s.logAuditEvent(r, db.AuditEventParams{
				UserID:       &u.ID,
				Action:       "reconcile_group_access",
				ResourceType: "app",
				ResourceID:   slug,
				Detail:       fmt.Sprintf("applied=%d skipped=%d", applied, len(agResults)-applied),
				IPAddress:    s.ClientIP(r),
			})
		}
	}
	if manifest != nil {
		deployResponse.event(deployevent.Phase("configuration", deployevent.StatusCompleted, "Manifest configuration applied"))
	}

	// Prune old version directories beyond the retention limit. Run synchronously
	// while the per-slug deploy lock is still held (via defer release above) so a
	// concurrent redeploy or rollback for the same slug cannot scan and delete the
	// same version/bundle directories at the same time. A detached goroutine would
	// outlive the handler's lock release and race the next lock holder.
	deployResponse.event(deployevent.Phase("cleanup", deployevent.StatusStarted, "Cleaning up old deployment files"))
	pinnedScheduleDirs, pinErr := s.store.ListPinnedScheduleDeploymentDirs(app.ID)
	if pinErr != nil {
		slog.Error("list schedule-pinned deployment files", "slug", slug, "err", pinErr)
	} else {
		if generationHandoff && prevActive != nil {
			pinnedScheduleDirs = append(pinnedScheduleDirs, prevActive.BundleDir)
		}
		if err := deploy.PruneOldVersions(s.cfg.Storage.AppsDir, slug, s.cfg.Storage.VersionRetention, bundleDir, pinnedScheduleDirs...); err != nil {
			slog.Error("prune_old_versions_failed", "slug", slug, "err", err)
		}
	}
	deployResponse.event(deployevent.Phase("cleanup", deployevent.StatusCompleted, "Cleanup complete"))

	updatedApp, err := s.store.GetAppBySlug(slug)
	if err != nil {
		s.recordDeploy("failure")
		deployResponse.fail(http.StatusInternalServerError, "internal server error", "", "commit")
		return
	}

	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "deploy",
			ResourceType: "app",
			ResourceID:   slug,
			// The deployment id and content digest are what let a reader tie
			// this event to a specific bundle on disk, and to the rollback that
			// may later target it.
			Detail: db.AuditDetail(map[string]any{
				"deployment_id":  pendingDep.ID,
				"version":        version,
				"content_digest": pendingDep.ContentDigest,
				"deploy_count":   updatedApp.DeployCount,
			}),
			IPAddress: s.ClientIP(r),
			RunID:     runID,
		})
	}

	// Top-level keys remain the *db.App fields (compat: CLI / scripts that
	// read deploy_count still work) and a new "manifest" key is added when
	// any [app] field or [[schedule]] was applied. omitempty keeps the wire
	// shape clean for bundles without a shinyhub.toml.
	resp := struct {
		*db.App
		Manifest *ManifestApplied `json:"manifest,omitempty"`
		// HooksSkipped is non-zero when the runtime prepared deps inside a
		// container and post-deploy hooks were therefore not run. omitempty
		// keeps the wire shape clean for the common case.
		HooksSkipped int `json:"hooks_skipped,omitempty"`
		// HooksDeclared/HooksRun distinguish "no hooks" from "all hooks ran".
		HooksDeclared int `json:"hooks_declared,omitempty"`
		HooksRun      int `json:"hooks_run,omitempty"`
		// KeptHibernated reports restored sleeping intent after quarantine repair.
		KeptHibernated bool `json:"kept_hibernated,omitempty"`
		// KeptStopped reports that the app was left down because it was stopped
		// before this deploy. Stated outright so the CLI does not have to infer
		// it from a status field a concurrent start could have changed.
		KeptStopped         bool                        `json:"kept_stopped,omitempty"`
		ScheduleConvergence []ScheduleConvergenceResult `json:"schedule_convergence,omitempty"`
		Warning             string                      `json:"warning,omitempty"`
		Handoff             bool                        `json:"handoff,omitempty"`
		StopFirstReason     string                      `json:"stop_first_reason,omitempty"`
		// StopFirstIdle reports that the stop-first deploy needed no downtime
		// consent because no session was connected when the app was stopped.
		StopFirstIdle       bool `json:"stop_first_idle,omitempty"`
		DrainTimeoutSeconds int  `json:"drain_timeout_seconds,omitempty"`
	}{
		App:                 updatedApp,
		HooksSkipped:        result.HooksSkipped,
		HooksDeclared:       result.HooksDeclared,
		HooksRun:            result.HooksRun,
		KeptStopped:         keepDown && !keepHibernated,
		KeptHibernated:      keepDown && keepHibernated,
		ScheduleConvergence: scheduleConvergence,
		Warning:             deployWarning,
		Handoff:             generationHandoff,
		StopFirstReason:     unsupportedReason,
		StopFirstIdle:       idleStopFirst,
	}
	if generationHandoff {
		resp.DrainTimeoutSeconds = s.generationDrainTimeoutSeconds()
	}
	if !manifestSummary.IsEmpty() {
		resp.Manifest = &manifestSummary
	}
	// Record success only here, after every remaining error path has passed, so
	// shinyhub_deploys_total{result} matches the client-visible HTTP result.
	s.recordDeploy("success")
	deployResponse.result(resp)
}

func (s *Server) handleRollbackApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")

	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	runID := s.knownFleetRunID(r)
	origin := deploymentOriginForRequest(r, runID, true)

	// Parse optional body to support targeted rollback by deployment ID.
	var reqBody struct {
		DeploymentID *int64 `json:"deployment_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}

	var prev *db.Deployment

	if reqBody.DeploymentID != nil {
		// Targeted rollback: fetch the specific deployment and verify it belongs to this app.
		dep, err := s.store.GetDeploymentBySlugAndID(slug, *reqBody.DeploymentID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "deployment not found")
				return
			}
			writeInternal(w, r, "internal server error", err)
			return
		}
		prev = dep
	} else {
		// Default rollback: use the previous deployment (index 1, newest-first).
		deployments, err := s.store.ListRecentDeployments(app.ID, 2)
		if err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
		if len(deployments) < 2 {
			// The succeeded-only history has no earlier bundle to roll back to.
			// If the most recent deploy ATTEMPT failed it was never promoted (a
			// failed deploy triggers restorePreviousPool), so the app is already
			// running the last succeeded deployment. Say so explicitly instead of
			// a bare "no previous deployment", which misleads an operator who sees
			// the failed attempt at the top of `apps deployments`.
			if all, aerr := s.store.ListDeploymentsBySlug(slug); aerr == nil &&
				len(all) > 0 && all[0].Status == db.DeploymentFailed && len(deployments) == 1 {
				writeError(w, http.StatusConflict, fmt.Sprintf(
					"the most recent deployment failed and was not promoted; %s is already running the last succeeded deployment (#%d). Use --to <id> to redeploy a specific version.",
					slug, deployments[0].ID))
				return
			}
			writeError(w, http.StatusConflict, "no previous deployment to roll back to")
			return
		}
		prev = deployments[1]
	}

	if s.manager == nil {
		writeError(w, http.StatusServiceUnavailable, "process manager not available")
		return
	}

	// Serialize against concurrent deploy/restart/stop on the same slug.
	release := s.acquireDeployLock(slug)
	defer release()
	// Re-read the row under the lock. A settings PATCH queued ahead of this
	// rollback may have committed a new pool shape since the authorization
	// read, and booting that earlier snapshot would bring the old settings
	// back up. The settings redeploy seq read here names exactly the settings
	// this rollback boots, so its outcome can serve that seq below.
	app, ok = s.rereadAuthorizedApp(w, r, slug, app.ID)
	if !ok {
		return
	}
	if prev.Status == db.DeploymentSucceeded {
		origin.PublisherName, origin.PublisherFingerprint = prev.Origin.PublisherName, prev.Origin.PublisherFingerprint
	}
	if !s.allowPublisherAdmission(w, r, slug, origin.PublisherName != "" && origin.PublisherFingerprint != "") {
		return
	}
	// Runs on every exit, success or failure, while the lock is still held:
	// a superseded activation, or a candidate that failed and was confirmed
	// stopped, no longer needs its result cache.
	defer s.pruneAppCache(slug, app.ID)
	bootedSeq := app.RedeploySeqLaunched
	if err := s.guardActivationLifecycle(app.ID, "rollback "+slug); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	// Validate that the target bundle still exists on disk BEFORE we tear
	// down the running app. If the directory was pruned out from under us
	// (manual cleanup, disk failure, etc.) deploy.Run would fail and we'd
	// be left with the live app stopped and no path back to running.
	if info, err := os.Stat(prev.BundleDir); err != nil || !info.IsDir() {
		writeError(w, http.StatusConflict, "target deployment bundle is missing or invalid")
		return
	}

	// All validation runs BEFORE the pending row is recorded and the pool is
	// torn down: a rejected rollback leaves the running app untouched and no
	// deployment record.
	if err := s.checkColocatedShared(app.ID, s.tiersForApp(app)); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	// Defense in depth: if the app's tier lost its durable backend since the last
	// deploy, refuse to re-run a data-using app onto now-ephemeral storage.
	if tier, blocked, gerr := s.ephemeralDataDeployBlock(app, nil); gerr != nil {
		writeInternal(w, r, "internal server error", gerr)
		return
	} else if blocked {
		writeError(w, http.StatusUnprocessableEntity, ephemeralDataDeployMsg(tier))
		return
	}

	// Capture the current live deployment for restore-on-failure, then record
	// the rollback target as a pending deployment BEFORE tearing down the pool
	// (same durability contract as a forward deploy).
	var prevActive *db.Deployment
	if existing, lerr := s.store.GetServingDeployment(app.ID); lerr == nil {
		prevActive = existing
	}
	preexistingDeploymentQuarantine, err := s.store.AppDeploymentCompatibilityQuarantined(app.ID)
	if err != nil {
		writeInternal(w, r, "check compatibility quarantine", err)
		return
	}
	pendingDep, err := s.store.BeginDeploymentWithOrigin(app.ID, prev.Version, prev.BundleDir, runID, &prev.ID, origin)
	if err != nil {
		writeInternal(w, r, "could not record the rollback; the running app is untouched", err)
		return
	}
	producerBarrierEntered := preexistingDeploymentQuarantine
	if producerBarrierEntered {
		if err := s.store.MarkDeploymentProducerBarrierEntered(pendingDep.ID); err != nil {
			s.failDeployment(pendingDep.ID, "compatibility quarantine could not be inherited")
			writeInternal(w, r, "inherit compatibility quarantine", err)
			return
		}
	}
	pendingDep.ContentDigest = prev.ContentDigest
	pendingDep.Status = db.DeploymentPending
	if prev.ContentDigest != "" {
		if err := s.store.SetDeploymentDigest(pendingDep.ID, prev.ContentDigest); err != nil {
			s.failDeployment(pendingDep.ID, "")
			writeInternal(w, r, "record rollback bundle identity", err)
			return
		}
	}
	prestartPlan, err := s.planRollbackPrestartSchedules(app, prev.ID, prev.ContentDigest)
	if err != nil {
		s.failDeployment(pendingDep.ID, "")
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusConflict, "rollback target predates immutable schedule snapshots; redeploy that version before rolling back to it")
		} else {
			writeInternal(w, r, "plan rollback schedule convergence", err)
		}
		return
	}
	rollbackSnapshotCommitted := false
	defer func() {
		if !rollbackSnapshotCommitted {
			s.removePrestartPlaceholders(prestartPlan)
		}
	}()
	var releaseProducerGates func()
	if s.jobs != nil && len(prestartPlan.gateIDs) > 0 {
		releaseProducerGates = s.jobs.AcquireProducerGates(prestartPlan.gateIDs)
		defer releaseProducerGates()
	}
	if err := s.revalidatePrestartPlan(prestartPlan, prev.ContentDigest); err != nil {
		s.failDeployment(pendingDep.ID, "")
		writeInternal(w, r, "revalidate rollback schedule convergence", err)
		return
	}
	if len(prestartPlan.producers) > 0 && prev.ContentDigest == "" {
		s.failDeployment(pendingDep.ID, "")
		writeError(w, http.StatusConflict, "rollback target predates bundle provenance; redeploy that version before rolling back to it")
		return
	}
	if len(prestartPlan.producers) > 0 && s.jobs == nil {
		s.failDeployment(pendingDep.ID, "")
		writeError(w, http.StatusServiceUnavailable, "deploy-triggered producer runner unavailable")
		return
	}
	if s.proxy != nil {
		s.proxy.Deregister(slug)
		s.proxy.SetGenerationActivationToken(slug, pendingDep.ID, pendingDep.ActivationToken)
	}
	if err := s.confirmAppConsumersStopped(app); err != nil {
		const consumersReason = "existing consumers could not be confirmed stopped before rollback data publication"
		s.failDeployment(pendingDep.ID, consumersReason)
		_ = s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "failed", LastError: consumersReason})
		writeError(w, http.StatusConflict, "existing consumers could not be confirmed stopped; no rollback producer was run")
		return
	}

	rollbackDefaultMem, rollbackDefaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	rollbackParams := s.withTierPlacement(deploy.Params{
		Slug:                  slug,
		BundleDir:             prev.BundleDir,
		Replicas:              app.Replicas,
		Manager:               s.manager,
		Proxy:                 s.proxy,
		MemoryLimitMB:         deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, rollbackDefaultMem),
		CPUQuotaPercent:       deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, rollbackDefaultCPU),
		MaxSessionsPerReplica: deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica),
		IdentityHeaders:       deploy.ResolveIdentityHeaders(app.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled()),
		ContentDigest:         prev.ContentDigest,
		DeploymentID:          pendingDep.ID,
		AppVersion:            prev.Version,
		// Keyed off the historical row being rolled back TO, not the pending row
		// created for this rollback: the pending row is new and never prepared,
		// while prev is the deployment whose environment and hooks already ran.
		Preparation: deploy.ActivationPreparation(prev.Prepared),
	}, app)
	rollbackParams.GuardUntilAcknowledged = true
	rollbackParams.ReplicaStarted = func(result deploy.Result) error {
		return s.persistStartingDeploymentReplica(app, pendingDep, result)
	}
	if app.Status == "stopped" {
		if err := s.store.ClearAppOperatorStopIntent(app.ID); err != nil {
			s.failDeployment(pendingDep.ID, "")
			writeInternal(w, r, "record activation intent", err)
			return
		}
	}
	rollbackParams = s.traceDeploy(r.Context(), rollbackParams)
	var result *deploy.PoolResult
	{
		prepare := rollbackParams
		prepare.PrepareOnly = true
		prepare.PreparationIntent = deploy.PrepareActivateNext
		result, err = s.deployRun(prepare)
		if err == nil {
			restored, restoreErr := s.store.RestoreDeploymentScheduleSnapshot(prev.ID, app.ID)
			if restoreErr != nil {
				err = fmt.Errorf("restore rollback schedule snapshot: %w", restoreErr)
			} else {
				rollbackSnapshotCommitted = true
				for _, schedule := range restored {
					if reloadErr := s.reloadScheduler(schedule.ID, app.Slug, schedule.Name); reloadErr != nil {
						err = fmt.Errorf("reload rollback schedule %q: %w", schedule.Name, reloadErr)
						break
					}
				}
			}
		}
		if err == nil && len(prestartPlan.producers) > 0 {
			// The target's environment was built when it was deployed, but
			// uv's cache and the package index may have moved on since; fail a
			// producer that can no longer build it while the failure path
			// still restores the release being rolled back from. A rollback
			// has no event stream, and the check logs what it skipped.
			_, err = s.checkCandidateProducerEnvironments(r.Context(), prestartPlan.producers, app, pendingDep, func(deployevent.Event) {})
		}
		if err == nil && len(prestartPlan.producers) > 0 && !producerBarrierEntered {
			if markErr := s.store.MarkDeploymentProducerBarrierEntered(pendingDep.ID); markErr != nil {
				err = fmt.Errorf("record rollback producer barrier: %w", markErr)
			} else {
				producerBarrierEntered = true
			}
		}
		if err == nil {
			for _, producer := range prestartPlan.producers {
				if _, runErr := s.jobs.RunCandidateProducerLocked(producer, app, pendingDep); runErr != nil {
					err = fmt.Errorf("pre-start rollback producer %q: %w", producer.Name, runErr)
					break
				}
			}
			if err == nil && len(prestartPlan.producers) > 0 {
				prestartPlan.deploymentRepairComplete = true
			}
		}
		if err == nil {
			if snapshotErr := s.store.RecordDeploymentScheduleSnapshot(pendingDep.ID, app.ID); snapshotErr != nil {
				err = fmt.Errorf("record rollback deployment schedule snapshot: %w", snapshotErr)
			}
		}
		if err == nil {
			releaseConsumerBoot, convergenceErr := s.convergePrestartAndFenceConsumer(
				prestartPlan, prev.ContentDigest, app, pendingDep, &producerBarrierEntered,
			)
			if convergenceErr != nil {
				err = convergenceErr
			} else {
				defer releaseConsumerBoot()
				activate := rollbackParams
				activate.Preparation = deploy.PrepareSkip
				activate.PrepareOnly = false
				var activated *deploy.PoolResult
				activated, err = s.deployRun(activate)
				if err == nil {
					activated.HooksDeclared = result.HooksDeclared
					activated.HooksRun = result.HooksRun
					activated.HooksSkipped = result.HooksSkipped
					result = activated
				}
			}
		}
	}
	if err != nil {
		declarationRestoreErr := s.restorePrestartDeclarations(prestartPlan, app)
		if declarationRestoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore previous schedule declarations: %w", declarationRestoreErr))
		}
		slog.Error("rollback_failed", "slug", slug, "err", err)
		// diagnostic is apps.last_error: the raw boot error plus the tail of the
		// app's own log, not deployFailureMessage's generic classification text
		// (used below for the HTTP response and deployments.failure_reason).
		diagnostic := s.deployFailureDiagnostic(slug, err)
		if producerBarrierEntered {
			if qerr := s.store.QuarantineAndFailDeploymentWithAppStatus(pendingDep.ID, deployFailureMessage(err), diagnostic, "failed"); qerr != nil {
				slog.Error("rollback: persist compatibility quarantine; leaving deployment pending", "slug", slug, "err", qerr)
			}
			// The target producer may already have replaced shared data. Starting
			// the deployment we rolled back from would be an unsafe inverse skew.
			_ = s.manager.Stop(slug)
		} else if declarationRestoreErr == nil {
			s.failDeployment(pendingDep.ID, "")
			s.restorePreviousPool(r, slug, app, prevActive, diagnostic)
		} else {
			s.failDeployment(pendingDep.ID, deployFailureMessage(err))
			_ = s.updateDeployStatus(r, db.UpdateAppStatusParams{Slug: slug, Status: "failed", LastError: diagnostic})
			_ = s.manager.Stop(slug)
		}
		writeErrorWithKind(w, http.StatusInternalServerError, deployFailureMessage(err), deployfail.Classify(err))
		return
	}

	// The pending row now represents a prepared bundle: either prev was already
	// prepared and preparation was skipped, or it was not and we just ran it.
	// Recording it keeps a future restore or rollback of THIS row on the fast
	// path instead of silently rebuilding.
	if err := s.store.MarkDeploymentPrepared(pendingDep.ID); err != nil {
		slog.Warn("rollback: recording preparation state failed; a later restore will rebuild best-effort",
			"slug", slug, "version", prev.Version, "err", err)
	}

	var replicaPersistenceErr error
	for _, r := range result.Replicas {
		pid, port := r.PID, r.Port
		depID := pendingDep.ID
		if err := s.store.UpsertReplica(db.UpsertReplicaParams{
			AppID:               app.ID,
			Index:               r.Index,
			PID:                 &pid,
			Port:                &port,
			Status:              "running",
			Provider:            r.Provider,
			Tier:                r.Tier,
			EndpointURL:         r.EndpointURL,
			WorkerID:            r.WorkerID,
			AppVersion:          prev.Version,
			DesiredState:        "running",
			DeploymentID:        &depID,
			StartupPeakRSSBytes: r.StartupPeakRSSBytes,
			ConsumerBooted:      true,
		}); err != nil {
			slog.Error("rollback_upsert_replica_failed", "slug", slug, "index", r.Index, "err", err)
			replicaPersistenceErr = errors.Join(replicaPersistenceErr, fmt.Errorf("replica %d: %w", r.Index, err))
		}
	}
	if replicaPersistenceErr != nil {
		reason := "rollback consumer provenance could not be persisted: " + replicaPersistenceErr.Error()
		_ = s.manager.Stop(slug)
		if s.proxy != nil {
			s.proxy.Deregister(slug)
		}
		if producerBarrierEntered {
			if qerr := s.store.QuarantineAndFailDeployment(pendingDep.ID, reason); qerr != nil {
				slog.Error("rollback: quarantine after replica provenance failure", "slug", slug, "err", qerr)
			}
		} else {
			s.failDeployment(pendingDep.ID, reason)
			_ = s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "stopped"})
		}
		writeInternal(w, r, "rollback consumer provenance could not be persisted", replicaPersistenceErr)
		return
	}
	// UpdateAppStatus is soft state — the watchdog reconciles. PromoteDeployment
	// is authoritative: it is the pointer restart/wake/schedule consult to
	// find the live bundle. If we let it fail silently here, a later restart
	// would read the previous deployment row (the bundle we just rolled back
	// FROM) and silently un-roll-back the app. Fail closed (500) on that one;
	// the bundle on disk is unchanged so a retry is safe.
	if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{
		Slug:   slug,
		Status: "running",
	}); err != nil {
		slog.Error("rollback: persist running status failed; pool is live", "slug", slug, "err", err)
	}

	if err := s.store.PromoteDeployment(pendingDep.ID); err != nil {
		writeInternal(w, r, fmt.Sprintf(
			"rollback runtime changed but recording it failed; inspect deployment history and, if needed, retry explicitly with --to %d", prev.ID), err)
		return
	}
	var convergenceWarning string
	scheduleConvergence, err := s.reconcileAndDispatchScheduleConvergence(app.ID, pendingDep.ID)
	if err != nil {
		slog.Error("rollback: schedule convergence reconciliation failed", "slug", slug, "err", err)
		convergenceWarning = "rollback committed; schedule convergence reconciliation will repair asynchronously: " + err.Error()
		scheduleConvergence = nil
	}
	for i := range scheduleConvergence {
		scheduleConvergence[i].Prestart = scheduleConvergence[i].Status == "satisfied"
	}

	// Recorded before the reload so the response carries this boot's outcome.
	s.recordPoolBoot(app.ID, slug, bootedSeq, "rollback", result, false)
	updatedApp, err := s.store.GetAppBySlug(slug)
	if err != nil {
		slog.Error("rollback: reload committed app failed", "slug", slug, "err", err)
		updatedApp = app
		updatedApp.Status = "running"
		if convergenceWarning == "" {
			convergenceWarning = "rollback committed; response metadata could not be refreshed"
		}
	}

	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "rollback",
			ResourceType: "app",
			ResourceID:   slug,
			// Which bundle the app landed on is the whole point of a rollback
			// event; "targeted" distinguishes an operator naming a deployment
			// from the default step back to the previous one.
			Detail: db.AuditDetail(map[string]any{
				"to_deployment_id": prev.ID,
				"to_version":       prev.Version,
				"targeted":         reqBody.DeploymentID != nil,
			}),
			IPAddress: s.ClientIP(r),
			RunID:     runID,
		})
	}
	// Rollbacks are not counted as deploys — deploy_count tracks forward deployments only.
	writeJSON(w, http.StatusOK, struct {
		*db.App
		ScheduleConvergence []ScheduleConvergenceResult `json:"schedule_convergence,omitempty"`
		Warning             string                      `json:"warning,omitempty"`
	}{App: updatedApp, ScheduleConvergence: scheduleConvergence, Warning: convergenceWarning})
}

// rereadAuthorizedApp re-reads slug's row once the deploy lock is held and
// answers 404 unless it is still the app authorized as authorizedID. The
// slug alone does not pin identity: the app may have been deleted and
// another created under the same slug while the request queued, and the
// caller was never authorized to act on that one. Like requireManageApp it
// refuses a mutation of an app the deletion has tombstoned in the meantime.
func (s *Server) rereadAuthorizedApp(w http.ResponseWriter, r *http.Request, slug string, authorizedID int64) (*db.App, bool) {
	app, err := s.store.GetAppBySlug(slug)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		writeInternal(w, r, "internal server error", err)
		return nil, false
	}
	if err != nil || app.ID != authorizedID {
		writeError(w, http.StatusNotFound, "not found")
		return nil, false
	}
	if refuseTombstonedMutation(w, r, app) {
		return nil, false
	}
	return app, true
}

func (s *Server) handleRestartApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")

	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}

	// When ?if_not_running=true is set (sent by `apps start`), skip the cycle
	// if the app is already running AND at least one replica process is alive.
	// Trusting the DB status alone is not enough: the hibernation watchdog stops
	// processes before persisting the updated status, so there is a window where
	// status="running" in the DB but no live replica exists. In that case we
	// fall through to the normal restart path to bring the app back up.
	if r.URL.Query().Get("if_not_running") == "true" && app.Status == "running" && s.hasLiveReplica(slug) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "running",
			"note":   "already running",
		})
		return
	}

	if s.manager == nil {
		writeError(w, http.StatusServiceUnavailable, "process manager not available")
		return
	}
	if r.URL.Query().Get("roll") == "true" {
		s.handleEnqueueRollingRestart(w, r, app)
		return
	}

	// Serialize against concurrent deploy/rollback/stop on the same slug.
	// The active deployment MUST be read inside the lock: a deploy that wins
	// the race promotes a newer row, and a read taken before the lock would
	// boot the stale bundle while the DB records the new one as succeeded.
	release := s.acquireDeployLock(slug)
	defer release()
	// Re-read the row under the lock. A settings PATCH queued ahead of this
	// restart may have committed a new pool shape since the authorization read,
	// and booting that earlier snapshot would bring the old settings back up.
	// The settings redeploy seq read here names exactly the settings this
	// restart boots, so its outcome can serve that seq below.
	previousStatus := app.Status
	app, ok = s.rereadAuthorizedApp(w, r, slug, app.ID)
	if !ok {
		return
	}
	bootedSeq := app.RedeploySeqLaunched
	if err := s.guardActivationLifecycle(app.ID, "restart "+slug); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err := s.guardCompatibilityQuarantine(app.ID, "restart "+slug); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	current, err := s.store.GetServingDeployment(app.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusConflict, "app has no successful deployment")
		return
	}
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}

	if err := s.checkColocatedShared(app.ID, s.tiersForApp(app)); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	if s.proxy != nil {
		s.proxy.Deregister(slug)
	}
	if err := s.confirmAppConsumersStopped(app); err != nil {
		writeError(w, http.StatusConflict, "current app processes could not be confirmed stopped: "+err.Error())
		return
	}

	// Defense in depth: refuse to restart a data-using app onto a tier that lost
	// its durable backend since the last deploy.
	if tier, blocked, gerr := s.ephemeralDataDeployBlock(app, nil); gerr != nil {
		writeInternal(w, r, "internal server error", gerr)
		return
	} else if blocked {
		writeError(w, http.StatusUnprocessableEntity, ephemeralDataDeployMsg(tier))
		return
	}

	restartDefaultMem, restartDefaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	releaseConsumerBoot, gateErr := s.acquireConsumerBootGate(app.ID)
	if gateErr != nil {
		writeInternal(w, r, "acquire startup-data compatibility fence", gateErr)
		return
	}
	defer releaseConsumerBoot()
	restartParams := s.withTierPlacement(deploy.Params{
		Slug:                  slug,
		BundleDir:             current.BundleDir,
		Replicas:              app.Replicas,
		Manager:               s.manager,
		Proxy:                 s.proxy,
		MemoryLimitMB:         deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, restartDefaultMem),
		CPUQuotaPercent:       deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, restartDefaultCPU),
		MaxSessionsPerReplica: deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica),
		IdentityHeaders:       deploy.ResolveIdentityHeaders(app.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled()),
		ContentDigest:         current.ContentDigest,
		DeploymentID:          current.ID,
		AppVersion:            current.Version,
		// A restart re-activates the deployment that is already live, so its
		// hooks have run and its environment is built.
		Preparation: deploy.ActivationPreparation(current.Prepared),
	}, app)
	if app.Status == "stopped" {
		if err := s.store.ClearAppOperatorStopIntent(app.ID); err != nil {
			writeInternal(w, r, "record activation intent", err)
			return
		}
	}
	restartParams = s.guardDeploymentConsumerStart(app, current, restartParams)
	restartParams = s.traceDeploy(r.Context(), restartParams)
	result, err := s.deployRun(restartParams)
	if err != nil {
		slog.Error("restart_failed", "slug", slug, "err", err)
		if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "stopped"}); err != nil {
			slog.Error("restart_update_status_failed", "slug", slug, "err", err)
		}
		s.recordBootOutcome(app.ID, slug, bootedSeq, db.RedeployFailed, "restart failed: "+err.Error())
		writeErrorWithKind(w, http.StatusInternalServerError, deployFailureMessage(err), deployfail.Classify(err))
		return
	}
	var replicaPersistenceErr error

	// A legacy row that has now been prepared for real converges to prepared, so
	// the next restart skips the work instead of repeating it forever.
	if !current.Prepared {
		if err := s.store.MarkDeploymentPrepared(current.ID); err != nil {
			slog.Warn("restart: recording preparation state failed; the next restart will prepare again",
				"slug", slug, "version", current.Version, "err", err)
		}
	}
	for _, r := range result.Replicas {
		pid, port := r.PID, r.Port
		depID := current.ID
		if err := s.store.UpsertReplica(db.UpsertReplicaParams{
			AppID:               app.ID,
			Index:               r.Index,
			PID:                 &pid,
			Port:                &port,
			Status:              "running",
			Provider:            r.Provider,
			Tier:                r.Tier,
			EndpointURL:         r.EndpointURL,
			WorkerID:            r.WorkerID,
			AppVersion:          current.Version,
			DesiredState:        "running",
			DeploymentID:        &depID,
			StartupPeakRSSBytes: r.StartupPeakRSSBytes,
			ConsumerBooted:      true,
		}); err != nil {
			slog.Error("restart_upsert_replica_failed", "slug", slug, "index", r.Index, "err", err)
			replicaPersistenceErr = errors.Join(replicaPersistenceErr, err)
		}
	}
	if replicaPersistenceErr != nil {
		_ = s.manager.Stop(slug)
		if s.proxy != nil {
			s.proxy.Deregister(slug)
		}
		_ = s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "stopped"})
		s.recordBootOutcome(app.ID, slug, bootedSeq, db.RedeployFailed, "restart failed: replica state could not be persisted")
		writeInternal(w, r, "restart consumer provenance could not be persisted", replicaPersistenceErr)
		return
	}
	if len(result.Failed) > 0 {
		s.recordBootOutcome(app.ID, slug, bootedSeq, db.RedeployPartial, "restart: "+replicasFailedReason(result))
	} else {
		s.recordBootOutcome(app.ID, slug, bootedSeq, db.RedeployCompleted, "restart")
	}
	// Bookkeeping after the proxy switch: the restarted pool is already
	// serving traffic, so a transient DB hiccup here must NOT surface as
	// "restart failed" — that would push the caller into a retry loop on top
	// of an already-running restart. Log loudly so an operator notices the
	// reconciliation gap (status watchdog will eventually correct
	// running-status).
	if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{
		Slug:   slug,
		Status: "running",
	}); err != nil {
		slog.Error("restart: persist running status failed; pool is live", "slug", slug, "err", err)
	}

	updatedApp, err := s.store.GetAppBySlug(slug)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}

	u := auth.UserFromContext(r.Context())
	if u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "restart",
			ResourceType: "app",
			ResourceID:   slug,
			// app still holds the pre-restart row; updatedApp is the reload
			// after the pool came back. Recording where the app was separates a
			// routine cycle of a healthy app from an operator reviving one that
			// had crashed, which is the question an audit reader is asking.
			Detail: db.AuditDetail(map[string]any{
				"previous_status": previousStatus,
				"replicas":        updatedApp.Replicas,
			}),
			IPAddress: s.ClientIP(r),
		})
	}
	s.decorateAppForCaller(u, updatedApp)
	writeJSON(w, http.StatusOK, updatedApp)
}

func (s *Server) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}

	// Serialize against any in-flight deploy/restart on this slug so we don't
	// race the process manager into an inconsistent state mid-teardown. Unlike
	// stop/restart/config mutations, permanent deletion deliberately does not
	// reject an in-flight scheduled-data activation. Roll takes this same lock,
	// while deleteAppLocked blocks new jobs, drains active ones, and acquires the
	// physical publication fences before stopping consumers. A queued activation
	// that was claimed before deletion subsequently observes ErrTargetDeleted.
	// Keeping the generic activation guard here made a repairing activation an
	// indefinite veto on the one operation that can safely retire the app.
	release := s.acquireDeployLock(slug)
	defer release()

	// requireManageApp loaded app before the deploy lock, so a deploy may have
	// landed while this request queued. The precondition is checked against
	// the app as it is now, or an If-Match naming the old revision would
	// delete the new one.
	app, ok = s.rereadAuthorizedApp(w, r, slug, app.ID)
	if !ok {
		return
	}
	if checkAppPreconditions(w, r, app) {
		return
	}

	detail, err := s.deleteAppLocked(r.Context(), app)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}

	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "delete_app",
			ResourceType: "app",
			ResourceID:   slug,
			Detail:       detail,
			IPAddress:    s.ClientIP(r),
			RunID:        s.knownFleetRunID(r),
		})
	}
	writeJSON(w, http.StatusOK, newDeleteAppResponse(app.ID, detail))
}

// deleteAppResponse is the body of a successful app DELETE. Cleanup is
// always stated, so a client can tell a finished deletion from a response
// that says nothing: "complete", or "deferred" when the app is tombstoned but
// its deletion did not finish because its files, its provider resources or
// its row could not be removed yet. The underlying error stays in the audit
// log and server log, because it names server paths the caller has no
// business seeing. A deferred deletion also names the app's ID, so the retry
// can be guarded with X-Shinyhub-If-App-Id: once some retry has finished the
// deletion, the slug is free, and an unguarded retry by slug would delete
// whichever app has taken it since.
type deleteAppResponse struct {
	Status  string `json:"status"`
	Cleanup string `json:"cleanup"`
	AppID   int64  `json:"app_id,omitempty"`
	Message string `json:"message,omitempty"`
}

func newDeleteAppResponse(appID int64, detail string) deleteAppResponse {
	if detail == "" {
		return deleteAppResponse{Status: "deleted", Cleanup: "complete"}
	}
	return deleteAppResponse{
		Status:  "deleted",
		Cleanup: "deferred",
		AppID:   appID,
		Message: deferredDeletionMessage("app", "deleting it again "+guardedRetry(appID)),
	}
}

// guardedRetry is the part of a retry instruction that keeps the retry on
// the app it is meant for. A tombstoned app keeps its slug only until its
// deletion finishes; a retry by slug alone after that would hit any app that
// has since taken the slug, while one carrying the app's ID is refused.
func guardedRetry(appID int64) string {
	return "with header " + hdrIfAppID + ": " + strconv.FormatInt(appID, 10)
}

// deferredDeletionMessage tells the caller of a deletion that did not finish
// what that means. It names no stage: whichever of the files, the provider
// resources or the row could not be removed, the tombstone stays, so the slug
// stays reserved until a retry succeeds. Both the request retry names and
// startup reconciliation retry it, and either can fail again while the cause
// lasts.
func deferredDeletionMessage(what, retry string) string {
	return "the " + what + " is gone, but its deletion could not be finished yet; " + retry + " or the server's next start retries it, and its slug stays reserved until a retry succeeds"
}

// deleteAppLocked performs the crash-safe teardown shared by an explicit
// DELETE and the ephemeral-app reaper. The caller must hold the per-app deploy
// lock and must have checked activation lifecycle safety.
func (s *Server) deleteAppLocked(ctx context.Context, app *db.App) (string, error) {
	slug := app.Slug
	// The caller may have loaded app before it took the deploy lock, so read it
	// again under the lock: an overlapping deletion may since have tombstoned
	// it, or removed it and let another app take its slug.
	current, err := s.store.GetAppBySlug(slug)
	if err != nil {
		return "", err
	}
	if current.ID != app.ID {
		return "", fmt.Errorf("app %q was replaced while waiting to delete it: %w", slug, db.ErrNotFound)
	}
	var releaseJobFences func()
	// Whether the app is tombstoned, by this call or an earlier attempt whose
	// cleanup failed. Until then a failed deletion leaves the app in place, so
	// it must get its scheduled jobs back and keep their locks.
	tombstoned := current.Status == "deleting"
	if s.jobs != nil {
		drainCtx, cancelDrain := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancelDrain()
		defer func() {
			if !tombstoned {
				s.jobs.UnblockApp(app.ID)
			}
		}()
		if err := s.jobs.BlockAndDrainApp(drainCtx, app.ID); err != nil {
			return "", fmt.Errorf("drain schedules for app deletion: %w", err)
		}
		// Captured now, before the DeleteApp cascade below removes the rows: the
		// caller's deploy lock serializes this against a concurrent schedule
		// create/delete on the same slug (handleDeleteSchedule takes the same
		// lock), and BlockAndDrainApp has already closed admission, so this list
		// is stable for the rest of the deletion.
		scheduleRows, err := s.store.ListSchedulesByApp(app.ID)
		if err != nil {
			slog.Error("app delete: list schedules for lock-map cleanup", "slug", slug, "err", err)
		}
		// Forget this app's per-schedule and per-app lock/gate map entries in
		// jobs.Manager so a server that creates and deletes many apps over its
		// lifetime does not grow those maps without bound. Deferred so ForgetApp
		// runs only after AcquirePublicationRecoveryFences' release below (defers
		// are LIFO): forgetting the app's publication gate while this deletion
		// still holds it would just recreate the entry being forgotten. Only a
		// tombstoned app is forgotten: an app a failed deletion leaves in place
		// gets its admission back, and a run still holding one of these locks
		// must keep excluding the runs admitted after it.
		defer func() {
			if !tombstoned {
				return
			}
			for _, sc := range scheduleRows {
				s.jobs.ForgetSchedule(sc.ID)
			}
			s.jobs.ForgetApp(app.ID)
		}()
		releaseJobFences, err = s.jobs.AcquirePublicationRecoveryFences(drainCtx, []int64{app.ID})
		if err != nil {
			return "", fmt.Errorf("fence schedule processes for app deletion: %w", err)
		}
		defer releaseJobFences()
	}
	if s.manager != nil {
		if err := s.confirmAppConsumersStopped(app); err != nil {
			return "", fmt.Errorf("confirm app processes stopped for deletion: %w", err)
		}
	}
	if s.proxy != nil {
		s.proxy.Deregister(slug)
	}
	// Tombstone before disk/provider cleanup. Startup reconciliation completes
	// any deletion interrupted after this point. The mutation fence waits out
	// requests in flight, such as an upload whose files the cleanup below then
	// removes, and keeps a later upload from recreating the data directory.
	fence := s.appMutationFence(slug)
	fence.Lock()
	err = s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "deleting"})
	fence.Unlock()
	if err != nil {
		return "", err
	}
	tombstoned = true
	if s.proxy != nil {
		s.proxy.ForgetRejects(slug)
	}
	if s.traceBuffer != nil {
		s.traceBuffer.Forget(slug)
	}
	if s.metrics != nil {
		s.metrics.ForgetApp(slug)
	}
	// This removal does not take the backup fence, unlike version/bundle
	// pruning: a concurrent backup's DB snapshot either lists this app's
	// active deployment or it doesn't. If it doesn't (the tombstone above
	// landed first), a missing app is not a concern for the archive. If it
	// does (the snapshot ran first), the archive's Verify cross-check
	// (verifyActiveBundlesArchived) catches a bundle directory this call
	// removed from under it: it reads as a real corruption to guard against,
	// not silent data loss, and app deletion is rare enough that a
	// skip-and-retry model like retention pruning's is not worth the added
	// state here.
	if cleanupErr := storage.OnAppDelete(s.cfg, slug); cleanupErr != nil {
		detail := "deferred cleanup: " + cleanupErr.Error()
		slog.Error("app delete cleanup failed; tombstone retained for reconcile", "slug", slug, "err", cleanupErr)
		return detail, nil
	}
	if secErr := s.cleanupAppSecrets(ctx, app.ID); secErr != nil {
		detail := "deferred provider cleanup: " + secErr.Error()
		slog.Error("app delete provider cleanup failed; tombstone retained for reconcile", "slug", slug, "err", secErr)
		return detail, nil
	}
	// A request that authorized against this app before the tombstone may
	// still hold the fence; the row, and with it the slug, stays until it
	// has finished.
	fence.Lock()
	err = s.store.DeleteApp(slug)
	fence.Unlock()
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		detail := "row delete deferred: " + err.Error()
		slog.Error("app delete: row removal failed after cleanup; tombstone retained", "slug", slug, "err", err)
		return detail, nil
	}
	return "", nil
}

func (s *Server) handleStopApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	// Serialize with any in-flight deploy/restart on this slug and pin the
	// authorized app identity before recording intent. A reused slug must not
	// receive a stop authorized for the app that previously occupied it.
	release := s.acquireDeployLock(slug)
	defer release()
	app, ok = s.rereadAuthorizedApp(w, r, slug, app.ID)
	if !ok {
		return
	}
	previousStatus := app.Status
	if err := s.guardActivationLifecycle(app.ID, "stop "+slug); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	// Stop every active or draining generation and retain durable identities if
	// physical termination cannot be confirmed. Dropping proxy metadata first
	// would otherwise strand an old generation.
	if s.manager != nil {
		if err := s.confirmAppConsumersStopped(app); err != nil {
			writeError(w, http.StatusConflict, "app processes could not be confirmed stopped: "+err.Error())
			return
		}
	}
	if s.proxy != nil {
		s.proxy.Deregister(slug)
	}

	// Mark all replica rows as stopped so GET /api/apps/:slug reflects
	// consistent state immediately after the manual stop.
	if replicas, err := s.store.ListReplicas(app.ID); err != nil {
		slog.Error("list replicas on stop", "slug", slug, "err", err)
	} else {
		for _, rep := range replicas {
			if err := s.store.UpsertReplica(db.UpsertReplicaParams{
				AppID:        app.ID,
				Index:        rep.Index,
				Status:       "stopped",
				DesiredState: "stopped",
			}); err != nil {
				slog.Error("upsert replica on stop", "slug", slug, "index", rep.Index, "err", err)
			}
		}
	}

	// Update DB status and clear port/PID.
	if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{
		OperatorStopped: true,
		Slug:            slug,
		Status:          "stopped",
		// Port and PID left nil to clear them in the DB.
	}); err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}

	app, err := s.store.GetAppBySlug(slug)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}

	u := auth.UserFromContext(r.Context())
	if u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "stop",
			ResourceType: "app",
			ResourceID:   slug,
			Detail: db.AuditDetail(map[string]any{
				"previous_status": previousStatus,
			}),
			IPAddress: s.ClientIP(r),
		})
	}
	s.decorateAppForCaller(u, app)
	writeJSON(w, http.StatusOK, app)
}

// handleSleepApp puts a running app to sleep: the pool is released and the app
// becomes "hibernated", so the next request transparently wakes it. That is the
// difference from stop, which is terminal and serves visitors a stopped page
// until an operator starts the app again.
func (s *Server) handleSleepApp(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	if s.sleepNow == nil {
		writeError(w, http.StatusServiceUnavailable, "sleep is unavailable on this server")
		return
	}
	// Captured before the post-sleep reload overwrites app, so the event says
	// which state the operator put to sleep rather than the hibernated state it
	// ends in, which is the same for every sleep and therefore records nothing.
	previousStatus := app.Status
	isolation := app.WorkerIsolation

	// Serialize with any in-flight deploy/restart/stop on this slug.
	release := s.acquireDeployLock(slug)
	defer release()
	if err := s.guardActivationLifecycle(app.ID, "sleep "+slug); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	if err := s.sleepNow(slug); err != nil {
		switch {
		case errors.Is(err, lifecycle.ErrAppNotRunning):
			writeError(w, http.StatusConflict, "app is not running")
		case errors.Is(err, lifecycle.ErrElasticNotSleepable):
			writeError(w, http.StatusConflict, "sleep is not supported for grouped or per-session worker isolation")
		case errors.Is(err, lifecycle.ErrSleepTeardownFailed):
			writeError(w, http.StatusConflict, "app did not stop; try again or use stop")
		default:
			writeInternal(w, r, "could not sleep app", err)
		}
		return
	}

	app, err := s.store.GetAppBySlug(slug)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}

	u := auth.UserFromContext(r.Context())
	if u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "sleep",
			ResourceType: "app",
			ResourceID:   slug,
			Detail: db.AuditDetail(map[string]any{
				"previous_status":  previousStatus,
				"worker_isolation": isolation,
			}),
			IPAddress: s.ClientIP(r),
		})
	}
	s.decorateAppForCaller(u, app)
	writeJSON(w, http.StatusOK, app)
}

func (s *Server) handleSetAppAccess(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	oldAccess := app.Access
	var req struct {
		Access string `json:"access"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !db.IsValidAppVisibility(req.Access) {
		writeError(w, http.StatusBadRequest, "access must be one of "+strings.Join(db.ValidAppVisibilities, ", "))
		return
	}
	if checkAppPreconditions(w, r, app) {
		return
	}
	if err := s.store.SetAppAccess(slug, req.Access); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	app, err := s.store.GetAppBySlug(slug)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	u := auth.UserFromContext(r.Context())
	if u != nil {
		accessDetail, _ := json.Marshal(map[string]string{"from": oldAccess, "to": req.Access})
		s.logAuditEvent(r, db.AuditEventParams{
			UserID: &u.ID, Action: "set_access", ResourceType: "app",
			ResourceID: slug, Detail: string(accessDetail), IPAddress: s.ClientIP(r), RunID: s.knownFleetRunID(r),
		})
	}
	s.decorateAppForCaller(u, app)
	writeJSON(w, http.StatusOK, app)
}

// handleTransferAppOwnership reassigns apps.owner_id. The gate is stricter
// than requireManageApp: only the current owner or a platform admin/operator
// may transfer (a manager-role member manages the app but does not own it,
// matching the owner-vs-collaborator split in comparable platforms). This is
// the offboarding path: transfer a leaver's apps, then delete the account.
// authorizeOwnershipTransfer answers whether the caller may transfer the
// ownership of the app at slug, writing the refusal when not.
func (s *Server) authorizeOwnershipTransfer(w http.ResponseWriter, r *http.Request, slug string) (*db.App, *auth.ContextUser, bool) {
	app, u, ok := s.requireViewApp(w, r, slug)
	if !ok || refuseTombstonedMutation(w, r, app) {
		return nil, nil, false
	}
	// A service credential's shared principal may own the app, but ownership is
	// not a credential-specific grant. Only an operator/admin credential may
	// perform this platform-level reassignment.
	if (u.IsServiceAccount() && !isPrivilegedAppOperator(u)) ||
		(!u.IsServiceAccount() && !isPrivilegedAppOperator(u) && app.OwnerID != u.ID) {
		writeError(w, http.StatusForbidden, "only the app's owner or a platform admin/operator can transfer ownership")
		return nil, nil, false
	}
	return app, u, true
}

// precheckOwnershipTransfer is the appMutationPrecheck of
// handleTransferAppOwnership.
func (s *Server) precheckOwnershipTransfer(w http.ResponseWriter, r *http.Request, slug string) bool {
	_, _, ok := s.authorizeOwnershipTransfer(w, r, slug)
	return ok
}

func (s *Server) handleTransferAppOwnership(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, u, ok := s.authorizeOwnershipTransfer(w, r, slug)
	if !ok {
		return
	}
	s.mutationAuthorized(r)
	var req struct {
		UserID   int64  `json:"user_id"`
		Username string `json:"username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	var target *db.User
	var err error
	switch {
	case req.UserID != 0:
		target, err = s.store.GetUserByID(req.UserID)
	case req.Username != "":
		target, err = s.store.GetUserByUsername(req.Username)
	default:
		writeError(w, http.StatusBadRequest, "user_id or username is required")
		return
	}
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "user not found")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	if target.PrincipalType == "service_account" {
		writeError(w, http.StatusForbidden, "cannot transfer ownership to a system user")
		return
	}
	// Both the write and the re-read below target the row authorized above by
	// its ID, never by slug: the app may have been deleted and its slug taken
	// by another user's app since it was authorized.
	unchanged := target.ID == app.OwnerID
	if !unchanged {
		err := s.store.TransferAppOwner(app.ID, app.OwnerID, target.ID)
		if errors.Is(err, db.ErrAppOwnerChanged) {
			s.writeOwnershipTransferConflict(w, r, app.ID)
			return
		}
		if err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
		s.logAuditEvent(r, db.AuditEventParams{
			UserID: &u.ID, Action: "transfer_ownership", ResourceType: "app",
			ResourceID: slug,
			Detail:     fmt.Sprintf("from_user_id=%d to_user_id=%d to_username=%s", app.OwnerID, target.ID, target.Username),
			IPAddress:  s.ClientIP(r),
		})
	}
	app, err = s.store.GetAppByID(app.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if refuseTombstonedMutation(w, r, app) {
		return
	}
	// A transfer to the owner seen at authorization writes nothing, so it
	// succeeds only if that user still owns the app: one that moved meanwhile
	// is the conflict the write would have met.
	if unchanged && app.OwnerID != target.ID {
		writeError(w, http.StatusConflict, ownerChangedInFlight)
		return
	}
	// Decorated against the row as it now stands, so a former owner who handed
	// the app to someone else is told can_manage=false rather than keeping the
	// controls the transfer just took away.
	s.decorateAppForCaller(u, app)
	writeJSON(w, http.StatusOK, app)
}

// writeOwnershipTransferConflict answers a transfer whose conditional write
// found app appID changed since it was authorized: 404 when it is gone, the
// tombstone's 409 when a deletion has begun, and otherwise 409 because its
// owner changed, so the authorization the caller passed no longer holds.
// ownerChangedInFlight answers an ownership transfer whose app changed owner
// after the transfer was authorized.
const ownerChangedInFlight = "the app's owner changed while this request was in flight; reload the app and retry"

func (s *Server) writeOwnershipTransferConflict(w http.ResponseWriter, r *http.Request, appID int64) {
	app, err := s.store.GetAppByID(appID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if refuseTombstonedMutation(w, r, app) {
		return
	}
	writeError(w, http.StatusConflict, ownerChangedInFlight)
}

func (s *Server) handleGrantAppAccess(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	var req struct {
		UserID   int64   `json:"user_id"`
		Username string  `json:"username"`
		Role     *string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	// Resolve a username to its id server-side, under this manage-gated handler,
	// so granting access never requires a separate broadly-readable user-lookup
	// endpoint (the previous flow's enumeration primitive).
	userID := req.UserID
	switch {
	case userID != 0:
		// Verify the supplied id exists.
		if _, err := s.store.GetUserByID(userID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "user not found")
				return
			}
			writeInternal(w, r, "internal server error", err)
			return
		}
	case req.Username != "":
		// GetUserByUsername also confirms existence, so no second lookup is needed.
		u, err := s.store.GetUserByUsername(req.Username)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "user not found")
				return
			}
			writeInternal(w, r, "internal server error", err)
			return
		}
		userID = u.ID
	default:
		writeError(w, http.StatusBadRequest, "user_id or username is required")
		return
	}
	// POST is additive. With no role field we add the member (a NEW member
	// defaults to viewer) and never change an existing member's role - use
	// PATCH /members/{user_id} for that. An explicit role sets the role
	// (upsert) and, like PATCH, may not target the caller's own membership.
	auditDetail := fmt.Sprintf("user_id=%d", userID)
	if req.Role == nil {
		if err := s.store.GrantAppAccess(slug, userID); err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
	} else {
		role := *req.Role
		if !db.IsValidMemberRole(role) {
			writeError(w, http.StatusBadRequest, "role must be one of "+strings.Join(db.ValidMemberRoles, ", "))
			return
		}
		if caller := auth.UserFromContext(r.Context()); caller != nil && caller.ID == userID {
			writeError(w, http.StatusForbidden, "cannot change your own role")
			return
		}
		if err := s.store.GrantAppAccessWithRole(slug, userID, role); err != nil {
			writeInternal(w, r, "internal server error", err)
			return
		}
		auditDetail = fmt.Sprintf("user_id=%d role=%s", userID, role)
	}
	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "grant_access",
			ResourceType: "app",
			ResourceID:   slug,
			Detail:       auditDetail,
			IPAddress:    s.ClientIP(r),
		})
	}
	// On a private app the grant is what admits the user, so it needs no
	// caveat. On a shared or public app viewing is already open to everyone,
	// so advertise (on the same header group grants use; the 204 carries no
	// body) what the grant still controls.
	if audience := openVisibilityAudience(app.Access); audience != "" {
		w.Header().Set("X-ShinyHub-Warning", fmt.Sprintf(
			"app is %s; %s can already view it (membership matters for the manager role and if the app is made private)",
			app.Access, audience))
	}
	w.WriteHeader(http.StatusNoContent)
}

// openVisibilityAudience names who can already view an app whose visibility
// admits everyone, or returns "" for private (where grants are the gate).
func openVisibilityAudience(access string) string {
	switch access {
	case "shared":
		return "all signed-in users"
	case "public":
		return "anyone"
	}
	return ""
}

func (s *Server) handleRevokeAppAccess(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if _, ok := s.requireManageApp(w, r, slug); !ok {
		return
	}

	var userID int64

	// Prefer the path parameter when present (DELETE /api/apps/{slug}/members/{user_id}).
	// Fall back to parsing the JSON body for backward compatibility.
	if pathUserID := chi.URLParam(r, "user_id"); pathUserID != "" {
		id, err := strconv.ParseInt(pathUserID, 10, 64)
		if err != nil || id == 0 {
			writeError(w, http.StatusBadRequest, "invalid user_id")
			return
		}
		userID = id
	} else {
		var req struct {
			UserID   int64  `json:"user_id"`
			Username string `json:"username"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad request")
			return
		}
		if req.UserID == 0 && req.Username != "" {
			u, err := s.store.GetUserByUsername(req.Username)
			if err != nil {
				if errors.Is(err, db.ErrNotFound) {
					writeError(w, http.StatusNotFound, "user not found")
					return
				}
				writeInternal(w, r, "internal server error", err)
				return
			}
			req.UserID = u.ID
		}
		if req.UserID == 0 {
			writeError(w, http.StatusBadRequest, "user_id or username is required")
			return
		}
		userID = req.UserID
	}

	// A caller cannot remove their own membership (mirrors the self-role-change
	// guard): self-removal is a footgun that can strand a manager out of an app.
	if caller := auth.UserFromContext(r.Context()); caller != nil && caller.ID == userID {
		writeError(w, http.StatusForbidden, "cannot remove your own access")
		return
	}

	if err := s.store.RevokeAppAccess(slug, userID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			// The outcome (user has no access) is already in place; the repeat is
			// idempotent. Return 204 so callers can safely re-run revoke.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}

	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "revoke_access",
			ResourceType: "app",
			ResourceID:   slug,
			Detail:       fmt.Sprintf("user_id=%d", userID),
			IPAddress:    s.ClientIP(r),
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSetMemberRole(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if _, ok := s.requireManageApp(w, r, slug); !ok {
		return
	}
	userID, err := strconv.ParseInt(chi.URLParam(r, "user_id"), 10, 64)
	if err != nil || userID == 0 {
		writeError(w, http.StatusBadRequest, "invalid user_id")
		return
	}
	// A caller cannot change their own member role (mirrors handlePatchUser):
	// self-demotion is a footgun that can strand a manager out of an app.
	if caller := auth.UserFromContext(r.Context()); caller != nil && caller.ID == userID {
		writeError(w, http.StatusForbidden, "cannot change your own role")
		return
	}
	var req struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !db.IsValidMemberRole(req.Role) {
		writeError(w, http.StatusBadRequest, "role must be one of "+strings.Join(db.ValidMemberRoles, ", "))
		return
	}
	if err := s.store.SetMemberRole(slug, userID, req.Role); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "member not found")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID:       &u.ID,
			Action:       "set_member_role",
			ResourceType: "app",
			ResourceID:   slug,
			Detail:       fmt.Sprintf("user_id=%d role=%s", userID, req.Role),
			IPAddress:    s.ClientIP(r),
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

type appGroupRuleResponse struct {
	Group  string `json:"group"`
	Role   string `json:"role"`
	Source string `json:"source"`
}

func (s *Server) handleGetAppGroupAccess(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if _, ok := s.requireManageApp(w, r, slug); !ok {
		return
	}
	rules, err := s.store.ListAppGroupAccess(slug)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	resp := make([]appGroupRuleResponse, len(rules))
	for i, rule := range rules {
		resp[i] = appGroupRuleResponse{Group: rule.Group, Role: rule.Role, Source: rule.Source}
	}
	limit, offset := parsePagination(r)
	writeList(w, resp, limit, offset, nil)
}

func (s *Server) handleGrantAppGroupAccess(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, ok := s.requireManageApp(w, r, slug)
	if !ok {
		return
	}
	var req struct {
		Group string `json:"group"`
		Role  string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	req.Group = strings.TrimSpace(req.Group)
	if req.Group == "" {
		writeError(w, http.StatusBadRequest, "group is required")
		return
	}
	role := req.Role
	if role == "" {
		role = "viewer"
	}
	if !db.IsValidMemberRole(role) {
		writeError(w, http.StatusBadRequest, "role must be one of "+strings.Join(db.ValidMemberRoles, ", "))
		return
	}
	if err := s.store.GrantAppGroupAccess(slug, req.Group, role, "manual"); err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID: &u.ID, Action: "grant_group_access", ResourceType: "app",
			ResourceID: slug, Detail: fmt.Sprintf("group=%s role=%s", req.Group, role),
			IPAddress: s.ClientIP(r),
		})
	}
	if app.Access == "public" || app.Access == "shared" {
		w.Header().Set("X-ShinyHub-Warning", "app is "+app.Access+"; group rules grant access but do not restrict viewing")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRevokeAppGroupAccess(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if _, ok := s.requireManageApp(w, r, slug); !ok {
		return
	}
	group := chi.URLParam(r, "group")
	if group == "" {
		var req struct {
			Group string `json:"group"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad request")
			return
		}
		group = strings.TrimSpace(req.Group)
	}
	if group == "" {
		writeError(w, http.StatusBadRequest, "group is required")
		return
	}
	// Manifest-sourced rules are managed by the bundle; the API must not delete
	// them (the next deploy would re-create them anyway). Direct callers get a
	// clear 409 instead of a surprising transient removal.
	rules, err := s.store.ListAppGroupAccess(slug)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	for _, ru := range rules {
		if ru.Group == group && ru.Source == "manifest" {
			writeError(w, http.StatusConflict, "this group rule is managed by the bundle manifest; remove it from shinyhub.toml")
			return
		}
	}
	if err := s.store.RevokeAppGroupAccess(slug, group); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "group rule not found")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	if u := auth.UserFromContext(r.Context()); u != nil {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID: &u.ID, Action: "revoke_group_access", ResourceType: "app",
			ResourceID: slug, Detail: fmt.Sprintf("group=%s", group), IPAddress: s.ClientIP(r),
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

type appMemberResponse struct {
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"`
}

func (s *Server) handleGetMembers(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if _, ok := s.requireManageApp(w, r, slug); !ok {
		return
	}
	limit, offset := parsePagination(r)
	// Fetch the full (bounded) member set; writeList paginates in-memory so the
	// envelope carries an accurate total.
	members, err := s.store.ListAppMembers(slug, 0, 0)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	resp := make([]appMemberResponse, len(members))
	for i, m := range members {
		resp[i] = appMemberResponse{UserID: m.UserID, Username: m.Username, Role: m.Role}
	}
	writeList(w, resp, limit, offset, nil)
}

type userLookupResponse struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

func (s *Server) handleGetUser(w http.ResponseWriter, r *http.Request) {
	// Username->id lookup is only needed by app operators granting access, so
	// restrict it to users who can manage apps. This stops a plain viewer (e.g.
	// an auto-provisioned OAuth account) from enumerating accounts.
	if !canCreateApps(auth.UserFromContext(r.Context())) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	username := chi.URLParam(r, "username")
	if username == "" {
		writeError(w, http.StatusBadRequest, "username is required")
		return
	}
	user, err := s.store.GetUserByUsername(username)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeInternal(w, r, "internal server error", err)
		return
	}
	writeJSON(w, http.StatusOK, userLookupResponse{ID: user.ID, Username: user.Username})
}

// workerPoolStatus is the live capacity view of an elastic app's worker pool,
// embedded in the app envelope as "worker_pool" and consumed by `apps show`
// and the dashboard. Ceiling is the admission ceiling:
// max_workers x sessions_per_worker.
type workerPoolStatus struct {
	Mode              string             `json:"mode"`
	SessionsPerWorker int                `json:"sessions_per_worker"`
	MaxWorkers        int                `json:"max_workers"`
	WarmSpareTarget   int                `json:"warm_spare_target"`
	Ceiling           int                `json:"ceiling"`
	Workers           []workerPoolWorker `json:"workers"`
}

type workerPoolWorker struct {
	SlotID int `json:"slot_id"`
	// Status is the proxy's routing view: booting, suspending, suspended,
	// resuming, running, or draining.
	Status    string `json:"status"`
	Sessions  int    `json:"sessions"`
	PID       int    `json:"pid,omitempty"`
	Port      int    `json:"port,omitempty"`
	WarmSpare bool   `json:"warm_spare,omitempty"`
}

// buildWorkerPool merges the proxy's live worker snapshot with the process
// manager's pid/port (keyed by slot: elastic spawns use the slot as the
// replica index). A worker whose process has not started yet omits pid/port
// rather than fabricating zeros.
func (s *Server) buildWorkerPool(slug string, snap proxy.ElasticPoolSnapshot) workerPoolStatus {
	var live []*process.ProcessInfo
	if s.manager != nil {
		live = s.manager.AllForSlug(slug)
	}
	out := workerPoolStatus{
		Mode:              snap.Mode,
		SessionsPerWorker: snap.SessionsPerWorker,
		MaxWorkers:        snap.MaxWorkers,
		WarmSpareTarget:   snap.WarmSpareTarget,
		Ceiling:           snap.MaxWorkers * snap.SessionsPerWorker,
		Workers:           make([]workerPoolWorker, 0, len(snap.Workers)),
	}
	for _, w := range snap.Workers {
		entry := workerPoolWorker{SlotID: w.SlotID, Status: w.Status, Sessions: w.Sessions, WarmSpare: w.WarmSpare}
		if w.SlotID >= 0 && w.SlotID < len(live) && live[w.SlotID] != nil {
			entry.PID = live[w.SlotID].PID
			entry.Port = live[w.SlotID].Port
		}
		out.Workers = append(out.Workers, entry)
	}
	// A process can briefly outlive its proxy slot while asynchronous teardown
	// runs (or expose an invariant violation if it persists). Do not make that
	// real host process disappear from observability: surface it as draining,
	// which truthfully says it is not admission capacity. This also makes a
	// manager/proxy divergence diagnosable without a host-level ps trace.
	seen := make(map[int]bool, len(out.Workers))
	for _, w := range out.Workers {
		seen[w.SlotID] = true
	}
	for idx, info := range live {
		if info == nil || seen[idx] {
			continue
		}
		out.Workers = append(out.Workers, workerPoolWorker{
			SlotID: idx, Status: "draining", PID: info.PID, Port: info.Port,
		})
	}
	sort.Slice(out.Workers, func(i, j int) bool { return out.Workers[i].SlotID < out.Workers[j].SlotID })
	return out
}

type replicaMetrics struct {
	DataGeneration int64  `json:"data_generation,omitempty"`
	Index          int    `json:"index"`
	Status         string `json:"status"`
	DesiredState   string `json:"desired_state,omitempty"`
	PID            int    `json:"pid,omitempty"`
	// CPUPercent is the replica's CPU rate since the previous poll, where 100 is
	// one fully busy core. It is null when no rate is available yet, which covers
	// the first poll after a replica starts and every tier that cannot report one.
	// The key is always present, and never omitempty: an app sitting at a true 0%
	// is a different fact from an app whose usage is unknown, and omitempty would
	// render both as an absent key.
	CPUPercent   *float64 `json:"cpu_percent"`
	CPUSaturated bool     `json:"cpu_saturated"`
	RunID        string   `json:"-"`
	RSSBytes     int64    `json:"rss_bytes,omitempty"`
	// StartupPeakRSSBytes is the durable healthy cold-start high-water mark
	// used by scheduled-roll surge admission. It remains visible when live
	// metrics are temporarily unavailable.
	StartupPeakRSSBytes int64 `json:"startup_peak_rss_bytes,omitempty"`
	// Linux native replicas additionally expose proportional set size (PSS),
	// unique/private memory (USS), and proportionally attributed swap. These are
	// pointers so unsupported backends remain distinguishable from a real zero.
	PSSBytes                 *int64 `json:"pss_bytes"`
	USSBytes                 *int64 `json:"uss_bytes"`
	SwapPSSBytes             *int64 `json:"swap_pss_bytes"`
	MemoryAttributionPartial bool   `json:"memory_attribution_partial"`
	// Sessions is the proxy's best-effort live connection count for this
	// replica. Omitted (and -1 internally) when the replica slot is empty.
	Sessions int64  `json:"sessions"`
	Tier     string `json:"tier,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Reason is a presentation-only explanation for a degraded replica, e.g.
	// "worker unavailable" for a replica lost to a dead worker with no healthy
	// replacement. Empty for healthy replicas. Mirrors db.Replica.Reason so the
	// live poll stays consistent with the app envelope.
	Reason           string          `json:"reason,omitempty"`
	ExitCode         *int            `json:"exit_code,omitempty"`
	Signal           string          `json:"signal,omitempty"`
	ExitSignal       string          `json:"exit_signal,omitempty"`
	ExitReason       string          `json:"exit_reason,omitempty"`
	RestartCount     int             `json:"restart_count"`
	CrashCount       int             `json:"crash_count"`
	LastExit         *db.ReplicaExit `json:"last_exit,omitempty"`
	MetricsAvailable bool            `json:"metrics_available"`
	// Effective resource limits mirror the placement-aware pair deployment
	// resolves for the app. A zero limit is genuinely unlimited; it is not the
	// nullable "inherit" value stored on the app. EnforcementKnown distinguishes
	// an unenforced native cgroup limit from a test/API-only server that has no
	// runtime authority to answer.
	EffectiveMemoryLimitMB   int  `json:"effective_memory_limit_mb"`
	EffectiveCPUQuotaPercent int  `json:"effective_cpu_quota_percent"`
	MemoryLimitEnforced      bool `json:"memory_limit_enforced"`
	CPUQuotaEnforced         bool `json:"cpu_quota_enforced"`
	ResourceEnforcementKnown bool `json:"resource_enforcement_known"`
}

// autoscaleStatus is the live autoscale state returned in the metrics poll and
// app envelope. Timestamps are pointers so they marshal as null when absent.
type autoscaleStatus struct {
	LastActionAt  *time.Time `json:"last_action_at"`
	LastAction    string     `json:"last_action"`
	InCooldown    bool       `json:"in_cooldown"`
	CooldownUntil *time.Time `json:"cooldown_until"`
}

type metricsResponse struct {
	GeneratedAt time.Time `json:"generated_at"`
	// Status is the app-level status: "running" if any replica is running,
	// otherwise the dominant replica status (or the DB-recorded status if
	// no replicas are tracked yet).
	Status string `json:"status"`
	// DesiredStatus preserves the database lifecycle intent when Status is an
	// observational value such as idle, degraded, or crashed.
	DesiredStatus string `json:"desired_status"`
	// Deploying is true while a deployment or rollback for this app is
	// actively executing on this instance (see Server.appDeploying). The
	// dashboard's 10s poll uses it to flip the card badge to "Deploying"
	// and back without a page reload. Not omitempty: the poll must be able
	// to clear the badge with an explicit false.
	Deploying bool `json:"deploying"`
	// LastDeploymentStatus mirrors the app's newest deployment-row status
	// ("succeeded"/"failed"/"pending"/"blocked", "" when never deployed) so the poll
	// can keep the badge model honest: a first deploy that fails while
	// watched flips the card to "Failed" instead of quietly reverting to
	// "Awaiting deploy".
	LastDeploymentStatus string `json:"last_deployment_status,omitempty"`
	// SessionsCap is the per-replica session cap currently in effect for
	// this pool. 0 means uncapped. For elastic (grouped/per_session) pools it
	// is the per-worker cap, so the admission ceiling is
	// MaxWorkers x SessionsCap.
	SessionsCap     int   `json:"sessions_cap"`
	ReplicasDesired int   `json:"replicas_desired"`
	ResizeRetrySeq  int64 `json:"resize_retry_seq"`
	ReplicasRunning int   `json:"replicas_running"`
	WorkersRunning  int   `json:"workers_running"`
	SessionsCeiling int   `json:"sessions_ceiling"`
	// WorkerIsolation and MaxWorkers describe the elastic pool when the app
	// runs grouped/per_session isolation; omitted for multiplex.
	WorkerIsolation   string           `json:"worker_isolation,omitempty"`
	MaxWorkers        int              `json:"max_workers,omitempty"`
	Replicas          []replicaMetrics `json:"replicas"`
	CPUCores          *float64         `json:"cpu_cores"`
	CPUCapacityCores  *float64         `json:"cpu_capacity_cores"`
	CPUCapacitySource string           `json:"cpu_capacity_source,omitempty"`
	CPUHostCores      *float64         `json:"cpu_host_cores"`
	// A disabled fixed-cadence collector cannot establish a sustained hot streak.
	CPUSaturationAvailable bool             `json:"cpu_saturation_available"`
	MetricsAvailable       bool             `json:"metrics_available"`
	AutoscaleStatus        *autoscaleStatus `json:"autoscale_status"`
	// AutoscaleActiveSessions uses the same local or fleet-wide session signal
	// as the autoscale controller. Nil means no usable signal is available.
	AutoscaleActiveSessions *int64 `json:"autoscale_active_sessions,omitempty"`
	// EffectiveAutoscaleMaxReplicas includes the runtime ceiling, which may
	// have been lowered since the app policy was saved. Elastic workers are
	// demand-managed instead; zero means replica autoscaling does not apply.
	EffectiveAutoscaleMaxReplicas int `json:"effective_autoscale_max_replicas"`
	// Legacy fields preserved so existing clients (dashboard card poller)
	// keep working while they adopt the per-replica view. These mirror the
	// first running replica, and every one of them is meaningless (and
	// omitted) when there isn't one: no confirmed reader of this response
	// keys off their presence rather than their value, so omitempty on the
	// pointer fields collapses "no running replica to mirror" and "mirrored
	// a running replica with no rate yet" into the one signal both cases
	// already share, null, instead of paying for the key on every
	// mostly-stopped app in a batch metrics poll.
	PID                      int      `json:"pid,omitempty"`
	CPUPercent               *float64 `json:"cpu_percent,omitempty"`
	RSSBytes                 int64    `json:"rss_bytes,omitempty"`
	PSSBytes                 *int64   `json:"pss_bytes,omitempty"`
	USSBytes                 *int64   `json:"uss_bytes,omitempty"`
	SwapPSSBytes             *int64   `json:"swap_pss_bytes,omitempty"`
	MemoryAttributionPartial bool     `json:"memory_attribution_partial"`
}

// buildAutoscaleStatus computes the autoscale_status object from the latest
// audit event. When found is false (no scale events yet), returns a zero-state
// object with safe defaults so the client never has to branch on a missing key.
func buildAutoscaleStatus(event db.AuditEvent, found bool, cooldown time.Duration) autoscaleStatus {
	if !found {
		return autoscaleStatus{}
	}
	cooldownUntil := event.CreatedAt.Add(cooldown)
	inCooldown := time.Now().Before(cooldownUntil)
	action := "up"
	if event.Action == "autoscale_scale_down" {
		action = "down"
	}
	return autoscaleStatus{
		LastActionAt:  &event.CreatedAt,
		LastAction:    action,
		InCooldown:    inCooldown,
		CooldownUntil: &cooldownUntil,
	}
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	app, _, ok := s.requireViewApp(w, r, slug)
	if !ok {
		return
	}
	resp := s.buildAppMetrics(app)
	if app.AutoscaleEnabled && resp.WorkerIsolation == "" {
		resp.AutoscaleActiveSessions = s.autoscaleActiveSessions(slug, app.ID)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) effectiveAutoscaleMaxReplicas(app *db.App, servingMode string) int {
	if servingMode != "multiplex" {
		return 0
	}
	maximum := app.AutoscaleMaxReplicas
	runtimeMaximum := s.cfg.Runtime.MaxReplicas
	if runtimeMaximum <= 0 {
		runtimeMaximum = defaultMaxReplicas
	}
	if maximum > runtimeMaximum {
		maximum = runtimeMaximum
	}
	return maximum
}

func sumAutoscaleSessionCounts(counts []int64) *int64 {
	if len(counts) == 0 {
		return nil
	}
	var total int64
	for _, n := range counts {
		if n >= 0 { // A missing replica slot is not an active session.
			total += n
		}
	}
	return &total
}

// Match the controller's session source. Clustered controllers use fresh
// fleet rows; single-node controllers read the local proxy directly.
func (s *Server) autoscaleActiveSessions(slug string, appID int64) *int64 {
	if s.clustered {
		// FleetSignal also requires a registered proxy pool to resolve the
		// slug. Do not display a load that the controller cannot act on.
		if s.proxy == nil || s.proxy.ReplicaSessionCounts(slug) == nil {
			return nil
		}
		counts, _, err := s.store.AppFleetLoad(appID, int64(proxy.ReplicaSessionStaleCutoff.Seconds()), "")
		if err != nil {
			slog.Warn("autoscale session metrics query", "slug", slug, "err", err)
			return nil
		}
		return sumAutoscaleSessionCounts(counts)
	}
	if s.proxy == nil {
		return nil
	}
	return sumAutoscaleSessionCounts(s.proxy.ReplicaSessionCounts(slug))
}

// Capture each live pool once so the slot measurements and rendered rows
// refer to the same snapshot. Multiplex apps need no generation lookup.
type elasticMetrics struct {
	pool  proxy.ElasticPoolSnapshot
	slots map[int]db.DeploymentReplicaMetrics
}

func (s *Server) elasticMetricsForApps(apps []*db.App) map[int64]*elasticMetrics {
	if s.proxy == nil {
		return nil
	}
	var ids []int64
	pools := make(map[int64]*elasticMetrics)
	for _, app := range apps {
		if snap, ok := s.proxy.ElasticWorkersSnapshot(app.Slug); ok {
			pools[app.ID] = &elasticMetrics{pool: snap}
			ids = append(ids, app.ID)
		}
	}
	slots, err := s.store.DeploymentReplicaMetricsForApps(ids)
	if err != nil {
		// Peak RSS and generation are optional. The proxy still knows the
		// active slots and session counts when the ledger is unavailable.
		slog.Warn("elastic worker metrics query", "err", err)
		return pools
	}
	for id, pool := range pools {
		pool.slots = slots[id]
	}
	return pools
}

type appMetricsInputs struct {
	replicas       []*db.Replica
	servingMode    string
	elastic        *elasticMetrics
	autoscaleEvent db.AuditEvent
	autoscaleFound bool
}

func (s *Server) buildAppMetrics(app *db.App) metricsResponse {
	dbReplicas, _ := s.store.ListReplicas(app.ID)
	ev, found, err := s.store.LatestAutoscaleEvent(app.Slug)
	if err != nil {
		slog.Warn("autoscale status metrics query", "err", err)
	}
	mode, _ := s.servingIsolation(app)
	pools := s.elasticMetricsForApps([]*db.App{app})
	return s.buildAppMetricsFrom(app, appMetricsInputs{
		replicas: dbReplicas, servingMode: mode, elastic: pools[app.ID],
		autoscaleEvent: ev, autoscaleFound: found,
	})
}

// buildAppMetricsFrom merges prefetched database and pool observations with
// live process measurements for both the detail view and dashboard cards.
func (s *Server) buildAppMetricsFrom(app *db.App, in appMetricsInputs) metricsResponse {
	slug, dbReplicas := app.Slug, in.replicas
	// Work on a copy: batch metrics receives the same app pointers other handler
	// code may still use, and observational decoration must stay request-local.
	observedApp := *app
	s.decorateAppWithIsolation(&observedApp, in.servingMode)
	resp := metricsResponse{
		GeneratedAt:                   time.Now().UTC(),
		Status:                        app.Status,
		DesiredStatus:                 app.Status,
		Deploying:                     observedApp.Deploying,
		LastDeploymentStatus:          app.LastDeploymentStatus,
		ReplicasDesired:               app.Replicas,
		ResizeRetrySeq:                s.resizeRetrySeq(app, dbReplicas, in.servingMode),
		SessionsCeiling:               observedApp.SessionsCeiling,
		Replicas:                      []replicaMetrics{},
		EffectiveAutoscaleMaxReplicas: s.effectiveAutoscaleMaxReplicas(app, in.servingMode),
	}
	if observedApp.EffectiveWorkerIsolation != "multiplex" {
		resp.WorkerIsolation = observedApp.EffectiveWorkerIsolation
		resp.MaxWorkers = app.WorkerMaxWorkers
	}

	if s.manager == nil {
		for _, rep := range dbReplicas {
			rm := replicaMetrics{
				Index: rep.Index, Status: rep.Status, DesiredState: rep.DesiredState,
				Tier: rep.Tier, Provider: rep.Provider, Sessions: -1,
				LastExit: rep.LastExit, StartupPeakRSSBytes: rep.StartupPeakRSSBytes,
			}
			if rep.Status == "crashed" || rep.Status == db.ReplicaStatusLost {
				rm.Reason, rm.ExitCode, rm.Signal, rm.RestartCount = rep.Reason, rep.ExitCode, rep.Signal, rep.RestartCount
				rm.CrashCount = rep.CrashCount
				rm.ExitSignal, rm.ExitReason = rep.ExitSignal, rep.ExitReason
			}
			resp.Replicas = append(resp.Replicas, rm)
		}
	}

	var sessionCounts []int64
	if s.proxy != nil {
		sessionCounts = s.proxy.ReplicaSessionCounts(slug)
		resp.SessionsCap = s.proxy.PoolCap(slug)
	}

	var infos []*process.ProcessInfo
	if s.manager != nil {
		infos = s.manager.AllForSlug(slug)
	}

	// Sessions-count slice may be shorter than infos if SetPoolSize raced
	// with a Deregister; clamp lookups to avoid out-of-range reads.
	sessionAt := func(i int) int64 {
		if i < len(sessionCounts) {
			return sessionCounts[i]
		}
		return -1
	}

	anyRunning := false
	for i, info := range infos {
		rm := replicaMetrics{Index: i, DesiredState: "running", Sessions: sessionAt(i)}
		if info == nil {
			rm.Status = string(process.StatusStopped)
			resp.Replicas = append(resp.Replicas, rm)
			continue
		}
		rm.Status = string(info.Status)
		rm.PID = info.PID
		rm.RunID = info.LogRunID
		if rm.RunID == "" {
			rm.RunID = strconv.Itoa(info.PID)
		}
		rm.Tier = info.Tier
		rm.Provider = info.Provider
		if verdict, ok := s.manager.LastExit(slug, i); ok {
			rm.LastExit = &db.ReplicaExit{
				Replica: i, ObservedAt: &verdict.At, RunID: verdict.RunID, ExitCode: verdict.ExitCode,
				Signal: verdict.Signal, Reason: verdict.Reason,
				OOMKilled: verdict.OOMKilled, CrashCount: verdict.RestartCount,
			}
			if info.Status == process.StatusCrashed {
				rm.ExitCode, rm.Signal = verdict.ExitCode, verdict.Signal
				rm.RestartCount, rm.Reason = verdict.RestartCount, verdict.Reason
				rm.CrashCount = verdict.RestartCount
				rm.ExitSignal, rm.ExitReason = verdict.Signal, verdict.Reason
			}
		}
		if info.Status == process.StatusRunning {
			if handle, ok := s.manager.HandleReplica(slug, i); ok {
				if stats, err := s.sampler.Sample(handle); err == nil {
					rm.CPUPercent = stats.CPUPercent
					rm.RSSBytes = stats.RSSBytes
					rm.PSSBytes = stats.PSSBytes
					rm.USSBytes = stats.USSBytes
					rm.SwapPSSBytes = stats.SwapPSSBytes
					rm.MemoryAttributionPartial = stats.AttributionPartial
					// MetricsAvailable is true only when the sample succeeded for a
					// PID-backed handle; a zero PID (Fargate/remote_docker) or a
					// failed sample both mean live CPU/RAM are not available.
					rm.MetricsAvailable = handle.PID != 0
				} else {
					// Sampling is observability, not a process-health verdict.
					// Permission, scan and runtime-stat failures do not prove
					// this manager-running process stopped. Keep it in the
					// running denominator with unavailable CPU so the app
					// total cannot silently become a partial sum.
					rm.MetricsAvailable = false
				}
			} else {
				rm.Status = string(process.StatusStopped)
			}
			if rm.Status == string(process.StatusRunning) && !anyRunning {
				anyRunning = true
				resp.PID = rm.PID
				resp.CPUPercent = rm.CPUPercent
				resp.RSSBytes = rm.RSSBytes
				resp.PSSBytes = rm.PSSBytes
				resp.USSBytes = rm.USSBytes
				resp.SwapPSSBytes = rm.SwapPSSBytes
				resp.MemoryAttributionPartial = rm.MemoryAttributionPartial
			}
		}
		resp.Replicas = append(resp.Replicas, rm)
		if rm.MetricsAvailable && rm.Status == string(process.StatusRunning) {
			resp.MetricsAvailable = true
		}
	}
	if anyRunning {
		resp.Status = string(process.StatusRunning)
	}

	// Elastic (grouped/per_session) pools: rebuild the rows from the proxy's
	// live capacity view. The multiplex session counters above never populate
	// for these pools (sessions stays -1), so per-worker bound-session counts
	// come from the pool snapshot; slots the proxy has reserved but whose
	// process has not started yet appear as "booting" rows, and manager
	// leftovers for terminated slots are dropped (elastic slot IDs are never
	// reused, so they would otherwise accumulate forever under worker churn).
	// sessions_cap becomes the per-worker cap: ceiling = max_workers x cap.
	elastic := in.elastic != nil
	if elastic {
		snap := in.elastic.pool
		resp.EffectiveAutoscaleMaxReplicas = 0
		resp.SessionsCap = snap.SessionsPerWorker
		resp.WorkerIsolation = snap.Mode
		resp.MaxWorkers = snap.MaxWorkers
		managerRow := make(map[int]replicaMetrics, len(resp.Replicas))
		for _, rm := range resp.Replicas {
			managerRow[rm.Index] = rm
		}
		rows := make([]replicaMetrics, 0, len(snap.Workers))
		for _, w := range snap.Workers {
			rm, tracked := managerRow[w.SlotID]
			if !tracked {
				rm = replicaMetrics{Index: w.SlotID, DesiredState: "running"}
			}
			if row, ok := in.elastic.slots[w.SlotID]; ok {
				rm.DataGeneration = row.DataGeneration
				rm.StartupPeakRSSBytes = row.StartupPeakRSSBytes
			}
			rm.Sessions = int64(w.Sessions)
			// The manager tracks process health; the proxy tracks routing.
			// Transitional routing states the manager cannot see (booting
			// before the process exists, draining) win the display;
			// otherwise the manager's health view stands.
			if w.Status != "running" || !tracked {
				rm.Status = w.Status
			}
			rows = append(rows, rm)
		}
		resp.Replicas = rows // snapshot order: sorted by slot
	}

	// Overlay DB lost-status onto the live, manager-sourced replica list. "lost"
	// is a DB-only concept the manager pool does not track, so without this the
	// poll would render a lost replica as "stopped" (or omit it when the pool is
	// empty) and drop the worker-unavailable reason the app envelope derives.
	// Overlay onto the matching slot when present, else append. Multiplex only:
	// elastic workers are never persisted to the replicas table, so for an
	// elastic pool every DB replica row is a stale leftover - and the
	// positional indexing below does not hold on the compacted elastic rows.
	if elastic {
		dbReplicas = nil
	}
	for _, rep := range dbReplicas {
		if rep.Index < len(resp.Replicas) && resp.Replicas[rep.Index].LastExit == nil {
			resp.Replicas[rep.Index].LastExit = rep.LastExit
		}
		if rep.Status != db.ReplicaStatusLost && rep.Status != "crashed" {
			continue
		}
		reason := rep.Reason
		if rep.Status == db.ReplicaStatusLost {
			reason = s.lostReplicaReason(rep.Tier)
		} else if reason == "" {
			reason = "replica process exited unexpectedly"
		}
		if rep.Index < len(resp.Replicas) {
			resp.Replicas[rep.Index].Status = rep.Status
			resp.Replicas[rep.Index].DesiredState = rep.DesiredState
			resp.Replicas[rep.Index].Reason = reason
			resp.Replicas[rep.Index].ExitCode = rep.ExitCode
			resp.Replicas[rep.Index].Signal = rep.Signal
			resp.Replicas[rep.Index].ExitSignal = rep.ExitSignal
			resp.Replicas[rep.Index].ExitReason = rep.ExitReason
			resp.Replicas[rep.Index].RestartCount = rep.RestartCount
			resp.Replicas[rep.Index].CrashCount = rep.CrashCount
			resp.Replicas[rep.Index].Tier = rep.Tier
			resp.Replicas[rep.Index].Provider = rep.Provider
			resp.Replicas[rep.Index].StartupPeakRSSBytes = rep.StartupPeakRSSBytes
			resp.Replicas[rep.Index].MetricsAvailable = false
		} else {
			resp.Replicas = append(resp.Replicas, replicaMetrics{
				Index:               rep.Index,
				Status:              rep.Status,
				DesiredState:        rep.DesiredState,
				Reason:              reason,
				ExitCode:            rep.ExitCode,
				Signal:              rep.Signal,
				ExitSignal:          rep.ExitSignal,
				ExitReason:          rep.ExitReason,
				RestartCount:        rep.RestartCount,
				CrashCount:          rep.CrashCount,
				Tier:                rep.Tier,
				Provider:            rep.Provider,
				StartupPeakRSSBytes: rep.StartupPeakRSSBytes,
				Sessions:            -1,
			})
		}
	}

	// Attach the app's deployment-resolved capacity to each final display row
	// after elastic and lost-replica overlays establish its provider tier.
	// Overview can compare usage with the configured per-replica ceiling and use
	// the row's tier to verify whether that provider actually enforces it.
	for i := range resp.Replicas {
		s.decorateReplicaResources(app, &resp.Replicas[i])
	}
	s.decorateCPUCapacity(slug, &resp)

	observationReplicas := make([]*db.Replica, 0, len(resp.Replicas))
	pool := elasticPool{Known: elastic}
	for _, rep := range resp.Replicas {
		observationReplicas = append(observationReplicas, &db.Replica{
			Index: rep.Index, Status: rep.Status, DesiredState: rep.DesiredState,
			Reason: rep.Reason, ExitCode: rep.ExitCode, Signal: rep.Signal,
			RestartCount: rep.RestartCount,
		})
		if elastic {
			pool.observe(rep.Status)
		}
	}
	resp.WorkersRunning = pool.Running
	s.decorateAppObservation(&observedApp, observationReplicas, pool)
	resp.Status = observedApp.Status
	resp.DesiredStatus = observedApp.DesiredStatus
	resp.ReplicasRunning = observedApp.ReplicasRunning

	metricsAS := buildAutoscaleStatus(in.autoscaleEvent, in.autoscaleFound, s.cfg.Runtime.Autoscale.Cooldown)
	resp.AutoscaleStatus = &metricsAS

	return resp
}

func (s *Server) decorateReplicaResources(app *db.App, rm *replicaMetrics) {
	tier := rm.Tier
	if tier == "" {
		tier = s.cfg.Runtime.DefaultTierName()
	}
	// Deployment resolves one placement-aware pair for the app and passes it to
	// every replica. Match that exact behavior here; resolving each row from its
	// tier would overstate precision for the documented multi-tier fallback.
	defaultMem, defaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	rm.EffectiveMemoryLimitMB = deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, defaultMem)
	rm.EffectiveCPUQuotaPercent = deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, defaultCPU)
	if s.manager != nil {
		rm.ResourceEnforcementKnown = true
		rm.MemoryLimitEnforced, rm.CPUQuotaEnforced = s.manager.ResourceEnforcement(tier)
	}
}

// decorateCPUCapacity keeps the legacy cpu_percent mirror intact while adding
// a complete, summed rate and the ceiling used by both browser and CLI views.
func (s *Server) decorateCPUCapacity(slug string, resp *metricsResponse) {
	resp.CPUCores = nil
	resp.CPUCapacityCores = nil
	resp.CPUCapacitySource = ""
	resp.CPUHostCores = nil
	resp.CPUSaturationAvailable = s.history != nil
	if s.hostCapacity != nil && s.hostCapacity.Cores > 0 {
		cores := s.hostCapacity.Cores
		resp.CPUHostCores = &cores
		resp.CPUCapacityCores = &cores
		resp.CPUCapacitySource = s.hostCapacity.CoresSource
	}
	var used, quota float64
	running, measured, limited := 0, 0, 0
	now := time.Now().Unix()
	for i := range resp.Replicas {
		r := &resp.Replicas[i]
		r.CPUSaturated = false
		if r.Status != "running" {
			continue
		}
		running++
		if r.CPUQuotaEnforced && r.EffectiveCPUQuotaPercent > 0 {
			limited++
			quota += float64(r.EffectiveCPUQuotaPercent) / 100
		}
		if r.CPUPercent == nil || !r.MetricsAvailable {
			continue
		}
		measured++
		used += *r.CPUPercent / 100
		ceiling := 100.0
		if r.CPUQuotaEnforced && r.EffectiveCPUQuotaPercent > 0 {
			ceiling = float64(r.EffectiveCPUQuotaPercent)
		}
		if s.history != nil {
			r.CPUSaturated = *r.CPUPercent >= 0.9*ceiling &&
				s.history.ReplicaCPUSaturated(slug, r.Index, r.RunID, now, ceiling)
		}
	}
	if running > 0 && limited == running && (resp.CPUHostCores == nil || quota <= *resp.CPUHostCores) {
		resp.CPUCapacityCores = &quota
		resp.CPUCapacitySource = "quota"
	}
	if running > 0 && measured == running {
		resp.CPUCores = &used
	}
}

// handleBatchMetrics returns the live metrics for many apps in one response,
// keyed by slug, so the dashboard populates every card's CPU/RAM/status with a
// single request instead of one round-trip per app. The slugs to report are
// taken from the comma-separated ?slugs= query (the cards currently on screen);
// any the caller may not view are silently skipped. With no ?slugs= it reports
// all apps visible to the caller.
func (s *Server) handleBatchMetrics(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	apps, err := s.metricAppsForUser(u, r.URL.Query().Get("slugs"))
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}

	// Prefetch each data set once for the visible cards.
	appIDs := make([]int64, 0, len(apps))
	slugs := make([]string, 0, len(apps))
	for _, app := range apps {
		appIDs = append(appIDs, app.ID)
		slugs = append(slugs, app.Slug)
	}
	replicasByApp, err := s.store.ListReplicasForApps(appIDs)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	autoscaleBySlug, err := s.store.LatestAutoscaleEventForSlugs(slugs)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}

	isolation := s.displayWorkerModes(apps)
	pools := s.elasticMetricsForApps(apps)

	out := make(map[string]metricsResponse, len(apps))
	for _, app := range apps {
		ev, found := autoscaleBySlug[app.Slug]
		resp := s.buildAppMetricsFrom(app, appMetricsInputs{
			replicas: replicasByApp[app.ID], servingMode: isolation[app.ID], elastic: pools[app.ID],
			autoscaleEvent: ev, autoscaleFound: found,
		})
		// The detail page opts in for this live signal. Avoid a fleet DB query
		// per card on the apps grid's ordinary batch poll.
		if len(apps) == 1 && app.AutoscaleEnabled && resp.WorkerIsolation == "" && r.URL.Query().Get("autoscale_load") == "1" {
			resp.AutoscaleActiveSessions = s.autoscaleActiveSessions(app.Slug, app.ID)
		}
		out[app.Slug] = resp
	}
	body := map[string]any{"metrics": out, "generated_at": time.Now().UTC()}
	// The host block is the scale Overview measures against when no app carries
	// an enforced per-replica limit. Omitted when unknown, so the dashboard can
	// say so rather than infer a size.
	if s.hostCapacity != nil {
		body["host"] = s.hostCapacity
	}
	writeJSON(w, http.StatusOK, body)
}

// HostCapacity is the size of the box ShinyHub runs on: how much CPU and memory
// exist in total, and which source reported each. Cores come from the cgroup
// quota, CPU affinity, or server.host_capacity_cores; memory from the cgroup
// limit, the host total, or server.host_capacity_memory_mb.
//
// This is a reporting scale, not a budget. Nothing is admitted or rejected
// against it; it exists so an operator with no per-app limits set still sees
// where the fleet sits.
//
// The memory pair is omitted rather than zeroed when no source could answer:
// "this host has no memory" is a plausible-looking value for something that is
// simply not known, and it would render as a full meter.
type HostCapacity struct {
	Cores        float64 `json:"cores"`
	CoresSource  string  `json:"cores_source"`
	MemoryMB     int     `json:"memory_mb,omitempty"`
	MemorySource string  `json:"memory_source,omitempty"`
}

// metricAppsForUser resolves a batch-observability request to the exact apps
// the caller may view. Live metrics and history share it so neither endpoint
// can drift into exposing a broader fleet than the apps list.
func (s *Server) metricAppsForUser(u *auth.ContextUser, rawSlugs string) ([]*db.App, error) {
	// Narrow a request-local copy so the same catalog query handles both
	// forms. An explicit list with no matches must stay restricted.
	filter := *u
	if raw := strings.TrimSpace(rawSlugs); raw != "" {
		filter.AppScopeRestricted = true
		filter.AppScope = nil
		var allowed map[string]bool
		if u.HasAppScopeRestriction() {
			allowed = make(map[string]bool, len(u.AppScope))
			for _, slug := range u.AppScope {
				allowed[slug] = true
			}
		}
		for part := range strings.SplitSeq(raw, ",") {
			slug := strings.TrimSpace(part)
			if slug != "" && (allowed == nil || allowed[slug]) {
				filter.AppScope = append(filter.AppScope, slug)
			}
		}
	}
	apps, _, err := s.listVisibleApps(&filter, 0, 0)
	return apps, err
}

func (s *Server) handleListDeployments(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if _, _, ok := s.requireViewApp(w, r, slug); !ok {
		return
	}
	limit, offset := parsePagination(r)
	deployments, total, err := s.store.ListDeploymentsBySlugPage(slug, limit, offset)
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return
	}
	writeListPage(w, deployments, total, limit, offset, nil)
}

// writeQuotaExceeded returns a 413 with structured detail so callers can
// surface the measured footprint alongside the configured quota.
func writeQuotaExceeded(w http.ResponseWriter, usedBytes int64, quotaMB int) {
	writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
		"error":    "app disk quota exceeded",
		"used_mb":  usedBytes / deploy.MiB,
		"quota_mb": quotaMB,
	})
}

// logQuotaRejected emits an audit record so operators can see when a deploy
// was rejected for quota reasons (and by whom).
func (s *Server) logQuotaRejected(r *http.Request, slug string, usedBytes int64) {
	var userID *int64
	if u := auth.UserFromContext(r.Context()); u != nil {
		userID = &u.ID
	}
	s.logAuditEvent(r, db.AuditEventParams{
		UserID:       userID,
		Action:       "deploy_rejected_quota",
		ResourceType: "app",
		ResourceID:   slug,
		Detail:       fmt.Sprintf("used=%d bytes, quota=%d MiB", usedBytes, s.cfg.Storage.AppQuotaMB),
		IPAddress:    s.ClientIP(r),
	})
}

// maxPaginationLimit bounds an explicit ?limit= value so a single request
// cannot force a handler to load and serialize an unbounded number of rows.
// It is applied once here so every caller of parsePagination inherits it.
const maxPaginationLimit = 500

// parsePagination extracts optional ?limit= and ?offset= query parameters.
// Returns 0 for both when absent, which callers interpret as "no pagination".
// A supplied limit above maxPaginationLimit is clamped down to it; an absent
// or non-positive limit is left at 0 so that existing "no bound" behavior is
// unaffected.
func parsePagination(r *http.Request) (limit, offset int) {
	if s := r.URL.Query().Get("limit"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			limit = v
			if limit > maxPaginationLimit {
				limit = maxPaginationLimit
			}
		}
	}
	if s := r.URL.Query().Get("offset"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			offset = v
		}
	}
	return limit, offset
}

// lostReplicaReason returns the presentation-only reason for a replica that is
// in the "lost" state, or "" when none applies. A lost replica whose tier has
// no healthy worker is stranded until one joins (the watchdog cannot re-place
// it), so surface "worker unavailable" to disambiguate that degraded state from
// a mid-heal lost slot. Shared by the app envelope and the live metrics poll so
// the two cannot diverge.
func (s *Server) lostReplicaReason(tier string) string {
	if s.workerReg == nil {
		return ""
	}
	if _, ok := s.workerReg.WorkerForTier(tier); !ok {
		return "worker unavailable"
	}
	return ""
}

// appTargetsFargate reports whether any tier this app is placed on uses the
// "fargate" runtime. Unlike allTiersFargate (which inspects the global config),
// this is per-app: it resolves the app's placement tiers and checks each one.
func (s *Server) appTargetsFargate(app *db.App) bool {
	for _, tier := range s.tiersForApp(app) {
		if rt, _ := s.cfg.Runtime.RuntimeForTier(tier); rt == "fargate" {
			return true
		}
	}
	return false
}

// allTiersFargate reports true when every declared runtime tier uses the
// "fargate" runtime. Used to scope write-time resource-ceiling enforcement to
// single-tier Fargate deployments where a single task-level ceiling applies to
// all replicas; mixed-tier deployments are guarded at RunTask time instead.
func (s *Server) allTiersFargate() bool {
	tiers := s.cfg.Runtime.TierOrder()
	if len(tiers) == 0 {
		return false
	}
	for _, t := range tiers {
		rt, _ := s.cfg.Runtime.RuntimeForTier(t)
		if rt != "fargate" {
			return false
		}
	}
	return true
}

// fargateLimitViolation returns a clear message when a per-app memory/CPU limit
// would exceed the Fargate task ceiling, or "" when there is none. It is gated on
// allTiersFargate (the platform's deliberate, single-answer rule: only an
// all-Fargate cluster has one task ceiling to check against; mixed-tier
// deployments are guarded at RunTask). Shared by the API PATCH and the manifest
// deploy paths so both reject up front rather than letting Fargate silently clamp
// (which would leave the DB/UI/audit claiming a higher limit than is enforced).
// nil mem/cpu are skipped (the field is not being set).
func (s *Server) fargateLimitViolation(memMB, cpuPct *int) string {
	if !s.allTiersFargate() {
		return ""
	}
	fc := s.cfg.Runtime.Fargate
	if memMB != nil && *memMB > 0 && fc.TaskMemoryMB > 0 && *memMB > fc.TaskMemoryMB {
		return fmt.Sprintf("memory_limit_mb %d exceeds the Fargate task ceiling of %d MiB (runtime.fargate.task_memory_mb); reduce the limit or raise the task definition", *memMB, fc.TaskMemoryMB)
	}
	if cpuPct != nil && *cpuPct > 0 && fc.TaskCPUUnits > 0 {
		// Integer division mirrors buildContainerOverride's conservative clamp.
		cpuUnits := (*cpuPct * 1024) / 100
		if cpuUnits > fc.TaskCPUUnits {
			return fmt.Sprintf("cpu_quota_percent %d%% (%d units) exceeds the Fargate task ceiling of %d units (runtime.fargate.task_cpu_units)", *cpuPct, cpuUnits, fc.TaskCPUUnits)
		}
	}
	return ""
}

// hasLiveReplica reports whether at least one replica process for slug is
// currently alive in the manager. When no manager is configured it returns
// true so callers that need a conservative default (e.g. the no-op branch of
// if_not_running) treat a missing manager as "running" and do not spuriously
// re-start the app.
func (s *Server) hasLiveReplica(slug string) bool {
	if s.manager == nil {
		return true
	}
	for _, p := range s.manager.AllForSlug(slug) {
		if p != nil {
			return true
		}
	}
	return false
}

// pruneAppCache releases the result cache namespaces of slug that no process
// or job can still be using. A failure only leaves disposable bytes on disk
// until the next prune, so it is logged rather than failing the caller.
func (s *Server) pruneAppCache(slug string, appID int64) {
	removed, err := storage.PruneAppCache(s.cfg.Storage.AppCacheDir, s.store, slug, appID)
	if err != nil {
		slog.Warn("result cache: prune failed", "slug", slug, "err", err)
	}
	if len(removed) > 0 {
		slog.Info("result cache: released namespaces", "slug", slug, "deployment_ids", removed)
	}
}
