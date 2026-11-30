package db

import (
	"context"
	"errors"
)

var (
	ErrAuditFeedBusy      = errors.New("audit table is busy; retry the same cursor")
	ErrAuditCursorExpired = errors.New("audit retention has passed this cursor")
	ErrAuditSequence      = errors.New("audit feed requires a PostgreSQL audit ID sequence with CACHE 1")
)

// AuditFeed reads retained events in durable cursor order. A nil cursor starts
// at the beginning of retained history. Checkpoints refer to one database.
func (s *Store) AuditFeed(ctx context.Context, after *int64, limit int) ([]AuditEvent, int64, bool, error) {
	if limit < 1 || limit > 500 {
		return nil, 0, false, errors.New("invalid audit page size")
	}
	tx, err := s.beginAuditFeedRead(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	defer tx.Rollback() //nolint:errcheck
	if s.IsPostgres() {
		var cache int64
		if err := tx.QueryRowContext(ctx, "SELECT seqcache FROM pg_catalog.pg_sequence WHERE seqrelid = pg_get_serial_sequence('audit_events', 'id')::regclass").Scan(&cache); err != nil {
			return nil, 0, false, err
		}
		if cache != 1 {
			return nil, 0, false, ErrAuditSequence
		}
	}
	var cursor int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(through_id),0) FROM audit_retention").Scan(&cursor); err != nil {
		return nil, 0, false, err
	}
	if after != nil {
		if *after < cursor {
			return nil, 0, false, ErrAuditCursorExpired
		}
		cursor = *after
	}
	rows, err := tx.QueryContext(ctx, auditEventSelect+" WHERE ae.id > ? ORDER BY ae.id LIMIT ?", cursor, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	events, err := scanAuditEvents(rows)
	if err != nil {
		return nil, 0, false, err
	}
	more := len(events) > limit
	if more {
		events = events[:limit]
	}
	if len(events) > 0 {
		cursor = events[len(events)-1].ID
	}
	return events, cursor, more, tx.Commit()
}
