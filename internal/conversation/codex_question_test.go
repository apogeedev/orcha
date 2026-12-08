package conversation

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

const (
	codexCallLine = `{"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"call_1","arguments":"{\"questions\":[{\"header\":\"Platform\",\"id\":\"platform\",\"question\":\"Which platform?\",\"options\":[{\"label\":\"Web\",\"description\":\"Browser.\"},{\"label\":\"Desktop\",\"description\":\"App.\"}]}]}"}}`
	codexTurnLine = `{"type":"event_msg","payload":{"type":"task_started","collaboration_mode_kind":"plan"}}`
)

func codexOutputLine(t *testing.T, callID, output string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call_output", "call_id": callID, "output": output,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type storedResult struct {
	Message struct {
		Content []struct {
			ToolUseID string `json:"tool_use_id"`
			IsError   bool   `json:"is_error"`
		} `json:"content"`
	} `json:"message"`
	ToolUseResult struct {
		Answers     map[string]string            `json:"answers"`
		Annotations map[string]map[string]string `json:"annotations"`
	} `json:"toolUseResult"`
}

// ingestCodexQuestion stores the call and then each line in its own batch.
func ingestCodexQuestion(t *testing.T, lines ...string) (*Store, storedResult) {
	t.Helper()
	store, _ := openTestStore(t)
	ctx := context.Background()
	const card = "director:s1"
	if _, err := store.GetOrCreateConversation(ctx, card, "t", "d"); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterCapture(ctx, "@1", card, CodexJSONLSentinel("/tmp/project", time.Now())); err != nil {
		t.Fatal(err)
	}
	for i, line := range append([]string{codexCallLine}, lines...) {
		if err := store.AppendMessages(ctx, card, "@1", "", parseCodexEvents([]byte(line)), int64(i+1)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if id, ok, err := store.FindPendingAskUserQuestionID(ctx, card); id != "call_1" || !ok || err != nil {
				t.Fatalf("pending = %q %v %v", id, ok, err)
			}
		}
	}
	var result storedResult
	if payload, found, err := store.GetToolResultPayload(ctx, card, "call_1"); err != nil {
		t.Fatal(err)
	} else if found {
		if err := json.Unmarshal([]byte(payload), &result); err != nil {
			t.Fatal(err)
		}
	}
	return store, result
}

func TestCodexQuestionResult(t *testing.T) {
	cases := []struct {
		name, line, answer, note string
		isError                  bool
	}{
		{name: "option and note", line: codexOutputLine(t, "call_1", `{"answers":{"platform":{"answers":["Desktop","user_note: macOS first"]}}}`), answer: "Desktop", note: "macOS first"},
		{name: "text only", line: codexOutputLine(t, "call_1", `{"answers":{"platform":{"answers":["None of the above","user_note: a TUI"]}}}`), answer: "(notes only)", note: "a TUI"},
		{name: "unanswered", line: codexOutputLine(t, "call_1", `{"answers":{"platform":{"answers":[]}}}`)},
		{name: "cancelled", line: codexOutputLine(t, "call_1", "aborted by user after 20.3s"), isError: true},
		{name: "new turn", line: codexTurnLine, isError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, got := ingestCodexQuestion(t, tc.line)
			if _, pending, err := store.FindPendingAskUserQuestionID(context.Background(), "director:s1"); pending || err != nil {
				t.Fatalf("still pending (%v)", err)
			}
			if len(got.Message.Content) != 1 || got.Message.Content[0].ToolUseID != "call_1" || got.Message.Content[0].IsError != tc.isError {
				t.Fatalf("content = %+v", got.Message.Content)
			}
			if got.ToolUseResult.Answers["Which platform?"] != tc.answer || got.ToolUseResult.Annotations["Which platform?"]["notes"] != tc.note {
				t.Fatalf("result = %+v", got.ToolUseResult)
			}
		})
	}
}

func TestCodexOtherOutputsUnchanged(t *testing.T) {
	line := codexOutputLine(t, "call_2", "ok")
	events := parseCodexEvents([]byte(line))
	store, _ := ingestCodexQuestion(t, line)
	got, found, err := store.GetToolResultPayload(context.Background(), "director:s1", "call_2")
	if err != nil || !found || got != events[0].PayloadJSON {
		t.Fatalf("payload = %q %v %v", got, found, err)
	}
}
