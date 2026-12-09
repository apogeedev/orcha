package gitworktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSanitizeIssueID(t *testing.T) {
	t.Parallel()

	// Valid inputs must be returned verbatim (no transformation).
	for _, id := range []string{"", "orcha-abc", "demo_project-2r9", "abc-123_def", "A-Z", "MixedCase"} {
		got, err := sanitizeIssueID(id)
		if err != nil {
			t.Errorf("sanitizeIssueID(%q) error = %v, want nil", id, err)
		}
		if got != id {
			t.Errorf("sanitizeIssueID(%q) = %q, want verbatim return", id, got)
		}
	}

	// Invalid inputs must return a non-nil error.
	for _, id := range []string{
		"..", ".", "orcha.kleeb", "orcha/kleeb",
		"orcha kleeb", "orcha~kleeb",
		"  orcha-kleeb", "orcha-kleeb  ",
	} {
		if _, err := sanitizeIssueID(id); err == nil {
			t.Errorf("sanitizeIssueID(%q) = nil, want error", id)
		}
	}
}

func TestAcquirePreservesUnderscoreIssueID(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "demo_project-2r9",
		Title:   "[programmer] some task",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	const wantID = "demo_project-2r9"
	if lease.IssueID != wantID {
		t.Errorf("Acquire() lease.IssueID = %q, want %q", lease.IssueID, wantID)
	}
	parts := strings.SplitN(lease.Branch, "/", 3)
	if len(parts) < 2 || parts[1] != wantID {
		t.Errorf("Acquire() branch = %q, want ID segment %q", lease.Branch, wantID)
	}
	if got := filepath.Base(filepath.Dir(lease.Path)); got != wantID {
		t.Errorf("Acquire() path ID component = %q, want %q (full path: %q)", got, wantID, lease.Path)
	}
}

func TestAcquireRejectsInvalidIssueIDs(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	rootDir := defaultRootDir(repo)

	cases := []struct {
		issueID string
		reason  string
	}{
		{"..", "path traversal"},
		{".", "single dot"},
		{"orcha.kleeb", "dot in id"},
		{"orcha/kleeb", "slash in id"},
		{"orcha kleeb", "space in id"},
		{"orcha~kleeb", "tilde in id"},
		{"  orcha-kleeb", "leading whitespace"},
		{"orcha-kleeb  ", "trailing whitespace"},
	}

	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			// neverCalled runner proves Acquire returns before any git operation.
			neverCalled := func(_ context.Context, _ string, args ...string) (string, error) {
				t.Errorf("git runner invoked unexpectedly with args %v", args)
				return "", errors.New("unexpected git call")
			}
			manager, err := New(repo, WithRunner(neverCalled))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			_, err = manager.Acquire(context.Background(), Spec{
				Role:    "programmer",
				IssueID: tc.issueID,
				Title:   "some task",
			})
			if err == nil {
				t.Errorf("Acquire(issueID=%q) = nil, want error", tc.issueID)
			}
		})
	}

	// Verify no filesystem artifacts were created under the worktree root.
	if entries, readErr := os.ReadDir(rootDir); readErr == nil && len(entries) > 0 {
		t.Errorf("worktree rootDir %q has unexpected entries after all rejected Acquires: %v", rootDir, entries)
	}
}

func TestAcquireCreatesAndReusesDeterministicWorktree(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] run each agent in a dedicated git worktree and merge back on completion",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	if lease.Branch != "programmer/orcha-3ci/run-each-agent-in-a-dedicated" {
		t.Fatalf("Acquire() branch = %q", lease.Branch)
	}
	wantPath := filepath.Join(filepath.Dir(repo), ".orcha", "worktrees", filepath.Base(repo), "programmer", "orcha-3ci", "run-each-agent-in-a-dedicated")
	if resolved, err := filepath.EvalSymlinks(wantPath); err == nil {
		wantPath = resolved
	}
	if got, want := filepath.Clean(lease.Path), filepath.Clean(wantPath); got != want {
		t.Fatalf("Acquire() path = %q, want %q", got, want)
	}

	if _, err := os.Stat(lease.Path); err != nil {
		t.Fatalf("worktree path missing: %v", err)
	}

	if _, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] run each agent in a dedicated git worktree and merge back on completion",
	}); err == nil {
		t.Fatal("Acquire() duplicate ownership = nil, want error")
	}

	manager.Release(lease)

	reused, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] run each agent in a dedicated git worktree and merge back on completion",
	})
	if err != nil {
		t.Fatalf("Acquire() reuse error = %v", err)
	}
	defer manager.Release(reused)

	if reused.Path != lease.Path {
		t.Fatalf("Acquire() reuse path = %q, want %q", reused.Path, lease.Path)
	}
}

func TestMergeBackAndCleanup(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "worker change\n")
	runGit(t, lease.Path, "add", "feature.txt")
	runGit(t, lease.Path, "commit", "-m", "programmer: worker change (bd orcha-3ci)")

	if err := manager.MergeBack(context.Background(), lease); err != nil {
		t.Fatalf("MergeBack() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "feature.txt")); err != nil {
		t.Fatalf("merged file missing in primary checkout: %v", err)
	}

	if err := manager.Cleanup(context.Background(), lease); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	if _, err := os.Stat(lease.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree path still exists: %v", err)
	}
	if branchExists(t, repo, lease.Branch) {
		t.Fatalf("branch %q still exists after cleanup", lease.Branch)
	}
}

// TestCleanupDeletesBranchDivergedFromUpstream reproduces the incident
// condition: the impl branch has commits its configured upstream does not
// have (e.g. it was pushed once, then advanced further locally without
// re-pushing), so `git branch -d` refuses it as "not fully merged" even
// though the branch is a clean, already-merged ancestor of the primary
// branch. Cleanup must delete it anyway, based on ancestry to primary rather
// than upstream merge status.
func TestCleanupDeletesBranchDivergedFromUpstream(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	remoteParent := t.TempDir()
	runGit(t, remoteParent, "init", "--bare", "origin.git")
	remote := filepath.Join(remoteParent, "origin.git")
	runGit(t, repo, "remote", "add", "origin", remote)

	// Establish upstream tracking at the branch's initial (pre-work) state.
	runGit(t, lease.Path, "push", "-u", "origin", lease.Branch)

	// Advance the branch locally without pushing, so it is ahead of its
	// upstream by a commit that git branch -d would refuse to drop.
	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "worker change\n")
	runGit(t, lease.Path, "add", "feature.txt")
	runGit(t, lease.Path, "commit", "-m", "programmer: worker change (bd orcha-3ci)")

	if err := manager.MergeBack(context.Background(), lease); err != nil {
		t.Fatalf("MergeBack() error = %v", err)
	}

	if err := manager.Cleanup(context.Background(), lease); err != nil {
		t.Fatalf("Cleanup() error = %v, want nil despite divergent upstream", err)
	}

	if _, err := os.Stat(lease.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree path still exists: %v", err)
	}
	if branchExists(t, repo, lease.Branch) {
		t.Fatalf("branch %q still exists after cleanup", lease.Branch)
	}
}

// TestCleanupIsIdempotentWhenWorktreeAlreadyRemoved verifies that a retried
// Cleanup call does not hard-fail just because a prior (partial) Cleanup
// attempt already removed the worktree directory and git metadata.
func TestCleanupIsIdempotentWhenWorktreeAlreadyRemoved(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "worker change\n")
	runGit(t, lease.Path, "add", "feature.txt")
	runGit(t, lease.Path, "commit", "-m", "programmer: worker change (bd orcha-3ci)")

	if err := manager.MergeBack(context.Background(), lease); err != nil {
		t.Fatalf("MergeBack() error = %v", err)
	}

	// Simulate a prior Cleanup attempt that already removed the worktree.
	runGit(t, repo, "worktree", "remove", lease.Path)
	if _, err := os.Stat(lease.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree path still exists after manual removal: %v", err)
	}

	if err := manager.Cleanup(context.Background(), lease); err != nil {
		t.Fatalf("Cleanup() error = %v, want nil for already-removed worktree", err)
	}

	if branchExists(t, repo, lease.Branch) {
		t.Fatalf("branch %q still exists after cleanup", lease.Branch)
	}
}

func TestMergeBackRejectsDirtyWorkerCheckout(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "uncommitted\n")

	err = manager.MergeBack(context.Background(), lease)
	if err == nil {
		t.Fatal("MergeBack() error = nil, want dirty checkout failure")
	}
	if !IsWorkerDirty(err) {
		t.Fatalf("MergeBack() error does not satisfy IsWorkerDirty: %v", err)
	}
	if _, err := os.Stat(lease.Path); err != nil {
		t.Fatalf("worktree path missing after failed merge: %v", err)
	}
}

func TestAcquireConcurrentSameSpecReturnsAlreadyOwned(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	spec := Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	}

	start := make(chan struct{})
	results := make(chan struct {
		lease Lease
		err   error
	}, 2)

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, err := manager.Acquire(context.Background(), spec)
			results <- struct {
				lease Lease
				err   error
			}{lease: lease, err: err}
		}()
	}

	close(start)
	wg.Wait()
	close(results)

	var success Lease
	successes := 0
	alreadyOwned := 0
	for result := range results {
		switch {
		case result.err == nil:
			successes++
			success = result.lease
		case strings.Contains(result.err.Error(), "already owned"):
			alreadyOwned++
		default:
			t.Fatalf("Acquire() unexpected error = %v", result.err)
		}
	}

	if successes != 1 {
		t.Fatalf("Acquire() successes = %d, want 1", successes)
	}
	if alreadyOwned != 1 {
		t.Fatalf("Acquire() already-owned errors = %d, want 1", alreadyOwned)
	}
	manager.Release(success)
}

func TestReleaseDoesNotBlockOnConcurrentAcquireGitIO(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)

	var blockAdds atomic.Bool
	addStarted := make(chan struct{}, 1)
	releaseAdd := make(chan struct{})
	runner := func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) >= 3 && args[0] == "worktree" && args[1] == "add" && blockAdds.Load() {
			select {
			case addStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseAdd:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return defaultRunner(ctx, dir, args...)
	}

	manager, err := New(repo, WithRunner(runner))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	existing, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-1aa",
		Title:   "[programmer] existing lease",
	})
	if err != nil {
		t.Fatalf("Acquire(existing) error = %v", err)
	}

	blockAdds.Store(true)
	acquireDone := make(chan error, 1)
	go func() {
		_, err := manager.Acquire(context.Background(), Spec{
			Role:    "programmer",
			IssueID: "orcha-1ab",
			Title:   "[programmer] blocked acquire",
		})
		acquireDone <- err
	}()

	select {
	case <-addStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Acquire() did not reach worktree add")
	}

	releaseDone := make(chan struct{})
	go func() {
		manager.Release(existing)
		close(releaseDone)
	}()

	select {
	case <-releaseDone:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Release() blocked on concurrent Acquire git I/O")
	}

	close(releaseAdd)

	select {
	case err := <-acquireDone:
		if err != nil {
			t.Fatalf("Acquire(blocked) error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Acquire() did not complete after worktree add was released")
	}
}

func TestAcquireRejectsExistingUnmanagedWorktreePath(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	spec := Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	}
	targetPath := filepath.Join(defaultRootDir(repo), "programmer", "orcha-3ci", "dedicated-git-worktree")
	if err := os.MkdirAll(targetPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v", targetPath, err)
	}

	_, err = manager.Acquire(context.Background(), spec)
	if err == nil {
		t.Fatal("Acquire() error = nil, want unmanaged path rejection")
	}
	if !strings.Contains(err.Error(), "exists outside git worktree metadata") {
		t.Fatalf("Acquire() error = %v, want unmanaged path message", err)
	}
}

func TestMergeBackRejectsDirtyPrimaryCheckout(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "worker change\n")
	runGit(t, lease.Path, "add", "feature.txt")
	runGit(t, lease.Path, "commit", "-m", "programmer: worker change (bd orcha-3ci)")
	writeFile(t, filepath.Join(repo, "local.txt"), "primary dirt\n")

	err = manager.MergeBack(context.Background(), lease)
	if err == nil {
		t.Fatal("MergeBack() error = nil, want dirty primary failure")
	}
	if !strings.Contains(err.Error(), "primary checkout not ready") {
		t.Fatalf("MergeBack() error = %v, want primary checkout rejection", err)
	}
	if !IsPrimaryDirty(err) {
		t.Fatalf("IsPrimaryDirty(err) = false, want true; err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "feature.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("feature.txt present in primary after failed merge: %v", err)
	}
}

func TestMergeBackAllowsIgnoredPrimaryRuntimeState(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, ".gitignore"), ".orcha/\n")
	runGit(t, repo, "add", ".gitignore")
	runGit(t, repo, "commit", "-m", "ignore local runtime state")

	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "worker change\n")
	runGit(t, lease.Path, "add", "feature.txt")
	runGit(t, lease.Path, "commit", "-m", "programmer: worker change (bd orcha-3ci)")

	if err := os.MkdirAll(filepath.Join(repo, ".orcha"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.orcha) error = %v", err)
	}
	writeFile(t, filepath.Join(repo, ".orcha", "active-assignments.json"), "[]\n")

	if err := manager.MergeBack(context.Background(), lease); err != nil {
		t.Fatalf("MergeBack() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "feature.txt")); err != nil {
		t.Fatalf("merged file missing in primary checkout: %v", err)
	}
}

func TestMergeBackNotFastForwardableWhenMainAdvanced(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Acquire a worktree and add a commit on the implementation branch.
	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-fftest",
		Title:   "[programmer] ff-only test",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "worker change\n")
	runGit(t, lease.Path, "add", "feature.txt")
	runGit(t, lease.Path, "commit", "-m", "feature")

	// Advance main with a commit that makes the branch non-fast-forwardable.
	writeFile(t, filepath.Join(repo, "other.txt"), "main change\n")
	runGit(t, repo, "add", "other.txt")
	runGit(t, repo, "commit", "-m", "main advances")

	err = manager.MergeBack(context.Background(), lease)
	if err == nil {
		t.Fatal("MergeBack() error = nil, want ff-only refusal")
	}
	if !IsNotFastForwardable(err) {
		t.Fatalf("IsNotFastForwardable() = false, want true; err = %v", err)
	}
}

func TestMergeBackRejectsPrimaryOnWrongBranch(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	lease, err := manager.Acquire(context.Background(), Spec{
		Role:    "programmer",
		IssueID: "orcha-3ci",
		Title:   "[programmer] dedicated git worktree",
	})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer manager.Release(lease)

	writeFile(t, filepath.Join(lease.Path, "feature.txt"), "worker change\n")
	runGit(t, lease.Path, "add", "feature.txt")
	runGit(t, lease.Path, "commit", "-m", "programmer: worker change (bd orcha-3ci)")
	runGit(t, repo, "checkout", "-b", "other-branch")

	err = manager.MergeBack(context.Background(), lease)
	if err == nil {
		t.Fatal("MergeBack() error = nil, want wrong-primary-branch failure")
	}
	if !strings.Contains(err.Error(), `primary checkout on "other-branch", want "main"`) {
		t.Fatalf("MergeBack() error = %v, want wrong branch message", err)
	}
}

func TestCurrentBranchDetachedHEADReturnsError(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	manager, err := New(repo)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	runGit(t, repo, "checkout", "--detach")

	_, err = manager.currentBranch(context.Background(), repo)
	if err == nil {
		t.Fatal("currentBranch() error = nil, want detached HEAD failure")
	}
	if !strings.Contains(err.Error(), "resolve branch") {
		t.Fatalf("currentBranch() error = %v, want branch resolution error", err)
	}
}

func TestDirtyFilesClean(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	files, err := DirtyFiles(context.Background(), repo)
	if err != nil {
		t.Fatalf("DirtyFiles() error = %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("DirtyFiles() = %v, want empty", files)
	}
}

func TestDirtyFilesDirty(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "new.txt"), "uncommitted\n")

	files, err := DirtyFiles(context.Background(), repo)
	if err != nil {
		t.Fatalf("DirtyFiles() error = %v", err)
	}
	if len(files) == 0 {
		t.Fatal("DirtyFiles() = empty, want dirty files")
	}
	found := false
	for _, f := range files {
		if strings.Contains(f, "new.txt") {
			found = true
		}
	}
	if !found {
		t.Fatalf("DirtyFiles() = %v, want entry containing new.txt", files)
	}
}

func TestDirtyFilesModified(t *testing.T) {
	t.Parallel()

	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "README.md"), "modified\n")

	files, err := DirtyFiles(context.Background(), repo)
	if err != nil {
		t.Fatalf("DirtyFiles() error = %v", err)
	}
	if len(files) == 0 {
		t.Fatal("DirtyFiles() = empty, want dirty files")
	}
	found := false
	for _, f := range files {
		if strings.Contains(f, "README.md") {
			found = true
		}
	}
	if !found {
		t.Fatalf("DirtyFiles() = %v, want entry containing README.md", files)
	}
}

func newGitRepo(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not installed: %v", err)
	}

	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "config", "user.email", "test@example.com")
	runGit(t, repo, "config", "user.name", "Test User")
	writeFile(t, filepath.Join(repo, "README.md"), "seed\n")
	runGit(t, repo, "add", "README.md")
	runGit(t, repo, "commit", "-m", "seed")
	return repo
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", path, err)
	}
}

func branchExists(t *testing.T, repo, branch string) bool {
	t.Helper()

	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = repo
	err := cmd.Run()
	if err == nil {
		return true
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false
	}
	t.Fatalf("show-ref for %q failed: %v", branch, err)
	return false
}
