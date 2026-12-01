import { afterEach, test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { JSDOM } from 'jsdom';

const BRIDGE_JS = new URL('../../../packaging/python-bookmarks/src/shinyhub_bookmarks/www/bridge.js', import.meta.url);
const source = readFileSync(BRIDGE_JS, 'utf8');
const mountedWindows = [];

afterEach(() => {
  while (mountedWindows.length) mountedWindows.pop().close();
});

function mountBridge({ throwOnInput = false, timeoutMap = {}, jquery = false } = {}) {
  const dom = new JSDOM('<!doctype html><body></body>', {
    runScripts: 'dangerously',
    url: 'https://hub.test/app/demo/',
  });
  const handlers = {};
  const inputs = [];
  let shouldThrowOnInput = throwOnInput;
  const nativeSetTimeout = dom.window.setTimeout.bind(dom.window);
  dom.window.setTimeout = (callback, delay, ...args) => nativeSetTimeout(
    callback,
    Object.hasOwn(timeoutMap, delay) ? timeoutMap[delay] : delay,
    ...args,
  );
  dom.window.Shiny = {
    addCustomMessageHandler(name, handler) {
      handlers[name] = handler;
    },
    setInputValue(id, value, options) {
      if (shouldThrowOnInput) throw new Error('connection closed');
      inputs.push({ id, value, options });
    },
  };
  if (jquery) dom.window.jQuery = () => ({ on(name, handler) {
    dom.window.document.addEventListener(name.split('.')[0], handler);
  } });
  const script = dom.window.document.createElement('script');
  script.textContent = source;
  dom.window.document.body.appendChild(script);
  mountedWindows.push(dom.window);
  return {
    dom,
    window: dom.window,
    handlers,
    inputs,
    setThrowOnInput(value) { shouldThrowOnInput = value; },
  };
}

const flush = (window, delay = 0) => new Promise((resolve) => window.setTimeout(resolve, delay));
const requests = (mounted) => mounted.inputs.filter(
  (entry) => entry.id === '.shinyhub_bookmark_request',
);

test('browser filter changes become pending before server observation and cannot accept stale syncs', async () => {
  const m = mountBridge({ timeoutMap: { 300: 0 } });
  const statuses = [];
  m.window.addEventListener('shinyhub:bookmark:sync-status', (e) => statuses.push(e.detail));
  const capability = (revision, value) => ({ version: 1, store: 'url', session: 's1',
    autoSync: true, pendingSync: true, syncReady: true, registeredInputs: ['region'],
    observedBrowserRevision: m.inputs.filter(e => e.id === '.shinyhub_bookmark_browser_revision').at(-1)?.value || 0, syncRevision: revision, syncFields: ['region'],
    fields: [{ id: 'region', label: 'Region', value }],
  });
  m.handlers['shinyhub-bookmark-capabilities'](capability(1, 'Europe'));
  await flush(m.window, 10);
  const first = requests(m)[0].value;
  m.handlers['shinyhub-bookmark-result']({ version: 1, purpose: 'sync', requestId: first.requestId,
    url: 'https://hub.test/app/demo/?_inputs_&region=Europe' });
  assert.equal(statuses.at(-1).state, 'saved');
  // A second serialization is in flight when a fresh browser edit occurs.
  m.handlers['shinyhub-bookmark-capabilities'](capability(2, 'Americas'));
  await flush(m.window, 10);
  const stale = requests(m)[1].value;
  m.window.document.dispatchEvent(new m.window.CustomEvent('shiny:inputchanged', {
    detail: { name: 'region', value: 'Asia' },
  }));
  assert.equal(statuses.at(-1).state, 'pending', 'pending waited for the debounce/server');
  m.handlers['shinyhub-bookmark-result']({ version: 1, purpose: 'sync', requestId: stale.requestId,
    url: 'https://hub.test/app/demo/?_inputs_&region=Americas' });
  await flush(m.window, 10);
  assert.equal(m.window.location.search, '?_inputs_&region=Europe');
  assert.equal(statuses.at(-1).state, 'pending');
  m.handlers['shinyhub-bookmark-capabilities'](capability(3, 'Asia'));
  await flush(m.window, 10);
  const latest = requests(m).at(-1).value;
  m.handlers['shinyhub-bookmark-result']({ version: 1, purpose: 'sync', requestId: latest.requestId,
    url: 'https://hub.test/app/demo/?_inputs_&region=Asia' });
  assert.equal(m.window.location.search, '?_inputs_&region=Asia');
  assert.equal(statuses.at(-1).state, 'saved');
  assert.equal(statuses.at(-1).pendingSync, true);
  assert.equal(statuses.at(-1).session, 's1');
});

test('an untouched dashboard synchronizes once after restoration completes', async () => {
  const m = mountBridge({ timeoutMap: { 300: 0 } });
  const capability = { version: 1, store: 'url', session: 's1', autoSync: false,
    pendingSync: true, syncReady: false, registeredInputs: ['region'], observedBrowserRevision: 0,
    syncRevision: 0, syncFields: [], fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  };
  m.handlers['shinyhub-bookmark-capabilities'](capability);
  await flush(m.window, 10);
  assert.equal(requests(m).length, 0, 'saved before restoration settled');
  m.handlers['shinyhub-bookmark-capabilities']({ ...capability, syncReady: true });
  await flush(m.window, 10);
  assert.equal(requests(m).length, 1);
  const request = requests(m)[0].value;
  m.handlers['shinyhub-bookmark-result']({ version: 1, purpose: 'sync', requestId: request.requestId, url: '/app/demo/' });
  m.handlers['shinyhub-bookmark-capabilities']({ ...capability, syncReady: true });
  await flush(m.window, 10);
  assert.equal(requests(m).length, 1, 'clean initial state kept synchronizing');
});

test('a filter edited before discovery cannot be overwritten by the first capabilities', async () => {
  const m = mountBridge({ timeoutMap: { 300: 0 } });
  m.window.document.dispatchEvent(new m.window.CustomEvent('shiny:inputchanged', { detail: { name: 'region', value: 'Asia' } }));
  const capability = { version: 1, store: 'url', session: 's1', pendingSync: true, syncReady: true,
    autoSync: false, syncRevision: 0, registeredInputs: ['region'], observedBrowserRevision: 0,
    syncFields: [], fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  };
  m.handlers['shinyhub-bookmark-capabilities'](capability);
  await flush(m.window, 10);
  assert.equal(requests(m).length, 0, 'an unobserved edit was eligible for stale serialization');
  m.handlers['shinyhub-bookmark-capabilities']({ ...capability, observedBrowserRevision: 1, syncRevision: 1, autoSync: true, syncFields: ['region'] });
  await flush(m.window, 10);
  assert.equal(requests(m).length, 1, 'sync did not resume after server observation');
});

test('the Python bridge translates server capabilities into the versioned browser event', () => {
  const m = mountBridge();
  const received = [];
  m.window.addEventListener('shinyhub:bookmark:capabilities', (event) => received.push(event.detail));

  const message = {
    version: 1,
    store: 'url',
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  };
  m.handlers['shinyhub-bookmark-capabilities'](message);

  assert.deepEqual(received, [message]);
  assert.deepEqual(Object.keys(m.handlers).sort(), [
    'shinyhub-bookmark-capabilities',
    'shinyhub-bookmark-error',
    'shinyhub-bookmark-result',
  ]);
});

test('the Python bridge forwards create requests as event-priority Shiny inputs', () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const detail = { version: 1, requestId: 'request-1', include: ['region'] };

  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', { detail }));

  assert.deepEqual(JSON.parse(JSON.stringify(m.inputs)), [{
    id: '.shinyhub_bookmark_request',
    value: detail,
    options: { priority: 'event' },
  }]);
});

test('registered filter changes replace the current URL after a short debounce', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  m.window.location.hash = '#results';
  const pushes = [];
  const nativePushState = m.window.history.pushState.bind(m.window.history);
  m.window.history.pushState = (...args) => {
    pushes.push(args);
    return nativePushState(...args);
  };

  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: 1,
    syncFields: ['region'],
    fields: [
      { id: 'region', label: 'Region', value: 'Americas' },
      { id: 'year', label: 'Year', value: '2026' },
    ],
  });

  await flush(m.window, 350);
  assert.equal(requests(m).length, 1);
  assert.deepEqual(Array.from(requests(m)[0].value.include), ['region']);
  assert.equal(requests(m)[0].value.purpose, 'sync');
  assert.equal(requests(m)[0].value.syncRevision, 1);

  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: requests(m)[0].value.requestId,
    purpose: 'sync',
    syncRevision: 1,
    url: 'https://hub.test/app/demo/?_inputs_=saved',
  });

  assert.equal(m.window.location.search, '?_inputs_=saved');
  assert.equal(m.window.location.hash, '#results');
  assert.equal(pushes.length, 0, 'filter changes must not add Back-button entries');
  const ack = m.inputs.find((entry) => entry.id === '.shinyhub_bookmark_sync_ack');
  assert.equal(ack.value.syncRevision, 1);
});

test('returning every filter to its baseline clears bookmark state from the URL', async () => {
  const m = mountBridge();
  m.window.history.replaceState(null, '', '/app/demo/?_inputs_&region=%22Asia%22#results');
  m.inputs.length = 0;

  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: 2,
    syncFields: [],
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  });

  await flush(m.window, 350);
  assert.equal(requests(m).length, 1);
  assert.deepEqual(Array.from(requests(m)[0].value.include), []);

  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: requests(m)[0].value.requestId,
    purpose: 'sync',
    syncRevision: 2,
    url: 'https://hub.test/app/demo/?',
  });

  assert.equal(m.window.location.search, '');
  assert.equal(m.window.location.hash, '#results');
});

test('app-owned bookmark values remain when every registered field is at baseline', async () => {
  const m = mountBridge();
  m.window.history.replaceState(null, '', '/app/demo/?_inputs_&region=%22Asia%22#results');
  m.inputs.length = 0;

  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: 3,
    syncFields: [],
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  });

  await flush(m.window, 350);
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: requests(m)[0].value.requestId,
    purpose: 'sync',
    syncRevision: 3,
    url: 'https://hub.test/app/demo/?_values_&theme=%22dark%22',
  });

  assert.equal(m.window.location.search, '?_values_&theme=%22dark%22');
  assert.equal(m.window.location.hash, '#results');
});

test('a legacy empty Shiny input marker is normalized to the app path', async () => {
  const m = mountBridge();
  m.window.history.replaceState(null, '', '/app/demo/?_inputs_&region=%22Asia%22');
  m.inputs.length = 0;

  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: 4,
    syncFields: [],
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  });

  await flush(m.window, 350);
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: requests(m)[0].value.requestId,
    purpose: 'sync',
    syncRevision: 4,
    url: 'https://hub.test/app/demo/?_inputs_',
  });

  assert.equal(m.window.location.search, '');
});

function publishSync(m, revision, session) {
  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    ...(session === undefined ? {} : { session }),
    autoSync: true,
    syncRevision: revision,
    syncFields: ['region'],
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  });
}

async function syncWith(m, revision, url, session) {
  publishSync(m, revision, session);
  await flush(m.window, 350);
  const request = requests(m).at(-1);
  assert.equal(request.value.syncRevision, revision);
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: request.value.requestId,
    purpose: 'sync',
    syncRevision: revision,
    url,
  });
}

test('live sync keeps query parameters the app page was opened with', async () => {
  const m = mountBridge();
  // Shiny ignores every pair before its first _inputs_/_values_ marker, so the
  // page's own parameters survive a restore only in front of the bookmark.
  m.window.history.replaceState(null, '', '/app/demo/?lang=nl&utm_source=mail#results');
  m.inputs.length = 0;

  await syncWith(m, 1, 'https://hub.test/app/demo/?_inputs_&region=%22Asia%22');
  assert.equal(m.window.location.search, '?lang=nl&utm_source=mail&_inputs_&region=%22Asia%22');
  assert.equal(m.window.location.hash, '#results');

  await syncWith(m, 2, 'https://hub.test/app/demo/?_inputs_&region=%22Americas%22&_values_&theme=%22dark%22');
  assert.equal(
    m.window.location.search,
    '?lang=nl&utm_source=mail&_inputs_&region=%22Americas%22&_values_&theme=%22dark%22',
    'the previous bookmark segment is replaced, not appended to',
  );

  await syncWith(m, 3, 'https://hub.test/app/demo/?_inputs_');
  assert.equal(m.window.location.search, '?lang=nl&utm_source=mail', 'baseline leaves only the page parameters');
});

test('live sync treats everything from the first bookmark marker onward as bookmark state', async () => {
  const m = mountBridge();
  m.window.history.replaceState(null, '', '/app/demo/?embed=1&_values_&theme=%22dark%22&_inputs_&region=%22Asia%22');
  m.inputs.length = 0;

  await syncWith(m, 1, 'https://hub.test/app/demo/?_inputs_&region=%22Europe%22');
  assert.equal(m.window.location.search, '?embed=1&_inputs_&region=%22Europe%22');
});

const acks = (mounted) => mounted.inputs
  .filter((entry) => entry.id === '.shinyhub_bookmark_sync_ack')
  .map((entry) => entry.value.syncRevision);

test('live sync resumes after Shiny reconnects the page to a new session', async () => {
  const m = mountBridge();
  m.inputs.length = 0;

  await syncWith(m, 1, 'https://hub.test/app/demo/?_inputs_&region=%22Asia%22', 'session-a');
  await syncWith(m, 2, 'https://hub.test/app/demo/?_inputs_&region=%22Americas%22', 'session-a');
  await syncWith(m, 3, 'https://hub.test/app/demo/?_inputs_&region=%22Asia%22', 'session-a');
  assert.deepEqual(acks(m), [1, 2, 3]);

  // The new session counts from zero again. Its first change is revision 1,
  // which is below everything the tab saw before and must still be saved.
  await syncWith(m, 1, 'https://hub.test/app/demo/?_inputs_&region=%22Europe%22', 'session-b');
  assert.equal(m.window.location.search, '?_inputs_&region=%22Europe%22');
  assert.deepEqual(acks(m), [1, 2, 3, 1]);

  await syncWith(m, 2, 'https://hub.test/app/demo/?_inputs_&region=%22Asia%22', 'session-b');
  assert.equal(m.window.location.search, '?_inputs_&region=%22Asia%22');
  assert.deepEqual(acks(m), [1, 2, 3, 1, 2]);
});

test('a sync still in flight when the session changes cannot block the new session', async () => {
  const m = mountBridge();
  m.inputs.length = 0;

  publishSync(m, 4, 'session-a');
  await flush(m.window, 350);
  const orphan = requests(m).at(-1);
  assert.equal(orphan.value.syncRevision, 4);

  // The old session is gone, so its request will never be answered.
  await syncWith(m, 1, 'https://hub.test/app/demo/?_inputs_&region=%22Europe%22', 'session-b');
  assert.equal(requests(m).length, 2);
  assert.equal(m.window.location.search, '?_inputs_&region=%22Europe%22');
  assert.deepEqual(acks(m), [1]);

  // A late answer to the orphan must not overwrite the new session's URL.
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: orphan.value.requestId,
    purpose: 'sync',
    syncRevision: 4,
    url: 'https://hub.test/app/demo/?_inputs_=orphan',
  });
  assert.equal(m.window.location.search, '?_inputs_&region=%22Europe%22');
  assert.deepEqual(acks(m), [1]);
});

test('a link request the old session never answered fails at once after a reconnect', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const errors = [];
  m.window.addEventListener('shinyhub:bookmark:error', (event) => errors.push(event.detail));

  publishSync(m, 0, 'session-a');
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: { version: 1, requestId: 'copy-1', include: ['region'] },
  }));
  assert.equal(requests(m).length, 1);

  await syncWith(m, 1, 'https://hub.test/app/demo/?_inputs_&region=%22Europe%22', 'session-b');

  assert.equal(errors.length, 1, 'the visitor hears about the lost request without waiting it out');
  assert.equal(errors[0].requestId, 'copy-1');
  assert.equal(errors[0].code, 'session_changed');
  assert.equal(requests(m).length, 2, 'the new session syncs without queueing behind it');
  assert.equal(m.window.location.search, '?_inputs_&region=%22Europe%22');
});

test('capabilities from the same session still discard a stale revision', async () => {
  const m = mountBridge();
  m.inputs.length = 0;

  await syncWith(m, 3, 'https://hub.test/app/demo/?_inputs_&region=%22Asia%22', 'session-a');
  publishSync(m, 2, 'session-a');
  await flush(m.window, 350);

  assert.equal(requests(m).length, 1, 'a lower revision from the live session is stale');
});

test('initial capabilities do not rewrite a clean app URL', async () => {
  const m = mountBridge();
  m.inputs.length = 0;

  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: false,
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  });

  await flush(m.window, 350);
  assert.equal(m.inputs.length, 0);
  assert.equal(m.window.location.search, '');
});

test('rapid filter changes coalesce into one URL request', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const message = (value) => ({
    version: 1,
    store: 'url',
    autoSync: true,
    fields: [{ id: 'region', label: 'Region', value }],
  });

  m.handlers['shinyhub-bookmark-capabilities'](message('Europe'));
  await flush(m.window, 100);
  m.handlers['shinyhub-bookmark-capabilities'](message('Americas'));
  await flush(m.window, 100);
  m.handlers['shinyhub-bookmark-capabilities'](message('Asia'));
  await flush(m.window, 350);

  assert.equal(requests(m).length, 1);
  assert.match(requests(m)[0].value.requestId, /^url-sync-/);
});

test('manual selective links wait for an in-flight URL sync', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    fields: [{ id: 'region', label: 'Region', value: 'Americas' }],
  });
  await flush(m.window, 350);
  const syncRequest = requests(m)[0].value;
  const manualRequest = {
    version: 1,
    requestId: 'request-manual',
    include: ['region'],
  };

  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: manualRequest,
  }));
  assert.equal(requests(m).length, 1, 'manual creation raced the background request');

  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: syncRequest.requestId,
    url: 'https://hub.test/app/demo/?_inputs_=synced',
  });

  assert.equal(requests(m).length, 2);
  assert.equal(requests(m)[1].value.requestId, 'request-manual');
});

test('a queued link request replaced by a newer one is told it was superseded', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    fields: [{ id: 'region', label: 'Region', value: 'Americas' }],
  });
  await flush(m.window, 350);
  const syncRequest = requests(m)[0].value;
  const errors = [];
  m.window.addEventListener('shinyhub:bookmark:error', (event) => errors.push(event.detail));

  for (const requestId of ['first-manual', 'second-manual']) {
    m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
      detail: { version: 1, requestId, include: ['region'] },
    }));
  }

  assert.deepEqual(errors.map((error) => [error.requestId, error.code]), [
    ['first-manual', 'superseded'],
  ]);
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: syncRequest.requestId,
    url: 'https://hub.test/app/demo/?_inputs_=synced',
  });
  assert.deepEqual(requests(m).slice(1).map((entry) => entry.value.requestId), ['second-manual']);
});

test('automatic URL sync rejects a different origin or app path', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const requestSync = async (url) => {
    m.handlers['shinyhub-bookmark-capabilities']({
      version: 1,
      store: 'url',
      autoSync: true,
      fields: [{ id: 'region', label: 'Region', value: 'Americas' }],
    });
    await flush(m.window, 350);
    const request = m.inputs.at(-1).value;
    m.handlers['shinyhub-bookmark-result']({ version: 1, requestId: request.requestId, url });
  };

  await requestSync('https://elsewhere.test/app/demo/?_inputs_=unsafe');
  assert.equal(m.window.location.search, '');
  await requestSync('https://hub.test/app/other/?_inputs_=unsafe');
  assert.equal(m.window.location.search, '');
});

test('a stale sync result is discarded and the latest revision is saved immediately', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const capability = (revision, value) => ({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: revision,
    fields: [{ id: 'region', label: 'Region', value }],
  });

  m.handlers['shinyhub-bookmark-capabilities'](capability(1, 'Europe'));
  await flush(m.window, 350);
  const first = requests(m)[0].value;
  m.handlers['shinyhub-bookmark-capabilities'](capability(2, 'Asia'));
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    purpose: 'sync',
    requestId: first.requestId,
    syncRevision: 1,
    url: 'https://hub.test/app/demo/?_inputs_=stale',
  });

  await flush(m.window, 10);
  assert.equal(m.window.location.search, '');
  assert.equal(requests(m).length, 2);
  const latest = requests(m)[1].value;
  assert.equal(latest.syncRevision, 2);

  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    purpose: 'sync',
    requestId: latest.requestId,
    syncRevision: 2,
    url: 'https://hub.test/app/demo/?_inputs_=latest',
  });
  assert.equal(m.window.location.search, '?_inputs_=latest');
});

test('republishing the same revision does not discard its in-flight result', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const capability = {
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: 4,
    fields: [{ id: 'region', label: 'Region', value: 'Asia' }],
  };
  m.handlers['shinyhub-bookmark-capabilities'](capability);
  await flush(m.window, 350);
  const active = requests(m)[0].value;
  m.handlers['shinyhub-bookmark-capabilities'](capability);
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    purpose: 'sync',
    requestId: active.requestId,
    syncRevision: 4,
    url: 'https://hub.test/app/demo/?_inputs_=same-revision',
  });
  await flush(m.window, 10);

  assert.equal(m.window.location.search, '?_inputs_=same-revision');
  assert.equal(requests(m).length, 1);
});

test('a transient sync error retries once, reports failure, and recovers on a later change', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const statuses = [];
  m.window.addEventListener('shinyhub:bookmark:sync-status', (event) => {
    statuses.push(event.detail.state);
  });
  const capability = (revision) => ({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: revision,
    fields: [{ id: 'region', label: 'Region', value: String(revision) }],
  });

  m.handlers['shinyhub-bookmark-capabilities'](capability(1));
  await flush(m.window, 350);
  m.handlers['shinyhub-bookmark-error']({
    version: 1,
    purpose: 'sync',
    requestId: requests(m)[0].value.requestId,
    code: 'serialization_failed',
  });
  await flush(m.window, 800);
  assert.equal(requests(m).length, 2);
  m.handlers['shinyhub-bookmark-error']({
    version: 1,
    purpose: 'sync',
    requestId: requests(m)[1].value.requestId,
    code: 'serialization_failed',
  });
  assert.deepEqual(statuses, ['pending', 'error']);

  m.handlers['shinyhub-bookmark-capabilities'](capability(2));
  await flush(m.window, 350);
  const recovered = requests(m)[2].value;
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    purpose: 'sync',
    requestId: recovered.requestId,
    syncRevision: 2,
    url: 'https://hub.test/app/demo/?_inputs_=recovered',
  });
  assert.deepEqual(statuses, ['pending', 'error', 'pending', 'saved']);
  assert.equal(m.window.location.search, '?_inputs_=recovered');
});

test('a sync rejected while the view loads is not retried and recovers once the view is ready', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const statuses = [];
  m.window.addEventListener('shinyhub:bookmark:sync-status', (event) => {
    statuses.push(event.detail.state);
  });
  const capability = (revision) => ({
    version: 1,
    store: 'url',
    pendingSync: true,
    syncReady: true,
    syncRevision: revision,
    fields: [{ id: 'period', label: 'Period', value: String(revision) }],
  });

  m.handlers['shinyhub-bookmark-capabilities'](capability(1));
  await flush(m.window, 350);
  assert.equal(requests(m).length, 1);
  m.handlers['shinyhub-bookmark-error']({
    version: 1,
    purpose: 'sync',
    requestId: requests(m)[0].value.requestId,
    code: 'invalid_selection',
    message: 'The bookmarked view is still loading.',
    fields: ['daterange'],
  });
  await flush(m.window, 800);
  assert.equal(requests(m).length, 1, 'a selection rejection is not retried blindly');
  assert.equal(statuses.at(-1), 'error');

  m.handlers['shinyhub-bookmark-capabilities'](capability(2));
  await flush(m.window, 350);
  assert.equal(requests(m).length, 2, 'the next ready capabilities start a fresh sync');
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    purpose: 'sync',
    requestId: requests(m)[1].value.requestId,
    syncRevision: 2,
    url: 'https://hub.test/app/demo/?_inputs_&period=%22custom%22',
  });
  assert.equal(statuses.at(-1), 'saved');
});

test('a manual link rejection reaches the switcher with the field IDs it names', () => {
  const m = mountBridge();
  const errors = [];
  m.window.addEventListener('shinyhub:bookmark:error', (event) => errors.push(event.detail));
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: { version: 1, requestId: 'manual-1', include: ['daterange'] },
  }));
  m.handlers['shinyhub-bookmark-error']({
    version: 1,
    requestId: 'manual-1',
    code: 'invalid_selection',
    message: 'The available bookmark fields changed. Review the selection and try again.',
    fields: ['daterange'],
  });
  assert.equal(errors.length, 1);
  assert.deepEqual(errors[0].fields, ['daterange']);
});

test('a thrown Shiny input dispatch cannot wedge later manual link requests', () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const errors = [];
  m.window.addEventListener('shinyhub:bookmark:error', (event) => errors.push(event.detail));
  m.setThrowOnInput(true);
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: { version: 1, requestId: 'first', include: ['region'] },
  }));
  assert.equal(errors[0].code, 'dispatch_failed');

  m.setThrowOnInput(false);
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: { version: 1, requestId: 'second', include: ['region'] },
  }));
  assert.equal(requests(m)[0].value.requestId, 'second');
});

test('manual request IDs that resemble sync IDs are still forwarded', () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const results = [];
  m.window.addEventListener('shinyhub:bookmark:result', (event) => results.push(event.detail));
  const detail = { version: 1, requestId: 'url-sync-user-choice', include: ['region'] };
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', { detail }));
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: detail.requestId,
    url: 'https://hub.test/app/demo/?_inputs_=manual',
  });
  assert.equal(results.length, 1);
});

test('reserved background fields are stripped from manual create events', () => {
  const m = mountBridge();
  m.inputs.length = 0;
  const results = [];
  m.window.addEventListener('shinyhub:bookmark:result', (event) => results.push(event.detail));
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: {
      version: 1,
      requestId: 'manual-reserved',
      include: ['region'],
      purpose: 'sync',
      syncRevision: 99,
    },
  }));
  const sent = requests(m)[0].value;
  assert.equal(sent.purpose, undefined);
  assert.equal(sent.syncRevision, undefined);
  m.handlers['shinyhub-bookmark-result']({
    version: 1,
    requestId: sent.requestId,
    url: 'https://hub.test/app/demo/?_inputs_=manual',
  });
  assert.equal(results.length, 1);
});

test('queued links keep the conditional fields visible when copy was clicked', async () => {
  const m = mountBridge({ timeoutMap: { 300: 0 } });
  const period = { id: 'period', label: 'Period', value: 'This week' };
  const publish = (revision, fields, conditionalFields) => m.handlers['shinyhub-bookmark-capabilities']({
    version: 1, store: 'url', autoSync: true, syncRevision: revision, fields, conditionalFields,
  });
  publish(1, [period], []);
  await flush(m.window);
  const sync = requests(m)[0].value;
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: { version: 1, requestId: 'clicked-on-preset', include: ['period'] },
  }));
  assert.equal(requests(m).length, 1);
  publish(2, [
    { ...period, value: 'Custom' },
    { id: 'daterange', label: 'Date range', value: 'Dec 1 to 5', requires: ['period'] },
  ], ['daterange']);
  m.handlers['shinyhub-bookmark-result']({
    version: 1, requestId: sync.requestId, url: 'https://hub.test/app/demo/',
  });
  const manual = requests(m)[1].value;
  assert.equal(manual.requestId, 'clicked-on-preset');
  assert.deepEqual(Array.from(manual.conditionalFields), []);
  assert.deepEqual(Array.from(manual.include), ['period']);
});

test('a queued manual request receives an error when its own deadline expires', async () => {
  const m = mountBridge({ timeoutMap: { 3000: 10, 7000: 15 } });
  m.inputs.length = 0;
  const errors = [];
  m.window.addEventListener('shinyhub:bookmark:error', (event) => errors.push(event.detail));
  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: 1,
    fields: [{ id: 'region', label: 'Region', value: 'Europe' }],
  });
  await flush(m.window, 350);
  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:create', {
    detail: { version: 1, requestId: 'queued-manual', include: ['region'] },
  }));
  await flush(m.window, 40);

  assert.equal(requests(m).length, 2);
  assert.equal(requests(m)[1].value.requestId, 'queued-manual');
  assert.equal(errors.at(-1).requestId, 'queued-manual');
  assert.equal(errors.at(-1).code, 'request_timeout');
});

test('legal field IDs inherited by ordinary objects remain bookmarkable', async () => {
  const m = mountBridge();
  m.inputs.length = 0;
  m.handlers['shinyhub-bookmark-capabilities']({
    version: 1,
    store: 'url',
    autoSync: true,
    syncRevision: 1,
    fields: [{ id: 'constructor', label: 'Constructor', value: 'A' }],
  });
  await flush(m.window, 350);
  assert.deepEqual(Array.from(requests(m)[0].value.include), ['constructor']);
});

test('switcher discovery asks Shiny to republish capabilities', () => {
  const m = mountBridge();
  m.inputs.length = 0;

  m.window.dispatchEvent(new m.window.CustomEvent('shinyhub:bookmark:discover', {
    detail: { version: 1, source: 'shinyhub' },
  }));

  assert.equal(m.inputs.length, 1);
  assert.equal(m.inputs[0].id, '.shinyhub_bookmark_discover');
  assert.equal(m.inputs[0].value.version, 1);
  assert.equal(m.inputs[0].options.priority, 'event');
});

test('the bridge ignores protocol versions it does not understand', () => {
  const m = mountBridge();
  const received = [];
  m.window.addEventListener('shinyhub:bookmark:result', (event) => received.push(event.detail));

  m.handlers['shinyhub-bookmark-result']({ version: 2, requestId: 'future', url: 'https://example.test' });

  assert.deepEqual(received, []);
});

test('the bridge installs when Shiny becomes available after the dependency loads', async () => {
  const dom = new JSDOM('<!doctype html><body></body>', {
    runScripts: 'dangerously',
    url: 'https://hub.test/app/demo/',
  });
  const script = dom.window.document.createElement('script');
  script.textContent = source;
  dom.window.document.body.appendChild(script);
  const handlers = {};
  const inputs = [];
  dom.window.Shiny = {
    addCustomMessageHandler(name, handler) { handlers[name] = handler; },
    setInputValue(id, value, options) { inputs.push({ id, value, options }); },
  };

  await flush(dom.window, 120);

  assert.equal(typeof handlers['shinyhub-bookmark-capabilities'], 'function');
  assert.ok(inputs.some((entry) => entry.id === '.shinyhub_bookmark_discover'));
  dom.window.close();
});

test('an initial discovery dispatch failure retries without disabling the bridge', async () => {
  const m = mountBridge({ throwOnInput: true });
  m.setThrowOnInput(false);
  await flush(m.window, 120);

  assert.equal(typeof m.handlers['shinyhub-bookmark-capabilities'], 'function');
  assert.ok(m.inputs.some((entry) => entry.id === '.shinyhub_bookmark_discover'));
});


test('unchanged filter events get server acknowledgement without value comparison', async () => {
 const m = mountBridge({ timeoutMap: { 300: 0 } });
 const caps = { version: 1, store: 'url', session: 's1', pendingSync: true, syncReady: true,
  registeredInputs: ['region'], observedBrowserRevision: 0, syncRevision: 0, syncFields: [], fields: [] };
 m.handlers['shinyhub-bookmark-capabilities'](caps);
 await flush(m.window, 10);
 const initial = requests(m).at(-1).value;
 m.handlers['shinyhub-bookmark-result']({version:1,purpose:'sync',requestId:initial.requestId,url:'/app/demo/'});
 m.window.document.dispatchEvent(new m.window.CustomEvent('shiny:inputchanged', {detail:{name:'region',value:'Europe'}}));
 const counter = m.inputs.filter(e => e.id === '.shinyhub_bookmark_browser_revision').at(-1);
 assert.equal(counter.value, 1);
 assert.equal(counter.options, undefined, 'counter outran the original input batch');
 m.handlers['shinyhub-bookmark-capabilities']({...caps, observedBrowserRevision:1});
 await flush(m.window, 10);
 assert.equal(requests(m).length, 2, 'same-value event left the page permanently pending');
});

test('a DOM edit awaiting blur stays pending even when the server acknowledges older changes', async () => {
 const m = mountBridge({ timeoutMap: { 300: 0 } });
 const caps = {version:1,store:'url',session:'s1',pendingSync:true,syncReady:true,registeredInputs:['region'],observedBrowserRevision:0,syncRevision:0,syncFields:[],fields:[]};
 m.handlers['shinyhub-bookmark-capabilities'](caps);
 await flush(m.window,10);
 const initial=requests(m).at(-1).value;
 m.handlers['shinyhub-bookmark-result']({version:1,purpose:'sync',requestId:initial.requestId,url:'/app/demo/'});
 const input=m.window.document.createElement('input');input.id='region';m.window.document.body.appendChild(input);
 input.dispatchEvent(new m.window.Event('input',{bubbles:true}));
 m.handlers['shinyhub-bookmark-capabilities']({...caps,observedBrowserRevision:1});
 await flush(m.window,10);
 assert.equal(requests(m).length,1);
 m.window.document.dispatchEvent(new m.window.CustomEvent('shiny:inputchanged',{detail:{name:'region',value:'Asia'}}));
 m.handlers['shinyhub-bookmark-capabilities']({...caps,observedBrowserRevision:2});
 await flush(m.window,10);
 assert.equal(requests(m).length,2);
});


test('late capabilities cannot lower the observed browser revision in the same session', async () => {
 const m=mountBridge({timeoutMap:{300:0}});
 const caps={version:1,store:'url',session:'s1',pendingSync:true,syncReady:true,registeredInputs:['region'],observedBrowserRevision:0,syncRevision:0,syncFields:[],fields:[]};
 m.handlers['shinyhub-bookmark-capabilities'](caps);await flush(m.window,10);
 const initial=requests(m).at(-1).value;
 m.handlers['shinyhub-bookmark-result']({version:1,purpose:'sync',requestId:initial.requestId,url:'/app/demo/'});
 m.window.document.dispatchEvent(new m.window.CustomEvent('shiny:inputchanged',{detail:{name:'region',value:'Asia'}}));
 m.handlers['shinyhub-bookmark-capabilities']({...caps,observedBrowserRevision:1,syncRevision:1,autoSync:true});
 m.handlers['shinyhub-bookmark-capabilities']({...caps,observedBrowserRevision:0,syncRevision:1,autoSync:true});
 await flush(m.window,10);
 assert.equal(requests(m).length,2,'late acknowledgement stranded a clean input');
});

for (const jquery of [false, true]) {
  test(`connected discovery follows Shiny init (${jquery ? 'jQuery' : 'native'})`, async () => {
    const m = mountBridge({ jquery });
    m.inputs.length = 0;
    // Shiny 1.8 onopen dispatches connected synchronously, then sends init.
    m.window.document.dispatchEvent(new m.window.Event('shiny:connected'));
    assert.equal(m.inputs.length, 0, 'discovery sent update before init');
    m.inputs.push({ id: 'init' });
    await flush(m.window);
    assert.deepEqual(m.inputs.map(entry => entry.id), ['init', '.shinyhub_bookmark_discover']);
  });
}


test('commit trigger stays pending while draft filters stay saved', async () => {
  const m = mountBridge({ timeoutMap: { 300: 0 } });
  const statuses = [];
  m.window.addEventListener('shinyhub:bookmark:sync-status', e => statuses.push(e.detail));
  m.handlers['shinyhub-bookmark-capabilities']({ version: 1, store: 'url', session: 's1',
    autoSync: true, pendingSync: true, syncReady: true, registeredInputs: ['apply'],
    observedBrowserRevision: 0, syncRevision: 1, syncFields: ['region'],
    fields: [{ id: 'region', label: 'Region', value: 'US' }],
  });
  await flush(m.window, 10);
  m.handlers['shinyhub-bookmark-result']({ version: 1, purpose: 'sync',
    requestId: requests(m)[0].value.requestId, url: 'https://hub.test/app/demo/?_inputs_&region=US' });
  m.window.document.dispatchEvent(new m.window.CustomEvent('shiny:inputchanged', {
    detail: { name: 'region', value: 'APAC' },
  }));
  assert.equal(statuses.at(-1).state, 'saved');
  m.window.document.dispatchEvent(new m.window.CustomEvent('shiny:inputchanged', {
    detail: { name: 'apply', value: 1 },
  }));
  assert.equal(statuses.at(-1).state, 'pending');
});
