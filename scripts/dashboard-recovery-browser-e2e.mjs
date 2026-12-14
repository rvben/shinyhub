#!/usr/bin/env node

// Exercise session renewal, gateway reconnect and in-place local sign-in
// with production dashboard assets and a local API fixture.
import assert from 'node:assert/strict';
import { once } from 'node:events';
import { readFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';

const driverRequire = createRequire(new URL('../loadtest/render/driver/package.json', import.meta.url));
const { chromium } = driverRequire('playwright');
const assets = new URL('../internal/ui/static/', import.meta.url);
const html = (await readFile(new URL('index.html', assets), 'utf8'))
  .replace(/<script id="shinyhub-announcements-loader"[^>]*><\/script>/, '');
let signedIn = true;
let user = { id: 1, username: 'fixture', role: 'viewer', can_manage_self: false };
let providers = {};
let documents = 0;
let pendingRequest;
const server = createServer(async (request, response) => {
  const path = new URL(request.url, 'http://localhost').pathname;
  if (path.startsWith('/static/')) {
    const file = new URL(path.slice('/static/'.length), assets);
    if (!file.href.startsWith(assets.href)) { response.writeHead(404).end(); return; }
    try {
      const content = await readFile(file);
      const ext = path.split('.').at(-1);
      response.setHeader('content-type', ({ js: 'text/javascript', css: 'text/css', svg: 'image/svg+xml', woff2: 'font/woff2' })[ext] || 'application/octet-stream');
      response.end(content);
    } catch { response.writeHead(404).end(); }
    return;
  }
  if (path.startsWith('/api/')) {
    response.setHeader('content-type', 'application/json');
    if (path === pendingRequest?.path) {
      pendingRequest.resolve(response);
      pendingRequest = null;
      return;
    }
    if (path === '/api/auth/providers') { response.end(JSON.stringify(providers)); return; }
    if (path === '/api/auth/session' && request.method === 'POST') signedIn = true;
    if (!signedIn) { response.writeHead(401).end('{"error":"Session ended"}'); return; }
    response.end(JSON.stringify(path === '/api/auth/me' || path === '/api/auth/session'
      ? { user }
      : path === '/api/fleet/health' ? { apps: { total: 3, degraded: 1 }, degraded_apps: [{ slug: 'reports', lost: 1 }] }
      : path === '/api/projects' ? { items: [{ slug: 'analytics', name: 'Analytics', description: 'Current project' }] }
      : path === '/api/server-info' ? { version: 'fixture' } : []));
    return;
  }
  // The gateway accepts an already renewed session on the next navigation.
  signedIn = true;
  documents++;
  response.setHeader('content-type', 'text/html; charset=utf-8');
  response.end(html);
});
async function checkOperatorRecovery() {
  // Hold the first live tick until a keyboard user has focused the sleeping app.
  const wake = await browser.newPage({ reducedMotion: 'reduce' });
  const sleeping = { id: 8, name: 'Reports', slug: 'reports', deploy_count: 1, status: 'hibernated', can_manage: true };
  await wake.route(origin + '/api/apps', route => route.fulfill({ json: { items: [sleeping] } }));
  let resume;
  const tick = new Promise(resolve => { resume = resolve; });
  await wake.route('**/api/apps/metrics**', async route => {
    await tick;
    await route.fulfill({ json: { metrics: { reports: { status: 'running', replicas: [] } } } });
  });
  await wake.goto(origin + '/apps');
  const link = wake.locator('#sidebar-apps a[data-app-slug="reports"]');
  await link.waitFor({ state: 'attached' });
  assert.equal(await link.getAttribute('aria-label'), 'Reports, Sleeping');
  await link.focus();
  assert.ok(await link.evaluate(el => el === document.activeElement));
  resume();
  await wake.locator('.app-card .badge[data-slug="reports"]').filter({ hasText: 'Running' }).waitFor({ timeout: 15000 });
  assert.equal(await link.getAttribute('aria-label'), 'Reports, Running');
  assert.equal(await link.locator('.sb-dot-running').getAttribute('title'), 'Running');
  assert.ok(await link.evaluate(el => el === document.activeElement));
  await wake.close();

  const phone = await browser.newPage({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, reducedMotion: 'reduce' });
  const app = { ...sleeping, status: 'running', replicas: 1 };
  const last = Math.floor(Date.now() / 1000);
  const ts = Array.from({ length: 31 }, (_, i) => last - 300 + 10 * i);
  const readings = ts.map(() => 1);
  await phone.route(origin + '/api/apps/reports', route => route.fulfill({ json: { app, can_manage: true } }));
  await phone.route(origin + '/api/apps/reports/metrics/history', route => route.fulfill({ json: {
    interval_seconds: 10, window_seconds: 300, generated_at: new Date().toISOString(),
    series: { ts, cpu: readings, rss: readings, sessions: readings, instances: readings },
  } }));
  await phone.goto(origin + '/apps/reports');
  const chart = phone.locator('.trend-canvas').last();
  await chart.evaluate(el => el.scrollIntoView({ block: 'center' }));
  const bounds = await chart.boundingBox();
  await phone.touchscreen.tap(bounds.x + bounds.width / 3, bounds.y + 5);
  const readout = phone.locator('.trends-readout');
  assert.match(await readout.innerText(), /At /);
  const box = await readout.boundingBox();
  const bar = await phone.locator('#mobile-topbar').boundingBox();
  assert.ok(box.y >= bar.y + bar.height && box.y + box.height <= bounds.y, 'selected sample time and Latest must remain visible above the last chart');
  await phone.locator('.trends-latest').tap();
  assert.match(await readout.innerText(), /Latest sample/);
  // A rollback and the following history read can fail independently.
  const historyURL = origin + '/api/apps/reports/deployments?**';
  const releases = [2, 1].map(id => ({ id, version: String(id), release_number: id, status: 'succeeded' }));
  let unavailable = false;
  await phone.route(historyURL, route => route.fulfill(unavailable
    ? { status: 502, json: { error: 'History unavailable' } }
    : { json: { items: releases } }));
  await phone.route(origin + '/api/apps/reports/rollback', route => {
    unavailable = true;
    return route.fulfill({ json: {} });
  });
  await phone.goto(origin + '/apps/reports/deployments');
  phone.once('dialog', dialog => dialog.accept());
  await phone.locator('.rollback-btn').press('Enter');
  const retry = phone.locator('#detail-deployments-retry');
  await retry.waitFor();
  assert.ok(await retry.evaluate(el => el === document.activeElement), 'failed history reload must focus the visible retry action');
  unavailable = false;
  await retry.press('Enter');
  const refresh = phone.locator('#detail-deployments-refresh');
  await refresh.waitFor();
  await phone.locator('#detail-deployments-refresh:enabled').waitFor();
  assert.ok(await refresh.evaluate(el => el === document.activeElement));
  unavailable = true;
  await refresh.press('Enter');
  await retry.waitFor();
  assert.ok(await retry.evaluate(el => el === document.activeElement));
  await phone.close();
  console.log('passed: live sidebar and phone chart inspection');
}

server.listen(0, '127.0.0.1');
await once(server, 'listening');
const origin = `http://127.0.0.1:${server.address().port}`;
const browser = await chromium.launch({ channel: process.env.SHINYHUB_E2E_BROWSER_CHANNEL || undefined, headless: true });
try {
  for (const viewport of [{ width: 1280, height: 800 }, { width: 390, height: 844 }]) {
    for (const legacy of [false, true]) {
      providers = { local: false, github: false, google: false, oidc: { enabled: false }, ...(!legacy && { forward_auth: true }) };
      const tab = await browser.newPage({ viewport, reducedMotion: 'reduce' });
      const errors = [];
      tab.on('pageerror', error => errors.push(error.message));
      await tab.goto(`${origin}/apps?view=all#catalog`);
      await tab.waitForFunction(() => document.body.dataset.auth === 'in');
      await tab.waitForFunction(() => !document.querySelector('.login-recovery').hidden);
      signedIn = false;
      await tab.evaluate(() => window.dispatchEvent(new Event('pageshow')));
      await tab.waitForFunction(() => document.body.dataset.auth === 'out');
      const reconnect = tab.getByRole('button', { name: 'Reconnect to dashboard' });
      assert.equal(await reconnect.isVisible(), true);
      assert.equal(await tab.locator('#login-form').isVisible(), false);
      assert.match(await tab.locator('#login-error').innerText(), /session ended/i);
      assert.equal(await tab.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
      await reconnect.focus();
      assert.equal(await reconnect.evaluate(element => element === document.activeElement), true);
      await tab.screenshot({ path: `/tmp/shinyhub-dashboard-recovery-${viewport.width}-${legacy ? 'legacy' : 'gateway'}.png` });
      const before = documents;
      await Promise.all([tab.waitForEvent('domcontentloaded'), reconnect.press('Enter')]);
      await tab.waitForFunction(() => document.body.dataset.auth === 'in');
      assert.equal(documents, before + 1, 'recovery must navigate through the gateway');
      assert.equal(tab.url(), `${origin}/apps?view=all#catalog`);
      assert.deepEqual(errors, []);
      await tab.close();
      console.log(`passed: ${viewport.width}px ${legacy ? 'legacy providers' : 'forward auth'} wake/reconnect`);
    }
  }

  providers = { local: true };
  const admin = { id: 2, username: 'admin', role: 'admin' };
  const viewer = { id: 3, username: 'viewer', role: 'viewer' };
  user = admin;
  await checkOperatorRecovery();

  const renewal = await browser.newPage();
  await renewal.goto(origin + '/apps');
  const incident = renewal.locator('#fleet-health');
  await incident.filter({ hasText: '3 apps' }).waitFor();
  assert.match(await incident.getAttribute('title'), /reports/);
  user = { ...admin, role: 'viewer' };
  await renewal.evaluate(() => window.dispatchEvent(new Event('pageshow')));
  await renewal.waitForFunction(() => document.getElementById('tab-workers').hidden);
  assert.equal(await incident.isVisible(), false, 'admin incident still visible after role change');
  assert.equal(await incident.textContent(), '');
  assert.equal(await incident.getAttribute('title'), null);
  assert.equal(await incident.getAttribute('aria-label'), 'Fleet health');
  await renewal.close();
  console.log('passed: role change clears admin incidents');

  async function holdRequest(tab, path, trigger, disconnect = false) {
    // A socket close can be retried by Chromium. Intercept transport
    // failures in the browser and stream real HTTP responses for the rest.
    let accept;
    const pending = new Promise(resolve => { accept = resolve; });
    if (disconnect) await tab.route(origin + path, accept, { times: 1 });
    else pendingRequest = { path, resolve: accept };
    return Promise.all([tab.waitForRequest(origin + path), pending, trigger()]);
  }

  async function signInAgain(tab, next, view) {
    await tab.route(origin + '/api/auth/me', route => route.fulfill({ status: 401 }), { times: 1 });
    await tab.evaluate(() => window.dispatchEvent(new Event('pageshow')));
    await tab.waitForFunction(() => document.body.dataset.auth === 'out');
    assert.equal(await tab.locator('#fleet-health').textContent(), '', 'admin incident kept across sign-out');
    user = next;
    await tab.locator('#login-username').fill(user.username);
    await tab.locator('#login-password').fill('fixture');
    await tab.locator('#login-form button[type=submit]').click();
    await tab.waitForFunction(() => document.body.dataset.auth === 'in');
    const destination = next === viewer ? tab.locator('#launchpad-view') : view;
    await destination.waitFor();
    if (next === admin) {
      await tab.locator('#fleet-health').filter({ hasText: '3 apps' }).waitFor({ state: 'attached' });
    }
    return destination;
  }

  async function checkRenewal(tab, destination, read) {
    // Require a new successful identity check after delivery. A stale
    // sign-out stops the session controller and cannot pass this check.
    user = { ...user, display_name: 'Renewed account' };
    await tab.evaluate(() => window.dispatchEvent(new Event('pageshow')));
    await tab.waitForFunction(() => document.body.dataset.auth === 'out'
      || document.getElementById('identity-name').textContent === 'Renewed account');
    assert.equal(await tab.locator('body').getAttribute('data-auth'), 'in', `stale ${read} signed out ${user.role}`);
    assert.equal(await destination.isVisible(), true, `stale ${read} hid the current view`);
  }

  const app = { id: 7, slug: 'reports', name: 'Reports', status: 'running', deploy_count: 1, can_manage: true };
  const resource = '/api/apps/reports';
  // A failed restart triggers a separate read. Race both responses, including
  // a session change after the headers while the JSON body is still arriving.
  for (const [action, status, split] of [
    ['sleep', 401], ['sleep', 200], ['sleep', 409, true], ['sleep', 'disconnect'],
    ['restart', 200], ['restart', 409], ['restart', 401],
    ['refresh', 200, true], ['refresh', 401],
  ]) {
    user = admin;
    const tab = await browser.newPage({ reducedMotion: 'reduce' });
    const errors = [];
    tab.on('pageerror', error => errors.push(error.message));
    await tab.route(origin + '/api/apps', route => route.fulfill({ json: { items: [app] } }));
    await tab.goto(origin + '/apps');
    const card = tab.locator('#app-grid .app-card[data-slug="reports"]');
    const menu = card.locator('.kebab-menu > button');
    const badge = card.locator('.badge[data-slug]');
    await menu.click();
    const refresh = action === 'refresh';
    const path = refresh ? resource : resource + '/' + action;
    if (refresh) {
      await tab.route(origin + resource + '/restart', route => route.fulfill({ status: 409, json: { error: 'Restart failed' } }));
    }
    const [held, delayed] = await holdRequest(tab, path, async () => {
      if (action === 'sleep') await card.locator('[data-kebab="sleep"]').click();
      else {
        await card.locator('[data-kebab="restart"]').click();
        await card.locator('[data-lifecycle-confirm]').click();
      }
    }, status === 'disconnect');
    assert.equal(held.method(), refresh ? 'GET' : 'POST');
    if (split) {
      const headers = tab.waitForResponse(r => r.request() === held);
      delayed.writeHead(status).write('{');
      await headers;
    }
    await signInAgain(tab, admin, card);
    await tab.evaluate(() => {
      window.mutations = [];
      document.addEventListener('shinyhub:mutated', event => window.mutations.push(event.detail.path));
    });
    const reads = [];
    tab.on('request', request => { if (request.url() === origin + resource) reads.push(request.url()); });
    // Complete a new Sleep before the old Restart. This also proves the
    // notification listener sees a successful write by the current session.
    const sleepFirst = action === 'restart' && status === 200;
    if (sleepFirst) {
      await tab.route(origin + resource + '/sleep', route => route.fulfill({ json: { ...app, status: 'hibernated' } }));
      await menu.click();
      await card.locator('[data-kebab="sleep"]').click();
      await badge.filter({ hasText: 'Sleeping' }).waitFor();
    }
    if (status === 'disconnect') {
      const failed = tab.waitForEvent('requestfailed', request => request === held);
      await delayed.abort();
      await failed;
    } else {
      const previous = action === 'sleep' ? { ...app, status: 'hibernated' } : app;
      const result = refresh ? { app: { ...app, status: 'stopped' } } : previous;
      const body = JSON.stringify(status === 200 ? result : { error: 'Previous error' });
      if (!split) delayed.writeHead(status);
      delayed.end(split ? body.slice(1) : body);
      const delivered = await held.response();
      assert.equal(delivered.status(), status);
      await delivered.finished();
    }
    await checkRenewal(tab, card, path);
    assert.deepEqual({
      badge: await badge.textContent(),
      feedback: await card.locator('.app-card-feedback').isVisible(),
      enabled: await menu.isEnabled(),
      error: await tab.locator('#app-error').textContent(),
      mutations: await tab.evaluate(() => window.mutations),
      reads,
    }, {
      badge: sleepFirst ? 'Sleeping' : 'Running',
      feedback: false, enabled: true, error: '', reads: [],
      mutations: sleepFirst ? [resource + '/sleep'] : [],
    }, action + ' ' + status);
    assert.deepEqual(errors, []);
    await tab.close();
    console.log('passed: stale ' + action + ' ' + status);
  }

  // Expiry of a success message must not dismiss a later confirmation,
  // even when a new login renders the same app in the same document.
  {
    user = admin;
    const tab = await browser.newPage({ reducedMotion: 'reduce' });
    await tab.clock.install();
    await tab.route(origin + '/api/apps', route => route.fulfill({ json: { items: [app] } }));
    await tab.route(origin + resource + '/restart', route => route.fulfill({ json: app }));
    await tab.goto(origin + '/apps');
    const card = tab.locator('#app-grid .app-card[data-slug="reports"]');
    const confirm = card.locator('[data-lifecycle-confirm]');
    const success = card.locator('.app-card-feedback[data-phase="success"]');
    const prompt = async () => {
      await card.locator('.kebab-menu > button').click();
      await card.locator('[data-kebab="restart"]').click();
      await confirm.waitFor();
    };
    for (const step of ['expire', 'new login', 'same login']) {
      await prompt();
      await confirm.click();
      await success.waitFor();
      if (step === 'new login') await signInAgain(tab, admin, card);
      if (step !== 'expire') await prompt();
      await tab.clock.fastForward(6100);
      assert.equal(await success.isVisible(), false, 'restart feedback never expired');
      if (step !== 'expire') {
        assert.equal(await confirm.isVisible(), true, step + ' lost its confirmation');
        await card.locator('[data-lifecycle-cancel]').click();
      }
    }
    await tab.close();
    console.log('passed: restart feedback expires without dismissing later prompts');
  }

  // Detail controls survive sign-out. The new session must be able to
  // start its own request and keep it disabled until that request finishes.
  for (const recovery of [false, true]) {
    user = admin;
    const tab = await browser.newPage({ reducedMotion: 'reduce' });
    const errors = [];
    tab.on('pageerror', error => errors.push(error.message));
    tab.on('dialog', dialog => dialog.accept());
    const row = recovery ? { ...app, status: 'crashed' } : app;
    await tab.route(origin + resource, route => route.fulfill({ json: { app: row, can_manage: true } }));
    await tab.goto(origin + '/apps/reports');
    const button = tab.locator(recovery ? '#overview-health-recover' : '#app-detail-sleep');
    const open = async () => {
      if (!recovery) await tab.locator('#app-detail-kebab').click();
      await button.waitFor();
    };
    await open();
    const path = resource + (recovery ? '/restart' : '/sleep');
    const [old, previous] = await holdRequest(tab, path, () => button.click());
    assert.equal(await button.isDisabled(), true);
    const heading = tab.locator('#app-detail-heading').filter({ hasText: app.name });
    await signInAgain(tab, admin, heading);
    await open();
    assert.equal(await button.isEnabled(), true, 'previous session blocked ' + path);
    const [current, pending] = await holdRequest(tab, path, () => button.click());
    const reads = [];
    tab.on('request', request => { if (request.url() === origin + resource) reads.push(request.url()); });
    previous.end(JSON.stringify({ ...app, status: 'stopped' }));
    await (await old.response()).finished();
    await checkRenewal(tab, heading, path);
    assert.deepEqual(reads, [], 'old action refreshed the new session');
    assert.equal(await button.isDisabled(), true, 'old action unlocked the new request');
    pending.writeHead(401).end('{}');
    await (await current.response()).finished();
    await tab.waitForFunction(() => document.body.dataset.auth === 'out');
    assert.match(await tab.locator('#login-error').innerText(), /session ended/i);
    assert.deepEqual(errors, []);
    await tab.close();
    console.log('passed: detail controls and current 401 for ' + path);
  }

  // Sleep invalidates the detail cache. A tab change then needs a fresh
  // app response before it can render. Return to Overview before the first
  // response finishes, with and without a sign-in between the clicks.
  for (const [status, signIn] of [[401, true], [404, true], [200, true], [200, false]]) {
    user = admin;
    const tab = await browser.newPage({ reducedMotion: 'reduce' });
    const errors = [];
    tab.on('pageerror', error => errors.push(error.message));
    const page = '/apps/reports';
    const heading = tab.locator('#app-detail-heading');
    const usage = tab.locator('[data-app-section="usage"]');
    const overview = tab.locator('[data-app-section="overview"]');
    await tab.route(origin + resource, route => route.fulfill({ json: { app, can_manage: true } }), { times: 1 });
    await tab.route(origin + resource + '/sleep', route => route.fulfill({ json: { ...app, status: 'hibernated' } }));
    await tab.goto(origin + page);
    const sleep = async () => {
      await tab.locator('#app-detail-kebab').click();
      await tab.locator('#app-detail-sleep').click();
      await tab.locator('#app-detail-status').filter({ hasText: 'Sleeping' }).waitFor({ state: 'attached' });
    };
    await sleep();
    const [held, delayed] = await holdRequest(tab, resource, () => usage.click());
    assert.equal(held.method(), 'GET');
    assert.equal(tab.url(), origin + page + '/usage');
    if (status === 200) {
      const headers = tab.waitForResponse(response => response.request() === held);
      delayed.write('{"app":');
      await headers;
    }
    const current = { ...app, name: 'Current reports' };
    await tab.route(origin + resource, route => route.fulfill({ json: { app: current, can_manage: true } }));
    if (signIn) await signInAgain(tab, admin, tab.locator('#detail-usage-panel'));
    await overview.click();
    const panel = tab.locator('#detail-overview-panel');
    await panel.waitFor();
    await heading.filter({ hasText: current.name }).waitFor();
    if (status === 200) delayed.end(JSON.stringify(app) + ',"can_manage":false}');
    else delayed.writeHead(status).end('{}');
    const delivered = await held.response();
    assert.equal(delivered.status(), status);
    await delivered.finished();
    await checkRenewal(tab, panel, 'detail tab ' + status);
    assert.equal(tab.url(), origin + page);
    assert.equal(await heading.textContent(), current.name);
    assert.equal(await usage.isVisible(), true);
    // The same status from the current navigation must still take effect.
    if (status !== 200) {
      await sleep();
      await tab.route(origin + resource, route => route.fulfill({ status, json: {} }), { times: 1 });
      await usage.click();
      if (status === 401) {
        await tab.waitForFunction(() => document.body.dataset.auth === 'out');
        assert.match(await tab.locator('#login-error').innerText(), /session ended/i);
      } else {
        await tab.locator('#apps-view').waitFor();
        assert.equal(tab.url(), origin + '/apps');
      }
    }
    assert.deepEqual(errors, []);
    await tab.close();
    console.log(`passed: stale detail tab ${status} ignored after ${signIn ? 'sign-in' : 'navigation'}`);
  }

  // Sequence numbers belong to an app. A pending resize on the next app
  // can have the same number as a failure on the previous one.
  {
    user = admin;
    const tab = await browser.newPage({ reducedMotion: 'reduce' });
    const first = { ...app, replicas: 2, resize_retry_seq: 7, redeploy_seq_launched: 7, last_redeploy: {seq: 7, outcome: 'failed'} };
    const next = { ...app, id: 8, slug: 'summary', name: 'Summary', replicas: 4, resize_retry_seq: 0,
      redeploy_seq_launched: 7, last_redeploy: {seq: 6, outcome: 'completed'} };
    for (const row of [first, next]) {
      await tab.route(origin + '/api/apps/' + row.slug, route => route.fulfill({ json: { app: row, can_manage: true } }));
    }
    await tab.goto(origin + '/apps/reports/settings/scaling');
    const retry = tab.locator('#scaling-retry-btn');
    await retry.waitFor();
    assert.match(await tab.locator('#scaling-retry-detail').innerText(), /2 replicas/);
    await tab.route(origin + resource, route => route.fulfill({ status: 401 }), { times: 1 });
    await retry.click();
    await tab.waitForFunction(() => document.body.dataset.auth === 'out');
    await tab.locator('#login-username').fill(admin.username);
    await tab.locator('#login-password').fill('fixture');
    await tab.locator('#login-form button[type=submit]').click();
    await retry.waitFor();
    assert.equal(await retry.isEnabled(), true, 'retry still locked after signing in again');
    await tab.evaluate(() => {
      history.pushState({}, '', '/apps/summary/settings/scaling');
      window.dispatchEvent(new PopStateEvent('popstate'));
    });
    await tab.waitForFunction(() => document.getElementById('scaling-replicas').value === '4');
    assert.equal(await tab.locator('#scaling-retry').isVisible(), false, 'previous app failure visible');
    assert.equal(await retry.isVisible(), false, 'previous app retry visible');
    await tab.close();
    console.log('passed: resize retry belongs to the current app');
  }

  // Navigate back while the app is still opening, then open a different
  // app. Finishing the first mount must not hide the second one.
  {
    user = admin;
    const tab = await browser.newPage({ reducedMotion: 'reduce' });
    const other = { ...app, id: 8, slug: 'summary', name: 'Summary' };
    await tab.route(origin + '/api/apps', route => route.fulfill({ json: { items: [app, other] } }));
    await tab.route(origin + '/api/apps/summary', route => route.fulfill({ json: { app: other, can_manage: true } }));
    await tab.goto(origin + '/apps');
    const open = slug => tab.locator(`#app-grid .app-card[data-slug="${slug}"] .app-card-title`).click();
    const [held, delayed] = await holdRequest(tab, resource, () => open(app.slug));
    await tab.goBack();
    await open(other.slug);
    const heading = tab.locator('#app-detail-heading').filter({ hasText: other.name });
    await heading.waitFor();
    delayed.end(JSON.stringify({ app, can_manage: true }));
    await (await held.response()).finished();
    await checkRenewal(tab, heading, 'initial app detail');
    assert.equal(tab.url(), origin + '/apps/summary');
    await tab.close();
    console.log('passed: leaving a pending app keeps the next app visible');
  }

  // A local sign-in reuses the document. Hold a real dashboard request
  // through expiry, then finish it after the replacement view has mounted.
  for (const { path, read, next, action } of [
    { path: '/apps', read: '/api/fleet/health', next: viewer },
    { path: '/apps', read: '/api/fleet/health', next: admin },
    { path: '/apps', read: '/api/apps', next: admin },
    { path: '/apps', read: '/api/apps', next: admin, action: 'refresh' },
    { path: '/projects/analytics', read: '/api/projects', next: admin, action: 'edit' },
    { path: '/projects/analytics', read: '/api/projects', next: admin },
  ]) {
    user = admin;
    const tab = await browser.newPage();
    const errors = [];
    tab.on('pageerror', error => errors.push(error.message));
    const url = origin + read;
    const trigger = action === 'edit' ? '#project-detail-edit' : '#refresh-button';
    if (action) {
      await tab.goto(origin + path);
      await tab.locator(action === 'edit' ? trigger : '#fleet-health').waitFor();
    }
    const [held, delayed] = await holdRequest(tab, read, () =>
      action ? tab.locator(trigger).click() : tab.goto(origin + path));
    if (action === 'refresh') {
      // The session changes after the headers, while the list is decoding.
      await tab.waitForFunction(() => document.getElementById('refresh-button').disabled);
      const headers = tab.waitForResponse(r => r.request() === held);
      delayed.write('{"items":[');
      await headers;
    }
    await tab.waitForFunction(() => document.body.dataset.auth === 'in');
    const view = tab.locator(path === '/apps' ? '#apps-view' : '#project-detail-view');
    await view.waitFor();
    const destination = await signInAgain(tab, next, view);
    if (action === 'refresh') assert.equal(await tab.locator('#refresh-button').isEnabled(), true);
    if (action === 'edit') {
      delayed.end('{"items":[{"slug":"analytics","description":"Old account description"}]}');
    } else if (action === 'refresh') {
      delayed.end(); // Truncated JSON.
    } else {
      delayed.writeHead(401).end('{"error":"Previous session ended"}');
    }
    const delivered = await held.response();
    assert.equal(delivered.status(), action ? 200 : 401);
    await delivered.finished();

    await checkRenewal(tab, destination, read);
    if (action === 'refresh') {
      assert.equal(await tab.locator('#app-error').textContent(), '', 'stale app list error');
      assert.equal(await tab.locator('#refresh-button').isEnabled(), true);
    }
    if (action === 'edit') {
      assert.equal(await tab.locator('#project-edit-modal').isVisible(), false, 'previous account opened an editor');
      assert.equal(await tab.locator('#project-slugs option').count(), 0);
      await tab.locator('#project-detail-edit').click();
      await tab.locator('#project-edit-modal').waitFor();
      assert.equal(await tab.locator('#project-edit-description').inputValue(), 'Current project');
      assert.equal(await tab.locator('#project-slugs option').count(), 1);
      signedIn = false;
      await tab.evaluate(() => window.dispatchEvent(new Event('pageshow')));
      await tab.waitForFunction(() => document.body.dataset.auth === 'out');
      assert.equal(await tab.locator('#project-slugs option').count(), 0);
      assert.equal(await tab.locator('#project-edit-modal').isVisible(), false, 'editor covered sign-in');
      assert.equal(await tab.locator('#login-username').isEditable(), true);
    }
    if (next === admin && read === '/api/fleet/health') {
      await tab.route(url, route => route.fulfill({ status: 401 }));
      await tab.locator('#refresh-button').click();
      await tab.waitForFunction(() => document.body.dataset.auth === 'out');
      assert.match(await tab.locator('#login-error').innerText(), /session ended/i);
    }
    assert.deepEqual(errors, []);
    await tab.close();
    console.log(`passed: local ${next.role} sign-in survives a previous ${read} ${action || '401'}`);
  }
} finally {
  await browser.close();
  server.close();
}
