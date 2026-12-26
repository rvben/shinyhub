package main

import (
	"log/slog"

	"github.com/rvben/shinyhub/internal/db"
)

// plainOAuthUsernamesLogged bounds how many names one warning carries.
const plainOAuthUsernamesLogged = 20

// warnPlainOAuthUsernames tells the operator of a server with forward-auth
// which accounts with an OAuth sign-in have a plain name. A forward-auth request
// that asserts such a name signs in to that account, whoever signed up under it. oidcNamesTrusted leaves out OIDC accounts, whose names come from
// the configured username claim.
func warnPlainOAuthUsernames(store *db.Store, oidcNamesTrusted bool) error {
	names, err := store.PlainOAuthUsernames(oidcNamesTrusted)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	slog.Warn("forward auth: the proxy can sign in to accounts that also have an OAuth sign-in; "+
		"check under Identity > People that each belongs to the person the proxy knows by that name, and delete the account if it does not",
		"accounts", len(names),
		"usernames", names[:min(len(names), plainOAuthUsernamesLogged)],
	)
	return nil
}
