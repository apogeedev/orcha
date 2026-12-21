package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	runtimeCodex  = "codex"
	runtimeClaude = "claude"

	codexUsageLimitCode  = "usage_limit_exceeded"
	claudeUsageLimitCode = "rate_limit"
	claudeWrapUpCode     = "usage_limit_wrap_up"
	unknownErrorCode     = "unknown"

	// claudeWrapUpPrefix starts the injected wrap-up prompt. It is the
	// fallback for a line without the usageLimitNote field.
	claudeWrapUpPrefix = "[Usage limit reached;"
	// claudeWrapUpMessage is stored instead of the full injected prompt.
	claudeWrapUpMessage = "Claude reached its usage limit and was asked to wrap up this turn."
)

// runtimeErrorPayload is the stored payload of a Codex or Claude
// RoleRuntimeError row. OpenCode rows have their own shape, without runtime
// and code.
type runtimeErrorPayload struct {
	Type       string `json:"type"`
	Runtime    string `json:"runtime"`
	Name       string `json:"name"`
	Code       string `json:"code"`
	StatusCode int    `json:"statusCode,omitempty"`
	Message    string `json:"message"`
}

func newRuntimeErrorPayload(runtime, code, message string, statusCode int) runtimeErrorPayload {
	p := runtimeErrorPayload{
		Type:       RoleRuntimeError,
		Runtime:    runtime,
		Name:       "Turn failed",
		Code:       code,
		StatusCode: statusCode,
		Message:    message,
	}
	if p.isUsageLimit() {
		p.Name = "Usage limit reached"
	}
	return p
}

func (p runtimeErrorPayload) isUsageLimit() bool {
	return p.Runtime == runtimeCodex && p.Code == codexUsageLimitCode ||
		p.Runtime == runtimeClaude && (p.Code == claudeUsageLimitCode || p.Code == claudeWrapUpCode)
}

// rendered is the raw_history form of the error. Provider text is untrusted,
// so it goes through the same sanitizer as OpenCode errors.
func (p runtimeErrorPayload) rendered() string {
	s := fmt.Sprintf("ERROR[%s %s]", p.Runtime, p.Code)
	if p.StatusCode != 0 {
		s += fmt.Sprintf(" status=%d", p.StatusCode)
	}
	if m := SanitizeProviderErrorMessage(p.Message); m != "" {
		s += ": " + m
	}
	return s + "\n\n"
}

func (p runtimeErrorPayload) json() string {
	b, _ := json.Marshal(p)
	return string(b)
}

// codexTaskError extracts the failure from a Codex task_complete event_msg
// payload. The separate event_msg of type "error" is ignored on purpose: it
// can precede task_complete for the same failure.
func codexTaskError(payload json.RawMessage) (runtimeErrorPayload, bool) {
	var msg struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(payload, &msg) != nil || msg.Type != "task_complete" || len(msg.Error) == 0 || string(msg.Error) == "null" {
		return runtimeErrorPayload{}, false
	}
	var taskErr struct {
		Message string          `json:"message"`
		Info    json.RawMessage `json:"codex_error_info"`
	}
	if json.Unmarshal(msg.Error, &taskErr) != nil {
		// Not the known object shape; keep the text if it is a plain string.
		_ = json.Unmarshal(msg.Error, &taskErr.Message)
	}
	return newRuntimeErrorPayload(runtimeCodex, codexErrorCode(taskErr.Info), taskErr.Message, 0), true
}

// codexErrorCode reads codex_error_info, which is either a string or an
// object whose first key names the error.
func codexErrorCode(info json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(info))
	tok, err := dec.Token()
	if err == nil && tok == json.Delim('{') {
		tok, err = dec.Token()
	}
	if code, ok := tok.(string); err == nil && ok && code != "" {
		return code
	}
	return unknownErrorCode
}

// claudeUsageLimitError recognises the two transcript lines Claude Code writes
// for a usage limit: the synthetic assistant line of a turn that failed on it,
// and the injected user line that asks Claude to wrap up within a short grace
// allowance. Other API errors stay assistant messages.
func claudeUsageLimitError(line []byte) (runtimeErrorPayload, bool) {
	// The marker fields are decoded loosely so that an unexpected type cannot
	// reject the line.
	var evt struct {
		Type              string          `json:"type"`
		IsAPIErrorMessage json.RawMessage `json:"isApiErrorMessage"`
		Error             json.RawMessage `json:"error"`
		APIErrorStatus    json.RawMessage `json:"apiErrorStatus"`
		IsMeta            json.RawMessage `json:"isMeta"`
		UsageLimitNote    json.RawMessage `json:"usageLimitNote"`
		Message           struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &evt) != nil {
		return runtimeErrorPayload{}, false
	}
	switch {
	case evt.Type == "assistant" && string(evt.IsAPIErrorMessage) == "true" &&
		string(evt.Error) == `"`+claudeUsageLimitCode+`"`:
		status, _ := strconv.Atoi(string(evt.APIErrorStatus))
		return newRuntimeErrorPayload(runtimeClaude, claudeUsageLimitCode, stringifyToolResultContent(evt.Message.Content), status), true
	case evt.Type == "user" && string(evt.IsMeta) == "true" &&
		(string(evt.UsageLimitNote) == `"wrap_up"` ||
			strings.HasPrefix(strings.TrimSpace(stringifyToolResultContent(evt.Message.Content)), claudeWrapUpPrefix)):
		// isMeta keeps a person pasting the same text from matching.
		return newRuntimeErrorPayload(runtimeClaude, claudeWrapUpCode, claudeWrapUpMessage, 0), true
	}
	return runtimeErrorPayload{}, false
}

// isClaudeLocalUserRow reports whether a user row's payload is a Claude
// transcript line written by a TUI menu or local command, not a new prompt.
// Claude continuing by itself after a limit reset is a new prompt.
func isClaudeLocalUserRow(payloadJSON string) bool {
	var evt struct {
		Type    string          `json:"type"`
		IsMeta  bool            `json:"isMeta"`
		Origin  json.RawMessage `json:"origin"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(payloadJSON), &evt) != nil || evt.Type != "user" {
		return false
	}
	var origin struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(evt.Origin, &origin) == nil && origin.Kind == "auto-continuation" {
		return false
	}
	if evt.IsMeta {
		return true
	}
	text := strings.TrimSpace(stringifyToolResultContent(evt.Message.Content))
	return strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "<local-command-")
}

// UsageLimit describes the usage-limit failure that ended a conversation's
// latest turn.
type UsageLimit struct {
	Seq      int64  // row seq: stable for one failure, different for the next
	Provider string // "codex" or "claude"
	Message  string
	Ts       time.Time // when the limit event was recorded in the transcript
}

// claudeTurnEnded reports whether an assistant row's payload is a Claude
// transcript line that ended its turn, rather than one followed by tool use.
func claudeTurnEnded(payloadJSON string) bool {
	var evt struct {
		Message struct {
			StopReason string `json:"stop_reason"`
		} `json:"message"`
	}
	return json.Unmarshal([]byte(payloadJSON), &evt) == nil &&
		evt.Message.StopReason != "" && evt.Message.StopReason != "tool_use"
}

// usageLimitScanRows bounds ActiveUsageLimit. A finished Claude turn is walked
// back to its start in search of a wrap-up row; every other scan ends within a
// few rows.
const usageLimitScanRows = 200

// ActiveUsageLimit returns the usage limit cardID is stopped on, or nil when
// the conversation has moved on since (or never hit a limit). It walks back
// from the newest row in seq order and stops at the first row that settles the
// answer.
//
// A limit that failed the turn is active as soon as its row lands. A Claude
// wrap-up is active only once the turn it was injected into has finished:
// until then Claude is still working.
func (s *Store) ActiveUsageLimit(ctx context.Context, cardID string) (*UsageLimit, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, ts, role, payload_json FROM messages
		 WHERE card_id = ?
		   AND role IN ('runtime_error', 'user', 'assistant', 'reasoning', 'tool_call', 'tool_result')
		 ORDER BY seq DESC LIMIT ?`, cardID, usageLimitScanRows)
	if err != nil {
		return nil, fmt.Errorf("conversation: ActiveUsageLimit: %w", err)
	}
	defer rows.Close()
	turnEnded := false // walking back over a finished Claude turn
	for rows.Next() {
		var seq int64
		var ts time.Time
		var role, payload string
		if err := rows.Scan(&seq, &ts, &role, &payload); err != nil {
			return nil, fmt.Errorf("conversation: ActiveUsageLimit: %w", err)
		}
		switch {
		case role == RoleRuntimeError:
			var p runtimeErrorPayload
			if json.Unmarshal([]byte(payload), &p) != nil || !p.isUsageLimit() {
				continue
			}
			if turnEnded != (p.Code == claudeWrapUpCode) {
				// A wrap-up still in progress, or a failed turn that newer
				// output already followed.
				return nil, nil
			}
			return &UsageLimit{Seq: seq, Provider: p.Runtime, Message: p.Message, Ts: ts}, nil
		case role == "user":
			if !isClaudeLocalUserRow(payload) {
				return nil, nil
			}
		case turnEnded:
		case role == "assistant" && claudeTurnEnded(payload):
			turnEnded = true
		default:
			return nil, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("conversation: ActiveUsageLimit: %w", err)
	}
	return nil, nil
}
