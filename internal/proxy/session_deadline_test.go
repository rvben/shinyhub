package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
)

// A response the app keeps open ends at the visitor's hard login deadline, or
// at the end of a support session, whichever kind of pool serves it.
func TestStreamedResponseEndsAtTheSessionDeadline(t *testing.T) {
	const left = 1500 * time.Millisecond
	for _, mode := range []config.WorkerIsolationMode{config.IsolationMultiplex, config.IsolationGrouped, config.IsolationPerSession} {
		for _, support := range []bool{false, true} {
			name := string(mode) + "/login"
			if support {
				name = string(mode) + "/support"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ended := make(chan struct{})
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: x\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
						close(ended)
					case <-time.After(20 * time.Second):
					}
				}))
				defer backend.Close()
				const appID = 7
				p := New()
				p.SetBrowserSessions(time.Hour, "https://hub.example.com")
				if mode == config.IsolationMultiplex {
					p.SetPoolSize("demo", 1)
					p.SetPoolAppID("demo", appID)
					if err := p.RegisterReplica("demo", 0, backend.URL, nil, 1, appID); err != nil {
						t.Fatal(err)
					}
				} else {
					p.SetPoolMode("demo", mode, 4, 2)
					p.SetPoolAppID("demo", appID)
					if err := p.RegisterElasticWorker("demo", 0, backend.URL, nil, 1, appID); err != nil {
						t.Fatal(err)
					}
				}
				user := &auth.ContextUser{ID: 9, Role: "viewer"}
				if support {
					user.SupportSession = &auth.SupportSessionContext{ID: "s", ActorID: 1, ActorUsername: "admin", AppID: appID, AppSlug: "demo", ExpiresAt: time.Now().Add(left)}
				}
				ctx := auth.WithUser(context.Background(), user)
				ctx = auth.WithTokenInfo(ctx, &auth.TokenInfo{AuthTime: time.Now().Add(left - time.Hour), ExpiresAt: time.Now().Add(time.Minute)})
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p.ServeHTTP(w, r.WithContext(mergedContext{r.Context(), ctx}))
				}))
				defer front.Close()

				resp, err := http.Get(front.URL + "/app/demo/events")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if resp.Header.Get("Content-Type") != "text/event-stream" {
					t.Fatalf("not served by the app: %d", resp.StatusCode)
				}
				select {
				case <-ended:
				case <-time.After(left + 5*time.Second):
					t.Fatal("the app still streams to this visitor after the deadline")
				}
			})
		}
	}
}

// The app may not have answered yet when the login runs out. It is running, so
// nothing wakes it and the visitor is not told to wait for it.
func TestUnansweredRequestIsRefusedAtTheLoginDeadline(t *testing.T) {
	const left, appID = 1500 * time.Millisecond, 7
	app := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // so that the server notices the client leave
		<-r.Context().Done()
	}))
	defer app.Close()
	p := New()
	p.SetBrowserSessions(time.Hour, "https://hub.example.com")
	p.SetPoolSize("demo", 1)
	p.SetPoolAppID("demo", appID)
	if err := p.RegisterReplica("demo", 0, app.URL, nil, 1, appID); err != nil {
		t.Fatal(err)
	}
	woken := make(chan struct{}, 1)
	p.SetWakeTrigger(func(context.Context, string) { woken <- struct{}{} })
	ctx := auth.WithUser(context.Background(), &auth.ContextUser{ID: 9, Role: "viewer"})
	ctx = auth.WithTokenInfo(ctx, &auth.TokenInfo{AuthTime: time.Now().Add(left - time.Hour), ExpiresAt: time.Now().Add(time.Minute)})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.ServeHTTP(w, r.WithContext(mergedContext{r.Context(), ctx}))
	}))
	defer front.Close()

	resp, err := http.Get(front.URL + "/app/demo/poll")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want a refusal", resp.StatusCode)
	}
	select {
	case <-woken:
		t.Error("the running app was asked to wake")
	case <-time.After(200 * time.Millisecond):
	}
}

// mergedContext takes its lifetime from the request and its values from the
// identity the access middleware would have attached.
type mergedContext struct {
	context.Context
	identity context.Context
}

func (c mergedContext) Value(key any) any {
	if v := c.identity.Value(key); v != nil {
		return v
	}
	return c.Context.Value(key)
}
