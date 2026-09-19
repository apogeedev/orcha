package gitworktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var rolePrefix = regexp.MustCompile(`^\s*\[[^\]]+\]\s*`)

// ErrNotFastForwardable is returned by MergeBack when git refuses the merge
// because the implementation branch cannot be fast-forwarded into the primary
// branch. Callers can use IsNotFastForwardable to distinguish this recoverable
// case from other merge failures.
var ErrNotFastForwardable = errors.New("gitworktree: branch cannot be fast-forward merged")

// IsNotFastForwardable reports whether err was caused by a fast-forward-only
// merge refusal, indicating the implementation branch needs to be rebased.
func IsNotFastForwardable(err error) bool {
	return errors.Is(err, ErrNotFastForwardable)
}

// ErrPrimaryDirty is returned by MergeBack when the primary checkout has
// uncommitted changes that prevent the merge. The condition is user-recoverable:
// once the working tree is cleaned, the next finalize tick will succeed.
var ErrPrimaryDirty = errors.New("gitworktree: primary checkout has uncommitted changes")

// IsPrimaryDirty reports whether err was caused by a dirty primary checkout.
func IsPrimaryDirty(err error) bool {
	return errors.Is(err, ErrPrimaryDirty)
}

// ErrWorkerDirty is returned by MergeBack when the worker (implementation)
// checkout has uncommitted changes that prevent the merge. The condition is
// user-recoverable: once the worktree is cleaned or the changes are committed,
// the next finalize tick will succeed.
var ErrWorkerDirty = errors.New("gitworktree: worker checkout has uncommitted changes")

// IsWorkerDirty reports whether err was caused by a dirty worker checkout.
func IsWorkerDirty(err error) bool {
	return errors.Is(err, ErrWorkerDirty)
}

type Runner func(ctx context.Context, dir string, args ...string) (string, error)

type Spec struct {
	Role    string
	IssueID string
	Title   string
}

type Lease struct {
	Role          string
	IssueID       string
	Branch        string
	Path          string
	PrimaryBranch string
}

type Manager struct {
	projectDir string
	rootDir    string
	run        Runner

	mu      sync.Mutex
	owned   map[string]Lease
	pending map[string]struct{}
}

func New(projectDir string, opts ...Option) (*Manager, error) {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return nil, errors.New("gitworktree: project dir is required")
	}

	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, fmt.Errorf("gitworktree: resolve project dir: %w", err)
	}

	cfg := options{
		run: defaultRunner,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	rootDir := cfg.rootDir
	if strings.TrimSpace(rootDir) == "" {
		rootDir = defaultRootDir(absProjectDir)
	} else {
		rootDir, err = filepath.Abs(rootDir)
		if err != nil {
			return nil, fmt.Errorf("gitworktree: resolve worktree root: %w", err)
		}
	}

	return &Manager{
		projectDir: absProjectDir,
		rootDir:    rootDir,
		run:        cfg.run,
		owned:      make(map[string]Lease),
		pending:    make(map[string]struct{}),
	}, nil
}

func (m *Manager) Acquire(ctx context.Context, spec Spec) (Lease, error) {
	role := slugComponent(spec.Role)
	if role == "" {
		return Lease{}, errors.New("gitworktree: role is required")
	}
	issueID, err := sanitizeIssueID(spec.IssueID)
	if err != nil {
		return Lease{}, fmt.Errorf("gitworktree: %w", err)
	}
	if issueID == "" {
		return Lease{}, errors.New("gitworktree: issue id is required")
	}

	titleSlug := slugFromTitle(spec.Title)
	if titleSlug == "" {
		titleSlug = "task"
	}

	lease := Lease{
		Role:    role,
		IssueID: issueID,
		Branch:  fmt.Sprintf("%s/%s/%s", role, issueID, titleSlug),
		Path:    filepath.Join(m.rootDir, role, issueID, titleSlug),
	}

	if err := m.reserveAcquire(lease); err != nil {
		return Lease{}, err
	}

	success := false
	defer func() {
		if !success {
			m.finishAcquire(lease, false)
		}
	}()

	primaryBranch, err := m.currentBranch(ctx, m.projectDir)
	if err != nil {
		return Lease{}, err
	}
	lease.PrimaryBranch = primaryBranch

	entries, err := m.list(ctx)
	if err != nil {
		return Lease{}, err
	}

	targetPath := filepath.Clean(lease.Path)
	for _, entry := range entries {
		switch {
		case entry.Branch == lease.Branch && samePath(entry.Path, targetPath):
			lease.Path = normalizePath(entry.Path)
			m.finishAcquire(lease, true)
			success = true
			return lease, nil
		case entry.Branch == lease.Branch:
			return Lease{}, fmt.Errorf("gitworktree: branch %q already checked out at %s", lease.Branch, entry.Path)
		case samePath(entry.Path, targetPath):
			return Lease{}, fmt.Errorf("gitworktree: path %q already used by branch %q", targetPath, entry.Branch)
		}
	}

	if _, err := os.Stat(targetPath); err == nil {
		return Lease{}, fmt.Errorf("gitworktree: path %q exists outside git worktree metadata", targetPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Lease{}, fmt.Errorf("gitworktree: inspect worktree path %q: %w", targetPath, err)
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return Lease{}, fmt.Errorf("gitworktree: create worktree parent for %q: %w", targetPath, err)
	}

	if exists, err := m.branchExists(ctx, lease.Branch); err != nil {
		return Lease{}, err
	} else if exists {
		if _, err := m.run(ctx, m.projectDir, "worktree", "add", targetPath, lease.Branch); err != nil {
			return Lease{}, fmt.Errorf("gitworktree: add existing branch %q at %q: %w", lease.Branch, targetPath, err)
		}
	} else {
		if _, err := m.run(ctx, m.projectDir, "worktree", "add", "-b", lease.Branch, targetPath, lease.PrimaryBranch); err != nil {
			return Lease{}, fmt.Errorf("gitworktree: create branch %q at %q from %q: %w", lease.Branch, targetPath, lease.PrimaryBranch, err)
		}
	}

	branch, err := m.currentBranch(ctx, targetPath)
	if err != nil {
		return Lease{}, err
	}
	if branch != lease.Branch {
		return Lease{}, fmt.Errorf("gitworktree: worktree %q on branch %q, want %q", targetPath, branch, lease.Branch)
	}

	lease.Path = normalizePath(targetPath)
	m.finishAcquire(lease, true)
	success = true
	return lease, nil
}

func (m *Manager) MergeBack(ctx context.Context, lease Lease) error {
	if err := m.ensureOwned(lease); err != nil {
		return err
	}
	if err := m.ensureClean(ctx, m.projectDir); err != nil {
		return fmt.Errorf("gitworktree: primary checkout not ready: %w", errors.Join(err, ErrPrimaryDirty))
	}
	if err := m.ensureClean(ctx, lease.Path); err != nil {
		return fmt.Errorf("gitworktree: worker checkout %q not ready: %w", lease.Path, errors.Join(err, ErrWorkerDirty))
	}

	currentPrimary, err := m.currentBranch(ctx, m.projectDir)
	if err != nil {
		return err
	}
	if currentPrimary != lease.PrimaryBranch {
		return fmt.Errorf("gitworktree: primary checkout on %q, want %q", currentPrimary, lease.PrimaryBranch)
	}

	currentWorker, err := m.currentBranch(ctx, lease.Path)
	if err != nil {
		return err
	}
	if currentWorker != lease.Branch {
		return fmt.Errorf("gitworktree: worker checkout on %q, want %q", currentWorker, lease.Branch)
	}

	if _, err := m.run(ctx, m.projectDir, "merge", "--ff-only", lease.Branch); err != nil {
		if isFFOnlyRefusal(err) {
			return fmt.Errorf("gitworktree: merge %q into %q: %w", lease.Branch, lease.PrimaryBranch, ErrNotFastForwardable)
		}
		return fmt.Errorf("gitworktree: merge %q into %q: %w", lease.Branch, lease.PrimaryBranch, err)
	}
	return nil
}

// isFFOnlyRefusal reports whether the error from git merge --ff-only is the
// specific "not possible to fast-forward" refusal rather than some other error.
func isFFOnlyRefusal(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not possible to fast-forward") ||
		strings.Contains(msg, "fatal: not possible to fast-forward, aborting")
}

func (m *Manager) Adopt(ctx context.Context, lease Lease) error {
	if strings.TrimSpace(lease.Branch) == "" {
		return errors.New("gitworktree: branch is required")
	}
	if strings.TrimSpace(lease.Path) == "" {
		return errors.New("gitworktree: path is required")
	}

	targetPath := normalizePath(lease.Path)

	m.mu.Lock()
	defer m.mu.Unlock()

	if current, ok := m.owned[lease.Branch]; ok {
		if samePath(current.Path, targetPath) {
			return nil
		}
		return fmt.Errorf("gitworktree: branch %q already owned at %q", lease.Branch, current.Path)
	}

	entries, err := m.list(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Branch == lease.Branch && samePath(entry.Path, targetPath) {
			lease.Path = normalizePath(entry.Path)
			m.owned[lease.Branch] = lease
			return nil
		}
	}

	return fmt.Errorf("gitworktree: worktree %q on branch %q not found", targetPath, lease.Branch)
}

func (m *Manager) Cleanup(ctx context.Context, lease Lease) error {
	if err := m.ensureOwned(lease); err != nil {
		return err
	}

	if _, err := m.run(ctx, m.projectDir, "worktree", "remove", lease.Path); err != nil {
		// Tolerate a worktree that a prior (partial) Cleanup attempt already
		// removed: if the directory is gone, there is nothing left to clean up
		// and this retry should proceed to the branch delete below.
		if _, statErr := os.Stat(lease.Path); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("gitworktree: remove worktree %q: %w", lease.Path, err)
		}
	}

	// `git branch -d` refuses to delete a branch with commits missing from its
	// configured upstream, even when the branch is already merged into the
	// primary branch (e.g. the branch tracks a divergent remote). Check
	// ancestry against the primary branch directly instead, then force-delete:
	// safe because -D only skips git's own merge-check, and the ancestry check
	// just proved the branch is fully reachable from the primary branch.
	if _, err := m.run(ctx, m.projectDir, "merge-base", "--is-ancestor", lease.Branch, lease.PrimaryBranch); err != nil {
		return fmt.Errorf("gitworktree: branch %q is not merged into %q, refusing to delete: %w", lease.Branch, lease.PrimaryBranch, err)
	}
	if _, err := m.run(ctx, m.projectDir, "branch", "-D", lease.Branch); err != nil {
		return fmt.Errorf("gitworktree: delete branch %q: %w", lease.Branch, err)
	}
	return nil
}

func (m *Manager) Release(lease Lease) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if current, ok := m.owned[lease.Branch]; ok && current.Path == lease.Path {
		delete(m.owned, lease.Branch)
	}
}

func (m *Manager) reserveAcquire(lease Lease) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.owned[lease.Branch]; ok {
		return fmt.Errorf("gitworktree: branch %q already owned by %s", lease.Branch, existing.IssueID)
	}
	if _, ok := m.pending[lease.Branch]; ok {
		return fmt.Errorf("gitworktree: branch %q already owned", lease.Branch)
	}
	m.pending[lease.Branch] = struct{}{}
	return nil
}

func (m *Manager) finishAcquire(lease Lease, own bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.pending, lease.Branch)
	if own {
		m.owned[lease.Branch] = lease
	}
}

type worktreeEntry struct {
	Path   string
	Branch string
}

func (m *Manager) list(ctx context.Context) ([]worktreeEntry, error) {
	out, err := m.run(ctx, m.projectDir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("gitworktree: list worktrees: %w", err)
	}

	var entries []worktreeEntry
	var current worktreeEntry
	flush := func() {
		if current.Path != "" {
			entries = append(entries, current)
			current = worktreeEntry{}
		}
	}

	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			flush()
			continue
		}

		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			current.Path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		case strings.HasPrefix(line, "branch refs/heads/"):
			current.Branch = strings.TrimSpace(strings.TrimPrefix(line, "branch refs/heads/"))
		}
	}
	flush()
	return entries, nil
}

func (m *Manager) branchExists(ctx context.Context, branch string) (bool, error) {
	_, err := m.run(ctx, m.projectDir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		return true, nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("gitworktree: check branch %q: %w", branch, err)
}

func (m *Manager) currentBranch(ctx context.Context, dir string) (string, error) {
	out, err := m.run(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("gitworktree: resolve branch in %q: %w", dir, err)
	}
	branch := strings.TrimSpace(out)
	if branch == "" {
		return "", fmt.Errorf("gitworktree: resolve branch in %q: empty result", dir)
	}
	return branch, nil
}

func (m *Manager) ensureClean(ctx context.Context, dir string) error {
	dirtyFiles, err := dirtyFiles(ctx, m.run, dir)
	if err != nil {
		return err
	}
	if len(dirtyFiles) > 0 {
		return errors.New("working tree has uncommitted changes")
	}
	return nil
}

// DirtyFiles returns the list of modified/untracked files in dir according to
// git status --porcelain. Returns a non-nil, non-empty slice when dirty.
func DirtyFiles(ctx context.Context, dir string) ([]string, error) {
	files, err := dirtyFiles(ctx, defaultRunner, dir)
	if err != nil {
		return nil, fmt.Errorf("gitworktree: %w", err)
	}
	return files, nil
}

// dirtyFiles is the shared status check for startup and merge finalization.
// runner is supplied by Manager in the latter case so its configured command
// execution behavior is preserved.
func dirtyFiles(ctx context.Context, runner Runner, dir string) ([]string, error) {
	out, err := runner(ctx, dir, "status", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("check git status in %q: %w", dir, err)
	}

	var files []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) != "" {
			files = append(files, strings.TrimSpace(line))
		}
	}
	return files, nil
}

func (m *Manager) ensureOwned(lease Lease) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	current, ok := m.owned[lease.Branch]
	if !ok {
		return fmt.Errorf("gitworktree: branch %q is not owned", lease.Branch)
	}
	if current.Path != lease.Path {
		return fmt.Errorf("gitworktree: branch %q owned at %q, not %q", lease.Branch, current.Path, lease.Path)
	}
	return nil
}

type options struct {
	rootDir string
	run     Runner
}

type Option func(*options)

func WithRootDir(rootDir string) Option {
	return func(cfg *options) {
		cfg.rootDir = rootDir
	}
}

func WithRunner(run Runner) Option {
	return func(cfg *options) {
		if run != nil {
			cfg.run = run
		}
	}
}

func defaultRootDir(projectDir string) string {
	parent := filepath.Dir(projectDir)
	name := filepath.Base(projectDir)
	return filepath.Join(parent, ".orcha", "worktrees", name)
}

func samePath(a, b string) bool {
	return normalizePath(a) == normalizePath(b)
}

func normalizePath(path string) string {
	path = filepath.Clean(path)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return path
}

func defaultRunner(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func slugFromTitle(title string) string {
	title = strings.TrimSpace(rolePrefix.ReplaceAllString(title, ""))
	if title == "" {
		return "task"
	}

	words := strings.Fields(title)
	if len(words) > 6 {
		words = words[:6]
	}
	parts := make([]string, 0, len(words))
	for _, word := range words {
		if slug := slugComponent(word); slug != "" {
			parts = append(parts, slug)
		}
	}
	if len(parts) == 0 {
		return "task"
	}

	slug := strings.Join(parts, "-")
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-")
	}
	if slug == "" {
		return "task"
	}
	return slug
}

// sanitizeIssueID validates that id consists solely of the bd short-ID
// alphabet ([a-zA-Z0-9_-]) and returns it verbatim. It never transforms the
// input, preserving exact round-trips through issueIDFromBranch. Returns
// ("", nil) for an empty id; returns an error if any character falls outside
// the alphabet (e.g. ".", space, "/", "..", leading/trailing whitespace).
func sanitizeIssueID(id string) (string, error) {
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return "", fmt.Errorf("invalid character %q in issue ID %q", r, id)
		}
	}
	return id, nil
}

func slugComponent(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}

	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
			lastDash = false
		case r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}

	out := strings.Trim(b.String(), "-")
	if len(out) > 32 {
		out = strings.TrimRight(out[:32], "-")
	}
	return out
}
