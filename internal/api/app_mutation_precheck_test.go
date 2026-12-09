package api_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
)

// readCounter counts the bytes the server reads of a request body.
type readCounter struct {
	r    io.Reader
	read int
}

func (c *readCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	return n, err
}

// A fenced app mutation that its handler would refuse, for its app or its
// caller, is answered before any of its body is read: the server must not
// hold a large body, or wait for a slow one, only to refuse it.
func TestFencedAppMutation_RefusesBeforeReadingTheBody(t *testing.T) {
	srv, store := newTestServer(t)
	ownerID, ownerTok := mkUser(t, store, "owner", "developer")
	_, strangerTok := mkUser(t, store, "stranger", "developer")
	mgrID, mgrTok := mkUser(t, store, "mgr", "developer")
	_, adminTok := mkUser(t, store, "boss", "admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "fenced", Name: "Fenced", OwnerID: ownerID}); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccessWithRole("fenced", mgrID, "manager"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "gone", Name: "Gone", OwnerID: ownerID}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "gone", Status: "deleting"}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, method, path, token, body string
		want                            int
	}{
		{"access on an unknown app", "PATCH", "/api/apps/missing/access", adminTok, `{"access":"public"}`, http.StatusNotFound},
		{"access by a caller who cannot see the app", "PATCH", "/api/apps/fenced/access", strangerTok, `{"access":"public"}`, http.StatusNotFound},
		{"access on an app being deleted", "PATCH", "/api/apps/gone/access", adminTok, `{"access":"public"}`, http.StatusConflict},
		{"transfer by a manager who is not the owner", "POST", "/api/apps/fenced/owner", mgrTok, `{"username":"mgr"}`, http.StatusForbidden},
		{"transfer of an unknown app", "POST", "/api/apps/missing/owner", adminTok, `{"username":"mgr"}`, http.StatusNotFound},
		{"icon on an unknown app", "PUT", "/api/apps/missing/icon", adminTok, "not an image", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &readCounter{r: bytes.NewReader([]byte(tc.body))}
			req := httptest.NewRequest(tc.method, tc.path, body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s %s = %d, want %d; body=%s", tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
			}
			if body.read != 0 {
				t.Errorf("server read %d of %d body bytes before refusing, want 0", body.read, len(tc.body))
			}
		})
	}

	// Positive control: the same counter sees the body of a request the
	// handler accepts.
	body := &readCounter{r: bytes.NewReader([]byte(`{"access":"public"}`))}
	req := httptest.NewRequest("PATCH", "/api/apps/fenced/access", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || body.read == 0 {
		t.Fatalf("authorized access PATCH = %d after reading %d bytes, want 200 having read the body; body=%s", rec.Code, body.read, rec.Body.String())
	}
}
