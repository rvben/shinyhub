// Exception-first model + renderer for the operator Apps index. The rail is
// deliberately strict: it contains only conditions that require an operator's
// attention now, never routine stopped/hibernated state or a failed redeploy
// whose previous release is still serving successfully without a repair fence.
import { avatarView, renderAppAvatar } from './app-avatar.js';

function successfulRelease(app) {
  return (Number(app.release_number) || 0) > 0
    || (Number(app.deploy_count) || 0) > 0
    || !!app.released_at
    || app.last_deployment_status === 'succeeded';
}

function readiness(app, live) {
  if (!live || !Array.isArray(live.replicas)) return null;
  const configured = Math.max(1, Number(app.replicas) || 1);
  const ready = live.replicas.filter(replica => replica.status === 'running').length;
  return { ready, configured };
}

function nameList(names) {
  return names.length < 3
    ? names.join(' and ')
    : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`;
}

// The attention for an app stopped because a data-publishing schedule failed
// after it may have written data. It names the schedules, the rerun the app
// is waiting for, and the failure policy that would have kept it serving
// where the server reports that policy would have applied. Null when no
// schedule requires repair.
export function producerRepairAttention(app) {
  const schedules = (app && app.producer_repair_schedules) || [];
  if (schedules.length === 0) return null;
  const one = schedules.length === 1;
  let detail = `A run of ${nameList(schedules)} failed after it may have written data, so the app stays stopped until ${one ? 'it runs' : 'each one runs'} successfully.`;
  const avoidable = app.producer_repair_avoidable_schedules || [];
  if (avoidable.length > 0) {
    detail += ` If ${avoidable.length === 1 && one ? 'the job publishes' : `${nameList(avoidable)} ${avoidable.length === 1 ? 'publishes' : 'publish'}`} atomically, declare on_failure = "keep_serving" to keep the app serving after a failed cron or manual run.`;
  }
  return {
    severity: 'danger',
    label: 'Data refresh failed',
    detail,
    action: { label: 'Open schedules', href: `/apps/${encodeURIComponent(app.slug)}/schedules` },
  };
}

export function appAttention(app, live = null) {
  if (!app || app.deploying || (live && live.deploying)) return null;

  const status = (live && live.status) || app.status || '';
  const capacity = readiness(app, live);

  if (app.deployment_repair_required) {
    return {
      severity: status === 'running' ? 'warning' : 'danger',
      label: 'Deployment repair required',
      detail: status === 'running'
        ? 'The app is serving, but cannot recover after a restart. Successfully redeploy its bundle and required data producers; allow downtime when replacing the working version.'
        : 'Successfully redeploy the desired bundle and its required data producers to clear the deployment fence.',
    };
  }

  if (!successfulRelease(app) && app.last_deployment_status === 'failed') {
    return {
      severity: 'danger',
      label: 'Deployment failed',
      detail: 'No successful release is available. Review the failed deployment.',
    };
  }
  if (status === 'crashed') {
    return {
      severity: 'danger',
      label: 'Crashed',
      detail: 'The app is unavailable. Review its logs and restart when ready.',
    };
  }
  if (status === 'failed') {
    const repair = producerRepairAttention(app);
    if (repair) return repair;
    return {
      severity: 'danger',
      label: 'Unavailable',
      detail: 'A producer or deployment failed. Review the app details and repair the failure.',
    };
  }
  const retry = live?.resize_retry_seq ?? app.resize_retry_seq;
  if (app.can_manage && retry > 0 && (status === 'running' || status === 'degraded')) {
    return {
      severity: capacity?.ready === 0 ? 'danger' : 'warning',
      label: 'Resize failed',
      detail: 'The replica pool does not match the saved scaling settings.',
      action: { label: 'Review scaling', href: `/apps/${encodeURIComponent(app.slug)}/settings/scaling` },
    };
  }
  if (status === 'degraded') {
    const detail = capacity
      ? `${capacity.ready} of ${capacity.configured} replicas are ready.`
      : 'The app is serving with reduced capacity.';
    return {
      severity: capacity && capacity.ready === 0 ? 'danger' : 'warning',
      label: 'Degraded',
      detail,
    };
  }
  if (status === 'running' && capacity && capacity.configured > 1
      && capacity.ready < capacity.configured) {
    return {
      severity: capacity.ready === 0 ? 'danger' : 'warning',
      label: 'Replica capacity reduced',
      detail: `${capacity.ready} of ${capacity.configured} replicas are ready.`,
    };
  }
  return null;
}

export function attentionApps(apps, liveBySlug = new Map()) {
  const severityRank = { danger: 0, warning: 1 };
  return (apps || [])
    .map(app => ({ app, attention: appAttention(app, liveBySlug.get(app.slug)) }))
    .filter(item => item.attention)
    .sort((a, b) => (severityRank[a.attention.severity] - severityRank[b.attention.severity])
      || a.app.name.localeCompare(b.app.name));
}

export function renderAppAttention(doc, apps, liveBySlug = new Map()) {
  const items = attentionApps(apps, liveBySlug);
  if (items.length === 0) return null;

  const section = doc.createElement('details');
  section.className = 'app-attention';
  section.setAttribute('aria-labelledby', 'app-attention-heading');
  section.dataset.signature = JSON.stringify(items.map(({ app, attention }) => [
    app.slug, attention.severity, attention.label, attention.detail,
  ]));

  const header = doc.createElement('summary');
  header.className = 'app-attention-header';
  header.dataset.focusKey = 'attention:summary';
  const heading = doc.createElement('h2');
  heading.id = 'app-attention-heading';
  heading.textContent = `${items.length} ${items.length === 1 ? 'app needs' : 'apps need'} attention`;
  header.append(heading);

  const list = doc.createElement('div');
  list.className = 'app-attention-list';
  list.setAttribute('role', 'list');

  for (const { app, attention } of items) {
    const item = doc.createElement('article');
    item.className = `app-attention-item is-${attention.severity}`;
    item.dataset.slug = app.slug;
    item.setAttribute('role', 'listitem');

    const identity = doc.createElement('div');
    identity.className = 'app-attention-identity';
    identity.appendChild(renderAppAvatar(doc, avatarView(app), 'app-attention-avatar'));
    const identityText = doc.createElement('div');
    identityText.className = 'app-attention-identity-text';
    const name = doc.createElement('a');
    name.href = `/apps/${encodeURIComponent(app.slug)}`;
    name.setAttribute('data-nav', '');
    name.dataset.focusKey = `attention:${app.slug}:name`;
    name.className = 'app-attention-name';
    name.textContent = app.name;
    name.setAttribute('aria-label', `Inspect ${app.name}`);
    const meta = doc.createElement('p');
    meta.className = 'app-attention-meta';
    meta.textContent = `/${app.slug}${app.project_name ? ` · ${app.project_name}` : ''}`;
    identityText.append(name, meta);
    identity.appendChild(identityText);

    const problem = doc.createElement('div');
    problem.className = 'app-attention-problem';
    const label = doc.createElement('strong');
    label.textContent = attention.label;
    const detail = doc.createElement('p');
    detail.textContent = attention.detail;
    problem.append(label, detail);

    const action = doc.createElement('a');
    action.href = attention.action ? attention.action.href : `/apps/${encodeURIComponent(app.slug)}`;
    action.setAttribute('data-nav', '');
    action.dataset.focusKey = `attention:${app.slug}:inspect`;
    action.className = 'app-attention-action';
    action.textContent = attention.action ? attention.action.label : 'Inspect app';
    action.setAttribute('aria-label', attention.action
      ? `${attention.action.label} for ${app.name}`
      : `Inspect ${app.name} recovery options`);

    item.append(identity, problem, action);
    list.appendChild(item);
  }

  section.append(header, list);
  return section;
}
