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
  await page.goto(authorization);
  await page.locator('#login-username').fill('analytics-reader');
  await page.locator('#login-password').fill('seed-password');
  await page.locator('#login-form button[type=submit]').click();
  await page.getByRole('heading', { name: 'Connect to ShinyHub' }).waitFor();
  assert.ok(await page.getByText('analytics-reader', { exact: true }).isVisible());
  assert.ok(await page.getByText('Report client', { exact: true }).isVisible());
  assert.ok(await page.getByText(callback, { exact: true }).isVisible());
  assert.ok(await page.getByText(/return.*automatically/i).isVisible());
  for (const [choice, width] of [['Deny', 375], ['Allow access', 1280]]) {
    await page.setViewportSize({ width, height: 800 });
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
    const action = page.getByRole('button', { name: choice, exact: true });
    assert.ok((await action.boundingBox()).height >= 44);
    await action.click();
    await page.getByText('Returned to the client', { exact: true }).waitFor();
    assert.equal(new URL(page.url()).origin + new URL(page.url()).pathname, callback);
    if (choice === 'Deny') await page.goto(authorization);
  }
  const cookies = await page.context().cookies(new URL(authorization).origin);
  const session = cookies.find(cookie => cookie.name === 'shiny_session');
  assert.ok(session);
  const claims = JSON.parse(Buffer.from(session.value.split('.')[1], 'base64url'));
  process.stdout.write(JSON.stringify({ sessionID: claims.jti }));
} catch (error) {
  // Avoid logging the authorization URL or a code returned by the client redirect.
  console.error('Browser stopped at', new URL(page.url()).pathname, await page.title(), await page.locator('#login-error').allTextContents());
  throw error;
} finally {
  await browser.close();
}
