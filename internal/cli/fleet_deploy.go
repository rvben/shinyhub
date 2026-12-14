package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/appstatus"
	"github.com/rvben/shinyhub/internal/deployevent"
	"github.com/rvben/shinyhub/internal/deployfail"
)

type fleetWarningSink interface {
	addFleetWarning(string)
}

func emitFleetWarning(out io.Writer, slug, message string) {
	if message == "" {
		return
	}
	fmt.Fprintf(out, "  %s: %s\n", slug, message)
	if sink, ok := out.(fleetWarningSink); ok {
		sink.addFleetWarning(message)
	}
}

// fleetHealthTimeout bounds the post-deploy health wait. First-run uv syncs
// can take minutes, so this is generous relative to the 60s interactive
// `deploy --wait` default. It is also the fallback when --health-timeout is
// unset or non-positive, so the flag can extend the wait but never disable it.
const fleetHealthTimeout = 120 * time.Second

// fleetWarmTimeout is deliberately separate from readiness: data refreshes
// commonly take much longer than starting the serving process. The deadline is
// shared by every deploy-triggered run for one app rather than renewed per schedule.
const fleetWarmTimeout = 15 * time.Minute

// fleetHealthProgressInterval is how often the health wait emits a progress
// line so a long first-run sync looks like progress, not a hang.
const fleetHealthProgressInterval = 15 * time.Second

// healthTimeoutDuration converts the --health-timeout flag (seconds) to a
// duration, falling back to the generous fleet default when the value is
// non-positive so the flag cannot accidentally disable the health wait.
func healthTimeoutDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return fleetHealthTimeout
	}
	return time.Duration(seconds) * time.Second
}

func warmTimeoutDuration(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return fleetWarmTimeout
	}
	return timeout
}

// deployAppBundle deploys one app's local directory through the existing
// per-app deploy mechanism (ensure app exists with the requested visibility,
// bundle, upload, wait for health), then re-reads the app from the server
// and returns its freshly promoted content_digest. Returning the post-deploy
// digest lets a same-run config PATCH carry a precondition built from the
// deployment this run just performed (otherwise it would 409 against us).
//
// committed reports whether the server accepted the bundle: it is true only
// when POST /api/apps/{slug}/deploy returned 2xx, in which case the bundle is
// live even if a later step (health wait / digest readback) then fails. A
// non-2xx response is reported committed=false because the deploy endpoint
// returns 500 both BEFORE promotion (BeginDeployment, quota, deploy.Run then
// restore) and AFTER it (PromoteDeployment record failure, manifest schedule
// apply), so the status alone cannot tell whether the new bundle went live -
// callers that care (adopt) resolve that authoritatively with a digest
// readback.
func deployAppBundle(cfg *cliConfig, slug, dir, visibility, project string, out io.Writer, runID string, timeout time.Duration) (promoted string, committed bool, deployRuns []deployRunRef, kind deployfail.Kind, err error) {
	return deployAppBundleFromSpec(cfg, slug, bundleBuildSpec{Dir: dir}, visibility, project, out, runID, timeout)
}

func deployAppBundleFromSpec(cfg *cliConfig, slug string, spec bundleBuildSpec, visibility, project string, out io.Writer, runID string, timeout time.Duration, preconditions ...*string) (promoted string, committed bool, deployRuns []deployRunRef, kind deployfail.Kind, err error) {
	return deployAppBundleFromSpecWithDowntime(cfg, slug, spec, visibility, project, out, runID, timeout, false, preconditions...)
}

func deployAppBundleFromSpecWithDowntime(cfg *cliConfig, slug string, spec bundleBuildSpec, visibility, project string, out io.Writer, runID string, timeout time.Duration, allowDowntime bool, preconditions ...*string) (promoted string, committed bool, deployRuns []deployRunRef, kind deployfail.Kind, err error) {
	return deployAppBundleCached(cfg, slug, spec, &builtBundle{}, visibility, project, out, runID, timeout, allowDowntime, preconditions...)
}

// builtBundle memoizes the zipped upload for one app so that retries of the
// same deploy send the bytes the first attempt built (and the digest
// preconditions describe) instead of walking, deflating and hashing the source
// tree again on every attempt. A failed build is not memoized.
type builtBundle struct {
	data    []byte
	summary string
	ready   bool
}

// Keep the upload identity for health retries even if the first failure is
// a digest readback. A readback error itself has no useful process log.
type fleetDeployAttemptError struct {
	error
	header     http.Header
	digestRead bool
}

func (e *fleetDeployAttemptError) Unwrap() error { return e.error }

func (b *builtBundle) build(spec bundleBuildSpec) ([]byte, string, error) {
	if b.ready {
		return b.data, b.summary, nil
	}
	buf, summary, err := zipDirFromSpec(spec)
	if err != nil {
		return nil, "", err
	}
	b.data, b.summary, b.ready = buf.Bytes(), summary, true
	return b.data, b.summary, nil
}

// deployAppBundleCached is deployAppBundleFromSpecWithDowntime with the bundle
// build memoized in bundle, which the caller shares across attempts.
func deployAppBundleCached(cfg *cliConfig, slug string, spec bundleBuildSpec, bundle *builtBundle, visibility, project string, out io.Writer, runID string, timeout time.Duration, allowDowntime bool, preconditions ...*string) (promoted string, committed bool, deployRuns []deployRunRef, kind deployfail.Kind, err error) {
	if spec.ExpectedAppID == 0 {
		if err := ensureAppCoreWithAvailability(cfg, slug, visibility, project, spec.Availability, out, false, runID); err != nil {
			return "", false, nil, ensureFailureKind(err), err
		}
	}
	updateFleetProgress(out, "Building bundle", "", time.Time{}, false)
	body, summary, err := bundle.build(spec)
	if err != nil {
		return "", false, nil, deployfail.ZipError, fmt.Errorf("bundle %s: %w", slug, err)
	}
	if summary != "" && !updateFleetProgress(out, "Bundle ready", summary, time.Time{}, false) {
		fmt.Fprintf(out, "  %s: %s\n", slug, summary)
	}

	updateFleetProgress(out, "Deploying bundle", summary, time.Time{}, false)
	req, err := newBundleUploadRequest(context.Background(), cfg.Host+"/api/apps/"+slug+"/deploy", body)
	if err != nil {
		// A malformed URL/method, not a packaging failure.
		return "", false, nil, deployfail.Unknown, err
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))
	req.Header.Set("Accept", deployevent.MediaType)
	if allowDowntime {
		req.Header.Set("X-ShinyHub-Allow-Downtime", "1")
	}
	decorateFleetRequest(req, runID)
	setExpectedAppID(req, spec.ExpectedAppID)
	hasResourcePreconditions := len(preconditions) >= 2 && (preconditions[0] != nil || preconditions[1] != nil)
	preconditioned := spec.ExpectedAppID != 0 || hasResourcePreconditions
	if hasResourcePreconditions {
		setPrecondition(req, preconditions[0], preconditions[1], preconditions[2:]...)
	}
	// Deploy can take several minutes on first run (uv downloads packages).
	// Use the untimed client to match the SSE logs command.
	resp, err := streamClient.Do(req)
	if err != nil {
		return "", false, nil, deployfail.TransportError, fmt.Errorf("deploy %s: %w", slug, err)
	}
	var rb []byte
	if resp.StatusCode < 300 && isDeployEventResponse(resp) {
		var streamKind deployfail.Kind
		rb, streamKind, err = consumeFleetDeployEvents(resp, slug, out)
		resp.Body.Close()
		if err != nil {
			return "", false, nil, streamKind, err
		}
	} else {
		rb, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return "", false, nil, deployfail.Unknown, fmt.Errorf("read deployment result for %s: %w", slug, err)
		}
	}
	if resp.StatusCode >= 300 {
		if err := parseDiskQuotaError("deploy "+slug, resp.StatusCode, rb); err != nil {
			return "", false, nil, failureKindFromBody(resp.StatusCode, rb), err
		}
		if failureKindFromBody(resp.StatusCode, rb) == deployfail.Capacity {
			var detail struct {
				Retryable  *bool `json:"capacity_retryable"`
				RetryAfter int   `json:"retry_after_seconds"`
			}
			_ = json.Unmarshal(rb, &detail)
			retryable := legacyPressureRefusal(serverErrorMessage(rb, resp.Status))
			if detail.Retryable != nil {
				retryable = *detail.Retryable
			}
			delay := time.Duration(detail.RetryAfter) * time.Second
			if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
				delay = time.Duration(seconds) * time.Second
			}
			return "", false, nil, deployfail.Capacity, &fleetCapacityError{msg: serverErrorMessage(rb, resp.Status), retryable: retryable, retryAfter: delay}
		}
		// A refused no-downtime handoff preserves the working version and races
		// nothing, so it is a precondition the operator clears with
		// --allow-downtime, not a state change to re-plan. It is classified
		// ahead of the precondition check because the server sends the same 409
		// whether or not this deploy carried an If-Match, and the remedy is
		// identical either way.
		if resp.StatusCode == http.StatusConflict && resp.Header.Get(conflictHeader) == conflictHandoffDeferred {
			kind := deployfail.DowntimeRequired
			if resp.Header.Get(conflictRemedyHeader) == conflictRemedyWait {
				kind = deployfail.GenerationRetiring
			}
			return "", false, nil, kind, &httpStatusError{
				Status: resp.StatusCode,
				msg:    fmt.Sprintf("deploy %s deferred: %s", slug, serverErrorMessage(rb, resp.Status)),
			}
		}
		if resp.StatusCode == http.StatusConflict && preconditioned {
			return "", false, nil, deployfail.Unknown, &conflictError{slug: slug, msg: strings.TrimSpace(string(rb))}
		}
		err = &httpStatusError{
			Status: resp.StatusCode,
			msg:    fmt.Sprintf("deploy %s failed: HTTP %d: %s", slug, resp.StatusCode, string(rb)),
		}
		if resp.StatusCode >= 500 && rawFailureKindFromBody(resp.StatusCode, rb) != deployfail.Capacity {
			err = &fleetDeployAttemptError{error: err, header: resp.Header}
		}
		return "", false, nil, failureKindFromBody(resp.StatusCode, rb), err
	}

	deployRuns = deployRunRefsFromDeployResponse(rb)

	// Surface the same post-deploy-hooks-skipped warning the single-app deploy
	// prints, so a fleet operator is not left unaware that setup hooks did not
	// run under the container runtime.
	var deployResp map[string]any
	var keptStopped, keptHibernated bool
	if err := json.Unmarshal(rb, &deployResp); err == nil {
		keptStopped, _ = deployResp["kept_stopped"].(bool)
		keptHibernated, _ = deployResp["kept_hibernated"].(bool)
		if summary := formatHookExecutionSummary(deployResp); summary != "" && !updateFleetProgress(out, "Bundle deployed", summary, time.Time{}, false) {
			fmt.Fprintf(out, "  %s: %s\n", slug, summary)
		}
		if warn := formatHooksSkippedWarning(deployResp["hooks_skipped"]); warn != "" {
			emitFleetWarning(out, slug, warn)
		}
		if warning, _ := deployResp["warning"].(string); warning != "" {
			emitFleetWarning(out, slug, "warning: "+warning)
		}
		// Same reasoning as the hooks-skipped warning above: a fleet operator
		// gets the same shadowed-upload notice the single-app `deploy` prints,
		// since they are the most likely person to have uploaded the image a
		// manifest icon now shadows.
		if warn := formatIconShadowWarning(deployResp["manifest"]); warn != "" {
			emitFleetWarning(out, slug, warn)
		}
		// Server advisories about declared-but-inert settings (for example a
		// keep-warm floor under elastic isolation). Printed before the health
		// wait so the operator reads why an app will sit at idle instead of
		// discovering it from the wait itself.
		for _, warn := range formatManifestWarnings(deployResp["manifest"]) {
			emitFleetWarning(out, slug, warn)
		}
	}

	// Bundle accepted: from here on the deploy is committed even if a
	// post-deploy step fails. A failure past this point is not the deploy's own
	// cause (the server already returned 2xx), so it is reported as Unknown.
	//
	// An app the operator stopped is left stopped by the deploy, so it will
	// never report healthy. Polling it could only run to the deadline and then
	// fail - and be retried - a deploy the server already accepted, so the wait
	// is skipped and the state is reported instead.
	if keptStopped {
		emitFleetWarning(out, slug, fmt.Sprintf("stopped, so the new version is not serving yet; start it with `shinyhub apps start %s`", slug))
	} else if keptHibernated {
		emitFleetWarning(out, slug, "remains hibernated; the new version will wake on the next request")
	} else if err := waitForFleetHealthy(cfg, slug, out, timeout); err != nil {
		return "", true, deployRuns, deployfail.Unknown, &fleetDeployAttemptError{error: err, header: resp.Header}
	}
	promoted, derr := readPromotedDigest(cfg, slug)
	if derr != nil {
		return promoted, true, deployRuns, deployfail.Unknown, &fleetDeployAttemptError{error: derr, header: resp.Header, digestRead: true}
	}
	return promoted, true, deployRuns, "", nil
}

// failureKindFromBody extracts the failure_kind a deploy failure advertises. A
// new server emits {"error","failure_kind"}; an old server emits {"error"} only.
// An explicit, valid failure_kind always wins. Otherwise the status decides: a
// 4xx is a client-side rejection the server refused before running the deploy,
// so the 5xx-oriented text classifier (which defaults to server_error) must not
// run on it - bundle/request-content rejections map to bundle_invalid, other 4xx
// (auth, rate-limit, not-found) are unclassifiable. A 5xx falls back to text
// classification (partial recovery: build_failed and bundle_invalid survive in
// the default-branch text, reworded runtime/health messages fall to server_error).
func failureKindFromBody(status int, body []byte) deployfail.Kind {
	kind := rawFailureKindFromBody(status, body)
	// A capacity failure after a mutation is a server error for retry
	// purposes, but it still cannot be diagnosed from a previous app log.
	if kind == deployfail.Capacity && status != http.StatusConflict {
		return deployfail.ServerError
	}
	return kind
}

func rawFailureKindFromBody(status int, body []byte) deployfail.Kind {
	var env struct {
		Error       string `json:"error"`
		FailureKind string `json:"failure_kind"`
		UpdateState string `json:"update_state"`
	}
	_ = json.Unmarshal(body, &env)
	if status == http.StatusConflict && env.UpdateState == "blocked_capacity" {
		return deployfail.Capacity
	}
	if k := deployfail.Kind(env.FailureKind); k.Valid() {
		return k
	}
	switch {
	case status == http.StatusBadRequest,
		status == http.StatusRequestEntityTooLarge,
		status == http.StatusUnprocessableEntity:
		return deployfail.BundleInvalid
	case status >= 400 && status < 500:
		return deployfail.Unknown
	}
	msg := env.Error
	if msg == "" {
		msg = string(body)
	}
	return deployfail.ClassifyMessage(msg)
}

// readPromotedDigest re-GETs the app list and returns the live (succeeded)
// content_digest for slug, or "" if the server does not expose one.
func readPromotedDigest(cfg *cliConfig, slug string) (string, error) {
	apps, err := fetchApps(cfg)
	if err != nil {
		return "", fmt.Errorf("read back digest for %s: %w", slug, err)
	}
	for _, a := range apps {
		if a.Slug == slug {
			return a.ContentDigest, nil
		}
	}
	return "", nil
}

// ensureFleetApp ensures the app exists with the requested visibility,
// delegating to the existing per-app create/verify helper. That helper issues
// GET /api/apps/{slug} then POST /api/apps with {"slug","name","access"} when
// absent; visibility is forwarded as the access value, and project as
// project_slug.
func ensureFleetApp(cfg *cliConfig, slug, visibility, project string, out io.Writer) error {
	return ensureAppCore(cfg, slug, visibility, project, out, false)
}

// ensureFailureKind maps a failure from the pre-deploy existence check or the
// create that follows it onto the shared failure vocabulary, so the fleet
// report names the fault instead of labelling every one "unknown" - a 5xx on
// the check is the operator's signal that the server, not the manifest, is
// what needs fixing. It routes through classify so this mapping cannot drift
// from the CLI's own error kinds.
func ensureFailureKind(err error) deployfail.Kind {
	switch kind, _ := classify(err); kind {
	case KindServerError:
		return deployfail.ServerError
	case KindNetwork, KindTimeout:
		return deployfail.TransportError
	default:
		return deployfail.Unknown
	}
}

// waitForFleetHealthy blocks until the app reports running or a terminal
// failure. The fleet report fetches the final attempt's deployment log once,
// after any health retries have finished.
func waitForFleetHealthy(cfg *cliConfig, slug string, out io.Writer, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = fleetHealthTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	startedAt := time.Now().UTC()
	var last appHealthObservation
	poll := func() (bool, string, error) {
		ready, observation, err := pollAppHealthContext(ctx, cfg, slug)
		if err == nil {
			last = observation
		}
		return ready, observation.App.Status, err
	}
	err := waitForFleetHealthLoop(slug, timeout, 2*time.Second, fleetHealthProgressInterval,
		poll, time.Now, time.Sleep, out, func() string { return healthWaitReason(last) })
	if err != nil && isTerminalStatus(last.App.Status) {
		err = fleetHealthFailure(slug, "deploy", startedAt, last)
	}
	return err
}

// verifyFleetHealthy applies the serving-state gate to every fleet action,
// including unchanged apps. An explicitly stopped app is an intentional
// operational state and is therefore reported but excluded from the serving
// requirement. A parked app (hibernated after its idle timeout, or suspended)
// wakes on its next request, so it is settled rather than in transit: nothing
// in this gate would wake it, and waiting for a wake that never comes would
// burn the whole timeout on an app in its declared steady state.
func verifyFleetHealthy(cfg *cliConfig, slug string, out io.Writer, timeout time.Duration) error {
	return verifyFleetHealth(cfg, slug, out, timeout, "", time.Now().UTC(), false)
}

func verifyFleetHealthyForAction(cfg *cliConfig, slug string, out io.Writer, timeout time.Duration, action string, applyStartedAt time.Time) error {
	return verifyFleetHealth(cfg, slug, out, timeout, action, applyStartedAt, true)
}

func verifyFleetHealth(cfg *cliConfig, slug string, out io.Writer, timeout time.Duration, action string, applyStartedAt time.Time, showAppLog bool) error {
	if timeout <= 0 {
		timeout = fleetHealthTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var last appHealthObservation
	poll := func() (bool, string, error) {
		ready, observation, err := pollAppHealthContext(ctx, cfg, slug)
		if err == nil {
			last = observation
		}
		status := observation.App.Status
		if err == nil && (status == "stopped" || appstatus.Class(status) == appstatus.KindParked) {
			return true, status, nil
		}
		return ready, status, err
	}
	err := waitForFleetHealthLoop(slug, timeout, 2*time.Second, fleetHealthProgressInterval,
		poll, time.Now, time.Sleep, out, func() string { return healthWaitReason(last) })
	if err != nil {
		if isTerminalStatus(last.App.Status) {
			err = fleetHealthFailure(slug, action, applyStartedAt, last)
		}
		if showAppLog {
			printLogTailForObservation(cfg, slug, out, last)
		}
	}
	return err
}

// waitForFleetHealthLoop blocks until poll reports ready, a terminal startup
// failure, or timeout elapses. Status changes are immediate; unchanged updates
// back off from progressEvery to one minute so a long first-run uv sync reads as progress
// rather than a hang. A fatal poll error (auth / gone) aborts immediately;
// transient 5xx and transport errors keep the loop going until the deadline.
// now and sleep are injected so the cadence is deterministic in tests.
func waitForFleetHealthLoop(slug string, timeout, pollEvery, progressEvery time.Duration,
	poll func() (bool, string, error), now func() time.Time, sleep func(time.Duration), out io.Writer, reasonForPoll ...func() string) error {
	s := stylerFor(out)
	start := now()
	deadline := start.Add(timeout)
	updates := waitUpdates{last: start, interval: progressEvery}
	var lastErr error
	var lastStatus string
	var lastReason string
	lastPollOK := false
	unknownReported := false
	updateFleetProgress(out, "Checking health", "", deadline, false)
	for {
		ready, status, err := poll()
		// A poll may consume the remaining request budget. Measure after it returns
		// so the loop never sleeps past the advertised deadline.
		t := now()
		if err == nil && ready {
			if status == "stopped" {
				if !updateFleetProgress(out, "Stopped", "Excluded from health verification", time.Time{}, false) {
					fmt.Fprintf(out, "  %s: %s\n", slug, s.dim("stopped (excluded from --verify-health)"))
				}
				return nil
			}
			if appstatus.Class(status) == appstatus.KindParked {
				if !updateFleetProgress(out, "Parked", status+" · wakes on first request", time.Time{}, false) {
					fmt.Fprintf(out, "  %s: %s\n", slug, s.dim(status+" (parked, wakes on first request)"))
				}
				return nil
			}
			if !updateFleetProgress(out, "Healthy", "", time.Time{}, false) {
				fmt.Fprintf(out, "  %s: %s after %s\n", slug, s.status("healthy"), s.dim(t.Sub(start).Round(time.Second).String()))
			}
			return nil
		}
		// A poll that fails on or after the deadline was cut short by this
		// loop's own budget, not by the server. Once a status has been observed,
		// that status is the diagnosis; recording the cancellation as an error
		// would blame a server that answered every earlier poll.
		if err != nil && !t.Before(deadline) && lastStatus != "" {
			break
		}
		lastPollOK = err == nil
		if err != nil {
			lastErr = err
			var he *deployHTTPError
			if errors.As(err, &he) && he.fatal() {
				return fmt.Errorf("checking %s: %w", slug, err)
			}
		} else {
			lastStatus = status
			lastReason = ""
			if len(reasonForPoll) > 0 {
				lastReason = reasonForPoll[0]()
			}
			// A status this CLI cannot classify is reported on first sighting,
			// not on the progress cadence: it is the one thing the operator
			// can act on before the timeout burns.
			if hint := unknownStatusHint(status); hint != "" && !unknownReported {
				unknownReported = true
				fmt.Fprintf(out, "  %s: %s\n", slug, hint)
			}
		}
		if isTerminalStatus(status) {
			return fmt.Errorf("%s is %s; run: shinyhub apps logs %s --system --tail 200", slug, status, slug)
		}
		if !t.Before(deadline) {
			break
		}
		displayStatus := waitingStatusWord(lastStatus)
		if err != nil {
			displayStatus = "status unavailable; retrying"
		}
		detail := displayStatus
		paintedStatus := s.status(displayStatus)
		if err == nil && lastReason != "" {
			detail = lastReason
			displayStatus += "; " + lastReason
			paintedStatus += "; " + lastReason
		}
		live := updateFleetProgress(out, "Waiting for healthy status", detail, deadline, lastStatus == "degraded" || err != nil)
		if !live && updates.due(t, displayStatus) {
			fmt.Fprintf(out, "  %s: %s %s\n", slug, paintedStatus,
				s.dim("("+waitTiming(t.Sub(start), deadline.Sub(t))+")"))
		}
		delay := pollEvery
		if remaining := deadline.Sub(t); remaining < delay {
			delay = remaining
		}
		if delay > 0 {
			sleep(delay)
		}
	}
	// The timeout names what the server last said, so a 15-minute wait ends
	// in a diagnosis rather than a bare "timed out". A poll failure is named
	// only when it was the most recent observation: one that later polls
	// recovered from is not why the wait ran out.
	detail := ""
	if hint := unknownStatusHint(lastStatus); hint != "" {
		detail = hint
	} else if lastStatus != "" {
		detail = "last status: " + lastStatus
	}
	if lastReason != "" {
		detail += "; " + lastReason
	}
	if !lastPollOK && lastErr != nil {
		if detail != "" {
			detail += "; "
		}
		detail += fmt.Sprintf("last error: %v", lastErr)
	}
	if detail != "" {
		return fmt.Errorf("timed out after %s waiting for %s to be healthy (%s)", timeout, slug, detail)
	}
	return fmt.Errorf("timed out after %s waiting for %s to be healthy", timeout, slug)
}

func fleetHealthFailure(slug, action string, applyStartedAt time.Time, observation appHealthObservation) error {
	status := observation.App.Status
	message := fmt.Sprintf("app is %s", status)
	var crashedReplica *replicaHealthObservation
	for i := range observation.Replicas {
		if observation.Replicas[i].Status == "crashed" {
			crashedReplica = &observation.Replicas[i]
			break
		}
	}
	if crashedReplica != nil {
		message = fmt.Sprintf("replica %d is crashed", crashedReplica.Index)
		if crashedReplica.LastExit != nil {
			exit := crashedReplica.LastExit
			if exit.ObservedAt != nil {
				message += "; exit observed at " + exit.ObservedAt.UTC().Format(time.RFC3339)
				if !applyStartedAt.IsZero() && exit.ObservedAt.Before(applyStartedAt) {
					age := applyStartedAt.Sub(*exit.ObservedAt).Round(time.Second)
					message += fmt.Sprintf(" (%s before this apply)", age)
				}
			}
			if exit.OOMKilled {
				message += "; OOM-killed"
			}
			if exit.Signal != "" {
				message += "; signal=" + exit.Signal
			}
			if exit.ExitCode != nil {
				message += fmt.Sprintf("; exit_code=%d", *exit.ExitCode)
			}
			if exit.Reason != "" {
				message += fmt.Sprintf("; reason=%q", exit.Reason)
			}
			if exit.CrashCount > 0 {
				message += fmt.Sprintf("; crash_observations=%d", exit.CrashCount)
			}
		}
	}
	if action == "unchanged" {
		message += "; app unchanged"
		if observation.App.ContentDigest != "" {
			message += " at content " + shortDigest(observation.App.ContentDigest)
		}
		message += "—this apply did not start it"
	}
	if observation.App.LastDeployedAt != nil {
		message += "; last deployed " + observation.App.LastDeployedAt.UTC().Format(time.RFC3339)
	}
	if reason := healthWaitReason(observation); reason != "" && !strings.Contains(message, reason) {
		message += "; " + reason
	}
	hint := fmt.Sprintf("shinyhub apps logs %s --system --tail 200", shellQuote(slug))
	if crashedReplica != nil && crashedReplica.LastExit != nil && crashedReplica.LastExit.RunID != "" {
		hint += " --run " + shellQuote(crashedReplica.LastExit.RunID)
	}
	return fmt.Errorf("%s; run: %s", message, hint)
}
