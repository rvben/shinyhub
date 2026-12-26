package cli

// fieldSpec describes one field of a command's structured output.
type fieldSpec struct {
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	Items    *typeSpec `json:"items,omitempty"`
	Nullable bool      `json:"nullable,omitempty"`
	Desc     string    `json:"description,omitempty"`
}

type typeSpec struct {
	Type string `json:"type"`
}

func v03Fields(fields []fieldSpec) []fieldSpec {
	out := make([]fieldSpec, len(fields))
	copy(out, fields)
	for i := range out {
		if out[i].Type == "boolean|null" {
			out[i].Type = "boolean"
			out[i].Nullable = true
		}
		if out[i].Type == "array" && out[i].Items == nil {
			out[i].Items = &typeSpec{Type: "object"}
		}
	}
	return out
}

// cmdAnnotation supplies what the cobra tree cannot know about a command.
// Mutating remains a *bool because the registry predates v0.3 and nil still
// means "not reviewed". Generation converts it to the required v0.3 effects
// value, and the full-tree conformance test rejects missing annotations.
type cmdAnnotation struct {
	Mutating            *bool
	Stability           string // absent (empty) means unspecified; omitted from document
	Cardinality         string // v0.3 data cardinality override; inferred as single/unbounded when empty
	OutputFields        []fieldSpec
	EnvelopeFields      []fieldSpec       // list commands: envelope-level keys
	Streaming           bool              // stdout is a line stream (ndjson mode)
	ExitCodePassthrough bool              // schedule --follow family
	ArgTypes            map[string]string // flag/positional name -> type override (e.g. "path")
	ArgEnums            map[string][]string
	Notes               string // freeform extension note
}

func boolp(b bool) *bool { return &b }

// unmountFields is what the two commands that end a shared-data mount report.
var unmountFields = []fieldSpec{
	{Name: "status", Type: "string", Desc: "unmounted"},
	{Name: "slug", Type: "string", Desc: "app that had the mount"},
	{Name: "source_slug", Type: "string", Desc: "app whose data it was"},
	{Name: "unmounted", Type: "boolean"},
	{Name: "restarted", Type: "boolean", Desc: "app that had the mount was restarted"},
	{Name: "app_status", Type: "string", Nullable: true, Desc: "its status afterwards; present when it was running"},
	{Name: "restart_error", Type: "string", Nullable: true, Desc: "why it is stopped; present when the restart failed"},
}

var ro = boolp(false) // read-only
var mut = boolp(true) // mutating

// schemaAnnotations is keyed by command path: space-joined command names
// below the root, e.g. "apps list", "schedule add", "serve".
var schemaAnnotations = map[string]cmdAnnotation{
	"announcements": {Mutating: ro},
	"announcements publish": {Mutating: mut, ArgEnums: map[string][]string{"--severity": {"information", "warning", "critical"}}, Notes: "Requires exactly one of positive --ttl or future --ends-at. Platform-wide administrator credentials or a root-issued host-local announcement token required. Writes are not automatically retried; ambiguous write outcomes return internal/exit 1 with an inspection hint.", OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "id", Type: "string"}, {Name: "announcement", Type: "object"},
	}},
	"announcements get":  {Mutating: ro, OutputFields: announcementOutputFields},
	"announcements list": {Mutating: ro, Cardinality: "unbounded", OutputFields: announcementOutputFields, EnvelopeFields: []fieldSpec{{Name: "items", Type: "array"}, {Name: "total", Type: "integer"}, {Name: "limit", Type: "integer"}, {Name: "offset", Type: "integer"}}, Notes: "Traverses the paginated history before applying --limit, --offset and --fields; total is the fetched history size."},
	"announcements disable": {Mutating: mut, Notes: "Reads the latest revision before PATCH. Use --expected-revision from publish to protect subsequent edits; mismatch returns conflict/exit 5. Already disabled or archived records succeed without writes; ambiguous write outcomes return internal/exit 1.", OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "id", Type: "string"}, {Name: "publication", Type: "string"}, {Name: "revision", Type: "integer"},
	}},
	"status":   {Mutating: ro, Notes: "Host-local active PID publication and retired generations; no server request.", OutputFields: []fieldSpec{{Name: "status", Type: "string"}, {Name: "pid", Type: "integer"}, {Name: "retired", Type: "object"}}},
	"diagnose": {Mutating: ro},
	"diagnose python": {Mutating: mut, Stability: "experimental",
		ArgTypes: map[string]string{"pid": "integer", "--python": "path", "--save": "path"},
		Notes:    "Host-local Python diagnostics. Does not contact a server or change the target. Requires a target-compatible Python 3.15+ interpreter and process-inspection permissions. --save writes a new private HTML profile; existing files are refused.",
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string"},
			{Name: "pid", Type: "integer"},
			{Name: "python_version", Type: "string"},
			{Name: "path", Type: "string", Desc: "Present when a profile was saved"},
			{Name: "stacks", Type: "string", Desc: "Present for a stack dump"},
		}},
	"drafts":         {Mutating: ro},
	"drafts list":    {Mutating: ro, Notes: "Lists at most 100 retained drafts; expires_at and created_at are Unix seconds."},
	"drafts preview": {Mutating: boolp(true), Notes: "Creates a private expiring preview or returns the existing preview. Does not replace production."},
	"drafts promote": {Mutating: boolp(true), Notes: "Deploys the retained reviewed bundle. Rejects expired drafts and changed production baselines."},
	"drafts delete":  {Mutating: boolp(true), Notes: "Removes the preview and retained source archive. JSON output is the server's response, with preview_cleanup complete or deferred (then preview_slug and preview_app_id name the preview app: retry with apps delete <preview_slug> --if-app-id <preview_app_id>); when the draft was deleted but the response did not say how preview cleanup went, it is {status: deleted, id, preview_cleanup: unknown, message}."},

	"ci": {Mutating: mut, Streaming: true, ExitCodePassthrough: true,
		ArgTypes: map[string]string{"--identity-token-file": "path"},
		Notes:    "Exchanges a CI workload identity for a ten-minute app-scoped credential. Requires an explicit HTTPS host. Child command, output, and exit code pass through; put child flags after --. Never saves or prints credentials. GitHub Actions supports automatic OIDC acquisition; other providers use --identity-token-file (or - for stdin). No automatic renewal or exchange retries."},
	// Root pseudo-entry: only ArgTypes and ArgEnums are read from this entry
	// (walkCommand never looks up ""); Mutating is not set here. Used to
	// propagate inherited-flag overrides to every command without repetition.
	"": {
		ArgTypes: map[string]string{"--config": "path"},
		ArgEnums: map[string][]string{"--output": {"table", "json", "ndjson"}},
	},

	// ── local dev runner ─────────────────────────────────────────────────────
	"dev": {Mutating: mut, Streaming: true,
		ArgTypes: map[string]string{
			"dir": "path", "--data-dir": "path", "--env-file": "path", "--state-dir": "path",
		},
		Notes: "Local development is the default and does not mutate ShinyHub server state. App directories run directly; the nearest fleet.toml supplies manifest identity and shared bundle inputs, while a fleet root selects every local-source app unless --app narrows it. --standalone explicitly ignores fleet context. --remote <host> selects durable remote sessions and never falls back to the saved current host or SHINYHUB_HOST. Local dev automatically uses an interactive TUI when stdin, stdout, and stderr are terminals outside CI (TERM=dumb disables it). --tui=false or --output table streams plain logs; --output ndjson emits app-attributed phase, log, and process events with timestamp, candidate attempt, serving generation, and URL. Local phase values are preparing, reloading, restarting, resuming, starting, ready, failed, superseded, stopping, stopped, and exited; log sources are app and reload, with stdout/stderr stream identity. Process events report started/exited with pid and attempt. The TUI provides All apps and ShinyHub log scopes (a/s), and m toggles local host and app process-group resources sampled every two seconds; plain and NDJSON output do not poll resources. TUI r restarts the selected app through the readiness-checked candidate loop; x stops it and suspends saves; u resumes its latest source at the same URL. App crashes remain recoverable in the TUI. Plain and NDJSON sessions retain exit-on-crash behavior. Remote saves are debounced and digest-deduplicated. Multi-app remote mode preflights every existing target before mutation and emits app-attributed NDJSON; creation is single-app only."},
	"run": {Mutating: ro, Streaming: true,
		ArgTypes: map[string]string{"--data-dir": "path", "--env-file": "path", "--state-dir": "path"},
		OutputFields: []fieldSpec{
			{Name: "slug", Type: "string"},
			{Name: "url", Type: "string"},
			{Name: "port", Type: "integer"},
			{Name: "status", Type: "string"},
		}},

	// ── server-side commands ─────────────────────────────────────────────────
	"init": {Mutating: mut, ArgTypes: map[string]string{"--config": "path", "--admin-password-file": "path"}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "initialized"},
		{Name: "config_path", Type: "string"},
		{Name: "database_dsn", Type: "string"},
		{Name: "url", Type: "string"},
		{Name: "username", Type: "string"},
		{Name: "created_config", Type: "boolean"},
		{Name: "created_admin", Type: "boolean"},
	}},
	"serve":       {Mutating: mut, Streaming: true},
	"local-token": {Mutating: mut, ArgTypes: map[string]string{"--config": "path"}, ArgEnums: map[string][]string{"--scope": {"announcements"}}, Notes: "Root-only host-local credential issuance. Requires a live private Unix socket and server.pid_file. Prints only a secret token, regardless of output format; never saves client credentials. TTL is 1s..15m (default 10m). Issuance is audited and non-idempotent; the token authorizes only announcement management and cannot renew itself."},
	"reload": {Mutating: mut, ArgTypes: map[string]string{"--config": "path"}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "reloaded"},
		{Name: "previous_pid", Type: "integer"},
		{Name: "pid", Type: "integer", Desc: "Ready successor PID"},
	}},
	"validate-config": {Mutating: ro, ArgTypes: map[string]string{"--config": "path"}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "valid"},
		{Name: "valid", Type: "boolean", Desc: "configuration passed startup validation"},
		{Name: "warnings", Type: "array", Desc: "advisory warnings for CPU capacity on the machine running validation"},
		{Name: "effective_cpu_cores", Type: "number", Desc: "locally detected CPU capacity after cgroup limits; 0 if unknown"},
		{Name: "cpu_capacity_source", Type: "string", Desc: "source of locally detected capacity"},
	}},
	"backup": {Mutating: mut, ArgTypes: map[string]string{"--out": "path"}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "written"},
		{Name: "path", Type: "string"},
	}},
	"restore": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "restored"},
		{Name: "archive", Type: "string"},
	}},
	"rotate-secret": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "rotated"},
		{Name: "env_secrets", Type: "integer", Desc: "number of app-env secrets re-encrypted"},
		{Name: "worker_ca_rotated", Type: "boolean", Desc: "whether the worker CA key was re-encrypted"},
	}},
	"migrate-backend": {Mutating: mut, ArgTypes: map[string]string{"--to": "string"}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "migrated"},
		{Name: "tables", Type: "integer", Desc: "number of tables copied"},
		{Name: "rows", Type: "integer", Desc: "total rows copied"},
	}},
	"resolve-legacy-schedule-writers": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "clear when nothing needs resolving, resolved once acknowledged"},
		{Name: "legacy_schedule_writers", Type: "integer", Desc: "Legacy fenced runs found (clear) or interrupted (resolved)"},
		{Name: "producer_repair_required", Type: "boolean", Desc: "Present and true when status is resolved: a producer rerun is required before consumers can start"},
	}},
	"worker": {Mutating: mut, Streaming: true},

	// ── auth ─────────────────────────────────────────────────────────────────
	"connect": {Mutating: mut, ArgTypes: map[string]string{"--token-file": "path"}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "connected, current, or refreshed"},
		{Name: "host", Type: "string", Desc: "Normalized server URL the credential was saved under"},
		{Name: "name", Type: "string", Desc: "Short alias for the server; empty when unset"},
		{Name: "user", Type: "string", Desc: "Authenticated username"},
		{Name: "role", Type: "string", Desc: "Server role for the authenticated user"},
		{Name: "can_create_apps", Type: "boolean", Desc: "Whether this identity's role may deploy a new app; app_scope may restrict the allowed slugs"},
		{Name: "app_scope", Type: "array", Desc: "App slugs this credential is restricted to; empty when unrestricted or not reported by an older server"},
		{Name: "cli_version", Type: "string", Desc: "Version of the local CLI"},
		{Name: "server_version", Type: "string", Desc: "Version reported by the remote server"},
		{Name: "protocol_version", Type: "integer", Desc: "API protocol version reported by the remote server; zero for a legacy server"},
		{Name: "compatibility", Type: "string", Desc: "compatible or warning; incompatible servers are rejected before credentials are used"},
		{Name: "runtimes", Type: "array", Desc: "App runtimes the server reports as available"},
		{Name: "credentials_path", Type: "string", Desc: "Private file holding saved credentials"},
		{Name: "current", Type: "boolean", Desc: "Whether the saved host is the current default"},
		{Name: "current_host", Type: "string", Desc: "Server currently selected by default after this command"},
		{Name: "switched_from", Type: "string", Desc: "Previously-current server; empty when unchanged"},
		{Name: "credential", Type: "object", Desc: "Safe lifecycle metadata for the authenticated credential"},
		{Name: "previous_credential_revoked", Type: "boolean", Desc: "With --refresh, whether the previous server-side API key was revoked automatically"},
		{Name: "revoke_warning", Type: "string", Desc: "With --refresh, manual revocation guidance when automatic revocation failed"},
	}},
	"doctor": {Mutating: ro, ArgTypes: map[string]string{"dir": "path"}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "ready or not_ready"},
		{Name: "scope", Type: "string", Desc: "all, local, or remote"},
		{Name: "app_dir", Type: "string", Desc: "Absolute app directory when local checks run"},
		{Name: "host", Type: "string", Desc: "Selected remote server URL when remote checks run"},
		{Name: "slug", Type: "string", Desc: "Deployment target checked for access"},
		{Name: "checks", Type: "array", Desc: "Ordered checks with name, status, detail, optional fix, and structured credential metadata for credential-lifecycle"},
		{Name: "summary", Type: "object", Desc: "Counts of passed, warned, failed, and skipped checks"},
		{Name: "next_steps", Type: "array", Desc: "Exact commands or actions to continue"},
	}, Notes: "Read-only aggregate preflight. Exits 0 when ready (warnings do not fail), 1 for local/configuration blockers, 3 for auth/network blockers, and 6 when the selected host is reachable but ShinyHub is not ready."},
	"login": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "added or refreshed for direct login; --browser returns the connect command result"},
		{Name: "host", Type: "string", Desc: "Normalized server URL the credential was saved under"},
		{Name: "name", Type: "string", Desc: "Short alias for this server, usable as `shinyhub use <name>`; empty when unset"},
		{Name: "user", Type: "string", Desc: "Username the saved credential authenticates as; empty when the server did not report one"},
		{Name: "current", Type: "boolean", Desc: "Whether the saved host is the current default"},
		{Name: "current_host", Type: "string", Desc: "Server currently selected by default after this command"},
		{Name: "switched_from", Type: "string", Desc: "Server that was current before this login; empty when it did not change"},
		{Name: "credentials_path", Type: "string", Desc: "File the credential was written to"},
	}, Notes: "With --browser, see the connect command for output fields and credential reuse."},
	"logout": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "logged_out"},
		{Name: "host", Type: "string", Desc: "Server signed out of; absent with --all, which reports hosts instead"},
		{Name: "hosts", Type: "array", Desc: "Servers signed out of; present only with --all"},
		{Name: "current_host", Type: "string", Desc: "Server now current; empty when none are left"},
		{Name: "remaining_hosts", Type: "number", Desc: "Count of servers still saved"},
		{Name: "credentials_removed", Type: "boolean", Desc: "Whether the credentials file itself was deleted (true only when no servers remain)"},
	}},
	"whoami": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "ok"},
		{Name: "username", Type: "string"},
		{Name: "role", Type: "string"},
		{Name: "host", Type: "string", Desc: "Server URL the credentials target"},
		{Name: "environment_label", Type: "string", Desc: "Configured environment label; omitted for unmarked or older servers"},
		{Name: "can_create_apps", Type: "boolean", Desc: "Whether this identity's role may deploy a new app; app_scope may restrict the allowed slugs"},
		{Name: "app_scope", Type: "array", Desc: "App slugs this credential is restricted to; empty when unrestricted or not reported by an older server"},
		{Name: "credential", Type: "object", Desc: "Credential type, name, creation/last-use/expiry timestamps, lifecycle status, and seconds remaining"},
	}},
	"hosts": {Mutating: ro,
		OutputFields: []fieldSpec{
			{Name: "host", Type: "string", Desc: "Normalized server URL"},
			{Name: "name", Type: "string", Desc: "Short alias, usable as `shinyhub use <name>`; empty when unset"},
			{Name: "user", Type: "string", Desc: "Username the saved credential authenticates as; empty when not recorded"},
			{Name: "current", Type: "boolean", Desc: "Whether commands target this server by default"},
			{Name: "saved_at", Type: "string", Desc: "RFC 3339 timestamp of the last login to this server"},
		},
		EnvelopeFields: []fieldSpec{
			{Name: "items", Type: "array"},
			{Name: "total", Type: "number"},
			{Name: "limit", Type: "number"},
			{Name: "offset", Type: "number"},
			{Name: "current_host", Type: "string", Desc: "Server commands target by default; empty when none is selected"},
		},
		Notes: "Reads the local credentials file only; contacts no server, so it still answers when every saved server is down. Tokens are never printed.",
	},
	"use": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "switched, or unchanged when that server was already current"},
		{Name: "host", Type: "string", Desc: "Normalized server URL now current"},
		{Name: "name", Type: "string", Desc: "Short alias for that server; empty when unset"},
		{Name: "user", Type: "string", Desc: "Username the saved credential authenticates as; empty when not recorded"},
	}},

	// ── plan / deploy ────────────────────────────────────────────────────────
	"plan": {
		Mutating: ro,
		ArgTypes: map[string]string{"dir": "path"},
		ArgEnums: map[string][]string{
			"--visibility": {"private", "shared", "public", "internal"},
		},
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string", Desc: "planned"},
			{Name: "action", Type: "string", Desc: "create, update, or redeploy"},
			{Name: "change_status", Type: "string", Desc: "new, changed, unchanged, or unknown"},
			{Name: "changes", Type: "boolean|null", Desc: "Null when the remote server has no comparable live digest"},
			{Name: "host", Type: "string"},
			{Name: "app_url", Type: "string"},
			{Name: "slug", Type: "string"},
			{Name: "source", Type: "string"},
			{Name: "permission", Type: "string"},
			{Name: "visibility", Type: "string"},
			{Name: "lifecycle", Type: "string"},
			{Name: "remote", Type: "object"},
			{Name: "bundle", Type: "object", Desc: "Exact digest, sizes, files, and excluded paths"},
			{Name: "launch", Type: "object"},
			{Name: "manifest", Type: "object"},
			{Name: "warnings", Type: "array"},
			{Name: "deploy_command", Type: "string", Desc: "Copy-pasteable command that executes the planned deployment"},
			{Name: "exit_code", Type: "integer", Desc: "Process exit code for this plan invocation"},
		},
		Notes: "Read-only: builds the local archive and makes only GET requests. --detailed-exitcode and --fail-on-changes exit 2 for new, changed, or unknown content; unchanged content exits 0.",
	},
	"plan show": {Mutating: ro, ArgTypes: map[string]string{"PLAN": "path"}},
	"apply":     {Mutating: mut, ArgTypes: map[string]string{"PLAN": "path"}},
	"deploy": {
		Mutating: mut, Streaming: true,
		ArgEnums: map[string][]string{
			"--visibility": {"private", "shared", "public", "internal"},
		},
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string", Desc: "deployed"},
			{Name: "slug", Type: "string"},
			{Name: "deploy_count", Type: "integer", Nullable: true, Desc: "Cumulative deployment number, null when unavailable"},
			{Name: "version", Type: "string", Nullable: true, Desc: "Deployed version, null when unavailable"},
			{Name: "kept_hibernated", Type: "boolean", Desc: "True when deployment repaired a quarantined app and restored its saved hibernated state; wakes on the next request"},
			{Name: "kept_stopped", Type: "boolean", Desc: "True when the app was stopped before this deploy and was left stopped; start it with 'apps start <slug>' or deploy with --start"},
			{Name: "url", Type: "string", Desc: "Canonical user-facing app URL"},
			{Name: "opened", Type: "boolean", Desc: "True when --open successfully launched the default browser; false otherwise"},
			{Name: "warm_restarted", Type: "boolean", Desc: "True when --restart-after-warm cycled serving replicas after bundle data convergence"},
			{Name: "hooks_declared", Type: "integer", Desc: "Declared post-deploy hooks; omitted when zero or when an older server does not report hook counts"},
			{Name: "hooks_run", Type: "integer", Desc: "Post-deploy hooks completed successfully; omitted when zero"},
			{Name: "hooks_skipped", Type: "integer", Desc: "Post-deploy hooks skipped by a non-host runtime; omitted when zero"},
			{Name: "warning", Type: "string", Desc: "Present when deployment committed but schedule, status or metadata updates need attention"},
			{Name: "warnings", Type: "array", Desc: "Server advisories about shinyhub.toml settings that were accepted but cannot take effect as written (for example min_warm_replicas under elastic worker isolation); omitted when there are none"},
		},
		Notes: "--open implies --start and --wait, verifies public apps through their user-facing route, and launches the default browser; browser-launch failure is non-fatal and leaves opened=false with a copyable URL. --watch requires an explicit --host or SHINYHUB_HOST, implies --start and --wait, debounces and coalesces local changes, skips unchanged bundle digests, keeps running after recoverable deployment failures, opens only after its first successful deployment, and attributes every attempt to one development session. The target slug must exist by default; --create explicitly creates a persistent app, and --ephemeral creates a private app with --ttl (8h default, 15m-7d) and a generated slug when omitted. --create and --ephemeral are mutually exclusive. --git is not supported, --output json is rejected, and manifests with post-deploy hooks require --allow-repeated-hooks because each deployable change reruns them. --restart-after-warm implies --wait-for-warm and cycles serving replicas only when convergence repaired data after those replicas were already running; deliberately stopped apps remain stopped outside watch mode. Deploy-triggered producers execute against the exact candidate bundle before its replicas boot. --output json emits one final result document. --output ndjson emits ordered phase records followed by exactly one result or error event per deployment attempt; watch mode also emits watch phase records and can emit several attempt results or errors before its final stopped event. Event types are phase, result, and error, and phase statuses are started, progress, completed, warning, and failed. Older servers fall back to a synthetic terminal event. shinyhub.toml [app] startup_timeout_seconds (1-3600, default 120) sets the readiness deadline the deploy health check allows before declaring the app crashed; readiness_path (absolute path, default /) selects the GET endpoint and readiness_status (100-599, omitted accepts 2xx/3xx) can require an exact response. These travel with the bundle and also apply on local run, wake, scale, and rollback. build_timeout_seconds (30-7200, default 900) bounds the host-side environment build (uv sync / renv restore) that runs before readiness; a build that exceeds it fails build_failed, distinct from startup_timeout_seconds, and is inert under the docker runtime. shinyhub.toml [app] also accepts memory_limit_mb (0 or 16-1048576) and cpu_quota_percent (0 or 1-6400; 100 = 1 core) - per-replica cgroup v2 ceilings reconciled into the app on deploy (declared-only, like replicas); 0 = explicit unlimited, omitted = unchanged. Clear back to inherit-global with `shinyhub apps set --memory-limit-mb -1` / `--cpu-quota-percent -1`.",
	},

	// ── apps (container) ─────────────────────────────────────────────────────
	"apps": {Mutating: ro},

	"apps list": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "slug", Type: "string"},
		{Name: "status", Type: "string", Desc: "Observed state, including running | idle | stopped | hibernated | degraded | crashed"},
		{Name: "compatibility_quarantined", Type: "boolean", Desc: "New consumers are blocked by deployment or producer uncertainty"},
		{Name: "producer_repair_required", Type: "boolean", Desc: "At least one data producer requires successful repair"},
		{Name: "producer_repair_schedules", Type: "array", Items: &typeSpec{Type: "string"}, Desc: "Schedule names requiring successful repair"},
		{Name: "producer_repair_avoidable_schedules", Type: "array", Items: &typeSpec{Type: "string"}, Desc: "Repair schedules whose quarantine on_failure=keep_serving would have avoided: the schedule takes the quarantine policy and a cron or manual run failed"},
		{Name: "running_data_producers", Type: "array", Items: &typeSpec{Type: "string"}, Desc: "Schedule names currently writing shared data"},
		{Name: "desired_status", Type: "string", Desc: "Persisted lifecycle intent when it differs from observed status"},
		{Name: "replicas", Type: "integer", Desc: "Replica processes configured"},
		{Name: "replicas_running", Type: "integer", Desc: "Replica processes currently running"},
		{Name: "workers_running", Type: "integer", Desc: "Elastic workers currently running"},
		{Name: "effective_hibernate_timeout_minutes", Type: "number", Desc: "Per-app timeout resolved against the server default"},
		{Name: "sessions_ceiling", Type: "integer", Desc: "Configured admission capacity; 0 when uncapped"},
		{Name: "last_replica_error", Type: "string", Desc: "Active replica failure; empty after successful recovery"},
		{Name: "last_replica_exit", Type: "object", Desc: "Timestamped historical exit verdict, retained after recovery"},
		{Name: "redeploy_seq_launched", Type: "integer", Desc: "Newest settings change that requires a pool redeploy; owed while it exceeds last_redeploy.seq"},
		{Name: "last_redeploy", Type: "object", Nullable: true, Desc: "{seq,outcome,reason,at} for the latest served settings redeploy; outcome is completed | partial | failed | skipped; null before the first one"},
		{Name: "deploy_count", Type: "integer"},
		{Name: "deploying", Type: "boolean", Desc: "true only while a deployment or rollback is actively executing"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"apps show": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "status", Type: "string"},
		{Name: "desired_status", Type: "string", Desc: "Persisted lifecycle intent when status is overlaid from live process reality"},
		{Name: "access", Type: "string"},
		{Name: "owner_id", Type: "integer"},
		{Name: "replicas", Type: "integer"},
		{Name: "replicas_running", Type: "integer", Desc: "Replica processes currently running"},
		{Name: "workers_running", Type: "integer", Desc: "Elastic workers currently running"},
		{Name: "effective_hibernate_timeout_minutes", Type: "number", Desc: "Per-app timeout resolved against the server default"},
		{Name: "sessions_ceiling", Type: "integer", Desc: "Configured admission capacity; 0 when uncapped"},
		{Name: "last_replica_error", Type: "string", Desc: "Active replica failure; empty after successful recovery"},
		{Name: "last_replica_exit", Type: "object", Desc: "Timestamped historical exit verdict, retained after recovery"},
		{Name: "redeploy_seq_launched", Type: "integer", Desc: "Newest settings change that requires a pool redeploy; owed while it exceeds last_redeploy.seq"},
		{Name: "last_redeploy", Type: "object", Nullable: true, Desc: "{seq,outcome,reason,at} for the latest served settings redeploy; outcome is completed | partial | failed | skipped; null before the first one"},
		{Name: "max_sessions_per_replica", Type: "integer"},
		{Name: "memory_limit_mb", Type: "integer", Desc: "Per-replica memory ceiling in MiB; null = inherit global default, 0 = unlimited"},
		{Name: "cpu_quota_percent", Type: "integer", Desc: "Per-replica CPU ceiling in percent of one core (100 = 1 core); null = inherit, 0 = unlimited"},
		{Name: "deploy_count", Type: "integer"},
		{Name: "created_at", Type: "string"},
		{Name: "updated_at", Type: "string"},
		{Name: "autoscale_enabled", Type: "boolean"},
		{Name: "autoscale_min_replicas", Type: "integer"},
		{Name: "autoscale_max_replicas", Type: "integer"},
		{Name: "autoscale_target", Type: "number"},
		// Envelope-level fields returned alongside the app object.
		{Name: "replicas_status", Type: "array", Desc: "Replica state including data_generation and exact data_producer_{deployment_id,app_version,content_digest,fingerprint} when loaded by a schedule activation"},
		{Name: "effective_max_sessions_per_replica", Type: "integer"},
		{Name: "effective_autoscale_target", Type: "number"},
		{Name: "can_manage", Type: "boolean"},
		{Name: "autoscale_status", Type: "object"},
		{Name: "global_autoscale_enabled", Type: "boolean"},
		{Name: "runtime_mode", Type: "string", Desc: "native | docker"},
		{Name: "latest_schedule_activations", Type: "array", Desc: "Latest durable serving-data activation per schedule snapshot, including deleted schedules"},
		{Name: "schedule_convergence_satisfied", Type: "boolean", Desc: "True when every enabled deploy-trigger policy is satisfied by the authoritative producer state"},
		{Name: "compatibility_quarantined", Type: "boolean", Desc: "True when consumer starts are blocked because a producer may have left shared data incompatible"},
		{Name: "producer_repair_required", Type: "boolean", Desc: "True when any schedule has an uncertain physical data write that requires successful producer repair"},
		{Name: "producer_repair_schedules", Type: "array", Items: &typeSpec{Type: "string"}, Desc: "Schedule names requiring successful repair"},
		{Name: "producer_repair_avoidable_schedules", Type: "array", Items: &typeSpec{Type: "string"}, Desc: "Repair schedules whose quarantine on_failure=keep_serving would have avoided: the schedule takes the quarantine policy and a cron or manual run failed"},
		{Name: "running_data_producers", Type: "array", Items: &typeSpec{Type: "string"}, Desc: "Schedule names currently writing shared data"},
		{Name: "data_refresh_failed_schedules", Type: "array", Items: &typeSpec{Type: "string"}, Desc: "Data-publishing schedule names whose latest finished run did not succeed; with on_failure=keep_serving the app keeps serving earlier data"},
		{Name: "deploy_trigger_schedules", Type: "array", Desc: "Per-schedule desired obligation and authoritative last-writer provenance"},
		{Name: "resource_enforcement", Type: "object", Desc: "{memory,cpu} booleans: whether each per-app limit is actually enforced (native is best-effort, gated on cgroup delegation)"},
		{Name: "worker_isolation", Type: "string", Desc: "Session isolation mode as stored: multiplex | grouped | per_session, or empty when the app inherits the fleet default"},
		{Name: "effective_worker_isolation", Type: "string", Desc: "worker_isolation resolved against the fleet default, so never empty; read this to decide what the app's pool supports"},
		{Name: "worker_grouped_size", Type: "integer", Desc: "Clients per grouped worker (>= 1 when isolation is grouped)"},
		{Name: "worker_max_workers", Type: "integer", Desc: "Demand-driven worker ceiling for grouped/per_session modes"},
		{Name: "worker_warm_spares", Type: "integer", Desc: "Never-used elastic workers kept prebooted; frozen and memory-reclaimed when snapshotting is available"},
		{Name: "worker_max_session_lifetime_secs", Type: "integer", Desc: "Absolute worker lifetime in seconds (0 = unlimited)"},
		{Name: "worker_pool", Type: "object", Desc: "Live elastic capacity view: {mode,sessions_per_worker,max_workers,ceiling,workers:[{slot_id,status,sessions,pid,port}]}; present only while a grouped/per_session pool exists"},
		{Name: "render_seconds", Type: "number", Desc: "Cost of one page render in CPU-seconds; 0 disables render-aware admission pacing"},
		{Name: "render_pacing", Type: "object", Desc: "Advisory pacing summary {render_seconds,effective_cores,cores_source,suggested_max_sessions_per_replica,current_effective_max_sessions_per_replica,cadence_assumption_seconds}; present only while render_seconds > 0"},
		{Name: "rejects_by_reason", Type: "object", Desc: "Rolling 10-minute rejection rollup {window_seconds,counts:{reason:count}}; omitted when the app has had no rejections in the window"},
	}},
	"apps open": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "ready"},
		{Name: "slug", Type: "string"},
		{Name: "url", Type: "string", Desc: "Canonical user-facing app URL"},
		{Name: "opened", Type: "boolean", Desc: "True when the default browser launched; false with --no-browser or when no browser is available"},
		{Name: "app_status", Type: "string", Desc: "App lifecycle status observed before opening"},
	}, Notes: "May wake a sleeping app through its user-facing route. Public running routes are smoke-tested first; private/shared routes use the browser's normal sign-in session and never receive the CLI token."},
	"apps logs": {Mutating: ro, Streaming: true,
		Notes: "--run reads one immutable execution, --runs lists retained execution history, and --system wraps one-shot application output with recorded supervisor start/exit markers and terminal exit diagnostics."},
	"apps metrics": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "status", Type: "string"},
		{Name: "sessions_cap", Type: "integer", Desc: "Per-replica session cap; for grouped/per_session apps the per-worker cap (ceiling = max_workers x sessions_cap)"},
		{Name: "worker_isolation", Type: "string", Desc: "grouped | per_session when the app runs an elastic pool; omitted for multiplex"},
		{Name: "max_workers", Type: "integer", Desc: "Elastic worker ceiling; omitted for multiplex"},
		{Name: "metrics_available", Type: "boolean"},
		{Name: "cpu_percent", Type: "number", Desc: "Aggregate CPU% across replicas"},
		{Name: "rss_bytes", Type: "integer", Desc: "Aggregate resident memory across replicas"},
		{Name: "pss_bytes", Type: "integer", Desc: "Proportional set size for the first running replica; null outside native Linux"},
		{Name: "uss_bytes", Type: "integer", Desc: "Private memory for the first running replica; null outside native Linux"},
		{Name: "swap_pss_bytes", Type: "integer", Desc: "Proportionally attributed swap for the first running replica; null outside native Linux"},
		{Name: "replicas", Type: "array", Desc: "Per-replica index, status, pid, cpu_percent, rss_bytes, pss_bytes, uss_bytes, swap_pss_bytes, sessions"},
	}},
	"apps deployments": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"},
		{Name: "version", Type: "string"},
		{Name: "release_number", Type: "integer", Desc: "Human-friendly v1/v2/… rank among succeeded deploys; null for failed/pending/blocked"},
		{Name: "status", Type: "string", Desc: "pending, succeeded, failed, or blocked"},
		{Name: "failure_reason", Type: "string", Desc: "Why a deployment failed or was blocked; empty for pending/succeeded"},
		{Name: "bundle_first_deployment_id", Type: "integer", Desc: "First successful deployment of this bundle in this app. Null when the bundle identity is unknown or the attempt did not succeed."},
		{Name: "created_at", Type: "string"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"apps rollback": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "rolled_back"},
		{Name: "slug", Type: "string"},
		{Name: "deployment_id", Type: "integer", Desc: "Target deployment ID when --to is specified"},
		{Name: "schedule_convergence", Type: "array", Desc: "Exact deploy-trigger obligations for the rollback target, including prestart run provenance"},
		{Name: "warning", Type: "string", Desc: "Present when rollback committed but schedule convergence requires asynchronous repair"},
	}},
	"apps restart": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "running or accepted for a queued rolling restart"},
		{Name: "activation_id", Type: "integer", Desc: "Durable rolling restart activation ID"},
		{Name: "drain_timeout_seconds", Type: "integer", Desc: "Maximum session drain per retiring worker/generation"},
		{Name: "slug", Type: "string"},
	}},
	"apps start": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "running"},
		{Name: "slug", Type: "string"},
		{Name: "note", Type: "string", Desc: "Present on already-running no-op; value is already running"},
	}},
	"apps stop": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "stopped"},
		{Name: "slug", Type: "string"},
	}},
	"apps sleep": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "hibernated"},
		{Name: "slug", Type: "string"},
	}},
	"apps delete": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "deleted | absent"},
		{Name: "slug", Type: "string"},
		{Name: "app_id", Type: "integer", Desc: "The deleted app's ID, when cleanup is deferred. Retry with --if-app-id set to it, so the retry cannot delete a different app that has taken the slug since some retry finished the deletion."},
		{Name: "cleanup", Type: "string", Desc: "deferred when the deletion could not be finished yet (its files, provider resources or row); deleting again with --if-app-id <app_id> or the server's next start retries it, and the slug stays reserved until a retry succeeds. unknown when the app was deleted but the response did not say how cleanup went: it could not be read, or the server predates cleanup reporting. Omitted when cleanup completed."},
	}},
	"apps set": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "updated"},
		{Name: "slug", Type: "string"},
	}, ArgEnums: map[string][]string{
		"--isolation": {"multiplex", "grouped", "per_session"},
	}, ArgTypes: map[string]string{
		"--render-seconds": "number",
	}},
	"apps transfer": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "transferred"},
		{Name: "slug", Type: "string"},
		{Name: "owner", Type: "string"},
	}},

	// ── apps access (container) ───────────────────────────────────────────────
	"apps access":       {Mutating: ro},
	"apps entitlements": {Mutating: ro},
	"apps entitlements define": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "slug", Type: "string"}, {Name: "entitlement", Type: "string"},
	}},
	"apps entitlements relinquish": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "slug", Type: "string"}, {Name: "fleet_id", Type: "string"},
	}},
	"apps entitlements delete": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "slug", Type: "string"}, {Name: "entitlement", Type: "string"},
	}},
	"apps entitlements grant":        {Mutating: mut, OutputFields: entitlementMutationFields},
	"apps entitlements revoke":       {Mutating: mut, OutputFields: entitlementMutationFields},
	"apps entitlements group-grant":  {Mutating: mut, OutputFields: entitlementMutationFields},
	"apps entitlements group-revoke": {Mutating: mut, OutputFields: entitlementMutationFields},
	"apps entitlements list": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "name", Type: "string"}, {Name: "description", Type: "string"}, {Name: "managed_by", Type: "string"},
	}, EnvelopeFields: entitlementListEnvelope},
	"apps entitlements grants": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "entitlement", Type: "string"}, {Name: "source", Type: "string"},
		{Name: "user_id", Type: "integer"}, {Name: "username", Type: "string"}, {Name: "group", Type: "string"}, {Name: "managed_by", Type: "string"},
	}, EnvelopeFields: entitlementListEnvelope},
	"apps entitlements effective": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "slug", Type: "string"}, {Name: "user_id", Type: "integer"},
		{Name: "entitlements", Type: "array", Items: &typeSpec{Type: "string"}}, {Name: "sources", Type: "array"},
	}},

	"apps access set": {
		Mutating: mut,
		ArgEnums: map[string][]string{
			"level": {"private", "shared", "public", "internal"},
		},
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string", Desc: "updated"},
			{Name: "slug", Type: "string"},
			{Name: "access", Type: "string"},
		},
		Notes: "shared admits every signed-in user; internal is an accepted alias that the CLI normalizes to shared before sending. private admits only the owner plus granted members/groups. public requires no sign-in.",
	},
	"apps access grant": {
		Mutating: mut,
		ArgEnums: map[string][]string{
			"--role": {"viewer", "manager"},
		},
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string", Desc: "granted"},
			{Name: "slug", Type: "string"},
			{Name: "username", Type: "string"},
			{Name: "role", Type: "string", Desc: "Present when --role was specified"},
		},
	},
	"apps access revoke": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "revoked"},
		{Name: "slug", Type: "string"},
		{Name: "username", Type: "string"},
	}},
	"apps access list": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "user_id", Type: "integer"},
		{Name: "username", Type: "string"},
		{Name: "role", Type: "string"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"apps access group-grant": {
		Mutating: mut,
		ArgEnums: map[string][]string{
			"--role": {"viewer", "manager"},
		},
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string", Desc: "granted"},
			{Name: "slug", Type: "string"},
			{Name: "group", Type: "string"},
			{Name: "role", Type: "string"},
		},
	},
	"apps access group-revoke": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "revoked"},
		{Name: "slug", Type: "string"},
		{Name: "group", Type: "string"},
	}},
	"apps access group-list": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "group", Type: "string"},
		{Name: "role", Type: "string"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},

	// ── top ──────────────────────────────────────────────────────────────────
	"top": {Mutating: ro,
		ArgEnums: map[string][]string{
			"--sort": topSortValues,
		},
		OutputFields: []fieldSpec{
			{Name: "slug", Type: "string"},
			{Name: "status", Type: "string", Desc: "App lifecycle state; deploying while a deploy is in flight"},
			{Name: "replicas_running", Type: "integer", Desc: "Replicas currently running"},
			{Name: "workers_running", Type: "integer", Desc: "Elastic workers currently running"},
			{Name: "replicas_desired", Type: "integer", Desc: "Replicas configured"},
			{Name: "replicas_total", Type: "integer", Desc: "Replicas configured"},
			{Name: "metrics_unavailable", Type: "boolean", Desc: "True when the row came from the app-list fallback after metrics failed"},
			{Name: "cpu_percent", Type: "number", Desc: "CPU summed across running replicas, 100 = one full core; null when none could be measured"},
			{Name: "cpu_percent_partial", Type: "boolean", Desc: "True when a running replica has not reported yet, making cpu_percent a lower bound"},
			{Name: "rss_bytes", Type: "integer", Desc: "Resident memory summed across running replicas; null when none could be measured"},
			{Name: "rss_bytes_partial", Type: "boolean", Desc: "True when a running replica has not reported yet, making rss_bytes a lower bound"},
			{Name: "pss_bytes", Type: "integer", Desc: "PSS summed across running replicas; null when unavailable"},
			{Name: "pss_bytes_partial", Type: "boolean", Desc: "True when PSS is a lower bound"},
			{Name: "uss_bytes", Type: "integer", Desc: "Private memory summed across running replicas; null when unavailable"},
			{Name: "uss_bytes_partial", Type: "boolean", Desc: "True when private memory is a lower bound"},
			{Name: "swap_pss_bytes", Type: "integer", Desc: "Swap PSS summed across running replicas; null when unavailable"},
			{Name: "swap_pss_bytes_partial", Type: "boolean", Desc: "True when swap PSS is a lower bound"},
			{Name: "sessions", Type: "integer", Desc: "Sessions bound to this app's replicas; null when the runtime does not track them"},
			{Name: "sessions_ceiling", Type: "integer", Desc: "Sessions admitted before new ones are refused; 0 when uncapped"},
		},
		EnvelopeFields: []fieldSpec{
			{Name: "items", Type: "array"},
			{Name: "total", Type: "integer"},
			{Name: "limit", Type: "integer"},
			{Name: "offset", Type: "integer"},
			{Name: "host", Type: "string", Desc: "Server the sample was read from"},
			{Name: "captured_at", Type: "string", Desc: "RFC 3339 timestamp of the sample"},
			{Name: "totals", Type: "object", Desc: "Fleet sums for CPU, RSS, PSS, private memory, swap PSS, and sessions, with partial flags"},
		},
		Notes: "Opens an interactive monitor on a terminal: arrows or j/k move, Enter inspects replicas, / filters, Space pauses, Tab cycles sorting, ? shows help, and q exits. Any other output form prints one snapshot and exits, so it is safe in a script. --interval sets the refresh rate (minimum 1s) and applies only to the live form. --fields applies to JSON output; the live table has a fixed layout. A figure the server could not measure is null rather than 0.",
	},

	// ── tokens ───────────────────────────────────────────────────────────────
	"tokens": {Mutating: ro},

	"tokens create": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"},
		{Name: "name", Type: "string"},
		{Name: "token", Type: "string", Desc: "The token value (shown once)"},
		{Name: "created_at", Type: "string"},
		{Name: "expires_at", Type: "string", Desc: "null when the token never expires"},
	}},
	"tokens list": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"},
		{Name: "name", Type: "string"},
		{Name: "created_at", Type: "string"},
		{Name: "expires_at", Type: "string", Desc: "null when the token never expires"},
		{Name: "last_used_at", Type: "string", Desc: "null until the token first authenticates"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"tokens revoke": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "revoked"},
		{Name: "token_id", Type: "string"},
	}},

	// ── service accounts ─────────────────────────────────────────────────────
	"service-accounts": {Mutating: ro},
	"service-accounts list": {Mutating: ro, Cardinality: "unbounded", OutputFields: []fieldSpec{
		{Name: "key", Type: "string"}, {Name: "name", Type: "string"},
		{Name: "username", Type: "string"}, {Name: "managed_by", Type: "string"},
	}},
	"service-accounts credentials": {Mutating: ro},
	"service-accounts credentials list": {Mutating: ro, Cardinality: "unbounded", OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"}, {Name: "name", Type: "string"}, {Name: "role", Type: "string"},
		{Name: "apps", Type: "array"}, {Name: "unrestricted", Type: "boolean"},
		{Name: "expires_at", Type: "string"}, {Name: "last_used_at", Type: "string"},
	}},
	"service-accounts credentials create": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"}, {Name: "name", Type: "string"}, {Name: "token", Type: "string", Desc: "Shown once"},
		{Name: "role", Type: "string"}, {Name: "apps", Type: "array"}, {Name: "unrestricted", Type: "boolean"},
		{Name: "expires_at", Type: "string"},
	}},
	"service-accounts credentials revoke": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "service_account", Type: "string"}, {Name: "credential_id", Type: "string"},
	}},

	// ── workers ──────────────────────────────────────────────────────────────
	"workers":            {Mutating: ro},
	"workers join-token": {Mutating: ro},
	"workers join-token create": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "id", Type: "string"}, {Name: "token", Type: "string", Desc: "Shown once"},
		{Name: "tier", Type: "string"}, {Name: "name", Type: "string"},
		{Name: "created_by", Type: "integer"}, {Name: "created_at", Type: "string"},
		{Name: "expires_at", Type: "string"},
	}},
	"workers join-token list": {Mutating: ro, Cardinality: "unbounded", OutputFields: []fieldSpec{
		{Name: "id", Type: "string"}, {Name: "tier", Type: "string"}, {Name: "name", Type: "string"},
		{Name: "created_by", Type: "integer"}, {Name: "created_at", Type: "string"},
		{Name: "expires_at", Type: "string"},
		{Name: "used_at", Type: "string", Desc: "null until a worker joins with the token"},
		{Name: "node_id", Type: "string", Desc: "Worker that joined with the token; absent while it is unused"},
	}},
	"workers join-token revoke": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "revoked"}, {Name: "join_token_id", Type: "string"},
	}},

	// ── env ───────────────────────────────────────────────────────────────────
	"env": {Mutating: ro},

	"env set": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "set | unchanged"},
		{Name: "slug", Type: "string"},
		{Name: "key", Type: "string"},
		{Name: "restart_required", Type: "boolean", Desc: "the running app must be restarted to pick up this value; present and stable across both status values"},
	}},
	"env ls": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "key", Type: "string"},
		{Name: "value", Type: "string"},
		{Name: "secret", Type: "boolean"},
		{Name: "set", Type: "boolean"},
		{Name: "updated_at", Type: "integer"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"env rm": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "removed"},
		{Name: "slug", Type: "string"},
		{Name: "key", Type: "string"},
	}},
	"env apply": {Mutating: mut},

	// ── data ─────────────────────────────────────────────────────────────────
	"data": {Mutating: ro},

	"data push": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "uploaded, or planned with --dry-run"},
		{Name: "slug", Type: "string"},
		{Name: "path", Type: "string", Desc: "Effective destination inside the data dir"},
		{Name: "local", Type: "string", Desc: "Local source file"},
		{Name: "bytes", Type: "integer", Desc: "File size in bytes"},
		{Name: "restarted", Type: "boolean", Desc: "Whether --restart restarted the app; absent with --dry-run"},
		{Name: "restart_error", Type: "string", Desc: "Why the restart failed; the file is stored and the exit code is non-zero"},
		{Name: "dry_run", Type: "boolean", Desc: "Present and true when --dry-run skipped the upload"},
	}},
	// ro: a pull changes nothing on the server. It does write a local file, but
	// Mutating describes the effect on the server, and marking it mut would make
	// a caller that skips mutating commands skip a read.
	"data pull": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "downloaded"},
		{Name: "slug", Type: "string"},
		{Name: "path", Type: "string", Desc: "Source path inside the data dir"},
		{Name: "local", Type: "string", Desc: `Local destination, or "-" when the bytes went to stdout`},
		{Name: "bytes", Type: "integer", Desc: "Bytes received"},
		{Name: "sha256", Type: "string", Desc: "Digest of the received bytes, for verifying a restore"},
	}},
	"data ls": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "path", Type: "string"},
		{Name: "size", Type: "integer"},
		{Name: "modified_at", Type: "integer", Desc: "Unix timestamp"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
		{Name: "quota_mb", Type: "integer", Desc: "Storage quota in megabytes (0 = no quota)"},
		{Name: "used_bytes", Type: "integer", Desc: "Bytes charged against the quota: deployment bundles plus this data dir"},
		{Name: "data_bytes", Type: "integer", Desc: "Bytes held by the listed data files alone"},
	}},
	"data rm": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "removed"},
		{Name: "slug", Type: "string"},
		{Name: "path", Type: "string"},
	}},

	// ── cache ────────────────────────────────────────────────────────────────
	"cache": {Mutating: ro},

	"cache clear": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "cleared"},
		{Name: "slug", Type: "string"},
	}},

	// ── schedule ─────────────────────────────────────────────────────────────
	"schedule": {Mutating: ro},

	"schedule ls": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"},
		{Name: "name", Type: "string"},
		{Name: "cron_expr", Type: "string"},
		{Name: "command", Type: "array"},
		{Name: "enabled", Type: "boolean"},
		{Name: "timeout_seconds", Type: "integer"},
		{Name: "overlap_policy", Type: "string"},
		{Name: "missed_policy", Type: "string"},
		{Name: "deploy_trigger", Type: "string", Desc: "never | first_deploy | bundle_change"},
		{Name: "on_failure", Type: "string", Desc: "quarantine (a failed data-publishing run stops the app until a run succeeds) | keep_serving (the app keeps serving the earlier data)"},
		{Name: "effective_timezone", Type: "string"},
		{Name: "timezone_inherited", Type: "boolean"},
		{Name: "last_run_id", Type: "integer", Desc: "id of the most recent run; absent if never run; resolved atomically with last_run_status"},
		{Name: "last_run_at", Type: "string", Desc: "RFC3339; absent if never run"},
		{Name: "last_run_status", Type: "string", Desc: "status of the most recent run; absent if never run"},
		{Name: "last_success_at", Type: "string", Desc: "RFC3339; absent if never succeeded"},
		{Name: "last_success_age_s", Type: "integer", Desc: "seconds since last success; absent if never succeeded"},
		{Name: "stale", Type: "boolean|null", Desc: "cron-aware: next expected fire after the last success is overdue; null when freshness cannot be computed"},
		{Name: "refreshing", Type: "boolean", Desc: "a non-zombie run is currently active; independent of stale"},
		{Name: "active_run_id", Type: "integer", Desc: "id of the newest active run; absent when none is active, even when a newer terminal overlap row is the latest run"},
		{Name: "active_run_content_digest", Type: "string", Desc: "bundle executed by the active run"},
		{Name: "current_deployment_id", Type: "integer", Nullable: true, Desc: "current successful deployment ID"},
		{Name: "current_app_version", Type: "string", Desc: "current successful deployment version"},
		{Name: "current_content_digest", Type: "string", Desc: "current successful deployment bundle"},
		{Name: "producer_deployment_id", Type: "integer", Nullable: true, Desc: "deployment whose producer most recently published data"},
		{Name: "producer_app_version", Type: "string", Desc: "app version whose producer most recently published data"},
		{Name: "producer_content_digest", Type: "string", Desc: "bundle whose producer most recently published data"},
		{Name: "deploy_trigger_satisfied", Type: "boolean", Desc: "whether the deploy trigger policy is proven for the current bundle"},
		{Name: "producer_repair_required", Type: "boolean", Desc: "true when an uncertain physical write requires successful producer repair, including deploy_trigger=never writers"},
		{Name: "producer_repair_avoidable", Type: "boolean", Nullable: true, Desc: "true when on_failure=keep_serving would have kept the required repair from quarantining the app; null when a repair is required and its cause was never recorded"},
		{Name: "data_refresh", Type: "string", Desc: `"ok" when the latest finished data-publishing run succeeded, "failed" when it did not, empty when the schedule publishes no data or has no such run`},
		{Name: "producer_fingerprint", Type: "string", Desc: "fingerprint of the command that last published shared data"},
		{Name: "producer_published_at", Type: "string", Desc: "timestamp when the authoritative producer last published"},
		{Name: "convergence_obligation_id", Type: "integer", Desc: "durable current desired-state obligation"},
		{Name: "convergence_status", Type: "string", Desc: "pending | dispatching | running | satisfied | failed | superseded"},
		{Name: "convergence_run_id", Type: "integer", Desc: "run bound atomically to the current obligation"},
		{Name: "convergence_error", Type: "string", Desc: "last convergence admission or producer error"},
		{Name: "freshness_error", Type: "string", Desc: "present when stale is unknown because the cron or timezone cannot be evaluated"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"schedule runs": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"},
		{Name: "schedule_id", Type: "integer"},
		{Name: "status", Type: "string", Desc: "running | succeeded | failed | timed_out | cancelled | interrupted | skipped_overlap | superseded"},
		{Name: "trigger", Type: "string", Desc: "schedule (cron boundary) | missed (startup catch-up) | deploy (deploy policy) | manual | register (legacy v0.12 run_on_register history)"},
		{Name: "deployment_id", Type: "integer", Desc: "exact deployment executed by this run"},
		{Name: "app_version", Type: "string", Desc: "exact app version executed by this run"},
		{Name: "content_digest", Type: "string", Desc: "exact bundle digest executed by this run"},
		{Name: "exit_code", Type: "integer", Desc: "null while running or interrupted; the command's exit code once finished"},
		{Name: "on_failure", Type: "string", Desc: "policy this run was admitted with: quarantine | keep_serving; deploy runs are always quarantine"},
		{Name: "started_at", Type: "string"},
		{Name: "finished_at", Type: "string"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"schedule status": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "slug", Type: "string"},
		{Name: "schedule", Type: "string"},
		{Name: "enabled", Type: "boolean"},
		{Name: "last_run_id", Type: "integer", Desc: "id of the most recent run; null if never run; resolved atomically with last_run_status"},
		{Name: "last_run_at", Type: "string", Desc: "RFC3339; null if never run"},
		{Name: "last_run_status", Type: "string"},
		{Name: "last_success_at", Type: "string", Desc: "RFC3339; null if never succeeded"},
		{Name: "last_success_age_s", Type: "integer", Desc: "seconds since last success; null if never succeeded"},
		{Name: "stale", Type: "boolean|null", Desc: "cron-aware: next expected fire after the last success is overdue; null when freshness cannot be computed"},
		{Name: "refreshing", Type: "boolean", Desc: "a non-zombie run is currently active; independent of stale"},
		{Name: "active_run_id", Type: "integer", Desc: "id of the newest active run; absent when none is active, even when a newer terminal overlap row is the latest run"},
		{Name: "active_run_content_digest", Type: "string", Desc: "bundle executed by the active run"},
		{Name: "deploy_trigger", Type: "string", Desc: "never | first_deploy | bundle_change"},
		{Name: "deploy_trigger_satisfied", Type: "boolean", Desc: "whether the deploy trigger policy is proven for the current bundle"},
		{Name: "on_failure", Type: "string", Desc: "quarantine | keep_serving"},
		{Name: "producer_repair_required", Type: "boolean", Desc: "true when an uncertain physical write requires successful producer repair, including disabled writers"},
		{Name: "producer_repair_avoidable", Type: "boolean", Nullable: true, Desc: "true when on_failure=keep_serving would have kept the required repair from quarantining the app; null when a repair is required and its cause was never recorded"},
		{Name: "data_refresh", Type: "string", Desc: `"ok" when the latest finished data-publishing run succeeded, "failed" when it did not, empty when the schedule publishes no data or has no such run`},
		{Name: "current_deployment_id", Type: "integer", Nullable: true, Desc: "current successful deployment ID"},
		{Name: "current_app_version", Type: "string", Desc: "current successful deployment version"},
		{Name: "current_content_digest", Type: "string", Desc: "current successful deployment bundle"},
		{Name: "producer_deployment_id", Type: "integer", Nullable: true, Desc: "deployment whose producer most recently published data"},
		{Name: "producer_app_version", Type: "string", Desc: "app version whose producer most recently published data"},
		{Name: "producer_content_digest", Type: "string", Desc: "bundle whose producer most recently published data"},
		{Name: "producer_fingerprint", Type: "string", Desc: "fingerprint of the command that last published shared data"},
		{Name: "producer_published_at", Type: "string", Desc: "timestamp when the authoritative producer last published"},
		{Name: "convergence_obligation_id", Type: "integer", Desc: "durable current desired-state obligation"},
		{Name: "convergence_status", Type: "string", Desc: "pending | dispatching | running | satisfied | failed | superseded"},
		{Name: "convergence_run_id", Type: "integer", Desc: "run bound atomically to the current obligation"},
		{Name: "convergence_error", Type: "string", Desc: "last convergence admission or producer error"},
		{Name: "freshness_error", Type: "string", Desc: "present when stale is unknown because the cron or timezone cannot be evaluated"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"schedule add": {
		Mutating:            mut,
		ExitCodePassthrough: true,
		ArgEnums:            map[string][]string{"--on-failure": {"quarantine", "keep_serving"}},
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string", Desc: "created | unchanged"},
			{Name: "slug", Type: "string"},
			{Name: "name", Type: "string"},
			{Name: "id", Type: "integer"},
			{Name: "convergence_status", Type: "string", Desc: "pending | dispatching | running | satisfied | failed"},
			{Name: "convergence_obligation_id", Type: "integer", Desc: "Durable desired-state obligation"},
			{Name: "convergence_run_id", Type: "integer", Desc: "Run associated with convergence, which may already have completed"},
			{Name: "warning", Type: "string", Desc: "Present when schedule CRUD committed but scheduler/convergence repair remains asynchronous"},
		},
	},
	"schedule update": {Mutating: mut, ArgEnums: map[string][]string{"--on-failure": {"quarantine", "keep_serving"}}, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "updated"},
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "convergence_status", Type: "string", Desc: "pending | dispatching | running | satisfied | failed"},
		{Name: "convergence_obligation_id", Type: "integer", Desc: "Durable desired-state obligation"},
		{Name: "convergence_run_id", Type: "integer", Desc: "Run associated with convergence, which may already have completed"},
		{Name: "warning", Type: "string", Desc: "Present when schedule CRUD committed but scheduler/convergence repair remains asynchronous"},
	}},
	"schedule rm": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "removed"},
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
	}},
	"schedule enable": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "enabled"},
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "convergence_status", Type: "string", Desc: "pending | dispatching | running | satisfied | failed"},
		{Name: "convergence_obligation_id", Type: "integer", Desc: "Durable desired-state obligation"},
		{Name: "convergence_run_id", Type: "integer", Desc: "Run associated with convergence, which may already have completed"},
	}},
	"schedule disable": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "disabled"},
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
	}},
	"schedule cancel": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "cancelled"},
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "activation_id", Type: "integer"},
		{Name: "target_generation", Type: "integer"},
	}},
	"schedule run": {
		Mutating:            mut,
		ExitCodePassthrough: true,
		OutputFields: []fieldSpec{
			{Name: "status", Type: "string", Desc: "started"},
			{Name: "slug", Type: "string"},
			{Name: "name", Type: "string"},
		},
	},
	"schedule retry-convergence": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "pending | dispatching | running | satisfied"},
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "run_id", Type: "integer", Nullable: true, Desc: "run admitted for the retried obligation"},
		{Name: "warning", Type: "string", Nullable: true, Desc: "present when retry was durably accepted but immediate dispatch or readback needs asynchronous repair"},
	}},
	"schedule logs": {
		Mutating:            ro,
		Streaming:           true,
		ExitCodePassthrough: true,
	},

	// ── share ─────────────────────────────────────────────────────────────────
	"share": {Mutating: ro},

	"share ls": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "source_slug", Type: "string"},
		{Name: "source_id", Type: "integer"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"share consumers": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "consumer_slug", Type: "string"},
		{Name: "consumer_id", Type: "integer"},
		{Name: "created_at", Type: "string", Desc: "when the mount was made"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"share add": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "mounted"},
		{Name: "slug", Type: "string"},
		{Name: "source_slug", Type: "string"},
	}},
	"share rm":     {Mutating: mut, OutputFields: unmountFields},
	"share revoke": {Mutating: mut, OutputFields: unmountFields},

	// ── projects ──────────────────────────────────────────────────────────────
	"projects": {Mutating: ro},

	"projects list": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "slug", Type: "string"},
		{Name: "name", Type: "string"},
		{Name: "description", Type: "string"},
		{Name: "icon_emoji", Type: "string"},
		{Name: "app_count", Type: "integer", Desc: "apps in this project that you can see"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"projects set": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "created | updated"},
		{Name: "slug", Type: "string"},
	}},
	"projects rm": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "deleted"},
		{Name: "slug", Type: "string"},
	}},

	// ── users (admin) ─────────────────────────────────────────────────────────
	"users": {Mutating: ro},

	"users list": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "id", Type: "integer"},
		{Name: "username", Type: "string"},
		{Name: "role", Type: "string", Desc: "viewer | developer | operator | admin"},
		{Name: "created_at", Type: "string"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
	}},
	"users create": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "created"},
		{Name: "id", Type: "integer"},
		{Name: "username", Type: "string"},
		{Name: "role", Type: "string"},
	}, ArgEnums: map[string][]string{
		"--role": {"viewer", "developer", "operator", "admin"},
	}},
	"users set-role": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "role_updated"},
		{Name: "id", Type: "integer"},
		{Name: "username", Type: "string"},
		{Name: "role", Type: "string"},
	}, ArgEnums: map[string][]string{
		"--role": {"viewer", "developer", "operator", "admin"},
	}},
	"oidc-rebind-empty": {Mutating: mut, OutputFields: []fieldSpec{{Name: "status", Type: "string"}, {Name: "issuer", Type: "string"}, {Name: "client_id", Type: "string"}}},
	"users link-oidc": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string"}, {Name: "username", Type: "string"}, {Name: "user_id", Type: "integer"}, {Name: "linked", Type: "boolean"}, {Name: "dry_run", Type: "boolean"},
	}},
	"users reset-password": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "password_reset"},
		{Name: "id", Type: "integer"},
		{Name: "username", Type: "string"},
	}},
	"users revoke-sessions": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "revoked"},
		{Name: "username", Type: "string"},
	}},
	"users delete": {Mutating: mut, OutputFields: []fieldSpec{
		{Name: "status", Type: "string", Desc: "deleted"},
		{Name: "id", Type: "integer"},
		{Name: "username", Type: "string"},
	}},

	// ── fleet ─────────────────────────────────────────────────────────────────
	"fleet": {Mutating: ro},

	"fleet init": {Mutating: mut},
	"fleet apply": {Mutating: mut, Cardinality: "bounded", OutputFields: []fieldSpec{
		{Name: "entitlements", Type: "object", Desc: "per-app changes and unmanaged observations for the declared entitlement policy"},
		{Name: "action", Type: "string", Desc: "per-app convergence action, including update(entitlements) for policy-only changes"},
		{Name: "recovery_reason", Type: "string", Desc: "recover-failed when matching content requires corrective deployment to repair an unresolved deployment compatibility barrier"},
		{Name: "failure_kind", Type: "string", Desc: "stable failed-app classification: deploy kinds plus producer_in_progress, warm_wait_timeout, warm_state_unavailable, warm_deploy_run_failed, warm_bundle_not_ready, warm_restart_failed, schedule_stale, schedule_producer_mismatch, schedule_manifest_mismatch, and schedule_state_unavailable"},
		{Name: "attempt_details", Type: "array", Desc: "one entry per failed deploy attempt {attempt int, failure_kind string, error string}; present whenever any attempt failed, including a deploy that succeeded on retry"},
		{Name: "warm_gate", Type: "array", Desc: "deploy-trigger policies not proven for the current bundle"},
		{Name: "schedule_verification", Type: "array", Desc: "schedules rejected by --verify-schedules for enabled cron/convergence policy, unresolved producer-write uncertainty, or enabled schedules absent from a full app manifest (state: undeclared)"},
		{Name: "schedule_logs", Type: "array", Desc: "relevant failing schedule runs and best-effort log tails"},
		{Name: "warm_restarted", Type: "boolean", Desc: "True when --restart-after-warm cycled this app after bundle data convergence"},
		{Name: "reason", Type: "string", Desc: "human-readable explanation for a skipped or self-healed result"},
		{Name: "warnings", Type: "array", Desc: "operator advisories emitted while applying this resource"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "run_recording_error", Type: "string", Desc: "present when convergence finished but the immutable server-side run result could not be persisted; exit code is non-zero"},
	}, Notes: "Per-app results carry failure_kind and failed-attempt details. --wait-for-warm asks the server to reconcile each persisted deploy-trigger policy after every non-delete action, including unchanged apps, then waits for the exact obligation and fails closed when provenance is unavailable. --restart-after-warm cycles replicas only after this producer-level postcondition passes. --verify-schedules itself dispatches no run but is a postcondition of the mutating fleet apply command; use fleet verify for a wholly read-only audit. --verify-health extends serving-health checks to unchanged apps; intentionally stopped apps remain excluded. --concurrency bounds parallel deploys, and every changed app is health-waited within --health-timeout."},
	"fleet validate": {Mutating: ro},
	"fleet plan": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "entitlements", Type: "object", Desc: "per-app changes and unmanaged observations for the declared entitlement policy"},
		{Name: "action", Type: "string", Desc: "per-app convergence action, including update(entitlements) for policy-only changes"},
		{Name: "recovery_reason", Type: "string", Desc: "recover-failed when matching content requires corrective deployment to repair an unresolved deployment compatibility barrier"},
	}},
	"fleet dev": {Mutating: ro, Streaming: true,
		ArgTypes: map[string]string{"--file": "path", "--data-dir": "path", "--env-file": "path", "--state-dir": "path"},
		OutputFields: []fieldSpec{
			{Name: "slug", Type: "string"},
			{Name: "url", Type: "string"},
			{Name: "port", Type: "integer"},
			{Name: "status", Type: "string"},
		}},
	"fleet status": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "slug", Type: "string"},
		{Name: "managed_by", Type: "string"},
		{Name: "fleet_managed", Type: "boolean"},
		{Name: "content_digest", Type: "string"},
		{Name: "access", Type: "string"},
		{Name: "status", Type: "string"},
	}, EnvelopeFields: []fieldSpec{
		{Name: "items", Type: "array"},
		{Name: "schema_version", Type: "integer"},
		{Name: "total", Type: "integer"},
		{Name: "limit", Type: "integer"},
		{Name: "offset", Type: "integer"},
		{Name: "summary", Type: "object"},
	}},
	"fleet verify": {Mutating: ro, OutputFields: []fieldSpec{
		{Name: "ok", Type: "boolean"},
		{Name: "health", Type: "object"},
		{Name: "schedules", Type: "array"},
		{Name: "issues", Type: "array"},
	}, Notes: "Performs exactly two GETs: aggregate fleet health and schedule freshness/producer convergence. Never deploys, reconciles, runs a job, or mutates state."},

	// ── manifest ──────────────────────────────────────────────────────────────
	"manifest":          {Mutating: ro},
	"manifest validate": {Mutating: ro, Notes: "Validates shinyhub.toml [app] fields including memory_limit_mb (0 or 16-1048576 MiB) and cpu_quota_percent (0 or 1-6400; 100 = 1 core); out-of-range values are rejected with a clear message."},

	// ── schema ────────────────────────────────────────────────────────────────
	"schema":      {Mutating: ro},
	"healthcheck": {Mutating: ro},
}

var announcementOutputFields = []fieldSpec{
	{Name: "id", Type: "string"}, {Name: "title", Type: "string"}, {Name: "message", Type: "string"},
	{Name: "details_url", Type: "string"}, {Name: "severity", Type: "string"}, {Name: "publication", Type: "string"},
	{Name: "status", Type: "string"}, {Name: "dismissible", Type: "boolean"},
	{Name: "starts_at", Type: "string", Nullable: true}, {Name: "ends_at", Type: "string", Nullable: true},
	{Name: "published_at", Type: "string", Nullable: true}, {Name: "created_at", Type: "string"}, {Name: "updated_at", Type: "string"},
	{Name: "created_by", Type: "integer", Nullable: true}, {Name: "updated_by", Type: "integer", Nullable: true},
	{Name: "revision", Type: "integer"}, {Name: "display_revision", Type: "integer"},
}
