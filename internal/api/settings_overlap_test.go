package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/deploy"
)

// Pause the request after authorization, while the client is still sending
// settings. Another operation can commit before the PATCH takes the app lock.
func pauseSettingsPatch(t *testing.T, srv *Server, token, slug, patch string) func() *httptest.ResponseRecorder {
	t.Helper()
	body := newStalledBody([]byte(patch))
	req := httptest.NewRequest(http.MethodPatch, "/api/apps/"+slug, body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	done := serveAsync(srv, req)
	resume := sync.OnceFunc(func() { close(body.resume) })
	select {
	case <-body.entered:
	case rec := <-done:
		t.Fatalf("PATCH returned before reading settings: %d %s", rec.Code, rec.Body)
	case <-time.After(5 * time.Second):
		resume()
		t.Fatal("PATCH did not start reading settings")
	}
	// If a handler takes the lock before reading its body, the intervening
	// operation cannot finish until the stalled request is released.
	deadline := time.AfterFunc(10*time.Second, resume)
	t.Cleanup(func() {
		deadline.Stop()
		resume()
	})
	return func() *httptest.ResponseRecorder {
		t.Helper()
		if !deadline.Stop() {
			t.Error("operation blocked behind an incomplete settings request")
		}
		resume()
		return awaitSettingsPatch(t, done)
	}
}

func awaitSettingsPatch(t *testing.T, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-done:
		return rec
	case <-time.After(5 * time.Second):
		t.Fatal("PATCH did not finish")
		return nil
	}
}

func TestPatchApp_PartialAutoscaleAfterDisconnectedDeployRetry(t *testing.T) {
	srv, store, token, mgr, _, runtime := buildManifestE2EServer(t, config.RuntimeConfig{})
	runtime.serveTraffic = true
	app := createGenerationTestApp(t, store, "scaler", 1, 16)
	defer mgr.Stop(app.Slug)
	defer srv.Close()
	finish := pauseSettingsPatch(t, srv, token, app.Slug, `{"autoscale":{"target":0.65}}`)
	const manifest = `[app]
replicas = 1
autoscale = { enabled = true, min_replicas = 1, max_replicas = 3, target = 0.8 }
`
	runDeploy := func(ctx context.Context) {
		t.Helper()
		body, contentType := buildMultiFileBundleUpload(t, map[string]string{
			"app.py":        "from shiny import App\n",
			"shinyhub.toml": manifest,
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/apps/scaler/deploy", body)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
		}
	}
	checkServing := func(target float64) {
		t.Helper()
		got, err := store.GetAppBySlug(app.Slug)
		if err != nil {
			t.Fatal(err)
		}
		if !got.AutoscaleEnabled || got.AutoscaleMinReplicas != 1 || got.AutoscaleMaxReplicas != 3 || got.AutoscaleTarget != target {
			t.Errorf("autoscale: enabled=%v range=%d..%d target=%g, want true 1..3 %g", got.AutoscaleEnabled, got.AutoscaleMinReplicas, got.AutoscaleMaxReplicas, got.AutoscaleTarget, target)
		}
		active, err := store.GetActiveDeploymentGeneration(app.ID)
		if err != nil {
			t.Fatal(err)
		}
		worker, ok := mgr.GetReplica(app.Slug, 0)
		if !ok || worker.DeploymentID != active.DeploymentID {
			t.Fatalf("worker=%+v, want serving deployment %d", worker, active.DeploymentID)
		}
		if code, version := proxyGenerationBody(srv, app.Slug, ""); code != http.StatusOK || version != worker.AppVersion {
			t.Errorf("served %d %q, want version %q", code, version, worker.AppVersion)
		}
	}

	// Disconnect during readiness, after the deployment has been admitted.
	// The caller retries without knowing the outcome of the first attempt.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error {
			cancel()
			return nil
		}
		return deploy.Run(p)
	})
	runDeploy(ctx)
	if ctx.Err() == nil {
		t.Fatal("deploy never reached the disconnect point")
	}
	checkServing(0.8)
	runDeploy(t.Context())
	checkServing(0.8)
	if patch := finish(); patch.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", patch.Code, patch.Body)
	}
	checkServing(0.65)
}

func TestPatchApp_DelayedResizeRespectsNewPlacement(t *testing.T) {
	srv, store, token := newManifestE2EServerCfg(t, config.RuntimeConfig{
		Tiers: []config.TierConfig{{Name: "local", Runtime: "native"}},
	})
	defer srv.Close()
	app := createGenerationTestApp(t, store, "placed", 1, 16)
	finish := pauseSettingsPatch(t, srv, token, app.Slug, `{"name":"late","replicas":5}`)
	patchResizeSettings(t, srv, app.Slug, map[string]any{"placement": map[string]int{"local": 2}})
	if rec := finish(); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "tier placement") {
		t.Errorf("replicas after placement: %d %.150s", rec.Code, rec.Body.String())
	}
	got, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.Replicas != 2 || got.PlacementMap()["local"] != 2 || got.Name != app.Name {
		t.Errorf("delayed resize changed app: name=%q replicas=%d placement=%s", got.Name, got.Replicas, got.ReplicaPlacement)
	}
}

func TestPatchApp_DelayedWarmSparesRespectNewWorkerLimit(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	defer srv.Close()
	app := createGenerationTestApp(t, store, "elastic", 1, 16)
	finish := pauseSettingsPatch(t, srv, token, app.Slug, `{"worker_warm_spares":3}`)
	patchResizeSettings(t, srv, app.Slug, map[string]any{"worker_isolation": "per_session", "worker_max_workers": 2})
	if rec := finish(); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "worker.max_workers") {
		t.Errorf("warm spares after isolation change: %d %.150s", rec.Code, rec.Body.String())
	}
	got, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkerMaxWorkers != 2 || got.WorkerWarmSpares != app.WorkerWarmSpares {
		t.Errorf("delayed warm spares changed app: max=%d spares=%d", got.WorkerMaxWorkers, got.WorkerWarmSpares)
	}
}

func TestPatchApp_DelayedPlacementHonorsRevokedDataAcknowledgment(t *testing.T) {
	srv, store, token := newManifestE2EServerCfg(t, config.RuntimeConfig{
		Tiers: []config.TierConfig{{Name: "local", Runtime: "native"}, {Name: "temporary", Runtime: "native"}},
	})
	defer srv.Close()
	srv.manager.RegisterRuntime("temporary", ephemeralFakeRuntime{newManifestFakeRuntime()})
	srv.cfg.Storage.AppDataDir = t.TempDir()
	app := createGenerationTestApp(t, store, "stateful", 1, 16)
	dir := filepath.Join(srv.cfg.Storage.AppDataDir, app.Slug)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.csv"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppEphemeralDataAck(app.ID, true); err != nil {
		t.Fatal(err)
	}

	release := sync.OnceFunc(srv.acquireDeployLock(app.Slug))
	defer release()
	req := httptest.NewRequest(http.MethodPatch, "/api/apps/"+app.Slug, strings.NewReader(`{"placement":{"temporary":1}}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	done := serveAsync(srv, req)
	waitForGoroutineIn(t, done, "(*Server).handlePatchApp", "(*Server).acquireDeployLock")
	if err := store.UpdateAppEphemeralDataAck(app.ID, false); err != nil {
		t.Fatal(err)
	}
	release()
	if rec := awaitSettingsPatch(t, done); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "no durable storage") {
		t.Errorf("placement after revocation: %d %.150s", rec.Code, rec.Body.String())
	}
	got, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.EphemeralDataAck || len(got.PlacementMap()) != 0 {
		t.Errorf("ack=%v placement=%s, want no acknowledgment or placement", got.EphemeralDataAck, got.ReplicaPlacement)
	}
}
