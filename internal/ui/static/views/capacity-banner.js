// A blocked deployment leaves the serving app healthy. Explain the manual
// retry separately from crash/connectivity warnings and automatic roll retries.
export function capacityBanner(doc, envelope) {
  const update = envelope?.update_status;
  if (update?.state !== 'blocked_capacity') return null;
  const banner = doc.createElement('div');
  banner.className = 'conn-banner capacity-banner';
  banner.setAttribute('role', 'status');
  const title = doc.createElement('div');
  title.className = 'conn-banner-title';
  title.textContent = 'Update blocked by capacity';
  const body = doc.createElement('p');
  body.className = 'conn-banner-body';
  const reason = update.reason?.trim();
  const advice = update.next_action?.trim() || 'Free or add capacity, then retry the deployment.';
  const steps = advice.split('; ').filter(step => !reason?.endsWith(step));
  const sentence = text => text[0].toUpperCase() + text.slice(1) + (/[.!?]$/.test(text) ? '' : '.');
  body.textContent = steps.filter(Boolean).map(sentence).join(' ');
  const manual = doc.createElement('strong');
  manual.textContent = 'This deployment will not retry automatically.';
  body.append(' ', manual);
  banner.append(title);
  if (reason) {
    const cause = doc.createElement('p');
    cause.className = 'conn-banner-body';
    cause.textContent = sentence(reason);
    banner.append(cause);
  }
  banner.append(body);
  return banner;
}
