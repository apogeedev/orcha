// Focused coverage for the mobile Status view (orcha-4giywk): step counts,
// Done collapse/expand, human/round chips, pause/push states, and full-height
// issue navigation. All API responses are mocked so this spec can run
// against any already-running orcha web server.
const { test, expect } = require('@playwright/test');

const DONE_TOTAL = 62; // exercises the existing 50+ cap convention
const EDGE_MODEL = 'long-model-name-for-the-card-at-the-right-edge-of-the-board';
const IN_PROGRESS = {
  id: 'orcha-inprog-1', title: 'In progress issue', role: 'programmer', human: true,
  agentOverride: 'codex-sol', maxRoundsOverride: 15, launchedAgent: 'claude-worker',
  runtime: 'claude', model: 'provider/archive/historical-model', effort: 'high',
  fallback: true, fallbackFor: 'codex-sol', round: 2,
};

function doneIssues() {
  return Array.from({ length: DONE_TOTAL }, (_, i) => {
    const id = `orcha-done-${DONE_TOTAL - i}`;
    const issue = { id, title: `Done issue ${id}` };
    if (i === 0) return { ...issue, runtime: 'codex' };
    if (i === 2) return { ...issue, launchedAgent: 'codex-reviewer', model: `provider/${EDGE_MODEL}` };
    return issue;
  });
}

async function mockStatusApis(page, overrides = {}) {
  const payloads = Object.assign({
    '/api/status': {
      stats: { ready: 1, inFlight: 1, maxActive: 4, completed: DONE_TOTAL },
      issues: {
        ready: [{ id: 'orcha-ready-1', title: 'Ready issue', human: false, agentOverride: 'codex-sol' }],
        inProgress: [IN_PROGRESS],
        inReview: [{ id: 'orcha-review-1', title: 'Human review issue', human: true, launchedAgent: 'codex-worker', runtime: 'codex' }],
        done: doneIssues(),
      },
    },
    '/api/agents': [],
    '/api/runtimes': [
      { name: 'codex-sol', runtime: 'codex', model: 'provider/current/configured-model', effort: 'low' },
      { name: 'claude-worker', runtime: 'claude', model: 'provider/current/reconfigured-model', effort: 'medium' },
    ],
    '/api/usage': { claude: null, codex: null },
    '/api/agents/search': { results: [] },
  }, overrides);

  await page.route('**/api/**', async route => {
    const path = new URL(route.request().url()).pathname;
    if (path.startsWith('/api/issue/')) {
      const id = decodeURIComponent(path.slice('/api/issue/'.length));
      const issue = id === 'orcha-ready-1'
        ? {
            id, title: `Detail for ${id}`, owner: 'tester', role: 'programmer', agentOverride: 'codex-sol', human: true,
            escalationReason: 'Needs a human decision', description: 'Detailed mobile modal description',
            deps: [{ id: 'orcha-dependency-1', title: 'Dependency detail', status: 'open' }],
            attachments: [{ uuid: 'mobile-image', filename: 'mobile-proof.png', mimeType: 'image/png', size: 3 }],
          }
        : { id, title: `Detail for ${id}`, owner: 'tester', description: 'Dependency body', deps: [] };
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(issue) });
      return;
    }
    if (path === '/api/conversation/orcha-ready-1/messages') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ messages: [{ seq: 1, role: 'assistant', rendered_text: 'Archived mobile conversation' }], total_count: 1 }) });
      return;
    }
    if (path in payloads) {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(payloads[path]) });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{}' });
  });
  // Routes run in reverse registration order; install this after the
  // catch-all so the inline image remains an image rather than falling back.
  await page.route('**/api/attachment/mobile-image', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'image/png',
      body: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64'),
    });
  });
}

async function loadMobileStatus(page) {
  await mockStatusApis(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'networkidle' });
  await expect(page.getByTestId('mobile-status-live-label')).toBeVisible();
}

async function loadDesktopStatus(page) {
  await mockStatusApis(page);
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.goto('/', { waitUntil: 'networkidle' });
  await expect(page.getByTestId('kanban-card').first()).toBeVisible();
}

function statusCard(page, testId, id) {
  return page.locator(`[data-testid="${testId}"][data-issue-id="${id}"]`);
}

async function expectStatusPills(card) {
  const pills = id => card(id).getByTestId(/-pill$/);
  await expect(pills('orcha-ready-1')).toHaveText(['override:codex-sol']);
  await expect(pills('orcha-inprog-1')).toHaveText([
    '[programmer]', 'needs human', 'override:codex-sol', 'max-rounds:15', 'claude-worker', 'fallback',
  ]);
  await expect(pills('orcha-review-1')).toHaveText(['needs human', 'codex-worker']);
  await expect(pills('orcha-done-62')).toHaveText(['codex']);
  await expect(card('orcha-done-62').getByTestId('agent-pill')).toHaveAttribute('data-runtime', 'codex');
  await expect(card('orcha-done-61')).toBeVisible();
  await expect(pills('orcha-done-61')).toHaveCount(0);
}

test('mobile cards show pills in order and omit missing metadata', async ({ page }) => {
  await loadMobileStatus(page);
  const card = id => statusCard(page, 'mobile-status-chip', id);
  const doneStep = page.locator('[data-testid="mobile-status-step"][data-step="done"]');
  await doneStep.locator('div').first().click();

  await expectStatusPills(card);
  for (const id of ['orcha-ready-1', 'orcha-inprog-1', 'orcha-review-1', 'orcha-done-62']) {
    expect((await card(id).boundingBox()).height).toBeGreaterThanOrEqual(44);
  }
});

test('pressing a mobile Status pill opens its issue and clears the tooltip', async ({ page }) => {
  await loadMobileStatus(page);
  const override = statusCard(page, 'mobile-status-chip', 'orcha-ready-1').getByTestId('override-pill');
  const tooltip = page.getByTestId('pill-tooltip');
  await override.hover();
  await expect(tooltip).toBeVisible();
  await override.click();

  const modal = page.getByTestId('issue-modal');
  await expect(modal).toContainText('Detail for orcha-ready-1');
  await expect(tooltip).toHaveCount(0);
});

test('desktop cards show pills in order and omit missing metadata', async ({ page }) => {
  await loadDesktopStatus(page);
  await expectStatusPills(id => statusCard(page, 'kanban-card', id));
});

test('tooltips show configured override details and historical launch details', async ({ page }) => {
  await loadDesktopStatus(page);
  const card = statusCard(page, 'kanban-card', 'orcha-inprog-1');
  const tooltip = page.getByTestId('pill-tooltip');
  const lines = tooltip.locator('span');

  await card.getByTestId('override-pill').hover();
  await expect(lines).toHaveText([
    'agent:codex-sol', 'runtime: codex', 'model: configured-model', 'effort: low',
  ]);
  await card.getByTestId('agent-pill').hover();
  await expect(lines).toHaveText(['runtime: claude', 'model: historical-model', 'effort: high']);
  await card.getByTestId('role-pill').hover();
  await expect(lines).toHaveText(['role:programmer']);
  await card.getByTestId('max-rounds-pill').hover();
  await expect(lines).toHaveText(['override-max-rounds:15']);
  await card.getByTestId('fallback-pill').hover();
  await expect(tooltip).toHaveCount(0);
});

test('launched-agent colors match within a runtime and differ across runtimes', async ({ page }) => {
  await loadDesktopStatus(page);
  const agent = id => statusCard(page, 'kanban-card', id).getByTestId('agent-pill');
  const worker = agent('orcha-review-1');
  const reviewer = agent('orcha-done-60');
  const claude = agent('orcha-inprog-1');

  await expect(worker).toHaveText('codex-worker');
  await expect(worker).toHaveAttribute('data-runtime', 'codex');
  await expect(reviewer).toHaveText('codex-reviewer');
  await expect(reviewer).toHaveAttribute('data-runtime', 'codex');
  await expect(claude).toHaveAttribute('data-runtime', 'claude');

  const color = await worker.evaluate(pill => getComputedStyle(pill).backgroundColor);
  await expect(reviewer).toHaveCSS('background-color', color);
  await expect(claude).not.toHaveCSS('background-color', color);
});

test('the edge tooltip stays fully visible and disappears when its Status card opens', async ({ page }) => {
  await loadDesktopStatus(page);
  const agent = statusCard(page, 'kanban-card', 'orcha-done-60').getByTestId('agent-pill');
  const tooltip = page.getByTestId('pill-tooltip');
  await agent.hover();
  await expect(tooltip).toBeVisible();
  await expect(tooltip.locator('span')).toHaveText(['runtime: codex', `model: ${EDGE_MODEL}`]);

  const anchor = await agent.boundingBox();
  const box = await tooltip.boundingBox();
  const viewport = await page.evaluate(() => ({
    width: document.documentElement.clientWidth,
    height: document.documentElement.clientHeight,
  }));
  // The unadjusted position would put this tooltip beyond the right edge.
  expect(anchor.x + box.width).toBeGreaterThan(viewport.width);
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.y).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(viewport.width);
  expect(box.y + box.height).toBeLessThanOrEqual(viewport.height);
  await expect(page.locator('body > [data-testid="pill-tooltip"]')).toBeVisible();

  await agent.click();
  await expect(page.getByTestId('issue-modal')).toContainText('Detail for orcha-done-60');
  await expect(tooltip).toHaveCount(0);
});

test('Tab opens a tooltip on a focused issue popup pill', async ({ page }) => {
  await loadDesktopStatus(page);
  await statusCard(page, 'kanban-card', 'orcha-ready-1').click();
  const modal = page.getByTestId('issue-modal');
  await expect(modal).toContainText('Detail for orcha-ready-1');

  const override = modal.getByTestId('override-pill');
  await modal.getByTestId('human-pill').focus();
  await page.keyboard.press('Tab');
  await expect(override).toBeFocused();
  const tooltip = page.getByRole('tooltip');
  await expect(tooltip.locator('span')).toHaveText([
    'agent:codex-sol', 'runtime: codex', 'model: configured-model', 'effort: low',
  ]);
  await expect(override).toHaveAttribute('aria-describedby', await tooltip.getAttribute('id'));
});

test('shows correct step counts and in-progress max from stats.maxActive', async ({ page }) => {
  await loadMobileStatus(page);

  const readyStep = page.locator('[data-testid="mobile-status-step"][data-step="ready"]');
  await expect(readyStep).toContainText('1');

  const inProgressStep = page.locator('[data-testid="mobile-status-step"][data-step="inProgress"]');
  await expect(inProgressStep).toContainText('1');
  await expect(inProgressStep).toContainText('/ 4 max');

  const inReviewStep = page.locator('[data-testid="mobile-status-step"][data-step="inReview"]');
  await expect(inReviewStep).toContainText('1');

  const doneStep = page.locator('[data-testid="mobile-status-step"][data-step="done"]');
  await expect(doneStep).toContainText('50+');
  await expect(doneStep).toContainText('last: orcha-done-62');
});

test('Done is collapsed by default and expands/collapses on tap with a 50-chip cap', async ({ page }) => {
  await loadMobileStatus(page);

  await expect(page.getByTestId('mobile-status-done-chips')).toHaveCount(0);

  const doneStep = page.locator('[data-testid="mobile-status-step"][data-step="done"]');
  await doneStep.locator('div').first().click();

  const doneChips = page.getByTestId('mobile-status-done-chips');
  await expect(doneChips).toBeVisible();
  await expect(doneChips.getByTestId('mobile-status-chip')).toHaveCount(50);

  await doneStep.locator('div').first().click();
  await expect(page.getByTestId('mobile-status-done-chips')).toHaveCount(0);
});

test('human issues render pink chip treatment and review rounds appear inline', async ({ page }) => {
  await loadMobileStatus(page);

  const humanChip = page.locator('[data-testid="mobile-status-chip"][data-issue-id="orcha-review-1"]');
  await expect(humanChip).toBeVisible();
  await expect(humanChip).toHaveCSS('background-color', 'rgb(253, 184, 212)');

  const roundChip = page.locator('[data-testid="mobile-status-chip"][data-issue-id="orcha-inprog-1"]');
  await expect(roundChip).toContainText('round 2');

  // Acceptance criterion 4: tap target stays at/above 44px.
  const box = await humanChip.boundingBox();
  expect(box.height).toBeGreaterThanOrEqual(44);
});

test('pause/resume and push states reflect and invoke the same endpoints as desktop', async ({ page }) => {
  const pauseCalls = [];
  const pushCalls = [];
  let resolveFirstPush;
  await mockStatusApis(page);
  await page.route('**/api/pause', async route => {
    pauseCalls.push({ method: route.request().method(), body: route.request().postDataJSON() });
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{"ok":true}' });
  });
  await page.route('**/api/push', async route => {
    pushCalls.push({ method: route.request().method(), body: route.request().postData() });
    if (pushCalls.length === 1) {
      await new Promise(resolve => { resolveFirstPush = resolve; });
      await route.fulfill({ status: 200, contentType: 'application/json', body: '{"ok":true}' });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{"ok":false,"error":"push failed"}' });
  });
  await page.clock.install();
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'networkidle' });

  await page.getByLabel('Pause daemon').click();
  await expect.poll(() => pauseCalls.length).toBe(1);
  expect(pauseCalls).toEqual([{ method: 'POST', body: { paused: true } }]);
  await page.getByLabel('Resume daemon').click();
  await expect.poll(() => pauseCalls.length).toBe(2);
  expect(pauseCalls).toEqual([
    { method: 'POST', body: { paused: true } },
    { method: 'POST', body: { paused: false } },
  ]);

  await page.getByTestId('mobile-push-pill').click();
  await expect.poll(() => pushCalls.length).toBe(1);
  expect(pushCalls).toEqual([{ method: 'POST', body: null }]);
  await expect(page.getByTestId('mobile-push-pill')).toContainText('Pushing');
  resolveFirstPush();
  await expect(page.getByTestId('mobile-push-pill')).toContainText('Pushed');
  await page.clock.fastForward(2600);
  await expect(page.getByTestId('mobile-push-pill')).toContainText('Push');

  await page.getByTestId('mobile-push-pill').click();
  await expect.poll(() => pushCalls.length).toBe(2);
  expect(pushCalls).toEqual([
    { method: 'POST', body: null },
    { method: 'POST', body: null },
  ]);
  await expect(page.locator('text=push error: push failed')).toBeVisible();
  await page.getByLabel('Dismiss push error').click();
  await expect(page.locator('text=push error: push failed')).toHaveCount(0);
});

test('mobile issue sheet is full-height and retains metadata, detail navigation, attachments, and conversation routing', async ({ page }) => {
  await loadMobileStatus(page);

  await page.locator('[data-testid="mobile-status-chip"][data-issue-id="orcha-ready-1"]').click();

  const modal = page.getByTestId('issue-modal');
  await expect(modal).toBeVisible();
  await expect(modal).toHaveAttribute('data-mobile', 'true');
  await expect(modal).toContainText('Detail for orcha-ready-1');
  await expect(modal).toContainText('Needs a human decision');
  await expect(modal).toContainText('Detailed mobile modal description');
  await expect(modal).toContainText('Dependency detail');
  await expect(modal.getByText('Attachments', { exact: true })).toBeVisible();
  const modalBox = await modal.boundingBox();
  expect(Math.round(modalBox.height)).toBe(844);

  await modal.locator('img[alt="mobile-proof.png"]').click();
  const lightbox = page.locator('div:has(> img):has(> button[title="close"])');
  await expect(lightbox).toBeVisible();
  await expect(lightbox.locator('img')).toHaveAttribute('src', /\/api\/attachment\/mobile-image$/);
  await lightbox.getByTitle('close').click();
  await expect(lightbox).toHaveCount(0);

  await modal.getByText('Dependency detail').click();
  await expect(modal).toContainText('Detail for orcha-dependency-1');
  await modal.getByTitle('back').click();
  await expect(modal).toContainText('Detail for orcha-ready-1');

  // Closing a focused mobile sheet is distinct from dependency back navigation.
  await modal.getByTitle('close').click();
  await expect(modal).toHaveCount(0);

  await page.locator('[data-testid="mobile-status-chip"][data-issue-id="orcha-ready-1"]').click();
  const reopenedModal = page.getByTestId('issue-modal');
  await expect(reopenedModal).toBeVisible();

  await reopenedModal.getByTestId('issue-modal-conversation-btn').click();
  await expect(reopenedModal).toHaveCount(0);
  // On mobile the sidebar (and its archived tab) is closed; assert the route
  // through the active archived pane instead of a desktop-only sidebar node.
  await expect(page.getByTestId('agent-pane-output').locator('xpath=..')).toContainText('orcha-ready-1');
  await expect(page.getByTestId('agent-pane-output')).toContainText('Archived mobile conversation');
});
