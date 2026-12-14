import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { JSDOM, VirtualConsole } from 'jsdom';
import { GROUP_ORDER_FIXTURE, GROUP_ORDER_EXPECTED } from './group-order-fixture.js';
import { injectedScript } from './injected-script.js';

// The app switcher is JavaScript ShinyHub splices into pages it did not write.
// No Go test executes it: the Go side proves the tag is in the body, and stops
// there. Everything the visitor actually sees - the bar, the panel, the
// grouping, the dismissal - happens after that tag runs, which makes this file
// the only place those are checked at all.
//
// These tests run the script in a real DOM, driving the same contract the
// server provides: a data-nav-url that answers with the caller's app list.
// `script` is what gets evaluated: the readable source, or under
// SHINYHUB_INJECTED_SCRIPTS=min the minified sibling inject.go embeds. `source`
// is always the readable text, for the assertions that read it as text.

const NAV_JS = new URL('../../appnav/assets/nav.js', import.meta.url);
const source = readFileSync(NAV_JS, 'utf8');
const script = injectedScript(NAV_JS);
const chatSource = readFileSync(new URL('../../../packaging/python-agent/src/shinyhub_agent/www/chat.js', import.meta.url), 'utf8');
// A renamed or emptied source would make every assertion below pass on an
// empty document, which is the one outcome worse than failing.
if (!source.includes('shinyhub-app-nav')) {
  throw new Error(`${NAV_JS.pathname} does not look like the app switcher script`);
}

const TAG_ID = 'shinyhub-app-nav';
const HOST_ID = 'shinyhub-app-nav-host';
const NAV_URL = '/app/demo/.shinyhub/nav.json';
const VERSION_URL = '/app/demo/.shinyhub/version.json';
const SWITCH_URL = '/app/demo/.shinyhub/version/switch';
const HOME_URL = 'https://hub.example.com/';
const DISMISS_KEY = 'shinyhub-app-nav:dismissed';
const POSITION_KEY = 'shinyhub-app-nav:position';
const LEGACY_POSITION_KEY = 'shinyhub-app-nav:position:demo';
const SESSION_EVENT = 'shinyhub:session-status';
const SESSION_OWNER_EVENT = 'shinyhub:session-status-owner';
const BOOKMARK_CAPABILITIES_EVENT = 'shinyhub:bookmark:capabilities';
const BOOKMARK_CREATE_EVENT = 'shinyhub:bookmark:create';
const BOOKMARK_RESULT_EVENT = 'shinyhub:bookmark:result';
const BOOKMARK_ERROR_EVENT = 'shinyhub:bookmark:error';
const BOOKMARK_SYNC_STATUS_EVENT = 'shinyhub:bookmark:sync-status';
const CHAT_CAPABILITIES_EVENT = 'shinyhub:chat:capabilities';
const CHAT_HOST_EVENT = 'shinyhub:chat:host';
const CHAT_TOGGLE_EVENT = 'shinyhub:chat:toggle';
const CHAT_STATE_EVENT = 'shinyhub:chat:state';

const flush = () => new Promise((r) => setImmediate(r));

// mount evaluates the switcher the way a browser does: a real <script> carrying
// the data-* attributes nav.go writes, appended to a real document, so
// document.currentScript is genuinely set.
//
// The shadow root is closed, which is the point of it and also means a test
// cannot reach the chrome through host.shadowRoot. attachShadow is wrapped to
// keep the root it returns. That is the harness observing, not the script
// behaving differently: the script still asks for, and gets, a closed root.
function mount({
  payload = { apps: [] },
  status = 200,
  fail = false,
  attrs = {},
  html = '<!DOCTYPE html><html><head></head><body><div id="app-root">app</div></body></html>',
  url = 'http://apps.example.com/app/demo/',
  dismissed = false,
  position = null,
  legacyPosition = null,
  compactImmediately = false,
  deferred = false,
  deferSwitch = false,
  versionPayload = null,
  versionPayloads = null,
  switchStatus = 200,
  captureTimers = false,
  autoUpdateMarker = null,
} = {}) {
  const jsdomErrors = [];
  const virtualConsole = new VirtualConsole();
  virtualConsole.on('jsdomError', (e) => jsdomErrors.push(e.message));

  const dom = new JSDOM(html, { runScripts: 'dangerously', url, virtualConsole });
  const w = dom.window;
  const d = w.document;
  const timerRecords = [];
  if (captureTimers) {
    const nativeSetTimeout = w.setTimeout.bind(w);
    w.setTimeout = (fn, delay, ...args) => {
      timerRecords.push({ fn, delay });
      return nativeSetTimeout(fn, delay, ...args);
    };
  }
  // jsdom defaults documents to hidden because it has no visual compositor.
  // These tests model a visible app tab unless a test explicitly changes it.
  Object.defineProperty(d, 'hidden', { configurable: true, value: false });

  if (compactImmediately) {
    w.matchMedia = (query) => ({ matches: query.includes('max-width: 520px') });
    const nativeSetTimeout = w.setTimeout.bind(w);
    w.setTimeout = (fn, delay, ...args) => nativeSetTimeout(fn, delay === 8000 ? 0 : delay, ...args);
  }

  // jsdom computes no layout, so it answers offsetParent with null for every
  // element, always. The switcher's focusable() filters on exactly that, so
  // without this it comes back empty no matter what the panel contains - and
  // every focus assertion in this file would pass whatever the script did.
  //
  // This gives offsetParent back the one meaning the script depends on: an
  // element is laid out unless it, or something above it, is hidden. The
  // switcher hides things by the hidden attribute (the filter) and by inline
  // display (nothing yet), which is what this reads. It does NOT model
  // visibility or opacity, and it is a stand-in for layout, not layout.
  Object.defineProperty(w.HTMLElement.prototype, 'offsetParent', {
    configurable: true,
    get() {
      for (let n = this; n; n = n.parentNode || n.host) {
        if (n.nodeType !== 1) continue;
        if (n.hasAttribute('hidden')) return null;
        if (n.style && n.style.display === 'none') return null;
      }
      return d.body;
    },
  });

  if (dismissed) w.sessionStorage.setItem(DISMISS_KEY, '1');
  if (autoUpdateMarker) w.sessionStorage.setItem("shinyhub-app-nav:auto-update:demo", JSON.stringify(autoUpdateMarker));
  if (position) w.localStorage.setItem(POSITION_KEY, position);
  if (legacyPosition) w.localStorage.setItem(LEGACY_POSITION_KEY, legacyPosition);

  const fetches = [];
  const deferredFetches = [];
  let versionFetchIndex = 0;
  w.fetch = (u, opts) => {
    fetches.push({ url: u, opts });
    if (fail) return Promise.reject(new Error('network down'));
    let responsePayload = u === VERSION_URL && versionPayload ? versionPayload : payload;
    if (u === VERSION_URL && versionPayloads) {
      responsePayload = versionPayloads[Math.min(versionFetchIndex, versionPayloads.length - 1)];
      versionFetchIndex += 1;
    }
    const responseStatus = u === SWITCH_URL ? switchStatus : status;
    const answer = {
      ok: responseStatus >= 200 && responseStatus < 300,
      status: responseStatus,
      json: () => Promise.resolve(responsePayload),
    };
    if (!deferred && !(deferSwitch && u === SWITCH_URL && opts?.method === 'POST')) return Promise.resolve(answer);
    // A real fetch does not answer within the click that started it. Holding it
    // open is the only way to see the panel in the state a first-time visitor
    // actually meets: open, empty, still loading.
    return new Promise((resolve) => {
      deferredFetches.push(() => resolve(answer));
    });
  };

  let shadow = null;
  const attachShadow = w.Element.prototype.attachShadow;
  w.Element.prototype.attachShadow = function (init) {
    const root = attachShadow.call(this, init);
    shadow = root;
    return root;
  };

  const tag = d.createElement('script');
  tag.id = TAG_ID;
  tag.setAttribute('data-nav-url', NAV_URL);
  tag.setAttribute('data-current-slug', 'demo');
  tag.setAttribute('data-current-name', 'Demo');
  tag.setAttribute('data-home-url', HOME_URL);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === null) tag.removeAttribute(k);
    else tag.setAttribute(k, v);
  }
  tag.textContent = script;
  d.body.appendChild(tag);

  const q = (sel) => (shadow ? shadow.querySelector(sel) : null);
  const qa = (sel) => (shadow ? Array.from(shadow.querySelectorAll(sel)) : []);
  const openBtn = () => q('button.switch');

  return {
    dom,
    window: w,
    document: d,
    fetches,
    timerRecords,
    jsdomErrors,
    shadow: () => shadow,
    host: () => d.getElementById(HOST_ID),
    q,
    qa,
    openBtn,
    moveBtn: () => q('button.move'),
    closeBtn: () => q('button.close'),
    restoreBtn: () => q('button.restore'),
    panel: () => q('nav.panel'),
    root: () => q('.root'),
    items: () => qa('a.item'),
    labels: () => qa('a.item .label').map((n) => n.textContent),
    headings: () => qa('.grouphead').map((n) => n.textContent.trim()),
    focused: () => (shadow ? shadow.activeElement : null),
    async open() {
      openBtn().click();
      await flush();
      await flush();
    },
    // Opens without waiting for the list: with deferred: true the fetch is still
    // in flight when this returns.
    async openPending() {
      openBtn().click();
      await flush();
    },
    async settle() {
      if (!deferredFetches.length) throw new Error('settle() called on a mount that is not deferred');
      deferredFetches.shift()();
      await flush();
      await flush();
    },
    async resolveFetch(index) {
      if (!deferredFetches[index]) throw new Error(`no deferred fetch at index ${index}`);
      deferredFetches[index]();
      await flush();
      await flush();
    },
  };
}

const app = (slug, extra = {}) => ({ slug, name: slug, openable: true, ...extra });

test('cached switcher requests and app links retain the app origin under a document base', async (t) => {
  const origin = 'https://apps.example.com';
  const m = mount({
    url: origin + '/app/demo/',
    html: '<html><head><base href="https://hub.example.com/"></head><body></body></html>',
    attrs: { 'data-app-origin': origin, 'data-served-generation': 'current', 'data-version-url': VERSION_URL },
    payload: { apps: [app('reports')], active_generation: 'current' },
  });
  t.after(() => m.window.close());
  await m.open();
  assert.equal(m.document.baseURI, 'https://hub.example.com/');
  assert.deepEqual(m.fetches.map(({ url }) => url), [origin + VERSION_URL, origin + NAV_URL]);
  assert.equal(m.items()[0]?.href, origin + '/app/reports/');
});

async function hiddenSwitchFixture(t, extra = {}) {
  const m = mount({
    attrs: { 'data-served-generation': 'old', 'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL, 'data-version-switch': 'when_hidden' },
    versionPayload: { active_generation: 'new' }, captureTimers: true, ...extra,
  });
  t.after(() => m.window.close());
  let now = 1000;
  m.window.Date.now = () => now;
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, { detail: {
    version: 1, store: 'url', pendingSync: true, syncReady: true, session: 'session-1', syncRevision: 1,
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  } }));
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_SYNC_STATUS_EVENT, { detail: {
    version: 1, state: 'saved', pendingSync: true, syncReady: true, session: 'session-1', syncRevision: 1,
  } }));
  await flush(); await flush();
  Object.defineProperty(m.document, 'hidden', { configurable: true, value: true });
  m.document.dispatchEvent(new m.window.Event('visibilitychange'));
  await flush(); await flush();
  return { ...m, advanceGrace() {
    now += 30000;
    const timer = m.timerRecords.find((timer) => timer.delay === 30000);
    assert.ok(timer, 'hidden grace timer was not scheduled');
    timer.fn();
  } };
}

test('opted-in hidden tabs wait for grace, preserve filter URL and switch once', async (t) => {
  const m = await hiddenSwitchFixture(t, { url: 'http://apps.example.com/app/demo/?_inputs_&region=Europe#plot' });
  assert.equal(m.fetches.filter((f) => f.url === SWITCH_URL).length, 0);
  m.advanceGrace(); await flush(); await flush();
  assert.equal(m.fetches.filter((f) => f.url === SWITCH_URL).length, 1);
  assert.equal(m.window.location.search, '?_inputs_&region=Europe');
  assert.equal(m.window.location.hash, '#plot');
  assert.equal(m.jsdomErrors.filter((e) => /Not implemented: navigation/.test(e)).length, 1);
  assert.equal(JSON.parse(m.window.sessionStorage.getItem('shinyhub-app-nav:auto-update:demo')).to, 'new');
  assert.ok(m.timerRecords.some((timer) => timer.delay >= 60000 && timer.delay < 63000), 'hidden polling stopped');
});

test('returning to an automatic-switching tab cancels navigation even after POST succeeds', async (t) => {
  const m = await hiddenSwitchFixture(t, { deferSwitch: true });
  m.advanceGrace();
  Object.defineProperty(m.document, 'hidden', { configurable: true, value: false });
  m.document.dispatchEvent(new m.window.Event('visibilitychange'));
  await m.settle();
  assert.equal(m.jsdomErrors.filter((e) => /Not implemented: navigation/.test(e)).length, 0);
  assert.equal(m.root().classList.contains('version-switching'), false);
});

test('a pending filter change during the switch POST prevents automatic navigation', async (t) => {
  const m = await hiddenSwitchFixture(t, { deferSwitch: true });
  m.advanceGrace();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_SYNC_STATUS_EVENT, { detail: { version: 1, state: 'pending' } }));
  await m.settle();
  assert.equal(m.jsdomErrors.filter((e) => /Not implemented: navigation/.test(e)).length, 0);
});

test('legacy bookmark adapters and errored syncs keep automatic switching manual', async (t) => {
  for (const status of [{ version: 1, state: 'saved' }, { version: 1, state: 'error' }]) {
    const m = await hiddenSwitchFixture(t);
    m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_SYNC_STATUS_EVENT, { detail: status }));
    m.advanceGrace(); await flush(); await flush();
    assert.equal(m.fetches.filter((f) => f.url === SWITCH_URL).length, 0);
    assert.equal(m.q('.version-notice').hidden, false);
  }
});

test('open bookmark/chat panels and snapshots prevent an automatic switch', async (t) => {
  for (const block of ['bookmark', 'chat', 'busy-chat', 'snapshot']) {
    const m = await hiddenSwitchFixture(t);
    if (block === 'bookmark') m.q('button.bookmark-trigger').click();
    if (block === 'chat') m.window.dispatchEvent(new m.window.CustomEvent(CHAT_STATE_EVENT, { detail: { version: 1, open: true } }));
    if (block === 'busy-chat') m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:chat:busy', { detail: { version: 1, busy: true } }));
    if (block === 'snapshot') m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, { detail: { state: 'snapshot', title: 'Offline' } }));
    m.advanceGrace(); await flush(); await flush();
    assert.equal(m.fetches.filter((f) => f.url === SWITCH_URL).length, 0, block);
  }
});

test('automatic switching respects the manual policy and a stale saved revision', async (t) => {
  for (const extra of [{ attrs: { 'data-served-generation': 'old', 'data-version-url': VERSION_URL, 'data-switch-url': SWITCH_URL } }, {}]) {
    const m = await hiddenSwitchFixture(t, extra);
    m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_SYNC_STATUS_EVENT, { detail: { version: 1, state: 'saved', pendingSync: true, session: 'session-1', syncRevision: 0 } }));
    for (const timer of m.timerRecords.filter((timer) => timer.delay === 30000)) timer.fn();
    await flush(); await flush();
    assert.equal(m.fetches.filter((f) => f.url === SWITCH_URL).length, 0);
  }
});

test('automatic updates show a dismissible one-use explanation', async (t) => {
  const m = mount({ attrs: { 'data-served-generation': 'new' }, autoUpdateMarker: { from: 'old', to: 'new', at: Date.now() } });
  t.after(() => m.window.close());
  assert.match(m.q('.automatic-update-notice').textContent, /Updated to the latest version/);
  assert.equal(m.window.sessionStorage.getItem('shinyhub-app-nav:auto-update:demo'), null);
  m.q('.automatic-update-notice button').click();
  assert.equal(m.q('.automatic-update-notice'), null);
});

test('mounts a recognizable app bar into the page without fetching anything', async () => {
  const m = mount();
  assert.ok(m.host(), 'no switcher host was added to the page');
  assert.ok(m.openBtn(), 'the bar has no control to open the panel');
  assert.equal(m.q('.current-label').textContent, 'Demo');
  assert.match(m.q('.current-action').textContent, /Switch app/);
  assert.equal(m.root().getAttribute('data-position'), 'top-right');
  assert.equal(m.fetches.length, 0);
  assert.equal(m.jsdomErrors.length, 0, `script errored: ${m.jsdomErrors.join('; ')}`);
});

test('shows Ask only for an app that advertises chat and delegates opening to the app', (t) => {
  const m = mount();
  t.after(() => m.dom.window.close());
  const ask = m.q('button.chat-trigger');
  const hostEvents = [];
  const toggleEvents = [];
  m.window.addEventListener(CHAT_HOST_EVENT, (event) => hostEvents.push(event.detail));
  m.window.addEventListener(CHAT_TOGGLE_EVENT, (event) => toggleEvents.push(event.detail));
  assert.equal(m.root().classList.contains('chat-ready'), false);
  m.window.dispatchEvent(new m.window.CustomEvent(CHAT_CAPABILITIES_EVENT, {
    detail: { version: 1, enabled: true },
  }));
  assert.equal(m.root().classList.contains('chat-ready'), true);
  assert.equal(hostEvents.at(-1).available, true);
  ask.click();
  assert.equal(toggleEvents.length, 1);
  assert.equal(toggleEvents[0].version, 1);
  m.window.dispatchEvent(new m.window.CustomEvent(CHAT_STATE_EVENT, {
    detail: { version: 1, open: true },
  }));
  assert.equal(ask.getAttribute('aria-expanded'), 'true');
  m.closeBtn().click();
  assert.equal(hostEvents.at(-1).available, false);
  m.restoreBtn().click();
  assert.equal(hostEvents.at(-1).available, true);
  m.window.dispatchEvent(new m.window.CustomEvent(CHAT_CAPABILITIES_EVENT, {
    detail: { version: 1, enabled: false },
  }));
  assert.equal(m.root().classList.contains('chat-ready'), false);
  assert.equal(hostEvents.at(-1).available, false);
  assert.equal(m.jsdomErrors.length, 0);
});

test('native chat mounts app content inside the ShinyHub overlay and restores the app on close', (t) => {
  const m = mount();
  t.after(() => m.dom.window.close());
  const appRoot = m.document.getElementById('app-root');
  appRoot.inert = false;
  const body = m.document.createElement('section');
  body.id = 'app-chat';
  body.appendChild(m.document.createElement('textarea'));
  appRoot.appendChild(body);
  const toggles = [];
  const fresh = [];
  const hosts = [];
  m.window.addEventListener(CHAT_TOGGLE_EVENT, (event) => toggles.push(event.detail));
  m.window.addEventListener('shinyhub:chat:new', (event) => fresh.push(event.detail));
  m.window.addEventListener(CHAT_HOST_EVENT, (event) => hosts.push(event.detail));
  m.window.dispatchEvent(new m.window.CustomEvent(CHAT_CAPABILITIES_EVENT, {
    detail: { version: 1, enabled: true, panel: body, title: 'Dashboard assistant' },
  }));
  assert.equal(m.host().querySelector('#app-chat'), body);
  assert.equal(body.slot, 'shinyhub-chat-content');
  assert.equal(m.q('.chat-panel-title').textContent, 'Dashboard assistant');
  assert.equal(m.root().classList.contains('chat-native'), true);
  assert.equal(hosts.at(-1).native, true);
  m.q('button.chat-trigger').click();
  assert.equal(toggles.length, 1);
  m.window.dispatchEvent(new m.window.CustomEvent(CHAT_STATE_EVENT, {
    detail: { version: 1, open: true },
  }));
  assert.equal(m.root().classList.contains('chat-open'), true);
  assert.equal(appRoot.inert, true);
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:chat:busy', {
    detail: { version: 1, busy: true },
  }));
  assert.equal(m.q('.chat-panel-action[aria-label="Start a new conversation"]').disabled, true);
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:chat:busy', {
    detail: { version: 1, busy: false },
  }));
  m.q('.chat-panel-action[aria-label="Start a new conversation"]').click();
  assert.equal(fresh.length, 1);
  m.q('.chat-panel-close').click();
  assert.equal(toggles.length, 2);
  m.window.dispatchEvent(new m.window.CustomEvent(CHAT_STATE_EVENT, {
    detail: { version: 1, open: false, focus: true },
  }));
  assert.equal(appRoot.inert, false);
  assert.equal(m.focused(), m.q('button.chat-trigger'));
  assert.equal(m.jsdomErrors.length, 0);
});

test('the Shiny helper uses the toolbar entry and restores focus after chat closes', (t) => {
  const m = mount();
  t.after(() => m.dom.window.close());
  const handlers = new Map();
  const inputs = [];
  m.window.Shiny = {
    addCustomMessageHandler: (name, handler) => handlers.set(name, handler),
    setInputValue: (name, value) => inputs.push({ name, value }),
  };
  m.window.matchMedia = () => ({ matches: false });
  m.window.eval(chatSource);
  const launcher = m.document.querySelector('.sh-agent-launcher');
  const chat = m.document.querySelector('.sh-agent-panel');
  const ask = m.q('button.chat-trigger');
  assert.equal(launcher.hidden, true);
  handlers.get('shinyhub-agent-chat-capabilities')({ version: 1, enabled: true, session: 'viewer-1' });
  assert.equal(m.root().classList.contains('chat-ready'), true);
  assert.equal(chat.parentElement, m.host(), 'the helper conversation is slotted into native chrome');
  assert.equal(m.root().classList.contains('chat-native'), true);
  assert.equal(launcher.hidden, true, 'the toolbar replaces the separate launcher');
  ask.click();
  assert.equal(chat.hidden, false);
  assert.equal(ask.getAttribute('aria-expanded'), 'true');
  m.q('.chat-panel-action[aria-label="Start a new conversation"]').click();
  assert.equal(inputs.at(-1).value.action, 'reset');
  m.q('.chat-panel-close').click();
  assert.equal(chat.hidden, true);
  assert.equal(ask.getAttribute('aria-expanded'), 'false');
  assert.equal(m.focused(), ask);
  m.closeBtn().click();
  assert.equal(launcher.hidden, false, 'hiding the toolbar restores the app launcher');
  assert.equal(m.jsdomErrors.length, 0);
});

test('offers an explicit switch when a different generation is active', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();

  assert.ok(m.root().classList.contains('version-ready'));
  assert.equal(m.q('button.version-trigger'), null, 'version readiness must not add another toolbar button');
  assert.equal(m.q('.current-action').textContent, 'Update ready');
  assert.match(m.openBtn().getAttribute('aria-label'), /different version ready/);
  await m.open();
  assert.equal(m.q('.version-notice').hidden, false);
  assert.equal(m.q('.version-title').textContent, 'A different app version is ready');
  assert.match(m.q('.version-copy').textContent, /Keep working here/);
  assert.match(m.q('.version-consequence').textContent, /Other open tabs are not reloaded/);
  assert.equal(
    m.q('button.version-switch').getAttribute('aria-describedby'),
    m.q('.version-consequence').id,
  );
  assert.equal(m.focused(), m.q('.version-notice'), 'opening must not arm a reload');

  m.q('button.version-switch').click();
  await flush();
  const request = m.fetches.find((entry) => entry.url === SWITCH_URL);
  assert.equal(request.opts.method, 'POST');
  assert.equal(request.opts.headers['X-ShinyHub-Version-Switch'], '1');
});

test('the current generation never raises a version notice', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'same-generation',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'same-generation' },
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();

  assert.equal(m.root().classList.contains('version-ready'), false);
  assert.equal(m.q('.current-action').textContent, 'Switch app');
  assert.equal(m.q('.version-notice').hidden, true);
  assert.doesNotMatch(m.openBtn().getAttribute('aria-label'), /different version ready/);
});

test('a failed version switch remains retryable and restores focus', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
    switchStatus: 503,
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();
  m.openBtn().focus();
  await m.open();
  m.q('button.version-switch').click();
  await flush();
  await flush();

  assert.ok(m.root().classList.contains('version-error'));
  assert.equal(m.q('button.version-switch').disabled, false);
  assert.equal(m.q('button.version-switch').textContent, 'Switch and reload');
  assert.equal(m.focused(), m.q('button.version-switch'));
  assert.equal(m.q('.version-notice').hasAttribute('aria-busy'), false);
  assert.equal(m.panel().hasAttribute('aria-busy'), false);
  assert.equal(m.jsdomErrors.filter((message) => /navigation/i.test(message)).length, 0);
});

test('a stalled version switch times out into a retryable, dismissible state', async (t) => {
  const m = mount({
    payload: { apps: [app('demo'), app('lab')] },
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
    deferSwitch: true,
    captureTimers: true,
  });
  t.after(() => m.dom.window.close());
  m.window.sessionStorage.setItem('shinyhub-app-nav:recent:', '["lab"]');
  await flush();
  await flush();
  m.openBtn().focus();
  await m.open();
  m.q('button.version-switch').click();

  assert.ok(m.q('.previous').hidden);
  assert.ok(m.q('.views').inert);
  assert.ok(m.q('.list').inert);
  const request = m.fetches.find((entry) => entry.url === SWITCH_URL);
  const deadline = m.timerRecords.find((timer) => timer.delay === 12000);
  assert.ok(deadline, 'the switch request has no bounded deadline');
  deadline.fn();
  await flush();
  await flush();

  assert.equal(request.opts.signal.aborted, true);
  assert.equal(m.q('.previous').hidden, false);
  assert.equal(m.q('.views').inert, false);
  assert.equal(m.q('.list').inert, false);
  assert.equal(m.root().classList.contains('version-switching'), false);
  assert.ok(m.root().classList.contains('version-error'));
  assert.equal(m.q('button.version-switch').disabled, false);
  assert.equal(m.q('button.version-later').disabled, false);
  assert.equal(m.panel().hasAttribute('aria-busy'), false);
  assert.equal(m.focused(), m.q('button.version-switch'));
  m.q('button.version-later').click();
  assert.equal(m.root().classList.contains('open'), false);
});

test('version polling permits only one in-flight request', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
    deferred: true,
  });
  t.after(() => m.dom.window.close());
  await flush();
  m.document.dispatchEvent(new m.window.Event('visibilitychange'));
  m.window.dispatchEvent(new m.window.Event('pageshow'));
  await flush();

  assert.equal(m.fetches.filter((entry) => entry.url === VERSION_URL).length, 1);
  await m.settle();
  assert.ok(m.root().classList.contains('version-ready'));
});

test('a stalled version poll aborts and retries without erasing known state', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    deferred: true,
    captureTimers: true,
  });
  t.after(() => m.dom.window.close());
  await flush();

  const request = m.fetches.find((entry) => entry.url === VERSION_URL);
  const deadline = m.timerRecords.find((timer) => timer.delay === 10000);
  assert.ok(deadline, 'the version poll has no bounded deadline');
  deadline.fn();
  await flush();

  assert.equal(request.opts.signal.aborted, true);
  assert.equal(m.root().classList.contains('version-ready'), false);
  assert.ok(
    m.timerRecords.some((timer) => timer.delay >= 30000 && timer.delay < 33000),
    'a timed-out poll did not enter backoff',
  );
});

test('a malformed version response preserves the last trustworthy ready state', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayloads: [
      { active_generation: 'active-new' },
      {},
    ],
    captureTimers: true,
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();
  assert.ok(m.root().classList.contains('version-ready'));

  const nextPoll = m.timerRecords.find((timer) => timer.delay >= 15000 && timer.delay < 18000);
  nextPoll.fn();
  await flush();
  await flush();

  assert.ok(m.root().classList.contains('version-ready'));
  assert.equal(m.q('.current-action').textContent, 'Update ready');
  assert.ok(m.timerRecords.some((timer) => timer.delay >= 30000 && timer.delay < 33000));
});

test('an unchanged version poll does not repeatedly expand the compact mobile bar', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
    compactImmediately: true,
    captureTimers: true,
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();
  await new Promise((resolve) => m.window.setTimeout(resolve, 5));
  assert.ok(m.root().classList.contains('compact'));

  const nextPoll = m.timerRecords.find((timer) => timer.delay >= 15000 && timer.delay < 18000);
  nextPoll.fn();
  await flush();
  await flush();

  assert.ok(m.root().classList.contains('compact'));
});

test('a dismissed switcher still exposes the version indicator on its restore tab', async (t) => {
  const m = mount({
    dismissed: true,
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();

  assert.ok(m.root().classList.contains('dismissed'));
  assert.ok(m.root().classList.contains('version-ready'));
  assert.match(m.restoreBtn().getAttribute('aria-label'), /different app version is ready/);
});

test('hidden and restored pages cancel stale version polls before accepting a fresh result', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayloads: [
      { active_generation: 'served-old' },
      { active_generation: 'active-new' },
    ],
    deferred: true,
  });
  t.after(() => m.dom.window.close());
  await flush();
  const first = m.fetches.find((entry) => entry.url === VERSION_URL);

  Object.defineProperty(m.document, 'hidden', { configurable: true, value: true });
  m.document.dispatchEvent(new m.window.Event('visibilitychange'));
  assert.equal(first.opts.signal.aborted, true);
  Object.defineProperty(m.document, 'hidden', { configurable: true, value: false });
  m.window.dispatchEvent(new m.window.Event('pageshow'));
  await flush();
  assert.equal(m.fetches.filter((entry) => entry.url === VERSION_URL).length, 2);

  await m.resolveFetch(1);
  assert.ok(m.root().classList.contains('version-ready'));
  await m.resolveFetch(0);
  assert.ok(m.root().classList.contains('version-ready'), 'stale first response cleared the fresh notice');
});

test('failed version polls back off exponentially within bounded jitter', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    fail: true,
    captureTimers: true,
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();
  let polls = m.timerRecords.filter((timer) => timer.delay >= 30000);
  assert.ok(polls[0].delay >= 30000 && polls[0].delay < 33000);

  polls[0].fn();
  await flush();
  await flush();
  polls = m.timerRecords.filter((timer) => timer.delay >= 30000);
  assert.ok(polls[1].delay >= 60000 && polls[1].delay < 63000);
});

test('a successful version switch announces the transition and does not enter retry state', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();
  await m.open();
  m.q('button.version-switch').click();
  await flush();
  await flush();

  assert.equal(m.root().classList.contains('version-error'), false);
  assert.match(m.q('.announcer').textContent, /Switching to the ready app version/);
  assert.equal(
    m.jsdomErrors.filter((message) => /Not implemented: navigation/i.test(message)).length,
    1,
    'a successful switch did not request exactly one page reload',
  );
});

test('Later closes the app list, restores focus, and keeps the integrated update status', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();
  m.openBtn().focus();
  await m.open();

  m.q('button.version-later').click();

  assert.equal(m.root().classList.contains('open'), false);
  assert.equal(m.focused(), m.openBtn());
  assert.equal(m.q('.current-action').textContent, 'Update ready');
});

test('bookmarking and a ready version share one bar without adding a version button', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
  });
  t.after(() => m.dom.window.close());
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
    },
  }));
  await flush();
  await flush();

  assert.ok(m.root().classList.contains('bookmark-ready'));
  assert.ok(m.root().classList.contains('version-ready'));
  assert.equal(m.q('button.version-trigger'), null);
  assert.equal(
    m.qa('.bar > button:not(.session-trigger):not(.chat-trigger)').length,
    4,
    'move, switch, bookmark, and close are the only active-mode bar controls',
  );
  assert.equal(m.q('.current-action').textContent, 'Update ready');

  await m.open();
  assert.equal(m.q('.version-notice').hidden, false);
  m.q('button.bookmark-trigger').click();
  assert.ok(m.root().classList.contains('bookmark-open'));
  assert.equal(m.root().classList.contains('open'), false);
});

test('bookmarking stays absent until an app publishes supported fields', () => {
  const m = mount();
  const trigger = m.q('button.bookmark-trigger');

  assert.equal(m.root().classList.contains('bookmark-ready'), false);
  assert.equal(trigger.getAttribute('aria-expanded'), 'false');

  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
    },
  }));

  assert.ok(m.root().classList.contains('bookmark-ready'));
  assert.equal(trigger.getAttribute('aria-label'), 'Link to this view');
});

test('the view-link panel names every registered value before copying', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [
        { id: 'region', label: 'Region', value: 'Europe' },
        { id: 'year', label: 'Reporting year', value: '2026' },
      ],
    },
  }));

  m.q('button.bookmark-trigger').click();

  assert.ok(m.root().classList.contains('bookmark-open'));
  assert.equal(m.q('.bookmark-title').textContent, 'Link to this view');
  assert.equal(m.q('.bookmark-subtitle').textContent, 'Reopens the app with these values');
  assert.equal(m.q('.bookmark-scope-title').textContent, 'All 2 values included');
  assert.equal(m.q('.bookmark-scope-detail').textContent, 'Choose which values should follow the link.');
  assert.deepEqual(m.qa('.bookmark-field-label').map((node) => node.textContent), ['Region', 'Reporting year']);
  assert.deepEqual(m.qa('.bookmark-field-value').map((node) => node.textContent), ['Europe', '2026']);
  assert.equal(m.qa('.bookmark-check').length, 0);
  assert.equal(m.q('.bookmark-access-note').textContent, 'App access rules still apply to anyone opening the link.');
  assert.equal(m.qa('button.bookmark-primary').length, 1);
  assert.equal(m.qa('.bookmark-primary-copy-icon').length, 1);
  assert.equal(m.qa('button.bookmark-secondary').length, 0);
});

test('the copy action confirms success with a check icon', async () => {
  const m = mount();
  const requests = [];
  Object.defineProperty(m.window.navigator, 'clipboard', {
    configurable: true,
    value: { writeText: () => Promise.resolve() },
  });
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
    },
  }));

  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_RESULT_EVENT, {
    detail: {
      version: 1,
      requestId: requests[0].requestId,
      url: 'https://hub.test/app/demo/?_inputs_=ok',
    },
  }));
  await flush();

  assert.equal(m.q('button.bookmark-primary').textContent, 'Copied');
  assert.equal(m.qa('.bookmark-primary-copy-icon').length, 0);
  assert.equal(m.qa('.bookmark-primary-check-icon').length, 1);
  m.dom.window.close();
});

test('URL sync failure is visible, actionable, accessible, and clears after recovery', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
    },
  }));
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_SYNC_STATUS_EVENT, {
    detail: { version: 1, state: 'error', code: 'serialization_failed' },
  }));

  const trigger = m.q('button.bookmark-trigger');
  assert.ok(m.root().classList.contains('bookmark-sync-error'));
  assert.match(trigger.getAttribute('aria-label'), /latest filters are not saved/i);
  assert.match(trigger.title, /not saved/i);
  trigger.click();
  assert.equal(m.q('.bookmark-sync-warning').hidden, false);
  assert.match(m.q('.bookmark-sync-warning').textContent, /Use Copy link/);
  assert.match(m.q('.bookmark-panel').getAttribute('aria-describedby'), /bookmark-sync-warning/);

  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_SYNC_STATUS_EVENT, {
    detail: { version: 1, state: 'saved' },
  }));
  assert.equal(m.root().classList.contains('bookmark-sync-error'), false);
  assert.equal(m.q('.bookmark-sync-warning').hidden, true);
  assert.equal(trigger.getAttribute('aria-label'), 'Link to this view');
});

test('a legal field ID named constructor remains visible and selectable', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'constructor', label: 'Constructor', value: 'A' }],
    },
  }));

  assert.ok(m.root().classList.contains('bookmark-ready'));
  m.q('button.bookmark-trigger').click();
  assert.equal(m.q('.bookmark-field-label').textContent, 'Constructor');
});

test('the view-link copy action stays outside the scrolling value list', () => {
  const m = mount();
  const fields = Array.from({ length: 50 }, (_, index) => ({
    id: `filter-${index}`,
    label: `Filter ${index + 1}`,
    value: `Value ${index + 1}`,
  }));
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: { version: 1, store: 'url', fields },
  }));

  m.q('button.bookmark-trigger').click();

  const panel = m.q('.bookmark-panel');
  const body = m.q('.bookmark-body');
  const actions = m.q('.bookmark-actions');
  assert.equal(m.qa('.bookmark-field').length, 50);
  assert.equal(actions.parentElement, panel);
  assert.equal(actions.previousElementSibling, body);
  assert.equal(body.contains(m.q('button.bookmark-primary')), false);
  assert.equal(body.contains(m.q('.bookmark-error')), false);
  assert.equal(body.contains(m.q('.bookmark-url')), false);
  assert.equal(m.q('.bookmark-feedback').parentElement, actions);
  assert.equal(m.q('.bookmark-feedback').hidden, true);
  assert.equal(m.q('.bookmark-error').parentElement, m.q('.bookmark-feedback'));
  assert.equal(m.q('.bookmark-url').parentElement, m.q('.bookmark-feedback'));
  const styles = source;
  assert.match(styles, /--bookmark-viewport-gap: 72px; --bookmark-head-height: 60px/);
  assert.match(styles, /\.bookmark-actions \{[^}]*max-height: calc\(100dvh - var\(--bookmark-viewport-gap\) - var\(--bookmark-head-height\)\)/);
  assert.match(styles, /\.bookmark-feedback \{[^}]*overflow-y: auto/);
  assert.match(styles, /\.bookmark-primary \{[^}]*flex: none/);
  assert.match(styles, /max-width: none; max-height: calc\(100vh - var\(--bookmark-viewport-gap\)\); max-height: calc\(100dvh - var\(--bookmark-viewport-gap\)\); transform/);
  assert.match(styles, /\.bookmark-feedback \{ max-height: min\(96px, 26vh\); max-height: min\(96px, 26dvh\); \}/);
});

test('creating a view link exposes a programmatic pending state', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
    },
  }));

  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();

  const primary = m.q('button.bookmark-primary');
  assert.equal(primary.disabled, true);
  assert.equal(primary.getAttribute('aria-busy'), 'true');
  assert.equal(primary.textContent, 'Creating link…');
  assert.equal(m.q('.announcer').textContent, 'Creating view link');
  m.dom.window.close();
});

test('a long-list creation error stays beside the fixed copy action', () => {
  const m = mount();
  const requests = [];
  const fields = Array.from({ length: 50 }, (_, index) => ({
    id: `filter-${index}`,
    label: `Filter ${index + 1}`,
    value: `Value ${index + 1}`,
  }));
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: { version: 1, store: 'url', fields },
  }));

  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_ERROR_EVENT, {
    detail: {
      version: 1,
      requestId: requests[0].requestId,
      message: 'The app could not save these values. Try again.',
    },
  }));

  const actions = m.q('.bookmark-actions');
  const feedback = m.q('.bookmark-feedback');
  const error = m.q('.bookmark-error');
  assert.equal(feedback.parentElement, actions);
  assert.equal(feedback.hidden, false);
  assert.equal(error.parentElement, feedback);
  assert.ok(error.classList.contains('visible'));
  assert.equal(error.getAttribute('role'), 'alert');
  assert.equal(error.textContent, 'The app could not save these values. Try again.');
  assert.equal(m.q('button.bookmark-primary').getAttribute('aria-busy'), 'false');
  assert.equal(m.q('button.bookmark-primary').disabled, false);
  m.dom.window.close();
});

function rejectSelection(m, requestId, fields, message = 'The bookmarked view changed. Try again.') {
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_ERROR_EVENT, {
    detail: { version: 1, requestId, code: 'invalid_selection', message, fields },
  }));
}

// A settled view (syncReady) is the only one whose missing fields are gone:
// the adapter also leaves out a field whose place in the view is still settling.
function conditionalCapabilities(m, fields, extra = {}) {
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: { version: 1, store: 'url', fields, syncReady: true, ...extra },
  }));
}

const PERIOD = { id: 'period', label: 'Period', value: 'Custom' };
const DATES = { id: 'daterange', label: 'Date range', value: '2026-12-04 to 2026-12-05', requires: ['period'] };

test('a rejected selection names the field that changed by its label', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD, DATES]);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  rejectSelection(m, requests[0].requestId, ['daterange']);

  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range changed while the link was being created. Check the values and copy again.',
  );
  assert.equal(m.q('button.bookmark-primary').disabled, false);
  m.dom.window.close();
});

test('a rejected field that left the view is named and the notice survives the refresh', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD, DATES]);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  rejectSelection(m, requests[0].requestId, ['daterange']);
  // The adapter publishes the narrower view right after the rejection.
  conditionalCapabilities(m, [{ ...PERIOD, value: 'This week' }]);

  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range is no longer part of this view. Check the values and copy again.',
  );
  assert.ok(m.q('.bookmark-error').classList.contains('visible'));
  assert.deepEqual(
    [...m.qa('.bookmark-field-label')].map((node) => node.textContent),
    ['Period'],
  );

  m.q('button.bookmark-primary').click();
  assert.deepEqual([...requests[1].include], ['period']);
  assert.equal(m.q('.bookmark-error').textContent, '');
  // A refresh while the retry is in flight must not bring the old notice back.
  conditionalCapabilities(m, [{ ...PERIOD, value: 'This week' }]);
  assert.equal(m.q('.bookmark-error').textContent, '');
  m.dom.window.close();
});

test('several rejected fields are listed together', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD, DATES, { id: 'region', label: 'Region', value: 'EU' }]);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  rejectSelection(m, requests[0].requestId, ['region', 'daterange', 'period']);

  assert.equal(
    m.q('.bookmark-error').textContent,
    'Period, Date range and Region changed while the link was being created. Check the values and copy again.',
  );
  m.dom.window.close();
});

function openAndCopy(fields) {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, fields);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  return { m, requests };
}

function rejectLoading(m, requestId, fields) {
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_ERROR_EVENT, {
    detail: {
      version: 1, requestId, code: 'invalid_selection',
      message: 'The bookmarked view is still loading.', fields, reason: 'loading',
    },
  }));
}

test('a field that was still loading is said to be loading, not changed', () => {
  const { m, requests } = openAndCopy([PERIOD, DATES]);
  rejectLoading(m, requests[0].requestId, ['daterange']);
  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range was still loading. Copy the link again in a moment.',
  );
  // Once loaded the past tense still reads true, so the notice stays.
  conditionalCapabilities(m, [PERIOD, { ...DATES, value: '2026-12-06 to 2026-12-07' }]);
  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range was still loading. Copy the link again in a moment.',
  );
  m.dom.window.close();
});

test('a loading field the view then drops is said to be gone', () => {
  const { m, requests } = openAndCopy([PERIOD, DATES]);
  rejectLoading(m, requests[0].requestId, ['daterange']);
  conditionalCapabilities(m, [PERIOD]);
  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range is no longer part of this view. Check the values and copy again.',
  );
  m.dom.window.close();
});

test('a field missing from a view that is still settling is not called gone', () => {
  const { m, requests } = openAndCopy([PERIOD, DATES]);
  rejectLoading(m, requests[0].requestId, ['daterange']);
  conditionalCapabilities(m, [PERIOD], { syncReady: false });
  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range was still loading. Copy the link again in a moment.',
  );
  conditionalCapabilities(m, [PERIOD]);
  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range is no longer part of this view. Check the values and copy again.',
  );
  m.dom.window.close();

  const changed = openAndCopy([PERIOD, DATES]);
  rejectSelection(changed.m, changed.requests[0].requestId, ['daterange']);
  conditionalCapabilities(changed.m, [PERIOD], { syncReady: false });
  assert.equal(
    changed.m.q('.bookmark-error').textContent,
    'Date range changed while the link was being created. Check the values and copy again.',
  );
  changed.m.dom.window.close();
});

test('a rejection from an earlier app session is dropped when the session changes', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD, DATES], { session: 'first' });
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  rejectSelection(m, requests[0].requestId, ['daterange']);
  conditionalCapabilities(m, [PERIOD, DATES], { session: 'first' });
  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range changed while the link was being created. Check the values and copy again.',
  );
  conditionalCapabilities(m, [PERIOD], { session: 'second' });
  assert.equal(m.q('.bookmark-error').textContent, '');
  assert.ok(!m.q('.bookmark-error').classList.contains('visible'));
  m.dom.window.close();
});

test('a loading rejection for a field the visitor never saw has its own wording', () => {
  const { m, requests } = openAndCopy([PERIOD]);
  rejectLoading(m, requests[0].requestId, ['daterange']);
  assert.equal(
    m.q('.bookmark-error').textContent,
    'This view was still loading. Copy the link again.',
  );
  // Still true once the field has loaded.
  conditionalCapabilities(m, [PERIOD, DATES]);
  assert.equal(
    m.q('.bookmark-error').textContent,
    'This view was still loading. Copy the link again.',
  );
  m.dom.window.close();
});

test('a mixed rejection names every field with what happened to it', () => {
  const region = { id: 'region', label: 'Region', value: 'EU' };
  const { m, requests } = openAndCopy([PERIOD, DATES, region]);
  rejectSelection(m, requests[0].requestId, ['daterange', 'period', 'region']);
  conditionalCapabilities(m, [PERIOD]);
  assert.equal(
    m.q('.bookmark-error').textContent,
    'Date range and Region are no longer part of this view. ' +
      'Period changed while the link was being created. Check the values and copy again.',
  );
  m.dom.window.close();
});

test('a rejection without known field labels keeps the app message', () => {
  for (const fields of [undefined, [], ['never-shown'], 'daterange', [42]]) {
    const m = mount();
    const requests = [];
    m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
    conditionalCapabilities(m, [PERIOD, DATES]);
    m.q('button.bookmark-trigger').click();
    m.q('button.bookmark-primary').click();
    rejectSelection(m, requests[0].requestId, fields, 'The bookmarked view changed. Try again.');
    assert.equal(
      m.q('.bookmark-error').textContent,
      'The bookmarked view changed. Try again.',
      JSON.stringify(fields),
    );
    // An ordinary error is not kept across a refresh: the refreshed view may already fix it.
    conditionalCapabilities(m, [PERIOD]);
    assert.equal(m.q('.bookmark-error').textContent, '', JSON.stringify(fields));
    m.dom.window.close();
  }
});

test('a field rejection only applies to invalid_selection errors', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD, DATES]);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_ERROR_EVENT, {
    detail: {
      version: 1, requestId: requests[0].requestId, code: 'busy',
      message: 'The app is busy. Try again.', fields: ['daterange'],
    },
  }));
  assert.equal(m.q('.bookmark-error').textContent, 'The app is busy. Try again.');
  m.dom.window.close();
});

test('closing the dialog drops a field rejection notice', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD, DATES]);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  rejectSelection(m, requests[0].requestId, ['daterange']);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-trigger').click();
  assert.equal(m.q('.bookmark-error').textContent, '');
  conditionalCapabilities(m, [PERIOD]);
  assert.equal(m.q('.bookmark-error').textContent, '');
  m.dom.window.close();
});

test('a late clipboard result from an abandoned copy does not finish the next one', async () => {
  const m = mount();
  const requests = [];
  const writes = [];
  Object.defineProperty(m.window.navigator, 'clipboard', {
    configurable: true,
    value: {
      writeText: (url) => new Promise((resolve) => writes.push({ url, resolve })),
    },
  });
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD]);
  const result = (requestId, url) => m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_RESULT_EVENT, {
    detail: { version: 1, requestId, url },
  }));

  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  result(requests[0].requestId, 'https://hub.test/app/demo/?first');
  // Closing abandons the copy while the clipboard still has not answered.
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  assert.equal(requests.length, 2);
  assert.equal(m.q('button.bookmark-primary').getAttribute('aria-busy'), 'true');

  writes[0].resolve();
  await flush();
  assert.equal(m.q('button.bookmark-primary').getAttribute('aria-busy'), 'true');
  assert.notEqual(m.q('button.bookmark-primary').textContent, 'Copied');

  result(requests[1].requestId, 'https://hub.test/app/demo/?second');
  assert.equal(writes.length, 2);
  assert.equal(writes[1].url, 'https://hub.test/app/demo/?second');
  writes[1].resolve();
  await flush();
  assert.equal(m.q('button.bookmark-primary').textContent, 'Copied');
  m.dom.window.close();
});

test('a late clipboard refusal from an abandoned copy does not fail the next one', async () => {
  const m = mount();
  const requests = [];
  const writes = [];
  Object.defineProperty(m.window.navigator, 'clipboard', {
    configurable: true,
    value: { writeText: () => new Promise((resolve, reject) => writes.push(reject)) },
  });
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  conditionalCapabilities(m, [PERIOD]);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_RESULT_EVENT, {
    detail: { version: 1, requestId: requests[0].requestId, url: 'https://hub.test/app/demo/?first' },
  }));
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();

  writes[0](new Error('blocked'));
  await flush();
  assert.equal(m.q('button.bookmark-primary').getAttribute('aria-busy'), 'true');
  assert.equal(m.q('.bookmark-error').textContent, '');
  assert.equal(m.q('.bookmark-url').value, '');
  m.dom.window.close();
});

test('a blocked clipboard keeps the ready link in the fixed action area', async () => {
  const m = mount();
  const requests = [];
  Object.defineProperty(m.window.navigator, 'clipboard', {
    configurable: true,
    value: { writeText: () => Promise.reject(new Error('blocked')) },
  });
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
    },
  }));

  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-primary').click();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_RESULT_EVENT, {
    detail: {
      version: 1,
      requestId: requests[0].requestId,
      url: 'https://hub.test/app/demo/?_inputs_=ok',
    },
  }));
  await flush();

  const actions = m.q('.bookmark-actions');
  const feedback = m.q('.bookmark-feedback');
  const url = m.q('.bookmark-url');
  assert.equal(feedback.parentElement, actions);
  assert.equal(feedback.hidden, false);
  assert.equal(m.q('.bookmark-error').parentElement, feedback);
  assert.ok(m.q('.bookmark-error').classList.contains('visible'));
  assert.equal(url.parentElement, feedback);
  assert.ok(url.classList.contains('visible'));
  assert.equal(url.value, 'https://hub.test/app/demo/?_inputs_=ok');
  assert.equal(m.focused(), url);
  m.dom.window.close();
});

test('a stale bookmark becomes an explicit adjusted-view receipt with a fresh-link action', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [
        { id: 'region', label: 'Region', value: 'Americas' },
        { id: 'product', label: 'Product', value: 'Planning' },
      ],
      adjustments: [
        {
          kind: 'migrated',
          label: 'Product',
          previous: 'Legacy planning',
          current: 'Planning',
        },
        {
          kind: 'renamed',
          label: 'Region',
          sourceLabel: 'Territory',
          previous: 'Americas',
          current: 'Americas',
        },
        {
          kind: 'removed',
          label: 'Market segment',
          previous: 'Enterprise',
          current: 'Ignored',
        },
        {
          kind: 'fallback',
          label: 'Forecast model',
          previous: 'Legacy v1',
          current: 'Standard',
        },
      ],
    },
  }));

  const trigger = m.q('button.bookmark-trigger');
  assert.ok(m.root().classList.contains('bookmark-adjusted'));
  assert.equal(trigger.getAttribute('aria-label'), 'Link to this view, opened with 4 changes');
  trigger.click();

  assert.equal(m.q('.bookmark-notice').hidden, false);
  assert.equal(m.q('.bookmark-notice-title').textContent, 'Opened with 4 changes');
  assert.equal(m.q('.bookmark-notice-copy').textContent, 'The app used the closest values it supports now.');
  assert.deepEqual(
    m.qa('.bookmark-adjustment-label').map((node) => node.textContent),
    ['Product', 'Territory is now Region', 'Market segment', 'Forecast model'],
  );
  assert.deepEqual(
    m.qa('.bookmark-adjustment-kind').map((node) => node.textContent),
    ['Updated', 'Renamed', 'Removed', 'No longer available'],
  );
  assert.deepEqual(
    m.qa('.bookmark-adjustment-value').map((node) => node.textContent),
    [
      'Saved: Legacy planning\nOpened: Planning',
      'Saved: Americas\nOpened: Americas',
      'Saved: Enterprise\nOpened: No longer used',
      'Saved: Legacy v1\nOpened: Standard',
    ],
  );
  assert.match(m.q('.bookmark-panel').getAttribute('aria-describedby'), /bookmark-notice/);
  assert.equal(m.q('button.bookmark-primary').textContent, 'Copy link to current view');
});

test('malformed adjustment records are ignored without hiding bookmarking', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
      adjustments: [
        { kind: 'future-kind', label: 'Unsafe', previous: '<b>old</b>' },
        null,
      ],
    },
  }));

  assert.ok(m.root().classList.contains('bookmark-ready'));
  assert.equal(m.root().classList.contains('bookmark-adjusted'), false);
  m.q('button.bookmark-trigger').click();
  assert.equal(m.q('.bookmark-notice').hidden, true);
  assert.equal(m.q('button.bookmark-primary').textContent, 'Copy link');
});

test('an unknown bookmark setting shows its safely-rendered name and saved value', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
      adjustments: [
        {
          kind: 'unknown',
          label: '<img src=x onerror=alert(1)>',
          previous: '<script>saved value</script>',
          current: 'Ignored',
        },
      ],
    },
  }));

  m.q('button.bookmark-trigger').click();

  assert.equal(m.q('.bookmark-notice').hidden, false);
  assert.equal(m.q('.bookmark-adjustment-label').textContent, '<img src=x onerror=alert(1)>');
  assert.equal(
    m.q('.bookmark-adjustment-value').textContent,
    'Saved: <script>saved value</script>\nOpened: Ignored',
  );
  assert.equal(m.q('.bookmark-adjustment-kind').textContent, 'Not recognized');
  assert.equal(m.qa('.bookmark-adjustments img').length, 0);
  assert.equal(m.qa('.bookmark-adjustments script').length, 0);
  assert.equal(m.q('button.bookmark-primary').textContent, 'Copy link to current view');
});

test('additional unknown settings collapse into an honest overflow row', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
      adjustments: [
        { kind: 'unknown', label: 'mystery', previous: 'saved', current: 'Ignored' },
        {
          kind: 'unknown_summary',
          label: '3 more unrecognized saved settings',
          current: 'Ignored for safety',
        },
      ],
    },
  }));

  m.q('button.bookmark-trigger').click();

  assert.deepEqual(
    m.qa('.bookmark-adjustment-value').map((node) => node.textContent),
    ['Saved: saved\nOpened: Ignored', 'Opened: Ignored for safety'],
  );
  assert.deepEqual(
    m.qa('.bookmark-adjustment-kind').map((node) => node.textContent),
    ['Not recognized', 'Ignored'],
  );
});

test('changing link values begins with everything selected and never submits an empty selection', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [
        { id: 'region', label: 'Region', value: 'Europe' },
        { id: 'year', label: 'Year', value: '2026' },
      ],
    },
  }));
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-change').click();

  const checks = m.qa('.bookmark-check');
  assert.deepEqual(checks.map((node) => node.checked), [true, true]);
  assert.equal(m.q('button.bookmark-change').textContent, 'Done');
  assert.equal(m.q('button.bookmark-change').getAttribute('aria-expanded'), 'true');
  checks[1].click();
  assert.equal(m.q('.bookmark-scope-title').textContent, '1 of 2 values included');
  m.q('button.bookmark-change').click();
  assert.equal(m.q('button.bookmark-change').textContent, 'Change');
  assert.equal(m.q('button.bookmark-change').getAttribute('aria-expanded'), 'false');
  assert.equal(m.qa('.bookmark-check').length, 0);
  assert.equal(m.q('.bookmark-scope-title').textContent, '1 of 2 values included');
  m.q('button.bookmark-primary').click();
  assert.equal(requests.length, 1);
  assert.deepEqual(Array.from(requests[0].include), ['region']);

  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_RESULT_EVENT, {
    detail: { version: 1, requestId: requests[0].requestId, url: 'https://hub.test/app/demo/?_inputs_=ok' },
  }));
});

test('conditional link values are selected with their required fields', () => {
  const m = mount();
  const requests = [];
  m.window.addEventListener(BOOKMARK_CREATE_EVENT, (event) => requests.push(event.detail));
  const publish = (fields) => m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: { version: 1, store: 'url', fields },
  }));
  const period = { id: 'period', label: 'Period', value: 'Custom' };
  const dates = { id: 'daterange', label: 'Date Range', value: 'Dec 1 to 5', requires: ['period'] };
  publish([period, dates]);
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-change').click();
  const readChecks = () => m.qa('.bookmark-check').map((check) => check.checked);
  assert.equal(m.q('.bookmark-field-dependency').textContent, 'Requires Period');
  m.q('[data-bookmark-id="period"]').click();
  assert.deepEqual(readChecks(), [false, false]);
  assert.equal(m.q('button.bookmark-primary').disabled, true);
  m.q('[data-bookmark-id="daterange"]').click();
  assert.deepEqual(readChecks(), [true, true]);
  m.q('button.bookmark-primary').click();
  assert.deepEqual(Array.from(requests[0].include), ['period', 'daterange']);
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_ERROR_EVENT, {
    detail: { version: 1, requestId: requests[0].requestId, message: 'Try again' },
  }));

  m.q('[data-bookmark-id="daterange"]').focus();
  publish([{ ...period, value: 'This week' }]);
  assert.equal(m.q('[data-bookmark-id="daterange"]'), null);
  assert.equal(m.q('.bookmark-field-dependency'), null);
  assert.equal(m.q('.bookmark-scope-title').textContent, '1 value included');
  m.q('button.bookmark-primary').click();
  assert.deepEqual(Array.from(requests[1].include), ['period']);
});

test('the bookmark dialog rejects dependency chains', () => {
  const m = mount();
  const publish = (fields) => m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: { version: 1, store: 'url', fields },
  }));
  const period = { id: 'period', label: 'Period', value: 'Custom' };
  const dates = { id: 'daterange', label: 'Date range', value: 'Dec 1 to 5', requires: ['period'] };
  const timezone = { id: 'timezone', label: 'Time zone', value: 'UTC', requires: ['daterange'] };
  publish([period, dates, timezone]);
  assert.equal(m.root().classList.contains('bookmark-ready'), false);
  publish([period, dates]);
  assert.equal(m.root().classList.contains('bookmark-ready'), true);
});

test('deselecting every custom field disables the copy action', () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(BOOKMARK_CAPABILITIES_EVENT, {
    detail: {
      version: 1,
      store: 'url',
      fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
    },
  }));
  m.q('button.bookmark-trigger').click();
  m.q('button.bookmark-change').click();
  m.q('.bookmark-check').click();

  assert.equal(m.q('.bookmark-scope-title').textContent, '0 of 1 values included');
  assert.equal(m.q('button.bookmark-primary').disabled, true);
  const detail = m.q('.bookmark-scope-detail');
  assert.equal(detail.textContent, 'Select at least one value to copy a link.');
  assert.equal(m.q('button.bookmark-primary').getAttribute('aria-describedby'), detail.id);

  m.q('.bookmark-check').click();
  assert.equal(detail.textContent, "Unchecked values will use the app's defaults.");
  assert.equal(m.q('button.bookmark-primary').disabled, false);
});

test('an offline snapshot becomes a compact switcher status with explicit recovery actions', async () => {
  const m = mount();
  const status = new m.window.CustomEvent(SESSION_EVENT, {
    cancelable: true,
    detail: { state: 'snapshot', url: m.window.location.href, focus: true },
  });

  assert.equal(m.window.dispatchEvent(status), false, 'the visible switcher did not claim the snapshot');
  assert.equal(status.defaultPrevented, true);
  assert.ok(m.root().classList.contains('session-snapshot'));
  assert.equal(m.q('.current-action').textContent, 'Offline snapshot');
  assert.equal(m.q('button.session-trigger').getAttribute('aria-expanded'), 'false');
  assert.equal(m.focused(), m.q('button.session-trigger'), 'focus did not follow the recovered snapshot');

  m.q('button.session-trigger').click();
  assert.ok(m.root().classList.contains('session-open'));
  assert.equal(m.q('.session-panel').getAttribute('aria-hidden'), 'false');
  assert.equal(m.q('.session-title').textContent, 'Offline snapshot');
  assert.match(m.q('.session-copy').textContent, /out of date/);
  assert.equal(m.q('a.session-primary').href, m.window.location.href);
  assert.equal(m.q('a.session-primary').target, '_blank');
  assert.match(m.q('a.session-primary').rel, /noopener/);
  assert.equal(m.q('a.session-primary').textContent, 'Start in a new tab');
  assert.equal(m.q('button.session-restart').textContent, 'Start in this tab');
  assert.equal(m.focused(), m.q('a.session-primary'));
});

test('snapshot status closes with Escape and clears when the session reconnects', async () => {
  const m = mount();
  m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, {
    cancelable: true,
    detail: { state: 'snapshot', url: m.window.location.href },
  }));
  const trigger = m.q('button.session-trigger');
  trigger.click();

  m.root().dispatchEvent(
    new m.window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, composed: true })
  );
  assert.equal(m.root().classList.contains('session-open'), false);
  assert.equal(trigger.getAttribute('aria-expanded'), 'false');
  assert.equal(m.focused(), trigger);

  m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, {
    detail: { state: 'connected' },
  }));
  assert.equal(m.root().classList.contains('session-snapshot'), false);
  assert.equal(m.q('.current-action').textContent, 'Switch app');
});

test('an offline snapshot temporarily outranks a ready version without losing it', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();

  m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, {
    cancelable: true,
    detail: { state: 'snapshot', url: m.window.location.href },
  }));
  assert.equal(m.q('.current-action').textContent, 'Offline snapshot');
  assert.equal(m.q('.version-notice').hidden, true);
  assert.doesNotMatch(m.restoreBtn().getAttribute('aria-label'), /different app version/);

  m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, {
    detail: { state: 'connected' },
  }));
  assert.equal(m.q('.current-action').textContent, 'Update ready');
  assert.equal(m.q('.version-notice').hidden, false);
  assert.match(m.q('.announcer').textContent, /different app version is ready/);
});

test('snapshot recovery preempts a pending version switch without hiding focus', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
    deferSwitch: true,
  });
  t.after(() => m.dom.window.close());
  await flush();
  await flush();
  await m.open();
  m.q('button.version-switch').click();
  const request = m.fetches.find((entry) => entry.url === SWITCH_URL);

  m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, {
    cancelable: true,
    detail: { state: 'snapshot', url: m.window.location.href, focus: true },
  }));

  assert.equal(request.opts.signal.aborted, true);
  assert.equal(m.root().classList.contains('version-switching'), false);
  assert.equal(m.panel().hasAttribute('aria-busy'), false);
  assert.equal(m.q('.version-notice').hidden, true);
  assert.equal(m.focused(), m.q('button.session-trigger'));
  assert.equal(m.q('button.session-trigger').disabled, false);
});

test('page lifecycle events cannot restart version polling until a snapshot reconnects', async (t) => {
  const m = mount({
    attrs: {
      'data-served-generation': 'served-old',
      'data-version-url': VERSION_URL,
      'data-switch-url': SWITCH_URL,
    },
    versionPayload: { active_generation: 'active-new' },
    deferred: true,
  });
  t.after(() => m.dom.window.close());
  await flush();
  assert.equal(m.fetches.filter((entry) => entry.url === VERSION_URL).length, 1);

  m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, {
    cancelable: true,
    detail: { state: 'snapshot', url: m.window.location.href },
  }));
  m.document.dispatchEvent(new m.window.Event('visibilitychange'));
  m.window.dispatchEvent(new m.window.Event('pageshow'));
  await flush();
  assert.equal(
    m.fetches.filter((entry) => entry.url === VERSION_URL).length,
    1,
    'snapshot lifecycle events started a stale version poll',
  );

  m.window.dispatchEvent(new m.window.CustomEvent(SESSION_EVENT, {
    detail: { state: 'connected' },
  }));
  await flush();
  assert.equal(m.fetches.filter((entry) => entry.url === VERSION_URL).length, 2);
  await m.resolveFetch(1);
  assert.ok(m.root().classList.contains('version-ready'));
  await m.resolveFetch(0);
  assert.ok(m.root().classList.contains('version-ready'));
});

test('a dismissed switcher releases snapshot ownership and reclaims it when restored', () => {
  const m = mount({ dismissed: true });
  const owners = [];
  m.window.addEventListener(SESSION_OWNER_EVENT, (event) => owners.push(event.detail.owner));
  const status = new m.window.CustomEvent(SESSION_EVENT, {
    cancelable: true,
    detail: { state: 'snapshot', url: m.window.location.href },
  });

  assert.equal(m.window.dispatchEvent(status), true, 'a hidden switcher incorrectly suppressed the fallback');
  assert.equal(status.defaultPrevented, false);
  m.restoreBtn().click();
  assert.deepEqual(owners, ['switcher']);
  assert.ok(m.root().classList.contains('session-snapshot'));

  m.closeBtn().click();
  assert.deepEqual(owners, ['switcher', 'overlay']);
});

test('uses the friendly current name and keeps it stable while the app list loads', async () => {
  const m = mount({
    attrs: { 'data-current-name': 'Revenue forecast' },
    payload: { apps: [app('demo', { name: 'Revenue forecast' })] },
  });
  const initialLabel = m.q('.current-label').textContent;
  const initialAccessibleName = m.openBtn().getAttribute('aria-label');
  await m.open();

  assert.equal(initialLabel, 'Revenue forecast');
  assert.equal(m.q('.current-label').textContent, initialLabel);
  assert.equal(m.openBtn().getAttribute('aria-label'), initialAccessibleName);
  assert.match(initialAccessibleName, /current app Revenue forecast/);
});

test('falls back to a readable slug when no friendly current name is available', () => {
  const m = mount({ attrs: { 'data-current-name': null } });
  assert.equal(m.q('.current-label').textContent, 'Demo');
});

test('the placement menu offers four deliberate anchors and persists one choice across apps', async () => {
  const m = mount();
  m.moveBtn().click();

  assert.ok(m.root().classList.contains('placing'));
  assert.equal(m.moveBtn().getAttribute('aria-expanded'), 'true');
  const choices = m.qa('button.place-option');
  assert.deepEqual(choices.map((button) => button.getAttribute('data-position')), [
    'top-center', 'top-right', 'left-center', 'right-center',
  ]);

  m.q('button.place-option[data-position="right-center"]').click();
  await flush();
  assert.equal(m.root().getAttribute('data-position'), 'right-center');
  assert.equal(m.window.localStorage.getItem(POSITION_KEY), 'right-center');
  assert.equal(m.root().classList.contains('placing'), false);

  const next = mount({
    position: 'right-center',
    attrs: { 'data-current-slug': 'another-app' },
  });
  assert.equal(next.root().getAttribute('data-position'), 'right-center');
});

test('an old per-app placement is migrated to the hub-wide preference', () => {
  const m = mount({ legacyPosition: 'left-center' });

  assert.equal(m.root().getAttribute('data-position'), 'left-center');
  assert.equal(m.window.localStorage.getItem(POSITION_KEY), 'left-center');
});

test('dragging the handle previews anchors and snaps to the nearest one', async () => {
  const m = mount();
  const pointer = (type, x, y) => new m.window.MouseEvent(type, {
    bubbles: true, clientX: x, clientY: y, button: 0,
  });

  m.moveBtn().dispatchEvent(pointer('pointerdown', 512, 20));
  m.moveBtn().dispatchEvent(pointer('pointermove', 1000, 380));
  assert.ok(m.root().classList.contains('dragging'));
  assert.equal(m.q('.guide.nearest').getAttribute('data-position'), 'right-center');

  m.moveBtn().dispatchEvent(pointer('pointerup', 1000, 380));
  assert.equal(m.root().classList.contains('dragging'), false);
  assert.equal(m.root().getAttribute('data-position'), 'right-center');
  assert.equal(m.window.localStorage.getItem(POSITION_KEY), 'right-center');
});

test('Escape closes the placement menu and returns focus to its trigger', async () => {
  const m = mount();
  m.moveBtn().click();
  m.root().dispatchEvent(
    new m.window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, composed: true })
  );
  await flush();

  assert.equal(m.root().classList.contains('placing'), false);
  assert.equal(m.moveBtn().getAttribute('aria-expanded'), 'false');
  assert.equal(m.focused(), m.moveBtn());
});

test('the placement menu uses arrow-key roving focus', async () => {
  const m = mount();
  m.moveBtn().click();
  const choices = m.qa('button.place-option');
  assert.equal(m.focused(), choices[1]);
  assert.deepEqual(choices.map((choice) => choice.tabIndex), [-1, 0, -1, -1]);

  choices[1].dispatchEvent(
    new m.window.KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true, composed: true })
  );
  assert.equal(m.focused(), choices[2]);
  assert.deepEqual(choices.map((choice) => choice.tabIndex), [-1, -1, 0, -1]);

  choices[2].dispatchEvent(
    new m.window.KeyboardEvent('keydown', { key: 'End', bubbles: true, composed: true })
  );
  assert.equal(m.focused(), choices[3]);
});

test('on a narrow screen the taught bar compacts to an Apps pill and expands on use', async () => {
  const m = mount({ compactImmediately: true, payload: { apps: [app('demo')] } });
  await new Promise((resolve) => m.window.setTimeout(resolve, 5));
  assert.ok(m.root().classList.contains('compact'));
  assert.equal(m.q('.compact-label').textContent, 'Apps');

  await m.open();
  assert.equal(m.root().classList.contains('compact'), false);
  assert.ok(m.root().classList.contains('open'));
});

test('renders inside a CLOSED shadow root, so the app cannot reach the chrome', async () => {
  const m = mount();
  // The app's own scripts run in this document. If the root were open, any of
  // them could read or restyle ShinyHub's chrome through host.shadowRoot - and
  // the app's stylesheet would reach it whether or not anyone meant it to.
  assert.equal(m.host().shadowRoot, null, 'the shadow root is reachable from the page');
  assert.equal(m.shadow().mode, 'closed');
});

test('the app list is fetched only when the visitor opens the panel', async () => {
  // Every app page load would otherwise carry a request nobody asked for, on a
  // switcher most visitors never touch.
  const m = mount({ payload: { apps: [app('one'), app('two')] } });
  await flush();
  assert.equal(m.fetches.length, 0, 'the switcher fetched the app list before it was opened');

  await m.open();
  assert.equal(m.fetches.length, 1);
  assert.equal(m.fetches[0].url, NAV_URL);
  // Same-origin credentials are what make the answer the caller's own list;
  // no-store is what stops a tab from pinning a list it can no longer open.
  assert.equal(m.fetches[0].opts.credentials, 'same-origin');
  assert.equal(m.fetches[0].opts.cache, 'no-store');
});

test('lists the apps the endpoint returned, linking each to its own page', async () => {
  const m = mount({ payload: { apps: [app('alpha', { name: 'Alpha' }), app('bravo', { name: 'Bravo' })] } });
  await m.open();

  assert.deepEqual(m.labels(), ['Alpha', 'Bravo']);
  assert.deepEqual(
    m.items().map((a) => a.getAttribute('href')),
    ['/app/alpha/', '/app/bravo/']
  );
});

test('uses the dashboard sidebar order when the current app is not in the result', async () => {
  // The visitor came from that sidebar. A switcher that orders the same apps
  // differently is not a second view of one fleet, it is a contradiction they
  // have to resolve themselves. The rule is copied into nav.js because an
  // injected inline script cannot import an ES module, and a copy is exactly
  // the thing that drifts, so both are pinned against one shared fixture.
  const { groupApps } = await import('../static/views/project-groups.js');
  const m = mount({ payload: { apps: GROUP_ORDER_FIXTURE.map((a) => ({ ...a, openable: true })) } });
  await m.open();

  const sidebar = groupApps(GROUP_ORDER_FIXTURE).map((g) => g.project);
  assert.deepEqual(sidebar, GROUP_ORDER_EXPECTED, 'precondition: the sidebar rule changed');

  // The switcher draws headings, not keys: the ungrouped bucket is titled "Other
  // apps" once real projects exist, and named projects by their display name.
  assert.deepEqual(m.headings(), ['Other apps', 'Aaa', 'Bbb']);
  assert.deepEqual(m.labels(), ['Mike', 'Zulu', 'Alpha']);
});

test('puts the current group first and the current app first within it', async () => {
  const m = mount({
    payload: {
      apps: [
        app('loose', { name: 'Loose' }),
        app('sibling', { name: 'Alpha', project_slug: 'analytics', project_name: 'Analytics' }),
        app('demo', { name: 'Zulu', project_slug: 'analytics', project_name: 'Analytics' }),
        app('other', { name: 'Beta', project_slug: 'briefing', project_name: 'Briefing' }),
      ],
    },
  });
  await m.open();

  assert.deepEqual(m.headings(), ['Analytics', 'Other apps', 'Briefing']);
  assert.deepEqual(m.labels(), ['Zulu', 'Alpha', 'Loose', 'Beta']);
  assert.ok(m.items()[0].classList.contains('current'));
  assert.equal(m.items()[0].getAttribute('aria-current'), 'page');
});

test('keeps matching siblings from the current group first while filtering', async () => {
  const apps = [
    app('loose-match', { name: 'Match loose' }),
    app('sibling', { name: 'Match sibling', project_slug: 'analytics', project_name: 'Analytics' }),
    app('demo', { name: 'Current', project_slug: 'analytics', project_name: 'Analytics' }),
    app('other', { name: 'Match other', project_slug: 'briefing', project_name: 'Briefing' }),
    ...Array.from({ length: 6 }, (_, i) => app(`extra-${i}`, { name: `Extra ${i}` })),
  ];
  const m = mount({ payload: { apps } });
  await m.open();

  const filter = m.q('input.filter');
  filter.value = 'match';
  filter.dispatchEvent(new m.window.Event('input'));

  assert.deepEqual(m.headings(), ['Analytics', 'Other apps', 'Briefing']);
  assert.deepEqual(m.labels(), ['Match sibling', 'Match loose', 'Match other']);
});

test('a lone ungrouped bucket gets no heading', async () => {
  // A single "Other apps" heading over the entire list names nothing.
  const m = mount({ payload: { apps: [app('one'), app('two')] } });
  await m.open();
  assert.deepEqual(m.headings(), []);
});

test('the app the visitor is already in is marked, not offered as a destination', async () => {
  const m = mount({ payload: { apps: [app('demo', { name: 'Demo' }), app('other', { name: 'Other' })] } });
  await m.open();

  const [demo, other] = m.items();
  assert.ok(demo.classList.contains('current'));
  assert.equal(demo.getAttribute('aria-current'), 'page');
  // The marker is a word as well as a colour, and it is folded into the
  // accessible name so a screen reader announces it with the app.
  assert.match(demo.getAttribute('aria-label'), /current app/);
  assert.equal(other.getAttribute('aria-current'), null);
});

test('switching apps immediately names the destination and shows a busy row', async () => {
  const m = mount({
    payload: {
      apps: [
        app('demo', { name: 'Current app' }),
        app('forecast', { name: 'Revenue forecast' }),
        app('briefing', { name: 'Morning briefing' }),
      ],
    },
  });
  await m.open();

  const destination = m.q('.item[data-slug="forecast"]');
  // Keep jsdom on this document after the switcher's own handler has observed
  // the click. The production anchor remains native and is not prevented.
  destination.addEventListener('click', (event) => event.preventDefault(), { once: true });
  destination.dispatchEvent(new m.window.MouseEvent('click', {
    bubbles: true, cancelable: true, button: 0,
  }));

  assert.ok(m.root().classList.contains('navigating'));
  assert.equal(m.panel().getAttribute('aria-busy'), 'true');
  assert.equal(m.q('.title').textContent, 'Opening Revenue forecast…');
  assert.equal(m.q('.announcer').textContent, 'Opening Revenue forecast');
  assert.equal(m.q('.announcer').parentElement, m.root(), 'the live message sits inside the busy panel');
  assert.ok(destination.classList.contains('opening-item'));
  assert.equal(destination.querySelector('.opening-state').textContent, 'Opening');
  assert.equal(destination.getAttribute('aria-label'), 'Revenue forecast, opening');
  assert.ok(
    m.items().every((item) => item.getAttribute('aria-disabled') === 'true' && item.tabIndex === -1),
    'the old app still offered another switch while navigation was pending',
  );
});

test('a pending switch ignores a second destination and resets after back-forward restore', async () => {
  const m = mount({
    payload: { apps: [app('demo'), app('alpha'), app('bravo')] },
  });
  await m.open();

  const alpha = m.q('.item[data-slug="alpha"]');
  alpha.addEventListener('click', (event) => event.preventDefault(), { once: true });
  alpha.dispatchEvent(new m.window.MouseEvent('click', {
    bubbles: true, cancelable: true, button: 0,
  }));

  const bravo = m.q('.item[data-slug="bravo"]');
  const duplicate = new m.window.MouseEvent('click', {
    bubbles: true, cancelable: true, button: 0,
  });
  assert.equal(bravo.dispatchEvent(duplicate), false, 'the duplicate navigation was not cancelled');
  assert.equal(duplicate.defaultPrevented, true);
  assert.ok(alpha.classList.contains('opening-item'));
  assert.equal(bravo.classList.contains('opening-item'), false);

  m.window.dispatchEvent(new m.window.PageTransitionEvent('pageshow', { persisted: true }));
  assert.equal(m.root().classList.contains('navigating'), false);
  assert.equal(m.panel().getAttribute('aria-busy'), null);
  assert.equal(m.q('.title').textContent, 'Switch app');
  assert.ok(m.items().every((item) => item.getAttribute('aria-disabled') === null));
  assert.equal(m.q('.opening-state'), null);
});

test('modified app clicks keep native new-tab behavior without making this tab busy', async () => {
  const m = mount({ payload: { apps: [app('demo'), app('other', { name: 'Other app' })] } });
  await m.open();

  const destination = m.q('.item[data-slug="other"]');
  destination.addEventListener('click', (event) => event.preventDefault(), { once: true });
  destination.dispatchEvent(new m.window.MouseEvent('click', {
    bubbles: true, cancelable: true, button: 0, metaKey: true,
  }));

  assert.equal(m.root().classList.contains('navigating'), false);
  assert.equal(m.panel().getAttribute('aria-busy'), null);
  assert.equal(m.q('.title').textContent, 'Switch app');
  assert.equal(destination.querySelector('.opening-state'), null);
});

test('an app that cannot be opened says so in words, not only in colour', async () => {
  const m = mount({
    payload: { apps: [app('up', { name: 'Up' }), app('offline', { name: 'Offline', openable: false })] },
  });
  await m.open();

  const down = m.q('.item[data-slug="offline"]');
  assert.ok(down.classList.contains('down'), 'the unavailable app is not dimmed');
  // The word itself, in the row's own text. There is no aria-label to check:
  // the row is not interactive, so its name is what it says.
  assert.match(down.textContent, /Unavailable/);
});

test('an unavailable app is not a link, so it cannot cost the visitor the app they are in', async () => {
  // Dimming a row and labelling it Unavailable while leaving it navigable is
  // the worst of both: the visitor is told they cannot go there, goes anyway,
  // and lands on an error page having lost the working app they came from.
  const m = mount({
    payload: { apps: [app('up', { name: 'Up' }), app('offline', { name: 'Offline', openable: false })] },
  });
  await m.open();

  const down = m.q('.item[data-slug="offline"]');
  assert.equal(down.tagName, 'DIV', 'the unavailable app is still an anchor');
  assert.equal(down.getAttribute('href'), null, 'the unavailable app still carries a destination');

  // The available one beside it must still work, or this test would pass on a
  // switcher that had stopped linking anything at all.
  const up = m.q('.item[data-slug="up"]');
  assert.equal(up.tagName, 'A');
  assert.equal(up.getAttribute('href'), '/app/up/');

  // Not reachable by keyboard either: an unfocusable row that Tab still stops
  // on is the same broken promise, just quieter.
  assert.equal(
    m.qa('a[href], button, input').some((n) => n.getAttribute('data-slug') === 'offline'),
    false,
    'the unavailable app is still in the tab order',
  );
});

test('the filter appears only once the list is long enough to need it', async () => {
  const short = mount({ payload: { apps: Array.from({ length: 8 }, (_, i) => app(`a${i}`)) } });
  await short.open();
  assert.equal(short.q('.filterwrap').hidden, true, 'a short list was given a filter box');

  const long = mount({ payload: { apps: Array.from({ length: 9 }, (_, i) => app(`a${i}`)) } });
  await long.open();
  assert.equal(long.q('.filterwrap').hidden, false, 'a long list was left without a filter box');
});

test('filtering narrows the list by name and by slug, and says when nothing matches', async () => {
  const apps = Array.from({ length: 9 }, (_, i) => app(`slug-${i}`, { name: `App ${i}` }));
  const m = mount({ payload: { apps } });
  await m.open();

  const filter = m.q('input.filter');
  filter.value = 'slug-3';
  filter.dispatchEvent(new m.window.Event('input'));
  assert.deepEqual(m.labels(), ['App 3'], 'filtering by slug found the wrong apps');

  filter.value = 'App 4';
  filter.dispatchEvent(new m.window.Event('input'));
  assert.deepEqual(m.labels(), ['App 4']);

  filter.value = 'nothing like this';
  filter.dispatchEvent(new m.window.Event('input'));
  assert.equal(m.items().length, 0);
  assert.match(m.q('.note').textContent, /No apps match/);
});

test('search accepts abbreviated names and project terms and prioritizes direct matches', async () => {
  const apps = [app('demo', { name: 'Revenue report' }), app('west', {
    name: 'RevR', project_slug: 'sales', project_name: 'West Coast',
  }), ...Array.from({ length: 7 }, (_, i) => app(`extra-${i}`))];
  const m = mount({ payload: { apps } });
  await m.open();
  const search = (value) => {
    m.q('.filter').value = value;
    m.q('.filter').dispatchEvent(new m.window.Event('input'));
    return m.labels();
  };
  assert.deepEqual(search('revr'), ['RevR', 'Revenue report']);
  assert.deepEqual(search('west revr'), ['RevR']);
  assert.deepEqual(search('coast'), ['RevR']);
  assert.deepEqual(search('rvrpt'), ['Revenue report']);
  assert.deepEqual(search('coast xyz'), []);
});

test('favorites persist by user and recent shortcuts only resolve accessible destinations', async () => {
  const payload = { username: 'operator', apps: [app('demo'), app('sales'), app('hr', { openable: false }), app('lab')] };
  const m = mount({ payload });
  m.window.sessionStorage.setItem('shinyhub-app-nav:recent:operator', '["hr","missing","sales","lab"]');
  m.window.localStorage.setItem('shinyhub-app-nav:favorites:other', '["lab"]');
  await m.open();
  assert.equal(m.q('.previous').getAttribute('href'), '/app/sales/');
  assert.equal(m.qa('.favorite').length, 3);
  assert.equal(m.qa('.favorite[aria-pressed=true]').length, 0);
  m.q('[data-slug=sales] + .favorite').click();
  assert.equal(m.window.localStorage.getItem('shinyhub-app-nav:favorites:operator'), '["sales"]');
  m.q('[data-view=favorites]').click();
  assert.deepEqual(m.labels(), ['sales']);
  m.q('.favorite').click();
  assert.deepEqual(m.labels(), []);
  assert.match(m.q('.note').textContent, /star/i);
  m.q('[data-view=recent]').click();
  assert.deepEqual(m.labels(), ['sales', 'lab']);
  m.q('[data-view=all]').click();
  assert.equal(m.qa('.item.down').length, 1);
  assert.deepEqual(JSON.parse(m.window.sessionStorage.getItem('shinyhub-app-nav:recent:operator')).slice(0, 2), ['demo', 'sales']);
});

test('storage failures leave a functional in-memory favorites list', async () => {
  const m = mount({ payload: { apps: [app('demo'), app('lab')] } });
  Object.defineProperty(m.window, 'sessionStorage', { get() { throw new Error('blocked'); } });
  await m.open();
  m.q('[data-slug=lab] + .favorite').click();
  m.q('[data-view=favorites]').click();
  assert.deepEqual(m.labels(), ['lab']);
  assert.equal(m.q('.previous'), null);
});

test('a cancelled drag previews the actual destination and preserves the saved position', () => {
  const m = mount({ position: 'top-right' });
  const pointer = (type) => m.moveBtn().dispatchEvent(new m.window.MouseEvent(type, {
    bubbles: true, clientX: type === 'pointerdown' ? 910 : 25, clientY: 390, button: 0,
  }));
  pointer('pointerdown');
  pointer('pointermove');
  assert.equal(m.root().dataset.position, 'left-center');
  assert.equal(m.window.localStorage.getItem(POSITION_KEY), 'top-right');
  pointer('pointercancel');
  assert.equal(m.root().dataset.position, 'top-right');
  assert.equal(m.window.localStorage.getItem(POSITION_KEY), 'top-right');
  m.moveBtn().click();
  assert.ok(m.root().classList.contains('placing'));
});
test('favoriting preserves an intervening change from another tab', async () => {
  const m = mount({ payload: { username: 'operator', apps: [app('demo'), app('lab')] } });
  await m.open();
  const key = 'shinyhub-app-nav:favorites:operator';
  m.window.localStorage.setItem(key, '["demo"]');
  m.q('[data-slug=lab] + .favorite').click();
  assert.deepEqual(JSON.parse(m.window.localStorage.getItem(key)), ['demo', 'lab']);
  m.q('[data-view=favorites]').click();
  assert.deepEqual(m.labels(), ['demo', 'lab']);
});

test('readable storage with no quota keeps favorites in memory across opens', async () => {
  const m = mount({ payload: { username: 'operator', apps: [app('demo'), app('lab')] } });
  Object.defineProperty(m.window, 'localStorage', { value: {
    getItem() { return null; },
    setItem() { throw new Error('quota exceeded'); },
  } });
  await m.open();
  m.q('[data-slug=lab] + .favorite').click();
  m.q('.headclose').click();
  await m.open();
  m.q('[data-view=favorites]').click();
  assert.deepEqual(m.labels(), ['lab']);
});

test('Enter in search never skips the current app to navigate to another result', async () => {
  const apps = [app('demo', { name: 'Sales' }), app('sales-forecast'),
    ...Array.from({ length: 7 }, (_, i) => app(`extra-${i}`))];
  const m = mount({ payload: { apps } });
  await m.open();
  const filter = m.q('.filter');
  const enter = (value) => {
    filter.value = value;
    filter.dispatchEvent(new m.window.Event('input'));
    filter.dispatchEvent(new m.window.KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
  };
  enter('sales');
  assert.equal(m.panel().getAttribute('aria-busy'), null);
  enter('forecast');
  assert.equal(m.q('.opening-item').dataset.slug, 'sales-forecast');
});
test('a clipped list says it is clipped, in the list and in the count', async () => {
  // The server caps the answer. A switcher that renders the first page with nothing
  // to mark the edge is telling the visitor this is their whole fleet, and the
  // app they are looking for has been taken away from them.
  const apps = Array.from({ length: 12 }, (_, i) => app(`a${i}`, { name: `App ${i}` }));
  const m = mount({ payload: { apps, truncated: true } });
  await m.open();

  assert.match(m.q('.more').textContent, /Showing the first 12 apps/);
  assert.equal(m.q('.count').textContent, '12+', 'the count claims to be the whole fleet');
});

test('a filter over a clipped list does not claim to have searched everything', async () => {
  // "No apps match that filter" is a statement about the whole fleet. Over a
  // clipped list it is false, and it is exactly when a visitor is hunting for a
  // missing app that they will read it.
  const apps = Array.from({ length: 12 }, (_, i) => app(`a${i}`, { name: `App ${i}` }));
  const m = mount({ payload: { apps, truncated: true } });
  await m.open();

  const filter = m.q('input.filter');
  filter.value = 'nothing like this';
  filter.dispatchEvent(new m.window.Event('input'));

  assert.equal(m.items().length, 0);
  assert.match(m.q('.more').textContent, /Only the first 12 apps are searchable/);
});

test('a complete list carries no clipped-list note', async () => {
  // The positive control for the two tests above: the note must be a fact about
  // the answer, not decoration on every list.
  const m = mount({ payload: { apps: [app('one'), app('two')] } });
  await m.open();
  assert.equal(m.q('.more'), null, 'a complete list was reported as clipped');
  assert.equal(m.q('.count').textContent, '2');
});

test('a caller with no apps is told so, rather than shown an empty panel', async () => {
  const m = mount({ payload: { apps: [] } });
  await m.open();
  assert.match(m.q('.note').textContent, /No apps are available to you yet/);
});

test('a failed load offers a retry, and the retry actually re-fetches', async () => {
  const m = mount({ fail: true });
  await m.open();

  assert.match(m.q('.note').textContent, /Could not load the app list/);
  const retry = m.q('button.retry');
  assert.ok(retry, 'a failed load left the visitor with nothing to do');

  retry.click();
  await flush();
  await flush();
  assert.equal(m.fetches.length, 2, 'Try again did not re-request the list');
});

test('a non-200 answer is a failure, not an empty fleet', async () => {
  // Rendering "no apps" for a 500 would tell the visitor their access was
  // revoked, when in fact the server is broken.
  const m = mount({ status: 503, payload: { apps: [app('one')] } });
  await m.open();
  assert.match(m.q('.note').textContent, /Could not load the app list/);
});

test('the footer names the signed-in visitor, and stays quiet for an anonymous one', async () => {
  const named = mount({ payload: { apps: [app('one')], username: 'ruben' } });
  await named.open();
  assert.match(named.q('.who').textContent, /ruben/);

  const anon = mount({ payload: { apps: [app('one')] } });
  await anon.open();
  assert.equal(anon.q('.who').textContent, '', 'an anonymous visitor was given a name');
});

test('the dashboard link points at the configured home, not the app origin root', async () => {
  // On a deployment with a separate app origin, a relative "/" here addresses
  // the app origin, which serves nothing. That origin exists precisely so app
  // pages cannot reach the control plane by a relative path.
  const m = mount();
  assert.equal(m.q('a.home').getAttribute('href'), HOME_URL);
});

test('dismissing reduces the chrome to a restore tab, and the dismissal follows the tab', async () => {
  const m = mount({ payload: { apps: [app('one')] } });
  m.closeBtn().click();
  await flush();

  assert.ok(m.host(), 'dismissing removed the only route that can restore the switcher');
  assert.ok(m.root().classList.contains('dismissed'));
  assert.ok(m.restoreBtn(), 'dismissing left no restore control');
  assert.equal(m.window.sessionStorage.getItem(DISMISS_KEY), '1');

  // A dismissal that did not survive the app's own navigations would be no
  // dismissal at all: a Shiny app reloads its page for plenty of reasons.
  const next = mount({ dismissed: true });
  assert.ok(next.root().classList.contains('dismissed'), 'the full bar came back in a tab that dismissed it');
  assert.ok(next.restoreBtn(), 'a returning dismissed page has no recovery path');
  assert.equal(next.fetches.length, 0);
});

test('the restore tab brings the full switcher back without fetching the list', async () => {
  const m = mount({ dismissed: true });
  m.restoreBtn().click();
  await flush();

  assert.equal(m.root().classList.contains('dismissed'), false);
  assert.equal(m.window.sessionStorage.getItem(DISMISS_KEY), null);
  assert.equal(m.focused(), m.openBtn());
  assert.equal(m.fetches.length, 0, 'restoring the bar fetched a list the visitor did not open');
});

test('the compact minimize button names the action and explains how to restore the bar', () => {
  const m = mount({ payload: { apps: [app('one')] } });
  const button = m.closeBtn();
  assert.equal(button.textContent, '');
  assert.equal(button.getAttribute('aria-label'), 'Minimize switcher');
  assert.match(button.getAttribute('aria-description'), /this tab.*grid.*restore/i);
  assert.equal(button.title, '', 'the native tooltip would duplicate the custom hint');
  assert.equal(m.q('.mini-hint').textContent, button.getAttribute('aria-label'));
  assert.ok(m.q('.mini-hint').hidden);
});

test('the panel carries its own close control', async () => {
  // The panel has to offer a way
  // out that is not the scrim or the keyboard.
  const m = mount({ payload: { apps: [app('one'), app('two')] } });
  await m.open();

  const headClose = m.q('button.headclose');
  assert.ok(headClose, 'the open panel has no close control of its own');

  headClose.click();
  await flush();
  assert.equal(m.root().classList.contains('open'), false, 'the panel close control did not close it');
  assert.equal(m.openBtn().getAttribute('aria-expanded'), 'false');
});

test('opening moves focus into the panel instead of leaving it on the bar', async () => {
  const m = mount({ payload: { apps: [app('one'), app('two')] } });
  await m.open();

  const landed = m.focused();
  assert.ok(landed, 'nothing inside the panel has focus after opening');
  assert.notEqual(landed, m.openBtn(), 'focus stayed on the bar button after the panel opened');
  assert.ok(m.panel().contains(landed), `focus landed outside the panel: ${landed.outerHTML}`);
  assert.notEqual(landed, m.q('button.headclose'),
    'focus landed on the close button, so the first Enter closes what was just opened');
  assert.equal(landed, m.items()[0], 'focus did not land on the first app in the list');
});

test('a long list opens with focus in the filter, ready to type', async () => {
  // Past the threshold the filter is the point of the panel: a visitor with
  // dozens of apps opens it to type, not to scroll.
  const apps = Array.from({ length: 12 }, (_, i) => app(`app-${i}`));
  const m = mount({ payload: { apps } });
  await m.open();

  assert.equal(m.focused(), m.q('input'), 'focus did not land in the filter of a list long enough to have one');
});

test('focus enters the panel while the list is still loading, and moves on when it arrives', async () => {
  // The list is fetched on the first open, so for the first visitor the panel is
  // empty at the moment it opens: there is nothing to focus yet. Waiting for the
  // fetch would leave focus on the bar for the length of a network round
  // trip, so the panel takes focus itself and hands it over when the list lands.
  const m = mount({ payload: { apps: [app('one'), app('two')] }, deferred: true });
  await m.openPending();

  assert.equal(m.items().length, 0, 'the list resolved early; this test is not exercising the loading state');
  assert.equal(m.focused(), m.panel(), 'focus is not in the panel while the list loads');

  await m.settle();
  assert.equal(m.focused(), m.items()[0], 'focus stayed on the panel after the list arrived');
});

test('a list that arrives after the visitor gave up does not pull focus back', async () => {
  // Closing while the fetch is still open must be final. Yanking focus into a
  // panel the visitor has already dismissed takes their cursor out of the app
  // they went back to.
  const m = mount({ payload: { apps: [app('one')] }, deferred: true });
  await m.openPending();

  m.q('.scrim').click();
  await flush();
  const afterClose = m.focused();

  await m.settle();
  assert.equal(m.root().classList.contains('open'), false, 'the panel reopened on its own');
  assert.equal(m.focused(), afterClose, 'the late list pulled focus back into a closed panel');
});

test('closing returns focus to the bar button a keyboard visitor opened it from', async () => {
  // The trap here is that document.activeElement retargets to the shadow host,
  // which is a plain div and cannot take focus. A keyboard visitor is always on
  // the bar button when they open, so reading the document instead of the root
  // records the host every time, and closing drops them to the top of the app's
  // document instead of back where they were.
  const m = mount({ payload: { apps: [app('one')] } });

  m.openBtn().focus();
  assert.equal(m.focused(), m.openBtn(), 'the bar button did not take focus');
  // Proof the trap is live in this environment rather than assumed: the
  // document really does answer with the host, so a fix reading it would look
  // correct here and fail in a browser for the same reason.
  assert.equal(m.document.activeElement, m.host(), 'jsdom did not retarget to the host');

  await m.open();
  assert.notEqual(m.focused(), m.openBtn(), 'focus never left the bar button');

  m.q('button.headclose').click();
  await flush();
  assert.equal(m.focused(), m.openBtn(), 'closing did not return focus to the bar button');
});

test('closing returns focus into the app when the visitor opened the panel from there', async () => {
  // The other half of the same line: a visitor who clicked the bar while their
  // cursor was in the app has focus outside the root, where the root reports
  // nothing. Falling through to the document is what puts them back.
  const m = mount({ payload: { apps: [app('one')] } });
  const inApp = m.document.getElementById('app-root');
  inApp.setAttribute('tabindex', '-1');
  inApp.focus();

  await m.open();
  m.q('.scrim').click();
  await flush();

  assert.equal(m.document.activeElement, inApp, 'the visitor was not put back where they were in the app');
});

test('opening and closing tracks aria state, so assistive tech is not told a hidden panel is open', async () => {
  const m = mount({ payload: { apps: [app('one')] } });
  assert.equal(m.openBtn().getAttribute('aria-expanded'), 'false');
  assert.equal(m.panel().getAttribute('aria-hidden'), 'true');

  await m.open();
  assert.equal(m.openBtn().getAttribute('aria-expanded'), 'true');
  assert.equal(m.panel().getAttribute('aria-hidden'), 'false');
  assert.ok(m.root().classList.contains('open'));

  m.q('.scrim').click();
  await flush();
  assert.equal(m.openBtn().getAttribute('aria-expanded'), 'false');
  assert.equal(m.panel().getAttribute('aria-hidden'), 'true');
  assert.equal(m.root().classList.contains('open'), false);
});

test('Escape closes the panel and does not reach the app underneath', async () => {
  // Apps bind their own shortcuts on document. A visitor pressing Escape to
  // close our panel must not also trigger whatever the app does with it.
  const m = mount({ payload: { apps: [app('one')] } });
  await m.open();

  let leaked = 0;
  m.document.addEventListener('keydown', () => { leaked += 1; });

  m.q('.root').dispatchEvent(
    new m.window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true, composed: true })
  );
  await flush();

  assert.equal(m.root().classList.contains('open'), false, 'Escape did not close the panel');
  assert.equal(leaked, 0, 'the Escape keypress reached the application document');
});

test('nothing is injected into a framed page', async () => {
  // A framed app is furniture inside someone else's layout, not a destination.
  const m = mount({
    html: '<!DOCTYPE html><html><body><iframe></iframe></body></html>',
  });
  const frame = m.document.querySelector('iframe').contentWindow;
  const fd = frame.document;
  fd.open();
  fd.write('<!DOCTYPE html><html><body><div>embedded app</div></body></html>');
  fd.close();

  const tag = fd.createElement('script');
  tag.id = TAG_ID;
  tag.setAttribute('data-nav-url', NAV_URL);
  tag.setAttribute('data-home-url', HOME_URL);
  tag.textContent = script;
  fd.body.appendChild(tag);

  assert.equal(fd.getElementById(HOST_ID), null, 'the switcher mounted inside a frame');
});

test('a tag with no data-nav-url mounts nothing at all', async () => {
  // Half-injected chrome that can never populate is worse than none: it is a
  // control that does nothing, on someone else's page.
  const m = mount({ attrs: { 'data-nav-url': null } });
  assert.equal(m.host(), null);
});


test('loading pages leave the automatic-update marker for the actual app page', () => {
 const marker={from:'old',to:'new',at:Date.now()};
 const m=mount({autoUpdateMarker:marker});
 assert.deepEqual(JSON.parse(m.window.sessionStorage.getItem('shinyhub-app-nav:auto-update:demo')),marker);
 assert.equal(m.q('.automatic-update-notice'),null);
 m.window.close();
});

test('a harmless cancellation can retry after another hidden grace', async (t) => {
 const m=await hiddenSwitchFixture(t,{deferSwitch:true});
 m.advanceGrace();
 Object.defineProperty(m.document,'hidden',{configurable:true,value:false});
 m.document.dispatchEvent(new m.window.Event('visibilitychange'));
 await m.settle();
 Object.defineProperty(m.document,'hidden',{configurable:true,value:true});
 m.document.dispatchEvent(new m.window.Event('visibilitychange'));
 await flush();await flush();
 m.advanceGrace();
 assert.equal(m.fetches.filter(f=>f.url===SWITCH_URL && f.opts.method==='POST').length,2);
 assert.ok(m.fetches.some(f=>f.url===SWITCH_URL && f.opts.method==='DELETE'));
});


test('a reload landing on the same generation suppresses another unattended reload', async (t) => {
 const m=await hiddenSwitchFixture(t,{autoUpdateMarker:{from:'old',to:'new',at:Date.now()}});
 // The marker's target is latched before any subsequent version check.
 for(const timer of m.timerRecords.filter(t=>t.delay===30000))timer.fn();
 await flush();await flush();
 assert.equal(m.fetches.filter(f=>f.url===SWITCH_URL && f.opts.method==='POST').length,0);
});


test('an automatic switch rejection falls back to the manual notice without an error alert', async (t) => {
 const m=await hiddenSwitchFixture(t,{switchStatus:409});
 m.advanceGrace();await flush();await flush();
 assert.equal(m.root().classList.contains('version-error'),false);
 assert.equal(m.q('.version-notice').hidden,false);
 assert.equal(m.jsdomErrors.filter(e=>/Not implemented: navigation/.test(e)).length,0);
 const poll=m.timerRecords.find(timer=>timer.delay>=60000 && timer.delay<63000);
 assert.ok(poll);poll.fn();await flush();await flush();
 assert.equal(m.fetches.filter(f=>f.url===SWITCH_URL && f.opts.method==='POST').length,1,'automatic rejection retried');
});
