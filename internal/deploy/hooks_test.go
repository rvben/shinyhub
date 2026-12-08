package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeManifest(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ManifestFilename), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadManifest_AbsentReturnsNil(t *testing.T) {
	m, err := LoadManifest(t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error for missing manifest: %v", err)
	}
	if m != nil {
		t.Errorf("expected nil manifest when file is absent, got %#v", m)
	}
}

func TestLoadManifestVersionSwitchPolicy(t *testing.T) {
	for _, policy := range []string{"manual", "when_hidden", "invalid"} {
		t.Run(policy, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "shinyhub.toml"), []byte("[app]\nversion_switch = \""+policy+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			m, err := LoadManifest(dir)
			if policy == "invalid" {
				if err == nil || !strings.Contains(err.Error(), "version_switch") {
					t.Fatalf("invalid policy accepted: %v", err)
				}
			} else if err != nil || m.App.VersionSwitch != policy {
				t.Fatalf("policy=%+v %v", m, err)
			}
		})
	}
}

func TestLoadManifest_ParsesPostDeployHook(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[hook]]
on = "post-deploy"
command = ["python", "-m", "scripts.migrate"]
timeout = "30s"

[[hook]]
on = "post-deploy"
command = ["echo", "done"]
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	hooks := m.PostDeploy()
	if len(hooks) != 2 {
		t.Fatalf("expected 2 post-deploy hooks, got %d", len(hooks))
	}
	if !reflect.DeepEqual(hooks[0].Command, []string{"python", "-m", "scripts.migrate"}) {
		t.Errorf("hooks[0].Command = %v", hooks[0].Command)
	}
	if hooks[0].Timeout != 30*time.Second {
		t.Errorf("hooks[0].Timeout = %s, want 30s", hooks[0].Timeout)
	}
}

func TestLoadManifest_RejectsUnknownTrigger(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[hook]]
on = "pre-deploy"
command = ["true"]
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "unknown trigger") {
		t.Errorf("expected unknown-trigger error, got %v", err)
	}
}

func TestLoadManifest_RejectsMissingCommand(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[hook]]
on = "post-deploy"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "missing `command`") {
		t.Errorf("expected missing-command error, got %v", err)
	}
}

func TestLoadManifest_RejectsMalformedTOML(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `[[hook] = "broken"`)
	if _, err := LoadManifest(dir); err == nil {
		t.Error("expected parse error for malformed TOML")
	}
}

func TestRunPostDeployHooks_StopsOnFailure(t *testing.T) {
	var ran []string
	origRunner := hookRunner
	t.Cleanup(func() { hookRunner = origRunner })
	hookRunner = func(ctx context.Context, dir string, argv []string, env []string, w io.Writer) error {
		ran = append(ran, argv[0])
		if argv[0] == "fail" {
			return errors.New("boom")
		}
		return nil
	}

	err := RunPostDeployHooks(context.Background(), "/tmp", []Hook{
		{On: HookPostDeploy, Command: []string{"ok"}},
		{On: HookPostDeploy, Command: []string{"fail"}},
		{On: HookPostDeploy, Command: []string{"never"}},
	}, nil, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "fail") {
		t.Errorf("expected error wrapping fail, got %v", err)
	}
	want := []string{"ok", "fail"}
	if !reflect.DeepEqual(ran, want) {
		t.Errorf("ran = %v, want %v (must stop after first failure)", ran, want)
	}
}

func TestRunPostDeployHooks_HonoursTimeout(t *testing.T) {
	origRunner := hookRunner
	t.Cleanup(func() { hookRunner = origRunner })
	hookRunner = func(ctx context.Context, dir string, argv []string, env []string, w io.Writer) error {
		// Simulate a hook that ignores cancellation up to its own internal deadline.
		<-ctx.Done()
		return ctx.Err()
	}

	start := time.Now()
	err := RunPostDeployHooks(context.Background(), "/tmp", []Hook{
		{On: HookPostDeploy, Command: []string{"sleep"}, Timeout: 50 * time.Millisecond},
	}, nil, io.Discard)
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected timeout error, got %v", err)
	}
	if elapsed >= time.Second {
		t.Errorf("timeout took %s, expected ~50ms — context cancel not propagated?", elapsed)
	}
}

func TestRunPostDeployHooks_EmptyIsNoop(t *testing.T) {
	if err := RunPostDeployHooks(context.Background(), "/tmp", nil, nil, io.Discard); err != nil {
		t.Errorf("empty hook list should be a no-op, got %v", err)
	}
}

func TestRunPostDeployHooks_LogsCommand(t *testing.T) {
	origRunner := hookRunner
	t.Cleanup(func() { hookRunner = origRunner })
	hookRunner = func(ctx context.Context, dir string, argv []string, env []string, w io.Writer) error {
		w.Write([]byte("hook stdout line\n"))
		return nil
	}

	var buf bytes.Buffer
	if err := RunPostDeployHooks(context.Background(), "/tmp", []Hook{
		{On: HookPostDeploy, Command: []string{"echo", "hi"}},
	}, nil, &buf); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	if !strings.Contains(got, "echo hi") {
		t.Errorf("expected log to announce command, got:\n%s", got)
	}
	if !strings.Contains(got, "hook stdout line") {
		t.Errorf("expected runner stdout to reach log, got:\n%s", got)
	}
	if !strings.Contains(got, "completed (exit_code 0, duration") {
		t.Errorf("expected log to record successful completion, got:\n%s", got)
	}
}

// TestRunHookExec_Roundtrip exercises the real os/exec path with /bin/echo
// to confirm cwd, stdout capture, and exit-code handling all wire up.
func TestRunHookExec_Roundtrip(t *testing.T) {
	if _, err := os.Stat("/bin/echo"); err != nil {
		t.Skip("/bin/echo not available")
	}
	var buf bytes.Buffer
	if err := runHookExec(context.Background(), t.TempDir(), []string{"/bin/echo", "hello-from-hook"}, nil, &buf); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if !strings.Contains(buf.String(), "hello-from-hook") {
		t.Errorf("stdout mismatch: %q", buf.String())
	}
}

// TestRunHookExec_DoesNotLeakServerSecrets is the P0 regression: post-deploy
// hooks are deployer-controlled code and must never see SHINYHUB_* server
// secrets, while still receiving the app's own env (extraEnv). It exercises
// the real os/exec path.
func TestRunHookExec_DoesNotLeakServerSecrets(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	t.Setenv("SHINYHUB_AUTH_SECRET", "TOP-SECRET-AUTH")
	t.Setenv("SHINYHUB_DEPLOY_TOKEN", "TOP-SECRET-DEPLOY")
	t.Setenv("SHINYHUB_GITHUB_CLIENT_SECRET", "TOP-SECRET-OAUTH")

	var buf bytes.Buffer
	extraEnv := []string{"APP_VAR=app-value", "SHINYHUB_APP_DATA=/data/demo"}
	if err := runHookExec(context.Background(), t.TempDir(),
		[]string{sh, "-c", "env"}, extraEnv, &buf); err != nil {
		t.Fatalf("exec: %v", err)
	}
	out := buf.String()

	for _, leaked := range []string{"TOP-SECRET-AUTH", "TOP-SECRET-DEPLOY", "TOP-SECRET-OAUTH"} {
		if strings.Contains(out, leaked) {
			t.Errorf("server secret leaked into hook env: %q present in:\n%s", leaked, out)
		}
	}
	if strings.Contains(out, "SHINYHUB_AUTH_SECRET=") {
		t.Errorf("SHINYHUB_AUTH_SECRET leaked into hook env:\n%s", out)
	}
	// The app's own env (incl. the platform SHINYHUB_APP_DATA passed via
	// extraEnv) must still reach the hook.
	if !strings.Contains(out, "APP_VAR=app-value") {
		t.Errorf("app env var missing from hook env:\n%s", out)
	}
	if !strings.Contains(out, "SHINYHUB_APP_DATA=/data/demo") {
		t.Errorf("platform SHINYHUB_APP_DATA (via extraEnv) missing from hook env:\n%s", out)
	}
}

func TestLoadManifest_ParsesAppSettings(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
hibernate_timeout_minutes = 0
replicas = 2
max_sessions_per_replica = 10
startup_timeout_seconds = 600
readiness_path = "/health/ready"
readiness_status = 204
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.App.HibernateTimeoutMinutes == nil || *m.App.HibernateTimeoutMinutes != 0 {
		t.Errorf("hibernate = %v, want 0", m.App.HibernateTimeoutMinutes)
	}
	if m.App.Replicas == nil || *m.App.Replicas != 2 {
		t.Errorf("replicas = %v, want 2", m.App.Replicas)
	}
	if m.App.MaxSessionsPerReplica == nil || *m.App.MaxSessionsPerReplica != 10 {
		t.Errorf("max_sessions_per_replica = %v, want 10", m.App.MaxSessionsPerReplica)
	}
	if m.App.StartupTimeoutSeconds == nil || *m.App.StartupTimeoutSeconds != 600 {
		t.Errorf("startup_timeout_seconds = %v, want 600", m.App.StartupTimeoutSeconds)
	}
	if m.App.ReadinessPath != "/health/ready" || m.App.ReadinessStatus == nil || *m.App.ReadinessStatus != 204 {
		t.Errorf("readiness = %q/%v, want /health/ready/204", m.App.ReadinessPath, m.App.ReadinessStatus)
	}
}

func TestLoadManifest_RejectsInvalidReadinessContract(t *testing.T) {
	for name, manifest := range map[string]string{
		"relative path": "[app]\nreadiness_path = \"health\"\n",
		"query":         "[app]\nreadiness_path = \"/health?full=1\"\n",
		"bad escape":    "[app]\nreadiness_path = \"/health/%zz\"\n",
		"zero status":   "[app]\nreadiness_status = 0\n",
		"low status":    "[app]\nreadiness_status = 99\n",
		"high status":   "[app]\nreadiness_status = 600\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeManifest(t, dir, manifest)
			if _, err := LoadManifest(dir); err == nil {
				t.Fatal("expected readiness validation error")
			}
		})
	}
}

func TestLoadManifest_RejectsOutOfRangeStartupTimeout(t *testing.T) {
	for _, v := range []int{0, -5, 3601} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\nstartup_timeout_seconds = "+strconv.Itoa(v)+"\n")
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "startup_timeout_seconds must be between 1 and 3600") {
			t.Errorf("startup_timeout_seconds = %d: expected range error, got %v", v, err)
		}
	}
}

func TestLoadManifest_ParsesBuildTimeout(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "[app]\nbuild_timeout_seconds = 300\n")
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.App.BuildTimeoutSeconds == nil || *m.App.BuildTimeoutSeconds != 300 {
		t.Errorf("build_timeout_seconds = %v, want 300", m.App.BuildTimeoutSeconds)
	}
}

func TestLoadManifest_RejectsOutOfRangeBuildTimeout(t *testing.T) {
	for _, v := range []int{0, 29, 7201} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\nbuild_timeout_seconds = "+strconv.Itoa(v)+"\n")
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "build_timeout_seconds must be between 30 and 7200") {
			t.Errorf("build_timeout_seconds = %d: expected range error, got %v", v, err)
		}
	}
}

func TestLoadManifest_AcceptsBuildTimeoutBoundaries(t *testing.T) {
	for _, v := range []int{30, 7200} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\nbuild_timeout_seconds = "+strconv.Itoa(v)+"\n")
		if _, err := LoadManifest(dir); err != nil {
			t.Errorf("build_timeout_seconds = %d: unexpected error: %v", v, err)
		}
	}
}

func TestBuildTimeoutSeconds_NotInIsZero(t *testing.T) {
	v := 300
	a := AppSettings{BuildTimeoutSeconds: &v}
	if !a.IsZero() {
		t.Fatal("BuildTimeoutSeconds must be excluded from IsZero (read at boot, not DB-reconciled)")
	}
}

func TestLoadManifest_ParsesResourceLimits(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
memory_limit_mb = 2048
cpu_quota_percent = 150
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.App.MemoryLimitMB == nil || *m.App.MemoryLimitMB != 2048 {
		t.Errorf("memory_limit_mb = %v, want 2048", m.App.MemoryLimitMB)
	}
	if m.App.CPUQuotaPercent == nil || *m.App.CPUQuotaPercent != 150 {
		t.Errorf("cpu_quota_percent = %v, want 150", m.App.CPUQuotaPercent)
	}
}

func TestLoadManifest_AcceptsResourceLimitBoundaries(t *testing.T) {
	// 0 = explicit unlimited; 16 / 1048576 are the memory floor/ceiling;
	// 1 / 6400 are the cpu floor/ceiling. All must validate.
	for _, tc := range []struct{ mem, cpu int }{
		{0, 0}, {16, 1}, {1048576, 6400},
	} {
		dir := t.TempDir()
		writeManifest(t, dir, fmt.Sprintf("[app]\nmemory_limit_mb = %d\ncpu_quota_percent = %d\n", tc.mem, tc.cpu))
		if _, err := LoadManifest(dir); err != nil {
			t.Errorf("mem=%d cpu=%d: unexpected error: %v", tc.mem, tc.cpu, err)
		}
	}
}

func TestLoadManifest_RejectsOutOfRangeMemoryLimit(t *testing.T) {
	// negative, and the unusable 1..15 MiB band (a likely typo), and above 1 TiB.
	for _, v := range []int{-1, 1, 15, 1048577} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\nmemory_limit_mb = "+strconv.Itoa(v)+"\n")
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "memory_limit_mb must be 0 or between 16 and 1048576") {
			t.Errorf("memory_limit_mb = %d: expected range error, got %v", v, err)
		}
	}
}

func TestLoadManifest_RejectsOutOfRangeCPUQuota(t *testing.T) {
	for _, v := range []int{-1, 6401} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\ncpu_quota_percent = "+strconv.Itoa(v)+"\n")
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "cpu_quota_percent must be 0 or between 1 and 6400") {
			t.Errorf("cpu_quota_percent = %d: expected range error, got %v", v, err)
		}
	}
}

func TestLoadManifest_HibernateMinusOneResetsToDefault(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
hibernate_timeout_minutes = -1
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !m.App.HibernateResetToDefault {
		t.Errorf("expected HibernateResetToDefault=true when -1 specified")
	}
	if m.App.HibernateTimeoutMinutes != nil {
		t.Errorf("HibernateTimeoutMinutes should be nil when reset sentinel is used")
	}
}

func TestLoadManifest_RejectsUnknownAppField(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
slug = "new-name"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("expected unknown-field error, got %v", err)
	}
}

func TestLoadManifest_ParsesAutoscale(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
autoscale = { enabled = true, min_replicas = 2, max_replicas = 8, target = 0.75 }
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.App.Autoscale == nil {
		t.Fatal("autoscale = nil, want the declared block")
	}
	if m.App.Autoscale.Enabled == nil || !*m.App.Autoscale.Enabled {
		t.Errorf("enabled = %v, want true", m.App.Autoscale.Enabled)
	}
	if m.App.Autoscale.MinReplicas != 2 {
		t.Errorf("min_replicas = %d, want 2", m.App.Autoscale.MinReplicas)
	}
	if m.App.Autoscale.MaxReplicas != 8 {
		t.Errorf("max_replicas = %d, want 8", m.App.Autoscale.MaxReplicas)
	}
	if m.App.Autoscale.Target != 0.75 {
		t.Errorf("target = %v, want 0.75", m.App.Autoscale.Target)
	}
}

func TestLoadManifest_AutoscaleAbsentIsNil(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "[app]\nreplicas = 2\n")
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.App.Autoscale != nil {
		t.Errorf("autoscale = %+v, want nil when the block is absent", m.App.Autoscale)
	}
}

// A declared autoscale block reconciles into the DB (like replicas), so it must
// make IsZero false — otherwise the deploy handler would skip applying it.
func TestAutoscale_CountsInIsZero(t *testing.T) {
	enabled := true
	a := AppSettings{Autoscale: &AutoscaleSettings{Enabled: &enabled, MinReplicas: 1, MaxReplicas: 2}}
	if a.IsZero() {
		t.Fatal("a declared autoscale block must make IsZero false")
	}
}

func TestLoadManifest_RejectsAutoscaleUnknownSubkey(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "[app]\nautoscale = { enabld = true }\n")
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("expected unknown-field error for a mistyped autoscale key, got %v", err)
	}
}

func TestLoadManifest_AcceptsAutoscaleBoundaries(t *testing.T) {
	for _, body := range []string{
		`autoscale = { enabled = true, min_replicas = 1, max_replicas = 1000, target = 1.0 }`,
		`autoscale = { enabled = true, min_replicas = 2, max_replicas = 8, target = 0.0 }`, // target 0 = inherit runtime default
		`autoscale = { enabled = false }`, // disabled: bounds default to 0
	} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\n"+body+"\n")
		if _, err := LoadManifest(dir); err != nil {
			t.Errorf("%s: unexpected error: %v", body, err)
		}
	}
}

func TestLoadManifest_RejectsAutoscaleOutOfRange(t *testing.T) {
	cases := []struct{ body, want string }{
		{`autoscale = { enabled = true, min_replicas = 1, max_replicas = 2, target = 1.5 }`, "autoscale.target must be in [0,1]"},
		{`autoscale = { enabled = true, min_replicas = 1, max_replicas = 2, target = -0.1 }`, "autoscale.target must be in [0,1]"},
		{`autoscale = { enabled = false, min_replicas = -1 }`, "autoscale.min_replicas must be between 0 and 1000"},
		{`autoscale = { enabled = false, min_replicas = 1001 }`, "autoscale.min_replicas must be between 0 and 1000"},
		{`autoscale = { enabled = false, max_replicas = 1001 }`, "autoscale.max_replicas must be between 0 and 1000"},
		{`autoscale = { enabled = true, min_replicas = 0, max_replicas = 2 }`, "autoscale.min_replicas must be >= 1 when enabled"},
		{`autoscale = { enabled = true, min_replicas = 5, max_replicas = 2 }`, "autoscale.max_replicas must be >= min_replicas"},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\n"+tc.body+"\n")
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.body, tc.want, err)
		}
	}
}

// A declared autoscale block must state `enabled` explicitly. Without it, an
// incomplete block like `{ target = 0.9 }` would otherwise be accepted and
// persisted as an incoherent all-zero policy, silently disabling autoscale.
func TestLoadManifest_RejectsAutoscaleWithoutEnabled(t *testing.T) {
	for _, body := range []string{
		`autoscale = { min_replicas = 2, max_replicas = 4 }`, // bounds but no enabled
		`autoscale = { target = 0.9 }`,                       // target but no enabled
		`autoscale = { }`,                                    // empty block
	} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\n"+body+"\n")
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "autoscale.enabled is required") {
			t.Errorf("%s: want 'autoscale.enabled is required' error, got %v", body, err)
		}
	}
}

// TOML's special float literals (nan, inf) must not slip past the target range
// check: NaN compares false to every bound, and a non-finite target would poison
// the autoscale math or fail Phase A after the old pool is already stopped.
func TestLoadManifest_RejectsAutoscaleNonFiniteTarget(t *testing.T) {
	for _, body := range []string{
		`autoscale = { enabled = true, min_replicas = 1, max_replicas = 2, target = nan }`,
		`autoscale = { enabled = true, min_replicas = 1, max_replicas = 2, target = inf }`,
		`autoscale = { enabled = true, min_replicas = 1, max_replicas = 2, target = -inf }`,
	} {
		dir := t.TempDir()
		writeManifest(t, dir, "[app]\n"+body+"\n")
		if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "autoscale.target") {
			t.Errorf("%s: want an autoscale.target rejection, got %v", body, err)
		}
	}
}

func TestLoadManifest_ParsesSchedules(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "daily-fetch"
cron = "0 6 * * *"
cmd = "uv run python fetch.py"
timeout_seconds = 600
overlap = "skip"
missed = "skip"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Schedules) != 1 {
		t.Fatalf("schedules = %d, want 1", len(m.Schedules))
	}
	s := m.Schedules[0]
	if s.Name != "daily-fetch" || s.Cron != "0 6 * * *" || s.Cmd != "uv run python fetch.py" {
		t.Errorf("schedule = %+v", s)
	}
	if len(s.Command) != 4 || s.Command[0] != "uv" {
		t.Errorf("Command = %v, want [uv run python fetch.py]", s.Command)
	}
}

func TestLoadManifest_RejectsBadCron(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "x"
cron = "not-a-cron"
cmd = "echo hi"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "cron_expr") {
		t.Errorf("expected cron parse error, got %v", err)
	}
}

func TestLoadManifest_RejectsBadName(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "spaces are bad"
cron = "0 * * * *"
cmd = "echo hi"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "name") {
		t.Errorf("expected name validation error, got %v", err)
	}
}

func TestLoadManifest_RejectsEmptyCmdJSON(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "x"
cron = "0 * * * *"
cmd_json = "[]"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "command") {
		t.Errorf("expected empty-command error, got %v", err)
	}
}

func TestLoadManifest_RejectsCmdAndCmdJSONBoth(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "x"
cron = "0 * * * *"
cmd = "echo a"
cmd_json = '["echo","b"]'
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Errorf("expected cmd/cmd_json mutex error, got %v", err)
	}
}

func TestLoadManifest_RejectsDuplicateScheduleNames(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "x"
cron = "0 6 * * *"
cmd = "echo a"

[[schedule]]
name = "x"
cron = "0 7 * * *"
cmd = "echo b"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "duplicate name") {
		t.Errorf("expected duplicate-name error, got %v", err)
	}
}

func TestLoadManifest_AppValidation_RejectsTooLowReplicas(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
replicas = 0
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "replicas") {
		t.Errorf("expected replicas validation error, got %v", err)
	}
}

func TestLoadManifest_ParsesSchedules_CmdJSON(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "daily-fetch"
cron = "0 6 * * *"
cmd_json = '["uv","run","python","fetch.py"]'
timeout_seconds = 600
overlap = "skip"
missed = "skip"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Schedules) != 1 {
		t.Fatalf("schedules = %d, want 1", len(m.Schedules))
	}
	want := []string{"uv", "run", "python", "fetch.py"}
	if !reflect.DeepEqual(m.Schedules[0].Command, want) {
		t.Errorf("Command = %v, want %v", m.Schedules[0].Command, want)
	}
}

func TestLoadManifest_DefaultsWrittenBack(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "hourly"
cron = "0 * * * *"
cmd = "echo hi"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Schedules) != 1 {
		t.Fatalf("schedules = %d, want 1", len(m.Schedules))
	}
	s := m.Schedules[0]
	if s.TimeoutSeconds == nil || *s.TimeoutSeconds != 3600 {
		t.Errorf("TimeoutSeconds = %v, want 3600", s.TimeoutSeconds)
	}
	if s.Overlap != "skip" {
		t.Errorf("Overlap = %q, want %q", s.Overlap, "skip")
	}
	if s.Missed != "skip" {
		t.Errorf("Missed = %q, want %q", s.Missed, "skip")
	}
}

func TestLoadManifest_ScheduleActivationContract(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "refresh"
cron = "*/15 * * * *"
cmd = "python fetch.py"
on_success = "roll"
min_roll_interval = "1h"
roll_fallback = "restart"
max_defer_age = "6h"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	s := m.Schedules[0]
	if s.OnSuccess != "roll" {
		t.Fatalf("OnSuccess = %q, want roll", s.OnSuccess)
	}
	if s.MinRollInterval != time.Hour {
		t.Fatalf("MinRollInterval = %s, want 1h", s.MinRollInterval)
	}
	if s.RollFallback != "restart" || s.MaxDeferAge != 6*time.Hour {
		t.Fatalf("fallback policy = %q/%s, want restart/6h", s.RollFallback, s.MaxDeferAge)
	}

	dir = t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "refresh"
cron = "*/15 * * * *"
cmd = "python fetch.py"
on_success = "signal"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "none|roll") {
		t.Fatalf("signal error = %v, want fail-closed v1 action error", err)
	}

	dir = t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "refresh"
cron = "*/15 * * * *"
cmd = "python fetch.py"
roll_fallback = "restart"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "requires on_success=roll") {
		t.Fatalf("fallback without roll error = %v", err)
	}
}

func TestLoadManifest_Schedule_ExplicitTimezone(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "daily-fetch"
cron = "0 6 * * *"
cmd = "python fetch.py"
timezone = "Europe/Amsterdam"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(m.Schedules) != 1 {
		t.Fatalf("schedules = %d, want 1", len(m.Schedules))
	}
	if m.Schedules[0].Timezone != "Europe/Amsterdam" {
		t.Errorf("Timezone = %q, want Europe/Amsterdam", m.Schedules[0].Timezone)
	}
}

func TestLoadManifest_Schedule_AbsentTimezoneIsEmpty(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "daily-fetch"
cron = "0 6 * * *"
cmd = "python fetch.py"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m.Schedules[0].Timezone != "" {
		t.Errorf("absent timezone should be empty string, got %q", m.Schedules[0].Timezone)
	}
}

func TestLoadManifest_Schedule_InvalidTimezoneRejected(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "daily-fetch"
cron = "0 6 * * *"
cmd = "python fetch.py"
timezone = "Mars/Olympus"
`)
	_, err := LoadManifest(dir)
	if err == nil {
		t.Fatal("expected error for invalid timezone, got nil")
	}
	if !strings.Contains(err.Error(), "shinyhub.toml [[schedule]] #1") {
		t.Errorf("error missing schedule prefix: %v", err)
	}
	if !strings.Contains(err.Error(), "timezone") {
		t.Errorf("error missing timezone context: %v", err)
	}
}

func TestLoadManifest_Schedule_CRON_TZ_PrefixRejected(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "daily-fetch"
cron = "CRON_TZ=UTC 0 6 * * *"
cmd = "python fetch.py"
`)
	_, err := LoadManifest(dir)
	if err == nil {
		t.Fatal("expected error for CRON_TZ= prefix in cron_expr, got nil")
	}
	if !strings.Contains(err.Error(), "cron_expr") {
		t.Errorf("error missing cron_expr context: %v", err)
	}
}

func TestLoadManifest_DeployTrigger(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "warm"
cron = "0 5 * * *"
cmd = "python fetch.py"
deploy_trigger = "bundle_change"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if len(m.Schedules) != 1 {
		t.Fatalf("want 1 schedule, got %d", len(m.Schedules))
	}
	if m.Schedules[0].DeployTrigger != "bundle_change" {
		t.Errorf("DeployTrigger = %q, want bundle_change", m.Schedules[0].DeployTrigger)
	}
}

func TestLoadManifest_DeployTriggerDefaultsNever(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "warm"
cron = "0 5 * * *"
cmd = "python fetch.py"
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.Schedules[0].DeployTrigger != "never" {
		t.Errorf("DeployTrigger = %q, want never", m.Schedules[0].DeployTrigger)
	}
}

func TestLoadManifest_DeployTriggerRejectsUnknownValue(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[[schedule]]
name = "warm"
cron = "0 5 * * *"
cmd = "python fetch.py"
deploy_trigger = "sometimes"
`)
	_, err := LoadManifest(dir)
	if err == nil || !strings.Contains(err.Error(), "deploy_trigger") {
		t.Fatalf("LoadManifest error = %v, want deploy_trigger validation error", err)
	}
}

func TestLoadManifest_AccessBlock(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[access]
viewer_groups = ["finance", "analysts"]
manager_groups = ["finance-leads"]
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if len(m.Access.ViewerGroups) != 2 || m.Access.ViewerGroups[0] != "finance" {
		t.Fatalf("viewer_groups = %v", m.Access.ViewerGroups)
	}
	if len(m.Access.ManagerGroups) != 1 || m.Access.ManagerGroups[0] != "finance-leads" {
		t.Fatalf("manager_groups = %v", m.Access.ManagerGroups)
	}
}

func TestLoadManifest_AccessBlock_RejectsEmptyGroup(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[access]
viewer_groups = ["finance", ""]
`)
	if _, err := LoadManifest(dir); err == nil {
		t.Fatal("expected error for an empty group name")
	}
}

func TestLoadManifest_UnknownKeyStillRejected(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[access]
bogus_key = ["x"]
`)
	if _, err := LoadManifest(dir); err == nil {
		t.Fatal("strict-mode parsing must reject an unknown key under [access]")
	}
}

func TestLoadManifest_TracingAutoTrue(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[tracing]
auto = true
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.Tracing.Auto == nil || !*m.Tracing.Auto {
		t.Errorf("Tracing.Auto = %v, want explicit true", m.Tracing.Auto)
	}
}

func TestLoadManifest_TracingAutoFalse(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[tracing]
auto = false
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.Tracing.Auto == nil || *m.Tracing.Auto {
		t.Errorf("Tracing.Auto = %v, want explicit false", m.Tracing.Auto)
	}
}

// Absent [tracing] means "inherit the fleet default": the pointer stays nil.
func TestLoadManifest_TracingAbsentIsNil(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
replicas = 2
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.Tracing.Auto != nil {
		t.Errorf("Tracing.Auto = %v, want nil (inherit)", *m.Tracing.Auto)
	}
}

// Strict mode must keep catching typos inside the new section.
func TestLoadManifest_TracingUnknownKeyRejected(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[tracing]
autoo = true
`)
	_, err := LoadManifest(dir)
	if err == nil {
		t.Fatal("expected unknown-field error for [tracing] autoo")
	}
	if !strings.Contains(err.Error(), "tracing.autoo") {
		t.Errorf("error should name the unknown key: %v", err)
	}
}

func TestLoadManifest_AppCommandAndIdentityHeaders(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
identity_headers = false
command = ["uv", "run", "streamlit", "run", "app.py", "--server.port", "{port}", "--server.address", "{host}"]
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.App.IdentityHeaders == nil {
		t.Fatal("IdentityHeaders = nil, want explicit false")
	}
	if *m.App.IdentityHeaders != false {
		t.Errorf("IdentityHeaders = %v, want false", *m.App.IdentityHeaders)
	}
	if len(m.App.Command) != 9 {
		t.Errorf("Command len = %d, want 9; Command = %v", len(m.App.Command), m.App.Command)
	}
}

func TestLoadManifestUsageIdentityMode(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "[app]\nusage_identity_mode = \"pseudonymous\"\n")
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.App.UsageIdentityMode == nil || *m.App.UsageIdentityMode != "pseudonymous" {
		t.Fatalf("usage_identity_mode = %v", m.App.UsageIdentityMode)
	}

	writeManifest(t, dir, "[app]\nusage_identity_mode = \"track-everything\"\n")
	if _, err := LoadManifest(dir); err == nil {
		t.Fatal("expected invalid usage_identity_mode to be rejected")
	}
}

func TestLoadManifest_CommandRejectsUnknownPlaceholder(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
command = ["serve", "--port", "{prot}"]
`)
	_, err := LoadManifest(dir)
	if err == nil || !strings.Contains(err.Error(), "{prot}") {
		t.Errorf("expected error mentioning {prot}, got %v", err)
	}
}

func TestLoadManifest_CommandRejectsEmptyForms(t *testing.T) {
	// empty array
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
command = []
`)
	if _, err := LoadManifest(dir); err == nil {
		t.Error("expected error for command = [], got nil")
	}

	// array with an empty element
	dir2 := t.TempDir()
	writeManifest(t, dir2, `
[app]
command = ["run", ""]
`)
	if _, err := LoadManifest(dir2); err == nil {
		t.Error("expected error for command containing empty element, got nil")
	}
}

func TestLoadManifest_CommandAllowsInertBraces(t *testing.T) {
	dir := t.TempDir()
	// ${VAR} - uppercase, {1..5} - digits, {Key: - no closing brace after word;
	// none match the \{[a-z_]+\} grammar, so all are inert and must parse fine.
	writeManifest(t, dir, `
[app]
command = ["sh-free", "${VAR}", "{1..5}", "{Key:"]
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("expected inert braces to parse fine, got: %v", err)
	}
	if len(m.App.Command) != 4 {
		t.Errorf("Command len = %d, want 4", len(m.App.Command))
	}
}

// TestLoadManifest_ParsesMinWarmReplicas confirms that min_warm_replicas = 2 in
// the [app] section is parsed into AppSettings.MinWarmReplicas.
func TestLoadManifest_ParsesMinWarmReplicas(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
min_warm_replicas = 2
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if m.App.MinWarmReplicas == nil || *m.App.MinWarmReplicas != 2 {
		t.Errorf("MinWarmReplicas = %v, want 2", m.App.MinWarmReplicas)
	}
}

// TestLoadManifest_MinWarmReplicasRejectsNegative rejects a negative value.
func TestLoadManifest_MinWarmReplicasRejectsNegative(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
min_warm_replicas = -1
`)
	_, err := LoadManifest(dir)
	if err == nil || !strings.Contains(err.Error(), "min_warm_replicas must be between 0 and 1000") {
		t.Errorf("expected bound error, got %v", err)
	}
}

// TestLoadManifest_MinWarmReplicasRejectsAboveMax rejects a value above 1000.
func TestLoadManifest_MinWarmReplicasRejectsAboveMax(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
min_warm_replicas = 1001
`)
	_, err := LoadManifest(dir)
	if err == nil || !strings.Contains(err.Error(), "min_warm_replicas must be between 0 and 1000") {
		t.Errorf("expected bound error, got %v", err)
	}
}

// TestAppSettings_IsZero_MinWarmReplicasAlone confirms that IsZero returns false
// when only MinWarmReplicas is set.
func TestAppSettings_IsZero_MinWarmReplicasAlone(t *testing.T) {
	n := 2
	a := AppSettings{MinWarmReplicas: &n}
	if a.IsZero() {
		t.Error("IsZero should be false when MinWarmReplicas is set")
	}
}

// TestAppSettings_IsZero_RenderSecondsAlone confirms that IsZero returns false
// when only RenderSeconds is set.
func TestAppSettings_IsZero_RenderSecondsAlone(t *testing.T) {
	rs := 1.3
	a := AppSettings{RenderSeconds: &rs}
	if a.IsZero() {
		t.Error("IsZero should be false when RenderSeconds is set")
	}
}

// TestLoadManifest_WorkerGroupedRequiresGroupedSize asserts that declaring
// [app.worker] with isolation="grouped" but no grouped_size is rejected at
// parse time (shape-only validation; no server config needed).
func TestLoadManifest_WorkerGroupedRequiresGroupedSize(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app.worker]
isolation = "grouped"
max_workers = 4
`)
	_, err := LoadManifest(dir)
	if err == nil || !strings.Contains(err.Error(), "grouped_size") {
		t.Errorf("expected grouped_size error, got %v", err)
	}
}

// TestLoadManifest_WorkerPerSessionValid asserts that a well-formed per_session
// [app.worker] block (with max_workers) is accepted at parse time.
func TestLoadManifest_WorkerPerSessionValid(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app.worker]
isolation = "per_session"
max_workers = 2
warm_spares = 1
`)
	m, err := LoadManifest(dir)
	if err != nil {
		t.Errorf("expected valid per_session worker block, got %v", err)
	}
	if m.App.Worker == nil || m.App.Worker.WarmSpares == nil || *m.App.Worker.WarmSpares != 1 {
		t.Fatalf("warm_spares not parsed: %+v", m.App.Worker)
	}
}

// TestAppSettings_IsZero_WorkerNonNil confirms that IsZero returns false when
// a non-nil Worker block is present.
func TestAppSettings_IsZero_WorkerNonNil(t *testing.T) {
	iso := "multiplex"
	a := AppSettings{Worker: &WorkerManifest{Isolation: &iso}}
	if a.IsZero() {
		t.Error("IsZero should be false when Worker is non-nil")
	}
}

// An invalid icon is rejected at manifest load, so `shiny manifest validate`
// catches it locally instead of deferring to the server.
func TestLoadManifestRejectsInvalidIcon(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, `
[app]
icon = "AB"
`)
	if _, err := LoadManifest(dir); err == nil || !strings.Contains(err.Error(), "icon") {
		t.Errorf("expected icon validation error, got %v", err)
	}
}

// A manifest declaring only an icon must not be zero, or the deploy response
// summary and the audit event are both skipped.
func TestAppSettingsIsZeroWithIcon(t *testing.T) {
	icon := "\U0001F4CA"
	if (AppSettings{Icon: &icon}).IsZero() {
		t.Error("AppSettings{Icon} reports zero; the apply would go unreported")
	}
	if !(AppSettings{}).IsZero() {
		t.Error("empty AppSettings must still report zero")
	}
}

// loadProjectManifest writes body as a bundle manifest into a fresh temp dir and
// loads it, which is the only supported parse path (LoadManifest reads a bundle
// directory). Mirrors the writeManifest + LoadManifest pair the rest of this
// file uses.
func loadProjectManifest(t *testing.T, body string) (*Manifest, error) {
	t.Helper()
	dir := t.TempDir()
	writeManifest(t, dir, body)
	return LoadManifest(dir)
}

func TestLoadManifest_ParsesAppProject(t *testing.T) {
	m, err := loadProjectManifest(t, "[app]\nproject = \"analytics\"\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if m.App.Project == nil || *m.App.Project != "analytics" {
		t.Fatalf("App.Project = %v, want analytics", m.App.Project)
	}

	// "" is a meaningful declared value: it clears the app's project.
	m, err = loadProjectManifest(t, "[app]\nproject = \"\"\n")
	if err != nil {
		t.Fatalf("load empty: %v", err)
	}
	if m.App.Project == nil || *m.App.Project != "" {
		t.Fatalf(`App.Project = %v, want declared ""`, m.App.Project)
	}

	// An illegal slug is a manifest error, not something the server has to
	// catch: it fails at deploy time with a local message.
	if _, err := loadProjectManifest(t, "[app]\nproject = \"Not A Slug\"\n"); err == nil {
		t.Error("an invalid project slug must fail manifest validation")
	}

	// Whitespace is trimmed, so a padded legal value is accepted normalized.
	m, err = loadProjectManifest(t, "[app]\nproject = \"  analytics  \"\n")
	if err != nil {
		t.Fatalf("load padded: %v", err)
	}
	if m.App.Project == nil || *m.App.Project != "analytics" {
		t.Errorf("App.Project = %v, want trimmed analytics", m.App.Project)
	}

	// A manifest declaring ONLY a project is not zero: it must still reconcile.
	if m.App.IsZero() {
		t.Error("AppSettings with a declared project must not report IsZero")
	}
}

func TestSparseManifestRestrictsDeclarations(t *testing.T) {
	for _, body := range []string{
		"[app]\nidentity_headers=true\n",
		"[app]\nusage_identity_mode='disabled'\n",
		"[access]\nviewer_groups=['team']\n",
		"[[hook]]\non='post-deploy'\ncommand=['true']\n",
		"[[schedule]]\nname='refresh'\ncron='0 5 * * *'\ncmd='true'\n",
	} {
		if _, err := ParseManifest([]byte("sparse=true\n" + body)); err == nil {
			t.Fatalf("sparse declaration silently accepted unsupported policy: %s", body)
		}
	}
	parsed, err := ParseManifest([]byte("sparse=true\n[app]\nreplicas=3\n[app.env]\nMODE='production'\n"))
	if err != nil || !parsed.App.InheritLivePolicy {
		t.Fatalf("sparse settings not accepted: %+v %v", parsed, err)
	}
}

func TestManifestMCPTools(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		valid       bool
	}{
		{"explicit", "[app]\nmcp=true\nmcp_tools=['latest_report','report_history']", true},
		{"legacy", "[app]\nmcp=true", true},
		{"described", "[app]\nmcp=true\nmcp_tools=['latest_report']\n[app.mcp_tool_descriptions]\nlatest_report='Latest latency'", true},
		{"registered snapshot", "[app]\nmcp=true\nmcp_tools=['history']\nmcp_snapshot_tool='history'", true},
		{"undeclared snapshot", "[app]\nmcp=true\nmcp_tools=['latest']\nmcp_snapshot_tool='history'", false},
		{"disabled snapshot", "[app]\nmcp_snapshot_tool='history'", false},
		{"undeclared description", "[app]\nmcp=true\n[app.mcp_tool_descriptions]\nlatest_report='Latest latency'", false},
		{"disabled", "[app]\nmcp_tools=['latest_report']", false},
		{"duplicate", "[app]\nmcp=true\nmcp_tools=['latest_report','latest_report']", false},
		{"invalid", "[app]\nmcp=true\nmcp_tools=['../report']", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseManifest([]byte(tc.input))
			if (err == nil) != tc.valid {
				t.Fatalf("manifest=%v error=%v", m, err)
			}
			if tc.name == "explicit" && (len(m.App.MCPTools) != 2 || m.App.MCPTools[0] != "latest_report") {
				t.Fatalf("tools: %v", m.App.MCPTools)
			}
		})
	}
}

// An omitted mcp key and mcp = false both leave App.MCP false; only the
// written false is a decision.
func TestManifestMCPOptOut(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		optOut      bool
		listed      bool
	}{
		{"omitted", "[app]\nreplicas=1", false, false},
		{"no app table", "", false, false},
		{"written false", "[app]\nmcp=false", true, false},
		{"written true", "[app]\nmcp=true", false, false},
		{"true with tools", "[app]\nmcp=true\nmcp_tools=['latest_report']", false, true},
		{"true with an empty list", "[app]\nmcp=true\nmcp_tools=[]", false, true},
		// The decoder accepts any casing of a key, so each must count.
		{"false in another casing", "[app]\nMCP=false", true, false},
		{"table in another casing", "[APP]\nMcp=false", true, false},
		{"list in another casing", "[app]\nmcp=true\nMCP_Tools=[]", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseManifest([]byte(tc.input))
			if err != nil {
				t.Fatal(err)
			}
			if m.App.MCPOptOut != tc.optOut {
				t.Fatalf("MCPOptOut = %v, want %v", m.App.MCPOptOut, tc.optOut)
			}
			if m.App.MCPToolsListed != tc.listed {
				t.Fatalf("MCPToolsListed = %v, want %v", m.App.MCPToolsListed, tc.listed)
			}
		})
	}
}

func TestManifestMCPToolsListedUnderAFoldedSpelling(t *testing.T) {
	m, err := ParseManifest([]byte("[app]\nmcp = true\n\"mcp_tool\u017f\" = []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.App.MCPToolsListed {
		t.Fatal("a key the decoder read as mcp_tools was not counted as written")
	}
}

func TestManifestMCPKeyWrittenTwiceIsRejected(t *testing.T) {
	for _, input := range []string{
		"[app]\nmcp = false\nMCP = true\n",
		"[app]\nmcp = true\nmcp_tools = []\nMCP_TOOLS = ['latest_report']\n",
		// U+017F folds to "s": the decoder reads it as mcp_tools.
		"[app]\nmcp = true\nmcp_tools = ['latest_report']\n\"mcp_tool\u017f\" = []\n",
	} {
		if _, err := ParseManifest([]byte(input)); err == nil || !strings.Contains(err.Error(), "written more than once") {
			t.Errorf("%q: error = %v, want the repeated key rejected", input, err)
		}
	}
}

func TestLoadManifest_ScheduleOnFailure(t *testing.T) {
	load := func(t *testing.T, body string) (*Manifest, error) {
		t.Helper()
		dir := t.TempDir()
		writeManifest(t, dir, body)
		return LoadManifest(dir)
	}
	const head = `
[[schedule]]
name = "refresh"
cron = "0 5 * * *"
cmd = "python fetch.py"
`
	m, err := load(t, head+`deploy_trigger = "bundle_change"`+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Schedules[0].OnFailure; got != "quarantine" {
		t.Errorf("undeclared on_failure = %q, want the quarantine default", got)
	}

	for _, publishes := range []string{`deploy_trigger = "bundle_change"`, `on_success = "roll"`} {
		m, err = load(t, head+publishes+"\n"+`on_failure = "keep_serving"`+"\n")
		if err != nil {
			t.Fatalf("%s: %v", publishes, err)
		}
		if got := m.Schedules[0].OnFailure; got != "keep_serving" {
			t.Errorf("%s: on_failure = %q, want keep_serving", publishes, got)
		}
	}

	if _, err := load(t, head+`on_failure = "keep_serving"`+"\n"); err == nil || !strings.Contains(err.Error(), "keep_serving requires") {
		t.Errorf("keep_serving on a schedule that publishes nothing: error = %v", err)
	}
	if _, err := load(t, head+`deploy_trigger = "bundle_change"`+"\n"+`on_failure = "ignore"`+"\n"); err == nil || !strings.Contains(err.Error(), "quarantine|keep_serving") {
		t.Errorf("unknown on_failure: error = %v", err)
	}
}
