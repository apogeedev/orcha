/**
 * StatusBadge — reusable status indicator (light theme)
 * Exports: StatusBadge, RuntimeChip, RoleTag, IssueId, STATUS_STYLES
 */

const HUMAN_STYLE = { bg: '#FEE8F1', color: '#B5004F', border: '#FDB8D4' };

const STATUS_STYLES = {
  running:    { bg: '#C8EEDA', color: '#155C34', border: '#7DCB9E' },
  queued:     { bg: '#FCDFA8', color: '#7A4000', border: '#F0A830' },
  failed:     { bg: '#FDB8D4', color: '#8C0038', border: '#F9609E' },
  review:     { bg: '#E2D5FF', color: '#42237A', border: '#A880F0' },
  info:       { bg: '#B8E4F5', color: '#034D6A', border: '#5CC0E0' },
  idle:       { bg: '#E9E8E0', color: '#75715E', border: '#CCCAC0' },
  healthy:    { bg: '#C8EEDA', color: '#155C34', border: '#7DCB9E' },
  classified: { bg: 'oklch(88% 0.08 268)', color: 'oklch(40% 0.20 268)', border: 'oklch(68% 0.16 268)' },
};

const RUNTIME_STYLES = {
  claude:   { bg: '#B8E4F5', color: '#034D6A', border: '#5CC0E0' },
  codex:    { bg: '#C8EEDA', color: '#155C34', border: '#7DCB9E' },
  opencode: { bg: '#FCDFA8', color: '#7A4000', border: '#F0A830' },
};

const MODEL_STYLE = { bg: '#E9E8E0', color: '#75715E', border: '#CCCAC0' };

const EFFORT_STYLES = {
  low:    { bg: '#C8EEDA', color: '#155C34', border: '#7DCB9E' },
  medium: { bg: '#FCDFA8', color: '#7A4000', border: '#F0A830' },
  high:   { bg: '#FDB8D4', color: '#8C0038', border: '#F9609E' },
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

function RuntimeChip({ runtime }) {
  if (!runtime) return null;
  const s = RUNTIME_STYLES[runtime] || RUNTIME_STYLES.claude;
  return (
    <span style={{
      display: 'inline-flex', alignItems: 'center',
      padding: '2px 7px', borderRadius: 9999,
      fontSize: 10, fontFamily: 'JetBrains Mono, monospace',
      background: s.bg, color: s.color, border: `1px solid ${s.border}`,
    }}>{runtime}</span>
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
      fontSize: 10, fontFamily: 'JetBrains Mono, monospace', color: '#75715E',
      background: '#F2F1EB', border: '1px solid #CCCAC0',
    }}>[{role}]</span>
  );
}

function IssueId({ id, active }) {
  return (
    <span style={{
      fontFamily: 'JetBrains Mono, monospace', fontSize: 11,
      color: active ? 'oklch(40% 0.20 268)' : '#B0ADA3',
    }}>{id}</span>
  );
}

Object.assign(window, { StatusBadge, RuntimeChip, ModelChip, EffortChip, HumanChip, RoleTag, IssueId, STATUS_STYLES });
