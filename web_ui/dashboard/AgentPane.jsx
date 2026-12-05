/**
 * AgentPane — tmux-style window housing the inline conversation viewer.
 * The reasoning toggle lives in the titlebar; InlineConversationViewer
 * (loaded from conversation/viewer.js) owns all message rendering.
 * All colors come from theme.css tokens, so the pane follows data-theme.
 */

const REASONING_KEY = 'orcha:viewer:showReasoning'

function readShowReasoning() {
  try {
    const v = localStorage.getItem(REASONING_KEY)
    if (v === null) return false   // default OFF (no-key-set)
    return v !== '0'
  } catch { return false }
}

// When the worker behind answerUrl started: questions asked before then belong
// to an earlier session. null while unknown.
function useWorkerStartedAt(answerUrl) {
  const [state, setState] = React.useState({ url: null, startedAt: null })
  React.useEffect(() => {
    if (!answerUrl) return
    let cancelled = false
    let timer = null
    async function tick() {
      let startedAt = null
      try {
        const resp = await fetch(answerUrl, { cache: 'no-store' })
        if (resp.ok) startedAt = (await resp.json()).started_at
      } catch {}
      if (cancelled) return
      setState({ url: answerUrl, startedAt })
      timer = window.setTimeout(tick, 3000)
    }
    tick()
    return () => { cancelled = true; window.clearTimeout(timer) }
  }, [answerUrl])
  return state.url === answerUrl ? state.startedAt : null
}

// Archived panes must never render an input — locked by tests in agent-search e2e (card 4).
function AgentPane({ issue, window: win, terminalDark = true, cardId, readOnly = true, archived = false }) {
  const dark = terminalDark

  const [showReasoning, setShowReasoning] = React.useState(readShowReasoning)

  function toggleReasoning() {
    setShowReasoning(prev => {
      const next = !prev
      try { localStorage.setItem(REASONING_KEY, next ? '1' : '0') } catch {}
      return next
    })
  }

  const showViewer = !!cardId
  // Archived panes have no live window, so their questions are read-only.
  const answerUrl = !archived && win ? `/api/agents/${encodeURIComponent(win)}/answer-question` : null
  const workerStartedAt = useWorkerStartedAt(answerUrl)

  return (
    <div className={`ansi-pane ${dark ? 'dark' : 'light'}`} data-readonly={String(readOnly)} style={{
      background: 'var(--bg-panel-2)',
      border: '1px solid var(--rule)',
      borderRadius: 4,
      overflow: 'hidden',
      display: 'flex', flexDirection: 'column',
      height: '100%',
      minHeight: 0,
      fontFamily: 'JetBrains Mono, monospace',
      boxShadow: 'var(--shadow-sm)',
    }}>
      {/* Titlebar */}
      <div style={{
        background: 'var(--bg-chrome)',
        borderBottom: '1px solid var(--rule)',
        padding: '5px 10px',
        display: 'flex', alignItems: 'center', gap: 8,
        flexShrink: 0,
      }}>
        <span style={{ fontSize: 10, color: 'var(--fg-soft)' }}>tmux</span>
        <span style={{ fontSize: 10, color: 'var(--fg-faint)' }}>›</span>
        <span style={{ fontSize: 10, color: 'var(--fg-mid)' }}>{win || 'orcha:0'}</span>
        {issue && (
          <>
            <span style={{ fontSize: 10, color: 'var(--fg-faint)' }}>·</span>
            <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--accent)', fontWeight: 500 }}>{issue.id}</span>
            <StatusBadge status={issue.status} />
          </>
        )}
        <div style={{ flex: 1 }} />
        {showViewer && !archived && (
          <label style={{
            display: 'inline-flex', alignItems: 'center', gap: 5,
            fontFamily: 'IBM Plex Sans, sans-serif',
            fontSize: 10,
            color: 'var(--fg-mid)',
            cursor: 'pointer',
            userSelect: 'none',
          }}>
            <input
              type="checkbox"
              checked={showReasoning}
              onChange={toggleReasoning}
              data-testid="show-reasoning-checkbox"
              style={{ accentColor: 'var(--accent)' }}
            />
            show reasoning
          </label>
        )}
        {issue && <RuntimeChip runtime={issue.runtime} />}
        {issue && <ModelChip model={issue.model} />}
        {issue && <EffortChip effort={issue.effort} />}
        {issue && <FallbackPill fallback={issue.fallback} fallbackFor={issue.fallbackFor} />}
      </div>

      {/* Pane output */}
      <div data-testid="agent-pane-output" style={{
        flex: 1, minHeight: 120, overflow: 'hidden', display: 'flex', flexDirection: 'column', padding: '4px 8px',
      }}>
        {showViewer ? (
          <InlineConversationViewer
            cardId={cardId}
            answerUrl={answerUrl}
            workerStartedAt={workerStartedAt}
            showReasoning={showReasoning}
            dark={dark}
          />
        ) : (
          <div style={{
            fontFamily: 'JetBrains Mono, monospace',
            fontSize: 12,
            color: 'var(--fg-soft)',
            fontStyle: 'italic',
            padding: '8px 4px',
          }}>
            {issue ? 'No output yet' : 'No active agent'}
          </div>
        )}
      </div>
    </div>
  )
}

Object.assign(window, { AgentPane })
