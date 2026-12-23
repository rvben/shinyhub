package main

import (
	"errors"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
)

// fakeRoutes answers routing lookups from a fixed table and counts calls.
type fakeRoutes struct {
	apps  map[string]db.AppRouting
	err   error
	calls int
}

func (f *fakeRoutes) GetAppRoutingBySlug(slug string) (*db.AppRouting, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	a, ok := f.apps[slug]
	if !ok {
		return nil, db.ErrNotFound
	}
	return &a, nil
}

func TestAppRoutingLookupsAnswerFromTheRoutingRow(t *testing.T) {
	routes := &fakeRoutes{apps: map[string]db.AppRouting{
		"sales": {Name: "Sales dashboard", Access: "shared", Status: "crashed", LastError: "exit status 1"},
	}}
	l := appRoutingLookups(routes, func(string) bool { return false })

	if got := l.access("sales"); got != "shared" {
		t.Errorf("access = %q, want shared", got)
	}
	if got := l.name("sales"); got != "Sales dashboard" {
		t.Errorf("name = %q, want Sales dashboard", got)
	}
	if status, reason := l.status("sales"); status != "crashed" || reason != "exit status 1" {
		t.Errorf("status = (%q, %q), want (crashed, exit status 1)", status, reason)
	}
	if routes.calls != 3 {
		t.Errorf("routing lookups = %d, want one per answer", routes.calls)
	}
}

// A pending deployment row next to a stopped app shows the deploying page only
// while that deployment is really in flight; otherwise the stale row would hide
// the stopped page forever.
func TestAppRoutingStatusAsksWhetherTheDeployIsInFlight(t *testing.T) {
	routes := &fakeRoutes{apps: map[string]db.AppRouting{
		"sales": {Name: "Sales", Access: "private", Status: "stopped", LastDeploymentStatus: db.DeploymentPending},
	}}
	inFlight := map[string]bool{}
	l := appRoutingLookups(routes, func(slug string) bool { return inFlight[slug] })

	if status, _ := l.status("sales"); status != "stopped" {
		t.Fatalf("stale pending row: status = %q, want stopped", status)
	}
	inFlight["sales"] = true
	if status, _ := l.status("sales"); status != "deploying" {
		t.Fatalf("deploy in flight: status = %q, want deploying", status)
	}
}

// An app that cannot be read answers empty, which the proxy treats as unknown
// rather than as a real name, access mode or status.
func TestAppRoutingLookupsAnswerEmptyWhenTheAppCannotBeRead(t *testing.T) {
	for name, routes := range map[string]*fakeRoutes{
		"missing":        {apps: map[string]db.AppRouting{}},
		"database error": {err: errors.New("database is locked")},
	} {
		t.Run(name, func(t *testing.T) {
			l := appRoutingLookups(routes, func(string) bool { return true })
			if got := l.access("sales"); got != "" {
				t.Errorf("access = %q, want empty", got)
			}
			if got := l.name("sales"); got != "" {
				t.Errorf("name = %q, want empty", got)
			}
			if status, reason := l.status("sales"); status != "" || reason != "" {
				t.Errorf("status = (%q, %q), want empty", status, reason)
			}
		})
	}
}

// The proxy reads each answer through the routing lookups, never the full app
// lookup whose cost grows with deployment history. Their effect sits behind
// unexported proxy state, so pin each installation by source search.
func TestProxyAdmissionInstallsTheRoutingLookups(t *testing.T) {
	for _, needle := range []string{
		"appRoutingLookups(store, srv.DeployInFlight)",
		"prx.SetAppAccessLookup(routing.access)",
		"prx.SetAppStatusLookup(routing.status)",
		"prx.SetAppNameLookup(routing.name)",
		"prx.SetDataRefreshLookup(dataRefreshLookup(store))",
	} {
		if n := sourceCount(t, "proxy_admission.go", needle); n != 1 {
			t.Errorf("proxy_admission.go contains %q %d times, want exactly once", needle, n)
		}
	}
}

// A failed app is refused even while a replica still runs, so a database error
// may not turn it back into an unknown app that serves. The same error leaves
// every other app unknown, which keeps it serving.
func TestAppRoutingStatusKeepsAFailedAppFailedWhileItCannotBeRead(t *testing.T) {
	failed := db.AppRouting{Name: "Sales", Status: "failed", LastError: "producer failed"}
	running := db.AppRouting{Name: "Sales", Status: "running"}
	routes := &fakeRoutes{apps: map[string]db.AppRouting{"sales": failed, "ops": running}}
	l := appRoutingLookups(routes, func(string) bool { return false })
	read := func(slug string, err error) string {
		t.Helper()
		routes.err = err
		status, _ := l.status(slug)
		return status
	}
	locked := errors.New("database is locked")

	if got := read("sales", nil); got != "failed" {
		t.Fatalf("status = %q, want failed", got)
	}
	if got := read("ops", nil); got != "running" {
		t.Fatalf("status = %q, want running", got)
	}
	for range 2 {
		if got := read("sales", locked); got != "failed" {
			t.Errorf("failed app while the database is locked: status = %q, want failed", got)
		}
	}
	if got := read("ops", locked); got != "" {
		t.Errorf("running app while the database is locked: status = %q, want unknown", got)
	}
	routes.apps["sales"] = running
	if got := read("sales", nil); got != "running" {
		t.Errorf("repaired app: status = %q, want running", got)
	}
	if got := read("sales", locked); got != "" {
		t.Errorf("repaired app while the database is locked: status = %q, want unknown", got)
	}
	routes.apps["sales"] = failed
	read("sales", nil)
	read("sales", db.ErrNotFound)
	if got := read("sales", locked); got != "" {
		t.Errorf("deleted app while the database is locked: status = %q, want unknown", got)
	}
}

// interleavedRoutes runs a callback between reading a row and returning it.
type interleavedRoutes struct {
	fakeRoutes
	afterRead func()
}

func (r *interleavedRoutes) GetAppRoutingBySlug(slug string) (*db.AppRouting, error) {
	app, err := r.fakeRoutes.GetAppRoutingBySlug(slug)
	if f := r.afterRead; f != nil {
		r.afterRead = nil
		f()
	}
	return app, err
}

// Requests read the status concurrently. One that read "running" just before the
// app failed may finish last, and must not undo what a later read found.
func TestAppRoutingStatusEarlierReadDoesNotForgetAFailure(t *testing.T) {
	for _, before := range []string{"running", "failed"} {
		t.Run("previously "+before, func(t *testing.T) {
			routes := &interleavedRoutes{fakeRoutes: fakeRoutes{apps: map[string]db.AppRouting{"sales": {Status: before}}}}
			l := appRoutingLookups(routes, func(string) bool { return false })
			l.status("sales")
			routes.apps["sales"] = db.AppRouting{Status: "running"}
			routes.afterRead = func() {
				routes.apps["sales"] = db.AppRouting{Status: "failed"}
				if status, _ := l.status("sales"); status != "failed" {
					t.Fatalf("status = %q, want failed", status)
				}
			}
			if status, _ := l.status("sales"); status != "running" {
				t.Fatalf("earlier read: status = %q, want running", status)
			}
			routes.err = errors.New("database is locked")
			if status, _ := l.status("sales"); status != "failed" {
				t.Errorf("status while the database is locked = %q, want failed", status)
			}
		})
	}
}
