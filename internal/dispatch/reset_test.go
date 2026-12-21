package dispatch

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/tmux"

	"github.com/apogeedev/bdd"
)

func (h *harness) requestReset(id string) (tmux.Window, string) {
	h.t.Helper()
	win, ok := h.tmux.windowNamed(id)
	if !ok {
		h.t.Fatalf("no window for %s", id)
	}
	target := h.d.AgentResetTargets(h.ctx)[win.Instance]
	if target == "" {
		h.t.Fatalf("no reset target for %s", id)
	}
	if err := h.d.RequestAgentReset(h.ctx, id, target); err != nil {
		h.t.Fatal(err)
	}
	return win, target
}

func (h *harness) restartDispatcher() {
	h.t.Helper()
	d := h.d
	var err error
	h.d, err = New(d.cfg, d.store, d.classifier, d.discoverer, d.tmux, d.worktrees, d.logger)
	if err != nil {
		h.t.Fatal(err)
	}
}

func TestAgentResetRetriesAndPreservesWorktree(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		name := "clean"
		if dirty {
			name = "dirty"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, func(cfg *Config) { cfg.MaxActive = 1 })
			id := h.newImpl("Reset implementation").ID
			h.pass()
			before := h.card(id)
			file := filepath.Join(before.Worktree, "fixture.txt")
			if err := os.WriteFile(file, []byte("preserved"), 0600); err != nil {
				t.Fatal(err)
			}
			h.git.dirty[before.Worktree] = dirty
			old, target := h.requestReset(id)
			if err := h.d.RequestAgentReset(h.ctx, id, target); !errors.Is(err, ErrResetConflict) {
				t.Fatalf("duplicate reset = %v", err)
			}
			if len(h.d.AgentResetTargets(h.ctx)) != 0 {
				t.Fatal("pending reset was advertised")
			}
			h.restartDispatcher()
			h.tmux.resetCloseErr = errors.New("tmux temporarily unavailable")
			h.pass()
			if current, ok := h.tmux.windowNamed(id); !ok || current.ID != old.ID || h.d.ActiveCount() != 1 {
				t.Fatalf("failed close lost the original window or slot: %+v", current)
			}
			h.tmux.resetCloseErr = nil
			h.pass()
			if _, ok := h.tmux.windowNamed(id); ok {
				t.Fatal("original window survived retry")
			}
			if keys := h.tmux.keys[old.ID]; len(keys) != 2 || keys[0] != "Escape" {
				t.Fatalf("interrupts sent = %v", keys)
			}
			h.restartDispatcher()
			h.pass()
			replacement, ok := h.tmux.windowNamed(id)
			if !ok || replacement.ID == old.ID {
				t.Fatalf("no fresh replacement: %+v", replacement)
			}
			after := h.card(id)
			if after.Status != bdd.StatusInProgress || before.Assignee != after.Assignee ||
				before.Worktree != after.Worktree || !before.StartedAt.Equal(*after.StartedAt) ||
				h.tmux.cwds[id] != before.Worktree || len(h.worktrees.cleaned) != 0 {
				t.Fatalf("claim or workspace changed: before %+v, after %+v", before, after)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != "preserved" {
				t.Fatalf("worktree file = %q, %v", got, err)
			}
			if err := h.d.RequestAgentReset(h.ctx, id, target); !errors.Is(err, ErrResetConflict) {
				t.Fatalf("stale reset = %v", err)
			}
			h.pass()
			if h.tmux.windowCount() != 1 || len(h.tmux.killed) != 1 || len(h.d.resets) != 0 ||
				h.d.opFailures[id+"/"+workerExitOp] != 0 {
				t.Fatal("reset repeated or counted as a worker exit")
			}
		})
	}
}

func TestAgentResetReevaluatesUsageAndUsesCurrentRuntime(t *testing.T) {
	t.Run("quota wait and fallback", func(t *testing.T) {
		usage := claudeAt(0)
		h := fallbackHarness(t, fallbackRegistry(t, nil), usage)
		id := h.newImpl("Wait for quota").ID
		h.pass()
		w := h.d.getWorker(id)
		usage.set(agentcfg.FamilyClaude, 100)
		h.tmux.visible[w.window] = quotaMenuPaneResetting(h.d.now().Add(time.Hour))
		h.pass()
		if !w.quotaWaiting {
			t.Fatal("quota wait did not start")
		}
		h.requestReset(id)
		h.pass()
		h.pass()
		if got := h.workerAgent(id); got != "codex-test" {
			t.Fatalf("replacement agent = %s", got)
		}
		wantLabels(t, h, id, "runtime:codex", "launched-fallback-for:claude", "fallback-agent:codex-test", "launched-agent:codex-test", "model:test-model")
	})

	t.Run("backoff and a runtime edit while queued", func(t *testing.T) {
		usage := claudeAt(0)
		h := fallbackHarness(t, fallbackRegistry(t, nil), usage)
		id := h.newImpl("Switch runtime").ID
		h.pass()
		h.requestReset(id)
		h.pass()
		h.setAgentOverride(id, "codex-test")
		h.d.setBackoff(agentruntime.Codex, h.d.now().Add(time.Hour))
		h.pass()
		if h.tmux.windowCount() != 0 || h.d.resets[id].Instance == "" {
			t.Fatal("reset did not wait for the saved runtime's backoff")
		}
		h.advance(2 * time.Hour)
		h.pass()
		if got := h.workerAgent(id); got != "codex-test" {
			t.Fatalf("replacement agent = %s", got)
		}
		wantLabels(t, h, id, "runtime:codex", "agent:codex-test", "launched-agent:codex-test", "model:test-model")
	})
}

func TestAgentResetReviewerAndLifecycle(t *testing.T) {
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(0))
	impl := h.submitImpl(h.newImpl("Submitted implementation"))
	h.pass()
	review := h.reviewCardsFor(impl.ID)[0]
	old, _ := h.requestReset(review.ID)
	h.setAgentOverride(review.ID, "codex-rev")
	h.pass()
	h.pass()
	if win, ok := h.tmux.windowNamed(review.ID); !ok || win.ID == old.ID || h.workerAgent(review.ID) != "codex-rev" {
		t.Fatalf("review override was not applied on the same review card: %+v", win)
	}
	if cards := h.reviewCardsFor(impl.ID); len(cards) != 1 || verdictOf(cards[0]) != "" {
		t.Fatalf("review lifecycle changed: %+v", cards)
	}

	win, target := h.requestReset(review.ID)
	if _, err := h.store.AddLabel(h.ctx, review.ID, verdictApprovedLabel); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if len(h.tmux.keys[win.ID]) != 0 || len(h.d.resets) != 0 || h.card(review.ID).Status != bdd.StatusClosed {
		t.Fatal("reset took precedence over a review verdict")
	}
	if err := h.d.RequestAgentReset(h.ctx, review.ID, target); !errors.Is(err, ErrResetConflict) {
		t.Fatalf("closed reviewer reset = %v", err)
	}
}

func TestAgentResetUsesRegistryLoadedAfterRestart(t *testing.T) {
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(0))
	id := h.newImpl("Use updated configuration").ID
	h.pass()
	h.requestReset(id)
	h.d.cfg.Registry = fallbackRegistry(t, func(agents map[string]*agentcfg.Agent) {
		agents["claude"].Model = "new-model"
	})
	h.restartDispatcher()
	h.pass()
	h.pass()
	wantLabels(t, h, id, "runtime:claude", "launched-agent:claude", "model:new-model")
	if got := h.d.getWorker(id).agent.Model; got != "new-model" {
		t.Fatalf("replacement model = %s", got)
	}
}

func TestAgentResetRecoversExistingReplacement(t *testing.T) {
	h := newHarness(t, nil)
	id := h.newImpl("Recover reset").ID
	h.pass()
	original, _ := h.requestReset(id)
	pending := h.d.resets[id]
	h.pass()
	h.pass()
	replacement, _ := h.tmux.windowNamed(id)
	// Simulate a crash after spawn and before persisting retirement.
	if err := h.d.changeAgentReset(id, &pending); err != nil {
		t.Fatal(err)
	}
	h.restartDispatcher()
	h.pass()
	if current, ok := h.tmux.windowNamed(id); !ok || current.ID != replacement.ID || current.ID == original.ID || len(h.d.resets) != 0 {
		t.Fatalf("recovery touched the replacement: %+v", current)
	}
}

func TestAgentResetRetiresOpenCodeContinuation(t *testing.T) {
	events := newFakeTurnFinishEvents()
	h := newHarness(t, func(cfg *Config) {
		cfg.TurnFinishEvents = events
	})
	id := h.newImpl("Fresh OpenCode session", "role:programmer", "agent:opencode").ID
	h.pass()
	events.add(id, "previous-stop", "stop")
	h.requestReset(id)
	h.pass()
	h.pass()
	if launched, err := events.OpencodeContinueLaunched(h.ctx, id, "previous-stop"); err != nil || !launched {
		t.Fatalf("old stop is still eligible for continuation: %v, %v", launched, err)
	}
}

func TestAgentResetChecksPauseAndLetsHumanEscalationWin(t *testing.T) {
	h := newHarness(t, nil)
	id := h.newImpl("Escalated after a reset").ID
	h.pass()
	win, ok := h.tmux.windowNamed(id)
	if !ok {
		t.Fatal("missing original window")
	}
	target := h.d.AgentResetTargets(h.ctx)[win.Instance]
	h.d.Pause()
	if got := h.d.AgentResetTargets(h.ctx); len(got) != 0 {
		t.Fatalf("paused reset targets = %v", got)
	}
	if err := h.d.RequestAgentReset(h.ctx, id, target); !errors.Is(err, ErrResetConflict) {
		t.Fatalf("paused reset request = %v", err)
	}
	h.d.Resume()
	h.requestReset(id)
	h.pass()
	if _, err := h.store.HumanCard(h.ctx, id, "test", "human decision needed"); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if h.tmux.windowCount() != 0 || len(h.d.resets) != 0 || len(h.worktrees.cleaned) != 0 {
		t.Fatal("reset launched or cleaned the worktree after escalation")
	}
}

func TestAgentResetCancelsStalledBootstrap(t *testing.T) {
	h := newHarness(t, func(cfg *Config) { cfg.ReadyTimeout = time.Hour })
	id := h.newImpl("Reset a stalled startup").ID
	h.tmux.onSpawn = func(string) { h.tmux.panes["@1"] = "starting" }
	if err := h.d.Reconcile(h.ctx); err != nil {
		t.Fatal(err)
	}
	old, _ := h.requestReset(id)
	h.pass()
	if win, ok := h.tmux.windowNamed(id); !ok || win.ID != old.ID {
		t.Fatal("bootstrap reclaimed the targeted window instead of yielding to reset")
	}
	h.tmux.onSpawn = nil
	h.pass()
	h.pass()
	if win, ok := h.tmux.windowNamed(id); !ok || win.ID == old.ID {
		t.Fatal("no replacement after canceling the stalled bootstrap")
	}
}

func TestAgentResetDoesNotCloseReusedWindowID(t *testing.T) {
	h := newHarness(t, nil)
	id := h.newImpl("Reuse a window ID after tmux restarts").ID
	h.pass()
	old, target := h.requestReset(id)
	reused := old
	reused.Instance = "2-2-" + old.ID
	reused.CardID = "other-card"
	h.tmux.windows[old.ID] = reused
	h.restartDispatcher()
	h.pass()
	if h.tmux.windows[old.ID] != reused || len(h.tmux.killed) != 0 {
		t.Fatal("reset acted on a reused tmux window ID")
	}
	if err := h.d.RequestAgentReset(h.ctx, id, target); !errors.Is(err, ErrResetConflict) {
		t.Fatalf("target from old tmux server = %v", err)
	}
}

func TestClearingAgentOverrideKeepsResumeAgentUntilReset(t *testing.T) {
	h := newHarness(t, nil)
	impl := h.newImpl("Work", "role:programmer", "agent:codex")
	h.pass()
	h.setAgentOverride(impl.ID, "")
	h.resubmitForNextRound(impl.ID)
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex" {
		t.Fatalf("resume agent = %q, want codex", got)
	}
	h.requestReset(impl.ID)
	h.pass()
	h.pass()
	if got := h.workerAgent(impl.ID); got != "claude" {
		t.Fatalf("reset agent = %q, want claude", got)
	}
	if c := h.card(impl.ID); agentOf(*c) != "" {
		t.Fatalf("daemon wrote an override: %v", c.Labels)
	}
}
