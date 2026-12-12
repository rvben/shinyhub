package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

// newManagerTestServer creates a test server with a real in-memory process manager.
func newManagerTestServer(t *testing.T) (*api.Server, *db.Store, *process.Manager) {
	t.Helper()
	appsDir := t.TempDir()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: appsDir},
	}
	mgr := process.NewManager(appsDir, process.NewNativeRuntime())
	srv := api.NewStandalone(cfg, store, mgr, nil)
	return srv, store, mgr
}

// decodeEnvelope reads a recorder body into the standard list envelope
// {items,total,limit,offset}. Shared by the external (api_test) list tests.
func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var env map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&env); err != nil {
		t.Fatalf("decode envelope: %v (body=%q)", err, rec.Body.String())
	}
	return env
}

func authedRequest(t *testing.T, method, path string, body []byte, token string) *http.Request {
	t.Helper()
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestListApps(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})

	token, _ := auth.IssueJWT(1, "bob", "admin", "test-secret")
	req := authedRequest(t, "GET", "/api/apps", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if _, ok := env["items"].([]any); !ok {
		t.Fatalf("apps list must be the {items,...} envelope; body=%q", rec.Body.String())
	}
	// empty list is fine
}

func TestListAppsResolvesEffectiveResourceDefaults(t *testing.T) {
	srv, store := newTestServer(t)
	srv.Config().Runtime.Docker.DefaultMemoryMB = 768
	srv.Config().Runtime.Docker.DefaultCPUPercent = 125
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "inherited", Name: "Inherited", OwnerID: owner.ID})

	read := func() db.App {
		t.Helper()
		token, _ := auth.IssueJWT(owner.ID, owner.Username, owner.Role, "test-secret")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, "GET", "/api/apps", nil, token))
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d: %s", rec.Code, rec.Body.String())
		}
		var env struct {
			Items []db.App `json:"items"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&env); err != nil || len(env.Items) != 1 {
			t.Fatalf("decode list: items=%d err=%v", len(env.Items), err)
		}
		return env.Items[0]
	}

	got := read()
	if got.EffectiveMemoryLimitMB != 768 || got.EffectiveCPUQuotaPercent != 125 {
		t.Fatalf("inherited effective limits = %d MB/%d%%, want 768 MB/125%%", got.EffectiveMemoryLimitMB, got.EffectiveCPUQuotaPercent)
	}

	zero := 0
	if _, err := store.PatchAppSettings(db.PatchAppSettingsParams{
		Slug: "inherited", SetMemoryLimitMB: true, MemoryLimitMB: &zero,
		SetCPUQuotaPercent: true, CPUQuotaPercent: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	got = read()
	if got.EffectiveMemoryLimitMB != 0 || got.EffectiveCPUQuotaPercent != 0 {
		t.Fatalf("explicit unlimited limits = %d MB/%d%%, want 0/0", got.EffectiveMemoryLimitMB, got.EffectiveCPUQuotaPercent)
	}
}

// Status is an observation, not merely the stored lifecycle intent: a crashed
// desired-running replica must never masquerade as hibernated, and an app with
// no process must not claim to be running. List and detail must agree.
func TestAppsStatusAndCountsFollowReplicaReality(t *testing.T) {
	srv, store, _ := newManagerTestServer(t)
	srv.Config().Lifecycle.HibernateTimeout = 10 * time.Minute
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "crashed", Name: "Crashed", OwnerID: owner.ID})
	store.CreateApp(db.CreateAppParams{Slug: "empty", Name: "Empty", OwnerID: owner.ID})
	crashed, _ := store.GetAppBySlug("crashed")
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "crashed", Status: "hibernated"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: crashed.ID, Index: 0, Status: "crashed", DesiredState: "running",
		Signal: "SIGKILL", Reason: "kernel OOM-killed replica",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "empty", Status: "running"}); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	check := func(slug string, got db.App) {
		t.Helper()
		switch slug {
		case "crashed":
			if got.Status != "crashed" || got.DesiredStatus != "hibernated" {
				t.Errorf("crashed status/desired = %q/%q, want crashed/hibernated", got.Status, got.DesiredStatus)
			}
			if got.ReplicasRunning != 0 || got.EffectiveHibernateTimeoutMinutes != 10 {
				t.Errorf("crashed running/effective timeout = %d/%g, want 0/10", got.ReplicasRunning, got.EffectiveHibernateTimeoutMinutes)
			}
			if got.LastReplicaError != "kernel OOM-killed replica" {
				t.Errorf("last_replica_error = %q", got.LastReplicaError)
			}
		case "empty":
			if got.Status == "running" || got.ReplicasRunning != 0 {
				t.Errorf("empty status/running = %q/%d; zero-process app must not report running", got.Status, got.ReplicasRunning)
			}
		}
	}

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, "GET", "/api/apps", nil, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Items []db.App `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, app := range list.Items {
		check(app.Slug, app)
	}

	for _, slug := range []string{"crashed", "empty"} {
		rec = httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, "GET", "/api/apps/"+slug, nil, token))
		if rec.Code != http.StatusOK {
			t.Fatalf("show %s: %d: %s", slug, rec.Code, rec.Body.String())
		}
		var detail struct {
			App db.App `json:"app"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		check(slug, detail.App)
	}
}

func TestUnauthenticatedRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	req := httptest.NewRequest("GET", "/api/apps", nil) // no auth header
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for unauthenticated request, got %d", rec.Code)
	}
}

func TestCreateApp(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	token, _ := auth.IssueJWT(1, "bob", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"slug": "new-app", "name": "New App"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != 201 {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPatchApp_SetHibernateTimeout(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body, _ := json.Marshal(map[string]any{"hibernate_timeout_minutes": 60})
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	json.NewDecoder(rec.Body).Decode(&resp)
	respApp := resp["app"].(map[string]any)
	if respApp["hibernate_timeout_minutes"] != float64(60) {
		t.Errorf("expected hibernate_timeout_minutes=60 in response, got %v", respApp["hibernate_timeout_minutes"])
	}
	app, _ := store.GetAppBySlug("myapp")
	if app.HibernateTimeoutMinutes == nil || *app.HibernateTimeoutMinutes != 60 {
		t.Errorf("DB not updated: got %v", app.HibernateTimeoutMinutes)
	}
}

func TestPatchApp_NotFound(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")

	body, _ := json.Marshal(map[string]any{"hibernate_timeout_minutes": 30})
	req := authedRequest(t, "PATCH", "/api/apps/nonexistent", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for nonexistent slug, got %d", rec.Code)
	}
}

func TestPatchApp_ResetToGlobalDefault(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body := []byte(`{"hibernate_timeout_minutes": null}`)
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	app, _ := store.GetAppBySlug("myapp")
	if app.HibernateTimeoutMinutes != nil {
		t.Errorf("expected nil (global default), got %v", app.HibernateTimeoutMinutes)
	}
}

// hibernate_timeout_minutes=0 disables hibernation for the app and is distinct
// from null (use global default). The UI's "Never hibernate" radio sends 0.
func TestPatchApp_NeverHibernate(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body, _ := json.Marshal(map[string]any{"hibernate_timeout_minutes": 0})
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	json.NewDecoder(rec.Body).Decode(&resp)
	respApp := resp["app"].(map[string]any)
	if respApp["hibernate_timeout_minutes"] != float64(0) {
		t.Errorf("expected hibernate_timeout_minutes=0 in response, got %v", respApp["hibernate_timeout_minutes"])
	}
	app, _ := store.GetAppBySlug("myapp")
	if app.HibernateTimeoutMinutes == nil || *app.HibernateTimeoutMinutes != 0 {
		t.Errorf("expected DB value 0 (never hibernate), got %v", app.HibernateTimeoutMinutes)
	}
}

func TestPatchApp_HibernateTimeoutRejectsNegative(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body := []byte(`{"hibernate_timeout_minutes": -5}`)
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative timeout, got %d: %s", rec.Code, rec.Body.String())
	}
	app, _ := store.GetAppBySlug("myapp")
	if app.HibernateTimeoutMinutes != nil {
		t.Errorf("expected DB unchanged on rejection, got %v", app.HibernateTimeoutMinutes)
	}
}

func TestPatchApp_HibernateTimeoutRejectsNonInteger(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body := []byte(`{"hibernate_timeout_minutes": "60"}`)
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for string value, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestListApps_FilteredByAccess(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "viewer", PasswordHash: hash, Role: "viewer"})

	owner, _ := store.GetUserByUsername("owner")
	viewer, _ := store.GetUserByUsername("viewer")

	if _, err := store.CreateApp(db.CreateAppParams{Slug: "public-app", Name: "Public App", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAppAccess("public-app", "public"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "private-app", Name: "Private App", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "shared-app", Name: "Shared App", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAppAccess("shared-app", "shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccess("shared-app", viewer.ID); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(viewer.ID, "viewer", "viewer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var env struct {
		Items []db.App `json:"items"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&env); err != nil {
		t.Fatalf("decode apps: %v", err)
	}
	if len(env.Items) != 2 {
		t.Fatalf("expected 2 visible apps, got %d", len(env.Items))
	}
	for _, app := range env.Items {
		if app.Slug == "private-app" {
			t.Fatalf("viewer should not see private-app: %+v", env.Items)
		}
	}
}

func TestListAppsIncludesPerAppManageCapability(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "manager", PasswordHash: hash, Role: "viewer"})
	store.CreateUser(db.CreateUserParams{Username: "reader", PasswordHash: hash, Role: "viewer"})
	owner, _ := store.GetUserByUsername("owner")
	manager, _ := store.GetUserByUsername("manager")
	reader, _ := store.GetUserByUsername("reader")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "shared", Name: "Shared", OwnerID: owner.ID, Access: "shared"}); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccessWithRole("shared", manager.ID, "manager"); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccess("shared", reader.ID); err != nil {
		t.Fatal(err)
	}

	get := func(user *db.User) db.App {
		t.Helper()
		token, _ := auth.IssueJWT(user.ID, user.Username, user.Role, "test-secret")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, "GET", "/api/apps", nil, token))
		if rec.Code != http.StatusOK {
			t.Fatalf("list for %s: %d: %s", user.Username, rec.Code, rec.Body.String())
		}
		var env struct {
			Items []db.App `json:"items"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&env); err != nil || len(env.Items) != 1 {
			t.Fatalf("decode for %s: items=%d err=%v", user.Username, len(env.Items), err)
		}
		return env.Items[0]
	}

	if !get(manager).CanManage {
		t.Error("direct app manager must receive can_manage=true on the Apps list")
	}
	if get(reader).CanManage {
		t.Error("view-only member must receive can_manage=false on the Apps list")
	}
}

func TestCreateApp_ViewerForbidden(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "viewonly", PasswordHash: hash, Role: "viewer"})

	token, _ := auth.IssueJWT(1, "viewonly", "viewer", "test-secret")
	body, _ := json.Marshal(map[string]string{"slug": "new-app", "name": "New App"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGetApp_NotFoundWhenNoAccess(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "viewer", PasswordHash: hash, Role: "viewer"})
	owner, _ := store.GetUserByUsername("owner")
	viewer, _ := store.GetUserByUsername("viewer")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "secret", Name: "Secret", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(viewer.ID, "viewer", "viewer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/secret", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	// 404 prevents confirming that the private slug exists to unauthorized users.
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestGetApp_GrantedMemberCanView anchors the contract for requireViewApp:
// a user granted explicit access to a shared app can retrieve it.
// This test exists to guard the requireViewApp → requireManageApp refactoring
// that eliminates the redundant auth.UserFromContext call in requireManageApp.
func TestGetApp_GrantedMemberCanView(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "member", PasswordHash: hash, Role: "viewer"})
	owner, _ := store.GetUserByUsername("owner")
	member, _ := store.GetUserByUsername("member")

	if _, err := store.CreateApp(db.CreateAppParams{Slug: "shared", Name: "Shared", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAppAccess("shared", "shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccess("shared", member.ID); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(member.ID, "member", "viewer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/shared", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for granted member viewing shared app, got %d: %s",
			rec.Code, rec.Body.String())
	}
}

func TestPatchApp_ForbiddenForNonOwner(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "member", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	member, _ := store.GetUserByUsername("member")

	if _, err := store.CreateApp(db.CreateAppParams{Slug: "shared", Name: "Shared", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAppAccess("shared", "shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccess("shared", member.ID); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(member.ID, "member", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"hibernate_timeout_minutes": 10})
	req := authedRequest(t, "PATCH", "/api/apps/shared", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGetMembers_Empty(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/myapp/members", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if members, _ := env["items"].([]any); len(members) != 0 {
		t.Errorf("expected empty list, got %v", members)
	}
}

func TestGetMembers_WithMembers(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "viewer"})
	owner, _ := store.GetUserByUsername("owner")
	alice, _ := store.GetUserByUsername("alice")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	store.GrantAppAccess("myapp", alice.ID)

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/myapp/members", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	membersAny, _ := env["items"].([]any)
	if len(membersAny) != 1 {
		t.Fatalf("expected 1 member, got %d", len(membersAny))
	}
	member0 := membersAny[0].(map[string]any)
	if member0["username"] != "alice" {
		t.Errorf("username = %v, want alice", member0["username"])
	}
	if member0["role"] != "viewer" {
		t.Errorf("role = %v, want viewer", member0["role"])
	}
	if member0["user_id"] != float64(alice.ID) {
		t.Errorf("user_id = %v, want %v", member0["user_id"], alice.ID)
	}
}

func TestGetMembers_Forbidden(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "other", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	other, _ := store.GetUserByUsername("other")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	store.GrantAppAccess("myapp", other.ID)

	token, _ := auth.IssueJWT(other.ID, "other", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/myapp/members", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", rec.Code)
	}
}

func TestGetMembers_NotFound(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "admin", "admin")
	req := authedRequest(t, "GET", "/api/apps/nonexistent/members", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", rec.Code)
	}
}

func TestGetUser_Found(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "developer"})
	alice, _ := store.GetUserByUsername("alice")

	token, _ := auth.IssueJWT(alice.ID, "alice", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/users/alice", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	json.NewDecoder(rec.Body).Decode(&resp)
	if resp["username"] != "alice" {
		t.Errorf("username = %v, want alice", resp["username"])
	}
}

func TestGetUser_NotFound(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "developer"})
	alice, _ := store.GetUserByUsername("alice")

	token, _ := auth.IssueJWT(alice.ID, "alice", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/users/nobody", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", rec.Code)
	}
}

func TestGetUser_Unauthenticated(t *testing.T) {
	srv, _ := newTestServer(t)
	req := httptest.NewRequest("GET", "/api/users/alice", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", rec.Code)
	}
}

func TestManagerMember_CanManage(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "mgr", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	mgr, _ := store.GetUserByUsername("mgr")

	store.CreateApp(db.CreateAppParams{Slug: "theapp", Name: "The App", OwnerID: owner.ID})
	// Grant mgr access with role=manager via direct DB insert.
	store.GrantAppAccess("theapp", mgr.ID)
	store.SetMemberRole("theapp", mgr.ID, "manager")

	token, _ := auth.IssueJWT(mgr.ID, "mgr", "developer", "test-secret")
	// PATCH /api/apps/{slug} requires manage rights.
	body, _ := json.Marshal(map[string]any{})
	req := authedRequest(t, "PATCH", "/api/apps/theapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("manager member: expected 200 on PATCH, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestViewerMember_CannotManage(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "viewer", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	viewer, _ := store.GetUserByUsername("viewer")

	store.CreateApp(db.CreateAppParams{Slug: "theapp2", Name: "The App 2", OwnerID: owner.ID})
	store.GrantAppAccess("theapp2", viewer.ID)
	// viewer has the default role="viewer" — no explicit SetMemberRole needed.

	token, _ := auth.IssueJWT(viewer.ID, "viewer", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{})
	req := authedRequest(t, "PATCH", "/api/apps/theapp2", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("viewer member: expected 403 on PATCH, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDeleteApp(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "to-delete", Name: "To Delete", OwnerID: u.ID})
	token, _ := auth.IssueJWT(u.ID, "owner", "developer", "test-secret")

	req := authedRequest(t, "DELETE", "/api/apps/to-delete", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// App should be gone.
	req = authedRequest(t, "GET", "/api/apps/to-delete", nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 after delete, got %d", rec.Code)
	}
}

func TestDeleteApp_AllowsRepairingScheduleActivation(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, _ := store.GetUserByUsername("owner")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "retired", Name: "Retired", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	app, _ := store.GetAppBySlug("retired")
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "*/15 * * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip", OnSuccess: "roll",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second)
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleID, Status: "running", Trigger: "schedule", StartedAt: now, OnSuccess: "roll",
	})
	if err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	if _, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
		RunID: runID, Status: "succeeded", FinishedAt: now, ExitCode: &exitCode,
	}); err != nil {
		t.Fatal(err)
	}
	activation, err := store.ClaimNextScheduleActivation(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeferScheduleActivation(activation.ID, "repairing", "surge retained", now, now); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(owner.ID, owner.Username, owner.Role, "test-secret")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodDelete, "/api/apps/retired", nil, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete during repairing activation = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := store.GetAppBySlug("retired"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("retired app still exists after delete: %v", err)
	}
}

func TestStopApp(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "running-app", Name: "Running App", OwnerID: u.ID})
	// Simulate a running status.
	store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "running-app", Status: "running"})
	token, _ := auth.IssueJWT(u.ID, "owner", "developer", "test-secret")

	req := authedRequest(t, "POST", "/api/apps/running-app/stop", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	json.NewDecoder(rec.Body).Decode(&resp)
	if resp["status"] != "stopped" {
		t.Errorf("expected status=stopped, got %v", resp["status"])
	}
}

func TestRollbackPost(t *testing.T) {
	srv, _ := newTestServer(t)
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	// No deployments → should get 409 Conflict (no previous deployment).
	// The goal here is just to verify POST is registered, not 405 Method Not Allowed.
	// We'll create an app but leave it undeployed.
	// Since there's no DB entry, we'll get 404 first — that's fine, POST is registered.
	req := authedRequest(t, "POST", "/api/apps/nonexistent/rollback", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	// 404 (no such app) proves POST is registered (not 405 Method Not Allowed).
	if rec.Code == http.StatusMethodNotAllowed {
		t.Errorf("POST /rollback should be registered, got 405")
	}
}

func TestRevokeAppAccess_PathParam(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "alice", PasswordHash: hash, Role: "viewer"})
	owner, _ := store.GetUserByUsername("owner")
	alice, _ := store.GetUserByUsername("alice")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	store.GrantAppAccess("myapp", alice.ID)

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	path := fmt.Sprintf("/api/apps/myapp/members/%d", alice.ID)
	req := authedRequest(t, "DELETE", path, nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// Member should be gone.
	members, _ := store.GetAppMembers("myapp")
	if len(members) != 0 {
		t.Errorf("expected 0 members after revoke, got %d", len(members))
	}
}

func TestListDeployments(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("myapp")

	// Insert a deployment row directly.
	_, err := store.DB().Exec(
		`INSERT INTO deployments (app_id, version, bundle_dir, status) VALUES (?, ?, ?, ?)`,
		app.ID, "v1", "/tmp/v1", "pending",
	)
	if err != nil {
		t.Fatalf("insert deployment: %v", err)
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/myapp/deployments", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	deployments, _ := env["items"].([]any)
	if len(deployments) != 1 {
		t.Fatalf("expected 1 deployment, got %d (env=%v)", len(deployments), env)
	}
	if env["total"] != float64(1) {
		t.Errorf("total = %v, want 1", env["total"])
	}
	first := deployments[0].(map[string]any)
	if first["version"] != "v1" {
		t.Errorf("version = %v, want v1", first["version"])
	}
}

// TestDeploymentReleaseNumbers verifies the human-friendly release number flows
// through the API: the deployments list ranks succeeded rows (null for failed),
// and the app detail envelope carries the current release_number + released_at.
func TestDeploymentReleaseNumbers(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("myapp")

	insert := func(version, status string) {
		if _, err := store.DB().Exec(
			`INSERT INTO deployments (app_id, version, bundle_dir, status) VALUES (?, ?, ?, ?)`,
			app.ID, version, "/tmp/"+version, status); err != nil {
			t.Fatalf("insert %s: %v", version, err)
		}
	}
	insert("100", "succeeded") // v1
	insert("150", "failed")    // failed attempt → no release number
	insert("200", "succeeded") // v2

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")

	// Deployments list: release_number per row, newest-first by id.
	req := authedRequest(t, "GET", "/api/apps/myapp/deployments", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("deployments: %d %s", rec.Code, rec.Body.String())
	}
	depsEnv := decodeEnvelope(t, rec)
	depsAny, _ := depsEnv["items"].([]any)
	if len(depsAny) != 3 {
		t.Fatalf("got %d deployments, want 3", len(depsAny))
	}
	deps := make([]map[string]any, len(depsAny))
	for i, d := range depsAny {
		deps[i] = d.(map[string]any)
	}
	if deps[0]["release_number"] != float64(2) {
		t.Errorf("newest (v2) release_number = %v, want 2", deps[0]["release_number"])
	}
	if deps[1]["release_number"] != nil {
		t.Errorf("failed row release_number = %v, want null", deps[1]["release_number"])
	}
	if deps[2]["release_number"] != float64(1) {
		t.Errorf("oldest (v1) release_number = %v, want 1", deps[2]["release_number"])
	}

	// Detail envelope: current release_number + released_at.
	req = authedRequest(t, "GET", "/api/apps/myapp", nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get app: %d %s", rec.Code, rec.Body.String())
	}
	var env map[string]any
	json.NewDecoder(rec.Body).Decode(&env)
	if env["release_number"] != float64(2) {
		t.Errorf("envelope release_number = %v, want 2", env["release_number"])
	}
	if _, ok := env["released_at"]; !ok {
		t.Error("envelope missing released_at")
	}
}

func TestAppReleaseAfterRollingRestart(t *testing.T) {
	srv, store := newTestServer(t)
	owner, token := mkUser(t, store, "owner", "developer")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	release, err := store.BeginDeploymentWithOrigin(app.ID, "100", t.TempDir(), "", nil,
		db.DeploymentOrigin{Kind: db.DeploymentOriginDirect, Channel: db.DeploymentChannelCLI, Actor: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetDeploymentDigest(release.ID, "sha256:example"); err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(release.ID); err != nil {
		t.Fatal(err)
	}
	// Give the original release and the restart distinct timestamps even on
	// databases with second-resolution deployment timestamps.
	if _, err := store.DB().Exec("UPDATE deployments SET created_at = '2025-01-01 00:00:00' WHERE id = ?", release.ID); err != nil {
		t.Fatal(err)
	}
	detail := func() map[string]any {
		t.Helper()
		rec := do(t, srv, http.MethodGet, "/api/apps/demo", token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("detail: %d %s", rec.Code, rec.Body.String())
		}
		return decodeEnvelope(t, rec)
	}
	before := detail()
	if before["release_number"] != float64(1) || before["released_version"] != "100" || before["released_at"] == nil || before["deployment_provenance"] == nil {
		t.Fatal("expected an attributed first release")
	}
	roll, err := store.EnqueueRollingRestart(app, release)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := store.ActivationDeployment(roll.ID, release)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(candidate.ID); err != nil {
		t.Fatal(err)
	}
	serving, err := store.GetServingDeployment(app.ID)
	if err != nil || serving.ID != candidate.ID {
		t.Fatalf("restart did not change the serving generation: %v", err)
	}
	after := detail()
	for _, field := range []string{"release_number", "released_at", "released_version", "deployment_provenance"} {
		if !reflect.DeepEqual(after[field], before[field]) {
			t.Errorf("restart changed %s from %v to %v", field, before[field], after[field])
		}
	}
}

func TestRollbackApp_ToSpecificDeployment(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, _ := store.GetUserByUsername("owner")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	app, _ := store.GetAppBySlug("myapp")

	dep1, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v1", BundleDir: "/tmp/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v2", BundleDir: "/tmp/v2"}); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"deployment_id": dep1.ID})
	req := authedRequest(t, "POST", "/api/apps/myapp/rollback", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	// No real process manager, so expect 503 — proves the deployment was found
	// and the handler tried to use it. 400/404 would mean it was rejected.
	if rec.Code == http.StatusBadRequest || rec.Code == http.StatusNotFound {
		t.Errorf("unexpected error for valid deployment_id: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRollbackApp_ToInvalidDeployment(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, _ := store.GetUserByUsername("owner")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"deployment_id": int64(9999)})
	req := authedRequest(t, "POST", "/api/apps/myapp/rollback", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for invalid deployment_id, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestListDeployments_EmptySlice(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/myapp/deployments", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// Empty list still uses the standard envelope with items:[] (never null).
	env := decodeEnvelope(t, rec)
	items, ok := env["items"].([]any)
	if !ok {
		t.Fatalf("items must be [] not null; body=%q", rec.Body.String())
	}
	if len(items) != 0 {
		t.Errorf("expected empty items, got %d", len(items))
	}
	if env["total"] != float64(0) {
		t.Errorf("total = %v, want 0", env["total"])
	}
}

// TestListDeployments_ServerPagination verifies the deployments endpoint honours
// ?limit=&offset= server-side and reports the full total alongside the page.
func TestListDeployments_ServerPagination(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("myapp")

	for i := 0; i < 5; i++ {
		if _, err := store.DB().Exec(
			`INSERT INTO deployments (app_id, version, bundle_dir, status) VALUES (?, ?, ?, ?)`,
			app.ID, fmt.Sprintf("v%d", i), fmt.Sprintf("/tmp/v%d", i), "succeeded"); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/myapp/deployments?limit=2&offset=1", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	items, _ := env["items"].([]any)
	if len(items) != 2 {
		t.Errorf("page size = %d, want 2", len(items))
	}
	if env["total"] != float64(5) {
		t.Errorf("total = %v, want 5 (full set, not page)", env["total"])
	}
	if env["limit"] != float64(2) || env["offset"] != float64(1) {
		t.Errorf("limit/offset = %v/%v, want 2/1", env["limit"], env["offset"])
	}
}

func TestPatchApp_UpdateName(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "Old Name", OwnerID: owner.ID})
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"name": "New Name"})
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	json.NewDecoder(rec.Body).Decode(&resp)
	respApp := resp["app"].(map[string]any)
	if respApp["name"] != "New Name" {
		t.Errorf("name = %v, want 'New Name'", respApp["name"])
	}
	app, _ := store.GetAppBySlug("myapp")
	if app.Name != "New Name" {
		t.Errorf("DB name = %q, want %q", app.Name, "New Name")
	}
}

func TestPatchApp_UpdateDescription(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")

	patch := func(t *testing.T, desc string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"description": desc})
		req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}

	// Set, then clear.
	if rec := patch(t, "  Sales metrics dashboard  "); rec.Code != http.StatusOK {
		t.Fatalf("set: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if app, _ := store.GetAppBySlug("myapp"); app.Description != "Sales metrics dashboard" {
		t.Errorf("description = %q, want trimmed %q", app.Description, "Sales metrics dashboard")
	}
	if rec := patch(t, ""); rec.Code != http.StatusOK {
		t.Fatalf("clear: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if app, _ := store.GetAppBySlug("myapp"); app.Description != "" {
		t.Errorf("description = %q, want empty after clear", app.Description)
	}

	// A 280-character multi-byte description (each "é" is 2 UTF-8 bytes, so 560
	// bytes) is accepted: the limit is counted in characters, not bytes.
	multibyte := strings.Repeat("é", 280)
	if rec := patch(t, multibyte); rec.Code != http.StatusOK {
		t.Fatalf("280-rune multibyte: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if app, _ := store.GetAppBySlug("myapp"); app.Description != multibyte {
		t.Errorf("multibyte description not persisted intact")
	}

	// 281 characters is rejected.
	if rec := patch(t, strings.Repeat("a", 281)); rec.Code != http.StatusBadRequest {
		t.Errorf("281 chars: expected 400, got %d", rec.Code)
	}
}

func TestPatchApp_UpdateProjectSlug(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")

	// Set project slug.
	body, _ := json.Marshal(map[string]string{"project_slug": "analytics"})
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	app, _ := store.GetAppBySlug("myapp")
	if app.ProjectSlug != "analytics" {
		t.Errorf("project_slug = %q, want %q", app.ProjectSlug, "analytics")
	}

	// Clear project slug with empty string.
	body, _ = json.Marshal(map[string]string{"project_slug": ""})
	req = authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on clear, got %d: %s", rec.Code, rec.Body.String())
	}
	app, _ = store.GetAppBySlug("myapp")
	if app.ProjectSlug != "" {
		t.Errorf("project_slug = %q, want empty", app.ProjectSlug)
	}
}

func TestRollbackApp_DeploymentFromOtherApp(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")

	// Create two apps.
	store.CreateApp(db.CreateAppParams{Slug: "app-a", Name: "App A", OwnerID: owner.ID})
	store.CreateApp(db.CreateAppParams{Slug: "app-b", Name: "App B", OwnerID: owner.ID})
	appB, _ := store.GetAppBySlug("app-b")

	// Create a deployment for app-b.
	dep, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: appB.ID, Version: "v1", BundleDir: "/tmp/b-v1",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Try to roll back app-a using app-b's deployment ID.
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"deployment_id": dep.ID})
	req := authedRequest(t, "POST", "/api/apps/app-a/rollback", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 when using deployment from another app, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRollbackApp_NoPreviousDeployment(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	// Create exactly one deployment so there's no "previous" to roll back to.
	app, _ := store.GetAppBySlug("myapp")
	store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v1", BundleDir: "/tmp/v1"})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	// Empty body = use previous deployment.
	req := authedRequest(t, "POST", "/api/apps/myapp/rollback", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 Conflict when no previous deployment, got %d %s", rec.Code, rec.Body.String())
	}
}

// TestRollbackApp_DefaultAfterFailedDeploy guards that when the most recent
// deploy ATTEMPT failed (and was therefore never promoted — the app is still
// running the last succeeded deployment), a default `rollback` does not return
// the misleading bare "no previous deployment to roll back to". The operator
// sees the failed attempt at the top of `apps deployments` and reaches for
// rollback; the response must explain the app is already on the last good
// deployment and point at `--to <id>`.
func TestRollbackApp_DefaultAfterFailedDeploy(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("myapp")
	// v1 succeeded (the last good, still live); v2 failed (never promoted).
	store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v1", BundleDir: "/tmp/v1"})
	store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v2", BundleDir: "/tmp/v2", Status: db.DeploymentFailed})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "POST", "/api/apps/myapp/rollback", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "no previous deployment to roll back to") {
		t.Errorf("message must not be the misleading generic one after a failed deploy: %s", body)
	}
	if !strings.Contains(body, "last succeeded deployment") {
		t.Errorf("message should explain the app is already on the last succeeded deployment: %s", body)
	}
}

// TestRollbackApp_MissingBundleRefusesBeforeStop guards against a regression
// where the rollback handler called manager.Stop and proxy.Deregister before
// validating that the target deployment's bundle directory still existed on
// disk. If the bundle had been pruned out from under us the deploy would then
// fail and the live app would already be down with no path back to running.
func TestRollbackApp_MissingBundleRefusesBeforeStop(t *testing.T) {
	srv, store, _ := newManagerTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("myapp")

	// Older deployment points at a directory that no longer exists.
	missingDir := filepath.Join(t.TempDir(), "deleted-bundle")
	missingDep, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: app.ID, Version: "v1", BundleDir: missingDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Newer deployment has a real (empty) directory so it's "current".
	currentDir := t.TempDir()
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: app.ID, Version: "v2", BundleDir: currentDir,
	}); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"deployment_id": missingDep.ID})
	req := authedRequest(t, "POST", "/api/apps/myapp/rollback", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when target bundle is missing, got %d %s", rec.Code, rec.Body.String())
	}
}

// TestRollbackApp_BundlePathIsFileRefuses also rejects a deployment whose
// recorded BundleDir resolves to a file rather than a directory — same
// safety reason as above.
func TestRollbackApp_BundlePathIsFileRefuses(t *testing.T) {
	srv, store, _ := newManagerTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("myapp")

	// "Bundle" is actually a regular file (corrupted state).
	bogus := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(bogus, []byte("oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	dep, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: app.ID, Version: "v1", BundleDir: bogus,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{
		AppID: app.ID, Version: "v2", BundleDir: t.TempDir(),
	}); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"deployment_id": dep.ID})
	req := authedRequest(t, "POST", "/api/apps/myapp/rollback", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when bundle path is a file, got %d %s", rec.Code, rec.Body.String())
	}
}

// loginAsAdmin returns a valid JWT token for user ID 1 with the admin role.
// The caller must have already created the admin user in the store before calling this.
func loginAsAdmin(t *testing.T, _ *api.Server) string {
	t.Helper()
	token, err := auth.IssueJWT(1, "admin", "admin", "test-secret")
	if err != nil {
		t.Fatalf("loginAsAdmin: IssueJWT: %v", err)
	}
	return token
}

// createApp creates an app with the given slug via the API and fails the test on error.
func createApp(t *testing.T, srv *api.Server, token, slug string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"slug": slug, "name": slug})
	req := httptest.NewRequest(http.MethodPost, "/api/apps", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("createApp(%q): expected 201, got %d: %s", slug, rr.Code, rr.Body.String())
	}
}

func TestPatchAppResourceLimits(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token := loginAsAdmin(t, srv)
	createApp(t, srv, token, "my-app")

	// Set limits.
	patch := map[string]any{"memory_limit_mb": 256, "cpu_quota_percent": 50}
	body, _ := json.Marshal(patch)
	req := httptest.NewRequest(http.MethodPatch, "/api/apps/my-app", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify via GET.
	req = httptest.NewRequest(http.MethodGet, "/api/apps/my-app", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	var getResp map[string]any
	json.NewDecoder(rr.Body).Decode(&getResp)
	app := getResp["app"].(map[string]any)
	if app["memory_limit_mb"] != float64(256) {
		t.Errorf("expected memory_limit_mb=256, got %v", app["memory_limit_mb"])
	}
	if app["cpu_quota_percent"] != float64(50) {
		t.Errorf("expected cpu_quota_percent=50, got %v", app["cpu_quota_percent"])
	}
}

// TestPatchAppResourceLimits_CPUAboveOneCore verifies that cpu_quota_percent
// above 100 (multiple cores, e.g. 150 = 1.5 cores) is accepted on a non-Fargate
// host, while a value past the 6400 (64-core) ceiling is rejected.
func TestPatchAppResourceLimits_CPUAboveOneCore(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token := loginAsAdmin(t, srv)
	createApp(t, srv, token, "my-app")

	patch := func(body map[string]any) int {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPatch, "/api/apps/my-app", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		return rr.Code
	}

	if code := patch(map[string]any{"cpu_quota_percent": 150}); code != http.StatusOK {
		t.Errorf("cpu_quota_percent=150 (1.5 cores): got %d, want 200", code)
	}
	if code := patch(map[string]any{"cpu_quota_percent": 6400}); code != http.StatusOK {
		t.Errorf("cpu_quota_percent=6400 (64 cores): got %d, want 200", code)
	}
	if code := patch(map[string]any{"cpu_quota_percent": 6401}); code != http.StatusBadRequest {
		t.Errorf("cpu_quota_percent=6401 (over ceiling): got %d, want 400", code)
	}
}

// TestPatchAppResourceLimits_MemoryUpperBound verifies the API rejects an absurd
// memory_limit_mb (which would overflow when a runtime multiplies MiB to bytes)
// while still accepting the 1 TiB ceiling. The historical >=0 floor is preserved.
func TestPatchAppResourceLimits_MemoryUpperBound(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token := loginAsAdmin(t, srv)
	createApp(t, srv, token, "my-app")

	patch := func(body map[string]any) int {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPatch, "/api/apps/my-app", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		return rr.Code
	}

	if code := patch(map[string]any{"memory_limit_mb": 1048576}); code != http.StatusOK {
		t.Errorf("memory_limit_mb=1048576 (1 TiB): got %d, want 200", code)
	}
	if code := patch(map[string]any{"memory_limit_mb": 1048577}); code != http.StatusBadRequest {
		t.Errorf("memory_limit_mb=1048577 (over ceiling): got %d, want 400", code)
	}
	if code := patch(map[string]any{"memory_limit_mb": 8}); code != http.StatusOK {
		t.Errorf("memory_limit_mb=8 (small but allowed via API): got %d, want 200", code)
	}
}

// TestPatchAppResourceLimits_NoOpDoesNotAudit verifies that a resource-only PATCH
// that changes nothing logs no update_app audit event (and, by the same gate,
// triggers no redeploy), while a real change does log one naming the field.
func TestPatchAppResourceLimits_NoOpDoesNotAudit(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token := loginAsAdmin(t, srv)
	createApp(t, srv, token, "my-app")

	patch := func(body map[string]any) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPatch, "/api/apps/my-app", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("PATCH %v: got %d: %s", body, rr.Code, rr.Body.String())
		}
	}
	countUpdateApp := func() int {
		events, _ := store.ListAuditEvents("", 50, 0)
		n := 0
		for _, e := range events {
			if e.Action == "update_app" && e.ResourceID == "my-app" {
				n++
			}
		}
		return n
	}

	// cpu_quota_percent starts NULL; setting it to null again is a no-op.
	patch(map[string]any{"cpu_quota_percent": nil})
	if n := countUpdateApp(); n != 0 {
		t.Errorf("no-op resource PATCH logged %d update_app events, want 0", n)
	}

	// A real change logs exactly one event naming the field.
	patch(map[string]any{"cpu_quota_percent": 150})
	if n := countUpdateApp(); n != 1 {
		t.Errorf("real resource change logged %d update_app events, want 1", n)
	}
	events, _ := store.ListAuditEvents("update_app", 10, 0)
	if len(events) == 0 || !strings.Contains(events[0].Detail, "cpu_quota_percent") {
		t.Errorf("audit detail missing cpu_quota_percent: %+v", events)
	}
}

// TestPatchAppResourceLimits_NativeMode verifies that under runtime.mode=native
// both memory_limit_mb and cpu_quota_percent are accepted (enforced via a
// per-app cgroup v2 memory.max / cpu.max).
func TestPatchAppResourceLimits_NativeMode(t *testing.T) {
	srv, store := newManagerTestServerWithRuntimeMode(t, "native")
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token := loginAsAdmin(t, srv)
	createApp(t, srv, token, "my-app")

	patch := func(body map[string]any) int {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPatch, "/api/apps/my-app", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		return rr.Code
	}

	if code := patch(map[string]any{"memory_limit_mb": 256}); code != http.StatusOK {
		t.Errorf("native memory_limit_mb: got %d, want 200 (enforced via cgroup memory.max)", code)
	}
	if code := patch(map[string]any{"cpu_quota_percent": 50}); code != http.StatusOK {
		t.Errorf("native cpu_quota_percent: got %d, want 200 (enforced via cgroup cpu.max)", code)
	}
}

func TestPatchAppResourceLimitsClear(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token := loginAsAdmin(t, srv)
	createApp(t, srv, token, "my-app")

	// Set then clear.
	for _, patch := range []map[string]any{
		{"memory_limit_mb": 256},
		{"memory_limit_mb": nil},
	} {
		body, _ := json.Marshal(patch)
		req := httptest.NewRequest(http.MethodPatch, "/api/apps/my-app", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/apps/my-app", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	var getResp map[string]any
	json.NewDecoder(rr.Body).Decode(&getResp)
	app := getResp["app"].(map[string]any)
	if app["memory_limit_mb"] != nil {
		t.Errorf("expected null memory_limit_mb after clear, got %v", app["memory_limit_mb"])
	}
}

func TestCreateApp_DuplicateSlug(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	token, _ := auth.IssueJWT(1, "bob", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"slug": "my-app", "name": "My App"})

	// First create: success
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Second create: conflict
	req = authedRequest(t, "POST", "/api/apps", body, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAppsAPI_GetIncludesReplicasStatus verifies that GET /api/apps/:slug returns
// a wrapped response with both "app" and "replicas_status" fields.
// Live manager state is merged into the DB rows when the manager is populated.
func TestAppsAPI_GetIncludesReplicasStatus(t *testing.T) {
	srv, store, mgr := newManagerTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("demo")

	// Upsert two replica DB rows.
	pid0, port0 := 111, 20001
	pid1, port1 := 222, 20002
	store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, PID: &pid0, Port: &port0, Status: "running"})
	store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 1, PID: &pid1, Port: &port1, Status: "running"})

	// Inject live state into the manager for one replica so the merge is exercised.
	mgr.ForceEntry("demo", process.ProcessInfo{Slug: "demo", Index: 0, PID: 111, Port: 20001, Status: process.StatusRunning})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/demo", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var body struct {
		App            *db.App       `json:"app"`
		ReplicasStatus []*db.Replica `json:"replicas_status"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.App == nil {
		t.Fatal("expected app in response, got nil")
	}
	if body.App.Slug != "demo" {
		t.Errorf("app.slug = %q, want %q", body.App.Slug, "demo")
	}
	if len(body.ReplicasStatus) != 2 {
		t.Fatalf("want 2 replicas_status entries, got %d", len(body.ReplicasStatus))
	}
	// Replica 0: live state should be merged in.
	if body.ReplicasStatus[0].Status != "running" {
		t.Errorf("replica 0 status = %q, want running", body.ReplicasStatus[0].Status)
	}
	if body.ReplicasStatus[0].PID == nil || *body.ReplicasStatus[0].PID != 111 {
		t.Errorf("replica 0 PID = %v, want 111", body.ReplicasStatus[0].PID)
	}
}

func TestAppsAPI_GetAttributesReplicaDataToExactProducer(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, _ := store.GetUserByUsername("owner")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "producer-data", Name: "Producer data", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	app, _ := store.GetAppBySlug("producer-data")
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "0 5 * * *", CommandJSON: `["producer"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
		OnSuccess: "roll", RollFallback: "defer",
	})
	if err != nil {
		t.Fatal(err)
	}
	deploymentID := int64(49)
	producerFingerprint := "sha256:producer-command"
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleID, Status: "running", Trigger: "deploy", StartedAt: time.Now().UTC(),
		OnSuccess: "roll", RollFallback: "defer", DeploymentID: &deploymentID,
		AppVersion: "v49", ContentDigest: "sha256:1234567890abcdef",
		ProducerFingerprint: producerFingerprint, ProducerCommandJSON: `["producer"]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	activation, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
		RunID: runID, Status: "succeeded", ExitCode: &exitCode, FinishedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if activation.SourceAppVersion != "v49" || activation.SourceContentDigest != "sha256:1234567890abcdef" ||
		activation.SourceProducerFingerprint != producerFingerprint {
		t.Fatalf("activation source = %+v", activation)
	}
	if err := store.UpsertActivationReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running", AppVersion: "v49",
	}, activation.TargetGeneration, activation.ID); err != nil {
		t.Fatal(err)
	}

	token, _ := auth.IssueJWT(owner.ID, owner.Username, owner.Role, "test-secret")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/apps/producer-data", nil, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("get app: %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		ReplicasStatus []*db.Replica `json:"replicas_status"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.ReplicasStatus) != 1 {
		t.Fatalf("replicas = %d, want 1", len(body.ReplicasStatus))
	}
	got := body.ReplicasStatus[0]
	if got.DataGeneration != activation.TargetGeneration || got.DataProducerDeploymentID == nil ||
		*got.DataProducerDeploymentID != deploymentID || got.DataProducerAppVersion != "v49" ||
		got.DataProducerContentDigest != "sha256:1234567890abcdef" || got.DataProducerFingerprint != producerFingerprint {
		t.Fatalf("replica data provenance = %+v", got)
	}
}

// newManagerTestServerWithMaxReplicas creates a test server with a specific MaxReplicas cap.
func newManagerTestServerWithMaxReplicas(t *testing.T, maxReplicas int) (*api.Server, *db.Store) {
	t.Helper()
	appsDir := t.TempDir()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: appsDir},
		Runtime: config.RuntimeConfig{MaxReplicas: maxReplicas},
	}
	srv := api.NewStandalone(cfg, store, nil, nil)
	return srv, store
}

// newTestServerWithTiers builds a server whose runtime declares two tiers
// (local/native default + burst/docker), so tests can exercise per-tier
// placement validation on PATCH.
func newTestServerWithTiers(t *testing.T) (*api.Server, *db.Store) {
	t.Helper()
	appsDir := t.TempDir()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: appsDir},
		Runtime: config.RuntimeConfig{
			MaxReplicas: 8,
			Tiers: []config.TierConfig{
				{Name: "local", Runtime: "native"},
				{Name: "burst", Runtime: "docker"},
			},
		},
	}
	srv := api.NewStandalone(cfg, store, nil, nil)
	return srv, store
}

// newManagerTestServerWithRuntimeMode builds a server whose runtime mode is set
// explicitly, so tests can exercise behavior that branches on native vs docker.
func newManagerTestServerWithRuntimeMode(t *testing.T, mode string) (*api.Server, *db.Store) {
	t.Helper()
	appsDir := t.TempDir()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: appsDir},
		Runtime: config.RuntimeConfig{Mode: mode},
	}
	srv := api.NewStandalone(cfg, store, process.NewManager(appsDir, process.NewNativeRuntime()), nil)
	return srv, store
}

// newTestServerWithDefaultReplicas creates a test server with a specific DefaultReplicas value.
func newTestServerWithDefaultReplicas(t *testing.T, defaultReplicas int) (*api.Server, *db.Store) {
	t.Helper()
	appsDir := t.TempDir()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: appsDir},
		Runtime: config.RuntimeConfig{DefaultReplicas: defaultReplicas, MaxReplicas: 32},
	}
	srv := api.NewStandalone(cfg, store, nil, nil)
	return srv, store
}

// newTestServerWithDefaultMaxSessions creates a test server with a specific
// runtime DefaultMaxSessionsPerReplica.
func newTestServerWithDefaultMaxSessions(t *testing.T, def int) (*api.Server, *db.Store) {
	t.Helper()
	appsDir := t.TempDir()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: appsDir},
		Runtime: config.RuntimeConfig{MaxReplicas: 32, DefaultMaxSessionsPerReplica: def},
	}
	srv := api.NewStandalone(cfg, store, nil, nil)
	return srv, store
}

// DEP-5: GET /api/apps/{slug} must expose the effective per-replica session cap
// (the resolved value, falling back to the runtime default when the app's own
// value is 0) so clients can render an honest admission ceiling instead of a
// bare "0".
func TestAppsAPI_GetApp_ExposesEffectiveMaxSessions(t *testing.T) {
	srv, store := newTestServerWithDefaultMaxSessions(t, 10)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	// App's own cap stays 0 (inherit the runtime default).
	store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID})
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")

	req := authedRequest(t, "GET", "/api/apps/demo", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	eff, ok := body["effective_max_sessions_per_replica"]
	if !ok {
		t.Fatal("response missing effective_max_sessions_per_replica")
	}
	if int(eff.(float64)) != 10 {
		t.Errorf("effective_max_sessions_per_replica = %v, want 10 (runtime default)", eff)
	}
}

// TestAppsAPI_PatchReplicasUpdatesCount verifies that PATCH with {"replicas": N}
// updates the DB and does not trigger a redeploy when the app is stopped.
func TestAppsAPI_PatchReplicasUpdatesCount(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID})
	// Keep status as "stopped" (default) to avoid triggering async redeployApp.

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"replicas": 3})
	req := authedRequest(t, "PATCH", "/api/apps/demo", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	got, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if got.Replicas != 3 {
		t.Errorf("want replicas=3, got %d", got.Replicas)
	}
}

// TestAppsAPI_PatchReplicasAboveMaxRejected verifies that PATCH with a replica
// count exceeding MaxReplicas returns 400.
func TestAppsAPI_PatchReplicasAboveMaxRejected(t *testing.T) {
	srv, store := newManagerTestServerWithMaxReplicas(t, 8)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"replicas": 100})
	req := authedRequest(t, "PATCH", "/api/apps/demo", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for over-cap, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAppsAPI_PatchReplicasBelowMinRejected verifies that PATCH with replicas=0 returns 400.
func TestAppsAPI_PatchReplicasBelowMinRejected(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"replicas": 0})
	req := authedRequest(t, "PATCH", "/api/apps/demo", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for replicas=0, got %d: %s", rec.Code, rec.Body.String())
	}
}

// patchTierApp is a small helper for the placement tests: it spins up a
// tier-configured server, creates an owner + app, and returns everything needed
// to issue authenticated PATCH requests.
func patchTierApp(t *testing.T) (*api.Server, *db.Store, *db.App, string) {
	t.Helper()
	srv, store := newTestServerWithTiers(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID})
	app, _ := store.GetAppBySlug("demo")
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	return srv, store, app, token
}

func patchDemo(t *testing.T, srv *api.Server, token string, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(payload)
	req := authedRequest(t, "PATCH", "/api/apps/demo", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

// TestPatchApp_SetPlacement persists a per-tier placement and derives the total
// replica count from the placement sum.
func TestPatchApp_SetPlacement(t *testing.T) {
	srv, store, _, token := patchTierApp(t)

	rec := patchDemo(t, srv, token, map[string]any{"placement": map[string]int{"local": 2, "burst": 1}})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	got, _ := store.GetAppBySlug("demo")
	if got.Replicas != 3 {
		t.Errorf("want replicas=3 (placement sum), got %d", got.Replicas)
	}
	pm := got.PlacementMap()
	if pm["local"] != 2 || pm["burst"] != 1 {
		t.Errorf("want placement {local:2, burst:1}, got %+v", pm)
	}
}

// TestPatchApp_ClearPlacement clears a stored placement with an explicit null,
// preserving the current replica count (all replicas fall back to the default tier).
func TestPatchApp_ClearPlacement(t *testing.T) {
	srv, store, app, token := patchTierApp(t)
	if err := store.SetAppPlacement(app.ID, `{"local":2,"burst":1}`, 3); err != nil {
		t.Fatalf("seed placement: %v", err)
	}

	rec := patchDemo(t, srv, token, map[string]any{"placement": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	got, _ := store.GetAppBySlug("demo")
	if len(got.PlacementMap()) != 0 {
		t.Errorf("expected placement cleared, got %+v", got.PlacementMap())
	}
	if got.Replicas != 3 {
		t.Errorf("expected replica count preserved at 3, got %d", got.Replicas)
	}
}

// TestPatchApp_PlacementUnknownTierRejected rejects a placement naming a tier
// that is not configured.
func TestPatchApp_PlacementUnknownTierRejected(t *testing.T) {
	srv, _, _, token := patchTierApp(t)
	rec := patchDemo(t, srv, token, map[string]any{"placement": map[string]int{"nope": 1}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown tier, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestPatchApp_PlacementAndReplicasConflict rejects a request that sets both
// replicas and placement (they both describe the pool shape).
func TestPatchApp_PlacementAndReplicasConflict(t *testing.T) {
	srv, _, _, token := patchTierApp(t)
	rec := patchDemo(t, srv, token, map[string]any{
		"placement": map[string]int{"local": 1},
		"replicas":  2,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for replicas+placement, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestPatchApp_PlacementZeroTotalRejected rejects a placement whose counts sum to zero.
func TestPatchApp_PlacementZeroTotalRejected(t *testing.T) {
	srv, _, _, token := patchTierApp(t)
	rec := patchDemo(t, srv, token, map[string]any{"placement": map[string]int{"local": 0, "burst": 0}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for zero-total placement, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestPatchApp_PlacementAboveMaxRejected rejects a placement whose total exceeds MaxReplicas.
func TestPatchApp_PlacementAboveMaxRejected(t *testing.T) {
	srv, _, _, token := patchTierApp(t) // MaxReplicas=8
	rec := patchDemo(t, srv, token, map[string]any{"placement": map[string]int{"local": 5, "burst": 4}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for over-cap placement, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestPatchApp_ReplicasRejectedWhenPlacementStored rejects a bare replicas change
// on an app that already uses tier placement, so the stored placement cannot
// drift out of sync with the replica count.
func TestPatchApp_ReplicasRejectedWhenPlacementStored(t *testing.T) {
	srv, store, app, token := patchTierApp(t)
	if err := store.SetAppPlacement(app.ID, `{"local":2}`, 2); err != nil {
		t.Fatalf("seed placement: %v", err)
	}
	rec := patchDemo(t, srv, token, map[string]any{"replicas": 5})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for replicas on placement app, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAppsAPI_CreateAppRespectsDefaultReplicas verifies that a newly created app
// gets the replica count from cfg.Runtime.DefaultReplicas when it is greater than 1.
func TestAppsAPI_CreateAppRespectsDefaultReplicas(t *testing.T) {
	srv, store := newTestServerWithDefaultReplicas(t, 4)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"slug": "demo", "name": "Demo"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	got, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if got.Replicas != 4 {
		t.Errorf("want replicas=4 (from DefaultReplicas config), got %d", got.Replicas)
	}
}

func TestCreateApp_RejectsLingeringDataDir(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")

	cfg := srv.Config()
	leftover := filepath.Join(cfg.Storage.AppDataDir, "demo")
	if err := os.MkdirAll(leftover, 0o750); err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"slug":"demo","name":"Demo"}`)
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s, want 409", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "demo") {
		t.Errorf("body should mention slug: %s", rr.Body.String())
	}
}

func TestCreateApp_RejectsLingeringAppsDir(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")

	cfg := srv.Config()
	leftover := filepath.Join(cfg.Storage.AppsDir, "demo")
	if err := os.MkdirAll(leftover, 0o750); err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"slug":"demo","name":"Demo"}`)
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rr.Code)
	}
}

// TestDeployApp_RejectsRAppOnFargateTier verifies that deploying an R app
// (app.R) onto a Fargate tier is rejected with 400 before the running pool is
// touched: the reference Fargate runner image is Python-only, so the task would
// otherwise start and fail at exec with a cryptic error.
func TestDeployApp_RejectsRAppOnFargateTier(t *testing.T) {
	appsDir := t.TempDir()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: appsDir, VersionRetention: 5},
		Runtime: config.RuntimeConfig{
			Tiers: []config.TierConfig{{Name: "prod", Runtime: "fargate"}},
		},
	}
	mgr := process.NewManager(appsDir, process.NewNativeRuntime())
	srv := api.NewStandalone(cfg, store, mgr, proxy.New())
	// If the guard is missing, the deploy would proceed to the deploy hook;
	// stub it to fail fast so a regression surfaces as a non-400 status rather
	// than actually launching a process.
	srv.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
		return nil, fmt.Errorf("stub: deploy hook must not be reached for a rejected R-on-Fargate deploy")
	})

	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")

	// A valid R bundle (app.R only) that ExtractBundle accepts.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, err := zw.Create("app.R")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("library(shiny)\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("bundle", "bundle.zip")
	part.Write(zipBuf.Bytes())
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/apps/demo/deploy", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Fargate") {
		t.Errorf("body = %s, want mention of 'Fargate'", rr.Body.String())
	}
}

// TestDeployApp_RejectsDataEntry verifies that a bundle containing a data/
// directory is rejected with 422 Unprocessable Entity, not 500.
func TestDeployApp_RejectsDataEntry(t *testing.T) {
	appsDir := t.TempDir()
	srv, store := newQuotaTestServer(t, appsDir, 0)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")

	// Build a zip containing a data/ entry, which bundle.Inspect rejects.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	for name, body := range map[string]string{
		"app.R":      "x",
		"data/x.csv": "a,b",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("bundle", "bundle.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(zipBuf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/apps/demo/deploy", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body = %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "data") {
		t.Errorf("body = %s, want mention of 'data'", rr.Body.String())
	}
}

// TestDeployApp_OrphanCleanupOnExtractFailure ensures that when ExtractBundle
// rejects an upload, the saved bundle zip and any partially-extracted version
// directory are removed from disk. Otherwise repeated bad uploads would
// silently fill the apps tree.
func TestDeployApp_OrphanCleanupOnExtractFailure(t *testing.T) {
	appsDir := t.TempDir()
	srv, store := newQuotaTestServer(t, appsDir, 0)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")

	// Bundle with a data/ entry — bundle.Inspect inside ExtractBundle returns
	// ErrBundleRejected and the handler responds 422.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	for _, name := range []string{"app.R", "data/x.csv"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("bundle", "bundle.zip")
	part.Write(zipBuf.Bytes())
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/apps/demo/deploy", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body = %s", rr.Code, rr.Body.String())
	}

	versionsDir := filepath.Join(appsDir, "demo", "versions")
	if entries, err := os.ReadDir(versionsDir); err == nil && len(entries) > 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected versions/ to be empty after rejected extract, found: %v", names)
	}

	bundlesDir := filepath.Join(appsDir, "demo", "bundles")
	if entries, err := os.ReadDir(bundlesDir); err == nil && len(entries) > 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected bundles/ to be empty after rejected extract, found: %v", names)
	}
}

// newTestServerWithDefaultVisibility creates a test server with a specific default app visibility.
func newTestServerWithDefaultVisibility(t *testing.T, visibility string) (*api.Server, *db.Store) {
	t.Helper()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:     config.AuthConfig{Secret: "test-secret"},
		Storage:  config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
		Defaults: config.DefaultsConfig{AppVisibility: visibility},
	}
	srv := api.NewStandalone(cfg, store, nil, nil)
	return srv, store
}

// TestCreateApp_DefaultVisibilityPrivate verifies that when no config default is set,
// newly created apps get access=private.
func TestCreateApp_DefaultVisibilityPrivate(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"slug": "vis-test", "name": "Vis Test"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	app, err := store.GetAppBySlug("vis-test")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if app.Access != "private" {
		t.Errorf("want access=private (default), got %q", app.Access)
	}
}

// TestCreateApp_ConfigDefaultVisibilityPublic verifies that defaults.app_visibility=public
// is applied to newly created apps when no per-request access is specified.
func TestCreateApp_ConfigDefaultVisibilityPublic(t *testing.T) {
	srv, store := newTestServerWithDefaultVisibility(t, "public")
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"slug": "pub-app", "name": "Public App"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	app, err := store.GetAppBySlug("pub-app")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if app.Access != "public" {
		t.Errorf("want access=public (from config default), got %q", app.Access)
	}
}

// TestCreateApp_ExplicitAccessOverridesConfigDefault verifies that an explicit
// access value in the request body overrides the config default.
func TestCreateApp_ExplicitAccessOverridesConfigDefault(t *testing.T) {
	srv, store := newTestServerWithDefaultVisibility(t, "public")
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"slug": "priv-app", "name": "Private App", "access": "private"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	app, err := store.GetAppBySlug("priv-app")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if app.Access != "private" {
		t.Errorf("want access=private (explicit override), got %q", app.Access)
	}
}

// TestCreateApp_InvalidAccessRejected verifies that an invalid access value in
// the request body is rejected with 400.
func TestCreateApp_InvalidAccessRejected(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"slug": "bad-app", "name": "Bad App", "access": "secret"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid access, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestCreateApp_ConfigDefaultVisibilityShared verifies that defaults.app_visibility=shared
// is applied to newly created apps.
func TestCreateApp_ConfigDefaultVisibilityShared(t *testing.T) {
	srv, store := newTestServerWithDefaultVisibility(t, "shared")
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"slug": "shared-app", "name": "Shared App"})
	req := authedRequest(t, "POST", "/api/apps", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	app, err := store.GetAppBySlug("shared-app")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if app.Access != "shared" {
		t.Errorf("want access=shared (from config default), got %q", app.Access)
	}
}

// TestDeleteApp_RemovesBothDirs verifies that deleting an app removes both the
// apps dir (code) and the app-data dir (persistent data) from disk.
func TestDeleteApp_RemovesBothDirs(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")

	cfg := srv.Config()
	appsPath := filepath.Join(cfg.Storage.AppsDir, "demo")
	dataPath := filepath.Join(cfg.Storage.AppDataDir, "demo")
	if err := os.MkdirAll(appsPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataPath, "x.txt"), []byte("hi"), 0o640); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, authedRequest(t, "DELETE", "/api/apps/demo", nil, token))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(appsPath); !os.IsNotExist(err) {
		t.Errorf("apps dir still present: %v", err)
	}
	if _, err := os.Stat(dataPath); !os.IsNotExist(err) {
		t.Errorf("data dir still present: %v", err)
	}
}

// TestDeleteApp_CleanupFailureRetainsTombstone verifies the delete ordering
// contract: if on-disk cleanup fails, the row is NOT removed but left in the
// 'deleting' tombstone state so startup reconciliation can finish it, rather
// than dropping the row and orphaning bytes with no owning quota.
func TestDeleteApp_CleanupFailureRetainsTombstone(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")

	cfg := srv.Config()
	appsPath := filepath.Join(cfg.Storage.AppsDir, "demo")
	if err := os.MkdirAll(appsPath, 0o750); err != nil {
		t.Fatal(err)
	}
	// A looping parent fails cleanup even when Linux CI runs as root, which
	// can bypass directory permission bits.
	loop := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	cfg.Storage.AppsDir = loop

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, authedRequest(t, "DELETE", "/api/apps/demo", nil, token))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	assertDeleteResponse(t, rr, "deferred")

	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("row was removed despite failed cleanup (bytes orphaned): %v", err)
	}
	if app.Status != "deleting" {
		t.Errorf("status = %q, want deleting (tombstone retained for reconcile)", app.Status)
	}
}

// TestDeleteApp_RowDeleteFailureIsReportedAsUnfinishedDeletion covers the last
// stage failing alone: the files and provider resources are gone, but the row
// could not be removed. The response must not blame the files or provider
// resources, and must say the slug stays reserved, because the tombstone row
// holds it until startup reconciliation removes it.
func TestDeleteApp_RowDeleteFailureIsReportedAsUnfinishedDeletion(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")
	appsPath := filepath.Join(srv.Config().Storage.AppsDir, "demo")
	if err := os.MkdirAll(appsPath, 0o750); err != nil {
		t.Fatal(err)
	}
	dropFailure := api.InstallAppRowDeleteFailure(t, store)

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, authedRequest(t, "DELETE", "/api/apps/demo", nil, token))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	assertDeleteResponse(t, rr, "deferred")
	if _, err := os.Stat(appsPath); !os.IsNotExist(err) {
		t.Fatalf("apps dir after a deletion whose only failure is the row: stat err = %v, want not exist", err)
	}
	if app, err := store.GetAppBySlug("demo"); err != nil || app.Status != "deleting" {
		t.Fatalf("after the failed row delete: app = %+v, err = %v; want the tombstone kept", app, err)
	}
	tombstoned, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		AppID   int64  `json:"app_id"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body.Message, "files or provider resources") {
		t.Errorf("message %q blames the files or provider resources, which were removed", body.Message)
	}
	if !strings.Contains(body.Message, "slug stays reserved") || !strings.Contains(body.Message, "deleting it again") {
		t.Errorf("message %q does not say the slug stays reserved until deleting again or a restart retries it", body.Message)
	}
	guard := fmt.Sprintf("X-Shinyhub-If-App-Id: %d", tombstoned.ID)
	if body.AppID != tombstoned.ID || !strings.Contains(body.Message, guard) {
		t.Errorf("deferred response app_id = %d, message %q; want app_id %d and a retry guarded by %q", body.AppID, body.Message, tombstoned.ID, guard)
	}

	// Deleting again with the guard retries the deletion, as the message says.
	dropFailure()
	guardedDelete := func() *httptest.ResponseRecorder {
		req := authedRequest(t, "DELETE", "/api/apps/demo", nil, token)
		req.Header.Set("X-Shinyhub-If-App-Id", fmt.Sprint(body.AppID))
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		return rr
	}
	rr = guardedDelete()
	if rr.Code != http.StatusOK {
		t.Fatalf("second DELETE = %d body=%s", rr.Code, rr.Body.String())
	}
	assertDeleteResponse(t, rr, "complete")
	if _, err := store.GetAppBySlug("demo"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("after deleting again: err = %v, want the row gone", err)
	}

	// Once the deletion is finished the slug is free. A late retry of the
	// advice, after another app has taken the slug, is refused rather than
	// deleting that app.
	createApp(t, srv, token, "demo")
	replacement, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	if replacement.ID == tombstoned.ID {
		t.Fatalf("replacement app reused ID %d; the test needs a different one", replacement.ID)
	}
	rr = guardedDelete()
	if rr.Code != http.StatusConflict {
		t.Fatalf("guarded retry after the slug was reused = %d %s, want 409", rr.Code, rr.Body.String())
	}
	if got, err := store.GetAppBySlug("demo"); err != nil || got.ID != replacement.ID || got.Status == "deleting" {
		t.Fatalf("replacement after a late guarded retry: app = %+v, err = %v; want it untouched", got, err)
	}
}

// assertDeleteResponse checks the body of a successful app DELETE: status
// deleted, its cleanup outcome stated, and a message when it was deferred.
func assertDeleteResponse(t *testing.T, rr *httptest.ResponseRecorder, wantCleanup string) {
	t.Helper()
	var body struct {
		Status  string `json:"status"`
		Cleanup string `json:"cleanup"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("delete response is not JSON: %v (%q)", err, rr.Body.String())
	}
	if body.Status != "deleted" || body.Cleanup != wantCleanup {
		t.Fatalf("delete response = %+v, want status deleted and cleanup %q", body, wantCleanup)
	}
	if wantCleanup == "deferred" && body.Message == "" {
		t.Fatal("deferred delete response carries no message")
	}
}

// fakeSecretsCleaner records CleanupApp calls and can simulate a failure.
type fakeSecretsCleaner struct {
	cleaned []int64
	err     error
}

func (f *fakeSecretsCleaner) CleanupApp(_ context.Context, appID int64) error {
	f.cleaned = append(f.cleaned, appID)
	return f.err
}

// TestDeleteApp_InvokesSecretsCleaner verifies the external secret-backend
// cleanup runs (with the app's id) when an app is deleted.
func TestDeleteApp_InvokesSecretsCleaner(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")
	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	cleaner := &fakeSecretsCleaner{}
	srv.SetSecretsCleaner(cleaner)

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, authedRequest(t, "DELETE", "/api/apps/demo", nil, token))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	assertDeleteResponse(t, rr, "complete")
	if len(cleaner.cleaned) != 1 || cleaner.cleaned[0] != app.ID {
		t.Errorf("CleanupApp called with %v, want [%d]", cleaner.cleaned, app.ID)
	}
	if _, err := store.GetAppBySlug("demo"); err == nil {
		t.Error("app row should be gone after successful delete + secret cleanup")
	}
}

// TestDeleteApp_SecretCleanerFailureRetainsTombstone verifies a failing secret
// cleanup keeps the 'deleting' tombstone so the startup reconcile retries and
// secrets/task-defs do not orphan.
func TestDeleteApp_SecretCleanerFailureRetainsTombstone(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	token, _ := auth.IssueJWT(1, "admin", "admin", "test-secret")
	createApp(t, srv, token, "demo")
	srv.SetSecretsCleaner(&fakeSecretsCleaner{err: errors.New("secrets manager unreachable")})

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, authedRequest(t, "DELETE", "/api/apps/demo", nil, token))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	assertDeleteResponse(t, rr, "deferred")
	if strings.Contains(rr.Body.String(), "unreachable") {
		t.Errorf("delete response leaks the cleanup error: %s", rr.Body.String())
	}
	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("row removed despite failed secret cleanup (would orphan secrets): %v", err)
	}
	if app.Status != "deleting" {
		t.Errorf("status = %q, want deleting (tombstone retained for reconcile)", app.Status)
	}
}

// TestDeployToken_AppOwnershipAndAdminBypass verifies two properties of the
// deploy-token identity (__deploy__):
//
//  1. POST /api/apps authenticated via the deploy token stores the __deploy__
//     user's ID as the app's owner_id.
//  2. An admin user who does not own the app can still GET and PATCH it — the
//     admin-bypass in canManageApp (isPrivilegedAppOperator) grants access even
//     when owner_id != admin.ID.
func TestDeployToken_AppOwnershipAndAdminBypass(t *testing.T) {
	srv, store := newTestServer(t)

	// --- deploy-token identity ---
	deployUser, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatalf("upsert system user: %v", err)
	}
	rawToken := "shk_" + strings.Repeat("d", 64)
	srv.SetDeployToken(auth.NewDeployToken(rawToken, &auth.ContextUser{
		ID:       deployUser.ID,
		Username: deployUser.Username,
		Role:     deployUser.Role,
	}))

	// --- create app via deploy token ---
	createBody, _ := json.Marshal(map[string]string{"slug": "deploy-owned", "name": "Deploy Owned"})
	createReq := httptest.NewRequest("POST", "/api/apps", bytes.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Token "+rawToken)
	createRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/apps = %d, want 201: %s", createRec.Code, createRec.Body.String())
	}

	// Verify the app is stored with owner_id == __deploy__ user's ID.
	app, err := store.GetAppBySlug("deploy-owned")
	if err != nil {
		t.Fatalf("GetAppBySlug: %v", err)
	}
	if app.OwnerID != deployUser.ID {
		t.Errorf("app.OwnerID = %d, want %d (__deploy__ ID)", app.OwnerID, deployUser.ID)
	}

	// --- admin user: does not own the app but must be able to manage it ---
	hash, _ := testHashPassword("adminpass")
	if err := store.CreateUser(db.CreateUserParams{Username: "sysadmin", PasswordHash: hash, Role: "admin"}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	adminUser, _ := store.GetUserByUsername("sysadmin")
	adminToken, err := auth.IssueJWT(adminUser.ID, adminUser.Username, adminUser.Role, "test-secret")
	if err != nil {
		t.Fatalf("issue admin JWT: %v", err)
	}

	// GET /api/apps/{slug} — admin must receive 200.
	getReq := authedRequest(t, "GET", "/api/apps/deploy-owned", nil, adminToken)
	getRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Errorf("admin GET /api/apps/deploy-owned = %d, want 200: %s", getRec.Code, getRec.Body.String())
	}

	// PATCH /api/apps/{slug} — admin must receive 2xx even though owner_id != admin.ID.
	patchBody, _ := json.Marshal(map[string]string{"name": "Deploy Owned (updated)"})
	patchReq := authedRequest(t, "PATCH", "/api/apps/deploy-owned", patchBody, adminToken)
	patchRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(patchRec, patchReq)
	if patchRec.Code/100 != 2 {
		t.Errorf("admin PATCH /api/apps/deploy-owned = %d, want 2xx: %s", patchRec.Code, patchRec.Body.String())
	}
}

// seedAppWithPromotedDeploy creates an app and promotes a deployment with the
// given content digest, so GetAppBySlug returns a non-empty ContentDigest.
func seedAppWithPromotedDeploy(t *testing.T, store *db.Store, slug, digest string) (token string) {
	t.Helper()
	tok, userID := seedUserAndJWT(t, store, slug+"-owner", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: userID, Access: "private"}); err != nil {
		t.Fatalf("seedAppWithPromotedDeploy create app: %v", err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatalf("seedAppWithPromotedDeploy get app: %v", err)
	}
	dep, err := store.BeginDeployment(app.ID, "v1", "/tmp/precond-bundle")
	if err != nil {
		t.Fatalf("seedAppWithPromotedDeploy begin deployment: %v", err)
	}
	if err := store.SetDeploymentDigest(dep.ID, digest); err != nil {
		t.Fatalf("seedAppWithPromotedDeploy set digest: %v", err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatalf("seedAppWithPromotedDeploy promote: %v", err)
	}
	return tok
}

func TestPatchAppManagedByConflictOn409Header(t *testing.T) {
	srv, store := newTestServer(t)
	token, userID := seedUserAndJWT(t, store, "precond-user", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "precond", Name: "Precond", OwnerID: userID, Access: "private"}); err != nil {
		t.Fatalf("create app: %v", err)
	}
	// current managed_by is NULL; precondition expects "fleet:other" -> 409
	req := authedRequest(t, "PATCH", "/api/apps/precond", []byte(`{"managed_by":"fleet:prod"}`), token)
	req.Header.Set("X-Shinyhub-If-Managed-By", "fleet:other")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409 on managed_by precondition mismatch, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPatchAppManagedBySucceedsWhenPreconditionMatches(t *testing.T) {
	srv, store := newTestServer(t)
	token, userID := seedUserAndJWT(t, store, "precond2-user", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "precond2", Name: "Precond2", OwnerID: userID, Access: "private"}); err != nil {
		t.Fatalf("create app: %v", err)
	}
	// no precondition header -> unconditional
	req := authedRequest(t, "PATCH", "/api/apps/precond2", []byte(`{"managed_by":"fleet:prod"}`), token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	a, err := store.GetAppBySlug("precond2")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if a.ManagedBy == nil || *a.ManagedBy != "fleet:prod" {
		t.Fatalf("managed_by not persisted: %v", a.ManagedBy)
	}
}

func TestDeleteAppPreconditionMismatch409(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedAppWithPromotedDeploy(t, store, "delprecond", "sha256:live")
	req := authedRequest(t, "DELETE", "/api/apps/delprecond", nil, token)
	req.Header.Set("X-Shinyhub-If-Content-Digest", "sha256:stale")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409 on delete precondition mismatch, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestListAppsJSONHasFleetFields(t *testing.T) {
	srv, store := newTestServer(t)
	token, userID := seedUserAndJWT(t, store, "fleet-check", "admin")
	store.CreateApp(db.CreateAppParams{Slug: "fleet-app", Name: "Fleet App", OwnerID: userID, Access: "private"})
	app, err := store.GetAppBySlug("fleet-app")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	dep, err := store.BeginDeployment(app.ID, "v1", "/tmp/fleet-bundle")
	if err != nil {
		t.Fatalf("begin deployment: %v", err)
	}
	if err := store.SetDeploymentDigest(dep.ID, "sha256:apicheck"); err != nil {
		t.Fatalf("set deployment digest: %v", err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatalf("promote deployment: %v", err)
	}

	req := authedRequest(t, "GET", "/api/apps", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/apps = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()
	if !bytes.Contains(body, []byte(`"managed_by"`)) {
		t.Fatal(`GET /api/apps must expose "managed_by"`)
	}
	if !bytes.Contains(body, []byte(`"content_digest"`)) {
		t.Fatal(`GET /api/apps must expose "content_digest"`)
	}
	if !bytes.Contains(body, []byte(`"sha256:apicheck"`)) {
		t.Fatalf(`GET /api/apps must include the promoted digest value, body: %s`, body)
	}
}

// TestListAppsJSONOmitsUnsetOverrideFields verifies that a plain app, with no
// hibernate/identity overrides ever set, does not pay for those fields in the
// response at all: they must be entirely absent, not present as an explicit
// null. This is the common shape for most apps in a large fleet, so the byte
// cost of always-present-as-null keys multiplies by the fleet size on every
// dashboard load.
//
// memory_limit_mb, cpu_quota_percent and last_replica_exit are deliberately
// excluded: they are declared OutputFields for "apps list"/"apps show" in
// internal/cli/schema_annotations.go, and
// TestSchema_OutputFieldsAgainstLiveServer (internal/cli) asserts they stay
// present in a real response even when null. managed_by is excluded for the
// same reason plus TestListAppsJSONHasFleetFields, above, asserting it.
func TestListAppsJSONOmitsUnsetOverrideFields(t *testing.T) {
	srv, store := newTestServer(t)
	token, userID := seedUserAndJWT(t, store, "plain-app-owner", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "plain-app", Name: "Plain App", OwnerID: userID, Access: "private"}); err != nil {
		t.Fatalf("create app: %v", err)
	}

	req := authedRequest(t, "GET", "/api/apps", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/apps = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()

	for _, key := range []string{
		"hibernate_timeout_minutes",
		"identity_headers",
		"usage_identity_mode",
	} {
		needle := []byte(`"` + key + `"`)
		if bytes.Contains(body, needle) {
			t.Errorf("GET /api/apps must omit %q for an app with no override, got it in body: %s", key, body)
		}
	}
}

func TestSetAppAccessPreconditionMismatch409(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedAppWithPromotedDeploy(t, store, "accprecond", "sha256:live")

	body, _ := json.Marshal(map[string]string{"access": "public"})
	req := authedRequest(t, "PATCH", "/api/apps/accprecond/access", body, token)
	req.Header.Set("X-Shinyhub-If-Content-Digest", "sha256:stale")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409 on set-access precondition mismatch, got %d: %s", rec.Code, rec.Body.String())
	}
	// Access must not have changed.
	app, err := store.GetAppBySlug("accprecond")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if app.Access != "private" {
		t.Fatalf("access must remain private after 409, got %q", app.Access)
	}
}

func TestPatchAppIfManagedByEmptyAssertsUnmanaged409(t *testing.T) {
	srv, store := newTestServer(t)
	token, userID := seedUserAndJWT(t, store, "managed-user", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "managed-app", Name: "Managed App", OwnerID: userID, Access: "private"}); err != nil {
		t.Fatalf("create app: %v", err)
	}
	// Mark the app as managed so the precondition (empty = unmanaged) will fail.
	val := "fleet:x"
	if err := store.SetAppManagedBy("managed-app", &val); err != nil {
		t.Fatalf("set managed_by: %v", err)
	}
	// Empty header value asserts "currently unmanaged"; the app IS managed -> 409.
	req := authedRequest(t, "PATCH", "/api/apps/managed-app", []byte(`{"name":"updated"}`), token)
	req.Header["X-Shinyhub-If-Managed-By"] = []string{""}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409 when empty If-Managed-By sent to a managed app, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPatchAppIfContentDigestMismatch409(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedAppWithPromotedDeploy(t, store, "digestprecond", "sha256:current")

	req := authedRequest(t, "PATCH", "/api/apps/digestprecond", []byte(`{"name":"new-name"}`), token)
	req.Header.Set("X-Shinyhub-If-Content-Digest", "sha256:wrong")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409 on content-digest mismatch, got %d: %s", rec.Code, rec.Body.String())
	}
	// Name must not have changed.
	app, err := store.GetAppBySlug("digestprecond")
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if app.Name != "digestprecond" {
		t.Fatalf("app name must remain unchanged after 409, got %q", app.Name)
	}
}

func TestHandleGetApp_ReadinessProbesDoNotReportAdmissionIssues(t *testing.T) {
	// Build a server that shares one proxy handle so the test can drive a reject
	// through the proxy and read it back via the app-detail GET. (newTestServer
	// passes a nil proxy and returns no handle, so we wire it inline here,
	// mirroring newTestServerWithTrustedProxies.)
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
	}
	prx := proxy.New()
	srv := api.NewStandalone(cfg, store, nil, prx)

	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}

	// Readiness polling a registered app before its first WS handshake must
	// not create an admission warning.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()
	if err := prx.Register("demo", backend.URL); err != nil {
		t.Fatal(err)
	}
	prx.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/app/demo/.shinyhub/ready", nil))

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/demo", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var body map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if block, ok := body["rejects_by_reason"]; ok {
		t.Fatalf("readiness polling must not report admission issues: %v", block)
	}
}

// newInlineServerWithProxy builds an isolated test server that shares a real
// proxy handle, mirroring the wiring in TestHandleGetApp_IncludesRejectsByReason.
// It returns the server, store, and proxy so tests can drive rejects through
// prx.ServeHTTP and read them back via the API.
func newInlineServerWithProxy(t *testing.T) (*api.Server, *db.Store, *proxy.Proxy) {
	t.Helper()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
	}
	prx := proxy.New()
	srv := api.NewStandalone(cfg, store, nil, prx)
	return srv, store, prx
}

func TestDeleteApp_ForgetsRejects(t *testing.T) {
	srv, store, prx := newInlineServerWithProxy(t)

	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}

	// Drain the only registered slot to populate real admission history.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()
	if err := prx.Register("demo", backend.URL); err != nil {
		t.Fatal(err)
	}
	prx.SetPoolSize("demo", 2)
	prx.DrainReplica("demo", 0)
	prx.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/app/demo/", nil))

	// Precondition: reject history is non-nil.
	if got := prx.RejectsByReason("demo", 10*time.Minute); got == nil {
		t.Fatal("precondition: RejectsByReason should be non-nil before delete")
	}

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "DELETE", "/api/apps/demo", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Reject history must be cleared after the app is deleted.
	if got := prx.RejectsByReason("demo", 10*time.Minute); got != nil {
		t.Errorf("RejectsByReason after delete = %v, want nil", got)
	}
}

func TestHandleGetApp_RejectsByReason_MultipleReasons(t *testing.T) {
	// Verify that the rejects_by_reason envelope includes all distinct reasons
	// recorded for the same slug, each with the correct count.
	srv, store, prx := newInlineServerWithProxy(t)

	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}

	// To produce pool-saturated: hold one connection open via a blocking backend
	// (per-replica cap = 1, pool size = 1) so the next new-session request is shed.
	// inFlight is closed by the backend handler the moment it starts blocking,
	// giving the test a synchronisation point before it fires the saturated probe.
	release := make(chan struct{})
	inFlight := make(chan struct{})
	var holdOnce sync.Once
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held := false
		holdOnce.Do(func() { held = true })
		if held {
			close(inFlight) // signal: held connection is now in-flight
			<-release       // block until cleanup releases us
		}
		w.WriteHeader(http.StatusOK)
	}))
	prx.SetPoolSize("demo", 1)
	prx.SetPoolCap("demo", 1)
	if err := prx.RegisterReplica("demo", 0, backend.URL, nil, 0); err != nil {
		t.Fatal(err)
	}

	// Drive the held request in a goroutine; wait for inFlight before probing.
	// All three teardown steps run in one cleanup to guarantee ordering:
	// close(release) unblocks the held request, wg.Wait() drains the goroutine,
	// then backend.Close() tears down the server.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		prx.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/app/demo/", nil))
	}()
	t.Cleanup(func() {
		close(release)
		wg.Wait()
		backend.Close()
	})

	// Wait until the held connection is actually in the backend handler before
	// probing saturation. This is deterministic: no sleep, no polling.
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("held request did not reach backend within 2s")
	}

	// This new-session request lands on a saturated pool -> pool-saturated reject.
	prx.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/app/demo/", nil))

	// Drive one app-not-ready reject via the readiness probe.
	prx.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/app/demo/.shinyhub/ready", nil))

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "GET", "/api/apps/demo", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var body map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	block, ok := body["rejects_by_reason"].(map[string]any)
	if !ok {
		t.Fatalf("rejects_by_reason missing or wrong type: %v", body["rejects_by_reason"])
	}
	if block["window_seconds"].(float64) != 600 {
		t.Errorf("window_seconds = %v, want 600", block["window_seconds"])
	}
	counts := block["counts"].(map[string]any)
	if _, ok := counts["app-not-ready"]; ok {
		t.Errorf("readiness probes must be excluded: %v", counts)
	}
	if counts["pool-saturated"].(float64) != 1 {
		t.Errorf("counts[pool-saturated] = %v, want 1", counts["pool-saturated"])
	}
}

func TestSetMemberRole_ByManager(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	bob, _ := store.GetUserByUsername("bob")
	store.CreateApp(db.CreateAppParams{Slug: "app1", Name: "App 1", OwnerID: owner.ID})
	store.GrantAppAccess("app1", bob.ID) // starts as viewer

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"role": "manager"})
	req := authedRequest(t, "PATCH", "/api/apps/app1/members/"+strconv.FormatInt(bob.ID, 10), body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	role, _ := store.GetMemberRole("app1", bob.ID)
	if role != "manager" {
		t.Fatalf("role = %q, want manager", role)
	}
}

func TestSetMemberRole_NonMember404(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "carol", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	carol, _ := store.GetUserByUsername("carol")
	store.CreateApp(db.CreateAppParams{Slug: "app2", Name: "App 2", OwnerID: owner.ID})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"role": "manager"})
	req := authedRequest(t, "PATCH", "/api/apps/app2/members/"+strconv.FormatInt(carol.ID, 10), body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-member, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSetMemberRole_InvalidRole400(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "dan", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	dan, _ := store.GetUserByUsername("dan")
	store.CreateApp(db.CreateAppParams{Slug: "app3", Name: "App 3", OwnerID: owner.ID})
	store.GrantAppAccess("app3", dan.ID)

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"role": "admin"}) // not a member role
	req := authedRequest(t, "PATCH", "/api/apps/app3/members/"+strconv.FormatInt(dan.ID, 10), body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid role, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSetMemberRole_ViewerMemberForbidden(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "viewer", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "target", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	viewer, _ := store.GetUserByUsername("viewer")
	target, _ := store.GetUserByUsername("target")
	store.CreateApp(db.CreateAppParams{Slug: "app4", Name: "App 4", OwnerID: owner.ID})
	store.GrantAppAccess("app4", viewer.ID) // viewer-role member
	store.GrantAppAccess("app4", target.ID)

	token, _ := auth.IssueJWT(viewer.ID, "viewer", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"role": "manager"})
	req := authedRequest(t, "PATCH", "/api/apps/app4/members/"+strconv.FormatInt(target.ID, 10), body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer member: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGrantAppAccess_WithManagerRole(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "erin", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	erin, _ := store.GetUserByUsername("erin")
	store.CreateApp(db.CreateAppParams{Slug: "app5", Name: "App 5", OwnerID: owner.ID})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"username": "erin", "role": "manager"})
	req := authedRequest(t, "POST", "/api/apps/app5/members", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	role, _ := store.GetMemberRole("app5", erin.ID)
	if role != "manager" {
		t.Fatalf("role = %q, want manager", role)
	}
}

func TestGrantAppAccess_DefaultRole(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "frank", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	frank, _ := store.GetUserByUsername("frank")
	store.CreateApp(db.CreateAppParams{Slug: "app6", Name: "App 6", OwnerID: owner.ID})

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"username": "frank"}) // no role field
	req := authedRequest(t, "POST", "/api/apps/app6/members", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	role, _ := store.GetMemberRole("app6", frank.ID)
	if role != "viewer" {
		t.Fatalf("default role = %q, want viewer", role)
	}
}

func TestSetMemberRole_EmptyRole400(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "grace", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	grace, _ := store.GetUserByUsername("grace")
	store.CreateApp(db.CreateAppParams{Slug: "app7", Name: "App 7", OwnerID: owner.ID})
	store.GrantAppAccess("app7", grace.ID)

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body := []byte(`{}`) // no role -> must be rejected, not defaulted
	req := authedRequest(t, "PATCH", "/api/apps/app7/members/"+strconv.FormatInt(grace.ID, 10), body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty role: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSetMemberRole_RejectsSelfChange(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "mgr", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	mgr, _ := store.GetUserByUsername("mgr")
	store.CreateApp(db.CreateAppParams{Slug: "app8", Name: "App 8", OwnerID: owner.ID})
	store.GrantAppAccessWithRole("app8", mgr.ID, "manager") // mgr is a manager-member

	// mgr passes requireManageApp (role=manager) but must not change their OWN role.
	token, _ := auth.IssueJWT(mgr.ID, "mgr", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"role": "viewer"})
	req := authedRequest(t, "PATCH", "/api/apps/app8/members/"+strconv.FormatInt(mgr.ID, 10), body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self role-change: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	role, _ := store.GetMemberRole("app8", mgr.ID)
	if role != "manager" {
		t.Fatalf("role changed to %q despite self-guard; want manager", role)
	}
}

func TestGrantAppAccess_OmittedRolePreservesExisting(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "ivy", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	ivy, _ := store.GetUserByUsername("ivy")
	store.CreateApp(db.CreateAppParams{Slug: "app9", Name: "App 9", OwnerID: owner.ID})
	store.GrantAppAccessWithRole("app9", ivy.ID, "manager") // existing manager

	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"username": "ivy"}) // no role -> must NOT downgrade
	req := authedRequest(t, "POST", "/api/apps/app9/members", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	role, _ := store.GetMemberRole("app9", ivy.ID)
	if role != "manager" {
		t.Fatalf("re-grant without role downgraded to %q; want manager preserved", role)
	}
}

func TestGrantAppAccess_RejectsSelfRoleChange(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "mgr", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	mgr, _ := store.GetUserByUsername("mgr")
	store.CreateApp(db.CreateAppParams{Slug: "app10", Name: "App 10", OwnerID: owner.ID})
	store.GrantAppAccessWithRole("app10", mgr.ID, "manager") // manager-member

	token, _ := auth.IssueJWT(mgr.ID, "mgr", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"username": "mgr", "role": "viewer"}) // self downgrade attempt
	req := authedRequest(t, "POST", "/api/apps/app10/members", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self role change via grant: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	role, _ := store.GetMemberRole("app10", mgr.ID)
	if role != "manager" {
		t.Fatalf("self downgrade via grant succeeded (role=%q); want manager", role)
	}
}

func TestRevokeAppAccess_RejectsSelfRevoke(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "mgr", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	mgr, _ := store.GetUserByUsername("mgr")
	store.CreateApp(db.CreateAppParams{Slug: "app11", Name: "App 11", OwnerID: owner.ID})
	store.GrantAppAccessWithRole("app11", mgr.ID, "manager") // manager-member

	// A manager-member passes requireManageApp but must not remove their OWN access.
	token, _ := auth.IssueJWT(mgr.ID, "mgr", "developer", "test-secret")
	req := authedRequest(t, "DELETE", "/api/apps/app11/members/"+strconv.FormatInt(mgr.ID, 10), nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self revoke: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	role, err := store.GetMemberRole("app11", mgr.ID)
	if err != nil || role != "manager" {
		t.Fatalf("self revoke removed membership (role=%q err=%v); want still manager", role, err)
	}
}

func TestGrantAppAccess_ByUserID(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "jack", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	jack, _ := store.GetUserByUsername("jack")
	store.CreateApp(db.CreateAppParams{Slug: "app12", Name: "App 12", OwnerID: owner.ID})

	// Grant by numeric user_id (exercises the existence-check branch of the handler).
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]any{"user_id": jack.ID, "role": "manager"})
	req := authedRequest(t, "POST", "/api/apps/app12/members", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	role, _ := store.GetMemberRole("app12", jack.ID)
	if role != "manager" {
		t.Fatalf("role = %q, want manager", role)
	}
}

func TestGroupAccess_GrantListRevoke(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "ga", Name: "GA", OwnerID: owner.ID})
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")

	body, _ := json.Marshal(map[string]string{"group": "finance", "role": "manager"})
	req := authedRequest(t, "POST", "/api/apps/ga/group-access", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("grant: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	req = authedRequest(t, "GET", "/api/apps/ga/group-access", nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: expected 200, got %d", rec.Code)
	}
	env := decodeEnvelope(t, rec)
	rulesAny, _ := env["items"].([]any)
	if len(rulesAny) != 1 {
		t.Fatalf("list rules = %v", env)
	}
	rule0 := rulesAny[0].(map[string]any)
	if rule0["group"] != "finance" || rule0["role"] != "manager" {
		t.Fatalf("list rules = %v", rulesAny)
	}
	req = authedRequest(t, "DELETE", "/api/apps/ga/group-access/finance", nil, token)
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: expected 204, got %d", rec.Code)
	}
}

func TestGroupAccess_InvalidRole400(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "ga2", Name: "GA2", OwnerID: owner.ID})
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"group": "x", "role": "admin"})
	req := authedRequest(t, "POST", "/api/apps/ga2/group-access", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestGroupAccess_RequiresManage(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "stranger", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	stranger, _ := store.GetUserByUsername("stranger")
	store.CreateApp(db.CreateAppParams{Slug: "ga3", Name: "GA3", OwnerID: owner.ID})
	token, _ := auth.IssueJWT(stranger.ID, "stranger", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"group": "x", "role": "viewer"})
	req := authedRequest(t, "POST", "/api/apps/ga3/group-access", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
		t.Fatalf("stranger: expected 404/403, got %d", rec.Code)
	}
}

func TestGroupAccess_AdditiveWarningOnPublic(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "pub", Name: "Pub", OwnerID: owner.ID})
	store.SetAppAccess("pub", "public")
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	body, _ := json.Marshal(map[string]string{"group": "x", "role": "viewer"})
	req := authedRequest(t, "POST", "/api/apps/pub/group-access", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", rec.Code)
	}
	if rec.Header().Get("X-ShinyHub-Warning") == "" {
		t.Fatal("expected an additive-only warning header on a public app")
	}
}

func TestGetApp_CanManage_ViaGroupManager(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "gm", PasswordHash: hash, Role: "developer"})
	store.CreateUser(db.CreateUserParams{Username: "gv", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	gm, _ := store.GetUserByUsername("gm")
	gv, _ := store.GetUserByUsername("gv")
	store.CreateApp(db.CreateAppParams{Slug: "cm", Name: "CM", OwnerID: owner.ID})
	store.SetAppAccess("cm", "private")
	store.ReplaceUserGroups(gm.ID, []string{"leads"})
	store.GrantAppGroupAccess("cm", "leads", "manager", "manual")
	store.ReplaceUserGroups(gv.ID, []string{"viewers"})
	store.GrantAppGroupAccess("cm", "viewers", "viewer", "manual")

	get := func(uid int64, uname string) map[string]any {
		token, _ := auth.IssueJWT(uid, uname, "developer", "test-secret")
		req := authedRequest(t, "GET", "/api/apps/cm", nil, token)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s GET: expected 200, got %d: %s", uname, rec.Code, rec.Body.String())
		}
		var env map[string]any
		json.Unmarshal(rec.Body.Bytes(), &env)
		return env
	}
	if env := get(gm.ID, "gm"); env["can_manage"] != true {
		t.Fatalf("group-manager can_manage = %v, want true", env["can_manage"])
	} else if caps, ok := env["schedule_capabilities"].(map[string]any); !ok ||
		caps["can_read"] != true || caps["can_manage"] != true ||
		caps["can_read_logs"] != true || caps["can_cancel"] != true {
		t.Fatalf("group-manager schedule capabilities = %#v, want all true", env["schedule_capabilities"])
	}
	if env := get(gv.ID, "gv"); env["can_manage"] != false {
		t.Fatalf("group-viewer can_manage = %v, want false", env["can_manage"])
	} else if caps, ok := env["schedule_capabilities"].(map[string]any); !ok ||
		caps["can_read"] != true || caps["can_manage"] != false ||
		caps["can_read_logs"] != false || caps["can_cancel"] != false {
		t.Fatalf("group-viewer schedule capabilities = %#v, want metadata-only access", env["schedule_capabilities"])
	}
}

func TestGroupAccess_RevokeManifestRuleRejected(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	owner, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "gm1", Name: "GM1", OwnerID: owner.ID})
	// Seed a manifest-sourced rule directly.
	store.ReconcileAppGroupAccessFromManifest("gm1", []db.AppGroupRule{{Group: "finance", Role: "viewer"}})
	token, _ := auth.IssueJWT(owner.ID, "owner", "developer", "test-secret")
	req := authedRequest(t, "DELETE", "/api/apps/gm1/group-access/finance", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("revoke manifest rule: expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	// The rule is still present.
	rules, _ := store.ListAppGroupAccess("gm1")
	if len(rules) != 1 {
		t.Fatalf("manifest rule was deleted: %v", rules)
	}
}

// TestPatchApp_SetMinWarmReplicas sets min_warm_replicas via PATCH, reads it
// back from the DB, and confirms the audit event detail carries the field.
func TestPatchApp_SetMinWarmReplicas(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body, _ := json.Marshal(map[string]any{"min_warm_replicas": 2})
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	json.NewDecoder(rec.Body).Decode(&resp)
	respApp := resp["app"].(map[string]any)
	if respApp["min_warm_replicas"] != float64(2) {
		t.Errorf("expected min_warm_replicas=2 in response, got %v", respApp["min_warm_replicas"])
	}
	app, _ := store.GetAppBySlug("myapp")
	if app.MinWarmReplicas != 2 {
		t.Errorf("DB not updated: got %d", app.MinWarmReplicas)
	}

	events, _ := store.ListAuditEvents("", 10, 0)
	var found bool
	for _, e := range events {
		if e.Action == "update_app" && e.ResourceID == "myapp" {
			if !strings.Contains(e.Detail, `"min_warm_replicas":2`) {
				t.Errorf("audit detail missing min_warm_replicas: %q", e.Detail)
			}
			found = true
			break
		}
	}
	if !found {
		t.Error("no update_app audit event found")
	}
}

// TestPatchApp_MinWarmReplicasRejectsNegative rejects a negative value with 400.
func TestPatchApp_MinWarmReplicasRejectsNegative(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body := []byte(`{"min_warm_replicas": -1}`)
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative min_warm_replicas, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "min_warm_replicas must be between 0 and 1000") {
		t.Errorf("expected bound error message, got %q", rec.Body.String())
	}
}

// TestPatchApp_MinWarmReplicasRejectsAboveMax rejects a value above 1000 with 400.
func TestPatchApp_MinWarmReplicasRejectsAboveMax(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"})
	u, _ := store.GetUserByUsername("bob")
	token, _ := auth.IssueJWT(u.ID, "bob", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})

	body := []byte(`{"min_warm_replicas": 1001}`)
	req := authedRequest(t, "PATCH", "/api/apps/myapp", body, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for min_warm_replicas=1001, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "min_warm_replicas must be between 0 and 1000") {
		t.Errorf("expected bound error message, got %q", rec.Body.String())
	}
}

func TestListAppsPagination(t *testing.T) {
	srv, store, token := projectEnv(t)
	owner, err := store.GetUserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"page-a", "page-b", "page-c"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner.ID}); err != nil {
			t.Fatal(err)
		}
	}
	router := srv.Router()
	read := func(t *testing.T, query string) []db.App {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, authedRequest(t, "GET", "/api/apps"+query, nil, token))
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d: %s", rec.Code, rec.Body.String())
		}
		var env struct {
			Items []db.App `json:"items"`
			Total int      `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.Total != 3 || env.Items == nil {
			t.Fatalf("total=%d items=%v, want total=3 and a JSON array", env.Total, env.Items)
		}
		return env.Items
	}
	all := read(t, "")
	for _, tc := range []struct {
		query      string
		start, end int
	}{
		{"?limit=1&offset=1", 1, 2},
		{"?offset=1", 1, 3},
		{"?limit=1&offset=99", 3, 3},
		{"?limit=" + strconv.Itoa(math.MaxInt) + "&offset=1", 1, 3},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, _ := json.Marshal(read(t, tc.query))
			want, _ := json.Marshal(all[tc.start:tc.end])
			if !bytes.Equal(got, want) {
				t.Fatalf("page=%s, want %s", got, want)
			}
		})
	}
}

func TestAppReadSurfacesNameDisabledProducerQuarantine(t *testing.T) {
	srv, store := newTestServer(t)
	hash, _ := testHashPassword("pass")
	err := store.CreateUser(db.CreateUserParams{Username: "operator", PasswordHash: hash, Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.GetUserByUsername("operator")
	if err != nil {
		t.Fatal(err)
	}
	id := user.ID
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "quarantined", Name: "Quarantined", OwnerID: id}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("quarantined")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Status: db.ReplicaStatusRunning, DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{AppID: app.ID, Name: "retired-producer", CronExpr: "0 * * * *", CommandJSON: `["true"]`, Enabled: false, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip", DeployTrigger: "never", OnSuccess: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO schedule_data_uncertainty (schedule_id,data_write_sequence,schedule_run_id,status) VALUES (?,1,42,'failed')`, scheduleID); err != nil {
		t.Fatal(err)
	}
	token, _ := auth.IssueJWT(id, "operator", "admin", "test-secret")
	for _, path := range []string{"/api/apps", "/api/apps/quarantined"} {
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, "GET", path, nil, token))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		view, _ := payload["app"].(map[string]any)
		if view == nil {
			view = payload["items"].([]any)[0].(map[string]any)
		}
		if view["status"] != "running" || view["compatibility_quarantined"] != true || view["producer_repair_required"] != true {
			t.Fatalf("view=%v", view)
		}
		names := view["producer_repair_schedules"].([]any)
		if len(names) != 1 || names[0] != "retired-producer" {
			t.Fatalf("names=%v", names)
		}
		if schedules, ok := payload["deploy_trigger_schedules"].([]any); ok && len(schedules) != 1 {
			t.Fatalf("disabled repair producer hidden: %v", schedules)
		}
	}
}
