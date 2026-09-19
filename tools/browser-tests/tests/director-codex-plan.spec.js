// Codex Director plan rendering (bd orcha-jwf5ju).
//
// The dashboard has exactly one Plan block (viewer.js PlanBlock) and one
// approve/reject banner (app.jsx, data-testid="director-plan-banner"), both
// built for claude-director's real ExitPlanMode tool_use/tool_result rows.
// The parent card (orcha-cqdjrj) made codex-director emit a Plan item as a
// Claude-shaped ExitPlanMode tool_call row (internal/conversation/codex_jsonl.go
// codexPlanToolCallPayload) and its resolutions as Claude-shaped tool_result
// rows (internal/directorsess/runtime.go buildSyntheticPlanResultPayload /
// buildSyntheticDeclinedPlanResultPayload) specifically so the existing
// PlanBlock/banner code needs no codex-specific branch — this spec proves
// that reuse actually renders correctly end to end, against mocked HTTP (no
// real backend, no real codex process).
//
// It also proves the one place codex genuinely differs from claude: codex
// additionally emits an ordinary assistant message whose body is the same
// plan wrapped in <proposed_plan>...</proposed_plan>. Without suppression
// (viewer.js isProposedPlanEcho) that text would render a second time,
// alongside the Plan block, as a plain assistant message.
//
// Pattern source: director-auq-dedup.spec.js / director-auq-multiselect-other.spec.js
// set up the same mocked route surface and stateful-phase messages endpoint.

const { test, expect } = require('@playwright/test')

async function baseMocks(page) {
  await page.route('**/api/status', route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      issues: { ready: [], inProgress: [], inReview: [], done: [] },
      stats: { ready: 0, inFlight: 0, maxActive: 0, completed: 0 },
    }),
  }))
  await page.route('**/api/usage', route => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify({ claude: null, codex: null }),
  }))
  await page.route('**/api/agents', route => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify([]),
  }))
  await page.route('**/api/director/configs', route => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify([]),
  }))
}

async function openDirectorSession(page, label) {
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  const entry = page.getByText(label, { exact: true }).first()
  await expect(entry).toBeVisible({ timeout: 10_000 })
  await entry.click()
}

// planToolCallRow mirrors codexPlanToolCallPayload's output shape exactly:
// a Claude-shaped assistant/tool_use envelope, not a bare codex payload.
function planToolCallRow(rowId, seq, ts, id, plan) {
  return {
    seq, rowId, type: 'tool_call', createdAt: ts,
    payload: { type: 'assistant', message: { content: [{ type: 'tool_use', id, name: 'ExitPlanMode', input: { plan } }] } },
  }
}

// planResultRow mirrors buildSyntheticPlanResultPayload /
// buildSyntheticDeclinedPlanResultPayload's output shape.
function planResultRow(rowId, seq, ts, id, declined) {
  return {
    seq, rowId, type: 'tool_result', createdAt: ts,
    payload: { type: 'user', message: { content: [{ type: 'tool_result', tool_use_id: id, content: declined ? 'Plan declined' : [] }] } },
  }
}

// proposedPlanEchoRow mirrors the raw codex response_item shape for the
// human-readable assistant echo of the same plan.
function proposedPlanEchoRow(rowId, seq, ts, plan) {
  return {
    seq, rowId, type: 'assistant', createdAt: ts,
    payload: { type: 'response_item', payload: { type: 'message', role: 'assistant', content: [{ type: 'output_text', text: `<proposed_plan>\n${plan}\n</proposed_plan>` }] } },
  }
}

function userRow(rowId, seq, ts, text) {
  return { seq, rowId, type: 'user', createdAt: ts, payload: text }
}

// ── Scenario 1: plan renders once, banner appears ───────────────────────────

test('codex plan renders in the Plan block exactly once, with the banner visible', async ({ page }) => {
  const SESSION_ID = 'sess-codex-plan-render'
  const LABEL = 'codex plan render test'
  const PLAN_ID = 'codex-plan-turn-1'
  const PLAN_MD = '# Add auth\n\n- Add login handler\n- Add session store'

  await baseMocks(page)
  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ sessions: [{ id: SESSION_ID, label: LABEL, status: 'active', planMode: true }] }),
    })
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: SESSION_ID, label: LABEL, status: 'attention', planMode: true, agentName: 'codex-director' }),
  }))

  const t0 = new Date(Date.now() - 60_000).toISOString()
  const t1 = new Date(Date.now() - 50_000).toISOString()
  const t2 = new Date(Date.now() - 40_000).toISOString()
  const messages = [
    userRow('dir-1', 1, t0, 'plan a login feature'),
    planToolCallRow('conv-1', 2, t1, PLAN_ID, PLAN_MD),
    proposedPlanEchoRow('conv-2', 3, t2, PLAN_MD),
  ]
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    const body = since === 0 ? messages : messages.filter(m => m.seq > since)
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ messages: body, total_count: messages.length, next_since: messages.length }),
    })
  })

  await openDirectorSession(page, LABEL)

  // Same Plan block component claude-director uses: header "Plan", status
  // "Plan proposed", markdown-formatted body (rendered as a list, not raw
  // "- " bullet text).
  const planBlock = page.locator('.cv-plan')
  await expect(planBlock).toBeVisible({ timeout: 10_000 })
  await expect(planBlock.getByText('Plan', { exact: true })).toBeVisible()
  await expect(planBlock.getByText('Plan proposed')).toBeVisible()
  await expect(planBlock.getByText('Add login handler')).toBeVisible()
  await expect(planBlock.locator('li')).toHaveCount(2)

  // The banner is visible and matches claude-director's chip/button layout.
  const banner = page.locator('[data-testid="director-plan-banner"]')
  await expect(banner).toBeVisible({ timeout: 10_000 })
  await expect(banner.getByText('Plan proposed')).toBeVisible()
  await expect(banner.getByRole('button', { name: 'Accept' })).toBeVisible()
  await expect(banner.getByRole('button', { name: 'Reject' })).toBeVisible()

  // AC2: the plan text appears exactly once — the raw <proposed_plan> echo
  // is suppressed, not rendered as a second assistant message. Scope the
  // count to direct children of the message list (one row per rendered
  // message/plan block) rather than page.getByText, which also matches the
  // ancestor row wrapping the same text and would over-count to 2.
  await expect(page.getByText('<proposed_plan>', { exact: false })).toHaveCount(0)
  const rowsWithPlanText = page.locator('.cv-message-list > *').filter({ hasText: 'Add login handler' })
  await expect(rowsWithPlanText).toHaveCount(1)
})

// ── Scenario 2: Accept posts the on-screen plan id and clears the banner ────

test('Accept posts the on-screen plan id to approve-plan and clears the banner once resolved', async ({ page }) => {
  const SESSION_ID = 'sess-codex-plan-accept'
  const LABEL = 'codex plan accept test'
  const PLAN_ID = 'codex-plan-turn-accept'
  const PLAN_MD = '# Add auth\n\n- Add login handler'

  await baseMocks(page)
  const state = { resolved: false }

  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ sessions: [{ id: SESSION_ID, label: LABEL, status: 'active', planMode: true }] }),
    })
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: SESSION_ID, label: LABEL, status: 'attention', planMode: !state.resolved, agentName: 'codex-director' }),
  }))

  const t0 = new Date(Date.now() - 60_000).toISOString()
  const t1 = new Date(Date.now() - 50_000).toISOString()
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    const all = [
      userRow('dir-1', 1, t0, 'plan a login feature'),
      planToolCallRow('conv-1', 2, t1, PLAN_ID, PLAN_MD),
    ]
    if (state.resolved) all.push(planResultRow('conv-2', 3, new Date().toISOString(), PLAN_ID, false))
    const body = since === 0 ? all : all.filter(m => m.seq > since)
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ messages: body, total_count: all.length, next_since: all.length }),
    })
  })

  let capturedBody = null
  await page.route(`**/api/director/sessions/${SESSION_ID}/approve-plan`, async route => {
    capturedBody = route.request().postDataJSON()
    state.resolved = true
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true }) })
  })

  await openDirectorSession(page, LABEL)

  const banner = page.locator('[data-testid="director-plan-banner"]')
  await expect(banner).toBeVisible({ timeout: 10_000 })

  await banner.getByRole('button', { name: 'Accept' }).click()

  expect(capturedBody).not.toBeNull()
  expect(capturedBody.decision).toBe('approve')
  expect(capturedBody.tool_use_id).toBe(PLAN_ID)

  await expect(banner, 'plan banner should disappear once the plan resolves').not.toBeVisible({ timeout: 10_000 })
})

// ── Scenario 3: Reject clears the banner, keeps plan mode, re-arms on replan ─

test('Reject clears the banner without leaving plan mode, and a new plan re-arms the banner', async ({ page }) => {
  const SESSION_ID = 'sess-codex-plan-reject'
  const LABEL = 'codex plan reject test'
  const PLAN1_ID = 'codex-plan-turn-1'
  const PLAN1_MD = '# Add auth\n\n- Add login handler'
  const PLAN2_ID = 'codex-plan-turn-2'
  const PLAN2_MD = '# Add auth (revised)\n\n- Add login handler\n- Add logout endpoint'

  await baseMocks(page)
  // phase 0: plan1 pending. phase 1: plan1 declined, no replacement yet
  // (session stays in plan mode). phase 2: plan2 proposed (re-arm).
  const state = { phase: 0 }

  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ sessions: [{ id: SESSION_ID, label: LABEL, status: 'active', planMode: true }] }),
    })
  })
  // planMode must stay true across every phase here — a reject must never
  // flip it, unlike approve.
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: SESSION_ID, label: LABEL, status: 'attention', planMode: true, agentName: 'codex-director' }),
  }))

  const t0 = new Date(Date.now() - 60_000).toISOString()
  const t1 = new Date(Date.now() - 50_000).toISOString()
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    let all = [
      userRow('dir-1', 1, t0, 'plan a login feature'),
      planToolCallRow('conv-1', 2, t1, PLAN1_ID, PLAN1_MD),
    ]
    if (state.phase >= 1) all.push(planResultRow('conv-2', 3, new Date().toISOString(), PLAN1_ID, true))
    if (state.phase >= 2) {
      all.push(userRow('dir-3', 4, new Date().toISOString(), 'also add logout'))
      all.push(planToolCallRow('conv-4', 5, new Date().toISOString(), PLAN2_ID, PLAN2_MD))
    }
    const body = since === 0 ? all : all.filter(m => m.seq > since)
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ messages: body, total_count: all.length, next_since: all.length }),
    })
  })

  let capturedBody = null
  await page.route(`**/api/director/sessions/${SESSION_ID}/approve-plan`, async route => {
    capturedBody = route.request().postDataJSON()
    state.phase = 1
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true }) })
  })

  await openDirectorSession(page, LABEL)

  const banner = page.locator('[data-testid="director-plan-banner"]')
  await expect(banner).toBeVisible({ timeout: 10_000 })

  await banner.getByRole('button', { name: 'Reject' }).click()

  expect(capturedBody).not.toBeNull()
  expect(capturedBody.decision).toBe('reject')
  expect(capturedBody.tool_use_id).toBe(PLAN1_ID)

  // Banner clears immediately (optimistic), and session planMode (mocked
  // as staying true throughout) never flips — checked through the page's own
  // fetch so the assertion goes through the same mocked route the app uses.
  await expect(banner, 'plan banner should disappear after Reject').not.toBeVisible({ timeout: 10_000 })
  {
    const body = await page.evaluate(async (id) => {
      const resp = await fetch(`/api/director/sessions/${id}`)
      return resp.json()
    }, SESSION_ID)
    expect(body.planMode, 'session must stay in plan mode after a reject').toBe(true)
  }

  // A revised prompt producing a second, different plan re-arms the banner
  // with the new plan's id and content — proving the reject path supports
  // iterating rather than dead-ending the session.
  state.phase = 2
  await expect(banner, 'banner should re-arm once a new plan is proposed').toBeVisible({ timeout: 10_000 })
  await expect(page.locator('.cv-plan').last().getByText('Add logout endpoint')).toBeVisible({ timeout: 10_000 })

  await banner.getByRole('button', { name: 'Accept' }).click()
  expect(capturedBody.tool_use_id).toBe(PLAN2_ID)
})

// ── Scenario 4: echo without a matching structured plan row stays visible ───
//
// review orcha-vrz5ge: suppression must be scoped to a matching ExitPlanMode
// row, not applied to every <proposed_plan> echo unconditionally. If the
// structured Plan row is missing or malformed (partial/malformed conversation
// load), the echo is the only visible plan content and must not be hidden.

test('a proposed_plan echo with no matching plan row is not suppressed', async ({ page }) => {
  const SESSION_ID = 'sess-codex-plan-orphan-echo'
  const LABEL = 'codex plan orphan echo test'
  const PLAN_MD = '# Add auth\n\n- Add login handler'

  await baseMocks(page)
  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ sessions: [{ id: SESSION_ID, label: LABEL, status: 'active', planMode: true }] }),
    })
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: SESSION_ID, label: LABEL, status: 'attention', planMode: true, agentName: 'codex-director' }),
  }))

  const t0 = new Date(Date.now() - 60_000).toISOString()
  const t1 = new Date(Date.now() - 50_000).toISOString()
  // No planToolCallRow here — only the raw echo, simulating a structured
  // Plan row that failed to normalize or hasn't arrived yet.
  const messages = [
    userRow('dir-1', 1, t0, 'plan a login feature'),
    proposedPlanEchoRow('conv-2', 2, t1, PLAN_MD),
  ]
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    const body = since === 0 ? messages : messages.filter(m => m.seq > since)
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ messages: body, total_count: messages.length, next_since: messages.length }),
    })
  })

  await openDirectorSession(page, LABEL)

  // No Plan block (no structured row), and the banner never appears — but the
  // echo text remains visible since it is the only plan content available.
  await expect(page.locator('.cv-plan')).toHaveCount(0)
  await expect(page.locator('[data-testid="director-plan-banner"]')).not.toBeVisible()
  await expect(page.getByText('Add login handler')).toBeVisible({ timeout: 10_000 })
})

// ── Scenario 5: an orphan echo is not suppressed by an older same-text plan ─
//
// review orcha-vrz5ge (round 2): the fallback fix matched an echo against
// every ExitPlanMode plan row in the whole conversation, not one scoped to
// the same turn. A resolved earlier-turn plan with identical markdown must
// not suppress a later turn's orphan echo whose own structured row is
// missing or malformed.

test('an orphan echo is not suppressed by an older same-text plan from a prior turn', async ({ page }) => {
  const SESSION_ID = 'sess-codex-plan-stale-match'
  const LABEL = 'codex plan stale match test'
  const PLAN1_ID = 'codex-plan-turn-1'
  const PLAN_MD = '# Add auth\n\n- Add login handler'

  await baseMocks(page)
  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ sessions: [{ id: SESSION_ID, label: LABEL, status: 'active', planMode: true }] }),
    })
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: SESSION_ID, label: LABEL, status: 'attention', planMode: true, agentName: 'codex-director' }),
  }))

  const t0 = new Date(Date.now() - 90_000).toISOString()
  const t1 = new Date(Date.now() - 80_000).toISOString()
  const t2 = new Date(Date.now() - 70_000).toISOString()
  const t3 = new Date(Date.now() - 60_000).toISOString()
  const t4 = new Date(Date.now() - 50_000).toISOString()
  // Turn 1: a real plan is proposed and then approved (resolved, prior turn).
  // Turn 2: a new user prompt produces only the raw echo with the *same*
  // markdown as turn 1's plan — its own structured row is missing/malformed.
  // A whole-conversation text match would wrongly suppress this echo because
  // turn 1's plan text still matches; a turn-scoped match must not.
  const messages = [
    userRow('dir-1', 1, t0, 'plan a login feature'),
    planToolCallRow('conv-1', 2, t1, PLAN1_ID, PLAN_MD),
    planResultRow('conv-2', 3, t2, PLAN1_ID, false),
    userRow('dir-3', 4, t3, 'do it again the same way'),
    proposedPlanEchoRow('conv-4', 5, t4, PLAN_MD),
  ]
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    const body = since === 0 ? messages : messages.filter(m => m.seq > since)
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ messages: body, total_count: messages.length, next_since: messages.length }),
    })
  })

  await openDirectorSession(page, LABEL)

  // Only one Plan block (turn 1's, already resolved) — turn 2 has no
  // structured row, so its echo must remain visible as its own row, not be
  // silently dropped by the stale text match.
  await expect(page.locator('.cv-plan')).toHaveCount(1)
  const rowsWithPlanText = page.locator('.cv-message-list > *').filter({ hasText: 'Add login handler' })
  await expect(rowsWithPlanText).toHaveCount(2)
})

// ── Scenario 6: same-turn echo arriving before the structured plan row ──────
//
// review orcha-vrz5ge (round 3): the director messages endpoint sorts the
// combined event stream by timestamp, so within one turn a codex
// proposed_plan echo can legitimately arrive before the Plan item_completed
// event that becomes the ExitPlanMode tool_call row. The prior fix only
// added a plan text to the turn's known-plans set when the tool_call row was
// seen before the echo, so this ordering still rendered the plan twice.

test('a same-turn echo that arrives before its structured plan row is still suppressed', async ({ page }) => {
  const SESSION_ID = 'sess-codex-plan-echo-first'
  const LABEL = 'codex plan echo-first order test'
  const PLAN_ID = 'codex-plan-turn-1'
  const PLAN_MD = '# Add auth\n\n- Add login handler'

  await baseMocks(page)
  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ sessions: [{ id: SESSION_ID, label: LABEL, status: 'active', planMode: true }] }),
    })
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: SESSION_ID, label: LABEL, status: 'attention', planMode: true, agentName: 'codex-director' }),
  }))

  const t0 = new Date(Date.now() - 60_000).toISOString()
  const t1 = new Date(Date.now() - 50_000).toISOString()
  const t2 = new Date(Date.now() - 40_000).toISOString()
  // Same turn as usual, but the echo's seq/timestamp comes BEFORE the
  // structured ExitPlanMode tool_call row — a valid ordering per the merged,
  // timestamp-sorted event stream.
  const messages = [
    userRow('dir-1', 1, t0, 'plan a login feature'),
    proposedPlanEchoRow('conv-1', 2, t1, PLAN_MD),
    planToolCallRow('conv-2', 3, t2, PLAN_ID, PLAN_MD),
  ]
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const url = new URL(route.request().url())
    const since = Number(url.searchParams.get('since') || 0)
    const body = since === 0 ? messages : messages.filter(m => m.seq > since)
    await route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ messages: body, total_count: messages.length, next_since: messages.length }),
    })
  })

  await openDirectorSession(page, LABEL)

  await expect(page.locator('.cv-plan')).toHaveCount(1)
  await expect(page.getByText('<proposed_plan>', { exact: false })).toHaveCount(0)
  const rowsWithPlanText = page.locator('.cv-message-list > *').filter({ hasText: 'Add login handler' })
  await expect(rowsWithPlanText).toHaveCount(1)
})
