package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/rvben/shinyhub/internal/autoscale"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/safego"
)

// defaultMaxReplicas is the fallback per-app replica ceiling when the runtime
// config does not specify one. Mirrors the config default.
const defaultMaxReplicas = 32

// autoscaleAppLocked returns the live app while the caller holds its deploy
// lock. A settings change, deletion or replacement can win the lock after
// the controller lists the app, including between steps of one scale-up.
// A nil app means the decision no longer applies.
func (s *Server) autoscaleAppLocked(observed *db.App, operation string) (*db.App, error) {
	slug := observed.Slug
	if s.isRedeployInFlight(slug) {
		return nil, nil
	}
	app, err := s.store.GetAppBySlug(slug)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: get app: %w", operation, slug, err)
	}
	// The app settings used to calculate demand must still match. A change can
	// reverse the decision even when it stays within the new bounds.
	if app.ID != observed.ID || !app.AutoscaleEnabled ||
		app.Replicas != observed.Replicas ||
		app.MaxSessionsPerReplica != observed.MaxSessionsPerReplica ||
		app.AutoscaleTarget != observed.AutoscaleTarget ||
		app.AutoscaleMinReplicas != observed.AutoscaleMinReplicas ||
		app.AutoscaleMaxReplicas != observed.AutoscaleMaxReplicas ||
		app.MinWarmReplicas != observed.MinWarmReplicas {
		return nil, nil
	}
	if err := s.guardActivationLifecycle(app.ID, operation+" "+slug); err != nil {
		return nil, err
	}
	return app, nil
}

// ScaleUp restores parked capacity or boots one additional trailing replica.
// It returns the resulting replica count on a change and zero on refusal.
// A partial restoration returns the unchanged count and the boot error.
func (s *Server) ScaleUp(observed *db.App) (int, error) {
	release := s.acquireDeployLock(observed.Slug)
	defer release()
	app, err := s.autoscaleAppLocked(observed, "scale up")
	if err != nil || app == nil {
		return 0, err
	}
	if err := s.guardCompatibilityQuarantine(app.ID, "scale up "+app.Slug); err != nil {
		return 0, err
	}
	if app.Status != "running" && app.Status != "degraded" {
		return 0, nil
	}
	ceiling := s.cfg.Runtime.MaxReplicas
	if ceiling <= 0 {
		ceiling = defaultMaxReplicas
	}
	if app.Replicas >= min(ceiling, app.AutoscaleMaxReplicas) {
		return 0, nil
	}
	return s.scaleUpLocked(app, true)
}

// resizeRows runs under the app operation lock. An unfinished resize
// worker must be retired before its slot can count toward a new target.
func (s *Server) resizeRows(app *db.App) ([]*db.Replica, error) {
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil {
		return nil, err
	}
	kept := rows[:0]
	for _, row := range rows {
		if row.DesiredState != db.ReplicaDesiredGrowing {
			kept = append(kept, row)
			continue
		}
		if s.proxy != nil && row.DeploymentID != nil {
			s.proxy.DeregisterReplicaIfIdentity(app.Slug, row.Index, row.EndpointURL, *row.DeploymentID)
		}
		if err := lifecycle.DiscardInterruptedResize(s.store, s.manager, app, row); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

// scaleUpLocked adds one trailing slot with the app operation lock held.
// Manual reconciliation supplies the actual pool size in app.Replicas and
// leaves the already-persisted requested size untouched.
func (s *Server) scaleUpLocked(app *db.App, persistSize bool) (int, error) {
	slug := app.Slug

	current, err := s.store.GetServingDeployment(app.ID)
	if err != nil {
		return 0, fmt.Errorf("scale up %s: no deployments", slug)
	}
	if err := s.checkColocatedShared(app.ID, s.tiersForApp(app)); err != nil {
		return 0, fmt.Errorf("scale up %s: %w", slug, err)
	}

	// Restore parked rows before adding: thaw frozen slots and cold-boot stopped
	// ones. Autoscaling returns after restoration; a manual resize also adds the
	// requested trailing slot. This keeps the serving pool contiguous.
	reps, err := s.resizeRows(app)
	if err != nil {
		return 0, fmt.Errorf("scale up %s: list replicas: %w", slug, err)
	}
	if persistSize && !s.replicaRowsMatchTarget(app, reps) {
		return 0, nil // a failed manual resize still needs reconciliation
	}
	var warmVictims []warmVictim
	for _, r := range reps {
		if r.DesiredState == db.ReplicaDesiredWarm && (r.Status == "stopped" || r.Status == "suspended") {
			warmVictims = append(warmVictims, warmVictim{index: r.Index, rep: r})
		}
	}
	if len(warmVictims) > 0 {
		sessionCap := deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica)
		identityEnabled := deploy.ResolveIdentityHeaders(app.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled())
		if s.proxy != nil {
			s.proxy.SetPoolCap(slug, sessionCap)
			// SetPoolMode not called here: scale-defrag adjusts capacity,
			// not isolation mode. Mode is set at deploy/recovery/wake time.
			s.proxy.SetPoolIdentityHeaders(slug, identityEnabled)
		}
		defragMem, defragCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
		p := s.withTierPlacement(deploy.Params{
			Slug:                  slug,
			BundleDir:             current.BundleDir,
			Replicas:              app.Replicas,
			Manager:               s.manager,
			Proxy:                 s.proxy,
			MemoryLimitMB:         deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, defragMem),
			CPUQuotaPercent:       deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, defragCPU),
			MaxSessionsPerReplica: sessionCap,
			IdentityHeaders:       identityEnabled,
			ContentDigest:         current.ContentDigest,
			DeploymentID:          current.ID,
			AppVersion:            current.Version,
		}, app)
		restored, bootErr := s.bootWarmVictims("scale up", app, current, p, warmVictims, len(warmVictims))
		if restored > 0 {
			s.store.LogAuditEvent(db.AuditEventParams{
				Action:       "scale_up",
				ResourceType: "app",
				ResourceID:   slug,
				Detail:       db.AuditDetail(map[string]any{"defrag": true, "restored": restored}),
			})
		}
		if persistSize || bootErr != nil {
			if restored == 0 {
				return 0, bootErr
			}
			return app.Replicas, bootErr
		}
		// A manual resize must also reach the requested total, so after
		// restoring parked slots continue to add the trailing slot below.
	}

	newIndex := app.Replicas
	total := newIndex + 1

	// For a tier-placed app the placement map is authoritative for both the
	// per-index tier and the total size, so growing only apps.replicas would
	// land the new index on the default tier and desync the stored placement.
	// Grow the tier that owns the current highest index (the last populated tier
	// in tier order) so the new index extends that tier's contiguous block, and
	// stamp the grown placement onto the app before building the boot params.
	placement := app.PlacementMap()
	tierPlaced := len(placement) > 0
	if tierPlaced && persistSize {
		tier := lastPopulatedTier(placement, s.cfg.Runtime.TierOrder())
		if tier == "" {
			return 0, fmt.Errorf("scale up %s: no populated tier to grow", slug)
		}
		placement[tier]++
		b, err := json.Marshal(placement)
		if err != nil {
			return 0, fmt.Errorf("scale up %s: marshal placement: %w", slug, err)
		}
		app.ReplicaPlacement = string(b)
	}

	releaseConsumerBoot, gateErr := s.acquireConsumerBootGate(app.ID)
	if gateErr != nil {
		return 0, fmt.Errorf("scale up %s: acquire startup-data compatibility fence: %w", slug, gateErr)
	}
	defer releaseConsumerBoot()
	sessionCap := deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica)
	identityEnabled := deploy.ResolveIdentityHeaders(app.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled())
	if s.proxy != nil {
		s.proxy.SetPoolSize(slug, total)
		s.proxy.SetPoolCap(slug, sessionCap)
		// SetPoolMode not called here: scale adjusts capacity, not isolation
		// mode. Mode is set at deploy/recovery/wake time.
		s.proxy.SetPoolIdentityHeaders(slug, identityEnabled)
	}

	scaleDefaultMem, scaleDefaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	p := s.withTierPlacement(deploy.Params{
		Slug:                  slug,
		BundleDir:             current.BundleDir,
		Replicas:              total,
		Manager:               s.manager,
		Proxy:                 s.proxy,
		MemoryLimitMB:         deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, scaleDefaultMem),
		CPUQuotaPercent:       deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, scaleDefaultCPU),
		MaxSessionsPerReplica: sessionCap,
		IdentityHeaders:       identityEnabled,
		ContentDigest:         current.ContentDigest,
		DeploymentID:          current.ID,
		AppVersion:            current.Version,
	}, app)
	if err := s.startResizeReplica(app, current, p, newIndex, persistSize, s.bootReplicaWithStartupMemory); err != nil {
		if s.proxy != nil && !errors.Is(err, db.ErrScaleUpUncertain) {
			s.proxy.SetPoolSize(slug, newIndex)
		}
		return 0, fmt.Errorf("scale up %s: %w", slug, err)
	}
	return total, nil
}

// The guarded start records identity before the worker can serve. A failed
// start must never satisfy the next resize just because it has a replica row.
func (s *Server) startResizeReplica(app *db.App, current *db.Deployment, p deploy.Params, index int,
	persistSize bool, boot func(deploy.Params, int) (*deploy.Result, error),
) error {
	var staged *db.Replica
	p.GuardUntilAcknowledged = true
	p.ReplicaStarted = func(start deploy.Result) error {
		if err := s.persistStartingReplica(app, current, start, db.ReplicaDesiredGrowing); err != nil {
			return err
		}
		staged = &db.Replica{AppID: app.ID, Index: start.Index, DeploymentID: &current.ID,
			PID: &start.PID, Port: &start.Port, EndpointURL: start.EndpointURL, WorkerID: start.WorkerID}
		return nil
	}
	r, err := boot(s.traceDeploy(context.Background(), p), index)
	if err != nil {
		var startErr *deploy.ReplicaStartError
		if staged != nil && errors.As(err, &startErr) && startErr.CleanupConfirmed {
			err = errors.Join(err, s.store.DiscardScaleUp(staged))
		}
		return fmt.Errorf("boot replica %d: %w", index, err)
	}

	if staged == nil {
		err = errors.New("missing scale-up start record")
	} else {
		var placement *string
		if persistSize {
			placement = &app.ReplicaPlacement
		}
		staged.StartupPeakRSSBytes = r.StartupPeakRSSBytes
		err = s.store.CommitScaleUp(staged, placement)
	}
	if err == nil || errors.Is(err, db.ErrScaleUpUncertain) {
		return err
	}

	if s.proxy != nil {
		s.proxy.DeregisterReplicaIfIdentity(app.Slug, index, r.EndpointURL, current.ID)
	}
	if s.manager != nil {
		stopErr := s.manager.StopReplicaConfirmed(app.Slug, index)
		if stopErr != nil && !errors.Is(stopErr, process.ErrReplicaNotFound) {
			return errors.Join(err, fmt.Errorf("rollback stop replica %d: %w", index, stopErr))
		}
	}
	if staged != nil {
		err = errors.Join(err, s.store.DiscardScaleUp(staged))
	}
	return fmt.Errorf("persist replica %d: %w", index, err)
}

func (s *Server) bootReplicaWithStartupMemory(p deploy.Params, index int) (*deploy.Result, error) {
	tier := p.TierForIndex(index)
	mode, ok := s.cfg.Runtime.RuntimeForTier(tier)
	if !ok {
		mode = s.cfg.Runtime.Mode
	}
	local := s.nodeForTier == nil || s.nodeForTier(tier) == ""
	if s.proxy != nil && local && mode != "fargate" && mode != "scaleway_serverless" {
		release, admitted := s.proxy.ReserveStartupMemory(p.MemoryLimitMB)
		if !admitted {
			return nil, proxy.ErrStartupMemory
		}
		defer release()
	}
	return s.deployReplica(p, index)
}

// ScaleDown gracefully removes the highest-index replica. It marks the proxy
// slot draining (the least-connections picker stops routing new cookie-less
// sessions to it while sticky-cookie sessions keep flowing), waits up to grace
// for active sessions to finish, then stops the replica, shrinks the proxy
// pool, deletes the replica row, and decrements the app's replica count. It
// returns (false, nil) when the app is already at one replica (the floor) and
// (true, nil) when a replica was removed. Serialized via the per-slug deploy
// lock. When grace elapses with sessions still active the replica is stopped
// anyway: the operation is deadline-bounded so the controller never stalls.
func (s *Server) ScaleDown(observed *db.App, grace time.Duration) (bool, error) {
	return s.scaleDown(observed, grace, false)
}

// RetireWarmReplica removes only a trailing slot that is still parked.
func (s *Server) RetireWarmReplica(observed *db.App) (bool, error) {
	return s.scaleDown(observed, 0, true)
}

func (s *Server) scaleDown(observed *db.App, grace time.Duration, warmOnly bool) (bool, error) {
	slug := observed.Slug
	release := s.acquireDeployLock(slug)
	defer release()
	app, err := s.autoscaleAppLocked(observed, "scale down")
	if err != nil || app == nil {
		return false, err
	}
	if app.Status != "running" && app.Status != "degraded" {
		return false, nil
	}
	floor := max(1, app.AutoscaleMinReplicas, app.MinWarmReplicas)
	if app.Replicas <= floor {
		return false, nil
	}
	rows, err := s.resizeRows(app)
	if err != nil {
		return false, err
	}
	if !s.replicaRowsMatchTarget(app, rows) {
		return false, nil
	}
	if warmOnly {
		parkedVictim := false
		for _, row := range rows {
			if row.Index == app.Replicas-1 && row.DesiredState == db.ReplicaDesiredWarm && (row.Status == "stopped" || row.Status == "suspended") {
				parkedVictim = true
			}
		}
		if !parkedVictim || s.proxy == nil {
			return false, nil
		}
		counts := s.proxy.ReplicaSessionCounts(slug)
		if s.clustered {
			counts, err = s.store.AppFleetSessionCounts(app.ID, int64(proxy.ReplicaSessionStaleCutoff.Seconds()))
			if err != nil {
				return false, err
			}
		}
		if !autoscale.PoolReadyForScaleDown(counts, app.Replicas, rows) {
			return false, nil
		}
	}
	return s.scaleDownLocked(app, rows, app.Replicas-1, grace, true)
}

// scaleDownLocked drains only the trailing slot with the operation lock held.
func (s *Server) scaleDownLocked(app *db.App, rows []*db.Replica, victim int, grace time.Duration, persistSize bool) (bool, error) {
	slug := app.Slug
	var slot *db.Replica
	for _, row := range rows {
		if row.Index == victim {
			slot = row
			break
		}
	}
	if slot == nil {
		return false, fmt.Errorf("scale down %s: missing replica %d", slug, victim)
	}
	// Compute placement before stopping anything. The last populated tier
	// owns the trailing index, and its count must shrink with the pool.
	placementJSON := app.ReplicaPlacement
	if placement := app.PlacementMap(); persistSize && len(placement) > 0 {
		tier := lastPopulatedTier(placement, s.cfg.Runtime.TierOrder())
		if tier == "" {
			return false, fmt.Errorf("scale down %s: no populated tier to shrink", slug)
		}
		placement[tier]--
		if placement[tier] == 0 {
			delete(placement, tier)
		}
		b, err := json.Marshal(placement)
		if err != nil {
			return false, fmt.Errorf("scale down %s: marshal placement: %w", slug, err)
		}
		placementJSON = string(b)
	}

	if err := s.drainAndStopReplica(app, slot, grace); err != nil {
		return false, fmt.Errorf("scale down %s: replica %d: %w", slug, victim, err)
	}
	if s.proxy != nil {
		s.proxy.SetPoolSize(slug, victim)
	}
	if !persistSize {
		if err := s.deleteStoppedReplica(slug, slot); err != nil {
			return false, fmt.Errorf("scale down %s: delete replica %d: %w", slug, victim, err)
		}
		return true, nil
	}
	if err := s.store.CommitScaleDown(slot, placementJSON); err != nil {
		// A failed autoscale step still needs the old capacity.
		if s.proxy != nil {
			s.proxy.SetPoolSize(slug, app.Replicas)
		}
		err = s.recordStoppedReplica(slug, slot, drainRollbackState(slot), err)
		return false, fmt.Errorf("scale down %s: %w", slug, err)
	}
	return true, nil
}

// Draining is transient, even if an interrupted attempt left it on disk.
func drainRollbackState(slot *db.Replica) string {
	if slot.DesiredState == db.ReplicaDesiredWarm {
		return db.ReplicaDesiredWarm
	}
	return "running"
}

func parkedReplica(slot *db.Replica) bool {
	return slot.DesiredState == db.ReplicaDesiredWarm && (slot.Status == "stopped" || slot.Status == "suspended")
}

// drainReplica publishes intent before changing any routes. Parked
// slots already reject traffic and retain warm intent across a restart.
func (s *Server) drainReplica(app *db.App, slot *db.Replica, grace time.Duration) error {
	slug, index := app.Slug, slot.Index
	if !parkedReplica(slot) {
		if err := s.store.BeginReplicaDrain(slot, app.Replicas); err != nil {
			return err
		}
	}
	if s.proxy != nil {
		s.proxy.DrainReplica(slug, index)
		s.waitForDrain(slug, index, grace, s.clusteredFleetWait(app.ID, index))
	}
	return nil
}

func (s *Server) drainAndStopReplica(app *db.App, slot *db.Replica, grace time.Duration) error {
	if err := s.drainReplica(app, slot, grace); err != nil {
		return err
	}
	return s.stopDrainedReplica(app, slot)
}

func (s *Server) stopDrainedReplica(app *db.App, slot *db.Replica) error {
	slug, index := app.Slug, slot.Index
	if s.manager == nil {
		return nil
	}
	err := s.manager.StopReplicaConfirmed(slug, index)
	if errors.Is(err, process.ErrReplicaNotFound) {
		// An unreachable owner can prevent adoption. Keep the durable drain
		// until the runtime confirms the worker is gone.
		if slot.Status == db.ReplicaStatusRunning {
			return lifecycle.ConfirmResizeStop(s.store, s.manager, app, slot)
		}
		return nil
	}
	if errors.Is(err, process.ErrStopUnconfirmed) {
		// A signal was delivered. Keep the route draining until exit is proven.
		return err
	}
	if err != nil {
		// A managed worker that refused to stop can still serve.
		if s.proxy != nil {
			s.proxy.UndrainReplica(slug, index)
		}
		if !parkedReplica(slot) {
			if rollbackErr := s.store.SetReplicaDesiredState(app.ID, index, drainRollbackState(slot)); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
		}
	}
	return err
}

// Manual edits have committed their target. A failed deletion must keep
// the stopped slot out of service until reconciliation finishes.
func (s *Server) deleteStoppedReplica(slug string, slot *db.Replica) error {
	if err := s.store.DeleteReplica(slot.AppID, slot.Index); err != nil {
		return s.recordStoppedReplica(slug, slot, "draining", err)
	}
	return nil
}

func (s *Server) recordStoppedReplica(slug string, slot *db.Replica, desired string, cause error) error {
	if err := s.store.RecordFailedScaleDown(context.Background(), slot, desired); err != nil {
		s.retryScaleDownRepair(slug, slot, desired)
		return errors.Join(cause, fmt.Errorf("record stopped replica: %w", err))
	}
	return cause
}

// A database outage can outlast both the resize and the first recovery write.
// Retry only the confirmed stop, never the scaling decision.
func (s *Server) retryScaleDownRepair(slug string, slot *db.Replica, desired string) {
	if desired == "draining" {
		s.pendingManualStops.Store(slot.AppID, slot)
	}
	ctx := s.generationCtx
	if ctx == nil {
		return
	}
	s.generationWG.Add(1)
	safego.Go("scale down repair", func() {
		defer s.generationWG.Done()
		for delay := time.Second; ; delay = min(2*delay, time.Minute) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			// A resize can hold a snapshot of this row until its drain finishes.
			release, ok := s.TryAcquireAppOperation(slug)
			if !ok {
				continue
			}
			var err error
			if desired == "draining" {
				err = s.finishManualStop(ctx, slot.AppID)
			} else {
				err = s.store.RecordFailedScaleDown(ctx, slot, desired)
			}
			release()
			if err == nil {
				return
			}
			slog.Warn("scale down: retry recording stopped replica", "app_id", slot.AppID, "index", slot.Index, "err", err)
		}
	})
}

// The background retry and a new resize both hold the app operation lock.
func (s *Server) finishManualStop(ctx context.Context, appID int64) error {
	pending, ok := s.pendingManualStops.Load(appID)
	if !ok {
		return nil
	}
	if err := s.store.RecordFailedScaleDown(ctx, pending.(*db.Replica), "draining"); err != nil {
		return fmt.Errorf("record stopped replica: %w", err)
	}
	s.pendingManualStops.Delete(appID)
	return nil
}

// Reversing a shrink can put an unresolved drain inside the new target.
// A stored running status without a recovered route is not usable capacity.
func (s *Server) unfinishedDrain(app *db.App, row *db.Replica) bool {
	return row.PendingRemoval() || (row.DesiredState == "draining" &&
		s.proxy != nil && s.proxy.ReplicaTargetURL(app.Slug, row.Index) == "")
}

// resizeRetrySeq distinguishes unfinished pool changes from runtime health.
// Retrying must never start a full replacement or replay an older request.
func (s *Server) resizeRetrySeq(app *db.App, rows []*db.Replica, serving string) int64 {
	last := app.LastRedeploy
	// A live resource update can fail before a resize is claimed. Only its
	// own retry can apply those limits to the surviving workers.
	if last == nil || last.Outcome != db.RedeployFailed || last.Seq != app.RedeploySeqLaunched ||
		app.RedeployClaimSeq != last.Seq || app.RedeployFullSeq > last.Seq || serving != "multiplex" ||
		(app.Status != "running" && app.Status != "degraded") {
		return 0
	}
	if !s.replicaRowsMatchTarget(app, rows) {
		return last.Seq
	}
	for _, row := range rows {
		if s.unfinishedDrain(app, row) || row.DesiredState == db.ReplicaDesiredGrowing {
			return last.Seq
		}
	}
	return 0
}

// cycleResize serves a replica-count-only settings redeploy under the caller's
// deploy lock: it grows or shrinks the live pool to the stored count without
// cycling surviving slots, and reports the outcome the way cycleRedeploy does.
// A failure marks the app degraded with the error, so the next replica edit
// retries the resize. A panic is recovered and reported as a failure.
func (s *Server) cycleResize(slug string) (outcome, reason string) {
	defer func() {
		if p := recover(); p != nil {
			safego.RepanicFatal(p)
			slog.Error("resize app: panic", "slug", slug, "panic", p, "stack", string(debug.Stack()))
			outcome, reason = db.RedeployFailed, fmt.Sprintf("internal error: %v", p)
		}
	}()
	outcome, reason, err := s.resizeAppLocked(slug)
	if err != nil {
		slog.Error("resize app", "slug", slug, "err", err)
		if updateErr := s.store.UpdateAppStatus(db.UpdateAppStatusParams{
			Slug: slug, Status: "degraded", LastError: err.Error(),
		}); updateErr != nil {
			slog.Error("resize app: persist failure", "slug", slug, "err", updateErr)
		}
		return db.RedeployFailed, err.Error()
	}
	return outcome, reason
}

// resizeAppLocked reconciles a manual replica edit without cycling surviving
// slots. The DB app count is the requested size; replica rows describe the
// current size. Both are read under the deploy lock, so queued edits converge
// on the latest request and a stop or delete is not undone by a queued resize.
// A returned error is a failure; otherwise the outcome says whether the pool
// reached the requested size with every slot healthy.
func (s *Server) resizeAppLocked(slug string) (outcome, reason string, err error) {
	app, err := s.store.GetAppBySlug(slug)
	if err != nil {
		return "", "", fmt.Errorf("read app: %w", err)
	}
	if app.Status != "running" && app.Status != "degraded" {
		return db.RedeploySkipped, "not_running", nil
	}
	// A guard that could not read its state is a failure, not a skip: only a
	// condition the guard actually observed may report the benign outcome.
	if err := s.guardActivationLifecycle(app.ID, "resize "+slug); err != nil {
		if errors.Is(err, errScheduleActivationInFlight) {
			return db.RedeploySkipped, "activation_deferred", nil
		}
		return "", "", err
	}
	if err := s.guardCompatibilityQuarantine(app.ID, "resize "+slug); err != nil {
		if errors.Is(err, errCompatibilityQuarantined) {
			return db.RedeploySkipped, "quarantined", nil
		}
		return "", "", err
	}
	// Replica count is inert in elastic modes, whose workers are demand-driven.
	serving, policyErr := s.servingIsolation(app)
	if policyErr != nil {
		return "", "", policyErr
	}
	if serving != "multiplex" {
		return db.RedeployCompleted, "", nil
	}
	if err := s.finishManualStop(context.Background(), app.ID); err != nil {
		return "", "", err
	}
	rows, err := s.resizeRows(app)
	if err != nil {
		return "", "", err
	}
	// Skip only drains without a serving worker. A routed worker carrying
	// old drain intent still gets the full session grace period below.
	kept := rows[:0]
	for _, row := range rows {
		if !s.unfinishedDrain(app, row) {
			kept = append(kept, row)
			continue
		}
		if err := lifecycle.DiscardInterruptedResize(s.store, s.manager, app, row); err != nil {
			return "", "", err
		}
	}
	rows = kept
	if len(app.PlacementMap()) > 0 || s.placementDiffers(rows) || replicaRowSize(rows) != len(rows) {
		if err := s.reconcilePlacementLocked(app, rows); err != nil {
			return "", "", err
		}
		rows, err = s.store.ListReplicas(app.ID)
		if err != nil {
			return "", "", err
		}
	}
	actual := replicaRowSize(rows)
	target := app.Replicas
	grace := s.cfg.Server.DrainTimeout
	if grace <= 0 {
		grace = 60 * time.Second
	}
	for actual != target {
		var changed bool
		if actual < target {
			app.Replicas = actual
			var size int
			size, err = s.scaleUpLocked(app, false)
			changed = size == actual+1
		} else {
			changed, err = s.scaleDownLocked(app, rows, actual-1, grace, false)
		}
		if err != nil {
			return "", "", err
		}
		if !changed {
			return "", "", fmt.Errorf("resize %s: pool did not converge", slug)
		}
		if actual < target {
			actual++
		} else {
			actual--
		}
	}
	// Clearing placement can finish a removal without a further drain.
	if s.proxy != nil {
		s.proxy.SetPoolSize(slug, target)
	}
	// Clear a previous resize failure only when all requested slots are healthy.
	rows, err = s.store.ListReplicas(app.ID)
	if err != nil {
		return "", "", err
	}
	unhealthy := 0
	for _, row := range rows {
		if row.Status != db.ReplicaStatusRunning &&
			!(row.DesiredState == db.ReplicaDesiredWarm && (row.Status == "stopped" || row.Status == "suspended")) {
			unhealthy++
		}
	}
	if unhealthy > 0 {
		return db.RedeployPartial, fmt.Sprintf("%d of %d replicas are not running", unhealthy, len(rows)), nil
	}
	if app.Status == "degraded" {
		if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "running"}); err != nil {
			return "", "", err
		}
	}
	return db.RedeployCompleted, "", nil
}

func replicaRowSize(rows []*db.Replica) int {
	size := 0
	for _, row := range rows {
		if row.Index >= size {
			size = row.Index + 1
		}
	}
	return size
}

// lastPopulatedTier returns the last tier in tierOrder with a positive replica
// count in placement, i.e. the tier that owns the highest global replica index.
// Growing this tier appends the next index to its contiguous block, and
// shrinking it removes the highest index, both without shifting the tier of any
// existing index. Returns "" when no tier has a positive count.
func lastPopulatedTier(placement map[string]int, tierOrder []string) string {
	last := ""
	for _, t := range tierOrder {
		if placement[t] > 0 {
			last = t
		}
	}
	return last
}

// waitForDrain blocks until the active session count for slug's slot at index
// reaches zero or grace elapses, whichever comes first. A nil or absent slot
// (count -1) is treated as already drained. An optional fleetDrained predicate
// (non-nil in clustered mode) must also return true for the drain to complete
// early; when absent the local count alone governs early exit.
func (s *Server) waitForDrain(slug string, index int, grace time.Duration, fleetDrained func() bool) {
	deadline := time.Now().Add(grace)
	for {
		counts := s.proxy.ReplicaSessionCounts(slug)
		localDrained := index >= len(counts) || counts[index] <= 0
		fleetOK := fleetDrained == nil || fleetDrained()
		if localDrained && fleetOK {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// clusteredFleetWait returns a predicate that reports whether the fleet-wide
// session count for the given app's replica index (excluding this instance)
// has reached zero. Returns nil in single-node mode so waitForDrain skips the
// fleet check. The predicate is deadline-bounded by the caller: waitForDrain
// exits when its grace elapses regardless of what this predicate returns.
func (s *Server) clusteredFleetWait(appID int64, idx int) func() bool {
	if !s.clustered {
		return nil
	}
	return func() bool {
		staleWindowSec := int64(proxy.ReplicaSessionStaleCutoff.Seconds())
		active, _, err := s.store.AppFleetLoad(appID, staleWindowSec, s.instanceID)
		if err != nil {
			// Treat a store error as not-yet-drained (conservative); the
			// deadline in waitForDrain ensures we do not block forever.
			return false
		}
		if idx >= len(active) {
			return true // no rows for this index = no sessions on other instances
		}
		return active[idx] <= 0
	}
}
