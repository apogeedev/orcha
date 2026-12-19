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
  expect(color).toBe('rgb(138, 90, 0)');
});

// ─── Reset-time tooltip ──────────────────────────────────────────────────────

test.describe('usage reset tooltip', () => {
  test.use({ timezoneId: 'UTC' });

  async function openWithClock(page, { nowIso, body }) {
    const fixed = new Date(nowIso);
    await page.clock.install({ time: fixed });
    await page.clock.pauseAt(fixed);
    await mockUsage(page, body);
    await page.goto('/', { waitUntil: 'domcontentloaded' });
  }

  test('hover opens bubble with provider/window labels and same-day reset example', async ({ page }) => {
    await openWithClock(page, {
      nowIso: '2026-12-24T13:07:00Z',
      body: {
        claude: {
          fiveHour: 10, sevenDay: 26,
          fiveHourResetsAt: '2026-12-24T14:30:00Z',
          sevenDayResetsAt: '2026-12-28T15:30:00Z',
        },
        codex: {
          fiveHour: 15, sevenDay: 50,
          fiveHourResetsAt: '2026-12-24T14:30:00Z',
          sevenDayResetsAt: '2026-12-28T15:30:00Z',
        },
        fetchedAt: '2026-12-24T13:07:00Z',
      },
    });

    const chip = page.getByText(/Codex\s+15%\s*\/\s*50%\s*\|\s*Claude\s+10%\s*\/\s*26%/);
    await expect(chip).toBeVisible();
    await chip.hover();

    const tooltip = page.getByTestId('usage-reset-tooltip');
    await expect(tooltip).toBeVisible();
    const claudeRow = tooltip.getByTestId('usage-reset-row-Claude-5h');
    await expect(claudeRow).toContainText('Claude 5h');
    await expect(claudeRow).toContainText('reset in 1h23min (14:30)');
    const codexRow = tooltip.getByTestId('usage-reset-row-Codex-7d');
    await expect(codexRow).toContainText('Codex 7d');
    await expect(codexRow).toContainText('reset in 4d2h23min (Mon 15:30)');
  });

  test('keyboard focus opens bubble and shows later-day example with weekday', async ({ page }) => {
    await openWithClock(page, {
      nowIso: '2026-12-20T12:07:00Z',
      body: {
        claude: {
          fiveHour: 10, sevenDay: 26,
          fiveHourResetsAt: '2026-12-24T14:30:00Z',
        },
        codex: null,
        fetchedAt: '2026-12-20T12:07:00Z',
      },
    });

    const chip = page.getByText(/Claude\s+10%\s*\/\s*26%/);
    await chip.focus();
    const tooltip = page.getByTestId('usage-reset-tooltip');
    await expect(tooltip).toBeVisible();
    const row = tooltip.getByTestId('usage-reset-row-Claude-5h');
    await expect(row).toContainText('Claude 5h');
    await expect(row).toContainText('reset in 4d2h23min (Thu 14:30)');

    await chip.blur();
    await expect(tooltip).toHaveCount(0);
  });

  test('reset just past local midnight includes weekday and zero-padded time', async ({ page }) => {
    await openWithClock(page, {
      nowIso: '2026-12-24T23:45:00Z',
      body: {
        claude: {
          fiveHour: 10, sevenDay: 26,
          fiveHourResetsAt: '2026-12-25T00:10:00Z',
        },
        codex: null,
        fetchedAt: '2026-12-24T23:45:00Z',
      },
    });

    const chip = page.getByText(/Claude\s+10%\s*\/\s*26%/);
    await chip.hover();
    const tooltip = page.getByTestId('usage-reset-tooltip');
    await expect(tooltip).toBeVisible();
    await expect(tooltip.getByTestId('usage-reset-row-Claude-5h'))
      .toContainText('reset in 25min (Fri 00:10)');
  });

  test('future reset under one minute away renders <1min', async ({ page }) => {
    await openWithClock(page, {
      nowIso: '2026-12-24T13:07:00Z',
      body: {
        claude: {
          fiveHour: 10, sevenDay: 26,
          fiveHourResetsAt: '2026-12-24T13:07:30Z',
        },
        codex: null,
        fetchedAt: '2026-12-24T13:07:00Z',
      },
    });

    const chip = page.getByText(/Claude\s+10%\s*\/\s*26%/);
    await chip.hover();
    await expect(page.getByTestId('usage-reset-tooltip').getByTestId('usage-reset-row-Claude-5h'))
      .toContainText('reset in <1min (13:07)');
  });

  test('countdown updates while tooltip stays open without changing request cadence', async ({ page }) => {
    let usageRequests = 0;
    const fixed = new Date('2026-12-24T13:07:00Z');
    await page.clock.install({ time: fixed });
    await page.clock.pauseAt(fixed);
    await page.route('**/api/usage', async (route) => {
      usageRequests += 1;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          claude: {
            fiveHour: 10, sevenDay: 26,
            fiveHourResetsAt: '2026-12-24T14:30:00Z',
          },
          codex: null,
          fetchedAt: '2026-12-24T13:07:00Z',
        }),
      });
    });
    await page.goto('/', { waitUntil: 'domcontentloaded' });

    const chip = page.getByText(/Claude\s+10%\s*\/\s*26%/);
    await chip.hover();
    const tooltip = page.getByTestId('usage-reset-tooltip');
    await expect(tooltip.getByTestId('usage-reset-row-Claude-5h'))
      .toContainText('reset in 1h23min (14:30)');

    await page.clock.fastForward(60000);
    await expect(tooltip.getByTestId('usage-reset-row-Claude-5h'))
      .toContainText('reset in 1h22min (14:30)');
    expect(usageRequests).toBe(1);
  });

  test('missing, invalid, or expired timestamps yield no row and keep chip warning color', async ({ page }) => {
    await openWithClock(page, {
      nowIso: '2026-12-24T13:07:00Z',
      body: {
        claude: {
          fiveHour: 85, sevenDay: 30,
          fiveHourResetsAt: 'not-a-date',
          sevenDayResetsAt: '2026-12-24T12:00:00Z',
        },
        codex: {
          fiveHour: 10, sevenDay: 20,
          fiveHourResetsAt: null,
        },
        fetchedAt: '2026-12-24T13:07:00Z',
      },
    });

    const chip = page.getByText(/Codex\s+10%\s*\/\s*20%\s*\|\s*Claude\s+85%\s*\/\s*30%/);
    await expect(chip).toBeVisible();
    const color = await chip.evaluate((el) => getComputedStyle(el).color);
    expect(color).toBe('rgb(138, 90, 0)');

    await chip.hover();
    await expect(page.getByTestId('usage-reset-tooltip')).toHaveCount(0);
    await chip.focus();
    await expect(page.getByTestId('usage-reset-tooltip')).toHaveCount(0);
  });

  test('weekly-only codex shows only the 7d reset row', async ({ page }) => {
    await openWithClock(page, {
      nowIso: '2026-12-24T13:07:00Z',
      body: {
        claude: null,
        codex: {
          fiveHour: null, sevenDay: 11,
          fiveHourResetsAt: '2026-12-24T14:30:00Z',
          sevenDayResetsAt: '2026-12-26T14:30:00Z',
        },
        fetchedAt: '2026-12-24T13:07:00Z',
      },
    });

    const chip = page.getByText(/Codex\s+—\s*\/\s*11%/);
    await chip.hover();
    const tooltip = page.getByTestId('usage-reset-tooltip');
    await expect(tooltip).toBeVisible();
    await expect(tooltip.getByTestId('usage-reset-row-Codex-7d'))
      .toContainText('reset in 2d1h23min (Sat 14:30)');
    await expect(tooltip.getByTestId('usage-reset-row-Codex-5h')).toHaveCount(0);
  });
});
