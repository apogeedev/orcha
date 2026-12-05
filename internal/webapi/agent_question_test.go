package webapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
}

func (f *fakeQuestionDriver) AnswerQuestionInWindow(_ context.Context, window string, _ []directorsess.QuestionSpec, _ []directorsess.AnswerEntry) error {
	f.windows = append(f.windows, window)
	if f.onDrive != nil {
		f.onDrive()
	}
	return nil
}

func TestAgentAnswerQuestion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, window, requestID, pane string
		want                          int
	}{
		{"happy path", "orcha:1", "toolu_new", agentAUQPane, http.StatusNoContent},
		{"stale request id", "orcha:1", "toolu_old", agentAUQPane, http.StatusConflict},
		{"no form on screen", "orcha:1", "toolu_new", "idle", http.StatusConflict},
		{"synthetic request id", "orcha:1", "orcha-synth-1", agentAUQPane, http.StatusNoContent},
		{"unknown window", "orcha:9", "toolu_new", agentAUQPane, http.StatusNotFound},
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
			pending := "toolu_new"
			if strings.HasPrefix(tc.requestID, "orcha-synth-") {
				pending = tc.requestID
			}
			add("tool_call", pending, `{}`)

			tm := &fakeTmuxClient{
				windows:  []tmux.Window{{ID: "@7", Index: 1, Name: "[programmer] orcha-c1 task"}},
				captured: map[string]string{"@7": tc.pane},
			}
			driver := &fakeQuestionDriver{onDrive: func() {
				add("tool_result", pending, `{"message":{"content":[{"type":"tool_result","tool_use_id":"`+pending+`","content":"ok"}]},"toolUseResult":{"answers":{"":"A"}}}`)
			}}
			mux := http.NewServeMux()
			mux.Handle("POST /api/agents/{window}/answer-question",
				AgentAnswerQuestionHandler(tm, driver, cs, "orcha", &AgentWindowLocks{}, nil))

			body := `{"request_id":"` + tc.requestID + `","questions":[{"options":["A","B"]}],"answers":[{"selectedOptions":["A"]}]}`
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/agents/"+tc.window+"/answer-question", strings.NewReader(body)))

			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
			}
			if tc.want == http.StatusNoContent {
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
	tm := &fakeTmuxClient{
		windows:  []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] orcha-c1 task"}},
		captured: map[string]string{"@1": agentAUQPane},
	}
	lister := &fakeLister{inFlight: []Record{{ID: "orcha-c1", Status: "in_progress", Assignee: "claude-1", Worktree: "/tmp/wt", Labels: []string{"role:programmer", "runtime:claude"}}}}
	rr := httptest.NewRecorder()
	AgentsHandler(tm, "orcha", lister, nil).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil || len(agents) != 1 {
		t.Fatalf("agents = %v, err = %v", agents, err)
	}
	if agents[0].PendingPrompt != nil {
		t.Errorf("PendingPrompt = %+v, want nil", agents[0].PendingPrompt)
	}
	if agents[0].Status != "input" {
		t.Errorf("Status = %q, want input", agents[0].Status)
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
		body := `{"transcript_path":"/transcript.jsonl","tool_name":"` + tool + `","tool_input":{"questions":[]}}`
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
	if err != nil || !found || pending == "orcha-synth-old" {
		t.Errorf("pending = %q, %v, %v; want the new synthetic id", pending, found, err)
	}
}

// A replacement worker must not inherit the question an earlier one left open,
// and reconciling its own question must not touch that one.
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

			capture, err := cs.GetCapture(ctx, "@7")
			if err != nil {
				t.Fatal(err)
			}
			if err := appendCardQuestion(ctx, cs, capture, json.RawMessage(input)); err != nil {
				t.Fatal(err)
			}
			newID, _, err := cs.FindPendingAskUserQuestionID(ctx, "orcha-c1")
			if err != nil {
				t.Fatal(err)
			}
			if code := post(oldID); code != http.StatusConflict || len(driver.windows) != 0 {
				t.Fatalf("old id: status = %d, driven = %v; want 409 and no keys", code, driver.windows)
			}
			if code := post(newID); code != http.StatusNoContent {
				t.Fatalf("new id: status = %d, want 204", code)
			}

			// The abandoned row survives reconciliation, still unanswered.
			pending, found, err := cs.FindPendingAskUserQuestionID(ctx, "orcha-c1")
			if err != nil || !found || pending != oldID {
				t.Errorf("pending = %q, %v, %v; want %q kept", pending, found, err, oldID)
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
