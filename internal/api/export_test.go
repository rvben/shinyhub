package api

import (
	"net/http"
	"time"
)

// SetAppMutationAuthorizedHook installs f to be called once a request that
// changes an app has been authorized for it, before it writes.
func (s *Server) SetAppMutationAuthorizedHook(f func(r *http.Request)) {
	s.appMutationAuthorized = f
}

// SetLogHeartbeat sets how often a followed log sends a heartbeat and checks
// that its reader may still read it.
func (s *Server) SetLogHeartbeat(every time.Duration) { s.logHeartbeat = every }
