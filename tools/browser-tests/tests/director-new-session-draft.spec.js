const { test, expect } = require('@playwright/test');

const draftKey = 'orcha:director:draftPrompt';
const lines = Array.from({ length: 40 }, (_, index) => `Draft line ${index + 1}`);
const draft = lines.join('\n');
const composer = page => page.getByPlaceholder('what should the director work on?');

test.beforeEach(async ({ page }) => {
  const responses = {
    '/api/status': { issues: { ready: [], inProgress: [], inReview: [], done: [] } },
    '/api/usage': { claude: null, codex: null },
    '/api/agents': [],
    '/api/director/configs': [],
    '/api/director/sessions': { sessions: [] },
  };
  await page.route('**/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    return route.fulfill({ json: responses[path] ?? {} });
  });
});

async function expectRestoredDraft(textarea, value) {
  await expect(textarea).toHaveValue(value);
  const { scrollTop, scrollHeight, clientHeight } = await textarea.evaluate(el => ({
    scrollTop: el.scrollTop,
    scrollHeight: el.scrollHeight,
    clientHeight: el.clientHeight,
  }));
  expect(scrollHeight).toBeGreaterThan(clientHeight);
  expect(Math.abs(scrollHeight - clientHeight - scrollTop)).toBeLessThanOrEqual(2);
  await expect(textarea).not.toBeFocused();
  expect(await textarea.evaluate(el => [el.selectionStart, el.selectionEnd]))
    .toEqual([value.length, value.length]);
}

test('restores the draft at the end after sidebar navigation and reload', async ({ page }) => {
  await page.goto('/director/new');
  const textarea = composer(page);
  await textarea.fill(draft);

  await page.getByText('Status', { exact: true }).first().click();
  await expect(page).toHaveURL(/\/$/);
  await expect(textarea).toHaveCount(0);
  await page.getByText('New session').click();
  await expect(page).toHaveURL(/\/director\/new$/);
  await expectRestoredDraft(textarea, draft);

  await textarea.evaluate(el => { el.scrollTop = 0; });
  await page.reload();
  await expectRestoredDraft(textarea, draft);

  await textarea.focus();
  const middleLine = 20;
  const offset = lines.slice(0, middleLine).join('\n').length + 1;
  const middleScrollTop = await textarea.evaluate((el, { offset, middleLine }) => {
    el.setSelectionRange(offset, offset);
    const lineHeight = parseFloat(getComputedStyle(el).lineHeight);
    el.scrollTop = (middleLine - 2) * lineHeight;
    return el.scrollTop;
  }, { offset, middleLine });
  await page.keyboard.insertText('Edited ');
  await expect(textarea).toHaveValue(draft.slice(0, offset) + 'Edited ' + draft.slice(offset));
  expect(Math.abs(await textarea.evaluate(el => el.scrollTop) - middleScrollTop))
    .toBeLessThanOrEqual(2);
});

test('short and empty drafts fit at the top without taking focus', async ({ page }) => {
  await page.goto('/director/new');
  const textarea = composer(page);
  await expect(textarea).toHaveValue('');
  await expect(textarea).not.toBeFocused();
  await expect(textarea).toHaveJSProperty('scrollTop', 0);

  const shortDraft = 'A short draft';
  await page.evaluate(({ key, value }) => localStorage.setItem(key, value), {
    key: draftKey,
    value: shortDraft,
  });
  await page.reload();
  await expect(textarea).toHaveValue(shortDraft);
  await expect(textarea).not.toBeFocused();
  await expect(textarea).toHaveJSProperty('scrollTop', 0);
});
