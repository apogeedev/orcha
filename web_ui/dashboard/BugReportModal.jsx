/**
 * BugReportModal — centered dialog opened by the sidebar's "Report bug"
 * button. Submitting spawns a director session with kind "bug_report" via
 * onSubmit (App owns the POST); the modal deliberately does not navigate,
 * template anything, or persist the draft. On failure it stays open with the
 * typed text intact — losing a bug description is the worst outcome here.
 *
 * ConfigPill is defined in app.jsx, which loads after this file; the
 * reference resolves at render time, after every script has run.
 */

const BUG_REPORT_DEFAULT_CONFIG = 'codex-director';

function BugReportModal({ configs, onSubmit, onClose }) {
  const [text, setText] = React.useState('');
  const [configValue, setConfigValue] = React.useState('');
  const [configOpen, setConfigOpen] = React.useState(false);
  const [sending, setSending] = React.useState(false);
  const [error, setError] = React.useState(null);
  const dialogRef = React.useRef(null);
  const textareaRef = React.useRef(null);

  // Independent of the director landing's choice (a separate piece of state
  // in App): picking a bug-report agent must not move the landing selection,
  // and vice versa.
  React.useEffect(() => {
    if (!configs || configValue) return;
    const def = configs.find(c => c.name === BUG_REPORT_DEFAULT_CONFIG) || configs[0];
    if (def) setConfigValue(def.name);
  }, [configs, configValue]);

  // Esc closes. The listener is registered on the capture phase so it wins
  // over the director session view's own document-level Esc handler (which
  // forwards Esc to the session's tmux window as an interrupt): with the modal
  // open, Esc must close the modal and never interrupt the session underneath.
  // That handler bails out on defaultPrevented, which this sets.
  React.useEffect(() => {
    function onKey(e) {
      if (e.key !== 'Escape') return;
      e.preventDefault();
      e.stopPropagation();
      onClose();
    }
    document.addEventListener('keydown', onKey, true);
    return () => document.removeEventListener('keydown', onKey, true);
  }, [onClose]);

  // Start with focus in the textarea and hand it back to the report-bug
  // button (or whatever held it) on close.
  React.useEffect(() => {
    const previouslyFocused = document.activeElement;
    if (textareaRef.current) textareaRef.current.focus();
    return () => {
      const restore = document.querySelector('[data-testid="report-bug-button"]') || previouslyFocused;
      if (restore && typeof restore.focus === 'function') restore.focus();
    };
  }, []);

  // Keep Tab cycling within the dialog while it is open.
  function trapTab(e) {
    if (e.key !== 'Tab' || !dialogRef.current) return;
    const focusables = Array.from(dialogRef.current.querySelectorAll('button, input, textarea, select, a[href], [tabindex]:not([tabindex="-1"])'))
      .filter(el => !el.disabled && el.offsetParent !== null);
    if (focusables.length === 0) return;
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const index = focusables.indexOf(document.activeElement);
    if (e.shiftKey && index <= 0) {
      e.preventDefault();
      last.focus();
    } else if (!e.shiftKey && (index === -1 || index === focusables.length - 1)) {
      e.preventDefault();
      first.focus();
    }
  }

  const canSend = !!text.trim() && !sending;

  async function handleSend() {
    if (!canSend) return;
    setSending(true);
    setError(null);
    try {
      await onSubmit(text, configValue);
      onClose();
    } catch (e) {
      setError(e.message || 'failed to start session');
      setSending(false);
    }
  }

  function handleKeyDown(e) {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      handleSend();
    }
  }

  return (
    <div
      style={{
        position: 'fixed', inset: 0, zIndex: 1100,
        background: 'rgba(39,40,34,0.45)',
        display: 'flex', alignItems: 'center', justifyContent: 'center',
      }}>
      <div
        ref={dialogRef}
        data-testid="report-bug-modal"
        role="dialog"
        aria-modal="true"
        aria-label="Report bug"
        onKeyDown={trapTab}
        style={{
          width: 'min(400px, calc(100vw - 32px))', background: 'var(--bg)',
          border: '1px solid var(--rule)', borderRadius: 8, padding: 18,
          boxShadow: '0 8px 24px rgba(39,40,34,0.22)',
        }}>
        <div style={{ fontSize: 15, fontWeight: 600, color: 'var(--fg)', marginBottom: 14 }}>REPORT BUG</div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginBottom: 12 }}>
          <span style={{ fontFamily: 'JetBrains Mono, monospace', fontSize: 11, color: 'var(--fg-soft)' }}>agent</span>
          <ConfigPill value={configValue} options={configs} onChange={setConfigValue} open={configOpen} setOpen={setConfigOpen} />
        </div>
        <textarea
          ref={textareaRef}
          data-testid="report-bug-textarea"
          value={text}
          onChange={e => setText(e.target.value)}
          onKeyDown={handleKeyDown}
          placeholder="Describe the bug"
          rows={5}
          style={{
            width: '100%', boxSizing: 'border-box', resize: 'vertical',
            fontFamily: 'JetBrains Mono, monospace', fontSize: 12,
            padding: '8px 10px',
            background: 'var(--bg-card)', color: 'var(--fg)',
            border: '1px solid var(--rule-strong)', borderRadius: 5,
            outline: 'none', marginBottom: 12,
          }}
        />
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
            data-testid="report-bug-send"
            onClick={handleSend}
            disabled={!canSend || !configValue}
            title="Send bug report"
            aria-label="Send bug report"
            style={{
              width: 28, height: 28, borderRadius: '50%', border: 'none',
              background: !canSend || !configValue ? 'var(--rule-strong)' : 'var(--accent)',
              color: 'var(--fg-on-fill)',
              cursor: !canSend || !configValue ? 'not-allowed' : 'pointer', fontSize: 14,
              display: 'flex', alignItems: 'center', justifyContent: 'center',
            }}>▸</button>
        </div>
      </div>
    </div>
  );
}

Object.assign(window, { BugReportModal });
