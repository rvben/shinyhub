package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/schedulespec"
)

// steppedProducerRuntime serves real app backends and holds every producer run
// inside its command until the test sends to finish.
type steppedProducerRuntime struct {
	producerServingRuntime
	entered, finish chan struct{}
}

func (r steppedProducerRuntime) RunOnce(ctx context.Context, _ process.StartParams, _ io.Writer) (process.ExitInfo, error) {
	r.entered <- struct{}{}
	select {
	case <-r.finish:
		return process.ExitInfo{Code: 0}, nil
	case <-ctx.Done():
		return process.ExitInfo{Code: -1, Signaled: true}, nil
	}
}

// refreshingHibernatedApp is a hibernated app that has published data once,
// wired to the production proxy, watcher, elastic spawner and job manager.
type refreshingHibernatedApp struct {
	srv      *Server
	store    *db.Store
	jobs     *jobs.Manager
	watcher  *lifecycle.Watcher
	runtime  steppedProducerRuntime
	app      *db.App
	schedule int64
	cookies  []*http.Cookie // the visitor's, kept between page loads
}

func newRefreshingHibernatedApp(t *testing.T, isolation, onFailure string) *refreshingHibernatedApp {
	t.Helper()
	const slug = "wake-refresh"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	srv, store, _, mgr, appsDir, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
	srv.cfg.Runtime.Docker.DefaultMemoryMB = 64
	rt.serveTraffic = true
	// The replicas have made-up PIDs, and a boot waits for its memory sample, so
	// scanning the host's process table would only tie the test to host load.
	srv.SetSampler(activationTestSampler{})
	runtime := steppedProducerRuntime{producerServingRuntime{rt}, make(chan struct{}, 4), make(chan struct{})}
	mgr.RegisterRuntime(process.DefaultTier, runtime)
	jm, err := jobs.NewManager(mgr, nil, process.DefaultTier, store, nil, appsDir, appsDir)
	must(err)
	srv.SetJobs(jm, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		jm.Stop(ctx)
		_ = mgr.StopConfirmed(slug)
	})
	_, err = store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: 1})
	must(err)
	_, err = store.DB().Exec("UPDATE apps SET worker_grouped_size=4, worker_max_workers=4 WHERE slug=?", slug)
	must(err)
	app, err := store.GetAppBySlug(slug)
	must(err)
	bundle := t.TempDir()
	must(os.WriteFile(filepath.Join(bundle, "app.py"), []byte("print('app')\n"), 0o600))
	dep, err := store.BeginDeployment(app.ID, "v1", bundle)
	must(err)
	must(store.SetDeploymentDigest(dep.ID, "sha256:v1"))
	must(store.RecordDeploymentWorkerIsolation(app.ID, dep.ID, isolation))
	must(store.PromoteDeployment(dep.ID))

	healthy := func(string, time.Duration, http.RoundTripper) error { return nil }
	boot := func(_ context.Context, _, _ string, index int) (*deploy.Result, error) {
		current, err := store.GetServingDeployment(app.ID)
		if err != nil {
			return nil, err
		}
		fresh, err := store.GetAppByID(app.ID)
		if err != nil {
			return nil, err
		}
		p := srv.activationDeployParams(fresh, current)
		p.AppID, p.WorkerIsolation, p.HealthCheck = app.ID, isolation, healthy
		return deploy.RunReplica(p, index)
	}
	watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 5, DefaultWorkerIsolation: isolation}, mgr, srv.proxy, store, boot)
	watcher.SetConsumerBootGate(jm.AcquireServingConsumerBootGate)
	watcher.SetTryAppOperation(srv.TryAcquireAppOperation)
	srv.proxy.SetWakeTrigger(watcher.WakeTrigger)
	srv.proxy.SetWakeHoldTimeout(500 * time.Millisecond)
	srv.proxy.SetAppStatusLookup(func(slug string) (string, string) {
		a, err := store.GetAppBySlug(slug)
		if err != nil {
			return "", ""
		}
		return a.MissStatus(srv.DeployInFlight(slug))
	})
	srv.proxy.SetDataRefreshLookup(func(slug string) bool {
		blocked, err := store.DataRefreshBlocksStart(slug)
		return err == nil && blocked
	})
	srv.proxy.SetPoolSize(slug, app.Replicas)
	srv.proxy.SetPoolAppID(slug, app.ID)
	srv.proxy.SetPoolMode(slug, config.WorkerIsolationMode(isolation), 4, 4)
	spawner := &lifecycle.ElasticSpawner{CanMutate: lifecycle.AlwaysOwner, Store: store, Manager: mgr, Proxy: srv.proxy,
		HealthCheck: healthy, AcquireConsumerBootGate: jm.AcquireServingConsumerBootGate, AcquireAppOperation: srv.AcquireAppOperation}
	srv.proxy.SetSpawnFunc(spawner.Spawn)
	srv.proxy.SetTerminateFunc(spawner.Terminate)

	schedule, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "0 5 * * *", CommandJSON: `["producer"]`, Enabled: true,
		TimeoutSeconds: 60, OverlapPolicy: "concurrent", MissedPolicy: "skip",
		DeployTrigger: schedulespec.DeployTriggerFirstDeploy, OnSuccess: "none", OnFailure: onFailure, RollFallback: "defer",
	})
	must(err)
	srv.proxy.Deregister(slug) // as hibernation leaves it, for every isolation
	must(store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "hibernated"}))
	f := &refreshingHibernatedApp{srv: srv, store: store, jobs: jm, watcher: watcher, runtime: runtime, app: app, schedule: schedule}
	first := f.start(t)
	f.awaitCommand(t)
	f.finish(t, first)
	return f
}

func (f *refreshingHibernatedApp) start(t *testing.T) int64 {
	t.Helper()
	id, err := f.jobs.Run(f.schedule, "manual", nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *refreshingHibernatedApp) awaitCommand(t *testing.T) {
	t.Helper()
	select {
	case <-f.runtime.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("refresh did not start its command")
	}
}

// finish lets the run that holds the command succeed and waits for its record.
func (f *refreshingHibernatedApp) finish(t *testing.T, runID int64) {
	t.Helper()
	f.runtime.finish <- struct{}{}
	deadline := time.Now().Add(10 * time.Second)
	for {
		run, err := f.store.GetScheduleRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == "succeeded" {
			return
		}
		if run.Status != "running" || time.Now().After(deadline) {
			t.Fatalf("refresh is %s, want succeeded", run.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// visit is one page load, as made by a visitor or by a wait page's reload.
func (f *refreshingHibernatedApp) visit() string {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/app/"+f.app.Slug+"/", nil)
	for _, cookie := range f.cookies {
		req.AddCookie(cookie)
	}
	f.srv.proxy.ServeHTTP(rec, req)
	if fresh := rec.Result().Cookies(); len(fresh) > 0 {
		f.cookies = fresh
	}
	return rec.Body.String()
}

func (f *refreshingHibernatedApp) assertWaitsForRefresh(t *testing.T, when string) {
	t.Helper()
	body := f.visit()
	if !strings.Contains(body, proxy.RefreshingPageSentinel) {
		t.Errorf("%s: page does not name the data refresh: %.300q", when, body)
	}
	if strings.Contains(body, "failed to deploy") || strings.Contains(body, "missing its bundle") {
		t.Errorf("%s: page blames a deployment", when)
	}
}

func (f *refreshingHibernatedApp) assertServes(t *testing.T, when string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		body := f.visit()
		if body == "v1" {
			return
		}
		if time.Now().After(deadline) {
			app, err := f.store.GetAppByID(f.app.ID)
			if err != nil {
				t.Fatal(err)
			}
			blocked, err := f.store.ServingStartQuarantined(f.app.ID)
			t.Fatalf("%s: app does not serve: status=%s start blocked=%v (%v): %.300q", when, app.Status, blocked, err, body)
		}
		// The watcher's own tick, which picks up a wake that lost the app lease.
		f.watcher.RunOnce()
		time.Sleep(50 * time.Millisecond)
	}
}

var wakeIsolations = []string{"multiplex", "grouped"}

// A refresh that holds starts back shows as what it is, both while it writes and
// while it waits behind another one, and the reload after it starts the app.
func TestWakeDuringRefresh_WaitsThenServes(t *testing.T) {
	for _, isolation := range wakeIsolations {
		t.Run(isolation, func(t *testing.T) {
			f := newRefreshingHibernatedApp(t, isolation, schedulespec.OnFailureQuarantine)
			writing := f.start(t)
			f.awaitCommand(t)
			queued := f.start(t)
			f.assertWaitsForRefresh(t, "one refresh writing, one queued")
			f.finish(t, writing)
			f.assertWaitsForRefresh(t, "the queued refresh has its turn")
			f.awaitCommand(t)
			f.finish(t, queued)
			f.assertServes(t, "after the refreshes")
		})
	}
}

// A refresh that leaves the previous data intact does not keep visitors waiting.
func TestWakeDuringRefresh_KeepServingServesDuringTheRun(t *testing.T) {
	for _, isolation := range wakeIsolations {
		t.Run(isolation, func(t *testing.T) {
			f := newRefreshingHibernatedApp(t, isolation, schedulespec.OnFailureKeepServing)
			before, err := f.store.GetAppDataPublication(f.app.ID)
			if err != nil {
				t.Fatal(err)
			}
			writing := f.start(t)
			f.awaitCommand(t)
			queued := f.start(t)
			f.assertServes(t, "during the refresh")
			// RunReplica registers the route before the watcher persists the
			// running replica. Wait for the wake to release its app operation
			// while the producer is still paused inside its command.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := f.srv.WaitForAppOperations(ctx); err != nil {
				t.Fatalf("waiting for wake to finish: %v", err)
			}
			if run, err := f.store.GetScheduleRun(writing); err != nil || run.Status != "running" {
				t.Fatalf("refresh ended before the app served: %+v err=%v", run, err)
			}
			var generation int64
			if err := f.store.DB().QueryRow(`SELECT data_generation FROM replicas WHERE app_id = ? AND status = 'running'`, f.app.ID).Scan(&generation); err != nil {
				t.Fatal(err)
			}
			if generation != before.Generation {
				t.Errorf("consumer records generation %d, want the previous publication %d", generation, before.Generation)
			}
			f.finish(t, writing)
			f.awaitCommand(t)
			f.finish(t, queued)
			f.assertServes(t, "after the refreshes")
		})
	}
}

// Every other way in which the serving deployment starts or readmits a consumer
// follows the same rule as a visitor's wake.
func TestStartsDuringRefresh(t *testing.T) {
	const slug = "wake-refresh"
	starts := func(f *refreshingHibernatedApp) int {
		f.runtime.mu.Lock()
		defer f.runtime.mu.Unlock()
		return len(f.runtime.starts)
	}
	// Each path prepares the app before the refresh and returns the attempt that
	// is made during it, which reports whether the app got its consumer.
	paths := map[string]func(t *testing.T, f *refreshingHibernatedApp) func() bool{
		"crash restart": func(t *testing.T, f *refreshingHibernatedApp) func() bool {
			f.assertServes(t, "before the refresh")
			return func() bool {
				before := starts(f)
				crashed := f.srv.manager.AllForSlug(slug)
				if len(crashed) != 1 {
					t.Errorf("replicas = %+v, want one", crashed)
					return false
				}
				if err := f.runtime.Signal(process.RunHandle{PID: crashed[0].PID}, syscall.SIGKILL); err != nil {
					t.Error(err)
					return false
				}
				for deadline := time.Now().Add(3 * time.Second); starts(f) == before && time.Now().Before(deadline); {
					f.watcher.RunOnce()
					time.Sleep(50 * time.Millisecond)
				}
				return starts(f) > before
			}
		},
		"warm expand": func(t *testing.T, f *refreshingHibernatedApp) func() bool {
			if _, err := f.store.DB().Exec(`UPDATE apps SET replicas = 2 WHERE id = ?`, f.app.ID); err != nil {
				t.Fatal(err)
			}
			f.assertServes(t, "before the refresh")
			if changed, err := f.srv.WarmShrink(slug, 1, 5*time.Second); err != nil || !changed {
				t.Fatalf("WarmShrink = %v, %v", changed, err)
			}
			return func() bool {
				expanded, err := f.srv.WarmExpand(slug)
				if expanded != (err == nil) {
					t.Errorf("WarmExpand = %v, %v", expanded, err)
				}
				return expanded
			}
		},
		"warm restore": func(t *testing.T, f *refreshingHibernatedApp) func() bool {
			return func() bool {
				before := starts(f)
				f.watcher.RestoreWarm(t.Context())
				return starts(f) > before
			}
		},
		"route adoption": func(t *testing.T, f *refreshingHibernatedApp) func() bool {
			f.assertServes(t, "before the refresh")
			return func() bool {
				replicas, err := f.store.ListReplicas(f.app.ID)
				if err != nil || len(replicas) != 1 {
					t.Errorf("replicas = %+v, %v; want one", replicas, err)
					return false
				}
				validate := lifecycle.ReplicaRouteValidator(f.store, f.srv.manager)
				return validate(t.Context(), db.RoutableReplica{Slug: slug, Replica: replicas[0]}, http.DefaultTransport) == nil
			}
		},
	}
	for name, prepare := range paths {
		for policy, want := range map[string]bool{schedulespec.OnFailureKeepServing: true, schedulespec.OnFailureQuarantine: false} {
			t.Run(name+"/"+policy, func(t *testing.T) {
				f := newRefreshingHibernatedApp(t, "multiplex", policy)
				attempt := prepare(t, f)
				run := f.start(t)
				f.awaitCommand(t)
				result := make(chan bool, 1)
				go func() { result <- attempt() }()
				select {
				case got := <-result:
					if got != want {
						t.Errorf("consumer during the refresh = %v, want %v", got, want)
					}
					f.finish(t, run)
				case <-time.After(15 * time.Second):
					t.Error("the start waits for the refresh to end")
					f.finish(t, run)
					<-result
				}
			})
		}
	}
}

// A refresh that was waiting for a deploy takes its turn as soon as the deploy
// fails, before the previous version is back. Bringing that version back is one
// more start of the serving deployment.
func TestRestoreAfterFailedDeployDuringRefresh(t *testing.T) {
	for policy, during := range map[string]bool{schedulespec.OnFailureKeepServing: true, schedulespec.OnFailureQuarantine: false} {
		t.Run(policy, func(t *testing.T) {
			f := newRefreshingHibernatedApp(t, "multiplex", policy)
			f.assertServes(t, "before the deploy")
			app, err := f.store.GetAppByID(f.app.ID)
			if err != nil {
				t.Fatal(err)
			}
			prev, err := f.store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := f.store.BeginDeployment(app.ID, "v2", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := f.srv.confirmAppConsumersStopped(app); err != nil {
				t.Fatal(err)
			}
			f.srv.failDeployment(candidate.ID, "all replicas failed health check")
			run := f.start(t)
			f.awaitCommand(t)

			restored := make(chan struct{})
			go func() {
				defer close(restored)
				r := httptest.NewRequest(http.MethodPost, "/api/apps/"+app.Slug+"/deploy", nil)
				f.srv.restoreAfterFailedDeploy(r, app.Slug, app, prev, false, false, "boom")
			}()
			wait := 500 * time.Millisecond
			if during {
				wait = 15 * time.Second
			}
			returned := false
			select {
			case <-restored:
				returned = true
			case <-time.After(wait):
			}
			if returned != during {
				t.Errorf("restored during the refresh = %v, want %v", returned, during)
			}
			if returned {
				f.assertServes(t, "during the refresh")
			}
			f.finish(t, run)
			<-restored
			f.assertServes(t, "after the refresh")
		})
	}
}

// Rolling back to a published bundle skips its producer only while the recorded
// publication is known to be the data on disk. A run of another bundle that was
// stopped from outside may have replaced it.
func TestPrestartPlanRepeatsAProducerWhosePublicationIsInDoubt(t *testing.T) {
	f := newRefreshingHibernatedApp(t, "multiplex", schedulespec.OnFailureKeepServing)
	trigger := schedulespec.DeployTriggerBundleChange
	if err := f.store.UpdateSchedule(f.schedule, db.UpdateScheduleParams{DeployTrigger: &trigger}); err != nil {
		t.Fatal(err)
	}
	producers := func() int {
		t.Helper()
		plan, err := f.srv.planPrestartSchedules(f.app, nil, "sha256:v1")
		if err != nil {
			t.Fatal(err)
		}
		return len(plan.producers)
	}
	if got := producers(); got != 0 {
		t.Fatalf("producers to run for the published bundle = %d, want none", got)
	}
	state, err := f.store.GetScheduleProducerState(f.schedule)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: f.schedule, Status: "running", Trigger: "manual", StartedAt: time.Now().UTC(),
		OnSuccess: "none", RollFallback: "defer", OnFailure: schedulespec.OnFailureKeepServing,
		ContentDigest: "sha256:v2", ProducerFingerprint: state.ProducerFingerprint,
		ProducerCommandJSON: state.ProducerCommandJSON, PublishesData: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.MarkRunningSchedulesInterrupted(); err != nil {
		t.Fatal(err)
	}
	if got := producers(); got != 1 {
		t.Errorf("producers to run after an interrupted run of another bundle = %d, want 1", got)
	}
}
