package conversation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const (
	codexLimitLine  = `{"timestamp":"2026-01-02T03:04:05.000Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1","last_agent_message":null,"error":{"message":"You’ve hit your usage limit. Upgrade to Pro or try again at 9:05 PM.","codex_error_info":"usage_limit_exceeded"},"duration_ms":920}}`
	codexObjectLine = `{"timestamp":"2026-01-02T03:04:05.000Z","type":"event_msg","payload":{"type":"task_complete","error":{"message":"stream failed","codex_error_info":{"response_stream_disconnected":{"http_status_code":502}}}}}`
	codexUserLine   = `{"timestamp":"2026-01-02T03:04:04.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}`
	codexModeLine   = `{"timestamp":"2026-01-02T03:04:06.000Z","type":"event_msg","payload":{"type":"task_started","collaboration_mode_kind":"plan"}}`

	claudeLimitLine = `{"type":"assistant","timestamp":"2026-01-02T03:04:05.000Z","error":"rate_limit","isApiErrorMessage":true,"apiErrorStatus":429,"message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"You've hit your limit · resets 3:30pm (America/New_York)"}]}}`
	claudeUserLine  = `{"type":"user","message":{"role":"user","content":"hello"}}`

	claudeWrapUpLine     = `{"type":"user","isMeta":true,"turnCompanion":true,"usageLimitNote":"wrap_up","timestamp":"2026-01-02T03:04:05.000Z","message":{"role":"user","content":"[Usage limit reached; a short grace allowance remains, then this turn is cut off without warning. Wrap up now.]"}}`
	claudeThinkingLine   = `{"type":"assistant","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"thinking","thinking":"hmm"}]}}`
	claudeToolCallLine   = `{"type":"assistant","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}`
	claudeToolResultLine = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`
	claudeMidTextLine    = `{"type":"assistant","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"text","text":"Saving progress."}]}}`
	claudeNoStopLine     = `{"type":"assistant","message":{"role":"assistant","stop_reason":null,"content":[{"type":"text","text":"Saving progress."}]}}`
	claudeEndTurnLine    = `{"type":"assistant","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Stopping here."}]}}`
	claudeMetaLine       = `{"type":"user","isMeta":true,"message":{"role":"user","content":"Caveat: local command"}}`
	claudeSystemLine     = `{"type":"system","subtype":"informational","content":"Usage limit reached · set to continue automatically at 9pm"}`
	claudeAutoLine       = `{"type":"user","isMeta":true,"origin":{"kind":"auto-continuation"},"promptSource":"system","message":{"role":"user","content":"Your claude.ai usage limit has reset. Continue the task."}}`
)

func decodeRuntimeError(t *testing.T, ev MessageEvent) runtimeErrorPayload {
	t.Helper()
	if ev.Role != RoleRuntimeError || ev.SourceID != "" || ev.RenderedText == "" {
		t.Fatalf("event = %+v, want a rendered runtime_error without SourceID", ev)
	}
	var p runtimeErrorPayload
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &p); err != nil {
		t.Fatal(err)
	}
	if p.Type != RoleRuntimeError || p.Name == "" {
		t.Fatalf("payload = %+v, want type runtime_error and a name", p)
	}
	return p
}

func TestCodexTaskCompleteErrors(t *testing.T) {
	for _, tc := range []struct{ name, line, code, message string }{
		{"usage limit", codexLimitLine, "usage_limit_exceeded", "You’ve hit your usage limit. Upgrade to Pro or try again at 9:05 PM."},
		{"object info", codexObjectLine, "response_stream_disconnected", "stream failed"},
		{"missing info", `{"type":"event_msg","payload":{"type":"task_complete","error":{"message":"boom"}}}`, "unknown", "boom"},
		{"string error", `{"type":"event_msg","payload":{"type":"task_complete","error":"boom"}}`, "unknown", "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := parseCodexEvents([]byte(tc.line + "\n"))
			if len(events) != 1 {
				t.Fatalf("events = %+v, want one", events)
			}
			p := decodeRuntimeError(t, events[0])
			if p.Runtime != "codex" || p.Code != tc.code || p.Message != tc.message {
				t.Errorf("payload = %+v", p)
			}
			if strings.Contains(events[0].PayloadJSON, "statusCode") {
				t.Errorf("unknown statusCode must be omitted: %s", events[0].PayloadJSON)
			}
			if !strings.Contains(events[0].RenderedText, tc.message) {
				t.Errorf("rendered = %q, want the message", events[0].RenderedText)
			}
		})
	}

	for _, line := range []string{
		`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done"}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","error":null}}`,
		`{"type":"event_msg","payload":{"type":"error","message":"limit","codex_error_info":"usage_limit_exceeded"}}`,
	} {
		if events := parseCodexEvents([]byte(line + "\n")); len(events) != 0 {
			t.Errorf("%s produced %+v, want no event", line, events)
		}
	}
}

func TestClaudeRateLimitLine(t *testing.T) {
	events := parseClaudeEvents([]byte(claudeLimitLine + "\n"))
	if len(events) != 1 {
		t.Fatalf("events = %+v, want one", events)
	}
	p := decodeRuntimeError(t, events[0])
	if p.Runtime != "claude" || p.Code != "rate_limit" || p.StatusCode != 429 ||
		p.Message != "You've hit your limit · resets 3:30pm (America/New_York)" {
		t.Errorf("payload = %+v", p)
	}

	for _, line := range []string{
		strings.Replace(claudeLimitLine, `"error":"rate_limit"`, `"error":"server_error"`, 1),
		strings.Replace(claudeLimitLine, `"error":"rate_limit"`, `"error":{"type":"rate_limit"}`, 1),
		strings.Replace(claudeLimitLine, `"isApiErrorMessage":true,`, ``, 1),
	} {
		events := parseClaudeEvents([]byte(line + "\n"))
		if len(events) != 1 || events[0].Role != "assistant" {
			t.Errorf("%s produced %+v, want one assistant event", line, events)
		}
	}
}

func TestClaudeWrapUpLine(t *testing.T) {
	for name, line := range map[string]string{
		"note and text": claudeWrapUpLine,
		"text only":     strings.Replace(claudeWrapUpLine, `"usageLimitNote":"wrap_up",`, ``, 1),
		"text block": strings.NewReplacer(`"usageLimitNote":"wrap_up",`, ``, `"content":"[Usage`, `"content":[{"type":"text","text":"[Usage`,
			`Wrap up now.]"`, `Wrap up now.]"}]`).Replace(claudeWrapUpLine),
		"note only": strings.Replace(claudeWrapUpLine, "[Usage limit reached;", "[Reworded;", 1),
	} {
		events := parseClaudeEvents([]byte(line + "\n"))
		if len(events) != 1 {
			t.Fatalf("%s: events = %+v, want one", name, events)
		}
		p := decodeRuntimeError(t, events[0])
		if p.Runtime != "claude" || p.Code != "usage_limit_wrap_up" || p.Name != "Usage limit reached" || p.Message == "" {
			t.Errorf("%s: payload = %+v", name, p)
		}
		for _, text := range []string{events[0].PayloadJSON, events[0].RenderedText, RenderClaudeJSONL([]byte(line))} {
			if strings.Contains(text, "grace allowance") {
				t.Errorf("%s: injected prompt kept in %q", name, text)
			}
		}
		if want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC); !events[0].Ts.Equal(want) {
			t.Errorf("%s: Ts = %s, want %s", name, events[0].Ts, want)
		}
	}

	// The same text typed by a person, or another meta row, is a user message.
	for _, line := range []string{
		strings.NewReplacer(`"isMeta":true,`, ``, `"usageLimitNote":"wrap_up",`, ``).Replace(claudeWrapUpLine),
		strings.Replace(claudeWrapUpLine, `"isMeta":true,`, ``, 1),
		claudeMetaLine,
		claudeAutoLine,
	} {
		events := parseClaudeEvents([]byte(line + "\n"))
		if len(events) != 1 || events[0].Role != "user" || events[0].PayloadJSON != line {
			t.Errorf("%s produced %+v, want one unchanged user event", line, events)
		}
	}
}

func TestActiveUsageLimit(t *testing.T) {
	claude := func(lines ...string) []MessageEvent { return parseClaudeEvents([]byte(strings.Join(lines, "\n"))) }
	codex := func(lines ...string) []MessageEvent { return parseCodexEvents([]byte(strings.Join(lines, "\n"))) }
	row := func(role string) MessageEvent { return MessageEvent{Role: role, PayloadJSON: `{}`} }
	// wrapUp is a turn that got the wrap-up prompt at seq 3, then lines.
	wrapUp := func(lines ...string) []MessageEvent {
		return claude(append([]string{claudeUserLine, claudeToolCallLine, claudeWrapUpLine}, lines...)...)
	}
	longTurn := func(pairs int) []string {
		var lines []string
		for range pairs {
			lines = append(lines, claudeToolCallLine, claudeToolResultLine)
		}
		return append(lines, claudeEndTurnLine)
	}
	pastedWrapUp := strings.NewReplacer(`"isMeta":true,`, ``, `"usageLimitNote":"wrap_up",`, ``).Replace(claudeWrapUpLine)

	for _, tc := range []struct {
		name     string
		events   []MessageEvent
		provider string
		seq      int64
	}{
		{"empty", nil, "", 0},
		{"codex limit", codex(codexUserLine, codexLimitLine), "codex", 2},
		{"codex mode row after the limit", codex(codexUserLine, codexLimitLine, codexModeLine), "codex", 2},
		{"codex other error", codex(codexUserLine, codexObjectLine), "", 0},
		{"codex new prompt", codex(codexUserLine, codexLimitLine, codexUserLine), "", 0},
		{"codex second failure", codex(codexUserLine, codexLimitLine, codexUserLine, codexLimitLine), "codex", 4},
		{"claude limit", claude(claudeUserLine, claudeLimitLine), "claude", 2},
		{"claude new prompt", claude(claudeUserLine, claudeLimitLine, claudeUserLine), "", 0},
		{"claude menu rows", claude(claudeUserLine, claudeLimitLine,
			`{"type":"user","isMeta":true,"message":{"role":"user","content":"Caveat: local command"}}`,
			`{"type":"user","message":{"role":"user","content":"<command-name>/rate-limit-options</command-name>"}}`,
			`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<local-command-stdout></local-command-stdout>"}]}}`,
		), "claude", 2},
		{"claude auto-continuation after the limit", claude(claudeUserLine, claudeLimitLine, claudeAutoLine), "", 0},
		{"claude finished turn after the limit", claude(claudeUserLine, claudeLimitLine, claudeEndTurnLine), "", 0},
		{"claude finished turn without a limit", claude(claudeUserLine, claudeToolCallLine, claudeToolResultLine, claudeEndTurnLine), "", 0},
		{"wrap-up finished", wrapUp(claudeToolResultLine, claudeThinkingLine, claudeMidTextLine, claudeToolCallLine, claudeToolResultLine, claudeEndTurnLine), "claude", 3},
		{"wrap-up finished, then local rows", wrapUp(claudeEndTurnLine, claudeSystemLine, claudeMetaLine), "claude", 3},
		{"wrap-up just injected", wrapUp(), "", 0},
		{"wrap-up in a tool call", wrapUp(claudeToolCallLine), "", 0},
		{"wrap-up after a tool result", wrapUp(claudeToolCallLine, claudeToolResultLine), "", 0},
		{"wrap-up in reasoning", wrapUp(claudeThinkingLine), "", 0},
		{"wrap-up text before a tool call", wrapUp(claudeMidTextLine), "", 0},
		{"wrap-up text without a stop reason", wrapUp(claudeNoStopLine), "", 0},
		{"wrap-up then auto-continuation", wrapUp(claudeEndTurnLine, claudeAutoLine), "", 0},
		{"wrap-up then a finished auto-continuation", wrapUp(claudeEndTurnLine, claudeAutoLine, claudeEndTurnLine), "", 0},
		{"wrap-up then new prompt", wrapUp(claudeEndTurnLine, claudeUserLine), "", 0},
		{"wrap-up then a finished new turn", wrapUp(claudeEndTurnLine, claudeUserLine, claudeEndTurnLine), "", 0},
		{"wrap-up cut off by a hard limit", wrapUp(claudeToolCallLine, claudeToolResultLine, claudeLimitLine), "claude", 6},
		{"wrap-up in a long turn", wrapUp(longTurn(90)...), "claude", 3},
		{"wrap-up beyond the scan cap", wrapUp(longTurn(usageLimitScanRows)...), "", 0},
		{"pasted wrap-up text", claude(pastedWrapUp, claudeEndTurnLine), "", 0},
		{"opencode error", []MessageEvent{{Role: RoleRuntimeError, PayloadJSON: `{"type":"runtime_error","name":"APIError","statusCode":429}`}}, "", 0},
		{"assistant after", append(codex(codexLimitLine), row("assistant")), "", 0},
		{"reasoning after", append(codex(codexLimitLine), row("reasoning")), "", 0},
		{"tool call after", append(codex(codexLimitLine), row("tool_call")), "", 0},
		{"tool result after", append(codex(codexLimitLine), row("tool_result")), "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := openTestStore(t)
			ctx := context.Background()
			if err := s.AppendSyntheticMessages(ctx, "director:d-1", tc.events); err != nil {
				t.Fatal(err)
			}
			got, err := s.ActiveUsageLimit(ctx, "director:d-1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.provider == "" {
				if got != nil {
					t.Fatalf("limit = %+v, want none", got)
				}
				return
			}
			if got == nil || got.Provider != tc.provider || got.Seq != tc.seq || got.Message == "" {
				t.Fatalf("limit = %+v, want %s at seq %d", got, tc.provider, tc.seq)
			}
		})
	}
}

// ActiveUsageLimit carries the limit row's event time, so callers can resolve
// a time-only reset against when the limit happened rather than when it was read.
func TestActiveUsageLimitEventTime(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 3, 10, 19, 29, 55, 0, time.UTC)
	events := parseClaudeEvents([]byte(claudeUserLine + "\n" + claudeLimitLine))
	for i := range events {
		events[i].Ts = at
	}
	if err := s.AppendSyntheticMessages(ctx, "card-1", events); err != nil {
		t.Fatal(err)
	}
	got, err := s.ActiveUsageLimit(ctx, "card-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !got.Ts.Equal(at) {
		t.Fatalf("limit = %+v, want Ts %s", got, at)
	}
}
