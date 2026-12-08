// Draft plans in the Director chat (bdd orcha-hit4al).
//
// While Claude writes its plan file, the PreToolUse hook stores a live preview
// as an ExitPlanMode tool_call with an orcha-draft-* id. The submitted plan gets
// its own row (orcha-synth-*, later rewritten to toolu_*), and no tool_result
// ever references the draft. The viewer used to render both rows, so the chat
// showed the same plan twice, both "Plan proposed".
//
// Each test feeds the viewer a series of server snapshots through mocked
// routes. `serve` takes the rows in timeline order and numbers them, as the
// director API recomputes `seq` on every request; `rowId` stays stable.

const { test, expect } = require('@playwright/test')

const SESSION_ID = 'sess-plan-draft'
const LABEL = 'plan draft test'
const POLL_TIMEOUT = 8_000

const USER = { rowId: 'dir-1', type: 'user', payload: 'plan a login feature' }

function planRow(rowId, id, plan) {
  return {
    rowId, type: 'tool_call',
    payload: { type: 'assistant', message: { content: [{ type: 'tool_use', id, name: 'ExitPlanMode', input: { plan } }] } },
  }
}

function resultRow(rowId, id, declined) {
  return {
    rowId, type: 'tool_result',
    payload: { type: 'user', message: { content: [{ type: 'tool_result', tool_use_id: id, is_error: declined, content: declined ? 'rejected' : 'approved' }] } },
  }
}

const V1_DRAFT = planRow('conv-1', 'orcha-draft-v1', 'first plan, draft text')
const V1_SYNTH = planRow('conv-2', 'orcha-synth-v1', 'first plan, final text')
const V1_REAL = planRow('conv-2', 'toolu_v1', 'first plan, final text')
const V1_APPROVED = resultRow('conv-3', 'toolu_v1', false)
const V1_DECLINED = resultRow('conv-3', 'toolu_v1', true)
const V2_DRAFT = planRow('conv-4', 'orcha-draft-v2', 'second plan, draft text')
const V2_REAL = planRow('conv-5', 'toolu_v2', 'second plan, final text')

async function mockDirector(page) {
  const json = body => route => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) })
  const session = { id: SESSION_ID, label: LABEL, status: 'active', planMode: true, agentName: '' }
  const state = { rows: [], decisions: [] }

  await page.route('**/api/status', json({
    issues: { ready: [], inProgress: [], inReview: [], done: [] },
    stats: { ready: 0, inFlight: 0, maxActive: 0, completed: 0 },
  }))
  await page.route('**/api/usage', json({ claude: null, codex: null }))
  await page.route('**/api/agents', json([]))
  await page.route('**/api/director/configs', json([]))
  await page.route('**/api/director/sessions', json({ sessions: [session] }))
  await page.route(`**/api/director/sessions/${SESSION_ID}`, json(session))
  await page.route(`**/api/director/sessions/${SESSION_ID}/approve-plan`, route => {
    state.decisions.push(route.request().postDataJSON())
    return json({})(route)
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, route => {
    const since = Number(new URL(route.request().url()).searchParams.get('since') || 0)
    const messages = state.rows.filter(m => m.seq > since)
    return json({ messages, total_count: state.rows.length, next_since: state.rows.length })(route)
  })

  const serve = (...rows) => {
    const t0 = Date.now() - 60_000
    state.rows = [USER, ...rows].map((row, i) => ({ ...row, seq: i + 1, createdAt: new Date(t0 + i * 1000).toISOString() }))
  }
  // serveToOpenTab resolves once the open tab has polled the new snapshot in
  // full, so "nothing changed" assertions cannot pass on the previous one.
  const serveToOpenTab = async (...rows) => {
    serve(...rows)
    // Two full (since=0) refreshes: the first may have been in flight already.
    for (let i = 0; i < 2; i++) {
      await page.waitForResponse(r => {
        const url = new URL(r.url())
        return url.pathname.endsWith(`/${SESSION_ID}/messages`) && !url.searchParams.has('since')
      }, { timeout: POLL_TIMEOUT })
    }
  }
  return { state, serve, serveToOpenTab }
}

async function openSession(page) {
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  const entry = page.getByText(LABEL, { exact: true }).first()
  await expect(entry).toBeVisible({ timeout: 10_000 })
  await entry.click()
  await expect(page.locator('.cv-message').first()).toBeVisible({ timeout: 10_000 })
}

// expectPlans asserts the complete, ordered list of Plan blocks as
// [status, body text] pairs.
async function expectPlans(page, ...plans) {
  await expect(page.locator('.cv-plan__status')).toHaveText(plans.map(p => p[0]), { timeout: POLL_TIMEOUT })
  await expect(page.locator('.cv-plan__body')).toHaveText(plans.map(p => p[1]))
}

const banner = page => page.locator('[data-testid="director-plan-banner"]')

test('draft, submit, approve: one Plan block at every step, live and after reload', async ({ page }) => {
  const { state, serve, serveToOpenTab } = await mockDirector(page)
  serve(V1_DRAFT)
  await openSession(page)
  await expectPlans(page, ['Plan draft', 'first plan, draft text'])
  await expect(banner(page)).toHaveCount(0)

  await serveToOpenTab(V1_DRAFT, V1_SYNTH)
  await expectPlans(page, ['Plan proposed', 'first plan, final text'])
  await serveToOpenTab(V1_DRAFT, V1_REAL)
  await expectPlans(page, ['Plan proposed', 'first plan, final text'])

  await openSession(page)
  await expectPlans(page, ['Plan proposed', 'first plan, final text'])
  await banner(page).getByRole('button', { name: 'Accept' }).click()
  await expect.poll(() => state.decisions).toEqual([{ decision: 'approve', tool_use_id: 'toolu_v1' }])

  await serveToOpenTab(V1_DRAFT, V1_REAL, V1_APPROVED)
  await expectPlans(page, ['Plan approved', 'first plan, final text'])
  await openSession(page)
  await expectPlans(page, ['Plan approved', 'first plan, final text'])
})

test('a draft with the same text as the submitted plan is hidden', async ({ page }) => {
  const { serve } = await mockDirector(page)
  serve(planRow('conv-1', 'orcha-draft-v1', 'same text'), planRow('conv-2', 'toolu_v1', 'same text'))
  await openSession(page)
  await expectPlans(page, ['Plan proposed', 'same text'])
})

test('a draft that arrives after its submitted plan stays hidden, and the next draft still appears', async ({ page }) => {
  const { state, serve, serveToOpenTab } = await mockDirector(page)
  serve(V1_REAL)
  await openSession(page)
  await expectPlans(page, ['Plan proposed', 'first plan, final text'])

  await serveToOpenTab(V1_REAL, V1_DRAFT)
  await expectPlans(page, ['Plan proposed', 'first plan, final text'])
  await banner(page).getByRole('button', { name: 'Reject' }).click()
  await expect.poll(() => state.decisions).toEqual([{ decision: 'reject', tool_use_id: 'toolu_v1' }])

  await serveToOpenTab(V1_REAL, V1_DRAFT, V1_DECLINED)
  await expectPlans(page, ['Plan declined', 'first plan, final text'])

  await serveToOpenTab(V1_REAL, V1_DRAFT, V1_DECLINED, V2_DRAFT)
  await expectPlans(page, ['Plan declined', 'first plan, final text'], ['Plan draft', 'second plan, draft text'])
})

test('rejected plan, then a new draft and plan: one block per plan', async ({ page }) => {
  const { serve, serveToOpenTab } = await mockDirector(page)
  const round1 = [V1_DRAFT, V1_REAL, V1_DECLINED]
  serve(...round1)
  await openSession(page)
  await expectPlans(page, ['Plan declined', 'first plan, final text'])

  await serveToOpenTab(...round1, V2_DRAFT)
  await expectPlans(page, ['Plan declined', 'first plan, final text'], ['Plan draft', 'second plan, draft text'])
  await expect(banner(page)).toHaveCount(0)

  await serveToOpenTab(...round1, V2_DRAFT, V2_REAL)
  const final = [['Plan declined', 'first plan, final text'], ['Plan proposed', 'second plan, final text']]
  await expectPlans(page, ...final)
  await expect(banner(page)).toBeVisible()
  await openSession(page)
  await expectPlans(page, ...final)
})

test('a rejection that reaches the open tab after the next draft reveals that draft', async ({ page }) => {
  const { serve, serveToOpenTab } = await mockDirector(page)
  serve(V1_DRAFT, V1_REAL)
  await openSession(page)
  await serveToOpenTab(V1_DRAFT, V1_REAL, V2_DRAFT)
  await expectPlans(page, ['Plan proposed', 'first plan, final text'])

  // The result sorts before the draft, but the tab appends it after the draft.
  await serveToOpenTab(V1_DRAFT, V1_REAL, V1_DECLINED, V2_DRAFT)
  await expectPlans(page, ['Plan declined', 'first plan, final text'], ['Plan draft', 'second plan, draft text'])
})

test('only the newest of two drafts in one round is shown', async ({ page }) => {
  const { serve } = await mockDirector(page)
  serve(V1_DRAFT, V1_REAL, V1_DECLINED, V2_DRAFT, planRow('conv-6', 'orcha-draft-v2b', 'second plan, newer draft'))
  await openSession(page)
  await expectPlans(page, ['Plan declined', 'first plan, final text'], ['Plan draft', 'second plan, newer draft'])
})
