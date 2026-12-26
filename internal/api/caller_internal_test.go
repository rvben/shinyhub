package api

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/trustedpublish"
)

// A request that waited for the deploy lock goes by who its caller is when the
// lock is free: it is answered like a new request with the same credential.
func TestQueuedMutationGoesByTheLiveCaller(t *testing.T) {
	type fixture struct {
		srv    *Server
		store  *db.Store
		caller *auth.ContextUser
		claims *auth.Claims
		keyID  int64
	}
	raw := "shk_" + strings.Repeat("d", 64)
	personalKey := func(expires *time.Time) func(*testing.T, *fixture) string {
		return func(t *testing.T, f *fixture) string {
			id, _, err := f.store.CreateAPIKey(db.CreateAPIKeyParams{UserID: f.caller.ID, KeyHash: auth.HashAPIKey(raw), Name: "laptop", ExpiresAt: expires})
			if err != nil {
				t.Fatal(err)
			}
			f.keyID = id
			return "Token " + raw
		}
	}
	serviceKey := func(externalID string) func(*testing.T, *fixture) string {
		return func(t *testing.T, f *fixture) string {
			account, err := f.store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
			if err != nil {
				t.Fatal(err)
			}
			policy := trustedpublish.Policy{Name: "ci", Apps: []string{"demo"}, Subject: "workload"}
			f.srv.cfg.Auth.TrustedPublishers = []trustedpublish.Policy{policy}
			if externalID != "" {
				externalID = "trusted:" + policy.Fingerprint() + ":1"
			}
			id, _, err := f.store.CreateAPIKey(db.CreateAPIKeyParams{UserID: account.ID, KeyHash: auth.HashAPIKey(raw), Name: "ci",
				CredentialType: "service", CredentialRole: "developer", AppScope: []string{"demo"}, ExternalID: externalID})
			if err != nil {
				t.Fatal(err)
			}
			f.keyID, f.caller = id, account.ContextUser()
			return "Token " + raw
		}
	}
	legacyToken := func(t *testing.T, f *fixture) string {
		f.srv.SetDeployToken(auth.NewDeployToken(raw, &auth.ContextUser{ID: f.caller.ID, Username: "svc", Role: "developer", AppScope: []string{"demo"}}))
		return "Token " + raw
	}
	session := func(t *testing.T, f *fixture) string {
		token, err := auth.IssueJWT(f.caller.ID, f.caller.Username, f.caller.Role, f.srv.cfg.Auth.Secret)
		if err != nil {
			t.Fatal(err)
		}
		if f.claims, err = auth.ValidateJWT(token, f.srv.cfg.Auth.Secret, nil); err != nil {
			t.Fatal(err)
		}
		return "Bearer " + token
	}
	var soon time.Time
	keyRunningOut := func(t *testing.T, f *fixture) string {
		soon = time.Now().Add(2 * time.Second).UTC()
		return personalKey(&soon)(t, f)
	}
	for _, tc := range []struct {
		name       string
		credential func(*testing.T, *fixture) string
		meanwhile  func(*fixture) error
		want       int
	}{
		{"nothing changed, session", session, nil, http.StatusOK},
		{"nothing changed, personal key", personalKey(nil), nil, http.StatusOK},
		{"nothing changed, service credential", serviceKey(""), nil, http.StatusOK},
		{"nothing changed, trusted publisher", serviceKey("trusted"), nil, http.StatusOK},
		{"nothing changed, configured deploy token", legacyToken, nil, http.StatusOK},
		{"admin demoted", session, func(f *fixture) error { return f.store.SetManualRole(f.caller.ID, "viewer") }, http.StatusNotFound},
		{"admin of a personal key demoted", personalKey(nil), func(f *fixture) error { return f.store.SetManualRole(f.caller.ID, "viewer") }, http.StatusNotFound},
		{"user deleted", session, func(f *fixture) error { return f.store.DeleteUser(f.caller.ID) }, http.StatusUnauthorized},
		{"sessions revoked", session, func(f *fixture) error { return f.store.BumpTokenEpoch(f.caller.ID) }, http.StatusUnauthorized},
		{"signed out", session, func(f *fixture) error {
			return f.store.RevokeToken(f.claims.ID, f.caller.ID, f.claims.ExpiresAt.Time)
		}, http.StatusUnauthorized},
		{"personal key deleted", personalKey(nil), func(f *fixture) error {
			_, err := f.store.DeleteAPIKey(f.keyID, f.caller.ID)
			return err
		}, http.StatusUnauthorized},
		{"service credential deleted", serviceKey(""), func(f *fixture) error {
			return f.store.DeleteServiceCredential(f.keyID, f.caller.ID)
		}, http.StatusUnauthorized},
		{"trusted publisher policy removed", serviceKey("trusted"), func(f *fixture) error {
			f.srv.cfg.Auth.TrustedPublishers = nil
			return nil
		}, http.StatusUnauthorized},
		{"configured deploy token removed", legacyToken, func(f *fixture) error {
			f.srv.SetDeployToken(nil)
			return nil
		}, http.StatusUnauthorized},
		// The credential was good when the request was made, and running out
		// takes nothing away from its holder.
		{"personal key expired", keyRunningOut, func(*fixture) error {
			time.Sleep(time.Until(soon) + 50*time.Millisecond)
			return nil
		}, http.StatusOK},
		{"revocations unreadable", session, func(f *fixture) error {
			_, err := f.store.DB().Exec(`ALTER TABLE revoked_tokens RENAME TO revoked_tokens_away`)
			return err
		}, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, store := newWorkerAdminServer(t)
			owner := ctxUser(t, store, "owner", "developer")
			ctxUser(t, store, "other-admin", "admin")
			f := &fixture{srv: srv, store: store, caller: ctxUser(t, store, "caller", "admin")}
			if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "demo", OwnerID: owner.ID, Access: "private"}); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "demo", Status: "running"}); err != nil {
				t.Fatal(err)
			}
			slept := 0
			srv.SetSleepOp(func(string) error { slept++; return nil })
			header := tc.credential(t, f)

			release := srv.acquireDeployLock("demo")
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				req := httptest.NewRequest(http.MethodPost, "/api/apps/demo/sleep", nil)
				req.Header.Set("Authorization", header)
				rec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rec, req)
				done <- rec
			}()
			waitForGoroutineIn(t, done, "(*Server).handleSleepApp", "(*Server).acquireDeployLock")
			// Signing in read settings that some cases change, and seeing the
			// request in a stack dump does not order that read before the
			// change. A query does: the request used the database after it.
			_, err := store.GetAppBySlug("demo")
			if err == nil && tc.meanwhile != nil {
				err = tc.meanwhile(f)
			}
			release()
			rec := <-done
			if err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.want || (slept == 1) != (tc.want == http.StatusOK) {
				t.Errorf("answered %d and slept %d times, want %d: %s", rec.Code, slept, tc.want, rec.Body)
			}
		})
	}
}

// The publisher policy waits for the deploy lock too, and only an
// administrator may change it.
func TestQueuedPublisherPolicyChangeNeedsALiveAdmin(t *testing.T) {
	srv, _, store := newWorkerAdminServer(t)
	ctxUser(t, store, "other-admin", "admin")
	admin := ctxUser(t, store, "caller", "admin")
	token, err := auth.IssueJWT(admin.ID, admin.Username, admin.Role, srv.cfg.Auth.Secret)
	if err != nil {
		t.Fatal(err)
	}
	release := srv.acquireDeployLock("demo")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPut, "/api/apps/demo/publisher-policy", strings.NewReader(`{"required":true}`))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		done <- rec
	}()
	waitForGoroutineIn(t, done, "(*Server).handlePublisherPolicy", "(*Server).acquireDeployLock")
	err = store.SetManualRole(admin.ID, "developer")
	release()
	rec := <-done
	if err != nil {
		t.Fatal(err)
	}
	required, err := store.TrustedPublisherRequired(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusForbidden || required {
		t.Errorf("answered %d, policy required = %v, want 403 and no change", rec.Code, required)
	}
}

// The live identity takes the role from the database, and keeps what only the
// request knows.
func TestRefreshCallerKeepsWhatTheRequestAsserts(t *testing.T) {
	srv, _, store := newWorkerAdminServer(t)
	ctxUser(t, store, "other-admin", "admin")
	caller := ctxUser(t, store, "caller", "admin")
	if err := store.SetEmailFromIdP(caller.ID, "stored@example.com"); err != nil {
		t.Fatal(err)
	}
	_, trusted, _ := net.ParseCIDR("192.0.2.0/24")
	var got *auth.ContextUser
	h := auth.ForwardAuthMiddleware(store, auth.ForwardAuthConfig{Enabled: true, UserHeader: "X-Forwarded-User", EmailHeader: "X-Forwarded-Email"}, []*net.IPNet{trusted})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := store.SetManualRole(caller.ID, "developer"); err != nil {
				t.Error(err)
			}
			if srv.refreshCaller(w, r) {
				got = auth.UserFromContext(r.Context())
			}
		}))
	req := httptest.NewRequest(http.MethodPost, "/api/apps/demo/sleep", nil)
	req.RemoteAddr = "192.0.2.5:1234"
	req.Header.Set("X-Forwarded-User", "caller")
	req.Header.Set("X-Forwarded-Email", "asserted@example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got == nil || got.ID != caller.ID || got.Role != "developer" || got.Email != "asserted@example.com" {
		t.Errorf("identity after the wait = %+v (status %d)", got, rec.Code)
	}
}
