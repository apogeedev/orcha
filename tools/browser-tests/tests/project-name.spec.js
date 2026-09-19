// Regression test for orcha-htrsw6 / orcha-bonwr2: the dashboard top header
// must render the real project name from /api/config, and must fall back to
// "-" (never the hardcoded string "orcha") when the config fetch fails or
// the project name is empty.
//
// We mock /api/config at the browser layer so the test works on any machine
// regardless of the real project the dashboard is serving.

const { test, expect } = require('@playwright/test');

async function mockConfig(page, { status = 200, body }) {
  await page.route('**/api/config', async (route) => {
    await route.fulfill({
      status,
      contentType: 'application/json',
      body: JSON.stringify(body),
    });
  });
}

test('project name renders the configured project name', async ({ page }) => {
  await mockConfig(page, {
    status: 200,
    body: { project: { name: 'myproj' }, ask_user_email: false },
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await expect(page.getByTestId('project-name')).toHaveText('myproj');
});

test('project name falls back to "-" when /api/config fails', async ({ page }) => {
  await mockConfig(page, {
    status: 500,
    body: { error: 'config: read /x/.orcha/config.yaml: no such file or directory' },
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await expect(page.getByTestId('project-name')).toHaveText('-');
});

test('project name falls back to "-" when the project name is empty', async ({ page }) => {
  await mockConfig(page, {
    status: 200,
    body: { project: { name: '' }, ask_user_email: false },
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await expect(page.getByTestId('project-name')).toHaveText('-');
});
