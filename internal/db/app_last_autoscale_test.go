package db_test

import (
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/dbtest"
)

// TestNowEpoch exercises the DB-clock epoch source the autoscale cooldown uses,
// on both backends (the SQLite strftime and the Postgres extract(epoch...) forms).
func TestNowEpoch(t *testing.T) {
	s := dbtest.New(t)
	got, err := s.NowEpoch()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if got < now-120 || got > now+120 {
		t.Fatalf("NowEpoch = %d, want within 120s of local %d", got, now)
	}
}

func TestAppLastAutoscaleAt_RoundTrip(t *testing.T) {
	s := dbtest.New(t)
	owner := mustCreateUser(t, s, "owner", "developer")
	app := mustCreateApp(t, s, "demo", owner.ID)

	got, err := s.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	if got.LastAutoscaleAt != 0 {
		t.Fatalf("default last_autoscale_at = %d, want 0", got.LastAutoscaleAt)
	}

	before, err := s.NowEpoch()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkAppAutoscaled(app.ID); err != nil {
		t.Fatal(err)
	}
	after, err := s.NowEpoch()
	if err != nil {
		t.Fatal(err)
	}
	got, err = s.GetAppBySlug("demo")
	if err != nil {
		t.Fatal(err)
	}
	if got.LastAutoscaleAt < before || got.LastAutoscaleAt > after {
		t.Fatalf("last_autoscale_at = %d, want DB time in [%d, %d]", got.LastAutoscaleAt, before, after)
	}
}

func TestCooldownDoesNotFollowReusedSlug(t *testing.T) {
	s := dbtest.New(t)
	owner := mustCreateUser(t, s, "owner", "developer")
	previous := mustCreateApp(t, s, "demo", owner.ID)
	mustDeleteApp(t, s, previous.Slug)
	replacement := mustCreateApp(t, s, "demo", owner.ID)
	if replacement.ID == previous.ID {
		t.Fatal("expected a new app identity")
	}
	if err := s.MarkAppAutoscaled(previous.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAppBySlug(replacement.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastAutoscaleAt != 0 {
		t.Fatalf("replacement app inherited a cooldown from the deleted app: %d", got.LastAutoscaleAt)
	}
}
