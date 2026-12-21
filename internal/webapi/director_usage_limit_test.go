package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/tmux"
)

// usageLimitFixture feeds transcript lines through the real ingester into one
// Director session.
type usageLimitFixture struct {
	t     *testing.T
	store *directorsess.Store
	conv  *conversation.Store
	mux   *http.ServeMux
	sess  directorsess.Session
	path  string
	drain func(context.Context, *conversation.Store, conversation.Capture) error
}

func newUsageLimitFixture(t *testing.T, agent string) *usageLimitFixture {
	t.Helper()
	ctx := context.Background()
	f := &usageLimitFixture{t: t, store: openDirectorTestStore(t), conv: openTestConvStore(t)}
	f.mux = buildDirectorMuxWithConv(defaultTestRegistry(t), f.store, f.conv, newStubRuntime(f.store))
	sess, err := f.store.Create(ctx, agent, false, "test", "@1")
	if err != nil {
		t.Fatal(err)
	}
	f.sess = sess
	f.path = filepath.Join(t.TempDir(), "transcript.jsonl")
	f.drain = conversation.DrainClaudeJSONL
	if agent == "codex" {
		f.drain = conversation.DrainCodexJSONL
	}
	key := "director:" + sess.ID
	if _, err := f.conv.GetOrCreateConversation(ctx, key, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.conv.RegisterCapture(ctx, "@1", key, f.path); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *usageLimitFixture) ingest(lines ...string) {
	f.t.Helper()
	file, err := os.OpenFile(f.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	for _, line := range lines {
		if _, err := file.WriteString(line + "\n"); err != nil {
			f.t.Fatal(err)
		}
	}
	capture, err := f.conv.GetCapture(context.Background(), "@1")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.drain(context.Background(), f.conv, capture); err != nil {
		f.t.Fatal(err)
	}
}

func (f *usageLimitFixture) get(path string, out any) {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		f.t.Fatal(err)
	}
}

// check asserts that the list and single-session responses agree, and returns
// the usageLimit id ("" when absent).
func (f *usageLimitFixture) check(wantProvider string) string {
	f.t.Helper()
	var single directorSessionJSON
	f.get("/api/director/sessions/"+f.sess.ID, &single)
	var list struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	f.get("/api/director/sessions", &list)
	if len(list.Sessions) != 1 {
		f.t.Fatalf("sessions = %+v, want one", list.Sessions)
	}
	id := ""
	for i, got := range []directorSessionJSON{single, list.Sessions[0]} {
		if wantProvider == "" {
			if got.UsageLimit != nil || got.WindowStatus != "" {
				f.t.Fatalf("response %d: usageLimit = %+v, windowStatus = %q, want neither", i, got.UsageLimit, got.WindowStatus)
			}
			continue
		}
		if got.UsageLimit == nil || got.UsageLimit.Provider != wantProvider || got.UsageLimit.ID == "" || got.UsageLimit.Message == "" {
			f.t.Fatalf("response %d: usageLimit = %+v, want %s", i, got.UsageLimit, wantProvider)
		}
		if got.WindowStatus != "attention" || got.Status != "active" {
			f.t.Fatalf("response %d: windowStatus = %q, status = %q, want attention and active", i, got.WindowStatus, got.Status)
		}
		if i == 1 && got.UsageLimit.ID != id {
			f.t.Fatalf("ids differ: %q and %q", id, got.UsageLimit.ID)
		}
		id = got.UsageLimit.ID
	}
	return id
}

func TestDirectorUsageLimit(t *testing.T) {
	for _, tc := range []struct {
		agent, prompt, limit string
		ignored              []string
	}{
		{
			agent:   "codex",
			prompt:  `{"timestamp":"2026-01-02T03:04:04.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}`,
			limit:   `{"timestamp":"2026-01-02T03:04:05.000Z","type":"event_msg","payload":{"type":"task_complete","error":{"message":"You’ve hit your usage limit.","codex_error_info":"usage_limit_exceeded"}}}`,
			ignored: []string{`{"timestamp":"2026-01-02T03:04:06.000Z","type":"event_msg","payload":{"type":"task_started","collaboration_mode_kind":"plan"}}`},
		},
		{
			agent:  "claude",
			prompt: `{"type":"user","timestamp":"2026-01-02T03:04:04.000Z","message":{"role":"user","content":"hello"}}`,
			limit:  `{"type":"assistant","timestamp":"2026-01-02T03:04:05.000Z","error":"rate_limit","isApiErrorMessage":true,"apiErrorStatus":429,"message":{"role":"assistant","content":[{"type":"text","text":"You've hit your limit"}]}}`,
			ignored: []string{
				`{"type":"user","isMeta":true,"message":{"role":"user","content":"Caveat"}}`,
				`{"type":"user","message":{"role":"user","content":"<command-name>/usage</command-name>"}}`,
				`{"type":"user","message":{"role":"user","content":"<local-command-stdout>ok</local-command-stdout>"}}`,
			},
		},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			f := newUsageLimitFixture(t, tc.agent)
			f.ingest(tc.prompt)
			f.check("")

			f.ingest(tc.limit)
			// A Director user row saved now is far newer than the error.
			if _, err := f.store.AppendMessage(context.Background(), f.sess.ID, "user", json.RawMessage(`"hello"`)); err != nil {
				t.Fatal(err)
			}
			first := f.check(tc.agent)
			f.ingest(tc.ignored...)
			if again := f.check(tc.agent); again != first {
				t.Fatalf("id changed from %q to %q for the same failure", first, again)
			}

			f.ingest(tc.prompt)
			f.check("")
			f.ingest(tc.limit)
			if second := f.check(tc.agent); second == first {
				t.Fatalf("second failure reused id %q", first)
			}

			if err := f.store.Close(context.Background(), f.sess.ID); err != nil {
				t.Fatal(err)
			}
			var closed directorSessionJSON
			f.get("/api/director/sessions/"+f.sess.ID, &closed)
			if closed.UsageLimit != nil || closed.WindowStatus != "" {
				t.Fatalf("closed session: usageLimit = %+v, windowStatus = %q", closed.UsageLimit, closed.WindowStatus)
			}
		})
	}
}

// A Claude turn that wrapped up normally after the usage-limit notice reports
// the limit once it has finished, until Claude continues by itself.
func TestDirectorUsageLimit_ClaudeWrapUp(t *testing.T) {
	f := newUsageLimitFixture(t, "claude")
	f.ingest(
		`{"type":"user","message":{"role":"user","content":"hello"}}`,
		`{"type":"user","isMeta":true,"usageLimitNote":"wrap_up","message":{"role":"user","content":"[Usage limit reached; a short grace allowance remains."}}`,
		`{"type":"assistant","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}`,
	)
	f.check("")
	f.ingest(
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`,
		`{"type":"assistant","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Stopping here."}]}}`,
	)
	f.check("claude")
	f.ingest(`{"type":"user","isMeta":true,"origin":{"kind":"auto-continuation"},"message":{"role":"user","content":"Continue the task."}}`)
	f.check("")
}

func TestDirectorUsageLimit_CodexObjectErrorInfo(t *testing.T) {
	f := newUsageLimitFixture(t, "codex")
	f.ingest(`{"type":"event_msg","payload":{"type":"task_complete","error":{"message":"stream failed","codex_error_info":{"response_stream_disconnected":{"http_status_code":502}}}}}`)
	f.check("")
}

// TestDirectorMessages_FailedPromptPrecedesRuntimeError sends a prompt through
// the real SendPrompt while the limit error lands in the transcript before
// delivery is confirmed, so the user row is saved after the error row.
func TestDirectorMessages_FailedPromptPrecedesRuntimeError(t *testing.T) {
	f := newUsageLimitFixture(t, "codex")
	failed := false
	tc := tmux.New(tmux.WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if !failed && args[0] == "send-keys" && args[len(args)-1] == "Enter" {
			failed = true
			line := func(v map[string]any) string {
				v["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
				b, _ := json.Marshal(v)
				return string(b)
			}
			f.ingest(
				line(map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "hello"}}}}),
				line(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "error": map[string]any{"message": "limit", "codex_error_info": "usage_limit_exceeded"}}}),
			)
		}
		return nil, nil
	}))
	rt := directorsess.NewRuntime(f.store, tc, defaultTestRegistry(t), "test-session", t.TempDir(), "", f.conv)
	if err := rt.SendPrompt(context.Background(), f.sess.ID, "hello", false); err != nil {
		t.Fatal(err)
	}

	var out struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	f.get("/api/director/sessions/"+f.sess.ID+"/messages", &out)
	if len(out.Messages) != 2 || out.Messages[0].Type != "user" || out.Messages[1].Type != "runtime_error" {
		t.Fatalf("messages = %+v, want the prompt then its runtime_error", out.Messages)
	}
}
