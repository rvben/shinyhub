package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
)

func TestDesktopCallbackRejectsUnboundRequests(t *testing.T) {
	const authority = "127.0.0.1:49152"
	state, code := strings.Repeat("a", 64), strings.Repeat("b", 64)
	replies := make(chan loopbackReply, 1)
	handler := loopbackCallback(authority, state, "https://hub.example", replies)
	for _, tc := range []struct{ method, host, path, query string }{
		{"GET", "untrusted.example", "/callback", "state=" + state + "&code=" + code},
		{"POST", authority, "/callback", "state=" + state + "&code=" + code},
		{"GET", authority, "/other", "state=" + state + "&code=" + code},
		{"GET", authority, "/callback", "state=invalid&code=" + code},
		{"GET", authority, "/callback", "state=invalid&error=access_denied"},
		{"GET", authority, "/callback", "state=" + state + "&state=other&code=" + code},
		{"GET", authority, "/callback", "state=" + state + "&code=" + code + "&error=access_denied"},
		{"GET", authority, "/callback", "state=" + state + "&code=" + strings.Repeat("g", 64)},
	} {
		req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path+"?"+tc.query, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code < 400 || len(replies) != 0 {
			t.Fatalf("unbound %s %s callback was accepted", tc.method, tc.path)
		}
	}
	for _, query := range []string{"state=" + state + "&error=access_denied", "state=" + state + "&code=" + code} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "http://"+authority+"/callback?"+query, nil))
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "https://hub.example/tokens" || len(replies) != 1 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("valid callback status=%d headers=%v", w.Code, w.Header())
		}
		r := <-replies
		if r.denied != strings.Contains(query, "access_denied") || (!r.denied && r.code != code) {
			t.Fatalf("incorrect callback result: %+v", r)
		}
	}
}

func TestConnectDesktopAuthorization(t *testing.T) {
	for _, outcome := range []string{"approve", "login-alias", "decline", "browser-unavailable", "ssh", "no-browser"} {
		t.Run(outcome, func(t *testing.T) {
			isolatedCredentials(t)
			origIn, origErr, origLaunch := isStdinTTY, isStderrTTY, launchBrowser
			t.Cleanup(func() { isStdinTTY, isStderrTTY, launchBrowser = origIn, origErr, origLaunch })
			isStdinTTY = func() bool { return true }
			isStderrTTY = func() bool { return true }
			for _, key := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
				t.Setenv(key, "")
			}
			t.Setenv("DISPLAY", ":0")
			if outcome == "ssh" {
				t.Setenv("SSH_TTY", "/dev/pts/1")
			}
			type registration struct {
				TokenHash    string `json:"token_hash"`
				CallbackPort int    `json:"callback_port"`
			}
			regs := make(chan registration, 2)
			var active, deviceHash atomic.Value
			var callbackCount, deviceCount, exchanges atomic.Int32
			code := strings.Repeat("f", 64)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tokens":
					if r.URL.RawQuery != "" {
						t.Error("callback parameters reached the instance")
					}
				case "/api/server-info":
					fmt.Fprint(w, `{"version":"1.7.0","capabilities":{"cli_connect":true,"cli_connect_loopback":true,"cli_connect_device_code":true}}`)
				case "/api/auth/cli-connect/register":
					var v registration
					if json.NewDecoder(r.Body).Decode(&v) != nil || len(v.TokenHash) != 64 {
						http.Error(w, "invalid registration", 400)
						return
					}
					if v.CallbackPort == 0 {
						deviceCount.Add(1)
						deviceHash.Store(v.TokenHash)
					} else {
						callbackCount.Add(1)
						regs <- v
					}
					w.WriteHeader(201)
					if v.CallbackPort == 0 {
						fmt.Fprint(w, `{"user_code":"ABCD-1234"}`)
					}
				case "/api/auth/cli-connect/status":
					if deviceHash.Load() != r.URL.Query().Get("token_hash") {
						t.Error("polled for a different key")
					}
					fmt.Fprint(w, `{"status":"approved"}`)
				case "/api/auth/cli-connect/complete":
					exchanges.Add(1)
					var v struct{ Token, Code string }
					if json.NewDecoder(r.Body).Decode(&v) != nil || v.Code != code || !strings.HasPrefix(v.Token, "shk_") {
						t.Error("exchange missing callback proof")
						http.Error(w, "invalid", 400)
						return
					}
					active.Store(auth.HashAPIKey(v.Token))
					w.WriteHeader(201)
				case "/api/auth/me":
					h := auth.HashAPIKey(strings.TrimPrefix(r.Header.Get("Authorization"), "Token "))
					if active.Load() != h && deviceHash.Load() != h {
						t.Error("saved a key outside its approved flow")
						http.Error(w, "not accepted", 401)
						return
					}
					fmt.Fprint(w, `{"user":{"username":"developer","role":"developer"},"can_create_apps":true}`)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			var desktopHash atomic.Value
			launchBrowser = func(target string) error {
				reg := <-regs
				desktopHash.Store(reg.TokenHash)
				u, err := url.Parse(target)
				if err != nil || u.Path != "/tokens" || u.Query().Get("desktop_connect") != reg.TokenHash || len(u.Query()) != 1 || reg.CallbackPort < 1024 {
					return fmt.Errorf("incorrect approval target %s", target)
				}
				if outcome == "browser-unavailable" {
					return errors.New("browser unavailable")
				}
				query := "state=" + reg.TokenHash + "&code=" + code
				if outcome == "decline" {
					query = "state=" + reg.TokenHash + "&error=access_denied"
				}
				resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/callback?%s", reg.CallbackPort, query))
				if err != nil {
					return err
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					return fmt.Errorf("callback status %d", resp.StatusCode)
				}
				return nil
			}
			cmd, out, progress := connectTestCommand()
			var err error
			if outcome == "login-alias" {
				stdout, stderr, loginErr := execCLISplit(t, "login", "--browser", "--host", server.URL, "--output", "json")
				out.WriteString(stdout)
				progress.WriteString(stderr)
				err = loginErr
			} else {
				err = runConnect(cmd, []string{server.URL}, &connectFlags{noBrowser: outcome == "no-browser", timeout: 2 * time.Second})
			}
			if outcome == "decline" {
				if err == nil || !strings.Contains(err.Error(), "declined") || exchanges.Load() != 0 || deviceCount.Load() != 0 {
					t.Fatalf("denial changed flow: %v", err)
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), `"status":"connected"`) {
				t.Fatalf("connect: %v output=%s progress=%s", err, out, progress)
			}
			if outcome == "approve" || outcome == "login-alias" {
				if exchanges.Load() != 1 || callbackCount.Load() != 1 || deviceCount.Load() != 0 || active.Load() != desktopHash.Load() {
					t.Fatal("desktop proof or credential did not match registration")
				}
			} else if exchanges.Load() != 0 || deviceCount.Load() != 1 ||
				(outcome == "browser-unavailable" && (callbackCount.Load() != 1 || desktopHash.Load() == deviceHash.Load())) ||
				(outcome != "browser-unavailable" && callbackCount.Load() != 0) {
				t.Fatal("device fallback reused or exchanged a desktop registration")
			}
		})
	}
}

func TestDesktopExchangeDoesNotForwardCredentialAtRedirect(t *testing.T) {
	var received atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Store(true); w.WriteHeader(201) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) }))
	defer srv.Close()
	err := postCLIConnect(context.Background(), srv.URL, "complete", map[string]any{"token": "test-secret", "code": "example"})
	if err == nil || received.Load() || strings.Contains(err.Error(), "test-secret") {
		t.Fatalf("redirect handling: %v received=%v", err, received.Load())
	}
}

func TestDesktopCallbackStopsWithContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201); _, _ = io.WriteString(w, "{}") }))
	defer srv.Close()
	cmd, _, _ := connectTestCommand()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd.SetContext(ctx)
	orig := launchBrowser
	t.Cleanup(func() { launchBrowser = orig })
	launchBrowser = func(target string) error { cancel(); return nil }
	if _, err := desktopAuthorizeCLI(cmd, srv.URL, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled browser flow: %v", err)
	}
}

func TestLoginBrowserRejectsDirectCredential(t *testing.T) {
	isolatedCredentials(t)
	for _, flag := range []string{"--username", "--password", "--token"} {
		_, _, err := execCLISplit(t, "login", "--browser", flag, "provided")
		if err == nil || !strings.Contains(err.Error(), "--browser cannot be combined") {
			t.Fatalf("login --browser %s: %v", flag, err)
		}
	}
}

func TestLoginBrowserReusesNamedSavedHost(t *testing.T) {
	isolatedCredentials(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/server-info":
			_, _ = io.WriteString(w, `{"version":"1.7.0"}`)
		case "/api/auth/me":
			if r.Header.Get("Authorization") != "Token shk_saved" {
				t.Error("wrong credential presented")
			}
			_, _ = io.WriteString(w, `{"user":{"username":"developer","role":"developer"},"can_create_apps":true}`)
		default:
			t.Errorf("saved login unexpectedly used %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := &credentialStore{CurrentHost: "https://other.example", Hosts: map[string]hostCredential{
		srv.URL:                 {Name: "dev", Token: "shk_saved", User: "developer"},
		"https://other.example": {Name: "other", Token: "shk_other"},
	}}
	if err := saveStore(st); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := execCLISplit(t, "login", "--browser", "--host", "dev", "--use", "--output", "json")
	if err != nil || !strings.Contains(out, `"status":"current"`) {
		t.Fatalf("saved login: %v output=%s stderr=%s", err, out, stderr)
	}
	st, err = loadStore()
	if err != nil || st.CurrentHost != srv.URL || st.Hosts[srv.URL].Token != "shk_saved" || st.Hosts["https://other.example"].Token != "shk_other" {
		t.Fatal("saved host selection or credentials changed unexpectedly")
	}
}
