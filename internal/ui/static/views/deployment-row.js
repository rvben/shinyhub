// Pure presentation logic for a row in the Deployments tab. Kept DOM-free so it
// can be unit-tested with node:test; the view (app-detail.js) turns the model
// into elements.

// relativeTime renders a compact "Xs/m/h/d ago" string. Mirrors the formatter
// in app.js so timestamps read consistently across the dashboard (Users, Audit,
// Deployments).
export function relativeTime(date, now = Date.now()) {
  if (!date) return '';
  const t = date instanceof Date ? date.getTime() : new Date(date).getTime();
  if (!Number.isFinite(t)) return '';
  const diff = Math.floor((now - t) / 1000);
  if (diff < 0)     return 'just now';
  if (diff < 60)    return `${diff}s ago`;
  if (diff < 3600)  return `${Math.floor(diff / 60)}m ago`;
  if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
  return `${Math.floor(diff / 86400)}d ago`;
}

// deploymentTimeModel keeps the exact, local date and time visible wherever a
// deployment is summarized. Relative age is useful scanning context, but it
// must not be the only visible timestamp because operators often need to
// correlate a release with an incident or log entry precisely.
export function deploymentTimeModel(value, now = Date.now()) {
  const date = value ? new Date(value) : null;
  if (!date || !Number.isFinite(date.getTime())) return null;
  return {
    datetime: date.toISOString(),
    absolute: new Intl.DateTimeFormat(undefined, {
      dateStyle: 'medium',
      timeStyle: 'short',
    }).format(date),
    relative: relativeTime(date, now),
  };
}

// deploymentRowModel turns one raw deployment record into the fields the row
// needs. `releaseLabel` is the human-friendly version ("v3") from the server's
// release_number (rank among succeeded deploys); it is empty for failed/pending
// rows, which carry a status badge instead and never get a release number. The
// epoch `version` is kept for the hover/title. `isCurrent` (set by
// deploymentListModels) flags the live bundle so the view can badge it and
// suppress its Roll back button. Roll back is offered only on a non-current
// *succeeded* deployment — you can't roll back to a failed or in-flight bundle.
export function deploymentRowModel(d, { isCurrent = false, now = Date.now() } = {}) {
  const version = String(d.version);
  const status = d.status || 'unknown';
  const releaseNumber = status === 'succeeded' && typeof d.release_number === 'number' ? d.release_number : null;
  const created = d.created_at ? new Date(d.created_at) : null;
  const createdValid = created && Number.isFinite(created.getTime());
  const source = provenanceModel(d.provenance);
  return {
    id: d.id,
    version,
    status,
    releaseNumber,
    releaseLabel: releaseNumber != null ? `v${releaseNumber}` : '',
    failureReason: status === 'blocked'
      ? (d.failure_reason || '').replace(/^capacity-blocked\/[^:]+: /, '')
      : d.failure_reason || '',
    isCurrent,
    canRollback: status === 'succeeded' && !isCurrent,
    time: deploymentTimeModel(d.created_at, now),
    relWhen: createdValid ? relativeTime(created, now) : '',
    absWhen: createdValid ? created.toLocaleString() : '',
    source,
    publisher: d.provenance?.origin?.publisher_name,
    restoredFromReleaseNumber: typeof d.restored_from_release_number === 'number' ? d.restored_from_release_number : null,
  };
}

// Keep provider-specific presentation deliberately small. Provenance accepts
// arbitrary provider identifiers, so recognized CI systems receive their
// official mark while every custom or future provider falls back to ShinyHub's
// neutral workflow icon instead of a guessed abbreviation.
export function deploymentProviderIcon(provider) {
  const normalized = String(provider || '').trim().toLowerCase();
  if (['gitlab', 'gitlab_ci', 'gitlab-ci'].includes(normalized)) return 'gitlab';
  if (['github', 'github_actions', 'github-actions'].includes(normalized)) return 'github';
  return 'ci';
}

export function provenanceModel(raw) {
  const origin = raw && raw.origin ? raw.origin : {};
  const developmentSession = raw && raw.development_session ? raw.development_session : null;
  const originKind = origin.kind || (raw && raw.run_id ? 'fleet' : 'legacy');
  if (originKind === 'legacy') {
    return {
      available: false,
      label: 'Source not recorded',
      detail: 'No deployment source was captured',
      url: '',
      change: null,
      provider: '',
      mark: '',
      markIcon: '',
      providerIcon: '',
      verb: 'Deployed',
      summary: '',
    };
  }
  if (originKind === 'direct' || originKind === 'rollback') {
    const channel = origin.channel || 'api';
    const actor = origin.actor ? String(origin.actor) : '';
    const isDevelopment = Boolean(developmentSession || origin.development_session_id || channel === 'watch');
    const channelLabels = {
      dashboard: 'Dashboard',
      cli: 'ShinyHub CLI',
      watch: 'Remote development',
      api: 'API',
    };
    const channelLabel = channelLabels[channel] || 'API';
    const isRollback = originKind === 'rollback';
    let label;
    let verb = 'Deployed';
    let phrase;
    let mark;
    let markIcon = '';
    if (isRollback) {
      label = 'Rollback';
      verb = 'Rolled back';
      phrase = '';
      mark = '';
      markIcon = 'rollback';
    } else if (channel === 'dashboard') {
      label = 'Manual deployment';
      phrase = 'from the dashboard';
      mark = '';
      markIcon = 'manual';
    } else if (isDevelopment) {
      label = 'Remote development';
      phrase = 'from a live development session';
      mark = 'DEV';
    } else if (channel === 'cli') {
      label = 'CLI deployment';
      phrase = 'via ShinyHub CLI';
      mark = 'CLI';
    } else {
      label = 'Direct API deployment';
      phrase = 'via API';
      mark = 'API';
    }
    return {
      available: true,
      label,
      detail: actor ? `${actor} · ${isDevelopment ? 'Remote development' : channelLabel}` : (isDevelopment ? 'Remote development' : channelLabel),
      url: '',
      revisionURL: '',
      change: null,
      provider: originKind,
      mark,
      markIcon,
      providerIcon: '',
      verb,
      summary: [phrase, actor ? `by ${actor}` : ''].filter(Boolean).join(' '),
      developmentSession,
    };
  }
  const metadata = raw.metadata || {};
  const revision = metadata.revision || {};
  const source = metadata.source || {};
  const change = metadata.change || {};
  const job = metadata.job || {};
  const shortSHA = revision.sha ? String(revision.sha).slice(0, 8) : '';
  const details = [];
  if (shortSHA) details.push(shortSHA);
  if (revision.ref) details.push(String(revision.ref));
  if (job.label) details.push(String(job.label));
  return {
    available: true,
    label: source.label || 'ShinyHub fleet apply',
    detail: details.join(' · ') || `fleet ${raw.fleet_id || 'run'}`,
    url: source.url || '',
    revisionURL: revision.url || '',
    change: change.label ? { label: String(change.label), url: change.url || '' } : null,
    provider: metadata.provider || '',
    mark: '',
    markIcon: '',
    providerIcon: deploymentProviderIcon(metadata.provider),
    verb: 'Deployed',
    summary: '',
    runID: raw.run_id,
  };
}

// deploymentListModels maps a newest-first list of raw deployments to row models
// and marks the LIVE deployment. The live bundle is the newest *succeeded*
// deployment — a failed or pending newest attempt does NOT change what is running
// (ShinyHub auto-reverts a failed deploy), so position- or current_version-based
// marking would badge the wrong row. Rows arrive newest-first (id DESC), matching
// the server's release ranking.
export function deploymentListModels(rows, now = Date.now()) {
  const liveIdx = rows.findIndex(d => d.status === 'succeeded');
  return rows.map((d, i) =>
    deploymentRowModel(d, { isCurrent: i === liveIdx, now }),
  );
}

// deploymentTimelineModels collapses all attempts from one durable development
// session into one timeline item while retaining the complete row models for
// expansion. Non-development deployments keep their ordinary one-row shape.
export function deploymentTimelineModels(rows, now = Date.now()) {
  const rowModels = deploymentListModels(rows, now);
  const sessions = new Map();
  for (let i = 0; i < rows.length; i++) {
    const rawSession = rows[i].provenance && rows[i].provenance.development_session;
    if (!rawSession || !rawSession.id) continue;
    if (!sessions.has(rawSession.id)) sessions.set(rawSession.id, []);
    sessions.get(rawSession.id).push(rowModels[i]);
  }
  const emitted = new Set();
  const timeline = [];
  for (let i = 0; i < rows.length; i++) {
    const rawSession = rows[i].provenance && rows[i].provenance.development_session;
    if (!rawSession || !rawSession.id) {
      timeline.push({ kind: 'deployment', deployment: rowModels[i] });
      continue;
    }
    if (emitted.has(rawSession.id)) continue;
    emitted.add(rawSession.id);
    const attempts = sessions.get(rawSession.id);
    const failed = attempts.filter(a => a.status === 'failed').length;
    const pending = attempts.filter(a => a.status === 'pending').length;
    const latestRelease = attempts.find(a => a.releaseNumber != null);
    const actor = rows[i].provenance.origin && rows[i].provenance.origin.actor || '';
    const targetLabels = { existing: 'Existing app', created: 'New persistent app', ephemeral: 'Temporary app' };
    const started = rawSession.created_at ? new Date(rawSession.created_at) : null;
    const updated = rawSession.updated_at ? new Date(rawSession.updated_at) : null;
    timeline.push({
      kind: 'development-session',
      id: rawSession.id,
      target: rawSession.target_kind || 'existing',
      targetLabel: targetLabels[rawSession.target_kind] || 'Development app',
      status: rawSession.status || 'ended',
      actor,
      attempts,
      attemptCount: attempts.length,
      failedCount: failed,
      pendingCount: pending,
      isCurrent: attempts.some(a => a.isCurrent),
      latestReleaseLabel: latestRelease ? latestRelease.releaseLabel : '',
      relWhen: updated && Number.isFinite(updated.getTime()) ? relativeTime(updated, now) : '',
      absWhen: started && Number.isFinite(started.getTime()) ? started.toLocaleString() : '',
      expiresAt: rawSession.expires_at || '',
    });
  }
  return timeline;
}
