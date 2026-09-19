const { test, expect } = require('@playwright/test');

const USER_MSG = { seq: 1, ts: '2024-01-01T00:00:00Z', role: 'user', tool_name: null, rendered_text: 'USER: hello from test', payload: { type: 'user', message: { role: 'user', content: 'hello from test' } } }
const ASSISTANT_MSG = { seq: 2, ts: '2024-01-01T00:00:01Z', role: 'assistant', tool_name: null, rendered_text: 'ASSISTANT: hello back', payload: { type: 'assistant', message: { role: 'assistant', content: 'hello back' } } }
const TOOL_CALL_MSG = { seq: 3, ts: '2024-01-01T00:00:02Z', role: 'tool_call', tool_name: 'Bash', rendered_text: '', payload: { type: 'assistant', message: { role: 'assistant', content: [{ type: 'tool_use', id: 'tu1', name: 'Bash', input: { command: 'echo hi' } }] } } }
const TOOL_RESULT_MSG = { seq: 4, ts: '2024-01-01T00:00:03Z', role: 'tool_result', tool_name: null, rendered_text: '', payload: { type: 'user', message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'tu1', content: 'hi\n', is_error: false }] } } }
const REASONING_MSG = { seq: 5, ts: '2024-01-01T00:00:04Z', role: 'assistant', tool_name: null, rendered_text: '', payload: { type: 'assistant', message: { role: 'assistant', content: [{ type: 'thinking', thinking: 'secret thoughts' }] } } }

async function mockDashboard(page) {
  let messagesCallCount = 0

  await page.route('**/api/status', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        issues: { ready: [], inProgress: [], inReview: [], done: [] },
        stats: { ready: 0, inFlight: 0, maxActive: 0, completed: 0 },
      }),
    });
  });

  await page.route('**/api/usage', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ claude: null, codex: null }),
    });
  });

  await page.route('**/api/agents', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          id: 'orcha-test',
          card_id: 'orcha-test',
          window: 'orcha:1',
          status: 'running',
          role: 'programmer',
          runtime: 'claude',
        },
      ]),
    });
  });

  await page.route('**/api/agent/**/output*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ window: 'orcha:1', lines: [], capturedAt: new Date().toISOString() }),
    });
  });

  // Messages endpoint: first call returns all messages, subsequent calls return empty.
  await page.route('**/api/conversation/orcha-test/messages*', async (route) => {
    messagesCallCount++
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    const messages = since === 0
      ? [USER_MSG, ASSISTANT_MSG, TOOL_CALL_MSG, TOOL_RESULT_MSG, REASONING_MSG]
      : []
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ messages, total_count: 5 }),
    });
  });
}

test('inline viewer renders message content (text + tool call) inside agent pane', async ({ page }) => {
  await mockDashboard(page);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await page.getByText('orcha-test', { exact: true }).click();

  const pane = page.getByTestId('agent-pane-output');

  // User message text should appear
  await expect(pane).toContainText('hello from test', { timeout: 5000 });

  // Assistant message
  await expect(pane).toContainText('hello back');

  // Tool call: Bash + echo hi
  await expect(pane).toContainText('Bash');
  await expect(pane).toContainText('echo hi');
});

test('show-reasoning checkbox toggles reasoning visibility', async ({ page }) => {
  await mockDashboard(page);

  // Clear stored reasoning preference so we start with the default (OFF)
  await page.addInitScript(() => localStorage.removeItem('orcha:viewer:showReasoning'));

  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await page.getByText('orcha-test', { exact: true }).click();

  const pane = page.getByTestId('agent-pane-output');
  await expect(pane).toContainText('hello from test', { timeout: 5000 });

  // Reasoning should be hidden by default
  await expect(pane).not.toContainText('secret thoughts');

  // Toggle reasoning ON
  const checkbox = page.getByTestId('show-reasoning-checkbox');
  await checkbox.check();
  await expect(pane).toContainText('secret thoughts', { timeout: 3000 });

  // Toggle reasoning OFF
  await checkbox.uncheck();
  await expect(pane).not.toContainText('secret thoughts');
});

test('default show-reasoning is OFF when localStorage key is absent', async ({ page }) => {
  await page.addInitScript(() => localStorage.removeItem('orcha:viewer:showReasoning'));
  await mockDashboard(page);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await page.getByText('orcha-test', { exact: true }).click();

  const checkbox = page.getByTestId('show-reasoning-checkbox');
  await expect(checkbox).not.toBeChecked({ timeout: 5000 });
});
