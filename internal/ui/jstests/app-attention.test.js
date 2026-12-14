import { test } from 'node:test';
import assert from 'node:assert/strict';
import { JSDOM } from 'jsdom';
import { appCardFacts } from '../static/views/app-card-facts.js';
import { appAttention, attentionApps, renderAppAttention } from '../static/views/app-attention.js';

test('strict admission includes actionable exceptions and excludes routine state', () => {
  assert.equal(appAttention({ status: 'stopped', deploy_count: 2 }), null);
  assert.equal(appAttention({ status: 'hibernated', deploy_count: 2 }), null);
  assert.equal(appAttention({ status: 'running', deploy_count: 2, last_deployment_status: 'failed' }), null,
    'a failed redeploy does not hide the still-serving successful release');
  assert.equal(appAttention({ status: 'crashed', deploy_count: 2 }).label, 'Crashed');
  assert.equal(appAttention({ status: 'stopped', deploy_count: 0, last_deployment_status: 'failed' }).label,
    'Deployment failed');
});

test('live readiness admits materially under-ready running apps', () => {
  const attention = appAttention({ status: 'running', deploy_count: 2, replicas: 3 }, {
    status: 'running',
    replicas: [{ status: 'running' }, { status: 'starting' }, { status: 'lost' }],
  });
  assert.deepEqual(attention, {
    severity: 'warning',
    label: 'Replica capacity reduced',
    detail: '1 of 3 replicas are ready.',
  });
});

test('a failed resize links managers to scaling while the app still serves', () => {
  const app = { slug: 'demo', status: 'running', can_manage: true, resize_retry_seq: 7 };
  const item = appAttention(app);
  assert.equal(item?.label, 'Resize failed');
  assert.equal(item.action.href, '/apps/demo/settings/scaling');
  assert.equal(appAttention({ ...app, can_manage: false }), null);
  assert.equal(appAttention(app, { resize_retry_seq: 0 }), null);
  assert.equal(appAttention({ ...app, resize_retry_seq: 0 }, { resize_retry_seq: 8 }).label, 'Resize failed');
});

test('deploying suppresses stale exception state', () => {
  assert.equal(appAttention({ status: 'crashed', deploy_count: 2, deploying: true }), null);
  assert.equal(appAttention({ status: 'crashed', deploy_count: 2 }, { deploying: true }), null);
});

test('attentionApps orders danger before warning, then by name', () => {
  const apps = [
    { slug: 'z', name: 'Zulu', status: 'degraded', deploy_count: 1 },
    { slug: 'b', name: 'Beta', status: 'crashed', deploy_count: 1 },
    { slug: 'a', name: 'Alpha', status: 'crashed', deploy_count: 1 },
  ];
  assert.deepEqual(attentionApps(apps).map(item => item.app.slug), ['a', 'b', 'z']);
});

test('renderAppAttention builds a labelled recovery rail with safe links', () => {
  const doc = new JSDOM('<!doctype html><body></body>').window.document;
  const section = renderAppAttention(doc, [{
    slug: 'sales & ops', name: 'Revenue <Pulse>', project_name: 'Commercial',
    status: 'crashed', deploy_count: 3, icon_emoji: '📉',
  }]);
  assert.equal(section.querySelector('h2').textContent, '1 app needs attention');
  assert.equal(section.tagName, 'DETAILS');
  assert.equal(section.open, false);
  assert.equal(section.querySelector('summary').textContent, '1 app needs attention');
  assert.equal(section.querySelector('.app-attention-name').textContent, 'Revenue <Pulse>');
  assert.equal(section.querySelector('.app-attention-avatar').textContent, '📉');
  assert.equal(section.querySelector('.app-attention-action').getAttribute('href'), '/apps/sales%20%26%20ops');
  assert.match(section.querySelector('.app-attention-meta').textContent, /Commercial/);
  assert.equal(section.querySelector('script'), null);
});

test('renderAppAttention returns null for a healthy fleet', () => {
  const doc = new JSDOM('<!doctype html><body></body>').window.document;
  assert.equal(renderAppAttention(doc, [{ status: 'running', deploy_count: 2 }]), null);
});

test('card and attention use the live resize target from the same poll', () => {
  const app = { status: 'running', deploy_count: 2, replicas: 3 };
  const live = { status: 'running', replicas_desired: 2, replicas: [{ status: 'running' }, { status: 'running' }] };
  assert.equal(appAttention(app, live), null);
  assert.equal(appCardFacts(app, live).at(-1).text, '2/2 ready');
  live.replicas_desired = 4;
  assert.equal(appAttention(app, live).detail, '2 of 4 replicas are ready.');
  assert.equal(appCardFacts(app, live).at(-1).text, '2/4 ready');
});

test('elastic workers do not compete with a fixed replica target', () => {
  const app = { status: 'running', deploy_count: 2, replicas: 1, effective_worker_isolation: 'grouped' };
  const live = { status: 'running', worker_isolation: 'grouped', workers_running: 3, replicas_desired: 1,
    replicas: [0, 1, 2].map(index => ({ index, status: 'running' })) };
  assert.equal(appCardFacts(app, live).at(-1).text, '3 workers');
  assert.equal(appAttention({ ...app, replicas: 4 }, live), null);
  const fixed = { status: 'running', replicas_desired: 2, workers_running: 0, replicas: [{ status: 'running' }] };
  assert.equal(appCardFacts(app, fixed).at(-1).text, '1/2 ready');
  assert.equal(appAttention(app, fixed).label, 'Replica capacity reduced');
});
