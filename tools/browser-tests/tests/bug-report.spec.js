// Browser tests for the dashboard "Report bug" flow (bdd orcha-5m7xc6).
//
// The flow under test: a "Report bug" button in the sidebar footer opens a
// modal that POSTs a director session with kind "bug_report", carrying the
// URL the user was on (context_url) and the picked agent config; feed
// entries with that kind get their own sidebar section that appears when the
// first one shows up and disappears when the last one goes away.
//
// Everything backend-ish is mocked at the browser layer with page.route —
// the same pattern project-name.spec.js uses for /api/config — so the whole
// file runs against any orcha web server (ORCHA_WEB_URL) with no configured
// agents, and no real director session is ever created. The server only
// serves the static dashboard; every API call the app makes is intercepted.
//
// data-testid contract shipped by the dashboard card (orcha-jos2in):
//   report-bug-button, report-bug-modal, report-bug-textarea,
//   report-bug-send, bug-report-section, bug-report-header,
//   bug-report-row-<id> (plus mobile-bug-report-header / mobile-bug-report-<id>
//   in the drawer).

const { test, expect } = require('@playwright/test');

const VERSION_BODY = { version: '9.9.9-test', commit: 'deadbee' };
const NEW_BUG_ID = 'bug-e2e-1';
const SEED_ID = 'dir-e2e-seed';
const LIVE_AGENT_ID = 'qa-bug-live-agent';
const DEFAULT_CONFIGS = [{ name: 'codex-director' }, { name: 'claude-director' }];

const session = (id, kind, label) => ({ id, label, kind, status: 'idle', windowStatus: 'idle' });

const TRANSCRIPT_BODY = {
  messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, rendered_text: 'placeholder transcript', payload: { type: 'assistant', message: { role: 'assistant', content: 'placeholder transcript' } } }],
  total_count: 1,
};

// Installs every mock the suite needs. opts:
//   configs  — array returned by /api/director/configs
//   sessions — initial GET /api/director/sessions body
// Returns the handles tests use to mutate the mocks mid-flight:
//   setSessions(next)     — change the feed; picked up on the next poll
//   setPostStatus(status) — what POST /api/director/sessions fulfils with
//   posts                 — the captured POST bodies
async function mockBugReportApis(page, { configs = DEFAULT_CONFIGS, sessions = [] } = {}) {
  const posts = [];
  const feed = { sessions };
  let postStatus = 201;

  const json = (route, status, body) => route.fulfill({
    status, contentType: 'application/json', body: JSON.stringify(body),
  });

  await page.route('**/api/version', route => json(route, 200, VERSION_BODY));
  await page.route('**/api/config', route => json(route, 200, { project: { name: 'bugreport-e2e' }, ask_user_email: false }));
  await page.route('**/api/status', route => json(route, 200, {
    issues: { ready: [], inProgress: [], inReview: [], done: [] },
    stats: { ready: 0, inFlight: 0, maxActive: 4, completed: 0 },
  }));
  await page.route('**/api/usage', route => json(route, 200, { claude: null, codex: null }));
  await page.route('**/api/agents', route => json(route, 200, [
    { id: LIVE_AGENT_ID, card_id: 'qa-bug-live-card', status: 'running', runtime: 'opencode', model: 'test-model', window: 'qa_bug:0' },
  ]));
  await page.route('**/api/agents/search**', route => json(route, 200, { results: [] }));
  await page.route('**/api/runtimes', route => json(route, 200, []));
  await page.route('**/api/director/configs', route => json(route, 200, configs));

  // The sessions feed (GET) and the submit endpoint (POST) share one URL.
  // POST is always fulfilled here — never passed through — so no test can
  // create a real session on the server behind it.
  await page.route('**/api/director/sessions', route => {
    const req = route.request();
    if (req.method() === 'GET') {
      return json(route, 200, { sessions: feed.sessions });
    }
    posts.push(req.postDataJSON());
    if (postStatus !== 201) {
      return json(route, postStatus, { error: 'boom: director unavailable' });
    }
    return json(route, 201, { id: NEW_BUG_ID });
  });

  // Per-session metadata for whatever /director/<id> view the app renders.
  await page.route('**/api/director/sessions/*', route => {
    const req = route.request();
    if (req.method() !== 'GET') return route.continue();
    const id = decodeURIComponent(req.url().split('/api/director/sessions/')[1]);
    return json(route, 200, { id, label: id, status: 'idle', planMode: false, agentName: 'codex-director' });
  });

  await page.route('**/api/director/sessions/*/messages**', route => json(route, 200, TRANSCRIPT_BODY));

  // Live agent pane polling and card conversations, for /agent/<id> deep links.
  await page.route('**/api/agent/**', route => json(route, 200, { lines: [], window: 'qa_bug:0' }));
  await page.route('**/api/conversation/**', route => json(route, 200, { ...TRANSCRIPT_BODY, working: { active: false, elapsedSeconds: 0, label: '' } }));

  return {
    posts,
    setSessions(next) { feed.sessions = next; },
    setPostStatus(next) { postStatus = next; },
  };
}

// The feed polls every 2s (DIRECTOR_SESSIONS_REFRESH_MS); give feed-driven
// transitions two full poll cycles plus margin.
const FEED_TIMEOUT = 9_000;

// Open the modal and return its locator.
async function openBugReportModal(page) {
  await page.getByTestId('report-bug-button').click();
  const modal = page.getByTestId('report-bug-modal');
  await expect(modal).toBeVisible();
  return modal;
}

// ─── Button and modal ─────────────────────────────────────────────────────────

test('the sidebar footer shows the mocked version next to an accessible Report bug button', async ({ page }) => {
  await mockBugReportApis(page);
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const button = page.getByRole('button', { name: 'Report bug' });
  await expect(button).toBeVisible();

  // The version string renders in both the header and the footer; the footer
  // one is the div beside the button, so scope to the button's parent.
  const footer = button.locator('xpath=..');
  await expect(footer).toContainText('v9.9.9-test (deadbee)');
});

test('clicking the button opens the modal without navigating', async ({ page }) => {
  await mockBugReportApis(page);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const pathnameBefore = new URL(page.url()).pathname;

  const modal = await openBugReportModal(page);

  await expect(page.getByTestId('report-bug-textarea')).toBeVisible();
  // The agent picker is the ConfigPill button inside the modal.
  await expect(modal.getByRole('button', { name: /codex-director/ })).toBeVisible();
  expect(new URL(page.url()).pathname).toBe(pathnameBefore);
});

test('the agent picker is preselected to codex-director when the configs include it', async ({ page }) => {
  await mockBugReportApis(page);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const modal = await openBugReportModal(page);

  await expect(modal.getByRole('button', { name: /codex-director/ })).toBeVisible();
  await expect(modal.getByRole('button', { name: /claude-director/ })).toHaveCount(0);
});

test('the picker falls back to the first config when codex-director is absent', async ({ page }) => {
  await mockBugReportApis(page, { configs: [{ name: 'plan-director' }, { name: 'other-director' }] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const modal = await openBugReportModal(page);

  await expect(modal.getByRole('button', { name: /plan-director/ })).toBeVisible();
});

test('send is inert while the description is empty and active once text is typed', async ({ page }) => {
  await mockBugReportApis(page);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await openBugReportModal(page);

  const send = page.getByTestId('report-bug-send');
  await expect(send).toBeDisabled();

  await page.getByTestId('report-bug-textarea').fill('Save crashes on empty input');
  await expect(send).toBeEnabled();
});

test('Esc closes the modal and returns focus to the report-bug button', async ({ page }) => {
  await mockBugReportApis(page);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await openBugReportModal(page);

  await page.keyboard.press('Escape');

  await expect(page.getByTestId('report-bug-modal')).not.toBeAttached();
  await expect(page.getByTestId('report-bug-button')).toBeFocused();
});

// ─── Submitted payload ────────────────────────────────────────────────────────

// The payload test starts on a deep-linked /agent/<id> page, not the root: a
// start at / could not tell "captured at submit" apart from "hardcoded to the
// landing URL", which is the exact regression this assertion guards.
test('sending from a deep-linked agent page POSTs the bug_report payload with the click-time context_url', async ({ page }) => {
  const mock = await mockBugReportApis(page, { sessions: [session(SEED_ID, 'director', 'Seed director')] });
  const DESCRIPTION = 'deep-link payload check';
  await page.goto(`/agent/${LIVE_AGENT_ID}`, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('report-bug-button')).toBeVisible();

  await openBugReportModal(page);
  await page.getByTestId('report-bug-textarea').fill(DESCRIPTION);

  const clickedUrl = page.url();
  expect(new URL(clickedUrl).pathname).toBe(`/agent/${LIVE_AGENT_ID}`);

  await page.getByTestId('report-bug-send').click();

  expect(mock.posts).toHaveLength(1);
  const body = mock.posts[0];
  expect(body.kind).toBe('bug_report');
  expect(body.plan_mode).toBe(false);
  expect(body.prompt).toBe(DESCRIPTION);
  expect(body.agent_name).toBe('codex-director');
  // context_url is the full URL of the deep-linked page the click happened
  // on — not the dashboard root and not the session navigated to afterwards.
  expect(body.context_url).toBe(clickedUrl);
  expect(body.context_url).not.toBe(new URL(clickedUrl).origin + '/');
  expect(body.context_url).not.toContain(NEW_BUG_ID);
});

// Complements the deep-link test: the URL must be captured at submit time,
// not at mount. In-app navigation between mount and submit makes a
// mount-time capture produce the root URL, which this assertion rejects.
test('context_url reflects in-app navigation since mount, not the mount-time URL', async ({ page }) => {
  const mock = await mockBugReportApis(page, { sessions: [session(SEED_ID, 'director', 'Seed director')] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await page.getByText('Seed director', { exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`/director/${SEED_ID}$`));

  await openBugReportModal(page);
  await page.getByTestId('report-bug-textarea').fill('submit-time capture check');

  const clickedUrl = page.url();
  expect(new URL(clickedUrl).pathname).toBe(`/director/${SEED_ID}`);

  await page.getByTestId('report-bug-send').click();

  expect(mock.posts).toHaveLength(1);
  expect(mock.posts[0].context_url).toBe(clickedUrl);
});

test('on a 201 the modal closes and the dashboard navigates to the returned director session', async ({ page }) => {
  const mock = await mockBugReportApis(page, { sessions: [session(SEED_ID, 'director', 'Seed director')] });
  await page.goto(`/director/${SEED_ID}`, { waitUntil: 'domcontentloaded' });
  const modal = await openBugReportModal(page);
  await page.getByTestId('report-bug-textarea').fill('navigation check');

  await page.getByTestId('report-bug-send').click();

  await expect(modal).not.toBeAttached();
  await expect(page).toHaveURL(new RegExp(`/director/${NEW_BUG_ID}$`));
  expect(mock.posts).toHaveLength(1);
});

// ─── Failure path ─────────────────────────────────────────────────────────────

test('a failed POST keeps the modal open with the typed text and shows an error', async ({ page }) => {
  const mock = await mockBugReportApis(page);
  await mock.setPostStatus(500);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const modal = await openBugReportModal(page);
  const textarea = page.getByTestId('report-bug-textarea');
  await textarea.fill('typed before the failure');

  await page.getByTestId('report-bug-send').click();

  await expect(modal).toBeVisible();
  await expect(textarea).toHaveValue('typed before the failure');
  await expect(modal).toContainText('boom: director unavailable');
  expect(mock.posts).toHaveLength(1);
});

test('sending again after a failure issues another POST and completes', async ({ page }) => {
  const mock = await mockBugReportApis(page);
  await mock.setPostStatus(500);
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  const modal = await openBugReportModal(page);
  await page.getByTestId('report-bug-textarea').fill('typed before the failure');

  await page.getByTestId('report-bug-send').click();
  await expect(modal).toContainText('boom: director unavailable');

  await mock.setPostStatus(201);
  await page.getByTestId('report-bug-send').click();

  expect(mock.posts).toHaveLength(2);
  expect(mock.posts[1].prompt).toBe('typed before the failure');
  await expect(modal).not.toBeAttached();
  await expect(page).toHaveURL(new RegExp(`/director/${NEW_BUG_ID}$`));
});

// ─── Bug Report section ───────────────────────────────────────────────────────

test('no Bug Report section renders while the feed has no bug_report entries', async ({ page }) => {
  await mockBugReportApis(page, { sessions: [session(SEED_ID, 'director', 'Only a director session')] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await expect(page.getByTestId('bug-report-section')).toHaveCount(0);
  await expect(page.getByTestId('bug-report-header')).toHaveCount(0);
});

test('a bug_report entry in the feed renders the Bug Report header and a row', async ({ page }) => {
  await mockBugReportApis(page, { sessions: [session('bug-e2e-sec', 'bug_report', 'Feed shows the section')] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await expect(page.getByTestId('bug-report-header')).toHaveText('Bug Report');
  await expect(page.getByTestId('bug-report-row-bug-e2e-sec')).toBeVisible();
});

test('a mixed feed groups sessions by kind and treats a missing kind as Director', async ({ page }) => {
  await mockBugReportApis(page, { sessions: [
    session('dir-mix-1', 'director', 'Plain director work'),
    session('bug-mix-1', 'bug_report', 'Bug: crash on save'),
    // No kind at all: a session created before kinds existed must group
    // under Director.
    { id: 'legacy-mix-1', label: 'Legacy session', status: 'idle', windowStatus: 'idle' },
  ] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const section = page.getByTestId('bug-report-section');
  await expect(section).toBeVisible();
  await expect(page.getByTestId('bug-report-row-bug-mix-1')).toBeVisible();

  // The bug report lands only under Bug Report — exactly once on the page,
  // so it must not have leaked into the Director section either.
  await expect(page.getByText('Bug: crash on save')).toHaveCount(1);
  await expect(section.getByText('Plain director work')).toHaveCount(0);
  await expect(section.getByText('Legacy session')).toHaveCount(0);

  // Both the explicit director session and the kind-less one land only
  // under Director.
  await expect(page.getByText('Plain director work')).toHaveCount(1);
  await expect(page.getByText('Legacy session')).toHaveCount(1);
});

test('removing the only bug_report entry from the feed removes the section', async ({ page }) => {
  const mock = await mockBugReportApis(page, { sessions: [session('bug-e2e-gone', 'bug_report', 'Doomed bug report')] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('bug-report-header')).toBeVisible();

  mock.setSessions([]);

  await expect(page.getByTestId('bug-report-section')).toBeHidden({ timeout: FEED_TIMEOUT });
  await expect(page.getByTestId('bug-report-header')).toBeHidden({ timeout: FEED_TIMEOUT });
});

test('ending one of several bug reports keeps the header and the remaining rows', async ({ page }) => {
  const mock = await mockBugReportApis(page, { sessions: [
    session('bug-multi-a', 'bug_report', 'Bug A'),
    session('bug-multi-b', 'bug_report', 'Bug B'),
    session('bug-multi-c', 'bug_report', 'Bug C'),
  ] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('bug-report-row-bug-multi-a')).toBeVisible();
  await expect(page.getByTestId('bug-report-row-bug-multi-b')).toBeVisible();
  await expect(page.getByTestId('bug-report-row-bug-multi-c')).toBeVisible();

  mock.setSessions([
    session('bug-multi-a', 'bug_report', 'Bug A'),
    session('bug-multi-c', 'bug_report', 'Bug C'),
  ]);

  await expect(page.getByTestId('bug-report-row-bug-multi-b')).toBeHidden({ timeout: FEED_TIMEOUT });
  await expect(page.getByTestId('bug-report-header')).toBeVisible();
  await expect(page.getByTestId('bug-report-row-bug-multi-a')).toBeVisible();
  await expect(page.getByTestId('bug-report-row-bug-multi-c')).toBeVisible();
});

test('the Bug Report section offers no New session affordance', async ({ page }) => {
  await mockBugReportApis(page, { sessions: [session('bug-e2e-nonew', 'bug_report', 'Section shape check')] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  const section = page.getByTestId('bug-report-section');
  await expect(section).toBeVisible();
  // The footer button is the only entry point by design; the Director
  // section keeps its own "New session" row and the Bug Report section
  // must not grow one.
  await expect(section.getByText('New session')).toHaveCount(0);
  await expect(page.getByText('New session')).toHaveCount(1);
});

test('clicking a bug-report row navigates to that session', async ({ page }) => {
  await mockBugReportApis(page, { sessions: [session('bug-nav-1', 'bug_report', 'Crash on launch')] });
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await page.getByTestId('bug-report-row-bug-nav-1').click();

  await expect(page).toHaveURL(/\/director\/bug-nav-1$/);
  await expect(page.getByTestId('page-title')).toHaveText('Crash on launch');
});

// ─── Mobile drawer ────────────────────────────────────────────────────────────

test('the mobile drawer mirrors the report-bug button, section and modal', async ({ page }) => {
  await mockBugReportApis(page, { sessions: [session('bug-mob-1', 'bug_report', 'Mobile bug report')] });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/', { waitUntil: 'domcontentloaded' });

  await page.getByTestId('mobile-nav-toggle').click();
  const drawer = page.getByTestId('mobile-drawer');
  await expect(drawer).toBeVisible();
  await expect(drawer.getByTestId('report-bug-button')).toBeVisible();
  await expect(page.getByTestId('mobile-bug-report-header')).toBeVisible();
  await expect(page.getByTestId('mobile-bug-report-bug-mob-1')).toBeVisible();

  await drawer.getByTestId('report-bug-button').click();
  await expect(page.getByTestId('report-bug-modal')).toBeVisible();
});
