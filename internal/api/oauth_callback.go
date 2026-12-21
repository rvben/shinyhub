package api

import (
	"net/http"
	"net/url"

	"github.com/rvben/shinyhub/internal/auth"
)

// Reasons a browser sign-in failed, carried to the login page as ?error=. The
// page maps each one to its own text (loginErrorMessage in
// ui/static/views/login-providers.js), so nothing a provider or a crafted link
// supplies is ever displayed.
const (
	signInDenied          = "access_denied"
	signInExpired         = "invalid_state"
	signInProviderError   = "provider_error"
	signInNotAllowed      = "not_allowed"
	signInAccountConflict = "account_conflict"
	signInServerError     = "server_error"
)

// signInFailed answers a sign-in that cannot continue. The provider navigates
// the browser to the callback, so a page load goes to the login page with a
// reason and the destination the visitor asked for. Every other client gets
// the JSON error.
func signInFailed(w http.ResponseWriter, r *http.Request, returnPath, reason string, status int, msg string) {
	if !redirectToSignIn(w, r, returnPath, reason) {
		writeError(w, status, msg)
	}
}

// signInInternal is signInFailed for a server-side failure: the cause is
// logged either way and never shown.
func signInInternal(w http.ResponseWriter, r *http.Request, returnPath, msg string, err error) {
	if !redirectToSignIn(w, r, returnPath, signInServerError) {
		writeInternal(w, r, msg, err)
		return
	}
	reqLog(r).Error("api: internal error", "method", r.Method, "path", r.URL.Path, "error", msg, "err", err)
}

func redirectToSignIn(w http.ResponseWriter, r *http.Request, returnPath, reason string) bool {
	if !auth.RequestWantsHTML(r) {
		return false
	}
	q := url.Values{"error": {reason}}
	if next := safeNextPath(returnPath); next != "" {
		q.Set("next", next)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/login?"+q.Encode(), http.StatusFound)
	return true
}

// acceptOAuthCallback validates the parameters a provider returned and consumes
// the login's single-use state. When ok is false the response is written.
func (s *Server) acceptOAuthCallback(w http.ResponseWriter, r *http.Request, provider string) (state, code, returnPath string, ok bool) {
	q := r.URL.Query()
	state, code = q.Get("state"), q.Get("code")
	providerError := q.Get("error")
	if state == "" || (code == "" && providerError == "") {
		signInFailed(w, r, "", signInExpired, http.StatusBadRequest, "missing state or code")
		return "", "", "", false
	}
	// Bind the state to the browser that started the login. Verify before
	// consuming the server-side nonce so a legitimate user with the cookie
	// can still finish their flow if an attacker's replay arrives first.
	if !auth.VerifyOAuthStateCookie(r, state) {
		signInFailed(w, r, "", signInExpired, http.StatusBadRequest, "invalid or expired state")
		return "", "", "", false
	}
	returnPath, err := s.store.ConsumeOAuthStateWithReturnPath(state, provider)
	if err != nil {
		signInFailed(w, r, "", signInExpired, http.StatusBadRequest, "invalid or expired state")
		return "", "", "", false
	}
	auth.ClearOAuthStateCookie(w, r, s.cfg.TrustedProxyNets)

	switch providerError {
	case "":
		return state, code, returnPath, true
	case "access_denied":
		reqLog(r).Info("oauth_access_denied", "provider", provider)
		signInFailed(w, r, returnPath, signInDenied, http.StatusForbidden, "sign-in was cancelled or denied by the provider")
	default:
		reqLog(r).Warn("oauth_provider_error", "provider", provider, "error", providerError, "description", q.Get("error_description"))
		signInFailed(w, r, returnPath, signInProviderError, http.StatusBadGateway, "the provider could not complete the sign-in")
	}
	return "", "", "", false
}
