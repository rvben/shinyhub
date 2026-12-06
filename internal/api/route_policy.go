package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

// RoutePolicy is the transport budget of one /api route: how long a request
// may run and how large its body may be. A route declares its policy where it
// is registered, and the middlewares that enforce the budget read it from
// there, so a new route cannot be bounded by one layer and exempted by another.
type RoutePolicy struct {
	// Name identifies the policy in tests and diagnostics.
	Name string
	// Timeout bounds the whole request. Zero means unbounded: no per-request
	// timeout and no connection read or write deadline.
	Timeout time.Duration
	// MaxBody caps the request body in bytes. Zero means the handler applies
	// its own limit.
	MaxBody int64
}

// Unbounded reports whether requests under this policy run without a deadline.
func (p RoutePolicy) Unbounded() bool { return p.Timeout == 0 }

// MaxJSONBody caps the request body of an ordinary JSON endpoint so a
// malicious or buggy client cannot exhaust server memory with one request.
const MaxJSONBody = 4 << 20 // 4 MiB

var (
	// PolicyStandard bounds an ordinary request/response endpoint, so a slow
	// handler or a slow client cannot pin a goroutine indefinitely.
	PolicyStandard = RoutePolicy{Name: "standard", Timeout: 30 * time.Second, MaxBody: MaxJSONBody}

	// PolicyStream is a response that stays open by design, such as a
	// server-sent log tail.
	PolicyStream = RoutePolicy{Name: "stream", MaxBody: MaxJSONBody}

	// PolicyLongOperation is a pool swap that stops and relaunches replicas
	// under the app's deploy lock and can outlast any fixed timeout. Cutting
	// the response short would report "request timeout" while the swap keeps
	// changing runtime and database state.
	PolicyLongOperation = RoutePolicy{Name: "long-operation", MaxBody: MaxJSONBody}

	// PolicyUpload streams an arbitrarily large body (a bundle or a data
	// file) that the handler caps itself. A timeout would swap the response
	// writer mid-stream and leave the client with an ambiguous result.
	PolicyUpload = RoutePolicy{Name: "upload"}
)

// anyMethod keys a route registered for every method.
const anyMethod = "*"

// policyRouter is a chi.Router that records the policy of every route
// registered through it. Routers derived from it (With, Group) record into
// the same table under the same policy unless withPolicy overrides it.
type policyRouter struct {
	chi.Router
	policy RoutePolicy
	table  map[string]RoutePolicy
}

func newPolicyRouter(r chi.Router, policy RoutePolicy) policyRouter {
	return policyRouter{Router: r, policy: policy, table: make(map[string]RoutePolicy)}
}

// withPolicy returns r registering its routes under policy. r must derive
// from the server's policyRouter.
func withPolicy(r chi.Router, policy RoutePolicy) chi.Router {
	p, ok := r.(policyRouter)
	if !ok {
		panic(fmt.Sprintf("api: withPolicy on %T, which does not record route policies", r))
	}
	p.policy = policy
	return p
}

func (p policyRouter) derive(r chi.Router) chi.Router {
	p.Router = r
	return p
}

func (p policyRouter) record(method, pattern string) {
	p.table[method+" "+pattern] = p.policy
}

func (p policyRouter) With(middlewares ...func(http.Handler) http.Handler) chi.Router {
	return p.derive(p.Router.With(middlewares...))
}

func (p policyRouter) Group(fn func(r chi.Router)) chi.Router {
	return p.derive(p.Router.Group(func(r chi.Router) {
		if fn != nil {
			fn(p.derive(r))
		}
	}))
}

// Route and Mount attach a sub-router whose routes this table cannot see, so
// they are refused rather than left without a policy.
func (p policyRouter) Route(pattern string, _ func(r chi.Router)) chi.Router {
	panic("api: Route(" + pattern + ") bypasses the route policy table; register the routes with their full pattern")
}

func (p policyRouter) Mount(pattern string, _ http.Handler) {
	panic("api: Mount(" + pattern + ") bypasses the route policy table; register the routes with their full pattern")
}

func (p policyRouter) Handle(pattern string, h http.Handler) {
	p.record(anyMethod, pattern)
	p.Router.Handle(pattern, h)
}

func (p policyRouter) HandleFunc(pattern string, h http.HandlerFunc) {
	p.record(anyMethod, pattern)
	p.Router.HandleFunc(pattern, h)
}

func (p policyRouter) Method(method, pattern string, h http.Handler) {
	p.record(method, pattern)
	p.Router.Method(method, pattern, h)
}

func (p policyRouter) MethodFunc(method, pattern string, h http.HandlerFunc) {
	p.record(method, pattern)
	p.Router.MethodFunc(method, pattern, h)
}

func (p policyRouter) Connect(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodConnect, pattern, h)
}

func (p policyRouter) Delete(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodDelete, pattern, h)
}

func (p policyRouter) Get(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodGet, pattern, h)
}

func (p policyRouter) Head(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodHead, pattern, h)
}

func (p policyRouter) Options(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodOptions, pattern, h)
}

func (p policyRouter) Patch(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodPatch, pattern, h)
}

func (p policyRouter) Post(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodPost, pattern, h)
}

func (p policyRouter) Put(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodPut, pattern, h)
}

func (p policyRouter) Trace(pattern string, h http.HandlerFunc) {
	p.MethodFunc(http.MethodTrace, pattern, h)
}

// HasDeclaredRoutePolicy reports whether the route registered for method and
// pattern recorded a policy, as opposed to resolving to the fallback.
func (s *Server) HasDeclaredRoutePolicy(method, pattern string) bool {
	_, ok := s.routePolicies[method+" "+pattern]
	if !ok {
		_, ok = s.routePolicies[anyMethod+" "+pattern]
	}
	return ok
}

// RoutePolicy returns the policy of the route that method and path resolve to.
// A request no route matches is answered by the router's own 404 or 405 and
// gets PolicyStandard.
func (s *Server) RoutePolicy(method, path string) RoutePolicy {
	rc := chi.NewRouteContext()
	if !s.router.Match(rc, method, path) {
		return PolicyStandard
	}
	pattern := rc.RoutePattern()
	if p, ok := s.routePolicies[method+" "+pattern]; ok {
		return p
	}
	if p, ok := s.routePolicies[anyMethod+" "+pattern]; ok {
		return p
	}
	return PolicyStandard
}

type routePolicyKey struct{}

// requestPolicy resolves the request's policy once and carries it in the
// request context for the inner layers of the /api chain.
func (s *Server) requestPolicy(r *http.Request) (RoutePolicy, *http.Request) {
	if p, ok := r.Context().Value(routePolicyKey{}).(RoutePolicy); ok {
		return p, r
	}
	p := s.RoutePolicy(r.Method, r.URL.Path)
	return p, r.WithContext(context.WithValue(r.Context(), routePolicyKey{}, p))
}

// LimitBody caps each request body at its route's MaxBody. It belongs
// outermost on the /api chain so it wraps the raw request body before any
// inner layer reads it.
func (s *Server) LimitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		policy, r := s.requestPolicy(r)
		if r.Body != nil && policy.MaxBody > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, policy.MaxBody)
		}
		next.ServeHTTP(w, r)
	})
}

// LimitDuration answers 503 "request timeout" when a request outlives its
// route's Timeout. Unbounded routes pass through untouched.
func (s *Server) LimitDuration(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		policy, r := s.requestPolicy(r)
		if policy.Unbounded() {
			next.ServeHTTP(w, r)
			return
		}
		http.TimeoutHandler(next, policy.Timeout, `{"error":"request timeout"}`).ServeHTTP(w, r)
	})
}
