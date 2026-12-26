package cli

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/spf13/cobra"
)

func TestConfigPath_UsesShinyhubDir(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	got := configPath()
	want := filepath.Join("/home/user", ".config", "shinyhub", "config.json")
	if got != want {
		t.Fatalf("configPath() = %q, want %q", got, want)
	}
}

func TestLoadConfig_ErrorMentionsShinyhub(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHINYHUB_HOST", "")
	t.Setenv("SHINYHUB_TOKEN", "")
	t.Setenv("SHINYHUB_CREDENTIALS", "")
	t.Setenv("SHINYHUB_CONFIG", "")
	configPathOverride = ""

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected error when config missing")
	}
	// The recovery command lives in the hint, which the error renderer prints
	// alongside the message, so that is where the guarantee is asserted.
	var he hintedError
	if !errors.As(err, &he) || !strings.Contains(he.Hint(), "shinyhub connect") {
		t.Fatalf("error %q (hint %q) should point at `shinyhub connect`", err.Error(), hintOf(err))
	}
}

// hintOf renders an error's hint for failure messages, returning "" when the
// error carries none.
func hintOf(err error) string {
	var he hintedError
	if errors.As(err, &he) {
		return he.Hint()
	}
	return ""
}

func TestAddCommandsTo_RegistersAllSubcommands(t *testing.T) {
	parent := &cobra.Command{Use: "parent"}
	AddCommandsTo(parent)

	wantSubcommands := []string{"connect", "login", "logout", "plan", "deploy", "apps", "tokens", "env", "data", "schedule", "share", "fleet", "manifest", "schema"}
	have := make(map[string]bool)
	for _, sub := range parent.Commands() {
		have[sub.Name()] = true
	}
	for _, name := range wantSubcommands {
		if !have[name] {
			t.Errorf("AddCommandsTo did not register %q; registered = %v", name, parent.Commands())
		}
	}
}

func TestSetVersion_PropagatesToRootCmd(t *testing.T) {
	// SetVersion should update the internal version for commands that read it.
	previous := version
	t.Cleanup(func() { SetVersion(previous) })
	SetVersion("v9.9.9-test")
	if version != "v9.9.9-test" {
		t.Fatalf("SetVersion did not update version, got %q", version)
	}
}

func TestConfigPath_HonorsOverride(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("SHINYHUB_CONFIG", "")
	configPathOverride = "/tmp/custom.json"
	t.Cleanup(func() { configPathOverride = "" })

	if got, want := configPath(), "/tmp/custom.json"; got != want {
		t.Fatalf("configPath() = %q, want %q (override)", got, want)
	}
}

func TestConfigPath_HonorsEnvVar(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("SHINYHUB_CONFIG", "/etc/ci/shinyhub.json")
	configPathOverride = ""

	if got, want := configPath(), "/etc/ci/shinyhub.json"; got != want {
		t.Fatalf("configPath() = %q, want %q (env)", got, want)
	}
}

func TestConfigPath_FlagOverridesEnv(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("SHINYHUB_CONFIG", "/etc/ci/shinyhub.json")
	configPathOverride = "/explicit/flag.json"
	t.Cleanup(func() { configPathOverride = "" })

	if got, want := configPath(), "/explicit/flag.json"; got != want {
		t.Fatalf("flag must beat env: configPath() = %q, want %q", got, want)
	}
}

// LoadConfig must accept SHINYHUB_HOST + SHINYHUB_TOKEN with no on-disk
// config file at all — this is the CI / one-off scripting path.
func TestLoadConfig_FromEnvOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHINYHUB_HOST", "https://ci.example.com")
	t.Setenv("SHINYHUB_TOKEN", "shk_ci")
	t.Setenv("SHINYHUB_CONFIG", "")
	configPathOverride = ""

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig from env: %v", err)
	}
	if cfg.Host != "https://ci.example.com" || cfg.Token != "shk_ci" {
		t.Errorf("got %+v, want host/token from env", cfg)
	}
}

// SHINYHUB_HOST retargets the CLI, but it must not drag another server's token
// along with it. This previously asserted the opposite - that the saved token
// "falls through" to whatever host the env var names - which meant a typo, an
// inherited shell profile, or a stale export was enough to send a production
// credential to an unrelated address. The token now comes from the entry for
// the host actually being targeted, and a host with no saved credential is an
// error naming that host rather than a silent substitution.
func TestLoadConfig_EnvHostDoesNotBorrowAnotherHostsToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHINYHUB_HOST", "https://other.example.com")
	t.Setenv("SHINYHUB_TOKEN", "")
	t.Setenv("SHINYHUB_CREDENTIALS", "")
	t.Setenv("SHINYHUB_CONFIG", "")
	configPathOverride = ""

	if err := saveConfig(&cliConfig{Host: "https://saved.example.com", Token: "shk_saved"}); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cfg, err := loadConfig()
	if err == nil {
		t.Fatalf("expected an error targeting a host with no saved credential; got host=%q token=%q",
			cfg.Host, cfg.Token)
	}
	if !strings.Contains(err.Error(), "https://other.example.com") {
		t.Errorf("error should name the host that has no credential, got: %v", err)
	}
	if kind, code := classify(err); kind != KindAuth || code != 3 {
		t.Errorf("classify = (%q,%d), want (%q,3)", kind, code, KindAuth)
	}
	var he hintedError
	if !errors.As(err, &he) || !strings.Contains(he.Hint(), "shinyhub connect https://other.example.com") {
		t.Errorf("hint should name the login command for the targeted host, got: %v", err)
	}
}

// The legitimate half of the case above: SHINYHUB_HOST plus a saved credential
// for that exact host resolves normally, and other saved hosts are untouched.
func TestLoadConfig_EnvHostSelectsThatHostsOwnToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHINYHUB_HOST", "https://other.example.com")
	t.Setenv("SHINYHUB_TOKEN", "")
	t.Setenv("SHINYHUB_CREDENTIALS", "")
	t.Setenv("SHINYHUB_CONFIG", "")
	configPathOverride = ""

	if err := saveConfig(&cliConfig{Host: "https://saved.example.com", Token: "shk_saved"}); err != nil {
		t.Fatalf("save config: %v", err)
	}
	if err := saveConfig(&cliConfig{Host: "https://other.example.com", Token: "shk_other"}); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Host != "https://other.example.com" || cfg.Token != "shk_other" {
		t.Errorf("got %+v, want the env-named host with its own token", cfg)
	}

	// Saving the second host must not have discarded the first - the whole
	// reason the single-slot file was replaced.
	st, err := loadStore()
	if err != nil {
		t.Fatalf("loadStore: %v", err)
	}
	if got := st.Hosts["https://saved.example.com"].Token; got != "shk_saved" {
		t.Errorf("first host's token = %q, want it preserved as %q", got, "shk_saved")
	}
}

// authHeader must pick the scheme that matches the credential type.
//
// shk_-prefixed API keys and opaque pre-shared deploy tokens (the
// SHINYHUB_DEPLOY_TOKEN contract: any >=32-char secret — hex, UUID, base64 —
// with no required prefix) are validated server-side only under the Token
// scheme. A JWT minted by POST /api/auth/login (the username/password login
// flow) is validated only under Bearer. Sending an opaque deploy token as
// Bearer routes it into JWT validation and 401s — the bug this asserts is
// fixed end-to-end (the CLI half that issue #13 left undelivered).
func TestAuthHeader_SchemeMatchesCredentialType(t *testing.T) {
	cases := []struct {
		name  string
		token string
		want  string
	}{
		{"shk_ api key", "shk_abcdef1234567890", "Token shk_abcdef1234567890"},
		{
			"opaque deploy token (openssl rand -hex 32)",
			"3f8a1c9b7e2d4f6a8b0c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c9d0e1f2a",
			"Token 3f8a1c9b7e2d4f6a8b0c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c9d0e1f2a",
		},
		{
			"opaque deploy token (UUID)",
			"f47ac10b-58cc-4372-a567-0e02b2c3d479",
			"Token f47ac10b-58cc-4372-a567-0e02b2c3d479",
		},
		{
			"opaque deploy token (base64, contains dots only in payload-free secret)",
			"ZHVtbXktc2VjcmV0LXZhbHVlLXdpdGgtMzItcGx1cy1jaGFycw==",
			"Token ZHVtbXktc2VjcmV0LXZhbHVlLXdpdGgtMzItcGx1cy1jaGFycw==",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authHeader(tc.token); got != tc.want {
				t.Fatalf("authHeader(%q) = %q, want %q", tc.token, got, tc.want)
			}
		})
	}
}

// A real JWT produced by the exact server code path (auth.IssueJWT, the same
// call POST /api/auth/login makes) must be sent under the Bearer scheme so the
// username/password login flow keeps working. This pins the JWT branch to the
// production token shape rather than a hand-written look-alike.
func TestAuthHeader_RealLoginJWTUsesBearer(t *testing.T) {
	tok, err := auth.IssueJWT(42, "alice", "developer", "test-secret")
	if err != nil {
		t.Fatalf("IssueJWT: %v", err)
	}
	got := authHeader(tok)
	if !strings.HasPrefix(got, "Bearer ") {
		t.Fatalf("authHeader(real login JWT) = %q, want Bearer scheme", got)
	}
	if got != "Bearer "+tok {
		t.Fatalf("authHeader mangled the token: got %q, want %q", got, "Bearer "+tok)
	}
}

// End-to-end across the scheme boundary: a header built by the CLI's real
// authHeader for an opaque (non-shk_) SHINYHUB_DEPLOY_TOKEN must be accepted
// by the server's real auth entry point (auth.AuthenticateRequest, the exact
// function BearerMiddleware calls) when keyLookup is backed by a real
// auth.DeployToken. This is the assertion issue #13 should have carried but
// did not: it verified only the server's format relaxation, never that the
// CLI presents an opaque token under a scheme the server's keyLookup path
// can see. Without the structural-JWT fix the CLI sends Bearer, the server
// runs JWT validation instead of keyLookup, and this fails with 401.
func TestAuthHeader_OpaqueDeployTokenAcceptedByServerAuth(t *testing.T) {
	opaqueTokens := []string{
		"3f8a1c9b7e2d4f6a8b0c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c9d0e1f2a", // openssl rand -hex 32
		"f47ac10b-58cc-4372-a567-0e02b2c3d479",                             // uuidgen
		"shk_legacy_prefixed_deploy_token_value_kept_for_compat",           // pre-#13 / downstream workaround
	}
	for _, raw := range opaqueTokens {
		t.Run(raw, func(t *testing.T) {
			deployUser := &auth.ContextUser{ID: -1, Username: "__deploy__", Role: "developer"}
			dt := auth.NewDeployToken(raw, deployUser)
			keyLookup := func(hash string) (*auth.ContextUser, *auth.CredentialInfo, error) {
				if dt.Matches(hash) {
					return dt.User(), &auth.CredentialInfo{Type: "deploy_token"}, nil
				}
				return nil, nil, fmt.Errorf("api key not found")
			}

			req := httptest.NewRequest("GET", "/api/auth/me", nil)
			req.Header.Set("Authorization", authHeader(raw))

			user, _, err := auth.AuthenticateRequest(req, "server-secret", keyLookup, nil, nil)
			if err != nil {
				t.Fatalf("server rejected CLI-built header for opaque deploy token: %v", err)
			}
			if user == nil || user.Username != "__deploy__" {
				t.Fatalf("got user %+v, want synthetic __deploy__ user", user)
			}
		})
	}
}

// TestConfigPath_HonorsShinyhubCredentials verifies that SHINYHUB_CREDENTIALS
// takes precedence over SHINYHUB_CONFIG (the legacy alias).
func TestConfigPath_HonorsShinyhubCredentials(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("SHINYHUB_CREDENTIALS", "/etc/ci/credentials.json")
	t.Setenv("SHINYHUB_CONFIG", "/etc/ci/legacy.json")
	configPathOverride = ""

	if got, want := configPath(), "/etc/ci/credentials.json"; got != want {
		t.Fatalf("SHINYHUB_CREDENTIALS should take precedence: configPath() = %q, want %q", got, want)
	}
}

// TestConfigPath_CredentialsFallsBackToConfig verifies that SHINYHUB_CONFIG
// still works when SHINYHUB_CREDENTIALS is unset.
func TestConfigPath_CredentialsFallsBackToConfig(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("SHINYHUB_CREDENTIALS", "")
	t.Setenv("SHINYHUB_CONFIG", "/etc/ci/legacy.json")
	configPathOverride = ""

	if got, want := configPath(), "/etc/ci/legacy.json"; got != want {
		t.Fatalf("SHINYHUB_CONFIG fallback: configPath() = %q, want %q", got, want)
	}
}

// TestConfigPath_FlagOverridesCredentials verifies --config beats
// SHINYHUB_CREDENTIALS (and SHINYHUB_CONFIG).
func TestConfigPath_FlagOverridesCredentials(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("SHINYHUB_CREDENTIALS", "/etc/ci/credentials.json")
	t.Setenv("SHINYHUB_CONFIG", "/etc/ci/legacy.json")
	configPathOverride = "/explicit/flag.json"
	t.Cleanup(func() { configPathOverride = "" })

	if got, want := configPath(), "/explicit/flag.json"; got != want {
		t.Fatalf("flag must beat env vars: configPath() = %q, want %q", got, want)
	}
}

// AddCommandsTo must register the --config persistent flag so every subcommand
// inherits it. Without that, only `login` could be retargeted at a different
// credentials file.
func TestAddCommandsTo_RegistersConfigFlag(t *testing.T) {
	parent := &cobra.Command{Use: "parent"}
	AddCommandsTo(parent)
	f := parent.PersistentFlags().Lookup("config")
	if f == nil {
		t.Fatalf("AddCommandsTo did not register --config persistent flag")
	}
}

// TestAddCommandsTo_RegistersLogout makes sure the logout command is wired
// onto the root.
func TestAddCommandsTo_RegistersLogout(t *testing.T) {
	parent := &cobra.Command{Use: "parent"}
	AddCommandsTo(parent)
	for _, sub := range parent.Commands() {
		if sub.Name() == "logout" {
			return
		}
	}
	t.Fatalf("AddCommandsTo did not register `logout` subcommand")
}

// A mistyped subcommand inside ANY command group must fail the same way a
// mistyped subcommand at the root does: a non-zero exit classified as
// validation, not a silent success. Before enforceUnknownSubcommandErrors,
// cobra's own subcommand-arg check (legacyArgs) only fires for the root
// command (!cmd.HasParent()), so every group below it accepted a stray
// argument, printed its own help, and returned nil - exit 0 for what is a
// typo. This runs the check against a representative sample of every group
// registered in AddCommandsTo, including a group nested two levels deep
// (service-accounts credentials), so the fix is confirmed uniform rather than
// hand-applied per group.
func TestGroupCommands_RejectUnknownSubcommand(t *testing.T) {
	groups := [][]string{
		{"apps"},
		{"tokens"},
		{"env"},
		{"data"},
		{"schedule"},
		{"share"},
		{"fleet"},
		{"manifest"},
		{"projects"},
		{"users"},
		{"service-accounts"},
		{"service-accounts", "credentials"},
		{"workers"},
		{"workers", "join-token"},
	}
	for _, group := range groups {
		name := strings.Join(group, " ")
		t.Run(name, func(t *testing.T) {
			args := append(append([]string{}, group...), "frobnicate-not-a-real-subcommand")
			_, _, err := execCLISplit(t, args...)
			if err == nil {
				t.Fatalf("%q with an unknown subcommand should fail, got nil error", name)
			}
			if !strings.Contains(err.Error(), "unknown command") {
				t.Errorf("%q error = %q, want it to name the unknown command", name, err.Error())
			}
			if kind, code := classify(err); kind != KindValidation || code != 1 {
				t.Errorf("%q classify(err) = (%q,%d), want (%q,1)", name, kind, code, KindValidation)
			}
		})
	}
}

// The fix must not regress the legitimate case: a bare group command with no
// arguments still prints its help and exits 0 (nil error), exactly as before.
func TestGroupCommands_BareInvocationStillPrintsHelpAndSucceeds(t *testing.T) {
	stdout, _, err := execCLISplit(t, "apps")
	if err != nil {
		t.Fatalf("bare `apps` should succeed (print help), got error: %v", err)
	}
	if !strings.Contains(stdout, "Usage:") {
		t.Errorf("bare `apps` stdout = %q, want it to contain cobra's usage/help block", stdout)
	}
}

// The "Did you mean" suggestion cobra prints for a root-level typo must also
// appear for a group-level typo, since requireKnownSubcommand mirrors cobra's
// own SuggestionsFor mechanism rather than reimplementing it.
func TestGroupCommands_UnknownSubcommandSuggestsCloseMatch(t *testing.T) {
	_, _, err := execCLISplit(t, "apps", "lst")
	if err == nil {
		t.Fatal("`apps lst` should fail")
	}
	if !strings.Contains(err.Error(), "Did you mean this?") || !strings.Contains(err.Error(), "list") {
		t.Errorf("error = %q, want a suggestion naming `list`", err.Error())
	}
}

// The tree spells the same two operations both ways: `apps list` but `data ls`,
// `apps delete` but `data rm`. Whichever a user learns first, they carry to the
// next group and hit "unknown command" for an operation that plainly exists.
// Every list and remove command answers to both spellings.
func TestListAndRemoveCommandsAnswerToBothSpellings(t *testing.T) {
	for _, path := range [][]string{
		{"apps", "ls"}, {"apps", "rm"},
		{"apps", "members", "ls"},
		{"tokens", "ls"},
		{"data", "list"}, {"data", "delete"},
		{"env", "list"}, {"env", "delete"},
		{"projects", "ls"}, {"projects", "delete"},
		{"schedule", "list"}, {"schedule", "delete"},
		{"share", "list"}, {"share", "delete"},
		{"users", "ls"}, {"users", "rm"},
	} {
		name := strings.Join(path, " ")
		t.Run(name, func(t *testing.T) {
			root := &cobra.Command{Use: "shinyhub"}
			AddCommandsTo(root)
			cmd, _, err := root.Find(path)
			if err != nil {
				t.Fatalf("Find(%q): %v", name, err)
			}
			// Find falls back to the deepest command it did resolve, so a missing
			// alias returns the parent group with no error. Comparing the resolved
			// command's own name against the last path element is what separates
			// "the alias resolved" from "cobra gave up one level short".
			if cmd.Name() == path[len(path)-1] {
				t.Fatalf("%q resolved to the command literally named %q, so the alias was not exercised", name, cmd.Name())
			}
			if cmd.Name() == path[len(path)-2] {
				t.Fatalf("%q resolved to its parent group %q: the alias is missing", name, cmd.Name())
			}
		})
	}
}

func TestAddCommandsTo_RegistersCompletionInstaller(t *testing.T) {
	parent := &cobra.Command{Use: "parent"}
	AddCommandsTo(parent)
	completion, _, err := parent.Find([]string{"completion", "install"})
	if err != nil || completion == nil || completion.Name() != "install" {
		t.Fatalf("completion installer is not reachable: command=%v err=%v", completion, err)
	}
}
