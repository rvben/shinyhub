package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// WorkerJoinToken lets one machine join one tier as a worker, once. Only the
// digest of the token itself is stored.
type WorkerJoinToken struct {
	ID        string    `json:"id"`
	Tier      string    `json:"tier"`
	Name      string    `json:"name"`
	CreatedBy int64     `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// UsedAt is nil until a worker joins with the token.
	UsedAt *time.Time `json:"used_at"`
	// NodeID is the worker that joined with the token; empty while it is unused.
	NodeID string `json:"node_id,omitempty"`
}

// WorkerJoinClaim is what a joining worker presents to use a one-use token.
type WorkerJoinClaim struct {
	TokenHash string // digest of the token
	KeyHash   string // digest of the public key the worker wants certified
}

// WorkerRegistration is the outcome of registering a worker.
type WorkerRegistration struct {
	Worker Worker
	// JoinTokenID is the one-use token the worker joined with; empty when it
	// joined with the shared token.
	JoinTokenID string
	// Repeated reports that this worker had already joined with this token, so
	// the request got the node it created the first time.
	Repeated bool
}

// ErrWorkerJoinRefused is returned when a one-use token does not let the worker
// join: it is unknown, expired, for another tier, used by another worker, or
// its creator is not an administrator.
var ErrWorkerJoinRefused = errors.New("worker join token refused")

// CreateWorkerJoinToken stores a token under its digest and removes tokens that
// have expired.
func (s *Store) CreateWorkerJoinToken(t WorkerJoinToken, tokenHash string) error {
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fmt.Errorf("create worker join token: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM worker_join_tokens WHERE expires_at <= ?`, time.Now().UTC()); err != nil {
		return fmt.Errorf("remove expired worker join tokens: %w", err)
	}
	if _, err := tx.Exec(`
		INSERT INTO worker_join_tokens (id, token_hash, tier, name, created_by, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.ID, tokenHash, t.Tier, t.Name, t.CreatedBy, t.CreatedAt.UTC(), t.ExpiresAt.UTC()); err != nil {
		return fmt.Errorf("create worker join token: %w", err)
	}
	return tx.Commit()
}

// ListWorkerJoinTokens returns the stored tokens, newest first. Used and expired
// tokens stay listed until a token is created after their expiry.
func (s *Store) ListWorkerJoinTokens() ([]WorkerJoinToken, error) {
	rows, err := s.db.Query(`
		SELECT id, tier, name, created_by, created_at, expires_at, used_at, node_id
		FROM worker_join_tokens ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("list worker join tokens: %w", err)
	}
	defer rows.Close()
	out := []WorkerJoinToken{}
	for rows.Next() {
		var t WorkerJoinToken
		var used sql.NullTime
		if err := rows.Scan(&t.ID, &t.Tier, &t.Name, &t.CreatedBy, &t.CreatedAt, &t.ExpiresAt, &used, &t.NodeID); err != nil {
			return nil, fmt.Errorf("list worker join tokens: %w", err)
		}
		if used.Valid {
			t.UsedAt = &used.Time
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeWorkerJoinToken removes an unused token and returns what it was, or
// ErrNotFound when there is none. A used token is not removed: it lets nobody
// else in, and its row says which worker used it.
func (s *Store) RevokeWorkerJoinToken(id string) (WorkerJoinToken, error) {
	var t WorkerJoinToken
	err := s.db.QueryRow(`
		DELETE FROM worker_join_tokens WHERE id = ? AND used_at IS NULL
		RETURNING id, tier, name, created_by, created_at, expires_at`, id).
		Scan(&t.ID, &t.Tier, &t.Name, &t.CreatedBy, &t.CreatedAt, &t.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkerJoinToken{}, ErrNotFound
	}
	if err != nil {
		return WorkerJoinToken{}, fmt.Errorf("revoke worker join token %q: %w", id, err)
	}
	return t, nil
}

// RegisterWorker records a worker that joins and marks down any other worker
// that is up at the same tier and address. With a claim it also uses up the
// one-use token, in the same transaction: a token is used if and only if its
// worker exists, and of two workers that present one token at the same time
// only one gets in.
//
// A worker whose answer was lost asks again with the same token and key. It gets
// the node it already has, as long as the token has not expired and the node is
// not revoked. Its details are updated only until its first heartbeat; after
// that the row describes a worker that is running.
func (s *Store) RegisterWorker(w Worker, claim *WorkerJoinClaim) (WorkerRegistration, error) {
	fail := func(err error) (WorkerRegistration, error) {
		return WorkerRegistration{}, fmt.Errorf("register worker: %w", err)
	}
	tx, err := s.d.beginWrite(context.Background(), s.rawDB(), 0)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()

	var reg WorkerRegistration
	write := true
	if claim != nil {
		tokenID, nodeID, err := claimWorkerJoinToken(tx, w, *claim)
		if err != nil {
			return fail(err)
		}
		reg.JoinTokenID = tokenID
		if nodeID != w.NodeID {
			node, err := scanWorker(tx.QueryRow(selectWorker+` WHERE node_id = ?`, nodeID))
			if errors.Is(err, ErrNotFound) || (err == nil && node.Revoked()) {
				return fail(ErrWorkerJoinRefused)
			}
			if err != nil {
				return fail(err)
			}
			reg.Repeated = true
			w.NodeID = nodeID
			// The first heartbeat records the certificate the worker uses. The
			// status does not tell, because a worker that stays silent after
			// it joined is marked down.
			write = node.Fingerprint == ""
		}
	}
	if write {
		if err := s.upsertWorker(tx.Exec, w); err != nil {
			return fail(err)
		}
		if err := supersedeTierAddrWorkers(tx.Exec, w.Tier, w.AdvertiseAddr, w.NodeID); err != nil {
			return fail(err)
		}
	}
	stored, err := scanWorker(tx.QueryRow(selectWorker+` WHERE node_id = ?`, w.NodeID))
	if err != nil {
		return fail(err)
	}
	reg.Worker = *stored
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return reg, nil
}

// claimWorkerJoinToken uses up the claimed token for w and returns its id with
// w's node id. When w's key already used the token it returns the node id of
// that first join instead.
func claimWorkerJoinToken(tx writeTx, w Worker, claim WorkerJoinClaim) (tokenID, nodeID string, err error) {
	now := time.Now().UTC()
	err = tx.QueryRow(`
		UPDATE worker_join_tokens SET used_at = ?, node_id = ?, key_hash = ?
		WHERE token_hash = ? AND tier = ? AND used_at IS NULL AND expires_at > ?
		  AND EXISTS (SELECT 1 FROM users WHERE users.id = worker_join_tokens.created_by
		              AND users.role = 'admin' AND users.principal_type = 'human')
		RETURNING id`,
		now, w.NodeID, claim.KeyHash, claim.TokenHash, w.Tier, now).Scan(&tokenID)
	if err == nil {
		return tokenID, w.NodeID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	err = tx.QueryRow(`
		SELECT id, node_id FROM worker_join_tokens
		WHERE token_hash = ? AND tier = ? AND key_hash = ? AND used_at IS NOT NULL AND expires_at > ?`,
		claim.TokenHash, w.Tier, claim.KeyHash, now).Scan(&tokenID, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrWorkerJoinRefused
	}
	return tokenID, nodeID, err
}
