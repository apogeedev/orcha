package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/dispatch"
	"orcha/internal/gitworktree"
	"orcha/internal/roles"
	"orcha/internal/tmux"
	"orcha/internal/trackerstore"
	"orcha/internal/tuipending"
)

const (
	defaultPaneLines = 200
)

// TmuxClient is the subset of tmux functionality used by the dashboard API.
type TmuxClient interface {
	ListWindows(ctx context.Context, session string) ([]tmux.Window, error)
	CapturePane(ctx context.Context, session, window string, lastN int) (string, error)
	CapturePaneStyled(ctx context.Context, session, window string, lastN int) (string, error)
}

// agentPaneCaptureLines is the pane depth used when scanning for pending prompts
// in agent windows. 0 tells tmux.Client.CapturePane to capture the current
// visible pane only (no -S scrollback offset): a startup select dialog can
// render near the top of a tall pane, and a fixed line count smaller than the
// pane height would silently truncate the dialog's heading off the capture
// (see orcha-hb5rmn review notes).
const agentPaneCaptureLines = 0

// WorkingStatusPaneCaptureLines is the pane depth used when scanning for the
// Claude TUI status line. 50 raw lines gives ample non-empty lines for the
// workingstatus parser's 20-line tail window.
const WorkingStatusPaneCaptureLines = 50

// AgentPromptSender is the subset of tmux.Client needed to answer pending
// prompts in agent windows.
type AgentPromptSender interface {
	CapturePane(ctx context.Context, session, window string, lastN int) (string, error)
	CapturePaneStyled(ctx context.Context, session, window string, lastN int) (string, error)
	SendPrompt(ctx context.Context, session, window, prompt string) error
	SendLiteral(ctx context.Context, session, window, text string) error
	// SendKey sends a raw tmux key name (e.g. "Down", "Up", "Enter") without
	// the -l literal flag. Used for TUI navigation in runtimes like opencode
	// whose select dialogs respond to arrow keys rather than typed text.
	SendKey(ctx context.Context, session, window, key string) error
	// SendKeys sends several keys in one tmux command.
	SendKeys(ctx context.Context, session, window string, keys ...string) error
}

// AssignmentLoader loads the daemon's persisted active assignment state.
type AssignmentLoader interface {
	Load(ctx context.Context) ([]AgentAssignment, error)
}

// AgentAssignment is the persisted assignment shape needed by the dashboard.
type AgentAssignment struct {
	Issue          trackerstore.IssueRef
	Role           roles.Role
	Runtime        agentruntime.Name
	Window         string
	Worktree       gitworktree.Lease
	AwaitingReview bool
}

// Agent is the per-window payload returned by GET /api/agents.
type Agent struct {
	ID                string `json:"id"`
	IssueID           string `json:"issueId"`
	CardID            string `json:"card_id"`
	Role              string `json:"role"`
	Runtime           string `json:"runtime"`
	Model             string `json:"model,omitempty"`
	Effort            string `json:"effort,omitempty"`
	Fallback          bool   `json:"fallback"`
	AgentOverride     string `json:"agentOverride,omitempty"`
	LaunchedAgent     string `json:"launchedAgent,omitempty"`
	MaxRoundsOverride int    `json:"maxRoundsOverride,omitempty"`
	Human             bool   `json:"human,omitempty"`
	// LaunchedRuntime is the card's runtime label. Runtime describes the live window.
	LaunchedRuntime string                    `json:"launchedRuntime"`
	FallbackFor     string                    `json:"fallbackFor,omitempty"`
	Status          string                    `json:"status"`
	Window          string                    `json:"window"`
	ResetTarget     string                    `json:"resetTarget,omitempty"`
	PendingPrompt   *tuipending.PendingPrompt `json:"pendingPrompt,omitempty"`
	// UsageLimit is the provider usage-limit failure the card's conversation
	// is stopped on (same shape as a director session's usageLimit).
	UsageLimit *directorUsageLimitJSON `json:"usageLimit,omitempty"`
}

// UsageLimitSource reports the usage-limit failure a card's conversation is
// stopped on, or nil. *conversation.Store implements it.
type UsageLimitSource interface {
	ActiveUsageLimit(ctx context.Context, cardID string) (*conversation.UsageLimit, error)
}

// AgentsOption configures AgentsHandler.
type AgentsOption func(*agentsOptions)

type agentsOptions struct {
	usageLimits  UsageLimitSource
	resetTargets AgentResetter
	windowLocks  *AgentWindowLocks
}

// WithAgentWindowLocks shares the state of AgentAnswerPromptHandler, so that
// both handlers give an OpenCode rejection form the same prompt ID.
func WithAgentWindowLocks(locks *AgentWindowLocks) AgentsOption {
	return func(o *agentsOptions) { o.windowLocks = locks }
}

// WithUsageLimits wires the conversation store that fills Agent.UsageLimit.
// A nil store leaves the field unset.
func WithUsageLimits(store *conversation.Store) AgentsOption {
	return func(o *agentsOptions) {
		if store != nil {
			o.usageLimits = store
		}
	}
}

// PaneOutput is the body returned by the agent and director output endpoints.
type PaneOutput struct {
	Window     string    `json:"window"`
	Lines      []string  `json:"lines"`
	CapturedAt time.Time `json:"capturedAt"`
}

// NoAssignments is the AssignmentLoader for the 2.0 daemon: bdd (assignee,
// worktree, labels) plus deterministic window names replaced the persisted
// assignments file, so there is nothing to load. Window/card correlation is
// slated to move to the trackerstore-backed web API.
type NoAssignments struct{}

// Load always reports no assignments.
func (NoAssignments) Load(context.Context) ([]AgentAssignment, error) { return nil, nil }

// AgentsHandler returns an http.Handler for GET /api/agents.
func AgentsHandler(tmuxClient TmuxClient, session string, lister Lister, logger *slog.Logger, opts ...AgentsOption) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	var o agentsOptions
	for _, opt := range opts {
		opt(&o)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := buildAgents(r.Context(), tmuxClient, session, lister, o.usageLimits, o.resetTargets)
		if err != nil {
			logger.Warn("api.agents.error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		if o.windowLocks != nil {
			for _, agent := range resp {
				o.windowLocks.bindRejection(tmuxTargetFromDisplay(session, agent.Window), agent.PendingPrompt)
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

// AgentWindowLocks guards against concurrent answer submissions to the same
// agent window. It is shared by every handler that types into agent windows,
// so their key sequences cannot interleave. Keys are tmux window targets as
// returned by tmuxTargetFromDisplay.
type AgentWindowLocks struct {
	sync.Map
	// rejections maps a window to the prompt ID of the OpenCode request that
	// orcha last chose to reject there. The feedback form that follows does not
	// show its request.
	rejections sync.Map
}

// bindRejection adds the request being rejected to the ID of an OpenCode
// feedback form and returns that request's prompt ID. It returns "" and leaves
// the prompt unchanged if orcha did not open a form in this window.
func (l *AgentWindowLocks) bindRejection(window string, prompt *tuipending.PendingPrompt) string {
	if prompt == nil || prompt.Kind != tuipending.KindOpencodeReject {
		return ""
	}
	request, ok := l.rejections.Load(window)
	if !ok {
		return ""
	}
	prompt.ID += "|" + url.QueryEscape(request.(string))
	return request.(string)
}

// AgentAnswerPromptHandler returns an http.Handler for
// POST /api/agents/{name}/answer-prompt. It re-captures the named agent
// window, validates the requested key against the currently visible prompt,
// and delivers the response.
//
// For Claude: validates the key is a listed option digit, sends it as a
// literal keystroke followed by Enter.
//
// For opencode: validates the key is one of "once"/"always"/"reject", navigates
// the TUI select dialog to the correct option using arrow keys, then confirms
// with Enter. "always" is valid only when OpenCode offers it. Rejecting a child
// session's request opens a second dialog for feedback. Submit that separate
// prompt's ID with key "confirm-reject" and optional reason text.
//
// OpenCode hides the request while "always" is highlighted and in the feedback
// form. If the server cannot tell which request that is, it brings the request
// back on screen and returns 409, so that the client can answer it knowingly.
//
// The prompt_id body field is a stability guard: when provided, the
// server validates that the currently visible prompt has the same ID before
// sending any keys. A mismatch (prompt already answered or a new dialog
// appeared) returns 409 Conflict.
//
// Only one answer per window is processed at a time. A concurrent second
// request while the first is still in flight returns 409 Conflict immediately.
//
// The {name} path parameter is the display window string (e.g. "orcha:1"),
// URL-encoded. Go 1.22+ path params decode it automatically.
func AgentAnswerPromptHandler(sender AgentPromptSender, session string, inFlight *AgentWindowLocks, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		displayWindow := r.PathValue("name")
		if strings.TrimSpace(displayWindow) == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("window name is required"))
			return
		}

		var body struct {
			Key      string `json:"key"`
			PromptID string `json:"prompt_id"` // optional for menu answers
			Reason   string `json:"reason"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
		if strings.TrimSpace(body.Key) == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("key must not be empty"))
			return
		}

		// Resolve display window (e.g. "orcha:1") to a tmux target index.
		window := tmuxTargetFromDisplay(session, displayWindow)

		// Acquire per-window in-flight lock to prevent interleaved key sequences
		// from concurrent requests. Return 409 immediately if another answer is
		// already in progress for this window.
		if _, loaded := inFlight.LoadOrStore(window, struct{}{}); loaded {
			writeJSONError(w, http.StatusConflict, errors.New("answer already in progress for this window"))
			return
		}
		defer inFlight.Delete(window)

		// Re-capture pane inside the lock so the visible state is consistent.
		pane, err := sender.CapturePane(r.Context(), session, window, agentPaneCaptureLines)
		if err != nil {
			logger.Warn("api.agents.answer_prompt.capture_error", "window", displayWindow, "err", err)
			writeJSONError(w, http.StatusConflict, errors.New("no pending prompt or window not found"))
			return
		}

		// An unnumbered arrow-select startup chooser (e.g. the "now uses usage
		// credits" model-switch dialog) takes precedence over the numbered
		// Claude path below — role agents hit the identical startup dialog
		// directors do, and it must be navigated to, never typed.
		if selectPrompt := tuipending.DetectClaudeSelectDialog(pane); selectPrompt != nil {
			if body.PromptID != "" && selectPrompt.ID != body.PromptID {
				writeJSONError(w, http.StatusConflict, errors.New("prompt already answered or replaced"))
				return
			}
			if err := answerSelectDialogPrompt(r.Context(), sender, session, window, selectPrompt, body.Key); err != nil {
				if errors.Is(err, tuipending.ErrKeyNotInOptions) {
					writeJSONError(w, http.StatusConflict, errors.New("key not in current prompt options"))
					return
				}
				if errors.Is(err, tuipending.ErrNoActiveOption) {
					writeJSONError(w, http.StatusConflict, errors.New("prompt already answered or not found"))
					return
				}
				logger.Warn("api.agents.answer_prompt.select_error", "window", displayWindow, "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Try Claude first, then opencode. Only one detection should succeed
		// for a given window at any time.
		if claudePrompt := tuipending.DetectClaude(pane); claudePrompt != nil {
			if body.PromptID != "" && claudePrompt.ID != body.PromptID {
				writeJSONError(w, http.StatusConflict, errors.New("prompt already answered or replaced"))
				return
			}
			valid := false
			for _, opt := range claudePrompt.Options {
				if opt.Key == body.Key {
					valid = true
					break
				}
			}
			if !valid {
				writeJSONError(w, http.StatusConflict, errors.New("key not in current prompt options"))
				return
			}
			if err := sender.SendPrompt(r.Context(), session, window, body.Key); err != nil {
				logger.Warn("api.agents.answer_prompt.send_error", "window", displayWindow, "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if tuipending.DetectOpencode(pane) != nil {
			// Only a styled capture separates the dialog from the sidebar and
			// shows the active option. The agents list uses one for prompt IDs.
			pane, err := sender.CapturePaneStyled(r.Context(), session, window, agentPaneCaptureLines)
			opencodePrompt := tuipending.DetectOpencode(pane)
			if err != nil || opencodePrompt == nil {
				writeJSONError(w, http.StatusConflict, errors.New("prompt already answered or not found"))
				return
			}
			rejecting := inFlight.bindRejection(window, opencodePrompt)
			if body.PromptID != "" && opencodePrompt.ID != body.PromptID {
				writeJSONError(w, http.StatusConflict, errors.New("prompt already answered or replaced"))
				return
			}
			switch opencodePrompt.Kind {
			case tuipending.KindOpencodeReject:
				if body.PromptID == "" || strings.ContainsFunc(body.Reason, unicode.IsControl) {
					writeJSONError(w, http.StatusBadRequest, errors.New("rejection requires a prompt ID and single-line feedback"))
					return
				}
				err = confirmOpencodeRejection(r.Context(), sender, session, window, opencodePrompt, rejecting, body.Key, body.Reason)
				if err == nil || err == errRequestHidden {
					inFlight.rejections.Delete(window)
				}
			default:
				if body.Key == "reject" {
					// Stored first: the form can be listed as soon as it opens.
					inFlight.rejections.Store(window, opencodePrompt.ID)
				}
				err = answerOpencodePrompt(r.Context(), sender, session, window, opencodePrompt, body.Key)
			}
			if err != nil {
				if err == errKeyNotInOptions {
					writeJSONError(w, http.StatusConflict, errors.New("key not in current prompt options"))
					return
				}
				if err == errRequestHidden {
					writeJSONError(w, http.StatusConflict, err)
					return
				}
				if err == errDuplicateSubmit {
					writeJSONError(w, http.StatusConflict, errors.New("prompt already answered or not found"))
					return
				}
				logger.Warn("api.agents.answer_prompt.opencode_error", "window", displayWindow, "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		writeJSONError(w, http.StatusConflict, errors.New("no pending prompt detected"))
	})
}

var errKeyNotInOptions = errors.New("key not in options")
var errDuplicateSubmit = errors.New("duplicate submit")
var errRequestHidden = errors.New("the request was not visible; check the request now shown and answer again")

const opencodeRedrawWait = 500 * time.Millisecond

// answerOpencodePrompt moves the highlight of an OpenCode permission menu to the
// option identified by key and presses Enter.
//
// The last capture before Enter always shows the request being answered, so a
// dialog that disappeared or was replaced cannot receive it. For "once" and
// "reject" that capture also shows the option as active. While "always" is
// active OpenCode replaces the request with the patterns to save, which another
// request can share. So the arrow key and Enter are then sent together, straight
// after the capture that showed the request.
//
// Returns errKeyNotInOptions if key is not offered, errRequestHidden if "always"
// was already active, errDuplicateSubmit if the prompt disappeared or changed.
func answerOpencodePrompt(ctx context.Context, sender AgentPromptSender, session, window string, prompt *tuipending.PendingPrompt, key string) error {
	keys, err := tuipending.NavigationKeys(prompt, key)
	if err != nil {
		if errors.Is(err, tuipending.ErrKeyNotInOptions) {
			return errKeyNotInOptions
		}
		if errors.Is(err, tuipending.ErrNoActiveOption) {
			return errDuplicateSubmit
		}
		return err
	}
	if activeOptionKey(prompt) == "always" {
		if err := sender.SendKey(ctx, session, window, "Left"); err != nil {
			return err
		}
		return errRequestHidden
	}
	if key == "always" {
		return sender.SendKeys(ctx, session, window, keys...)
	}
	// The last key is the confirming Enter (see NavigationKeys).
	if err := sendKeySequence(ctx, sender, session, window, keys[:len(keys)-1]); err != nil {
		return err
	}
	if err := waitForOpencodeOption(ctx, sender, session, window, prompt.ID, key); err != nil {
		return err
	}
	return sender.SendKey(ctx, session, window, "Enter")
}

// waitForOpencodeOption waits until the menu of the request identified by id
// has key, which must not be "always", as its active option.
func waitForOpencodeOption(ctx context.Context, sender AgentPromptSender, session, window, id, key string) error {
	return waitForOpencodePrompt(ctx, sender, session, window, func(current *tuipending.PendingPrompt) (bool, error) {
		active := activeOptionKey(current)
		if current.Kind != tuipending.KindOpencodeHorizontal || active == "always" {
			// Not redrawn yet, or on the way past "always".
			return false, nil
		}
		if current.ID != id {
			return false, errDuplicateSubmit
		}
		return active == key, nil
	})
}

func activeOptionKey(prompt *tuipending.PendingPrompt) string {
	for _, opt := range prompt.Options {
		if opt.Active {
			return opt.Key
		}
	}
	return ""
}

// confirmOpencodeRejection submits the feedback form of the request whose prompt
// ID is request, which is empty if unknown.
//
// The form does not show its request, so this first cancels it, which returns to
// the menu of the pending request, and opens it again only for the right one.
// From there no check is needed: OpenCode builds a new dialog for each request,
// starting with the menu, so a form that stays open belongs to the same request.
func confirmOpencodeRejection(ctx context.Context, sender AgentPromptSender, session, window string, prompt *tuipending.PendingPrompt, request, key, reason string) error {
	if key != prompt.Options[0].Key {
		return errKeyNotInOptions
	}
	// Cancelling discards the feedback, so keep any that someone else typed.
	if rest, ok := cutOpencodeFeedback(prompt.Input, reason); !ok || prompt.Input != "" && rest != "" {
		return errDuplicateSubmit
	}
	if err := sender.SendKey(ctx, session, window, "Escape"); err != nil {
		return err
	}
	if request == "" {
		return errRequestHidden
	}
	var menu *tuipending.PendingPrompt
	if err := waitForOpencodePrompt(ctx, sender, session, window, func(current *tuipending.PendingPrompt) (bool, error) {
		menu = current
		return current.Kind == tuipending.KindOpencodeHorizontal, nil
	}); err != nil {
		return err
	}
	if menu.ID != request {
		return errRequestHidden
	}
	if err := answerOpencodePrompt(ctx, sender, session, window, menu, "reject"); err != nil {
		return err
	}
	if err := waitForOpencodePrompt(ctx, sender, session, window, func(current *tuipending.PendingPrompt) (bool, error) {
		if current.Kind != tuipending.KindOpencodeReject {
			if current.ID != request {
				return false, errDuplicateSubmit
			}
			return false, nil
		}
		return current.Input == "", nil
	}); err != nil {
		return err
	}
	if strings.TrimSpace(reason) != "" {
		if err := sender.SendLiteral(ctx, session, window, reason); err != nil {
			return err
		}
	}
	if err := waitForOpencodePrompt(ctx, sender, session, window, func(current *tuipending.PendingPrompt) (bool, error) {
		if current.Kind != tuipending.KindOpencodeReject {
			return false, errDuplicateSubmit
		}
		rest, ok := cutOpencodeFeedback(current.Input, reason)
		// The end of a long reason can be below the pane.
		return ok && (rest == "" || current.Input != "" && current.InputClipped), nil
	}); err != nil {
		return err
	}
	return sender.SendKey(ctx, session, window, "Enter")
}

// cutOpencodeFeedback returns the part of reason after the visible input, and
// whether the input is a prefix of reason.
func cutOpencodeFeedback(input, reason string) (rest string, ok bool) {
	// OpenCode can break long words as well as wrap at whitespace. Match
	// each visible row and ignore whitespace lost at its edges.
	remaining := strings.TrimSpace(reason)
	for _, row := range strings.Split(input, "\n") {
		suffix, ok := strings.CutPrefix(remaining, row)
		if !ok {
			return "", false
		}
		remaining = strings.TrimLeftFunc(suffix, unicode.IsSpace)
	}
	return remaining, true
}

// waitForOpencodePrompt polls the pane until ready accepts the prompt on it.
// tmux can finish sending keys before OpenCode has redrawn the dialog.
func waitForOpencodePrompt(ctx context.Context, sender AgentPromptSender, session, window string, ready func(*tuipending.PendingPrompt) (bool, error)) error {
	deadline := time.Now().Add(opencodeRedrawWait)
	for {
		pane, err := sender.CapturePaneStyled(ctx, session, window, agentPaneCaptureLines)
		if err != nil || ctx.Err() != nil {
			return errDuplicateSubmit
		}
		current := tuipending.DetectOpencode(pane)
		if current == nil {
			return errDuplicateSubmit
		}
		if ok, err := ready(current); err != nil {
			return err
		} else if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return errDuplicateSubmit
		}
		select {
		case <-ctx.Done():
			return errDuplicateSubmit
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// answerSelectDialogPrompt navigates Claude's unnumbered arrow-select startup
// chooser (see tuipending.DetectClaudeSelectDialog) to the option identified
// by key and presses Enter, via tuipending.NavigationKeys — never a literal
// SendPrompt, since typing the option label into the composer would corrupt
// it. Returns tuipending.ErrKeyNotInOptions or tuipending.ErrNoActiveOption
// unwrapped so callers can map them to the appropriate HTTP status.
func answerSelectDialogPrompt(ctx context.Context, sender AgentPromptSender, session, window string, prompt *tuipending.PendingPrompt, key string) error {
	keys, err := tuipending.NavigationKeys(prompt, key)
	if err != nil {
		return err
	}
	return sendKeySequence(ctx, sender, session, window, keys)
}

// sendKeySequence sends each named key in keys via sender.SendKey, in order.
func sendKeySequence(ctx context.Context, sender AgentPromptSender, session, window string, keys []string) error {
	for _, k := range keys {
		if err := sender.SendKey(ctx, session, window, k); err != nil {
			return fmt.Errorf("send key %q: %w", k, err)
		}
	}
	return nil
}

// buildAgents correlates live tmux windows with bd card state entirely from
// 2.0 durable state: the window name supplies only the deterministic
// "[role] <issueID> ..." convention's issueID (a display label, never a
// metadata source — see issueIDFromWindow), and the bdd card's assignee,
// status, worktree, and role:/runtime: labels supply everything shown to the
// user. Per docs/WORKFLOW.md §11, role and runtime are never parsed from a
// title or a window name: a window whose issue has no matching in-flight or
// in-review record shows no role/runtime, even though its name still
// displays the tag the daemon originally spawned it with. There is no
// dependency on any in-memory daemon assignment snapshot, so a window still
// shows correctly even across a daemon restart or before the next bdd card
// update. The worktree field additionally lets agentStatus
// catch a window whose parsed issue ID maps to a card the daemon no longer
// considers real in-flight work (see agentStatus).
// usageLimits may be nil.
func buildAgents(ctx context.Context, tmuxClient TmuxClient, session string, lister Lister, usageLimits UsageLimitSource, resetters ...AgentResetter) ([]Agent, error) {
	if tmuxClient == nil {
		return nil, errors.New("webapi: tmux client is required")
	}
	if strings.TrimSpace(session) == "" {
		return nil, errors.New("webapi: tmux session is required")
	}
	if lister == nil {
		return nil, errors.New("webapi: lister is required")
	}

	windows, err := tmuxClient.ListWindows(ctx, session)
	if err != nil {
		return nil, err
	}
	inFlight, err := lister.InFlight(ctx)
	if err != nil {
		return nil, fmt.Errorf("in_flight: %w", err)
	}
	inReview, err := lister.AwaitingReview(ctx)
	if err != nil {
		return nil, fmt.Errorf("awaiting_review: %w", err)
	}

	recordByIssue := make(map[string]Record, len(inFlight)+len(inReview))
	for _, r := range inFlight {
		recordByIssue[r.ID] = r
	}
	for _, r := range inReview {
		recordByIssue[r.ID] = r
	}

	var targets map[string]string
	if len(resetters) > 0 && resetters[0] != nil {
		targets = resetters[0].AgentResetTargets(ctx)
	}
	agents := make([]Agent, 0, len(windows))
	for _, win := range windows {
		if win.Index == 0 {
			continue
		}
		trimmed := strings.TrimSpace(win.Name)
		if trimmed == "director" || strings.HasPrefix(trimmed, "director-") {
			continue
		}
		displayWindow := session + ":" + strconv.Itoa(win.Index)
		issueID := firstNonEmpty(win.CardID, issueIDFromWindow(win.Name))
		agent := Agent{
			ID:          firstNonEmpty(issueID, displayWindow),
			IssueID:     issueID,
			CardID:      issueID,
			Status:      "attention",
			Window:      displayWindow,
			ResetTarget: targets[win.Instance],
		}
		if record, ok := recordByIssue[issueID]; ok {
			worker := workerAgentOf(record.Labels)
			agent.Role = resolveRole(record.Labels)
			agent.Runtime = liveWindowRuntime(lister, record.Labels, worker.name)
			agent.LaunchedRuntime = resolveRuntime(record.Labels)
			agent.LaunchedAgent = worker.name
			agent.Model = resolveModel(record.Labels)
			agent.Effort = resolveEffort(record.Labels)
			agent.Fallback = worker.fallback
			agent.FallbackFor = worker.fallbackFor
			agent.AgentOverride = agentOverrideOf(record.Labels)
			agent.MaxRoundsOverride = dispatch.MaxRoundsOverride(record.Labels)
			agent.Human = isHumanLabeled(record.Labels)
			agent.Status = agentStatus(record, win.Path)
		}
		var pendingPrompt *tuipending.PendingPrompt
		awaitingInput := false
		quotaMenu := false
		switch agent.Runtime {
		case string(agentruntime.Claude):
			if pane, pErr := tmuxClient.CapturePane(ctx, session, win.ID, agentPaneCaptureLines); pErr == nil {
				awaitingInput = tuipending.AwaitingInput(agentruntime.Claude, pane)
				quotaMenu = tuipending.DetectClaudeQuotaMenu(pane)
				// An unnumbered arrow-select startup chooser takes precedence
				// over the numbered path, matching AgentAnswerPromptHandler's
				// detection order — role agents hit the identical startup
				// dialog directors do, and the dashboard must be able to show
				// and answer it, not just the answer endpoint.
				if selectPrompt := tuipending.DetectClaudeSelectDialog(pane); selectPrompt != nil {
					pendingPrompt = selectPrompt
				} else if tuipending.Classify(pane) != tuipending.PaneClassAskUserQuestion {
					// AskUserQuestion forms are answered through the
					// conversation view; a single-key banner cannot.
					pendingPrompt = tuipending.DetectClaude(pane)
				}
			}
		case string(agentruntime.Codex):
			if pane, pErr := tmuxClient.CapturePane(ctx, session, win.ID, agentPaneCaptureLines); pErr == nil {
				awaitingInput = tuipending.AwaitingInput(agentruntime.Codex, pane)
			}
		case string(agentruntime.Opencode):
			if pane, pErr := tmuxClient.CapturePaneStyled(ctx, session, win.ID, agentPaneCaptureLines); pErr == nil {
				awaitingInput = tuipending.AwaitingInput(agentruntime.Opencode, pane)
				pendingPrompt = tuipending.DetectOpencode(pane)
			}
		}
		var usageLimit *directorUsageLimitJSON
		if usageLimits != nil && issueID != "" {
			if limit, lErr := usageLimits.ActiveUsageLimit(ctx, issueID); lErr == nil && limit != nil {
				usageLimit = &directorUsageLimitJSON{
					ID:       strconv.FormatInt(limit.Seq, 10),
					Provider: limit.Provider,
					Message:  limit.Message,
				}
			}
		}
		// UI-only markers derived from the live pane; review and attention
		// win. A Claude worker on its usage limit waits for quota, not for a
		// human: the daemon continues it (dispatch quota_wait.go), and it
		// treats an active Claude limit record the same as the visible menu.
		claudeLimit := usageLimit != nil && usageLimit.Provider == string(agentruntime.Claude)
		switch {
		case awaitingInput && agent.Status == "running":
			agent.Status = "input"
		case agent.Runtime == string(agentruntime.Claude) && (quotaMenu || claudeLimit) && agent.Status == "running":
			agent.Status = "quota"
		}
		agent.PendingPrompt = pendingPrompt
		agent.UsageLimit = usageLimit
		agents = append(agents, agent)
	}
	slices.SortFunc(agents, func(a, b Agent) int {
		ai, aok := displayWindowIndex(a.Window)
		bi, bok := displayWindowIndex(b.Window)
		if aok && bok && ai != bi {
			return ai - bi
		}
		return strings.Compare(a.Window, b.Window)
	})
	return agents, nil
}

func displayWindowIndex(display string) (int, bool) {
	_, raw, ok := strings.Cut(display, ":")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	return n, err == nil
}

// agentStatus documents the dashboard heuristic. The bd card's durable
// status, assignee, and worktree are the source of truth: awaiting_review
// wins as "review"; a claimed (non-empty assignee) card in flight is
// "running" — unless it is a non-review card claiming to be in flight with no
// stored worktree, which per docs/WORKFLOW.md ("reviews carry no filesystem
// WIP"; every other in-flight card persists its worktree path) can only mean
// a stale window pointing at a card the daemon no longer considers claimed
// work; that case is marked attention instead of running. windowPath is the
// live tmux window's current pane directory (tmux.Window.Path): a non-review
// card whose stored worktree does not match the window's actual directory is
// also a stale/mismatched window (e.g. the card was reclaimed into a new
// worktree while the old window, whose name still parses to the same issue
// ID, is still sitting in the previous path) and is likewise downgraded to
// attention rather than trusted as "running". A window whose issue isn't
// claimed by anyone (or has no matching card at all — closed, abandoned, or
// a stale window) is also marked attention.
func agentStatus(record Record, windowPath string) string {
	if strings.EqualFold(record.Status, "awaiting_review") {
		return "review"
	}
	if strings.TrimSpace(record.Assignee) == "" {
		return "attention"
	}
	if dispatch.IsReviewCard(record.Labels) {
		return "running"
	}
	worktree := strings.TrimSpace(record.Worktree)
	if worktree == "" {
		return "attention"
	}
	if strings.TrimSpace(windowPath) != "" && filepath.Clean(windowPath) != filepath.Clean(worktree) {
		return "attention"
	}
	return "running"
}

// issueInWindowPattern matches the deterministic "[role] <issueID> ..."
// window name the daemon spawns agent windows with (buildWindowName in
// internal/tmux/spawn.go). Only the issueID capture is used: it is the
// correlation key into the card lookup, not a metadata source. The bracketed
// role tag is display-only leftover from spawn time and must never be
// treated as authoritative — see resolveRole.
var issueInWindowPattern = regexp.MustCompile(`^\[([^\]]+)\]\s+(\S+)`)

func issueIDFromWindow(name string) string {
	m := issueInWindowPattern.FindStringSubmatch(strings.TrimSpace(name))
	if len(m) != 3 {
		return ""
	}
	return strings.TrimSpace(m[2])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// PaneOutputHandler returns an http.Handler for:
//   - GET /api/agent/{window}/output?offset=<bytes>&limit=<bytes>
//   - GET /api/director/output?offset=<bytes>&limit=<bytes>
func PaneOutputHandler(store *conversation.Store, session, window string, assignments AssignmentLoader, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetWindow := window
		if targetWindow == "" {
			const prefix = "/api/agent/"
			const suffix = "/output"
			path := r.URL.Path
			if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
				writeJSONError(w, http.StatusNotFound, errors.New("not found"))
				return
			}
			encoded := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
			decoded, err := url.PathUnescape(encoded)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err)
				return
			}
			targetWindow = decoded
		}
		resp, err := buildPaneOutput(r.Context(), store, session, targetWindow, assignments, r.URL.Query())
		if err != nil {
			if errors.Is(err, errConversationWindowNotFound) || errors.Is(err, sql.ErrNoRows) {
				logger.Debug("api.pane_output.window_gone", "window", targetWindow, "err", err)
				writeJSONError(w, http.StatusNotFound, err)
				return
			}
			logger.Warn("api.pane_output.error", "window", targetWindow, "err", err)
			if errors.Is(err, errInvalidPaneRange) {
				writeJSONError(w, http.StatusBadRequest, err)
				return
			}
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

var (
	errConversationWindowNotFound = errors.New("webapi: conversation window not found")
	errInvalidPaneRange           = errors.New("webapi: invalid pane range")
)

func buildPaneOutput(ctx context.Context, store *conversation.Store, session, displayWindow string, assignments AssignmentLoader, values url.Values) (PaneOutput, error) {
	if store == nil {
		return PaneOutput{}, errors.New("webapi: conversation store is required")
	}
	if strings.TrimSpace(session) == "" && displayWindow != conversation.DirectorCardID {
		return PaneOutput{}, errors.New("webapi: tmux session is required")
	}
	cardID, err := conversationIDForWindow(ctx, session, displayWindow, assignments)
	if err != nil {
		return PaneOutput{}, err
	}
	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		return PaneOutput{}, err
	}
	raw, err := selectPaneRange(conv.RawHistory, values)
	if err != nil {
		return PaneOutput{}, err
	}
	return PaneOutput{
		Window:     displayWindow,
		Lines:      splitPaneLines(conversation.StripANSI(raw)),
		CapturedAt: time.Now().UTC(),
	}, nil
}

func conversationIDForWindow(ctx context.Context, session, displayWindow string, assignments AssignmentLoader) (string, error) {
	if displayWindow == conversation.DirectorCardID {
		return conversation.DirectorCardID, nil
	}
	if assignments == nil {
		assignments = NoAssignments{}
	}
	active, err := assignments.Load(ctx)
	if err != nil {
		return "", err
	}
	target := tmuxTargetFromDisplay(session, displayWindow)
	keys := map[string]struct{}{
		strings.TrimSpace(displayWindow): {},
		strings.TrimSpace(target):        {},
	}
	if target != "" && !strings.HasPrefix(target, "@") {
		keys["@"+target] = struct{}{}
	}
	for _, a := range active {
		window := strings.TrimSpace(a.Window)
		if window == "" || strings.TrimSpace(a.Issue.ID) == "" {
			continue
		}
		if _, ok := keys[window]; ok {
			return strings.TrimSpace(a.Issue.ID), nil
		}
	}
	return "", errConversationWindowNotFound
}

func selectPaneRange(raw string, values url.Values) (string, error) {
	hasOffset := strings.TrimSpace(values.Get("offset")) != ""
	hasLimit := strings.TrimSpace(values.Get("limit")) != ""
	if !hasOffset && !hasLimit {
		return lastLines(raw, defaultPaneLines), nil
	}
	offset, err := parseNonNegativeInt64(values.Get("offset"))
	if err != nil {
		return "", err
	}
	limit, err := parseNonNegativeInt64(values.Get("limit"))
	if err != nil {
		return "", err
	}
	if offset >= int64(len(raw)) {
		return "", nil
	}
	end := offset + limit
	if !hasLimit || end > int64(len(raw)) {
		end = int64(len(raw))
	}
	return raw[int(offset):int(end)], nil
}

func parseNonNegativeInt64(raw string) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return 0, errInvalidPaneRange
	}
	return n, nil
}

func lastLines(raw string, n int) string {
	raw = strings.TrimRight(raw, "\r\n")
	if raw == "" || n <= 0 {
		return ""
	}
	lineCount := 1
	for i := len(raw) - 1; i >= 0; i-- {
		if raw[i] != '\n' {
			continue
		}
		lineCount++
		if lineCount > n {
			return raw[i+1:]
		}
	}
	return raw
}

func tmuxTargetFromDisplay(session, displayWindow string) string {
	displayWindow = strings.TrimSpace(displayWindow)
	prefix := session + ":"
	if strings.HasPrefix(displayWindow, prefix) {
		return strings.TrimPrefix(displayWindow, prefix)
	}
	return displayWindow
}

func splitPaneLines(raw string) []string {
	raw = strings.TrimRight(raw, "\r\n")
	if raw == "" {
		return []string{}
	}
	lines := strings.Split(raw, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	return lines
}
