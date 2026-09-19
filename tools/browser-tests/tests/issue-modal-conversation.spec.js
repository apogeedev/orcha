// Tests for IssueModal "conversation →" button (orcha-ulyhi).
// Prereq: an `orcha web` server is already running at ORCHA_WEB_URL (default http://127.0.0.1:8090).

const { test, expect } = require('@playwright/test');

const TEST_ISSUE_ID = 'orcha-test-conv';
const TEST_ISSUE_TITLE = 'Test issue for conversation modal';
const TEST_DEP_ID = 'orcha-test-dep';
const TEST_DEP_TITLE = 'Dependency issue for modal test';

async function mockBaseApis(page, { liveAgents = [], issueDeps = [] } = {}) {
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      issues: {
        ready: [],
        inProgress: [{ id: TEST_ISSUE_ID, title: TEST_ISSUE_TITLE, role: 'programmer', runtime: 'claude' }],
        inReview: [],
        done: [],
      },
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
    body: JSON.stringify(liveAgents),
  }));
  await page.route('**/api/agents/search**', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ results: [] }),
  }));
  await page.route(`**/api/issue/${TEST_ISSUE_ID}`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ id: TEST_ISSUE_ID, title: TEST_ISSUE_TITLE, owner: 'V', deps: issueDeps }),
  }));
  // Silence pane-output requests for live agent views
  await page.route('**/api/agent/**', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ lines: [], window: 'orcha:0' }),
  }));
}

// Scenario 1: non-live, non-closed issue WITH stored history → opens archived tab
// and the archived pane renders the mocked message content.
test('non-live non-closed issue with history opens archived tab and shows conversation', async ({ page }) => {
  await mockBaseApis(page);

  // Mock messages endpoint: total_count > 0 means history exists.
  // The same route handles both the goToConversation probe (limit=1)
  // and the InlineConversationViewer poll (limit=1000).
  await page.route(`**/api/conversation/${TEST_ISSUE_ID}/messages**`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, payload: null, rendered_text: 'hello from archived conv' }],
      total_count: 1,
      working: { active: false, elapsedSeconds: 0, label: '' },
    }),
  }));

  await page.goto('/', { waitUntil: 'networkidle' });

  // Open the modal by clicking the kanban card
  await page.getByText(TEST_ISSUE_TITLE).click();

  // Modal should be open (conversation button visible)
  const convBtn = page.getByTestId('issue-modal-conversation-btn');
  await expect(convBtn).toBeVisible();

  // Click "conversation →"
  await convBtn.click();

  // Modal closes and archived tab appears with the correct issue ID
  await expect(convBtn).not.toBeVisible();
  const archivedTab = page.getByTestId('archived-tab');
  await expect(archivedTab).toBeVisible();
  await expect(archivedTab).toHaveAttribute('data-archived-id', TEST_ISSUE_ID);

  // Archived pane renders the mocked message content
  await expect(page.getByTestId('agent-pane-output')).toContainText('hello from archived conv');
});

// Scenario 2: live issue → routes to live pane; modal closes, no archived tab,
// and the page navigates to the live agent (header shows live agent ID).
test('live issue routes to live agent pane without opening archived tab', async ({ page }) => {
  const liveAgent = {
    id: 'live-agent-001',
    card_id: TEST_ISSUE_ID,
    status: 'running',
    runtime: 'claude',
    window: 'orcha:0',
  };
  await mockBaseApis(page, { liveAgents: [liveAgent] });

  // InlineConversationViewer polls messages for the live agent's cardId.
  // Provide a non-zero total_count so the viewer does NOT fall back to the
  // legacy /api/conversation/{id} endpoint (which is not mocked here and
  // would produce an uncaught 404). The single message keeps messages and
  // total_count consistent.
  await page.route(`**/api/conversation/${TEST_ISSUE_ID}/messages**`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, payload: null, rendered_text: 'Working…' }],
      total_count: 1,
      working: { active: true, elapsedSeconds: 5, label: 'thinking' },
    }),
  }));

  await page.goto('/', { waitUntil: 'networkidle' });

  await page.getByText(TEST_ISSUE_TITLE).click();
  const convBtn = page.getByTestId('issue-modal-conversation-btn');
  await expect(convBtn).toBeVisible();

  await convBtn.click();

  // Modal closes (conversation button gone)
  await expect(convBtn).not.toBeVisible();
  // No archived tab appears — live routing, not archived
  await expect(page.getByTestId('archived-tab')).not.toBeAttached();
  // Page title header updates to the live agent ID (pageTitle = activeAgent.id).
  // data-testid="page-title" is on the header span in app.jsx.
  await expect(page.getByTestId('page-title')).toHaveText('live-agent-001');
});

// Scenario 3: missing history → visible feedback in modal, NOT a silent no-op
test('issue with no conversation history shows visible feedback in modal', async ({ page }) => {
  await mockBaseApis(page);

  // Mock messages endpoint returning total_count = 0 (no history)
  await page.route(`**/api/conversation/${TEST_ISSUE_ID}/messages**`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      messages: [],
      total_count: 0,
      working: { active: false, elapsedSeconds: 0, label: '' },
    }),
  }));

  await page.goto('/', { waitUntil: 'networkidle' });

  await page.getByText(TEST_ISSUE_TITLE).click();
  const convBtn = page.getByTestId('issue-modal-conversation-btn');
  await expect(convBtn).toBeVisible();

  await convBtn.click();

  // Modal stays open (button still visible)
  await expect(convBtn).toBeVisible();
  // Visible feedback appears
  const msg = page.getByTestId('conv-msg');
  await expect(msg).toBeVisible();
  await expect(msg).toContainText('No conversation history');
  // No archived tab
  await expect(page.getByTestId('archived-tab')).not.toBeAttached();
});

// Scenario 3b: 404 from messages endpoint → same visible feedback, not silent
test('request error from messages endpoint shows visible feedback', async ({ page }) => {
  await mockBaseApis(page);

  await page.route(`**/api/conversation/${TEST_ISSUE_ID}/messages**`, route => route.fulfill({
    status: 404,
    contentType: 'application/json',
    body: JSON.stringify({ error: 'not found' }),
  }));

  await page.goto('/', { waitUntil: 'networkidle' });

  await page.getByText(TEST_ISSUE_TITLE).click();
  const convBtn = page.getByTestId('issue-modal-conversation-btn');
  await expect(convBtn).toBeVisible();

  await convBtn.click();

  await expect(convBtn).toBeVisible();
  const msg3b = page.getByTestId('conv-msg');
  await expect(msg3b).toBeVisible();
  await expect(msg3b).toContainText('No conversation history');
  await expect(page.getByTestId('archived-tab')).not.toBeAttached();
});

// Scenario 4: stale convMsg is cleared when navigating to a dependency.
// After getting "No conversation history" for one issue, clicking a dep link
// must NOT show the stale message for the dep issue.
test('convMsg is cleared when navigating to a dependency issue', async ({ page }) => {
  // Set up main issue with one dependency
  await mockBaseApis(page, {
    issueDeps: [{ id: TEST_DEP_ID, title: TEST_DEP_TITLE, status: 'open' }],
  });

  // Main issue has no history
  await page.route(`**/api/conversation/${TEST_ISSUE_ID}/messages**`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ messages: [], total_count: 0, working: { active: false, elapsedSeconds: 0, label: '' } }),
  }));

  await page.route(`**/api/issue/${TEST_DEP_ID}`, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ id: TEST_DEP_ID, title: TEST_DEP_TITLE, owner: 'V', deps: [] }),
  }));

  await page.goto('/', { waitUntil: 'networkidle' });

  // Open modal for main issue
  await page.getByText(TEST_ISSUE_TITLE).click();
  const convBtn = page.getByTestId('issue-modal-conversation-btn');
  await expect(convBtn).toBeVisible();

  // Trigger "No conversation history" on the main issue
  await convBtn.click();
  await expect(page.getByTestId('conv-msg')).toBeVisible();
  await expect(page.getByTestId('conv-msg')).toContainText('No conversation history');

  // Click the dependency link to navigate within the modal (stack push, not close)
  await page.getByText(TEST_DEP_TITLE).click();

  // Modal stays open (stack navigation, not close) — conversation button still present
  await expect(convBtn).toBeVisible();
  // The stale convMsg must NOT appear for the dependency issue
  await expect(page.getByTestId('conv-msg')).not.toBeVisible();
});
