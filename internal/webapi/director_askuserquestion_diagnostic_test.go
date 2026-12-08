// Handler-level tests for the AskUserQuestion diagnostic field on
// GET /api/director/sessions/{id} (bd orcha-epuw7a). When the pane shows an
// active AskUserQuestion form, the generic pendingPrompt must be absent, and
// a diagnostic explaining why must be present only when no structured
// PreToolUse row has landed for the session.

package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"orcha/internal/conversation"
)

// seedPendingAskUserQuestionRow inserts a synthetic unresolved AskUserQuestion
// tool_call row for convKey, mirroring what directorPreToolUseHookHandler
// writes when the managed hook fires successfully.
func seedPendingAskUserQuestionRow(t *testing.T, convStore *conversation.Store, convKey string) {
	t.Helper()
	ctx := context.Background()
	if _, err := convStore.GetOrCreateConversation(ctx, convKey, "Director", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	payload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-aabbccdd","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := convStore.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{
		{
			Role:         "tool_call",
			ToolName:     "AskUserQuestion",
			ToolCallID:   "orcha-synth-aabbccdd",
			PayloadJSON:  payload,
			RenderedText: "AskUserQuestion",
			Ts:           time.Now().UTC(),
		},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}
}

// TestDirectorGetSession_AskUserQuestionDiagnostic_HookMissing verifies the
// degraded path end to end: the pane shows an active AskUserQuestion form but
// no structured PreToolUse row exists for the session, so
// GET /api/director/sessions/{id} must omit pendingPrompt, include the
// diagnostic, and report windowStatus "attention".
func TestDirectorGetSession_AskUserQuestionDiagnostic_HookMissing(t *testing.T) {
	registry := defaultTestRegistry(t)
	store := openDirectorTestStore(t)
	convStore := openTestConvStore(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@auq-diag")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	rt := newStubRuntime(store)
	// The pane classifies as ask_user_question: the runtime must not surface
	// a generic pendingPrompt for it, and DetectAskUserQuestionForm reports
	// the form is active — mirroring what Runtime does in production.
	rt.pendingPrompt = nil
	rt.askUserQuestionFormActive = true

	mux := buildDirectorMuxWithConv(registry, store, convStore, rt)
	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var out directorSessionJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rec.Body.String())
	}
	if out.PendingPrompt != nil {
		t.Errorf("PendingPrompt = %+v, want nil", out.PendingPrompt)
	}
	if out.AskUserQuestionDiagnostic == "" {
		t.Error("AskUserQuestionDiagnostic is empty, want the degraded-hook message")
	}
	if out.WindowStatus != "attention" {
		t.Errorf("WindowStatus = %q, want %q", out.WindowStatus, "attention")
	}
}

// TestDirectorGetSession_AskUserQuestionDiagnostic_HookDeliveredRowSuppressesDiagnostic
// verifies no regression to the working path: when the structured row IS
// present, the diagnostic must be absent (the dashboard renders the dedicated
// AUQ widget instead), even though the generic pendingPrompt is still absent.
func TestDirectorGetSession_AskUserQuestionDiagnostic_HookDeliveredRowSuppressesDiagnostic(t *testing.T) {
	registry := defaultTestRegistry(t)
	store := openDirectorTestStore(t)
	convStore := openTestConvStore(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@auq-diag-ok")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	seedPendingAskUserQuestionRow(t, convStore, "director:"+sess.ID)

	rt := newStubRuntime(store)
	rt.pendingPrompt = nil
	rt.askUserQuestionFormActive = true

	mux := buildDirectorMuxWithConv(registry, store, convStore, rt)
	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var out directorSessionJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rec.Body.String())
	}
	if out.PendingPrompt != nil {
		t.Errorf("PendingPrompt = %+v, want nil", out.PendingPrompt)
	}
	if out.AskUserQuestionDiagnostic != "" {
		t.Errorf("AskUserQuestionDiagnostic = %q, want empty when the structured row is present", out.AskUserQuestionDiagnostic)
	}
	if out.WindowStatus != "attention" {
		t.Errorf("WindowStatus = %q, want %q", out.WindowStatus, "attention")
	}
}

// TestDirectorGetSession_NoAskUserQuestionForm_NoDiagnostic verifies the
// diagnostic is never emitted when the pane is not showing an AskUserQuestion
// form at all (guards against over-broad diagnostic surfacing).
func TestDirectorGetSession_NoAskUserQuestionForm_NoDiagnostic(t *testing.T) {
	registry := defaultTestRegistry(t)
	store := openDirectorTestStore(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@no-auq")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	rt := newStubRuntime(store)
	rt.askUserQuestionFormActive = false

	mux := buildDirectorMux(registry, store, rt)
	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var out directorSessionJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rec.Body.String())
	}
	if out.AskUserQuestionDiagnostic != "" {
		t.Errorf("AskUserQuestionDiagnostic = %q, want empty when no AskUserQuestion form is visible", out.AskUserQuestionDiagnostic)
	}
}

type codexStubRuntime struct{ *stubRuntime }

func (codexStubRuntime) IsCodexSession(context.Context, string) bool { return true }

func TestDirectorGetSession_CodexQuestionDiagnostic(t *testing.T) {
	store := openDirectorTestStore(t)
	sess, err := store.Create(context.Background(), "codex-director", true, "test", "@codex-diag")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	stub := newStubRuntime(store)
	stub.askUserQuestionFormActive = true
	mux := buildDirectorMuxWithConv(defaultTestRegistry(t), store, openTestConvStore(t), codexStubRuntime{stub})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID, nil))
	var out directorSessionJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rec.Body.String())
	}
	if out.PendingPrompt != nil || out.AskUserQuestionDiagnostic != codexQuestionDiagnosticMessage {
		t.Errorf("prompt=%+v diagnostic=%q", out.PendingPrompt, out.AskUserQuestionDiagnostic)
	}
}
