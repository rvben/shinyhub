package api

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/slug"
)

func requirePublisherPolicyAdmin(w http.ResponseWriter, r *http.Request) (*auth.ContextUser, bool) {
	u, ok := requireAdmin(w, r)
	if !ok {
		return nil, false
	}
	if u.IsServiceAccount() || u.HasAppScopeRestriction() {
		writeError(w, 403, "publisher policy requires a human administrator")
		return nil, false
	}
	return u, true
}

func (s *Server) handlePublisherPolicy(w http.ResponseWriter, r *http.Request) {
	u, ok := requirePublisherPolicyAdmin(w, r)
	if !ok {
		return
	}
	appSlug := chi.URLParam(r, "slug")
	if !slug.Valid(appSlug) {
		writeError(w, 400, "invalid app slug")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		required, err := s.store.TrustedPublisherRequired(r.Context(), appSlug)
		if err != nil {
			writeInternal(w, r, "read publisher policy", err)
			return
		}
		writeJSON(w, 200, map[string]bool{"required": required})
		return
	}
	var data struct {
		Required *bool `json:"required"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&data) != nil || data.Required == nil || dec.Decode(&struct{}{}) != io.EOF {
		writeError(w, 400, "expected a required boolean")
		return
	}
	release := s.acquireDeployLock(appSlug)
	defer release()
	// The lock may have been held by a whole deployment.
	if !s.refreshCaller(w, r) {
		return
	}
	if u, ok = requirePublisherPolicyAdmin(w, r); !ok {
		return
	}
	audit := db.AuditEventParams{UserID: &u.ID, IPAddress: s.ClientIP(r)}
	requestAuditCredential(r, &audit)
	if err := s.store.SetTrustedPublisherRequired(r.Context(), appSlug, *data.Required, audit); err != nil {
		writeInternal(w, r, "set publisher policy", err)
		return
	}
	writeJSON(w, 200, data)
}

// Admission is derived only from the authenticated workload on a direct upload.
// A draft promotion reuses stored bytes that a different principal may have supplied.
func admittedPublisher(r *http.Request) (string, string) {
	c := auth.CredentialInfoFromContext(r.Context())
	if c == nil || c.Type != "trusted_publishing" || r.Context().Value(draftUploadKey{}) != nil {
		return "", ""
	}
	return c.PublisherName, c.PublisherFingerprint
}

func (s *Server) allowPublisherAdmission(w http.ResponseWriter, r *http.Request, slug string, admitted bool) bool {
	required, err := s.store.TrustedPublisherRequired(r.Context(), slug)
	if err != nil {
		writeInternal(w, r, "read app publisher policy", err)
		return false
	}
	if required && !admitted {
		writeError(w, 403, "this app requires a direct trusted publisher upload or rollback to a previously admitted release")
		return false
	}
	return true
}
