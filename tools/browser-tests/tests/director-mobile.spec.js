// Focused coverage for the mobile Director conversation chrome. All routes
// are mocked so this runs against any already-running dashboard server.
const { test, expect } = require('@playwright/test')

const SESSION_ID = 'mobile-director'

function rows() {
  return Array.from({ length: 24 }, (_, i) => ({
    seq: i + 1, rowId: `row-${i + 1}`, type: i % 2 ? 'assistant' : 'user',
    createdAt: new Date(Date.now() - (24 - i) * 1000).toISOString(),
    payload: { type: i % 2 ? 'assistant' : 'user', message: { role: i % 2 ? 'assistant' : 'user', content: `message ${i + 1}` } },
  }))
}

async function setup(page, { working = false, status = 'active', pendingPrompt = null } = {}) {
  const state = { working, interrupts: [], messagePosts: 0, failNextMessage: false }
  const session = { id: SESSION_ID, label: 'Mobile conversation', status, planMode: false, agentName: '', windowStatus: 'idle', pendingPrompt }
  state.session = session
  await page.route('**/api/**', async route => {
    const request = route.request()
    const path = new URL(request.url()).pathname
    if (path === `/api/director/sessions/${SESSION_ID}/interrupt`) {
      state.interrupts.push({ method: request.method(), body: request.postData() });
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true }) })
    }
    const bodies = {
      '/api/status': { stats: { ready: 0, inFlight: 0, maxActive: 1, completed: 0 }, issues: { ready: [], inProgress: [], inReview: [], done: [] } },
      '/api/agents': [{ id: 'attention-agent', status: 'attention' }],
      '/api/usage': { claude: null, codex: null }, '/api/version': { version: 'test' }, '/api/config': {},
      '/api/director/configs': { configs: [] },
      '/api/director/sessions': { sessions: [session, { id: 'other', label: 'Needs input', status: 'attention', windowStatus: 'attention' }] },
      [`/api/director/sessions/${SESSION_ID}`]: session,
    }
    if (path === `/api/director/sessions/${SESSION_ID}/messages` && request.method() === 'POST') {
      state.messagePosts++
      if (state.failNextMessage) {
        state.failNextMessage = false
        return route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'send failed' }) })
      }
      return route.fulfill({ status: 200, contentType: 'application/json', body: '{}' })
    }
    if (path === `/api/director/sessions/${SESSION_ID}/messages`) {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ messages: rows(), total_count: 24, working: { active: state.working, elapsedSeconds: 3 } }) })
    }
    return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(bodies[path] || {}) })
  })
  await page.setViewportSize({ width: 768, height: 640 })
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  await page.getByTestId('mobile-nav-toggle').click()
  await page.getByTestId(`mobile-director-session-${SESSION_ID}`).click()
  await expect(page.locator('.cv-message').first()).toBeVisible()
  return state
}

test('an active but non-working mobile session is idle and has no Stop action', async ({ page }) => {
  await setup(page)
  await expect(page.getByTestId('mobile-director-status')).toContainText('idle')
  await page.getByTestId('mobile-director-status').click()
  await expect(page.getByTestId('mobile-director-stop')).toHaveCount(0)
  await expect(page.getByTestId('mobile-attention-badge')).toHaveText('2')
})

test('mobile thinking controls interrupt once and closes Stop on idle and attention transitions', async ({ page }) => {
  const state = await setup(page, { working: true })
  await expect(page.getByTestId('mobile-director-status')).toContainText('thinking')
  await page.getByTestId('mobile-director-status').click()
  await page.getByTestId('mobile-director-stop').dblclick()
  await expect.poll(() => state.interrupts.length).toBe(1)
  expect(state.interrupts).toEqual([{ method: 'POST', body: null }])

  await page.getByTestId('mobile-director-status').click()
  await expect(page.getByTestId('mobile-director-stop')).toBeVisible()
  state.working = false
  await expect(page.getByTestId('mobile-director-status')).toContainText('idle', { timeout: 4_000 })
  await expect(page.getByTestId('mobile-director-stop')).toHaveCount(0)

  state.session.status = 'attention'
  state.session.windowStatus = 'attention'
  await expect(page.getByTestId('mobile-director-status')).toContainText('awaiting input', { timeout: 4_000 })
  await expect(page.getByTestId('mobile-director-stop')).toHaveCount(0)
})

test('mobile controls restore on scroll-up, idle, and attention while composer sends and restores failures', async ({ page }) => {
  const state = await setup(page, { working: true })

  // The viewer follows the latest message on arrival. Start above that
  // position and let the initial scroll settle, then scroll farther down so
  // this actually exercises the fade direction rather than assigning a
  // smaller scrollTop from the initial bottom position.
  const scrollPositions = await page.evaluate(() => {
    const shell = document.querySelector('.cv-shell')
    const maxTop = shell.scrollHeight - shell.clientHeight
    const startTop = Math.floor(maxTop / 3)
    const downTop = Math.min(maxTop, startTop + 80)
    shell.scrollTop = startTop
    shell.dispatchEvent(new Event('scroll', { bubbles: true }))
    return { startTop, downTop }
  })
  expect(scrollPositions.downTop).toBeGreaterThan(scrollPositions.startTop)
  await page.waitForTimeout(650)
  await expect.poll(() => page.getByTestId('mobile-director-status').evaluate(el => getComputedStyle(el.parentElement).opacity)).toBe('1')

  async function scrollTo(top) {
    await page.evaluate(top => {
      const shell = document.querySelector('.cv-shell')
      shell.scrollTop = top
      shell.dispatchEvent(new Event('scroll', { bubbles: true }))
    }, top)
  }

  await scrollTo(scrollPositions.downTop)
  await expect.poll(() => page.getByTestId('mobile-director-status').evaluate(el => getComputedStyle(el.parentElement).opacity)).toBe('0.4')
  await scrollTo(scrollPositions.startTop)
  await expect.poll(() => page.getByTestId('mobile-director-status').evaluate(el => getComputedStyle(el.parentElement).opacity)).toBe('1')

  await scrollTo(scrollPositions.startTop)
  await scrollTo(scrollPositions.downTop)
  await expect.poll(() => page.getByTestId('mobile-director-status').evaluate(el => getComputedStyle(el.parentElement).opacity)).toBe('0.4')
  state.session.status = 'attention'
  state.session.windowStatus = 'attention'
  await expect(page.getByTestId('mobile-director-status')).toContainText('awaiting input', { timeout: 4_000 })
  await expect.poll(() => page.getByTestId('mobile-director-status').evaluate(el => getComputedStyle(el.parentElement).opacity)).toBe('1')

  const composer = page.locator('textarea[placeholder="Message director…"]')
  await expect(composer).toHaveCSS('font-size', '14px')
  await composer.fill('one\ntwo\nthree\nfour\nfive\nsix')
  await expect(composer).toHaveJSProperty('value', 'one\ntwo\nthree\nfour\nfive\nsix')
  expect(await composer.evaluate(el => ({ height: parseFloat(el.style.height), overflow: el.style.overflowY }))).toEqual({ height: 105, overflow: 'auto' })

  await composer.fill('send succeeds')
  await composer.press('Enter')
  await expect.poll(() => state.messagePosts).toBe(1)
  await expect(composer).toHaveValue('')
  // The default session fixture is in plan mode, so the optimistic row also
  // includes its existing Plan Mode prefix.
  await expect(page.getByText('send succeeds')).toBeVisible()

  state.failNextMessage = true
  await composer.fill('send fails')
  await composer.press('Enter')
  await expect.poll(() => state.messagePosts).toBe(2)
  await expect(composer).toHaveValue('send fails')
  await expect(page.getByText('send failed', { exact: true })).toBeVisible()

  await page.getByTestId('mobile-director-overflow').click()
  await expect(page.getByTestId('mobile-director-overflow-menu')).toContainText('show reasoning')
})

test('mobile Director exposes prompt-banner actions and replaces the composer when a session ends', async ({ page }) => {
  const state = await setup(page, {
    pendingPrompt: {
      id: 'permission-1', question: 'May the Director continue?',
      options: [{ key: 'allow', label: 'Allow' }, { key: 'deny', label: 'Deny' }],
    },
  })
  const banner = page.getByTestId('prompt-banner')
  await expect(banner).toBeVisible()
  await expect(banner.getByRole('button', { name: 'Allow' })).toBeVisible()
  await expect(banner.getByRole('button', { name: 'Deny' })).toBeVisible()

  // Session metadata is polled independently of the conversation, so this
  // also guards the mobile lifecycle transition after an asynchronous end.
  state.session.status = 'closed'
  await expect(page.getByText('Session ended', { exact: true })).toBeVisible({ timeout: 4_000 })
  await expect(page.locator('textarea[placeholder="Message director…"]')).toHaveCount(0)
})
