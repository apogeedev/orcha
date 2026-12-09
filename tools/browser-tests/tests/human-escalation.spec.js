// Tests for the "needs human" pill and red tint on human-escalated cards
// (orcha-pibaxq).
// Prereq: an `orcha web` server is already running at ORCHA_WEB_URL (default http://127.0.0.1:8090).

const { test, expect } = require('@playwright/test');

const ESCALATED_ID = 'orcha-test-escalated';
const ESCALATED_TITLE = 'Escalated issue needing a human decision';
const ESCALATION_REASON = 'review round 6 exceeds the cap of 5; human decision needed';

const NORMAL_ID = 'orcha-test-normal';
const NORMAL_TITLE = 'Ordinary in-review issue';

async function mockApis(page) {
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      issues: {
        ready: [],
        inProgress: [],
        inReview: [
          { id: ESCALATED_ID, title: ESCALATED_TITLE, role: 'programmer', runtime: 'claude', round: 6, human: true },
          { id: NORMAL_ID, title: NORMAL_TITLE, role: 'programmer', runtime: 'claude', round: 2, human: false },
        ],
        done: [],
      },
      stats: { ready: 0, inFlight: 0, maxActive: 4, completed: 0 },
    }),
  }));
  await page.route('**/api/usage', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ claude: null, codex: null }),
  }));
  await page.route('**/api/agents', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify([]),
  }));
  await page.route('**/api/agents/search**', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ results: [] }),
  }));
  await page.route(`**/api/issue/${ESCALATED_ID}`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      id: ESCALATED_ID, title: ESCALATED_TITLE, owner: 'V', deps: [],
      role: 'programmer', runtime: 'claude',
      human: true, escalationReason: ESCALATION_REASON,
    }),
  }));
  await page.route(`**/api/issue/${NORMAL_ID}`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      id: NORMAL_ID, title: NORMAL_TITLE, owner: 'V', deps: [],
      role: 'programmer', runtime: 'claude',
    }),
  }));
}

test('escalated card shows needs-human pill and red tint; ordinary card does not', async ({ page }) => {
  await mockApis(page);
  await page.goto('/', { waitUntil: 'networkidle' });

  await expect(page.getByText(ESCALATED_TITLE)).toBeVisible();
  await expect(page.getByText(NORMAL_TITLE)).toBeVisible();

  const escalatedCard = page.locator(`[data-testid="kanban-card"][data-issue-id="${ESCALATED_ID}"]`);
  const normalCard = page.locator(`[data-testid="kanban-card"][data-issue-id="${NORMAL_ID}"]`);

  // Escalated card: pill visible, existing round pill still visible.
  await expect(escalatedCard.getByText('needs human')).toBeVisible();
  await expect(escalatedCard.getByText('round 6')).toBeVisible();
  await expect(normalCard.getByText('round 2')).toBeVisible();
  await expect(normalCard.getByText('needs human')).not.toBeAttached();

  await expect(escalatedCard).toHaveCSS('background-color', 'rgb(253, 184, 212)');
  await expect(normalCard).toHaveCSS('background-color', 'rgb(255, 255, 255)');
});

test('issue modal shows needs-human indicator and escalation reason for escalated card', async ({ page }) => {
  await mockApis(page);
  await page.goto('/', { waitUntil: 'networkidle' });

  await page.getByText(ESCALATED_TITLE).first().click();
  const modal = page.getByTestId('issue-modal');
  await expect(modal.getByText('needs human')).toBeVisible();
  await expect(modal.getByText('Escalation Reason')).toBeVisible();
  await expect(modal.getByText(ESCALATION_REASON)).toBeVisible();

  // The Fix call-to-action is a single body button above the reason block.
  const fixBtn = page.getByTestId('issue-modal-fix-btn');
  await expect(fixBtn).toHaveCount(1);
  await expect(fixBtn).toBeVisible();
  const fixBox = await fixBtn.boundingBox();
  const reasonBox = await modal.getByText('Escalation Reason').boundingBox();
  expect(fixBox.y).toBeLessThan(reasonBox.y);
});

test('issue modal shows no needs-human indicator or reason for ordinary card', async ({ page }) => {
  await mockApis(page);
  await page.goto('/', { waitUntil: 'networkidle' });

  await page.getByText(NORMAL_TITLE).first().click();
  const modal = page.getByTestId('issue-modal');
  await expect(modal).toBeVisible();
  await expect(modal.getByText('needs human')).not.toBeAttached();
  await expect(modal.getByText('Escalation Reason')).not.toBeAttached();
  await expect(page.getByTestId('issue-modal-fix-btn')).not.toBeAttached();
});
