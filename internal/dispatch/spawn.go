package dispatch

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/gitworktree"
	"orcha/internal/roles"
	"orcha/internal/tmux"
	"orcha/internal/tuipending"

	"github.com/apogeedev/bdd"
)

// sendPromptVerifyDeadline is the per-attempt JSONL wait budget passed to the
// conversation-based verifier when delivering prompts to claude/codex panes.
const sendPromptVerifyDeadline = 5 * time.Second

// fillSlots dispatches work into free concurrency slots in the documented
// queue order: implementation resumes, then open review cards, then the
// label-filtered ready queue (P0, bugs, rest). Review cards dispatch from the
// reconciliation pass's own collection — never from the filtered ready view —
// so implementation-card label filters cannot strand a review.
func (d *Dispatcher) fillSlots(ctx context.Context, acts passActions, ready []bdd.Card) {
	if d.paused.Load() {
		return
	}
	free := d.cfg.MaxActive - d.ActiveCount()

	for _, item := range acts.resumes {
		if free <= 0 {
			return
		}
		if d.startResume(ctx, item) {
			if item.kind == resumeReset {
				d.finishAgentReset(item.card.ID)
			}
			free--
		}
	}

	sortCards(acts.resetReviews)
	for _, c := range acts.resetReviews {
		if free <= 0 {
			return
		}
		if d.startReview(ctx, c, true) {
			d.finishAgentReset(c.ID)
			free--
		}
	}

	sortCards(acts.reviews)
	for _, c := range acts.reviews {
		if free <= 0 {
			return
		}
		if d.getWorker(c.ID) != nil {
			continue
		}
		if d.startReview(ctx, c, false) {
			free--
		}
	}

	sortCards(ready)
	for _, c := range ready {
		if free <= 0 {
			return
		}
		if reviewTargetOf(c) != "" {
			// Reviews only dispatch via acts.reviews; a review-of card in the
			// ready view (e.g. hand-created for a non-awaiting card) is not
			// dispatchable work.
			continue
		}
		if d.getWorker(c.ID) != nil {
			continue
		}
		if d.startImplementation(ctx, c) {
			free--
		}
	}
}

// startResume moves a resumable implementation back to in_progress (wip→wip;
// assignee and worktree retained — never through open) and spawns a fresh
// implementer window in the stored worktree.
func (d *Dispatcher) startResume(ctx context.Context, item resumeItem) bool {
	c := item.card
	role := roleOf(c)
	if role == "" {
		role = "programmer"
	}
	// A continuation sticks to the agent the card was launched with, unless a
	// human changed the runtime since: that choice is resolved once, like a
	// fresh launch. An OpenCode session continuation cannot switch agents.
	agent := d.launchedAgentOf(c)
	reset := item.kind == resumeReset
	override := item.kind != resumeContinue && hasLabel(c.Labels, RuntimeOverrideLabel)
	expected := runtimeOf(c)
	decided := c // as read before any usage lookup
	var requested *agentcfg.Agent
	if override || reset {
		requested = d.agentForRuntime(expected)
		agent = d.effectiveAgent(ctx, c.ID, requested)
		if reset {
			unlock := LockRuntime()
			defer unlock()
		}
		fresh, ok := d.runtimeUnchanged(ctx, decided)
		if !ok || (reset && !d.resetLaunchEligible(ctx, *fresh)) {
			return false
		}
		c = *fresh
	}
	if d.agentBackoffActive(agent) {
		return false
	}
	// A runtime label change between rounds only applies to the next run:
	// this is that run, so the model:/effort: labels must now follow the
	// agent actually being launched. The labels are display metadata —
	// launchOptions reads the agent config directly — so this is about the
	// dashboard chip, not the launch.
	if override || reset {
		if err := d.applyFallbackLabels(ctx, &c, requested, agent, true); err != nil {
			d.opFailed(ctx, c.ID, "labels", err)
			return false
		}
		if _, ok := d.runtimeUnchanged(ctx, decided); !ok {
			d.dropFallbackLabel(ctx, &c)
			return false
		}
	} else if err := d.syncAgentLabels(ctx, &c, agent, true); err != nil {
		d.opFailed(ctx, c.ID, "labels", err)
		return false
	}

	var lease gitworktree.Lease
	var err error
	if reset {
		lease.Path = c.Worktree
		info, statErr := os.Stat(lease.Path)
		if statErr != nil || !info.IsDir() {
			d.logger.Warn("reset.worktree_unavailable", "card", c.ID, "path", lease.Path, "err", statErr)
			return false
		}
	} else {
		lease, err = d.acquireLease(ctx, c)
		if err != nil {
			d.opFailed(ctx, c.ID, "worktree", err)
			return false
		}
		// Ownership is re-derived from git state on later passes.
		d.worktrees.Release(lease)
	}

	var prompt string
	switch item.kind {
	case resumeChanges:
		prompt, err = BuildResumePrompt(role, c.ID, item.reviewID, d.cfg.WorkspaceDir)
	case resumeRepair:
		prompt, err = BuildMergeRepairPrompt(role, c.ID, lease.PrimaryBranch, d.cfg.WorkspaceDir)
	case resumeContinue:
		prompt, err = BuildOpencodeContinuePrompt(role, c.ID, d.cfg.WorkspaceDir, item.opencodeAttempt)
	default:
		prompt, err = BuildRespawnPrompt(role, c.ID, d.cfg.WorkspaceDir)
	}
	if err != nil {
		d.logger.Error("resume.prompt_failed", slog.String("card", c.ID), slog.Any("err", err))
		return false
	}

	// Worktree setup can be slow too. From this check until the window exists
	// the runtime is locked, so an edit completed before now wins.
	if !reset {
		unlock := LockRuntime()
		defer unlock()
	}
	fresh, ok := d.decisionUnchanged(ctx, c)
	if !ok || (reset && !d.resetLaunchEligible(ctx, *fresh)) {
		if override {
			d.dropFallbackLabel(ctx, &c)
		}
		return false
	}

	if !reset && item.kind != resumeRespawn && item.kind != resumeContinue {
		// resumeRespawn and resumeContinue find the card already in_progress;
		// resumeContinue in particular keeps the card exactly as it is —
		// status, assignee and worktree all untouched.
		status := bdd.StatusInProgress
		if _, err := d.store.UpdateCard(ctx, c.ID, bdd.UpdateCard{Status: &status}); err != nil {
			d.logger.Error("resume.status_failed", slog.String("card", c.ID), slog.Any("err", err))
			return false
		}
	}
	if c.Worktree != lease.Path {
		if _, err := d.store.UpdateCard(ctx, c.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
			d.logger.Warn("resume.worktree_persist_failed", slog.String("card", c.ID), slog.Any("err", err))
		}
	}

	if item.kind == resumeContinue {
		if err := d.spawnOpencodeContinuation(ctx, c, role, agent, lease.Path, prompt, item); err != nil {
			d.opFailed(ctx, c.ID, "spawn", err)
			return false
		}
		// Only a launch that actually happened earns its attempt: this is
		// the sole place the cooldown advances and the pending flag clears.
		// A pass that never reaches here (paused, no free slot, agent
		// backoff, a spawn error above) leaves the owed continuation exactly
		// as it was, so the next pass retries it rather than losing it.
		count, nextAt := d.commitOpencodeContinue(ctx, c.ID, item.opencodeSourceID, d.now())
		d.logger.Info("opencode.continue",
			slog.String("card", c.ID),
			slog.String("session", item.opencodeSessionID),
			slog.String("reason", item.opencodeReason),
			slog.Int("attempt", count),
			slog.Time("next_allowed", nextAt),
		)
	} else {
		adopted, err := d.spawnWorker(ctx, c, role, agent, lease.Path, prompt, workerImplementer)
		if err != nil {
			d.opFailed(ctx, c.ID, "spawn", err)
			return false
		}
		// An adopted window predates this decision: the override is still owed.
		override = override && !adopted
	}
	d.opSucceeded(c.ID, "spawn")
	if override {
		d.consumeRuntimeOverride(ctx, decided)
	}
	d.logger.Info("resume.started", slog.String("card", c.ID), slog.Int("kind", int(item.kind)))
	return true
}

// startImplementation claims a ready implementation card (atomically; a lost
// race is silently skipped), persists its worktree, and spawns the
// implementer. The claim happens strictly before the agent window exists.
func (d *Dispatcher) startImplementation(ctx context.Context, c bdd.Card) bool {
	role, requested, err := d.resolveRoleRuntime(ctx, &c)
	if err != nil {
		d.opFailed(ctx, c.ID, "classify", err)
		return false
	}
	decided := c // as read before the usage lookup
	agent := d.effectiveAgent(ctx, c.ID, requested)
	if d.agentBackoffActive(agent) {
		return false
	}
	// The usage lookup can be slow: a runtime edit made meanwhile voids this
	// decision, and the next pass makes a new one.
	// resolveRoleRuntime may have just added the runtime: label.
	decided.Labels = c.Labels
	fresh, ok := d.runtimeUnchanged(ctx, decided)
	if !ok {
		return false
	}
	c = *fresh
	override := hasLabel(c.Labels, RuntimeOverrideLabel)
	if err := d.applyFallbackLabels(ctx, &c, requested, agent, override); err != nil {
		d.opFailed(ctx, c.ID, "labels", err)
		return false
	}

	claimed, err := d.store.ClaimCard(ctx, c.ID, agent.Name)
	if err != nil {
		if errors.Is(err, bdd.ErrClaimed) {
			return false
		}
		d.opFailed(ctx, c.ID, "claim", err)
		return false
	}
	fellBack := agent.Name != requested.Name
	if !sameRuntimeChoice(*claimed, decided) {
		d.abandonClaim(ctx, claimed, fellBack)
		return false
	}

	lease, err := d.acquireLease(ctx, c)
	if err != nil {
		// The card stays claimed; the next pass releases it (no window, no
		// recoverable work) or escalates on repeated failure.
		d.opFailed(ctx, c.ID, "worktree", err)
		return false
	}
	d.worktrees.Release(lease)
	if _, err := d.store.UpdateCard(ctx, c.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		d.logger.Warn("card.worktree_persist_failed", slog.String("card", c.ID), slog.Any("err", err))
	}

	prompt, err := BuildImplementerKickoffPrompt(role, c.ID, d.cfg.WorkspaceDir)
	if err != nil {
		d.logger.Error("kickoff.prompt_failed", slog.String("card", c.ID), slog.Any("err", err))
		return false
	}
	unlock := LockRuntime()
	defer unlock()
	if fresh, ok := d.decisionUnchanged(ctx, c); !ok {
		if fresh != nil {
			d.abandonClaim(ctx, fresh, fellBack)
		}
		return false
	}
	adopted, err := d.spawnWorker(ctx, c, role, agent, lease.Path, prompt, workerImplementer)
	if err != nil {
		d.opFailed(ctx, c.ID, "spawn", err)
		return false
	}
	d.opSucceeded(c.ID, "spawn")
	if override && !adopted {
		d.consumeRuntimeOverride(ctx, decided)
	}
	d.logger.Info("impl.dispatched",
		slog.String("card", c.ID),
		slog.String("role", role),
		slog.String("agent", agent.Name),
	)
	return true
}

// startReview claims an open review card and spawns the reviewer inside the
// implementation's worktree. Because review dispatch bypasses bdd's
// label-filtered ready view, the readiness conditions that view would have
// enforced are re-checked here against a fresh full-fat read.
func (d *Dispatcher) startReview(ctx context.Context, stale bdd.Card, reset bool) bool {
	fresh, err := d.store.GetCard(ctx, stale.ID)
	if err != nil {
		d.opFailed(ctx, stale.ID, "review-target", err)
		return false
	}
	c := *fresh
	if reset {
		if !d.resetLaunchEligible(ctx, c) {
			return false
		}
	} else if c.Status != bdd.StatusOpen || c.Assignee != "" || hasLabel(c.Labels, humanLabel) {
		return false
	}
	for _, p := range c.Parents {
		if bdd.BuiltinStatusCategories[p.Status] != bdd.StatusCategoryDone {
			// A parent edge someone wired onto the review still gates it,
			// exactly as bdd's readiness predicate would.
			return false
		}
	}

	implID := reviewTargetOf(c)
	impl, err := d.store.GetCard(ctx, implID)
	if err != nil {
		d.opFailed(ctx, c.ID, "review-target", err)
		return false
	}

	role := roleOf(c)
	if role == "" {
		role = d.reviewerRoleFor(roleOf(*impl))
	}
	// The reviewer is re-derived from the implementation card's CURRENT
	// runtime label, not this review card's own: the card is reused across
	// rounds, so its runtime: label goes stale the moment the implementation
	// is upgraded mid-review. startReview is the single choke point every
	// round passes through (first and reopened alike), so one idempotent
	// rewrite here covers them all without a second code path in the reopen
	// branch.
	want := d.reviewerRuntimeFor(*impl)
	requested := d.agentForRuntime(want)
	agent := d.effectiveAgent(ctx, c.ID, requested)
	if d.agentBackoffActive(agent) {
		return false
	}
	// A runtime edit on the implementation during the usage lookup voids this
	// decision.
	impl, err = d.store.GetCard(ctx, implID)
	if err != nil {
		d.opFailed(ctx, c.ID, "review-target", err)
		return false
	}
	if d.reviewerRuntimeFor(*impl) != want {
		return false
	}
	cwd := strings.TrimSpace(impl.Worktree)
	if cwd == "" {
		cwd = d.cfg.ProjectDir
	}

	// The rewrite must precede ClaimCard so the spawned reviewer reads a card
	// that already carries its own correct runtime. A crash in between is
	// safe: the next pass recomputes the same value and finds nothing to
	// change.
	if err := d.setLabelValue(ctx, &c, runtimeLabelPrefix, want); err != nil {
		d.opFailed(ctx, c.ID, "review-runtime", err)
		return false
	}
	// Review cards are daemon-owned, so model:/effort: are rewritten on every
	// dispatch to describe the reviewer being launched.
	if err := d.applyFallbackLabels(ctx, &c, requested, agent, true); err != nil {
		d.opFailed(ctx, c.ID, "labels", err)
		return false
	}

	if !reset {
		if _, err := d.store.ClaimCard(ctx, c.ID, agent.Name); err != nil {
			if errors.Is(err, bdd.ErrClaimed) {
				return false
			}
			d.opFailed(ctx, c.ID, "claim", err)
			return false
		}
	}

	prompt, err := BuildReviewerKickoffPrompt(role, c.ID, implID, d.cfg.WorkspaceDir)
	if err != nil {
		d.logger.Error("review.prompt_failed", slog.String("review", c.ID), slog.Any("err", err))
		return false
	}
	unlock := LockRuntime()
	defer unlock()
	impl, err = d.store.GetCard(ctx, implID)
	if err != nil || d.reviewerRuntimeFor(*impl) != want {
		if err != nil {
			d.opFailed(ctx, c.ID, "review-target", err)
		}
		if !reset {
			if _, err := d.store.ReleaseCard(ctx, c.ID, "", "orcha: runtime changed during launch; released for a new decision"); err != nil {
				d.opFailed(ctx, c.ID, "release", err)
			}
		}
		return false
	}
	if reset {
		fresh, ok := d.decisionUnchanged(ctx, c)
		if !ok || !d.resetLaunchEligible(ctx, *fresh) {
			return false
		}
	}

	if _, err := d.spawnWorker(ctx, c, role, agent, cwd, prompt, workerReviewer); err != nil {
		d.opFailed(ctx, c.ID, "spawn", err)
		return false
	}
	d.opSucceeded(c.ID, "spawn")
	d.logger.Info("review.dispatched",
		slog.String("review", c.ID),
		slog.String("impl", implID),
		slog.String("agent", agent.Name),
	)
	return true
}

// sameRuntimeChoice reports whether no runtime change separates the two reads
// of a card.
func sameRuntimeChoice(a, b bdd.Card) bool {
	return runtimeOf(a) == runtimeOf(b) && runtimeEditOf(a) == runtimeEditOf(b)
}

// runtimeUnchanged re-reads the card and reports whether its runtime choice is
// still that of decided. The card is nil only when the read failed.
func (d *Dispatcher) runtimeUnchanged(ctx context.Context, decided bdd.Card) (*bdd.Card, bool) {
	fresh, err := d.store.GetCard(ctx, decided.ID)
	if err != nil {
		d.opFailed(ctx, decided.ID, "runtime-recheck", err)
		return nil, false
	}
	if !sameRuntimeChoice(*fresh, decided) {
		d.logger.Info("launch.runtime_changed", slog.String("card", decided.ID))
		return fresh, false
	}
	return fresh, true
}

// decisionUnchanged is runtimeUnchanged for the final check before a spawn: it
// also compares the fallback record and override marker with those of decided,
// the card as the launch decision left it. That also catches some edits made
// directly with the bdd CLI, which write no runtime-edit: label.
func (d *Dispatcher) decisionUnchanged(ctx context.Context, decided bdd.Card) (*bdd.Card, bool) {
	fresh, ok := d.runtimeUnchanged(ctx, decided)
	if !ok {
		return fresh, false
	}
	if fallbackAgentOf(*fresh) != fallbackAgentOf(decided) ||
		hasLabel(fresh.Labels, RuntimeOverrideLabel) != hasLabel(decided.Labels, RuntimeOverrideLabel) {
		d.logger.Info("launch.runtime_changed", slog.String("card", decided.ID))
		return fresh, false
	}
	return fresh, true
}

// dropFallbackLabel discards a fallback record written for a launch that a
// concurrent runtime edit voided.
func (d *Dispatcher) dropFallbackLabel(ctx context.Context, c *bdd.Card) {
	if err := d.removeLabelsWithPrefix(ctx, c, fallbackAgentLabelPrefix); err != nil {
		d.opFailed(ctx, c.ID, "labels", err)
	}
}

// abandonClaim undoes a claim whose launch decision is stale. fellBack means
// model:/effort: show the fallback agent; they are cleared so the next launch
// cannot keep them.
func (d *Dispatcher) abandonClaim(ctx context.Context, c *bdd.Card, fellBack bool) {
	if fellBack {
		for _, p := range []string{modelLabelPrefix, effortLabelPrefix} {
			if err := d.removeLabelsWithPrefix(ctx, c, p); err != nil {
				d.opFailed(ctx, c.ID, "labels", err)
			}
		}
	}
	d.dropFallbackLabel(ctx, c)
	if _, err := d.store.ReleaseCard(ctx, c.ID, "", "orcha: runtime changed during launch; released for a new decision"); err != nil {
		d.opFailed(ctx, c.ID, "release", err)
	}
}

// consumeRuntimeOverride clears the override marker once its launch happened.
// A newer runtime edit keeps the marker for the launch after.
func (d *Dispatcher) consumeRuntimeOverride(ctx context.Context, decided bdd.Card) {
	id := decided.ID
	fresh, ok := d.runtimeUnchanged(ctx, decided)
	if !ok {
		return
	}
	for _, l := range fresh.Labels {
		if strings.EqualFold(strings.TrimSpace(l), RuntimeOverrideLabel) {
			if _, err := d.store.RemoveLabel(ctx, id, l); err != nil {
				d.logger.Warn("launch.override_clear_failed", slog.String("card", id), slog.Any("err", err))
			}
		}
	}
}

// resolveRoleRuntime returns the card's role and agent. role:/runtime: labels
// are authoritative; the LLM classifier runs only when either is missing, and
// its choice is persisted as labels so classification happens at most once
// per card.
func (d *Dispatcher) resolveRoleRuntime(ctx context.Context, c *bdd.Card) (string, *agentcfg.Agent, error) {
	role := roleOf(*c)
	runtimeName := runtimeOf(*c)

	var agent *agentcfg.Agent
	if role != "" && runtimeName != "" {
		agent = d.agentForRuntime(runtimeName)
	} else {
		available, err := d.discoverer.Discover(ctx)
		if err != nil {
			return "", nil, fmt.Errorf("discover roles: %w", err)
		}
		pickedRole, pickedAgent, err := d.classifier.Classify(ctx, c.Title, c.Description, available)
		if err != nil {
			return "", nil, fmt.Errorf("classify: %w", err)
		}

		if role == "" {
			role = pickedRole
			if _, err := d.store.AddLabel(ctx, c.ID, roleLabelPrefix+role); err != nil {
				return "", nil, fmt.Errorf("persist role label: %w", err)
			}
			c.Labels = append(c.Labels, roleLabelPrefix+role)
		}
		agent = pickedAgent
		if runtimeName != "" {
			agent = d.agentForRuntime(runtimeName)
		} else {
			if agent == nil {
				agent = d.cfg.Registry.Default()
			}
			if _, err := d.store.AddLabel(ctx, c.ID, runtimeLabelPrefix+agent.Name); err != nil {
				return "", nil, fmt.Errorf("persist runtime label: %w", err)
			}
			c.Labels = append(c.Labels, runtimeLabelPrefix+agent.Name)
		}
	}

	if err := d.syncAgentLabels(ctx, c, agent, false); err != nil {
		return "", nil, err
	}
	return role, agent, nil
}

// reviewerRuntimeFor derives the reviewer runtime for an implementation card
// from the agent it was launched with (fallback-agent:, else its CURRENT
// runtime: label): the configured reviewer of that agent, or
// the registry default when the agent names no reviewer. It mirrors
// createReviewCard's first-round derivation so a re-derived value recomputes
// exactly what the card was created with, unless the implementation's runtime
// changed in between.
func (d *Dispatcher) reviewerRuntimeFor(impl bdd.Card) string {
	want := strings.ToLower(strings.TrimSpace(d.launchedAgentOf(impl).ReviewerName))
	if want == "" {
		want = strings.ToLower(d.cfg.Registry.Default().Name)
	}
	return want
}

// setLabelValue makes the card carry exactly one label with the given prefix
// and the value want, replacing every other label with that prefix. It is a
// no-op when want is empty (an empty config value writes nothing and removes
// nothing) and when the card already carries exactly one such label with
// that value. EVERY label with the prefix is inspected, not just the first:
// the first match carrying the wanted value must not hide a stale duplicate
// behind it (e.g. model:<want> followed by model:<old>), or normalization
// would leave two labels on the card. The first label already carrying the
// wanted value is kept as the canonical one; everything else with the prefix
// is removed. Matching is case-insensitive like every other label read — but
// only the comparison folds and trims: bdd stores labels verbatim and its
// label removal is an exact match, so both the stale labels passed to
// RemoveLabel and the canonical label kept on the card must keep their
// original stored form, or a stored ' model:old ' would be recognized as
// stale yet survive removal while the local copy silently drops it.
func (d *Dispatcher) setLabelValue(ctx context.Context, c *bdd.Card, prefix, want string) error {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return nil
	}
	var stale []string
	canonical := false
	kept := make([]string, 0, len(c.Labels))
	for _, l := range c.Labels {
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), prefix) {
			kept = append(kept, l)
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(l)), prefix))
		if !canonical && v == want {
			canonical = true
			kept = append(kept, l)
			continue
		}
		if !slices.Contains(stale, l) {
			stale = append(stale, l)
		}
	}
	if canonical && len(stale) == 0 {
		return nil
	}
	for _, l := range stale {
		if _, err := d.store.RemoveLabel(ctx, c.ID, l); err != nil {
			return fmt.Errorf("replace %s label: %w", strings.TrimSuffix(prefix, ":"), err)
		}
	}
	if canonical {
		c.Labels = kept
		return nil
	}
	if _, err := d.store.AddLabel(ctx, c.ID, prefix+want); err != nil {
		return fmt.Errorf("replace %s label: %w", strings.TrimSuffix(prefix, ":"), err)
	}
	c.Labels = append(kept, prefix+want)
	return nil
}

// replaceAgentLabels makes model:/effort: describe exactly agent after an agent
// switch: a field the agent leaves unset loses the previous agent's label.
func (d *Dispatcher) replaceAgentLabels(ctx context.Context, c *bdd.Card, agent *agentcfg.Agent) error {
	if agent.Model == "" {
		if err := d.removeLabelsWithPrefix(ctx, c, modelLabelPrefix); err != nil {
			return err
		}
	}
	if agent.Effort == "" {
		if err := d.removeLabelsWithPrefix(ctx, c, effortLabelPrefix); err != nil {
			return err
		}
	}
	return d.syncAgentLabels(ctx, c, agent, true)
}

func (d *Dispatcher) removeLabelsWithPrefix(ctx context.Context, c *bdd.Card, prefix string) error {
	var stale, kept []string
	for _, l := range c.Labels {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), prefix) {
			stale = append(stale, l)
		} else {
			kept = append(kept, l)
		}
	}
	for _, l := range stale {
		if _, err := d.store.RemoveLabel(ctx, c.ID, l); err != nil {
			return fmt.Errorf("remove %s label: %w", strings.TrimSuffix(prefix, ":"), err)
		}
	}
	c.Labels = kept
	return nil
}

// syncAgentLabels aligns the card's model:/effort: labels with the agent
// actually being launched.
//
// With overwrite=false it keeps the first-dispatch contract of the old
// persistAgentLabels: only fill an absent prefix, never touch a value a
// human (or a previous round) put there. With overwrite=true — resumes, the
// run on which a between-rounds runtime change takes effect — a stale value
// is replaced so the card ends up with exactly one label per prefix matching
// the newly launched agent. An empty agent.Model or agent.Effort writes
// nothing and removes nothing; a known agent switch uses replaceAgentLabels.
func (d *Dispatcher) syncAgentLabels(ctx context.Context, c *bdd.Card, agent *agentcfg.Agent, overwrite bool) error {
	if agent == nil {
		return nil
	}
	if overwrite {
		if err := d.setLabelValue(ctx, c, modelLabelPrefix, agent.Model); err != nil {
			return err
		}
		return d.setLabelValue(ctx, c, effortLabelPrefix, agent.Effort)
	}
	if modelOf(*c) == "" && agent.Model != "" {
		if _, err := d.store.AddLabel(ctx, c.ID, modelLabelPrefix+agent.Model); err != nil {
			return fmt.Errorf("persist model label: %w", err)
		}
		c.Labels = append(c.Labels, modelLabelPrefix+agent.Model)
	}
	if effortOf(*c) == "" && agent.Effort != "" {
		if _, err := d.store.AddLabel(ctx, c.ID, effortLabelPrefix+agent.Effort); err != nil {
			return fmt.Errorf("persist effort label: %w", err)
		}
		c.Labels = append(c.Labels, effortLabelPrefix+agent.Effort)
	}
	return nil
}

// spawnWorker creates the agent window and starts its bootstrap. The card is
// already claimed; the window is the disposable part. adopted reports that a
// window already existed, so agent was not launched. Callers hold LockRuntime.
func (d *Dispatcher) spawnWorker(ctx context.Context, c bdd.Card, role string, agent *agentcfg.Agent, cwd, prompt string, kind workerKind) (adopted bool, err error) {
	runtimeName := familyRuntime(agent.Family)
	correlationID := ""
	if runtimeName == agentruntime.Opencode {
		if d.cfg.OpencodeCorrelationID != nil {
			correlationID = d.cfg.OpencodeCorrelationID(c)
		} else {
			correlationID = defaultOpencodeCorrelationID(c.ID)
		}
	}
	window, err := d.tmux.SpawnAgent(
		ctx,
		d.cfg.Session,
		runtimeName,
		prompt,
		role,
		c.ID,
		c.Title,
		c.Description,
		shortDescription(c.Title),
		cwd,
		agent.ClaudePermMode,
		agent.CodexPermMode,
		d.launchOptions(agent, correlationID),
	)
	if err != nil {
		if errors.Is(err, tmux.ErrWindowExists) && window != "" {
			// A window for this card already exists (daemon restart mid-work).
			// Adopt it instead of spawning a duplicate; the watchdog recycles
			// it if it turns out to be dead.
			d.trackWorker(&worker{cardID: c.ID, window: window, role: role, agent: d.windowAgentOf(c), kind: kind})
			return true, nil
		}
		return false, fmt.Errorf("spawn agent window: %w", err)
	}
	d.recordLaunchedAgent(ctx, c.ID, agent)

	w := &worker{cardID: c.ID, window: window, role: role, agent: agent, kind: kind}
	d.startBootstrap(ctx, w, cwd, prompt, correlationID)
	return false, nil
}

// spawnOpencodeContinuation creates the new implementer window for a
// resumeContinue item: it launches `opencode --session <id>` against the
// session item resolved, reusing item's correlation ID rather than minting a
// fresh one (WaitForOpencodeCaptureUserTurn pins verification to that exact
// correlation ID unchanged). Once the window exists, the resolved capture is
// moved onto it via TransferOpencodeCapture — this MUST happen instead of
// leaving the fresh sentinel SpawnAgent registers for the new window in
// place, because a second capture would try to claim a session another row
// already holds and would lose the part.rowid ingest cursor. The transfer's
// INSERT OR REPLACE overwrites that fresh sentinel outright.
func (d *Dispatcher) spawnOpencodeContinuation(ctx context.Context, c bdd.Card, role string, agent *agentcfg.Agent, cwd, prompt string, item resumeItem) error {
	opts := d.launchOptions(agent, item.opencodeCorrelationID)
	opts.OpencodeSessionID = item.opencodeSessionID

	// Sampled before SpawnAgent (which samples its own, later, baseline
	// internally) so it is always a safe lower bound for the new user turn's
	// timestamp; TransferOpencodeCapture uses it to bound the needle scan to
	// the new turn.
	newBaseline := d.now()

	window, err := d.tmux.SpawnAgent(
		ctx,
		d.cfg.Session,
		agentruntime.Opencode,
		prompt,
		role,
		c.ID,
		c.Title,
		c.Description,
		shortDescription(c.Title),
		cwd,
		agent.ClaudePermMode,
		agent.CodexPermMode,
		opts,
	)
	adopted := false
	if err != nil {
		if errors.Is(err, tmux.ErrWindowExists) && window != "" {
			// A window for this card already exists (daemon restart mid-work
			// on this very continuation). It may predate SpawnAgent entirely
			// (an earlier process died before transfer/mark ran) or postdate
			// it (died between transfer succeeding and the mark persisting).
			// Fall through to bindOpencodeContinuationWindow, which checks
			// which of those happened and only does the remaining work -
			// never re-claims a window whose transfer+mark already
			// completed as though this were a fresh launch.
			adopted = true
		} else {
			return fmt.Errorf("spawn opencode continuation window: %w", err)
		}
	}

	if err := d.bindOpencodeContinuationWindow(ctx, c.ID, window, item, newBaseline); err != nil {
		return err
	}

	w := &worker{cardID: c.ID, window: window, role: role, agent: agent, kind: workerImplementer}
	if adopted {
		d.trackWorker(w)
	} else {
		d.recordLaunchedAgent(ctx, c.ID, agent)
		d.startBootstrap(ctx, w, cwd, prompt, item.opencodeCorrelationID)
	}
	return nil
}

// bindOpencodeContinuationWindow ensures window carries the resolved OpenCode
// capture (and ingest cursor) transferred from item.opencodeOldWindowID, and
// that the triggering source event is durably marked launched, tearing the
// window down and returning an error if either step cannot be completed.
//
// It is idempotent so it is safe to call both for a window this call just
// spawned (never transferred yet) and for one adopted after ErrWindowExists
// (which may have been left by an earlier process at any point between "not
// transferred yet" and "transferred and marked, but died before this
// process's caller learned that"): it first checks whether window already
// carries the target session's resolved capture, via
// LatestResolvedOpencodeCapture, before attempting TransferOpencodeCapture -
// a second transfer attempt would find no row left under the now-empty old
// window and fail spuriously. Marking launched is itself idempotent on the
// store side, so it is always attempted once the capture is confirmed bound.
func (d *Dispatcher) bindOpencodeContinuationWindow(ctx context.Context, cardID, window string, item resumeItem, newBaseline time.Time) error {
	transferred := false
	if d.cfg.OpencodeSessions != nil {
		if cap, found, err := d.cfg.OpencodeSessions.LatestResolvedOpencodeCapture(ctx, cardID); err == nil && found {
			transferred = cap.WindowID == window && cap.SessionID == item.opencodeSessionID
		}
	}

	if !transferred && d.cfg.OpencodeSessions != nil {
		if err := d.cfg.OpencodeSessions.TransferOpencodeCapture(ctx, item.opencodeOldWindowID, window, newBaseline); err != nil {
			// The transfer is mandatory: without it the window keeps whatever
			// fresh sentinel SpawnAgent registered instead of the resolved
			// session, so readiness can never verify and the ingest cursor is
			// lost. Tear the window down (including that sentinel) and fail
			// the launch so the caller leaves the continuation pending -
			// commitOpencodeContinue is never reached, and the next pass
			// retries against the still-untouched old capture.
			d.killWindow(ctx, window)
			return fmt.Errorf("transfer opencode capture from %s to %s: %w", item.opencodeOldWindowID, window, err)
		}
	}

	if d.cfg.TurnFinishEvents != nil {
		if err := d.cfg.TurnFinishEvents.MarkOpencodeContinueLaunched(ctx, cardID, item.opencodeSourceID, newBaseline); err != nil {
			// The durable launched marker is what lets a later pass or a
			// restart tell "claimed but launch still owed" apart from
			// "already launched for this source event" (see
			// recoverOpencodeContinuePending). A window is worthless without
			// it: leaving the window up would let the source event's claim
			// survive while nothing durably records that it was spent, so a
			// later pass would launch a second continuation from the same
			// stop event alongside this one. Tear the window down and fail
			// the launch instead, exactly like a transfer failure above, so
			// the continuation stays pending and the next pass retries
			// against the still-untouched old capture.
			//
			// The transfer above already moved (or previously found already
			// moved) the resolved capture onto window, so it is now the ONLY
			// copy - the old window's row was deleted as part of that move.
			// killWindow's normal capture cleanup would delete it too,
			// leaving the card with no recoverable session at all. Use
			// killWindowKeepingCapture instead: it tears down only the tmux
			// window, leaving the capture row in place under window's ID for
			// the next pass to transfer onward.
			d.killWindowKeepingCapture(ctx, window)
			return fmt.Errorf("mark opencode continuation launched for source %s: %w", item.opencodeSourceID, err)
		}
	}

	return nil
}

// defaultOpencodeCorrelationID returns the opaque ID used as the OpenCode session title when no OpencodeCorrelationID hook is configured. Its only
// contract is uniqueness per spawn: the capture sentinel binds the launched
// session by exact title match, so a stale session from an earlier spawn of
// the same card must never share the ID.
func defaultOpencodeCorrelationID(cardID string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("orcha-%s-%d", cardID, time.Now().UnixNano())
	}
	return fmt.Sprintf("orcha-%s-%s", cardID, hex.EncodeToString(b[:]))
}

func (d *Dispatcher) trackWorker(w *worker) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.workers[w.cardID] = w
	delete(d.exitExcused, w.cardID) // an excuse covers only the window it was granted for
}

func (d *Dispatcher) startBootstrap(ctx context.Context, w *worker, cwd, prompt, correlationID string) {
	ctx, cancel := context.WithCancelCause(ctx)
	w.spawning = true
	w.cancelBootstrap = cancel
	d.trackWorker(w)
	d.spawns.Add(1)
	go func() {
		defer cancel(nil)
		d.bootstrap(ctx, w, cwd, prompt, correlationID)
	}()
}

// bootstrap waits for the fresh window to become interactive and delivers the
// kickoff prompt when the runtime expects it after launch. On failure the
// window is recycled; the claimed card is recovered by the next
// reconciliation pass.
func (d *Dispatcher) bootstrap(ctx context.Context, w *worker, cwd, prompt, correlationID string) {
	defer d.spawns.Done()
	defer func() {
		d.mu.Lock()
		w.spawning = false
		d.mu.Unlock()
	}()
	runtimeName := familyRuntime(w.agent.Family)

	if err := d.waitUntilReady(ctx, w.window, runtimeName, cwd, correlationID, prompt); err != nil {
		if errors.Is(context.Cause(ctx), errResetBootstrap) {
			return
		}
		// A bootstrap-time provider failure (the very first request 429s, or
		// the configured model is unavailable) surfaces as a readiness
		// timeout. The structured error says what actually happened, so it
		// takes precedence and owns the window teardown.
		if d.handleOpencodeRuntimeErrors(ctx, w.cardID, w) {
			return
		}
		var rateLimited *runtimeRateLimitError
		if errors.As(err, &rateLimited) {
			d.excuseWorkerExit(w.cardID)
			d.setBackoff(runtimeName, rateLimited.status.NextRetry)
			d.logger.Warn("bootstrap.rate_limited",
				slog.String("card", w.cardID),
				slog.String("runtime", string(runtimeName)),
				slog.Time("retry_at", rateLimited.status.NextRetry),
			)
		} else {
			d.logger.Error("bootstrap.not_ready",
				slog.String("card", w.cardID),
				slog.String("window", w.window),
				slog.Any("err", err),
			)
		}
		d.killWindow(ctx, w.window)
		d.removeWorker(w.cardID)
		return
	}

	if runtimeName.KickoffDelivery() != agentruntime.KickoffAtLaunch {
		if err := d.sendPrompt(ctx, w, cwd, prompt); err != nil {
			if errors.Is(context.Cause(ctx), errResetBootstrap) {
				return
			}
			d.logger.Error("bootstrap.kickoff_failed",
				slog.String("card", w.cardID),
				slog.String("window", w.window),
				slog.Any("err", err),
			)
			d.killWindow(ctx, w.window)
			d.removeWorker(w.cardID)
			return
		}
	}
}

// sendPrompt delivers a follow-up prompt to a running agent window, using
// JSONL-based delivery verification for Claude/Codex when enabled. OpenCode
// kickoff is verified during readiness because it is delivered at launch.
func (d *Dispatcher) sendPrompt(ctx context.Context, w *worker, cwd, prompt string) error {
	runtimeName := familyRuntime(w.agent.Family)
	if d.cfg.SendVerifiedPrompts && (runtimeName == agentruntime.Claude || runtimeName == agentruntime.Codex) && cwd != "" {
		baseline := time.Now()
		needle := conversation.PasteNeedle(prompt)
		verify := conversation.WaitForUserTurn
		if runtimeName == agentruntime.Codex {
			verify = conversation.WaitForCodexUserTurn
		}
		return d.tmux.SendPromptVerified(ctx, d.cfg.Session, w.window, prompt, func(ctx context.Context) (bool, error) {
			return verify(ctx, cwd, baseline, needle, sendPromptVerifyDeadline)
		})
	}
	return d.tmux.SendPrompt(ctx, d.cfg.Session, w.window, prompt)
}

func (d *Dispatcher) readyTimeout(runtimeName agentruntime.Name) time.Duration {
	if d.cfg.ReadyTimeout > 0 {
		return d.cfg.ReadyTimeout
	}
	if runtimeName == agentruntime.Opencode {
		return agentruntime.DefaultOpencodeReadyTimeout
	}
	return DefaultReadyTimeout
}

// waitUntilReady polls the fresh window until the runtime shows an
// interactive prompt, a rate-limit dialog appears, or the ready timeout
// elapses.
func (d *Dispatcher) waitUntilReady(ctx context.Context, window string, runtimeName agentruntime.Name, cwd, correlationID, prompt string) error {
	timeout := d.readyTimeout(runtimeName)
	deadline := d.now().Add(timeout)
	var lastErr error

	for {
		if d.now().After(deadline) {
			if lastErr != nil {
				return fmt.Errorf("timeout after %s: %w", timeout, lastErr)
			}
			return fmt.Errorf("timeout after %s waiting for prompt", timeout)
		}

		state, err := d.tmux.InspectWindow(ctx, d.cfg.Session, window, defaultReadyCaptureLines)
		switch {
		case err == nil:
			family := agentcfg.FamilyClaude
			if runtimeName == agentruntime.Codex {
				family = agentcfg.FamilyCodex
			} else if runtimeName == agentruntime.Opencode {
				family = agentcfg.FamilyOpencode
			}
			if status, ok := detectRuntimeRateLimit(family, state.Pane, d.now()); ok {
				return &runtimeRateLimitError{runtime: agentruntime.OrDefault(runtimeName), status: status, pane: state.Pane}
			}
			if runtimeName == agentruntime.Opencode {
				ready, verifyErr := runtimeName.IsReadyWithVerification(ctx, state.CurrentCommand, state.Pane, window, cwd, correlationID, prompt, d.cfg.OpencodeReadinessVerifier)
				if verifyErr != nil {
					lastErr = fmt.Errorf("verify OpenCode user turn: %w", verifyErr)
				} else if ready {
					return nil
				}
				// A verified user turn is authoritative: agent output may naturally
				// start with an error-like word. Only scan pane text for CLI startup
				// errors while verification has not established readiness.
				if opencodeStartupFailure(state.Pane) {
					return fmt.Errorf("bootstrap failed before ready: runtime=%s output=%q", runtimeName, summarizePane(state.Pane))
				}
			} else if runtimeName.IsReady(state.CurrentCommand, state.Pane) {
				return nil
			}
			if strings.TrimSpace(state.Pane) != "" && !runtimeName.IsLive(state.CurrentCommand, state.Pane) {
				return fmt.Errorf("bootstrap failed before ready: runtime=%s foreground command=%q output=%q", runtimeName, strings.TrimSpace(state.CurrentCommand), summarizePane(state.Pane))
			}
		default:
			if errors.Is(err, tmux.ErrWindowNotFound) {
				return fmt.Errorf("bootstrap failed before ready: %w", err)
			}
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.cfg.ReadyPollInterval):
		}
	}
}

// opencodeStartupFailure detects CLI errors before the durable database turn
// appears. It intentionally inspects only error-prefixed output so ordinary
// agent conversation cannot be mistaken for a launch failure.
func opencodeStartupFailure(pane string) bool {
	for _, line := range strings.Split(pane, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(line, "error:") || strings.HasPrefix(line, "fatal:") || strings.HasPrefix(line, "failed to start") {
			return true
		}
	}
	return false
}

func summarizePane(out string) string {
	const maxLen = 120
	trimmed := strings.Join(strings.Fields(strings.TrimSpace(out)), " ")
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[:maxLen-3] + "..."
}

// adoptWindow registers (or refreshes) the worker entry for a live window and
// supervises it: rate-limit dialogs and frozen panes recycle the window so
// the recovery table can act on the durable state next pass.
func (d *Dispatcher) adoptWindow(ctx context.Context, c bdd.Card, window string, kind workerKind) {
	d.mu.Lock()
	w, ok := d.workers[c.ID]
	if !ok || w.window != window {
		w = &worker{
			cardID: c.ID,
			window: window,
			role:   roleOf(c),
			agent:  d.windowAgentOf(c),
			kind:   kind,
		}
		d.workers[c.ID] = w
	}
	d.mu.Unlock()

	d.superviseWorker(ctx, c, w)
}

// superviseWorker samples the worker's pane for rate-limit dialogs and
// stuck-pane staleness (the watchdog). Recycling only kills the window; the
// card's durable state drives what happens next. A Claude worker on its usage
// limit is never recycled: it waits for quota and is continued in place.
func (d *Dispatcher) superviseWorker(ctx context.Context, c bdd.Card, w *worker) {
	// The visible pane is sampled before any branch that can recycle the
	// window. A worker waiting on a human is never recycled, whatever the
	// scrollback or structured events say; those are acted on once the prompt
	// clears. A failed capture is unknown, so recycling waits for a good sample.
	visible, pending, err := d.awaitingInput(ctx, w)
	if err != nil {
		d.logger.Warn("worker.capture_failed", slog.String("card", c.ID), slog.String("window", w.window), slog.Any("err", err))
		return
	}
	if pending {
		// Count it as activity. Forgetting the sampled pane makes the idle
		// clock start again at the first sample after the prompt clears.
		d.mu.Lock()
		w.lastPane = ""
		w.lastPaneChange = d.now()
		d.mu.Unlock()
		return
	}

	// A Claude worker stopped on its usage limit keeps its window, session
	// and claim, and is continued once quota frees up (quota_wait.go).
	if familyRuntime(w.agent.Family) == agentruntime.Claude && d.superviseClaudeQuota(ctx, c, w, visible) {
		return
	}

	// Structured OpenCode provider errors are stronger evidence than anything
	// the pane can show, and they are checked first: a rate-limited or
	// misconfigured window often keeps a perfectly fresh-looking pane.
	if d.handleOpencodeRuntimeErrors(ctx, c.ID, w) {
		return
	}

	state, err := d.tmux.InspectWindow(ctx, d.cfg.Session, w.window, defaultReadyCaptureLines)
	if err != nil {
		return // window vanished; pruneWorkers handles it next pass
	}
	now := d.now()

	// Claude quota waits above use a live menu or structured transcript event.
	if w.agent.Family != agentcfg.FamilyClaude {
		if status, ok := detectRuntimeRateLimit(w.agent.Family, state.Pane, now); ok {
			d.recycleRateLimited(ctx, c, w, status)
			return
		}
	}

	if state.Pane != w.lastPane || w.lastPaneChange.IsZero() {
		d.mu.Lock()
		w.lastPane = state.Pane
		w.lastPaneChange = now
		d.mu.Unlock()
		return
	}
	if now.Sub(w.lastPaneChange) < d.cfg.StuckThreshold {
		return
	}

	d.logger.Warn("worker.stuck_recycled",
		slog.String("card", c.ID),
		slog.String("window", w.window),
		slog.Duration("stale_for", now.Sub(w.lastPaneChange)),
	)
	d.noteBestEffort(ctx, c.ID, fmt.Sprintf("orcha-watchdog: no pane activity for %s; window recycled", now.Sub(w.lastPaneChange).Round(time.Minute)))
	d.killWindow(ctx, w.window)
	d.removeWorker(c.ID)
}

// recycleRateLimited excuses the worker exit, backs the runtime off until the
// limit resets, and recycles the window.
func (d *Dispatcher) recycleRateLimited(ctx context.Context, c bdd.Card, w *worker, status runtimeRateLimitStatus) {
	runtimeName := familyRuntime(w.agent.Family)
	d.excuseWorkerExit(c.ID)
	d.setBackoff(runtimeName, status.NextRetry)
	d.logger.Warn("worker.rate_limited",
		slog.String("card", c.ID),
		slog.String("runtime", string(runtimeName)),
		slog.Time("retry_at", status.NextRetry),
	)
	d.noteBestEffort(ctx, c.ID, "orcha: "+string(runtimeName)+" rate limit detected; window recycled, work resumes after the limit resets")
	d.killWindow(ctx, w.window)
	d.removeWorker(c.ID)
}

// awaitingInput reports whether the worker's visible pane shows a dialog
// waiting on a human. It captures the pane the way the dashboard does (visible
// screen only, styled for OpenCode) so both reach the same answer.
// It also returns the captured visible pane.
func (d *Dispatcher) awaitingInput(ctx context.Context, w *worker) (string, bool, error) {
	runtimeName := familyRuntime(w.agent.Family)
	capture := d.tmux.CapturePane
	if runtimeName == agentruntime.Opencode {
		capture = d.tmux.CapturePaneStyled
	}
	pane, err := capture(ctx, d.cfg.Session, w.window, 0)
	if err != nil {
		return "", false, err
	}
	return pane, tuipending.AwaitingInput(runtimeName, pane), nil
}

func (d *Dispatcher) noteBestEffort(ctx context.Context, cardID, body string) {
	if _, err := d.store.AddNote(ctx, cardID, body); err != nil {
		d.logger.Warn("note.failed", slog.String("card", cardID), slog.Any("err", err))
	}
}

// Discover satisfies RoleDiscoverer for a static role list; used by tests.
type StaticRoles []roles.Role

func (s StaticRoles) Discover(context.Context) ([]roles.Role, error) { return s, nil }
