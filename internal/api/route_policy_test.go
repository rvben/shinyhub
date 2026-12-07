package api_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
)

// nonStandardRoutePolicies is every /api route that does not take
// api.PolicyStandard. Lifting the timeout or the body cap from a route removes
// a slow-client and memory bound, so each entry is a deliberate decision.
var nonStandardRoutePolicies = map[string]api.RoutePolicy{
	// Bundle and data uploads: arbitrary size, capped by the handler.
	"POST /api/apps/{slug}/deploy": api.PolicyUpload,
	"POST /api/apps/{slug}/drafts": api.PolicyUpload,
	"PUT /api/apps/{slug}/data/*":  api.PolicyUpload,
	// Pool swaps under the app's deploy lock.
	"POST /api/apps/{slug}/restart":  api.PolicyLongOperation,
	"POST /api/apps/{slug}/stop":     api.PolicyLongOperation,
	"POST /api/apps/{slug}/rollback": api.PolicyLongOperation,
	"PUT /api/apps/{slug}/rollback":  api.PolicyLongOperation,
	// Server-sent log tails.
	"GET /api/apps/{slug}/logs":                              api.PolicyStream,
	"GET /api/apps/{slug}/schedules/{id}/runs/{run_id}/logs": api.PolicyStream,
}

// Every registered route resolves to the policy it declared, and only the
// routes listed above escape the standard bounds. A route registered around
// the policy table has no declared policy and fails here.
func TestEveryAPIRouteHasItsDeclaredPolicy(t *testing.T) {
	srv, _ := newTestServer(t)
	routes := apiRoutes(t, srv.Router())
	if len(routes) < 100 {
		t.Fatalf("only %d routes enumerated; the walk is not seeing the API", len(routes))
	}

	seen := make(map[string]bool, len(routes))
	for _, route := range routes {
		seen[route] = true
		method, pattern, _ := strings.Cut(route, " ")
		if !srv.HasDeclaredRoutePolicy(method, pattern) {
			t.Errorf("%s was registered without a route policy", route)
			continue
		}
		want, exempt := nonStandardRoutePolicies[route]
		if !exempt {
			want = api.PolicyStandard
		}
		got := srv.RoutePolicy(method, concretePath(pattern, "1"))
		if got != want {
			t.Errorf("%s resolves to policy %q, want %q (list it in nonStandardRoutePolicies only if it must escape the standard bounds)", route, got.Name, want.Name)
		}
	}
	for route := range nonStandardRoutePolicies {
		if !seen[route] {
			t.Errorf("nonStandardRoutePolicies lists %s, which is not registered", route)
		}
	}
}

// A request is classified by the route it resolves to, never by what its path
// happens to contain.
func TestRoutePolicyFollowsTheMatchedRoute(t *testing.T) {
	srv, _ := newTestServer(t)
	cases := []struct {
		name   string
		method string
		path   string
		want   api.RoutePolicy
	}{
		{"nested data upload", http.MethodPut, "/api/apps/my-cool-app/data/sub/dir/file.bin", api.PolicyUpload},
		{"data upload naming no file", http.MethodPut, "/api/apps/myapp/data/", api.PolicyStandard},
		{"data download", http.MethodGet, "/api/apps/myapp/data/file.bin", api.PolicyStandard},
		{"data delete", http.MethodDelete, "/api/apps/myapp/data/file.bin", api.PolicyStandard},
		{"data list", http.MethodGet, "/api/apps/myapp/data", api.PolicyStandard},
		{"draft list", http.MethodGet, "/api/apps/myapp/drafts", api.PolicyStandard},
		{"draft promote", http.MethodPost, "/api/apps/myapp/drafts/abc123/promote", api.PolicyStandard},
		{"log sources", http.MethodGet, "/api/apps/myapp/logs/sources", api.PolicyStandard},
		{"sleep", http.MethodPost, "/api/apps/myapp/sleep", api.PolicyStandard},

		// A lifecycle verb under the wrong method resolves to no route.
		{"restart GET", http.MethodGet, "/api/apps/myapp/restart", api.PolicyStandard},
		{"deploy GET", http.MethodGet, "/api/apps/myapp/deploy", api.PolicyStandard},
		{"stop DELETE", http.MethodDelete, "/api/apps/myapp/stop", api.PolicyStandard},
		{"logs POST", http.MethodPost, "/api/apps/myapp/logs", api.PolicyStandard},
		{"run logs POST", http.MethodPost, "/api/apps/myapp/schedules/7/runs/42/logs", api.PolicyStandard},

		// A parameter that spells an exempt word stays bounded.
		{"env key named restart", http.MethodPut, "/api/apps/myapp/env/restart", api.PolicyStandard},
		{"env key named deploy", http.MethodDelete, "/api/apps/myapp/env/deploy", api.PolicyStandard},
		{"app slug named data", http.MethodPatch, "/api/apps/data", api.PolicyStandard},
		{"app slug named logs", http.MethodGet, "/api/apps/logs", api.PolicyStandard},

		{"unknown route", http.MethodPost, "/api/cluster/stop", api.PolicyStandard},
		{"login", http.MethodPost, "/api/auth/login", api.PolicyStandard},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := srv.RoutePolicy(tc.method, tc.path); got != tc.want {
				t.Errorf("RoutePolicy(%s %s) = %q, want %q", tc.method, tc.path, got.Name, tc.want.Name)
			}
		})
	}
}

// LimitBody caps a request body at its route's MaxBody and leaves an upload
// route's body to the handler's own limit.
func TestLimitBodyAppliesTheRoutePolicy(t *testing.T) {
	srv, _ := newTestServer(t)
	var readN int
	var readErr error
	h := srv.LimitBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		readN, readErr = len(b), err
	}))
	oversize := bytes.Repeat([]byte("a"), api.MaxJSONBody+1)

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPatch, "/api/apps/myapp", bytes.NewReader(oversize)))
	var tooLarge *http.MaxBytesError
	if !errors.As(readErr, &tooLarge) {
		t.Errorf("standard route read %d bytes with error %v, want the %d-byte cap to refuse the body", readN, readErr, api.MaxJSONBody)
	}

	for _, upload := range []struct{ method, path string }{
		{http.MethodPost, "/api/apps/myapp/deploy"},
		{http.MethodPost, "/api/apps/myapp/drafts"},
		{http.MethodPut, "/api/apps/myapp/data/big.csv"},
	} {
		readN, readErr = 0, nil
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(upload.method, upload.path, bytes.NewReader(oversize)))
		if readErr != nil || readN != len(oversize) {
			t.Errorf("%s %s read %d of %d bytes with error %v, want the whole body left to the handler's own limit", upload.method, upload.path, readN, len(oversize), readErr)
		}
	}
}

// LimitDuration hands a bounded route a context with a deadline and leaves an
// unbounded route's context without one.
func TestLimitDurationAppliesTheRoutePolicy(t *testing.T) {
	srv, _ := newTestServer(t)
	var hasDeadline bool
	h := srv.LimitDuration(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasDeadline = r.Context().Deadline()
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/apps/myapp", nil))
	if !hasDeadline {
		t.Error("a standard route ran without a deadline")
	}
	for _, unbounded := range []struct{ method, path string }{
		{http.MethodGet, "/api/apps/myapp/logs"},
		{http.MethodPost, "/api/apps/myapp/restart"},
		{http.MethodPost, "/api/apps/myapp/deploy"},
	} {
		hasDeadline = true
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(unbounded.method, unbounded.path, nil))
		if hasDeadline {
			t.Errorf("%s %s ran under a deadline; its policy is unbounded", unbounded.method, unbounded.path)
		}
	}
}
