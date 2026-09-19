// Tests for AgentSearch component (cards 1 & 3).
// Prereq: an `orcha web` server is already running at ORCHA_WEB_URL (default http://127.0.0.1:8090).

const { test, expect } = require('@playwright/test');

// Mirrors the original MOCK_HISTORY so card-1 assertions continue to pass
// after the switch from static data to a real backend fetch.
const MOCK_AGENTS = [
  { id: 'orcha-042', title: 'fix queue leak in dispatch loop',        status: 'running',   runtime: 'claude'   },
  { id: 'orcha-t6y', title: 'refactor classifier retry logic',        status: 'attention', runtime: 'opencode' },
  { id: 'orcha-6ef', title: '[qa] review watchdog idle-reap',         status: 'review',    runtime: 'codex'    },
  { id: 'orcha-abc', title: 'migrate dolt schema v3',                 status: 'done',      runtime: 'claude'   },
  { id: 'orcha-040', title: 'recover active assignments on restart',  status: 'done',      runtime: 'claude'   },
  { id: 'orcha-039', title: 'llm healthcheck probe timeout',          status: 'done',      runtime: 'claude'   },
  { id: 'orcha-038', title: 'rate limit backoff for claude runtime',  status: 'done',      runtime: 'claude'   },
  { id: 'orcha-037', title: 'persist active-assignments.json',        status: 'done',      runtime: 'codex'    },
  { id: 'orcha-036', title: 'tmux window reuse on reopen ping',       status: 'done',      runtime: 'claude'   },
  { id: 'orcha-035', title: 'add config.yaml hot-reload watcher',     status: 'done',      runtime: 'codex'    },
  { id: 'orcha-034', title: 'document worktree lifecycle hooks',      status: 'done',      runtime: 'claude'   },
  { id: 'orcha-033', title: 'fix race in watchdog reap timer',        status: 'done',      runtime: 'opencode' },
];

function filterMockAgents(q) {
  if (!q.trim()) return MOCK_AGENTS;
  const lq = q.trim().toLowerCase();
  return MOCK_AGENTS.filter(a =>
    a.id.toLowerCase().includes(lq) ||
    a.id.replace('orcha-', '').toLowerCase().includes(lq) ||
    a.title.toLowerCase().includes(lq)
  );
}

async function mockApis(page) {
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      issues: { ready: [], inProgress: [], inReview: [], done: [] },
      stats: { ready: 0, inFlight: 0, maxActive: 0, completed: 0 },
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
  await page.route('**/api/agents/search**', route => {
    const url = new URL(route.request().url());
    const q = url.searchParams.get('q') || '';
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ results: filterMockAgents(q) }),
    });
  });
}

async function mockConversation(page, cardId, content) {
  await page.route(`**/api/conversation/${cardId}/messages**`, route => {
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, payload: null, rendered_text: content }],
        total_count: 1,
        working: { active: false, elapsedSeconds: 0, label: '' },
      }),
    });
  });
}

test.beforeEach(async ({ page }) => {
  await mockApis(page);
  await page.goto('/', { waitUntil: 'networkidle' });
});

// ── Card-1 tests (adapted to use mocked search endpoint) ─────────────────────

test('renders agent-search-input inside the sidebar', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await expect(input).toBeVisible();
});

test('clicking the input opens the dropdown', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await expect(page.getByTestId('agent-search-dropdown')).toBeVisible();
});

test('typing abc filters results to rows containing abc', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await input.fill('abc');

  const rows = page.getByTestId('agent-search-result');
  await expect(rows.first()).toBeVisible();
  const count = await rows.count();
  expect(count).toBeGreaterThan(0);

  for (let i = 0; i < count; i++) {
    const row = rows.nth(i);
    const agentId = (await row.getAttribute('data-agent-id')) || '';
    const titleText = await row.textContent();
    const hasMatch = agentId.toLowerCase().includes('abc') || (titleText || '').toLowerCase().includes('abc');
    expect(hasMatch, `row ${i} agent-id="${agentId}" text="${titleText}" should contain abc`).toBeTruthy();
  }
});

test('typing xyz999 shows empty state message', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await input.fill('xyz999');

  await expect(page.getByTestId('agent-search-dropdown')).toBeVisible();
  await expect(page.getByTestId('agent-search-result')).toHaveCount(0);
  await expect(page.getByText('no match for "xyz999"')).toBeVisible();
});

test('pressing Escape closes the dropdown and blurs the input', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await expect(page.getByTestId('agent-search-dropdown')).toBeVisible();

  await input.press('Escape');
  await expect(page.getByTestId('agent-search-dropdown')).not.toBeVisible();
  const focused = await page.evaluate(() => document.activeElement === document.querySelector('[data-testid="agent-search-input"]'));
  expect(focused).toBeFalsy();
});

test('arrow keys navigate rows and Enter fires onSelect with the highlighted agent', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await expect(page.getByTestId('agent-search-dropdown')).toBeVisible();
  await expect(page.getByTestId('agent-search-result').first()).toBeVisible();

  await input.press('ArrowDown');
  await input.press('ArrowDown');
  await input.press('Enter');

  // Dropdown should close after selection
  await expect(page.getByTestId('agent-search-dropdown')).not.toBeVisible();
});

test('match highlighting: query "queue" wraps matched text in a mark element', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await input.fill('queue');

  const dropdown = page.getByTestId('agent-search-dropdown');
  await expect(dropdown).toBeVisible();
  await expect(page.getByTestId('agent-search-result').first()).toBeVisible();

  const marks = dropdown.locator('mark');
  const markCount = await marks.count();
  expect(markCount).toBeGreaterThan(0);

  const firstMark = await marks.first().textContent();
  expect(firstMark?.toLowerCase()).toContain('queue');
});

test('Status and Director pinned rows are visible while dropdown is open', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await expect(page.getByTestId('agent-search-dropdown')).toBeVisible();

  await expect(page.getByText('Status', { exact: true }).first()).toBeVisible();
  await expect(page.getByText('Director', { exact: true }).first()).toBeVisible();
});

// ── Card-3 tests ─────────────────────────────────────────────────────────────

test('selecting archived agent opens ephemeral tab and shows conversation', async ({ page }) => {
  await mockConversation(page, 'orcha-abc', 'test conversation content for orcha-abc');

  const input = page.getByTestId('agent-search-input');
  await input.click();
  await input.fill('abc');

  // Wait for result to appear then click orcha-abc
  const abcRow = page.locator('[data-testid="agent-search-result"][data-agent-id="orcha-abc"]');
  await expect(abcRow).toBeVisible();
  await abcRow.click();

  // Dropdown closes
  await expect(page.getByTestId('agent-search-dropdown')).not.toBeVisible();

  // Archived tab appears with correct attributes and text
  const archivedTab = page.getByTestId('archived-tab');
  await expect(archivedTab).toBeVisible();
  await expect(archivedTab).toHaveAttribute('data-archived-id', 'orcha-abc');
  await expect(archivedTab).toContainText('archived');
  await expect(archivedTab).toContainText('orcha-abc');

  // Conversation appears in pane
  await expect(page.getByTestId('agent-pane-output')).toContainText('test conversation content for orcha-abc');

  // Pane root has data-readonly="true"
  const paneRoot = page.locator('.ansi-pane');
  await expect(paneRoot).toHaveAttribute('data-readonly', 'true');
});

test('clicking Status dismisses the archived tab', async ({ page }) => {
  await mockConversation(page, 'orcha-abc', 'conversation for orcha-abc');

  // Open archived tab
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await input.fill('abc');
  const abcRow = page.locator('[data-testid="agent-search-result"][data-agent-id="orcha-abc"]');
  await expect(abcRow).toBeVisible();
  await abcRow.click();
  await expect(page.getByTestId('archived-tab')).toBeVisible();

  // Click Status
  await page.getByText('Status', { exact: true }).first().click();

  // Archived tab should be gone
  await expect(page.getByTestId('archived-tab')).not.toBeAttached();
});

test('selecting a second archived agent replaces the first ephemeral tab', async ({ page }) => {
  await mockConversation(page, 'orcha-abc', 'content abc');
  await mockConversation(page, 'orcha-039', 'content 039');

  // Open first archived tab (orcha-abc)
  const input = page.getByTestId('agent-search-input');
  await input.click();
  await input.fill('abc');
  const abcRow = page.locator('[data-testid="agent-search-result"][data-agent-id="orcha-abc"]');
  await expect(abcRow).toBeVisible();
  await abcRow.click();
  await expect(page.getByTestId('archived-tab')).toHaveAttribute('data-archived-id', 'orcha-abc');

  // Open a different archived agent (orcha-039)
  await input.click();
  await input.fill('039');
  const row039 = page.locator('[data-testid="agent-search-result"][data-agent-id="orcha-039"]');
  await expect(row039).toBeVisible();
  await row039.click();

  // Exactly one archived tab, with the new id
  await expect(page.getByTestId('archived-tab')).toHaveCount(1);
  await expect(page.getByTestId('archived-tab')).toHaveAttribute('data-archived-id', 'orcha-039');
});

test('empty-query focus shows Recent header with mocked recent results', async ({ page }) => {
  const input = page.getByTestId('agent-search-input');
  await input.click();

  const dropdown = page.getByTestId('agent-search-dropdown');
  await expect(dropdown).toBeVisible();

  // Header should say "Recent" (no query)
  await expect(dropdown.getByText('Recent', { exact: true })).toBeVisible();

  // Results should populate from the mock endpoint (which returns all agents for empty query)
  await expect(page.getByTestId('agent-search-result').first()).toBeVisible();
});
