package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deployfail"
	"github.com/rvben/shinyhub/internal/fleet"
)

// attemptOutcome records why a single deploy attempt failed. Only failed
// attempts are recorded; a successful attempt produces no outcome.
type attemptOutcome struct {
	Attempt int
	Kind    deployfail.Kind
	Err     string
}

// convergeOpts carries the run-wide knobs for one apply invocation.
type convergeOpts struct {
	context                  context.Context
	adopt                    bool
	prune                    bool
	allowDegradedPrune       bool
	allowDowntime            bool
	preconditions            bool // server supports If-Match-style headers
	retries                  int  // attempts AFTER the first for deploys/transient config PATCHes
	healthTimeout            time.Duration
	capacityWait             time.Duration
	warmTimeout              time.Duration
	waitForWarm              bool
	verifySchedules          bool
	refreshStale             bool
	verifyHealth             bool
	restartAfterWarm         bool
	concurrency              int // max apps converged in parallel; <=1 means serial
	fleetID                  string
	runID                    string
	fleetState               bool   // server persists per-app declaration/convergence state
	fleetStateChangeTracking bool   // server distinguishes a no-op check from a desired-state change
	redeployOutcome          bool   // server reports the outcome of each settings redeploy
	expectedAppID            int64  // identity of the app this run previewed or created
	recoveryRevision         string // fresh resource fence for a matching-bundle repair
	pruneHold                string // why prune candidates are kept in this run; empty means they may be deleted
}

const (
	failureConfigReassertFailed = "config_reassert_failed"
	failureInvalidAction        = "invalid_action"
	failureHealthVerification   = "health_verification_failed"
)

// resultWarningWriter preserves live progress output while collecting the
// warning as structured per-app result data for --json callers.
type resultWarningWriter struct {
	io.Writer
	result *applyResult
}

func (w *resultWarningWriter) addFleetWarning(message string) {
	if message == "" {
		return
	}
	w.result.warnings = append(w.result.warnings, message)
}

// convergeFleet drives every diff entry, continue-on-error, returning one
// applyResult per app in manifest order.
func convergeFleet(cfg *cliConfig, pf *preflightResult, opt convergeOpts, out io.Writer) []applyResult {
	if display := newFleetLiveDisplay(out, pf.diff); display != nil {
		defer display.close()
		out = display
	}
	marker := "fleet:" + opt.fleetID
	entries := make(map[string]fleet.AppEntry, len(pf.manifest.Apps))
	for _, a := range pf.manifest.Apps {
		entries[a.Slug] = a
	}
	return convergeDiff(cfg, pf, entries, opt, marker, out)
}

// convergeDiff converges the declared apps first and the prune candidates last.
// A slug is replaced by creating the new app and deleting the old one, so the
// old app and its data stay until every app of the manifest is in place.
func convergeDiff(cfg *cliConfig, pf *preflightResult, entries map[string]fleet.AppEntry, opt convergeOpts, marker string, out io.Writer) []applyResult {
	var declared, prune []int
	for i, d := range pf.diff {
		if d.Action == fleet.ActionDelete {
			prune = append(prune, i)
		} else {
			declared = append(declared, i)
		}
	}
	results := make([]applyResult, len(pf.diff))
	convergeEntries(cfg, pf, entries, declared, results, opt, marker, out)
	opt.pruneHold = pruneHoldReason(results, declared)
	convergeEntries(cfg, pf, entries, prune, results, opt, marker, out)
	return results
}

// pruneHoldReason names the first declared app that is not in the declared
// state, or returns "" when all of them are. Any app counts, whatever its
// action: a replacement whose first deploy failed exists by the next apply, so
// it shows up there as an adopt or an update and not as a create.
func pruneHoldReason(results []applyResult, declared []int) string {
	for _, i := range declared {
		switch results[i].status {
		case statusFailed, statusConflict:
			return fmt.Sprintf("kept because %s was not brought into place; fix that app and apply again", results[i].slug)
		case statusSkipped:
			return fmt.Sprintf("kept because %s is not part of this fleet yet; apply again with --adopt", results[i].slug)
		}
	}
	return ""
}

// convergeEntries converges the diff entries at indices, up to opt.concurrency
// at once (<=1 means one after another, in order). Each app writes its own
// results[i], so the report keeps manifest order regardless of completion
// order. Concurrent progress writes are serialized whole-line by syncWriter.
func convergeEntries(cfg *cliConfig, pf *preflightResult, entries map[string]fleet.AppEntry, indices []int, results []applyResult, opt convergeOpts, marker string, out io.Writer) {
	converge := func(i int, out io.Writer) {
		d := pf.diff[i]
		results[i] = convergeAppFromSpec(
			cfg, d, entries[d.Slug], pf.observed[d.Slug], pf.bundles[d.Slug],
			opt, marker, out)
	}
	if opt.concurrency <= 1 {
		for _, i := range indices {
			converge(i, out)
		}
		return
	}
	sw := &syncWriter{w: out}
	sem := make(chan struct{}, opt.concurrency)
	var wg sync.WaitGroup
	for _, i := range indices {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			converge(i, sw)
		}()
	}
	wg.Wait()
}

// syncWriter serializes concurrent writes so each progress line (one Fprintf =
// one Write) stays whole when N apps converge in parallel.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// precondPtrs returns the (ifDigest, ifManagedBy) header pointers for a
// gated mutation, or (nil, nil) in degraded mode (no server preconditions).
func precondPtrs(opt convergeOpts, digest, managedBy string) (*string, *string) {
	if !opt.preconditions {
		return nil, nil
	}
	d, m := digest, managedBy
	return &d, &m
}

// declaredProject flattens a manifest's declared project for the create path.
// Both nil ("not declared") and a non-nil "" ("ungrouped") produce "", because
// a new app is ungrouped by default either way; the distinction only matters on
// the PATCH path, where the pointer preserves it.
func declaredProject(c fleet.Config) string {
	if c.Project == nil {
		return ""
	}
	return *c.Project
}

// createFleetApp inserts the app the plan found missing and returns it with its
// server identity. The insert itself decides who gets the slug: an app that
// appeared after the plan is a conflict, never a target for this fleet's bundle.
//
// Server and transport failures are retried within opt.retries. After one of
// those the slug may be taken by this run's own insert whose answer was lost;
// that cannot be told apart from somebody else's app, so it is a conflict too.
// failed lists every attempt that did not create the app.
func createFleetApp(cfg *cliConfig, slug string, entry fleet.AppEntry, spec bundleBuildSpec, opt convergeOpts) (created *db.App, failed []attemptOutcome, err error) {
	for attempt := 1; ; attempt++ {
		created, err = createAppForDeploy(cfg, slug, entry.Visibility, declaredProject(entry.Config), spec.Availability, true, opt.runID)
		if err == nil {
			return created, failed, nil
		}
		var status *httpStatusError
		if errors.As(err, &status) && status.Status == http.StatusConflict {
			msg := "the plan found no such app, but creating it was refused: " + status.Error()
			if len(failed) > 0 {
				msg += "; an earlier create attempt of this run had no clear answer, so the app may be its own: check it, then apply again with --adopt"
			}
			err = &conflictError{slug: slug, msg: msg}
		}
		kind := ensureFailureKind(err)
		failed = append(failed, attemptOutcome{Attempt: attempt, Kind: kind, Err: err.Error()})
		if attempt > opt.retries || isConflictError(err) || !retryableDeployFailure(kind) {
			return nil, failed, err
		}
	}
}

// deployWithRetry runs the per-app deploy up to 1+retries times and returns
// the freshly promoted digest. Current servers fence the upload against the
// exact digest and fleet owner observed by plan, so overlapping applies cannot
// silently become last-writer-wins.
// committed is true if any attempt's bundle was accepted by the server, so
// callers can tell a pre-commit failure (safe to roll back) from a post-commit
// one (this fleet's source is already live). Once committed, retries only
// re-check health and digest readback; they never upload the bundle again.
func deployWithRetry(cfg *cliConfig, slug string, spec bundleBuildSpec, visibility, project string, opt convergeOpts, out io.Writer, expectedDigest, expectedManagedBy string) (promoted string, attempts int, committed bool, deployRuns []deployRunRef, failed []attemptOutcome, err error) {
	total := 1 + opt.retries
	if opt.recoveryRevision != "" {
		// A failed attempt changes the revision. Recovery never retries that
		// stale observation; the next apply must plan from authoritative state.
		total = 1
	}
	ifDigest, ifManagedBy := precondPtrs(opt, expectedDigest, expectedManagedBy)
	var ifRevision *string
	if opt.recoveryRevision != "" {
		ifRevision = &opt.recoveryRevision
	}
	var capacityDeadline time.Time
	// One build serves every attempt: pre-commit retries (capacity waits,
	// transport errors) re-send the same bytes rather than re-zipping the tree.
	var built builtBundle
	for attempts = 1; attempts <= total; attempts++ {
		var c bool
		var ff []deployRunRef
		var kind deployfail.Kind
		promoted, c, ff, kind, err = deployAppBundleCached(cfg, slug, spec, &built, visibility, project, out, opt.runID, opt.healthTimeout, opt.allowDowntime, ifDigest, ifManagedBy, ifRevision)
		committed = committed || c
		// Keep the deploy-triggered run refs from whichever attempt actually fired them.
		// A later retry of an already-created schedule returns none (the gate is
		// closed), so it must not clobber an earlier attempt's refs.
		if len(ff) > 0 {
			deployRuns = ff
		}
		if err == nil {
			return promoted, attempts, committed, deployRuns, failed, nil
		}
		failed = append(failed, attemptOutcome{Attempt: attempts, Kind: kind, Err: err.Error()})
		var uncertain *fleetDeployOutcomeError
		if errors.As(err, &uncertain) {
			return "", attempts, committed, deployRuns, failed, err
		}
		var capacity *fleetCapacityError
		if errors.As(err, &capacity) && capacity.retryable && !committed && opt.recoveryRevision == "" && opt.capacityWait > 0 {
			if capacityDeadline.IsZero() {
				capacityDeadline = time.Now().Add(opt.capacityWait)
			}
			delay := capacity.retryAfter
			if delay <= 0 {
				delay = time.Second
			}
			remaining := time.Until(capacityDeadline)
			if remaining > 0 {
				lastWait := delay >= remaining
				if lastWait {
					delay = remaining
				}
				if !updateFleetProgress(out, "Waiting for update capacity", "working version preserved", capacityDeadline, false) {
					fmt.Fprintf(out, "  %s: waiting for update capacity; retrying in %s (working version preserved)\n", slug, delay)
				}
				ctx := opt.context
				if ctx == nil {
					ctx = context.Background()
				}
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return "", attempts, false, deployRuns, failed, ctx.Err()
				case <-timer.C:
				}
				total++ // Capacity waiting has its own budget, independent of --retries.
				continue
			}
			return "", attempts, false, deployRuns, failed, err
		}
		if attempts == total {
			return "", attempts, committed, deployRuns, failed, err
		}
		if committed {
			// A health-only retry observes the same upload. Retain its identity
			// so a final failed check can still select that deployment's log.
			var deployment *fleetDeployAttemptError
			errors.As(err, &deployment)
			for attempts++; attempts <= total; attempts++ {
				promoted, err = completeCommittedDeploy(cfg, slug, out, opt.healthTimeout, deployment)
				if err == nil {
					return promoted, attempts, true, deployRuns, failed, nil
				}
				failed = append(failed, attemptOutcome{Attempt: attempts, Kind: deployfail.ReadinessTimeout, Err: err.Error()})
			}
			return "", total, true, deployRuns, failed, err
		}
		if !retryableDeployFailure(kind) {
			return "", attempts, false, deployRuns, failed, err
		}
	}
	return "", total, committed, deployRuns, failed, err
}

func completeCommittedDeploy(cfg *cliConfig, slug string, out io.Writer, timeout time.Duration, deployment *fleetDeployAttemptError) (string, error) {
	if err := verifyFleetHealthy(cfg, slug, out, timeout); err != nil {
		if deployment != nil {
			return "", &fleetDeployAttemptError{error: err, header: deployment.header}
		}
		return "", err
	}
	return readPromotedDigest(cfg, slug)
}

// retryableDeployFailure is intentionally narrow. Infrastructure and timing
// failures may heal; invalid bundles, missing runtimes, build/hook errors and
// crashes are deterministic until the source or server is changed and must not
// be repeated implicitly.
func retryableDeployFailure(kind deployfail.Kind) bool {
	switch kind {
	case deployfail.ReadinessTimeout, deployfail.ServerError, deployfail.TransportError:
		return true
	default:
		return false
	}
}

// preservedRefusal reports whether a deploy failure kind is a server refusal
// that left the working version serving and changed nothing.
func preservedRefusal(kind deployfail.Kind) bool {
	return kind == deployfail.DowntimeRequired || kind == deployfail.GenerationRetiring
}

// everyAttemptPreserved reports whether every upload of a deploy was answered by
// a refusal that left the working version serving. A single attempt whose
// response was lost may have promoted the bundle, so one such attempt among
// them means the outcome has to be read back instead.
func everyAttemptPreserved(failed []attemptOutcome) bool {
	for _, attempt := range failed {
		if !preservedRefusal(attempt.Kind) {
			return false
		}
	}
	return len(failed) > 0
}

// everyUploadRefused reports whether every upload of a deploy that ended in err
// was answered by a refusal that promoted nothing: no capacity, a working
// version that has to keep serving, or a precondition conflict, which ends the
// deploy. An upload whose response was lost may have promoted the bundle, so
// one such attempt means the outcome has to be read back instead.
func everyUploadRefused(failed []attemptOutcome, err error) bool {
	for i, attempt := range failed {
		conflict := i == len(failed)-1 && isConflictError(err)
		if !conflict && attempt.Kind != deployfail.Capacity && !preservedRefusal(attempt.Kind) {
			return false
		}
	}
	return len(failed) > 0
}

// resolveDeployRuns records the per-schedule deploy-triggered run outcomes on res and,
// when --wait-for-warm or --restart-after-warm is set, polls each run to
// completion. Without either it only records that the runs were triggered.
// The warm timeout is one deadline shared by every deploy-triggered run for the app. A
// timeout is a convergence failure: "still warming" is not equivalent to
// "successfully warmed." skipped_overlap is recorded but left to the final
// level check, which may pass only if the overlapping run actually succeeded.
func resolveDeployRuns(cfg *cliConfig, slug string, refs []deployRunRef, opt convergeOpts, res *applyResult, out io.Writer) error {
	timeout := warmTimeoutDuration(opt.warmTimeout)
	if res.warmDeadline.IsZero() {
		res.warmDeadline = time.Now().Add(timeout)
	}
	ctx, cancel := context.WithDeadline(context.Background(), res.warmDeadline)
	defer cancel()
	deadline := res.warmDeadline
	for _, ref := range refs {
		oc := deployRunOutcome{Schedule: ref.Schedule, RunID: ref.RunID}
		if opt.waitForWarm || opt.restartAfterWarm {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				res.failureKind = failureWarmWaitTimeout
				appendScheduleLog(cfg, slug, ref.ScheduleID, ref.RunID, ref.Schedule, res)
				return fmt.Errorf("schedule %q deploy-triggered run not confirmed within --warm-timeout %s: %w", ref.Schedule, timeout, errDeployRunTimeout)
			}
			poll := func() (string, error) { return pollScheduleRunStatusContext(ctx, cfg, slug, ref.ScheduleID, ref.RunID) }
			// Fleet apps converge concurrently, and schedule names are only unique
			// within an app. Include the slug in live progress so two apps with a
			// same-named schedule remain distinguishable when their lines interleave.
			label := fleetDeployRunLabel(slug, ref.Schedule)
			status, werr := waitForDeployRunLoop(poll, remaining, 2*time.Second, fleetHealthProgressInterval, time.Now, time.Sleep, out, label, runWaitPresentation{phase: "Running schedule", detail: fmt.Sprintf("%s · run #%d", ref.Schedule, ref.RunID)})
			oc.Status = status
			res.deployRuns = append(res.deployRuns, oc)
			if werr != nil {
				res.failureKind = failureWarmStateUnavailable
				if errors.Is(werr, errDeployRunTimeout) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
					res.failureKind = failureWarmWaitTimeout
				}
				appendScheduleLog(cfg, slug, ref.ScheduleID, ref.RunID, ref.Schedule, res)
				return fmt.Errorf("schedule %q deploy-triggered run not confirmed within --warm-timeout %s: %w", ref.Schedule, timeout, werr)
			}
			if status == "skipped_overlap" {
				continue
			}
			if !deployRunStatusOK(status) {
				res.failureKind = failureWarmDeployRunFailed
				appendScheduleLog(cfg, slug, ref.ScheduleID, ref.RunID, ref.Schedule, res)
				return fmt.Errorf("schedule %q deploy-triggered run %s", ref.Schedule, status)
			}
			continue
		}
		res.deployRuns = append(res.deployRuns, oc)
	}
	return nil
}

func fleetDeployRunLabel(slug, schedule string) string {
	return slug + "/" + schedule
}

// applyConfigDrift patches exactly the drifted fleet-declared keys. A
// "visibility" drift goes to the access endpoint; the numeric keys go to
// PATCH /api/apps/{slug}. Both carry the same precondition.
func applyConfigDrift(cfg *cliConfig, slug string, drift []fleet.ConfigDriftItem, declared fleet.Config, ifD, ifMB *string, runID string, expectedAppID ...int64) error {
	body := map[string]any{}
	for _, c := range drift {
		if strings.HasPrefix(c.Key, "env.") {
			return fmt.Errorf("app %s: bundle env did not converge; re-plan and redeploy the desired bundle", slug)
		}
		switch c.Key {
		case "visibility":
			if err := patchAppAccess(cfg, slug, c.Desired, ifD, ifMB, runID, expectedAppID...); err != nil {
				return err
			}
		case "hibernate_timeout_minutes":
			if c.Desired == "(default)" {
				body[c.Key] = nil
				continue
			}
			n, perr := strconv.Atoi(c.Desired)
			if perr != nil {
				return fmt.Errorf("app %s: invalid desired %s=%q: %w", slug, c.Key, c.Desired, perr)
			}
			// The fleet manifest's -1 sentinel has the same meaning as the
			// bundle parser's reset flag and PATCH's JSON null.
			if n == -1 {
				body[c.Key] = nil
			} else {
				body[c.Key] = n
			}
		case "replicas", "max_sessions_per_replica", "min_warm_replicas",
			"memory_limit_mb", "cpu_quota_percent", "worker_grouped_size",
			"worker_max_workers", "worker_warm_spares", "worker_max_session_lifetime_secs":
			n, perr := strconv.Atoi(c.Desired)
			if perr != nil {
				return fmt.Errorf("app %s: invalid desired %s=%q: %w", slug, c.Key, c.Desired, perr)
			}
			body[c.Key] = n
		case "name", "description", "worker_isolation", "availability":
			// Rebuilt from the declared config, like autoscale below: the drift
			// item carries a quoted display string, not a value to send.
			if v := declaredString(declared, c.Key); v != nil {
				body[c.Key] = *v
			}
		case "icon":
			if declared.Icon != nil {
				body["icon_emoji"] = *declared.Icon
			}
		case "render_seconds":
			v, perr := strconv.ParseFloat(c.Desired, 64)
			if perr != nil {
				return fmt.Errorf("app %s: invalid desired %s=%q: %w", slug, c.Key, c.Desired, perr)
			}
			body[c.Key] = v
		case "identity_headers":
			v, perr := strconv.ParseBool(c.Desired)
			if perr != nil {
				return fmt.Errorf("app %s: invalid desired %s=%q: %w", slug, c.Key, c.Desired, perr)
			}
			body[c.Key] = v
		case "usage_identity_mode":
			if declared.UsageIdentityMode != nil {
				body[c.Key] = *declared.UsageIdentityMode
			}
		case "project":
			// The drift key is `project` (what the operator wrote in the
			// manifest); the API field is `project_slug`. Rebuilt from the
			// declared config like name and description above: the drift item
			// carries a quoted display string, not a value to send.
			if v := declaredString(declared, c.Key); v != nil {
				body["project_slug"] = *v
			}
		case "autoscale":
			// autoscale is a compound value: reconstruct the PATCH object from the
			// declared config rather than parsing the human display string.
			if declared.Autoscale != nil {
				body["autoscale"] = autoscalePatchBody(declared.Autoscale)
			}
		}
	}
	if err := patchApp(cfg, slug, body, ifD, ifMB, runID, expectedAppID...); err != nil {
		return err
	}
	return nil
}

// applyConfigDriftWithRetry gives transient server failures on the config-only
// path the same retry budget deploy-bearing actions already receive. 4xx
// validation/precondition responses are deterministic and never retried.
func applyConfigDriftWithRetry(cfg *cliConfig, slug string, drift []fleet.ConfigDriftItem, declared fleet.Config, ifD, ifMB *string, runID string, retries int, expectedAppID ...int64) (int, error) {
	for attempt := 1; ; attempt++ {
		err := applyConfigDrift(cfg, slug, drift, declared, ifD, ifMB, runID, expectedAppID...)
		if err == nil || attempt > retries || !retryableFleetPatch(err) {
			return attempt, err
		}
	}
}

func retryableFleetPatch(err error) bool {
	var hs *httpStatusError
	return errors.As(err, &hs) && hs.Status >= 500
}

// declaredString returns the declared value for a string config key, or nil
// when the manifest does not declare it. Keyed by the same strings the drift
// items use so the two cannot drift apart.
func declaredString(c fleet.Config, key string) *string {
	switch key {
	case "availability":
		return c.Availability
	case "name":
		return c.Name
	case "description":
		return c.Description
	case "project":
		return c.Project
	case "worker_isolation":
		return c.WorkerIsolation
	}
	return nil
}

// adoptBundleWentLive answers whether an adopt redeploy that returned an error
// nonetheless durably promoted a new bundle. The deploy endpoint returns 500 on
// both pre-promotion and post-promotion paths, so the HTTP status cannot decide
// it; instead we read back the live content digest and report whether it
// advanced past the pre-deploy one.
//
// "Durably" is deliberate. The server treats the promoted (succeeded)
// deployment row as the single source of truth - it is the pointer the
// scheduler, watcher wake, restart, and rollback all consult - and exposes its
// digest on /api/apps. When PromoteDeployment fails after the pool was switched
// the server returns 500 with that pointer NOT advanced, and documents the
// state as "pool is live but the next restart/wake reverts to the old bundle;
// retry to commit". In that case this reports false and the reservation is
// released, which is correct: ownership tracks the durable deployment, and the
// transient running pool is a server-acknowledged inconsistency that self-heals
// on the retry the server asks for. An inconclusive readback (transport error,
// or a server that does not expose a digest) likewise reports false, so we fall
// back to releasing the reservation.
func adoptBundleWentLive(cfg *cliConfig, slug, preDeployDigest string) bool {
	dg, err := readPromotedDigest(cfg, slug)
	if err != nil || dg == "" {
		return false
	}
	return dg != preDeployDigest
}

// fleetBundleIsLive reports whether the app has moved to the bundle this run
// wanted to deploy since the plan was made.
func fleetBundleIsLive(cfg *cliConfig, d fleet.AppDiff) bool {
	if d.LocalDigest == "" || d.LocalDigest == d.ServerDigest {
		return false
	}
	live, err := readPromotedDigest(cfg, d.Slug)
	return err == nil && live == d.LocalDigest
}

// releaseAdoptReservation restores managed_by to its observed prior value
// after an adopt redeploy fails, undoing the ownership reservation. The patch
// is gated on the marker we just stamped so it cannot clobber an intervening
// writer. Best-effort: a failed release narrows but cannot fully close the
// limbo window, which is strictly better than always leaving the marker
// stamped on deploy failure.
//
// In degraded mode (no precondition support) the release would be unguarded
// and could clear or overwrite a new owner that took the app between the
// reservation and the deploy failure, so it is skipped: the documented
// degraded race is accepted rather than risking a clobber.
func releaseAdoptReservation(cfg *cliConfig, slug string, prior *string, marker string, opt convergeOpts) error {
	if !opt.preconditions {
		return fmt.Errorf("ownership reservation cannot be safely released without server preconditions")
	}
	m := marker
	return patchManagedBy(cfg, slug, prior, nil, &m, opt.runID, opt.expectedAppID)
}

// convergeApp reconciles one app. It is total over fleet.Action; an
// unrecognized action is reported as skipped rather than silently dropped.
func convergeApp(cfg *cliConfig, d fleet.AppDiff, entry fleet.AppEntry, obs fleet.ObservedApp, srcDir string, opt convergeOpts, marker string, out io.Writer) applyResult {
	return convergeAppFromSpec(cfg, d, entry, obs, bundleBuildSpec{Dir: srcDir}, opt, marker, out)
}

func convergeAppFromSpec(cfg *cliConfig, d fleet.AppDiff, entry fleet.AppEntry, obs fleet.ObservedApp, spec bundleBuildSpec, opt convergeOpts, marker string, out io.Writer) (result applyResult) {
	out, finishProgress := beginFleetApp(out, d.Slug)
	defer func() { finishProgress(result) }()
	start := time.Now()
	res := applyResult{slug: d.Slug, action: fleet.Action(fleetReportedAction(d)), mutation: mutationNone}
	res.warnings = append(res.warnings, d.RecoveryWarnings...)
	if d.EntitlementsRetained {
		res.warnings = append(res.warnings, omittedEntitlementPolicyWarning)
	}
	if d.RecoveryReason != "" {
		res.note = d.RecoveryReason + ": republishing target producers and redeploying consumers"
	}
	if d.Entitlements != nil {
		opt.expectedAppID = d.Entitlements.AppID
		spec.ExpectedAppID = opt.expectedAppID
	}
	stateAlreadyRecorded := false
	declaredState := fleet.DeclaredState(entry)
	fail := func(err error, attempts int) applyResult {
		res.attempts, res.err, res.duration = attempts, err, time.Since(start)
		if isConflictError(err) {
			res.status = statusConflict
		} else {
			res.status = statusFailed
		}
		// A create may have lost the slug to somebody else. Record failure only
		// after the create response has identified the app this run inserted.
		appKnown := opt.expectedAppID != 0 || (d.Entitlements == nil && d.Action != fleet.ActionCreate)
		if opt.fleetState && !stateAlreadyRecorded && appKnown {
			_ = recordAppFleetState(cfg, d.Slug, fleetConvergenceIncomplete, d.LocalDigest, declaredState, err.Error(), opt.runID, nil, opt.expectedAppID)
			stateAlreadyRecorded = true
		}
		return res
	}
	// failDeploy records a failure of the bundle deploy itself (the app most
	// likely crashed on startup) and attaches its log tail so the operator sees
	// the cause inline instead of SSHing to read the process log. It is used
	// only where the deploy step failed; post-deploy config/ownership patch and
	// deploy-triggered run failures use fail (the app is running, so its tail would be
	// misleading).
	failDeploy := func(err error, attempts int, mutation applyMutationState) applyResult {
		fail(err, attempts)
		res.mutation = mutation
		var outcome *fleetDeployOutcomeError
		if errors.As(err, &outcome) && res.mutation != mutationPartial {
			res.mutation = outcome.mutation
		}
		// Mark this as a deploy-bearing failure so the top-level failure_kind is
		// attributed to the deploy. A post-deploy failure (config patch, deploy-triggered run)
		// uses fail directly and must NOT inherit a deploy attempt's kind.
		res.deployFailed = true
		var failure *fleetDeployAttemptError
		if res.status == statusFailed && errors.As(err, &failure) && !failure.digestRead {
			tail, label, logErr := deploymentLogTail(cfg, d.Slug, failure.header)
			if logErr != nil {
				res.warnings = append(res.warnings, "deployment log tail unavailable: "+logErr.Error())
			} else if len(tail) > 0 {
				res.logTail, res.logTailScope = tail, label
			}
		}
		return res
	}
	var createdPolicyAppID int64
	var promotedPolicyDigest string
	done := func(s applyStatus) applyResult {
		if d.Entitlements != nil && s != statusDeleted && s != statusSkipped {
			err := applyFleetEntitlements(cfg, d.Slug, marker, opt.runID, spec.Entitlements, *d.Entitlements, createdPolicyAppID)
			if err != nil {
				res.failureKind = "entitlement_policy_failed"
				if isEntitlementOutcomeUnknown(err) {
					res.failureKind = "entitlement_policy_outcome_unknown"
					if res.mutation == mutationNone {
						res.mutation = mutationUnknown
					}
				}
				if promotedPolicyDigest != "" {
					err = fmt.Errorf("reconcile entitlements after deploying %s: %w", promotedPolicyDigest, err)
				} else {
					err = fmt.Errorf("reconcile entitlements: %w", err)
				}
				return fail(err, res.attempts)
			}
			if s == statusUnchanged && len(d.Entitlements.Changes) != 0 {
				s = statusUpdated
			}
		}
		res.status, res.duration = s, time.Since(start)
		switch s {
		case statusCreated, statusUpdated, statusDeleted, statusAdopted:
			res.mutation = mutationCommitted
		}
		if opt.fleetState && !stateAlreadyRecorded && s != statusDeleted && s != statusSkipped {
			var stateChanged *bool
			if opt.fleetStateChangeTracking {
				changed := s != statusUnchanged
				stateChanged = &changed
			}
			if err := recordAppFleetState(cfg, d.Slug, fleetConvergenceInSync, d.LocalDigest, declaredState, "", opt.runID, stateChanged, opt.expectedAppID); err != nil {
				res.status = statusFailed
				res.err = fmt.Errorf("record fleet convergence: %w", err)
			}
		}
		return res
	}
	finish := func(status applyStatus, attempts int) applyResult {
		var declaredSchedules map[string]bool
		if opt.verifySchedules || opt.refreshStale {
			var err error
			declaredSchedules, err = fleetDeclaredSchedules(spec)
			if err != nil {
				res.failureKind = failureScheduleStateMissing
				return fail(fmt.Errorf("verify schedule declarations: %w", err), attempts)
			}
			if declaredSchedules != nil && (opt.waitForWarm || opt.refreshStale) {
				ctx := opt.context
				if ctx == nil {
					ctx = context.Background()
				}
				if res.warmDeadline.IsZero() {
					res.warmDeadline = time.Now().Add(warmTimeoutDuration(opt.warmTimeout))
				}
				ctx, cancel := context.WithDeadline(ctx, res.warmDeadline)
				err := verifyScheduleDeclarationsContext(ctx, cfg, d.Slug, declaredSchedules, &res)
				if errors.Is(err, context.DeadlineExceeded) {
					res.failureKind = failureWarmWaitTimeout
					if opt.refreshStale {
						res.failureKind = failureScheduleRefreshTimeout
					}
					err = fmt.Errorf("verify schedule declarations within --warm-timeout %s: %w", warmTimeoutDuration(opt.warmTimeout), err)
				}
				cancel()
				if err != nil {
					return fail(err, attempts)
				}
			}
		}
		if opt.waitForWarm {
			warmBudget := warmTimeoutDuration(opt.warmTimeout)
			if res.warmDeadline.IsZero() {
				res.warmDeadline = time.Now().Add(warmBudget)
			}
			remaining := time.Until(res.warmDeadline)
			if remaining <= 0 {
				res.failureKind = failureWarmWaitTimeout
				return fail(fmt.Errorf("warm gate not confirmed within --warm-timeout %s: %w", warmBudget, errDeployRunTimeout), attempts)
			}
			if err := verifyExistingWarmGateContext(opt.context, cfg, d.Slug, spec.Dir, &res, remaining, out); err != nil {
				return fail(err, attempts)
			}
		}
		if opt.refreshStale {
			if err := refreshStaleSchedulesContext(opt.context, cfg, d.Slug, &res, opt.warmTimeout, out); err != nil {
				return fail(err, attempts)
			}
		}
		if opt.verifySchedules || opt.refreshStale {
			ctx := opt.context
			if ctx == nil {
				ctx = context.Background()
			}
			cancel := func() {}
			if opt.refreshStale {
				ctx, cancel = context.WithDeadline(ctx, res.warmDeadline)
			}
			err := verifyEnabledScheduleFreshnessAndDeclarationsContext(ctx, cfg, d.Slug, &res, declaredSchedules)
			if err == nil && opt.refreshStale {
				var waited bool
				waited, err = waitForAppCompatibilityClearObserved(ctx, cfg, d.Slug, &res, out)
				if err == nil && waited {
					// A concurrent bundle or schedule edit can invalidate the
					// freshness snapshot taken before the compatibility wait.
					err = verifyEnabledScheduleFreshnessAndDeclarationsContext(ctx, cfg, d.Slug, &res, declaredSchedules)
				}
				if err != nil {
					var quarantine *appCompatibilityQuarantineError
					if res.failureKind == "" || res.failureKind == failureWarmStateUnavailable || res.failureKind == failureWarmWaitTimeout {
						res.failureKind = failureScheduleStateMissing
					}
					if errors.As(err, &quarantine) {
						res.failureKind = failureScheduleProducer
					}
				}
			}
			if opt.refreshStale && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				res.failureKind = failureScheduleRefreshTimeout
			}
			cancel()
			if err != nil {
				return fail(err, attempts)
			}
		}
		if opt.restartAfterWarm && observedScheduleConvergenceWork(res) {
			restarted, err := restartAppAfterWarm(cfg, d.Slug, out)
			if err != nil {
				res.failureKind = failureWarmRestartFailed
				if opt.refreshStale {
					res.mutation = mutationUnknown
				}
				return fail(err, attempts)
			}
			res.warmRestarted = restarted
			if opt.refreshStale && restarted {
				res.mutation = mutationPartial
			}
		}
		if opt.verifyHealth {
			if err := verifyFleetHealthyForAction(cfg, d.Slug, out, opt.healthTimeout, string(d.Action), start.UTC()); err != nil {
				res.failureKind = failureHealthVerification
				return fail(err, attempts)
			}
		}
		if opt.refreshStale && res.mutation == mutationPartial {
			res.mutation = mutationCommitted
		}
		return done(status)
	}
	var recoveryBefore *fleetRecoverySnapshot
	prepareRecovery := func() (bool, error) {
		if !opt.preconditions {
			return false, fmt.Errorf("corrective deployment requires server resource preconditions; upgrade the server")
		}
		state, err := readFleetRecoverySnapshot(cfg, d.Slug, opt.healthTimeout)
		if err != nil {
			return false, err
		}
		if recoveryConverged(state, d, entry, marker) {
			res.note = "deployment repaired concurrently; desired bundle and settings already match"
			return true, nil
		}
		if !recoveryStillNeeded(state, d, entry, marker) {
			return false, recoveryStateConflict(d.Slug)
		}
		recoveryBefore = state
		opt.recoveryRevision = state.Revision
		return false, nil
	}
	concurrentRecovery := func(err error, status applyStatus, attempts int) (applyResult, bool) {
		if recoveryBefore == nil || !isConflictError(err) {
			return applyResult{}, false
		}
		state, readErr := readFleetRecoverySnapshot(cfg, d.Slug, opt.healthTimeout)
		if readErr != nil || !recoveryConverged(state, d, entry, marker) {
			return applyResult{}, false
		}
		res.note = "deployment repaired concurrently; desired bundle and settings already match"
		return finish(status, attempts), true
	}
	recoveryFailureMutation := func(err error) applyMutationState {
		if isConflictError(err) || onlyCapacityFailures(res.attemptsDetail) || (len(res.attemptsDetail) > 0 && preservedRefusal(res.attemptsDetail[len(res.attemptsDetail)-1].Kind)) {
			return mutationNone
		}
		state, readErr := readFleetRecoverySnapshot(cfg, d.Slug, opt.healthTimeout)
		if readErr == nil && state.App.ReleaseNumber > recoveryBefore.App.ReleaseNumber {
			return mutationPartial
		}
		// Even a non-promoted correction may have published data. A lost
		// response cannot prove that the deployment left the app untouched.
		return mutationUnknown
	}
	if d.RecoveryReason != "" && d.Action != fleet.ActionAdopt {
		already, err := prepareRecovery()
		if err != nil {
			return fail(err, 0)
		}
		if already {
			return finish(statusUnchanged, 0)
		}
	}

	switch d.Action {
	case fleet.ActionUnchanged:
		if err := checkRedeployBacklog(cfg, d.Slug, entry, obs, opt, &resultWarningWriter{Writer: out, result: &res}); err != nil {
			return fail(err, 0)
		}
		return finish(statusUnchanged, 0)

	case fleet.ActionAdopt:
		if !opt.adopt {
			res.note = "present, not owned by this fleet; re-run with --adopt"
			if d.RecoveryReason != "" {
				res.note += "; a corrective bundle deployment is also required"
			}
			return done(statusSkipped)
		}
		// Reserve ownership FIRST with a precondition asserting the managed_by
		// we observed is still current (empty string asserts "currently
		// unmanaged"). Reserving before the deploy means a concurrent ownership
		// change is rejected as a 409 BEFORE we upload a bundle - otherwise we
		// could overwrite an app we no longer own.
		var ifD, ifMB *string
		if opt.preconditions {
			// Assert the source observed during plan as well as its owner. Without
			// the digest guard, a concurrent deploy could land between preflight
			// and this reservation and then be silently claimed by the fleet.
			if d.ServerDigest != "" {
				digest := d.ServerDigest
				ifD = &digest
			}
			cur := ""
			if obs.ManagedBy != nil {
				cur = *obs.ManagedBy
			}
			ifMB = &cur
		}
		if err := patchManagedBy(cfg, d.Slug, &marker, ifD, ifMB, opt.runID, opt.expectedAppID); err != nil {
			return fail(err, 1)
		}
		res.mutation = mutationPartial
		// A conditional ownership PATCH is sufficient when source and every
		// declared setting already match. The digest and owner preconditions make
		// this atomic with respect to the preflight observation, so no release or
		// health check is needed and no redundant deployment is manufactured. Older
		// servers without preconditions retain the conservative redeploy path.
		if ownershipOnlyAdopt(d, opt.preconditions) {
			// This path returns without the apply's health gate, so the
			// backlog check runs its own instead of deferring to it.
			backlogOpt := opt
			backlogOpt.verifyHealth = false
			if err := checkRedeployBacklog(cfg, d.Slug, entry, obs, backlogOpt, &resultWarningWriter{Writer: out, result: &res}); err != nil {
				return fail(err, 1)
			}
			res.attempts = 1
			res.note = "ownership adopted; source and declared config already matched"
			return done(statusAdopted)
		}
		if d.RecoveryReason != "" {
			already, err := prepareRecovery()
			if err != nil {
				res.mutation = mutationNone
				if releaseErr := releaseAdoptReservation(cfg, d.Slug, obs.ManagedBy, marker, opt); releaseErr != nil {
					res.mutation = mutationUnknown
					err = errors.Join(err, fmt.Errorf("restore adoption reservation: %w", releaseErr))
				}
				return fail(err, 1)
			}
			if already {
				return finish(statusAdopted, 1)
			}
		}
		// Redeploy (idempotent if identical). If it fails without the new
		// bundle going live, RELEASE the reservation - restore managed_by to
		// its observed prior value - so a deploy failure never leaves an "owned
		// but undeployed" record and the next plan proposes a clean adopt
		// rather than mislabelling it update(source). If the bundle did go live
		// (2xx, or an ambiguous error whose readback shows the promoted digest
		// advanced past the pre-deploy one), the reservation is KEPT because
		// this fleet's source is now the app's bundle.
		promoted, attempts, committed, deployRuns, failed, err := deployWithRetry(
			cfg, d.Slug, spec, entry.Visibility, declaredProject(entry.Config), opt,
			&resultWarningWriter{Writer: out, result: &res}, d.ServerDigest, marker,
		)
		res.attemptsDetail = failed
		if err != nil {
			if recovered, ok := concurrentRecovery(err, statusAdopted, attempts); ok {
				return recovered
			}
			// The server refused every upload before it promoted anything, so
			// the release that is live is not this adoption's. It can still be
			// this fleet's: another run of it may have deployed the same bundle,
			// and then the app stays managed by the fleet.
			if !committed && everyUploadRefused(failed, err) && !fleetBundleIsLive(cfg, d) {
				state := mutationNone
				if releaseErr := releaseAdoptReservation(cfg, d.Slug, obs.ManagedBy, marker, opt); releaseErr != nil {
					state = mutationUnknown
					err = errors.Join(err, fmt.Errorf("restore adoption reservation: %w", releaseErr))
				}
				return failDeploy(err, attempts, state)
			}
			wentLive := committed
			promotionUnknown := false
			var outcome *fleetDeployOutcomeError
			if errors.As(err, &outcome) && outcome.mutation == mutationPartial {
				wentLive = true
			}
			if !wentLive {
				if recoveryBefore != nil {
					state, readErr := readFleetRecoverySnapshot(cfg, d.Slug, opt.healthTimeout)
					promotionUnknown = readErr != nil
					wentLive = readErr == nil && state.App.ReleaseNumber > recoveryBefore.App.ReleaseNumber
				} else {
					wentLive = adoptBundleWentLive(cfg, d.Slug, d.ServerDigest)
				}
			}
			if !wentLive && !promotionUnknown {
				releaseAdoptReservation(cfg, d.Slug, obs.ManagedBy, marker, opt)
			}
			if promotionUnknown {
				res.note = "corrective promotion could not be confirmed; ownership reservation retained"
			}
			state := mutationUnknown
			if wentLive {
				state = mutationPartial
			}
			return failDeploy(err, attempts, state)
		}
		res.mutation = mutationPartial
		promotedPolicyDigest = promoted
		if ffErr := resolveDeployRuns(cfg, d.Slug, deployRuns, opt, &res, out); ffErr != nil {
			return fail(ffErr, attempts)
		}
		res.attempts = attempts
		// Converge the declaration against what the deploy left stored, gated on
		// the freshly promoted digest.
		ifD, ifM := precondPtrs(opt, promoted, marker)
		if _, err := convergeDeclaredConfig(cfg, d.Slug, entry, ifD, ifM, opt, &resultWarningWriter{Writer: out, result: &res}); err != nil {
			res.failureKind = failureConfigReassertFailed
			return fail(fmt.Errorf("adopted but declared config was not applied: %w", err), attempts)
		}
		return finish(statusAdopted, attempts)

	case fleet.ActionDelete:
		if !opt.prune {
			res.note = "prune candidate; re-run with --prune"
			return done(statusSkipped)
		}
		if !opt.preconditions && !opt.allowDegradedPrune {
			res.note = "prune disabled in degraded mode; upgrade the server or pass --allow-unsafe-degraded-prune"
			return done(statusSkipped)
		}
		if opt.pruneHold != "" {
			res.note = opt.pruneHold
			res.pruneHeld = true
			return done(statusSkipped)
		}
		ifD, ifM := precondPtrs(opt, d.ServerDigest, marker)
		notice, err := deleteFleetApp(cfg, d.Slug, ifD, ifM, opt.runID)
		if err != nil {
			return fail(err, 1)
		}
		emitFleetWarning(&resultWarningWriter{Writer: out, result: &res}, d.Slug, notice)
		return done(statusDeleted)

	case fleet.ActionCreate:
		created, createFailures, err := createFleetApp(cfg, d.Slug, entry, spec, opt)
		if err != nil {
			res.attemptsDetail = createFailures
			if isConflictError(err) {
				if len(createFailures) > 1 {
					// The app may be this run's own, from the attempt without an answer.
					res.mutation = mutationUnknown
				}
				return fail(err, len(createFailures))
			}
			return failDeploy(err, len(createFailures), mutationUnknown)
		}
		// Everything below is bound to the app this run inserted, so an app
		// that takes over the slug in the meantime is left alone.
		opt.expectedAppID, spec.ExpectedAppID = created.ID, created.ID
		if d.Entitlements != nil {
			createdPolicyAppID = created.ID
		}
		res.mutation = mutationPartial
		promoted, attempts, _, deployRuns, failed, err := deployWithRetry(
			cfg, d.Slug, spec, entry.Visibility, declaredProject(entry.Config), opt,
			&resultWarningWriter{Writer: out, result: &res}, "", "",
		)
		res.attempts = attempts
		res.attemptsDetail = append(createFailures, failed...)
		if err != nil {
			return failDeploy(err, attempts, mutationPartial)
		}
		promotedPolicyDigest = promoted
		if ffErr := resolveDeployRuns(cfg, d.Slug, deployRuns, opt, &res, out); ffErr != nil {
			return fail(ffErr, attempts)
		}
		// create => app was just made, currently unmanaged. Stamp failure is
		// non-fatal and self-healing (next plan shows adopt) UNLESS it is a
		// precondition conflict, which is a real concurrency signal.
		var ifD, ifM *string
		if opt.preconditions {
			empty := ""
			ifM = &empty
			if promoted != "" {
				p := promoted
				ifD = &p
			}
		}
		if err := patchManagedBy(cfg, d.Slug, &marker, ifD, ifM, opt.runID, opt.expectedAppID); err != nil {
			return fail(fmt.Errorf("deployed but ownership marker was not stamped: %w", err), attempts)
		}
		// Apply the manifest's declared [app.config] to the freshly created app.
		// The deploy set the source bundle and visibility; every declared value
		// the new app does not already hold is PATCHed here so it fully matches
		// the manifest and the next plan is a clean no-op rather than spurious
		// "update(config)" drift. Gated on the marker we just stamped (and the
		// promoted digest when known) so a concurrent writer cannot be clobbered.
		ifDc, ifMc := precondPtrs(opt, promoted, marker)
		if _, err := convergeDeclaredConfig(cfg, d.Slug, entry, ifDc, ifMc, opt, &resultWarningWriter{Writer: out, result: &res}); err != nil {
			res.failureKind = failureConfigReassertFailed
			return fail(fmt.Errorf("created but declared config was not fully applied: %w", err), attempts)
		}
		return finish(statusCreated, attempts)

	case fleet.ActionUpdateSource:
		promoted, attempts, committed, deployRuns, failed, err := deployWithRetry(
			cfg, d.Slug, spec, entry.Visibility, declaredProject(entry.Config), opt,
			&resultWarningWriter{Writer: out, result: &res}, d.ServerDigest, marker,
		)
		res.attempts = attempts
		res.attemptsDetail = failed
		if err != nil {
			if recovered, ok := concurrentRecovery(err, statusUnchanged, attempts); ok {
				return recovered
			}
			state := mutationNone
			if committed {
				state = mutationPartial
			} else if recoveryBefore != nil {
				state = recoveryFailureMutation(err)
			}
			return failDeploy(err, attempts, state)
		}
		res.mutation = mutationPartial
		promotedPolicyDigest = promoted
		if ffErr := resolveDeployRuns(cfg, d.Slug, deployRuns, opt, &res, out); ffErr != nil {
			return fail(ffErr, attempts)
		}
		// A source-only diff means the pre-deploy config matched the manifest, but
		// the new bundle's shinyhub.toml can overwrite any value it declares
		// (replicas, hibernation, sessions, autoscale, display metadata). Converge
		// against what the deploy left stored, gated on the promoted digest.
		ifD, ifM := precondPtrs(opt, promoted, marker)
		if _, err := convergeDeclaredConfig(cfg, d.Slug, entry, ifD, ifM, opt, &resultWarningWriter{Writer: out, result: &res}); err != nil {
			res.failureKind = failureConfigReassertFailed
			return fail(fmt.Errorf("source updated but declared config was not reasserted: %w", err), attempts)
		}
		return finish(statusUpdated, attempts)

	case fleet.ActionUpdateConfig:
		res.mutation = mutationUnknown
		ifD, ifM := precondPtrs(opt, d.ServerDigest, marker)
		attempts, err := applyConfigDriftWithRetry(cfg, d.Slug, d.ConfigDrift, fleet.EffectiveConfig(entry), ifD, ifM, opt.runID, opt.retries, opt.expectedAppID)
		if err != nil {
			return fail(err, attempts)
		}
		res.attempts = attempts
		res.mutation = mutationPartial
		// The plan's observation is the read that preceded this PATCH, so any
		// redeploy launched since then is this apply's or a concurrent one;
		// either must settle before the settings count as live.
		if err := settleConfigPatch(cfg, d.Slug, entry, obs.Redeploy.Served, d.ConfigDrift, opt, &resultWarningWriter{Writer: out, result: &res}); err != nil {
			return fail(err, attempts)
		}
		return finish(statusUpdated, attempts)

	case fleet.ActionUpdateSourceConfig:
		// Mandatory ordering: deploy first, then patch fleet config
		// on top with a precondition built from the FRESHLY promoted digest -
		// never the stale pre-deploy one.
		promoted, attempts, committed, deployRuns, failed, err := deployWithRetry(
			cfg, d.Slug, spec, entry.Visibility, declaredProject(entry.Config), opt,
			&resultWarningWriter{Writer: out, result: &res}, d.ServerDigest, marker,
		)
		res.attempts = attempts
		res.attemptsDetail = failed
		if err != nil {
			if recovered, ok := concurrentRecovery(err, statusUnchanged, attempts); ok {
				return recovered
			}
			state := mutationNone
			if committed {
				state = mutationPartial
			} else if recoveryBefore != nil {
				state = recoveryFailureMutation(err)
			}
			return failDeploy(err, attempts, state)
		}
		res.mutation = mutationPartial
		promotedPolicyDigest = promoted
		if ffErr := resolveDeployRuns(cfg, d.Slug, deployRuns, opt, &res, out); ffErr != nil {
			return fail(ffErr, attempts)
		}
		ifD, ifM := precondPtrs(opt, promoted, marker)
		// d.ConfigDrift was computed before the deploy, which has since written
		// the new bundle's [app] values. Converge against the post-deploy state:
		// only keys that differ now are sent, so a value the deploy already set
		// correctly is not re-sent (a redundant replicas key is rejected on a
		// tier-placed app and a redundant worker key cycles the pool again).
		if _, err := convergeDeclaredConfig(cfg, d.Slug, entry, ifD, ifM, opt, &resultWarningWriter{Writer: out, result: &res}); err != nil {
			res.failureKind = failureConfigReassertFailed
			return fail(fmt.Errorf("source updated but declared config was not fully applied: %w", err), attempts)
		}
		return finish(statusUpdated, attempts)
	}

	res.failureKind = failureInvalidAction
	return fail(fmt.Errorf("unknown fleet action %q", d.Action), 0)
}

// fleetCapacityError preserves structured admission evidence through either wire protocol.
type fleetCapacityError struct {
	msg        string
	retryable  bool
	retryAfter time.Duration
}

func (e *fleetCapacityError) Error() string { return e.msg }

// Old servers have no transient flag. Recognize only the measured-pressure
// refusal; accounting and unknown capacity errors still fail fast.
func legacyPressureRefusal(message string) bool {
	return strings.HasPrefix(message, "working version preserved: CPU: ") && strings.Contains(message, "cores available; need ")
}

func onlyCapacityFailures(failed []attemptOutcome) bool {
	if len(failed) == 0 {
		return false
	}
	for _, attempt := range failed {
		if attempt.Kind != deployfail.Capacity {
			return false
		}
	}
	return true
}
