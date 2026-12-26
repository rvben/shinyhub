package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
)

// as runs a request as a new user with the developer role.
func (f *sharedRevokeFixture) as(t *testing.T, username, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	user, err := f.srv.store.GetUserByUsername(username)
	if err != nil {
		if err := f.srv.store.CreateUser(db.CreateUserParams{Username: username, PasswordHash: "unused", Role: "developer"}); err != nil {
			t.Fatal(err)
		}
		if user, err = f.srv.store.GetUserByUsername(username); err != nil {
			t.Fatal(err)
		}
	}
	token, err := auth.IssueJWT(user.ID, username, "developer", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	admin := f.token
	f.token = token
	defer func() { f.token = admin }()
	return f.request(method, path, body)
}

// member makes username a member of slug.
func (f *sharedRevokeFixture) member(t *testing.T, slug, username, role string) {
	t.Helper()
	f.as(t, username, "GET", "/api/apps", "")
	user, err := f.srv.store.GetUserByUsername(username)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.srv.store.GrantAppAccessWithRole(slug, user.ID, role); err != nil {
		t.Fatal(err)
	}
}

// A mount makes every file of the source readable to the app that has it, so
// making one takes the right to read those files.
func TestMountingDataTakesManagingTheSourceApp(t *testing.T) {
	for _, tc := range []struct {
		name, role, access string
		want               int
	}{
		{"manager", "manager", "private", http.StatusCreated},
		{"viewer", "viewer", "private", http.StatusForbidden},
		{"visitor of a public app", "", "public", http.StatusForbidden},
		{"somebody without access", "", "private", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedRevokeFixture(t, process.NewNativeRuntime())
			if err := f.srv.store.RevokeSharedData(f.app.ID, f.source.ID); err != nil {
				t.Fatal(err)
			}
			f.member(t, "consumer", "dana", "manager")
			if tc.role != "" {
				f.member(t, "source", "dana", tc.role)
			}
			if err := f.srv.store.SetAppAccess("source", tc.access); err != nil {
				t.Fatal(err)
			}
			rec := f.as(t, "dana", "POST", "/api/apps/consumer/shared-data", `{"source_slug":"source"}`)
			if rec.Code != tc.want {
				t.Fatalf("mount = %d %s, want %d", rec.Code, rec.Body, tc.want)
			}
			mounts, err := f.srv.store.ListSharedDataSources(f.app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mounted := len(mounts) == 2; mounted != (tc.want == http.StatusCreated) {
				t.Errorf("mounts after the request: %d", len(mounts))
			}
		})
	}
}

func TestSourceManagersSeeAndEndMountsOfTheirData(t *testing.T) {
	f := newSharedRevokeFixture(t, process.NewNativeRuntime())
	f.member(t, "source", "sam", "manager")
	f.member(t, "source", "vera", "viewer")

	if rec := f.as(t, "vera", "GET", "/api/apps/source/shared-data/consumers", ""); rec.Code != http.StatusForbidden {
		t.Errorf("viewer lists consumers: %d %s", rec.Code, rec.Body)
	}
	rec := f.as(t, "sam", "GET", "/api/apps/source/shared-data/consumers", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"consumer_slug":"consumer"`) || !strings.Contains(rec.Body.String(), `"total":1`) {
		t.Fatalf("manager lists consumers: %d %s", rec.Code, rec.Body)
	}

	const path = "/api/apps/source/shared-data/consumers/consumer"
	if rec := f.as(t, "vera", "DELETE", path, ""); rec.Code != http.StatusForbidden {
		t.Errorf("viewer ends a mount: %d %s", rec.Code, rec.Body)
	}
	// Managing one app gives no say over an app that does not mount its data.
	if rec := f.as(t, "sam", "DELETE", "/api/apps/source/shared-data/consumers/keep?restart=true", ""); rec.Code != http.StatusNotFound {
		t.Errorf("app without the mount: %d %s", rec.Code, rec.Body)
	}
	if rec := f.as(t, "sam", "DELETE", path, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("manager ends the mount: %d %s", rec.Code, rec.Body)
	}
	mounts, err := f.srv.store.ListSharedDataSources(f.app.ID)
	if err != nil || len(mounts) != 1 || mounts[0].SourceSlug != "keep" {
		t.Fatalf("mounts left: %+v %v", mounts, err)
	}
	links := filepath.Join(f.dataDir, "consumer", "shared")
	if _, err := os.Lstat(filepath.Join(links, "source")); !os.IsNotExist(err) {
		t.Errorf("link to the source data is still there: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(links, "keep")); err != nil {
		t.Errorf("the other mount lost its link: %v", err)
	}
	if rec := f.as(t, "sam", "DELETE", path, ""); rec.Code != http.StatusNotFound {
		t.Errorf("ending it twice: %d %s", rec.Code, rec.Body)
	}
}

// Whoever ends the mount learns that the other app did not come back, and only
// its own managers learn what it printed when it failed.
func TestEndingAMountDoesNotShowWhyTheOtherAppFailed(t *testing.T) {
	for _, role := range []string{"", "manager"} {
		f := newSharedRevokeFixture(t, process.NewNativeRuntime())
		f.srv.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
			return nil, errors.New("crashed: password=synthetic")
		})
		if err := f.srv.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "consumer", Status: "running"}); err != nil {
			t.Fatal(err)
		}
		f.member(t, "source", "sam", "manager")
		if role != "" {
			f.member(t, "consumer", "sam", role)
		}
		rec := f.as(t, "sam", "DELETE", "/api/apps/source/shared-data/consumers/consumer?restart=true", "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"unmounted":true`) || !strings.Contains(rec.Body.String(), `"restart_error"`) {
			t.Fatalf("role %q: %d %s", role, rec.Code, rec.Body)
		}
		if shown := strings.Contains(rec.Body.String(), "password=synthetic"); shown != (role == "manager") {
			t.Errorf("role %q: crash output shown = %v: %s", role, shown, rec.Body)
		}
	}
}
