import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createMetricsController } from '../static/metrics-controller.js';

// tick() chains two awaits (fetch, then resp.json()); a single macrotask
// flush lets both microtask hops resolve before we assert.
function flush() {
  return new Promise((resolve) => setImmediate(resolve));
}

test('onError fires per target slug when the batch endpoint returns non-2xx', async () => {
  global.fetch = async () => ({ ok: false, status: 401, json: async () => ({}) });
  const errors = [];
  const metrics = createMetricsController({
    intervalMs: 100000,
    onMetrics: () => {},
    onError: (slug, err) => errors.push({ slug, message: err.message }),
  });
  metrics.setTargets(['demo', 'other']);
  await flush();
  metrics.stop();
  assert.equal(errors.length, 2, 'onError must fire once per polled slug');
  assert.deepEqual(errors.map((e) => e.slug).sort(), ['demo', 'other']);
  assert.match(errors[0].message, /401/);
});

test('onError fires on a fetch throw (network failure)', async () => {
  global.fetch = async () => {
    throw new Error('network down');
  };
  const errors = [];
  const metrics = createMetricsController({
    intervalMs: 100000,
    onMetrics: () => {},
    onError: (slug, err) => errors.push({ slug, message: err.message }),
  });
  metrics.setTargets(['demo']);
  await flush();
  metrics.stop();
  assert.equal(errors.length, 1);
  assert.equal(errors[0].slug, 'demo');
  assert.equal(errors[0].message, 'network down');
});

test('a successful poll calls onMetrics and never onError', async () => {
  global.fetch = async () => ({
    ok: true,
    status: 200,
    json: async () => ({ metrics: { demo: { cpu_percent: 1 } } }),
  });
  const seen = [];
  let errorCalls = 0;
  const metrics = createMetricsController({
    intervalMs: 100000,
    onMetrics: (slug, m) => seen.push([slug, m]),
    onError: () => errorCalls++,
  });
  metrics.setTargets(['demo']);
  await flush();
  metrics.stop();
  assert.equal(errorCalls, 0, 'a successful poll must not call onError');
  assert.equal(seen.length, 1);
  assert.equal(seen[0][0], 'demo');
});

// The app-detail page re-declares its metrics target on every render, including
// the in-place render of a tab switch. That must leave the running poller and
// the values already on screen alone; restarting it is what reset the header
// tiles to "—" on every tab click. Paired with the negative control below, so a
// "no extra poll" result cannot be a blind harness.
test('re-targeting the poller at the set it is already polling does not re-poll', async () => {
  let calls = 0;
  global.fetch = async () => {
    calls++;
    return { ok: true, status: 200, json: async () => ({ metrics: { demo: { cpu_percent: 1 } } }) };
  };
  const metrics = createMetricsController({ intervalMs: 100000, onMetrics: () => {} });
  metrics.setTargets(['demo']);
  await flush();
  assert.equal(calls, 1, 'the first target set polls immediately');

  metrics.setTargets(['demo']);
  await flush();
  metrics.stop();
  assert.equal(calls, 1, 'an unchanged target set must not re-poll');
});

test('a genuinely changed target set still polls immediately', async () => {
  const polled = [];
  global.fetch = async (url) => {
    polled.push(String(url));
    return { ok: true, status: 200, json: async () => ({ metrics: {} }) };
  };
  const metrics = createMetricsController({ intervalMs: 100000, onMetrics: () => {} });
  metrics.setTargets(['demo']);
  await flush();
  metrics.setTargets([]);
  metrics.setTargets(['other']);
  await flush();
  metrics.stop();
  assert.equal(polled.length, 2);
  assert.match(polled[1], /slugs=other/);
  assert.match(polled[1], /autoscale_load=1/);
});

test('a failing poll does not throw when onError is omitted', async () => {
  global.fetch = async () => ({ ok: false, status: 500, json: async () => ({}) });
  const metrics = createMetricsController({ intervalMs: 100000, onMetrics: () => {} });
  metrics.setTargets(['demo']);
  await flush();
  metrics.setTargets([]);
  metrics.stop();
});


test('manual refresh retries immediately and reports a missing app instead of silently preserving stale data', async () => {
  let calls = 0;
  global.fetch = async () => ({ ok: true, json: async () => (++calls === 1 ? { metrics: {} } : { metrics: { demo: { cpu_cores: 1 } } }) });
  const errors = [];
  const seen = [];
  const metrics = createMetricsController({ intervalMs: 100000, onMetrics: (slug, m) => seen.push(m), onError: (slug, e) => errors.push(e.message) });
  metrics.setTargets(['demo']);
  await flush();
  assert.deepEqual(errors, ['Metrics missing from response']);
  await metrics.refresh();
  metrics.stop();
  assert.equal(calls, 2);
  assert.equal(seen[0].cpu_cores, 1);
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((accept, fail) => { resolve = accept; reject = fail; });
  return { promise, resolve, reject };
}

test('retry cancels an older request and prevents its late body from replacing fresh measurements', async (t) => {
  const requests = [];
  global.fetch = (_url, options) => {
    const pending = deferred();
    requests.push({ ...pending, signal: options.signal });
    return pending.promise;
  };
  const seen = [];
  const errors = [];
  const metrics = createMetricsController({ intervalMs: 100000,
    onMetrics: (_slug, m) => seen.push(m.cpu_cores), onError: (_slug, e) => errors.push(e) });
  t.after(() => metrics.stop());
  metrics.setTargets(['demo']);
  const oldBody = deferred();
  requests[0].resolve({ ok: true, json: () => oldBody.promise });
  await flush();
  const retry = metrics.refresh();
  assert.equal(requests[0].signal.aborted, true);
  requests[1].resolve({ ok: true, json: async () => ({ metrics: { demo: { cpu_cores: 2 } } }) });
  await retry;
  oldBody.resolve({ metrics: { demo: { cpu_cores: 1 } } });
  await flush();
  assert.deepEqual(seen, [2]);
  assert.deepEqual(errors, []);
});

test('retargeting an active poll fetches immediately and discards the previous app response', async (t) => {
  const requests = [];
  global.fetch = (url, options) => {
    const pending = deferred();
    requests.push({ ...pending, url, signal: options.signal });
    return pending.promise;
  };
  const seen = [];
  const metrics = createMetricsController({ intervalMs: 100000, onMetrics: (slug) => seen.push(slug) });
  t.after(() => metrics.stop());
  metrics.setTargets(['demo']);
  metrics.setTargets(['other']);
  assert.equal(requests.length, 2);
  assert.match(requests[1].url, /slugs=other/);
  assert.equal(requests[0].signal.aborted, true);
  requests[1].resolve({ ok: true, json: async () => ({ metrics: { other: { cpu_cores: 2 } } }) });
  await flush();
  requests[0].resolve({ ok: true, json: async () => ({ metrics: { demo: { cpu_cores: 1 } } }) });
  await flush();
  assert.deepEqual(seen, ['other']);
});

test('stopping the poll aborts an in-flight fetch and suppresses its late failure', async () => {
  const pending = deferred();
  let signal;
  global.fetch = (_url, options) => { signal = options.signal; return pending.promise; };
  const seen = [], errors = [];
  const metrics = createMetricsController({ intervalMs: 100000,
    onMetrics: (...args) => seen.push(args), onError: (...args) => errors.push(args) });
  metrics.setTargets(['demo']);
  metrics.stop();
  assert.equal(signal.aborted, true);
  pending.reject(new Error('late network failure'));
  await flush();
  assert.deepEqual(seen, []);
  assert.deepEqual(errors, []);
});

test('clearing targets suppresses an in-flight successful response', async () => {
  const pending = deferred();
  global.fetch = () => pending.promise;
  const seen = [];
  const metrics = createMetricsController({ intervalMs: 100000, onMetrics: (...args) => seen.push(args) });
  metrics.setTargets(['demo']);
  metrics.setTargets([]);
  pending.resolve({ ok: true, json: async () => ({ metrics: { demo: { cpu_cores: 1 } } }) });
  await flush();
  assert.deepEqual(seen, []);
});

test('the same batch set in a different order preserves its in-flight poll', async (t) => {
  let calls = 0;
  const pending = deferred();
  global.fetch = () => { calls++; return pending.promise; };
  const seen = [];
  const metrics = createMetricsController({ intervalMs: 100000, onMetrics: slug => seen.push(slug) });
  t.after(() => metrics.stop());
  metrics.setTargets(['demo', 'other']);
  metrics.setTargets(['other', 'demo']);
  assert.equal(calls, 1);
  pending.resolve({ ok: true, json: async () => ({ metrics: { demo: {}, other: {} } }) });
  await flush();
  assert.deepEqual(seen, ['demo', 'other']);
});

test('onBatch fires once per completed poll, after every onMetrics call', async () => {
  global.fetch = async () => ({
    ok: true,
    status: 200,
    json: async () => ({ metrics: { a: { cpu_percent: 1 }, b: { cpu_percent: 2 }, c: { cpu_percent: 3 } } }),
  });
  const events = [];
  const metrics = createMetricsController({
    intervalMs: 100000,
    onMetrics: (slug) => events.push(`m:${slug}`),
    onBatch: (slugs) => events.push(`batch:${slugs.join(',')}`),
  });
  metrics.setTargets(['a', 'b', 'c']);
  await flush();
  metrics.stop();
  assert.deepEqual(events, ['m:a', 'm:b', 'm:c', 'batch:a,b,c']);
});

test('onBatch does not fire when the request fails', async () => {
  global.fetch = async () => ({ ok: false, status: 500, json: async () => ({}) });
  let batches = 0;
  const metrics = createMetricsController({
    intervalMs: 100000,
    onMetrics: () => {},
    onError: () => {},
    onBatch: () => batches++,
  });
  metrics.setTargets(['a']);
  await flush();
  metrics.stop();
  assert.equal(batches, 0);
});

function pendingPoll(t, stage) {
  t.mock.timers.enable({ apis: ['setInterval', 'setTimeout'] });
  const requests = [], seen = [], errors = [], batches = [];
  t.mock.method(globalThis, 'fetch', (_url, { signal }) => {
    const body = deferred();
    const response = { ok: true, json: () => body.promise };
    const headers = deferred();
    if (stage === 'body') headers.resolve(response);
    requests.push({ signal, finish(value) {
      headers.resolve(response);
      body.resolve({ metrics: { demo: { cpu_cores: value } } });
    } });
    return headers.promise;
  });
  const metrics = createMetricsController({
    intervalMs: 10000,
    onMetrics: (_slug, m) => seen.push(m.cpu_cores),
    onError: (slug) => errors.push(slug),
    onBatch: (slugs) => batches.push(slugs),
  });
  t.after(() => metrics.stop());
  metrics.setTargets(['demo']);
  return { metrics, requests, seen, errors, batches };
}

for (const stage of ['connection', 'body']) {
  test(`a slow ${stage} survives the next scheduled tick and polling continues`, async (t) => {
    const { requests, seen, errors, batches } = pendingPoll(t, stage);
    await flush();
    t.mock.timers.tick(10001);
    assert.equal(requests.length, 1, 'a scheduled tick must leave an active poll alone');
    assert.equal(requests[0].signal.aborted, false);
    requests[0].finish(1);
    await flush();
    assert.deepEqual(seen, [1]);
    assert.deepEqual(batches, [['demo']]);

    t.mock.timers.tick(9999);
    assert.equal(requests.length, 2, 'the next idle tick must start a new poll');
    requests[1].finish(2);
    await flush();
    assert.deepEqual(seen, [1, 2]);
    assert.deepEqual(errors, []);
  });

  test(`a stalled ${stage} reports one error and cannot overwrite a later poll`, async (t) => {
    const { requests, seen, errors, batches } = pendingPoll(t, stage);
    await flush();
    t.mock.timers.tick(14999);
    await flush();
    assert.deepEqual(errors, []);
    t.mock.timers.tick(1);
    await flush();
    assert.deepEqual(errors, ['demo']);
    assert.equal(requests[0].signal.aborted, true);
    assert.deepEqual(batches, []);

    t.mock.timers.tick(5000);
    assert.equal(requests.length, 2);
    requests[1].finish(2);
    await flush();
    requests[0].finish(1);
    await flush();
    assert.deepEqual(seen, [2]);
    assert.deepEqual(batches, [['demo']]);
    assert.deepEqual(errors, ['demo']);
  });
}

test('returning to a visible tab still replaces a pending poll immediately', async (t) => {
  const doc = new EventTarget();
  globalThis.document = doc;
  t.after(() => { delete globalThis.document; });
  const { requests, seen, errors } = pendingPoll(t, 'body');
  await flush();
  doc.hidden = true;
  doc.dispatchEvent(new Event('visibilitychange'));
  t.mock.timers.tick(10000);
  assert.equal(requests.length, 1);
  doc.hidden = false;
  doc.dispatchEvent(new Event('visibilitychange'));
  assert.equal(requests.length, 2);
  assert.equal(requests[0].signal.aborted, true);
  requests[0].finish(1);
  requests[1].finish(2);
  await flush();
  assert.deepEqual(seen, [2]);
  assert.deepEqual(errors, []);
});

test('a 401 is reported without waiting for the error body', async (t) => {
  const body = deferred();
  t.mock.method(globalThis, 'fetch', async () => ({ ok: false, status: 401, json: () => body.promise }));
  const errors = [];
  const metrics = createMetricsController({ onError: (_slug, err) => errors.push(err.message) });
  t.after(() => metrics.stop());
  metrics.setTargets(['demo']);
  await flush();
  assert.deepEqual(errors, ['status 401']);
});

test('invalid or stale samples cannot replace newer app readings, and other apps still refresh', async () => {
  const now = Date.now();
  const stamp = delta => new Date(now + delta).toISOString();
  let sample = { generated_at: stamp(-5000), cpu_cores: 1 };
  global.fetch = async () => ({ ok: true, json: async () => ({
    generated_at: stamp(0), metrics: { demo: sample, live: { cpu_cores: 3 } },
  }) });
  const errors = [], seen = [];
  const metrics = createMetricsController({
    onMetrics: (slug, m, captured) => seen.push([slug, m?.cpu_cores, captured]),
    onError: slug => errors.push(slug),
  });
  try {
    metrics.setTargets(['demo', 'live']);
    await flush();
    for (sample of [null, { generated_at: stamp(-120000) }, { generated_at: stamp(-10000) }, { generated_at: stamp(120000) }]) {
      await metrics.refresh();
    }
    sample = { generated_at: stamp(0), cpu_cores: 2 };
    await metrics.refresh();
    assert.deepEqual(seen.filter(([slug]) => slug === 'demo'), [['demo', 1, now - 5000], ['demo', 2, now]]);
    assert.equal(seen.filter(([slug]) => slug === 'live').length, 6);
    assert.deepEqual(errors, ['demo', 'demo', 'demo', 'demo']);
  } finally { metrics.stop(); }
});
