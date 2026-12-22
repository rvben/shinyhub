package api_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// Apps may authorize on the forwarded address, so one the provider says it has
// not verified must not reach them, and neither may one saved by an earlier
// sign-in. Sign-in itself still succeeds.
func TestSignInWithholdsUnverifiedEmail(t *testing.T) {
	const saved, asserted = "earlier@corp.example", "boss@corp.example"
	for _, tc := range []struct {
		name     string
		verified any // nil: the claim is absent
		allow    bool
		email    string
		want     string
	}{
		{name: "false", verified: false, email: asserted, want: ""},
		{name: "false as a string", verified: "False", email: asserted, want: ""},
		{name: "false but allowed", verified: false, allow: true, email: asserted, want: asserted},
		{name: "true", verified: true, email: asserted, want: asserted},
		{name: "true as a string", verified: "true", email: asserted, want: asserted},
		{name: "not stated", email: asserted, want: asserted},
		{name: "no address sent", verified: false, want: saved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := dbtest.New(t)
			cfg := &config.Config{
				Auth:    config.AuthConfig{Secret: "test-secret-000000000000000000000000", OAuthDefaultRole: "viewer"},
				Storage: config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
			}
			cfg.OAuth.OIDC.AllowUnverifiedEmail = tc.allow
			srv := api.NewStandalone(cfg, store, nil, nil)
			claims := map[string]any{"sub": "subject", "name": "Ana", "email": saved, "email_verified": true}
			setupProvider(t, srv, "oidc", claims)
			signIn := func() {
				t.Helper()
				state, nonce, cookies := beginLogin(t, srv, "oidc", "")
				claims["nonce"] = nonce
				rec := finishLogin(srv, "oidc", "code=c&state="+url.QueryEscape(state), browserAccept, cookies)
				if rec.Code != http.StatusFound || sessionCookie(rec) == nil {
					t.Fatalf("sign-in: %d %q", rec.Code, rec.Header().Get("Location"))
				}
			}
			signIn()
			user, err := store.GetUserByUsername("earlier")
			if err != nil || user.Email != saved {
				t.Fatalf("first sign-in stored %+v (%v)", user, err)
			}
			delete(claims, "email")
			delete(claims, "email_verified")
			if tc.email != "" {
				claims["email"] = tc.email
			}
			if tc.verified != nil {
				claims["email_verified"] = tc.verified
			}
			signIn()
			if user, err = store.GetUserByID(user.ID); err != nil || user.Email != tc.want {
				t.Fatalf("stored email = %q (%v), want %q", user.Email, err, tc.want)
			}
		})
	}
}

func TestGoogleSignInWithholdsUnverifiedEmail(t *testing.T) {
	for _, tc := range []struct{ name, extra, want string }{
		{"unverified", `,"verified_email":false`, ""},
		{"verified", `,"verified_email":true`, "ana@corp.example"},
		{"not stated", "", "ana@corp.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store := e2eTestServer(t)
			srv.SetGoogleProvider(newFakeGoogle(t, nil, `{"id":"123","email":"ana@corp.example"`+tc.extra+`}`))
			state, _, cookies := beginLogin(t, srv, "google", "")
			rec := finishLogin(srv, "google", "code=c&state="+url.QueryEscape(state), browserAccept, cookies)
			if rec.Code != http.StatusFound || sessionCookie(rec) == nil {
				t.Fatalf("sign-in: %d %s", rec.Code, rec.Body.String())
			}
			user, err := store.GetUserByUsername("ana")
			if err != nil || user.Email != tc.want {
				t.Fatalf("stored email = %q (%v), want %q", user.Email, err, tc.want)
			}
		})
	}
}
