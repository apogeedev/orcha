// Smoke test: load the orcha dashboard and assert it renders without
// console errors or uncaught page errors.
//
// Prereq: an `orcha web` server is already running at ORCHA_WEB_URL
// (default http://127.0.0.1:8090). This spec does not start the server.

const { test, expect } = require('@playwright/test');

test('dashboard renders without console or runtime errors', async ({ page }) => {
  const consoleErrors = [];
  const pageErrors = [];

  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      consoleErrors.push(msg.text());
    }
  });
  page.on('pageerror', (err) => {
    pageErrors.push(`${err.name}: ${err.message}`);
  });

  const response = await page.goto('/', { waitUntil: 'networkidle' });
  expect(response, 'navigation response').not.toBeNull();
  expect(response.ok(), `HTTP ${response.status()} for /`).toBeTruthy();

  // The dashboard mounts React into <div id="root">; wait for any child
  // node to confirm the JSX bundle compiled and ran in-browser.
  await expect(page.locator('#root *').first()).toBeVisible();

  expect(pageErrors, 'uncaught page errors').toEqual([]);
  expect(consoleErrors, 'console errors').toEqual([]);
});
