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

func TestActiveUsageLimit(t *testing.T) {
	claude := func(lines ...string) []MessageEvent { return parseClaudeEvents([]byte(strings.Join(lines, "\n"))) }
	codex := func(lines ...string) []MessageEvent { return parseCodexEvents([]byte(strings.Join(lines, "\n"))) }
	row := func(role string) MessageEvent { return MessageEvent{Role: role, PayloadJSON: `{}`} }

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
