import { test } from 'node:test';
import assert from 'node:assert/strict';
import { buildOverviewModel, pulseOrder } from '../static/views/overview-model.js';

const MIB = 1024 * 1024;

test('host usage includes unlimited apps even when covered app-limit checks are cool', () => {
  const model = buildOverviewModel([{ slug: 'limited', status: 'running' }, { slug: 'free', status: 'running' }], {
    ...ready({ limited: { replicas: [replica(0, { rssMB: 128, memMB: 2048 })] }, free: { replicas: [replica(0, { rssMB: 7800, memMB: 0, cpuQuota: 0 })] } }),
    host: { cores: 4, memory_mb: 8192 },
  });
  assert.equal(model.resources.memory.used, 128 * MIB);
  assert.equal(model.resources.memory.usage.used, 7928 * MIB);
  assert.equal(model.resources.memory.usage.capacity, 8192 * MIB);
  assert.equal(model.resources.memory.usage.severity, 'critical');
  assert.equal(model.verdict.headline, 'App usage is nearing available capacity');
});

test('critical total app usage leads a simultaneous replica limit alert', () => {
  const apps = [{ slug: 'limited', name: 'Limited', status: 'running' }, { slug: 'free', status: 'running' }];
  const input = { ...ready({
    limited: { replicas: [replica(0, { rssMB: 500, memMB: 512 })] },
    free: { replicas: [replica(0, { rssMB: 7600, memMB: 0, cpuQuota: 0 })] },
  }), host: { cores: 4, memory_mb: 8192 } };
  const model = buildOverviewModel(apps, input);
  assert.equal(model.resources.hotspots[0].severity, 'critical');
  assert.equal(model.verdict.headline, 'App usage is nearing available capacity');
  assert.match(model.verdict.detail, /99% of available capacity \(2 of 2 replicas reporting\)/);
  const mixed = buildOverviewModel([...apps, { slug: 'failed', name: 'Failed app', status: 'crashed' }], input);
  assert.equal(mixed.verdict.headline, '1 app needs attention');
  assert.match(mixed.verdict.detail, /Failed app.*99% of available capacity/);
});

test('optional limits do not mask genuine unenforced-limit warnings', () => {
  const model = buildOverviewModel([{ slug: 'a', status: 'running' }], ready({ a: { replicas: [
    replica(0), replica(1, { memMB: 0, cpuQuota: 0 }), replica(2, { memoryEnforced: false }),
  ] } }));
  assert.equal(model.verdict.tone, 'warning');
  assert.equal(model.resources.state, 'partial');
  assert.equal(model.verdict.detail, 'Some configured app limits are not enforced.');
});

test('fully reporting mixed-limit apps with only optional gaps remain nominal', () => {
  const model = buildOverviewModel([{ slug: 'a', status: 'running' }], ready({ a: { replicas: [
    replica(0), replica(1, { memMB: 0, cpuQuota: 0 }),
  ] } }));
  assert.equal(model.resources.state, 'ready');
  assert.equal(model.verdict.tone, 'nominal');
  assert.equal(model.resources.memory.gaps[0].reason, 'unlimited');
});

test('invalid live measurements cannot read as idle replicas', () => {
  for (const value of ['', false, -1, null]) {
    const sample = { ...replica(0), cpu_percent: value, rss_bytes: value };
    const { resources } = buildOverviewModel([{ slug: 'a', status: 'running' }], ready({ a: { replicas: [sample] } }));
    assert.equal(resources.cpu.usage.state, 'unavailable');
    assert.equal(resources.memory.usage.state, 'unavailable');
  }
});

test('a successful replica sample omits zero RSS, while a failed sample has no reading', () => {
  const sample = replica(0);
  delete sample.rss_bytes;
  const memory = () => buildOverviewModel([{ slug: 'a', status: 'running' }],
    ready({ a: { replicas: [sample] } })).resources.memory.usage;
  assert.equal(memory().state, 'ready');
  assert.equal(memory().used, 0);
  sample.metrics_available = false;
  assert.equal(memory().state, 'unavailable');
});

test('coverage identifies missing memory without turning null into zero usage', () => {
  const sample = replica(0);
  sample.rss_bytes = null;
  const { resources } = buildOverviewModel([{ slug: 'a', status: 'running' }], ready({ a: { replicas: [sample] } }));
  assert.equal(resources.memory.coverage.observedReplicas, 0);
  assert.equal(resources.memory.fraction, null);
  assert.equal(resources.memory.gaps[0].reason, 'metrics');
  assert.equal(resources.cpu.gaps.length, 0);
});

test('coverage distinguishes unset, unknown and unenforced limits from missing samples', () => {
  const samples = [replica(0), replica(1, { memMB: 0 }), replica(2, { memoryEnforced: false }), replica(3)];
  samples[3].effective_memory_limit_mb = null;
  const { resources } = buildOverviewModel([{ slug: 'a', status: 'running' }], ready({ a: { replicas: samples } }));
  assert.deepEqual(resources.memory.gaps.map((gap) => gap.reason), ['unlimited', 'unenforced', 'unknown']);
  assert.equal(resources.memory.coverage.unknownCapacityReplicas, 1);
  assert.equal(resources.memory.coverage.unlimitedReplicas, 1);
});

test('usage-scale monitoring does not ask operators to set optional limits', () => {
  const { resources } = buildOverviewModel([{ slug: 'a', status: 'running' }], ready({
    a: { replicas: [replica(0, { memMB: 0, cpuQuota: 0 }), replica(1, { memMB: 0, cpuQuota: 0, metricsAvailable: false })] },
  }));
  assert.equal(resources.memory.scale, 'none');
  assert.deepEqual(resources.memory.gaps.map((gap) => gap.reason), ['metrics']);
});

test('capacity-blocked update does not mark a healthy app as needing attention', () => {
  const model = buildOverviewModel([
    { slug: 'a', status: 'running', deploy_count: 1, last_deployment_status: 'blocked' },
  ], ready({ a: { status: 'running', replicas: [replica(0)] } }));
  assert.equal(model.verdict.tone, 'nominal');
  assert.equal(model.counts.healthy, 1);
});

function replica(index, { cpu = 0, rssMB = 0, memMB = 512, cpuQuota = 100,
  metricsAvailable = true, memoryEnforced = true, cpuEnforced = true } = {}) {
  return {
    index,
    status: 'running',
    metrics_available: metricsAvailable,
    cpu_percent: cpu,
    rss_bytes: rssMB * MIB,
    effective_memory_limit_mb: memMB,
    effective_cpu_quota_percent: cpuQuota,
    memory_limit_enforced: memoryEnforced,
    cpu_quota_enforced: cpuEnforced,
    resource_enforcement_known: true,
  };
}

function ready(metrics, generatedAt = '2026-08-18T09:00:00Z') {
  return { state: 'ready', metrics, generatedAt };
}

test('buildOverviewModel: empty fleet is neutral and not presented as healthy', () => {
  const m = buildOverviewModel([], {});
  assert.equal(m.total, 0);
  assert.equal(m.verdict.tone, 'empty');
  assert.equal(m.verdict.headline, 'Fleet not configured');
});

test('buildOverviewModel: healthy fleet is nominal with a one-line summary', () => {
  const apps = [
    { slug: 'a', status: 'running' },
    { slug: 'b', status: 'running' },
    { slug: 'c', status: 'hibernated' },
  ];
  const m = buildOverviewModel(apps, ready({
    a: { status: 'running', replicas: [replica(0)] },
    b: { status: 'running', replicas: [replica(0)] },
  }));
  assert.equal(m.verdict.tone, 'nominal');
  assert.equal(m.verdict.headline, 'App health is stable');
  assert.equal(m.counts.healthy, 2);
  assert.equal(m.counts.sleeping, 1);
  assert.match(m.verdict.detail, /3 apps/);
  assert.match(m.verdict.detail, /1 sleeping/);
});

test('buildOverviewModel: crashed/degraded/failed-deploy apps drive a critical verdict; an intentionally-stopped app does not', () => {
  const apps = [
    { slug: 'ok', status: 'running' },
    { slug: 'boom', name: 'Boom', status: 'crashed' },
    { slug: 'lost', status: 'degraded' },
    // A failed deployment leaves the app "stopped"; it still needs attention.
    { slug: 'flop', status: 'stopped', last_deployment_status: 'failed', deploy_count: 0 },
    // Intentionally stopped after a good deploy: idle, NOT attention.
    { slug: 'paused', status: 'stopped', last_deployment_status: 'succeeded' },
  ];
  const m = buildOverviewModel(apps, {});
  assert.equal(m.verdict.tone, 'critical');
  assert.equal(m.verdict.headline, '3 apps need attention');
  assert.equal(m.attention.length, 3);
  assert.equal(m.counts.stopped, 1); // the intentionally-stopped app
  assert.equal(m.attention.find((a) => a.slug === 'boom').reason, 'Crashed on startup');
  assert.equal(m.attention.find((a) => a.slug === 'flop').reason, 'First deployment failed');
  assert.equal(m.attention.find((a) => a.slug === 'lost').reason, 'Replicas lost');
});

test('buildOverviewModel: segments cover every bucket in a stable order', () => {
  const m = buildOverviewModel([{ slug: 'a', status: 'running' }], {});
  assert.deepEqual(m.segments.map((s) => s.key), pulseOrder);
  assert.equal(m.segments.find((s) => s.key === 'healthy').count, 1);
});

test('buildOverviewModel: uses resolved limits and stable units in fleet denominators', () => {
  const apps = [{ slug: 'a', status: 'running' }, { slug: 'b', status: 'running' }];
  const m = buildOverviewModel(apps, ready({
    a: { status: 'running', replicas: [replica(0, { cpu: 40, rssMB: 200, memMB: 512, cpuQuota: 100 })] },
    b: { status: 'running', replicas: [replica(0, { cpu: 50, rssMB: 300, memMB: 1024, cpuQuota: 200 })] },
  }));
  assert.equal(m.resources.cpu.used, 90);
  assert.equal(m.resources.cpu.capacity, 300);
  assert.equal(m.resources.memory.used, 500 * MIB);
  assert.equal(m.resources.memory.capacity, 1536 * MIB);
  assert.equal(m.resources.cpu.coverage.coveredReplicas, 2);
  assert.equal(m.resources.state, 'ready');
});

test('buildOverviewModel: an idle running replica counts and genuine zero remains observable', () => {
  const apps = [{ slug: 'idle', status: 'running' }];
  const m = buildOverviewModel(apps, ready({ idle: { status: 'running', replicas: [replica(0)] } }));
  assert.equal(m.resources.runningApps, 1);
  assert.equal(m.resources.runningReplicas, 1);
  assert.equal(m.resources.cpu.observedUsed, 0);
  assert.equal(m.resources.memory.observedUsed, 0);
  assert.equal(m.resources.state, 'ready');
});

test('buildOverviewModel: request failure is unavailable, never synthetic zero', () => {
  const apps = [{ slug: 'a', status: 'running', replicas: 1 }];
  const m = buildOverviewModel(apps, { state: 'unavailable', metrics: {}, generatedAt: null });
  assert.equal(m.resources.state, 'unavailable');
  assert.equal(m.resources.cpu.fraction, null);
  assert.equal(m.resources.memory.fraction, null);
  assert.equal(m.verdict.headline, 'Resource metrics unavailable');
});

test('buildOverviewModel: stale state preserves last good values and timestamp', () => {
  const metrics = { a: { status: 'running', replicas: [replica(0, { cpu: 25, rssMB: 128 })] } };
  const m = buildOverviewModel([{ slug: 'a', status: 'running' }], {
    state: 'stale', metrics, generatedAt: '2026-08-18T08:59:00Z',
  });
  assert.equal(m.resources.state, 'stale');
  assert.equal(m.resources.cpu.used, 25);
  assert.equal(m.resources.generatedAt, '2026-08-18T08:59:00Z');
  assert.equal(m.verdict.headline, 'Resource data is stale');
});

// Failed enforcement must remain actionable even when no limit is enforced.
// Usage is independently measurable and retains its own complete status.
test('buildOverviewModel: unenforced limits retain coverage guidance alongside measured usage', () => {
  const apps = [
    { slug: 'unlimited', name: 'Unlimited', status: 'running' },
    { slug: 'unenforced', name: 'Unenforced', status: 'running' },
  ];
  const m = buildOverviewModel(apps, ready({
    unlimited: { status: 'running', replicas: [replica(0, { rssMB: 300, memMB: 0, cpuQuota: 0 })] },
    unenforced: { status: 'running', replicas: [replica(0, { rssMB: 100, memoryEnforced: false, cpuEnforced: false })] },
  }));
  assert.equal(m.resources.scale, 'none');
  assert.equal(m.resources.memory.scale, 'none');
  assert.equal(m.resources.state, 'partial');
  assert.equal(m.resources.memory.usage.state, 'ready');
  assert.deepEqual(m.resources.memory.gaps.map((gap) => gap.reason), ['unenforced']);
  assert.equal(m.resources.memory.coverage.unlimitedReplicas, 1);
  assert.equal(m.resources.memory.coverage.unenforcedReplicas, 1);
  assert.equal(m.resources.memory.capacity, 0);
  // Usage is real and shown; a fraction of nothing is not invented.
  assert.equal(m.resources.memory.used, 400 * MIB);
  assert.equal(m.resources.memory.fraction, null);
  assert.equal(m.resources.memory.severity, 'normal');
  assert.equal(m.verdict.headline, 'Resource coverage is partial');
  assert.equal(m.resources.topConsumers.kind, 'memory');
  assert.deepEqual(m.resources.topConsumers.items.map((i) => i.slug), ['unlimited', 'unenforced']);
  assert.equal(m.resources.topConsumers.items[0].fraction, 0.75);
});

test('buildOverviewModel: host capacity supplies the denominator when no app carries a limit', () => {
  const apps = [{ slug: 'a', name: 'A', status: 'running' }];
  const m = buildOverviewModel(apps, {
    ...ready({ a: { status: 'running', replicas: [replica(0, { cpu: 150, rssMB: 2048, memMB: 0, cpuQuota: 0 })] } }),
    host: { cores: 4, cores_source: 'affinity', memory_mb: 8192, memory_source: 'host-total' },
  });
  assert.equal(m.resources.scale, 'host');
  assert.equal(m.resources.cpu.scale, 'host');
  assert.equal(m.resources.cpu.capacity, 400);
  assert.equal(m.resources.cpu.capacitySource, 'affinity');
  assert.equal(m.resources.cpu.fraction, 0.375);
  assert.equal(m.resources.memory.capacity, 8192 * MIB);
  assert.equal(m.resources.memory.fraction, 0.25);
  assert.equal(m.resources.memory.severity, 'normal');
  // There is no per-replica denominator on this scale, so no replica can be
  // named as the peak.
  assert.equal(m.resources.memory.peakFraction, null);
  assert.equal(m.resources.state, 'ready');
  assert.equal(m.verdict.headline, 'App health is stable');
});

test('buildOverviewModel: host scale still raises a verdict when the box is nearly full', () => {
  const apps = [{ slug: 'a', name: 'A', status: 'running' }];
  const m = buildOverviewModel(apps, {
    ...ready({ a: { status: 'running', replicas: [replica(0, { rssMB: 7900, memMB: 0, cpuQuota: 0 })] } }),
    host: { cores: 4, cores_source: 'affinity', memory_mb: 8192, memory_source: 'host-total' },
  });
  assert.equal(m.resources.memory.severity, 'critical');
  assert.equal(m.verdict.tone, 'critical');
  assert.equal(m.verdict.headline, 'App usage is nearing available capacity');
  assert.match(m.verdict.detail, /Reported app memory is at 96% of available capacity/);
});

test('buildOverviewModel: a host that reports cores but not memory scales only CPU', () => {
  const apps = [{ slug: 'a', name: 'A', status: 'running' }];
  const m = buildOverviewModel(apps, {
    ...ready({ a: { status: 'running', replicas: [replica(0, { cpu: 100, rssMB: 512, memMB: 0, cpuQuota: 0 })] } }),
    host: { cores: 2, cores_source: 'cgroup-quota' },
  });
  assert.equal(m.resources.cpu.scale, 'host');
  assert.equal(m.resources.cpu.fraction, 0.5);
  assert.equal(m.resources.memory.scale, 'none');
  assert.equal(m.resources.memory.capacity, 0);
  assert.equal(m.resources.memory.fraction, null);
  // One row on the host scale is enough to make this a host-scale panel.
  assert.equal(m.resources.scale, 'host');
});

// A limit on one app is still an allocation to measure, so the panel keeps
// answering the pressure question and keeps saying that coverage is partial.
test('buildOverviewModel: one limited app keeps the whole panel on the limits scale', () => {
  const apps = [{ slug: 'limited', status: 'running' }, { slug: 'free', status: 'running' }];
  const m = buildOverviewModel(apps, {
    ...ready({
      limited: { status: 'running', replicas: [replica(0, { rssMB: 100, memMB: 512 })] },
      free: { status: 'running', replicas: [replica(0, { rssMB: 100, memMB: 0, cpuQuota: 0 })] },
    }),
    host: { cores: 4, cores_source: 'affinity', memory_mb: 8192, memory_source: 'host-total' },
  });
  assert.equal(m.resources.scale, 'limits');
  assert.equal(m.resources.memory.scale, 'limits');
  assert.equal(m.resources.memory.capacity, 512 * MIB);
  assert.equal(m.resources.state, 'ready');
  assert.equal(m.verdict.tone, 'nominal');
  assert.equal(m.verdict.headline, 'App health is stable');
  assert.equal(m.resources.topConsumers, null);
});

test('buildOverviewModel: top consumers rank by memory and stop at three', () => {
  const sizes = [{ slug: 'e', mb: 50 }, { slug: 'a', mb: 400 }, { slug: 'd', mb: 100 },
    { slug: 'b', mb: 300 }, { slug: 'c', mb: 200 }];
  const apps = sizes.map((s) => ({ slug: s.slug, name: s.slug.toUpperCase(), status: 'running' }));
  const metrics = Object.fromEntries(sizes.map((s) => [s.slug, {
    status: 'running', replicas: [replica(0, { rssMB: s.mb, memMB: 0, cpuQuota: 0 })],
  }]));
  const m = buildOverviewModel(apps, ready(metrics));
  assert.deepEqual(m.resources.topConsumers.items.map((i) => i.slug), ['a', 'b', 'c']);
  assert.equal(m.resources.topConsumers.items[0].used, 400 * MIB);
  assert.equal(m.resources.topConsumers.items[0].fraction, 400 / 1050);
});

test('buildOverviewModel: a replica that reports nothing leaves the usage scale partial', () => {
  const apps = [{ slug: 'a', status: 'running' }];
  const m = buildOverviewModel(apps, ready({
    a: { status: 'running', replicas: [
      replica(0, { rssMB: 100, memMB: 0, cpuQuota: 0 }),
      replica(1, { metricsAvailable: false, memMB: 0, cpuQuota: 0 }),
    ] },
  }));
  assert.equal(m.resources.memory.scale, 'none');
  assert.equal(m.resources.state, 'partial');
  assert.equal(m.verdict.detail, 'Some running replicas are not reporting CPU or memory.');
});

test('buildOverviewModel: one hot replica is not masked by a cool sibling', () => {
  const apps = [{ slug: 'scaled', name: 'Scaled', status: 'running' }];
  const m = buildOverviewModel(apps, ready({
    scaled: { status: 'running', replicas: [
      replica(0, { rssMB: 251, memMB: 256 }),
      replica(1, { rssMB: 10, memMB: 256 }),
    ] },
  }));
  assert.ok(m.resources.memory.fraction < 0.6, 'aggregate stays cool');
  assert.ok(m.resources.memory.peakFraction > 0.95, 'hottest replica is retained');
  assert.equal(m.resources.memory.severity, 'critical');
  assert.equal(m.resources.hotspots[0].replicaIndex, 0);
  assert.equal(m.verdict.headline, 'Resource limit critical');
});

test('buildOverviewModel: warning and critical boundaries are exact for CPU and memory', () => {
  const warning = buildOverviewModel([{ slug: 'warn', status: 'running' }], ready({
    warn: { status: 'running', replicas: [replica(0, { cpu: 85, cpuQuota: 100, rssMB: 85, memMB: 100 })] },
  }));
  assert.equal(warning.resources.cpu.severity, 'warning');
  assert.equal(warning.resources.memory.severity, 'warning');

  const critical = buildOverviewModel([{ slug: 'crit', status: 'running' }], ready({
    crit: { status: 'running', replicas: [replica(0, { cpu: 95, cpuQuota: 100, rssMB: 95, memMB: 100 })] },
  }));
  assert.equal(critical.resources.cpu.severity, 'critical');
  assert.equal(critical.resources.memory.severity, 'critical');
});

test('buildOverviewModel: hotspots sort critical first and retain all alerts', () => {
  const apps = Array.from({ length: 6 }, (_, i) => ({ slug: `app-${i}`, status: 'running' }));
  const metrics = Object.fromEntries(apps.map((app, i) => [app.slug, {
    status: 'running', replicas: [replica(0, { rssMB: i === 5 ? 98 : 90, memMB: 100 })],
  }]));
  const m = buildOverviewModel(apps, ready(metrics));
  assert.equal(m.resources.hotspots.length, 6);
  assert.equal(m.resources.hotspots[0].severity, 'critical');
  assert.equal(m.resources.hiddenHotspotCount, 2);
});

test('buildOverviewModel: computes rising, falling, and collecting 15-minute trends', () => {
  const apps = [{ slug: 'a', status: 'running' }];
  const metrics = ready({ a: { status: 'running', replicas: [replica(0, { cpu: 20, rssMB: 20, memMB: 100, cpuQuota: 100 })] } });
  const ts = [0, 180, 360, 540, 720, 900];
  const rising = buildOverviewModel(apps, metrics, { historyAvailable: true, historyBySlug: {
    a: { ts, cpu: [10, 10, 10, 20, 20, 20], rss: [10, 10, 10, 20, 20, 20].map((v) => v * MIB), instances: [1, 1, 1, 1, 1, 1] },
  } });
  assert.equal(rising.resources.cpu.trend.state, 'rising');
  assert.equal(rising.resources.cpu.trend.deltaFraction, 0.1);

  const falling = buildOverviewModel(apps, metrics, { historyAvailable: true, historyBySlug: {
    a: { ts, cpu: [30, 30, 30, 20, 20, 20], rss: [30, 30, 30, 20, 20, 20].map((v) => v * MIB), instances: [1, 1, 1, 1, 1, 1] },
  } });
  assert.equal(falling.resources.cpu.trend.state, 'falling');

  const collecting = buildOverviewModel(apps, metrics, { historyAvailable: true, historyBySlug: {
    a: { ts: [0, 30], cpu: [10, 20], rss: [10, 20], instances: [1, 1] },
  } });
  assert.equal(collecting.resources.cpu.trend.state, 'collecting');
});

const TS = [0, 180, 360, 540, 720, 900];

// Without limits the trend follows the quantity consumed, and against a known
// host it converts back to percentage points so "rising" means the same thing
// it does on the limits scale.
test('buildOverviewModel: usage trend on the host scale moves with percentage points of the host', () => {
  const apps = [{ slug: 'a', status: 'running' }];
  const snapshot = {
    ...ready({ a: { status: 'running', replicas: [replica(0, { cpu: 60, memMB: 0, cpuQuota: 0 })] } }),
    host: { cores: 4, cores_source: 'affinity', memory_mb: 8192, memory_source: 'host-total' },
  };
  const m = buildOverviewModel(apps, snapshot, { historyAvailable: true, historyBySlug: {
    a: { ts: TS, cpu: [10, 10, 10, 60, 60, 60], rss: TS.map(() => 0), instances: [1, 1, 1, 1, 1, 1] },
  } });
  assert.equal(m.resources.cpu.trend.state, 'rising');
  assert.equal(m.resources.cpu.trend.deltaValue, 50);
  assert.equal(m.resources.cpu.trend.deltaFraction, 50 / 400);
});

// The history series is already summed across an app's replicas. Dividing it by
// the instance count is what turns it into a per-replica fraction, and doing so
// here would report a two-replica app as using half what it uses.
test('buildOverviewModel: usage trend reads history as a total, not per replica', () => {
  const apps = [{ slug: 'a', status: 'running' }];
  const snapshot = ready({ a: { status: 'running', replicas: [replica(0, { cpu: 60, memMB: 0, cpuQuota: 0 })] } });
  const series = (instances) => ({ historyAvailable: true, historyBySlug: {
    a: { ts: TS, cpu: [10, 10, 10, 60, 60, 60], rss: TS.map(() => 0), instances },
  } });
  const single = buildOverviewModel(apps, snapshot, series([1, 1, 1, 1, 1, 1]));
  const paired = buildOverviewModel(apps, snapshot, series([2, 2, 2, 2, 2, 2]));
  assert.equal(single.resources.cpu.trend.deltaValue, 50);
  assert.equal(paired.resources.cpu.trend.deltaValue, 50);
});

test('buildOverviewModel: with no denominator a small absolute move stays steady', () => {
  const apps = [{ slug: 'a', status: 'running' }];
  const snapshot = ready({ a: { status: 'running', replicas: [replica(0, { cpu: 12, rssMB: 20, memMB: 0, cpuQuota: 0 })] } });
  const quiet = buildOverviewModel(apps, snapshot, { historyAvailable: true, historyBySlug: {
    a: {
      ts: TS,
      cpu: [10, 10, 10, 12, 12, 12],
      rss: [10, 10, 10, 20, 20, 20].map((v) => v * MIB),
      instances: [1, 1, 1, 1, 1, 1],
    },
  } });
  // 2 points of one core, and 10 MiB, are both inside the noise floor.
  assert.equal(quiet.resources.cpu.trend.state, 'steady');
  assert.equal(quiet.resources.cpu.trend.deltaValue, 2);
  assert.equal(quiet.resources.cpu.trend.deltaFraction, null);
  assert.equal(quiet.resources.memory.trend.state, 'steady');

  const busy = buildOverviewModel(apps, snapshot, { historyAvailable: true, historyBySlug: {
    a: {
      ts: TS,
      cpu: [10, 10, 10, 90, 90, 90],
      rss: [1000, 1000, 1000, 1100, 1100, 1100].map((v) => v * MIB),
      instances: [1, 1, 1, 1, 1, 1],
    },
  } });
  // Above the floor the threshold scales with the fleet's own earlier usage:
  // 100 MiB on top of 1 GiB clears it, and 80 points of CPU clears it outright.
  assert.equal(busy.resources.cpu.trend.state, 'rising');
  assert.equal(busy.resources.memory.trend.state, 'rising');
  assert.equal(busy.resources.memory.trend.deltaValue, 100 * MIB);
});

test('stale pressure is explicitly historical even when its last reading was critical', () => {
  const apps = [{ slug: 'a', name: 'Alpha', status: 'running' }];
  const metrics = { state: 'stale', metrics: { a: { replicas: [replica(0, { cpu: 95 })] } } };
  const model = buildOverviewModel(apps, metrics);
  assert.equal(model.verdict.headline, 'Resource data is stale');
  assert.match(model.verdict.detail, /Last reported: Alpha cpu was at 95%/);
  assert.equal(model.resources.hotspots.length, 1);
  metrics.metrics.a.replicas[0] = replica(0, { cpu: 390, cpuQuota: 0, memMB: 0 });
  metrics.host = { cores: 4, memory_mb: 8192 };
  assert.match(buildOverviewModel(apps, metrics).verdict.detail, /Last reported: Reported app CPU was at 98%/);
});

test('known enforced limits keep their scale when only unlimited replicas report', () => {
  const model = buildOverviewModel([{ slug: 'a', status: 'running' }, { slug: 'b', status: 'running' }], {
    ...ready({ a: { replicas: [replica(0, { metricsAvailable: false })] }, b: { replicas: [replica(0, { cpu: 10, rssMB: 20, cpuQuota: 0, memMB: 0 })] } }),
    host: { cores: 4, memory_mb: 8192 },
  });
  for (const metric of [model.resources.cpu, model.resources.memory]) {
    assert.equal(metric.scale, 'limits');
    assert.equal(metric.state, 'unavailable');
    assert.equal(metric.fraction, null);
    assert.equal(metric.coverage.enforcedReplicas, 1);
    assert.equal(metric.coverage.unavailableReplicas, 1);
  }
});

test('sampler failure cannot turn a running app into idle measurements', () => {
  const failed = { ...replica(0), status: 'stopped', metrics_available: false };
  const model = buildOverviewModel([{ slug: 'a', status: 'running', replicas_running: 1 }], ready({ a: { status: 'stopped', replicas: [failed] } }));
  assert.equal(model.resources.runningReplicas, 1);
  assert.equal(model.resources.state, 'unavailable');
  assert.equal(model.verdict.headline, 'Resource metrics unavailable');
});

test('three history samples compare disjoint endpoints on limits and host scales', () => {
  const apps = [{ slug: 'a', status: 'running' }];
  const history = { historyAvailable: true, historyBySlug: { a: { ts: [0, 60, 120], cpu: [10, 50, 90], rss: [10, 50, 90].map((v) => v * MIB), instances: [1, 1, 1] } } };
  for (const limits of [true, false]) {
    const metrics = { ...ready({ a: { replicas: [replica(0, { cpuQuota: limits ? 100 : 0, memMB: limits ? 100 : 0 })] } }), host: { cores: 4, memory_mb: 100 } };
    const model = buildOverviewModel(apps, metrics, history);
    assert.equal(model.resources.cpu.trend.state, 'rising');
    assert.equal(model.resources.memory.trend.state, 'rising');
    assert.equal(model.resources.cpu.trend.deltaFraction, limits ? 0.8 : 0.2);
  }
});

test('a higher live running count makes incomplete replica readings partial', () => {
  const apps = [{ slug: 'a', status: 'running', replicas_running: 1 }];
  for (const counts of [{ replicas_running: 2 }, { workers_running: 2 }]) {
    const { resources } = buildOverviewModel(apps, ready({
      a: { ...counts, replicas: [replica(0, { cpu: 20, rssMB: 100 })] },
    }));
    assert.equal(resources.runningReplicas, 2);
    assert.equal(resources.cpu.usage.state, 'partial');
    assert.equal(resources.memory.usage.state, 'partial');
    assert.equal(resources.memory.usage.used, 100 * MIB);
  }
});

test('a legacy app reading cannot replace an explicitly empty replica list', () => {
  const apps = [{ slug: 'a', status: 'running', replicas_running: 1 }];
  const mirrored = replica(0, { cpu: 20, rssMB: 100 });
  const { resources } = buildOverviewModel(apps, ready({ a: { ...mirrored, replicas: [] } }));
  assert.equal(resources.state, 'unavailable');
  const legacy = buildOverviewModel(apps, ready({ a: mirrored }));
  assert.equal(legacy.resources.memory.usage.used, 100 * MIB);
});

test('reported healthy survivors and absent replica rows remain part of measurement coverage', () => {
  const stopped = { ...replica(0), status: 'stopped', metrics_available: false };
  const degraded = buildOverviewModel([{ slug: 'a', status: 'degraded', replicas_running: 1 }], ready({ a: { replicas: [stopped] } }));
  assert.equal(degraded.resources.runningReplicas, 1);
  assert.equal(degraded.resources.state, 'unavailable');
  for (const metrics of [{}, { a: { replicas: [] } }]) {
    const missing = buildOverviewModel([{ slug: 'a', status: 'degraded', replicas_running: 1, replicas: 3 }], ready(metrics));
    assert.equal(missing.resources.runningReplicas, 1);
    assert.equal(missing.resources.state, 'unavailable');
    const workers = buildOverviewModel([{ slug: 'a', status: 'running', workers_running: 5 }], ready(metrics));
    assert.equal(workers.resources.runningReplicas, 5);
  }
  const absent = buildOverviewModel([{ slug: 'a', status: 'running', replicas_running: 3 }], ready({ a: { replicas: [replica(0)] } }));
  assert.equal(absent.resources.runningReplicas, 3);
  assert.equal(absent.resources.state, 'partial');
  assert.equal(absent.resources.cpu.coverage.coveredReplicas, 1);
});

test('startup and active deployments are working rather than idle or already running', () => {
  const model = buildOverviewModel([
    { slug: 'a', status: 'starting' }, { slug: 'b', status: 'resuming' },
    { slug: 'c', status: 'stopped', deploying: true, last_deployment_status: 'failed' },
  ], {});
  assert.equal(model.counts.transient, 3);
  assert.equal(model.counts.idle, 0);
  assert.equal(model.attention.length, 0);
  assert.match(model.verdict.detail, /3 working/);
  assert.doesNotMatch(model.verdict.detail, /running/);
});


test('stopped, undeployed, and unknown apps cannot produce a green all-clear', () => {
  const model = buildOverviewModel([
    { slug: 'new', status: 'stopped', deploy_count: 0 },
    { slug: 'paused', status: 'stopped', deploy_count: 2 },
    { slug: 'sleep', status: 'hibernated', deploy_count: 1 },
  ], {});
  assert.equal(model.counts.awaiting, 1);
  assert.equal(model.counts.stopped, 1);
  assert.equal(model.counts.idle, 0);
  assert.equal(model.verdict.tone, 'neutral');
  assert.equal(model.verdict.headline, 'No apps are running');
  assert.match(model.verdict.detail, /1 stopped · 1 awaiting deployment/);
  const unknown = buildOverviewModel([{ slug: 'unknown', status: 'unrecognized' }], {});
  assert.equal(unknown.counts.unknown, 1);
  assert.equal(unknown.verdict.tone, 'warning');
});

test('durable releases remain deployed when the deploy counter is missing', () => {
  const model = buildOverviewModel([
    { slug: 'released', status: 'stopped', deploy_count: 0, release_number: 3 },
    { slug: 'succeeded', status: 'hibernated', deploy_count: 0, last_deployment_status: 'succeeded' },
    { slug: 'first-failed', status: 'stopped', deploy_count: 0, last_deployment_status: 'failed' },
    { slug: 'later-failed', status: 'running', deploy_count: 0, release_number: 2, last_deployment_status: 'failed' },
  ], {});
  assert.equal(model.counts.awaiting, 0);
  assert.equal(model.counts.stopped, 1);
  assert.equal(model.counts.sleeping, 1);
  assert.equal(model.attention[0].reason, 'First deployment failed');
  assert.equal(model.attention[1].reason, 'Last deployment failed');
  assert.equal(model.attention[1].inspection.page, 'deployments');
});

test('buildOverviewModel: a failed app needs attention and is never counted as unknown', () => {
  const m = buildOverviewModel([
    { slug: 'reports', status: 'failed', last_deployment_status: 'succeeded', deploy_count: 1, producer_repair_schedules: ['refresh'] },
    { slug: 'broken', status: 'failed', last_deployment_status: 'succeeded', deploy_count: 1 },
  ], {});
  assert.equal(m.counts.unknown, 0);
  assert.equal(m.counts.attention, 2);
  assert.equal(m.verdict.tone, 'critical');
  const reports = m.attention.find((a) => a.slug === 'reports');
  assert.equal(reports.reason, 'Data refresh failed');
  assert.deepEqual(reports.inspection, { page: 'schedules', label: 'Open schedules' });
  const broken = m.attention.find((a) => a.slug === 'broken');
  assert.equal(broken.reason, 'Unavailable');
  assert.deepEqual(broken.inspection, { page: 'overview', label: 'Inspect app' });
});

test('buildOverviewModel: a failed app whose deployment needs repair is sent to its deployments, not its schedules', () => {
  const m = buildOverviewModel([
    { slug: 'fenced', status: 'failed', last_deployment_status: 'succeeded', deploy_count: 2, deployment_repair_required: true, producer_repair_schedules: ['refresh'] },
    { slug: 'flopped', status: 'failed', last_deployment_status: 'failed', deploy_count: 2, producer_repair_schedules: ['refresh'] },
  ], {});
  const fenced = m.attention.find((a) => a.slug === 'fenced');
  assert.equal(fenced.reason, 'Deployment repair required');
  assert.deepEqual(fenced.inspection, { page: 'deployments', label: 'Inspect deployment' });
  const flopped = m.attention.find((a) => a.slug === 'flopped');
  // The failed deployment left the earlier release serving; what stopped the
  // app is the schedule, so that is where the row leads.
  assert.equal(flopped.reason, 'Data refresh failed');
  assert.deepEqual(flopped.inspection, { page: 'schedules', label: 'Open schedules' });
  const plain = buildOverviewModel([{ slug: 'p', status: 'failed', last_deployment_status: 'failed', deploy_count: 2 }], {}).attention[0];
  assert.equal(plain.reason, 'Last deployment failed');
  assert.deepEqual(plain.inspection, { page: 'deployments', label: 'Inspect deployment' });
});
