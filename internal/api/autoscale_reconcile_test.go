package api

import (
	"context"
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
	}, lister, s.proxy, s, s.store, s.store, nil)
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
		t.Errorf("missing scale-up event after partial recovery: found=%v err=%v", found, err)
	}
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
			s, app := newScaleTestServer(t, "demo", 2, &config.Config{
				Auth:    config.AuthConfig{Secret: "test-secret"},
				Runtime: config.RuntimeConfig{MaxReplicas: 8},
			})
			s.deployReplica = func(_ deploy.Params, index int) (*deploy.Result, error) {
				return &deploy.Result{Index: index, PID: 4210, Port: 9100, Provider: "native", Tier: "default"}, nil
			}
			s.proxy.SetPoolSize(app.Slug, 2)
			for i := range 2 {
				if err := s.proxy.RegisterReplica(app.Slug, i, "http://127.0.0.1:9000", nil, 0); err != nil {
					t.Fatal(err)
				}
			}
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
