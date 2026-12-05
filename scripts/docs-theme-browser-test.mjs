// Check rendered documentation typography and contrast in both color schemes.
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';

const require = createRequire(new URL('../loadtest/render/driver/package.json', import.meta.url));
const { chromium } = require('playwright');
const origin = process.argv[2];
assert(origin && new URL(origin).hostname === '127.0.0.1', 'Pass the local documentation URL');

function luminance(color) {
  const channels = color.match(/[\d.]+/g).map(Number);
  assert(channels.length === 3 || channels[3] === 1, `Expected opaque color: ${color}`);
  return channels.slice(0, 3).map(n => n / 255)
    .map(n => n <= 0.04045 ? n / 12.92 : ((n + 0.055) / 1.055) ** 2.4)
    .reduce((sum, n, index) => sum + n * [0.2126, 0.7152, 0.0722][index], 0);
}

function contrast(fg, bg) {
  const values = [luminance(fg), luminance(bg)].sort((a, b) => b - a);
  return (values[0] + 0.05) / (values[1] + 0.05);
}

const browser = await chromium.launch({
  channel: process.env.SHINYHUB_E2E_BROWSER_CHANNEL || 'chrome',
  headless: true,
});
try {
  for (const width of [1280, 390]) {
    for (const scheme of ['slate', 'default']) {
      const page = await browser.newPage({ viewport: { width, height: 844 } });
      page.setDefaultTimeout(10000);
      // Keep the test hermetic; fonts and repository badges may use external services.
      await page.route("**/*", route => new URL(route.request().url()).origin === new URL(origin).origin ? route.continue() : route.abort());
      await page.goto(new URL('/reverse-proxy/oidc-bridge/', origin).href, { waitUntil: 'domcontentloaded' });
      if (await page.locator('body').getAttribute('data-md-color-scheme') !== scheme) {
        await page.locator('label[for="__palette_0"], label[for="__palette_1"]').filter({ visible: true }).first().click();
        await page.waitForFunction(expected => document.body.dataset.mdColorScheme === expected, scheme);
      }
      const metrics = await page.evaluate(() => {
        const styles = selector => getComputedStyle(document.querySelector(selector));
        return {
          body: getComputedStyle(document.body).backgroundColor,
          text: styles('.md-typeset p').color,
          link: styles('.md-typeset p a').color,
          font: styles('.md-typeset p').fontFamily,
          size: parseFloat(styles('.md-typeset p').fontSize),
          table: parseFloat(styles('.md-typeset td').fontSize),
          nav: parseFloat(styles('.md-source__repository').fontSize),
          skip: parseFloat(styles('.md-skip').fontSize),
          overflow: document.documentElement.scrollWidth > innerWidth,
        };
      });
      assert(metrics.font.includes('Manrope'), metrics.font);
      assert(metrics.size >= 14 && metrics.table >= 12 && metrics.nav >= 11 && metrics.skip >= 11);
      assert(contrast(metrics.text, metrics.body) >= 4.5);
      assert(contrast(metrics.link, metrics.body) >= 4.5);
      assert(!metrics.overflow);
      if (width === 1280) {
        const search = page.locator('.md-search__button');
        await search.focus();
        await page.waitForFunction(() => {
          const el = document.querySelector('.md-search__button');
          return !el.getAnimations().some(animation => animation.playState === 'running');
        });
        const colors = await search.evaluate(el => {
          const style = getComputedStyle(el);
          return [style.color, style.backgroundColor];
        });
        assert(contrast(...colors) >= 4.5, colors.join(' on '));
      }
      if (process.env.DOCS_THEME_SCREENSHOT_DIR) {
        await page.screenshot({ path: `${process.env.DOCS_THEME_SCREENSHOT_DIR}/docs-${scheme}-${width}.png` });
      }
      console.log(`Passed ${scheme} at ${width}px`);
      await page.close();
    }
  }
  console.log('Documentation theme: desktop/mobile dark/light typography, text/link contrast, search focus and overflow passed.');
} finally {
  await browser.close();
}
