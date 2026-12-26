package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/rvben/shinyhub/internal/admission"
	"github.com/rvben/shinyhub/internal/approute"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/httpbuf"
	"github.com/rvben/shinyhub/internal/proxytrust"
	"github.com/rvben/shinyhub/internal/safego"
	"github.com/rvben/shinyhub/internal/spanerr"
	"github.com/rvben/shinyhub/internal/supportui"
	"github.com/rvben/shinyhub/internal/tracing"
	"github.com/rvben/shinyhub/internal/upgrade"
)

// recorderCtxKey carries the request's *statusRecorder through the transport so
// a mid-stream upstream read error (which ReverseProxy reports only on the body
// copy, never via ErrorHandler) can be captured onto the span.
type recorderCtxKey struct{}

// errCapturingTransport wraps a RoundTripper so the upstream response body's
// read errors are recorded onto the request's statusRecorder. Pre-response
// failures still flow through ErrorHandler; this covers the post-header case.
type errCapturingTransport struct{ base http.RoundTripper }

func (t *errCapturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	// A 101 Switching Protocols body must keep its io.ReadWriteCloser so
	// httputil.ReverseProxy can tunnel the upgraded connection (WebSockets for
	// Shiny/Streamlit). Wrapping it in an io.ReadCloser-only type would make the
	// upgrade fail, so leave protocol-switch responses untouched.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return resp, nil
	}
	if rec, ok := req.Context().Value(recorderCtxKey{}).(*statusRecorder); ok {
		resp.Body = &errCapturingBody{ReadCloser: resp.Body, rec: rec}
	}
	return resp, nil
}

// errCapturingBody records the first non-EOF read error onto rec.proxyErr.
type errCapturingBody struct {
	io.ReadCloser
	rec *statusRecorder
}

func (b *errCapturingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.rec.proxyErr == nil {
		b.rec.proxyErr = err
	}
	return n, err
}

// waitPage builds one of the auto-refreshing wait pages served when a request
// arrives for a slug with no registered backend. The shell (styles, spinner,
// hidden retry button, and a <noscript> meta-refresh fallback for browsers
// with JS disabled, which refreshes forever but at least keeps working) is
// shared; the title, message, and behaviour script differ per variant.
func waitPage(title, msg, script string) string {
	return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<noscript><meta http-equiv="refresh" content="3"></noscript>
<title>` + title + `</title>
<style>
  html, body { background: #030510; }
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", system-ui, sans-serif;
         display: flex; align-items: center; justify-content: center;
         height: 100vh; margin: 0; color: #E8EEFF; }
  .box { text-align: center; max-width: 420px; padding: 0 1rem; }
  .spinner { width: 40px; height: 40px; border: 4px solid rgba(56,189,248,0.18);
             border-top-color: #38BDF8; border-radius: 50%;
             animation: spin 0.8s linear infinite; margin: 0 auto 1rem;
             box-shadow: 0 0 12px rgba(56,189,248,0.25); }
  @keyframes spin { to { transform: rotate(360deg); } }
  h1 { font-size: 1.25rem; color: #E8EEFF; margin: 0; font-weight: 600; }
  p  { color: #6B7AA3; font-size: 0.875rem; margin-top: 0.5rem; line-height: 1.4; }
  button { margin-top: 1rem; padding: 0.5rem 1rem; font-size: 0.875rem;
           background: linear-gradient(135deg, #38BDF8, #2DD4BF);
           color: #030510; border: 0; border-radius: 4px; cursor: pointer;
           font-weight: 600; }
  button:hover { filter: brightness(1.1); }
  .error .spinner { display: none; }
  .error h1 { color: #F87171; }
</style>
</head>
<body>
<div class="box" id="shinyhub-box">
  <div class="spinner"></div>
  <h1 id="shinyhub-title">` + title + `</h1>
  <p id="shinyhub-msg">` + msg + `</p>
  <button id="shinyhub-retry" style="display:none">Try again</button>
</div>
<script>
` + tabStoreScript + "\n" + script + `
</script>
</body>
</html>`
}

// tabStoreScript gives every wait script its tabStore: the tab's sessionStorage,
// or a store that remembers nothing when reading or writing it throws, because the
// browser denies it or its quota is used up. The retry is what gets the visitor to the app, so it must not depend
// on storage. Without a remembered deadline a page keeps asking and never gives up.
const tabStoreScript = `var tabStore = (function(){
  try {
    sessionStorage.setItem('shinyhub-probe', '1');
    sessionStorage.removeItem('shinyhub-probe');
    return sessionStorage;
  } catch (e) {
    return { getItem: function(){ return null; }, setItem: function(){}, removeItem: function(){} };
  }
})();`

// loadingScript polls the app by reloading the page and gives up after ~60 s
// with a manual retry button.
//
// Reloads are spaced so that consecutive requests START at least 3 s apart,
// measured from when this page's own request went out. While a wake is in
// progress the proxy holds each request (holdForWake) until the app is routable
// or the hold expires, so most of the 3 s is usually already spent waiting on
// the server by the time this page renders; the next request then goes out
// almost at once, and the held requests form a continuous long poll that
// returns the app the moment it is routable. A flat 3 s pause after every held
// request would instead leave the visitor on this page for up to 3 s after the
// app came up. When nothing was held (hold disabled, or a crashed app served
// this page at once), the spacing is the plain 3 s, so the request rate never
// exceeds one per 3 s either way.
//
// The wait is bounded by elapsed time rather than by a reload count, because
// the time a reload takes depends on how long the server held it, and the
// give-up copy quotes the duration. The per-path deadline is stored in
// sessionStorage and discarded at both ends of a wait: a fresh navigation (not
// a reload) starts a new one, and giving up ends one. Between those two it
// must survive, because the reloads that spend it are the wait.
const loadingScript = `(function(){
  var BUDGET_MS = 60000;
  var INTERVAL_MS = 3000;
  var MIN_DELAY_MS = 250;
  var key = 'shinyhub-retry:' + window.location.pathname;
  tabStore.removeItem('shinyhub-capacity:' + window.location.pathname);
  var nav = (performance.getEntriesByType && performance.getEntriesByType('navigation')[0]) || {};
  if (nav.type !== 'reload') { tabStore.removeItem(key); }
  var box = document.getElementById('shinyhub-box');
  var title = document.getElementById('shinyhub-title');
  var msg = document.getElementById('shinyhub-msg');
  var retry = document.getElementById('shinyhub-retry');
  retry.addEventListener('click', function(){ window.location.reload(); });
  var deadline = parseInt(tabStore.getItem(key) || '0', 10);
  if (!deadline) {
    deadline = Date.now() + BUDGET_MS;
    tabStore.setItem(key, String(deadline));
  }
  if (Date.now() >= deadline) {
    // Terminal: this branch schedules no reload, so the deadline has done its
    // job and clearing it is what makes the NEXT start in this tab a real
    // wait. An expired deadline left behind would make a later load give up
    // on arrival, reporting a 60-second wait that never happened.
    tabStore.removeItem(key);
    box.classList.add('error');
    title.textContent = 'App did not start';
    msg.textContent = 'The app was not ready after ' + (BUDGET_MS / 1000) +
      ' seconds. It may still be starting. Try again, and contact the app owner if this keeps happening.';
    retry.style.display = 'inline-block';
    return;
  }
  var spent = 0;
  if (typeof nav.requestStart === 'number' && nav.requestStart > 0 && performance.now) {
    spent = performance.now() - nav.requestStart;
  }
  var delay = Math.min(INTERVAL_MS, Math.max(MIN_DELAY_MS, INTERVAL_MS - spent));
  setTimeout(function(){ window.location.reload(); }, delay);
})();`

// uncappedWaitScript reloads every 3 s with no give-up cap. It belongs to the
// pages whose wait the server bounds: a pending deployment row resolves on
// every handler path (promote, fail, or startup reconciliation), and a running
// data refresh ends with its job, its timeout, or startup reconciliation. A
// client-side count would report a failure while the wait is still legitimate.
// It also clears the give-up deadlines of the starting and capacity pages, so a
// wait that follows gets a fresh ~60 s window instead of one that ran out here.
const uncappedWaitScript = `(function(){
  tabStore.removeItem('shinyhub-retry:' + window.location.pathname);
  tabStore.removeItem('shinyhub-capacity:' + window.location.pathname);
  setTimeout(function(){ window.location.reload(); }, 3000);
})();`

// loadingPage is served on a miss with no in-flight deployment: the app is
// starting (cold boot, wake, or crash-restart). Client-side JS gives up after
// ~60 s with a manual retry button.
var loadingPage = waitPage("Starting app…",
	"This page will refresh automatically.", loadingScript)

// deployingPage is served on a miss while a deployment (deploy or rollback)
// is in flight for the slug: the deploy tears the pool down before the new
// pool boots. The copy is version-neutral because rollbacks take this path
// too. See uncappedWaitScript for why it never gives up on its own.
var deployingPage = waitPage("Deploying app…",
	"A deployment is in progress. This can take a few minutes. This page will refresh automatically.",
	uncappedWaitScript)

// refreshingPage is served on a miss while a running data refresh keeps the app
// from starting. A refresh takes as long as its job takes, so this page never
// gives up, and each of its reloads fires the wake again: the first one after
// the refresh ends is what starts the app. It names no schedule, because app
// visitors see it.
var refreshingPage = waitPage("Waiting for a data refresh…",
	"The app opens here once its data has been refreshed. This page will refresh automatically.",
	uncappedWaitScript)

// waitingScript is the render-capacity counterpart of loadingScript. Two
// things differ, each for its own reason.
//
// It keys its budget on 'shinyhub-capacity:' rather than 'shinyhub-retry:', so
// a client held at the capacity gate does not spend the cold-boot budget. The
// two waits are unrelated: an app that is up and paced is not an app that
// failed to start, and burning the starting budget here would make a later
// genuine cold boot give up early. For the same reason it clears the starting
// budget outright, since being served this page proves the app is up and any
// starting deadline set against it is stale.
//
// It retries at 1.5 s plus 0-500 ms of jitter instead of a flat 3 s. Paced
// clients arrive as a crowd by construction (they are the overflow of one
// burst), and a fixed interval would re-converge that crowd into a synchronized
// retry every cycle, re-creating the burst the pacer just absorbed. The jitter
// spreads them across the window.
//
// Like the starting page, it bounds the wait by elapsed time, and the deadline
// is discarded at both ends of a wait and survives only the reloads in between.
const waitingScript = `(function(){
  var BUDGET_MS = 60000;
  var INTERVAL_MS = 1500;
  var JITTER_MS = 500;
  var key = 'shinyhub-capacity:' + window.location.pathname;
  tabStore.removeItem('shinyhub-retry:' + window.location.pathname);
  var nav = (performance.getEntriesByType && performance.getEntriesByType('navigation')[0]) || {};
  if (nav.type !== 'reload') { tabStore.removeItem(key); }
  var box = document.getElementById('shinyhub-box');
  var title = document.getElementById('shinyhub-title');
  var msg = document.getElementById('shinyhub-msg');
  var retry = document.getElementById('shinyhub-retry');
  retry.addEventListener('click', function(){ window.location.reload(); });
  var deadline = parseInt(tabStore.getItem(key) || '0', 10);
  if (!deadline) {
    deadline = Date.now() + BUDGET_MS;
    tabStore.setItem(key, String(deadline));
  }
  if (Date.now() >= deadline) {
    // Terminal: this branch schedules no reload, so the budget has done its
    // job and clearing it is what makes the NEXT wait in this tab a real
    // wait. An expired deadline left behind would make a later gated load
    // give up on arrival, reporting a 60-second wait that never happened.
    tabStore.removeItem(key);
    box.classList.add('error');
    title.textContent = 'Still at capacity';
    msg.textContent = 'No render capacity freed up in ' + (BUDGET_MS / 1000) +
      ' seconds. The app is running normally, it is just busy.';
    retry.style.display = 'inline-block';
    return;
  }
  setTimeout(function(){ window.location.reload(); },
    INTERVAL_MS + Math.floor(Math.random() * JITTER_MS));
})();`

// waitingPage is served when an app is up but at its render-admission limit: the
// box is momentarily out of render capacity, not starting or deploying. Its copy
// says so, because telling a user their app failed to deploy when it is running
// and merely busy sends them to debug a deployment that is fine.
var waitingPage = waitPage("Waiting for capacity…",
	"This app is momentarily at capacity. This page will refresh automatically.",
	waitingScript)

// cookiePrefix is the prefix for the sticky-session cookie name.
// The full cookie name is cookiePrefix + slug (e.g. "shinyhub_rep_myapp").
const cookiePrefix = "shinyhub_rep_"

// versionSwitchCookiePrefix is reserved for navigation intents set by the hub.
const versionSwitchCookiePrefix = "shinyhub_switch_"

// readySuffix is the per-slug WS-readiness probe path. The full path is
// /app/<slug>/.shinyhub/ready. The ".shinyhub" segment is namespaced under
// a leading dot so it cannot collide with a legitimate app route.
const readySuffix = "/.shinyhub/ready"

// MsgPoolSaturated is the plain-text body returned with a 503 when every
// replica is at its session cap and the request carries no sticky cookie.
// Exported so docs/scaling.md can be guarded against drift from this string.
const MsgPoolSaturated = "Service temporarily at capacity, please retry."

// LoadingPageSentinel is a string that is always present in the loadingPage
// HTML body. Exported so tests can assert that a response is the loading page
// without comparing the full HTML; if the copy changes and the sentinel is
// removed, the build test fails rather than vacuously passing.
const LoadingPageSentinel = "Starting app"

// DeployingPageSentinel is the deployingPage counterpart of
// LoadingPageSentinel: always present in the deploying wait page and in none
// of the other wait pages.
const DeployingPageSentinel = "Deploying app"

// RefreshingPageSentinel is the refreshingPage counterpart of
// LoadingPageSentinel: always present in the data-refresh wait page and in none
// of the other wait pages.
const RefreshingPageSentinel = "Waiting for a data refresh"

// WaitingPageSentinel is the waitingPage counterpart of LoadingPageSentinel:
// always present in the render-capacity wait page and in none of the other
// wait pages. Tests assert on it to tell "busy" apart from "starting", which
// the two pages otherwise render near-identically.
const WaitingPageSentinel = "Waiting for capacity"

// replicaBackend wraps a single reverse proxy with connection tracking.
type replicaBackend struct {
	index        int
	ownerAppID   int64  // immutable app row that owned this backend at registration
	targetURL    string // the URL passed to RegisterReplica; used for introspection
	workerNode   string // the remote worker that hosts it; empty for a local backend
	deploymentID int64  // stamped into sticky cookies; mismatch causes re-pick on redeploy
	rp           *httputil.ReverseProxy
	activeConns  atomic.Int64
	// draining marks a slot scheduled for graceful removal. The least-
	// connections picker skips draining slots so no new cookie-less session
	// is routed to it, but the sticky-cookie path still forwards, letting
	// established sessions finish before the slot is stopped. Reset implicitly
	// because RegisterReplica installs a fresh replicaBackend.
	draining atomic.Bool

	// Phase 1 worker-isolation fields. Used only when the owning pool is elastic
	// (mode == grouped or per_session). Zero-valued and unused in multiplex pools.
	slotID          int
	status          workerStatus
	assignedClients int
	// spare marks a never-used worker created to satisfy warmSpareTarget.
	// everAssigned is sticky: once true, the worker is never recycled across
	// client identities as a spare.
	spare        bool
	everAssigned bool
	handoffReady bool // readiness-tested deploy worker; arm lifetime on first assignment
}

// backendPool holds a fixed-size slice of replicas for one slug.
// rrCounter is used for round-robin tie-breaking in least-connections selection.
//
// maxSessions is the per-replica active-connection cap. When every non-nil
// replica is at or above this value, new requests without a valid sticky
// cookie are shed with 503 (see ServeHTTP). A value of 0 disables the cap.
//
// appID is the numeric database primary key for the owning app. It is set by
// SetPoolAppID at the same time the pool is created so the session reporter
// can key replica_sessions rows without a DB lookup at snapshot time. Zero
// means not yet set (reporter skips pools without an appID).
type backendPool struct {
	publicationPending bool // stop-first workers are private until their deployment commits
	// idleBaseline starts the inactivity window independently of app metadata.
	// Protected by Proxy.mu; real request activity remains in lastSeen.
	idleBaseline    time.Time
	idleReady       bool
	idleRelayActive bool

	settingsDraining bool // suppress demand-driven allocation during an explicit settings restart
	size             int
	replicas         []*replicaBackend
	// activeDeploymentID identifies the generation selected for browsers that
	// do not already carry affinity. candidates are complete but unpublished
	// replica sets; drainingGenerations remain addressable only through their
	// existing deployment-stamped cookies until retirement.
	activeDeploymentID  int64
	candidates          map[int64][]*replicaBackend
	drainingGenerations map[int64][]*replicaBackend
	generationTokens    map[int64]string
	generationPolicies  map[int64]GenerationPolicy
	rrCounter           atomic.Int64
	maxSessions         int
	// appID is atomic for lock-free reporting snapshots; request Directors use
	// the immutable ownerAppID captured by each backend registration.
	appID atomic.Int64
	// identityHeaders gates identity injection per pool. Atomic: the
	// Director runs inside picked.rp.ServeHTTP AFTER p.mu is released,
	// while SetPoolIdentityHeaders performs live updates under p.mu.
	identityHeaders atomic.Bool

	// Phase 1 worker-isolation additions. When mode != multiplex the pool is
	// demand-driven: workers live in the map keyed by monotonic slotID, and
	// replicas (the dense slice) is unused.
	mode            config.WorkerIsolationMode
	groupedSize     int
	maxWorkers      int
	warmSpareTarget int
	workers         map[int]*replicaBackend // slotID -> backend, including retained grouped drainers
	nextSlotID      int
}

// AccessLogEntry describes a single proxied request. It is passed to the
// callback registered via SetAccessLogger so callers can emit structured
// logs, metrics, or audit records without the proxy package depending on a
// particular logging library.
//
// For routed requests (a replica handled the request) ReplicaIndex is the
// zero-based pool index and Sticky reports whether the sticky-session cookie
// selected the replica. For loading-page responses (no live replica)
// ReplicaIndex is -1.
type AccessLogEntry struct {
	Correlation  tracing.Correlation
	DeploymentID int64
	Slug         string
	Method       string
	Path         string
	Status       int
	Bytes        int64
	Duration     time.Duration
	ClientIP     string // trusted-proxy-aware client IP (see SetClientIPResolver)
	Peer         string // raw r.RemoteAddr (direct TCP peer)
	ReplicaIndex int    // -1 when no replica served the request
	Sticky       bool
	// Reject is the platform rejection reason for this request, set only for
	// rejections emitted on the main ServeHTTP path (pool-saturated,
	// pool-degraded, unknown-slug). Empty for routed requests and for
	// readiness-probe rejections (which bypass this access-log path).
	Reject RejectReason
	// Fallback identifies a platform response rather than the app's content.
	// Status remains the actual downstream status, including a browser wait page.
	Fallback       bool
	FallbackReason string
}

// UsageSessionStart is emitted exactly once for a successful upgraded app
// connection. It deliberately carries no network or user-agent data.
type UsageSessionStart struct {
	Slug          string
	DeploymentID  int64
	UserID        int64
	PrincipalKind string
	StartedAt     time.Time
}

// UsageRecorder receives connection lifecycle events. Implementations must be
// non-blocking: callbacks run at WebSocket hijack/close boundaries and usage
// analytics must never delay or fail a dashboard session.
type UsageRecorder interface {
	StartSession(UsageSessionStart) string
	EndSession(id string)
}

type usageRecorderCallbacks struct {
	start func(UsageSessionStart) string
	end   func(string)
}

// accessLogFn and clientIPFn are named function types so atomic.Pointer can
// hold them. They are set once at startup and read on every request, so
// atomic.Pointer avoids the lock traffic a sync.RWMutex would incur while
// still permitting a safe nil-to-value transition.
type (
	accessLogFn func(AccessLogEntry)
	clientIPFn  func(*http.Request) string
)

// Proxy routes /app/:slug/* to the registered backend pool for that slug.
type Proxy struct {
	// retiringParent is wired once before startup recovery. Until it exits,
	// local counters cannot prove that adopted workers have no sessions.
	retiringParent <-chan struct{}
	relayLeases    *upgrade.RelayLeases
	// cancelElasticLifetime only cancels a timer; called under mu and must not
	// call back into the proxy or wait for an app operation.
	cancelElasticLifetime func(string, int)
	// Test hooks: each runs between choosing a backend from a read-locked
	// snapshot and claiming a place on it. Nil outside tests.
	beforeElasticBind    func()
	beforeReplicaReserve func()
	mu                   poolMutex
	pools                map[string]*backendPool
	poolEpoch            map[string]uint64 // incremented whenever Deregister invalidates a pool generation
	// slotSeq records, per slug, the lowest elastic slot ID a freshly created
	// pool must start from. Deregister and BeginHibernate raise it to the
	// retiring pool's nextSlotID before dropping the pool, and recovery can
	// raise it further from durable state (SeedSlotSeq), so a pool recreated
	// later for the same slug never reissues a slot ID a prior generation
	// (still draining, still hibernating, or not yet confirmed stopped after
	// a restart) might still be using.
	slotSeq     map[string]int
	wakeTrigger func(ctx context.Context, slug string)
	// appStatusFn reports an app's lifecycle status and (for a crashed app) its
	// failure reason. When set, a no-backend miss for a "crashed" or "stopped"
	// app serves a clear status page instead of the endlessly-retrying loading
	// page. nil => always serve the loading page (the prior behaviour).
	appStatusFn func(slug string) (status, reason string)
	// dataRefreshFn reports whether a running data refresh keeps the app from
	// starting. It is asked only on a miss, never for a request that routes.
	// nil => a miss is always reported as an app that is starting.
	dataRefreshFn func(slug string) bool
	// appNameFn reports the friendly display name used by the injected app
	// switcher. It is resolved only for top-level HTML pages while app nav is on.
	appNameFn       func(slug string) string
	versionSwitchFn func(slug string, deploymentID int64) string
	slugExists      func(slug string) (bool, error)

	// wakeHoldNanos is the maximum time (ns) a request for a not-yet-routable app
	// is held while its wake completes, so a warm resume is served inline instead
	// of via the loading page. 0 disables the hold (immediate loading page).
	// Atomic for a lock-free read on the request path.
	wakeHoldNanos atomic.Int64

	// statusOverlay enables injecting the status overlay into app page loads,
	// so a mid-session disconnect can say which of hibernation, redeploy, or
	// death caused it. Off unless main.go wires it from config, matching
	// SetWakeTrigger: an embedder or test is never implicitly rewriting the
	// HTML of an app it serves. Atomic for a lock-free read per response.
	statusOverlay        atomic.Bool
	announcementsEnabled atomic.Bool
	browserSessions      atomic.Pointer[browserSessionSettings]
	environment          atomic.Pointer[config.EnvironmentConfig]
	dashboardURL         atomic.Pointer[string]

	// supportSessions enables the non-optional safety banner for requests that
	// carry an app-scoped support identity. The request context decides whether
	// a given page receives it; this flag only enables the machinery.
	supportSessions atomic.Bool

	// appNav enables injecting the app switcher, so a visitor inside an app can
	// reach another one without going back to the dashboard first. Off unless
	// main.go wires it from config, for the same reason as statusOverlay.
	//
	// Enablement and the switcher's home URL travel together in one pointer
	// rather than two atomics, so a reader can never observe the switcher
	// enabled with a home link that has not been set yet. A nil pointer means
	// off, which is the zero value.
	appNav    atomic.Pointer[appNavSettings]
	devReload atomic.Pointer[devReloadSettings]

	// appFavicon adds the app's ShinyHub identity only when its HTML does not
	// already declare a favicon. Off by default for embedders and tests; main.go
	// enables it for the product server.
	appFavicon atomic.Bool

	// wsCompression answers a client's permessage-deflate offer on behalf of a
	// backend that negotiates no WebSocket extension, and translates frames in
	// both directions. Off by default for embedders and tests; main.go wires
	// it from config.
	wsCompression atomic.Bool

	// stickySecret is the HMAC key that signs the per-app sticky-routing cookie.
	// When set, the cookie value carries a signature bound to the app slug and
	// replica index, so a client cannot forge or replay it to pin itself to a
	// replica (and bypass the per-replica session cap). A nil/absent pointer
	// disables signing (the cookie is a bare index), for tests and unconfigured
	// setups. Atomic so the hot path reads it lock-free.
	stickySecret atomic.Pointer[[]byte]

	// trustedProxies holds the CIDRs of upstream proxies allowed to set the
	// X-Forwarded-* / Forwarded headers the proxy forwards to app backends. A
	// request whose immediate peer is NOT in this set has those headers stripped
	// and repopulated from the proxy's own view, so a direct client cannot spoof
	// the app's notion of the client IP, scheme, or host. A nil/absent pointer
	// trusts no peer, which is correct for a directly-exposed proxy. Stored as an
	// atomic pointer so the hot-path Director reads it lock-free.
	trustedProxies atomic.Pointer[[]*net.IPNet]

	accessLog        atomic.Pointer[accessLogFn]
	wsEnd            atomic.Pointer[wsEndFn]
	clientIP         atomic.Pointer[clientIPFn]
	identityProvider atomic.Pointer[identityProviderFn]
	usageRecorder    atomic.Pointer[usageRecorderCallbacks]

	// tracing holds the active tracing config + ring buffer. traceCfg.Enabled
	// gates tracing on the /app/* path; traceBuffer only controls the in-UI
	// ring buffer. A nil traceBuffer records nothing for the UI, while
	// traceparent propagation to the app and OTLP export (via spanTracer)
	// carry on independently of it. The config is read-only after SetTracing
	// and copied by value here so we don't need a lock on the hot path.
	traceCfg    config.TracingConfig
	traceBuffer *tracing.Buffer
	// spanTracer, when set, is the OTel SDK tracer every /app/* span is
	// started from, so the IDs sent to the app are the exported span's own.
	// Nil means the dependency-free StartProxySpan path.
	spanTracer atomic.Pointer[tracerHolder]

	seenMu     sync.RWMutex
	lastSeen   map[string]time.Time
	lastClosed map[string]time.Time
	// openConns counts the requests and WebSockets in flight per slug. It is
	// kept apart from the per-backend counters because a backend entry is
	// replaced when its replica registers again, and a connection opened
	// through the replaced entry is still a visitor of the app.
	openConns map[string]int64
	// wsReady tracks slugs for which at least one upstream has completed a
	// WebSocket handshake (HTTP 101) since the last deregister/hibernate.
	// Surfaced via GET /app/<slug>/.shinyhub/ready so deploy scripts can
	// distinguish "process started" from "actually accepting WS connections"
	// - the latter is what end users care about for Shiny/Streamlit apps.
	wsReady map[string]struct{}
	// firstFailedWSAt records the first failed WebSocket upgrade routed to a
	// live replica since the last lifecycle reset. Paired with
	// wsReady it lets ConnectivityHealth detect an app that serves pages but whose
	// realtime WebSocket never connects (typically a reverse proxy blocking the
	// upgrade). Reset on deregister/hibernate and once a WebSocket connects.
	firstFailedWSAt map[string]time.Time
	// wsWarned guards the one-shot "serving without WebSocket" ERROR log so a
	// misconfigured proxy logs once per app lifecycle, not once per request.
	wsWarned map[string]struct{}

	// rejects is the in-memory rolling rejection rollup surfaced by apps show.
	rejects *rejectCounter
	// rejectRecorder is an optional sink (the Prometheus registry) for
	// admission-reject events. Nil disables metrics emission (e.g. in tests).
	rejectRecorder atomic.Pointer[RejectRecorder]

	// conns tracks live hijacked (WebSocket) connections for graceful drain on
	// shutdown. instanceDraining marks this instance draining (distinct from the
	// per-replica backend draining flag): while set, /readyz reports unready.
	conns            *connTracker
	responses        responseTracker // responses still being sent, for the session recheck
	instanceDraining atomic.Bool

	// immediateFlush receives a slug when that slug's active-connection count
	// rises from 0 to >0. The session reporter drains this channel to flush
	// that slug's row immediately without waiting for the next periodic tick.
	// Nil when the reporter is not wired (single-node or clustered but not yet
	// started). Writes are non-blocking: a full channel means a flush is already
	// pending for some slug and the current signal can be dropped safely.
	immediateFlush chan string

	// syncedOnce is true once the pool syncer has completed its first
	// synchronisation from the authoritative DB. On single-node deployments it
	// is pre-seeded true at startup (no syncer runs) so /readyz is unaffected.
	// On clustered deployments the pool syncer calls MarkSynced after its first
	// successful pass; until then /readyz returns 503 with reason "syncing".
	syncedOnce atomic.Bool

	// appReadyFunc, when non-nil, overrides IsWSReady for the readiness probe.
	// The pool syncer wires this in clustered mode to answer from the DB replica
	// status so all instances answer consistently. When nil (single-node or
	// before the syncer wires it), serveReadyProbe falls back to IsWSReady.
	appReadyFunc atomic.Pointer[appReadyFuncT]

	// onMissSync, when non-nil, is called synchronously before the loading page
	// is served for a slug with no pool. In clustered mode the pool syncer wires
	// this to SyncSlug so a freshly-active app is served without waiting for the
	// next background tick. On single-node this remains nil and the miss path is
	// byte-for-byte unchanged.
	onMissSync atomic.Pointer[onMissSyncFuncT]

	// clients maps slug -> clientID -> *clientSlot, the per-client accounting
	// for elastic workers. The map itself lives under the pool lock: binding and
	// reservation add or remove slots under p.mu.Lock, and the routing path looks
	// slots up under p.mu.RLock, so a slot cannot appear or vanish mid-route. The
	// accounting inside a slot (liveConns and the grace timer) is guarded by the
	// slot's own cs.mu, acquired only after p.mu or an accounting read stripe,
	// so clientConnOpened and clientConnClosed run under a stripe plus cs.mu and
	// unrelated clients and slugs proceed in parallel. The ordering is stated at
	// clientSlot in elastic.go.
	clients map[string]map[string]*clientSlot

	// terminate is called (via goroutine, never inline under p.mu) when an elastic
	// worker's assignedClients reaches 0 after the grace window expires. Nil
	// disables automatic termination (tests that only test accounting can leave it
	// unset). Wire it via SetTerminateFunc.
	terminate           func(slug string, slotID int)
	terminateGeneration func(slug string, deploymentID int64, slotID int)

	// spawn is called (via goroutine, never inline under p.mu) when an elastic
	// decisionAllocate reserves a new slot and the request is served the loading
	// page. Tasks 12/13 provide the real implementation; wire via SetSpawnFunc.
	spawn func(slug string, slotID int)

	// resume thaws a frozen warm spare after admission binds its first client.
	resume func(slug string, slotID int)
	// warmSpareConsumed notifies lifecycle when a pristine running spare is
	// assigned without a resume, so its max-session-lifetime timer starts then.
	warmSpareConsumed     func(slug string, slotID int, epoch uint64)
	updateElasticLifetime func(slug string, seconds int)

	// memGuard is the optional memory admission floor shared by local worker
	// starts. Existing elastic bindings keep routing under memory pressure.
	// A nil pointer disables the guard.
	memGuard atomic.Pointer[memoryGuard]

	// cpuWatermark is the optional host CPU shed signal for the render-aware
	// admission path; nil disables it. Wired via SetCPUWatermark.
	cpuWatermark atomic.Pointer[admission.Watermark]
	// appAccessLookup returns an app's access mode ("public"/"private"/"shared")
	// so per-principal fairness can key correctly. Wired via SetAppAccessLookup.
	appAccessLookup atomic.Pointer[appAccessLookupFn]
	// appLimiters holds the per-slug render-admission limiter; a slug with pacing
	// disabled has no entry. Guarded by appLimitersMu, never p.mu, so the render-
	// admission path can be extended without interacting with the pool lock.
	// RWMutex, not a plain Mutex: appLimiter is read on every render-admission
	// decision while writes only happen on a config change (SetAppLimiter,
	// ApplyRenderPacing), so reads vastly outnumber writes and should not
	// serialize against each other.
	appLimitersMu sync.RWMutex
	appLimiters   map[string]*admission.AppLimiter
	// appliedRenderSeconds records the render_seconds currently applied for each
	// paced slug, so ApplyRenderPacing rebuilds the limiter only on a real change
	// and never resets a live token bucket. Guarded by appLimitersMu.
	appliedRenderSeconds map[string]float64
	// renderLimiterFactory builds a limiter for a render_seconds using host sizing
	// captured once at startup, or returns nil when pacing is off. Set before
	// serving via SetRenderLimiterFactory; read under appLimitersMu.
	renderLimiterFactory func(renderSeconds float64) *admission.AppLimiter

	// renderParkTTL is the configured park TTL; nil selects the package
	// default, and a configured zero sheds without parking (see parkTTL).
	renderParkTTL atomic.Pointer[time.Duration]
	// renderParkInterval is a duration in nanoseconds; zero selects the
	// package default (see parkInterval).
	renderParkInterval atomic.Int64
	// renderPark bounds parked render-paced upgrades; nil means unlimited (and
	// is the default until wired). Guarded internally.
	renderPark     atomic.Pointer[parkBudget]
	renderPagePark atomic.Pointer[parkBudget]
	renderPageWait atomic.Int64
}

// memoryGuard pairs the configured floor with the probe that reads the host's
// currently available memory. probe returns ok=false when no reading is
// available, in which case admission fails open: a broken probe must never
// take the platform down.
type memoryGuard struct {
	minAvailableMB int
	probe          func() (availableMB int, ok bool)
	mu             sync.Mutex
	startingMB     int
}

// defaultStartupMemoryMB is used for workers without a known startup budget.
const defaultStartupMemoryMB = 128

// ErrStartupMemory indicates that local memory admission deferred a worker start.
var ErrStartupMemory = errors.New("insufficient memory for another worker startup")

// ReserveStartupMemory charges a local worker until its start finishes. The
// release function must be called after readiness or failed-start cleanup.
func (p *Proxy) ReserveStartupMemory(memoryMB int) (release func(), ok bool) {
	g := p.memGuard.Load()
	if g == nil {
		return func() {}, true
	}
	if memoryMB <= 0 {
		memoryMB = defaultStartupMemoryMB
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if available, known := g.probe(); known && available-g.minAvailableMB-g.startingMB < memoryMB {
		return nil, false
	}
	g.startingMB += memoryMB
	return sync.OnceFunc(func() {
		g.mu.Lock()
		g.startingMB -= memoryMB
		g.mu.Unlock()
	}), true
}

// onMissSyncFuncT is the signature for the injected on-miss synchronous sync.
type onMissSyncFuncT func(slug string)

// appReadyFuncT is the signature for the injected per-slug readiness predicate.
type appReadyFuncT func(slug string) bool

func New() *Proxy {
	// wakeHoldNanos defaults to 0 (no hold): the request-holding behaviour is
	// opt-in, wired by main.go for production, so tests and embedders are not
	// implicitly slowed by it (same pattern as SetWakeTrigger).
	return &Proxy{
		pools:                make(map[string]*backendPool),
		poolEpoch:            make(map[string]uint64),
		slotSeq:              make(map[string]int),
		lastSeen:             make(map[string]time.Time),
		lastClosed:           make(map[string]time.Time),
		openConns:            make(map[string]int64),
		wsReady:              make(map[string]struct{}),
		firstFailedWSAt:      make(map[string]time.Time),
		wsWarned:             make(map[string]struct{}),
		rejects:              newRejectCounter(),
		conns:                newConnTracker(),
		clients:              make(map[string]map[string]*clientSlot),
		appLimiters:          make(map[string]*admission.AppLimiter),
		appliedRenderSeconds: make(map[string]float64),
	}
}

// PoolEpoch identifies the current lifetime of a slug's routing pool. Delayed
// controller work captures it so a retry from a prior deploy/stop cannot act on
// a newly-created pool for the same slug.
func (p *Proxy) PoolEpoch(slug string) uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.poolEpoch[slug]
}

// newBackendPoolLocked constructs a fresh pool for slug, seeding nextSlotID
// from the slug's recorded slot high-water mark (slotSeq) instead of always
// starting at 0. Every site that creates a *backendPool for a slug goes
// through this constructor, so a pool recreated after Deregister or
// BeginHibernate cannot reissue a slot ID a prior generation used. A no-op
// for multiplex pools, which never read nextSlotID. Callers hold p.mu for
// writing.
func (p *Proxy) newBackendPoolLocked(slug string, size int) *backendPool {
	return &backendPool{
		idleBaseline: time.Now(),
		size:         size,
		replicas:     make([]*replicaBackend, size),
		nextSlotID:   p.slotSeq[slug],
	}
}

// SeedSlotSeq raises the recorded slot high-water mark for slug to at least
// min; it never lowers it. Process recovery uses this to fold in slot IDs
// recorded durably (deployment replica rows) that predate any in-memory
// pool, so a worker started after a hub restart cannot collide with a
// pre-restart worker whose stop has not yet been confirmed.
func (p *Proxy) SeedSlotSeq(slug string, min int) {
	if min <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slotSeq == nil {
		p.slotSeq = make(map[string]int)
	}
	if min > p.slotSeq[slug] {
		p.slotSeq[slug] = min
	}
}

// SetTerminateFunc registers the callback invoked (via a goroutine, never
// inline under p.mu) when an elastic worker's assignedClients count drops to
// zero after the grace window expires. Typical use: Task 12's boot-timeout
// handler and the idle-worker reaper.
func (p *Proxy) SetTerminateFunc(fn func(slug string, slotID int)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.terminate = fn
}

// SetCancelElasticLifetimeFunc wires synchronous invalidation of lifetime
// callbacks when generation retirement removes an elastic worker's route.
// The callback must not call back into the proxy or acquire an app operation.
func (p *Proxy) SetCancelElasticLifetimeFunc(fn func(string, int)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelElasticLifetime = fn
}

// SetSpawnFunc registers the callback invoked (via a goroutine) when the
// elastic routing decides to allocate a new worker slot (decisionAllocate).
// The callback is responsible for starting the worker process and subsequently
// calling RegisterElasticWorker once the backend is ready to serve. Tasks
// 12/13 wire the real implementation; leaving it unset disables demand-spawn
// (useful in tests that only exercise accounting).
func (p *Proxy) SetSpawnFunc(fn func(slug string, slotID int)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.spawn = fn
}

// SetResumeFunc registers the callback that thaws an assigned frozen spare.
func (p *Proxy) SetResumeFunc(fn func(slug string, slotID int)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resume = fn
}

// SetWarmSpareConsumedFunc registers the callback invoked once when a running
// (non-frozen fallback) warm spare receives its first client.
func (p *Proxy) SetWarmSpareConsumedFunc(fn func(slug string, slotID int, epoch uint64)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.warmSpareConsumed = fn
}

// SetMemoryGuard arms (or, with a non-positive floor or nil probe, disarms)
// local worker startup admission. The configured floor must remain available
// after accounting for the new worker and in-flight starts. Elastic requests
// that need a new worker are shed with 503; sessions already bound to a worker are
// unaffected. Shedding one incoming session is deliberate: the alternative is
// the kernel OOM-killing a live worker together with every session on it.
func (p *Proxy) SetMemoryGuard(minAvailableMB int, probe func() (int, bool)) {
	if minAvailableMB <= 0 || probe == nil {
		p.memGuard.Store(nil)
		return
	}
	p.memGuard.Store(&memoryGuard{minAvailableMB: minAvailableMB, probe: probe})
}

// appAccessLookupFn resolves a slug to its access mode ("public"/"private"/
// "shared") for the render-admission path's per-principal fairness key. Named
// type so atomic.Pointer can hold it, matching the clientIPFn / accessLogFn
// pattern.
type appAccessLookupFn func(slug string) string

// SetCPUWatermark wires (or clears, with nil) the host CPU watermark used by the
// render-aware admission path. Atomic, safe to call concurrently with ServeHTTP.
func (p *Proxy) SetCPUWatermark(w *admission.Watermark) {
	if w == nil {
		p.cpuWatermark.Store(nil)
		return
	}
	p.cpuWatermark.Store(w)
}

// SetAppAccessLookup wires (or clears, with nil) the app-access-mode lookup used
// by per-principal fairness to choose a principal key. Atomic.
func (p *Proxy) SetAppAccessLookup(fn func(slug string) string) {
	if fn == nil {
		p.appAccessLookup.Store(nil)
		return
	}
	f := appAccessLookupFn(fn)
	p.appAccessLookup.Store(&f)
}

// SetAppLimiter installs (or, with nil, clears) the render-admission limiter for
// slug. A nil limiter means pacing is disabled for the app. Safe to call
// concurrently with ServeHTTP.
func (p *Proxy) SetAppLimiter(slug string, l *admission.AppLimiter) {
	p.appLimitersMu.Lock()
	defer p.appLimitersMu.Unlock()
	p.setAppLimiterLocked(slug, l)
}

// setAppLimiterLocked installs or clears the limiter for slug. The caller MUST
// hold appLimitersMu; this exists so ApplyRenderPacing can update the limiter and
// the applied-seconds map in one critical section without the public method's
// re-lock, which would self-deadlock on the non-reentrant mutex.
func (p *Proxy) setAppLimiterLocked(slug string, l *admission.AppLimiter) {
	if l == nil {
		delete(p.appLimiters, slug)
		return
	}
	p.appLimiters[slug] = l
}

// SetRenderParkBudget installs the per-app and host-wide ceilings on parked
// render-paced upgrades. A non-positive ceiling means that dimension is
// unlimited. Safe to call at startup before serving.
func (p *Proxy) SetRenderParkBudget(perApp, total int) {
	p.renderPark.Store(newParkBudget(perApp, total))
	// Separate budgets prevent document waiters from starving the actual
	// WebSocket upgrades which consume render capacity.
	p.renderPagePark.Store(newParkBudget(perApp, total))
}

// appLimiter returns slug's render-admission limiter, or nil when pacing is
// disabled for the app. Callers must not hold p.mu.
func (p *Proxy) appLimiter(slug string) *admission.AppLimiter {
	p.appLimitersMu.RLock()
	defer p.appLimitersMu.RUnlock()
	return p.appLimiters[slug]
}

const (
	// wakePollInterval is how often the hold loop re-checks the pool for a freshly
	// registered replica.
	wakePollInterval = 50 * time.Millisecond
	// wakeSyncInterval throttles the clustered on-miss sync inside the hold loop
	// (the local pool is polled far more often than the cross-instance sync).
	wakeSyncInterval = 400 * time.Millisecond
)

// SetWakeHoldTimeout sets how long a request is held during a wake before the
// loading page is served. 0 disables the hold (the loading page is served
// immediately, the pre-hold behaviour). Called once at startup.
func (p *Proxy) SetWakeHoldTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	p.wakeHoldNanos.Store(int64(d))
}

// holdForWake fires the wake trigger and waits up to the configured hold window
// for slug's pool to become routable, so a warm (or fast cold) resume is served
// inline instead of via the loading page. It returns true when the pool is ready
// (the caller routes the request) and false when the hold expired, the client
// disconnected, or the app is down (the caller serves the miss page). A
// crashed/failed/stopped app is never held. ctx is the request context, so a client
// that gives up frees the hold immediately rather than polling to the deadline.
func (p *Proxy) holdForWake(ctx context.Context, slug string, trigger func(context.Context, string)) bool {
	syncSuppressed := false
	if fn := p.getAppStatusLookup(); fn != nil {
		switch status, _ := fn(slug); status {
		case "crashed", "failed", "stopped":
			return false // will not come up; let the caller serve the down page now
		case "deploying":
			// A deployment is in flight: suppress the clustered on-miss sync,
			// which could re-register stale replica rows for the pool the
			// deploy just tore down (the background syncer still converges).
			// The wake trigger deliberately KEEPS firing: BeginWake is a
			// hibernated->waking CAS, so it is a no-op during a genuine deploy
			// (status is stopped/running/crashed then), and for a hibernated
			// app whose newest row is a stale pending one (a PromoteDeployment
			// failure) it is the only demand-wake path - suppressing it would
			// pin visitors on the deploying page forever. Still hold: a fast
			// redeploy that finishes within the window is served inline with
			// no interstitial at all.
			syncSuppressed = true
		}
	}
	hold := time.Duration(p.wakeHoldNanos.Load())
	if trigger != nil {
		wakeCtx := wakeContext(ctx)
		safego.Go("proxy wake trigger", func() { trigger(wakeCtx, slug) })
	}
	syncFn := p.onMissSync.Load()
	if syncSuppressed {
		syncFn = nil
	}
	if hold <= 0 {
		// Hold disabled: preserve the original one-shot clustered sync + a single
		// pool check, then fall back to the loading page immediately.
		if syncFn != nil {
			(*syncFn)(slug)
		}
		return p.poolRoutable(slug)
	}
	deadline := time.Now().Add(hold)
	nextSync := time.Now()
	for {
		now := time.Now()
		if syncFn != nil && !now.Before(nextSync) {
			(*syncFn)(slug)
			nextSync = now.Add(wakeSyncInterval)
		}
		if p.poolRoutable(slug) {
			return true
		}
		if !now.Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false // client gave up: stop holding the connection
		case <-time.After(wakePollInterval):
		}
	}
}

// poolRoutable reports whether slug currently has at least one routable replica.
func (p *Proxy) poolRoutable(slug string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	return pool != nil && poolHasAny(pool)
}

// PoolHasAny reports whether slug currently has at least one routable backend
// (a registered replica for multiplex pools, or a running/booting elastic
// worker for elastic pools). It is the exported counterpart of poolRoutable
// used by lifecycle tests and external health checks.
func (p *Proxy) PoolHasAny(slug string) bool {
	return p.poolRoutable(slug)
}

// ElasticWorkerCount returns the number of workers (in any state) currently
// tracked in the elastic pool for slug. Returns 0 for unknown slugs or
// pools without tracked elastic workers. Intended for tests to assert that termination/deregistration
// correctly empties the workers map (PoolHasAny always returns true for elastic
// pools because they route on demand; it cannot be used for this assertion).
func (p *Proxy) ElasticWorkerCount(slug string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool, ok := p.pools[slug]
	if !ok {
		return 0
	}
	return len(pool.workers)
}

// SetAccessLogger registers a callback invoked once per proxied request
// (including responses served from the loading page). Pass nil to disable.
// Safe to call concurrently with ServeHTTP; subsequent requests observe the
// new value atomically.
func (p *Proxy) SetAccessLogger(fn func(AccessLogEntry)) {
	if fn == nil {
		p.accessLog.Store(nil)
		return
	}
	f := accessLogFn(fn)
	p.accessLog.Store(&f)
}

// SetWSSessionEndRecorder installs the lifecycle callback for successfully
// hijacked WebSocket tunnels. It may be called before or during serving.
func (p *Proxy) SetWSSessionEndRecorder(fn func(WSSessionEnd)) {
	if fn == nil {
		p.wsEnd.Store(nil)
		return
	}
	f := wsEndFn(fn)
	p.wsEnd.Store(&f)
}

// SetUsageRecorder wires durable app-session analytics. Passing nil disables
// collection. Safe to call before serving or atomically between requests.
func (p *Proxy) SetUsageRecorder(rec UsageRecorder) {
	if rec == nil {
		p.usageRecorder.Store(nil)
		return
	}
	p.usageRecorder.Store(&usageRecorderCallbacks{
		start: rec.StartSession,
		end:   rec.EndSession,
	})
}

// SetClientIPResolver registers a function that returns the trusted-proxy-aware
// client IP for an incoming request. When unset (or when the resolver returns
// ""), the proxy falls back to the host portion of r.RemoteAddr. This is how
// the surrounding Server injects its trusted-proxy configuration into the
// proxy without forming an import cycle. Safe to call concurrently with
// ServeHTTP.

// SetStickySecret enables HMAC signing of the sticky-routing cookie with the
// given key (derive it from the server auth secret). Wire it at startup; when
// unset the cookie carries a bare index and deployment ID without a signature.
func (p *Proxy) SetStickySecret(key []byte) {
	p.stickySecret.Store(&key)
}

func (p *Proxy) stickySecretBytes() []byte {
	if ptr := p.stickySecret.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

// signStickyValue returns the signed sticky-cookie value "<index>.<deploymentID>.<hmac16>".
// The HMAC binds slug, index, and deploymentID so a value cannot be replayed for a
// different app, replica index, or deployment. Old 2-part cookies and bare integers do
// not satisfy the 3-part format and are treated as stale, causing a re-pick.
func signStickyValue(key []byte, slug string, index int, deploymentID int64) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s\x00%d\x00%d", slug, index, deploymentID)
	return strconv.Itoa(index) + "." + strconv.FormatInt(deploymentID, 10) + "." + hex.EncodeToString(mac.Sum(nil))[:16]
}

// verifyStickyValue parses and authenticates a signed sticky-cookie value.
// Returns (index, deploymentID, true) only when the value is exactly 3 parts
// and the HMAC matches. A 2-part old cookie or bare integer returns (0, 0, false).
func verifyStickyValue(key []byte, slug, value string) (int, int64, bool) {
	// Require exactly "<idx>.<depID>.<hmac>" — 3 dot-separated parts.
	first, rest, found := strings.Cut(value, ".")
	if !found {
		return 0, 0, false
	}
	depStr, _, found2 := strings.Cut(rest, ".") // _ is the hmac segment; the full value is validated by hmac.Equal below
	if !found2 {
		// 2-part old format: stale.
		return 0, 0, false
	}
	idx, err := strconv.Atoi(first)
	if err != nil {
		return 0, 0, false
	}
	depID, err := strconv.ParseInt(depStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if !hmac.Equal([]byte(value), []byte(signStickyValue(key, slug, idx, depID))) {
		return 0, 0, false
	}
	return idx, depID, true
}

// stickyIndex extracts the replica index and deployment ID from a sticky-cookie
// value, verifying its signature when signing is enabled. In unsigned mode the
// expected format is "<idx>.<deploymentID>"; a bare integer is treated as stale
// (returns false) so the request re-picks via least-connections.
func (p *Proxy) stickyIndex(slug, value string) (int, int64, bool) {
	if key := p.stickySecretBytes(); len(key) > 0 {
		return verifyStickyValue(key, slug, value)
	}
	// Unsigned mode: expect "<idx>.<deploymentID>".
	idxStr, depStr, found := strings.Cut(value, ".")
	if !found {
		// Bare integer: old unsigned cookie treated as stale.
		return 0, 0, false
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil {
		return 0, 0, false
	}
	depID, err := strconv.ParseInt(depStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return idx, depID, true
}

// stickyCookieAlreadyPins reports whether the request already carries a valid
// sticky cookie pinning exactly (index, deploymentID), so it need not be
// re-signed and re-set. Used by the elastic route to avoid an HMAC + Set-Cookie
// on every steady-state request (the server-side client binding is the routing
// authority there; the cookie is only a hint).
func (p *Proxy) stickyCookieAlreadyPins(r *http.Request, slug string, index int, deploymentID int64) bool {
	c, err := r.Cookie(cookiePrefix + slug)
	if err != nil {
		return false
	}
	idx, dep, ok := p.stickyIndex(slug, c.Value)
	return ok && idx == index && dep == deploymentID
}

// routingCookie builds the cookie that pins a browser to one replica or worker
// slot of an app. Every path that issues or expires the cookie goes through
// here so its scope and security attributes cannot differ between them. Secure
// follows the request scheme: set over HTTPS so the cookie is never sent in
// cleartext, unset over plain HTTP where the browser would otherwise drop it.
// X-Forwarded-Proto is trusted only from configured proxies.
func (p *Proxy) routingCookie(r *http.Request, slug, value string) *http.Cookie {
	return &http.Cookie{
		Name:     cookiePrefix + slug,
		Value:    value,
		Path:     "/app/" + slug + "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   proxytrust.Scheme(r, p.trustedProxyNets()) == "https",
	}
}

// stickyCookieValue returns the value to store in the sticky cookie for a
// replica index and deployment ID: signed when a key is configured,
// "<idx>.<deploymentID>" in unsigned mode.
func (p *Proxy) stickyCookieValue(slug string, index int, deploymentID int64) string {
	if key := p.stickySecretBytes(); len(key) > 0 {
		return signStickyValue(key, slug, index, deploymentID)
	}
	return strconv.Itoa(index) + "." + strconv.FormatInt(deploymentID, 10)
}

// PrepareGenerationSwitch defers affinity changes until a top-level navigation.
// Subrequests of a cancelled switch keep the old page's routing identity.
func (p *Proxy) PrepareGenerationSwitch(w http.ResponseWriter, r *http.Request, slug string, cancel, automatic bool) {
	maxAge := 20
	value := "1"
	if automatic {
		value = "auto"
	}
	if cancel {
		maxAge = -1
		value = ""
	}
	http.SetCookie(w, &http.Cookie{Name: versionSwitchCookiePrefix + slug, Value: value,
		Path: "/app/" + slug + "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: proxytrust.Scheme(r, p.trustedProxyNets()) == "https", MaxAge: maxAge})
}

// AutomaticGenerationSwitchSafe excludes pools whose browser-wide client
// identity could also be carrying a session in another tab.
func (p *Proxy) AutomaticGenerationSwitchSafe(slug string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	return pool != nil && !poolIsElastic(pool) && len(pool.workers) == 0
}

func (p *Proxy) consumeGenerationSwitch(w http.ResponseWriter, r *http.Request, slug string) *http.Request {
	intent, err := r.Cookie(versionSwitchCookiePrefix + slug)
	if err != nil || (intent.Value != "1" && intent.Value != "auto") || !isPageLoad(r) {
		return r
	}
	dest, mode := r.Header.Get("Sec-Fetch-Dest"), r.Header.Get("Sec-Fetch-Mode")
	// Older browsers omit Fetch Metadata; retain the HTML-page-load fallback.
	// Explicit iframe and fetch metadata must never consume a navigation intent.
	if (dest != "" && dest != "document") || (dest == "" && mode != "" && mode != "navigate") {
		return r
	}
	automatic := intent.Value == "auto"
	p.PrepareGenerationSwitch(w, r, slug, true, automatic)
	if automatic {
		if !p.AutomaticGenerationSwitchSafe(slug) {
			return r
		}
		// Preserve both browser-wide identities. Multiplex routing already replaces
		// stale generation pins; a pin issued by another live tab must remain valid.
	} else {
		p.ClearGenerationAffinity(w, r, slug)
	}

	next := r.Clone(r.Context())
	next.Header = r.Header.Clone()
	next.Header.Del("Cookie")
	for _, cookie := range r.Cookies() {
		if cookie.Name != versionSwitchCookiePrefix+slug && (automatic || (cookie.Name != cookiePrefix+slug && cookie.Name != clientCookiePrefix+slug)) {
			next.AddCookie(cookie)
		}
	}
	return next
}

// ClearGenerationAffinity removes this browser's per-app generation pin. The
// following top-level reload is therefore routed to the active generation and
// receives a fresh signed affinity cookie.
func (p *Proxy) ClearGenerationAffinity(w http.ResponseWriter, r *http.Request, slug string) {
	// Elastic affinity is server-side and keyed by the client cookie. Give the
	// reload a new client identity; open requests keep their original binding.
	p.mu.RLock()
	pool := p.pools[slug]
	elastic := pool != nil && (poolIsElastic(pool) || len(pool.workers) > 0)
	p.mu.RUnlock()
	if elastic {
		http.SetCookie(w, &http.Cookie{
			Name: clientCookiePrefix + slug, Value: "", Path: "/app/" + slug + "/",
			HttpOnly: true, SameSite: http.SameSiteLaxMode,
			Secure: proxytrust.Scheme(r, p.trustedProxyNets()) == "https", MaxAge: -1,
		})
	}
	expired := p.routingCookie(r, slug, "")
	expired.MaxAge = -1
	http.SetCookie(w, expired)
}

// SetTrustedProxies configures the upstream-proxy CIDRs whose forwarding
// headers are trusted (see Proxy.trustedProxies). Wire it from
// cfg.TrustedProxyNets at startup, before serving. Safe to leave unset (trust
// no peer) for a directly-exposed deployment.
func (p *Proxy) SetTrustedProxies(nets []*net.IPNet) {
	p.trustedProxies.Store(&nets)
}

// trustedProxyNets returns the configured trusted-proxy CIDRs, or nil when none
// are set (trust no peer).
func (p *Proxy) trustedProxyNets() []*net.IPNet {
	if ptr := p.trustedProxies.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

func (p *Proxy) SetClientIPResolver(fn func(*http.Request) string) {
	if fn == nil {
		p.clientIP.Store(nil)
		return
	}
	f := clientIPFn(fn)
	p.clientIP.Store(&f)
}

// SetTracing wires the tracing configuration and shared ring buffer into the
// proxy. Must be called once at startup before traffic arrives. Passing a nil
// buffer disables span recording but still propagates traceparent when
// cfg.Enabled — useful for testing or for deployments that want apps to trace
// without surfacing anything in the UI.
func (p *Proxy) SetTracing(cfg config.TracingConfig, buf *tracing.Buffer) {
	p.mu.Lock()
	p.traceCfg = cfg
	p.traceBuffer = buf
	p.mu.Unlock()
}

// tracerHolder boxes a trace.Tracer interface so it can live in an
// atomic.Pointer.
type tracerHolder struct{ tracer trace.Tracer }

// SetSpanTracer makes t the source of every /app/* proxy span while tracing
// is enabled: the span is exported through t's provider and its IDs and
// sampled flag are what the app receives in traceparent. A nil t restores the
// dependency-free path that only feeds the ring buffer.
func (p *Proxy) SetSpanTracer(t trace.Tracer) {
	if t == nil {
		p.spanTracer.Store(nil)
		return
	}
	p.spanTracer.Store(&tracerHolder{tracer: t})
}

func (p *Proxy) loadSpanTracer() trace.Tracer {
	if h := p.spanTracer.Load(); h != nil {
		return h.tracer
	}
	return nil
}

// SetWakeTrigger registers a callback invoked (in a goroutine) when a request
// arrives for a slug with no registered backend, or when a forward error
// occurs in clustered mode. The callback issues the BeginWake CAS and, if this
// instance is the active owner, drives the wake inline. Called at startup on
// EVERY instance (not owner-gated) so a standby can arm the DB waking transition
// even though only the active executes the deploy. ctx carries the triggering
// request's /app span (when a span tracer is wired) so the wake can nest under
// it; it is never cancelled, because the wake outlives the request.
func (p *Proxy) SetWakeTrigger(fn func(ctx context.Context, slug string)) {
	p.mu.Lock()
	p.wakeTrigger = fn
	p.mu.Unlock()
}

// SetStatusOverlay turns the injected disconnect overlay on or off. It takes
// effect on the next response from every backend, including ones already
// registered.
func (p *Proxy) SetStatusOverlay(enabled bool) {
	p.statusOverlay.Store(enabled)
}

// SetSupportSessions enables support-session HTML safety treatment. Unlike
// optional page chrome, a request carrying a support identity always receives
// the banner when injection is technically possible.
func (p *Proxy) SetSupportSessions(enabled bool) { p.supportSessions.Store(enabled) }

// StatusOverlayEnabled reports whether app HTML is currently being rewritten.
func (p *Proxy) StatusOverlayEnabled() bool {
	return p.statusOverlay.Load()
}

type appNavCacheOriginKey struct{}

// appNavSettings is the app switcher's live configuration. Stored behind one
// pointer so both fields change atomically together.
type appNavSettings struct {
	// homeURL is where the switcher's "All apps" link points: the control
	// origin's dashboard, which is a different host from the app page whenever
	// server.app_origin is set.
	homeURL string
	// cacheOrigin is the HTTPS origin eligible for external script delivery.
	cacheOrigin string
}

// SetEnvironment enables optional deployment identity for app documents.
// Copy the immutable startup value so callers cannot mutate live settings.
func (p *Proxy) SetEnvironment(e *config.EnvironmentConfig) {
	if e == nil {
		p.environment.Store(nil)
		return
	}
	copy := *e
	p.environment.Store(&copy)
}

// SetDashboardURL supplies recovery links even when the app switcher is disabled.
func (p *Proxy) SetDashboardURL(home string) { p.dashboardURL.Store(&home) }

// SetAppNav turns the injected app switcher on or off, and sets where its "All
// apps" link points. It takes effect on the next response from every backend,
// including ones already registered.
//
// An empty homeURL leaves the link relative, which is correct only when apps
// and the dashboard share an origin.
func (p *Proxy) SetAppNav(enabled bool, homeURL string) {
	p.SetAppNavForOrigin(enabled, homeURL, "")
}

// SetAppNavForOrigin sets the dedicated app origin eligible for cached delivery.
func (p *Proxy) SetAppNavForOrigin(enabled bool, homeURL, cacheOrigin string) {
	if !enabled {
		p.appNav.Store(nil)
		return
	}
	p.appNav.Store(&appNavSettings{homeURL: homeURL, cacheOrigin: cacheOrigin})
}

// AppNavEnabled reports whether the app switcher is currently being injected.
func (p *Proxy) AppNavEnabled() bool {
	return p.appNav.Load() != nil
}

// SetAppFavicon enables or disables contextual browser identity on proxied app
// HTML and ShinyHub-owned lifecycle pages. App-authored favicon and title
// elements always win; a missing title receives the app name as a fallback.
func (p *Proxy) SetAppFavicon(enabled bool) {
	p.appFavicon.Store(enabled)
}

// SetWebSocketCompression enables or disables proxy-side permessage-deflate
// for backends that do not negotiate it. Only upgrades that begin after the
// change are affected.
func (p *Proxy) SetWebSocketCompression(enabled bool) {
	p.wsCompression.Store(enabled)
}

// wakeContext is the context a wake trigger receives for a request whose
// context is ctx: only the request's span context, so the wake parents on the
// request's span. It carries neither the request's cancellation or deadline
// (the wake keeps running after the client has gone) nor its other values (the
// authenticated user, the response recorder), which a long-running wake must
// not retain. Without a span on ctx (no span tracer wired) the wake has nothing
// to inherit, so it gets context.Background() and the request path pays no
// allocation for it.
func wakeContext(ctx context.Context) context.Context {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return context.Background()
	}
	return trace.ContextWithSpanContext(context.Background(), sc)
}

// getWakeTrigger returns the current wake trigger under the read lock.
func (p *Proxy) getWakeTrigger() func(context.Context, string) {
	p.mu.RLock()
	fn := p.wakeTrigger
	p.mu.RUnlock()
	return fn
}

// renderAppDownPage builds a static (non-reloading) page for an app that will
// not come up on its own: "crashed" and "failed" show the given reason,
// "stopped" explains it was stopped. All link to the app's dashboard page, where
// a manager sees the full detail and can Restart. Anyone who can open the app
// sees this page, so the reason must not carry app log output.
func renderAppDownPage(state, slug, reason string) string {
	esc := html.EscapeString
	heading, body := "This app is stopped", `<p>It has been stopped and is not currently running.</p>`
	if state == "crashed" || state == "failed" {
		heading = "This app crashed"
		if state == "failed" {
			heading = "This app is unavailable"
		}
		if strings.TrimSpace(reason) != "" {
			body = `<pre class="reason">` + esc(reason) + `</pre>`
		} else {
			body = `<p>Its replicas could not be started.</p>`
		}
	}
	return `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>` + esc(heading) + `</title>
<style>
  body { font-family: system-ui, -apple-system, sans-serif; background:#0b1020; color:#e8eeff; margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center; }
  .card { max-width:680px; padding:32px; }
  h1 { color:#f87171; font-size:1.4rem; margin:0 0 12px; }
  pre.reason { background:rgba(248,113,113,0.12); border:1px solid #f87171; border-radius:8px; padding:14px; overflow:auto; max-height:320px; white-space:pre-wrap; word-break:break-word; font-size:0.82rem; line-height:1.5; }
  a.btn { display:inline-block; margin-top:18px; background:#3b82f6; color:#fff; text-decoration:none; padding:10px 18px; border-radius:8px; }
</style></head>
<body><div class="card">
<h1>` + esc(heading) + `</h1>
` + body + `
<a class="btn" href="/apps/` + esc(slug) + `">Open in dashboard</a>
</div></body></html>`
}

func renderUnknownAppPage(home string) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>App not found · ShinyHub</title><link rel="icon" href="/app/.shinyhub/favicon.ico"><style>
 body{margin:0;min-height:100vh;background:#030510;color:#e8eeff;font:16px/1.5 system-ui,sans-serif;display:grid;place-items:center}
 main{max-width:40rem;padding:32px}h1{font-size:1.5rem;margin:0 0 12px}p{color:#a8b4d4;margin:0 0 24px}a{display:inline-flex;align-items:center;min-height:44px;color:#7dd3fc;text-underline-offset:4px}a:focus-visible{outline:2px solid currentColor;outline-offset:4px}
 @media(prefers-color-scheme:light){body{background:#f4f7fc;color:#16203a}p{color:#45526e}a{color:#075985}}
 </style></head><body><main><h1>App not found</h1><p>This app is not available on this instance. Browse the catalog to find your dashboard.</p><a href="` + html.EscapeString(home) + `">Browse apps</a></main></body></html>`
}

// SetAppStatusLookup registers a callback that reports an app's lifecycle status
// and (for a crashed app) its failure reason. Failed status fences new traffic
// and readiness even while a backend survives; misses for crashed/stopped apps
// render a clear status page. The callback runs outside the route lock and must
// retain failed status during corrective deployments. Leaving it unset preserves
// the loading-page behaviour.
func (p *Proxy) SetAppStatusLookup(fn func(slug string) (status, reason string)) {
	p.mu.Lock()
	p.appStatusFn = fn
	p.mu.Unlock()
}

// SetDataRefreshLookup registers a callback that reports whether a running data
// refresh keeps an app from starting. A visitor who finds no live backend then
// gets a page that says so and waits as long as the refresh does, instead of
// the starting page, which gives up after a minute. The callback runs outside
// the route lock, once per miss.
func (p *Proxy) SetDataRefreshLookup(fn func(slug string) bool) {
	p.mu.Lock()
	p.dataRefreshFn = fn
	p.mu.Unlock()
}

// waitsForDataRefresh reports whether a running data refresh is what keeps slug
// from starting.
func (p *Proxy) waitsForDataRefresh(slug string) bool {
	p.mu.RLock()
	fn := p.dataRefreshFn
	p.mu.RUnlock()
	return fn != nil && fn(slug)
}

// SetVersionSwitchLookup supplies the immutable served bundle's reload policy.
func (p *Proxy) SetVersionSwitchLookup(fn func(string, int64) string) {
	p.mu.Lock()
	p.versionSwitchFn = fn
	p.mu.Unlock()
}

func (p *Proxy) versionSwitchPolicy(slug string, deploymentID int64) string {
	p.mu.RLock()
	fn := p.versionSwitchFn
	p.mu.RUnlock()
	if fn != nil && deploymentID > 0 && p.AutomaticGenerationSwitchSafe(slug) && fn(slug, deploymentID) == "when_hidden" {
		return "when_hidden"
	}
	return "manual"
}

// SetAppNameLookup registers a callback that reports an app's friendly display
// name for browser-title fallback and the injected switcher. Called once at
// startup; an empty or missing result makes the title fall back to the slug and
// lets the switcher derive a readable slug itself.
func (p *Proxy) SetAppNameLookup(fn func(slug string) string) {
	p.mu.Lock()
	p.appNameFn = fn
	p.mu.Unlock()
}

func (p *Proxy) appName(slug string) string {
	p.mu.RLock()
	fn := p.appNameFn
	p.mu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn(slug)
}

func (p *Proxy) appPageTitle(slug string) string {
	name := strings.TrimSpace(p.appName(slug))
	if name == "" {
		name = slug
	}
	return name + " · ShinyHub"
}

// getAppStatusLookup returns the current status lookup under the read lock.
func (p *Proxy) getAppStatusLookup() func(string) (string, string) {
	p.mu.RLock()
	fn := p.appStatusFn
	p.mu.RUnlock()
	return fn
}

// writeWaitPage writes one of the auto-refreshing wait pages (loading,
// deploying, data refresh, waiting-for-capacity).
//
// Cache-Control: no-store is not hygiene here, it is required for correctness.
// All but the capacity page are served with 200, which RFC 9111 lists as heuristically
// cacheable, so a response carrying no freshness information at all may be
// stored and replayed by any shared cache or by the browser's back/forward
// cache. The body is a page whose entire purpose is to stop being true: a
// cached "Starting app…" survives the app starting, and the client then
// refreshes into its own cached copy forever, never reaching the app that is by
// then up. The terminal crashed/stopped pages do not need this, because 503 is
// not heuristically cacheable.
func writeWaitPage(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write([]byte(body)) //nolint:errcheck
}

// A partially restored pool is starting capacity, not a degraded serving pool.
func (p *Proxy) deferStartingCapacity(w http.ResponseWriter, r *http.Request, slug string) bool {
	if fn := p.getAppStatusLookup(); fn != nil {
		status, _ := fn(slug)
		if status == "waking" || status == "starting" {
			p.serveMissPage(w, r, slug, nil)
			return true
		}
	}
	return false
}

// serveMissPage responds to a request for a slug with no live backend. A
// crashed or stopped app gets a clear, static status page so the user sees why
// it is unavailable; an app with a deployment in flight gets the deploying
// wait page (auto-refresh, no give-up, no wake); anything else fires the wake
// trigger and gets an auto-retrying page: the data-refresh page while a refresh
// keeps the app from starting, otherwise the loading page (the normal
// cold-start path).
func (p *Proxy) serveMissPage(w http.ResponseWriter, r *http.Request, slug string, trigger func(context.Context, string)) {
	// A platform probe asked the app a question; a page of the platform's is
	// not the app's answer, and the probe never asks for capacity.
	if IsPlatformProbe(r.Context()) {
		w.Header().Set("X-Shinyhub-Reject", string(ReasonAppNotReady))
		http.Error(w, "App is not ready", http.StatusServiceUnavailable)
		return
	}
	if sr, ok := w.(*statusRecorder); ok {
		sr.fallbackReason = "replica-starting"
		if sr.proxyErr != nil {
			sr.fallbackReason = "upstream-error"
		}
	}
	if fn := p.getAppStatusLookup(); fn != nil {
		switch status, _ := fn(slug); status {
		case "crashed", "failed":
			if sr, ok := w.(*statusRecorder); ok {
				sr.fallbackReason = "app-" + status
			}
			// Deploy and crash diagnostics can carry private log tails. Managers
			// see those through the authenticated API; visitors receive a generic
			// reason.
			reason := "The app stopped unexpectedly. The people who manage it can see the details in the dashboard."
			if status == "failed" {
				reason = "A data producer or deployment failed. An operator must repair the app before it can serve requests."
			}

			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(p.decorateAppPage(renderAppDownPage(status, slug, reason), slug, r))) //nolint:errcheck
			return
		case "stopped":
			if sr, ok := w.(*statusRecorder); ok {
				sr.fallbackReason = "app-stopped"
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(p.decorateAppPage(renderAppDownPage("stopped", slug, ""), slug, r))) //nolint:errcheck
			return
		case "deploying":
			if sr, ok := w.(*statusRecorder); ok {
				sr.fallbackReason = "deploying"
			}
			// A deployment is in flight for this slug (the deploy tears the
			// pool down before the new pool boots). Serve the deploy-aware
			// wait page: no give-up countdown (the pending deployment row
			// resolves on every handler path and the server stops serving
			// this page the moment it does). This branch does not re-fire the
			// wake trigger itself: on the miss path holdForWake already fired
			// it, and on the upstream-error path dead-replica recovery belongs
			// to the watchdog.
			p.answerWait(w, r, slug, deployingPage)
			return
		}
	}
	if trigger != nil {
		wakeCtx := wakeContext(r.Context())
		safego.Go("proxy wake trigger", func() { trigger(wakeCtx, slug) })
	}
	p.mu.RLock()
	registered := p.pools[slug] != nil
	p.mu.RUnlock()
	if sr, ok := w.(*statusRecorder); !ok || sr.proxyErr == nil {
		p.recordReject(w, slug, ReasonReplicaStarting, registered)
	}
	page := loadingPage
	if p.waitsForDataRefresh(slug) {
		page = refreshingPage
		if sr, ok := w.(*statusRecorder); ok && sr.proxyErr == nil {
			sr.fallbackReason = "data-refresh"
		}
	}
	p.answerWait(w, r, slug, page)
}

// answerWait answers a request for an app that is on its way up: a page load
// gets the wait page, anything else a plain 503 it can retry.
//
// An app embedded in another site loads its page into a frame. That is a
// navigation too, and without the page it would never retry by itself.
func (p *Proxy) answerWait(w http.ResponseWriter, r *http.Request, slug, page string) {
	w.Header().Set("Retry-After", "1")
	// Do not hand an HTML shell to an upgrade, mutation, or subresource. Keep
	// legacy GET clients with no negotiation headers on the browser wait path.
	if r.Method != http.MethodGet && r.Method != http.MethodHead || isWSUpgrade(r) ||
		(r.Header.Get("Sec-Fetch-Dest") != "" || r.Header.Get("Accept") != "") && !isPageLoad(r) && !isFrameNavigation(r) {
		http.Error(w, "App is temporarily unavailable; retry shortly.", http.StatusServiceUnavailable)
		return
	}
	writeWaitPage(w, http.StatusOK, p.decorateAppPage(page, slug, r))
}

// SetSlugExists registers a synchronous predicate that the proxy uses to
// distinguish a known-but-not-running slug (serve loading page) from a
// completely unknown slug (return 404). The predicate returns
// (exists, lookupErr); a non-nil err signals the lookup itself failed
// (DB unavailable, context cancelled, etc.) — the proxy must not interpret
// this as "slug missing" and 404 the user. When unset, the proxy falls back
// to always serving the loading page on miss — matching the legacy behaviour
// from before the predicate was wired up.
func (p *Proxy) SetSlugExists(fn func(string) (bool, error)) {
	p.mu.Lock()
	p.slugExists = fn
	p.mu.Unlock()
}

// RecordActivity marks slug as seen and reports a persistent failed WebSocket
// upgrade. HTTP-only probes never arm the connectivity warning.
func (p *Proxy) RecordActivity(slug string) {
	p.observeRelayConnectivity(slug)
	p.seenMu.Lock()
	now := time.Now()
	p.lastSeen[slug] = now
	var warn bool
	if _, ready := p.wsReady[slug]; !ready {
		if first, attempted := p.firstFailedWSAt[slug]; attempted && now.Sub(first) > wsWarnGrace {
			if _, warned := p.wsWarned[slug]; !warned {
				p.wsWarned[slug] = struct{}{}
				warn = true
			}
		}
	}
	p.seenMu.Unlock()
	if warn {
		slog.Error("proxy: app is serving HTTP but no WebSocket has connected after a failed upgrade; check failed upgrades (see docs/reverse-proxy/caddy.md)", "slug", slug, "grace", wsWarnGrace)
	}
}

func (p *Proxy) recordWSFailure(slug string) {
	p.seenMu.Lock()
	defer p.seenMu.Unlock()
	if _, ready := p.wsReady[slug]; ready {
		return
	}
	if _, attempted := p.firstFailedWSAt[slug]; !attempted {
		p.firstFailedWSAt[slug] = time.Now()
	}
}

// serveBackend forwards an admitted request to the chosen backend of a fixed or
// elastic pool. Only an upgrade actually forwarded upstream and answered
// unsuccessfully arms the WebSocket warning: boot parking and admission
// rejections are not proxy faults.
func (p *Proxy) serveBackend(backend *httputil.ReverseProxy, rec *statusRecorder, r *http.Request, slug string, routedAppID int64) {
	r, done := p.recheckWhileOpen(rec, r, slug, routedAppID)
	defer done()
	deadline := p.browserSessionDeadline(r)
	if u := auth.UserFromContext(r.Context()); u != nil && u.SupportSession != nil {
		deadline = u.SupportSession.ExpiresAt
	}
	if !deadline.IsZero() {
		// Bound authenticated browser and support requests to their hard login
		// deadline. The reverse proxy cancels its outbound request and closes
		// an upgraded backend connection when this context ends. Only hijacked
		// connections carry a deadline timer of their own; a plain response the
		// app keeps open (long polling, server-sent events) would otherwise
		// stream under the authenticated identity for as long as the app cared
		// to keep writing. A zero deadline means none, exactly as the hijack
		// tracker reads it.
		ctx, cancel := context.WithDeadlineCause(r.Context(), deadline, errAccessWithdrawn)
		defer cancel()
		r = r.WithContext(ctx)
	}
	// Long-lived requests and WebSockets become idle when they close. Record
	// this before their active connection count is released by the caller.
	defer p.recordRequestClosed(slug)
	if isWSUpgrade(r) {
		defer func() {
			if rec.status != http.StatusSwitchingProtocols {
				p.recordWSFailure(slug)
			}
		}()
	}
	// Capture the browser origin before the reverse proxy rewrites Host.
	if nav := p.appNav.Load(); nav != nil && nav.cacheOrigin != "" && isPageLoad(r) {
		host := strings.TrimPrefix(nav.cacheOrigin, "https://")
		nets := p.trustedProxyNets()
		requestHost := proxytrust.Host(r, nets)
		if proxytrust.Scheme(r, nets) == "https" &&
			strings.EqualFold(strings.TrimSuffix(host, ":443"), strings.TrimSuffix(requestHost, ":443")) {
			r = r.WithContext(context.WithValue(r.Context(), appNavCacheOriginKey{}, nav.cacheOrigin))
		}
	}
	backend.ServeHTTP(rec, r)
}

// LastSeen returns the last time a request was successfully proxied for slug.
// Returns zero time if slug has never been proxied.
func (p *Proxy) LastSeen(slug string) time.Time {
	p.seenMu.RLock()
	defer p.seenMu.RUnlock()
	return p.lastSeen[slug]
}

// recordRequestClosed extends the idle window without representing new
// demand. Warm expansion and relay observation use request starts only.
func (p *Proxy) recordRequestClosed(slug string) {
	p.seenMu.Lock()
	p.lastClosed[slug] = time.Now()
	p.seenMu.Unlock()
}

// connOpened counts a connection routed to slug. The caller holds p.mu, so the
// count cannot rise between an idle check and the removal of the route.
func (p *Proxy) connOpened(slug string) {
	p.seenMu.Lock()
	p.openConns[slug]++
	p.seenMu.Unlock()
}

// connClosed ends a connection counted by connOpened.
func (p *Proxy) connClosed(slug string) {
	p.seenMu.Lock()
	if n := p.openConns[slug] - 1; n > 0 {
		p.openConns[slug] = n
	} else {
		delete(p.openConns, slug)
	}
	p.seenMu.Unlock()
}

// IdleSince returns the latest pool readiness, request start, or close. Unlike
// apps.updated_at, this clock is unaffected by configuration or producer writes.
// LastSeen stays traffic-only so readiness cannot trigger warm expansion.
func (p *Proxy) IdleSince(slug string) time.Time {
	// Relayed sockets belong to a retiring server, so their final close does
	// not pass through this proxy. Observe the lease disappearing and start a
	// full idle window then, conservatively including one polling interval.
	relayActive := p.HasRelaySessions(slug, 0)
	p.mu.Lock()
	defer p.mu.Unlock()
	if pool := p.pools[slug]; pool != nil {
		if relayActive || pool.idleRelayActive {
			pool.idleBaseline = time.Now()
		}
		pool.idleRelayActive = relayActive
	}
	p.seenMu.RLock()
	defer p.seenMu.RUnlock()
	since := p.lastSeen[slug]
	if closed := p.lastClosed[slug]; closed.After(since) {
		since = closed
	}
	if pool := p.pools[slug]; pool != nil && pool.idleBaseline.After(since) {
		since = pool.idleBaseline
	}
	return since
}

// MarkWSReady records that slug has completed at least one WebSocket
// handshake since the last lifecycle reset. Idempotent. Normally called
// by the statusRecorder's onUpgrade hook when the reverse proxy emits
// 101 Switching Protocols, but exported so adapters that route WS traffic
// outside the standard reverse-proxy path can still feed the probe.
func (p *Proxy) MarkWSReady(slug string) {
	p.seenMu.Lock()
	p.wsReady[slug] = struct{}{}
	// A completed handshake ends the "serving without WebSocket" window for this
	// lifecycle: drop the tracking so the warning cannot re-trip until the pool is
	// reset (deregister/hibernate).
	delete(p.firstFailedWSAt, slug)
	delete(p.wsWarned, slug)
	p.seenMu.Unlock()
}

// A retained session already completed its handshake in the retiring process.
func (p *Proxy) observeRelayConnectivity(slug string) {
	if p.relayLeases == nil {
		return
	}
	p.seenMu.RLock()
	_, connected := p.wsReady[slug]
	p.seenMu.RUnlock()
	if connected {
		return
	}
	sessions, _ := p.relayLeases.Sessions(slug, 0, -1, "")
	if sessions > 0 {
		p.MarkWSReady(slug)
	}
}

// IsWSReady reports whether slug has observed a 101 Switching Protocols
// response since the last deregister/hibernate.
func (p *Proxy) IsWSReady(slug string) bool {
	p.observeRelayConnectivity(slug)
	p.seenMu.RLock()
	defer p.seenMu.RUnlock()
	_, ok := p.wsReady[slug]
	return ok
}

// wsWarnGrace is how long an app may serve real HTTP traffic without any
// completed WebSocket handshake before the proxy treats the realtime channel as
// broken. A Shiny/Streamlit client opens its WebSocket within a second or two of
// loading, so a sustained gap means the upgrade is not getting through - most
// commonly a reverse proxy that does not forward WebSocket upgrades.
const wsWarnGrace = 20 * time.Second

// ConnectivityHealth reports the realtime-connection health for slug since its
// pool was last (re)registered:
//
//   - everConnected is true once at least one WebSocket handshake has completed.
//   - servingWithoutWS is true when a routed WebSocket upgrade has failed for longer
//     than wsWarnGrace but no WebSocket has ever connected - the signature of a
//     reverse proxy blocking the WebSocket upgrade, which leaves the page
//     rendering while every interaction fails.
//
// The two are mutually exclusive; a never-served or still-within-grace app
// reports (false, false). The app-detail envelope combines this with the app's
// running state to surface an operator warning.
func (p *Proxy) ConnectivityHealth(slug string) (everConnected, servingWithoutWS bool) {
	p.observeRelayConnectivity(slug)
	p.seenMu.RLock()
	defer p.seenMu.RUnlock()
	if _, ok := p.wsReady[slug]; ok {
		return true, false
	}
	if first, ok := p.firstFailedWSAt[slug]; ok && time.Since(first) > wsWarnGrace {
		return false, true
	}
	return false, false
}

// MarkSynced marks the proxy as having completed at least one pool
// synchronisation from the authoritative DB. On single-node deployments this
// is called at startup so /readyz is unchanged. On clustered deployments the
// pool syncer calls this after its first successful pass.
func (p *Proxy) MarkSynced() { p.syncedOnce.Store(true) }

// SyncedOnce reports whether MarkSynced has been called at least once.
func (p *Proxy) SyncedOnce() bool { return p.syncedOnce.Load() }

// SetAppReadyFunc wires an injected predicate that serveReadyProbe uses
// instead of IsWSReady when determining whether a slug is ready. When fn is
// nil (the default), serveReadyProbe reverts to IsWSReady. Called at most once
// at startup; reads on the hot path are lock-free via atomic.Pointer.
func (p *Proxy) SetAppReadyFunc(fn func(slug string) bool) {
	if fn == nil {
		p.appReadyFunc.Store(nil)
		return
	}
	f := appReadyFuncT(fn)
	p.appReadyFunc.Store(&f)
}

// SetOnMissSync registers a function called synchronously when a request
// arrives for a slug with no live pool, before the loading page is served.
// In clustered mode the pool syncer wires this to SyncSlug so a freshly-
// active app becomes routable on the very first request rather than after the
// next background tick. When fn is nil (the default, and always on single-node)
// the miss path is byte-for-byte unchanged. Called at most once at startup.
func (p *Proxy) SetOnMissSync(fn func(slug string)) {
	if fn == nil {
		p.onMissSync.Store(nil)
		return
	}
	f := onMissSyncFuncT(fn)
	p.onMissSync.Store(&f)
}

// clearWSReadyLocked drops any cached readiness for slug and resets the
// serving-without-WebSocket tracking, so a re-woken or re-registered pool gets a
// fresh detection window. Caller must hold p.seenMu for writing.
func (p *Proxy) clearWSReadyLocked(slug string) {
	delete(p.wsReady, slug)
	delete(p.firstFailedWSAt, slug)
	delete(p.wsWarned, slug)
}

// clearWSReady drops any cached readiness for slug.
func (p *Proxy) clearWSReady(slug string) {
	p.seenMu.Lock()
	p.clearWSReadyLocked(slug)
	p.seenMu.Unlock()
}

// SetPoolSize initialises or resizes the replica pool for slug.
// It is idempotent: growing preserves existing replicas; shrinking drops
// trailing slots. Callers must invoke this before RegisterReplica.
// The per-replica session cap is preserved across resizes; set it separately
// via SetPoolCap.
func (p *Proxy) SetPoolSize(slug string, size int) {
	if size < 1 {
		size = 1
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pool, ok := p.pools[slug]
	if !ok {
		p.pools[slug] = p.newBackendPoolLocked(slug, size)
		return
	}
	if size < len(pool.replicas) {
		pool.replicas = pool.replicas[:size]
	}
	for len(pool.replicas) < size {
		pool.replicas = append(pool.replicas, nil)
	}
	pool.size = size
}

// SetPoolCap sets the per-replica active-session cap for slug. Once every
// non-nil replica reaches this count, new requests without a valid sticky
// cookie are shed with 503 Retry-After. A value of 0 means unlimited.
// Creates the pool (size 1) if it does not yet exist so callers can configure
// the cap before spawning replicas.
func (p *Proxy) SetPoolCap(slug string, max int) {
	if max < 0 {
		max = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pool, ok := p.pools[slug]
	if !ok {
		pool = p.newBackendPoolLocked(slug, 1)
		p.pools[slug] = pool
	}
	pool.maxSessions = max
}

// SetPoolMode sets the worker-isolation mode and elastic sizing parameters for
// slug's pool. When mode is grouped or per_session the pool switches to
// demand-driven routing via the workers map; when mode is multiplex (or the
// empty string) the pool reverts to the dense replicas slice. Mirrors
// SetPoolCap's locking pattern. Creates the pool (size 1) if absent.
func (p *Proxy) SetPoolMode(slug string, mode config.WorkerIsolationMode, groupedSize, maxWorkers int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool, ok := p.pools[slug]
	if !ok {
		pool = p.newBackendPoolLocked(slug, 1)
		p.pools[slug] = pool
	}
	if mode != pool.mode && (len(pool.drainingGenerations) > 0 || len(pool.candidates) > 0) {
		return
	}
	pool.mode = mode
	pool.groupedSize = groupedSize
	pool.maxWorkers = maxWorkers
	if mode != config.IsolationMultiplex && mode != "" {
		// Elastic mode: initialise workers map if not already set.
		if pool.workers == nil {
			pool.workers = make(map[int]*replicaBackend)
		}
	} else {
		// Multiplex (including zero value): clear any elastic state so a stale
		// workers map never makes the pool look routable via poolHasAny.
		pool.workers = nil
	}
}

// SetPoolWarmSpares sets the desired count of never-used elastic workers kept
// ready for immediate assignment. ReconcileElasticWarmSpares performs the
// actual spawn/retire work separately so callers can update several pool knobs
// atomically before provisioning begins.
func (p *Proxy) SetPoolWarmSpares(slug string, warmSpares int) {
	if warmSpares < 0 {
		warmSpares = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pool, ok := p.pools[slug]
	if !ok {
		pool = p.newBackendPoolLocked(slug, 1)
		p.pools[slug] = pool
	}
	if pool.maxWorkers > 0 && warmSpares > pool.maxWorkers {
		warmSpares = pool.maxWorkers
	}
	pool.warmSpareTarget = warmSpares
}

// SetPoolAppID records the numeric database primary key for the app that owns
// slug's pool. The session reporter uses this to write replica_sessions rows
// keyed by app_id without a DB lookup at snapshot time. Call this alongside
// SetPoolSize whenever the app's ID is known. Creates the pool (size 1) if it
// does not yet exist. A zero appID is ignored so callers that do not know the
// ID (e.g. single-node paths that never use the reporter) are safe to omit it.
func (p *Proxy) SetPoolAppID(slug string, appID int64) {
	if appID == 0 {
		return
	}
	p.mu.Lock()
	pool, ok := p.pools[slug]
	if !ok {
		pool = p.newBackendPoolLocked(slug, 1)
		p.pools[slug] = pool
	}
	var staleTerminations []func()
	replaced := false
	if previous := pool.appID.Load(); previous != 0 && previous != appID {
		// A deleted-and-recreated slug is a different security principal. Fence
		// every old backend before publishing the replacement ID so clustered
		// reconciliation cannot route new support identity to old code.
		if p.poolEpoch == nil {
			p.poolEpoch = make(map[string]uint64)
		}
		p.poolEpoch[slug]++
		for _, cs := range p.clients[slug] {
			if cs.releaseTimer != nil {
				cs.releaseTimer.Stop()
				cs.releaseTimer = nil
			}
		}
		for _, worker := range pool.workers {
			if term := p.terminateWorkerLocked(slug, worker); term != nil {
				staleTerminations = append(staleTerminations, term)
			}
		}
		pool.candidates = nil
		pool.drainingGenerations = nil
		pool.generationPolicies = nil
		pool.activeDeploymentID = 0

		pool.replicas = make([]*replicaBackend, pool.size)
		pool.workers = make(map[int]*replicaBackend)
		delete(p.clients, slug)
		replaced = true
	}
	pool.appID.Store(appID)
	p.mu.Unlock()
	if replaced {
		p.clearWSReady(slug)
	}
	for _, term := range staleTerminations {
		safego.Go("proxy stale worker terminate", term)
	}
}

// EnableImmediateFlush wires the channel that the session reporter reads to
// detect 0->active transitions. The channel must be buffered (capacity >= 1).
// Call once at startup before serving; never call it again. Passing a nil
// channel is a no-op (disables the feature, used by single-node paths).
func (p *Proxy) EnableImmediateFlush(ch chan string) {
	if ch == nil {
		return
	}
	p.mu.Lock()
	p.immediateFlush = ch
	p.mu.Unlock()
}

// backendResponseHeaderTimeout bounds how long the proxy waits for an app to
// send its response headers after the request is written. A hung app (stuck in
// a long computation or deadlocked) that accepts the connection but never
// responds would otherwise block the forwarding goroutine indefinitely; this
// releases it, routing through the ErrorHandler (wake + loading page) instead.
// It bounds only the header wait, so streaming response bodies and WebSocket
// upgrades (whose 101 headers arrive immediately) are unaffected.
const backendResponseHeaderTimeout = 120 * time.Second

// newBackendTransport returns the HTTP transport for local (native/docker) and
// VPC-internal (fargate) app backends. It mirrors http.DefaultTransport's
// connection settings but adds a ResponseHeaderTimeout backstop and raises
// MaxIdleConnsPerHost: every replica is a single host that may carry many
// concurrent Shiny sessions, so the net/http default of 2 idle conns per host
// causes needless connection churn.
//
// The total across hosts is left uncapped. All replicas share this transport,
// so a total cap is reached by a handful of busy apps together, and from then
// on each returning connection evicts another replica's idle one, which that
// replica redials on its next request. The per-host cap and IdleConnTimeout
// bound what stays open.
func newBackendTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = backendResponseHeaderTimeout
	t.MaxIdleConnsPerHost = 64
	t.MaxIdleConns = 0
	return t
}

// defaultBackendTransport is the shared transport used for nil-base replica
// registrations. *http.Transport is safe for concurrent use and pools
// connections, so a single shared instance is correct and avoids the
// connection leak a per-replica transport would cause.
var defaultBackendTransport = newBackendTransport()

// RegisterReplica registers a backend URL at the given index within slug's pool.
// base is the HTTP transport used for outbound requests; nil uses the tuned
// defaultBackendTransport. Remote tunnel URLs may carry a path prefix (e.g. /v1/data/<token>)
// that is prepended to every forwarded app-relative path. deploymentID is stamped
// into the sticky cookie so a stale cookie from a previous deployment causes a
// re-pick rather than pinning the client to a potentially wrong replica.
// Returns an error if the pool size has not been set or the index is out of range.
func (p *Proxy) RegisterReplica(slug string, index int, targetURL string, base http.RoundTripper, deploymentID int64, expectedAppID ...int64) error {
	target, err := url.Parse(targetURL)
	if err != nil {
		return fmt.Errorf("register %s#%d: invalid url: %w", slug, index, err)
	}
	if target.Scheme == "" || target.Host == "" {
		return fmt.Errorf("register %s#%d: url needs scheme and host", slug, index)
	}
	if base == nil {
		base = defaultBackendTransport
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= pool.size {
		return fmt.Errorf("register %s#%d: pool size not set or index out of range", slug, index)
	}
	ownerAppID := pool.appID.Load()
	if len(expectedAppID) > 1 {
		return fmt.Errorf("register %s#%d: multiple expected app IDs", slug, index)
	}
	if len(expectedAppID) == 1 {
		if expectedAppID[0] <= 0 {
			return fmt.Errorf("register %s#%d: invalid expected app ID", slug, index)
		}
		if ownerAppID != expectedAppID[0] {
			return fmt.Errorf("register %s#%d: app identity changed", slug, index)
		}
		ownerAppID = expectedAppID[0]
	}

	if !pool.idleReady || (deploymentID != 0 && pool.activeDeploymentID != deploymentID) {
		pool.idleBaseline = time.Now()
		pool.idleReady = true
	}
	pool.replicas[index] = p.newReplicaBackend(pool, slug, index, target, targetURL, base, deploymentID, ownerAppID)
	if deploymentID != 0 {
		pool.activeDeploymentID = deploymentID
	}
	// A freshly registered backend has not yet proven it accepts WS upgrades.
	// Clearing here also covers the hot-redeploy path where a caller swaps
	// replicas without an intermediate Deregister.
	p.clearWSReady(slug)
	return nil
}

// newReplicaBackend constructs one multiplex backend. The caller holds p.mu
// and has already validated the target, owning pool, index and app identity.
// Keeping construction in one place ensures staged generations receive the
// same forwarding, security and response-injection behavior as legacy active
// registrations.
func (p *Proxy) newReplicaBackend(pool *backendPool, slug string, index int, target *url.URL, targetURL string, base http.RoundTripper, deploymentID, ownerAppID int64) *replicaBackend {
	rp := httpbuf.ReverseProxy(target)
	slugCopy := slug
	// Capture pre-response upstream failures (connection refused, timeout)
	// onto the statusRecorder so the trace span surfaces span.Error.
	//
	// A pre-response upstream error means the backend is unreachable: the
	// replica was hibernated, stopped, or died between its pool registration
	// and this forwarded request. Trigger a wake and serve the loading page
	// (HTTP 200) so the client retries while the replica is (re)started, instead
	// of a dead-end 502. The loading page self-limits to ~60 s of retries
	// (the loading page's time budget on the client), so a genuinely broken backend ends
	// in the bounded "try again" page rather than looping. This recovery is
	// unconditional: it applies to single-node and clustered deployments alike
	// (the wake trigger is wired on every instance), since the dead-replica race
	// happens in both.
	rp.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
		if refuseWithdrawn(w, req) {
			return
		}
		if errors.Is(err, ErrReplicaStarting) {
			slog.Info("proxy_deferred", "slug", slugCopy, "reason", "replica-starting")
			p.serveMissPage(w, req, slugCopy, nil)
			return
		}
		slog.Warn("proxy_upstream_error", "slug", slugCopy, "error", err.Error())
		if sr, ok := w.(*statusRecorder); ok {
			sr.proxyErr = err
		}
		p.serveMissPage(w, req, slugCopy, p.getWakeTrigger())
	}
	// ErrorHandler does not fire for failures after the response header was
	// sent: ReverseProxy reports those only on the body copy. Wrap the
	// transport so a mid-stream upstream read error is captured too, which is
	// the only signal that admits an otherwise-200, not-slow span to the buffer.
	rp.Transport = &errCapturingTransport{base: base}
	// Strip any backend Set-Cookie that collides with ShinyHub's reserved
	// cookie namespaces so a deployer-controlled app cannot set the platform's
	// session/sticky/elastic-client-id cookies in a visitor's browser, then
	// (when enabled) add the status overlay to HTML page loads.
	rp.ModifyResponse = chainModifyResponse(rewriteAppRedirect(slugCopy, target), p.modifyResponseFor(slugCopy, deploymentID))
	rp.Director = func(req *http.Request) {
		// Before any header is set below, so the client cannot name one of ours.
		dropHopByHopHeaders(req.Header)
		// Populate standard forwarding headers so backend apps (uvicorn with
		// --proxy-headers, R Shiny httpuv, Dash, custom FastAPI, etc.) can
		// reconstruct the external request. We only set when absent so an
		// edge proxy (nginx/Caddy) terminating TLS upstream keeps authority.
		// Go's ReverseProxy appends the direct peer to X-Forwarded-For
		// after the Director runs; we don't duplicate that.
		//
		// The RFC 7239 Forwarded header carries the client source port
		// alongside the IP — useful for backends that parse it. Uvicorn's
		// ProxyHeadersMiddleware does NOT read Forwarded and hardcodes
		// scope["client"] port to 0 whenever it sees X-Forwarded-For; that
		// zero-port behaviour is an uvicorn design choice, not something
		// this proxy can fix from here.
		scheme := "http"
		if req.TLS != nil {
			scheme = "https"
		}
		clientIP := ""
		if cip, _, err := net.SplitHostPort(req.RemoteAddr); err == nil {
			clientIP = cip
		}
		// Trust client-supplied forwarding headers only from a configured proxy
		// peer; for a direct/untrusted client, strip and repopulate them from our
		// own view so the backend app cannot be fed a spoofed client IP, scheme,
		// or host.
		applyForwardingHeaders(req, scheme, clientIP, proxytrust.PeerIsTrusted(req, p.trustedProxyNets()))
		// Never leak ShinyHub's own auth/session/sticky cookies to the
		// (deployer-controlled) app backend.
		stripInternalCookies(req)
		// Strip inbound platform identity headers and (when enabled for
		// this pool and a user is authenticated) inject the real ones.
		applyIdentityHeaders(req, pool, slugCopy, ownerAppID, &p.identityProvider)
		// Ask for a body ModifyResponse can splice ShinyHub's scripts into.
		p.relaxEncodingForInjection(req)

		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		appRelativeURL(req.URL, slugCopy, target)
		req.Host = target.Host
	}
	return &replicaBackend{index: index, ownerAppID: ownerAppID, targetURL: targetURL, workerNode: workerNodeOf(base), deploymentID: deploymentID, rp: rp}
}

// StagePool keeps a freshly deregistered app off the request path while its
// replacement boots. Call the returned function after durable promotion, or
// Deregister on failure. A stale completion cannot publish a replacement pool.
func (p *Proxy) StagePool(slug string) func() {
	p.mu.Lock()
	pool := p.pools[slug]
	if pool == nil {
		pool = p.newBackendPoolLocked(slug, 1)
		p.pools[slug] = pool
	}
	pool.publicationPending = true
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		if p.pools[slug] != pool || !pool.publicationPending {
			p.mu.Unlock()
			return
		}
		pool.publicationPending = false
		epoch := p.poolEpoch[slug]
		elastic := poolIsElastic(pool)
		p.mu.Unlock()
		if elastic {
			p.ReconcileElasticWarmSparesAtEpoch(slug, epoch)
		}
	}
}

// SetGenerationActivationToken associates an opaque browser-facing token with
// an internal deployment identity. It updates response injection dynamically,
// including backends registered before the token was loaded from the store.
func (p *Proxy) SetGenerationActivationToken(slug string, deploymentID int64, token string) {
	if deploymentID <= 0 || token == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil {
		pool = p.newBackendPoolLocked(slug, 1)
		p.pools[slug] = pool
	}
	if pool.generationTokens == nil {
		pool.generationTokens = make(map[int64]string)
	}
	pool.generationTokens[deploymentID] = token
}

func (p *Proxy) generationActivationToken(slug string, deploymentID int64) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if pool := p.pools[slug]; pool != nil {
		return pool.generationTokens[deploymentID]
	}
	return ""
}

// ActiveGenerationActivationToken returns the token for the generation this
// proxy can route right now. The version endpoint uses this local publication
// state rather than the DB pointer so it never advertises a cutover before the
// route table has switched.
func (p *Proxy) ActiveGenerationActivationToken(slug string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if pool == nil || pool.activeDeploymentID <= 0 || !poolHasAny(pool) {
		return "", false
	}
	token := pool.generationTokens[pool.activeDeploymentID]
	return token, token != ""
}

// HasDrainingGeneration reports whether an older generation still owns open
// tunnels. V1 permits at most one handoff at a time.
func (p *Proxy) HasDrainingGeneration(slug string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	return pool != nil && len(pool.drainingGenerations) > 0
}

// StageGeneration allocates an unpublished fixed-replica generation. It is
// uses a multiplex target policy; cross-isolation callers should pass the
// complete target policy to StageGenerationWithPolicy.
func (p *Proxy) StageGeneration(slug string, deploymentID int64, size int) error {
	_, err := p.StageGenerationWithPolicy(slug, deploymentID, size, GenerationPolicy{Mode: config.IsolationMultiplex}, 0)
	return err
}

// RegisterGenerationReplica installs a ready backend into an unpublished
// generation. No request picker reads candidates before ActivateGeneration.
func (p *Proxy) RegisterGenerationReplica(slug string, deploymentID int64, index int, targetURL string, base http.RoundTripper, expectedAppID ...int64) error {
	target, err := url.Parse(targetURL)
	if err != nil {
		return fmt.Errorf("register generation %s#%d: invalid url: %w", slug, index, err)
	}
	if target.Scheme == "" || target.Host == "" {
		return fmt.Errorf("register generation %s#%d: url needs scheme and host", slug, index)
	}
	if base == nil {
		base = defaultBackendTransport
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil {
		return fmt.Errorf("register generation %s#%d: pool not found", slug, index)
	}
	slots, ok := pool.candidates[deploymentID]
	if !ok || index < 0 || index >= len(slots) {
		return fmt.Errorf("register generation %s#%d: generation not staged or index out of range", slug, index)
	}
	if pool.generationPolicies[deploymentID].Mode == config.IsolationGrouped && index != len(slots)-1 {
		return fmt.Errorf("register grouped generation %s#%d: slot was not reserved for this candidate", slug, index)
	}
	ownerAppID := pool.appID.Load()
	if len(expectedAppID) > 1 {
		return fmt.Errorf("register generation %s#%d: multiple expected app IDs", slug, index)
	}
	if len(expectedAppID) == 1 {
		if expectedAppID[0] <= 0 {
			return fmt.Errorf("register generation %s#%d: invalid expected app ID", slug, index)
		}
		if ownerAppID != expectedAppID[0] {
			return fmt.Errorf("register generation %s#%d: app identity changed", slug, index)
		}
		ownerAppID = expectedAppID[0]
	}
	slots[index] = p.newReplicaBackend(pool, slug, index, target, targetURL, base, deploymentID, ownerAppID)
	return nil
}

// ActivateGeneration atomically publishes a complete candidate set for fresh
// browsers and moves the previous active set into cookie-only draining.
func (p *Proxy) ActivateGeneration(slug string, deploymentID int64) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil {
		return 0, fmt.Errorf("activate %s: pool not found", slug)
	}
	slots, ok := pool.candidates[deploymentID]
	if !ok {
		return 0, fmt.Errorf("activate %s: deployment %d is not staged", slug, deploymentID)
	}
	policy := pool.generationPolicies[deploymentID]
	if policy.Mode == config.IsolationGrouped {
		if len(slots) == 0 || slots[len(slots)-1] == nil {
			return 0, fmt.Errorf("activate %s: grouped candidate is not ready", slug)
		}
	} else {
		for i, rep := range slots {
			if rep == nil {
				return 0, fmt.Errorf("activate %s: replica %d is not ready", slug, i)
			}
		}
	}
	previous := pool.activeDeploymentID
	old := activeGenerationBackends(pool)
	if previous == 0 {
		for _, rep := range old {
			if rep != nil && rep.deploymentID != 0 {
				previous = rep.deploymentID
				break
			}
		}
	}
	if previous != 0 {
		pool.generationPolicies[previous] = poolPolicy(pool)
		if pool.drainingGenerations == nil {
			pool.drainingGenerations = make(map[int64][]*replicaBackend)
		}
		for _, rep := range old {
			if rep != nil {
				rep.draining.Store(true)
			}
		}
		pool.drainingGenerations[previous] = old
	}
	publishGenerationPolicy(pool, policy)
	if policy.Mode == config.IsolationGrouped {
		worker := slots[len(slots)-1]
		worker.slotID = worker.index
		worker.status = workerRunning
		worker.handoffReady = true
		if pool.workers == nil {
			pool.workers = make(map[int]*replicaBackend)
		}
		pool.workers[worker.slotID] = worker
		pool.replicas = nil
	} else {
		pool.replicas = slots
		pool.size = len(slots)
	}
	pool.activeDeploymentID = deploymentID
	pool.idleBaseline = time.Now()
	pool.idleReady = true
	delete(pool.candidates, deploymentID)
	p.clearWSReady(slug)
	return previous, nil
}

// RetireGeneration removes a draining generation from cookie routing. Any
// subsequent request carrying its old cookie falls through to the active pool
// and receives refreshed affinity.
func (p *Proxy) RetireGeneration(slug string, deploymentID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil || pool.drainingGenerations == nil {
		return false
	}
	if _, ok := pool.drainingGenerations[deploymentID]; !ok {
		return false
	}
	p.removeGroupedGenerationLocked(slug, pool, deploymentID)
	delete(pool.drainingGenerations, deploymentID)
	delete(pool.generationTokens, deploymentID)
	delete(pool.generationPolicies, deploymentID)
	return true
}

// TryRetireGeneration atomically removes a draining generation only when no
// request is using any of its backends. ServeHTTP holds the matching read lock
// through its active-connection increment, so a sticky request cannot slip in
// between the idle check and route removal.
func (p *Proxy) TryRetireGeneration(slug string, deploymentID int64) bool {
	if p.RetiringParentAlive() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil || pool.activeDeploymentID == deploymentID || pool.drainingGenerations == nil {
		return false
	}
	replicas, ok := pool.drainingGenerations[deploymentID]
	if !ok {
		return false
	}
	for _, replica := range replicas {
		if replica != nil && (replica.activeConns.Load()+p.relaySessions(slug, deploymentID, replica.index, replica.targetURL) > 0 || (pool.generationPolicies[deploymentID].Mode == config.IsolationGrouped && replica.assignedClients > 0)) {
			return false
		}
	}
	p.removeGroupedGenerationLocked(slug, pool, deploymentID)
	delete(pool.drainingGenerations, deploymentID)
	delete(pool.generationTokens, deploymentID)
	delete(pool.generationPolicies, deploymentID)
	return true
}

// IsGenerationDraining reports whether deploymentID is still available only
// to browsers pinned before a handoff.
func (p *Proxy) IsGenerationDraining(slug string, deploymentID int64) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if pool == nil || pool.drainingGenerations == nil {
		return false
	}
	_, ok := pool.drainingGenerations[deploymentID]
	return ok
}

// GenerationDrainingSessions returns the open connection count for one old
// generation and whether its route is still retained.
func (p *Proxy) GenerationDrainingSessions(slug string, deploymentID int64) (int, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if pool == nil {
		return 0, false
	}
	replicas, ok := pool.drainingGenerations[deploymentID]
	if !ok {
		return 0, false
	}
	total := 0
	for _, replica := range replicas {
		if replica != nil {
			total += int(replica.activeConns.Load() + p.relaySessions(slug, deploymentID, replica.index, replica.targetURL))
		}
	}
	return total, true
}

// DrainingReplicaHasRetainedWork includes grouped client bindings and reload-relayed
// sessions, which can own a draining worker even between open HTTP requests.
// A retired route has no remaining work. Callers must independently establish
// that the generation is retiring, rather than an unpublished candidate.
func (p *Proxy) DrainingReplicaHasRetainedWork(slug string, deploymentID int64, index int) bool {
	if p.RetiringParentAlive() {
		return true
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if pool == nil {
		return false
	}
	for _, replica := range pool.drainingGenerations[deploymentID] {
		if replica != nil && replica.index == index && (replica.activeConns.Load()+p.relaySessions(slug, deploymentID, replica.index, replica.targetURL) > 0 ||
			(pool.generationPolicies[deploymentID].Mode == config.IsolationGrouped && replica.assignedClients > 0)) {
			return true
		}
	}
	return false
}

// AbortGeneration removes an unpublished candidate. Active and draining
// generations are never affected, so failed readiness cannot cause downtime.
func (p *Proxy) AbortGeneration(slug string, deploymentID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil || pool.candidates == nil {
		return false
	}
	if _, ok := pool.candidates[deploymentID]; !ok {
		return false
	}
	delete(pool.candidates, deploymentID)
	delete(pool.generationPolicies, deploymentID)
	return true
}

// RevertGeneration restores a previous draining generation after a control-
// plane commit step fails. It is target-gated so a stale rollback cannot undo
// a newer activation. The failed generation is demoted into draining exactly
// as ActivateGeneration demotes an outgoing generation on an ordinary
// handoff, not moved to pool.candidates: candidates are unpublished and
// invisible to BeginHibernate, TryRetireGeneration and cookie-pinned
// reconnects, so putting a generation that was just live and may still hold
// open requests or grouped client bindings there would drop them silently.
// Natural idle retirement (TryRetireGeneration / RetireGeneration) cleans it
// up once its sessions actually end, the same as any other draining
// generation.
func (p *Proxy) RevertGeneration(slug string, failedDeploymentID, previousDeploymentID int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil || pool.activeDeploymentID != failedDeploymentID {
		return fmt.Errorf("revert %s: deployment %d is not active", slug, failedDeploymentID)
	}
	previous, ok := pool.drainingGenerations[previousDeploymentID]
	if !ok {
		return fmt.Errorf("revert %s: previous deployment %d is not draining", slug, previousDeploymentID)
	}
	if pool.drainingGenerations == nil {
		pool.drainingGenerations = make(map[int64][]*replicaBackend)
	}
	failed := activeGenerationBackends(pool)
	pool.generationPolicies[failedDeploymentID] = poolPolicy(pool)
	for _, rep := range failed {
		if rep != nil {
			rep.draining.Store(true)
		}
	}
	for _, rep := range previous {
		if rep != nil {
			rep.draining.Store(false)
		}
	}
	delete(pool.drainingGenerations, previousDeploymentID)
	pool.drainingGenerations[failedDeploymentID] = failed
	policy := pool.generationPolicies[previousDeploymentID]
	publishGenerationPolicy(pool, policy)
	if policy.Mode == config.IsolationGrouped {
		pool.replicas = nil
	} else {
		pool.replicas = previous
		pool.size = len(previous)
	}
	pool.activeDeploymentID = previousDeploymentID
	pool.idleBaseline = time.Now()
	pool.idleReady = true
	return nil
}

// RegisterElasticWorker installs a ready backend into an elastic pool's worker
// map at slotID. It is called by the spawn callback (Task 12/13) once the
// native or Docker process is listening. The pool must already be elastic
// (SetPoolMode with grouped or per_session) and slotID must have been allocated
// by a prior reserveWorker call. The Director and transport setup mirrors
// RegisterReplica exactly so the forwarding behaviour is identical.
//
// If a booting placeholder already exists for slotID (inserted by reserveWorker),
// it is updated in-place to preserve assignedClients; a brand-new entry is
// created only when the slot is absent (e.g. called out of order in tests).
func (p *Proxy) RegisterElasticWorker(slug string, slotID int, targetURL string, base http.RoundTripper, deploymentID int64, expectedAppID ...int64) error {
	return p.registerElasticWorker(slug, slotID, targetURL, base, deploymentID, workerRunning, expectedAppID...)
}

// RegisterSuspendedElasticWorker installs the route metadata for a frozen warm
// spare while leaving it unroutable until the resume callback succeeds.
func (p *Proxy) RegisterSuspendedElasticWorker(slug string, slotID int, targetURL string, base http.RoundTripper, deploymentID int64, expectedAppID ...int64) error {
	return p.registerElasticWorker(slug, slotID, targetURL, base, deploymentID, workerSuspended, expectedAppID...)
}

func (p *Proxy) registerElasticWorker(slug string, slotID int, targetURL string, base http.RoundTripper, deploymentID int64, readyStatus workerStatus, expectedAppID ...int64) error {
	target, err := url.Parse(targetURL)
	if err != nil {
		return fmt.Errorf("register elastic %s#%d: invalid url: %w", slug, slotID, err)
	}
	if target.Scheme == "" || target.Host == "" {
		return fmt.Errorf("register elastic %s#%d: url needs scheme and host", slug, slotID)
	}
	if base == nil {
		base = defaultBackendTransport
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	pool, ok := p.pools[slug]
	if !ok || !poolIsElastic(pool) {
		return fmt.Errorf("register elastic %s#%d: pool not found or not elastic", slug, slotID)
	}
	if pool.activeDeploymentID != 0 && deploymentID != pool.activeDeploymentID {
		return fmt.Errorf("register elastic %s#%d: generation is no longer active", slug, slotID)
	}
	ownerAppID := pool.appID.Load()
	if len(expectedAppID) > 1 {
		return fmt.Errorf("register elastic %s#%d: multiple expected app IDs", slug, slotID)
	}
	if len(expectedAppID) == 1 {
		if expectedAppID[0] <= 0 {
			return fmt.Errorf("register elastic %s#%d: invalid expected app ID", slug, slotID)
		}
		if ownerAppID != expectedAppID[0] {
			return fmt.Errorf("register elastic %s#%d: app identity changed", slug, slotID)
		}
		ownerAppID = expectedAppID[0]
	}

	if !pool.idleReady {
		pool.idleBaseline = time.Now()
		pool.idleReady = true
	}

	slugCopy := slug

	rp := httpbuf.ReverseProxy(target)
	rp.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
		if refuseWithdrawn(w, req) {
			return
		}
		slog.Warn("proxy_upstream_error", "slug", slugCopy, "error", err.Error())
		if sr, ok := w.(*statusRecorder); ok {
			sr.proxyErr = err
		}
		p.serveMissPage(w, req, slugCopy, p.getWakeTrigger())
	}
	rp.Transport = &errCapturingTransport{base: base}
	// Strip any backend Set-Cookie that collides with ShinyHub's reserved
	// cookie namespaces so a deployer-controlled app cannot set the platform's
	// session/sticky/elastic-client-id cookies in a visitor's browser, then
	// (when enabled) add the status overlay to HTML page loads.
	rp.ModifyResponse = chainModifyResponse(rewriteAppRedirect(slugCopy, target), p.modifyResponseFor(slugCopy, deploymentID))
	rp.Director = func(req *http.Request) {
		// Before any header is set below, so the client cannot name one of ours.
		dropHopByHopHeaders(req.Header)
		scheme := "http"
		if req.TLS != nil {
			scheme = "https"
		}
		clientIP := ""
		if cip, _, err := net.SplitHostPort(req.RemoteAddr); err == nil {
			clientIP = cip
		}
		applyForwardingHeaders(req, scheme, clientIP, proxytrust.PeerIsTrusted(req, p.trustedProxyNets()))
		stripInternalCookies(req)
		applyIdentityHeaders(req, pool, slugCopy, ownerAppID, &p.identityProvider)
		// Ask for a body ModifyResponse can splice ShinyHub's scripts into.
		p.relaxEncodingForInjection(req)

		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		appRelativeURL(req.URL, slugCopy, target)
		req.Host = target.Host
	}

	if pool.activeDeploymentID == 0 {
		pool.activeDeploymentID = deploymentID
	}
	if slotID >= pool.nextSlotID {
		pool.nextSlotID = slotID + 1
	}

	// Update the existing booting placeholder in-place to preserve the
	// assignedClients count incremented by bindClient. Create a fresh entry
	// only when the slot is absent (defensive: normal flow always creates a
	// placeholder via reserveWorker before RegisterElasticWorker is called).
	if existing := pool.workers[slotID]; existing != nil {
		if existing.draining.Load() || (pool.activeDeploymentID != 0 && deploymentID != pool.activeDeploymentID) {
			return fmt.Errorf("register elastic %s#%d: generation is no longer active", slug, slotID)
		}
		existing.rp = rp
		existing.ownerAppID = ownerAppID
		existing.targetURL = targetURL
		existing.workerNode = workerNodeOf(base)
		existing.deploymentID = deploymentID
		existing.status = readyStatus
	} else {
		if pool.workers == nil {
			pool.workers = make(map[int]*replicaBackend)
		}
		pool.workers[slotID] = &replicaBackend{
			slotID:       slotID,
			ownerAppID:   ownerAppID,
			status:       readyStatus,
			targetURL:    targetURL,
			workerNode:   workerNodeOf(base),
			deploymentID: deploymentID,
			rp:           rp,
		}
	}

	// Arm grace timers for any clients already bound to this slot that have
	// never opened a connection (ghost clients: they received the loading page
	// but did not reconnect before the worker became ready). Without this, such
	// a client keeps assignedClients == 1 forever because the timer is normally
	// armed only by clientConnClosed, which requires a prior clientConnOpened.
	// Arming here at worker-ready (not at reserve/bind time) ensures a slow cold
	// boot never triggers a premature reclaim: the client gets clientGraceTTL
	// (15 s) from worker-ready to actually connect. clientConnOpened cancels the
	// timer on a real connect so an active client is never interrupted.
	for clientID, cs := range p.clients[slug] {
		if cs.slotID == slotID && cs.liveConns == 0 && cs.releaseTimer == nil {
			p.armClientReleaseLocked(slug, clientID)
		}
	}

	p.clearWSReady(slug)
	return nil
}

// singleJoiningSlash joins two URL path segments with exactly one slash
// between them. When a is empty the result is b unchanged, preserving local
// replica behavior where target.Path is empty.
func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		if a == "" {
			return b
		}
		return a + "/" + b
	}
	return a + b
}

// DeregisterReplicaIfTarget removes the replica at index only while its current
// target still equals expectURL, returning whether it removed the slot. A
// worker-loss pass uses it so it cannot pull a route that a concurrent redeploy
// already re-pointed at a healthy backend: the deploy path registers the new
// route before it persists the new replica row, so a loss pass reading the stale
// row must confirm the live route still belongs to the lost replica before
// deregistering it. Unknown pools, out-of-range indices, and empty slots are
// no-ops.
func (p *Proxy) DeregisterReplicaIfTarget(slug string, index int, expectURL string) bool {
	return p.deregisterReplicaIfTarget(slug, index, expectURL, nil)
}

// DeregisterReplicaIfIdentity also checks the deployment, preserving a new
// generation that reused the endpoint while a stale readiness probe finished.
func (p *Proxy) DeregisterReplicaIfIdentity(slug string, index int, expectURL string, expectDeploymentID int64) bool {
	return p.deregisterReplicaIfTarget(slug, index, expectURL, &expectDeploymentID)
}

func (p *Proxy) deregisterReplicaIfTarget(slug string, index int, expectURL string, expectDeploymentID *int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= len(pool.replicas) {
		return false
	}
	rb := pool.replicas[index]
	if rb == nil || rb.targetURL != expectURL {
		return false
	}
	if expectDeploymentID != nil && rb.deploymentID != *expectDeploymentID {
		return false
	}
	pool.replicas[index] = nil
	p.clearWSReady(slug)
	return true
}

// DetachResult reports whether a target-gated draining slot was detached. A
// matched slot with ActiveConns > 0 is left attached unless force is true.
type DetachResult struct {
	Matched     bool
	Detached    bool
	ActiveConns int64
}

// DetachDrainedReplica atomically verifies, drains, and removes a backend under
// the proxy write lock. ServeHTTP holds the corresponding read lock through
// route selection and the active-connection increment, closing the race where
// a sticky request could enter after a zero-count poll but before deregistration.
func (p *Proxy) DetachDrainedReplica(slug string, index int, expectURL string, force bool) DetachResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= len(pool.replicas) {
		return DetachResult{}
	}
	rb := pool.replicas[index]
	if rb == nil || rb.targetURL != expectURL || !rb.draining.Load() {
		return DetachResult{}
	}
	result := DetachResult{Matched: true, ActiveConns: rb.activeConns.Load() + p.relaySessions(slug, rb.deploymentID, rb.index, rb.targetURL)}
	if result.ActiveConns > 0 && !force {
		return result
	}
	pool.replicas[index] = nil
	result.Detached = true
	p.clearWSReady(slug)
	return result
}

// DrainReplica marks the slot at index in slug's pool as draining and reports
// whether a live backend was marked. A draining slot is skipped by the least-
// connections picker (no new cookie-less sessions) while the sticky-cookie path
// still forwards, so established sessions finish before the slot is stopped.
// Returns false if the pool is absent, the index is out of range, or the slot
// holds no backend - the caller can then treat the scale-down as a no-op.
func (p *Proxy) DrainReplica(slug string, index int) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= len(pool.replicas) {
		return false
	}
	rb := pool.replicas[index]
	if rb == nil {
		return false
	}
	rb.draining.Store(true)
	return true
}

// UndrainReplica clears the drain flag on the slot at index in slug's pool,
// returning it to the least-connections rotation, and reports whether a live
// backend was unmarked. It is the rollback for an aborted scale-down: when the
// stop fails, the still-running replica must resume serving new cookie-less
// sessions instead of being left permanently half-drained. Returns false for an
// absent pool, out-of-range index, or nil slot.
func (p *Proxy) UndrainReplica(slug string, index int) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= len(pool.replicas) {
		return false
	}
	rb := pool.replicas[index]
	if rb == nil {
		return false
	}
	rb.draining.Store(false)
	return true
}

// IsDraining reports whether the slot at index in slug's pool is marked
// draining. Returns false for an absent pool, out-of-range index, or nil slot.
func (p *Proxy) IsDraining(slug string, index int) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= len(pool.replicas) {
		return false
	}
	rb := pool.replicas[index]
	return rb != nil && rb.draining.Load()
}

// ReplicaTargetURL returns the target URL registered for slug at index, or an
// empty string if the slot is unset or the pool does not exist. Useful for
// observability and test assertions.
func (p *Proxy) ReplicaTargetURL(slug string, index int) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= len(pool.replicas) {
		return ""
	}
	if pool.replicas[index] == nil {
		return ""
	}
	return pool.replicas[index].targetURL
}

// ReplicaDeploymentID returns the deployment ID stamped into the replica at
// index for slug, or 0 if the slot is unset or the pool does not exist.
// Used by the pool syncer to diff the current state against the DB row so
// an unchanged slot is not re-registered (which would clear wsReady).
func (p *Proxy) ReplicaDeploymentID(slug string, index int) int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool, ok := p.pools[slug]
	if !ok || index < 0 || index >= len(pool.replicas) {
		return 0
	}
	if pool.replicas[index] == nil {
		return 0
	}
	return pool.replicas[index].deploymentID
}

// dropElasticStateLocked releases the per-slug elastic bookkeeping that must
// not survive pool's removal from p.pools: every pending client grace timer
// is stopped so it cannot fire after clients[slug] is gone, and the slot
// high-water mark is raised to pool.nextSlotID so a pool recreated later for
// the same slug (redeploy, or wake after a hibernate) never reissues a slot
// ID this generation already used. Callers hold p.mu for writing, have
// already confirmed pool is elastic (poolIsElastic), and remain responsible
// for bumping p.poolEpoch[slug] and for stopping the pool's workers.
func (p *Proxy) dropElasticStateLocked(slug string, pool *backendPool) {
	for _, cs := range p.clients[slug] {
		if cs.releaseTimer != nil {
			cs.releaseTimer.Stop()
			cs.releaseTimer = nil
		}
	}
	delete(p.clients, slug)
	if p.slotSeq == nil {
		p.slotSeq = make(map[string]int)
	}
	if pool.nextSlotID > p.slotSeq[slug] {
		p.slotSeq[slug] = pool.nextSlotID
	}
}

// Deregister removes the entire pool for slug from the routing table.
// For elastic pools it dispatches the terminate callback (if set) for every
// worker in the pool and stops pending client release timers for the slug
// before dropping the map, so native or Docker processes are not orphaned on
// redeploy. Multiplex pools retain the previous behaviour (no callbacks).
func (p *Proxy) Deregister(slug string) {
	p.mu.Lock()
	p.deregisterLocked(slug)
	p.mu.Unlock()
	p.clearWSReady(slug)
}

// deregisterLocked removes slug's pool. The caller holds p.mu for writing.
func (p *Proxy) deregisterLocked(slug string) {
	if p.poolEpoch == nil {
		p.poolEpoch = make(map[string]uint64)
	}
	p.poolEpoch[slug]++
	pool := p.pools[slug]
	if pool != nil {
		p.dropElasticStateLocked(slug, pool)
		// Dispatch terminate for each worker. The callback is captured before
		// the loop so it is read once under the lock; goroutines run outside it.
		for _, worker := range pool.workers {
			if term := p.terminateWorkerLocked(slug, worker); term != nil {
				safego.Go("proxy deregister worker terminate", term)
			}
		}
	}
	delete(p.pools, slug)
}

// PoolInUse reports why removing slug's pool right now would disconnect
// someone, or "" when it would not. An app is in use while a request or
// WebSocket is in flight on any backend, a client is bound to an elastic
// worker, a generation is draining or being prepared, a retiring server process
// still holds connections, or a request started or finished within quiet. The
// quiet window covers a visitor who has loaded the page and has not opened a
// WebSocket yet. An unregistered slug with no recent request is not in use.
// The answer is a sample; a caller that acts on it must use DeregisterIfIdle
// to close the window before it mutates.
func (p *Proxy) PoolInUse(slug string, quiet time.Duration) string {
	if reason := p.heldOutsidePool(slug); reason != "" {
		return reason
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.poolInUseLocked(slug, quiet)
}

// PoolIdle reports whether PoolInUse finds nobody to disconnect.
func (p *Proxy) PoolIdle(slug string, quiet time.Duration) bool {
	return p.PoolInUse(slug, quiet) == ""
}

// DeregisterIfIdle removes slug's pool only when PoolInUse finds nobody to
// disconnect. It returns "" when the pool was removed and the reason the app
// is in use otherwise. The check and the removal share one write-lock hold,
// and admission counts a request against its backend while holding the read
// lock, so a request either is counted here and keeps the pool, or finds no
// pool. When a reason is returned the routing table is untouched.
func (p *Proxy) DeregisterIfIdle(slug string, quiet time.Duration) (inUse string) {
	if reason := p.heldOutsidePool(slug); reason != "" {
		return reason
	}
	p.mu.Lock()
	if reason := p.poolInUseLocked(slug, quiet); reason != "" {
		p.mu.Unlock()
		return reason
	}
	p.deregisterLocked(slug)
	p.mu.Unlock()
	p.clearWSReady(slug)
	return ""
}

// heldOutsidePool names a holder of slug's sessions that the routing table
// does not show: a server process that is being replaced and still serves the
// connections it accepted.
func (p *Proxy) heldOutsidePool(slug string) string {
	if p.RetiringParentAlive() || p.HasRelaySessions(slug, 0) {
		return "the previous server process still holds connections"
	}
	return ""
}

// poolInUseLocked is PoolInUse's check over the routing table. Fixed replicas
// live in the replicas slice and elastic workers in the workers map, so both
// are scanned. A client bound to an elastic worker holds its slot through the
// reconnect grace window and while the worker boots, with no connection open,
// so a bound client counts as a session. Open connections are reported ahead
// of the quiet window because every open connection is also a recent request,
// and the count is the more useful answer. The caller holds p.mu.
func (p *Proxy) poolInUseLocked(slug string, quiet time.Duration) string {
	// The per-slug count, not the sum over the pool's current backends: a
	// connection opened before its replica registered again is not in that sum.
	p.seenMu.RLock()
	conns := p.openConns[slug]
	p.seenMu.RUnlock()
	switch {
	case conns == 1:
		return "1 open connection"
	case conns > 1:
		return fmt.Sprintf("%d open connections", conns)
	}
	if pool := p.pools[slug]; pool != nil {
		bound := len(p.clients[slug])
		assigned := 0
		for _, worker := range pool.workers {
			if worker != nil {
				assigned += worker.assignedClients
			}
		}
		if assigned > bound {
			bound = assigned
		}
		switch {
		case bound == 1:
			return "1 visitor holds a worker"
		case bound > 1:
			return fmt.Sprintf("%d visitors hold a worker", bound)
		case len(pool.drainingGenerations) > 0:
			return "a previous version is still draining"
		case len(pool.candidates) > 0:
			return "another version is being prepared"
		}
	} else if len(p.clients[slug]) > 0 {
		return "a visitor holds a worker"
	}
	if quiet > 0 {
		since := time.Now().Add(-quiet)
		p.seenMu.RLock()
		recent := p.lastSeen[slug].After(since) || p.lastClosed[slug].After(since)
		p.seenMu.RUnlock()
		if recent {
			return fmt.Sprintf("a request reached it in the last %s", quiet)
		}
		// A connection relayed by the previous server process closes there, so
		// the lease view is the only place its end is visible.
		if p.relayLeases != nil && p.relayLeases.ReleasedAt(slug).After(since) {
			return fmt.Sprintf("the previous server process released its last connection in the last %s", quiet)
		}
	}
	return ""
}

// RegisteredSlugs returns the set of slugs that currently have a pool entry.
// Used by the pool syncer to deregister slugs that have no routable replicas
// in the DB on a given sync pass.
func (p *Proxy) RegisteredSlugs() map[string]struct{} {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]struct{}, len(p.pools))
	for slug := range p.pools {
		out[slug] = struct{}{}
	}
	return out
}

// BeginHibernate atomically removes slug from the routing table iff no
// activity has been recorded since `since` and no in-flight request is
// currently being proxied. On success it returns true and the caller is
// responsible for stopping the underlying processes. On failure (a request
// raced in or one is mid-flight) it returns false and the routing table is
// untouched, so the caller MUST NOT stop anything.
//
// The two-signal check (lastSeen and per-replica activeConns) is what makes
// this safe to call from the hibernation watchdog. lastSeen catches any
// request that has finished its routing decision and reached RecordActivity
// while activeConns catches a request that has already picked a replica but
// has not yet completed.
func (p *Proxy) BeginHibernate(slug string, since time.Time) bool {
	return p.beginHibernate(slug, since, false)
}

// BeginIdleHibernate additionally rejects a pool becoming ready after the idle
// snapshot. Startup restoration uses BeginHibernate to park newly booted pools
// deliberately; the idle watchdog must give those pools a full idle window.
func (p *Proxy) BeginIdleHibernate(slug string, since time.Time) bool {
	return p.beginHibernate(slug, since, true)
}

func (p *Proxy) beginHibernate(slug string, since time.Time, checkReadiness bool) bool {
	if p.RetiringParentAlive() || p.HasRelaySessions(slug, 0) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seenMu.Lock()
	defer p.seenMu.Unlock()

	if p.lastSeen[slug].After(since) || p.lastClosed[slug].After(since) {
		return false
	}
	if pool := p.pools[slug]; pool != nil {
		if checkReadiness && pool.idleBaseline.After(since) {
			return false
		}
		if len(pool.drainingGenerations) > 0 || len(pool.candidates) > 0 {
			return false
		}
		for _, rep := range pool.replicas {
			if rep != nil && rep.activeConns.Load() > 0 {
				return false
			}
		}
		// Elastic (grouped/per_session) pools keep their live backends in the
		// workers map, not the replicas slice, so the scan above never sees them.
		// A long-lived Shiny WebSocket holds activeConns > 0 on its worker while
		// lastSeen goes stale; without this scan the watchdog would hibernate the
		// pool and tear down the live session mid-use (ARCH-1). workers is nil for
		// multiplex pools without grouped drainers, so this is a no-op there.
		for _, wkr := range pool.workers {
			if wkr != nil && wkr.activeConns.Load() > 0 {
				return false
			}
		}
		for _, generation := range pool.drainingGenerations {
			for _, rep := range generation {
				if rep != nil && rep.activeConns.Load() > 0 {
					return false
				}
			}
		}
		if poolIsElastic(pool) {
			// Elastic workers are not stopped here; the caller (the
			// hibernation watcher) does that once BeginHibernate returns,
			// then retries until every slot confirms. Fence the generation
			// now, before the caller's teardown even starts: bump the epoch
			// so a stale lifetime timer's epoch check (armed against the
			// generation being removed) rejects it, drop the pending client
			// grace timers and clients[slug] so none can route or fire
			// against a pool that no longer exists, and raise the slot
			// high-water mark so a worker woken into a fresh pool for this
			// slug never reuses a slot ID this generation held.
			if p.poolEpoch == nil {
				p.poolEpoch = make(map[string]uint64)
			}
			p.poolEpoch[slug]++
			p.dropElasticStateLocked(slug, pool)
		}
		delete(p.pools, slug)
	}
	delete(p.lastSeen, slug)
	delete(p.lastClosed, slug)
	p.clearWSReadyLocked(slug)
	return true
}

// ReplicaSessionCounts returns a snapshot of the active connection count
// for each replica slot in slug's pool, indexed by replica index. Slots
// with a nil backend return -1. The returned slice length equals the
// current pool size; returns nil if the pool is not registered.
//
// Intended for the metrics endpoint; callers should treat the result as
// a best-effort sample, not a synchronised read (each entry is loaded
// independently).
func (p *Proxy) ReplicaSessionCounts(slug string) []int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if pool == nil {
		return nil
	}
	out := make([]int64, len(pool.replicas))
	for i, rep := range pool.replicas {
		if rep == nil {
			out[i] = -1
			continue
		}
		out[i] = rep.activeConns.Load() + p.relaySessions(slug, rep.deploymentID, rep.index, rep.targetURL)
	}
	return out
}

// PoolSessionStat is a per-pool session snapshot for the metrics collector:
// total active sessions across all live replicas, the per-replica admission cap
// (0 = unlimited), and the number of replicas available for NEW admission. The
// current admission ceiling is Cap*Replicas when Cap > 0.
type PoolSessionStat struct {
	Sessions int
	Cap      int
	// Replicas counts slots that admit new sessions: non-nil and not draining.
	// A draining replica (scale-down in progress) still holds its existing
	// sessions - which are counted in Sessions - but the picker routes no new
	// session to it, so it must not inflate the admission ceiling.
	Replicas int
}

// PoolSessionSnapshot returns a best-effort snapshot of session usage for every
// registered pool, keyed by slug. Taken under the read lock, but per-replica
// counts are loaded independently (not one global instant), matching
// ReplicaSessionCounts. Intended for the Prometheus session gauges.
func (p *Proxy) PoolSessionSnapshot() map[string]PoolSessionStat {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]PoolSessionStat, len(p.pools))
	for slug, pool := range p.pools {
		sessions, admitting := 0, 0
		for _, rep := range activeGenerationBackends(pool) {
			if rep != nil {
				sessions += int(rep.activeConns.Load() + p.relaySessions(slug, rep.deploymentID, rep.index, rep.targetURL))
				if !rep.draining.Load() && (!poolIsElastic(pool) || rep.status == workerRunning) {
					admitting++
				}
			}
		}
		for _, generation := range pool.drainingGenerations {
			for _, rep := range generation {
				if rep != nil {
					sessions += int(rep.activeConns.Load() + p.relaySessions(slug, rep.deploymentID, rep.index, rep.targetURL))
				}
			}
		}
		cap := pool.maxSessions
		if poolIsElastic(pool) {
			cap = perWorkerCap(pool.mode, pool.groupedSize)
		}
		out[slug] = PoolSessionStat{Sessions: sessions, Cap: cap, Replicas: admitting}
	}
	return out
}

// appIDForSlug returns the numeric database app ID recorded for slug's pool and
// true, or 0 and false if the pool is not registered or has no ID set. Used by
// FleetSignal to resolve slug->appID without a DB round-trip at signal time.
func (p *Proxy) appIDForSlug(slug string) (int64, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if pool := p.pools[slug]; pool != nil {
		if id := pool.appID.Load(); id != 0 {
			return id, true
		}
	}
	return 0, false
}

// PoolCap returns the per-replica session cap for slug, or 0 if the pool is
// not registered or the cap is disabled.
func (p *Proxy) PoolCap(slug string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if pool := p.pools[slug]; pool != nil {
		return pool.maxSessions
	}
	return 0
}

// HasLiveReplica reports whether slug has at least one non-nil replica.
func (p *Proxy) HasLiveReplica(slug string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if pool == nil {
		return false
	}
	for _, r := range pool.replicas {
		if r != nil {
			return true
		}
	}
	return false
}

// Register is kept for single-replica callers. It is equivalent to
// SetPoolSize(slug, 1) + RegisterReplica(slug, 0, targetURL, nil, 0).
func (p *Proxy) Register(slug, targetURL string) error {
	p.SetPoolSize(slug, 1)
	return p.RegisterReplica(slug, 0, targetURL, nil, 0)
}

// ServeHTTP handles /app/:slug/* requests. When the slug has no live replica,
// the loading page is served and the wake trigger is invoked in a goroutine.
// Routing uses a sticky session cookie (shinyhub_rep_<slug>) pinned to a
// specific replica index. On a cache miss or stale cookie, least-connections
// with round-robin tie-breaking selects the replica and a new cookie is set.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	slug := extractSlug(r.URL.Path)
	if slug == "" {
		http.NotFound(w, r)
		return
	}

	// Readiness probe is special-cased before any backend lookup so it works
	// even when the pool is missing (e.g. between Deregister and the next
	// RegisterReplica). The handler never touches the upstream, never sets
	// a sticky cookie, and never records activity — it must not influence
	// hibernation or load-balancing decisions.
	if r.URL.Path == "/app/"+slug+readySuffix {
		p.serveReadyProbe(w, r, slug)
		return
	}

	r = p.consumeGenerationSwitch(w, r, slug)

	// Wrap the writer so we can capture status + bytes for the access log.
	// The recorder delegates Flush/Hijack/ReadFrom so streaming responses,
	// WebSocket upgrades, and the sendfile fast path keep working.
	rec := newStatusRecorder(w)
	start := time.Now()
	var ws *wsSession
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		ws = &wsSession{}
		shinySocketPath := "/app/" + slug + "/websocket"
		if ids, ok := r.URL.Query()["shinyhub_cid"]; ok &&
			(r.URL.Path == shinySocketPath || r.URL.Path == shinySocketPath+"/") {
			if len(ids) == 1 {
				ws.connectionID = wsConnectionID(ids[0])
			}
			// The tag belongs to ShinyHub, not the app. Keep the backend's
			// original WebSocket route and query contract intact.
			u := *r.URL
			u.RawQuery = stripWSConnectionID(u.RawQuery)
			r = r.Clone(r.Context())
			r.URL = &u
		}
		r = r.WithContext(context.WithValue(r.Context(), wsSessionContextKey{}, ws))
	}
	replicaIndex := -1
	deploymentID := int64(0)
	var relayBackend upgrade.RelayBackend
	routedAppID := int64(0)
	sticky := false
	// Mark this slug ready the instant the reverse proxy completes a WS
	// upgrade. On this Go toolchain httputil.ReverseProxy hijacks the
	// connection and writes the 101 status line to the hijacked writer
	// WITHOUT calling WriteHeader(101), so onUpgrade fires from the recorder's
	// Hijack (see recorder.go), synchronously before the hijacked goroutine
	// (which lives for the duration of the WS) ever starts.
	rec.onUpgrade = func() { p.MarkWSReady(slug) }
	// Track the hijacked connection (if this request upgrades to WebSocket) so a
	// graceful shutdown can wait for it to close before exiting, and so the
	// session recheck can find it again. The principal is read inside the
	// closure, at the hijack itself: that is the last moment the request context
	// exists, and the connection then outlives it by hours with no middleware
	// ever seeing it again.
	rec.trackHijack = func(c net.Conn) net.Conn {
		principal := connPrincipal(r, slug, routedAppID)
		principal.SessionExpiresAt = p.browserSessionDeadline(r)
		var onClose func()
		if ws != nil {
			var fn wsEndFn
			if ptr := p.wsEnd.Load(); ptr != nil {
				fn = *ptr
			}
			if p.traceCfg.Enabled {
				// Keep only the immutable handshake identity, not an open span or
				// request context, for a connection that may live for hours.
				handshake := trace.SpanContextFromContext(r.Context())
				if !handshake.IsValid() {
					// Buffer-only tracing still forwards this hop's W3C identity.
					ctx := propagation.TraceContext{}.Extract(context.Background(), propagation.HeaderCarrier(r.Header))
					handshake = trace.SpanContextFromContext(ctx)
				}
				prior := fn
				fn = func(e WSSessionEnd) {
					// SetTracing is startup-only; the tracer itself can be
					// swapped or removed while this connection stays open.
					if handshake.IsValid() {
						e.HandshakeCorrelation = tracing.Correlation{TraceID: handshake.TraceID().String(), SpanID: handshake.SpanID().String(), Sampled: handshake.IsSampled()}
					}
					if tr := p.loadSpanTracer(); tr != nil {
						e.Correlation = recordWSCloseSpan(tr, handshake, e)
					}
					if prior != nil {
						prior(e)
					}
				}
			}
			ws.start(slug, replicaIndex, deploymentID, fn)
			onClose = ws.end
		}
		if recorder := p.usageRecorder.Load(); recorder != nil {
			if u := auth.UserFromContext(r.Context()); u != nil && u.SupportSession != nil {
				// Troubleshooting traffic is administrative activity, not product
				// usage by either the administrator or the represented user.
				return p.conns.trackWithSession(c, principal, onClose, ws, relayBackend)
			}
			// Service credentials are automation, not people. Keep their live
			// connection visible while classifying them separately from anonymous
			// visitors and signed-in people.
			userID := int64(0)
			principalKind := "anonymous"
			if u := auth.UserFromContext(r.Context()); u != nil {
				if u.IsServiceAccount() {
					principalKind = "service_account"
				} else {
					principalKind = "person"
					userID = u.ID
				}
			}
			usageID := recorder.start(UsageSessionStart{
				Slug: slug, DeploymentID: deploymentID, UserID: userID,
				PrincipalKind: principalKind, StartedAt: time.Now().UTC(),
			})
			if usageID != "" {
				prior := onClose
				onClose = func() {
					recorder.end(usageID)
					if prior != nil {
						prior()
					}
				}
			}
		}
		return p.conns.trackWithSession(c, principal, onClose, ws, relayBackend)
	}

	// Trace context derivation: if tracing is enabled, parse the incoming
	// traceparent (or start a new trace), generate a fresh span ID for this
	// proxy hop, and overwrite the header so the upstream Shiny process sees
	// ShinyHub's span as its parent. The captured span info is recorded in the
	// ring buffer after the response completes (in the defer below), and, with
	// an SDK tracer wired, the same span is exported over OTLP.
	var (
		traceEnabled = p.traceCfg.Enabled
		traceCtx     tracing.TraceContext
		traceParent  string
		traceSampled bool
		otelSpan     trace.Span
	)
	if traceEnabled {
		// tracestate is a W3C list header that MAY be split across multiple
		// header field-values; combine them so vendor entries past the first
		// split are not dropped (Header.Get would read only the first).
		incomingState := strings.Join(r.Header.Values("tracestate"), ",")
		if tr := p.loadSpanTracer(); tr != nil {
			// The SDK span is the single source of this hop's identity: the
			// IDs and sampled flag sent to the app are the exported span's
			// own, so an app span always has its parent in the backend. The
			// span rides on the request context so everything downstream of
			// this point (wake triggers, the transport) can parent on it.
			parent := propagation.TraceContext{}.Extract(r.Context(), propagation.MapCarrier{
				"traceparent": r.Header.Get("traceparent"),
				"tracestate":  incomingState,
			})
			if remote := trace.SpanContextFromContext(parent); remote.IsValid() {
				traceParent = remote.SpanID().String()
			}
			ctx, span := tr.Start(parent, r.Method+" /app/{slug}", trace.WithSpanKind(trace.SpanKindServer))
			otelSpan = span
			sc := span.SpanContext()
			traceCtx = tracing.TraceContext{
				TraceID:    [16]byte(sc.TraceID()),
				SpanID:     [8]byte(sc.SpanID()),
				Flags:      byte(sc.TraceFlags()),
				TraceState: sc.TraceState().String(),
			}
			traceSampled = sc.IsSampled()
			r = r.WithContext(ctx)
		} else {
			traceCtx, traceParent, traceSampled = tracing.StartProxySpan(
				r.Header.Get("traceparent"), incomingState, p.traceCfg)
		}
		r.Header.Set("traceparent", traceCtx.TraceparentHeader())
		// Propagate vendor tracestate only when continuing a trace; on a fresh
		// trace TraceState is empty and any stray inbound header is dropped so
		// it can't attach stale vendor context to the new trace.
		if traceCtx.TraceState != "" {
			r.Header.Set("tracestate", traceCtx.TraceState)
		} else {
			r.Header.Del("tracestate")
		}
	}

	httpEnded := false
	finishHTTP := func() {
		if httpEnded {
			return
		}
		httpEnded = true
		endedAt := time.Now()
		// The buffer and the exported span are independent sinks: a nil buffer
		// must not suppress the export, and no tracer must not suppress the
		// buffer.
		var (
			path    string
			spanErr string
		)
		if traceEnabled && (p.traceBuffer != nil || otelSpan != nil) {
			path = r.URL.Path
			prefix := "/app/" + slug
			if trimmed := strings.TrimPrefix(path, prefix); trimmed != path {
				if trimmed == "" {
					trimmed = "/"
				}
				path = trimmed
			}
			// Everyone who may see the app may read its traces, and an exported
			// span leaves the hub, so neither carries a Shiny session id: with
			// it, a session's downloads can be fetched by someone else.
			path = maskSessionIDs(path)
			if rec.proxyErr != nil {
				// A replica transport error can quote a credentialed URL and run
				// long.
				spanErr = spanerr.Text(rec.proxyErr.Error())
			}
		}
		// A sampled-out span is non-recording: attributes and status would be
		// discarded, so only End it.
		if otelSpan != nil && otelSpan.IsRecording() {
			attrs := []attribute.KeyValue{
				attribute.String("http.request.method", r.Method),
				attribute.String("http.route", "/app/{slug}"),
				attribute.String("url.path", path),
				attribute.Int("http.response.status_code", rec.status),
				attribute.String("shinyhub.app.slug", slug),
			}
			if replicaIndex >= 0 {
				attrs = append(attrs, attribute.Int("shinyhub.replica", replicaIndex))
			}
			if deploymentID > 0 {
				attrs = append(attrs, attribute.Int64("shinyhub.deployment.id", deploymentID))
			}
			if rec.rejectReason != "" {
				attrs = append(attrs, attribute.String("shinyhub.proxy.reject_reason", string(rec.rejectReason)))
			}
			otelSpan.SetAttributes(attrs...)
			if spanErr != "" || rec.status >= 500 {
				msg := spanErr
				if msg == "" {
					msg = http.StatusText(rec.status)
				}
				otelSpan.SetStatus(codes.Error, msg)
			}
		}
		if otelSpan != nil {
			otelSpan.End(trace.WithTimestamp(endedAt))
		}
		if traceEnabled && p.traceBuffer != nil {
			p.traceBuffer.Record(tracing.Span{
				TraceID:      traceCtx.TraceIDHex(),
				SpanID:       hex.EncodeToString(traceCtx.SpanID[:]),
				ParentID:     traceParent,
				AppSlug:      slug,
				Replica:      replicaIndex,
				DeploymentID: deploymentID,
				Method:       r.Method,
				Path:         path,
				Status:       rec.status,
				DurationMS:   endedAt.Sub(start).Milliseconds(),
				StartedAt:    start,
				Sampled:      traceSampled,
				Error:        spanErr,
			})
		}
		logPtr := p.accessLog.Load()
		if logPtr == nil {
			return
		}
		var resolver func(*http.Request) string
		if rp := p.clientIP.Load(); rp != nil {
			resolver = *rp
		}
		(*logPtr)(AccessLogEntry{
			Correlation:    traceCtx.Correlation(),
			DeploymentID:   deploymentID,
			Slug:           slug,
			Method:         r.Method,
			Path:           r.URL.Path,
			Status:         rec.status,
			Bytes:          rec.bytes,
			Duration:       endedAt.Sub(start),
			ClientIP:       resolveClientIP(resolver, r),
			Peer:           r.RemoteAddr,
			ReplicaIndex:   replicaIndex,
			Sticky:         sticky,
			Reject:         rec.rejectReason,
			Fallback:       rec.fallbackReason != "",
			FallbackReason: rec.fallbackReason,
		})
	}
	rec.onHandshake = finishHTTP
	defer finishHTTP()

	// App HTML uses relative asset URLs, which require a trailing slash on
	// the document URL. Only canonicalize confirmed app roots; misses and
	// failed existence lookups retain their normal response below.
	if r.URL.Path == "/app/"+slug {
		p.mu.RLock()
		known := p.pools[slug] != nil
		pred := p.slugExists
		p.mu.RUnlock()
		if !known && pred != nil {
			exists, err := pred(slug)
			known = err == nil && exists
		}
		if known && approute.RedirectRoot(rec, r, slug) {
			return
		}
	}

	// Hold the route-table read lock from the pool fetch through the
	// activeConns bump. BeginHibernate takes the write lock and inspects
	// activeConns under it; if we released the read lock before the bump,
	// BeginHibernate could observe activeConns=0 for a replica we have
	// already chosen, hibernate the pool, and stop the very backends we
	// are about to forward to.
	renderWaited := false
routeLookup:
	// A failed producer invalidates consumers before asynchronous cleanup
	// removes their routes. A surviving endpoint is not permission to serve
	// incompatible data, including while its confirmed stop is being retried.
	if fn := p.getAppStatusLookup(); fn != nil {
		if status, _ := fn(slug); status == "failed" {
			p.serveMissPage(rec, r, slug, nil)
			return
		}
	}
	p.mu.RLock()
	pool := p.pools[slug]
	trigger := p.wakeTrigger
	if IsPlatformProbe(r.Context()) {
		// A platform probe only observes: it never asks for capacity.
		trigger = nil
	}
	if pool == nil || !poolHasAny(pool) {
		p.mu.RUnlock()
		// When the slug is confidently unknown, return a real 404 instead of
		// looping the user on the loading page forever. An uncertain lookup
		// (DB blip) falls through to the loading page (the pre-predicate
		// default) rather than 404ing a possibly-valid app — see
		// slugConfidentlyUnknown for the fail-open rationale.
		if p.slugConfidentlyUnknown(slug) {
			p.writeUnknownApp(rec, r, slug)
			return
		}
		// A platform probe only observes: an app that stopped serving since the
		// caller looked stays asleep. The header marks the refusal as the
		// platform's, not the app's.
		if IsPlatformProbe(r.Context()) {
			rec.Header().Set("X-Shinyhub-Reject", string(ReasonAppNotReady))
			http.Error(rec, "App is not running", http.StatusServiceUnavailable)
			return
		}
		// Hold the request during the wake: trigger the wake and wait up to the
		// hold window for a replica to register, so a warm resume (and a fast cold
		// boot) is served INLINE instead of bouncing through the loading page.
		// holdForWake also drives the clustered on-miss sync each tick - in
		// clustered mode the owner may register a replica that this instance's
		// background ticker has not yet pulled in.
		if !p.holdForWake(r.Context(), slug, trigger) {
			// The hold expired (a slow cold boot) or the app is down: serve the
			// miss page - status-aware, so a crashed/stopped app gets a clear page
			// rather than the spinner. The wake is already in flight (holdForWake
			// fired it), so do not re-trigger.
			p.serveMissPage(rec, r, slug, nil)
			return
		}
		// A replica registered within the hold window. Re-acquire the read lock for
		// the routing path and re-check (it could have drained in the gap).
		p.mu.RLock()
		pool = p.pools[slug]
		if pool == nil || !poolHasAny(pool) {
			p.mu.RUnlock()
			p.serveMissPage(rec, r, slug, nil)
			return
		}
		// Pool is populated; fall through to the routing path below while still
		// holding p.mu.RLock (matching the normal routing path).
	}

	// Render-capacity gate. Deliberately the LAST thing between a request and the
	// routing path, because every branch above answers a question this one cannot:
	// an unknown, crashed, stopped or deploying app is not "busy", and neither is
	// a cold boot or a wake. Telling a user their app is at capacity while it is
	// actually starting sends them to shed load that would not have helped.
	//
	// It runs only once the pool is known populated, so by construction it fires
	// only for an app that is up and routable and merely out of render tokens.
	// It binds no replica slot and spawns no worker while briefly queued. The
	// shared park budget bounds sockets and goroutines; expiry keeps the existing
	// 503 wait-page fallback. Page checks never consume a render token.
	if p.renderGateBlocks(r, slug) {
		p.mu.RUnlock()
		if !renderWaited && p.waitForRenderPage(r, slug) {
			renderWaited = true
			// Re-select after waiting: a deploy, stop or wake may have changed the pool.
			goto routeLookup
		}
		if r.Context().Err() == nil {
			p.serveRenderWaitPage(rec, r, slug)
		}
		return
	}

	// Elastic path: demand-driven per-client routing (per_session or grouped mode).
	// The multiplex path below is byte-for-byte unchanged; only elastic pools
	// enter this branch.
	if poolIsElastic(pool) || p.hasRetainedClientLocked(slug, pool, r) {
		// Capture the spawn callback while holding the read lock so the read is
		// race-free against SetSpawnFunc (which takes the write lock).
		spawnFn := p.spawn
		resumeFn := p.resume
		warmSpareConsumedFn := p.warmSpareConsumed

		// A platform probe is not a client: it is bound to no worker and takes
		// no place in the pool. It borrows a worker that is already running.
		if IsPlatformProbe(r.Context()) {
			wkr := runningWorkerForProbe(r.Context(), pool)
			if wkr == nil {
				p.mu.RUnlock()
				refusePlatformProbe(rec)
				return
			}
			wkr.activeConns.Add(1)
			defer wkr.activeConns.Add(-1)
			replicaIndex, deploymentID, routedAppID = wkr.slotID, wkr.deploymentID, wkr.ownerAppID
			upstream := wkr.rp
			p.mu.RUnlock()
			p.connOpened(slug)
			defer p.connClosed(slug)
			// No RecordActivity: a probe is not traffic, so it must not hold
			// off the idle reaper or hibernation.
			p.serveBackend(upstream, rec, r, slug, routedAppID)
			return
		}

		_, delegated := delegatedAnalytics(r, slug)
		cid, isNew := p.clientID(r, slug)
		if isNew {
			p.setClientCookie(rec, r, slug, cid)
		}

		// parked bounds WS-upgrade parking to one wait per request: after a
		// successful wait the loop re-decides once, and if the worker flapped
		// away again the upgrade gets the loading page instead of re-parking.
		parked := false
	routeElastic:
		// Every iteration starts holding p.mu.RLock (from the routing path
		// above on the first pass; re-acquired before the goto on later ones).
		//
		// Resolve the routing pin from the server-side client binding, which is
		// the authoritative source. The binding is recorded by bindClient when a
		// new slot is allocated and remains valid after RegisterElasticWorker
		// stamps the real deploymentID. A cookie-based depID comparison would
		// fail here because the pin cookie is written with deploymentID=0 at
		// allocate time and the worker registers with a non-zero ID later.
		pinnedSlot := -1
		if cs := p.clients[slug][cid]; cs != nil {
			if w := pool.workers[cs.slotID]; w != nil && w.status != workerDraining {
				pinnedSlot = cs.slotID
			}
		}

		if pool.settingsDraining && pinnedSlot < 0 {
			p.mu.RUnlock()
			rec.rejectReason = "settings_drain"
			http.Error(rec, "App is draining for a settings change", http.StatusServiceUnavailable)
			return
		}

		routingMode := pool.mode
		if !poolIsElastic(pool) && pinnedSlot >= 0 {
			routingMode = config.IsolationGrouped
		}
		d := decide(pool.workerStatesForClient(pinnedSlot), routingMode, pool.groupedSize, pool.maxWorkers, pinnedSlot)

		switch d.kind {
		case decisionRoute:
			// Pre-check under the read lock (still held). A booting or draining
			// worker is not routable: serve the loading page so the client retries.
			// The pin cookie is already in the browser from the decisionAllocate
			// response, so the retry lands on the same slot. Rejecting draining here
			// (not only in the bind path's revalidation) lets the steady-state
			// branch below trust the read-lock snapshot: while the read lock is held
			// a worker cannot be removed or change status (both need the write lock).
			wkr := pool.workers[d.slotID]
			if wkr == nil || wkr.status != workerRunning {
				waiting := wkr != nil && (wkr.status == workerBooting || wkr.status == workerResuming)
				p.mu.RUnlock()
				// A WebSocket upgrade cannot follow the loading page's reload
				// loop: a non-101 hard-fails scripted clients that connect
				// straight after their first response. Park the upgrade until
				// the pinned worker registers (bounded by wsBootParkTTL,
				// canceled when the client hangs up), then route it.
				if waiting && !parked && (isWSUpgrade(r) || delegated) && p.waitWorkerReady(r.Context(), slug, d.slotID) {
					parked = true
					p.mu.RLock()
					pool = p.pools[slug]
					if pool != nil && poolIsElastic(pool) {
						goto routeElastic
					}
					p.mu.RUnlock()
				}
				p.serveMissPage(rec, r, slug, nil)
				return
			}
			if !matchesExpectedDeployment(r.Context(), wkr) {
				p.mu.RUnlock()
				http.Error(rec, "Serving deployment changed", http.StatusConflict)
				return
			}
			var depID int64
			// Registration updates an elastic slot in place. Capture its transport
			// and identity together before releasing the routing lock.
			var upstream *httputil.ReverseProxy
			var routedClientSlot *clientSlot
			if cs := p.lookupClientSlot(slug, cid); cs != nil {
				// STEADY STATE: an already-bound client routing to a ready worker.
				// Do the accounting under the SHARED read lock (already held) plus
				// cs.mu, so unrelated slugs and clients route in parallel instead of
				// serialising on the global write lock. The grace-timer callback
				// takes the WRITE lock, so it cannot delete this slot while the read
				// lock is held; cs.open() cancels any pending timer and bumps
				// liveConns, closing the terminate race without the write lock the
				// pre-scaling code acquired here. assignedClients is unchanged (the
				// client is already counted), so no map mutation is needed.
				wkr.activeConns.Add(1)
				p.connOpened(slug)
				replicaIndex = wkr.slotID
				depID, routedAppID, upstream = wkr.deploymentID, wkr.ownerAppID, wkr.rp
				deploymentID = depID
				cs.open()
				routedClientSlot = cs
				p.mu.RUnlock()
			} else {
				// BIND: a client arrived via decisionRoute with no prior p.clients
				// entry (grouped mode: a new client packing onto an under-capacity
				// worker, or the first reconnect of a pinned client before bindClient
				// ran). Binding mutates the clients map and assignedClients, so it
				// needs the write lock. Upgrade and re-validate: pool or worker may
				// have changed in the RUnlock->Lock gap.
				p.mu.RUnlock()
				if hook := p.beforeElasticBind; hook != nil {
					hook()
				}
				p.mu.Lock()
				pool2 := p.pools[slug]
				if pool2 == nil || !poolIsElastic(pool2) {
					p.mu.Unlock()
					p.serveMissPage(rec, r, slug, nil)
					return
				}
				wkr2 := pool2.workers[d.slotID]
				if wkr2 == nil || wkr2.status != workerRunning || wkr2.draining.Load() {
					p.mu.Unlock()
					p.serveMissPage(rec, r, slug, nil)
					return
				}
				if !matchesExpectedDeployment(r.Context(), wkr2) {
					p.mu.Unlock()
					http.Error(rec, "Serving deployment changed", http.StatusConflict)
					return
				}
				// Re-check the binding under the write lock: another request for the
				// same client may have bound it in the gap, and other new clients may
				// have taken the last place on this worker. Either way the decision
				// no longer holds, so decide again on the current state; binding here
				// regardless would put two clients on one per_session worker.
				cs := p.lookupClientSlot(slug, cid)
				if (cs == nil && wkr2.assignedClients >= perWorkerCap(pool2.mode, pool2.groupedSize)) ||
					(cs != nil && cs.slotID != d.slotID) {
					p.mu.Unlock()
					p.mu.RLock()
					pool = p.pools[slug]
					if pool != nil && poolIsElastic(pool) {
						goto routeElastic
					}
					p.mu.RUnlock()
					p.serveMissPage(rec, r, slug, nil)
					return
				}
				wkr = wkr2
				if cs == nil {
					if p.clients[slug] == nil {
						p.clients[slug] = make(map[string]*clientSlot)
					}
					cs = &clientSlot{slotID: d.slotID}
					p.clients[slug][cid] = cs
					wkr.assignedClients++
					wasSpare := (wkr.spare || wkr.handoffReady) && !wkr.everAssigned
					wkr.handoffReady = false
					wkr.everAssigned = true
					wkr.spare = false
					if wasSpare {
						if warmSpareConsumedFn != nil {
							epoch := p.poolEpoch[slug]
							safego.Go("proxy warm spare consumed", func() { warmSpareConsumedFn(slug, d.slotID, epoch) })
						}
						safego.Go("proxy reconcile warm spares", func() { p.ReconcileElasticWarmSpares(slug) })
					}
				}
				wkr.activeConns.Add(1)
				p.connOpened(slug)
				replicaIndex = wkr.slotID
				depID, routedAppID, upstream = wkr.deploymentID, wkr.ownerAppID, wkr.rp
				deploymentID = depID
				cs.open()
				routedClientSlot = cs
				p.mu.Unlock()
			}
			// Refresh the rep sticky cookie with the current slotID and deploymentID,
			// but only when it would change - a steady-state request whose cookie
			// already pins this slot/deployment skips the HMAC + Set-Cookie. The
			// cookie is informational only for elastic pools; the server-side
			// p.clients binding is the routing authority.
			if !p.stickyCookieAlreadyPins(r, slug, d.slotID, depID) {
				http.SetCookie(rec, p.routingCookie(r, slug, p.stickyCookieValue(slug, d.slotID, depID)))
			}
			defer wkr.activeConns.Add(-1)
			defer p.connClosed(slug)
			defer p.clientConnClosed(slug, cid, routedClientSlot)
			if rejectSupportBackendMismatch(rec, r, slug, routedAppID) {
				return
			}
			p.RecordActivity(slug)
			if traceEnabled {
				r = r.WithContext(context.WithValue(r.Context(), recorderCtxKey{}, rec))
			}
			if !p.chargeRenderAdmission(rec, r, slug) {
				return // shed: 503 already written, defers unwind the accounting
			}
			p.serveBackend(upstream, rec, r, slug, routedAppID)
			return

		case decisionBind, decisionAllocate:
			p.mu.RUnlock()
			// Place under the write lock, re-deciding on CURRENT state: the
			// read-lock decide() above ran on a snapshot that a concurrent
			// cold burst makes stale (every burst client sees the same
			// under-capacity pool). placeClient packs clients onto booting
			// workers up to grouped_size before reserving new slots, so a
			// burst sheds only beyond max_workers x grouped_size.
			pl := p.placeClient(slug, cid)
			switch pl.kind {
			case placedBind:
				// Pin the client to its slot. deploymentID is 0 while the
				// worker is booting; retries during boot honor the pin and the
				// loading page reloads into a route once the worker registers.
				http.SetCookie(rec, p.routingCookie(r, slug, p.stickyCookieValue(slug, pl.slotID, pl.deploymentID)))
				if pl.releaseStart != nil {
					if spawnFn == nil {
						pl.releaseStart()
					} else {
						safego.Go("proxy elastic spawn", func() {
							defer pl.releaseStart()
							spawnFn(slug, pl.slotID)
						})
					}
				}
				if pl.resume && resumeFn != nil {
					safego.Go("proxy elastic resume", func() { resumeFn(slug, pl.slotID) })
				}
				safego.Go("proxy reconcile warm spares", func() { p.ReconcileElasticWarmSpares(slug) })
				// A delegated call cannot reload an HTML splash. Wait once for
				// the assigned worker, then recheck its routing identity.
				if delegated && !parked && p.waitWorkerReady(r.Context(), slug, pl.slotID) {
					parked = true
					p.mu.RLock()
					pool = p.pools[slug]
					if pool != nil && poolIsElastic(pool) {
						goto routeElastic
					}
					p.mu.RUnlock()
				}
				p.serveMissPage(rec, r, slug, nil)
			case placedMemoryPressure:
				p.recordReject(rec, slug, ReasonMemoryPressure, true)
				rec.Header().Set("Retry-After", "5")
				http.Error(rec, MsgPoolSaturated, http.StatusServiceUnavailable)
			case placedSaturated:
				p.recordReject(rec, slug, ReasonPoolSaturated, true)
				rec.Header().Set("Retry-After", "5")
				http.Error(rec, MsgPoolSaturated, http.StatusServiceUnavailable)
			default: // placedGone: pool vanished or turned non-elastic in the gap
				p.serveMissPage(rec, r, slug, nil)
			}
			return

		case decisionReject:
			p.mu.RUnlock()
			p.recordReject(rec, slug, ReasonPoolSaturated, true)
			rec.Header().Set("Retry-After", "5")
			http.Error(rec, MsgPoolSaturated, http.StatusServiceUnavailable)
			return
		}
	}

selectReplica:
	picked, isStickyHit, saturated := p.pickReplicaLocked(pool, slug, r)
	if picked == nil {
		// poolHasAny passed (at least one slot is registered) but every live
		// backend is marked draining: a cookie-less request has no fresh
		// capacity to land on. Without this branch ServeHTTP would deref a
		// nil picked.index and panic the proxy goroutine, taking the whole
		// server with it during an otherwise routine scale-down window.
		// Treat as ReasonPoolDegraded (the pool exists but cannot accept
		// new sessions right now) and shed with Retry-After so a polite
		// client retries once the drain completes and a fresh slot lands.
		p.mu.RUnlock()
		if IsPlatformProbe(r.Context()) {
			refusePlatformProbe(rec)
			return
		}
		if p.deferStartingCapacity(rec, r, slug) {
			return
		}
		p.recordReject(rec, slug, ReasonPoolDegraded, true)
		// Fire the wake trigger so a warm-shrunk pool is expanded immediately
		// rather than waiting for the next watcher tick. Duplicate triggers are
		// safe: warm expansion is idempotent and deploy-lock-guarded.
		if trigger != nil {
			wakeCtx := wakeContext(r.Context())
			safego.Go("proxy wake trigger", func() { trigger(wakeCtx, slug) })
		}
		rec.Header().Set("Retry-After", "5")
		http.Error(rec, MsgPoolSaturated, http.StatusServiceUnavailable)
		return
	}
	if saturated {
		// All live replicas are at the per-replica cap and this is a new
		// session (no valid sticky cookie). Distinguish genuine capacity
		// saturation (all configured replicas live) from a degraded pool
		// (fewer replicas registered than configured) while still under the
		// read lock, then shed. Retry-After: 5 gives a finishing session a
		// realistic chance to free a slot.
		live := 0
		for _, rep := range pool.replicas {
			if rep != nil {
				live++
			}
		}
		reason := ReasonPoolSaturated
		if live < pool.size {
			reason = ReasonPoolDegraded
		}
		p.mu.RUnlock()
		// A probe that finds no room is not demand: it leaves no rejection
		// for the autoscaler to act on.
		if IsPlatformProbe(r.Context()) {
			refusePlatformProbe(rec)
			return
		}
		if reason == ReasonPoolDegraded && p.deferStartingCapacity(rec, r, slug) {
			return
		}
		p.recordReject(rec, slug, reason, true)
		// When degraded (fewer live replicas than configured), fire the wake
		// trigger to expand a warm-shrunk pool immediately. A full healthy pool
		// at cap (saturated) needs autoscaling, not warm expansion, so only the
		// degraded branch fires. Duplicate triggers are safe: expansion is
		// idempotent and deploy-lock-guarded.
		if reason == ReasonPoolDegraded && trigger != nil {
			wakeCtx := wakeContext(r.Context())
			safego.Go("proxy wake trigger", func() { trigger(wakeCtx, slug) })
		}
		rec.Header().Set("Retry-After", "5")
		http.Error(rec, MsgPoolSaturated, http.StatusServiceUnavailable)
		return
	}
	if !matchesExpectedDeployment(r.Context(), picked) {
		p.mu.RUnlock()
		http.Error(rec, "Serving deployment changed", http.StatusConflict)
		return
	}
	replicaIndex = picked.index
	deploymentID = picked.deploymentID
	relayBackend = upgrade.RelayBackend{Slug: slug, DeploymentID: deploymentID, Index: replicaIndex, TargetURL: picked.targetURL}
	routedAppID = picked.ownerAppID
	sticky = isStickyHit
	if support := auth.UserFromContext(r.Context()); support != nil && support.SupportSession != nil &&
		(routedAppID == 0 || routedAppID != support.SupportSession.AppID) {
		p.mu.RUnlock()
		rejectSupportBackendMismatch(rec, r, slug, routedAppID)
		return
	}
	if hook := p.beforeReplicaReserve; hook != nil {
		hook()
	}
	// Requests pick concurrently under the read lock, so the free place seen
	// above may be gone by now. Claim it atomically and pick again when another
	// request got there first; a pinned session is always admitted.
	newConns, claimed := p.claimReplica(pool, slug, picked, isStickyHit)
	if !claimed {
		// This replica will not serve the request, so it must not be recorded
		// as having done so if the next pick finds none.
		replicaIndex, deploymentID, routedAppID = -1, 0, 0
		relayBackend = upgrade.RelayBackend{}
		goto selectReplica
	}
	probe := IsPlatformProbe(r.Context())
	if !isStickyHit && !probe {
		http.SetCookie(rec, p.routingCookie(r, slug, p.stickyCookieValue(slug, picked.index, picked.deploymentID)))
	}
	p.connOpened(slug)
	p.mu.RUnlock()
	defer picked.activeConns.Add(-1)
	defer p.connClosed(slug)

	// Publish demand before signaling the reporter. A platform probe
	// can occupy a slot but must never trigger warm expansion.
	if !probe {
		p.RecordActivity(slug)
	}

	// When this slug's local active count rises from 0 to 1, signal the session
	// reporter for an immediate DB flush so other instances see the new session
	// without waiting for the next periodic tick. The send is non-blocking: a
	// full channel means a flush is already queued for this slug (or another)
	// and the current signal is safely dropped.
	// immediateFlush is read without holding p.mu: EnableImmediateFlush is
	// called once at startup before ListenAndServe begins, so the write
	// happens-before any ServeHTTP invocation and the field is never mutated
	// again. The unsynchronised read is therefore race-free after startup.
	if newConns == 1 {
		if ch := p.immediateFlush; ch != nil {
			select {
			case ch <- slug:
			default:
			}
		}
	}

	// Thread the recorder through the request context only while tracing is on
	// so the transport's body wrapper can attribute a mid-stream read error to
	// this span. When tracing is off the value is absent and the body is never
	// wrapped, keeping the hot path allocation-free.
	if traceEnabled {
		r = r.WithContext(context.WithValue(r.Context(), recorderCtxKey{}, rec))
	}
	if !p.chargeRenderAdmission(rec, r, slug) {
		return // shed: 503 already written, defer unwinds the accounting
	}
	p.serveBackend(picked.rp, rec, r, slug, routedAppID)
}

func rejectSupportBackendMismatch(w http.ResponseWriter, r *http.Request, slug string, routedAppID int64) bool {
	user := auth.UserFromContext(r.Context())
	if user == nil || user.SupportSession == nil || (routedAppID != 0 && routedAppID == user.SupportSession.AppID) {
		return false
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", supportui.PageCSP)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusConflict)
	_, _ = w.Write([]byte(supportui.ScopeBlockedPage(slug, user.SupportSession.ActorUsername, user.Username, user.SupportSession.ExpiresAt)))
	return true
}

// serveReadyProbe answers GET /app/<slug>/.shinyhub/ready with one of three
// states, so external monitoring can tell them apart:
//
//   - 200 {"ready":true}  - at least one replica has completed a WebSocket
//     handshake; the app is actually serving.
//   - 503 {"ready":false} - a known app that hasn't handshaken yet (cold
//     start / restart). Carries Retry-After: 1 so pollers back off politely.
//   - 404 {"error":"unknown app","slug":...} - no such app on this server.
//     Collapsing this into 503 would let a monitor that treats 503 as a
//     healthy cold-start band pass against an empty registry, masking a
//     deploy regression.
//
// For a known app the endpoint accepts GET and HEAD; other methods are rejected
// with 405 so a misconfigured client (e.g. an unintended POST) fails loudly
// rather than appearing to succeed. An unknown slug is 404 before the method
// gate: a method complaint about a resource that doesn't exist on this server
// is noise.
func (p *Proxy) serveReadyProbe(w http.ResponseWriter, r *http.Request, slug string) {
	var ready bool
	if fn := p.appReadyFunc.Load(); fn != nil {
		ready = (*fn)(slug)
	} else {
		ready = p.IsWSReady(slug)
	}
	if ready {
		if fn := p.getAppStatusLookup(); fn != nil {
			if status, _ := fn(slug); status == "failed" {
				ready = false
			}
		}
	}
	// The unknown-vs-cold-start distinction only matters when we're about to
	// answer "not ready": a ready slug is known by definition (a replica has
	// handshaked), so the steady-state 200 path skips the existence lookup the
	// monitors would otherwise hammer on every poll. Checking existence before
	// the method gate keeps "unknown slug = 404" true for every method.
	if !ready && p.slugConfidentlyUnknown(slug) {
		p.writeUnknownApp(w, r, slug)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !ready {
		// The probe holds no route-table lock, so read pool presence under a
		// brief RLock to set the cardinality guard: a registered app records
		// under its slug, an unregistered/fail-open slug collapses to the
		// sentinel.
		p.mu.RLock()
		registered := p.pools[slug] != nil
		p.mu.RUnlock()
		p.recordReject(w, slug, ReasonAppNotReady, registered)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"ready":false}`)) //nolint:errcheck
		}
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		w.Write([]byte(`{"ready":true}`)) //nolint:errcheck
	}
}

// slugConfidentlyUnknown reports whether the existence predicate is wired AND
// confidently reports that slug is not registered on this server. It returns
// false when no predicate is set or the lookup itself failed (DB unavailable,
// ctx cancelled), so every caller fails open: an uncertain answer must never be
// treated as "unknown", or a momentary DB blip would 404 a perfectly valid app
// while the database recovers. The predicate is invoked without holding p.mu
// because it may touch the database.
func (p *Proxy) slugConfidentlyUnknown(slug string) bool {
	p.mu.RLock()
	pred := p.slugExists
	p.mu.RUnlock()
	if pred == nil {
		return false
	}
	exists, err := pred(slug)
	return err == nil && !exists
}

// unknownAppBody is the 404 payload returned for any /app/<slug>/ request whose
// slug is not registered on this server. Field order is fixed by struct
// declaration order so the wire form (`{"error":...,"slug":...}`) is stable for
// clients that string-match it.
type unknownAppBody struct {
	Error string `json:"error"`
	Slug  string `json:"slug"`
}

// writeUnknownApp answers a /app/<slug>/ request for a slug this server does not
// know about with 404 and a machine-readable body identifying the slug. This is
// what lets external monitoring distinguish "no such app here" (a deploy
// regression) from "known app, not ready yet" (503). HEAD callers get the
// status line only.
func (p *Proxy) writeUnknownApp(w http.ResponseWriter, r *http.Request, slug string) {
	p.recordReject(w, slug, ReasonUnknownSlug, false)
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && isPageLoad(r) {
		home := "/"
		if configured := p.dashboardURL.Load(); configured != nil {
			home = *configured
		}
		page := renderUnknownAppPage(home)
		page = p.decorateAppPage(page, slug, r, true)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(page))
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	if r.Method == http.MethodHead {
		return
	}
	body, _ := json.Marshal(unknownAppBody{Error: "unknown app", Slug: slug})
	w.Write(body) //nolint:errcheck
}

// resolveClientIP returns the trusted-proxy-aware client IP when a resolver is
// registered, falling back to the host portion of r.RemoteAddr otherwise.
func resolveClientIP(resolver func(*http.Request) string, r *http.Request) string {
	if resolver != nil {
		if ip := resolver(r); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// isInternalCookie reports whether a cookie belongs to ShinyHub itself (the
// session JWT, CSRF token, OAuth-state nonce, the per-app sticky-routing cookie,
// the per-app elastic client-id cookie, version-switch intent, or the nonce of an
// app launch) and so must never be forwarded to an app backend, nor accepted from
// one via Set-Cookie.
func isInternalCookie(name string) bool {
	switch name {
	case auth.ForwardAuthSignedOutCookie, auth.SecureForwardAuthSignedOutCookie, auth.ForwardAuthSessionCookie, auth.SecureForwardAuthSessionCookie, auth.LogoutHandoffCookie, auth.SecureLogoutHandoffCookie, auth.SessionCookieName, auth.SupportSessionCookieName, auth.SupportSessionGuardCookieName, auth.CSRFCookieName, auth.OAuthStateCookieName:
		return true
	}
	return strings.HasPrefix(name, cookiePrefix) || strings.HasPrefix(name, clientCookiePrefix) || strings.HasPrefix(name, versionSwitchCookiePrefix) || auth.IsLaunchBindingCookie(name)
}

// filterReservedSetCookies drops any Set-Cookie header on a backend response
// whose cookie name is in one of ShinyHub's reserved namespaces (see
// isInternalCookie). Assigned as the reverse proxy's ModifyResponse so a
// deployer-controlled app backend cannot set the platform's session, sticky, or
// elastic client-id cookies in a visitor's browser - which would otherwise let
// one app pin another visitor to a worker it controls. Legitimate app cookies
// pass through unchanged. Returns nil error unconditionally (the signature
// satisfies httputil.ReverseProxy.ModifyResponse).
func filterReservedSetCookies(resp *http.Response) error {
	raws := resp.Header["Set-Cookie"]
	if len(raws) == 0 {
		return nil
	}
	kept := raws[:0:0]
	for _, raw := range raws {
		if isInternalCookie(setCookieName(raw)) {
			continue
		}
		kept = append(kept, raw)
	}
	if len(kept) == 0 {
		resp.Header.Del("Set-Cookie")
		return nil
	}
	resp.Header["Set-Cookie"] = kept
	return nil
}

// setCookieName returns the name under which the cookie of a Set-Cookie line
// comes back to the server. A browser stores a line without a name ("x" or
// "=x=1") as a nameless cookie and sends only its value, which then reads as a
// name and value of its own.
func setCookieName(line string) string {
	pair, _, _ := strings.Cut(line, ";")
	pair = strings.TrimSpace(pair)
	if name, _, ok := strings.Cut(pair, "="); ok && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	value := strings.TrimSpace(strings.TrimPrefix(pair, "="))
	name, _, _ := strings.Cut(value, "=")
	return strings.TrimSpace(name)
}

// stripInternalCookies rewrites the request's Cookie header to drop ShinyHub's
// own cookies before the request is forwarded to the (deployer-controlled) app
// backend, so a malicious app cannot harvest a visitor's session JWT. Unrelated
// app cookies are preserved; the header is removed entirely if nothing remains.
func stripInternalCookies(req *http.Request) {
	if req.Header.Get("Cookie") == "" {
		return
	}
	cookies := req.Cookies()
	kept := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if isInternalCookie(c.Name) {
			continue
		}
		kept = append(kept, c)
	}
	if len(kept) == len(cookies) {
		return // nothing internal to strip
	}
	req.Header.Del("Cookie")
	if len(kept) == 0 {
		return
	}
	var b strings.Builder
	for i, c := range kept {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(c.Name)
		b.WriteByte('=')
		b.WriteString(c.Value)
	}
	req.Header.Set("Cookie", b.String())
}

// applyForwardingHeaders sets the X-Forwarded-* / Forwarded headers the app
// backend uses to reconstruct the external request. When the immediate peer is
// not a trusted proxy, any client-supplied values are dropped first so they
// cannot be spoofed; the headers are then populated from the proxy's own view.
// When the peer is a trusted edge proxy, its values are preserved (set only if
// absent), keeping authority with the terminating proxy.
//
// The underscore spellings (X_Forwarded_For) are dropped even from a trusted
// peer. No edge proxy sends them, some pass a client's through, and a CGI-style
// app server cannot tell them from the real headers.
func applyForwardingHeaders(req *http.Request, scheme, clientIP string, peerTrusted bool) {
	for k := range req.Header {
		if name := hyphenated(k); name != k {
			switch http.CanonicalHeaderKey(name) {
			case "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip":
				delete(req.Header, k)
			}
		}
	}
	if !peerTrusted {
		req.Header.Del("X-Forwarded-For")
		req.Header.Del("X-Forwarded-Host")
		req.Header.Del("X-Forwarded-Proto")
		req.Header.Del("X-Real-IP")
		req.Header.Del("Forwarded")
	}
	if req.Header.Get("X-Forwarded-Host") == "" && req.Host != "" {
		req.Header.Set("X-Forwarded-Host", req.Host)
	}
	if req.Header.Get("X-Forwarded-Proto") == "" {
		req.Header.Set("X-Forwarded-Proto", scheme)
	}
	if req.Header.Get("X-Real-IP") == "" && clientIP != "" {
		req.Header.Set("X-Real-IP", clientIP)
	}
	if req.Header.Get("Forwarded") == "" {
		if fwd := buildForwarded(req, scheme); fwd != "" {
			req.Header.Set("Forwarded", fwd)
		}
	}
}

// hyphenated returns header name k as a CGI-style server reads it: "-" and "_"
// become the same character in the app's environment.
func hyphenated(k string) string {
	return strings.ReplaceAll(k, "_", "-")
}

// dropHopByHopHeaders removes the headers the client's Connection field names,
// and the field itself. ReverseProxy does the same after the Director returns,
// by which time the request also carries the platform's own headers, so a client
// could name those and have them removed. An Upgrade request keeps the
// "Connection: Upgrade" that ReverseProxy recognizes the handshake by.
func dropHopByHopHeaders(h http.Header) {
	upgrade := false
	for _, field := range h.Values("Connection") {
		for name := range strings.SplitSeq(field, ",") {
			name = strings.TrimSpace(name)
			if strings.EqualFold(name, "Upgrade") {
				upgrade = true
			} else if name != "" {
				h.Del(name)
			}
		}
	}
	h.Del("Connection")
	if upgrade && h.Get("Upgrade") != "" {
		h.Set("Connection", "Upgrade")
	}
}

// buildForwarded constructs an RFC 7239 Forwarded header value from the
// inbound request. Returns "" when there is no useful information to convey
// (no peer and no host). The client source port is included in the for=
// element so backends that parse Forwarded (Django, some Go middleware) can
// log a non-zero port — something X-Forwarded-For cannot express.
func buildForwarded(req *http.Request, scheme string) string {
	parts := make([]string, 0, 3)
	if forTok := forwardedForToken(req.RemoteAddr); forTok != "" {
		parts = append(parts, "for="+forTok)
	}
	parts = append(parts, "proto="+scheme)
	if req.Host != "" {
		parts = append(parts, `host="`+req.Host+`"`)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ";")
}

// forwardedForToken renders an RFC 7239 for= parameter value from a raw
// "host:port" RemoteAddr. IPv6 literals are bracketed per RFC 7239 §6.
// Returns "" when the address cannot be parsed.
func forwardedForToken(remoteAddr string) string {
	host, port, err := net.SplitHostPort(remoteAddr)
	if err != nil || host == "" {
		return ""
	}
	if strings.Contains(host, ":") {
		return `"[` + host + `]:` + port + `"`
	}
	return `"` + host + `:` + port + `"`
}

// pickReplicaLocked selects a backend for the incoming request. The caller
// must hold p.mu (read or write); this function does not lock so that
// ServeHTTP can hold the read lock continuously from the pool fetch
// through the activeConns bump (see ServeHTTP for why that matters).
//
// First, it checks for a valid sticky cookie. If the pinned replica index
// is live, that replica is returned and the cookie is left untouched
// (isStickyHit=true). Sticky hits always forward, even when the replica
// is at or above the session cap — denying an established session would
// kill a live WS and surface as a user-visible disconnect.
//
// Otherwise, least-connections is used: the replica with the fewest active
// connections wins. On a tie, a pool-scoped round-robin counter determines
// which tied candidate is preferred — this avoids always pinning
// cookie-less traffic to the lowest-index replica. If the least-loaded
// replica is at or above the cap (and the cap is non-zero), the saturated
// flag is set so ServeHTTP can shed the request with 503.
func (p *Proxy) pickReplicaLocked(pool *backendPool, slug string, r *http.Request) (best *replicaBackend, isSticky, saturated bool) {
	if c, err := r.Cookie(cookiePrefix + slug); err == nil {
		if idx, depID, ok := p.stickyIndex(slug, c.Value); ok {
			if idx >= 0 && idx < len(pool.replicas) && pool.replicas[idx] != nil {
				rep := pool.replicas[idx]
				// Honor the sticky pin only when the cookie's deployment ID matches
				// the in-memory replica's deployment ID. A mismatch means the app
				// was redeployed since the cookie was issued; fall through to
				// least-connections so the client gets re-pinned to the current
				// deployment without disruption (no 4xx, no panic).
				if rep.deploymentID == depID {
					return rep, true, false
				}
			}
			// A cookie naming a draining generation is deliberately not reused.
			// Already-upgraded tunnels retain their selected backend pointer, while
			// every new HTTP or WebSocket request moves to the active generation
			// and receives refreshed affinity below.
		}
	}

	var bestConns int64 = -1
	for _, rep := range pool.replicas {
		if rep == nil || rep.draining.Load() {
			continue
		}
		c := rep.activeConns.Load() + p.relaySessions(slug, rep.deploymentID, rep.index, rep.targetURL)
		if best == nil || c < bestConns {
			best = rep
			bestConns = c
			continue
		}
		if c == bestConns {
			// Alternate on tie to distribute across equal-load replicas.
			if pool.rrCounter.Add(1)&1 == 1 {
				best = rep
			}
		}
	}
	if best != nil && pool.maxSessions > 0 && bestConns >= int64(pool.maxSessions) {
		saturated = true
	}
	return best, false, saturated
}

// claimReplica counts one more connection on rep and returns the new count. For
// a new session on a capped pool it claims only a place that is still free, and
// reports false when the replica filled up, or its count moved, since it was
// picked. The caller must hold p.mu (read or write).
func (p *Proxy) claimReplica(pool *backendPool, slug string, rep *replicaBackend, sticky bool) (int64, bool) {
	if sticky || pool.maxSessions <= 0 {
		return rep.activeConns.Add(1), true
	}
	local := rep.activeConns.Load()
	relayed := p.relaySessions(slug, rep.deploymentID, rep.index, rep.targetURL)
	if local+relayed >= int64(pool.maxSessions) || !rep.activeConns.CompareAndSwap(local, local+1) {
		return 0, false
	}
	return local + 1, true
}

// poolHasAny reports whether the pool can route (or schedule) an incoming
// request after publication. For multiplex pools (mode == "" or "multiplex") this means a
// non-nil replica slot. For elastic pools (grouped or per_session) this is
// always true: even an empty workers map is acceptable because the elastic
// branch handles decisionAllocate (first request spawns a new worker) and
// decisionReject (at capacity). Making elastic pools always "routable" lets
// ServeHTTP fall through to the elastic branch on every request, including the
// very first one, without bouncing through the loading page.
func poolHasAny(pool *backendPool) bool {
	if pool.publicationPending {
		return false
	}
	if poolIsElastic(pool) {
		return true // elastic pools route via decide(), never need pre-populated workers
	}
	for _, r := range pool.replicas {
		if r != nil {
			return true
		}
	}
	return false
}

// extractSlug parses the slug from /app/:slug/... paths.
// Returns "" for /app or /app/ (no slug present).
func extractSlug(path string) string {
	trimmed := strings.TrimPrefix(path, "/app/")
	if trimmed == path || trimmed == "" {
		return ""
	}
	return strings.SplitN(trimmed, "/", 2)[0]
}

// SetAnnouncements enables optional notices when the host provides a public feed.
func (p *Proxy) SetAnnouncements(enabled bool) { p.announcementsEnabled.Store(enabled) }
