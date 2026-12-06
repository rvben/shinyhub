#!/usr/bin/env node

// Tiny Chrome DevTools Protocol driver for the release-like onboarding E2E.
// It deliberately uses only Node's built-in fetch/WebSocket APIs so contributors
// do not need Playwright, a downloaded browser, or another dependency tree.

import fs from 'node:fs/promises';

const [action, debuggerURL, value, arg1, arg2, arg3, arg4, arg5] = process.argv.slice(2);

if (!['approve', 'desktop', 'revoke', 'logs'].includes(action) || !debuggerURL || !value) {
  console.error(`usage:
  browser-onboarding-cdp.mjs approve <debugger-url> <pairing-url> <user-code> [username] [password] [screenshot] [check-wrong-code]
  browser-onboarding-cdp.mjs desktop <debugger-url> <consent-url> <username> <password> <allow|deny> [screenshot]
  browser-onboarding-cdp.mjs revoke  <debugger-url> <token-name> [username] [password] [screenshot]
  browser-onboarding-cdp.mjs logs    <debugger-url> <logs-url> <expected-log-line> <live|reconnected|history> [screenshot]`);
  process.exit(2);
}

// revoke and logs both take their screenshot path as their fourth argument
// (arg3); approve has one extra positional argument (the user code) ahead of
// it, so its screenshot path is arg4 instead. revoke() and the logs
// verification helpers below close over this shared binding rather than
// threading it through every call.
const screenshotPath = action === 'approve' ? arg4 : arg3;

class CDPClient {
  constructor(socket) {
    this.socket = socket;
    this.nextID = 1;
    this.pending = new Map();
  }

  static async connect(url) {
    const socket = new WebSocket(url);
    await new Promise((resolve, reject) => {
      socket.addEventListener('open', resolve, {once: true});
      socket.addEventListener('error', () => reject(new Error(`could not connect to Chrome at ${url}`)), {once: true});
    });
    const client = new CDPClient(socket);
    socket.addEventListener('message', event => client.receive(event.data));
    socket.addEventListener('close', () => {
      for (const {reject} of client.pending.values()) reject(new Error('Chrome DevTools connection closed'));
      client.pending.clear();
    });
    return client;
  }

  receive(data) {
    const message = JSON.parse(data);
    if (message.method === 'Page.javascriptDialogOpening') {
      void this.call('Page.handleJavaScriptDialog', {accept: true});
      return;
    }
    if (!message.id) return;
    const pending = this.pending.get(message.id);
    if (!pending) return;
    this.pending.delete(message.id);
    clearTimeout(pending.timer);
    if (message.error) pending.reject(new Error(`${pending.method}: ${message.error.message}`));
    else pending.resolve(message.result || {});
  }

  call(method, params = {}) {
    const id = this.nextID++;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`${method} timed out`));
      }, 15_000);
      this.pending.set(id, {resolve, reject, timer, method});
      this.socket.send(JSON.stringify({id, method, params}));
    });
  }

  close() {
    this.socket.close();
  }
}

async function pageTarget(baseURL) {
  for (let attempt = 0; attempt < 100; attempt++) {
    try {
      const targets = await fetch(`${baseURL}/json/list`).then(response => response.json());
      const page = targets.find(target => target.type === 'page');
      if (page?.webSocketDebuggerUrl) return page;
    } catch {
      // Chrome may have written DevToolsActivePort just before the endpoint is ready.
    }
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error(`Chrome exposed no page target at ${baseURL}`);
}

const visibleExpression = selector => `(() => {
  const element = document.querySelector(${JSON.stringify(selector)});
  if (!element || element.hidden) return false;
  const style = getComputedStyle(element);
  return style.display !== 'none' && style.visibility !== 'hidden';
})()`;

async function evaluate(client, expression) {
  const result = await client.call('Runtime.evaluate', {
    expression,
    awaitPromise: true,
    returnByValue: true,
  });
  if (result.exceptionDetails) {
    const detail = result.exceptionDetails.exception?.description || result.exceptionDetails.text;
    throw new Error(`browser evaluation failed: ${detail}`);
  }
  return result.result?.value;
}

async function waitFor(client, expression, label, timeout = 20_000) {
  const deadline = Date.now() + timeout;
  let lastError = '';
  while (Date.now() < deadline) {
    try {
      if (await evaluate(client, expression)) return;
    } catch (error) {
      lastError = error.message;
    }
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error(`timed out waiting for ${label}${lastError ? ` (${lastError})` : ''}`);
}

async function setInput(client, selector, inputValue) {
  const changed = await evaluate(client, `(() => {
    const element = document.querySelector(${JSON.stringify(selector)});
    if (!element) return false;
    const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
    setter.call(element, ${JSON.stringify(inputValue)});
    element.dispatchEvent(new Event('input', {bubbles: true}));
    element.dispatchEvent(new Event('change', {bubbles: true}));
    return true;
  })()`);
  if (!changed) throw new Error(`input not found: ${selector}`);
}

async function click(client, selector) {
  const clicked = await evaluate(client, `(() => {
    const element = document.querySelector(${JSON.stringify(selector)});
    if (!element || element.hidden || element.disabled) return false;
    element.focus();
    element.click();
    return true;
  })()`);
  if (!clicked) throw new Error(`button was unavailable: ${selector}`);
}

async function screenshot(client, path) {
  if (!path) return;
  const result = await client.call('Page.captureScreenshot', {format: 'png', fromSurface: true});
  await fs.writeFile(path, Buffer.from(result.data, 'base64'));
}

// approve drives the device-authorization flow a real person follows: open
// the bare (query-string-free) authorization page, sign in if needed, and
// type the short code the CLI printed in its own terminal. The page never
// carries the code, the credential hash, or the token name, so the only way
// to identify the newly created token afterward is to diff the token list
// against the snapshot taken just before submitting.
async function approve(client, pairingURL, userCode, username, password, screenshotPath, checkWrongCode) {
  if (!userCode || pairingURL.includes('?') || pairingURL.includes('shk_')) {
    throw new Error(`pairing URL unexpectedly carries query parameters, or no user code was supplied: ${JSON.stringify({pairingURL, userCode})}`);
  }

  await client.call('Page.navigate', {url: pairingURL});
  // Decide from the SPA's completed auth probe, not the static login shell.
  // On a returning visit that shell can be visible for a few milliseconds
  // before /api/auth/me restores the existing session and hides it.
  await waitFor(client, `['in', 'out'].includes(document.body.dataset.auth)`, 'the browser session check');

  if (await evaluate(client, `document.body.dataset.auth === 'out'`)) {
    if (!username || !password) throw new Error('the fresh browser requested sign-in credentials');
    await setInput(client, '#login-username', username);
    await setInput(client, '#login-password', password);
    await click(client, '#login-form button[type="submit"]');
    await waitFor(client, `document.body.dataset.auth === 'in'`, 'the completed sign-in');
  }

  await waitFor(client, visibleExpression('#cli-connect-panel'), 'the CLI connect code form');

  if (checkWrongCode) {
    // Makes the security property this flow exists for visible: a
    // syntactically valid but unregistered code must be rejected, and must
    // not approve anything, before the real code is ever typed.
    await setInput(client, '#cli-connect-code-input', 'ZZZZ-ZZZZ');
    await click(client, '#cli-connect-approve');
    await waitFor(client, visibleExpression('#cli-connect-error'), 'the wrong-code rejection');
    const rejection = await evaluate(client, `document.querySelector('#cli-connect-error')?.textContent.trim()`);
    if (!/invalid|expired/i.test(rejection || '')) {
      throw new Error(`wrong code was not clearly rejected: ${JSON.stringify(rejection)}`);
    }
    if (await evaluate(client, visibleExpression('#cli-connect-success'))) {
      throw new Error('a wrong code unexpectedly showed the connected confirmation');
    }
  }

  // Read the pre-approval token list through the same API the dashboard
  // itself calls, not the DOM: the DOM's own initial render is asynchronous
  // and racy to snapshot reliably, while this fetch is synchronous with the
  // page's own session.
  const beforeNames = await evaluate(client, `(async () => {
    const resp = await fetch('/api/tokens');
    if (!resp.ok) return {error: 'GET /api/tokens answered ' + resp.status};
    const body = await resp.json();
    const items = Array.isArray(body) ? body : body?.items;
    if (!Array.isArray(items)) return {error: 'GET /api/tokens returned no token list: ' + JSON.stringify(body)};
    return items.map(item => item.name);
  })()`);
  // Without a real snapshot every existing token would look newly created.
  if (!Array.isArray(beforeNames)) throw new Error(`could not snapshot the token list before approval: ${beforeNames?.error}`);

  await setInput(client, '#cli-connect-code-input', userCode);
  await click(client, '#cli-connect-approve');
  await waitFor(client, visibleExpression('#cli-connect-success'), 'the connected confirmation');
  const success = await evaluate(client, `document.querySelector('#cli-connect-success')?.textContent.trim()`);
  if (!success?.toLowerCase().includes('return to the shinyhub cli')) throw new Error(`unclear success copy: ${JSON.stringify(success)}`);

  await waitFor(
    client,
    `Array.from(document.querySelectorAll('[data-token-row] .token-name')).some(element => !${JSON.stringify(beforeNames)}.includes(element.textContent))`,
    'the newly created CLI token in the token list',
  );
  const tokenName = await evaluate(client, `Array.from(document.querySelectorAll('[data-token-row] .token-name')).map(element => element.textContent).find(name => !${JSON.stringify(beforeNames)}.includes(name))`);
  if (!tokenName) throw new Error('could not identify the newly created token by diffing the token list');
  await screenshot(client, screenshotPath);
  console.log(tokenName);
}

async function revoke(client, tokenName) {
  // The approval action leaves this isolated, authenticated browser on
  // /tokens. A separate driver process reconnects to that same real page here,
  // proving the session and token list survive beyond the approval automation.
  await waitFor(
    client,
    `Array.from(document.querySelectorAll('[data-token-row] .token-name')).some(element => element.textContent === ${JSON.stringify(tokenName)})`,
    `token ${tokenName}`,
  );
  const clicked = await evaluate(client, `(() => {
    const rows = Array.from(document.querySelectorAll('[data-token-row]'));
    const row = rows.find(candidate => candidate.querySelector('.token-name')?.textContent === ${JSON.stringify(tokenName)});
    const button = row?.querySelector('button[data-token-id]');
    if (!button) return false;
    button.focus();
    button.click();
    return true;
  })()`);
  if (!clicked) throw new Error(`revoke button unavailable for ${tokenName}`);
  await waitFor(client, visibleExpression('button[data-token-confirm]'), 'the inline revocation confirmation');
  await click(client, 'button[data-token-confirm]');
  await waitFor(
    client,
    `!Array.from(document.querySelectorAll('[data-token-row] .token-name')).some(element => element.textContent === ${JSON.stringify(tokenName)})`,
    `token ${tokenName} to disappear after revocation`,
  );
  await screenshot(client, screenshotPath);
}

const logLineDetailsExpression = expectedLine => `(() =>
  Array.from(document.querySelectorAll('.log-entry-message'))
    .filter(element => element.textContent === ${JSON.stringify(expectedLine)})
    .map(element => ({
      line: element.textContent,
      source: element.closest('.log-entry')?.querySelector('.log-entry-source')?.textContent.trim(),
    }))
)()`;

async function waitForExactReplicaLines(client, expectedLine, expectedSources) {
  await waitFor(
    client,
    `JSON.stringify(${logLineDetailsExpression(expectedLine)}.map(item => item.source).sort()) === ${JSON.stringify(JSON.stringify([...expectedSources].sort()))}`,
    `application startup output from ${expectedSources.join(' and ')}`,
    30_000,
  );
}

async function assertExactReplicaLines(client, expectedLine, expectedSources, label) {
  const details = await evaluate(client, logLineDetailsExpression(expectedLine));
  const actual = details.map(item => item.source).sort();
  const expected = [...expectedSources].sort();
  if (JSON.stringify(actual) !== JSON.stringify(expected)) {
    throw new Error(`${label}: got ${JSON.stringify(details)}, want one line from ${expected.join(' and ')}`);
  }
}

async function selectLogSource(client, labelPrefix) {
  const selected = await evaluate(client, `(() => {
    const select = document.querySelector('#logs-source');
    const option = Array.from(select?.options || []).find(candidate => candidate.textContent.trim().startsWith(${JSON.stringify(labelPrefix)}));
    if (!select || !option) return false;
    select.value = option.value;
    select.dispatchEvent(new Event('change', {bubbles: true}));
    return true;
  })()`);
  if (!selected) throw new Error(`log source unavailable: ${labelPrefix}`);
}

async function verifyMobileLogsLayout(client, screenshotPath) {
  await client.call('Emulation.setDeviceMetricsOverride', {
    width: 390,
    height: 844,
    deviceScaleFactor: 1,
    mobile: false,
  });
  try {
    const layout = await evaluate(client, `(() => {
      const selectors = ['#logs-source', '#logs-search', '#logs-pause', '#logs-copy', '#logs-download', '#detail-logs-body'];
      return {
        viewportWidth: innerWidth,
        documentWidth: document.documentElement.scrollWidth,
        controls: selectors.map(selector => {
          const rect = document.querySelector(selector)?.getBoundingClientRect();
          return {selector, left: rect?.left, right: rect?.right, width: rect?.width};
        }),
      };
    })()`);
    const invalidControl = layout.controls.find(control =>
      !(control.width > 0) || control.left < 0 || control.right > layout.viewportWidth + 0.5);
    // A vertical scrollbar can make documentElement.scrollWidth narrower than
    // innerWidth (15px on the GitHub runner). Only a document wider than the
    // viewport is horizontal overflow.
    if (layout.documentWidth > layout.viewportWidth + 0.5 || invalidControl) {
      throw new Error(`mobile logs layout overflowed: ${JSON.stringify({layout, invalidControl})}`);
    }
    await screenshot(client, screenshotPath);
  } finally {
    await client.call('Emulation.clearDeviceMetricsOverride');
  }
}

async function verifyLiveLogs(client, target, expectedLine) {
  await client.call('Page.navigate', {url: target.href});
  await waitFor(client, `location.pathname === ${JSON.stringify(target.pathname)}`, 'the app-detail logs route');
  await waitFor(client, `document.body.dataset.auth === 'in'`, 'the authenticated dashboard session');
  await waitFor(client, visibleExpression('#detail-logs-panel'), 'the app-detail logs panel');
  await waitFor(
    client,
    `document.querySelector('#app-context-nav [data-app-section="logs"]')?.getAttribute('aria-current') === 'page'`,
    'Logs to be the current app section',
  );
  await waitFor(
    client,
    `document.querySelector('.logs-status-text')?.textContent.trim() === 'Live · 2 connected sources'`,
    'two live application log streams',
    30_000,
  );
  await waitForExactReplicaLines(client, expectedLine, ['#0', '#1']);

  const initial = await evaluate(client, `(() => ({
    sourceOptions: Array.from(document.querySelectorAll('#logs-source option')).map(option => option.textContent.trim()),
    outputLabel: document.querySelector('#detail-logs-body')?.getAttribute('aria-label'),
    pauseDisabled: document.querySelector('#logs-pause')?.disabled,
  }))()`);
  if (initial.sourceOptions[0] !== 'All current replicas (2 live)' ||
      !initial.sourceOptions.some(option => option.startsWith('Replica #0: Running')) ||
      !initial.sourceOptions.some(option => option.startsWith('Replica #1: Running')) ||
      initial.outputLabel !== 'Application log output' || initial.pauseDisabled !== false) {
    throw new Error(`two-replica logs workspace contract was incomplete: ${JSON.stringify(initial)}`);
  }

  await verifyMobileLogsLayout(client, screenshotPath);
  await selectLogSource(client, 'Replica #1: Running');
  await waitFor(
    client,
    `new URL(location.href).searchParams.has('log_source') && document.querySelector('.logs-status-text')?.textContent.trim() === 'Live · 1 connected source'`,
    'the isolated Replica #1 stream and persistent URL selection',
  );
  await waitForExactReplicaLines(client, expectedLine, ['#1']);

  const beforeReload = await evaluate(client, `performance.timeOrigin`);
  await client.call('Page.reload');
  await waitFor(client, `performance.timeOrigin !== ${JSON.stringify(beforeReload)}`, 'the refreshed logs document');
  await waitFor(client, `document.body.dataset.auth === 'in'`, 'the restored authenticated session');
  await waitFor(
    client,
    `document.querySelector('#logs-source')?.selectedOptions[0]?.textContent.trim().startsWith('Replica #1: Running') && document.querySelector('.logs-status-text')?.textContent.trim() === 'Live · 1 connected source'`,
    'Replica #1 selection to survive refresh',
    30_000,
  );
  await waitForExactReplicaLines(client, expectedLine, ['#1']);
  console.log('LOGS LIVE PASS');
}

async function verifyReconnectedLogs(client, target, expectedLine) {
  await waitFor(client, `location.pathname === ${JSON.stringify(target.pathname)}`, 'the existing app-detail logs route');
  await waitFor(
    client,
    `document.querySelector('.logs-status-text')?.textContent.trim().startsWith('Reconnecting ·')`,
    'the selected native stream to notice the crashed control plane',
  );
  // The shell waits for this sentinel before restarting the control plane, so
  // observing the reconnecting state is deterministic rather than a race.
  if (!screenshotPath) throw new Error('reconnect verification requires a sentinel path');
  await fs.writeFile(`${screenshotPath}.ready`, 'ready\n');
  await waitFor(
    client,
    `document.querySelector('#logs-source')?.selectedOptions[0]?.textContent.trim().startsWith('Replica #1: Running') && document.querySelector('.logs-status-text')?.textContent.trim() === 'Live · 1 connected source'`,
    'Replica #1 to reconnect through the restarted control plane',
    45_000,
  );
  // onopen precedes any replayed message events. Give those events one turn to
  // arrive, then assert instead of accepting the pre-disconnect DOM before an
  // erroneous duplicate is appended.
  await new Promise(resolve => setTimeout(resolve, 750));
  await assertExactReplicaLines(client, expectedLine, ['#1'], 'reconnect duplicated application output');
  const restored = await evaluate(client, `(() => ({
    hasPersistentSelection: new URL(location.href).searchParams.has('log_source'),
    currentSection: document.querySelector('#app-context-nav [data-app-section="logs"]')?.getAttribute('aria-current'),
  }))()`);
  if (!restored.hasPersistentSelection || restored.currentSection !== 'page') {
    throw new Error(`reconnected logs lost navigation state: ${JSON.stringify(restored)}`);
  }
  await screenshot(client, screenshotPath);
  console.log('LOGS RECONNECTED PASS');
}

async function verifyHistoricalLogs(client, target, expectedLine) {
  await waitFor(client, `location.pathname === ${JSON.stringify(target.pathname)}`, 'the existing app-detail logs route');
  await waitFor(client, `document.body.dataset.auth === 'in'`, 'the authenticated dashboard session');
  try {
    await waitFor(
      client,
      `document.querySelector('#logs-source')?.selectedOptions[0]?.textContent.trim().startsWith('Replica #1: Stopped')`,
      'the selected Replica #1 run to become retained and stopped',
      30_000,
    );
  } catch (error) {
    const diagnostics = await evaluate(client, `(async () => {
      const response = await fetch('/api/apps/app/logs/sources');
      return {
        selected: document.querySelector('#logs-source')?.selectedOptions[0]?.textContent.trim(),
        status: document.querySelector('.logs-status-text')?.textContent.trim(),
        groups: Array.from(document.querySelectorAll('#logs-source optgroup')).map(group => ({
          label: group.label,
          options: Array.from(group.querySelectorAll('option')).map(option => option.textContent.trim()),
        })),
        sources: response.ok ? (await response.json()).sources : {httpStatus: response.status},
      };
    })()`);
    throw new Error(`${error.message}: ${JSON.stringify(diagnostics)}`);
  }
  await waitFor(
    client,
    `document.querySelector('.logs-status-text')?.textContent.trim() === '1 retained source · no live instances'`,
    'the retained-run status',
  );
  await waitForExactReplicaLines(client, expectedLine, ['#1']);

  const history = await evaluate(client, `(() => ({
    hasPersistentSelection: new URL(location.href).searchParams.has('log_source'),
    sourceOptions: Array.from(document.querySelectorAll('#logs-source option')).map(option => option.textContent.trim()),
    historyGroups: Array.from(document.querySelectorAll('#logs-source optgroup')).map(group => group.label),
    pauseDisabled: document.querySelector('#logs-pause')?.disabled,
  }))()`);
  if (!history.hasPersistentSelection || history.sourceOptions[0] !== 'All current replicas (1 live)' ||
      !history.sourceOptions.some(option => option.startsWith('Replica #0: Running')) ||
      !history.sourceOptions.some(option => option.startsWith('Replica #1:') && option.includes('Stopped')) ||
      !history.historyGroups.includes('Current runs') || history.pauseDisabled !== true) {
    throw new Error(`scale-down history contract was incomplete: ${JSON.stringify(history)}`);
  }
  await screenshot(client, screenshotPath);

  await selectLogSource(client, 'All current replicas');
  await waitFor(
    client,
    `!new URL(location.href).searchParams.has('log_source') && document.querySelector('.logs-status-text')?.textContent.trim() === 'Live · 1 connected source'`,
    'the merged live-and-retained view after leaving the stopped run',
    30_000,
  );
  await waitForExactReplicaLines(client, expectedLine, ['#0', '#1']);
  console.log('LOGS HISTORY PASS');
}

async function verifyLogs(client, logsURL, expectedLine, phase) {
  if (!expectedLine) throw new Error('logs verification requires an expected application log line');
  const target = new URL(logsURL);
  if (!/^\/apps\/[a-z0-9-]+\/logs$/.test(target.pathname)) {
    throw new Error(`invalid app logs URL: ${logsURL}`);
  }
  if (phase === 'live') await verifyLiveLogs(client, target, expectedLine);
  else if (phase === 'reconnected') await verifyReconnectedLogs(client, target, expectedLine);
  else if (phase === 'history') await verifyHistoricalLogs(client, target, expectedLine);
  else throw new Error(`unknown logs verification phase: ${phase}`);
}

let client;
try {
  const target = await pageTarget(debuggerURL.replace(/\/$/, ''));
  client = await CDPClient.connect(target.webSocketDebuggerUrl);
  await client.call('Page.enable');
  await client.call('Runtime.enable');
  if (action === 'approve') await approve(client, value, arg1, arg2, arg3, arg4, arg5 === 'check-wrong-code');
  else if (action === 'desktop') {
    await client.call('Page.navigate', {url:value});
    await waitFor(client, `['in', 'out'].includes(document.body.dataset.auth)`, 'the session check');
    if (await evaluate(client, `document.body.dataset.auth === 'out'`)) {
      await setInput(client, '#login-username', arg1);
      await setInput(client, '#login-password', arg2);
      await click(client, '#login-form button[type="submit"]');
    }
    await waitFor(client, `document.querySelector('#cli-desktop-allow')?.getClientRects().length > 0`, 'desktop consent');
    if (await evaluate(client, `document.querySelector('#cli-connect-code-input')?.getClientRects().length > 0`)) throw new Error('Desktop sign-in asks for a code');
    await screenshot(client, arg4);
    await click(client, arg3 === 'deny' ? '#cli-desktop-deny' : '#cli-desktop-allow');
    await waitFor(client, `location.href === ${JSON.stringify(new URL(value).href.split('?')[0])}`, 'the instance token page');
  }
  else if (action === 'revoke') await revoke(client, value, arg1, arg2, arg3);
  else await verifyLogs(client, value, arg1, arg2);
} catch (error) {
  console.error(`BROWSER ONBOARDING FAIL: ${error.stack || error.message}`);
  process.exitCode = 1;
} finally {
  client?.close();
}
