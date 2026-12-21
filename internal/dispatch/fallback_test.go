package dispatch

import (
	"context"
	"fmt"
	"strings"
	"sync"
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
			wantLabels(t, h, impl.ID, "runtime:codex", "launched-fallback-for:claude", "fallback-agent:codex-test", "model:test-model", "effort:low")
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
	wantLabels(t, h, impl.ID, "runtime:codex", "launched-fallback-for:claude", "fallback-agent:codex-test", "model:test-model")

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
	if c := h.card(review.ID); fallbackAgentOf(*c) != "" || labelValue(c.Labels, FallbackFromLabelPrefix) != "" {
		t.Fatalf("stale fallback label: %v", c.Labels)
	}
	wantLabels(t, h, review.ID, "model:gpt-6.2-sol")
}

func TestFreshLaunchRemovesStaleFallbackLabel(t *testing.T) {
	t.Parallel()
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(10))
	impl := h.newImpl("Work", "role:programmer", "runtime:codex", "launched-fallback-for:claude", "fallback-agent:codex-test", "model:test-model", "effort:low")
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

func (h *harness) setAgentOverride(id, name string) {
	h.t.Helper()
	var in bdd.UpdateCard
	for _, label := range h.card(id).Labels {
		if strings.HasPrefix(label, AgentLabelPrefix) && label != AgentLabelPrefix+name {
			in.RemoveLabels = append(in.RemoveLabels, label)
		}
	}
	if name != "" {
		in.AddLabels = []string{AgentLabelPrefix + name}
	}
	if _, err := h.store.UpdateCard(h.ctx, id, in); err != nil {
		h.t.Fatal(err)
	}
}

func TestAgentChangeDuringUsageLookup(t *testing.T) {
	t.Parallel()
	usage := &hookUsage{fakeUsage: claudeAt(95)}
	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = fallbackRegistry(t, nil)
		cfg.Usage = usage
		cfg.FallbackThreshold = 90
	})
	impl := h.newImpl("Work")
	usage.hook = func() { h.setAgentOverride(impl.ID, "claude-director") }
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

func TestAgentOverrideReevaluatedOnceOnResume(t *testing.T) {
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
	h.setAgentOverride(impl.ID, "claude-director")
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-rev" {
		t.Fatalf("resume agent = %s, want codex-rev", got)
	}
	wantLabels(t, h, impl.ID, "runtime:codex", "fallback-agent:codex-rev", "model:rev-model", "agent:claude-director", "launched-fallback-for:claude-director")
	c := h.card(impl.ID)
	if effortOf(*c) != "" {
		t.Fatalf("labels = %v, want no effort", c.Labels)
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
		impl := h.newImpl("Work", "role:programmer", "agent:claude", "model:test-model", "effort:low")
		h.pass()
		wantLabels(t, h, impl.ID, "model:sonnet", "effort:medium")
		wantLabels(t, h, impl.ID, "agent:claude")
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

func TestAgentChangeDuringWorktreeSetup(t *testing.T) {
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
				h.setAgentOverride(impl.ID, "claude-director")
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
			wantLabels(t, h, impl.ID, "runtime:claude", "agent:claude-director", "model:"+h.d.agentForRuntime("claude-director").Model)
		})
	}
}

func TestAdoptKeepsLaunchedAgentAfterOverrideChange(t *testing.T) {
	t.Parallel()
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(95))
	impl := h.newImpl("Work")
	h.pass()
	h.setAgentOverride(impl.ID, "claude-director")

	h.d.removeWorker(impl.ID)
	// A live window found at spawn time predates the resume decision.
	if !h.d.startResume(h.ctx, resumeItem{card: *h.card(impl.ID), kind: resumeRespawn}) {
		t.Fatal("resume did not adopt the existing window")
	}
	if got := h.workerAgent(impl.ID); got != "codex-test" {
		t.Fatalf("adopted agent = %s, want codex-test", got)
	}
	wantLabels(t, h, impl.ID, "agent:claude-director", "runtime:codex", "launched-agent:codex-test",
		"fallback-agent:codex-test", "launched-fallback-for:claude")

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
	h.setAgentOverride(impl.ID, "claude-director") // implementer still live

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
	wantLabels(t, h, review, "runtime:codex", "launched-agent:codex-rev")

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

func TestReviewAgentOverrideChangesDuringUsageLookup(t *testing.T) {
	t.Parallel()
	usage := &hookUsage{fakeUsage: claudeAt(95)}
	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = fallbackRegistry(t, func(agents map[string]*agentcfg.Agent) {
			agents["claude-director"].FallbackName = "codex-rev"
		})
		cfg.Usage = usage
		cfg.FallbackThreshold = 90
	})
	impl := h.submitImpl(h.newImpl("Work", "role:programmer", "agent:codex"))
	review, ok := h.d.createReviewCard(h.ctx, *impl)
	if !ok {
		t.Fatal("review card was not created")
	}
	if agentOf(review) != "" || labelValue(review.Labels, runtimeLabelPrefix) != "" {
		t.Fatalf("review was created with launch or override labels: %v", review.Labels)
	}
	h.setAgentOverride(review.ID, "claude")
	usage.hook = func() { h.setAgentOverride(review.ID, "claude-director") }

	h.pass()
	if c := h.card(review.ID); c.Status != bdd.StatusOpen || labelValue(c.Labels, launchedAgentLabelPrefix) != "" {
		t.Fatalf("stale launch affected review: status %s, labels %v", c.Status, c.Labels)
	}
	if w := h.d.getWorker(review.ID); w != nil {
		t.Fatalf("stale review decision launched %s", w.agent.Name)
	}

	h.pass()
	if got := h.workerAgent(review.ID); got != "codex-rev" {
		t.Fatalf("reviewer = %s, want codex-rev", got)
	}
	wantLabels(t, h, review.ID, "agent:claude-director", "runtime:codex", "fallback-agent:codex-rev", "launched-fallback-for:claude-director")
	h.applyVerdict(impl.ID, verdictApprovedLabel)
	if got := agentOf(*h.card(review.ID)); got != "claude-director" {
		t.Fatalf("closed review override = %q, want claude-director", got)
	}
	if got := agentOf(*h.card(impl.ID)); got != "codex" {
		t.Fatalf("closed implementation override = %q, want codex", got)
	}
}

func TestAgentChoiceRoundTripDuringWorktreeSetup(t *testing.T) {
	t.Parallel()
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(95))
	impl := h.newImpl("Work", "role:programmer", "agent:claude")
	h.d.worktrees = &hookWorktrees{
		WorktreeManager: h.d.worktrees,
		hook: func() {
			h.setAgentOverride(impl.ID, "claude-director")
			h.setAgentOverride(impl.ID, "claude")
		},
	}
	h.pass()
	if got := h.workerAgent(impl.ID); got != "codex-test" {
		t.Fatalf("worker = %q after restoring original override, want codex-test", got)
	}
	wantLabels(t, h, impl.ID, "agent:claude", "runtime:codex", "launched-fallback-for:claude", "fallback-agent:codex-test")
}
