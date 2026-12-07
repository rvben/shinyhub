package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func TestAppResourceRevisionIsStableAndOpaque(t *testing.T) {
	app := &db.App{
		ID: 7, Slug: "sales", Name: "Sales", OwnerID: 3, Access: "private",
		Status: "running", UpdatedAt: time.Date(2026, 8, 17, 10, 0, 0, 0, time.UTC),
		ContentDigest: "sha256:old", Replicas: 2,
	}
	first := appResourceRevision(app)
	second := appResourceRevision(app)
	if first != second || !strings.HasPrefix(first, "rev:app:") || len(first) != len("rev:app:")+64 {
		t.Fatalf("revision is not stable and opaque: %q / %q", first, second)
	}
	app.CurrentVersion = "refused-attempt"
	app.LastDeploymentStatus = "failed"
	if appResourceRevision(app) != first {
		t.Fatal("unpublished attempt changed revision")
	}
	app.ReleaseNumber++
	if appResourceRevision(app) == first {
		t.Fatal("published release did not change revision")
	}
	app.ReleaseNumber--
	app.Access = "public"
	if changed := appResourceRevision(app); changed == first {
		t.Fatal("revision did not change with durable app state")
	}
}

func TestResourceRevisionPreconditionConflict(t *testing.T) {
	app := &db.App{ID: 1, Slug: "demo", Name: "Demo", Access: "private", UpdatedAt: time.Now()}
	req := httptest.NewRequest(http.MethodPatch, "/api/apps/demo", nil)
	req.Header.Set(hdrIfResourceRevision, "rev:app:stale")
	rec := httptest.NewRecorder()
	if !checkAppPreconditions(rec, req, app) {
		t.Fatal("stale resource revision was accepted")
	}
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "re-run plan") {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
}

// The orphan-risk marker is the server's own bookkeeping about elastic
// workers: a worker spawn sets it and a later probe clears it. Neither is a
// change to the app a plan describes, so neither may move the revision a
// saved plan is pinned to.
func TestResourceRevisionIgnoresElasticOrphanRiskMarker(t *testing.T) {
	store := dbtest.New(t)
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: "x", Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.GetUserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	// The row's timestamp has one-second resolution, so it is moved into the
	// past for a write that restamps it to be visible.
	if _, err := store.DB().Exec(`UPDATE apps SET updated_at = '2026-01-01 00:00:00' WHERE slug = ?`, "demo"); err != nil {
		t.Fatal(err)
	}
	revision := func() string {
		t.Helper()
		app, err := store.GetAppBySlug("demo")
		if err != nil {
			t.Fatal(err)
		}
		return appResourceRevision(app)
	}
	planned := revision()
	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}

	if err := store.MarkElasticOrphanRisk(app.ID); err != nil {
		t.Fatal(err)
	}
	if risk, err := store.AppElasticOrphanRisk(app.ID); err != nil || !risk {
		t.Fatalf("marker after mark = %v, %v; want set", risk, err)
	}
	if got := revision(); got != planned {
		t.Error("an elastic worker spawn recording orphan risk changed the app's resource revision")
	}

	if err := store.ClearElasticOrphanRisk(app.ID); err != nil {
		t.Fatal(err)
	}
	if risk, err := store.AppElasticOrphanRisk(app.ID); err != nil || risk {
		t.Fatalf("marker after clear = %v, %v; want unset", risk, err)
	}
	if got := revision(); got != planned {
		t.Error("discharging the orphan-risk marker changed the app's resource revision")
	}

	// Positive control: a write that does change the app moves the revision.
	if _, err := store.DB().Exec(`UPDATE apps SET name = 'Renamed', updated_at = CURRENT_TIMESTAMP WHERE slug = ?`, "demo"); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got == planned {
		t.Error("renaming the app left the resource revision unchanged; the test cannot see a change")
	}
}
