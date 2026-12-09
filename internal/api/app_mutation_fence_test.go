package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
)

type refusingSecretsCleaner struct{}

func (refusingSecretsCleaner) CleanupApp(context.Context, int64) error {
	return errors.New("provider unavailable")
}

// TestAppMutationFence_DeletionWaitsForAnInFlightMutation pins that a
// request changing an app finishes against the app it was authorized for.
// The member revoke below is authorized against "x", then held between that
// authorization and its write. Were the deletion of "x" allowed to finish in
// that window, another user could create a new "x" and the held revoke would
// remove a member of an app its caller never had rights to. Deletion instead
// waits for the in-flight mutation, so the revoke lands on the app it was
// authorized for and the new app keeps its member.
//
// The tombstoned case runs the same race against the DELETE that finishes a
// deletion whose cleanup was deferred, since a DELETE is let through on a
// tombstoned app.
func TestAppMutationFence_DeletionWaitsForAnInFlightMutation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tombstoned bool
	}{
		{name: "live app", tombstoned: false},
		{name: "tombstoned app", tombstoned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store := newTestServer(t)
			aliceID, aliceTok := mkUser(t, store, "alice", "developer")
			otherID, _ := mkUser(t, store, "other", "developer")
			bobID, _ := mkUser(t, store, "bob", "developer")
			if _, err := store.CreateApp(db.CreateAppParams{Slug: "x", Name: "X", OwnerID: aliceID}); err != nil {
				t.Fatal(err)
			}
			if err := store.GrantAppAccess("x", bobID); err != nil {
				t.Fatal(err)
			}
			if tc.tombstoned {
				srv.SetSecretsCleaner(refusingSecretsCleaner{})
				if rec := do(t, srv, "DELETE", "/api/apps/x", aliceTok, nil); rec.Code != http.StatusOK {
					t.Fatalf("first delete = %d %s", rec.Code, rec.Body.String())
				}
				app, err := store.GetAppBySlug("x")
				if err != nil || app.Status != "deleting" {
					t.Fatalf("want x tombstoned after a deferred cleanup, got %+v err=%v", app, err)
				}
				srv.SetSecretsCleaner(nil)
			}

			gate := gateAfterAuthorization(srv, "/api/apps/x/members")
			req := httptest.NewRequest("DELETE", "/api/apps/x/members", strings.NewReader(`{"username":"bob"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+aliceTok)
			revoke := httptest.NewRecorder()
			revokeDone := make(chan struct{})
			go func() {
				defer close(revokeDone)
				srv.Router().ServeHTTP(revoke, req)
			}()
			select {
			case <-gate.reached:
			case <-revokeDone:
				t.Fatalf("revoke answered %d before it was authorized: %s", revoke.Code, revoke.Body.String())
			}

			var deletion *httptest.ResponseRecorder
			deleteDone := make(chan struct{})
			go func() {
				defer close(deleteDone)
				deletion = do(t, srv, "DELETE", "/api/apps/x", aliceTok, nil)
			}()

			recreate := func() {
				t.Helper()
				if _, err := store.CreateApp(db.CreateAppParams{Slug: "x", Name: "Other X", OwnerID: otherID}); err != nil {
					t.Fatal(err)
				}
				if err := store.GrantAppAccess("x", bobID); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-deleteDone:
				// The deletion did not wait: the slug is free while the revoke is held.
				recreate()
				close(gate.release)
				<-revokeDone
			case <-time.After(300 * time.Millisecond):
				close(gate.release)
				<-revokeDone
				<-deleteDone
				if revoke.Code != http.StatusNoContent && revoke.Code != http.StatusOK {
					t.Errorf("held revoke = %d, want it to land on the app it was authorized for; body=%s", revoke.Code, revoke.Body.String())
				}
				recreate()
			}
			if deletion.Code != http.StatusOK {
				t.Fatalf("delete = %d %s", deletion.Code, deletion.Body.String())
			}

			ok, err := store.UserCanAccessApp("x", bobID)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				t.Fatal("the revoke authorized against the deleted app removed bob from the new app that took its slug")
			}
		})
	}
}

// blockingSecretsCleaner holds deletion between its tombstone and its row
// delete: the first call closes entered and waits for release.
type blockingSecretsCleaner struct {
	entered, release chan struct{}
}

func (c blockingSecretsCleaner) CleanupApp(context.Context, int64) error {
	close(c.entered)
	<-c.release
	return nil
}

// TestAppMutationFence_RowDeleteWaitsForAMutationAuthorizedAfterTheTombstone
// covers the window between the tombstone and the row delete. A DELETE is let
// through on a tombstoned app, so a member revoke can be authorized while
// deletion runs its cleanup; the fence around the row delete keeps the slug
// until that revoke has written.
func TestAppMutationFence_RowDeleteWaitsForAMutationAuthorizedAfterTheTombstone(t *testing.T) {
	srv, store := newTestServer(t)
	aliceID, aliceTok := mkUser(t, store, "alice", "developer")
	otherID, _ := mkUser(t, store, "other", "developer")
	bobID, _ := mkUser(t, store, "bob", "developer")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "x", Name: "X", OwnerID: aliceID}); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccess("x", bobID); err != nil {
		t.Fatal(err)
	}
	cleaner := blockingSecretsCleaner{entered: make(chan struct{}), release: make(chan struct{})}
	srv.SetSecretsCleaner(cleaner)

	var deletion *httptest.ResponseRecorder
	deleteDone := make(chan struct{})
	go func() {
		defer close(deleteDone)
		deletion = do(t, srv, "DELETE", "/api/apps/x", aliceTok, nil)
	}()
	select {
	case <-cleaner.entered:
	case <-deleteDone:
		t.Fatalf("delete answered %d before its cleanup: %s", deletion.Code, deletion.Body.String())
	}

	gate := gateAfterAuthorization(srv, "/api/apps/x/members")
	req := httptest.NewRequest("DELETE", "/api/apps/x/members", strings.NewReader(`{"username":"bob"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+aliceTok)
	revoke := httptest.NewRecorder()
	revokeDone := make(chan struct{})
	go func() {
		defer close(revokeDone)
		srv.Router().ServeHTTP(revoke, req)
	}()
	select {
	case <-gate.reached:
	case <-revokeDone:
		close(cleaner.release)
		<-deleteDone
		t.Fatalf("revoke on a tombstoned app answered %d before it was authorized, so the window is not exercised: %s", revoke.Code, revoke.Body.String())
	}

	close(cleaner.release)
	select {
	case <-deleteDone:
		// The row went while the revoke is held: the slug is free.
		if _, err := store.CreateApp(db.CreateAppParams{Slug: "x", Name: "Other X", OwnerID: otherID}); err != nil {
			t.Fatal(err)
		}
		if err := store.GrantAppAccess("x", bobID); err != nil {
			t.Fatal(err)
		}
		close(gate.release)
		<-revokeDone
	case <-time.After(300 * time.Millisecond):
		close(gate.release)
		<-revokeDone
		<-deleteDone
		if _, err := store.CreateApp(db.CreateAppParams{Slug: "x", Name: "Other X", OwnerID: otherID}); err != nil {
			t.Fatal(err)
		}
		if err := store.GrantAppAccess("x", bobID); err != nil {
			t.Fatal(err)
		}
	}
	if deletion.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", deletion.Code, deletion.Body.String())
	}
	ok, err := store.UserCanAccessApp("x", bobID)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("a revoke authorized against the tombstoned app removed bob from the new app that took its slug")
	}
}
