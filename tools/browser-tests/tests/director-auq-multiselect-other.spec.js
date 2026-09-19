// End-to-end proof that the pinned Director AskUserQuestion panel produces
// the correct wire shape for a multi-select question's "Other" free-form
// answer (bd orcha-b6kqbh).
//
// This is the browser half of a two-level proof: orcha-ond4xu made the
// driver stop rejecting a multi-select answer that carries both authored
// selections and custom text, and orcha-dmlz5p made the pinned panel render
// a checkbox (not a radio) Other row for multi-select questions. Neither
// sibling card proves the two halves work together — this spec drives the
// actual panel against mocked HTTP and asserts the exact outbound request
// body, so a regression in either half (a dropped field, a checkbox that
// silently reverts to a radio, an otherOn expression that requires a click)
// would fail here even though it might pass either sibling's own tests.
//
// Pattern source: director-auq-dedup.spec.js sets up the same mocked route
// surface (status/usage/agents/configs/sessions list/session/messages). That
// spec is about duplicate "Answered" widgets, not custom text — it is not
// prior coverage of this behavior, only a source for the mocking shape.

const { test, expect } = require('@playwright/test')

const SESSION_ID = 'sess-auq-multiselect-other'
const LABEL = 'auq multiselect other test'
const TOOL_USE_ID = 'orcha-synth-aaaaaaaa'

// multiSelect: true is the crux of this spec — QUESTIONS in
// director-auq-dedup.spec.js is single-select today.
const QUESTIONS = [
  {
    question: 'Which colors?', header: 'Colors', multiSelect: true,
    options: [{ label: 'Red' }, { label: 'Blue' }],
  },
]

function userRow(rowId, seq, ts) {
  return { seq, rowId, type: 'user', createdAt: ts, payload: 'hello' }
}

function synthAskRow(rowId, seq, ts) {
  return {
    seq, rowId, type: 'tool', createdAt: ts,
    payload: { type: 'tool_use', id: TOOL_USE_ID, name: 'AskUserQuestion', input: { questions: QUESTIONS } },
  }
}

async function setupMocks(page) {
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
  await page.route('**/api/director/sessions', route => {
    if (route.request().method() !== 'GET') return route.continue()
    return route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify({ sessions: [{ id: SESSION_ID, label: LABEL, status: 'active', planMode: false }] }),
    })
  })
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ id: SESSION_ID, label: LABEL, status: 'active', planMode: false, agentName: '' }),
  }))

  const t0 = new Date(Date.now() - 60_000).toISOString()
  const t1 = new Date(Date.now() - 50_000).toISOString()

  // A PENDING AskUserQuestion: a tool_use row with no matching tool_result.
  // Static (no phases) — this spec only needs the panel to render once.
  const messages = [userRow('dir-1', 1, t0), synthAskRow('conv-1', 2, t1)]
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
}

async function openDirectorSession(page) {
  await page.goto('/', { waitUntil: 'domcontentloaded' })
  const entry = page.getByText(LABEL, { exact: true }).first()
  await expect(entry).toBeVisible({ timeout: 10_000 })
  await entry.click()
  await expect(page.locator('[data-testid="director-pinned-ask-question"]')).toBeVisible({ timeout: 10_000 })
}

test('multi-select pinned panel: typing Other text auto-checks it and preserves prior selections in the submitted body', async ({ page }) => {
  await setupMocks(page)

  let capturedBody = null
  await page.route(`**/api/director/sessions/${SESSION_ID}/answer-question`, async route => {
    capturedBody = route.request().postDataJSON()
    await route.fulfill({ status: 204, body: '' })
  })

  await openDirectorSession(page)

  const panel = page.locator('[data-testid="director-pinned-ask-question"]')
  const optionLabels = panel.locator('label').filter({ hasText: /^(Red|Blue)$/ })

  // AC1: every authored option renders.
  await expect(panel.getByText('Red', { exact: true })).toBeVisible()
  await expect(panel.getByText('Blue', { exact: true })).toBeVisible()

  // AC2: the final row is Other, rendered as a checkbox (not a radio) because
  // the question is multi-select, with an associated text input.
  const otherLabel = panel.locator('label').filter({ hasText: 'Other' })
  const otherCheckbox = otherLabel.locator('input[type="checkbox"]')
  await expect(otherCheckbox).toHaveCount(1)
  const otherTextInput = otherLabel.locator('input[type="text"]')
  await expect(otherTextInput).toHaveCount(1)

  // Also confirm the authored options themselves are checkboxes, consistent
  // with multiSelect: true.
  const redCheckbox = optionLabels.filter({ hasText: 'Red' }).locator('input[type="checkbox"]')
  await expect(redCheckbox).toHaveCount(1)

  // Select "Red" before touching the Other field, so we can prove it survives.
  await redCheckbox.check()
  await expect(redCheckbox).toBeChecked()

  // AC3: type into the Other text input WITHOUT clicking its checkbox, and
  // assert the checkbox becomes checked purely as a consequence of typing.
  // Clicking first would mask a regression in the derived otherOn expression.
  await expect(otherCheckbox).not.toBeChecked()
  await otherTextInput.fill('Purple')
  await expect(otherCheckbox).toBeChecked()

  // AC4: the authored selection made before typing remains selected.
  await expect(redCheckbox).toBeChecked()
  const blueCheckbox = optionLabels.filter({ hasText: 'Blue' }).locator('input[type="checkbox"]')
  await expect(blueCheckbox).not.toBeChecked()

  // Submit and inspect the exact outbound request body (AC5).
  await panel.getByRole('button', { name: 'Submit' }).click()
  await expect(panel).toBeHidden({ timeout: 10_000 })

  expect(capturedBody).not.toBeNull()
  expect(capturedBody.request_id).toBe(TOOL_USE_ID)
  expect(capturedBody.answers).toEqual([
    { selectedOptions: ['Red'], customText: 'Purple' },
  ])
})
