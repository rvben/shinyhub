package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/spf13/cobra"
)

// protocolError marks a response the CLI could not decode: the server spoke,
// but not in a shape this binary understands. The usual cause is version skew
// (an old CLI against a newer server whose response shape changed), so
// reporting separates it from transport and credential failures - a login
// hint or retry cannot fix it.
type protocolError struct {
	op  string
	err error
}

func (e *protocolError) Error() string { return e.op + ": " + e.err.Error() }
func (e *protocolError) Unwrap() error { return e.err }

type fleetPlanFlags struct {
	adopt            bool
	environment      string
	file             string
	detailedExitcode bool
	failOnChanges    bool
	jsonOutput       bool
	waitForServer    time.Duration
}

func newFleetPlanCmd() *cobra.Command {
	f := &fleetPlanFlags{}
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Preview the fleet reconcile diff (read-only, no changes)",
		Long: "Validates the manifest, resolves sources, fetches server state,\n" +
			"and prints the would-be diff. Every deploy the diff implies is rehearsed\n" +
			"against the server first, which changes nothing.\n\n" +
			"Exit codes:\n" +
			"  0  report printed (default), or no changes (--detailed-exitcode)\n" +
			"  1  usage / manifest validation error, or a deploy the server would reject\n" +
			"  2  --detailed-exitcode / --fail-on-changes only: changes are pending\n" +
			"  3  transport / auth error\n" +
			"  6  server not ready (reachable host, but shinyhub is not up yet)\n\n" +
			"--fail-on-changes is an alias for --detailed-exitcode for CI gates.\n\n" +
			"Example:\n" +
			"  shinyhub fleet plan --fail-on-changes",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runFleetPlan(cmd, f)
		},
	}
	cmd.Flags().BoolVar(&f.adopt, "adopt", false, "Preview entitlement policy for apps requiring adoption")
	cmd.Flags().StringVar(&f.environment, "environment", "", "Select a declared environment for an unbound host")
	cmd.Flags().StringVarP(&f.file, "file", "f", defaultFleetManifest, "Path to the fleet manifest")
	cmd.Flags().BoolVar(&f.detailedExitcode, "detailed-exitcode", false, "Exit 2 when changes are pending, 0 when none")
	cmd.Flags().BoolVar(&f.failOnChanges, "fail-on-changes", false, "Alias for --detailed-exitcode: exit 2 when changes are pending (CI gate)")
	cmd.Flags().BoolVar(&f.jsonOutput, "json", false, "Emit machine-readable JSON")
	cmd.Flags().DurationVar(&f.waitForServer, "wait-for-server", 0, "Poll /api/server-info until the server is ready (e.g. 2m) before proceeding")
	return cmd
}

func runFleetPlan(cmd *cobra.Command, f *fleetPlanFlags) error {
	// --fail-on-changes is a CI-friendly alias for --detailed-exitcode.
	if f.failOnChanges {
		f.detailedExitcode = true
	}
	// fleet plan is a document command; NDJSON is not a valid output mode.
	// -o json behaves like --json (both select the machine-readable envelope).
	if format, err := resolveFormat(f.jsonOutput, false); err != nil {
		return err
	} else if format == formatJSON {
		f.jsonOutput = true
	}
	f.file = resolveFleetManifest(cmd, f.file, cmd.ErrOrStderr())
	pf, err := fleetPreflightMode(f.file, cmd.ErrOrStderr(), "plan", f.waitForServer, f.environment, !f.adopt)
	if err != nil {
		return err
	}
	defer pf.cleanup()
	return renderFleetPlan(cmd, f, "shinyhub fleet plan", pf.manifest, pf.host, pf.caps, pf.diff, pf.projectDiff)
}

// fetchApps issues the single read-only GET /api/apps the plan needs.
func fetchApps(cfg *cliConfig) ([]db.App, error) {
	res, err := doAPI(cfg, apiCall{Method: "GET", Path: "/api/apps", Op: "list apps"})
	if err != nil {
		return nil, err
	}
	body := res.Body
	// The server returns the standard {items,...} list envelope; fleet wants the
	// full set (reconciliation), so it does not paginate and tolerates a bare
	// array for resilience across server versions.
	var env struct {
		Items []db.App `json:"items"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Items != nil {
		return env.Items, nil
	}
	var apps []db.App
	if err := json.Unmarshal(body, &apps); err != nil {
		return nil, &protocolError{op: "decode apps", err: err}
	}
	return apps, nil
}

// fetchProjects issues the read-only GET /api/projects the project pass needs.
// A 404 means the server predates projects; that is reported as a usable
// message rather than an opaque decode failure, because the manifest is valid
// and only the server is behind.
//
// It decodes into db.ProjectListItem, the type that endpoint actually returns.
// db.Project would also decode, but it carries timestamps the payload does not
// have, so every project would silently arrive with a zero CreatedAt - an
// absent value in the shape of a real one.
func fetchProjects(cfg *cliConfig) ([]db.ProjectListItem, error) {
	req, err := http.NewRequest("GET", cfg.Host+"/api/projects", nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("this server does not support projects; " +
			"upgrade it, or remove the [[project]] blocks from the manifest")
	}
	if resp.StatusCode >= 400 {
		return nil, httpError(cfg.Token, "list projects", resp, body)
	}
	var env struct {
		Items []db.ProjectListItem `json:"items"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, &protocolError{op: "decode projects", err: err}
	}
	return env.Items, nil
}

// protocolHint diagnoses a protocol (decode) failure against the server's
// advertised version: when it differs from this CLI's, the near-certain
// cause is version skew and the guidance names both versions.
func protocolHint(cfg *cliConfig) string {
	if info, err := probeServer(cfg); err == nil {
		diagnosis := diagnoseCompatibility(version, info)
		if diagnosis.Level != compatibilityCompatible && diagnosis.Fix != "" {
			return diagnosis.Detail + "; " + diagnosis.Fix
		}
	}
	return "the response shape is not one this CLI understands; the CLI and server versions may have drifted apart"
}

// protocolFailure wraps a decode failure for the structured error surface:
// kind internal (never the auth/retryable kinds a raw error could fall into)
// with the version-skew guidance in the envelope's hint field.
func protocolFailure(cfg *cliConfig, err error) error {
	return &ExitCodeError{Code: 1, Kind: KindInternal,
		Err: &hintedMsgError{msg: err.Error(), hint: protocolHint(cfg)}}
}

// reportAppsFetchError prints the operator-facing diagnosis for a failed
// GET /api/apps and returns the classified error. A protocol mismatch
// (undecodable body) is diagnosed against the server's advertised version:
// when it differs from this CLI's, the near-certain cause is version skew and
// the guidance says to upgrade, instead of the misleading login hint that
// fits only transport and credential failures.
func reportAppsFetchError(cfg *cliConfig, errOut io.Writer, err error) error {
	var pe *protocolError
	if errors.As(err, &pe) {
		hint := protocolHint(cfg)
		fmt.Fprintf(errOut, "  ✗ cannot read the apps list from %s: %v\n     %s\n", cfg.Host, err, hint)
		// Carry the guidance into the structured envelope's hint field too:
		// scripted/JSON consumers never see the prose above.
		return &ExitCodeError{Code: 1, Kind: KindInternal,
			Err: &hintedMsgError{msg: err.Error(), hint: hint}, Reported: true}
	}
	fmt.Fprintf(errOut, "  ✗ cannot reach server %s: %v\n     check the URL and server status\n", cfg.Host, err)
	return &ExitCodeError{Code: 3, Err: err, Reported: true}
}

type serverCaps struct {
	AvailabilityInherit       bool   `json:"availability_inherit"`
	AppAvailability           bool   `json:"app_availability"`
	BundleEnv                 bool   `json:"bundle_env"`
	EnvironmentLabel          string `json:"-"`
	RuntimeCapabilities       bool   `json:"runtime_capabilities"`
	TrustedPublishing         bool   `json:"trusted_publishing"`
	FleetPreconditions        bool   `json:"fleet_preconditions"`
	ContentDigest             bool   `json:"content_digest"`
	CLIConnect                bool   `json:"cli_connect"`
	CLIConnectDeviceCode      bool   `json:"cli_connect_device_code"`
	CLIConnectLoopback        bool   `json:"cli_connect_loopback"`
	DeployEvents              bool   `json:"deploy_events"`
	PlanApply                 bool   `json:"plan_apply"`
	FleetProvenance           bool   `json:"fleet_provenance"`
	FleetState                bool   `json:"fleet_state"`
	FleetStateChangeTracking  bool   `json:"fleet_state_change_tracking"`
	FleetRunLifecycle         bool   `json:"fleet_run_lifecycle"`
	RollingRestart            bool   `json:"rolling_restart"`
	FleetEntitlements         bool   `json:"fleet_entitlements"`
	ScheduleInputs            bool   `json:"schedule_inputs"`
	ScheduleDeployConvergence bool   `json:"schedule_deploy_convergence"`
	ScheduleRefreshStale      bool   `json:"schedule_refresh_stale"`
	ScheduleReconciliation    bool   `json:"schedule_reconciliation"`
	DeployPreflight           bool   `json:"deploy_preflight"`
	ScheduleOnFailure         bool   `json:"schedule_on_failure"`
	ScheduleEditReport        bool   `json:"schedule_edit_report"`
	StaleUVLockRefusal        bool   `json:"stale_uv_lock_refusal"`
	RedeployOutcome           bool   `json:"redeploy_outcome"`
	DeploymentRepairState     bool   `json:"deployment_repair_state"`
	GuardedAppDelete          bool   `json:"guarded_app_delete"`
}

// fetchServerCaps reads GET /api/server-info (unauthenticated) and returns just
// the advertised capabilities. Best-effort: an older server without the
// endpoint, an unreachable host, or a non-shinyhub response all yield zero-value
// caps (all false). fleet apply uses these capabilities to choose its
// convergence strategy, while fleet plan only records them.
func fetchServerCaps(cfg *cliConfig) serverCaps {
	info, err := probeServer(cfg)
	if err != nil {
		return serverCaps{}
	}
	caps := info.Capabilities
	caps.EnvironmentLabel = info.EnvironmentLabel
	return caps
}

// intPtrIfPositive maps a non-pointer API int to *int, treating 0 as "unset"
// (the apps payload uses 0 for never-configured replicas/sessions, whereas
// the diff wants nil = "server has no opinion").
func intPtrIfPositive(v int) *int {
	if v <= 0 {
		return nil
	}
	return &v
}
