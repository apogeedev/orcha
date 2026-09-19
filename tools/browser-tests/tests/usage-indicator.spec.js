// Regression tests for orcha-xgql / orcha-xjhe / orcha-6ibo: the dashboard
// top bar must render a "Codex N% / M% | Claude N% / M%" usage chip when
// /api/usage returns valid payloads, render only the populated provider when
// one is null, and hide the chip entirely when both are null.
//
// We mock /api/usage at the browser layer so the test works on any machine
// regardless of whether real Claude/Codex credentials are configured.

const { test, expect } = require('@playwright/test');

async function mockUsage(page, body) {
  await page.route('**/api/usage', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(body),
    });
  });
}

const now = () => new Date().toISOString();

test('top bar renders both provider chips joined by " | "', async ({ page }) => {
  await mockUsage(page, {
    claude: { fiveHour: 10, sevenDay: 26 },
    codex:  { fiveHour: 15, sevenDay: 50 },
    fetchedAt: now(),
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const chip = page.getByText(/Codex\s+15%\s*\/\s*50%\s*\|\s*Claude\s+10%\s*\/\s*26%/);
  await expect(chip).toBeVisible();
});

test('codex-only renders Codex without leading separator', async ({ page }) => {
  await mockUsage(page, {
    claude: null,
    codex:  { fiveHour: 15, sevenDay: 50 },
    fetchedAt: now(),
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const chip = page.getByText(/Codex\s+15%\s*\/\s*50%/);
  await expect(chip).toBeVisible();
  await expect(page.getByText(/Claude\s+\d+%/)).toHaveCount(0);
});

test('claude-only renders Claude without leading separator', async ({ page }) => {
  await mockUsage(page, {
    claude: { fiveHour: 10, sevenDay: 26 },
    codex:  null,
    fetchedAt: now(),
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const chip = page.getByText(/Claude\s+10%\s*\/\s*26%/);
  await expect(chip).toBeVisible();
  await expect(page.getByText(/Codex\s+\d+%/)).toHaveCount(0);
  // No leading "|" — the visible chip text must not start with the separator.
  await expect(page.getByText(/^\s*\|/)).toHaveCount(0);
});

test('chip is hidden when both providers are null', async ({ page }) => {
  await mockUsage(page, {
    claude: null,
    codex:  null,
    claudeError: 'no creds',
    codexError:  'no creds',
    fetchedAt: now(),
  });

  await page.goto('/', { waitUntil: 'networkidle' });

  await expect(page.getByText(/Claude\s+\d+%/)).toHaveCount(0);
  await expect(page.getByText(/Codex\s+\d+%/)).toHaveCount(0);
});

test('codex with absent 5h window renders em dash in the 5h slot', async ({ page }) => {
  await mockUsage(page, {
    claude: null,
    codex:  { fiveHour: null, sevenDay: 11 },
    fetchedAt: now(),
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const chip = page.getByText(/Codex\s+—\s*\/\s*11%/);
  await expect(chip).toBeVisible();
});

test('warning color applied when any percentage >= 80', async ({ page }) => {
  await mockUsage(page, {
    claude: { fiveHour: 85, sevenDay: 30 },
    codex:  { fiveHour: 10, sevenDay: 20 },
    fetchedAt: now(),
  });

  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const chip = page.getByText(/Codex\s+10%\s*\/\s*20%\s*\|\s*Claude\s+85%\s*\/\s*30%/);
  await expect(chip).toBeVisible();
  const color = await chip.evaluate((el) => getComputedStyle(el).color);
  expect(color).toBe('rgb(224, 123, 0)');
});
