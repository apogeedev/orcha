// Playwright config for orcha web UI smoke tests.
// Targets an already-running `orcha web` server (default 127.0.0.1:8090).
// Override the base URL with ORCHA_WEB_URL.

const { defineConfig, devices } = require('@playwright/test');

const baseURL = process.env.ORCHA_WEB_URL || 'http://127.0.0.1:8090';

module.exports = defineConfig({
  testDir: './tests',
  timeout: 30_000,
  expect: { timeout: 5_000 },
  fullyParallel: true,
  reporter: [['list']],
  use: {
    baseURL,
    headless: true,
    trace: 'retain-on-failure',
  },
  projects: [
    {
      name: 'chromium',
      use: { ...devices['Desktop Chrome'] },
    },
  ],
});
