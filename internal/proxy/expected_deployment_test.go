package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/rvben/shinyhub/internal/config"
)

func TestExpectedDeploymentRoutesOnlyToAuthorizedBackend(t *testing.T) {
	for _, mode := range []string{"multiplex", "grouped", "bound_grouped"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int64
			app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer app.Close()
			p := New()
			p.SetPoolSize("reports", 1)
			p.SetPoolAppID("reports", 42)
			var err error
			if mode == "multiplex" {
				err = p.RegisterReplica("reports", 0, app.URL, nil, 7, 42)
			} else {
				p.SetPoolMode("reports", config.IsolationGrouped, 12, 1)
				slot := p.reserveWorker("reports", "")
				err = p.RegisterElasticWorker("reports", slot, app.URL, nil, 7, 42)
			}
			if err != nil {
				t.Fatal(err)
			}
			var cookies []*http.Cookie
			for _, tc := range []struct {
				appID, deployID int64
				want            int
			}{{42, 7, 204}, {45, 7, 409}, {42, 8, 409}, {0, 0, 409}} {
				req := httptest.NewRequest(http.MethodPost, "/app/reports/mcp", nil)
				req = req.WithContext(WithExpectedDeployment(req.Context(), tc.appID, tc.deployID))
				for _, c := range cookies {
					req.AddCookie(c)
				}
				rec := httptest.NewRecorder()
				p.ServeHTTP(rec, req)
				if rec.Code != tc.want {
					t.Fatalf("app %d deployment %d: status %d, want %d", tc.appID, tc.deployID, rec.Code, tc.want)
				}
				if mode == "bound_grouped" && cookies == nil {
					cookies = rec.Result().Cookies()
				}
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("forwarded %d requests, want one", n)
			}
		})
	}
}
