package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/lifecycle"
)

func TestStopFirstPromotionFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rollback bool
	}{
		{"deploy", false}, {"rollback", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			rt.serveTraffic = true
			rt.nextPID = 99000000
			const slug = "commit-traffic"
			defer mgr.Stop(slug)
			app := createGenerationTestApp(t, store, slug, 1, 128)
			first := deployManifest(t, srv, token, slug, "[app]\nmemory_limit_mb=128\n")
			if first.Code != http.StatusOK {
				t.Fatalf("first: %d %s", first.Code, first.Body)
			}
			target, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			const second = "[app]\nreplicas=2\nmemory_limit_mb=256\n"
			if tc.rollback {
				if rec := deployManifest(t, srv, token, slug, second); rec.Code != http.StatusOK {
					t.Fatalf("second: %d %s", rec.Code, rec.Body)
				}
			}
			previous, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			before, err := store.GetAppBySlug(slug)
			if err != nil {
				t.Fatal(err)
			}
			if code, body := proxyGenerationBody(srv, slug, ""); code != 200 || body != previous.Version {
				t.Fatalf("before: %d %.80q want %q", code, body, previous.Version)
			}
			run := srv.deployRun
			var candidate int64
			srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
				result, err := run(p)
				if err == nil && !p.PrepareOnly && p.DeploymentID != previous.ID {
					if p.GenerationScoped || !mgr.HasRunning(slug) {
						t.Fatal("expected a booted stop-first candidate")
					}
					candidate = p.DeploymentID
					code, served := proxyGenerationBody(srv, slug, "")
					if served == p.AppVersion || srv.proxy.PoolHasAny(slug) {
						t.Errorf("uncommitted worker received traffic: %d %.70q candidate=%q", code, served, p.AppVersion)
					}
				}
				return result, err
			})
			request := func() *httptest.ResponseRecorder {
				if !tc.rollback {
					return deployManifest(t, srv, token, slug, second)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/rollback", strings.NewReader(fmt.Sprintf(`{"deployment_id":%d}`, target.ID)))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rec, req)
				return rec
			}
			remove := installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_promotion", table: "deployments", event: "UPDATE", condition: "OLD.status='pending' AND NEW.status='succeeded'"})
			rec := request()
			if candidate == 0 || rec.Code != 500 {
				t.Fatalf("expected promotion failure after boot: %d %.150s", rec.Code, rec.Body.String())
			}
			remove()
			fresh, err := store.GetAppBySlug(slug)
			if err != nil {
				t.Fatal(err)
			}
			active, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			code, served := proxyGenerationBody(srv, slug, "")
			if active.ID != previous.ID || code != 200 || served != previous.Version {
				t.Errorf("after failure: DB %q proxy %d %.70q want %q", active.Version, code, served, previous.Version)
			}
			rt.mu.Lock()
			worker := rt.starts[len(rt.starts)-1]
			rt.mu.Unlock()
			if worker.AppVersion != previous.Version || worker.MemoryLimitMB != *before.MemoryLimitMB {
				t.Errorf("restored worker version=%q memory=%d want %q and %d", worker.AppVersion, worker.MemoryLimitMB, previous.Version, *before.MemoryLimitMB)
			}
			if fresh.Status != "running" || fresh.Replicas != before.Replicas || fresh.MemoryLimitMB == nil || *fresh.MemoryLimitMB != *before.MemoryLimitMB || fresh.DeployCount != before.DeployCount {
				t.Errorf("status=%s replicas=%d memory=%v count=%d want %d", fresh.Status, fresh.Replicas, fresh.MemoryLimitMB, fresh.DeployCount, before.DeployCount)
			}
			deps, err := store.ListDeploymentsBySlug(slug)
			if err != nil {
				t.Fatal(err)
			}
			if len(deps) == 0 {
				t.Fatal("deployment history disappeared")
			}
			if deps[0].ID != candidate || deps[0].Status != db.DeploymentFailed || deps[0].FailureReason == "" {
				t.Errorf("unresolved promotion: %+v", deps[0])
			}
			rows, err := store.ListReplicas(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != before.Replicas {
				t.Errorf("replicas=%d expected %d", len(rows), before.Replicas)
			}
			for _, row := range rows {
				info, ok := mgr.GetReplica(slug, row.Index)
				if !ok || info.DeploymentID != previous.ID || row.DeploymentID == nil || *row.DeploymentID != previous.ID || row.Status != "running" {
					t.Errorf("replica %d does not belong to previous deployment", row.Index)
				}
			}
			if err := lifecycle.ReconcileInflightDeployments(store); err != nil {
				t.Fatal(err)
			}
			if blocked, err := store.AppCompatibilityQuarantined(app.ID); err != nil || blocked {
				t.Errorf("startup quarantine: %v %v", blocked, err)
			}
			if rec := request(); rec.Code != 200 {
				t.Fatalf("retry: %d %.150s", rec.Code, rec.Body.String())
			}
			promoted, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if code, served := proxyGenerationBody(srv, slug, ""); code != 200 || served != promoted.Version || promoted.ID != candidate || promoted.ID == previous.ID {
				t.Fatalf("retry: %d %.60q active=%d expected=%d", code, served, promoted.ID, candidate)
			}
		})
	}
}

func TestStopFirstPromotionFailurePreservesStoppedElasticPool(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	defer srv.Close()
	app := seedStoppedTestApp(t, store, "commit-stopped", "stopped", 1)
	if _, err := store.ApplyAppManifestSettings(db.ApplyAppManifestSettingsParams{
		AppID: app.ID, Slug: app.Slug, SetWorkerIsolation: true, WorkerIsolation: "grouped",
	}); err != nil {
		t.Fatal(err)
	}
	installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_stopped_commit", table: "deployments", event: "UPDATE", condition: "OLD.status='pending' AND NEW.status='succeeded'"})
	rec := deployManifest(t, srv, token, app.Slug, "[app.worker]\nisolation=\"multiplex\"\n")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "could not record") {
		t.Fatalf("expected promotion failure: %d %s", rec.Code, rec.Body)
	}
	fresh, err := store.GetAppByID(app.ID)
	if err != nil || fresh.Status != "stopped" || fresh.WorkerIsolation != "grouped" {
		t.Fatalf("sleeping state not restored: %+v %v", fresh, err)
	}
	if srv.proxy.PoolHasAny(app.Slug) {
		t.Fatal("stopped app can accept elastic traffic")
	}
}
