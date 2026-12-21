package db_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

func TestDevelopmentSessionGroupsDeploymentsAndCannotBeReopened(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "owner", "developer")
	app := mustCreateApp(t, store, "app", owner.ID)
	id := "0123456789abcdef0123456789abcdef"
	params := db.UpsertDevelopmentSessionParams{
		ID: id, AppID: app.ID, TargetKind: db.DevelopmentTargetExisting,
		UserID: &owner.ID, Actor: owner.Username,
	}
	if err := store.UpsertDevelopmentSession(params); err != nil {
		t.Fatal(err)
	}
	dep, err := store.BeginDeploymentWithOrigin(app.ID, "100", "/b/100", "", nil, db.DeploymentOrigin{
		Kind: db.DeploymentOriginDirect, Channel: db.DeploymentChannelCLI,
		DevelopmentSessionID: id, UserID: &owner.ID, Actor: owner.Username,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListDeploymentsBySlug(app.Slug)
	if err != nil || len(rows) != 1 {
		t.Fatalf("deployments = %+v, err=%v", rows, err)
	}
	got := rows[0].Provenance.DevelopmentSession
	if got == nil || got.ID != id || got.TargetKind != db.DevelopmentTargetExisting || rows[0].Provenance.Origin.DevelopmentSessionID != id {
		t.Fatalf("development provenance = %+v", rows[0].Provenance)
	}
	if err := store.EndDevelopmentSession(app.ID, id, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertDevelopmentSession(params); err == nil {
		t.Fatal("ended session was reopened")
	}
	if err := store.EndDevelopmentSession(app.ID, "missing", time.Now()); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("missing end error = %v", err)
	}
}

func TestExpiredEphemeralAppsAreIsolatedFromPersistentApps(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "owner", "developer")
	temporary := mustCreateApp(t, store, "temporary", owner.ID)
	_ = mustCreateApp(t, store, "persistent", owner.ID)
	id := "abcdef0123456789abcdef0123456789"
	expires := time.Now().UTC().Add(-time.Minute)
	if err := store.UpsertDevelopmentSession(db.UpsertDevelopmentSessionParams{ID: id, AppID: temporary.ID, TargetKind: db.DevelopmentTargetEphemeral, ExpiresAt: &expires}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkEphemeralApp(temporary.ID, id, expires); err != nil {
		t.Fatal(err)
	}
	apps, err := store.ListExpiredEphemeralApps(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 1 || apps[0].Slug != "temporary" {
		t.Fatalf("expired apps = %+v", apps)
	}
}

func TestDevelopmentSessionLeaseRenewsAndClosesStaleSessions(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "lease-owner", "developer")
	app := mustCreateApp(t, store, "leased-app", owner.ID)
	id := "11111111111111111111111111111111"
	if err := store.UpsertDevelopmentSession(db.UpsertDevelopmentSessionParams{
		ID: id, AppID: app.ID, TargetKind: db.DevelopmentTargetExisting,
	}); err != nil {
		t.Fatal(err)
	}
	before, err := store.GetDevelopmentSession(app.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // SQLite timestamps have one-second precision.
	if err := store.HeartbeatDevelopmentSession(db.UpsertDevelopmentSessionParams{
		ID: id, AppID: app.ID, TargetKind: db.DevelopmentTargetExisting,
	}); err != nil {
		t.Fatal(err)
	}
	after, err := store.GetDevelopmentSession(app.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) || !after.HeartbeatAt.After(before.HeartbeatAt) {
		t.Fatalf("heartbeat changed save time or failed to renew lease: before=%+v after=%+v", before, after)
	}
	if ended, err := store.EndStaleDevelopmentSessions(time.Hour); err != nil || ended != 0 {
		t.Fatalf("fresh lease ended=%d, err=%v", ended, err)
	}
	if ended, err := store.EndStaleDevelopmentSessions(0); err != nil || ended != 1 {
		t.Fatalf("stale lease ended=%d, err=%v", ended, err)
	}
	session, err := store.GetDevelopmentSession(app.ID, id)
	if err != nil || session.Status != db.DevelopmentSessionEnded || session.EndedAt == nil {
		t.Fatalf("ended session = %+v, err=%v", session, err)
	}
	if err := store.HeartbeatDevelopmentSession(db.UpsertDevelopmentSessionParams{
		ID: id, AppID: app.ID, TargetKind: db.DevelopmentTargetExisting,
	}); !errors.Is(err, db.ErrDevelopmentSessionConflict) {
		t.Fatalf("renew ended session error = %v", err)
	}
}

func TestCreateDevelopmentAppRollsBackEveryWriteOnSessionConflict(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "atomic-owner", "developer")
	id := "22222222222222222222222222222222"
	first := db.CreateDevelopmentAppParams{
		App:     db.CreateAppParams{Slug: "first-dev", Name: "First", OwnerID: owner.ID, Access: "private"},
		Session: db.UpsertDevelopmentSessionParams{ID: id, TargetKind: db.DevelopmentTargetCreated, UserID: &owner.ID},
	}
	if _, err := store.CreateDevelopmentApp(first); err != nil {
		t.Fatal(err)
	}
	second := first
	second.App.Slug = "rolled-back-dev"
	second.App.Name = "Rolled back"
	second.App.ProjectSlug = "must-not-leak"
	if _, err := store.CreateDevelopmentApp(second); !errors.Is(err, db.ErrDevelopmentSessionConflict) {
		t.Fatalf("session conflict error = %v", err)
	}
	if _, err := store.GetAppBySlug(second.App.Slug); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("app survived rolled-back creation: %v", err)
	}
	if _, err := store.GetProject(second.App.ProjectSlug); !errors.Is(err, db.ErrProjectNotFound) {
		t.Fatalf("project survived rolled-back creation: %v", err)
	}
}

// Clients send the expiry with whatever UTC offset their clock uses. The offset
// must not change when the app expires, nor make the row unreadable: one such
// row would stop every expired app from being removed.
func TestEphemeralExpiryIsTheSameInstantInAnyTimeZone(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	west, east := time.FixedZone("", -7*3600), time.FixedZone("", 2*3600)
	for _, tc := range []struct {
		name    string
		expires time.Time
		expired bool
	}{
		{"west of UTC, still running", now.Add(time.Hour).In(west), false},
		{"west of UTC, expired", now.Add(-time.Hour).In(west), true},
		{"east of UTC, still running", now.Add(time.Hour).In(east), false},
		{"east of UTC, expired", now.Add(-time.Hour).In(east), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := mustOpenDB(t)
			owner := mustCreateUser(t, store, "owner", "developer")
			id := "abcdef0123456789abcdef0123456789"
			if _, err := store.CreateDevelopmentApp(db.CreateDevelopmentAppParams{
				App: db.CreateAppParams{Slug: "preview", Name: "Preview", ProjectSlug: "default", OwnerID: owner.ID, Access: "private"},
				Session: db.UpsertDevelopmentSessionParams{
					ID: id, TargetKind: db.DevelopmentTargetEphemeral, ExpiresAt: &tc.expires,
				},
			}); err != nil {
				t.Fatal(err)
			}
			app, err := store.GetAppBySlug("preview")
			if err != nil {
				t.Fatal(err)
			}
			check := func(when string) {
				t.Helper()
				apps, err := store.ListExpiredEphemeralApps(now)
				if err != nil {
					t.Fatalf("%s: list expired: %v", when, err)
				}
				if got := len(apps) == 1; got != tc.expired {
					t.Errorf("%s: listed as expired = %v, want %v", when, got, tc.expired)
				}
				session, err := store.GetDevelopmentSession(app.ID, id)
				if err != nil {
					t.Fatalf("%s: get session: %v", when, err)
				}
				if session.ExpiresAt == nil || !session.ExpiresAt.Equal(tc.expires) {
					t.Errorf("%s: session expiry = %v, want %v", when, session.ExpiresAt, tc.expires)
				}
			}
			check("created")
			if err := store.UpsertDevelopmentSession(db.UpsertDevelopmentSessionParams{
				ID: id, AppID: app.ID, TargetKind: db.DevelopmentTargetEphemeral, ExpiresAt: &tc.expires,
			}); err != nil {
				t.Fatal(err)
			}
			check("refreshed")
			if err := store.MarkEphemeralApp(app.ID, id, tc.expires); err != nil {
				t.Fatal(err)
			}
			check("marked again")
		})
	}
}

// A row whose expiry cannot be read must not keep the other expired apps
// around. SQLite can hold one in a form that does not scan.
func TestUnreadableExpiryDoesNotHideOtherExpiredApps(t *testing.T) {
	store := mustOpenDB(t)
	owner := mustCreateUser(t, store, "owner", "developer")
	now := time.Now().UTC()
	expires := now.Add(-time.Hour)
	for slug, id := range map[string]string{"broken": "abcdef0123456789abcdef0123456789", "healthy": "0123456789abcdef0123456789abcdef"} {
		app := mustCreateApp(t, store, slug, owner.ID)
		if err := store.UpsertDevelopmentSession(db.UpsertDevelopmentSessionParams{ID: id, AppID: app.ID, TargetKind: db.DevelopmentTargetEphemeral, ExpiresAt: &expires}); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkEphemeralApp(app.ID, id, expires); err != nil {
			t.Fatal(err)
		}
		if slug == "broken" && !store.IsPostgres() {
			if _, err := store.DB().Exec(`UPDATE ephemeral_apps SET expires_at = '2000-01-01 00:00:00 -0700 -0700' WHERE app_id = ?`, app.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	apps, err := store.ListExpiredEphemeralApps(now)
	found := false
	for _, app := range apps {
		found = found || app.Slug == "healthy"
	}
	if !found {
		t.Fatalf("expired apps = %+v (err %v), want healthy listed", apps, err)
	}
	if !store.IsPostgres() && (err == nil || !strings.Contains(err.Error(), `"broken"`)) {
		t.Fatalf("err = %v, want the unreadable app named", err)
	}
}
