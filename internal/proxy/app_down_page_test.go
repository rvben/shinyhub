package proxy_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/proxy"
)

// A request for a crashed app (no live backend) gets a clear status page with a
// dashboard link - not the endlessly-retrying loading page. The recorded reason
// ends with the app's log tail, which only managers may read, so the page that
// every visitor of the app can open does not repeat it.
func TestServeMissPage_CrashedKeepsDiagnosticPrivate(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("broke", 1) // sized but no registered backend -> a miss
	p.SetAppStatusLookup(func(slug string) (string, string) {
		if slug == "broke" {
			return "crashed", "ModuleNotFoundError: No module named 'pandas'"
		}
		return "", ""
	})

	req := httptest.NewRequest(http.MethodGet, "/app/broke/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "This app crashed") {
		t.Error("crash page missing the heading")
	}
	if strings.Contains(body, "ModuleNotFoundError") {
		t.Error("crash page shows the app's log output to visitors")
	}
	if strings.Contains(body, `id="shinyhub-box"`) {
		t.Error("crashed app served the auto-retrying loading spinner instead of the crash page")
	}
	if !strings.Contains(body, `href="/apps/broke"`) {
		t.Error("crash page must link to the dashboard for Restart")
	}
}

// A stopped app gets a clear "stopped" page rather than the spinner.
func TestServeMissPage_StoppedShowsStopped(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("idle", 1)
	p.SetAppStatusLookup(func(_ string) (string, string) { return "stopped", "" })

	req := httptest.NewRequest(http.MethodGet, "/app/idle/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "This app is stopped") {
		t.Error("stopped page missing its message")
	}
}

// A hibernated app is mid-wake, so it keeps the auto-retrying loading page.
func TestServeMissPage_HibernatedServesLoadingPage(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("warm", 1)
	p.SetAppStatusLookup(func(_ string) (string, string) { return "hibernated", "" })

	req := httptest.NewRequest(http.MethodGet, "/app/warm/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (loading page)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `id="shinyhub-box"`) {
		t.Error("hibernated app must get the loading page, not a down page")
	}
}

// The generic loading page keeps its bounded give-up after the shell refactor:
// the time budget, the error copy, and the manual retry button must survive.
func TestLoadingPage_KeepsBoundedGiveUp(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("cold", 1) // sized but no backend, no status lookup -> loading page

	req := httptest.NewRequest(http.MethodGet, "/app/cold/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, needle := range []string{
		proxy.LoadingPageSentinel,
		"var BUDGET_MS = 60000",
		"App did not start",
		`id="shinyhub-retry"`,
		"window.location.reload",
	} {
		if !strings.Contains(body, needle) {
			t.Errorf("loading page missing %q", needle)
		}
	}
}

// A deployment is in flight: serve the deploy-aware wait page. It must
// auto-refresh, must clear the give-up deadline, and must not contain the
// give-up state that falsely reports "App did not start" mid-build.
func TestServeMissPage_DeployingServesDeployAwareWaitPage(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("ship", 1)
	p.SetAppStatusLookup(func(_ string) (string, string) { return "deploying", "" })

	req := httptest.NewRequest(http.MethodGet, "/app/ship/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, proxy.DeployingPageSentinel) {
		t.Error("deploying page missing its sentinel copy")
	}
	if !strings.Contains(body, "tabStore.removeItem") {
		t.Error("deploying page must clear the give-up deadline")
	}
	if !strings.Contains(body, "window.location.reload") {
		t.Error("deploying page must auto-refresh")
	}
	if strings.Contains(body, "App did not start") {
		t.Error("deploying page must not carry the give-up state; a long build would falsely report failure")
	}
	if strings.Contains(body, "This app is stopped") {
		t.Error("deploying app rendered the stopped page")
	}
}

// Only a page load can use a wait page. An upgrade, a mutation or a subresource
// would take a 200 with HTML in it for the app's own answer.
func TestServeMissPage_WaitPagesAnswerOnlyPageLoads(t *testing.T) {
	for _, status := range []string{"deploying", "hibernated"} {
		p := proxy.New()
		p.SetPoolSize("ship", 1)
		p.SetAppStatusLookup(func(string) (string, string) { return status, "" })
		for _, tc := range []struct {
			name, method string
			headers      map[string]string
			page         bool
		}{
			{"legacy client", http.MethodGet, nil, true},
			{"legacy head", http.MethodHead, nil, true},
			{"navigation", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "document", "Accept": "text/html"}, true},
			{"embedded page", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "iframe", "Sec-Fetch-Mode": "navigate", "Accept": "text/html"}, true},
			{"websocket", http.MethodGet, map[string]string{"Connection": "Upgrade", "Upgrade": "websocket"}, false},
			{"mutation", http.MethodPost, nil, false},
			{"script", http.MethodGet, map[string]string{"Sec-Fetch-Dest": "script", "Accept": "*/*"}, false},
			{"api call", http.MethodGet, map[string]string{"Accept": "application/json"}, false},
		} {
			t.Run(status+"/"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(tc.method, "/app/ship/data", nil)
				for name, value := range tc.headers {
					req.Header.Set(name, value)
				}
				rec := httptest.NewRecorder()
				p.ServeHTTP(rec, req)
				want := http.StatusServiceUnavailable
				if tc.page {
					want = http.StatusOK
				}
				if rec.Code != want {
					t.Errorf("status = %d, want %d", rec.Code, want)
				}
				if isPage := strings.Contains(rec.Body.String(), "<html"); isPage != tc.page {
					t.Errorf("answered a page = %v, want %v: %.120q", isPage, tc.page, rec.Body.String())
				}
				if got := rec.Header().Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
			})
		}
	}
}

// While a deployment is in flight the clustered on-miss sync must not fire:
// it could re-register stale replica rows for the pool the deploy just tore
// down (the background syncer still converges afterwards).
func TestServeMissPage_DeployingDoesNotSync(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("ship", 1)
	p.SetAppStatusLookup(func(_ string) (string, string) { return "deploying", "" })
	fired := make(chan string, 1)
	p.SetOnMissSync(func(slug string) { fired <- slug })

	req := httptest.NewRequest(http.MethodGet, "/app/ship/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	select {
	case slug := <-fired:
		t.Fatalf("on-miss sync fired for %q during an in-flight deployment", slug)
	case <-time.After(50 * time.Millisecond):
	}
}

// The wake trigger MUST keep firing while the status reports deploying.
// BeginWake is a hibernated->waking CAS, so it is a no-op during a genuine
// deploy; but for a hibernated app whose newest deployment row is a stale
// pending one (a PromoteDeployment failure), the visitor-fired trigger is the
// only demand-wake path. Suppressing it would pin visitors on the deploying
// page forever.
func TestServeMissPage_DeployingStillFiresWake(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("ship", 1)
	p.SetAppStatusLookup(func(_ string) (string, string) { return "deploying", "" })
	fired := make(chan string, 1)
	p.SetWakeTrigger(func(_ context.Context, slug string) { fired <- slug })

	req := httptest.NewRequest(http.MethodGet, "/app/ship/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("wake trigger did not fire for an app reported as deploying")
	}
}

// Control: a hibernated app still fires the wake trigger on a miss (the
// deploying suppression must not leak into the normal wake path).
func TestServeMissPage_HibernatedStillFiresWake(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("warm", 1)
	p.SetAppStatusLookup(func(_ string) (string, string) { return "hibernated", "" })
	fired := make(chan string, 1)
	p.SetWakeTrigger(func(_ context.Context, slug string) { fired <- slug })

	req := httptest.NewRequest(http.MethodGet, "/app/warm/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("wake trigger did not fire for a hibernated app")
	}
}

func TestServeMissPage_FailedShowsUnavailable(t *testing.T) {
	p := proxy.New()
	p.SetPoolSize("failed", 1)
	p.SetAppStatusLookup(func(string) (string, string) { return "failed", "producer run 1413 failed: <upstream>" })
	var wakes atomic.Int64
	p.SetWakeTrigger(func(context.Context, string) { wakes.Add(1) })
	p.SetWakeHoldTimeout(250 * time.Millisecond)
	p.SetOnMissSync(func(string) { t.Error("failed app must not synchronize stale backends") })
	var entry proxy.AccessLogEntry
	p.SetAccessLogger(func(e proxy.AccessLogEntry) { entry = e })
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app/failed/", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, "This app is unavailable") || strings.Contains(body, "producer run 1413") || strings.Contains(body, "upstream") || !strings.Contains(body, "An operator must repair") {
		t.Fatalf("response %d: %s", rec.Code, body)
	}
	if wakes.Load() != 0 || strings.Contains(body, `id="shinyhub-box"`) {
		t.Fatalf("failed app was treated as starting: wakes=%d", wakes.Load())
	}
	if !entry.Fallback || entry.FallbackReason != "app-failed" || entry.Status != http.StatusServiceUnavailable {
		t.Fatalf("failed app access log: %+v", entry)
	}
}

// refreshBlockedProxy serves one app with no live backend whose start waits for
// a running data refresh.
func refreshBlockedProxy(status string) *proxy.Proxy {
	p := proxy.New()
	p.SetPoolSize("report", 1)
	p.SetWakeHoldTimeout(time.Millisecond)
	p.SetAppStatusLookup(func(string) (string, string) { return status, "" })
	p.SetDataRefreshLookup(func(slug string) bool { return slug == "report" })
	return p
}

// The visitor must learn what the wait is for, and the page must outlast it:
// no give-up state, and a reload that asks for the app again.
func TestServeMissPage_DataRefreshServesItsOwnWaitPage(t *testing.T) {
	p := refreshBlockedProxy("hibernated")
	woken := make(chan string, 1)
	p.SetWakeTrigger(func(_ context.Context, slug string) {
		select {
		case woken <- slug:
		default:
		}
	})

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app/report/", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, needle := range []string{proxy.RefreshingPageSentinel, "window.location.reload", "tabStore.removeItem"} {
		if !strings.Contains(body, needle) {
			t.Errorf("data refresh page missing %q", needle)
		}
	}
	for _, other := range []string{proxy.LoadingPageSentinel, proxy.DeployingPageSentinel, proxy.WaitingPageSentinel, "BUDGET_MS", "App did not start"} {
		if strings.Contains(body, other) {
			t.Errorf("data refresh page contains %q", other)
		}
	}
	// Each reload must ask for the app again: the first one after the refresh
	// ends is what starts it.
	select {
	case slug := <-woken:
		if slug != "report" {
			t.Errorf("woke %q, want report", slug)
		}
	case <-time.After(2 * time.Second):
		t.Error("a visit during a data refresh did not ask for the app to start")
	}
}

// Only an app that would otherwise be starting is waiting for its data. Every
// other state has its own cause, and the refresh must not hide it.
func TestServeMissPage_DataRefreshYieldsToOtherCauses(t *testing.T) {
	for status, want := range map[string]string{
		"crashed":   "This app crashed",
		"stopped":   "This app is stopped",
		"failed":    "An operator must repair the app",
		"deploying": proxy.DeployingPageSentinel,
	} {
		t.Run(status, func(t *testing.T) {
			rec := httptest.NewRecorder()
			refreshBlockedProxy(status).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app/report/", nil))
			body := rec.Body.String()
			if !strings.Contains(body, want) {
				t.Errorf("page for a %s app missing %q", status, want)
			}
			if strings.Contains(body, proxy.RefreshingPageSentinel) {
				t.Errorf("page for a %s app claims it waits for a data refresh", status)
			}
		})
	}
}

// A request that is not a page load gets the retryable 503 every other cold
// start gives it, never this page.
func TestServeMissPage_DataRefreshKeeps503ForNonPageRequests(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/app/report/data.json", nil)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	rec := httptest.NewRecorder()
	refreshBlockedProxy("hibernated").ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("503 carries no Retry-After")
	}
	if strings.Contains(rec.Body.String(), proxy.RefreshingPageSentinel) {
		t.Error("a non-page request was answered with the data refresh page")
	}
}
