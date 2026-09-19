// Tests for the live agent -> archived transition when a selected agent's
// tmux window disappears from /api/agents (card orcha-wk5hmx).
// Prereq: an `orcha web` server is already running at ORCHA_WEB_URL (default http://127.0.0.1:8090).

const { test, expect } = require('@playwright/test');

const TEST_CARD_ID = 'orcha-test-live';
const LIVE_AGENT = {
  id: TEST_CARD_ID,
  card_id: TEST_CARD_ID,
  status: 'running',
  runtime: 'claude',
  window: 'orcha:1',
};

async function mockBaseApis(page, { agents } = {}) {
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      issues: { ready: [], inProgress: [], inReview: [], done: [] },
      stats: { ready: 0, inFlight: 1, maxActive: 4, completed: 0 },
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
    body: JSON.stringify(agents.current),
  }));
  await page.route('**/api/agents/search**', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ results: [] }),
  }));
  // Live pane output (raw tmux capture) for AgentView.
  await page.route('**/api/agent/**', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ lines: [], window: LIVE_AGENT.window }),
  }));
}

test('selected live agent transitions to archived view when it disappears from /api/agents', async ({ page }) => {
  const agents = { current: [LIVE_AGENT] };
  await mockBaseApis(page, { agents });

  // total_count stays nonzero throughout, including after the live agent
  // disappears, so the persisted conversation remains visible.
  await page.route(`**/api/conversation/${TEST_CARD_ID}/messages**`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, payload: null, rendered_text: 'persisted conversation content' }],
      total_count: 1,
      working: { active: false, elapsedSeconds: 0, label: '' },
    }),
  }));

  await page.goto('/', { waitUntil: 'networkidle' });

  // Select the live agent from the sidebar.
  await page.getByText(TEST_CARD_ID, { exact: true }).first().click();

  // Live view renders with the persisted conversation content and the card ID as title.
  await expect(page.getByTestId('page-title')).toHaveText(TEST_CARD_ID);
  await expect(page.getByTestId('agent-pane-output')).toContainText('persisted conversation content');
  await expect(page.getByTestId('archived-tab')).not.toBeAttached();

  // The tmux window is removed: /api/agents now returns an empty array.
  agents.current = [];

  // Wait past the 5s poll interval for the next /api/agents fetch to land.
  await page.waitForTimeout(6000);

  // The dashboard transitions to the archived view instead of going blank.
  const archivedTab = page.getByTestId('archived-tab');
  await expect(archivedTab).toBeVisible();
  await expect(archivedTab).toHaveAttribute('data-archived-id', TEST_CARD_ID);

  await expect(page.getByTestId('page-title')).toHaveText(TEST_CARD_ID);
  await expect(page.getByTestId('page-title')).not.toHaveText(`agent:${TEST_CARD_ID}`);

  await expect(page.getByTestId('agent-pane-output')).toContainText('persisted conversation content');
  await expect(page.getByTestId('agent-pane-output')).toBeVisible();
});
