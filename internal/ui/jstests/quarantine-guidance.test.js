import { test } from 'node:test';
import assert from 'node:assert/strict';
import { JSDOM } from 'jsdom';
import { appAttention, producerRepairAttention, renderAppAttention } from '../static/views/app-attention.js';
import { producerCompatibilityState } from '../static/views/schedule-ui.js';

const stopped = { slug: 'reports', name: 'Reports', status: 'failed', deploy_count: 3 };

test('a producer failure names the schedule, the rerun and where to do it', () => {
  const attention = appAttention({ ...stopped, producer_repair_schedules: ['refresh'] });
  assert.deepEqual(attention, {
    severity: 'danger',
    label: 'Data refresh failed',
    detail: 'A run of refresh failed after it may have written data, so the app stays stopped until it runs successfully.',
    action: { label: 'Open schedules', href: '/apps/reports/schedules' },
  });
});

test('the keep_serving policy is offered only for schedules the server reports it for', () => {
  const silent = producerRepairAttention({ ...stopped, producer_repair_schedules: ['refresh'], producer_repair_avoidable_schedules: [] });
  assert.doesNotMatch(silent.detail, /keep_serving/);
  const unreported = producerRepairAttention({ ...stopped, producer_repair_schedules: ['refresh'] });
  assert.doesNotMatch(unreported.detail, /keep_serving/);

  const one = producerRepairAttention({ ...stopped, producer_repair_schedules: ['refresh'], producer_repair_avoidable_schedules: ['refresh'] });
  assert.match(one.detail, / If the job publishes atomically, declare on_failure = "keep_serving" to keep the app serving after a failed cron or manual run\.$/);

  const mixed = producerRepairAttention({
    ...stopped,
    producer_repair_schedules: ['extract', 'load', 'refresh'],
    producer_repair_avoidable_schedules: ['load', 'refresh'],
  });
  assert.match(mixed.detail, /^A run of extract, load and refresh failed .* until each one runs successfully\./);
  assert.match(mixed.detail, / If load and refresh publish atomically, declare on_failure = "keep_serving"/);

  const partial = producerRepairAttention({
    ...stopped,
    producer_repair_schedules: ['extract', 'load'],
    producer_repair_avoidable_schedules: ['load'],
  });
  assert.match(partial.detail, / If load publishes atomically,/);
});

test('a failed app without a producer in repair keeps the generic attention', () => {
  assert.equal(producerRepairAttention(stopped), null);
  assert.equal(producerRepairAttention({ ...stopped, producer_repair_schedules: [] }), null);
  assert.equal(appAttention(stopped).label, 'Unavailable');
  assert.equal(appAttention(stopped).action, undefined);
});

test('the rail links a producer failure to the schedules tab', () => {
  const doc = new JSDOM('<!doctype html><body></body>').window.document;
  const section = renderAppAttention(doc, [
    { ...stopped, producer_repair_schedules: ['refresh'] },
    { slug: 'other', name: 'Other', status: 'failed', deploy_count: 1 },
  ]);
  const actions = [...section.querySelectorAll('.app-attention-action')];
  assert.equal(actions.length, 2);
  const byHref = Object.fromEntries(actions.map((a) => [a.getAttribute('href'), a]));
  const repair = byHref['/apps/reports/schedules'];
  assert.ok(repair, 'producer failure must link to the schedules tab');
  assert.equal(repair.textContent, 'Open schedules');
  assert.equal(repair.getAttribute('aria-label'), 'Open schedules for Reports');
  assert.equal(byHref['/apps/other'].textContent, 'Inspect app');
});

test('a schedule in repair says so whatever its deploy trigger', () => {
  for (const deploy_trigger of ['never', 'first_deploy', 'bundle_change']) {
    const state = producerCompatibilityState({ deploy_trigger, producer_repair_required: true });
    assert.equal(state.key, 'repair', deploy_trigger);
    assert.equal(state.attention, true);
    assert.match(state.detail, /app is stopped until this schedule runs successfully\. Use Run now to repair it\.$/);
  }
  const avoidable = producerCompatibilityState({
    deploy_trigger: 'never', producer_repair_required: true, producer_repair_avoidable: true,
  });
  assert.match(avoidable.detail, /Use Run now to repair it\. If this job publishes atomically, declare on_failure = "keep_serving"/);
  // A retired schedule cannot be run, so repair guidance would mislead.
  assert.equal(producerCompatibilityState({ retired: true, producer_repair_required: true }).key, 'retired');
  assert.equal(producerCompatibilityState({ deploy_trigger: 'never' }).key, 'not-tracked');
});

test('the repair text points at Run now only for someone who can run the schedule', () => {
  const schedule = { producer_repair_required: true, deploy_trigger: 'never', on_success: 'roll' };
  assert.match(producerCompatibilityState(schedule).detail, /Use Run now to repair it\./);
  const reader = producerCompatibilityState(schedule, { canManage: false }).detail;
  assert.doesNotMatch(reader, /Run now/);
  assert.match(reader, /Ask someone who manages this app to run it again\./);
});

test('a convergence error never replaces the repair instruction, and an unknown cause adds no policy advice', () => {
  const schedule = { producer_repair_required: true, producer_repair_avoidable: null, convergence_error: 'process exited with status 1' };
  const detail = producerCompatibilityState(schedule).detail;
  assert.match(detail, /Use Run now to repair it\.$/);
  assert.doesNotMatch(detail, /keep_serving/);
  assert.match(producerCompatibilityState(schedule, { canManage: false }).detail, /Ask someone who manages this app/);
});

test('a repair run in progress is named instead of asking for another run', () => {
  const schedule = { producer_repair_required: true, active_run_id: 7 };
  const detail = producerCompatibilityState(schedule).detail;
  assert.match(detail, /A run is in progress now\.$/);
  assert.doesNotMatch(detail, /Run now/);
});
