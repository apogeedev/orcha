package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
)

// quotedLimitPane is what a Claude worker's pane looks like after it printed
// quota-handling source: both limit phrases, mid-scrollback and at the bottom.
const quotedLimitPane = `⏺ Bash(cat internal/dispatch/rate_limit.go)
  ⎿  if !strings.Contains(normalized, "you've hit your limit") &&
       !strings.Contains(normalized, "/rate-limit-options") {
     ...
⏺ Read the tests.
  ⎿  pane := "You've hit your limit · resets 3pm"
     run /rate-limit-options to see options
`

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// claudeLimitFixture is a supervised Claude worker on a harness backed by a
// real conversation store.
type claudeLimitFixture struct {
	h      *harness
	conv   *conversation.Store
	logs   *syncBuffer
	cardID string
	w      *worker
}

func newClaudeLimitFixture(t *testing.T) *claudeLimitFixture {
	t.Helper()
	conv, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = conv.Close() })
	h := newHarness(t, func(cfg *Config) { cfg.ConversationStore = conv })
	logs := &syncBuffer{}
	h.d.logger = slog.New(slog.NewTextHandler(logs, nil))
	c := h.newImpl("Claude limit", "role:programmer", "runtime:claude")
	if _, err := conv.GetOrCreateConversation(h.ctx, c.ID, c.Title, ""); err != nil {
		t.Fatal(err)
	}
	f := &claudeLimitFixture{h: h, conv: conv, logs: logs, cardID: c.ID}
	f.spawn()
	return f
}

// spawn tracks a fresh Claude worker window for the card.
func (f *claudeLimitFixture) spawn() {
	f.w = &worker{
		cardID: f.cardID,
		window: f.h.tmux.addWindow("[programmer] " + f.cardID),
		agent:  f.h.d.agentForRuntime("claude"),
		kind:   workerImplementer,
	}
	f.h.d.trackWorker(f.w)
	f.h.tmux.panes[f.w.window] = "idle\n"
}

func (f *claudeLimitFixture) supervise() {
	f.supervisedBy(f.h.d)
}

func (f *claudeLimitFixture) supervisedBy(d *Dispatcher) {
	f.h.t.Helper()
	c := f.h.card(f.cardID)
	d.superviseWorker(f.h.ctx, *c, f.w)
}

func (f *claudeLimitFixture) appendRows(events ...conversation.MessageEvent) {
	f.h.t.Helper()
	if err := f.conv.AppendSyntheticMessages(f.h.ctx, f.cardID, events); err != nil {
		f.h.t.Fatal(err)
	}
}

func claudeLimitRow(t *testing.T, message string) conversation.MessageEvent {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"type": "runtime_error", "runtime": "claude", "name": "Turn failed",
		"code": "rate_limit", "statusCode": 429, "message": message,
	})
	if err != nil {
		t.Fatal(err)
	}
	return conversation.MessageEvent{Role: conversation.RoleRuntimeError, PayloadJSON: string(payload), RenderedText: "ERROR[claude rate_limit]"}
}

func row(role, payload string) conversation.MessageEvent {
	return conversation.MessageEvent{Role: role, PayloadJSON: payload, RenderedText: role}
}

func (f *claudeLimitFixture) recycled() bool {
	f.h.tmux.mu.Lock()
	defer f.h.tmux.mu.Unlock()
	for _, k := range f.h.tmux.killed {
		if k == f.w.window {
			return true
		}
	}
	return false
}

func (f *claudeLimitFixture) backoffUntil() time.Time {
	f.h.d.mu.Lock()
	defer f.h.d.mu.Unlock()
	return f.h.d.backoffs[agentruntime.Claude]
}

func (f *claudeLimitFixture) rateLimitedLogs() int {
	return strings.Count(f.logs.String(), "worker.rate_limited")
}

func (f *claudeLimitFixture) assertNotRecycled(t *testing.T, what string) {
	t.Helper()
	if f.recycled() || f.h.d.getWorker(f.cardID) == nil {
		t.Fatalf("%s: worker recycled (killed = %v)", what, f.h.tmux.killed)
	}
	if f.h.d.backoffActive(agentruntime.Claude) {
		t.Fatalf("%s: Claude backoff set", what)
	}
	if n := f.rateLimitedLogs(); n != 0 {
		t.Fatalf("%s: worker.rate_limited logged %d times", what, n)
	}
}

func (f *claudeLimitFixture) assertRecycled(t *testing.T, what string) {
	t.Helper()
	if !f.recycled() || f.h.d.getWorker(f.cardID) != nil {
		t.Fatalf("%s: worker not recycled (killed = %v)", what, f.h.tmux.killed)
	}
	if !f.h.d.backoffActive(agentruntime.Claude) {
		t.Fatalf("%s: no Claude backoff", what)
	}
	if !strings.Contains(f.logs.String(), "worker.rate_limited") {
		t.Fatalf("%s: worker.rate_limited not logged", what)
	}
	if note := f.h.lastNote(f.cardID); !strings.Contains(note, "claude rate limit detected") {
		t.Fatalf("%s: last note = %q", what, note)
	}
}

// Criterion 1: quoted limit text in the pane is not a limit.
func TestClaudePaneLimitTextIgnoredWithStore(t *testing.T) {
	f := newClaudeLimitFixture(t)
	for _, pane := range []string{
		quotedLimitPane,
		quotedLimitPane + strings.Repeat("more output\n", 20),
		"You've hit your limit · resets 3pm (UTC)\n/rate-limit-options\n",
	} {
		f.h.tmux.panes[f.w.window] = pane
		f.supervise()
		f.assertNotRecycled(t, "pane only")
	}

	// A user prompt row is the newest row: still no limit.
	f.appendRows(row("user", `{"type":"user","message":{"role":"user","content":"hello"}}`))
	f.supervise()
	f.assertNotRecycled(t, "user prompt newest")
}

// Criteria 2 and 3 (fallback): a Claude limit row recycles whatever the pane
// shows, with a 30-minute backoff when the message has no reset time.
func TestClaudeUsageLimitRowRecycles(t *testing.T) {
	f := newClaudeLimitFixture(t)
	f.appendRows(row("user", `{"type":"user","message":{"role":"user","content":"hello"}}`), claudeLimitRow(t, "You've hit your limit"))
	f.h.tmux.panes[f.w.window] = "plain output, nothing about limits\n"
	detected := f.h.d.now()

	f.supervise()
	f.assertRecycled(t, "limit row")
	if got, want := f.backoffUntil(), detected.Add(defaultClaudeRateLimitFallback); !got.Equal(want) {
		t.Fatalf("backoff until = %s, want %s", got, want)
	}
}

// Criterion 3: the reset time in the row message sets the backoff.
func TestClaudeUsageLimitRowResetTime(t *testing.T) {
	f := newClaudeLimitFixture(t)
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata: %v", err)
	}
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, loc)
	f.h.nowMu.Lock()
	*f.h.now = now
	f.h.nowMu.Unlock()
	f.appendRows(claudeLimitRow(t, "You've hit your limit · resets 3:30pm (America/New_York)"))

	f.supervise()
	f.assertRecycled(t, "limit row with reset")
	if got, want := f.backoffUntil(), time.Date(2026, 3, 10, 15, 30, 0, 0, loc); !got.Equal(want) {
		t.Fatalf("backoff until = %s, want %s", got, want)
	}
}

// Criterion 4: one limit row recycles at most once, across passes, a fresh
// worker on the same card, and a new Dispatcher over the same store.
func TestClaudeUsageLimitRowRecyclesOnce(t *testing.T) {
	f := newClaudeLimitFixture(t)
	f.appendRows(claudeLimitRow(t, "You've hit your limit"))
	f.supervise()
	f.assertRecycled(t, "first pass")

	// Backoff expires; the card is resumed in a new window before the new
	// session writes anything.
	f.h.advance(2 * defaultClaudeRateLimitFallback)
	f.logs = &syncBuffer{}
	f.h.d.logger = slog.New(slog.NewTextHandler(f.logs, nil))
	f.spawn()
	f.supervise()
	f.supervise()
	f.assertNotRecycled(t, "fresh worker, same row")

	// Daemon restart: a new Dispatcher over the same store.
	d2, err := New(f.h.d.cfg, f.h.store, f.h.classifier, StaticRoles{{Tag: "programmer"}}, f.h.tmux, f.h.worktrees, slog.New(slog.NewTextHandler(f.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	d2.trackWorker(f.w)
	f.supervisedBy(d2)
	if f.recycled() || d2.getWorker(f.cardID) == nil || d2.backoffActive(agentruntime.Claude) || f.rateLimitedLogs() != 0 {
		t.Fatal("restarted dispatcher recycled on an already handled limit row")
	}

	// A second, newer limit is a new failure and does recycle.
	f.appendRows(row("user", `{"type":"user","message":{"role":"user","content":"continue"}}`), claudeLimitRow(t, "You've hit your limit"))
	f.supervise()
	f.assertRecycled(t, "new limit row")
}

// Criterion 5: newer conversation rows mean the limit is over.
func TestClaudeUsageLimitRowSupersededByNewerRows(t *testing.T) {
	for _, newer := range []conversation.MessageEvent{
		row("assistant", `{}`),
		row("tool_call", `{}`),
		row("tool_result", `{}`),
		row("user", `{"type":"user","message":{"role":"user","content":"try again"}}`),
	} {
		t.Run(newer.Role, func(t *testing.T) {
			f := newClaudeLimitFixture(t)
			f.appendRows(claudeLimitRow(t, "You've hit your limit"), newer)
			f.h.tmux.panes[f.w.window] = "You've hit your limit\n/rate-limit-options\n"
			f.supervise()
			f.assertNotRecycled(t, "superseded limit")
		})
	}
}

// failingUsageLimits makes ActiveUsageLimit fail.
type failingUsageLimits struct{}

func (failingUsageLimits) ActiveUsageLimit(context.Context, string) (*conversation.UsageLimit, error) {
	return nil, errors.New("db locked")
}

func (failingUsageLimits) ClaimHandledEvent(context.Context, string, string, time.Time) (bool, error) {
	return false, errors.New("unexpected claim")
}

// A failed query is no limit for this pass, and the pane is not consulted.
func TestClaudeUsageLimitQueryErrorDoesNotFallBackToPane(t *testing.T) {
	h := newHarness(t, func(cfg *Config) { cfg.UsageLimits = failingUsageLimits{} })
	w, supervise := inputWatch(t, h, "claude")
	h.tmux.panes[w.window] = "You've hit your limit\n"
	supervise()
	if len(h.tmux.killed) != 0 || h.d.backoffActive(agentruntime.Claude) {
		t.Fatalf("query error: killed = %v, backoff = %v", h.tmux.killed, h.d.backoffActive(agentruntime.Claude))
	}
}

// Criterion 7: without a store, supervision uses the bottom-anchored matcher.
func TestClaudeSupervisionWithoutStoreUsesBottomAnchoredPane(t *testing.T) {
	h := newHarness(t, nil)
	w, supervise := inputWatch(t, h, "claude")
	h.tmux.panes[w.window] = quotedLimitPane + strings.Repeat("later output\n", claudePaneLimitTailLines)
	supervise()
	if len(h.tmux.killed) != 0 || h.d.backoffActive(agentruntime.Claude) {
		t.Fatalf("scrolled-off phrase: killed = %v, backoff = %v", h.tmux.killed, h.d.backoffActive(agentruntime.Claude))
	}

	h.tmux.panes[w.window] = strings.Repeat("earlier output\n", 30) + "You've hit your limit · resets 3pm (UTC)\n\n  /rate-limit-options\n\n"
	supervise()
	if len(h.tmux.killed) != 1 || !h.d.backoffActive(agentruntime.Claude) {
		t.Fatalf("live dialog: killed = %v, backoff = %v", h.tmux.killed, h.d.backoffActive(agentruntime.Claude))
	}
}

// Criteria 6 and 7: the pane matcher counts only the trailing non-blank lines.
func TestDetectClaudeRateLimitBottomAnchored(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	filler := func(n int) string { return strings.Repeat("output line\n\n", n) }
	for _, tc := range []struct {
		name string
		pane string
		want bool
	}{
		{"dialog at bottom", filler(30) + "You've hit your limit · resets 3pm (UTC)\n", true},
		{"options at bottom", filler(30) + "/rate-limit-options\n\n\n", true},
		{"bare phrase at bottom", filler(30) + "You hit your limit\n", true},
		{"phrase within tail", "You've hit your limit\n" + filler(claudePaneLimitTailLines-1), true},
		{"phrase just above tail", "You've hit your limit\n" + filler(claudePaneLimitTailLines), false},
		{"options scrolled off", "/rate-limit-options\n" + filler(claudePaneLimitTailLines+5), false},
		{"promo banner", filler(3) + "If you hit your limit, run /upgrade\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := detectRuntimeRateLimit(agentcfg.FamilyClaude, tc.pane, now)
			if got != tc.want {
				t.Fatalf("detected = %v, want %v", got, tc.want)
			}
		})
	}
}

// Criterion 6: at bootstrap, a phrase followed by more than the tail of
// output is not a limit, so the spawn is not treated as rate limited.
func TestBootstrapIgnoresScrolledOffLimitPhrase(t *testing.T) {
	h := newHarness(t, nil)
	h.tmux.onSpawn = func(string) {
		for id := range h.tmux.windows {
			h.tmux.panes[id] = "You've hit your limit\n" + strings.Repeat("replayed line\n", claudePaneLimitTailLines+1) + claudeReadyPane
		}
	}
	impl := h.newImpl("Resumed with old scrollback")
	h.pass()
	if h.d.backoffActive(agentruntime.Claude) {
		t.Fatal("scrolled-off limit phrase at bootstrap set a Claude backoff")
	}
	if h.d.getWorker(impl.ID) == nil {
		t.Fatal("worker not tracked after a ready bootstrap")
	}
}

// A time-only reset ("resets 3:30pm") is resolved against the transcript
// event time, not the supervision clock. A row ingested or polled after the
// advertised reset must not turn into a next-day backoff.
func TestClaudeUsageLimitRowResetResolvedFromEventTime(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata: %v", err)
	}
	const msg = "You've hit your limit · resets 3:30pm (America/New_York)"
	cases := []struct {
		name      string
		eventAt   time.Time
		now       time.Time
		wantUntil time.Time // zero: no backoff left in force
	}{
		{
			name:    "delayed past the reset",
			eventAt: time.Date(2026, 3, 10, 15, 29, 55, 0, loc),
			now:     time.Date(2026, 3, 10, 15, 30, 1, 0, loc),
		},
		{
			name:      "delayed, reset still ahead",
			eventAt:   time.Date(2026, 3, 10, 15, 20, 0, 0, loc),
			now:       time.Date(2026, 3, 10, 15, 25, 0, 0, loc),
			wantUntil: time.Date(2026, 3, 10, 15, 30, 0, 0, loc),
		},
		{
			name:      "genuine overnight reset",
			eventAt:   time.Date(2026, 3, 10, 23, 50, 0, 0, loc),
			now:       time.Date(2026, 3, 10, 23, 55, 0, 0, loc),
			wantUntil: time.Date(2026, 3, 11, 15, 30, 0, 0, loc),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeLimitFixture(t)
			f.h.nowMu.Lock()
			*f.h.now = tc.now
			f.h.nowMu.Unlock()
			ev := claudeLimitRow(t, msg)
			ev.Ts = tc.eventAt
			f.appendRows(ev)

			f.supervise()
			if !f.recycled() || f.h.d.getWorker(f.cardID) != nil {
				t.Fatalf("worker not recycled (killed = %v)", f.h.tmux.killed)
			}
			if f.rateLimitedLogs() != 1 {
				t.Fatalf("worker.rate_limited logged %d times, want 1", f.rateLimitedLogs())
			}
			got := f.backoffUntil()
			if tc.wantUntil.IsZero() {
				if got.After(tc.now) {
					t.Fatalf("backoff until = %s, want none after %s", got, tc.now)
				}
				if f.h.d.backoffActive(agentruntime.Claude) {
					t.Fatal("Claude backoff still active for an expired reset")
				}
				return
			}
			if !got.Equal(tc.wantUntil) {
				t.Fatalf("backoff until = %s, want %s", got, tc.wantUntil)
			}
		})
	}
}

func TestClaudeRateLimitStatusObservedAt(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata: %v", err)
	}
	const msg = "You've hit your limit · resets 3:30pm (America/New_York)"
	now := time.Date(2026, 3, 10, 15, 30, 1, 0, loc)

	// Pane path: observed now, so 3:30pm has passed and means tomorrow.
	if got, want := claudeRateLimitStatus(msg, now, now).NextRetry, time.Date(2026, 3, 11, 15, 30, 0, 0, loc); !got.Equal(want) {
		t.Fatalf("pane NextRetry = %s, want %s", got, want)
	}
	// Row observed just before the reset: expired, retry immediately.
	st := claudeRateLimitStatus(msg, time.Date(2026, 3, 10, 15, 29, 55, 0, loc), now)
	if !st.NextRetry.Equal(now) || !st.ResetAt.Equal(time.Date(2026, 3, 10, 15, 30, 0, 0, loc)) {
		t.Fatalf("row status = %+v, want reset 15:30 and NextRetry now", st)
	}
	// A zero or future observation time falls back to now.
	for _, obs := range []time.Time{{}, now.Add(time.Hour)} {
		if got, want := claudeRateLimitStatus(msg, obs, now).NextRetry, time.Date(2026, 3, 11, 15, 30, 0, 0, loc); !got.Equal(want) {
			t.Fatalf("observedAt %v: NextRetry = %s, want %s", obs, got, want)
		}
	}
}
