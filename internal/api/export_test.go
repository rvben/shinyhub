package api

import "net/http"

// SetAppMutationAuthorizedHook installs f to be called once a request that
// changes an app has been authorized for it, before it writes.
func (s *Server) SetAppMutationAuthorizedHook(f func(r *http.Request)) {
	s.appMutationAuthorized = f
}
