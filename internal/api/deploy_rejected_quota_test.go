package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/storage"
)

func assertUploadRemoved(t *testing.T, root, slug, version string) {
	t.Helper()
	for _, path := range []string{deploy.BundleDir(root, slug, version), filepath.Join(root, slug, "bundles", version+".zip")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still consumes quota (stat %v)", path, err)
		}
	}
}

func TestDeployRejectedPromotionReleasesQuota(t *testing.T) {
	for _, mode := range []string{"stop-first", "handoff"} {
		t.Run(mode, func(t *testing.T) {
			srv, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			rt.serveTraffic = true
			rt.nextPID = 99000000
			zero := 0
			srv.cfg.Server.MinAvailableMemoryMB = &zero
			srv.cfg.Storage.AppQuotaMB = 1
			const slug = "rejected-quota"
			defer mgr.Stop(slug)
			app := createGenerationTestApp(t, store, slug, 1, 16)
			if rec := deployBareGeneration(t, srv, token, slug, "print('original')", false); rec.Code != http.StatusOK {
				t.Fatalf("first: %d %s", rec.Code, rec.Body)
			}
			prev, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			files := map[string]string{"app.py": "#" + strings.Repeat("x", 380<<10) + "\nprint('candidate')"}
			if mode == "stop-first" {
				files["shinyhub.toml"] = "[access]\nviewer_groups=[\"team\"]\n"
			}
			upload := func() *httptest.ResponseRecorder {
				body, ctype := buildMultiFileBundleUpload(t, files)
				req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/deploy", body)
				req.Header.Set("Content-Type", ctype)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("X-ShinyHub-Allow-Downtime", "1")
				rec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rec, req)
				return rec
			}
			usage := func() int64 {
				t.Helper()
				used, err := deploy.CheckAppQuota(srv.cfg.Storage.AppsDir, srv.cfg.Storage.AppDataDir, slug, srv.cfg.Storage.AppQuotaMB)
				if err != nil {
					t.Fatal(err)
				}
				return used
			}
			before := usage()
			remove := installDBFailureTrigger(t, store, dbFailureTrigger{name: "deny_publication", table: "deployments", event: "UPDATE", condition: "OLD.status='pending' AND NEW.status='succeeded'"})
			for attempt := 1; attempt <= 2; attempt++ {
				rec := upload()
				if rec.Code != http.StatusInternalServerError {
					t.Fatalf("rejection %d: %d %.150s", attempt, rec.Code, rec.Body.String())
				}
				history, err := store.ListDeploymentsBySlug(slug)
				if err != nil || len(history) != attempt+1 || history[0].Status != db.DeploymentFailed {
					t.Fatalf("history: %v %v", history, err)
				}
				assertUploadRemoved(t, srv.cfg.Storage.AppsDir, slug, history[0].Version)
				if after := usage(); after != before {
					t.Errorf("rejection %d: %d bytes before, %d bytes after", attempt, before, after)
				}
				if code, body := proxyGenerationBody(srv, slug, ""); code != 200 || body != prev.Version {
					t.Fatalf("previous version lost: %d %q", code, body)
				}
			}
			remove()
			if rec := upload(); rec.Code != http.StatusOK {
				t.Fatalf("same bundle retry: %d %.180s", rec.Code, rec.Body.String())
			}
			active, err := store.GetServingDeployment(app.ID)
			if err != nil || active.ID == prev.ID {
				t.Fatalf("retry not promoted: %+v %v", active, err)
			}
			if content, err := os.ReadFile(filepath.Join(active.BundleDir, "app.py")); err != nil || string(content) != files["app.py"] {
				t.Fatalf("missing promoted code: %v", err)
			}
		})
	}
}

func TestDeployRejectedUploadProtection(t *testing.T) {
	for _, scenario := range []string{"reverted", "backup", "running schedule", "unconfirmed stop"} {
		t.Run(scenario, func(t *testing.T) {
			srv, store, token, mgr, root, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			rt.nextPID = 99000000
			zero := 0
			srv.cfg.Server.MinAvailableMemoryMB = &zero
			const slug = "retain-upload"
			defer mgr.Stop(slug)
			app := createGenerationTestApp(t, store, slug, 1, 16)
			if rec := deployBareGeneration(t, srv, token, slug, "print('old')", false); rec.Code != 200 {
				t.Fatalf("seed: %d %s", rec.Code, rec.Body)
			}
			old, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			var candidate int64
			if scenario == "unconfirmed stop" {
				run := srv.deployRun
				srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
					result, err := run(p)
					if err != nil || !p.GenerationScoped || p.PrepareOnly {
						return result, err
					}
					candidate = p.DeploymentID
					pid := result.Replicas[0].PID
					rt.mu.Lock()
					rt.signalFailures[pid] = errors.New("cannot signal candidate")
					rt.mu.Unlock()
					return nil, errors.New("candidate readiness failed")
				})
				defer func() {
					rt.mu.Lock()
					clear(rt.signalFailures)
					rt.mu.Unlock()
					_ = mgr.StopGeneration(slug, candidate)
				}()
			} else {
				srv.SetGenerationCutoverForTest(nil, func(_ string, id int64) (int64, error) {
					candidate = id
					switch scenario {
					case "backup":
						release, err := storage.AcquireBackupFence(root, unix.LOCK_SH)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(release)
					case "running schedule":
						sid, err := store.CreateSchedule(db.CreateScheduleParams{AppID: app.ID, Name: "report", CronExpr: "0 1 * * *", CommandJSON: `["report"]`, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip"})
						if err != nil {
							t.Fatal(err)
						}
						if _, err := store.InsertScheduleRun(db.InsertScheduleRunParams{ScheduleID: sid, DeploymentID: &id, Status: "running", Trigger: "manual", StartedAt: time.Now()}); err != nil {
							t.Fatal(err)
						}
					}
					return 0, errors.New("proxy publication failed")
				})
			}
			rec := deployBareGeneration(t, srv, token, slug, "print('candidate')", false)
			if rec.Code != 500 || candidate == 0 {
				t.Fatalf("expected rejection after startup: %d %.150s", rec.Code, rec.Body.String())
			}
			dep, err := store.GetDeploymentByID(candidate)
			if err != nil || dep.Status != db.DeploymentFailed {
				t.Fatalf("rejected: %+v %v", dep, err)
			}
			for _, d := range []*db.Deployment{old, dep} {
				for _, path := range []string{filepath.Join(d.BundleDir, "app.py"), filepath.Join(root, slug, "bundles", d.Version+".zip")} {
					_, err := os.Stat(path)
					if d.ID == candidate && scenario == "reverted" {
						if !errors.Is(err, os.ErrNotExist) {
							t.Errorf("reverted upload retained: %s (%v)", path, err)
						}
					} else if err != nil {
						t.Errorf("protected upload: %v", err)
					}
				}
			}
		})
	}
}

func TestDeployFailedHealthCheckRetainsFilesUntilStopConfirmed(t *testing.T) {
	for _, scenario := range []string{"stopped", "unconfirmed"} {
		t.Run(scenario, func(t *testing.T) {
			srv, store, token, mgr, root, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			const slug = "failed-health"
			const pid = 99000000
			rt.nextPID = pid
			if scenario == "unconfirmed" {
				rt.signalFailures[pid] = errors.New("cannot signal replica")
			}
			defer func() {
				rt.mu.Lock()
				clear(rt.signalFailures)
				rt.mu.Unlock()
				_ = mgr.Stop(slug)
			}()
			createGenerationTestApp(t, store, slug, 1, 16)
			var candidate int64
			srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
				if p.GenerationScoped {
					t.Fatal("wanted a stop-first deployment")
				}
				candidate = p.DeploymentID
				p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return errors.New("unhealthy") }
				return deploy.Run(p)
			})
			rec := deployBareGeneration(t, srv, token, slug, "print('unhealthy')", false)
			rt.mu.Lock()
			calls := rt.signalCalls[pid]
			rt.mu.Unlock()
			if rec.Code < 400 || calls == 0 {
				t.Fatalf("expected failed health check and stop attempt, got %d calls=%d %.120s", rec.Code, calls, rec.Body.String())
			}
			dep, err := store.GetDeploymentByID(candidate)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "stopped" {
				assertUploadRemoved(t, root, slug, dep.Version)
				return
			}
			for _, path := range []string{filepath.Join(dep.BundleDir, "app.py"), filepath.Join(root, slug, "bundles", dep.Version+".zip")} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("worker not confirmed stopped: %v", err)
				}
			}
		})
	}
}

func TestDeployRejectedUploadRetryAfterDeferral(t *testing.T) {
	for _, scenario := range []string{"backup", "ledger", "cleanup write"} {
		t.Run(scenario, func(t *testing.T) {
			srv, store, token, mgr, root, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			rt.nextPID = 99000000
			zero := 0
			srv.cfg.Server.MinAvailableMemoryMB = &zero
			srv.cfg.Storage.AppQuotaMB = 1
			const slug = "backup-quota"
			defer mgr.Stop(slug)
			app := createGenerationTestApp(t, store, slug, 1, 16)
			if rec := deployBareGeneration(t, srv, token, slug, "print('old')", false); rec.Code != 200 {
				t.Fatal(rec.Body)
			}
			source := "#" + strings.Repeat("x", 600<<10) + "\nprint('candidate')"
			restore := srv.activateProxyGeneration
			var release func()
			var candidate int64
			srv.SetGenerationCutoverForTest(nil, func(_ string, id int64) (int64, error) {
				candidate = id
				if scenario == "cleanup write" {
					release = installDBFailureTrigger(t, store, dbFailureTrigger{
						name: "reject_cleanup", table: "deployments", event: "UPDATE",
						condition: "NEW.upload_cleanup_pending = 1",
					})
					return 0, errors.New("proxy publication failed")
				}
				if scenario == "ledger" {
					drop := installDBFailureTrigger(t, store, dbFailureTrigger{name: "hold_ledger", table: "deployment_replicas", event: "DELETE", condition: fmt.Sprintf("OLD.deployment_id=%d", id)})
					release = func() {
						rows, err := store.ListDeploymentReplicas(app.ID)
						if err != nil || len(rows) != 1 || rows[0].DeploymentID != id {
							t.Fatalf("candidate ledger was not pinned: %v %v", rows, err)
						}
						drop()
						// Clear the pin through the same idempotent write as the
						// background retry, without racing its retry deadline.
						if err := store.DeleteDeploymentReplicas(id); err != nil {
							t.Fatal(err)
						}
					}
					return 0, errors.New("proxy publication failed")
				}
				var err error
				release, err = storage.AcquireBackupFence(root, unix.LOCK_SH)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(release)
				return 0, errors.New("proxy publication failed")
			})
			if rec := deployBareGeneration(t, srv, token, slug, source, false); rec.Code != 500 || candidate == 0 {
				t.Fatalf("expected rejection at publication: %d %.150s", rec.Code, rec.Body.String())
			}
			dep, err := store.GetDeploymentByID(candidate)
			if err != nil || dep.AppID != app.ID {
				t.Fatalf("missing candidate: %+v %v", dep, err)
			}
			if _, err := os.Stat(filepath.Join(dep.BundleDir, "app.py")); err != nil {
				t.Fatal(err)
			}
			release()
			srv.SetGenerationCutoverForTest(nil, restore)
			if rec := deployBareGeneration(t, srv, token, slug, source, false); rec.Code != 200 {
				t.Fatalf("quota after cleanup resumed: %d %.150s", rec.Code, rec.Body.String())
			}
			assertUploadRemoved(t, root, slug, dep.Version)
		})
	}
}
