package dispatch

import (
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/bdd"
)

const parkingThreshold = 10 * time.Minute

func parkForDecision(t *testing.T, h *harness, id string) {
	t.Helper()
	if _, err := h.store.HumanCard(h.ctx, id, "test", "needs a decision"); err != nil {
		t.Fatal(err)
	}
	h.pass()
}

func unparkAfterDecision(t *testing.T, h *harness, id string) {
	t.Helper()
	if _, err := h.store.AddNote(h.ctx, id, "proceed with the proposed option"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.RemoveLabel(h.ctx, id, humanLabel); err != nil {
		t.Fatal(err)
	}
	h.pass()
}

func TestParkedWorkerAdoptedAndResumedAfterRestart(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.StuckThreshold = parkingThreshold })
	impl := h.newImpl("Needs a decision")
	h.pass()
	h.pass() // establish the idle clock before parking
	before := h.card(impl.ID)
	window := h.d.getWorker(impl.ID).window
	h.git.dirty[before.Worktree] = true

	parkForDecision(t, h, impl.ID)
	assertParked := func() {
		t.Helper()
		got := h.card(impl.ID)
		if got.Status != bdd.StatusInProgress || got.Assignee != before.Assignee || got.Worktree != before.Worktree {
			t.Fatalf("parking changed status, assignee or worktree: %+v", got)
		}
		if w := h.d.getWorker(impl.ID); w == nil || w.window != window {
			t.Fatalf("parked window %s was lost: %+v", window, w)
		}
		if len(h.tmux.killed) != 0 || h.d.ActiveCount() != 0 || h.lastNote(impl.ID) != "needs a decision" {
			t.Fatalf("parked worker: kills=%v active=%d last note=%q", h.tmux.killed, h.d.ActiveCount(), h.lastNote(impl.ID))
		}
	}
	h.advance(2 * parkingThreshold)
	h.pass()
	assertParked()

	var err error
	h.d, err = New(h.d.cfg, h.store, h.classifier, StaticRoles{{Tag: "programmer"}}, h.tmux, h.worktrees, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.advance(2 * parkingThreshold)
	h.tmux.panes[window] = "settled after parking"
	h.pass()
	assertParked()

	unparkAfterDecision(t, h, impl.ID)
	if len(h.tmux.killed) != 1 || h.tmux.killed[0] != window {
		t.Fatalf("unchanged parked pane should recycle immediately: kills=%v", h.tmux.killed)
	}
	if !h.d.exitExcused[impl.ID] {
		t.Fatal("deliberate recycle did not excuse the worker exit")
	}
	h.pass()
	got := h.card(impl.ID)
	if got.Status != bdd.StatusInProgress || got.Worktree != before.Worktree || got.Assignee != before.Assignee {
		t.Fatalf("respawn changed status, assignee or worktree: %+v", got)
	}
	if w := h.d.getWorker(impl.ID); w == nil || w.window == window || h.tmux.cwds[impl.ID] != before.Worktree {
		t.Fatalf("expected a new window in the original worktree: %+v", w)
	}
	if h.d.opFailures[impl.ID+"/"+workerExitOp] != 0 || h.lastNote(impl.ID) != "proceed with the proposed option" {
		t.Fatalf("recycle counted as an exit or wrote a note: %q", h.lastNote(impl.ID))
	}
}

func TestChangedParkedWorkerRestartsIdleClockAboveCap(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		c.MaxActive = 1
		c.StuckThreshold = parkingThreshold
	})
	impl := h.newImpl("Needs a decision")
	h.pass()
	window := h.d.getWorker(impl.ID).window
	parkForDecision(t, h, impl.ID)
	h.advance(2 * parkingThreshold)

	other := h.newImpl("Can proceed")
	h.pass()
	if h.card(other.ID).Status != bdd.StatusInProgress || h.d.ActiveCount() != 1 {
		t.Fatal("parked worker did not free a slot")
	}
	h.tmux.panes[window] = "human answered in the window"
	unparkAfterDecision(t, h, impl.ID)
	if len(h.tmux.killed) != 0 || h.d.ActiveCount() != 2 {
		t.Fatalf("unparking above cap: kills=%v active=%d", h.tmux.killed, h.d.ActiveCount())
	}

	h.advance(parkingThreshold - time.Minute)
	h.pass()
	if len(h.tmux.killed) != 0 {
		t.Fatalf("recycled before full idle threshold: %v", h.tmux.killed)
	}
	h.tmux.panes[h.d.getWorker(other.ID).window] = "still working"
	h.advance(time.Minute)
	h.pass()
	if len(h.tmux.killed) != 1 || h.tmux.killed[0] != window || !strings.Contains(h.lastNote(impl.ID), "no pane activity") {
		t.Fatalf("watchdog did not recycle the unparked worker at the new threshold: kills=%v note=%q", h.tmux.killed, h.lastNote(impl.ID))
	}
}

func TestUnparkingRespectsWorkerWaits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		visible func(*testing.T, *harness) string
	}{
		{"input dialog", func(t *testing.T, _ *harness) string { return askUserQuestionPane(t) }},
		{"Claude quota wait", func(_ *testing.T, h *harness) string {
			return quotaMenuPaneResetting(h.d.now().Add(time.Hour))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(c *Config) { c.StuckThreshold = parkingThreshold })
			impl := h.newImpl("Needs a decision")
			h.pass()
			window := h.d.getWorker(impl.ID).window
			h.tmux.visible[window] = tc.visible(t, h)
			parkForDecision(t, h, impl.ID)
			h.advance(2 * parkingThreshold)
			unparkAfterDecision(t, h, impl.ID)
			if len(h.tmux.killed) != 0 || h.d.ActiveCount() != 1 {
				t.Fatalf("unparking during wait: kills=%v active=%d", h.tmux.killed, h.d.ActiveCount())
			}
			delete(h.tmux.visible, window)
			h.pass()
			if len(h.tmux.killed) != 0 {
				t.Fatalf("old parked sample caused recycle after wait cleared: %v", h.tmux.killed)
			}
		})
	}
}

func TestParkedReviewConsumesVerdict(t *testing.T) {
	h := newHarness(t, nil)
	impl := h.newImpl("Needs review")
	h.pass()
	h.submitImpl(impl)
	h.pass()
	review := h.reviewCardsFor(impl.ID)[0]
	parkForDecision(t, h, review.ID)
	if h.d.ActiveCount() != 0 || h.tmux.windowCount() != 1 {
		t.Fatal("parked reviewer should keep its window and free its slot")
	}
	if _, err := h.store.AddLabel(h.ctx, review.ID, verdictChangesNeededLabel); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if got := h.card(review.ID).Status; got != bdd.StatusClosed {
		t.Fatalf("review status = %s, want closed after verdict", got)
	}
}
