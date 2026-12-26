package access_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rvben/shinyhub/internal/access"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// The allowlist of a service credential decides which apps it opens. Its role
// and the app's visibility neither add to it nor take away from it.
func TestAccess_ServiceCredentialFollowsItsAllowlist(t *testing.T) {
	store := makeStore(t)
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: "h", Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.GetUserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	account, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	visibilities := []string{"private", "shared", "public"}
	for _, vis := range visibilities {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: vis, Name: vis, OwnerID: owner.ID, Access: vis}); err != nil {
			t.Fatal(err)
		}
	}
	reached := false
	handler := access.Middleware(store, "test-secret", nil, store.LookupContextUser)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	for _, scope := range []struct {
		name       string
		restricted bool
		apps       []string
		want       bool
	}{
		{"in the allowlist", true, visibilities, true},
		{"outside the allowlist", true, []string{"other"}, false},
		{"empty allowlist", true, nil, false},
		{"no allowlist", false, nil, true},
	} {
		for _, role := range []string{"viewer", "developer", "operator", "admin"} {
			for _, slug := range visibilities {
				t.Run(scope.name+"/"+role+"/"+slug, func(t *testing.T) {
					u := *account.ContextUser()
					u.Role, u.AppScope, u.AppScopeRestricted = role, scope.apps, scope.restricted
					req := httptest.NewRequest(http.MethodPost, "/app/"+slug+"/mcp", nil)
					req = req.WithContext(auth.WithUser(req.Context(), &u))
					rec := httptest.NewRecorder()
					reached = false
					handler.ServeHTTP(rec, req)
					if reached != scope.want || (!scope.want && rec.Code != http.StatusForbidden) {
						t.Errorf("status %d, reached the app: %v, want %v", rec.Code, reached, scope.want)
					}
				})
			}
		}
	}
}
