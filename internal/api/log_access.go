package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// logHeartbeatInterval is how often a followed log sends a heartbeat and checks
// that its reader may still read it.
const logHeartbeatInterval = 15 * time.Second

// logFollow says how a log stream follows new output.
type logFollow struct {
	heartbeat time.Duration
	// allowed reports whether the reader may still read the log. The stream
	// ends at the first heartbeat for which it does not hold.
	allowed func() bool
}

// followLog follows a log of app for the caller of r, who has been authorized
// to manage it.
func (s *Server) followLog(r *http.Request, app *db.App) *logFollow {
	return &logFollow{heartbeat: s.logHeartbeat, allowed: func() bool { return s.mayKeepReadingLogs(r, app) }}
}

// mayKeepReadingLogs reports whether a new request with the credential of r
// would still be shown the logs of app. A check the database cannot answer
// leaves the stream open: an outage takes nothing away from the reader, and the
// next heartbeat checks again.
func (s *Server) mayKeepReadingLogs(r *http.Request, app *db.App) bool {
	if credentialExpired(r.Context(), time.Now()) {
		return false
	}
	allowed, err := s.canStillManageApp(r, app)
	if err != nil {
		slog.WarnContext(r.Context(), "log stream access check failed, keeping the stream", "slug", app.Slug, "err", err)
		return true
	}
	return allowed
}

// canStillManageApp is the decision of requireManageApp for a request that has
// been open for a while: the caller's credential still stands, and the caller
// still manages the same app.
func (s *Server) canStillManageApp(r *http.Request, app *db.App) (bool, error) {
	u, err := s.currentCaller(r)
	if errors.Is(err, errCallerRevoked) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	live, err := s.loadApp(app.Slug)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if live.ID != app.ID {
		return false, nil
	}
	return s.managesApp(u, live)
}

// credentialExpired reports whether the token or key a request was admitted
// with has run out.
func credentialExpired(ctx context.Context, now time.Time) bool {
	if credential := auth.CredentialInfoFromContext(ctx); credential != nil && credential.ExpiresAt != nil {
		return !now.Before(*credential.ExpiresAt)
	}
	token := auth.TokenInfoFromContext(ctx)
	return token != nil && !token.ExpiresAt.IsZero() && !now.Before(token.ExpiresAt)
}
