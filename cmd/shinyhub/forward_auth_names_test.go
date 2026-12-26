package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"reflect"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// An operator who enables forward-auth on a server with OAuth accounts learns
// at startup which of them the proxy can sign in to.
func TestStartupWarnsAboutPlainOAuthUsernames(t *testing.T) {
	store := dbtest.New(t)
	logged := func(oidcNamesTrusted bool) map[string]any {
		t.Helper()
		var out bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
		defer slog.SetDefault(prev)
		if err := warnPlainOAuthUsernames(store, oidcNamesTrusted); err != nil {
			t.Fatal(err)
		}
		if out.Len() == 0 {
			return nil
		}
		var record map[string]any
		if err := json.Unmarshal(out.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	sub := "subject"
	for _, p := range []db.ProvisionOAuthUserParams{
		{Provider: "github", ProviderID: "7", UsernameCandidates: db.OAuthUsernames("github", "7", "marked")},
		{Provider: "oidc", ProviderID: sub, UsernameCandidates: db.OAuthUsernames("oidc", sub, "marked")[1:]},
	} {
		p.Role = "viewer"
		if _, _, err := store.ProvisionOAuthUser(p); err != nil {
			t.Fatal(err)
		}
	}
	// The proxy created this one; linking it later does not make it a sign-up.
	proxied, err := store.CreateForwardAuthUser("proxied", "viewer")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateOAuthAccount(db.CreateOAuthAccountParams{UserID: proxied.ID, Provider: "oidc", ProviderID: "linked"}); err != nil {
		t.Fatal(err)
	}
	if got := logged(false); got != nil {
		t.Fatalf("warned without a plain name: %v", got)
	}

	for provider, name := range map[string]string{"google": "sam", "oidc": "corp1"} {
		if _, _, err := store.ProvisionOAuthUser(db.ProvisionOAuthUserParams{Provider: provider, ProviderID: "9", UsernameCandidates: []string{name}, Role: "viewer"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		oidcNamesTrusted bool
		want             []any
	}{{false, []any{"corp1", "sam"}}, {true, []any{"sam"}}} {
		got := logged(tc.oidcNamesTrusted)
		if got["level"] != "WARN" || got["accounts"] != float64(len(tc.want)) || !reflect.DeepEqual(got["usernames"], tc.want) {
			t.Errorf("oidcNamesTrusted=%v logged %v, want %v", tc.oidcNamesTrusted, got, tc.want)
		}
	}
}
