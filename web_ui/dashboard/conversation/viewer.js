/**
 * Inline conversation viewer — ported from conversation_viewer/src/ (TypeScript → plain JS).
 * Loaded as type="text/babel" in index.html. Requires globals:
 *   React, window.marked (marked@9+), window.Prism (prismjs@1.29.0)
 *
 * Exposes window.InlineConversationViewer.
 */

/* ── Constants ────────────────────────────────────────────────────── */

const POLL_INTERVAL_MS = 1500

// Rows re-read behind the cursor on each Director poll. A Director row can be
// inserted a few places before the end: a prompt is saved only after delivery
// is verified, with the time it was sent.
const DIRECTOR_TAIL_OVERLAP = 50

/* ── Runtime detection ───────────────────────────────────────────── */

// isOpencodePayload identifies payloads that came from the opencode SQLite
// ingest path. These are distinct from Claude and Codex shapes because they
// carry opencode-specific fields (callID, state, opencode_todo, etc.).
function isOpencodePayload(payload) {
  if (!payload || typeof payload !== 'object') return false
  const t = payload.type
  if (t === 'tool' && payload.callID != null && payload.state != null) return true
  if (t === 'tool_result' && payload.callID != null) return true
  if (t === 'opencode_todo' && Array.isArray(payload.items)) return true
  if (t === 'patch' || t === 'compaction') return true
  // Codex and Claude runtime errors name their runtime; opencode rows do not.
  if (t === 'runtime_error') return !payload.runtime || payload.runtime === 'opencode'
  // opencode text/reasoning parts: {"type":"text","text":"..."} with no message wrapper
  if ((t === 'text' || t === 'reasoning') && typeof payload.text === 'string' && !payload.message) return true
  // opencode session_meta has version + directory; codex session_meta does not
  if (t === 'session_meta' && payload.version != null && payload.directory != null) return true
  return false
}

function detectRuntime(payload) {
  if (!payload || typeof payload !== 'object') return 'unknown'
  const t = payload.type
  if (t === 'user' || t === 'assistant') return 'claude'
  if (isOpencodePayload(payload)) return 'opencode'
  if (t === 'runtime_error') return payload.runtime
  if (t === 'session_meta' || t === 'response_item' || t === 'turn_context' || t === 'event_msg') return 'codex'
  return 'unknown'
}

/* ── Payload extractors ──────────────────────────────────────────── */

function claudeBlocks(payload) {
  const msg = payload && payload.message
  if (!msg || !msg.content || typeof msg.content === 'string') return []
  return Array.isArray(msg.content) ? msg.content : []
}

function claudeToolUseBlock(payload) {
  return claudeBlocks(payload).find(b => b.type === 'tool_use') || null
}

function claudeToolResultBlock(payload) {
  return claudeBlocks(payload).find(b => b.type === 'tool_result') || null
}

function stringifyClaudeToolResultContent(content) {
  if (typeof content === 'string') return content
  if (Array.isArray(content)) {
    return content.filter(b => b && b.type === 'text').map(b => b.text).join('\n')
  }
  return ''
}

function extractClaudeUserText(payload) {
  const msg = payload && payload.message
  if (!msg) return ''
  const content = msg.content
  if (typeof content === 'string') return content
  if (Array.isArray(content)) {
    return content.filter(b => b.type === 'text').map(b => b.text).join('\n\n')
  }
  return ''
}

function extractClaudeAssistantText(payload) {
  const msg = payload && payload.message
  if (!msg) return ''
  const content = msg.content
  if (typeof content === 'string') return content
  if (Array.isArray(content)) {
    return content.filter(b => b.type === 'text').map(b => b.text).join('\n\n')
  }
  return ''
}

function extractClaudeReasoningText(payload) {
  const msg = payload && payload.message
  if (!msg) return ''
  const content = msg.content
  if (Array.isArray(content)) {
    return content.filter(b => b.type === 'thinking' && typeof b.thinking === 'string')
      .map(b => b.thinking).join('\n\n')
  }
  return ''
}

function extractCodexAssistantText(payload) {
  const inner = payload && payload.payload
  if (!inner) return ''
  if (Array.isArray(inner.content)) {
    return inner.content.filter(c => c && typeof c.text === 'string' && c.text !== '').map(c => c.text).join('\n')
  }
  return ''
}

function extractCodexReasoningText(payload) {
  const inner = payload && payload.payload
  if (!inner || !Array.isArray(inner.summary)) return ''
  return inner.summary.map(s => (typeof s.text === 'string' ? s.text : '')).filter(Boolean).join('\n')
}

function classifyClaudeAssistant(payload) {
  if (extractClaudeAssistantText(payload).trim() !== '') return 'text'
  if (extractClaudeReasoningText(payload).trim() !== '') return 'reasoning'
  return 'empty'
}

/* ── Tool-arg helpers ────────────────────────────────────────────── */

function safeStringify(v) {
  try { return JSON.stringify(v, null, 2) } catch { return String(v) }
}
function getString(v) { return typeof v === 'string' ? v : '' }
function pickFirstString(obj, keys) {
  for (const k of keys) { const v = obj[k]; if (typeof v === 'string' && v.trim()) return v }
  return ''
}
function summarizeToolArgs(toolName, input) {
  if (input == null) return ''
  if (typeof input === 'string') return input
  if (typeof input !== 'object') return String(input)
  const s = pickFirstString(input, ['command', 'cmd', 'filePath', 'file_path', 'path', 'pattern', 'query', 'url', 'description'])
  return s || safeStringify(input)
}
function rawArgsBlock(toolName, input) {
  if (toolName === 'Bash' || toolName === 'shell' || toolName === 'bash') {
    if (typeof input === 'string') return input
    if (input && typeof input === 'object') {
      const cmd = getString(input.command) || getString(input.cmd)
      if (cmd) return cmd
    }
  }
  if (typeof input === 'string') return input
  return safeStringify(input)
}
function guessLanguageFromArgs(toolName) {
  if (toolName === 'Bash' || toolName === 'shell' || toolName === 'bash') return 'bash'
  return 'json'
}
function oneLine(s, max) {
  let t = s.replace(/\r\n/g, ' ').replace(/[\r\n]+/g, ' ').replace(/\s{2,}/g, ' ').trim()
  if (t.length > max) t = t.slice(0, max - 1) + '…'
  return t
}
function isExitPlanModeTool(name) { return name === 'ExitPlanMode' }
function isAskUserQuestionTool(name) { return name === 'AskUserQuestion' }
function getExitPlanModePlan(input) {
  return input && typeof input === 'object' && typeof input.plan === 'string' ? input.plan : ''
}

// Codex echoes the same content already carried by the Plan tool_call row as
// an ordinary assistant message wrapped in <proposed_plan>...</proposed_plan>.
// That echo is redundant with the PlanBlock and must not render a second time
// — but only when a matching ExitPlanMode plan row for the *same turn* is
// actually present. If the structured plan row is missing (partial/malformed
// conversation load), or the only textual match belongs to an earlier turn,
// the echo is the only visible plan content and must not be hidden.
const PROPOSED_PLAN_ECHO_RE = /^\s*<proposed_plan>\s*([\s\S]*?)\s*<\/proposed_plan>\s*$/i
function extractProposedPlanEchoContent(text) {
  if (typeof text !== 'string') return null
  const m = text.match(PROPOSED_PLAN_ECHO_RE)
  return m ? m[1].trim() : null
}

// collectSuppressedPlanEchoSeqs splits the row stream into turns (each turn
// being the span from one user row up to, but not including, the next) and
// marks which codex proposed_plan echo rows should be hidden within each
// turn. An echo is suppressed only when an ExitPlanMode plan row anywhere in
// the SAME turn carries the identical plan markdown — checked with a
// two-pass-per-turn approach so the association does not depend on whether
// the structured Plan row or the assistant echo appears first in the row
// stream (the director API sorts the combined event stream by timestamp, and
// either ordering is valid). This keeps an unrelated older plan in a
// different turn with identical text (e.g. a re-plan after a decline) from
// suppressing a later orphan echo whose own structured row is missing or
// malformed.
function collectSuppressedPlanEchoSeqs(rows, toolViews) {
  const suppressed = new Set()
  let turnPlanTexts = new Set()
  let turnEchoRows = []
  const flushTurn = () => {
    for (const row of turnEchoRows) {
      const content = extractProposedPlanEchoContent(extractCodexAssistantText(row.payload))
      if (content !== null && turnPlanTexts.has(content)) suppressed.add(row.seq)
    }
    turnPlanTexts = new Set()
    turnEchoRows = []
  }
  for (const row of rows) {
    if (row.role === 'user') {
      flushTurn()
      continue
    }
    if (row.role === 'tool_call') {
      const view = toolViews.get(row.seq)
      if (view && isExitPlanModeTool(view.toolName)) {
        const plan = getExitPlanModePlan(view.argInput)
        if (plan) turnPlanTexts.add(plan.trim())
      }
      continue
    }
    if (row.role === 'assistant' && detectRuntime(row.payload) === 'codex') {
      const content = extractProposedPlanEchoContent(extractCodexAssistantText(row.payload))
      if (content !== null) turnEchoRows.push(row)
    }
  }
  flushTurn()
  return suppressed
}

// A draft is the live preview the server stores for a plan-file Write: an
// ExitPlanMode tool_call with an orcha-draft-* id. The submitted plan always
// gets its own row, and no tool_result ever references a draft.
function isDraftPlanView(view) {
  if (!view || !isExitPlanModeTool(view.toolName)) return false
  const block = claudeToolUseBlock(view.toolCall.payload)
  const id = block && (block.tool_use_id || block.id)
  return typeof id === 'string' && id.startsWith('orcha-draft-')
}

// collectHiddenPlanDraftSeqs marks every draft except the one, if any, that
// previews a plan not submitted yet: the newest draft, provided it comes after
// the latest real plan and that plan's result. While the latest real plan is
// still unanswered, all drafts are hidden. "Newest" and "after" compare seq,
// not array position: an open tab keeps rows in arrival order, which can differ
// from the timeline.
function collectHiddenPlanDraftSeqs(toolViews) {
  const draftSeqs = []
  let latestPlan = null
  for (const [seq, view] of toolViews) {
    if (!isExitPlanModeTool(view.toolName)) continue
    if (isDraftPlanView(view)) draftSeqs.push(seq)
    else if (!latestPlan || seq > latestPlan.toolCall.seq) latestPlan = view
  }
  let roundStart = -Infinity
  if (latestPlan) {
    roundStart = latestPlan.toolResult
      ? Math.max(latestPlan.toolCall.seq, latestPlan.toolResult.seq)
      : Infinity
  }
  const newestDraft = Math.max(...draftSeqs)
  return new Set(draftSeqs.filter(seq => seq !== newestDraft || seq <= roundStart))
}

function resolveSubmittedPlans(toolViews) {
  const submitted = []
  const drafts = []
  const writes = []
  const edits = []
  for (const [seq, view] of toolViews) {
    if (isExitPlanModeTool(view.toolName)) {
      if (isDraftPlanView(view)) {
        const text = getExitPlanModePlan(view.argInput)
        if (text.trim()) drafts.push({ seq, text })
      } else {
        submitted.push(view)
      }
      continue
    }
    const path = view.argInput?.file_path
    if (typeof path !== 'string' || !path.includes('/.claude/plans/')) continue
    if (view.toolName === 'Write') writes.push(seq)
    if (view.toolName === 'Edit' || view.toolName === 'MultiEdit') edits.push(seq)
  }

  // Polling can append older rows to an open tab. Resolve by timeline seq.
  submitted.sort((a, b) => a.toolCall.seq - b.toolCall.seq)
  drafts.sort((a, b) => b.seq - a.seq)
  writes.sort((a, b) => b - a)

  const resolved = new Map()
  let latestResolved
  for (const [index, view] of submitted.entries()) {
    const seq = view.toolCall.seq
    let text = getExitPlanModePlan(view.argInput)
    if (!text.trim()) text = getExitPlanModePlan(view.toolResult?.payload?.toolUseResult)
    let mayHaveChanged = false

    if (!text.trim()) {
      const previous = submitted[index - 1]
      const roundStart = previous
        ? Math.max(previous.toolCall.seq, previous.toolResult?.seq ?? -Infinity)
        : -Infinity
      const lateDraftEnd = Math.min(view.toolResult?.seq ?? Infinity, submitted[index + 1]?.toolCall.seq ?? Infinity)
      const earlierDraft = drafts.find(draft => draft.seq < seq)
      const roundDraft = earlierDraft && earlierDraft.seq > roundStart
        ? earlierDraft
        : drafts.find(draft => draft.seq > seq && draft.seq < lateDraftEnd)

      if (roundDraft) {
        text = roundDraft.text
        const writeSeq = writes.find(writeSeq => writeSeq > roundStart && writeSeq < seq)
        // A late draft's sequence cannot tell us when its text was captured.
        const captureSeq = writeSeq ?? (roundDraft.seq < seq ? roundDraft.seq : roundStart)
        mayHaveChanged = edits.some(editSeq => editSeq > captureSeq && editSeq < seq)
      } else {
        const previousText = earlierDraft && (!latestResolved || earlierDraft.seq > latestResolved.seq)
          ? earlierDraft
          : latestResolved
        if (previousText) {
          text = previousText.text
          mayHaveChanged = true
        }
      }
    }

    if (text.trim()) {
      resolved.set(seq, { text, mayHaveChanged })
      latestResolved = { seq, text }
    }
  }
  return resolved
}

/* ── buildToolCallViews ──────────────────────────────────────────── */

function buildToolCallViews(rows) {
  const out = new Map()
  const claudeResultsByID = new Map()
  const codexResultsByCallID = new Map()
  const opencodeResultsByCallID = new Map()

  for (const row of rows) {
    if (row.role !== 'tool_result') continue
    const rt = detectRuntime(row.payload)
    if (rt === 'claude') {
      const block = claudeToolResultBlock(row.payload)
      if (block && block.tool_use_id) claudeResultsByID.set(block.tool_use_id, row)
    } else if (rt === 'codex') {
      const inner = row.payload && row.payload.payload
      if (inner && inner.call_id) codexResultsByCallID.set(inner.call_id, row)
    } else if (rt === 'opencode') {
      const callID = row.payload && row.payload.callID
      if (callID) opencodeResultsByCallID.set(callID, row)
    }
  }

  let nextCodexResultIdx = 0
  const codexResultRows = rows.filter(r => r.role === 'tool_result' && detectRuntime(r.payload) === 'codex')

  for (const row of rows) {
    if (row.role !== 'tool_call') continue
    const rt = detectRuntime(row.payload)
    let toolName = row.tool_name || ''
    let argInput = null
    let resultRow = undefined

    if (rt === 'claude') {
      const block = claudeToolUseBlock(row.payload)
      if (block) {
        toolName = block.name || toolName
        argInput = block.input != null ? block.input : null
        const id = block.tool_use_id || block.id
        if (id) resultRow = claudeResultsByID.get(id)
      }
    } else if (rt === 'codex') {
      const inner = row.payload && row.payload.payload
      if (inner) {
        toolName = inner.name || toolName
        if (typeof inner.arguments === 'string' && inner.arguments.trim()) {
          try { argInput = JSON.parse(inner.arguments) } catch { argInput = inner.arguments }
        }
        if (inner.call_id) resultRow = codexResultsByCallID.get(inner.call_id)
        if (!resultRow && nextCodexResultIdx < codexResultRows.length) {
          resultRow = codexResultRows[nextCodexResultIdx++]
        }
      }
    } else if (rt === 'opencode') {
      // opencode tool_call payload: {"type":"tool","tool":"bash","callID":"c1","state":{"input":{...},...}}
      const p = row.payload
      if (p && p.type === 'tool') {
        toolName = p.tool || toolName
        const state = p.state
        if (state && state.input != null) argInput = state.input
        if (p.callID) resultRow = opencodeResultsByCallID.get(p.callID)
      }
    }

    let outputText = ''
    let outputIsError = false
    if (resultRow) {
      const resultRt = detectRuntime(resultRow.payload)
      if (resultRt === 'claude') {
        const block = claudeToolResultBlock(resultRow.payload)
        if (block) {
          outputText = stringifyClaudeToolResultContent(block.content)
          outputIsError = block.is_error === true
        } else {
          outputText = resultRow.rendered_text
        }
      } else if (resultRt === 'codex') {
        const inner = resultRow.payload && resultRow.payload.payload
        outputText = (inner && typeof inner.output === 'string') ? inner.output : resultRow.rendered_text
      } else if (resultRt === 'opencode') {
        // opencode tool_result payload: {"type":"tool_result","callID":"c1","output":"...","status":"completed"}
        const p = resultRow.payload
        outputText = (p && typeof p.output === 'string') ? p.output : resultRow.rendered_text
        outputIsError = p && p.status === 'error'
      } else {
        outputText = resultRow.rendered_text
      }
    }

    out.set(row.seq, {
      toolCall: row,
      toolResult: resultRow,
      toolName,
      argInput,
      argSummary: oneLine(summarizeToolArgs(toolName, argInput), 200),
      argLanguage: guessLanguageFromArgs(toolName),
      argRaw: rawArgsBlock(toolName, argInput),
      outputText,
      outputIsError,
    })
  }
  return out
}

/* ── parseUnifiedDiff ────────────────────────────────────────────── */

function parseUnifiedDiff(text) {
  if (!text) return []
  const lines = text.replace(/\r\n/g, '\n').split('\n')
  const out = []
  let current = null
  const pushCurrent = () => { if (current && current.hunkText !== '') out.push(current) }

  for (const line of lines) {
    if (line.startsWith('*** End Patch')) { pushCurrent(); current = null; continue }
    let pathMatch = null, isPrimary = false
    if (line.startsWith('diff --git ')) {
      const m = line.match(/^diff --git a\/(.+?) b\/(.+?)$/)
      pathMatch = m ? m[2] : null; isPrimary = true
    } else if (line.startsWith('*** Update File: ') || line.startsWith('*** Add File: ')) {
      pathMatch = line.replace(/^\*\*\* (Update|Add) File: /, '').trim(); isPrimary = true
    } else if (line.startsWith('*** Delete File: ')) {
      pathMatch = line.replace(/^\*\*\* Delete File: /, '').trim(); isPrimary = true
    } else if (line.startsWith('+++ ') && !current) {
      const rest = line.slice(4).trim()
      pathMatch = rest === '/dev/null' ? null : rest.replace(/^b\//, '')
    }
    if (pathMatch) {
      if (isPrimary || !current) { pushCurrent(); current = { path: pathMatch, added: 0, removed: 0, hunkText: '' } }
      continue
    }
    if (!current) continue
    if (line.startsWith('+') && !line.startsWith('+++')) current.added++
    else if (line.startsWith('-') && !line.startsWith('---')) current.removed++
    if (current.hunkText !== '') current.hunkText += '\n'
    current.hunkText += line
  }
  pushCurrent()
  return out
}

function extractApplyPatchText(view) {
  const tc = view.toolCall
  if (detectRuntime(tc.payload) === 'codex') {
    const inner = tc.payload && tc.payload.payload
    if (inner && typeof inner.arguments === 'string') {
      try {
        const parsed = JSON.parse(inner.arguments)
        if (parsed && typeof parsed === 'object') {
          if (typeof parsed.input === 'string') return parsed.input
          if (typeof parsed.patch === 'string') return parsed.patch
        }
      } catch { return inner.arguments }
    }
  }
  return view.argRaw
}

/* ── Director row normalizer ─────────────────────────────────────── */

// normalizeDirectorRow adapts a director-API row {seq,type,payload,createdAt}
// to the viewer's expected shape {seq,role,payload,...}.
//
// The agent conversation API already returns rows with `role`; those pass
// through unchanged. Director rows have `type` instead of `role`, and tool
// events are stored as bare stream-json objects rather than wrapped in a
// claude message envelope, so we wrap them here.
function normalizeDirectorRow(row) {
  if (row.role) return row  // already in viewer shape (agent conv API)
  const type = row.type || 'system'
  let role = type
  let payload = row.payload

  if (type === 'tool') {
    try {
      const p = typeof payload === 'string' ? JSON.parse(payload) : (payload || {})
      if (p.type === 'tool_result') {
        role = 'tool_result'
        // Wrap so claudeToolResultBlock() can find it via payload.message.content[].
        payload = { type: 'user', message: { role: 'user', content: [p] } }
      } else {
        // tool_use or unknown — treat as tool_call.
        role = 'tool_call'
        // Wrap so claudeToolUseBlock() can find it via payload.message.content[].
        payload = { type: 'assistant', message: { role: 'assistant', content: [p] } }
      }
    } catch {
      role = 'tool_call'
    }
  } else if (type === 'user' && typeof payload === 'string') {
    // Director stores user prompts as bare JSON strings. Wrap into the Claude
    // user-message envelope so extractClaudeUserText / UserMessage can render them.
    payload = { type: 'user', message: { role: 'user', content: [{ type: 'text', text: payload }] } }
  }

  return { ...row, role, payload }
}

/* ── API functions ───────────────────────────────────────────────── */

async function fetchMessages(cardId, since, limit, signal, messagesUrl) {
  const params = new URLSearchParams()
  if (since > 0) params.set('since', String(since))
  params.set('limit', String(limit || 1000))
  const base = messagesUrl || `/api/conversation/${encodeURIComponent(cardId)}/messages`
  const url = `${base}?${params}`
  const resp = await fetch(url, { cache: 'no-store', signal })
  if (!resp.ok) {
    const body = await resp.text().catch(() => '')
    throw new Error(`messages: HTTP ${resp.status} ${body}`)
  }
  const data = await resp.json()
  if (!Array.isArray(data.messages)) data.messages = []
  data.messages = data.messages.map(normalizeDirectorRow)
  return data
}

async function fetchLegacyConversation(cardId, signal) {
  const url = `/api/conversation/${encodeURIComponent(cardId)}?offset=0&limit=2000000`
  const resp = await fetch(url, { cache: 'no-store', signal })
  if (!resp.ok) {
    const body = await resp.text().catch(() => '')
    throw new Error(`legacy: HTTP ${resp.status} ${body}`)
  }
  return resp.json()
}

// messageKey returns a stable per-row identity: server-assigned rowId when
// present (survives positional seq reassignment across polls, e.g. a
// synthetic AskUserQuestion row rewritten in place to its real tool id), or
// the row's seq as a fallback for endpoints that don't emit rowId.
function messageKey(m) {
  return m.rowId != null && m.rowId !== '' ? `r:${m.rowId}` : `s:${m.seq}`
}

// upsertMessages merges newly-polled rows into the existing message list by
// stable identity instead of blind concatenation. A row whose identity
// already exists is replaced in place (its position is preserved), which
// prevents a rewritten-in-place server row (e.g. AUQ synth -> real id) from
// being appended as a second, stale copy when its positional seq shifts.
function upsertMessages(prev, incoming) {
  const index = new Map()
  prev.forEach((m, i) => index.set(messageKey(m), i))
  const next = prev.slice()
  for (const m of incoming) {
    const key = messageKey(m)
    const i = index.get(key)
    if (i !== undefined) {
      next[i] = m
    } else {
      index.set(key, next.length)
      next.push(m)
    }
  }
  return next
}

// bySeq orders Director rows the way the server does, so a row inserted before
// ones already in view lands in its place instead of at the end.
function bySeq(rows) {
  return rows.slice().sort((a, b) => a.seq - b.seq)
}

/* ── useMessages hook ────────────────────────────────────────────── */

function useMessages(cardId, messagesUrl) {
  const [messages, setMessages] = React.useState([])
  const [totalCount, setTotalCount] = React.useState(0)
  const [loading, setLoading] = React.useState(true)
  const [error, setError] = React.useState(null)
  const [working, setWorking] = React.useState(null)
  const [legacyFallback, setLegacyFallback] = React.useState(false)

  const lastSeqRef = React.useRef(0)
  const sawAnyRef = React.useRef(false)

  React.useEffect(() => {
    if (!cardId && !messagesUrl) {
      setLoading(false)
      return
    }
    let cancelled = false
    const ctrl = new AbortController()
    let timer = null

    setMessages([])
    setTotalCount(0)
    setLoading(true)
    setError(null)
    setWorking(null)
    setLegacyFallback(false)
    lastSeqRef.current = 0
    sawAnyRef.current = false

    async function tick() {
      try {
        const since = messagesUrl ? Math.max(0, lastSeqRef.current - DIRECTOR_TAIL_OVERLAP) : lastSeqRef.current
        const resp = await fetchMessages(cardId, since, 1000, ctrl.signal, messagesUrl)
        if (cancelled) return
        if (resp.messages.length > 0) {
          sawAnyRef.current = true
          setMessages(prev => upsertMessages(prev, resp.messages))
          const lastSeq = resp.messages[resp.messages.length - 1]?.seq ?? lastSeqRef.current
          if (lastSeq > lastSeqRef.current) lastSeqRef.current = lastSeq
        }
        if (!messagesUrl && !sawAnyRef.current && resp.total_count === 0 && lastSeqRef.current === 0) {
          setLegacyFallback(true)
          setWorking(null)
          setLoading(false)
          return
        }
        // Director path only: additionally reconcile the full snapshot (since=0)
        // so an in-place row mutation — e.g. a draft plan rewritten with fresh
        // content, or a synthetic id rewritten to the real one once the JSONL
        // transcript catches up — is picked up even though its positional seq
        // falls below the incremental cursor tracked above. upsertMessages
        // merges by stable rowId, so this never duplicates rows; it refreshes
        // ones already in view, and bySeq then restores the server's order. The bd-card (non-Director) path is
        // unaffected: it keeps using only the incremental append-tail poll.
        if (messagesUrl) {
          const full = await fetchMessages(cardId, 0, 1000, ctrl.signal, messagesUrl)
          if (cancelled) return
          setMessages(prev => bySeq(upsertMessages(prev, full.messages)))
        }
        setTotalCount(resp.total_count)
        setWorking(resp.working ?? null)
        setError(null)
        setLoading(false)
        timer = window.setTimeout(tick, POLL_INTERVAL_MS)
      } catch (e) {
        if (cancelled) return
        if (e.name === 'AbortError') return
        setError(e.message || String(e))
        setLoading(false)
        timer = window.setTimeout(tick, POLL_INTERVAL_MS * 2)
      }
    }

    tick()
    return () => {
      cancelled = true
      ctrl.abort()
      if (timer != null) window.clearTimeout(timer)
    }
  }, [cardId, messagesUrl])

  return { messages, totalCount, loading, error, working, legacyFallback }
}

/* ── HTML escape ─────────────────────────────────────────────────── */

function escapeHtml(s) {
  return String(s).replace(/[&<>"']/g, ch => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'})[ch])
}

/* ── Markdown + code highlight ───────────────────────────────────── */

const SUPPORTED_LANGS = new Set([
  'javascript','js','typescript','ts','tsx','jsx','python','py','go',
  'bash','sh','shell','json','yaml','yml','sql','diff','md','markdown',
  'html','css','rust','rs','java','c','cpp',
])

function normalizeLang(lang) {
  if (!lang) return ''
  const l = lang.toLowerCase()
  if (l === 'js' || l === 'jsx') return 'javascript'
  if (l === 'ts' || l === 'tsx') return 'typescript'
  if (l === 'py') return 'python'
  if (l === 'sh' || l === 'shell') return 'bash'
  if (l === 'rs') return 'rust'
  if (l === 'yml') return 'yaml'
  if (l === 'md') return 'markdown'
  return l
}

function HighlightedCode({ language, value }) {
  const ref = React.useRef(null)
  const lang = normalizeLang(language)

  React.useEffect(() => {
    if (ref.current && window.Prism && SUPPORTED_LANGS.has(lang)) {
      try { window.Prism.highlightElement(ref.current) } catch (_) {}
    }
  }, [value, lang])

  return (
    <pre className="cv-code-block">
      <code ref={ref} className={lang ? `language-${lang}` : ''}>{value}</code>
    </pre>
  )
}

function MarkdownContent({ source }) {
  const ref = React.useRef(null)

  const html = React.useMemo(() => {
    if (!source) return ''
    if (window.marked) {
      try { return window.marked.parse(source, { gfm: true, breaks: false }) } catch (_) {}
    }
    return '<pre>' + escapeHtml(source) + '</pre>'
  }, [source])

  React.useEffect(() => {
    if (ref.current && window.Prism) {
      try { window.Prism.highlightAllUnder(ref.current) } catch (_) {}
    }
  }, [html])

  return <div className="cv-md" ref={ref} dangerouslySetInnerHTML={{ __html: html }} />
}

/* ── UserMessage ─────────────────────────────────────────────────── */

// Matches a "[image: <path>]" or "[file: <path>]" marker line, plus any
// blank line(s) or preceding newline that separate it from the rest of the
// text, but only when <path> is inside a director upload directory. A
// user-typed literal like "[image: foo]" or "[file: foo]" does not match and
// renders unchanged as plain text — the absolute filesystem path this
// substring targets is an implementation detail
// (internal/directorsess/uploads.go) the user must never see.
const ATTACHMENT_MARKER_RE = /\n*\[(?:image|file): ([^\]\n]*\/\.orcha\/director_uploads\/[^\]\n]*)\]/g

// basename returns the final path segment, used to label attachment chips
// without leaking the upload directory's absolute path.
function basename(path) {
  const parts = path.split('/')
  return parts[parts.length - 1] || path
}

// stripImageAttachmentMarkers removes upload-dir attachment markers from
// text and returns the display text plus one entry per removed marker, in
// order.
function stripImageAttachmentMarkers(text) {
  if (!text) return { text: text || '', images: [] }
  const images = []
  const stripped = text.replace(ATTACHMENT_MARKER_RE, (_, path) => {
    images.push(path)
    return ''
  })
  return { text: stripped, images }
}

function Avatar({ kind, lead }) {
  // kind: 'user' | 'assistant' | null. A null kind renders the empty
  // placeholder that keeps the alignment rail continuous. `lead` marks the
  // first assistant message after a user turn, which is the only one that
  // shows the C avatar.
  return (
    <div className="cv-message__bullet" aria-hidden>
      <div className={`cv-avatar${lead ? ' cv-avatar--lead' : ''}`}>
        {kind === 'user' ? 'ME' : lead ? 'C' : ''}
      </div>
    </div>
  )
}

function UserMessage({ row }) {
  let text = ''
  const rt = detectRuntime(row.payload)
  if (rt === 'claude') {
    text = extractClaudeUserText(row.payload)
  } else if (rt === 'codex') {
    const inner = row.payload && row.payload.payload
    if (inner && Array.isArray(inner.content)) {
      text = inner.content.map(c => c && c.text).filter(Boolean).join('\n')
    }
  }
  if (!text) text = (row.rendered_text || '').replace(/^USER:\s*/, '').replace(/\n+$/, '')
  const { text: displayText, images } = stripImageAttachmentMarkers(text)
  return (
    <div className="cv-message cv-message--user">
      <Avatar kind="user" />
      <div className="cv-message__body">
        {displayText && <div style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{displayText}</div>}
        {images.length > 0 && (
          <div className="cv-attachments">
            {images.map((path, i) => (
              <span key={i} className="cv-attachments__chip">{basename(path)}</span>
            ))}
          </div>
        )}
      </div>
    </div>
  )
}

/* ── AssistantMessage ────────────────────────────────────────────── */

function AssistantMessage({ row, lead }) {
  let text = ''
  const rt = detectRuntime(row.payload)
  if (rt === 'claude') text = extractClaudeAssistantText(row.payload)
  else if (rt === 'codex') text = extractCodexAssistantText(row.payload)
  else text = (row.rendered_text || '').replace(/^ASSISTANT:\s*/, '').replace(/\n+$/, '')
  return (
    <div className="cv-message cv-message--assistant">
      <Avatar kind="assistant" lead={lead} />
      <div className="cv-message__body">
        <MarkdownContent source={text} />
      </div>
    </div>
  )
}

/* ── Reasoning ───────────────────────────────────────────────────── */

function Reasoning({ row }) {
  let text = ''
  const rt = detectRuntime(row.payload)
  if (rt === 'claude') text = extractClaudeReasoningText(row.payload)
  if (rt === 'codex') text = extractCodexReasoningText(row.payload)
  if (!text) text = (row.rendered_text || '').replace(/^THINKING:\s*/, '').replace(/\n+$/, '')
  if (!text.trim()) return null
  return (
    <div className="cv-message cv-message--reasoning">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body" style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{text}</div>
    </div>
  )
}

/* ── ToolOutput ──────────────────────────────────────────────────── */

function ToolOutput({ text, headLines = 3, tailLines = 2, isError = false }) {
  const [expanded, setExpanded] = React.useState(false)
  const trimmed = (text || '').replace(/\n+$/, '')
  if (!trimmed) return null
  const lines = trimmed.split('\n')
  const total = lines.length
  const cap = headLines + tailLines
  const showTrunc = !expanded && total > cap
  const head = showTrunc ? lines.slice(0, headLines) : lines
  const tail = showTrunc && tailLines > 0 ? lines.slice(total - tailLines) : []
  const hidden = showTrunc ? total - headLines - tailLines : 0

  function renderLine(line, i, withPrefix) {
    if (withPrefix) return (
      <div key={i} className="cv-tool-output__head">
        <span className="cv-tool-output__head-prefix" aria-hidden>└ </span>
        <span className="cv-tool-output__line">{line || ' '}</span>
      </div>
    )
    return <div key={i} className="cv-tool-output__continuation">{line || ' '}</div>
  }

  return (
    <div className="cv-tool-output" data-error={isError ? 'true' : undefined}>
      {head.map((line, i) => renderLine(line, i, i === 0))}
      {showTrunc && hidden > 0 && (
        <button type="button" className="cv-tool-output__expand" onClick={() => setExpanded(true)}>
          … +{hidden} {hidden === 1 ? 'line' : 'lines'} · click to expand
        </button>
      )}
      {tail.map((line, i) => renderLine(line, head.length + i, false))}
      {expanded && total > cap && (
        <button type="button" className="cv-tool-output__expand" onClick={() => setExpanded(false)}>
          collapse
        </button>
      )}
    </div>
  )
}

/* ── ToolCall ────────────────────────────────────────────────────── */

const SHELL_TOOLS = new Set(['Bash', 'shell', 'bash'])

function toolVerb(view) {
  if (view.outputIsError) return 'Failed'
  if (!view.toolResult) return 'Running'
  if (view.toolName === 'edit') return 'Edited'
  if (view.toolName === 'write') return 'Wrote'
  return 'Ran'
}

// toolGlyph returns (character, css-class) for the status mark at the head of
// a collapsed tool row: check for success, cross for failure, half-circle for
// still-running.
function toolGlyph(view) {
  if (view.outputIsError) return { ch: '✕', cls: 'fail' }
  if (!view.toolResult) return { ch: '◐', cls: 'run' }
  return { ch: '✓', cls: 'ok' }
}

// ToolRow is the collapsed-by-default tool line itself: one clickable header
// plus, when expanded, a detail block holding the args and the tool output.
// Expansion is local (never persisted — a poll-driven list would need an
// unbounded storage story) and a resultless call renders no caret and does
// not respond to clicks. ToolCall wraps it with the message chrome (grid row
// + avatar placeholder); ToolCluster renders bare ToolRows.
function ToolRow({ view }) {
  const [expanded, setExpanded] = React.useState(false)
  const failed = view.outputIsError
  const verb = toolVerb(view)
  const glyph = toolGlyph(view)
  const isShell = SHELL_TOOLS.has(view.toolName)
  // Claude's Bash and Codex's shell calls already have established compact
  // rendering. The highlighted command block is specific to OpenCode bash.
  const showOpenCodeShellCommand = view.toolName === 'bash'
  const hasResult = !!view.toolResult
  const clickable = hasResult
  const headLines = isShell ? 40 : 3
  const tailLines = isShell ? 10 : 2
  return (
    <div className={`cv-tool-call${failed ? ' failed' : ''}`}>
      <div
        className={`cv-tool-call__header${clickable ? ' cv-tool-call__header--clickable' : ''}`}
        onClick={clickable ? () => setExpanded(v => !v) : undefined}
        role={clickable ? 'button' : undefined}
      >
        <span className={`cv-tool-call__glyph cv-tool-call__glyph--${glyph.cls}`} aria-hidden>{glyph.ch}</span>
        <span className={`cv-tool-call__verb${failed ? ' failed' : ''}`}>{verb}</span>
        <span className="cv-tool-call__name">{view.toolName || 'tool'}</span>
        {view.argSummary && <span className="cv-tool-call__summary">{view.argSummary}</span>}
        {hasResult && <span className="cv-tool-call__caret" aria-hidden>{expanded ? '▾' : '▸'}</span>}
      </div>
      {expanded && (
        <div className="cv-tool-call__detail">
          {showOpenCodeShellCommand && view.argRaw && (
            <HighlightedCode language="bash" value={view.argRaw} />
          )}
          {!isShell && view.argRaw && view.argRaw !== view.argSummary && (
            <details>
              <summary style={{ cursor: 'pointer', color: 'var(--cv-text-dim)', fontFamily: 'var(--cv-font-mono)', fontSize: 12 }}>
                args
              </summary>
              <div style={{ marginTop: 4 }}>
                <HighlightedCode language={view.argLanguage} value={view.argRaw} />
              </div>
            </details>
          )}
          <ToolOutput text={view.outputText} headLines={headLines} tailLines={tailLines} isError={failed} />
        </div>
      )}
    </div>
  )
}

function ToolCall({ view }) {
  const failed = view.outputIsError
  const isAskUserQuestion = view.toolName === 'AskUserQuestion'
  return (
    <div className={`cv-message cv-message--tool${isAskUserQuestion ? ' cv-message--ask-user-question' : ''}${failed ? ' failed' : ''}`}>
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <ToolRow view={view} />
      </div>
    </div>
  )
}

/* ── PlanBlock ───────────────────────────────────────────────────── */

function PlanBlock({ view, plan = getExitPlanModePlan(view.argInput), mayHaveChanged }) {
  const status = view.toolResult ? (view.outputIsError ? 'Plan declined' : 'Plan approved') : (isDraftPlanView(view) ? 'Plan draft' : 'Plan proposed')
  if (!plan.trim()) return <ToolCall view={view} />
  return (
    <div className={`cv-message cv-message--plan${view.outputIsError ? ' failed' : ''}`}>
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-plan">
          <div className="cv-plan__header">
            <span className="cv-plan__title">Plan</span>
            <span className="cv-plan__status">{status}</span>
          </div>
          {mayHaveChanged && (
            <div className="cv-plan__notice">
              This plan may have changed since this text was captured. Check the terminal for the latest version.
            </div>
          )}
          <div className="cv-plan__body">
            <MarkdownContent source={plan} />
          </div>
        </div>
      </div>
    </div>
  )
}

/* ── OpencodeToDoBlock ───────────────────────────────────────────── */

// OpencodeToDoBlock renders the current snapshot of opencode todo items.
// opencode has no ExitPlanMode-equivalent approval event: the Plan primary
// agent writes plan-agent text as normal assistant messages and maintains todo
// state in a separate SQLite table. This block surfaces that todo state when
// the session has any todo rows, without fabricating Claude plan semantics.
function OpencodeToDoBlock({ row }) {
  const payload = row.payload || {}
  const items = Array.isArray(payload.items) ? payload.items : []
  if (!items.length) return (
    <div className="cv-message cv-message--plan">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-plan">
          <div className="cv-plan__header">
            <span className="cv-plan__title">Todo</span>
            <span className="cv-plan__status">cleared</span>
          </div>
          <div className="cv-plan__body cv-todo-empty">No active todos.</div>
        </div>
      </div>
    </div>
  )

  const pending = items.filter(i => i.status !== 'completed' && i.status !== 'cancelled')
  const done = items.filter(i => i.status === 'completed')

  return (
    <div className="cv-message cv-message--plan">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-plan">
          <div className="cv-plan__header">
            <span className="cv-plan__title">Todo</span>
            <span className="cv-plan__status">{items.length} item{items.length !== 1 ? 's' : ''} · {done.length} done</span>
          </div>
          <div className="cv-plan__body">
            <ul className="cv-todo-list">
              {items.map((item, i) => (
                <li key={i} className={`cv-todo-item cv-todo-item--${item.status || 'pending'}`}>
                  <span className="cv-todo-item__check" aria-hidden>{item.status === 'completed' ? '✓' : '○'}</span>
                  <span className="cv-todo-item__content">{item.content}</span>
                </li>
              ))}
            </ul>
          </div>
        </div>
      </div>
    </div>
  )
}

/* ── AskUserQuestionAnsweredView ─────────────────────────────────── */

function AskUserQuestionAnsweredView({ questions, resolvedAnswers }) {
  return (
    <div className="cv-message cv-message--tool cv-message--ask-user-question">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-askq">
          <div className="cv-askq__header">
            <span className="cv-askq__title">Question</span>
            <span className="cv-askq__status">Answered</span>
          </div>
          <div className="cv-askq__body" style={{ pointerEvents: 'none' }}>
            {questions.map((q, qIdx) => {
              const ans = resolvedAnswers[qIdx] || { selectedOptions: [], customText: '' }
              return (
                <div key={qIdx} className="cv-askq__question">
                  <div className="cv-askq__question-row">
                    {q.header && <span className="cv-askq__chip">{q.header}</span>}
                    <span className="cv-askq__question-text">{q.question}</span>
                  </div>
                  <div className="cv-askq__options">
                    {Array.isArray(q.options) && q.options.map((opt, oIdx) => {
                      const selected = ans.selectedOptions.includes(opt.label)
                      return (
                        <label key={oIdx} className={`cv-askq__option${selected ? ' cv-askq__option--on' : ''}`}>
                          <input
                            type={q.multiSelect ? 'checkbox' : 'radio'}
                            checked={selected}
                            readOnly
                            disabled
                          />
                          <span className="cv-askq__opt-label">{opt.label}</span>
                          {opt.description && <span className="cv-askq__opt-desc">{opt.description}</span>}
                        </label>
                      )
                    })}
                    {ans.customText && (
                      <label className="cv-askq__option cv-askq__option--on cv-askq__option--other">
                        <span className="cv-askq__opt-label">{ans.customText}</span>
                      </label>
                    )}
                  </div>
                </div>
              )
            })}
          </div>
        </div>
      </div>
    </div>
  )
}

/* ── AskUserQuestionWidget ───────────────────────────────────────── */

// workerStartedAt is undefined where the conversation has a single session (the
// Director), null while a card worker's start time is unknown.
function AskUserQuestionWidget({ view, answerUrl, superseded, workerStartedAt, answeredMap }) {
  const toolUseBlock = claudeToolUseBlock(view.toolCall.payload)
  const toolUseId = toolUseBlock ? (toolUseBlock.tool_use_id || toolUseBlock.id || '') : ''
  const input = view.argInput || {}
  const questions = Array.isArray(input.questions) ? input.questions : []

  const [answers, setAnswers] = React.useState(() => questions.map(() => ({ selectedOptions: [], customText: '', otherSelected: false })))
  const otherInputRefs = React.useRef({})
  const [submitting, setSubmitting] = React.useState(false)
  const [submitted, setSubmitted] = React.useState(false)
  const [error, setError] = React.useState(null)

  // Keyed by the row's stable identity (survives the orcha-synth-* -> toolu_*
  // rewrite) rather than toolUseId, which changes out from under an
  // in-flight optimistic answer when the synthetic AUQ row is resolved.
  const stableId = messageKey(view.toolCall)
  const externalAnswers = answeredMap?.get(stableId) ?? null
  const isAnswered = !!(view.toolResult || submitted || externalAnswers)

  if (view.toolResult) {
    const toolUseResult = view.toolResult.payload && view.toolResult.payload.toolUseResult
    const resolvedAnswers = parseAUQAnswers(questions, view.outputText, toolUseResult)
    const hasAnswer = resolvedAnswers.some(a => a.selectedOptions.length > 0 || a.customText)
    if (hasAnswer) {
      return <AskUserQuestionAnsweredView questions={questions} resolvedAnswers={resolvedAnswers} />
    }
    const summary = view.outputText ? oneLine(view.outputText, 120) : ''
    return (
      <div className="cv-message cv-message--tool cv-message--ask-user-question">
        <div className="cv-message__bullet" aria-hidden />
        <div className="cv-message__body">
          <div className="cv-tool-call__header">
            <span className="cv-tool-call__verb">Answered</span>
            <span className="cv-tool-call__name">AskUserQuestion</span>
            {summary && <span className="cv-tool-call__summary">{summary}</span>}
          </div>
        </div>
      </div>
    )
  }

  if (submitted) {
    return <AskUserQuestionAnsweredView questions={questions} resolvedAnswers={answers} />
  }

  if (isAnswered && externalAnswers) {
    return <AskUserQuestionAnsweredView questions={questions} resolvedAnswers={externalAnswers} />
  }

  const abandoned = superseded || (!!workerStartedAt && Date.parse(view.toolCall.ts) < Date.parse(workerStartedAt))
  const unconfirmed = workerStartedAt === null
  const answerable = !abandoned && !unconfirmed && !!answerUrl
  const locked = submitting || !answerable

  function toggleOption(qIdx, label, multiSelect) {
    setAnswers(prev => {
      const next = prev.map(a => ({ ...a, selectedOptions: [...a.selectedOptions] }))
      const opts = next[qIdx].selectedOptions
      if (multiSelect) {
        const i = opts.indexOf(label)
        if (i >= 0) opts.splice(i, 1)
        else opts.push(label)
      } else {
        next[qIdx] = { ...next[qIdx], selectedOptions: [label], otherSelected: false }
      }
      return next
    })
  }

  function toggleOther(qIdx, multiSelect) {
    // Read current visual state before the updater so the focus decision is
    // consistent and side-effect-free (state updaters may run more than once).
    const cur = answers[qIdx]
    const currentlyOn = cur ? cur.otherSelected || cur.customText !== '' : false
    setAnswers(prev => {
      const next = [...prev]
      if (multiSelect) {
        next[qIdx] = currentlyOn
          ? { ...next[qIdx], otherSelected: false, customText: '' }
          : { ...next[qIdx], otherSelected: true }
      } else {
        next[qIdx] = { ...next[qIdx], otherSelected: true, selectedOptions: [] }
      }
      return next
    })
    // Focus the text input only when activating Other, not when deactivating.
    if ((!multiSelect || !currentlyOn) && otherInputRefs.current[qIdx]) {
      otherInputRefs.current[qIdx].focus()
    }
  }

  function setCustomText(qIdx, text, multiSelect) {
    setAnswers(prev => {
      const next = [...prev]
      // With allowNotes the text accompanies a selected option.
      next[qIdx] = (!multiSelect && !questions[qIdx]?.allowNotes && text !== '')
        ? { ...next[qIdx], customText: text, selectedOptions: [], otherSelected: true }
        : { ...next[qIdx], customText: text }
      return next
    })
  }

  function isSubmittable() {
    return questions.every((q, i) => {
      const a = answers[i] || { selectedOptions: [], customText: '' }
      return a.selectedOptions.length > 0 || a.customText.trim() !== ''
    })
  }

  async function handleSubmit() {
    if (!isSubmittable() || submitting || !answerable) return
    setSubmitting(true)
    setError(null)
    try {
      const resp = await fetch(
        answerUrl,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            request_id: toolUseId,
            questions: questions.map(q => ({
              multiSelect: !!q.multiSelect,
              options: Array.isArray(q.options) ? q.options.map(o => o.label) : [],
              header: q.header || '',
              question: q.question || '',
            })),
            answers: answers.map(a => ({ selectedOptions: a.selectedOptions, customText: a.customText })),
          }),
        }
      )
      if (!resp.ok) {
        const body = await resp.text().catch(() => '')
        throw new Error(`HTTP ${resp.status}: ${body}`)
      }
      setSubmitted(true)
    } catch (e) {
      setError(e.message || String(e))
      setSubmitting(false)
    }
  }

  return (
    <div className="cv-message cv-message--tool cv-message--ask-user-question">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-askq">
          <div className="cv-askq__header">
            <span className="cv-askq__title">Question</span>
            <span className="cv-askq__status">{abandoned ? 'Abandoned (earlier session)' : !answerUrl ? 'Agent not running' : unconfirmed ? 'Checking agent…' : 'Awaiting answer'}</span>
          </div>
          <div className="cv-askq__body">
            {questions.map((q, qIdx) => {
              const ans = answers[qIdx] || { selectedOptions: [], customText: '', otherSelected: false }
              const otherOn = q.allowNotes && ans.selectedOptions.length > 0 ? false : ans.otherSelected || ans.customText !== ''
              const inputName = `askq-${toolUseId || qIdx}-q${qIdx}`
              const isPreviewLayout = isAUQPreviewLayout(q)
              return (
                <div key={qIdx} className="cv-askq__question">
                  <div className="cv-askq__question-row">
                    {q.header && <span className="cv-askq__chip">{q.header}</span>}
                    <span className="cv-askq__question-text">{q.question}</span>
                  </div>
                  <div className="cv-askq__options">
                    {Array.isArray(q.options) && q.options.map((opt, oIdx) => {
                      const selected = ans.selectedOptions.includes(opt.label)
                      return (
                        <label key={oIdx} className={`cv-askq__option${selected ? ' cv-askq__option--on' : ''}`}>
                          <input
                            type={q.multiSelect ? 'checkbox' : 'radio'}
                            name={inputName}
                            checked={selected}
                            onChange={() => toggleOption(qIdx, opt.label, q.multiSelect)}
                            disabled={locked}
                          />
                          <span className="cv-askq__opt-label">{opt.label}</span>
                          {opt.description && <span className="cv-askq__opt-desc">{opt.description}</span>}
                        </label>
                      )
                    })}
                    <label className={`cv-askq__option cv-askq__option--other${otherOn ? ' cv-askq__option--on' : ''}`}>
                      <input
                        type={q.multiSelect ? 'checkbox' : 'radio'}
                        name={inputName}
                        checked={otherOn}
                        onChange={() => toggleOther(qIdx, q.multiSelect)}
                        disabled={locked}
                      />
                      <span className="cv-askq__opt-label cv-askq__opt-label--dim">{q.allowNotes ? 'Note' : isPreviewLayout ? 'Notes' : 'Other'}</span>
                      <input
                        type="text"
                        className="cv-askq__other-input"
                        placeholder={q.allowNotes ? 'Optional note, or your own answer…' : isPreviewLayout ? 'Custom guidance…' : 'Custom answer…'}
                        value={ans.customText}
                        onChange={e => setCustomText(qIdx, e.target.value, q.multiSelect)}
                        ref={el => { otherInputRefs.current[qIdx] = el }}
                        disabled={locked}
                      />
                    </label>
                  </div>
                </div>
              )
            })}
            {error && <div className="cv-askq__error">{error}</div>}
            {answerable && (
              <button
                type="button"
                className="cv-askq__submit"
                onClick={handleSubmit}
                disabled={submitting || !isSubmittable()}
              >
                {submitting ? 'Submitting…' : 'Submit'}
              </button>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}

/* ── Diff ────────────────────────────────────────────────────────── */

function Diff({ patch }) {
  const files = parseUnifiedDiff(patch)
  if (!files.length) return null
  return (
    <>
      {files.map((file, fi) => {
        const lines = file.hunkText.split('\n')
        const cls = line => {
          if (line.startsWith('@@')) return 'cv-diff-line cv-diff-line--hunk'
          if (line.startsWith('+++') || line.startsWith('---')) return 'cv-diff-line cv-diff-line--meta'
          if (line.startsWith('+')) return 'cv-diff-line cv-diff-line--add'
          if (line.startsWith('-')) return 'cv-diff-line cv-diff-line--del'
          return 'cv-diff-line'
        }
        return (
          <div key={fi} className="cv-diff-block">
            <div className="cv-diff-block__header">
              <span className="cv-diff-block__path">{file.path}</span>
              <span className="cv-diff-block__add">+{file.added}</span>
              <span className="cv-diff-block__del">-{file.removed}</span>
            </div>
            <pre className="cv-diff-block__hunk">
              {lines.map((line, i) => (
                <span key={i} className={cls(line)}>{line || ' '}{'\n'}</span>
              ))}
            </pre>
          </div>
        )
      })}
    </>
  )
}

/* ── ApplyPatchBlock ─────────────────────────────────────────────── */

function ApplyPatchBlock({ view }) {
  const failed = view.outputIsError
  const patch = extractApplyPatchText(view)
  return (
    <div className={`cv-message cv-message--tool${failed ? ' failed' : ''}`}>
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-tool-call__header">
          <span className={`cv-tool-call__verb${failed ? ' failed' : ''}`}>{failed ? 'Failed' : 'Applied'}</span>
          <span className="cv-tool-call__name">apply_patch</span>
        </div>
        <Diff patch={patch} />
      </div>
    </div>
  )
}

/* ── OpenCode event blocks ───────────────────────────────────────── */

function extractCheckpointDiff(payload) {
  if (!payload || typeof payload !== 'object') return ''
  // Patch checkpoints normally contain only a hash and file list. Render a
  // diff exclusively when a producer explicitly supplied one.
  return typeof payload.diff === 'string' ? payload.diff
    : (typeof payload.patch === 'string' ? payload.patch : '')
}

function FileCheckpointBlock({ row }) {
  const payload = row.payload || {}
  const files = Array.isArray(payload.files) ? payload.files.filter(f => typeof f === 'string') : []
  const hash = typeof payload.hash === 'string' ? payload.hash.slice(0, 12) : ''
  const diff = extractCheckpointDiff(payload)
  return (
    <div className="cv-message cv-message--checkpoint">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-checkpoint__header">
          <span>Checkpoint</span>{hash && <code>{hash}</code>}
          <span>{files.length} file{files.length === 1 ? '' : 's'} changed</span>
        </div>
        {files.length > 0 && <ul className="cv-checkpoint__files">{files.map((file, i) => <li key={i}>{file}</li>)}</ul>}
        {diff && <Diff patch={diff} />}
      </div>
    </div>
  )
}

function sanitizeRuntimeErrorMessage(value) {
  let message = oneLine(typeof value === 'string' ? value : '', 500)
  // The backend already sanitizes errors, but this boundary must never render
  // a copied request/response body or an obvious credential if an old capture
  // bypassed that path.
  // Request/response dumps may contain arbitrary private data. Once one is
  // embedded in an error, retain only the diagnostic text that precedes it.
  // This also accepts JSON-style quoted keys such as `"responseBody": ...`,
  // plus the spaced, hyphenated, and underscored forms emitted by transports.
  message = message.replace(/(?:^|[^A-Za-z0-9_])["']?(?:(?:request|response)[\s_-]*(?:body|headers)|headers)["']?\s*[:=].*$/i, '').trim()
  // Authorization values commonly have a scheme plus the credential. Redact
  // both, rather than only the scheme (for example, "Bearer secret"). Keys
  // may be JSON-quoted in copied header objects.
  message = message.replace(/(^|[^A-Za-z0-9_])["']?(authorization)["']?\s*[:=]\s*(?:(?:bearer|basic|token|digest)\s+)?(?:["'][^"']*["']|[^\s,;]+)/gi, (_, prefix, key) => `${prefix}${key}: [redacted]`)
  // Cookies can contain several credentials separated by semicolons, so
  // consume the remainder of the one-line error rather than leaving a later
  // cookie value visible. Other conventional key/value credential forms have
  // a single value and retain surrounding diagnostic text.
  message = message.replace(/(^|[^A-Za-z0-9_])["']?(cookie)["']?\s*[:=]\s*(?:["'][^"']*["']|.*)$/gi, (_, prefix, key) => `${prefix}${key}: [redacted]`)
  message = message.replace(/(^|[^A-Za-z0-9_])["']?(api[_ -]?key|x-api-key|access[_ -]?token|refresh[_ -]?token|token|password|secret)["']?\s*[:=]\s*(?:["'][^"']*["']|[^\s,;]+)/gi, (_, prefix, key) => `${prefix}${key}: [redacted]`)
  // Some transport errors omit the header name and include only a standard
  // authorization scheme followed by its credential.
  message = message.replace(/\b(bearer|basic)\s+(?:["'][^"']*["']|[^\s,;]+)/gi, (_, scheme) => `${scheme} [redacted]`)
  return message
}

const RUNTIME_LABELS = { codex: 'Codex', claude: 'Claude' }

function RuntimeErrorBlock({ row }) {
  const payload = row.payload || {}
  const runtime = RUNTIME_LABELS[payload.runtime] || 'OpenCode'
  const name = oneLine(typeof payload.name === 'string' ? payload.name : 'Runtime error', 100)
  const status = Number.isFinite(payload.statusCode) ? `status ${payload.statusCode}` : ''
  const message = sanitizeRuntimeErrorMessage(payload.message)
  return (
    <div className="cv-message cv-message--runtime-error" role="alert">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div className="cv-runtime-error__title">{runtime} failed{status ? ` · ${status}` : ''}</div>
        <div className="cv-runtime-error__name">{name}</div>
        {message && <div className="cv-runtime-error__message">{message}</div>}
      </div>
    </div>
  )
}

function CompactionBlock({ row }) {
  const payload = row.payload || {}
  return <div className="cv-compaction">Context compacted{payload.auto ? ' automatically' : ''}.</div>
}

/* ── ToolCluster ─────────────────────────────────────────────────── */

// ToolCluster groups any 2+ consecutive tool rows into one card. The header
// reads "Ran N tools" with per-status counts; collapsed it peeks at the latest
// tool with a "+N more" hint, expanded it lists every tool as its own
// collapsed row. Plan blocks, diffs and AskUserQuestion widgets are classified
// separately and never land here.
function ToolCluster({ views }) {
  const [expanded, setExpanded] = React.useState(false)
  const okCount = views.filter(v => v.toolResult && !v.outputIsError).length
  const failCount = views.filter(v => v.outputIsError).length
  const runCount = views.length - okCount - failCount
  const latest = views[views.length - 1]
  const latestGlyph = toolGlyph(latest)
  return (
    <div className="cv-message cv-message--tool cv-tool-cluster">
      <div className="cv-message__bullet" aria-hidden />
      <div className="cv-message__body">
        <div
          className="cv-tool-cluster__header cv-tool-call__header--clickable"
          onClick={() => setExpanded(v => !v)}
          role="button"
        >
          <span className="cv-tool-cluster__title">Ran {views.length} tool{views.length !== 1 ? 's' : ''}</span>
          {okCount > 0 && <span className="cv-tool-cluster__count-ok">{okCount} ok</span>}
          {failCount > 0 && <span className="cv-tool-cluster__count-fail">{failCount} failed</span>}
          {runCount > 0 && <span className="cv-tool-cluster__count-run">{runCount} running</span>}
          <span className="cv-tool-cluster__caret" aria-hidden>{expanded ? '▾' : '▸'}</span>
        </div>
        {expanded ? (
          <div className="cv-tool-cluster__rows">
            {views.map(v => <ToolRow key={messageKey(v.toolCall)} view={v} />)}
          </div>
        ) : (
          <div className="cv-tool-cluster__peek cv-tool-call__header">
            <span className={`cv-tool-call__glyph cv-tool-call__glyph--${latestGlyph.cls}`} aria-hidden>{latestGlyph.ch}</span>
            <span className={`cv-tool-call__verb${latest.outputIsError ? ' failed' : ''}`}>{toolVerb(latest)}</span>
            <span className="cv-tool-call__name">{latest.toolName || 'tool'}</span>
            {latest.argSummary && <span className="cv-tool-call__summary">{latest.argSummary}</span>}
            {views.length > 1 && (
              <span className="cv-tool-cluster__more">+{views.length - 1} more</span>
            )}
          </div>
        )}
      </div>
    </div>
  )
}

/* ── WorkingIndicator ────────────────────────────────────────────── */

function WorkingIndicator({ elapsedSeconds = 0, label = '' }) {
  const s = elapsedSeconds
  const elapsed = s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${s % 60}s`
  return (
    <div className="cv-working" aria-live="polite">
      <span className="cv-working__spinner" aria-hidden />
      <span>{label || 'Working'} … · {elapsed}</span>
    </div>
  )
}

/* ── LegacyConversation ──────────────────────────────────────────── */

function LegacyConversation({ cardId }) {
  const [content, setContent] = React.useState(null)
  const [err, setErr] = React.useState(null)
  const [loading, setLoading] = React.useState(true)

  React.useEffect(() => {
    let cancelled = false
    fetchLegacyConversation(cardId)
      .then(c => { if (!cancelled) { setContent(c.content || ''); setLoading(false) } })
      .catch(e => { if (!cancelled) { setErr(e.message); setLoading(false) } })
    return () => { cancelled = true }
  }, [cardId])

  if (loading) return <div className="cv-loading">loading legacy conversation…</div>
  if (err) return <div className="cv-error">legacy: {err}</div>
  return (
    <div className="cv-legacy">
      <div className="cv-legacy__notice">This conversation predates structured ingest. Showing raw text.</div>
      <pre className="cv-legacy__pre">{content || '(empty)'}</pre>
    </div>
  )
}

/* ── MessageList ─────────────────────────────────────────────────── */

function classifyRow(row, toolViews, showReasoning, suppressedEchoSeqs, hiddenDraftSeqs, submittedPlans) {
  const rowKey = `m-${messageKey(row)}`
  if (row.role === 'session_meta' || row.role === 'tool_result') return null
  if (row.role === 'opencode_todo') return { kind: 'opencode_todo', row, key: rowKey }
  if (row.role === 'file_checkpoint') return { kind: 'file_checkpoint', row, key: rowKey }
  if (row.role === 'runtime_error') return { kind: 'runtime_error', row, key: rowKey }
  if (row.role === 'compaction') return { kind: 'compaction', row, key: rowKey }
  if (row.role === 'user') return { kind: 'user', row, key: rowKey }
  if (row.role === 'assistant') {
    const rt = detectRuntime(row.payload)
    if (rt === 'claude') {
      const cls = classifyClaudeAssistant(row.payload)
      if (cls === 'reasoning') return showReasoning ? { kind: 'reasoning', row, key: rowKey } : null
      if (cls === 'empty') return null
    } else if (rt === 'codex') {
      if (suppressedEchoSeqs.has(row.seq)) return null
    }
    return { kind: 'assistant', row, key: rowKey }
  }
  if (row.role === 'reasoning') return showReasoning ? { kind: 'reasoning', row, key: rowKey } : null
  if (row.role === 'tool_call') {
    const view = toolViews.get(row.seq)
    if (!view || hiddenDraftSeqs.has(row.seq)) return null
    if (isExitPlanModeTool(view.toolName)) return { kind: 'plan', view, plan: submittedPlans.get(row.seq), key: rowKey }
    if (isAskUserQuestionTool(view.toolName)) return { kind: 'askuserquestion', view, key: rowKey }
    return { kind: view.toolName === 'apply_patch' ? 'apply_patch' : 'tool', view, key: rowKey }
  }
  return null
}

// coalesceToolClusters groups any 2+ consecutive tool rows into one cluster
// card. Only plain 'tool' items group — plan, askuserquestion and apply_patch
// keep rendering as their own rows.
function coalesceToolClusters(items) {
  const out = []
  let run = []
  const flush = () => {
    if (!run.length) return
    if (run.length >= 2) {
      out.push({ kind: 'tool_cluster', views: run.map(i => i.view), key: `cluster-${messageKey(run[0].view.toolCall)}-${messageKey(run[run.length - 1].view.toolCall)}` })
    } else {
      out.push(run[0])
    }
    run = []
  }
  for (const item of items) {
    if (item.kind === 'tool') { run.push(item); continue }
    flush()
    out.push(item)
  }
  flush()
  return out
}

// stampAvatars walks the coalesced items and marks which assistant message is
// the first after a user turn (the only one that renders the C avatar); all
// other rows keep the rail with an empty placeholder.
function stampAvatars(items) {
  let pendingLead = false
  return items.map(item => {
    if (item.kind === 'user') {
      pendingLead = true
      return item
    }
    if (item.kind === 'assistant') {
      if (pendingLead) {
        pendingLead = false
        return { ...item, lead: true }
      }
      return item
    }
    return item
  })
}

function RenderedItem({ item, answerUrl, latestQuestionKey, workerStartedAt, answeredMap }) {
  switch (item.kind) {
    case 'user': return <UserMessage row={item.row} />
    case 'assistant': return <AssistantMessage row={item.row} lead={item.lead} />
    case 'reasoning': return <Reasoning row={item.row} />
    case 'plan': return <PlanBlock view={item.view} plan={item.plan?.text} mayHaveChanged={item.plan?.mayHaveChanged} />
    case 'opencode_todo': return <OpencodeToDoBlock row={item.row} />
    case 'file_checkpoint': return <FileCheckpointBlock row={item.row} />
    case 'runtime_error': return <RuntimeErrorBlock row={item.row} />
    case 'compaction': return <CompactionBlock row={item.row} />
    case 'askuserquestion': return <AskUserQuestionWidget view={item.view} answerUrl={answerUrl} superseded={item.key !== latestQuestionKey} workerStartedAt={workerStartedAt} answeredMap={answeredMap} />
    case 'tool': return <ToolCall view={item.view} />
    case 'apply_patch': return <ApplyPatchBlock view={item.view} />
    case 'tool_cluster': return <ToolCluster views={item.views} />
    default: return null
  }
}

function MessageList({ messages, showReasoning, answerUrl, workerStartedAt, answeredMap }) {
  const items = React.useMemo(() => {
    // Find the highest seq among opencode_todo rows so earlier snapshots are
    // suppressed. Each state change appends a new snapshot row; only the last
    // is meaningful in the viewer.
    let lastTodoSeq = -1
    for (const row of messages) {
      if (row.role === 'opencode_todo' && row.seq > lastTodoSeq) lastTodoSeq = row.seq
    }
    const toolViews = buildToolCallViews(messages)
    const submittedPlans = resolveSubmittedPlans(toolViews)
    const suppressedEchoSeqs = collectSuppressedPlanEchoSeqs(messages, toolViews)
    const hiddenDraftSeqs = collectHiddenPlanDraftSeqs(toolViews)
    const raw = messages.map(row => {
      if (row.role === 'opencode_todo' && row.seq !== lastTodoSeq) return null
      return classifyRow(row, toolViews, showReasoning, suppressedEchoSeqs, hiddenDraftSeqs, submittedPlans)
    }).filter(Boolean)
    return stampAvatars(coalesceToolClusters(raw))
  }, [messages, showReasoning])

  // Only the last question asked can still be open: an unanswered one with a
  // later question after it was left behind by an earlier session.
  const latestQuestionKey = items.reduce((key, item) => item.kind === 'askuserquestion' ? item.key : key, null)

  return (
    <div className="cv-message-list">
      {items.map(item => <RenderedItem key={item.key} item={item} answerUrl={answerUrl} latestQuestionKey={latestQuestionKey} workerStartedAt={workerStartedAt} answeredMap={answeredMap} />)}
    </div>
  )
}

/* ── InlineConversationViewer ────────────────────────────────────── */

function InlineConversationViewer({ cardId, showReasoning, dark, messagesUrl, extraMessages, onMessages, onWorking, onViewportScroll, sessionId, answerUrl, workerStartedAt, answeredMap, mobile, bottomClearance }) {
  const { messages, loading, error, working, legacyFallback } = useMessages(cardId, messagesUrl)

  React.useEffect(() => {
    if (onMessages) onMessages(messages)
  }, [messages]) // eslint-disable-line react-hooks/exhaustive-deps

  React.useEffect(() => {
    if (onWorking) onWorking(working)
  }, [working]) // eslint-disable-line react-hooks/exhaustive-deps

  const displayMessages = extraMessages && extraMessages.length > 0
    ? [...messages, ...extraMessages.map(normalizeDirectorRow)]
    : messages

  const shellRef = React.useRef(null)
  // true = follow bottom; updated from scroll handler without causing re-renders
  const stuckRef = React.useRef(true)
  const [showJump, setShowJump] = React.useState(false)

  const scrollToBottom = React.useCallback(() => {
    const el = shellRef.current
    if (!el) return
    el.scrollTop = el.scrollHeight
    stuckRef.current = true
    setShowJump(false)
  }, [])

  const handleScroll = React.useCallback(() => {
    const el = shellRef.current
    if (!el) return
    const stuck = (el.scrollHeight - el.scrollTop - el.clientHeight) <= 32
    if (stuck !== stuckRef.current) {
      stuckRef.current = stuck
      setShowJump(!stuck)
    }
    if (onViewportScroll) onViewportScroll(el.scrollTop)
  }, [onViewportScroll])

  // Autoscroll when messages arrive, if stuck to bottom
  React.useEffect(() => {
    if (stuckRef.current) scrollToBottom()
  }, [displayMessages.length, scrollToBottom])

  if (legacyFallback && !messagesUrl) {
    return (
      <div className={`cv-shell${dark ? ' cv-dark' : ''}`}>
        <LegacyConversation cardId={cardId} />
      </div>
    )
  }

  return (
    <div
      ref={shellRef}
      className={`cv-shell${dark ? ' cv-dark' : ''}${mobile ? ' cv-mobile' : ''}`}
      onScroll={handleScroll}
      style={mobile && bottomClearance > 0 ? { paddingBottom: bottomClearance } : undefined}
    >
      {error && <div className="cv-error">poll: {error}</div>}
      {loading && displayMessages.length === 0 && (
        <div className="cv-loading">loading conversation…</div>
      )}
      <MessageList messages={displayMessages} showReasoning={showReasoning} answerUrl={answerUrl} workerStartedAt={workerStartedAt} answeredMap={answeredMap} />
      {working?.active && <WorkingIndicator elapsedSeconds={working.elapsedSeconds} label={working.label} />}
      {showJump && (
        <button
          className="cv-jump-to-latest"
          data-testid="cv-jump-to-latest"
          onClick={scrollToBottom}
        >↓ jump to latest</button>
      )}
    </div>
  )
}


Object.assign(window, {
  InlineConversationViewer,
  orchaConversationMessageKey: messageKey,
  orchaSanitizeRuntimeErrorMessage: sanitizeRuntimeErrorMessage,
})
