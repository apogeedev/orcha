/**
 * StatusBadge — reusable status indicator, token-driven.
 * Colors come from theme.css semantic triads, so every chip follows the
 * active data-theme. Also renders the shared card metadata pills.
 */

const HUMAN_STYLE = { bg: 'var(--bad-bg)', color: 'var(--bad)', border: 'var(--bad-bd)' };

const STATUS_STYLES = {
  running:    { bg: 'var(--ok-bg)', color: 'var(--ok)', border: 'var(--ok-bd)' },
  input:      { bg: 'var(--warn-bg)', color: 'var(--warn)', border: 'var(--warn-bd)' },
  quota:      { bg: 'var(--warn-bg)', color: 'var(--warn)', border: 'var(--warn-bd)' },
  queued:     { bg: 'var(--warn-bg)', color: 'var(--warn)', border: 'var(--warn-bd)' },
  failed:     { bg: 'var(--bad-bg)', color: 'var(--bad)', border: 'var(--bad-bd)' },
  review:     { bg: 'var(--review-bg)', color: 'var(--review)', border: 'var(--review-bd)' },
  info:       { bg: 'var(--info-bg)', color: 'var(--info)', border: 'var(--info-bd)' },
  idle:       { bg: 'var(--bg-panel-2)', color: 'var(--fg-soft)', border: 'var(--rule-strong)' },
  healthy:    { bg: 'var(--ok-bg)', color: 'var(--ok)', border: 'var(--ok-bd)' },
  classified: { bg: 'var(--accent-bg)', color: 'var(--accent)', border: 'var(--accent-bd)' },
};

const RUNTIME_STYLES = {
  claude:   { bg: 'var(--info-bg)', color: 'var(--info)', border: 'var(--info-bd)' },
  codex:    { bg: 'var(--ok-bg)', color: 'var(--ok)', border: 'var(--ok-bd)' },
  opencode: { bg: 'var(--warn-bg)', color: 'var(--warn)', border: 'var(--warn-bd)' },
};

const OVERRIDE_STYLE = { bg: 'var(--override-bg)', color: 'var(--override)', border: 'var(--override-bd)' };
const ROLE_STYLE = { bg: 'var(--bg-panel)', color: 'var(--fg-soft)', border: 'var(--rule-strong)' };
const CardRuntimesContext = React.createContext(null);

function StatusBadge({ status, label }) {
  const s = STATUS_STYLES[status] || STATUS_STYLES.idle;
  return (
    <span style={{
      display: 'inline-flex', alignItems: 'center', gap: 4,
      padding: '2px 8px', borderRadius: 9999,
      fontSize: 10, fontFamily: 'JetBrains Mono, monospace', fontWeight: 500,
      background: s.bg, color: s.color, border: `1px solid ${s.border}`,
    }}>
      <span style={{ width: 5, height: 5, borderRadius: '50%', background: s.color, flexShrink: 0 }} />
      {label || status}
    </span>
  );
}

function PillTooltip({ lines, interactive, open, onOpen, onClose, children, ...props }) {
  const anchor = React.useRef(null);
  const tooltip = React.useRef(null);
  const id = React.useId();

  React.useLayoutEffect(() => {
    if (!open) return;
    function position() {
      const target = anchor.current.getBoundingClientRect();
      const panel = tooltip.current;
      const { width, height } = panel.getBoundingClientRect();
      const margin = 8;
      const viewportWidth = document.documentElement.clientWidth;
      const viewportHeight = document.documentElement.clientHeight;
      const below = target.bottom + 6;
      const above = target.top - height - 6;
      const top = below + height <= viewportHeight - margin ? below : above;
      panel.style.left = `${Math.max(margin, Math.min(target.left, viewportWidth - width - margin))}px`;
      panel.style.top = `${Math.max(margin, Math.min(top, viewportHeight - height - margin))}px`;
    }
    position();
    const observer = new ResizeObserver(position);
    observer.observe(tooltip.current);
    window.addEventListener('resize', position);
    window.addEventListener('scroll', position, true);
    function dismissOutside(e) {
      if (!anchor.current.contains(e.target)) onClose();
    }
    function dismissOnEscape(e) {
      if (e.key === 'Escape') onClose();
    }
    document.addEventListener('pointerdown', dismissOutside, true);
    document.addEventListener('keydown', dismissOnEscape);
    return () => {
      observer.disconnect();
      window.removeEventListener('resize', position);
      window.removeEventListener('scroll', position, true);
      document.removeEventListener('pointerdown', dismissOutside, true);
      document.removeEventListener('keydown', dismissOnEscape);
    };
  }, [open, onClose]);

  const Trigger = interactive ? 'button' : 'span';
  return <>
    <Trigger
      {...props}
      ref={anchor}
      type={interactive ? 'button' : undefined}
      aria-describedby={open ? id : undefined}
      onPointerEnter={e => { if (e.pointerType === 'mouse') onOpen(); }}
      onPointerLeave={e => { if (e.pointerType === 'mouse') onClose(); }}
      onFocus={interactive ? onOpen : undefined}
      onBlur={interactive ? onClose : undefined}
      onClick={interactive ? onOpen : onClose}
    >{children}</Trigger>
    {open && ReactDOM.createPortal(
      <span
        ref={tooltip}
        id={id}
        role="tooltip"
        data-testid="pill-tooltip"
        style={{
          position: 'fixed', top: 0, left: 0, zIndex: 1200,
          boxSizing: 'border-box', maxWidth: 'min(320px, calc(100% - 16px))',
          maxHeight: 'calc(100% - 16px)', overflow: 'hidden', overflowWrap: 'anywhere',
          background: 'var(--bg-panel)', color: 'var(--fg)',
          border: '1px solid var(--rule)', borderRadius: 8, padding: '6px 8px',
          boxShadow: '0 4px 14px rgba(39,40,34,0.16)', pointerEvents: 'none',
          font: '11px/1.5 JetBrains Mono, monospace',
        }}
      >
        {lines.map(line => <span key={line} style={{ display: 'block' }}>{line}</span>)}
      </span>,
      document.body
    )}
  </>;
}

function launchDetails({ runtime, model, effort }) {
  return [
    runtime && `runtime: ${runtime}`,
    model && `model: ${model.split('/').pop()}`,
    effort && `effort: ${effort}`,
  ].filter(Boolean);
}

function CardPills({ card, interactive = false, style }) {
  const runtimes = React.useContext(CardRuntimesContext);
  const [active, setActive] = React.useState(null);
  if (!card) return null;
  const { role, human, agentOverride, maxRoundsOverride, launchedAgent, fallback } = card;
  const runtimeLabel = card.launchedRuntime ?? card.runtime;
  const runtime = Object.hasOwn(RUNTIME_STYLES, runtimeLabel) ? runtimeLabel
    : launchedAgent?.match(/^(claude|codex|opencode)/)?.[0];
  const agentName = launchedAgent || runtime;
  const override = agentOverride && runtimes?.find(option => option.name === agentOverride);
  const overrideDetails = override ? launchDetails(override)
    : runtimes ? ['This agent is missing from the config. The default agent runs.'] : [];
  const pills = [
    role && ['role', `[${role}]`, ROLE_STYLE, [`role:${role}`]],
    human && ['human', 'needs human', HUMAN_STYLE, ['human', 'Automation is stopped until a person acts.']],
    agentOverride && ['override', `override:${agentOverride}`, OVERRIDE_STYLE, [`agent:${agentOverride}`, ...overrideDetails]],
    maxRoundsOverride > 0 && ['max-rounds', `max-rounds:${maxRoundsOverride}`, OVERRIDE_STYLE, [`override-max-rounds:${maxRoundsOverride}`]],
    agentName && ['agent', agentName, RUNTIME_STYLES[runtime] || STATUS_STYLES.idle, launchDetails({ ...card, runtime })],
    fallback && ['fallback', 'fallback', STATUS_STYLES.idle],
  ].filter(Boolean);

  if (!pills.length) return null;
  return (
    <span style={{ display: 'inline-flex', gap: 4, flexWrap: 'wrap', minWidth: 0, ...style }}>
      {pills.map(([kind, label, colors, lines]) => {
        const props = {
          'data-testid': `${kind}-pill`,
          'data-runtime': kind === 'agent' ? runtime : undefined,
          style: {
            display: 'inline-flex', alignItems: 'center', minWidth: 0, maxWidth: '100%',
            overflowWrap: 'anywhere', textAlign: 'left',
            padding: kind === 'role' ? '1px 6px' : '2px 7px',
            borderRadius: kind === 'role' ? 3 : 9999,
            font: '10px JetBrains Mono, monospace',
            fontWeight: kind === 'human' ? 500 : undefined,
            background: colors.bg, color: colors.color, border: `1px solid ${colors.border}`,
            cursor: interactive && lines?.length ? 'pointer' : undefined,
          },
        };
        return lines?.length ? (
          <PillTooltip
            key={kind}
            {...props}
            lines={lines}
            interactive={interactive}
            open={active === kind}
            onOpen={() => setActive(kind)}
            onClose={() => setActive(current => current === kind ? null : current)}
          >{label}</PillTooltip>
        ) : <span key={kind} {...props}>{label}</span>;
      })}
    </span>
  );
}

function IssueId({ id, active }) {
  return (
    <span style={{
      fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
      color: active ? 'var(--accent)' : 'var(--fg-faint)',
    }}>{id}</span>
  );
}

Object.assign(window, { StatusBadge, CardPills, CardRuntimesContext, IssueId, STATUS_STYLES });
