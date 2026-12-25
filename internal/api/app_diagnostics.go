package api

import (
	"slices"

	"github.com/rvben/shinyhub/internal/db"
)

// managerOnlyDiagnostic replaces a crash diagnostic for a caller who may see
// the app but not manage it.
const managerOnlyDiagnostic = "The app failed. People who manage this app can see the details."

func hideDiagnostic(text *string) {
	if *text != "" {
		*text = managerOnlyDiagnostic
	}
}

func hideExitDiagnostic(exit *db.ReplicaExit) *db.ReplicaExit {
	if exit == nil {
		return nil
	}
	hidden := *exit
	hideDiagnostic(&hidden.Reason)
	return &hidden
}

// hideRedeployFailure keeps the reasons that are stable tokens (why a redeploy
// was skipped, which operation served it) and hides failure text.
func hideRedeployFailure(outcome *db.RedeployOutcome) *db.RedeployOutcome {
	if outcome == nil || outcome.Outcome != db.RedeployFailed && outcome.Outcome != db.RedeployPartial {
		return outcome
	}
	hidden := *outcome
	hideDiagnostic(&hidden.Reason)
	return &hidden
}

// hideDeploymentFailure hides why a deployment failed, which quotes the output
// of the dependency build or the post-deploy hook. Those run with the app's
// environment. A deployment waiting for capacity carries the platform's own
// explanation instead, which stays.
func hideDeploymentFailure(dep *db.DeploymentSummary) {
	if dep != nil && dep.Status != db.DeploymentBlocked {
		hideDiagnostic(&dep.FailureReason)
	}
}

// hideActivationFailure hides why an activation failed or is being retried. A
// deferral is the platform's own account of what the activation waits for, and
// stays.
func hideActivationFailure(activation *db.ScheduleActivation) {
	if activation == nil {
		return
	}
	hideDiagnostic(&activation.LastError)
	if activation.Status != "deferred_interval" && activation.Status != "deferred_capacity" {
		hideDiagnostic(&activation.DeferReason)
	}
}

// hideDiagnosticsFromReader replaces the crash diagnostics of an app the caller
// does not manage. They end with the tail of the app's own log, and logs are
// readable by managers only because they can contain secret-derived output. It
// runs after can_manage and the live observation are set, since the observation
// copies diagnostics into the last_replica_* fields. Whether a diagnostic
// exists stays visible, as do the status, exit code and signal. The reason of a
// lost replica also stays: it is the platform's own account of an unavailable
// worker.
func hideDiagnosticsFromReader(app *db.App, replicas []*db.Replica) {
	if app.CanManage {
		return
	}
	hideDiagnostic(&app.LastError)
	hideDiagnostic(&app.LastReplicaError)
	app.LastRedeploy = hideRedeployFailure(app.LastRedeploy)
	app.LastReplicaExit = hideExitDiagnostic(app.LastReplicaExit)
	for _, rep := range replicas {
		if rep.Status != db.ReplicaStatusLost {
			hideDiagnostic(&rep.Reason)
		}
		hideDiagnostic(&rep.ExitReason)
		rep.LastExit = hideExitDiagnostic(rep.LastExit)
	}
}

func (m *metricsResponse) hasDiagnostics() bool {
	return slices.ContainsFunc(m.Replicas, func(rep replicaMetrics) bool {
		return rep.Reason != "" || rep.ExitReason != "" || rep.LastExit != nil
	})
}

// hideDiagnostics is hideDiagnosticsFromReader for the metrics poll, which
// reports the same replica diagnostics.
func (m *metricsResponse) hideDiagnostics() {
	for i := range m.Replicas {
		rep := &m.Replicas[i]
		if rep.Status != db.ReplicaStatusLost {
			hideDiagnostic(&rep.Reason)
		}
		hideDiagnostic(&rep.ExitReason)
		rep.LastExit = hideExitDiagnostic(rep.LastExit)
	}
}
