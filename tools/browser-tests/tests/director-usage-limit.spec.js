// Director usage-limit banner and Continue button (bdd orcha-bbtj4z, feature
// orcha-vi3kzu). All routes the feature uses are mocked, so no credentials,
// agent process or real quota is needed.
//
// Usage is polled every 120s (USAGE_REFRESH_MS in app.jsx). The tests move
// Playwright's clock past that interval instead of waiting.
//
// Continue is also enabled before usage has loaded, so a bare "is enabled"
// check could pass too early. Each such check first waits for proof that the
// mocked usage was applied: the usage chip, or a disabled button at 100%.

const { test, expect } = require('@playwright/test')

const SESSION_ID = 'sess-usage-limit'
const LABEL = 'usage limit test'
const USAGE_POLL_MS = 121_000
const SESSION_POLL_MS = 2_100

const MESSAGES = {
  codex: 'You hit your usage limit. Try again at 9:05 PM.',
  claude: 'You hit your limit, resets 3:30pm (UTC)',
}
const PROVIDER_NAMES = { codex: 'Codex', claude: 'Claude' }

const limit = (provider, id = '101') => ({ id, provider, message: MESSAGES[provider] })
const windows = (fiveHour, sevenDay) => ({ fiveHour, sevenDay })

const json = (body, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) })

// baseMocks serves every route from the returned state, so a test changes what
// the next poll sees by assigning to it.
async function baseMocks(page, { provider = 'codex', session = {}, usage = {} } = {}) {
  const state = {
    session: {
      id: SESSION_ID, label: LABEL, status: 'active', windowStatus: 'attention',
      planMode: false, agentName: `${provider}-director`, usageLimit: limit(provider), ...session,
    },
    usage: { claude: null, codex: null, ...usage },
    usageStatus: 200,
    sessionPolls: 0,
    posts: [],
    // respondToPost returns the fulfil options for one POST to /messages.
    respondToPost: async () => json({ ok: true }),
  }
  await page.clock.install()
  await page.route('**/api/status', route => route.fulfill(json({
    issues: { ready: [], inProgress: [], inReview: [], done: [] },
    stats: { ready: 0, inFlight: 0, maxActive: 0, completed: 0 },
  })))
  await page.route('**/api/usage', route => route.fulfill(
    state.usageStatus === 200 ? json(state.usage) : json({ error: 'usage unavailable' }, state.usageStatus)))
  await page.route('**/api/agents', route => route.fulfill(json([])))
  await page.route('**/api/director/configs', route => route.fulfill(json([])))
  await page.route('**/api/director/sessions', route => route.fulfill(json({ sessions: [state.session] })))
  await page.route(`**/api/director/sessions/${SESSION_ID}`, async route => {
    await route.fulfill(json(state.session))
    state.sessionPolls++
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, async route => {
    if (route.request().method() === 'POST') {
      state.posts.push(route.request().postDataJSON())
      return route.fulfill(await state.respondToPost())
    }
    return route.fulfill(json({ messages: [], total_count: 0, next_since: 0 }))
  })
  return state
}

async function openDirectorSession(page) {
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  const entry = page.getByText(LABEL, { exact: true }).first()
  await expect(entry).toBeVisible({ timeout: 10_000 })
  await entry.click()
}

const bannerOf = page => page.getByTestId('director-usage-limit-banner')
const continueOf = page => page.getByTestId('director-usage-limit-continue')
const composerOf = page => page.getByPlaceholder('Message director…')

// pollSession lets the page fetch the session at least twice more. The second
// fetch starts after the first response arrived, so the first one is applied.
async function pollSession(page, state) {
  for (let i = 0; i < 2; i++) {
    const before = state.sessionPolls
    await page.clock.fastForward(SESSION_POLL_MS)
    await expect.poll(() => state.sessionPolls).toBeGreaterThan(before)
  }
}

// ── Banner content ──────────────────────────────────────────────────────────

for (const provider of ['codex', 'claude']) {
  test(`${provider} session shows the banner with the provider name and message`, async ({ page }) => {
    await baseMocks(page, { provider })
    await openDirectorSession(page)

    await expect(bannerOf(page)).toBeVisible()
    await expect(bannerOf(page)).toContainText(`${PROVIDER_NAMES[provider]} usage limit reached`)
    await expect(bannerOf(page)).toContainText(MESSAGES[provider])
    await expect(continueOf(page)).toHaveText('Continue')
  })
}

test('a session without usageLimit shows no banner', async ({ page }) => {
  const state = await baseMocks(page, { session: { usageLimit: undefined } })
  await openDirectorSession(page)

  // The agent name comes from the single-session response, so it is loaded.
  await expect(page.getByText('codex-director', { exact: true })).toBeVisible()
  await pollSession(page, state)
  await expect(bannerOf(page)).toHaveCount(0)
})

// ── Quota gating ────────────────────────────────────────────────────────────

for (const [name, atLimit, below] of [
  ['fiveHour', windows(100, 40), windows(99, 40)],
  ['sevenDay', windows(40, 100), windows(40, 99)],
]) {
  for (const provider of ['codex', 'claude']) {
    test(`${provider} Continue enables without a reload once ${name} drops below 100`, async ({ page }) => {
      const state = await baseMocks(page, { provider, usage: { [provider]: atLimit } })
      await openDirectorSession(page)
      await expect(continueOf(page)).toBeDisabled()
      await page.evaluate(() => { window.__notReloaded = true })

      state.usage = { ...state.usage, [provider]: below }
      await page.clock.fastForward(USAGE_POLL_MS)

      await expect(continueOf(page)).toBeEnabled()
      expect(await page.evaluate(() => window.__notReloaded)).toBe(true)
    })
  }
}

for (const [provider, other] of [['claude', 'codex'], ['codex', 'claude']]) {
  test(`${other} at 100% does not disable Continue on a ${provider} session`, async ({ page }) => {
    await baseMocks(page, { provider, usage: { [provider]: windows(10, 20), [other]: windows(100, 100) } })
    await openDirectorSession(page)

    await expect(page.getByText(new RegExp(`${PROVIDER_NAMES[other]}\\s+100%\\s*/\\s*100%`)).first()).toBeVisible()
    await expect(continueOf(page)).toBeEnabled()
  })
}

for (const [name, available] of [
  ['the provider usage is null', { usage: { codex: null, claude: windows(10, 20) } }],
  ['/api/usage returns an error', { usageStatus: 500 }],
  ['fiveHour is null and sevenDay is below 100', { usage: { codex: windows(null, 99), claude: null } }],
]) {
  test(`Continue is enabled when ${name}`, async ({ page }) => {
    const usedUp = { usageStatus: 200, usage: { codex: windows(100, 100), claude: null } }
    const state = Object.assign(await baseMocks(page), available)
    await openDirectorSession(page)
    await expect(continueOf(page)).toBeEnabled()

    // Pass through 100% so the last check can only pass on an applied poll.
    Object.assign(state, usedUp)
    await page.clock.fastForward(USAGE_POLL_MS)
    await expect(continueOf(page)).toBeDisabled()

    Object.assign(state, available)
    await page.clock.fastForward(USAGE_POLL_MS)
    await expect(continueOf(page)).toBeEnabled()
  })
}

// ── Sending ─────────────────────────────────────────────────────────────────

for (const planMode of [true, false]) {
  for (const [clickName, doubleClick] of [
    ['a double click', button => button.dblclick()],
    // Both clicks land before React re-renders the button as disabled.
    ['two clicks in one task', button => button.evaluate(el => { el.click(); el.click() })],
  ]) {
    test(`${clickName} sends one "go on" with plan mode ${planMode} and keeps the draft`, async ({ page }) => {
      // Start in the other mode: the POST must carry the current one.
      const state = await baseMocks(page, { session: { planMode: !planMode } })
      let release
      const held = new Promise(resolve => { release = resolve })
      state.respondToPost = async () => { await held; return json({ ok: true }) }
      await openDirectorSession(page)
      const planSwitch = page.getByTestId('director-plan-mode-switch')
      await expect(continueOf(page)).toBeEnabled()
      await expect(planSwitch).toHaveAttribute('aria-pressed', String(!planMode))
      state.session = { ...state.session, planMode }
      await pollSession(page, state)
      await expect(planSwitch).toHaveAttribute('aria-pressed', String(planMode))
      await composerOf(page).fill('my unsent draft')

      await doubleClick(continueOf(page))

      await expect.poll(() => state.posts.length).toBe(1)
      await expect(continueOf(page)).toBeDisabled()
      release()
      await expect(bannerOf(page)).toHaveCount(0)
      await pollSession(page, state)
      expect(state.posts).toEqual([{ text: 'go on', plan_mode: planMode }])
      await expect(composerOf(page)).toHaveValue('my unsent draft')
    })
  }
}

test('the banner stays hidden for the same id after Continue and returns for a new id', async ({ page }) => {
  const state = await baseMocks(page)
  await openDirectorSession(page)
  await continueOf(page).click()
  await expect(bannerOf(page)).toHaveCount(0)

  // Polls still report the old failure until the transcript moves on.
  await pollSession(page, state)
  await expect(bannerOf(page)).toHaveCount(0)

  state.session = { ...state.session, usageLimit: limit('codex', '102') }
  await pollSession(page, state)
  await expect(bannerOf(page)).toBeVisible()
  await expect(continueOf(page)).toBeEnabled()
})

test('a failed Continue shows the error, keeps the banner and can be retried', async ({ page }) => {
  const state = await baseMocks(page)
  state.respondToPost = async () => json({ error: 'director window is gone' }, 500)
  await openDirectorSession(page)
  await continueOf(page).click()

  await expect(bannerOf(page)).toContainText('director window is gone')
  await pollSession(page, state)
  await expect(bannerOf(page)).toBeVisible()
  await expect(continueOf(page)).toBeEnabled()

  state.respondToPost = async () => json({ ok: true })
  await continueOf(page).click()
  await expect(bannerOf(page)).toHaveCount(0)
  expect(state.posts).toHaveLength(2)
})

test('Continue is disabled while a TUI prompt is waiting', async ({ page }) => {
  const pendingPrompt = {
    id: 'prompt-1', question: 'What do you want to do?', kind: 'select',
    options: [{ key: '1', label: 'Stop and wait', active: true }, { key: '2', label: 'Upgrade' }],
  }
  const state = await baseMocks(page, { provider: 'claude', session: { pendingPrompt } })
  await openDirectorSession(page)
  await expect(page.getByTestId('prompt-banner')).toBeVisible()
  await expect(continueOf(page)).toBeDisabled()

  state.session = { ...state.session, pendingPrompt: undefined }
  await pollSession(page, state)
  await expect(continueOf(page)).toBeEnabled()
})

// ── Mobile ──────────────────────────────────────────────────────────────────

test('the banner and Continue are visible and clickable on mobile', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  const state = await baseMocks(page)
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  await page.getByTestId('mobile-nav-toggle').click()
  await page.getByTestId(`mobile-director-session-${SESSION_ID}`).click()

  await expect(bannerOf(page)).toBeInViewport({ ratio: 1 })
  await expect(continueOf(page)).toBeInViewport({ ratio: 1 })
  // The floating mobile controls must not cover any part of the content.
  const contents = [
    bannerOf(page).getByText('Codex usage limit reached'),
    bannerOf(page).getByText(MESSAGES.codex),
    continueOf(page),
  ]
  for (const id of ['mobile-director-nav-toggle', 'mobile-director-status', 'mobile-director-overflow']) {
    await expect(page.getByTestId(id)).toBeVisible()
    const control = await page.getByTestId(id).boundingBox()
    for (const content of contents) {
      const box = await content.boundingBox()
      const overlaps = box.x < control.x + control.width && control.x < box.x + box.width
        && box.y < control.y + control.height && control.y < box.y + box.height
      expect(overlaps, `${id} covers ${content}`).toBe(false)
    }
  }

  await continueOf(page).click()
  await expect(bannerOf(page)).toHaveCount(0)
  expect(state.posts).toHaveLength(1)
})
