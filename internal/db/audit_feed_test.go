package db_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func TestAuditFeedRetentionCheckpoint(t *testing.T) {
	store := openTestStore(t)
	var zero int64
	for _, name := range []string{"first", "second", "third"} {
		store.LogAuditEvent(db.AuditEventParams{Action: name})
	}
	events, next, more, err := store.AuditFeed(t.Context(), nil, 2)
	if err != nil || !more || len(events) != 2 || events[0].Action != "first" || events[1].Action != "second" || events[1].ID != next {
		t.Fatalf("first page %v %v %v %v", events, next, more, err)
	}
	events, last, more, err := store.AuditFeed(t.Context(), &next, 2)
	if err != nil || more || len(events) != 1 || events[0].Action != "third" || events[0].ID != last {
		t.Fatalf("second page %v %v %v %v", events, last, more, err)
	}
	if _, err := store.DB().Exec("UPDATE audit_events SET created_at='2000-01-01 00:00:00'"); err != nil {
		t.Fatal(err)
	}
	if n, err := store.PruneAuditEvents(time.Hour); n != 3 || err != nil {
		t.Fatalf("pruned %d: %v", n, err)
	}
	if _, _, _, err := store.AuditFeed(t.Context(), &zero, 5); !errors.Is(err, db.ErrAuditCursorExpired) {
		t.Fatalf("expired cursor: %v", err)
	}
	events, resume, _, err := store.AuditFeed(t.Context(), nil, 5)
	if err != nil || len(events) != 0 || resume != last {
		t.Fatalf("empty checkpoint %v %v %v", events, resume, err)
	}
	store.LogAuditEvent(db.AuditEventParams{Action: "new"})
	events, _, _, err = store.AuditFeed(t.Context(), &resume, 5)
	if err != nil || len(events) != 1 || events[0].Action != "new" {
		t.Fatalf("resume after prune %v %v", events, err)
	}
}

func TestPostgresAuditFeedCommitOrder(t *testing.T) {
	store, dsn := dbtest.NewPostgres(t)
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec("INSERT INTO audit_events(action) VALUES ('early')"); err != nil {
		t.Fatal(err)
	}
	store.LogAuditEvent(db.AuditEventParams{Action: "late"})
	if _, _, _, err := store.AuditFeed(t.Context(), nil, 1); !errors.Is(err, db.ErrAuditFeedBusy) {
		t.Fatalf("advanced past a pending insert: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got, _, _, err := store.AuditFeed(t.Context(), nil, 2)
	if err != nil || len(got) != 2 || got[0].Action != "early" || got[1].Action != "late" {
		t.Fatalf("committed rows %v: %v", got, err)
	}
}

func TestAuditFeedAndPublisherPolicySurviveBackendImport(t *testing.T) {
	target, _ := dbtest.NewPostgres(t)
	file := t.TempDir() + "/source.db"
	dbtest.WriteSQLiteFile(t, file)
	src, err := db.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SetTrustedPublisherRequired(t.Context(), "sales", true, db.AuditEventParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.DB().Exec("UPDATE audit_events SET created_at='2000-01-01 00:00:00'"); err != nil {
		t.Fatal(err)
	}
	_, cursor, _, err := src.AuditFeed(t.Context(), nil, 1)
	if err != nil || cursor == 0 {
		t.Fatalf("original cursor %d %v", cursor, err)
	}
	if n, err := src.PruneAuditEvents(time.Hour); err != nil || n != 1 {
		t.Fatalf("prune %d: %v", n, err)
	}
	if _, err := target.ImportFrom(src); err != nil {
		t.Fatal(err)
	}
	required, err := target.TrustedPublisherRequired(t.Context(), "sales")
	if err != nil || !required {
		t.Fatalf("imported protection %v: %v", required, err)
	}
	if err := target.SetTrustedPublisherRequired(t.Context(), "sales", false, db.AuditEventParams{}); err != nil {
		t.Fatal(err)
	}
	events, next, _, err := target.AuditFeed(t.Context(), &cursor, 1)
	if err != nil || len(events) != 1 || events[0].Action != "publisher_policy.set" || next <= cursor {
		t.Fatalf("imported cursor %v %v: %v", events, next, err)
	}
}
