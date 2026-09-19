/**
 * AgentPane — tmux-style window housing the inline conversation viewer.
 * The reasoning toggle lives in the titlebar; InlineConversationViewer
 * (loaded from conversation/viewer.js) owns all message rendering.
 */

const REASONING_KEY = 'orcha:viewer:showReasoning'

function readShowReasoning() {
  try {
    const v = localStorage.getItem(REASONING_KEY)
    if (v === null) return false   // default OFF (no-key-set)
    return v !== '0'
  } catch { return false }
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

  // Light tinted: cool slate terminal feel (iTerm2/Alacritty-inspired)
  const tint = {
    bg:        '#EEF1F5',
    titlebar:  '#E2E8F0',
    border:    '#B8C4D4',
    borderBot: '#C8D4E4',
    labelColor:'#7A8A9C',
    sepColor:  '#A0B0C4',
    textSec:   '#5A6878',
  }

  const showViewer = !!cardId

  return (
    <div className={`ansi-pane ${dark ? 'dark' : 'light'}`} data-readonly={String(readOnly)} style={{
      background: dark ? '#272822' : tint.bg,
      border: `1px solid ${dark ? '#3E3D32' : tint.border}`,
      borderRadius: 4,
      overflow: 'hidden',
      display: 'flex', flexDirection: 'column',
      height: '100%',
      minHeight: 0,
      fontFamily: 'JetBrains Mono, monospace',
      boxShadow: dark ? '0 1px 3px rgba(39,40,34,0.08)' : `0 1px 4px rgba(10,100,130,0.10)`,
    }}>
      {/* Titlebar */}
      <div style={{
        background: dark ? '#3E3D32' : tint.titlebar,
        borderBottom: `1px solid ${dark ? '#1a1a14' : tint.borderBot}`,
        padding: '5px 10px',
        display: 'flex', alignItems: 'center', gap: 8,
        flexShrink: 0,
      }}>
        <span style={{ fontSize: 10, color: dark ? '#75715E' : tint.labelColor }}>tmux</span>
        <span style={{ fontSize: 10, color: dark ? '#555' : tint.sepColor }}>›</span>
        <span style={{ fontSize: 10, color: dark ? '#A6A198' : tint.textSec }}>{win || 'orcha:0'}</span>
        {issue && (
          <>
            <span style={{ fontSize: 10, color: dark ? '#555' : tint.sepColor }}>·</span>
            <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: dark ? '#A6E22E' : '#0A7FA3', fontWeight: 500 }}>{issue.id}</span>
            <StatusBadge status={issue.status} />
          </>
        )}
        <div style={{ flex: 1 }} />
        {showViewer && !archived && (
          <label style={{
            display: 'inline-flex', alignItems: 'center', gap: 5,
            fontFamily: 'IBM Plex Sans, sans-serif',
            fontSize: 10,
            color: dark ? '#A6A198' : tint.textSec,
            cursor: 'pointer',
            userSelect: 'none',
          }}>
            <input
              type="checkbox"
              checked={showReasoning}
              onChange={toggleReasoning}
              data-testid="show-reasoning-checkbox"
              style={{ accentColor: dark ? '#A6E22E' : '#0A7FA3' }}
            />
            show reasoning
          </label>
        )}
        {issue && <RuntimeChip runtime={issue.runtime} />}
        {issue && <ModelChip model={issue.model} />}
        {issue && <EffortChip effort={issue.effort} />}
      </div>

      {/* Pane output */}
      <div data-testid="agent-pane-output" style={{
        flex: 1, minHeight: 120, overflow: 'hidden', display: 'flex', flexDirection: 'column', padding: '4px 8px',
      }}>
        {showViewer ? (
          <InlineConversationViewer
            cardId={cardId}
            showReasoning={showReasoning}
            dark={dark}
          />
        ) : (
          <div style={{
            fontFamily: 'JetBrains Mono, monospace',
            fontSize: 12,
            color: dark ? '#555' : tint.labelColor,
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
