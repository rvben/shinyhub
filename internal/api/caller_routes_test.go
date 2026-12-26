package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/worker"
)

// uploadRoutes judge the uploaded bytes before they authorize the caller again
// under the deploy lock, so a body that is no bundle is refused as such.
// TestMutationsAuthorizeAfterTheBodyArrived drives them with a real one.
var uploadRoutes = map[string]bool{
	"POST /api/apps/{slug}/deploy": true,
	"POST /api/apps/{slug}/drafts": true,
}

// A client decides how long the body of its request takes. Every route that
// changes something and reads a body refuses a caller whose sessions were
// revoked before that body arrived. The routes come from the router, so a new
// one is covered without being listed here.
func TestRoutesRefuseACallerRevokedWhileTheBodyArrived(t *testing.T) {
	srv, _ := newTestServer(t)
	read := 0
	for _, route := range apiRoutes(t, srv.Router()) {
		method, pattern, _ := strings.Cut(route, " ")
		switch {
		case publicAPIRoutes[route], uploadRoutes[route]:
			continue
		case method != http.MethodPost && method != http.MethodPut && method != http.MethodPatch && method != http.MethodDelete:
			continue
		}
		t.Run(route, func(t *testing.T) {
			srv, store := newTestServer(t)
			workers, err := worker.NewRegistry(store)
			if err != nil {
				t.Fatal(err)
			}
			srv.SetWorkerRegistry(workers) // without it, worker routes answer before they read
			mkUser(t, store, "other-admin", "admin")
			adminID, admin := mkUser(t, store, "admin", "admin")
			if _, err := store.CreateApp(db.CreateAppParams{Slug: "1", Name: "1", OwnerID: adminID, Access: "private"}); err != nil {
				t.Fatal(err)
			}
			arrived := false
			rec := doHeld(t, srv, method, concretePath(pattern, "1"), "application/json", admin, []byte(`{}`), func() {
				arrived = true
				if err := store.BumpTokenEpoch(adminID); err != nil {
					t.Error(err)
				}
			})
			if !arrived {
				t.Skipf("answered %d without reading the body", rec.Code)
			}
			read++
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("answered %d %s, want 401", rec.Code, rec.Body)
			}
		})
	}
	// Guards the walk itself: a change to it that stops the bodies from being
	// read would otherwise pass every route.
	if read < 30 {
		t.Errorf("only %d routes read their body", read)
	}
}
