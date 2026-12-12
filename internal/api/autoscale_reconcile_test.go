package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/autoscale"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// Run one complete scan through the controller, including its database clock,
// proxy, locked scaling primitives, persistence and audit log.
type autoscaleScan struct {
	*db.Store
	afterList func([]*db.App, error)
	done      context.CancelFunc
}

func (l *autoscaleScan) ListAutoscaleApps() ([]*db.App, error) {
	if l.afterList == nil {
		l.done()
		return nil, nil
	}
	apps, err := l.Store.ListAutoscaleApps()
	l.afterList(apps, err)
	l.afterList = nil
	return apps, err
}

func runAutoscaleScan(t *testing.T, s *Server, afterList func()) {
	t.Helper()
	runAutoscaleScanWithScaler(t, s, s, afterList)
}

func runAutoscaleScanWithScaler(t *testing.T, s *Server, scaler autoscale.Scaler, afterList func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lister := &autoscaleScan{Store: s.store, done: cancel}
	lister.afterList = func(apps []*db.App, err error) {
		if err != nil || len(apps) != 1 {
			t.Fatalf("expected one eligible app, got %d: %v", len(apps), err)
		}
		if afterList != nil {
			afterList()
		}
	}
	c := autoscale.New(autoscale.Config{
		ScanInterval: time.Millisecond, Cooldown: 3 * time.Minute, DrainGrace: 30 * time.Second,
		RejectWindow: 2 * time.Millisecond, DefaultTarget: 0.8, DefaultCap: 10, RuntimeMax: 8,
	}, lister, s.proxy, scaler, s.store, s.store, nil)
	c.Run(ctx)
	if ctx.Err() != context.Canceled {
		t.Fatal("autoscale scan timed out")
	}
}

func TestAutoscalePartialWarmRecovery(t *testing.T) {
	s, app, rt := newWarmExpandServer(t, "demo", 3, []int{1, 2}, nil)
	rt.failIndex = 1
	if err := s.store.SetAppAutoscale(db.SetAppAutoscaleParams{
		AppID: app.ID, Enabled: true, MinReplicas: 5, MaxReplicas: 5, Target: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	runAutoscaleScan(t, s, nil)
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || len(rows) != 3 || rows[1].Status != "crashed" || rows[2].Status != "running" {
		t.Fatalf("expected one failed boot and one restored slot: %+v, %v", rows, err)
	}
	got, err := s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastAutoscaleAt == 0 {
		t.Error("restored capacity did not start a cooldown")
	}
	ev, found, err := s.store.LatestAutoscaleEvent(app.Slug)
	if err != nil || !found || ev.Action != autoscale.ActionScaleUp {
		t.Fatalf("missing scale-up event after partial recovery: found=%v err=%v", found, err)
	}
	assertAutoscaleReplicaCounts(t, ev, 3, 5, 3)
}

func newAutoscaleScanPool(t *testing.T, replicas int) (*Server, *db.App) {
	t.Helper()
	s, app := newScaleTestServer(t, "demo", replicas, &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Runtime: config.RuntimeConfig{MaxReplicas: 8},
	})
	register := func(index int, deploymentID int64) error {
		return s.proxy.RegisterReplica(app.Slug, index, "http://127.0.0.1:9000", nil, deploymentID)
	}
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		result, err := recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4210 + index, Port: 9100 + index, Provider: "native", Tier: "default"})
		if err != nil {
			return nil, err
		}
		return result, register(index, p.DeploymentID)
	}
	s.proxy.SetPoolSize(app.Slug, replicas)
	for i := range replicas {
		if err := register(i, 0); err != nil {
			t.Fatal(err)
		}
	}
	return s, app
}

// Apply settings through the same HTTP handler the dashboard uses, after the
// controller reads the old policy and before it takes the operation lock.
func TestAutoscaleStaleDecision(t *testing.T) {
	for _, tc := range []struct {
		name          string
		minimum, want int
		disable       bool
	}{
		{"grow", 3, 3, false},
		{"disable before grow", 3, 2, true},
		{"shrink", 1, 1, false},
		{"disable before shrink", 1, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, app := newAutoscaleScanPool(t, 2)
			if err := s.store.SetAppAutoscale(db.SetAppAutoscaleParams{
				AppID: app.ID, Enabled: true, MinReplicas: tc.minimum, MaxReplicas: 4, Target: 0.8,
			}); err != nil {
				t.Fatal(err)
			}
			runAutoscaleScan(t, s, func() {
				if tc.disable {
					patchResizeSettings(t, s, app.Slug, map[string]any{"autoscale": map[string]any{"enabled": false}})
				}
			})
			got, err := s.store.GetAppBySlug(app.Slug)
			if err != nil {
				t.Fatal(err)
			}
			if got.AutoscaleEnabled == tc.disable {
				t.Fatalf("unexpected autoscale state: %v", got.AutoscaleEnabled)
			}
			rows, err := s.store.ListReplicas(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if slots := len(s.proxy.ReplicaSessionCounts(app.Slug)); got.Replicas != tc.want || len(rows) != tc.want || slots != tc.want {
				t.Errorf("replicas=%d, rows=%d, proxy slots=%d, want %d", got.Replicas, len(rows), slots, tc.want)
			}
			_, acted, err := s.store.LatestAutoscaleEvent(app.Slug)
			if err != nil || acted == tc.disable || (got.LastAutoscaleAt != 0) != acted {
				t.Errorf("audit event=%v cooldown=%d disabled=%v err=%v", acted, got.LastAutoscaleAt, tc.disable, err)
			}
		})
	}
}

// A delete followed by creation under the same slug must invalidate work
// queued for the original app, even if the new app also uses autoscaling.
func TestAutoscaleStaleDecisionAfterRecreation(t *testing.T) {
	s, app := newScaleTestServer(t, "demo", 2, &config.Config{})
	policy := db.SetAppAutoscaleParams{AppID: app.ID, Enabled: true, MinReplicas: 1, MaxReplicas: 4, Target: 0.8}
	if err := s.store.SetAppAutoscale(policy); err != nil {
		t.Fatal(err)
	}
	runAutoscaleScan(t, s, func() {
		if err := s.store.DeleteApp(app.Slug); err != nil {
			t.Fatal(err)
		}
		id, _, err := s.store.CreateAppWithID(db.CreateAppParams{Slug: app.Slug, Name: "Replacement", OwnerID: app.OwnerID, Access: "private"})
		if err != nil || id == app.ID {
			t.Fatalf("new identity: %d %v", id, err)
		}
		policy.AppID = id
		if err := s.store.SetAppAutoscale(policy); err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "running"}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpdateAppReplicas(id, 2); err != nil {
			t.Fatal(err)
		}
		s.proxy.SetPoolSize(app.Slug, 2)
		for i := range 2 {
			if err := s.store.UpsertReplica(db.UpsertReplicaParams{AppID: id, Index: i, Status: "running", DesiredState: "running", Tier: "default"}); err != nil {
				t.Fatal(err)
			}
			if err := s.proxy.RegisterReplica(app.Slug, i, "http://127.0.0.1:9000", nil, 0); err != nil {
				t.Fatal(err)
			}
		}
	})
	got, err := s.store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.Replicas != 2 || got.LastAutoscaleAt != 0 {
		t.Fatalf("stale decision changed replacement: replicas=%d cooldown=%d", got.Replicas, got.LastAutoscaleAt)
	}
	// The same low demand should shrink this pool on its own first scan.
	runAutoscaleScan(t, s, nil)
	got, err = s.store.GetAppBySlug(app.Slug)
	if err != nil || got.Replicas != 1 || got.LastAutoscaleAt == 0 {
		t.Fatalf("fresh scan did not shrink replacement: %+v, %v", got, err)
	}
}

// Interleave a settings request after the controller samples the proxy and
// before the selected operation acquires its lock, without racing a timer.
type beforeScaleStep struct {
	*Server
	before func()
}

func (s beforeScaleStep) ScaleUp(a *db.App) (int, error) {
	s.before()
	return s.Server.ScaleUp(a)
}

func (s beforeScaleStep) ScaleDown(a *db.App, grace time.Duration) (bool, error) {
	s.before()
	return s.Server.ScaleDown(a, grace)
}

// One active session at cap one calls for three replicas at target 0.4,
// two at 0.5 and one at 1. Change the inputs after the list query and
// require a fresh scan before acting on the new policy or pool size.
func TestAutoscaleChangedInputs(t *testing.T) {
	for _, tc := range []struct {
		name              string
		start             int
		target            float64
		patch             map[string]any
		afterPatch, fresh int
	}{
		{"raise target", 2, 0.4, map[string]any{"autoscale": map[string]any{"target": 1}}, 2, 1},
		{"lower target", 2, 1, map[string]any{"autoscale": map[string]any{"target": 0.4}}, 2, 3},
		{"raise cap", 2, 0.4, map[string]any{"max_sessions_per_replica": 10}, 2, 1},
		{"raise maximum", 2, 0.16, map[string]any{"autoscale": map[string]any{"max_replicas": 6}}, 2, 6},
		{"raise warm floor", 2, 0.4, map[string]any{"min_warm_replicas": 4}, 2, 4},
		{"manual growth", 2, 0.4, map[string]any{"replicas": 3}, 3, 3},
		{"manual shrink", 3, 0.5, map[string]any{"replicas": 2}, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, app := newAutoscaleScanPool(t, tc.start)
			patchResizeSettings(t, s, app.Slug, map[string]any{
				"max_sessions_per_replica": 1,
				"autoscale":                map[string]any{"enabled": true, "min_replicas": 1, "max_replicas": 5, "target": tc.target},
			})
			_, check := resizeSession(t, s, app.Slug, 0)
			assertPool := func(want int, acted bool) {
				t.Helper()
				check()
				got := autoscaleSnapshot(t, s, app.ID)
				rows, err := s.store.ListReplicas(app.ID)
				if err != nil {
					t.Fatal(err)
				}
				counts := s.proxy.ReplicaSessionCounts(app.Slug)
				if got.Replicas != want || len(rows) != want || len(counts) != want || counts[0] != 1 {
					t.Fatalf("want %d replicas with one session, got replicas=%d rows=%d sessions=%v", want, got.Replicas, len(rows), counts)
				}
				_, found, err := s.store.LatestAutoscaleEvent(app.Slug)
				if err != nil || found != acted || (got.LastAutoscaleAt != 0) != acted {
					t.Fatalf("want action=%v, got audit=%v cooldown=%d err=%v", acted, found, got.LastAutoscaleAt, err)
				}
			}
			steps := 0
			scaler := beforeScaleStep{s, func() {
				steps++
				if steps != 1 {
					t.Fatalf("queued growth continued after the settings change")
				}
				patchResizeSettings(t, s, app.Slug, tc.patch)
				waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
				assertPool(tc.afterPatch, false)
			}}
			runAutoscaleScanWithScaler(t, s, scaler, nil)
			if steps != 1 {
				t.Fatalf("expected one queued step, got %d", steps)
			}
			assertPool(tc.afterPatch, false)
			runAutoscaleScan(t, s, nil)
			assertPool(tc.fresh, tc.fresh != tc.afterPatch)
		})
	}
}

func assertAutoscaleReplicaCounts(t *testing.T, event db.AuditEvent, before, desired, after int) {
	t.Helper()
	var detail struct {
		From          int `json:"from"`
		To            int `json:"to"`
		ReplicasAfter int `json:"replicas_after"`
	}
	if err := json.Unmarshal([]byte(event.Detail), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.From != before || detail.To != desired || detail.ReplicasAfter != after {
		t.Fatalf("audit detail %s, want from=%d to=%d replicas_after=%d", event.Detail, before, desired, after)
	}
}

func TestAutoscaleAuditAfterOneDrain(t *testing.T) {
	s, app := newAutoscaleScanPool(t, 5)
	t.Cleanup(s.Close)
	victim := app.Replicas - 1
	startIdleWorker(t, s, app, victim)
	if err := s.store.SetAppAutoscale(db.SetAppAutoscaleParams{
		AppID: app.ID, Enabled: true, MinReplicas: 1, MaxReplicas: 8, Target: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	runAutoscaleScan(t, s, nil)
	if got := autoscaleSnapshot(t, s, app.ID); got.Replicas != 4 {
		t.Fatalf("replicas after one drain = %d, want 4", got.Replicas)
	}
	if _, ok := s.manager.GetReplica(app.Slug, victim); ok {
		t.Fatal("drained worker is still registered")
	}
	event, found, err := s.store.LatestAutoscaleEvent(app.Slug)
	if err != nil || !found || event.Action != autoscale.ActionScaleDown {
		t.Fatalf("expected scale-down event: found=%v err=%v", found, err)
	}
	assertAutoscaleReplicaCounts(t, event, 5, 1, 4)
}

func TestAutoscaleGrowthSteps(t *testing.T) {
	for _, tc := range []struct {
		name       string
		patch      map[string]any
		want       int
		autoscaled int
	}{
		{"uninterrupted", nil, 5, 5},
		{"lower minimum", map[string]any{"autoscale": map[string]any{"min_replicas": 1}}, 3, 3},
		{"manual resize", map[string]any{"replicas": 5}, 5, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, app := newAutoscaleScanPool(t, 2)
			patchResizeSettings(t, s, app.Slug, map[string]any{
				"autoscale": map[string]any{"enabled": true, "min_replicas": 5, "max_replicas": 8, "target": 0.8},
			})
			steps := 0
			scaler := beforeScaleStep{s, func() {
				steps++
				if steps == 2 && tc.patch != nil {
					patchResizeSettings(t, s, app.Slug, tc.patch)
					waitResize(t, func() bool { return !s.isRedeployInFlight(app.Slug) })
				}
			}}
			runAutoscaleScanWithScaler(t, s, scaler, nil)
			got := autoscaleSnapshot(t, s, app.ID)
			if steps < 2 || got.Replicas != tc.want || got.LastAutoscaleAt == 0 {
				t.Fatalf("steps=%d replicas=%d (want %d) cooldown=%d", steps, got.Replicas, tc.want, got.LastAutoscaleAt)
			}
			event, found, err := s.store.LatestAutoscaleEvent(app.Slug)
			if err != nil || !found || event.Action != autoscale.ActionScaleUp {
				t.Fatalf("expected scale-up event for committed step: found=%v err=%v", found, err)
			}
			assertAutoscaleReplicaCounts(t, event, 2, 5, tc.autoscaled)
		})
	}
}

// Restoring parked workers uses a step without increasing the configured
// size. A successful restoration must leave room to reach the minimum.
func TestAutoscaleGrowthAfterWarmRecovery(t *testing.T) {
	s, app, _ := newWarmExpandServer(t, "demo", 3, []int{1, 2}, nil)
	if err := s.store.SetAppAutoscale(db.SetAppAutoscaleParams{
		AppID: app.ID, Enabled: true, MinReplicas: 5, MaxReplicas: 5, Target: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	runAutoscaleScan(t, s, nil)
	got := autoscaleSnapshot(t, s, app.ID)
	rows, err := s.store.ListReplicas(app.ID)
	if err != nil || got.Replicas != 5 || len(rows) != 5 || got.LastAutoscaleAt == 0 {
		t.Fatalf("want five replicas before cooldown, got replicas=%d rows=%d cooldown=%d err=%v", got.Replicas, len(rows), got.LastAutoscaleAt, err)
	}
	for _, row := range rows {
		if row.Status != "running" || row.DesiredState != "running" {
			t.Fatalf("replica %d is %s/%s", row.Index, row.Status, row.DesiredState)
		}
	}
}
