package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// buildStaleJWT creates a valid but old JWT for testing session refresh.
// The token was "issued" 30 minutes ago with a 1-hour expiry, so it still
// authenticates but its IssuedAt is clearly in the past.
func buildStaleJWT(userID int64, username, role, secret string) (token string, issuedAt time.Time) {
	issuedAt = time.Now().Add(-30 * time.Minute)
	claims := auth.Claims{
		UserID: userID,
		Role:   role,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   username,
			IssuedAt:  jwt.NewNumericDate(issuedAt),
			ExpiresAt: jwt.NewNumericDate(issuedAt.Add(1 * time.Hour)),
		},
	}
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	token, _ = t.SignedString([]byte(secret))
	return token, issuedAt
}

func newTestServer(t *testing.T) (*api.Server, *db.Store) {
	t.Helper()
	return newTestServerWithTrustedProxies(t, nil)
}

// newTestServerWithTrustedProxies builds a test server whose ClientIP /
// effectiveHost trust the supplied CIDRs. Pass CIDR strings like "127.0.0.0/8";
// pass nil for the no-proxy case (matches newTestServer).
func newTestServerWithTrustedProxies(t *testing.T, cidrs []string) (*api.Server, *db.Store) {
	t.Helper()
	store := dbtest.New(t)
	var nets []*net.IPNet
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			t.Fatalf("parse trusted proxy CIDR %q: %v", c, err)
		}
		nets = append(nets, n)
	}
	cfg := &config.Config{
		Auth:             config.AuthConfig{Secret: "test-secret"},
		Storage:          config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
		TrustedProxyNets: nets,
	}
	srv := api.NewStandalone(cfg, store, nil, nil) // no manager/proxy for auth tests
	return srv, store
}

// seedUserAndJWT creates a user in the test store and returns a JWT bound to
// the user's actual database ID. BearerMiddleware re-resolves users against
// the live DB on every request, so handing out JWTs for IDs that don't exist
// in the store now returns 401. Tests that need an authenticated request
// should mint their token via this helper.
func seedUserAndJWT(t *testing.T, store *db.Store, username, role string) (token string, userID int64) {
	t.Helper()
	hash, err := testHashPassword("seed-password")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if err := store.CreateUser(db.CreateUserParams{Username: username, PasswordHash: hash, Role: role}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	u, err := store.GetUserByUsername(username)
	if err != nil {
		t.Fatalf("lookup user: %v", err)
	}
	token, err = auth.IssueJWT(u.ID, u.Username, u.Role, "test-secret")
	if err != nil {
		t.Fatalf("issue jwt: %v", err)
	}
	return token, u.ID
}

// setCSRF attaches a matching csrf_token cookie and X-CSRF-Token header so a
// request using session-cookie auth can pass the CSRF middleware in tests.
func setCSRF(req *http.Request) {
	req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "test-csrf-token"})
	req.Header.Set("X-CSRF-Token", "test-csrf-token")
}

func TestLogin(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass123")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "admin"})

	body, _ := json.Marshal(map[string]string{"username": "alice", "password": "pass123"})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
		User  *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Token == "" {
		t.Error("expected token in response")
	}
	if resp.User == nil {
		t.Fatal("expected user object in response")
	}
	if resp.User.Username != "alice" {
		t.Errorf("user.username = %q, want %q", resp.User.Username, "alice")
	}
	if resp.User.Role != "admin" {
		t.Errorf("user.role = %q, want %q", resp.User.Role, "admin")
	}
}

func TestLoginWrongPassword(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass123")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "admin"})

	body, _ := json.Marshal(map[string]string{"username": "alice", "password": "wrong"})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != 401 {
		t.Errorf("expected 401, got %d", rec.Code)
	}
}

func TestSessionLoginSetsHttpOnlyCookie(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass123")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "admin"})

	body, _ := json.Marshal(map[string]string{"username": "alice", "password": "pass123"})
	req := httptest.NewRequest("POST", "/api/auth/session", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := rec.Result()
	defer resp.Body.Close()
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}
	if cookies[0].Name != auth.SessionCookieName {
		t.Fatalf("expected cookie %q, got %q", auth.SessionCookieName, cookies[0].Name)
	}
	if !cookies[0].HttpOnly {
		t.Error("expected HttpOnly session cookie")
	}

	var payload struct {
		User *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.User == nil || payload.User.Username != "alice" {
		t.Fatalf("unexpected user payload: %+v", payload.User)
	}
}

func TestMeUsesSessionCookie(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "admin")

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		User *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.User == nil || payload.User.Username != "alice" {
		t.Fatalf("unexpected user payload: %+v", payload.User)
	}
}

// TestMeSlidesFreshSessionButNotPastAbsoluteCap verifies /api/auth/me renews a
// young cookie session (Set-Cookie present) but stops renewing one whose
// original login is older than the absolute cap, so the session cannot be kept
// alive forever (which would let a revoked SSO group role persist indefinitely).
func TestMeSlidesFreshSessionButNotPastAbsoluteCap(t *testing.T) {
	srv, store := newTestServer(t)
	_, uid := seedUserAndJWT(t, store, "alice", "admin")

	// Fresh session: auth_time = now -> must slide.
	fresh, err := auth.IssueJWTAt(uid, "alice", "admin", "test-secret", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: fresh})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fresh /me = %d, want 200", rec.Code)
	}
	if !hasCookie(rec.Result().Cookies(), auth.SessionCookieName) {
		t.Error("a fresh session must be slid (expected a session Set-Cookie)")
	}

	// Over-cap session: auth_time older than the absolute max -> must NOT slide.
	old, err := auth.IssueJWTAt(uid, "alice", "admin", "test-secret", time.Now().Add(-auth.AbsoluteSessionMaxAge-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: old})
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("over-cap /me = %d, want 401", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookieName && c.MaxAge >= 0 {
			t.Error("a session past the absolute cap must be cleared, not renewed")
		}
	}
}

func hasCookie(cookies []*http.Cookie, name string) bool {
	for _, c := range cookies {
		if c.Name == name {
			return true
		}
	}
	return false
}

func TestLogoutClearsSessionCookie(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "admin")

	req := httptest.NewRequest("POST", "/api/auth/logout", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", rec.Code)
	}

	resp := rec.Result()
	defer resp.Body.Close()
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected cleared session cookie")
	}
	if cookies[0].Name != auth.SessionCookieName || cookies[0].MaxAge >= 0 {
		t.Fatalf("expected expired session cookie, got %+v", cookies[0])
	}
}

func TestLogoutUnauthenticatedReturns401(t *testing.T) {
	srv, _ := newTestServer(t)

	req := httptest.NewRequest("POST", "/api/auth/logout", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated logout = %d, want 401", rec.Code)
	}
}

func TestLogoutRevokesJWT(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass123")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "admin"})

	token, _ := auth.IssueJWT(1, "alice", "admin", "test-secret")
	claims, err := auth.ValidateJWT(token, "test-secret", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Sanity: before logout the token unlocks /api/auth/me.
	meReq := httptest.NewRequest("GET", "/api/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+token)
	meRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("pre-logout /api/auth/me = %d, want 200", meRec.Code)
	}

	// Logout.
	logoutReq := httptest.NewRequest("POST", "/api/auth/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+token)
	logoutRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", logoutRec.Code)
	}

	// The jti must now be on the revocation list.
	revoked, err := store.IsTokenRevoked(claims.ID)
	if err != nil {
		t.Fatalf("is revoked: %v", err)
	}
	if !revoked {
		t.Fatal("expected jti to be revoked after logout")
	}

	// Replaying the same token must be rejected.
	replayReq := httptest.NewRequest("GET", "/api/auth/me", nil)
	replayReq.Header.Set("Authorization", "Bearer "+token)
	replayRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusUnauthorized {
		t.Fatalf("post-logout replay = %d, want 401", replayRec.Code)
	}
}

// TestMeIssuesFreshJWT verifies that GET /api/auth/me always issues a brand-new
// JWT rather than echoing the token from the incoming cookie.  Re-using the
// original token would mean the JWT's exp claim never advances, so the session
// would expire exactly 24 h after first login regardless of how often the user
// is active — the sliding-window behaviour would be broken.
func TestMeIssuesFreshJWT(t *testing.T) {
	srv, store := newTestServer(t)

	// Seed the user before minting the stale JWT — BearerMiddleware
	// re-resolves the user against the live DB on every request.
	hash, _ := testHashPassword("seed")
	if err := store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "admin"}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	alice, _ := store.GetUserByUsername("alice")

	// Build a stale but still-valid JWT (issued 1 hour ago).
	staleToken, staleIssuedAt := buildStaleJWT(alice.ID, "alice", "admin", "test-secret")

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: staleToken})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	cookies := rec.Result().Cookies()
	var freshToken string
	for _, c := range cookies {
		if c.Name == auth.SessionCookieName {
			freshToken = c.Value
			break
		}
	}
	if freshToken == "" {
		t.Fatal("handleMe must set a refreshed session cookie")
	}

	// The response token must differ — same string means the old JWT was echoed.
	if freshToken == staleToken {
		t.Fatal("handleMe re-used the existing JWT; session expiry does not slide")
	}

	// The replacement token must be structurally valid.
	claims, err := auth.ValidateJWT(freshToken, "test-secret", nil)
	if err != nil {
		t.Fatalf("fresh JWT must be valid: %v", err)
	}
	if claims.UserID != alice.ID {
		t.Errorf("fresh JWT UserID = %d, want %d", claims.UserID, alice.ID)
	}
	// The new token must have been issued after the stale one.
	if !claims.IssuedAt.Time.After(staleIssuedAt) {
		t.Errorf("fresh JWT IssuedAt %v is not after original IssuedAt %v",
			claims.IssuedAt.Time, staleIssuedAt)
	}
}

func TestListTokens_Empty(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("alice")
	token, _ := auth.IssueJWT(u.ID, "alice", "developer", "test-secret")

	req := authedRequest(t, "GET", "/api/tokens", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	keys, ok := env["items"].([]any)
	if !ok {
		t.Fatalf("items must be [] not null; body=%q", rec.Body.String())
	}
	if len(keys) != 0 {
		t.Errorf("expected empty list, got %d items", len(keys))
	}
	if env["total"] != float64(0) {
		t.Errorf("total = %v, want 0", env["total"])
	}
}

func TestListTokens_AfterCreate(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("alice")
	token, _ := auth.IssueJWT(u.ID, "alice", "developer", "test-secret")

	// Create a token first.
	body, _ := json.Marshal(map[string]string{"name": "my-ci-token"})
	req := authedRequest(t, "POST", "/api/tokens", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// List should return it.
	req = authedRequest(t, "GET", "/api/tokens", nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	env := decodeEnvelope(t, rec)
	keysAny, _ := env["items"].([]any)
	if len(keysAny) != 1 {
		t.Fatalf("expected 1 token, got %d (env=%v)", len(keysAny), env)
	}
	first := keysAny[0].(map[string]any)
	if first["name"] != "my-ci-token" {
		t.Errorf("expected name=my-ci-token, got %v", first["name"])
	}
	if first["id"] == nil {
		t.Error("expected id in response")
	}
}

func TestCreateToken_ResponseIncludesAllFields(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("alice")
	token, _ := auth.IssueJWT(u.ID, "alice", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"name": "ci"})
	req := authedRequest(t, "POST", "/api/tokens", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if _, ok := resp["id"].(float64); !ok {
		t.Errorf("expected numeric id field, got %T (%v)", resp["id"], resp["id"])
	}
	if resp["name"] != "ci" {
		t.Errorf("expected name=ci, got %v", resp["name"])
	}
	tok, ok := resp["token"].(string)
	if !ok || !strings.HasPrefix(tok, "shk_") {
		t.Errorf("expected token starting with shk_, got %v", resp["token"])
	}
	createdAt, ok := resp["created_at"].(string)
	if !ok {
		t.Fatalf("expected created_at string, got %T", resp["created_at"])
	}
	if _, err := time.Parse(time.RFC3339, createdAt); err != nil {
		t.Errorf("created_at not RFC3339: %q (%v)", createdAt, err)
	}
}

func TestDeleteToken(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("alice")
	token, _ := auth.IssueJWT(u.ID, "alice", "developer", "test-secret")

	// Create a token.
	body, _ := json.Marshal(map[string]string{"name": "to-delete"})
	req := authedRequest(t, "POST", "/api/tokens", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create token: expected 201, got %d", rec.Code)
	}

	// List to get the ID.
	req = authedRequest(t, "GET", "/api/tokens", nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	env := decodeEnvelope(t, rec)
	keys, _ := env["items"].([]any)
	id := int64(keys[0].(map[string]any)["id"].(float64))

	// Delete it.
	path := fmt.Sprintf("/api/tokens/%d", id)
	req = authedRequest(t, "DELETE", path, nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Errorf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// List should now be empty.
	req = authedRequest(t, "GET", "/api/tokens", nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	env = decodeEnvelope(t, rec)
	if items, _ := env["items"].([]any); len(items) != 0 {
		t.Errorf("expected empty list after delete, got %d items", len(items))
	}
}

func TestCreateToken_DuplicateName(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("alice")
	token, _ := auth.IssueJWT(u.ID, "alice", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"name": "my-token"})

	// First create: success.
	req := authedRequest(t, "POST", "/api/tokens", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d", rec.Code)
	}

	// Second create with same name: conflict.
	req = authedRequest(t, "POST", "/api/tokens", body, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 on duplicate name, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMeIncludesCanCreateApps_Admin(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "admin")

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		User *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
		CanCreateApps bool `json:"can_create_apps"`
		CanManageApps bool `json:"can_manage_apps"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !payload.CanCreateApps {
		t.Errorf("admin should see can_create_apps=true, got false")
	}
	if !payload.CanManageApps {
		t.Error("admin should receive the Apps management surface")
	}
}

func TestMeIncludesCanCreateApps_Viewer(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "bob", "viewer")

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		User *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
		CanCreateApps bool `json:"can_create_apps"`
		CanManageApps bool `json:"can_manage_apps"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.CanCreateApps {
		t.Errorf("viewer should see can_create_apps=false, got true")
	}
	if payload.CanManageApps {
		t.Error("view-only user must not receive the Apps management surface")
	}
}

func TestMeIncludesCanManageApps_ViewerManager(t *testing.T) {
	srv, store := newTestServer(t)
	_, ownerID := seedUserAndJWT(t, store, "owner", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "managed", Name: "Managed", OwnerID: ownerID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	token, viewerID := seedUserAndJWT(t, store, "viewer-manager", "viewer")
	if err := store.GrantAppAccessWithRole("managed", viewerID, "manager"); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		CanManageApps bool `json:"can_manage_apps"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if !payload.CanManageApps {
		t.Error("viewer with an app-manager grant must retain the Apps management surface")
	}
}

func TestSessionLoginIncludesCanCreateApps_Developer(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass123")
	store.CreateUser(db.CreateUserParams{Username: "dev", PasswordHash: hash, Role: "developer"})

	body, _ := json.Marshal(map[string]string{"username": "dev", "password": "pass123"})
	req := httptest.NewRequest("POST", "/api/auth/session", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		User *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
		CanCreateApps bool `json:"can_create_apps"`
		CanManageApps bool `json:"can_manage_apps"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !payload.CanCreateApps {
		t.Errorf("developer should see can_create_apps=true, got false")
	}
	if !payload.CanManageApps {
		t.Error("developer should receive the Apps management surface")
	}
}

// Handoff happy path: a same-origin POST with a valid session cookie revokes
// the JWT, clears the cookie, and 303-redirects to /login?next=<safe-next>. This
// is the path the access-denied 403 page exercises when a user signed in to
// the wrong account clicks "Sign in as a different user". The form lives on
// an HTML page rendered outside the SPA, so the SPA's CSRF token isn't
// available — Origin/Referer same-origin is the defence in depth here.
func TestSessionHandoff_RevokesAndRedirects(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "developer")
	claims, err := auth.ValidateJWT(token, "test-secret", nil)
	if err != nil {
		t.Fatal(err)
	}

	form := bytes.NewBufferString("next=%2Fapp%2Fsecret%2F")
	req := httptest.NewRequest("POST", "/api/auth/handoff", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://"+req.Host)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/login?next=%2Fapp%2Fsecret%2F" {
		t.Errorf("Location = %q, want /login?next=%%2Fapp%%2Fsecret%%2F", got)
	}

	// The session cookie must be expired so the next request to /api/auth/me
	// returns 401 and the SPA shows the login form.
	cookies := rec.Result().Cookies()
	var cleared bool
	for _, c := range cookies {
		if c.Name == auth.SessionCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Errorf("expected expired session cookie, got %+v", cookies)
	}

	// The JWT must now be on the revocation list — without this a stolen
	// cookie could continue to authenticate until natural expiry.
	revoked, err := store.IsTokenRevoked(claims.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !revoked {
		t.Error("expected jti to be on the revocation list after handoff")
	}
}

// Cross-origin POST is rejected: a malicious site can fire an HTML form POST
// at us, but the browser attaches a third-party Origin header. The handler
// must refuse before clearing the cookie or revoking anything.
func TestSessionHandoff_RejectsCrossOrigin(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "developer")
	claims, _ := auth.ValidateJWT(token, "test-secret", nil)

	form := bytes.NewBufferString("next=%2Fapp%2Fsecret%2F")
	req := httptest.NewRequest("POST", "/api/auth/handoff", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example.com")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin handoff = %d, want 403", rec.Code)
	}
	revoked, _ := store.IsTokenRevoked(claims.ID)
	if revoked {
		t.Error("cross-origin handoff must not revoke the JWT")
	}
}

// A POST with no Origin and no Referer is also rejected. A bare same-origin
// claim isn't enough on its own — privacy extensions sometimes strip both
// headers, and we'd rather fail closed than open a CSRF hole.
func TestSessionHandoff_RejectsMissingOriginAndReferer(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "developer")

	form := bytes.NewBufferString("next=%2Fapp%2Fsecret%2F")
	req := httptest.NewRequest("POST", "/api/auth/handoff", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("origin-less handoff = %d, want 403", rec.Code)
	}
}

// Open-redirect guard: an attacker-supplied `next` pointing to a different
// host (or to a protocol-relative URL) must be ignored — we redirect to the
// bare login page instead. Otherwise the handoff is a phishing pivot:
// "click here to switch accounts" → POST → 303 to evil.example.com.
func TestSessionHandoff_ScrubsUnsafeNext(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "developer")

	cases := []struct {
		name string
		next string
	}{
		{"protocol-relative", "//evil.example.com/"},
		{"absolute URL", "https://evil.example.com/"},
		{"backslash trick", "/\\evil.example.com"},
		{"bare slash loops", "/"},
		{"bare /login loops", "/login"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			form := bytes.NewBufferString("next=" + tc.next)
			req := httptest.NewRequest("POST", "/api/auth/handoff", form)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "http://"+req.Host)
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			if rec.Code != http.StatusSeeOther {
				t.Fatalf("expected 303, got %d", rec.Code)
			}
			if got := rec.Header().Get("Location"); got != "/login" {
				t.Errorf("unsafe next %q yielded Location %q, want /login", tc.next, got)
			}
		})
	}
}

// Behind a reverse proxy, r.Host is whatever the proxy addressed us at
// (commonly 127.0.0.1:<port> or a Unix socket alias) — never the public
// hostname the browser put in Origin. Without effectiveHost the same-origin
// check would 403 every legitimate handoff in production. This test pins that
// X-Forwarded-Host from a peer in TrustedProxyNets is honoured.
func TestSessionHandoff_HonorsXForwardedHostFromTrustedProxy(t *testing.T) {
	srv, store := newTestServerWithTrustedProxies(t, []string{"127.0.0.0/8"})
	token, _ := seedUserAndJWT(t, store, "alice", "developer")

	form := bytes.NewBufferString("next=%2Fapp%2Fsecret%2F")
	req := httptest.NewRequest("POST", "/api/auth/handoff", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "127.0.0.1:54321" // direct peer is the trusted proxy
	req.Host = "127.0.0.1:8080"        // upstream socket address
	req.Header.Set("X-Forwarded-Host", "hub.example.com")
	req.Header.Set("Origin", "https://hub.example.com")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("proxied handoff = %d, want 303: %s", rec.Code, rec.Body.String())
	}
}

func TestDeployToken_AuthenticatesAsSyntheticUser(t *testing.T) {
	srv, store := newTestServer(t)

	syntheticUser, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	raw := "shk_" + strings.Repeat("a", 64)
	srv.SetDeployToken(auth.NewDeployToken(raw, &auth.ContextUser{
		ID: syntheticUser.ID, Username: syntheticUser.Username, Role: syntheticUser.Role,
	}))

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Authorization", "Token "+raw)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// /api/auth/me returns sessionResponse{User: *sessionUserResponse, CanCreateApps bool}
	var me struct {
		User struct {
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.User.Username != "__deploy__" || me.User.Role != "developer" {
		t.Errorf("/me = %+v, want user.username=__deploy__ user.role=developer", me)
	}
}

func TestDeployToken_RejectsWrongToken(t *testing.T) {
	srv, store := newTestServer(t)
	syntheticUser, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	raw := "shk_" + strings.Repeat("a", 64)
	srv.SetDeployToken(auth.NewDeployToken(raw, &auth.ContextUser{
		ID: syntheticUser.ID, Username: syntheticUser.Username, Role: syntheticUser.Role,
	}))

	wrong := "shk_" + strings.Repeat("b", 64)
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Authorization", "Token "+wrong)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

func TestDeployToken_NotConfiguredRejectsAnyToken(t *testing.T) {
	srv, _ := newTestServer(t) // no SetDeployToken call

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Authorization", "Token shk_"+strings.Repeat("a", 64))
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 when deploy token is unset", rec.Code)
	}
}

func TestDeployToken_DoesNotAppearInTokensList(t *testing.T) {
	srv, store := newTestServer(t)
	syntheticUser, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	raw := "shk_" + strings.Repeat("a", 64)
	srv.SetDeployToken(auth.NewDeployToken(raw, &auth.ContextUser{
		ID: syntheticUser.ID, Username: syntheticUser.Username, Role: syntheticUser.Role,
	}))

	req := httptest.NewRequest("GET", "/api/tokens", nil)
	req.Header.Set("Authorization", "Token "+raw)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	env := decodeEnvelope(t, rec)
	if items, _ := env["items"].([]any); len(items) != 0 {
		t.Errorf("tokens list = %v, want empty (deploy token must not appear)", items)
	}
}

func TestDeployToken_CannotCreateDBToken(t *testing.T) {
	srv, store := newTestServer(t)
	syntheticUser, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	raw := "shk_" + strings.Repeat("a", 64)
	srv.SetDeployToken(auth.NewDeployToken(raw, &auth.ContextUser{
		ID: syntheticUser.ID, Username: syntheticUser.Username, Role: syntheticUser.Role,
	}))

	body := strings.NewReader(`{"name":"ci-persist"}`)
	req := httptest.NewRequest("POST", "/api/tokens", body)
	req.Header.Set("Authorization", "Token "+raw)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	keys, _ := store.ListAPIKeys(syntheticUser.ID)
	if len(keys) != 0 {
		t.Errorf("system user owns %d API keys, want 0", len(keys))
	}
}

func TestDeployToken_CannotCreateDBToken_EmptyBody(t *testing.T) {
	srv, store := newTestServer(t)
	syntheticUser, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	raw := "shk_" + strings.Repeat("a", 64)
	srv.SetDeployToken(auth.NewDeployToken(raw, &auth.ContextUser{
		ID: syntheticUser.ID, Username: syntheticUser.Username, Role: syntheticUser.Role,
	}))

	req := httptest.NewRequest("POST", "/api/tokens", nil)
	req.Header.Set("Authorization", "Token "+raw)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403 (identity check must precede body parse)", rec.Code)
	}
}

func TestKeyLookup_RejectsDBKeysOwnedBySystemUser(t *testing.T) {
	srv, store := newTestServer(t)
	syntheticUser, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}

	// Smuggle a DB-backed key directly past the handler guard, simulating a
	// pre-existing row from before this protection landed.
	raw := "shk_" + strings.Repeat("e", 64)
	if _, _, err := store.CreateAPIKey(db.CreateAPIKeyParams{
		UserID:  syntheticUser.ID,
		KeyHash: auth.HashAPIKey(raw),
		Name:    "leftover",
	}); err != nil {
		t.Fatal(err)
	}

	// No SetDeployToken — env token is unset, so only DB-keys would authenticate.
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Authorization", "Token "+raw)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 for system-user-owned DB key", rec.Code)
	}
}

func TestMe_DoesNotRefreshCookieForTokenAuth(t *testing.T) {
	srv, store := newTestServer(t)
	hash, err := testHashPassword("pass")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateUser(db.CreateUserParams{
		Username: "alice", PasswordHash: hash, Role: "developer",
	}); err != nil {
		t.Fatal(err)
	}
	u, _ := store.GetUserByUsername("alice")
	raw := "shk_" + strings.Repeat("f", 64)
	if _, _, err := store.CreateAPIKey(db.CreateAPIKeyParams{
		UserID: u.ID, KeyHash: auth.HashAPIKey(raw), Name: "ci",
	}); err != nil {
		t.Fatal(err)
	}

	// Some stale session cookie unrelated to alice — Token auth must win and
	// the response must NOT mint a new session cookie for alice.
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Authorization", "Token "+raw)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "stale-junk"})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			t.Errorf("Token auth must not set session cookie; got %s=%s", c.Name, c.Value)
		}
	}
}

func TestMe_RefreshesCookieForCookieAuth(t *testing.T) {
	srv, store := newTestServer(t)
	jwt, _ := seedUserAndJWT(t, store, "bob", "developer")

	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: jwt})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	found := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			found = true
			break
		}
	}
	if !found {
		t.Error("cookie auth should slide the session window via Set-Cookie")
	}
}

// Mirror image: an attacker who can reach us directly (i.e. peer is NOT in
// TrustedProxyNets) cannot fake X-Forwarded-Host to bypass the same-origin
// check. The header is ignored, the comparison falls back to r.Host, and the
// foreign Origin is rejected.
func TestSessionHandoff_IgnoresXForwardedHostFromUntrustedPeer(t *testing.T) {
	srv, store := newTestServerWithTrustedProxies(t, []string{"127.0.0.0/8"})
	token, _ := seedUserAndJWT(t, store, "alice", "developer")
	claims, _ := auth.ValidateJWT(token, "test-secret", nil)

	form := bytes.NewBufferString("next=%2Fapp%2Fsecret%2F")
	req := httptest.NewRequest("POST", "/api/auth/handoff", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.7:44444" // public peer, not a trusted proxy
	req.Host = "hub.example.com"
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	req.Header.Set("Origin", "https://evil.example.com")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: token})
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("untrusted-peer XFH spoof = %d, want 403", rec.Code)
	}
	revoked, _ := store.IsTokenRevoked(claims.ID)
	if revoked {
		t.Error("rejected handoff must not revoke the JWT")
	}
}
