package api

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

var errScheduleActivationInFlight = errors.New("scheduled data activation owns serving runtime state")
var errProducerInProgress = errors.New("producer_in_progress")
var errCompatibilityQuarantined = errors.New("app is compatibility-quarantined")
var errGenerationDraining = errors.New("previous generation is still draining")
var errRetiringProxy = errors.New("previous ShinyHub process still proxies sessions; retry after its reload drain completes")

// guardActivationLifecycle is called while the app's deploy lock is held.
// The lock excludes an active Roll call; the durable query excludes mutations
// between repair attempts, when no goroutine owns the lock but the activation
// still owns runtime and routing state.
func (s *Server) guardActivationLifecycle(appID int64, operation string) error {
	return s.guardActivationLifecycleWithDrain(appID, operation, false)
}

// Only generation handoffs may proceed beside independently retiring generations.
// Destructive operations retain the ordinary drain fence.
func (s *Server) guardActivationLifecycleWithDrain(appID int64, operation string, allowDrain bool) error {
	if s.proxy != nil {
		if s.proxy.RetiringParentAlive() {
			return fmt.Errorf("%s: %w", operation, errRetiringProxy)
		}
		app, err := s.store.GetAppByID(appID)
		if err != nil {
			return fmt.Errorf("%s: inspect generation drain: %w", operation, err)
		}
		if !allowDrain && (s.proxy.HasDrainingGeneration(app.Slug) || s.proxy.HasRelaySessions(app.Slug, 0)) {
			return fmt.Errorf("%s: %w; retry after retirement completes", operation, errGenerationDraining)
		}
	}
	inFlight, err := s.store.ScheduleActivationInFlight(appID)
	if err != nil {
		return fmt.Errorf("%s: check scheduled data activation: %w", operation, err)
	}
	if inFlight {
		return fmt.Errorf("%s: %w; retry after activation completes or repairs", operation, errScheduleActivationInFlight)
	}
	return nil
}

func (s *Server) guardCompatibilityQuarantine(appID int64, operation string) error {
	state, err := s.store.AppActivationCompatibilityState(appID)
	if err != nil {
		return fmt.Errorf("%s: check compatibility quarantine: %w", operation, err)
	}
	if blocker := state.DeploymentRepair; blocker != nil {
		return fmt.Errorf("%s: %w; %s", operation, errCompatibilityQuarantined, deploymentRepairGuidance(blocker))
	}
	if len(state.RepairProducers) > 0 {
		app, err := s.store.GetAppByID(appID)
		if err != nil {
			return err
		}
		var commands []string
		for _, name := range state.RepairProducers {
			commands = append(commands, fmt.Sprintf("shinyhub schedule run %s %s --follow", app.Slug, name))
		}
		return fmt.Errorf("%s: %w; repair producers with %s before starting consumers%s", operation, errCompatibilityQuarantined, strings.Join(commands, "; "), keepServingGuidance(state.AvoidableRepairProducers))
	}
	if names := state.RunningProducers; len(names) > 0 {
		return fmt.Errorf("%s: %w: %w; waiting for running data producers %s to finish successfully before starting consumers", operation, errCompatibilityQuarantined, errProducerInProgress, strings.Join(names, ", "))
	}
	return nil
}

func (s *Server) acquireConsumerBootGate(appID int64) (func(), error) {
	if s.jobs == nil {
		quarantined, err := s.store.AppCompatibilityQuarantined(appID)
		if err != nil {
			return nil, err
		}
		if quarantined {
			return nil, errCompatibilityQuarantined
		}
		return func() {}, nil
	}
	return s.jobs.AcquireCompatibleConsumerBootGate(appID)
}

// acquireServingBootGate is acquireConsumerBootGate for starting another replica
// of the deployment that is already serving, which a run that keeps the previous
// data intact does not hold back.
func (s *Server) acquireServingBootGate(appID int64) (func(), error) {
	if s.jobs == nil {
		return s.acquireConsumerBootGate(appID)
	}
	return s.jobs.AcquireServingConsumerBootGate(appID)
}

// guardServingStart is guardCompatibilityQuarantine for the same starts.
func (s *Server) guardServingStart(appID int64, operation string) error {
	blocked, err := s.store.ServingStartQuarantined(appID)
	if err != nil {
		return fmt.Errorf("%s: check compatibility quarantine: %w", operation, err)
	}
	if !blocked {
		return nil
	}
	if err := s.guardCompatibilityQuarantine(appID, operation); err != nil {
		return err
	}
	return fmt.Errorf("%s: %w", operation, errCompatibilityQuarantined)
}

// Background activation must yield to admitted writers instead of stalling the
// single coordinator while a producer owns the publication fence.
func (s *Server) tryAcquireActivationBootGate(appID int64) (func(), error) {
	if s.jobs == nil {
		return s.acquireConsumerBootGate(appID)
	}
	return s.jobs.TryAcquireCompatibleConsumerBootGate(appID)
}

// acquireCandidateBootGate checks a single-stage deployment under the same
// publication lock as an ordinary start, allowing its own pending settings.
func (s *Server) acquireCandidateBootGate(appID, deploymentID int64) (func(), error) {
	release, err := s.acquireRawConsumerBootGate(appID)
	if err != nil {
		return nil, err
	}
	blocked, err := s.store.CandidateBootQuarantined(appID, deploymentID)
	if err != nil || blocked {
		release()
		if err != nil {
			return nil, err
		}
		return nil, errCompatibilityQuarantined
	}
	return release, nil
}

// acquireRawConsumerBootGate is reserved for candidate activation, which
// must be able to enter the fence precisely in order to repair an existing
// quarantine before promotion.
func (s *Server) acquireRawConsumerBootGate(appID int64) (func(), error) {
	if s.jobs == nil {
		return func() {}, nil
	}
	return s.jobs.AcquireConsumerBootGate(appID)
}

// keepServingGuidance names the policy that would have kept the app serving,
// for the schedules it would have applied to. It is empty when there are none.
func keepServingGuidance(schedules []string) string {
	if len(schedules) == 0 {
		return ""
	}
	return fmt.Sprintf(". To keep the app serving after a failed cron or manual run, declare on_failure = \"keep_serving\" on %s if the job publishes atomically", strings.Join(schedules, ", "))
}

func deploymentRepairGuidance(dep *db.DeploymentSummary) string {
	detail := fmt.Sprintf("unresolved compatibility check from deployment %d (%s, %s) at %s", dep.ID, dep.Version, dep.Status, dep.CreatedAt.UTC().Format(time.RFC3339))
	if dep.FailureReason != "" {
		detail += ": " + dep.FailureReason
	}
	if dep.Status == db.DeploymentPending {
		return detail + "; wait for the deployment to finish, or investigate an interrupted deployment before retrying"
	}
	return detail + "; successful producer runs alone do not clear this fence. Redeploy the desired bundle successfully, including its required data producers; use --allow-downtime to permit a stop-first deploy when replacing a working version"
}
