/**
 * Sidebar — Slack-inspired: pinned views on top, agent channels below
 */

const PINNED_ITEMS = [
  { id: 'status', label: 'Status' },
];

const WINDOW_STATUS_COLORS = {
  running:   'var(--ok)',
  input:     'var(--warn)',
  quota:     'var(--warn)',
  attention: 'var(--bad)',
  review:    'var(--review)',
  idle:      'var(--fg-faint)',
};

// SidebarSessionRow renders one director-session row and is shared by the
// Director and Bug Report sections: both navigate to `director:<id>`, which
// DirectorSessionView renders regardless of the session's kind. Rename state
// and handlers come in via `shared` so both sections edit consistently.
function SidebarSessionRow({ session, active, shared, testid }) {
  const isActive = active === `director:${session.id}`;
  const isAttention = session.windowStatus === 'attention';
  const dotColor = WINDOW_STATUS_COLORS[session.windowStatus] || 'var(--fg-faint)';
  const isEditing = shared.editingId === session.id;
  return (
    <div
      {...(testid ? { 'data-testid': testid } : {})}
      onClick={() => { if (!isEditing) shared.onNav(`director:${session.id}`); }}
      onMouseEnter={() => shared.setHoveredId(session.id)}
      onMouseLeave={() => shared.setHoveredId(null)}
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
          value={shared.draftLabel}
          onChange={e => shared.setDraftLabel(e.target.value)}
          onClick={e => e.stopPropagation()}
          onMouseDown={e => e.stopPropagation()}
          onKeyDown={e => {
            if (e.key === 'Enter') { e.preventDefault(); shared.commitEdit(session); }
            if (e.key === 'Escape') { e.preventDefault(); shared.cancelEdit(); }
          }}
          onBlur={() => shared.commitEdit(session)}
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
          {shared.hoveredId === session.id && (
            <span
              onClick={e => shared.startEdit(e, session)}
              title="Rename session"
              style={{ fontSize: 13, color: 'var(--fg-faint)', cursor: 'pointer', lineHeight: 1, padding: '0 2px', userSelect: 'none', flexShrink: 0 }}
            >✎</span>
          )}
        </>
      )}
    </div>
  );
}

// ReportBugButton is the sidebar's bug-report entry point: a small icon
// button that sits next to the version string in the sidebar footer (and in
// the mobile drawer's footer). Faint at rest, brightens on hover.
function ReportBugButton({ onClick, style }) {
  const [hover, setHover] = React.useState(false);
  return (
    <button
      type="button"
      data-testid="report-bug-button"
      aria-label="Report bug"
      title="Report bug"
      onClick={onClick}
      onMouseEnter={() => setHover(true)}
      onMouseLeave={() => setHover(false)}
      onFocus={() => setHover(true)}
      onBlur={() => setHover(false)}
      style={{
        flexShrink: 0,
        display: 'flex', alignItems: 'center', justifyContent: 'center',
        width: 20, height: 20, padding: 0,
        borderRadius: 4,
        border: 'none', background: 'transparent',
        color: hover ? 'var(--fg)' : 'var(--fg-ghost)',
        cursor: 'pointer',
        transition: 'color 0.15s',
        ...style,
      }}
    >
      <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
        <path d="m8 2 1.88 1.88" />
        <path d="M14.12 3.88 16 2" />
        <path d="M9 7.13v-1a3.003 3.003 0 1 1 6 0v1" />
        <path d="M12 20c-3.3 0-6-2.7-6-6v-3a4 4 0 0 1 4-4h4a4 4 0 0 1 4 4v3c0 3.3-2.7 6-6 6" />
        <path d="M12 20v-9" />
        <path d="M6.53 9C4.6 8.8 3 7.1 3 5" />
        <path d="M6 13.12H3" />
        <path d="M17.47 9c1.93-.2 3.53-1.9 3.53-4" />
        <path d="M21 13.12h-3" />
      </svg>
    </button>
  );
}

function Sidebar({ active, onNav, project, daemonRunning, agents, error, archivedTab, onSelectArchived, directors, bugReports, onRenameSession, onReportBug, isMobile, drawerOpen, onCloseDrawer, stats, usage }) {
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

  const sessionRowShared = {
    onNav,
    hoveredId, setHoveredId,
    editingId, draftLabel, setDraftLabel,
    startEdit, cancelEdit, commitEdit,
  };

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
      directors={directors} bugReports={bugReports} onRenameSession={onRenameSession}
      onReportBug={onReportBug} buildVersion={buildVersion}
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
        {(directors || []).map(session => (
          <SidebarSessionRow key={session.id} session={session} active={active} shared={sessionRowShared} />
        ))}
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
            const isInput = agent.status === 'input';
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
                  background: isInput ? 'var(--warn-bg)' : isActive ? 'var(--bg-panel-2)' : agent.status === 'running' ? 'var(--ok-bg)' : 'transparent',
                  border: isInput ? `${isActive ? 2 : 1}px solid var(--warn-bd)` : '1px solid transparent',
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

      {/* Bug Report section — only while at least one bug-report session is
          open in the feed; ending the last one removes header and rows.
          flexShrink: 0 so the Agents block above keeps absorbing the spare
          height and these rows are never squashed. The footer button is the
          only entry point, so there is deliberately no "+ New session" row. */}
      {(bugReports || []).length > 0 && (
        <div data-testid="bug-report-section" style={{ flexShrink: 0, display: 'flex', flexDirection: 'column', padding: '8px 0 4px' }}>
          <div data-testid="bug-report-header" style={{ fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.1em', textTransform: 'uppercase', padding: '0 14px', marginBottom: 5, userSelect: 'none' }}>
            Bug Report
          </div>
          <div style={{ padding: '0 8px' }}>
            {(bugReports || []).map(session => (
              <SidebarSessionRow key={session.id} session={session} active={active} shared={sessionRowShared} testid={`bug-report-row-${session.id}`} />
            ))}
          </div>
        </div>
      )}

      {/* Footer */}
      <div style={{ padding: '10px 16px', borderTop: '1px solid var(--rule)', display: 'flex', alignItems: 'center', gap: 6 }}>
        <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-ghost)', minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{buildVersion || 'v…'}</div>
        <ReportBugButton onClick={onReportBug} />
      </div>
    </div>
  );
}

function MobileDrawer({ active, onNav, project, daemonRunning, agents, error, archivedTab, onSelectArchived, directors, bugReports, onRenameSession, onReportBug, buildVersion, onClose, stats, usage }) {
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
  const sessionRow = (session, testid) => {
    const attention = session.windowStatus === 'attention';
    const running = session.windowStatus === 'running';
    const editing = editingId === session.id;
    return <div key={session.id} data-testid={testid || `mobile-director-session-${session.id}`} onPointerDown={event => !editing && beginLongPress(session, event)} onPointerMove={cancelLongPressForMovement} onPointerUp={() => { const longPressed = longPressedRef.current; const moved = pressMovedRef.current; clearLongPress(); if (!editing && !moved && !longPressed) navigate(`director:${session.id}`); }} onPointerCancel={clearLongPress}
      style={{ ...rowBase, marginBottom: 2, background: attention ? 'var(--warn-bg)' : running ? 'var(--ok-bg)' : active === `director:${session.id}` ? 'var(--bg-panel-2)' : 'transparent', border: attention ? '1px solid var(--warn-bd)' : active === `director:${session.id}` ? '1px solid var(--rule-strong)' : '1px solid transparent' }}>
      {dot(WINDOW_STATUS_COLORS[session.windowStatus] || 'var(--fg-faint)', attention)}
      {editing ? <input autoFocus value={draftLabel} onChange={e => setDraftLabel(e.target.value)} onPointerDown={e => e.stopPropagation()} onKeyDown={e => { if (e.key === 'Enter') commitRename(session); if (e.key === 'Escape') setEditingId(null); }} onBlur={() => commitRename(session)} style={{ ...mono, color: 'var(--fg)', flex: 1, minWidth: 0, border: 'none', outline: 'none', background: 'transparent' }} /> : <span title={session.label || ''} style={{ ...mono, color: attention ? 'var(--warn)' : 'var(--fg-soft)', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{session.label || `Director · ${session.id}`}</span>}
    </div>;
  };
  const agentRow = (agent, archived) => {
    const attention = agent.status === 'attention';
    const running = agent.status === 'running';
    const input = !archived && agent.status === 'input';
    const target = archived ? `archived:${agent.id}` : `agent:${agent.id}`;
    return <div key={target} data-testid={`mobile-agent-${agent.id}`} onClick={() => navigate(target)} style={{ ...rowBase, marginBottom: 2, background: input ? 'var(--warn-bg)' : running ? 'var(--ok-bg)' : active === target ? 'var(--bg-panel-2)' : 'transparent', border: input ? `${active === target ? 2 : 1}px solid var(--warn-bd)` : active === target ? '1px solid var(--rule-strong)' : '1px solid transparent' }}>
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
        {(directors || []).map(session => sessionRow(session))}
        <div style={{ padding: '14px 8px 4px', fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.1em', textTransform: 'uppercase' }}>Agents</div>
        <AgentSearch onSelect={agent => { onSelectArchived?.(agent); onClose(); }} />
        {error && <div style={{ ...mono, fontSize: 10, color: 'var(--bad)', padding: '8px' }}>error</div>}
        {!error && !(agents || []).length && <div style={{ ...mono, fontSize: 10, color: 'var(--fg-faint)', padding: '8px' }}>no windows</div>}
        {(agents || []).map(agent => agentRow(agent, false))}
        {archivedTab && agentRow({ ...archivedTab, status: 'idle' }, true)}
        {(bugReports || []).length > 0 && <React.Fragment>
          <div data-testid="mobile-bug-report-header" style={{ padding: '14px 8px 4px', fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.1em', textTransform: 'uppercase' }}>Bug Report</div>
          {(bugReports || []).map(session => sessionRow(session, `mobile-bug-report-${session.id}`))}
        </React.Fragment>}
      </div>
      <div style={{ padding: '12px 16px calc(env(safe-area-inset-bottom, 0px) + 12px)', borderTop: '1px solid var(--rule)', display: 'flex', alignItems: 'center', gap: 8 }}>
        {usageText && <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: usageWarning ? 'var(--warn)' : 'var(--fg-soft)' }}>{usageText}</span>}
        <ReportBugButton onClick={onReportBug} style={{ marginLeft: 'auto' }} />
      </div>
    </aside>
  </>;
}

Object.assign(window, { Sidebar });
