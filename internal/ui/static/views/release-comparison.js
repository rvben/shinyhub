import { deploymentRowModel } from './deployment-row.js';

// Only a successful deployment is a release. The app-scoped bundle identity
// covers uploaded files, not runtime settings, secrets or persistent data.
function bundleVerdict(current, previous) {
  const keys = [current, previous].map(row => row.bundle_first_deployment_id);
  if (!keys.every(id => Number.isSafeInteger(id) && id > 0)) return 'Bundle comparison unavailable';
  return keys[0] === keys[1] ? 'Same bundle' : 'Different bundles';
}

function releaseFacts(raw) {
  const release = deploymentRowModel(raw);
  const revision = raw.provenance?.metadata?.revision;
  return [
    ['Started', release.time?.absolute],
    ['Source', release.source.label],
    ['Published by', release.publisher || raw.provenance?.origin?.actor],
    ['Revision', revision?.sha],
    ['Reference', revision?.ref],
    ['Change', release.source.change?.label],
    ['Rollback', release.restoredFromReleaseNumber ? `Restored from v${release.restoredFromReleaseNumber}` : null],
  ];
}

export function createReleaseComparison(panel) {
  const doc = panel.ownerDocument;
  const details = doc.createElement('details');
  details.className = 'release-compare';
  details.hidden = true;
  details.innerHTML = `<summary>Compare releases <span></span></summary>
    <div class="comparison-tools">
      <label>Compare with <select></select></label>
      <strong role="status"></strong>
    </div>
    <table><caption class="sr-only">Release details</caption>
      <thead><tr><td></td><th scope="col"></th><th scope="col"></th></tr></thead>
      <tbody></tbody>
    </table>
    <p>Bundle comparison covers uploaded files. Runtime settings and persistent data can change independently.</p>`;
  panel.querySelector('#detail-deployments-list').before(details);
  const select = details.querySelector('select');
  const summary = details.querySelector('summary span');
  const [left, right] = details.querySelectorAll('th');
  const body = details.querySelector('tbody');
  let releases = [];

  function render() {
    const current = releases[0];
    const previous = releases.find(row => String(row.id) === select.value);
    const verdict = bundleVerdict(current, previous);
    summary.textContent = `v${current.release_number} and v${previous.release_number}`;
    details.querySelector('strong').textContent = verdict;
    left.textContent = `Current · v${current.release_number}`;
    right.textContent = `v${previous.release_number}`;
    const prior = new Map(releaseFacts(previous));
    body.replaceChildren();
    for (const [label, value] of releaseFacts(current)) {
      const other = prior.get(label);
      if (!value && !other && label !== 'Started') continue;
      const row = body.insertRow();
      const header = doc.createElement('th');
      header.scope = 'row';
      header.textContent = label;
      row.append(header);
      for (const fact of [value, other]) row.insertCell().textContent = fact || 'Not recorded';
    }
  }

  select.addEventListener('change', render);
  return rows => {
    const selected = select.value;
    releases = rows.filter(row => row.status === 'succeeded');
    const current = releases[0];
    releases = releases.filter(row => Number.isSafeInteger(row.release_number) && row.release_number > 0);
    details.hidden = releases.length < 2 || releases[0] !== current;
    if (details.hidden) {
      details.open = false;
      select.replaceChildren();
      return;
    }
    const options = releases.slice(1).map(row => {
      const option = doc.createElement('option');
      option.value = String(row.id);
      option.textContent = `v${row.release_number}`;
      option.selected = option.value === selected;
      return option;
    });
    select.replaceChildren(...options);
    render();
  };
}
