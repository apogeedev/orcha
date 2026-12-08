// Live proof that a four-question AskUserQuestion form can be answered from
// the Director dashboard (bdd orcha-tvjsgd).
//
// Nothing is mocked: the form is drawn by the real Claude Code TUI, so a
// release that changes its layout fails here. The specs that mock HTTP
// (director-auq-multiselect-other.spec.js and others) cannot see that.
//
// Opt-in and owned by a harness, which starts the isolated orcha instance and
// the Director session this spec answers:
//
//   TEST_CLAUDE_QUESTIONS=1 bash tests/director_four_questions_e2e.sh

const { test, expect } = require('@playwright/test')

const SESSION_ID = process.env.TEST_AUQ_SESSION_ID || ''
const LABEL = process.env.TEST_AUQ_LABEL || ''
const CUSTOM_TEXT = 'newest on top'

test.skip(process.env.TEST_CLAUDE_QUESTIONS !== '1',
  'live Claude test: run TEST_CLAUDE_QUESTIONS=1 bash tests/director_four_questions_e2e.sh')

const contentBlocks = row => {
  const content = row.payload?.message?.content
  return Array.isArray(content) ? content : [row.payload]
}

test('four questions are answered from the dashboard and Claude continues', async ({ page, request }) => {
  // Without these the spec would run against whatever daemon is on the default port.
  expect(SESSION_ID, 'TEST_AUQ_SESSION_ID is set by the harness').not.toBe('')
  expect(LABEL, 'TEST_AUQ_LABEL is set by the harness').not.toBe('')
  test.setTimeout(300_000)

  const sessionUrl = `/api/director/sessions/${SESSION_ID}`
  const getJSON = async url => {
    const resp = await request.get(url)
    expect(resp.ok(), `GET ${url}: HTTP ${resp.status()}`).toBe(true)
    return resp.json()
  }
  const getMessages = async () => (await getJSON(`${sessionUrl}/messages?since=0`)).messages || []

  await page.goto('/', { waitUntil: 'domcontentloaded' })
  await page.getByText(LABEL, { exact: true }).first().click({ timeout: 15_000 })
  const panel = page.getByTestId('director-pinned-ask-question')
  await expect(panel).toBeVisible({ timeout: 120_000 })

  // Check the model asked for what the prompt requested before judging orcha.
  const asked = (await getMessages()).flatMap(contentBlocks)
    .filter(b => b?.type === 'tool_use' && b.name === 'AskUserQuestion')
  expect(asked, 'one AskUserQuestion call').toHaveLength(1)
  const questions = asked[0].input.questions
  expect(questions, 'four questions').toHaveLength(4)
  for (const q of questions) {
    expect(!!q.multiSelect, `single-select: ${q.question}`).toBe(false)
    expect(q.options, `two options: ${q.question}`).toHaveLength(2)
    expect(q.options.some(o => o.preview), `no preview layout: ${q.question}`).toBe(false)
  }

  // The form must never be read as a permission prompt. Sample for longer than
  // the dashboard's 5s poll so a late misdetection is seen too. Soft, so a
  // failure here still shows what submitting does. This is the dependable
  // signal for a layout change: the 409 "form not ready" needs the same
  // misdetection plus a submit that beats the transcript's tool_use line.
  const misread = []
  for (let i = 0; i < 8; i++) {
    const session = await getJSON(sessionUrl)
    if (session.pendingPrompt) misread.push(session.pendingPrompt.id)
    await page.waitForTimeout(1_000)
  }
  expect.soft(misread, 'session API reports no pendingPrompt').toEqual([])
  await expect.soft(page.getByTestId('prompt-banner')).toHaveCount(0)
  await expect.soft(page.getByTestId('director-permission-banner')).toHaveCount(0)
  await expect(panel).toBeVisible()

  // Each question is a radio group: A, B, Other.
  const radios = panel.locator('input[type="radio"]')
  await expect(radios).toHaveCount(12)
  for (const q of [0, 1, 2]) await radios.nth(q * 3).check()
  await radios.nth(11).check()
  await panel.locator('input[type="text"]').nth(3).fill(CUSTOM_TEXT)

  const [response] = await Promise.all([
    page.waitForResponse(r => r.url().endsWith(`${sessionUrl}/answer-question`), { timeout: 120_000 }),
    panel.getByRole('button', { name: 'Submit' }).click(),
  ])
  const failure = response.ok() ? '' : await response.text()
  expect(response.status(), `answer-question: ${failure}`).toBe(204)

  // What Claude recorded, not what the dashboard sent.
  const want = Object.fromEntries(questions.map((q, i) => [q.question, i < 3 ? q.options[0].label : CUSTOM_TEXT]))
  let resultSeq
  await expect(async () => {
    const results = (await getMessages()).filter(m => m.payload?.toolUseResult?.answers)
    expect(results, 'one answered tool result').toHaveLength(1)
    expect(results[0].payload.toolUseResult.answers).toEqual(want)
    resultSeq = results[0].seq
  }).toPass({ timeout: 30_000 })

  // Claude continues: an assistant message (text or a tool call) recorded after
  // the tool result.
  await expect(async () => {
    const later = (await getMessages()).filter(m => m.seq > resultSeq && m.type === 'assistant')
    expect(later.length, 'assistant reply after the answers').toBeGreaterThan(0)
  }).toPass({ timeout: 90_000 })

  // The answered form is gone and stays gone. The dashboard hides it on submit,
  // before the result is recorded, so wait out a 5s poll to see it come back.
  // Claude may ask a follow-up of its own (it can find the custom text an odd
  // answer), so a panel is fine if its question was recorded after the answers.
  // Radio names are pinned-askq-<tool use id>-q<n>.
  await page.waitForTimeout(6_000)
  await expect(async () => {
    const names = await panel.locator('input[type="radio"], input[type="checkbox"]')
      .evaluateAll(inputs => inputs.map(i => i.name))
    if (names.length === 0) return expect(panel).toBeHidden({ timeout: 1_000 })
    const shownId = names[0].replace(/^pinned-askq-(.*)-q\d+$/, '$1')
    const shown = (await getMessages()).find(m => contentBlocks(m).some(b => b?.type === 'tool_use' && b.id === shownId))
    expect(shown?.seq, `panel shows ${shownId}, asked after the answers`).toBeGreaterThan(resultSeq)
  }).toPass({ timeout: 10_000 })
})
