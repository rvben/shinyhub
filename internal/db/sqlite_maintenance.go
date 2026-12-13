package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
)

// WALCheckpoint reports the state of the write-ahead log after a checkpoint.
// A completed TRUNCATE checkpoint leaves nothing behind, so SQLite reports it
// as zero frames; the fields only carry information when the checkpoint was
// held back.
type WALCheckpoint struct {
	// Blocked means a reader or writer prevented truncation. SQLite can
	// still copy some frames, and the next maintenance pass tries again.
	Blocked bool
	// PendingFrames is the number of frames still waiting in the log to be
	// copied into the database file; 0 unless Blocked.
	PendingFrames int
}

// IsSQLiteFile reports whether the store is a file-backed SQLite database,
// the only backend with a write-ahead log and planner statistics that this
// process has to maintain itself.
func (s *Store) IsSQLiteFile() bool {
	return s.sqlitePath != ""
}

// CheckpointWAL copies the write-ahead log into the database file and
// truncates it when idle. Automatic checkpoints can leave space allocated
// for reuse. Stores without a WAL file (Postgres and in-memory SQLite)
// return the zero result.
func (s *Store) CheckpointWAL() (result WALCheckpoint, err error) {
	if !s.IsSQLiteFile() {
		return WALCheckpoint{}, nil
	}
	defer s.timed("CheckpointWAL")()

	// TRUNCATE can hold the writer lock while waiting for readers, starving
	// startup writes for their entire busy timeout. Give only this checkpoint
	// a zero timeout. The setting belongs to the physical connection.
	ctx := context.Background()
	conn, err := s.rawDB().Conn(ctx)
	if err != nil {
		return WALCheckpoint{}, fmt.Errorf("wal_checkpoint: acquire connection: %w", err)
	}
	defer conn.Close()
	var timeout int
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		return WALCheckpoint{}, fmt.Errorf("wal_checkpoint: read busy_timeout: %w", err)
	}
	defer func() {
		if _, restoreErr := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", timeout)); restoreErr != nil {
			// Never return a connection with a disabled timeout to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, fmt.Errorf("wal_checkpoint: restore busy_timeout: %w", restoreErr))
		}
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		return WALCheckpoint{}, fmt.Errorf("wal_checkpoint: disable busy_timeout: %w", err)
	}
	var busy, frames, copied int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied); err != nil {
		return WALCheckpoint{}, fmt.Errorf("wal_checkpoint: %w", err)
	}
	return WALCheckpoint{Blocked: busy != 0, PendingFrames: frames - copied}, nil
}

// Optimize refreshes the query planner's statistics for the tables the
// connection it runs on has queried and whose statistics are missing or stale.
// It is cheap enough to run on every maintenance pass and on Close, which is
// where SQLite recommends it for long-lived connections. Stores without a
// SQLite file are a no-op.
func (s *Store) Optimize() error {
	if !s.IsSQLiteFile() {
		return nil
	}
	defer s.timed("Optimize")()
	if _, err := s.rawDB().Exec("PRAGMA optimize"); err != nil {
		return fmt.Errorf("optimize: %w", err)
	}
	return nil
}
