package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/tmux"
	"orcha/internal/tuipending"

	"github.com/apogeedev/bdd"
)

// quotaContinuePrompt is the continuation sent once Claude quota frees up.
const quotaContinuePrompt = "go on"

// quotaEscapeTimeout bounds how long the continuation waits for Claude's
// usage-limit menu to close after Escape before giving up for this pass.
const quotaEscapeTimeout = 3 * time.Second

// quotaContinueMinAge is how old a limit must be before it is continued.
// Claude usage is cached for a couple of minutes, so right after a limit it can
// still read below 100%, and a continuation would only hit the limit again.
const quotaContinueMinAge = 5 * time.Minute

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
// continuation once usage drops below 100% and the limit is at least
// quotaContinueMinAge old.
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

	// Unknown usage (or usage still at the limit) keeps the wait going;
	// usage known to be below 100% lets the continuation go out.
	pct, usageKnown := 0, false
	if d.cfg.Usage != nil {
		pct, usageKnown = d.cfg.Usage.Usage(ctx, agentcfg.FamilyClaude)
	}
	freed := usageKnown && pct < 100

	// Fresh launches keep using the fallback chain while Claude is limited.
	// The reset is resolved once per wait: re-parsing the same yearless reset
	// on a later pass, after it has passed, would roll it into next year.
	retry := now.Add(defaultClaudeRateLimitFallback)
	switch {
	case continued:
		// This limit is over; never rearm the backoff for it.
	case newWait:
		var resetAt time.Time
		if limit != nil {
			resetAt = claudeRateLimitStatus(limit.Message, limit.Ts, now).ResetAt
		}
		if resetAt.IsZero() && menu {
			status, _ := detectClaudeRateLimit(visible, now)
			resetAt = status.ResetAt
		}
		if resetAt.After(now) && resetAt.Sub(now) <= maxClaudeQuotaReset {
			retry = resetAt
		}
		d.setBackoff(agentruntime.Claude, retry)
	case !freed && !d.backoffActive(agentruntime.Claude):
		// The wait outlived its deadline and usage is not known to be free:
		// keep a bounded backoff so fresh launches still follow the fallback
		// chain, without re-parsing the (now stale) displayed reset.
		d.setBackoff(agentruntime.Claude, retry)
	}

	if noteWait {
		d.logger.Warn("worker.quota_waiting", slog.String("card", c.ID), slog.Int64("seq", seq), slog.Time("retry_at", retry))
		d.noteBestEffort(ctx, c.ID, quotaWaitNote)
	}

	if freed {
		d.continueAfterQuota(ctx, c, w, pct)
	}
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
// Claude usage is known to be below 100% (pct).
func (d *Dispatcher) continueAfterQuota(ctx context.Context, c bdd.Card, w *worker, pct int) {
	// Re-check right before acting: nil means a user turn already followed
	// the limit, so the session has moved on without us.
	limit := d.activeClaudeUsageLimit(ctx, c.ID)
	if limit == nil {
		return
	}
	if d.now().Sub(limit.Ts) < quotaContinueMinAge {
		return // the usage reading may predate the limit; keep waiting
	}
	d.mu.Lock()
	sent := w.quotaContinueSentFor == limit.Seq
	d.mu.Unlock()
	if sent {
		return
	}

	// Every pass works from a fresh pane sample, not the supervision
	// snapshot: the menu is closed first, and an earlier pass may have
	// closed it without the composer coming back yet.
	pane, err := d.tmux.CapturePane(ctx, d.cfg.Session, w.window, 0)
	if err != nil {
		return
	}
	if tuipending.DetectClaudeQuotaMenu(pane) && !d.dismissQuotaMenu(ctx, w) {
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
	// A last fresh sample right before typing: the composer must be idle and
	// empty, so live human input (a draft, a new prompt) takes precedence.
	if pane, err = d.tmux.CapturePane(ctx, d.cfg.Session, w.window, 0); err != nil || !quotaComposerReady(pane) {
		d.logger.Info("worker.quota_composer_not_ready", slog.String("card", c.ID), slog.Int64("seq", limit.Seq))
		return
	}
	err = d.sendPrompt(ctx, w, strings.TrimSpace(c.Worktree), quotaContinuePrompt)
	if err != nil && errors.Is(err, tmux.ErrPromptNotSubmitted) {
		// Enter was never pressed: nothing reached Claude, retry next pass.
		d.logger.Warn("worker.quota_continue_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}
	// From here the continuation may have reached Claude, even when its
	// verification failed: never send a second one for this limit.
	d.mu.Lock()
	w.quotaContinueSentFor = limit.Seq
	d.mu.Unlock()
	if err != nil {
		d.logger.Warn("worker.quota_continue_unverified", slog.String("card", c.ID), slog.Int64("seq", limit.Seq), slog.Any("err", err))
	} else {
		d.logger.Info("worker.quota_continued", slog.String("card", c.ID), slog.Int64("seq", limit.Seq), slog.Int("usage_pct", pct))
	}
	d.noteBestEffort(ctx, c.ID, quotaContinueNote)
}

// quotaComposerReady reports whether pane shows Claude's composer idle and
// empty with no usage-limit menu over it, so the continuation can be typed.
func quotaComposerReady(pane string) bool {
	if tuipending.DetectClaudeQuotaMenu(pane) || !tuipending.ClaudeComposerIdle(pane) {
		return false
	}
	text, _ := tuipending.ClaudeComposerContent(pane)
	return text == ""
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
		if err == nil && quotaComposerReady(pane) {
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
