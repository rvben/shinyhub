package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rvben/shinyhub/internal/deployfail"
	"github.com/rvben/shinyhub/internal/entitlementpolicy"
	"github.com/rvben/shinyhub/internal/fleet"
)

// applyStatus is the terminal per-app outcome of a convergence run.
type applyStatus string

const (
	statusCreated   applyStatus = "created"
	statusUpdated   applyStatus = "updated"
	statusDeleted   applyStatus = "deleted"
	statusUnchanged applyStatus = "unchanged"
	statusAdopted   applyStatus = "adopted"
	statusSkipped   applyStatus = "skipped"  // adopt w/o --adopt, prune w/o --prune, degraded prune
	statusConflict  applyStatus = "conflict" // precondition 409
	statusFailed    applyStatus = "failed"   // deterministic failure, or transient error after retries
)

// applyMutationState says what the CLI can prove about remote mutation for one
// resource, independently of whether convergence finished successfully.
// Partial and unknown are deliberately distinct from failed: a post-deploy
// config failure can leave useful work committed, while a precondition conflict
// can prove that nothing changed.
type applyMutationState string

const (
	mutationNone      applyMutationState = "none"
	mutationCommitted applyMutationState = "committed"
	mutationPartial   applyMutationState = "partial"
	mutationUnknown   applyMutationState = "unknown"
)

// applyResult is one app's outcome. note carries a short human reason for
// skipped / self-healed states; err carries the failure/conflict cause.
// deployRuns holds the per-schedule deploy_trigger outcomes for this deploy.
type applyResult struct {
	slug     string
	action   fleet.Action
	status   applyStatus
	mutation applyMutationState
	attempts int
	duration time.Duration
	err      error
	// failureKind is a stable machine classification for non-deploy convergence
	// failures such as schedule gates. Deploy failures continue to use the
	// deploy attempt's deployfail.Kind.
	failureKind string
	note        string
	pruneHeld   bool // a requested deletion that waits for the declared apps
	deployRuns  []deployRunOutcome
	// scheduleRefreshes separates explicit freshness recovery from deploy work.
	scheduleRefreshes []scheduleRefreshOutcome
	// warmGate records level checks on apps whose bundle was not registered by
	// this apply. These are not deploy-triggered runs: they describe pre-existing state.
	warmGate []scheduleGateOutcome
	// freshnessGate records failures of the opt-in all-enabled-schedules
	// freshness/provenance check. Like warmGate, it describes state and never
	// dispatches work.
	freshnessGate []scheduleGateOutcome
	// scheduleLogs identifies the schedule-run logs relevant to warm failures.
	// The identity remains even when fetching the tail fails, so the report can
	// still print the exact diagnostic command.
	scheduleLogs []scheduleFailureLog
	// warmRestarted records the opt-in post-deploy-triggered run replica cycle.
	warmRestarted bool
	// warmDeadline is the one per-app budget shared by fresh deploy-triggered run waits and
	// the final level check (including joining an overlapping active run).
	warmDeadline time.Time
	// logTail holds the failing app's last process-log lines, populated only
	// when a deploy-bearing action fails (e.g. the app crashed on startup), so
	// the operator sees the cause without a second round-trip to the host.
	logTail      []string
	logTailScope string
	// warnings carries structured copies of operator-facing deploy advisories.
	// They are still printed live, but JSON callers must not have to scrape
	// stderr to discover skipped hooks, inert settings, or a kept-stopped app.
	warnings []string
	// attemptsDetail holds one record per FAILED deploy attempt (empty when the
	// first attempt succeeded). It is populated even on a retried-then-succeeded
	// deploy so the operator can see why an earlier attempt failed.
	attemptsDetail []attemptOutcome
	// deployFailed is true only when the deploy step itself failed (not a
	// post-deploy config patch / ownership stamp / deploy-triggered run failure). The
	// top-level failure_kind is emitted only when this is set, so a post-deploy
	// failure never inherits a deploy attempt's kind.
	deployFailed bool
}

func resultMutationState(r applyResult) applyMutationState {
	if r.mutation != "" {
		return r.mutation
	}
	switch r.status {
	case statusCreated, statusUpdated, statusDeleted, statusAdopted:
		return mutationCommitted
	case statusUnchanged, statusSkipped, statusConflict:
		return mutationNone
	case statusFailed:
		return mutationUnknown
	default:
		return mutationUnknown
	}
}

type applyTally struct {
	created, updated, deleted, unchanged, adopted, skipped, failed, conflicts int

	pruneHeld int // included in skipped
}

func tallyResults(res []applyResult) applyTally {
	var t applyTally
	for _, r := range res {
		switch r.status {
		case statusCreated:
			t.created++
		case statusUpdated:
			t.updated++
		case statusDeleted:
			t.deleted++
		case statusUnchanged:
			t.unchanged++
		case statusAdopted:
			t.adopted++
		case statusSkipped:
			t.skipped++
			if r.pruneHeld {
				t.pruneHeld++
			}
		case statusFailed:
			t.failed++
		case statusConflict:
			t.conflicts++
		}
	}
	return t
}

// applyExitCode maps results to (code, reason-in-words). Conflicts (5)
// outrank failures (4) as the numeric code, but when both occur the reason
// enumerates both classes so the operator is never left guessing.
// Skipped prune/adopt candidates are not failures: they do not raise the code.
func applyExitCode(res []applyResult) (int, string) {
	t := tallyResults(res)
	switch {
	case t.failed > 0 && t.conflicts > 0:
		return 5, fmt.Sprintf("PARTIAL - %d failed, %d conflict(s); re-run plan", t.failed, t.conflicts)
	case t.conflicts > 0:
		return 5, fmt.Sprintf("CONFLICTS - %d app(s) changed under us; re-run plan", t.conflicts)
	case t.failed > 0:
		return 4, fmt.Sprintf("PARTIAL - %d failed", t.failed)
	case t.pruneHeld > 0:
		return 0, fmt.Sprintf("OK - %d skipped; %d requested prune(s) wait until every declared app is in place", t.skipped, t.pruneHeld)
	case t.skipped > 0:
		return 0, fmt.Sprintf("OK - %d skipped; convergence not requested for those resources", t.skipped)
	default:
		return 0, "OK - all converged"
	}
}

func applyOutcomeExit(o applyOutcome) (int, string) {
	code, reason := applyExitCode(o.all())
	if o.runError == nil {
		return code, reason
	}
	if code == 0 {
		return 4, "PARTIAL - convergence finished but fleet run completion was not recorded"
	}
	return code, reason + "; fleet run completion was not recorded"
}

// applyExitErr is returned after the apply report (or its JSON envelope) has
// already been written, so the reason is flagged Reported: the RunE wrapper
// must not re-print it as an "error:" line.
func applyExitErr(code int, reason string) error {
	if code == 0 {
		return nil
	}
	return &ExitCodeError{Code: code, Err: fmt.Errorf("%s", reason), Reported: true}
}

func statusGlyph(s styler, r applyResult) string {
	switch r.status {
	case statusFailed, statusConflict:
		return s.glyphFail()
	case statusSkipped:
		if s.ascii {
			return "."
		}
		return "•"
	}
	g, _ := glyphWord(r.action)
	return g
}

// slugColumnWidth sizes the slug column to the longest slug in the run. The
// whole report is in hand before a line is printed, so the width comes from the
// data rather than from a constant that a longer slug silently overflows.
func slugColumnWidth(res []applyResult) int {
	w := 0
	for _, r := range res {
		if n := utf8.RuneCountInString(r.slug); n > w {
			w = n
		}
	}
	return w
}

// renderResultRows prints one line per result plus its attempt/deploy-triggered run
// detail lines. Shared by the projects and apps sections of renderApplyReport
// so both use the same glyph and status-word rules; each section sizes its own
// slug column since projects and apps are never aligned against each other.
func renderResultRows(out io.Writer, s styler, res []applyResult, wSlug int) {
	for _, r := range res {
		statusWord := s.status(string(r.status))
		if r.status == statusFailed {
			if isDowntimeDeferral(r) || resultFailureKind(r) == string(deployfail.Capacity) {
				statusWord = s.yellow("blocked")
			}
			if k := resultFailureKind(r); k != "" {
				statusWord += " " + s.dim("["+string(k)+"]")
			}
		}
		// The slug is the only padded field, and it is never painted, so no
		// escape can enter a column width.
		glyph := statusGlyph(s, r)
		if r.status == statusFailed || r.status == statusConflict {
			glyph = s.red(glyph)
		} else {
			glyph = s.glyphPaint(glyph)
		}
		line := fmt.Sprintf("  %s  %-*s %s", glyph, wSlug, r.slug, statusWord)
		if r.attempts > 1 {
			line += s.dim(fmt.Sprintf(" (attempt %d)", r.attempts))
		}
		if state := resultMutationState(r); state == mutationPartial || state == mutationUnknown {
			line += "  " + s.yellow("mutation "+string(state))
		}
		if r.note != "" {
			line += "  " + s.dim(r.note)
		}
		if r.duration > 0 {
			line += s.dim(fmt.Sprintf("   %s", r.duration.Round(100*time.Millisecond)))
		}
		fmt.Fprintln(out, line)
		for _, a := range r.attemptsDetail {
			fmt.Fprintf(out, "     %s\n", s.dim(fmt.Sprintf("attempt %d: %s", a.Attempt, a.Kind)))
		}
		for _, ff := range r.deployRuns {
			if ff.Status == "" {
				fmt.Fprintf(out, "     %s: deploy-triggered run started (run #%d)\n", ff.Schedule, ff.RunID)
			} else if ff.Status == "skipped_overlap" {
				fmt.Fprintf(out, "     %s: deploy run skipped (already running)\n", ff.Schedule)
			} else {
				fmt.Fprintf(out, "     %s: deploy-triggered run %s\n", ff.Schedule, ff.Status)
			}
		}
		for _, refresh := range r.scheduleRefreshes {
			if refresh.RunID > 0 {
				fmt.Fprintf(out, "     %s: refresh %s run #%d (%s)\n", refresh.Schedule, refresh.Disposition, refresh.RunID, refresh.Status)
			} else {
				fmt.Fprintf(out, "     %s: refresh %s\n", refresh.Schedule, refresh.Disposition)
			}
		}
		for _, gate := range r.warmGate {
			when := "before this apply"
			if gate.Origin == "current_apply" {
				when = "after this apply"
			}
			switch gate.State {
			case "missing":
				fmt.Fprintf(out, "     %s: warm gate unsatisfied %s (schedule missing)\n", gate.Schedule, when)
			default:
				fmt.Fprintf(out, "     %s: warm gate unsatisfied %s (never succeeded", gate.Schedule, when)
				if gate.LastRunStatus != "" {
					fmt.Fprintf(out, "; last run %s", gate.LastRunStatus)
				}
				if gate.LastRunID > 0 {
					fmt.Fprintf(out, " #%d", gate.LastRunID)
				}
				fmt.Fprintln(out, ")")
			}
		}
		for _, gate := range r.freshnessGate {
			if gate.State == "unavailable" {
				fmt.Fprintf(out, "     %s: schedule freshness unavailable from server\n", gate.Schedule)
				continue
			}
			if gate.State == "producer_repair_required" {
				fmt.Fprintf(out, "     %s: producer repair required after an uncertain data write\n", gate.Schedule)
				continue
			}
			if gate.State == "producer_mismatch" {
				fmt.Fprintf(out, "     %s: schedule producer predates or differs from current code\n", gate.Schedule)
				continue
			}
			label := "stale"
			if strings.Contains(gate.State, "producer_repair_required") {
				label = "stale; producer repair required"
			} else if strings.Contains(gate.State, "producer_mismatch") {
				label = "stale; producer mismatch"
			}
			fmt.Fprintf(out, "     %s: schedule verification gate unsatisfied (%s", gate.Schedule, label)
			if gate.Refreshing {
				fmt.Fprint(out, "; refreshing")
			}
			if gate.LastRunStatus != "" {
				fmt.Fprintf(out, "; last run %s", gate.LastRunStatus)
			}
			if gate.LastRunID > 0 {
				fmt.Fprintf(out, " #%d", gate.LastRunID)
			}
			fmt.Fprintln(out, ")")
		}
		if r.warmRestarted {
			fmt.Fprintln(out, "     replicas restarted after bundle data convergence")
		}
	}
}

type applyReportContext struct {
	RunID         string
	FleetID       string
	PlanCommand   string
	ResumeCommand string
}

type applyRecovery struct {
	Strategy    string   `json:"strategy"`
	SafeToRetry bool     `json:"safe_to_retry"`
	Summary     string   `json:"summary"`
	Commands    []string `json:"commands"`
}

func applyRecoveryFor(ctx applyReportContext, results []applyResult) applyRecovery {
	t := tallyResults(results)
	if t.failed == 0 && t.conflicts == 0 {
		if t.skipped > 0 {
			return applyRecovery{
				Strategy: "review_skipped", SafeToRetry: true,
				Summary:  "Some changes were intentionally skipped; review their reasons and re-run with the required flags to converge them.",
				Commands: []string{},
			}
		}
		return applyRecovery{Strategy: "none", SafeToRetry: true, Summary: "all resources converged", Commands: []string{}}
	}
	if t.conflicts > 0 {
		commands := []string{}
		if ctx.PlanCommand != "" {
			commands = append(commands, ctx.PlanCommand)
		}
		if ctx.ResumeCommand != "" {
			commands = append(commands, ctx.ResumeCommand)
		}
		return applyRecovery{
			Strategy: "replan", SafeToRetry: false,
			Summary:  "Remote state changed; review a fresh plan before applying again.",
			Commands: commands,
		}
	}

	safe := true
	for _, r := range results {
		if r.status != statusFailed || !r.deployFailed || !(retryableDeployFailure(finalFailureKind(r)) || finalFailureKind(r) == deployfail.Capacity || isRetiringWait(r)) {
			if r.status == statusFailed {
				safe = false
			}
		}
	}
	strategy := "resume"
	summary := "Re-run apply; current state is recomputed and completed resources become unchanged."
	if !safe {
		strategy = "repair_then_resume"
		summary = "Fix the reported deterministic or post-commit failure, then re-run apply."
	}
	runCommands, notes, fullyGuided := applyRecoveryGuidance(results)
	if len(notes) > 0 {
		if fullyGuided == t.failed {
			// Every failed app is wholly explained by a specific remedy, so the
			// generic repair instruction would name a defect that does not exist.
			// An app carrying even one undiagnosed condition keeps it.
			summary = strings.Join(notes, " ")
		} else {
			summary = summary + " " + strings.Join(notes, " ")
		}
	}
	commands := append([]string{}, runCommands...)
	if ctx.ResumeCommand != "" {
		commands = append(commands, ctx.ResumeCommand)
	}
	return applyRecovery{Strategy: strategy, SafeToRetry: safe, Summary: summary, Commands: commands}
}

// producerRunClears reports whether dispatching the producer is unambiguously
// the remedy for a freshness gate. Only a plainly overdue schedule qualifies:
// a refreshing one already has a run in flight that a second dispatch would
// either duplicate or lose to overlap-skip, and the repair, mismatch and
// unavailable states each need their own diagnosis before any run. Suggesting
// the wrong command costs more than suggesting none.
func producerRunClears(state string) bool { return state == "stale" }

// isDowntimeDeferral reports whether the server declined the deploy to keep the
// working version serving. Nothing changed under the caller, so the remedy is
// the operator's consent to a stop-first deployment, not a repair.
func isDowntimeDeferral(r applyResult) bool {
	return resultFailureKind(r) == string(deployfail.DowntimeRequired)
}

// isRetiringWait reports whether the server declined a deploy because an
// earlier version of the app is still retiring and the refusal left nothing
// changed. Re-running the same command later is then the whole remedy; a
// refusal followed by a failed rollback of this run's own changes is not one,
// and neither is a refusal reached by retrying an upload whose first response
// was lost, because that upload may have promoted the bundle.
func isRetiringWait(r applyResult) bool {
	if resultFailureKind(r) != string(deployfail.GenerationRetiring) || resultMutationState(r) != mutationNone {
		return false
	}
	return len(r.attemptsDetail) == 0 || everyAttemptPreserved(r.attemptsDetail)
}

// applyRecoveryGuidance maps the failure kinds apply refuses to clear by itself
// onto the exact next action each one needs, and reports how many failed apps
// are wholly explained by that guidance. Both gates are deliberate refusals
// rather than defects, so without this they collapse into "re-run apply", which
// changes nothing and fails identically.
//
// Producer runs are emitted as commands because running one is the documented
// remedy and reverses nothing. Downtime consent stays prose: handing over a
// copy-pasteable command that drops live sessions pre-confirms a decision that
// is the operator's, the same reason a recovery command never carries --yes.
func applyRecoveryGuidance(results []applyResult) (commands, notes []string, fullyGuided int) {
	deferred := []string{}
	retiring := []string{}
	stale := []string{}
	for _, r := range results {
		if r.status != statusFailed {
			continue
		}
		// One app can fail several gates at once, in different states. It
		// counts as fully guided only when nothing on it is left undiagnosed;
		// a single coverable gate among others must not vouch for the rest.
		addressed, unresolved := false, false
		var quarantine *appCompatibilityQuarantineError
		if errors.As(r.err, &quarantine) {
			if quarantine.repairCommand != "" {
				commands = append(commands, quarantine.repairCommand)
				if strings.HasPrefix(quarantine.repairCommand, "shinyhub fleet apply ") {
					notes = append(notes, "A corrective deployment is required for "+r.slug+"; producer success alone cannot repair the failed deployment. Replace <fleet.toml> with the original fleet manifest and preserve its environment selection (including --environment if it was explicit). Choose --allow-downtime only if interruption is acceptable.")
				} else {
					notes = append(notes, "A corrective deployment is required for "+r.slug+"; producer success alone cannot repair the failed deployment. Replace <source-dir> with the desired bundle source, include any fleet bundle files, and choose --allow-downtime only if interruption is acceptable. Re-apply after repair succeeds.")
				}
				addressed = true
			} else if quarantine.repairAdvice != "" {
				notes = append(notes, quarantine.repairAdvice)
				unresolved = true
			}
		}
		if isDowntimeDeferral(r) {
			deferred = append(deferred, r.slug)
			addressed = true
		}
		if isRetiringWait(r) {
			retiring = append(retiring, r.slug)
			addressed = true
		}
		for _, gate := range r.freshnessGate {
			if !producerRunClears(gate.State) {
				unresolved = true
				continue
			}
			commands = append(commands, fmt.Sprintf("shinyhub schedule run %s %s", r.slug, gate.Schedule))
			stale = append(stale, r.slug+"/"+gate.Schedule)
			addressed = true
		}
		if addressed && !unresolved {
			fullyGuided++
		}
	}
	if len(deferred) > 0 {
		notes = append(notes, fmt.Sprintf(
			"The update was blocked for %s to preserve the working version: this deployment requires stopping the old version before starting its replacement. Other apps can still deploy; incomplete fleet convergence causes a nonzero exit code. Each refusal names what blocks it. One that passes on its own (the app is in use, a schedule writer is running, a previous version is still draining) clears with a later retry of the same command; if an interruption is acceptable, adding --allow-downtime to the apply command below covers the refusals that ask for it.",
			strings.Join(deferred, ", ")))
	}
	if len(retiring) > 0 {
		notes = append(notes, fmt.Sprintf(
			"The update was not started for %s because an earlier version is still retiring. Nothing was changed and the working version keeps serving. Re-run the apply command below once it has gone; --allow-downtime does not shorten the wait. If the same refusal still returns after the app's drain deadline has passed, check the server log for the earlier version's cleanup before intervening.",
			strings.Join(retiring, ", ")))
	}
	if len(stale) > 0 {
		notes = append(notes, fmt.Sprintf(
			"Refresh %s with the schedule run commands below, wait for success, then re-apply. Alternatively, add --refresh-stale to explicitly refresh overdue enabled schedules and wait during apply (requires server support). Investigate missed recurring runs if data becomes stale again.",
			strings.Join(stale, ", ")))
	}
	return commands, notes, fullyGuided
}

func applyMutationCounts(results []applyResult) (committed, partial, unknown int) {
	for _, r := range results {
		switch resultMutationState(r) {
		case mutationCommitted:
			committed++
		case mutationPartial:
			partial++
		case mutationUnknown:
			unknown++
		}
	}
	return committed, partial, unknown
}

// renderApplyReport prints the final table + summary + exit reason and
// returns the ExitCodeError implied by the results (nil for exit 0). Quiet
// collapses to the summary + result line only. The glyph and the status word
// always carry the signal on their own, so color only weights what is already
// legible: strip it and the report reads identically.
func renderApplyReport(out io.Writer, fleetID string, o applyOutcome, quiet bool) error {
	return renderApplyReportWithContext(out, applyReportContext{FleetID: fleetID}, o, quiet)
}

func renderApplyReportWithContext(out io.Writer, ctx applyReportContext, o applyOutcome, quiet bool) error {
	s := stylerFor(out)
	all := o.all()
	code, reason := applyOutcomeExit(o)
	t := tallyResults(all)
	summary := fmt.Sprintf(
		"Applied: %d created, %d updated, %d deleted, %d unchanged, %d adopted, %d skipped, %d failed, %d conflicts.",
		t.created, t.updated, t.deleted, t.unchanged, t.adopted, t.skipped, t.failed, t.conflicts)

	if quiet {
		fmt.Fprintln(out, summary)
		if o.runError != nil {
			fmt.Fprintf(out, "Fleet run recording: failed: %v\n", o.runError)
		}
		fmt.Fprintf(out, "Result: %s. Exit %d.\n", reason, code)
		return applyExitErr(code, reason)
	}

	header := fmt.Sprintf("shinyhub fleet apply  ·  fleet_id=%s", ctx.FleetID)
	if ctx.RunID != "" {
		header += "  ·  run_id=" + ctx.RunID
	}
	fmt.Fprintf(out, "%s\n\n", header)

	// Omitted entirely when the manifest declares no projects, so existing
	// output stays byte-identical for manifests that do not use the feature.
	if len(o.projects) > 0 {
		fmt.Fprintf(out, "Projects (%d)\n", len(o.projects))
		renderResultRows(out, s, o.projects, slugColumnWidth(o.projects))
		fmt.Fprintln(out)
	}

	if len(o.apps) > 0 {
		fmt.Fprintf(out, "Apps (%d)\n", len(o.apps))
		renderResultRows(out, s, o.apps, slugColumnWidth(o.apps))
	}
	fmt.Fprintf(out, "\n%s\nResult: %s. Exit %d.\n", summary, reason, code)
	if o.runError != nil {
		fmt.Fprintf(out, "  %s: %v\n", s.red("fleet run completion was not recorded"), o.runError)
	}

	// Failures end with the single most useful next command; conflicts point
	// back at plan.
	for _, r := range all {
		switch r.status {
		case statusFailed:
			fmt.Fprintf(out, "  %s: %v\n", s.red(r.slug), r.err)
			for _, scheduleLog := range r.scheduleLogs {
				if len(scheduleLog.Tail) > 0 {
					fmt.Fprintf(out, "    %s\n", s.dim(fmt.Sprintf("last %d lines of %s schedule run #%d:", len(scheduleLog.Tail), scheduleLog.Schedule, scheduleLog.RunID)))
					for _, l := range scheduleLog.Tail {
						fmt.Fprintf(out, "      %s\n", s.dim(l))
					}
				}
				if scheduleLog.FetchError != "" {
					fmt.Fprintf(out, "    %s\n", s.dim("schedule log tail unavailable: "+scheduleLog.FetchError))
				}
				fmt.Fprintf(out, "    %s\n", s.dim(fmt.Sprintf("-> shinyhub schedule logs %s %s --run %d", r.slug, scheduleLog.Schedule, scheduleLog.RunID)))
			}
			if len(r.logTail) > 0 {
				fmt.Fprintf(out, "    %s\n", s.dim(fmt.Sprintf("last %d lines of %s:", len(r.logTail), r.logTailScope)))
				for _, l := range r.logTail {
					fmt.Fprintf(out, "      %s\n", s.dim(l))
				}
			}
			// A deferred deploy never started a process, so its app log says
			// nothing about the refusal. It gets the decision in prose rather
			// than a command, for the same reason the recovery commands never
			// pre-fill the flag that drops live sessions.
			switch {
			case isDiskQuotaError(r.err):
				// The quota error already carries the operator recovery step.
			case resultFailureKind(r) == string(deployfail.Capacity):
				fmt.Fprintln(out, "    working version preserved; retry when CPU pressure clears, or adjust the worker budget if allocated capacity is exhausted")
			case isDowntimeDeferral(r):
				fmt.Fprintf(out, "    %s\n", s.dim("working version still serving; the reason above names the blocker and says whether a later retry or --allow-downtime clears it"))
			case len(r.scheduleRefreshes) > 0:
				fmt.Fprintf(out, "    %s\n", s.dim(fmt.Sprintf("-> shinyhub schedule status %s", r.slug)))
			case len(r.scheduleLogs) == 0 && len(r.warmGate) == 0 && len(r.freshnessGate) == 0:
				fmt.Fprintf(out, "    %s\n", s.dim(fmt.Sprintf("-> shinyhub apps logs %s --tail 200 --system", r.slug)))
			}
		case statusConflict:
			fmt.Fprintf(out, "  %s: %v\n    %s\n", s.red(r.slug), r.err,
				s.dim("-> shinyhub fleet plan   (re-review before re-applying)"))
		}
	}
	if code != 0 {
		recovery := applyRecoveryFor(ctx, all)
		committed, partial, unknown := applyMutationCounts(all)
		fmt.Fprintln(out, "\nRecovery")
		if ctx.RunID != "" {
			fmt.Fprintf(out, "  Run ID: %s (use this to correlate server audit records)\n", ctx.RunID)
		}
		fmt.Fprintf(out, "  Remote mutation: %d committed, %d partial, %d unknown.\n", committed, partial, unknown)
		// Guidance for several apps runs well past a terminal line. Only the
		// prose wraps; a wrapped command is no longer copy-pasteable.
		for _, line := range wrapPlanValue("  ", recovery.Summary, planOutputWidth(out)) {
			fmt.Fprintln(out, line)
		}
		for i, command := range recovery.Commands {
			fmt.Fprintf(out, "  %d. %s\n", i+1, command)
		}
		if recovery.Strategy == "resume" || recovery.Strategy == "repair_then_resume" {
			fmt.Fprintln(out, "  Completed resources are re-read and will not be applied twice.")
		}
	}
	return applyExitErr(code, reason)
}

// JSON envelope: extends the plan envelope (same schema_version) with a
// per-app result and summary exit fields.

type jsonAttempt struct {
	Attempt     int    `json:"attempt"`
	FailureKind string `json:"failure_kind"`
	Error       string `json:"error,omitempty"`
}

type jsonResult struct {
	Status         string               `json:"status"`
	MutationState  string               `json:"mutation_state"`
	Attempts       int                  `json:"attempts"`
	FailureKind    string               `json:"failure_kind,omitempty"`
	AttemptDetails []jsonAttempt        `json:"attempt_details,omitempty"`
	DurationMS     int64                `json:"duration_ms"`
	Error          string               `json:"error,omitempty"`
	Reason         string               `json:"reason,omitempty"`
	Warnings       []string             `json:"warnings,omitempty"`
	LogTail        []string             `json:"log_tail,omitempty"`
	LogTailScope   string               `json:"log_tail_scope,omitempty"`
	ScheduleLogs   []scheduleFailureLog `json:"schedule_logs,omitempty"`
}

// finalFailureKind returns the kind to report at the top level for a failed
// result: the last failed attempt's kind, or Unknown for a non-deploy failure
// (config patch, ownership stamp) that recorded no attempt detail.
func finalFailureKind(r applyResult) deployfail.Kind {
	if n := len(r.attemptsDetail); n > 0 {
		return r.attemptsDetail[n-1].Kind
	}
	return deployfail.Unknown
}

func resultFailureKind(r applyResult) string {
	if r.failureKind != "" {
		return r.failureKind
	}
	if r.deployFailed {
		return string(finalFailureKind(r))
	}
	return ""
}

type applyJSONApp struct {
	Entitlements         *entitlementpolicy.Plan  `json:"entitlements,omitempty"`
	Slug                 string                   `json:"slug"`
	AppURL               string                   `json:"app_url"`
	Action               string                   `json:"action"`
	RecoveryReason       string                   `json:"recovery_reason,omitempty"`
	Owned                bool                     `json:"owned"`
	Digest               jsonDigest               `json:"digest"`
	ConfigDrift          []jsonDriftItem          `json:"config_drift"`
	Unmanaged            []jsonUnmanagedItem      `json:"unmanaged"`
	AdoptRequired        bool                     `json:"adopt_required"`
	AdoptFrom            string                   `json:"adopt_from,omitempty"`
	PruneEligible        bool                     `json:"prune_eligible"`
	Result               *jsonResult              `json:"result,omitempty"`
	DeployRuns           []deployRunOutcome       `json:"deploy_runs,omitempty"`
	ScheduleRefreshes    []scheduleRefreshOutcome `json:"schedule_refreshes,omitempty"`
	WarmGate             []scheduleGateOutcome    `json:"warm_gate,omitempty"`
	ScheduleVerification []scheduleGateOutcome    `json:"schedule_verification,omitempty"`
	WarmRestarted        bool                     `json:"warm_restarted,omitempty"`
}

// applyJSONProject is a project row in the apply JSON envelope: display
// metadata plus its convergence result. It carries no digest, adopt or prune
// fields - a project has none of those - which is why it is not applyJSONApp.
type applyJSONProject struct {
	Slug   string          `json:"slug"`
	Action string          `json:"action"`
	Drift  []jsonDriftItem `json:"drift"`
	Result *jsonResult     `json:"result,omitempty"`
}

type applyJSONEnvelope struct {
	SchemaVersion     int                `json:"schema_version"`
	RunID             string             `json:"run_id,omitempty"`
	Status            string             `json:"status"`
	FleetID           string             `json:"fleet_id"`
	Server            string             `json:"server"`
	GeneratedAt       string             `json:"generated_at"`
	BundleFiles       []jsonBundleFile   `json:"bundle_files"`
	Projects          []applyJSONProject `json:"projects"`
	Apps              []applyJSONApp     `json:"apps"`
	Summary           jsonSummary        `json:"summary"`
	Recovery          applyRecovery      `json:"recovery"`
	RunRecordingError string             `json:"run_recording_error,omitempty"`
}

// resultToJSON maps one applyResult onto the shared jsonResult shape used by
// both apps and projects.
func resultToJSON(r applyResult) *jsonResult {
	jr := &jsonResult{
		Status:        string(r.status),
		MutationState: string(resultMutationState(r)),
		Attempts:      r.attempts,
		DurationMS:    r.duration.Milliseconds(),
		LogTail:       r.logTail,
		LogTailScope:  r.logTailScope,
		ScheduleLogs:  r.scheduleLogs,
		Reason:        r.note,
		Warnings:      r.warnings,
	}
	if r.err != nil {
		jr.Error = r.err.Error()
	}
	for _, a := range r.attemptsDetail {
		jr.AttemptDetails = append(jr.AttemptDetails, jsonAttempt{
			Attempt: a.Attempt, FailureKind: string(a.Kind), Error: a.Err,
		})
	}
	if r.status == statusFailed {
		jr.FailureKind = resultFailureKind(r)
	}
	return jr
}

func writeFleetApplyJSON(out io.Writer, m *fleet.Manifest, host string, diff []fleet.AppDiff, projects []fleet.ProjectDiff, o applyOutcome, code int, reason string) error {
	return writeFleetApplyJSONWithContext(out, applyReportContext{FleetID: m.FleetID}, m, host, diff, projects, o, code, reason)
}

func writeFleetApplyJSONWithContext(out io.Writer, ctx applyReportContext, m *fleet.Manifest, host string, diff []fleet.AppDiff, projects []fleet.ProjectDiff, o applyOutcome, code int, reason string) error {
	bySlug := make(map[string]applyResult, len(o.apps))
	for _, r := range o.apps {
		bySlug[r.slug] = r
	}
	sorted := append([]fleet.AppDiff(nil), diff...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Slug < sorted[j].Slug })

	apps := make([]applyJSONApp, 0, len(sorted))
	for _, d := range sorted {
		drift := make([]jsonDriftItem, 0, len(d.ConfigDrift))
		for _, c := range d.ConfigDrift {
			drift = append(drift, jsonDriftItem{Key: c.Key, Server: c.Server, Desired: c.Desired})
		}
		unmanaged := make([]jsonUnmanagedItem, 0, len(d.Unmanaged))
		for _, u := range d.Unmanaged {
			unmanaged = append(unmanaged, jsonUnmanagedItem{Key: u.Key, Server: u.Server, Default: u.Default})
		}
		aj := applyJSONApp{
			Slug: d.Slug, AppURL: host + "/app/" + d.Slug + "/", Action: fleetReportedAction(d), Entitlements: fleetEntitlementPlan(d), Owned: d.Owned,
			RecoveryReason: d.RecoveryReason,
			Digest:         jsonDigest{Local: d.LocalDigest, Server: d.ServerDigest},
			ConfigDrift:    drift,
			Unmanaged:      unmanaged,
			AdoptRequired:  d.AdoptRequired, AdoptFrom: d.AdoptFrom, PruneEligible: d.PruneEligible,
		}
		if r, ok := bySlug[d.Slug]; ok {
			aj.Result = resultToJSON(r)
			aj.DeployRuns = r.deployRuns
			aj.ScheduleRefreshes = r.scheduleRefreshes
			aj.WarmGate = r.warmGate
			aj.ScheduleVerification = r.freshnessGate
			aj.WarmRestarted = r.warmRestarted
		}
		apps = append(apps, aj)
	}

	projectsBySlug := make(map[string]applyResult, len(o.projects))
	for _, r := range o.projects {
		projectsBySlug[r.slug] = r
	}
	sortedProjects := append([]fleet.ProjectDiff(nil), projects...)
	sort.Slice(sortedProjects, func(i, j int) bool { return sortedProjects[i].Slug < sortedProjects[j].Slug })

	jsonProjects := make([]applyJSONProject, 0, len(sortedProjects))
	for _, d := range sortedProjects {
		drift := make([]jsonDriftItem, 0, len(d.Drift))
		for _, c := range d.Drift {
			drift = append(drift, jsonDriftItem{Key: c.Key, Server: c.Server, Desired: c.Desired})
		}
		pj := applyJSONProject{Slug: d.Slug, Action: string(d.Action), Drift: drift}
		if r, ok := projectsBySlug[d.Slug]; ok {
			pj.Result = resultToJSON(r)
		}
		jsonProjects = append(jsonProjects, pj)
	}

	t := tallyResults(o.all())
	env := applyJSONEnvelope{
		SchemaVersion: fleetPlanSchemaVersion,
		RunID:         ctx.RunID,
		Status:        applyRunStatus(code, t),
		FleetID:       m.FleetID,
		Server:        host,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		BundleFiles:   jsonBundleFilesFromManifest(m, diff),
		Projects:      jsonProjects,
		Apps:          apps,
		Summary: jsonSummary{
			Counts: map[string]int{
				"created": t.created, "updated": t.updated, "deleted": t.deleted,
				"unchanged": t.unchanged, "adopted": t.adopted, "skipped": t.skipped,
				"failed": t.failed, "conflicts": t.conflicts,
			},
			ExitCode:   code,
			ExitReason: reason,
		},
		Recovery: applyRecoveryFor(ctx, o.all()),
	}
	if o.runError != nil {
		env.RunRecordingError = o.runError.Error()
	}
	b, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal apply json: %w", err)
	}
	_, err = out.Write(append(b, '\n'))
	return err
}

func applyRunStatus(code int, tally applyTally) string {
	switch code {
	case 0:
		if tally.skipped > 0 {
			return "skipped"
		}
		return "converged"
	case 5:
		return "conflict"
	default:
		return "partial"
	}
}
