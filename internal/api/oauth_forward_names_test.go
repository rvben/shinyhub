package api_test

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// signUpNames is a server on which people can sign up as "sam" through any
// provider, next to a reverse proxy that asserts names of its own.
type signUpNames struct {
	t      *testing.T
	cfg    *config.Config
	srv    *api.Server
	store  *db.Store
	claims map[string]any
	proxy  http.Handler
	seen   *auth.ContextUser
}

func newSignUpNames(t *testing.T) *signUpNames {
	t.Helper()
	n := &signUpNames{t: t, store: dbtest.New(t), claims: map[string]any{"sub": "501", "email": "sam@tenant.example", "corporate_id": "sam"}}
	n.cfg = &config.Config{
		Auth: config.AuthConfig{Secret: "test-secret-000000000000000000000000", OAuthDefaultRole: "viewer",
			ForwardAuth: config.ForwardAuthConfig{Enabled: true}},
		Storage: config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
	}
	n.srv = api.NewStandalone(n.cfg, n.store, nil, nil)
	setupProvider(t, n.srv, "oidc", n.claims)
	n.srv.SetGitHubProvider(newFakeGitHub(t, nil, `{"id":501,"login":"sam"}`, ""))
	n.srv.SetGoogleProvider(newFakeGoogle(t, nil, `{"id":"501","email":"sam@example.com","verified_email":true}`))
	_, trusted, _ := net.ParseCIDR("192.0.2.0/24")
	n.proxy = auth.ForwardAuthMiddleware(n.store, auth.ForwardAuthConfig{
		Enabled: true, UserHeader: "X-Forwarded-User", GroupsHeader: "X-Forwarded-Groups",
		GroupRoleMappings: []auth.GroupRoleMapping{{Group: "admins", Role: "admin"}}, DefaultRole: "developer",
	}, []*net.IPNet{trusted})(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { n.seen = auth.UserFromContext(r.Context()) }))
	return n
}

// signUp drives the provider's real login and callback routes.
func (n *signUpNames) signUp(provider string) *db.User {
	n.t.Helper()
	state, nonce, cookies := beginLogin(n.t, n.srv, provider, "")
	n.claims["nonce"] = nonce
	rec := finishLogin(n.srv, provider, "code=c&state="+url.QueryEscape(state), browserAccept, cookies)
	if sessionCookie(rec) == nil {
		n.t.Fatalf("%s sign-in: %d %q %s", provider, rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	u, err := n.store.GetUserByOAuthAccount(provider, "501")
	if err != nil {
		n.t.Fatal(err)
	}
	return u
}

// assert sends a request the proxy signed for name, as a member of admins.
func (n *signUpNames) assert(name string) (int, *auth.ContextUser) {
	n.seen = nil
	req := httptest.NewRequest(http.MethodGet, "/api/apps", nil)
	req.RemoteAddr = "192.0.2.5:1234"
	req.Header.Set("X-Forwarded-User", name)
	req.Header.Set("X-Forwarded-Groups", "admins")
	rec := httptest.NewRecorder()
	n.proxy.ServeHTTP(rec, req)
	return rec.Code, n.seen
}

func TestOAuthSignUpLeavesPlainNamesToForwardAuth(t *testing.T) {
	for provider, want := range map[string]string{"github": "sam-gh501", "google": "sam-g501", "oidc": "sam-" + db.OIDCSubjectDigest("501")[:8]} {
		for _, proxyFirst := range []bool{false, true} {
			name := provider + "/signs up first"
			if proxyFirst {
				name = provider + "/proxy user exists first"
			}
			t.Run(name, func(t *testing.T) {
				n := newSignUpNames(t)
				if proxyFirst {
					if code, u := n.assert("sam"); u == nil {
						t.Fatalf("proxy request = %d", code)
					}
				}
				signedUp := n.signUp(provider)
				if signedUp.Username != want {
					t.Fatalf("signed up as %q, want %q", signedUp.Username, want)
				}
				code, proxied := n.assert("sam")
				if proxied == nil || proxied.ID == signedUp.ID || proxied.Role != "admin" {
					t.Fatalf("proxy user = %d %+v, want an account of its own", code, proxied)
				}
				if code, u := n.assert(want); code != http.StatusForbidden || u != nil {
					t.Errorf("proxy request under the signed-up name = %d %+v, want 403", code, u)
				}
				again := n.signUp(provider)
				if again.ID != signedUp.ID || again.Role != "viewer" {
					t.Errorf("signed-up account is now %d %q", again.ID, again.Role)
				}
			})
		}
	}
}

// An account keeps its name when the operator enables forward-auth later, and
// a claim the operator chose names one person for the provider and the proxy.
func TestOAuthNamesSharedWithForwardAuth(t *testing.T) {
	t.Run("account from before forward-auth", func(t *testing.T) {
		n := newSignUpNames(t)
		n.cfg.Auth.ForwardAuth.Enabled = false
		before := n.signUp("github")
		n.cfg.Auth.ForwardAuth.Enabled = true
		after := n.signUp("github")
		if before.Username != "sam" || after.ID != before.ID || after.Username != "sam" {
			t.Errorf("account %d %q became %d %q", before.ID, before.Username, after.ID, after.Username)
		}
	})
	t.Run("configured username claim", func(t *testing.T) {
		n := newSignUpNames(t)
		n.cfg.OAuth.OIDC.UsernameClaim = "corporate_id"
		signedUp := n.signUp("oidc")
		code, proxied := n.assert("sam")
		if signedUp.Username != "sam" || proxied == nil || proxied.ID != signedUp.ID {
			t.Errorf("signed up as %q, proxy got %d %+v, want one account", signedUp.Username, code, proxied)
		}
		n.claims["sub"] = "502"
		delete(n.claims, "corporate_id")
		state, nonce, cookies := beginLogin(t, n.srv, "oidc", "")
		n.claims["nonce"] = nonce
		finishLogin(n.srv, "oidc", "code=c&state="+url.QueryEscape(state), browserAccept, cookies)
		u, err := n.store.GetUserByOAuthAccount("oidc", "502")
		if err != nil || u.Username != "sam-"+db.OIDCSubjectDigest("502")[:8] {
			t.Errorf("person without the claim = %+v, %v", u, err)
		}
	})
}

// An account that an OAuth sign-up created stays one when an administrator sets
// a password on it: the proxy still cannot sign in to a name with a suffix, and
// the operator still hears about a plain one.
func TestOAuthAccountWithALocalPassword(t *testing.T) {
	for _, plain := range []bool{false, true} {
		t.Run(fmt.Sprintf("plain=%v", plain), func(t *testing.T) {
			n := newSignUpNames(t)
			n.cfg.Auth.ForwardAuth.Enabled = !plain
			u := n.signUp("github")
			n.cfg.Auth.ForwardAuth.Enabled = true
			rootID, _ := mkUser(t, n.store, "root", "admin")
			admin, err := auth.IssueJWT(rootID, "root", "admin", n.cfg.Auth.Secret)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/users/%d/password", u.ID), strings.NewReader(`{"password":"synthetic-Passw0rd-9"}`))
			req.Header.Set("Authorization", "Bearer "+admin)
			rec := httptest.NewRecorder()
			n.srv.Router().ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("reset = %d %s", rec.Code, rec.Body)
			}
			code, got := n.assert(u.Username)
			names, err := n.store.PlainOAuthUsernames(false)
			if err != nil {
				t.Fatal(err)
			}
			if plain && !slices.Contains(names, u.Username) {
				t.Errorf("the proxy signs in to %q, but the accounts to check are %v", u.Username, names)
			}
			if !plain && code != http.StatusForbidden {
				t.Errorf("proxy request as %q = %d %+v, want 403", u.Username, code, got)
			}
		})
	}
}
