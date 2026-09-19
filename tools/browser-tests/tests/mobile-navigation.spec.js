// Responsive navigation behaviour for the dashboard shell. All API responses
// are mocked so this spec can run against any already-running orcha web server.
const { test, expect } = require('@playwright/test');

const reviewAgent = {
  id: 'orcha-review', issueId: 'orcha-review', card_id: 'orcha-review',
  status: 'running', window: 'orcha:1', role: 'programmer', runtime: 'codex',
};

async function mockDashboardApis(page) {
  await page.route('**/api/**', async route => {
    const path = new URL(route.request().url()).pathname;
    const payloads = {
      '/api/status': {
        // Use distinct values so the drawer test proves that each badge is
        // independently wired rather than finding the same value twice.
        stats: { ready: 2, inFlight: 3, maxActive: 5, completed: 0 },
        issues: { ready: [], inProgress: [{ id: 'orcha-review', round: 2 }], inReview: [], done: [] },
      },
      '/api/agents': [reviewAgent],
      // Keep a warning-level value here: drawer coverage must prove both the
      // status counts and the usage warning are still surfaced on a phone.
      '/api/usage': { claude: { fiveHour: 25, sevenDay: 40 }, codex: { fiveHour: 82, sevenDay: 61 } },
      '/api/version': { version: 'test', commit: 'test' },
      '/api/config': {},
      '/api/director/configs': { configs: [] },
      '/api/director/sessions': { sessions: [{ id: 'session-1', label: 'Planning session', windowStatus: 'running' }] },
      '/api/agents/search': { results: [] },
    };
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(payloads[path] || {}) });
  });
}

async function loadMobileDashboard(page) {
  await mockDashboardApis(page);
  await page.setViewportSize({ width: 768, height: 900 });
  await page.goto('/', { waitUntil: 'networkidle' });
  await expect(page.getByTestId('mobile-nav-toggle')).toBeVisible();
}

async function openDrawer(page) {
  await page.getByTestId('mobile-nav-toggle').click();
  await expect(page.getByTestId('mobile-drawer')).toBeVisible();
}

async function setSafeAreaInsets(page, insets) {
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('Emulation.setSafeAreaInsetsOverride', { insets });
}

test('switches navigation shell live at the 768px breakpoint', async ({ page }) => {
  await mockDashboardApis(page);
  await page.setViewportSize({ width: 769, height: 900 });
  await page.goto('/', { waitUntil: 'networkidle' });
  await expect(page.getByTestId('mobile-nav-toggle')).toHaveCount(0);

  await page.setViewportSize({ width: 768, height: 900 });
  await expect(page.getByTestId('mobile-nav-toggle')).toBeVisible();
  await page.setViewportSize({ width: 769, height: 900 });
  await expect(page.getByTestId('mobile-nav-toggle')).toHaveCount(0);
  await expect(page.getByTestId('project-name')).toBeVisible();
});

test('phone, breakpoint, and desktop layouts keep the document within the viewport', async ({ page }) => {
  await mockDashboardApis(page);
  for (const width of [390, 768, 769]) {
    await page.setViewportSize({ width, height: 844 });
    await page.goto('/', { waitUntil: 'networkidle' });
    const dimensions = await page.evaluate(() => ({
      scrollWidth: document.documentElement.scrollWidth,
      clientWidth: document.documentElement.clientWidth,
    }));
    expect(dimensions.scrollWidth, `${width}px layout must not overflow horizontally`).toBeLessThanOrEqual(dimensions.clientWidth);
    if (width <= 768) {
      const toggle = await page.getByTestId('mobile-nav-toggle').boundingBox();
      expect(toggle.width).toBeGreaterThanOrEqual(44);
      expect(toggle.height).toBeGreaterThanOrEqual(44);
    } else {
      await expect(page.getByTestId('project-name')).toBeVisible();
    }
  }
});

test('mobile drawer and primary controls honor deterministic safe-area insets', async ({ page }) => {
  await setSafeAreaInsets(page, { top: 24, right: 0, bottom: 20, left: 0 });
  await mockDashboardApis(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'networkidle' });
  await openDrawer(page);

  const drawerHeader = page.getByTestId('mobile-drawer').locator(':scope > div').first();
  await expect(drawerHeader).toHaveCSS('padding-top', '38px');
  const drawerFooter = page.getByTestId('mobile-drawer').locator(':scope > div').last();
  await expect(drawerFooter).toHaveCSS('padding-bottom', '32px');

  for (const control of [page.getByTestId('mobile-nav-toggle'), page.getByTestId('mobile-status-nav')]) {
    const box = await control.boundingBox();
    expect(box.width).toBeGreaterThanOrEqual(44);
    expect(box.height).toBeGreaterThanOrEqual(44);
  }
});

test('opens from hamburger or deliberate edge swipe, but not taps or vertical swipes', async ({ page }) => {
  await loadMobileDashboard(page);
  const shell = page.locator('#root > div').first();

  // An ordinary edge tap outside an actionable control must not be mistaken
  // for an opening swipe.
  await shell.dispatchEvent('pointerdown', { clientX: 10, clientY: 100, pointerType: 'touch' });
  await shell.dispatchEvent('pointerup', { clientX: 10, clientY: 100, pointerType: 'touch' });
  await expect(page.getByTestId('mobile-drawer')).toHaveCount(0);

  await shell.dispatchEvent('pointerdown', { clientX: 10, clientY: 100, pointerType: 'touch' });
  await shell.dispatchEvent('pointerup', { clientX: 10, clientY: 160, pointerType: 'touch' });
  await expect(page.getByTestId('mobile-drawer')).toHaveCount(0);

  await shell.dispatchEvent('pointerdown', { clientX: 10, clientY: 100, pointerType: 'touch' });
  await shell.dispatchEvent('pointerup', { clientX: 80, clientY: 104, pointerType: 'touch' });
  await expect(page.getByTestId('mobile-drawer')).toBeVisible();
  await page.getByTestId('mobile-drawer-scrim').click({ position: { x: 700, y: 400 } });
  await expect(page.getByTestId('mobile-drawer')).toHaveCount(0);

  await openDrawer(page);
  await page.getByTestId('mobile-drawer').dispatchEvent('pointerdown', { clientX: 250, clientY: 160, pointerType: 'touch' });
  await page.getByTestId('mobile-drawer').dispatchEvent('pointerup', { clientX: 150, clientY: 165, pointerType: 'touch' });
  await expect(page.getByTestId('mobile-drawer')).toHaveCount(0);
});

test('navigation closes the drawer and displays status-derived counts, rounds, and usage warning', async ({ page }) => {
  await loadMobileDashboard(page);
  await openDrawer(page);
  const status = page.getByTestId('mobile-status-nav');
  const countBadges = status.locator(':scope > span').last().locator(':scope > span');
  await expect(countBadges).toHaveCount(2);
  await expect(countBadges.nth(0)).toHaveText('2');
  await expect(countBadges.nth(1)).toHaveText('3');
  const usage = page.getByTestId('mobile-drawer').locator('div').last();
  await expect(usage).toContainText('Codex 82% / 61%');
  await expect(usage.locator('span')).toHaveCSS('color', 'rgb(224, 123, 0)');
  const agent = page.getByTestId('mobile-agent-orcha-review');
  await expect(agent).toContainText('round 2');
  await agent.click();
  await expect(page.getByTestId('mobile-drawer')).toHaveCount(0);
});

test('long press tolerates touch jitter, commits a rename, and suppresses navigation', async ({ page }) => {
  const renameCalls = [];
  await loadMobileDashboard(page);
  await page.route('**/api/director/sessions/session-1', async route => {
    renameCalls.push({ method: route.request().method(), body: route.request().postDataJSON() });
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 'session-1', label: 'Renamed planning', windowStatus: 'running' }) });
  });
  await openDrawer(page);
  const session = page.getByTestId('mobile-director-session-session-1');

  await session.dispatchEvent('pointerdown', { clientX: 120, clientY: 220, pointerType: 'touch' });
  await session.dispatchEvent('pointermove', { clientX: 126, clientY: 223, pointerType: 'touch' });
  await page.waitForTimeout(600);
  const input = session.locator('input');
  await expect(input).toBeVisible();
  await session.dispatchEvent('pointerup', { clientX: 126, clientY: 223, pointerType: 'touch' });
  await input.fill('Renamed planning');
  await input.press('Enter');
  await expect.poll(() => renameCalls.length).toBe(1);
  expect(renameCalls).toEqual([{ method: 'PATCH', body: { label: 'Renamed planning' } }]);
  await expect(session).toContainText('Renamed planning');
  await expect(page.getByTestId('mobile-drawer')).toBeVisible();
  await expect(page.getByTestId('page-title')).toHaveText('Status');
});
