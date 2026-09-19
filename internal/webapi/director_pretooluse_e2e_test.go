package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"orcha/internal/conversation"
)

// e2eQuestions is a minimal AskUserQuestion tool_input shared by all subtests.
const e2eQuestions = `{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}`

// e2eAnswerQuestions is the questions array for answer-question (QuestionSpec shape).
const e2eAnswerQuestions = `[{"multiSelect":false,"options":["A"]}]`

// e2eAnswers is the matching answers array for answer-question (AnswerEntry shape).
const e2eAnswers = `[{"selectedOptions":["A"],"customText":""}]`

// TestDirectorPreToolUseE2E is an end-to-end verification of the full
// PreToolUse hook → daemon → convStore → answer → JSONL ingest pipeline.
//
// It stubs the claude/tmux side (stubRuntime + in-process httptest.Server) while
// exercising the real webapi handlers, directorsess.Store, and conversation.Store.
// No external dependencies; runs as part of `go test ./...`.
func TestDirectorPreToolUseE2E(t *testing.T) {
	t.Parallel()

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	stub := &stubRuntime{store: store}
	srv := httptest.NewServer(buildDirectorMuxWithConv(reg, store, cs, stub))
	t.Cleanup(srv.Close)

	// HappyPathWithDedup exercises the full golden path:
	//   hook → synthetic orcha-synth-* row → answer with synthetic id →
	//   real JSONL ingest → dedup rewrites synthetic id to real toolu_* →
	//   /messages shows 1 tool_call (real id) + 1 tool_result (answered).
	t.Run("HappyPathWithDedup", func(t *testing.T) {
		ctx := context.Background()

		sess, err := store.Create(ctx, "claude", false, "e2e-happy", "")
		if err != nil {
			t.Fatalf("store.Create: %v", err)
		}
		convKey := "director:" + sess.ID
		transcriptPath := fmt.Sprintf("/tmp/orcha-e2e-happy-%s.jsonl", sess.ID)

		if _, err := cs.GetOrCreateConversation(ctx, convKey, "e2e happy", ""); err != nil {
			t.Fatalf("GetOrCreateConversation: %v", err)
		}
		winID := "win-e2e-happy-" + sess.ID
		if err := cs.RegisterCapture(ctx, winID, convKey, transcriptPath); err != nil {
			t.Fatalf("RegisterCapture: %v", err)
		}
		if err := store.UpdateTmuxWindow(ctx, sess.ID, winID); err != nil {
			t.Fatalf("UpdateTmuxWindow: %v", err)
		}

		// Step 3: invoke the PreToolUse hook endpoint (simulating `orcha hook pretooluse`).
		hookBody := fmt.Sprintf(
			`{"session_id":%q,"transcript_path":%q,"cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":%s}`,
			sess.ID, transcriptPath, e2eQuestions,
		)
		e2ePostJSON(t, srv.URL+"/api/director/hook/pretooluse", hookBody, http.StatusOK)

		// Step 4: poll /messages until the synthetic tool_call row appears.
		var synthID string
		var synthPayload json.RawMessage
		for i := range 40 {
			msgs := e2eFetchMessages(t, srv.URL, sess.ID)
			for _, m := range msgs {
				if m.Type == "tool_call" {
					synthID = e2eExtractToolCallID(t, m.Payload)
					synthPayload = m.Payload
					break
				}
			}
			if synthID != "" {
				break
			}
			if i < 39 {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if synthID == "" {
			t.Fatal("timed out waiting for synthetic tool_call row in /messages")
		}
		if !strings.HasPrefix(synthID, "orcha-synth-") {
			t.Errorf("hook produced tool_call id %q; want orcha-synth-* prefix", synthID)
		}
		// Verify the synthetic payload envelope type is "assistant" so detectRuntime()
		// returns "claude" on the first poll and the AskUserQuestion widget renders
		// questions immediately without a blank-questions intermediate state.
		var synthEnv struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(synthPayload, &synthEnv); err != nil {
			t.Fatalf("unmarshal synthetic payload envelope: %v", err)
		}
		if synthEnv.Type != "assistant" {
			t.Errorf("synthetic payload envelope type = %q, want \"assistant\" (viewer detectRuntime requires this)", synthEnv.Type)
		}

		// Step 5: answering with the synthetic id before the real toolu_* has
		// appeared must return 409 (TUI form not ready) — not send key events.
		answerBody := fmt.Sprintf(
			`{"request_id":%q,"questions":%s,"answers":%s}`,
			synthID, e2eAnswerQuestions, e2eAnswers,
		)
		e2ePostJSON(t, srv.URL+"/api/director/sessions/"+sess.ID+"/answer-question", answerBody, http.StatusConflict)

		// Step 6a: append the real tool_use row (dedup rewrites synth → real id).
		const realCallID = "toolu_real_e2e_happy"
		realToolUsePayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_e2e_happy","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
		toolUseEvent := []conversation.MessageEvent{
			{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realToolUsePayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
		}
		if err := cs.AppendMessages(ctx, convKey, winID, "AskUserQuestion\n", toolUseEvent, 500); err != nil {
			t.Fatalf("AppendMessages (real tool_use): %v", err)
		}

		// Step 6b: inject the tool_result asynchronously after a short delay to
		// simulate Claude processing the answer (the handler polls for it).
		realToolResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_e2e_happy","content":"A"}]}}`
		go func() {
			time.Sleep(100 * time.Millisecond)
			toolResultEvent := []conversation.MessageEvent{
				{Role: "tool_result", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realToolResultPayload, RenderedText: "RESULT: A\n", Ts: time.Now().UTC()},
			}
			_ = cs.AppendMessages(ctx, convKey, winID, "RESULT: A\n", toolResultEvent, 600)
		}()

		// Step 6c: now answer with the synthetic id — the real toolu_* is in the
		// store so the handler resolves it, sends key events, and polls until the
		// tool_result (injected above) confirms the answer was recorded.
		e2ePostJSON(t, srv.URL+"/api/director/sessions/"+sess.ID+"/answer-question", answerBody, http.StatusNoContent)

		// Step 7: verify post-state — exactly 1 tool_call (rewritten to real id) + 1 tool_result.
		msgs := e2eFetchMessages(t, srv.URL, sess.ID)
		var toolCallRows, toolResultRows int
		var finalCallID string
		for _, m := range msgs {
			switch m.Type {
			case "tool_call":
				toolCallRows++
				finalCallID = e2eExtractToolCallID(t, m.Payload)
			case "tool_result":
				toolResultRows++
			}
		}
		if toolCallRows != 1 {
			t.Errorf("post-ingest: want 1 tool_call row, got %d (dedup may have failed)", toolCallRows)
		}
		if toolResultRows != 1 {
			t.Errorf("post-ingest: want 1 tool_result row, got %d", toolResultRows)
		}
		if finalCallID != realCallID {
			t.Errorf("post-ingest tool_call id = %q, want %q (dedup must rewrite synthetic → real id)", finalCallID, realCallID)
		}
	})

	// NonDirectorConvKeyNoOp verifies that the hook is a no-op when the
	// transcript belongs to a non-director conversation (no "director:" prefix).
	t.Run("NonDirectorConvKeyNoOp", func(t *testing.T) {
		ctx := context.Background()

		const nonDirKey = "orcha-nondirector-e2e-task"
		transcriptPath := "/tmp/orcha-e2e-nondirector.jsonl"
		if _, err := cs.GetOrCreateConversation(ctx, nonDirKey, "non-director", ""); err != nil {
			t.Fatalf("GetOrCreateConversation: %v", err)
		}
		if err := cs.RegisterCapture(ctx, "win-nondirector-e2e", nonDirKey, transcriptPath); err != nil {
			t.Fatalf("RegisterCapture: %v", err)
		}

		hookBody := fmt.Sprintf(
			`{"session_id":"x","transcript_path":%q,"cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":%s}`,
			transcriptPath, e2eQuestions,
		)
		e2ePostJSON(t, srv.URL+"/api/director/hook/pretooluse", hookBody, http.StatusOK)

		// No messages should appear for the non-director convKey.
		_, total, err := cs.ListMessages(ctx, nonDirKey, 0, 100)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		if total != 0 {
			t.Errorf("hook inserted %d message(s) for non-director key %q; want 0", total, nonDirKey)
		}
	})

	// IdempotentHook verifies that two hook invocations with the same questions
	// payload produce exactly one unresolved synthetic tool_call row (the second
	// call is a no-op). This prevents duplicate AskUserQuestion widgets from
	// appearing in the UI when the hook fires twice for the same tool call.
	t.Run("IdempotentHook", func(t *testing.T) {
		ctx := context.Background()

		sess, err := store.Create(ctx, "claude", false, "e2e-idempotent", "")
		if err != nil {
			t.Fatalf("store.Create: %v", err)
		}
		convKey := "director:" + sess.ID
		transcriptPath := fmt.Sprintf("/tmp/orcha-e2e-idempotent-%s.jsonl", sess.ID)

		if _, err := cs.GetOrCreateConversation(ctx, convKey, "e2e idempotent", ""); err != nil {
			t.Fatalf("GetOrCreateConversation: %v", err)
		}
		winID := "win-e2e-idempotent-" + sess.ID
		if err := cs.RegisterCapture(ctx, winID, convKey, transcriptPath); err != nil {
			t.Fatalf("RegisterCapture: %v", err)
		}
		if err := store.UpdateTmuxWindow(ctx, sess.ID, winID); err != nil {
			t.Fatalf("UpdateTmuxWindow: %v", err)
		}

		hookBody := fmt.Sprintf(
			`{"session_id":%q,"transcript_path":%q,"cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":%s}`,
			sess.ID, transcriptPath, e2eQuestions,
		)

		// Fire the hook twice with the same payload.
		e2ePostJSON(t, srv.URL+"/api/director/hook/pretooluse", hookBody, http.StatusOK)
		e2ePostJSON(t, srv.URL+"/api/director/hook/pretooluse", hookBody, http.StatusOK)

		// Exactly one synthetic tool_call row must appear — the second hook
		// invocation must be a no-op (idempotent insert guard).
		var synthID string
		for i := range 40 {
			msgs := e2eFetchMessages(t, srv.URL, sess.ID)
			var toolCallRows int
			for _, m := range msgs {
				if m.Type == "tool_call" {
					toolCallRows++
					synthID = e2eExtractToolCallID(t, m.Payload)
				}
			}
			if toolCallRows > 0 {
				if toolCallRows != 1 {
					t.Errorf("after two identical hook invocations: want 1 synthetic tool_call row, got %d (double-insert detected)", toolCallRows)
				}
				break
			}
			if i < 39 {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if synthID == "" {
			t.Fatal("no synthetic tool_call row found after hook invocations")
		}

		// Answering before the real toolu_* has appeared must return 409.
		answerBody := fmt.Sprintf(
			`{"request_id":%q,"questions":%s,"answers":%s}`,
			synthID, e2eAnswerQuestions, e2eAnswers,
		)
		e2ePostJSON(t, srv.URL+"/api/director/sessions/"+sess.ID+"/answer-question", answerBody, http.StatusConflict)

		// Ingest the real tool_use row (dedup rewrites synth → real id).
		const realCallID = "toolu_real_e2e_idempotent"
		realToolUsePayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_e2e_idempotent","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
		realToolResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_e2e_idempotent","content":"A"}]}}`
		toolUseEvents := []conversation.MessageEvent{
			{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realToolUsePayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
		}
		if err := cs.AppendMessages(ctx, convKey, winID, "AskUserQuestion\n", toolUseEvents, 500); err != nil {
			t.Fatalf("AppendMessages (tool_use): %v", err)
		}

		// Inject tool_result asynchronously so the handler's poll succeeds.
		go func() {
			time.Sleep(100 * time.Millisecond)
			toolResultEvents := []conversation.MessageEvent{
				{Role: "tool_result", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realToolResultPayload, RenderedText: "RESULT: A\n", Ts: time.Now().UTC()},
			}
			_ = cs.AppendMessages(ctx, convKey, winID, "RESULT: A\n", toolResultEvents, 600)
		}()

		// Now the real toolu_* is in the store; answer succeeds once the poll finds
		// the tool_result injected by the goroutine.
		e2ePostJSON(t, srv.URL+"/api/director/sessions/"+sess.ID+"/answer-question", answerBody, http.StatusNoContent)

		// After the question is answered, a retry with the same synthID must return
		// 409 Conflict (no pending unresolved AskUserQuestion).
		e2ePostJSON(t, srv.URL+"/api/director/sessions/"+sess.ID+"/answer-question", answerBody, http.StatusConflict)
	})
}

// TestDirectorWritePlanHookE2E verifies the Write→~/.claude/plans/* signal
// path: a Write hook with a plan-dir file_path synthesizes an ExitPlanMode row,
// while a Write to any other path is silently ignored.
func TestDirectorWritePlanHookE2E(t *testing.T) {
	t.Parallel()

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	stub := &stubRuntime{store: store}
	srv := httptest.NewServer(buildDirectorMuxWithConv(reg, store, cs, stub))
	t.Cleanup(srv.Close)

	// PlanDirWrite: Write to ~/.claude/plans/*.md → synthetic ExitPlanMode row.
	t.Run("PlanDirWrite", func(t *testing.T) {
		ctx := context.Background()

		sess, err := store.Create(ctx, "claude", false, "e2e-write-plan", "")
		if err != nil {
			t.Fatalf("store.Create: %v", err)
		}
		convKey := "director:" + sess.ID
		transcriptPath := fmt.Sprintf("/tmp/orcha-e2e-write-plan-%s.jsonl", sess.ID)

		if _, err := cs.GetOrCreateConversation(ctx, convKey, "e2e write plan", ""); err != nil {
			t.Fatalf("GetOrCreateConversation: %v", err)
		}
		winID := "win-e2e-write-plan-" + sess.ID
		if err := cs.RegisterCapture(ctx, winID, convKey, transcriptPath); err != nil {
			t.Fatalf("RegisterCapture: %v", err)
		}
		if err := store.UpdateTmuxWindow(ctx, sess.ID, winID); err != nil {
			t.Fatalf("UpdateTmuxWindow: %v", err)
		}

		// Fire hook with Write to ~/.claude/plans/foo.md.
		planContent := "# My plan\n\nDo things."
		hookBody := fmt.Sprintf(
			`{"session_id":%q,"transcript_path":%q,"cwd":"/tmp","tool_name":"Write","tool_input":{"file_path":"~/.claude/plans/foo.md","content":%q}}`,
			sess.ID, transcriptPath, planContent,
		)
		e2ePostJSON(t, srv.URL+"/api/director/hook/pretooluse", hookBody, http.StatusOK)

		// Poll /messages until a tool_call row appears with name ExitPlanMode.
		var synthID string
		var gotPlan string
		for i := range 40 {
			msgs := e2eFetchMessages(t, srv.URL, sess.ID)
			for _, m := range msgs {
				if m.Type != "tool_call" {
					continue
				}
				var env struct {
					Message struct {
						Content []struct {
							Type  string          `json:"type"`
							ID    string          `json:"id"`
							Name  string          `json:"name"`
							Input json.RawMessage `json:"input"`
						} `json:"content"`
					} `json:"message"`
				}
				if err := json.Unmarshal(m.Payload, &env); err != nil {
					continue
				}
				for _, b := range env.Message.Content {
					if b.Type == "tool_use" && b.Name == "ExitPlanMode" {
						synthID = b.ID
						var inp struct {
							Plan string `json:"plan"`
						}
						_ = json.Unmarshal(b.Input, &inp)
						gotPlan = inp.Plan
					}
				}
			}
			if synthID != "" {
				break
			}
			if i < 39 {
				time.Sleep(50 * time.Millisecond)
			}
		}

		if synthID == "" {
			t.Fatal("timed out: no ExitPlanMode synthetic row found after Write hook")
		}
		// A plan-file Write synthesizes a non-actionable DRAFT row
		// (orcha-draft-* prefix), distinct from the real ExitPlanMode hook's
		// actionable orcha-synth-* rows: it renders as plan content but must
		// never be treated as a pending plan awaiting approval.
		if !strings.HasPrefix(synthID, "orcha-draft-") {
			t.Errorf("synth id = %q, want orcha-draft-* prefix", synthID)
		}
		if gotPlan != planContent {
			t.Errorf("synthetic ExitPlanMode input.plan = %q, want %q", gotPlan, planContent)
		}
	})

	// NonPlanWrite: Write to /tmp/foo.txt → ignored (no row synthesized).
	t.Run("NonPlanWrite", func(t *testing.T) {
		ctx := context.Background()

		sess, err := store.Create(ctx, "claude", false, "e2e-write-other", "")
		if err != nil {
			t.Fatalf("store.Create: %v", err)
		}
		convKey := "director:" + sess.ID
		transcriptPath := fmt.Sprintf("/tmp/orcha-e2e-write-other-%s.jsonl", sess.ID)

		if _, err := cs.GetOrCreateConversation(ctx, convKey, "e2e write other", ""); err != nil {
			t.Fatalf("GetOrCreateConversation: %v", err)
		}
		if err := cs.RegisterCapture(ctx, "win-e2e-write-other-"+sess.ID, convKey, transcriptPath); err != nil {
			t.Fatalf("RegisterCapture: %v", err)
		}

		hookBody := fmt.Sprintf(
			`{"session_id":%q,"transcript_path":%q,"cwd":"/tmp","tool_name":"Write","tool_input":{"file_path":"/tmp/not-a-plan.txt","content":"hello"}}`,
			sess.ID, transcriptPath,
		)
		e2ePostJSON(t, srv.URL+"/api/director/hook/pretooluse", hookBody, http.StatusOK)

		// No tool_call row should appear.
		time.Sleep(100 * time.Millisecond)
		msgs := e2eFetchMessages(t, srv.URL, sess.ID)
		for _, m := range msgs {
			if m.Type == "tool_call" {
				t.Errorf("unexpected tool_call row synthesized for non-plan Write: %+v", m)
			}
		}
	})

	// WritePlanDedup: real Write JSONL does not overwrite the synthetic ExitPlanMode row.
	t.Run("WritePlanDedup", func(t *testing.T) {
		ctx := context.Background()

		sess, err := store.Create(ctx, "claude", false, "e2e-write-dedup", "")
		if err != nil {
			t.Fatalf("store.Create: %v", err)
		}
		convKey := "director:" + sess.ID
		transcriptPath := fmt.Sprintf("/tmp/orcha-e2e-write-dedup-%s.jsonl", sess.ID)

		if _, err := cs.GetOrCreateConversation(ctx, convKey, "e2e write dedup", ""); err != nil {
			t.Fatalf("GetOrCreateConversation: %v", err)
		}
		winID := "win-e2e-write-dedup-" + sess.ID
		if err := cs.RegisterCapture(ctx, winID, convKey, transcriptPath); err != nil {
			t.Fatalf("RegisterCapture: %v", err)
		}
		if err := store.UpdateTmuxWindow(ctx, sess.ID, winID); err != nil {
			t.Fatalf("UpdateTmuxWindow: %v", err)
		}

		// Fire Write hook — synthesizes ExitPlanMode row.
		planContent := "# Dedup plan"
		hookBody := fmt.Sprintf(
			`{"session_id":%q,"transcript_path":%q,"cwd":"/tmp","tool_name":"Write","tool_input":{"file_path":"~/.claude/plans/dedup.md","content":%q}}`,
			sess.ID, transcriptPath, planContent,
		)
		e2ePostJSON(t, srv.URL+"/api/director/hook/pretooluse", hookBody, http.StatusOK)

		// Wait for synthetic row.
		var synthID string
		for i := range 40 {
			msgs := e2eFetchMessages(t, srv.URL, sess.ID)
			for _, m := range msgs {
				if m.Type == "tool_call" {
					synthID = e2eExtractToolCallID(t, m.Payload)
				}
			}
			if synthID != "" {
				break
			}
			if i < 39 {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if synthID == "" {
			t.Fatal("no synthetic ExitPlanMode row appeared")
		}

		// Ingest the real Write tool_use (different tool name, different id).
		const realWriteID = "toolu_write_real_dedup"
		realWritePayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_write_real_dedup","name":"Write","input":{"file_path":"~/.claude/plans/dedup.md","content":"# Dedup plan"}}]}}`
		events := []conversation.MessageEvent{
			{Role: "tool_call", ToolName: "Write", ToolCallID: realWriteID, PayloadJSON: realWritePayload, RenderedText: "Write", Ts: time.Now().UTC()},
		}
		if err := cs.AppendMessages(ctx, convKey, winID, "Write\n", events, 500); err != nil {
			t.Fatalf("AppendMessages (real Write ingest): %v", err)
		}

		// After ingest: synthetic ExitPlanMode row must still be present AND
		// the real Write row must also appear (both coexist).
		msgs := e2eFetchMessages(t, srv.URL, sess.ID)
		var exitPlanRows, writeRows int
		for _, m := range msgs {
			if m.Type != "tool_call" {
				continue
			}
			var env struct {
				Message struct {
					Content []struct {
						Type string `json:"type"`
						Name string `json:"name"`
					} `json:"content"`
				} `json:"message"`
			}
			if err := json.Unmarshal(m.Payload, &env); err != nil {
				continue
			}
			for _, b := range env.Message.Content {
				switch b.Name {
				case "ExitPlanMode":
					exitPlanRows++
				case "Write":
					writeRows++
				}
			}
		}
		if exitPlanRows != 1 {
			t.Errorf("want 1 ExitPlanMode tool_call row after real Write ingest, got %d", exitPlanRows)
		}
		if writeRows != 1 {
			t.Errorf("want 1 Write tool_call row after real Write ingest, got %d", writeRows)
		}
	})
}

// e2ePostJSON posts body as application/json and asserts the response status.
func e2ePostJSON(t *testing.T, url, body string, wantStatus int) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body)) //nolint:noctx
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s: status = %d, want %d; body=%s", url, resp.StatusCode, wantStatus, b)
	}
}

// e2eFetchMessages GETs /api/director/sessions/<id>/messages and returns parsed rows.
func e2eFetchMessages(t *testing.T, baseURL, sessID string) []directorMessageJSON {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/director/sessions/" + sessID + "/messages")
	if err != nil {
		t.Fatalf("GET /messages: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET /messages: status = %d; body=%s", resp.StatusCode, b)
	}
	var out struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("GET /messages: decode: %v", err)
	}
	return out.Messages
}

// e2eExtractToolCallID pulls the tool_use id from a tool_call payload.
// Supports both the synthetic envelope and the real JSONL assistant message format.
func e2eExtractToolCallID(t *testing.T, payload json.RawMessage) string {
	t.Helper()
	var env struct {
		Message struct {
			Content []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		t.Fatalf("extractToolCallID: unmarshal: %v", err)
	}
	for _, b := range env.Message.Content {
		if b.Type == "tool_use" && b.ID != "" {
			return b.ID
		}
	}
	t.Fatalf("extractToolCallID: no tool_use block found in payload: %s", payload)
	return ""
}
