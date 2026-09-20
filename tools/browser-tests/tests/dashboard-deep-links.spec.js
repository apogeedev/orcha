// Dashboard deep-link routing tests (orcha-a5jnuw).
//
// The dashboard encodes its view in the URL via the History API:
//   /                       -> Status
//   /status/card/<cardId>   -> Status with the card modal open on <cardId>
//   /director/new           -> new director session view
//   /director/<sessionId>   -> that director session conversation
//   /agent/<id>             -> live agent view if the id is in /api/agents,
//                              otherwise the archived conversation
//
// Covered here:
//   1. In-app navigation updates window.location.pathname for each view,
//      with no page reload (a window sentinel set before navigating must
//      survive — a real load would wipe it).
//   2. Reloading each deep-link URL restores the same view, including
//      /status/card/<id> reopening the modal and /agent/<id> resolving to
//      the live OR the archived branch depending on /api/agents.
//   3. Back and Forward retrace the view history with matching paths, no
//      reload, and no push/popstate feedback loop (duplicate entries).
//   4. An unrecognised path lands on Status with the address bar
//      normalised to /.
//
// Prereq: an `orcha` web server already running at ORCHA_WEB_URL (default
// http://127.0.0.1:8090) with the SPA deep-link serving merged. All data
// (agents, director sessions, cards, conversations) is mocked via
// page.route — never drive a real daemon's workspace from here; use an
// isolated instance started from /tmp with a distinct tmux session name.

const { test, expect } = require('@playwright/test');

const CARD_ID = 'orcha-dl-card';
const CARD_TITLE = 'Deep-link card for modal test';
const LIVE_ID = 'qa-dl-live-agent';
const LIVE_WINDOW = 'qa_win:0';
const ARCHIVED_ID = 'qa-dl-archived';
const SESSION_ID = 'd-qalink';
const SESSION_LABEL = 'Deep-link session';

const DIRECTOR_MESSAGE = 'hello from director deep-link conversation';
const LIVE_MESSAGE = 'hello from live agent deep-link conversation';
const ARCHIVED_MESSAGE = 'hello from archived agent deep-link conversation';

// Installs every API mock the routed views need. liveAgents controls the
// /agent/<id> resolution: present -> live view, absent -> archived view.
async function mockDashboardApis(page, { liveAgents = [] } = {}) {
  await page.route('**/api/status', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      issues: {
        ready: [],
        inProgress: [{ id: CARD_ID, title: CARD_TITLE, role: 'qa', runtime: 'opencode' }],
        inReview: [],
        done: [],
      },
      stats: { ready: 0, inFlight: 1, maxActive: 4, completed: 0 },
    }),
  }));

  await page.route('**/api/usage', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ claude: null, codex: null }),
  }));

  await page.route('**/api/agents', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify(liveAgents),
  }));

  await page.route('**/api/agents/search**', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ results: [] }),
  }));

  await page.route('**/api/runtimes', route => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify([]),
  }));

  await page.route('**/api/director/configs', route => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify([]),
  }));

  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue();
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({
        sessions: [{ id: SESSION_ID, label: SESSION_LABEL, status: 'idle', planMode: true }],
      }),
    });
  });

  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => {
    if (route.request().method() !== 'GET') return route.continue();
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ id: SESSION_ID, label: SESSION_LABEL, status: 'idle', planMode: true, agentName: '' }),
    });
  });

  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, route => {
    if (route.request().method() !== 'GET') return route.continue();
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({
        messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, rendered_text: DIRECTOR_MESSAGE, payload: { type: 'assistant', message: { role: 'assistant', content: DIRECTOR_MESSAGE } } }],
        total_count: 1,
      }),
    });
  });

  await page.route(`**/api/issue/${CARD_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: CARD_ID, title: CARD_TITLE, owner: 'V', deps: [] }),
  }));

  // Conversation the live agent's inline viewer polls (cardId on /api/agents).
  await page.route(`**/api/conversation/${CARD_ID}/messages*`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, rendered_text: LIVE_MESSAGE, payload: { type: 'assistant', message: { role: 'assistant', content: LIVE_MESSAGE } } }],
      total_count: 1,
      working: { active: true, elapsedSeconds: 5, label: 'thinking' },
    }),
  }));

  // Conversation the archived branch renders for /agent/<archivedId>.
  await page.route(`**/api/conversation/${ARCHIVED_ID}/messages*`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      messages: [{ seq: 1, ts: '2026-01-01T00:00:00Z', role: 'assistant', tool_name: null, rendered_text: ARCHIVED_MESSAGE, payload: { type: 'assistant', message: { role: 'assistant', content: ARCHIVED_MESSAGE } } }],
      total_count: 1,
      working: { active: false, elapsedSeconds: 0, label: '' },
    }),
  }));

  // Silence live pane-output polling for agent views.
  await page.route('**/api/agent/**', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ lines: [], window: LIVE_WINDOW }),
  }));
}

const liveAgentFixture = () => ({
  id: LIVE_ID,
  card_id: CARD_ID,
  status: 'running',
  runtime: 'opencode',
  model: 'test-model',
  window: LIVE_WINDOW,
});

const readPathname = page => page.evaluate(() => window.location.pathname);

async function expectPathname(page, expected) {
  await expect.poll(() => readPathname(page), { timeout: 5_000 }).toBe(expected);
}

// ─── 1. In-app navigation ─────────────────────────────────────────────────────

test('in-app navigation updates the pathname for every view without a reload', async ({ page }) => {
  await mockDashboardApis(page, { liveAgents: [liveAgentFixture()] });

  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('page-title')).toHaveText('Status');
  expect(await readPathname(page)).toBe('/');

  // Sentinel: a real page load anywhere below wipes this and must fail the test.
  await page.evaluate(() => { window.__dlSentinel = 'in-app'; });

  // Status -> new director session ("＋ New session" row in the sidebar)
  await page.getByText('New session').click();
  await expectPathname(page, '/director/new');
  await expect(page.getByTestId('page-title')).toHaveText('Director');

  // -> director session conversation
  await page.getByText(SESSION_LABEL, { exact: true }).click();
  await expectPathname(page, `/director/${SESSION_ID}`);
  await expect(page.locator('.cv-message').first()).toContainText(DIRECTOR_MESSAGE);

  // -> live agent view
  await page.getByText(LIVE_ID, { exact: true }).click();
  await expectPathname(page, `/agent/${LIVE_ID}`);
  await expect(page.getByTestId('page-title')).toHaveText(LIVE_ID);
  await expect(page.getByText(LIVE_MESSAGE)).toBeVisible();

  // -> back to Status, then open the card modal
  await page.getByText('Status', { exact: true }).first().click();
  await expectPathname(page, '/');
  await page.getByTestId('kanban-card').first().click();
  await expectPathname(page, `/status/card/${CARD_ID}`);
  await expect(page.getByTestId('issue-modal')).toBeVisible();
  await expect(page.getByTestId('issue-modal')).toContainText(CARD_TITLE);

  // Closing the modal returns the path to /
  await page.keyboard.press('Escape');
  await expectPathname(page, '/');
  await expect(page.getByTestId('issue-modal')).not.toBeAttached();

  // No reload happened anywhere along the walk.
  expect(await page.evaluate(() => window.__dlSentinel)).toBe('in-app');
});

// ─── 2. Deep links restore their view on a cold load ──────────────────────────

test('reloading each deep-link URL restores the corresponding view', async ({ page }) => {
  await mockDashboardApis(page, { liveAgents: [liveAgentFixture()] });

  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('page-title')).toHaveText('Status');
  await expectPathname(page, '/');

  await page.goto('/director/new', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('page-title')).toHaveText('Director');
  await expectPathname(page, '/director/new');

  await page.goto(`/director/${SESSION_ID}`, { waitUntil: 'domcontentloaded' });
  await expect(page.locator('.cv-message').first()).toContainText(DIRECTOR_MESSAGE);
  await expectPathname(page, `/director/${SESSION_ID}`);

  // In /api/agents -> live agent view; the URL must not churn while resolving.
  await page.goto(`/agent/${LIVE_ID}`, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('page-title')).toHaveText(LIVE_ID);
  await expect(page.getByText(LIVE_MESSAGE)).toBeVisible();
  await expectPathname(page, `/agent/${LIVE_ID}`);

  // Not in /api/agents -> archived conversation for the same URL shape.
  await page.goto(`/agent/${ARCHIVED_ID}`, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('page-title')).toHaveText(ARCHIVED_ID);
  await expect(page.getByTestId('archived-tab')).toBeVisible();
  await expect(page.getByTestId('archived-tab')).toHaveAttribute('data-archived-id', ARCHIVED_ID);
  await expect(page.getByText(ARCHIVED_MESSAGE)).toBeVisible();
  await expectPathname(page, `/agent/${ARCHIVED_ID}`);

  // Card modal deep link reopens the modal.
  await page.goto(`/status/card/${CARD_ID}`, { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('issue-modal')).toBeVisible();
  await expect(page.getByTestId('issue-modal')).toContainText(CARD_TITLE);
  await expectPathname(page, `/status/card/${CARD_ID}`);
});

// ─── 3. History walk ──────────────────────────────────────────────────────────

test('Back and Forward retrace view history without reloads or loops', async ({ page }) => {
  await mockDashboardApis(page, { liveAgents: [liveAgentFixture()] });

  await page.goto('/', { waitUntil: 'domcontentloaded' });
  await expect(page.getByTestId('page-title')).toHaveText('Status');
  await page.evaluate(() => { window.__dlSentinel = 'history'; });
  // Baseline for the no-loop invariants below. The browser seeds one entry
  // before our first navigation, so compare against this, never an absolute.
  const lengthAtLoad = await page.evaluate(() => window.history.length);

  // Status -> director session -> agent
  await page.getByText(SESSION_LABEL, { exact: true }).click();
  await expect(page.locator('.cv-message').first()).toContainText(DIRECTOR_MESSAGE);
  await expectPathname(page, `/director/${SESSION_ID}`);

  await page.getByText(LIVE_ID, { exact: true }).click();
  await expect(page.getByTestId('page-title')).toHaveText(LIVE_ID);
  await expectPathname(page, `/agent/${LIVE_ID}`);

  // Exactly two entries were pushed for the two visited views — a duplicate
  // push at this point would already mean one entry per click is broken.
  const lengthAtAgent = await page.evaluate(() => window.history.length);
  expect(lengthAtAgent - lengthAtLoad).toBe(2);

  // Two Backs: agent -> director session -> Status
  await page.evaluate(() => window.history.back());
  await expectPathname(page, `/director/${SESSION_ID}`);
  await expect(page.locator('.cv-message').first()).toContainText(DIRECTOR_MESSAGE);

  await page.evaluate(() => window.history.back());
  await expectPathname(page, '/');
  await expect(page.getByTestId('page-title')).toHaveText('Status');

  // Two Forwards retrace: Status -> director session -> agent
  await page.evaluate(() => window.history.forward());
  await expectPathname(page, `/director/${SESSION_ID}`);

  await page.evaluate(() => window.history.forward());
  await expectPathname(page, `/agent/${LIVE_ID}`);
  await expect(page.getByTestId('page-title')).toHaveText(LIVE_ID);

  // Walk one more Back/Forward round to give a popstate loop a second
  // chance to surface (a buggy sync effect pushes on every popstate).
  await page.evaluate(() => window.history.back());
  await expectPathname(page, `/director/${SESSION_ID}`);
  await page.evaluate(() => window.history.forward());
  await expectPathname(page, `/agent/${LIVE_ID}`);

  // No reload happened anywhere along the walk.
  expect(await page.evaluate(() => window.__dlSentinel)).toBe('history');

  // No push/popstate feedback loop after the walk either: after a settle
  // window the path must still be the agent route and history must still
  // hold the same entry count the walk started with.
  await page.waitForTimeout(500);
  expect(await readPathname(page)).toBe(`/agent/${LIVE_ID}`);
  expect(await page.evaluate(() => window.history.length)).toBe(lengthAtAgent);
});

// ─── 4. Unrecognised path ─────────────────────────────────────────────────────

// The server serves the SPA for every /status/ prefix path, so
// /status/legacy-link reaches the app but matches no client route: the view
// must be Status and the mount-time normalisation must rewrite the path to /.
test('an unrecognised path renders Status and normalises the address bar to /', async ({ page }) => {
  await mockDashboardApis(page);

  await page.goto('/status/legacy-link', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('#root *').first()).toBeVisible();
  await expect(page.getByTestId('page-title')).toHaveText('Status');
  await expectPathname(page, '/');
});
