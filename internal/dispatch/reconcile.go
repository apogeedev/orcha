package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"orcha/internal/agentcfg"
	"orcha/internal/conversation"
	"orcha/internal/gitworktree"
	"orcha/internal/tmux"

	"github.com/apogeedev/bdd"
)

// reconcileInProgressImpl drives one in_progress implementation card toward
// its required runtime state. Returns a respawn item when the card lost its
// window but the worktree still holds recoverable work.
func (d *Dispatcher) reconcileInProgressImpl(ctx context.Context, c bdd.Card, windows []tmux.Window) (resumeItem, bool) {
	if w := d.getWorker(c.ID); w != nil && w.spawning {
		return resumeItem{}, false
	}

	if win := d.findWindow(windows, c.ID); win != "" {
		d.adoptOpencodeWindow(ctx, c, win)
		return resumeItem{}, false
	}

	// No window. Decide between respawning in the worktree and releasing the
	// claim, based on whether the worktree holds work worth resuming.
	worktreePath := strings.TrimSpace(c.Worktree)
	if worktreePath != "" {
		if _, err := os.Stat(worktreePath); err == nil {
			lease, err := d.acquireLease(ctx, c)
			if err != nil {
				d.opFailed(ctx, c.ID, "worktree", err)
				return resumeItem{}, false
			}
			defer d.worktrees.Release(lease)
			dirty, ahead, err := worktreeWIPStatus(ctx, d.gitRun, d.cfg.ProjectDir, lease.Branch, lease.PrimaryBranch, lease.Path)
			if err != nil {
				d.opFailed(ctx, c.ID, "worktree", err)
				return resumeItem{}, false
			}
			d.opSucceeded(c.ID, "worktree")
			if dirty || ahead > 0 {
				d.clearWorkerExits(c.ID)
				// A dirty/ahead worktree takes the ordinary respawn path, not
				// session continuation.  A previously claimed normal-stop may
				// still be durably pending (for example while its continuation
				// cooldown was active).  Consume that source before respawning so
				// a later clean-worktree pass cannot revive its now-stale OpenCode
				// session if this respawn disappears before emitting a newer event.
				if !d.supersedePendingOpencodeContinue(ctx, c) {
					return resumeItem{}, false
				}
				d.clearOpencodeContinueCooldown(c.ID)
				return resumeItem{card: c, kind: resumeRespawn}, true
			}
			// Clean worktree, no commits by the usual measure. Before giving
			// up on it, check for the OpenCode normal-stop shape: the
			// process exited on a plain assistant "stop" rather than a
			// crash, and the session it was working in is still resolvable.
			// Continuing that session keeps the partial analysis and prior
			// tool results a fresh session would otherwise re-derive.
			if item, outcome := d.tryContinueOpencode(ctx, c); outcome != opencodeContinueSkip {
				if outcome == opencodeContinueReady {
					return item, true
				}
				// Pending: the normal-stop shape was detected but this pass
				// is not the one to act on it - the cooldown from an
				// earlier continuation hasn't elapsed yet, or the
				// triggering event was claimed by another caller that owns
				// acting on it. Either way the card is still recoverable;
				// leave it and its worktree exactly as they are rather than
				// releasing.
				return resumeItem{}, false
			}
			// Nothing recoverable. Release the claim and reclaim the
			// worktree.
			d.releaseAbandoned(ctx, c, &lease)
			return resumeItem{}, false
		}
	}
	d.releaseAbandoned(ctx, c, nil)
	return resumeItem{}, false
}

// releaseAbandoned returns an abandoned in_progress card to open (assignee
// and started_at cleared atomically by bdd) and removes its clean worktree,
// clearing the card's worktree field afterwards.
func (d *Dispatcher) releaseAbandoned(ctx context.Context, c bdd.Card, lease *gitworktree.Lease) {
	d.clearOpencodeContinueCooldown(c.ID)
	if !d.recordWorkerExit(ctx, c) {
		return
	}
	if _, err := d.store.ReleaseCard(ctx, c.ID, "", "orcha: no live window and no recoverable work; released back to the ready queue"); err != nil {
		d.logger.Error("card.release_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}
	d.logger.Info("card.released", slog.String("card", c.ID))
	if lease != nil {
		if err := d.worktrees.Cleanup(ctx, *lease); err != nil {
			d.logger.Warn("worktree.cleanup_failed", slog.String("card", c.ID), slog.Any("err", err))
			return
		}
	}
	if strings.TrimSpace(c.Worktree) != "" {
		if _, err := d.store.UpdateCard(ctx, c.ID, bdd.UpdateCard{ClearWorktree: true}); err != nil {
			d.logger.Warn("card.clear_worktree_failed", slog.String("card", c.ID), slog.Any("err", err))
		}
	}
}

// supersedePendingOpencodeContinue durably consumes an already-claimed stop
// event when another recovery path supersedes its owed continuation.  The
// launched marker is the durable terminal state recoverOpencodeContinuePending
// consults; it means "this source must not launch a continuation" here, not
// that this path itself launched one.  A marker-write failure must keep the
// card untouched: respawning without it could later attach a stopped worker's
// obsolete session to the respawn.
func (d *Dispatcher) supersedePendingOpencodeContinue(ctx context.Context, c bdd.Card) bool {
	agent := d.launchedAgentOf(c)
	if agent == nil || agent.Family != agentcfg.FamilyOpencode || d.cfg.TurnFinishEvents == nil {
		return true
	}
	_, sourceID, pending, err := d.recoverOpencodeContinuePending(ctx, c.ID)
	if err != nil {
		d.logger.Warn("opencode.continue.supersede_recover_failed", slog.String("card", c.ID), slog.Any("err", err))
		return false
	}
	if !pending {
		return true
	}
	if err := d.cfg.TurnFinishEvents.MarkOpencodeContinueLaunched(ctx, c.ID, sourceID, d.now()); err != nil {
		d.logger.Warn("opencode.continue.supersede_failed", slog.String("card", c.ID), slog.String("source", sourceID), slog.Any("err", err))
		return false
	}
	return true
}

// reconcileInProgressReview drives one in_progress review card: consume a
// verdict when present, otherwise supervise the reviewer window or release
// the claim when the window is gone (reviews carry no filesystem WIP).
func (d *Dispatcher) reconcileInProgressReview(ctx context.Context, c bdd.Card, windows []tmux.Window) {
	if verdict := verdictOf(c); verdict != "" {
		if win := d.findWindow(windows, c.ID); win != "" {
			d.killWindow(ctx, win)
		}
		d.removeWorker(c.ID)
		d.clearWorkerExits(c.ID)
		if _, err := d.store.CloseCard(ctx, c.ID, "", "orcha: verdict "+verdict+" recorded"); err != nil {
			d.logger.Error("review.close_failed", slog.String("review", c.ID), slog.Any("err", err))
			return
		}
		d.logger.Info("review.verdict_consumed",
			slog.String("review", c.ID),
			slog.String("impl", reviewTargetOf(c)),
			slog.String("verdict", verdict),
		)
		return
	}

	if w := d.getWorker(c.ID); w != nil && w.spawning {
		return
	}
	if win := d.findWindow(windows, c.ID); win != "" {
		d.adoptWindow(ctx, c, win, workerReviewer)
		return
	}
	if !d.recordWorkerExit(ctx, c) {
		return
	}
	if _, err := d.store.ReleaseCard(ctx, c.ID, "", "orcha: reviewer window gone; review released for a fresh claim"); err != nil {
		d.logger.Error("review.release_failed", slog.String("review", c.ID), slog.Any("err", err))
	}
}

// reconcileAwaitingReview drives one awaiting_review implementation card:
// enforce no implementer window, ensure exactly one linked review card, and
// derive the next transition from the review card's state. Dispatchable work
// (resumes, open reviews) is appended to acts.
func (d *Dispatcher) reconcileAwaitingReview(ctx context.Context, c bdd.Card, windows []tmux.Window, acts *passActions) {
	// The card has left in_progress: any OpenCode continuation cooldown for
	// it is stale. A later continuation (a fresh implementer, or a later
	// round) starts from the initial delay.
	d.clearOpencodeContinueCooldown(c.ID)
	d.clearWorkerExits(c.ID)
	d.clearWatchdogRecycles(c.ID)

	// An implementation awaiting review must have no live implementer window
	// and consumes no concurrency slot.
	if win := d.findWindow(windows, c.ID); win != "" {
		d.logger.Info("awaiting_review.window_killed", slog.String("card", c.ID), slog.String("window", win))
		d.killWindow(ctx, win)
	}
	d.removeWorker(c.ID)

	if hasLabel(c.Labels, humanLabel) {
		return
	}
	if isSelfTest(c) {
		// Self-test cards skip review: awaiting_review is treated as approved.
		if item, ok := d.finalize(ctx, c); ok {
			acts.resumes = append(acts.resumes, item)
		}
		return
	}

	reviews, err := d.store.ListCards(ctx, bdd.ListOptions{Labels: []string{reviewOfLabelPrefix + c.ID}, All: true})
	if err != nil {
		d.logger.Error("review.lookup_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}

	switch len(reviews) {
	case 0:
		if review, ok := d.createReviewCard(ctx, c); ok {
			// The review was created during this reconciliation pass, so it
			// must compete for the newly freed slot before ready
			// implementations do.
			acts.reviews = append(acts.reviews, review)
		}
	case 1:
		d.reconcileLinkedReview(ctx, c, reviews[0], acts)
	default:
		ids := make([]string, 0, len(reviews))
		for _, r := range reviews {
			ids = append(ids, r.ID)
		}
		d.escalate(ctx, c.ID, "multiple review cards found ("+strings.Join(ids, ", ")+"); cannot pick a canonical one")
	}
}

// reconcileLinkedReview advances an awaiting_review implementation given its
// single linked review card.
func (d *Dispatcher) reconcileLinkedReview(ctx context.Context, impl bdd.Card, review bdd.Card, acts *passActions) {
	if review.Status != bdd.StatusClosed {
		if review.Status == bdd.StatusOpen {
			// Collected for dispatch directly: the review of a filtered
			// implementation must run even when the review card lacks the
			// dispatch filter labels. In-progress reviews are supervised by
			// reconcileInProgressReview instead.
			acts.reviews = append(acts.reviews, review)
		}
		return
	}

	switch verdictOf(review) {
	case verdictApprovedLabel:
		if item, ok := d.finalize(ctx, impl); ok {
			acts.resumes = append(acts.resumes, item)
		}

	case verdictChangesNeededLabel:
		implEvents, err := d.store.Events(ctx, impl.ID)
		if err != nil {
			d.logger.Error("impl.events_failed", slog.String("card", impl.ID), slog.Any("err", err))
			return
		}
		submittedAt := lastEnteredAwaitingReview(implEvents)
		if review.ClosedAt != nil && submittedAt.After(*review.ClosedAt) {
			// The implementation was resubmitted after this verdict was
			// consumed: start the next round. Clearing the verdict before
			// reopening is deliberate — a crash in between leaves a closed
			// review with no verdict, which reconciles safely below.
			if _, err := d.store.RemoveLabel(ctx, review.ID, verdictChangesNeededLabel); err != nil {
				d.logger.Error("review.clear_verdict_failed", slog.String("review", review.ID), slog.Any("err", err))
				return
			}
			if _, err := d.store.ReopenCard(ctx, review.ID, ""); err != nil {
				d.logger.Error("review.reopen_failed", slog.String("review", review.ID), slog.Any("err", err))
			}
			return
		}

		// Verdict not yet consumed: resume the implementer, unless the next
		// round would exceed the cap.
		reviewEvents, err := d.store.Events(ctx, review.ID)
		if err != nil {
			d.logger.Error("review.events_failed", slog.String("review", review.ID), slog.Any("err", err))
			return
		}
		maxRounds := d.cfg.MaxReviewRounds
		if v, ok := maxRoundsOverrideOf(impl); ok {
			maxRounds = v
		} else if raw := labelValue(impl.Labels, overrideMaxRoundsLabelPrefix); raw != "" {
			d.logger.Warn("review.override_max_rounds_invalid", slog.String("card", impl.ID), slog.String("value", raw))
		}
		if round := reviewRound(reviewEvents); round > maxRounds {
			d.escalate(ctx, impl.ID, fmt.Sprintf("review round %d exceeds the cap of %d; human decision needed", round, maxRounds))
			return
		}
		acts.resumes = append(acts.resumes, resumeItem{card: impl, reviewID: review.ID, kind: resumeChanges})

	default:
		// Closed with no verdict: the daemon crashed between clearing the
		// verdict and reopening. Finish the reopen.
		if _, err := d.store.ReopenCard(ctx, review.ID, ""); err != nil {
			d.logger.Error("review.reopen_failed", slog.String("review", review.ID), slog.Any("err", err))
		}
	}
}

// createReviewCard creates the single review card for an awaiting_review
// implementation. The configured reviewer role is written on the review card.
func (d *Dispatcher) createReviewCard(ctx context.Context, impl bdd.Card) (bdd.Card, bool) {
	reviewerRole := d.reviewerRoleFor(roleOf(impl))

	labels := []string{
		reviewOfLabelPrefix + impl.ID,
		roleLabelPrefix + reviewerRole,
	}
	// Mirror the dispatch filter labels onto the review card so operator
	// views built on `bdd ready --label ...` include it. Dispatch itself does
	// not depend on this (open reviews bypass the filter), so a filter change
	// between rounds cannot strand the review. Labels that would collide with
	// the dispatcher's own vocabulary are never mirrored.
	labels = append(labels, mirrorableFilterLabels(d.cfg.IssueLabels, labels)...)

	priority := int32(1)
	description := fmt.Sprintf("Review the implementation of %s (%s) as a coworker's change. Feedback goes into this card's notes; the verdict is exactly one label (%s or %s).",
		impl.ID, impl.Title, verdictApprovedLabel, verdictChangesNeededLabel)
	created, err := d.store.CreateCard(ctx, bdd.CreateCard{
		Title:       "Review " + impl.ID + ": " + impl.Title,
		Type:        bdd.CardTypeTask,
		Priority:    &priority,
		Description: &description,
		Labels:      labels,
	})
	if err != nil {
		d.opFailed(ctx, impl.ID, "create-review", err)
		return bdd.Card{}, false
	}
	d.opSucceeded(impl.ID, "create-review")
	d.logger.Info("review.created",
		slog.String("review", created.ID),
		slog.String("impl", impl.ID),
		slog.String("role", reviewerRole),
	)
	return *created, true
}

// mirrorableFilterLabels returns the dispatch filter labels that are safe to
// mirror onto a daemon-created review card: anything that would collide with
// the dispatcher's own label vocabulary (role:/runtime:/review-of: prefixes,
// verdicts, human, orcha-selftest) or duplicate an existing label is dropped.
func mirrorableFilterLabels(filter, existing []string) []string {
	var out []string
	for _, l := range filter {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		lower := strings.ToLower(l)
		if strings.HasPrefix(lower, roleLabelPrefix) ||
			strings.HasPrefix(lower, runtimeLabelPrefix) ||
			strings.HasPrefix(lower, reviewOfLabelPrefix) ||
			strings.HasPrefix(lower, fallbackAgentLabelPrefix) ||
			strings.HasPrefix(lower, launchedAgentLabelPrefix) ||
			strings.HasPrefix(lower, FallbackFromLabelPrefix) ||
			strings.HasPrefix(lower, AgentLabelPrefix) ||
			strings.HasPrefix(lower, modelLabelPrefix) ||
			strings.HasPrefix(lower, effortLabelPrefix) ||
			strings.HasPrefix(lower, overrideMaxRoundsLabelPrefix) {
			continue
		}
		switch lower {
		case verdictApprovedLabel, verdictChangesNeededLabel, humanLabel, selfTestLabel:
			continue
		}
		if hasLabel(existing, l) || hasLabel(out, l) {
			continue
		}
		out = append(out, l)
	}
	return out
}

// sweepClosedWorktree removes the worktree of a closed card once it is clean
// and merged, then clears the card's worktree field. Dirty worktrees are
// never deleted.
func (d *Dispatcher) sweepClosedWorktree(ctx context.Context, c bdd.Card) {
	if hasLabel(c.Labels, humanLabel) {
		return
	}
	if _, err := os.Stat(c.Worktree); errors.Is(err, os.ErrNotExist) {
		// Path already gone; just clear the stale field.
		if _, err := d.store.UpdateCard(ctx, c.ID, bdd.UpdateCard{ClearWorktree: true}); err != nil {
			d.logger.Warn("card.clear_worktree_failed", slog.String("card", c.ID), slog.Any("err", err))
		}
		return
	}
	lease, err := d.acquireLease(ctx, c)
	if err != nil {
		d.logger.Warn("worktree.sweep_acquire_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}
	defer d.worktrees.Release(lease)
	dirty, _, err := worktreeWIPStatus(ctx, d.gitRun, d.cfg.ProjectDir, lease.Branch, lease.PrimaryBranch, lease.Path)
	if err != nil {
		d.logger.Warn("worktree.sweep_status_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}
	if dirty {
		return
	}
	// Cleanup refuses to delete a branch that is not merged into the primary
	// branch, so unmerged-but-committed work survives even on a closed card.
	if err := d.worktrees.Cleanup(ctx, lease); err != nil {
		d.logger.Warn("worktree.sweep_cleanup_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}
	if _, err := d.store.UpdateCard(ctx, c.ID, bdd.UpdateCard{ClearWorktree: true}); err != nil {
		d.logger.Warn("card.clear_worktree_failed", slog.String("card", c.ID), slog.Any("err", err))
		return
	}
	d.logger.Info("worktree.swept", slog.String("card", c.ID), slog.String("path", lease.Path))
}

// adoptOpencodeWindow takes over a live window found for an in_progress
// card. Ordinarily that is plain supervision (adoptWindow refreshes or
// creates the worker entry and watches the pane). But for an OpenCode card
// the window found here may be a continuation window a prior process spawned
// before crashing between SpawnAgent succeeding and
// TransferOpencodeCapture/MarkOpencodeContinueLaunched completing: that
// process's launch already consumed the durable claim on the triggering
// turn_finish event (recoverOpencodeContinuePending would report it pending),
// but never finished binding the window to it. Reconciliation reaches this
// live-window branch before the clean-worktree/no-window branch that would
// otherwise run tryContinueOpencode, so without this check the window is
// adopted as an ordinary worker: the resolved capture stays on the dead old
// window, the source event is never durably marked launched, and a later
// pass (finding the window gone, with the claim still unspent) launches a
// second --session continuation from the very same stop event.
//
// When a continuation of the window's session is pending, the binding is completed (or
// verified, since bindOpencodeContinuationWindow is idempotent) before the
// window is handed to ordinary supervision. A bind failure tears the window
// down and leaves the card exactly as it is; the next pass finds no window
// and retries the continuation once its cooldown allows, from the
// still-untouched old capture.
func (d *Dispatcher) adoptOpencodeWindow(ctx context.Context, c bdd.Card, window string) {
	agent := d.windowAgentOf(c)
	if agent == nil || agent.Family != agentcfg.FamilyOpencode || d.cfg.TurnFinishEvents == nil || d.cfg.OpencodeSessions == nil {
		d.adoptWindow(ctx, c, window, workerImplementer)
		return
	}

	stop, pending, err := d.pendingOpencodeStop(ctx, c.ID)
	if err != nil {
		d.logger.Warn("opencode.continue.recover_failed", slog.String("card", c.ID), slog.Any("err", err))
		d.adoptWindow(ctx, c, window, workerImplementer)
		return
	}
	if !pending {
		d.adoptWindow(ctx, c, window, workerImplementer)
		return
	}

	capture, found, err := d.cfg.OpencodeSessions.LatestResolvedOpencodeCapture(ctx, c.ID)
	if err != nil || !found {
		if err != nil {
			d.logger.Warn("opencode.continue.capture_lookup_failed", slog.String("card", c.ID), slog.Any("err", err))
		}
		d.adoptWindow(ctx, c, window, workerImplementer)
		return
	}
	if !opencodeEventOfSession(stop.PayloadJSON, capture.SessionID) {
		// The stop belongs to an earlier session of the card, so this window
		// is a fresh worker, not a continuation of that stop.
		d.adoptWindow(ctx, c, window, workerImplementer)
		return
	}

	item := resumeItem{
		opencodeSessionID:   capture.SessionID,
		opencodeOldWindowID: capture.WindowID,
		opencodeSourceID:    stop.SourceID,
	}
	if err := d.bindOpencodeContinuationWindow(ctx, c.ID, window, item, d.now()); err != nil {
		d.logger.Warn("opencode.continue.restart_bind_failed", slog.String("card", c.ID), slog.String("window", window), slog.Any("err", err))
		return
	}
	d.adoptWindow(ctx, c, window, workerImplementer)
}

// tryContinueOpencode detects the normal-stop-on-an-incomplete-card shape for
// an in_progress OpenCode card whose window is gone and worktree is clean,
// and returns opencodeContinueReady with a resumeContinue item when every
// condition holds:
//   - the card's configured agent is family opencode;
//   - there is no unhandled actionable runtime error for the card (that
//     recovery takes precedence and is handled elsewhere);
//   - a resolved OpenCode session is readable via LatestResolvedOpencodeCapture,
//     and the newest turn_finish event belongs to it;
//   - that same newest event carries reason "stop" (an older stop never
//     counts, even if it is still unhandled), AND this call is the one that
//     durably claims it (ClaimHandledEvent reports true) - a caller that loses
//     that race must not also act;
//   - no newer turn_finish event is stored while deciding; if one is, the pass
//     returns opencodeContinuePending and the next one decides on that event;
//   - the per-card continuation cooldown has elapsed.
//
// A claimed "stop" event whose cooldown has not yet elapsed is not lost: it
// remains recoverable by re-reading it back durably via LatestEventByRole
// (there is no unhandled event left to rescan - it is already claimed), so a
// later pass - even in a freshly restarted process with no in-memory state -
// can act on it purely from that durable record once the cooldown allows.
// Callers must treat opencodeContinuePending as "still recoverable, do not
// release" - only opencodeContinueSkip permits falling through to release.
//
// Every turn_finish event scanned is claimed via ClaimHandledEvent —
// including ones that do not trigger a continuation — so none of them are
// rescanned on a later pass. At most one continuation is acted on per pass.
//
// Returning opencodeContinueReady only decides that a continuation is owed
// and due now; it does not commit it. The cooldown bump and pending-flag
// clear happen later, in commitOpencodeContinue, only once startResume has
// actually launched the window. That keeps a pass that finds no free slot,
// a paused dispatcher, or active agent backoff from losing the owed
// continuation: with the triggering event already claimed, an early commit
// here would leave nothing for a later pass to find, and it would fall
// through to release exactly as if the card had genuinely stopped for good.
func (d *Dispatcher) tryContinueOpencode(ctx context.Context, c bdd.Card) (resumeItem, opencodeContinueOutcome) {
	agent := d.launchedAgentOf(c)
	if agent == nil || agent.Family != agentcfg.FamilyOpencode {
		return resumeItem{}, opencodeContinueSkip
	}
	if d.cfg.RuntimeErrors != nil {
		errs, err := d.cfg.RuntimeErrors.UnhandledRuntimeErrors(ctx, c.ID)
		if err != nil {
			d.logger.Warn("opencode.continue.runtime_error_check_failed", slog.String("card", c.ID), slog.Any("err", err))
			return resumeItem{}, opencodeContinueSkip
		}
		for _, row := range errs {
			// An unhandled runtime error takes precedence; it is recovered from
			// by handleOpencodeRuntimeErrors instead. Rows that recovery would
			// only claim (superseded, aborted, undecodable) do not count.
			ev, ok := parseOpencodeRuntimeError(row.PayloadJSON)
			if ok && classifyOpencodeRuntimeError(ev, d.now()).class != opencodeErrorIgnored {
				return resumeItem{}, opencodeContinueSkip
			}
		}
	}
	if d.cfg.OpencodeSessions == nil || d.cfg.TurnFinishEvents == nil {
		return resumeItem{}, opencodeContinueSkip
	}

	capture, found, err := d.cfg.OpencodeSessions.LatestResolvedOpencodeCapture(ctx, c.ID)
	if err != nil {
		d.logger.Warn("opencode.continue.capture_lookup_failed", slog.String("card", c.ID), slog.Any("err", err))
		return resumeItem{}, opencodeContinueSkip
	}
	if !found {
		return resumeItem{}, opencodeContinueSkip
	}

	// Only the newest finish decides, and only for the session that produced
	// it. After a fresh launch, events of the card's earlier session (for
	// example one captured under OpenCode 1.x) are still stored but say nothing
	// about this one. Everything below acts on this one row.
	latest, claimed, found, err := d.cfg.TurnFinishEvents.LatestEventByRole(ctx, c.ID, conversation.RoleTurnFinish)
	if err != nil {
		d.logger.Warn("opencode.continue.turn_finish_query_failed", slog.String("card", c.ID), slog.Any("err", err))
		return resumeItem{}, opencodeContinueSkip
	}
	item, outcome := resumeItem{}, opencodeContinueSkip
	if found && opencodeEventOfSession(latest.PayloadJSON, capture.SessionID) {
		item, outcome = d.continueFromFinish(ctx, c, capture, latest, claimed)
	}

	// The ingester runs concurrently and may have stored a newer finish since
	// latest was read. The decision is then stale, and a skip would release the
	// card with no later pass to correct it. Defer instead: the next pass
	// decides on the newer row. Rows claimed meanwhile are older than it.
	newest, _, newestFound, err := d.cfg.TurnFinishEvents.LatestEventByRole(ctx, c.ID, conversation.RoleTurnFinish)
	if err != nil {
		d.logger.Warn("opencode.continue.turn_finish_query_failed", slog.String("card", c.ID), slog.Any("err", err))
		return resumeItem{}, opencodeContinuePending
	}
	if newestFound && (!found || newest.Seq > latest.Seq) {
		return resumeItem{}, opencodeContinuePending
	}
	return item, outcome
}

// continueFromFinish decides whether latest, the newest turn_finish event of
// the captured session, owes c a continuation. It claims latest and retires
// every older unhandled finish.
func (d *Dispatcher) continueFromFinish(ctx context.Context, c bdd.Card, capture conversation.OpencodeResolvedCapture, latest conversation.Message, claimed bool) (resumeItem, opencodeContinueOutcome) {
	now := d.now()

	// Durable recovery first: if the newest turn_finish event for this card
	// is already claimed and carries reason "stop", a continuation is owed
	// regardless of whether this process (or an earlier one, before a
	// restart) was the one that claimed it. This makes the pending state
	// itself survive a daemon restart - only the cooldown timing is
	// in-memory, and losing it merely resets a card to the initial delay.
	pending, err := d.opencodeStopPending(ctx, c.ID, latest, claimed)
	if err != nil {
		d.logger.Warn("opencode.continue.recover_failed", slog.String("card", c.ID), slog.Any("err", err))
		return resumeItem{}, opencodeContinueSkip
	}
	if !pending {
		events, err := d.cfg.TurnFinishEvents.UnhandledEventsByRole(ctx, c.ID, conversation.RoleTurnFinish)
		if err != nil {
			d.logger.Warn("opencode.continue.turn_finish_query_failed", slog.String("card", c.ID), slog.Any("err", err))
			return resumeItem{}, opencodeContinueSkip
		}
		if n := len(events); n > 0 && events[n-1].Seq > latest.Seq {
			// A newer finish arrived after latest was read. Claim nothing and
			// let the next pass decide on it.
			return resumeItem{}, opencodeContinuePending
		}
		// Retire the older events.
		for _, ev := range events {
			if ev.Seq >= latest.Seq {
				break
			}
			if _, err := d.cfg.TurnFinishEvents.ClaimHandledEvent(ctx, c.ID, ev.SourceID, now); err != nil {
				d.logger.Warn("opencode.continue.claim_failed", slog.String("card", c.ID), slog.String("source", ev.SourceID), slog.Any("err", err))
			}
		}
		if claimed {
			// Already dealt with: not a stop, or its continuation launched.
			return resumeItem{}, opencodeContinueSkip
		}
		won, err := d.cfg.TurnFinishEvents.ClaimHandledEvent(ctx, c.ID, latest.SourceID, now)
		if err != nil {
			d.logger.Warn("opencode.continue.claim_failed", slog.String("card", c.ID), slog.String("source", latest.SourceID), slog.Any("err", err))
			return resumeItem{}, opencodeContinueSkip
		}
		if opencodeTurnFinishReason(latest.PayloadJSON) != "stop" {
			return resumeItem{}, opencodeContinueSkip
		}
		if !won {
			// Another caller claimed this stop event first; it (or a later
			// pass once its own cooldown allows, possibly after a restart)
			// owns acting on it via the durable recovery above. Do not also
			// act, but do not release either - the card is still
			// recoverable.
			return resumeItem{}, opencodeContinuePending
		}
	}

	if !d.opencodeContinueCooldownElapsed(c.ID, now) {
		return resumeItem{}, opencodeContinuePending
	}

	// The continuation is owed and its cooldown has elapsed, but nothing is
	// committed here: the cooldown bump and pending-flag clear happen only
	// once startResume has actually launched the window (see
	// commitOpencodeContinue). Committing here, before dispatch even
	// attempts the launch, would silently drop the continuation whenever
	// this pass's slot is unavailable (dispatcher paused, no free slot,
	// agent backoff) - the event is already claimed, so a later pass would
	// find nothing to act on and fall through to release.
	attempt := d.peekOpencodeContinueAttempt(c.ID)
	return resumeItem{
		card:                  c,
		kind:                  resumeContinue,
		opencodeSessionID:     capture.SessionID,
		opencodeCorrelationID: capture.CorrelationID,
		opencodeOldWindowID:   capture.WindowID,
		opencodeAttempt:       attempt,
		opencodeReason:        opencodeTurnFinishReason(latest.PayloadJSON),
		opencodeSourceID:      latest.SourceID,
	}, opencodeContinueReady
}

// recoverOpencodeContinuePending durably answers "is a continuation already
// owed for cardID", independent of any in-memory state and therefore safe
// across a daemon restart: it reports pending=true only when the newest
// turn_finish event for the card has already been claimed (via an earlier
// call to tryContinueOpencode, in this process or a previous one), its
// reason was "stop", AND no continuation has already been durably marked
// launched for that same source event (MarkOpencodeContinueLaunched). The
// claim on the newest event never clears, so the launched marker is what
// distinguishes "claimed, launch still owed" from "claimed, and its
// continuation already launched" - without it, a continued window that
// disappears before any newer turn_finish row is ingested would read back
// as still-pending and trigger a second continuation off the very same
// source event, forever.
//
// A newest event that is unclaimed, or claimed with a different reason, is
// not pending - the former falls through to the normal unhandled-event
// detection below, the latter has nothing left to do.
func (d *Dispatcher) recoverOpencodeContinuePending(ctx context.Context, cardID string) (string, string, bool, error) {
	stop, pending, err := d.pendingOpencodeStop(ctx, cardID)
	if err != nil || !pending {
		return "", "", false, err
	}
	return opencodeTurnFinishReason(stop.PayloadJSON), stop.SourceID, true, nil
}

// pendingOpencodeStop returns the stop event recoverOpencodeContinuePending
// reports on. It may belong to an earlier session of the card, so callers that
// act on the current session must check it with opencodeEventOfSession.
func (d *Dispatcher) pendingOpencodeStop(ctx context.Context, cardID string) (conversation.Message, bool, error) {
	ev, claimed, found, err := d.cfg.TurnFinishEvents.LatestEventByRole(ctx, cardID, conversation.RoleTurnFinish)
	if err != nil || !found {
		return conversation.Message{}, false, err
	}
	pending, err := d.opencodeStopPending(ctx, cardID, ev, claimed)
	if err != nil || !pending {
		return conversation.Message{}, false, err
	}
	return ev, true, nil
}

// opencodeStopPending reports whether ev, the card's newest turn_finish event,
// is a claimed stop whose continuation has not been launched yet.
func (d *Dispatcher) opencodeStopPending(ctx context.Context, cardID string, ev conversation.Message, claimed bool) (bool, error) {
	if !claimed || opencodeTurnFinishReason(ev.PayloadJSON) != "stop" {
		return false, nil
	}
	launched, err := d.cfg.TurnFinishEvents.OpencodeContinueLaunched(ctx, cardID, ev.SourceID)
	return err == nil && !launched, err
}

// opencodeTurnFinishReason decodes the "reason" field of a turn_finish
// event's payload. An undecodable
// payload yields an empty reason, which never matches "stop".
func opencodeTurnFinishReason(payloadJSON string) string {
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		return ""
	}
	return payload.Reason
}

// opencodeEventOfSession reports whether an event payload belongs to the given
// session. A payload that names no session is accepted.
func opencodeEventOfSession(payloadJSON, sessionID string) bool {
	var payload struct {
		SessionID string `json:"sessionID"`
	}
	_ = json.Unmarshal([]byte(payloadJSON), &payload)
	return payload.SessionID == "" || payload.SessionID == sessionID
}

// acquireLease resolves the deterministic worktree lease for a card. Acquire
// adopts an existing worktree at the deterministic path or creates it.
func (d *Dispatcher) acquireLease(ctx context.Context, c bdd.Card) (gitworktree.Lease, error) {
	role := roleOf(c)
	if role == "" {
		role = "worker"
	}
	return d.worktrees.Acquire(ctx, gitworktree.Spec{Role: role, IssueID: c.ID, Title: c.Title})
}
