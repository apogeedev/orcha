// Card-modal markdown rendering regression test (bdd orcha-xbxt5z, covering
// the feature added by orcha-dtv7gh: IssueModal renders the card description
// — and the escalation reason — as markdown via MarkdownContent
// (window.marked + Prism) instead of a plain white-space:pre-wrap text node).
//
// What it guards, driven through the real dashboard SPA served by the web
// server:
//   - a description carrying the full markdown range (ATX heading, bullet
//     list, bold, inline code, link, GFM table, fenced code block with a
//     language whose Prism component index.html loads) renders as real DOM
//     elements inside [data-testid="issue-modal"] .md-scope
//   - the raw markdown source ("##", "**") no longer appears anywhere in the
//     modal text
//   - an empty description still shows the "(no description)" placeholder and
//     renders no .md-scope wrapper
//   - the escalation reason renders through the same markdown path
//
// Assertions target elements, not strings: checking that a heading ELEMENT
// exists inside the modal is what fails when rendering regresses to plain
// text, while checking for absent "##" text alone would be brittle. The
// .md-scope scoping also keeps these assertions from being satisfied by the
// conversation viewer, which emits .cv-md on its own.
//
// Prereq: an `orcha` web server already running at ORCHA_WEB_URL (default
// http://127.0.0.1:8090). All API responses are mocked via page.route (same
// convention as dashboard-deep-links.spec.js and mobile-status.spec.js), so
// this spec seeds its own cards and never drives a real daemon's workspace;
// use an isolated instance started from /tmp with a distinct tmux session
// name.

const { test, expect } = require('@playwright/test');

const MD_CARD_ID = 'orcha-md-card';
const MD_CARD_TITLE = 'Markdown modal render test card';
const EMPTY_CARD_ID = 'orcha-md-empty';
const EMPTY_CARD_TITLE = 'Markdown modal empty description card';
const ESC_CARD_ID = 'orcha-md-esc';
const ESC_CARD_TITLE = 'Markdown modal escalation reason card';

// Exercises every construct the card requires: ATX heading, bullet list,
// bold, inline code, link, GFM table, and a fenced code block whose language
// (bash) is one of the Prism components index.html loads. Nothing here may
// contain the literal sequences "##" or "**" outside of markdown syntax, so
// the raw-source-absence assertions below stay meaningful.
const MD_DESCRIPTION = [
  '## Modal rendering brief',
  '',
  'The description must survive the trip into the card modal:',
  '',
  '- **bold text** for emphasis',
  '- inline `code span` stays monospaced',
  '- a [link to the docs](https://example.com/docs)',
  '',
  '```bash',
  'echo "rendered by prism"',
  '```',
  '',
  '| Column A | Column B |',
  '| -------- | -------- |',
  '| alpha    | beta     |',
].join('\n');

const ESC_REASON = ['## Escalated', '', 'Dispatch failed **3 times** — needs a human.'].join('\n');

const cardDetails = {
  [MD_CARD_ID]: {
    id: MD_CARD_ID, title: MD_CARD_TITLE, owner: 'V',
    role: 'qa', runtime: 'opencode', status: 'in_progress',
    description: MD_DESCRIPTION, deps: [],
  },
  [EMPTY_CARD_ID]: {
    id: EMPTY_CARD_ID, title: EMPTY_CARD_TITLE, owner: 'V',
    role: 'qa', runtime: 'opencode', status: 'in_progress', description: '', deps: [],
  },
  [ESC_CARD_ID]: {
    id: ESC_CARD_ID, title: ESC_CARD_TITLE, owner: 'V', human: true,
    role: 'qa', runtime: 'opencode', status: 'in_progress',
    escalationReason: ESC_REASON, deps: [],
  },
};

// Installs every API mock the Status view needs and serves the three seeded
// card details. The board carries all three cards in In Progress.
async function mockDashboardApis(page) {
  await page.route('**/api/**', async route => {
    const path = new URL(route.request().url()).pathname;

    if (path === '/api/status') {
      await route.fulfill({
        status: 200, contentType: 'application/json',
        body: JSON.stringify({
          issues: {
            ready: [],
            inProgress: [
              { id: MD_CARD_ID, title: MD_CARD_TITLE, role: 'qa', runtime: 'opencode' },
              { id: EMPTY_CARD_ID, title: EMPTY_CARD_TITLE, role: 'qa', runtime: 'opencode' },
              { id: ESC_CARD_ID, title: ESC_CARD_TITLE, human: true },
            ],
            inReview: [],
            done: [],
          },
          stats: { ready: 0, inFlight: 3, maxActive: 4, completed: 0 },
        }),
      });
      return;
    }

    if (path.startsWith('/api/issue/')) {
      const id = decodeURIComponent(path.slice('/api/issue/'.length));
      const detail = cardDetails[id];
      await route.fulfill({
        status: detail ? 200 : 404,
        contentType: 'application/json',
        body: JSON.stringify(detail || { error: 'not found' }),
      });
      return;
    }

    if (path === '/api/agents' || path === '/api/runtimes' || path === '/api/agents/search') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: '[]' });
      return;
    }

    if (path === '/api/usage') {
      await route.fulfill({
        status: 200, contentType: 'application/json',
        body: JSON.stringify({ claude: null, codex: null }),
      });
      return;
    }

    if (path === '/api/director/sessions' || path === '/api/director/configs') {
      await route.fulfill({
        status: 200, contentType: 'application/json',
        body: path === '/api/director/sessions' ? '{"sessions":[]}' : '[]',
      });
      return;
    }

    // /api/config and anything unanticipated resolve harmlessly; the app
    // treats absent fields as unset.
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{}' });
  });
}

// Open a card's modal from the dashboard by clicking its board entry.
async function openCard(page, cardId) {
  await page.goto('/', { waitUntil: 'networkidle' });
  const card = page.locator(
    `[data-testid="kanban-card"][data-issue-id="${cardId}"], ` +
    `[data-testid="mobile-status-chip"][data-issue-id="${cardId}"]`
  );
  await card.click();
  await expect(page.getByTestId('issue-modal')).toBeVisible({ timeout: 15_000 });
}

test.describe('card modal renders description markdown', () => {
  test('desktop: description renders as markdown elements inside the modal', async ({ page }) => {
    await mockDashboardApis(page);
    await openCard(page, MD_CARD_ID);
    const modal = page.getByTestId('issue-modal');

    // No escalation reason on this card, so the description is the only
    // markdown scope in the modal; assert that before scoping assertions to it.
    const md = modal.locator('.md-scope .cv-md');
    await expect(md).toHaveCount(1);

    // ATX heading -> a real heading element, not text in a pre-wrap node.
    await expect(md.locator('h2')).toHaveText('Modal rendering brief');

    // Bullet list -> <ul> with list items.
    const listItems = md.locator('ul > li');
    await expect(md.locator('ul')).toBeVisible();
    await expect(listItems.first()).toBeVisible();
    await expect(listItems.first()).toContainText('bold text');

    // Bold -> <strong>.
    await expect(md.locator('strong', { hasText: 'bold text' })).toBeVisible();

    // Inline code -> <code> inside the list item.
    await expect(md.locator('li > code')).toHaveText('code span');

    // Link -> <a> carrying its href.
    const link = md.locator('a[href="https://example.com/docs"]');
    await expect(link).toBeVisible();
    await expect(link).toHaveText('link to the docs');

    // GFM table -> <table> with header cells.
    const table = md.locator('table');
    await expect(table).toBeVisible();
    await expect(md.locator('table th', { hasText: 'Column A' })).toBeVisible();
    await expect(md.locator('table td', { hasText: 'alpha' })).toBeVisible();

    // Fenced code block -> <pre> containing <code>; marked tags it with the
    // info-string language, which Prism highlights (bash is a loaded
    // component).
    const codeBlock = md.locator('pre > code.language-bash');
    await expect(codeBlock).toBeVisible();
    await expect(codeBlock).toContainText('echo "rendered by prism"');

    // The raw markdown source must not leak into the rendered modal text.
    await expect(modal).not.toContainText('##');
    await expect(modal).not.toContainText('**');
  });

  test('empty description still renders the "(no description)" placeholder', async ({ page }) => {
    await mockDashboardApis(page);
    await openCard(page, EMPTY_CARD_ID);
    const modal = page.getByTestId('issue-modal');

    await expect(modal.getByText('(no description)', { exact: true })).toBeVisible();
    await expect(modal.locator('.md-scope')).toHaveCount(0);
  });

  test('escalation reason renders through the same markdown path', async ({ page }) => {
    await mockDashboardApis(page);
    await openCard(page, ESC_CARD_ID);
    const modal = page.getByTestId('issue-modal');

    // Empty description: the placeholder shows and the escalation block is
    // the modal's only markdown scope.
    await expect(modal.getByText('(no description)', { exact: true })).toBeVisible();
    await expect(modal.locator('.md-scope .cv-md')).toHaveCount(1);

    const esc = modal.locator('.md-scope .cv-md');
    await expect(esc.locator('h2')).toHaveText('Escalated');
    await expect(esc.locator('strong', { hasText: '3 times' })).toBeVisible();
    await expect(modal).not.toContainText('##');
    await expect(modal).not.toContainText('**');
  });
});
