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
let pendingRead;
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
    if (path === pendingRead?.path) {
      pendingRead.resolve(response);
      pendingRead = null;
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
    const [held, delayed] = await Promise.all([
      tab.waitForRequest(url),
      new Promise(resolve => { pendingRead = { path: read, resolve }; }),
      action ? tab.locator(trigger).click() : tab.goto(origin + path),
    ]);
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

    // Require a new successful identity check after delivery. A stale
    // sign-out stops the session controller and cannot pass this check.
    user = { ...user, display_name: 'Renewed account' };
    await tab.evaluate(() => window.dispatchEvent(new Event('pageshow')));
    await tab.waitForFunction(() => document.body.dataset.auth === 'out'
      || document.getElementById('identity-name').textContent === 'Renewed account');
    assert.equal(await tab.locator('body').getAttribute('data-auth'), 'in', `stale ${read} signed out ${next.role}`);
    assert.equal(await destination.isVisible(), true, `stale ${read} hid the current view`);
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
