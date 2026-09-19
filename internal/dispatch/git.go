package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// gitRunner is a function type for running git commands; injectable for tests.
type gitRunner func(ctx context.Context, dir string, args ...string) (string, error)

func defaultGitRun(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// worktreeEntry is a path+branch pair from `git worktree list --porcelain`.
type worktreeEntry struct {
	Path   string
	Branch string // without refs/heads/ prefix
}

// parseWorktreeList parses the output of `git worktree list --porcelain` into
// a slice of entries. Entries without a branch (bare or detached HEAD) are
// skipped.
func parseWorktreeList(out string) []worktreeEntry {
	var entries []worktreeEntry
	var cur worktreeEntry

	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			cur = worktreeEntry{Path: strings.TrimPrefix(line, "worktree ")}
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
		case line == "":
			if cur.Path != "" && cur.Branch != "" {
				entries = append(entries, cur)
			}
			cur = worktreeEntry{}
		}
	}
	if cur.Path != "" && cur.Branch != "" {
		entries = append(entries, cur)
	}
	return entries
}

// worktreesForIssue returns all git worktree entries whose branch contains
// /<issueID>/ (the orcha branch naming convention).
func worktreesForIssue(entries []worktreeEntry, issueID string) []worktreeEntry {
	var out []worktreeEntry
	needle := "/" + issueID + "/"
	for _, e := range entries {
		if strings.Contains(e.Branch, needle) {
			out = append(out, e)
		}
	}
	return out
}

// issueIDFromBranch extracts the bd issue ID from an orcha branch name.
// Branch format: <role>/<bd-short-id>/<slug>. Returns "" if the branch does
// not match the expected three-segment format.
func issueIDFromBranch(branch string) string {
	parts := strings.SplitN(branch, "/", 3)
	if len(parts) != 3 || parts[1] == "" {
		return ""
	}
	return parts[1]
}

// findBranchesForIssue returns all local branch names matching
// refs/heads/*/<issueID>/* via `git for-each-ref`. These are branches that
// follow the orcha naming convention (<role>/<issueID>/<slug>) but are not
// registered as git worktrees.
func findBranchesForIssue(ctx context.Context, run gitRunner, projectDir, issueID string) ([]string, error) {
	pattern := "refs/heads/*/" + issueID + "/*"
	out, err := run(ctx, projectDir, "for-each-ref", "--format=%(refname:short)", pattern)
	if err != nil {
		return nil, fmt.Errorf("git for-each-ref for issue %s: %w", issueID, err)
	}
	var branches []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			branches = append(branches, line)
		}
	}
	return branches, nil
}

// firstLine returns the first non-empty trimmed line of git output.
func firstLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// isAncestor reports whether branch's head is already reachable from
// primaryBranch, i.e. the branch is fully merged. Used by finalization to
// replay safely after a crash between merge and close.
func isAncestor(ctx context.Context, run gitRunner, projectDir, branch, primaryBranch string) (bool, error) {
	_, err := run(ctx, projectDir, "merge-base", "--is-ancestor", branch, primaryBranch)
	if err == nil {
		return true, nil
	}
	if exitErr := new(exec.ExitError); errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	// Non-exec runners (tests) cannot surface exit codes; treat any error as
	// "not an ancestor" only when it looks like the plain status-1 result.
	if strings.Contains(err.Error(), "exit status 1") {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w", branch, primaryBranch, err)
}

// branchExists reports whether a local branch exists in projectDir.
func branchExists(ctx context.Context, run gitRunner, projectDir, branch string) (bool, error) {
	out, err := run(ctx, projectDir, "for-each-ref", "--format=%(refname:short)", "refs/heads/"+branch)
	if err != nil {
		return false, fmt.Errorf("git for-each-ref %s: %w", branch, err)
	}
	return strings.TrimSpace(out) != "", nil
}

// worktreeWIPStatus returns whether the worktree has uncommitted changes and
// how many commits its branch is ahead of primaryBranch.
func worktreeWIPStatus(ctx context.Context, run gitRunner, projectDir, branch, primaryBranch string, worktreePath string) (dirty bool, ahead int, err error) {
	statusOut, err := run(ctx, worktreePath, "status", "--porcelain")
	if err != nil {
		return false, 0, err
	}
	dirty = strings.TrimSpace(statusOut) != ""

	countOut, err := run(ctx, projectDir, "rev-list", "--count", primaryBranch+".."+branch)
	if err != nil {
		return dirty, 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(countOut))
	if err != nil {
		return dirty, 0, err
	}
	return dirty, n, nil
}

// isWorktreeClean reports whether the worktree at path has no uncommitted
// changes and no commits ahead of primaryBranch.
func isWorktreeClean(ctx context.Context, run gitRunner, projectDir, branch, primaryBranch string, worktreePath string) (bool, error) {
	dirty, ahead, err := worktreeWIPStatus(ctx, run, projectDir, branch, primaryBranch, worktreePath)
	if err != nil {
		return false, err
	}
	return !dirty && ahead == 0, nil
}
