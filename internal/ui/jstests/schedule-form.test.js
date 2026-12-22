import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { JSDOM } from 'jsdom';
import { escapeHtml } from '../static/views/html-escape.js';
import { readScheduleForm, scheduleFormBaseline, scheduleFormPatch } from '../static/views/schedule-form-settings.js';

const html = readFileSync(new URL('../static/index.html', import.meta.url), 'utf8');
const source = readFileSync(new URL('../static/app.js', import.meta.url), 'utf8');
function section(startMarker, endMarker) {
  const start = source.indexOf(startMarker);
  const end = source.indexOf(endMarker, start);
  assert.ok(start >= 0 && end > start, `Must extract actual ${startMarker.trim()} source`);
  return source.slice(start, end);
}
const functions = [
  section('  function updateCronPreview(', '  const scheduleSurface = createScheduleSurface({'),
  section('  function openScheduleForm(', '  async function runScheduleNow('),
].join('\n');
const existing = {
  id:7, name:'nightly-refresh', cron_expr:'0 5 * * *', command:['python', 'refresh.py', '--full'],
  timeout_seconds:900, overlap_policy:'queue', missed_policy:'run_once', enabled:false,
  timezone:'Europe/Amsterdam', deploy_trigger:'never', on_failure:'keep_serving', on_success:'roll',
  min_roll_interval_seconds:1800, roll_fallback:'restart', max_defer_age_seconds:7200,
};

async function settle() { for (let index = 0; index < 12; index += 1) await Promise.resolve(); }

// Run the shipped form lifecycle and submit handler against the real markup.
// Network and surrounding modal infrastructure are the only dependencies stubbed.
function harness(t) {
  const dom = new JSDOM(html);
  const doc = dom.window.document;
  const requests = [], refreshed = [];
  const scope = {
    document:doc,
    escapeHtml, readScheduleForm, scheduleFormBaseline, scheduleFormPatch,
    api:async (path, options) => { requests.push({path, options}); return {ok:true, status:200}; },
    loadSchedules:async slug => refreshed.push(slug),
    modalTrap:() => ({activate() {}, release() {}}),
    setError:(element, message) => { element.textContent = message; element.hidden = !message; },
    handleUnauthorized:async () => {},
    errorMessage:async () => 'Unexpected server error',
  };
  const controls = new Function(...Object.keys(scope), `${functions}\nreturn {open:openScheduleForm, close:closeScheduleForm};`)(...Object.values(scope));
  t.after(() => dom.window.close());
  return { ...controls, doc, requests, refreshed,
    field:id => doc.getElementById(id),
    submit() { doc.getElementById('schedule-form').dispatchEvent(new dom.window.Event('submit', {bubbles:true, cancelable:true})); },
  };
}

function assertSavedPolicies(h) {
  for (const [id, value] of [
    ['sched-deploy-trigger', 'never'], ['sched-on-failure', 'keep_serving'], ['sched-on-success', 'roll'],
    ['sched-overlap', 'queue'], ['sched-missed', 'run_once'], ['sched-roll-fallback', 'restart'],
    ['sched-timeout', '900'], ['sched-min-roll-interval', '1800'], ['sched-max-defer-age', '7200'],
    ['sched-timezone', 'Europe/Amsterdam'],
  ]) assert.equal(h.field(id).value, value, id);
  assert.equal(h.field('sched-enabled').checked, false);
  assert.equal(h.field('sched-roll-options').hidden, false);
  assert.equal(h.field('sched-min-roll-interval').disabled, false);
  assert.equal(h.doc.querySelector('.schedule-advanced').open, true);
  assert.match(h.field('schedule-consequence').textContent, /Deployments never run this job/);
  assert.match(h.field('schedule-consequence').textContent, /serving replicas roll/);
}

test('opening and reopening an existing schedule preserve every saved policy selection', t => {
  const h = harness(t);
  for (let attempt = 0; attempt < 2; attempt += 1) {
    h.open('forecast', existing);
    assertSavedPolicies(h);
    assert.equal(h.field('sched-name').value, 'nightly-refresh');
    assert.equal(h.field('sched-command').value, 'python\nrefresh.py\n--full');
    h.close();
  }
  assert.equal(h.requests.length, 0);
});

test('editing only cron submits only cron, so settings changed elsewhere since are kept', async t => {
  const h = harness(t);
  h.open('forecast', existing);
  h.field('sched-cron').value = '30 6 * * *';
  h.field('sched-cron').dispatchEvent(new h.doc.defaultView.Event('input', {bubbles:true}));
  assert.match(h.field('cron-preview').textContent, /Europe\/Amsterdam/);
  h.submit();
  await settle();
  assert.equal(h.requests.length, 1);
  assert.equal(h.requests[0].path, '/api/apps/forecast/schedules/7');
  assert.equal(h.requests[0].options.method, 'PATCH');
  assert.deepEqual(JSON.parse(h.requests[0].options.body), {cron_expr:'30 6 * * *'});
  assert.deepEqual(h.refreshed, ['forecast']);
  assert.equal(h.field('schedule-form-modal').hidden, true);
});

test('saving an unchanged schedule closes the form without a request', async t => {
  const h = harness(t);
  h.open('forecast', existing);
  h.submit();
  await settle();
  assert.equal(h.requests.length, 0);
  assert.equal(h.field('schedule-form-modal').hidden, true);
});

// The form shows one command argument per line, so an argument that holds a
// line break cannot be read back. It must survive an edit of something else.
test('an argument the form cannot represent survives an edit of another field', async t => {
  const h = harness(t);
  h.open('forecast', {...existing, command:['python', '-c', 'import a\nprint(a)']});
  h.field('sched-timeout').value = '600';
  h.submit();
  await settle();
  assert.deepEqual(JSON.parse(h.requests[0].options.body), {timeout_seconds:600});
});

// The form shows a normalized value where the stored one does not apply, so
// what it shows on save must be sent even though the user never touched it.
test('a stored policy that the form replaced on opening is sent as shown', async t => {
  const h = harness(t);
  h.open('forecast', {...existing, on_success:'none', min_roll_interval_seconds:0, roll_fallback:'defer', max_defer_age_seconds:0});
  assert.equal(h.field('sched-on-failure').value, 'quarantine');
  h.field('sched-deploy-trigger').value = 'bundle_change';
  h.field('sched-deploy-trigger').dispatchEvent(new h.doc.defaultView.Event('change', {bubbles:true}));
  h.submit();
  await settle();
  assert.deepEqual(JSON.parse(h.requests[0].options.body), {deploy_trigger:'bundle_change', on_failure:'quarantine'});
});

test('switching from edit to create resets advanced values and submits a new schedule', async t => {
  const h = harness(t);
  h.open('forecast', existing);
  assertSavedPolicies(h);
  h.close();
  h.open('another app', null);
  for (const id of ['sched-name', 'sched-command', 'sched-cron', 'sched-timezone']) assert.equal(h.field(id).value, '', id);
  for (const [id, value] of [
    ['sched-deploy-trigger', 'bundle_change'], ['sched-on-failure', 'quarantine'], ['sched-on-success', 'none'],
    ['sched-overlap', 'skip'], ['sched-missed', 'skip'], ['sched-roll-fallback', 'defer'],
    ['sched-timeout', '3600'], ['sched-min-roll-interval', '0'], ['sched-max-defer-age', '0'],
  ]) assert.equal(h.field(id).value, value, id);
  assert.equal(h.field('sched-enabled').checked, true);
  assert.equal(h.doc.querySelector('.schedule-advanced').open, false);
  assert.equal(h.field('sched-roll-options').hidden, true);
  assert.equal(h.field('sched-min-roll-interval').disabled, true);
  assert.match(h.field('schedule-consequence').textContent, /Every changed bundle/);
  assert.match(h.field('schedule-consequence').textContent, /do not reload serving replicas/);
  h.field('sched-name').value = 'new-job';
  h.field('sched-command').value = 'python\nnew.py';
  h.field('sched-cron').value = '0 8 * * *';
  h.submit();
  await settle();
  assert.equal(h.requests.length, 1, 'A replaced edit handler must not submit too');
  assert.equal(h.requests[0].path, '/api/apps/another%20app/schedules');
  assert.equal(h.requests[0].options.method, 'POST');
  assert.deepEqual(JSON.parse(h.requests[0].options.body), {
    name:'new-job', cron_expr:'0 8 * * *', command:['python', 'new.py'],
    timeout_seconds:3600, overlap_policy:'skip', missed_policy:'skip', enabled:true, timezone:'',
    deploy_trigger:'bundle_change', on_failure:'quarantine', on_success:'none', min_roll_interval_seconds:0,
    roll_fallback:'defer', max_defer_age_seconds:0,
  });
});

// keep_serving is only meaningful while the job publishes data. When an edit
// removes both the deploy trigger and the roll, the saved policy must fall back
// to quarantine in the form and in the request, never be sent stale.
test('a schedule that stops publishing data loses keep_serving in the form and the request', async t => {
  const h = harness(t);
  h.open('forecast', existing);
  const policy = h.field('sched-on-failure');
  assert.equal(policy.value, 'keep_serving');
  assert.equal(policy.disabled, false);
  assert.match(h.field('sched-on-failure-help').textContent, /replaces its data in one step/);

  h.field('sched-on-success').value = 'none';
  h.field('sched-on-success').dispatchEvent(new h.doc.defaultView.Event('change', {bubbles:true}));
  assert.equal(policy.value, 'quarantine');
  assert.equal(policy.disabled, true);
  assert.match(h.field('sched-on-failure-help').textContent, /only to a job that publishes data/);

  h.submit();
  await settle();
  assert.equal(JSON.parse(h.requests[0].options.body).on_failure, 'quarantine');
});

test('a deploy-triggered schedule can choose keep_serving and submits it', async t => {
  const h = harness(t);
  h.open('forecast', null);
  const policy = h.field('sched-on-failure');
  assert.equal(policy.disabled, false, 'the default bundle_change trigger publishes data');
  assert.match(h.field('sched-on-failure-help').textContent, /app stops until a run succeeds/);
  policy.value = 'keep_serving';
  policy.dispatchEvent(new h.doc.defaultView.Event('change', {bubbles:true}));
  assert.match(h.field('sched-on-failure-help').textContent, /failed deployment run still stops the app/);
  h.field('sched-name').value = 'refresh';
  h.field('sched-command').value = 'true';
  h.field('sched-cron').value = '0 8 * * *';
  h.submit();
  await settle();
  assert.equal(JSON.parse(h.requests[0].options.body).on_failure, 'keep_serving');
});

test('roll timing accepts any whole number of seconds', t => {
  const h = harness(t);
  for (const id of ['sched-min-roll-interval', 'sched-max-defer-age']) {
    h.field(id).value = '90';
    assert.equal(h.field(id).checkValidity(), true, id);
  }
});

test('a number in exponent notation is saved as the value the field accepted', t => {
  const h = harness(t);
  h.open('forecast', existing);
  h.field('sched-min-roll-interval').value = '2e2';
  h.field('sched-timeout').value = '1e3';
  h.submit();
  assert.deepEqual(JSON.parse(h.requests[0].options.body), {timeout_seconds:1000, min_roll_interval_seconds:200});
});
