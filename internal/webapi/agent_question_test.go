package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/tmux"
)

const agentAUQPane = `Pick one?

❯ 1. A
  2. B
  3. Type something.
──────────────────────────────
  4. Chat about this

Enter to select · ↑/↓ to navigate · Esc to cancel
`

type fakeQuestionDriver struct {
	windows []string
	onDrive func()
	err     error
}

func (f *fakeQuestionDriver) AnswerQuestionInWindow(_ context.Context, window string, _ []directorsess.QuestionSpec, _ []directorsess.AnswerEntry) error {
	f.windows = append(f.windows, window)
	if f.err != nil {
		return f.err
	}
	if f.onDrive != nil {
		f.onDrive()
	}
	return nil
}

// lowercaseAUQPane is a captured Claude Code 2.1.347 form (options A and B),
// whose footer hints are lowercase.
func lowercaseAUQPane(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../tuipending/testdata/askuserquestion_v2.1.347_one_question_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAgentAnswerQuestion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, window, requestID, pane string
		want                          int
		driverErr                     error
	}{
		{"happy path", "orcha:1", "toolu_new", agentAUQPane, http.StatusNoContent, nil},
		{"lowercase form", "orcha:1", "toolu_new", lowercaseAUQPane(t), http.StatusNoContent, nil},
		{"stale request id", "orcha:1", "toolu_old", agentAUQPane, http.StatusConflict, nil},
		{"no form on screen", "orcha:1", "toolu_new", "idle", http.StatusConflict, nil},
		{"unknown window", "orcha:9", "toolu_new", agentAUQPane, http.StatusNotFound, nil},
		{"form not identified", "orcha:1", "toolu_new", agentAUQPane, http.StatusConflict,
			fmt.Errorf("%w does not show a known question", directorsess.ErrQuestionFormState)},
		{"custom text row unavailable", "orcha:1", "toolu_new", agentAUQPane, http.StatusUnprocessableEntity,
			directorsess.ErrAskUserQuestionCustomTextRowUnavailable},
		{"driver infra error", "orcha:1", "toolu_new", agentAUQPane, http.StatusInternalServerError,
			errors.New("tmux: capture-pane failed")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cs := openTestConvStore(t)
			add := func(role, id, payload string) {
				if err := cs.AppendSyntheticMessages(ctx, "orcha-c1", []conversation.MessageEvent{{
					Role: role, ToolName: "AskUserQuestion", ToolCallID: id, PayloadJSON: payload, Ts: time.Now().UTC(),
				}}); err != nil {
					t.Errorf("append %s: %v", id, err)
				}
			}
			if _, err := cs.GetOrCreateConversation(ctx, "orcha-c1", "card", ""); err != nil {
				t.Fatal(err)
			}
			if err := cs.RegisterCapture(ctx, "@7", "orcha-c1", "/transcript.jsonl"); err != nil {
				t.Fatal(err)
			}
			const pending = "toolu_new"
			add("tool_call", pending, `{}`)

			tm := &fakeTmuxClient{
				windows:  []tmux.Window{{ID: "@7", Index: 1, Name: "[programmer] orcha-c1 task"}},
				captured: map[string]string{"@7": tc.pane},
			}
			driver := &fakeQuestionDriver{err: tc.driverErr, onDrive: func() {
				add("tool_result", pending, `{"message":{"content":[{"type":"tool_result","tool_use_id":"`+pending+`","content":"ok"}]},"toolUseResult":{"answers":{"":"B"}}}`)
			}}
			mux := http.NewServeMux()
			mux.Handle("POST /api/agents/{window}/answer-question",
				AgentAnswerQuestionHandler(tm, driver, cs, "orcha", &AgentWindowLocks{}, nil))

			body := `{"request_id":"` + tc.requestID + `","questions":[{"options":["A","B"]}],"answers":[{"selectedOptions":["B"]}]}`
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/agents/"+tc.window+"/answer-question", strings.NewReader(body)))

			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
			}
			if tc.want == http.StatusNoContent || tc.driverErr != nil {
				if len(driver.windows) != 1 || driver.windows[0] != "@7" {
					t.Errorf("driven windows = %v, want [@7]", driver.windows)
				}
			} else if len(driver.windows) != 0 {
				t.Errorf("driven windows = %v, want none", driver.windows)
			}
		})
	}
}

func TestAgentsAskUserQuestionHasNoPendingPrompt(t *testing.T) {
	t.Parallel()
	for name, pane := range map[string]string{"separator layout": agentAUQPane, "lowercase footer": lowercaseAUQPane(t)} {
		tm := &fakeTmuxClient{
			windows:  []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] orcha-c1 task"}},
			captured: map[string]string{"@1": pane},
		}
		lister := &fakeLister{inFlight: []Record{{ID: "orcha-c1", Status: "in_progress", Assignee: "claude-1", Worktree: "/tmp/wt", Labels: []string{"role:programmer", "runtime:claude"}}}}
		rr := httptest.NewRecorder()
		AgentsHandler(tm, "orcha", lister, nil).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
		var agents []Agent
		if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil || len(agents) != 1 {
			t.Fatalf("%s: agents = %v, err = %v", name, agents, err)
		}
		if agents[0].PendingPrompt != nil {
			t.Errorf("%s: PendingPrompt = %+v, want nil", name, agents[0].PendingPrompt)
		}
		if agents[0].Status != "input" {
			t.Errorf("%s: Status = %q, want input", name, agents[0].Status)
		}
	}
}

func TestCardPreToolUseHookQuestion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := openTestConvStore(t)
	if _, err := cs.GetOrCreateConversation(ctx, "orcha-c1", "card", ""); err != nil {
		t.Fatal(err)
	}
	// A question an earlier, killed session never answered.
	if err := cs.AppendSyntheticMessages(ctx, "orcha-c1", []conversation.MessageEvent{{
		Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "orcha-synth-old",
		PayloadJSON: `{}`, Ts: time.Now().Add(-time.Hour).UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := cs.RegisterCapture(ctx, "@7", "orcha-c1", "/transcript.jsonl"); err != nil {
		t.Fatal(err)
	}
	hook := directorPreToolUseHookHandler(nil, cs, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	post := func(tool string) {
		body := `{"transcript_path":"/transcript.jsonl","tool_name":"` + tool + `","tool_use_id":"toolu_1","tool_input":{"questions":[]}}`
		rr := httptest.NewRecorder()
		hook.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(body)))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", tool, rr.Code)
		}
	}
	post("AskUserQuestion")
	post("AskUserQuestion") // a duplicate delivery adds nothing
	post("ExitPlanMode")    // plans stay Director-only

	msgs, _, err := cs.ListMessages(ctx, "orcha-c1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want the old question plus one new one", len(msgs))
	}
	pending, found, err := cs.FindPendingAskUserQuestionID(ctx, "orcha-c1")
	if err != nil || !found || pending != "toolu_1" {
		t.Errorf("pending = %q, %v, %v; want toolu_1", pending, found, err)
	}
}

// A replacement worker must not inherit the question an earlier one left open,
// and ingesting its own question must not touch that one.
func TestAgentAnswerQuestionAfterRestart(t *testing.T) {
	t.Parallel()
	for _, oldID := range []string{"toolu_old", "orcha-synth-old"} {
		t.Run(oldID, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cs := openTestConvStore(t)
			if _, err := cs.GetOrCreateConversation(ctx, "orcha-c1", "card", ""); err != nil {
				t.Fatal(err)
			}
			input := `{"questions":[{"question":"Pick one?"}]}`
			payload, err := buildSyntheticToolCallPayload(oldID, "AskUserQuestion", json.RawMessage(input))
			if err != nil {
				t.Fatal(err)
			}
			if err := cs.AppendSyntheticMessages(ctx, "orcha-c1", []conversation.MessageEvent{{
				Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: oldID,
				PayloadJSON: payload, Ts: time.Now().Add(-time.Hour).UTC(),
			}}); err != nil {
				t.Fatal(err)
			}
			if err := cs.RegisterCapture(ctx, "@7", "orcha-c1", "/transcript.jsonl"); err != nil {
				t.Fatal(err)
			}

			tm := &fakeTmuxClient{
				windows:  []tmux.Window{{ID: "@7", Index: 1, Name: "[programmer] orcha-c1 task"}},
				captured: map[string]string{"@7": agentAUQPane},
			}
			driver := &fakeQuestionDriver{onDrive: func() {
				// The transcript records the call and its result only now.
				if err := cs.AppendMessages(ctx, "orcha-c1", "@7", "", []conversation.MessageEvent{
					{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "toolu_new", PayloadJSON: `{}`, Ts: time.Now().UTC()},
					{Role: "tool_result", ToolCallID: "toolu_new", PayloadJSON: `{}`, Ts: time.Now().UTC()},
				}, 1); err != nil {
					t.Errorf("ingest: %v", err)
				}
			}}
			mux := http.NewServeMux()
			mux.Handle("POST /api/agents/{window}/answer-question",
				AgentAnswerQuestionHandler(tm, driver, cs, "orcha", &AgentWindowLocks{}, nil))
			post := func(id string) int {
				body := `{"request_id":"` + id + `","questions":[{"options":["A","B"]}],"answers":[{"selectedOptions":["A"]}]}`
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/agents/orcha:1/answer-question", strings.NewReader(body)))
				return rr.Code
			}

			// Before the replacement worker has published a question.
			if code := post(oldID); code != http.StatusConflict || len(driver.windows) != 0 {
				t.Fatalf("old id: status = %d, driven = %v; want 409 and no keys", code, driver.windows)
			}

			const newID = "toolu_new"
			if err := appendCardQuestion(ctx, cs, "orcha-c1", newID, json.RawMessage(input)); err != nil {
				t.Fatal(err)
			}
			if code := post(oldID); code != http.StatusConflict || len(driver.windows) != 0 {
				t.Fatalf("old id: status = %d, driven = %v; want 409 and no keys", code, driver.windows)
			}
			if code := post(newID); code != http.StatusNoContent {
				t.Fatalf("new id: status = %d, want 204", code)
			}

			// The abandoned row survives ingest, still unanswered.
			pending, found, err := cs.FindPendingAskUserQuestionID(ctx, "orcha-c1")
			if err != nil || !found || pending != oldID {
				t.Errorf("pending = %q, %v, %v; want %q kept", pending, found, err, oldID)
			}
		})
	}
}

// The hook can arrive before Claude has written any transcript, so a spawned
// worker must be matched to it without the ingester's discovery.
func TestSpawnedWorkerQuestionBeforeTranscript(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := openTestConvStore(t)
	cwd := t.TempDir()
	var command string
	client := tmux.New(
		tmux.WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "new-window" {
				command = args[len(args)-1]
				return []byte("@7\n"), nil
			}
			return nil, nil
		}),
		tmux.WithConversationCapture(t.TempDir(), cs, slog.New(slog.NewTextHandler(noopWriter{}, nil))),
	)
	client.EnableQuestionHook("/opt/bin/orcha", "127.0.0.1:9999")
	if _, err := client.SpawnAgent(ctx, "orcha", agentruntime.Claude, "", "programmer", "orcha-c1", "card", "", "task", cwd,
		agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo); err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`'--session-id' '([0-9a-f-]{36})'`).FindStringSubmatch(command)
	if match == nil {
		t.Fatalf("no --session-id in command: %s", command)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"transcript_path": conversation.ClaudeJSONLKnownPath(home, cwd, match[1]),
		"tool_name":       "AskUserQuestion", "tool_use_id": "toolu_1", "tool_input": map[string]any{"questions": []any{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	directorPreToolUseHookHandler(nil, cs, slog.New(slog.NewTextHandler(noopWriter{}, nil))).ServeHTTP(rr,
		httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", bytes.NewReader(payload)))
	if rr.Code != http.StatusOK {
		t.Fatalf("hook: status = %d", rr.Code)
	}

	tm := &fakeTmuxClient{
		windows:  []tmux.Window{{ID: "@7", Index: 1, Name: "[programmer] orcha-c1 task"}},
		captured: map[string]string{"@7": agentAUQPane},
	}
	driver := &fakeQuestionDriver{onDrive: func() {
		if err := cs.AppendMessages(ctx, "orcha-c1", "@7", "", []conversation.MessageEvent{
			{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "toolu_1", PayloadJSON: `{}`, Ts: time.Now().UTC()},
			{Role: "tool_result", ToolCallID: "toolu_1", PayloadJSON: `{}`, Ts: time.Now().UTC()},
		}, 1); err != nil {
			t.Errorf("ingest: %v", err)
		}
	}}
	mux := http.NewServeMux()
	mux.Handle("POST /api/agents/{window}/answer-question",
		AgentAnswerQuestionHandler(tm, driver, cs, "orcha", &AgentWindowLocks{}, nil))
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/agents/orcha:1/answer-question",
		strings.NewReader(`{"request_id":"toolu_1","questions":[{"options":["A","B"]}],"answers":[{"selectedOptions":["A"]}]}`)))
	if rr.Code != http.StatusNoContent || len(driver.windows) != 1 {
		t.Fatalf("status = %d, driven = %v; body=%s", rr.Code, driver.windows, rr.Body.String())
	}
}

// A worker can ask its next question before the transcript of the previous one
// is ingested. Each invocation must keep its own pending row.
func TestAgentAnswerQuestionConsecutive(t *testing.T) {
	t.Parallel()
	for name, second := range map[string]string{"different text": "Second?", "identical text": "First?"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cs := openTestConvStore(t)
			if _, err := cs.GetOrCreateConversation(ctx, "orcha-c1", "card", ""); err != nil {
				t.Fatal(err)
			}
			if err := cs.RegisterCapture(ctx, "@7", "orcha-c1", "/transcript.jsonl"); err != nil {
				t.Fatal(err)
			}
			hook := directorPreToolUseHookHandler(nil, cs, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
			ask := func(id, question string) {
				body := `{"transcript_path":"/transcript.jsonl","tool_name":"AskUserQuestion","tool_use_id":"` + id +
					`","tool_input":{"questions":[{"question":"` + question + `"}]}}`
				rr := httptest.NewRecorder()
				hook.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(body)))
				if rr.Code != http.StatusOK {
					t.Errorf("hook %s: status = %d", id, rr.Code)
				}
			}
			ingest := func(id string, offset int64) {
				if err := cs.AppendMessages(ctx, "orcha-c1", "@7", "", []conversation.MessageEvent{
					{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: id, PayloadJSON: `{}`, Ts: time.Now().UTC()},
					{Role: "tool_result", ToolCallID: id, PayloadJSON: `{}`, Ts: time.Now().UTC()},
				}, offset); err != nil {
					t.Errorf("ingest %s: %v", id, err)
				}
			}

			tm := &fakeTmuxClient{
				windows:  []tmux.Window{{ID: "@7", Index: 1, Name: "[programmer] orcha-c1 task"}},
				captured: map[string]string{"@7": agentAUQPane},
			}
			driver := &fakeQuestionDriver{}
			mux := http.NewServeMux()
			mux.Handle("POST /api/agents/{window}/answer-question",
				AgentAnswerQuestionHandler(tm, driver, cs, "orcha", &AgentWindowLocks{}, nil))
			post := func(id string) int {
				body := `{"request_id":"` + id + `","questions":[{"options":["A","B"]}],"answers":[{"selectedOptions":["A"]}]}`
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/agents/orcha:1/answer-question", strings.NewReader(body)))
				return rr.Code
			}

			ask("toolu_a", "First?")
			// Claude accepts A's answer and asks B before A reaches the store.
			driver.onDrive = func() {
				ask("toolu_b", second)
				ask("toolu_b", second) // duplicate delivery
				ingest("toolu_a", 1)
			}
			if code := post("toolu_a"); code != http.StatusNoContent {
				t.Fatalf("A: status = %d, want 204", code)
			}
			if pending, found, err := cs.FindPendingAskUserQuestionID(ctx, "orcha-c1"); err != nil || !found || pending != "toolu_b" {
				t.Fatalf("pending = %q, %v, %v; want toolu_b", pending, found, err)
			}
			driver.onDrive = func() { ingest("toolu_b", 2) }
			if code := post("toolu_b"); code != http.StatusNoContent {
				t.Fatalf("B: status = %d, want 204", code)
			}
			if len(driver.windows) != 2 {
				t.Errorf("driven windows = %v, want two", driver.windows)
			}
			msgs, _, err := cs.ListMessages(ctx, "orcha-c1", 0, 100)
			if err != nil || len(msgs) != 4 {
				t.Errorf("messages = %d, %v; want one call and one result per question", len(msgs), err)
			}
		})
	}
}

func TestAgentQuestionState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := openTestConvStore(t)
	tm := &fakeTmuxClient{windows: []tmux.Window{{ID: "@7", Index: 1, Name: "[programmer] orcha-c1 task"}}}
	mux := http.NewServeMux()
	mux.Handle("GET /api/agents/{window}/answer-question", AgentQuestionStateHandler(tm, cs, "orcha", nil))
	get := func(window string) (int, string) {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/agents/"+window+"/answer-question", nil))
		return rr.Code, rr.Body.String()
	}
	if code, body := get("orcha:1"); code != http.StatusOK || !strings.Contains(body, `"started_at":null`) {
		t.Errorf("no capture: %d %s", code, body)
	}
	if err := cs.RegisterCapture(ctx, "@7", "orcha-c1", "/transcript.jsonl"); err != nil {
		t.Fatal(err)
	}
	if code, body := get("orcha:1"); code != http.StatusOK || !strings.Contains(body, `"started_at":"`) {
		t.Errorf("with capture: %d %s", code, body)
	}
	if code, _ := get("orcha:9"); code != http.StatusNotFound {
		t.Errorf("unknown window: %d, want 404", code)
	}
}
