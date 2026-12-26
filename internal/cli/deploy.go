package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/appstatus"
	"github.com/rvben/shinyhub/internal/bundle"
	"github.com/rvben/shinyhub/internal/db"
	deploypkg "github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/deployevent"
	"github.com/rvben/shinyhub/internal/entitlementpolicy"
	slugpkg "github.com/rvben/shinyhub/internal/slug"
	"github.com/spf13/cobra"
)

var slugInvalidRE = regexp.MustCompile(`[^a-z0-9]+`)

// sanitizeSlug lowercases the name, replaces runs of non-alphanumeric characters
// with a single dash, and produces a result that satisfies the canonical slug
// rule (see internal/slug). Truncation happens before the trailing-dash trim
// because cutting a 64th-position dash off mid-string would otherwise leave a
// slug ending in `-`, which slugpkg.Valid rejects.
func sanitizeSlug(name string) string {
	s := strings.ToLower(name)
	s = slugInvalidRE.ReplaceAllString(s, "-")
	if len(s) > slugpkg.MaxLen {
		s = s[:slugpkg.MaxLen]
	}
	s = strings.Trim(s, "-")
	return s
}

// deployFlags holds the parsed flags for a single `deploy` invocation. It is
// constructed fresh per command instance (no package-level state) so repeated
// or shuffled test runs cannot leak flag values between each other.
type deployFlags struct {
	draft              bool
	draftTTL           time.Duration
	slug               string
	wait               bool
	waitForWarm        bool
	restartAfterWarm   bool
	waitTimeout        int    // seconds
	git                string // git repo URL; if set, clone instead of using local dir
	branch             string // branch/tag to check out (default: default branch)
	subdir             string // subdirectory within the repo containing the app
	visibility         string // app access level: private, shared, public (empty = use server default)
	start              bool   // start the app even if it was stopped before this deploy
	open               bool   // start, wait for health, verify the route, and open it
	watch              bool   // continuously deploy local source changes
	watchDelay         time.Duration
	allowRepeatedHooks bool
	allowDowntime      bool          // explicitly permit the server's stop-first fallback
	create             bool          // create a persistent watch target; watch-only
	ephemeral          bool          // create an expiring private watch target; watch-only
	ttl                time.Duration // lifetime of an ephemeral watch target

	waitForServer time.Duration // poll /api/server-info until the server is ready before deploying

	// Internal watch-loop state. It lives on this per-command value so repeated
	// tests and command instances cannot leak a previous watch deployment.
	watchMode            bool
	watchLastDigest      string
	deployChannel        string
	developmentSessionID string
	developmentTarget    string
	developmentExpiresAt *time.Time
	format               outputFormat

	// Fleet-aware development composes manifest-relative shared inputs into
	// every candidate bundle without modifying the app source tree.
	bundleManifestRoot string
	bundleInputs       []bundle.FileInputSpec
	watchExternalFiles []string
}

// newDeployCmd builds a fresh deploy command each time it is called, with its
// flags bound to a per-instance deployFlags value.
func newDeployCmd() *cobra.Command {
	f := &deployFlags{}
	cmd := &cobra.Command{
		Use:   "deploy [dir]",
		Short: "Deploy an application or API to ShinyHub",
		// "push" and "publish" are the names someone coming from git or another
		// PaaS reaches for first. Neither is within cobra's default Levenshtein
		// distance of "deploy" and neither is a name prefix of it, so without an
		// explicit hint the root's unknown-command suggestion picks an unrelated
		// near-miss (e.g. "use") instead of the command that actually does this.
		SuggestFor: []string{"push", "publish"},
		Long: `Deploy a Shiny app bundle to ShinyHub.

Bundle: the given directory is zipped and uploaded. Pass '.' to deploy the
current directory, or a path like './app'. The bundle must contain an entry
point at its root: Python apps need app.py plus requirements.txt (or
pyproject.toml); R apps need app.R (plus renv.lock for pinned deps). An
[app] command in shinyhub.toml overrides this detection. Data and cache
directories are excluded automatically; add a .shinyhubignore (or .gitignore)
to exclude more. Validate the optional manifest first with
'shinyhub manifest validate'.

Server: connect once with 'shinyhub connect https://hub.example.com'. The saved
current server is used by default; the global --host flag targets a different
saved name or URL for one command. CI can set SHINYHUB_HOST and SHINYHUB_TOKEN.

Drafts: --draft retains the exact upload without changing production. The app
must already exist. Add --open to start a private preview. Use 'shinyhub drafts'
to list, preview, promote or delete drafts. Preview data and credentials are
independent; hooks, schedules and access-group declarations are not yet supported.

Availability: redeploys keep a supported live app serving while the candidate
starts. If the server cannot safely hand off and a session is connected, it
returns 409 and preserves the working version; with no session connected it
deploys stop-first, because nobody is interrupted. A refusal that is not about
sessions (capacity, shared data that is not known to be safe, a previous
version not confirmed stopped, a clustered server) is returned whether or not
the app is in use, and the 409 names it. Pass --allow-downtime only when an
intentional stop-first deployment is acceptable; active sessions will be
disconnected.

Manifest: if the bundle contains a shinyhub.toml at its root, ShinyHub applies
it on deploy - [app] scaling/hibernate overrides, [[hook]] post-deploy commands,
and [[schedule]] cron jobs. The manifest is optional. Set [app]
startup_timeout_seconds (1-3600, default 120) to lengthen the readiness deadline
for an app that warms up slowly at import; it travels with the bundle and also
applies on wake, scale, and rollback.

Stopped apps: an app that was stopped before the deploy stays stopped. The
bundle is still built, validated and recorded, so 'shinyhub apps start <slug>'
brings up the new version. Pass --start to deploy and start in one step. Pass
--open for the complete interactive flow: start, wait for health, verify the
user-facing route when it is public, and open it in your default browser.

Slug and URL: the app is served at <host>/app/<slug>/. The slug defaults to the
directory name (sanitized), or with --git to the repository name, also when
--subdir selects an app inside it; override it with --slug. Slug rule: lowercase
letters, digits, and single hyphens; it must not start or end with a hyphen.

Remote development: --watch performs an initial deployment, then deploys the
latest bundle after local save bursts. It requires an explicit --host (or
SHINYHUB_HOST), implies --start and --wait, coalesces changes while a deployment
is running, and skips unchanged bundle digests. A failed attempt is reported but
the watcher stays alive. By default the slug must already exist; --create makes
a new persistent app, while --ephemeral makes a private temporary app that is
deleted after --ttl (8h by default). Post-deploy hooks require
--allow-repeated-hooks because they run after every deployable change. Use
--output ndjson for a machine-readable stream; one-document JSON is not available
for a command that keeps running.

For an interactive local-or-remote development loop, prefer 'shinyhub dev'.
This flag remains available for scripts and lower-level deployment workflows.

Deploying behind an auth proxy: when ShinyHub sits behind an auth proxy
(Authelia, oauth2-proxy, Cloudflare Access, etc.) the CLI cannot complete the
browser redirect that the proxy requires, so interactive 'shinyhub login' does
not work from a CI runner. Instead, deploy directly to the app port using
SHINYHUB_HOST set to the internal address and SHINYHUB_TOKEN set to a
pre-shared deploy token (the SHINYHUB_DEPLOY_TOKEN value configured on the
server). See docs/reverse-proxy/deploying-behind-a-proxy.md for the full setup.

Progress: interactive deploys show each server-side phase and its elapsed time.
Use --output json for one final result document, or --output ndjson for a stable
event stream suitable for CI logs and automation. New CLIs automatically fall
back to the legacy response when deploying to an older server.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.draft && (f.watch || f.start || f.wait || f.waitForWarm || f.restartAfterWarm || f.allowDowntime || f.visibility != "") {
				return validationErr("--draft cannot be combined with watch, start, wait, warm, visibility or downtime flags", "use --draft --open for a private preview")
			}
			if cmd.Flags().Changed("draft-ttl") && !f.draft {
				return validationErr("--draft-ttl requires --draft", "add --draft")
			}
			if f.draft && (f.draftTTL < 15*time.Minute || f.draftTTL > 7*24*time.Hour) {
				return validationErr("draft TTL must be between 15m and 168h", "choose a bounded draft lifetime")
			}

			if !f.watch {
				if cmd.Flags().Changed("watch-delay") || cmd.Flags().Changed("allow-repeated-hooks") || f.create || f.ephemeral || cmd.Flags().Changed("ttl") {
					return validationErr("--watch-delay, --allow-repeated-hooks, --create, --ephemeral, and --ttl require --watch", "add --watch or remove the watch-only flag")
				}
				return runDeploy(cmd, args, f)
			}
			return runDeployWatch(cmd, args, f)
		},
	}
	cmd.Flags().BoolVar(&f.draft, "draft", false, "Retain a private draft without replacing production; --open also starts a preview")
	cmd.Flags().DurationVar(&f.draftTTL, "draft-ttl", 24*time.Hour, "Draft and preview lifetime (15m to 168h)")
	cmd.Flags().StringVar(&f.slug, "slug", "", "App slug; serves at /app/<slug>/ (lowercase letters, digits, single hyphens; no leading/trailing hyphen). Defaults to the directory name")
	cmd.Flags().BoolVar(&f.wait, "wait", false, "Wait until the app is healthy: running, or idle for an elastic (grouped/per_session) pool that boots workers on demand")
	cmd.Flags().IntVar(&f.waitTimeout, "wait-timeout", 300, "Seconds to wait for healthy status when --wait is set (first-run dependency installs can take minutes)")
	cmd.Flags().BoolVar(&f.waitForWarm, "wait-for-warm", false, "Require deploy-triggered schedules to converge for the deployed bundle (uses --wait-timeout)")
	cmd.Flags().BoolVar(&f.restartAfterWarm, "restart-after-warm", false, "Wait for bundle data convergence, then restart serving replicas")
	cmd.Flags().StringVar(&f.git, "git", "", "Git repository URL to clone and deploy")
	cmd.Flags().StringVar(&f.branch, "branch", "", "Branch or tag to deploy (default: repo default)")
	cmd.Flags().StringVar(&f.subdir, "subdir", "", "Subdirectory within repo containing the app")
	cmd.Flags().StringVar(&f.visibility, "visibility", "", "App visibility for new apps: private (members only), shared (every signed-in user; alias: internal), or public (anyone, no sign-in). Default: server config")
	cmd.Flags().DurationVar(&f.waitForServer, "wait-for-server", 0, "Poll /api/server-info until the server is ready (e.g. 2m) before deploying")
	cmd.Flags().BoolVar(&f.start, "start", false, "Start the app after deploying even if it was stopped; without this a stopped app stays stopped")
	cmd.Flags().BoolVar(&f.open, "open", false, "Start the app, wait until it is healthy, verify its public route, and open it in the default browser")
	cmd.Flags().BoolVar(&f.watch, "watch", false, "Continuously deploy local source changes to an explicit remote host; implies --start and --wait")
	cmd.Flags().DurationVar(&f.watchDelay, "watch-delay", 750*time.Millisecond, "Quiet period after the last filesystem change before a watched deploy")
	cmd.Flags().BoolVar(&f.allowRepeatedHooks, "allow-repeated-hooks", false, "Allow --watch to run manifest post-deploy hooks after every deployable change")
	cmd.Flags().BoolVar(&f.allowDowntime, "allow-downtime", false, "Permit an explicit stop-first deployment when safe version handoff is unavailable (disconnects active sessions)")
	cmd.Flags().BoolVar(&f.create, "create", false, "Create a new persistent app as the watch target; fail if its slug already exists")
	cmd.Flags().BoolVar(&f.ephemeral, "ephemeral", false, "Create a private temporary watch target that is deleted after --ttl")
	cmd.Flags().DurationVar(&f.ttl, "ttl", 8*time.Hour, "Lifetime of an --ephemeral watch target (15m to 7d)")
	return cmd
}

func runDeploy(cmd *cobra.Command, args []string, f *deployFlags) error {
	// Opening a stopped or still-starting app is a broken promise. Treat --open
	// as the complete success-to-use workflow, including the two prerequisites
	// a person would otherwise have to discover and spell out themselves.
	if f.open && !f.draft {
		f.start = true
		f.wait = true
	}
	if f.restartAfterWarm {
		f.waitForWarm = true
	}
	source, err := resolveDeploymentSource(args, f)
	if err != nil {
		return err
	}
	defer source.cleanup()
	abs, slug := source.Dir, source.Slug
	f.visibility = source.Visibility
	if f.git == "" && !f.watchMode {
		warnFleetCompositionOmission(cmd.ErrOrStderr(), abs, fleetOmissionDeploy, quietFlag)
	}

	cfg, err := loadDeployConfig(cmd)
	if err != nil {
		return err
	}

	// When the target host may still be coming up (e.g. a freshly recycled EC2
	// where a front proxy answers before shinyhub is installed), block until
	// /api/server-info reports a healthy shinyhub instead of failing with a
	// misleading auth error. Exit code 6 distinguishes "server not ready" from
	// a real transport/auth failure.
	if f.waitForServer > 0 {
		if _, werr := waitForServerReady(cfg, f.waitForServer, serverPollInterval, cmd.ErrOrStderr(), time.Now, time.Sleep); werr != nil {
			return &ExitCodeError{Code: 6, Err: werr}
		}
	}

	format := f.format
	if format == "" {
		format, err = resolveDeployFormat()
		if err != nil {
			return err
		}
	}
	errW := cmd.ErrOrStderr()
	stdOut := cmd.OutOrStdout()
	// Read enough policy to start a needed GET while the local ZIP is built.
	// Leave bundle validation/error reporting ahead of server validation.
	manifest, manifestErr := loadFleetSourceManifest(abs)
	needsEnvCaps := manifest != nil && (len(manifest.App.Env) > 0 || manifest.Sparse)
	needsProducerCaps := manifestUsesProducerInputs(manifest)
	isRApp := looksLikeRApp(abs)
	// An unchanged watch bundle returns before runtime warnings. Keep those
	// checks lazy so unchanged R apps do not generate speculative traffic.
	prefetchRuntime := isRApp && !f.watchMode
	var serverProbe *serverInfoProbe
	if needsEnvCaps || needsProducerCaps || prefetchRuntime {
		ctx, cancel := context.WithCancel(cmd.Context())
		serverProbe = prefetchServerInfo(ctx, cfg)
		defer func() {
			cancel()
			serverProbe.wait()
		}()
	}

	if !quietFlag && format != formatNDJSON {
		fmt.Fprintf(errW, "Bundling %s...\n", abs)
	}
	bundlePlan, _, err := prepareDeploymentForFlags(abs, f)
	if err != nil {
		if format == formatNDJSON {
			e := deployevent.Event{Type: deployevent.TypeError, Phase: "bundle", Message: err.Error(), FailureKind: "unknown"}
			if writeErr := writeDeployEvent(stdOut, e); writeErr != nil {
				return writeErr
			}
			// Re-classify rather than dropping a fresh untyped ExitCodeError over
			// err: classify() matches the outermost *ExitCodeError in the chain, so
			// wrapping a KindValidation error (e.g. launchContractError) in a new
			// wrapper with no Kind of its own silently reset it to kind=internal.
			kind, code := classify(err)
			return &ExitCodeError{Code: code, Kind: kind, Err: err, Reported: true}
		}
		return err
	}
	if manifestErr != nil {
		return manifestErr
	}
	if needsEnvCaps {
		info, err := serverProbe.wait()
		info, err = requireServerInfo(cfg, info, err)
		if err != nil {
			return fmt.Errorf("verify bundle env support: %w", err)
		}
		if !info.Capabilities.BundleEnv {
			return validationErr("server does not support versioned bundle env; no deployment was requested", "Upgrade to a server advertising bundle_env.")
		}
	}
	if needsProducerCaps {
		info, err := serverProbe.wait()
		info, err = requireServerInfo(cfg, info, err)
		if err != nil {
			return fmt.Errorf("verify producer input scope support: %w", err)
		}
		if !info.Capabilities.ScheduleInputs {
			return validationErr("server does not support schedule inputs; no deployment was requested", "Upgrade to a server advertising schedule_inputs.")
		}
	}
	bundleBuf := bundlePlan.Buffer
	bundleEvent := deployevent.Phase("bundle", deployevent.StatusCompleted, "Bundle ready")
	bundleEvent.FileCount = bundlePlan.FileCount
	bundleEvent.Bytes = int64(bundlePlan.CompressedBytes)
	bundleEvent.Digest = bundlePlan.Digest
	if format == formatNDJSON {
		if err := writeDeployEvent(stdOut, bundleEvent); err != nil {
			return err
		}
	} else if !quietFlag {
		fmt.Fprintf(errW, "  ✓ Bundle ready: %d files, %s upload, %s\n",
			bundlePlan.FileCount, humanBytes(int64(bundlePlan.CompressedBytes)), bundlePlan.Digest)
	}
	summary := summarizeDeploymentRejections(bundlePlan.ProtectedPaths)
	if summary != "" {
		fmt.Fprintln(errW, summary)
	}
	if linkNote := summarizeSkippedLinks(bundlePlan.SkippedLinks); linkNote != "" {
		fmt.Fprintln(errW, linkNote)
	}
	for _, w := range deploypkg.AppTypeWarnings(abs) {
		fmt.Fprintln(errW, "Warning: "+w)
	}
	if f.watchMode {
		if err := validateRepeatedWatchHooks(abs, f.allowRepeatedHooks); err != nil {
			return err
		}
		if bundlePlan.Digest == f.watchLastDigest {
			return errWatchBundleUnchanged
		}
	}

	// Best-effort pre-flight: an R bundle on a server with no R runtime will
	// fail server-side. Warn early so the developer knows it is a host setup
	// issue, not their bundle. Silent when the server is older or unreachable.
	if isRApp {
		var info serverInfo
		var probeErr error
		if prefetchRuntime {
			info, probeErr = serverProbe.wait()
		} else {
			info, probeErr = readServerInfo(cmd.Context(), cfg)
		}
		if available, known := info.runtimeAvailable("r"); probeErr == nil && known && !available {
			fmt.Fprintln(errW, "Warning: this looks like an R app, but the server reports no R runtime (Rscript). "+
				"The deploy will likely fail - ask your administrator to install R or use a container runtime.")
		}
	}

	if f.draft {
		return runCreateDraft(cmd, cfg, slug, bundlePlan, f, format)
	}

	if !f.watchMode {
		if err := ensureApp(cfg, slug, f.visibility); err != nil {
			return err
		}
	}

	// The deploy request is the longest blocking step (a first deploy installs
	// dependencies server-side), so on a terminal it animates with its elapsed
	// time rather than sitting on one static line for minutes.
	deployStarted := time.Now()
	var deploying *progress
	if format != formatNDJSON && !quietFlag {
		deploying = newProgress(errW, fmt.Sprintf("Uploading and deploying %s to %s...", slug, cfg.Host))
	}
	deployURL := cfg.Host + "/api/apps/" + slug + "/deploy"
	if f.start {
		deployURL += "?start=true"
	}
	req, err := newBundleUploadRequest(cmd.Context(), deployURL, bundleBuf.Bytes())
	if err != nil {
		if deploying != nil {
			deploying.stop()
		}
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))
	req.Header.Set("Accept", deployevent.MediaType)
	if f.allowDowntime {
		req.Header.Set("X-ShinyHub-Allow-Downtime", "1")
	}
	channel := f.deployChannel
	if channel == "" {
		channel = "cli"
	}
	req.Header.Set("X-Shinyhub-Deploy-Channel", channel)
	if f.developmentSessionID != "" {
		req.Header.Set("X-Shinyhub-Development-Session", f.developmentSessionID)
		req.Header.Set("X-Shinyhub-Development-Target", f.developmentTarget)
	}

	// Deploy can take several minutes on first run (uv downloads packages).
	// Use the untimed client to match the SSE logs command.
	if format == formatNDJSON {
		upload := deployevent.Phase("upload", deployevent.StatusStarted, "Uploading and validating bundle")
		upload.Bytes = req.ContentLength
		if err := writeDeployEvent(stdOut, upload); err != nil {
			return err
		}
	} else if deploying != nil {
		deploying.start()
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		if deploying != nil {
			deploying.stop()
		}
		if format == formatNDJSON {
			e := deployevent.Event{Type: deployevent.TypeError, Phase: "upload", Message: err.Error(), FailureKind: "transport_error"}
			if writeErr := writeDeployEvent(stdOut, e); writeErr != nil {
				return writeErr
			}
			return &ExitCodeError{Code: 3, Err: err, Reported: true}
		}
		// No prefix: the client's message already names the server that could
		// not be reached, and which request it was is not in doubt.
		return err
	}
	defer resp.Body.Close()
	streamed := isDeployEventResponse(resp)
	if format == formatNDJSON && resp.StatusCode < http.StatusBadRequest {
		upload := deployevent.Phase("upload", deployevent.StatusCompleted, "Bundle uploaded and validated")
		upload.Bytes = req.ContentLength
		if err := writeDeployEvent(stdOut, upload); err != nil {
			return err
		}
	} else if deploying != nil {
		if streamed {
			deploying.done(" done", "Bundle uploaded and validated")
		} else {
			deploying.stop()
		}
	}

	var out []byte
	if streamed {
		out, err = consumeDeployEvents(resp, format, stdOut, errW, quietFlag, slug)
		if err != nil {
			var status *httpStatusError
			if errors.As(err, &status) && status.Status >= 500 {
				printLogTail(cfg, slug, errW, resp.Header)
			}
			return err
		}
	} else {
		out, _ = io.ReadAll(resp.Body)
	}
	if resp.StatusCode >= 400 {
		// A startup/deploy failure (HTTP 5xx "deploy failed: ...") is diagnosed
		// fastest from the app's own logs - the health-check message even tells
		// the developer to "check the app logs". Surface the last lines inline so
		// they don't have to run a second `apps logs` command. Other failures
		// (auth, validation) carry no app logs, so gate on the deploy-failure body.
		if resp.StatusCode >= 500 && bytes.Contains(out, []byte("deploy failed")) {
			printLogTail(cfg, slug, cmd.ErrOrStderr(), resp.Header)
		}
		httpErr := httpError(cfg.Token, "deploy", resp, out)
		if format == formatNDJSON {
			e := deployevent.Event{Type: deployevent.TypeError, Phase: "upload", Message: httpErr.Error(), StatusCode: resp.StatusCode}
			if err := writeDeployEvent(stdOut, e); err != nil {
				return err
			}
			_, code := statusKind(resp.StatusCode)
			return &ExitCodeError{Code: code, Err: httpErr, Reported: true}
		}
		return httpErr
	}
	// A successful response means the server committed this exact bundle. Mark
	// it before optional warm-up, readiness, route, and browser follow-ups: those
	// can fail after the deployment is already live, and a metadata-only save
	// must not repeat the same remote mutation just because a follow-up failed.
	if f.watchMode {
		f.watchLastDigest = bundlePlan.Digest
	}
	if !streamed && format == formatNDJSON {
		if err := writeDeployEvent(stdOut, deployevent.Event{Type: deployevent.TypeResult, Result: json.RawMessage(out)}); err != nil {
			return err
		}
	}

	// Extract fields from the response for the result envelope and human summary.
	var appResp map[string]any
	deployCount := 0
	keptStopped := false
	keptHibernated := false
	deployStatus := ""
	if err := json.Unmarshal(out, &appResp); err == nil {
		if v, ok := appResp["deploy_count"].(float64); ok {
			deployCount = int(v)
		}
		keptStopped, _ = appResp["kept_stopped"].(bool)
		keptHibernated, _ = appResp["kept_hibernated"].(bool)
		deployStatus, _ = appResp["status"].(string)
	}
	if f.open && (keptStopped || keptHibernated || deployStatus == "stopped" || deployStatus == "hibernated") {
		state := "stopped"
		if keptHibernated || deployStatus == "hibernated" {
			state = "hibernated"
		}
		fmt.Fprintf(errW, "%s remained %s after deployment; starting it now...\n", slug, state)
		if _, err := startAppIfNotRunning(cfg, slug); err != nil {
			hint := fmt.Sprintf("the deployment succeeded; retry with `shinyhub apps start %s`, then `shinyhub apps open %s`", slug, slug)
			// The start's own hint says whether a retry can clear its
			// failure, so it leads.
			var startHint hintedError
			if errors.As(err, &startHint) && startHint.Hint() != "" {
				hint = fmt.Sprintf("%s. The deployment succeeded; once the start can succeed, run `shinyhub apps start %s`, then `shinyhub apps open %s`", startHint.Hint(), slug, slug)
			}
			return &hintedMsgError{
				msg:   fmt.Sprintf("%s deployed successfully, but could not be started for --open: %v", slug, err),
				hint:  hint,
				cause: err,
			}
		}
		keptStopped = false
		keptHibernated = false
	}

	// In JSON mode all prose goes to stderr; one result object on stdout.
	noteW := stdOut
	if format == formatJSON {
		noteW = errW
	} else if format == formatNDJSON {
		noteW = io.Discard
	}
	// How long the deploy took is the question every developer asks next, and on
	// a terminal it is the only place it is recorded. Piped output keeps the
	// exact sentence it has always had, so anything matching on it is unaffected.
	ps := stylerFor(noteW)
	took := ""
	if ps.tty {
		took = " in " + humanElapsed(time.Since(deployStarted))
	}
	deployment := ""
	if deployCount > 0 {
		deployment = fmt.Sprintf(" (deployment #%d)", deployCount)
	}
	target := remoteAppURL(cfg.Host, slug)
	fmt.Fprintf(noteW, "%sDeployed %s%s%s\nURL: %s\n",
		ps.okPrefix(), slug, deployment, took, target)
	if note := formatKeptStoppedNote(keptStopped, slug); note != "" {
		fmt.Fprintln(noteW, note)
	}
	if keptHibernated {
		fmt.Fprintln(noteW, "This app remains hibernated; it will wake on the next request.")
	}
	for _, line := range formatManifestSummary(appResp["manifest"]) {
		fmt.Fprintln(noteW, line)
	}
	if summary := formatHookExecutionSummary(appResp); summary != "" {
		fmt.Fprintln(noteW, summary)
	}
	// Surface visibility so the printed URL returning 401 for a brand-new private
	// app is not a confusing surprise. Prose target matches the URL above.
	switch access, _ := appResp["access"].(string); access {
	case "private":
		fmt.Fprintf(noteW, "Access: private (only people you grant can open it) - add someone: shinyhub apps access grant %s <username>\n", slug)
	case "shared", "public":
		fmt.Fprintf(noteW, "Access: %s\n", access)
	}
	if warn := formatHooksSkippedWarning(appResp["hooks_skipped"]); warn != "" && format != formatNDJSON {
		fmt.Fprintln(errW, warn)
	}
	if warning, _ := appResp["warning"].(string); warning != "" && format != formatNDJSON {
		fmt.Fprintln(errW, "warning: "+warning)
	}

	refs := deployRunRefsFromDeployResponse(out)
	warmRestarted := false
	for _, ref := range refs {
		fmt.Fprintf(errW, "%s: deploy-triggered run started (run #%d)\n", ref.Schedule, ref.RunID)
	}
	if f.waitForWarm {
		timeout := time.Duration(f.waitTimeout) * time.Second
		ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		var deployRunErr error
		deadline := time.Now().Add(timeout)
		for _, ref := range refs {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return fmt.Errorf("%s deploy-triggered run not confirmed within --wait-timeout %s: %w", ref.Schedule, timeout, errDeployRunTimeout)
			}
			poll := func() (string, error) {
				return pollScheduleRunStatusContext(ctx, cfg, slug, ref.ScheduleID, ref.RunID)
			}
			status, werr := waitForDeployRunLoop(poll, remaining, healthPollInterval, 15*time.Second, time.Now, time.Sleep, errW, ref.Schedule)
			switch {
			case werr != nil:
				// The run may still be active, so a non-following log stream is not a
				// reliable terminal cause and must not extend the wait indefinitely.
				fmt.Fprintf(errW, "-> shinyhub schedule logs %s %s --run %d\n", slug, ref.Schedule, ref.RunID)
				deployRunErr = errors.Join(deployRunErr,
					fmt.Errorf("%s deploy-triggered run not confirmed within --wait-timeout %s: %w", ref.Schedule, timeout, werr))
			case status == "skipped_overlap":
				fmt.Fprintf(errW, "%s: deploy run skipped (another run is active); verifying bundle convergence\n", ref.Schedule)
			case deployRunStatusOK(status):
				fmt.Fprintf(errW, "%s: deploy-triggered run %s\n", ref.Schedule, status)
			default:
				// Dump the failed run's own log so the operator sees why the warm-up
				// failed.
				_ = streamRunLogs(cfg, slug, ref.ScheduleID, ref.RunID, false, cmd)
				deployRunErr = errors.Join(deployRunErr, fmt.Errorf("%s deploy-triggered run %s", ref.Schedule, status))
			}
		}
		if deployRunErr != nil {
			return deployRunErr
		}
		gateRes, gateErr := verifyPostDeployWarmGate(cfg, slug, abs, time.Until(deadline), errW)
		if gateErr != nil {
			for _, log := range gateRes.scheduleLogs {
				for _, line := range log.Tail {
					fmt.Fprintln(errW, line)
				}
				fmt.Fprintf(errW, "-> shinyhub schedule logs %s %s --run %d\n", slug, log.Schedule, log.RunID)
			}
			return gateErr
		}
		if f.restartAfterWarm && (len(refs) > 0 || observedScheduleConvergenceWork(gateRes)) {
			restarted, err := restartAppAfterWarm(cfg, slug, errW)
			if err != nil {
				return err
			}
			warmRestarted = restarted
		}
	}

	// A deploy that deliberately left the app down will never report healthy, so
	// waiting could only end in a timeout that failed a deploy which in fact
	// succeeded. --start is how a caller asks for a running app to wait for.
	if f.wait && !keptStopped && !keptHibernated {
		if err := waitForHealthyWithContext(cmd.Context(), cfg, slug, time.Duration(f.waitTimeout)*time.Second, errW, resp.Header); err != nil {
			return err
		}
	}

	opened := false
	if f.open {
		// Only public routes can be checked anonymously. Private/shared app routes
		// authenticate through a browser cookie and deliberately do not consume
		// the CLI Authorization header, because embedded apps may use that header
		// for their own protocols.
		access, _ := appResp["access"].(string)
		if access == "public" {
			if err := verifyPublicAppRoute(target); err != nil {
				return &hintedMsgError{
					msg:   fmt.Sprintf("%s deployed and became healthy, but its public route check failed: %v", slug, err),
					hint:  fmt.Sprintf("the deployment succeeded; inspect `shinyhub apps logs %s --no-follow`, then retry `shinyhub apps open %s`", slug, slug),
					cause: err,
				}
			}
		}
		opened = openAppURL(target, false, errW)
		if opened {
			fmt.Fprintf(errW, "Opened in your browser: %s\n", target)
		}
	}

	if format == formatJSON {
		// Keep the receipt keys present and preserve null for unavailable metadata.
		result := map[string]any{
			"status":          "deployed",
			"slug":            slug,
			"deploy_count":    appResp["deploy_count"],
			"version":         appResp["current_version"],
			"kept_stopped":    keptStopped,
			"kept_hibernated": keptHibernated,
			"url":             target,
			"opened":          opened,
			"warm_restarted":  warmRestarted,
		}
		for _, key := range []string{"hooks_declared", "hooks_run", "hooks_skipped"} {
			if value, ok := appResp[key]; ok {
				result[key] = value
			}
		}
		if warning, _ := appResp["warning"].(string); warning != "" {
			result["warning"] = warning
		}
		// Server advisories about declared-but-inert manifest settings; a JSON
		// consumer must not have to parse the human summary to learn them.
		if warnings := manifestWarningTexts(appResp["manifest"]); len(warnings) > 0 {
			result["warnings"] = warnings
		}
		if err := json.NewEncoder(stdOut).Encode(result); err != nil {
			return err
		}
	}
	return nil
}

func prepareDeploymentForFlags(dir string, f *deployFlags) (*bundlePreview, *deploypkg.LaunchPlan, error) {
	spec, err := deploymentBundleSpec(dir, f)
	if err != nil {
		return nil, nil, fmt.Errorf("bundle inputs: %w", err)
	}
	bundlePlan, err := buildBundlePreviewFromSpec(spec)
	if err != nil {
		return nil, nil, fmt.Errorf("bundle: %w", err)
	}
	launch, err := deploypkg.ResolveLaunch(dir, deploypkg.LaunchOptions{
		Port: 4000, BindHost: "127.0.0.1", PrepHostDeps: true,
	})
	if err != nil {
		return nil, nil, launchContractError(err)
	}
	return bundlePlan, launch, nil
}

func deploymentBundleSpec(dir string, f *deployFlags) (bundleBuildSpec, error) {
	spec := bundleBuildSpec{Dir: dir}
	manifest, err := loadFleetSourceManifest(dir)
	if err != nil {
		return spec, err
	}
	if manifest != nil && manifest.Entitlements != nil {
		return spec, fmt.Errorf("manifest entitlements require fleet apply")
	}
	if f == nil || len(f.bundleInputs) == 0 {
		return spec, nil
	}
	resolved, err := bundle.ResolveFileInputs(f.bundleManifestRoot, dir, f.bundleInputs)
	if err != nil {
		return bundleBuildSpec{}, err
	}
	snapshots, err := bundle.SnapshotFileInputs(resolved)
	if err != nil {
		return bundleBuildSpec{}, err
	}
	spec.Inputs = snapshots
	return spec, nil
}

func loadDeployConfig(cmd *cobra.Command) (*cliConfig, error) {
	cfg, err := loadConfig()
	if err == nil {
		return cfg, nil
	}
	connected, connectErr := offerConnectForFirstDeploy(cmd)
	if connectErr != nil {
		return nil, connectErr
	}
	if !connected {
		return nil, err
	}
	return loadConfig()
}

// healthPollInterval is the delay between health polls. It is a package var so
// tests can shorten it; production keeps the 2-second cadence.
var healthPollInterval = 2 * time.Second

// waitForHealthy polls GET /api/apps/{slug} until status is "running" or
// the deadline expires. It writes progress dots to stdout and any failure
// log tail to os.Stderr.
func waitForHealthy(cfg *cliConfig, slug string, timeout time.Duration) error {
	return waitForHealthyWithOutput(cfg, slug, timeout, os.Stderr)
}

// waitForHealthyWithOutput is the testable core of waitForHealthy. It polls
// until the app is running, timed out, or enters a terminal failed state.
// On failure it fetches the last 20 log lines and writes them to errOut,
// followed by a hint pointing to the full logs command.
//
// A 4xx poll response (auth, gone, forbidden) is treated as fatal: continuing
// to poll would only delay the inevitable failure. 5xx and transport errors
// are treated as transient and keep the loop going.
func waitForHealthyWithOutput(cfg *cliConfig, slug string, timeout time.Duration, errOut io.Writer) error {
	return waitForHealthyWithContext(context.Background(), cfg, slug, timeout, errOut, nil)
}

func waitForHealthyWithContext(parent context.Context, cfg *cliConfig, slug string, timeout time.Duration, errOut io.Writer, deployHeader http.Header) error {
	startedAt := time.Now().UTC()
	deadline := startedAt.Add(timeout)
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	p := newProgress(errOut, fmt.Sprintf("Waiting for %s to be healthy", slug))
	var lastErr error
	var lastPollOK bool
	var lastStatus string
	var lastObservation appHealthObservation
	printFailureLog := func() {
		if deployHeader != nil {
			printLogTail(cfg, slug, errOut, deployHeader)
		} else {
			printLogTailForObservation(cfg, slug, errOut, lastObservation)
		}
	}
	unknownReported := false
	lastReason := ""
	for {
		ready, observation, err := pollAppHealthContext(ctx, cfg, slug)
		status := observation.App.Status
		if err == nil {
			lastObservation = observation
		}
		if err == nil && ready {
			p.done(" ready.", slug+" is healthy")
			return nil
		}
		// Cancellation of the caller is a request to stop, not a readiness
		// failure. Return it before retry handling so Ctrl-C remains immediate
		// even when the last poll failed because its request was cancelled.
		if parent.Err() != nil {
			p.stop()
			return parent.Err()
		}
		// A deadline-cancelled final poll is the wait budget expiring, not new
		// evidence that the server became unreachable. Preserve the most recent
		// successful observation so the timeout still says "starting"/"idle" (or
		// names an unknown status) instead of misclassifying cancellation as a
		// 30-second transport failure.
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && lastStatus != "" {
			break
		}
		lastPollOK = err == nil
		if err != nil {
			lastErr = err
			var he *deployHTTPError
			if errors.As(err, &he) && he.fatal() {
				p.stop()
				return fmt.Errorf("checking %s: %w", slug, err)
			}
		} else {
			lastStatus = status
			if hint := unknownStatusHint(status); hint != "" && !unknownReported {
				unknownReported = true
				p.note("Note: " + hint)
			}
		}
		if isTerminalStatus(status) {
			p.stop()
			printFailureLog()
			return fleetHealthFailure(slug, "deploy", startedAt, lastObservation)
		}
		reason := healthWaitReason(observation)
		if err != nil {
			reason = "Status check unavailable; retrying"
		}
		if p.s.redraw {
			p.label = fmt.Sprintf("Waiting for %s to be healthy", slug)
			if reason != "" {
				p.label = slug + ": " + reason
			}
		} else if reason != "" && reason != lastReason {
			p.note(slug + ": " + reason)
		}
		lastReason = reason

		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		delay := healthPollInterval
		if remaining < delay {
			delay = remaining
		}
		if !p.stepContext(ctx, delay) {
			p.stop()
			if parent.Err() != nil {
				return parent.Err()
			}
			break
		}
	}
	p.stop()
	printFailureLog()
	// If the most recent poll could not reach the app, surface that error: we
	// have no fresh evidence the app is merely still booting, and a persistent
	// transport/5xx failure is the actionable diagnostic. This also covers the
	// case where we never reached the app at all (lastStatus still empty).
	if !lastPollOK && lastErr != nil {
		return fmt.Errorf("timed out after %s waiting for %s to be healthy (last error: %v)", timeout, slug, lastErr)
	}
	// The app was reachable and still in a non-terminal state: the deploy was
	// committed and the app has not failed. Name the status the server last
	// reported so the operator can tell "still booting a first-run dependency
	// install" from "parked or stopped", and flag a status this CLI predates.
	if hint := unknownStatusHint(lastStatus); hint != "" {
		return fmt.Errorf("deploy committed, but %s never reported a status this CLI recognises within %s (timed out): %s. "+
			"Check the app with `shinyhub apps show %s`", slug, timeout, hint, slug)
	}
	if reason := healthWaitReason(lastObservation); reason != "" {
		return fmt.Errorf("deploy committed, but %s is still %s after %s (timed out): %s; run: shinyhub apps show %s", slug, waitingStatusWord(lastStatus), humanElapsed(timeout), reason, shellQuote(slug))
	}
	return fmt.Errorf("deploy committed, but %s is still %s after %s (timed out). "+
		"First-run dependency installs can take longer than this; the app has not failed. "+
		"Check progress with `shinyhub apps logs %s`, or re-run with a larger --wait-timeout",
		slug, waitingStatusWord(lastStatus), timeout, slug)
}

// isTerminalStatus reports whether an observed app status is non-recoverable
// for a health wait. It deliberately says nothing about when the failure
// happened; callers derive timing from timestamped replica diagnostics.
func isTerminalStatus(status string) bool {
	return appstatus.Class(status) == appstatus.KindFailed
}

// logTailLines is the default number of app-log lines surfaced on a deploy
// failure. Shared by the single-app deploy path and fleet apply so both
// entrypoints tail the same amount.
const logTailLines = 20

// fetchLogTail returns the last n non-empty lines of the app's process log via
// GET /api/apps/{slug}/logs?follow=false. It is best-effort: a non-nil error
// (request build, transport, or non-2xx) means the tail is unavailable, and the
// returned slice is nil. Callers that render to a human can surface the error;
// callers that attach the tail to a structured result ignore it.
func fetchLogTail(cfg *cliConfig, slug string, n int, source *appLogSource) ([]string, error) {
	endpoint := cfg.Host + "/api/apps/" + slug + "/logs?follow=false"
	if source != nil {
		endpoint += "&replica=" + strconv.Itoa(source.Replica) + "&run=" + url.QueryEscape(source.RunID)
	}
	req, err := http.NewRequest("GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusNotFound {
			var body struct {
				Error string `json:"error"`
			}
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			if json.Unmarshal(raw, &body) == nil && body.Error == noLogAvailable {
				return nil, errNoAppLog
			}
		}
		return nil, fmt.Errorf("%s", resp.Status)
	}
	return parsePlainLines(resp.Body, n), nil
}

// noLogAvailable is the logs endpoint's error when it found the app but had
// no log to serve for the replica. Its other 404s, such as an app the caller
// may not see, say nothing about the log.
const noLogAvailable = "no log available"

// errNoAppLog reports that the logs endpoint found the app but had no log to
// serve for replica 0, as after a first deploy that failed before the app ever
// ran. The endpoint answered, so this is not a failure to fetch the log. It
// says nothing about logs kept elsewhere, such as an external provider's.
var errNoAppLog = errors.New("no app log")

// printLogTailError writes why no log tail follows: a plain note when the
// server has no log, a warning when the log could not be fetched.
func printLogTailError(w io.Writer, slug string, err error) {
	if errors.Is(err, errNoAppLog) {
		fmt.Fprintf(w, "no log tail available for %s (replica 0)\n", slug)
		return
	}
	fmt.Fprintf(w, "warning: could not fetch logs: %s\n", err)
}

// A healthy predecessor can still be writing logs after a failed handoff.
// Only servers that omit the deployment header get the legacy app-wide tail.
func deploymentLogTail(cfg *cliConfig, slug string, header http.Header) ([]string, string, error) {
	ids := header.Values("X-ShinyHub-Deployment-ID")
	if len(ids) == 0 {
		lines, err := fetchLogTail(cfg, slug, logTailLines, nil)
		return lines, "unscoped app log, server did not identify this deployment", err
	}
	if len(ids) == 1 && ids[0] == "none" {
		return nil, "", nil
	}
	id, err := strconv.ParseInt(ids[0], 10, 64)
	if len(ids) != 1 || err != nil || id <= 0 || strconv.FormatInt(id, 10) != ids[0] {
		return nil, "", errors.New("invalid deployment ID in response")
	}
	sources, err := fetchLogSources(cfg, slug, &id)
	if err != nil {
		return nil, "", fmt.Errorf("list runs for deployment #%d: %w", id, err)
	}
	// Recheck the binding even when a server ignores the filter. Prefer a
	// crashed replica over a sibling that exited normally during cleanup.
	var source *appLogSource
	for i := range sources {
		s := &sources[i]
		if s.DeploymentID == nil || *s.DeploymentID != id || s.RunID == "" || s.RunID == "legacy" || s.Replica < 0 || (s.HasLog != nil && !*s.HasLog) {
			continue
		}
		if source == nil {
			source = s
		}
		if s.Status == "crashed" || s.OOMKilled || (s.ExitCode != nil && *s.ExitCode != 0) {
			source = s
			break
		}
	}
	if source == nil {
		return nil, "", fmt.Errorf("no matching run for deployment #%d", id)
	}
	label := fmt.Sprintf("deployment #%d, replica %d", id, source.Replica)
	lines, err := fetchLogTail(cfg, slug, logTailLines, source)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %v", label, err)
	}
	return lines, label, nil
}

func printLogTail(cfg *cliConfig, slug string, w io.Writer, header http.Header) {
	lines, label, err := deploymentLogTail(cfg, slug, header)
	if err != nil {
		printLogTailError(w, slug, err)
		return
	}
	writeLogTail(slug, w, lines, label)
}

// printLogTailForObservation labels output that predates the recorded failure.
// Without this distinction a healthy session from half an hour earlier reads
// like causal crash context merely because it happens to be the last output.
func printLogTailForObservation(cfg *cliConfig, slug string, w io.Writer, observation appHealthObservation) {
	lines, err := fetchLogTail(cfg, slug, logTailLines, nil)
	if err != nil {
		printLogTailError(w, slug, err)
		return
	}
	label := ""
	var failureAt *time.Time
	replica := 0
	for i := range observation.Replicas {
		rep := &observation.Replicas[i]
		if rep.Status != "crashed" {
			continue
		}
		replica = rep.Index
		if rep.LastExit != nil && rep.LastExit.ObservedAt != nil {
			failureAt = rep.LastExit.ObservedAt
		} else if !rep.UpdatedAt.IsZero() {
			failureAt = &rep.UpdatedAt
		}
		break
	}
	if failureAt != nil {
		if sources, sourceErr := fetchAppLogSources(cfg, slug); sourceErr == nil {
			for i := range sources {
				src := &sources[i]
				if src.Replica == replica && src.Current && src.LogUpdatedAt != nil && src.LogUpdatedAt.Before(*failureAt) {
					label = fmt.Sprintf("stale: newest app output is %s, before the exit observed at %s",
						src.LogUpdatedAt.UTC().Format(time.RFC3339), failureAt.UTC().Format(time.RFC3339))
					break
				}
			}
		}
	}
	writeLogTail(slug, w, lines, label)
}

func writeLogTail(slug string, w io.Writer, lines []string, label string) {
	if len(lines) == 0 && label == "" {
		return
	}
	// Build the whole block and write it once so a syncWriter (parallel fleet
	// apply, where log-tail lines are raw app output and not slug-prefixed) keeps
	// one app's tail intact instead of interleaving it line-by-line with another
	// failing app's tail.
	var b strings.Builder
	if label == "" {
		b.WriteString("--- last log lines ---\n")
	} else {
		fmt.Fprintf(&b, "--- last log lines (%s) ---\n", label)
	}
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "--- run `shinyhub apps logs %s --system` for lifecycle context ---\n", slug)
	_, _ = io.WriteString(w, b.String())
}

// parsePlainLines reads a plain-text response body (one log line per line,
// as returned by GET /api/apps/{slug}/logs?follow=false) and returns the last
// n non-empty lines. A read that breaks off keeps the lines that arrived.
func parsePlainLines(r io.Reader, n int) []string {
	var all []string
	_ = eachLine(r, func(line string) {
		if line != "" {
			all = append(all, line)
		}
	})
	if len(all) <= n {
		return all
	}
	return all[len(all)-n:]
}

// deployHTTPError carries the response status code and body so callers can
// distinguish fatal (4xx) from transient (5xx) HTTP failures while still
// surfacing the server's error envelope to the user.
type deployHTTPError struct {
	statusCode int
	body       string
}

func (e *deployHTTPError) Error() string {
	if e.body != "" {
		return fmt.Sprintf("HTTP %d: %s", e.statusCode, strings.TrimSpace(e.body))
	}
	return fmt.Sprintf("HTTP %d", e.statusCode)
}

// fatal returns true for 4xx codes - auth, not-found, forbidden - which won't
// resolve themselves on retry. 5xx is treated as transient.
func (e *deployHTTPError) fatal() bool {
	return e.statusCode >= 400 && e.statusCode < 500
}

// pollAppStatus issues a single GET /api/apps/{slug} and reports whether the
// app is running and the current status string. It exists as a separate
// function so each iteration's response body is closed before the next poll —
// `defer` inside the loop would keep bodies open for the lifetime of the
// command on long --wait-timeout values.
//
// A non-2xx response is returned as a *deployHTTPError so the caller can
// distinguish "permanent" failures (401/403/404) from transient ones (5xx).
func pollAppStatus(cfg *cliConfig, slug string) (bool, string, error) {
	return pollAppStatusContext(context.Background(), cfg, slug)
}

type appHealthObservation struct {
	App struct {
		Status           string     `json:"status"`
		LastDeployedAt   *time.Time `json:"last_deployed_at,omitempty"`
		ContentDigest    string     `json:"content_digest,omitempty"`
		LastReplicaError string     `json:"last_replica_error"`
	} `json:"app"`
	Replicas                 []replicaHealthObservation    `json:"replicas_status"`
	RedeployInFlight         bool                          `json:"redeploy_in_flight"`
	CompatibilityQuarantined bool                          `json:"compatibility_quarantined"`
	ProducerRepairRequired   bool                          `json:"producer_repair_required"`
	Schedules                []healthScheduleObservation   `json:"deploy_trigger_schedules"`
	Activations              []healthActivationObservation `json:"latest_schedule_activations"`
}

type replicaHealthObservation struct {
	Index     int                     `json:"index"`
	Status    string                  `json:"status"`
	UpdatedAt time.Time               `json:"updated_at"`
	Reason    string                  `json:"reason,omitempty"`
	LastExit  *replicaExitObservation `json:"last_exit,omitempty"`
}

type replicaExitObservation struct {
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	RunID      string     `json:"run_id,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Signal     string     `json:"exit_signal,omitempty"`
	Reason     string     `json:"exit_reason,omitempty"`
	OOMKilled  bool       `json:"oom_killed"`
	CrashCount int        `json:"crash_count"`
}

func pollAppStatusContext(ctx context.Context, cfg *cliConfig, slug string) (bool, string, error) {
	ready, observation, err := pollAppHealthContext(ctx, cfg, slug)
	return ready, observation.App.Status, err
}

func pollAppHealthContext(ctx context.Context, cfg *cliConfig, slug string) (bool, appHealthObservation, error) {
	var result appHealthObservation
	req, err := http.NewRequestWithContext(ctx, "GET", cfg.Host+"/api/apps/"+slug, nil)
	if err != nil {
		return false, result, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))
	resp, err := httpClient.Do(req)
	if err != nil {
		return false, result, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, result, &deployHTTPError{statusCode: resp.StatusCode, body: string(body)}
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, result, err
	}
	status := result.App.Status
	// Ready means the app answers requests now. Elastic pools (grouped /
	// per_session) report idle until their first request boots a worker,
	// which is a serving state, not a gap; the shared predicate knows every
	// status the server emits, so a status added there is accepted here.
	return appstatus.Serving(status) && !result.RedeployInFlight, result, nil
}

// unknownStatusHint explains a status this CLI cannot classify. The server may
// consider the app healthy in a vocabulary this binary predates (an older CLI
// waited a full timeout on the then-new idle status), so a readiness wait says
// so out loud instead of stalling in silence. Returns "" for a known status.
func unknownStatusHint(status string) string {
	if status == "" || appstatus.Class(status) != appstatus.KindUnknown {
		return ""
	}
	return fmt.Sprintf("the server reports status %q, which this CLI (%s) does not recognise; "+
		"upgrade the shinyhub CLI to match the server", status, version)
}

// waitingStatusWord is the status shown while a wait is in progress: the last
// word the server reported, or "starting" before any poll has answered.
func waitingStatusWord(last string) string {
	if last == "" {
		return appstatus.Starting
	}
	return last
}

// resolveVisibilityFlag normalizes the accepted "internal" alias to the
// canonical "shared" and validates the result against the canonical set. An
// empty value passes through (the server applies its configured default).
func resolveVisibilityFlag(visibility string) (string, error) {
	visibility = normalizeAccessLevel(visibility)
	if visibility != "" && !db.IsValidAppVisibility(visibility) {
		return "", fmt.Errorf("invalid --visibility %q: must be one of %s (internal is accepted as an alias for shared)",
			visibility, strings.Join(db.ValidAppVisibilities, ", "))
	}
	return visibility, nil
}

// ensureApp checks whether the app exists and creates it if not. When visibility
// is non-empty (one of "private", "shared", "public") it is forwarded in the
// creation request body; an empty string lets the server apply its configured
// default.
//
// If the app already exists and visibility is non-empty, a warning is printed to
// stderr — the flag is ignored for existing apps and the user should use
// `shinyhub apps access set` instead.
func ensureApp(cfg *cliConfig, slug, visibility string) error {
	return ensureAppWithOutput(cfg, slug, visibility, os.Stderr)
}

// ensureAppWithOutput is the testable core of ensureApp. errOut receives any
// warnings emitted during the call. The interactive `shinyhub deploy` path has
// no fleet manifest, so it always passes "" for the new app's project.
func ensureAppWithOutput(cfg *cliConfig, slug, visibility string, errOut io.Writer) error {
	return ensureAppCore(cfg, slug, visibility, "", errOut, true)
}

// ensureAppCore is the shared implementation. warnExisting controls whether a
// non-empty visibility on an already-existing app produces the corrective
// warning. The interactive `deploy` path sets it; the fleet path clears it,
// because fleet reconciles visibility through its own config-drift mechanism
// and the deploy-layer warning would otherwise leak once per retry.
func ensureAppCore(cfg *cliConfig, slug, visibility, project string, errOut io.Writer, warnExisting bool, runIDs ...string) error {
	return ensureAppCoreWithAvailability(cfg, slug, visibility, project, nil, errOut, warnExisting, runIDs...)
}

func ensureAppCoreWithAvailability(cfg *cliConfig, slug, visibility, project string, availability *string, errOut io.Writer, warnExisting bool, runIDs ...string) error {
	checkReq, err := http.NewRequest("GET", cfg.Host+"/api/apps/"+slug, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	checkReq.Header.Set("Authorization", authHeader(cfg.Token))
	resp, err := httpClient.Do(checkReq)
	if err != nil {
		return err
	}
	checkBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		if visibility != "" && warnExisting {
			fmt.Fprintf(errOut, "warning: --visibility is ignored for existing apps; use `shinyhub apps access set %s %s` instead\n", slug, visibility)
		}
		return nil
	}
	// Only 404 proves the app is absent. Any other answer - a 5xx, a rejected
	// credential, a proxy fault - leaves existence unknown, and creating on an
	// unknown answer reports a conflict against an app that was there all
	// along, burying the fault that actually needs fixing.
	if resp.StatusCode != http.StatusNotFound {
		return httpError(cfg.Token, "check app "+slug, resp, checkBody)
	}

	_, err = createAppForDeploy(cfg, slug, visibility, project, availability, false, runIDs...)
	return err
}

func createAppForDeploy(cfg *cliConfig, slug, visibility, project string, availability *string, requireID bool, runIDs ...string) (*db.App, error) {
	createBody := map[string]string{"slug": slug, "name": slug}
	if availability != nil {
		createBody["availability"] = *availability
	}
	if visibility != "" {
		createBody["access"] = visibility
	}
	// Only on create, exactly like visibility: ensureAppCore returns early on
	// HTTP 200, so an existing app's project is never changed here. Reconciling
	// an existing app's project is applyConfigDrift's and convergeDeclaredConfig's
	// job.
	if project != "" {
		createBody["project_slug"] = project
	}
	bodyBytes, err := json.Marshal(createBody)
	if err != nil {
		return nil, fmt.Errorf("encode create body: %w", err)
	}
	createReq, err := http.NewRequest("POST", cfg.Host+"/api/apps",
		bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	createReq.Header.Set("Authorization", authHeader(cfg.Token))
	createReq.Header.Set("Content-Type", "application/json")
	if len(runIDs) > 0 && runIDs[0] != "" {
		decorateFleetRequest(createReq, runIDs[0])
	}
	cr, err := httpClient.Do(createReq)
	if err != nil {
		return nil, err
	}
	defer cr.Body.Close()
	if cr.StatusCode != 201 {
		raw, _ := io.ReadAll(cr.Body)
		// Surface the server's `{"error": "..."}` envelope so the user gets
		// enough context to diagnose quota / permission / validation failures;
		// a lapsed session is reported as a re-login hint instead.
		return nil, httpError(cfg.Token, "create app "+slug, cr, raw)
	}
	if requireID {
		var created db.App
		if err := json.NewDecoder(cr.Body).Decode(&created); err != nil || created.ID <= 0 || created.Slug != slug {
			return nil, fmt.Errorf("create app %s: invalid app identity in response", slug)
		}
		return &created, nil
	}
	return nil, nil
}

// gitClone shallow-clones repoURL at the given branch into a temp directory.
// dir is the app's directory in the clone: subdir, or the clone itself. root is
// the clone, which the caller removes when it is done with dir.
func gitClone(repoURL, branch, subdir string) (dir, root string, err error) {
	root, err = os.MkdirTemp("", "shiny-git-*")
	if err != nil {
		return "", "", fmt.Errorf("create temp dir: %w", err)
	}

	args := []string{"clone", "--depth=1"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, repoURL, root)

	cmd := exec.Command("git", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(root)
		return "", "", gitCmdError("git clone", err, out)
	}

	dir, err = cloneSubdir(root, subdir)
	if err != nil {
		os.RemoveAll(root)
		return "", "", err
	}
	return dir, root, nil
}

// cloneSubdir returns the directory subdir names in the clone at root.
func cloneSubdir(root, subdir string) (string, error) {
	if subdir == "" {
		return root, nil
	}
	dir := filepath.Join(root, subdir)
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(subdir) {
		return "", fmt.Errorf("subdir %q must stay inside the repository", subdir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("subdir %q not found in repo", subdir)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("subdir %q is not a directory", subdir)
	}
	return dir, nil
}

// bundlePreview is the exact archive deploy uploads plus deterministic,
// non-secret metadata used by `shinyhub plan`. Buffer is deliberately omitted
// from JSON. Digest uses the server's bundle digest algorithm.
type bundlePreview struct {
	Digest            string               `json:"digest"`
	FileCount         int                  `json:"file_count"`
	UncompressedBytes int64                `json:"uncompressed_bytes"`
	CompressedBytes   int                  `json:"compressed_bytes"`
	Files             []string             `json:"files"`
	IgnoreFile        string               `json:"ignore_file,omitempty"`
	IgnoredPaths      []string             `json:"ignored_paths,omitempty"`
	ProtectedPaths    []bundleSkippedPaths `json:"protected_paths,omitempty"`
	// SkippedLinks are symlinks the walk could not turn into a bundle entry: a
	// link to a directory (a zip entry is a byte stream, and following one
	// invites a cycle) or a dangling link. They are reported rather than
	// dropped silently, because a symlinked directory can be deliberate.
	SkippedLinks []string      `json:"skipped_links,omitempty"`
	Buffer       *bytes.Buffer `json:"-"`
}

type bundleSkippedPaths struct {
	Reason string   `json:"reason"`
	Paths  []string `json:"paths"`
}

type bundleBuildSpec struct {
	ExpectedAppID int64                    // identity fence for an app this fleet run previewed or created
	Entitlements  entitlementpolicy.Policy // app policy sent separately from the bundle
	Availability  *string                  // initial fleet exposure, outside content/digest; existing apps use config PATCH
	Manifest      []byte                   // optional resolved fleet environment manifest
	Dir           string
	Inputs        []bundle.FileInputSnapshot
}

func zipDir(dir string) (*bytes.Buffer, string, error) {
	return zipDirFromSpec(bundleBuildSpec{Dir: dir})
}

func zipDirFromSpec(spec bundleBuildSpec) (*bytes.Buffer, string, error) {
	preview, err := buildBundlePreviewFromSpec(spec)
	if err != nil {
		return nil, "", err
	}
	return preview.Buffer, summarizeDeploymentRejections(preview.ProtectedPaths), nil
}

func buildBundlePreview(dir string) (*bundlePreview, error) {
	return buildBundlePreviewFromSpec(bundleBuildSpec{Dir: dir})
}

func buildBundlePreviewFromSpec(spec bundleBuildSpec) (*bundlePreview, error) {
	dir := spec.Dir
	inputs, err := validateBundleInputSnapshots(dir, spec.Inputs)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	rules := bundle.DefaultRules()
	rejected := map[bundle.FilterDecision][]string{}
	preview := &bundlePreview{Files: []string{}, Buffer: &buf}

	matcher, matcherErr := bundle.LoadIgnoreMatcher(dir)
	if matcherErr != nil {
		return nil, fmt.Errorf("load ignore file: %w", matcherErr)
	}
	if matcher != nil {
		preview.IgnoreFile = matcher.Filename
	}

	err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if spec.Manifest != nil && relSlash == deploypkg.ManifestFilename {
			return nil
		}

		// Per-tree ignore filter runs before bundle.Rules so that ignore-file
		// rejections never show up in summarizeRejections (intentional excludes
		// are silent; only platform-policy rejections surface to the operator).
		if matcher != nil {
			query := relSlash
			if info.IsDir() {
				query = relSlash + "/"
			}
			if matcher.MatchesPath(query) {
				preview.IgnoredPaths = append(preview.IgnoredPaths, query)
				if info.IsDir() {
					// Only prune the subtree when no negation pattern could
					// re-include a descendant; otherwise descend and let
					// file-level matching handle each child.
					if !matcher.HasNegation {
						return filepath.SkipDir
					}
					return nil
				}
				return nil
			}
		}

		// filepath.Walk lstats, so a symlink to a directory arrives here looking
		// like a file: IsDir() is false, nothing prunes it, and os.Open follows it
		// to the real directory where io.Copy fails with "is a directory" - which
		// aborted the whole deploy. Resolve the target once and decide from that,
		// before the size rule runs, so a link to a file is measured and archived
		// as the file it names rather than as the link.
		if info.Mode()&os.ModeSymlink != 0 {
			target, statErr := os.Stat(path)
			if statErr != nil || target.IsDir() {
				// A link the rules exclude anyway is an ordinary rejection: a
				// symlinked .venv or node_modules is a cache like any other and
				// must not become operator-facing noise. The size is 0 because
				// only the name-based rules can apply to an entry with no
				// archivable bytes.
				if decision := rules.Inspect(relSlash, 0); decision != bundle.FilterAccept {
					rejected[decision] = append(rejected[decision], relSlash)
				} else {
					preview.SkippedLinks = append(preview.SkippedLinks, relSlash)
				}
				return nil
			}
			info = target
		}

		size := int64(0)
		if !info.IsDir() {
			size = info.Size()
		}
		decision := rules.Inspect(relSlash, size)
		switch decision {
		case bundle.FilterAccept:
			// fall through to include
		case bundle.FilterSkipCacheDir:
			rejected[decision] = append(rejected[decision], relSlash)
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		default:
			rejected[decision] = append(rejected[decision], relSlash)
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if info.IsDir() {
			return nil
		}
		preview.Files = append(preview.Files, relSlash)
		preview.UncompressedBytes += info.Size()
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		h.Name = relSlash
		h.Method = zip.Deflate
		zw, err := w.CreateHeader(h)
		if err != nil {
			return err
		}
		if _, err := io.Copy(zw, f); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	if spec.Manifest != nil {
		inputs = append(inputs, bundle.FileInputSnapshot{To: deploypkg.ManifestFilename, Data: spec.Manifest, Mode: 0644})
	}
	for _, input := range inputs {
		h := &zip.FileHeader{
			Name:     input.To,
			Method:   zip.Deflate,
			Modified: time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC),
		}
		h.SetMode(input.Mode)
		zw, createErr := w.CreateHeader(h)
		if createErr != nil {
			_ = w.Close()
			return nil, createErr
		}
		if _, writeErr := zw.Write(input.Data); writeErr != nil {
			_ = w.Close()
			return nil, writeErr
		}
		preview.Files = append(preview.Files, input.To)
		preview.UncompressedBytes += int64(len(input.Data))
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	preview.FileCount = len(preview.Files)
	preview.CompressedBytes = buf.Len()
	sort.Strings(preview.Files)
	sort.Strings(preview.IgnoredPaths)
	sort.Strings(preview.SkippedLinks)
	for decision, paths := range rejected {
		sort.Strings(paths)
		preview.ProtectedPaths = append(preview.ProtectedPaths, bundleSkippedPaths{
			Reason: fmt.Sprint(decision), Paths: paths,
		})
	}
	sort.Slice(preview.ProtectedPaths, func(i, j int) bool {
		return preview.ProtectedPaths[i].Reason < preview.ProtectedPaths[j].Reason
	})
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		return nil, fmt.Errorf("read bundle: %w", err)
	}
	preview.Digest, err = bundle.DigestZipReader(zr)
	if err != nil {
		return nil, err
	}
	return preview, nil
}

func validateBundleInputSnapshots(dir string, inputs []bundle.FileInputSnapshot) ([]bundle.FileInputSnapshot, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	matcher, err := bundle.LoadIgnoreMatcher(dir)
	if err != nil {
		return nil, fmt.Errorf("load ignore file: %w", err)
	}
	rules := bundle.DefaultRules()
	sorted := append([]bundle.FileInputSnapshot(nil), inputs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].To < sorted[j].To })
	for i, input := range sorted {
		if !validBundleInputDestination(input.To) {
			return nil, fmt.Errorf("bundle input from %q has invalid destination %q", input.From, input.To)
		}
		if decision := rules.Inspect(input.To, int64(len(input.Data))); decision != bundle.FilterAccept {
			return nil, fmt.Errorf("bundle input %q is not allowed: %s", input.To, decision)
		}
		for j := 0; j < i; j++ {
			previous := sorted[j].To
			if previous == input.To || strings.HasPrefix(previous, input.To+"/") || strings.HasPrefix(input.To, previous+"/") {
				return nil, fmt.Errorf("bundle input destination conflict: %q conflicts with %q", input.To, previous)
			}
		}
		parts := strings.Split(input.To, "/")
		for j := 1; j < len(parts); j++ {
			ancestorSlash := strings.Join(parts[:j], "/")
			if matcher.MatchesPath(ancestorSlash + "/") {
				return nil, fmt.Errorf("bundle input %q has ignored ancestor %q", input.To, ancestorSlash)
			}
			info, statErr := os.Lstat(filepath.Join(dir, filepath.FromSlash(ancestorSlash)))
			switch {
			case statErr == nil && info.Mode()&os.ModeSymlink != 0:
				return nil, fmt.Errorf("bundle input %q has symlink ancestor %q", input.To, ancestorSlash)
			case statErr == nil && !info.IsDir():
				return nil, fmt.Errorf("bundle input %q has non-directory ancestor %q", input.To, ancestorSlash)
			case statErr != nil && !os.IsNotExist(statErr):
				return nil, fmt.Errorf("inspect bundle input ancestor %q: %w", ancestorSlash, statErr)
			}
		}
		if matcher.MatchesPath(input.To) {
			return nil, fmt.Errorf("bundle input %q is ignored by %s", input.To, matcher.Filename)
		}
		if _, statErr := os.Lstat(filepath.Join(dir, filepath.FromSlash(input.To))); statErr == nil {
			return nil, fmt.Errorf("bundle input destination %q already exists", input.To)
		} else if !os.IsNotExist(statErr) {
			return nil, fmt.Errorf("inspect bundle input destination %q: %w", input.To, statErr)
		}
	}
	return sorted, nil
}

func validBundleInputDestination(path string) bool {
	if path == "" || strings.Contains(path, `\`) || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return false
	}
	if len(path) >= 3 && ((path[0] >= 'a' && path[0] <= 'z') || (path[0] >= 'A' && path[0] <= 'Z')) &&
		path[1] == ':' && path[2] == '/' {
		return false
	}
	for _, component := range strings.Split(path, "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return path == filepath.ToSlash(filepath.Clean(path))
}

func summarizeSkippedPaths(groups []bundleSkippedPaths) string {
	parts := make([]string, 0, len(groups))
	for _, group := range groups {
		if len(group.Paths) > 0 {
			parts = append(parts, fmt.Sprintf("%s: %s", group.Reason, strings.Join(group.Paths, ", ")))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Skipped from bundle (push with `shinyhub data push`): " + strings.Join(parts, "; ")
}

// contentRejections filters out routine cache-dir skips (.venv, .git,
// node_modules) so callers can distinguish genuine content loss from bundler
// housekeeping that never held deployable content in the first place.
func contentRejections(groups []bundleSkippedPaths) []bundleSkippedPaths {
	filtered := make([]bundleSkippedPaths, 0, len(groups))
	for _, group := range groups {
		if group.Reason != bundle.FilterSkipCacheDir.String() {
			filtered = append(filtered, group)
		}
	}
	return filtered
}

func summarizeDeploymentRejections(groups []bundleSkippedPaths) string {
	return summarizeSkippedPaths(contentRejections(groups))
}

// summarizeSkippedLinks reports symlinks the bundler could not archive. A zip
// entry is a byte stream, so a link to a directory has no representation and a
// dangling one has no bytes; both used to abort the deploy. Skipping them is
// announced rather than silent, because a symlinked directory of shared code
// can be deliberate and its absence would otherwise surface as a missing-file
// error at runtime.
func summarizeSkippedLinks(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return "Skipped symlinks (a bundle cannot carry a directory or dangling link; copy the contents in, or exclude it): " +
		strings.Join(paths, ", ")
}

func summarizeRejections(r map[bundle.FilterDecision][]string) string {
	if len(r) == 0 {
		return ""
	}
	var parts []string
	for d, paths := range r {
		if len(paths) == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", d, strings.Join(paths, ", ")))
	}
	sort.Strings(parts)
	return "Skipped from bundle (push with `shinyhub data push`): " + strings.Join(parts, "; ")
}

func manifestUsesProducerInputs(manifest *deploypkg.Manifest) bool {
	if manifest == nil {
		return false
	}
	for _, schedule := range manifest.Schedules {
		if len(schedule.Inputs) > 0 {
			return true
		}
	}
	return false
}
