package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

// WarmShrink parks serving workers above the idle floor without changing
// configured capacity. The app lock serializes idle work with deploys and
// resizes. A failed step leaves earlier parked slots intact for the next tick.
func (s *Server) WarmShrink(slug string, floor int, grace time.Duration) (bool, error) {
	release := s.acquireDeployLock(slug)
	defer release()
	return s.WarmShrinkLocked(slug, floor, grace)
}

// WarmShrinkLocked keeps the watcher's idle decision and the drain under
// one app operation. The caller must hold the per-slug deploy lock.
func (s *Server) WarmShrinkLocked(slug string, floor int, grace time.Duration) (bool, error) {
	app, err := s.store.GetAppBySlug(slug)
	if err != nil {
		return false, fmt.Errorf("warm shrink %s: get app: %w", slug, err)
	}
	if err := s.guardActivationLifecycle(app.ID, "warm shrink "+slug); err != nil {
		return false, err
	}
	app, err = s.servingRuntimeApp(app)
	if err != nil {
		return false, err
	}
	if app.WorkerIsolation != "multiplex" {
		return false, nil
	}
	// Honour a concurrent stop/delete that won the lock first: a torn-down app
	// must not have its replica rows mutated.
	if app.Status != "running" && app.Status != "degraded" {
		return false, nil
	}

	// An explicit request cannot lower the saved minimum.
	effectiveFloor := max(0, floor, app.MinWarmReplicas)
	if effectiveFloor >= app.Replicas {
		return false, nil
	}
	if s.manager == nil || s.proxy == nil {
		return false, errors.New("warm shrink requires a process manager and proxy")
	}
	reps, err := s.store.ListReplicas(app.ID)
	if err != nil {
		return false, fmt.Errorf("warm shrink %s: list replicas: %w", slug, err)
	}

	// A low index may already be parked or unavailable. Reserve the first
	// N serving workers in index order, then drain from the end of the pool.
	serving := reps[:0]
	for _, slot := range reps {
		if slot.Index >= app.Replicas || slot.Status != db.ReplicaStatusRunning || slot.DesiredState != "running" {
			continue
		}
		info, stopping, _ := s.manager.ReplicaDrainSnapshot(slug, slot.Index, 0)
		if info == nil || info.Status != process.StatusRunning || stopping != 0 ||
			s.proxy.ReplicaTargetURL(slug, slot.Index) == "" || s.proxy.IsDraining(slug, slot.Index) {
			continue
		}
		serving = append(serving, slot)
	}
	if len(serving) <= effectiveFloor {
		return false, nil
	}
	for i := len(serving) - 1; i >= effectiveFloor; i-- {
		slot := serving[i]
		if err := s.parkReplica(app, slot, grace); err != nil {
			return false, fmt.Errorf("warm shrink %s: replica %d: %w", slug, slot.Index, err)
		}
	}

	// Single audit event after the whole batch completes.
	s.store.LogAuditEvent(db.AuditEventParams{
		Action:       "warm_shrink",
		ResourceType: "app",
		ResourceID:   slug,
		Detail:       db.AuditDetail(map[string]any{"from": len(serving), "to": effectiveFloor}),
	})

	return true, nil
}

func (s *Server) parkReplica(app *db.App, slot *db.Replica, grace time.Duration) error {
	if s.manager == nil {
		return errors.New("process manager unavailable")
	}
	slug, index := app.Slug, slot.Index
	var target string
	var deployment int64
	if s.proxy != nil {
		target = s.proxy.ReplicaTargetURL(slug, index)
		deployment = s.proxy.ReplicaDeploymentID(slug, index)
	}
	if err := s.drainReplica(app, slot, grace); err != nil {
		return err
	}

	incarnation, _, _ := s.manager.ReplicaIncarnation(slug, index)
	frozen, err := s.manager.SuspendReplica(slug, index)
	if !frozen {
		if err != nil && !errors.Is(err, process.ErrRuntimeNotSnapshotter) && !errors.Is(err, process.ErrReplicaNotFound) {
			slog.Warn("warm shrink: suspend failed, stopping replica", "slug", slug, "index", index, "err", err)
		}
		if err := s.stopDrainedReplica(app, slot); err != nil {
			return err
		}
	}

	drain := *slot
	drain.DesiredState = "draining"
	err = s.store.ParkReplica(&drain, app.Replicas, frozen)
	if err != nil && frozen {
		// Keep the original route attached until parking commits. If the
		// write fails, thaw the same worker before allowing traffic again.
		if current, _, ok := s.manager.ReplicaIncarnation(slug, index); !ok || current != incarnation {
			return err
		}
		_, resumeErr := s.manager.Resume(slug, index)
		if resumeErr == nil {
			rollback := s.store.RecoverReplicaDrain(&drain, app.Replicas, false, slot.EndpointURL)
			if rollback == nil && s.proxy != nil {
				s.proxy.UndrainReplica(slug, index)
			}
			return errors.Join(err, rollback)
		}
		err = errors.Join(err, resumeErr)
		if stopErr := s.manager.StopReplicaIncarnation(slug, index, incarnation); stopErr != nil {
			return errors.Join(err, stopErr)
		}
	}
	if target != "" {
		s.proxy.DeregisterReplicaIfIdentity(slug, index, target, deployment)
	}
	if err != nil {
		// A confirmed exit without a parked row needs a replacement.
		return s.recordStoppedReplica(slug, &drain, "running", err)
	}
	return nil
}

// warmVictim is an index + its DB row, used by the shared boot loop.
type warmVictim struct {
	index int
	rep   *db.Replica
}

// bootWarmVictims boots every entry in victims in ascending index order,
// writing running/running rows for successes and crashed/running (watchdog
// bait) for failures. It returns the count of successfully restored replicas
// and the first boot error encountered (nil when all succeed). Callers must
// be holding the per-slug deploy lock and must have verified the app is still
// running/degraded before calling. The callerName prefix is included in error
// messages for attribution.
func (s *Server) bootWarmVictims(
	callerName string,
	app *db.App,
	current *db.Deployment,
	p deploy.Params,
	victims []warmVictim,
) (restored int, firstErr error) {
	slug := app.Slug
	releaseConsumerBoot, gateErr := s.acquireConsumerBootGate(app.ID)
	if gateErr != nil {
		return 0, fmt.Errorf("%s: acquire startup-data compatibility fence: %w", callerName, gateErr)
	}
	defer releaseConsumerBoot()
	p = s.traceDeploy(context.Background(), p)
	for _, v := range victims {
		idx := v.index
		var r *deploy.Result
		var bootErr error
		consumerBooted := true
		if v.rep.Status == "suspended" {
			// Thaw the frozen replica (SIGCONT + abbreviated probe + re-register),
			// ~ms vs a multi-second cold boot. On any resume failure fall back to a
			// cold boot - the same "try resume, fall back to cold" the wake path uses.
			r, bootErr = s.resumeReplica(p, idx)
			if bootErr != nil {
				slog.Warn(callerName+": thaw failed; cold-booting", "slug", slug, "index", idx, "err", bootErr)
				r, bootErr = s.deployReplica(p, idx)
			} else {
				consumerBooted = false
			}
		} else {
			r, bootErr = s.bootReplicaWithStartupMemory(p, idx)
		}
		if bootErr != nil {
			if errors.Is(bootErr, proxy.ErrStartupMemory) {
				if firstErr == nil {
					firstErr = bootErr
				}
				continue
			}
			// Hand the failed victim to the watchdog: crashed/running causes
			// reconcileReplicas to restart it on the next tick.
			if upsertErr := s.store.UpsertReplica(db.UpsertReplicaParams{
				AppID:        app.ID,
				Index:        idx,
				Status:       "crashed",
				Provider:     v.rep.Provider,
				Tier:         v.rep.Tier,
				AppVersion:   v.rep.AppVersion,
				DesiredState: "running",
				DeploymentID: v.rep.DeploymentID,
			}); upsertErr != nil {
				slog.Warn(callerName+": persist crashed victim", "slug", slug, "index", idx, "err", upsertErr)
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("%s %s: boot replica %d: %w", callerName, slug, idx, bootErr)
			}
			continue
		}

		// deployReplica (RunReplica) already called RegisterReplica inside
		// bootReplicaAttempt with the correct mTLS transport and DeploymentID.
		// Do not call it again: a second registration would overwrite both with
		// nil/0, breaking sticky-cookie matching and mTLS for remote-worker tiers.
		pid, port := r.PID, r.Port
		depID := current.ID
		if upsertErr := s.store.UpsertReplica(db.UpsertReplicaParams{
			AppID:               app.ID,
			Index:               idx,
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
			ConsumerBooted:      consumerBooted,
		}); upsertErr != nil {
			slog.Warn(callerName+": persist running replica", "slug", slug, "index", idx, "err", upsertErr)
			_ = s.manager.StopReplica(slug, idx)
			if s.proxy != nil {
				s.proxy.DeregisterReplicaIfTarget(slug, idx, r.EndpointURL)
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("%s %s: persist consumer provenance for replica %d: %w", callerName, slug, idx, upsertErr)
			}
			continue
		}
		restored++
	}
	return restored, firstErr
}

// WarmExpand boots every warm-parked replica (desired_state='warm') back to
// running, restoring full configured capacity after a warm shrink. Runs
// under the per-slug deploy lock. Manual stops (desired_state='stopped')
// are never touched. A victim that fails to boot is handed to the watchdog
// (row marked crashed/running) and the error is returned alongside any
// successfully restored capacity. Returns (false, nil) when no warm rows
// exist.
func (s *Server) WarmExpand(slug string) (bool, error) {
	release := s.acquireDeployLock(slug)
	defer release()

	app, err := s.store.GetAppBySlug(slug)
	if err != nil {
		return false, fmt.Errorf("warm expand %s: get app: %w", slug, err)
	}
	if err := s.guardActivationLifecycle(app.ID, "warm expand "+slug); err != nil {
		return false, err
	}
	app, err = s.servingRuntimeApp(app)
	if err != nil {
		return false, err
	}
	if app.WorkerIsolation != "multiplex" {
		return false, nil
	}
	if err := s.guardCompatibilityQuarantine(app.ID, "warm expand "+slug); err != nil {
		return false, err
	}
	// Honour a concurrent stop/delete that won the lock first: do not resurrect
	// a pool that the operator just tore down.
	if app.Status != "running" && app.Status != "degraded" {
		return false, nil
	}

	reps, err := s.store.ListReplicas(app.ID)
	if err != nil {
		return false, fmt.Errorf("warm expand %s: list replicas: %w", slug, err)
	}

	// Collect warm victims parked by WarmShrink: stopped (cold) or suspended
	// (frozen) rows. Manual stops (desired_state='stopped') are deliberately
	// excluded. restoreWarmVictims thaws the suspended ones and cold-boots the rest.
	var victims []warmVictim
	for _, r := range reps {
		if r.DesiredState == db.ReplicaDesiredWarm && (r.Status == "stopped" || r.Status == "suspended") {
			victims = append(victims, warmVictim{index: r.Index, rep: r})
		}
	}
	if len(victims) == 0 {
		return false, nil
	}

	// Count live replicas before expansion for the audit detail.
	liveBefore := 0
	for _, r := range reps {
		if r.Status == "running" {
			liveBefore++
		}
	}

	current, err := s.store.GetServingDeployment(app.ID)
	if err != nil {
		return false, fmt.Errorf("warm expand %s: no deployments", slug)
	}

	// Build deploy params using the same field set as ScaleUp, reusing the
	// current deployment's bundle dir and all resource/session config from the
	// live app row. withTierPlacement maps each index to its configured tier.
	sessionCap := deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, s.cfg.Runtime.DefaultMaxSessionsPerReplica)
	identityEnabled := deploy.ResolveIdentityHeaders(app.IdentityHeaders, s.cfg.Auth.IdentityHeadersEnabled())
	// Refresh the pool's session cap and identity-header flag before booting:
	// a config change between the shrink and this expand would otherwise be
	// invisible to the proxy until the next full redeploy.
	if s.proxy != nil {
		s.proxy.SetPoolCap(slug, sessionCap)
		// SetPoolMode not called here: warm-expand adjusts capacity, not
		// isolation mode. Mode is set at deploy/recovery/wake time.
		s.proxy.SetPoolIdentityHeaders(slug, identityEnabled)
	}
	defaultMem, defaultCPU := s.cfg.Runtime.DefaultResourcesForApp(app)
	p := s.withTierPlacement(deploy.Params{
		Slug:                  slug,
		BundleDir:             current.BundleDir,
		Replicas:              app.Replicas,
		Manager:               s.manager,
		Proxy:                 s.proxy,
		MemoryLimitMB:         deploy.ResolveMemoryLimitMB(app.MemoryLimitMB, defaultMem),
		CPUQuotaPercent:       deploy.ResolveCPUQuotaPercent(app.CPUQuotaPercent, defaultCPU),
		MaxSessionsPerReplica: sessionCap,
		IdentityHeaders:       identityEnabled,
		ContentDigest:         current.ContentDigest,
		DeploymentID:          current.ID,
		AppVersion:            current.Version,
	}, app)
	p = s.guardDeploymentConsumerStart(app, current, p)

	// Boot warm victims in ascending index order, mirroring the order a full
	// deploy would use. Continue past individual failures so every victim gets
	// an attempt; accumulate the first error to surface to the caller.
	anyRestored, firstErr := s.bootWarmVictims("warm expand", app, current, p, victims)

	// Recount live replicas after expansion for the audit detail.
	liveAfter := liveBefore
	if anyRestored > 0 {
		updatedReps, listErr := s.store.ListReplicas(app.ID)
		if listErr == nil {
			liveAfter = 0
			for _, r := range updatedReps {
				if r.Status == "running" {
					liveAfter++
				}
			}
		}
	}

	// Emit one audit event regardless of partial failures, so operators can
	// observe the expansion attempt and its result.
	s.store.LogAuditEvent(db.AuditEventParams{
		Action:       "warm_expand",
		ResourceType: "app",
		ResourceID:   slug,
		Detail:       db.AuditDetail(map[string]any{"from": liveBefore, "to": liveAfter}),
	})

	return anyRestored > 0, firstErr
}
