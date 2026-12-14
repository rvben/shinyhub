package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/deployevent"
	"github.com/rvben/shinyhub/internal/jobs"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/usage"
)

func TestManifestBootFailureRecovery(t *testing.T) {
	for _, tc := range []struct{ name, reject string }{
		{"restore", ""},
		{"reject memory", "OLD.memory_limit_mb = 256 AND NEW.memory_limit_mb = 128"},
		{"reject pacing", "OLD.render_seconds = 2 AND NEW.render_seconds = 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			srv.proxy.SetAppStatusLookup(func(slug string) (string, string) {
				a, err := store.GetAppRoutingBySlug(slug)
				if err != nil {
					return "", ""
				}
				return a.MissStatus(srv.DeployInFlight(slug))
			})
			rt.serveTraffic = true
			rt.nextPID = 99000000 // outside the OS PID range for stop confirmation
			const slug = "recover-manifest"
			defer mgr.Stop(slug)
			createGenerationTestApp(t, store, slug, 1, 128)
			if rec := deployManifest(t, srv, token, slug, "[app]\nname='Original'\nrender_seconds=1\navailability='off'\n"); rec.Code != http.StatusOK {
				t.Fatalf("first deploy: %d %s", rec.Code, rec.Body.String())
			}
			code, version := proxyGenerationBody(srv, slug, "")
			if code != http.StatusOK || version == "" {
				t.Fatalf("first request: %d %q", code, version)
			}
			var removeFault func()
			if tc.reject != "" {
				removeFault = installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_restore", table: "apps", event: "UPDATE", condition: tc.reject})
			}
			var candidateID int64
			srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
				if p.AppVersion != version && candidateID == 0 {
					if p.GenerationScoped || p.MemoryLimitMB != 256 {
						t.Fatalf("unexpected candidate: generation=%t memory=%d", p.GenerationScoped, p.MemoryLimitMB)
					}
					candidateID = p.DeploymentID
				}
				p.HealthCheck = func(string, time.Duration, http.RoundTripper) error {
					if p.AppVersion != version {
						return errors.New("candidate unhealthy")
					}
					return nil
				}
				return deploy.Run(p)
			})
			body, ctype := buildMultiFileBundleUpload(t, map[string]string{
				"app.py": "from shiny import App\n",
				"shinyhub.toml": `[app]
name="Candidate"
replicas=2
min_warm_replicas=1
memory_limit_mb=256
availability="inherit"
render_seconds=2
`,
			})
			req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/deploy", body)
			req.Header.Set("Content-Type", ctype)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-ShinyHub-Allow-Downtime", "1")
			req.Header.Set("Accept", deployevent.MediaType)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			if candidateID == 0 || rec.Code != http.StatusOK {
				t.Fatalf("candidate did not boot: %d %s", rec.Code, rec.Body.String())
			}
			got, err := store.GetAppBySlug(slug)
			if err != nil {
				t.Fatal(err)
			}
			history, err := store.ListDeploymentsBySlug(slug)
			if err != nil {
				t.Fatal(err)
			}
			if len(history) != 2 || history[0].ID != candidateID || history[0].Status != "failed" {
				t.Fatalf("history: %+v", history)
			}
			var recovery, last deployevent.Event
			dec := json.NewDecoder(rec.Body)
			for dec.More() {
				var event deployevent.Event
				if err := dec.Decode(&event); err != nil {
					t.Fatal(err)
				}
				if event.Type == deployevent.TypePhase && event.Phase == "recovery" {
					recovery = event
				}
				last = event
			}
			code, served := proxyGenerationBody(srv, slug, "")
			rt.mu.Lock()
			worker := rt.starts[len(rt.starts)-1]
			rt.mu.Unlock()
			if got.MemoryLimitMB == nil {
				t.Fatal("missing memory setting")
			}
			if tc.reject == "" {
				if code != http.StatusOK || served != version || worker.AppVersion != version || worker.MemoryLimitMB != 128 || got.Status != "running" || recovery.Status != deployevent.StatusCompleted {
					t.Errorf("previous deployment not restored")
				}
				if got.MinWarmReplicas != 0 || got.Replicas != 1 || *got.MemoryLimitMB != 128 || got.RenderSeconds != 1 {
					t.Errorf("failed runtime settings persisted: warm=%d replicas=%d memory=%d pacing=%g", got.MinWarmReplicas, got.Replicas, *got.MemoryLimitMB, got.RenderSeconds)
				}
				// Display metadata and monitoring apply independently of worker startup.
				if got.Name != "Candidate" || got.Availability != "inherit" {
					t.Errorf("lost metadata: name=%q availability=%s", got.Name, got.Availability)
				}
				return
			}
			if *got.MemoryLimitMB != 256 || got.RenderSeconds != 2 || got.Replicas != 2 {
				t.Error("partial settings restore")
			}
			if code != http.StatusServiceUnavailable || mgr.HasRunning(slug) || srv.proxy.PoolHasAny(slug) || worker.AppVersion == version || got.Status != "failed" {
				t.Errorf("unconfirmed settings: status=%q proxy=%d last worker=%s", got.Status, code, worker.AppVersion)
			}
			if recovery.Status != deployevent.StatusFailed || last.Type != deployevent.TypeError || last.Phase != "recovery" {
				t.Errorf("recovery failure missing: %+v", last)
			}
			for _, msg := range []string{last.Message, got.LastError, history[0].FailureReason} {
				if !strings.Contains(msg, "settings") {
					t.Errorf("missing settings failure in %q", msg)
				}
			}
			removeFault()
			if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
				t.Fatal(err)
			}
			inputs, err := lifecycle.PrepareRecovery(store)
			if err != nil {
				t.Fatal(err)
			}
			lifecycle.RecoverProcesses(store, mgr, srv.proxy, 32, false, "multiplex", nil, inputs)
			if code, _ := proxyGenerationBody(srv, slug, ""); code != http.StatusServiceUnavailable || mgr.HasRunning(slug) {
				t.Fatal("startup resumed an app with unconfirmed settings")
			}
			const correction = "[app]\nreplicas=1\nmin_warm_replicas=0\nmemory_limit_mb=128\nrender_seconds=1\n"
			// An unsuccessful repair must not restart the old bundle with the
			// unconfirmed settings left by the first failure.
			if retry := deployManifest(t, srv, token, slug, correction); retry.Code != http.StatusInternalServerError {
				t.Fatalf("broken repair: %d %s", retry.Code, retry.Body)
			}
			if code, served := proxyGenerationBody(srv, slug, ""); code != http.StatusServiceUnavailable || mgr.HasRunning(slug) {
				rt.mu.Lock()
				lastStart := rt.starts[len(rt.starts)-1]
				rt.mu.Unlock()
				t.Fatalf("broken repair resumed traffic: %d %.50q worker=%q memory=%d", code, served, lastStart.AppVersion, lastStart.MemoryLimitMB)
			}
			srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
				p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
				return deploy.Run(p)
			})
			rec = deployManifest(t, srv, token, slug, correction)
			if rec.Code != http.StatusOK {
				t.Fatalf("corrective deploy: %d %s", rec.Code, rec.Body.String())
			}
			active, err := store.GetServingDeployment(got.ID)
			if err != nil {
				t.Fatal(err)
			}
			if code, served := proxyGenerationBody(srv, slug, ""); code != http.StatusOK || served != active.Version || served == version {
				t.Fatalf("corrective deployment: %d %.90q", code, served)
			}

		})
	}
}

func TestManifestRecoveryAfterUsageReconciliationFailure(t *testing.T) {
	srv, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
	defer srv.Close()
	const slug = "recover-policy"
	defer mgr.Stop(slug)
	rt.serveTraffic = true
	app := createGenerationTestApp(t, store, slug, 1, 128)
	srv.cfg.Usage = config.UsageConfig{Enabled: true, IdentityMode: config.UsageIdentityIdentified}
	policy, err := usage.LoadOrInitPolicy(store, config.UsageIdentityIdentified, srv.cfg.Auth.Secret)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetUsagePolicy(policy)
	if rec := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=128\n"); rec.Code != http.StatusOK {
		t.Fatalf("first deploy: %d %s", rec.Code, rec.Body.String())
	}
	code, version := proxyGenerationBody(srv, slug, "")
	if code != http.StatusOK || version == "" {
		t.Fatalf("first request: %d %q", code, version)
	}
	if err := store.BeginUsageSession(db.UsageSessionStart{ID: "prior", Slug: slug, UserID: app.OwnerID, PrincipalKind: "person", IdentityMode: "identified", InstanceID: "cp", StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	installDBFailureTrigger(t, store, dbFailureTrigger{name: "fail_scrub", table: "usage_sessions", event: "UPDATE", condition: "OLD.user_id IS NOT NULL AND NEW.user_id IS NULL"})
	rec := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=256\nusage_identity_mode='unattributed'\n")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
	}
	got, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	if code, served := proxyGenerationBody(srv, slug, ""); code != http.StatusOK || served != version {
		t.Errorf("recovery: %d %q, want %q", code, served, version)
	}
	snapshot := policy.CachedSnapshot(slug)
	if got.UsageIdentityMode != nil || snapshot.IdentityMode != config.UsageIdentityIdentified || got.MemoryLimitMB == nil || *got.MemoryLimitMB != 128 {
		t.Errorf("failed manifest settings survived reconciliation failure: policy=%+v memory=%v", snapshot, got.MemoryLimitMB)
	}
}

func TestManifestProjectFailureDoesNotCommitRuntimeSettings(t *testing.T) {
	srv, store, token, mgr, _, _ := buildManifestE2EServer(t, config.RuntimeConfig{})
	defer srv.Close()
	const slug = "recover-project"
	defer mgr.Stop(slug)
	createGenerationTestApp(t, store, slug, 1, 128)
	installDBFailureTrigger(t, store, dbFailureTrigger{name: "fail_project", table: "projects", event: "INSERT", condition: "NEW.slug='missing-project'"})
	rec := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=256\nproject='missing-project'\n")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
	}
	got, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.MemoryLimitMB == nil || *got.MemoryLimitMB != 128 || got.ProjectSlug != "" {
		t.Errorf("failed manifest persisted: project=%q memory=%v", got.ProjectSlug, got.MemoryLimitMB)
	}
}

func TestManifestRestoreFailureBlocksStoppedAppStart(t *testing.T) {
	srv, store, token, mgr, _, _ := buildManifestE2EServer(t, config.RuntimeConfig{})
	defer srv.Close()
	const slug = "recover-stopped"
	defer mgr.Stop(slug)
	createGenerationTestApp(t, store, slug, 1, 128)
	if rec := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=128\n"); rec.Code != http.StatusOK {
		t.Fatalf("first deploy: %d %s", rec.Code, rec.Body.String())
	}
	post := func(action string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/"+action, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}
	if rec := post("stop"); rec.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body.String())
	}
	remove := installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_restore", table: "apps", event: "UPDATE", condition: "OLD.memory_limit_mb = 256 AND NEW.memory_limit_mb = 128"})
	var startedWith int
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		if p.PrepareOnly {
			return nil, errors.New("bundle is broken")
		}
		startedWith = p.MemoryLimitMB
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
		return deploy.Run(p)
	})
	rec := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=256\n")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "settings") {
		t.Fatalf("failed deployment: %d %s", rec.Code, rec.Body.String())
	}
	remove()
	a, err := store.GetAppAvailability(t.Context(), slug)
	if err != nil || !a.OperatorStopped || a.Status != "stopped" {
		t.Fatalf("lost stop intent: %+v %v", a, err)
	}
	if rec := post("restart?if_not_running=true"); rec.Code != http.StatusConflict || startedWith != 0 {
		t.Fatalf("start before repair: %d worker memory=%d", rec.Code, startedWith)
	}
	if retry := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=128\n"); retry.Code != http.StatusInternalServerError {
		t.Fatalf("broken repair: %d %s", retry.Code, retry.Body)
	}
	a, err = store.GetAppAvailability(t.Context(), slug)
	if err != nil || !a.OperatorStopped || a.Status != "stopped" || startedWith != 0 {
		t.Fatalf("failed repair lost stop intent: %+v %v", a, err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		startedWith = p.MemoryLimitMB
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
		return deploy.Run(p)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/rollback", strings.NewReader(fmt.Sprintf(`{"deployment_id":%d}`, current.ID)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rollback := httptest.NewRecorder()
	srv.Router().ServeHTTP(rollback, req)
	if rollback.Code != http.StatusConflict || !strings.Contains(rollback.Body.String(), "settings") || startedWith != 0 {
		t.Fatalf("rollback before repair: %d memory=%d %.120s", rollback.Code, startedWith, rollback.Body.String())
	}
	if repair := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=128\n"); repair.Code != http.StatusOK || mgr.HasRunning(slug) {
		t.Fatalf("repair while stopped: %d %s", repair.Code, repair.Body)
	}
	if rec := post("restart?if_not_running=true"); rec.Code != http.StatusOK || !mgr.HasRunning(slug) || startedWith != 128 {
		t.Fatalf("start after repair: %d %s", rec.Code, rec.Body)
	}
}

func TestManifestRestoreFailureSurvivesInterruptedQuarantine(t *testing.T) {
	t.Run("server recovery", func(t *testing.T) { testInterruptedQuarantine(t, false) })
	t.Run("corrective deploy before restart", func(t *testing.T) { testInterruptedQuarantine(t, true) })
}

func testInterruptedQuarantine(t *testing.T, redeploy bool) {
	t.Helper()
	srv, store, token, _ := newManifestE2EServerWithJobs(t)
	defer srv.Close()
	mgr := srv.manager
	mgr.SetConsumerLifetimeResolver(srv.jobs.AcquireConsumerLifetime)
	const slug = "recover-interrupted"
	defer mgr.Stop(slug)
	app := createGenerationTestApp(t, store, slug, 1, 128)
	if rec := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=128\n"); rec.Code != http.StatusOK {
		t.Fatalf("first deploy: %d %s", rec.Code, rec.Body.String())
	}
	releaseRestore := installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_restore", table: "apps", event: "UPDATE", condition: "OLD.memory_limit_mb = 256 AND NEW.memory_limit_mb = 128"})
	releaseQuarantine := installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_quarantine", table: "deployments", event: "UPDATE", condition: "OLD.status='pending' AND NEW.status='failed'"})
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) { return nil, deploy.ErrBundleRejected })
	rec := deployManifest(t, srv, token, slug, "[app]\nreplicas=2\nmemory_limit_mb=256\n")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "settings") || latestGenerationDeploymentStatus(t, store, app.ID) != "pending" {
		t.Fatalf("interrupted restore: %d %s", rec.Code, rec.Body.String())
	}
	releaseRestore()
	releaseQuarantine()
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
		return deploy.Run(p)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/restart?if_not_running=true", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	restart := httptest.NewRecorder()
	srv.Router().ServeHTTP(restart, req)
	if restart.Code != http.StatusConflict || mgr.HasRunning(slug) {
		t.Fatalf("restart while pending: %d %.150s", restart.Code, restart.Body.String())
	}
	// The operation lock is free again, but the settings still belong to
	// the failed candidate. An automatic restart must stop before launch.
	watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 3, DefaultWorkerIsolation: "multiplex"},
		mgr, srv.proxy, store, func(_ context.Context, slug, _ string, index int) (*deploy.Result, error) {
			t.Errorf("watcher tried to restart %s replica %d with unconfirmed settings", slug, index)
			return nil, deploy.ErrBundleRejected
		})
	watcher.SetOperationInFlight(srv.DeployInFlight)
	watcher.SetTryAppOperation(srv.TryAcquireAppOperation)
	watcher.SetConsumerBootGate(srv.jobs.AcquireCompatibleConsumerBootGate)
	watcher.RunOnce()
	if release, err := srv.jobs.AcquireCompatibleConsumerBootGate(app.ID); !errors.Is(err, jobs.ErrAppCompatibilityQuarantined) {
		if release != nil {
			release()
		}
		t.Errorf("consumer boot while settings pending: %v", err)
	}
	if redeploy {
		if repair := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=128\n"); repair.Code != http.StatusOK {
			t.Fatalf("corrective deployment: %d %s", repair.Code, repair.Body)
		}
		if blocked, err := store.AppCompatibilityQuarantined(app.ID); err != nil || blocked {
			t.Fatalf("quarantine after repair: blocked=%t err=%v", blocked, err)
		}
		if pending, err := store.HasPendingDeployment(app.ID); err != nil || pending {
			t.Fatalf("pending after repair: pending=%t err=%v", pending, err)
		}
		got, err := store.GetAppByID(app.ID)
		if err != nil || got.MemoryLimitMB == nil || *got.MemoryLimitMB != 128 || !mgr.HasRunning(slug) || !srv.proxy.PoolHasAny(slug) {
			t.Fatalf("corrected app did not return to service: %+v err=%v", got, err)
		}
		return
	}
	if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
		t.Fatal(err)
	}
	producer, settings, err := store.DeploymentRepairRequirements(app.ID)
	if err != nil || producer || !settings {
		t.Fatalf("startup repair: producer=%t settings=%t err=%v", producer, settings, err)
	}
	history, err := store.ListDeploymentsBySlug(slug)
	if err != nil || len(history) != 2 || !strings.Contains(history[0].FailureReason, "settings") {
		t.Errorf("missing settings repair reason: %+v, %v", history, err)
	}
	failed, err := store.GetAppByID(app.ID)
	if err != nil || failed.Status != "failed" || !strings.Contains(failed.LastError, "settings") {
		t.Errorf("missing app settings diagnostic: %+v, %v", failed, err)
	}
}

func TestInterruptedSettingsPreserveLifecycleIntent(t *testing.T) {
	for _, status := range []string{"stopped", "failed", "hibernated"} {
		t.Run(status, func(t *testing.T) {
			srv, store, _, _, _, _ := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			app := createGenerationTestApp(t, store, "settings-intent", 1, 128)
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{
				Slug: app.Slug, Status: status, OperatorStopped: status == "stopped", LastError: "older failure",
			}); err != nil {
				t.Fatal(err)
			}
			dep, err := store.BeginDeployment(app.ID, "interrupted", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyAppManifestSettings(db.ApplyAppManifestSettingsParams{
				AppID: app.ID, Slug: app.Slug, PendingDeploymentID: dep.ID, SetMaxSessionsPerReplica: true, MaxSessionsPerReplica: 5,
			}); err != nil {
				t.Fatal(err)
			}
			if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetAppByID(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got.LastError, "settings") {
				t.Errorf("missing settings diagnostic: %q", got.LastError)
			}
			if status == "stopped" {
				a, err := store.GetAppAvailability(t.Context(), app.Slug)
				if err != nil || !a.OperatorStopped || a.Status != "stopped" {
					t.Fatalf("lost stop intent: %+v %v", a, err)
				}
			} else if got.Status != "failed" || (status == "hibernated" && got.ProducerRecoveryStatus != status) {
				t.Fatalf("status=%s recovery=%s", got.Status, got.ProducerRecoveryStatus)
			}
		})
	}
}
