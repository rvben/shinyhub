package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/originhost"
)

const (
	mcpResourceMetadata = "/.well-known/oauth-protected-resource/api/mcp"
	mcpAuthorize        = "/api/mcp/oauth/authorize"
	mcpRegister         = "/api/mcp/oauth/register"
	mcpToken            = "/api/mcp/oauth/token"
	mcpAnalyticsScope   = "mcp:analytics"
	mcpAccessPrefix     = "shmcp1."
)

var pkceVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func secureOAuthURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "#\\*") || strings.Contains(u.Path, "\\") {
		return nil, false
	}
	ip := net.ParseIP(u.Hostname())
	return u, u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "localhost" || ip.IsLoopback()))
}

// The configured control origin binds discovery, grants and bearer tokens.
// Request headers cannot select their audience or the redirect after login.
func (s *Server) mcpOrigin() string {
	origin := strings.TrimRight(s.cfg.Server.BaseURL, "/")
	u, ok := secureOAuthURL(origin)
	if !ok || u.Path != "" || u.RawQuery != "" || u.ForceQuery {
		return ""
	}
	host, err := originhost.Hostname(u.Host)
	if err != nil {
		return ""
	}
	port := u.Port()
	if port != "" && !(u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80") {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host
}

func (s *Server) registerMCPOAuth(r chi.Router) {
	origin := s.mcpOrigin()
	if origin == "" || !s.cfg.Server.MCPEnabled() {
		return
	}
	resource := origin + "/api/mcp"
	r.Get(mcpResourceMetadata, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":                 resource,
			"authorization_servers":    []string{origin},
			"scopes_supported":         []string{mcpAnalyticsScope},
			"bearer_methods_supported": []string{"header"},
		})
	})
	r.Get("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                 origin,
			"authorization_endpoint": origin + mcpAuthorize,
			"authorization_response_iss_parameter_supported": true,
			"token_endpoint":                        origin + mcpToken,
			"registration_endpoint":                 origin + mcpRegister,
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code"},
			"code_challenge_methods_supported":      []string{"S256"},
			"scopes_supported":                      []string{mcpAnalyticsScope},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})
	r.With(s.rateLimitByIP(s.tokenLimiter)).Post(mcpRegister, s.registerMCPClient)
	r.Get(mcpAuthorize, s.authorizeMCPClient)
	r.With(s.rateLimitByIP(s.tokenLimiter)).Post(mcpAuthorize, s.authorizeMCPClient)
	r.With(s.rateLimitByIP(s.tokenLimiter)).Post(mcpToken, s.exchangeMCPGrant)
}

func mcpOAuthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code})
}

func (s *Server) mcpMAC(purpose, data string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.Auth.Secret))
	fmt.Fprintf(mac, "shinyhub-mcp-oauth-v1\x00%s\x00%s\x00%s", s.mcpOrigin(), purpose, data)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Separate MAC domains keep client registrations and access tokens disjoint
// from each other and from ordinary ShinyHub credentials.
func (s *Server) signMCPValue(purpose string, value any) (string, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(b)
	return body + "." + s.mcpMAC(purpose, body), nil
}
func (s *Server) readMCPValue(purpose, encoded string, dest any) bool {
	body, sig, ok := strings.Cut(encoded, ".")
	if !ok || len(body) > 12288 || !hmac.Equal([]byte(sig), []byte(s.mcpMAC(purpose, body))) {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(body)
	return err == nil && json.Unmarshal(b, dest) == nil
}

type mcpClientRegistration struct {
	ID        string   `json:"id"`
	Name      string   `json:"client_name"`
	Redirects []string `json:"redirect_uris"`
}

func (s *Server) registerMCPClient(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
		Grants    []string `json:"grant_types"`
		Responses []string `json:"response_types"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req)
	publicClient := req.Method == "" || req.Method == "none"
	codeGrant := len(req.Grants) == 0 || slices.Contains(req.Grants, "authorization_code")
	codeResponse := len(req.Responses) == 0 || slices.Equal(req.Responses, []string{"code"})
	if err != nil || !publicClient || !codeGrant || !codeResponse ||
		len(req.Redirects) == 0 || len(req.Redirects) > 8 || len(req.Name) > 128 {
		mcpOAuthError(w, 400, "invalid_client_metadata")
		return
	}
	for _, uri := range req.Redirects {
		if _, ok := secureOAuthURL(uri); !ok || len(uri) > 1024 {
			mcpOAuthError(w, 400, "invalid_redirect_uri")
			return
		}
	}
	clientID, err := s.signMCPValue("client", mcpClientRegistration{rand.Text(), req.Name, req.Redirects})
	if err != nil {
		mcpOAuthError(w, 500, "server_error")
		return
	}
	if len(clientID) > 8192 {
		mcpOAuthError(w, 400, "invalid_client_metadata")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": clientID, "client_name": req.Name,
		"redirect_uris": req.Redirects, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code"}, "response_types": []string{"code"},
		"scope": mcpAnalyticsScope,
	})
}

var mcpConsent = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect to ShinyHub</title>
<link rel="stylesheet" href="/static/style.css" referrerpolicy="no-referrer"></head>
<body><main class="connection-consent login-box" aria-labelledby="consent-title">
<h1 id="consent-title">Connect to ShinyHub</h1>
<p>Signed in as <strong><bdi>{{.Username}}</bdi></strong>.</p>
<p>{{if .Client}}<strong><bdi>{{.Client}}</bdi></strong>{{else}}This client{{end}} requests access to your dashboards.</p>
<ul>
<li>List the apps you can access and read their schedule status.</li>
<li>Read published dashboard reports and run published analytical tools. The client receives the results.</li>
</ul>
<p>Your browser will return to the client automatically. Only allow access if you recognize the client and its return address.</p>
<code dir="ltr">{{.Redirect}}</code>
<form method="post">
<input type="hidden" name="confirmation" value="{{.Confirmation}}">
<button class="btn-primary" name="choice" value="allow">Allow access</button>
<button class="btn-row" name="choice" value="deny">Deny</button>
</form>
</main></body></html>`))

type mcpGrant struct {
	UserID  int64  `json:"uid"`
	Epoch   int64  `json:"epoch"`
	Session string `json:"session"`
	Expires int64  `json:"exp"`
}

func (s *Server) authorizeMCPClient(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	params, err := url.ParseQuery(r.URL.RawQuery)
	var client mcpClientRegistration
	if err != nil || len(r.URL.RawQuery) > 16384 || !s.readMCPValue("client", params.Get("client_id"), &client) || !slices.Contains(client.Redirects, params.Get("redirect_uri")) {
		mcpOAuthError(w, 400, "invalid_request")
		return
	}
	for _, values := range params {
		if len(values) != 1 {
			mcpOAuthError(w, 400, "invalid_request")
			return
		}
	}
	challenge, err := base64.RawURLEncoding.Strict().DecodeString(params.Get("code_challenge"))
	if params.Get("response_type") != "code" || params.Get("code_challenge_method") != "S256" || err != nil || len(challenge) != sha256.Size || params.Get("resource") != s.mcpOrigin()+"/api/mcp" || (params.Get("scope") != "" && params.Get("scope") != mcpAnalyticsScope) {
		mcpOAuthError(w, 400, "invalid_request")
		return
	}
	u, session, err := s.mcpConsentIdentity(r)
	if err != nil || u == nil || session == nil || session.JTI == "" || u.SupportSession != nil || u.IsServiceAccount() || u.HasAppScopeRestriction() || !auth.IsValidGlobalRole(u.Role) {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		} else {
			mcpOAuthError(w, 401, "access_denied")
		}
		return
	}
	confirmation := s.mcpMAC("consent", session.JTI+"\x00"+r.URL.RawQuery)
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = mcpConsent.Execute(w, map[string]string{"Username": u.Username, "Client": client.Name, "Redirect": params.Get("redirect_uri"), "Confirmation": confirmation})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if r.Header.Get("Origin") != s.mcpOrigin() || r.ParseForm() != nil || !hmac.Equal([]byte(r.PostForm.Get("confirmation")), []byte(confirmation)) {
		mcpOAuthError(w, 403, "access_denied")
		return
	}
	redirect, _ := url.Parse(params.Get("redirect_uri"))
	out := redirect.Query()
	if state := params.Get("state"); state != "" {
		out.Set("state", state)
	}
	out.Set("iss", s.mcpOrigin())
	if r.PostForm.Get("choice") != "allow" {
		out.Set("error", "access_denied")
	} else {
		grant := mcpGrant{u.ID, u.TokenEpoch, session.JTI, session.ExpiresAt.Unix()}
		data, err := json.Marshal(grant)
		code := rand.Text()
		binding := s.grantBinding(params.Get("client_id"), params.Get("redirect_uri"), params.Get("code_challenge"))
		if err != nil || s.store.CreateOAuthStateWithReturnPath(s.mcpMAC("code", code), binding, string(data)) != nil {
			mcpOAuthError(w, 500, "server_error")
			return
		}
		s.logAuditEvent(r, db.AuditEventParams{UserID: &u.ID, Action: "authorize_mcp_client", ResourceType: "token", ResourceID: client.ID, IPAddress: s.ClientIP(r), Detail: db.AuditDetail(map[string]any{"client_name": client.Name, "redirect_host": redirect.Host, "scope": mcpAnalyticsScope})})
		out.Set("code", code)
	}
	redirect.RawQuery = out.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusSeeOther)
}

// Only an authenticated browser family may delegate access. A forward-auth
// family takes precedence over any unrelated native cookie on the request.
func (s *Server) mcpConsentIdentity(r *http.Request) (*auth.ContextUser, *auth.TokenInfo, error) {
	if _, err := r.Cookie(auth.SupportSessionCookieName); err == nil {
		return nil, nil, auth.ErrSupportSessionScope
	}
	if auth.ForwardAuthFromContext(r.Context()) {
		return auth.UserFromContext(r.Context()), auth.TokenInfoFromContext(r.Context()), nil
	}
	return auth.AuthenticateBrowserSession(r, s.cfg.Auth.Secret, s.userLookup, s.revocationChecker())
}

func (s *Server) grantBinding(clientID, redirect, challenge string) string {
	return "mcp:" + s.mcpMAC("pkce", clientID+"\x00"+redirect+"\x00"+challenge)
}

func (s *Server) exchangeMCPGrant(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32768)
	if r.ParseForm() != nil {
		mcpOAuthError(w, 400, "invalid_request")
		return
	}
	p := r.PostForm
	for _, v := range p {
		if len(v) != 1 {
			mcpOAuthError(w, 400, "invalid_request")
			return
		}
	}
	if p.Get("grant_type") != "authorization_code" {
		mcpOAuthError(w, 400, "unsupported_grant_type")
		return
	}
	if p.Get("resource") != s.mcpOrigin()+"/api/mcp" {
		mcpOAuthError(w, 400, "invalid_target")
		return
	}
	if !pkceVerifier.MatchString(p.Get("code_verifier")) {
		mcpOAuthError(w, 400, "invalid_grant")
		return
	}
	hash := sha256.Sum256([]byte(p.Get("code_verifier")))
	binding := s.grantBinding(p.Get("client_id"), p.Get("redirect_uri"), base64.RawURLEncoding.EncodeToString(hash[:]))
	data, err := s.store.ConsumeOAuthStateWithReturnPath(s.mcpMAC("code", p.Get("code")), binding)
	var grant mcpGrant
	if err != nil || json.Unmarshal([]byte(data), &grant) != nil || s.liveMCPUser(grant) == nil {
		mcpOAuthError(w, 400, "invalid_grant")
		return
	}
	now := time.Now()
	grant.Expires = min(grant.Expires, now.Add(time.Hour).Unix())
	value, err := s.signMCPValue("access", grant)
	if err != nil {
		mcpOAuthError(w, 500, "server_error")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, 200, map[string]any{"access_token": mcpAccessPrefix + value, "token_type": "Bearer", "expires_in": grant.Expires - now.Unix(), "scope": mcpAnalyticsScope})
}

func (s *Server) liveMCPUser(g mcpGrant) *auth.ContextUser {
	if g.Expires <= time.Now().Unix() || g.Session == "" {
		return nil
	}
	revoked, err := s.store.IsTokenRevoked(g.Session)
	if err != nil || revoked {
		return nil
	}
	u, err := s.userLookup(g.UserID)
	if err != nil || u == nil || u.TokenEpoch != g.Epoch || u.IsServiceAccount() || !auth.IsValidGlobalRole(u.Role) {
		return nil
	}
	return u
}

func (s *Server) mcpOAuth(bearer func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	origin := s.mcpOrigin()
	if origin == "" {
		return bearer
	}
	return func(next http.Handler) http.Handler {
		legacy := bearer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Del("WWW-Authenticate"); next.ServeHTTP(w, r) }))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s%s", scope="%s"`, origin, mcpResourceMetadata, mcpAnalyticsScope))
			scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			if !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(value, mcpAccessPrefix) {
				legacy.ServeHTTP(w, r)
				return
			}
			var grant mcpGrant
			if s.readMCPValue("access", strings.TrimPrefix(value, mcpAccessPrefix), &grant) {
				if u := s.liveMCPUser(grant); u != nil {
					w.Header().Del("WWW-Authenticate")
					next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
					return
				}
			}
			w.Header().Set("WWW-Authenticate", w.Header().Get("WWW-Authenticate")+`, error="invalid_token"`)
			mcpOAuthError(w, 401, "invalid_token")
		})
	}
}
