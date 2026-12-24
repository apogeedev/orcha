const { test, expect } = require('@playwright/test');

const sessionA = { id: 'draft-a', label: 'Draft session A', status: 'active', planMode: false };
const sessionB = { id: 'draft-b', label: 'Draft session B', status: 'active', planMode: false };
const draftKey = 'orcha:director:draftPrompt';
const failure = 'Director could not receive the message';
const composer = page => page.getByPlaceholder('Message director…');
const newComposer = page => page.getByPlaceholder('what should the director work on?');
const savedDraft = (page, session) => page.evaluate(key => localStorage.getItem(key),
  session ? `${draftKey}:${session.id}` : draftKey);

async function mockDirector(page) {
  const sessions = [structuredClone(sessionA), structuredClone(sessionB)];
  const state = {
    sessions,
    posts: [],
    respondToPost: async () => ({ json: { ok: true } }),
  };
  const responses = {
    '/api/status': { issues: { ready: [], inProgress: [], inReview: [], done: [] } },
    '/api/usage': { claude: null, codex: null },
    '/api/agents': [],
    '/api/director/configs': [],
    '/api/director/sessions': { sessions },
  };
  await page.route('**/api/**', async route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    for (const session of sessions) {
      const base = `/api/director/sessions/${session.id}`;
      if (path === base) return route.fulfill({ json: session });
      if (path === `${base}/end` && request.method() === 'POST') {
        session.status = 'closed';
        return route.fulfill({ json: { ok: true } });
      }
      if (path === `${base}/messages`) {
        if (request.method() === 'POST') {
          state.posts.push({ sessionId: session.id, ...request.postDataJSON() });
          return route.fulfill(await state.respondToPost());
        }
        return route.fulfill({ json: { messages: [], total_count: 0, next_since: 0 } });
      }
    }
    return route.fulfill({ json: responses[path] ?? {} });
  });
  return state;
}

async function openSession(page, session) {
  await page.getByText(session.label, { exact: true }).first().click();
  await expect(page).toHaveURL(new RegExp(`/director/${session.id}$`));
  await expect(composer(page)).toBeVisible();
}

async function openStatus(page) {
  await page.getByText('Status', { exact: true }).first().click();
  await expect(page).toHaveURL(/\/$/);
  await expect(composer(page)).toHaveCount(0);
}

async function openNewSession(page) {
  await page.getByText('New session').click();
  await expect(page).toHaveURL(/\/director\/new$/);
}

const failedPost = { status: 500, json: { error: failure } };

test('restores an existing session draft after Status navigation and reload', async ({ page }) => {
  await mockDirector(page);
  await page.goto(`/director/${sessionA.id}`);
  await composer(page).fill('Remember this draft');

  await openStatus(page);
  await openSession(page, sessionA);
  await expect(composer(page)).toHaveValue('Remember this draft');

  await page.reload();
  await expect(composer(page)).toHaveValue('Remember this draft');
});

test('keeps drafts separate across direct switches and the New session page', async ({ page }) => {
  await mockDirector(page);
  await page.goto(`/director/${sessionA.id}`);
  await composer(page).fill('Draft A');
  await openSession(page, sessionB);
  await expect(composer(page)).toHaveValue('');
  await composer(page).fill('Draft B');

  await openSession(page, sessionA);
  await expect(composer(page)).toHaveValue('Draft A');
  await openSession(page, sessionB);
  await expect(composer(page)).toHaveValue('Draft B');

  await openNewSession(page);
  await expect(newComposer(page)).toHaveValue('');
  await newComposer(page).fill('New session draft');
  await openSession(page, sessionA);
  await expect(composer(page)).toHaveValue('Draft A');
  await openSession(page, sessionB);
  await expect(composer(page)).toHaveValue('Draft B');
  await openNewSession(page);
  await expect(newComposer(page)).toHaveValue('New session draft');
});

for (const action of ['sending', 'deleting']) {
  test(`removes the stored draft after ${action}`, async ({ page }) => {
    const state = await mockDirector(page);
    await page.goto(`/director/${sessionA.id}`);
    const textarea = composer(page);
    await textarea.fill('Text to clear');
    expect(await savedDraft(page, sessionA)).toBe('Text to clear');

    if (action === 'sending') {
      await expect(page.getByTestId('director-plan-mode-switch')).toHaveAttribute('aria-pressed', 'false');
      await page.getByTestId('director-send').click();
      await expect.poll(() => state.posts).toEqual([
        { sessionId: sessionA.id, text: 'Text to clear', plan_mode: false },
      ]);
      await expect(textarea).toBeEnabled();
    } else {
      await textarea.clear();
    }
    await expect(textarea).toHaveValue('');
    expect(await savedDraft(page, sessionA)).toBeNull();
    await openStatus(page);
    await openSession(page, sessionA);
    await expect(textarea).toHaveValue('');
  });
}

test('restores a failed send in the composer and after navigation', async ({ page }) => {
  const state = await mockDirector(page);
  state.respondToPost = async () => failedPost;
  await page.goto(`/director/${sessionA.id}`);
  await composer(page).fill('Retry this message');
  await page.getByTestId('director-send').click();

  await expect(page.getByText(failure, { exact: true })).toBeVisible();
  await expect(composer(page)).toHaveValue('Retry this message');
  await openStatus(page);
  await openSession(page, sessionA);
  await expect(composer(page)).toHaveValue('Retry this message');
});

test('a failed send preserves a newer draft already in storage', async ({ page }) => {
  const state = await mockDirector(page);
  state.respondToPost = async () => {
    await page.evaluate(key => localStorage.setItem(key, 'Newer draft'), `${draftKey}:${sessionA.id}`);
    return failedPost;
  };
  await page.goto(`/director/${sessionA.id}`);
  await composer(page).fill('Earlier message');
  await page.getByTestId('director-send').click();

  await expect(page.getByText(failure, { exact: true })).toBeVisible();
  await expect(composer(page)).toHaveValue('Newer draft');
  expect(await savedDraft(page, sessionA)).toBe('Newer draft');
});

for (const destination of ['another session', 'Status']) {
  test(`a send that fails on ${destination} restores only the originating draft`, async ({ page }) => {
    const state = await mockDirector(page);
    await page.goto(`/director/${sessionB.id}`);
    await composer(page).fill('Draft B');
    await openSession(page, sessionA);

    let releasePost;
    const heldPost = new Promise(resolve => { releasePost = resolve; });
    state.respondToPost = () => heldPost;
    await composer(page).fill('Draft A to retry');
    await page.getByTestId('director-send').click();
    try {
      await expect.poll(() => state.posts.length).toBe(1);
      expect(await savedDraft(page, sessionA)).toBeNull();
      if (destination === 'Status') await openStatus(page);
      else {
        await openSession(page, sessionB);
        await expect(composer(page)).toBeDisabled();
      }
    } finally {
      releasePost(failedPost);
    }

    await expect.poll(() => savedDraft(page, sessionA)).toBe('Draft A to retry');
    if (destination === 'another session') {
      await expect(composer(page)).toBeEnabled();
      await expect(composer(page)).toHaveValue('Draft B');
      await expect(page.getByText(failure, { exact: true })).toHaveCount(0);
    }
    await openSession(page, sessionA);
    await expect(composer(page)).toHaveValue('Draft A to retry');
  });
}

test('sizes restored drafts, opens long drafts at the end, and preserves middle edits', async ({ page }) => {
  await mockDirector(page);
  await page.goto(`/director/${sessionA.id}`);
  const textarea = composer(page);
  const shortDraft = 'First line\nSecond line\nThird line';
  await textarea.fill(shortDraft);
  await openStatus(page);
  await openSession(page, sessionA);
  await expect(textarea).toHaveValue(shortDraft);
  const shortSize = await textarea.evaluate(el => ({
    height: el.clientHeight,
    scrollHeight: el.scrollHeight,
    lineHeight: parseFloat(getComputedStyle(el).lineHeight),
  }));
  expect(shortSize.height).toBeGreaterThanOrEqual(Math.floor(3 * shortSize.lineHeight));
  expect(shortSize.scrollHeight).toBe(shortSize.height);

  const lines = Array.from({ length: 40 }, (_, index) => `Draft line ${index + 1}`);
  const draft = lines.join('\n');
  await textarea.fill(draft);
  await page.reload();
  await expect(textarea).toHaveValue(draft);
  const size = await textarea.evaluate(el => ({
    height: el.clientHeight, scrollHeight: el.scrollHeight, scrollTop: el.scrollTop,
  }));
  expect(size.height).toBeGreaterThan(shortSize.height);
  expect(Math.abs(size.height - 5 * shortSize.lineHeight)).toBeLessThanOrEqual(2);
  expect(size.scrollHeight).toBeGreaterThan(size.height);
  expect(Math.abs(size.scrollHeight - size.height - size.scrollTop)).toBeLessThanOrEqual(2);
  await expect(textarea).not.toBeFocused();
  expect(await textarea.evaluate(el => [el.selectionStart, el.selectionEnd])).toEqual([draft.length, draft.length]);

  const offset = lines.slice(0, 20).join('\n').length + 1;
  await textarea.focus();
  const scrollTop = await textarea.evaluate((el, { offset, lineHeight }) => {
    el.setSelectionRange(offset, offset);
    el.scrollTop = 18 * lineHeight;
    return el.scrollTop;
  }, { offset, lineHeight: shortSize.lineHeight });
  await page.keyboard.insertText('Edited ');
  await expect(textarea).toHaveValue(draft.slice(0, offset) + 'Edited ' + draft.slice(offset));
  await expect(textarea).toHaveJSProperty('selectionStart', offset + 'Edited '.length);
  expect(Math.abs(await textarea.evaluate(el => el.scrollTop) - scrollTop)).toBeLessThanOrEqual(2);
});

test('Continue keeps the draft in the composer and storage', async ({ page }) => {
  const state = await mockDirector(page);
  Object.assign(state.sessions[0], {
    agentName: 'codex-director',
    usageLimit: { id: 'limit-1', provider: 'codex', message: 'Usage limit reached' },
  });
  await page.goto(`/director/${sessionA.id}`);
  await composer(page).fill('Keep this draft');
  await page.getByTestId('director-usage-limit-continue').click();

  await expect(page.getByTestId('director-usage-limit-banner')).toHaveCount(0);
  expect(state.posts).toEqual([{ sessionId: sessionA.id, text: 'go on', plan_mode: false }]);
  await expect(composer(page)).toHaveValue('Keep this draft');
  expect(await savedDraft(page, sessionA)).toBe('Keep this draft');
});

for (const action of ['ending the session', 'polling a closed session']) {
  test(`removes its saved draft after ${action}`, async ({ page }) => {
    const state = await mockDirector(page);
    await page.goto(`/director/${sessionA.id}`);
    await composer(page).fill('Draft in a closing session');
    expect(await savedDraft(page, sessionA)).toBe('Draft in a closing session');

    if (action === 'ending the session') {
      await page.getByRole('button', { name: 'End session' }).click();
    } else {
      state.sessions[0].status = 'closed';
    }
    await expect(composer(page)).toHaveCount(0);
    expect(await savedDraft(page, sessionA)).toBeNull();
  });
}
