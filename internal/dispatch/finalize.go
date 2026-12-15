package dispatch

import (
	"context"
	"errors"
	"log/slog"

	"orcha/internal/gitworktree"

	"github.com/apogeedev/bdd"
)

// finalize merges an approved (or self-test) implementation branch into the
// local primary branch with --ff-only and closes the card. It is idempotent
// without any sentinel label: if the daemon dies between merge and close, the
// next pass sees the branch head already in the primary branch and performs
// only the close. Returns a repair resume item when the branch no longer
// fast-forwards.
func (d *Dispatcher) finalize(ctx context.Context, c bdd.Card) (resumeItem, bool) {
	if c.Worktree == "" {
		d.finalizeWithoutWorktree(ctx, c)
		return resumeItem{}, false
	}

	lease, err := d.acquireLease(ctx, c)
	if err != nil {
		d.opFailed(ctx, c.ID, "finalize", err)
		return resumeItem{}, false
	}
	defer d.worktrees.Release(lease)

	merged, err := isAncestor(ctx, d.gitRun, d.cfg.ProjectDir, lease.Branch, lease.PrimaryBranch)
	if err != nil {
		d.opFailed(ctx, c.ID, "finalize", err)
		return resumeItem{}, false
	}
	if !merged {
		if err := d.worktrees.MergeBack(ctx, lease); err != nil {
			if gitworktree.IsNotFastForwardable(err) {
				d.logger.Info("finalize.not_fast_forward", slog.String("card", c.ID), slog.String("branch", lease.Branch))
				return resumeItem{card: c, kind: resumeRepair}, true
			}
			d.opFailed(ctx, c.ID, "finalize", err)
			return resumeItem{}, false
		}
		d.logger.Info("finalize.merged", slog.String("card", c.ID), slog.String("branch", lease.Branch))
	}

	if _, err := d.store.CloseCard(ctx, c.ID, "", "orcha: branch "+lease.Branch+" merged into "+lease.PrimaryBranch); err != nil {
		d.opFailed(ctx, c.ID, "finalize", err)
		return resumeItem{}, false
	}
	d.opSucceeded(c.ID, "finalize")
	d.logger.Info("card.closed", slog.String("card", c.ID))
	return resumeItem{}, false
}

// finalizeWithoutWorktree handles an approved implementation whose card has
// no recorded worktree: close it when its branch is provably merged (or it
// never had a branch), escalate anything ambiguous.
func (d *Dispatcher) finalizeWithoutWorktree(ctx context.Context, c bdd.Card) {
	branches, err := findBranchesForIssue(ctx, d.gitRun, d.cfg.ProjectDir, c.ID)
	if err != nil {
		d.opFailed(ctx, c.ID, "finalize", err)
		return
	}
	switch len(branches) {
	case 0:
		// No worktree and no branch: nothing to merge (the branch was already
		// merged and cleaned up, or the card produced no branch). Close.
		if _, err := d.store.CloseCard(ctx, c.ID, "", "orcha: approved with no branch to merge"); err != nil {
			d.opFailed(ctx, c.ID, "finalize", err)
			return
		}
		d.opSucceeded(c.ID, "finalize")
	case 1:
		primary, err := d.primaryBranch(ctx)
		if err != nil {
			d.opFailed(ctx, c.ID, "finalize", err)
			return
		}
		merged, err := isAncestor(ctx, d.gitRun, d.cfg.ProjectDir, branches[0], primary)
		if err != nil {
			d.opFailed(ctx, c.ID, "finalize", err)
			return
		}
		if !merged {
			d.escalate(ctx, c.ID, "approved but branch "+branches[0]+" has no worktree and is not merged; refusing to merge blind")
			return
		}
		if _, err := d.store.CloseCard(ctx, c.ID, "", "orcha: branch "+branches[0]+" already merged"); err != nil {
			d.opFailed(ctx, c.ID, "finalize", err)
			return
		}
		d.opSucceeded(c.ID, "finalize")
	default:
		d.escalate(ctx, c.ID, "approved but multiple candidate branches exist; cannot pick one safely")
	}
}

// primaryBranch returns the branch currently checked out in the primary
// project directory.
func (d *Dispatcher) primaryBranch(ctx context.Context) (string, error) {
	out, err := d.gitRun(ctx, d.cfg.ProjectDir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	branch := firstLine(out)
	if branch == "" || branch == "HEAD" {
		return "", errors.New("dispatch: primary checkout is not on a branch")
	}
	return branch, nil
}
