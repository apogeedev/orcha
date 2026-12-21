// Runs against the isolated daemon and fixtures from tests/runtime_change_e2e.sh.
const { test, expect } = require('@playwright/test');

const AGENT_CARD_ID = process.env.TEST_AGENT_CARD_ID;
const REVIEW_CARD_ID = process.env.TEST_REVIEW_CARD_ID;
const CLOSED_CARD_ID = process.env.TEST_CLOSED_CARD_ID;

test.beforeAll(() => {
  for (const key of [
    'TEST_AGENT_CARD_ID', 'TEST_REVIEW_CARD_ID', 'TEST_CLOSED_CARD_ID', 'TEST_CLOSED_CARD_TITLE',
  ]) {
    if (!process.env[key]) throw new Error(`${key} env var is not set`);
  }
});

function boardCard(page, cardId, testId = 'kanban-card') {
  return page.locator(`[data-testid="${testId}"][data-issue-id="${cardId}"]`);
}

async function openCard(page, cardId, testId) {
  await page.goto('/', { waitUntil: 'networkidle' });
  await boardCard(page, cardId, testId).click();
  const modal = page.getByTestId('issue-modal');
  await expect(modal).toBeVisible();
  return modal;
}

async function changeAgent(page, modal, cardId, current, next) {
  await modal.getByTestId('issue-modal-agent-btn').click();
  const dialog = page.getByTestId('agent-modal');
  await dialog.getByRole('button', { name: `${current} ▾`, exact: true }).click();
  await dialog.getByRole('button', { name: next || 'Default', exact: true }).click();

  const patch = page.waitForResponse(response => (
    response.request().method() === 'PATCH' &&
    new URL(response.url()).pathname === `/api/issue/${cardId}`
  ));
  await dialog.getByTestId('agent-modal-save-btn').click();
  const response = await patch;
  expect(response.request().postDataJSON()).toEqual({ agent: next });
  expect(response.ok()).toBe(true);
  await expect(dialog).not.toBeVisible();
}

test('desktop agent dialog sets an override and clears it with Default', async ({ page }) => {
  const modal = await openCard(page, AGENT_CARD_ID);
  await expect(modal).not.toHaveAttribute('data-mobile', 'true');
  const override = boardCard(page, AGENT_CARD_ID).getByTestId('override-pill');
  await expect(override).toHaveCount(0);

  await page.evaluate(() => { window.agentDialogTestPage = true; });
  await changeAgent(page, modal, AGENT_CARD_ID, 'Default', 'claude');
  await expect(modal.getByTestId('override-pill')).toHaveText('override:claude');
  await page.keyboard.press('Escape');
  await expect(modal).not.toBeAttached();
  await expect(override).toHaveText('override:claude', { timeout: 15_000 });

  await boardCard(page, AGENT_CARD_ID).click();
  await changeAgent(page, modal, AGENT_CARD_ID, 'claude', '');
  await expect(modal.getByTestId('override-pill')).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(modal).not.toBeAttached();
  await expect(override).toHaveCount(0, { timeout: 15_000 });

  expect(await page.evaluate(() => window.agentDialogTestPage)).toBe(true);
  await page.reload({ waitUntil: 'networkidle' });
  await expect(boardCard(page, AGENT_CARD_ID)).toBeVisible();
  await expect(override).toHaveCount(0);
});

test('review card dialog replaces its own override', async ({ page }) => {
  const modal = await openCard(page, REVIEW_CARD_ID);
  await expect(modal.getByTestId('override-pill')).toHaveText('override:claude');
  await changeAgent(page, modal, REVIEW_CARD_ID, 'claude', 'opencode-qa');
  await expect(modal.getByTestId('override-pill')).toHaveText('override:opencode-qa');
  await page.keyboard.press('Escape');
  await expect(modal).not.toBeAttached();
  await expect(boardCard(page, REVIEW_CARD_ID).getByTestId('override-pill'))
    .toHaveText('override:opencode-qa', { timeout: 15_000 });
});

test('mobile issue modal offers the agent control', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const modal = await openCard(page, AGENT_CARD_ID, 'mobile-status-chip');
  await expect(modal).toHaveAttribute('data-mobile', 'true');
  await expect(modal.getByTestId('issue-modal-agent-btn')).toBeVisible();
});

test('closed card hides the agent control', async ({ page }) => {
  const modal = await openCard(page, CLOSED_CARD_ID);
  await expect(modal.getByText(process.env.TEST_CLOSED_CARD_TITLE, { exact: true })).toBeVisible();
  await expect(modal.getByTestId('issue-modal-agent-btn')).not.toBeAttached();
});
