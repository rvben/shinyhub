import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { JSDOM } from 'jsdom';
import { createScheduleSurface } from '../static/views/schedule-surface.js';

const html = readFileSync(new URL('../static/index.html', import.meta.url), 'utf8');

function deferred() {
  let resolve, reject;
  const promise = new Promise((done, fail) => { resolve = done; reject = fail; });
  return { promise, resolve, reject };
}

const response = (body, status = 200) => ({ ok: status >= 200 && status < 300, status, json: async () => body });
async function settle() { for (let index = 0; index < 20; index += 1) await Promise.resolve(); }
const schedule = (overrides = {}) => ({
  id: 7, app_id: 1, name: 'Refresh data', cron_expr: '0 5 * * *', command: ['python', 'refresh.py'],
  enabled: true, effective_timezone: 'Europe/Amsterdam', timeout_seconds: 3600,
  overlap_policy: 'skip', missed_policy: 'skip', on_success: 'none', deploy_trigger: 'never',
  next_fire: '2026-11-04T04:00:00Z', last_run_status: 'succeeded', ...overrides,
});
const run = (overrides = {}) => ({
  id: 41, schedule_id: 7, status: 'succeeded', trigger: 'deploy', exit_code: 0,
  started_at: '2026-11-03T04:00:00Z', finished_at: '2026-11-03T04:01:00Z', ...overrides,
});

// Exercise the shipped schedule surface module against the real markup. Only
// the mutation handlers, menu wiring and wall-clock timers it is handed are
// replaced; no request, rendering or ownership logic is recreated here.
function harness(t, api, { actions = {}, ...overrides } = {}) {
  const dom = new JSDOM(html, { pretendToBeVisual: true });
  const doc = dom.window.document;
  doc.getElementById('app-detail-view').hidden = false;
  doc.getElementById('detail-schedules-panel').hidden = false;
  const outside = doc.createElement('button');
  outside.textContent = 'Outside schedules';
  doc.body.append(outside);
  const calls = [], timers = new Map(), navigations = [], toasts = [];
  let timerID = 0, unauthorized = 0;
  const surface = createScheduleSurface({
    document: doc,
    api: (path, options) => { calls.push({ path, options }); return api(path, options); },
    setTimeout: (callback, delay) => { const id = ++timerID; timers.set(id, { callback, delay }); return id; },
    clearTimeout: id => timers.delete(id),
    handleUnauthorized: async () => { unauthorized += 1; },
    router: { navigate: (...args) => { navigations.push(args); } },
    flashToast: (...args) => toasts.push(args),
    kebabControls: new WeakMap(), wireKebab: () => ({ close() {} }),
    actions: {
      runScheduleNow() {}, deleteSchedule() {}, openScheduleForm() {}, cancelScheduleActivation() {},
      retryScheduleConvergence() {}, openScheduleRunLogs() {}, cancelScheduleRun() {},
      ...actions,
    },
    ...overrides,
  });
  const controls = {
    load: surface.load, stop: surface.stop,
    refresh: () => surface.refresh({announce: true}),
    poll: () => surface.refresh(),
    get surface() { return surface.mounted(); },
  };
  t.after(() => { controls.stop(); dom.window.close(); });
  return { ...controls, get surface() { return controls.surface; }, doc, outside, calls, timers, navigations, toasts,
    get unauthorized() { return unauthorized; },
    mount(slug = 'forecast', options = {}) { return controls.load(slug, { canManage: true, canReadLogs: true, canCancel: true, ...options }); },
  };
}

test('schedule mount returns cleanup immediately and aborts pending work on navigation', async t => {
  const pending = deferred();
  const h = harness(t, () => pending.promise);
  const cleanup = h.mount();
  assert.equal(typeof cleanup, 'function');
  cleanup();
  h.doc.getElementById('schedules-list').textContent = 'Replacement view';
  assert.equal(h.calls[0].options.signal.aborted, true);
  pending.resolve(response([schedule()]));
  await settle();
  assert.equal(h.doc.getElementById('schedules-list').textContent, 'Replacement view');
  assert.equal(h.timers.size, 0);
  assert.equal(h.load('forecast'), undefined, 'A late mutation refresh must not remount an unmounted app');
});

for (const phase of ['fetch', 'JSON']) test(`a stale schedule ${phase} completion cannot replace the latest list`, async t => {
  const pending = deferred();
  let calls = 0;
  const h = harness(t, async () => {
    if (++calls === 1) return phase === 'fetch' ? pending.promise : {ok:true, status:200, json:() => pending.promise};
    return response([schedule({name:'Latest result'})]);
  });
  h.mount();
  await settle();
  await h.refresh();
  assert.equal(h.calls[0].options.signal.aborted, true);
  pending.resolve(phase === 'fetch' ? response([schedule({name:'Stale result'})]) : [schedule({name:'Stale result'})]);
  await settle();
  assert.equal(h.doc.querySelector('.schedule-name-link').textContent, 'Latest result');
  assert.equal(h.doc.getElementById('schedules-error').hidden, true);
});

test('refresh failures retain the previous schedule report and retry restores live status', async t => {
  let calls = 0;
  const h = harness(t, async () => {
    calls += 1;
    if (calls === 2) throw new Error('Offline');
    return response([schedule({name:calls === 1 ? 'Previous report' : 'Recovered report'})]);
  });
  h.mount();
  await settle();
  await h.refresh();
  assert.equal(h.doc.querySelector('.schedule-name-link').textContent, 'Previous report');
  assert.equal(h.doc.getElementById('schedules-summary-total').textContent, '1');
  const error = h.doc.getElementById('schedules-error');
  assert.equal(error.hidden, false);
  assert.match(error.textContent, /previous status is still shown/i);
  error.querySelector('button').click();
  await settle();
  assert.equal(h.doc.querySelector('.schedule-name-link').textContent, 'Recovered report');
  assert.equal(error.hidden, true);
});

test('invalid schedule JSON reports a recoverable error instead of claiming an empty list', async t => {
  const h = harness(t, async () => response({unexpected:true}));
  h.mount();
  await settle();
  assert.equal(h.doc.getElementById('schedules-error').hidden, false);
  assert.equal(h.doc.querySelector('.schedules-empty'), null);
  assert.equal(h.doc.getElementById('schedules-list').getAttribute('aria-busy'), 'false');
  assert.equal(h.doc.getElementById('schedules-refresh-btn').disabled, false);
});

test('old schedule history cannot paint a replacement app or invoke stale authorization handling', async t => {
  const oldHistory = deferred();
  const h = harness(t, async path => {
    if (path.includes('/old/')) return path.includes('/runs?') ? oldHistory.promise : response([schedule()]);
    return path.includes('/runs?') ? response({items:[run({id:99, schedule_id:8, trigger:'manual'})], total:1}) : response([schedule({id:8, name:'New schedule'})]);
  });
  h.mount('old', {selectedScheduleID:7});
  await settle();
  const oldRequest = h.calls.find(call => call.path.includes('/old/') && call.path.includes('/runs?'));
  assert.ok(oldRequest);
  h.mount('new', {selectedScheduleID:8});
  await settle();
  assert.equal(oldRequest.options.signal.aborted, true);
  oldHistory.resolve(response({}, 401));
  await settle();
  assert.equal(h.doc.getElementById('schedule-detail-title').textContent, 'New schedule');
  assert.ok(h.doc.querySelector('[data-run-id="99"]'));
  assert.equal(h.unauthorized, 0);
});

test('a stale history JSON body cannot overwrite the current selected schedule', async t => {
  const oldBody = deferred();
  let historyCalls = 0;
  const h = harness(t, async path => path.includes('/runs?')
    ? (++historyCalls === 1 ? {ok:true, status:200, json:() => oldBody.promise} : response({items:[run({id:99})], total:1}))
    : response([schedule()]));
  h.mount('forecast', {selectedScheduleID:7});
  await settle();
  await h.refresh();
  oldBody.resolve({items:[run({id:41})], total:1});
  await settle();
  assert.ok(h.doc.querySelector('[data-run-id="99"]'));
  assert.equal(h.doc.querySelector('[data-run-id="41"]'), null);
});

test('schedule refresh restores retained row focus without stealing outside focus', async t => {
  let pending = null;
  const h = harness(t, async () => pending ? pending.promise : response([schedule()]));
  h.mount();
  await settle();
  h.doc.querySelector('.schedule-name-link').focus();
  await h.refresh();
  assert.equal(h.doc.activeElement, h.doc.querySelector('.schedule-name-link'));
  pending = deferred();
  const refreshing = h.refresh();
  h.outside.focus();
  pending.resolve(response([schedule()]));
  await refreshing;
  assert.equal(h.doc.activeElement, h.outside);
});

test('metadata readers can inspect run outcomes without manager actions or logs', async t => {
  const h = harness(t, async path => path.includes('/runs?')
    ? response({items:[run({status:'running', finished_at:null})], total:1}) : response([schedule()]));
  h.mount('forecast', {selectedScheduleID:7, canManage:false, canReadLogs:false, canCancel:false});
  await settle();
  assert.equal(h.doc.getElementById('schedules-add-btn').hidden, true);
  assert.equal(h.doc.querySelector('[data-action], [data-detail-action], [data-run-action]'), null);
  assert.match(h.doc.querySelector('[data-schedule-history]').textContent, /Running/);
  assert.match(h.doc.querySelector('[data-schedule-history]').textContent, /Deployment/);
});

test('active summary counts schedules once and paused live jobs retain rapid polling', async t => {
  const h = harness(t, async () => response([schedule({enabled:false, active_run_id:41, latest_activation:{status:'pending'}})]));
  h.mount();
  await settle();
  assert.equal(h.doc.getElementById('schedules-summary-active').textContent, '1');
  assert.equal(h.doc.getElementById('schedules-summary-enabled').textContent, '0');
  assert.match(h.doc.querySelector('[data-label="Job status"]').textContent, /Running/);
  assert.match(h.doc.querySelector('[data-label="Next run"]').textContent, /Paused/);
  assert.deepEqual([...h.timers.values()].map(timer => timer.delay), [5000]);
});

test('forbidden refresh removes selected schedule details and a later poll can recover', async t => {
  let forbidden = false;
  const h = harness(t, async path => forbidden ? response({}, 403)
    : path.includes('/runs?') ? response({items:[run()], total:1}) : response([schedule()]));
  h.mount('forecast', {selectedScheduleID:7});
  await settle();
  assert.ok(h.doc.querySelector('[data-schedule-history] table'));
  forbidden = true;
  await h.refresh();
  assert.equal(h.doc.querySelector('.schedule-name-link'), null);
  assert.equal(h.doc.getElementById('schedule-detail').textContent, '');
  assert.equal(h.doc.getElementById('schedule-detail').hidden, true);
  assert.equal(h.doc.getElementById('schedules-summary').hidden, true);
  forbidden = false;
  await h.poll();
  assert.ok(h.doc.getElementById('schedule-detail-title'));
  assert.ok(h.doc.querySelector('[data-schedule-history] table'));
});

test('history access revocation clears all schedule controls and explicit retry can recover', async t => {
  let forbidden = true;
  const h = harness(t, async path => path.includes('/runs?')
    ? forbidden ? response({}, 403) : response({items:[run()], total:1})
    : response([schedule()]));
  h.mount('forecast', {selectedScheduleID:7});
  await settle();
  assert.equal(h.doc.querySelector('.schedule-name-link'), null);
  assert.equal(h.doc.getElementById('schedule-detail').textContent, '');
  assert.equal(h.doc.getElementById('schedules-add-btn').hidden, true);
  assert.equal(h.timers.size, 0, 'Revoked access must not leave a background poll running');
  const error = h.doc.getElementById('schedules-error');
  assert.equal(error.hidden, false);
  assert.match(error.textContent, /access.*changed/i);
  forbidden = false;
  error.querySelector('button').click();
  await settle();
  assert.equal(error.hidden, true);
  assert.ok(h.doc.getElementById('schedule-detail-title'));
  assert.ok(h.doc.querySelector('[data-schedule-history] table'));
});

test('retired schedules preserve their timing definition without advertising manual runs', async t => {
  const h = harness(t, async () => response([schedule({retired:true, enabled:false, cron_expr:'*/59 * * * *'})]));
  h.mount();
  await settle();
  const row = h.doc.querySelector('#schedules-list tbody tr');
  assert.match(row.querySelector('[data-label="Schedule"]').textContent, /\*\/59 \* \* \* \*/);
  assert.match(row.querySelector('[data-label="Schedule"]').textContent, /Europe\/Amsterdam/);
  assert.doesNotMatch(row.querySelector('[data-label="Next run"]').textContent, /Manual runs available/);
  assert.equal(row.querySelector('[data-action="run"], [data-action="edit"]'), null);
  assert.ok(row.querySelector('[data-action="delete"]'));
});

for (const action of ['pagination', 'retry']) {
  for (const moveOutside of [false, true]) {
    test(`history ${action} ${moveOutside ? 'respects outside focus' : 'returns removed-button focus to history'}`, async t => {
      const pending = deferred();
      let historyCalls = 0;
      const firstPage = Array.from({length:10}, (_, index) => run({id:index + 1}));
      const h = harness(t, async path => {
        if (!path.includes('/runs?')) return response([schedule()]);
        if (++historyCalls === 1) return action === 'pagination'
          ? response({items:firstPage, total:11}) : response({}, 503);
        return pending.promise;
      });
      h.mount('forecast', {selectedScheduleID:7});
      await settle();
      const host = h.doc.querySelector('[data-schedule-history]');
      const button = host.querySelector(action === 'pagination' ? '[data-load-more-runs]' : '[data-run-history-retry]');
      assert.ok(button);
      if (action === 'pagination') {
        assert.equal(host.querySelectorAll('tbody tr').length, 10);
        assert.equal(button.textContent, 'Load 1 more');
      }
      button.focus();
      button.click();
      if (moveOutside) h.outside.focus();
      pending.resolve(response({items:action === 'pagination' ? [run({id:11}), ...firstPage] : [run({id:11})], total:action === 'pagination' ? 11 : 1}));
      await settle();
      assert.equal(button.isConnected, false);
      assert.equal(h.doc.activeElement, moveOutside ? h.outside : host);
      assert.equal(host.getAttribute('aria-busy'), 'false');
      assert.equal(host.querySelectorAll('tbody tr').length, action === 'pagination' ? 11 : 1);
      const historyPaths = h.calls.filter(call => call.path.includes('/runs?')).map(call => call.path);
      assert.deepEqual(historyPaths, [
        '/api/apps/forecast/schedules/7/runs?limit=10&offset=0',
        `/api/apps/forecast/schedules/7/runs?limit=${action === 'pagination' ? 20 : 10}&offset=0`,
      ]);
    });
  }
}

test('an unchanged poll keeps the rendered rows so an open actions menu survives it', async t => {
  // The success age advances on every real poll without changing anything the
  // row shows, so the fixture advances it too.
  let age = 600;
  let current = [schedule({last_success_age_s: age})];
  const edited = [];
  const h = harness(t, async () => response(current.map(item => ({...item, last_success_age_s: age += 30}))),
    {actions: {openScheduleForm: (slug, item) => edited.push(item)}});
  h.mount();
  await settle();
  const row = h.doc.querySelector('#schedules-list tbody tr');
  const toggle = row.querySelector('.schedule-actions-menu > button');
  const menu = row.querySelector('.kebab-list');
  toggle.setAttribute('aria-expanded', 'true');
  menu.hidden = false;

  await h.poll();
  assert.equal(h.doc.querySelector('#schedules-list tbody tr'), row, 'identical data must not rebuild the row');
  assert.equal(toggle.isConnected && toggle.getAttribute('aria-expanded'), 'true');
  assert.equal(menu.isConnected && menu.hidden, false);
  row.querySelector('[data-action="edit"]').click();
  assert.equal(edited.length, 1);
  assert.equal(edited[0].last_success_age_s, age, 'a surviving row must edit the schedule as last reported');

  current = [schedule({name: 'Renamed job'})];
  await h.poll();
  assert.notEqual(h.doc.querySelector('#schedules-list tbody tr'), row, 'changed data must rebuild the row');
  assert.equal(h.doc.querySelector('.schedule-name-link').textContent, 'Renamed job');
});

test('a list replaced from outside is rendered again even when the data is unchanged', async t => {
  const h = harness(t, async () => response([schedule()]));
  h.mount();
  await settle();
  h.doc.getElementById('schedules-list').innerHTML = '<p>Replaced</p>';
  await h.poll();
  assert.equal(h.doc.querySelector('.schedule-name-link').textContent, 'Refresh data');
});

// historyServer answers the runs endpoint from `runs`, honoring limit and offset.
function historyServer(state) {
  return async path => {
    if (!path.includes('/runs?')) return response([schedule(state.schedule)]);
    if (state.fail) return response({}, 503);
    const query = new URLSearchParams(path.split('?')[1]);
    const offset = Number(query.get('offset')), limit = Math.min(Number(query.get('limit')), 200);
    return response({items: state.runs.slice(offset, offset + limit), total: state.runs.length});
  };
}
const manyRuns = count => Array.from({length: count}, (_, index) => run({id: count - index}));
const runIDs = h => [...h.doc.querySelectorAll('[data-schedule-history] [data-run-action="logs"]')].map(el => Number(el.dataset.runId));

test('polling a running schedule keeps the loaded history and the open actions menu', async t => {
  const state = {schedule: {active_run_id: 25, last_run_status: 'running'}, runs: manyRuns(25)};
  state.runs[0].status = 'running';
  const h = harness(t, historyServer(state));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  h.doc.querySelector('[data-load-more-runs]').click();
  await settle();
  assert.equal(runIDs(h).length, 20);
  const menu = h.doc.querySelector('[data-schedule-actions-menu] .kebab-list');
  menu.hidden = false;
  const logs = h.doc.querySelector('[data-run-id="10"]');
  logs.focus();

  await h.poll();
  assert.equal(runIDs(h).length, 20, 'a poll must not collapse the history');
  assert.equal(menu.isConnected && !menu.hidden, true, 'a poll must not close the menu');
  assert.equal(h.doc.activeElement, logs, 'unchanged rows keep the focus');

  state.runs = [run({id: 26, status: 'running'}), run({id: 25}), ...state.runs.slice(1)];
  await h.poll();
  assert.equal(runIDs(h)[0], 26);
  assert.equal(runIDs(h).length, 20);
  assert.equal(h.doc.activeElement.dataset.scheduleFocus, 'run-10-logs', 'rebuilt rows return the focus');

  // The run ends: the detail itself changes and is rebuilt.
  state.schedule = {active_run_id: null, last_run_status: 'succeeded'};
  state.runs[0] = run({id: 26});
  await h.poll();
  assert.equal(h.doc.querySelector('[data-schedule-actions-menu] .kebab-list').isConnected, true);
  assert.equal(runIDs(h).length, 20, 'a rebuilt detail keeps the loaded amount');
});

test('a failed history poll keeps the rows and the next poll catches up', async t => {
  const state = {schedule: {active_run_id: 3, last_run_status: 'running'}, runs: manyRuns(3)};
  state.runs[0].status = 'running';
  const h = harness(t, historyServer(state));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  state.schedule = {active_run_id: null, last_run_status: 'succeeded'};
  state.runs[0] = run({id: 3});
  state.fail = true;
  await h.poll();
  assert.deepEqual(runIDs(h), [3, 2, 1]);
  assert.equal(h.doc.querySelector('[data-run-history-retry]'), null);
  assert.ok(h.doc.querySelector('[data-run-action="cancel"]'), 'the row still shows the last known state');

  state.fail = false;
  await h.poll();
  assert.equal(h.doc.querySelector('[data-run-action="cancel"]'), null, 'the finished run must not stay shown as running');
});

test('a poll that overtakes Load more still delivers the extra rows', async t => {
  const state = {schedule: {active_run_id: 25, last_run_status: 'running'}, runs: manyRuns(25)};
  const answer = historyServer(state);
  const stuck = deferred();
  let overtaken = false;
  const h = harness(t, path => path.includes('limit=20') && !overtaken ? (overtaken = true, stuck.promise) : answer(path));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  h.doc.querySelector('[data-load-more-runs]').click();
  await h.poll();
  assert.equal(runIDs(h).length, 20);
  assert.equal(h.doc.querySelector('[data-load-more-runs]').disabled, false);
});

test('a run that starts before Load more does not repeat a row', async t => {
  const state = {schedule: {}, runs: manyRuns(15)};
  const h = harness(t, historyServer(state));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  state.runs = [run({id: 16}), ...state.runs];
  h.doc.querySelector('[data-load-more-runs]').click();
  await settle();
  assert.deepEqual(runIDs(h), Array.from({length: 16}, (_, index) => 16 - index), 'every run once, the new one included');
});

test('a refresh keeps more rows than one request can return', async t => {
  const state = {schedule: {active_run_id: 230, last_run_status: 'running'}, runs: manyRuns(230)};
  state.runs[0].status = 'running';
  const h = harness(t, historyServer(state));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  for (let page = 0; page < 21; page += 1) {
    h.doc.querySelector('[data-load-more-runs]').click();
    await settle();
  }
  assert.equal(runIDs(h).length, 220);
  await h.poll();
  assert.equal(runIDs(h).length, 220);
});

test('a refresh drops rows the server no longer keeps', async t => {
  const state = {schedule: {active_run_id: 230, last_run_status: 'running'}, runs: manyRuns(230)};
  state.runs[0].status = state.runs[205].status = 'running';
  const h = harness(t, historyServer(state));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  for (let page = 0; page < 22; page += 1) {
    h.doc.querySelector('[data-load-more-runs]').click();
    await settle();
  }
  assert.equal(runIDs(h).length, 230);
  state.runs = state.runs.slice(0, 210);
  state.runs[205] = run({id: 25});
  await h.poll();
  assert.equal(runIDs(h).length, 210);
  assert.equal(h.doc.querySelectorAll('[data-run-action="cancel"]').length, 1, 'only the first run is still running');
});

test('Load more brings the rows that are already shown up to date', async t => {
  const state = {schedule: {active_run_id: 25, last_run_status: 'running'}, runs: manyRuns(25)};
  state.runs[0].status = 'running';
  const answer = historyServer(state);
  let hold = false;
  const h = harness(t, path => hold && path.includes('limit=10&') ? new Promise(() => {}) : answer(path));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  // The run ends, and its last refresh is overtaken by Load more.
  state.schedule = {active_run_id: null, last_run_status: 'succeeded'};
  state.runs[0] = run({id: 25});
  hold = true;
  h.poll();
  await settle();
  h.doc.querySelector('[data-load-more-runs]').click();
  await settle();
  assert.equal(runIDs(h).length, 20);
  assert.equal(h.doc.querySelector('[data-run-action="cancel"]'), null, 'the finished run must not stay shown as running');
});

test('rows the server drops between two requests are not shown', async t => {
  const state = {schedule: {}, runs: manyRuns(230)};
  const answer = historyServer(state);
  const h = harness(t, async path => {
    const result = await answer(path);
    if (state.prune && path.includes('/runs?')) state.runs = state.runs.slice(0, 25);
    return result;
  });
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  for (let page = 0; page < 20; page += 1) {
    h.doc.querySelector('[data-load-more-runs]').click();
    await settle();
  }
  assert.equal(runIDs(h).length, 210);
  state.prune = true;
  h.doc.querySelector('[data-load-more-runs]').click();
  await settle();
  assert.equal(runIDs(h).length, 25);
  assert.match(h.doc.querySelector('.schedule-history-footer').textContent, /Showing 25 of 25/);
});

test('a failed request for the first run does not say that there are none', async t => {
  const state = {schedule: {}, runs: []};
  const h = harness(t, historyServer(state));
  h.mount('forecast', {selectedScheduleID: 7});
  await settle();
  assert.match(h.doc.querySelector('[data-schedule-history]').textContent, /No runs yet/);
  state.schedule = {active_run_id: 1, last_run_status: 'running'};
  state.runs = [run({id: 1, status: 'running'})];
  state.fail = true;
  await h.poll();
  assert.doesNotMatch(h.doc.querySelector('[data-schedule-history]').textContent, /No runs yet/);
  assert.ok(h.doc.querySelector('[data-run-history-retry]'));
  state.fail = false;
  await h.poll();
  assert.deepEqual(runIDs(h), [1]);
});
