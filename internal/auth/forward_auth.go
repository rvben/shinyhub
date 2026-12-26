package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/apporigin"
	"github.com/rvben/shinyhub/internal/favicon"
	"github.com/rvben/shinyhub/internal/proxytrust"
	"github.com/rvben/shinyhub/internal/rawquery"
)

// ErrUserNotFound is returned by ForwardAuthUserStore.GetForwardAuthUser when no
// user with that username exists. Distinct from sql.ErrNoRows so the auth package
// has no DB-driver dependency.
var ErrUserNotFound = errors.New("forward auth: user not found")

// ErrReservedIdentity is returned when an upstream identity collides with a
// built-in non-interactive principal, or with a name that belongs to another
// sign-in provider's identity. It is an intentional denial, not a store
// failure, so middleware surfaces it as 403.
var ErrReservedIdentity = errors.New("forward auth: identity is reserved")

// ForwardAuthConfig mirrors config.ForwardAuthConfig. Duplicated here so the auth
// package has no import cycle on config.
// Identity header values must contain UTF-8 bytes; no decoding or Unicode
// normalization is applied. Invalid usernames/groups refuse authentication,
// while invalid names/emails are omitted from the incoming assertion.
type ForwardAuthConfig struct {
	Audit func(*http.Request, *ContextUser, string, string)

	// Tracking uses the platform secret; the cookie alone never grants identity.
	AppOriginHost string
	DashboardURL  string
	SessionSecret string
	SessionMaxAge time.Duration
	Revoked       RevocationChecker
	Enabled       bool
	UserHeader    string
	// SharedSecret is a second factor for the proxy-to-ShinyHub trust channel.
	// Production config validation requires it when forward-auth is enabled.
	SharedSecret string
	SecretHeader string
	// EmailHeader is the proxy header carrying the user's email. When set, the
	// middleware captures it request-scoped onto the ContextUser (forwarded to
	// apps as X-Shinyhub-Email and the token email claim); not persisted.
	EmailHeader string
	// NameHeader is the proxy header carrying the user's friendly name (e.g.
	// Authelia's Remote-Name). When set and present, the middleware captures it
	// as the forward-auth user's display name. Empty disables name capture.
	NameHeader        string
	GroupsHeader      string
	GroupRoleMappings []GroupRoleMapping
	DefaultRole       string
	// RequireGroupsHeader, when true, causes the middleware to refuse (403) any
	// request that is missing the configured groups header instead of treating it
	// as no groups. Default false preserves the fail-secure revoke behavior.
	RequireGroupsHeader bool
}

func (cfg ForwardAuthConfig) record(r *http.Request, u *ContextUser, action, reason string) {
	if cfg.Audit != nil {
		cfg.Audit(r, u, action, reason)
	}
}

// ForwardAuthUserStore is the narrow store interface the middleware needs.
// Implemented by *db.Store via thin adapter methods.
type ForwardAuthUserStore interface {
	GetForwardAuthUser(username string) (*ContextUser, error)
	CreateForwardAuthUser(username, role string) (*ContextUser, error)
	GetUserGroups(userID int64) ([]string, error)
	ReconcileForwardAuthGroups(userID int64, groups []string, mappings []GroupRoleMapping, defaultRole, ip string) error
	// SetDisplayNameFromIdP refreshes the user's display name from the proxy's
	// name header. The store skips local-password accounts, so forward-auth
	// (IdP-governed) users are updated and a missing name is a no-op.
	SetDisplayNameFromIdP(userID int64, name string) error
}

// ForwardAuthMiddleware trusts a username header from a reverse proxy whose direct
// peer IP is in trustedProxies. When the header is present and trusted, it looks up
// or auto-provisions the user, reconciles the user's role from the groups header
// whenever the group snapshot has changed (treating an absent header as no groups),
// and attaches ContextUser to the request context.
//
// When disabled, header missing, or peer untrusted, the middleware passes the
// request through unchanged so subsequent middleware (BearerMiddleware) can run. It
// never writes a 401 - it either authenticates or falls through.
//
// When cfg.RequireGroupsHeader is true and a groups header is configured, any
// request that omits the groups header is refused with 403 so that a proxy
// misconfiguration fails loudly instead of silently demoting users.
func ForwardAuthMiddleware(store ForwardAuthUserStore, cfg ForwardAuthConfig, trustedProxies []*net.IPNet) func(http.Handler) http.Handler {
	// warnedPeers tracks untrusted peer IPs that have already triggered the
	// misconfiguration warning so we log at most once per distinct IP per
	// server lifetime.
	var warnedPeers sync.Map
	// invalidSecretPeers similarly bounds the operator-facing warning for a
	// trusted proxy that asserts an identity without the configured credential.
	var invalidSecretPeers sync.Map
	// Encoding diagnostics recur at a bounded rate without retaining identity
	// values or an unbounded number of peer addresses.
	var invalidEncodingPeers encodingWarnings
	warnInvalidEncoding := func(r *http.Request, header string) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if allowed, overflow := invalidEncodingPeers.allow(host, header, time.Now()); allowed {
			slog.Warn("forward_auth: identity header contains invalid UTF-8; configure the proxy to send UTF-8 bytes",
				"peer", host, "header", header, "peer_tracking_limited", overflow)
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !cfg.Enabled {
				next.ServeHTTP(w, r)
				return
			}
			// Capture the forward-auth header values for our own auth decision, then
			// STRIP every configured forward-auth header from the request before any
			// downstream handler (API or the /app proxy) can see it. These headers
			// are ShinyHub's ingress-auth channel from the trusted proxy; a backend
			// app receives identity only via the X-Shinyhub-* channel. Stripping
			// unconditionally (even from an untrusted direct-port peer) prevents a
			// caller from injecting a forged Remote-User/-Groups/-Email/-Name into a
			// tenant app.
			userVals := r.Header.Values(cfg.UserHeader)
			userHdr := r.Header.Get(cfg.UserHeader)
			proxySecret := r.Header.Get(cfg.SecretHeader)
			nameVals := r.Header.Values(cfg.NameHeader)
			nameHdr := r.Header.Get(cfg.NameHeader)
			emailVals := r.Header.Values(cfg.EmailHeader)
			emailHdr := r.Header.Get(cfg.EmailHeader)
			var groupsVals []string
			groupsPresent := false
			if cfg.GroupsHeader != "" {
				groupsVals, groupsPresent = r.Header[textproto.CanonicalMIMEHeaderKey(cfg.GroupsHeader)]
			}
			delForwardAuthHeader(r, cfg.UserHeader)
			delForwardAuthHeader(r, cfg.SecretHeader)
			delForwardAuthHeader(r, cfg.GroupsHeader)
			delForwardAuthHeader(r, cfg.NameHeader)
			delForwardAuthHeader(r, cfg.EmailHeader)

			// A host capability must never inherit a proxy user's broader role.
			// Strip ingress headers above, then let explicit token auth decide.
			if IsLocalTokenHeader(r.Header.Get("Authorization")) {
				next.ServeHTTP(w, r)
				return
			}
			onAppHost := forwardAppHost(r, cfg, trustedProxies)
			launch := onAppHost && (r.URL.Query().Get(apporigin.LaunchParam) != "" || r.URL.Query().Get(apporigin.LaunchStartParam) != "")
			resume := r.URL.Path == ForwardAuthResumePath && r.Method == http.MethodPost
			if ForwardAuthSignedOut(r, trustedProxies) && !resume && r.URL.Path != AppLogoutPath && !launch {
				if onAppHost && r.URL.Query().Get(ForwardAuthCookieCheckParam) != "" {
					clean := *r.URL
					clean.RawQuery = rawquery.Delete(r.URL.RawQuery, ForwardAuthCookieCheckParam)
					w.Header().Set("Cache-Control", "no-store")
					http.Redirect(w, r, clean.RequestURI(), http.StatusSeeOther)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			if !peerInTrustedProxies(r.RemoteAddr, trustedProxies) {
				// If the request carries the user header that would authenticate a
				// user, the operator most likely forgot to add this peer to
				// server.trusted_proxies. Log a WARN once per distinct peer IP so
				// the misconfiguration surfaces without flooding the log.
				if strings.TrimSpace(userHdr) != "" {
					host, _, err := net.SplitHostPort(r.RemoteAddr)
					if err != nil {
						host = r.RemoteAddr
					}
					if _, alreadyWarned := warnedPeers.LoadOrStore(host, struct{}{}); !alreadyWarned {
						slog.Warn("forward_auth: user header present from untrusted peer; add peer to server.trusted_proxies to enable forward auth",
							"peer", host,
							"user_header", cfg.UserHeader,
						)
					}
				}
				next.ServeHTTP(w, r)
				return
			}
			username := strings.TrimSpace(userHdr)
			if username == "" {
				next.ServeHTTP(w, r)
				return
			}
			// The diagnostic page below must be able to load its public favicon
			// even when the proxy credential is precisely what is misconfigured.
			// These two endpoints expose only operator-selected public branding.
			if r.URL.Path == favicon.RootURL || r.URL.Path == favicon.PlatformURL {
				next.ServeHTTP(w, r)
				return
			}
			if cfg.SharedSecret != "" && subtle.ConstantTimeCompare([]byte(proxySecret), []byte(cfg.SharedSecret)) != 1 {
				host, _, err := net.SplitHostPort(r.RemoteAddr)
				if err != nil {
					host = r.RemoteAddr
				}
				missing := proxySecret == ""
				reason := "mismatch"
				if missing {
					reason = "missing"
				}
				if _, alreadyWarned := invalidSecretPeers.LoadOrStore(host, struct{}{}); !alreadyWarned {
					slog.Warn("forward_auth: trusted proxy asserted a user without a valid proxy credential; configure the proxy to overwrite the secret header",
						"peer", host,
						"secret_header", cfg.SecretHeader,
						"reason", reason,
					)
				}
				cfg.record(r, nil, "forward_auth.refused", "proxy_secret_"+reason)
				writeForwardAuthProxyError(w, r, cfg.SecretHeader, missing)
				return
			}

			if resume && !IsDashboardPost(r, trustedProxies) {
				cfg.record(r, nil, "forward_auth.refused", "resume_origin")
				writeRequestError(w, r, http.StatusForbidden, "reconnect must originate from the dashboard")
				return
			}
			// Validate only authenticated proxy assertions, before any account or
			// authorization mutation. Never interpret an unreadable group snapshot
			// as a partial membership list or retain stale roles for this request.
			if !validUTF8HeaderValues(userVals) {
				warnInvalidEncoding(r, cfg.UserHeader)
				cfg.record(r, nil, "forward_auth.refused", "invalid_user_encoding")
				writeRequestError(w, r, http.StatusBadRequest, "forward auth: user header must contain valid UTF-8")
				return
			}
			if !validUTF8HeaderValues(groupsVals) {
				warnInvalidEncoding(r, cfg.GroupsHeader)
				cfg.record(r, nil, "forward_auth.refused", "invalid_groups_encoding")
				writeRequestError(w, r, http.StatusBadRequest, "forward auth: groups header must contain valid UTF-8")
				return
			}
			if !validUTF8HeaderValues(nameVals) {
				warnInvalidEncoding(r, cfg.NameHeader)
				nameHdr = ""
			}
			if !validUTF8HeaderValues(emailVals) {
				warnInvalidEncoding(r, cfg.EmailHeader)
				emailHdr = ""
			}
			nameHdr = strings.TrimSpace(nameHdr)
			emailHdr = strings.TrimSpace(emailHdr)
			user, err := store.GetForwardAuthUser(username)
			if errors.Is(err, ErrUserNotFound) {
				user, err = store.CreateForwardAuthUser(username, cfg.DefaultRole)
			}
			if errors.Is(err, ErrReservedIdentity) {
				cfg.record(r, nil, "forward_auth.refused", "reserved_identity")
				writeRequestError(w, r, http.StatusForbidden, "forward auth: identity is reserved")
				return
			}
			if err != nil || user == nil {
				writeRequestError(w, r, http.StatusInternalServerError, "forward auth: store error")
				return
			}

			if cfg.GroupsHeader != "" {
				vals, present := groupsVals, groupsPresent
				if !present && cfg.RequireGroupsHeader {
					// Strict mode: the operator requires the proxy to assert group
					// membership on every request. A missing header is a proxy
					// misconfiguration, so refuse rather than silently revoke.
					cfg.record(r, user, "forward_auth.refused", "missing_required_groups")
					writeRequestError(w, r, http.StatusForbidden, "forward auth: groups header required but missing")
					return
				}
				// Default mode: an absent header means no groups, so we reconcile and
				// revoke group-derived roles. A present (even empty) header is the
				// authoritative current membership.
				groups := parseGroups(strings.Join(vals, ","))
				changed, err := groupsChanged(store, user.ID, groups)
				if err != nil {
					writeRequestError(w, r, http.StatusInternalServerError, "forward auth: groups error")
					return
				}
				if changed {
					if err := store.ReconcileForwardAuthGroups(user.ID, groups, cfg.GroupRoleMappings, cfg.DefaultRole, proxytrust.ClientIP(r, trustedProxies)); err != nil {
						writeRequestError(w, r, http.StatusInternalServerError, "forward auth: reconcile error")
						return
					}
					if fresh, err := store.GetForwardAuthUser(user.Username); err == nil && fresh != nil {
						user = fresh
					}
				}
			}

			// Capture the friendly name from the proxy. The proxy is authoritative
			// (the user is governed by the upstream IdP), so refresh whenever it
			// differs from the stored value; the equality guard keeps this off the
			// write path for the common unchanged case, since this middleware runs
			// on every request.
			if cfg.NameHeader != "" {
				if name := nameHdr; name != "" && name != user.DisplayName {
					if err := store.SetDisplayNameFromIdP(user.ID, name); err != nil {
						slog.Warn("forward_auth: failed to update display name", "user", user.Username, "err", err)
					} else {
						user.DisplayName = name
					}
				}
			}

			// Capture the email the proxy asserts, if configured. It is
			// request-scoped (not persisted by forward-auth) and forwarded
			// to apps via X-Shinyhub-Email and the identity token's email claim.
			if cfg.EmailHeader != "" {
				// An invalid assertion must not fall back to an older persisted
				// email and present it to apps as the current proxy identity.
				user.Email = emailHdr
			}

			if cfg.SessionSecret != "" && forwardFrameBlocked(r) {
				forwardFrameUnavailable(w, r)
				return
			}
			ctx := context.WithValue(WithUser(r.Context(), user), forwardAuthContextKey{}, true)
			skipFamily := r.URL.Path == ForwardAuthResumePath || r.URL.Path == AppLogoutPath || launch
			_, cookieErr := r.Cookie(SessionCookieName)
			_, trackingErr := ForwardAuthSessionCookieFromRequest(r, trustedProxies)
			browser := cookieErr == nil || trackingErr == nil || r.Header.Get("Sec-Fetch-Site") != "" || forwardPageLoad(r) || r.Header.Get("Origin") != "" || r.Header.Get("Referer") != "" || r.URL.Path == "/app" || strings.HasPrefix(r.URL.Path, "/app/")
			if cfg.SessionSecret != "" && !skipFamily && browser {
				ti, accepted, err := forwardBrowserFamily(w, r, user, cfg, trustedProxies)
				if errors.Is(err, errForwardFamilyMissing) {
					if onAppHost && r.URL.Query().Get(ForwardAuthCookieCheckParam) != "" {
						forwardFrameUnavailable(w, r)
						return
					}
					if onAppHost && forwardPageLoad(r) {
						base, parseErr := url.Parse(cfg.DashboardURL)
						if parseErr == nil && base.Host != "" && (base.Scheme == "https" || base.Scheme == "http") {
							base.Path, base.RawPath, base.RawQuery, base.Fragment = r.URL.Path, r.URL.RawPath, r.URL.RawQuery, ""
							w.Header().Set("Cache-Control", "no-store")
							http.Redirect(w, r, base.String(), http.StatusSeeOther)
							return
						}
					}
					writeRequestError(w, r, http.StatusUnauthorized, "browser session required; open the dashboard to reconnect")
					return
				}
				if err != nil {
					writeRequestError(w, r, http.StatusServiceUnavailable, "could not verify browser session; try again")
					return
				}
				if !accepted {
					// A revoked family suppresses upstream identity without blocking
					// the login shell. Remove all request credentials so an old
					// cookie or bearer cannot become a fallback identity.
					ClearSessionCookie(w, r, trustedProxies)
					ClearForwardAuthSessionCookie(w, r, trustedProxies)
					SetForwardAuthSignedOut(w, r, trustedProxies)
					anonymous := WithTokenInfo(WithUser(r.Context(), nil), nil)
					anonymous = context.WithValue(anonymous, forwardAuthContextKey{}, false)
					anonymous = context.WithValue(anonymous, credentialContextKey, (*CredentialInfo)(nil))
					clean := r.Clone(anonymous)
					clean.Header.Del("Authorization")
					clean.Header.Del("Cookie")
					for _, cookie := range r.Cookies() {
						if cookie.Name != SessionCookieName && cookie.Name != ForwardAuthSessionCookie && cookie.Name != SecureForwardAuthSessionCookie {
							clean.AddCookie(cookie)
						}
					}
					if onAppHost && forwardPageLoad(r) {
						base, parseErr := url.Parse(cfg.DashboardURL)
						if parseErr == nil && base.Host != "" && (base.Scheme == "https" || base.Scheme == "http") {
							base.Path, base.RawPath, base.Fragment = "/login", "", ""
							base.RawQuery = url.Values{"next": {r.URL.RequestURI()}}.Encode()
							http.Redirect(w, clean, base.String(), http.StatusSeeOther)
							return
						}
					}
					next.ServeHTTP(w, clean)
					return
				}
				ctx = WithTokenInfo(ctx, ti)
				if onAppHost && r.URL.Query().Get(ForwardAuthCookieCheckParam) != "" {
					clean := *r.URL
					clean.RawQuery = rawquery.Delete(r.URL.RawQuery, ForwardAuthCookieCheckParam)
					w.Header().Set("Cache-Control", "no-store")
					http.Redirect(w, r, clean.RequestURI(), http.StatusSeeOther)
					return
				}
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// delForwardAuthHeader removes a forward-auth header from the request by both
// its canonical and raw case-insensitive key, so a value written directly to the
// header map (non-canonical key) is also removed. "_" and "-" match each other:
// a CGI-style app server, such as httpuv for R Shiny, presents both spellings to
// the app under one name. A no-op for an empty name.
func delForwardAuthHeader(r *http.Request, name string) {
	if name == "" {
		return
	}
	name = strings.ReplaceAll(name, "_", "-")
	for k := range r.Header {
		if strings.EqualFold(strings.ReplaceAll(k, "_", "-"), name) {
			delete(r.Header, k)
		}
	}
}

// groupsChanged reports whether incoming differs from the stored group
// snapshot, comparing set membership rather than raw slice contents. Both
// sides are deduplicated first: without that, a proxy repeating one group
// name (a duplicated header value, or the same group asserted twice) can make
// the incoming slice's length match the stored count while actually missing a
// group the user was previously granted through, silently skipping the
// reconcile that would have revoked it.
func groupsChanged(store ForwardAuthUserStore, userID int64, incoming []string) (bool, error) {
	stored, err := store.GetUserGroups(userID)
	if err != nil {
		return false, err
	}
	storedSet := uniqueGroupSet(stored)
	incomingSet := uniqueGroupSet(incoming)
	// Equal-sized sets where every incoming member is also stored are, by
	// pigeonhole, the same set - so one direction of membership checking is
	// enough once both sides are deduplicated.
	if len(storedSet) != len(incomingSet) {
		return true, nil
	}
	for g := range incomingSet {
		if _, ok := storedSet[g]; !ok {
			return true, nil
		}
	}
	return false, nil
}

// uniqueGroupSet dedupes a group name list into a set.
func uniqueGroupSet(groups []string) map[string]struct{} {
	set := make(map[string]struct{}, len(groups))
	for _, g := range groups {
		set[g] = struct{}{}
	}
	return set
}

// peerInTrustedProxies reports whether r.RemoteAddr's host portion is inside any
// trusted CIDR. Operates on the immediate TCP peer, NOT the XFF chain.
func peerInTrustedProxies(remoteAddr string, trusted []*net.IPNet) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// parseGroups splits a comma-separated header value into trimmed, non-empty group
// names. Order is preserved.
func parseGroups(header string) []string {
	parts := strings.Split(header, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
