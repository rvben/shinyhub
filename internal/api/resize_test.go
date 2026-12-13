package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

func patchResizeSettings(t *testing.T, s *Server, slug string, settings map[string]any) {
	t.Helper()
	body, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.IssueJWT(1, "bob", "admin", s.cfg.Auth.Secret)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/api/apps/"+slug, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH: %d %s", rec.Code, rec.Body.String())
	}
}

func waitResize(t *testing.T, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !predicate() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for resize")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Exercise a real upgraded connection through the production reverse proxy.
// The backend echoes tunnel bytes so each check proves the same connection
// remains usable, rather than merely checking the stored replica count.
func resizeSession(t *testing.T, s *Server, slug string, index int, elastic ...bool) (net.Conn, func()) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
	}))
	t.Cleanup(backend.Close)
	deploymentID := s.proxy.ReplicaDeploymentID(slug, index)
	var registerErr error
	if len(elastic) > 0 && elastic[0] {
		registerErr = s.proxy.RegisterElasticWorker(slug, index, backend.URL, nil, deploymentID)
	} else {
		registerErr = s.proxy.RegisterReplica(slug, index, backend.URL, nil, deploymentID)
	}
	if registerErr != nil {
		t.Fatal(registerErr)
	}
	front := httptest.NewServer(s.proxy)
	t.Cleanup(front.Close)
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, err = fmt.Fprintf(conn, "GET /app/%s/ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nCookie: shinyhub_rep_%s=%d.%d\r\n\r\n", slug, slug, index, deploymentID)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: response=%v, error=%v", resp, err)
	}
	check := func() {
		t.Helper()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		// An unmasked server-style text frame is sufficient for the transparent
		// tunnel fixture; no application protocol is implemented here.
		frame := []byte{0x81, 2, 'o', 'k'}
		if _, err := conn.Write(frame); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(frame))
		if _, err := io.ReadFull(reader, got); err != nil || !bytes.Equal(got, frame) {
			t.Fatalf("existing session lost: got=%v, error=%v", got, err)
		}
	}
	check()
	return conn, check
}

func TestPatchReplicaGrowthAndCapPreserveLiveSession(t *testing.T) {
	const slug = "live-grow"
	s, app := newScaleTestServer(t, slug, 1, &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Runtime: config.RuntimeConfig{MaxReplicas: 8},
	})
	s.proxy.SetPoolSize(slug, 1)
	_, check := resizeSession(t, s, slug, 0)
	old, err := s.manager.Start(process.StartParams{
		Slug: slug, Index: 0, Dir: t.TempDir(), Command: []string{"sleep", "30"}, Port: 19300,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.manager.Stop(slug) })
	booted := make(chan int, 4)
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		stored, err := s.store.GetAppBySlug(slug)
		if err != nil || stored.Replicas != 3 {
			return nil, fmt.Errorf("requested size overwritten: app=%v err=%v", stored, err)
		}
		booted <- index
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4242 + index, Port: 19300 + index})
	}
	patchResizeSettings(t, s, slug, map[string]any{"replicas": 3, "max_sessions_per_replica": 20})
	waitResize(t, func() bool { return !s.isRedeployInFlight(slug) })
	for _, want := range []int{1, 2} {
		select {
		case got := <-booted:
			if got != want {
				t.Fatalf("booted index %d, want %d", got, want)
			}
		default:
			t.Fatalf("missing additional replica %d", want)
		}
	}
	if err := syscall.Kill(old.PID, 0); err != nil {
		t.Fatalf("existing process stopped: %v", err)
	}
	if got := s.proxy.ReplicaSessionCounts(slug); len(got) != 3 || got[0] != 1 {
		t.Fatalf("session/pool lost: %v", got)
	}
	check()
	patchResizeSettings(t, s, slug, map[string]any{"max_sessions_per_replica": 1})
	check()
	if s.isRedeployInFlight(slug) {
		t.Fatal("cap-only edit restarted the pool")
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 3 || rows[0].PID == nil || *rows[0].PID != scaleFixturePIDBase {
		t.Fatalf("existing replica row replaced: %v %v", rows, err)
	}
}

func TestPatchReplicaShrinkDrainsOnlyRemovedSessions(t *testing.T) {
	const slug = "live-shrink"
	s, app := newScaleTestServer(t, slug, 3, &config.Config{
		Auth:   config.AuthConfig{Secret: "test-secret"},
		Server: config.ServerConfig{DrainTimeout: 2 * time.Second},
	})
	s.proxy.SetPoolSize(slug, 3)
	_, checkSurvivor := resizeSession(t, s, slug, 0)
	victim, checkVictim := resizeSession(t, s, slug, 2)
	patchResizeSettings(t, s, slug, map[string]any{"replicas": 1})
	waitResize(t, func() bool { return s.proxy.IsDraining(slug, 2) })
	waitResize(t, func() bool {
		rows, err := s.store.ListReplicas(app.ID)
		return err == nil && len(rows) == 3 && rows[2].DesiredState == "draining"
	})
	checkSurvivor()
	checkVictim()
	if got := s.proxy.ReplicaSessionCounts(slug); len(got) != 3 || got[2] != 1 {
		t.Fatalf("removed session was not allowed to drain: %v", got)
	}
	_ = victim.Close()
	waitResize(t, func() bool { return !s.isRedeployInFlight(slug) })
	checkSurvivor()
	if got := s.proxy.ReplicaSessionCounts(slug); len(got) != 1 || got[0] != 1 {
		t.Fatalf("surviving session/pool lost: %v", got)
	}
}

func TestPatchReplicaShrinkRespectsExistingDrainSessions(t *testing.T) {
	s, store, token, mgr, _, _ := buildManifestE2EServer(t, config.RuntimeConfig{MaxReplicas: 8})
	app := createGenerationTestApp(t, store, "live-drain", 2, 16)
	t.Cleanup(func() { s.Close(); _ = mgr.Stop(app.Slug) })
	if rec := deployBareGeneration(t, s, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	// An interrupted autoscale drain can leave a routable worker inside the
	// old target. A new manual shrink must still honor its active sessions.
	if err := store.SetReplicaDesiredState(app.ID, 1, "draining"); err != nil {
		t.Fatal(err)
	}
	victim, check := resizeSession(t, s, app.Slug, 1)
	patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 1})
	waitResize(t, func() bool { return s.proxy.IsDraining(app.Slug, 1) || !s.isRedeployInFlight(app.Slug) })
	if !s.proxy.IsDraining(app.Slug, 1) {
		t.Fatal("resize skipped the drain deadline for a routed worker")
	}
	check()
	_ = victim.Close()
	waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	if _, ok := mgr.GetReplica(app.Slug, 1); ok || len(s.proxy.ReplicaSessionCounts(app.Slug)) != 1 {
		t.Fatal("worker remained after its session finished")
	}
}

func TestScaleDownRejectsStaleDrain(t *testing.T) {
	s, app := newScaleTestServer(t, "stale-drain", 2, &config.Config{})
	defer s.Close()
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.proxy.SetPoolSize(app.Slug, 2)
	// A queued manual shrink holds an old target after the user restores two slots.
	app.Replicas = 1
	if changed, err := s.scaleDownLocked(app, rows, 1, 0, false); changed || err == nil {
		t.Fatalf("drained stale target: changed=%v err=%v", changed, err)
	}
	got, err := s.store.ListReplicas(app.ID)
	if err != nil || len(got) != 2 || got[1].Status != "running" || got[1].DesiredState != "running" || s.proxy.IsDraining(app.Slug, 1) {
		t.Fatalf("stale drain touched worker: rows=%+v err=%v", got, err)
	}
}

func TestPatchReplicaShrinkRequiresDrainIntent(t *testing.T) {
	for _, mode := range []string{"manual", "autoscale"} {
		t.Run(mode, func(t *testing.T) {
			s, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{MaxReplicas: 8})
			rt.serveTraffic = true
			app := createGenerationTestApp(t, store, "drain-intent", 2, 16)
			t.Cleanup(func() { s.Close(); _ = mgr.Stop(app.Slug) })
			if rec := deployBareGeneration(t, s, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
				t.Fatal(rec.Body.String())
			}
			if mode == "autoscale" {
				app = enablePoolAutoscale(t, s, app.ID)
			}
			victim, ok := mgr.GetReplica(app.Slug, 1)
			if !ok {
				t.Fatal("missing second worker")
			}
			allow := installDBFailureTrigger(t, store, dbFailureTrigger{
				name: "reject_drain", table: "replicas", event: "UPDATE", condition: "OLD.idx = 1 AND NEW.desired_state = 'draining'",
			})
			shrink := func() (bool, string) {
				t.Helper()
				if mode == "autoscale" {
					changed, err := s.ScaleDown(app, 0)
					if err != nil {
						return changed, err.Error()
					}
					return changed, ""
				}
				patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 1})
				waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
				saved := liveSettingsApp(t, s, app.Slug).App
				if saved.Replicas != 1 || saved.LastRedeploy == nil {
					t.Fatal("missing saved target or outcome")
				}
				if saved.LastRedeploy.Outcome == db.RedeployFailed && saved.ResizeRetrySeq != saved.LastRedeploy.Seq {
					t.Fatal("failed resize lost its retry")
				}
				return saved.LastRedeploy.Outcome == db.RedeployCompleted, saved.LastError
			}
			changed, reason := shrink()
			if changed || !strings.Contains(reason, "injected checkpoint failure") {
				t.Errorf("unrecorded drain: changed=%v reason=%q", changed, reason)
			}
			if worker, ok := mgr.GetReplica(app.Slug, 1); !ok || worker.PID != victim.PID || s.proxy.IsDraining(app.Slug, 1) || s.proxy.ReplicaTargetURL(app.Slug, 1) != victim.EndpointURL {
				t.Fatal("failed drain removed the serving worker or its route")
			}
			if mode == "autoscale" && autoscaleSnapshot(t, s, app.ID).Replicas != 2 {
				t.Fatal("autoscale changed the target on failure")
			}
			allow()
			if changed, reason = shrink(); !changed || reason != "" {
				t.Fatalf("retry: changed=%v reason=%q", changed, reason)
			}
			if _, ok := mgr.GetReplica(app.Slug, 1); ok || len(s.proxy.ReplicaSessionCounts(app.Slug)) != 1 {
				t.Fatal("retry left extra worker")
			}
		})
	}
}

func failedManualShrink(t *testing.T, blockRepair bool) (*Server, *db.App, *process.ProcessInfo, func()) {
	t.Helper()
	s, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{MaxReplicas: 8})
	rt.serveTraffic = true
	app := createGenerationTestApp(t, store, "shrink-retry", 2, 16)
	t.Cleanup(func() { s.Close(); _ = mgr.Stop(app.Slug) })
	if rec := deployBareGeneration(t, s, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
	}
	survivor, ok := mgr.GetReplica(app.Slug, 0)
	if !ok {
		t.Fatal("missing surviving worker")
	}
	removeFault := installDBFailureTrigger(t, store, dbFailureTrigger{
		name: "reject_shrink", table: "replicas", event: "DELETE", condition: "OLD.idx = 1",
	})
	var allowRepair func()
	if blockRepair {
		allowRepair = installDBFailureTrigger(t, store, dbFailureTrigger{
			name: "reject_repair", table: "replicas", event: "UPDATE", condition: "OLD.idx = 1 AND NEW.pid IS NULL",
		})
	}
	patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 1})
	waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	removeFault()
	failed, err := store.GetAppByID(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Replicas != 1 || failed.Status != "degraded" || !strings.Contains(failed.LastError, "injected checkpoint failure") {
		t.Fatalf("expected rejected deletion with saved target: %+v", failed)
	}
	if _, ok := mgr.GetReplica(app.Slug, 1); ok || len(s.proxy.ReplicaSessionCounts(app.Slug)) != 1 {
		t.Fatal("removed worker still registered")
	}
	if blockRepair {
		if !strings.Contains(failed.LastError, "record stopped replica") {
			t.Fatalf("expected rejected stop record: %s", failed.LastError)
		}
		return s, failed, survivor, allowRepair
	}
	rows, err := store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows after failed removal: %d, err=%v", len(rows), err)
	}
	if r := rows[1]; r.Status != "stopped" || r.DesiredState != "draining" || r.PID != nil || r.Port != nil || r.EndpointURL != "" || r.WorkerID != "" {
		t.Errorf("stopped replica still advertises a runtime: %+v", r)
	}
	return s, failed, survivor, allowRepair
}

func TestPatchReplicaShrinkRetriesAfterWatcherPass(t *testing.T) {
	s, failed, survivor, _ := failedManualShrink(t, false)
	watcher := lifecycle.NewStandalone(lifecycle.Config{RestartMaxAttempts: 5}, s.manager, s.proxy, s.store, nil)
	watcher.SetTryAppOperation(s.TryAcquireAppOperation)
	watcher.RunOnce()
	patchResizeSettings(t, s, failed.Slug, map[string]any{"replicas": 1})
	waitResize(t, func() bool { return !s.isRedeployInFlight(failed.Slug) })
	retried, err := s.store.GetAppByID(failed.ID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.store.ListReplicas(failed.ID)
	if err != nil || len(rows) != 1 || rows[0].Index != 0 || retried.Status != "running" || retried.LastError != "" {
		t.Fatalf("retry: rows=%d err=%v status=%s error=%q seq=%d -> %d", len(rows), err, retried.Status, retried.LastError, failed.RedeploySeqLaunched, retried.RedeploySeqLaunched)
	}
	wantOutcome(t, retried.LastRedeploy, failed.RedeploySeqLaunched+1, db.RedeployCompleted, "")
	if worker, ok := s.manager.GetReplica(failed.Slug, 0); !ok || worker.PID != survivor.PID {
		t.Fatal("resize replaced the surviving worker")
	}
	if status, body := proxyGenerationBody(s, failed.Slug, ""); status != http.StatusOK || body != survivor.AppVersion {
		t.Fatalf("surviving worker: %d %q, want %q", status, body, survivor.AppVersion)
	}
}

func TestRetryResizeOnlyReconcilesCurrentFailedTarget(t *testing.T) {
	s, app, survivor, _ := failedManualShrink(t, false)
	token, err := auth.IssueJWT(1, "admin", "admin", s.cfg.Auth.Secret)
	if err != nil {
		t.Fatal(err)
	}
	url := "/api/apps/" + app.Slug
	call := func(method, path, body, revision string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if revision != "" {
			req.Header.Set(hdrIfResourceRevision, revision)
		}
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	var detail struct {
		App struct {
			Retry  int64  `json:"resize_retry_seq"`
			Status string `json:"status"`
		} `json:"app"`
		Revision string `json:"resource_revision"`
	}
	read := func(want int64) {
		t.Helper()
		if err := json.Unmarshal(call("GET", url, "", "", 200).Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		var list struct {
			Items []db.App `json:"items"`
		}
		var batch struct {
			Metrics map[string]metricsResponse `json:"metrics"`
		}
		if err := json.Unmarshal(call("GET", "/api/apps", "", "", 200).Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(call("GET", "/api/apps/metrics?slugs="+app.Slug, "", "", 200).Body.Bytes(), &batch); err != nil {
			t.Fatal(err)
		}
		metrics, ok := batch.Metrics[app.Slug]
		if len(list.Items) != 1 || !ok || list.Items[0].ResizeRetrySeq != want || metrics.ResizeRetrySeq != want ||
			detail.App.Retry != want || detail.App.Status != "running" {
			t.Fatalf("want retry sequence %d alongside live availability on list, metrics and detail, got %+v", want, detail.App)
		}
	}
	read(app.RedeploySeqLaunched)
	body := fmt.Sprintf(`{"retry_resize_seq":%d}`, detail.App.Retry)
	call("PATCH", url, body, "", 400)
	call("PATCH", url, body, "stale", 409)
	call("PATCH", url, `{"retry_resize_seq":99}`, detail.Revision, 409)
	call("PATCH", url, fmt.Sprintf(`{"retry_resize_seq":%d,"replicas":3}`, detail.App.Retry), detail.Revision, 400)
	call("PATCH", url, body, detail.Revision, 200)
	waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	read(0)
	call("PATCH", url, body, detail.Revision, 409)
	after := liveSettingsApp(t, s, app.Slug).App
	wantOutcome(t, after.LastRedeploy, app.RedeploySeqLaunched+1, db.RedeployCompleted, "")
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].PID == nil || *rows[0].PID != survivor.PID || after.Replicas != 1 {
		t.Fatalf("unexpected pool after retry: replicas=%d rows=%d err=%v", after.Replicas, len(rows), err)
	}
}

func TestPatchReplicaShrinkReversedAfterDeleteFailure(t *testing.T) {
	s, app, survivor, _ := failedManualShrink(t, false)
	reverseFailedShrink(t, s, app, survivor)
}

func TestPatchReplicaShrinkReversedBeforeRepair(t *testing.T) {
	s, app, survivor, allowRepair := failedManualShrink(t, true)
	allowRepair()
	reverseFailedShrink(t, s, app, survivor)
}

func reverseFailedShrink(t *testing.T, s *Server, app *db.App, survivor *process.ProcessInfo) {
	t.Helper()
	patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 2})
	waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	for i := range 2 {
		worker, ok := s.manager.GetReplica(app.Slug, i)
		if !ok || worker.Status != process.StatusRunning || (i == 0 && worker.PID != survivor.PID) || s.proxy.ReplicaTargetURL(app.Slug, i) == "" {
			t.Fatalf("slot %d did not recover: %+v", i, worker)
		}
	}
	state := liveSettingsApp(t, s, app.Slug)
	wantOutcome(t, state.App.LastRedeploy, app.RedeploySeqLaunched+1, db.RedeployCompleted, "")
}

func TestPatchReplicaShrinkRetryAfterCompletedRoll(t *testing.T) {
	s, app := newAutoscaleScanPool(t, 2)
	defer s.Close()
	dep, err := s.store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := seedClaimedActivation(t, s.store, app)
	// With no managed process, shrink checks the recorded PID and process
	// group on the host. Keep the synthetic identity from newScaleTestServer.
	if err := s.persistActivationReplica(app, dep, &deploy.Result{Index: 1, PID: scaleFixturePIDBase + 1, Port: 9001, Provider: "native", Tier: "default"}, a); err != nil {
		t.Fatal(err)
	}
	if err := s.store.FinishScheduleActivation(a.ID, "succeeded", "", time.Now(), true); err != nil {
		t.Fatal(err)
	}
	allowDelete := installDBFailureTrigger(t, s.store, dbFailureTrigger{name: "reject_shrink", table: "replicas", event: "DELETE", condition: "OLD.idx=1"})
	shrink := func() {
		patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 1})
		waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	}
	shrink()
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected both slots after the failed delete: rows=%d err=%v", len(rows), err)
	}
	if slot := rows[1]; !slot.PendingRemoval() || slot.ActivationID == nil || *slot.ActivationID != a.ID {
		t.Fatalf("expected a stopped slot from activation %d: %+v", a.ID, *slot)
	}
	allowDelete()
	shrink()
	state := liveSettingsApp(t, s, app.Slug).App
	rows, err = s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || state.LastRedeploy.Outcome != db.RedeployCompleted {
		t.Fatalf("retired roll slot not removed: rows=%d err=%v outcome=%+v", len(rows), err, state.LastRedeploy)
	}
}

type shrinkInventory struct {
	process.Runtime
	survivor process.InventoryItem
	err      error
	done     chan struct{}
}

func (rt *shrinkInventory) Inventory(context.Context) ([]process.InventoryItem, error) {
	return []process.InventoryItem{rt.survivor}, rt.err
}

func (rt *shrinkInventory) Wait(ctx context.Context, h process.RunHandle) error {
	if h.PID != 0 {
		return rt.Runtime.Wait(ctx, h)
	}
	<-rt.done
	return nil
}

func restartInterruptedShrink(t *testing.T, unreachable bool) (*Server, *db.App, *shrinkInventory) {
	t.Helper()
	s, app, survivor, allowRepair := failedManualShrink(t, true)
	s.Close()
	allowRepair()
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 || rows[1].Status != "running" || rows[1].DesiredState != "draining" || rows[1].WorkerID == "" {
		t.Fatalf("expected a stale worker identity after shutdown: rows=%v err=%v", rows, err)
	}
	// The restarted manager learns which workers survived from inventory.
	rt := &shrinkInventory{Runtime: s.manager.RuntimeForTier(survivor.Tier), done: make(chan struct{}), survivor: process.InventoryItem{
		Running: true, WorkerID: survivor.WorkerID, URL: survivor.EndpointURL, ContainerID: "survivor",
		Labels: map[string]string{process.LabelSlug: app.Slug, process.LabelReplicaIndex: "0", process.LabelDeploymentID: strconv.FormatInt(survivor.DeploymentID, 10)},
	}}
	t.Cleanup(func() { close(rt.done) })
	if unreachable {
		rt.err = &process.PartialInventoryError{Workers: []string{rows[1].WorkerID}}
	}
	mgr := process.NewManager(t.TempDir(), rt)
	px := proxy.New()
	inputs, err := lifecycle.PrepareRecovery(s.store)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.RecoverProcesses(s.store, mgr, px, 32, false, "multiplex", nil, inputs)
	if worker, ok := mgr.GetReplica(app.Slug, 0); !ok || worker.WorkerID != survivor.WorkerID ||
		px.ReplicaTargetURL(app.Slug, 0) != survivor.EndpointURL || len(px.ReplicaSessionCounts(app.Slug)) != 1 {
		t.Fatal("surviving worker lost its route")
	}
	restarted := NewStandalone(s.cfg, s.store, mgr, px)
	t.Cleanup(restarted.Close)
	return restarted, app, rt
}

func TestPatchReplicaShrinkRequiresOwnerConfirmation(t *testing.T) {
	s, app := newScaleTestServer(t, "unadopted", 2, &config.Config{Auth: config.AuthConfig{Secret: "test-secret"}})
	defer s.Close()
	dep, err := s.store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: 1, DeploymentID: &dep.ID, Status: "running", DesiredState: "running",
		Tier: "default", Provider: "remote_docker", WorkerID: "owner",
	}); err != nil {
		t.Fatal(err)
	}
	rt := &shrinkInventory{Runtime: s.manager.RuntimeForTier("default"), err: &process.PartialInventoryError{Workers: []string{"owner"}}}
	restarted := NewStandalone(s.cfg, s.store, process.NewManager(t.TempDir(), rt), proxy.New())
	defer restarted.Close()
	shrink := func() []*db.Replica {
		t.Helper()
		patchResizeSettings(t, restarted, app.Slug, map[string]any{"replicas": 1})
		waitResize(t, func() bool { return !restarted.isRedeployInFlight(app.Slug) })
		rows, err := s.store.ListReplicas(app.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if rows := shrink(); len(rows) != 2 || rows[1].WorkerID != "owner" || rows[1].DesiredState != "draining" {
		t.Fatal("lost worker identity while the owner was unreachable")
	}
	rt.err = nil
	if rows := shrink(); len(rows) != 1 || rows[0].Index != 0 {
		t.Fatal("retry after inventory confirmed removal did not finish")
	}
}

func TestPatchReplicaShrinkRestartBeforeRepair(t *testing.T) {
	s, app, rt := restartInterruptedShrink(t, false)
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].WorkerID != rt.survivor.WorkerID {
		t.Fatalf("startup retained a retired replica: rows=%d err=%v", len(rows), err)
	}
}

func TestPatchReplicaShrinkReverseAfterInterruptedRecovery(t *testing.T) {
	s, app, rt := restartInterruptedShrink(t, true)
	patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 2})
	waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	failed := liveSettingsApp(t, s, app.Slug).App
	if failed.LastRedeploy.Outcome != db.RedeployFailed || failed.ResizeRetrySeq == 0 {
		t.Fatalf("unreachable slot counted as capacity: outcome=%s retry=%d", failed.LastRedeploy.Outcome, failed.ResizeRetrySeq)
	}
	rt.err = nil
	t.Cleanup(func() { _ = s.manager.StopReplica(app.Slug, 1) })
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		if index != 1 {
			return nil, fmt.Errorf("unexpected boot of slot %d", index)
		}
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
		return deploy.RunReplica(p, index)
	}
	patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 2})
	waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	state := liveSettingsApp(t, s, app.Slug).App
	if w, ok := s.manager.GetReplica(app.Slug, 1); !ok || s.proxy.ReplicaTargetURL(app.Slug, 1) == "" ||
		s.proxy.ReplicaTargetURL(app.Slug, 0) != rt.survivor.URL || state.LastRedeploy.Outcome != db.RedeployCompleted {
		t.Fatalf("reverse did not replace missing slot: worker=%+v outcome=%+v", w, state.LastRedeploy)
	}
}

func TestPatchReplicaShrinkRecoveryAfterDeleteFailure(t *testing.T) {
	s, app, _, _ := failedManualShrink(t, false)
	// No process survives the restart. Keep simulated PIDs out of native recovery.
	if err := s.manager.Stop(app.Slug); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Status: "crashed", DesiredState: "running"}); err != nil {
		t.Fatal(err)
	}
	inputs, err := lifecycle.PrepareRecovery(s.store)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.RecoverProcesses(s.store, process.NewManager(t.TempDir(), process.NewNativeRuntime()), proxy.New(), 32, false, "multiplex", nil, inputs)
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].Index != 0 {
		t.Fatalf("startup retained a retired replica: rows=%d err=%v", len(rows), err)
	}
}

func TestPatchReplicaFailedGrowthKeepsCapacityAndRetries(t *testing.T) {
	const slug = "grow-retry"
	s, app := newScaleTestServer(t, slug, 1, &config.Config{
		Auth: config.AuthConfig{Secret: "test-secret"},
	})
	s.proxy.SetPoolSize(slug, 1)
	_, check := resizeSession(t, s, slug, 0)
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		if index == 2 {
			return nil, fmt.Errorf("startup failed")
		}
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4242 + index, Port: 19400 + index})
	}
	patchResizeSettings(t, s, slug, map[string]any{"replicas": 3})
	waitResize(t, func() bool { return !s.isRedeployInFlight(slug) })
	stored, _ := s.store.GetAppBySlug(slug)
	if stored.Replicas != 3 || stored.Status != "degraded" || stored.LastError == "" {
		t.Fatalf("failure not reported with requested size intact: %+v", stored)
	}
	wantOutcome(t, stored.LastRedeploy, stored.RedeploySeqLaunched, db.RedeployFailed, stored.LastError)
	failedSeq := stored.RedeploySeqLaunched
	if got := liveSettingsApp(t, s, slug).App.ResizeRetrySeq; got != failedSeq {
		t.Fatalf("partially grown pool offers retry %d, want %d", got, failedSeq)
	}
	rows, _ := s.store.ListReplicas(app.ID)
	if len(rows) != 2 || len(s.proxy.ReplicaSessionCounts(slug)) != 2 {
		t.Fatal("partial growth did not retain existing capacity")
	}
	check()
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4242 + index, Port: 19400 + index})
	}
	patchResizeSettings(t, s, slug, map[string]any{"replicas": 3})
	waitResize(t, func() bool { return !s.isRedeployInFlight(slug) })
	stored, _ = s.store.GetAppBySlug(slug)
	if stored.Status != "running" || stored.LastError != "" || len(s.proxy.ReplicaSessionCounts(slug)) != 3 {
		t.Fatalf("retry failed to converge: %+v", stored)
	}
	// Re-sending the unchanged count to a degraded app arms its own seq.
	if stored.RedeploySeqLaunched != failedSeq+1 {
		t.Fatalf("repair armed seq %d, want %d", stored.RedeploySeqLaunched, failedSeq+1)
	}
	wantOutcome(t, stored.LastRedeploy, stored.RedeploySeqLaunched, db.RedeployCompleted, "")
	check()
}

func TestResizeQueuedAfterStopDoesNotBoot(t *testing.T) {
	s, _ := newScaleTestServer(t, "stopped-resize", 1, &config.Config{})
	if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "stopped-resize", Status: "stopped"}); err != nil {
		t.Fatal(err)
	}
	s.deployReplica = func(deploy.Params, int) (*deploy.Result, error) {
		t.Error("queued resize resurrected a stopped app")
		return nil, fmt.Errorf("unexpected boot")
	}
	seq := armResizeSeq(t, s.store, "stopped-resize")
	s.markRedeployInFlight("stopped-resize")
	s.redeployApp("stopped-resize", seq)
	if s.isRedeployInFlight("stopped-resize") {
		t.Fatal("queued resize left in-flight marker set")
	}
	stored, err := s.store.GetAppBySlug("stopped-resize")
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, stored.LastRedeploy, seq, db.RedeploySkipped, "not_running")
}

func TestAutoscaleDefersUnconvergedManualResize(t *testing.T) {
	s, app := newAutoscalePool(t, "queued-resize", 3, &config.Config{})
	assertDeferred := func() {
		t.Helper()
		if size, err := s.ScaleUp(app); err != nil || size != 0 {
			t.Fatalf("autoscale grew an unconverged pool: size=%v err=%v", size, err)
		}
		if changed, err := s.ScaleDown(app, 0); err != nil || changed {
			t.Fatalf("autoscale shrank an unconverged pool: changed=%v err=%v", changed, err)
		}
		stored, _ := s.store.GetAppBySlug(app.Slug)
		if stored.Replicas != 3 {
			t.Fatal("autoscale overwrote the manual target")
		}
	}
	s.markRedeployInFlight(app.Slug)
	assertDeferred()
	s.clearRedeployInFlight(app.Slug)
	// A failed resize can leave fewer rows than the requested size. Do not
	// append beyond the requested size and leave a hole at the failed index.
	if err := s.store.DeleteReplica(app.ID, 2); err != nil {
		t.Fatal(err)
	}
	assertDeferred()
}

func TestResizeRestoresWarmSlotsBeforeAdding(t *testing.T) {
	s, app, rt := newWarmExpandServer(t, "warm-resize", 3, []int{1, 2}, nil)
	s.proxy.SetPoolSize(app.Slug, 3)
	if err := s.store.UpdateAppReplicas(app.ID, 4); err != nil {
		t.Fatal(err)
	}
	seq := armResizeSeq(t, s.store, app.Slug)
	s.markRedeployInFlight(app.Slug)
	s.redeployApp(app.Slug, seq)
	if booted := rt.boosted(); len(booted) != 3 {
		t.Fatalf("expected warm slots 1, 2 and new slot 3 to start, got %v", booted)
	}
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 4 {
		t.Fatalf("pool did not converge: rows=%v err=%v", rows, err)
	}
	for _, row := range rows {
		if row.Status != "running" || row.DesiredState != "running" {
			t.Fatalf("slot not restored: %+v", row)
		}
	}
	stored, err := s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, stored.LastRedeploy, seq, db.RedeployCompleted, "")
}

func TestPatchCombinedReplicaAndResourceChangePrunesStoppedSlots(t *testing.T) {
	s, app := newScaleTestServer(t, "combined-resize", 3, &config.Config{
		Auth: config.AuthConfig{Secret: "test-secret"},
	})
	s.deployRun = func(deploy.Params) (*deploy.PoolResult, error) {
		rows, err := s.store.ListReplicas(app.ID)
		if err != nil || len(rows) != 1 {
			return nil, fmt.Errorf("stopped trailing slots not pruned: rows=%v err=%v", rows, err)
		}
		return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 4242, Port: 19500}}}, nil
	}
	patchResizeSettings(t, s, app.Slug, map[string]any{"replicas": 1, "cpu_quota_percent": 150})
	waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 1 || rows[0].PID == nil || *rows[0].PID != 4242 {
		t.Fatalf("combined edit did not apply the structural restart: rows=%v err=%v", rows, err)
	}
}

// A replica-only seq resizes the live pool and never cycles it.
func TestRedeployResizeSeqDoesNotCyclePool(t *testing.T) {
	s, app := newScaleTestServer(t, "resize-only", 2, &config.Config{})
	s.proxy.SetPoolSize(app.Slug, 1)
	s.deployRun = func(deploy.Params) (*deploy.PoolResult, error) {
		t.Error("a replica-only seq cycled the whole pool")
		return nil, fmt.Errorf("unexpected cycle")
	}
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4242 + index, Port: 19700 + index, Provider: "native", Tier: "default"})
	}
	if err := s.store.DeleteReplica(app.ID, 1); err != nil {
		t.Fatal(err)
	}
	seq := armResizeSeq(t, s.store, app.Slug)
	s.markRedeployInFlight(app.Slug)
	s.redeployApp(app.Slug, seq)
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("resize did not grow the pool: rows=%v err=%v", rows, err)
	}
	stored, err := s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, stored.LastRedeploy, seq, db.RedeployCompleted, "")
}

// A structural seq superseded by a newer replica-only seq before either was
// served still gets its full cycle: the newer seq's claimant serves both.
func TestRedeploySupersededFullSeqStillCycles(t *testing.T) {
	s, app := newScaleTestServer(t, "full-then-resize", 1, &config.Config{})
	cycles := 0
	s.deployRun = func(p deploy.Params) (*deploy.PoolResult, error) {
		cycles++
		return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 4242, Port: 19600}}}, nil
	}
	full := armRedeploySeq(t, s.store, app.Slug)
	resize := armResizeSeq(t, s.store, app.Slug)
	s.markRedeployInFlight(app.Slug)
	s.redeployApp(app.Slug, full)
	if cycles != 0 {
		t.Fatal("the superseded seq was served")
	}
	s.markRedeployInFlight(app.Slug)
	s.redeployApp(app.Slug, resize)
	if cycles != 1 {
		t.Fatalf("pool cycles = %d, want 1: the superseded structural change was dropped", cycles)
	}
	stored, err := s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, stored.LastRedeploy, resize, db.RedeployCompleted, "")

	// With the structural seq served, the next replica-only seq resizes.
	next := armResizeSeq(t, s.store, app.Slug)
	s.markRedeployInFlight(app.Slug)
	s.redeployApp(app.Slug, next)
	if cycles != 1 {
		t.Fatalf("pool cycles = %d after a replica-only seq, want 1", cycles)
	}
}

// A structural seq whose pool cycle failed left the pool on the old settings,
// so the next replica-only seq cycles the pool instead of resizing it and
// reporting success.
func TestRedeployFailedFullSeqCyclesOnNextSeq(t *testing.T) {
	s, app := newScaleTestServer(t, "failed-full", 1, &config.Config{})
	cycles := 0
	fail := true
	s.deployRun = func(p deploy.Params) (*deploy.PoolResult, error) {
		cycles++
		if fail {
			return nil, fmt.Errorf("image pull failed")
		}
		return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 4242, Port: 19600}}}, nil
	}
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4300 + index, Port: 19650 + index, Provider: "native", Tier: "default"})
	}
	full := armRedeploySeq(t, s.store, app.Slug)
	s.markRedeployInFlight(app.Slug)
	s.redeployApp(app.Slug, full)
	stored, err := s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastRedeploy == nil || stored.LastRedeploy.Outcome != db.RedeployFailed {
		t.Fatalf("structural seq outcome = %+v, want failed", stored.LastRedeploy)
	}

	fail = false
	if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	resize := armResizeSeq(t, s.store, app.Slug)
	s.markRedeployInFlight(app.Slug)
	s.redeployApp(app.Slug, resize)
	if cycles != 2 {
		t.Fatalf("pool cycles = %d, want 2: the replica-only seq resized a pool still on the old settings", cycles)
	}
	stored, err = s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, stored.LastRedeploy, resize, db.RedeployCompleted, "")
}

// A replica-only seq left owed by a process that died is relaunched and served
// as a resize.
func TestRelaunchServesOwedResizeSeq(t *testing.T) {
	s, app := newScaleTestServer(t, "owed-resize", 2, &config.Config{})
	s.proxy.SetPoolSize(app.Slug, 1)
	s.deployRun = func(deploy.Params) (*deploy.PoolResult, error) {
		t.Error("an owed replica-only seq cycled the whole pool")
		return nil, fmt.Errorf("unexpected cycle")
	}
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4242 + index, Port: 19700 + index, Provider: "native", Tier: "default"})
	}
	if err := s.store.DeleteReplica(app.ID, 1); err != nil {
		t.Fatal(err)
	}
	seq := armResizeSeq(t, s.store, app.Slug)
	s.RelaunchOwedRedeploys()
	waitResize(t, func() bool {
		stored, err := s.store.GetAppBySlug(app.Slug)
		return err == nil && stored.LastRedeploy != nil
	})
	stored, err := s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, stored.LastRedeploy, seq, db.RedeployCompleted, "")
	if rows, err := s.store.ListReplicas(app.ID); err != nil || len(rows) != 2 {
		t.Fatalf("owed resize did not grow the pool: rows=%v err=%v", rows, err)
	}
}
