// Small, action-aware audit detail model. Audit detail is persisted JSON or
// a plain "key=value" string (see internal/api/*.go's logAuditEvent calls).
// It is server-authored, not user-controlled, but the renderer still turns
// every field into a plain string so app.js can place it with textContent
// rather than ever interpreting it as markup.

// Turns a detail object's key into a table-friendly label: snake_case and
// dotted keys become capitalized words ("old_role" -> "Old role").
function humanizeDetailKey(key) {
  const labels = {memory_limit_mb: 'Memory limit', cpu_quota_percent: 'CPU limit', ip_address: 'IP address', user_id: 'User ID', run_id: 'Run ID'};
  if (labels[key]) return labels[key];
  const words = key.replace(/[._]+/g, ' ').trim();
  return words.charAt(0).toUpperCase() + words.slice(1);
}

function formatDetailValue(value) {
  if (value === null || value === undefined) return 'none';
  if (typeof value === 'object') return JSON.stringify(value);
  return String(value);
}

function isRecordedChange(value) {
  return value && typeof value === 'object' && !Array.isArray(value) && ('old' in value || 'new' in value);
}

// Most update_app fields are recorded as {old, new} pairs rather than a bare
// new value (see patchAppAuditDetail in internal/api/apps.go), so a change
// reads as "before -> after" instead of only the after side.
function formatDetailField(value, key) {
  const resourceUnit = key === 'memory_limit_mb' ? ' MiB' : key === 'cpu_quota_percent' ? '%' : null;
  const format = item => resourceUnit !== null && (typeof item === 'number' || item === null)
    ? item === null ? 'Server default' : item === 0 ? 'No limit' : `${item}${resourceUnit}` : formatDetailValue(item);
  if (isRecordedChange(value)) {
    return `${format(value.old)} → ${format(value.new)}`;
  }
  return format(value);
}

const KEYVALUE_PATTERN = /^(\w+=\S+)(\s+\w+=\S+)*$/;

export function auditDetailEntries(event) {
  if (!event || !event.detail) return [];
  const raw = event.detail;

  let parsed;
  try {
    parsed = typeof raw === 'string' ? JSON.parse(raw) : raw;
  } catch {
    parsed = null;
  }
  // AuditDetail replaces the entire object on an encoding failure. Check
  // before action-specific allowlists so failure never looks like no detail.
  if (parsed && typeof parsed === 'object' && !Array.isArray(parsed) && 'detail_error' in parsed) {
    return [{label: 'Detail unavailable', value: formatDetailValue(parsed.detail_error), isError: true}];
  }
  if (['schedule_activation_outcome', 'support_session.start', 'support_session.stop'].includes(event.action)) {
    return structuredAuditDetailEntries(event, parsed);
  }

  // Other actions use a flat JSON object or a plain key=value string.
  if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
    if (event.action === 'autoscale_scale_up' || event.action === 'autoscale_scale_down') {
      return recordedFields([
        ['Replicas before', parsed.from],
        ['Desired replicas', parsed.to],
        ['Replicas after', parsed.replicas_after ?? 'Not recorded'],
        ['Sessions', parsed.sessions],
        ['Target session load', Number.isFinite(parsed.target)
          ? parsed.target.toLocaleString('en', {style: 'percent', maximumSignificantDigits: 16}) : parsed.target],
        ['Reason', parsed.reason],
      ]);
    }
    return Object.entries(parsed)
      .filter(([, value]) => value !== null && value !== undefined && !(typeof value === 'string' && value.trim() === ''))
      .map(([key, value]) => ({label: humanizeDetailKey(key), value: formatDetailField(value, key),
        // Older events also record unchanged fields submitted by a form.
        // Keep that detail available without calling it a change in the row.
        ...(isRecordedChange(value) && JSON.stringify(value.old) !== JSON.stringify(value.new) ? {isChange: true} : {})}));
  }

  if (typeof raw === 'string' && raw.trim() !== '') {
    const trimmed = raw.trim();
    if (KEYVALUE_PATTERN.test(trimmed)) {
      return trimmed.split(/\s+/).map(pair => {
        const eq = pair.indexOf('=');
        return {label: humanizeDetailKey(pair.slice(0, eq)), value: pair.slice(eq + 1)};
      });
    }
    // Free-form text detail (e.g. "used=104857600 bytes, quota=500 MiB"):
    // show it verbatim rather than dropping it for not fitting a stricter
    // shape.
    return [{label: 'Detail', value: trimmed}];
  }

  return [];
}

// Small, action-aware audit detail model. Audit detail is persisted JSON, but
// the browser renders only explicitly allowed fields as text so malformed or
// unexpected payloads cannot become markup or an accidental secret dump.
function structuredAuditDetailEntries(event, detail) {
	if (!event || !['schedule_activation_outcome', 'support_session.start', 'support_session.stop'].includes(event.action)) return [];
	if (!detail || typeof detail !== 'object' || Array.isArray(detail)) return [];
	const support = event.action.startsWith('support_session.');
	const fields = support ? [
		['Administrator', detail.actor_username],
		['Represented user', detail.subject_username],
		['User ID', detail.subject_user_id],
		['App', detail.app_slug],
		['Reason', detail.reason],
		['Session ID', event.resource_id],
		[event.action === 'support_session.start' ? 'Started' : 'Recorded', auditTime(event.created_at)],
		['Deadline', auditTime(detail.expires_at)],
		['Ended', auditTime(detail.stopped_at)],
		['End cause', supportStopCause(detail.stop_reason)],
	] : [
		['Activation', detail.activation_id],
		['Schedule', detail.schedule_name],
		['Source run', detail.schedule_run_id],
		['Generation', detail.target_generation],
		['Outcome', detail.status],
		['Last phase', detail.phase],
		['Error', detail.error],
	];
	return recordedFields(fields);
}

function recordedFields(fields) {
	return fields
		.filter(([, value]) => ['string', 'number', 'boolean'].includes(typeof value) && String(value).trim() !== '')
		.map(([label, value]) => ({label, value: String(value)}));
}

function auditTime(value) {
  if (typeof value !== 'string' || !value) return '';
  const date = new Date(value);
  if (!Number.isFinite(date.getTime())) return value;
  return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'long' }).format(date);
}

function supportStopCause(value) {
  return ({ ended_by_actor: 'Ended in app', ended_from_dashboard: 'Ended from dashboard', signed_out: 'Administrator signed out',
    expired: 'Expired', activation_abandoned: 'Launch not completed', launch_failed: 'Launch failed',
    activation_failed: 'Activation failed' })[value] || value;
}
