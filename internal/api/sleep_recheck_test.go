package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// A sleep request that waited for another operation applies to the app and the
// rights it was authorized for, and not to an app that took the slug meanwhile.
func TestSleepAuthorizesAgainAfterWaiting(t *testing.T) {
	for _, change := range []string{"recreated by somebody else", "caller removed", "nothing"} {
		t.Run(change, func(t *testing.T) {
			srv, _, store := newWorkerAdminServer(t)
			owner := ctxUser(t, store, "owner", "developer")
			other := ctxUser(t, store, "other", "developer")
			member := ctxUser(t, store, "member", "developer")
			create := func(ownerID int64) {
				if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "demo", OwnerID: ownerID, Access: "private"}); err != nil {
					t.Fatal(err)
				}
				if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "demo", Status: "running"}); err != nil {
					t.Fatal(err)
				}
			}
			create(owner.ID)
			if err := store.GrantAppAccessWithRole("demo", member.ID, "manager"); err != nil {
				t.Fatal(err)
			}
			slept := 0
			srv.SetSleepOp(func(string) error { slept++; return nil })

			release := srv.acquireDeployLock("demo")
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec := httptest.NewRecorder()
				req := withURLParam(httptest.NewRequest(http.MethodPost, "/api/apps/demo/sleep", nil), "slug", "demo")
				srv.handleSleepApp(rec, req.WithContext(auth.WithUser(req.Context(), member)))
				done <- rec
			}()
			waitForGoroutineIn(t, done, "(*Server).handleSleepApp", "(*Server).acquireDeployLock")
			want, wantSlept := http.StatusOK, 1
			switch change {
			case "recreated by somebody else":
				if err := store.DeleteApp("demo"); err != nil {
					t.Fatal(err)
				}
				create(other.ID)
				want, wantSlept = http.StatusNotFound, 0
			case "caller removed":
				if err := store.RevokeAppAccess("demo", member.ID); err != nil {
					t.Fatal(err)
				}
				want, wantSlept = http.StatusNotFound, 0
			}
			release()
			rec := <-done
			if rec.Code != want || slept != wantSlept {
				t.Errorf("sleep = %d, ran %d times, want %d and %d: %s", rec.Code, slept, want, wantSlept, rec.Body)
			}
		})
	}
}
