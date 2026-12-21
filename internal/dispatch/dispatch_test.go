package dispatch

// The reconciliation-loop tests run against a real bdd workspace (bdd.Init in
// a temp dir, through trackerstore.Store) with fakes only for tmux, the
// worktree manager, and git. No subprocess is ever spawned.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/gitworktree"
	"orcha/internal/roles"
	"orcha/internal/tmux"
	"orcha/internal/trackerstore"

	"github.com/apogeedev/bdd"
	_ "modernc.org/sqlite"
)

// claudeReadyPane satisfies agentruntime's claude readiness probe.
const claudeReadyPane = "Claude Code v2.0\n❯ "

type stubTmux struct {
	mu       sync.Mutex
	nextID   int
	windows  map[string]tmux.Window      // by window ID
	cmds     map[string]agentruntimeName // window ID → runtime spawned, for InspectWindow readiness
	panes    map[string]string           // window ID → pane content override
	visible  map[string]string           // window ID → CapturePane override, when it differs from InspectWindow
	capErrs  map[string]error            // window ID → CapturePane failure
	prompts  map[string][]string         // window ID → prompts delivered
	kickoffs map[string]string           // card ID → kickoff prompt passed to SpawnAgent
	cwds     map[string]string           // card ID → spawn cwd
	killed   []string
	keys     map[string][]string      // window ID → named keys sent
	onKey    func(window, key string) // runs with s.mu held
	// onVerifiedSend, when set, decides SendPromptVerified's result. An
	// error not wrapping tmux.ErrPromptNotSubmitted still records the
	// prompt: Enter was pressed before verification failed.
	onVerifiedSend func() error
	onSpawn        func(cardID string)
	resetCloseErr  error
}

func newStubTmux() *stubTmux {
	return &stubTmux{
		windows:  make(map[string]tmux.Window),
		cmds:     make(map[string]agentruntimeName),
		panes:    make(map[string]string),
		visible:  make(map[string]string),
		capErrs:  make(map[string]error),
		prompts:  make(map[string][]string),
		keys:     make(map[string][]string),
		kickoffs: make(map[string]string),
		cwds:     make(map[string]string),
	}
}

func (s *stubTmux) SpawnAgent(_ context.Context, _ string, runtimeName agentruntimeName, kickoffPrompt, role, cardID, _, _, shortDesc, cwd string, _ claudePermMode, _ codexPermMode, _ ...launchOptions) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := "[" + role + "] " + cardID
	if shortDesc != "" {
		name += " " + shortDesc
	}
	for _, w := range s.windows {
		if w.Name == name {
			return w.ID, fmt.Errorf("%w: %s", tmux.ErrWindowExists, name)
		}
	}
	s.nextID++
	id := fmt.Sprintf("@%d", s.nextID)
	s.windows[id] = tmux.Window{ID: id, Index: s.nextID, Name: name, CardID: cardID, Instance: "1-1-" + id}
	s.cmds[id] = runtimeName
	s.kickoffs[cardID] = kickoffPrompt
	s.cwds[cardID] = cwd
	if s.onSpawn != nil {
		s.onSpawn(cardID)
	}
	return id, nil
}

func (s *stubTmux) ListWindows(context.Context, string) ([]tmux.Window, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]tmux.Window, 0, len(s.windows))
	for _, w := range s.windows {
		out = append(out, w)
	}
	return out, nil
}

func (s *stubTmux) InspectWindow(_ context.Context, _ string, window string, _ int) (tmux.WindowState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.windows[window]; !ok {
		return tmux.WindowState{}, tmux.ErrWindowNotFound
	}
	pane := claudeReadyPane
	if p, ok := s.panes[window]; ok {
		pane = p
	}
	cmd := "claude"
	if rt, ok := s.cmds[window]; ok {
		cmd = rt.Command()
	}
	return tmux.WindowState{CurrentCommand: cmd, Pane: pane}, nil
}

func (s *stubTmux) CapturePane(ctx context.Context, session, window string, lastN int) (string, error) {
	state, err := s.InspectWindow(ctx, session, window, lastN)
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.capErrs[window]; e != nil {
		return "", e
	}
	if p, ok := s.visible[window]; ok {
		return p, err
	}
	return state.Pane, err
}

func (s *stubTmux) CapturePaneStyled(ctx context.Context, session, window string, lastN int) (string, error) {
	return s.CapturePane(ctx, session, window, lastN)
}

func (s *stubTmux) SendPrompt(_ context.Context, _ string, window, prompt string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.windows[window]; !ok {
		return tmux.ErrWindowNotFound
	}
	s.prompts[window] = append(s.prompts[window], prompt)
	return nil
}

func (s *stubTmux) SendPromptVerified(ctx context.Context, session, window, prompt string, _ func(context.Context) (bool, error)) error {
	if s.onVerifiedSend == nil {
		return s.SendPrompt(ctx, session, window, prompt)
	}
	err := s.onVerifiedSend()
	if errors.Is(err, tmux.ErrPromptNotSubmitted) {
		return err
	}
	if sendErr := s.SendPrompt(ctx, session, window, prompt); sendErr != nil {
		return sendErr
	}
	return err
}

func (s *stubTmux) KillWindow(_ context.Context, _ string, window string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.windows[window]; !ok {
		return tmux.ErrWindowNotFound
	}
	delete(s.windows, window)
	s.killed = append(s.killed, window)
	return nil
}

func (s *stubTmux) InterruptWindowInstance(ctx context.Context, win tmux.Window, key string) error {
	return s.SendKey(ctx, "", win.ID, key)
}

func (s *stubTmux) CloseWindowInstance(ctx context.Context, win tmux.Window) error {
	if s.resetCloseErr != nil {
		return s.resetCloseErr
	}
	return s.KillWindow(ctx, "", win.ID)
}

func (s *stubTmux) StopPipePane(context.Context, string, string) error { return nil }

func (s *stubTmux) SendKey(_ context.Context, _ string, window, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.windows[window]; !ok {
		return tmux.ErrWindowNotFound
	}
	s.keys[window] = append(s.keys[window], key)
	if s.onKey != nil {
		s.onKey(window, key)
	}
	return nil
}

func (s *stubTmux) windowCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.windows)
}

func (s *stubTmux) windowNamed(cardID string) (tmux.Window, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.windows {
		for _, f := range strings.Fields(w.Name) {
			if f == cardID {
				return w, true
			}
		}
	}
	return tmux.Window{}, false
}

// addWindow injects a pre-existing window (e.g. left over from a crashed
// daemon) without going through SpawnAgent.
func (s *stubTmux) addWindow(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	id := fmt.Sprintf("@%d", s.nextID)
	s.windows[id] = tmux.Window{ID: id, Index: s.nextID, Name: name}
	return id
}

// Aliases keep the stub signature readable while matching TmuxClient.
type (
	agentruntimeName = agentruntime.Name
	claudePermMode   = agentruntime.ClaudePermissionMode
	codexPermMode    = agentruntime.CodexPermissionMode
	launchOptions    = agentruntime.LaunchOptions
)

type stubWorktrees struct {
	mu       sync.Mutex
	root     string
	mergeErr map[string]error // branch → forced MergeBack error
	merged   []string
	cleaned  []string
}

func newStubWorktrees(root string) *stubWorktrees {
	return &stubWorktrees{root: root, mergeErr: make(map[string]error)}
}

func (f *stubWorktrees) leaseFor(spec gitworktree.Spec) gitworktree.Lease {
	return gitworktree.Lease{
		Role:          spec.Role,
		IssueID:       spec.IssueID,
		Branch:        spec.Role + "/" + spec.IssueID + "/task",
		Path:          filepath.Join(f.root, spec.Role, spec.IssueID),
		PrimaryBranch: "main",
	}
}

func (f *stubWorktrees) Acquire(_ context.Context, spec gitworktree.Spec) (gitworktree.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lease := f.leaseFor(spec)
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		return gitworktree.Lease{}, err
	}
	return lease, nil
}

func (f *stubWorktrees) MergeBack(_ context.Context, lease gitworktree.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.mergeErr[lease.Branch]; err != nil {
		return err
	}
	f.merged = append(f.merged, lease.Branch)
	return nil
}

func (f *stubWorktrees) Cleanup(_ context.Context, lease gitworktree.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleaned = append(f.cleaned, lease.Path)
	return os.RemoveAll(lease.Path)
}

func (f *stubWorktrees) Release(gitworktree.Lease) {}

// stubGit answers the git invocations the dispatcher makes.
type stubGit struct {
	mu        sync.Mutex
	dirty     map[string]bool // worktree path → has uncommitted changes
	ahead     map[string]int  // branch → commits ahead of main
	ancestors map[string]bool // branch → head already in main
	branches  []string        // local branches for for-each-ref
}

func newStubGit() *stubGit {
	return &stubGit{
		dirty:     make(map[string]bool),
		ahead:     make(map[string]int),
		ancestors: make(map[string]bool),
	}
}

func (g *stubGit) run(_ context.Context, dir string, args ...string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch args[0] {
	case "status":
		if g.dirty[dir] {
			return " M file.go\n", nil
		}
		return "", nil
	case "rev-list":
		spec := args[2] // "main..<branch>"
		branch := spec[strings.Index(spec, "..")+2:]
		return fmt.Sprintf("%d\n", g.ahead[branch]), nil
	case "merge-base":
		if g.ancestors[args[2]] {
			return "", nil
		}
		return "", errors.New("exit status 1")
	case "for-each-ref":
		pattern := args[2] // refs/heads/<glob>
		var out []string
		for _, b := range g.branches {
			if ok, _ := filepath.Match(strings.TrimPrefix(pattern, "refs/heads/"), b); ok {
				out = append(out, b)
			}
		}
		return strings.Join(out, "\n") + "\n", nil
	case "rev-parse":
		return "main\n", nil
	}
	return "", fmt.Errorf("stubGit: unhandled git %v", args)
}

// classifierStub fails the test when called unless allowed.
type classifierStub struct {
	t       *testing.T
	role    string
	allowed bool
	calls   int
	agent   *agentcfg.Agent
}

func (c *classifierStub) Classify(_ context.Context, title, _ string, _ []roles.Role) (string, *agentcfg.Agent, error) {
	c.calls++
	if !c.allowed {
		c.t.Errorf("classifier invoked for %q; labeled cards must not classify", title)
		return "", nil, errors.New("classifier must not run")
	}
	return c.role, c.agent, nil
}

type harness struct {
	t          *testing.T
	ctx        context.Context
	store      *trackerstore.Store
	tmux       *stubTmux
	worktrees  *stubWorktrees
	git        *stubGit
	classifier *classifierStub
	registry   *agentcfg.Registry
	d          *Dispatcher
	now        *time.Time
	nowMu      sync.Mutex
}

func newHarness(t *testing.T, mutate func(*Config)) *harness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := bdd.Init(ctx, bdd.InitOptions{Workspace: dir, Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	store := trackerstore.NewWithDB(db)
	t.Cleanup(func() { _ = store.Close() })

	agents := agentcfg.MergeWithDefaults(nil)
	registry, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	h := &harness{
		t:         t,
		ctx:       ctx,
		store:     store,
		tmux:      newStubTmux(),
		worktrees: newStubWorktrees(filepath.Join(dir, "worktrees")),
		git:       newStubGit(),
		registry:  registry,
	}
	h.classifier = &classifierStub{t: t, role: "programmer", agent: registry.Default()}
	start := time.Now()
	h.now = &start

	cfg := Config{
		Session:    "orcha-test",
		ProjectDir: dir,
		MaxActive:  4,
		Registry:   registry,
		Now: func() time.Time {
			h.nowMu.Lock()
			defer h.nowMu.Unlock()
			return *h.now
		},
		GitRun: h.git.run,
	}
	if mutate != nil {
		mutate(&cfg)
	}

	d, err := New(cfg, store, h.classifier, StaticRoles{{Tag: "programmer"}, {Tag: "qa"}, {Tag: "it"}}, h.tmux, h.worktrees, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	h.d = d
	return h
}

func (h *harness) advance(d time.Duration) {
	h.nowMu.Lock()
	defer h.nowMu.Unlock()
	*h.now = h.now.Add(d)
}

// pass runs one reconciliation pass and waits for spawn bootstraps to settle.
func (h *harness) pass() {
	h.t.Helper()
	if err := h.d.Reconcile(h.ctx); err != nil {
		h.t.Fatalf("Reconcile() error = %v", err)
	}
	waitCtx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
	defer cancel()
	if err := h.d.WaitForSpawns(waitCtx); err != nil {
		h.t.Fatalf("WaitForSpawns() error = %v", err)
	}
}

func TestOpenCodeReadinessBudgetFlowsToWorker(t *testing.T) {
	h := newHarness(t, nil)
	agent := &agentcfg.Agent{Family: agentcfg.FamilyOpencode}
	for _, tc := range []struct {
		configured, opencode, claude time.Duration
	}{
		{0, agentruntime.DefaultOpencodeReadyTimeout, DefaultReadyTimeout},
		{25 * time.Second, 25 * time.Second, 25 * time.Second},
	} {
		h.d.cfg.ReadyTimeout = tc.configured
		if got := h.d.readyTimeout(agentruntime.Opencode); got != tc.opencode {
			t.Errorf("OpenCode dispatch timeout = %v, want %v", got, tc.opencode)
		}
		if got := h.d.launchOptions(agent).OpencodeReadyTimeout; got != tc.opencode {
			t.Errorf("OpenCode worker timeout = %v, want %v", got, tc.opencode)
		}
		if got := h.d.readyTimeout(agentruntime.Claude); got != tc.claude {
			t.Errorf("Claude dispatch timeout = %v, want %v", got, tc.claude)
		}
	}
}

func TestWaitUntilReadyOpencode(t *testing.T) {
	t.Run("live process with verified user turn is ready without legacy footer", func(t *testing.T) {
		h := newHarness(t, nil)
		h.tmux.windows["@1"] = tmux.Window{ID: "@1"}
		h.tmux.cmds["@1"] = agentruntime.Opencode
		h.tmux.panes["@1"] = "OpenCode 1.18.23\nstarting session"
		var gotCWD, gotID string
		h.d.cfg.OpencodeReadinessVerifier = func(_ context.Context, windowID, cwd, correlationID, prompt string) (bool, error) {
			gotCWD, gotID = cwd, correlationID
			if windowID != "@1" || prompt != "kickoff" {
				t.Fatalf("verifier inputs = (%q, %q), want (@1, kickoff)", windowID, prompt)
			}
			return true, nil
		}

		if err := h.d.waitUntilReady(h.ctx, "@1", agentruntime.Opencode, "/worktree", "opaque-id", "kickoff"); err != nil {
			t.Fatalf("waitUntilReady() error = %v", err)
		}
		if gotCWD != "/worktree" || gotID != "opaque-id" {
			t.Fatalf("verifier inputs = (%q, %q), want (/worktree, opaque-id)", gotCWD, gotID)
		}
	})

	t.Run("startup failure fails fast with pane output", func(t *testing.T) {
		h := newHarness(t, nil)
		h.tmux.windows["@1"] = tmux.Window{ID: "@1"}
		h.tmux.cmds["@1"] = agentruntime.Opencode
		h.tmux.panes["@1"] = "Error: model provider is not configured"

		err := h.d.waitUntilReady(h.ctx, "@1", agentruntime.Opencode, "/worktree", "opaque-id", "kickoff")
		if err == nil || !strings.Contains(err.Error(), "model provider is not configured") {
			t.Fatalf("waitUntilReady() error = %v, want startup failure with pane output", err)
		}
	})

	t.Run("verified user turn wins over error-like agent output", func(t *testing.T) {
		h := newHarness(t, nil)
		h.tmux.windows["@1"] = tmux.Window{ID: "@1"}
		h.tmux.cmds["@1"] = agentruntime.Opencode
		h.tmux.panes["@1"] = "Error: the requested change is complete"
		h.d.cfg.OpencodeReadinessVerifier = func(context.Context, string, string, string, string) (bool, error) {
			return true, nil
		}

		if err := h.d.waitUntilReady(h.ctx, "@1", agentruntime.Opencode, "/worktree", "opaque-id", "kickoff"); err != nil {
			t.Fatalf("waitUntilReady() error = %v, want verified readiness", err)
		}
	})

	t.Run("early CLI exit fails fast with pane output", func(t *testing.T) {
		h := newHarness(t, nil)
		h.tmux.windows["@1"] = tmux.Window{ID: "@1"}
		h.tmux.cmds["@1"] = "zsh"
		h.tmux.panes["@1"] = "opencode: command not found"

		err := h.d.waitUntilReady(h.ctx, "@1", agentruntime.Opencode, "/worktree", "opaque-id", "kickoff")
		if err == nil || !strings.Contains(err.Error(), "opencode: command not found") {
			t.Fatalf("waitUntilReady() error = %v, want early-exit failure with pane output", err)
		}
	})

	t.Run("post-launch exit with retained OpenCode banner fails fast", func(t *testing.T) {
		h := newHarness(t, nil)
		h.tmux.windows["@1"] = tmux.Window{ID: "@1"}
		h.tmux.cmds["@1"] = "zsh"
		h.tmux.panes["@1"] = "OpenCode 1.18.23\ncompleted run\n%"

		err := h.d.waitUntilReady(h.ctx, "@1", agentruntime.Opencode, "/worktree", "opaque-id", "kickoff")
		if err == nil || !strings.Contains(err.Error(), "OpenCode 1.18.23") || !strings.Contains(err.Error(), "foreground command=\"zsh\"") {
			t.Fatalf("waitUntilReady() error = %v, want immediate post-launch exit failure", err)
		}
	})
}

func (h *harness) card(id string) *bdd.Card {
	h.t.Helper()
	c, err := h.store.GetCard(h.ctx, id)
	if err != nil {
		h.t.Fatalf("GetCard(%s) error = %v", id, err)
	}
	return c
}

// newImpl creates a labeled implementation card ready for dispatch.
func (h *harness) newImpl(title string, labels ...string) *bdd.Card {
	h.t.Helper()
	if labels == nil {
		labels = []string{"role:programmer", "runtime:claude"}
	}
	c, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
		Title:     title,
		Type:      bdd.CardTypeTask,
		Labels:    labels,
		CreatedBy: "test",
	})
	if err != nil {
		h.t.Fatalf("CreateCard() error = %v", err)
	}
	return c
}

// submitImpl walks a card through claim → worktree → awaiting_review the way
// the daemon and agent would, without running the loop.
func (h *harness) submitImpl(c *bdd.Card) *bdd.Card {
	h.t.Helper()
	if _, err := h.store.ClaimCard(h.ctx, c.ID, "claude"); err != nil {
		h.t.Fatalf("ClaimCard(%s) error = %v", c.ID, err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: c.ID, Title: c.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		h.t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, c.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		h.t.Fatalf("set worktree: %v", err)
	}
	status := bdd.StatusAwaitingReview
	if _, err := h.store.UpdateCard(h.ctx, c.ID, bdd.UpdateCard{Status: &status, Actor: "claude"}); err != nil {
		h.t.Fatalf("submit: %v", err)
	}
	return h.card(c.ID)
}

func (h *harness) reviewCardsFor(implID string) []bdd.Card {
	h.t.Helper()
	cards, err := h.store.ListCards(h.ctx, bdd.ListOptions{Labels: []string{"review-of:" + implID}, All: true})
	if err != nil {
		h.t.Fatalf("ListCards(review-of) error = %v", err)
	}
	return cards
}

// --- Dispatch and claim ---

func TestDispatchClaimsBeforeSpawn(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Add retry logic to the poller")

	h.tmux.onSpawn = func(cardID string) {
		c := h.card(cardID)
		if c.Status != bdd.StatusInProgress {
			t.Errorf("at spawn time status = %s, want in_progress", c.Status)
		}
		if c.Assignee == "" {
			t.Error("at spawn time assignee is empty; daemon must claim before spawning")
		}
		if c.Worktree == "" {
			t.Error("at spawn time worktree is not persisted on the card")
		}
	}
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress || c.Assignee != "claude" {
		t.Fatalf("card after dispatch = %s/%q, want in_progress/claude", c.Status, c.Assignee)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); !ok {
		t.Fatal("no window spawned for dispatched card")
	}
	kickoff := h.tmux.kickoffs[impl.ID]
	for _, want := range []string{"bdd rune get role/programmer", "bdd rune get conventions/main", "bdd update " + impl.ID + " --status awaiting_review"} {
		if !strings.Contains(kickoff, want) {
			t.Errorf("kickoff prompt missing %q:\n%s", want, kickoff)
		}
	}
	for _, forbidden := range []string{"--claim", "bd show", "merge-ready"} {
		if strings.Contains(kickoff, forbidden) {
			t.Errorf("kickoff prompt contains forbidden %q", forbidden)
		}
	}
}

// TestLaunchOptionsSetsBDDWorkspace covers bd orcha-zx6f4a (ported from the
// old TestKickoffPromptUsesConfiguredWorkspaceDir, bd orcha-aldjb): the
// daemon spawns implementer windows in per-card git worktrees that live
// outside the project directory tree, so bdd's upward-walking workspace
// discovery can't find .bdd/bdd.sqlite from there. Dispatcher.launchOptions
// must export BDD_WORKSPACE (pointing at the durable workspace, which can
// differ from ProjectDir per config.Workspace.Path) into every spawned
// window's environment, not just default silently to the worktree cwd.
func TestLaunchOptionsSetsBDDWorkspace(t *testing.T) {
	t.Parallel()
	otherWorkspace := t.TempDir()
	h := newHarness(t, func(cfg *Config) { cfg.WorkspaceDir = otherWorkspace })

	opts := h.d.launchOptions(&agentcfg.Agent{})
	if got := opts.Env["BDD_WORKSPACE"]; got != otherWorkspace {
		t.Errorf("launchOptions Env[BDD_WORKSPACE] = %q, want %q", got, otherWorkspace)
	}
	if opts.Env["BDD_WORKSPACE"] == h.d.cfg.ProjectDir {
		t.Errorf("launchOptions Env[BDD_WORKSPACE] points at ProjectDir instead of the configured WorkspaceDir")
	}
}

// TestLaunchOptionsDoesNotMutateAgentEnvs covers AC3: agent.Envs is a shared
// map reused across every spawn of an agent config, so launchOptions must
// copy it rather than write BDD_WORKSPACE into it in place — an in-place
// write would leak across concurrent dispatches.
func TestLaunchOptionsDoesNotMutateAgentEnvs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	agent := &agentcfg.Agent{Envs: map[string]string{"FOO": "bar"}}

	h.d.launchOptions(agent)

	if _, ok := agent.Envs["BDD_WORKSPACE"]; ok {
		t.Error("launchOptions mutated agent.Envs in place by adding BDD_WORKSPACE")
	}
	if len(agent.Envs) != 1 || agent.Envs["FOO"] != "bar" {
		t.Errorf("agent.Envs was mutated: %v", agent.Envs)
	}
}

// TestLaunchOptionsHandlesNilEnvs covers AC4: agent.Envs is nil for most
// agent configs (see agentcfg tests), and launchOptions must not panic
// assigning into it.
func TestLaunchOptionsHandlesNilEnvs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.WorkspaceDir = "/projects/orcha" })

	opts := h.d.launchOptions(&agentcfg.Agent{Envs: nil})

	if got := opts.Env["BDD_WORKSPACE"]; got != "/projects/orcha" {
		t.Errorf("launchOptions Env[BDD_WORKSPACE] = %q, want %q", got, "/projects/orcha")
	}
}

// TestLaunchOptionsDaemonWorkspaceOverridesAgentEnvs covers AC5: the
// daemon's WorkspaceDir is the sole authoritative source for BDD_WORKSPACE;
// per-agent BDD_WORKSPACE configuration is unsupported and must be
// overridden, not merged or preferred.
func TestLaunchOptionsDaemonWorkspaceOverridesAgentEnvs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.WorkspaceDir = "/projects/orcha" })
	agent := &agentcfg.Agent{Envs: map[string]string{"BDD_WORKSPACE": "/somewhere/else"}}

	opts := h.d.launchOptions(agent)

	if got := opts.Env["BDD_WORKSPACE"]; got != "/projects/orcha" {
		t.Errorf("launchOptions Env[BDD_WORKSPACE] = %q, want daemon WorkspaceDir %q", got, "/projects/orcha")
	}
}

func TestLabeledCardSkipsClassifier(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.newImpl("Labeled work") // role:programmer runtime:claude
	h.pass()
	if h.classifier.calls != 0 {
		t.Fatalf("classifier calls = %d, want 0 for labeled card", h.classifier.calls)
	}
}

// TestPreLabeledCardStillGetsModelEffortLabels verifies that a card which
// already carries role:/runtime: labels before dispatch (the common case for
// Director-authored cards) still gets model:/effort: labels written on
// spawn — the early-return path in resolveRoleRuntime must not skip this.
func TestPreLabeledCardStillGetsModelEffortLabels(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Labeled work") // role:programmer runtime:claude
	h.pass()

	c := h.card(impl.ID)
	agent := h.registry.Default()
	if !hasLabel(c.Labels, modelLabelPrefix+agent.Model) {
		t.Errorf("labels %v missing persisted %s%s", c.Labels, modelLabelPrefix, agent.Model)
	}
	if !hasLabel(c.Labels, effortLabelPrefix+agent.Effort) {
		t.Errorf("labels %v missing persisted %s%s", c.Labels, effortLabelPrefix, agent.Effort)
	}
}

// TestModelEffortLabelsNotDuplicatedOnRedispatch verifies re-dispatching a
// card that already carries model:/effort: labels does not add duplicate or
// conflicting labels — the write is guarded by "no label with this prefix
// already present", not by "we just classified".
func TestModelEffortLabelsNotDuplicatedOnRedispatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Pre-labeled work", "role:programmer", "runtime:claude", "model:custom-model", "effort:low")
	h.pass()

	c := h.card(impl.ID)
	if !hasLabel(c.Labels, "model:custom-model") {
		t.Errorf("labels %v lost the pre-existing model:custom-model", c.Labels)
	}
	if !hasLabel(c.Labels, "effort:low") {
		t.Errorf("labels %v lost the pre-existing effort:low", c.Labels)
	}
	if hasLabel(c.Labels, "model:sonnet") {
		t.Errorf("labels %v gained a conflicting default model label", c.Labels)
	}
	if hasLabel(c.Labels, "effort:medium") {
		t.Errorf("labels %v gained a conflicting default effort label", c.Labels)
	}
	count := 0
	for _, l := range c.Labels {
		if strings.HasPrefix(strings.ToLower(l), modelLabelPrefix) {
			count++
		}
	}
	if count != 1 {
		t.Errorf("model label count = %d, want 1 (no duplicates), labels=%v", count, c.Labels)
	}
}

func TestUnlabeledCardClassifiedAndLabeled(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.classifier.allowed = true
	h.classifier.role = "it"
	impl := h.newImpl("Tune llama-server flags", "orcha-unlabeled")
	h.pass()

	if h.classifier.calls != 1 {
		t.Fatalf("classifier calls = %d, want 1", h.classifier.calls)
	}
	c := h.card(impl.ID)
	if !hasLabel(c.Labels, "role:it") {
		t.Errorf("labels %v missing persisted role:it", c.Labels)
	}
	if !hasLabel(c.Labels, "runtime:claude") {
		t.Errorf("labels %v missing persisted runtime:claude", c.Labels)
	}
	if c.Status != bdd.StatusInProgress {
		t.Errorf("status = %s, want in_progress", c.Status)
	}
}

// --- Review-card lifecycle ---

func TestAwaitingReviewCreatesExactlyOneReviewCard(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Implement feature X"))

	h.pass()
	h.pass() // second pass must reuse, not duplicate

	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want exactly 1", len(reviews))
	}
	rc := reviews[0]
	if !hasLabel(rc.Labels, "role:qa") {
		t.Errorf("review labels %v missing role:qa (programmer work is reviewed by qa)", rc.Labels)
	}
	if !hasLabel(rc.Labels, "runtime:codex") {
		t.Errorf("review labels %v missing runtime:codex (claude's configured reviewer)", rc.Labels)
	}
	if strings.Contains(rc.Title, "[") {
		t.Errorf("review title %q contains bracket tags; titles must be plain prose", rc.Title)
	}
	for _, p := range rc.Parents {
		if p.ID == impl.ID {
			t.Error("review card must not have the implementation as a bdd parent")
		}
	}
}

func TestDuplicateReviewCardsEscalateHuman(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Ambiguous work"))
	for i := 0; i < 2; i++ {
		if _, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
			Title:     fmt.Sprintf("Review %s attempt %d", impl.ID, i),
			Type:      bdd.CardTypeTask,
			Labels:    []string{"review-of:" + impl.ID},
			CreatedBy: "test",
		}); err != nil {
			t.Fatalf("CreateCard: %v", err)
		}
	}

	h.pass()

	if !hasLabel(h.card(impl.ID).Labels, humanLabel) {
		t.Fatal("implementation with duplicate review cards was not flagged human")
	}
}

// TestReviewCardSubmittedForReviewEscalatesWithoutMetaReview covers the
// observed chain from bd orcha-00lpi: a reviewer mistakenly ran the
// implementer submission step (`bdd update <review-id> --status
// awaiting_review`) on its own review card instead of applying a verdict
// label. Section 5/13 of docs/WORKFLOW.md forbid a review card ever being
// reviewed, so the daemon must escalate to a human rather than treating the
// review card as an implementation and creating a review-of-review card.
func TestReviewCardSubmittedForReviewEscalatesWithoutMetaReview(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Implement feature X"))

	h.d.Pause() // keep the daemon from dispatching the review; only its creation matters here
	h.pass()    // daemon creates the review card
	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want exactly 1", len(reviews))
	}
	review := reviews[0]

	// The reviewer errantly submits its own review card as if it were an
	// implementation, instead of applying a verdict label.
	status := bdd.StatusAwaitingReview
	if _, err := h.store.UpdateCard(h.ctx, review.ID, bdd.UpdateCard{Status: &status, Actor: "codex"}); err != nil {
		t.Fatalf("mark review awaiting_review: %v", err)
	}

	h.pass()
	h.pass() // idempotent: a repeated pass must not compound the escalation

	if !hasLabel(h.card(review.ID).Labels, humanLabel) {
		t.Fatal("review card that entered awaiting_review was not escalated to human")
	}
	if metaReviews := h.reviewCardsFor(review.ID); len(metaReviews) != 0 {
		t.Fatalf("meta-review cards created for the review card = %d, want 0: %v", len(metaReviews), metaReviews)
	}
	// The implementation's own review linkage must remain exactly the one
	// card created above — no duplicate or replacement review card.
	if implReviews := h.reviewCardsFor(impl.ID); len(implReviews) != 1 || implReviews[0].ID != review.ID {
		t.Fatalf("review-of:%s cards = %v, want exactly [%s]", impl.ID, implReviews, review.ID)
	}
	if h.tmux.windowCount() != 0 {
		t.Fatal("a window was spawned for the escalated review card")
	}
}

// TestReviewerWindowSurvivesAcrossPasses is the end-to-end regression test
// for orcha-ufuft6: the daemon-created review title ("Review <implID>: ...")
// embeds the implementation's card ID as plain text, and the reviewer's
// spawned window name (built from that title via shortDescription) contains
// the implID as a standalone field. A pass reconciling the still
// awaiting_review implementation must not mistake the reviewer's window for
// the implementation's and kill it out from under the reviewer.
func TestReviewerWindowSurvivesAcrossPasses(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Implement feature X"))

	h.pass() // creates the review card
	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want exactly 1", len(reviews))
	}
	review := reviews[0]
	if !strings.Contains(review.Title, impl.ID) {
		t.Fatalf("review title %q does not embed impl ID %q; test no longer exercises the bug", review.Title, impl.ID)
	}

	h.pass() // dispatches the reviewer window

	winID, ok := h.tmux.windowNamed(review.ID)
	if !ok {
		t.Fatalf("no reviewer window found for review %s", review.ID)
	}
	if !strings.Contains(winID.Name, impl.ID) {
		t.Fatalf("reviewer window name %q does not embed impl ID %q; test no longer exercises the bug", winID.Name, impl.ID)
	}

	h.pass() // must not kill the reviewer window while resolving the impl card

	h.tmux.mu.Lock()
	_, alive := h.tmux.windows[winID.ID]
	h.tmux.mu.Unlock()
	if !alive {
		t.Fatal("reviewer window was killed because its name mentions the implementation's card ID")
	}
	if got := h.card(impl.ID).Status; got != bdd.StatusAwaitingReview {
		t.Fatalf("impl status = %s, want awaiting_review (unaffected)", got)
	}
}

func TestReviewDispatchRunsInImplWorktree(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Reviewed work"))

	h.pass() // creates review card
	h.pass() // dispatches reviewer

	reviews := h.reviewCardsFor(impl.ID)
	rc := h.card(reviews[0].ID)
	if rc.Status != bdd.StatusInProgress {
		t.Fatalf("review status = %s, want in_progress (claimed by daemon)", rc.Status)
	}
	if rc.Assignee == "" {
		t.Fatal("review assignee empty; daemon must claim before spawning reviewer")
	}
	implWorktree := h.card(impl.ID).Worktree
	if got := h.tmux.cwds[rc.ID]; got != implWorktree {
		t.Fatalf("reviewer cwd = %q, want implementation worktree %q", got, implWorktree)
	}
	kickoff := h.tmux.kickoffs[rc.ID]
	for _, want := range []string{verdictApprovedLabel, verdictChangesNeededLabel, "bdd note " + rc.ID} {
		if !strings.Contains(kickoff, want) {
			t.Errorf("reviewer prompt missing %q", want)
		}
	}
}

// --- Verdicts, finalization, resume ---

// approveAndConsume walks the review through reviewer verdict + daemon
// consumption, leaving the review closed with the verdict label retained.
func (h *harness) applyVerdict(implID, verdict string) bdd.Card {
	h.t.Helper()
	h.pass() // ensure review card exists
	h.pass() // ensure reviewer claimed/spawned
	reviews := h.reviewCardsFor(implID)
	if len(reviews) != 1 {
		h.t.Fatalf("review cards = %d, want 1", len(reviews))
	}
	if _, err := h.store.AddLabel(h.ctx, reviews[0].ID, verdict); err != nil {
		h.t.Fatalf("AddLabel(%s): %v", verdict, err)
	}
	h.pass() // daemon consumes verdict: closes review card
	rc := h.card(reviews[0].ID)
	if rc.Status != bdd.StatusClosed {
		h.t.Fatalf("review status after verdict = %s, want closed", rc.Status)
	}
	return *rc
}

func TestApprovedVerdictMergesAndCloses(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Approved work"))
	h.git.ahead["programmer/"+impl.ID+"/task"] = 1

	h.applyVerdict(impl.ID, verdictApprovedLabel)
	h.pass() // finalization

	c := h.card(impl.ID)
	if c.Status != bdd.StatusClosed {
		t.Fatalf("impl status = %s, want closed after approval", c.Status)
	}
	branch := "programmer/" + impl.ID + "/task"
	found := false
	for _, m := range h.worktrees.merged {
		if m == branch {
			found = true
		}
	}
	if !found {
		t.Fatalf("branch %s was not ff-merged; merged = %v", branch, h.worktrees.merged)
	}
}

func TestFinalizeReplaysAfterCrashBetweenMergeAndClose(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Crash replay work"))
	branch := "programmer/" + impl.ID + "/task"
	// Simulate the daemon having merged already: branch head is an ancestor
	// of main. The card is still awaiting_review with an approved verdict.
	h.git.ancestors[branch] = true

	h.applyVerdict(impl.ID, verdictApprovedLabel)
	h.pass()

	if got := h.card(impl.ID).Status; got != bdd.StatusClosed {
		t.Fatalf("impl status = %s, want closed via ancestry-check replay", got)
	}
	if len(h.worktrees.merged) != 0 {
		t.Fatalf("MergeBack was called (%v); replay must skip the merge", h.worktrees.merged)
	}
}

func TestChangesNeededResumesInSameWorktree(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Needs changes"))
	worktree := h.card(impl.ID).Worktree

	rc := h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass() // resume pass

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("impl status = %s, want in_progress after changes-needed", c.Status)
	}
	if c.Assignee == "" {
		t.Fatal("assignee cleared on resume; wip→wip transition must retain it")
	}
	if c.Worktree != worktree {
		t.Fatalf("worktree changed on resume: %q → %q", worktree, c.Worktree)
	}
	// The card must never have passed through open.
	events, err := h.store.Events(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	for _, ev := range events {
		if ev.Action == "release" {
			t.Error("impl was released (through open) during resume; must go awaiting_review→in_progress directly")
		}
	}
	if got := h.tmux.cwds[impl.ID]; got != worktree {
		t.Fatalf("resume spawn cwd = %q, want stored worktree %q", got, worktree)
	}
	prompt := h.tmux.kickoffs[impl.ID]
	if !strings.Contains(prompt, rc.ID) {
		t.Errorf("resume prompt does not reference review card %s:\n%s", rc.ID, prompt)
	}
	if !strings.Contains(prompt, "changes-needed") {
		t.Errorf("resume prompt does not mention the changes-needed verdict")
	}
}

func TestResubmissionClearsVerdictAndReopensReview(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Round two work"))
	rc := h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass() // resume: impl back to in_progress

	// The implementer addresses feedback and resubmits.
	status := bdd.StatusAwaitingReview
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Status: &status, Actor: "claude"}); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	h.pass()

	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want the single card reused", len(reviews))
	}
	got := h.card(rc.ID)
	if got.Status != bdd.StatusOpen {
		t.Fatalf("review status = %s, want open (reopened for round 2)", got.Status)
	}
	if verdictOf(*got) != "" {
		t.Fatalf("review still carries verdict %q; must be cleared before reopen", verdictOf(*got))
	}
	if got.Assignee != "" {
		t.Fatalf("review assignee = %q, want cleared by ReopenCard", got.Assignee)
	}
}

func TestRoundCapEscalatesInsteadOfResuming(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.MaxReviewRounds = 1 })
	impl := h.submitImpl(h.newImpl("Ping-pong work"))

	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()

	c := h.card(impl.ID)
	if !hasLabel(c.Labels, humanLabel) {
		t.Fatalf("impl not flagged human at round cap; labels = %v", c.Labels)
	}
	if c.Status != bdd.StatusAwaitingReview {
		t.Fatalf("impl status = %s, want still awaiting_review (not resumed)", c.Status)
	}
}

func TestOverrideRaisesRoundCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.MaxReviewRounds = 10 })
	impl := h.submitImpl(h.newImpl("Raised cap work", "role:programmer", "runtime:claude", "override-max-rounds:20"))

	for i := 0; i < 19; i++ {
		h.applyVerdict(impl.ID, verdictChangesNeededLabel)
		h.pass() // resume pass
		c := h.card(impl.ID)
		if hasLabel(c.Labels, humanLabel) {
			t.Fatalf("round %d: impl escalated to human before exhausting the overridden cap of 20; labels = %v", i+1, c.Labels)
		}
		if c.Status != bdd.StatusInProgress {
			t.Fatalf("round %d: impl status = %s, want in_progress (resumed)", i+1, c.Status)
		}
		h.resubmitForNextRound(impl.ID)
	}

	// The 20th changes-needed verdict derives round 21 (> overridden cap of 20): must escalate.
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()

	c := h.card(impl.ID)
	if !hasLabel(c.Labels, humanLabel) {
		t.Fatalf("impl not flagged human once round exceeds the overridden cap of 20; labels = %v", c.Labels)
	}

	notes, err := h.store.Notes(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("Notes(%s): %v", impl.ID, err)
	}
	if len(notes) == 0 {
		t.Fatal("no note recorded for escalation reason")
	}
	last := notes[len(notes)-1]
	if !strings.Contains(last.Body, "cap of 20") {
		t.Errorf("escalation note = %q, want it to name the effective cap of 20", last.Body)
	}
}

func TestOverrideLowersRoundCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil) // default cap of 10
	impl := h.submitImpl(h.newImpl("Lowered cap work", "role:programmer", "runtime:claude", "override-max-rounds:3"))

	// First two changes-needed verdicts derive rounds 2 and 3 (<= overridden
	// cap of 3): must resume despite the configured default of 10.
	for i := 0; i < 2; i++ {
		h.applyVerdict(impl.ID, verdictChangesNeededLabel)
		h.pass()
		c := h.card(impl.ID)
		if hasLabel(c.Labels, humanLabel) {
			t.Fatalf("verdict %d: impl escalated before exhausting the overridden cap of 3; labels = %v", i+1, c.Labels)
		}
		h.resubmitForNextRound(impl.ID)
	}

	// Third changes-needed verdict derives round 4 (> overridden cap of 3):
	// escalates, even though the configured default is 10.
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()
	c := h.card(impl.ID)
	if !hasLabel(c.Labels, humanLabel) {
		t.Fatalf("impl not flagged human once round exceeds the overridden cap of 3; labels = %v", c.Labels)
	}
}

func TestMalformedOverrideFallsBackToConfiguredCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.MaxReviewRounds = 1 })
	impl := h.submitImpl(h.newImpl("Malformed override work", "role:programmer", "runtime:claude", "override-max-rounds:abc"))

	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()

	c := h.card(impl.ID)
	if !hasLabel(c.Labels, humanLabel) {
		t.Fatalf("impl not flagged human at configured cap despite malformed override; labels = %v", c.Labels)
	}
	notes, err := h.store.Notes(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("Notes(%s): %v", impl.ID, err)
	}
	last := notes[len(notes)-1]
	if !strings.Contains(last.Body, "cap of 1") {
		t.Errorf("escalation note = %q, want it to name the configured cap of 1 (malformed override ignored)", last.Body)
	}
}

// resubmitForNextRound puts a resumed implementation card back into
// awaiting_review so another review round can be driven against it, mirroring
// what an implementer does after addressing feedback.
func (h *harness) resubmitForNextRound(implID string) {
	h.t.Helper()
	status := bdd.StatusAwaitingReview
	if _, err := h.store.UpdateCard(h.ctx, implID, bdd.UpdateCard{Status: &status, Actor: "claude"}); err != nil {
		h.t.Fatalf("resubmit: %v", err)
	}
	h.pass()
}

func TestFiveChangesNeededRoundsDoNotEscalateAtDefaultCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil) // no MaxReviewRounds override: pins the production default.
	impl := h.submitImpl(h.newImpl("Five rounds of feedback"))

	for i := 0; i < 5; i++ {
		h.applyVerdict(impl.ID, verdictChangesNeededLabel)
		h.pass() // resume pass
		c := h.card(impl.ID)
		if hasLabel(c.Labels, humanLabel) {
			t.Fatalf("round %d: impl escalated to human at default cap; labels = %v", i+1, c.Labels)
		}
		if c.Status != bdd.StatusInProgress {
			t.Fatalf("round %d: impl status = %s, want in_progress (resumed)", i+1, c.Status)
		}
		if i < 4 {
			h.resubmitForNextRound(impl.ID)
		}
	}
}

func TestDefaultCapEscalatesOnlyAfterTenRounds(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil) // no MaxReviewRounds override: pins the production default.
	impl := h.submitImpl(h.newImpl("Ten rounds of feedback"))

	// The 9th changes-needed verdict derives round 10 (== cap): must not escalate.
	for i := 0; i < 9; i++ {
		h.applyVerdict(impl.ID, verdictChangesNeededLabel)
		h.pass() // resume pass
		c := h.card(impl.ID)
		if hasLabel(c.Labels, humanLabel) {
			t.Fatalf("round %d: impl escalated to human before exhausting the cap; labels = %v", i+1, c.Labels)
		}
		if c.Status != bdd.StatusInProgress {
			t.Fatalf("round %d: impl status = %s, want in_progress (resumed)", i+1, c.Status)
		}
		h.resubmitForNextRound(impl.ID)
	}

	// The 10th changes-needed verdict derives round 11 (> cap): must escalate.
	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()

	c := h.card(impl.ID)
	if !hasLabel(c.Labels, humanLabel) {
		t.Fatalf("impl not flagged human once round exceeds the cap of 10; labels = %v", c.Labels)
	}
	if c.Status != bdd.StatusAwaitingReview {
		t.Fatalf("impl status = %s, want still awaiting_review (not resumed)", c.Status)
	}

	notes, err := h.store.Notes(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("Notes(%s): %v", impl.ID, err)
	}
	if len(notes) == 0 {
		t.Fatal("no note recorded for escalation reason")
	}
	last := notes[len(notes)-1]
	if !strings.Contains(last.Body, "cap") {
		t.Errorf("escalation note = %q, want it to describe the round cap", last.Body)
	}
}

func TestEscalatedCardNotReEscalatedOnRepeatedReconcile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.MaxReviewRounds = 1 })
	impl := h.submitImpl(h.newImpl("Ping-pong work"))

	h.applyVerdict(impl.ID, verdictChangesNeededLabel)
	h.pass()

	c := h.card(impl.ID)
	if !hasLabel(c.Labels, humanLabel) {
		t.Fatalf("impl not flagged human at round cap; labels = %v", c.Labels)
	}
	notesAfterFirst, err := h.store.Notes(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("Notes(%s): %v", impl.ID, err)
	}

	// Extra reconciliation passes over the already-escalated card must be
	// inert: no duplicate escalation note and no re-dispatch.
	h.pass()
	h.pass()

	notesAfterMore, err := h.store.Notes(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("Notes(%s): %v", impl.ID, err)
	}
	if len(notesAfterMore) != len(notesAfterFirst) {
		t.Fatalf("notes = %d after extra passes, want unchanged %d (no duplicate escalation)", len(notesAfterMore), len(notesAfterFirst))
	}

	final := h.card(impl.ID)
	if final.Status != bdd.StatusAwaitingReview {
		t.Fatalf("impl status = %s, want still awaiting_review (not re-dispatched)", final.Status)
	}
	if h.tmux.cwds[impl.ID] != "" {
		t.Errorf("impl window respawned for an escalated card")
	}
}

func TestSelfTestFinalizesWithoutReviewCard(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Dogfood run", "role:programmer", "runtime:claude", selfTestLabel)
	h.submitImpl(impl)
	h.git.ahead["programmer/"+impl.ID+"/task"] = 1

	h.pass()

	if got := h.card(impl.ID).Status; got != bdd.StatusClosed {
		t.Fatalf("selftest impl status = %s, want closed without review", got)
	}
	if reviews := h.reviewCardsFor(impl.ID); len(reviews) != 0 {
		t.Fatalf("selftest created %d review card(s), want 0", len(reviews))
	}
}

func TestNotFastForwardSpawnsRepair(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Divergent work"))
	branch := "programmer/" + impl.ID + "/task"
	h.worktrees.mergeErr[branch] = fmt.Errorf("gitworktree: merge: %w", gitworktree.ErrNotFastForwardable)

	h.applyVerdict(impl.ID, verdictApprovedLabel)
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusInProgress {
		t.Fatalf("impl status = %s, want in_progress for merge repair", c.Status)
	}
	prompt := h.tmux.kickoffs[impl.ID]
	if !strings.Contains(prompt, "Rebase") && !strings.Contains(prompt, "rebase") {
		t.Errorf("repair prompt does not mention rebasing:\n%s", prompt)
	}
	// After repair the implementer resubmits; the approved verdict stands and
	// finalization completes without re-review.
	delete(h.worktrees.mergeErr, branch)
	status := bdd.StatusAwaitingReview
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Status: &status, Actor: "claude"}); err != nil {
		t.Fatalf("resubmit after repair: %v", err)
	}
	h.git.ahead[branch] = 1
	h.pass()
	if got := h.card(impl.ID).Status; got != bdd.StatusClosed {
		t.Fatalf("impl status after repair = %s, want closed", got)
	}
}

// --- Recovery table ---

func TestAwaitingReviewKillsImplementerWindow(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Submitted work"))
	winID := h.tmux.addWindow("[programmer] " + impl.ID + " Submitted work")

	h.pass()

	h.tmux.mu.Lock()
	_, stillThere := h.tmux.windows[winID]
	h.tmux.mu.Unlock()
	if stillThere {
		t.Fatal("implementer window still alive while card is awaiting_review")
	}
}

// TestWindowForCardIgnoresIDMentionedInAnotherCardsWindowName is a regression
// test for orcha-ufuft6: a review window's name embeds the implementation's
// card ID as plain text ("Review <implID>: ..." condensed by
// shortDescription), which used to make windowForCard resolve the reviewer's
// window as the implementation's. The explicit CardID binding must win, and
// a window explicitly bound to one card must never resolve for another card
// even when its name contains that other card's ID as a standalone field.
func TestWindowForCardIgnoresIDMentionedInAnotherCardsWindowName(t *testing.T) {
	t.Parallel()

	windows := []tmux.Window{
		{ID: "@1", Name: "[qa] orcha-review1 Review orcha-impl1 fix", CardID: "orcha-review1"},
	}

	if got := windowForCard(windows, "orcha-impl1"); got != "" {
		t.Fatalf("windowForCard(impl) = %q, want \"\" (must not hijack the reviewer's window)", got)
	}
	if got := windowForCard(windows, "orcha-review1"); got != "@1" {
		t.Fatalf("windowForCard(review) = %q, want @1", got)
	}
}

// TestWindowForCardFallsBackToNameForUntaggedWindows covers the migration
// path: windows created before the CardID binding existed (CardID == "")
// still resolve by name-matching a standalone field.
func TestWindowForCardFallsBackToNameForUntaggedWindows(t *testing.T) {
	t.Parallel()

	windows := []tmux.Window{
		{ID: "@1", Name: "[programmer] orcha-legacy do the thing"},
	}

	if got := windowForCard(windows, "orcha-legacy"); got != "@1" {
		t.Fatalf("windowForCard() = %q, want @1", got)
	}
}

func TestAbandonedInProgressReleased(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Abandoned work")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "claude"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	// No window, no worktree recorded → release.
	h.d.Pause() // keep fillSlots from instantly re-dispatching
	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusOpen {
		t.Fatalf("status = %s, want open after release", c.Status)
	}
	if c.Assignee != "" {
		t.Fatalf("assignee = %q, want cleared", c.Assignee)
	}
	if c.StartedAt != nil {
		t.Fatal("started_at not cleared by release")
	}
}

func TestInProgressWithWIPRespawnsInWorktree(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Interrupted work")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "claude"); err != nil {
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
		t.Fatalf("status = %s, want in_progress retained", c.Status)
	}
	if _, ok := h.tmux.windowNamed(impl.ID); !ok {
		t.Fatal("no respawned window for in-progress card with WIP")
	}
	if got := h.tmux.cwds[impl.ID]; got != lease.Path {
		t.Fatalf("respawn cwd = %q, want %q", got, lease.Path)
	}
	if prompt := h.tmux.kickoffs[impl.ID]; !strings.Contains(prompt, "resuming") {
		t.Errorf("respawn prompt does not mention resuming:\n%s", prompt)
	}
}

func TestInProgressReviewWithoutWindowReleased(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Reviewed work"))
	h.d.Pause() // keep the daemon from dispatching the review itself
	h.pass()    // create review card
	reviews := h.reviewCardsFor(impl.ID)
	if _, err := h.store.ClaimCard(h.ctx, reviews[0].ID, "codex"); err != nil {
		t.Fatalf("ClaimCard review: %v", err)
	}
	h.pass()

	rc := h.card(reviews[0].ID)
	if rc.Status != bdd.StatusOpen || rc.Assignee != "" {
		t.Fatalf("review = %s/%q, want open/unassigned after release", rc.Status, rc.Assignee)
	}
}

func TestClosedCardWorktreeSweptWhenClean(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Done work")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "claude"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	if _, err := h.store.CloseCard(h.ctx, impl.ID, "test", ""); err != nil {
		t.Fatalf("CloseCard: %v", err)
	}

	h.pass()

	if got := h.card(impl.ID).Worktree; got != "" {
		t.Fatalf("worktree field = %q, want cleared after sweep", got)
	}
	if len(h.worktrees.cleaned) != 1 {
		t.Fatalf("cleaned = %v, want one sweep", h.worktrees.cleaned)
	}
}

func TestClosedCardDirtyWorktreeNeverDeleted(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Done but dirty")
	if _, err := h.store.ClaimCard(h.ctx, impl.ID, "claude"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	lease := h.worktrees.leaseFor(gitworktree.Spec{Role: "programmer", IssueID: impl.ID, Title: impl.Title})
	if err := os.MkdirAll(lease.Path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, bdd.UpdateCard{Worktree: &lease.Path}); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
	if _, err := h.store.CloseCard(h.ctx, impl.ID, "test", ""); err != nil {
		t.Fatalf("CloseCard: %v", err)
	}
	h.git.dirty[lease.Path] = true

	h.pass()

	if len(h.worktrees.cleaned) != 0 {
		t.Fatalf("dirty worktree was deleted: %v", h.worktrees.cleaned)
	}
	if got := h.card(impl.ID).Worktree; got != lease.Path {
		t.Fatalf("worktree field = %q, want retained %q", got, lease.Path)
	}
}

func TestStaleWindowForOpenCardKilled(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Fresh work")
	winID := h.tmux.addWindow("[programmer] " + impl.ID + " stale leftover")
	h.d.Pause()

	h.pass()

	h.tmux.mu.Lock()
	_, alive := h.tmux.windows[winID]
	h.tmux.mu.Unlock()
	if alive {
		t.Fatal("stale window for open card survived reconciliation")
	}
	if got := h.card(impl.ID).Status; got != bdd.StatusOpen {
		t.Fatalf("status = %s, want open untouched", got)
	}
}

// TestPruneWorkersFinalizesVanishedWorkerCapture is a regression test for
// orcha-hbykd6: a worker capture row must not leak when its tmux window
// disappears without going through killWindow (a crash, an out-of-band tmux
// kill, or an ingest retry cycle churning through windows).
func TestPruneWorkersFinalizesVanishedWorkerCapture(t *testing.T) {
	t.Parallel()
	convDir := t.TempDir()
	convStore, err := conversation.Open(convDir)
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	defer convStore.Close()

	h := newHarness(t, func(cfg *Config) {
		cfg.ConversationStore = convStore
	})

	impl := h.newImpl("Vanishing work")
	if _, err := convStore.GetOrCreateConversation(h.ctx, impl.ID, impl.Title, ""); err != nil {
		t.Fatalf("GetOrCreateConversation() error = %v", err)
	}
	logfile := filepath.Join(convDir, "vanished.log")
	if err := os.WriteFile(logfile, []byte("trailing output\n"), 0o644); err != nil {
		t.Fatalf("write logfile: %v", err)
	}
	if err := convStore.RegisterCapture(h.ctx, "@vanished", impl.ID, logfile); err != nil {
		t.Fatalf("RegisterCapture() error = %v", err)
	}

	h.d.mu.Lock()
	h.d.workers[impl.ID] = &worker{cardID: impl.ID, window: "@vanished"}
	h.d.mu.Unlock()

	// The window is never added to h.tmux, so ListWindows reports it as
	// gone; pruneWorkers must finalize its capture before forgetting it.
	h.pass()

	if _, err := convStore.GetCapture(h.ctx, "@vanished"); err == nil {
		t.Fatal("vanished worker capture should have been finalized and removed")
	}
	conv, err := convStore.GetConversation(h.ctx, impl.ID)
	if err != nil {
		t.Fatalf("GetConversation() error = %v", err)
	}
	if conv.RawHistory == "" {
		t.Fatal("expected trailing output to be drained before the capture row was removed")
	}
}

func TestHumanLabelBlocksAutomation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Parked work")
	if _, err := h.store.HumanCard(h.ctx, impl.ID, "test", "needs a decision"); err != nil {
		t.Fatalf("HumanCard: %v", err)
	}

	h.pass()

	c := h.card(impl.ID)
	if c.Status != bdd.StatusOpen || c.Assignee != "" {
		t.Fatalf("human-labeled card touched: %s/%q", c.Status, c.Assignee)
	}
	if h.tmux.windowCount() != 0 {
		t.Fatal("window spawned for human-labeled card")
	}
}

// --- Concurrency and queue order ---

func TestMaxActiveCapsLiveWindows(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.MaxActive = 1 })
	h.newImpl("First")
	h.newImpl("Second")

	h.pass()

	if got := h.tmux.windowCount(); got != 1 {
		t.Fatalf("windows = %d, want 1 (MaxActive)", got)
	}
	if got := h.d.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount = %d, want 1", got)
	}
}

func TestQueueOrderTiers(t *testing.T) {
	t.Parallel()
	now := time.Now()
	refs := []trackerstore.IssueRef{
		{ID: "d-rest", IssueType: "task", Priority: 2, CreatedAt: now},
		{ID: "c-bug", IssueType: "bug", Priority: 2, CreatedAt: now},
		{ID: "b-p0", IssueType: "task", Priority: 0, CreatedAt: now},
		{ID: "a-review", IssueType: "task", Priority: 1, CreatedAt: now, Labels: []string{"review-of:x"}},
		{ID: "e-old-rest", IssueType: "task", Priority: 2, CreatedAt: now.Add(-time.Hour)},
	}
	Sort(refs)
	got := make([]string, len(refs))
	for i, r := range refs {
		got[i] = r.ID
	}
	want := []string{"a-review", "b-p0", "c-bug", "e-old-rest", "d-rest"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Sort order = %v, want %v", got, want)
		}
	}
}

func TestReviewRoundDerivation(t *testing.T) {
	t.Parallel()
	events := []bdd.Event{
		{Action: "create", Payload: `{}`},
		{Action: "update", Payload: `{"add_labels":["review-changes-needed"]}`},
		{Action: "update", Payload: `{"remove_labels":["review-changes-needed"]}`},
		{Action: "update", Payload: `{"add_labels":["review-changes-needed"]}`},
		{Action: "update", Payload: `{"add_labels":["review-approved"]}`},
	}
	if got := reviewRound(events); got != 3 {
		t.Fatalf("reviewRound = %d, want 3 (1 + two changes-needed additions)", got)
	}
}

func TestMaxRoundsOverrideOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		labels []string
		want   int
		wantOK bool
	}{
		{"absent", []string{"role:programmer"}, 0, false},
		{"raises", []string{"override-max-rounds:20"}, 20, true},
		{"lowers", []string{"override-max-rounds:1"}, 1, true},
		{"equals-form-not-accepted", []string{"override-max-rounds=20"}, 0, false},
		{"non-numeric", []string{"override-max-rounds:abc"}, 0, false},
		{"zero", []string{"override-max-rounds:0"}, 0, false},
		{"negative", []string{"override-max-rounds:-3"}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := bdd.Card{Labels: tt.labels}
			got, ok := maxRoundsOverrideOf(c)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("maxRoundsOverrideOf(%v) = (%d, %v), want (%d, %v)", tt.labels, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// --- Label-filtered dispatch (orcha-ikhz3 round 1) ---

// Regression for the review-dispatch deadlock: with dispatch.issue-labels
// set, daemon-created review cards used to be invisible to the label-filtered
// ready query, stranding the implementation in awaiting_review forever.
func TestLabelFilteredDispatchDoesNotStrandReviews(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.IssueLabels = []string{"pilot"} })
	impl := h.newImpl("Filtered feature", "role:programmer", "runtime:claude", "pilot")
	h.submitImpl(impl)
	h.git.ahead["programmer/"+impl.ID+"/task"] = 1

	h.pass() // creates the review card
	reviews := h.reviewCardsFor(impl.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want 1", len(reviews))
	}
	if !hasLabel(reviews[0].Labels, "pilot") {
		t.Errorf("review labels %v missing mirrored filter label pilot", reviews[0].Labels)
	}

	h.pass() // must dispatch the review despite the label filter
	rc := h.card(reviews[0].ID)
	if rc.Status != bdd.StatusInProgress || rc.Assignee == "" {
		t.Fatalf("review = %s/%q, want in_progress/claimed; label filter stranded the review", rc.Status, rc.Assignee)
	}

	// Drive to approval to prove the full cycle completes under the filter.
	if _, err := h.store.AddLabel(h.ctx, rc.ID, verdictApprovedLabel); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	h.pass() // consume verdict
	h.pass() // finalize
	if got := h.card(impl.ID).Status; got != bdd.StatusClosed {
		t.Fatalf("impl status = %s, want closed", got)
	}
}

// A review created while reconciling an awaiting implementation is eligible
// for the slot freed by that implementation in the very same pass. It must
// therefore run ahead of a ready implementation under the documented queue
// order.
func TestFreshReviewDispatchesBeforeReadyImplementation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.MaxActive = 1 })
	awaiting := h.submitImpl(h.newImpl("Submitted work"))
	ready := h.newImpl("Ready work")

	h.pass()

	reviews := h.reviewCardsFor(awaiting.ID)
	if len(reviews) != 1 {
		t.Fatalf("review cards = %d, want 1", len(reviews))
	}
	rc := h.card(reviews[0].ID)
	if rc.Status != bdd.StatusInProgress || rc.Assignee == "" {
		t.Fatalf("fresh review = %s/%q, want in_progress/claimed", rc.Status, rc.Assignee)
	}
	if got := h.card(ready.ID); got.Status != bdd.StatusOpen || got.Assignee != "" {
		t.Fatalf("ready implementation = %s/%q, want open/unclaimed", got.Status, got.Assignee)
	}
}

// A review card that lacks the current filter labels (created before the
// filter changed, or by an older daemon) must still dispatch: review dispatch
// does not depend on the ready-view filter at all.
func TestReviewWithoutFilterLabelsStillDispatches(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.IssueLabels = []string{"pilot"} })
	impl := h.newImpl("Drifted feature", "role:programmer", "runtime:claude", "pilot")
	h.submitImpl(impl)
	if _, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
		Title:     "Review " + impl.ID + ": drifted feature",
		Type:      bdd.CardTypeTask,
		Labels:    []string{"review-of:" + impl.ID, "role:qa", "runtime:codex"}, // no pilot
		CreatedBy: "test",
	}); err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	h.pass()

	rc := h.card(h.reviewCardsFor(impl.ID)[0].ID)
	if rc.Status != bdd.StatusInProgress || rc.Assignee == "" {
		t.Fatalf("review = %s/%q, want in_progress/claimed despite missing filter labels", rc.Status, rc.Assignee)
	}
}

// The filter must keep gating implementation dispatch, and the stale-window
// rule must cover open cards outside the filter.
func TestFilterStillGatesImplementationsButNotRecovery(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *Config) { cfg.IssueLabels = []string{"pilot"} })
	outside := h.newImpl("Unfiltered work") // role/runtime labels, no pilot
	staleWin := h.tmux.addWindow("[programmer] " + outside.ID + " leftover")

	h.pass()

	c := h.card(outside.ID)
	if c.Status != bdd.StatusOpen || c.Assignee != "" {
		t.Fatalf("card outside filter was dispatched: %s/%q", c.Status, c.Assignee)
	}
	h.tmux.mu.Lock()
	_, alive := h.tmux.windows[staleWin]
	h.tmux.mu.Unlock()
	if alive {
		t.Fatal("stale window for open card outside the filter survived; recovery must not be label-gated")
	}
}

// An implementation parked with the human label must hold its review too: no
// reviewer is spawned while a human decision is pending.
func TestHumanImplHoldsReviewDispatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Contested work"))
	h.d.Pause() // keep the daemon from dispatching the review before the human flag lands
	h.pass()    // create review card
	reviews := h.reviewCardsFor(impl.ID)
	if _, err := h.store.HumanCard(h.ctx, impl.ID, "test", "disputed scope"); err != nil {
		t.Fatalf("HumanCard: %v", err)
	}

	h.d.Resume()
	h.pass()

	rc := h.card(reviews[0].ID)
	if rc.Status != bdd.StatusOpen || rc.Assignee != "" {
		t.Fatalf("review of human-flagged impl was dispatched: %s/%q", rc.Status, rc.Assignee)
	}
}

// A parent edge wired onto a review card still gates its dispatch, exactly as
// bdd's readiness predicate would have.
func TestOpenReviewWithUnfinishedParentNotDispatched(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.submitImpl(h.newImpl("Gated review work"))
	blocker := h.newImpl("Blocking prerequisite")
	if _, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
		Title:     "Review " + impl.ID + ": gated",
		Type:      bdd.CardTypeTask,
		Labels:    []string{"review-of:" + impl.ID, "role:qa", "runtime:codex"},
		Parents:   []string{blocker.ID},
		CreatedBy: "test",
	}); err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	h.d.Pause() // keep the blocker card itself from being dispatched
	h.pass()
	h.d.Resume()
	h.pass()

	// Only the blocker may have been dispatched; the review must stay open.
	rc := h.card(h.reviewCardsFor(impl.ID)[0].ID)
	if rc.Status != bdd.StatusOpen || rc.Assignee != "" {
		t.Fatalf("review with unfinished parent was dispatched: %s/%q", rc.Status, rc.Assignee)
	}
}

// A review card must never be picked up through the label-filtered ready
// view and given an implementer kickoff (which would tell it to "submit" via
// `bdd update --status awaiting_review`, the same path that produced the
// meta-review chain in bd orcha-00lpi). Reviews are only ever dispatched
// through the daemon's own acts.reviews collection built while walking
// awaiting_review implementations.
func TestReviewCardInReadyViewNeverGetsImplementerKickoff(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	impl := h.newImpl("Untouched implementation") // stays open; never awaiting_review
	if _, err := h.store.CreateCard(h.ctx, bdd.CreateCard{
		Title:     "Review " + impl.ID + ": stray",
		Type:      bdd.CardTypeTask,
		Labels:    []string{"review-of:" + impl.ID, "role:qa", "runtime:codex"},
		CreatedBy: "test",
	}); err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	h.pass()

	rc := h.card(h.reviewCardsFor(impl.ID)[0].ID)
	if rc.Status != bdd.StatusOpen || rc.Assignee != "" {
		t.Fatalf("stray review card was dispatched as an implementation: %s/%q", rc.Status, rc.Assignee)
	}
	if _, ok := h.tmux.kickoffs[rc.ID]; ok {
		t.Fatal("stray review card received a kickoff prompt")
	}
}

func TestMirrorableFilterLabels(t *testing.T) {
	t.Parallel()
	got := mirrorableFilterLabels(
		[]string{"pilot", " ", "role:qa", "runtime:claude", "review-of:x", "review-approved", "review-changes-needed", "human", "orcha-selftest", "override:codex", " Override:claude ", "pilot", "extra"},
		[]string{"review-of:i", "role:qa", "runtime:codex"},
	)
	want := []string{"pilot", "extra"}
	if len(got) != len(want) {
		t.Fatalf("mirrorableFilterLabels = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mirrorableFilterLabels = %v, want %v", got, want)
		}
	}
}

func TestNoAssignmentsFileWritten(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.newImpl("Any work")
	h.pass()

	if _, err := os.Stat(filepath.Join(h.d.cfg.ProjectDir, ".orcha", "active-assignments.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("active-assignments.json exists (err=%v); 2.0 must not write it", err)
	}
}
