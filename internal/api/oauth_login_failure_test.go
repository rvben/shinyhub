package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/oauth"
)

const browserAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"

// beginLogin drives the real login route and returns the state nonce, the
// binding cookie and, for OIDC, the nonce the ID token must echo.
func beginLogin(t *testing.T, srv *api.Server, provider, next string) (state, nonce string, cookies []*http.Cookie) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/"+provider+"/login?next="+url.QueryEscape(next), nil))
	loc, err := rec.Result().Location()
	if err != nil {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	return loc.Query().Get("state"), loc.Query().Get("nonce"), rec.Result().Cookies()
}

func finishLogin(srv *api.Server, provider, query, accept string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/auth/"+provider+"/callback?"+query, nil)
	req.Header.Set("Accept", accept)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

func setupProvider(t *testing.T, srv *api.Server, provider string, claims map[string]any) {
	t.Helper()
	badExchange := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }
	switch provider {
	case "github":
		srv.SetGitHubProvider(newFakeGitHub(t, badExchange, `{}`, ""))
	case "google":
		srv.SetGoogleProvider(newFakeGoogle(t, badExchange, `{}`))
	case "oidc":
		idp := newMockIdP(t, "shinyhub", claims)
		p, err := oauth.NewOIDCProvider(context.Background(), idp.URL, "shinyhub", "secret", "http://app.example.test/api/auth/oidc/callback", "SSO", "groups", "")
		if err != nil {
			t.Fatal(err)
		}
		srv.SetOIDCProvider(p)
	}
}

// A provider sends the browser back to the callback, so a sign-in that fails
// there is a page the visitor sees. It must land on the login page with a
// reason and the original destination, not on a JSON document.
func TestOAuthCallbackFailureReturnsBrowserToLogin(t *testing.T) {
	for _, provider := range []string{"github", "google", "oidc"} {
		// OIDC gets an ID token without the login's nonce, which fails verification.
		claims := map[string]any{"sub": "subject", "nonce": "wrong"}
		for _, tc := range []struct {
			name, query, wantError, wantNext string
			wantStatus                       int
		}{
			{"cancelled at the provider", "error=access_denied&error_description=secret+text&state={state}", "access_denied", "/apps/demo?tab=logs", http.StatusForbidden},
			{"provider fault", "error=server_error&state={state}", "provider_error", "/apps/demo?tab=logs", http.StatusBadGateway},
			{"exchange or verification fails", "code=c&state={state}", "provider_error", "/apps/demo?tab=logs", http.StatusBadGateway},
			{"unknown state", "code=c&state=other", "invalid_state", "", http.StatusBadRequest},
			{"provider error with unknown state", "error=access_denied&state=other", "invalid_state", "", http.StatusBadRequest},
			{"no parameters", "", "invalid_state", "", http.StatusBadRequest},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				srv, _ := e2eTestServer(t)
				setupProvider(t, srv, provider, claims)
				run := func(accept string) *httptest.ResponseRecorder {
					state, _, cookies := beginLogin(t, srv, provider, "/apps/demo?tab=logs")
					q := tc.query
					if i := len(q) - len("{state}"); i >= 0 && q[i:] == "{state}" {
						q = q[:i] + url.QueryEscape(state)
					}
					return finishLogin(srv, provider, q, accept, cookies)
				}

				page := run(browserAccept)
				if page.Code != http.StatusFound {
					t.Fatalf("browser got %d %s, want a redirect to the login page", page.Code, page.Body.String())
				}
				loc, err := page.Result().Location()
				if err != nil {
					t.Fatal(err)
				}
				want := url.Values{"error": {tc.wantError}}
				if tc.wantNext != "" {
					want.Set("next", tc.wantNext)
				}
				if loc.Path != "/login" || loc.Host != "" || loc.RawQuery != want.Encode() {
					t.Fatalf("Location = %q, want /login?%s", loc, want.Encode())
				}
				if sessionCookie(page) != nil {
					t.Fatal("a failed sign-in issued a session")
				}

				if script := run("*/*"); script.Code != tc.wantStatus {
					t.Fatalf("non-browser request got %d %s, want %d", script.Code, script.Body.String(), tc.wantStatus)
				}
			})
		}
	}
}

// Subjects at Auth0 and Okta share their first characters, so a username
// built from a subject prefix runs out after a few people with the same name.
func TestOIDCUsernameCollisionsWithSharedSubjectPrefix(t *testing.T) {
	srv, store := e2eTestServer(t)
	claims := map[string]any{}
	setupProvider(t, srv, "oidc", claims)
	seen := map[string]bool{}
	for i, sub := range []string{"auth0|5f7c8ec7c33c6c004bbafe81", "auth0|5f7c8ec7c33c6c004bbafe82", "auth0|5f7c8ec7c33c6c004bbafe83", "auth0|5f7c8ec7c33c6c004bbafe84"} {
		claims["sub"], claims["email"] = sub, "sam@tenant"+string(rune('a'+i))+".example"
		state, nonce, cookies := beginLogin(t, srv, "oidc", "")
		claims["nonce"] = nonce
		rec := finishLogin(srv, "oidc", "code=c&state="+url.QueryEscape(state), browserAccept, cookies)
		if sessionCookie(rec) == nil {
			t.Fatalf("person %d could not sign in: %d %s %s", i+1, rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
		u, err := store.GetUserByOAuthAccount("oidc", sub)
		if err != nil {
			t.Fatal(err)
		}
		if seen[u.Username] {
			t.Fatalf("username %q reused", u.Username)
		}
		seen[u.Username] = true
		for _, c := range u.Username {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				t.Fatalf("username %q is not URL-safe", u.Username)
			}
		}
	}
}

// When every candidate username belongs to someone else the visitor needs an
// administrator, so the reason must say so instead of blaming the server.
func TestOAuthCallbackReportsUsernameConflict(t *testing.T) {
	for _, tc := range []struct {
		provider string
		taken    []string
	}{
		{"github", []string{"sam", "sam-gh42"}},
		{"google", []string{"sam", "sam-g42"}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			srv, store := e2eTestServer(t)
			for _, name := range tc.taken {
				if err := store.CreateUser(db.CreateUserParams{Username: name, PasswordHash: "x", Role: "viewer"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.provider == "github" {
				srv.SetGitHubProvider(newFakeGitHub(t, nil, `{"id":42,"login":"sam"}`, ""))
			} else {
				srv.SetGoogleProvider(newFakeGoogle(t, nil, `{"id":"42","email":"sam@example.com","verified_email":true}`))
			}
			run := func(accept string) *httptest.ResponseRecorder {
				state, _, cookies := beginLogin(t, srv, tc.provider, "")
				return finishLogin(srv, tc.provider, "code=c&state="+url.QueryEscape(state), accept, cookies)
			}
			if page := run(browserAccept); page.Code != http.StatusFound || page.Header().Get("Location") != "/login?error=account_conflict" {
				t.Fatalf("browser got %d %q %s", page.Code, page.Header().Get("Location"), page.Body.String())
			}
			if script := run("*/*"); script.Code != http.StatusConflict {
				t.Fatalf("non-browser request got %d %s, want 409", script.Code, script.Body.String())
			}
		})
	}
}
