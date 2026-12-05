package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
		{"unknown window", "orcha:9", "toolu_new", agentAUQPane, http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cs := openTestConvStore(t)
			add := func(role, id, payload string) {
				if err := cs.AppendSyntheticMessages(ctx, "orcha-c1", []conversation.MessageEvent{{
					Role: role, ToolName: "AskUserQuestion", ToolCallID: id, PayloadJSON: payload,
				}}); err != nil {
					t.Errorf("append %s: %v", id, err)
				}
			}
			if _, err := cs.GetOrCreateConversation(ctx, "orcha-c1", "card", ""); err != nil {
				t.Fatal(err)
			}
			add("tool_call", "toolu_new", `{}`)

			tm := &fakeTmuxClient{
				windows:  []tmux.Window{{ID: "@7", Index: 1, Name: "[programmer] orcha-c1 task"}},
				captured: map[string]string{"@7": tc.pane},
			}
			driver := &fakeQuestionDriver{onDrive: func() {
				add("tool_result", "toolu_new", `{"message":{"content":[{"type":"tool_result","tool_use_id":"toolu_new","content":"ok"}]},"toolUseResult":{"answers":{"":"A"}}}`)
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
