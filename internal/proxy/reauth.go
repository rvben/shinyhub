package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
)

// ConnPrincipal is the identity an open response or an upgraded (WebSocket)
// connection was admitted under. For a connection it is captured at the hijack,
// the last instant the request context still exists. Everything in it is
// comparable, so it doubles as a map key when a sweep decides one verdict per
// principal rather than one per connection.
//
// The proxy holds no store and no secret, so it cannot interpret these fields;
// it only carries them back to the injected Reauthorizer.
type ConnPrincipal struct {
	Slug                   string
	EntitlementAppID       int64
	EntitlementFingerprint string
	UserID                 int64 // 0 when the connection was admitted anonymously
	Role                   string
	SessionEpoch           int64
	JTI                    string
	ActorID                int64
	ActorRole              string
	ActorSessionEpoch      int64
	SupportAppID           int64
	RoutedAppID            int64
	SupportExpiresAt       time.Time
	// SessionExpiresAt is the immutable browser login deadline, not the
	// renewable JWT expiry. Cookie renewal never disconnects a working socket.
	SessionExpiresAt time.Time
}

// Reauthorizer re-decides whether a live upgraded connection or an open response
// may stay open.
//
// revoked=true requests closure, including when business permissions can no
// longer be verified. A non-nil error keeps the connection; the authorizer must
// explicitly choose closure for permission snapshots that require fail-closed
// behavior.
type Reauthorizer func(ConnPrincipal) (revoked bool, reason string, err error)

// connPrincipal reads the identity the access middleware attached to this
// request. An anonymous request on a public app yields the zero principal,
// which is exactly right: there is no identity to revoke, only the app's
// openness to re-check.
func connPrincipal(r *http.Request, slug string, routedAppID int64) ConnPrincipal {
	p := ConnPrincipal{Slug: slug, RoutedAppID: routedAppID}
	if u := auth.UserFromContext(r.Context()); u != nil {
		if u.EntitlementAppID > 0 && u.EntitlementAppID == routedAppID {
			p.EntitlementAppID = u.EntitlementAppID
			p.EntitlementFingerprint = auth.EntitlementFingerprint(u.Entitlements)
		}
		p.UserID = u.ID
		p.Role = u.Role
		p.SessionEpoch = u.TokenEpoch
		if support := u.SupportSession; support != nil {
			p.ActorID = support.ActorID
			p.ActorRole = string(auth.RoleAdmin)
			p.ActorSessionEpoch = support.ActorTokenEpoch
			p.SupportAppID = support.AppID
			p.SupportExpiresAt = support.ExpiresAt
		}
	}
	if t := auth.TokenInfoFromContext(r.Context()); t != nil {
		p.JTI = t.JTI
	}
	return p
}

// responseTracker is the registry of the responses this instance is sending.
// An app decides how long a response takes: a server-sent event stream, a long
// poll or a generated download can outlive the access it was admitted with just
// as a WebSocket can.
type responseTracker struct {
	mu   sync.Mutex
	open map[*openResponse]struct{}
}

type openResponse struct {
	principal ConnPrincipal
	end       context.CancelCauseFunc
}

// errAccessWithdrawn is why a request ends when the recheck cancels it or its
// login or support session runs out.
var errAccessWithdrawn = errors.New("access to the app was withdrawn")

// refuseWithdrawn answers a request that lost its access before the app had, and
// reports whether it was one. The failure is not the app's, so nothing waits for
// the app or wakes it.
func refuseWithdrawn(w http.ResponseWriter, r *http.Request) bool {
	if !errors.Is(context.Cause(r.Context()), errAccessWithdrawn) {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Your access to this app has ended.", http.StatusForbidden)
	return true
}

func (t *responseTracker) add(principal ConnPrincipal, end context.CancelCauseFunc) *openResponse {
	o := &openResponse{principal: principal, end: end}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.open == nil {
		t.open = make(map[*openResponse]struct{})
	}
	t.open[o] = struct{}{}
	return o
}

func (t *responseTracker) remove(o *openResponse) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.open, o)
}

func (t *responseTracker) snapshot() []*openResponse {
	t.mu.Lock()
	defer t.mu.Unlock()
	open := make([]*openResponse, 0, len(t.open))
	for o := range t.open {
		open = append(open, o)
	}
	return open
}

// recheckWhileOpen makes the response to r one the session recheck can end,
// until done is called or the request becomes an upgraded connection, which
// connTracker holds from then on. Ending it cancels the returned request, so the
// reverse proxy drops the backend request and aborts what the visitor receives,
// or calls its error handler, which starts with refuseWithdrawn, when the app
// has not answered yet.
//
// A call ShinyHub makes itself, to probe an app or for an API client, is left
// out: it has a timeout of its own, and its identity is not a browser session
// the recheck could judge.
func (p *Proxy) recheckWhileOpen(rec *statusRecorder, r *http.Request, slug string, routedAppID int64) (_ *http.Request, done func()) {
	if IsPlatformProbe(r.Context()) || auth.CredentialInfoFromContext(r.Context()) != nil {
		return r, func() {}
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	r = r.WithContext(ctx)
	response := p.responses.add(connPrincipal(r, slug, routedAppID), cancel)
	if track := rec.trackHijack; track != nil {
		rec.trackHijack = func(c net.Conn) net.Conn {
			p.responses.remove(response)
			return track(c)
		}
	}
	return r, func() {
		p.responses.remove(response)
		cancel(nil)
	}
}

// RecheckSessions re-runs fn over every live upgraded connection and every
// response still being sent, and force-closes the ones whose access has lapsed.
// It returns how many it closed.
//
// Connections sharing a principal are decided once per pass: a user with eight
// tabs open on one app costs one decision, not eight.
//
// A lapsed connection is closed at the socket, without a WebSocket close frame.
// The proxy's copy loops own the write side of a live tunnel, so injecting a
// frame here would risk interleaving with a partially written one and corrupting
// the stream. The client sees a dropped connection, reconnects, and meets the
// access middleware - which now denies it, with the proper 401/403 page. This is
// the same close the shutdown drain performs.
func (p *Proxy) RecheckSessions(fn Reauthorizer) int {
	if fn == nil {
		return 0
	}
	verdicts := make(map[ConnPrincipal]bool)
	lapsed := func(principal ConnPrincipal) bool {
		revoked, decided := verdicts[principal]
		if !decided {
			revoked = p.recheckOne(fn, principal)
			verdicts[principal] = revoked
		}
		return revoked
	}
	closed := 0
	for _, c := range p.conns.snapshot() {
		if lapsed(c.principal) {
			_ = c.closeWithReason("access_revoked")
			closed++
		}
	}
	for _, response := range p.responses.snapshot() {
		if lapsed(response.principal) {
			response.end(errAccessWithdrawn)
			closed++
		}
	}
	return closed
}

// recheckOne reports whether to close every connection and response held by this
// principal. It logs the decision once per principal so a user with many tabs
// produces one line, not one per tab.
func (p *Proxy) recheckOne(fn Reauthorizer, principal ConnPrincipal) bool {
	revoked, reason, err := fn(principal)
	if err != nil {
		slog.Warn("session recheck failed, keeping connections",
			"slug", principal.Slug, "user_id", principal.UserID, "err", err)
		return false
	}
	if !revoked {
		return false
	}
	if reason == "" {
		reason = "access revoked"
	}
	slog.Info("closing app connections: access revoked",
		"slug", principal.Slug, "user_id", principal.UserID, "reason", reason)
	return true
}

// StartSessionRecheck re-runs fn over this instance's live upgraded connections
// and open responses every interval, until ctx is done. A non-positive interval
// or a nil fn disables it and returns immediately.
//
// It is deliberately NOT gated on control-plane ownership. Every instance holds
// its own hijacked connections and no other instance can reach them, so a
// standby must sweep its own exactly as the owner does. That is also why
// revocation is handled by a sweep at all rather than by closing connections at
// each revocation site: the instance processing a revocation generally does not
// hold the connections it revokes.
func (p *Proxy) StartSessionRecheck(ctx context.Context, interval time.Duration, fn Reauthorizer) {
	if interval <= 0 || fn == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n := p.RecheckSessions(fn); n > 0 {
				slog.Info("session recheck closed app connections", "count", n)
			}
		}
	}
}
