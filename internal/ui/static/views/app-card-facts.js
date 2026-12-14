// Distils the app-list payload and live metrics into the few operational facts
// worth scanning on every card. Resource telemetry belongs on the detail page;
// the index answers release recency, readiness, and exceptional state.

function compactRelativeTime(value, now) {
  const timestamp = new Date(value).getTime();
  if (!Number.isFinite(timestamp)) return '';

  const seconds = Math.max(0, Math.floor((now - timestamp) / 1000));
  if (seconds < 60) return 'just now';
  if (seconds < 3600) return `${Math.floor(seconds / 60)} min ago`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} h ago`;
  return `${Math.floor(seconds / 86400)} d ago`;
}

function fact(text, tone = '', title = '') {
  return { text, tone, title };
}

// Read the target and ready count from the same poll. Autoscaling can
// change the target while the catalog stays open.
export function cardCapacity(app, live) {
  // Metrics omit the mode for multiplex. Only a lifecycle response lacks
  // the replica rows and needs the catalog's isolation policy.
  const mode = Array.isArray(live?.replicas) ? live.worker_isolation
    : app.effective_worker_isolation || app.worker_isolation;
  if (mode === 'grouped' || mode === 'per_session') return null;
  const configured = Number.isSafeInteger(live?.replicas_desired) && live.replicas_desired >= 0
    ? live.replicas_desired : Math.max(1, Number(app.replicas) || 1);
  const ready = Array.isArray(live?.replicas)
    ? live.replicas.filter(replica => replica.status === 'running').length : null;
  return { configured, ready };
}

export function appCardFacts(app, live = null, now = Date.now()) {
  const releaseNumber = Number(app.release_number) || 0;
  // last_deployed_at dates the newest attempt, including a failure. It is a
  // safe legacy fallback only when that newest attempt succeeded; otherwise it
  // would falsely label a failed-first app as deployed.
  const releasedAt = app.released_at
    || (app.last_deployment_status === 'succeeded' ? app.last_deployed_at : '')
    || '';
  const hasRelease = releaseNumber > 0
    || !!app.released_at
    || app.last_deployment_status === 'succeeded'
    || (Number(app.deploy_count) || 0) > 0;
  const latestFailed = app.last_deployment_status === 'failed';

  if (!hasRelease && app.deploying) return [fact('Preparing the first release', 'setup')];

  if (!hasRelease) {
    return latestFailed ? [fact('Latest deployment failed', 'danger')] : [fact('No releases yet')];
  }

  const facts = [];
  if (latestFailed) facts.push(fact('Latest deployment failed', 'danger'));
  if (releaseNumber > 0) facts.push(fact(`v${releaseNumber}`));

  const relative = compactRelativeTime(releasedAt, now);
  if (relative) {
    const exact = new Date(releasedAt).toLocaleString();
    facts.push(fact(`Deployed ${relative}`, '', exact));
  }

  const status = (live && live.status) || app.status || '';
  const capacity = cardCapacity(app, live);
  if (!capacity) {
    const workers = live?.workers_running;
    if (Number.isSafeInteger(workers) && workers >= 0) facts.push(fact(workers === 1 ? '1 worker' : `${workers} workers`));
  } else if (app.autoscale_enabled && Number(app.autoscale_min_replicas) === 0
      && (status === 'hibernated' || status === 'idle')) {
    facts.push(fact('Scales to zero'));
  } else if (capacity.ready != null && (status === 'running' || status === 'degraded')) {
    const { ready, configured } = capacity;
    if (configured > 1 || ready !== configured) facts.push(fact(`${ready}/${configured} ready`));
  } else if (capacity.configured > 1) {
    facts.push(fact(`${capacity.configured} instances`));
  }

  return facts.slice(0, 3);
}
