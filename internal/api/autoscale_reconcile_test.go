package api

import (
	"context"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/autoscale"
	"github.com/rvben/shinyhub/internal/db"
)

// Run one complete scan through the controller, including its database clock,
// proxy, locked scaling primitives, persistence and audit log.
type autoscaleScan struct {
	*db.Store
	afterList func()
	done      context.CancelFunc
}

func (l *autoscaleScan) ListAutoscaleApps() ([]*db.App, error) {
	if l.afterList == nil {
		l.done()
		return nil, nil
	}
	apps, err := l.Store.ListAutoscaleApps()
	l.afterList()
	l.afterList = nil
	return apps, err
}

func runAutoscaleScan(t *testing.T, s *Server, afterList func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lister := &autoscaleScan{Store: s.store, afterList: afterList, done: cancel}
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
	runAutoscaleScan(t, s, func() {})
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
