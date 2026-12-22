package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
)

var envKeyRegex = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// newEnvCmd builds a fresh env command tree each time it is called.
// Using a factory avoids flag-state leakage between tests when the package-level
// cobra command variables are reused across multiple cmd.Execute() calls.
func newEnvCmd() *cobra.Command {
	envCmd := &cobra.Command{Use: "env", Short: "Manage app environment variables"}

	var setFlags struct {
		secret  bool
		stdin   bool
		restart bool
	}

	envSetCmd := &cobra.Command{
		Use:   "set <slug> KEY=VALUE|KEY",
		Short: "Set an environment variable for an app",
		Args:  cobra.ExactArgs(2),
	}
	envSetCmd.Flags().BoolVar(&setFlags.secret, "secret", false, "Mark value as a secret (encrypted at rest, write-only)")
	envSetCmd.Flags().BoolVar(&setFlags.stdin, "stdin", false, "Read value from stdin (bare KEY arg required)")
	envSetCmd.Flags().BoolVar(&setFlags.restart, "restart", false, "Restart the app after saving")
	envSetCmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug := args[0]
		keyArg := args[1]

		var key, value string
		if idx := strings.IndexByte(keyArg, '='); idx >= 0 {
			key = keyArg[:idx]
			value = keyArg[idx+1:]
		} else {
			if !setFlags.stdin {
				return fmt.Errorf("provide KEY=VALUE or KEY with --stdin")
			}
			key = keyArg
			raw, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}
			value = strings.TrimRight(string(raw), "\r\n")
		}

		if !envKeyRegex.MatchString(key) {
			return fmt.Errorf("env var keys must be uppercase letters, digits and underscores (e.g. FOO_BAR); %q is invalid", key)
		}

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		bodyBytes, err := json.Marshal(map[string]any{"value": value, "secret": setFlags.secret})
		if err != nil {
			return fmt.Errorf("marshal body: %w", err)
		}

		envURL := cfg.Host + "/api/apps/" + slug + "/env/" + key

		// Write the env var. The response carries changed:true/false so we can
		// skip the restart side effect when the value was already set to this
		// exact value.
		req, err := http.NewRequest("PUT", envURL, bytes.NewReader(bodyBytes))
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

		respBody, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			return httpError(cfg.Token, "set env", resp, respBody)
		}

		// Decode the response to check whether the value was actually new.
		var result map[string]any
		changed := true // default to changed if we cannot parse the response
		if json.Unmarshal(respBody, &result) == nil {
			if v, ok := result["changed"].(bool); ok {
				changed = v
			}
		}

		if !changed {
			// This call changed nothing, so it restarts nothing: re-running a
			// provisioning script must not drop sessions. restart_required
			// describes this call and is false; the key is present in both
			// outcomes to give "env set" one stable JSON shape.
			if setFlags.restart {
				printRestartSkipped(cmd, slug)
			}
			return renderAction(cmd, "unchanged",
				map[string]any{"slug": slug, "key": key, "restart_required": false},
				fmt.Sprintf("%s: %s unchanged", slug, key))
		}

		// Value changed. If the caller requested a restart, hit the restart
		// environment application endpoint directly. Re-PUTing the env var would trigger changed=false
		// (the value is now identical to what we just stored) and skip the
		// restart inside maybeRestartForChange.
		restartRequired := false
		if setFlags.restart {
			restartReq, err := http.NewRequest("POST",
				cfg.Host+"/api/apps/"+slug+"/env/apply", nil)
			if err != nil {
				return fmt.Errorf("build restart request: %w", err)
			}
			restartReq.Header.Set("Authorization", authHeader(cfg.Token))
			restartResp, err := httpClient.Do(restartReq)
			if err != nil {
				return fmt.Errorf("env var saved, but restart failed (retry with `shinyhub apps restart %s`): %w", slug, err)
			}
			defer restartResp.Body.Close()
			if restartResp.StatusCode >= 400 {
				restartBody, _ := io.ReadAll(restartResp.Body)
				return fmt.Errorf("env var saved, but restart failed (retry with `shinyhub apps restart %s`): %w", slug,
					httpError(cfg.Token, "restart", restartResp, restartBody))
			}
		} else if rr, _ := result["restart_required"].(bool); rr {
			// The running app keeps serving the old value until it is cycled.
			// Make the stale-config trap visible instead of silently leaving it.
			restartRequired = true
			printRestartNudge(cmd, slug)
		}

		return renderAction(cmd, "set",
			map[string]any{"slug": slug, "key": key, "restart_required": restartRequired},
			fmt.Sprintf("%s: set %s", slug, key))
	}

	lsF := &listFlags{}

	envLsCmd := &cobra.Command{
		Use:     "ls <slug>",
		Aliases: []string{"list"},
		Short:   "List environment variables for an app",
		Args:    cobra.ExactArgs(1),
	}
	addListFlags(envLsCmd, lsF)
	envLsCmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug := args[0]

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		vars, total, err := getPaginatedList(cfg, "list env", "/api/apps/"+slug+"/env", lsF)
		if err != nil {
			return err
		}

		return renderServerList(cmd, lsF, vars, total, nil, func(w io.Writer, items []map[string]any) {
			t := newTable("KEY", "VALUE")
			for _, v := range items {
				value := fmt.Sprintf("%v", v["value"])
				secret, _ := v["secret"].(bool)
				set, _ := v["set"].(bool)
				// A masked or empty value is a statement about the value, not the
				// value itself, so it is dimmed to read as such.
				switch {
				case secret:
					t.row(txt(v["key"]), dimTxt("••••••"))
				case set && value == "":
					t.row(txt(v["key"]), dimTxt("(empty)"))
				default:
					t.row(txt(v["key"]), txt(value))
				}
			}
			t.render(w)
		})
	}

	var rmFlags struct {
		restart bool
	}

	envRmCmd := &cobra.Command{
		Use:     "rm <slug> KEY",
		Short:   "Remove an environment variable from an app",
		Aliases: []string{"delete"},
		Args:    cobra.ExactArgs(2),
	}
	envRmCmd.Flags().BoolVar(&rmFlags.restart, "restart", false, "Restart the app after deleting")
	envRmCmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug := args[0]
		key := args[1]

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		rawURL := cfg.Host + "/api/apps/" + slug + "/env/" + key
		if rmFlags.restart {
			rawURL += "?restart=true"
		}

		req, err := http.NewRequest("DELETE", rawURL, nil)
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
			return httpError(cfg.Token, "remove env", resp, out)
		}

		data := map[string]any{"slug": slug, "key": key}
		if !rmFlags.restart && resp.Header.Get("X-Shinyhub-Restart-Required") == "true" {
			// The running app keeps the removed variable in its environment until
			// it is cycled; surface that instead of leaving it silent.
			data["restart_required"] = true
			printRestartNudge(cmd, slug)
		}

		return renderAction(cmd, "removed", data,
			fmt.Sprintf("%s: removed %s", slug, key))
	}

	envCmd.AddCommand(envSetCmd, envLsCmd, envRmCmd, newEnvApplyCmd())
	return envCmd
}

// printRestartNudge tells the user a running app must be restarted for an env
// change to take effect, written to stderr so it never pollutes JSON output.
// It names only `apps restart`: the change is already saved, and repeating the
// env command with --restart finds nothing to change and so restarts nothing.
func printRestartNudge(cmd *cobra.Command, slug string) {
	fmt.Fprintf(cmd.ErrOrStderr(),
		"Note: restart %s for this to take effect - shinyhub apps restart %s\n",
		slug, slug)
}

// printRestartSkipped explains why --restart did nothing. The app may still run
// with older values, for example when the restart after an earlier save failed.
func printRestartSkipped(cmd *cobra.Command, slug string) {
	fmt.Fprintf(cmd.ErrOrStderr(),
		"Note: nothing changed, so %s was not restarted. If it still runs with older values: shinyhub apps restart %s\n",
		slug, slug)
}
