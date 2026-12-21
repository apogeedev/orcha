package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/tmux"
)

// claudeQuotaMenuPane is Claude's /rate-limit-options menu at the bottom of a
// pane, with the limit message above it.
const claudeQuotaMenuPane = "⏺ Working on the change.\n" +
	"  ⎿  You've hit your limit · resets 3pm (America/New_York)\n" +
	"     /rate-limit-options\n" +
	"\n" +
	" What do you want to do?\n" +
	"\n" +
	" ❯ 1. Stop and wait for limit to reset\n" +
	"   2. Wait here, then continue automatically at 3pm\n" +
	"   3. Add funds to continue with usage credits\n" +
	"   4. Upgrade your plan\n" +
	"\n" +
	" Enter to confirm · Esc to cancel\n"

type fakeUsageLimits struct {
	mu    sync.Mutex
	limit *conversation.UsageLimit
	calls int
}

func (f *fakeUsageLimits) ActiveUsageLimit(context.Context, string) (*conversation.UsageLimit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.limit == nil {
		return nil, nil
	}
	l := *f.limit
	return &l, nil
}

func (f *fakeUsageLimits) set(l *conversation.UsageLimit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limit = l
}

type quotaHarness struct {
	*harness
	w         *worker
	supervise func()
	usage     *fakeUsage
	limits    *fakeUsageLimits
	worktree  string // card worktree passed to supervision (verified sends need one)
}

func newQuotaHarness(t *testing.T, usage *fakeUsage, withUsage bool) *quotaHarness {
	t.Helper()
	limits := &fakeUsageLimits{}
	h := newHarness(t, func(c *Config) {
		c.StuckThreshold = 10 * time.Minute
		c.ReadyPollInterval = time.Millisecond
		c.UsageLimits = limits
		if withUsage {
			c.Usage = usage
		}
	})
	c := h.newImpl("waits on quota", "role:programmer", "runtime:claude")
	w := &worker{
		cardID: c.ID,
		window: h.tmux.addWindow("[programmer] " + c.ID),
		agent:  h.d.agentForRuntime("claude"),
		kind:   workerImplementer,
	}
	h.d.trackWorker(w)
	q := &quotaHarness{harness: h, w: w, usage: usage, limits: limits}
	q.supervise = func() {
		card := *c
		card.Worktree = q.worktree
		h.d.superviseWorker(h.ctx, card, w)
	}
	return q
}

func (q *quotaHarness) setPane(pane string) {
	q.tmux.mu.Lock()
	defer q.tmux.mu.Unlock()
	q.tmux.panes[q.w.window] = pane
}

func (q *quotaHarness) sent() (keys, prompts []string) {
	q.tmux.mu.Lock()
	defer q.tmux.mu.Unlock()
	return append([]string(nil), q.tmux.keys[q.w.window]...), append([]string(nil), q.tmux.prompts[q.w.window]...)
}

func (q *quotaHarness) notesContaining(sub string) int {
	q.t.Helper()
	notes, err := q.store.Notes(q.ctx, q.w.cardID)
	if err != nil {
		q.t.Fatal(err)
	}
	n := 0
	for _, note := range notes {
		if strings.Contains(note.Body, sub) {
			n++
		}
	}
	return n
}

// waitManyPasses runs supervision passes across more than StuckThreshold.
func (q *quotaHarness) waitManyPasses() {
	for range 5 {
		q.supervise()
		q.advance(4 * time.Minute)
	}
	q.supervise()
}

func (q *quotaHarness) assertKept(t *testing.T) {
	t.Helper()
	q.tmux.mu.Lock()
	killed := append([]string(nil), q.tmux.killed...)
	q.tmux.mu.Unlock()
	if len(killed) != 0 {
		t.Fatalf("killed windows = %v, want none", killed)
	}
	if q.d.getWorker(q.w.cardID) != q.w {
		t.Fatal("worker was removed")
	}
}

func claudeLimit(seq int64) *conversation.UsageLimit {
	return &conversation.UsageLimit{Seq: seq, Provider: "claude", Message: "You've hit your limit"}
}

func TestQuotaWaitKeepsWindowAtFullUsage(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(100), true)
	q.setPane(claudeQuotaMenuPane)
	q.limits.set(claudeLimit(7))

	q.waitManyPasses()

	q.assertKept(t)
	if keys, prompts := q.sent(); len(keys) != 0 || len(prompts) != 0 {
		t.Fatalf("sent keys = %v, prompts = %v, want none", keys, prompts)
	}
	if n := q.notesContaining("waiting for quota"); n != 1 {
		t.Fatalf("wait notes = %d, want 1", n)
	}
	if n := q.notesContaining("orcha-watchdog"); n != 0 {
		t.Fatalf("watchdog notes = %d, want 0", n)
	}
	if !q.d.backoffActive(agentruntime.Claude) {
		t.Fatal("Claude backoff not set while quota-waiting")
	}
}

func TestQuotaWaitContinuesOnceWhenUsageFrees(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(100), true)
	q.setPane(claudeQuotaMenuPane)
	q.limits.set(claudeLimit(7))
	q.tmux.onKey = func(window, key string) {
		if key == "Escape" {
			q.tmux.panes[window] = claudeReadyPane
		}
	}

	q.supervise()
	q.supervise()
	q.usage.set(agentcfg.FamilyClaude, 99)
	q.supervise()

	keys, prompts := q.sent()
	if len(keys) != 1 || keys[0] != "Escape" {
		t.Fatalf("keys = %v, want one Escape", keys)
	}
	if len(prompts) != 1 || prompts[0] != "go on" {
		t.Fatalf("prompts = %v, want one \"go on\"", prompts)
	}
	if n := q.notesContaining("sent continuation"); n != 1 {
		t.Fatalf("continuation notes = %d, want 1", n)
	}

	// The same limit is still reported until the sent turn is ingested.
	q.waitManyPasses()
	// Then the conversation moves on.
	q.limits.set(nil)
	q.waitManyPasses()

	keys, prompts = q.sent()
	if len(keys) != 1 || len(prompts) != 1 {
		t.Fatalf("after continuation: keys = %v, prompts = %v, want one each", keys, prompts)
	}
	if n := q.notesContaining("waiting for quota"); n != 1 {
		t.Fatalf("wait notes = %d, want 1", n)
	}
}

func TestQuotaWaitNoMenuSendsNoEscape(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(99), true)
	q.setPane(claudeReadyPane)
	q.limits.set(claudeLimit(3))

	q.supervise()
	q.supervise()

	keys, prompts := q.sent()
	if len(keys) != 0 || len(prompts) != 1 || prompts[0] != "go on" {
		t.Fatalf("keys = %v, prompts = %v, want no keys and one \"go on\"", keys, prompts)
	}
	q.assertKept(t)
}

func TestQuotaWaitMenuStuckSendsNothing(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(99), true)
	q.setPane(claudeQuotaMenuPane) // Escape never clears it
	q.limits.set(claudeLimit(3))

	q.supervise()

	if _, prompts := q.sent(); len(prompts) != 0 {
		t.Fatalf("prompts = %v, want none while the menu is open", prompts)
	}
	q.assertKept(t)
}

func TestQuotaWaitLimitGoneBeforeActing(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(99), true)
	q.setPane(claudeQuotaMenuPane)

	q.waitManyPasses()

	q.assertKept(t)
	if keys, prompts := q.sent(); len(keys) != 0 || len(prompts) != 0 {
		t.Fatalf("sent keys = %v, prompts = %v, want none", keys, prompts)
	}
}

func TestQuotaWaitUnknownUsage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usage     *fakeUsage
		withUsage bool
	}{
		{"fetch failure", &fakeUsage{pct: map[agentcfg.Family]int{}}, true},
		{"no usage source", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newQuotaHarness(t, tc.usage, tc.withUsage)
			q.setPane(claudeQuotaMenuPane)
			q.limits.set(claudeLimit(5))

			q.waitManyPasses()

			q.assertKept(t)
			if keys, prompts := q.sent(); len(keys) != 0 || len(prompts) != 0 {
				t.Fatalf("sent keys = %v, prompts = %v, want none", keys, prompts)
			}
		})
	}
}

// A genuine permission prompt outranks rate-limit scrollback and an active
// limit record: the existing early return applies (no kill, no send).
func TestQuotaWaitPermissionPromptWins(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(99), true)
	q.setPane("  ⎿  You've hit your limit · resets 3pm\n     /rate-limit-options\n" +
		"Do you want to proceed?\n❯ 1. Yes\n  2. No\n")
	q.limits.set(claudeLimit(9))

	q.waitManyPasses()

	q.assertKept(t)
	if keys, prompts := q.sent(); len(keys) != 0 || len(prompts) != 0 {
		t.Fatalf("sent keys = %v, prompts = %v, want none", keys, prompts)
	}
	if n := q.notesContaining("waiting for quota"); n != 0 {
		t.Fatalf("wait notes = %d, want 0", n)
	}
}

// A limit record from another provider never makes a Claude worker wait.
func TestQuotaWaitIgnoresOtherProvider(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(99), true)
	q.limits.set(&conversation.UsageLimit{Seq: 1, Provider: "codex"})
	q.supervise()
	if n := q.notesContaining("waiting for quota"); n != 0 {
		t.Fatalf("wait notes = %d, want 0", n)
	}
}

// quotaMenuPaneResetting is the quota menu with a dated reset at resetAt.
func quotaMenuPaneResetting(resetAt time.Time) string {
	reset := resetAt.UTC().Format("Jan 2 at 3:04pm") + " (UTC)"
	return strings.Replace(claudeQuotaMenuPane, "resets 3pm (America/New_York)", "resets "+reset, 1)
}

func (q *quotaHarness) claudeBackoff() time.Time {
	q.d.mu.Lock()
	defer q.d.mu.Unlock()
	return q.d.backoffs[agentruntime.Claude]
}

// The displayed reset is resolved once per wait. Crossing it with the same
// limit Seq must not re-parse the yearless reset into next year, before or
// after the continuation.
func TestQuotaWaitBackoffNotRearmedAcrossReset(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(100), true)
	start := q.d.now()
	resetAt := start.Add(2 * time.Minute)
	q.setPane(quotaMenuPaneResetting(resetAt))
	q.limits.set(claudeLimit(11))
	q.tmux.onKey = func(window, key string) {
		if key == "Escape" {
			q.tmux.panes[window] = claudeReadyPane
		}
	}

	q.supervise()
	if got := q.claudeBackoff(); got.After(resetAt) || !got.After(start) {
		t.Fatalf("backoff = %v, want the displayed reset (<= %v)", got, resetAt)
	}

	q.advance(3 * time.Minute) // past the displayed reset, same Seq
	crossed := q.d.now()
	q.supervise()
	// Still at 100%: the wait keeps a bounded fallback backoff, never the
	// displayed reset rolled into next year.
	if got, max := q.claudeBackoff(), crossed.Add(defaultClaudeRateLimitFallback); got.After(max) {
		t.Fatalf("backoff = %v after crossing the reset, want <= %v", got, max)
	}
	q.usage.set(agentcfg.FamilyClaude, 99)
	q.supervise()
	if _, prompts := q.sent(); len(prompts) != 1 {
		t.Fatalf("prompts = %v, want one continuation", prompts)
	}
	continuedBackoff := q.claudeBackoff()
	// The sent turn is not ingested yet: the same Seq is still active, and
	// usage reads unknown again. The continued limit never rearms backoff.
	q.setPane(quotaMenuPaneResetting(resetAt))
	q.usage.set(agentcfg.FamilyClaude, 100)
	q.waitManyPasses()

	if got := q.claudeBackoff(); !got.Equal(continuedBackoff) {
		t.Fatalf("backoff = %v after continuation, want unchanged %v", got, continuedBackoff)
	}
}

// A wait that outlives its fallback deadline while usage stays unknown keeps
// a bounded backoff, so fresh launches still follow the fallback chain.
func TestQuotaWaitUnknownUsageKeepsBackoff(t *testing.T) {
	q := newQuotaHarness(t, &fakeUsage{pct: map[agentcfg.Family]int{}}, true)
	q.setPane(claudeReadyPane) // limit record only, no reset text
	q.limits.set(claudeLimit(16))

	q.supervise()
	if !q.d.backoffActive(agentruntime.Claude) {
		t.Fatal("Claude backoff not set when the wait began")
	}
	q.advance(defaultClaudeRateLimitFallback + time.Minute)
	if q.d.backoffActive(agentruntime.Claude) {
		t.Fatal("precondition: the first backoff should have expired")
	}
	q.supervise()
	if !q.d.backoffActive(agentruntime.Claude) {
		t.Fatal("Claude backoff inactive while the wait persists with unknown usage")
	}
	if got, max := q.claudeBackoff(), q.d.now().Add(defaultClaudeRateLimitFallback); got.After(max) {
		t.Fatalf("backoff = %v, want bounded by %v", got, max)
	}
	q.assertKept(t)
	if _, prompts := q.sent(); len(prompts) != 0 {
		t.Fatalf("prompts = %v, want none while usage is unknown", prompts)
	}
}

// Escape can close the menu before the composer is back. Later passes must
// keep waiting for an idle composer instead of typing into the bare pane.
func TestQuotaWaitMenuGoneComposerNotReady(t *testing.T) {
	const unready = "⏺ Working on the change.\n  ⎿  You've hit your limit\n"
	q := newQuotaHarness(t, claudeAt(99), true)
	q.setPane(claudeQuotaMenuPane)
	q.limits.set(claudeLimit(17))
	q.tmux.onKey = func(window, key string) {
		if key == "Escape" {
			q.tmux.panes[window] = unready
		}
	}

	q.supervise() // Escape, then times out waiting for the composer
	q.supervise()
	q.supervise()
	if keys, prompts := q.sent(); len(keys) != 1 || len(prompts) != 0 {
		t.Fatalf("keys = %v, prompts = %v, want one Escape and no prompt", keys, prompts)
	}

	// A human starts typing once the composer shows: their draft wins.
	q.setPane("Claude Code v2.0\n❯ fix the test first")
	q.supervise()
	if _, prompts := q.sent(); len(prompts) != 0 {
		t.Fatalf("prompts = %v, want none over a human draft", prompts)
	}

	q.setPane(claudeReadyPane)
	q.supervise()
	q.supervise()
	if keys, prompts := q.sent(); len(keys) != 1 || len(prompts) != 1 || prompts[0] != "go on" {
		t.Fatalf("keys = %v, prompts = %v, want one Escape and one \"go on\"", keys, prompts)
	}
}

// A verified send that pressed Enter but then failed verification may have
// reached Claude: the same Seq never gets a second continuation. A failure
// before Enter is retried on a later pass.
func TestQuotaWaitVerifiedSendErrors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		wantAttempts int
	}{
		{"failed after submission", errors.New("tmux: prompt: claude did not record a user turn"), 1},
		{"failed before submission", fmt.Errorf("%w: send-keys failed", tmux.ErrPromptNotSubmitted), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newQuotaHarness(t, claudeAt(99), true)
			q.d.cfg.SendVerifiedPrompts = true
			q.worktree = t.TempDir()
			q.setPane(claudeReadyPane)
			q.limits.set(claudeLimit(18))
			attempts := 0
			q.tmux.onVerifiedSend = func() error {
				attempts++
				if attempts == 1 {
					return tc.err
				}
				return nil
			}

			q.supervise()
			q.supervise()
			q.supervise()

			if attempts != tc.wantAttempts {
				t.Fatalf("send attempts = %d, want %d", attempts, tc.wantAttempts)
			}
			// Either way Claude got exactly one submitted "go on".
			if _, prompts := q.sent(); len(prompts) != 1 || prompts[0] != "go on" {
				t.Fatalf("submitted prompts = %v, want one \"go on\"", prompts)
			}
			q.assertKept(t)
		})
	}
}

// A wait first seen after its displayed reset passed never takes a reset
// rolled into next year: it falls back to the default delay.
func TestQuotaWaitStaleResetFallsBack(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(100), true)
	now := q.d.now()
	q.setPane(quotaMenuPaneResetting(now.Add(-5 * time.Minute)))
	q.limits.set(claudeLimit(12))

	q.supervise()

	if got, max := q.claudeBackoff(), now.Add(defaultClaudeRateLimitFallback); got.After(max) {
		t.Fatalf("backoff = %v, want <= %v", got, max)
	}
}

// A human turn can clear the limit while Escape is closing the menu. The
// daemon re-reads the limit right before sending and sends nothing.
func TestQuotaWaitLimitClearedWhileDismissingMenu(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(99), true)
	q.setPane(claudeQuotaMenuPane)
	q.limits.set(claudeLimit(13))
	q.tmux.onKey = func(window, key string) {
		if key == "Escape" {
			q.tmux.panes[window] = claudeReadyPane
			q.limits.set(nil) // the user's own turn landed meanwhile
		}
	}

	q.supervise()
	q.assertKept(t)
	// Further passes (no longer a quota wait) still never send.
	q.supervise()
	q.supervise()

	keys, prompts := q.sent()
	if len(keys) != 1 || keys[0] != "Escape" {
		t.Fatalf("keys = %v, want one Escape", keys)
	}
	if len(prompts) != 0 {
		t.Fatalf("prompts = %v, want none after the limit cleared", prompts)
	}
	if n := q.notesContaining("sent continuation"); n != 0 {
		t.Fatalf("continuation notes = %d, want 0", n)
	}
}

// A different limit replacing the one being waited on is a new wait.
func TestQuotaWaitReplacedLimitSwitchesSeq(t *testing.T) {
	q := newQuotaHarness(t, claudeAt(99), true)
	q.setPane(claudeQuotaMenuPane)
	q.limits.set(claudeLimit(14))
	q.tmux.onKey = func(window, key string) {
		if key == "Escape" {
			q.tmux.panes[window] = claudeReadyPane
			q.limits.set(claudeLimit(15)) // a newer limit superseded it
		}
	}

	q.supervise()

	if _, prompts := q.sent(); len(prompts) != 0 {
		t.Fatalf("prompts = %v, want none when the Seq changed under us", prompts)
	}
}

// Usage is cached, so right after a limit it can still read below 100%. The
// continuation waits until the limit is quotaContinueMinAge old.
func TestQuotaWaitHoldsContinuationForFreshLimit(t *testing.T) {
	for _, pane := range []string{claudeReadyPane, claudeQuotaMenuPane} {
		q := newQuotaHarness(t, claudeAt(99), true)
		q.setPane(pane)
		q.tmux.onKey = func(window, key string) {
			if key == "Escape" {
				q.tmux.panes[window] = claudeReadyPane
			}
		}
		limit := claudeLimit(21)
		limit.Ts = q.d.now()
		q.limits.set(limit)

		q.supervise()
		q.advance(quotaContinueMinAge - time.Second)
		q.supervise()
		if keys, prompts := q.sent(); len(keys) != 0 || len(prompts) != 0 {
			t.Fatalf("sent keys = %v, prompts = %v for a fresh limit, want none", keys, prompts)
		}
		if n := q.notesContaining("waiting for quota"); n != 1 || !q.w.quotaWaiting {
			t.Fatalf("wait notes = %d, waiting = %v, want one and true", n, q.w.quotaWaiting)
		}
		q.assertKept(t)

		q.advance(time.Second)
		q.supervise()
		q.supervise()
		if _, prompts := q.sent(); len(prompts) != 1 || prompts[0] != "go on" {
			t.Fatalf("prompts = %v, want one \"go on\"", prompts)
		}
	}
}

// A wrap-up turn goes through the real store: no limit while Claude is still
// working, a quota wait past the watchdog threshold once the turn finished,
// one continuation when usage frees up, and none after Claude resumed itself.
func TestQuotaWaitWrapUpTurn(t *testing.T) {
	const (
		prompt   = `{"type":"user","message":{"role":"user","content":"hello"}}`
		toolCall = `{"type":"assistant","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]}}`
		endTurn  = `{"type":"assistant","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Stopping here."}]}}`
		auto     = `{"type":"user","isMeta":true,"origin":{"kind":"auto-continuation"},"message":{"role":"user","content":"Continue the task."}}`
		wrapUp   = `{"type":"runtime_error","runtime":"claude","name":"Usage limit reached","code":"usage_limit_wrap_up","message":"wrap up"}`
	)
	for _, resumed := range []bool{false, true} {
		usage := claudeAt(99)
		f := newClaudeLimitFixture(t)
		f.h.d.cfg.Usage = usage
		f.h.tmux.panes[f.w.window] = claudeReadyPane
		prompts := func() int {
			f.h.tmux.mu.Lock()
			defer f.h.tmux.mu.Unlock()
			return len(f.h.tmux.prompts[f.w.window])
		}

		limit := row(conversation.RoleRuntimeError, wrapUp)
		limit.Ts = f.h.d.now().Add(-time.Hour)
		f.appendRows(row("user", prompt), limit, row("tool_call", toolCall))
		f.supervise()
		f.assertNotRecycled(t, "still wrapping up")
		if n := prompts(); n != 0 {
			t.Fatalf("prompts while wrapping up = %d, want 0", n)
		}

		usage.set(agentcfg.FamilyClaude, 100)
		f.appendRows(row("tool_result", `{}`), row("assistant", endTurn))
		for range 5 {
			f.supervise()
			f.h.advance(4 * time.Minute)
		}
		f.assertWaiting(t, "wrapped up")
		if n := prompts(); n != 0 {
			t.Fatalf("prompts at full usage = %d, want 0", n)
		}

		want := 1
		if resumed {
			f.appendRows(row("user", auto))
			want = 0
		}
		usage.set(agentcfg.FamilyClaude, 99)
		f.supervise()
		f.supervise()
		if n := prompts(); n != want {
			t.Fatalf("resumed %v: prompts = %d, want %d", resumed, n, want)
		}
	}
}
