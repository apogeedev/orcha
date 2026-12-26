package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"orcha/internal/gitworktree"

	"github.com/apogeedev/bdd"
)

func TestWatchdogRecycleAllowance(t *testing.T) {
	for _, scenario := range []string{"unchanged HEAD", "new commit", "rate limit", "unreadable HEAD", "submission"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, func(c *Config) { c.StuckThreshold = time.Minute })
			impl := h.newImpl("Idle implementation", "role:programmer", "agent:codex")
			h.pass()
			before := h.card(impl.ID)
			lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID})
			h.git.ahead[lease.Branch] = 1
			head := strings.Repeat("a", 40)
			headReadable := true
			h.d.gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
				if strings.Join(args, " ") == "rev-parse --verify HEAD" {
					if dir != before.Worktree {
						t.Errorf("HEAD read in %q, want worktree %q", dir, before.Worktree)
					}
					if !headReadable {
						return "", errors.New("HEAD unavailable")
					}
					return head + "\n", nil
				}
				return h.git.run(ctx, dir, args...)
			}

			const idlePane = "idle pane content"
			idle := func() string {
				t.Helper()
				h.pass() // spawn a replacement if needed
				w := h.d.getWorker(impl.ID)
				if w == nil {
					t.Fatal("expected a live implementer")
				}
				h.tmux.panes[w.window] = idlePane
				h.pass() // establish idle clock
				h.advance(h.d.cfg.StuckThreshold)
				h.pass()
				return w.window
			}
			recycle := func() {
				t.Helper()
				kills := len(h.tmux.killed)
				window := idle()
				if len(h.tmux.killed) != kills+1 || h.tmux.killed[kills] != window {
					t.Fatalf("expected idle window %s to be recycled, kills = %v", window, h.tmux.killed)
				}
				if c := h.card(impl.ID); hasLabel(c.Labels, humanLabel) {
					t.Fatalf("card escalated early: %s", h.lastNote(impl.ID))
				}
			}

			for range 4 {
				recycle()
			}
			if scenario != "rate limit" {
				recycle()
			}
			switch scenario {
			case "unchanged HEAD":
				h.git.dirty[before.Worktree] = true
			case "new commit":
				head = strings.Repeat("b", 40)
				h.git.ahead[lease.Branch]++
				for range 5 {
					recycle()
				}
			case "rate limit":
				h.pass()
				w := h.d.getWorker(impl.ID)
				h.tmux.panes[w.window] = "■ You’ve hit your usage limit.\n\n› "
				h.pass()
				if h.d.getWorker(impl.ID) != nil || len(h.tmux.killed) != 5 ||
					hasLabel(h.card(impl.ID).Labels, humanLabel) ||
					!strings.Contains(h.lastNote(impl.ID), "codex rate limit detected") {
					t.Fatalf("expected a rate-limit recycle, kills = %v, note = %q", h.tmux.killed, h.lastNote(impl.ID))
				}
				h.advance(time.Hour)
				recycle()
			case "unreadable HEAD":
				headReadable = false
				recycle()
				headReadable = true
			case "submission":
				status := bdd.StatusAwaitingReview
				if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Status: &status, Actor: before.Assignee}); err != nil {
					t.Fatal(err)
				}
				h.pass()
				if _, ok := h.d.watchdogRecycles[impl.ID]; ok {
					t.Fatal("submission retained the watchdog count")
				}
				return
			}

			kills := len(h.tmux.killed)
			window := idle()
			h.pass() // reconcile the parked worker
			got := h.card(impl.ID)
			if !hasLabel(got.Labels, humanLabel) || got.Status != bdd.StatusInProgress || got.Assignee != before.Assignee || got.Worktree != before.Worktree {
				t.Fatalf("expected the card to stay claimed and parked in its worktree, got %+v", got)
			}
			if live, ok := h.tmux.windowNamed(impl.ID); !ok || live.ID != window || len(h.tmux.killed) != kills || h.tmux.windowCount() != 1 {
				t.Fatalf("expected only the parked window %s, kills = %v", window, h.tmux.killed)
			}
			note := h.lastNote(impl.ID)
			for _, phrase := range []string{"5 idle recycles", "without a new commit or a submission", "window is still open", "remove the human label"} {
				if !strings.Contains(note, phrase) {
					t.Errorf("escalation note %q is missing %q", note, phrase)
				}
			}
			if strings.Contains(note, idlePane) || strings.Contains(note, before.Worktree) {
				t.Errorf("escalation note exposed pane content or worktree path: %q", note)
			}

			unparkAfterDecision(t, h, impl.ID)
			if len(h.tmux.killed) != kills+1 || h.tmux.killed[kills] != window {
				t.Fatalf("expected un-park to recycle window %s, kills = %v", window, h.tmux.killed)
			}
			for range 5 {
				recycle()
			}
		})
	}
}
