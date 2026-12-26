package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// errCallerRevoked reports that the credential a request was admitted with no
// longer identifies anybody: it was revoked or deleted, or its user was.
var errCallerRevoked = errors.New("the credential of this request was revoked")

// currentCaller resolves the identity r was admitted under again, against the
// live database, for a request that has been open for a while. It returns
// errCallerRevoked when a new request with the same credential would be
// refused for being signed out, revoked or deleted, and any other error when
// that could not be established.
//
// The credential having expired in the meantime does not count. A deployment
// may well outlast the short-lived credential it was started with, and an
// expiry withdraws nothing from the person or pipeline holding it.
func (s *Server) currentCaller(r *http.Request) (*auth.ContextUser, error) {
	ctx := r.Context()
	admitted := auth.UserFromContext(ctx)
	if admitted == nil {
		return nil, errCallerRevoked
	}
	if admitted.LocalAnnouncements {
		// A host-issued capability is its signed token: nothing about it is
		// stored, so nothing about it can change while the request is open.
		return admitted, nil
	}
	if credential := auth.CredentialInfoFromContext(ctx); credential != nil {
		if credential.ID > 0 {
			owner, key, err := s.store.GetAPIKeyOwner(credential.ID)
			if errors.Is(err, db.ErrNotFound) {
				return nil, errCallerRevoked
			}
			if err != nil {
				return nil, err
			}
			current, _, err := s.apiKeyIdentity(owner, key)
			if err != nil {
				return nil, errCallerRevoked
			}
			return current, nil
		}
		if credential.Type == "deploy_token" {
			_, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			if !s.deployToken.Matches(auth.HashAPIKey(token)) {
				return nil, errCallerRevoked
			}
			current, _, err := s.deployTokenIdentity()
			return current, err
		}
	}
	if token := auth.TokenInfoFromContext(ctx); token != nil && token.JTI != "" {
		revoked, err := s.store.IsTokenRevoked(token.JTI)
		if err != nil {
			return nil, err
		}
		if revoked {
			return nil, errCallerRevoked
		}
	}
	current, err := s.store.LookupContextUser(admitted.ID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, errCallerRevoked
	}
	if err != nil {
		return nil, err
	}
	if current.TokenEpoch != admitted.TokenEpoch {
		return nil, errCallerRevoked
	}
	// These belong to the request and not to the user row: the address the
	// proxy asserted, and an allowlist the identity was admitted with.
	if auth.ForwardAuthFromContext(ctx) {
		current.Email = admitted.Email
	}
	current.AppScope, current.AppScopeRestricted = admitted.AppScope, admitted.AppScopeRestricted
	return current, nil
}

// refreshCaller makes the live identity of the caller the identity of r, for a
// request that waited since it was admitted: for its body, or for a lock. What
// r does next, the authorization and the audit log included, then goes by the
// role the caller has at that moment. It answers 401 and returns false when the
// caller's credential was revoked meanwhile, and 500 when that cannot be
// established. The caller of refreshCaller must authorize again.
func (s *Server) refreshCaller(w http.ResponseWriter, r *http.Request) bool {
	if auth.UserFromContext(r.Context()) == nil {
		// The authorization that follows refuses a request without identity.
		return true
	}
	current, err := s.currentCaller(r)
	if errors.Is(err, errCallerRevoked) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if err != nil {
		writeInternal(w, r, "internal server error", err)
		return false
	}
	*r = *r.WithContext(auth.WithUser(r.Context(), current))
	return true
}

// withCurrentCaller runs next, authorization included, under the caller's live
// identity. See refreshCaller.
func (s *Server) withCurrentCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.refreshCaller(w, r) {
			next.ServeHTTP(w, r)
		}
	})
}
