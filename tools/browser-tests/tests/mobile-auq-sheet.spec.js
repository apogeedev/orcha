// Mobile AskUserQuestion sheet regression coverage. The API is fully mocked
// so the assertions exercise the browser interaction without a live daemon.
const { test, expect } = require('@playwright/test');

const SESSION_ID = 'mobile-auq';
const REQUEST_ID = 'toolu-mobile-auq';
const QUESTIONS = [
  { header: 'Choice', question: 'Choose one', options: [{ label: 'Alpha' }, { label: 'Beta' }] },
  { header: 'Extras', question: 'Choose any', multiSelect: true, options: [{ label: 'Red' }, { label: 'Blue' }] },
];

async function setup(page, { failSubmission = false } = {}) {
  const state = { posted: [], rewrite: false, messageCalls: 0 };
  await page.route('**/api/**', async route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    if (path === `/api/director/sessions/${SESSION_ID}/answer-question`) {
      state.posted.push({ method: request.method(), body: request.postDataJSON() });
      return route.fulfill({ status: failSubmission ? 500 : 204, contentType: 'application/json', body: failSubmission ? 'submission failed' : '' });
    }
    if (path === `/api/director/sessions/${SESSION_ID}/messages`) {
      state.messageCalls++;
      const messages = [
        { seq: 1, rowId: 'user-1', type: 'user', createdAt: '2026-01-01T00:00:00Z', payload: 'help me choose' },
        // The backend may replace a synthesized tool id and sequence during a
        // poll while retaining the rowId. The sheet must retain its state.
        { seq: state.rewrite ? 22 : 2, rowId: 'ask-row', type: 'tool', createdAt: '2026-01-01T00:00:01Z', payload: { type: 'tool_use', id: state.rewrite ? 'toolu-rewritten-mobile-auq' : REQUEST_ID, name: 'AskUserQuestion', input: { questions: QUESTIONS } } },
      ];
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ messages, total_count: messages.length, next_since: messages.length }) });
    }
    const bodies = {
      '/api/status': { stats: { ready: 0, inFlight: 0, maxActive: 1, completed: 0 }, issues: { ready: [], inProgress: [], inReview: [], done: [] } },
      '/api/agents': [], '/api/usage': { claude: null, codex: null }, '/api/version': { version: 'test', commit: 'test' },
      '/api/config': {}, '/api/director/configs': { configs: [] },
      '/api/director/sessions': { sessions: [{ id: SESSION_ID, label: 'Question session', status: 'attention', windowStatus: 'attention' }] },
      [`/api/director/sessions/${SESSION_ID}`]: { id: SESSION_ID, label: 'Question session', status: 'attention', windowStatus: 'attention', planMode: false, agentName: '' },
    };
    return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(bodies[path] || {}) });
  });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await page.getByTestId('mobile-nav-toggle').click();
  await page.getByTestId(`mobile-director-session-${SESSION_ID}`).click();
  const sheet = page.getByTestId('director-mobile-ask-question-sheet');
  await expect(sheet).toBeVisible();
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'open');
  return { state, sheet };
}

test('mobile AUQ uses snap states, re-peeks after 30 seconds, and keeps body gestures out of the handle', async ({ page }) => {
  await page.clock.install({ time: new Date('2026-01-01T00:00:00Z') });
  const { sheet } = await setup(page);
  const body = page.getByTestId('director-mobile-ask-question-body');

  // A real pointer gesture in the nested form must scroll its body and must
  // never reach the drag handle's snap logic.
  await body.evaluate(el => {
    // The compact fixture normally fits at this viewport; add scrollable form
    // space so the browser's touch scroll path, not a direct scrollTop write,
    // is what moves the nested scroller.
    const spacer = document.createElement('div');
    spacer.style.height = '600px';
    spacer.setAttribute('aria-hidden', 'true');
    el.append(spacer);
  });
  const bodyBox = await body.boundingBox();
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: true, maxTouchPoints: 1 });
  const x = Math.round(bodyBox.x + 40);
  const startY = Math.round(bodyBox.y + bodyBox.height - 30);
  await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x, y: startY, id: 1 }] });
  await cdp.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [{ x, y: startY - 140, id: 1 }] });
  await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
  expect(await body.evaluate(el => el.scrollTop)).toBeGreaterThan(0);
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'open');

  await page.getByLabel('Collapse question sheet').click();
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'peek');
  await page.getByTestId('director-mobile-ask-question-drag-handle').dispatchEvent('pointerdown', { pointerId: 7, button: 0, clientY: 760 });
  await page.getByTestId('director-mobile-ask-question-drag-handle').dispatchEvent('pointermove', { pointerId: 7, button: 0, clientY: 100 });
  await page.getByTestId('director-mobile-ask-question-drag-handle').dispatchEvent('pointerup', { pointerId: 7, button: 0, clientY: 100 });
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'full');

  await page.clock.fastForward(30_000);
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'peek');
});

test('mobile AUQ validates, submits the exact multi-question payload, and retains answers on failure', async ({ page }) => {
  const { state, sheet } = await setup(page, { failSubmission: true });
  const submit = sheet.getByRole('button', { name: 'Submit' });
  await expect(submit).toBeDisabled();

  const labels = sheet.locator('label');
  await labels.filter({ hasText: /^Alpha$/ }).locator('input').check();
  await labels.filter({ hasText: /^Red$/ }).locator('input').check();
  const other = labels.filter({ hasText: /Other/ }).nth(1);
  await other.locator('input[type="text"]').fill('Purple');
  await expect(other.locator('input[type="checkbox"]')).toBeChecked();
  await expect(submit).toBeEnabled();
  await submit.click();

  await expect.poll(() => state.posted.length).toBe(1);
  expect(state.posted[0]).toEqual({
    method: 'POST',
    body: {
      request_id: REQUEST_ID,
      questions: [
        { multiSelect: false, options: ['Alpha', 'Beta'], header: 'Choice', question: 'Choose one' },
        { multiSelect: true, options: ['Red', 'Blue'], header: 'Extras', question: 'Choose any' },
      ],
      answers: [
        { selectedOptions: ['Alpha'], customText: '' },
        { selectedOptions: ['Red'], customText: 'Purple' },
      ],
    },
  });
  await expect(sheet.getByRole('alert')).toContainText('HTTP 500');
  await expect(labels.filter({ hasText: /^Alpha$/ }).locator('input')).toBeChecked();
  await expect(other.locator('input[type="text"]')).toHaveValue('Purple');
});

test('mobile AUQ dismisses after success and preserves the pending form across a stable-row poll rewrite', async ({ page }) => {
  const { state, sheet } = await setup(page);
  const labels = sheet.locator('label');
  await labels.filter({ hasText: /^Beta$/ }).locator('input').check();
  await labels.filter({ hasText: /^Blue$/ }).locator('input').check();
  const other = labels.filter({ hasText: /Other/ }).nth(1);
  await other.locator('input[type="text"]').fill('Violet');
  await page.getByLabel('Collapse question sheet').click();
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'peek');

  // Let the next polling response rewrite only the unstable tool-use id and
  // sequence. rowId remains ask-row, so there must still be exactly one sheet
  // with its answers and peek state intact.
  const callsBeforeRewrite = state.messageCalls;
  state.rewrite = true;
  await expect.poll(() => state.messageCalls, { timeout: 8_000 }).toBeGreaterThan(callsBeforeRewrite);
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'peek');
  const handle = sheet.getByTestId('director-mobile-ask-question-drag-handle');
  await handle.dispatchEvent('pointerdown', { pointerId: 9, button: 0, clientY: 760 });
  await handle.dispatchEvent('pointermove', { pointerId: 9, button: 0, clientY: 600 });
  await handle.dispatchEvent('pointerup', { pointerId: 9, button: 0, clientY: 600 });
  await expect(sheet).toHaveAttribute('data-sheet-snap', 'full');
  await expect(labels.filter({ hasText: /^Beta$/ }).locator('input')).toBeChecked();
  await expect(labels.filter({ hasText: /^Blue$/ }).locator('input')).toBeChecked();
  await expect(other.locator('input[type="text"]')).toHaveValue('Violet');

  await sheet.getByRole('button', { name: 'Submit' }).click();
  await expect.poll(() => state.posted.length).toBe(1);
  expect(state.posted[0].method).toBe('POST');
  expect(state.posted[0].body.request_id).toBe('toolu-rewritten-mobile-auq');
  await expect(sheet).toHaveCount(0);
});
