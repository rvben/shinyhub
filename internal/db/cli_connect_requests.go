package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CLIConnectRequestTTL bounds how long a registered `shinyhub connect`
// request stays approvable, matching the oauth_states nonce convention.
const CLIConnectRequestTTL = 600 * time.Second

// ErrCLIUserCodeExists is returned when a freshly generated user_code
// collides with another still-pending request. cli_connect_requests.user_code
// carries a UNIQUE index for exactly this reason: ConsumeCLIConnectRequest
// resolves a request by code alone, so an unenforced collision would let its
// DELETE ... RETURNING match two rows, approving one CLI as the wrong browser
// session while silently discarding the other's request. Callers should
// generate a new code and retry (see registerCLIConnectRequest in
// internal/api/auth.go).
var ErrCLIUserCodeExists = errors.New("cli connect user code already in use")

// CreateCLIConnectRequest registers a CLI's token hash and the human-typeable
// user_code the CLI is displaying, before any browser page is involved. The
// browser side later resolves a request only by the code a person typed in,
// never by anything the CLI put in a URL.
func (s *Store) CreateCLIConnectRequest(tokenHash, userCode, name string) error {
	// Keep the table bounded even when a terminal is closed before approval.
	// Cleanup is best-effort; registration itself still fails closed.
	s.db.Exec(`DELETE FROM cli_connect_requests WHERE created_at < ` + s.d.nowMinusSeconds(int(CLIConnectRequestTTL.Seconds()))) //nolint:errcheck
	_, err := s.db.Exec(
		`INSERT INTO cli_connect_requests (token_hash, user_code, name) VALUES (?, ?, ?)`,
		tokenHash, userCode, name,
	)
	if err != nil {
		// The table has two unique columns (token_hash is the primary key,
		// user_code carries its own unique index), so a generic
		// isUniqueViolation is not enough to know which one fired. Both
		// drivers name the offending column or index in the error text
		// (SQLite: "UNIQUE constraint failed: cli_connect_requests.user_code";
		// Postgres: the index name idx_cli_connect_requests_user_code_unique,
		// which we chose specifically so it is greppable here), so a substring
		// check is sufficient without a new dialect method.
		if s.d.isUniqueViolation(err) && strings.Contains(err.Error(), "user_code") {
			return ErrCLIUserCodeExists
		}
		return fmt.Errorf("create cli connect request: %w", err)
	}
	return nil
}

// CLIConnectRequestStatus reports what a waiting CLI should learn about its
// own token_hash, without ever revealing the user_code back to it (the code
// only ever needs to flow the other way: CLI screen to browser keyboard):
//
//   - "approved": an API key was minted for this hash (the browser side
//     resolved a matching pending request by user_code and consumed it).
//   - "pending": a registration exists and has not expired.
//   - "expired": a registration exists but is past CLIConnectRequestTTL. The
//     row itself is left for the existing lazy-cleanup convention rather
//     than deleted here, so a concurrent status poll and consume attempt see
//     a consistent view.
//   - "not_found": no registration exists for this hash at all. This is also
//     what an old CLI binary sees forever, since it never calls the register
//     endpoint before polling; it surfaces as a clear "unknown status" error
//     on the CLI side rather than any approval succeeding.
func (s *Store) CLIConnectRequestStatus(tokenHash string) (string, error) {
	approved, err := s.APIKeyHashExists(tokenHash)
	if err != nil {
		return "", err
	}
	if approved {
		return "approved", nil
	}

	var pendingCount int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM cli_connect_requests WHERE token_hash = ? AND created_at >= `+s.d.nowMinusSeconds(int(CLIConnectRequestTTL.Seconds())),
		tokenHash,
	).Scan(&pendingCount); err != nil {
		return "", fmt.Errorf("check pending cli connect request: %w", err)
	}
	if pendingCount > 0 {
		return "pending", nil
	}

	var totalCount int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM cli_connect_requests WHERE token_hash = ?`,
		tokenHash,
	).Scan(&totalCount); err != nil {
		return "", fmt.Errorf("check cli connect request: %w", err)
	}
	if totalCount > 0 {
		return "expired", nil
	}
	return "not_found", nil
}

// ConsumeCLIConnectRequest atomically validates and deletes a pending request
// by the code a signed-in person typed into the browser, returning the
// token_hash and name the CLI registered. A wrong code, an already-consumed
// code, and an expired code all fail identically with ErrNotFound: which one
// occurred is not a distinction worth leaking to the approving browser.
func (s *Store) ConsumeCLIConnectRequest(userCode string) (tokenHash, name string, err error) {
	row := s.db.QueryRow(
		`DELETE FROM cli_connect_requests
		 WHERE user_code = ? AND callback_port IS NULL AND created_at >= `+s.d.nowMinusSeconds(int(CLIConnectRequestTTL.Seconds()))+`
		 RETURNING token_hash, name`,
		userCode,
	)
	if scanErr := row.Scan(&tokenHash, &name); scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return "", "", ErrNotFound
		}
		return "", "", fmt.Errorf("consume cli connect request: %w", scanErr)
	}
	return tokenHash, name, nil
}

// RegisterDesktopCLI reserves the local key hash without issuing a human pairing code.
// The sentinel is outside the typed-code alphabet, including on an older server.
func (s *Store) RegisterDesktopCLI(tokenHash, name string, port int) error {
	_, err := s.db.Exec(`DELETE FROM cli_connect_requests WHERE created_at < ` + s.d.nowMinusSeconds(int(CLIConnectRequestTTL.Seconds())))
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO cli_connect_requests(token_hash,user_code,name,callback_port) VALUES(?,?,?,?)`, tokenHash, "desktop:"+tokenHash, name, port)
	return err
}

// desktopPendingCondition applies to both consent and cancellation. Device-code
// requests and desktop requests that already received a handoff are ineligible.
func (s *Store) desktopPendingCondition() string {
	return `token_hash = ? AND callback_port IS NOT NULL AND handoff_hash IS NULL
  AND created_at >= ` + s.d.nowMinusSeconds(int(CLIConnectRequestTTL.Seconds()))
}

// DenyDesktopCLI consumes an unapproved request and returns its cancellation port.
func (s *Store) DenyDesktopCLI(tokenHash string) (int, error) {
	var port int
	err := s.db.QueryRow(`DELETE FROM cli_connect_requests WHERE `+s.desktopPendingCondition()+` RETURNING callback_port`, tokenHash).Scan(&port)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return port, err
}

// ApproveDesktopCLI binds one browser handoff to this user and registration.
// The browser receives the plaintext code, while the database retains its hash.
func (s *Store) ApproveDesktopCLI(tokenHash, codeHash string, userID, epoch int64) (int, error) {
	var port int
	err := s.db.QueryRow(`UPDATE cli_connect_requests
     SET handoff_hash = ?, handoff_user = ?, handoff_epoch = ?, handoff_until = `+s.d.nowEpoch()+` + 60
     WHERE `+s.desktopPendingCondition()+` RETURNING callback_port`,
		codeHash, userID, epoch, tokenHash).Scan(&port)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return port, err
}

// CompleteDesktopCLI consumes both proofs and creates a personal key in the
// same transaction. The originating account must still be eligible at redemption.
func (s *Store) CompleteDesktopCLI(ctx context.Context, tokenHash, codeHash string, expiresAt time.Time) (int64, string, time.Time, error) {
	var userID int64
	err := s.db.QueryRow(`SELECT handoff_user FROM cli_connect_requests WHERE token_hash=? AND handoff_hash=?`, tokenHash, codeHash).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return 0, "", time.Time{}, err
	}
	tx, err := s.d.beginWrite(ctx, s.db.real, userID)
	if err != nil {
		return 0, "", time.Time{}, err
	}
	defer tx.Rollback()
	var name string
	err = tx.QueryRowContext(ctx, `DELETE FROM cli_connect_requests
    WHERE token_hash = ? AND handoff_hash = ? AND handoff_user = ?
      AND handoff_until > `+s.d.nowEpoch()+`
      AND created_at >= `+s.d.nowMinusSeconds(int(CLIConnectRequestTTL.Seconds()))+`
      AND EXISTS (
       SELECT 1 FROM users WHERE users.id = handoff_user AND users.token_epoch = handoff_epoch
        AND users.principal_type = 'human' AND users.managed_by = ''
      )
    RETURNING name`, tokenHash, codeHash, userID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return 0, "", time.Time{}, err
	}
	_, createdAt, err := insertAPIKey(ctx, tx, CreateAPIKeyParams{UserID: userID, KeyHash: tokenHash, Name: name, ExpiresAt: &expiresAt})
	if err != nil {
		return 0, "", time.Time{}, err
	}
	if err = tx.Commit(); err != nil {
		return 0, "", time.Time{}, err
	}
	return userID, name, createdAt, nil
}
