package dispatch

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/gitworktree"

	"github.com/apogeedev/bdd"
)

type fakeUsage struct {
	mu  sync.Mutex
	pct map[agentcfg.Family]int // absent family → ok=false (fetch error)
}

func (f *fakeUsage) Usage(_ context.Context, family agentcfg.Family) (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pct[family]
	return p, ok
}

func (f *fakeUsage) set(family agentcfg.Family, pct int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pct[family] = pct
}

// fallbackRegistry is the built-ins plus claude → codex-test, whose reviewer
// is codex-rev (which itself falls back to claude-director).
func fallbackRegistry(t *testing.T, mutate func(byName map[string]*agentcfg.Agent), extra ...agentcfg.Agent) *agentcfg.Registry {
	t.Helper()
	agents := append(agentcfg.MergeWithDefaults(nil),
		agentcfg.Agent{
			Name: "codex-test", Family: agentcfg.FamilyCodex, Model: "test-model", Effort: "low",
			CodexPermMode: agentruntime.CodexPermissionYolo, ReviewerName: "codex-rev",
			Envs: map[string]string{"FALLBACK_ENV": "1"},
		},
		agentcfg.Agent{Name: "codex-rev", Family: agentcfg.FamilyCodex, Model: "rev-model", ReviewerName: "claude"},
	)
	agents = append(agents, extra...)
	byName := map[string]*agentcfg.Agent{}
	for i := range agents {
		byName[agents[i].Name] = &agents[i]
	}
	byName["claude"].FallbackName = "codex-test"
	if mutate != nil {
		mutate(byName)
	}
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

func fallbackHarness(t *testing.T, reg *agentcfg.Registry, usage *fakeUsage) *harness {
	t.Helper()
	return newHarness(t, func(cfg *Config) {
		cfg.Registry = reg
		cfg.Usage = usage
		cfg.FallbackThreshold = 90
	})
}

func claudeAt(pct int) *fakeUsage {
	return &fakeUsage{pct: map[agentcfg.Family]int{agentcfg.FamilyClaude: pct, agentcfg.FamilyCodex: 0}}
}

func (h *harness) workerAgent(cardID string) string {
	h.t.Helper()
	w := h.d.getWorker(cardID)
	if w == nil {
		h.t.Fatalf("no worker for %s", cardID)
	}
	return w.agent.Name
}

func wantLabels(t *testing.T, h *harness, cardID string, want ...string) {
	t.Helper()
	labels := h.card(cardID).Labels
	for _, l := range want {
		if !hasLabel(labels, l) {
			t.Errorf("labels = %v, missing %s", labels, l)
		}
	}
	for _, p := range []string{runtimeLabelPrefix, modelLabelPrefix, effortLabelPrefix, fallbackAgentLabelPrefix} {
		if n := countLabels(labels, p); n > 1 {
			t.Errorf("labels = %v, %d %s labels", labels, n, p)
		}
	}
}

func TestFallbackNewImplementation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		usage *fakeUsage
		want  string
	}{
		{"under threshold", claudeAt(89), "claude"},
		{"at threshold", claudeAt(90), "codex-test"},
		{"fetch error", &fakeUsage{pct: map[agentcfg.Family]int{}}, "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fallbackHarness(t, fallbackRegistry(t, nil), tc.usage)
			impl := h.newImpl("Work")
			h.pass()
			if got := h.workerAgent(impl.ID); got != tc.want {
				t.Fatalf("worker agent = %s, want %s", got, tc.want)
			}
			c := h.card(impl.ID)
			if tc.want == "claude" {
				wantLabels(t, h, impl.ID, "runtime:claude", "model:sonnet", "effort:medium")
				if fallbackAgentOf(*c) != "" {
					t.Fatalf("unexpected fallback label: %v", c.Labels)
				}
				return
			}
			wantLabels(t, h, impl.ID, "runtime:claude", "fallback-agent:codex-test", "model:test-model", "effort:low")
			opts := h.d.launchOptions(h.d.getWorker(impl.ID).agent)
			if opts.Model != "test-model" || opts.Effort != "low" || opts.Env["FALLBACK_ENV"] != "1" {
				t.Fatalf("launch options = %+v, want codex-test's", opts)
			}
		})
	}
}

func TestEffectiveAgentChains(t *testing.T) {
	t.Parallel()
	reg := fallbackRegistry(t, func(m map[string]*agentcfg.Agent) {
		m["codex-test"].FallbackName = "codex-rev"
		m["codex"].FallbackName = "claude-director"
	},
		agentcfg.Agent{Name: "opencode-x", Family: agentcfg.FamilyOpencode, Model: "m", ReviewerName: "claude", FallbackName: "codex"},
	)
	usage := &fakeUsage{pct: map[agentcfg.Family]int{agentcfg.FamilyClaude: 95, agentcfg.FamilyCodex: 95, agentcfg.FamilyOpencode: 100}}
	h := fallbackHarness(t, reg, usage)
	resolve := func(name string) string {
		a, _ := reg.Get(name)
		return h.d.effectiveAgent(h.ctx, "card", a).Name
	}

	// codex-rev has no fallback: it is used even though it is over.
	if got := resolve("claude"); got != "codex-rev" {
		t.Errorf("all over: got %s, want codex-rev", got)
	}
	usage.set(agentcfg.FamilyCodex, 10)
	if got := resolve("claude"); got != "codex-test" {
		t.Errorf("first not-over: got %s, want codex-test", got)
	}
	if got := resolve("opencode-x"); got != "opencode-x" {
		t.Errorf("opencode fell back on usage: %s", got)
	}
	// No fallback configured: the threshold has no effect.
	if got := resolve("claude-director"); got != "claude-director" {
		t.Errorf("no fallback: got %s", got)
	}
	h.d.cfg.Usage = nil
	if got := resolve("claude"); got != "claude" {
		t.Errorf("nil usage source: got %s", got)
	}
}

func TestFallbackOnRateLimitBackoff(t *testing.T) {
	t.Parallel()
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(0))
	h.d.setBackoff(agentruntime.Claude, h.d.now().Add(time.Hour))
	impl := h.newImpl("Work")
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-test" {
		t.Fatalf("worker agent = %s, want codex-test", got)
	}
}

func TestFallbackStickyResumeAndReviewer(t *testing.T) {
	t.Parallel()
	usage := claudeAt(95)
	h := fallbackHarness(t, fallbackRegistry(t, nil), usage)
	impl := h.newImpl("Work")
	h.pass()
	usage.set(agentcfg.FamilyClaude, 10)
	h.resubmitForNextRound(impl.ID)
	h.pass()

	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d", len(reviews))
	}
	// The reviewer comes from codex-test, not from claude.
	if got := h.workerAgent(reviews[0].ID); got != "codex-rev" {
		t.Fatalf("reviewer = %s, want codex-rev", got)
	}

	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-test" {
		t.Fatalf("resume agent = %s, want codex-test", got)
	}
	wantLabels(t, h, impl.ID, "runtime:claude", "fallback-agent:codex-test", "model:test-model")

	// Daemon restart: adoption uses the fallback agent.
	h.d.removeWorker(impl.ID)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-test" {
		t.Fatalf("adopted agent = %s, want codex-test", got)
	}
}

func TestRegularLaunchStaysOnResume(t *testing.T) {
	t.Parallel()
	usage := claudeAt(10)
	h := fallbackHarness(t, fallbackRegistry(t, nil), usage)
	impl := h.newImpl("Work")
	h.pass()
	h.resubmitForNextRound(impl.ID)
	usage.set(agentcfg.FamilyClaude, 95)
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "claude" {
		t.Fatalf("resume agent = %s, want claude", got)
	}
}

func TestReviewRoundFallsBackAndRecovers(t *testing.T) {
	t.Parallel()
	usage := claudeAt(10)
	reg := fallbackRegistry(t, func(m map[string]*agentcfg.Agent) {
		m["claude"].FallbackName = ""
		m["codex"].FallbackName = "codex-rev"
	})
	usage.set(agentcfg.FamilyCodex, 95)
	h := fallbackHarness(t, reg, usage)
	impl := h.submitImpl(h.newImpl("Work")) // claude's reviewer is codex
	h.pass()
	h.pass()
	review := h.reviewCardsFor(impl.ID)[0]
	if got := h.workerAgent(review.ID); got != "codex-rev" {
		t.Fatalf("reviewer = %s, want codex-rev", got)
	}
	wantLabels(t, h, review.ID, "runtime:codex", "fallback-agent:codex-rev", "model:rev-model")

	usage.set(agentcfg.FamilyCodex, 10)
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	h.resubmitForNextRound(impl.ID)
	h.pass()
	if got := h.workerAgent(review.ID); got != "codex" {
		t.Fatalf("round 2 reviewer = %s, want codex", got)
	}
	if c := h.card(review.ID); fallbackAgentOf(*c) != "" {
		t.Fatalf("stale fallback label: %v", c.Labels)
	}
	wantLabels(t, h, review.ID, "model:gpt-6.2-sol")
}

func TestFreshLaunchRemovesStaleFallbackLabel(t *testing.T) {
	t.Parallel()
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(10))
	impl := h.newImpl("Work", "role:programmer", "runtime:claude", "fallback-agent:codex-test", "model:test-model", "effort:low")
	h.pass()
	if got := h.workerAgent(impl.ID); got != "claude" {
		t.Fatalf("worker agent = %s, want claude", got)
	}
	wantLabels(t, h, impl.ID, "model:sonnet", "effort:medium")
	if c := h.card(impl.ID); fallbackAgentOf(*c) != "" {
		t.Fatalf("stale fallback label: %v", c.Labels)
	}
}

type hookUsage struct {
	*fakeUsage
	hook func()
}

func (u *hookUsage) Usage(ctx context.Context, family agentcfg.Family) (int, bool) {
	if u.hook != nil {
		hook := u.hook
		u.hook = nil
		hook()
	}
	return u.fakeUsage.Usage(ctx, family)
}

var editSeq atomic.Int64

func (h *harness) overrideRuntime(id, from, to string) {
	h.t.Helper()
	in := bdd.UpdateCard{
		AddLabels:    []string{"runtime:" + to, RuntimeOverrideLabel, fmt.Sprintf("%s%d", RuntimeEditLabelPrefix, editSeq.Add(1))},
		RemoveLabels: []string{"runtime:" + from, "fallback-agent:codex-test"},
	}
	for _, l := range h.card(id).Labels {
		if strings.HasPrefix(l, RuntimeEditLabelPrefix) {
			in.RemoveLabels = append(in.RemoveLabels, l)
		}
	}
	if _, err := h.store.UpdateCard(h.ctx, id, in); err != nil {
		h.t.Fatal(err)
	}
}

func TestRuntimeChangeDuringUsageLookup(t *testing.T) {
	t.Parallel()
	usage := &hookUsage{fakeUsage: claudeAt(95)}
	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = fallbackRegistry(t, nil)
		cfg.Usage = usage
		cfg.FallbackThreshold = 90
	})
	impl := h.newImpl("Work")
	usage.hook = func() { h.overrideRuntime(impl.ID, "claude", "claude-director") }
	h.pass()
	if w := h.d.getWorker(impl.ID); w != nil {
		t.Fatalf("stale decision launched %s", w.agent.Name)
	}
	if c := h.card(impl.ID); fallbackAgentOf(*c) != "" || c.Assignee != "" {
		t.Fatalf("stale metadata: assignee %q labels %v", c.Assignee, c.Labels)
	}
	h.pass()
	if got := h.workerAgent(impl.ID); got != "claude-director" {
		t.Fatalf("worker agent = %s, want claude-director", got)
	}
}

func TestRuntimeOverrideReevaluatedOnceOnResume(t *testing.T) {
	t.Parallel()
	usage := claudeAt(95)
	reg := fallbackRegistry(t, func(m map[string]*agentcfg.Agent) {
		m["claude-director"].FallbackName = "codex-rev"
	})
	h := fallbackHarness(t, reg, usage)
	impl := h.newImpl("Work")
	h.pass()
	h.resubmitForNextRound(impl.ID)
	h.pass()
	h.overrideRuntime(impl.ID, "claude", "claude-director")
	if _, err := h.store.AddLabel(h.ctx, impl.ID, OverrideDisplayLabelPrefix+"claude-director"); err != nil {
		t.Fatal(err)
	}
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-rev" {
		t.Fatalf("resume agent = %s, want codex-rev", got)
	}
	wantLabels(t, h, impl.ID, "runtime:claude-director", "fallback-agent:codex-rev", "model:rev-model", "override:claude-director")
	c := h.card(impl.ID)
	if hasLabel(c.Labels, RuntimeOverrideLabel) || effortOf(*c) != "" {
		t.Fatalf("labels = %v, want no override marker and no effort", c.Labels)
	}

	usage.set(agentcfg.FamilyClaude, 10)
	h.resubmitForNextRound(impl.ID)
	h.pass()
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-rev" {
		t.Fatalf("second resume agent = %s, want sticky codex-rev", got)
	}
}

func TestAgentSwitchClearsUnsetLabels(t *testing.T) {
	t.Parallel()
	t.Run("fallback without effort", func(t *testing.T) {
		reg := fallbackRegistry(t, func(m map[string]*agentcfg.Agent) {
			m["claude"].FallbackName = "codex-rev"
		})
		h := fallbackHarness(t, reg, claudeAt(95))
		impl := h.newImpl("Work")
		h.pass()
		wantLabels(t, h, impl.ID, "fallback-agent:codex-rev", "model:rev-model")
		if c := h.card(impl.ID); effortOf(*c) != "" {
			t.Fatalf("stale effort: %v", c.Labels)
		}
	})
	t.Run("fresh launch after override", func(t *testing.T) {
		h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(10))
		impl := h.newImpl("Work", "role:programmer", "runtime:claude", RuntimeOverrideLabel, "model:test-model", "effort:low")
		h.pass()
		wantLabels(t, h, impl.ID, "model:sonnet", "effort:medium")
		if c := h.card(impl.ID); hasLabel(c.Labels, RuntimeOverrideLabel) {
			t.Fatalf("override marker not consumed: %v", c.Labels)
		}
	})
}

type hookWorktrees struct {
	WorktreeManager
	hook func()
}

func (w *hookWorktrees) Acquire(ctx context.Context, spec gitworktree.Spec) (gitworktree.Lease, error) {
	if w.hook != nil {
		hook := w.hook
		w.hook = nil
		hook()
	}
	return w.WorktreeManager.Acquire(ctx, spec)
}

func TestRuntimeChangeDuringWorktreeSetup(t *testing.T) {
	t.Parallel()
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			usage := claudeAt(95)
			h := fallbackHarness(t, fallbackRegistry(t, nil), usage)
			trees := &hookWorktrees{WorktreeManager: h.d.worktrees}
			h.d.worktrees = trees
			impl := h.newImpl("Work")
			if resume {
				h.pass()
				h.resubmitForNextRound(impl.ID)
				h.pass()
			}
			fired := false
			trees.hook = func() {
				fired = true
				h.overrideRuntime(impl.ID, "claude", "claude-director")
			}
			if resume {
				h.applyVerdict(impl.ID, verdictChangesNeededLabel)
			} else {
				h.pass()
			}
			if !fired {
				t.Fatal("worktree setup never ran")
			}
			if w := h.d.getWorker(impl.ID); w != nil {
				t.Fatalf("stale decision launched %s", w.agent.Name)
			}
			h.pass()
			if got := h.workerAgent(impl.ID); got != "claude-director" {
				t.Fatalf("worker agent = %s, want claude-director", got)
			}
			c := h.card(impl.ID)
			if c.Assignee != "claude-director" && !resume {
				t.Fatalf("assignee = %q", c.Assignee)
			}
			wantLabels(t, h, impl.ID, "runtime:claude-director", "model:"+h.d.agentForRuntime("claude-director").Model)
		})
	}
}

func TestAdoptKeepsLaunchedAgentAfterRuntimeChange(t *testing.T) {
	t.Parallel()
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(95))
	impl := h.newImpl("Work")
	h.pass()
	h.overrideRuntime(impl.ID, "claude", "claude-director")

	h.d.removeWorker(impl.ID) // daemon restart with the window still alive
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-test" {
		t.Fatalf("adopted agent = %s, want codex-test", got)
	}

	h.resubmitForNextRound(impl.ID)
	h.pass()
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "claude-director" {
		t.Fatalf("next launch = %s, want claude-director", got)
	}
}

func TestFirstReviewAfterLiveOverrideUsesLaunchedAgent(t *testing.T) {
	t.Parallel()
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(95))
	impl := h.newImpl("Work")
	h.pass()
	h.overrideRuntime(impl.ID, "claude", "claude-director") // implementer still live

	h.resubmitForNextRound(impl.ID)
	h.pass()
	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d", len(reviews))
	}
	review := reviews[0].ID
	if got := h.workerAgent(review); got != "codex-rev" {
		t.Fatalf("reviewer = %s, want codex-rev (codex-test did the work)", got)
	}
	wantLabels(t, h, review, "runtime:codex-rev")

	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "claude-director" {
		t.Fatalf("resume agent = %s, want claude-director", got)
	}
	h.resubmitForNextRound(impl.ID)
	h.pass()
	want := h.d.agentForRuntime("claude-director").ReviewerName
	if got := h.workerAgent(review); got != want {
		t.Fatalf("next reviewer = %s, want the replacement's %s", got, want)
	}
}

// A runtime edited away and back keeps its name; the launch it interrupts must
// still be redone, so the labels describe what actually runs.
func TestRuntimeRoundTripDuringWorktreeSetup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		usage  int
		resume bool
	}{{95, false}, {95, true}, {10, false}, {10, true}} {
		t.Run(fmt.Sprintf("usage=%d resume=%v", tc.usage, tc.resume), func(t *testing.T) {
			usage := claudeAt(tc.usage)
			h := fallbackHarness(t, fallbackRegistry(t, nil), usage)
			trees := &hookWorktrees{WorktreeManager: h.d.worktrees}
			h.d.worktrees = trees
			impl := h.newImpl("Work")
			if tc.resume {
				h.pass()
				h.resubmitForNextRound(impl.ID)
				h.pass()
			}
			fired := false
			trees.hook = func() {
				fired = true
				h.overrideRuntime(impl.ID, "claude", "claude-director")
				h.overrideRuntime(impl.ID, "claude-director", "claude")
			}
			if tc.resume {
				h.applyVerdict(impl.ID, verdictChangesNeededLabel)
			} else {
				h.pass()
			}
			if !fired {
				t.Fatal("worktree setup never ran")
			}
			if w := h.d.getWorker(impl.ID); w != nil {
				t.Fatalf("stale decision launched %s", w.agent.Name)
			}
			h.pass()
			want, wantFallback := "claude", ""
			if tc.usage >= 90 {
				want, wantFallback = "codex-test", "codex-test"
			}
			if got := h.workerAgent(impl.ID); got != want {
				t.Fatalf("worker agent = %s, want %s", got, want)
			}
			c := h.card(impl.ID)
			if got := fallbackAgentOf(*c); got != wantFallback || hasLabel(c.Labels, RuntimeOverrideLabel) {
				t.Fatalf("labels = %v, want fallback %q and no override", c.Labels, wantFallback)
			}

			usage.set(agentcfg.FamilyClaude, 100-tc.usage)
			h.resubmitForNextRound(impl.ID)
			h.pass()
			h.applyVerdict(impl.ID, verdictChangesNeededLabel)
			h.pass()
			if got := h.workerAgent(impl.ID); got != want {
				t.Fatalf("resume agent = %s, want sticky %s", got, want)
			}
		})
	}
}

// With an override already pending, a round trip leaves runtime:, the marker
// and (for a regular launch) the fallback record as they were. The launch must
// still be redone with current usage.
func TestRuntimeRoundTripWithPendingOverride(t *testing.T) {
	t.Parallel()
	for _, during := range []string{"usage lookup", "worktree setup"} {
		for _, resume := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s resume=%v", during, resume), func(t *testing.T) {
				usage := &hookUsage{fakeUsage: claudeAt(10)}
				h := newHarness(t, func(cfg *Config) {
					cfg.Registry = fallbackRegistry(t, nil)
					cfg.Usage = usage
					cfg.FallbackThreshold = 90
				})
				trees := &hookWorktrees{WorktreeManager: h.d.worktrees}
				h.d.worktrees = trees
				impl := h.newImpl("Work", "role:programmer", "runtime:claude-director")
				if resume {
					h.pass()
					h.resubmitForNextRound(impl.ID)
					h.pass()
				}
				h.overrideRuntime(impl.ID, "claude-director", "claude")

				fired := false
				roundTrip := func() {
					fired = true
					h.overrideRuntime(impl.ID, "claude", "claude-director")
					h.overrideRuntime(impl.ID, "claude-director", "claude")
					usage.set(agentcfg.FamilyClaude, 95)
				}
				if during == "usage lookup" {
					// The lookup in progress still reports the old usage.
					usage.hook = func() {
						usage.hook = nil
						roundTrip()
						usage.set(agentcfg.FamilyClaude, 10)
						trees.hook = func() { t.Error("stale decision reached worktree setup") }
					}
				} else {
					trees.hook = roundTrip
				}
				if resume {
					h.applyVerdict(impl.ID, verdictChangesNeededLabel)
				} else {
					h.pass()
				}
				if !fired {
					t.Fatal("round trip never ran")
				}
				if w := h.d.getWorker(impl.ID); w != nil {
					t.Fatalf("stale decision launched %s", w.agent.Name)
				}
				if c := h.card(impl.ID); !hasLabel(c.Labels, RuntimeOverrideLabel) {
					t.Fatalf("override consumed by a voided launch: %v", c.Labels)
				}
				trees.hook = nil
				usage.set(agentcfg.FamilyClaude, 95)
				h.pass()
				if got := h.workerAgent(impl.ID); got != "codex-test" {
					t.Fatalf("worker agent = %s, want codex-test", got)
				}
				wantLabels(t, h, impl.ID, "runtime:claude", "fallback-agent:codex-test")
			})
		}
	}
}
