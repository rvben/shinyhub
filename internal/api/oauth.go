package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/oauth"
)

// SetGitHubProvider replaces the GitHub OAuth provider after the server is
// constructed. Must be called before the server begins handling requests.
// Production wiring happens in New via cfg.OAuth.GitHub; this setter exists so
// tests can point a GitHub provider at a fake server (see SetTestEndpoints on
// oauth.GitHub).
func (s *Server) SetGitHubProvider(g *oauth.GitHub) { s.github = g }

// SetGoogleProvider replaces the Google OAuth provider after the server is
// constructed. Must be called before the server begins handling requests.
// Production wiring happens in New via cfg.OAuth.Google; this setter exists so
// tests can point a Google provider at a fake server (see SetTestEndpoints on
// oauth.Google).
func (s *Server) SetGoogleProvider(g *oauth.Google) { s.googleOAuth = g }

// signUpUsernames returns the names a first sign-in through provider may take,
// in order of preference. With forward-auth enabled the plain name is left to
// the person the reverse proxy asserts it for, whether or not they have signed
// in yet: a forward-auth request signs in to the account of that name, and
// anybody can choose their name at a provider.
func (s *Server) signUpUsernames(provider, providerID, name string) []string {
	own := db.OAuthUsernames(provider, providerID, name)
	if s.cfg.Auth.ForwardAuth.Enabled {
		return own
	}
	return append([]string{name}, own...)
}

// handleGitHubLogin redirects the browser to GitHub's OAuth2 authorization page.
func (s *Server) handleGitHubLogin(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeError(w, http.StatusNotFound, "GitHub OAuth not configured")
		return
	}

	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		signInInternal(w, r, r.URL.Query().Get("next"), "internal server error", err)
		return
	}
	state := hex.EncodeToString(stateBytes)

	if err := s.store.CreateOAuthStateWithReturnPath(state, providerGitHub, safeNextPath(r.URL.Query().Get("next"))); err != nil {
		signInInternal(w, r, r.URL.Query().Get("next"), "internal server error", err)
		return
	}

	auth.SetOAuthStateCookie(w, r, state, s.cfg.TrustedProxyNets)
	http.Redirect(w, r, s.github.AuthURL(state), http.StatusFound)
}

// handleGitHubCallback handles the GitHub OAuth2 callback, creates or finds
// the local user account, and issues a JWT.
func (s *Server) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeError(w, http.StatusNotFound, "GitHub OAuth not configured")
		return
	}

	_, code, returnPath, ok := s.acceptOAuthCallback(w, r, providerGitHub)
	if !ok {
		return
	}

	tok, err := s.github.Exchange(r.Context(), code)
	if err != nil {
		reqLog(r).Error("oauth_exchange_failed", "provider", "github", "err", err)
		signInFailed(w, r, returnPath, signInProviderError, http.StatusBadGateway, "OAuth exchange failed")
		return
	}

	ghUser, err := s.github.FetchUser(r.Context(), tok)
	if err != nil {
		reqLog(r).Error("oauth_fetch_user_failed", "provider", "github", "err", err)
		signInFailed(w, r, returnPath, signInProviderError, http.StatusBadGateway, "failed to fetch GitHub user")
		return
	}

	providerID := strconv.FormatInt(ghUser.ID, 10)

	user, created, err := s.store.ProvisionOAuthUser(db.ProvisionOAuthUserParams{
		Provider:           "github",
		ProviderID:         providerID,
		UsernameCandidates: s.signUpUsernames("github", providerID, ghUser.Login),
		Role:               s.jitOAuthRole(),
	})
	if err != nil {
		if errors.Is(err, db.ErrReservedUsername) {
			reqLog(r).Warn("oauth_reserved_identity_refused", "provider", "github")
			signInFailed(w, r, returnPath, signInNotAllowed, http.StatusForbidden, "this identity cannot sign in")
			return
		}
		if errors.Is(err, db.ErrUsernameExists) {
			reqLog(r).Warn("oauth_username_in_use", "provider", "github")
			signInFailed(w, r, returnPath, signInAccountConflict, http.StatusConflict, "username is already in use; an administrator must link or rename the account")
			return
		}
		reqLog(r).Error("oauth_provision_user_failed", "provider", "github", "err", err)
		signInInternal(w, r, returnPath, "internal server error", err)
		return
	}
	if created {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID: &user.ID, Action: "create_user", ResourceType: "user",
			ResourceID: user.Username, IPAddress: s.ClientIP(r),
			Detail: db.AuditDetail(map[string]any{"provider": providerGitHub, "role": user.Role}),
		})
	}
	// Refresh the IdP-governed display name from GitHub. No-op for accounts with
	// a local password (self-managed) or when GitHub sends no name. Non-fatal.
	if err := s.store.SetDisplayNameFromIdP(user.ID, ghUser.Name); err != nil {
		reqLog(r).Warn("oauth_display_name_failed", "provider", "github", "err", err)
	}
	// Persist the IdP email so native session requests forward X-Shinyhub-Email.
	// FetchUser resolves the verified primary for private-email accounts, so this
	// is a no-op only for local-password accounts or when GitHub exposes no
	// verified email at all.
	if err := s.store.SetEmailFromIdP(user.ID, ghUser.Email); err != nil {
		reqLog(r).Warn("oauth_email_failed", "provider", "github", "err", err)
	}

	_, err = s.setBrowserSession(w, r, user.ContextUser(), time.Time{})
	if err != nil {
		signInInternal(w, r, returnPath, "internal server error", err)
		return
	}

	s.logAuditEvent(r, db.AuditEventParams{
		UserID: &user.ID, Action: "login", ResourceType: "user",
		ResourceID: user.Username, IPAddress: s.ClientIP(r),
		Detail: db.AuditDetail(map[string]any{"grant": grantSessionCookie, "provider": providerGitHub}),
	})
	http.Redirect(w, r, oauthReturnPath(returnPath), http.StatusFound)
}

// handleGoogleLogin redirects the browser to Google's OAuth2 authorization page.
func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	if s.googleOAuth == nil {
		writeError(w, http.StatusNotFound, "Google OAuth not configured")
		return
	}

	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		signInInternal(w, r, r.URL.Query().Get("next"), "internal server error", err)
		return
	}
	state := hex.EncodeToString(stateBytes)

	if err := s.store.CreateOAuthStateWithReturnPath(state, providerGoogle, safeNextPath(r.URL.Query().Get("next"))); err != nil {
		signInInternal(w, r, r.URL.Query().Get("next"), "internal server error", err)
		return
	}

	auth.SetOAuthStateCookie(w, r, state, s.cfg.TrustedProxyNets)
	http.Redirect(w, r, s.googleOAuth.AuthURL(state), http.StatusFound)
}

// handleGoogleCallback handles the Google OAuth2 callback, creates or finds
// the local user account, and issues a JWT.
func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if s.googleOAuth == nil {
		writeError(w, http.StatusNotFound, "Google OAuth not configured")
		return
	}

	_, code, returnPath, ok := s.acceptOAuthCallback(w, r, providerGoogle)
	if !ok {
		return
	}

	tok, err := s.googleOAuth.Exchange(r.Context(), code)
	if err != nil {
		reqLog(r).Error("oauth_exchange_failed", "provider", "google", "err", err)
		signInFailed(w, r, returnPath, signInProviderError, http.StatusBadGateway, "OAuth exchange failed")
		return
	}

	gUser, err := s.googleOAuth.FetchUser(r.Context(), tok)
	if err != nil {
		reqLog(r).Error("oauth_fetch_user_failed", "provider", "google", "err", err)
		signInFailed(w, r, returnPath, signInProviderError, http.StatusBadGateway, "failed to fetch Google user")
		return
	}

	// Derive username from the email local part (before @).
	at := strings.IndexByte(gUser.Email, '@')
	username := gUser.Email
	if at > 0 {
		username = gUser.Email[:at]
	}
	if username == "" {
		username = "google-user"
	}

	user, created, err := s.store.ProvisionOAuthUser(db.ProvisionOAuthUserParams{
		Provider:           "google",
		ProviderID:         gUser.ID,
		UsernameCandidates: s.signUpUsernames("google", gUser.ID, username),
		Role:               s.jitOAuthRole(),
	})
	if err != nil {
		if errors.Is(err, db.ErrReservedUsername) {
			reqLog(r).Warn("oauth_reserved_identity_refused", "provider", "google")
			signInFailed(w, r, returnPath, signInNotAllowed, http.StatusForbidden, "this identity cannot sign in")
			return
		}
		if errors.Is(err, db.ErrUsernameExists) {
			reqLog(r).Warn("oauth_username_in_use", "provider", "google")
			signInFailed(w, r, returnPath, signInAccountConflict, http.StatusConflict, "username is already in use; an administrator must link or rename the account")
			return
		}
		reqLog(r).Error("oauth_provision_user_failed", "provider", "google", "err", err)
		signInInternal(w, r, returnPath, "internal server error", err)
		return
	}
	if created {
		s.logAuditEvent(r, db.AuditEventParams{
			UserID: &user.ID, Action: "create_user", ResourceType: "user",
			ResourceID: user.Username, IPAddress: s.ClientIP(r),
			Detail: db.AuditDetail(map[string]any{"provider": providerGoogle, "role": user.Role}),
		})
	}
	// Refresh the IdP-governed display name from Google. No-op for accounts with
	// a local password (self-managed) or when Google sends no name. Non-fatal.
	if err := s.store.SetDisplayNameFromIdP(user.ID, gUser.Name); err != nil {
		reqLog(r).Warn("oauth_display_name_failed", "provider", "google", "err", err)
	}
	// Persist the IdP email so native session requests forward X-Shinyhub-Email.
	// No-op for local-password accounts.
	unverified := gUser.VerifiedEmail != nil && !*gUser.VerifiedEmail
	if err := s.storeIdPEmail(r, user.ID, gUser.Email, unverified, providerGoogle); err != nil {
		signInInternal(w, r, returnPath, "internal server error", err)
		return
	}

	_, err = s.setBrowserSession(w, r, user.ContextUser(), time.Time{})
	if err != nil {
		signInInternal(w, r, returnPath, "internal server error", err)
		return
	}

	s.logAuditEvent(r, db.AuditEventParams{
		UserID: &user.ID, Action: "login", ResourceType: "user",
		ResourceID: user.Username, IPAddress: s.ClientIP(r),
		Detail: db.AuditDetail(map[string]any{"grant": grantSessionCookie, "provider": providerGoogle}),
	})
	http.Redirect(w, r, oauthReturnPath(returnPath), http.StatusFound)
}

// storeIdPEmail saves the address a provider asserted at sign-in, which apps
// receive as X-Shinyhub-Email and may authorize on. An address the provider
// marks unverified may belong to somebody else, so it is not stored and any
// address saved by an earlier sign-in is removed; failing to remove it is
// returned, because the session would forward it.
func (s *Server) storeIdPEmail(r *http.Request, userID int64, email string, unverified bool, provider string) error {
	if unverified && strings.TrimSpace(email) != "" {
		reqLog(r).Warn("oauth_email_unverified_withheld", "provider", provider, "user_id", userID)
		return s.store.ClearEmailFromIdP(userID)
	}
	if err := s.store.SetEmailFromIdP(userID, email); err != nil {
		reqLog(r).Warn("oauth_email_failed", "provider", provider, "err", err)
	}
	return nil
}
