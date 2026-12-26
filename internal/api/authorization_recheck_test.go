package api_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// heldBody runs before on its first Read, which is when a client that opened
// the request and held its body back finally sends it.
type heldBody struct {
	before func()
	io.Reader
}

func (b *heldBody) Read(p []byte) (int, error) {
	if b.before != nil {
		b.before()
		b.before = nil
	}
	return b.Reader.Read(p)
}

func doHeld(t *testing.T, srv *api.Server, method, path, contentType, token string, body []byte, before func()) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, &heldBody{before: before, Reader: bytes.NewReader(body)})
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

// A caller who loses the app, or their role or sessions, while their request is
// still arriving changes nothing with it.
func TestMutationsAuthorizeAfterTheBodyArrived(t *testing.T) {
	bundle, bundleType := buildBundleUpload(t, "app.py", "print('late')\n")
	const jsonType = "application/json"
	requests := []struct {
		name, method, path, contentType string
		body                            []byte
	}{
		{"deploy", http.MethodPost, "/api/apps/b/deploy", bundleType, bundle.Bytes()},
		{"draft", http.MethodPost, "/api/apps/b/drafts", bundleType, bundle.Bytes()},
		{"env", http.MethodPut, "/api/apps/b/env/LATE", jsonType, []byte(`{"value":"x"}`)},
		{"settings", http.MethodPatch, "/api/apps/b", jsonType, []byte(`{"name":"late"}`)},
		{"schedule", http.MethodPost, "/api/apps/b/schedules", jsonType, validScheduleBody(t)},
		{"shared data", http.MethodPost, "/api/apps/b/shared-data", jsonType, []byte(`{"source_slug":"source"}`)},
		{"entitlement", http.MethodPut, "/api/apps/b/entitlements/late", jsonType, []byte(`{"description":"late"}`)},
		{"data file", http.MethodPut, "/api/apps/b/data/late.txt", "application/octet-stream", []byte("late")},
	}
	for _, lose := range []string{"removed as member", "transferred the app", "signed out everywhere", "demoted from admin"} {
		for _, tc := range requests {
			t.Run(lose+"/"+tc.name, func(t *testing.T) {
				dataDir := t.TempDir()
				srv, store := newDataTestServer(t, t.TempDir(), dataDir, 0)
				boots := 0
				srv.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
					boots++
					return nil, errors.New("no replica in this test")
				})
				ownerID, owner := mkUser(t, store, "owner", "developer")
				otherID, other := mkUser(t, store, "other", "developer")
				for _, slug := range []string{"b", "source"} {
					if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: ownerID, Access: "private"}); err != nil {
						t.Fatal(err)
					}
				}
				actor, loseApp := owner, func() {
					if rec := do(t, srv, http.MethodPost, "/api/apps/b/owner", owner, []byte(`{"username":"other"}`)); rec.Code != http.StatusOK {
						t.Errorf("transfer = %d %s", rec.Code, rec.Body)
					}
				}
				if lose == "removed as member" {
					for _, slug := range []string{"b", "source"} {
						if err := store.GrantAppAccessWithRole(slug, otherID, "manager"); err != nil {
							t.Fatal(err)
						}
					}
					actor, loseApp = other, func() {
						if err := store.RevokeAppAccess("b", otherID); err != nil {
							t.Error(err)
						}
					}
				}

				signedOut := lose == "signed out everywhere"
				switch lose {
				case "signed out everywhere":
					loseApp = func() {
						if err := store.BumpTokenEpoch(ownerID); err != nil {
							t.Error(err)
						}
					}
				case "demoted from admin":
					adminID, admin := mkUser(t, store, "admin", "admin")
					mkUser(t, store, "other-admin", "admin")
					actor, loseApp = admin, func() {
						if err := store.SetManualRole(adminID, "developer"); err != nil {
							t.Error(err)
						}
					}
				}

				rec := doHeld(t, srv, tc.method, tc.path, tc.contentType, actor, tc.body, loseApp)
				if (rec.Code == http.StatusUnauthorized) != signedOut ||
					!signedOut && rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
					t.Errorf("answered %d %s, want a refusal", rec.Code, rec.Body)
				}
				app, err := store.GetAppBySlug("b")
				if err != nil {
					t.Fatal(err)
				}
				drafts, err1 := store.ListDeploymentDrafts(app.ID)
				env, err2 := store.ListAppEnvVars(app.ID)
				schedules, err3 := store.ListSchedulesByApp(app.ID)
				mounts, err4 := store.ListSharedDataSources(app.ID)
				entitlements, err5 := store.ListAppEntitlements(app.ID)
				if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
					t.Fatal(err)
				}
				if boots+len(drafts)+len(env)+len(schedules)+len(mounts)+len(entitlements) != 0 || app.Name != "b" {
					t.Errorf("app changed: boots=%d drafts=%d env=%d schedules=%d mounts=%d entitlements=%d name=%q",
						boots, len(drafts), len(env), len(schedules), len(mounts), len(entitlements), app.Name)
				}
				if _, err := os.Lstat(filepath.Join(dataDir, "b", "late.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the refused upload is in the app's data (%v)", err)
				}
			})
		}
	}
}

// A draft belongs to the app its uploader was authorized for, not to another
// app that took the slug while the bundle was arriving.
func TestDraftDoesNotLandOnARecreatedApp(t *testing.T) {
	srv, store := newQuotaTestServer(t, t.TempDir(), 0)
	_, first := mkUser(t, store, "first", "developer")
	secondID, second := mkUser(t, store, "second", "developer")
	if rec := do(t, srv, http.MethodPost, "/api/apps", first, []byte(`{"slug":"b","name":"b"}`)); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	bundle, contentType := buildBundleUpload(t, "app.py", "print('first')\n")
	rec := doHeld(t, srv, http.MethodPost, "/api/apps/b/drafts", contentType, first, bundle.Bytes(), func() {
		if rec := do(t, srv, http.MethodDelete, "/api/apps/b", first, nil); rec.Code != http.StatusOK {
			t.Errorf("delete = %d %s", rec.Code, rec.Body)
		}
		if rec := do(t, srv, http.MethodPost, "/api/apps", second, []byte(`{"slug":"b","name":"b"}`)); rec.Code != http.StatusCreated {
			t.Errorf("recreate = %d %s", rec.Code, rec.Body)
		}
	})
	if rec.Code != http.StatusNotFound {
		t.Errorf("draft upload = %d %s, want 404", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	app, err := store.GetAppBySlug("b")
	if err != nil || app.OwnerID != secondID {
		t.Fatalf("app = %+v, %v", app, err)
	}
	if drafts, err := store.ListDeploymentDrafts(app.ID); err != nil || len(drafts) != 0 {
		t.Errorf("the new app holds %d drafts of the old one (%v)", len(drafts), err)
	}
}
