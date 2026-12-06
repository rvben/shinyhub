package api_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
)

func TestDesktopCLIConsentAndRedemption(t *testing.T) {
	srv, store := newTestServer(t)
	uid, session := mkUser(t, store, "desktop-dev", "developer")
	raw := "shk_" + strings.Repeat("c", 64)
	hash := auth.HashAPIKey(raw)
	post := func(op, user, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		res := do(t, srv, "POST", "/api/auth/cli-connect/"+op, user, []byte(body))
		if res.Code != want {
			t.Fatalf("%s returned %d (want %d): %s", op, res.Code, want, res.Body.String())
		}
		return res
	}
	registration := func(port int) string {
		return fmt.Sprintf(`{"name":"workstation","token_hash":%q,"callback_port":%d}`, hash, port)
	}
	post("register", "", registration(-1), 400)
	post("register", "", registration(65536), 400)
	reg := post("register", "", registration(40123), 201)
	if strings.Contains(reg.Body.String(), "user_code") {
		t.Fatal("desktop registration issued a typed pairing code")
	}
	args := fmt.Sprintf(`{"token_hash":%q}`, hash)
	post("desktop-approve", "", args, 401)
	denied := post("desktop-approve", session, fmt.Sprintf(`{"token_hash":%q,"deny":true}`, hash), 200)
	if !strings.Contains(denied.Body.String(), "error=access_denied") || strings.Contains(denied.Body.String(), "code=") {
		t.Fatal("denial did not return an error-only callback")
	}
	post("desktop-approve", session, args, 400)
	post("register", "", registration(40123), 201)
	consent := post("desktop-approve", session, args, 200)
	var data struct {
		CallbackURL string `json:"callback_url"`
	}
	if err := json.Unmarshal(consent.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	callback, err := url.Parse(data.CallbackURL)
	if err != nil {
		t.Fatal(err)
	}
	code := callback.Query().Get("code")
	if callback.Scheme != "http" || callback.Host != "127.0.0.1:40123" || callback.Path != "/callback" || callback.Query().Get("state") != hash || len(code) != 64 {
		t.Fatal("unexpected browser callback")
	}
	if consent.Header().Get("Cache-Control") != "no-store" || consent.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("callback response permits caching or referrer leakage")
	}
	post("desktop-approve", session, args, 400)
	complete := func(token, nonce string, status int) *httptest.ResponseRecorder {
		t.Helper()
		return post("complete", "", fmt.Sprintf(`{"token":%q,"code":%q}`, token, nonce), status)
	}
	complete(raw, strings.Repeat("1", 64), 400)
	complete("shk_"+strings.Repeat("2", 64), code, 400)
	if yes, err := store.APIKeyHashExists(hash); err != nil || yes {
		t.Fatalf("key exists before completion: %v, %v", yes, err)
	}
	completed := complete(raw, code, 201)
	if strings.Contains(completed.Body.String(), raw) || strings.Contains(completed.Body.String(), code) {
		t.Fatal("credential or code in completion response")
	}
	user, key, err := store.AuthenticateAPIKey(hash)
	if err != nil || user == nil || user.ID != uid || key.Name != "workstation" || key.ExpiresAt == nil || time.Until(*key.ExpiresAt) < 89*24*time.Hour {
		t.Fatalf("incorrect personal key: %v", err)
	}
	complete(raw, code, 400)
}
