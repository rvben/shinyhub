// The Go SDK generates the authorization URL and redeems the code from Chrome.
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
const requireDriver = createRequire(new URL('../loadtest/render/driver/package.json', import.meta.url));
const { chromium } = requireDriver('playwright');
const [authorization, callback] = process.argv.slice(2);
const browser = await chromium.launch({ channel: process.env.SHINYHUB_E2E_BROWSER_CHANNEL || 'chrome', headless: true });
const page = await browser.newPage({ ignoreHTTPSErrors: true });
page.on('pageerror', error => console.error(error.message));
try {
  await page.route(callback + '?*', route => route.fulfill({ contentType: 'text/plain', body: 'Connected' }));
  await page.goto(authorization);
  await page.locator('#login-username').fill('analytics-reader');
  await page.locator('#login-password').fill('seed-password');
  await page.locator('#login-form button[type=submit]').click();
  await page.getByRole('heading', { name: 'Connect to ShinyHub' }).waitFor();
  assert.ok(await page.getByText('analytics-reader', { exact: true }).isVisible());
  await page.getByRole('button', { name: 'Allow access' }).click();
  await page.waitForURL(callback + '?*');
  const cookies = await page.context().cookies(new URL(authorization).origin);
  const session = cookies.find(cookie => cookie.name === 'shiny_session');
  assert.ok(session);
  const claims = JSON.parse(Buffer.from(session.value.split('.')[1], 'base64url'));
  process.stdout.write(JSON.stringify({ location: page.url(), sessionID: claims.jti }));
} catch (error) {
  // Avoid logging the authorization URL or a code returned by the client redirect.
  console.error('Browser stopped at', new URL(page.url()).pathname, await page.title(), await page.locator('#login-error').allTextContents());
  throw error;
} finally {
  await browser.close();
}
