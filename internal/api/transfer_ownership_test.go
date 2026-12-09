package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/db"
)

// TestTransferOwnership_Gate pins who may transfer: the current owner and
// platform admin/operator can; a manager-role member cannot (ownership is a
// step above manage, matching Posit Connect's owner-vs-collaborator split).
func TestTransferOwnership_Gate(t *testing.T) {
	srv, store := newTestServer(t)
	ownerID, ownerTok := mkUser(t, store, "owner", "developer")
	aliceID, _ := mkUser(t, store, "alice", "developer")
	mgrID, mgrTok := mkUser(t, store, "mgr", "developer")
	_, adminTok := mkUser(t, store, "boss", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "xfer", Name: "Xfer", OwnerID: ownerID}); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccessWithRole("xfer", mgrID, "manager"); err != nil {
		t.Fatal(err)
	}

	rec := do(t, srv, "POST", "/api/apps/xfer/owner", mgrTok, []byte(`{"username":"alice"}`))
	if rec.Code != http.StatusForbidden {
		t.Errorf("manager transfer = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	rec = do(t, srv, "POST", "/api/apps/xfer/owner", ownerTok, []byte(`{"username":"alice"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner transfer = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	app, err := store.GetAppBySlug("xfer")
	if err != nil {
		t.Fatal(err)
	}
	if app.OwnerID != aliceID {
		t.Errorf("owner_id = %d, want %d (alice)", app.OwnerID, aliceID)
	}

	// The old owner has no membership on the (private) app anymore: locked out
	// with the anti-enumeration 404 shape.
	rec = do(t, srv, "GET", "/api/apps/xfer", ownerTok, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("old owner GET after transfer = %d, want 404", rec.Code)
	}

	// Admin can transfer it back without being owner or member.
	rec = do(t, srv, "POST", "/api/apps/xfer/owner", adminTok, []byte(fmt.Sprintf(`{"user_id":%d}`, ownerID)))
	if rec.Code != http.StatusOK {
		t.Errorf("admin transfer = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// The transfer is audited with before/after.
	rec = do(t, srv, "GET", "/api/audit?action=transfer_ownership", adminTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit read = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "transfer_ownership") {
		t.Errorf("expected transfer_ownership audit events, got %s", rec.Body.String())
	}
}

// TestTransferOwnership_TargetValidation pins the target rules: system users
// are refused, unknown users 404, and transferring to the current owner is an
// idempotent no-op.
func TestTransferOwnership_TargetValidation(t *testing.T) {
	srv, store := newTestServer(t)
	ownerID, ownerTok := mkUser(t, store, "owner", "developer")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "xfer", Name: "Xfer", OwnerID: ownerID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer"); err != nil {
		t.Fatal(err)
	}

	rec := do(t, srv, "POST", "/api/apps/xfer/owner", ownerTok, []byte(`{"username":"__deploy__"}`))
	if rec.Code != http.StatusForbidden {
		t.Errorf("transfer to system user = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	rec = do(t, srv, "POST", "/api/apps/xfer/owner", ownerTok, []byte(`{"username":"ghost"}`))
	if rec.Code != http.StatusNotFound {
		t.Errorf("transfer to unknown user = %d, want 404", rec.Code)
	}
	rec = do(t, srv, "POST", "/api/apps/xfer/owner", ownerTok, []byte(`{"username":"owner"}`))
	if rec.Code != http.StatusOK {
		t.Errorf("transfer to current owner = %d, want 200 (no-op)", rec.Code)
	}
	rec = do(t, srv, "POST", "/api/apps/xfer/owner", ownerTok, []byte(`{}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("transfer with no target = %d, want 400", rec.Code)
	}
}

// authorizedGate holds the first request to path between its authorization
// and its write: it closes reached there and waits for release.
type authorizedGate struct {
	reached, release chan struct{}
}

func gateAfterAuthorization(srv *api.Server, path string) *authorizedGate {
	g := &authorizedGate{reached: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	srv.SetAppMutationAuthorizedHook(func(r *http.Request) {
		if r.URL.Path != path {
			return
		}
		once.Do(func() {
			close(g.reached)
			<-g.release
		})
	})
	return g
}

// TestTransferOwnership_WriteTargetsTheAuthorizedApp pins that a transfer
// changes only the app the caller was authorized for, as it stood when
// authorized. Between the authorization and the write the app can be
// deleted and its slug taken by another user's app, tombstoned by a
// deletion, or handed to someone else by a concurrent transfer; in each case
// the write must not land.
func TestTransferOwnership_WriteTargetsTheAuthorizedApp(t *testing.T) {
	cases := []struct {
		name string
		// target is the username the transfer names; empty means alice.
		target   string
		interval func(t *testing.T, store *db.Store, ownerID, otherID int64)
		wantCode int
		// wantOwner reports which user must own the "xfer" row afterwards.
		wantOwner func(ownerID, otherID, aliceID int64) int64
	}{
		{
			name: "slug reused by another user's app",
			interval: func(t *testing.T, store *db.Store, _, otherID int64) {
				if err := store.DeleteApp("xfer"); err != nil {
					t.Fatal(err)
				}
				if _, err := store.CreateApp(db.CreateAppParams{Slug: "xfer", Name: "Other", OwnerID: otherID}); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:  http.StatusNotFound,
			wantOwner: func(_, otherID, _ int64) int64 { return otherID },
		},
		{
			name: "app tombstoned by a deletion",
			interval: func(t *testing.T, store *db.Store, _, _ int64) {
				if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "xfer", Status: "deleting"}); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:  http.StatusConflict,
			wantOwner: func(ownerID, _, _ int64) int64 { return ownerID },
		},
		{
			name: "ownership moved by a concurrent transfer",
			interval: func(t *testing.T, store *db.Store, _, otherID int64) {
				if _, err := store.DB().Exec(`UPDATE apps SET owner_id = ? WHERE slug = 'xfer'`, otherID); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:  http.StatusConflict,
			wantOwner: func(_, otherID, _ int64) int64 { return otherID },
		},
		{
			// A transfer to the owner it was authorized against writes
			// nothing, so it must not report a success the stored owner
			// contradicts.
			name:   "transfer to the current owner overtaken by a concurrent transfer",
			target: "owner",
			interval: func(t *testing.T, store *db.Store, _, otherID int64) {
				if _, err := store.DB().Exec(`UPDATE apps SET owner_id = ? WHERE slug = 'xfer'`, otherID); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:  http.StatusConflict,
			wantOwner: func(_, otherID, _ int64) int64 { return otherID },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, store := newTestServer(t)
			ownerID, ownerTok := mkUser(t, store, "owner", "developer")
			otherID, _ := mkUser(t, store, "other", "developer")
			aliceID, _ := mkUser(t, store, "alice", "developer")
			if _, err := store.CreateApp(db.CreateAppParams{Slug: "xfer", Name: "Xfer", OwnerID: ownerID}); err != nil {
				t.Fatal(err)
			}

			gate := gateAfterAuthorization(srv, "/api/apps/xfer/owner")
			target := tc.target
			if target == "" {
				target = "alice"
			}
			req := httptest.NewRequest("POST", "/api/apps/xfer/owner", strings.NewReader(`{"username":"`+target+`"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+ownerTok)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.Router().ServeHTTP(rec, req)
			}()
			select {
			case <-gate.reached:
			case <-done:
				t.Fatalf("handler answered %d before it was authorized: %s", rec.Code, rec.Body.String())
			}
			tc.interval(t, store, ownerID, otherID)
			close(gate.release)
			<-done

			if rec.Code != tc.wantCode {
				t.Errorf("transfer = %d, want %d; body=%s", rec.Code, tc.wantCode, rec.Body.String())
			}
			app, err := store.GetAppBySlug("xfer")
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.wantOwner(ownerID, otherID, aliceID); app.OwnerID != want {
				t.Errorf("owner_id = %d, want %d (alice is %d)", app.OwnerID, want, aliceID)
			}
		})
	}
}
