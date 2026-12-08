// Codex request_user_input in the Director dashboard: the converted rows
// (internal/conversation/codex_question.go) render as the ordinary question
// panel, and a note can accompany a selected option. Mocked HTTP only.

const { test, expect } = require('@playwright/test')

const SESSION_ID = 'sess-codex-question'
const LABEL = 'codex question test'

const json = body => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) })

async function open(page) {
  const session = { id: SESSION_ID, label: LABEL, status: 'attention', planMode: true, agentName: 'codex-director' }
  await page.route('**/api/status', route => route.fulfill(json({
    issues: { ready: [], inProgress: [], inReview: [], done: [] },
    stats: { ready: 0, inFlight: 0, maxActive: 0, completed: 0 },
  })))
  await page.route('**/api/usage', route => route.fulfill(json({ claude: null, codex: null })))
  await page.route('**/api/agents', route => route.fulfill(json([])))
  await page.route('**/api/director/configs', route => route.fulfill(json([])))
  await page.route('**/api/director/sessions', route => route.fulfill(json({ sessions: [session] })))
  await page.route(`**/api/director/sessions/${SESSION_ID}`, route => route.fulfill(json(session)))

  const messages = [{
    seq: 1, rowId: 'conv-1', type: 'tool_call', createdAt: new Date().toISOString(),
    payload: { type: 'assistant', message: { content: [{
      type: 'tool_use', id: 'call_1', name: 'AskUserQuestion',
      input: { questions: [{
        id: 'platform', header: 'Platform', question: 'Which platform should the app target?',
        multiSelect: false, allowNotes: true,
        options: [
          { label: 'Web (Recommended)', description: 'Build a browser-based app.' },
          { label: 'Desktop', description: 'Build a desktop app.' },
        ],
      }] },
    }] } },
  }]
  await page.route(`**/api/director/sessions/${SESSION_ID}/messages*`, route => {
    const since = Number(new URL(route.request().url()).searchParams.get('since') || 0)
    return route.fulfill(json({ messages: messages.filter(m => m.seq > since), total_count: 1, next_since: 1 }))
  })

  const posted = []
  await page.route(`**/api/director/sessions/${SESSION_ID}/answer-question`, route => {
    posted.push(route.request().postDataJSON())
    return route.fulfill({ status: 204 })
  })

  await page.goto(`/director/${SESSION_ID}`, { waitUntil: 'domcontentloaded' })
  return posted
}

async function answerWithNote(panel, posted) {
  await expect(panel.getByText('Which platform should the app target?')).toBeVisible()
  await expect(panel.getByText('Web (Recommended)')).toBeVisible()
  await expect(panel.getByText('Build a desktop app.')).toBeVisible()

  const option = panel.getByRole('radio', { name: /Desktop/ })
  const note = panel.getByPlaceholder('Optional note, or your own answer…')
  await option.check()
  await note.fill('macOS first')
  await expect(option).toBeChecked()
  await panel.getByRole('button', { name: 'Submit' }).click()

  await expect.poll(() => posted.length).toBe(1)
  expect(posted[0].request_id).toBe('call_1')
  expect(posted[0].answers).toEqual([{ selectedOptions: ['Desktop'], customText: 'macOS first' }])
}

test('desktop: option and note are submitted together', async ({ page }) => {
  const posted = await open(page)
  await answerWithNote(page.getByTestId('director-pinned-ask-question'), posted)
})

test('mobile: option and note are submitted together', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  const posted = await open(page)
  await answerWithNote(page.getByTestId('director-mobile-ask-question-sheet'), posted)
})
