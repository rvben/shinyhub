package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/db"
)

const (
	defaultWorkerJoinTokenTTL = time.Hour
	maxWorkerJoinTokenTTL     = 7 * 24 * time.Hour
)

// joinTokenDigest is what the database stores of a worker join token.
func joinTokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// createdWorkerJoinToken is the only response that carries the token itself.
type createdWorkerJoinToken struct {
	db.WorkerJoinToken
	Token string `json:"token"`
}

// handleListWorkerJoinTokens lists the one-use worker join tokens, without their
// secrets. Admin only.
func (s *Server) handleListWorkerJoinTokens(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	tokens, err := s.store.ListWorkerJoinTokens()
	if err != nil {
		writeInternal(w, r, "could not list worker join tokens", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": tokens})
}

// handleCreateWorkerJoinToken creates a token that lets one worker join one
// remote tier. Admin only, and only for a person: the token stops working when
// its creator is no longer an administrator, which says nothing about a service
// credential.
func (s *Server) handleCreateWorkerJoinToken(w http.ResponseWriter, r *http.Request) {
	user, ok := requireAdmin(w, r)
	if !ok {
		return
	}
	if user.IsServiceAccount() {
		writeError(w, http.StatusForbidden, "only people with the admin role can create worker join tokens")
		return
	}
	if s.workerReg == nil {
		writeError(w, http.StatusConflict, "worker hosting is disabled; set worker.enabled to let workers join")
		return
	}
	var req struct {
		Tier             string `json:"tier"`
		Name             string `json:"name"`
		ExpiresInSeconds *int64 `json:"expires_in_seconds"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !slices.Contains(s.cfg.Runtime.RemoteTiers(), req.Tier) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("tier %q is not a remote_docker tier of this server", req.Tier))
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if utf8.RuneCountInString(req.Name) > 64 || strings.ContainsAny(req.Name, "\r\n\t") {
		writeError(w, http.StatusBadRequest, "name must be at most 64 characters, without line breaks or tabs")
		return
	}
	ttl := defaultWorkerJoinTokenTTL
	if n := req.ExpiresInSeconds; n != nil {
		if *n < 1 || *n > int64(maxWorkerJoinTokenTTL/time.Second) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("expires_in_seconds must be between 1 and %d", int64(maxWorkerJoinTokenTTL/time.Second)))
			return
		}
		ttl = time.Duration(*n) * time.Second
	}
	var secret [32]byte
	var id [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		writeInternal(w, r, "could not create worker join token", err)
		return
	}
	if _, err := rand.Read(id[:]); err != nil {
		writeInternal(w, r, "could not create worker join token", err)
		return
	}
	token := hex.EncodeToString(secret[:])
	now := time.Now().UTC()
	created := db.WorkerJoinToken{
		ID: hex.EncodeToString(id[:]), Tier: req.Tier, Name: req.Name,
		CreatedBy: user.ID, CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
	if err := s.store.CreateWorkerJoinToken(created, joinTokenDigest(token)); err != nil {
		writeInternal(w, r, "could not create worker join token", err)
		return
	}
	s.logAuditEvent(r, db.AuditEventParams{
		UserID:       &user.ID,
		Action:       "create_worker_join_token",
		ResourceType: "worker_join_token",
		ResourceID:   created.ID,
		Detail: db.AuditDetail(map[string]any{
			"tier":       created.Tier,
			"name":       created.Name,
			"expires_at": created.ExpiresAt.Format(time.RFC3339),
		}),
		IPAddress: s.ClientIP(r),
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, createdWorkerJoinToken{WorkerJoinToken: created, Token: token})
}

// handleRevokeWorkerJoinToken removes an unused token. Admin only. A token that a
// worker already joined with is not found here: revoke the worker instead.
func (s *Server) handleRevokeWorkerJoinToken(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	token, err := s.store.RevokeWorkerJoinToken(chi.URLParam(r, "id"))
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no unused worker join token with this id; if a worker joined with it, revoke the worker")
		return
	}
	if err != nil {
		writeInternal(w, r, "could not revoke worker join token", err)
		return
	}
	s.logAuditEvent(r, db.AuditEventParams{
		UserID:       callerID(r),
		Action:       "revoke_worker_join_token",
		ResourceType: "worker_join_token",
		ResourceID:   token.ID,
		Detail:       db.AuditDetail(map[string]any{"tier": token.Tier, "name": token.Name}),
		IPAddress:    s.ClientIP(r),
	})
	w.WriteHeader(http.StatusNoContent)
}
