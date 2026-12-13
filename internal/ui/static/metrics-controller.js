// Metrics polling controller. Holds at most one interval timer; callers change
// the set of slugs to poll by calling setTargets(). The router calls this on
// every mount so we stop hammering /metrics for apps the user can't see.
//
// Usage:
//   const metrics = createMetricsController({
//     intervalMs: 10000,
//     onMetrics: (slug, m, capturedAt) => { /* update UI */ },
//     onError: (slug, err) => { /* optional */ },
//     onBatch: (slugs) => { /* optional: once per completed poll */ },
//   });
//   metrics.setTargets(['demo', 'replica-smoke']); // grid view
//   metrics.setTargets(['replica-smoke']);         // detail view
//   metrics.setTargets([]);                        // login view / logged out
import { requestJSON } from './views/json-request.js';
import { startVisiblePoll } from './views/visible-poll.js';

export const METRICS_MAX_AGE_MS = 60000;

// Each app is stamped before sampling. The batch timestamp comes after all
// samples, so a recently completed batch can still contain older readings.
export function oldestMetricsCapture(batch, apps) {
  let oldest = null;
  const latest = Date.now() + METRICS_MAX_AGE_MS;
  for (const { generated_at: stamp } of [batch, ...apps]) {
    if (stamp == null) continue;
    const time = typeof stamp === 'string' ? Date.parse(stamp) : NaN;
    if (!Number.isFinite(time) || time > latest) throw new Error('invalid metrics capture time');
    if (oldest == null || time < oldest) oldest = time;
  }
  return oldest;
}

// Report an expired session as soon as the headers arrive. Metrics never
// need the error body, which can stall independently of the status.
async function fetchMetrics(path, options) {
  const response = await fetch(path, options);
  if (!response.ok) throw new Error(`status ${response.status}`);
  return response;
}

export function createMetricsController({ intervalMs = 10000, onMetrics, onError, onBatch }) {
  // Guarded rather than a bare reference: this controller is also exercised in
  // plain-Node unit tests with no DOM at all, where startVisiblePoll's fail-open
  // path (doc === null never pauses) keeps those tests' behavior unchanged.
  const doc = typeof document !== 'undefined' ? document : null;
  let targets = [];
  let stopPoll = null;
  let activeRequest = null;
  const captures = new Map();

  function cancelRequest() {
    activeRequest?.abort();
    activeRequest = null;
  }

  async function tick() {
    const snapshot = targets.slice();
    if (snapshot.length === 0) return;
    // A retry, visibility refresh, or target change supersedes the old poll.
    cancelRequest();
    const request = new AbortController();
    activeRequest = request;
    const isCurrent = () => activeRequest === request;
    // One batch request for every card on screen (GET /api/apps/metrics?slugs=...)
    // instead of one round-trip per app, so the dashboard fills in together rather
    // than one card at a time.
    try {
      const qs = encodeURIComponent(snapshot.join(','));
      // A single-app detail poll also requests the controller's active-session
      // signal for its autoscale proximity view. Grid polls stay batched and
      // avoid a per-card fleet-load query.
      const scaleLoad = snapshot.length === 1 ? '&autoscale_load=1' : '';
      const resp = await requestJSON(fetchMetrics, `/api/apps/metrics?slugs=${qs}${scaleLoad}`, {
        credentials: 'include', signal: request.signal,
      });
      const body = await resp.json();
      if (!isCurrent()) return;
      const metrics = (body && body.metrics) || {};
      for (const slug of snapshot) {
        if (!isCurrent()) return;
        const app = Object.hasOwn(metrics, slug) && metrics[slug];
        if (!app || typeof app !== 'object' || Array.isArray(app)) {
          onError?.(slug, new Error('Metrics missing from response'));
          continue;
        }
        let captured;
        try {
          captured = oldestMetricsCapture(body, [app]);
          if (captured != null && Date.now() - captured > METRICS_MAX_AGE_MS ||
              captures.has(slug) && (captured == null || captured < captures.get(slug))) {
            throw new Error('Stale metrics response');
          }
        } catch (error) {
          onError?.(slug, error);
          continue;
        }
        if (captured != null) captures.set(slug, captured);
        onMetrics(slug, app, captured);
      }
      // Fleet-wide surfaces (attention rail, result counts) depend on the whole
      // response, so callers refresh them here once rather than once per slug.
      if (isCurrent() && onBatch) onBatch(snapshot);
    } catch (e) {
      if (onError) for (const slug of snapshot) {
        if (!isCurrent()) return;
        onError(slug, e);
      }
    } finally {
      if (activeRequest === request) activeRequest = null;
    }
  }

  function setTargets(next) {
    const requested = Array.isArray(next) ? [...new Set(next)] : [];
    if (requested.length === targets.length && requested.every(slug => targets.includes(slug))) return;
    captures.clear();
    targets = requested;
    if (requested.length === 0) {
      stop();
      return;
    }
    if (!stopPoll) {
      stopPoll = startVisiblePoll(doc, intervalMs, ({ resumed } = {}) => {
        // The JSON request deadline bounds a stalled poll. Replacing it at
        // every interval would discard every reply on a slow connection.
        if (resumed || !activeRequest) void tick();
      });
    }
    // Initial loads and a changed app both fetch immediately. An unchanged
    // set above preserves the current poll and its measurements on tab changes.
    tick();
  }

  function stop() {
    if (stopPoll) { stopPoll(); stopPoll = null; }
    targets = [];
    captures.clear();
    cancelRequest();
  }

  return { setTargets, stop, refresh: tick };
}
