package directorsess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/directorobs"
	"orcha/internal/prompts"
	"orcha/internal/tmux"
	"orcha/internal/tuipending"
)

const (
	// directorReadyTimeout is how long Spawn waits for the vanilla claude TUI
	// to show its banner before delivering the kickoff prompt.
	directorReadyTimeout = 10 * time.Second
	// directorReadyPollInterval controls how often Spawn probes the window
	// while waiting for the claude banner.
	directorReadyPollInterval = 250 * time.Millisecond
	// directorReadyCaptureLines is the pane-history depth used for readiness
	// detection (same value as the dispatch path).
	directorReadyCaptureLines = 40

	// planModeVerifyMaxAttempts is the maximum number of BTab keystrokes sent
	// when verifying that the TUI footer shows "plan mode on".
	planModeVerifyMaxAttempts = 6
	// planModeVerifyTimeout is the overall wall-clock budget for plan-mode
	// entry (roughly six ack windows; the backstop, not the normal path).
	planModeVerifyTimeout = 10 * time.Second
	// planModeVerifyAckWindow is the per-keystroke observation budget: after
	// each BTab the pane is polled (at planModeVerifyPollInterval cadence) for
	// up to this long before another BTab may be sent, so a slow TUI footer
	// redraw is never overtaken by the next keystroke.
	planModeVerifyAckWindow = 1500 * time.Millisecond
	// planModeVerifyPollInterval is the delay between successive pane captures
	// during plan-mode verification (both between attempts and within an ack
	// window).
	planModeVerifyPollInterval = 100 * time.Millisecond
	// codexComposerSettleTimeout bounds the marker-free redraw-quiescence wait
	// spawnCodex performs after the Codex TUI is ready and before the first
	// plan-mode BTab: the pane is captured until two consecutive captures are
	// byte-identical. Timing out is not an error.
	codexComposerSettleTimeout = 2 * time.Second
	// codexKickoffModeConfirmTimeout bounds how long spawnCodex waits, after
	// the plan-mode kickoff is delivered, for the Codex rollout to ingest a
	// NEW collaboration_mode row proving the turn's actual collaboration mode.
	// A timeout is INCONCLUSIVE, not a failure: rollout ingest latency must
	// never become a false spawn failure (the asymmetry is deliberate).
	codexKickoffModeConfirmTimeout = 8 * time.Second
	// codexKickoffModeConfirmPollInterval is the conversation-store poll
	// cadence used while waiting for that new collaboration_mode row.
	codexKickoffModeConfirmPollInterval = 250 * time.Millisecond
	// planModeFragment is the canonical TUI footer marker for plan mode.
	planModeFragment = "plan mode on"
	// codexPlanModeFragment is present in both Codex's idle and working footer.
	codexPlanModeFragment = "Plan mode"
	// bypassModeFragment is the canonical TUI footer marker for bypass-permissions
	// mode. Spelling verified in internal/tuipending/detect_test.go:20.
	bypassModeFragment = "bypass permissions on"

	// bypassRestoreMaxAttempts is the maximum number of BTab keystrokes sent
	// per poller tick when restoring bypass-permissions mode.
	bypassRestoreMaxAttempts = 4
	// bypassPollIntervalDefault is the default interval between bypass-mode checks.
	bypassPollIntervalDefault = 1500 * time.Millisecond

	// postReadySettleDelay is the pause inserted after waitForReady returns and
	// before the kickoff SendPrompt. The TUI input handler finalises state
	// asynchronously after the banner appears; 100 ms prevents the prompt from
	// arriving before the input area is fully stable.
	postReadySettleDelay = 100 * time.Millisecond

	// tuiApprovalPollIntervalDefault is the interval between TUI-observed
	// plan-approval polls. The detector watches the conversation store for a real
	// (non-synthetic) ExitPlanMode tool_result so it can persist the audit event
	// and start the bypass-restore poller.
	tuiApprovalPollIntervalDefault = 2 * time.Second

	// tuiApprovalDetectorKeySuffix is appended to the session ID when storing
	// the TUI approval detector's cancel function in cancelFuncs.
	tuiApprovalDetectorKeySuffix = ":plan_detector"

	// askUserQuestionSubmitDrainTimeout is the post-submit budget for waiting
	// until Claude removes the AskUserQuestion form or review-submit screen.
	askUserQuestionSubmitDrainTimeout = 2 * time.Second
	askUserQuestionSubmitPollInterval = 100 * time.Millisecond

	// askUserQuestionReviewConfirmMaxAttempts bounds how many times
	// drainAskUserQuestionSubmit will re-send Enter against a review/confirm
	// screen that has not yet cleared. A successful SendKey is not a TUI
	// acknowledgement, so the first Enter can land during a transition and be
	// swallowed; this bound lets the driver retry without risking a stray Enter
	// leaking into Claude's next normal prompt once the screen finally clears.
	askUserQuestionReviewConfirmMaxAttempts = 3

	// codexComposerReadyMarker is the codex TUI cursor glyph. Unlike Claude
	// Code 2.x, codex's idle/busy panes are distinguished by this marker's
	// presence, so the codex readiness check remains a simple Contains test.
	codexComposerReadyMarker = "›"
	// codexComposerFooterMarker starts a footer line in newer Codex versions
	// once the composer initializes, including while a kickoff is running.
	codexComposerFooterMarker = "\n  ← for agents"
	// postApprovalReadyPollIntervalDefault is the default poll interval used
	// while waiting for the composer to become ready after the post-approval
	// Escape interrupt.
	postApprovalReadyPollIntervalDefault = 100 * time.Millisecond
	// postApprovalReadyTimeoutDefault bounds how long waitForComposerReady
	// polls before giving up on a single attempt.
	postApprovalReadyTimeoutDefault = 5 * time.Second
	// postApprovalReadyStablePollsDefault is the number of consecutive
	// ready polls waitForComposerReady requires before treating the composer
	// as genuinely idle. A single-poll check can fire in the brief gap
	// between two tool calls where Claude's status line transiently clears;
	// requiring several consecutive polls (well inside
	// postApprovalReadyTimeoutDefault at the default poll interval) filters
	// that out.
	postApprovalReadyStablePollsDefault = 3
	// postApprovalEscapeObserveWindowDefault bounds how long sendInterruptEscape
	// watches for Claude's automatic post-approval continuation to become
	// observable after a first Escape that had nothing to interrupt.
	postApprovalEscapeObserveWindowDefault = 1500 * time.Millisecond
	// postApprovalEscapeObservePollIntervalDefault is the poll interval used
	// by sendInterruptEscape while watching for generation to start.
	postApprovalEscapeObservePollIntervalDefault = 100 * time.Millisecond
	// postApprovalCleanupTimeoutDefault bounds the fresh context used for
	// failure bookkeeping (recordReminderOutcome + UpdateStatus "attention")
	// once the overall delivery budget has already expired.
	postApprovalCleanupTimeoutDefault = 5 * time.Second
	// postApprovalReminderMaxAttemptsDefault bounds how many times the whole
	// interrupt -> ready -> reminder sequence is retried. Bounded on purpose:
	// unbounded retries into a Claude pane risk a stray Enter leaking into a
	// later normal prompt once the TUI transitions (same reasoning as
	// askUserQuestionReviewConfirmMaxAttempts above).
	postApprovalReminderMaxAttemptsDefault = 3
	// postApprovalVerifyDeadlineDefault is the per-attempt JSONL wait budget
	// passed to SendPromptVerified's verifier, mirroring
	// internal/dispatch/spawn.go's sendPromptVerifyDeadline.
	postApprovalVerifyDeadlineDefault = 5 * time.Second
	// kickoffVerifyDeadlineDefault is the per-attempt JSONL wait budget passed
	// to SendPromptVerified's verifier when delivering the Spawn kickoff and
	// SendPrompt follow-up prompts, mirroring postApprovalVerifyDeadlineDefault.
	kickoffVerifyDeadlineDefault = 5 * time.Second
	// postApprovalSideEffectsTimeoutDefault bounds the entire detached
	// post-approval sequence (all attempts combined) once it starts running
	// on its own context, independent of the caller's.
	postApprovalSideEffectsTimeoutDefault = 45 * time.Second
	// postApprovalIdempotencyCheckDeadline bounds the one-shot JSONL scan used
	// to detect that a prior run already delivered the reminder (e.g. after a
	// daemon restart mid-retry). A short deadline is enough since the scan
	// itself is synchronous; this only exists to let WaitForUserTurn's
	// poll-then-final-scan shape complete.
	postApprovalIdempotencyCheckDeadline = 50 * time.Millisecond
)

// directorPostApproveReminder is injected into the director's tmux pane immediately
// after a plan is approved to re-anchor the agent to bdd-card creation rather than
// code editing.
const directorPostApproveReminder = `You are acting as the Director — see ROLES.md. Your deliverable for this approved plan is bdd cards (use ` + "`bdd create`" + ` with --title/--type/--priority/--description/--design/--acceptance/--notes/--label/--parent), NOT code edits. Do not run Edit, Write, or shell commands that modify files. If the plan requires a single role, create one card; if it splits cleanly, create multiple cards, wiring any prerequisite atomically at create time with --parent <id>. After creating cards, give the user a short summary (card ids + one-line purpose each) and stop.`

// ErrRuntimeUnsupported is returned by Spawn when the session's agent family is
// not supported as a director. FamilyCodex is supported; FamilyOpencode is not.
var ErrRuntimeUnsupported = errors.New("directorsess/runtime: runtime not supported")

// ErrClaudeWorkspaceTrustRequired means Claude paused at its workspace trust decision.
var ErrClaudeWorkspaceTrustRequired = errors.New("Claude Code workspace trust is required")

// ErrNoPendingPermission is returned by RespondPermission when no outstanding
// permission_request with the given requestID can be found in the session log.
var ErrNoPendingPermission = errors.New("directorsess/runtime: no pending permission request for the given request_id")

// ErrStalePlanDecision is returned by AnswerPlan when a caller-supplied
// toolUseID is non-empty and either (a) does not match the id of the current
// latest unresolved ExitPlanMode tool_use, or (b) the tmux pane is not
// currently showing the plan-approval dialog. Either condition means the
// decision does not correspond to what is actually on screen right now, so
// AnswerPlan takes no action: no tmux keystroke is sent and plan_mode is left
// unchanged.
var ErrStalePlanDecision = errors.New("directorsess/runtime: stale or unbound plan decision")

// The following are internal causes distinguishing AnswerPlan's three
// ErrStalePlanDecision rejection paths (id mismatch, missing tmux window,
// pane not showing the dialog) for diagnostics. They are wrapped into the
// returned error via stalePlanDecisionError so errors.Is(err, ErrStalePlanDecision)
// and the error's message stay exactly as before — webapi's 409 response body
// is a verbatim match on ErrStalePlanDecision.Error() — while callers that
// need to tell the three apart can do errors.Is(err, errPlanDecisionXxx).
var (
	errPlanDecisionIDMismatch = errors.New("directorsess/runtime: plan decision tool_use_id does not match current unresolved plan")
	errPlanDecisionNoWindow   = errors.New("directorsess/runtime: plan decision session has no tmux window")
	errPlanDecisionNoDialog   = errors.New("directorsess/runtime: plan decision pane does not show the plan-approval dialog")
)

// stalePlanDecisionError wraps ErrStalePlanDecision with an internal cause.
// Its Error() method deliberately returns only ErrStalePlanDecision's message
// (not the cause's) so the public error text — and thus the webapi 409 JSON
// body — is unaffected by this diagnostics-only change.
type stalePlanDecisionError struct {
	cause error
}

func (e *stalePlanDecisionError) Error() string { return ErrStalePlanDecision.Error() }

// Unwrap supports Go's multi-error unwrapping so errors.Is matches both
// ErrStalePlanDecision (the public sentinel) and the specific internal cause.
func (e *stalePlanDecisionError) Unwrap() []error {
	return []error{ErrStalePlanDecision, e.cause}
}

func newStalePlanDecision(cause error) error {
	return &stalePlanDecisionError{cause: cause}
}

// ErrNoUnresolvedPlan is returned by AnswerPlan when no unresolved ExitPlanMode
// tool_use exists in the session's conversation (already resolved or never called).
var ErrNoUnresolvedPlan = errors.New("directorsess/runtime: no unresolved ExitPlanMode tool_use")

// ErrPaneBusy is returned by SetPlanMode when the director pane currently
// shows an interactive form or permission prompt. BTab is only safe at the
// idle TUI footer; sending it into a dialog would corrupt the session state.
var ErrPaneBusy = errors.New("directorsess/runtime: pane shows an interactive form or prompt; cannot toggle plan mode")

// ErrReminderNotDelivered is returned by AnswerPlan when the plan approval
// itself was recorded successfully but the post-approval reminder could not
// be verified as delivered within the bounded retry budget. Callers must not
// mistake this for approval failure: the approval keystroke, plan_approval
// audit row, and plan_mode flip have already happened by the time this can be
// returned. errors.Is(err, ErrReminderNotDelivered) distinguishes this case
// from both full success (nil) and a genuine approval error.
var ErrReminderNotDelivered = errors.New("directorsess/runtime: plan approved but post-approval reminder delivery could not be verified")

// ErrNoPlanApprovalRecorded is returned by RetryPostApproval when the session
// has no recorded plan_approval event, so there is no post-approval sequence
// to retry.
var ErrNoPlanApprovalRecorded = errors.New("directorsess/runtime: no plan approval recorded for this session")

// ErrNoPendingPrompt is returned by AnswerPrompt when the captured pane
// contains no detectable per-tool permission dialog, or when the supplied key
// is not one of the currently listed options.
var ErrNoPendingPrompt = errors.New("directorsess/runtime: no pending prompt or key not in options")

// ErrAskUserQuestionCustomTextRowUnavailable is returned by AnswerQuestion
// when an answer pairs a multi-select question with non-empty trimmed
// CustomText while the pane is showing the preview/notes layout. That layout
// has no free-text row and no numeric shortcut for custom text — the only
// supported free-text entry point is the "n to add notes" footer affordance,
// which itself does not support multi-select (see
// docs/internal/AskUserQuestionsScenarios.md). Blind Down navigation to an
// assumed "other" row in that layout would instead drive the cursor into the
// notes/chat affordance and produce a false "user wants to clarify" rejection
// (orcha-9mwws). Ordinary numbered/description multi-select layouts are not
// affected by this error; as of Claude Code v2.1.233, typing custom text
// there persists both the listed selections and the custom value.
var ErrAskUserQuestionCustomTextRowUnavailable = errors.New("directorsess/runtime: multi-select custom text has no entry point in the preview/notes layout")

// AnswerEntry is one answer to a single AskUserQuestion question. It maps
// the options the user selected (by label) and any free-text they typed.
type AnswerEntry struct {
	SelectedOptions []string `json:"selectedOptions"`
	CustomText      string   `json:"customText"`
}

// QuestionSpec describes one question from an AskUserQuestion call: the ordered
// list of option labels and whether multiple selections are allowed. The backend
// uses this to compute the correct keystroke navigation sequence, since the
// AskUserQuestion TUI is an interactive keyboard-driven form — not a text input.
//
// The Claude Code v2.1.152 TUI renders a top tab row like:
//
//	←  ☒ Esc scope  ☐ Esc + draft  ✔ Submit  →
//
// ☒ marks a question that has a selection (answered); ☐ marks one without.
// Both markers are always visible in the tab row regardless of which question
// is active. AnswerQuestion detects the active question by body content (the
// numbered option labels and/or Question text in the pane body), not by the
// tab marker.
//
// Header is display-only metadata. Question is used as a secondary active-tab
// signal (normalized substring match) when no Options are provided.
type QuestionSpec struct {
	MultiSelect bool     `json:"multiSelect"`
	Options     []string `json:"options"`  // option labels in the order they appear in the form
	Header      string   `json:"header"`   // optional: short tab label for active-tab verification (preferred)
	Question    string   `json:"question"` // optional: full question text; used as fallback if Header is empty
}

// planConvStore is the minimal conversation-store surface used by AnswerPlan.
// Using an interface instead of *conversation.Store lets tests inject a stub
// that can make AppendSyntheticMessages fail without closing the whole store.
type planConvStore interface {
	ListMessages(ctx context.Context, cardID string, since, limit int64) ([]conversation.Message, int64, error)
	AppendSyntheticMessages(ctx context.Context, cardID string, events []conversation.MessageEvent) error
	// FindPendingAskUserQuestionID and FindPendingExitPlanModeID back the live
	// competing-attention-condition checks in clearReminderAttention — the same
	// two checks computeWindowStatus (internal/webapi/director.go) runs against
	// the conversation store.
	FindPendingAskUserQuestionID(ctx context.Context, cardID string) (string, bool, error)
	FindPendingExitPlanModeID(ctx context.Context, cardID string) (string, bool, error)
}

// directorTmux is the subset of *tmux.Client functionality the director
// runtime needs. Widened from the concrete type (mirroring dispatch.TmuxClient,
// internal/dispatch/dispatch.go:102) so runPostApprovalSideEffects can use
// SendPromptVerified for transcript-verified reminder delivery, and so tests
// can inject a fake tmux implementation directly.
type directorTmux interface {
	NewWindow(ctx context.Context, session, windowName, cwd string, args []string, env map[string]string) (string, error)
	RegisterWindowCapture(ctx context.Context, session, windowID string, runtimeName agentruntime.Name, conversationKey, title, description, cwd string, captureBaseline time.Time, transcriptID string)
	UnregisterWindowCapture(ctx context.Context, session, windowID string) error
	FinalizeWindowCapture(ctx context.Context, session, windowID string) error
	KillWindow(ctx context.Context, session, window string) error
	CapturePane(ctx context.Context, session, window string, lastN int) (string, error)
	InspectWindow(ctx context.Context, session, window string, lastN int) (tmux.WindowState, error)
	PaneExit(ctx context.Context, session, window string) (bool, string, error)
	SendKey(ctx context.Context, session, window, key string) error
	SendLiteral(ctx context.Context, session, window, text string) error
	SendPrompt(ctx context.Context, session, window, prompt string) error
	SendPromptVerified(ctx context.Context, session, window, prompt string, verify func(context.Context) (bool, error)) error
	SendCodexPromptVerified(ctx context.Context, session, window, prompt string, verify func(context.Context) (bool, error)) error
}

// Runtime manages live director sessions. One Runtime is shared per daemon.
type Runtime struct {
	store       *Store
	tmux        directorTmux
	registry    *agentcfg.Registry
	projectName string
	projectDir  string
	// webAddr is the daemon's resolved web-server bind address, propagated to
	// spawned director panes via ORCHA_WEB_ADDR so the pretooluse hook (a
	// separate process with no access to daemon CLI flags) can find the daemon.
	webAddr string
	// convStore is used by AnswerPlan to detect unresolved ExitPlanMode tool calls.
	// May be nil in tests that do not exercise plan-mode flows.
	convStore planConvStore
	// readyFn overrides waitForReady when non-nil. Injected in tests to avoid
	// requiring a real tmux pane with a claude banner.
	readyFn func(ctx context.Context, windowID string) error
	// readyTimeout overrides directorReadyTimeout in tests. Zero means "use
	// the constant".
	readyTimeout time.Duration
	// appendMessageFn overrides store.AppendMessage when non-nil. Injected in
	// tests to simulate a failing kickoff-message persist.
	appendMessageFn func(ctx context.Context, sessionID, msgType string, payload json.RawMessage) (Message, error)
	// planModePollInterval overrides planModeVerifyPollInterval in tests.
	planModePollInterval time.Duration
	// planModeAckWindow overrides planModeVerifyAckWindow (the per-keystroke
	// observation budget) in tests. Zero means "use the constant".
	planModeAckWindow time.Duration
	// composerSettlePollInterval overrides the poll cadence of the marker-free
	// composer settle wait in tests. Zero falls back to planModePollInterval
	// (or planModeVerifyPollInterval when that is also zero).
	composerSettlePollInterval time.Duration
	// composerSettleTimeout overrides codexComposerSettleTimeout in tests.
	// Zero means "use the constant".
	composerSettleTimeout time.Duration
	// kickoffModeConfirmTimeout overrides codexKickoffModeConfirmTimeout in
	// tests. Zero means "use the constant".
	kickoffModeConfirmTimeout time.Duration
	// kickoffModeConfirmPollInterval overrides
	// codexKickoffModeConfirmPollInterval in tests. Zero means "use the
	// constant".
	kickoffModeConfirmPollInterval time.Duration
	// bypassPollInterval overrides bypassPollIntervalDefault in tests.
	bypassPollInterval time.Duration
	// bypassRestoreMaxAttempts overrides the bypassRestoreMaxAttempts constant in tests.
	// Zero means "use the constant".
	bypassRestoreMaxAttempts int
	// tuiApprovalPollInterval overrides tuiApprovalPollIntervalDefault in tests.
	tuiApprovalPollInterval time.Duration
	// askUserQuestionSubmitDrainTimeout overrides askUserQuestionSubmitDrainTimeout in tests.
	askUserQuestionSubmitDrainTimeout time.Duration
	// askUserQuestionSubmitPollInterval overrides askUserQuestionSubmitPollInterval in tests.
	askUserQuestionSubmitPollInterval time.Duration
	// postApprovalReadyPollInterval overrides postApprovalReadyPollIntervalDefault in tests.
	postApprovalReadyPollInterval time.Duration
	// postApprovalReadyTimeout overrides postApprovalReadyTimeoutDefault in tests.
	postApprovalReadyTimeout time.Duration
	// postApprovalReadyStablePolls overrides postApprovalReadyStablePollsDefault in tests.
	postApprovalReadyStablePolls int
	// postApprovalEscapeObserveWindow overrides postApprovalEscapeObserveWindowDefault in tests.
	postApprovalEscapeObserveWindow time.Duration
	// postApprovalEscapeObservePollInterval overrides postApprovalEscapeObservePollIntervalDefault in tests.
	postApprovalEscapeObservePollInterval time.Duration
	// postApprovalCleanupTimeout overrides postApprovalCleanupTimeoutDefault in tests.
	postApprovalCleanupTimeout time.Duration
	// postApprovalReminderMaxAttempts overrides postApprovalReminderMaxAttemptsDefault
	// in tests. Zero means "use the default".
	postApprovalReminderMaxAttempts int
	// postApprovalVerifyDeadline overrides postApprovalVerifyDeadlineDefault in tests.
	postApprovalVerifyDeadline time.Duration
	// postApprovalSideEffectsTimeout overrides postApprovalSideEffectsTimeoutDefault
	// in tests.
	postApprovalSideEffectsTimeout time.Duration
	// verifyUserTurnFn overrides conversation.WaitForUserTurn as the transcript
	// verifier used by the post-approval reminder delivery (both the
	// SendPromptVerified verify closure and the idempotency JSONL check).
	// Injected in tests to avoid depending on a real Claude JSONL transcript
	// directory under $HOME. Defaults to conversation.WaitForUserTurn.
	verifyUserTurnFn func(ctx context.Context, cwd string, baseline time.Time, needle string, deadline time.Duration) (bool, error)
	// verifyClaudeSessionUserTurnFn overrides conversation.WaitForClaudeSessionUserTurn
	// as the session-scoped transcript verifier used by Spawn's kickoff delivery
	// and SendPrompt's follow-up delivery. Injected in tests to avoid depending
	// on a real Claude JSONL transcript directory under $HOME. Defaults to
	// conversation.WaitForClaudeSessionUserTurn.
	verifyClaudeSessionUserTurnFn func(ctx context.Context, cwd, claudeSessionID string, baseline time.Time, needle string, deadline time.Duration) (bool, error)

	// answerQuestionInflight is incremented by AnswerQuestion on entry and
	// decremented via defer on exit. restoreBypassOnce skips BTab while non-zero
	// to prevent the poller from racing tab transitions mid-form.
	answerQuestionInflight atomic.Int32

	// cancelMu guards cancelFuncs.
	cancelMu    sync.Mutex
	cancelFuncs map[string]context.CancelFunc
}

// NewRuntime constructs a Runtime. projectName is used as the tmux session name
// (one orcha project maps to one tmux session). convStore is used by AnswerPlan
// to detect unresolved ExitPlanMode tool calls; pass nil to skip that check.
// webAddr is the daemon's resolved web bind address, propagated to spawned
// director panes via ORCHA_WEB_ADDR.
func NewRuntime(store *Store, tc *tmux.Client, registry *agentcfg.Registry, projectName, projectDir, webAddr string, convStore planConvStore) *Runtime {
	return &Runtime{
		store:       store,
		tmux:        tc,
		registry:    registry,
		projectName: projectName,
		projectDir:  projectDir,
		webAddr:     webAddr,
		convStore:   convStore,
	}
}

// doAppendMessage persists a session message created at the given time, using
// the test override when set.
func (r *Runtime) doAppendMessage(ctx context.Context, sessionID, msgType string, payload json.RawMessage, at time.Time) (Message, error) {
	if r.appendMessageFn != nil {
		return r.appendMessageFn(ctx, sessionID, msgType, payload)
	}
	return r.store.AppendMessageAt(ctx, sessionID, msgType, payload, at)
}

// rollbackCapture removes the capture-state row registered for windowID after
// a spawn failure. It never drains: draining an unresolved sentinel is
// exactly the act that can let a stale capture claim an unrelated future
// transcript (see the card design notes). Best-effort — failures are logged,
// never returned, so they cannot mask the caller's original spawn error.
func (r *Runtime) rollbackCapture(ctx context.Context, windowID string) {
	if err := r.tmux.UnregisterWindowCapture(ctx, r.projectName, windowID); err != nil {
		slog.Default().Warn("directorsess.capture.rollback_failed",
			slog.String("window", windowID), slog.Any("err", err))
	}
}

// finalizeCapture removes the capture-state row for a session closed
// normally (Close/EndSession). Best-effort — failures are logged, never
// returned, so they cannot block session teardown.
func (r *Runtime) finalizeCapture(ctx context.Context, windowID string) {
	if err := r.tmux.FinalizeWindowCapture(ctx, r.projectName, windowID); err != nil {
		slog.Default().Warn("directorsess.capture.finalize_failed",
			slog.String("window", windowID), slog.Any("err", err))
	}
}

// StartupError reports that a director CLI did not reach a ready TUI. Its text
// is returned to API clients and logged, so it must never carry pane contents,
// commands, prompts or filesystem paths.
type StartupError struct {
	msg   string
	cause error
}

func (e *StartupError) Error() string { return e.msg }

func (e *StartupError) Unwrap() error { return e.cause }

// waitForReady polls the tmux window until the vanilla claude TUI banner is
// visible, mirroring the dispatch path's waitUntilReady. It returns an error if
// the timeout elapses or the context is cancelled before the banner appears.
func (r *Runtime) waitForReady(ctx context.Context, windowID string) error {
	return r.waitForReadyRuntime(ctx, windowID, agentruntime.Claude)
}

// waitForReadyRuntime polls the tmux window until the given runtime reports
// ready via its IsReady check. It shares the same timeout and poll interval as
// waitForReady and respects the readyFn test hook.
func (r *Runtime) waitForReadyRuntime(ctx context.Context, windowID string, rt agentruntime.Name) error {
	if r.readyFn != nil {
		return r.readyFn(ctx, windowID)
	}
	timeout := directorReadyTimeout
	if r.readyTimeout > 0 {
		timeout = r.readyTimeout
	}
	deadline := time.Now().Add(timeout)
	// observation is the latest thing learned about the pane; failed
	// inspections only replace it when nothing better has been seen.
	observation := ""
	trustAttempted, trustPending := false, false
	trustError := fmt.Sprintf("Codex folder trust is required: open Codex in %q, confirm folder trust, then retry starting the director", r.projectDir)
	for {
		if time.Now().After(deadline) {
			if trustPending {
				return errors.New(trustError)
			}
			if observation == "" {
				observation = "the pane was never inspected"
			}
			return &StartupError{msg: fmt.Sprintf("timeout after %s waiting for %s TUI ready; last observation: %s", timeout, rt, observation)}
		}
		state, err := r.tmux.InspectWindow(ctx, r.projectName, windowID, directorReadyCaptureLines)
		var dead bool
		var exitStatus string
		if err == nil {
			// Checked before readiness: a dead pane keeps its last frame.
			dead, exitStatus, err = r.tmux.PaneExit(ctx, r.projectName, windowID)
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, tmux.ErrWindowNotFound):
			return startupExitError(fmt.Sprintf("%s startup failed: tmux window disappeared before the TUI was ready (the CLI likely exited)", rt),
				observation, tmux.ErrWindowNotFound)
		case err != nil:
			if observation == "" {
				observation = "tmux could not inspect the pane"
			}
		case dead:
			msg := fmt.Sprintf("%s CLI exited during startup", rt)
			if exitStatus != "" {
				msg += " with exit code " + exitStatus
			}
			return startupExitError(msg, observation, nil)
		default:
			observation = "the pane was running but the TUI was not ready"
			if rt == agentruntime.Claude && claudeWorkspaceTrustVisible(state.Pane) {
				// Check the visible pane before treating dialog text in scrollback
				// as a pending trust decision.
				pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, 0)
				if err == nil && claudeWorkspaceTrustVisible(pane) {
					return fmt.Errorf("%w. On the machine running orcha, open a terminal in %q, run claude, select \"Yes, I trust this folder\", then retry starting the director",
						ErrClaudeWorkspaceTrustRequired, r.projectDir)
				}
			}
			if rt == agentruntime.Codex && rt.IsLive(state.CurrentCommand, state.Pane) {
				var keys []string
				keys, trustPending = codexFolderTrustKeys(state.Pane)
				// Confirm trust for the configured project once. Repeated captures
				// can retain the dialog while the composer is taking over.
				if !trustAttempted && len(keys) > 0 {
					trustAttempted = true
					for _, key := range keys {
						if err := r.tmux.SendKey(ctx, r.projectName, windowID, key); err != nil {
							return fmt.Errorf("%s: %w", trustError, err)
						}
					}
				}
			}
			if trustPending {
				observation = "a folder trust dialog was pending; confirm folder trust in the project directory, then retry"
			}
			if !trustPending && isDirectorRuntimeReady(rt, state.CurrentCommand, state.Pane) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(directorReadyPollInterval):
		}
	}
}

// startupExitError builds the error for a CLI that is gone, keeping whatever
// was last observed before the caller removes the window.
func startupExitError(msg, observation string, cause error) *StartupError {
	if observation != "" {
		msg += "; last observation: " + observation
	}
	return &StartupError{msg: msg, cause: cause}
}

func claudeWorkspaceTrustVisible(pane string) bool {
	return strings.Contains(pane, "Accessing workspace") &&
		strings.Contains(pane, "Yes, I trust this folder") &&
		strings.Contains(pane, "No, exit")
}

// codexFolderTrustKeys reports whether the latest frame contains a trust
// dialog and which keys can safely confirm it.
func codexFolderTrustKeys(pane string) (keys []string, visible bool) {
	frameStart := max(strings.LastIndex(pane, agentruntime.CodexBannerMarker), strings.LastIndex(pane, codexComposerFooterMarker))
	if frameStart >= 0 {
		pane = pane[frameStart:]
	}
	if strings.Contains(pane, agentruntime.CodexTrustDialogMarker) {
		return []string{"1", "Enter"}, true
	}
	if strings.Contains(pane, "Folder access") && strings.Contains(pane, "Trust this folder?") {
		for _, line := range strings.Split(pane, "\n") {
			if strings.TrimSpace(line) == "› 1. Trust and continue" {
				return []string{"Enter"}, true
			}
		}
		return nil, true
	}
	return nil, false
}

// isDirectorRuntimeReady reports whether a freshly spawned director window is
// past its startup dialogs and ready for the plan-mode/kickoff sequence.
//
// Codex readiness requires a live process and a fully initialized frame.
// tmux retains earlier headers in scrollback, so loading placeholders only
// count when they follow the latest banner (orcha-o34jks). Codex 0.173 also
// paints an unboxed composer preview before the trust dialog; its initialized
// composer adds the agent navigation hint.
func isDirectorRuntimeReady(rt agentruntime.Name, command, pane string) bool {
	if !rt.IsReady(command, pane) {
		return false
	}
	if rt == agentruntime.Codex {
		latestBanner := strings.LastIndex(pane, agentruntime.CodexBannerMarker)
		if latestBanner < 0 {
			// An argv kickoff can scroll the header out of the capture.
			return strings.Contains(pane, codexComposerFooterMarker)
		}
		liveFrame := pane[latestBanner:]
		for _, placeholder := range agentruntime.CodexLoadingPlaceholderMarkers {
			if strings.Contains(liveFrame, placeholder) {
				return false
			}
		}
		headerStart := strings.LastIndex(pane[:latestBanner], "\n") + 1
		boxed := strings.HasPrefix(strings.TrimSpace(pane[headerStart:latestBanner]), "│")
		return boxed || strings.Contains(liveFrame, codexComposerFooterMarker)
	}
	return true
}

// enterBypassModeWithVerification captures the pane and checks for the "bypass permissions on"
// footer fragment, sending acknowledgement-driven BTab keystrokes (see
// cycleModeWithVerification) until it appears or the budget is exhausted. The
// first capture is done before any BTab so we never over-cycle when the TUI
// already shows bypass mode.
// Returns an error (containing "bypass") when the budget is exhausted.
func (r *Runtime) enterBypassModeWithVerification(ctx context.Context, windowID string) error {
	return r.cycleModeWithVerification(ctx, windowID, bypassModeFragment, "bypass mode")
}

// enterPlanModeWithVerification captures the pane and checks for the "plan mode on"
// footer fragment, sending acknowledgement-driven BTab keystrokes (see
// cycleModeWithVerification) until it appears or the budget is exhausted. The
// first capture is done before any BTab so we never over-cycle when the TUI
// already landed on plan mode at startup.
// Returns an error (containing "plan mode") when the budget is exhausted.
func (r *Runtime) enterPlanModeWithVerification(ctx context.Context, windowID string, runtimeName agentruntime.Name) error {
	fragment := planModeFragment
	if runtimeName == agentruntime.Codex {
		fragment = codexPlanModeFragment
	}
	return r.cycleModeWithVerification(ctx, windowID, fragment, "plan mode")
}

// modeVerificationError is returned by cycleModeWithVerification when the
// acknowledgement budget is exhausted without observing the target footer
// fragment. It carries the final pane capture so callers can log the full
// evidence before teardown destroys the window; the excerpt embedded in
// Error() is whitespace-collapsed and length-capped because the string
// surfaces in HTTP 500 response bodies.
type modeVerificationError struct {
	label    string
	attempts int
	lastPane string
}

func (e *modeVerificationError) Error() string {
	return fmt.Sprintf("%s not confirmed after %d BTab attempts; last footer: %s",
		e.label, e.attempts, footerExcerpt(e.lastPane))
}

// footerExcerpt renders the last few non-empty lines of a pane capture as a
// single-line, whitespace-collapsed excerpt capped at ~200 characters, safe
// to embed in error strings.
func footerExcerpt(pane string) string {
	const (
		maxExcerptLen = 200
		maxLines      = 3
	)
	var lines []string
	for _, line := range strings.Split(pane, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	excerpt := strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
	if runes := []rune(excerpt); len(runes) > maxExcerptLen {
		excerpt = string(runes[:maxExcerptLen])
	}
	return excerpt
}

// cycleModeWithVerification drives the TUI into the mode whose footer shows
// fragment, one acknowledgement-driven BTab at a time. It is the shared
// implementation behind enterPlanModeWithVerification and
// enterBypassModeWithVerification; label is the noun used in errors ("plan
// mode" / "bypass mode").
//
// The first capture happens before any BTab so the call is idempotent when
// the TUI already shows the target mode. Each attempt sends EXACTLY ONE BTab
// and then polls the pane every pollInterval for up to planModeVerifyAckWindow
// before another BTab is considered, so a slow TUI footer redraw is never
// overtaken by the next keystroke (the over-cycling behind the 2.4.1 "plan
// mode not confirmed after 6 BTab attempts" flake). If the pane is observed
// to change within the ack window without showing the fragment — the
// keystroke took effect but landed on a non-target mode — the next BTab is
// sent immediately rather than waiting out the rest of the window. The loop
// is bounded by both planModeVerifyMaxAttempts and the planModeVerifyTimeout
// global deadline, which is checked between polls, not only between attempts.
//
// On exhaustion it returns a *modeVerificationError. The "<mode> not confirmed
// after %d BTab attempts" prefix is load-bearing
// (tests/director_plan_mode_codex_kickoff_delivery_e2e.sh greps for it) and
// must not be reworded.
func (r *Runtime) cycleModeWithVerification(ctx context.Context, windowID, fragment, label string) error {
	pollInterval := r.planModePollInterval
	if pollInterval == 0 {
		pollInterval = planModeVerifyPollInterval
	}
	ackWindow := r.planModeAckWindow
	if ackWindow == 0 {
		ackWindow = planModeVerifyAckWindow
	}
	deadline := time.Now().Add(planModeVerifyTimeout)

	pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
	if err != nil {
		return fmt.Errorf("capture pane for %s check: %w", label, err)
	}
	if strings.Contains(pane, fragment) {
		return nil
	}

	attempts := 0
	for attempts < planModeVerifyMaxAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			break
		}
		if err := r.tmux.SendKey(ctx, r.projectName, windowID, "BTab"); err != nil {
			return fmt.Errorf("send BTab for %s: %w", label, err)
		}
		attempts++
		// Ack window: poll until the fragment appears, the pane visibly
		// changes, or the window expires — never past the global deadline.
		ackDeadline := time.Now().Add(ackWindow)
		for time.Now().Before(ackDeadline) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pollInterval):
			}
			next, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
			if err != nil {
				return fmt.Errorf("capture pane for %s check: %w", label, err)
			}
			changed := next != pane
			pane = next
			if strings.Contains(pane, fragment) {
				return nil
			}
			if changed {
				break
			}
		}
	}
	return &modeVerificationError{label: label, attempts: attempts, lastPane: pane}
}

// waitForComposerSettle waits for the pane to stop redrawing: it captures the
// pane every pollInterval until two consecutive captures are byte-identical,
// bounded by codexComposerSettleTimeout. It is deliberately marker-free — no
// Codex footer string is consulted — so a Codex TUI release that changes its
// footer cannot break the spawn; redraw quiescence alone is the signal.
//
// Timing out is NOT an error and capture failures are ignored: the settle
// wait is an optimisation that makes the first plan-mode BTab land on a
// stable footer; failing to settle just means mode verification behaves as it
// did before this wait existed.
func (r *Runtime) waitForComposerSettle(ctx context.Context, windowID string) {
	interval := r.composerSettlePollInterval
	if interval == 0 {
		interval = r.planModePollInterval
		if interval == 0 {
			interval = planModeVerifyPollInterval
		}
	}
	budget := r.composerSettleTimeout
	if budget == 0 {
		budget = codexComposerSettleTimeout
	}
	deadline := time.Now().Add(budget)

	prev, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
	if err != nil {
		return
	}
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		cur, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
		if err != nil {
			return
		}
		if cur == prev {
			return
		}
		prev = cur
	}
}

// startBypassPoller launches a background goroutine that periodically checks
// whether the director TUI footer is showing "bypass permissions on". If it
// finds neither plan mode nor bypass mode, it cycles BTab up to
// bypassRestoreMaxAttempts times until bypass mode is restored.
//
// The goroutine runs until ctx is cancelled. A cancel function is stored in
// r.cancelFuncs keyed by sessionID and must be removed by cancelBypassPoller
// when the session ends.
func (r *Runtime) startBypassPoller(sessionID, windowID string) {
	pollInterval := r.bypassPollInterval
	if pollInterval == 0 {
		pollInterval = bypassPollIntervalDefault
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.cancelMu.Lock()
	if r.cancelFuncs == nil {
		r.cancelFuncs = make(map[string]context.CancelFunc)
	}
	r.cancelFuncs[sessionID] = cancel
	r.cancelMu.Unlock()

	go func() {
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := r.restoreBypassOnce(ctx, windowID); errors.Is(err, tmux.ErrWindowNotFound) {
					r.cancelBypassPoller(sessionID)
					return
				}
			}
		}
	}()
}

// restoreBypassOnce performs a single bypass-restore check: captures the pane
// and, if the footer shows neither plan mode nor bypass mode, sends BTab up
// to bypassRestoreMaxAttempts times until bypass mode is confirmed.
// Returns tmux.ErrWindowNotFound when the window is gone so the caller can
// cancel the poller. All other errors are non-fatal and return nil.
func (r *Runtime) restoreBypassOnce(ctx context.Context, windowID string) error {
	// Layer 2: AnswerQuestion holds this counter while driving the AUQ form.
	// Tab transitions momentarily leave the pane without the AUQ detector match,
	// so skip BTab for the full duration of the call.
	if r.answerQuestionInflight.Load() > 0 {
		return nil
	}

	pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
	if err != nil {
		if errors.Is(err, tmux.ErrWindowNotFound) {
			return tmux.ErrWindowNotFound
		}
		return nil
	}
	if strings.Contains(pane, planModeFragment) || strings.Contains(pane, bypassModeFragment) {
		return nil
	}
	// Layer 1: skip BTab whenever an interactive form or permission prompt is on
	// screen. BTab is only safe at the normal idle TUI footer. Check both Claude
	// and Codex detectors so Codex approval dialogs are guarded too.
	if tuipending.DetectAskUserQuestionForm(pane) {
		return nil
	}
	if tuipending.DetectClaude(pane) != nil || tuipending.DetectCodex(pane) != nil || tuipending.DetectCodexQuestionForm(pane) {
		return nil
	}
	maxAttempts := r.bypassRestoreMaxAttempts
	if maxAttempts == 0 {
		maxAttempts = bypassRestoreMaxAttempts
	}
	for i := 0; i < maxAttempts; i++ {
		if err := r.tmux.SendKey(ctx, r.projectName, windowID, "BTab"); err != nil {
			return nil
		}
		pane, err = r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
		if err != nil {
			if errors.Is(err, tmux.ErrWindowNotFound) {
				return tmux.ErrWindowNotFound
			}
			return nil
		}
		if strings.Contains(pane, bypassModeFragment) {
			return nil
		}
		// Re-check for interactive forms after each BTab: a form or prompt may
		// have appeared between iterations, making further BTab sends unsafe.
		if tuipending.DetectAskUserQuestionForm(pane) {
			return nil
		}
		if tuipending.DetectClaude(pane) != nil || tuipending.DetectCodex(pane) != nil || tuipending.DetectCodexQuestionForm(pane) {
			return nil
		}
	}
	return nil
}

// cancelBypassPoller cancels and removes the bypass poller for sessionID.
func (r *Runtime) cancelBypassPoller(sessionID string) {
	r.cancelMu.Lock()
	defer r.cancelMu.Unlock()
	if cancel, ok := r.cancelFuncs[sessionID]; ok {
		cancel()
		delete(r.cancelFuncs, sessionID)
	}
}

// startTuiApprovalDetector launches a background goroutine that observes plan
// decisions. Claude uses a real ExitPlanMode tool_result; Codex uses the plan
// dialog transition plus its collaboration-mode state rows.
//
// Does nothing when convStore is nil.
func (r *Runtime) startTuiApprovalDetector(sessionID, windowID string, agent agentcfg.Agent) {
	if r.convStore == nil {
		return
	}
	pollInterval := r.tuiApprovalPollInterval
	if pollInterval == 0 {
		pollInterval = tuiApprovalPollIntervalDefault
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.cancelMu.Lock()
	if r.cancelFuncs == nil {
		r.cancelFuncs = make(map[string]context.CancelFunc)
	}
	r.cancelFuncs[sessionID+tuiApprovalDetectorKeySuffix] = cancel
	r.cancelMu.Unlock()

	go func() {
		planDialogSeen := false
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if r.detectAndRecordTuiApproval(ctx, sessionID, windowID, agent, &planDialogSeen) {
					r.cancelTuiApprovalDetector(sessionID)
					return
				}
			}
		}
	}()
}

// cancelTuiApprovalDetector cancels and removes the TUI approval detector for sessionID.
func (r *Runtime) cancelTuiApprovalDetector(sessionID string) {
	key := sessionID + tuiApprovalDetectorKeySuffix
	r.cancelMu.Lock()
	defer r.cancelMu.Unlock()
	if cancel, ok := r.cancelFuncs[key]; ok {
		cancel()
		delete(r.cancelFuncs, key)
	}
}

// detectAndRecordTuiApproval checks the family-specific approval/denial signals.
// It returns true when detection is complete and the one-shot poller may stop.
func (r *Runtime) detectAndRecordTuiApproval(ctx context.Context, sessionID, windowID string, agent agentcfg.Agent, planDialogSeen *bool) bool {
	convKey := "director:" + sessionID
	msgs, _, err := r.convStore.ListMessages(ctx, convKey, 0, 10000)
	if err != nil {
		return false
	}

	toolUseID := exitPlanModeIDWithRealResult(msgs)
	if agent.Family == agentcfg.FamilyCodex {
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return false
		}
		if tuipending.IsPlanDialog(pane) {
			*planDialogSeen = true
			return false
		}
		if !*planDialogSeen {
			return false
		}

		toolUseID = unresolvedExitPlanModeID(msgs)
		if toolUseID == "" {
			return true
		}
		switch latestCodexCollaborationMode(msgs) {
		case "plan":
			if err := r.convStore.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{{
				Role: "tool_result", ToolCallID: toolUseID,
				PayloadJSON: buildSyntheticDeclinedPlanResultPayload(toolUseID), Ts: time.Now().UTC(),
			}}); err != nil {
				_ = r.store.UpdateStatus(ctx, sessionID, "attention")
			}
			return true
		case "default":
			if err := r.convStore.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{{
				Role: "tool_result", ToolCallID: toolUseID,
				PayloadJSON: buildSyntheticPlanResultPayload(toolUseID), Ts: time.Now().UTC(),
			}}); err != nil {
				_ = r.store.UpdateStatus(ctx, sessionID, "attention")
				return true
			}
		default:
			return false
		}
	}
	if toolUseID == "" {
		return false
	}

	// Check if plan_approval is already recorded (e.g. AnswerPlan ran first).
	sessMsgs, err := r.store.Messages(ctx, sessionID, 0, 10000)
	if err != nil {
		return false
	}
	for _, m := range sessMsgs {
		if m.Type == "plan_approval" {
			return true // already handled; stop detector
		}
	}

	// Persist the TUI-observed plan_approval event.
	ts := time.Now().UTC()
	approvalPayload := json.RawMessage(fmt.Sprintf(
		`{"decision":"tui_approved","source":"tui_observed","tool_use_id":%q,"ts":%q}`,
		toolUseID, ts.Format(time.RFC3339),
	))
	if _, err := r.store.AppendMessage(ctx, sessionID, "plan_approval", approvalPayload); err != nil {
		_ = r.store.UpdateStatus(ctx, sessionID, "attention")
		return true
	}
	if err := r.store.UpdatePlanMode(ctx, sessionID, false); err != nil {
		_ = r.store.UpdateStatus(ctx, sessionID, "attention")
		return true
	}

	// Start bypass-restore poller for Yolo agents now that approval
	// is recorded and plan_mode is cleared.
	if agent.Family == agentcfg.FamilyClaude && agent.ClaudePermMode != agentruntime.ClaudePermissionAuto {
		r.startBypassPoller(sessionID, windowID)
	}

	// Deliver the post-approval side effects (Escape, composer-ready wait,
	// bypass-verify, transcript-verified reminder) now that approval is
	// committed. A failure here is not silent: it is logged and the session is
	// left in "attention" (set inside runPostApprovalSideEffects) for the user
	// to notice. The TUI-observed path has no HTTP caller to report the error
	// to, so it can only log it.
	if err := r.runPostApprovalSideEffects(ctx, sessionID, windowID, agent); err != nil {
		slog.Default().Warn("directorsess/runtime: tui-observed post-approval reminder delivery failed",
			slog.String("session_id", sessionID), slog.Any("err", err))
	}
	return true
}

func latestCodexCollaborationMode(msgs []conversation.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "collaboration_mode" {
			continue
		}
		var top struct {
			CollaborationModeKind string `json:"collaboration_mode_kind"`
			CollaborationMode     struct {
				Mode string `json:"mode"`
			} `json:"collaboration_mode"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal([]byte(msgs[i].PayloadJSON), &top) != nil {
			continue
		}
		if top.CollaborationModeKind != "" {
			return strings.ToLower(top.CollaborationModeKind)
		}
		if top.CollaborationMode.Mode != "" {
			return strings.ToLower(top.CollaborationMode.Mode)
		}
		if mode, _ := top.Payload["collaboration_mode_kind"].(string); mode != "" {
			return strings.ToLower(mode)
		}
		if collaboration, ok := top.Payload["collaboration_mode"].(map[string]any); ok {
			if mode, _ := collaboration["mode"].(string); mode != "" {
				return strings.ToLower(mode)
			}
		}
	}
	return ""
}

// countCodexCollaborationModeRows returns the number of collaboration_mode
// conversation rows in msgs. It backs the baseline-relative post-kickoff
// check in spawnCodex: world_state collaboration rows can predate the
// kickoff, so a wait must only accept rows appended AFTER the baseline was
// snapshotted.
func countCodexCollaborationModeRows(msgs []conversation.Message) int {
	count := 0
	for _, m := range msgs {
		if m.Role == "collaboration_mode" {
			count++
		}
	}
	return count
}

// waitForNewCodexCollaborationMode polls the conversation store until a
// collaboration_mode row beyond baselineCount appears, returning the mode it
// reports ("plan" / "default", lowercased), or "" when the budget expires
// with no new row. ListMessages errors are retried: ingest is asynchronous
// and a transient store hiccup must not look like missing evidence.
func (r *Runtime) waitForNewCodexCollaborationMode(ctx context.Context, convKey string, baselineCount int, budget, interval time.Duration) string {
	deadline := time.Now().Add(budget)
	for {
		msgs, _, err := r.convStore.ListMessages(ctx, convKey, 0, 10000)
		if err == nil && countCodexCollaborationModeRows(msgs) > baselineCount {
			return latestCodexCollaborationMode(msgs)
		}
		if time.Now().After(deadline) {
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(interval):
		}
	}
}

// codexDefaultModeError is returned by spawnCodex when the Codex rollout
// proves the plan-mode kickoff's turn ran in Default collaboration mode and
// the single in-process recovery attempt failed to fix it. It is a DIFFERENT
// condition from modeVerificationError ("plan mode not confirmed after N
// BTab attempts", an unconfirmed footer) — this is a proven wrong-mode turn —
// so its message is deliberately distinct and a harness can tell the two
// apart. It carries the evidence spawnCodex logs before teardown.
type codexDefaultModeError struct {
	mode     string
	lastPane string
}

func (e *codexDefaultModeError) Error() string {
	return fmt.Sprintf("codex kickoff turn confirmed in %q collaboration mode after plan-mode entry and recovery; aborting instead of persisting a Default-mode plan session; last footer: %s",
		e.mode, footerExcerpt(e.lastPane))
}

// postApprovalReminderPayload is the payload_json shape for "post_approval_reminder"
// messages: a durable record of one delivery attempt's outcome, persisted so it
// survives a daemon restart and is queryable by the RetryPostApproval retry path.
type postApprovalReminderPayload struct {
	Status  string `json:"status"` // "delivered" | "failed"
	Attempt int    `json:"attempt"`
	Ts      string `json:"ts"`
}

// runPostApprovalSideEffects delivers the post-approval sequence into the
// director tmux pane: Escape (interrupting Claude's generic post-approval
// continuation), a bounded poll for the composer to become input-ready,
// optional bypass-mode restore (Yolo only), then transcript-verified delivery
// of directorPostApproveReminder. On a swallowed send, the whole sequence is
// retried up to a bounded number of attempts.
//
// It runs on a context detached from ctx, with its own timeout, so that
// cancelling ctx (e.g. a disconnected HTTP client) after the approval
// keystroke has already made the change irreversible cannot abort recovery.
//
// Idempotent: if the reminder is already recorded as delivered — via either
// the persisted delivery record or a matching JSONL user turn — this is a
// no-op that returns nil without sending anything.
//
// Returns nil once delivery is confirmed (or was already recorded). Returns
// an error wrapping ErrReminderNotDelivered — after persisting a "failed"
// outcome and moving the session to "attention" — when every attempt is
// exhausted without a confirmed user turn.
func (r *Runtime) runPostApprovalSideEffects(ctx context.Context, sessionID, windowID string, agent agentcfg.Agent) error {
	timeout := r.postApprovalSideEffectsTimeout
	if timeout == 0 {
		timeout = postApprovalSideEffectsTimeoutDefault
	}
	detachedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	// Recorded before any delivery attempt so a later success can tell whether
	// "attention" (if still set) was caused by this mechanism specifically —
	// clearing it must not mask an unrelated attention reason.
	hadFailedReminder := r.lastReminderOutcomeFailed(detachedCtx, sessionID)

	if r.reminderAlreadyDelivered(detachedCtx, sessionID) {
		r.clearReminderAttention(detachedCtx, sessionID, hadFailedReminder)
		return nil
	}

	maxAttempts := r.postApprovalReminderMaxAttempts
	if maxAttempts == 0 {
		maxAttempts = postApprovalReminderMaxAttemptsDefault
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err := r.attemptPostApprovalReminder(detachedCtx, sessionID, windowID, agent, attempt)
		if err == nil {
			r.recordReminderOutcome(detachedCtx, sessionID, "delivered", attempt)
			r.clearReminderAttention(detachedCtx, sessionID, hadFailedReminder)
			return nil
		}
		// Keep the first (or most specific) non-context-deadline error: once
		// the outer detachedCtx budget is nearly spent, later attempts fail
		// with the uninformative "context deadline exceeded" and must not
		// overwrite an earlier, more useful cause (e.g. "claude did not
		// record a user turn after N Enter attempts").
		if lastErr == nil || (errors.Is(lastErr, context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded)) {
			lastErr = err
		}
		slog.Default().Warn("directorsess/runtime: post-approval reminder attempt failed",
			slog.String("session_id", sessionID), slog.Int("attempt", attempt), slog.Any("err", err))
	}

	// The detachedCtx delivery budget may have just expired (that is exactly
	// how attempts run out), so this bookkeeping runs under a fresh
	// short-lived context rather than the (possibly already-expired)
	// detachedCtx — otherwise both writes below fail silently and the
	// dashboard resend affordance never appears.
	cleanupTimeout := r.postApprovalCleanupTimeout
	if cleanupTimeout == 0 {
		cleanupTimeout = postApprovalCleanupTimeoutDefault
	}
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cleanupCancel()

	r.recordReminderOutcome(cleanupCtx, sessionID, "failed", maxAttempts)
	if err := r.store.UpdateStatus(cleanupCtx, sessionID, "attention"); err != nil {
		slog.Default().Warn("directorsess/runtime: mark session attention after reminder delivery failure",
			slog.String("session_id", sessionID), slog.Any("err", err))
	}
	return fmt.Errorf("%w: %v", ErrReminderNotDelivered, lastErr)
}

// lastReminderOutcomeFailed reports whether the most recently persisted
// post_approval_reminder record for this session (if any) has status
// "failed" — i.e. whether the session's current "attention" status, if set,
// is attributable to a prior reminder-delivery exhaustion rather than some
// unrelated cause. Read errors are treated as false: the safer default is
// to leave an unexplained "attention" status alone.
func (r *Runtime) lastReminderOutcomeFailed(ctx context.Context, sessionID string) bool {
	msgs, err := r.store.Messages(ctx, sessionID, 0, 10000)
	if err != nil {
		return false
	}
	failed := false
	for _, m := range msgs {
		if m.Type != "post_approval_reminder" {
			continue
		}
		var p postApprovalReminderPayload
		if json.Unmarshal(m.Payload, &p) != nil {
			continue
		}
		failed = p.Status == "failed"
	}
	return failed
}

// clearReminderAttention resets a session's status from "attention" back to
// "active" after the post-approval reminder is confirmed delivered, but only
// when hadFailedReminder shows that this specific mechanism put it into
// "attention" in the first place — an unrelated attention reason (e.g. a
// pending permission prompt) must survive a reminder retry untouched.
//
// hadFailedReminder alone is not sufficient: the most-recent-record check it
// is based on can go stale if some other condition (e.g. a pending
// AskUserQuestion) starts driving "attention" after the reminder failure was
// recorded but before this call. So before clearing, this also re-checks the
// same live signals computeWindowStatus (internal/webapi/director.go) uses to
// derive "attention" independently of the persisted status — an unresolved
// ExitPlanMode or AskUserQuestion in the conversation store, an AskUserQuestion
// form visible in the TUI pane, or a pending TUI prompt — and leaves the
// persisted status untouched if any of them currently hold, proving no newer
// competing attention condition exists rather than assuming one doesn't.
func (r *Runtime) clearReminderAttention(ctx context.Context, sessionID string, hadFailedReminder bool) {
	if !hadFailedReminder {
		return
	}
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil || sess.Status != "attention" {
		return
	}
	if r.hasCompetingAttentionCondition(ctx, sessionID) {
		return
	}
	if err := r.store.UpdateStatus(ctx, sessionID, "active"); err != nil {
		slog.Default().Warn("directorsess/runtime: reset session status after reminder delivery recovered",
			slog.String("session_id", sessionID), slog.Any("err", err))
	}
}

// ReconcileAttention self-heals a stale "attention" status: it clears a
// session's persisted status back to "active" when nothing currently
// justifies "attention" — no live pane/conversation signal
// (hasCompetingAttentionCondition) and no sticky failed-reminder cause
// (lastReminderOutcomeFailed). This covers a question, plan, or permission
// prompt answered directly in the tmux pane rather than through the
// dashboard, which otherwise leaves the persisted flag set forever since
// nothing else in the ingest path touches it.
func (r *Runtime) ReconcileAttention(ctx context.Context, sessionID string) error {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	if sess.Status != "attention" {
		return nil
	}
	if r.hasCompetingAttentionCondition(ctx, sessionID) {
		return nil
	}
	if r.lastReminderOutcomeFailed(ctx, sessionID) {
		return nil
	}
	return r.store.UpdateStatus(ctx, sessionID, "active")
}

// hasCompetingAttentionCondition reports whether some cause other than the
// post-approval reminder currently justifies the session's "attention"
// status — mirroring computeWindowStatus's steps 2-5
// (internal/webapi/director.go:747-774) so clearReminderAttention never masks
// a live condition it did not cause.
func (r *Runtime) hasCompetingAttentionCondition(ctx context.Context, sessionID string) bool {
	if r.convStore != nil {
		convKey := "director:" + sessionID
		if _, pending, err := r.convStore.FindPendingExitPlanModeID(ctx, convKey); err == nil && pending {
			return true
		}
		if _, pending, err := r.convStore.FindPendingAskUserQuestionID(ctx, convKey); err == nil && pending {
			return true
		}
	}
	if active, err := r.DetectAskUserQuestionForm(ctx, sessionID); err == nil && active {
		return true
	}
	if prompt, err := r.DetectPendingPrompt(ctx, sessionID); err == nil && prompt != nil {
		return true
	}
	return false
}

// attemptPostApprovalReminder runs one interrupt -> ready -> reminder attempt:
// interrupt Claude's automatic post-approval continuation, wait for the
// composer to become genuinely (stably) input-ready, optionally restore
// bypass mode, clear any stray reminder copy left by a prior attempt, then
// deliver directorPostApproveReminder through SendPromptVerified so the
// caller learns whether Claude actually recorded the turn rather than just
// whether the keystrokes were accepted by tmux.
//
// attempt is the 1-based whole-sequence retry counter (from
// runPostApprovalSideEffects's loop); on attempt > 1 the composer is cleared
// before pasting so retries never accumulate multiple reminder copies (AC5).
func (r *Runtime) attemptPostApprovalReminder(ctx context.Context, sessionID, windowID string, agent agentcfg.Agent, attempt int) error {
	runtimeName := runtimeNameForFamily(agent.Family)

	if runtimeName == agentruntime.Codex {
		if err := r.tmux.SendKey(ctx, r.projectName, windowID, "Escape"); err != nil {
			return fmt.Errorf("send Escape before director reminder: %w", err)
		}
	} else if err := r.sendInterruptEscape(ctx, windowID); err != nil {
		return fmt.Errorf("send Escape before director reminder: %w", err)
	}

	if err := r.waitForComposerReady(ctx, windowID, runtimeName); err != nil {
		return fmt.Errorf("wait for composer ready: %w", err)
	}
	if agent.Family == agentcfg.FamilyClaude && agent.ClaudePermMode != agentruntime.ClaudePermissionAuto {
		if err := r.enterBypassModeWithVerification(ctx, windowID); err != nil {
			// Best-effort, per the pre-existing behaviour this hardening
			// preserves (AC7): a bypass step that never confirms still results
			// in the reminder being attempted.
			slog.Default().Warn("directorsess/runtime: enter bypass mode before director reminder", slog.Any("err", err))
		}
	}

	if runtimeName == agentruntime.Claude && attempt > 1 {
		if err := r.ensureComposerClear(ctx, windowID); err != nil {
			return fmt.Errorf("clear stale reminder copy: %w", err)
		}
	}

	baseline := time.Now()
	deadline := r.postApprovalVerifyDeadline
	if deadline == 0 {
		deadline = postApprovalVerifyDeadlineDefault
	}
	verify := func(vctx context.Context) (bool, error) {
		return r.verifyReminderTurn(vctx, sessionID, runtimeName, baseline, deadline)
	}
	return r.tmux.SendPromptVerified(ctx, r.projectName, windowID, directorPostApproveReminder, verify)
}

// sendInterruptEscape sends the Escape keystroke that interrupts Claude's
// automatic post-approval continuation. The approval Enter and this Escape
// can race: if Claude has not yet started generating when Escape is sent,
// there is nothing to interrupt and the keystroke is swallowed, letting
// generation start unimpeded a few seconds later. To close that race, this
// briefly watches for generation to become observable shortly after a
// no-op-looking first Escape, and sends a second Escape if it does.
func (r *Runtime) sendInterruptEscape(ctx context.Context, windowID string) error {
	pane, _ := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
	wasWorking := tuipending.DetectClaudeComposerState(pane).Working

	if err := r.tmux.SendKey(ctx, r.projectName, windowID, "Escape"); err != nil {
		return err
	}
	if wasWorking {
		// Generation was already observably in flight, so this Escape had
		// something real to interrupt.
		return nil
	}

	window := r.postApprovalEscapeObserveWindow
	if window == 0 {
		window = postApprovalEscapeObserveWindowDefault
	}
	interval := r.postApprovalEscapeObservePollInterval
	if interval == 0 {
		interval = postApprovalEscapeObservePollIntervalDefault
	}
	deadline := time.Now().Add(window)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
		if err != nil {
			continue
		}
		if tuipending.DetectClaudeComposerState(pane).Working {
			// Generation started after the first (swallowed) Escape —
			// interrupt it for real now.
			return r.tmux.SendKey(ctx, r.projectName, windowID, "Escape")
		}
	}
	return nil
}

// ensureComposerClear confirms the composer no longer holds a stray copy of
// the reminder left over from a previous whole-sequence attempt, clearing it
// with Escape (which dismisses composer draft text once idle, the same key
// used to interrupt generation) when needed. Bounded so a composer that
// stubbornly keeps redisplaying the stale text does not loop forever.
//
// This is only ever called once waitForComposerReady has already confirmed
// the composer is genuinely idle, so any non-empty draft found here can only
// be a stray copy left by a prior failed paste — there is no legitimate
// competing content it could be confused with. It therefore does not try to
// match the draft against the reminder's paste-verification needle
// (conversation.PasteNeedle): that needle is the tail of the prompt's last
// line, which for a real reminder-length paste lands on a wrapped
// continuation row below the "❯" glyph row rather than on the glyph row
// itself, so a same-line substring match against it can silently miss a
// genuine stale copy and let duplicates accumulate (the exact failure this
// function exists to prevent). Treating any non-empty draft as stale avoids
// depending on capturing and reassembling wrapped continuation rows at all.
func (r *Runtime) ensureComposerClear(ctx context.Context, windowID string) error {
	const maxClearAttempts = 3
	interval := r.postApprovalReadyPollInterval
	if interval == 0 {
		interval = postApprovalReadyPollIntervalDefault
	}
	for i := 0; i < maxClearAttempts; i++ {
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
		if err != nil {
			return err
		}
		text, present := tuipending.ClaudeComposerContent(pane)
		if !present || text == "" {
			return nil
		}
		if err := r.tmux.SendKey(ctx, r.projectName, windowID, "Escape"); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return fmt.Errorf("composer still shows a stale reminder copy after %d clear attempts", maxClearAttempts)
}

// waitForComposerReady polls the pane until it shows genuine, stable
// readiness: for Claude, tuipending.ClaudeComposerIdle held across several
// consecutive polls (no active-generation signal AND the composer present —
// a single poll can fire in the transient gap between two tool calls); for
// codex, the simpler pre-existing marker-presence check. Returns an error
// when the timeout budget is exhausted.
func (r *Runtime) waitForComposerReady(ctx context.Context, windowID string, runtimeName agentruntime.Name) error {
	interval := r.postApprovalReadyPollInterval
	if interval == 0 {
		interval = postApprovalReadyPollIntervalDefault
	}
	timeout := r.postApprovalReadyTimeout
	if timeout == 0 {
		timeout = postApprovalReadyTimeoutDefault
	}
	stablePolls := r.postApprovalReadyStablePolls
	if stablePolls == 0 {
		stablePolls = postApprovalReadyStablePollsDefault
	}
	deadline := time.Now().Add(timeout)

	ready := func(pane string) bool {
		if runtimeName == agentruntime.Codex {
			return strings.Contains(pane, codexComposerReadyMarker)
		}
		return tuipending.ClaudeComposerIdle(pane)
	}

	consecutive := 0
	for {
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
		if err == nil && ready(pane) {
			consecutive++
			if consecutive >= stablePolls {
				return nil
			}
		} else {
			consecutive = 0
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("composer not ready after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// verifyReminderTurn reports whether the post-approval reminder was recorded as
// a user turn at or after baseline. Codex rollouts cannot be told apart by
// project directory, so Codex checks the events captured for this session;
// only without a conversation store does it fall back to searching by directory.
func (r *Runtime) verifyReminderTurn(ctx context.Context, sessionID string, runtimeName agentruntime.Name, baseline time.Time, deadline time.Duration) (bool, error) {
	if runtimeName == agentruntime.Codex && r.convStore != nil {
		return r.waitForCodexFollowup(ctx, "director:"+sessionID, baseline, directorPostApproveReminder, false, deadline)
	}
	return r.verifyUserTurn(ctx, runtimeName, baseline, conversation.PasteNeedle(directorPostApproveReminder), deadline)
}

// verifyUserTurn delegates to verifyUserTurnFn when injected by tests,
// otherwise to the family-specific JSONL verifier against r.projectDir.
func (r *Runtime) verifyUserTurn(ctx context.Context, runtimeName agentruntime.Name, baseline time.Time, needle string, deadline time.Duration) (bool, error) {
	fn := r.verifyUserTurnFn
	if fn == nil {
		fn = userTurnVerifierForRuntime(runtimeName)
	}
	return fn(ctx, r.projectDir, baseline, needle, deadline)
}

// verifyClaudeSessionUserTurn delegates to verifyClaudeSessionUserTurnFn when
// injected by tests, otherwise to conversation.WaitForClaudeSessionUserTurn.
func (r *Runtime) verifyClaudeSessionUserTurn(ctx context.Context, cwd, claudeSessionID string, baseline time.Time, needle string, deadline time.Duration) (bool, error) {
	fn := r.verifyClaudeSessionUserTurnFn
	if fn == nil {
		fn = conversation.WaitForClaudeSessionUserTurn
	}
	return fn(ctx, cwd, claudeSessionID, baseline, needle, deadline)
}

func userTurnVerifierForRuntime(runtimeName agentruntime.Name) func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
	if runtimeName == agentruntime.Codex {
		return conversation.WaitForCodexUserTurn
	}
	return conversation.WaitForUserTurn
}

// reminderAlreadyDelivered reports whether the post-approval reminder has
// already been delivered for sessionID, checking both the persisted delivery
// record (messages of type "post_approval_reminder" with status "delivered")
// and, as a fallback covering a crash between send and persist, a direct scan
// of the transcript for the reminder (see verifyReminderTurn). Either signal is
// sufficient — this is a best-effort no-op guard, not a source of truth, so
// read errors are treated as "not yet delivered" rather than propagated.
//
// The JSONL fallback is scoped to this session's StartedAt as the baseline:
// conversation.WaitForUserTurn matches any transcript file modified at or
// after the baseline, so a zero baseline would match a reminder delivered by
// an older, unrelated session in the same project directory and make every
// later session's delivery incorrectly no-op.
func (r *Runtime) reminderAlreadyDelivered(ctx context.Context, sessionID string) bool {
	session, sessionErr := r.store.Get(ctx, sessionID)
	if msgs, err := r.store.Messages(ctx, sessionID, 0, 10000); err == nil {
		for _, m := range msgs {
			if m.Type != "post_approval_reminder" {
				continue
			}
			var p postApprovalReminderPayload
			if json.Unmarshal(m.Payload, &p) == nil && p.Status == "delivered" {
				return true
			}
		}
	}
	if sessionErr != nil {
		// No session row to scope the scan to: treat as not-yet-delivered
		// rather than risk matching an unrelated session's transcript.
		return false
	}
	runtimeName := agentruntime.Claude
	if agent, ok := r.registry.Get(session.AgentName); ok {
		runtimeName = runtimeNameForFamily(agent.Family)
	}
	ok, err := r.verifyReminderTurn(ctx, sessionID, runtimeName, session.StartedAt, postApprovalIdempotencyCheckDeadline)
	return err == nil && ok
}

func runtimeNameForFamily(family agentcfg.Family) agentruntime.Name {
	if family == agentcfg.FamilyCodex {
		return agentruntime.Codex
	}
	return agentruntime.Claude
}

// recordReminderOutcome persists a "post_approval_reminder" message recording
// one delivery outcome (status, attempt count, timestamp). Best-effort: a
// persist failure is logged, not propagated, since the tmux-side outcome has
// already happened by the time this is called.
func (r *Runtime) recordReminderOutcome(ctx context.Context, sessionID, status string, attempt int) {
	payload, err := json.Marshal(postApprovalReminderPayload{
		Status:  status,
		Attempt: attempt,
		Ts:      time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		slog.Default().Warn("directorsess/runtime: marshal post_approval_reminder payload", slog.Any("err", err))
		return
	}
	if _, err := r.store.AppendMessage(ctx, sessionID, "post_approval_reminder", payload); err != nil {
		slog.Default().Warn("directorsess/runtime: persist post_approval_reminder outcome",
			slog.String("session_id", sessionID), slog.String("status", status), slog.Any("err", err))
	}
}

// directorEnv returns the tmux env map for a spawned director window: it
// stamps email as the bd card author (when present) and always propagates
// webAddr via ORCHA_WEB_ADDR so the pretooluse hook process, which has no
// access to daemon CLI flags, can discover the daemon's web address.
func directorEnv(email, webAddr string) map[string]string {
	env := make(map[string]string, 3)
	if email != "" {
		env["GIT_AUTHOR_EMAIL"] = email
		env["BDD_ACTOR"] = email
	}
	if webAddr != "" {
		env["ORCHA_WEB_ADDR"] = webAddr
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

// rolePromptForKind returns the standing role prompt for a session kind, or ""
// when the kind has none. A bug_report session is briefed entirely by its
// kickoff message; the Director prompt (plan first, create cards, hand off)
// would contradict it. Every other kind, including an empty one, is a director.
//
// Prompts are embedded at build time via go:embed (internal/prompts), so
// editing prompts/director.md requires a rebuild to take effect.
func rolePromptForKind(kind string) string {
	if kind == KindBugReport {
		return ""
	}
	return strings.TrimRight(prompts.Director, "\n")
}

// Spawn opens a fresh tmux window for session, starts vanilla claude TUI, wires
// conversation capture via the shared conversation.Store, and delivers the
// kickoff prompt via tmux send-keys after the window is up.
//
// Only FamilyClaude agents are wired; for any other family Spawn returns
// ErrRuntimeUnsupported without creating a window.
//
// Claude invocation:
//
//	claude [--model M] [--effort E] \
//	       [--dangerously-skip-permissions | --permission-mode acceptEdits | --permission-mode plan] \
//	       --session-id <uuid> \
//	       [--append-system-prompt <rolePrompt and/or planModeAddendum>]
//
// The role prompt depends on session.Kind (see rolePromptForKind): director
// sessions get the Director prompt, bug_report sessions get none because their
// whole brief is the kickoff message. With no role prompt and no plan mode the
// --append-system-prompt flag is omitted entirely.
//
// When planMode is true, the permission flag is chosen by agent type:
//   - ClaudePermissionAuto:          --permission-mode plan
//   - Yolo (default):     --dangerously-skip-permissions
//
// Yolo plan-mode sessions launch with --dangerously-skip-permissions
// so bypass-permissions mode stays in the Shift+Tab cycle. After the TUI is
// ready, enterPlanModeWithVerification (BTab loop) switches the footer to
// "plan mode on". The post-plan steady state (bypass-permissions) is restored
// after orcha records a plan_approval event — the bypass-restore poller does
// not start until that event is written. For ClaudePermissionAuto agents in
// plan mode, no BTab verification is done at startup.
//
// No --print, --output-format, or --input-format flags are passed. The director
// runs as a regular interactive TUI session so multi-turn, AskUserQuestion,
// ExitPlanMode, and tmux-attach all work correctly.
//
// Conversation capture binds directly to <uuid>.jsonl (the transcript name
// Claude Code derives from --session-id), so no heuristic discovery
// (first-event timestamp, mtime, or grace window) is needed for sessions
// spawned by this code path. The conversation key is "director:<sessionID>"
// so director sessions and bd-issue card IDs never collide.
//
// The kickoff message is persisted to directorsess.Store BEFORE being delivered
// via SendPrompt so the UI sees it immediately. When planMode is true, the
// stored text is prefixed with "Plan Mode\n\n" (UI metadata; the actual text
// sent to claude is always the undecorated initialPrompt).
func (r *Runtime) Spawn(ctx context.Context, session Session, initialPrompt string, planMode bool) error {
	agent, ok := r.registry.Get(session.AgentName)
	if !ok {
		return fmt.Errorf("directorsess/runtime: agent %q not found in registry", session.AgentName)
	}
	if agent.Family == agentcfg.FamilyCodex {
		return r.spawnCodex(ctx, session, agent, initialPrompt, planMode)
	}
	if agent.Family != agentcfg.FamilyClaude {
		return ErrRuntimeUnsupported
	}

	windowName := "director-" + session.ID

	// Build vanilla TUI argv — no --print, no stream-json flags.
	args := []string{agentruntime.Claude.Command()}
	if strings.TrimSpace(agent.Model) != "" {
		args = append(args, "--model", strings.TrimSpace(agent.Model))
	}
	if strings.TrimSpace(agent.Effort) != "" {
		args = append(args, "--effort", strings.TrimSpace(agent.Effort))
	}
	switch {
	case planMode && agent.ClaudePermMode == agentruntime.ClaudePermissionAuto:
		args = append(args, "--permission-mode", "plan")
	case agent.ClaudePermMode == agentruntime.ClaudePermissionAuto:
		args = append(args, "--permission-mode", "acceptEdits")
	default: // Yolo, plan or non-plan
		args = append(args, "--dangerously-skip-permissions")
	}

	// Generate a UUID for --session-id up front so orcha can bind the
	// transcript deterministically to <uuid>.jsonl instead of guessing from
	// cwd + timing heuristics. Persisted before the window is created so a
	// PreToolUse hook event arriving during startup can already be validated
	// against it.
	claudeSessionID := uuid.NewString()
	if err := r.store.SetClaudeSessionID(ctx, session.ID, claudeSessionID); err != nil {
		return fmt.Errorf("directorsess/runtime: persist claude session id: %w", err)
	}
	args = append(args, "--session-id", claudeSessionID)

	var sysPromptParts []string
	if rolePrompt := rolePromptForKind(session.Kind); rolePrompt != "" {
		sysPromptParts = append(sysPromptParts, rolePrompt)
	}
	if planMode {
		sysPromptParts = append(sysPromptParts, "## Plan Mode\n\nThis session is in Plan Mode. Do not modify the codebase, edit files, or run state-changing commands. Produce a plan only and wait for the user to approve it before taking any action.")
	}
	if len(sysPromptParts) > 0 {
		args = append(args, "--append-system-prompt", strings.Join(sysPromptParts, "\n\n"))
	}

	// Sample captureBaseline BEFORE creating the window so claude's JSONL file
	// discovery does not reject files written before RegisterWindowCapture returns.
	captureBaseline := time.Now()

	windowID, err := r.tmux.NewWindow(ctx, r.projectName, windowName, r.projectDir, args, directorEnv(session.UserEmail, r.webAddr))
	if err != nil {
		return fmt.Errorf("directorsess/runtime: new window: %w", err)
	}

	if err := r.store.UpdateTmuxWindow(ctx, session.ID, windowID); err != nil {
		_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
		return fmt.Errorf("directorsess/runtime: update tmux window: %w", err)
	}

	// Wire conversation capture for this director session. claudeSessionID is
	// known up front, so capture resolves directly to <uuid>.jsonl with no
	// heuristic discovery.
	convKey := "director:" + session.ID
	r.tmux.RegisterWindowCapture(ctx, r.projectName, windowID, agentruntime.Claude, convKey,
		"Director "+session.ID, "Director session "+session.ID, r.projectDir, captureBaseline, claudeSessionID)

	// Wait for the TUI banner before sending the kickoff so the prompt is not
	// lost to an unready stdin.
	if err := r.waitForReady(ctx, windowID); err != nil {
		r.rollbackCapture(ctx, windowID)
		_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
		return fmt.Errorf("directorsess/runtime: wait for claude TUI ready: %w", err)
	}
	// Settle delay: TUI input handler finalises state asynchronously after the
	// banner appears; 100 ms gives MCP/tool init time to complete before the
	// kickoff prompt arrives.
	time.Sleep(postReadySettleDelay)

	// For Yolo agents in plan mode, verify plan mode via pane scrape
	// with retries rather than a blind BTab, which is unreliable across versions.
	if planMode && agent.ClaudePermMode != agentruntime.ClaudePermissionAuto {
		if err := r.enterPlanModeWithVerification(ctx, windowID, agentruntime.Claude); err != nil {
			r.rollbackCapture(ctx, windowID)
			_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
			return fmt.Errorf("directorsess/runtime: %w", err)
		}
	}

	// Persist the kickoff user message BEFORE delivering it so the UI sees it
	// immediately. storedText carries the Plan Mode prefix (UI metadata only).
	storedText := initialPrompt
	if planMode {
		storedText = "Plan Mode\n\n" + initialPrompt
	}
	payload, _ := json.Marshal(storedText)
	if _, err := r.doAppendMessage(ctx, session.ID, "user", json.RawMessage(payload), time.Now()); err != nil {
		directorobs.RecordCaptureFailure(slog.Default(),
			"director.capture.persist_failed",
			slog.String("session_id", session.ID),
			slog.String("message_type", "user"),
			slog.Any("err", err),
		)
	}

	kickoffBaseline := time.Now()
	kickoffNeedle := conversation.PasteNeedle(initialPrompt)
	kickoffVerify := func(vctx context.Context) (bool, error) {
		return r.verifyClaudeSessionUserTurn(vctx, r.projectDir, claudeSessionID, kickoffBaseline, kickoffNeedle, kickoffVerifyDeadlineDefault)
	}
	if err := r.tmux.SendPromptVerified(ctx, r.projectName, windowID, initialPrompt, kickoffVerify); err != nil {
		r.rollbackCapture(ctx, windowID)
		_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
		return fmt.Errorf("directorsess/runtime: send initial prompt: %w", err)
	}

	// For non-plan-mode Yolo sessions, start the bypass-restore poller
	// immediately. For plan-mode sessions the poller is deferred: it starts only
	// after orcha records a plan_approval event (via AnswerPlan or the TUI-observed
	// approval detector), preventing the TUI from being pushed into bypass-permissions
	// before the user has approved the plan.
	if agent.ClaudePermMode != agentruntime.ClaudePermissionAuto && !planMode {
		r.startBypassPoller(session.ID, windowID)
	}

	// For plan-mode sessions, start the TUI-observed approval detector. It polls
	// the conversation store for a real (non-synthetic) ExitPlanMode tool_result
	// and, when found, records the plan_approval audit event and starts the bypass
	// poller for Yolo agents.
	if planMode {
		r.startTuiApprovalDetector(session.ID, windowID, *agent)
	}

	return nil
}

// confirmCodexPlanModeProof is the post-kickoff plan-mode state machine for a
// plan-mode Codex spawn. It waits for the rollout to prove the first turn's
// actual collaboration mode via a NEW collaboration_mode conversation row
// (baseline-relative: rows that already existed before the kickoff was
// delivered neither satisfy nor fail the check).
//
//   - "plan"    -> success.
//   - "default" -> exactly ONE in-process recovery attempt (re-baseline,
//     interrupt, wait for composer ready, re-enter plan mode, re-send the
//     kickoff, wait again). The retry wait follows the same rules as the
//     first wait: a second "default" observation — or any recovery-step
//     failure — fails the spawn with a *codexDefaultModeError instead of
//     letting the session persist planMode:true for a Default-mode turn,
//     while a missing retry row is inconclusive and lets the spawn succeed.
//   - no new row inside the budget -> INCONCLUSIVE: a warning is logged and
//     the spawn succeeds. Rollout ingest latency must never become a false
//     spawn failure; this asymmetry is deliberate.
//
// baseline/baselineErr are the collaboration-mode row count snapshotted
// BEFORE the kickoff was delivered (see spawnCodex). A nil convStore (tests
// that do not wire capture) or a failed baseline read is treated as
// inconclusive, never a failure.
func (r *Runtime) confirmCodexPlanModeProof(ctx context.Context, sessionID, windowID, kickoff string, baseline int, baselineErr error) error {
	if r.convStore == nil {
		slog.Default().Warn("directorsess/runtime: no conversation store wired; skipping post-kickoff collaboration-mode confirmation",
			slog.String("session_id", sessionID))
		return nil
	}
	if baselineErr != nil {
		slog.Default().Warn("directorsess/runtime: could not snapshot collaboration-mode baseline; skipping post-kickoff confirmation",
			slog.String("session_id", sessionID), slog.Any("err", baselineErr))
		return nil
	}
	budget := r.kickoffModeConfirmTimeout
	if budget == 0 {
		budget = codexKickoffModeConfirmTimeout
	}
	interval := r.kickoffModeConfirmPollInterval
	if interval == 0 {
		interval = codexKickoffModeConfirmPollInterval
	}
	convKey := "director:" + sessionID

	mode := r.waitForNewCodexCollaborationMode(ctx, convKey, baseline, budget, interval)
	switch mode {
	case "plan":
		return nil
	case "default":
		slog.Default().Warn("directorsess/runtime: codex kickoff turn running in Default mode despite plan-mode entry; attempting one recovery",
			slog.String("session_id", sessionID), slog.String("window_id", windowID), slog.String("observed_mode", mode))
	default:
		// "" — no new row inside the budget: inconclusive, not a failure.
		slog.Default().Warn("directorsess/runtime: no collaboration_mode rollout row observed within budget; letting spawn succeed",
			slog.String("session_id", sessionID), slog.String("window_id", windowID), slog.Duration("budget", budget))
		return nil
	}

	// Re-baseline BEFORE the recovery re-send so the re-sent kickoff's row is
	// the next one beyond the baseline even if ingest is faster than the
	// snapshot.
	baseline2, err := r.collabModeBaseline(ctx, convKey)
	if err != nil {
		pane, captureErr := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
		if captureErr != nil {
			pane = fmt.Sprintf("<pane capture failed: %v>", captureErr)
		}
		slog.Default().Error("director.spawn.default_mode_turn",
			slog.String("session_id", sessionID), slog.String("window_id", windowID),
			slog.String("observed_mode", mode), slog.String("last_pane", pane),
			slog.Any("recovery_err", err))
		return &codexDefaultModeError{mode: mode, lastPane: pane}
	}
	if err := r.recoverCodexPlanMode(ctx, windowID, kickoff); err != nil {
		pane, captureErr := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
		if captureErr != nil {
			pane = fmt.Sprintf("<pane capture failed: %v>", captureErr)
		}
		slog.Default().Error("director.spawn.default_mode_turn",
			slog.String("session_id", sessionID),
			slog.String("window_id", windowID),
			slog.String("observed_mode", mode),
			slog.String("last_pane", pane),
			slog.Any("recovery_err", err),
		)
		return &codexDefaultModeError{mode: mode, lastPane: pane}
	}
	mode2 := r.waitForNewCodexCollaborationMode(ctx, convKey, baseline2, budget, interval)
	switch mode2 {
	case "plan":
		return nil
	case "default":
		// The retry was PROVEN to run in Default mode again: fall through to
		// the failure path below.
	default:
		// "" — no new row inside the budget after the recovery re-send:
		// inconclusive, not a failure (same asymmetry as the first wait —
		// ingest latency must never kill a window on its own).
		slog.Default().Warn("directorsess/runtime: no collaboration_mode rollout row observed after recovery; letting spawn succeed",
			slog.String("session_id", sessionID),
			slog.String("window_id", windowID),
			slog.Duration("budget", budget),
		)
		return nil
	}

	// The retry is proven wrong-mode. Capture the evidence, log it, and fail
	// the spawn so session creation errors instead of persisting
	// planMode:true for a turn that ran in Default. The message is
	// deliberately distinct from modeVerificationError's load-bearing
	// "plan mode not confirmed after %d BTab attempts" prefix.
	pane, captureErr := r.tmux.CapturePane(ctx, r.projectName, windowID, directorReadyCaptureLines)
	if captureErr != nil {
		pane = fmt.Sprintf("<pane capture failed: %v>", captureErr)
	}
	slog.Default().Error("director.spawn.default_mode_turn",
		slog.String("session_id", sessionID),
		slog.String("window_id", windowID),
		slog.String("observed_mode", mode2),
		slog.String("last_pane", pane),
	)
	return &codexDefaultModeError{mode: mode2, lastPane: pane}
}

// collabModeBaseline snapshots the current count of collaboration_mode rows
// for convKey. A read error is returned so the caller can treat the whole
// confirmation as inconclusive rather than guessing.
func (r *Runtime) collabModeBaseline(ctx context.Context, convKey string) (int, error) {
	msgs, _, err := r.convStore.ListMessages(ctx, convKey, 0, 10000)
	if err != nil {
		return 0, err
	}
	return countCodexCollaborationModeRows(msgs), nil
}

// recoverCodexPlanMode performs the single recovery attempt for a Default-mode
// kickoff turn: interrupt the turn, wait for the composer to be idle again,
// re-enter plan mode (the same acknowledgement-driven BTab verification used
// at spawn), and re-send the kickoff. Every step failure aborts recovery; the
// caller decides the final verdict by observing a NEW collaboration_mode row
// for the re-sent kickoff.
func (r *Runtime) recoverCodexPlanMode(ctx context.Context, windowID, kickoff string) error {
	if err := r.sendInterruptEscape(ctx, windowID); err != nil {
		return fmt.Errorf("interrupt default-mode turn: %w", err)
	}
	if err := r.waitForComposerReady(ctx, windowID, agentruntime.Codex); err != nil {
		return fmt.Errorf("composer not ready after interrupt: %w", err)
	}
	if err := r.enterPlanModeWithVerification(ctx, windowID, agentruntime.Codex); err != nil {
		return fmt.Errorf("re-enter plan mode: %w", err)
	}
	if err := r.tmux.SendPrompt(ctx, r.projectName, windowID, kickoff); err != nil {
		return fmt.Errorf("re-send kickoff: %w", err)
	}
	return nil
}

// spawnCodex opens a fresh tmux window for a codex-family director session.
//
// Non-plan sessions retain KickoffAtLaunch. Plan sessions launch bare, enter
// Codex's Plan collaboration mode via BTab, and only then receive the kickoff
// through the composer.
//
// The kickoff is the session kind's role prompt (see rolePromptForKind), a
// "---" separator and initialPrompt. Kinds without a role prompt (bug_report)
// receive initialPrompt alone. Every kickoff ends with the session's
// conversation.CodexSessionMarker line.
func (r *Runtime) spawnCodex(ctx context.Context, session Session, agent *agentcfg.Agent, initialPrompt string, planMode bool) error {
	windowName := "director-" + session.ID

	// Prepend the role prompt as a preamble since codex has no
	// --append-system-prompt flag. The separator makes the boundary unambiguous.
	codexKickoff := initialPrompt
	if rolePrompt := rolePromptForKind(session.Kind); rolePrompt != "" {
		codexKickoff = rolePrompt + "\n\n---\n\n" + initialPrompt
	}
	// The marker binds this session to its own rollout. It goes last so the
	// role prompt stays an identical, cacheable prefix across sessions.
	codexKickoff += "\n\n" + conversation.CodexSessionMarker(session.ID)

	opts := agentruntime.LaunchOptions{
		CodexPermMode: agent.CodexPermMode,
		Model:         agent.Model,
		Effort:        agent.Effort,
	}
	launchKickoff := codexKickoff
	if planMode {
		launchKickoff = ""
	}
	args := agentruntime.Codex.LaunchArgs(launchKickoff, opts)

	// Sample captureBaseline BEFORE creating the window so codex's JSONL file
	// discovery does not reject files written before RegisterWindowCapture returns.
	captureBaseline := time.Now()
	// The kickoff row is saved after delivery, so it carries the time just
	// before it: the launch itself, or the composer send in plan mode.
	deliveredAt := captureBaseline

	windowID, err := r.tmux.NewWindow(ctx, r.projectName, windowName, r.projectDir, args, directorEnv(session.UserEmail, r.webAddr))
	if err != nil {
		return fmt.Errorf("directorsess/runtime: new window: %w", err)
	}

	if err := r.store.UpdateTmuxWindow(ctx, session.ID, windowID); err != nil {
		_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
		return fmt.Errorf("directorsess/runtime: update tmux window: %w", err)
	}

	// Wire conversation capture for this director session.
	convKey := "director:" + session.ID
	r.tmux.RegisterWindowCapture(ctx, r.projectName, windowID, agentruntime.Codex, convKey,
		"Director "+session.ID, "Director session "+session.ID, r.projectDir, captureBaseline, session.ID)

	if err := r.waitForReadyRuntime(ctx, windowID, agentruntime.Codex); err != nil {
		r.rollbackCapture(ctx, windowID)
		_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
		return fmt.Errorf("directorsess/runtime: wait for codex ready: %w", err)
	}

	if planMode {
		// Let the Codex TUI finish its initial redraw before the first BTab so
		// plan-mode verification observes a stable footer rather than racing
		// the composer's startup repaints. Marker-free by design; a settle
		// timeout is not an error (see waitForComposerSettle).
		r.waitForComposerSettle(ctx, windowID)
		if err := r.enterPlanModeWithVerification(ctx, windowID, agentruntime.Codex); err != nil {
			// The teardown below destroys the pane holding the useful final
			// state; persist the evidence first so a failed spawn is
			// diagnosable from the daemon log alone.
			var modeErr *modeVerificationError
			if errors.As(err, &modeErr) {
				slog.Default().Error("director.spawn.plan_mode_unconfirmed",
					slog.String("session_id", session.ID),
					slog.String("window_id", windowID),
					slog.Int("btab_attempts", modeErr.attempts),
					slog.String("last_pane", modeErr.lastPane),
				)
			}
			r.rollbackCapture(ctx, windowID)
			_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
			return fmt.Errorf("directorsess/runtime: %w", err)
		}
		// Re-confirm the plan-mode footer immediately before the kickoff:
		// between enterPlanModeWithVerification's success and this point the
		// TUI could still revert (e.g. a late initialization repaint), and the
		// kickoff must never be sent into a Default-mode composer. Idempotent
		// — when the fragment is present no additional BTab is sent.
		if err := r.enterPlanModeWithVerification(ctx, windowID, agentruntime.Codex); err != nil {
			var modeErr *modeVerificationError
			if errors.As(err, &modeErr) {
				slog.Default().Error("director.spawn.plan_mode_unconfirmed",
					slog.String("session_id", session.ID),
					slog.String("window_id", windowID),
					slog.Int("btab_attempts", modeErr.attempts),
					slog.String("last_pane", modeErr.lastPane),
				)
			}
			r.rollbackCapture(ctx, windowID)
			_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
			return fmt.Errorf("directorsess/runtime: reconfirm plan mode before kickoff: %w", err)
		}
		// Snapshot the collaboration-mode row count BEFORE the kickoff is
		// delivered: the post-kickoff wait must only accept rows appended
		// after this baseline (world_state rows can predate the kickoff, and
		// ingest can also race ahead of a post-send snapshot).
		collabBaseline, collabBaselineErr := 0, error(nil)
		if r.convStore != nil {
			collabBaseline, collabBaselineErr = r.collabModeBaseline(ctx, convKey)
		}
		deliveredAt = time.Now()
		if err := r.tmux.SendPrompt(ctx, r.projectName, windowID, codexKickoff); err != nil {
			r.rollbackCapture(ctx, windowID)
			_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
			return fmt.Errorf("directorsess/runtime: send initial prompt: %w", err)
		}
		// Prove the turn's actual collaboration mode from the rollout, not
		// from pane text; recover once on a proven Default-mode turn, fail on
		// a failed recovery, and succeed on missing evidence (see
		// confirmCodexPlanModeProof).
		if err := r.confirmCodexPlanModeProof(ctx, session.ID, windowID, codexKickoff, collabBaseline, collabBaselineErr); err != nil {
			r.rollbackCapture(ctx, windowID)
			_ = r.tmux.KillWindow(ctx, r.projectName, windowID)
			return fmt.Errorf("directorsess/runtime: %w", err)
		}
	}

	// Persist the user-visible kickoff (without the preamble) to the store so
	// the UI can display it, consistent with the Claude path.
	payload, _ := json.Marshal(initialPrompt)
	if _, err := r.doAppendMessage(ctx, session.ID, "user", json.RawMessage(payload), deliveredAt); err != nil {
		directorobs.RecordCaptureFailure(slog.Default(),
			"director.capture.persist_failed",
			slog.String("session_id", session.ID),
			slog.String("message_type", "user"),
			slog.Any("err", err),
		)
	}

	if planMode {
		r.startTuiApprovalDetector(session.ID, windowID, *agent)
	}

	return nil
}

// SendPrompt delivers a follow-up prompt to the running TUI and records
// it as a user message in the store.
//
// When planMode is true, the stored text is prefixed with "Plan Mode\n\n" so
// the chat UI can render the Plan Mode pill on the user bubble. The prefix is
// NOT forwarded to the runtime — only the original text is sent.
//
// When planMode is true, SendPrompt re-enters plan mode in the TUI before
// delivering the prompt, completing a full re-plan cycle:
//  1. If transitioning from non-plan-mode (sess.PlanMode==false), cancel the
//     bypass-restore poller so it does not fight the BTab cycle.
//  2. Call enterPlanModeWithVerification (idempotent BTab loop). If verification
//     fails, return the error immediately — do NOT deliver the prompt or store
//     the message.
//  3. If transitioning, update the store plan_mode to true and re-arm the
//     one-shot TUI approval detector.
func (r *Runtime) SendPrompt(ctx context.Context, sessionID, text string, planMode bool) error {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}
	agent, agentFound := r.registry.Get(sess.AgentName)
	isCodex := agentFound && agent.Family == agentcfg.FamilyCodex
	if !agentFound || agent.Family == agentcfg.FamilyClaude {
		// Claude's usage-limit menu swallows typed text; close it first so the
		// prompt (e.g. the usage-limit Continue button's) reaches the composer.
		if err := r.dismissClaudeQuotaMenu(ctx, sess.TmuxWindow); err != nil {
			return err
		}
	}
	if planMode {
		transitioning := !sess.PlanMode
		runtimeName := agentruntime.Claude
		if isCodex {
			runtimeName = agentruntime.Codex
		}

		if transitioning {
			// Cancel the bypass-restore poller first so it cannot send BTab toward
			// bypass mode while enterPlanModeWithVerification is cycling BTab toward
			// plan mode.
			r.cancelBypassPoller(sessionID)
		}

		// Idempotent: returns immediately when the pane already shows "plan mode on".
		// On failure, abort — never execute a prompt the user intended to be planned.
		if err := r.enterPlanModeWithVerification(ctx, sess.TmuxWindow, runtimeName); err != nil {
			return fmt.Errorf("directorsess/runtime: re-enter plan mode: %w", err)
		}

		if transitioning {
			// Restore store-level plan_mode so the dashboard banner gating
			// (planModeRef.current) and AnswerPlan side-effects work on the next approval.
			if err := r.store.UpdatePlanMode(ctx, sessionID, true); err != nil {
				return fmt.Errorf("directorsess/runtime: update plan mode: %w", err)
			}
			// Re-arm the one-shot TUI approval detector for the new plan cycle.
			if agentFound {
				r.startTuiApprovalDetector(sessionID, sess.TmuxWindow, *agent)
			}
		}
	}

	promptText := text

	// Send plain text to the running TUI before recording in the DB. If the
	// send fails (e.g. the window is already gone), we skip the DB write so
	// we don't create an orphaned user message for a prompt never delivered.
	// Codex slash commands such as /status can be handled entirely in the TUI.
	// The row keeps the time before delivery, so a reply or error that arrives
	// while delivery is still being verified sorts after its prompt.
	deliveredAt := time.Now()
	switch {
	case isCodex && promptText != "":
		var verify func(context.Context) (bool, error)
		if !isCodexSlashCommand(promptText) {
			if r.convStore == nil {
				return errors.New("directorsess/runtime: Codex follow-up verification requires conversation capture")
			}
			baseline := time.Now()
			verify = func(vctx context.Context) (bool, error) {
				return r.waitForCodexFollowup(vctx, "director:"+sessionID, baseline, promptText, planMode, kickoffVerifyDeadlineDefault)
			}
		}
		if err := r.tmux.SendCodexPromptVerified(ctx, r.projectName, sess.TmuxWindow, promptText, verify); err != nil {
			return fmt.Errorf("directorsess/runtime: send prompt: %w", err)
		}
	case agentFound && agent.Family == agentcfg.FamilyClaude && sess.ClaudeSessionID != "":
		baseline := time.Now()
		needle := conversation.PasteNeedle(promptText)
		verify := func(vctx context.Context) (bool, error) {
			return r.verifyClaudeSessionUserTurn(vctx, r.projectDir, sess.ClaudeSessionID, baseline, needle, kickoffVerifyDeadlineDefault)
		}
		if err := r.tmux.SendPromptVerified(ctx, r.projectName, sess.TmuxWindow, promptText, verify); err != nil {
			return fmt.Errorf("directorsess/runtime: send prompt: %w", err)
		}
	default:
		if err := r.tmux.SendPrompt(ctx, r.projectName, sess.TmuxWindow, promptText); err != nil {
			return fmt.Errorf("directorsess/runtime: send prompt: %w", err)
		}
	}

	storedText := promptText
	if planMode {
		storedText = "Plan Mode\n\n" + promptText
	}
	payload, _ := json.Marshal(storedText)
	if _, err := r.store.AppendMessageAt(ctx, sessionID, "user", json.RawMessage(payload), deliveredAt); err != nil {
		return fmt.Errorf("directorsess/runtime: append user message: %w", err)
	}

	if err := r.store.UpdateLastActivity(ctx, sessionID, time.Now()); err != nil {
		return fmt.Errorf("directorsess/runtime: update last activity: %w", err)
	}
	return nil
}

// quotaMenuDismissTimeout bounds how long SendPrompt waits for Claude's
// usage-limit menu to close after Escape.
const quotaMenuDismissTimeout = 3 * time.Second

// dismissClaudeQuotaMenu sends Escape when the pane shows Claude's
// /rate-limit-options menu and waits until the composer is idle. It is a
// no-op when the menu is not visible or the pane cannot be read.
func (r *Runtime) dismissClaudeQuotaMenu(ctx context.Context, window string) error {
	if window == "" {
		return nil
	}
	pane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
	if err != nil || !tuipending.DetectClaudeQuotaMenu(pane) {
		return nil
	}
	if err := r.tmux.SendKey(ctx, r.projectName, window, "Escape"); err != nil {
		return fmt.Errorf("directorsess/runtime: dismiss usage-limit menu: %w", err)
	}
	deadline := time.Now().Add(quotaMenuDismissTimeout)
	for {
		pane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
		if err == nil && !tuipending.DetectClaudeQuotaMenu(pane) && tuipending.ClaudeComposerIdle(pane) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("directorsess/runtime: Claude usage-limit menu did not close")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(planModeVerifyPollInterval):
		}
	}
}

func isCodexSlashCommand(prompt string) bool {
	if !strings.HasPrefix(prompt, "/") || strings.ContainsAny(prompt, "\r\n") {
		return false
	}
	name := strings.Fields(prompt)[0][1:]
	return name != "" && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz-") == ""
}

// waitForCodexFollowup reads only the rollout events captured for this director
// session. A matching message in another window or from an earlier send cannot
// acknowledge the current prompt.
func (r *Runtime) waitForCodexFollowup(ctx context.Context, convKey string, baseline time.Time, prompt string, planMode bool, budget time.Duration) (bool, error) {
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	poll := time.NewTicker(codexKickoffModeConfirmPollInterval)
	defer poll.Stop()

	want := strings.TrimSpace(strings.ReplaceAll(prompt, "\r\n", "\n"))
	var since int64
	var mode string
	for {
		msgs, _, err := r.convStore.ListMessages(ctx, convKey, since, 1000)
		if err != nil {
			return false, err
		}
		for _, msg := range msgs {
			since = msg.Seq
			// Steering an active turn does not emit another mode row.
			if msg.Role == "collaboration_mode" {
				if observed := latestCodexCollaborationMode([]conversation.Message{msg}); observed != "" {
					mode = observed
				}
			}
			if msg.Ts.Before(baseline) || msg.Role != "user" || want == "" || strings.TrimSpace(strings.TrimPrefix(msg.RenderedText, "USER: ")) != want {
				continue
			}
			if planMode && mode != "plan" {
				return false, fmt.Errorf("Codex recorded the follow-up without Plan mode confirmation (mode %q)", mode)
			}
			return true, nil
		}
		if len(msgs) == 1000 {
			continue
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return false, nil
		case <-poll.C:
		}
	}
}

// SetPlanMode drives the director pane directly into (enabled=true) or out of
// (enabled=false) plan mode, independent of message sends. It is the
// session-level counterpart to SendPrompt's planMode branch: the pane is
// verified BEFORE the store is updated, so the store never claims a mode the
// pane is not actually in.
//
// Before sending any keystroke, SetPlanMode captures the pane once and
// returns ErrPaneBusy when an interactive form or permission prompt is on
// screen (tuipending.DetectAskUserQuestionForm / DetectClaude / DetectCodex),
// since BTab is only safe at the idle TUI footer.
//
// For agents with ClaudePermMode == ClaudePermissionAuto, no BTab is sent and
// no bypass poller is started in either direction (those agents are launched
// without BTab cycling and their footer never shows "bypass permissions on");
// the store is still updated and the approval detector still managed.
func (r *Runtime) SetPlanMode(ctx context.Context, sessionID string, enabled bool) error {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}

	runtimeName := agentruntime.Claude
	agent, agentFound := r.registry.Get(sess.AgentName)
	if agentFound && agent.Family == agentcfg.FamilyCodex {
		runtimeName = agentruntime.Codex
	}

	auto := agentFound && agent.ClaudePermMode == agentruntime.ClaudePermissionAuto

	// ClaudePermissionAuto agents are launched without any BTab cycling and
	// never get a bypass poller (see the gates at runtime.go:1489 and
	// runtime.go:1523), so their footer never shows a bypass/plan fragment.
	// Skip the pane-busy guard and any keystrokes for them entirely; only
	// persist the mode and manage the approval detector.
	if !auto {
		pane, err := r.tmux.CapturePane(ctx, r.projectName, sess.TmuxWindow, directorReadyCaptureLines)
		if err != nil {
			return fmt.Errorf("directorsess/runtime: capture pane: %w", err)
		}
		if tuipending.DetectAskUserQuestionForm(pane) || tuipending.DetectClaude(pane) != nil || tuipending.DetectCodex(pane) != nil || tuipending.DetectCodexQuestionForm(pane) {
			return ErrPaneBusy
		}
	}

	if enabled {
		// Cancel the bypass-restore poller first so it cannot send BTab toward
		// bypass mode while we cycle BTab toward plan mode.
		r.cancelBypassPoller(sessionID)

		if !auto {
			if err := r.enterPlanModeWithVerification(ctx, sess.TmuxWindow, runtimeName); err != nil {
				return fmt.Errorf("directorsess/runtime: %w", err)
			}
		}

		if err := r.store.UpdatePlanMode(ctx, sessionID, true); err != nil {
			return fmt.Errorf("directorsess/runtime: update plan mode: %w", err)
		}

		if !sess.PlanMode && agentFound {
			r.startTuiApprovalDetector(sessionID, sess.TmuxWindow, *agent)
		}
		return nil
	}

	// enabled == false: leave plan mode and restore bypass mode.
	r.cancelTuiApprovalDetector(sessionID)

	if !auto {
		if err := r.enterBypassModeWithVerification(ctx, sess.TmuxWindow); err != nil {
			return fmt.Errorf("directorsess/runtime: %w", err)
		}
	}

	if err := r.store.UpdatePlanMode(ctx, sessionID, false); err != nil {
		return fmt.Errorf("directorsess/runtime: update plan mode: %w", err)
	}

	if !auto {
		r.startBypassPoller(sessionID, sess.TmuxWindow)
	}
	return nil
}

// RespondPermission translates a user Allow / Allow once / Deny decision into a
// keystroke sent to the running agent process's stdin.
//
// The numeric mapping is identical for both Claude and codex:
//
//	allow_once → "1"  (Claude: "Yes, once";  codex: "Yes, proceed")
//	allow      → "2"  (Claude: "Yes, always"; codex: "Yes, and don't ask again")
//	deny       → "3"  (Claude: "No";          codex: "No, and tell Codex what to do differently")
//
// Codex does not separate "allow once" from "allow always" semantically (both
// map to numbered options 1 and 2 respectively), and direct numeric keypresses
// select options without requiring Enter. The mapping above preserves that
// behaviour.
//
// If the session has no outstanding permission_request matching requestID,
// ErrNoPendingPermission is returned.
func (r *Runtime) RespondPermission(ctx context.Context, sessionID, requestID, decision string) error {
	msgs, err := r.store.Messages(ctx, sessionID, 0, 10000)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: list messages: %w", err)
	}
	found := false
	for _, m := range msgs {
		if m.Type != "permission_request" {
			continue
		}
		var p struct {
			RequestID string `json:"request_id"`
		}
		if json.Unmarshal(m.Payload, &p) == nil && p.RequestID == requestID {
			found = true
			break
		}
	}
	if !found {
		return ErrNoPendingPermission
	}

	var keystroke string
	switch decision {
	case "allow_once":
		keystroke = "1"
	case "allow":
		keystroke = "2"
	case "deny":
		keystroke = "3"
	default:
		return fmt.Errorf("directorsess/runtime: invalid decision %q; want allow, allow_once, or deny", decision)
	}

	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}

	if err := r.tmux.SendPrompt(ctx, r.projectName, sess.TmuxWindow, keystroke); err != nil {
		return fmt.Errorf("directorsess/runtime: send permission keystroke: %w", err)
	}

	if sess.Status == "attention" {
		if err := r.store.UpdateStatus(ctx, sessionID, "active"); err != nil {
			return fmt.Errorf("directorsess/runtime: reset status: %w", err)
		}
	}

	decPayload := json.RawMessage(fmt.Sprintf(
		`{"kind":"permission_decision","request_id":%q,"decision":%q}`,
		requestID, decision))
	if _, err := r.store.AppendMessage(ctx, sessionID, "system", decPayload); err != nil {
		return fmt.Errorf("directorsess/runtime: append permission decision: %w", err)
	}
	return nil
}

// AnswerPlan sends the user's plan decision to the running claude TUI.
//
// Accepted decisions:
//
//	approve → Enter  (selects the default-highlighted option; position-independent)
//	reject  → Escape (dismisses the ExitPlanMode dialog without advancing)
//
// Enter and Escape are used instead of menu-position numbers (1/2/3/4) because
// the Claude Code ExitPlanMode menu ordering varies across versions, so fixed
// numbers misfire. Enter selects option 1 (the default); the auto-vs-manual
// distinction is irrelevant because runPostApprovalSideEffects re-normalizes the
// permission mode via BTab after approval.
//
// If convStore was provided at construction time, AnswerPlan first verifies that
// the session's conversation contains an unresolved ExitPlanMode tool_use (i.e.
// one with no matching tool_result). It returns ErrNoUnresolvedPlan when no
// such call exists so the HTTP handler can return 409 Conflict.
//
// For approve decisions on plan-mode sessions (sess.PlanMode == true), AnswerPlan
// records a plan_approval audit event in the directorsess store, flips plan_mode
// to false, cancels the TUI-observed approval detector, and (for Yolo
// agents) starts the bypass-restore poller. Reject leaves plan_mode true.
//
// toolUseID, when non-empty, binds the decision to the exact plan revision the
// caller last saw: AnswerPlan requires it to equal the id returned by
// unresolvedExitPlanModeID AND requires the tmux pane to currently show the
// plan-approval dialog. Either mismatch returns ErrStalePlanDecision without
// sending any keystroke or touching plan_mode. An empty toolUseID skips both
// checks (used by callers, and tests, that predate revision binding).
func (r *Runtime) AnswerPlan(ctx context.Context, sessionID, decision, toolUseID string) error {
	var pendingID string
	if r.convStore != nil {
		convKey := "director:" + sessionID
		msgs, _, err := r.convStore.ListMessages(ctx, convKey, 0, 10000)
		if err != nil {
			return fmt.Errorf("directorsess/runtime: list conversation messages: %w", err)
		}
		pendingID = unresolvedExitPlanModeID(msgs)
		if pendingID == "" {
			return ErrNoUnresolvedPlan
		}
	}

	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}
	agent, agentFound := r.registry.Get(sess.AgentName)

	if toolUseID != "" {
		if toolUseID != pendingID {
			slog.Default().Warn("directorsess/runtime: plan decision rejected: tool_use_id mismatch",
				slog.String("session_id", sessionID), slog.String("got", toolUseID), slog.String("want", pendingID))
			return newStalePlanDecision(errPlanDecisionIDMismatch)
		}
		if sess.TmuxWindow == "" {
			slog.Default().Warn("directorsess/runtime: plan decision rejected: no tmux window",
				slog.String("session_id", sessionID))
			return newStalePlanDecision(errPlanDecisionNoWindow)
		}
		pane, err := r.tmux.CapturePane(ctx, r.projectName, sess.TmuxWindow, pendingPromptCaptureLines)
		if err != nil {
			if errors.Is(err, tmux.ErrWindowNotFound) {
				slog.Default().Warn("directorsess/runtime: plan decision rejected: tmux window not found",
					slog.String("session_id", sessionID))
				return newStalePlanDecision(errPlanDecisionNoWindow)
			}
			return fmt.Errorf("directorsess/runtime: capture pane: %w", err)
		}
		if !tuipending.IsPlanDialog(pane) {
			slog.Default().Warn("directorsess/runtime: plan decision rejected: pane does not show plan dialog",
				slog.String("session_id", sessionID))
			return newStalePlanDecision(errPlanDecisionNoDialog)
		}
	}

	switch decision {
	case "approve":
		if err := r.tmux.SendKey(ctx, r.projectName, sess.TmuxWindow, "Enter"); err != nil {
			return fmt.Errorf("directorsess/runtime: send plan keystroke: %w", err)
		}
	case "reject":
		key := "Escape"
		if agentFound && agent.Family == agentcfg.FamilyCodex {
			key = "3"
		}
		if err := r.tmux.SendKey(ctx, r.projectName, sess.TmuxWindow, key); err != nil {
			return fmt.Errorf("directorsess/runtime: send plan keystroke: %w", err)
		}
	default:
		return fmt.Errorf("directorsess/runtime: invalid decision %q; want approve or reject", decision)
	}

	// Persist a synthetic tool_result so the plan banner does not re-appear on
	// the next messages poll. For the Write→plans flow there is no real
	// ExitPlanMode tool_result coming via JSONL, so this is the only way the
	// synthetic tool_call row gets marked as resolved.
	if r.convStore != nil && pendingID != "" {
		resultPayload := buildSyntheticPlanResultPayload(pendingID)
		if decision == "reject" {
			resultPayload = buildSyntheticDeclinedPlanResultPayload(pendingID)
		}
		convKey := "director:" + sessionID
		if err := r.convStore.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{
			{
				Role:        "tool_result",
				ToolCallID:  pendingID,
				PayloadJSON: resultPayload,
				Ts:          time.Now().UTC(),
			},
		}); err != nil {
			return fmt.Errorf("directorsess/runtime: persist plan resolution: %w", err)
		}
	}

	// For approve decisions on plan-mode sessions: record the plan_approval audit
	// event, flip plan_mode to false, and start the bypass-restore poller.
	if decision == "approve" && sess.PlanMode {
		// Cancel TUI detector before recording, so both paths cannot fire simultaneously.
		r.cancelTuiApprovalDetector(sessionID)

		ts := time.Now().UTC()
		approvalPayload := json.RawMessage(fmt.Sprintf(
			`{"decision":%q,"source":"orcha","tool_use_id":%q,"ts":%q}`,
			decision, pendingID, ts.Format(time.RFC3339),
		))
		if _, err := r.store.AppendMessage(ctx, sessionID, "plan_approval", approvalPayload); err != nil {
			return fmt.Errorf("directorsess/runtime: record plan approval: %w", err)
		}
		if err := r.store.UpdatePlanMode(ctx, sessionID, false); err != nil {
			return fmt.Errorf("directorsess/runtime: flip plan mode: %w", err)
		}

		// Start bypass-restore poller for Yolo agents now that approval
		// is recorded and plan_mode is cleared.
		if a, ok := r.registry.Get(sess.AgentName); ok &&
			a.Family == agentcfg.FamilyClaude &&
			a.ClaudePermMode != agentruntime.ClaudePermissionAuto {
			r.startBypassPoller(sessionID, sess.TmuxWindow)
		}

		// Deliver the post-approval side effects (Escape, composer-ready wait,
		// bypass-verify, transcript-verified reminder). Approval is already
		// committed by this point — a failure here is reported as
		// ErrReminderNotDelivered, not mistaken for approval failure, and does
		// not unwind the plan_approval/plan_mode changes above.
		if a, ok := r.registry.Get(sess.AgentName); ok {
			if err := r.runPostApprovalSideEffects(ctx, sessionID, sess.TmuxWindow, *a); err != nil {
				return err
			}
		}
	}

	return nil
}

// RetryPostApproval re-runs the post-approval continuation (Escape,
// composer-ready wait, bypass restore, transcript-verified reminder) for a
// session whose reminder delivery previously exhausted its retry budget
// (AnswerPlan or the TUI-observed path returned/logged ErrReminderNotDelivered).
// It never re-sends the plan-approval keystroke itself: that is already
// committed and irreversible by the time this can be called, the same
// "cannot retry a resolved tool call" reasoning documented for
// writeAUQMismatchResponse in the webapi package.
//
// Delegates to runPostApprovalSideEffects, so it is idempotent for the same
// reason AnswerPlan's post-approval step is: a reminder already recorded as
// delivered (via the persisted delivery record or a matching JSONL user
// turn) makes this a no-op that returns nil without sending anything.
//
// Returns ErrNoPlanApprovalRecorded if the session has no plan_approval event
// on record yet -- there is nothing to retry.
func (r *Runtime) RetryPostApproval(ctx context.Context, sessionID string) error {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}

	msgs, err := r.store.Messages(ctx, sessionID, 0, 10000)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: list messages: %w", err)
	}
	approved := false
	for _, m := range msgs {
		if m.Type == "plan_approval" {
			approved = true
			break
		}
	}
	if !approved {
		return ErrNoPlanApprovalRecorded
	}

	agent, ok := r.registry.Get(sess.AgentName)
	if !ok {
		return fmt.Errorf("directorsess/runtime: unknown agent %q", sess.AgentName)
	}

	return r.runPostApprovalSideEffects(ctx, sessionID, sess.TmuxWindow, *agent)
}

// unresolvedExitPlanModeID returns the tool_use id of the latest ExitPlanMode
// tool_call that has no matching tool_result, or "" when none exists. Draft
// rows (orcha-draft-* ids, synthesized from plan-file Write hooks while Claude
// is still drafting) are never actionable and are skipped entirely so an
// evolving draft can never be mistaken for a pending plan awaiting approval.
func unresolvedExitPlanModeID(msgs []conversation.Message) string {
	resolvedIDs := make(map[string]bool)
	for _, m := range msgs {
		if m.Role != "tool_result" {
			continue
		}
		if id := toolUseIDFromResult(m.PayloadJSON); id != "" {
			resolvedIDs[id] = true
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "tool_call" || m.ToolName != "ExitPlanMode" {
			continue
		}
		id := toolUseIDFromCall(m.PayloadJSON)
		if strings.HasPrefix(id, "orcha-draft-") {
			continue
		}
		if id != "" && !resolvedIDs[id] {
			return id
		}
		return ""
	}
	return ""
}

// hasUnresolvedExitPlanMode reports true when the latest ExitPlanMode tool_call
// has no matching tool_result.
func hasUnresolvedExitPlanMode(msgs []conversation.Message) bool {
	return unresolvedExitPlanModeID(msgs) != ""
}

// buildSyntheticPlanResultPayload builds the payload_json for a synthetic
// tool_result that marks an ExitPlanMode tool_call as resolved.
func buildSyntheticPlanResultPayload(toolUseID string) string {
	return buildSyntheticPlanResultPayloadWithContent(toolUseID, []any{})
}

func buildSyntheticDeclinedPlanResultPayload(toolUseID string) string {
	return buildSyntheticPlanResultPayloadWithContent(toolUseID, "Plan declined")
}

func buildSyntheticPlanResultPayloadWithContent(toolUseID string, content any) string {
	type block struct {
		Type      string `json:"type"`
		ToolUseID string `json:"tool_use_id"`
		Content   any    `json:"content"`
	}
	type msg struct {
		Content []block `json:"content"`
	}
	type envelope struct {
		Type    string `json:"type"`
		Message msg    `json:"message"`
	}
	b, _ := json.Marshal(envelope{
		Type: "user",
		Message: msg{
			Content: []block{
				{Type: "tool_result", ToolUseID: toolUseID, Content: content},
			},
		},
	})
	return string(b)
}

// exitPlanModeApprovalMarkers are lowercase substrings present in the
// ExitPlanMode tool_result content when the user approves the plan. Non-approval
// outcomes (refine, feedback, reject) produce content that does not match any
// of these strings. Matching is case-insensitive.
//
// Sources:
//   - "approved your plan"    → real TUI string "User has approved your plan."
//   - "you can now start coding" → generic approval message returned to Claude
//     (documented in prompts/director.md)
var exitPlanModeApprovalMarkers = []string{
	"approved your plan",
	"you can now start coding",
}

// exitPlanModeIDWithRealResult returns the tool_use id of the latest ExitPlanMode
// tool_call whose matching tool_result contains a plan-approval marker string.
// It ignores the synthetic empty-array results written by AnswerPlan and
// non-approval results (refine, feedback, reject) which contain different text.
func exitPlanModeIDWithRealResult(msgs []conversation.Message) string {
	approvalResultIDs := make(map[string]bool)
	for _, m := range msgs {
		if m.Role != "tool_result" {
			continue
		}
		id := toolUseIDFromResult(m.PayloadJSON)
		if id == "" {
			continue
		}
		if toolResultIsApproval(m.PayloadJSON) {
			approvalResultIDs[id] = true
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "tool_call" || m.ToolName != "ExitPlanMode" {
			continue
		}
		id := toolUseIDFromCall(m.PayloadJSON)
		if id != "" && approvalResultIDs[id] {
			return id
		}
		return ""
	}
	return ""
}

// toolResultIsApproval returns true when the tool_result payload contains text
// matching one of the exitPlanModeApprovalMarkers, distinguishing a plan
// approval from refine/feedback/reject outcomes and from the synthetic
// empty-array result written by AnswerPlan (buildSyntheticPlanResultPayload).
//
// Claude tool_result content has two legal shapes:
//   - String: "User has approved your plan." — canonical TUI ExitPlanMode result.
//   - Array:  [{"type":"text","text":"..."}] — used by some approval paths.
func toolResultIsApproval(payload string) bool {
	text := extractToolResultText(payload)
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, marker := range exitPlanModeApprovalMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// extractToolResultText pulls the plain text out of a tool_result content block,
// handling both string ("content":"...") and array ([{"type":"text","text":"..."}]) forms.
func extractToolResultText(payload string) string {
	var msg struct {
		Message struct {
			Content []struct {
				Type    string          `json:"type"`
				Content json.RawMessage `json:"content"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(payload), &msg) != nil {
		return ""
	}
	for _, b := range msg.Message.Content {
		if b.Type != "tool_result" {
			continue
		}
		var s string
		if json.Unmarshal(b.Content, &s) == nil {
			return s
		}
		var arr []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(b.Content, &arr) == nil {
			var parts []string
			for _, item := range arr {
				if item.Text != "" {
					parts = append(parts, item.Text)
				}
			}
			return strings.Join(parts, " ")
		}
		return ""
	}
	return ""
}

// toolUseIDFromCall extracts the tool_use id from a Claude stream-json assistant
// message payload that contains a tool_use content block.
func toolUseIDFromCall(payload string) string {
	var msg struct {
		Message struct {
			Content []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(payload), &msg) != nil {
		return ""
	}
	for _, b := range msg.Message.Content {
		if b.Type == "tool_use" {
			return b.ID
		}
	}
	return ""
}

// toolUseIDFromResult extracts the tool_use_id from a Claude stream-json user
// message payload that contains a tool_result content block.
func toolUseIDFromResult(payload string) string {
	var msg struct {
		Message struct {
			Content []struct {
				Type      string `json:"type"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(payload), &msg) != nil {
		return ""
	}
	for _, b := range msg.Message.Content {
		if b.Type == "tool_result" {
			return b.ToolUseID
		}
	}
	return ""
}

// pendingPromptCaptureLines is the pane depth used when capturing the pane for
// pending-prompt detection. 0 tells tmux.Client.CapturePane to capture the
// current visible pane only (no -S scrollback offset), rather than a fixed
// line count: a startup select dialog can render near the top of a tall pane,
// and a fixed count smaller than the pane height would silently truncate the
// dialog's heading off the top of the capture (see orcha-hb5rmn review notes).
const pendingPromptCaptureLines = 0

// DetectPendingPrompt captures the session's tmux pane and returns the
// currently visible per-tool permission dialog, or nil when none is detected.
// Returns an error only when the session or pane cannot be read.
//
// Detection is family-aware: codex sessions use tuipending.DetectCodex;
// all other families fall back to tuipending.DetectClaude.
func (r *Runtime) DetectPendingPrompt(ctx context.Context, sessionID string) (*tuipending.PendingPrompt, error) {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("directorsess/runtime: get session: %w", err)
	}
	if sess.TmuxWindow == "" {
		return nil, nil
	}
	pane, err := r.tmux.CapturePane(ctx, r.projectName, sess.TmuxWindow, pendingPromptCaptureLines)
	if err != nil {
		if errors.Is(err, tmux.ErrWindowNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("directorsess/runtime: capture pane: %w", err)
	}
	if a, ok := r.registry.Get(sess.AgentName); ok && a.Family == agentcfg.FamilyCodex {
		return tuipending.DetectCodex(pane), nil
	}
	// An unnumbered arrow-select startup chooser (e.g. the "now uses usage
	// credits" model-switch dialog) takes precedence over the numbered-menu
	// paths below — it is structurally distinct and answered by navigation,
	// not by typing a digit.
	if prompt := tuipending.DetectClaudeSelectDialog(pane); prompt != nil {
		return prompt, nil
	}
	// An AskUserQuestion form must never surface as a generic permission
	// prompt: the generic answer-prompt endpoint only understands a single
	// numbered choice, not the AUQ form's full questions[] schema.
	if tuipending.Classify(pane) == tuipending.PaneClassAskUserQuestion {
		return nil, nil
	}
	return tuipending.DetectClaude(pane), nil
}

// DetectAskUserQuestionForm captures the session's tmux pane and reports
// whether an active AskUserQuestion numbered-options form is currently visible.
// Returns false (not an error) when the session has no tmux window.
func (r *Runtime) DetectAskUserQuestionForm(ctx context.Context, sessionID string) (bool, error) {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("directorsess/runtime: get session: %w", err)
	}
	if sess.TmuxWindow == "" {
		return false, nil
	}
	pane, err := r.tmux.CapturePane(ctx, r.projectName, sess.TmuxWindow, pendingPromptCaptureLines)
	if err != nil {
		if errors.Is(err, tmux.ErrWindowNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("directorsess/runtime: capture pane: %w", err)
	}
	if r.isCodex(sess) {
		return tuipending.DetectCodexQuestionForm(pane), nil
	}
	return tuipending.DetectAskUserQuestionForm(pane), nil
}

// DetectPendingAskUserQuestion captures the session's tmux pane and reports
// whether any pending AskUserQuestion is visible — including the Submit-tab
// layout where no ❯ option cursor is shown. Returns (false, nil) when the
// session has no tmux window or the window is not found.
func (r *Runtime) DetectPendingAskUserQuestion(ctx context.Context, sessionID string) (bool, error) {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("directorsess/runtime: get session: %w", err)
	}
	if sess.TmuxWindow == "" {
		return false, nil
	}
	pane, err := r.tmux.CapturePane(ctx, r.projectName, sess.TmuxWindow, pendingPromptCaptureLines)
	if err != nil {
		if errors.Is(err, tmux.ErrWindowNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("directorsess/runtime: capture pane: %w", err)
	}
	if r.isCodex(sess) {
		return tuipending.DetectCodexQuestionForm(pane), nil
	}
	return paneHasPendingAskUserQuestionSubmit(pane), nil
}

// AnswerPrompt answers the currently visible per-tool permission dialog (or
// unnumbered select dialog) in the session's pane.
//
// The pane is re-captured to verify that the prompt is still present and that
// key is one of the listed option keys. When promptID is non-empty, it must
// match the freshly detected prompt's ID before any keys are sent — this
// guards against answering a dialog that was already resolved or replaced
// between the client's last poll and this call. Returns ErrNoPendingPrompt
// when no prompt is active, the key is not listed, or promptID does not
// match.
//
// For a Kind == "select" prompt (an unnumbered arrow-select dialog), key is
// navigated to via tuipending.NavigationKeys and confirmed with Enter — never
// typed as literal text. All other prompt kinds are answered by sending key
// as a literal keystroke followed by Enter, as before.
func (r *Runtime) AnswerPrompt(ctx context.Context, sessionID, key, promptID string) error {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}
	if sess.TmuxWindow == "" {
		return ErrNoPendingPrompt
	}
	pane, err := r.tmux.CapturePane(ctx, r.projectName, sess.TmuxWindow, pendingPromptCaptureLines)
	if err != nil {
		if errors.Is(err, tmux.ErrWindowNotFound) {
			return ErrNoPendingPrompt
		}
		return fmt.Errorf("directorsess/runtime: capture pane: %w", err)
	}
	var prompt *tuipending.PendingPrompt
	if a, ok := r.registry.Get(sess.AgentName); ok && a.Family == agentcfg.FamilyCodex {
		prompt = tuipending.DetectCodex(pane)
	} else if p := tuipending.DetectClaudeSelectDialog(pane); p != nil {
		prompt = p
	} else {
		// Never answer an AskUserQuestion form through the generic
		// single-choice path: it can only send one numbered digit, which
		// would submit the wrong answer into a multi-question or
		// multi-select AUQ form.
		if tuipending.Classify(pane) == tuipending.PaneClassAskUserQuestion {
			return ErrNoPendingPrompt
		}
		prompt = tuipending.DetectClaude(pane)
	}
	if prompt == nil {
		return ErrNoPendingPrompt
	}
	if promptID != "" && prompt.ID != promptID {
		return ErrNoPendingPrompt
	}

	if prompt.Kind == "select" {
		keys, navErr := tuipending.NavigationKeys(prompt, key)
		if navErr != nil {
			return ErrNoPendingPrompt
		}
		for _, k := range keys {
			if err := r.tmux.SendKey(ctx, r.projectName, sess.TmuxWindow, k); err != nil {
				return fmt.Errorf("directorsess/runtime: send navigation key %q: %w", k, err)
			}
		}
		return nil
	}

	valid := false
	for _, opt := range prompt.Options {
		if opt.Key == key {
			valid = true
			break
		}
	}
	if !valid {
		return ErrNoPendingPrompt
	}
	if err := r.tmux.SendPrompt(ctx, r.projectName, sess.TmuxWindow, key); err != nil {
		return fmt.Errorf("directorsess/runtime: send prompt keystroke: %w", err)
	}
	return nil
}

// Interrupt sends an Escape keystroke to the session's tmux window, which
// interrupts a running Claude Code agent.
func (r *Runtime) Interrupt(ctx context.Context, sessionID string) error {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}
	if sess.TmuxWindow == "" {
		return fmt.Errorf("directorsess/runtime: session has no tmux window")
	}
	if err := r.tmux.SendKey(ctx, r.projectName, sess.TmuxWindow, "Escape"); err != nil {
		return fmt.Errorf("directorsess/runtime: send escape: %w", err)
	}
	return nil
}

// Close kills the tmux window and marks the session closed.
func (r *Runtime) Close(ctx context.Context, sessionID string) error {
	r.cancelBypassPoller(sessionID)
	r.cancelTuiApprovalDetector(sessionID)
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil && !errors.Is(err, ErrSessionNotFound) {
		return fmt.Errorf("directorsess/runtime: get session for close: %w", err)
	}
	if err == nil && sess.TmuxWindow != "" {
		r.finalizeCapture(ctx, sess.TmuxWindow)
		if killErr := r.tmux.KillWindow(ctx, r.projectName, sess.TmuxWindow); killErr != nil {
			if !errors.Is(killErr, tmux.ErrWindowNotFound) {
				return fmt.Errorf("directorsess/runtime: kill window: %w", killErr)
			}
		}
	}

	RemoveUploads(r.projectDir, sessionID)

	return r.store.Close(ctx, sessionID)
}

// normalizeAnswers returns a new slice of AnswerEntry with the single-select
// override applied: if a question is single-select and the answer carries
// non-empty (trimmed) CustomText, SelectedOptions is cleared so the backend
// drives only the custom-text path and never auto-advances past it.
// Multi-select entries and entries with empty/whitespace-only CustomText pass
// through unchanged. The input slice and its entries are never mutated.
func normalizeAnswers(specs []QuestionSpec, answers []AnswerEntry) []AnswerEntry {
	out := make([]AnswerEntry, len(answers))
	for i, ans := range answers {
		if i < len(specs) && !specs[i].MultiSelect && strings.TrimSpace(ans.CustomText) != "" {
			out[i] = AnswerEntry{CustomText: ans.CustomText}
		} else {
			out[i] = ans
		}
	}
	return out
}

// AnswerQuestion drives the AskUserQuestion interactive form in the running
// claude TUI by sending the correct tmux key events.
//
// Claude Code 2.1.339+ forms are driven by answerAskHeaderForm. The rest of this
// comment describes the older layouts.
//
// The AskUserQuestion TUI (Claude Code v2.1.152+) renders one tab per question
// with a top tab row showing one entry per question plus a ✔ Submit tab. Key semantics:
//
//   - Down arrow moves the option cursor within the current tab.
//   - Enter selects or toggles the option currently under the cursor (both
//     single-select and multi-select questions use Enter, not Space).
//   - Right arrow (→) advances to the next question tab; on the last question
//     it lands on the ✔ Submit tab. Then Enter submits the form.
//
// Navigation model for each question i:
//  1. Move to each selected option with Down presses and press Enter.
//  2. If CustomText is set, the free-text entry point and commit sequence
//     depend on the question's layout and MultiSelect:
//     - Single-select, ordinary layout: navigate Down to the "Other" slot
//     (past all options), Enter to open the text input, type the literal
//     text, Enter to commit.
//     - Single-select, preview/notes layout: press "n" to open the notes
//     input, type the literal text, Enter to commit. There is no Down
//     navigation in this layout — see paneIsPreviewNotesLayout.
//     - Multi-select, ordinary layout: navigate Down to the "Other" slot,
//     Enter to open the text input, type the literal text. Unlike the
//     single-select case, no Enter follows the typed text — on Claude
//     Code v2.1.233+ typing itself commits and auto-checks the custom
//     row, and a follow-up Enter would toggle it back off. Instead, Down
//     once more (to the inline Next/Submit row) then Enter both commits
//     the row and advances.
//     - Multi-select, preview/notes layout: unsupported. This layout has
//     no free-text row, so AnswerQuestion returns
//     ErrAskUserQuestionCustomTextRowUnavailable before sending any
//     navigation keys rather than risk a blind Down landing on the
//     notes/chat affordance.
//  3. For single-select (and the multi-select preview/notes error case is
//     never reached), press Right (→) once after the options/custom-text
//     step above. For non-last questions this advances to tab i+1; wait for
//     the pane to change before driving the next question. For the last
//     question, Right lands on ✔ Submit — then press Enter to submit.
//     Multi-select custom text in an ordinary layout advances itself as part
//     of step 2 (the Down+Enter that commits the custom row also reaches
//     Next/Submit) and never falls through to this Right-based step.
//
// specs must match the questions array from the AskUserQuestion tool_use
// input, in the same order; answers must have the same length.
//
// For non-last questions, the pane signature is captured right before the
// Right press (or, for multi-select custom text, before the final Down+Enter)
// and compared after to verify the active tab actually changed.
func (r *Runtime) AnswerQuestion(ctx context.Context, sessionID string, specs []QuestionSpec, answers []AnswerEntry) error {
	sess, err := r.store.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session: %w", err)
	}

	// Suspend the bypass poller for the full duration of this call.
	// Tab transitions leave the pane momentarily without the AUQ form detector
	// match; holding the counter prevents BTab from racing those transitions.
	r.answerQuestionInflight.Add(1)
	defer r.answerQuestionInflight.Add(-1)

	if r.isCodex(sess) {
		return r.answerCodexQuestion(ctx, sess.TmuxWindow, specs, answers)
	}
	return r.AnswerQuestionInWindow(ctx, sess.TmuxWindow, specs, answers)
}

func (r *Runtime) isCodex(sess Session) bool {
	a, ok := r.registry.Get(sess.AgentName)
	return ok && a.Family == agentcfg.FamilyCodex
}

// IsCodexSession reports whether sessionID runs a Codex-family agent.
func (r *Runtime) IsCodexSession(ctx context.Context, sessionID string) bool {
	sess, err := r.store.Get(ctx, sessionID)
	return err == nil && r.isCodex(sess)
}

// AnswerQuestionInWindow is the keystroke engine behind AnswerQuestion (see
// there for the key semantics), addressed by tmux window target within the
// runtime's project session so that non-Director windows can be driven too. It
// needs no session store. It does not pause the Director bypass poller;
// AnswerQuestion does that itself.
func (r *Runtime) AnswerQuestionInWindow(ctx context.Context, window string, specs []QuestionSpec, answers []AnswerEntry) error {
	answers = normalizeAnswers(specs, answers)

	// Normalize focus before driving answers. If the pane starts on the AUQ
	// Submit tab, Left len(specs) times lands on Q0; if it starts on a uniquely
	// detected non-first question tab, Left currentIndex times lands on Q0.
	// Sending Left presses is best-effort — SendKey errors and the tab-content
	// wait are both ignored so that a momentary key-send failure does not block
	// the question loop, which has its own per-key error handling.
	//
	// If the entry pane cannot be positively classified as the Submit tab, a
	// uniquely identified question tab, or the review/confirm screen, no keys
	// are sent and AnswerQuestion errors out instead of falling through and
	// driving answers blind: from an unknown position, every key risks
	// mutating an unanswered question or submitting an incomplete form.
	if len(specs) > 0 {
		normPane, captureErr := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
		if captureErr == nil {
			// Claude Code 2.1.339+ has a different layout and keys.
			if tuipending.DetectAskHeaderForm(normPane) {
				return r.answerAskHeaderForm(ctx, window, specs, answers)
			}
			var leftPresses int
			switch {
			case paneLooksLikeAskUserQuestionReviewSubmit(normPane):
				return fmt.Errorf("directorsess/runtime: pane is on the review/confirm screen, expected question 1 %q; pane: %s",
					specs[0].Question, sanitizeAskUserQuestionPaneExcerpt(normPane))
			case paneLooksLikeAskUserQuestionSubmitTab(normPane):
				leftPresses = len(specs)
			default:
				activeIdx, ambiguous := paneActiveAskUserQuestionIndexResult(normPane, specs)
				if activeIdx < 0 {
					// This error is the only diagnostic a dashboard reporter
					// sees, so distinguish the two failure shapes: "no
					// question matched" (e.g. the pane is not showing any
					// submitted question's body) vs "more than one matched"
					// (the pane is genuinely ambiguous between specs).
					if ambiguous {
						return fmt.Errorf("directorsess/runtime: pane matched more than one question, expected question 1 %q; pane: %s",
							specs[0].Question, sanitizeAskUserQuestionPaneExcerpt(normPane))
					}
					return fmt.Errorf("directorsess/runtime: no question matched the pane, expected question 1 %q; pane: %s",
						specs[0].Question, sanitizeAskUserQuestionPaneExcerpt(normPane))
				}
				leftPresses = activeIdx
			}
			normSig := tuipending.PaneSignature(normPane)
			for range leftPresses {
				_ = r.tmux.SendKey(ctx, r.projectName, window, "Left") // best-effort
			}
			if leftPresses > 0 {
				_, _ = r.waitForTabContent(ctx, window, normSig, specs, 0, 0) // best-effort
			}
		}
	}

questionLoop:
	for qIdx, spec := range specs {
		if qIdx >= len(answers) {
			break
		}
		ans := answers[qIdx]
		isLastQ := qIdx == len(specs)-1

		selected := make(map[string]bool, len(ans.SelectedOptions))
		for _, label := range ans.SelectedOptions {
			selected[label] = true
		}

		// qCursor tracks the assumed cursor row within this question (0 = first option).
		qCursor := 0

		// Navigate to each selected option and select it.
		// Single-select numbered forms use a 1-based numeric keypress (cursor-independent).
		// All other forms (non-numbered single-select, multi-select) navigate with Down then Enter.
		for oIdx, label := range spec.Options {
			if !selected[label] {
				continue
			}
			var selectPreSig string
			var selectFromNumberedForm bool
			var selectIsPreviewLayout bool
			var selectIsDescriptionLayout bool
			{
				// Layout detection (description/preview-notes) must run for both
				// single- and multi-select questions: the cursor-wait below (which
				// guards against a toggle Enter racing the async TUI render, see
				// orcha-n7nfp) applies to multi-select description/preview layouts
				// exactly as it does to single-select ones. Only the numbered-form
				// numeric-keypress shortcut remains single-select-only, since
				// multi-select always toggles via cursor-nav + Enter.
				selectPrePane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
				if err != nil {
					return fmt.Errorf("directorsess/runtime: capture pane before question %d: %w", qIdx, err)
				}
				selectPreSig = tuipending.PaneSignature(selectPrePane)
				selectIsPreviewLayout = paneIsPreviewNotesLayout(selectPrePane)
				selectIsDescriptionLayout = paneIsDescriptionLayout(selectPrePane)
				if !spec.MultiSelect {
					// Force cursor-navigation in preview/notes and description layouts:
					// numeric keypresses are a no-op there (Enter on the focused option
					// selects it instead).
					selectFromNumberedForm = paneLooksLikeNumberedOptions(selectPrePane) && !selectIsPreviewLayout && !selectIsDescriptionLayout
				}
			}
			if !spec.MultiSelect && selectFromNumberedForm {
				// Numbered form: press the 1-based option number regardless of
				// where the ❯ cursor sits. Matches the RespondPermission idiom
				// and eliminates the assumed-qCursor=0 bug after custom-text Next.
				numKey := strconv.Itoa(oIdx + 1)
				if err := r.tmux.SendKey(ctx, r.projectName, window, numKey); err != nil {
					return fmt.Errorf("directorsess/runtime: select option %d by number: %w", oIdx+1, err)
				}
			} else {
				for qCursor < oIdx {
					if err := r.tmux.SendKey(ctx, r.projectName, window, "Down"); err != nil {
						return fmt.Errorf("directorsess/runtime: send key %q: %w", "Down", err)
					}
					qCursor++
				}
				// In description and preview/notes layouts the TUI renders cursor
				// movement asynchronously. Poll until the cursor glyph lands on the
				// target option row before pressing Enter; without this wait the Enter
				// races the render and selects/toggles the previously-focused option
				// (observed on Claude Code 2.1.193 with all-descriptions forms,
				// orcha-n7nfp). This must run even when oIdx == 0 and no Down was
				// needed to get here — the assumed qCursor==0 starting position can
				// itself be stale (e.g. a prior render lag), so the very first
				// selection is just as exposed to the race as any later one
				// (orcha-x1i57 review round 1).
				if selectIsDescriptionLayout || selectIsPreviewLayout {
					r.waitForCursorOnOption(ctx, window, oIdx+1)
				}
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
					return fmt.Errorf("directorsess/runtime: send key %q: %w", "Enter", err)
				}
				if spec.MultiSelect && (selectIsDescriptionLayout || selectIsPreviewLayout) {
					// Best-effort verification that the toggle Enter actually checked
					// this option before moving on to the next one. A stale/misdirected
					// Enter racing the async render can otherwise silently uncheck a
					// previously-selected option (orcha-x1i57); this does not error on
					// timeout since the driver has no better recovery than proceeding.
					r.waitForCheckboxChecked(ctx, window, oIdx+1)
				}
			}
			if !spec.MultiSelect && !isLastQ && (selectFromNumberedForm || selectIsPreviewLayout || selectIsDescriptionLayout) {
				// In plain numbered, preview/notes, and description layouts, Enter
				// (numeric or cursor-nav) causes the TUI to auto-advance to the next
				// question. Poll briefly; if the next question appeared, skip the
				// manual Right press.
				advanced, err := r.waitForNextQuestionContent(ctx, window, selectPreSig, specs, qIdx+1, qIdx, 2*time.Second)
				if err != nil {
					return err
				}
				if advanced {
					continue questionLoop
				}
			}
			// Multi-select: cursor stays on the selected option after Enter.
			// Non-numbered single-select: TUI may auto-advance after Enter.
		}

		// "Other" free-text field sits immediately after the regular options.
		if ans.CustomText != "" {
			openPane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
			if err != nil {
				return fmt.Errorf("directorsess/runtime: capture pane before open custom text: %w", err)
			}
			if spec.MultiSelect && paneIsPreviewNotesLayout(openPane) {
				// Preview/notes layout has no free-text row at all, and its
				// only free-text entry point ("n to add notes") does not
				// support multi-select. Blind Down navigation to an assumed
				// otherIdx would drive the cursor into the notes/chat
				// affordance and produce a false "user wants to clarify"
				// rejection (orcha-9mwws) — return before sending any
				// navigation keys.
				return ErrAskUserQuestionCustomTextRowUnavailable
			}
			if !spec.MultiSelect && paneIsPreviewNotesLayout(openPane) {
				// Preview/notes layout has no free-text row and no numeric
				// shortcut; the only supported free-text entry point is the
				// "n to add notes" footer affordance (see
				// docs/internal/AskUserQuestionsScenarios.md). Blind Down
				// navigation to an assumed otherIdx would drive the cursor
				// into the notes/chat affordance and produce a false "user
				// wants to clarify" rejection (orcha-9mwws) — this branch
				// must never send Down.
				openSig := tuipending.PaneSignature(openPane)
				if err := r.tmux.SendKey(ctx, r.projectName, window, "n"); err != nil {
					return fmt.Errorf("directorsess/runtime: open notes input: %w", err)
				}
				postOpenSig, err := r.waitForPaneChange(ctx, window, openSig, qIdx)
				if err != nil {
					return err
				}
				if err := r.tmux.SendLiteral(ctx, r.projectName, window, ans.CustomText); err != nil {
					return fmt.Errorf("directorsess/runtime: type notes text: %w", err)
				}
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
					return fmt.Errorf("directorsess/runtime: commit notes text: %w", err)
				}
				if _, err := r.waitForPaneChange(ctx, window, postOpenSig, qIdx); err != nil {
					return err
				}
				notesPane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
				if err != nil {
					return fmt.Errorf("directorsess/runtime: capture pane after notes commit: %w", err)
				}
				if isLastQ {
					// TUI may have auto-advanced to the submit/review screen after
					// the notes commit; go straight to drain if so.
					if paneLooksLikeAskUserQuestionReviewSubmit(notesPane) {
						return r.drainAskUserQuestionSubmit(ctx, window)
					}
					// Not yet at the submit screen; fall through to Right-based advance.
				} else {
					// TUI may have auto-advanced to the next question after the notes
					// commit. Check the captured pane before sending any navigation keys.
					if paneActiveAskUserQuestionIndex(notesPane, specs) == qIdx+1 {
						continue questionLoop
					}
					// Not yet visible; poll briefly, mirroring the numbered-form
					// custom-text advance below: if advanced, continue; else fall
					// through to the shared Right-based advance.
					notesSig := tuipending.PaneSignature(notesPane)
					advanced, err := r.waitForNextQuestionContent(ctx, window, notesSig, specs, qIdx+1, qIdx, 2*time.Second)
					if err != nil {
						return err
					}
					if advanced {
						continue questionLoop
					}
					// Not advanced yet; fall through to the shared Right-based advance below.
				}
			} else if spec.MultiSelect {
				// Ordinary (numbered or description) layout, multi-select
				// custom text. Navigate Down to the built-in custom row and
				// Enter to open it, exactly like the single-select path
				// below, but the commit sequence differs: on Claude Code
				// v2.1.233+ typing the literal text itself commits and
				// auto-checks the custom row, and a follow-up Enter would
				// toggle it back off. So no Enter follows SendLiteral here —
				// instead, Down once more (to the inline Next/Submit row)
				// then Enter both commits the row and advances the form.
				otherIdx := len(spec.Options)
				for qCursor < otherIdx {
					if err := r.tmux.SendKey(ctx, r.projectName, window, "Down"); err != nil {
						return fmt.Errorf("directorsess/runtime: send key %q: %w", "Down", err)
					}
					qCursor++
				}
				openSig := tuipending.PaneSignature(openPane)
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
					return fmt.Errorf("directorsess/runtime: open custom text input: %w", err)
				}
				if _, err := r.waitForPaneChange(ctx, window, openSig, qIdx); err != nil {
					return err
				}
				if err := r.tmux.SendLiteral(ctx, r.projectName, window, ans.CustomText); err != nil {
					return fmt.Errorf("directorsess/runtime: type custom text: %w", err)
				}
				// Best-effort confirmation that typing auto-checked the
				// custom row before moving on; the authoritative check
				// happens later against the persisted tool_result.
				r.waitForCheckboxChecked(ctx, window, otherIdx+1)

				navPane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
				if err != nil {
					return fmt.Errorf("directorsess/runtime: capture pane before multi-select custom text advance: %w", err)
				}
				navSig := tuipending.PaneSignature(navPane)
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Down"); err != nil {
					return fmt.Errorf("directorsess/runtime: send key %q: %w", "Down", err)
				}
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
					return fmt.Errorf("directorsess/runtime: commit multi-select custom text: %w", err)
				}
				if isLastQ {
					// Best-effort wait for the pane to settle into a
					// recognized review/submit-tab state before draining.
					// Without this, drainAskUserQuestionSubmit's very first
					// capture can land on a blank mid-transition frame (the
					// TUI redraw lags the Enter) that matches neither
					// detector, causing it to conclude the AskUserQuestion UI
					// is already gone and return success without ever
					// sending the review-confirm Enter — leaving the review
					// screen open and unconfirmed.
					r.waitForFinalQuestionAdvance(ctx, window, qIdx)
					return r.drainAskUserQuestionSubmit(ctx, window)
				}
				if _, err := r.waitForNextQuestionContent(ctx, window, navSig, specs, qIdx+1, qIdx, 2*time.Second); err != nil {
					return err
				}
				continue questionLoop
			} else {
				customFromNumberedForm := paneLooksLikeNumberedOptions(openPane) && !paneIsPreviewNotesLayout(openPane)
				useNumberShortcut := customFromNumberedForm
				if !useNumberShortcut {
					otherIdx := len(spec.Options)
					for qCursor < otherIdx {
						if err := r.tmux.SendKey(ctx, r.projectName, window, "Down"); err != nil {
							return fmt.Errorf("directorsess/runtime: send key %q: %w", "Down", err)
						}
						qCursor++
					}
					if customFromNumberedForm {
						openPane, err = r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
						if err != nil {
							return fmt.Errorf("directorsess/runtime: capture pane before open custom text: %w", err)
						}
					}
				}
				openSig := tuipending.PaneSignature(openPane)
				if useNumberShortcut {
					customKey := strconv.Itoa(len(spec.Options) + 1)
					if err := r.tmux.SendKey(ctx, r.projectName, window, customKey); err != nil {
						return fmt.Errorf("directorsess/runtime: open custom text input with key %q: %w", customKey, err)
					}
				} else {
					// Enter opens the text-input field.
					if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
						return fmt.Errorf("directorsess/runtime: open custom text input: %w", err)
					}
				}
				postOpenSig, err := r.waitForPaneChange(ctx, window, openSig, qIdx)
				if err != nil {
					return err
				}
				if err := r.tmux.SendLiteral(ctx, r.projectName, window, ans.CustomText); err != nil {
					return fmt.Errorf("directorsess/runtime: type custom text: %w", err)
				}
				// Commit the typed text and wait for the input field to close before
				// capturing the nav pane to locate Next/Submit.
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
					return fmt.Errorf("directorsess/runtime: commit custom text: %w", err)
				}
				if _, err := r.waitForPaneChange(ctx, window, postOpenSig, qIdx); err != nil {
					return err
				}
				if customFromNumberedForm {
					customPane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
					if err != nil {
						return fmt.Errorf("directorsess/runtime: capture pane after custom text: %w", err)
					}
					if paneContainsUncheckedCustomOption(customPane, ans.CustomText) {
						if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
							return fmt.Errorf("directorsess/runtime: select custom text option: %w", err)
						}
						customPane, err = r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
						if err != nil {
							return fmt.Errorf("directorsess/runtime: capture pane after custom select: %w", err)
						}
					}
					if isLastQ {
						// TUI may have auto-advanced to the submit/review screen after the
						// custom-text commit; go straight to drain if so.
						if paneLooksLikeAskUserQuestionReviewSubmit(customPane) {
							return r.drainAskUserQuestionSubmit(ctx, window)
						}
						// Not yet at the submit screen; fall through to Right-based advance.
					} else {
						// TUI may have auto-advanced to the next question after the custom-text
						// commit. Check the captured pane before sending any navigation keys.
						if paneActiveAskUserQuestionIndex(customPane, specs) == qIdx+1 {
							continue questionLoop
						}
						// Not yet visible; poll briefly using the same flow as the numbered-select
						// branch (1481-1489): if advanced, continue; else fall through to Right.
						customSig := tuipending.PaneSignature(customPane)
						advanced, err := r.waitForNextQuestionContent(ctx, window, customSig, specs, qIdx+1, qIdx, 2*time.Second)
						if err != nil {
							return err
						}
						if advanced {
							continue questionLoop
						}
						// Not advanced yet; fall through to the shared Right-based advance below.
					}
				}
			}
		}

		// Right advances to the next question tab (non-last) or to the ✔ Submit tab (last).
		if isLastQ {
			// A successful SendKey is not a TUI acknowledgement: check the observed
			// pane state before deciding whether Right is still needed, and after
			// sending it, wait for the pane to settle rather than assuming it landed.
			// The final selection's Enter can auto-advance straight to the review
			// screen (skipping the Submit tab entirely) on a timing-dependent race,
			// so Right must never be sent once the review screen is already showing.
			pane, captureErr := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
			isReview := captureErr == nil && paneLooksLikeAskUserQuestionReviewSubmit(pane)
			isSubmitTab := captureErr == nil && paneLooksLikeAskUserQuestionSubmitTab(pane)
			if !isReview && !isSubmitTab {
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Right"); err != nil {
					return fmt.Errorf("directorsess/runtime: send Right for question %d: %w", qIdx, err)
				}
				// A successful SendKey is not a TUI acknowledgement: best-effort wait
				// for the pane to settle on the Submit tab or review screen before
				// deciding what to send next. On timeout, fall through and send Enter
				// as before — never worse than the prior blind-Enter behavior.
				isReview = r.waitForFinalQuestionAdvance(ctx, window, qIdx)
			}
			if !isReview {
				// The ✔ Submit tab is focused; Enter submits the form. This may land
				// directly on the review/confirm screen or clear the form outright —
				// drainAskUserQuestionSubmit observes whichever it is.
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Enter"); err != nil {
					return fmt.Errorf("directorsess/runtime: send Submit Enter for question %d: %w", qIdx, err)
				}
			}
			return r.drainAskUserQuestionSubmit(ctx, window)
		}

		// Non-last question: resolve which tab is actually active before sending
		// any further key. waitForNextQuestionContent (if it ran above) returning
		// false only means the next question was not RECOGNIZED within its poll
		// window — it is not evidence the TUI stayed on qIdx. Sending Right
		// unconditionally on that assumption previously skipped an unanswered
		// question when the TUI had already auto-advanced (orcha-4izcsx).
		//
		// paneActiveAskUserQuestionIndex identifies a tab only via body content
		// (numbered options and/or question text). When BOTH the current and the
		// next question specs carry neither, no pane can ever positively
		// identify either tab, and — critically — no selection keypress was ever
		// sent for the (Options-less) current question in this iteration, so
		// there is nothing that could have raced an async auto-advance. That
		// combination is the only case where positive resolution is both
		// impossible and unnecessary: fall back to the original blind-Right +
		// waitForPaneChange behavior. The moment the CURRENT question has
		// content, a selection keypress was just sent and could have raced an
		// auto-advance, so this transition must go through the same resolution
		// ladder as the content-ful case below even though the next question
		// itself is unidentifiable — an unresolved outcome there fails closed
		// exactly like any other unresolved transition.
		curContentless := len(spec.Options) == 0 && spec.Question == ""
		if next := specs[qIdx+1]; curContentless && len(next.Options) == 0 && next.Question == "" {
			advPane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
			if err != nil {
				return fmt.Errorf("directorsess/runtime: capture pane before advancing to question %d (expected %q); pane: %s: %w",
					qIdx+2, next.Question, sanitizeAskUserQuestionPaneExcerpt("(no pane captured yet)"), err)
			}
			preSig := tuipending.PaneSignature(advPane)
			if err := r.tmux.SendKey(ctx, r.projectName, window, "Right"); err != nil {
				return fmt.Errorf("directorsess/runtime: send Right advancing to question %d (expected %q); pane: %s: %w",
					qIdx+2, next.Question, sanitizeAskUserQuestionPaneExcerpt(advPane), err)
			}
			if _, err := r.waitForTabContent(ctx, window, preSig, specs, qIdx+1, qIdx); err != nil {
				return err
			}
			continue questionLoop
		}

		resolvePane, err := r.tmux.CapturePane(ctx, r.projectName, window, pendingPromptCaptureLines)
		if err != nil {
			return fmt.Errorf("directorsess/runtime: capture pane before advancing to question %d (expected %q); pane: %s: %w",
				qIdx+2, specs[qIdx+1].Question, sanitizeAskUserQuestionPaneExcerpt("(no pane captured yet)"), err)
		}
		resolveSig := tuipending.PaneSignature(resolvePane)
		switch active := paneActiveAskUserQuestionIndex(resolvePane, specs); {
		case active == qIdx:
			// Genuinely still on the current question tab: advance normally.
			if err := r.tmux.SendKey(ctx, r.projectName, window, "Right"); err != nil {
				return fmt.Errorf("directorsess/runtime: send Right advancing to question %d (expected %q); pane: %s: %w",
					qIdx+2, specs[qIdx+1].Question, sanitizeAskUserQuestionPaneExcerpt(resolvePane), err)
			}
			// Wait for the next question's body content to appear before driving
			// it. Active-tab detection uses numbered options and/or the question
			// text, never the ☒/☐ tab markers (☒ marks answered, not active).
			if _, err := r.waitForTabContent(ctx, window, resolveSig, specs, qIdx+1, qIdx); err != nil {
				return err
			}
		case active == qIdx+1:
			// Already auto-advanced; detection above was merely late. Sending
			// Right here would skip the now-active, still-unanswered question.
			continue questionLoop
		case active > qIdx+1:
			// Overshot: rewind exactly once, then confirm landing on qIdx+1. No
			// retry loop beyond this single rewind attempt.
			for i := 0; i < active-(qIdx+1); i++ {
				if err := r.tmux.SendKey(ctx, r.projectName, window, "Left"); err != nil {
					return fmt.Errorf("directorsess/runtime: send Left rewinding to question %d (expected %q); pane: %s: %w",
						qIdx+2, specs[qIdx+1].Question, sanitizeAskUserQuestionPaneExcerpt(resolvePane), err)
				}
			}
			if _, err := r.waitForTabContent(ctx, window, resolveSig, specs, qIdx+1, qIdx); err != nil {
				return err
			}
		default:
			// Active tab unresolved — either ambiguous (two specs matched) or an
			// unexpected earlier question. Sending any key from an unknown
			// position risks mutating an unanswered question, so fail closed
			// without sending further keys.
			return fmt.Errorf("directorsess/runtime: cannot identify active tab before advancing to question %d (expected %q); pane: %s",
				qIdx+2, specs[qIdx+1].Question, sanitizeAskUserQuestionPaneExcerpt(resolvePane))
		}
	}
	return nil
}

// waitForFinalQuestionAdvance polls the pane after pressing Right on the final
// question until it settles into an observable state: either the ✔ Submit tab
// is focused, or the review/confirm screen is already showing (Claude can
// auto-advance straight past the Submit tab on a timing-dependent race). It
// never sends keys — the caller acts only on the returned state, never on the
// assumption that the prior Right landed as expected. On a capture error,
// context cancellation, or timeout it returns false (Submit tab assumed) so
// the caller falls through to send Enter exactly as the prior blind-Enter
// behavior did — this loop can only make the driver more correct, never less.
//
// Uses the same askUserQuestionSubmitDrainTimeout / askUserQuestionSubmitPollInterval
// tunables as drainAskUserQuestionSubmit so tests can bound both with one override.
func (r *Runtime) waitForFinalQuestionAdvance(ctx context.Context, windowID string, qIdx int) (isReview bool) {
	timeout := r.askUserQuestionSubmitDrainTimeout
	if timeout == 0 {
		timeout = askUserQuestionSubmitDrainTimeout
	}
	pollInterval := r.askUserQuestionSubmitPollInterval
	if pollInterval == 0 {
		pollInterval = askUserQuestionSubmitPollInterval
	}
	deadline := time.Now().Add(timeout)
	for {
		pane, captureErr := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if captureErr == nil {
			if paneLooksLikeAskUserQuestionReviewSubmit(pane) {
				return true
			}
			if paneLooksLikeAskUserQuestionSubmitTab(pane) {
				return false
			}
		}
		if !time.Now().Before(deadline) {
			return false
		}
		t := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

// drainAskUserQuestionSubmit waits for the AskUserQuestion UI to fully
// disappear after submission. A successful SendKey is never treated as
// acknowledgement of a TUI state transition: the review/confirm screen's
// Enter can be swallowed mid-transition, so this loop tracks the observed
// pane signature and bounded-retries the confirmation Enter (up to
// askUserQuestionReviewConfirmMaxAttempts) rather than latching a permanent
// "already sent" flag. It stops sending keys the instant the AskUserQuestion
// UI is no longer observed, so a stray Enter never leaks into Claude's next
// normal prompt.
func (r *Runtime) drainAskUserQuestionSubmit(ctx context.Context, windowID string) error {
	timeout := r.askUserQuestionSubmitDrainTimeout
	if timeout == 0 {
		timeout = askUserQuestionSubmitDrainTimeout
	}
	pollInterval := r.askUserQuestionSubmitPollInterval
	if pollInterval == 0 {
		pollInterval = askUserQuestionSubmitPollInterval
	}

	pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: capture pane after AskUserQuestion submit: %w", err)
	}
	if !paneHasPendingAskUserQuestionSubmit(pane) {
		return nil
	}

	confirmAttempts := 0
	lastReviewSig := ""
	if paneLooksLikeAskUserQuestionReviewSubmit(pane) {
		if err := r.tmux.SendKey(ctx, r.projectName, windowID, "Enter"); err != nil {
			return fmt.Errorf("directorsess/runtime: confirm AskUserQuestion review submit: %w", err)
		}
		confirmAttempts++
		lastReviewSig = tuipending.PaneSignature(pane)
	}

	deadline := time.Now().Add(timeout)
	lastPane := pane
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("directorsess/runtime: context done waiting for AskUserQuestion submit to drain (state=%s, sig=%q, confirmAttempts=%d, pane=%q): %w",
				classifyAskUserQuestionPane(lastPane), tuipending.PaneSignature(lastPane), confirmAttempts, sanitizeAskUserQuestionPaneExcerpt(lastPane), ctx.Err())
		case <-time.After(pollInterval):
		}

		pane, err = r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return fmt.Errorf("directorsess/runtime: capture pane while waiting for AskUserQuestion submit to drain: %w", err)
		}
		if !paneHasPendingAskUserQuestionSubmit(pane) {
			// The AskUserQuestion UI is gone — stop immediately, no further keys.
			return nil
		}
		if paneLooksLikeAskUserQuestionReviewSubmit(pane) && confirmAttempts < askUserQuestionReviewConfirmMaxAttempts {
			// Still on the review screen: either this is the first time we've
			// observed it (confirmAttempts == 0, e.g. the final selection's Enter
			// auto-advanced straight to review) or the same review signature has
			// persisted since our last confirmation Enter, meaning it was likely
			// swallowed mid-transition. Either way, bounded-retry the Enter.
			if err := r.tmux.SendKey(ctx, r.projectName, windowID, "Enter"); err != nil {
				return fmt.Errorf("directorsess/runtime: confirm AskUserQuestion review submit: %w", err)
			}
			confirmAttempts++
			lastReviewSig = tuipending.PaneSignature(pane)
		}
		lastPane = pane
		if !time.Now().Before(deadline) {
			break
		}
	}

	state := classifyAskUserQuestionPane(lastPane)
	sig := tuipending.PaneSignature(lastPane)
	excerpt := sanitizeAskUserQuestionPaneExcerpt(lastPane)
	if paneLooksLikeAskUserQuestionReviewSubmit(lastPane) {
		return fmt.Errorf("directorsess/runtime: AskUserQuestion review-submit screen remained after submit attempt (state=%s, sig=%q, confirmAttempts=%d, lastReviewSig=%q, pane=%q)",
			state, sig, confirmAttempts, lastReviewSig, excerpt)
	}
	return fmt.Errorf("directorsess/runtime: AskUserQuestion form remained after submit attempt (state=%s, sig=%q, confirmAttempts=%d, pane=%q)",
		state, sig, confirmAttempts, excerpt)
}

// classifyAskUserQuestionPane reports which AskUserQuestion UI state (if any)
// the pane currently shows, for diagnostic error messages.
func classifyAskUserQuestionPane(pane string) string {
	switch {
	case paneLooksLikeAskUserQuestionReviewSubmit(pane):
		return "review"
	case paneLooksLikeAskUserQuestionSubmitTab(pane):
		return "submit-tab"
	case tuipending.DetectAskUserQuestionForm(pane):
		return "form"
	default:
		return "unknown"
	}
}

// sanitizeAskUserQuestionPaneExcerpt returns a short, size-bounded excerpt of
// the pane's trailing non-empty lines, suitable for inclusion in an error
// message without dumping the full scrollback capture.
func sanitizeAskUserQuestionPaneExcerpt(pane string) string {
	const maxLines = 6
	const maxLineLen = 160
	raw := strings.Split(pane, "\n")
	var lines []string
	for i := len(raw) - 1; i >= 0 && len(lines) < maxLines; i-- {
		line := strings.TrimSpace(raw[i])
		if line == "" {
			continue
		}
		if len(line) > maxLineLen {
			line = line[:maxLineLen] + "…"
		}
		lines = append(lines, line)
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return strings.Join(lines, " | ")
}

// waitForPaneChange polls the tmux pane until its PaneSignature differs from
// preSig, using exponential backoff (10 ms, 20 ms, 40 ms, … doubling each
// attempt) capped at a total elapsed budget of approximately 1 second. Returns
// the new pane signature and a descriptive error if the pane never changes.
func (r *Runtime) waitForPaneChange(ctx context.Context, windowID, preSig string, qIdx int) (string, error) {
	const maxElapsed = time.Second
	deadline := time.Now().Add(maxElapsed)
	delay := 10 * time.Millisecond
	for {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", fmt.Errorf("directorsess/runtime: context done waiting for pane after question %d: %w", qIdx, ctx.Err())
		case <-t.C:
		}
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return "", fmt.Errorf("directorsess/runtime: capture pane polling after question %d: %w", qIdx, err)
		}
		if newSig := tuipending.PaneSignature(pane); newSig != preSig {
			return newSig, nil
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("directorsess/runtime: pane did not change within 1s after question %d", qIdx)
		}
		delay *= 2
	}
}

// waitForPaneChangeForTransition is waitForPaneChange's diagnostic-aware
// counterpart for the question-transition path: it retains the last
// successfully captured pane and, on every error branch, reports one-based
// question numbers plus the expected question text and a sanitized pane
// excerpt — matching the diagnostics waitForTabContent provides for
// content-bearing next specs. Used when next has no Options and no Question,
// so paneMatchesQuestionContent can never positively confirm it and a plain
// signature change is the only available signal.
func (r *Runtime) waitForPaneChangeForTransition(ctx context.Context, windowID, preSig string, next QuestionSpec, qIdx int) (string, error) {
	const maxElapsed = time.Second
	deadline := time.Now().Add(maxElapsed)
	delay := 10 * time.Millisecond
	lastPane := "(no pane captured yet)"
	for {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", fmt.Errorf("directorsess/runtime: context done waiting for question %d tab after question %d (expected %q); pane: %s: %w",
				qIdx+2, qIdx+1, next.Question, sanitizeAskUserQuestionPaneExcerpt(lastPane), ctx.Err())
		case <-t.C:
		}
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return "", fmt.Errorf("directorsess/runtime: capture pane polling for question %d tab (expected %q); pane: %s: %w",
				qIdx+2, next.Question, sanitizeAskUserQuestionPaneExcerpt(lastPane), err)
		}
		lastPane = pane
		if newSig := tuipending.PaneSignature(pane); newSig != preSig {
			return newSig, nil
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("directorsess/runtime: question %d tab did not appear within 1s after advancing from question %d (expected %q); pane: %s",
				qIdx+2, qIdx+1, next.Question, sanitizeAskUserQuestionPaneExcerpt(pane))
		}
		delay *= 2
	}
}

// waitForTabContent polls the tmux pane until the target question's body
// content is present, confirming the active question changed after pressing
// Right. Confirmation re-runs the same tiered strong/weak resolution used
// everywhere else — paneActiveAskUserQuestionIndex(pane, specs) must equal
// targetIdx — so a next question whose opening rows were clipped off the top
// of the pane (form taller than the tmux pane) is still confirmed through the
// weak tier, while an ambiguous pane confirms nothing and fails closed.
//
// The ☒/☐ tab markers are intentionally NOT used: ☒ marks an answered question,
// not the active one. All tab labels are always visible in the pane regardless
// of which question is active.
//
// Falls back to waitForPaneChangeForTransition when the target spec has no
// Options and no Question: no pane can ever positively identify such a spec,
// and no selection keypress raced an async advance for it. For non-empty specs
// the poller keeps running until body-content matches or the 2s deadline
// expires — a transient or loading pane never advances the driver.
func (r *Runtime) waitForTabContent(ctx context.Context, windowID, preSig string, specs []QuestionSpec, targetIdx, qIdx int) (string, error) {
	next := specs[targetIdx]
	if len(next.Options) == 0 && next.Question == "" {
		return r.waitForPaneChangeForTransition(ctx, windowID, preSig, next, qIdx)
	}
	const maxElapsed = 2 * time.Second
	deadline := time.Now().Add(maxElapsed)
	delay := 10 * time.Millisecond
	lastPane := "(no pane captured yet)"
	for {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", fmt.Errorf("directorsess/runtime: context done waiting for question %d tab after question %d (expected %q); pane: %s: %w",
				qIdx+2, qIdx+1, next.Question, sanitizeAskUserQuestionPaneExcerpt(lastPane), ctx.Err())
		case <-t.C:
		}
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return "", fmt.Errorf("directorsess/runtime: capture pane polling for question %d tab (expected %q); pane: %s: %w",
				qIdx+2, next.Question, sanitizeAskUserQuestionPaneExcerpt(lastPane), err)
		}
		lastPane = pane
		newSig := tuipending.PaneSignature(pane)
		if newSig != preSig && paneActiveAskUserQuestionIndex(pane, specs) == targetIdx {
			return newSig, nil
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("directorsess/runtime: question %d tab did not appear within 2s after advancing from question %d (expected %q); pane: %s",
				qIdx+2, qIdx+1, next.Question, sanitizeAskUserQuestionPaneExcerpt(pane))
		}
		delay *= 2
	}
}

// waitForNextQuestionContent is waitForTabContent's bounded-poll counterpart
// for the auto-advance detection after selecting an option: it waits up to
// timeout for the pane to move to specs[targetIdx] (confirmed via the same
// paneActiveAskUserQuestionIndex tiered resolution, so top-clipped next
// questions are recognized and ambiguous panes are not) and reports whether it
// advanced, without erroring on the timeout — the caller falls back to the
// manual Right-based advance.
func (r *Runtime) waitForNextQuestionContent(ctx context.Context, windowID, preSig string, specs []QuestionSpec, targetIdx, qIdx int, timeout time.Duration) (bool, error) {
	next := specs[targetIdx]
	deadline := time.Now().Add(timeout)
	delay := 10 * time.Millisecond
	lastPane := "(no pane captured yet)"
	for {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return false, fmt.Errorf("directorsess/runtime: context done waiting for question %d content after question %d (expected %q); pane: %s: %w",
				qIdx+2, qIdx+1, next.Question, sanitizeAskUserQuestionPaneExcerpt(lastPane), ctx.Err())
		case <-t.C:
		}
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return false, fmt.Errorf("directorsess/runtime: capture pane polling for question %d content (expected %q); pane: %s: %w",
				qIdx+2, next.Question, sanitizeAskUserQuestionPaneExcerpt(lastPane), err)
		}
		lastPane = pane
		newSig := tuipending.PaneSignature(pane)
		if newSig != preSig && paneActiveAskUserQuestionIndex(pane, specs) == targetIdx {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		delay *= 2
	}
}

// paneMatchesQuestionContent returns true when the pane body identifies the
// given question as the active one with STRONG evidence — the same match
// paneQuestionMatchStrength grades as paneQuestionStrongMatch (see
// paneMatchesQuestionContentStrong for the per-shape rules). Detection uses
// body content only — the ☒/☐ tab markers are never consulted (they mark
// answered state, not active).
//
// Weak evidence — a top-clipped question's trailing text, or the option-label
// set of a Question+Options spec whose opening was clipped away — is
// deliberately NOT consulted here. Callers that need the clipped-pane rescue
// must go through paneActiveAskUserQuestionIndex, whose uniqueness pass is the
// only place weak evidence can decide an index; that keeps the options-only
// false positive rejected in orcha-4izcsx impossible (see
// paneQuestionMatchStrength for why the weak tier does not reintroduce it).
func paneMatchesQuestionContent(pane string, spec QuestionSpec) bool {
	return paneQuestionMatchStrength(pane, spec) == paneQuestionStrongMatch
}

// paneMatchesQuestionContentStrong reports whether the pane body contains the
// given question as the active question using the strong evidence tier —
// exactly the detection logic paneMatchesQuestionContent has always used, so
// every pane that resolves strongly today keeps resolving identically:
//
//   - Options + Question both set: question text is the active-tab signal, via a
//     two-stage match. The full normalized question text is tried first (cheap,
//     strict, unchanged behaviour for non-decorated panes). If that fails, a
//     match on the first askUserQuestionMatchPrefixChars normalized characters
//     of the question is tried, tolerating a render decoration (e.g. a
//     box-drawing gutter glyph at a wrap boundary) or truncation anywhere past
//     that prefix. Both stages are distinct per question and wrap-tolerant
//     across all layouts (plain numbered, preview/notes, description). The
//     adjacent-same-options guard holds because distinct question texts prevent
//     false positives when two questions share the same option set (e.g. both
//     "Yes/No") — options-only detection is never used when Question is set.
//     An options-only fallback was deliberately rejected (see orcha-4izcsx):
//     it would false-positive whenever two adjacent questions share an option
//     set, which is worse than an honest error. The prefix approach keeps the
//     disambiguation property instead of discarding it — distinct questions
//     still differ within their opening prefix — at the cost of a documented
//     limit: two questions sharing a prefix longer than the constant are no
//     longer distinguishable and are reported ambiguous (-1) rather than one
//     being silently picked.
//   - Options only: options alone decide (numbered labels are distinct enough).
//   - Question only: normalized substring match of the full question text.
//     No prefix fallback here — with no options to help disambiguate, a
//     prefix-only match on a long question could match an unrelated pane that
//     merely shares the same opening words, which is a worse failure mode
//     than the honest non-match this branch fell back to before.
func paneMatchesQuestionContentStrong(pane string, spec QuestionSpec) bool {
	if len(spec.Options) > 0 && spec.Question != "" {
		return containsNormalizedTextWithPrefixFallback(pane, spec.Question)
	}
	preview := paneIsPreviewNotesLayout(pane)
	if len(spec.Options) > 0 {
		if preview || paneIsDescriptionLayout(pane) {
			// No question text: match numbered prefix + leading label segment before
			// the soft-wrap boundary (the label start IS a contiguous substring).
			// Both preview/notes and description layouts render long labels that
			// soft-wrap, so exact contiguous matching fails on narrow panes.
			return paneContainsNumberedOptionsWrapTolerant(pane, spec.Options)
		}
		return paneContainsNumberedOptions(pane, spec.Options)
	}
	if spec.Question != "" {
		return containsNormalizedText(pane, spec.Question)
	}
	return false
}

// paneQuestionMatch grades how strongly a pane's body identifies a question
// spec as the active one.
type paneQuestionMatch int

const (
	// paneQuestionNoMatch: the pane's body does not identify the spec.
	paneQuestionNoMatch paneQuestionMatch = iota
	// paneQuestionWeakMatch: the strong tier found nothing, but a
	// top-clipping-tolerant signal matches on a pane that looks like an
	// AskUserQuestion form. Weak evidence never decides an index on its own —
	// only through paneActiveAskUserQuestionIndex's uniqueness pass.
	paneQuestionWeakMatch
	// paneQuestionStrongMatch: the evidence paneMatchesQuestionContent has
	// always required (see paneMatchesQuestionContentStrong).
	paneQuestionStrongMatch
)

// askUserQuestionMatchSuffixChars bounds the weak tier's trailing-segment
// match in paneQuestionMatchStrength. It mirrors askUserQuestionMatchPrefixChars:
// long enough that two different questions are very unlikely to share it (so
// the match stays a reliable disambiguator), and short enough to sit inside
// the rows that survive when Claude Code renders an AskUserQuestion form
// taller than the tmux pane and clips the opening rows. Deeper capture cannot
// recover those rows — the full-screen TUI redraws them from its own viewport
// state, so they never become ordinary shell scrollback — which is why the
// suffix (not a shorter prefix) is the usable signal.
const askUserQuestionMatchSuffixChars = 70

// paneQuestionMatchStrength grades the match between pane and spec.
//
// Strong tier — exactly paneMatchesQuestionContentStrong (see it for the
// per-shape rules and the orcha-4izcsx options-only rejection).
//
// Weak tier — evaluated only when the strong tier found nothing for this spec,
// and only on a pane that actually looks like an AskUserQuestion form
// (paneLooksLikeNumberedOptions: at least a numbered "1. " option row). Either
// signal alone yields weak:
//
//   - a normalized TRAILING segment of the question — the last
//     askUserQuestionMatchSuffixChars runes of the normalized question text,
//     matched through normalizePaneTextForMatch so gutter decoration and
//     wrapping are tolerated. This rescues the reported top-clipping incident:
//     an AUQ form taller than the pane loses its tab header and the first half
//     of a long question, so neither the full text nor its leading
//     askUserQuestionMatchPrefixChars prefix is present, but the question's
//     tail is still visible above the option rows. The numbered-options
//     requirement is what keeps arbitrary prose in a non-form pane (e.g. a
//     transcript echo of the question text) from ever resolving to a question.
//   - the spec's option labels, reusing paneContainsNumberedOptions /
//     paneContainsNumberedOptionsWrapTolerant with the same
//     paneIsPreviewNotesLayout / paneIsDescriptionLayout selection the
//     options-only strong branch performs. This only adds evidence for
//     Question+Options specs — for options-only specs the strong tier already
//     ran exactly this match — and rescues panes where even the question text
//     is fully clipped.
//
// Why the weak tier does not reintroduce the options-only false positive
// rejected in card orcha-4izcsx: options are WEAK evidence and can only decide
// through paneActiveAskUserQuestionIndex's uniqueness pass, which requires
// exactly one spec to match at a tier. Two adjacent questions sharing an
// option set both weak-match such a pane, so the result is ambiguous (-1) —
// fail-closed, exactly what orcha-4izcsx demanded — instead of one being
// silently picked. And whenever any spec still matches strongly (e.g. the
// visible question text), the strong pass decides first and weak matches are
// never consulted, so no pane that resolves today changes meaning.
func paneQuestionMatchStrength(pane string, spec QuestionSpec) paneQuestionMatch {
	if paneMatchesQuestionContentStrong(pane, spec) {
		return paneQuestionStrongMatch
	}
	// Weak-tier guard: trust weak evidence only on a pane that actually looks
	// like an AskUserQuestion form — at minimum a numbered "1. " option row.
	// The suffix signal below needs this guard because question prose alone
	// proves nothing about which (or whether any) form is showing; the
	// option-label signal implicitly needs it too, and this makes it explicit.
	if !paneLooksLikeNumberedOptions(pane) {
		return paneQuestionNoMatch
	}
	if spec.Question != "" && containsNormalizedTrailingText(pane, spec.Question) {
		return paneQuestionWeakMatch
	}
	if len(spec.Options) > 0 && spec.Question != "" {
		// Question+Options spec whose question text is fully clipped: fall back
		// to the option-label set, with the same layout selection the options-only
		// strong branch performs (labels soft-wrap in preview/notes and
		// description layouts).
		if paneIsPreviewNotesLayout(pane) || paneIsDescriptionLayout(pane) {
			if paneContainsNumberedOptionsWrapTolerant(pane, spec.Options) {
				return paneQuestionWeakMatch
			}
			return paneQuestionNoMatch
		}
		if paneContainsNumberedOptions(pane, spec.Options) {
			return paneQuestionWeakMatch
		}
	}
	return paneQuestionNoMatch
}

// containsNormalizedTrailingText reports whether pane contains the last
// askUserQuestionMatchSuffixChars runes of text as a substring. text is
// normalized the way containsNormalizedText normalizes it (whitespace runs,
// including newlines, collapsed to single spaces); pane goes through
// normalizePaneTextForMatch, which additionally strips a leading
// render-decoration glyph from each line so gutter-wrapped question rows
// still match. Used by paneQuestionMatchStrength's weak tier to identify a
// question whose opening (and therefore also its leading
// askUserQuestionMatchPrefixChars prefix) was clipped off the top of the pane.
func containsNormalizedTrailingText(pane, text string) bool {
	normText := strings.Join(strings.Fields(text), " ")
	runes := []rune(normText)
	if len(runes) == 0 {
		return false
	}
	if len(runes) > askUserQuestionMatchSuffixChars {
		runes = runes[len(runes)-askUserQuestionMatchSuffixChars:]
	}
	return strings.Contains(normalizePaneTextForMatch(pane), string(runes))
}

// paneActiveAskUserQuestionIndex returns the index of the single spec the pane
// body identifies as the active question, or -1. See
// paneActiveAskUserQuestionIndexResult for the two-pass strong/weak resolution
// and its fail-closed rules.
func paneActiveAskUserQuestionIndex(pane string, specs []QuestionSpec) int {
	idx, _ := paneActiveAskUserQuestionIndexResult(pane, specs)
	return idx
}

// paneActiveAskUserQuestionIndexResult resolves the active question tab from
// the pane's body content in two passes over the specs:
//
//	pass 1: specs with a strong match (paneQuestionStrongMatch) — exactly one
//	        resolves the pane; more than one is ambiguous and fails closed (-1).
//	pass 2 (only when pass 1 found none): specs with a weak match
//	        (paneQuestionWeakMatch) — exactly one resolves the pane; zero or
//	        more than one fails closed (-1).
//
// Every pane that resolves today keeps resolving the same way: the strong pass
// is unchanged prior behavior, and the weak pass is reached only where the old
// path found nothing. Ambiguity at either tier returns -1, so callers fail
// closed (no keys sent) rather than guess — including the top-clipped case
// where two submitted questions are indistinguishable from the visible pane
// (same visible question suffix AND same option labels).
//
// The bool result reports why idx is -1: true means two or more specs matched
// at the same tier (ambiguous), false means no spec matched at any tier. It
// only carries meaning when idx is -1.
func paneActiveAskUserQuestionIndexResult(pane string, specs []QuestionSpec) (idx int, ambiguous bool) {
	for _, tier := range []paneQuestionMatch{paneQuestionStrongMatch, paneQuestionWeakMatch} {
		found := -1
		for i, spec := range specs {
			if paneQuestionMatchStrength(pane, spec) != tier {
				continue
			}
			if found != -1 {
				return -1, true
			}
			found = i
		}
		if found != -1 {
			return found, false
		}
	}
	return -1, false
}

// askUserQuestionMatchPrefixChars bounds the fallback prefix match in
// containsNormalizedText. It must be long enough that two different questions
// are very unlikely to share it (so the match stays a reliable disambiguator),
// and short enough that it sits well inside the first rendered row even on a
// narrow pane (so it survives whatever decoration or truncation appears past
// it).
const askUserQuestionMatchPrefixChars = 70

// containsNormalizedText reports whether pane contains text as a substring
// after collapsing runs of whitespace (including newlines) in both strings and
// stripping a leading render-decoration glyph (a box-drawing gutter or bullet)
// from each pane line. This tolerates line-wrapping in narrow tmux panes, plus
// decoration Claude Code inserts at wrap boundaries.
func containsNormalizedText(pane, text string) bool {
	normPane := normalizePaneTextForMatch(pane)
	normText := strings.Join(strings.Fields(text), " ")
	return strings.Contains(normPane, normText)
}

// containsNormalizedTextWithPrefixFallback behaves like containsNormalizedText,
// but if the full normalized text does not match, it retries against just the
// first askUserQuestionMatchPrefixChars runes of the normalized text,
// tolerating decoration or truncation that occurs deeper into a long question.
// This fallback is only safe when Options are also set to disambiguate — see
// paneMatchesQuestionContent.
func containsNormalizedTextWithPrefixFallback(pane, text string) bool {
	if containsNormalizedText(pane, text) {
		return true
	}
	normPane := normalizePaneTextForMatch(pane)
	normText := strings.Join(strings.Fields(text), " ")
	prefix := []rune(normText)
	if len(prefix) > askUserQuestionMatchPrefixChars {
		prefix = prefix[:askUserQuestionMatchPrefixChars]
	}
	if len(prefix) == 0 {
		return false
	}
	return strings.Contains(normPane, string(prefix))
}

// paneLineDecorationGlyphs are box-drawing gutter and bullet characters that
// Claude Code renders as the LEADING visible token of a wrapped pane line.
// They are stripped only in that leading position — never mid-line, since the
// same characters legitimately appear inside option-description text and
// preview boxes, where stripping them would corrupt the pane text and create
// false positives.
var paneLineDecorationGlyphs = []string{"│", "┃", "┆", "┊", "├", "●"}

// normalizePaneTextForMatch strips a leading decoration glyph from each pane
// line, then collapses whitespace runs (including newlines) into single
// spaces.
func normalizePaneTextForMatch(pane string) string {
	lines := strings.Split(pane, "\n")
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		for _, glyph := range paneLineDecorationGlyphs {
			if rest, ok := strings.CutPrefix(trimmed, glyph); ok {
				trimmed = rest
				break
			}
		}
		lines[i] = trimmed
	}
	return strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
}

func paneContainsNumberedOptions(pane string, options []string) bool {
	for idx, option := range options {
		if !paneContainsNumberedOption(pane, idx+1, option) {
			return false
		}
	}
	return true
}

func paneContainsNumberedOption(pane string, num int, option string) bool {
	prefixes := []string{
		fmt.Sprintf("%d. %s", num, option),
		fmt.Sprintf("%d. [ ] %s", num, option),
		fmt.Sprintf("%d. [x] %s", num, option),
		fmt.Sprintf("%d. [X] %s", num, option),
		fmt.Sprintf("%d. [✔] %s", num, option),
	}
	for _, prefix := range prefixes {
		if strings.Contains(pane, prefix) {
			return true
		}
	}
	return false
}

// paneIsPreviewNotesLayout returns true when the pane shows the Claude
// preview/notes layout: single-select options with side-by-side preview boxes
// and a "n to add notes" footer affordance. In this layout option labels
// soft-wrap across terminal rows with preview-box columns interleaved, so the
// full label text is not a contiguous substring of the captured pane.
// "n to add notes" is only injected into the footer of preview-option question
// tabs; plain numbered forms and permission dialogs do not contain it.
//
// Claude Code 2.1.339+ forms have no such layout, so text in one that merely
// contains "Notes:" must not select it.
func paneIsPreviewNotesLayout(pane string) bool {
	return (strings.Contains(pane, "n to add notes") || strings.Contains(pane, "Notes:")) &&
		!tuipending.DetectAskHeaderForm(pane)
}

// paneIsDescriptionLayout returns true when the pane shows the Claude Code
// description layout: numbered single-select options where each option has a
// label followed by a per-option description line, rendered with [ ] checkboxes
// but without a side-by-side preview box or "n to add notes" footer. In this
// layout option labels may soft-wrap across terminal rows. Numeric keypresses
// are a no-op in this layout; cursor-navigation (Down+Enter) must be used.
func paneIsDescriptionLayout(pane string) bool {
	return !paneIsPreviewNotesLayout(pane) && strings.Contains(pane, "[ ]")
}

// paneContainsNumberedOptionsWrapTolerant checks all options using the
// wrap-tolerant variant (for use in preview/notes layout where labels wrap).
func paneContainsNumberedOptionsWrapTolerant(pane string, options []string) bool {
	for idx, option := range options {
		if !paneContainsNumberedOptionWrapTolerant(pane, idx+1, option) {
			return false
		}
	}
	return true
}

// paneContainsNumberedOptionWrapTolerant matches option N in preview/notes or
// description layout where the label may soft-wrap across rows. For each pane
// line starting with "N. " (optionally preceded by the ❯ cursor), it strips
// any checkbox marker ("[ ] ", "[x] ", "[X] ") that description-layout renders
// before each label, then checks whether the rest of the line is a non-empty
// prefix of the option label (label wraps beyond the line) or the option label
// is a prefix of the rest (label fits on the line). Exact-match is attempted
// first so non-wrapping panes still use the cheaper path.
func paneContainsNumberedOptionWrapTolerant(pane string, num int, option string) bool {
	if paneContainsNumberedOption(pane, num, option) {
		return true
	}
	numberPrefix := fmt.Sprintf("%d. ", num)
	for _, line := range strings.Split(pane, "\n") {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "❯"))
		trimmed = strings.TrimSpace(trimmed)
		if !strings.HasPrefix(trimmed, numberPrefix) {
			continue
		}
		after := strings.TrimPrefix(trimmed, numberPrefix)
		if after == "" {
			continue
		}
		// Description layout renders "[ ] " / "[x] " / "[X] " before each label;
		// strip it so the prefix comparison operates on the bare label text.
		for _, cb := range []string{"[ ] ", "[x] ", "[X] ", "[✔] "} {
			if strings.HasPrefix(after, cb) {
				after = strings.TrimPrefix(after, cb)
				break
			}
		}
		if strings.HasPrefix(option, after) || strings.HasPrefix(after, option) {
			return true
		}
	}
	return false
}

// paneActiveOptionIndex returns the 1-based index of the option row whose first
// visible character (after TrimSpace) is the cursor glyph ❯. It reuses the same
// "N. " prefix + checkbox-strip parsing as paneContainsNumberedOptionWrapTolerant.
// Returns 0 when no cursor row is found (no ❯ visible, or pane capture failed).
func paneActiveOptionIndex(pane string) int {
	for _, line := range strings.Split(pane, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "❯") {
			continue
		}
		// Strip the cursor glyph and any surrounding space.
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "❯"))
		// Parse "N. " prefix.
		dotIdx := strings.Index(rest, ". ")
		if dotIdx <= 0 {
			continue
		}
		numStr := rest[:dotIdx]
		n, err := strconv.Atoi(numStr)
		if err != nil || n <= 0 {
			continue
		}
		return n
	}
	return 0
}

// paneOptionChecked returns whether the option row numbered num (1-based) is
// rendered with a checked checkbox ("[x] ", "[X] ", or the "[✔] " glyph Claude
// Code renders for a multi-select row auto-checked by typing custom text —
// see internal/tuipending/testdata/askuserquestion_v2.1.233_multiselect_customtext_pane.txt
// and docs/internal/AskUserQuestionsScenarios.md's "Final Question
// Multi-Select With Multiple Selections" observation, which shows the same
// glyph on ordinary checked multi-select options), regardless of whether the
// ❯ cursor is currently on that row. Uses the same "N. " prefix parsing as
// paneActiveOptionIndex. Returns false when the row is not found.
func paneOptionChecked(pane string, num int) bool {
	numberPrefix := fmt.Sprintf("%d. ", num)
	for _, line := range strings.Split(pane, "\n") {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "❯"))
		trimmed = strings.TrimSpace(trimmed)
		if !strings.HasPrefix(trimmed, numberPrefix) {
			continue
		}
		after := strings.TrimPrefix(trimmed, numberPrefix)
		return strings.HasPrefix(after, "[x] ") || strings.HasPrefix(after, "[X] ") || strings.HasPrefix(after, "[✔] ")
	}
	return false
}

// waitForCheckboxChecked polls until paneOptionChecked reports that option
// targetIdx (1-based) is checked, or until the bounded timeout (mirror of
// askUserQuestionSubmitDrainTimeout / askUserQuestionSubmitPollInterval)
// elapses. On timeout or capture error it returns without error: this is a
// best-effort confirmation, and the caller has no better recovery than
// proceeding — the authoritative check happens later against the persisted
// tool_result.
func (r *Runtime) waitForCheckboxChecked(ctx context.Context, windowID string, targetIdx int) {
	timeout := r.askUserQuestionSubmitDrainTimeout
	if timeout == 0 {
		timeout = askUserQuestionSubmitDrainTimeout
	}
	pollInterval := r.askUserQuestionSubmitPollInterval
	if pollInterval == 0 {
		pollInterval = askUserQuestionSubmitPollInterval
	}
	deadline := time.Now().Add(timeout)
	for {
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return
		}
		if paneOptionChecked(pane, targetIdx) {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// waitForCursorOnOption polls until paneActiveOptionIndex reports that the ❯
// cursor sits on the 1-based targetIdx row, or until the bounded timeout (mirror
// of askUserQuestionSubmitDrainTimeout / askUserQuestionSubmitPollInterval) elapses.
// On timeout or capture error the function returns without error so the caller
// (which will send Enter next) is never worse than the previous blind-Enter path.
func (r *Runtime) waitForCursorOnOption(ctx context.Context, windowID string, targetIdx int) {
	timeout := r.askUserQuestionSubmitDrainTimeout
	if timeout == 0 {
		timeout = askUserQuestionSubmitDrainTimeout
	}
	pollInterval := r.askUserQuestionSubmitPollInterval
	if pollInterval == 0 {
		pollInterval = askUserQuestionSubmitPollInterval
	}
	deadline := time.Now().Add(timeout)
	for {
		pane, err := r.tmux.CapturePane(ctx, r.projectName, windowID, pendingPromptCaptureLines)
		if err != nil {
			return
		}
		if paneActiveOptionIndex(pane) == targetIdx {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

func paneContainsUncheckedCustomOption(pane, customText string) bool {
	return strings.Contains(pane, "[ ] "+customText)
}

func paneHasPendingAskUserQuestionSubmit(pane string) bool {
	return paneLooksLikeAskUserQuestionReviewSubmit(pane) ||
		paneLooksLikeAskUserQuestionSubmitTab(pane) ||
		tuipending.DetectAskUserQuestionForm(pane)
}

func paneLooksLikeAskUserQuestionReviewSubmit(pane string) bool {
	return strings.Contains(pane, "Review your answers") ||
		strings.Contains(pane, "Ready to submit your answers?") ||
		strings.Contains(pane, "Submit answers")
}

// paneLooksLikeAskUserQuestionSubmitTab detects the v2.1.166+ AUQ layout
// where the ✔ Submit tab is focused (no ❯ option cursor on any option).
// Requires BOTH a tab-row signal and a footer signal, AND the absence of any
// ❯ option cursor line: normal question tabs also display "✔ Submit" in the
// tab row and carry the same footer text, but always show a ❯ as the leading
// visible character of one option row.
//
// The ❯ check is line-level (HasPrefix after TrimSpace) rather than a
// full-pane Contains so that ❯ appearing inside option-description text does
// not produce a false-negative.
func paneLooksLikeAskUserQuestionSubmitTab(pane string) bool {
	tabRowOK := false
	for _, line := range strings.Split(pane, "\n") {
		// Any line whose first visible character is ❯ is an active option cursor:
		// this is a normal question-tab pane, not the Submit tab.
		if strings.HasPrefix(strings.TrimSpace(line), "❯") {
			return false
		}
		if strings.Contains(line, "✔ Submit") && (strings.Contains(line, "← ") || strings.Contains(line, " →")) {
			tabRowOK = true
		}
	}
	if !tabRowOK {
		return false
	}
	return strings.Contains(pane, "Tab to switch questions") ||
		strings.Contains(pane, "n to add notes") ||
		strings.Contains(pane, "Chat about this")
}

func paneLooksLikeNumberedOptions(pane string) bool {
	lines := strings.Split(pane, "\n")
	for _, line := range lines {
		// Claude Code 2.1.339+ indents the cursor row.
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "❯"))
		if strings.HasPrefix(line, "1. ") {
			return true
		}
	}
	return false
}

// EndSession stops the running director session and marks it closed. It is
// idempotent: calling it on an already-ended or non-existent session returns nil.
func (r *Runtime) EndSession(ctx context.Context, sessionID string) error {
	r.cancelBypassPoller(sessionID)
	r.cancelTuiApprovalDetector(sessionID)
	sess, err := r.store.Get(ctx, sessionID)
	if errors.Is(err, ErrSessionNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("directorsess/runtime: get session for end: %w", err)
	}
	if sess.Status == "closed" {
		return nil
	}
	if sess.TmuxWindow != "" {
		r.finalizeCapture(ctx, sess.TmuxWindow)
		if killErr := r.tmux.KillWindow(ctx, r.projectName, sess.TmuxWindow); killErr != nil {
			if !errors.Is(killErr, tmux.ErrWindowNotFound) {
				return fmt.Errorf("directorsess/runtime: kill window: %w", killErr)
			}
		}
	}

	RemoveUploads(r.projectDir, sessionID)

	return r.store.Close(ctx, sessionID)
}
