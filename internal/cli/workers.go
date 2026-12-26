package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/spf13/cobra"
)

const maxWorkerJoinTokenTTL = 7 * 24 * time.Hour

func newWorkersCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "workers", Short: "Manage remote workers (admin)"}
	joinToken := &cobra.Command{
		Use:   "join-token",
		Short: "Manage one-use tokens that let a worker join",
		Long: "Manage one-use tokens that let a worker join.\n\n" +
			"Each token admits one machine to one tier, before it expires. Pass it to\n" +
			"`shinyhub worker --token` on that machine.",
	}
	joinToken.AddCommand(newWorkerJoinTokenCreateCmd(), newWorkerJoinTokenListCmd(), newWorkerJoinTokenRevokeCmd())
	cmd.AddCommand(joinToken)
	return cmd
}

func newWorkerJoinTokenCreateCmd() *cobra.Command {
	var tier, name string
	var expiresIn time.Duration
	cmd := &cobra.Command{Use: "create", Short: "Create a one-use join token", Args: cobra.NoArgs}
	cmd.Flags().StringVar(&tier, "tier", "", "Remote tier the worker may join (required)")
	cmd.Flags().StringVar(&name, "name", "", "What the token is for, such as the machine's name")
	cmd.Flags().DurationVar(&expiresIn, "expires-in", time.Hour, "Time until expiry, for example 30m (1s to 168h)")
	_ = cmd.MarkFlagRequired("tier")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if expiresIn < time.Second || expiresIn > maxWorkerJoinTokenTTL {
			return validationErr("--expires-in must be between 1s and 168h", "")
		}
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{
			"tier": tier, "name": name, "expires_in_seconds": int64(expiresIn / time.Second)})
		if err != nil {
			return err
		}
		res, err := doAPI(cfg, apiCall{Method: http.MethodPost, Path: "/api/workers/join-tokens", Body: payload, Op: "create worker join token"})
		if err != nil {
			return err
		}
		var created map[string]any
		if err := json.Unmarshal(res.Body, &created); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		format, err := resolveFormat(false, false)
		if err != nil {
			return err
		}
		if format == formatJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(created)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Worker join token: %v\n", created["token"])
		fmt.Fprintf(cmd.OutOrStdout(), "Store this - it will not be shown again. It lets one worker join tier %v until %v.\n", created["tier"], created["expires_at"])
		return nil
	}
	return cmd
}

func newWorkerJoinTokenListCmd() *cobra.Command {
	f := &listFlags{}
	cmd := &cobra.Command{Use: "list", Short: "List one-use join tokens", Aliases: []string{"ls"}, Args: cobra.NoArgs}
	addListFlags(cmd, f)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		res, err := doAPI(cfg, apiCall{Method: http.MethodGet, Path: "/api/workers/join-tokens", Op: "list worker join tokens"})
		if err != nil {
			return err
		}
		items, err := decodeItems(res.Body)
		if err != nil {
			return err
		}
		return renderList(cmd, f, items, nil, func(w io.Writer, rows []map[string]any) {
			if len(rows) == 0 {
				fmt.Fprintln(w, "No worker join tokens.")
				return
			}
			t := newTable("ID", "TIER", "NAME", "EXPIRES", "USED", "WORKER")
			for _, row := range rows {
				used := "no"
				if row["used_at"] != nil {
					used = tokenTimeCell(row["used_at"])
				}
				t.row(dimTxt(row["id"]), txt(row["tier"]), txt(row["name"]),
					dimTxt(tokenTimeCell(row["expires_at"])), txt(used), dimTxt(row["node_id"]))
			}
			t.render(w)
		})
	}
	return cmd
}

func newWorkerJoinTokenRevokeCmd() *cobra.Command {
	return &cobra.Command{Use: "revoke <id>", Short: "Revoke an unused join token", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			if _, err := doAPI(cfg, apiCall{Method: http.MethodDelete, Path: "/api/workers/join-tokens/" + url.PathEscape(args[0]), Op: "revoke worker join token"}); err != nil {
				return err
			}
			return renderAction(cmd, "revoked", map[string]any{"join_token_id": args[0]},
				fmt.Sprintf("join token %s revoked", args[0]))
		}}
}
