package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
)

func TestDesktopCLIDenialCancelsPendingRequest(t *testing.T) {
	srv, store := newTestServer(t)
	userID, session := mkUser(t, store, "desktop-user", "developer")
	hash := auth.HashAPIKey("shk_" + strings.Repeat("a", 64))
	registered := do(t, srv, http.MethodPost, "/api/auth/cli-connect/register", "",
		[]byte(fmt.Sprintf(`{"name":"cli-workstation","token_hash":%q,"callback_port":49152}`, hash)))
	if registered.Code != http.StatusCreated {
		t.Fatalf("register: %d", registered.Code)
	}
	choose := func(deny bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/cli-connect/desktop-approve",
			strings.NewReader(fmt.Sprintf(`{"token_hash":%q,"deny":%t}`, hash, deny)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Referer", "https://example.test/tokens")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session})
		setCSRF(req)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}
	denied := choose(true)
	var response struct {
		CallbackURL string `json:"callback_url"`
	}
	if denied.Code != http.StatusOK || json.Unmarshal(denied.Body.Bytes(), &response) != nil {
		t.Fatalf("deny: %d", denied.Code)
	}
	callback, err := url.Parse(response.CallbackURL)
	if err != nil || callback.Scheme != "http" || callback.Host != "127.0.0.1:49152" || callback.Path != "/callback" ||
		callback.Query().Get("state") != hash || callback.Query().Get("error") != "access_denied" || callback.Query().Has("code") {
		t.Fatal("denial did not return the registered loopback destination and state")
	}
	if approved := choose(false); approved.Code != http.StatusBadRequest {
		t.Fatalf("approval after cancel: got %d, want 400", approved.Code)
	}
	keys, err := store.ListAPIKeys(userID)
	if err != nil || len(keys) != 0 {
		t.Fatalf("keys after denial: count=%d, error=%v", len(keys), err)
	}
}
