package proxy_test

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/proxy"
)

// tickingApp streams a line every few milliseconds until its client goes away,
// and says on the returned channel when that happens.
func tickingApp(t *testing.T) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	left := make(chan struct{}, 8)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			if _, err := io.WriteString(w, "data: tick\n\n"); err != nil {
				break
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				left <- struct{}{}
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		left <- struct{}{}
	}))
	t.Cleanup(app.Close)
	return app, left
}

// readLines reads n lines, so that the last ones were sent after the call.
func readLines(body *bufio.Reader, n int) error {
	for range n {
		if _, err := body.ReadString('\n'); err != nil {
			return err
		}
	}
	return nil
}

// drained reports whether body ends.
func drained(body io.Reader) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, body)
	}()
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// A response the app keeps open ends when its reader loses access, as a
// WebSocket does. That the request asked for an upgrade the app did not make
// changes nothing.
func TestReauthChain_WithdrawnAccessEndsAStreamedResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(*reauthChain) error
	}{
		{"sessions revoked", func(c *reauthChain) error { return c.store.BumpTokenEpoch(c.ana.ID) }},
		{"access removed", func(c *reauthChain) error { return c.store.RevokeAppAccess("rep", c.ana.ID) }},
		{"user deleted", func(c *reauthChain) error { return c.store.DeleteUser(c.ana.ID) }},
	} {
		for _, upgrade := range []bool{false, true} {
			name := tc.name
			if upgrade {
				name += ", upgrade requested"
			}
			t.Run(name, func(t *testing.T) {
				c := newReauthChain(t, "private")
				app, left := tickingApp(t)
				if err := c.proxy.Register("rep", app.URL); err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, c.front.URL+"/app/rep/events", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: c.sessionCookie(t)})
				if upgrade {
					req.Header.Set("Connection", "Upgrade")
					req.Header.Set("Upgrade", "websocket")
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body := bufio.NewReader(resp.Body)
				if err := readLines(body, 4); err != nil {
					t.Fatalf("not streaming: %d %v", resp.StatusCode, err)
				}

				if closed := c.sweep(); closed != 0 {
					t.Fatalf("sweep closed %d responses before anything changed, want 0", closed)
				}
				if err := readLines(body, 50); err != nil {
					t.Fatalf("the stream ended without a reason: %v", err)
				}

				if err := tc.lose(c); err != nil {
					t.Fatal(err)
				}
				if closed := c.sweep(); closed != 1 {
					t.Errorf("sweep closed %d responses, want 1", closed)
				}
				if !drained(body) {
					t.Fatal("the response still streams 5s after the sweep")
				}
				select {
				case <-left:
				case <-time.After(5 * time.Second):
					t.Error("the app was not told that its reader is gone")
				}
				if closed := c.sweep(); closed != 0 {
					t.Errorf("the next sweep closed %d responses, want 0", closed)
				}
			})
		}
	}
}

// Calls ShinyHub makes for an API client, or to probe an app, are not browser
// sessions, and the recheck leaves them to their own timeout.
func TestRecheckSessions_LeavesPlatformCallsAlone(t *testing.T) {
	for _, kind := range []string{"api credential", "probe", "browser"} {
		t.Run(kind, func(t *testing.T) {
			app, _ := tickingApp(t)
			p := proxy.New()
			if err := p.Register("rep", app.URL); err != nil {
				t.Fatal(err)
			}
			account := &auth.ContextUser{ID: 7, PrincipalType: "service_account", Role: "viewer"}
			var handler http.Handler
			switch kind {
			case "api credential":
				handler = auth.BearerMiddleware("secret", func(string) (*auth.ContextUser, *auth.CredentialInfo, error) {
					return account, &auth.CredentialInfo{ID: 3, Type: "service"}, nil
				}, nil, nil)(p)
			case "probe":
				handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p.ServeHTTP(w, r.WithContext(proxy.WithPlatformProbe(r.Context())))
				})
			case "browser":
				handler = p
			}
			front := httptest.NewServer(handler)
			defer front.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL+"/app/rep/mcp", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Token shk_"+strings.Repeat("a", 64))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body := bufio.NewReader(resp.Body)
			if err := readLines(body, 4); err != nil {
				t.Fatal(err)
			}
			want := 0
			if kind == "browser" {
				want = 1
			}
			closed := p.RecheckSessions(func(proxy.ConnPrincipal) (bool, string, error) { return true, "user deleted", nil })
			if closed != want {
				t.Errorf("the recheck closed %d responses, want %d", closed, want)
			}
			if kind != "browser" {
				if err := readLines(body, 50); err != nil {
					t.Errorf("the response was cut: %v", err)
				}
			}
		})
	}
}
