const SEARCH_STATUS_COLORS = {
  running:   'var(--ok)',
  input:     'var(--warn)',
  quota:     'var(--warn)',
  attention: 'var(--bad)',
  review:    'var(--review)',
  done:      'var(--fg-faint)',
  idle:      'var(--fg-faint)',
};

const SEARCH_STATUS_LABELS = {
  running:   'running',
  input:     'awaiting input',
  quota:     'waiting for quota',
  attention: 'attention',
  review:    'review',
  done:      'done',
};

function highlight(text, query) {
  if (!query) return <span>{text}</span>;
  const idx = text.toLowerCase().indexOf(query.toLowerCase());
  if (idx === -1) return <span>{text}</span>;
  return (
    <span>
      {text.slice(0, idx)}
      <mark style={{ background: 'var(--accent-bg)', color: 'var(--accent)', borderRadius: 2, padding: '0 1px' }}>
        {text.slice(idx, idx + query.length)}
      </mark>
      {text.slice(idx + query.length)}
    </span>
  );
}

function AgentSearch({ onSelect }) {
  const [query, setQuery]         = React.useState('');
  const [focused, setFocused]     = React.useState(false);
  const [activeIdx, setActiveIdx] = React.useState(-1);
  const [results, setResults]     = React.useState([]);
  const [error, setError]         = React.useState(null);
  const inputRef    = React.useRef(null);
  const listRef     = React.useRef(null);
  const blurTimer   = React.useRef(null);

  const open = focused;

  // Fetch results from backend with 120ms debounce; abort on query change or blur.
  React.useEffect(() => {
    if (!focused) return;

    const controller = new AbortController();
    setError(null);

    const timer = setTimeout(async () => {
      try {
        const resp = await fetch(
          `/api/agents/search?q=${encodeURIComponent(query)}&limit=50`,
          { signal: controller.signal, cache: 'no-store' }
        );
        const data = await resp.json().catch(() => ({}));
        if (controller.signal.aborted) return;
        if (!resp.ok) throw new Error(data.error || ('HTTP ' + resp.status));
        setResults(Array.isArray(data.results) ? data.results : []);
      } catch (e) {
        if (e.name === 'AbortError') return;
        setError(e.message || String(e));
      }
    }, 120);

    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [query, focused]);

  function onKeyDown(e) {
    if (!open) return;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setActiveIdx(i => Math.min(i + 1, results.length - 1));
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      setActiveIdx(i => Math.max(i - 1, -1));
    } else if (e.key === 'Enter') {
      if (activeIdx >= 0 && results[activeIdx]) {
        onSelect && onSelect(results[activeIdx]);
        setQuery('');
        setFocused(false);
        setActiveIdx(-1);
      }
    } else if (e.key === 'Escape') {
      setFocused(false);
      setActiveIdx(-1);
      inputRef.current?.blur();
    }
  }

  React.useEffect(() => {
    if (activeIdx < 0 || !listRef.current) return;
    const items = listRef.current.querySelectorAll('[data-result-item]');
    if (items[activeIdx]) {
      const el = items[activeIdx];
      const parent = listRef.current;
      const elTop = el.offsetTop;
      const elBot = elTop + el.offsetHeight;
      if (elBot > parent.scrollTop + parent.clientHeight) {
        parent.scrollTop = elBot - parent.clientHeight;
      } else if (elTop < parent.scrollTop) {
        parent.scrollTop = elTop;
      }
    }
  }, [activeIdx]);

  React.useEffect(() => { setActiveIdx(-1); }, [query]);

  const isActive = focused || query.length > 0;

  return (
    <div style={{ position: 'relative', padding: '0 8px', marginBottom: 4 }}>

      {/* Input */}
      <div style={{
        display: 'flex', alignItems: 'center', gap: 5,
        background: isActive ? 'var(--bg-card)' : 'var(--bg-panel-2)',
        border: `1px solid ${isActive ? 'var(--accent-bd)' : 'var(--rule-strong)'}`,
        borderRadius: 4,
        padding: '4px 8px',
        transition: 'all 0.12s ease',
        boxShadow: isActive ? '0 0 0 2px var(--accent-bg)' : 'none',
      }}>
        <svg width="10" height="10" viewBox="0 0 10 10" fill="none" style={{ flexShrink: 0, opacity: isActive ? 0.6 : 0.4 }}>
          <circle cx="4" cy="4" r="2.8" stroke={isActive ? 'var(--accent)' : 'var(--fg-soft)'} strokeWidth="1.2"/>
          <line x1="6.2" y1="6.2" x2="9" y2="9" stroke={isActive ? 'var(--accent)' : 'var(--fg-soft)'} strokeWidth="1.2" strokeLinecap="round"/>
        </svg>

        <input
          ref={inputRef}
          data-testid="agent-search-input"
          value={query}
          onChange={e => setQuery(e.target.value)}
          onFocus={() => { if (blurTimer.current) clearTimeout(blurTimer.current); setFocused(true); }}
          onBlur={() => { blurTimer.current = setTimeout(() => setFocused(false), 150); }}
          onKeyDown={onKeyDown}
          placeholder="Search previous..."
          style={{
            flex: 1, border: 'none', outline: 'none',
            background: 'transparent',
            fontFamily: 'JetBrains Mono, monospace',
            fontSize: 11,
            color: 'var(--fg)',
            lineHeight: 1.4,
            minWidth: 0,
          }}
        />

        {query && (
          <button
            onMouseDown={e => { e.preventDefault(); setQuery(''); inputRef.current?.focus(); }}
            style={{
              border: 'none', background: 'none', cursor: 'pointer',
              padding: '0 1px', color: 'var(--fg-faint)', fontSize: 11, lineHeight: 1,
              display: 'flex', alignItems: 'center',
            }}
          >
            <svg width="9" height="9" viewBox="0 0 9 9" fill="none">
              <line x1="1.5" y1="1.5" x2="7.5" y2="7.5" stroke="var(--fg-faint)" strokeWidth="1.4" strokeLinecap="round"/>
              <line x1="7.5" y1="1.5" x2="1.5" y2="7.5" stroke="var(--fg-faint)" strokeWidth="1.4" strokeLinecap="round"/>
            </svg>
          </button>
        )}
      </div>

      {/* Dropdown */}
      {open && (
        <div
          data-testid="agent-search-dropdown"
          style={{
            position: 'absolute',
            top: 'calc(100% + 3px)',
            left: 8, right: 8,
            background: 'var(--bg-card)',
            border: '1px solid var(--rule-strong)',
            borderRadius: 4,
            boxShadow: '0 4px 14px rgba(39,40,34,0.12), 0 1px 3px rgba(39,40,34,0.08)',
            zIndex: 100,
            overflow: 'hidden',
            animation: 'slideDown 0.1s ease',
          }}
        >
          {/* Header */}
          <div style={{
            padding: '5px 10px 4px',
            borderBottom: '1px solid var(--rule)',
            display: 'flex', alignItems: 'center', justifyContent: 'space-between',
          }}>
            <span style={{
              fontFamily: 'IBM Plex Sans, sans-serif',
              fontSize: 9, fontWeight: 500,
              letterSpacing: '0.1em', textTransform: 'uppercase',
              color: 'var(--fg-faint)',
            }}>
              {query ? `${results.length} result${results.length !== 1 ? 's' : ''}` : 'Recent'}
            </span>
            <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 9, color: 'var(--fg-ghost)' }}>esc to close</span>
          </div>

          {/* Results list */}
          <div ref={listRef} style={{ maxHeight: 220, overflowY: 'auto' }}>
            {error ? (
              <div style={{
                padding: '14px 10px',
                fontFamily: 'JetBrains Mono, monospace',
                fontSize: 11, color: 'var(--fg-ghost)',
                textAlign: 'center',
              }}>
                search unavailable
              </div>
            ) : results.length === 0 && query ? (
              <div style={{
                padding: '14px 10px',
                fontFamily: 'JetBrains Mono, monospace',
                fontSize: 11, color: 'var(--fg-ghost)',
                textAlign: 'center',
              }}>
                no match for "{query}"
              </div>
            ) : results.map((agent, i) => {
              const isHighlighted = i === activeIdx;
              const dotColor = SEARCH_STATUS_COLORS[agent.status] || 'var(--fg-faint)';

              return (
                <div
                  key={agent.id}
                  data-result-item
                  data-testid="agent-search-result"
                  data-agent-id={agent.id}
                  onMouseEnter={() => setActiveIdx(i)}
                  onMouseDown={() => { onSelect && onSelect(agent); setQuery(''); setFocused(false); setActiveIdx(-1); }}
                  style={{
                    padding: '6px 10px',
                    display: 'flex', flexDirection: 'column', gap: 2,
                    cursor: 'pointer',
                    background: isHighlighted ? 'var(--bg-panel)' : 'transparent',
                    borderBottom: i < results.length - 1 ? '1px solid var(--rule-soft)' : 'none',
                    transition: 'background 0.08s',
                  }}
                >
                  {/* ID row */}
                  <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                    <span style={{
                      width: 5, height: 5, borderRadius: '50%',
                      background: dotColor, flexShrink: 0,
                      opacity: agent.status === 'done' ? 0.5 : 1,
                    }} />
                    <span style={{
                      fontFamily: 'JetBrains Mono, monospace',
                      fontSize: 11, fontWeight: 500,
                      color: agent.status === 'done' ? 'var(--fg-faint)' : 'var(--fg)',
                      letterSpacing: '-0.01em',
                    }}>
                      {highlight(agent.id, query)}
                    </span>
                    <span style={{
                      fontFamily: 'JetBrains Mono, monospace',
                      fontSize: 9, color: dotColor,
                      opacity: agent.status === 'done' ? 0.6 : 1,
                      marginLeft: 'auto',
                    }}>
                      {SEARCH_STATUS_LABELS[agent.status]}
                    </span>
                  </div>

                  {/* Title row */}
                  <div style={{
                    fontFamily: 'IBM Plex Sans, sans-serif',
                    fontSize: 11,
                    color: agent.status === 'done' ? 'var(--fg-faint)' : 'var(--fg-soft)',
                    paddingLeft: 11,
                    whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis',
                    lineHeight: 1.3,
                  }}>
                    {highlight(agent.title, query)}
                  </div>
                </div>
              );
            })}
          </div>

          {/* Footer hint */}
          <div style={{
            padding: '4px 10px',
            borderTop: '1px solid var(--rule-soft)',
            display: 'flex', gap: 10, alignItems: 'center',
          }}>
            {[['↑↓', 'navigate'], ['↵', 'open']].map(([key, label]) => (
              <div key={key} style={{ display: 'flex', gap: 4, alignItems: 'center' }}>
                <kbd style={{
                  fontFamily: 'JetBrains Mono, monospace',
                  fontSize: 9, color: 'var(--fg-soft)',
                  background: 'var(--bg-panel)', border: '1px solid var(--rule-strong)',
                  borderRadius: 2, padding: '1px 4px', lineHeight: 1.5,
                }}>{key}</kbd>
                <span style={{ fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 9, color: 'var(--fg-ghost)' }}>{label}</span>
              </div>
            ))}
          </div>
        </div>
      )}
    </div>
  );
}

Object.assign(window, { AgentSearch });
