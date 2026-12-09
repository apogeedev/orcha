package dispatch

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/tuipending"

	"github.com/viq111/bdd"
)

// quotaContinuePrompt is the continuation sent once Claude quota frees up.
const quotaContinuePrompt = "go on"

// quotaEscapeTimeout bounds how long the continuation waits for Claude's
// usage-limit menu to close after Escape before giving up for this pass.
const quotaEscapeTimeout = 3 * time.Second

// maxClaudeQuotaReset bounds a parsed reset time. Claude's longest usage
// window is seven days, so a later reset is a stale one parsed into the
// future (e.g. a yearless reset that already passed) and falls back instead.
const maxClaudeQuotaReset = 7*24*time.Hour + time.Hour

const (
	quotaWaitNote     = "orcha: Claude usage limit reached; waiting for quota (window kept alive, will continue automatically)"
	quotaContinueNote = "orcha: Claude quota available again; sent continuation"
)

// superviseClaudeQuota handles a Claude worker stopped on its usage limit.
// It reports true when the worker is quota-waiting, in which case the caller
// must skip every recycle path: the live window holds the conversation, so
// the worker keeps its window, session and card claim, and orcha sends one
// continuation once usage drops below 100%.
//
// visible is the worker's visible pane, already known not to await a human.
func (d *Dispatcher) superviseClaudeQuota(ctx context.Context, c bdd.Card, w *worker, visible string) bool {
	menu := tuipending.DetectClaudeQuotaMenu(visible)
	limit := d.activeClaudeUsageLimit(ctx, c.ID)
	if !menu && limit == nil {
		d.mu.Lock()
		w.quotaWaiting = false
		d.mu.Unlock()
		return false
	}

	var seq int64
	if limit != nil {
		seq = limit.Seq
	}
	now := d.now()
	d.mu.Lock()
	w.lastPane = ""
	w.lastPaneChange = now
	// A wait is new when the worker enters it, or when a different limit
	// (new Seq) replaces the one it was waiting on.
	seqChanged := seq != 0 && w.quotaNotedSeq != 0 && seq != w.quotaNotedSeq
	newWait := !w.quotaWaiting || seqChanged
	noteWait := (!w.quotaWaiting && (seq == 0 || seq != w.quotaNotedSeq)) || (w.quotaWaiting && seqChanged)
	// Once this limit was continued it is over; never rearm the backoff for it
	// while the sent turn is still being ingested.
	continued := seq != 0 && w.quotaContinueSentFor == seq
	w.quotaWaiting = true
	if seq != 0 {
		w.quotaNotedSeq = seq
	}
	d.mu.Unlock()

	// Fresh launches keep using the fallback chain while Claude is limited.
	// The reset is resolved once per wait: re-parsing the same yearless reset
	// on a later pass, after it has passed, would roll it into next year.
	retry := now.Add(defaultClaudeRateLimitFallback)
	if newWait && !continued {
		if state, err := d.tmux.InspectWindow(ctx, d.cfg.Session, w.window, defaultReadyCaptureLines); err == nil {
			if status, ok := detectClaudeRateLimit(state.Pane, now); ok && status.NextRetry.After(now) &&
				status.NextRetry.Sub(now) <= maxClaudeQuotaReset {
				retry = status.NextRetry
			}
		}
		d.setBackoff(agentruntime.Claude, retry)
	}

	if noteWait {
		d.logger.Warn("worker.quota_waiting", slog.String("card", c.ID), slog.Int64("seq", seq), slog.Time("retry_at", retry))
		d.noteBestEffort(ctx, c.ID, quotaWaitNote)
	}

	d.continueAfterQuota(ctx, c, w, menu)
	return true
}

// activeClaudeUsageLimit returns the Claude usage limit cardID is stopped on,
// or nil (no store, a lookup error, another provider, or no active limit).
func (d *Dispatcher) activeClaudeUsageLimit(ctx context.Context, cardID string) *conversation.UsageLimit {
	if d.cfg.UsageLimits == nil {
		return nil
	}
	limit, err := d.cfg.UsageLimits.ActiveUsageLimit(ctx, cardID)
	if err != nil {
		d.logger.Warn("worker.usage_limit_lookup_failed", slog.String("card", cardID), slog.Any("err", err))
		return nil
	}
	if limit == nil || limit.Provider != string(agentruntime.Claude) {
		return nil
	}
	return limit
}

// continueAfterQuota sends the single continuation for the active limit once
// Claude usage is known to be below 100%. Unknown usage keeps waiting.
func (d *Dispatcher) continueAfterQuota(ctx context.Context, c bdd.Card, w *worker, menu bool) {
	if d.cfg.Usage == nil {
		return
	}
	pct, ok := d.cfg.Usage.Usage(ctx, agentcfg.FamilyClaude)
	if !ok || pct >= 100 {
		return
	}
	// Re-check right before acting: nil means a user turn already followed
	// the limit, so the session has moved on without us.
	limit := d.activeClaudeUsageLimit(ctx, c.ID)
	if limit == nil {
		return
	}
	d.mu.Lock()
	sent := w.quotaContinueSentFor == limit.Seq
	d.mu.Unlock()
	if sent {
		return
	}

	if menu && !d.dismissQuotaMenu(ctx, w) {
		d.logger.Warn("worker.quota_menu_stuck", slog.String("card", c.ID), slog.String("window", w.window))
		return
	}
	// Closing the menu can take a while, and a human may type into the
	// session meanwhile. Re-read the limit right before sending and require
	// the same limit to still be active, or the session has moved on.
	if again := d.activeClaudeUsageLimit(ctx, c.ID); again == nil || again.Seq != limit.Seq {
		d.logger.Info("worker.quota_continue_skipped", slog.String("card", c.ID), slog.Int64("seq", limit.Seq))
		return
	}
	if err := d.sendPrompt(ctx, w, strings.TrimSpace(c.Worktree), quotaContinuePrompt); err != nil {
		d.logger.Warn("worker.quota_continue_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}
	d.mu.Lock()
	w.quotaContinueSentFor = limit.Seq
	d.mu.Unlock()
	d.logger.Info("worker.quota_continued", slog.String("card", c.ID), slog.Int64("seq", limit.Seq), slog.Int("usage_pct", pct))
	d.noteBestEffort(ctx, c.ID, quotaContinueNote)
}

// dismissQuotaMenu sends Escape to close Claude's usage-limit menu and waits
// for an idle composer, so the continuation is typed into the composer and
// not into the menu. It reports false when the composer is not idle in time.
func (d *Dispatcher) dismissQuotaMenu(ctx context.Context, w *worker) bool {
	if err := d.tmux.SendKey(ctx, d.cfg.Session, w.window, "Escape"); err != nil {
		d.logger.Warn("worker.quota_escape_failed", slog.String("window", w.window), slog.Any("err", err))
		return false
	}
	deadline := time.Now().Add(quotaEscapeTimeout)
	for {
		pane, err := d.tmux.CapturePane(ctx, d.cfg.Session, w.window, 0)
		if err == nil && !tuipending.DetectClaudeQuotaMenu(pane) && tuipending.ClaudeComposerIdle(pane) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d.cfg.ReadyPollInterval):
		}
	}
}
