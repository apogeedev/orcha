/**
 * App — orcha monitoring dashboard.
 *
 * The dashboard fetches bd and tmux state from the orcha web API.
 */

const STATUS_REFRESH_MS = 5000;
const AGENTS_REFRESH_MS = 5000;
const DIRECTOR_SESSIONS_REFRESH_MS = 2000;
const PANE_REFRESH_MS = 2000;
const USAGE_REFRESH_MS = 120000;
const EMPTY_ISSUES = { ready: [], inProgress: [], inReview: [], done: [] };
const EMPTY_STATS  = { ready: 0, inFlight: 0, maxActive: 0, completed: 0, paused: false, active: 0 };

// ─── Theme ────────────────────────────────────────────────────────────────────
// "light"/"dark" set data-theme on <html> so theme.css overrides apply; any
// other value (or a missing key) stays unset and the beige :root defaults
// render. Read once at load, before the first render — children read the
// active theme through the document element rather than a literal.
const THEME_KEY = 'orcha:theme';

(function applyStoredTheme() {
  let theme = '';
  try { theme = localStorage.getItem(THEME_KEY) || ''; } catch {}
  if (theme === 'light' || theme === 'dark') {
    document.documentElement.dataset.theme = theme;
  }
})();

function themeIsDark() {
  return document.documentElement.dataset.theme === 'dark';
}

// ─── URL ↔ view state ─────────────────────────────────────────────────────────
// The dashboard encodes its top-level view in the URL path (History API only,
// never a page load):
//   nav "status"          -> /            (or /status/card/<cardId> with the card modal open)
//   nav "director"        -> /director/new
//   nav "director:<id>"   -> /director/<id>
//   nav "agent:<id>"      -> /agent/<id>  (live agent conversation)
//   nav "archived:<id>"   -> /agent/<id>  (archived conversation, same URL as live)
// Ids are percent-encoded because agent ids may contain colons ("session:0").

function decodeId(id) {
  try { return decodeURIComponent(id); } catch (_) { return id; }
}

function stateToURL(nav, selectedCardId) {
  if (nav === 'status') {
    return selectedCardId ? '/status/card/' + encodeURIComponent(selectedCardId) : '/';
  }
  if (nav === 'director') return '/director/new';
  if (nav.startsWith('director:')) return '/director/' + encodeURIComponent(nav.slice('director:'.length));
  if (nav.startsWith('agent?:')) return '/agent/' + encodeURIComponent(nav.slice('agent?:'.length));
  if (nav.startsWith('agent:')) return '/agent/' + encodeURIComponent(nav.slice('agent:'.length));
  if (nav.startsWith('archived:')) return '/agent/' + encodeURIComponent(nav.slice('archived:'.length));
  return '/';
}

// urlToState maps a pathname back to view state. /agent/<id> is deliberately
// unresolved ("agent?:<id>"): on a cold load the /api/agents feed is still
// empty, so App resolves the form to "agent:<id>" or "archived:<id>" once the
// feed has loaded. Both resolved forms map back to /agent/<id>, so the URL
// does not churn while resolving.
function urlToState(pathname) {
  let m = pathname.match(/^\/status\/card\/(.+)$/);
  if (m) return { nav: 'status', cardId: decodeId(m[1]) };
  if (pathname === '/director/new') return { nav: 'director', cardId: null };
  m = pathname.match(/^\/director\/(.+)$/);
  if (m) return { nav: 'director:' + decodeId(m[1]), cardId: null };
  m = pathname.match(/^\/agent\/(.+)$/);
  if (m) return { nav: 'agent?:' + decodeId(m[1]), cardId: null };
  return { nav: 'status', cardId: null };
}

function useIsMobile() {
  const query = '(max-width: 768px)';
  const [isMobile, setIsMobile] = React.useState(() => window.matchMedia(query).matches);
  React.useEffect(() => {
    const media = window.matchMedia(query);
    const update = () => setIsMobile(media.matches);
    update();
    media.addEventListener('change', update);
    return () => media.removeEventListener('change', update);
  }, []);
  return isMobile;
}

function MobileHamburger({ onClick }) {
  return <button data-testid="mobile-nav-toggle" onClick={onClick} aria-label="Open navigation" style={{ width: 44, height: 44, border: 'none', borderRadius: 8, background: 'transparent', padding: 0, display: 'inline-flex', alignItems: 'center', justifyContent: 'center', cursor: 'pointer', flexShrink: 0 }}>
    <span style={{ width: 16, display: 'flex', flexDirection: 'column', gap: 4 }}><i style={{ height: 2, background: 'var(--fg)', borderRadius: 2 }} /><i style={{ height: 2, background: 'var(--fg)', borderRadius: 2 }} /><i style={{ height: 2, background: 'var(--fg)', borderRadius: 2 }} /></span>
  </button>;
}

// /api/agents intentionally stays focused on live tmux state. Review rounds
// live on the existing /api/status issue payload, so join that data here for
// the shared navigation model instead of adding another request or endpoint.
function withReviewRounds(agents, issues) {
  const issueByID = new Map();
  Object.values(issues || {}).forEach(group => {
    (group || []).forEach(issue => issueByID.set(issue.id, issue));
  });
  return (agents || []).map(agent => {
    const issue = issueByID.get(agent.issueId || agent.card_id || agent.id);
    return issue?.round > 0 ? { ...agent, round: issue.round } : agent;
  });
}

// ─── Push Pill ────────────────────────────────────────────────────────────────

const PILL_THEME = {
  idle:    { bg:'var(--accent)', bgHover:'var(--accent)', fg:'var(--fg-on-fill)', label:'Push' },
  pushing: { bg:'var(--accent)', bgHover:'var(--accent)', fg:'var(--fg-on-fill)', label:'Pushing' },
  success: { bg:'var(--ok)',             bgHover:'var(--ok)',             fg:'var(--fg-on-fill)', label:'Pushed' },
  error:   { bg:'var(--bad)',  bgHover:'var(--bad)',  fg:'var(--fg-on-fill)', label:'Failed' },
};

function PushArrow({ color }) {
  return (
    <svg width="13" height="13" viewBox="0 0 16 16" fill="none" aria-hidden="true">
      <path d="M8 11V3.5M8 3.5L4.8 6.7M8 3.5L11.2 6.7" stroke={color} strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round"/>
      <path d="M3.5 12.8h9" stroke={color} strokeWidth="1.7" strokeLinecap="round"/>
    </svg>
  );
}

function Spinner({ color }) {
  return (
    <span style={{
      width:13, height:13, borderRadius:'50%',
      border:`1.8px solid ${color}40`, borderTopColor: color,
      display:'inline-block', animation:'spin 0.7s linear infinite', flexShrink:0,
    }} />
  );
}

function ResultMark({ kind, color }) {
  const d = kind === 'success'
    ? 'M3.5 8.3L6.6 11.3L12.5 4.8'
    : 'M4.5 4.5L11.5 11.5M11.5 4.5L4.5 11.5';
  const len = kind === 'success' ? 16 : 20;
  return (
    <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true"
         style={{ animation:'pushPop 0.32s cubic-bezier(.34,1.56,.64,1) both' }}>
      <path d={d} stroke={color} strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round"
            style={{ strokeDasharray:len, strokeDashoffset:len, animation:'pushDraw 0.34s 0.06s ease forwards' }}/>
    </svg>
  );
}

function PushPill({ state, onClick, compact }) {
  const [hover, setHover] = React.useState(false);
  const t = PILL_THEME[state];
  const idle = state === 'idle';
  const resolved = state === 'success' || state === 'error';

  let icon;
  if (state === 'idle')       icon = <PushArrow color={t.fg} />;
  else if (state === 'pushing') icon = <Spinner color={t.fg} />;
  else                        icon = <ResultMark key={state} kind={state} color={t.fg} />;

  return (
    <button
      data-testid={compact ? 'mobile-push-pill' : undefined}
      onClick={idle ? onClick : undefined}
      onMouseEnter={() => setHover(true)}
      onMouseLeave={() => setHover(false)}
      disabled={!idle}
      style={{
        display:'inline-flex', alignItems:'center', justifyContent:'center', gap:6,
        width: compact ? 'auto' : 108, height: compact ? 30 : 28, padding: compact ? '0 14px' : '0 12px',
        borderRadius:9999, border:'none',
        fontFamily:'JetBrains Mono, monospace', fontSize:12, fontWeight:500, letterSpacing:'0.01em',
        color:t.fg, background: hover ? t.bgHover : t.bg,
        cursor: idle ? 'pointer' : 'default',
        boxShadow: idle ? '0 1px 2px rgba(40,30,90,0.25)' : 'none',
        transition:'background-color 0.45s ease, box-shadow 0.3s ease, transform 0.2s ease',
        transform: hover && idle ? 'translateY(-0.5px)' : 'none',
        animation: resolved ? 'pillSettle 0.4s ease' : 'none',
        WebkitFontSmoothing:'antialiased', flexShrink:0,
      }}>
      <span style={{ display:'inline-flex', width:14, justifyContent:'center', alignItems:'center' }}>{icon}</span>
      <span>{t.label}</span>
    </button>
  );
}

// ─── Kanban Card ─────────────────────────────────────────────────────────────

function KanbanCard({ issue, col, onCardClick }) {
  const isDone = col === 'done';
  const [hover, setHover] = React.useState(false);
  return (
    <div
      data-testid="kanban-card"
      data-issue-id={issue.id}
      onClick={() => onCardClick && onCardClick(issue.id)}
      onMouseEnter={() => setHover(true)}
      onMouseLeave={() => setHover(false)}
      style={{
        background: issue.human ? 'var(--bad-bg)' : 'var(--bg-card)',
        border: issue.human ? '1px solid var(--bad-bd)' : '1px solid var(--rule)',
        borderRadius: 4,
        padding: '8px 10px',
        marginBottom: 6,
        boxShadow: hover ? '0 2px 6px rgba(39,40,34,0.10)' : '0 1px 2px rgba(39,40,34,0.05)',
        transform: hover ? 'translateY(-1px)' : 'none',
        transition: 'box-shadow 0.12s ease, transform 0.12s ease',
        opacity: isDone ? 0.65 : 1,
        animation: 'fadeIn 0.2s ease',
        cursor: onCardClick ? 'pointer' : 'default',
      }}>
      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 5 }}>
        <IssueId id={issue.id} active={!isDone} />
        {issue.round && (
          <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 9, color: 'var(--review)', background: 'var(--review-bg)', border: '1px solid var(--review-bd)', borderRadius: 9999, padding: '1px 5px' }}>
            round {issue.round}
          </span>
        )}
      </div>
      <div style={{ fontSize: 12, color: isDone ? 'var(--fg-faint)' : 'var(--fg)', marginBottom: 6, lineHeight: 1.4, textWrap: 'pretty' }}>
        {issue.title}
      </div>
      <CardPills card={issue} />
    </div>
  );
}

// ─── Kanban Column ────────────────────────────────────────────────────────────

const COL_META = {
  ready:      { label: 'Ready',       dot: 'var(--warn)', bg: 'var(--bg-panel)', border: 'var(--rule)' },
  inProgress: { label: 'In Progress', dot: 'var(--ok)', bg: 'var(--bg-panel)', border: 'var(--rule)' },
  inReview:   { label: 'In Review',   dot: 'var(--review)', bg: 'var(--bg-panel)', border: 'var(--rule)' },
  done:       { label: 'Done',        dot: 'var(--fg-faint)', bg: 'var(--bg-panel)', border: 'var(--rule)' },
};

function KanbanColumn({ id, issues, totalCount, onCardClick }) {
  const meta = COL_META[id];
  return (
    <div style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 6, padding: '5px 8px 8px' }}>
        <span style={{ width: 7, height: 7, borderRadius: '50%', background: meta.dot, flexShrink: 0 }} />
        <span style={{ fontSize: 11, fontWeight: 500, color: 'var(--fg-soft)', letterSpacing: '0.04em' }}>{meta.label}</span>
        <span style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 10,
          color: 'var(--fg-faint)', background: 'var(--bg-panel)',
          border: '1px solid var(--rule)', borderRadius: 9999,
          padding: '0 5px', lineHeight: 1.6,
        }}>{totalCount != null && totalCount >= 50 ? '50+' : issues.length}</span>
      </div>

      <div style={{
        flex: 1, overflowY: 'auto',
        background: meta.bg,
        border: `1px solid ${meta.border}`,
        borderRadius: 4,
        padding: '6px 6px 2px',
      }}>
        {issues.length === 0 ? (
          <div style={{ fontSize: 11, color: 'var(--fg-ghost)', textAlign: 'center', padding: '20px 0', fontFamily: 'JetBrains Mono, monospace' }}>empty</div>
        ) : (
          issues.map(issue => <KanbanCard key={issue.id} issue={issue} col={id} onCardClick={onCardClick} />)
        )}
      </div>
    </div>
  );
}

// ─── Mobile Status Step Cards ───────────────────────────────────────────────

function MobileStatusChip({ issue, onClick }) {
  return (
    <button
      type="button"
      data-testid="mobile-status-chip"
      data-issue-id={issue.id}
      onClick={() => onClick(issue.id)}
      style={{
        display: 'inline-flex', alignItems: 'center', gap: 6, flexWrap: 'wrap', maxWidth: '100%',
        fontFamily: 'JetBrains Mono, monospace', fontSize: 12,
        color: issue.human ? 'var(--bad)' : 'var(--accent)',
        background: issue.human ? 'var(--bad-bg)' : 'var(--bg)',
        border: `1px solid ${issue.human ? 'var(--bad-bd)' : 'var(--rule)'}`,
        borderRadius: 7, minHeight: 44, padding: '8px 11px',
        cursor: 'pointer', appearance: 'none', WebkitAppearance: 'none',
      }}>
      {issue.id}
      <CardPills card={issue} />
      {issue.round > 0 && (
        <span style={{
          fontSize: 9, color: 'var(--review)', background: 'var(--review-bg)',
          border: '1px solid var(--review-bd)', borderRadius: 9999, padding: '1px 6px',
        }}>round {issue.round}</span>
      )}
    </button>
  );
}

function MobileStepCard({ stepId, dot, name, sub, count, muted, chevron, onHeadClick, chips }) {
  return (
    <div data-testid="mobile-status-step" data-step={stepId} style={{
      background: muted ? 'var(--bg-panel)' : 'var(--bg-card)',
      border: '1px solid var(--rule)', borderRadius: 10, overflow: 'hidden',
    }}>
      <div
        onClick={onHeadClick}
        style={{
          display: 'flex', alignItems: 'center', gap: 9, minHeight: 52,
          padding: '10px 14px', cursor: onHeadClick ? 'pointer' : 'default',
        }}>
        <span style={{ width: 8, height: 8, borderRadius: '50%', background: dot, flexShrink: 0 }} />
        <span style={{ fontSize: 14, fontWeight: 600, color: muted ? 'var(--fg-soft)' : 'var(--fg)' }}>{name}</span>
        {sub && <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-faint)' }}>{sub}</span>}
        <span style={{
          marginLeft: 'auto', fontFamily: 'JetBrains Mono, monospace', fontSize: 24,
          fontWeight: 500, lineHeight: 1, color: muted ? 'var(--fg-soft)' : dot,
        }}>{count}</span>
        {chevron && <span style={{ fontSize: 12, color: 'var(--fg-faint)', marginLeft: 8 }}>{chevron}</span>}
      </div>
      {chips}
    </div>
  );
}

// ─── Status View ──────────────────────────────────────────────────────────────

// The selected card-modal id is owned by App (it is part of the URL state);
// StatusView receives it as a controlled prop pair.
function StatusView({ issues, stats, loading, error, agents, onNav, onSelectArchived, directorConfigs, directorConfigValue, onFixCard, runtimes, onSetAgent, isMobile, onOpenDrawer, selectedCardId, onSelectCard }) {
  const [optimisticPaused, setOptimisticPaused] = React.useState(null);
  const [pushState, setPushState] = React.useState('idle');
  const [pushError, setPushError] = React.useState(null);
  const [doneExpanded, setDoneExpanded] = React.useState(false);
  const pushTimers = React.useRef([]);
  const readyCount    = stats.ready;
  const inFlightCount = stats.inFlight;
  const doneCount     = stats.completed;
  const maxActive     = stats.maxActive;

  // Reconcile optimistic state on each poll: clear it once the server agrees.
  React.useEffect(() => {
    if (optimisticPaused !== null && optimisticPaused === stats.paused) {
      setOptimisticPaused(null);
    }
  }, [stats.paused, optimisticPaused]);

  const effectivePaused = optimisticPaused !== null ? optimisticPaused : stats.paused;
  const activeCount = stats.active || 0;

  async function togglePause() {
    const next = !effectivePaused;
    setOptimisticPaused(next);
    try {
      await fetch('/api/pause', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ paused: next }),
      });
    } catch (_) {
      // reconcile on next poll
    }
  }

  async function handlePush() {
    pushTimers.current.forEach(clearTimeout);
    pushTimers.current = [];
    setPushError(null);
    setPushState('pushing');
    try {
      const res = await fetch('/api/push', { method: 'POST' });
      let body = {};
      try { body = await res.json(); } catch (_) {}
      if (res.ok && body.ok) {
        setPushState('success');
      } else {
        setPushState('error');
        setPushError(body.error || 'git push failed');
      }
    } catch (e) {
      setPushState('error');
      setPushError(e.message || 'network error');
    }
    pushTimers.current.push(setTimeout(() => setPushState('idle'), 2600));
  }

  React.useEffect(() => () => pushTimers.current.forEach(clearTimeout), []);

  const Stat = ({ label, value, color }) => (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 2, padding: '10px 20px', borderRight: '1px solid var(--rule)' }}>
      <span style={{ fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.08em', textTransform: 'uppercase' }}>{label}</span>
      <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 22, fontWeight: 500, color: color || 'var(--fg)', lineHeight: 1 }}>{value}</span>
    </div>
  );

  if (isMobile) {
    const doneSlice = issues.done.slice(0, 50);
    const lastDoneId = doneSlice[0] && doneSlice[0].id;
    const doneDisplayCount = doneCount >= 50 ? '50+' : doneCount;
    const liveDotColor = error ? 'var(--bad)'
      : (effectivePaused && activeCount === 0) ? 'var(--bad)'
      : (effectivePaused && activeCount > 0) ? 'var(--warn)'
      : 'var(--ok)';
    const liveDotAnim = error ? 'none'
      : (effectivePaused && activeCount > 0) ? 'blink 1.5s infinite'
      : effectivePaused ? 'none'
      : 'blink 2s infinite';
    const liveLabel = error ? 'error'
      : loading ? 'loading…'
      : (effectivePaused && activeCount > 0) ? 'stopping…'
      : effectivePaused ? 'stopped'
      : 'live';

    return (
      <div style={{ flex: 1, display: 'flex', flexDirection: 'column', overflow: 'hidden' }}>
        <div style={{ flexShrink: 0, padding: 'calc(env(safe-area-inset-top, 0px) + 6px) 14px 0', background: 'var(--bg)' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 10, height: 48 }}>
            <MobileHamburger onClick={onOpenDrawer} />
            <span style={{ fontSize: 15, fontWeight: 600 }}>Status</span>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 5, marginLeft: 'auto' }}>
              <span style={{ width: 6, height: 6, borderRadius: '50%', background: liveDotColor, animation: liveDotAnim }} />
              <span data-testid="mobile-status-live-label" style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-faint)' }}>{liveLabel}</span>
            </span>
            {!error && !loading && (
              <button
                onClick={togglePause}
                title={effectivePaused ? 'Resume daemon' : 'Pause daemon'}
                aria-label={effectivePaused ? 'Resume daemon' : 'Pause daemon'}
                style={{ background: 'none', border: 'none', cursor: 'pointer', padding: '0 4px', lineHeight: 1, fontSize: 15, color: 'var(--fg-faint)' }}
              >{effectivePaused ? '▶' : '‖'}</button>
            )}
            <PushPill state={pushState} onClick={handlePush} compact />
          </div>
        </div>

        {error && (
          <div style={{
            margin: '8px 14px 0', padding: '8px 12px',
            background: 'var(--bad-bg)', border: '1px solid var(--bad-bd)',
            borderRadius: 4, color: 'var(--bad)',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
          }}>
            error: {error}
          </div>
        )}

        {pushError && (
          <div style={{
            margin: '8px 14px 0', padding: '8px 12px',
            background: 'var(--bad-bg)', border: '1px solid var(--bad-bd)',
            borderRadius: 4, color: 'var(--bad)',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
            display: 'flex', alignItems: 'flex-start', gap: 8,
          }}>
            <span style={{ flex: 1 }}>push error: {pushError}</span>
            <button
              onClick={() => setPushError(null)}
              aria-label="Dismiss push error"
              style={{
                background: 'none', border: 'none', cursor: 'pointer',
                color: 'var(--bad)', fontSize: 14, lineHeight: 1, padding: 0, flexShrink: 0,
              }}
            >✕</button>
          </div>
        )}

        <div style={{ flex: 1, overflowY: 'auto', padding: '8px 14px calc(env(safe-area-inset-bottom, 0px) + 16px)', display: 'flex', flexDirection: 'column', gap: 10 }}>
          <MobileStepCard
            stepId="ready" dot="var(--warn)" name="Ready" count={issues.ready.length}
            chips={
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, padding: '0 14px 14px' }}>
                {issues.ready.map(issue => <MobileStatusChip key={issue.id} issue={issue} onClick={onSelectCard} />)}
              </div>
            }
          />
          <MobileStepCard
            stepId="inProgress" dot="var(--ok)" name="In Progress" sub={`/ ${maxActive} max`} count={issues.inProgress.length}
            chips={
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, padding: '0 14px 14px' }}>
                {issues.inProgress.map(issue => <MobileStatusChip key={issue.id} issue={issue} onClick={onSelectCard} />)}
              </div>
            }
          />
          <MobileStepCard
            stepId="inReview" dot="var(--review)" name="In Review" count={issues.inReview.length}
            chips={
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, padding: '0 14px 14px' }}>
                {issues.inReview.map(issue => <MobileStatusChip key={issue.id} issue={issue} onClick={onSelectCard} />)}
              </div>
            }
          />
          <MobileStepCard
            stepId="done" dot="var(--fg-faint)" name="Done" muted
            sub={lastDoneId ? `last: ${lastDoneId}` : undefined}
            count={doneDisplayCount}
            chevron={doneExpanded ? '⌄' : '›'}
            onHeadClick={() => setDoneExpanded(v => !v)}
            chips={doneExpanded && (
              <div data-testid="mobile-status-done-chips" style={{ display: 'flex', flexWrap: 'wrap', gap: 6, padding: '0 14px 14px' }}>
                {doneSlice.map(issue => <MobileStatusChip key={issue.id} issue={issue} onClick={onSelectCard} />)}
              </div>
            )}
          />
        </div>

        {selectedCardId && (
          <IssueModal
            key={selectedCardId}
            initialId={selectedCardId}
            onClose={() => onSelectCard(null)}
            agents={agents}
            onNav={onNav}
            onSelectArchived={onSelectArchived}
            directorConfigs={directorConfigs}
            directorConfigValue={directorConfigValue}
            onFixCard={onFixCard}
            runtimes={runtimes}
            onSetAgent={onSetAgent}
            mobile
          />
        )}
      </div>
    );
  }

  return (
    <div style={{ flex: 1, display: 'flex', flexDirection: 'column', overflow: 'hidden', padding: 16 }}>
      <div style={{
        display: 'flex', background: 'var(--bg-card)',
        border: '1px solid var(--rule)', borderRadius: 4,
        overflow: 'hidden', marginBottom: 16,
        boxShadow: '0 1px 2px rgba(39,40,34,0.05)',
        flexShrink: 0,
      }}>
        <Stat label="Ready"      value={readyCount}    color={readyCount > 0 ? 'var(--warn)' : 'var(--fg-faint)'} />
        <Stat label="In Flight"  value={inFlightCount} color={inFlightCount > 0 ? 'var(--ok)' : 'var(--fg-faint)'} />
        <Stat label="Max Active" value={maxActive}     color="var(--fg)" />
        <Stat label="Completed"  value={doneCount}     color="var(--fg-soft)" />
        <div style={{ flex: 1 }} />
        <div style={{ display: 'flex', alignItems: 'center', gap: 6, padding: '0 16px' }}>
          {!error && !loading && (
            <button
              onClick={togglePause}
              title={effectivePaused ? 'Resume daemon' : 'Pause daemon'}
              aria-label={effectivePaused ? 'Resume daemon' : 'Pause daemon'}
              style={{
                background: 'none', border: 'none', cursor: 'pointer',
                padding: '0 2px', lineHeight: 1, fontSize: 16, color: 'var(--fg-faint)',
                display: 'flex', alignItems: 'center',
              }}
            >
              {effectivePaused ? '▶' : '‖'}
            </button>
          )}
          <span style={{
            width: 6, height: 6, borderRadius: '50%',
            background: error ? 'var(--bad)'
              : (effectivePaused && activeCount === 0) ? 'var(--bad)'
              : (effectivePaused && activeCount > 0) ? 'var(--warn)'
              : 'var(--ok)',
            animation: error ? 'none'
              : (effectivePaused && activeCount > 0) ? 'blink 1.5s infinite'
              : effectivePaused ? 'none'
              : 'blink 2s infinite',
          }} />
          <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-faint)' }}>
            {error ? 'error'
              : loading ? 'loading…'
              : (effectivePaused && activeCount > 0) ? 'stopping…'
              : effectivePaused ? 'stopped'
              : 'live'}
          </span>
          <PushPill state={pushState} onClick={handlePush} />
        </div>
      </div>

      {error && (
        <div style={{
          marginBottom: 12, padding: '8px 12px',
          background: 'var(--bad-bg)', border: '1px solid var(--bad-bd)',
          borderRadius: 4, color: 'var(--bad)',
          fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
        }}>
          error: {error}
        </div>
      )}

      {pushError && (
        <div style={{
          marginBottom: 12, padding: '8px 12px',
          background: 'var(--bad-bg)', border: '1px solid var(--bad-bd)',
          borderRadius: 4, color: 'var(--bad)',
          fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
          display: 'flex', alignItems: 'flex-start', gap: 8,
        }}>
          <span style={{ flex: 1 }}>push error: {pushError}</span>
          <button
            onClick={() => setPushError(null)}
            aria-label="Dismiss push error"
            style={{
              background: 'none', border: 'none', cursor: 'pointer',
              color: 'var(--bad)', fontSize: 14, lineHeight: 1, padding: 0, flexShrink: 0,
            }}
          >✕</button>
        </div>
      )}

      <div style={{ flex: 1, display: 'flex', gap: 10, overflow: 'hidden', minHeight: 0 }}>
        <KanbanColumn id="ready"      issues={issues.ready}             onCardClick={onSelectCard} />
        <KanbanColumn id="inProgress" issues={issues.inProgress}        onCardClick={onSelectCard} />
        <KanbanColumn id="inReview"   issues={issues.inReview}          onCardClick={onSelectCard} />
        <KanbanColumn id="done"       issues={issues.done.slice(0, 50)} totalCount={stats.completed} onCardClick={onSelectCard} />
      </div>

      {selectedCardId && (
        <IssueModal
          key={selectedCardId}
          initialId={selectedCardId}
          onClose={() => onSelectCard(null)}
          agents={agents}
          onNav={onNav}
          onSelectArchived={onSelectArchived}
          directorConfigs={directorConfigs}
          directorConfigValue={directorConfigValue}
          onFixCard={onFixCard}
          runtimes={runtimes}
          onSetAgent={onSetAgent}
        />
      )}
    </div>
  );
}

// ─── Issue Modal ──────────────────────────────────────────────────────────────

const DEP_STATUS_DOT = {
  open:             'var(--warn)',
  in_progress:      'var(--ok)',
  awaiting_review:  'var(--review)',
  closed:           'var(--fg-faint)',
};

const ATTACHMENT_INLINE_MIME_TYPES = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp']);

function humanizeBytes(bytes) {
  if (bytes < 1024) return bytes + ' B';
  const units = ['KB', 'MB', 'GB', 'TB'];
  let value = bytes / 1024;
  let i = 0;
  while (value >= 1024 && i < units.length - 1) {
    value /= 1024;
    i++;
  }
  return value.toFixed(value < 10 ? 1 : 0) + ' ' + units[i];
}

function AttachmentChip({ uuid, filename, size }) {
  return (
    <a
      href={'/api/attachment/' + encodeURIComponent(uuid)}
      download={filename}
      style={{
        display: 'flex', alignItems: 'center', gap: 6,
        padding: '5px 8px',
        background: 'var(--bg-card)',
        border: '1px solid var(--rule)',
        borderRadius: 3,
        fontSize: 12,
        textDecoration: 'none',
        color: 'var(--fg)',
      }}>
      <span style={{ fontFamily: 'JetBrains Mono, monospace' }}>{filename}</span>
      <span style={{ color: 'var(--fg-faint)' }}>{humanizeBytes(size)}</span>
    </a>
  );
}

function AttachmentItem({ attachment, onOpen }) {
  const [failed, setFailed] = React.useState(false);
  const isImage = ATTACHMENT_INLINE_MIME_TYPES.has(attachment.mimeType);

  if (!isImage || failed) {
    return <AttachmentChip uuid={attachment.uuid} filename={attachment.filename} size={attachment.size} />;
  }

  return (
    <img
      src={'/api/attachment/' + encodeURIComponent(attachment.uuid)}
      alt={attachment.filename}
      onClick={onOpen}
      onError={() => setFailed(true)}
      style={{
        maxHeight: 160, maxWidth: 240, objectFit: 'contain',
        border: '1px solid var(--rule)', borderRadius: 3, cursor: 'pointer',
      }}
    />
  );
}

function ImageLightbox({ src, alt, onClose }) {
  React.useEffect(() => {
    function onKey(e) {
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); onClose(); }
    }
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [onClose]);

  return (
    <div
      onClick={e => { e.stopPropagation(); onClose(); }}
      style={{
        position: 'fixed', inset: 0,
        background: 'rgba(39,40,34,0.8)',
        display: 'flex', alignItems: 'center', justifyContent: 'center',
        zIndex: 2000,
      }}>
      <img
        src={src}
        alt={alt}
        onClick={e => e.stopPropagation()}
        style={{ maxWidth: '96vw', maxHeight: '92vh', objectFit: 'contain' }}
      />
      <button
        onClick={e => { e.stopPropagation(); onClose(); }}
        title="close"
        style={{
          position: 'fixed', top: 16, right: 20,
          border: 'none', background: 'transparent', cursor: 'pointer',
          fontSize: 28, lineHeight: 1, color: 'var(--bg)', padding: '0 4px',
        }}>×</button>
    </div>
  );
}

function readFixLastConfig() {
  try { return localStorage.getItem(FIX_LAST_CONFIG_KEY) || ''; } catch { return ''; }
}

function writeFixLastConfig(name) {
  try { localStorage.setItem(FIX_LAST_CONFIG_KEY, name); } catch {}
}

// Stored runtime if it is still configured, otherwise the current default.
function resolveFixConfig(configs, defaultConfigValue) {
  const stored = readFixLastConfig();
  if (stored && Array.isArray(configs) && configs.some(c => c.name === stored)) return stored;
  return defaultConfigValue;
}

function FixCardModal({ cardId, configs, defaultConfigValue, onClose, onSubmit, onSuccess }) {
  const [configValue, setConfigValue] = React.useState(() => resolveFixConfig(configs, defaultConfigValue));
  const [configOpen, setConfigOpen] = React.useState(false);
  const [sending, setSending] = React.useState(false);
  const [error, setError] = React.useState(null);
  // Card id for which the user already picked a runtime in this open modal;
  // late-arriving configs/defaults must not overwrite that choice.
  const pickedForCard = React.useRef(null);

  React.useEffect(() => {
    if (pickedForCard.current === cardId) return;
    setConfigValue(resolveFixConfig(configs, defaultConfigValue));
  }, [cardId, configs, defaultConfigValue]);

  function handleConfigChange(v) {
    pickedForCard.current = cardId;
    setConfigValue(v);
  }

  React.useEffect(() => {
    function onKey(e) {
      if (e.key !== 'Escape') return;
      e.preventDefault();
      onClose();
    }
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [onClose]);

  async function handlePlay() {
    if (sending || !configValue) return;
    setSending(true);
    setError(null);
    try {
      await onSubmit(cardId, configValue);
      writeFixLastConfig(configValue);
      onClose();
      onSuccess();
    } catch (e) {
      setError(e.message || 'failed to start session');
      setSending(false);
    }
  }

  return (
    <div
      onClick={e => { e.stopPropagation(); onClose(); }}
      style={{
        position: 'fixed', inset: 0, zIndex: 1100,
        background: 'rgba(39,40,34,0.45)',
        display: 'flex', alignItems: 'center', justifyContent: 'center',
      }}>
      <div
        data-testid="fix-card-modal"
        onClick={e => e.stopPropagation()}
        style={{
          width: 'min(360px, calc(100vw - 32px))', background: 'var(--bg)',
          border: '1px solid var(--rule)', borderRadius: 8, padding: 18,
          boxShadow: '0 8px 24px rgba(39,40,34,0.22)',
        }}>
        <div style={{ fontSize: 15, fontWeight: 600, color: 'var(--fg)', marginBottom: 14 }}>Fix {cardId}</div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 16 }}>
          <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)' }}>runtime</span>
          <ConfigPill value={configValue} options={configs} onChange={handleConfigChange} open={configOpen} setOpen={setConfigOpen} />
        </div>
        {error && (
          <div style={{
            marginBottom: 12, padding: '8px 10px', background: 'var(--bad-bg)',
            border: '1px solid var(--bad-bd)', borderRadius: 4, color: 'var(--bad)',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
          }}>error: {error}</div>
        )}
        <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
          <button
            onClick={onClose}
            disabled={sending}
            style={{ border: 'none', background: 'transparent', color: 'var(--fg-soft)', cursor: sending ? 'not-allowed' : 'pointer', padding: '6px 8px' }}
          >Cancel</button>
          <button
            data-testid="fix-card-play-btn"
            onClick={handlePlay}
            disabled={sending || !configValue}
            title="Start fix session"
            style={{
              width: 28, height: 28, borderRadius: '50%', border: 'none',
              background: sending || !configValue ? 'var(--rule-strong)' : 'var(--accent)', color: 'var(--fg-on-fill)',
              cursor: sending || !configValue ? 'not-allowed' : 'pointer', fontSize: 14,
            }}>▸</button>
        </div>
      </div>
    </div>
  );
}

function AgentModal({ cardId, currentAgent, options, onClose, onSubmit, onSuccess }) {
  const [value, setValue] = React.useState(currentAgent);
  const [listOpen, setListOpen] = React.useState(false);
  const [sending, setSending] = React.useState(false);
  const [error, setError] = React.useState(null);

  React.useEffect(() => {
    setValue(currentAgent);
  }, [cardId, currentAgent]);

  React.useEffect(() => {
    function onKey(e) {
      if (e.key !== 'Escape') return;
      e.preventDefault();
      onClose();
    }
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [onClose]);

  async function handleSave() {
    if (sending) return;
    if (value === currentAgent) {
      onClose();
      return;
    }
    setSending(true);
    setError(null);
    try {
      const detail = await onSubmit(cardId, value);
      onClose();
      onSuccess(detail);
    } catch (e) {
      setError(e.message || 'failed to change agent');
      setSending(false);
    }
  }

  return (
    <div
      onClick={e => { e.stopPropagation(); onClose(); }}
      style={{
        position: 'fixed', inset: 0, zIndex: 1100,
        background: 'rgba(39,40,34,0.45)',
        display: 'flex', alignItems: 'center', justifyContent: 'center',
      }}>
      <div
        data-testid="agent-modal"
        onClick={e => e.stopPropagation()}
        style={{
          width: 'min(360px, calc(100vw - 32px))', background: 'var(--bg)',
          border: '1px solid var(--rule)', borderRadius: 8, padding: 18,
          boxShadow: '0 8px 24px rgba(39,40,34,0.22)',
        }}>
        <div style={{ fontSize: 15, fontWeight: 600, color: 'var(--fg)', marginBottom: 6 }}>Agent {cardId}</div>
        <div style={{ fontSize: 11, color: 'var(--fg-soft)', marginBottom: 14 }}>Applies when the card next selects an agent.</div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 16 }}>
          <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)' }}>agent</span>
          <ConfigPill value={value} options={options && [{ name: '', label: 'Default' }, ...options]} emptyLabel="Default" onChange={setValue} open={listOpen} setOpen={setListOpen} />
        </div>
        {error && (
          <div style={{
            marginBottom: 12, padding: '8px 10px', background: 'var(--bad-bg)',
            border: '1px solid var(--bad-bd)', borderRadius: 4, color: 'var(--bad)',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
          }}>error: {error}</div>
        )}
        <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
          <button
            onClick={onClose}
            disabled={sending}
            style={{ border: 'none', background: 'transparent', color: 'var(--fg-soft)', cursor: sending ? 'not-allowed' : 'pointer', padding: '6px 8px' }}
          >Cancel</button>
          <button
            data-testid="agent-modal-save-btn"
            onClick={handleSave}
            disabled={sending}
            style={{
              border: 'none', borderRadius: 3,
              background: sending ? 'var(--rule-strong)' : 'var(--accent)', color: 'var(--fg-on-fill)',
              cursor: sending ? 'not-allowed' : 'pointer',
              fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
              padding: '6px 12px',
            }}>Save</button>
        </div>
      </div>
    </div>
  );
}

function IssueModal({ initialId, onClose, agents, onNav, onSelectArchived, directorConfigs, directorConfigValue, onFixCard, runtimes, onSetAgent, mobile }) {
  const [stack, setStack] = React.useState([initialId]);
  const currentId = stack[stack.length - 1];
  const [data, setData] = React.useState(null);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState(null);
  const [convMsg, setConvMsg] = React.useState(null);
  const [lightbox, setLightbox] = React.useState(null);
  const [fixOpen, setFixOpen] = React.useState(false);
  const [agentOpen, setAgentOpen] = React.useState(false);
  const [resetState, setResetState] = React.useState({});
  const resetRequests = React.useRef(new Set());
  const convAbortRef = React.useRef(null);

  React.useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setError(null);
    setData(null);
    setConvMsg(null);
    setLightbox(null);
    (async () => {
      try {
        const resp = await fetch('/api/issue/' + encodeURIComponent(currentId), { cache: 'no-store' });
        const body = await resp.json().catch(() => ({}));
        if (cancelled) return;
        if (!resp.ok) {
          setError(body.error || ('HTTP ' + resp.status));
          setLoading(false);
          return;
        }
        setData(body);
        setLoading(false);
      } catch (e) {
        if (!cancelled) {
          setError(e.message || String(e));
          setLoading(false);
        }
      }
    })();
    return () => {
      cancelled = true;
      if (convAbortRef.current) {
        convAbortRef.current.abort();
        convAbortRef.current = null;
      }
    };
  }, [currentId]);

  React.useEffect(() => {
    function onKey(e) {
      if (e.key !== 'Escape') return;
      if (lightbox || fixOpen || agentOpen) return;
      e.preventDefault();
      onClose();
    }
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [onClose, lightbox, fixOpen, agentOpen]);

  const goBack = () => setStack(s => s.length > 1 ? s.slice(0, -1) : s);
  const pushDep = (id) => setStack(s => [...s, id]);

  async function goToConversation() {
    if (convAbortRef.current) convAbortRef.current.abort();
    convAbortRef.current = null;
    setConvMsg(null);
    if (onNav && onSelectArchived && agents) {
      const live = agents.find(a => a.card_id === currentId);
      if (live) {
        onClose();
        onNav('agent:' + live.id);
        return;
      }
      const ctrl = new AbortController();
      convAbortRef.current = ctrl;
      try {
        const resp = await fetch(
          '/api/conversation/' + encodeURIComponent(currentId) + '/messages?limit=1',
          { signal: ctrl.signal }
        );
        const body = await resp.json().catch(() => ({}));
        if (ctrl.signal.aborted) return;
        convAbortRef.current = null;
        if (resp.ok && body.total_count > 0) {
          onSelectArchived({ id: currentId, title: data?.title || currentId });
          onClose();
        } else {
          setConvMsg('No conversation history');
        }
      } catch (e) {
        if (e.name === 'AbortError') return;
        convAbortRef.current = null;
        setConvMsg('No conversation history');
      }
    }
  }

  const resetTarget = agents?.find(a => a.card_id === currentId && a.resetTarget)?.resetTarget;
  const reset = resetState[currentId];

  async function resetAgent() {
    if (!resetTarget || resetRequests.current.has(currentId) || reset?.acceptedTarget === resetTarget) return;
    resetRequests.current.add(currentId);
    setResetState(prev => ({ ...prev, [currentId]: { pending: true } }));
    let result;
    try {
      const resp = await fetch('/api/issue/' + encodeURIComponent(currentId) + '/reset-agent', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ target: resetTarget }),
      });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      result = { acceptedTarget: resetTarget };
    } catch (e) {
      result = { error: e.message || String(e) };
    } finally {
      resetRequests.current.delete(currentId);
      setResetState(prev => ({ ...prev, [currentId]: result }));
    }
  }

  const headerRow = (
    <div style={{
      display: 'flex', alignItems: 'center', gap: 8,
      padding: '10px 14px',
      borderBottom: '1px solid var(--rule)',
      background: 'var(--bg-card)',
      flexShrink: 0,
    }}>
      {stack.length > 1 && (
        <button
          onClick={goBack}
          title="back"
          style={{
            border: '1px solid var(--rule)', background: 'var(--bg)',
            borderRadius: 3, padding: '2px 8px', cursor: 'pointer',
            fontSize: 12, color: 'var(--fg-soft)',
          }}>←</button>
      )}
      <IssueId id={currentId} active={true} />
      <span style={{
        fontSize: 12, color: 'var(--fg)',
        overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap',
        flex: 1,
      }}>{data ? data.title : (loading ? 'loading…' : '')}</span>
      {resetTarget && reset?.acceptedTarget !== resetTarget && (
        <button
          data-testid="issue-modal-reset-btn"
          onClick={resetAgent}
          disabled={reset?.pending}
          title="Replace the current agent on this card"
          style={{
            border: 'none', background: 'transparent', cursor: reset?.pending ? 'default' : 'pointer',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)',
            padding: '2px 6px', lineHeight: 1, whiteSpace: 'nowrap',
          }}>Reset Agent</button>
      )}
      {data && data.status !== 'closed' && onSetAgent && (
        <button
          data-testid="issue-modal-agent-btn"
          onClick={() => setAgentOpen(true)}
          title="Change the agent used for this card's next run"
          style={{
            border: 'none', background: 'transparent', cursor: 'pointer',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)',
            padding: '2px 6px', lineHeight: 1,
          }}>agent</button>
      )}
      {onNav && onSelectArchived && agents && (
        <button
          data-testid="issue-modal-conversation-btn"
          onClick={goToConversation}
          title="Go to conversation"
          style={{
            border: 'none', background: 'transparent', cursor: 'pointer',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)',
            padding: '2px 6px', lineHeight: 1,
          }}>conversation →</button>
      )}
      <button
        onClick={onClose}
        title="close"
        style={{
          border: 'none', background: 'transparent', cursor: 'pointer',
          fontSize: 18, lineHeight: 1, color: 'var(--fg-soft)', padding: '0 4px',
        }}>×</button>
    </div>
  );

  const chipsRow = (
    <CardPills card={data} interactive style={{
      display: 'flex',
      padding: '8px 14px',
      borderBottom: '1px solid var(--rule)',
      background: 'var(--bg-card)',
      flexShrink: 0,
    }} />
  );

  const bodyContent = (
        <div style={{ flex: 1, overflowY: 'auto', padding: 14 }}>
          {loading && <div style={{ fontSize: 12, color: 'var(--fg-faint)' }}>loading…</div>}
          {error && (
            <div style={{
              padding: '8px 12px',
              background: 'var(--bad-bg)', border: '1px solid var(--bad-bd)',
              borderRadius: 4, color: 'var(--bad)',
              fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
            }}>error: {error}</div>
          )}
          {reset?.error && (
            <div role="alert" style={{ color: 'var(--bad)', fontSize: 12, marginBottom: 10 }}>
              {reset.error}
            </div>
          )}
          {convMsg && (
            <div
              data-testid="conv-msg"
              style={{
                padding: '8px 12px', marginBottom: 10,
                background: 'var(--bg-panel)', border: '1px solid var(--rule)',
                borderRadius: 4, color: 'var(--fg-soft)',
                fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
              }}>{convMsg}</div>
          )}
          {data && (
            <React.Fragment>
              {data.human && onFixCard && (
                <div style={{ marginBottom: 14 }}>
                  <button
                    data-testid="issue-modal-fix-btn"
                    onClick={() => setFixOpen(true)}
                    title="Start a director session to unstick this card"
                    style={{
                      display: 'block', width: '100%', border: 'none',
                      background: 'var(--bad)', color: 'var(--bg)',
                      cursor: 'pointer', borderRadius: 4,
                      padding: '10px 14px', fontSize: 14, fontWeight: 600,
                      fontFamily: 'inherit',
                    }}>Fix this card →</button>
                  <div style={{ fontSize: 11, color: 'var(--fg-faint)', marginTop: 4 }}>
                    Start a director session to unstick this card
                  </div>
                </div>
              )}
              {data.escalationReason && (
                <div style={{ marginBottom: 14 }}>
                  <div style={{
                    fontSize: 10, color: 'var(--bad)', letterSpacing: '0.08em',
                    textTransform: 'uppercase', marginBottom: 6,
                  }}>Escalation Reason</div>
                  <div style={{
                    padding: '8px 12px',
                    background: 'var(--bad-bg)', border: '1px solid var(--bad-bd)',
                    borderRadius: 4, color: 'var(--bad)',
                    fontSize: 12, lineHeight: 1.5,
                  }}>
                    <div className="md-scope"><MarkdownContent source={data.escalationReason} /></div>
                  </div>
                </div>
              )}
              {data.owner && (
                <div style={{ marginBottom: 14 }}>
                  <div style={{
                    fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.08em',
                    textTransform: 'uppercase', marginBottom: 6,
                  }}>Creator</div>
                  <div style={{ fontSize: 12, color: 'var(--fg)' }}>{data.owner}</div>
                </div>
              )}
              {data.deps && data.deps.length > 0 && (
                <div style={{ marginBottom: 14 }}>
                  <div style={{
                    fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.08em',
                    textTransform: 'uppercase', marginBottom: 6,
                  }}>Dependencies</div>
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
                    {data.deps.map(dep => (
                      <div
                        key={dep.id}
                        onClick={() => pushDep(dep.id)}
                        style={{
                          display: 'flex', alignItems: 'center', gap: 8,
                          padding: '5px 8px',
                          background: 'var(--bg-card)',
                          border: '1px solid var(--rule)',
                          borderRadius: 3,
                          cursor: 'pointer',
                          fontSize: 12,
                        }}>
                        <span style={{
                          width: 7, height: 7, borderRadius: '50%',
                          background: DEP_STATUS_DOT[dep.status] || 'var(--fg-faint)',
                          flexShrink: 0,
                        }} />
                        <span style={{
                          fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
                          color: 'var(--accent)', flexShrink: 0,
                        }}>{dep.id}</span>
                        <span style={{ color: 'var(--fg-ghost)', flexShrink: 0 }}>—</span>
                        <span style={{
                          color: 'var(--fg)',
                          overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap',
                        }}>{dep.title}</span>
                      </div>
                    ))}
                  </div>
                </div>
              )}
              {data.attachments && data.attachments.length > 0 && (
                <div style={{ marginBottom: 14 }}>
                  <div style={{
                    fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.08em',
                    textTransform: 'uppercase', marginBottom: 6,
                  }}>Attachments</div>
                  <div style={{ display: 'flex', flexWrap: 'wrap', gap: 8 }}>
                    {data.attachments.map(att => (
                      <AttachmentItem
                        key={att.uuid}
                        attachment={att}
                        onOpen={() => setLightbox({ src: '/api/attachment/' + encodeURIComponent(att.uuid), alt: att.filename })}
                      />
                    ))}
                  </div>
                </div>
              )}
              <div style={{
                fontSize: 10, color: 'var(--fg-faint)', letterSpacing: '0.08em',
                textTransform: 'uppercase', marginBottom: 6,
              }}>Description</div>
              <div style={{ fontSize: 12, lineHeight: 1.5, color: 'var(--fg)' }}>
                {data.description
                  ? <div className="md-scope"><MarkdownContent source={data.description} /></div>
                  : <span style={{ color: 'var(--fg-faint)' }}>(no description)</span>}
              </div>
            </React.Fragment>
          )}
        </div>
  );

  if (mobile) {
    return (
      <div
        onClick={onClose}
        style={{ position: 'fixed', inset: 0, background: 'rgba(39,40,34,0.4)', zIndex: 1000 }}>
        <div
          data-testid="issue-modal"
          data-mobile="true"
          onClick={e => e.stopPropagation()}
          style={{
            position: 'absolute', inset: 0,
            background: 'var(--bg)',
            display: 'flex', flexDirection: 'column',
            overflow: 'hidden',
            paddingTop: 'env(safe-area-inset-top, 0px)',
            paddingBottom: 'env(safe-area-inset-bottom, 0px)',
          }}>
          {headerRow}
          {chipsRow}
          {bodyContent}
        </div>
        {lightbox && (
          <ImageLightbox src={lightbox.src} alt={lightbox.alt} onClose={() => setLightbox(null)} />
        )}
        {fixOpen && (
          <FixCardModal
            cardId={currentId}
            configs={directorConfigs}
            defaultConfigValue={directorConfigValue}
            onClose={() => setFixOpen(false)}
            onSubmit={onFixCard}
            onSuccess={onClose}
          />
        )}
        {agentOpen && data && (
          <AgentModal
            cardId={currentId}
            currentAgent={data.agentOverride || ''}
            options={runtimes}
            onClose={() => setAgentOpen(false)}
            onSubmit={onSetAgent}
            onSuccess={detail => setData(detail)}
          />
        )}
      </div>
    );
  }

  return (
    <div
      onClick={onClose}
      style={{
        position: 'fixed', inset: 0,
        background: 'rgba(39,40,34,0.4)',
        display: 'flex', alignItems: 'flex-start', justifyContent: 'center',
        paddingTop: '6vh',
        zIndex: 1000,
      }}>
      <div
        data-testid="issue-modal"
        onClick={e => e.stopPropagation()}
        style={{
          background: 'var(--bg)',
          border: '1px solid var(--rule)',
          borderRadius: 6,
          boxShadow: '0 8px 24px rgba(39,40,34,0.18)',
          width: 'min(720px, 92vw)',
          maxHeight: '80vh',
          display: 'flex', flexDirection: 'column',
          overflow: 'hidden',
        }}>
        {headerRow}
        {chipsRow}
        {bodyContent}
      </div>
      {lightbox && (
        <ImageLightbox src={lightbox.src} alt={lightbox.alt} onClose={() => setLightbox(null)} />
      )}
      {fixOpen && (
        <FixCardModal
          cardId={currentId}
          configs={directorConfigs}
          defaultConfigValue={directorConfigValue}
          onClose={() => setFixOpen(false)}
          onSubmit={onFixCard}
          onSuccess={onClose}
        />
      )}
      {agentOpen && data && (
        <AgentModal
          cardId={currentId}
          currentAgent={data.agentOverride || ''}
          options={runtimes}
          onClose={() => setAgentOpen(false)}
          onSubmit={onSetAgent}
          onSuccess={detail => setData(detail)}
        />
      )}
    </div>
  );
}

// ─── Archived Agent View ──────────────────────────────────────────────────────

function ArchivedAgentView({ cardId, title }) {
  const paneIssue = { id: cardId, status: 'done' };
  return (
    <div style={{ flex: 1, padding: 16, display: 'flex', flexDirection: 'column', gap: 10, overflow: 'hidden' }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexShrink: 0 }}>
        <span style={{ fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 12, color: 'var(--fg-soft)', fontStyle: 'italic' }}>{title || cardId}</span>
        <span style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 9,
          color: 'var(--fg-faint)', background: 'var(--bg-panel)',
          border: '1px solid var(--rule)', borderRadius: 9999,
          padding: '0 5px', lineHeight: 1.6, letterSpacing: '0.08em',
          textTransform: 'uppercase',
        }}>archived</span>
      </div>
      <div style={{ flex: 1, minHeight: 0 }}>
        <AgentPane issue={paneIssue} window={cardId} lines={[]} terminalDark={themeIsDark()} cardId={cardId} readOnly={true} archived={true} />
      </div>
    </div>
  );
}

// ─── Director Landing ─────────────────────────────────────────────────────────

function useDirectorConfigs() {
  const [configs, setConfigs] = React.useState(null);

  React.useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const resp = await fetch('/api/director/configs', { cache: 'no-store' });
        const body = await resp.json().catch(() => ([]));
        if (cancelled) return;
        setConfigs(Array.isArray(body) ? body : []);
      } catch (e) {
        if (!cancelled) setConfigs([]);
      }
    })();
    return () => { cancelled = true; };
  }, []);

  return configs;
}

function useRuntimes() {
  const [runtimes, setRuntimes] = React.useState(null);

  React.useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const resp = await fetch('/api/runtimes', { cache: 'no-store' });
        if (!resp.ok) return;
        const body = await resp.json();
        if (!cancelled && Array.isArray(body)) setRuntimes(body);
      } catch {
        // Leave config unknown if the request fails.
      }
    })();
    return () => { cancelled = true; };
  }, []);

  return runtimes;
}

function ParamPill({ k, v }) {
  return (
    <span style={{
      fontFamily: 'JetBrains Mono, monospace',
      fontSize: 11,
      color: 'var(--fg-soft)',
      background: 'var(--bg-panel)',
      border: '1px solid var(--rule)',
      borderRadius: 9999,
      padding: '2px 8px',
      whiteSpace: 'nowrap',
    }}>
      {k}={v}
    </span>
  );
}

function ConfigPill({ value, options, onChange, open, setOpen, emptyLabel = 'config' }) {
  const ref = React.useRef(null);

  React.useEffect(() => {
    if (!open) return;
    function handler(e) {
      if (ref.current && !ref.current.contains(e.target)) setOpen(false);
    }
    document.addEventListener('mousedown', handler);
    return () => document.removeEventListener('mousedown', handler);
  }, [open, setOpen]);

  return (
    <div ref={ref} style={{ position: 'relative' }}>
      <button
        onClick={() => setOpen(o => !o)}
        style={{
          fontFamily: 'JetBrains Mono, monospace',
          fontSize: 11,
          color: 'var(--accent)',
          background: 'var(--bg-panel)',
          border: '1px solid var(--rule)',
          borderRadius: 9999,
          padding: '2px 10px',
          cursor: 'pointer',
          display: 'flex',
          alignItems: 'center',
          gap: 4,
        }}>
        {value || emptyLabel}
        <span style={{ fontSize: 9 }}>▾</span>
      </button>
      {open && (
        <div style={{
          position: 'absolute',
          top: 'calc(100% + 4px)',
          left: 0,
          background: 'var(--bg-card)',
          border: '1px solid var(--rule)',
          borderRadius: 6,
          boxShadow: '0 4px 12px rgba(39,40,34,0.12)',
          zIndex: 100,
          minWidth: 160,
          overflow: 'hidden',
          animation: 'slideDown 0.12s ease',
        }}>
          {options === null ? (
            <div style={{
              padding: '8px 12px',
              fontFamily: 'JetBrains Mono, monospace',
              fontSize: 11,
              color: 'var(--fg-faint)',
            }}>loading…</div>
          ) : options.map(opt => (
            <button
              key={opt.name}
              onClick={() => { onChange(opt.name); setOpen(false); }}
              style={{
                display: 'block',
                width: '100%',
                textAlign: 'left',
                padding: '7px 12px',
                fontFamily: 'JetBrains Mono, monospace',
                fontSize: 11,
                color: opt.name === value ? 'var(--accent)' : 'var(--fg)',
                background: opt.name === value ? 'var(--bg-panel)' : 'transparent',
                border: 'none',
                cursor: 'pointer',
              }}
              onMouseEnter={e => { if (opt.name !== value) e.currentTarget.style.background = 'var(--bg-panel)'; }}
              onMouseLeave={e => { if (opt.name !== value) e.currentTarget.style.background = 'transparent'; }}
            >
              {opt.label || opt.name}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

function PlanModeSwitch({ value, onChange, disabled }) {
  return (
    <button
      data-testid="director-plan-mode-switch"
      aria-pressed={value}
      disabled={disabled}
      onClick={() => onChange(!value)}
      style={{
        display: 'flex',
        alignItems: 'center',
        gap: 6,
        fontFamily: 'JetBrains Mono, monospace',
        fontSize: 11,
        color: value ? 'var(--warn)' : 'var(--fg-soft)',
        background: value ? 'var(--warn-bg)' : 'var(--bg-panel)',
        border: `1px solid ${value ? 'var(--warn-bd)' : 'var(--rule)'}`,
        borderRadius: 9999,
        padding: '3px 10px',
        cursor: disabled ? 'default' : 'pointer',
        opacity: disabled ? 0.6 : 1,
        transition: 'background 0.15s, color 0.15s, border-color 0.15s',
      }}>
      <span style={{
        width: 10, height: 10,
        borderRadius: '50%',
        background: value ? 'var(--warn)' : 'var(--rule-strong)',
        transition: 'background 0.15s',
        flexShrink: 0,
      }} />
      Plan Mode
    </button>
  );
}

// Accepted by both composers' file pickers: images plus common plain-text
// formats. The server sniffs bytes and returns 415 for anything else — this
// is a UX hint, not the enforcement point.
const ATTACHMENT_ACCEPT = 'image/*,text/*,.md,.markdown,.txt,.json,.csv,.log,.yaml,.yml';

// useAttachments backs both director composers' attach affordance: staging
// files via the session-less POST /api/director/uploads endpoint
// (internal/webapi/director_uploads.go), tracking upload-in-flight state per
// attachment, and handing back the uploaded ids on send.
function useAttachments() {
  const [attachments, setAttachments] = React.useState([]);
  const anyUploading = attachments.some(a => !a.id);

  async function uploadAttachment(file) {
    const key = `${Date.now()}-${Math.random().toString(36).slice(2)}`;
    setAttachments(prev => [...prev, { key, id: null, name: file.name }]);
    try {
      const form = new FormData();
      form.append('file', file);
      const resp = await fetch('/api/director/uploads', { method: 'POST', body: form });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      const body = await resp.json();
      setAttachments(prev => prev.map(a => (a.key === key ? { ...a, id: body.id, name: body.name || a.name } : a)));
    } catch (e) {
      setAttachments(prev => prev.filter(a => a.key !== key));
    }
  }

  function handleFiles(fileList) {
    Array.from(fileList || []).forEach(uploadAttachment);
  }

  function removeAttachment(key) {
    setAttachments(prev => prev.filter(a => a.key !== key));
  }

  // takeIds returns the ids of successfully uploaded attachments and clears
  // the staged list — call it only once the caller has committed to sending.
  function takeIds() {
    const ids = attachments.filter(a => a.id).map(a => a.id);
    setAttachments([]);
    return ids;
  }

  return { attachments, uploadAttachment, handleFiles, removeAttachment, takeIds, anyUploading };
}

// AttachmentChips renders one chip per staged attachment, labelled with its
// real filename once uploaded ("uploading…" while pending).
function AttachmentChips({ attachments, onRemove, style }) {
  if (attachments.length === 0) return null;
  return (
    <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, ...style }}>
      {attachments.map(a => (
        <span key={a.key} style={{
          display: 'inline-flex', alignItems: 'center', gap: 4,
          fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
          background: 'var(--bg-panel)', border: '1px solid var(--rule)',
          borderRadius: 4, padding: '2px 6px 2px 8px',
          color: a.id ? 'var(--fg)' : 'var(--fg-soft)',
        }}>
          {a.id ? a.name : 'uploading…'}
          <button
            onClick={() => onRemove(a.key)}
            title="Remove attachment"
            style={{
              border: 'none', background: 'transparent', cursor: 'pointer',
              color: 'var(--fg-soft)', fontSize: 12, lineHeight: 1, padding: 0,
            }}>×</button>
        </span>
      ))}
    </div>
  );
}

// PromptBox is the New session landing composer: text plus optional
// attachments (attach button, drag/drop, and Ctrl/Cmd-V clipboard paste for
// images).
function PromptBox({ value, onChange, onSend, configValue, configs, onConfigChange, large }) {
  const [configOpen, setConfigOpen] = React.useState(false);
  const selectedConfig = configs ? configs.find(c => c.name === configValue) : null;
  const { attachments, handleFiles, removeAttachment, takeIds, uploadAttachment, anyUploading } = useAttachments();
  const [dragOver, setDragOver] = React.useState(false);
  const textareaRef = React.useRef(null);
  const fileInputRef = React.useRef(null);
  const isEmpty = (!value || !value.trim()) && attachments.length === 0;
  const canSend = !isEmpty && !anyUploading;

  React.useLayoutEffect(() => {
    const textarea = textareaRef.current;
    const end = textarea.value.length;
    if (end === 0) return;
    textarea.setSelectionRange(end, end);
    textarea.scrollTop = textarea.scrollHeight;
  }, []);

  function handleSendClick() {
    if (!canSend) return;
    onSend(takeIds());
  }

  function handleKeyDown(e) {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      handleSendClick();
    }
  }

  // Pasting a screenshot is the primary way an image gets attached, so image
  // clipboard items are uploaded and the default paste is suppressed; plain
  // text paste is left alone to insert normally.
  function handlePaste(e) {
    const items = Array.from(e.clipboardData?.items || []);
    const imageItems = items.filter(it => it.kind === 'file' && it.type.startsWith('image/'));
    if (imageItems.length === 0) return;
    e.preventDefault();
    imageItems.forEach(it => {
      const file = it.getAsFile();
      if (file) uploadAttachment(file);
    });
  }

  return (
    <div
      onDragOver={e => { e.preventDefault(); setDragOver(true); }}
      onDragLeave={() => setDragOver(false)}
      onDrop={e => { e.preventDefault(); setDragOver(false); handleFiles(e.dataTransfer.files); }}
      style={{
      background: dragOver ? 'var(--accent-bg)' : 'var(--bg-card)',
      border: dragOver ? '1px dashed var(--accent)' : '1px solid var(--rule)',
      borderRadius: 8,
      boxShadow: '0 2px 8px rgba(39,40,34,0.08)',
      width: large ? 'min(640px, 92vw)' : '100%',
      display: 'flex',
      flexDirection: 'column',
      overflow: 'visible',
    }}>
      <div style={{
        display: 'flex',
        alignItems: 'center',
        gap: 6,
        padding: '8px 12px',
        borderBottom: '1px solid var(--rule-soft)',
        flexWrap: 'wrap',
      }}>
        <ConfigPill
          value={configValue}
          options={configs}
          onChange={onConfigChange}
          open={configOpen}
          setOpen={setConfigOpen}
        />
        {selectedConfig && (
          <React.Fragment>
            <ParamPill k="runtime" v={selectedConfig.runtime} />
            <ParamPill k="model" v={selectedConfig.model} />
            {selectedConfig.effort && <ParamPill k="effort" v={selectedConfig.effort} />}
          </React.Fragment>
        )}
      </div>

      <AttachmentChips attachments={attachments} onRemove={removeAttachment} style={{ padding: '10px 14px 0' }} />

      <input
        ref={fileInputRef}
        type="file"
        accept={ATTACHMENT_ACCEPT}
        multiple
        style={{ display: 'none' }}
        onChange={e => { handleFiles(e.target.files); e.target.value = ''; }}
      />

      <textarea
        ref={textareaRef}
        value={value}
        onChange={e => onChange(e.target.value)}
        onKeyDown={handleKeyDown}
        onPaste={handlePaste}
        placeholder="what should the director work on?"
        rows={large ? 5 : 3}
        style={{
          resize: 'none',
          border: 'none',
          outline: 'none',
          padding: '12px 14px',
          fontFamily: 'IBM Plex Sans, sans-serif',
          fontSize: 14,
          color: 'var(--fg)',
          background: 'transparent',
          lineHeight: 1.5,
        }}
      />

      <div style={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'space-between',
        padding: '6px 10px',
        borderTop: '1px solid var(--rule-soft)',
      }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <button
            onClick={() => fileInputRef.current?.click()}
            title="Attach file"
            style={{
              flexShrink: 0, width: 24, height: 24, borderRadius: '50%',
              border: '1px solid var(--rule)', cursor: 'pointer',
              background: 'var(--bg-card)', color: 'var(--fg-soft)',
              display: 'flex', alignItems: 'center', justifyContent: 'center',
            }}>
            <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
              <path d="M21.44 11.05l-9.19 9.19a6 6 0 0 1-8.49-8.49l9.19-9.19a4 4 0 0 1 5.66 5.66l-9.2 9.19a2 2 0 0 1-2.83-2.83l8.49-8.48" />
            </svg>
          </button>
          <span style={{
            fontFamily: 'JetBrains Mono, monospace',
            fontSize: 10,
            color: 'var(--fg-ghost)',
          }}>↵ to send · ⇧↵ for newline</span>
        </div>
        <button
          onClick={handleSendClick}
          disabled={!canSend}
          title="send"
          style={{
            width: 28, height: 28,
            borderRadius: '50%',
            border: 'none',
            background: canSend ? 'var(--accent)' : 'var(--rule-strong)',
            color: 'var(--fg-on-fill)',
            cursor: canSend ? 'pointer' : 'not-allowed',
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'center',
            fontSize: 14,
            transition: 'background 0.15s',
            flexShrink: 0,
          }}>
          ▸
        </button>
      </div>
    </div>
  );
}

const DRAFT_KEY = 'orcha:director:draftPrompt';
const FIX_LAST_CONFIG_KEY = 'orcha:fix:lastConfig';
const USER_EMAIL_KEY ='orcha.userEmail';
const FIX_CARD_PROMPT_TEMPLATE = 'Card "{cardId}" got the "human" label, meaning it is stuck and needs human intervention. Investigate why it is stuck and figure out how to get it unstuck.';

function readStoredEmail() {
  try { return localStorage.getItem(USER_EMAIL_KEY) || ''; } catch { return ''; }
}

function UserEmailModal({ onSave }) {
  const [value, setValue] = React.useState('');
  const [error, setError] = React.useState('');

  function handleSave() {
    const trimmed = value.trim();
    if (!trimmed || !trimmed.includes('@') || trimmed.length < 3) {
      setError('Please enter a valid email address.');
      return;
    }
    try { localStorage.setItem(USER_EMAIL_KEY, trimmed); } catch {}
    onSave(trimmed);
  }

  return (
    <div style={{
      position: 'fixed', inset: 0, zIndex: 9999,
      background: 'rgba(0,0,0,0.45)',
      display: 'flex', alignItems: 'center', justifyContent: 'center',
    }}>
      <div style={{
        background: 'var(--bg)', border: '1px solid var(--rule)', borderRadius: 8,
        padding: '28px 32px', minWidth: 340, maxWidth: 480,
        boxShadow: '0 8px 32px rgba(0,0,0,0.18)',
      }}>
        <div style={{ fontSize: 15, fontWeight: 600, marginBottom: 8 }}>Your email address</div>
        <div style={{ fontSize: 13, color: 'var(--fg-mid)', marginBottom: 16 }}>
          Cards you create via the Director will be stamped with your email as the author.
        </div>
        <input
          type="email"
          autoFocus
          value={value}
          onChange={e => { setValue(e.target.value); setError(''); }}
          onKeyDown={e => { if (e.key === 'Enter') handleSave(); }}
          placeholder="you@example.com"
          style={{
            width: '100%', boxSizing: 'border-box',
            padding: '8px 10px', fontSize: 13,
            border: '1px solid ' + (error ? 'var(--bad)' : 'var(--rule-strong)'),
            borderRadius: 5, outline: 'none', marginBottom: 6,
          }}
        />
        {error && <div style={{ fontSize: 12, color: 'var(--bad)', marginBottom: 8 }}>{error}</div>}
        <button
          onClick={handleSave}
          style={{
            marginTop: 4, width: '100%', padding: '9px 0', fontSize: 13,
            background: 'var(--fg)', color: 'var(--fg-on-fill)', border: 'none',
            borderRadius: 5, cursor: 'pointer', fontWeight: 500,
          }}
        >Save</button>
      </div>
    </div>
  );
}

function readDraft(key) {
  try { return localStorage.getItem(key) || ''; } catch { return ''; }
}

function writeDraft(key, value) {
  try {
    if (value) localStorage.setItem(key, value);
    else localStorage.removeItem(key);
  } catch {}
}

function DirectorLanding({ configs, planMode, onPlanModeChange, configValue, onConfigChange, onSubmit }) {
  const [prompt, setPrompt] = React.useState(() => readDraft(DRAFT_KEY));
  const [error, setError] = React.useState(null);
  const [sending, setSending] = React.useState(false);

  function handlePromptChange(v) {
    setPrompt(v);
    writeDraft(DRAFT_KEY, v);
  }

  async function handleSend(attachmentIds) {
    if ((!prompt.trim() && (!attachmentIds || attachmentIds.length === 0)) || sending) return;
    setSending(true);
    setError(null);
    try {
      await onSubmit(prompt, attachmentIds);
      writeDraft(DRAFT_KEY, '');
    } catch (e) {
      setError(e.message || 'failed to start session');
      setSending(false);
    }
  }

  const caption = planMode
    ? 'new director session · starts in plan mode'
    : 'plan mode off — will execute directly';

  return (
    <div style={{
      flex: 1,
      display: 'flex',
      flexDirection: 'column',
      alignItems: 'center',
      justifyContent: 'center',
      padding: 32,
      position: 'relative',
    }}>
      <div style={{ position: 'absolute', top: 16, right: 16 }}>
        <PlanModeSwitch value={planMode} onChange={onPlanModeChange} />
      </div>

      <div style={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 12, width: '100%' }}>
        <PromptBox
          value={prompt}
          onChange={handlePromptChange}
          onSend={handleSend}
          configValue={configValue}
          configs={configs}
          onConfigChange={onConfigChange}
          large={true}
        />

        {error && (
          <div style={{
            fontFamily: 'JetBrains Mono, monospace',
            fontSize: 11,
            color: 'var(--bad)',
            background: 'var(--bad-bg)',
            border: '1px solid var(--bad-bd)',
            borderRadius: 4,
            padding: '5px 10px',
          }}>{error}</div>
        )}

        <span style={{
          fontFamily: 'JetBrains Mono, monospace',
          fontSize: 11,
          color: 'var(--fg-faint)',
        }}>{caption}</span>
      </div>
    </div>
  );
}

// ─── Director Session View ────────────────────────────────────────────────────

const DIR_STATUS_LABEL = {
  active:    'thinking…',
  running:   'thinking…',
  attention: 'awaiting input',
  idle:      'idle',
  closed:    'ended',
};
const DIR_STATUS_STYLE = {
  active:    { bg: 'var(--ok-bg)', color: 'var(--ok)', border: 'var(--ok-bd)' },
  running:   { bg: 'var(--ok-bg)', color: 'var(--ok)', border: 'var(--ok-bd)' },
  attention: { bg: 'var(--warn-bg)', color: 'var(--warn)', border: 'var(--warn-bd)' },
  idle:      { bg: 'var(--bg-panel)', color: 'var(--fg-soft)', border: 'var(--rule-strong)' },
  closed:    { bg: 'var(--bg-panel)', color: 'var(--fg-soft)', border: 'var(--rule-strong)' },
};

// PromptBanner renders the per-tool permission dialog detected in a TUI pane.
// promptData is a {id, question, options:[{key,label},...]} object from the
// API's pendingPrompt field, or null. answerUrl is the POST endpoint.
// On click it posts {key, prompt_id} and clears optimistically; the next poll confirms.
function PromptBanner({ promptData, answerUrl }) {
  const [inflight, setInflight] = React.useState(false);
  const [error, setError] = React.useState(null);
  const [reason, setReason] = React.useState('');
  // dismissedKey holds the stable ID of the prompt we optimistically hid after
  // an answer. It is cleared when promptData changes (disappears or becomes a
  // different prompt), so a future different dialog can show the banner again.
  const [dismissedKey, setDismissedKey] = React.useState(null);
  const promptKey = promptData ? promptData.id : null;

  // When the prompt disappears or is replaced by a new one, clear the local
  // suppression so re-occurrences of the same dialog text can show the banner.
  React.useEffect(() => {
    setDismissedKey(null);
    setReason('');
  }, [promptKey]);

  if (!promptData || dismissedKey === promptKey) return null;

  const rejectFeedback = promptData.kind === 'opencode-reject';
  const horizontal = promptData.kind === 'opencode-horizontal' || promptData.kind === 'opencode-always';

  async function handleAnswer(key) {
    if (inflight) return;
    setInflight(true);
    setError(null);
    try {
      const resp = await fetch(answerUrl, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ key, prompt_id: promptData.id, ...(rejectFeedback ? { reason } : {}) }),
      });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      // Optimistically hide; suppression clears when promptKey changes next poll.
      setDismissedKey(promptKey);
    } catch (e) {
      setError(e.message || 'request failed');
    } finally {
      setInflight(false);
    }
  }

  return (
    <div
      data-testid="prompt-banner"
      style={{
        flexShrink: 0,
        background: 'var(--warn-bg)', borderBottom: '1px solid var(--warn-bd)',
        padding: '10px 16px',
      }}
    >
      <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
        <span style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600,
          color: 'var(--warn)', background: 'var(--warn-bd)', borderRadius: 9999, padding: '2px 8px',
        }}>{promptData.kind === 'select' ? 'Action required' : 'Tool permission'}</span>
        <div style={{ flex: 1 }} />
        {rejectFeedback && (
          <input
            type="text"
            aria-label="Rejection feedback"
            placeholder="Tell OpenCode what to do differently"
            value={reason}
            disabled={inflight}
            onChange={event => setReason(event.target.value)}
            onKeyDown={event => {
              if (event.key === 'Enter' && !event.nativeEvent.isComposing) handleAnswer('confirm-reject');
            }}
            style={{
              flex: '1 1 260px', fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
              background: 'var(--bg-panel)', color: 'var(--fg)',
              border: '1px solid var(--rule-strong)', borderRadius: 4, padding: '4px 8px',
            }}
          />
        )}
        {promptData.options.map((opt, i) => {
          // For a select-kind prompt, no option is styled as the primary/
          // recommended action — e.g. "Switch to Sonnet" versus "Continue
          // with Fable" is a spending decision belonging to the human, and
          // visually nominating a default would nudge it.
          const primary = horizontal ? opt.active === true : promptData.kind !== 'select' && i === 0;
          return (
            <button
              key={opt.key}
              disabled={inflight}
              aria-current={horizontal && opt.active ? true : undefined}
              onClick={() => handleAnswer(opt.key)}
              style={{
                fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
                borderRadius: 4, padding: '4px 12px',
                cursor: inflight ? 'not-allowed' : 'pointer',
                opacity: inflight ? 0.6 : 1,
                background: primary ? 'var(--warn)' : 'transparent',
                color: primary ? 'var(--fg-on-fill)' : 'var(--fg)',
                border: primary ? 'none' : '1px solid var(--rule-strong)',
                transition: 'opacity 0.12s',
              }}
            >{opt.label}</button>
          );
        })}
      </div>
      {promptData.context && (
        <pre style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 10,
          background: 'var(--warn-bg)', border: '1px solid var(--warn-bd)', color: 'var(--warn)',
          borderRadius: 4, padding: '6px 8px', margin: '6px 0 0 0',
          whiteSpace: 'pre-wrap', wordBreak: 'break-all', overflowX: 'auto',
        }}>{promptData.context}</pre>
      )}
      {promptData.question && (
        <div style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg)',
          marginTop: 4,
        }}>
          {promptData.question}
        </div>
      )}
      {error && (
        <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)', marginTop: 4 }}>
          {error}
        </div>
      )}
    </div>
  );
}

// AskUserQuestionDiagnosticBanner renders in place of PromptBanner when the
// backend detects an AskUserQuestion form on screen but has no structured
// PreToolUse row for it (the managed hook did not deliver it). It never
// offers numbered-choice buttons — the full questions[] payload cannot be
// recovered from the pane, so the only correct action is diagnosing the hook.
function AskUserQuestionDiagnosticBanner({ message }) {
  if (!message) return null;
  return (
    <div
      data-testid="askuserquestion-diagnostic-banner"
      style={{
        flexShrink: 0,
        background: 'var(--warn-bg)', borderBottom: '1px solid var(--warn-bd)',
        padding: '10px 16px',
      }}
    >
      <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
        <span style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600,
          color: 'var(--warn)', background: 'var(--warn-bd)', borderRadius: 9999, padding: '2px 8px',
        }}>AskUserQuestion</span>
      </div>
      <div style={{
        fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--warn)',
        marginTop: 6,
      }}>
        {message}
      </div>
    </div>
  );
}

const MOBILE_ASK_SHEET_PEEK_PX = 120;
const MOBILE_ASK_SHEET_SNAP_ORDER = ['peek', 'open', 'full'];

function mobileAskSheetHeights(viewportHeight) {
  const full = Math.round(viewportHeight * 0.9);
  const peek = Math.min(MOBILE_ASK_SHEET_PEEK_PX, full);
  return {
    peek,
    open: Math.max(peek, Math.round(viewportHeight * 0.4)),
    full,
  };
}

function nearestMobileAskSheetSnap(height, heights) {
  return MOBILE_ASK_SHEET_SNAP_ORDER.reduce((nearest, candidate) =>
    Math.abs(heights[candidate] - height) < Math.abs(heights[nearest] - height) ? candidate : nearest
  , 'peek');
}

function PinnedAskQuestion({ sessionId, toolUseId, rowId, questions, onAnswered, onDismiss, mobile = false, onSheetHeightChange }) {
  const [answers, setAnswers] = React.useState(() =>
    questions.map(() => ({ selectedOptions: [], customText: '', otherSelected: false }))
  );
  const [submitting, setSubmitting] = React.useState(false);
  const [error, setError] = React.useState(null);
  const [sheetSnap, setSheetSnap] = React.useState(mobile ? 'peek' : 'open');
  const [dragHeight, setDragHeight] = React.useState(null);
  const [dragging, setDragging] = React.useState(false);
  const [viewportHeight, setViewportHeight] = React.useState(() =>
    typeof window === 'undefined' ? 800 : (window.visualViewport?.height || window.innerHeight)
  );
  const otherInputRefs = React.useRef({});
  const sheetRef = React.useRef(null);
  const dragRef = React.useRef(null);

  // A polling rewrite can change toolUseId while retaining the stable rowId.
  // Preserve answers and sheet position in that case; only a genuinely new
  // pending row gets a fresh form at the open snap point.
  React.useEffect(() => {
    const activeDrag = dragRef.current;
    if (activeDrag?.captureTarget?.hasPointerCapture?.(activeDrag.pointerId)) {
      activeDrag.captureTarget.releasePointerCapture(activeDrag.pointerId);
    }
    setAnswers(questions.map(() => ({ selectedOptions: [], customText: '', otherSelected: false })));
    setSubmitting(false);
    setError(null);
    setDragHeight(null);
    setDragging(false);
    dragRef.current = null;
    if (!mobile) {
      setSheetSnap('open');
      return undefined;
    }
    // Mount at peek for one frame so a newly detected row visibly opens to
    // 40vh using the same 240ms ease-out motion as every later snap.
    setSheetSnap('peek');
    const frame = requestAnimationFrame(() => setSheetSnap('open'));
    return () => cancelAnimationFrame(frame);
  }, [rowId, mobile]); // eslint-disable-line react-hooks/exhaustive-deps

  React.useEffect(() => {
    if (!mobile) return undefined;
    const viewport = window.visualViewport;
    const measure = () => setViewportHeight(viewport?.height || window.innerHeight);
    measure();
    window.addEventListener('resize', measure);
    if (viewport) viewport.addEventListener('resize', measure);
    return () => {
      window.removeEventListener('resize', measure);
      if (viewport) viewport.removeEventListener('resize', measure);
    };
  }, [mobile]);

  const sheetHeights = mobileAskSheetHeights(viewportHeight);
  const sheetHeight = dragHeight == null ? sheetHeights[sheetSnap] : dragHeight;

  React.useLayoutEffect(() => {
    if (!mobile || !onSheetHeightChange || !sheetRef.current) return undefined;
    // sheetHeight is the measured drag height or the viewport-derived snap
    // height. Publishing that target keeps thread clearance synchronized
    // throughout the sheet's CSS transition instead of reporting only the
    // transition's first animation frame.
    onSheetHeightChange(sheetHeight);
    return undefined;
  }, [mobile, onSheetHeightChange, sheetHeight]);

  React.useEffect(() => () => {
    if (onSheetHeightChange) onSheetHeightChange(0);
  }, [onSheetHeightChange]);

  // A pending question remains unanswered until it is submitted. Give the
  // user 30 seconds at open/full before returning it to the persistent peek;
  // selections and custom text deliberately remain untouched.
  React.useEffect(() => {
    if (!mobile || sheetSnap === 'peek' || dragging || submitting) return undefined;
    const timer = setTimeout(() => setSheetSnap('peek'), 30000);
    return () => clearTimeout(timer);
  }, [mobile, rowId, sheetSnap, dragging, submitting]);

  React.useEffect(() => () => {
    const drag = dragRef.current;
    if (drag?.captureTarget?.hasPointerCapture?.(drag.pointerId)) drag.captureTarget.releasePointerCapture(drag.pointerId);
    dragRef.current = null;
  }, []);

  function beginSheetDrag(e) {
    if (!mobile || e.button !== 0 || e.target.closest('button')) return;
    const measuredHeight = sheetRef.current?.getBoundingClientRect().height || sheetHeight;
    dragRef.current = {
      pointerId: e.pointerId,
      startY: e.clientY,
      startHeight: measuredHeight,
      lastY: e.clientY,
      lastTime: e.timeStamp,
      velocity: 0,
      captureTarget: e.currentTarget,
    };
    e.currentTarget.setPointerCapture?.(e.pointerId);
    setDragHeight(measuredHeight);
    setDragging(true);
    e.preventDefault();
  }

  function moveSheetDrag(e) {
    const drag = dragRef.current;
    if (!drag || drag.pointerId !== e.pointerId) return;
    const nextHeight = Math.max(sheetHeights.peek, Math.min(sheetHeights.full, drag.startHeight + drag.startY - e.clientY));
    const elapsed = e.timeStamp - drag.lastTime;
    if (elapsed > 0) drag.velocity = (drag.lastY - e.clientY) / elapsed;
    drag.lastY = e.clientY;
    drag.lastTime = e.timeStamp;
    setDragHeight(nextHeight);
    e.preventDefault();
  }

  function finishSheetDrag(e) {
    const drag = dragRef.current;
    if (!drag || drag.pointerId !== e.pointerId) return;
    const measuredHeight = sheetRef.current?.getBoundingClientRect().height || sheetHeight;
    const projectedHeight = measuredHeight + drag.velocity * 160;
    const nextSnap = nearestMobileAskSheetSnap(projectedHeight, sheetHeights);
    if (drag.captureTarget?.hasPointerCapture?.(e.pointerId)) drag.captureTarget.releasePointerCapture(e.pointerId);
    dragRef.current = null;
    setDragging(false);
    setDragHeight(null);
    setSheetSnap(nextSnap);
  }

  function toggleOption(qIdx, label, multiSelect) {
    setAnswers(prev => prev.map((a, i) => {
      if (i !== qIdx) return a;
      const already = a.selectedOptions.includes(label);
      if (multiSelect) {
        const selectedOptions = already ? a.selectedOptions.filter(l => l !== label) : [...a.selectedOptions, label];
        return { ...a, selectedOptions };
      }
      return { ...a, selectedOptions: [label], otherSelected: false };
    }));
  }

  function toggleOther(qIdx, multiSelect) {
    // Read current visual state before the updater so the focus decision is
    // consistent and side-effect-free (state updaters may run more than once).
    const cur = answers[qIdx];
    const currentlyOn = cur ? cur.otherSelected || cur.customText !== '' : false;
    setAnswers(prev => prev.map((a, i) => {
      if (i !== qIdx) return a;
      if (multiSelect) {
        return currentlyOn
          ? { ...a, otherSelected: false, customText: '' }
          : { ...a, otherSelected: true };
      }
      return { ...a, otherSelected: true, selectedOptions: [] };
    }));
    // Focus the text input only when activating Other, not when deactivating.
    if ((!multiSelect || !currentlyOn) && otherInputRefs.current[qIdx]) {
      otherInputRefs.current[qIdx].focus();
    }
  }

  function setCustomText(qIdx, text, multiSelect) {
    setAnswers(prev => prev.map((a, i) => {
      if (i !== qIdx) return a;
      // With allowNotes the text accompanies a selected option.
      if (!multiSelect && !questions[qIdx]?.allowNotes && text !== '') {
        return { ...a, customText: text, selectedOptions: [], otherSelected: true };
      }
      return { ...a, customText: text };
    }));
  }

  function isSubmittable() {
    return questions.every((_, i) => {
      const a = answers[i] || { selectedOptions: [], customText: '' };
      return a.selectedOptions.length > 0 || a.customText.trim() !== '';
    });
  }

  async function handleSubmit() {
    if (!isSubmittable() || submitting) return;
    setSubmitting(true);
    setError(null);
    try {
      const resp = await fetch(
        `/api/director/sessions/${encodeURIComponent(sessionId)}/answer-question`,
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
      );
      if (!resp.ok) {
        const body = await resp.text().catch(() => '');
        throw new Error(`HTTP ${resp.status}: ${body}`);
      }
      if (onAnswered) onAnswered(rowId, answers.map(a => ({ selectedOptions: a.selectedOptions, customText: a.customText })));
      onDismiss();
    } catch (e) {
      setError(e.message || String(e));
      setSubmitting(false);
    }
  }

  if (mobile) {
    const peeked = sheetSnap === 'peek';
    const optionControlStyle = (selected, multiSelect) => ({
      appearance: 'none', WebkitAppearance: 'none',
      width: 18, height: 18, flexShrink: 0, marginTop: 1,
      borderRadius: multiSelect ? 4 : '50%',
      border: selected ? '5.5px solid var(--warn)' : '1.5px solid var(--rule-strong)',
      background: 'var(--bg-card)', cursor: submitting ? 'not-allowed' : 'pointer',
    });
    return (
      <div
        ref={sheetRef}
        data-testid="director-mobile-ask-question-sheet"
        data-sheet-snap={sheetSnap}
        style={{
          position: 'fixed', left: 0, right: 0, bottom: 0, zIndex: 40,
          height: sheetHeight,
          background: 'var(--warn-bg)', borderTop: '1px solid var(--warn-bd)',
          borderRadius: '18px 18px 0 0', boxShadow: '0 -8px 28px rgba(39,40,34,0.14)',
          display: 'flex', flexDirection: 'column', overflow: 'hidden',
          transition: dragging ? 'none' : 'height 240ms ease-out',
        }}
      >
        <div
          data-testid="director-mobile-ask-question-drag-handle"
          onPointerDown={beginSheetDrag}
          onPointerMove={moveSheetDrag}
          onPointerUp={finishSheetDrag}
          onPointerCancel={finishSheetDrag}
          onLostPointerCapture={finishSheetDrag}
          style={{ flexShrink: 0, touchAction: 'none', cursor: 'ns-resize', userSelect: 'none' }}
        >
          <div style={{ display: 'flex', justifyContent: 'center', padding: '8px 0 2px' }}>
            <span style={{ width: 40, height: 5, borderRadius: 3, background: 'var(--warn-bd)' }} />
          </div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, padding: '8px 18px 6px' }}>
            <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600, color: 'var(--warn)', background: 'var(--warn-bd)', borderRadius: 9999, padding: '2px 9px' }}>Question</span>
            {questions.length === 1 && questions[0].header && (
              <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 9, fontWeight: 600, color: 'var(--warn)', background: 'var(--warn-bd)', borderRadius: 9999, padding: '2px 7px', letterSpacing: '0.06em', textTransform: 'uppercase' }}>{questions[0].header}</span>
            )}
            <button
              type="button"
              aria-label="Collapse question sheet"
              onClick={() => setSheetSnap('peek')}
              style={{ marginLeft: 'auto', minWidth: 44, minHeight: 44, fontFamily: 'JetBrains Mono, monospace', fontSize: 16, lineHeight: 1, color: 'var(--warn)', background: 'none', border: 'none', cursor: 'pointer' }}
            >⌄</button>
          </div>
        </div>
        {!peeked && <div data-testid="director-mobile-ask-question-body" style={{ flex: 1, minHeight: 0, overflowY: 'auto', overscrollBehavior: 'contain', WebkitOverflowScrolling: 'touch', padding: '2px 18px 8px', display: 'flex', flexDirection: 'column', gap: 16 }}>
          {questions.map((q, qIdx) => {
            const ans = answers[qIdx] || { selectedOptions: [], customText: '', otherSelected: false };
            const otherOn = q.allowNotes && ans.selectedOptions.length > 0 ? false : ans.otherSelected || ans.customText !== '';
            const inputName = `pinned-askq-${rowId}-q${qIdx}`;
            const isPreviewLayout = isAUQPreviewLayout(q);
            return (
              <div key={qIdx} style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                {questions.length > 1 && q.header && (
                  <div><span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 9, fontWeight: 600, color: 'var(--warn)', background: 'var(--warn-bd)', borderRadius: 9999, padding: '2px 7px', letterSpacing: '0.06em', textTransform: 'uppercase' }}>{q.header}</span></div>
                )}
                <div style={{ fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 14.5, lineHeight: 1.5, fontWeight: 500, color: 'var(--fg)' }}>{q.question}</div>
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                  {Array.isArray(q.options) && q.options.map((opt, oIdx) => {
                    const selected = ans.selectedOptions.includes(opt.label);
                    return (
                      <label key={oIdx} style={{ display: 'flex', alignItems: 'flex-start', gap: 10, minHeight: 44, cursor: submitting ? 'not-allowed' : 'pointer', background: selected ? 'var(--warn-bg)' : 'var(--bg-card)', border: selected ? '1.5px solid var(--warn-bd)' : '1px solid var(--rule)', borderRadius: 10, padding: '11px 13px' }}>
                        <input type={q.multiSelect ? 'checkbox' : 'radio'} name={inputName} checked={selected} onChange={() => toggleOption(qIdx, opt.label, q.multiSelect)} disabled={submitting} style={optionControlStyle(selected, q.multiSelect)} />
                        <span style={{ minWidth: 0 }}>
                          <span style={{ display: 'block', fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 13.5, fontWeight: 500, color: 'var(--fg)' }}>{opt.label}</span>
                          {opt.description && <span style={{ display: 'block', fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 12, color: 'var(--fg-soft)', marginTop: 2 }}>{opt.description}</span>}
                        </span>
                      </label>
                    );
                  })}
                  <label style={{ display: 'flex', alignItems: 'center', gap: 10, minHeight: 44, cursor: submitting ? 'not-allowed' : 'pointer', background: otherOn ? 'var(--warn-bg)' : 'var(--bg-card)', border: otherOn ? '1.5px solid var(--warn-bd)' : '1px solid var(--rule)', borderRadius: 10, padding: '11px 13px' }}>
                    <input type={q.multiSelect ? 'checkbox' : 'radio'} name={inputName} checked={otherOn} onChange={() => toggleOther(qIdx, q.multiSelect)} disabled={submitting} style={optionControlStyle(otherOn, q.multiSelect)} />
                    <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)', flexShrink: 0 }}>{q.allowNotes ? 'Note' : isPreviewLayout ? 'Notes' : 'Other'}</span>
                    <input type="text" placeholder={q.allowNotes ? 'Optional note, or your own answer…' : isPreviewLayout ? 'Custom guidance…' : 'Type something…'} value={ans.customText} onChange={e => setCustomText(qIdx, e.target.value, q.multiSelect)} ref={el => { otherInputRefs.current[qIdx] = el; }} disabled={submitting} style={{ flex: 1, minWidth: 0, border: 'none', outline: 'none', fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 13, color: 'var(--fg)', background: 'transparent' }} />
                  </label>
                </div>
              </div>
            );
          })}
        </div>}
        {!peeked && <div style={{ flexShrink: 0, padding: '10px 18px calc(env(safe-area-inset-bottom, 0px) + 12px)', boxShadow: '0 -10px 14px -12px rgba(146,64,14,0.35)' }}>
          {error && <div role="alert" style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)', marginBottom: 8 }}>{error}</div>}
          <button type="button" onClick={handleSubmit} disabled={submitting || !isSubmittable()} style={{ width: '100%', height: 46, borderRadius: 12, border: 'none', background: submitting || !isSubmittable() ? 'var(--rule-strong)' : 'var(--warn)', color: 'var(--fg-on-fill)', fontFamily: 'JetBrains Mono, monospace', fontSize: 13, fontWeight: 500, cursor: submitting || !isSubmittable() ? 'not-allowed' : 'pointer' }}>{submitting ? 'Submitting…' : 'Submit'}</button>
        </div>}
      </div>
    );
  }

  return (
    <div
      data-testid="director-pinned-ask-question"
      style={{
        flexShrink: 0,
        background: 'var(--warn-bg)', borderTop: '1px solid var(--warn-bd)',
        padding: '10px 16px',
        maxHeight: 320, overflowY: 'auto',
      }}
    >
      <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 10 }}>
        <span style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600,
          color: 'var(--warn)', background: 'var(--warn-bd)', borderRadius: 9999, padding: '2px 8px',
        }}>Question</span>
      </div>
      {questions.map((q, qIdx) => {
        const ans = answers[qIdx] || { selectedOptions: [], customText: '', otherSelected: false };
        const otherOn = q.allowNotes && ans.selectedOptions.length > 0 ? false : ans.otherSelected || ans.customText !== '';
        const inputName = `pinned-askq-${toolUseId}-q${qIdx}`;
        const isPreviewLayout = isAUQPreviewLayout(q);
        return (
          <div key={qIdx} style={{ marginBottom: qIdx < questions.length - 1 ? 14 : 0 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 6, marginBottom: 6 }}>
              {q.header && (
                <span style={{
                  fontFamily: 'JetBrains Mono, monospace', fontSize: 9, fontWeight: 600,
                  color: 'var(--warn)', background: 'var(--warn-bd)', borderRadius: 9999, padding: '1px 6px',
                  letterSpacing: '0.06em', textTransform: 'uppercase',
                }}>{q.header}</span>
              )}
              <span style={{ fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 12, color: 'var(--fg)' }}>
                {q.question}
              </span>
            </div>
            <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
              {Array.isArray(q.options) && q.options.map((opt, oIdx) => {
                const selected = ans.selectedOptions.includes(opt.label);
                return (
                  <label key={oIdx} style={{
                    display: 'flex', alignItems: 'flex-start', gap: 6, cursor: submitting ? 'not-allowed' : 'pointer',
                    background: selected ? 'var(--warn-bg)' : 'transparent',
                    border: `1px solid ${selected ? 'var(--warn-bd)' : 'var(--rule)'}`,
                    borderRadius: 4, padding: '4px 8px',
                  }}>
                    <input
                      type={q.multiSelect ? 'checkbox' : 'radio'}
                      name={inputName}
                      checked={selected}
                      onChange={() => toggleOption(qIdx, opt.label, q.multiSelect)}
                      disabled={submitting}
                      style={{ marginTop: 2, accentColor: 'var(--warn)', flexShrink: 0 }}
                    />
                    <div>
                      <span style={{ fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 12, color: 'var(--fg)' }}>
                        {opt.label}
                      </span>
                      {opt.description && (
                        <span style={{ fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 11, color: 'var(--fg-soft)', marginLeft: 6 }}>
                          {opt.description}
                        </span>
                      )}
                    </div>
                  </label>
                );
              })}
              <label style={{
                display: 'flex', alignItems: 'center', gap: 6,
                cursor: submitting ? 'not-allowed' : 'pointer',
                border: `1px solid ${otherOn ? 'var(--warn-bd)' : 'var(--rule)'}`,
                borderRadius: 4, padding: '4px 8px',
                background: otherOn ? 'var(--warn-bg)' : 'transparent',
              }}>
                <input
                  type={q.multiSelect ? 'checkbox' : 'radio'}
                  name={inputName}
                  checked={otherOn}
                  onChange={() => toggleOther(qIdx, q.multiSelect)}
                  disabled={submitting}
                  style={{ marginTop: 2, accentColor: 'var(--warn)', flexShrink: 0 }}
                />
                <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-soft)', flexShrink: 0 }}>
                  {q.allowNotes ? 'Note' : isPreviewLayout ? 'Notes' : 'Other'}
                </span>
                <input
                  type="text"
                  placeholder={q.allowNotes ? 'Optional note, or your own answer…' : isPreviewLayout ? 'Custom guidance…' : 'Type something…'}
                  value={ans.customText}
                  onChange={e => setCustomText(qIdx, e.target.value, q.multiSelect)}
                  ref={el => { otherInputRefs.current[qIdx] = el; }}
                  disabled={submitting}
                  style={{
                    flex: 1, border: 'none', outline: 'none',
                    fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 12,
                    color: 'var(--fg)', background: 'transparent',
                  }}
                />
              </label>
            </div>
          </div>
        );
      })}
      {error && (
        <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)', marginTop: 8 }}>
          {error}
        </div>
      )}
      <button
        type="button"
        onClick={handleSubmit}
        disabled={submitting || !isSubmittable()}
        style={{
          marginTop: 10,
          fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
          borderRadius: 4, padding: '5px 14px',
          background: submitting || !isSubmittable() ? 'var(--rule-strong)' : 'var(--warn)',
          color: 'var(--fg-on-fill)', border: 'none',
          cursor: submitting || !isSubmittable() ? 'not-allowed' : 'pointer',
          transition: 'background 0.12s',
        }}
      >{submitting ? 'Submitting…' : 'Submit'}</button>
    </div>
  );
}

// usageAtLimit reports whether a provider's quota is used up. Usage that is
// missing (not loaded, fetch failed, null window) counts as not at the limit.
function usageAtLimit(providerUsage) {
  return [providerUsage?.fiveHour, providerUsage?.sevenDay].some(v => typeof v === 'number' && v >= 100);
}

function DirectorSessionView({ sessionId, isMobile, onOpenDrawer, attentionCount, usage }) {
  const draftKey = `${DRAFT_KEY}:${sessionId}`;
  const currentSessionId = React.useRef(null);
  const restoringDraft = React.useRef(null);
  const pendingSend = React.useRef(null);
  const [session, setSession] = React.useState(null);
  const allConfigs = useDirectorConfigs();
  const [sessionPlanMode, setSessionPlanMode] = React.useState(true);
  const [prompt, setPrompt] = React.useState('');
  const [sendError, setSendError] = React.useState(null);
  const [sending, setSending] = React.useState(false);
  const [ending, setEnding] = React.useState(false);
  const [interruptInflight, setInterruptInflight] = React.useState(false);
  const [interruptError, setInterruptError] = React.useState(null);
  const [stopOpen, setStopOpen] = React.useState(false);
  const [overflowOpen, setOverflowOpen] = React.useState(false);
  const [floatingFaded, setFloatingFaded] = React.useState(false);
  const [optimisticMessages, setOptimisticMessages] = React.useState([]);
  const [permissionData, setPermissionData] = React.useState(null);
  const [permissionError, setPermissionError] = React.useState(null);
  const [permissionInflight, setPermissionInflight] = React.useState(false);
  // pendingPlan binds the plan banner to the exact revision it was derived
  // from: { toolUseId, rowId, plan } for the latest unresolved, non-draft
  // ExitPlanMode tool_use, or null when nothing is pending. approve-plan
  // sends toolUseId back to the server so a decision can never be applied to
  // a plan revision other than the one currently on screen.
  const [pendingPlan, setPendingPlan] = React.useState(null);
  const unresolvedPlan = pendingPlan != null;
  const [planDecideInflight, setPlanDecideInflight] = React.useState(false);
  const [planDecideError, setPlanDecideError] = React.useState(null);
  // reminderNotDelivered: the plan approval itself succeeded (pendingPlan is
  // already cleared) but the post-approval Director reminder could not be
  // verified as delivered. Kept separate from planDecideError/unresolvedPlan
  // so the resend banner stays visible after the plan banner itself is gone.
  const [reminderNotDelivered, setReminderNotDelivered] = React.useState(false);
  const [resendReminderInflight, setResendReminderInflight] = React.useState(false);
  const [pendingQuestion, setPendingQuestion] = React.useState(null);
  // questionWaiting stays true for a question the user only dismissed from
  // view: its form is still open in the TUI.
  const [questionWaiting, setQuestionWaiting] = React.useState(false);
  // Usage-limit Continue state per session id: { inflight, sentId, errorId,
  // error }. Keyed by session because this view is reused across sessions and
  // usageLimit ids are only unique within one. The ref is the synchronous
  // double-click guard.
  const [continueStates, setContinueStates] = React.useState({});
  const continueInflightRef = React.useRef(new Set());
  const [mobileAskSheetHeight, setMobileAskSheetHeight] = React.useState(0);
  const [answeredMap, setAnsweredMap] = React.useState(() => new Map());
  const dismissedIdsRef = React.useRef(new Set());
  const planModeRef = React.useRef(null);
  // lastServerPlanModeRef tracks the last plan_mode value observed from the
  // session poll so fetchSession can distinguish a genuine server-side
  // transition (plan approved -> false) from steady-state re-polling, which
  // must not clobber a user's optimistic pill toggle. null until the first
  // fetch resolves.
  const lastServerPlanModeRef = React.useRef(null);
  const [planModeInflight, setPlanModeInflight] = React.useState(false);
  const [working, setWorking] = React.useState(null);
  const inputRef = React.useRef(null);
  const fileInputRef = React.useRef(null);
  const [dragOver, setDragOver] = React.useState(false);
  const attach = useAttachments();
  const floatingScrollRef = React.useRef({ top: 0, timer: null });
  const [showReasoning, setShowReasoning] = React.useState(() => {
    try { const v = localStorage.getItem('orcha:viewer:showReasoning'); return v !== null ? v !== '0' : false; } catch { return false; }
  });
  const handleMobileAskSheetHeight = React.useCallback((height) => setMobileAskSheetHeight(height), []);

  function toggleReasoning() {
    setShowReasoning(prev => {
      const next = !prev;
      try { localStorage.setItem('orcha:viewer:showReasoning', next ? '1' : '0'); } catch {}
      return next;
    });
  }

  React.useLayoutEffect(() => {
    currentSessionId.current = sessionId;
    const draft = readDraft(draftKey);
    restoringDraft.current = draft;
    setPrompt(draft);
    return () => { currentSessionId.current = null; };
  }, [sessionId, draftKey]);

  const sessionClosed = session?.status === 'closed';
  const composerVisible = !sessionClosed && (!isMobile || !pendingQuestion);
  React.useLayoutEffect(() => {
    const el = inputRef.current;
    if (!el) return;
    const scrollTop = el.scrollTop;
    el.style.height = 'auto';
    const maxH = Math.round((isMobile ? 14 : 13) * 1.5 * 5);
    el.style.height = Math.min(el.scrollHeight, maxH) + 'px';
    el.style.overflowY = el.scrollHeight > maxH ? 'auto' : 'hidden';
    // Wait for the restored value to reach the textarea before moving the caret.
    if (restoringDraft.current === prompt) {
      restoringDraft.current = null;
      el.setSelectionRange(prompt.length, prompt.length);
      el.scrollTop = el.scrollHeight;
    } else {
      el.scrollTop = scrollTop;
    }
  }, [prompt, sessionId, isMobile, composerVisible]);

  function discardClosedDraft() {
    writeDraft(draftKey, '');
    // A failed send must not restore the draft after the session closes.
    if (pendingSend.current?.sessionId === sessionId) pendingSend.current.closed = true;
  }

  // Load session metadata on mount and poll for status updates.
  React.useEffect(() => {
    setSession(null);
    setSendError(null);
    setPermissionData(null);
    setPendingPlan(null);
    setPlanDecideError(null);
    setReminderNotDelivered(false);
    setPendingQuestion(null);
    setQuestionWaiting(false);
    dismissedIdsRef.current = new Set();
    planModeRef.current = null;
    lastServerPlanModeRef.current = null;
    setOptimisticMessages([]);
    let cancelled = false;

    async function fetchSession() {
      try {
        const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}`, { cache: 'no-store' });
        const body = await resp.json().catch(() => ({}));
        if (resp.ok && body.status === 'closed') discardClosedDraft();
        if (cancelled) return;
        if (resp.ok) {
          setSession(body);
          const serverPlanMode = body.planMode ?? true;
          // Apply only on a genuine change from the last observed server value.
          // A steady-state poll (unchanged value) must not clobber a local
          // optimistic toggle; a real transition (e.g. plan approved -> false)
          // must still propagate.
          if (lastServerPlanModeRef.current === null || serverPlanMode !== lastServerPlanModeRef.current) {
            setSessionPlanMode(serverPlanMode);
          }
          lastServerPlanModeRef.current = serverPlanMode;
        }
      } catch {}
    }

    fetchSession();
    const id = setInterval(fetchSession, PANE_REFRESH_MS);
    return () => { cancelled = true; clearInterval(id); };
  }, [sessionId, draftKey]);

  React.useEffect(() => () => {
    if (floatingScrollRef.current.timer) clearTimeout(floatingScrollRef.current.timer);
  }, []);

  // Keep planModeRef current so handleMessages (memoized with [] deps) can read the latest
  // value without a stale closure. Also clear unresolvedPlan immediately when the backend
  // exits plan mode — handleMessages is only invoked on new messages, so without this effect
  // unresolvedPlan can stay true (and keep awaitingInput/derivedStatus in attention) even
  // after session.planMode has flipped to false via a session poll with no message batch.
  React.useEffect(() => {
    planModeRef.current = session?.planMode ?? null;
    if (session?.planMode === false) setPendingPlan(null);
  }, [session?.planMode]);

  // Forward Esc to the director's tmux window while this view is mounted.
  React.useEffect(() => {
    function onKey(e) {
      if (e.key !== 'Escape') return;
      if (e.defaultPrevented) return;
      e.preventDefault();
      fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/interrupt`, { method: 'POST' })
        .then(r => { if (!r.ok) console.error('interrupt failed', r.status); })
        .catch(err => console.error('interrupt error', err));
    }
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [sessionId]);

  // Extract permission_request and unresolved ExitPlanMode from viewer messages.
  const handleMessages = React.useCallback((msgs) => {
    const perm = msgs.find(m => m.type === 'permission_request');
    if (perm) {
      try {
        const p = typeof perm.payload === 'string' ? JSON.parse(perm.payload) : perm.payload;
        setPermissionData({
          requestId: p.request_id || '',
          toolName:  p.tool_name  || p.tool || '',
          risk:      p.risk       || '',
          input:     p.input,
        });
      } catch {}
    } else {
      setPermissionData(null);
    }

    // Detect unresolved ExitPlanMode: latest tool_use of ExitPlanMode with no
    // matching tool_result by tool_use_id.
    const resolvedIds = new Set();
    for (const m of msgs) {
      if (m.role !== 'tool_result') continue;
      const content = m.payload?.message?.content;
      if (!Array.isArray(content)) continue;
      for (const block of content) {
        if (block.type === 'tool_result' && block.tool_use_id) resolvedIds.add(block.tool_use_id);
      }
    }
    let planCandidate = null; // { toolUseId, rowId, plan } | null
    let foundQuestion = null;
    // Track the stable row identity (rowId, or seq as a fallback) behind each
    // tool_use id seen this poll, so a resolved id can be translated back to
    // the row identity that answeredMap/dismissedIdsRef are keyed on. This
    // bridges the orcha-synth-* -> toolu_* rewrite: the same underlying row
    // keeps its rowId across the rewrite even though its tool_use id changes.
    const rowIdByToolUseId = new Map();
    for (const m of msgs) {
      if (m.role !== 'tool_call') continue;
      const content = m.payload?.message?.content;
      if (!Array.isArray(content)) continue;
      const rowId = window.orchaConversationMessageKey(m);
      for (const block of content) {
        if (block.type === 'tool_use') rowIdByToolUseId.set(block.id, rowId);
        if (block.type === 'tool_use' && block.name === 'ExitPlanMode') {
          // Draft rows (orcha-draft-* ids, synthesized from plan-file Write
          // hooks while Claude is still drafting) render as plan content via
          // PlanBlock but must never be treated as a pending plan awaiting
          // approval — only the real ExitPlanMode event (orcha-synth-* or a
          // real toolu_* id) can do that. Skip drafts entirely so they can
          // never clobber or be mistaken for the actionable plan.
          const isDraft = typeof block.id === 'string' && block.id.startsWith('orcha-draft-');
          if (!isDraft) {
            planCandidate = resolvedIds.has(block.id)
              ? null
              : { toolUseId: block.id, rowId, plan: block.input?.plan || '' };
          }
        }
        if (block.type === 'tool_use' && block.name === 'AskUserQuestion' && !resolvedIds.has(block.id)) {
          foundQuestion = { toolUseId: block.id, rowId, questions: block.input?.questions || [] };
        }
      }
    }
    const resolvedRowIds = new Set();
    for (const id of resolvedIds) {
      const rowId = rowIdByToolUseId.get(id);
      if (rowId != null) resolvedRowIds.add(rowId);
    }
    for (const rowId of resolvedRowIds) dismissedIdsRef.current.delete(rowId);
    setQuestionWaiting(foundQuestion !== null);
    if (foundQuestion !== null && dismissedIdsRef.current.has(foundQuestion.rowId)) {
      foundQuestion = null;
    }
    if (planModeRef.current === false) planCandidate = null;
    if (planCandidate !== null) setReminderNotDelivered(false);
    setPendingPlan(planCandidate);
    setPendingQuestion(foundQuestion);
    setAnsweredMap(prev => {
      if (resolvedRowIds.size === 0) return prev;
      let next = null;
      for (const rowId of resolvedRowIds) {
        if (prev.has(rowId)) {
          if (!next) next = new Map(prev);
          next.delete(rowId);
        }
      }
      return next ?? prev;
    });
  }, []);

  const handleQuestionAnswered = React.useCallback((rowId, answers) => {
    setAnsweredMap(prev => {
      const next = new Map(prev);
      next.set(rowId, answers);
      return next;
    });
  }, []);

  async function handleEndSession() {
    if (ending) return;
    setEnding(true);
    try {
      await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/end`, { method: 'POST' });
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}`, { cache: 'no-store' });
      const body = await resp.json().catch(() => ({}));
      if (resp.ok) {
        if (body.status === 'closed') discardClosedDraft();
        if (currentSessionId.current === sessionId) setSession(body);
      }
    } catch {}
    setEnding(false);
  }

  async function handleInterrupt() {
    if (interruptInflight) return;
    setInterruptInflight(true);
    setInterruptError(null);
    try {
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/interrupt`, { method: 'POST' });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      setStopOpen(false);
    } catch (e) {
      setInterruptError(e.message || 'interrupt failed');
    } finally {
      setInterruptInflight(false);
    }
  }

  const handleConversationScroll = React.useCallback((top) => {
    if (!isMobile) return;
    const state = floatingScrollRef.current;
    if (top > state.top + 2) setFloatingFaded(true);
    if (top < state.top - 2) setFloatingFaded(false);
    state.top = top;
    if (state.timer) clearTimeout(state.timer);
    state.timer = setTimeout(() => setFloatingFaded(false), 600);
  }, [isMobile]);

  async function handlePermissionDecide(requestId, decision) {
    if (permissionInflight) return;
    setPermissionInflight(true);
    setPermissionError(null);
    try {
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/approve`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ request_id: requestId, decision }),
      });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      // Optimistically clear banner; session poll will confirm status change.
      setSession(prev => prev ? { ...prev, status: 'active' } : prev);
    } catch (e) {
      setPermissionError(e.message || 'request failed');
    } finally {
      setPermissionInflight(false);
    }
  }

  async function handlePlanDecide(decision) {
    if (planDecideInflight) return;
    const toolUseId = pendingPlan?.toolUseId || '';
    setPlanDecideInflight(true);
    setPlanDecideError(null);
    setReminderNotDelivered(false);
    setPendingPlan(null);
    try {
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/approve-plan`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ decision, tool_use_id: toolUseId }),
      });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        if (resp.status === 409) {
          // Stale/unbound decision: the plan on screen no longer matches what
          // the server has, or the pane isn't at the approval dialog anymore.
          // No keystroke was sent. The next poll's handleMessages re-derives
          // pendingPlan from the server, so the banner re-presents whatever
          // is actually current instead of silently no-op'ing.
          throw new Error(body.error || 'plan changed — re-checking current plan');
        }
        if (body.code === 'reminder_not_delivered') {
          // Approval was recorded (Claude is already out of plan mode) but
          // the post-approval reminder could not be verified as delivered.
          // Surface this as an actionable failure instead of the silent
          // success the optimistic setPendingPlan(null) above would imply.
          setReminderNotDelivered(true);
          throw new Error(body.error || 'plan approved, but the Director reminder was not delivered');
        }
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
    } catch (e) {
      setPlanDecideError(e.message || 'request failed');
    } finally {
      setPlanDecideInflight(false);
    }
  }

  async function handleResendReminder() {
    if (resendReminderInflight) return;
    setResendReminderInflight(true);
    try {
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/retry-post-approval`, {
        method: 'POST',
      });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      setReminderNotDelivered(false);
      setPlanDecideError(null);
    } catch (e) {
      setPlanDecideError(e.message || 'resend failed');
    } finally {
      setResendReminderInflight(false);
    }
  }

  // handleContinue resumes a turn that stopped on the provider's usage limit.
  // It sends "go on" instead of the failed prompt, which the CLI already has,
  // and leaves the composer's draft and attachments alone.
  async function handleContinue() {
    if (!usageLimit || continueDisabled || continueInflightRef.current.has(sessionId)) return;
    const limitId = usageLimit.id;
    const update = patch => setContinueStates(prev => ({ ...prev, [sessionId]: { ...prev[sessionId], ...patch } }));
    continueInflightRef.current.add(sessionId);
    update({ inflight: true, error: null });
    try {
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/messages`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ text: 'go on', plan_mode: sessionPlanMode }),
      });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      update({ sentId: limitId });
    } catch (e) {
      update({ errorId: limitId, error: e.message || 'failed to continue' });
    } finally {
      continueInflightRef.current.delete(sessionId);
      update({ inflight: false });
    }
  }

  // handleSetPlanMode drives the director tmux pane into/out of plan mode
  // immediately on click, rather than deferring the transition to the next
  // message send. The pill updates optimistically; on failure it reverts and
  // the error surfaces through the existing sendError channel. Guarded by
  // planModeInflight (passed to PlanModeSwitch as `disabled`) so a double-click
  // cannot queue two conflicting transitions.
  async function handleSetPlanMode(next) {
    if (planModeInflight) return;
    const previous = sessionPlanMode;
    setSessionPlanMode(next);
    setPlanModeInflight(true);
    try {
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/plan-mode`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled: next }),
      });
      if (!resp.ok) {
        const body = await resp.json().catch(() => ({}));
        throw new Error(body.error || ('HTTP ' + resp.status));
      }
      lastServerPlanModeRef.current = next;
    } catch (e) {
      setSessionPlanMode(previous);
      setSendError(e.message || 'failed to update plan mode');
    } finally {
      setPlanModeInflight(false);
    }
  }

  async function handleSend() {
    if (!canSendMessage) return;
    const text = prompt;
    const attachmentIds = attach.takeIds();
    const send = { sessionId, closed: false };
    pendingSend.current = send;
    setSending(true);
    setSendError(null);
    const optimisticSeq = -Date.now();
    const storedText = sessionPlanMode ? `Plan Mode\n\n${text}` : text;
    const optimistic = {
      seq: optimisticSeq,
      type: 'user',
      payload: JSON.stringify({
        type: 'user',
        message: { role: 'user', content: [{ type: 'text', text: storedText }] },
      }),
      createdAt: new Date().toISOString(),
    };
    setOptimisticMessages(prev => [...prev, optimistic]);
    setPrompt('');
    writeDraft(draftKey, '');
    try {
      const body = { text, plan_mode: sessionPlanMode };
      if (attachmentIds.length) body.attachments = attachmentIds;
      const resp = await fetch(`/api/director/sessions/${encodeURIComponent(sessionId)}/messages`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!resp.ok) {
        const respBody = await resp.json().catch(() => ({}));
        throw new Error(respBody.error || ('HTTP ' + resp.status));
      }
      // Clear optimistic after 2s; viewer poll will have fetched the real message.
      setTimeout(() => {
        setOptimisticMessages(prev => prev.filter(m => m.seq !== optimisticSeq));
      }, 2000);
    } catch (e) {
      setOptimisticMessages(prev => prev.filter(m => m.seq !== optimisticSeq));
      if (!send.closed) {
        const newerDraft = readDraft(draftKey);
        if (!newerDraft) writeDraft(draftKey, text);
        if (currentSessionId.current === sessionId) {
          setPrompt(newerDraft || text);
          setSendError(e.message || 'failed to send');
        }
      }
    } finally {
      pendingSend.current = null;
      setSending(false);
    }
  }

  const continueState = continueStates[sessionId] || {};
  const canSendMessage = (prompt.trim() || attach.attachments.some(a => a.id)) && !sending && !continueState.inflight && !attach.anyUploading;
  const awaitingInput = permissionData != null || unresolvedPlan || pendingQuestion != null || session?.pendingPrompt != null || session?.status === 'attention' || session?.windowStatus === 'attention' || session?.askUserQuestionDiagnostic != null;
  const actuallyWorking = working?.active === true;
  // Keep the desktop derivation unchanged. `status: active` is persisted for
  // every open Director session, so only the mobile pill uses live
  // conversation/window state and falls back to idle.
  const desktopDerivedStatus = session?.status === 'closed' ? 'closed'
    : awaitingInput ? 'attention'
    : actuallyWorking ? 'active' : null;
  const mobileDerivedStatus = session?.status === 'closed' ? 'closed'
    : awaitingInput ? 'attention'
    : actuallyWorking || session?.windowStatus === 'running' ? 'active'
    : 'idle';
  const derivedStatus = isMobile ? mobileDerivedStatus : desktopDerivedStatus;
  const statusLabel = derivedStatus ? DIR_STATUS_LABEL[derivedStatus] : null;
  const statusStyle = derivedStatus ? DIR_STATUS_STYLE[derivedStatus] : null;
  const showBanner = session?.status === 'attention' && permissionData != null;

  const usageLimit = session?.usageLimit && session.usageLimit.id !== continueState.sentId ? session.usageLimit : null;
  const usageLimitProvider = usageLimit?.provider === 'codex' ? 'Codex' : 'Claude';
  const usageLimitMessage = usageLimit ? window.orchaSanitizeRuntimeErrorMessage(usageLimit.message) : '';
  const quotaUsedUp = usageLimit != null && usageAtLimit(usage?.[usageLimit.provider]);
  // Text plus Enter could answer an open prompt, so Continue waits for those.
  // awaitingInput and windowStatus are not used here: the limit itself sets
  // them. permissionData alone is not either: it outlives the decision.
  const promptWaiting = showBanner || unresolvedPlan || questionWaiting
    || session?.pendingPrompt != null || session?.askUserQuestionDiagnostic != null;
  const continueDisabled = quotaUsedUp || promptWaiting || continueState.inflight === true
    || sending || planModeInflight || planDecideInflight;

  React.useEffect(() => {
    if (!isMobile || derivedStatus === 'attention') setFloatingFaded(false);
  }, [isMobile, derivedStatus]);

  React.useEffect(() => {
    // Stop belongs only to a live mobile thinking state. Reset it (and any
    // stale feedback) when the session changes or attention/idle/ended wins.
    setStopOpen(false);
    setInterruptError(null);
  }, [sessionId, isMobile, derivedStatus]);

  const config = allConfigs && session ? allConfigs.find(c => c.name === session.agentName) : null;
  const mobileFloatingStyle = {
    position: 'fixed', zIndex: 12, opacity: floatingFaded ? 0.4 : 1,
    transition: 'opacity 250ms ease', backdropFilter: 'blur(14px)', WebkitBackdropFilter: 'blur(14px)',
  };

  const btnBase = {
    fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
    borderRadius: 4, padding: '4px 12px',
    cursor: permissionInflight ? 'not-allowed' : 'pointer',
    opacity: permissionInflight ? 0.6 : 1,
    transition: 'opacity 0.12s',
  };

  return (
    <div style={{ flex: 1, display: 'flex', flexDirection: 'column', overflow: 'hidden' }}>
      {/* Titlebar */}
      <div style={{
        display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap',
        padding: '8px 16px',
        borderBottom: '1px solid var(--rule)',
        background: 'var(--bg)', flexShrink: 0, display: isMobile ? 'none' : 'flex',
      }}>
        <span style={{ fontSize: 12, color: 'var(--fg)', fontWeight: 500 }}>
          {session?.label || sessionId}
        </span>
        {derivedStatus && (
          <span style={{
            display: 'inline-flex', alignItems: 'center', gap: 4,
            fontFamily: 'JetBrains Mono, monospace', fontSize: 10,
            color: statusStyle.color, background: statusStyle.bg,
            border: `1px solid ${statusStyle.border}`,
            borderRadius: 9999, padding: '2px 8px',
          }}>
            <span style={{ width: 5, height: 5, borderRadius: '50%', background: statusStyle.color, flexShrink: 0 }} />
            {statusLabel}
          </span>
        )}
        {session?.agentName && (
          <span style={{
            fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
            color: 'var(--accent)', background: 'var(--bg-panel)',
            border: '1px solid var(--rule)', borderRadius: 9999, padding: '2px 10px',
          }}>{session.agentName}</span>
        )}
        {(() => {
          const cfg = allConfigs && session ? allConfigs.find(c => c.name === session.agentName) : null;
          return cfg ? (
            <React.Fragment>
              {cfg.runtime && <ParamPill k="runtime" v={cfg.runtime} />}
              {cfg.model   && <ParamPill k="model"   v={cfg.model}   />}
              {cfg.effort  && <ParamPill k="effort"  v={cfg.effort}  />}
            </React.Fragment>
          ) : null;
        })()}
        {session?.userEmail && <ParamPill k="user" v={session.userEmail} />}
        <div style={{ flex: 1 }} />
        <label style={{
          display: 'inline-flex', alignItems: 'center', gap: 5,
          fontFamily: 'IBM Plex Sans, sans-serif', fontSize: 10,
          color: 'var(--fg-soft)', cursor: 'pointer', userSelect: 'none',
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
        {session?.status !== 'closed' && (
          <PlanModeSwitch value={sessionPlanMode} onChange={handleSetPlanMode} disabled={planModeInflight} />
        )}
        {session?.status !== 'closed' && (
          <button
            onClick={handleEndSession}
            disabled={ending}
            style={{
              fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
              color: ending ? 'var(--rule-strong)' : 'var(--bad)',
              background: 'transparent',
              border: `1px solid ${ending ? 'var(--rule-strong)' : 'var(--bad-bd)'}`,
              borderRadius: 9999, padding: '2px 10px', cursor: ending ? 'default' : 'pointer',
            }}
          >{ending ? 'Ending…' : 'End session'}</button>
        )}
      </div>

      {isMobile && <>
        <button data-testid="mobile-director-nav-toggle" onClick={onOpenDrawer} aria-label="Open navigation" style={{ ...mobileFloatingStyle, top: 'calc(env(safe-area-inset-top, 0px) + 10px)', left: 12, width: 44, height: 44, border: '1px solid rgba(228,226,218,0.9)', borderRadius: '50%', background: 'rgba(250,250,248,0.72)', boxShadow: '0 2px 10px rgba(39,40,34,0.10)', cursor: 'pointer' }}>
          <span style={{ width: 16, display: 'inline-flex', flexDirection: 'column', gap: 4 }}><i style={{ height: 2, background: 'var(--fg)', borderRadius: 2 }} /><i style={{ height: 2, background: 'var(--fg)', borderRadius: 2 }} /><i style={{ height: 2, background: 'var(--fg)', borderRadius: 2 }} /></span>
          {attentionCount > 0 && <span data-testid="mobile-attention-badge" style={{ position: 'absolute', top: -3, right: -3, minWidth: 17, height: 17, boxSizing: 'border-box', borderRadius: 9999, background: 'var(--bad)', border: '2px solid var(--bg)', color: 'var(--bg-card)', fontFamily: 'JetBrains Mono, monospace', fontWeight: 700, fontSize: 10, lineHeight: '13px', padding: '0 3px' }}>{attentionCount}</span>}
        </button>
        {derivedStatus && <div style={{ ...mobileFloatingStyle, top: 'calc(env(safe-area-inset-top, 0px) + 16px)', right: 12 }}>
          <button data-testid="mobile-director-status" onClick={() => derivedStatus === 'active' && setStopOpen(v => !v)} style={{ display: 'inline-flex', alignItems: 'center', gap: 5, fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: statusStyle.color, background: statusStyle.bg, border: `1px solid ${statusStyle.border}`, borderRadius: 9999, padding: '5px 12px', cursor: derivedStatus === 'active' ? 'pointer' : 'default' }}><span style={{ width: 5, height: 5, borderRadius: '50%', background: statusStyle.color, animation: derivedStatus === 'active' ? 'blink 2s infinite' : 'none' }} />{statusLabel}</button>
          {derivedStatus === 'active' && stopOpen && <button data-testid="mobile-director-stop" onClick={handleInterrupt} disabled={interruptInflight} style={{ display: 'block', marginTop: 6, marginLeft: 'auto', border: '1px solid var(--bad-bd)', borderRadius: 9999, background: 'var(--bad-bg)', color: 'var(--bad)', fontFamily: 'JetBrains Mono, monospace', fontSize: 11, padding: '5px 12px', cursor: interruptInflight ? 'default' : 'pointer' }}>{interruptInflight ? 'stopping…' : 'stop'}</button>}
          {derivedStatus === 'active' && interruptError && <div style={{ marginTop: 4, color: 'var(--bad)', fontFamily: 'JetBrains Mono, monospace', fontSize: 10 }}>{interruptError}</div>}
        </div>}
        <div style={{ ...mobileFloatingStyle, top: 'calc(env(safe-area-inset-top, 0px) + 60px)', left: 14 }}>
          <button data-testid="mobile-director-overflow" onClick={() => setOverflowOpen(v => !v)} aria-label="Session controls" style={{ width: 36, height: 30, borderRadius: 9999, border: '1px solid rgba(228,226,218,0.9)', background: 'rgba(250,250,248,0.72)', color: 'var(--fg-soft)', fontSize: 18, cursor: 'pointer' }}>⋯</button>
          {overflowOpen && <div data-testid="mobile-director-overflow-menu" style={{ marginTop: 5, width: 220, background: 'var(--bg)', border: '1px solid var(--rule)', borderRadius: 10, boxShadow: '0 4px 16px rgba(39,40,34,0.16)', padding: 10 }}>
            <label style={{ display: 'flex', gap: 7, alignItems: 'center', fontSize: 12, color: 'var(--fg-soft)' }}><input type="checkbox" checked={showReasoning} onChange={toggleReasoning} />show reasoning</label>
            {session?.status !== 'closed' && <div style={{ marginTop: 8 }}><PlanModeSwitch value={sessionPlanMode} onChange={handleSetPlanMode} disabled={planModeInflight} /></div>}
            <div style={{ marginTop: 8, display: 'flex', gap: 4, flexWrap: 'wrap' }}>{session?.agentName && <ParamPill k="config" v={session.agentName} />}{config?.runtime && <ParamPill k="runtime" v={config.runtime} />}{config?.model && <ParamPill k="model" v={config.model} />}{config?.effort && <ParamPill k="effort" v={config.effort} />}{session?.userEmail && <ParamPill k="user" v={session.userEmail} />}</div>
            {session?.status !== 'closed' && <button onClick={handleEndSession} disabled={ending} style={{ marginTop: 10, border: '1px solid var(--bad-bd)', borderRadius: 9999, padding: '4px 10px', background: 'transparent', color: 'var(--bad)', fontFamily: 'JetBrains Mono, monospace', fontSize: 11 }}>{ending ? 'Ending…' : 'End session'}</button>}
          </div>}
        </div>
      </>}

      {/* Top permission banner — sticky above scroll area */}
      {showBanner && (
        <div
          data-testid="director-permission-banner"
          style={{
            flexShrink: 0,
            background: 'var(--bad-bg)', borderBottom: '1px solid var(--bad-bd)',
            padding: '10px 16px',
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', marginBottom: 6 }}>
            <span style={{
              fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600,
              color: 'var(--bad)', background: 'var(--bad-bd)', borderRadius: 9999, padding: '2px 8px',
            }}>Approval needed</span>
            {permissionData.toolName && (
              <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg)' }}>
                {permissionData.toolName}
              </span>
            )}
            {permissionData.risk && (
              <span style={{
                fontFamily: 'JetBrains Mono, monospace', fontSize: 9,
                color: 'var(--bad)', background: 'var(--bad-bd)', borderRadius: 9999, padding: '1px 6px',
                letterSpacing: '0.08em', textTransform: 'uppercase',
              }}>{permissionData.risk}</span>
            )}
            <div style={{ flex: 1 }} />
            <button disabled={permissionInflight} onClick={() => handlePermissionDecide(permissionData.requestId, 'allow')} style={{
              ...btnBase, background: permissionInflight ? 'var(--rule-strong)' : 'var(--accent)',
              color: 'var(--fg-on-fill)', border: 'none',
            }}>Allow</button>
            <button disabled={permissionInflight} onClick={() => handlePermissionDecide(permissionData.requestId, 'allow_once')} style={{
              ...btnBase, background: 'transparent', color: 'var(--fg)', border: '1px solid var(--rule-strong)',
            }}>Allow once</button>
            <button disabled={permissionInflight} onClick={() => handlePermissionDecide(permissionData.requestId, 'deny')} style={{
              ...btnBase, background: 'transparent', color: 'var(--bad)', border: '1px solid var(--bad-bd)',
            }}>Deny</button>
          </div>
          {permissionError && (
            <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)' }}>
              {permissionError}
            </div>
          )}
          {permissionData.input && Object.keys(permissionData.input).length > 0 && (
            <pre style={{
              fontFamily: 'JetBrains Mono, monospace', fontSize: 10,
              background: 'var(--bad-bg)', border: '1px solid var(--bad-bd)', color: 'var(--bad)',
              borderRadius: 4, padding: '6px 8px', margin: '4px 0 0 0',
              whiteSpace: 'pre-wrap', wordBreak: 'break-all', overflowX: 'auto',
            }}>{JSON.stringify(permissionData.input, null, 2)}</pre>
          )}
        </div>
      )}

      {/* Plan decision banner — shown when an ExitPlanMode call is unresolved */}
      {unresolvedPlan && session?.planMode !== false && (
        <div
          data-testid="director-plan-banner"
          style={{
            flexShrink: 0,
            background: 'var(--bg-panel)', borderBottom: '1px solid var(--rule)',
            padding: '10px 16px',
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
              <span style={{
                fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600,
                color: 'var(--accent)', background: 'var(--accent-bg)',
                borderRadius: 9999, padding: '2px 8px',
              }}>Plan proposed</span>
              <div style={{ flex: 1 }} />
              <button
                disabled={planDecideInflight}
                onClick={() => handlePlanDecide('approve')}
                title="Approve the plan and start work"
                style={{
                  fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
                  borderRadius: 4, padding: '4px 12px',
                  cursor: planDecideInflight ? 'not-allowed' : 'pointer',
                  opacity: planDecideInflight ? 0.6 : 1,
                  background: 'var(--accent)', color: 'var(--fg-on-fill)', border: 'none',
                  transition: 'opacity 0.12s',
                }}
              >Accept</button>
              <button
                disabled={planDecideInflight}
                onClick={() => handlePlanDecide('reject')}
                title="Dismiss the plan dialog — director stays in plan mode; reply in the prompt to redirect"
                style={{
                  fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
                  borderRadius: 4, padding: '4px 12px',
                  cursor: planDecideInflight ? 'not-allowed' : 'pointer',
                  opacity: planDecideInflight ? 0.6 : 1,
                  background: 'transparent', color: 'var(--accent)',
                  border: '1px solid var(--rule)',
                  transition: 'opacity 0.12s',
                }}
              >Reject</button>
            </div>
          {planDecideError && (
            <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)', marginTop: 4 }}>
              {planDecideError}
            </div>
          )}
        </div>
      )}

      {/* Undelivered Director reminder banner — the plan approval already
          succeeded (plan banner above is gone), but the post-approval
          reminder could not be verified as delivered. Reuses the same
          attention-worthy styling as the plan banner and offers a resend
          action; the session already renders as needing attention via the
          existing awaitingInput/derivedStatus path below (server-side status
          "attention" is set by the same runtime failure). */}
      {!unresolvedPlan && reminderNotDelivered && (
        <div
          data-testid="director-reminder-banner"
          style={{
            flexShrink: 0,
            background: 'var(--bg-panel)', borderBottom: '1px solid var(--rule)',
            padding: '10px 16px',
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
            <span style={{
              fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600,
              color: 'var(--warn)', background: 'var(--warn-bg)',
              borderRadius: 9999, padding: '2px 8px',
            }}>Reminder not delivered</span>
            <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--accent)' }}>
              Plan approved, but the Director reminder could not be confirmed delivered.
            </div>
            <div style={{ flex: 1 }} />
            <button
              disabled={resendReminderInflight}
              onClick={handleResendReminder}
              title="Resend the Director reminder"
              style={{
                fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
                borderRadius: 4, padding: '4px 12px',
                cursor: resendReminderInflight ? 'not-allowed' : 'pointer',
                opacity: resendReminderInflight ? 0.6 : 1,
                background: 'var(--accent)', color: 'var(--fg-on-fill)', border: 'none',
                transition: 'opacity 0.12s',
              }}
            >{resendReminderInflight ? 'Resending…' : 'Resend Director reminder'}</button>
          </div>
          {planDecideError && (
            <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)', marginTop: 4 }}>
              {planDecideError}
            </div>
          )}
        </div>
      )}

      {/* Usage-limit banner: the latest turn stopped on the provider's quota. On
          mobile the padding keeps it clear of the floating controls. */}
      {usageLimit && (
        <div
          data-testid="director-usage-limit-banner"
          style={{
            flexShrink: 0,
            background: 'var(--bg-panel)', borderBottom: '1px solid var(--rule)',
            padding: isMobile ? 'calc(env(safe-area-inset-top, 0px) + 60px) 16px 10px 62px' : '10px 16px',
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
            <span style={{
              fontFamily: 'JetBrains Mono, monospace', fontSize: 10, fontWeight: 600,
              color: 'var(--warn)', background: 'var(--warn-bg)',
              borderRadius: 9999, padding: '2px 8px',
            }}>{usageLimitProvider} usage limit reached</span>
            {usageLimitMessage && (
              <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg)', minWidth: 0, overflowWrap: 'anywhere' }}>
                {usageLimitMessage}
              </div>
            )}
            <div style={{ flex: 1 }} />
            <button
              data-testid="director-usage-limit-continue"
              disabled={continueDisabled}
              onClick={handleContinue}
              title={quotaUsedUp ? `${usageLimitProvider} usage is still at 100%`
                : promptWaiting ? 'Answer the waiting prompt first'
                : 'Send "go on" to resume'}
              style={{
                fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
                borderRadius: 4, padding: '4px 12px',
                cursor: continueDisabled ? 'not-allowed' : 'pointer',
                opacity: continueDisabled ? 0.6 : 1,
                background: continueDisabled ? 'var(--rule-strong)' : 'var(--accent)',
                color: 'var(--fg-on-fill)', border: 'none',
                transition: 'opacity 0.12s',
              }}
            >Continue</button>
          </div>
          {continueState.error && continueState.errorId === usageLimit.id && (
            <div style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--bad)', marginTop: 4 }}>
              {continueState.error}
            </div>
          )}
        </div>
      )}

      {/* Generic per-tool permission prompt banner — suppressed when pinned question or plan banner is active.
          When the backend reports an AskUserQuestion diagnostic (form visible on screen but no structured
          PreToolUse row), render that instead — never the generic "Tool permission" banner. */}
      {!pendingQuestion && !unresolvedPlan && (
        session?.askUserQuestionDiagnostic ? (
          <AskUserQuestionDiagnosticBanner message={session.askUserQuestionDiagnostic} />
        ) : (
          <PromptBanner
            promptData={session?.pendingPrompt ?? null}
            answerUrl={`/api/director/sessions/${encodeURIComponent(sessionId)}/answer-prompt`}
          />
        )
      )}

      {/* Conversation body */}
      <div style={{ flex: 1, minHeight: 0, overflow: 'hidden', display: 'flex', flexDirection: 'column' }}>
        <InlineConversationViewer
          messagesUrl={`/api/director/sessions/${encodeURIComponent(sessionId)}/messages`}
          showReasoning={showReasoning}
          dark={themeIsDark()}
          extraMessages={optimisticMessages}
          onMessages={handleMessages}
          onWorking={setWorking}
          onViewportScroll={handleConversationScroll}
          sessionId={sessionId}
          answerUrl={`/api/director/sessions/${encodeURIComponent(sessionId)}/answer-question`}
          answeredMap={answeredMap}
          mobile={isMobile}
          bottomClearance={isMobile && pendingQuestion ? mobileAskSheetHeight : 0}
        />
      </div>

      {/* Pinned AskUserQuestion panel — shown above message input when a question is pending */}
      {pendingQuestion && (
        <PinnedAskQuestion
          sessionId={sessionId}
          toolUseId={pendingQuestion.toolUseId}
          rowId={pendingQuestion.rowId}
          questions={pendingQuestion.questions}
          onAnswered={handleQuestionAnswered}
          onDismiss={() => { dismissedIdsRef.current.add(pendingQuestion.rowId); setPendingQuestion(null); }}
          mobile={isMobile}
          onSheetHeightChange={isMobile ? handleMobileAskSheetHeight : undefined}
        />
      )}

      {/* Pinned prompt input — hidden when session is ended */}
      {sessionClosed ? (
        <div style={{
          padding: isMobile ? '10px 12px calc(env(safe-area-inset-bottom, 0px) + 10px)' : '12px 20px', borderTop: '1px solid var(--rule)', flexShrink: 0,
          textAlign: 'center',
          fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)',
        }}>Session ended</div>
      ) : composerVisible ? (
        <div style={{ padding: isMobile ? '10px 12px calc(env(safe-area-inset-bottom, 0px) + 10px)' : '12px 20px', borderTop: '1px solid var(--rule)', background: isMobile ? 'var(--bg)' : undefined, flexShrink: 0 }}>
          {sendError && (
            <div style={{
              fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
              color: 'var(--bad)', background: 'var(--bad-bg)',
              border: '1px solid var(--bad-bd)', borderRadius: 4,
              padding: '4px 10px', marginBottom: 8,
            }}>{sendError}</div>
          )}
          <div
            onDragOver={e => { e.preventDefault(); setDragOver(true); }}
            onDragLeave={() => setDragOver(false)}
            onDrop={e => { e.preventDefault(); setDragOver(false); attach.handleFiles(e.dataTransfer.files); }}
            style={{
              display: 'flex', flexDirection: 'column', gap: 6,
              background: dragOver ? 'var(--accent-bg)' : 'var(--bg-card)',
              border: dragOver ? '1px dashed var(--accent)' : '1px solid var(--rule)',
              borderRadius: isMobile ? 22 : 8, padding: isMobile ? '8px 8px 8px 16px' : '6px 8px',
            }}>
            <AttachmentChips attachments={attach.attachments} onRemove={attach.removeAttachment} />
            <div style={{ display: 'flex', gap: 8, alignItems: 'flex-end' }}>
              <button
                onClick={() => fileInputRef.current?.click()}
                title="Attach file"
                style={{
                  flexShrink: 0, width: isMobile ? 30 : 28, height: isMobile ? 30 : 28, borderRadius: '50%',
                  border: '1px solid var(--rule)', cursor: 'pointer',
                  background: 'var(--bg-card)', color: 'var(--fg-soft)',
                  display: 'flex', alignItems: 'center', justifyContent: 'center',
                }}>
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
                  <path d="M21.44 11.05l-9.19 9.19a6 6 0 0 1-8.49-8.49l9.19-9.19a4 4 0 0 1 5.66 5.66l-9.2 9.19a2 2 0 0 1-2.83-2.83l8.49-8.48" />
                </svg>
              </button>
              <input
                ref={fileInputRef}
                type="file"
                accept={ATTACHMENT_ACCEPT}
                multiple
                style={{ display: 'none' }}
                onChange={e => { attach.handleFiles(e.target.files); e.target.value = ''; }}
              />
              <textarea
                ref={inputRef}
                value={prompt}
                onChange={e => {
                  setPrompt(e.target.value);
                  writeDraft(draftKey, e.target.value);
                }}
                onKeyDown={e => { if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); handleSend(); } }}
                disabled={sending}
                placeholder="Message director…"
                rows={1}
                style={{
                  flex: 1, border: 'none', outline: 'none', resize: 'none',
                  fontFamily: 'IBM Plex Sans, sans-serif', fontSize: isMobile ? 14 : 13,
                  color: 'var(--fg)', background: 'transparent',
                  lineHeight: 1.5, overflowY: 'hidden',
                }}
              />
              <button
                data-testid="director-send"
                onClick={handleSend}
                disabled={!canSendMessage}
                style={{
                  flexShrink: 0, width: isMobile ? 30 : 28, height: isMobile ? 30 : 28, borderRadius: '50%',
                  border: 'none',
                  cursor: canSendMessage ? 'pointer' : 'default',
                  background: canSendMessage ? 'var(--accent)' : 'var(--rule-strong)',
                  color: 'var(--fg-on-fill)', fontSize: 14,
                  display: 'flex', alignItems: 'center', justifyContent: 'center',
                  transition: 'background 0.15s',
                }}>▸</button>
            </div>
          </div>
          <div style={{ marginTop: 4, fontFamily: 'JetBrains Mono, monospace', fontSize: 10, color: 'var(--fg-ghost)' }}>
            ↵ to send · ⇧↵ for newline
          </div>
        </div>
      ) : null}
    </div>
  );
}

// ─── Agent View ───────────────────────────────────────────────────────────────

// formatUsagePct renders one usage window's percentage, or null when unknown.
function formatUsagePct(v) {
  return typeof v === 'number' ? `${Math.round(v)}%` : null;
}

// AgentUsageLimitBanner shows that a Claude worker hit its usage limit and is
// waiting for quota. It mirrors the Director usage-limit banner but has no
// Continue button: the daemon sends the continuation once usage frees up.
function AgentUsageLimitBanner({ usageLimit, usage }) {
  const provider = usageLimit?.provider || 'claude';
  const providerLabel = provider === 'codex' ? 'Codex' : 'Claude';
  const message = usageLimit?.message ? window.orchaSanitizeRuntimeErrorMessage(usageLimit.message) : '';
  const providerUsage = usage?.[provider];
  const fiveHour = formatUsagePct(providerUsage?.fiveHour);
  const sevenDay = formatUsagePct(providerUsage?.sevenDay);
  const usageText = [fiveHour && `5h ${fiveHour}`, sevenDay && `7d ${sevenDay}`].filter(Boolean).join(' · ');
  const mono = { fontFamily: 'JetBrains Mono, monospace', fontSize: 10 };
  return (
    <div
      data-testid="agent-usage-limit-banner"
      style={{ flexShrink: 0, background: 'var(--bg-panel)', borderBottom: '1px solid var(--rule)', padding: '10px 16px' }}
    >
      <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
        <span style={{
          ...mono, fontWeight: 600,
          color: 'var(--warn)', background: 'var(--warn-bg)',
          borderRadius: 9999, padding: '2px 8px',
        }}>{providerLabel} usage limit reached — waiting for quota</span>
        <span style={{ ...mono, color: 'var(--fg-soft)' }}>will continue automatically</span>
        <div style={{ flex: 1 }} />
        {usageText && (
          <span data-testid="agent-usage-limit-usage" style={{ ...mono, color: 'var(--fg-soft)' }}>{usageText}</span>
        )}
      </div>
      {message && (
        <div style={{ ...mono, color: 'var(--fg)', marginTop: 4, minWidth: 0, overflowWrap: 'anywhere' }}>
          {message}
        </div>
      )}
    </div>
  );
}

const AGENT_STATUS_LABEL = {
  running:   'running',
  input:     'awaiting input',
  quota:     'waiting for quota',
  attention: 'needs attention',
  review:    'in review',
  idle:      'idle',
};

function AgentView({ agent, usage }) {
  if (!agent) return null;
  const pane = usePaneOutput(`/api/agent/${encodeURIComponent(agent.window)}/output`, PANE_REFRESH_MS);

  const statusColors = {
    running:   'var(--ok)',
    input:     'var(--warn)',
    quota:     'var(--warn)',
    attention: 'var(--bad)',
    review:    'var(--review)',
    idle:      'var(--fg-faint)',
  };
  const statusTint = { attention: 'bad', input: 'warn', quota: 'warn' }[agent.status];
  // Only a live Claude quota wait gets the auto-continuation banner. The API
  // reports one as status 'quota' (Claude runtime, quota menu or active
  // Claude limit, no human input pending). Input always wins, including an
  // AskUserQuestion form that has no pendingPrompt, and a card-level
  // usageLimit alone (e.g. left over under a Codex fallback) never does.
  const waitingForQuota = agent.status === 'quota' && agent.runtime === 'claude' &&
    !agent.pendingPrompt;

  const paneIssue = {
    id: agent.id,
    status: agent.status === 'review' ? 'review' : agent.status === 'attention' ? 'failed' : agent.status,
  };

  return (
    <div style={{ flex: 1, display: 'flex', flexDirection: 'column', overflow: 'hidden' }}>
      <div style={{ padding: '8px 16px', display: 'flex', alignItems: 'center', flexWrap: 'wrap', gap: 8, flexShrink: 0 }}>
        <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 12, color: 'var(--fg)', fontWeight: 500 }}>{agent.window}</span>
        <span style={{ fontSize: 11, color: 'var(--fg-ghost)' }}>·</span>
        <CardPills card={agent} interactive />
        <span style={{
          fontFamily: 'JetBrains Mono, monospace', fontSize: 10,
          color: statusColors[agent.status],
          background: statusTint ? `var(--${statusTint}-bg)` : 'transparent',
          padding: statusTint ? '2px 8px' : '0',
          borderRadius: 9999,
          border: statusTint ? `1px solid var(--${statusTint}-bd)` : 'none',
          display: 'inline-flex', alignItems: 'center', gap: 4,
        }}>
          {(agent.status === 'input' || agent.status === 'quota') && <span style={{ width: 5, height: 5, borderRadius: '50%', background: 'var(--warn)', flexShrink: 0 }} />}
          {AGENT_STATUS_LABEL[agent.status] || agent.status}
        </span>
      </div>

      {/* A worker on its usage limit is not waiting on a human: show the quota
          wait instead of the permission banner. The daemon continues it. */}
      {waitingForQuota ? (
        <AgentUsageLimitBanner usageLimit={agent.usageLimit} usage={usage} />
      ) : (
        <PromptBanner
          promptData={agent.pendingPrompt ?? null}
          answerUrl={`/api/agents/${encodeURIComponent(agent.window)}/answer-prompt`}
        />
      )}

      <div style={{ flex: 1, minHeight: 0, padding: '0 16px 16px' }}>
        <AgentPane issue={paneIssue} window={agent.window} lines={pane.lines} error={pane.error} terminalDark={themeIsDark()} cardId={agent.card_id || agent.issueId || agent.id} />
      </div>
    </div>
  );
}

// ─── App ──────────────────────────────────────────────────────────────────────

function useStatusFeed(intervalMs) {
  const [issues, setIssues] = React.useState(EMPTY_ISSUES);
  const [stats,  setStats]  = React.useState(EMPTY_STATS);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState(null);

  React.useEffect(() => {
    let cancelled = false;
    async function fetchOnce() {
      try {
        const resp = await fetch('/api/status', { cache: 'no-store' });
        const body = await resp.json().catch(() => ({}));
        if (cancelled) return;
        if (!resp.ok) {
          setError(body.error || ('HTTP ' + resp.status));
          setLoading(false);
          return;
        }
        setIssues(body.issues || EMPTY_ISSUES);
        setStats(body.stats || EMPTY_STATS);
        setError(null);
        setLoading(false);
      } catch (e) {
        if (cancelled) return;
        setError(e.message || String(e));
        setLoading(false);
      }
    }
    fetchOnce();
    const id = setInterval(fetchOnce, intervalMs);
    return () => { cancelled = true; clearInterval(id); };
  }, [intervalMs]);

  return { issues, stats, loading, error };
}

function useAgentsFeed(intervalMs) {
  const [agents, setAgents] = React.useState([]);
  const [error, setError] = React.useState(null);
  const [loaded, setLoaded] = React.useState(false);

  React.useEffect(() => {
    let cancelled = false;
    let nextRequest = 0;
    let appliedRequest = 0;
    async function fetchOnce() {
      const request = ++nextRequest;
      try {
        const resp = await fetch('/api/agents', { cache: 'no-store' });
        const body = await resp.json().catch(() => ({}));
        if (cancelled || request < appliedRequest) return;
        appliedRequest = request;
        if (!resp.ok) {
          setAgents(prev => prev.map(agent => ({ ...agent, resetTarget: undefined })));
          setError(body.error || ('HTTP ' + resp.status));
          setLoaded(true);
          return;
        }
        setAgents(Array.isArray(body) ? body : []);
        setError(null);
        setLoaded(true);
      } catch (e) {
        if (!cancelled && request >= appliedRequest) {
          appliedRequest = request;
          setAgents(prev => prev.map(agent => ({ ...agent, resetTarget: undefined })));
          setError(e.message || String(e));
          setLoaded(true);
        }
      }
    }
    fetchOnce();
    const id = setInterval(fetchOnce, intervalMs);
    return () => { cancelled = true; clearInterval(id); };
  }, [intervalMs]);

  return { agents, error, loaded };
}

function useUsageFeed(intervalMs) {
  // null = haven't loaded yet (render nothing). Otherwise an object of shape
  // { claude: {fiveHour, sevenDay} | null, codex: {fiveHour, sevenDay} | null }.
  const [usage, setUsage] = React.useState(null);

  React.useEffect(() => {
    let cancelled = false;
    async function fetchOnce() {
      try {
        const resp = await fetch('/api/usage', { cache: 'no-store' });
        const body = await resp.json().catch(() => ({}));
        if (cancelled) return;
        if (!resp.ok) {
          setUsage({ claude: null, codex: null });
          return;
        }
        setUsage({
          claude: body.claude || null,
          codex: body.codex || null,
        });
      } catch (e) {
        if (!cancelled) setUsage({ claude: null, codex: null });
      }
    }
    fetchOnce();
    const id = setInterval(fetchOnce, intervalMs);
    return () => { cancelled = true; clearInterval(id); };
  }, [intervalMs]);

  return usage;
}

function formatUsageSlot(v) {
  return typeof v === 'number' ? `${v}%` : '—';
}

function pad2(n) {
  return String(n).padStart(2, '0');
}

function parseResetTime(value) {
  if (typeof value !== 'string' || value.trim() === '') return null;
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? null : d;
}

function formatResetCountdown(ms) {
  if (ms < 60000) return '<1min';
  const totalMin = Math.floor(ms / 60000);
  const days = Math.floor(totalMin / 1440);
  const hours = Math.floor((totalMin % 1440) / 60);
  const mins = totalMin % 60;
  return (days ? `${days}d` : '') + (hours ? `${hours}h` : '') + (mins ? `${mins}min` : '');
}

function formatResetRow(resetsAt, nowMs) {
  const reset = parseResetTime(resetsAt);
  if (!reset) return null;
  const diff = reset.getTime() - nowMs;
  if (!(diff > 0)) return null;
  const now = new Date(nowMs);
  const sameDay = reset.getFullYear() === now.getFullYear() &&
    reset.getMonth() === now.getMonth() &&
    reset.getDate() === now.getDate();
  const clock = `${pad2(reset.getHours())}:${pad2(reset.getMinutes())}`;
  let when = clock;
  if (!sameDay) {
    const weekdays = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
    when = `${weekdays[reset.getDay()]} ${clock}`;
  }
  return `reset in ${formatResetCountdown(diff)} (${when})`;
}

function buildResetRows(parts, nowMs) {
  const rows = [];
  for (const p of parts) {
    if (typeof p.fiveHour === 'number') {
      const text = formatResetRow(p.fiveHourResetsAt, nowMs);
      if (text) rows.push({ id: `${p.name}-5h`, label: `${p.name} 5h`, text });
    }
    if (typeof p.sevenDay === 'number') {
      const text = formatResetRow(p.sevenDayResetsAt, nowMs);
      if (text) rows.push({ id: `${p.name}-7d`, label: `${p.name} 7d`, text });
    }
  }
  return rows;
}

function UsageIndicator({ usage }) {
  const [open, setOpen] = React.useState(false);
  const [nowMs, setNowMs] = React.useState(() => Date.now());

  React.useEffect(() => {
    if (!open) return undefined;
    setNowMs(Date.now());
    const id = setInterval(() => setNowMs(Date.now()), 1000);
    return () => clearInterval(id);
  }, [open]);

  if (!usage) return null;
  const { claude, codex } = usage;
  const parts = [];
  if (codex && (typeof codex.fiveHour === 'number' || typeof codex.sevenDay === 'number')) {
    parts.push({
      name: 'Codex',
      fiveHour: codex.fiveHour,
      sevenDay: codex.sevenDay,
      fiveHourResetsAt: codex.fiveHourResetsAt,
      sevenDayResetsAt: codex.sevenDayResetsAt,
    });
  }
  if (claude && typeof claude.fiveHour === 'number') {
    parts.push({
      name: 'Claude',
      fiveHour: claude.fiveHour,
      sevenDay: claude.sevenDay,
      fiveHourResetsAt: claude.fiveHourResetsAt,
      sevenDayResetsAt: claude.sevenDayResetsAt,
    });
  }
  if (parts.length === 0) return null;
  const warn = parts.some(p =>
    (typeof p.fiveHour === 'number' && p.fiveHour >= 80) ||
    (typeof p.sevenDay === 'number' && p.sevenDay >= 80)
  );
  const text = parts.map(p => `${p.name} ${formatUsageSlot(p.fiveHour)} / ${formatUsageSlot(p.sevenDay)}`).join(' | ');
  const rows = open ? buildResetRows(parts, nowMs) : [];
  const showTooltip = open && rows.length > 0;
  return (
    <span
      tabIndex={0}
      aria-describedby={showTooltip ? 'usage-reset-tooltip' : undefined}
      onMouseEnter={() => setOpen(true)}
      onMouseLeave={() => setOpen(false)}
      onFocus={() => setOpen(true)}
      onBlur={() => setOpen(false)}
      style={{
        marginLeft: 'auto',
        marginRight: 8,
        position: 'relative',
        display: 'inline-block',
        outline: 'none',
        fontFamily: 'JetBrains Mono, monospace',
        fontSize: 11,
        color: warn ? 'var(--warn)' : 'var(--fg-soft)',
      }}
    >
      {text}
      {showTooltip && (
        <span
          id="usage-reset-tooltip"
          role="tooltip"
          data-testid="usage-reset-tooltip"
          style={{
            position: 'absolute',
            top: 'calc(100% + 6px)',
            right: 0,
            zIndex: 50,
            display: 'block',
            whiteSpace: 'nowrap',
            background: 'var(--bg-panel)',
            color: 'var(--fg)',
            border: '1px solid var(--rule)',
            borderRadius: 8,
            padding: '6px 8px',
            boxShadow: '0 4px 14px rgba(39,40,34,0.16)',
            pointerEvents: 'none',
          }}
        >
          {rows.map(row => (
            <span key={row.id} data-testid={`usage-reset-row-${row.id}`} style={{ display: 'block' }}>
              <span style={{ color: 'var(--fg-faint)' }}>{row.label}</span>{' '}
              <span>{row.text}</span>
            </span>
          ))}
        </span>
      )}
    </span>
  );
}

function useDirectorSessions(intervalMs) {
  const [sessions, setSessions] = React.useState([]);
  const [error, setError] = React.useState(null);

  function mutate(updatedSession) {
    setSessions(prev => prev.map(s => s.id === updatedSession.id ? updatedSession : s));
  }

  React.useEffect(() => {
    let cancelled = false;
    async function fetchOnce() {
      try {
        const resp = await fetch('/api/director/sessions', { cache: 'no-store' });
        const body = await resp.json().catch(() => ({}));
        if (cancelled) return;
        if (!resp.ok) {
          setError(body.error || ('HTTP ' + resp.status));
          return;
        }
        setSessions(Array.isArray(body.sessions) ? body.sessions : []);
        setError(null);
      } catch (e) {
        if (!cancelled) setError(e.message || String(e));
      }
    }
    fetchOnce();
    const id = setInterval(fetchOnce, intervalMs);
    return () => { cancelled = true; clearInterval(id); };
  }, [intervalMs]);

  return { sessions, error, mutate };
}

function usePaneOutput(url, intervalMs) {
  const [lines, setLines] = React.useState([]);
  const [windowName, setWindowName] = React.useState('');
  const [error, setError] = React.useState(null);

  React.useEffect(() => {
    let cancelled = false;
    async function fetchOnce() {
      try {
        const resp = await fetch(url + '?lines=200', { cache: 'no-store' });
        const body = await resp.json().catch(() => ({}));
        if (cancelled) return;
        if (!resp.ok) {
          setError(body.error || ('HTTP ' + resp.status));
          return;
        }
        setLines(Array.isArray(body.lines) ? body.lines : []);
        setWindowName(body.window || '');
        setError(null);
      } catch (e) {
        if (!cancelled) setError(e.message || String(e));
      }
    }
    fetchOnce();
    const id = setInterval(fetchOnce, intervalMs);
    return () => { cancelled = true; clearInterval(id); };
  }, [url, intervalMs]);

  return { lines, window: windowName, error };
}

function App() {
  // Seed the top-level view from the URL so deep links restore their view.
  // "agent?:<id>" is an unresolved live/archived agent route; the resolve
  // effect below turns it into "agent:<id>" or "archived:<id>" once the
  // agents feed has loaded.
  const [nav, setNav] = React.useState(() => urlToState(window.location.pathname).nav);
  const [selectedCardId, setSelectedCardId] = React.useState(() => urlToState(window.location.pathname).cardId);
  const isMobile = useIsMobile();
  const [drawerOpen, setDrawerOpen] = React.useState(false);
  const edgeSwipeRef = React.useRef(null);
  const [archivedTab, setArchivedTab] = React.useState(null);
  const [projectName, setProjectName] = React.useState('');
  const [askUserEmail, setAskUserEmail] = React.useState(false);
  const [userEmail, setUserEmail] = React.useState(readStoredEmail);
  React.useEffect(() => {
    fetch('/api/config', { cache: 'no-store' })
      .then(r => r.json())
      .then(d => {
        if (d.project && d.project.name) setProjectName(d.project.name);
        if (d.ask_user_email) setAskUserEmail(true);
      })
      .catch(() => {});
  }, []);
  const status = useStatusFeed(STATUS_REFRESH_MS);
  const agentsFeed = useAgentsFeed(AGENTS_REFRESH_MS);
  const directorFeed = useDirectorSessions(DIRECTOR_SESSIONS_REFRESH_MS);
  const usage = useUsageFeed(USAGE_REFRESH_MS);
  const agents = withReviewRounds(agentsFeed.agents, status.issues);
  const directorConfigs = useDirectorConfigs();
  const runtimes = useRuntimes();
  const [directorPlanMode, setDirectorPlanMode] = React.useState(true);
  const [directorConfigValue, setDirectorConfigValue] = React.useState('');
  const [bugReportOpen, setBugReportOpen] = React.useState(false);

  React.useEffect(() => {
    if (!directorConfigs || directorConfigValue) return;
    const defaultConfig = directorConfigs.find(c => c.name === 'claude-director') || directorConfigs[0];
    if (defaultConfig) setDirectorConfigValue(defaultConfig.name);
  }, [directorConfigs, directorConfigValue]);

  // Mount: normalise the initial history entry to the canonical URL for the
  // seeded view, so an unrecognised path (e.g. a stale link) becomes "/" and
  // Status renders. Runs before the sync effect below, which then sees
  // pathname === target and does not push a duplicate entry.
  React.useEffect(() => {
    history.replaceState(null, '', stateToURL(nav, selectedCardId));
    // Intentionally runs once, against the URL-seeded initial state.
  }, []);

  // State -> URL: push a new history entry whenever the view state changes.
  // The diff guard prevents duplicate consecutive entries and avoids a
  // push/popstate feedback loop (popstate sets state that would re-push).
  React.useEffect(() => {
    const target = stateToURL(nav, selectedCardId);
    if (window.location.pathname !== target) {
      history.pushState(null, '', target);
    }
  }, [nav, selectedCardId]);

  // URL -> state: restore the view when the user presses Back or Forward.
  // /agent/<id> comes back as the unresolved "agent?:<id>" form; the resolve
  // effect below turns it into the live or archived view once the feed allows.
  // archivedTab is cleared here and re-set by that resolution, mirroring
  // handleNav.
  React.useEffect(() => {
    function onPopState() {
      const st = urlToState(window.location.pathname);
      setArchivedTab(null);
      setNav(st.nav);
      setSelectedCardId(st.cardId);
    }
    window.addEventListener('popstate', onPopState);
    return () => window.removeEventListener('popstate', onPopState);
  }, []);

  // In-app navigation away from Status closes the card modal (it used to be
  // implicit StatusView state, lost on unmount). Keep that behaviour now that
  // App owns the id, so returning to Status does not resurrect a stale modal.
  React.useEffect(() => {
    if (nav !== 'status') setSelectedCardId(null);
  }, [nav]);

  // Resolve an unresolved "/agent/<id>" deep link once the agents feed has
  // loaded: present in the feed -> live agent view, absent -> archived view.
  React.useEffect(() => {
    if (!nav.startsWith('agent?:') || !agentsFeed.loaded) return;
    const id = nav.slice('agent?:'.length);
    const live = agents.find(a => a.id === id);
    if (live) {
      setNav('agent:' + id);
    } else {
      onSelectArchived({ id, title: id });
    }
  }, [nav, agentsFeed.loaded, agents]);

  async function handleFixCard(cardId, agentName) {
    const payload = {
      agent_name: agentName,
      plan_mode: false,
      label: 'Fix ' + cardId,
      prompt: FIX_CARD_PROMPT_TEMPLATE.replace('{cardId}', cardId),
    };
    if (askUserEmail && userEmail) payload.user_email = userEmail;
    const resp = await fetch('/api/director/sessions', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    const body = await resp.json().catch(() => ({}));
    if (resp.status !== 201) throw new Error(body.error || ('HTTP ' + resp.status));
    setNav('director:' + body.id);
  }

  async function handleSetAgent(cardId, agent) {
    const resp = await fetch('/api/issue/' + encodeURIComponent(cardId), {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ agent }),
    });
    const body = await resp.json().catch(() => ({}));
    if (!resp.ok) throw new Error(body.error || ('HTTP ' + resp.status));
    return body;
  }

  async function handleDirectorSubmit(prompt, attachmentIds) {
    const payload = {
      agent_name: directorConfigValue,
      plan_mode: directorPlanMode,
      prompt,
    };
    if (attachmentIds && attachmentIds.length) payload.attachments = attachmentIds;
    if (askUserEmail && userEmail) payload.user_email = userEmail;
    const resp = await fetch('/api/director/sessions', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    const body = await resp.json().catch(() => ({}));
    if (!resp.ok) throw new Error(body.error || ('HTTP ' + resp.status));
    setNav('director:' + body.id);
  }

  // handleBugReportSubmit backs the Report bug modal. The client sends the
  // raw description as the prompt and only contributes context_url — the
  // kickoff template is rendered server-side from it, the version and the
  // commit. window.location.href is read HERE, at submit time, so it captures
  // the page the user was on before the navigation below takes them to the
  // new session.
  async function handleBugReportSubmit(description, agentName) {
    const payload = {
      kind: 'bug_report',
      agent_name: agentName,
      plan_mode: false,
      prompt: description,
      context_url: window.location.href,
    };
    if (askUserEmail && userEmail) payload.user_email = userEmail;
    const resp = await fetch('/api/director/sessions', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    const body = await resp.json().catch(() => ({}));
    if (resp.status !== 201) throw new Error(body.error || ('HTTP ' + resp.status));
    handleNav('director:' + body.id);
  }

  function handleNav(target) {
    if (!target.startsWith('archived:')) {
      setArchivedTab(null);
    }
    setNav(target);
    setDrawerOpen(false);
  }

  React.useEffect(() => {
    if (!isMobile) setDrawerOpen(false);
  }, [isMobile]);

  function onShellPointerDown(event) {
    if (!isMobile || drawerOpen || event.clientX > 24) return;
    edgeSwipeRef.current = { x: event.clientX, y: event.clientY };
  }
  function onShellPointerUp(event) {
    const start = edgeSwipeRef.current;
    edgeSwipeRef.current = null;
    if (!start || !isMobile || drawerOpen) return;
    const dx = event.clientX - start.x;
    const dy = event.clientY - start.y;
    if (dx > 56 && Math.abs(dx) > Math.abs(dy) * 1.5) setDrawerOpen(true);
  }

  function onSelectArchived(agent) {
    setArchivedTab(agent);
    setNav('archived:' + agent.id);
  }

  const activeAgent = nav.startsWith('agent:')
    ? agents.find(a => a.id === nav.replace('agent:', ''))
    : null;

  // Track the last-seen live agent for the currently selected "agent:" route so
  // that when it drops out of /api/agents (tmux window removed on completion),
  // we can transition to the archived view instead of rendering blank.
  const lastSeenAgentRef = React.useRef(null);
  const lastSeenNavRef = React.useRef(null);
  React.useEffect(() => {
    if (!nav.startsWith('agent:')) {
      lastSeenAgentRef.current = null;
      lastSeenNavRef.current = null;
      return;
    }
    if (activeAgent) {
      lastSeenAgentRef.current = activeAgent;
      lastSeenNavRef.current = nav;
      return;
    }
    // activeAgent is missing. Only treat this as a completion if we've
    // completed at least one fetch (loaded) and we previously saw this same
    // route's agent — otherwise it's just the initial empty-array render.
    if (!agentsFeed.loaded || lastSeenNavRef.current !== nav || !lastSeenAgentRef.current) return;
    const seen = lastSeenAgentRef.current;
    lastSeenAgentRef.current = null;
    lastSeenNavRef.current = null;
    const resolvedId = seen.card_id || (seen.id && seen.id !== seen.window ? seen.id : '');
    if (!resolvedId) return;
    onSelectArchived({ id: resolvedId, title: resolvedId });
  }, [agents, agentsFeed.loaded, nav]);

  const archivedMatch = nav.match(/^archived:(.+)$/);
  const directorSessionMatch = nav.match(/^director:(.+)$/);
  const activeDirectorSession = directorSessionMatch
    ? directorFeed.sessions.find(s => s.id === directorSessionMatch[1])
    : null;
  // Group the feed by kind, defensively: only an explicit "bug_report" kind
  // is a bug report — anything else, including a missing kind (a session
  // created before kinds existed), stays a director session.
  const directors = directorFeed.sessions.filter(s => s.kind !== 'bug_report');
  const bugReports = directorFeed.sessions.filter(s => s.kind === 'bug_report');
  const mobileAttentionCount = directorFeed.sessions.filter(s => s.windowStatus === 'attention' || s.status === 'attention').length
    + agents.filter(a => a.windowStatus === 'attention' || a.status === 'attention').length;

  const pageTitle = nav === 'status' ? 'Status'
    : nav === 'director' ? 'Director'
    : directorSessionMatch ? (activeDirectorSession ? (activeDirectorSession.label || `Director · ${directorSessionMatch[1]}`) : `Director · ${directorSessionMatch[1]}`)
    : activeAgent ? activeAgent.id
    : (archivedMatch && archivedTab) ? archivedTab.title
    : nav.startsWith('agent?:') ? nav.slice('agent?:'.length)
    : nav;

  return (
    <div onPointerDown={onShellPointerDown} onPointerUp={onShellPointerUp} onPointerCancel={() => { edgeSwipeRef.current = null; }} style={{ display: 'flex', height: '100vh', overflow: 'hidden' }}>
      {askUserEmail && !userEmail && <UserEmailModal onSave={setUserEmail} />}
      {bugReportOpen && <BugReportModal configs={directorConfigs} onSubmit={handleBugReportSubmit} onClose={() => setBugReportOpen(false)} />}
      <Sidebar
        active={nav}
        onNav={handleNav}
        project="orcha"
        daemonRunning={!status.error}
        agents={agents}
        error={agentsFeed.error}
        archivedTab={archivedTab}
        onSelectArchived={onSelectArchived}
        directors={directors}
        bugReports={bugReports}
        onReportBug={() => setBugReportOpen(true)}
        isMobile={isMobile}
        drawerOpen={drawerOpen}
        onCloseDrawer={() => setDrawerOpen(false)}
        stats={status.stats}
        usage={usage}
        onRenameSession={async (sessionId, label) => {
          const resp = await fetch(`/api/director/sessions/${sessionId}`, {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ label }),
          });
          const body = await resp.json().catch(() => ({}));
          if (!resp.ok) throw new Error(body.error || ('HTTP ' + resp.status));
          directorFeed.mutate(body);
        }}
      />

      <div style={{ flex: 1, display: 'flex', flexDirection: 'column', overflow: 'hidden', minWidth: 0 }}>
        <div style={{
          padding: isMobile ? 'calc(env(safe-area-inset-top, 0px) + 2px) 12px 2px 4px' : '10px 16px',
          borderBottom: '1px solid var(--rule)',
          display: isMobile && (directorSessionMatch || nav === 'status') ? 'none' : 'flex', alignItems: 'center', gap: 8,
          background: 'var(--bg)', flexShrink: 0,
        }}>
          {isMobile && !(directorSessionMatch || nav === 'status') && <MobileHamburger onClick={() => setDrawerOpen(true)} />}
          <span data-testid="page-title" style={{ fontSize: isMobile ? 15 : 13, fontWeight: isMobile ? 600 : 500, color: 'var(--fg)' }}>{pageTitle}</span>
          {!isMobile && <><span style={{ fontSize: 11, color: 'var(--fg-ghost)' }}>·</span><span data-testid="project-name" style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-faint)' }}>{projectName || '-'}</span><UsageIndicator usage={usage} /></>}
        </div>

        <CardRuntimesContext.Provider value={runtimes}>
          <div style={{ flex: 1, overflow: 'hidden', display: 'flex', minHeight: 0 }}>
            {nav === 'status'        && <StatusView issues={status.issues} stats={status.stats} loading={status.loading} error={status.error} agents={agents} onNav={handleNav} onSelectArchived={onSelectArchived} directorConfigs={directorConfigs} directorConfigValue={directorConfigValue} onFixCard={handleFixCard} runtimes={runtimes} onSetAgent={handleSetAgent} isMobile={isMobile} onOpenDrawer={() => setDrawerOpen(true)} selectedCardId={selectedCardId} onSelectCard={setSelectedCardId} />}
            {nav === 'director'      && <DirectorLanding configs={directorConfigs} planMode={directorPlanMode} onPlanModeChange={setDirectorPlanMode} configValue={directorConfigValue} onConfigChange={setDirectorConfigValue} onSubmit={handleDirectorSubmit} />}
            {directorSessionMatch   && <DirectorSessionView usage={usage} sessionId={directorSessionMatch[1]} isMobile={isMobile} onOpenDrawer={() => setDrawerOpen(true)} attentionCount={mobileAttentionCount} />}
            {activeAgent             && <AgentView agent={activeAgent} usage={usage} />}
            {archivedMatch           && <ArchivedAgentView cardId={archivedMatch[1]} title={archivedTab?.title} />}
          </div>
        </CardRuntimesContext.Provider>
      </div>
    </div>
  );
}

ReactDOM.createRoot(document.getElementById('root')).render(<App />);
