// Opencode plan-agent / todo rendering test (bd orcha-733v).
//
// Verifies that:
//   1. opencode_todo messages render as a "Todo" block with item list.
//   2. Only the latest opencode_todo snapshot is shown when multiple exist.
//   3. Normal opencode assistant text is rendered as an assistant message.
//   4. The viewer does not misclassify opencode tool payloads as Claude ExitPlanMode.
//   5. A collapsed tool group previews its latest call, and expands to every
//      call in conversation order.
//
// This test does NOT require a running orcha server. It intercepts the
// messages API with page.route() and injects fixture data directly so the
// viewer renders against known payloads.
//
// Prereq: an `orcha web` server is running at ORCHA_WEB_URL so the HTML
// shell (index.html + viewer.js) can be loaded. No real DB data is needed.

const { test, expect } = require('@playwright/test')

const BASE_URL = process.env.ORCHA_WEB_URL || 'http://127.0.0.1:8090'

// Fixture: a sequence of messages for an opencode plan-agent session.
// Includes session_meta with agent=plan, an assistant text, a tool call+result,
// two opencode_todo snapshots (the first should be hidden; the second shown),
// and a second assistant message.
const TODO_FIXTURE_MESSAGES = [
  {
    seq: 1,
    ts: '2026-05-14T10:00:00Z',
    role: 'session_meta',
    tool_name: null,
    payload: { type: 'session_meta', sessionID: 'ses_test', directory: '/work', version: '1.14.48', agent: 'plan' },
    rendered_text: 'SESSION: opencode 1.14.48 · cwd=/work\n\n',
  },
  {
    seq: 2,
    ts: '2026-05-14T10:00:01Z',
    role: 'assistant',
    tool_name: null,
    payload: { type: 'text', text: 'I will implement the feature now.' },
    rendered_text: 'ASSISTANT: I will implement the feature now.\n\n',
  },
  {
    seq: 3,
    ts: '2026-05-14T10:00:02Z',
    role: 'tool_call',
    tool_name: 'bash',
    payload: { type: 'tool', tool: 'bash', callID: 'c1', state: { status: 'completed', input: { command: 'ls /tmp' }, output: 'file.txt\n' } },
    rendered_text: 'TOOL[bash] ls /tmp\n',
  },
  {
    seq: 4,
    ts: '2026-05-14T10:00:02Z',
    role: 'tool_result',
    tool_name: 'bash',
    payload: { type: 'tool_result', callID: 'c1', tool: 'bash', output: 'file.txt\n', status: 'completed' },
    rendered_text: 'RESULT: file.txt\n\n',
  },
  {
    seq: 5,
    ts: '2026-05-14T10:00:03Z',
    role: 'opencode_todo',
    tool_name: null,
    // First snapshot: task A pending, task B pending. Should be hidden.
    payload: { type: 'opencode_todo', items: [{ content: 'Task A', status: 'pending', priority: 0, position: 1 }, { content: 'Task B', status: 'pending', priority: 0, position: 2 }] },
    rendered_text: 'TODO: 2 items (2 pending, 0 done)\n\n',
  },
  {
    seq: 6,
    ts: '2026-05-14T10:00:04Z',
    role: 'assistant',
    tool_name: null,
    payload: { type: 'text', text: 'Task A is done.' },
    rendered_text: 'ASSISTANT: Task A is done.\n\n',
  },
  {
    seq: 7,
    ts: '2026-05-14T10:00:05Z',
    role: 'opencode_todo',
    tool_name: null,
    // Second snapshot: task A completed, task B still pending. Should be shown.
    payload: { type: 'opencode_todo', items: [{ content: 'Task A', status: 'completed', priority: 0, position: 1 }, { content: 'Task B', status: 'pending', priority: 0, position: 2 }] },
    rendered_text: 'TODO: 2 items (1 pending, 1 done)\n\n',
  },
]

// OpenCode 1.18.x uses lowercase built-in tool names and records additional
// conversation parts beyond the older plan-agent capture above.
const OPENCODE_118_MESSAGES = [...TODO_FIXTURE_MESSAGES,
  { seq: 8, ts: '2026-05-14T10:00:06Z', role: 'tool_call', tool_name: 'read', payload: { type: 'tool', tool: 'read', callID: 'c-read', state: { input: { filePath: '/work/main.go' } } }, rendered_text: '' },
  { seq: 9, ts: '2026-05-14T10:00:07Z', role: 'tool_call', tool_name: 'grep', payload: { type: 'tool', tool: 'grep', callID: 'c-grep', state: { input: { pattern: 'TODO', path: '/work' } } }, rendered_text: '' },
  { seq: 10, ts: '2026-05-14T10:00:08Z', role: 'tool_result', tool_name: 'read', payload: { type: 'tool_result', callID: 'c-read', output: 'package main', status: 'completed' }, rendered_text: '' },
  { seq: 11, ts: '2026-05-14T10:00:08Z', role: 'tool_result', tool_name: 'grep', payload: { type: 'tool_result', callID: 'c-grep', output: 'main.go: TODO', status: 'completed' }, rendered_text: '' },
  { seq: 12, ts: '2026-05-14T10:00:09Z', role: 'tool_call', tool_name: 'bash', payload: { type: 'tool', tool: 'bash', callID: 'c-bash', state: { input: { command: 'printf \'one\\ntwo\\nthree\\n\'' } } }, rendered_text: '' },
  { seq: 13, ts: '2026-05-14T10:00:10Z', role: 'tool_result', tool_name: 'bash', payload: { type: 'tool_result', callID: 'c-bash', output: Array.from({ length: 55 }, (_, i) => `line ${i + 1}`).join('\n'), status: 'completed' }, rendered_text: '' },
  { seq: 14, ts: '2026-05-14T10:00:11Z', role: 'tool_call', tool_name: 'edit', payload: { type: 'tool', tool: 'edit', callID: 'c-edit', state: { input: { filePath: '/work/main.go', oldString: 'old', newString: 'new' } } }, rendered_text: '' },
  { seq: 15, ts: '2026-05-14T10:00:12Z', role: 'tool_result', tool_name: 'edit', payload: { type: 'tool_result', callID: 'c-edit', output: 'updated', status: 'completed' }, rendered_text: '' },
  { seq: 16, ts: '2026-05-14T10:00:13Z', role: 'tool_call', tool_name: 'write', payload: { type: 'tool', tool: 'write', callID: 'c-write', state: { input: { filePath: '/work/new.go', content: 'package new' } } }, rendered_text: '' },
  { seq: 17, ts: '2026-05-14T10:00:14Z', role: 'tool_result', tool_name: 'write', payload: { type: 'tool_result', callID: 'c-write', output: 'written', status: 'completed' }, rendered_text: '' },
  { seq: 18, ts: '2026-05-14T10:00:15Z', role: 'file_checkpoint', payload: { type: 'patch', hash: 'abcdef0123456789', files: ['/work/main.go', '/work/new.go'] }, rendered_text: '' },
  { seq: 19, ts: '2026-05-14T10:00:16Z', role: 'file_checkpoint', payload: { type: 'patch', hash: 'abc123', files: ['with-diff.go'], diff: 'diff --git a/with-diff.go b/with-diff.go\n--- a/with-diff.go\n+++ b/with-diff.go\n@@ -1 +1 @@\n-old\n+new' }, rendered_text: '' },
  { seq: 20, ts: '2026-05-14T10:00:17Z', role: 'runtime_error', payload: { type: 'runtime_error', name: 'ProviderError', statusCode: 429, message: 'rate limited Authorization: Bearer secret-value; api_key=api-secret; headers={"api_key":"quoted-api-secret","Cookie":"session=quoted-cookie-secret","trace":"customer-private-header"} responseBody: customer-private-body' }, rendered_text: 'do not render this payload body' },
  { seq: 20.5, ts: '2026-05-14T10:00:17Z', role: 'runtime_error', payload: { type: 'runtime_error', name: 'ProviderError', message: 'provider failed response body: spaced-private-body' }, rendered_text: '' },
  { seq: 21, ts: '2026-05-14T10:00:18Z', role: 'compaction', payload: { type: 'compaction', auto: true }, rendered_text: '' },
  { seq: 22, ts: '2026-05-14T10:00:19Z', role: 'opencode_todo', payload: { type: 'opencode_todo', items: [] }, rendered_text: 'TODO: 0 items' },
  { seq: 23, ts: '2026-05-14T10:00:20Z', role: 'tool_call', tool_name: 'glob', payload: { type: 'tool', tool: 'glob', callID: 'c-glob', state: { input: { pattern: '**/*.missing' } } }, rendered_text: '' },
  { seq: 24, ts: '2026-05-14T10:00:21Z', role: 'tool_result', tool_name: 'glob', payload: { type: 'tool_result', callID: 'c-glob', output: 'permission denied', status: 'error' }, rendered_text: '' },
]

// Keep the established compact shell presentation for the other runtimes.
const LEGACY_SHELL_MESSAGES = [
  { seq: 1, ts: '2026-05-14T10:01:00Z', role: 'tool_call', tool_name: 'Bash', payload: { type: 'assistant', message: { role: 'assistant', content: [{ type: 'tool_use', id: 'claude-bash', name: 'Bash', input: { command: 'echo claude' } }] } }, rendered_text: '' },
  { seq: 2, ts: '2026-05-14T10:01:01Z', role: 'tool_result', payload: { type: 'user', message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'claude-bash', content: 'claude', is_error: false }] } }, rendered_text: '' },
  { seq: 3, ts: '2026-05-14T10:01:02Z', role: 'tool_call', tool_name: 'shell', payload: { type: 'response_item', payload: { type: 'function_call', name: 'shell', call_id: 'codex-shell', arguments: '{"command":"echo codex"}' } }, rendered_text: '' },
  { seq: 4, ts: '2026-05-14T10:01:03Z', role: 'tool_result', payload: { type: 'response_item', payload: { type: 'function_call_output', call_id: 'codex-shell', output: 'codex' } }, rendered_text: '' },
]

// Three consecutive calls that differ in tool, arguments and status (ok, then
// failed, then still running), so a preview of any call but the last is visible.
const TOOL_GROUP_MESSAGES = [
  { seq: 1, ts: '2026-05-14T10:02:00Z', role: 'tool_call', tool_name: 'read', payload: { type: 'tool', tool: 'read', callID: 'g-read', state: { input: { filePath: '/work/first.go' } } }, rendered_text: '' },
  { seq: 2, ts: '2026-05-14T10:02:01Z', role: 'tool_result', tool_name: 'read', payload: { type: 'tool_result', callID: 'g-read', output: 'package first', status: 'completed' }, rendered_text: '' },
  { seq: 3, ts: '2026-05-14T10:02:02Z', role: 'tool_call', tool_name: 'glob', payload: { type: 'tool', tool: 'glob', callID: 'g-glob', state: { input: { pattern: '**/*.second' } } }, rendered_text: '' },
  { seq: 4, ts: '2026-05-14T10:02:03Z', role: 'tool_result', tool_name: 'glob', payload: { type: 'tool_result', callID: 'g-glob', output: 'permission denied', status: 'error' }, rendered_text: '' },
  { seq: 5, ts: '2026-05-14T10:02:04Z', role: 'tool_call', tool_name: 'bash', payload: { type: 'tool', tool: 'bash', callID: 'g-bash', state: { input: { command: 'echo third' } } }, rendered_text: '' },
]

async function mountWithFixture(page, messages) {
  // Route the messages API for any card ID.
  await page.route('**/api/conversation/*/messages*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ messages, total_count: messages.length, working: { active: false, elapsedSeconds: 0, label: '' } }),
    })
  })

  // Load the dashboard root — it serves index.html which loads viewer.js.
  await page.goto(`${BASE_URL}/`, { waitUntil: 'networkidle' })

  // Wait for React to mount.
  await expect(page.locator('#root *').first()).toBeVisible()

  // The InlineConversationViewer requires a cardId. Inject a minimal mount
  // by navigating to a card pane. We use page.evaluate to directly call the
  // viewer with the fixture messages.
  //
  // The dashboard's ConversationViewer is exposed as window.InlineConversationViewer
  // (assigned at the bottom of viewer.js). We render it into a new container.
  await page.evaluate(() => {
    const container = document.createElement('div')
    container.id = 'test-viewer-mount'
    // Flex column like the real panes, so .cv-shell (flex:1 + overflow-y)
    // owns scrolling and Playwright can scroll rows into view.
    container.style.cssText = 'position:fixed;top:0;left:0;right:0;bottom:0;background:#fff;z-index:99999;display:flex;flex-direction:column;min-height:0'
    document.body.appendChild(container)
    window._testViewerContainer = container
  })

  await page.evaluate((msgs) => {
    const root = window._testViewerContainer
    const el = React.createElement(window.InlineConversationViewer, {
      cardId: 'test-bd-id',
      showReasoning: false,
      dark: false,
      messagesUrl: '/api/conversation/test-bd-id/messages',
      extraMessages: [],
    })
    ReactDOM.render(el, root)
  }, messages)

  // Brief wait for React state updates.
  await page.waitForTimeout(300)
}

test.describe('opencode todo block rendering', () => {
  test('renders latest opencode_todo snapshot as a Todo block', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, TODO_FIXTURE_MESSAGES)

    // "Todo" header must be visible.
    const todoHeader = page.locator('.cv-plan__title').filter({ hasText: 'Todo' })
    await expect(todoHeader).toBeVisible({ timeout: 5_000 })

    // Status summary shows 2 items, 1 done.
    const status = page.locator('.cv-plan__status').first()
    await expect(status).toContainText('2 item')
    await expect(status).toContainText('1 done')

    // Task A is shown as completed (strikethrough class).
    const taskA = page.locator('.cv-todo-item--completed')
    await expect(taskA).toBeVisible()
    await expect(taskA).toContainText('Task A')

    // Task B is shown as pending.
    const taskB = page.locator('.cv-todo-item--pending')
    await expect(taskB).toBeVisible()
    await expect(taskB).toContainText('Task B')
  })

  test('shows only the latest todo snapshot, not the first one', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, TODO_FIXTURE_MESSAGES)

    // There should be exactly one Todo block (the second snapshot).
    const todoBlocks = page.locator('.cv-plan__title').filter({ hasText: 'Todo' })
    await expect(todoBlocks).toHaveCount(1, { timeout: 5_000 })

    // The status must reflect the second snapshot (1 done), not the first (0 done).
    await expect(page.locator('.cv-plan__status').first()).not.toContainText('0 done')
  })

  test('renders normal opencode assistant text as assistant message', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, TODO_FIXTURE_MESSAGES)

    // Two assistant messages must be visible.
    const assistantMsgs = page.locator('.cv-message--assistant')
    await expect(assistantMsgs).toHaveCount(2, { timeout: 5_000 })

    await expect(assistantMsgs.nth(0)).toContainText('I will implement the feature now.')
    await expect(assistantMsgs.nth(1)).toContainText('Task A is done.')
  })

  test('renders opencode tool call with output', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, TODO_FIXTURE_MESSAGES)

    // The bash tool call must appear with verb "Ran"; its output is collapsed
    // until the row is expanded.
    const toolMsg = page.locator('.cv-message--tool').first()
    await expect(toolMsg).toBeVisible({ timeout: 5_000 })
    await expect(toolMsg.locator('.cv-tool-call__name')).toContainText('bash')
    await expect(toolMsg.locator('.cv-tool-call__verb')).toContainText('Ran')

    await toolMsg.locator('.cv-tool-call__header').click()

    // Tool output must be visible after expanding the row.
    await expect(toolMsg.locator('.cv-tool-output')).toContainText('file.txt')
  })

  test('does not create a Plan block for opencode sessions', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, TODO_FIXTURE_MESSAGES)

    // The cv-plan__title for a Claude ExitPlanMode block says "Plan" not "Todo".
    // There should be no "Plan" title block in an opencode session.
    const planTitles = page.locator('.cv-plan__title').filter({ hasText: /^Plan$/ })
    await expect(planTitles).toHaveCount(0, { timeout: 3_000 })
  })

  test('renders OpenCode 1.18.x tool and runtime event vocabulary', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, OPENCODE_118_MESSAGES)

    // The five consecutive read/grep/bash/edit/write calls coalesce into a
    // single cluster; expanding it lists each as its own collapsed row.
    const cluster = page.locator('.cv-tool-cluster')
    await expect(cluster).toHaveCount(1, { timeout: 5_000 })
    await expect(cluster.locator('.cv-tool-cluster__title')).toContainText('Ran 5 tools')
    await cluster.locator('.cv-tool-cluster__header').click()

    const clusterRows = cluster.locator('.cv-tool-call')
    await expect(clusterRows).toHaveCount(5)

    const bashRow = clusterRows.filter({ hasText: 'printf' })
    await bashRow.locator('.cv-tool-call__header').click()
    await expect(bashRow.locator('code.language-bash')).toContainText('printf')
    await expect(bashRow.locator('.cv-tool-output__expand')).toBeVisible()

    const edit = clusterRows.filter({ hasText: 'edit' })
    await expect(edit).toContainText('Edited')
    await expect(edit).toContainText('/work/main.go')
    const write = clusterRows.filter({ hasText: 'write' })
    await expect(write).toContainText('Wrote')
    await expect(write).toContainText('/work/new.go')

    // The trailing failed glob call is a standalone row: failure glyph color
    // and Failed verb, output only after expanding the row.
    const glob = page.locator('.cv-message--tool.failed').filter({ hasText: 'glob' })
    await expect(glob.locator('.cv-tool-call__verb')).toContainText('Failed')
    await glob.locator('.cv-tool-call__header').click()
    await expect(glob).toContainText('permission denied')

    const checkpoints = page.locator('.cv-message--checkpoint')
    await expect(checkpoints).toHaveCount(2)
    await expect(checkpoints.first()).toContainText('2 files changed')
    await expect(checkpoints.first()).not.toContainText('old')
    await expect(checkpoints.last().locator('.cv-diff-block')).toBeVisible()

    const failures = page.locator('.cv-message--runtime-error')
    const failure = failures.first()
    await expect(failure).toContainText('ProviderError')
    await expect(failure).toContainText('status 429')
    await expect(failure).not.toContainText('secret-value')
    await expect(failure).not.toContainText('api-secret')
    await expect(failure).not.toContainText('cookie-secret')
    await expect(failure).not.toContainText('quoted-api-secret')
    await expect(failure).not.toContainText('quoted-cookie-secret')
    await expect(failure).not.toContainText('customer-private-header')
    await expect(failure).not.toContainText('customer-private-body')
    await expect(failures.last()).not.toContainText('spaced-private-body')
    await expect(page.locator('.cv-compaction')).toContainText('Context compacted automatically')
    await expect(page.locator('.cv-plan__status').filter({ hasText: 'cleared' })).toBeVisible()
  })

  test('preserves compact Claude and Codex shell rendering', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, LEGACY_SHELL_MESSAGES)

    // The consecutive Bash and shell calls coalesce into one cluster.
    const cluster = page.locator('.cv-tool-cluster')
    await expect(cluster).toHaveCount(1, { timeout: 5_000 })
    await cluster.locator('.cv-tool-cluster__header').click()

    const rows = cluster.locator('.cv-tool-call')
    await expect(rows.filter({ hasText: 'echo claude' })).toContainText('Bash')
    await expect(rows.filter({ hasText: 'echo codex' })).toContainText('shell')
    await expect(cluster.locator('code.language-bash')).toHaveCount(0)
  })

  test('previews the latest call of a collapsed tool group', async ({ page }) => {
    test.setTimeout(30_000)
    await mountWithFixture(page, TOOL_GROUP_MESSAGES)

    const cluster = page.locator('.cv-tool-cluster')
    await expect(cluster).toHaveCount(1, { timeout: 5_000 })

    // The header counts the whole group.
    await expect(cluster.locator('.cv-tool-cluster__title')).toHaveText('Ran 3 tools')
    await expect(cluster.locator('.cv-tool-cluster__count-ok')).toHaveText('1 ok')
    await expect(cluster.locator('.cv-tool-cluster__count-fail')).toHaveText('1 failed')
    await expect(cluster.locator('.cv-tool-cluster__count-run')).toHaveText('1 running')

    // The preview shows the last call and its status.
    const peek = cluster.locator('.cv-tool-cluster__peek')
    await expect(peek.locator('.cv-tool-call__name')).toHaveText('bash')
    await expect(peek.locator('.cv-tool-call__summary')).toContainText('echo third')
    await expect(peek.locator('.cv-tool-call__verb')).toHaveText('Running')
    await expect(peek.locator('.cv-tool-call__glyph')).toHaveClass(/cv-tool-call__glyph--run/)
    await expect(peek.locator('.cv-tool-cluster__more')).toHaveText('+2 more')

    // Expanding replaces the preview with every call in conversation order.
    await cluster.locator('.cv-tool-cluster__header').click()
    await expect(peek).toHaveCount(0)
    const rows = cluster.locator('.cv-tool-cluster__rows')
    await expect(rows.locator('.cv-tool-call__name')).toHaveText(['read', 'glob', 'bash'])
    await expect(rows.locator('.cv-tool-call__verb')).toHaveText(['Ran', 'Failed', 'Running'])
    await expect(rows.locator('.cv-tool-call__summary')).toContainText(['/work/first.go', '**/*.second', 'echo third'])
  })
})
