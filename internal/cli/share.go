package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"
)

// newShareCmd builds a fresh share command tree each time it is called.
func newShareCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "share", Short: "Manage shared-data mounts between apps"}
	cmd.AddCommand(newShareLsCmd(), newShareAddCmd(), newShareRmCmd(), newShareConsumersCmd(), newShareRevokeCmd())
	return cmd
}

// sharedDataDTO mirrors the server's JSON representation of a shared-data mount.
type sharedDataDTO struct {
	SourceSlug string `json:"source_slug"`
	SourceID   int64  `json:"source_id"`
	// Warning is set by the server on grant under the native runtime, where the
	// read-only mount is a convention only (writes through the symlink are not
	// blocked). Empty under the Docker runtime.
	Warning string `json:"warning,omitempty"`
}

func newShareLsCmd() *cobra.Command {
	f := &listFlags{}
	cmd := &cobra.Command{
		Use:     "ls <slug>",
		Short:   "List shared-data mounts for an app",
		Aliases: []string{"list"},
		Args:    cobra.ExactArgs(1),
	}
	addListFlags(cmd, f)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug := args[0]

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		mounts, total, err := getPaginatedList(cfg, "list shared-data", "/api/apps/"+slug+"/shared-data", f)
		if err != nil {
			return err
		}

		return renderServerList(cmd, f, mounts, total, nil, func(w io.Writer, items []map[string]any) {
			if len(items) == 0 {
				fmt.Fprintln(w, "No shared-data mounts.")
				return
			}
			t := newTable("SOURCE SLUG", "SOURCE ID").alignRight(1)
			for _, m := range items {
				t.row(txt(m["source_slug"]), dimTxt(m["source_id"]))
			}
			t.render(w)
		})
	}
	return cmd
}

func newShareAddCmd() *cobra.Command {
	var from string

	addCmd := &cobra.Command{
		Use:   "add <slug>",
		Short: "Mount the data dir of an app you manage into another",
		Args:  cobra.ExactArgs(1),
	}
	addCmd.Flags().StringVar(&from, "from", "", "Source app slug whose data dir to mount (required)")
	_ = addCmd.MarkFlagRequired("from")

	addCmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug := args[0]

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		body, err := json.Marshal(map[string]string{"source_slug": from})
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}

		req, err := http.NewRequest("POST", cfg.Host+"/api/apps/"+slug+"/shared-data", bytes.NewReader(body))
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
			return httpError(cfg.Token, "add shared-data", resp, out)
		}

		var dto sharedDataDTO
		if err := json.Unmarshal(out, &dto); err == nil && dto.Warning != "" {
			fmt.Fprintln(cmd.ErrOrStderr(), "Warning: "+dto.Warning)
		}
		return renderAction(cmd, "mounted",
			map[string]any{"slug": slug, "source_slug": from},
			fmt.Sprintf("%s: mounted data from %q", slug, from))
	}
	return addCmd
}

func newShareConsumersCmd() *cobra.Command {
	f := &listFlags{}
	cmd := &cobra.Command{
		Use:   "consumers <slug>",
		Short: "List the apps that mount an app's data",
		Args:  cobra.ExactArgs(1),
	}
	addListFlags(cmd, f)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		consumers, total, err := getPaginatedList(cfg, "list shared-data consumers", "/api/apps/"+args[0]+"/shared-data/consumers", f)
		if err != nil {
			return err
		}
		return renderServerList(cmd, f, consumers, total, nil, func(w io.Writer, items []map[string]any) {
			if len(items) == 0 {
				fmt.Fprintln(w, "No app mounts this data.")
				return
			}
			t := newTable("CONSUMER SLUG", "CONSUMER ID", "SINCE").alignRight(1)
			for _, c := range items {
				t.row(txt(c["consumer_slug"]), dimTxt(c["consumer_id"]), dimTxt(c["created_at"]))
			}
			t.render(w)
		})
	}
	return cmd
}

func newShareRmCmd() *cobra.Command {
	return newUnmountCmd(&cobra.Command{
		Use:     "rm <slug> <source-slug>",
		Short:   "Remove a shared-data mount from an app",
		Aliases: []string{"delete"},
	}, func(args []string) (slug, sourceSlug, path string) {
		return args[0], args[1], "/api/apps/" + args[0] + "/shared-data/" + args[1]
	})
}

func newShareRevokeCmd() *cobra.Command {
	return newUnmountCmd(&cobra.Command{
		Use:   "revoke <slug> <consumer-slug>",
		Short: "Stop another app from mounting this app's data",
	}, func(args []string) (slug, sourceSlug, path string) {
		return args[1], args[0], "/api/apps/" + args[0] + "/shared-data/consumers/" + args[1]
	})
}

// newUnmountCmd completes cmd into one that removes a mount. target names the
// app that has the mount, the app whose data it is, and the resource to delete.
func newUnmountCmd(cmd *cobra.Command, target func(args []string) (slug, sourceSlug, path string)) *cobra.Command {
	var restart bool
	cmd.Args = cobra.ExactArgs(2)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		slug, sourceSlug, path := target(args)

		cfg, err := loadConfig()
		if err != nil {
			return err
		}

		url := cfg.Host + path
		if restart {
			url += "?restart=true"
		}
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
			return httpError(cfg.Token, "remove shared-data", resp, out)
		}

		var result struct {
			Unmounted    bool   `json:"unmounted"`
			Restarted    bool   `json:"restarted"`
			AppStatus    string `json:"app_status"`
			RestartError string `json:"restart_error"`
		}
		if resp.StatusCode != http.StatusNoContent {
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || !result.Unmounted {
				return fmt.Errorf("unmount could not be confirmed; inspect shared mounts before retrying")
			}
		}
		fields := map[string]any{"slug": slug, "source_slug": sourceSlug, "unmounted": true, "restarted": result.Restarted}
		message := fmt.Sprintf("%s: removed shared-data mount %q", slug, sourceSlug)
		if result.AppStatus != "" {
			fields["app_status"] = result.AppStatus
		}
		if result.Restarted {
			message += "; app restarted"
		}
		if result.RestartError != "" {
			fields["restart_error"] = result.RestartError
		}
		if err := renderAction(cmd, "unmounted", fields, message); err != nil {
			return err
		}
		if result.RestartError != "" {
			return fmt.Errorf("mount removed, but app restart failed: %s; the app is stopped", result.RestartError)
		}
		return nil
	}
	cmd.Flags().BoolVar(&restart, "restart", false, "Allow restarting the app that has the mount if it runs (disconnects active sessions)")
	return cmd
}
