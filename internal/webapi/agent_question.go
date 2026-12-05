package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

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
// card's pending AskUserQuestion and the form is on screen; otherwise it
// returns 409. An unknown window returns 404.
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
		windows, err := tmuxClient.ListWindows(r.Context(), session)
		if err != nil {
			logger.Warn("api.agents.answer_question.list_error", "window", displayWindow, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		var windowID, cardID string
		for _, win := range windows {
			if win.Index != 0 && strconv.Itoa(win.Index) == target {
				windowID, cardID = win.ID, issueIDFromWindow(win.Name)
				break
			}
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

		pendingID, found, err := convStore.FindPendingAskUserQuestionID(r.Context(), cardID)
		if err != nil {
			logger.Warn("api.agents.answer_question.find_pending_error", "card", cardID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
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

		// A hook-synthesized ID is rewritten to the real one once the transcript
		// records the call, which happens only after the answer.
		resolvedID := body.RequestID
		var ok bool
		if strings.HasPrefix(body.RequestID, "orcha-synth-") {
			ok, resolvedID, err = pollForSynthAwareToolResult(r.Context(), convStore, cardID, answerResultTimeout)
		} else {
			ok, err = pollForToolResult(r.Context(), convStore, cardID, body.RequestID, answerResultTimeout)
		}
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
