// Change-runtime e2e test (bdd orcha-tmpbgu, covering the card-modal runtime
// control added by orcha-yx5zam).
//
// Drives the browser-side wiring that only a real page can exercise: the
// issue-modal-runtime-btn control is rendered by the headerRow shared by BOTH
// IssueModal call sites (desktop and mobile), so a regression that threads the
// runtimes/onSetRuntime props to only one of them would silently drop the
// control from the other — exactly the class of bug the Go unit tests cannot
// see. Also opens the runtime-modal dialog and saves a runtime change through
// it (pill -> dropdown option -> save), which the bash harness
// (tests/runtime_change_e2e.sh) then verifies landed in the bdd store.
//
// Prereq: the bash harness has already started an isolated orcha daemon at
// ORCHA_WEB_URL, with:
//   - TEST_RUNTIME_CARD_ID / TEST_RUNTIME_CARD_TITLE: an open, non-review
//     card whose runtime: and override: labels name TEST_UI_CURRENT_AGENT (the
//     pill preselects it). This test changes it to TEST_UI_TARGET_AGENT via
//     the dialog. The harness runs it a second time with a new pair to prove
//     the override tag is replaced.
//   - TEST_CLOSED_CARD_ID / TEST_CLOSED_CARD_TITLE: a closed card, whose
//     modal must render no runtime control (the control is gated on
//     data.status !== 'closed').
// This spec does not start the server or seed any cards itself.

const { test, expect } = require('@playwright/test');

const RUNTIME_CARD_ID = process.env.TEST_RUNTIME_CARD_ID || '';
const RUNTIME_CARD_TITLE = process.env.TEST_RUNTIME_CARD_TITLE || '';
const CLOSED_CARD_ID = process.env.TEST_CLOSED_CARD_ID || '';
const CLOSED_CARD_TITLE = process.env.TEST_CLOSED_CARD_TITLE || '';
const CURRENT_AGENT = process.env.TEST_UI_CURRENT_AGENT || '';
const TARGET_AGENT = process.env.TEST_UI_TARGET_AGENT || '';

test.beforeAll(() => {
  for (const [k, v] of Object.entries({
    TEST_RUNTIME_CARD_ID: RUNTIME_CARD_ID,
    TEST_RUNTIME_CARD_TITLE: RUNTIME_CARD_TITLE,
    TEST_CLOSED_CARD_ID: CLOSED_CARD_ID,
    TEST_CLOSED_CARD_TITLE: CLOSED_CARD_TITLE,
    TEST_UI_CURRENT_AGENT: CURRENT_AGENT,
    TEST_UI_TARGET_AGENT: TARGET_AGENT,
  })) {
    if (!v) throw new Error(`${k} env var is not set`);
  }
});

// Open a card's modal from the dashboard by clicking its board entry; the
// desktop board renders kanban-card, the mobile board mobile-status-chip,
// both keyed on data-issue-id.
async function openCard(page, cardId) {
  await page.goto('/', { waitUntil: 'networkidle' });
  const card = page.locator(
    `[data-testid="kanban-card"][data-issue-id="${cardId}"], ` +
    `[data-testid="mobile-status-chip"][data-issue-id="${cardId}"]`
  );
  await card.click();
  await expect(page.getByTestId('issue-modal')).toBeVisible({ timeout: 15_000 });
}

test.describe('card modal runtime control', () => {
  test('desktop: control visible on an open card, dialog opens, save changes the runtime', async ({ page }) => {
    await openCard(page, RUNTIME_CARD_ID);
    const chip = page
      .locator(`[data-testid="kanban-card"][data-issue-id="${RUNTIME_CARD_ID}"]`)
      .getByTestId('override-chip');
    await expect(chip).toHaveText(`override:${CURRENT_AGENT}`);
    // Survives only while the page is not reloaded or navigated.
    await page.evaluate(() => { window.__noReload = true; });
    const modal = page.getByTestId('issue-modal');
    await expect(modal).not.toHaveAttribute('data-mobile', 'true');

    const btn = modal.getByTestId('issue-modal-runtime-btn');
    await expect(btn).toBeVisible();

    await btn.click();
    const dialog = page.getByTestId('runtime-modal');
    await expect(dialog).toBeVisible();
    await expect(dialog.getByTestId('runtime-modal-save-btn')).toBeVisible();

    // The pill preselects the card's current agent.
    const pill = dialog.locator('button', { hasText: CURRENT_AGENT }).first();
    await expect(pill).toBeVisible();

    // Pick another agent from the dropdown and save; a successful save
    // unmounts the dialog (the bash harness then checks bdd).
    await pill.click();
    const option = dialog.getByRole('button', { name: TARGET_AGENT, exact: true });
    await expect(option).toBeVisible();
    await option.click();
    await dialog.getByTestId('runtime-modal-save-btn').click();
    await expect(dialog).not.toBeVisible();

    // The open board must pick up the new tag from its own Status poll.
    await page.keyboard.press('Escape');
    await expect(modal).not.toBeAttached();
    await expect(chip).toHaveText(`override:${TARGET_AGENT}`, { timeout: 15_000 });
    await expect(chip).toBeVisible();
    expect(await page.evaluate(() => window.__noReload)).toBe(true);

    // And the tag persists when the board is read back after a reload.
    await page.reload({ waitUntil: 'networkidle' });
    await expect(chip).toHaveText(`override:${TARGET_AGENT}`, { timeout: 15_000 });
    await expect(chip).toBeVisible();
  });

  test('mobile: control visible on the mobile IssueModal call site', async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await openCard(page, RUNTIME_CARD_ID);
    const modal = page.getByTestId('issue-modal');
    await expect(modal).toHaveAttribute('data-mobile', 'true');
    await expect(modal.getByTestId('issue-modal-runtime-btn')).toBeVisible();
  });

  test('closed card: no runtime control', async ({ page }) => {
    await openCard(page, CLOSED_CARD_ID);
    const modal = page.getByTestId('issue-modal');
    await expect(modal.getByTestId('issue-modal-runtime-btn')).not.toBeAttached();
  });
});
