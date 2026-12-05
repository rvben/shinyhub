// Exercise the reference app using its pinned requirements or a local ShinyHub URL.
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { spawn } from 'node:child_process';
import { createServer } from 'node:net';
import { once } from 'node:events';

const require = createRequire(new URL('../loadtest/render/driver/package.json', import.meta.url));
const { chromium } = require('playwright');
let url = process.argv[2];
let server, browser, startupError;
let output = '';
try {
  if (!url) {
    const reservation = createServer();
    reservation.listen(0, '127.0.0.1');
    await once(reservation, 'listening');
    const port = reservation.address().port;
    await new Promise((resolve, reject) => reservation.close(error => error ? reject(error) : resolve()));
    url = `http://127.0.0.1:${port}/`;
    const env = { ...process.env };
    for (const key of ['OPENAI_API_KEY', 'SHINYHUB_AGENT_AGUI_URL',
      'SHINYHUB_AGENT_AGUI_TOKEN', 'SHINYHUB_AGENT_BEDROCK_MODEL_ID']) {
      delete env[key];
    }
    server = spawn('python3', ['-m', 'shiny', 'run', '--host', '127.0.0.1',
      '--port', String(port), 'examples/agent-shiny-demo/app.py'], {
      env, stdio: ['ignore', 'pipe', 'pipe'],
    });
    server.stdout.on('data', data => { output = (output + data).slice(-8000); });
    server.stderr.on('data', data => { output = (output + data).slice(-8000); });
    server.on('error', error => { startupError = error; });
    const deadline = Date.now() + 15000;
    while (true) {
      if (startupError || server.exitCode !== null) {
        throw new Error(`Reference app failed: ${startupError || output}`);
      }
      try {
        if ((await fetch(url, { signal: AbortSignal.timeout(1000) })).ok) break;
      } catch { /* local test server is still starting */ }
      if (Date.now() >= deadline) throw new Error(`Reference app did not start: ${output}`);
      await new Promise(resolve => setTimeout(resolve, 100));
    }
  }
  assert.equal(new URL(url).hostname, '127.0.0.1', 'Use a local test instance');
  browser = await chromium.launch({
    channel: process.env.SHINYHUB_E2E_BROWSER_CHANNEL || 'chrome',
    headless: true,
  });
  const desktop = await browser.newPage({ viewport: { width: 1200, height: 800 } });
  desktop.setDefaultTimeout(10000);
  const errors = [];
  desktop.on('pageerror', (error) => errors.push(error.message));
  await desktop.goto(url);
  const within = desktop.getByText('Within target', { exact: true });
  const above = desktop.getByText('Above target', { exact: true });
  const result = desktop.locator('#agent-tool-result');
  await within.first().waitFor();
  assert.equal(await within.count(), 2);

  await desktop.locator('#try-agent-tool').click();
  await result.filter({ hasText: 'This week: 0 target checks above maximum, 0 unavailable.' }).waitFor();
  await desktop.locator('#period').selectOption('Last week', { force: true });
  await above.first().waitFor();
  assert.equal(await above.count(), 2);
  await desktop.locator('#try-agent-tool').click();
  await result.filter({ hasText: 'Last week: 2 target checks above maximum' }).waitFor();
  const comparison = await desktop.evaluate(() => window.shinyhubAgentTools.invoke('compare_dashboard_weeks', {}));
  assert.equal(comparison.difference_this_minus_last.error_rate_pct, -0.2);
  assert.equal(await desktop.locator('#period').inputValue(), 'Last week');

  const mobile = await browser.newPage({ viewport: { width: 390, height: 844 } });
  await mobile.goto(url);
  await mobile.getByText('Within target', { exact: true }).first().waitFor();
  assert.equal(await mobile.locator('#period').inputValue(), 'This week');
  assert(await mobile.evaluate(() => document.documentElement.scrollWidth <= innerWidth));

  if (process.env.AGENT_REFERENCE_SCREENSHOT_DIR) {
    const dir = process.env.AGENT_REFERENCE_SCREENSHOT_DIR;
    await desktop.screenshot({ path: dir + '/shinyhub-agent-desktop.png' });
    await mobile.screenshot({ path: dir + '/shinyhub-agent-mobile.png', fullPage: true });
  }
  assert.deepEqual(errors, []);
  console.log('Reference app: target checks, browser reads, period reactivity, comparison, session isolation and mobile layout passed.');
} finally {
  if (browser) await browser.close();
  if (server && server.exitCode === null) server.kill('SIGTERM');
}
