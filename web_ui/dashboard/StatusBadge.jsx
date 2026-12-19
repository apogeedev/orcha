/**
 * StatusBadge — reusable status indicator, token-driven.
 * Colors come from theme.css semantic triads, so every chip follows the
 * active data-theme. Exports: StatusBadge, RuntimeChip, RoleTag, IssueId, STATUS_STYLES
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

const MODEL_STYLE = { bg: 'var(--bg-panel-2)', color: 'var(--fg-soft)', border: 'var(--rule-strong)' };

const EFFORT_STYLES = {
  low:    { bg: 'var(--ok-bg)', color: 'var(--ok)', border: 'var(--ok-bd)' },
  medium: { bg: 'var(--warn-bg)', color: 'var(--warn)', border: 'var(--warn-bd)' },
  high:   { bg: 'var(--bad-bg)', color: 'var(--bad)', border: 'var(--bad-bd)' },
};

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

function runtimeFamilyOf(agent, fallback) {
  const v = String(agent || '').trim().toLowerCase();
  for (const family of Object.keys(RUNTIME_STYLES)) {
    if (v.startsWith(family)) return family;
  }
  return fallback || '';
}

function RuntimeChip({ runtime, label, testID }) {
  const text = label || runtime;
  if (!text) return null;
  const family = runtimeFamilyOf(text, runtime);
  const s = RUNTIME_STYLES[family] || RUNTIME_STYLES.claude;
  return (
    <span
      data-testid={testID}
      style={{
        display: 'inline-flex', alignItems: 'center',
        padding: '2px 7px', borderRadius: 9999,
        fontSize: 10, fontFamily: 'JetBrains Mono, monospace',
        background: s.bg, color: s.color, border: `1px solid ${s.border}`,
      }}>{text}</span>
  );
}

function ModelChip({ model }) {
  if (!model) return null;
  const s = MODEL_STYLE;
  return (
    <span style={{
      display: 'inline-flex', alignItems: 'center',
      padding: '2px 7px', borderRadius: 9999,
      fontSize: 10, fontFamily: 'JetBrains Mono, monospace',
      background: s.bg, color: s.color, border: `1px solid ${s.border}`,
    }}>{model}</span>
  );
}

function EffortChip({ effort }) {
  if (!effort) return null;
  const s = EFFORT_STYLES[effort] || MODEL_STYLE;
  return (
    <span style={{
      display: 'inline-flex', alignItems: 'center',
      padding: '2px 7px', borderRadius: 9999,
      fontSize: 10, fontFamily: 'JetBrains Mono, monospace',
      background: s.bg, color: s.color, border: `1px solid ${s.border}`,
    }}>{effort}</span>
  );
}

// FallbackPill marks a worker launched on a fallback agent.
function FallbackPill({ fallback, fallbackFor }) {
  if (!fallback) return null;
  const s = STATUS_STYLES.queued;
  return (
    <span
      data-testid="fallback-pill"
      title={`fallback for ${fallbackFor || 'default agent'}`}
      style={{
        display: 'inline-flex', alignItems: 'center',
        padding: '2px 7px', borderRadius: 9999,
        fontSize: 10, fontFamily: 'JetBrains Mono, monospace',
        background: s.bg, color: s.color, border: `1px solid ${s.border}`,
      }}>fallback</span>
  );
}

// OverrideChip shows the runtime a human chose; it does not describe the
// running agent.
function OverrideChip({ agent }) {
  if (!agent) return null;
  const s = STATUS_STYLES.queued;
  return (
    <span
      data-testid="override-chip"
      title={`runtime set to ${agent}; applies from the next run after the change`}
      style={{
        display: 'inline-flex', alignItems: 'center',
        padding: '2px 7px', borderRadius: 9999,
        fontSize: 10, fontFamily: 'JetBrains Mono, monospace',
        background: s.bg, color: s.color, border: `1px solid ${s.border}`,
      }}>override:{agent}</span>
  );
}

function HumanChip({ human }) {
  if (!human) return null;
  const s = HUMAN_STYLE;
  return (
    <span style={{
      display: 'inline-flex', alignItems: 'center',
      padding: '2px 7px', borderRadius: 9999,
      fontSize: 10, fontFamily: 'JetBrains Mono, monospace', fontWeight: 500,
      background: s.bg, color: s.color, border: `1px solid ${s.border}`,
    }}>needs human</span>
  );
}

function RoleTag({ role }) {
  return (
    <span style={{
      display: 'inline-flex', alignItems: 'center',
      padding: '1px 6px', borderRadius: 3,
      fontSize: 10, fontFamily: 'JetBrains Mono, monospace', color: 'var(--fg-soft)',
      background: 'var(--bg-panel)', border: '1px solid var(--rule-strong)',
    }}>[{role}]</span>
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

Object.assign(window, { StatusBadge, RuntimeChip, ModelChip, EffortChip, FallbackPill, OverrideChip, HumanChip, RoleTag, IssueId, STATUS_STYLES });
