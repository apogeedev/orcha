package webapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/tmux"
)

// realDetectorRuntime is the real Runtime, with only the key driver stubbed.
type realDetectorRuntime struct {
	*directorsess.Runtime
	answer func()
}

func (r realDetectorRuntime) AnswerQuestion(context.Context, string, []directorsess.QuestionSpec, []directorsess.AnswerEntry) error {
	r.answer()
	return nil
}

// TestDirectorAnswerQuestion_SyntheticRowRealDetector answers a pending
// orcha-synth-* question with the real pane detector: a Claude Code 2.1.339
// form must reach AnswerQuestion, a permission dialog must not.
func TestDirectorAnswerQuestion_SyntheticRowRealDetector(t *testing.T) {
	for fixture, tc := range map[string]struct {
		status   int
		answered bool
	}{
		"askuserquestion_v2.1.339_four_questions": {http.StatusNoContent, true},
		"claude_v2.1.339_permission":              {http.StatusConflict, false},
	} {
		t.Run(fixture, func(t *testing.T) {
			ctx := context.Background()
			pane, err := os.ReadFile("../tuipending/testdata/" + fixture + "_pane.txt")
			if err != nil {
				t.Fatal(err)
			}
			store, cs, reg := openDirectorTestStore(t), openTestConvStore(t), defaultTestRegistry(t)
			sess, err := store.Create(ctx, "claude", false, "ask", "@200")
			if err != nil {
				t.Fatal(err)
			}
			convKey := "director:" + sess.ID
			if _, err := cs.GetOrCreateConversation(ctx, convKey, "Director", ""); err != nil {
				t.Fatal(err)
			}
			if err := cs.RegisterCapture(ctx, "@200", convKey, t.TempDir()+"/session.jsonl"); err != nil {
				t.Fatal(err)
			}
			const synthID = "orcha-synth-askheader"
			appendMsg := func(role, payload string) {
				if err := cs.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{{
					Role: role, ToolName: "AskUserQuestion", ToolCallID: synthID, PayloadJSON: payload, RenderedText: role, Ts: time.Now(),
				}}); err != nil {
					t.Error(err)
				}
			}
			appendMsg("tool_call", `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"`+synthID+`","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A"}]}]}}]}}`)

			keysSent, answered := 0, false
			client := tmux.New(tmux.WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
				switch args[0] {
				case "capture-pane":
					return pane, nil
				case "send-keys":
					keysSent++
				}
				return nil, nil
			}))
			rt := realDetectorRuntime{
				Runtime: directorsess.NewRuntime(store, client, reg, "test-session", t.TempDir(), "", cs),
				answer: func() {
					answered = true
					appendMsg("tool_result", `{"type":"tool_result","tool_use_id":"`+synthID+`"}`)
				},
			}
			rr := httptest.NewRecorder()
			buildDirectorMuxWithConv(reg, store, cs, rt).ServeHTTP(rr, httptest.NewRequest(http.MethodPost,
				"/api/director/sessions/"+sess.ID+"/answer-question",
				strings.NewReader(`{"request_id":"`+synthID+`","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"]}]}`)))
			if rr.Code != tc.status || answered != tc.answered {
				t.Errorf("status=%d answered=%v, want %d and %v; body: %s", rr.Code, answered, tc.status, tc.answered, rr.Body)
			}
			if keysSent != 0 {
				t.Errorf("handler sent %d keys outside the driver", keysSent)
			}
		})
	}
}
