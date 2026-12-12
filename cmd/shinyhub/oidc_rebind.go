package main

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/rvben/shinyhub/internal/cli"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/spf13/cobra"
)

var oidcRebindCmd = &cobra.Command{
	Use:   "oidc-rebind-empty",
	Short: "Recover an unused OIDC issuer/client binding (offline)",
	Long:  "Stop every ShinyHub server using this database first. Recover a mistaken first-start\nOIDC configuration using the corrected server config. Refuses if any OIDC account\nor live OIDC session exists; this command cannot migrate established identities.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		stopped, _ := cmd.Flags().GetBool("acknowledge-servers-stopped")
		if !stopped {
			return fmt.Errorf("stop every server using this database and pass --acknowledge-servers-stopped")
		}
		cfg, err := config.Load(serverConfigPath())
		if err != nil {
			return err
		}
		o := cfg.OAuth.OIDC
		if o.IssuerURL == "" || o.ClientID == "" {
			return fmt.Errorf("configure the corrected OIDC issuer and client ID before rebinding")
		}
		dsn, err := oidcRecoveryDSN(cfg.Database.DSN)
		if err != nil {
			return err
		}
		store, err := db.Open(dsn)
		if err != nil {
			return err
		}
		defer store.Close()
		if err := store.Migrate(); err != nil {
			return err
		}
		if err := store.RebindEmptyOIDCProvider(o.IssuerURL, o.ClientID); err != nil {
			return err
		}
		store.LogAuditEvent(db.AuditEventParams{Action: "link_oidc", ResourceType: "oidc_provider", ResourceID: "1", Detail: db.AuditDetail(map[string]any{"method": "offline_empty_rebind", "issuer": o.IssuerURL, "client_id": o.ClientID})})
		database := "configured PostgreSQL database"
		if store.IsSQLiteFile() {
			database = store.SQLitePath()
		}
		return cli.RenderAction(cmd, "rebound", map[string]any{"issuer": o.IssuerURL, "client_id": o.ClientID, "database": database}, "Unused OIDC binding updated to the configured issuer and client ID")
	},
}

func init() {
	oidcRebindCmd.Flags().Bool("acknowledge-servers-stopped", false, "Confirm all servers using this database are stopped")
}

// Use serve's db.Open dispatch, but never create a fresh SQLite recovery target.
func oidcRecoveryDSN(dsn string) (string, error) {
	if db.IsPostgresDSN(dsn) {
		return dsn, nil
	}
	path, err := db.SQLiteFilePath(dsn)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("OIDC recovery requires an existing durable database")
	}
	if strings.HasPrefix(dsn, "file:") {
		dsn, _, _ = strings.Cut(dsn, "#")
	}
	_, query, _ := strings.Cut(dsn, "?")
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", err
	}
	q.Set("mode", "rw")
	escaped := (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()
	// Give absolute paths an empty authority so a leading double slash
	// cannot turn the first directory into a host.
	if strings.HasPrefix(escaped, "/") {
		escaped = "//" + escaped
	}
	return "file:" + escaped + "?" + q.Encode(), nil
}
