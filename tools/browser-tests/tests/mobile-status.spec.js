// Focused coverage for the mobile Status view (orcha-4giywk): step counts,
// Done collapse/expand, human/round chips, pause/push states, and full-height
// issue navigation. All API responses are mocked so this spec can run
// against any already-running orcha web server.
const { test, expect } = require('@playwright/test');

const DONE_TOTAL = 62; // exercises the existing 50+ cap convention
function doneIssues() {
  return Array.from({ length: DONE_TOTAL }, (_, i) => {
    const id = `orcha-done-${DONE_TOTAL - i}`;
    return i === 0
      ? { id, title: `Done issue ${id}`, runtime: 'codex' }
      : { id, title: `Done issue ${id}` };
  });
}

async function mockStatusApis(page, overrides = {}) {
  const payloads = Object.assign({
    '/api/status': {
      stats: { ready: 1, inFlight: 1, maxActive: 4, completed: DONE_TOTAL },
      issues: {
        ready: [{ id: 'orcha-ready-1', title: 'Ready issue', human: false, agentOverride: 'codex-sol' }],
        inProgress: [{ id: 'orcha-inprog-1', title: 'In progress issue', role: 'programmer', runtime: 'claude', agentOverride: 'codex-sol', fallback: true, fallbackFor: 'codex-sol', round: 2 }],
        inReview: [{ id: 'orcha-review-1', title: 'Human review issue', human: true, runtime: 'claude' }],
        done: doneIssues(),
      },
    },
    '/api/agents': [],
    '/api/usage': { claude: null, codex: null },
    '/api/agents/search': { results: [] },
  }, overrides);

  await page.route('**/api/**', async route => {
    const path = new URL(route.request().url()).pathname;
    if (path.startsWith('/api/issue/')) {
      const id = decodeURIComponent(path.slice('/api/issue/'.length));
      const issue = id === 'orcha-ready-1'
        ? {
            id, title: `Detail for ${id}`, owner: 'V', role: 'programmer', agentOverride: 'codex-sol', human: true,
            escalationReason: 'Needs a human decision', description: 'Detailed mobile modal description',
            deps: [{ id: 'orcha-dependency-1', title: 'Dependency detail', status: 'open' }],
            attachments: [{ uuid: 'mobile-image', filename: 'mobile-proof.png', mimeType: 'image/png', size: 3 }],
          }
        : { id, title: `Detail for ${id}`, owner: 'V', description: 'Dependency body', deps: [] };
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

test('mobile cards show agent overrides and launched runtime families', async ({ page }) => {
  await loadMobileStatus(page);
  const chip = id => page.locator(`[data-testid="mobile-status-chip"][data-issue-id="${id}"]`);

  const ready = chip('orcha-ready-1');
  await expect(ready.getByTestId('agent-chip')).toHaveText('agent:codex-sol');
  await expect(ready.getByTestId('runtime-family-pill')).toHaveCount(0);

  const inProgress = chip('orcha-inprog-1');
  await expect(inProgress.getByTestId('agent-chip')).toHaveText('agent:codex-sol');
  await expect(inProgress.getByTestId('runtime-family-pill')).toHaveText('claude');

  const inReview = chip('orcha-review-1');
  await expect(inReview.getByTestId('agent-chip')).toHaveCount(0);
  await expect(inReview.getByTestId('runtime-family-pill')).toHaveText('claude');
  for (const card of [ready, inProgress, inReview]) {
    expect((await card.boundingBox()).height).toBeGreaterThanOrEqual(44);
  }

  const doneStep = page.locator('[data-testid="mobile-status-step"][data-step="done"]');
  await doneStep.locator('div').first().click();
  const labeledDone = chip('orcha-done-62');
  await expect(labeledDone.getByTestId('runtime-family-pill')).toHaveText('codex');
  await expect(labeledDone.getByTestId('agent-chip')).toHaveCount(0);
  expect((await labeledDone.boundingBox()).height).toBeGreaterThanOrEqual(44);
  await expect(chip('orcha-done-61').getByTestId('runtime-family-pill')).toHaveCount(0);
});

test('tapping the mobile agent chip opens the same issue', async ({ page }) => {
  await loadMobileStatus(page);

  const chip = page.locator('[data-testid="mobile-status-chip"][data-issue-id="orcha-ready-1"]');
  await chip.getByTestId('agent-chip').click();
  const modal = page.getByTestId('issue-modal');
  await expect(modal).toBeVisible();
  await expect(modal).toContainText('Detail for orcha-ready-1');
});

test('desktop cards show overrides, runtime families, and fallback indicators', async ({ page }) => {
  await loadDesktopStatus(page);
  const card = id => page.locator(`[data-testid="kanban-card"][data-issue-id="${id}"]`);

  const ready = card('orcha-ready-1');
  await expect(ready.getByTestId('agent-chip')).toHaveText('agent:codex-sol');
  await expect(ready.getByTestId('runtime-family-pill')).toHaveCount(0);

  const inProgress = card('orcha-inprog-1');
  await expect(inProgress.getByTestId('agent-chip')).toHaveText('agent:codex-sol');
  await expect(inProgress.getByTestId('runtime-family-pill')).toHaveText('claude');
  await expect(inProgress.getByTestId('fallback-pill')).toBeVisible();

  const inReview = card('orcha-review-1');
  await expect(inReview.getByTestId('agent-chip')).toHaveCount(0);
  await expect(inReview.getByTestId('runtime-family-pill')).toHaveText('claude');
  await expect(inReview.getByTestId('fallback-pill')).toHaveCount(0);

  const labeledDone = card('orcha-done-62');
  await expect(labeledDone.getByTestId('runtime-family-pill')).toHaveText('codex');
  await expect(labeledDone.getByTestId('agent-chip')).toHaveCount(0);
  const unlabeledDone = card('orcha-done-61');
  await expect(unlabeledDone.getByTestId('agent-chip')).toHaveCount(0);
  await expect(unlabeledDone.getByTestId('runtime-family-pill')).toHaveCount(0);

  await ready.getByTestId('agent-chip').click();
  const modal = page.getByTestId('issue-modal');
  await expect(modal).toBeVisible();
  await expect(modal).toContainText('Detail for orcha-ready-1');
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
