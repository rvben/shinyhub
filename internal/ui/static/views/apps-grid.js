// Apps grid view. Exports mountAppsGrid which renders the apps list into the
// existing DOM (no new DOM creation — uses #apps-view as mounted today).
//
// ctx: { state, metrics, api, navigate, onUnauthorized, canManageApp,
//        renderGridVerbatim, applyGridFilters } — passed from app.js so the
//        view has no direct module-level state.
//
// IMPORTANT: mount is async and only resolves after the initial /api/apps
// load has populated state.apps. Callers that depend on state.apps being
// ready (e.g. handleDeployHash) await router.start() / router.navigate()
// to get that guarantee. See contract_test.go and Codex review #1
// (deploy-hash race) for the regression this prevents.
import { groupAppsForGrid } from './app-grid-groups.js';

export async function mountAppsGrid(ctx) {
  const appsView = document.getElementById('apps-view');
  const appGrid = document.getElementById('app-grid');
  const emptyState = document.getElementById('empty-state');

  appsView.hidden = false;

  // showError is optional so existing callers/tests without it still work; when
  // present it surfaces load failures instead of leaving a silent empty grid.
  const showError = typeof ctx.showError === 'function' ? ctx.showError : () => {};
  const loadFailed = 'Could not load apps. Check your connection and use Refresh to retry.';

  // A sign-in can mount this same grid while the old mount is pending.
  // Leave no stale view for the router to unmount over its replacement.
  const session = ctx.state.sessionIdentity;
  const current = () => session === ctx.state.sessionIdentity;
  let resp;
  try {
    resp = await ctx.api('/api/apps');
  } catch {
    if (!current()) return;
    showError(loadFailed);
    return viewObject();
  }
  if (!current()) return;
  if (resp.status === 401) { ctx.onUnauthorized(); return viewObject(); }
  if (!resp.ok) { showError(loadFailed); return viewObject(); }
  let gridBody;
  try {
    gridBody = await resp.json();
    if (!Array.isArray(gridBody) && !Array.isArray(gridBody?.items)) throw new Error('Invalid app list');
  } catch {
    if (!current()) return;
    showError(loadFailed);
    return viewObject();
  }
  if (!current()) return;
  // Standard {items,...} list envelope; tolerate a bare array for resilience.
  const apps = Array.isArray(gridBody) ? gridBody : gridBody.items;
  showError('');
  ctx.state.apps = apps;
  // Use applyGridFilters when available so persisted search/sort apply on
  // first mount; otherwise fall back to the verbatim renderer.
  if (typeof ctx.applyGridFilters === 'function') {
    ctx.applyGridFilters();
  } else {
    // Same grouping as the primary path; only the persisted search/sort are
    // missing here, and Default order is what an unfiltered mount shows anyway.
    ctx.renderGridVerbatim(groupAppsForGrid(apps, { sortKey: 'default' }), appGrid, emptyState);
  }
  // Grid polls every app so status/metrics line stays live.
  ctx.metrics.setTargets(apps.map(a => a.slug));
  // Keep the sidebar quick-switch list in sync with the freshly loaded index.
  if (typeof ctx.syncSidebar === 'function') ctx.syncSidebar();

  return viewObject();

  function viewObject() {
    return {
      // Matches the page's own <h1>, so a tab, a bookmark and a history entry
      // name the page rather than repeating the product name.
      title: 'Apps',
      unmount() {
        appsView.hidden = true;
        ctx.metrics.setTargets([]);
      },
    };
  }
}
