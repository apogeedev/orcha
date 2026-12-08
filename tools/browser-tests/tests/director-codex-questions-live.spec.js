// Live proof that Codex request_user_input questions can be answered from the
// Director dashboard (bdd orcha-jawbai).
//
// Nothing is mocked: the form is drawn by the real Codex CLI, so a release that
// changes its layout fails here (director-codex-question.spec.js mocks HTTP and
// cannot see that). Answers are checked in Codex's own rollout.
//
// Opt-in and owned by a harness, which starts the isolated orcha instance:
//
//   TEST_CODEX_QUESTIONS=1 bash tests/director_codex_questions_e2e.sh

const fs = require('fs')
const path = require('path')
const { test, expect } = require('@playwright/test')

const CWD = process.env.TEST_CODEX_CWD || ''
const SESSIONS_ROOT = process.env.TEST_CODEX_SESSIONS || ''
const NONE_LABEL = 'None of the above'

test.skip(process.env.TEST_CODEX_QUESTIONS !== '1',
  'live Codex test: run TEST_CODEX_QUESTIONS=1 bash tests/director_codex_questions_e2e.sh')

// rolloutWith returns the parsed lines of this run's rollout that holds callId.
function rolloutWith(callId, since) {
  for (const name of fs.readdirSync(SESSIONS_ROOT, { recursive: true })) {
    if (!/rollout-[^/]*\.jsonl$/.test(name)) continue
    const file = path.join(SESSIONS_ROOT, name)
    if (fs.statSync(file).mtimeMs < since) continue
    // The last line may still be being written.
    const lines = fs.readFileSync(file, 'utf8').split('\n').flatMap(l => {
      try { return [JSON.parse(l)] } catch { return [] }
    })
    if (lines[0]?.payload?.cwd !== CWD) continue
    if (lines.some(l => l.payload?.call_id === callId)) return lines
  }
  return []
}

const findLine = (lines, type, callId) =>
  lines.findIndex(l => l.payload?.type === type && l.payload.call_id === callId)

// askAndAnswer starts a plan-mode Codex session with prompt, checks the panel,
// answers it as plan(questions) says ({ option: index, note } per question),
// submits and checks what Codex recorded and did next.
async function askAndAnswer({ page, request }, prompt, plan) {
  // Without these the spec would run against whatever daemon is on the default port.
  expect(CWD, 'TEST_CODEX_CWD is set by the harness').not.toBe('')
  expect(SESSIONS_ROOT, 'TEST_CODEX_SESSIONS is set by the harness').not.toBe('')
  test.setTimeout(600_000)
  const since = Date.now() - 1_000

  const created = await request.post('/api/director/sessions', {
    data: { agent_name: 'codex-director', plan_mode: true, label: `e2e-codex-question-${since}`, prompt },
    timeout: 90_000,
  })
  expect(created.status(), await created.text()).toBe(201)
  const sessionId = (await created.json()).id
  const sessionUrl = `/api/director/sessions/${sessionId}`
  const getJSON = async url => {
    const resp = await request.get(url)
    expect(resp.ok(), `GET ${url}: HTTP ${resp.status()}`).toBe(true)
    return resp.json()
  }

  try {
    await page.goto(`/director/${sessionId}`, { waitUntil: 'domcontentloaded' })
    const panel = page.getByTestId('director-pinned-ask-question')

    // Stop at the first permission prompt too: that is the reported bug, and
    // waiting for a panel that never comes would hide it behind a timeout.
    let pendingPrompt = null
    await expect.poll(async () => {
      pendingPrompt = (await getJSON(sessionUrl)).pendingPrompt ?? null
      return !!pendingPrompt || panel.isVisible()
    }, { message: 'Codex asks a question', timeout: 240_000, intervals: [1_000] }).toBe(true)
    expect(pendingPrompt, 'session API reports no pendingPrompt').toBeNull()

    // Radio names are pinned-askq-<call id>-q<n>.
    const shownCallId = async () => (await panel.locator('input[type="radio"]').first().getAttribute('name'))
      .replace(/^pinned-askq-(.*)-q\d+$/, '$1')
    const callId = await shownCallId()

    // The wording is the model's, so take it from the recorded call.
    let questions
    await expect(async () => {
      const lines = rolloutWith(callId, since)
      const call = lines[findLine(lines, 'function_call', callId)]
      expect(call?.payload.name, `rollout call ${callId}`).toBe('request_user_input')
      questions = JSON.parse(call.payload.arguments).questions
    }).toPass({ timeout: 15_000 })
    const answers = plan(questions)

    const radios = i => panel.locator(`input[name="pinned-askq-${callId}-q${i}"]`)
    for (const [i, q] of questions.entries()) {
      await expect(panel.getByText(q.question, { exact: true })).toBeVisible()
      await expect(radios(i), `options plus the note row: ${q.question}`).toHaveCount(q.options.length + 1)
      for (const [j, o] of q.options.entries()) {
        const row = radios(i).nth(j).locator('xpath=..')
        await expect(row).toContainText(o.label)
        await expect(row).toContainText(o.description)
      }
    }

    // Sample for longer than the dashboard's 5s poll so a late misdetection of
    // the form as a permission prompt is seen too.
    for (let i = 0; i < 8; i++) {
      expect((await getJSON(sessionUrl)).pendingPrompt ?? null, 'no pendingPrompt').toBeNull()
      await expect(page.getByTestId('prompt-banner')).toHaveCount(0)
      await expect(page.getByTestId('director-permission-banner')).toHaveCount(0)
      await page.waitForTimeout(1_000)
    }

    for (const [i, a] of answers.entries()) {
      if (a.option !== undefined) await radios(i).nth(a.option).check()
      if (a.note) await panel.locator('input[type="text"]').nth(i).fill(a.note)
    }
    const [response] = await Promise.all([
      page.waitForResponse(r => r.url().endsWith(`${sessionUrl}/answer-question`), { timeout: 120_000 }),
      panel.getByRole('button', { name: 'Submit' }).click(),
    ])
    const failure = response.ok() ? '' : await response.text()
    expect(response.status(), `answer-question: ${failure}`).toBe(204)

    // What Codex recorded, not what the dashboard sent.
    const want = Object.fromEntries(questions.map((q, i) => {
      const { option, note } = answers[i]
      const recorded = [option === undefined ? NONE_LABEL : q.options[option].label]
      if (note) recorded.push(`user_note: ${note}`)
      return [q.id, { answers: recorded }]
    }))
    await expect(async () => {
      const lines = rolloutWith(callId, since)
      const output = lines[findLine(lines, 'function_call_output', callId)]
      expect(output, 'function_call_output recorded').toBeTruthy()
      expect(JSON.parse(output.payload.output).answers).toEqual(want)
    }).toPass({ timeout: 30_000 })

    // Codex continues: a reply or a tool call recorded after the output.
    await expect(async () => {
      const lines = rolloutWith(callId, since)
      const later = lines.slice(findLine(lines, 'function_call_output', callId) + 1).filter(({ payload: p }) =>
        (p?.type === 'message' && p.role === 'assistant') || p?.type === 'function_call' || p?.type === 'custom_tool_call')
      expect(later.length, 'Codex activity after the answers').toBeGreaterThan(0)
    }).toPass({ timeout: 180_000 })

    // The answered form is gone and stays gone. The dashboard hides it on
    // submit, so wait out a 5s poll to see it come back. Codex may ask a
    // follow-up, so a panel is fine if it shows a later call.
    await page.waitForTimeout(6_000)
    await expect(async () => {
      if (await panel.isHidden()) return
      const shown = await shownCallId()
      const lines = rolloutWith(callId, since)
      expect(findLine(lines, 'function_call', shown), `panel shows ${shown}, asked after the answers`)
        .toBeGreaterThan(findLine(lines, 'function_call_output', callId))
    }).toPass({ timeout: 10_000 })
  } finally {
    await request.post(`${sessionUrl}/end`, { timeout: 60_000 })
  }
}

test('one question: an option with a note reaches Codex', async ({ page, request }) => {
  await askAndAnswer({ page, request },
    'Plan a small note-taking app. Before proposing the plan, ask me which platform to target, ' +
    'offering Web, Desktop and Mobile. Ask only that one question and wait for my answer.',
    questions => {
      expect(questions, 'the model asked one question').toHaveLength(1)
      const desktop = questions[0].options.findIndex(o => /desktop/i.test(o.label))
      expect(desktop, `a Desktop option in ${JSON.stringify(questions[0].options)}`).toBeGreaterThanOrEqual(0)
      return [{ option: desktop, note: 'macOS first' }]
    })
})

test('several questions: options and a text-only answer reach Codex', async ({ page, request }) => {
  await askAndAnswer({ page, request },
    'Plan a small note-taking app. Before proposing the plan, call request_user_input once with ' +
    'three questions: target platform, storage, and sync. Give each question two or three options. ' +
    'Wait for my answers.',
    questions => {
      expect(questions.length, 'the model asked several questions').toBeGreaterThanOrEqual(2)
      // The second is answered with text only; the last takes its last option,
      // so the highlight has to move.
      return questions.map((q, i) => {
        if (i === 1) return { note: 'plain files in a folder I choose' }
        return { option: i === 0 ? 0 : q.options.length - 1 }
      })
    })
})
