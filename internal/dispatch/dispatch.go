// Package dispatch implements the Orcha 2.0 reconciliation loop described in
// docs/WORKFLOW.md: one periodic pass reads bdd state (the only durable
// store), inspects tmux windows and git worktrees, performs idempotent
// recovery actions, and fills free concurrency slots in dispatch-priority
// order. The daemon owns claims, review cards, merges, and closes; agents
// only work and submit via `bdd update --status awaiting_review`.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/gitworktree"
	"orcha/internal/roles"
	"orcha/internal/tmux"

	"github.com/apogeedev/bdd"
)

const (
	// DefaultMaxActive is the global live-worker-window cap when config does
	// not specify one. Reviewers and implementers share the cap.
	DefaultMaxActive = 1

	// DefaultInterval is the period between reconciliation passes.
	DefaultInterval = 15 * time.Second

	// DefaultReadyTimeout is how long a fresh worker window may take to show
	// an interactive prompt before the launch is abandoned.
	DefaultReadyTimeout = 5 * time.Second

	// DefaultReadyPollInterval controls how often the dispatcher probes tmux
	// while waiting for a fresh worker window to become interactive.
	DefaultReadyPollInterval = 250 * time.Millisecond

	// DefaultStuckThreshold is how long a worker pane must be unchanged
	// before the window is recycled as abandoned.
	DefaultStuckThreshold = 10 * time.Minute

	// DefaultMaxReviewRounds caps review iterations; a changes-needed verdict
	// that would start a later round escalates to a human instead.
	DefaultMaxReviewRounds = 10

	// DefaultMaxOpFailures is how many consecutive failures of one concrete
	// operation (spawn, worktree, finalize) on one card are tolerated before
	// the card is escalated with HumanCard.
	DefaultMaxOpFailures = 3

	defaultReadyCaptureLines = 40
)

// Store is the bdd-backed tracker surface the dispatcher drives. It is
// implemented by *trackerstore.Store; every durable lifecycle mutation goes
// through it and bdd sentinel errors (bdd.ErrClaimed, ...) propagate
// unchanged for atomicity checks.
type Store interface {
	GetCard(ctx context.Context, id string) (*bdd.Card, error)
	ReadyCards(ctx context.Context, labels []string, limit int) ([]bdd.Card, error)
	ListByStatus(ctx context.Context, statuses ...bdd.Status) ([]bdd.Card, error)
	ListCards(ctx context.Context, opts bdd.ListOptions) ([]bdd.Card, error)
	Events(ctx context.Context, cardID string) ([]bdd.Event, error)
	CreateCard(ctx context.Context, in bdd.CreateCard) (*bdd.Card, error)
	UpdateCard(ctx context.Context, id string, in bdd.UpdateCard) (*bdd.Card, error)
	ClaimCard(ctx context.Context, id, actor string) (*bdd.Card, error)
	ReleaseCard(ctx context.Context, id, actor, reason string) (*bdd.Card, error)
	ReopenCard(ctx context.Context, id, actor string) (*bdd.Card, error)
	CloseCard(ctx context.Context, id, actor, reason string) (*bdd.Card, error)
	HumanCard(ctx context.Context, id, actor, reason string) (*bdd.Card, error)
	AddLabel(ctx context.Context, id, label string) (*bdd.Card, error)
	RemoveLabel(ctx context.Context, id, label string) (*bdd.Card, error)
	AddNote(ctx context.Context, cardID, body string) (*bdd.Note, error)
}

// Classifier picks a role and agent for a card that lacks role:/runtime:
// labels. It is the fallback only; labeled cards never reach it.
type Classifier interface {
	Classify(ctx context.Context, title, description string, available []roles.Role) (string, error)
}

// RoleDiscoverer returns the available roles for this project (from bdd
// role/<name> runes).
type RoleDiscoverer interface {
	Discover(ctx context.Context) ([]roles.Role, error)
}

// TmuxClient is the subset of tmux functionality the dispatcher needs.
type TmuxClient interface {
	SpawnAgent(ctx context.Context, session string, runtimeName agentruntime.Name, kickoffPrompt, role, cardID, bdTitle, bdDescription, shortDesc, cwd string, claudePermMode agentruntime.ClaudePermissionMode, codexPermMode agentruntime.CodexPermissionMode, launchOpts ...agentruntime.LaunchOptions) (string, error)
	ListWindows(ctx context.Context, session string) ([]tmux.Window, error)
	InspectWindow(ctx context.Context, session, window string, lastN int) (tmux.WindowState, error)
	CapturePane(ctx context.Context, session, window string, lastN int) (string, error)
	CapturePaneStyled(ctx context.Context, session, window string, lastN int) (string, error)
	SendPrompt(ctx context.Context, session, window, prompt string) error
	SendPromptVerified(ctx context.Context, session, window, prompt string, verify func(context.Context) (bool, error)) error
	KillWindow(ctx context.Context, session, window string) error
	InterruptWindowInstance(ctx context.Context, win tmux.Window, key string) error
	CloseWindowInstance(ctx context.Context, win tmux.Window) error
	StopPipePane(ctx context.Context, session, window string) error
	// SendKey sends one named tmux key (e.g. "Escape"), not literal text.
	SendKey(ctx context.Context, session, window, key string) error
}

// WorktreeManager allocates and reclaims per-card git worktrees.
type WorktreeManager interface {
	Acquire(ctx context.Context, spec gitworktree.Spec) (gitworktree.Lease, error)
	MergeBack(ctx context.Context, lease gitworktree.Lease) error
	Cleanup(ctx context.Context, lease gitworktree.Lease) error
	Release(lease gitworktree.Lease)
}

// Config captures the runtime wiring the dispatcher needs.
type Config struct {
	Session      string
	ProjectDir   string
	WorktreeRoot string

	// WorkspaceDir is the directory containing .bdd/bdd.sqlite, exported as
	// BDD_WORKSPACE in every spawned agent window's environment so agents
	// running in a dispatch worktree (outside the project directory tree)
	// can still resolve the workspace. Empty defaults to ProjectDir.
	WorkspaceDir string

	// MaxActive caps live worker windows (implementers + reviewers).
	MaxActive int
	// Interval is the reconciliation period.
	Interval time.Duration

	ReadyTimeout      time.Duration
	ReadyPollInterval time.Duration
	StuckThreshold    time.Duration

	MaxReviewRounds int
	MaxOpFailures   int

	// IssueLabels AND-filter the ready queue (bdd label filters).
	IssueLabels []string

	Registry *agentcfg.Registry
	// Usage drives fallback agents for fresh launches; nil disables fallback.
	Usage UsageSource
	// FallbackThreshold is the usage percentage at or above which an agent
	// with a fallback is replaced by it.
	FallbackThreshold int
	ConversationStore *conversation.Store

	// RuntimeErrors supplies the structured runtime-error events used for
	// OpenCode provider-failure recovery. Defaults to ConversationStore.
	RuntimeErrors RuntimeErrorStore

	// UsageLimits reports the usage-limit failure a card's conversation is
	// stopped on; it drives the Claude quota wait. Defaults to
	// ConversationStore.
	UsageLimits UsageLimitStore

	// TurnFinishEvents supplies the turn_finish events used to detect a
	// normal-stop-on-an-incomplete-card shape for OpenCode continuation.
	// Defaults to ConversationStore.
	TurnFinishEvents TurnFinishStore
	// OpencodeSessions resolves and transfers OpenCode session captures for
	// continuation. Defaults to ConversationStore.
	OpencodeSessions OpencodeSessionStore

	// ReviewerRoles maps an implementation role to the role that reviews it.
	// Roles missing from the map fall back to defaultReviewerRoles.
	ReviewerRoles map[string]string

	Now    func() time.Time
	GitRun func(ctx context.Context, dir string, args ...string) (string, error)

	// SendVerifiedPrompts enables JSONL-verified prompt delivery for claude
	// and codex windows. Disabled in tests that use fake tmux clients.
	SendVerifiedPrompts bool

	// OpencodeCorrelationID supplies the opaque ID used as the OpenCode session title. Session creation/binding belongs to the OpenCode integration;
	// the dispatcher only passes its result through to the launcher.
	OpencodeCorrelationID func(card bdd.Card) string
	// OpencodeReadinessVerifier confirms the launched OpenCode window recorded
	// its kickoff user turn. Until it succeeds, a live process is still
	// bootstrapping rather than ready.
	OpencodeReadinessVerifier agentruntime.OpencodeReadinessVerifier
}

// defaultReviewerRoles is the built-in implementation-role → reviewer-role
// mapping: programmer work is reviewed by qa, everything else by a
// programmer.
var defaultReviewerRoles = map[string]string{
	"programmer": "qa",
	"qa":         "programmer",
	"it":         "programmer",
	"director":   "programmer",
}

type workerKind int

const (
	workerImplementer workerKind = iota
	workerReviewer
)

// worker is the in-memory projection of one live (or spawning) agent window.
// It is disposable: after a daemon restart the map is rebuilt from tmux and
// bdd state on the first reconciliation pass.
type worker struct {
	cardID          string
	window          string // tmux window ID (@N)
	role            string
	agent           *agentcfg.Agent
	kind            workerKind
	spawning        bool // bootstrap goroutine still delivering the kickoff
	cancelBootstrap context.CancelCauseFunc

	lastPane       string
	lastPaneChange time.Time
	parked         bool
	parkedPane     *string // last successful parked capture, if any

	// Claude quota wait (see quota_wait.go). quotaWaiting is true while the
	// worker is in a noted wait; quotaNotedSeq is the usage-limit Seq the
	// wait note was written for (0 when only the menu was seen).
	// quotaContinueSentFor is the Seq the "go on" continuation was sent for,
	// so one limit is never continued twice.
	quotaWaiting         bool
	quotaNotedSeq        int64
	quotaContinueSentFor int64
}

// resumeKind identifies why an implementation re-enters in_progress.
type resumeKind int

const (
	// resumeChanges: a changes-needed verdict sends the implementer back into
	// its worktree.
	resumeChanges resumeKind = iota
	// resumeRepair: an approved branch no longer fast-forwards and must be
	// rebased onto the local primary branch.
	resumeRepair
	// resumeRespawn: an in_progress card lost its window but its worktree
	// still holds recoverable work.
	resumeRespawn
	// resumeContinue: an in_progress OpenCode card's window is gone after a
	// normal-stop turn finish, but its OpenCode session is still resolvable.
	// A fresh window continues the SAME session rather than starting over.
	resumeContinue
	// resumeReset restarts an operator-reset implementation in its existing worktree.
	resumeReset
)

// resumeItem is derived fresh on every reconciliation pass; there is no
// persistent resume sub-state.
type resumeItem struct {
	card     bdd.Card
	reviewID string
	kind     resumeKind

	// opencode continuation fields, set only when kind == resumeContinue.
	opencodeSessionID     string
	opencodeCorrelationID string
	opencodeOldWindowID   string
	opencodeAttempt       int
	opencodeReason        string
	// opencodeSourceID is the source ID of the triggering turn_finish event.
	// commitOpencodeContinue durably marks it launched once the continuation
	// window actually spawns, so a later pass (or a restart) can tell this
	// event's continuation apart from one still owed.
	opencodeSourceID string
}

// opencodeContinueOutcome is tryContinueOpencode's verdict for one card.
type opencodeContinueOutcome int

const (
	// opencodeContinueSkip: the normal-stop-continuation shape does not
	// apply to this card at all (wrong agent family, an unhandled runtime
	// error takes precedence, or no resolvable session/events). The caller
	// may fall through to releaseAbandoned.
	opencodeContinueSkip opencodeContinueOutcome = iota
	// opencodeContinuePending: the shape applies but this pass is not the
	// one to act - the cooldown from an earlier continuation hasn't elapsed,
	// or the triggering event was durably claimed by another caller. The
	// card is still recoverable and must NOT be released.
	opencodeContinuePending
	// opencodeContinueReady: a resumeContinue item is populated and ready to
	// act on now.
	opencodeContinueReady
)

// passActions collects the dispatchable work one reconciliation pass derives
// from durable state: implementation resumes and open review cards. Review
// cards are dispatched from here — not from the label-filtered ready queue —
// so a dispatch.issue-labels filter on implementation cards can never strand
// a daemon-created review (the review of a filtered implementation must
// dispatch even when it lacks the filter labels, e.g. after the operator
// changes the filter between daemon runs).
type passActions struct {
	resumes      []resumeItem
	reviews      []bdd.Card
	resetReviews []bdd.Card
}

// RuntimeErrorStore exposes the structured runtime-error events the OpenCode
// recovery path classifies, plus the exactly-once claim that keeps one source
// error from being acted on twice (concurrent passes, or a daemon restart
// replaying history it already handled).
type RuntimeErrorStore interface {
	UnhandledRuntimeErrors(ctx context.Context, cardID string) ([]conversation.Message, error)
	ClaimRuntimeError(ctx context.Context, cardID, sourceID string, at time.Time) (bool, error)
}

// UsageLimitStore reports the usage-limit failure a card's conversation is
// stopped on, or nil once a later user turn has moved past it.
type UsageLimitStore interface {
	ActiveUsageLimit(ctx context.Context, cardID string) (*conversation.UsageLimit, error)
}

// TurnFinishStore exposes the generic unhandled-event claim API scoped to
// turn_finish events (conversation.RoleTurnFinish), with the same
// exactly-once claim semantics as RuntimeErrorStore. LatestEventByRole
// additionally exposes claimed rows so a claimed-but-not-yet-acted-on event
// can be durably recovered after a process restart, when it is the newest
// row and no longer appears in UnhandledEventsByRole.
//
// MarkOpencodeContinueLaunched/OpencodeContinueLaunched record and query a
// second, distinct fact about a claimed turn_finish event: not merely that
// it was claimed (ClaimHandledEvent — "do not rescan"), but that a
// continuation was actually launched off it. The claim on the newest event
// never clears, so without this a restart, or a later pass with no fresh
// turn_finish row, cannot tell a claimed-but-still-owed continuation apart
// from one that already launched.
type TurnFinishStore interface {
	UnhandledEventsByRole(ctx context.Context, cardID, role string) ([]conversation.Message, error)
	ClaimHandledEvent(ctx context.Context, cardID, sourceID string, at time.Time) (bool, error)
	LatestEventByRole(ctx context.Context, cardID, role string) (conversation.Message, bool, bool, error)
	MarkOpencodeContinueLaunched(ctx context.Context, cardID, sourceID string, at time.Time) error
	OpencodeContinueLaunched(ctx context.Context, cardID, sourceID string) (bool, error)
}

// OpencodeSessionStore resolves and transfers OpenCode session captures so a
// continuation window can be bound to the SAME session and ingest cursor as
// the window it replaces.
type OpencodeSessionStore interface {
	LatestResolvedOpencodeCapture(ctx context.Context, cardID string) (conversation.OpencodeResolvedCapture, bool, error)
	TransferOpencodeCapture(ctx context.Context, oldWindowID, newWindowID string, newBaseline time.Time) error
}

// Dispatcher runs the reconciliation loop.
type Dispatcher struct {
	cfg        Config
	store      Store
	classifier Classifier
	discoverer RoleDiscoverer
	tmux       TmuxClient
	worktrees  WorktreeManager
	logger     *slog.Logger

	mu       sync.Mutex
	workers  map[string]*worker
	backoffs map[agentruntime.Name]time.Time
	// opencodeBackoffs scopes OpenCode provider backoff to a (provider,
	// configured agent) pair instead of the whole runtime: one provider
	// hitting its limit must not stall unrelated OpenCode agents pointed at a
	// different provider. Claude/Codex deliberately keep the runtime-wide
	// backoffs map above — the two models are not unified.
	opencodeBackoffs map[opencodeBackoffKey]time.Time
	// opencodeContinueCooldowns rate-limits OpenCode continuation attempts
	// per card (never per provider or agent, so one looping card cannot hold
	// back other cards). Cleared whenever the card leaves in_progress or
	// takes any other reconciliation path (dirty worktree, respawn, release,
	// awaiting_review), so a card that makes progress starts fresh.
	opencodeContinueCooldowns map[string]*opencodeContinueCooldown
	// opFailures counts consecutive failures per "<cardID>/<op>" so repeated
	// concrete-operation failures escalate with HumanCard.
	opFailures map[string]int
	// watchdogRecycles tracks idle recycles at the same worktree HEAD for
	// each implementation card, across replacement windows.
	watchdogRecycles map[string]watchdogRecycleCount
	// exitExcused marks cards whose current window the daemon recycled for a
	// provider failure that has its own backoff or escalation, so the release
	// that follows does not count toward the worker-exit cap.
	exitExcused map[string]bool

	reconcileMu sync.Mutex
	resets      map[string]agentReset // protected by reconcileMu
	paused      atomic.Bool
	spawns      sync.WaitGroup

	now    func() time.Time
	gitRun gitRunner
}

// New constructs a Dispatcher.
func New(cfg Config, store Store, classifier Classifier, discoverer RoleDiscoverer, tmuxClient TmuxClient, worktreeManager WorktreeManager, logger *slog.Logger) (*Dispatcher, error) {
	if strings.TrimSpace(cfg.Session) == "" {
		return nil, errors.New("dispatch: session is required")
	}
	if strings.TrimSpace(cfg.ProjectDir) == "" {
		return nil, errors.New("dispatch: project dir is required")
	}
	if strings.TrimSpace(cfg.WorkspaceDir) == "" {
		cfg.WorkspaceDir = cfg.ProjectDir
	}
	if store == nil {
		return nil, errors.New("dispatch: store is required")
	}
	if classifier == nil {
		return nil, errors.New("dispatch: classifier is required")
	}
	if discoverer == nil {
		return nil, errors.New("dispatch: role discoverer is required")
	}
	if tmuxClient == nil {
		return nil, errors.New("dispatch: tmux client is required")
	}
	if cfg.Registry == nil {
		return nil, errors.New("dispatch: agent registry is required")
	}
	if worktreeManager == nil {
		opts := []gitworktree.Option(nil)
		if strings.TrimSpace(cfg.WorktreeRoot) != "" {
			opts = append(opts, gitworktree.WithRootDir(cfg.WorktreeRoot))
		}
		manager, err := gitworktree.New(cfg.ProjectDir, opts...)
		if err != nil {
			return nil, fmt.Errorf("dispatch: worktree manager: %w", err)
		}
		worktreeManager = manager
	}

	if cfg.MaxActive <= 0 {
		cfg.MaxActive = DefaultMaxActive
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.ReadyPollInterval <= 0 {
		cfg.ReadyPollInterval = DefaultReadyPollInterval
	}
	if cfg.StuckThreshold <= 0 {
		cfg.StuckThreshold = DefaultStuckThreshold
	}
	if cfg.MaxReviewRounds <= 0 {
		cfg.MaxReviewRounds = DefaultMaxReviewRounds
	}
	if cfg.MaxOpFailures <= 0 {
		cfg.MaxOpFailures = DefaultMaxOpFailures
	}
	if cfg.RuntimeErrors == nil && cfg.ConversationStore != nil {
		cfg.RuntimeErrors = cfg.ConversationStore
	}
	if cfg.UsageLimits == nil && cfg.ConversationStore != nil {
		cfg.UsageLimits = cfg.ConversationStore
	}
	if cfg.TurnFinishEvents == nil && cfg.ConversationStore != nil {
		cfg.TurnFinishEvents = cfg.ConversationStore
	}
	if cfg.OpencodeSessions == nil && cfg.ConversationStore != nil {
		cfg.OpencodeSessions = cfg.ConversationStore
	}
	if cfg.OpencodeReadinessVerifier == nil && cfg.ConversationStore != nil {
		cfg.OpencodeReadinessVerifier = func(ctx context.Context, windowID, _ string, correlationID, prompt string) (bool, error) {
			return conversation.WaitForOpencodeCaptureUserTurn(ctx, cfg.ConversationStore, windowID, correlationID, prompt, cfg.ReadyPollInterval)
		}
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	now := time.Now
	if cfg.Now != nil {
		now = cfg.Now
	}
	gitRun := gitRunner(defaultGitRun)
	if cfg.GitRun != nil {
		gitRun = cfg.GitRun
	}

	resets, err := loadAgentResets(cfg.ProjectDir)
	if err != nil {
		return nil, err
	}
	return &Dispatcher{
		resets:     resets,
		cfg:        cfg,
		store:      store,
		classifier: classifier,
		discoverer: discoverer,
		tmux:       tmuxClient,
		worktrees:  worktreeManager,
		logger:     logger,
		workers:    make(map[string]*worker),
		backoffs:   make(map[agentruntime.Name]time.Time),

		opencodeBackoffs:          make(map[opencodeBackoffKey]time.Time),
		opencodeContinueCooldowns: make(map[string]*opencodeContinueCooldown),
		opFailures:                make(map[string]int),
		watchdogRecycles:          make(map[string]watchdogRecycleCount),
		exitExcused:               make(map[string]bool),
		now:                       now,
		gitRun:                    gitRun,
	}, nil
}

// Run executes reconciliation passes until ctx is cancelled. The caller is
// expected to have run one successful startup pass (Reconcile) already.
func (d *Dispatcher) Run(ctx context.Context) error {
	ticker := time.NewTicker(d.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := d.Reconcile(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				d.logger.Error("reconcile.failed", slog.Any("err", err))
			}
		}
	}
}

// WaitForSpawns blocks until in-flight bootstrap goroutines finish or ctx is
// done. Used for graceful shutdown.
func (d *Dispatcher) WaitForSpawns(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		d.spawns.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Pause stops new agent spawns; recovery actions continue.
func (d *Dispatcher) Pause() { d.paused.Store(true) }

// Resume re-enables agent spawns.
func (d *Dispatcher) Resume() { d.paused.Store(false) }

// IsPaused reports whether new spawns are gated.
func (d *Dispatcher) IsPaused() bool { return d.paused.Load() }

// ActiveCount returns the number of live or spawning workers using a slot.
func (d *Dispatcher) ActiveCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	count := 0
	for _, w := range d.workers {
		if !w.parked {
			count++
		}
	}
	return count
}

// Reconcile runs one full pass: read bdd state, reconcile every card per the
// recovery table, then fill free slots in dispatch-priority order. It is safe
// to call concurrently (passes serialize) and every action is idempotent.
func (d *Dispatcher) Reconcile(ctx context.Context) error {
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()

	ready, err := d.store.ReadyCards(ctx, d.cfg.IssueLabels, 0)
	if err != nil {
		return fmt.Errorf("dispatch: list ready cards: %w", err)
	}
	inProgress, err := d.store.ListByStatus(ctx, bdd.StatusInProgress)
	if err != nil {
		return fmt.Errorf("dispatch: list in_progress cards: %w", err)
	}
	awaiting, err := d.store.ListByStatus(ctx, bdd.StatusAwaitingReview)
	if err != nil {
		return fmt.Errorf("dispatch: list awaiting_review cards: %w", err)
	}
	open, err := d.store.ListByStatus(ctx, bdd.StatusOpen)
	if err != nil {
		return fmt.Errorf("dispatch: list open cards: %w", err)
	}
	closed, err := d.store.ListByStatus(ctx, bdd.StatusClosed)
	if err != nil {
		return fmt.Errorf("dispatch: list closed cards: %w", err)
	}
	windows, err := d.tmux.ListWindows(ctx, d.cfg.Session)
	if err != nil {
		return fmt.Errorf("dispatch: list tmux windows: %w", err)
	}

	var acts passActions
	resetting := d.reconcileAgentResets(ctx, windows, &acts)
	for _, c := range inProgress {
		if resetting[c.ID] {
			continue
		}
		review := reviewTargetOf(c) != ""
		if review && verdictOf(c) != "" {
			d.reconcileInProgressReview(ctx, c, windows)
			continue
		}
		if hasLabel(c.Labels, humanLabel) {
			d.clearWatchdogRecycles(c.ID)
			if win := d.findWindow(windows, c.ID); win != "" {
				kind := workerImplementer
				if review {
					kind = workerReviewer
				}
				d.adoptWindow(ctx, c, win, kind)
			}
			continue
		}
		if review {
			d.reconcileInProgressReview(ctx, c, windows)
			continue
		}
		if item, ok := d.reconcileInProgressImpl(ctx, c, windows); ok {
			acts.resumes = append(acts.resumes, item)
		}
	}

	// pruneWorkers runs after the in_progress loop, not before it: that loop
	// (via tryContinueOpencode) is what decides whether a vanished OpenCode
	// window's capture is still owed to a pending continuation. Pruning
	// first would delete the resolved capture row before that decision is
	// made, so LatestResolvedOpencodeCapture would always report not-found
	// and every normal-stop continuation would be misread as abandoned work
	// and released back to the ready queue instead of continued.
	keepCapture := make(map[string]struct{}, len(acts.resumes))
	for _, item := range acts.resumes {
		if item.kind == resumeContinue {
			keepCapture[item.card.ID] = struct{}{}
		}
	}
	d.pruneWorkers(ctx, windows, keepCapture)

	for _, c := range awaiting {
		if reviewTargetOf(c) != "" {
			// A review card must never sit in awaiting_review; agents are
			// contractually barred from it. Flag rather than guess.
			d.escalate(ctx, c.ID, "review card unexpectedly in awaiting_review status")
			continue
		}
		d.reconcileAwaitingReview(ctx, c, windows, &acts)
	}
	for _, c := range closed {
		if strings.TrimSpace(c.Worktree) == "" {
			continue
		}
		d.sweepClosedWorktree(ctx, c)
	}
	// The stale-window rule applies to every open card, not just the
	// label-filtered ready view: a window left behind by a released card must
	// die even when the card no longer matches the dispatch filter.
	d.killStaleOpenWindows(ctx, open, windows)

	d.fillSlots(ctx, acts, ready)
	return nil
}

// pruneWorkers drops in-memory worker entries whose tmux window no longer
// exists so their slots free up. Spawning workers are left alone until their
// bootstrap goroutine settles. A vanished worker's conversation capture is
// finalized before its entry is forgotten, so a window that disappeared
// without going through killWindow does not leak a capture_state row -
// except for a card in keepCapture, whose capture this same pass already
// claimed for an OpenCode continuation (see the resumeContinue item built by
// tryContinueOpencode): startResume still needs that row intact to transfer
// it onto the new window, so cleanup is skipped and the row is left for
// TransferOpencodeCapture, or a later pass, to consume. The worker slot is
// still freed either way.
func (d *Dispatcher) pruneWorkers(ctx context.Context, windows []tmux.Window, keepCapture map[string]struct{}) {
	live := make(map[string]struct{}, len(windows))
	for _, w := range windows {
		live[w.ID] = struct{}{}
	}
	vanished := make(map[string]string) // cardID -> window
	d.mu.Lock()
	for id, w := range d.workers {
		if w.spawning {
			continue
		}
		if _, ok := live[w.window]; !ok {
			vanished[id] = w.window
		}
	}
	d.mu.Unlock()

	for id, window := range vanished {
		if _, keep := keepCapture[id]; !keep {
			d.cleanupConversationCapture(ctx, window)
		}
		d.removeWorker(id)
	}
}

func (d *Dispatcher) getWorker(cardID string) *worker {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.workers[cardID]
}

func (d *Dispatcher) removeWorker(cardID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.workers, cardID)
}

// windowForCard returns the tmux window bound to cardID, or "". The
// authoritative link is the CardID tmux window option SpawnAgent sets at
// creation time. Name matching (a window whose name contains cardID as a
// standalone field) is only a fallback for windows that predate that
// binding, and is never applied to a window that carries a CardID for a
// *different* card: window titles can legitimately embed another card's ID
// (e.g. a review window titled "Review <implID>: ..."), and that text must
// never be mistaken for a binding to the named card.
func windowForCard(windows []tmux.Window, cardID string) string {
	for _, w := range windows {
		if w.CardID == cardID {
			return w.ID
		}
	}
	for _, w := range windows {
		if w.CardID != "" {
			continue
		}
		for _, field := range strings.Fields(w.Name) {
			if field == cardID {
				return w.ID
			}
		}
	}
	return ""
}

// findWindow resolves the live window for a card: the tracked worker's window
// if it still exists, else a deterministic name match.
func (d *Dispatcher) findWindow(windows []tmux.Window, cardID string) string {
	if w := d.getWorker(cardID); w != nil {
		for _, win := range windows {
			if win.ID == w.window {
				return w.window
			}
		}
	}
	return windowForCard(windows, cardID)
}

// killStaleOpenWindows removes windows that name a still-open card: an open
// card must have no worker process. It intentionally scans all open cards
// (unfiltered), so windows orphaned by dispatch-filter changes still die.
func (d *Dispatcher) killStaleOpenWindows(ctx context.Context, open []bdd.Card, windows []tmux.Window) {
	for _, c := range open {
		if w := d.getWorker(c.ID); w != nil && w.spawning {
			continue
		}
		if win := windowForCard(windows, c.ID); win != "" {
			d.logger.Info("recover.stale_window_killed", slog.String("card", c.ID), slog.String("window", win))
			d.killWindow(ctx, win)
			d.removeWorker(c.ID)
		}
	}
}

// killWindow tears down one window including its conversation capture.
func (d *Dispatcher) killWindow(ctx context.Context, window string) bool {
	d.cleanupConversationCapture(ctx, window)
	return d.killWindowKeepingCapture(ctx, window)
}

// killWindowKeepingCapture tears down a tmux window WITHOUT deleting its
// conversation capture row. Use this instead of killWindow when window
// currently holds the sole resolved OpenCode capture for a card — e.g. a
// continuation whose TransferOpencodeCapture succeeded but whose durable
// launched-marker write then failed. The old window's capture row was
// already removed by the transfer, so deleting this one too would strand the
// card with no recoverable session at all. The row survives under window's
// ID and the next pass's LatestResolvedOpencodeCapture picks it up as the
// "old window" to transfer from again.
func (d *Dispatcher) killWindowKeepingCapture(ctx context.Context, window string) bool {
	if err := d.tmux.KillWindow(ctx, d.cfg.Session, window); err != nil && !errors.Is(err, tmux.ErrWindowNotFound) {
		d.logger.Warn("window.kill_failed", slog.String("window", window), slog.Any("err", err))
		return false
	}
	return true
}

func (d *Dispatcher) cleanupConversationCapture(ctx context.Context, window string) {
	if d.cfg.ConversationStore == nil || strings.TrimSpace(window) == "" {
		return
	}
	if err := conversation.FinalizeCapture(
		ctx,
		d.cfg.ConversationStore,
		window,
		conversation.WithReaperLogger(d.logger),
		conversation.WithStopPipeFunc(func(ctx context.Context, windowID string) error {
			return d.tmux.StopPipePane(ctx, d.cfg.Session, windowID)
		}),
	); err != nil {
		d.logger.Warn("conversation.reaper.failed", slog.String("window", window), slog.Any("err", err))
	}
}

// escalate parks a card for a human decision. HumanCard is atomic
// (label + note); the human label then keeps the card out of every automated
// path, including bdd readiness.
func (d *Dispatcher) escalate(ctx context.Context, cardID, reason string) bool {
	d.logger.Warn("card.escalated_human", slog.String("card", cardID), slog.String("reason", reason))
	if _, err := d.store.HumanCard(ctx, cardID, "", reason); err != nil {
		d.logger.Error("card.escalate_failed", slog.String("card", cardID), slog.Any("err", err))
		return false
	}
	d.clearWatchdogRecycles(cardID)
	return true
}

func (d *Dispatcher) clearWatchdogRecycles(cardID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.watchdogRecycles, cardID)
}

// opFailed increments the consecutive-failure count for one concrete
// operation on one card and escalates when the cap is reached. Returns true
// when the card was escalated.
func (d *Dispatcher) opFailed(ctx context.Context, cardID, op string, err error) bool {
	key := cardID + "/" + op
	d.mu.Lock()
	d.opFailures[key]++
	count := d.opFailures[key]
	d.mu.Unlock()
	d.logger.Warn("op.failed",
		slog.String("card", cardID),
		slog.String("op", op),
		slog.Int("count", count),
		slog.Any("err", err),
	)
	if count < d.cfg.MaxOpFailures {
		return false
	}
	d.mu.Lock()
	delete(d.opFailures, key)
	d.mu.Unlock()
	reason := fmt.Sprintf("%s failed %d times, last error: %v", op, count, err)
	if op == "spawn" {
		// tmux errors echo the whole command line, prompt and paths included.
		reason = fmt.Sprintf("spawn failed %d times; see op.failed in the daemon log", count)
	}
	d.escalate(ctx, cardID, reason)
	return true
}

// opSucceeded clears the consecutive-failure count for one operation.
func (d *Dispatcher) opSucceeded(cardID, op string) {
	d.mu.Lock()
	delete(d.opFailures, cardID+"/"+op)
	d.mu.Unlock()
}

// workerExitOp is the opFailures key counting windows that disappeared without
// leaving progress behind. It spans claim/release cycles: a launch that only
// got as far as scheduling bootstrap proves nothing, so a successful spawn
// does not clear it.
const workerExitOp = "worker-exit"

// excuseWorkerExit keeps the next release of cardID out of the worker-exit
// count.
func (d *Dispatcher) excuseWorkerExit(cardID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.exitExcused[cardID] = true
}

// recordWorkerExit counts one worker lost without progress, before its claim
// is released. At MaxOpFailures the card is escalated while still claimed, so
// it never reappears in the ready queue unlabeled. It returns false when that
// escalation could not be recorded: the caller must keep the claim so a later
// pass retries.
//
// The count is in memory, like every opFailures entry. The escalation note is
// deliberately generic: launch errors and pane output can carry prompts and
// local paths, so they stay in the daemon log.
func (d *Dispatcher) recordWorkerExit(ctx context.Context, c bdd.Card) bool {
	key := c.ID + "/" + workerExitOp
	d.mu.Lock()
	if d.exitExcused[c.ID] {
		delete(d.exitExcused, c.ID)
		d.mu.Unlock()
		return true
	}
	d.opFailures[key]++
	count := d.opFailures[key]
	d.mu.Unlock()
	d.logger.Warn("worker.exited_without_progress", slog.String("card", c.ID), slog.Int("count", count))
	if count < d.cfg.MaxOpFailures {
		return true
	}
	reason := fmt.Sprintf("orcha: %d consecutive workers (runtime %s) disappeared without recoverable progress. "+
		"Check that the runtime launches and stays running (daemon log: bootstrap.not_ready, bootstrap.kickoff_failed), "+
		"then remove the %s label to retry.", count, d.windowAgentOf(c).Name, humanLabel)
	if !d.escalate(ctx, c.ID, reason) {
		return false
	}
	d.opSucceeded(c.ID, workerExitOp)
	return true
}

// clearWorkerExits forgets worker-exit evidence once a card shows progress.
func (d *Dispatcher) clearWorkerExits(cardID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.opFailures, cardID+"/"+workerExitOp)
	delete(d.exitExcused, cardID)
}

// agentForRuntime resolves a name to a configured
// agent, falling back to the registry default.
func (d *Dispatcher) agentForRuntime(name string) *agentcfg.Agent {
	if a, ok := d.cfg.Registry.Get(strings.ToLower(strings.TrimSpace(name))); ok {
		return a
	}
	return d.cfg.Registry.Default()
}

// familyRuntime maps an agent family to the runtime the tmux layer launches.
func familyRuntime(family agentcfg.Family) agentruntime.Name {
	switch family {
	case agentcfg.FamilyCodex:
		return agentruntime.Codex
	case agentcfg.FamilyOpencode:
		return agentruntime.Opencode
	default:
		return agentruntime.Claude
	}
}

// launchOptions builds the runtime launch options for a spawned agent
// window, including the BDD_WORKSPACE environment variable every window
// needs so bdd resolves the project workspace regardless of the agent's
// worktree cwd. agent.Envs is a shared map reused across every spawn of
// this agent config, so it is copied rather than mutated in place, and the
// daemon's WorkspaceDir always wins over any BDD_WORKSPACE the agent config
// happens to carry.
func (d *Dispatcher) launchOptions(agent *agentcfg.Agent, correlationIDs ...string) agentruntime.LaunchOptions {
	correlationID := ""
	if len(correlationIDs) > 0 {
		correlationID = correlationIDs[0]
	}
	env := make(map[string]string, len(agent.Envs)+1)
	for k, v := range agent.Envs {
		env[k] = v
	}
	env["BDD_WORKSPACE"] = d.cfg.WorkspaceDir
	opts := agentruntime.LaunchOptions{
		ClaudePermMode:   agent.ClaudePermMode,
		CodexPermMode:    agent.CodexPermMode,
		OpencodePermMode: agent.OpencodePermMode,
		Model:            agent.Model,
		Effort:           agent.Effort,
		CorrelationID:    correlationID,
		Env:              env,
	}
	if agent.Family == agentcfg.FamilyOpencode {
		opts.OpencodeReadyTimeout = d.readyTimeout(agentruntime.Opencode)
	}
	return opts
}

// reviewerRoleFor maps an implementation role to its reviewer role.
func (d *Dispatcher) reviewerRoleFor(implRole string) string {
	if r, ok := d.cfg.ReviewerRoles[implRole]; ok && strings.TrimSpace(r) != "" {
		return r
	}
	if r, ok := defaultReviewerRoles[implRole]; ok {
		return r
	}
	return "programmer"
}

// backoffActive reports whether the runtime is rate-limit backed off.
func (d *Dispatcher) backoffActive(runtimeName agentruntime.Name) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	until, ok := d.backoffs[runtimeName]
	return ok && d.now().Before(until)
}

func (d *Dispatcher) setBackoff(runtimeName agentruntime.Name, until time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if until.After(d.backoffs[runtimeName]) {
		d.backoffs[runtimeName] = until
	}
}

// opencodeBackoffKey scopes an OpenCode backoff. Both halves matter: the
// provider is what actually rate-limited us, and the agent is what the
// dispatcher can decide about at dispatch time.
type opencodeBackoffKey struct {
	provider string
	agent    string
}

// agentBackoffActive reports whether this agent is currently held back.
// OpenCode consults the provider-scoped table; every other family keeps the
// runtime-wide behaviour unchanged.
func (d *Dispatcher) agentBackoffActive(agent *agentcfg.Agent) bool {
	if agent == nil {
		return false
	}
	if agent.Family != agentcfg.FamilyOpencode {
		return d.backoffActive(familyRuntime(agent.Family))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	active := false
	for key, until := range d.opencodeBackoffs {
		if !now.Before(until) {
			delete(d.opencodeBackoffs, key)
			continue
		}
		if key.agent == agent.Name {
			active = true
		}
	}
	return active
}

// setOpencodeBackoff holds one (provider, agent) pair until the given time.
// An existing later deadline wins, matching setBackoff.
func (d *Dispatcher) setOpencodeBackoff(provider, agentName string, until time.Time) {
	key := opencodeBackoffKey{provider: provider, agent: agentName}
	d.mu.Lock()
	defer d.mu.Unlock()
	if until.After(d.opencodeBackoffs[key]) {
		d.opencodeBackoffs[key] = until
	}
}

// opencodeContinueBaseDelay and opencodeContinueMaxDelay bound the per-card
// continuation cooldown: it starts at the base delay and roughly doubles on
// each further continuation, capped at the max. There is deliberately no
// retry cap — a card that keeps stopping keeps being continued, indefinitely,
// at the capped interval.
const (
	opencodeContinueBaseDelay = 30 * time.Second
	opencodeContinueMaxDelay  = 10 * time.Minute
)

// opencodeContinueCooldown is the in-memory continuation rate-limit state
// for one card. It is deliberately not the source of truth for whether a
// continuation is owed - that is recovered durably via
// TurnFinishStore.LatestEventByRole (see tryContinueOpencode) so a process
// restart can never lose a claimed-but-not-yet-acted-on stop event. Losing
// this map only resets a card's cooldown to the initial delay, which is
// harmless and explicitly acceptable.
type opencodeContinueCooldown struct {
	count  int
	nextAt time.Time
}

// opencodeContinueCooldownElapsed reports whether cardID may attempt another
// continuation now. A card with no recorded state has never been continued
// and is always eligible.
func (d *Dispatcher) opencodeContinueCooldownElapsed(cardID string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.opencodeContinueCooldowns[cardID]
	if !ok {
		return true
	}
	return !now.Before(st.nextAt)
}

// bumpOpencodeContinueCooldown records one more continuation attempt for
// cardID and returns the attempt count and the next-allowed time.
func (d *Dispatcher) bumpOpencodeContinueCooldown(cardID string, now time.Time) (int, time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.opencodeContinueCooldowns[cardID]
	if !ok {
		st = &opencodeContinueCooldown{}
		d.opencodeContinueCooldowns[cardID] = st
	}
	st.count++
	shift := st.count - 1
	if shift > 10 { // 30s<<10 already exceeds the cap; bounds the shift regardless of count
		shift = 10
	}
	delay := opencodeContinueBaseDelay << uint(shift)
	if delay > opencodeContinueMaxDelay {
		delay = opencodeContinueMaxDelay
	}
	st.nextAt = now.Add(delay)
	return st.count, st.nextAt
}

// peekOpencodeContinueAttempt returns the attempt number a continuation for
// cardID would carry if committed now, without mutating any state. Used to
// build the continuation prompt and log line before the launch that earns
// that attempt number has actually succeeded.
func (d *Dispatcher) peekOpencodeContinueAttempt(cardID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.opencodeContinueCooldowns[cardID]
	if !ok {
		return 1
	}
	return st.count + 1
}

// commitOpencodeContinue bumps cardID's in-memory continuation cooldown,
// advancing count and next-allowed time. The durable "launched" marker for
// the triggering source event is written earlier, inside
// spawnOpencodeContinuation, because that write must gate whether the launch
// counts as having happened at all: a window is worthless without it (see
// spawnOpencodeContinuation for why a marker failure tears the window down
// and fails the spawn instead). This function only ever runs after that
// marker write already succeeded, so the cooldown - being in-memory and
// best-effort by design - needs no equivalent failure handling here. Callers
// must invoke this only after the continuation window has been spawned
// successfully - not merely decided upon - so a launch that never happens
// (paused dispatcher, no free slot, agent backoff, a spawn error) leaves it
// untouched and the next pass simply retries the same owed continuation
// rather than treating it as already spent.
func (d *Dispatcher) commitOpencodeContinue(ctx context.Context, cardID, sourceID string, now time.Time) (int, time.Time) {
	return d.bumpOpencodeContinueCooldown(cardID, now)
}

// clearOpencodeContinueCooldown drops cardID's continuation state so a later
// continuation starts from the initial delay. Called whenever the card
// leaves in_progress or takes any other reconciliation path.
func (d *Dispatcher) clearOpencodeContinueCooldown(cardID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.opencodeContinueCooldowns, cardID)
}
