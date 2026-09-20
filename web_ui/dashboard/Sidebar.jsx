/**
 * Sidebar — Slack-inspired: pinned views on top, agent channels below
 */

const PINNED_ITEMS = [
  { id: 'status', label: 'Status' },
];

const WINDOW_STATUS_COLORS = {
  running:   'var(--ok)',
  attention: 'var(--bad)',
  review:    'var(--review)',
  idle:      'var(--fg-faint)',
};

function Sidebar({ active, onNav, project, daemonRunning, agents, error, archivedTab, onSelectArchived, directors, onRenameSession, isMobile, drawerOpen, onCloseDrawer, stats, usage }) {
  const [hoveredId, setHoveredId] = React.useState(null);
  const [editingId, setEditingId] = React.useState(null);
  const [draftLabel, setDraftLabel] = React.useState('');
  const commitInFlightRef = React.useRef(false);
  const [buildVersion, setBuildVersion] = React.useState(null);
  React.useEffect(() => {
    fetch('/api/version', { cache: 'no-store' })
      .then(r => r.json())
      .then(d => setBuildVersion(`v${d.version} (${d.commit})`))
      .catch(() => {});
  }, []);

  function startEdit(e, session) {
    e.stopPropagation();
    // Suppress any blur-triggered commit from the previously-edited input.
    // The flag is reset asynchronously so it doesn't block commits on the new input.
    commitInFlightRef.current = true;
    Promise.resolve().then(() => { commitInFlightRef.current = false; });
    setEditingId(session.id);
    setDraftLabel(session.label || '');
  }

  function cancelEdit() {
    commitInFlightRef.current = false;
    setEditingId(null);
    setDraftLabel('');
  }

  function commitEdit(session) {
    if (commitInFlightRef.current) return;
    if (!onRenameSession) { cancelEdit(); return; }
    commitInFlightRef.current = true;
    onRenameSession(session.id, draftLabel)
      .then(() => { setEditingId(null); setDraftLabel(''); })
      .catch(() => { cancelEdit(); })
      .finally(() => { commitInFlightRef.current = false; });
  }

  if (isMobile) {
    return drawerOpen ? <MobileDrawer
      active={active} onNav={onNav} project={project} daemonRunning={daemonRunning}
      agents={agents} error={error} archivedTab={archivedTab} onSelectArchived={onSelectArchived}
      directors={directors} onRenameSession={onRenameSession} buildVersion={buildVersion}
      onClose={onCloseDrawer} stats={stats} usage={usage}
    /> : null;
  }

  return (
    <div style={{
      width: 200, flexShrink: 0,
      background: 'var(--bg-panel)',
      borderRight: '1px solid var(--rule)',
      display: 'flex', flexDirection: 'column',
      height: '100%',
    }}>
      {/* Logo */}
      <div style={{ padding: '14px 16px 12px', borderBottom: '1px solid var(--rule)' }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <span style={{ display: 'flex', alignItems: 'center', gap: 6, fontFamily: 'JetBrains Mono, monospace', fontSize: 13, fontWeight: 700, color: 'var(--accent)', letterSpacing: '-0.01em' }}><img src="favicon.svg" width="18" height="18" alt="" />{project}</span>
          <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-faint)', marginLeft: 'auto' }}>{buildVersion || 'v…'}</span>
        </div>
        <div style={{ marginTop: 4, display: 'flex', alignItems: 'center', gap: 5 }}>
          <span style={{ width: 5, height: 5, borderRadius: '50%', background: daemonRunning ? 'var(--ok)' : 'var(--bad)', flexShrink: 0 }} />
          <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-faint)' }}>
            {daemonRunning ? 'daemon running' : 'daemon stopped'}
          </span>
        </div>
      </div>

      {/* Pinned views */}
      <div style={{ padding: '8px 8px 4px' }}>
        {PINNED_ITEMS.map(item => {
          const isActive = active === item.id;
          return (
            <div
              key={item.id}
              onClick={() => onNav(item.id)}
              style={{
                padding: '6px 10px',
                borderRadius: 4,
                marginBottom: 2,
                fontSize: 13,
                fontFamily: 'IBM Plex Sans, sans-serif',
                fontWeight: 500,
                color: isActive ? 'var(--fg)' : 'var(--fg-mid)',
                background: isActive ? 'var(--rule-strong)' : 'var(--bg-panel-2)',
                border: isActive ? '1px solid var(--rule-strong)' : '1px solid transparent',
                cursor: 'pointer',
                transition: 'all 0.1s',
                display: 'flex', alignItems: 'center', gap: 7,
              }}
            >
              <span style={{ width: 6, height: 6, borderRadius: 2, background: isActive ? 'var(--accent)' : 'var(--fg-faint)', flexShrink: 0 }} />
              {item.label}
            </div>
          );
        })}
      </div>

      {/* Director section */}
      <div style={{ padding: '8px 8px 4px' }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', padding: '0 6px', marginBottom: 4 }}>
          <span style={{ fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.1em', textTransform: 'uppercase', userSelect: 'none' }}>Director</span>
          <span
            onClick={() => onNav('director')}
            style={{ fontSize: 13, color: 'var(--fg-faint)', cursor: 'pointer', lineHeight: 1, padding: '0 2px', userSelect: 'none' }}
            title="New director session"
          >+</span>
        </div>
        {/* + New session row */}
        <div
          onClick={() => onNav('director')}
          style={{
            padding: '5px 8px',
            borderRadius: 4,
            marginBottom: 2,
            fontSize: 12,
            fontFamily: 'JetBrains Mono, monospace',
            fontWeight: 400,
            color: 'var(--fg-faint)',
            background: 'transparent',
            cursor: 'pointer',
            display: 'flex', alignItems: 'center', gap: 6,
          }}
        >
          <span style={{ fontSize: 13, lineHeight: 1 }}>＋</span>
          New session
        </div>
        {/* Director session rows */}
        {(directors || []).map(session => {
          const isActive = active === `director:${session.id}`;
          const isAttention = session.windowStatus === 'attention';
          const dotColor = WINDOW_STATUS_COLORS[session.windowStatus] || 'var(--fg-faint)';
          const isEditing = editingId === session.id;
          return (
            <div
              key={session.id}
              onClick={() => { if (!isEditing) onNav(`director:${session.id}`); }}
              onMouseEnter={() => setHoveredId(session.id)}
              onMouseLeave={() => setHoveredId(null)}
              style={{
                padding: '5px 8px',
                borderRadius: 4,
                marginBottom: 1,
                fontSize: 12,
                fontFamily: 'JetBrains Mono, monospace',
                color: isAttention ? 'var(--warn)' : isActive ? 'var(--fg)' : 'var(--fg-soft)',
                background: isAttention ? 'var(--warn-bg)'
                  : isActive ? 'var(--bg-panel-2)'
                  : session.windowStatus === 'running' ? 'var(--ok-bg)'
                  : 'transparent',
                border: isActive && isAttention ? '2px solid var(--warn-bd)' : isAttention ? '1px solid var(--warn-bd)' : '1px solid transparent',
                cursor: 'pointer',
                transition: 'background 0.1s',
                display: 'flex', alignItems: 'center', gap: 6,
              }}
            >
              <span style={{
                width: 5, height: 5, borderRadius: '50%',
                background: dotColor, flexShrink: 0,
                animation: isAttention ? 'blink 1.4s infinite' : 'none',
              }} />
              {isEditing ? (
                <input
                  autoFocus
                  value={draftLabel}
                  onChange={e => setDraftLabel(e.target.value)}
                  onClick={e => e.stopPropagation()}
                  onMouseDown={e => e.stopPropagation()}
                  onKeyDown={e => {
                    if (e.key === 'Enter') { e.preventDefault(); commitEdit(session); }
                    if (e.key === 'Escape') { e.preventDefault(); cancelEdit(); }
                  }}
                  onBlur={() => commitEdit(session)}
                  style={{
                    flex: 1,
                    fontFamily: 'JetBrains Mono, monospace',
                    fontSize: 12,
                    background: 'transparent',
                    border: 'none',
                    outline: 'none',
                    color: 'inherit',
                    padding: 0,
                    minWidth: 0,
                  }}
                />
              ) : (
                <>
                  <span title={session.label || ''} style={{ flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', minWidth: 0 }}>
                    {session.label || `Director · ${session.id}`}
                  </span>
                  {hoveredId === session.id && (
                    <span
                      onClick={e => startEdit(e, session)}
                      title="Rename session"
                      style={{ fontSize: 13, color: 'var(--fg-faint)', cursor: 'pointer', lineHeight: 1, padding: '0 2px', userSelect: 'none', flexShrink: 0 }}
                    >✎</span>
                  )}
                </>
              )}
            </div>
          );
        })}
      </div>

      {/* Agents section */}
      <div style={{ flex: 1, overflow: 'hidden', display: 'flex', flexDirection: 'column', padding: '8px 0 0' }}>
        <div style={{ fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.1em', textTransform: 'uppercase', padding: '0 14px', marginBottom: 5, userSelect: 'none' }}>
          Agents
        </div>
        <AgentSearch onSelect={agent => {
          onSelectArchived && onSelectArchived(agent);
        }} />
        <div style={{ flex: 1, overflowY: 'auto', padding: '0 8px' }}>
          {error && (
            <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)', padding: '6px 8px' }}>
              error
            </div>
          )}
          {!error && (agents || []).length === 0 && (
            <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-faint)', padding: '6px 8px' }}>
              no windows
            </div>
          )}
          {(agents || []).map(agent => {
            const isActive = active === `agent:${agent.id}`;
            const dotColor = WINDOW_STATUS_COLORS[agent.status] || 'var(--fg-faint)';
            return (
              <div
                key={agent.id}
                onClick={() => onNav(`agent:${agent.id}`)}
                style={{
                  padding: '5px 8px',
                  borderRadius: 4,
                  marginBottom: 1,
                  fontSize: 12,
                  fontFamily: 'JetBrains Mono, monospace',
                  color: isActive ? 'var(--fg)' : agent.status === 'attention' ? 'var(--bad)' : 'var(--fg-soft)',
                  background: isActive ? 'var(--bg-panel-2)' : agent.status === 'running' ? 'var(--ok-bg)' : 'transparent',
                  cursor: 'pointer',
                  transition: 'background 0.1s',
                  display: 'flex', alignItems: 'center', gap: 6,
                }}
              >
                <span style={{ width: 5, height: 5, borderRadius: '50%', background: dotColor, flexShrink: 0 }} />
                {agent.id}
              </div>
            );
          })}

          {/* Ephemeral archived tab — appears when an archived agent is selected */}
          {archivedTab && (
            <div
              data-testid="archived-tab"
              data-archived-id={archivedTab.id}
              onClick={() => onNav('archived:' + archivedTab.id)}
              style={{
                padding: '5px 8px',
                borderRadius: 4,
                marginBottom: 1,
                fontSize: 12,
                fontFamily: 'JetBrains Mono, monospace',
                color: active === 'archived:' + archivedTab.id ? 'var(--fg)' : 'var(--fg-faint)',
                background: active === 'archived:' + archivedTab.id ? 'var(--bg-panel-2)' : 'transparent',
                cursor: 'pointer',
                transition: 'background 0.1s',
                display: 'flex', alignItems: 'center', gap: 6,
              }}
            >
              <span style={{ width: 5, height: 5, borderRadius: '50%', background: 'var(--fg-faint)', flexShrink: 0 }} />
              <span style={{ flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', minWidth: 0 }}>
                {archivedTab.id}
              </span>
              <span style={{
                fontFamily: 'IBM Plex Sans, sans-serif',
                fontSize: 9, fontWeight: 500,
                letterSpacing: '0.08em', textTransform: 'uppercase',
                color: 'var(--fg-faint)',
                flexShrink: 0,
              }}>archived</span>
            </div>
          )}
        </div>
      </div>

      {/* Footer */}
      <div style={{ padding: '10px 16px', borderTop: '1px solid var(--rule)' }}>
        <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-ghost)' }}>{buildVersion || 'v…'}</div>
      </div>
    </div>
  );
}

function MobileDrawer({ active, onNav, project, daemonRunning, agents, error, archivedTab, onSelectArchived, directors, onRenameSession, buildVersion, onClose, stats, usage }) {
  const [editingId, setEditingId] = React.useState(null);
  const [draftLabel, setDraftLabel] = React.useState('');
  const startRef = React.useRef(null);
  const longPressRef = React.useRef(null);
  const longPressedRef = React.useRef(false);
  const pressStartRef = React.useRef(null);
  const pressMovedRef = React.useRef(false);
  const usageParts = [];
  if (usage?.codex && (typeof usage.codex.fiveHour === 'number' || typeof usage.codex.sevenDay === 'number')) usageParts.push({ name: 'Codex', ...usage.codex });
  if (usage?.claude && typeof usage.claude.fiveHour === 'number') usageParts.push({ name: 'Claude', ...usage.claude });
  const usageWarning = usageParts.some(part => part.fiveHour >= 80 || part.sevenDay >= 80);
  const usageText = usageParts.map(part => `${part.name} ${formatUsageSlot(part.fiveHour)} / ${formatUsageSlot(part.sevenDay)}`).join(' · ');

  function navigate(target) { onNav(target); onClose(); }
  function startRename(session) { setEditingId(session.id); setDraftLabel(session.label || ''); }
  function commitRename(session) {
    if (!onRenameSession) { setEditingId(null); return; }
    onRenameSession(session.id, draftLabel).catch(() => {}).finally(() => setEditingId(null));
  }
  function beginLongPress(session, event) {
    longPressedRef.current = false;
    pressMovedRef.current = false;
    pressStartRef.current = { x: event.clientX, y: event.clientY };
    longPressRef.current = setTimeout(() => { longPressedRef.current = true; startRename(session); longPressRef.current = null; }, 550);
  }
  function clearLongPress() {
    if (longPressRef.current) clearTimeout(longPressRef.current);
    longPressRef.current = null;
    pressStartRef.current = null;
  }
  function cancelLongPressForMovement(event) {
    const start = pressStartRef.current;
    if (!start) return false;
    const dx = event.clientX - start.x;
    const dy = event.clientY - start.y;
    // Ignore ordinary finger jitter while still yielding promptly to a scroll.
    if ((dx * dx) + (dy * dy) <= 100) return false;
    pressMovedRef.current = true;
    clearLongPress();
    return true;
  }
  function pointerDown(event) { startRef.current = { x: event.clientX, y: event.clientY }; }
  function pointerUp(event) {
    if (!startRef.current) return;
    const dx = event.clientX - startRef.current.x;
    const dy = event.clientY - startRef.current.y;
    startRef.current = null;
    if (dx < -56 && Math.abs(dx) > Math.abs(dy) * 1.5) onClose();
  }
  const rowBase = { minHeight: 44, padding: '0 12px', borderRadius: 8, display: 'flex', alignItems: 'center', gap: 8, cursor: 'pointer' };
  const mono = { fontFamily: 'JetBrains Mono, monospace', fontSize: 12.5 };
  const dot = (color, attention) => <span style={{ width: 6, height: 6, borderRadius: '50%', background: color, flexShrink: 0, animation: attention ? 'blink 1.4s infinite' : 'none' }} />;
  const sessionRow = session => {
    const attention = session.windowStatus === 'attention';
    const running = session.windowStatus === 'running';
    const editing = editingId === session.id;
    return <div key={session.id} data-testid={`mobile-director-session-${session.id}`} onPointerDown={event => !editing && beginLongPress(session, event)} onPointerMove={cancelLongPressForMovement} onPointerUp={() => { const longPressed = longPressedRef.current; const moved = pressMovedRef.current; clearLongPress(); if (!editing && !moved && !longPressed) navigate(`director:${session.id}`); }} onPointerCancel={clearLongPress}
      style={{ ...rowBase, marginBottom: 2, background: attention ? 'var(--warn-bg)' : running ? 'var(--ok-bg)' : active === `director:${session.id}` ? 'var(--bg-panel-2)' : 'transparent', border: attention ? '1px solid var(--warn-bd)' : active === `director:${session.id}` ? '1px solid var(--rule-strong)' : '1px solid transparent' }}>
      {dot(WINDOW_STATUS_COLORS[session.windowStatus] || 'var(--fg-faint)', attention)}
      {editing ? <input autoFocus value={draftLabel} onChange={e => setDraftLabel(e.target.value)} onPointerDown={e => e.stopPropagation()} onKeyDown={e => { if (e.key === 'Enter') commitRename(session); if (e.key === 'Escape') setEditingId(null); }} onBlur={() => commitRename(session)} style={{ ...mono, color: 'var(--fg)', flex: 1, minWidth: 0, border: 'none', outline: 'none', background: 'transparent' }} /> : <span title={session.label || ''} style={{ ...mono, color: attention ? 'var(--warn)' : 'var(--fg-soft)', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{session.label || `Director · ${session.id}`}</span>}
    </div>;
  };
  const agentRow = (agent, archived) => {
    const attention = agent.status === 'attention';
    const running = agent.status === 'running';
    const target = archived ? `archived:${agent.id}` : `agent:${agent.id}`;
    return <div key={target} data-testid={`mobile-agent-${agent.id}`} onClick={() => navigate(target)} style={{ ...rowBase, marginBottom: 2, background: running ? 'var(--ok-bg)' : active === target ? 'var(--bg-panel-2)' : 'transparent', border: active === target ? '1px solid var(--rule-strong)' : '1px solid transparent' }}>
      {dot(archived ? 'var(--fg-faint)' : (WINDOW_STATUS_COLORS[agent.status] || 'var(--fg-faint)'), attention)}
      <span style={{ ...mono, color: attention ? 'var(--bad)' : archived ? 'var(--fg-faint)' : 'var(--fg-soft)', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{agent.id}</span>
      {agent.round ? <span style={{ marginLeft: 'auto', fontFamily: 'JetBrains Mono, monospace', fontSize: 9, color: 'var(--review)', background: 'var(--review-bg)', border: '1px solid var(--review-bd)', borderRadius: 9999, padding: '1px 6px' }}>round {agent.round}</span> : archived ? <span style={{ marginLeft: 'auto', fontSize: 9, color: 'var(--fg-faint)', letterSpacing: '0.08em', textTransform: 'uppercase' }}>archived</span> : null}
    </div>;
  };
  return <>
    <div data-testid="mobile-drawer-scrim" onClick={onClose} style={{ position: 'fixed', inset: 0, zIndex: 40, background: 'rgba(39,40,34,0.35)' }} />
    <aside data-testid="mobile-drawer" onPointerDown={pointerDown} onPointerUp={pointerUp} style={{ position: 'fixed', zIndex: 50, inset: '0 auto 0 0', width: '78%', maxWidth: 340, background: 'var(--bg-panel)', borderRight: '1px solid var(--rule)', boxShadow: '8px 0 32px rgba(39,40,34,0.20)', display: 'flex', flexDirection: 'column', animation: 'drawerIn 240ms ease-out' }}>
      <div style={{ padding: 'calc(env(safe-area-inset-top, 0px) + 14px) 16px 12px', borderBottom: '1px solid var(--rule)' }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}><img src="favicon.svg" width="18" height="18" alt="" /><span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 14, fontWeight: 700, color: 'var(--accent)' }}>{project}</span><span style={{ marginLeft: 'auto', fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-faint)' }}>{buildVersion || 'v…'}</span></div>
        <div style={{ marginTop: 5, display: 'flex', alignItems: 'center', gap: 5 }}><span style={{ width: 5, height: 5, borderRadius: '50%', background: daemonRunning ? 'var(--ok)' : 'var(--bad)' }} /><span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-faint)' }}>daemon {daemonRunning ? 'running' : 'stopped'}</span></div>
      </div>
      <div style={{ flex: 1, overflowY: 'auto', padding: '10px 10px 6px' }}>
        <div data-testid="mobile-status-nav" onClick={() => navigate('status')} style={{ ...rowBase, background: 'var(--bg-panel-2)', border: '1px solid var(--rule-strong)', fontSize: 14, fontWeight: 500 }}><span style={{ width: 6, height: 6, borderRadius: 2, background: 'var(--accent)' }} />Status <span style={{ marginLeft: 'auto', display: 'flex', gap: 4 }}><span style={{ ...mono, fontSize: 10, color: 'var(--warn)', background: 'var(--bg-card)', border: '1px solid var(--rule)', borderRadius: 9999, padding: '1px 7px' }}>{stats?.ready || 0}</span><span style={{ ...mono, fontSize: 10, color: 'var(--ok)', background: 'var(--bg-card)', border: '1px solid var(--rule)', borderRadius: 9999, padding: '1px 7px' }}>{stats?.inFlight || 0}</span></span></div>
        <div style={{ padding: '14px 8px 4px', fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.1em', textTransform: 'uppercase' }}>Director</div>
        <div data-testid="mobile-new-session" onClick={() => navigate('director')} style={{ ...rowBase, border: '1px dashed var(--rule-strong)', marginBottom: 2 }}><span style={{ fontSize: 15, color: 'var(--fg-soft)' }}>＋</span><span style={{ ...mono, color: 'var(--fg-soft)' }}>New session</span></div>
        {(directors || []).map(sessionRow)}
        <div style={{ padding: '14px 8px 4px', fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.1em', textTransform: 'uppercase' }}>Agents</div>
        <AgentSearch onSelect={agent => { onSelectArchived?.(agent); onClose(); }} />
        {error && <div style={{ ...mono, fontSize: 10, color: 'var(--bad)', padding: '8px' }}>error</div>}
        {!error && !(agents || []).length && <div style={{ ...mono, fontSize: 10, color: 'var(--fg-faint)', padding: '8px' }}>no windows</div>}
        {(agents || []).map(agent => agentRow(agent, false))}
        {archivedTab && agentRow({ ...archivedTab, status: 'idle' }, true)}
      </div>
      <div style={{ padding: '12px 16px calc(env(safe-area-inset-bottom, 0px) + 12px)', borderTop: '1px solid var(--rule)' }}>{usageText && <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: usageWarning ? 'var(--warn)' : 'var(--fg-soft)' }}>{usageText}</span>}</div>
    </aside>
  </>;
}

Object.assign(window, { Sidebar });
