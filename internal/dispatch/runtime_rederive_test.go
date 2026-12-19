package dispatch

// Tests for the runtime-change semantics of orcha-fwohu4: a card's runtime:
// label may be changed by a human between review rounds, and the change only
// takes effect on the NEXT dispatch — the reviewer is re-derived from the
// implementation card's current runtime at review dispatch, and the model:/
// effort: labels follow the agent actually launched on a resume. No live
// window is ever touched by a label change.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"orcha/internal/agentcfg"
	"orcha/internal/gitworktree"

	"github.com/apogeedev/bdd"
)

// mustRegistryWithAgent builds a registry of the built-in agents plus extra.
func mustRegistryWithAgent(t *testing.T, extra ...agentcfg.Agent) *agentcfg.Registry {
	t.Helper()
	agents := append(agentcfg.MergeWithDefaults(nil), extra...)
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	return reg
}

func countLabels(labels []string, prefix string) int {
	n := 0
	for _, l := range labels {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), prefix) {
			n++
		}
	}
	return n
}

// countLabelMutations counts the card's update events that add or remove a
// label with the given prefix (create-event labels are not mutations).
func countLabelMutations(t *testing.T, h *harness, cardID, prefix string) int {
	t.Helper()
	events, err := h.store.Events(h.ctx, cardID)
	if err != nil {
		t.Fatalf("Events(%s): %v", cardID, err)
	}
	n := 0
	for _, ev := range events {
		if ev.Action != "update" {
			continue
		}
		var payload struct {
			AddLabels    []string `json:"add_labels"`
			RemoveLabels []string `json:"remove_labels"`
		}
		if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil {
			continue
		}
		for _, l := range payload.AddLabels {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), prefix) {
				n++
			}
		}
		for _, l := range payload.RemoveLabels {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), prefix) {
				n++
			}
		}
	}
	return n
}

// TestReviewRuntimeReDerivedFromImplRuntime covers acceptance 1, 2 and the
// resume half of 5: after a human upgrades the implementation card's runtime
// between review rounds, the reopened review is dispatched with the agent
// named by that runtime's configured reviewer — not the stale runtime: label
// the review card has carried since round 1 — the review card's runtime:
// label is rewritten before the claim and spawn, and the resumed implementer
// itself launches under the new runtime.
func TestReviewRuntimeReDerivedFromImplRuntime(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Upgrade work", "role:programmer", "runtime:claude", "model:sonnet", "effort:medium")
	h.submitImpl(impl)

	h.pass() // round 1: review card created and dispatched (claude's reviewer: codex)
	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want 1", len(reviews))
	}
	review := reviews[0]
	if !hasLabel(h.card(review.ID).Labels, "runtime:codex") {
		t.Fatalf("setup: round-1 review labels %v missing runtime:codex", h.card(review.ID).Labels)
	}

	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass() // settle the round-1 resume (same pass as, or after, verdict consumption)

	// The human upgrades the implementation to codex for the next round;
	// codex's configured reviewer is claude.
	if _, err := h.store.RemoveLabel(h.ctx, impl.ID, "runtime:claude"); err != nil {
		t.Fatalf("RemoveLabel(runtime:claude): %v", err)
	}
	if _, err := h.store.AddLabel(h.ctx, impl.ID, "runtime:codex"); err != nil {
		t.Fatalf("AddLabel(runtime:codex): %v", err)
	}

	// Round 2: the reopened review still carries round 1's runtime:codex;
	// its next dispatch must re-derive the reviewer from the implementation's
	// new runtime and rewrite the label before claim and spawn.
	h.resubmitForNextRound(impl.ID)

	reopened := h.card(review.ID)
	if reopened.Status != bdd.StatusOpen {
		t.Fatalf("review status = %s, want open (reopened for round 2)", reopened.Status)
	}
	if !hasLabel(reopened.Labels, "runtime:codex") {
		t.Fatalf("setup: reopened review labels %v lost the stale runtime:codex; test no longer exercises the bug", reopened.Labels)
	}

	// The rewrite must land before the claim and window spawn: the reviewer
	// never reads a card still labelled with the previous runtime.
	h.tmux.onSpawn = func(cardID string) {
		if cardID != review.ID {
			return
		}
		c := h.card(cardID)
		if !hasLabel(c.Labels, "runtime:claude") {
			t.Errorf("at spawn time review labels %v missing runtime:claude; rewrite must precede the claim", c.Labels)
		}
		if hasLabel(c.Labels, "runtime:codex") {
			t.Errorf("at spawn time review labels %v still carry the stale runtime:codex", c.Labels)
		}
		assertAgentLabels(t, c.Labels, "sonnet", "medium")
	}
	h.pass() // dispatches the reopened review with the re-derived reviewer

	rc := h.card(review.ID)
	if rc.Status != bdd.StatusInProgress {
		t.Fatalf("review status = %s, want in_progress", rc.Status)
	}
	if rc.Assignee != "claude" {
		t.Fatalf("reviewer agent = %q, want claude (codex's configured reviewer), not the stale runtime:codex agent", rc.Assignee)
	}
	if !hasLabel(rc.Labels, "runtime:claude") || hasLabel(rc.Labels, "runtime:codex") {
		t.Fatalf("review labels after dispatch = %v, want the stale runtime:codex replaced by runtime:claude", rc.Labels)
	}
	if n := countLabels(rc.Labels, runtimeLabelPrefix); n != 1 {
		t.Fatalf("runtime label count = %d, want exactly 1: %v", n, rc.Labels)
	}

	// The round-2 changes-needed resume is the implementer's first run with
	// the new runtime: it launches codex and model:/effort: follow it.
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass() // settle the round-2 resume (same pass as, or after, verdict consumption)

	implCard := h.card(impl.ID)
	if implCard.Status != bdd.StatusInProgress {
		t.Fatalf("impl status after round-2 resume = %s, want in_progress", implCard.Status)
	}
	if !hasLabel(implCard.Labels, "model:gpt-6.2-sol") || hasLabel(implCard.Labels, "model:sonnet") {
		t.Fatalf("impl labels after resume = %v, want model:sonnet replaced by model:gpt-6.2-sol", implCard.Labels)
	}
}

// TestReviewDispatchQuietWhenRuntimeAlreadyCorrect covers acceptance 3: when
// the review card's runtime label already names the wanted reviewer runtime,
// dispatch performs no label mutation at all.
func TestReviewDispatchQuietWhenRuntimeAlreadyCorrect(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Steady work")) // claude → reviewer codex

	h.pass()
	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want 1", len(reviews))
	}
	reviewID := reviews[0].ID
	if got := h.card(reviewID).Status; got != bdd.StatusInProgress {
		t.Fatalf("setup: round-1 review status = %s, want dispatched", got)
	}

	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.resubmitForNextRound(impl.ID) // reopens the review; runtimes untouched

	prefixes := []string{runtimeLabelPrefix, modelLabelPrefix, effortLabelPrefix}
	before := map[string]int{}
	for _, p := range prefixes {
		before[p] = countLabelMutations(t, h, reviewID, p)
	}

	h.pass() // round 2 dispatch: labels already correct

	rc := h.card(reviewID)
	if rc.Status != bdd.StatusInProgress {
		t.Fatalf("review status = %s, want in_progress", rc.Status)
	}
	if !hasLabel(rc.Labels, "runtime:codex") || hasLabel(rc.Labels, "runtime:claude") {
		t.Fatalf("review labels = %v, want unchanged runtime:codex", rc.Labels)
	}
	for _, p := range prefixes {
		if n := countLabelMutations(t, h, reviewID, p) - before[p]; n != 0 {
			t.Fatalf("%s label mutations on round-2 dispatch = %d, want 0 when already correct", p, n)
		}
	}
}

// assertAgentLabels checks that labels hold exactly one model: and effort:
// label with the given values; an empty value means no label for that prefix.
func assertAgentLabels(t *testing.T, labels []string, model, effort string) {
	t.Helper()
	for prefix, value := range map[string]string{modelLabelPrefix: model, effortLabelPrefix: effort} {
		want := 0
		if value != "" {
			want = 1
		}
		if n := countLabels(labels, prefix); n != want || (value != "" && !hasLabel(labels, prefix+value)) {
			t.Errorf("labels = %v, want %d %s label with value %q", labels, want, prefix, value)
		}
	}
}

func TestReviewDispatchRecordsReviewerModelEffort(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil) // claude → reviewer codex
	impl := h.submitImpl(h.newImpl("Labelled review"))
	codex := h.d.agentForRuntime("codex")
	if codex.Model == "" || codex.Effort == "" {
		t.Fatalf("setup: codex agent needs a model and effort: %+v", codex)
	}

	spawned := false
	h.tmux.onSpawn = func(cardID string) {
		c := h.card(cardID)
		if reviewTargetOf(*c) != impl.ID {
			return
		}
		spawned = true
		assertAgentLabels(t, c.Labels, strings.ToLower(codex.Model), strings.ToLower(codex.Effort))
	}
	h.pass()
	if !spawned {
		t.Fatal("reviewer was not spawned")
	}
}

// Labels can be stale with a correct runtime:, after a config change between
// rounds or a failed label write.
func TestReviewDispatchReplacesStaleModelEffort(t *testing.T) {
	t.Parallel()
	reg := mustRegistryWithAgent(t,
		agentcfg.Agent{Name: "claude-author", Family: agentcfg.FamilyClaude, ReviewerName: "codex-bare"},
		agentcfg.Agent{Name: "codex-bare", Family: agentcfg.FamilyCodex, Model: "gpt-5.6-terra"},
	)
	h := newHarness(t, func(cfg *Config) { cfg.Registry = reg })
	impl := h.submitImpl(h.newImpl("Stale review labels", "role:programmer", "runtime:claude-author"))

	h.pass()
	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want 1", len(reviews))
	}
	reviewID := reviews[0].ID
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.resubmitForNextRound(impl.ID)

	if _, err := h.store.RemoveLabel(h.ctx, reviewID, "model:gpt-5.6-terra"); err != nil {
		t.Fatalf("RemoveLabel: %v", err)
	}
	for _, l := range []string{"model:old-model", "effort:high"} {
		if _, err := h.store.AddLabel(h.ctx, reviewID, l); err != nil {
			t.Fatalf("AddLabel(%s): %v", l, err)
		}
	}

	h.pass()

	rc := h.card(reviewID)
	if rc.Status != bdd.StatusInProgress {
		t.Fatalf("review status = %s, want in_progress", rc.Status)
	}
	assertAgentLabels(t, rc.Labels, "gpt-5.6-terra", "")
}

// TestReviewRuntimeEmptyReviewerFallsBackToRegistryDefault covers acceptance
// 4: an implementation runtime whose agent config names no reviewer dispatches
// the review with the registry default agent, and the review card's stale
// runtime label is rewritten to that default — matching createReviewCard's
// first-round derivation.
func TestReviewRuntimeEmptyReviewerFallsBackToRegistryDefault(t *testing.T) {
	t.Parallel()
	reg := mustRegistryWithAgent(t, agentcfg.Agent{
		Name:   "claude-solo",
		Family: agentcfg.FamilyClaude,
		Model:  "haiku",
		Effort: "low",
	})
	h := newHarness(t, func(cfg *Config) { cfg.Registry = reg })

	impl := h.newImpl("Solo work", "role:programmer", "runtime:claude-solo")
	h.submitImpl(impl)
	// Hand-create the review card with a deliberately stale runtime label,
	// as if created in an earlier round under a different impl runtime.
	review, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
		Title:     "Review " + impl.ID + ": solo",
		Type:      bdd.CardTypeTask,
		Labels:    []string{"review-of:" + impl.ID, "role:qa", "runtime:codex"},
		CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	h.pass()

	rc := h.card(review.ID)
	if rc.Status != bdd.StatusInProgress {
		t.Fatalf("review status = %s, want in_progress", rc.Status)
	}
	if rc.Assignee != "claude" {
		t.Fatalf("reviewer agent = %q, want registry default claude (empty ReviewerName falls back)", rc.Assignee)
	}
	if !hasLabel(rc.Labels, "runtime:claude") || hasLabel(rc.Labels, "runtime:codex") {
		t.Fatalf("review labels = %v, want stale runtime:codex rewritten to runtime:claude", rc.Labels)
	}
}

// TestResumeReplacesStaleModelEffortLabels covers acceptance 5 (respawn kind):
// when a card is resumed under a runtime whose agent config differs from the
// model:/effort: labels left by a previous round, the labels are replaced to
// match the agent actually being launched.
func TestResumeReplacesStaleModelEffortLabels(t *testing.T) {
	t.Parallel()
	reg := mustRegistryWithAgent(t, agentcfg.Agent{
		Name:         "codex-max",
		Family:       agentcfg.FamilyCodex,
		Model:        "gpt-5.6-terra",
		Effort:       "high",
		ReviewerName: "claude",
	})
	h := newHarness(t, func(cfg *Config) { cfg.Registry = reg })

	// Labels left behind by a previous round under the old runtime.
	impl := h.newImpl("Refresh work", "role:programmer", "runtime:codex-max", "model:sonnet", "effort:medium")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "test"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	h.git.dirty[lease.Path] = true // no live window + WIP → respawn path

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress (respawned)", c.Status)
	}
	if !hasLabel(c.Labels, "model:gpt-5.6-terra") || hasLabel(c.Labels, "model:sonnet") {
		t.Fatalf("labels = %v, want model:sonnet replaced by model:gpt-5.6-terra", c.Labels)
	}
	if !hasLabel(c.Labels, "effort:high") || hasLabel(c.Labels, "effort:medium") {
		t.Fatalf("labels = %v, want effort:medium replaced by effort:high", c.Labels)
	}
	if n := countLabels(c.Labels, modelLabelPrefix); n != 1 {
		t.Fatalf("model label count = %d, want exactly 1: %v", n, c.Labels)
	}
	if n := countLabels(c.Labels, effortLabelPrefix); n != 1 {
		t.Fatalf("effort label count = %d, want exactly 1: %v", n, c.Labels)
	}
}

// TestResumeLeavesLabelsUntouchedWhenAgentConfigEmpty covers the other half
// of acceptance 5: an agent config with an empty Model/Effort writes nothing
// and removes nothing on resume.
func TestResumeLeavesLabelsUntouchedWhenAgentConfigEmpty(t *testing.T) {
	t.Parallel()
	reg := mustRegistryWithAgent(t, agentcfg.Agent{Name: "claude-bare", Family: agentcfg.FamilyClaude})
	h := newHarness(t, func(cfg *Config) { cfg.Registry = reg })

	impl := h.newImpl("Bare agent work", "role:programmer", "runtime:claude-bare", "model:custom-model", "effort:low")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "test"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	h.git.dirty[lease.Path] = true

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress (respawned)", c.Status)
	}
	if !hasLabel(c.Labels, "model:custom-model") || !hasLabel(c.Labels, "effort:low") {
		t.Fatalf("labels = %v, want model:custom-model and effort:low untouched", c.Labels)
	}
	if n := countLabels(c.Labels, modelLabelPrefix); n != 1 {
		t.Fatalf("model label count = %d, want 1: %v", n, c.Labels)
	}
	if n := countLabels(c.Labels, effortLabelPrefix); n != 1 {
		t.Fatalf("effort label count = %d, want 1: %v", n, c.Labels)
	}
}

// TestResumeNormalizesDuplicateModelEffortLabelsDesiredFirst is the
// regression test for the review feedback on orcha-fwohu4: the label sync
// must inspect EVERY label with the prefix, not just the first. A card whose
// desired value is ordered BEFORE a stale duplicate (model:<want>,
// model:<old>) must not early-return on the first match and leave both
// labels; after the resume exactly one model: and one effort: label remain.
func TestResumeNormalizesDuplicateModelEffortLabelsDesiredFirst(t *testing.T) {
	t.Parallel()
	reg := mustRegistryWithAgent(t, agentcfg.Agent{
		Name:         "codex-max",
		Family:       agentcfg.FamilyCodex,
		Model:        "gpt-5.6-terra",
		Effort:       "high",
		ReviewerName: "claude",
	})
	h := newHarness(t, func(cfg *Config) { cfg.Registry = reg })

	// Desired values first, stale duplicates after: the ordering that hid
	// the bug when only the first matching label was consulted.
	impl := h.newImpl("Duplicate labels, desired first",
		"role:programmer", "runtime:codex-max",
		"model:gpt-5.6-terra", "model:sonnet",
		"effort:high", "effort:medium",
	)
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "test"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	h.git.dirty[lease.Path] = true // no live window + WIP → respawn path

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress (respawned)", c.Status)
	}
	if n := countLabels(c.Labels, modelLabelPrefix); n != 1 {
		t.Fatalf("model label count = %d, want exactly 1: %v", n, c.Labels)
	}
	if n := countLabels(c.Labels, effortLabelPrefix); n != 1 {
		t.Fatalf("effort label count = %d, want exactly 1: %v", n, c.Labels)
	}
	if hasLabel(c.Labels, "model:sonnet") || hasLabel(c.Labels, "effort:medium") {
		t.Fatalf("labels = %v, stale model:sonnet/effort:medium survived behind the matching first label", c.Labels)
	}
	if !hasLabel(c.Labels, "model:gpt-5.6-terra") || !hasLabel(c.Labels, "effort:high") {
		t.Fatalf("labels = %v, want model:gpt-5.6-terra and effort:high kept", c.Labels)
	}
}

// TestReviewRuntimeRewriteRemovesExtraStaleRuntimeLabel is the review-card
// half of the same regression: a review card carrying its desired runtime
// label FIRST plus a stale extra must not early-return on the first match;
// dispatch rewrites it to exactly one runtime label naming the re-derived
// reviewer. The store returns labels sorted, so "first" is the sorted order:
// impl runtime codex re-derives reviewer claude, and runtime:claude sorts
// before the stale runtime:codex.
func TestReviewRuntimeRewriteRemovesExtraStaleRuntimeLabel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil) // codex → reviewer claude

	impl := h.newImpl("Duplicate runtime on review", "role:programmer", "runtime:codex")
	h.submitImpl(impl)
	// Sorted order puts the desired runtime:claude before the stale
	// runtime:codex — the ordering that hid the bug when only the first
	// matching label was consulted.
	review, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
		Title:     "Review " + impl.ID + ": duplicates",
		Type:      bdd.CardTypeTask,
		Labels:    []string{"review-of:" + impl.ID, "role:qa", "runtime:claude", "runtime:codex"},
		CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	h.pass()

	rc := h.card(review.ID)
	if rc.Status != bdd.StatusInProgress {
		t.Fatalf("review status = %s, want in_progress", rc.Status)
	}
	if n := countLabels(rc.Labels, runtimeLabelPrefix); n != 1 {
		t.Fatalf("runtime label count = %d, want exactly 1: %v", n, rc.Labels)
	}
	if hasLabel(rc.Labels, "runtime:codex") {
		t.Fatalf("review labels = %v, stale runtime:codex survived behind the matching first label", rc.Labels)
	}
	if !hasLabel(rc.Labels, "runtime:claude") {
		t.Fatalf("review labels = %v, want runtime:claude kept", rc.Labels)
	}
}

// TestResumeRemovesWhitespacePaddedStaleLabels is the regression test for the
// second round of review feedback on orcha-fwohu4: bdd stores labels verbatim
// (whitespace included) and RemoveLabel is an exact match, so a stale label
// must be removed by its STORED form, not its trimmed form. A card carrying
// whitespace-padded stale labels (" model:sonnet ") must end up with exactly
// one model: and one effort: label in the STORE, not merely in the daemon's
// local copy — a removal of the trimmed form would leave the padded original
// behind while the local state pretended it was gone.
func TestResumeRemovesWhitespacePaddedStaleLabels(t *testing.T) {
	t.Parallel()
	reg := mustRegistryWithAgent(t, agentcfg.Agent{
		Name:         "codex-max",
		Family:       agentcfg.FamilyCodex,
		Model:        "gpt-5.6-terra",
		Effort:       "high",
		ReviewerName: "claude",
	})
	h := newHarness(t, func(cfg *Config) { cfg.Registry = reg })

	// Stored verbatim: the model stale duplicate sits behind the desired
	// value, the effort stale label is the only one of its prefix — both
	// padded, both must physically leave the store. The store returns labels
	// sorted, and a leading space sorts before letters, so the padded stale
	// model label is ordered BEFORE the desired one here.
	impl := h.newImpl("Padded stale labels",
		"role:programmer", "runtime:codex-max",
		"model:gpt-5.6-terra", " model:sonnet ",
		" effort:medium ",
	)
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "test"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	h.git.dirty[lease.Path] = true // no live window + WIP → respawn path

	h.pass()

	c := h.card(impl.ID) // read from the store: the survivor must not hide there
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("status = %s, want in_progress (respawned)", c.Status)
	}
	if n := countLabels(c.Labels, modelLabelPrefix); n != 1 {
		t.Fatalf("model label count = %d, want exactly 1: %v", n, c.Labels)
	}
	if n := countLabels(c.Labels, effortLabelPrefix); n != 1 {
		t.Fatalf("effort label count = %d, want exactly 1: %v", n, c.Labels)
	}
	if !hasLabel(c.Labels, "model:gpt-5.6-terra") || !hasLabel(c.Labels, "effort:high") {
		t.Fatalf("labels = %v, want model:gpt-5.6-terra and effort:high after the resume", c.Labels)
	}
	if hasLabel(c.Labels, "model:sonnet") || hasLabel(c.Labels, "effort:medium") {
		t.Fatalf("labels = %v, whitespace-padded stale label survived: removal must use the stored form", c.Labels)
	}
}

// TestReviewRuntimeRewriteRemovesWhitespacePaddedRuntimeLabel is the
// review-card half of the same regression: the runtime: label rewrite on
// dispatch must remove a whitespace-padded stale runtime label by its stored
// form. With impl runtime claude the re-derived reviewer is codex, so the
// padded " runtime:claude " is stale; removing it by its trimmed form would
// miss the exact match and leave two runtime labels on the card.
func TestReviewRuntimeRewriteRemovesWhitespacePaddedRuntimeLabel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil) // claude → reviewer codex

	impl := h.newImpl("Padded runtime on review", "role:programmer", "runtime:claude")
	h.submitImpl(impl)
	// Hand-create the review card with the stale runtime label stored with
	// surrounding whitespace, as bdd permits.
	review, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
		Title:     "Review " + impl.ID + ": padded runtime",
		Type:      bdd.CardTypeTask,
		Labels:    []string{"review-of:" + impl.ID, "role:qa", " runtime:claude "},
		CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	h.pass()

	rc := h.card(review.ID)
	if rc.Status != bdd.StatusInProgress {
		t.Fatalf("review status = %s, want in_progress", rc.Status)
	}
	if n := countLabels(rc.Labels, runtimeLabelPrefix); n != 1 {
		t.Fatalf("runtime label count = %d, want exactly 1: %v", n, rc.Labels)
	}
	if !hasLabel(rc.Labels, "runtime:codex") {
		t.Fatalf("review labels = %v, want runtime:codex after the rewrite", rc.Labels)
	}
	if hasLabel(rc.Labels, "runtime:claude") {
		t.Fatalf("review labels = %v, whitespace-padded stale runtime:claude survived: removal must use the stored form", rc.Labels)
	}
}

// TestFirstDispatchNeverOverwritesModelEffort pins acceptance 6 explicitly at
// the syncAgentLabels boundary: first dispatch only fills absent prefixes and
// leaves values a human put there before the card was first dispatched.
func TestFirstDispatchNeverOverwritesModelEffort(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Human-chosen config", "role:programmer", "runtime:claude", "model:custom-model", "effort:low")
	h.pass()

	c := h.card(impl.ID)
	if !hasLabel(c.Labels, "model:custom-model") || !hasLabel(c.Labels, "effort:low") {
		t.Fatalf("labels = %v, want the human's model:/effort: values untouched on first dispatch", c.Labels)
	}
	if hasLabel(c.Labels, "model:sonnet") || hasLabel(c.Labels, "effort:medium") {
		t.Fatalf("labels = %v, first dispatch overwrote human values with agent defaults", c.Labels)
	}
}
