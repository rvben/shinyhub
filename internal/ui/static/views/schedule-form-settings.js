// readScheduleForm returns the complete schedule the form describes, in the
// API's field names. The roll options only apply while the job rolls the app
// after success; otherwise they read as their defaults.
export function readScheduleForm(form) {
  const value = id => form.querySelector(`#${id}`).value;
  const number = id => form.querySelector(`#${id}`).valueAsNumber;
  const rolling = value('sched-on-success') === 'roll';
  return {
    name: value('sched-name').trim(),
    cron_expr: value('sched-cron').trim(),
    command: value('sched-command').split('\n').map(line => line.trim()).filter(Boolean),
    timeout_seconds: number('sched-timeout'),
    overlap_policy: value('sched-overlap'),
    missed_policy: value('sched-missed'),
    enabled: form.querySelector('#sched-enabled').checked,
    timezone: value('sched-timezone').trim(),
    deploy_trigger: value('sched-deploy-trigger'),
    on_failure: value('sched-on-failure'),
    on_success: value('sched-on-success'),
    min_roll_interval_seconds: rolling ? number('sched-min-roll-interval') || 0 : 0,
    roll_fallback: rolling ? value('sched-roll-fallback') : 'defer',
    max_defer_age_seconds: rolling ? number('sched-max-defer-age') || 0 : 0,
  };
}

// scheduleFormBaseline is what an edit is compared with. Read it once the form
// shows the schedule. Most fields use the form's own reading, because the form
// cannot represent every stored value (an argument holding a line break, for
// one) and such a value must not look edited. The policies the form derives
// from other choices use the stored value: the form may already show another.
export function scheduleFormBaseline(form, schedule) {
  return {
    ...readScheduleForm(form),
    on_failure: schedule.on_failure || 'quarantine',
    min_roll_interval_seconds: schedule.min_roll_interval_seconds || 0,
    roll_fallback: schedule.roll_fallback || 'defer',
    max_defer_age_seconds: schedule.max_defer_age_seconds || 0,
  };
}

// scheduleFormPatch keeps only the edited fields, so saving leaves alone what
// someone else changed while the form was open.
export function scheduleFormPatch(current, baseline) {
  return Object.fromEntries(Object.entries(current)
    .filter(([key, value]) => JSON.stringify(value) !== JSON.stringify(baseline[key])));
}
