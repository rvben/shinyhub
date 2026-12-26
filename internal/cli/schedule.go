package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mattn/go-shellwords"
	"github.com/spf13/cobra"
)

// newScheduleCmd builds a fresh schedule command tree each time it is called.
func newScheduleCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "schedule", Short: "Manage scheduled jobs for an app"}
	cmd.AddCommand(
		newScheduleLsCmd(),
		newScheduleAddCmd(),
		newScheduleUpdateCmd(),
		newScheduleRmCmd(),
		newScheduleEnableCmd(),
		newScheduleDisableCmd(),
		newScheduleCancelCmd(),
		newScheduleRunCmd(),
		newScheduleRetryConvergenceCmd(),
		newScheduleRunsCmd(),
		newScheduleLogsCmd(),
		newScheduleStatusCmd(),
	)
	return cmd
}

func newScheduleRetryConvergenceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "retry-convergence <slug> <name>",
		Short: "Retry a failed deploy-triggered producer run",
		Args:  cobra.ExactArgs(2),
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug, name := args[0], args[1]
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		id, err := lookupScheduleID(cfg, slug, name)
		if err != nil {
			return err
		}
		url := fmt.Sprintf("%s/api/apps/%s/schedules/%d/convergence/retry", cfg.Host, slug, id)
		req, err := http.NewRequest(http.MethodPost, url, nil)
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", authHeader(cfg.Token))
		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			return httpError(cfg.Token, "retry schedule convergence", resp, body)
		}
		var result struct {
			Status  string `json:"status"`
			RunID   *int64 `json:"run_id"`
			Warning string `json:"warning"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return fmt.Errorf("decode retry response: %w", err)
		}
		data := map[string]any{"slug": slug, "name": name, "status": result.Status, "run_id": result.RunID}
		if result.Warning != "" {
			data["warning"] = result.Warning
			fmt.Fprintln(cmd.ErrOrStderr(), "Warning: "+result.Warning)
		}
		return renderAction(cmd, result.Status, data,
			fmt.Sprintf("%s: schedule %q convergence retry %s", slug, name, result.Status))
	}
	return cmd
}

// scheduleDTO mirrors the server's JSON representation of a schedule.
type scheduleDTO struct {
	ManagedBy               string                  `json:"managed_by"`
	Retired                 bool                    `json:"retired"`
	ID                      int64                   `json:"id"`
	Name                    string                  `json:"name"`
	CronExpr                string                  `json:"cron_expr"`
	Command                 []string                `json:"command"`
	Enabled                 bool                    `json:"enabled"`
	TimeoutSeconds          int                     `json:"timeout_seconds"`
	OverlapPolicy           string                  `json:"overlap_policy"`
	MissedPolicy            string                  `json:"missed_policy"`
	DeployTrigger           string                  `json:"deploy_trigger"`
	OnSuccess               string                  `json:"on_success"`
	MinRollIntervalSeconds  int                     `json:"min_roll_interval_seconds"`
	RollFallback            string                  `json:"roll_fallback"`
	MaxDeferAgeSeconds      int                     `json:"max_defer_age_seconds"`
	OnFailure               string                  `json:"on_failure"`
	Timezone                *string                 `json:"timezone"`
	EffectiveTimezone       string                  `json:"effective_timezone"`
	TimezoneInherited       bool                    `json:"timezone_inherited"`
	DSTAdvisory             *string                 `json:"dst_advisory"`
	RollFeasibilityAdvisory *string                 `json:"roll_feasibility_advisory"`
	Convergence             *scheduleConvergenceDTO `json:"convergence"`
	LastRunID               *int64                  `json:"last_run_id"`
	LastRunAt               *string                 `json:"last_run_at"`
	LastRunStatus           *string                 `json:"last_run_status"`
	LastSuccessAt           *string                 `json:"last_success_at"`
	Stale                   *bool                   `json:"stale"`
	Refreshing              *bool                   `json:"refreshing"`
	ActiveRunID             *int64                  `json:"active_run_id"`
	ActiveRunContentDigest  string                  `json:"active_run_content_digest"`
	CurrentDeploymentID     *int64                  `json:"current_deployment_id"`
	CurrentAppVersion       string                  `json:"current_app_version"`
	CurrentContentDigest    string                  `json:"current_content_digest"`
	ProducerDeploymentID    *int64                  `json:"producer_deployment_id"`
	ProducerAppVersion      string                  `json:"producer_app_version"`
	ProducerContentDigest   string                  `json:"producer_content_digest"`
	DeployTriggerSatisfied  *bool                   `json:"deploy_trigger_satisfied"`
	ProducerRepairRequired  *bool                   `json:"producer_repair_required"`
	DataRefresh             string                  `json:"data_refresh"`
	ProducerFingerprint     string                  `json:"producer_fingerprint"`
	ProducerPublishedAt     *string                 `json:"producer_published_at"`
	ConvergenceObligationID *int64                  `json:"convergence_obligation_id"`
	ConvergenceStatus       string                  `json:"convergence_status"`
	ConvergenceRunID        *int64                  `json:"convergence_run_id"`
	ConvergenceError        string                  `json:"convergence_error"`
	FreshnessError          string                  `json:"freshness_error"`
	Warning                 string                  `json:"warning,omitempty"`
}

type scheduleConvergenceDTO struct {
	ScheduleID   int64  `json:"schedule_id"`
	Schedule     string `json:"schedule"`
	ObligationID int64  `json:"obligation_id"`
	Status       string `json:"status"`
	RunID        *int64 `json:"run_id"`
	Prestart     bool   `json:"prestart,omitempty"`
}

func printScheduleAdvisories(out io.Writer, schedule scheduleDTO) {
	if schedule.Warning != "" {
		fmt.Fprintln(out, "Warning: "+schedule.Warning)
	}
	if schedule.DSTAdvisory != nil && *schedule.DSTAdvisory != "" {
		fmt.Fprintln(out, "Warning: "+*schedule.DSTAdvisory)
	}
	if schedule.RollFeasibilityAdvisory != nil && *schedule.RollFeasibilityAdvisory != "" {
		fmt.Fprintln(out, "Warning: "+*schedule.RollFeasibilityAdvisory)
	}
}

// lookupScheduleID resolves a schedule name to its numeric ID by listing all
// schedules for the app and returning the ID of the first match.
func lookupScheduleID(cfg *cliConfig, slug, name string) (int64, error) {
	s, err := lookupSchedule(cfg, slug, name)
	if err != nil {
		return 0, err
	}
	return s.ID, nil
}

// requireScheduleDeployConvergence prevents a newer CLI from silently sending
// deploy_trigger to a server that predates the field and would ignore it. Keep
// this check before every schedule mutation that depends on the field.
func requireScheduleDeployConvergence(cfg *cliConfig, policy string) error {
	info, err := probeServer(cfg)
	if err != nil {
		return fmt.Errorf("cannot verify server support for --deploy-trigger=%s before changing the schedule (no schedule was changed; upgrade the ShinyHub server if it is older): %w",
			policy, err)
	}
	if info.Capabilities.ScheduleDeployConvergence {
		return nil
	}
	return validationErr(
		fmt.Sprintf("server %s does not support --deploy-trigger=%s; upgrade the ShinyHub server before retrying (no schedule was changed)",
			displayVersion(info.Version), policy),
		"Upgrade the ShinyHub server to a release that advertises schedule_deploy_convergence, then retry the command.",
	)
}

// requireScheduleOnFailure keeps --on-failure from reaching a server that
// predates the field, so the outcome is a clear upgrade instruction and never
// a schedule whose failures mean something other than what was asked.
func requireScheduleOnFailure(cfg *cliConfig, policy string) error {
	info, err := probeServer(cfg)
	if err != nil {
		return fmt.Errorf("cannot verify server support for --on-failure=%s before changing the schedule (no schedule was changed; upgrade the ShinyHub server if it is older): %w",
			policy, err)
	}
	if info.Capabilities.ScheduleOnFailure {
		return nil
	}
	return validationErr(
		fmt.Sprintf("server %s does not support --on-failure=%s; upgrade the ShinyHub server before retrying (no schedule was changed)",
			displayVersion(info.Version), policy),
		"Upgrade the ShinyHub server to a release that advertises schedule_on_failure, then retry the command.",
	)
}

// lookupSchedule resolves a schedule by name to its full DTO so callers can read
// fields beyond the ID (e.g. Enabled, to note a manual trigger of a disabled job).
func lookupSchedule(cfg *cliConfig, slug, name string) (scheduleDTO, error) {
	schedules, err := listSchedules(cfg, slug)
	if err != nil {
		return scheduleDTO{}, err
	}
	for _, s := range schedules {
		if s.Name == name {
			return s, nil
		}
	}
	return scheduleDTO{}, notFoundErr(
		fmt.Sprintf("schedule %q not found for app %q", name, slug),
		fmt.Sprintf("run `shinyhub schedule list %s` to see the schedules this app has", slug))
}

// listSchedules fetches all schedules for the given app slug.
func listSchedules(cfg *cliConfig, slug string) ([]scheduleDTO, error) {
	return listSchedulesContext(context.Background(), cfg, slug)
}

func listSchedulesContext(ctx context.Context, cfg *cliConfig, slug string) ([]scheduleDTO, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", cfg.Host+"/api/apps/"+slug+"/schedules", nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(resp.Body)
		return nil, httpError(cfg.Token, "list schedules", resp, out)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	// The server returns the standard {items,...} list envelope. This helper
	// wants the full set (name resolution), so it does not paginate; it tolerates
	// a bare array too so it stays robust across server versions.
	var env struct {
		Items []scheduleDTO `json:"items"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Items != nil {
		return env.Items, nil
	}
	var bare []scheduleDTO
	if err := json.Unmarshal(body, &bare); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return bare, nil
}

func newScheduleLsCmd() *cobra.Command {
	f := &listFlags{}
	lsCmd := &cobra.Command{
		Use:     "ls <slug>",
		Short:   "List scheduled jobs for an app",
		Aliases: []string{"list"},
		Args:    cobra.ExactArgs(1),
	}
	addListFlags(lsCmd, f)
	lsCmd.RunE = func(cmd *cobra.Command, args []string) error {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		items, total, err := getPaginatedList(cfg, "list schedules", "/api/apps/"+args[0]+"/schedules", f)
		if err != nil {
			return err
		}

		return renderServerList(cmd, f, items, total, nil, func(w io.Writer, rendered []map[string]any) {
			if len(rendered) == 0 {
				fmt.Fprintln(w, "No schedules.")
				return
			}
			t := newTable("ID", "NAME", "CRON", "ENABLED", "AFTER SUCCESS", "ACTIVATION", "DATA", "LAST RUN", "AGE", "STALE", "COMMAND").alignRight(0)
			for _, item := range rendered {
				// A disabled schedule is dimmed: it is still listed, but it is not
				// going to run, and that is the thing worth seeing at a glance.
				enabled := txt("true")
				if b, ok := item["enabled"].(bool); ok && !b {
					enabled = dimTxt("false")
				}
				if retired, _ := item["retired"].(bool); retired {
					enabled = dimTxt("retired")
				}
				tzDisplay := fmt.Sprintf("%v", item["effective_timezone"])
				if inherited, ok := item["timezone_inherited"].(bool); ok && inherited {
					tzDisplay += " (inherited)"
				}
				// Age is time since last SUCCESS, matching `schedule status`: a
				// schedule failing every night is not fresh just because it ran.
				age := dimTxt("-")
				if item["last_success_age_s"] != nil {
					age = txt(humanizeAgeSeconds(item["last_success_age_s"]))
				}
				stale := dimTxt("-")
				if msg, ok := item["freshness_error"].(string); ok && msg != "" {
					stale = alertTxt("unknown")
				} else if b, ok := item["stale"].(bool); ok && b {
					stale = alertTxt("yes")
				}
				action := strOrDash(item["on_success"])
				if seconds, ok := item["min_roll_interval_seconds"].(float64); ok && seconds > 0 {
					action += " / " + (time.Duration(seconds) * time.Second).String()
				}
				activation := "-"
				if latest, ok := item["latest_activation"].(map[string]any); ok {
					activation = strOrDash(latest["status"])
				}
				dataState := scheduleDataState(item)
				t.row(dimTxt(item["id"]), txt(item["name"]), txt(item["cron_expr"]),
					enabled, txt(action), statusTxt(activation), dataState, statusTxt(strOrDash(item["last_run_status"])),
					age, stale, txt(scheduleCommandLine(item["command"])))
			}
			t.render(w)
		})
	}
	return lsCmd
}

// scheduleCommandLine renders a schedule's argument list as one line of text,
// quoted so that the arguments can be told apart. Characters that a terminal
// would act on instead of showing are written as escapes.
func scheduleCommandLine(command any) string {
	args, _ := command.([]any)
	words := make([]string, len(args))
	for i, arg := range args {
		words[i] = shellQuote(fmt.Sprint(arg))
	}
	var line strings.Builder
	for _, r := range strings.Join(words, " ") {
		if unicode.IsPrint(r) {
			line.WriteRune(r)
			continue
		}
		escaped := strconv.QuoteRuneToASCII(r)
		line.WriteString(escaped[1 : len(escaped)-1])
	}
	return line.String()
}

func newScheduleAddCmd() *cobra.Command {
	var flags struct {
		name            string
		cron            string
		cmd             string
		cmdJSON         string
		timeout         int
		overlap         string
		missed          string
		deployTrigger   string
		disabled        bool
		ifNotExists     bool
		timezone        string
		follow          bool
		onSuccess       string
		minRollInterval time.Duration
		rollFallback    string
		onFailure       string
		maxDeferAge     time.Duration
	}

	addCmd := &cobra.Command{
		Use:   "add <slug>",
		Short: "Add a scheduled job to an app",
		Args:  cobra.ExactArgs(1),
	}
	addCmd.Flags().StringVar(&flags.name, "name", "", "Schedule name (required)")
	addCmd.Flags().StringVar(&flags.cron, "cron", "", "Cron expression, e.g. '0 * * * *' (required)")
	addCmd.Flags().StringVar(&flags.cmd, "cmd", "", "Command as a shell string, e.g. 'python run.py --flag x'")
	addCmd.Flags().StringVar(&flags.cmdJSON, "cmd-json", "", `Command as a JSON array, e.g. '["python","run.py"]'`)
	addCmd.Flags().IntVar(&flags.timeout, "timeout", 3600, "Timeout in seconds (1..86400)")
	addCmd.Flags().StringVar(&flags.overlap, "overlap", "skip", "Overlap policy: skip|queue|concurrent")
	addCmd.Flags().StringVar(&flags.missed, "missed", "skip", "Missed-run policy: skip|run_once")
	addCmd.Flags().BoolVar(&flags.disabled, "disabled", false, "Create the schedule in disabled state")
	addCmd.Flags().BoolVar(&flags.ifNotExists, "if-not-exists", false, "Exit silently if a same-named schedule already exists; a retired one never runs and is an error")
	addCmd.Flags().StringVar(&flags.timezone, "timezone", "", "IANA timezone for this schedule (e.g. Europe/Amsterdam); empty inherits server default")
	addCmd.Flags().StringVar(&flags.deployTrigger, "deploy-trigger", "never", "Run on deploy: never|first_deploy|bundle_change")
	addCmd.Flags().BoolVar(&flags.follow, "follow", false, "Stream a deploy-triggered run's logs until it finishes")
	addCmd.Flags().StringVar(&flags.onSuccess, "on-success", "none", "After a successful run: none|roll")
	addCmd.Flags().DurationVar(&flags.minRollInterval, "min-roll-interval", 0, "Minimum interval between successful replica rolls (for example 1h)")
	addCmd.Flags().StringVar(&flags.rollFallback, "roll-fallback", "defer", "When a roll surge does not fit: defer|restart")
	addCmd.Flags().DurationVar(&flags.maxDeferAge, "max-defer-age", 0, "Fail a capacity-deferred activation after this age (0 retries indefinitely)")
	addCmd.Flags().StringVar(&flags.onFailure, "on-failure", "quarantine", "When a data-publishing run fails: quarantine (stop the app until a run succeeds) | keep_serving (the producer publishes atomically; keep serving the earlier data, also to an app that starts during a run)")
	_ = addCmd.MarkFlagRequired("name")
	_ = addCmd.MarkFlagRequired("cron")

	addCmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug := args[0]

		// Validate the output format at command start. When --follow is set the
		// log stream is the primary data (streaming), so NDJSON is accepted and
		// -o json is rejected. When not following, this is a document command.
		// We resolve early only to catch invalid -o values before any network
		// call; the resolved format is re-derived at emit time (see below).
		if _, err := resolveFormat(false, flags.follow); err != nil {
			return err
		}

		minRollSeconds, err := wholeSeconds("--min-roll-interval", flags.minRollInterval)
		if err != nil {
			return err
		}
		maxDeferSeconds, err := wholeSeconds("--max-defer-age", flags.maxDeferAge)
		if err != nil {
			return err
		}

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		var command []string
		switch {
		case flags.cmd != "" && flags.cmdJSON != "":
			return validationErr("specify exactly one of --cmd or --cmd-json",
				"pass --cmd \"<command>\" for a shell command, or --cmd-json for an argv array")
		case flags.cmd != "":
			command, err = shellwords.Parse(flags.cmd)
			if err != nil {
				return validationErr(fmt.Sprintf("parse --cmd: %v", err),
					"--cmd takes one shell command line, e.g. --cmd \"Rscript job.R\"; use --cmd-json for arguments that contain quotes")
			}
		case flags.cmdJSON != "":
			if err := json.Unmarshal([]byte(flags.cmdJSON), &command); err != nil {
				return validationErr(fmt.Sprintf("parse --cmd-json: %v", err), "--cmd-json takes a JSON array of arguments, e.g. [\"Rscript\",\"job.R\"]")
			}
		default:
			return validationErr("one of --cmd or --cmd-json is required", "pass --cmd \"<command>\" for a shell command, or --cmd-json for an argv array")
		}
		if strings.TrimSpace(flags.deployTrigger) != "never" {
			if err := requireScheduleDeployConvergence(cfg, flags.deployTrigger); err != nil {
				return err
			}
		}

		enabled := !flags.disabled
		payload := map[string]any{
			"name":                      flags.name,
			"cron_expr":                 flags.cron,
			"command":                   command,
			"enabled":                   enabled,
			"timeout_seconds":           flags.timeout,
			"overlap_policy":            flags.overlap,
			"missed_policy":             flags.missed,
			"timezone":                  flags.timezone,
			"deploy_trigger":            flags.deployTrigger,
			"on_success":                flags.onSuccess,
			"min_roll_interval_seconds": minRollSeconds,
			"roll_fallback":             flags.rollFallback,
			"max_defer_age_seconds":     maxDeferSeconds,
		}
		// Sent only when asked for, so the command keeps working against a
		// server that predates the field.
		if cmd.Flags().Changed("on-failure") {
			if err := requireScheduleOnFailure(cfg, flags.onFailure); err != nil {
				return err
			}
			payload["on_failure"] = flags.onFailure
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}

		req, err := http.NewRequest("POST", cfg.Host+"/api/apps/"+slug+"/schedules", bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", authHeader(cfg.Token))
		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusConflict && flags.ifNotExists {
			schedules, err := listSchedules(cfg, slug)
			if err != nil {
				return fmt.Errorf("check the existing schedule %q: %w", flags.name, err)
			}
			for _, existing := range schedules {
				if existing.Name != flags.name {
					continue
				}
				if existing.Retired {
					return retiredScheduleErr(slug, flags.name)
				}
				return nil
			}
		}
		if resp.StatusCode >= 400 {
			return httpError(cfg.Token, "create schedule", resp, out)
		}

		// A 200 (as opposed to 201) means the schedule already existed with the
		// exact same configuration; the repeat is a no-op.
		if resp.StatusCode == http.StatusOK {
			var existing scheduleDTO
			if json.Unmarshal(out, &existing) == nil {
				printScheduleAdvisories(cmd.ErrOrStderr(), existing)
				fields := map[string]any{"slug": slug, "name": existing.Name, "id": existing.ID}
				if existing.Warning != "" {
					fields["warning"] = existing.Warning
				}
				prose := fmt.Sprintf("schedule %q already exists with identical config (id %d)", existing.Name, existing.ID)
				if existing.Convergence != nil {
					fields["convergence_status"] = existing.Convergence.Status
					fields["convergence_obligation_id"] = existing.Convergence.ObligationID
					if existing.Convergence.RunID != nil {
						fields["convergence_run_id"] = *existing.Convergence.RunID
					}
					prose += fmt.Sprintf("; deploy convergence %s", existing.Convergence.Status)
				}
				return renderAction(cmd, "unchanged",
					fields, prose)
			}
			return renderAction(cmd, "unchanged",
				map[string]any{"slug": slug, "name": flags.name},
				fmt.Sprintf("schedule %q already exists with identical config", flags.name))
		}

		var created scheduleDTO
		if err := json.Unmarshal(out, &created); err == nil {
			printScheduleAdvisories(cmd.ErrOrStderr(), created)
			fields := map[string]any{"slug": slug, "name": created.Name, "id": created.ID}
			if created.Warning != "" {
				fields["warning"] = created.Warning
			}
			prose := fmt.Sprintf("created schedule %q (id %d)", created.Name, created.ID)
			if created.Convergence != nil {
				fields["convergence_status"] = created.Convergence.Status
				fields["convergence_obligation_id"] = created.Convergence.ObligationID
				if created.Convergence.RunID != nil {
					fields["convergence_run_id"] = *created.Convergence.RunID
					prose += fmt.Sprintf("\ndeploy convergence %s (run #%d)", created.Convergence.Status, *created.Convergence.RunID)
				} else {
					prose += fmt.Sprintf("\ndeploy convergence %s", created.Convergence.Status)
				}
			}
			if flags.follow && created.Convergence != nil && created.Convergence.Status == "running" && created.Convergence.RunID != nil {
				// In follow mode the run's log stream is the primary data on
				// stdout; its format was resolved as streaming at command start.
				// Route the creation acknowledgment to stderr so it does not
				// interleave with the NDJSON log objects.
				fmt.Fprintf(cmd.ErrOrStderr(), "created schedule %q (id %d), following run #%d\n",
					created.Name, created.ID, *created.Convergence.RunID)
				if err := streamRunLogs(cfg, slug, created.ID, *created.Convergence.RunID, true, cmd); err != nil {
					return err
				}
				return runFinalExitError(cfg, slug, created.ID, *created.Convergence.RunID)
			}
			// Non-follow path: the creation envelope is a single document.
			// Re-resolve as non-streaming so -o json is honoured and NDJSON
			// resolvedFormat set for the follow path is replaced with the
			// correct document format.
			if err := renderAction(cmd, "created", fields, prose); err != nil {
				return err
			}
		} else {
			if err := renderAction(cmd, "created",
				map[string]any{"slug": slug, "name": flags.name},
				fmt.Sprintf("%s: schedule %q created", slug, flags.name)); err != nil {
				return err
			}
		}
		return nil
	}
	return addCmd
}

// wholeSeconds converts a duration flag to the whole seconds the server stores.
// A fraction would be dropped, and less than a second would become 0, which
// turns the setting off.
func wholeSeconds(flag string, d time.Duration) (int64, error) {
	if d%time.Second != 0 {
		return 0, validationErr(fmt.Sprintf("%s %s is not a whole number of seconds", flag, d),
			"use a value such as 30s, 15m or 1h")
	}
	return int64(d / time.Second), nil
}

// retiredScheduleErr reports that the only schedule called name is retired. It
// keeps the name and its history but never runs, and only a deploy that
// declares the name again can revive it.
func retiredScheduleErr(slug, name string) error {
	return &ExitCodeError{Code: 5, Kind: KindConflict, Err: &hintedMsgError{
		msg: fmt.Sprintf("schedule %q of app %q exists but is retired: it never runs, and nothing was created", name, slug),
		hint: fmt.Sprintf("declare %q in shinyhub.toml and deploy to revive it with its run history, or run `shinyhub schedule rm %s %s` to delete it and its history and then add it again",
			name, slug, shellQuote(name)),
	}}
}

func newScheduleUpdateCmd() *cobra.Command {
	var flags struct {
		cron            string
		cmd             string
		cmdJSON         string
		timeout         int
		overlap         string
		missed          string
		deployTrigger   string
		enabled         bool
		timezone        string
		clearTZ         bool
		onSuccess       string
		minRollInterval time.Duration
		rollFallback    string
		onFailure       string
		maxDeferAge     time.Duration
	}

	updateCmd := &cobra.Command{
		Use:   "update <slug> <name>",
		Short: "Update an existing scheduled job in place (preserves run history)",
		Long: `Update a scheduled job without deleting and recreating it.

Only the flags you supply are changed; every other field keeps its stored
value. This preserves the schedule's run history, which a delete+recreate would
discard via ON DELETE CASCADE.

Timezone is tri-state:
  (flag omitted)        leave the per-schedule timezone unchanged
  --timezone <zone>     set an explicit IANA zone (e.g. Europe/Amsterdam)
  --clear-timezone      clear it so the schedule inherits the server default`,
		Args: cobra.ExactArgs(2),
	}
	updateCmd.Flags().StringVar(&flags.cron, "cron", "", "Cron expression, e.g. '0 * * * *'")
	updateCmd.Flags().StringVar(&flags.cmd, "cmd", "", "Command as a shell string, e.g. 'python run.py --flag x'")
	updateCmd.Flags().StringVar(&flags.cmdJSON, "cmd-json", "", `Command as a JSON array, e.g. '["python","run.py"]'`)
	updateCmd.Flags().IntVar(&flags.timeout, "timeout", 0, "Timeout in seconds (1..86400)")
	updateCmd.Flags().StringVar(&flags.overlap, "overlap", "", "Overlap policy: skip|queue|concurrent")
	updateCmd.Flags().StringVar(&flags.missed, "missed", "", "Missed-run policy: skip|run_once")
	updateCmd.Flags().StringVar(&flags.deployTrigger, "deploy-trigger", "", "Run on deploy: never|first_deploy|bundle_change")
	updateCmd.Flags().BoolVar(&flags.enabled, "enabled", true, "Enabled state (use --enabled=false to disable)")
	updateCmd.Flags().StringVar(&flags.timezone, "timezone", "", "Set the per-schedule IANA timezone")
	updateCmd.Flags().BoolVar(&flags.clearTZ, "clear-timezone", false, "Clear the per-schedule timezone (inherit server default)")
	updateCmd.Flags().StringVar(&flags.onSuccess, "on-success", "", "After a successful run: none|roll")
	updateCmd.Flags().DurationVar(&flags.minRollInterval, "min-roll-interval", 0, "Minimum interval between successful replica rolls")
	updateCmd.Flags().StringVar(&flags.rollFallback, "roll-fallback", "", "When a roll surge does not fit: defer|restart")
	updateCmd.Flags().DurationVar(&flags.maxDeferAge, "max-defer-age", 0, "Fail a capacity-deferred activation after this age (0 retries indefinitely)")
	updateCmd.Flags().StringVar(&flags.onFailure, "on-failure", "", "When a data-publishing run fails: quarantine|keep_serving")

	updateCmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug, name := args[0], args[1]

		changed := cmd.Flags().Changed
		if changed("cmd") && changed("cmd-json") {
			return validationErr("specify at most one of --cmd or --cmd-json",
				"pass --cmd \"<command>\" for a shell command, or --cmd-json for an argv array")
		}
		if changed("timezone") && flags.clearTZ {
			return validationErr("specify at most one of --timezone or --clear-timezone",
				"pass --timezone <IANA name> to set one, or --clear-timezone to fall back to the server timezone")
		}

		payload := map[string]any{}
		if changed("cron") {
			payload["cron_expr"] = flags.cron
		}
		switch {
		case changed("cmd"):
			command, err := shellwords.Parse(flags.cmd)
			if err != nil {
				return validationErr(fmt.Sprintf("parse --cmd: %v", err),
					"--cmd takes one shell command line, e.g. --cmd \"Rscript job.R\"; use --cmd-json for arguments that contain quotes")
			}
			payload["command"] = command
		case changed("cmd-json"):
			var command []string
			if err := json.Unmarshal([]byte(flags.cmdJSON), &command); err != nil {
				return validationErr(fmt.Sprintf("parse --cmd-json: %v", err),
					"--cmd-json takes a JSON array of arguments, e.g. [\"Rscript\",\"job.R\"]")
			}
			payload["command"] = command
		}
		if changed("timeout") {
			payload["timeout_seconds"] = flags.timeout
		}
		if changed("overlap") {
			payload["overlap_policy"] = flags.overlap
		}
		if changed("missed") {
			payload["missed_policy"] = flags.missed
		}
		if changed("deploy-trigger") {
			payload["deploy_trigger"] = flags.deployTrigger
		}
		if changed("enabled") {
			payload["enabled"] = flags.enabled
		}
		if changed("on-success") {
			payload["on_success"] = flags.onSuccess
			if !changed("min-roll-interval") && strings.TrimSpace(flags.onSuccess) == "none" {
				payload["min_roll_interval_seconds"] = 0
				payload["roll_fallback"] = "defer"
				payload["max_defer_age_seconds"] = 0
			}
		}
		if changed("min-roll-interval") {
			seconds, err := wholeSeconds("--min-roll-interval", flags.minRollInterval)
			if err != nil {
				return err
			}
			payload["min_roll_interval_seconds"] = seconds
		}
		if changed("roll-fallback") {
			payload["roll_fallback"] = flags.rollFallback
		}
		if changed("max-defer-age") {
			seconds, err := wholeSeconds("--max-defer-age", flags.maxDeferAge)
			if err != nil {
				return err
			}
			payload["max_defer_age_seconds"] = seconds
		}
		if changed("on-failure") {
			payload["on_failure"] = flags.onFailure
		}
		switch {
		case flags.clearTZ:
			payload["timezone"] = nil
		case changed("timezone"):
			payload["timezone"] = flags.timezone
		}

		if len(payload) == 0 {
			return validationErr("nothing to update: supply at least one field flag",
				"see `shinyhub schedule update --help` for the fields this command can change")
		}

		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		if changed("on-failure") {
			if err := requireScheduleOnFailure(cfg, flags.onFailure); err != nil {
				return err
			}
		}
		if changed("deploy-trigger") {
			if err := requireScheduleDeployConvergence(cfg, flags.deployTrigger); err != nil {
				return err
			}
		}

		id, err := lookupScheduleID(cfg, slug, name)
		if err != nil {
			return err
		}

		body, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}

		url := fmt.Sprintf("%s/api/apps/%s/schedules/%d", cfg.Host, slug, id)
		req, err := http.NewRequest("PATCH", url, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", authHeader(cfg.Token))
		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			return httpError(cfg.Token, "update schedule", resp, out)
		}
		var updated scheduleDTO
		if json.Unmarshal(out, &updated) == nil {
			printScheduleAdvisories(cmd.ErrOrStderr(), updated)
		}
		fields := map[string]any{"slug": slug, "name": name}
		if updated.Warning != "" {
			fields["warning"] = updated.Warning
		}
		prose := fmt.Sprintf("%s: updated schedule %q", slug, name)
		if updated.Convergence != nil {
			fields["convergence_status"] = updated.Convergence.Status
			fields["convergence_obligation_id"] = updated.Convergence.ObligationID
			if updated.Convergence.RunID != nil {
				fields["convergence_run_id"] = *updated.Convergence.RunID
			}
			prose += fmt.Sprintf("; deploy convergence %s", updated.Convergence.Status)
		}
		return renderAction(cmd, "updated",
			fields, prose)
	}
	return updateCmd
}

func newScheduleRmCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm <slug> <name>",
		Short:   "Remove a scheduled job from an app",
		Aliases: []string{"delete"},
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			slug, name := args[0], args[1]

			cfg, err := loadConfig()
			if err != nil {
				return err
			}

			id, err := lookupScheduleID(cfg, slug, name)
			if err != nil {
				return err
			}

			url := fmt.Sprintf("%s/api/apps/%s/schedules/%d", cfg.Host, slug, id)
			req, err := http.NewRequest("DELETE", url, nil)
			if err != nil {
				return fmt.Errorf("build request: %w", err)
			}
			req.Header.Set("Authorization", authHeader(cfg.Token))

			resp, err := httpClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()

			if resp.StatusCode >= 400 {
				out, _ := io.ReadAll(resp.Body)
				return httpError(cfg.Token, "remove schedule", resp, out)
			}

			return renderAction(cmd, "removed",
				map[string]any{"slug": slug, "name": name},
				fmt.Sprintf("%s: removed schedule %q", slug, name))
		},
	}
}

func newScheduleEnableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "enable <slug> <name>",
		Short: "Enable a scheduled job",
		Args:  cobra.ExactArgs(2),
		RunE:  patchScheduleEnabled(true),
	}
}

func newScheduleDisableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "disable <slug> <name>",
		Short: "Disable a scheduled job",
		Args:  cobra.ExactArgs(2),
		RunE:  patchScheduleEnabled(false),
	}
}

func newScheduleCancelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <slug> <name>",
		Short: "Cancel a queued serving-data activation",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			slug, name := args[0], args[1]
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			id, err := lookupScheduleID(cfg, slug, name)
			if err != nil {
				return err
			}
			url := fmt.Sprintf("%s/api/apps/%s/schedules/%d/activation/cancel", cfg.Host, slug, id)
			req, err := http.NewRequest(http.MethodPost, url, nil)
			if err != nil {
				return fmt.Errorf("build request: %w", err)
			}
			req.Header.Set("Authorization", authHeader(cfg.Token))
			resp, err := httpClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 400 {
				out, _ := io.ReadAll(resp.Body)
				return httpError(cfg.Token, "cancel schedule activation", resp, out)
			}
			var activation struct {
				ID               int64 `json:"id"`
				TargetGeneration int64 `json:"target_generation"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&activation); err != nil {
				return fmt.Errorf("decode cancelled activation: %w", err)
			}
			return renderAction(cmd, "cancelled", map[string]any{
				"slug": slug, "name": name, "activation_id": activation.ID,
				"target_generation": activation.TargetGeneration,
			}, fmt.Sprintf("%s: cancelled queued activation for schedule %q", slug, name))
		},
	}
}

func patchScheduleEnabled(enabled bool) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		slug, name := args[0], args[1]

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		id, err := lookupScheduleID(cfg, slug, name)
		if err != nil {
			return err
		}

		body, _ := json.Marshal(map[string]bool{"enabled": enabled})
		url := fmt.Sprintf("%s/api/apps/%s/schedules/%d", cfg.Host, slug, id)
		req, err := http.NewRequest("PATCH", url, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", authHeader(cfg.Token))
		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			return httpError(cfg.Token, "update schedule state", resp, out)
		}
		var updated scheduleDTO
		if err := json.Unmarshal(out, &updated); err != nil {
			return fmt.Errorf("decode schedule state response: %w", err)
		}
		printScheduleAdvisories(cmd.ErrOrStderr(), updated)

		state := "enabled"
		if !enabled {
			state = "disabled"
		}
		fields := map[string]any{"slug": slug, "name": name}
		if updated.Warning != "" {
			fields["warning"] = updated.Warning
		}
		prose := fmt.Sprintf("%s: schedule %q %s", slug, name, state)
		if updated.Convergence != nil {
			fields["convergence_status"] = updated.Convergence.Status
			fields["convergence_obligation_id"] = updated.Convergence.ObligationID
			if updated.Convergence.RunID != nil {
				fields["convergence_run_id"] = *updated.Convergence.RunID
			}
			prose += fmt.Sprintf("; deploy convergence %s", updated.Convergence.Status)
		}
		return renderAction(cmd, state, fields, prose)
	}
}

func newScheduleRunCmd() *cobra.Command {
	var follow bool
	var local bool
	f := &localScheduleFlags{}

	runCmd := &cobra.Command{
		Use:   "run <slug> <name> | run --local <name> [dir] | run --local --all-schedules [dir]",
		Short: "Trigger a scheduled job immediately",
		Args: func(cmd *cobra.Command, args []string) error {
			if local && f.allSchedules {
				return cobra.MaximumNArgs(1)(cmd, args)
			}
			if local {
				return cobra.RangeArgs(1, 2)(cmd, args)
			}
			return cobra.ExactArgs(2)(cmd, args)
		},
	}
	configureLocalScheduleFlags(runCmd, f, &local)
	runCmd.Flags().BoolVar(&follow, "follow", false, "Stream logs after triggering")

	runCmd.RunE = func(cmd *cobra.Command, args []string) error {
		if local {
			if cmd.Flags().Changed("follow") {
				return validationErr("--follow applies only to remote runs", "local output always streams")
			}
			return runLocalSchedule(cmd, args, f)
		}
		if changed := changedDevFlags(cmd, localScheduleFlagNames); len(changed) > 0 {
			return validationErr(strings.Join(changed, ", ")+" require --local", "add --local to run without a server")
		}
		slug, name := args[0], args[1]

		// Resolve format once at command start: streaming=true when following
		// (the log stream is the data), non-streaming when not following
		// (a single action envelope is emitted). This ensures -o ndjson is
		// rejected on the non-follow path and accepted only on the follow path.
		if _, err := resolveFormat(false, follow); err != nil {
			return err
		}

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		sched, err := lookupSchedule(cfg, slug, name)
		if err != nil {
			return err
		}
		id := sched.ID

		url := fmt.Sprintf("%s/api/apps/%s/schedules/%d/run", cfg.Host, slug, id)
		req, err := http.NewRequest("POST", url, nil)
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", authHeader(cfg.Token))

		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			return httpError(cfg.Token, "run schedule", resp, out)
		}

		// Only report the disabled-schedule override after the server accepted
		// the run, so a failed trigger never reads as if it proceeded.
		if !sched.Enabled {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"note: schedule %q is disabled; manual trigger proceeded anyway\n", name)
		}

		if !follow {
			return renderAction(cmd, "started",
				map[string]any{"slug": slug, "name": name},
				fmt.Sprintf("%s: schedule %q started", slug, name))
		}

		// Follow the exact run that was just admitted, using the run_id from
		// the trigger response. Re-querying the latest run would race a
		// concurrent cron tick and could attach to (and report the exit code
		// of) a different run.
		var started struct {
			RunID int64 `json:"run_id"`
		}
		if err := json.Unmarshal(out, &started); err != nil {
			return fmt.Errorf("decode run response: %w", err)
		}
		if started.RunID == 0 {
			return fmt.Errorf("server did not return a run_id to follow")
		}

		if err := streamRunLogs(cfg, slug, id, started.RunID, true, cmd); err != nil {
			return err
		}
		return runFinalExitError(cfg, slug, id, started.RunID)
	}
	return runCmd
}

func newScheduleLogsCmd() *cobra.Command {
	var runID int64
	var follow bool

	logsCmd := &cobra.Command{
		Use:   "logs <slug> <name>",
		Short: "Stream logs for a schedule run",
		Args:  cobra.ExactArgs(2),
	}
	logsCmd.Flags().Int64Var(&runID, "run", 0, "Run ID (default: latest)")
	logsCmd.Flags().BoolVar(&follow, "follow", false, "Follow until the run finishes")

	logsCmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug, name := args[0], args[1]

		if _, err := resolveFormat(false, true); err != nil {
			return err
		}

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		schedID, err := lookupScheduleID(cfg, slug, name)
		if err != nil {
			return err
		}

		if runID == 0 {
			// Fetch the latest run.
			runsURL := fmt.Sprintf("%s/api/apps/%s/schedules/%d/runs?limit=1", cfg.Host, slug, schedID)
			runsReq, err := http.NewRequest("GET", runsURL, nil)
			if err != nil {
				return fmt.Errorf("build runs request: %w", err)
			}
			runsReq.Header.Set("Authorization", authHeader(cfg.Token))

			runsResp, err := httpClient.Do(runsReq)
			if err != nil {
				return fmt.Errorf("fetch runs: %w", err)
			}
			defer runsResp.Body.Close()
			runsBody, _ := io.ReadAll(runsResp.Body)
			if runsResp.StatusCode >= 400 {
				return httpError(cfg.Token, "fetch runs", runsResp, runsBody)
			}

			// The server returns the standard {items,...} list envelope; tolerate a
			// bare array for resilience across versions.
			type runIDItem struct {
				ID int64 `json:"id"`
			}
			var runsEnv struct {
				Items []runIDItem `json:"items"`
			}
			var runs []runIDItem
			if err := json.Unmarshal(runsBody, &runsEnv); err == nil && runsEnv.Items != nil {
				runs = runsEnv.Items
			} else if err := json.Unmarshal(runsBody, &runs); err != nil {
				return fmt.Errorf("decode runs: %w", err)
			}
			if len(runs) == 0 {
				return notFoundErr(
					fmt.Sprintf("no runs found for schedule %q", name),
					"the schedule has not run yet; trigger one with `shinyhub schedule run "+slug+" "+name+"`")
			}
			runID = runs[0].ID
		}

		if err := streamRunLogs(cfg, slug, schedID, runID, follow, cmd); err != nil {
			return err
		}
		// When following to completion, exit with the run's final status so
		// `schedule logs --follow` is usable as a wait-and-check in scripts.
		if follow {
			return runFinalExitError(cfg, slug, schedID, runID)
		}
		return nil
	}
	return logsCmd
}

// streamRunLogs streams (or dumps) logs for a specific schedule run.
// follow=true keeps the connection open until the run finishes; follow=false
// asks the server to send the buffered log and close.
//
// The server returns plain text for follow=false and an SSE event stream for
// follow=true. When the response is an event stream the CLI unwraps the
// "data: " framing and drops heartbeat comments and blank separator lines so
// the user only ever sees raw log content.
func streamRunLogs(cfg *cliConfig, slug string, schedID, runID int64, follow bool, cmd *cobra.Command) error {
	url := fmt.Sprintf("%s/api/apps/%s/schedules/%d/runs/%d/logs?follow=%t", cfg.Host, slug, schedID, runID, follow)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))
	if follow {
		req.Header.Set("Accept", "text/event-stream")
	}

	// Use the untimed client: streaming log connections have no deadline.
	resp, err := streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(resp.Body)
		return httpError(cfg.Token, "stream schedule logs", resp, out)
	}

	// Schedule run logs are not replica-scoped, so omit the "replica" key.
	sw := newStreamWriter(cmd.OutOrStdout(), currentFormat(), nil)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return eachEventLine(resp.Body, sw.WriteLine)
	}
	return eachLine(resp.Body, sw.WriteLine)
}

func newScheduleStatusCmd() *cobra.Command {
	f := &listFlags{}
	cmd := &cobra.Command{
		Use:   "status [<slug>]",
		Short: "Show data-freshness for scheduled jobs across the fleet",
		Args:  cobra.MaximumNArgs(1),
	}
	addListFlags(cmd, f)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		path := "/api/fleet/schedules/status"
		if len(args) == 1 {
			path += "?slug=" + neturl.QueryEscape(args[0])
		}
		items, total, err := getPaginatedList(cfg, "schedule status", path, f)
		if err != nil {
			return err
		}
		return renderServerList(cmd, f, items, total, nil, func(w io.Writer, rows []map[string]any) {
			if len(rows) == 0 {
				fmt.Fprintln(w, "No schedules.")
				return
			}
			t := newTable("APP", "SCHEDULE", "DATA", "LAST RUN", "LAST SUCCESS", "AGE", "STALE", "REFRESHING")
			for _, r := range rows {
				lastSuccess := dimTxt("never")
				age := dimTxt("-")
				if r["last_success_at"] != nil {
					lastSuccess = txt(r["last_success_at"])
					if r["last_success_age_s"] != nil {
						age = txt(humanizeAgeSeconds(r["last_success_age_s"]))
					}
				}
				// A stale schedule is the reason to read this table at all, so the
				// "yes" is the one thing in the row allowed to shout.
				stale := dimTxt("-")
				if msg, ok := r["freshness_error"].(string); ok && msg != "" {
					stale = alertTxt("unknown")
				} else if b, ok := r["stale"].(bool); ok && b {
					stale = alertTxt("yes")
				}
				refreshing := dimTxt("-")
				if b, ok := r["refreshing"].(bool); ok && b {
					refreshing = txt("yes")
				}
				dataState := scheduleDataState(r)
				t.row(txt(r["slug"]), txt(r["schedule"]),
					dataState, statusTxt(strOrDash(r["last_run_status"])), lastSuccess, age, stale, refreshing)
			}
			t.render(w)
		})
	}
	return cmd
}

// scheduleDataState renders the DATA cell of the schedule tables: whether the
// data this schedule publishes is in a state the app may serve.
func scheduleDataState(item map[string]any) cell {
	if repair, ok := item["producer_repair_required"].(bool); ok && repair {
		return alertTxt("repair")
	}
	tracked := false
	if trigger, _ := item["deploy_trigger"].(string); trigger != "" && trigger != "never" {
		// An unmet deploy obligation means no data for this bundle exists yet,
		// so there is no earlier data to fall back on.
		if satisfied, ok := item["deploy_trigger_satisfied"].(bool); !ok || !satisfied {
			return alertTxt("needs run")
		}
		tracked = true
	}
	// A failed refresh that requires no repair leaves the app on the data of an
	// earlier run, which would otherwise read as "ready".
	if refresh, _ := item["data_refresh"].(string); refresh == "failed" {
		return alertTxt("previous")
	}
	if tracked {
		return txt("ready")
	}
	return dimTxt("-")
}

// strOrDash renders an empty/absent string field as a dash.
func strOrDash(v any) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return "-"
}

// humanizeAgeSeconds renders a JSON number of seconds as a compact age (e.g.
// "2h", "3d"). JSON numbers decode to float64.
func humanizeAgeSeconds(v any) string {
	secs, ok := v.(float64)
	if !ok {
		return "-"
	}
	d := time.Duration(secs) * time.Second
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours())/24)
	}
}

// scheduleRunResult is the subset of a schedule run's JSON used to derive an
// honest CLI exit code after following a run to completion.
type scheduleRunResult struct {
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
}

// runFinalExitError fetches the run's final state and returns an ExitCodeError
// when the run did not succeed. A run is successful when it succeeded outright
// or was skipped by the overlap policy; any other terminal state (failed,
// timed_out, cancelled) is surfaced as a non-zero exit so scripted callers and
// CI can detect failures. The exit code mirrors the scheduled command's own
// exit code when available, falling back to 1.
func runFinalExitError(cfg *cliConfig, slug string, schedID, runID int64) error {
	url := fmt.Sprintf("%s/api/apps/%s/schedules/%d/runs/%d", cfg.Host, slug, schedID, runID)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return fmt.Errorf("build run-status request: %w", err)
	}
	req.Header.Set("Authorization", authHeader(cfg.Token))

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch run status: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		out, _ := io.ReadAll(resp.Body)
		return httpError(cfg.Token, "fetch run status", resp, out)
	}

	var run scheduleRunResult
	if err := json.NewDecoder(resp.Body).Decode(&run); err != nil {
		return fmt.Errorf("decode run status: %w", err)
	}

	switch run.Status {
	case "succeeded", "skipped_overlap":
		return nil
	}
	// Mirror the command's own exit code when the run recorded one; an
	// interrupted run (null exit_code) or a recorded 0 on a non-success status
	// falls back to 1 so scripted callers still see a failure.
	code := 1
	if run.ExitCode != nil && *run.ExitCode != 0 {
		code = *run.ExitCode
	}
	return &ExitCodeError{Code: code, Kind: KindJobFailed, Err: fmt.Errorf("run %s", run.Status)}
}
