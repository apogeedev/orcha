// Director InlineConversationViewer scroll tests (bd orcha-kw42).
//
// Locks in the sticky-bottom autoscroll behavior added by orcha-2idm:
//   - .cv-shell is the scroll container (overflow-y:auto)
//   - viewer lands at bottom on arrival and follows new messages
//   - user scrolling up disables sticky and shows cv-jump-to-latest
//   - clicking the jump button re-enables sticky and scrolls to bottom
//
// All routes are mocked; no real backend required.

const { test, expect } = require('@playwright/test')

// Must match POLL_INTERVAL_MS in viewer.js (used to size timeouts).
const VIEWER_POLL_MS = 1500

// 80 alternating user/assistant messages long enough to overflow the container.
const BASE_MESSAGES = Array.from({ length: 80 }, (_, i) => {
  const seq = i + 1
  const role = i % 2 === 0 ? 'user' : 'assistant'
  const text = `message ${seq}: ${'lorem '.repeat(40)}`
  return {
    seq,
    ts: new Date(Date.now() + seq * 1000).toISOString(),
    role,
    tool_name: null,
    rendered_text: text,
    payload: role === 'user'
      ? { type: 'user', message: { role: 'user', content: text } }
      : { type: 'assistant', message: { role: 'assistant', content: text } },
  }
})

// Sets up all required API mocks and returns a `state` object the test can
// mutate to inject new messages on future poll ticks.
async function setupMocks(page, options = {}) {
  const sessionId = options.sessionId || 'sess-scroll'
  const label = options.label || 'scroll test'
  const initialMessages = options.initialMessages || BASE_MESSAGES
  const state = { pending: [], nextSeq: initialMessages.length + 1 }

  await page.route('**/api/status', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      issues: { ready: [], inProgress: [], inReview: [], done: [] },
      stats: { ready: 0, inFlight: 0, maxActive: 0, completed: 0 },
    }),
  }))

  await page.route('**/api/usage', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ claude: null, codex: null }),
  }))

  await page.route('**/api/agents', route => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify([]),
  }))

  await page.route('**/api/director/configs', route => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify([]),
  }))

  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({
        sessions: [{ id: sessionId, label, status: 'active', planMode: false }],
      }),
    })
  })

  await page.route(`**/api/director/sessions/${sessionId}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: sessionId, label, status: 'active', planMode: false, agentName: '' }),
  }))

  // Messages endpoint:
  //   since=0  → all 80 base messages
  //   since>0  → any pending messages with seq > since (injected by the test)
  await page.route(`**/api/director/sessions/${sessionId}/messages*`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    const messages = since === 0 ? initialMessages.concat(state.pending) : state.pending.filter(m => m.seq > since)
    const totalCount = initialMessages.length + state.pending.length
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ messages, total_count: totalCount }),
    })
  })

  return state
}

// Injects a message that will be returned by the next poll tick.
function injectMessage(state, role = 'assistant') {
  const seq = state.nextSeq++
  const text = `injected ${seq}: ${'lorem '.repeat(5)}`
  state.pending.push({
    seq,
    ts: new Date().toISOString(),
    role,
    tool_name: null,
    rendered_text: text,
    payload: role === 'user'
      ? { type: 'user', message: { role: 'user', content: text } }
      : { type: 'assistant', message: { role: 'assistant', content: text } },
  })
  return seq
}

async function openDirectorSession(page, label = 'scroll test') {
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  const entry = page.getByText(label, { exact: true }).first()
  await expect(entry).toBeVisible({ timeout: 10_000 })
  await entry.click()
  // Wait for the first message to confirm viewer loaded and polled.
  await expect(page.locator('.cv-message').first()).toBeVisible({ timeout: 10_000 })
}

// Scrolls the .cv-shell container to the top and fires a scroll event so the
// React onScroll handler sees the new position.
async function scrollShellToTop(page) {
  await page.evaluate(() => {
    const el = document.querySelector('.cv-shell')
    el.scrollTop = 0
    el.dispatchEvent(new Event('scroll'))
  })
}

// Returns true when cv-shell scroll position is within 32px of the bottom
// (matching viewer.js sticky threshold).
async function isAtBottom(page) {
  return page.evaluate(() => {
    const el = document.querySelector('.cv-shell')
    if (!el) return false
    return (el.scrollHeight - el.scrollTop - el.clientHeight) <= 32
  })
}

// Asserts that the last .cv-message element is within the visible bounds of
// the .cv-shell scroll container (i.e. not scrolled out of view).
async function assertLastMsgInShellViewport(page) {
  const inViewport = await page.evaluate(() => {
    const shell = document.querySelector('.cv-shell')
    const msgs = document.querySelectorAll('.cv-message')
    if (!shell || !msgs.length) return false
    const last = msgs[msgs.length - 1]
    const shellR = shell.getBoundingClientRect()
    const msgR = last.getBoundingClientRect()
    // Message is visible if it overlaps with the shell's rendered bounds.
    return msgR.top < shellR.bottom + 5 && msgR.bottom > shellR.top
  })
  expect(inViewport).toBe(true)
}

test('lands at bottom on arrival', async ({ page }) => {
  await setupMocks(page)
  await openDirectorSession(page)

  // All 80 messages should load (first poll: since=0).
  await expect(page.locator('.cv-message')).toHaveCount(80, { timeout: 10_000 })

  // Viewer should have auto-scrolled to the bottom.
  await assertLastMsgInShellViewport(page)

  // Jump button must not be visible when already stuck to bottom.
  await expect(page.getByTestId('cv-jump-to-latest')).not.toBeVisible()
})

test('user scroll up disables sticky', async ({ page }) => {
  const state = await setupMocks(page)
  await openDirectorSession(page)
  await expect(page.locator('.cv-message')).toHaveCount(80, { timeout: 10_000 })

  // Scroll up — this sets stuck=false and shows the jump button.
  await scrollShellToTop(page)

  // Inject a message so the next poll has something to deliver.
  injectMessage(state)

  // Wait for the new message to arrive via polling.
  await expect(page.locator('.cv-message')).toHaveCount(81, { timeout: VIEWER_POLL_MS * 4 })

  // Scroll position must NOT have jumped to the new message.
  expect(await isAtBottom(page)).toBe(false)

  // Jump button must be visible because sticky is off.
  await expect(page.getByTestId('cv-jump-to-latest')).toBeVisible()
})

test('jump-to-latest button restores sticky', async ({ page }) => {
  const state = await setupMocks(page)
  await openDirectorSession(page)
  await expect(page.locator('.cv-message')).toHaveCount(80, { timeout: 10_000 })

  // Set up the scrolled-up state with the jump button showing.
  await scrollShellToTop(page)
  injectMessage(state)
  await expect(page.getByTestId('cv-jump-to-latest')).toBeVisible({ timeout: VIEWER_POLL_MS * 4 })

  // Click jump-to-latest — should scroll to bottom and re-enable sticky.
  await page.getByTestId('cv-jump-to-latest').click()

  // Button should disappear and last message should be in the viewport.
  await expect(page.getByTestId('cv-jump-to-latest')).not.toBeVisible({ timeout: 3_000 })
  await assertLastMsgInShellViewport(page)

  // Inject another message — with sticky restored it must auto-scroll.
  injectMessage(state)
  await expect(page.locator('.cv-message')).toHaveCount(82, { timeout: VIEWER_POLL_MS * 4 })

  // Still at bottom: auto-scroll happened.
  expect(await isAtBottom(page)).toBe(true)
  await expect(page.getByTestId('cv-jump-to-latest')).not.toBeVisible()
})

test('sticky stays at bottom for new messages', async ({ page }) => {
  const state = await setupMocks(page)
  await openDirectorSession(page)
  await expect(page.locator('.cv-message')).toHaveCount(80, { timeout: 10_000 })

  // Confirm starting at bottom.
  expect(await isAtBottom(page)).toBe(true)

  // Inject a new message — sticky is on so it must auto-scroll.
  injectMessage(state)

  // Wait for the new message to appear.
  await expect(page.locator('.cv-message')).toHaveCount(81, { timeout: VIEWER_POLL_MS * 4 })

  // Viewer should have auto-scrolled to show the new message.
  expect(await isAtBottom(page)).toBe(true)
  await expect(page.getByTestId('cv-jump-to-latest')).not.toBeVisible()
  await assertLastMsgInShellViewport(page)
})

test('director messagesUrl keeps polling after an initially empty feed', async ({ page }) => {
  const state = await setupMocks(page, {
    sessionId: 'sess-empty',
    label: 'empty test',
    initialMessages: [],
  })

  await page.goto('/', { waitUntil: 'domcontentloaded' })
  const entry = page.getByText('empty test', { exact: true }).first()
  await expect(entry).toBeVisible({ timeout: 10_000 })
  await entry.click()

  await expect(page.locator('.cv-message')).toHaveCount(0)
  injectMessage(state)

  await expect(page.locator('.cv-message')).toHaveCount(1, { timeout: VIEWER_POLL_MS * 4 })
  await expect(page.getByText(/injected 1:/)).toBeVisible()
})
