package dispatch

import (
	"strings"
	"testing"

	"orcha/internal/gitworktree"

	"github.com/apogeedev/bdd"
)

// exitWorkerAtStartup makes every spawned window vanish before bootstrap can
// see it, like a launcher that dies immediately. onSpawn runs under tmux.mu.
func (h *harness) exitWorkerAtStartup(spawns *int) {
	h.tmux.onSpawn = func(string) {
		*spawns++
		clear(h.tmux.windows)
	}
}

// killWindows simulates workers exiting after they passed readiness.
func (h *harness) killWindows() {
	h.tmux.mu.Lock()
	defer h.tmux.mu.Unlock()
	clear(h.tmux.windows)
}

// loseWorkers runs n dispatch cycles whose worker passes readiness and then
// vanishes, including the pass that reconciles each loss.
func (h *harness) loseWorkers(id string, n int) {
	h.t.Helper()
	for range n {
		h.pass() // dispatch
		if _, ok := h.tmux.windowNamed(id); !ok {
			h.t.Fatal("no worker window before the cap")
		}
		h.killWindows()
		h.pass() // reconcile the loss
	}
}

func (h *harness) assertEscalated(id string) {
	h.t.Helper()
	c := h.card(id)
	if !hasLabel(c.Labels, humanLabel) || c.Status != bdd.StatusOpen || c.Assignee != "" {
		h.t.Fatalf("status=%s assignee=%q labels=%v, want released with human label", c.Status, c.Assignee, c.Labels)
	}
}

func TestBootstrapFailureEscalatesAfterCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	spawns := 0
	h.exitWorkerAtStartup(&spawns)
	impl := h.newImpl("Broken launcher")

	for range 10 {
		h.pass()
	}

	if spawns != DefaultMaxOpFailures {
		t.Fatalf("spawns = %d, want %d", spawns, DefaultMaxOpFailures)
	}
	h.assertEscalated(impl.ID)
}

func TestEarlyWindowDisappearanceEscalatesAfterCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Exits after readiness")

	h.loseWorkers(impl.ID, DefaultMaxOpFailures)
	h.pass()
	h.pass()

	h.assertEscalated(impl.ID)
	if n := h.tmux.windowCount(); n != 0 {
		t.Fatalf("windows = %d, want no redispatch", n)
	}
}

func TestProgressResetsWorkerExitCount(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Transient failure")

	h.loseWorkers(impl.ID, DefaultMaxOpFailures-1)
	h.pass() // dispatch
	path := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID}).Path
	h.git.dirty[path] = true
	h.killWindows()
	h.pass() // dirty worktree: respawned, not released
	if got := h.tmux.kickoffs[impl.ID]; !strings.Contains(got, "resuming") {
		t.Fatalf("dirty worktree was not resumed: %q", got)
	}
	h.git.dirty[path] = false
	h.killWindows()
	h.pass() // release: first loss after the progress
	h.loseWorkers(impl.ID, DefaultMaxOpFailures-2)

	if c := h.card(impl.ID); hasLabel(c.Labels, humanLabel) {
		t.Fatalf("escalated despite progress: %v", c.Labels)
	}
}

func TestRateLimitedBootstrapDoesNotCountAsWorkerExit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.tmux.onSpawn = func(string) {
		for id := range h.tmux.windows {
			// Older output above; the live dialog sits at the bottom.
			h.tmux.panes[id] = strings.Repeat("earlier output\n", 30) + "You've hit your limit · resets 3pm (UTC)\n\n  /rate-limit-options\n"
		}
	}
	impl := h.newImpl("Rate limited")

	for range DefaultMaxOpFailures + 2 {
		h.pass()
		h.advance(2 * defaultClaudeRateLimitFallback)
	}

	if c := h.card(impl.ID); hasLabel(c.Labels, humanLabel) {
		t.Fatalf("rate limit escalated: %v", c.Labels)
	}
}

func TestReviewerExitsEscalateAfterCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Reviewer cannot start")
	h.pass()
	h.submitImpl(impl)
	for range 2 * DefaultMaxOpFailures {
		h.pass()
		h.killWindows()
	}
	h.pass()

	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("reviews = %d, want 1", len(reviews))
	}
	h.assertEscalated(reviews[0].ID)
}
