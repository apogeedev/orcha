package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/tmux"
	"orcha/internal/tuipending"
)

// AgentQuestionTmux is the subset of tmux.Client needed to find an agent window
// and check what it is showing.
type AgentQuestionTmux interface {
	ListWindows(ctx context.Context, session string) ([]tmux.Window, error)
	CapturePane(ctx context.Context, session, window string, lastN int) (string, error)
}

// AgentQuestionDriver types an AskUserQuestion answer into a tmux window.
// *directorsess.Runtime implements it.
type AgentQuestionDriver interface {
	AnswerQuestionInWindow(ctx context.Context, window string, specs []directorsess.QuestionSpec, answers []directorsess.AnswerEntry) error
}

// AgentAnswerQuestionHandler returns an http.Handler for
// POST /api/agents/{window}/answer-question, the card-worker counterpart of the
// Director answer-question endpoint with the same request body. The window's
// card ID is the conversation key. Keys are sent only when request_id is the
// pending AskUserQuestion asked by the window's current worker and the form is on
// screen; otherwise it returns 409. An unknown window returns 404.
func AgentAnswerQuestionHandler(tmuxClient AgentQuestionTmux, driver AgentQuestionDriver, convStore *conversation.Store, session string, inFlight *AgentWindowLocks, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		displayWindow := r.PathValue("window")

		var body struct {
			RequestID string                      `json:"request_id"`
			Questions []directorsess.QuestionSpec `json:"questions"`
			Answers   []directorsess.AnswerEntry  `json:"answers"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
		if strings.TrimSpace(body.RequestID) == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("request_id must not be empty"))
			return
		}
		if len(body.Questions) == 0 || len(body.Questions) != len(body.Answers) {
			writeJSONError(w, http.StatusBadRequest, errors.New("questions and answers must be non-empty and have the same length"))
			return
		}

		target := tmuxTargetFromDisplay(session, displayWindow)
		windowID, cardID, err := findAgentWindow(r.Context(), tmuxClient, session, target)
		if err != nil {
			logger.Warn("api.agents.answer_question.list_error", "window", displayWindow, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		if cardID == "" {
			writeJSONError(w, http.StatusNotFound, errors.New("agent window not found"))
			return
		}

		if _, loaded := inFlight.LoadOrStore(target, struct{}{}); loaded {
			writeJSONError(w, http.StatusConflict, errors.New("answer already in progress for this window"))
			return
		}
		defer inFlight.Delete(target)

		startedAt, err := workerStartedAt(r.Context(), convStore, windowID, cardID)
		if err != nil {
			logger.Warn("api.agents.answer_question.capture_error", "card", cardID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		var rowID int64
		var pendingID string
		var found bool
		if !startedAt.IsZero() {
			rowID, pendingID, found, err = convStore.PendingAskUserQuestionSince(r.Context(), cardID, startedAt)
			if err != nil {
				logger.Warn("api.agents.answer_question.find_pending_error", "card", cardID, "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
		}
		if !found || pendingID != body.RequestID {
			writeJSONError(w, http.StatusConflict, errors.New("AskUserQuestion already answered or not found"))
			return
		}
		pane, err := tmuxClient.CapturePane(r.Context(), session, windowID, agentPaneCaptureLines)
		if err != nil || tuipending.Classify(pane) != tuipending.PaneClassAskUserQuestion {
			writeJSONError(w, http.StatusConflict, errors.New("no AskUserQuestion form on screen"))
			return
		}

		if err := driver.AnswerQuestionInWindow(r.Context(), windowID, body.Questions, body.Answers); err != nil {
			logger.Warn("api.agents.answer_question.error", "card", cardID, "err", err)
			status := http.StatusInternalServerError
			if errors.Is(err, directorsess.ErrAskUserQuestionCustomTextRowUnavailable) {
				status = http.StatusUnprocessableEntity
			}
			writeJSONError(w, status, err)
			return
		}

		resolvedID, ok, err := pollForRowToolResult(r.Context(), convStore, rowID, answerResultTimeout)
		if err != nil {
			logger.Warn("api.agents.answer_question.result_poll_error", "card", cardID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		if !ok {
			logger.Warn("api.agents.answer_question.result_timeout", "card", cardID, "request_id", body.RequestID)
			writeJSONError(w, http.StatusGatewayTimeout, errors.New("answer sent but Claude did not record it; retry"))
			return
		}
		rejected, mismatches := checkAUQResult(r.Context(), convStore, cardID, resolvedID, body.Questions, body.Answers,
			logger.With("card", cardID, "request_id", body.RequestID), "api.agents.answer_question")
		if rejected {
			writeJSONError(w, http.StatusUnprocessableEntity, errors.New("answer rejected by Claude; check the session for clarification"))
			return
		}
		if len(mismatches) > 0 {
			writeAUQMismatchResponse(w, mismatches)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// AgentQuestionStateHandler serves GET /api/agents/{window}/answer-question:
// {"started_at": <time the window's current worker started, or null>}. The
// viewer treats questions asked before then as left behind by an earlier session.
func AgentQuestionStateHandler(tmuxClient AgentQuestionTmux, convStore *conversation.Store, session string, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		windowID, cardID, err := findAgentWindow(r.Context(), tmuxClient, session, tmuxTargetFromDisplay(session, r.PathValue("window")))
		if err == nil && cardID == "" {
			writeJSONError(w, http.StatusNotFound, errors.New("agent window not found"))
			return
		}
		var startedAt time.Time
		if err == nil {
			startedAt, err = workerStartedAt(r.Context(), convStore, windowID, cardID)
		}
		if err != nil {
			logger.Warn("api.agents.question_state.error", "window", r.PathValue("window"), "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		state := struct {
			StartedAt *time.Time `json:"started_at"`
		}{}
		if !startedAt.IsZero() {
			state.StartedAt = &startedAt
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(state)
	})
}

// findAgentWindow resolves an agent window target to its tmux window ID and card
// ID. Both are empty when there is no such agent window.
func findAgentWindow(ctx context.Context, tmuxClient AgentQuestionTmux, session, target string) (windowID, cardID string, _ error) {
	windows, err := tmuxClient.ListWindows(ctx, session)
	if err != nil {
		return "", "", err
	}
	for _, win := range windows {
		if win.Index != 0 && strconv.Itoa(win.Index) == target {
			return win.ID, issueIDFromWindow(win.Name), nil
		}
	}
	return "", "", nil
}

// workerStartedAt returns when the capture of cardID's worker in windowID was
// registered, or the zero time when the window has no such capture.
func workerStartedAt(ctx context.Context, convStore *conversation.Store, windowID, cardID string) (time.Time, error) {
	capture, err := convStore.GetCapture(ctx, windowID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && capture.CardID != cardID) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return capture.StartedAt, nil
}

// pollForRowToolResult waits until the question in row rowID has a tool_result,
// following the row's synthetic-to-real ID rewrite, and returns its final ID.
func pollForRowToolResult(ctx context.Context, convStore *conversation.Store, rowID int64, timeout time.Duration) (string, bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		callID, resolved, err := convStore.ToolCallByRow(ctx, rowID)
		if err != nil || resolved {
			return callID, resolved, err
		}
		if time.Now().After(deadline) {
			return callID, false, nil
		}
		select {
		case <-ctx.Done():
			return callID, false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
