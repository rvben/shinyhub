package api

import (
	"net/http"
	"os/exec"
	"runtime/debug"
	"sync"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/protocol"
)

// serverInfoResponse is the JSON shape returned by GET /api/server-info.
type serverInfoResponse struct {
	EnvironmentLabel string `json:"environment_label,omitempty"`
	// Version is the running shinyhub binary version. A fleet-aware CLI reads it
	// to distinguish a healthy shinyhub from a half-provisioned host (a front
	// proxy answering before the binary is up) and to enforce version
	// requirements before issuing a mutating call.
	Version string `json:"version"`
	// Commit is the git SHA the binary was built from (short form), present only
	// when built with VCS stamping AND the caller is signed in. More precise than
	// the semver tag for support and for confirming a hotfix actually reached
	// production; that precision is also what makes it worth withholding from an
	// anonymous caller, who would otherwise be handed the exact revision to
	// compare against a list of security fixes. Its one consumer, the About
	// dialog, is behind the login already.
	Commit string `json:"commit,omitempty"`
	// ProtocolVersion is the compatibility contract spoken by the HTTP API.
	// It changes only for a breaking response/request change; additive features
	// continue to use the capability flags below.
	ProtocolVersion int                `json:"protocol_version"`
	Capabilities    serverCapabilities `json:"capabilities"`
	// Runtimes reports which app runtimes the host can actually start, keyed by
	// language ("python", "r"). A developer (or the CLI) reads this to learn
	// that, e.g., an R deploy will fail because R is not installed - instead of
	// hitting an opaque deploy error.
	Runtimes map[string]bool `json:"runtimes"`
}

// serverCapabilities enumerates the optional protocol features this server
// supports. A fleet-aware CLI inspects these flags to decide whether it can
// rely on precondition headers and content-digest tracking, or must degrade
// gracefully against an older server.
type serverCapabilities struct {
	AvailabilityInherit       bool `json:"availability_inherit"`
	AppAvailability           bool `json:"app_availability"`
	BundleEnv                 bool `json:"bundle_env"`
	RollingRestart            bool `json:"rolling_restart"`
	FleetEntitlements         bool `json:"fleet_entitlements"`
	ScheduleInputs            bool `json:"schedule_inputs"`
	RuntimeCapabilities       bool `json:"runtime_capabilities"`
	TrustedPublishing         bool `json:"trusted_publishing"`
	FleetPreconditions        bool `json:"fleet_preconditions"`
	ContentDigest             bool `json:"content_digest"`
	CLIConnect                bool `json:"cli_connect"`
	CLIConnectDeviceCode      bool `json:"cli_connect_device_code"`
	CLIConnectLoopback        bool `json:"cli_connect_loopback"`
	DeployEvents              bool `json:"deploy_events"`
	PlanApply                 bool `json:"plan_apply"`
	FleetProvenance           bool `json:"fleet_provenance"`
	FleetState                bool `json:"fleet_state"`
	FleetStateChangeTracking  bool `json:"fleet_state_change_tracking"`
	FleetRunLifecycle         bool `json:"fleet_run_lifecycle"`
	ServiceAccountCredentials bool `json:"service_account_credentials"`
	ScheduleRefreshStale      bool `json:"schedule_refresh_stale"`
	ScheduleDeployConvergence bool `json:"schedule_deploy_convergence"`
	ScheduleReconciliation    bool `json:"schedule_reconciliation"`
	DeployPreflight           bool `json:"deploy_preflight"`
	// ScheduleOnFailure: schedules accept on_failure (quarantine|keep_serving)
	// and runs honour it. A server without it rejects the field.
	ScheduleOnFailure bool `json:"schedule_on_failure"`
	// ScheduleEditReport: the deploy preflight accepts schedule_edits and
	// answers it with "edited" schedule changes.
	ScheduleEditReport bool `json:"schedule_edit_report"`
	// StaleUVLockRefusal: a deploy whose uv.lock no longer records what its
	// pyproject.toml declares is refused with 422, so a CLI can run the same
	// check on the archive it is about to upload and report it at plan time.
	StaleUVLockRefusal bool `json:"stale_uv_lock_refusal"`
	// RedeployOutcome: GET /api/apps/{slug} reports redeploy_seq_launched and
	// last_redeploy, so a client that changed the pool shape can wait for the
	// settings redeploy it launched and learn whether it completed.
	RedeployOutcome bool `json:"redeploy_outcome"`
	// DeploymentRepairState: list/detail expose deployment_repair_required,
	// and deploy-preflight checks that a target can repair its producer barrier.
	DeploymentRepairState bool `json:"deployment_repair_state"`
	// GuardedAppDelete: DELETE /api/apps/{slug} checks X-Shinyhub-If-App-Id
	// against the app as it is under the slug's deploy lock, so a deletion
	// queued while its app was replaced cannot remove the replacement.
	GuardedAppDelete bool `json:"guarded_app_delete"`
}

// handleServerInfo advertises server capability flags so a fleet-aware CLI
// can detect precondition + digest support and degrade gracefully against
// older servers. Unauthenticated and side-effect free; the build commit is the
// one field that requires a signed-in caller.
func (s *Server) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, serverInfoResponse{
		EnvironmentLabel: s.cfg.Branding.Environment.LabelValue(),
		Version:          s.version,
		Commit:           s.commitForCaller(r),
		ProtocolVersion:  protocol.CurrentVersion,
		Capabilities: serverCapabilities{
			AvailabilityInherit:       true,
			AppAvailability:           true,
			RollingRestart:            true,
			ScheduleInputs:            true,
			FleetEntitlements:         true,
			RuntimeCapabilities:       true,
			TrustedPublishing:         len(s.cfg.Auth.TrustedPublishers) > 0,
			FleetPreconditions:        true,
			ContentDigest:             true,
			CLIConnect:                true,
			CLIConnectDeviceCode:      true,
			CLIConnectLoopback:        true,
			DeployEvents:              true,
			PlanApply:                 true,
			FleetProvenance:           true,
			FleetState:                true,
			FleetStateChangeTracking:  true,
			FleetRunLifecycle:         true,
			ServiceAccountCredentials: true,
			ScheduleDeployConvergence: true,
			BundleEnv:                 true,
			ScheduleRefreshStale:      true,
			ScheduleReconciliation:    true,
			DeployPreflight:           true,
			ScheduleOnFailure:         true,
			ScheduleEditReport:        true,
			StaleUVLockRefusal:        true,
			RedeployOutcome:           true,
			DeploymentRepairState:     true,
			GuardedAppDelete:          true,
		},
		Runtimes: detectRuntimes(),
	})
}

// commitForCaller returns the build commit for a signed-in caller and "" for an
// anonymous one.
//
// Only the session cookie counts. This route sits outside the authenticated
// group, so it is also outside the per-IP limiter that throttles failed
// credentials; checking API keys here would add an unmetered "is this key
// valid" oracle for the sake of a field no CLI reads. A cookie is a JWT this
// server signed, so verifying one costs a signature check and never a lookup
// keyed on attacker-supplied input.
func (s *Server) commitForCaller(r *http.Request) string {
	commit := currentCommit()
	if commit == "" {
		return ""
	}
	u, _, err := auth.AuthenticateBrowserSession(r, s.cfg.Auth.Secret, s.userLookup, s.revocationChecker())
	if err != nil || u == nil {
		return ""
	}
	return commit
}

// currentCommit is buildCommit behind a seam. A test binary carries no VCS
// stamping, so buildCommit is unconditionally "" under `go test` and every
// assertion about who may see the commit would hold for the wrong reason.
var currentCommit = buildCommit

var (
	commitOnce sync.Once
	commitVal  string
)

// buildCommit returns the short git SHA the binary was built from, or "" when
// the binary carries no VCS stamping (e.g. under `go test`). Cached: build info
// is constant for the life of the process.
func buildCommit() string {
	commitOnce.Do(func() {
		info, ok := debug.ReadBuildInfo()
		if !ok {
			return
		}
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				commitVal = setting.Value
				if len(commitVal) > 12 {
					commitVal = commitVal[:12]
				}
				return
			}
		}
	})
	return commitVal
}

var (
	runtimesOnce  sync.Once
	runtimesCache map[string]bool
)

// detectRuntimes reports which app runtimes are available on the host PATH,
// cached after the first call (PATH does not change for the life of the
// process).
func detectRuntimes() map[string]bool {
	runtimesOnce.Do(func() {
		runtimesCache = computeRuntimes(onPath)
	})
	return runtimesCache
}

// computeRuntimes maps launcher availability to runtime languages. Python apps
// launch via uv (`uv run`) and sync deps via uv, so Python is available iff uv
// resolves - python3 alone cannot run a ShinyHub Python app and reporting it as
// available would make /api/server-info lie for the exact preflight it serves.
// R apps launch via Rscript.
func computeRuntimes(hasExe func(string) bool) map[string]bool {
	return map[string]bool{
		"python": hasExe("uv"),
		"r":      hasExe("Rscript"),
	}
}

func onPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// SetVersion records the binary version string advertised by GET
// /api/server-info. The parent binary calls this at startup so the server and
// the CLI subcommands report the same version.
func (s *Server) SetVersion(v string) { s.version = v }
