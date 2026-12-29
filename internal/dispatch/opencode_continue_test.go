package dispatch

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/gitworktree"

	"github.com/apogeedev/bdd"
)

// fakeTurnFinishEvents is an in-memory TurnFinishStore with the same
// exactly-once claim semantics as the SQLite implementation.
type fakeTurnFinishEvents struct {
	mu            sync.Mutex
	rows          map[string][]conversation.Message // card ID → role rows
	claimed       map[string]bool                   // card ID + "\x00" + source ID
	launched      map[string]bool                   // card ID + "\x00" + source ID
	queryErr      error
	markLaunchErr error
	// afterList, when set, runs right after UnhandledEventsByRole returns
	// its snapshot and before the caller claims anything from it - the
	// window a concurrent claimer races into. Used to simulate another
	// caller winning ClaimHandledEvent on the same triggering event.
	afterList func()
	// afterLatest, when set, runs once, right after LatestEventByRole takes
	// its snapshot. Used to simulate the ingester storing a newer event.
	afterLatest func()
}

func newFakeTurnFinishEvents() *fakeTurnFinishEvents {
	return &fakeTurnFinishEvents{
		rows:     make(map[string][]conversation.Message),
		claimed:  make(map[string]bool),
		launched: make(map[string]bool),
	}
}

func (f *fakeTurnFinishEvents) add(cardID, sourceID, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[cardID] = append(f.rows[cardID], conversation.Message{
		Role:        conversation.RoleTurnFinish,
		SourceID:    sourceID,
		PayloadJSON: `{"type":"turn_finish","reason":"` + reason + `"}`,
	})
}

func (f *fakeTurnFinishEvents) UnhandledEventsByRole(_ context.Context, cardID, role string) ([]conversation.Message, error) {
	f.mu.Lock()
	if f.queryErr != nil {
		f.mu.Unlock()
		return nil, f.queryErr
	}
	var out []conversation.Message
	for i, m := range f.rows[cardID] {
		m.Seq = int64(i + 1)
		if m.Role != role {
			continue
		}
		if !f.claimed[cardID+"\x00"+m.SourceID] {
			out = append(out, m)
		}
	}
	hook := f.afterList
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, nil
}

// LatestEventByRole mirrors the SQLite implementation: it returns the newest
// row of the given role regardless of claim state, plus whether it is
// claimed. Rows are appended in call order by add(), so the newest matching
// row is the last one found scanning the slice.
func (f *fakeTurnFinishEvents) LatestEventByRole(_ context.Context, cardID, role string) (conversation.Message, bool, bool, error) {
	f.mu.Lock()
	hook := f.afterLatest
	f.afterLatest = nil
	defer func() {
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
	}()
	if f.queryErr != nil {
		return conversation.Message{}, false, false, f.queryErr
	}
	rows := f.rows[cardID]
	for i := len(rows) - 1; i >= 0; i-- {
		m := rows[i]
		if m.Role != role {
			continue
		}
		m.Seq = int64(i + 1)
		claimed := f.claimed[cardID+"\x00"+m.SourceID]
		return m, claimed, true, nil
	}
	return conversation.Message{}, false, false, nil
}

func (f *fakeTurnFinishEvents) ClaimHandledEvent(_ context.Context, cardID, sourceID string, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := cardID + "\x00" + sourceID
	if f.claimed[key] {
		return false, nil
	}
	f.claimed[key] = true
	return true, nil
}

func (f *fakeTurnFinishEvents) MarkOpencodeContinueLaunched(_ context.Context, cardID, sourceID string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.markLaunchErr != nil {
		return f.markLaunchErr
	}
	f.launched[cardID+"\x00"+sourceID] = true
	return nil
}

func (f *fakeTurnFinishEvents) OpencodeContinueLaunched(_ context.Context, cardID, sourceID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.launched[cardID+"\x00"+sourceID], nil
}

// fakeOpencodeSessions is an in-memory OpencodeSessionStore.
type fakeOpencodeSessions struct {
	mu          sync.Mutex
	captures    map[string]conversation.OpencodeResolvedCapture // card ID → capture
	transfers   []string                                        // "old->new" pairs, in call order
	transferErr error
}

func newFakeOpencodeSessions() *fakeOpencodeSessions {
	return &fakeOpencodeSessions{captures: make(map[string]conversation.OpencodeResolvedCapture)}
}

func (f *fakeOpencodeSessions) set(cardID string, capture conversation.OpencodeResolvedCapture) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captures[cardID] = capture
}

func (f *fakeOpencodeSessions) LatestResolvedOpencodeCapture(_ context.Context, cardID string) (conversation.OpencodeResolvedCapture, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.captures[cardID]
	return c, ok, nil
}

func (f *fakeOpencodeSessions) TransferOpencodeCapture(_ context.Context, oldWindowID, newWindowID string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.transferErr != nil {
		return f.transferErr
	}
	f.transfers = append(f.transfers, oldWindowID+"->"+newWindowID)
	// Mirror the real store: the capture now lives under newWindowID, so a
	// later lookup (e.g. bindOpencodeContinuationWindow's idempotency check)
	// sees it moved, exactly like conversation.Store.TransferOpencodeCapture.
	for cardID, cap := range f.captures {
		if cap.WindowID == oldWindowID {
			cap.WindowID = newWindowID
			f.captures[cardID] = cap
		}
	}
	return nil
}

// continueHarness wires a harness with fake turn_finish/session stores and
// the two-provider opencode registry, and puts an in_progress opencode card
// in a clean worktree with no live window — the precondition every
// continuation test starts from.
func continueHarness(t *testing.T) (*harness, *fakeTurnFinishEvents, *fakeOpencodeSessions, *bdd.Card) {
	t.Helper()
	turns := newFakeTurnFinishEvents()
	sessions := newFakeOpencodeSessions()
	reg := opencodeRegistry(t)
	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = reg
		cfg.TurnFinishEvents = turns
		cfg.OpencodeSessions = sessions
		cfg.OpencodeReadinessVerifier = func(context.Context, string, string, string, string) (bool, error) {
			return true, nil
		}
	})

	impl := h.newImpl("Flaky opencode work", "role:programmer", "runtime:opencode", "launched-agent:opencode-router")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "opencode-router"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	// Clean worktree (h.git defaults to clean/not-ahead).

	sessions.set(impl.ID, conversation.OpencodeResolvedCapture{
		WindowID:      "@old1",
		SessionID:     "ses_abc",
		DBPath:        "/tmp/opencode.db",
		CorrelationID: "orcha-" + impl.ID + "-corr",
	})

	return h, turns, sessions, impl
}

func TestOpencodeContinueOnNormalStop(t *testing.T) {
	t.Parallel()
	h, turns, sessions, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained", c.Status)
	}
	if c.Assignee != "opencode-router" {
		t.Fatalf("assignee = %q, want retained", c.Assignee)
	}
	if strings.TrimSpace(c.Worktree) == "" {
		t.Fatal("worktree cleared; continuation must keep it")
	}
	for _, n := range h.notesFor(impl.ID) {
		if strings.Contains(n, "orcha:") && strings.Contains(n, "release") {
			t.Fatalf("release note written on a continued card: %q", n)
		}
	}

	win, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("no continuation window spawned")
	}
	if got := h.tmux.cmds[win.ID]; got != agentruntime.Opencode {
		t.Fatalf("spawned runtime = %q, want opencode", got)
	}
	if prompt := h.tmux.kickoffs[impl.ID]; !strings.Contains(prompt, "Continuation attempt: 1") {
		t.Errorf("continuation prompt missing attempt marker:\n%s", prompt)
	}

	if len(sessions.transfers) != 1 || sessions.transfers[0] != "@old1->"+win.ID {
		t.Fatalf("transfers = %v, want [@old1->%s]", sessions.transfers, win.ID)
	}
}

func TestOpencodeContinueOmitsCardNote(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.pass()

	notes := h.notesFor(impl.ID)
	if len(notes) != 0 {
		t.Fatalf("notes = %v, want none written for a continuation", notes)
	}
}

func TestOpencodeContinueIgnoresNonStopReason(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "tool_calls")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusOpen {
		t.Fatalf("status = %s, want released to open (non-stop reason must not continue)", c.Status)
	}
	// The event is still claimed so it is never rescanned.
	if unhandled, _ := turns.UnhandledEventsByRole(h.ctx, impl.ID, conversation.RoleTurnFinish); len(unhandled) != 0 {
		t.Fatalf("unhandled turn_finish events = %v, want the non-stop event claimed", unhandled)
	}
}

// A stop left behind by the card's earlier session, claimed or not, must not
// continue the session of a later launch.
func TestOpencodeContinueIgnoresStopOfAnotherSession(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		h, turns, _, impl := continueHarness(t)
		turns.rows[impl.ID] = []conversation.Message{{
			Role:        conversation.RoleTurnFinish,
			SourceID:    "oc:part:old",
			PayloadJSON: `{"type":"turn_finish","reason":"stop","sessionID":"ses_earlier"}`,
		}}
		if claimed {
			if _, err := turns.ClaimHandledEvent(h.ctx, impl.ID, "oc:part:old", h.d.now()); err != nil {
				t.Fatal(err)
			}
		}
		if _, outcome := h.d.tryContinueOpencode(h.ctx, *impl); outcome != opencodeContinueSkip {
			t.Fatalf("claimed=%v: outcome = %v, want skip", claimed, outcome)
		}

		turns.rows[impl.ID] = append(turns.rows[impl.ID], conversation.Message{
			Role:        conversation.RoleTurnFinish,
			SourceID:    "oc:msg:new:finish",
			PayloadJSON: `{"type":"turn_finish","reason":"stop","sessionID":"ses_abc"}`,
		})
		if _, outcome := h.d.tryContinueOpencode(h.ctx, *impl); outcome != opencodeContinueReady {
			t.Fatalf("claimed=%v: outcome = %v, want ready for the session's own stop", claimed, outcome)
		}
	}
}

// An older stop that is still unhandled must not be acted on once a newer
// finish has been claimed, for example because retiring the older one failed.
func TestOpencodeContinueIgnoresStopOlderThanClaimedFinish(t *testing.T) {
	t.Parallel()
	for _, oldSession := range []string{"ses_legacy", "ses_abc"} {
		h, turns, _, impl := continueHarness(t)
		turns.rows[impl.ID] = []conversation.Message{
			{
				Role:        conversation.RoleTurnFinish,
				SourceID:    "oc:part:old",
				PayloadJSON: `{"type":"turn_finish","reason":"stop","sessionID":"` + oldSession + `"}`,
			},
			{
				Role:        conversation.RoleTurnFinish,
				SourceID:    "oc:msg:new:finish",
				PayloadJSON: `{"type":"turn_finish","reason":"length","sessionID":"ses_abc"}`,
			},
		}
		if _, err := turns.ClaimHandledEvent(h.ctx, impl.ID, "oc:msg:new:finish", h.d.now()); err != nil {
			t.Fatal(err)
		}
		if item, outcome := h.d.tryContinueOpencode(h.ctx, *impl); outcome != opencodeContinueSkip {
			t.Fatalf("old stop of %s: outcome = %v, item = %+v, want skip", oldSession, outcome, item)
		}
		if unhandled, _ := turns.UnhandledEventsByRole(h.ctx, impl.ID, conversation.RoleTurnFinish); len(unhandled) != 0 {
			t.Fatalf("old stop of %s: unhandled = %v, want the old stop retired", oldSession, unhandled)
		}
	}
}

// The ingester can store a newer finish while a pass is deciding on an older
// one. That pass must neither continue nor release the card; the next pass
// decides on the newer finish.
func TestOpencodeContinueDefersToFinishStoredMidPass(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		older, newer string // reasons; an empty older means no finish yet
		olderClaimed bool
		olderSession string
		afterList    bool // store the newer finish after the unhandled read
		wantContinue bool
	}{
		"stop then length":                  {older: "stop", newer: "length"},
		"length then stop":                  {older: "length", newer: "stop", wantContinue: true},
		"stop then length, after list":      {older: "stop", newer: "length", afterList: true},
		"length then stop, after list":      {older: "length", newer: "stop", afterList: true, wantContinue: true},
		"claimed stop then length":          {older: "stop", olderClaimed: true, newer: "length"},
		"claimed length then stop":          {older: "length", olderClaimed: true, newer: "stop", wantContinue: true},
		"earlier session's stop, then stop": {older: "stop", olderSession: "ses_legacy", newer: "stop", wantContinue: true},
		"no finish, then stop":              {newer: "stop", wantContinue: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, turns, _, impl := continueHarness(t)
			if tc.older != "" {
				session := tc.olderSession
				if session == "" {
					session = "ses_abc"
				}
				turns.rows[impl.ID] = []conversation.Message{{
					Role:        conversation.RoleTurnFinish,
					SourceID:    "oc:msg:older:finish",
					PayloadJSON: `{"type":"turn_finish","reason":"` + tc.older + `","sessionID":"` + session + `"}`,
				}}
			}
			if tc.olderClaimed {
				if _, err := turns.ClaimHandledEvent(h.ctx, impl.ID, "oc:msg:older:finish", h.d.now()); err != nil {
					t.Fatal(err)
				}
			}
			store := func() { turns.add(impl.ID, "oc:msg:newer:finish", tc.newer) }
			if tc.afterList {
				turns.afterList = func() {
					turns.afterList = nil
					store()
				}
			} else {
				turns.afterLatest = store
			}

			h.pass()

			c := h.card(impl.ID)
			if c.Status != bdd.StatusInProgress || strings.TrimSpace(c.Worktree) == "" {
				t.Fatalf("status = %s, worktree = %q, want the card kept for the next pass", c.Status, c.Worktree)
			}
			if _, ok := h.tmux.windowNamed(impl.ID); ok {
				t.Fatal("continuation launched from a finish that was no longer the newest")
			}
			if turns.claimed[impl.ID+"\x00oc:msg:newer:finish"] {
				t.Fatal("newer finish claimed by a pass that did not decide on it")
			}

			h.pass()

			_, launched := h.tmux.windowNamed(impl.ID)
			if launched != tc.wantContinue {
				t.Fatalf("second pass: launched = %v, want %v", launched, tc.wantContinue)
			}
			wantStatus := bdd.StatusOpen
			if tc.wantContinue {
				wantStatus = bdd.StatusInProgress
			}
			if c := h.card(impl.ID); c.Status != wantStatus {
				t.Fatalf("second pass: status = %s, want %s", c.Status, wantStatus)
			}
		})
	}
}

// An unhandled error that recovery would only claim, such as one OpenCode
// already retried successfully, must not cost the card its continuation.
func TestOpencodeContinueDespiteHistoryOnlyError(t *testing.T) {
	t.Parallel()
	for name, payload := range map[string]string{
		"superseded": `{"type":"runtime_error","name":"provider.internal","superseded":true}`,
		"aborted":    `{"type":"runtime_error","name":"aborted"}`,
	} {
		h, turns, _, impl := continueHarness(t)
		errs := newFakeRuntimeErrors()
		h.d.cfg.RuntimeErrors = errs
		errs.add(impl.ID, "oc:msg:a1:error", payload)
		turns.add(impl.ID, "oc:msg:a2:finish", "stop")

		h.pass()

		if c := h.card(impl.ID); c.Status != bdd.StatusInProgress {
			t.Fatalf("%s: status = %s, want in_progress retained", name, c.Status)
		}
		if _, ok := h.tmux.windowNamed(impl.ID); !ok {
			t.Fatalf("%s: no continuation window spawned", name)
		}
	}
}

func TestOpencodeContinueNewestReasonWins(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "tool_calls")
	turns.add(impl.ID, "oc:part:step2:", "stop")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress (newest event is a stop)", c.Status)
	}
}

func TestOpencodeContinueEventClaimedExactlyOnce(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.pass() // consumes the event and continues
	h.tmux.killed = nil

	// A second pass with no live window (continuation spawn failed to be
	// tracked as alive in this fake) and no new turn_finish events must not
	// find anything to act on again — the same event never triggers twice.
	if unhandled, _ := turns.UnhandledEventsByRole(h.ctx, impl.ID, conversation.RoleTurnFinish); len(unhandled) != 0 {
		t.Fatalf("unhandled events after first pass = %v, want none", unhandled)
	}
}

func TestOpencodeContinueSkippedWithUnhandledRuntimeError(t *testing.T) {
	t.Parallel()
	turns := newFakeTurnFinishEvents()
	sessions := newFakeOpencodeSessions()
	errs := newFakeRuntimeErrors()
	reg := opencodeRegistry(t)
	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = reg
		cfg.TurnFinishEvents = turns
		cfg.OpencodeSessions = sessions
		cfg.RuntimeErrors = errs
	})

	impl := h.newImpl("Flaky opencode work", "role:programmer", "runtime:opencode", "launched-agent:opencode-router")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "opencode-router"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	sessions.set(impl.ID, conversation.OpencodeResolvedCapture{WindowID: "@old1", SessionID: "ses_abc", CorrelationID: "corr"})
	turns.add(impl.ID, "oc:part:step1:", "stop")
	errs.add(impl.ID, "oc:msgerr:1", rateLimitPayload("60"))

	h.d.Pause()
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusOpen {
		t.Fatalf("status = %s, want released; an unhandled runtime error must take precedence over continuation", c.Status)
	}
}

func TestOpencodeContinueSkippedWithoutResolvedSession(t *testing.T) {
	t.Parallel()
	turns := newFakeTurnFinishEvents()
	sessions := newFakeOpencodeSessions() // no capture registered
	reg := opencodeRegistry(t)
	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = reg
		cfg.TurnFinishEvents = turns
		cfg.OpencodeSessions = sessions
	})

	impl := h.newImpl("Flaky opencode work", "role:programmer", "runtime:opencode", "launched-agent:opencode-router")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "opencode-router"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.d.Pause()
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusOpen {
		t.Fatalf("status = %s, want released exactly as it is today when no session can be read back", c.Status)
	}
}

func TestOpencodeContinueNonOpencodeCardUnaffected(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Claude card, no window")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "claude"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	h.d.Pause()
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusOpen {
		t.Fatalf("status = %s, want released (unaffected by the opencode continuation path)", c.Status)
	}
}

// TestOpencodeContinuePendingDuringCooldownNotReleased covers review point 1
// on orcha-akphzu: a card that stops again while an earlier continuation's
// cooldown is still active must stay in_progress with its worktree intact,
// not be released. The triggering stop event is claimed immediately (there
// is nothing left to rescan), so the fix must remember it is owed and act on
// it purely from that pending state once the cooldown elapses - with no
// fresh turn_finish event to trigger on.
func TestOpencodeContinuePendingDuringCooldownNotReleased(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)

	// Simulate a cooldown already running from an earlier continuation.
	h.d.bumpOpencodeContinueCooldown(impl.ID, h.d.now())

	turns.add(impl.ID, "oc:part:step1:", "stop")
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained while continuation is pending on cooldown", c.Status)
	}
	if c.Assignee != "opencode-router" {
		t.Fatalf("assignee = %q, want retained", c.Assignee)
	}
	if strings.TrimSpace(c.Worktree) == "" {
		t.Fatal("worktree cleared; a pending continuation must keep it")
	}
	for _, n := range h.notesFor(impl.ID) {
		if strings.Contains(n, "orcha:") && strings.Contains(n, "release") {
			t.Fatalf("release note written while a continuation is pending: %q", n)
		}
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("continuation window spawned before its cooldown elapsed")
	}
	// The stop event is durably claimed even though not yet acted on, so a
	// later pass has nothing left to rescan - it must rely on pending state.
	if unhandled, _ := turns.UnhandledEventsByRole(h.ctx, impl.ID, conversation.RoleTurnFinish); len(unhandled) != 0 {
		t.Fatalf("unhandled events = %v, want the pending stop event claimed", unhandled)
	}

	// Once the cooldown elapses, the pending continuation must fire on its
	// own - there is no fresh event left to find it by.
	h.advance(opencodeContinueMaxDelay)
	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after cooldown elapsed = %s, want in_progress", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); !ok {
		t.Fatal("no continuation window spawned once the pending cooldown elapsed")
	}
}

// TestOpencodeContinueLostClaimRaceNotReleased covers review point 2 on
// orcha-akphzu: when another caller has already durably claimed the
// triggering stop event, this caller must not also spawn a continuation
// window, but must also not release the card - the claim owner is
// responsible for acting on it.
func TestOpencodeContinueLostClaimRaceNotReleased(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	// Simulate a concurrent caller winning the claim race on the triggering
	// event in the window between this pass reading it as unhandled and
	// this pass claiming it.
	turns.afterList = func() {
		if _, err := turns.ClaimHandledEvent(h.ctx, impl.ID, "oc:part:step1:", h.d.now()); err != nil {
			t.Fatalf("ClaimHandledEvent: %v", err)
		}
	}

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained when the triggering event was claimed elsewhere", c.Status)
	}
	if strings.TrimSpace(c.Worktree) == "" {
		t.Fatal("worktree cleared on a lost claim race; must not release")
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("continuation window spawned by the caller that lost the claim race")
	}
	for _, n := range h.notesFor(impl.ID) {
		if strings.Contains(n, "orcha:") && strings.Contains(n, "release") {
			t.Fatalf("release note written on a lost claim race: %q", n)
		}
	}
}

func TestOpencodeContinueCooldownGrowsAndCaps(t *testing.T) {
	t.Parallel()
	h, _, _, impl := continueHarness(t)

	now := h.d.now()
	c1, next1 := h.d.bumpOpencodeContinueCooldown(impl.ID, now)
	if c1 != 1 || next1.Sub(now) != opencodeContinueBaseDelay {
		t.Fatalf("attempt 1: count=%d delay=%s, want 1/%s", c1, next1.Sub(now), opencodeContinueBaseDelay)
	}
	c2, next2 := h.d.bumpOpencodeContinueCooldown(impl.ID, now)
	if c2 != 2 || next2.Sub(now) != 2*opencodeContinueBaseDelay {
		t.Fatalf("attempt 2: count=%d delay=%s, want 2/%s", c2, next2.Sub(now), 2*opencodeContinueBaseDelay)
	}
	for i := 0; i < 20; i++ {
		h.d.bumpOpencodeContinueCooldown(impl.ID, now)
	}
	count, next := h.d.bumpOpencodeContinueCooldown(impl.ID, now)
	if delay := next.Sub(now); delay != opencodeContinueMaxDelay {
		t.Fatalf("attempt %d: delay=%s, want capped at %s", count, delay, opencodeContinueMaxDelay)
	}
}

func TestOpencodeContinueCooldownIsPerCard(t *testing.T) {
	t.Parallel()
	h, turns, sessions, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")
	h.pass() // impl continues and its cooldown starts

	other := h.newImpl("Second opencode card", "role:programmer", "runtime:opencode", "launched-agent:opencode-router")
	if _, err := h.store.ClaimCard(h.ctx, other.ID, "opencode-router"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: other.ID, Title: other.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, other.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	sessions.set(other.ID, conversation.OpencodeResolvedCapture{WindowID: "@old2", SessionID: "ses_other", CorrelationID: "corr2"})
	turns.add(other.ID, "oc:part:o1:", "stop")

	h.pass()

	oc := h.card(other.ID)
	if oc.Status != bdd.StatusInProgress {
		t.Fatalf("other card status = %s, want continued despite impl's cooldown", oc.Status)
	}
}

// TestOpencodeContinueDeferredWhenNoFreeSlot covers review point 3 on
// orcha-akphzu: a continuation that is due (event claimed, cooldown elapsed)
// but finds no free concurrency slot must not be treated as spent. Before
// the fix, tryContinueOpencode committed the cooldown bump and cleared the
// pending flag as soon as it decided to act, regardless of whether
// fillSlots ever actually reached startResume - so a full slot table on
// this pass silently dropped the continuation and the next pass, finding no
// unhandled event and no pending flag, released the card exactly like a
// genuine abandonment.
func TestOpencodeContinueDeferredWhenNoFreeSlot(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	h.d.cfg.MaxActive = 0
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained when no slot is free", c.Status)
	}
	if strings.TrimSpace(c.Worktree) == "" {
		t.Fatal("worktree cleared while the continuation was merely deferred by a full slot table")
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("continuation window spawned despite MaxActive leaving no free slot")
	}
	if reason, _, pending, err := h.d.recoverOpencodeContinuePending(h.ctx, impl.ID); err != nil || !pending {
		t.Fatalf("continuation state lost after a pass with no free slot (pending=%v err=%v); must stay pending for the next pass to retry", pending, err)
	} else if reason != "stop" {
		t.Fatalf("pending reason = %q, want %q", reason, "stop")
	}

	// A later pass with a free slot must fire the still-pending continuation
	// without needing a fresh turn_finish event.
	h.d.cfg.MaxActive = 4
	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after a free slot appeared = %s, want in_progress", c.Status)
	}
	win, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("no continuation window spawned once a slot freed up")
	}

	// Once the window is live, reconcileInProgressImpl adopts it and never
	// reaches tryContinueOpencode again - a further pass must not spawn a
	// second window for the same claimed stop event.
	h.pass()
	if again, ok := h.tmux.windowNamed(impl.ID); !ok || again.ID != win.ID {
		t.Fatalf("window after a further pass = %+v (ok=%v), want the same window %q retained", again, ok, win.ID)
	}
}

// TestOpencodeContinueDeferredWhenPaused mirrors
// TestOpencodeContinueDeferredWhenNoFreeSlot for the dispatcher-paused case:
// fillSlots returns before ever looking at acts.resumes when paused, so the
// same early-commit bug would drop the continuation exactly the same way.
func TestOpencodeContinueDeferredWhenPaused(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.d.Pause()
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained while paused", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("continuation window spawned while the dispatcher is paused")
	}
	if _, _, pending, err := h.d.recoverOpencodeContinuePending(h.ctx, impl.ID); err != nil || !pending {
		t.Fatalf("continuation state lost after a paused pass (pending=%v err=%v); must stay pending", pending, err)
	}

	h.d.Resume()
	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after resume = %s, want in_progress", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); !ok {
		t.Fatal("no continuation window spawned once the dispatcher resumed")
	}
}

// TestOpencodeContinueDeferredWhenAgentBackoffActive covers the
// agent-backoff gate startResume applies before spawning: it must defer the
// continuation, not spend it, exactly like a full slot table or a paused
// dispatcher.
func TestOpencodeContinueDeferredWhenAgentBackoffActive(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")
	h.d.setOpencodeBackoff("some-provider", "opencode-router", h.d.now().Add(time.Minute))

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained during agent backoff", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("continuation window spawned despite active agent backoff")
	}
	if _, _, pending, err := h.d.recoverOpencodeContinuePending(h.ctx, impl.ID); err != nil || !pending {
		t.Fatalf("continuation state lost after a pass gated by agent backoff (pending=%v err=%v); must stay pending", pending, err)
	}

	h.advance(2 * time.Minute)
	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after backoff expired = %s, want in_progress", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); !ok {
		t.Fatal("no continuation window spawned once the agent backoff expired")
	}
}

// TestOpencodeContinueTransferFailureNotCommitted covers review point 4 on
// orcha-akphzu: TransferOpencodeCapture is mandatory for a continuation to be
// correctly bound to the resolved session. If it fails, the new window must
// not be adopted, the cooldown/pending state must not be committed as though
// the launch succeeded, and the orphaned window (with its fresh, unbound
// sentinel capture) must be torn down rather than left running unbound.
func TestOpencodeContinueTransferFailureNotCommitted(t *testing.T) {
	t.Parallel()
	h, turns, sessions, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")
	sessions.transferErr = errors.New("boom")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained after a failed transfer", c.Status)
	}
	if strings.TrimSpace(c.Worktree) == "" {
		t.Fatal("worktree cleared after a failed transfer")
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("window left registered as the card's worker after a failed transfer")
	}
	if len(h.tmux.killed) != 1 {
		t.Fatalf("killed windows = %v, want the orphaned window torn down", h.tmux.killed)
	}
	if len(sessions.transfers) != 0 {
		t.Fatalf("transfers = %v, want none recorded on failure", sessions.transfers)
	}
	if _, _, pending, err := h.d.recoverOpencodeContinuePending(h.ctx, impl.ID); err != nil || !pending {
		t.Fatalf("pending state lost after a failed transfer (pending=%v err=%v); must stay pending so the next pass retries", pending, err)
	}

	// The event is already durably claimed, so a later pass with a working
	// transfer must retry purely from pending state, once the cooldown
	// (untouched by the failed attempt) allows it.
	sessions.transferErr = nil
	h.advance(opencodeContinueBaseDelay)
	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after retry = %s, want in_progress", c.Status)
	}
	win, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("no continuation window spawned on retry after the transfer started succeeding")
	}
	if len(sessions.transfers) != 1 || sessions.transfers[0] != "@old1->"+win.ID {
		t.Fatalf("transfers = %v, want [@old1->%s]", sessions.transfers, win.ID)
	}
}

// TestOpencodeContinueMarkLaunchedFailureNotCommitted covers review note 2047
// on orcha-akphzu: MarkOpencodeContinueLaunched is the durable marker that
// lets a later pass or a restart tell "claimed but launch still owed" apart
// from "already launched for this source event" (recoverOpencodeContinuePending
// depends on it). If that write fails after the window and its capture
// transfer already succeeded, treating the launch as committed anyway (as the
// pre-fix code did by only logging the error) would leave a live, correctly
// bound window with no durable record that its source event was spent -  so a
// later pass, once the cooldown allowed it, would launch a second
// continuation from the very same stop event. The fix tears the window down
// and fails the launch instead, exactly like a transfer failure, so the
// continuation stays pending and the next pass retries cleanly.
func TestOpencodeContinueMarkLaunchedFailureNotCommitted(t *testing.T) {
	t.Parallel()
	h, turns, sessions, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")
	turns.markLaunchErr = errors.New("boom")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained after a failed launch marker write", c.Status)
	}
	if strings.TrimSpace(c.Worktree) == "" {
		t.Fatal("worktree cleared after a failed launch marker write")
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("window left registered as the card's worker after a failed launch marker write")
	}
	if len(h.tmux.killed) != 1 {
		t.Fatalf("killed windows = %v, want the orphaned window torn down", h.tmux.killed)
	}
	if len(sessions.transfers) != 1 {
		t.Fatalf("transfers = %v, want the transfer that happened before the failed marker write still recorded", sessions.transfers)
	}
	if _, _, pending, err := h.d.recoverOpencodeContinuePending(h.ctx, impl.ID); err != nil || !pending {
		t.Fatalf("pending state lost after a failed launch marker write (pending=%v err=%v); must stay pending so the next pass retries", pending, err)
	}

	// The event is already durably claimed, so a later pass with a working
	// marker write must retry purely from pending state, once the cooldown
	// (untouched by the failed attempt) allows it, and must not double-launch.
	turns.markLaunchErr = nil
	h.advance(opencodeContinueBaseDelay)
	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after retry = %s, want in_progress", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); !ok {
		t.Fatal("no continuation window spawned on retry after the marker write started succeeding")
	}
	if len(h.tmux.killed) != 1 {
		t.Fatalf("killed windows after retry = %v, want still just the one orphaned window from the failed attempt", h.tmux.killed)
	}
}

// TestOpencodeContinueMarkLaunchedFailurePreservesCapture covers review note
// 2050 on orcha-akphzu: fakeOpencodeSessions is a static card-keyed map that
// ignores TransferOpencodeCapture calls entirely, so
// TestOpencodeContinueMarkLaunchedFailureNotCommitted cannot see what a real
// conversation.Store does. Against the real store, TransferOpencodeCapture
// moves the resolved capture from the old window to the new one in a single
// transaction — deleting the old window's row as part of that move. If
// MarkOpencodeContinueLaunched then fails and the new window is torn down
// with killWindow's normal capture cleanup, that cleanup deletes the ONLY
// remaining copy of the capture (the old one is already gone), and the next
// reconcile pass finds no resolved session at all and releases the card,
// discarding the session and worktree this feature exists to preserve. This
// test wires a real conversation.Store as both OpencodeSessions and
// ConversationStore (so TransferOpencodeCapture and window-kill cleanup
// share the same table) and proves the capture survives a marker-write
// failure, and that a later retry still lands on the same OpenCode session.
func TestOpencodeContinueMarkLaunchedFailurePreservesCapture(t *testing.T) {
	t.Parallel()
	turns := newFakeTurnFinishEvents()
	reg := opencodeRegistry(t)

	root := t.TempDir()
	store, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = reg
		cfg.TurnFinishEvents = turns
		cfg.OpencodeSessions = store
		cfg.ConversationStore = store
		cfg.OpencodeReadinessVerifier = func(context.Context, string, string, string, string) (bool, error) {
			return true, nil
		}
	})

	impl := h.newImpl("Flaky opencode work", "role:programmer", "runtime:opencode", "launched-agent:opencode-router")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "opencode-router"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}

	correlationID := "orcha-" + impl.ID + "-corr"
	if err := store.RegisterCapture(h.ctx, "@old1", impl.ID,
		conversation.OpencodeResolvedSessionPathForCapture("ses_abc", conversation.OpencodeCaptureMeta{
			CorrelationID: correlationID,
			DBPath:        "/tmp/opencode.db",
		})); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	turns.add(impl.ID, "oc:part:step1:", "stop")
	turns.markLaunchErr = errors.New("boom")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained after a failed launch marker write", c.Status)
	}
	cap, ok, err := store.LatestResolvedOpencodeCapture(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("LatestResolvedOpencodeCapture: %v", err)
	}
	if !ok {
		t.Fatal("resolved capture lost after a failed launch marker write; the card can no longer be continued or recovered")
	}
	if cap.SessionID != "ses_abc" {
		t.Fatalf("SessionID = %q, want ses_abc preserved", cap.SessionID)
	}
	if _, _, pending, err := h.d.recoverOpencodeContinuePending(h.ctx, impl.ID); err != nil || !pending {
		t.Fatalf("pending state lost after a failed launch marker write (pending=%v err=%v); must stay pending so the next pass retries", pending, err)
	}

	// A later pass, once the marker write starts succeeding and the cooldown
	// (untouched by the failed attempt) allows it, must retry against the
	// preserved capture and land the continuation on the same session.
	turns.markLaunchErr = nil
	h.advance(opencodeContinueBaseDelay)
	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after retry = %s, want in_progress", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); !ok {
		t.Fatal("no continuation window spawned on retry after the marker write started succeeding")
	}
	cap, ok, err = store.LatestResolvedOpencodeCapture(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("LatestResolvedOpencodeCapture after retry: %v", err)
	}
	if !ok || cap.SessionID != "ses_abc" {
		t.Fatalf("capture after retry = (ok=%v, sessionID=%q), want the same ses_abc session bound", ok, cap.SessionID)
	}
}

// TestOpencodeContinueSurvivesRestart covers review point 5 on orcha-akphzu
// (note 2040): a pending continuation - its triggering stop event durably
// claimed, but not yet launched because its cooldown was still active - must
// not be lost when the daemon restarts. A fresh Dispatcher over the same
// durable stores has no memory of the in-memory cooldown/pending map, but
// must still recover the pending continuation from the claimed event itself
// (TurnFinishStore.LatestEventByRole) rather than falling through to
// releaseAbandoned exactly like the original bug this card fixes.
func TestOpencodeContinueSurvivesRestart(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)

	// An earlier continuation's cooldown is still running when the card
	// stops again: this pass durably claims the new stop event but defers
	// acting on it.
	h.d.bumpOpencodeContinueCooldown(impl.ID, h.d.now())
	turns.add(impl.ID, "oc:part:step1:", "stop")
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status before restart = %s, want in_progress", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("continuation window spawned before its cooldown elapsed")
	}

	// Simulate a daemon restart: a fresh Dispatcher over the same store,
	// tmux and turn_finish/session stores, but with empty in-memory maps of
	// its own (opencodeContinueCooldowns included - restart resetting the
	// cooldown to the initial delay is explicitly acceptable).
	d2, err := New(h.d.cfg, h.store, h.classifier, StaticRoles{{Tag: "programmer"}, {Tag: "qa"}, {Tag: "it"}}, h.tmux, h.worktrees, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	h.d = d2

	h.pass()

	c = h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status after restart = %s, want in_progress retained", c.Status)
	}
	if strings.TrimSpace(c.Worktree) == "" {
		t.Fatal("worktree cleared after restart; the pending continuation must survive it")
	}
	for _, n := range h.notesFor(impl.ID) {
		if strings.Contains(n, "orcha:") && strings.Contains(n, "release") {
			t.Fatalf("release note written after restart: %q", n)
		}
	}
	win, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("no continuation window spawned after restart, even though its cooldown reset to the initial delay")
	}
	if len(turns.rows[impl.ID]) != 1 {
		t.Fatalf("turn_finish rows = %d, want the same single claimed event reused across the restart", len(turns.rows[impl.ID]))
	}
	if got := h.tmux.cmds[win.ID]; got != agentruntime.Opencode {
		t.Fatalf("spawned runtime = %q, want opencode", got)
	}
}

// TestOpencodeContinueLaunchedEventNotReusedAfterWindowLoss covers review
// point 5 on orcha-akphzu (note 2043): the durable pending recovery must
// distinguish "claimed, launch still owed" from "claimed, and its
// continuation was already launched" for the SAME source event. Before the
// fix, recoverOpencodeContinuePending derived pending purely from
// LatestEventByRole's claim bit, which never clears once set - so a
// continuation window that disappears before any newer turn_finish row is
// ingested (an early process/window failure) read back as still-pending and
// triggered a second continuation off the original stop event, violating
// acceptance #4 (the same turn_finish event must never trigger a second
// continuation).
func TestOpencodeContinueLaunchedEventNotReusedAfterWindowLoss(t *testing.T) {
	t.Parallel()
	h, turns, sessions, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.pass() // claims the stop event and launches the first continuation

	win, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("no continuation window spawned on the first pass")
	}
	if err := h.tmux.KillWindow(h.ctx, "", win.ID); err != nil {
		t.Fatalf("KillWindow: %v", err)
	}

	// No new turn_finish event is added: LatestEventByRole still returns the
	// original claimed "stop" event.
	h.advance(opencodeContinueMaxDelay)
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusOpen {
		t.Fatalf("status = %s, want released: the original source event's continuation already launched, so a lost window with no new stop event has nothing recoverable", c.Status)
	}
	if got, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatalf("a second continuation window %+v was spawned from the already-launched source event", got)
	}
	if len(sessions.transfers) != 1 {
		t.Fatalf("transfers = %v, want exactly the one transfer from the first (and only) continuation", sessions.transfers)
	}
}

// TestOpencodeContinueAdoptedWindowStillBoundAndMarked covers review note
// 2053 on orcha-akphzu: a continuation whose SpawnAgent call hits
// tmux.ErrWindowExists must not be accepted as a successful launch just
// because a window with the right name exists. This reproduces the crash the
// review describes at the unit the fix lives in: dispatcher A's SpawnAgent
// call for the continuation window succeeds but A dies before
// TransferOpencodeCapture/MarkOpencodeContinueLaunched ever run (simulated
// here by pre-registering the window exactly as SpawnAgent would have named
// it, without doing any of the binding work), and dispatcher B's
// spawnOpencodeContinuation call for the same card/name gets ErrWindowExists
// back. The fix must still transfer the resolved capture and durably mark
// the source launched before adopting the window - otherwise a later pass,
// or a restart, would see the original claimed stop event as still owed and
// launch a second --session continuation from it, violating acceptance #4.
//
// Calls spawnOpencodeContinuation directly (rather than driving it through a
// full reconcile pass) to isolate spawnOpencodeContinuation's own handling of
// an ErrWindowExists it receives from tmux mid-launch. The restart shape
// where reconcile itself finds the pre-existing window on its very first
// pass - before spawnOpencodeContinuation ever runs - is covered separately
// by TestOpencodeContinueRestartBindsWindowFoundByReconcile below.
func TestOpencodeContinueAdoptedWindowStillBoundAndMarked(t *testing.T) {
	t.Parallel()
	h, turns, sessions, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	// Simulate dispatcher A: it created the window but crashed before
	// transferring the capture or marking the source launched.
	name := "[programmer] " + impl.ID + " " + shortDescription(impl.Title)
	preexisting := h.tmux.addWindow(name)

	c := *h.card(impl.ID)
	item, outcome := h.d.tryContinueOpencode(h.ctx, c)
	if outcome != opencodeContinueReady {
		t.Fatalf("tryContinueOpencode outcome = %v, want ready", outcome)
	}
	agent := h.d.launchedAgentOf(c)
	if agent == nil {
		t.Fatal("agentForRuntime(opencode) = nil")
	}
	prompt, err := BuildOpencodeContinuePrompt("programmer", c.ID, h.d.cfg.WorkspaceDir, item.opencodeAttempt)
	if err != nil {
		t.Fatalf("BuildOpencodeContinuePrompt: %v", err)
	}

	if err := h.d.spawnOpencodeContinuation(h.ctx, c, "programmer", agent, c.Worktree, prompt, item); err != nil {
		t.Fatalf("spawnOpencodeContinuation: %v", err)
	}

	win, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("no window tracked for the card after adopting the pre-existing one")
	}
	if win.ID != preexisting {
		t.Fatalf("window ID = %s, want the pre-existing window %s adopted rather than a duplicate spawned", win.ID, preexisting)
	}
	if len(h.tmux.windows) != 1 {
		t.Fatalf("tmux windows = %d, want exactly the one pre-existing window, no duplicate", len(h.tmux.windows))
	}
	if len(sessions.transfers) != 1 || sessions.transfers[0] != "@old1->"+preexisting {
		t.Fatalf("transfers = %v, want [@old1->%s]: the adopted window must still receive the capture transfer", sessions.transfers, preexisting)
	}
	if !turns.launched[impl.ID+"\x00"+item.opencodeSourceID] {
		t.Fatal("source event not durably marked launched after adopting the pre-existing window")
	}

	// A later attempt off the SAME already-launched source event must not
	// transfer or mark again.
	if err := h.d.bindOpencodeContinuationWindow(h.ctx, impl.ID, preexisting, item, h.d.now()); err != nil {
		t.Fatalf("bindOpencodeContinuationWindow retry: %v", err)
	}
	if len(sessions.transfers) != 1 {
		t.Fatalf("transfers after retry = %v, want still exactly 1 (idempotent re-bind of an already-transferred window)", sessions.transfers)
	}
}

// TestOpencodeContinueRestartBindsWindowFoundByReconcile covers review note
// 2056 on orcha-akphzu: a daemon restart can leave a live continuation window
// that reconcileInProgressImpl's own findWindow finds and hands to the
// generic adopt path BEFORE tryContinueOpencode (and therefore
// spawnOpencodeContinuation / bindOpencodeContinuationWindow) ever runs for
// this process. Reproduced here: dispatcher A's tryContinueOpencode durably
// claims the stop event and decides to launch, its SpawnAgent call for the
// continuation window succeeds, but A crashes before
// TransferOpencodeCapture/MarkOpencodeContinueLaunched run. Dispatcher B
// restarts fresh and its very first reconciliation pass finds that live
// window through the ordinary findWindow/adoptWindow path, not through
// resumeContinue. Without completing the binding there, the resolved capture
// stays on the dead old window, the source event is never durably marked
// launched, and a later pass (finding the window gone) launches a second
// --session continuation from the very same stop event.
func TestOpencodeContinueRestartBindsWindowFoundByReconcile(t *testing.T) {
	t.Parallel()
	h, turns, sessions, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	// Simulate dispatcher A up through the crash: the stop event is durably
	// claimed and a continuation decided, its window is created, but the
	// capture transfer and launched marker never run.
	c := *h.card(impl.ID)
	item, outcome := h.d.tryContinueOpencode(h.ctx, c)
	if outcome != opencodeContinueReady {
		t.Fatalf("tryContinueOpencode outcome = %v, want ready", outcome)
	}
	name := "[programmer] " + impl.ID + " " + shortDescription(impl.Title)
	win := h.tmux.addWindow(name)

	// Dispatcher B restarts fresh over the same stores and reconciles: this
	// is its very first pass for the card, so it finds the live window
	// before any resumeContinue path would run.
	d2, err := New(h.d.cfg, h.store, h.classifier, StaticRoles{{Tag: "programmer"}, {Tag: "qa"}, {Tag: "it"}}, h.tmux, h.worktrees, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	h.d = d2
	h.pass()

	got := h.card(impl.ID)
	if got.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress retained", got.Status)
	}
	if len(sessions.transfers) != 1 || sessions.transfers[0] != "@old1->"+win {
		t.Fatalf("transfers = %v, want [@old1->%s]: reconcile must complete the capture transfer onto the window it found", sessions.transfers, win)
	}
	if !turns.launched[impl.ID+"\x00"+item.opencodeSourceID] {
		t.Fatal("source event not durably marked launched after reconcile adopted the pre-existing window")
	}

	// Losing that window with no new turn_finish event must not re-trigger a
	// continuation from the same already-launched source event.
	if err := h.tmux.KillWindow(h.ctx, "", win); err != nil {
		t.Fatalf("KillWindow: %v", err)
	}
	h.advance(opencodeContinueMaxDelay)
	h.pass()

	got = h.card(impl.ID)
	if got.Status != bdd.StatusOpen {
		t.Fatalf("status = %s, want released: the already-launched source event has nothing left to recover", got.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("a second continuation window was spawned from the already-launched source event")
	}
	if len(sessions.transfers) != 1 {
		t.Fatalf("transfers = %v, want still exactly 1 (no re-transfer for the already-launched source)", sessions.transfers)
	}
}

// A restart that finds a fresh worker next to a claimed, unlaunched stop of the
// card's earlier session must supervise the worker and leave the stop alone. A
// failing marker write must not cost the worker its window.
func TestOpencodeRestartIgnoresPendingStopOfAnotherSession(t *testing.T) {
	t.Parallel()
	for _, markErr := range []error{nil, errors.New("marker write failed")} {
		h, turns, sessions, impl := continueHarness(t)
		turns.rows[impl.ID] = []conversation.Message{{
			Role:        conversation.RoleTurnFinish,
			SourceID:    "oc:part:old",
			PayloadJSON: `{"type":"turn_finish","reason":"stop","sessionID":"ses_legacy"}`,
		}}
		if _, err := turns.ClaimHandledEvent(h.ctx, impl.ID, "oc:part:old", h.d.now()); err != nil {
			t.Fatal(err)
		}
		turns.markLaunchErr = markErr
		win := h.tmux.addWindow("[programmer] " + impl.ID + " " + shortDescription(impl.Title))
		sessions.set(impl.ID, conversation.OpencodeResolvedCapture{WindowID: win, SessionID: "ses_fresh"})

		d2, err := New(h.d.cfg, h.store, h.classifier, StaticRoles{{Tag: "programmer"}, {Tag: "qa"}, {Tag: "it"}}, h.tmux, h.worktrees, nil)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		h.d = d2
		h.pass()

		if got, ok := h.tmux.windowNamed(impl.ID); !ok || got.ID != win {
			t.Fatalf("markErr=%v: window = %+v (found %v), want the fresh worker %s kept", markErr, got, ok, win)
		}
		if h.d.getWorker(impl.ID) == nil {
			t.Fatalf("markErr=%v: fresh worker is not supervised", markErr)
		}
		if len(turns.launched) != 0 || len(sessions.transfers) != 0 {
			t.Fatalf("markErr=%v: launched = %v, transfers = %v, want none", markErr, turns.launched, sessions.transfers)
		}
	}
}

// TestOpencodeContinuePendingIsSupersededByRespawn covers review note 2059
// on orcha-akphzu. A second normal stop can be durably claimed while the
// first continuation's cooldown is still active. If the worktree becomes
// dirty before that second continuation is due, reconciliation correctly
// chooses resumeRespawn. That respawn must terminally consume the pending
// source: once the respawn window later vanishes, the old stop/session must
// not be revived as an OpenCode continuation.
func TestOpencodeContinuePendingIsSupersededByRespawn(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	turns.add(impl.ID, "oc:part:first:", "stop")
	h.pass() // Launch continuation #1 and establish its 30-second cooldown.

	first, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("first continuation window was not spawned")
	}
	if err := h.tmux.KillWindow(h.ctx, "", first.ID); err != nil {
		t.Fatalf("KillWindow(first continuation): %v", err)
	}

	// The second stop is claimed, but must remain pending until cooldown.
	turns.add(impl.ID, "oc:part:second:", "stop")
	h.pass()
	if _, sourceID, pending, err := h.d.recoverOpencodeContinuePending(h.ctx, impl.ID); err != nil || !pending || sourceID != "oc:part:second:" {
		t.Fatalf("second stop pending = (%q, %v, %v), want source oc:part:second: pending", sourceID, pending, err)
	}

	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	h.git.dirty[lease.Path] = true
	h.pass()
	if !turns.launched[impl.ID+"\x00"+"oc:part:second:"] {
		t.Fatal("dirty-worktree respawn did not durably supersede the pending stop source")
	}
	respawn, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("dirty worktree did not respawn")
	}

	// Lose the respawn before it emits a new finish event, then make the
	// worktree clean. The old claimed stop must now be terminally consumed,
	// so the normal abandoned-card release is correct rather than a stale
	// --session continuation.
	if err := h.tmux.KillWindow(h.ctx, "", respawn.ID); err != nil {
		t.Fatalf("KillWindow(respawn): %v", err)
	}
	h.git.dirty[lease.Path] = false
	h.advance(opencodeContinueMaxDelay)
	h.pass()

	if got := h.card(impl.ID).Status; got != bdd.StatusOpen {
		t.Fatalf("status = %s, want open after the respawn vanished with no newer stop", got)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); ok {
		t.Fatal("stale pending stop spawned a continuation after the respawn path")
	}
}

func (h *harness) notesFor(cardID string) []string {
	h.t.Helper()
	notes, err := h.store.Notes(h.ctx, cardID)
	if err != nil {
		h.t.Fatalf("Notes(%s): %v", cardID, err)
	}
	out := make([]string, len(notes))
	for i, n := range notes {
		out[i] = n.Body
	}
	return out
}

// overrideLiveOpencode mimics a dashboard runtime change on a card whose
// window was launched as opencode-router.
func overrideLiveOpencode(t *testing.T, h *harness, id string) {
	t.Helper()
	h.setAgentOverride(id, "claude")
}

func TestOpencodeContinueSurvivesRuntimeOverride(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	overrideLiveOpencode(t, h, impl.ID)
	turns.add(impl.ID, "oc:part:step1:", "stop")

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress || strings.TrimSpace(c.Worktree) == "" {
		t.Fatalf("status %s worktree %q, want the session kept", c.Status, c.Worktree)
	}
	win, ok := h.tmux.windowNamed(impl.ID)
	if !ok {
		t.Fatal("no continuation window spawned")
	}
	if got := h.tmux.cmds[win.ID]; got != agentruntime.Opencode {
		t.Fatalf("spawned runtime = %q, want opencode", got)
	}
	if !hasLabel(c.Labels, "agent:claude") || !hasLabel(c.Labels, "runtime:opencode") {
		t.Fatalf("labels = %v, want the override still pending", c.Labels)
	}
}

func TestOpencodeSupersedeAfterRuntimeOverride(t *testing.T) {
	t.Parallel()
	h, turns, _, impl := continueHarness(t)
	overrideLiveOpencode(t, h, impl.ID)
	turns.add(impl.ID, "oc:part:step1:", "stop")
	if _, err := turns.ClaimHandledEvent(h.ctx, impl.ID, "oc:part:step1:", h.d.now()); err != nil {
		t.Fatal(err)
	}

	if !h.d.supersedePendingOpencodeContinue(h.ctx, *h.card(impl.ID)) {
		t.Fatal("supersede failed")
	}
	if done, _ := turns.OpencodeContinueLaunched(h.ctx, impl.ID, "oc:part:step1:"); !done {
		t.Fatal("owed stop event was not consumed")
	}
}
