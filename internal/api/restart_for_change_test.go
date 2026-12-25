package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

func TestRestartForChange_DecidesOnTheAppUnderTheDeployLock(t *testing.T) {
	setStatus := func(t *testing.T, srv *Server, status string) {
		t.Helper()
		if err := srv.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "demo", Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) (*Server, *db.App, *http.Request, *atomic.Bool) {
		cfg := &config.Config{}
		cfg.Runtime.Mode = "native"
		srv, _ := newScaleTestServer(t, "demo", 1, cfg)
		setStatus(t, srv, "stopped")
		launched := new(atomic.Bool)
		srv.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
			launched.Store(true)
			return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 1234, Port: 9999}}}, nil
		})
		app, err := srv.store.GetAppBySlug("demo")
		if err != nil {
			t.Fatal(err)
		}
		return srv, app, httptest.NewRequest(http.MethodPut, "/api/apps/demo/data/x?restart=true", nil), launched
	}

	t.Run("an app still starting when the change is stored is restarted", func(t *testing.T) {
		srv, app, req, _ := setup(t)
		// A start holds the lock until it has recorded the app as running.
		release := srv.acquireDeployLock("demo")
		type result struct {
			restarted bool
			err       error
		}
		done := make(chan result, 1)
		go func() {
			restarted, err := srv.maybeRestartForChange(req, app, "demo")
			done <- result{restarted, err}
		}()
		time.Sleep(50 * time.Millisecond) // time for a decision made too early
		setStatus(t, srv, "running")
		release()
		if got := <-done; got.err != nil || !got.restarted {
			t.Fatalf("restarted %t, %v; want a restart", got.restarted, got.err)
		}
	})

	t.Run("another app that took the slug is left alone", func(t *testing.T) {
		srv, app, req, launched := setup(t)
		setStatus(t, srv, "running")
		authorized := *app
		authorized.ID++
		if restarted, err := srv.maybeRestartForChange(req, &authorized, "demo"); restarted || !errors.Is(err, db.ErrNotFound) {
			t.Errorf("restarted %t, %v; want not found", restarted, err)
		}
		if launched.Load() {
			t.Error("the replacement app was restarted")
		}
	})

	for name, removed := range map[string]bool{
		"applying the environment for a manager who waited":                  false,
		"applying the environment for a manager who was removed in the wait": true,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, _, launched := setup(t)
			setStatus(t, srv, "running")
			member := ctxUser(t, srv.store, "member", "developer")
			if err := srv.store.GrantAppAccessWithRole("demo", member.ID, "manager"); err != nil {
				t.Fatal(err)
			}

			release := srv.acquireDeployLock("demo")
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec := httptest.NewRecorder()
				req := withURLParam(httptest.NewRequest(http.MethodPost, "/api/apps/demo/env/apply", nil), "slug", "demo")
				srv.handleApplyAppEnv(rec, req.WithContext(auth.WithUser(req.Context(), member)))
				done <- rec
			}()
			waitForGoroutineIn(t, done, "(*Server).handleApplyAppEnv", "(*Server).acquireDeployLock")
			want := http.StatusOK
			if removed {
				if err := srv.store.RevokeAppAccess("demo", member.ID); err != nil {
					t.Error(err)
				}
				want = http.StatusNotFound
			}
			release()
			if rec := <-done; rec.Code != want || launched.Load() == removed {
				t.Errorf("answered %d %s, restarted %t; want %d, restarted %t", rec.Code, rec.Body, launched.Load(), want, !removed)
			}
		})
	}
}
