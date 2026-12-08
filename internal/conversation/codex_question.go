package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Codex's request_user_input is stored in the shape of Claude's
// AskUserQuestion rows, which is what the dashboard and the answer API read.

const (
	codexQuestionTool = "request_user_input"
	codexNoneLabel    = "None of the above"
	codexNotePrefix   = "user_note: "
	// notesOnlyAnswer marks an answer made of a note alone, as Claude does.
	notesOnlyAnswer = "(notes only)"
)

type codexQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type codexQuestion struct {
	ID          string                `json:"id"`
	Header      string                `json:"header,omitempty"`
	Question    string                `json:"question"`
	Options     []codexQuestionOption `json:"options"`
	MultiSelect bool                  `json:"multiSelect"`
	AllowNotes  bool                  `json:"allowNotes"`
}

type codexQuestionCall struct {
	Type    string `json:"type"`
	Message struct {
		Content []codexQuestionToolUse `json:"content"`
	} `json:"message"`
}

type codexQuestionToolUse struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Input struct {
		Questions []codexQuestion `json:"questions"`
	} `json:"input"`
}

// codexQuestionCallPayload converts the arguments of a request_user_input call.
// ok is false when they cannot be shown as a question.
func codexQuestionCallPayload(callID, arguments string) (string, bool) {
	use := codexQuestionToolUse{Type: "tool_use", ID: callID, Name: "AskUserQuestion"}
	if callID == "" || json.Unmarshal([]byte(arguments), &use.Input) != nil || len(use.Input.Questions) == 0 {
		return "", false
	}
	for i := range use.Input.Questions {
		use.Input.Questions[i].MultiSelect = false
		use.Input.Questions[i].AllowNotes = true
	}
	call := codexQuestionCall{Type: "assistant"}
	call.Message.Content = []codexQuestionToolUse{use}
	b, err := json.Marshal(call)
	return string(b), err == nil
}

// codexQuestionResultPayload converts the output of a request_user_input call,
// given the stored call. An output that is not a set of answers, such as
// "aborted by user after 20.3s", becomes an error result.
func codexQuestionResultPayload(callID, callPayload, output string) string {
	var call codexQuestionCall
	_ = json.Unmarshal([]byte(callPayload), &call)
	var out struct {
		Answers map[string]struct {
			Answers []string `json:"answers"`
		} `json:"answers"`
	}
	if json.Unmarshal([]byte(output), &out) != nil || out.Answers == nil || len(call.Message.Content) == 0 {
		return questionResultPayload(callID, output, true, nil)
	}

	type annotation struct {
		Notes string `json:"notes"`
	}
	result := struct {
		Answers     map[string]string     `json:"answers"`
		Annotations map[string]annotation `json:"annotations,omitempty"`
	}{map[string]string{}, map[string]annotation{}}
	var summary []string
	for _, q := range call.Message.Content[0].Input.Questions {
		var label, note string
		for _, a := range out.Answers[q.ID].Answers {
			if text, ok := strings.CutPrefix(a, codexNotePrefix); ok {
				note = text
			} else {
				label = a
			}
		}
		if note != "" {
			result.Annotations[q.Question] = annotation{Notes: note}
			if label == "" || label == codexNoneLabel {
				label = notesOnlyAnswer
			}
		}
		if label == "" {
			continue // submitted unanswered
		}
		result.Answers[q.Question] = label
		shown := label
		if label == notesOnlyAnswer {
			shown = note
		}
		summary = append(summary, fmt.Sprintf("%q=%q", q.Question, shown))
	}
	return questionResultPayload(callID, "The user answered: "+strings.Join(summary, ", "), false, result)
}

func questionResultPayload(callID, content string, isError bool, toolUseResult any) string {
	payload := map[string]any{
		"type": "user",
		"message": map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "tool_result", "tool_use_id": callID, "content": content, "is_error": isError,
		}}},
	}
	if toolUseResult != nil {
		payload["toolUseResult"] = toolUseResult
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

// convertCodexQuestionResult rewrites ev's payload when it is a raw Codex
// output line for an AskUserQuestion call. Such a line does not name its tool,
// so the caller must have resolved that.
func convertCodexQuestionResult(ctx context.Context, tx *sql.Tx, cardID string, ev *MessageEvent) error {
	var line struct {
		Type    string            `json:"type"`
		Payload codexResponseItem `json:"payload"`
	}
	if json.Unmarshal([]byte(ev.PayloadJSON), &line) != nil ||
		line.Type != "response_item" || line.Payload.Type != "function_call_output" {
		return nil
	}
	var callPayload string
	if err := tx.QueryRowContext(ctx,
		`SELECT payload_json FROM messages
		 WHERE card_id = ? AND role = 'tool_call' AND tool_call_id = ?
		 ORDER BY seq DESC LIMIT 1`, cardID, ev.ToolCallID).Scan(&callPayload); err != nil {
		return fmt.Errorf("conversation: codex question call %q: %w", ev.ToolCallID, err)
	}
	ev.PayloadJSON = codexQuestionResultPayload(ev.ToolCallID, callPayload, line.Payload.Output)
	return nil
}

// isCodexTurnStart reports whether ev is a Codex task_started line.
func isCodexTurnStart(ev MessageEvent) bool {
	if ev.Role != "collaboration_mode" {
		return false
	}
	var line struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
		} `json:"payload"`
	}
	return json.Unmarshal([]byte(ev.PayloadJSON), &line) == nil &&
		line.Type == "event_msg" && line.Payload.Type == "task_started"
}

// abandonPendingQuestions resolves every unanswered question of cardID with an
// error result. A new Codex turn means the form is gone, e.g. because the
// session was closed while it was open.
func abandonPendingQuestions(ctx context.Context, tx *sql.Tx, cardID string, at time.Time) error {
	ids, err := pendingQuestionIDs(ctx, tx, cardID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages (card_id, seq, ts, role, tool_name, tool_call_id, payload_json, rendered_text)
			 SELECT ?, COALESCE(MAX(seq), 0) + 1, ?, 'tool_result', 'AskUserQuestion', ?, ?, ''
			 FROM messages WHERE card_id = ?`,
			cardID, at.UTC(), id, questionResultPayload(id, "question abandoned: a new turn started", true, nil), cardID); err != nil {
			return fmt.Errorf("conversation: abandon question: %w", err)
		}
	}
	return nil
}

func pendingQuestionIDs(ctx context.Context, tx *sql.Tx, cardID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT tool_call_id FROM messages
		 WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'
		   AND tool_call_id IS NOT NULL AND tool_call_id != ''
		   AND NOT EXISTS (
		       SELECT 1 FROM messages r
		       WHERE r.card_id = messages.card_id
		         AND r.role = 'tool_result' AND r.tool_call_id = messages.tool_call_id
		   )`, cardID)
	if err != nil {
		return nil, fmt.Errorf("conversation: pending questions: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
