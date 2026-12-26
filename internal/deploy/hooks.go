package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-shellwords"
	"github.com/rvben/shinyhub/internal/appenv"
	"github.com/rvben/shinyhub/internal/appmetaspec"
	"github.com/rvben/shinyhub/internal/autoscalespec"
	"github.com/rvben/shinyhub/internal/boundtoml"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/entitlementpolicy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/pythontrace"
	"github.com/rvben/shinyhub/internal/schedulespec"
	slugpkg "github.com/rvben/shinyhub/internal/slug"
	"github.com/rvben/shinyhub/internal/storage"
)

// ManifestFilename is the canonical bundle manifest name. It lives at the
// bundle root and is optional — bundles without one deploy exactly as before.
const ManifestFilename = "shinyhub.toml"

// HookTrigger identifies when a hook should fire in the deploy lifecycle.
// Only "post-deploy" is recognised today; unknown values are reported as an
// error at parse time so a typo doesn't silently no-op the hook.
type HookTrigger string

const (
	HookPostDeploy HookTrigger = "post-deploy"
)

// Hook is a single declarative command in shinyhub.toml.
type Hook struct {
	// On is the lifecycle trigger. Required; only "post-deploy" is accepted.
	On HookTrigger `toml:"on"`
	// Command is the argv to exec. Required; the first element is the
	// program path and is resolved against the bundle dir's PATH.
	Command []string `toml:"command"`
	// Timeout caps a single hook's wall-clock runtime. Defaults to
	// defaultHookTimeout when zero or unset.
	Timeout time.Duration `toml:"timeout"`
}

// AppSettings mirrors the [app] section. Pointer fields distinguish
// "absent" (nil) from "explicit value". HibernateResetToDefault is a
// parsed-out signal for `hibernate_timeout_minutes = -1` since TOML
// has no null literal: the convention mirrors the CLI's
// `--hibernate-timeout -1`.
type AppSettings struct {
	Availability      *string `toml:"availability"`
	InheritLivePolicy bool    `toml:"-"`
	// Env is plaintext configuration owned by this bundle, including builds and jobs.
	Env map[string]string `toml:"env"`
	// Framework selects a managed API launcher; empty retains existing inference.
	// FastAPI exports app:app from app.py; Plumber reads plumber.R.
	Framework string `toml:"framework"`

	// MCP declares an application-owned Streamable HTTP endpoint at /mcp.
	// Only the serving bundle may advertise it.
	MCP bool `toml:"mcp,omitempty"`
	// MCPOptOut records that the manifest wrote mcp = false, as distinct from
	// leaving the key out. Only a written false keeps the server from
	// publishing the functions the app registered when the operator has
	// turned automatic publication on.
	MCPOptOut bool `toml:"-" json:"-"`
	// MCPToolsListed records that the manifest wrote mcp_tools, even as an
	// empty list: a written list is the whole of what the app publishes.
	MCPToolsListed bool `toml:"-" json:"-"`
	// MCPTools explicitly publishes read-only analytical tool names from this bundle.
	MCPTools            []string          `toml:"mcp_tools,omitempty"`
	MCPSnapshotTool     string            `toml:"mcp_snapshot_tool,omitempty"`
	MCPToolDescriptions map[string]string `toml:"mcp_tool_descriptions,omitempty"`

	// VersionSwitch is a per-bundle declaration that registered filters are
	// sufficient to restore this app after an unattended hidden-tab reload.
	VersionSwitch string `toml:"version_switch"`

	HibernateTimeoutMinutes *int `toml:"hibernate_timeout_minutes"`
	Replicas                *int `toml:"replicas"`
	MaxSessionsPerReplica   *int `toml:"max_sessions_per_replica"`
	// RenderSeconds sets the per-app render cost (seconds) used to size the
	// render-admission pacer. nil = leave the stored value unchanged; 0
	// explicitly disables pacing. Reconciled into apps.render_seconds on every
	// deploy (declared-only, like MaxSessionsPerReplica) and applied live to the
	// proxy's render limiter via proxy.ApplyRenderPacing.
	RenderSeconds *float64 `toml:"render_seconds"`

	// Autoscale declares the per-app session-saturation autoscale policy. A
	// non-nil pointer means the block is present and reconciles atomically into
	// the four autoscale_* columns on every deploy (like Replicas); nil means
	// "not declared" and leaves the stored policy - including anything set via
	// `apps set --autoscale` - untouched. Declaring it in the bundle lets the
	// policy travel with the app and survive rebuild-from-config hosts, instead
	// of having to be re-applied imperatively after each deploy.
	Autoscale *AutoscaleSettings `toml:"autoscale"`

	// IdentityHeaders opts this app out of (or explicitly into) identity
	// forwarding. nil = inherit the global auth.identity_headers flag.
	// Reconciled into apps.identity_headers on every deploy; removing the
	// key reverts to NULL (inherit). The global false kill switch always wins.
	IdentityHeaders *bool `toml:"identity_headers"`

	// UsageIdentityMode controls durable viewer identity for this app. nil
	// inherits the hub ceiling; the server rejects values above that ceiling.
	UsageIdentityMode *string `toml:"usage_identity_mode"`

	// MinWarmReplicas sets the pre-warming floor: replicas kept running
	// through idle hibernation. nil = leave the stored value unchanged.
	MinWarmReplicas *int `toml:"min_warm_replicas"`

	// Command overrides launch-command inference. Validated at parse time
	// (and again at boot, covering rollbacks); placeholders {port}, {host},
	// {data_dir} are substituted per replica at boot. With a command set,
	// type detection, uv-sync, and tracing auto-instrumentation are skipped.
	Command []string `toml:"command"`

	// StartupTimeoutSeconds lengthens (or shortens) the readiness deadline the
	// deploy health check allows before declaring the app crashed. nil =
	// inherit the platform default. Like Command and [tracing] auto it is read
	// from the bundle at every boot (deploy, redeploy, wake, scale, rollback),
	// so a slow-warming app's deadline travels with its bundle. It is never
	// reconciled into the DB.
	StartupTimeoutSeconds *int `toml:"startup_timeout_seconds"`

	// ReadinessPath is the HTTP path polled before a process becomes routable.
	// It must begin with '/'. ReadinessStatus, when declared, requires one exact
	// HTTP status; otherwise any 2xx or 3xx response is ready. Both are read from
	// the bundle on every boot and are not reconciled into the database.
	ReadinessPath   string `toml:"readiness_path"`
	ReadinessStatus *int   `toml:"readiness_status"`

	// BuildTimeoutSeconds bounds the environment build (uv sync / renv::restore)
	// the host runs before the app process starts. nil = inherit the platform
	// default. Read from the bundle at every boot and never reconciled into the
	// DB (like StartupTimeoutSeconds). Distinct from StartupTimeoutSeconds, which
	// bounds only the post-build readiness window. Inert under the Docker runtime
	// (the build runs in-container).
	BuildTimeoutSeconds *int `toml:"build_timeout_seconds"`

	// MemoryLimitMB / CPUQuotaPercent cap each replica's resources. They
	// reconcile into apps.memory_limit_mb / apps.cpu_quota_percent on every
	// deploy (declared-only, like Replicas: nil leaves the stored value
	// unchanged). 0 = explicit unlimited; a positive value maps to cgroup v2
	// memory.max / cpu.max per replica (cpu_quota_percent 100 = 1 full core).
	// There is no manifest form for NULL (inherit-global); clear via
	// `apps set --memory-limit-mb -1` / `--cpu-quota-percent -1`.
	MemoryLimitMB   *int `toml:"memory_limit_mb"`
	CPUQuotaPercent *int `toml:"cpu_quota_percent"`

	// Worker declares per-app session-isolation policy. A non-nil pointer means
	// the block is present and reconciles the four worker_* columns on every
	// deploy (like Autoscale); nil means "not declared" and leaves any
	// previously-set value unchanged.
	Worker *WorkerManifest `toml:"worker"`

	// Icon declares the app's emoji icon and reconciles into apps.icon_emoji on
	// every deploy (declared-only, like Replicas: nil leaves the stored value
	// unchanged). "" clears the emoji, so a retained uploaded image resurfaces
	// in the display order; it does not force the monogram. A declared icon
	// shadows an uploaded image without destroying it.
	Icon *string `toml:"icon"`

	// Name and Description declare the app's display metadata and reconcile
	// into apps.name / apps.description on every deploy (declared-only, like
	// Replicas: nil leaves the stored value unchanged, so a name set in the
	// dashboard survives a manifest that stays silent). Once declared, every
	// deploy reasserts it over a rename made in the UI.
	//
	// Name may not be empty - apps.name is the app's primary label everywhere
	// it is rendered. Description "" is a meaningful value: it clears the
	// description.
	Name        *string `toml:"name"`
	Description *string `toml:"description"`

	// Project declares which project groups this app on the dashboard and
	// reconciles into apps.project_slug on every deploy (declared-only, like
	// Name: nil leaves the stored value unchanged, so a project chosen in the
	// dashboard survives a manifest that stays silent). "" is a meaningful
	// declared value: it removes the app from any project.
	//
	// This names a project by slug only. The project's display name and icon
	// live on the server (or in a fleet manifest's [[project]] block), because
	// one app's bundle must not be able to rename a group it shares with apps
	// it knows nothing about.
	Project *string `toml:"project"`

	HibernateResetToDefault bool `toml:"-"`
}

// WorkerManifest mirrors the [app.worker] inline table. All fields are
// pointers so "absent" (nil) is distinct from an explicit zero value.
type WorkerManifest struct {
	Isolation              *string `toml:"isolation"`
	GroupedSize            *int    `toml:"grouped_size"`
	MaxWorkers             *int    `toml:"max_workers"`
	WarmSpares             *int    `toml:"warm_spares"`
	MaxSessionLifetimeSecs *int    `toml:"max_session_lifetime_secs"`
}

// AutoscaleSettings mirrors the [app] autoscale inline table. The block is an
// atomic unit: when present, all four columns are reconciled together (matching
// the PATCH /api/apps autoscale object and `SetAppAutoscale`). Enabled is a
// pointer so a declared block must state it explicitly - this rejects an
// incomplete block like `{ target = 0.9 }` that would otherwise persist an
// incoherent all-zero policy. Target is a fraction (0,1] of the per-replica
// session cap; 0 inherits the runtime default.
type AutoscaleSettings struct {
	Enabled     *bool   `toml:"enabled"`
	MinReplicas int     `toml:"min_replicas"`
	MaxReplicas int     `toml:"max_replicas"`
	Target      float64 `toml:"target"`
}

// Command, startup/build timeouts, and readiness settings are not part of
// IsZero: they are read at boot, not reconciled into the DB. Env likewise
// belongs to the bundle and is resolved at launch. MemoryLimitMB /
// CPUQuotaPercent ARE reconciled into the DB (like Replicas), so they count.
func (a AppSettings) IsZero() bool {
	return a.Availability == nil && a.HibernateTimeoutMinutes == nil &&
		a.Replicas == nil &&
		a.MaxSessionsPerReplica == nil &&
		a.RenderSeconds == nil &&
		a.IdentityHeaders == nil &&
		a.UsageIdentityMode == nil &&
		a.MinWarmReplicas == nil &&
		a.MemoryLimitMB == nil &&
		a.CPUQuotaPercent == nil &&
		a.Autoscale == nil &&
		a.Worker == nil &&
		a.Icon == nil &&
		a.Name == nil &&
		a.Description == nil &&
		a.Project == nil &&
		!a.HibernateResetToDefault
}

// ScheduleSpec mirrors one [[schedule]] block, post-resolution: Command
// is set from either Cmd (shell-parsed) or CmdJSON (JSON-parsed) during
// LoadManifest so the application layer doesn't re-parse and never sees
// an unparseable manifest reach the DB.
type ScheduleSpec struct {
	Inputs         []string `toml:"inputs"`
	Name           string   `toml:"name"`
	Cron           string   `toml:"cron"`
	Cmd            string   `toml:"cmd"`
	CmdJSON        string   `toml:"cmd_json"`
	TimeoutSeconds *int     `toml:"timeout_seconds"`
	Overlap        string   `toml:"overlap"`
	Missed         string   `toml:"missed"`
	Disabled       bool     `toml:"disabled"`
	// Timezone is an optional IANA timezone for the schedule. Empty means
	// "inherit the server default". Validated against time.LoadLocation at
	// manifest parse time.
	Timezone string `toml:"timezone"`
	// OnSuccess controls the serving-data action after a successful run. The
	// first release supports only "none" (default) and a self "roll".
	OnSuccess string `toml:"on_success"`
	// MinRollInterval dampens high-cadence successful runs. It is meaningful
	// only when OnSuccess is "roll" and is stored as seconds by the API layer.
	MinRollInterval time.Duration `toml:"min_roll_interval"`
	// RollFallback controls what happens when a zero-downtime surge cannot be
	// admitted. "defer" is the safe default; "restart" accepts a stop-first
	// replacement and its availability gap.
	RollFallback string `toml:"roll_fallback"`
	// MaxDeferAge bounds capacity deferral. Zero preserves unlimited retries.
	MaxDeferAge time.Duration `toml:"max_defer_age"`

	// DeployTrigger declares whether deploy convergence runs this schedule.
	// "never" is cron/manual only, "first_deploy" bootstraps once, and
	// "bundle_change" requires a success from the exact promoted content digest.
	DeployTrigger string `toml:"deploy_trigger"`

	// OnFailure declares what a failed run means for the data the app serves.
	// "quarantine" (default) stops the app until a run succeeds, because the
	// run may have left a partial write. "keep_serving" states that the
	// producer publishes atomically, so the earlier publication stays valid.
	OnFailure string `toml:"on_failure"`
	// OnFailureDeclared reports whether the manifest states on_failure, as
	// opposed to taking the default.
	OnFailureDeclared bool `toml:"-"`

	Command []string `toml:"-"`
}

// AppAccess declares per-app group access rules in the manifest. Groups in
// viewer_groups get the viewer role; groups in manager_groups get manager.
// These reconcile into app_group_access as source='manifest' on each deploy.
type AppAccess struct {
	ViewerGroups  []string `toml:"viewer_groups"`
	ManagerGroups []string `toml:"manager_groups"`
}

func (a AppAccess) IsZero() bool {
	return len(a.ViewerGroups) == 0 && len(a.ManagerGroups) == 0
}

// TracingSettings mirrors the [tracing] section. Auto overrides the fleet's
// tracing.auto_instrument_apps default in either direction; nil (section or
// key absent) means "inherit the fleet default". The override is re-read from
// the bundle at every boot, so it travels with each deployed version,
// including rollbacks.
type TracingSettings struct {
	Auto *bool `toml:"auto"`
}

// Manifest is the decoded shinyhub.toml.
type Manifest struct {
	Entitlements entitlementpolicy.Policy `toml:"entitlements" json:"-"`
	// Sparse declarations preserve omitted live policy and manifest access rules.
	// Fleet sets this when it materializes settings for a source without a manifest.
	Sparse    bool            `toml:"sparse"`
	App       AppSettings     `toml:"app"`
	Hooks     []Hook          `toml:"hook"`
	Schedules []ScheduleSpec  `toml:"schedule"`
	Access    AppAccess       `toml:"access"`
	Tracing   TracingSettings `toml:"tracing"`
}

// defaultHookTimeout caps an individual hook's wall-clock runtime when the
// manifest does not specify one. Long enough for a database migration on a
// real bundle, short enough that a runaway hook doesn't pin the deploy lock
// forever.
const defaultHookTimeout = 5 * time.Minute

// hookWaitDelay bounds how long runHookExec keeps draining a hook's
// stdout/stderr pipe after its process group has been signalled to exit.
// Without it, a killed leader that leaves a backgrounded grandchild holding
// the pipe's write end blocks Wait forever even though every relevant
// process has been told to die.
const hookWaitDelay = 10 * time.Second

// LoadManifest reads shinyhub.toml from bundleDir. Returns (nil, nil) when
// no manifest is present so callers can treat the file as optional. A
// malformed manifest is fatal: deploys must not silently skip declared
// hooks because the operator mistyped a field.
func LoadManifest(bundleDir string) (*Manifest, error) {
	return loadManifest(bundleDir, ParseManifest)
}

// LoadSourceManifest validates settings before their fleet policy is projected
// out of the runtime bundle.
func LoadSourceManifest(dir string) (*Manifest, error) {
	return loadManifest(dir, ParseSourceManifest)
}

func loadManifest(bundleDir string, parse func([]byte) (*Manifest, error)) (*Manifest, error) {
	data, err := storage.ReadBundleFile(bundleDir, ManifestFilename, appenv.MaxManifestBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", ManifestFilename, err)
	}
	return parse(data)
}

// ParseManifest decodes and validates shinyhub.toml content exactly as a
// deploy does, so a caller holding the bytes (a preflight request, a test)
// gets the same manifest and the same error text as LoadManifest.
func ParseManifest(data []byte) (*Manifest, error) {
	return parseManifest(data, false)
}

// ParseSourceManifest accepts policy declarations for fleet source tooling.
func ParseSourceManifest(data []byte) (*Manifest, error) {
	return parseManifest(data, true)
}

func parseManifest(data []byte, allowEntitlements bool) (*Manifest, error) {
	var m Manifest
	meta, err := boundtoml.Decode(data, &m, appenv.MaxManifestCost)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", ManifestFilename, err)
	}
	if meta.IsDefined("entitlements") {
		if !allowEntitlements {
			return nil, fmt.Errorf("manifest entitlements require fleet apply")
		}
		if kind := meta.Type("entitlements"); (kind != "" && kind != "Hash") || m.Sparse {
			return nil, fmt.Errorf("entitlements must be a table in a full manifest")
		}
		if m.Entitlements == nil {
			m.Entitlements = entitlementpolicy.Policy{}
		}
		if err := m.Entitlements.Validate(); err != nil {
			return nil, fmt.Errorf("manifest [entitlements]: %w", err)
		}
	}
	// The decoder matches key names without regard to case, so the written
	// keys are looked up the same way. Two spellings of one key would leave
	// its value to chance.
	written := map[string]int{}
	for _, key := range meta.Keys() {
		if len(key) != 2 || !strings.EqualFold(key[0], "app") {
			continue
		}
		for _, name := range []string{"mcp", "mcp_tools"} {
			if strings.EqualFold(key[1], name) {
				written[name]++
			}
		}
	}
	for _, name := range []string{"mcp", "mcp_tools"} {
		if written[name] > 1 {
			return nil, fmt.Errorf("app.%s is written more than once; key names are matched without regard to case", name)
		}
	}
	m.App.MCPOptOut = written["mcp"] == 1 && !m.App.MCP
	m.App.MCPToolsListed = written["mcp_tools"] == 1
	if meta.IsDefined("app", "env") && meta.Type("app", "env") != "Hash" {
		return nil, fmt.Errorf("app.env must be a table of strings")
	}
	// Strict-mode: reject any key that did not map to a known struct field.
	// Catches typos and future-compatibility mismatches at deploy time rather
	// than silently ignoring them.
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("parse %s: unknown field(s): %s", ManifestFilename, strings.Join(keys, ", "))
	}
	if m.Sparse {
		allowed := map[string]bool{"availability": true, "replicas": true, "min_warm_replicas": true, "max_sessions_per_replica": true, "autoscale": true, "hibernate_timeout_minutes": true, "render_seconds": true, "env": true}
		for _, key := range meta.Keys() {
			if key[0] == "sparse" {
				continue
			}
			if key[0] != "app" || (len(key) > 1 && !allowed[key[1]]) {
				return nil, fmt.Errorf("sparse manifest only accepts app sizing, lifecycle, availability and env declarations: %s", key.String())
			}
		}
	}
	m.App.InheritLivePolicy = m.Sparse
	for i, h := range m.Hooks {
		if err := validateHook(h); err != nil {
			return nil, fmt.Errorf("%s [[hook]] #%d: %w", ManifestFilename, i+1, err)
		}
	}
	if err := normalizeAndValidateApp(&m.App); err != nil {
		return nil, fmt.Errorf("%s [app]: %w", ManifestFilename, err)
	}
	seen := make(map[string]bool, len(m.Schedules))
	for i := range m.Schedules {
		if err := resolveAndValidateSchedule(&m.Schedules[i]); err != nil {
			return nil, fmt.Errorf("%s [[schedule]] #%d: %w", ManifestFilename, i+1, err)
		}
		name := m.Schedules[i].Name
		if seen[name] {
			return nil, fmt.Errorf("%s [[schedule]] #%d: duplicate name %q", ManifestFilename, i+1, name)
		}
		seen[name] = true
	}
	for _, g := range append(append([]string{}, m.Access.ViewerGroups...), m.Access.ManagerGroups...) {
		if strings.TrimSpace(g) == "" {
			return nil, fmt.Errorf("manifest [access]: group names must be non-empty")
		}
	}
	return &m, nil
}

func validateHook(h Hook) error {
	switch h.On {
	case HookPostDeploy:
	case "":
		return errors.New("missing `on`")
	default:
		return fmt.Errorf("unknown trigger %q (supported: post-deploy)", h.On)
	}
	if len(h.Command) == 0 {
		return errors.New("missing `command`")
	}
	for _, arg := range h.Command {
		if arg == "" {
			return errors.New("`command` contains an empty arg")
		}
	}
	if h.Timeout < 0 {
		return fmt.Errorf("negative timeout %s", h.Timeout)
	}
	if h.Timeout > time.Hour {
		return fmt.Errorf("timeout %s exceeds the 1h maximum", h.Timeout)
	}
	return nil
}

var mcpToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func normalizeAndValidateApp(a *AppSettings) error {
	if len(a.MCPTools) > 32 || (len(a.MCPTools) > 0 && !a.MCP) {
		return errors.New("mcp_tools requires mcp = true and permits at most 32 names")
	}
	seenTools := make(map[string]bool, len(a.MCPTools))
	for _, name := range a.MCPTools {
		if !mcpToolName.MatchString(name) || seenTools[name] {
			return fmt.Errorf("invalid or duplicate mcp_tools name %q", name)
		}
		seenTools[name] = true
	}
	if a.MCPSnapshotTool != "" && !seenTools[a.MCPSnapshotTool] {
		return errors.New("mcp_snapshot_tool must name a registered mcp_tools entry")
	}
	for name, description := range a.MCPToolDescriptions {
		if !seenTools[name] || strings.TrimSpace(description) == "" || len(description) > 2000 {
			return fmt.Errorf("invalid mcp_tool_descriptions entry %q", name)
		}
	}
	if err := appenv.ValidateBundle(a.Env); err != nil {
		return err
	}

	if a.VersionSwitch != "" && a.VersionSwitch != "manual" && a.VersionSwitch != "when_hidden" {
		return fmt.Errorf("app.version_switch must be manual or when_hidden, got %q", a.VersionSwitch)
	}
	switch a.Framework {
	case "", "fastapi", "plumber":
	default:
		return fmt.Errorf("framework must be fastapi or plumber when declared, got %q", a.Framework)
	}
	if a.Framework != "" && a.Command != nil {
		return fmt.Errorf("framework and command are mutually exclusive")
	}

	if a.HibernateTimeoutMinutes != nil {
		switch v := *a.HibernateTimeoutMinutes; {
		case v == -1:
			a.HibernateResetToDefault = true
			a.HibernateTimeoutMinutes = nil
		case v < 0:
			return fmt.Errorf("hibernate_timeout_minutes must be -1 (reset to default), 0 (disable), or a positive number; got %d", v)
		}
	}
	if a.Replicas != nil && *a.Replicas < 1 {
		return fmt.Errorf("replicas must be >= 1, got %d", *a.Replicas)
	}
	if a.MaxSessionsPerReplica != nil && (*a.MaxSessionsPerReplica < 0 || *a.MaxSessionsPerReplica > 1000) {
		return fmt.Errorf("max_sessions_per_replica must be between 0 and 1000, got %d", *a.MaxSessionsPerReplica)
	}
	if a.Availability != nil && *a.Availability != "inherit" && *a.Availability != "off" && *a.Availability != "public" {
		return fmt.Errorf("availability must be inherit, off or public")
	}
	if a.RenderSeconds != nil {
		v := *a.RenderSeconds
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("render_seconds must be a finite number, got %v", v)
		}
		if v < 0 || v > 600 {
			return fmt.Errorf("render_seconds must be between 0 and 600, got %v", v)
		}
	}
	if a.UsageIdentityMode != nil {
		v := strings.TrimSpace(*a.UsageIdentityMode)
		switch v {
		case "disabled", "unattributed", "pseudonymous", "identified":
			a.UsageIdentityMode = &v
		default:
			return fmt.Errorf("usage_identity_mode must be disabled, unattributed, pseudonymous, or identified; got %q", v)
		}
	}
	if a.MinWarmReplicas != nil && (*a.MinWarmReplicas < 0 || *a.MinWarmReplicas > 1000) {
		return fmt.Errorf("min_warm_replicas must be between 0 and 1000, got %d", *a.MinWarmReplicas)
	}
	if a.StartupTimeoutSeconds != nil && (*a.StartupTimeoutSeconds < 1 || *a.StartupTimeoutSeconds > 3600) {
		return fmt.Errorf("startup_timeout_seconds must be between 1 and 3600, got %d", *a.StartupTimeoutSeconds)
	}
	if a.ReadinessPath != "" {
		if !strings.HasPrefix(a.ReadinessPath, "/") {
			return fmt.Errorf("readiness_path must start with '/', got %q", a.ReadinessPath)
		}
		if strings.ContainsAny(a.ReadinessPath, "?#") {
			return fmt.Errorf("readiness_path must not contain a query or fragment, got %q", a.ReadinessPath)
		}
		if _, err := url.ParseRequestURI(a.ReadinessPath); err != nil {
			return fmt.Errorf("readiness_path is not a valid HTTP request path: %q", a.ReadinessPath)
		}
	}
	if a.ReadinessStatus != nil && (*a.ReadinessStatus < 100 || *a.ReadinessStatus > 599) {
		return fmt.Errorf("readiness_status must be between 100 and 599, got %d", *a.ReadinessStatus)
	}
	if a.BuildTimeoutSeconds != nil && (*a.BuildTimeoutSeconds < 30 || *a.BuildTimeoutSeconds > 7200) {
		return fmt.Errorf("build_timeout_seconds must be between 30 and 7200, got %d", *a.BuildTimeoutSeconds)
	}
	if a.MemoryLimitMB != nil {
		if err := ValidateMemoryLimitMB(*a.MemoryLimitMB); err != nil {
			return err
		}
	}
	if a.CPUQuotaPercent != nil {
		if err := ValidateCPUQuotaPercent(*a.CPUQuotaPercent); err != nil {
			return err
		}
	}
	if a.Command != nil {
		if err := validateCommandTemplate(a.Command); err != nil {
			return err
		}
	}
	if a.Autoscale != nil {
		if err := validateAutoscale(*a.Autoscale); err != nil {
			return err
		}
	}
	// "" is the documented "uploads own this icon" clear, so only a non-empty
	// value is validated.
	if a.Icon != nil && *a.Icon != "" {
		if err := ValidateIconEmoji(*a.Icon); err != nil {
			return fmt.Errorf("icon: %w", err)
		}
	}
	// Normalize in place so the trimmed value is what reconciles into the DB;
	// a name of only whitespace is a validation error, not a silent "".
	if a.Name != nil {
		v, err := appmetaspec.NormalizeName(*a.Name)
		if err != nil {
			return err
		}
		a.Name = &v
	}
	if a.Description != nil {
		v, err := appmetaspec.NormalizeDescription(*a.Description)
		if err != nil {
			return err
		}
		a.Description = &v
	}
	// Trim then validate, so the stored value is exactly what the slug rule
	// allows. "" stays "" and means "no project".
	if a.Project != nil {
		v := strings.TrimSpace(*a.Project)
		if v != "" && !slugpkg.Valid(v) {
			return fmt.Errorf("project must be %s", slugpkg.HumanRule)
		}
		a.Project = &v
	}
	if a.Worker != nil {
		ws := config.WorkerSettings{}
		if a.Worker.Isolation != nil {
			ws.Isolation = config.WorkerIsolationMode(*a.Worker.Isolation)
		}
		if a.Worker.GroupedSize != nil {
			ws.GroupedSize = *a.Worker.GroupedSize
		}
		if a.Worker.MaxWorkers != nil {
			ws.MaxWorkers = *a.Worker.MaxWorkers
		}
		if a.Worker.WarmSpares != nil {
			ws.WarmSpares = *a.Worker.WarmSpares
		}
		if a.Worker.MaxSessionLifetimeSecs != nil {
			ws.MaxSessionLifetime = *a.Worker.MaxSessionLifetimeSecs
		}
		// Parse-time validates shape only; clustered and host-budget checks
		// belong to the server path (validateManifestForServer).
		if err := config.ValidateWorkerSettings(ws, false, 0, 0); err != nil {
			return fmt.Errorf("worker: %w", err)
		}
	}
	return nil
}

// validateAutoscale enforces the parse-time bounds of a declared [app]
// autoscale block via the shared autoscalespec validator (also used by the
// fleet manifest), minus the runtime MaxReplicas ceiling, which needs server
// config and is checked in validateManifestForServer.
func validateAutoscale(as AutoscaleSettings) error {
	return autoscalespec.Validate(autoscalespec.Params{
		Enabled:     as.Enabled,
		MinReplicas: as.MinReplicas,
		MaxReplicas: as.MaxReplicas,
		Target:      as.Target,
	})
}

func resolveAndValidateSchedule(s *ScheduleSpec) error {
	if s.Cmd != "" && s.CmdJSON != "" {
		return errors.New("specify exactly one of `cmd` or `cmd_json`")
	}
	switch {
	case s.CmdJSON != "":
		var argv []string
		if err := json.Unmarshal([]byte(s.CmdJSON), &argv); err != nil {
			return fmt.Errorf("parse cmd_json: %w", err)
		}
		s.Command = argv
	case s.Cmd != "":
		argv, err := shellwords.Parse(s.Cmd)
		if err != nil {
			return fmt.Errorf("parse cmd: %w", err)
		}
		s.Command = argv
	default:
		return errors.New("one of `cmd` or `cmd_json` is required")
	}

	timeout := 3600
	if s.TimeoutSeconds != nil {
		timeout = *s.TimeoutSeconds
	}
	overlap := s.Overlap
	if overlap == "" {
		overlap = "skip"
	}
	missed := s.Missed
	if missed == "" {
		missed = "skip"
	}

	if err := schedulespec.Validate(s.Name, s.Cron, s.Timezone, s.Command, timeout, overlap, missed); err != nil {
		return err
	}
	onSuccess, rollFallback, err := schedulespec.ValidateActivationPolicy(
		s.OnSuccess, s.MinRollInterval, s.RollFallback, s.MaxDeferAge)
	if err != nil {
		return err
	}

	if s.TimeoutSeconds == nil {
		s.TimeoutSeconds = &timeout
	}
	if s.Overlap == "" {
		s.Overlap = overlap
	}
	if s.Missed == "" {
		s.Missed = missed
	}
	s.OnSuccess = onSuccess
	s.RollFallback = rollFallback
	s.Inputs, err = schedulespec.NormalizeInputs(s.Inputs)
	if err != nil {
		return err
	}
	s.DeployTrigger, err = schedulespec.NormalizeDeployTrigger(s.DeployTrigger)
	if err != nil {
		return err
	}
	s.OnFailureDeclared = strings.TrimSpace(s.OnFailure) != ""
	s.OnFailure, err = schedulespec.ValidateOnFailure(s.OnFailure, s.DeployTrigger, s.OnSuccess)
	if err != nil {
		return err
	}
	return nil
}

// PostDeploy returns the subset of hooks that should fire after dependency
// installation but before app processes start. Order is preserved.
func (m *Manifest) PostDeploy() []Hook {
	if m == nil {
		return nil
	}
	var out []Hook
	for _, h := range m.Hooks {
		if h.On == HookPostDeploy {
			out = append(out, h)
		}
	}
	return out
}

// hookRunner is the test seam: production runs hooks via exec.CommandContext,
// tests substitute a function that records invocations without spawning real
// processes. Kept as a package-level var so a test can swap it in t.Cleanup.
var hookRunner = runHookExec

type hookInstrumentationKey struct{}

type hookInstrumentation struct {
	overlay  []string
	hostDeps bool
}

// RunPostDeployHooks executes each hook sequentially in bundleDir, streaming
// stdout/stderr to logOut. It stops on the first failure so a deploy never
// proceeds past a broken setup step. Hooks inherit `extraEnv` on top of the
// parent process env so callers can inject the same variables the app will
// see at start (PORT excluded — that's per-replica).
func RunPostDeployHooks(ctx context.Context, bundleDir string, hooks []Hook, extraEnv []string, logOut io.Writer) error {
	return runPostDeployHooks(ctx, bundleDir, hooks, extraEnv, logOut, nil)
}

func runPostDeployHooks(ctx context.Context, bundleDir string, hooks []Hook, extraEnv []string, logOut io.Writer, progress func(index int, hook Hook, completed bool)) error {
	for i, h := range hooks {
		timeout := h.Timeout
		if timeout == 0 {
			timeout = defaultHookTimeout
		}
		fmt.Fprintf(logOut, "▶ hook[%d]: %s (timeout %s)\n", i, strings.Join(h.Command, " "), timeout)
		if progress != nil {
			progress(i, h, false)
		}
		hookCtx, cancel := context.WithTimeout(ctx, timeout)
		started := time.Now()
		argv := h.Command
		if opts, ok := ctx.Value(hookInstrumentationKey{}).(hookInstrumentation); ok {
			argv, _ = pythontrace.Wrap(argv, opts.overlay, pythonEnvironmentPrefix(bundleDir, opts.overlay, opts.hostDeps))
		}
		err := hookRunner(hookCtx, bundleDir, argv, extraEnv, logOut)
		cancel()
		if err != nil {
			fmt.Fprintf(logOut, "✗ hook[%d]: failed (duration %s): %v\n", i, time.Since(started).Round(time.Millisecond), err)
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("hook[%d] (%s) timed out after %s", i, strings.Join(h.Command, " "), timeout)
			}
			return fmt.Errorf("hook[%d] (%s): %w", i, strings.Join(h.Command, " "), err)
		}
		if progress != nil {
			progress(i, h, true)
		}
		fmt.Fprintf(logOut, "✓ hook[%d]: completed (exit_code 0, duration %s)\n", i, time.Since(started).Round(time.Millisecond))
	}
	return nil
}

// runHookExec is the production implementation of hookRunner. Stdout and
// stderr are merged into logOut so the deploy log keeps a single linear
// transcript matching what an operator would see if they ran the hook
// manually with `2>&1`.
//
// SEC-A1: a manifest [[hooks]] command is deployer-controlled code that
// previously ran directly on the host via exec.CommandContext, even when
// process isolation was enabled for the app itself. It now runs through
// sandboxedCommand (deploy.go), the same "standard"-tier Landlock
// confinement (write limited to bundleDir + the app's managed-Python dir +
// the build cache if the step may write it + /tmp + /dev, read-only elsewhere)
// internal/process/native.go applies to the app process. On a platform without
// Landlock support, sandboxedCommand returns argv unchanged and this behaves
// exactly as before.
func runHookExec(ctx context.Context, bundleDir string, argv []string, extraEnv []string, logOut io.Writer) error {
	argv, sandboxEnv, spec, err := sandboxedCommand(bundleDir, argv, stepBuildCache(ctx), extraEnv)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = bundleDir
	// Hooks are deployer-controlled code. Base the env on the scrubbed server
	// env (no SHINYHUB_* secrets), then layer the app's own env vars on top
	// so the hook sees what the app will see at start, minus server secrets,
	// then the sandbox's own extra vars (cache-dir redirects) last so they
	// always take effect under the sandbox. A host-side hook
	// runs against the host uv for every runtime, so the host build interpreter
	// policy goes last, authoritative over an app-set UV_PYTHON_*.
	cmd.Env = process.WithBuildInterpreterPolicy(append(append(process.SanitizedEnv(), extraEnv...), sandboxEnv...))
	release, err := confine(cmd, spec)
	if err != nil {
		return err
	}
	defer release()
	cmd.Stdout = logOut
	cmd.Stderr = logOut
	if process.HostUserIsolationEnabled() {
		// The isolation broker runs the hook as the app's own user and owns
		// its process lifetime, so the process-group handling below applies
		// only to a hook this server executes directly.
		return process.RunHostCommand(ctx, cmd, logOut)
	}

	// Run the hook as the leader of its own process group so the whole
	// group, not just the leader, can be killed in one signal. Without this,
	// a leader that backgrounds a step (`migrate.sh &`) and returns leaves
	// that grandchild attached to no process this code controls once the
	// leader exits or is killed.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// WaitDelay bounds how long Wait keeps draining the hook's stdout/stderr
	// pipe once the group has been told to exit. Stdout/Stderr are an
	// io.Writer here, not an *os.File, so os/exec routes them through its own
	// pipe; a backgrounded grandchild inherits the write end and, without a
	// bound, Wait would block forever on a handle nothing here still tracks.
	cmd.WaitDelay = hookWaitDelay
	// Cancel runs when ctx is done. The default (*Cmd).Kill only signals the
	// leader, which does nothing for a backgrounded grandchild running under
	// the same group.
	cmd.Cancel = func() error {
		return killProcessGroup(cmd.Process.Pid)
	}

	if err := cmd.Start(); err != nil {
		return err
	}
	waitErr := waitKillingGroup(cmd)
	if waitErr != nil && ctx.Err() != nil {
		// The group was killed because the hook overran its timeout. Wait's
		// own error describes how the process died (e.g. "signal: killed"),
		// which alone doesn't satisfy errors.Is(err, context.DeadlineExceeded);
		// wrap ctx.Err() alongside it so runPostDeployHooks still reports
		// this as a timeout rather than an opaque exec failure.
		return fmt.Errorf("%w: %w", ctx.Err(), waitErr)
	}
	return waitErr
}

// killProcessGroup sends SIGKILL to every process in the group led by pid.
// pid must be a process group leader (its process group ID equals its own
// PID), which runHookExec guarantees via Setpgid. ESRCH means every process
// in the group has already exited, which is not an error here.
func killProcessGroup(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill process group %d: %w", pid, err)
	}
	return nil
}

// OnFailureDefaultNotes returns one advisory per data-publishing schedule
// that takes the on_failure default. The default stops the app after a failed
// run, which is a consequence the manifest never states, so the deploy says
// it once per schedule until the manifest declares either policy.
func (m *Manifest) OnFailureDefaultNotes() []string {
	if m == nil {
		return nil
	}
	var notes []string
	for _, s := range m.Schedules {
		if s.OnFailureDeclared || !schedulespec.PublishesData(s.DeployTrigger, s.OnSuccess) {
			continue
		}
		notes = append(notes, fmt.Sprintf("schedule %q: a cron or manual run that fails after it may have written data stops this app until a rerun succeeds, because on_failure defaults to \"quarantine\". Declare on_failure = \"keep_serving\" if the job publishes atomically, or on_failure = \"quarantine\" to confirm the default.", s.Name))
	}
	return notes
}
