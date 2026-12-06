package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

func (s *Server) handleApproveDesktopCLI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if u.IsServiceAccount() || strings.TrimSpace(u.ManagedBy) != "" {
		writeError(w, http.StatusForbidden, "this account cannot create personal credentials")
		return
	}
	var req struct {
		TokenHash string `json:"token_hash"`
		Deny      bool   `json:"deny"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || !validSHA256Hex(req.TokenHash) {
		writeError(w, http.StatusBadRequest, "invalid desktop registration")
		return
	}
	hash := strings.ToLower(req.TokenHash)
	if req.Deny {
		port, err := s.store.DenyDesktopCLI(hash)
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "desktop registration expired or unavailable")
			return
		}
		if err != nil {
			writeInternal(w, r, "resolve desktop CLI", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"callback_url": fmt.Sprintf("http://127.0.0.1:%d/callback?error=access_denied&state=%s", port, hash)})
		return
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		writeInternal(w, r, "generate desktop handoff", err)
		return
	}
	code := hex.EncodeToString(secret[:])
	port, err := s.store.ApproveDesktopCLI(hash, auth.HashAPIKey(code), u.ID, u.TokenEpoch)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "desktop registration expired or unavailable")
		return
	}
	if err != nil {
		writeInternal(w, r, "approve desktop CLI", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"callback_url": fmt.Sprintf("http://127.0.0.1:%d/callback?code=%s&state=%s", port, code, hash)})
}

func (s *Server) handleCompleteDesktopCLI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	var req struct {
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || !strings.HasPrefix(req.Token, "shk_") || !validSHA256Hex(req.Token[4:]) || !validSHA256Hex(req.Code) {
		writeError(w, http.StatusBadRequest, "invalid handoff")
		return
	}
	expiresAt := time.Now().UTC().Add(cliConnectionExpiryDays * 24 * time.Hour)
	userID, name, createdAt, err := s.store.CompleteDesktopCLI(r.Context(), auth.HashAPIKey(req.Token), auth.HashAPIKey(req.Code), expiresAt)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "desktop handoff expired or unavailable")
		return
	}
	if errors.Is(err, db.ErrAPIKeyNameExists) {
		writeError(w, http.StatusConflict, "credential name already exists")
		return
	}
	if err != nil {
		writeInternal(w, r, "complete desktop CLI", err)
		return
	}
	s.logAuditEvent(r, db.AuditEventParams{UserID: &userID, Action: "connect_cli", ResourceType: "token", ResourceID: name, Detail: fmt.Sprintf("expires_in_days=%d", cliConnectionExpiryDays), IPAddress: s.ClientIP(r)})
	writeJSON(w, http.StatusCreated, approveCLIConnectResponse{Name: name, CreatedAt: createdAt, ExpiresAt: expiresAt})
}
