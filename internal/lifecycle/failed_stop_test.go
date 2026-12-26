package lifecycle

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

// One replica refuses the stop. The test controls when the other exits.
// Both exit monitors finish when the test ends, even if the stop never runs.
type partialStopRuntime struct {
	scriptedStopRuntime
	survivor, sibling context.Context
	stopSibling       context.CancelFunc
}

func (rt *partialStopRuntime) Signal(h process.RunHandle, _ syscall.Signal) error {
	if h.PID == 99 {
		return syscall.EPERM
	}
	rt.stopSibling()
	return nil
}

func (rt *partialStopRuntime) Wait(_ context.Context, h process.RunHandle) error {
	if h.PID == 99 {
		<-rt.survivor.Done()
	} else {
		<-rt.sibling.Done()
	}
	return nil
}

type failedHibernateClaim struct {
	appStore
	after func()
}

func (s failedHibernateClaim) HibernateApp(string) (bool, error) {
	s.after()
	return false, errors.New("failed to record hibernation")
}

func TestClusteredHibernationRejectedClaim(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      string
		duringWrite func(*db.App)
		wantRoute   bool
	}{
		{name: "degraded app", status: "degraded", wantRoute: true},
		{name: "failed database write", status: "running", duringWrite: func(*db.App) {}, wantRoute: true},
		{name: "operator stopped the app", status: "running", duringWrite: func(a *db.App) { a.Status = "stopped" }},
		{name: "slug reused", status: "running", duringWrite: func(a *db.App) { a.ID++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, prx, st := idleClusteredSetup(t)
			st.apps["app"].Status = tc.status
			st.fleetIdleSinceSec = db.NoFleetActivity
			const target = "http://worker.example"
			mgr.entries[0].EndpointURL = target
			routes := proxy.New()
			routes.SetPoolAppID("app", 42)
			routes.SetPoolSize("app", 1)
			if err := routes.RegisterReplica("app", 0, target, nil, 0, 42); err != nil {
				t.Fatal(err)
			}
			w := newTestWatcher(Config{Clustered: true, HibernateTimeout: time.Nanosecond}, mgr, prx, st, nil)
			w.prx = routes
			if tc.duringWrite != nil {
				w.store = failedHibernateClaim{st, func() {
					fresh := *st.apps["app"]
					tc.duringWrite(&fresh)
					st.apps["app"] = &fresh
				}}
			}
			w.handleIdle("app", 1)
			want := ""
			if tc.wantRoute {
				want = target
			}
			if got := routes.ReplicaTargetURL("app", 0); got != want || len(mgr.stopped) != 0 {
				t.Errorf("route = %q, stops = %v, want route %q and no stops", got, mgr.stopped, want)
			}
		})
	}
}

type oneIsolationRead struct {
	appStore
	read bool
}

func (s *oneIsolationRead) ServingWorkerIsolation(*db.App, string) (string, error) {
	if s.read {
		return "", errors.New("policy read unavailable during teardown")
	}
	s.read = true
	return "multiplex", nil
}

func TestSleepNowRequiresExitConfirmation(t *testing.T) {
	store := dbtest.New(t)
	app := mustCreateActiveBundleDirTestApp(t, store, "late")
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	pid := 100
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 0, Status: "running", DesiredState: "running", PID: &pid,
	}); err != nil {
		t.Fatal(err)
	}
	mgr := process.NewManager(t.TempDir(), &partialStopRuntime{sibling: t.Context(), stopSibling: func() {}})
	mgr.SetStopGrace(5 * time.Millisecond)
	mgr.Adopt(app.Slug, process.ProcessInfo{Slug: app.Slug, AppID: app.ID, Index: 0, PID: pid, Status: process.StatusRunning}, process.RunHandle{PID: pid})
	w := NewStandalone(Config{}, mgr, proxy.New(), store, nil)
	if err := w.SleepNow(app.Slug); !errors.Is(err, ErrSleepTeardownFailed) {
		t.Errorf("SleepNow returned %v while the worker was still stopping", err)
	}
	if got, err := store.GetAppBySlug(app.Slug); err != nil {
		t.Fatal(err)
	} else if got.Status != "running" {
		t.Errorf("app status before exit = %q, want running", got.Status)
	}
	if row := replicaAt(t, store, app.ID, 0); row.PID == nil || *row.PID != pid || row.DesiredState != "running" {
		t.Errorf("lost identity or intent before exit: %+v", row)
	}
}

type sleepPool struct {
	app          *db.App
	store        *db.Store
	mgr          *process.Manager
	prx          *proxy.Proxy
	deploymentID int64
	url          string
	stopSibling  context.CancelFunc
}

func newSleepPool(t *testing.T, lateExit bool) *sleepPool {
	t.Helper()
	store := dbtest.New(t)
	app := mustCreateActiveBundleDirTestApp(t, store, "demo")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppReplicas(app.ID, 2); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "still serving")
	}))
	t.Cleanup(server.Close)
	sibling, stopSibling := context.WithCancel(t.Context())
	t.Cleanup(stopSibling)
	rt := &partialStopRuntime{survivor: t.Context(), sibling: sibling, stopSibling: stopSibling}
	mgr := process.NewManager(t.TempDir(), rt)
	if lateExit {
		rt.stopSibling = func() {}
		mgr.SetStopGrace(5 * time.Millisecond)
	}
	prx := proxy.New()
	prx.SetPoolAppID(app.Slug, app.ID)
	prx.SetPoolSize(app.Slug, 2)
	for i, target := range []string{server.URL, "http://sibling.example"} {
		pid := 99 + i
		mgr.Adopt(app.Slug, process.ProcessInfo{
			Slug: app.Slug, AppID: app.ID, Index: i, PID: pid, Status: process.StatusRunning, EndpointURL: target, DeploymentID: dep.ID,
		}, process.RunHandle{PID: pid})
		if err := prx.RegisterReplica(app.Slug, i, target, nil, dep.ID, app.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: i, Status: "running", DesiredState: "running", PID: &pid, EndpointURL: target, DeploymentID: &dep.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return &sleepPool{
		app: app, store: store, mgr: mgr, prx: prx, deploymentID: dep.ID,
		url: server.URL, stopSibling: stopSibling,
	}
}

func TestFailedSleepPreservesReplacement(t *testing.T) {
	p := newSleepPool(t, false)
	w := NewStandalone(Config{}, p.mgr, p.prx, p.store, nil)
	const replacement = "http://replacement.example"
	w.mgr = &orderCheckingManager{manager: p.mgr, onStop: func(string) {
		// A slot's PID alone cannot identify its occupant.
		slot := replicaAt(t, p.store, p.app.ID, 1)
		if err := p.store.UpsertReplica(db.UpsertReplicaParams{
			AppID: p.app.ID, Index: 1, Status: "running", DesiredState: "running",
			PID: slot.PID, EndpointURL: replacement, DeploymentID: slot.DeploymentID,
		}); err != nil {
			t.Fatal(err)
		}
	}}
	if err := w.SleepNow(p.app.Slug); !errors.Is(err, ErrSleepTeardownFailed) {
		t.Fatalf("SleepNow = %v, want ErrSleepTeardownFailed", err)
	}
	if r := replicaAt(t, p.store, p.app.ID, 1); r.Status != "running" || r.EndpointURL != replacement {
		t.Errorf("sleep cleared a replacement: %+v", r)
	}
}

func TestFailedSleepKeepsServing(t *testing.T) {
	for _, tc := range []struct {
		name              string
		manual            bool
		clustered         bool
		visit             bool
		draining          bool
		lateExit          bool
		policyUnavailable bool
	}{
		{name: "manual with automatic sleep disabled", manual: true},
		{name: "idle"},
		{name: "clustered", clustered: true},
		{name: "another router requests a wake during the stop", clustered: true, visit: true},
		{name: "policy unavailable after detach", manual: true, policyUnavailable: true},
		{name: "in-pool drain", manual: true, draining: true},
		{name: "exit after the stop deadline", clustered: true, lateExit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSleepPool(t, tc.lateExit)
			app, store, mgr, prx := p.app, p.store, p.mgr, p.prx
			if tc.draining {
				if err := store.BeginReplicaDrain(replicaAt(t, store, app.ID, 1), 2); err != nil {
					t.Fatal(err)
				}
			}

			cfg := Config{Clustered: tc.clustered, RestartMaxAttempts: 5}
			if !tc.manual {
				cfg.HibernateTimeout = time.Nanosecond
			}
			w := NewStandalone(cfg, mgr, prx, store, nil)
			if tc.policyUnavailable {
				w.store = &oneIsolationRead{appStore: store}
			}
			if tc.visit {
				w.mgr = &orderCheckingManager{manager: mgr, onStop: func(slug string) {
					if won, err := store.BeginWake(slug); err != nil || !won {
						t.Fatalf("wake during stop = %v, %v, want the wake claim", won, err)
					}
				}}
			}
			if tc.manual {
				if err := w.SleepNow(app.Slug); !errors.Is(err, ErrSleepTeardownFailed) {
					t.Fatalf("SleepNow = %v, want ErrSleepTeardownFailed", err)
				}
			} else {
				w.handleIdle(app.Slug, 2)
			}

			p.checkSurvivor(t, tc.lateExit)

			// A later tick must replace just the stopped slot.
			w.cfg.HibernateTimeout = 0
			w.mgr = mgr
			w.store = store
			var restarted []int
			w.deploy = func(_ context.Context, slug, dir string, i int) (*deploy.Result, error) {
				restarted = append(restarted, i)
				return &deploy.Result{Index: i, PID: 101, EndpointURL: p.url}, prx.RegisterReplica(slug, i, p.url, nil, p.deploymentID, app.ID)
			}
			if tc.lateExit {
				w.RunOnce()
				if len(restarted) != 0 {
					t.Fatal("started a replacement before the first worker exited")
				}
				p.stopSibling()
				waitFor(t, "delayed exit", func() bool {
					_, _, exited := mgr.ReplicaDrainSnapshot(app.Slug, 1, 0)
					return exited
				})
			}
			w.RunOnce()
			if len(restarted) != 1 || restarted[0] != 1 || replicaAt(t, store, app.ID, 1).Status != "running" ||
				prx.ReplicaTargetURL(app.Slug, 1) != p.url {
				t.Errorf("restarted %v, want only replica 1 back in service", restarted)
			}
		})
	}
}

func (p *sleepPool) checkSurvivor(t *testing.T, lateExit bool) {
	t.Helper()
	app, store, prx := p.app, p.store, p.prx
	got, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "running" {
		t.Errorf("app status = %q, want running", got.Status)
	}
	if target := prx.ReplicaTargetURL(app.Slug, 1); target != "" {
		t.Fatalf("stopped replica still has a route to %s", target)
	}
	if routable, err := store.ListRoutableReplicas(); err != nil || len(routable) != 1 || routable[0].Replica.Index != 0 {
		t.Errorf("cluster routes = %+v, %v, want only replica 0", routable, err)
	}
	rec := httptest.NewRecorder()
	prx.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app/demo/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "still serving" {
		t.Errorf("visitor got HTTP %d, %.80q, want the surviving replica", rec.Code, rec.Body.String())
	}
	for i, want := range []string{"running", "stopped"} {
		row := replicaAt(t, store, app.ID, i)
		if row.Status != want || row.DesiredState != "running" {
			t.Errorf("replica %d status/desired = %s/%s, want %s/running", i, row.Status, row.DesiredState, want)
		}
		if row.CrashCount != 0 || row.LastExit != nil {
			t.Errorf("an intentional stop counted as a crash of replica %d: %+v", i, row.LastExit)
		}
		if row.DeploymentID == nil || *row.DeploymentID != p.deploymentID {
			t.Errorf("replica %d lost its deployment", i)
		}
		if i == 1 && (row.PID != nil) != lateExit {
			t.Errorf("stopping worker identity retained = %v, want %v", row.PID != nil, lateExit)
		}
	}
}
