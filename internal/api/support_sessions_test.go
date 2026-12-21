package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func newSupportSessionServer(t *testing.T, enabled bool) (*api.Server, *db.Store, *db.User, *db.User) {
	t.Helper()
	store := dbtest.New(t)
	_, adminID := seedUserAndJWT(t, store, "support-admin", "admin")
	_, subjectID := seedUserAndJWT(t, store, "support-alice", "viewer")
	admin, _ := store.GetUserByID(adminID)
	subject, _ := store.GetUserByID(subjectID)
	if _, err := store.CreateApp(db.CreateAppParams{
		Slug: "sales", Name: "Sales", ProjectSlug: "default", OwnerID: admin.ID, Access: "public",
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret", SupportSessions: enabled},
		Server:  config.ServerConfig{BaseURL: "https://hub.example.com", AppOrigin: "https://apps.example.com"},
		Storage: config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
	}
	return api.NewStandalone(cfg, store, nil, nil), store, admin, subject
}

func TestCreateSupportSessionReturnsSingleUseAppCapability(t *testing.T) {
	for _, role := range []string{"viewer", "developer", "operator", "admin"} {
		t.Run(role, func(t *testing.T) {

			srv, store, admin, subject := newSupportSessionServer(t, true)
			if _, err := store.DB().Exec("UPDATE users SET role = ? WHERE id = ?", role, subject.ID); err != nil {
				t.Fatal(err)
			}
			subject.Role = role
			token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
			body, _ := json.Marshal(map[string]any{
				"user_id": subject.ID, "app_slug": "sales", "reason": "Investigating ticket SUP-1042",
			})
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodPost, "/api/support-sessions", body, token))
			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			var response struct {
				ID        string    `json:"id"`
				LaunchURL string    `json:"launch_url"`
				ExpiresAt time.Time `json:"expires_at"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
				t.Fatal(err)
			}
			launch, err := url.Parse(response.LaunchURL)
			if err != nil || launch.Host != "apps.example.com" || launch.Path != "/app/sales/" {
				t.Fatalf("launch URL = %q (%v)", response.LaunchURL, err)
			}
			raw := launch.Query().Get("__shinyhub_launch")
			if response.ID == "" || raw == "" || time.Until(response.ExpiresAt) > 15*time.Minute || time.Until(response.ExpiresAt) < 14*time.Minute {
				t.Fatalf("unexpected response: %+v", response)
			}
			sum := sha256.Sum256([]byte(raw))
			impersonated, err := store.ConsumeAppLaunchCode(hex.EncodeToString(sum[:]), "sales")
			if err != nil {
				t.Fatal(err)
			}
			if impersonated.ID != subject.ID || impersonated.SupportSession == nil ||
				impersonated.SupportSession.ActorID != admin.ID || impersonated.SupportSession.AppSlug != "sales" {
				t.Fatalf("dual principal = %+v", impersonated)
			}
			if _, err := store.ConsumeAppLaunchCode(hex.EncodeToString(sum[:]), "sales"); err == nil {
				t.Fatal("launch capability replay should fail")
			}
			events, err := store.ListAuditEvents("support_session.start", 10, 0)
			if err != nil || len(events) != 1 || events[0].ResourceID != response.ID ||
				!strings.Contains(events[0].Detail, "Investigating ticket SUP-1042") || strings.Contains(events[0].Detail, raw) {
				t.Fatalf("start audit events=%+v err=%v", events, err)
			}

		})
	}
}

func TestCurrentSupportSessionCanBeRecoveredAndEndedOnlyByItsActor(t *testing.T) {
	srv, store, admin, subject := newSupportSessionServer(t, true)
	adminToken, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
	body, _ := json.Marshal(map[string]any{
		"user_id": subject.ID, "app_slug": "sales", "reason": "Investigating ticket SUP-1042",
	})
	create := httptest.NewRecorder()
	srv.Router().ServeHTTP(create, authedRequest(t, http.MethodPost, "/api/support-sessions", body, adminToken))
	if create.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", create.Code, create.Body.String())
	}
	var created struct {
		ID        string    `json:"id"`
		LaunchURL string    `json:"launch_url"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(create.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}

	getCurrent := func(t *testing.T, token string) (int, map[string]any, http.Header) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/support-sessions/current", nil, token))
		var payload map[string]any
		if rec.Body.Len() > 0 {
			if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, payload, rec.Header()
	}
	status, payload, headers := getCurrent(t, adminToken)
	active, _ := payload["active"].(map[string]any)
	if status != http.StatusOK || headers.Get("Cache-Control") != "no-store" ||
		active["subject_username"] != subject.Username || active["app_slug"] != "sales" || active["resumable"] != false ||
		active["remaining_seconds"].(float64) <= 0 || active["remaining_seconds"].(float64) > db.SupportSessionDuration.Seconds() {
		t.Fatalf("pending current status=%d headers=%v payload=%v", status, headers, payload)
	}
	if _, exposed := active["app_url"]; exposed || strings.Contains(create.Body.String(), "Investigating ticket") {
		t.Fatalf("pending recovery exposed capability context: %v", active)
	}

	_, otherAdminID := seedUserAndJWT(t, store, "support-admin-two", "admin")
	otherAdmin, _ := store.GetUserByID(otherAdminID)
	otherToken, _ := auth.IssueJWT(otherAdmin.ID, otherAdmin.Username, otherAdmin.Role, "test-secret")
	status, payload, _ = getCurrent(t, otherToken)
	if status != http.StatusOK || payload["active"] != nil {
		t.Fatalf("other administrator saw current session: status=%d payload=%v", status, payload)
	}
	otherStop := httptest.NewRecorder()
	srv.Router().ServeHTTP(otherStop, authedRequest(t, http.MethodDelete, "/api/support-sessions/current", nil, otherToken))
	if otherStop.Code != http.StatusNoContent {
		t.Fatalf("other stop status = %d: %s", otherStop.Code, otherStop.Body.String())
	}

	launch, _ := url.Parse(created.LaunchURL)
	sum := sha256.Sum256([]byte(launch.Query().Get("__shinyhub_launch")))
	if _, err := store.ConsumeAppLaunchCode(hex.EncodeToString(sum[:]), "sales"); err != nil {
		t.Fatal(err)
	}
	if err := store.ActivateSupportSession(created.ID, "dashboard-recovery-jti", created.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	// Activation alone proves the launch redirect was issued, not that the
	// browser ever arrived on the app: the reaper still closes such a session
	// as abandoned. Offering a resume link into it would send the
	// administrator to a page that cannot open.
	status, payload, _ = getCurrent(t, adminToken)
	active, _ = payload["active"].(map[string]any)
	if _, hasURL := active["app_url"]; status != http.StatusOK || active["resumable"] != false || hasURL {
		t.Fatalf("activated-but-unobserved session must not be resumable: status=%d payload=%v", status, payload)
	}
	if err := store.ObserveSupportSession(created.ID); err != nil {
		t.Fatal(err)
	}
	status, payload, _ = getCurrent(t, adminToken)
	active, _ = payload["active"].(map[string]any)
	if status != http.StatusOK || active["resumable"] != true || active["app_url"] != "https://apps.example.com/app/sales/" {
		t.Fatalf("resumable current status=%d payload=%v", status, payload)
	}
	encoded, _ := json.Marshal(payload)
	if strings.Contains(string(encoded), created.ID) || strings.Contains(string(encoded), "SUP-1042") || strings.Contains(string(encoded), "__shinyhub_launch") {
		t.Fatalf("current response exposed sensitive session material: %s", encoded)
	}

	// Ending a temporary identity is an emergency de-escalation path. It must
	// remain available even when unrelated admin actions exhaust their bucket.
	var lastActionStatus int
	for i := 0; i < 31; i++ {
		action := httptest.NewRecorder()
		srv.Router().ServeHTTP(action, authedRequest(t, http.MethodPost, "/api/apps/missing/restart", nil, adminToken))
		lastActionStatus = action.Code
	}
	if lastActionStatus != http.StatusTooManyRequests {
		t.Fatalf("action limiter did not trip: status=%d", lastActionStatus)
	}

	stop := httptest.NewRecorder()
	srv.Router().ServeHTTP(stop, authedRequest(t, http.MethodDelete, "/api/support-sessions/current", nil, adminToken))
	if stop.Code != http.StatusNoContent || stop.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("stop status=%d headers=%v body=%s", stop.Code, stop.Header(), stop.Body.String())
	}
	if revoked, err := store.IsTokenRevoked("dashboard-recovery-jti"); err != nil || !revoked {
		t.Fatalf("support token revoked=%v err=%v", revoked, err)
	}
	status, payload, _ = getCurrent(t, adminToken)
	if status != http.StatusOK || payload["active"] != nil {
		t.Fatalf("ended session remained current: status=%d payload=%v", status, payload)
	}
	events, err := store.ListAuditEvents("support_session.stop", 10, 0)
	if err != nil || len(events) != 1 || !strings.Contains(events[0].Detail, "ended_from_dashboard") {
		t.Fatalf("stop audit events=%+v err=%v", events, err)
	}
}

func TestCurrentSupportSessionEndpointsAreOptIn(t *testing.T) {
	srv, _, admin, _ := newSupportSessionServer(t, false)
	token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, method, "/api/support-sessions/current", nil, token))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d: %s", method, rec.Code, rec.Body.String())
		}
	}
}

func TestCreateSupportSessionIsOptInAndRequiresRecentAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enabled    bool
		authTime   time.Time
		wantStatus int
	}{
		{name: "disabled", enabled: false, authTime: time.Now(), wantStatus: http.StatusNotFound},
		{name: "stale auth", enabled: true, authTime: time.Now().Add(-11 * time.Minute), wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, admin, subject := newSupportSessionServer(t, tc.enabled)
			token, _ := auth.IssueJWTAt(admin.ID, admin.Username, admin.Role, "test-secret", tc.authTime)
			body, _ := json.Marshal(map[string]any{"user_id": subject.ID, "app_slug": "sales", "reason": "Investigating support ticket"})
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodPost, "/api/support-sessions", body, token))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestCreateSupportSessionRejectsSelf(t *testing.T) {
	t.Run("self", func(t *testing.T) {
		srv, _, admin, _ := newSupportSessionServer(t, true)
		token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
		body, _ := json.Marshal(map[string]any{"user_id": admin.ID, "app_slug": "sales", "reason": "Investigating support ticket"})
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodPost, "/api/support-sessions", body, token))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestListSupportSessionAppsReturnsOnlySubjectVisibleApps(t *testing.T) {
	srv, store, admin, subject := newSupportSessionServer(t, true)
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "visible-private", Name: "Visible", OwnerID: admin.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "hidden-private", Name: "Hidden", OwnerID: admin.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccess("visible-private", subject.ID); err != nil {
		t.Fatal(err)
	}
	token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/users/"+strconv.FormatInt(subject.ID, 10)+"/support-apps", nil, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Items []struct {
			Slug string `json:"slug"`
		} `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, item := range response.Items {
		slugs = append(slugs, item.Slug)
	}
	joined := strings.Join(slugs, ",")
	if !strings.Contains(joined, "sales") || !strings.Contains(joined, "visible-private") || strings.Contains(joined, "hidden-private") {
		t.Fatalf("eligible apps = %v", slugs)
	}
}

func TestSupportReasonUnicodeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		want         int
	}{
		{"short ASCII", "1234567", 400}, {"short Chinese", "调查用户权限问", 400},
		{"short emoji", strings.Repeat("😀", 7), 400},
		{"Japanese", strings.Repeat("調査のための確認", 45), 201},
		{"maximum emoji", strings.Repeat("😀", 500), 201},
		{"too long", strings.Repeat("😀", 501), 400},
		{"null character", "Investigating\x00access", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, admin, subject := newSupportSessionServer(t, true)
			token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
			body, _ := json.Marshal(map[string]any{"user_id": subject.ID, "app_slug": "sales", "reason": tc.reason})
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodPost, "/api/support-sessions", body, token))
			if rec.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.want, rec.Body.String())
			}
			events, err := store.ListAuditEvents("support_session.start", 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			wantEvents := 0
			if tc.want == 201 {
				wantEvents = 1
			}
			if len(events) != wantEvents {
				t.Fatalf("start events=%d want=%d", len(events), wantEvents)
			}
			live, err := store.GetActiveSupportSessionForActor(admin.ID)
			if err != nil {
				t.Fatal(err)
			}
			if (live != nil) != (tc.want == 201) {
				t.Fatalf("unexpected live session: %+v", live)
			}
		})
	}
}

func TestSupportSessionPrivilegedTargetsCanSelectPrivateApps(t *testing.T) {
	for _, role := range []string{"operator", "admin"} {
		t.Run(role, func(t *testing.T) {
			srv, store, admin, _ := newSupportSessionServer(t, true)
			_, targetID := seedUserAndJWT(t, store, "target", role)
			if _, err := store.CreateApp(db.CreateAppParams{Slug: "private-app", Name: "Private", OwnerID: admin.ID, Access: "private"}); err != nil {
				t.Fatal(err)
			}
			token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
			list := httptest.NewRecorder()
			srv.Router().ServeHTTP(list, authedRequest(t, "GET", "/api/users/"+strconv.FormatInt(targetID, 10)+"/support-apps", nil, token))
			if list.Code != 200 || !strings.Contains(list.Body.String(), "private-app") {
				t.Fatalf("list: %d %s", list.Code, list.Body.String())
			}
			body, _ := json.Marshal(map[string]any{"user_id": targetID, "app_slug": "private-app", "reason": "Investigating support ticket"})
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, authedRequest(t, "POST", "/api/support-sessions", body, token))
			if rec.Code != 201 {
				t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestSupportSessionRejectsServiceAccountTarget(t *testing.T) {
	srv, store, admin, target := newSupportSessionServer(t, true)
	if _, err := store.DB().Exec("UPDATE users SET principal_type = 'service_account', role = 'admin' WHERE id = ?", target.ID); err != nil {
		t.Fatal(err)
	}
	token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
	body, _ := json.Marshal(map[string]any{"user_id": target.ID, "app_slug": "sales", "reason": "Investigating support ticket"})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, "POST", "/api/support-sessions", body, token))
	if rec.Code != 403 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
}

// Signing out ends the borrowed identity with the administrator's own: whoever
// uses the browser next must not still be acting as the subject.
func TestBrowserLogoutEndsTheActorsSupportSession(t *testing.T) {
	start := func(t *testing.T, srv *api.Server, store *db.Store, admin, subject *db.User) {
		t.Helper()
		token, _ := auth.IssueJWT(admin.ID, admin.Username, admin.Role, "test-secret")
		body, _ := json.Marshal(map[string]any{
			"user_id": subject.ID, "app_slug": "sales", "reason": "Investigating ticket SUP-1042",
		})
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodPost, "/api/support-sessions", body, token))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
		}
		var created struct {
			ID        string    `json:"id"`
			LaunchURL string    `json:"launch_url"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
			t.Fatal(err)
		}
		launch, _ := url.Parse(created.LaunchURL)
		sum := sha256.Sum256([]byte(launch.Query().Get("__shinyhub_launch")))
		if _, err := store.ConsumeAppLaunchCode(hex.EncodeToString(sum[:]), "sales"); err != nil {
			t.Fatal(err)
		}
		if err := store.ActivateSupportSession(created.ID, "support-jti", created.ExpiresAt); err != nil {
			t.Fatal(err)
		}
	}
	logout := func(t *testing.T, srv *api.Server, u *db.User, path string, cookie bool) {
		t.Helper()
		token, _ := auth.IssueJWT(u.ID, u.Username, u.Role, "test-secret")
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if cookie {
			req.Header.Set("Origin", "http://"+req.Host)
			req.Header.Set("Referer", "http://"+req.Host+"/")
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
			req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "csrf"})
			req.Header.Set("X-CSRF-Token", "csrf")
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent && rec.Code != http.StatusSeeOther {
			t.Fatalf("%s status = %d: %s", path, rec.Code, rec.Body.String())
		}
	}
	ended := func(t *testing.T, store *db.Store, actor *db.User) bool {
		t.Helper()
		session, err := store.GetActiveSupportSessionForActor(actor.ID)
		if err != nil {
			t.Fatal(err)
		}
		revoked, err := store.IsTokenRevoked("support-jti")
		if err != nil {
			t.Fatal(err)
		}
		if revoked != (session == nil) {
			t.Fatalf("support session active=%v but token revoked=%v", session != nil, revoked)
		}
		return revoked
	}

	for _, path := range []string{"/api/auth/logout", "/api/auth/handoff"} {
		t.Run(path, func(t *testing.T) {
			srv, store, admin, subject := newSupportSessionServer(t, true)
			start(t, srv, store, admin, subject)
			logout(t, srv, admin, path, true)
			if !ended(t, store, admin) {
				t.Error("support session outlived the administrator's sign-out")
			}
			events, err := store.ListAuditEvents("support_session.stop", 10, 0)
			if err != nil || len(events) != 1 || !strings.Contains(events[0].Detail, "signed_out") {
				t.Errorf("stop audit events = %+v, %v", events, err)
			}
		})
	}
	t.Run("another administrator", func(t *testing.T) {
		srv, store, admin, subject := newSupportSessionServer(t, true)
		start(t, srv, store, admin, subject)
		_, otherID := seedUserAndJWT(t, store, "support-admin-two", "admin")
		other, _ := store.GetUserByID(otherID)
		logout(t, srv, other, "/api/auth/logout", true)
		if ended(t, store, admin) {
			t.Error("another administrator's sign-out ended the support session")
		}
	})
	t.Run("a script's bearer token", func(t *testing.T) {
		srv, store, admin, subject := newSupportSessionServer(t, true)
		start(t, srv, store, admin, subject)
		logout(t, srv, admin, "/api/auth/logout", false)
		if ended(t, store, admin) {
			t.Error("ending an unrelated bearer token ended the browser's support session")
		}
	})
}
