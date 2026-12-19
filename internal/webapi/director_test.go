package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/llm"
	"orcha/internal/tuipending"
)

// stubRuntime is a test DirectorRuntime that delegates Close/EndSession to the store.
type stubRuntime struct {
	store                        *directorsess.Store
	spawnErr                     error
	sendErr                      error
	respondErr                   error
	answerPlanErr                error
	lastPlanDecision             string
	lastPlanToolUseID            string
	retryPostApprovalErr         error
	retryPostApprovalCalled      bool
	answerErr                    error
	answerPromptErr              error
	lastAnswerPromptKey          string
	lastAnswerPromptID           string
	closeErr                     error
	endSessionErr                error
	spawnCalled                  bool
	endSessionCalled             bool
	lastAnswers                  []directorsess.AnswerEntry
	pendingPrompt                *tuipending.PendingPrompt
	pendingPromptErr             error
	askUserQuestionFormActive    bool
	askUserQuestionFormErr       error
	pendingAskUserQuestionActive bool
	pendingAskUserQuestionErr    error
	lastInitialPrompt            string
	sendCalled                   bool
	reconcileAttentionFunc       func(ctx context.Context, sessionID string) error
	reconcileAttentionCalled     bool
	setPlanModeErr               error
	setPlanModeCalled            bool
	lastSetPlanModeEnabled       bool
}

func (s *stubRuntime) Spawn(_ context.Context, _ directorsess.Session, initialPrompt string, _ bool) error {
	s.spawnCalled = true
	s.lastInitialPrompt = initialPrompt
	return s.spawnErr
}

func (s *stubRuntime) SendPrompt(_ context.Context, _, _ string, _ bool) error {
	s.sendCalled = true
	return s.sendErr
}

func (s *stubRuntime) SetPlanMode(_ context.Context, _ string, enabled bool) error {
	s.setPlanModeCalled = true
	s.lastSetPlanModeEnabled = enabled
	return s.setPlanModeErr
}

func (s *stubRuntime) RespondPermission(_ context.Context, _, _, _ string) error {
	return s.respondErr
}

func (s *stubRuntime) AnswerPlan(_ context.Context, _, decision, toolUseID string) error {
	s.lastPlanDecision = decision
	s.lastPlanToolUseID = toolUseID
	return s.answerPlanErr
}

func (s *stubRuntime) RetryPostApproval(_ context.Context, _ string) error {
	s.retryPostApprovalCalled = true
	return s.retryPostApprovalErr
}

func (s *stubRuntime) AnswerQuestion(_ context.Context, _ string, _ []directorsess.QuestionSpec, answers []directorsess.AnswerEntry) error {
	s.lastAnswers = answers
	return s.answerErr
}

func (s *stubRuntime) DetectPendingPrompt(_ context.Context, _ string) (*tuipending.PendingPrompt, error) {
	return s.pendingPrompt, s.pendingPromptErr
}

func (s *stubRuntime) DetectAskUserQuestionForm(_ context.Context, _ string) (bool, error) {
	return s.askUserQuestionFormActive, s.askUserQuestionFormErr
}

func (s *stubRuntime) DetectPendingAskUserQuestion(_ context.Context, _ string) (bool, error) {
	return s.pendingAskUserQuestionActive, s.pendingAskUserQuestionErr
}

func (s *stubRuntime) AnswerPrompt(_ context.Context, _, key, promptID string) error {
	s.lastAnswerPromptKey = key
	s.lastAnswerPromptID = promptID
	return s.answerPromptErr
}

// ReconcileAttention defaults to a no-op (nil error, no store mutation) so
// tests that don't care about self-healing see unchanged behaviour; set
// reconcileAttentionFunc to simulate the real Runtime's clear/no-op decision.
func (s *stubRuntime) ReconcileAttention(ctx context.Context, sessionID string) error {
	s.reconcileAttentionCalled = true
	if s.reconcileAttentionFunc != nil {
		return s.reconcileAttentionFunc(ctx, sessionID)
	}
	return nil
}

func (s *stubRuntime) Interrupt(_ context.Context, _ string) error { return nil }

func (s *stubRuntime) Close(ctx context.Context, id string) error {
	if s.closeErr != nil {
		return s.closeErr
	}
	if s.store != nil {
		return s.store.Close(ctx, id)
	}
	return nil
}

func (s *stubRuntime) EndSession(ctx context.Context, id string) error {
	s.endSessionCalled = true
	if s.endSessionErr != nil {
		return s.endSessionErr
	}
	if s.store != nil {
		return s.store.Close(ctx, id)
	}
	return nil
}

func openDirectorTestStore(t *testing.T) *directorsess.Store {
	t.Helper()
	store, err := directorsess.Open(t.TempDir())
	if err != nil {
		t.Fatalf("directorsess.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Shutdown() })
	return store
}

func defaultTestRegistry(t *testing.T) *agentcfg.Registry {
	t.Helper()
	agents := agentcfg.MergeWithDefaults(nil)
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

func buildDirectorMux(registry *agentcfg.Registry, store *directorsess.Store, rt DirectorRuntime) *http.ServeMux {
	mux := http.NewServeMux()
	DirectorHandlers(mux, registry, store, nil, rt, nil, nil, nil, "", BuildInfo{})
	return mux
}

func buildDirectorMuxWithProjectDir(registry *agentcfg.Registry, store *directorsess.Store, rt DirectorRuntime, projectDir string) *http.ServeMux {
	mux := http.NewServeMux()
	DirectorHandlers(mux, registry, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})
	return mux
}

func buildDirectorMuxWithConv(registry *agentcfg.Registry, store *directorsess.Store, convStore *conversation.Store, rt DirectorRuntime) *http.ServeMux {
	mux := http.NewServeMux()
	DirectorHandlers(mux, registry, store, convStore, rt, nil, nil, nil, "", BuildInfo{})
	return mux
}

func openTestConvStore(t *testing.T) *conversation.Store {
	t.Helper()
	cs, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("conversation.Open: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// newStubRuntime creates a stubRuntime wired to store so Close works correctly.
func newStubRuntime(store *directorsess.Store) *stubRuntime {
	return &stubRuntime{store: store}
}

// TestDirectorConfigs_ListsDefaultAgents verifies GET /api/director/configs
// returns at least claude, codex, claude-director, and codex-director.
func TestDirectorConfigs_ListsDefaultAgents(t *testing.T) {
	t.Parallel()
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, openDirectorTestStore(t), &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var configs []configJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &configs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	byName := make(map[string]configJSON)
	for _, c := range configs {
		byName[c.Name] = c
	}

	for _, name := range []string{"claude", "codex", "claude-director", "codex-director"} {
		c, ok := byName[name]
		if !ok {
			t.Errorf("missing agent %q in configs", name)
			continue
		}
		if c.Runtime == "" {
			t.Errorf("agent %q has empty runtime", name)
		}
		if c.Model == "" {
			t.Errorf("agent %q has empty model", name)
		}
	}
}

// TestDirectorConfigs_FieldsPresent verifies each config entry has name/runtime/model/effort.
func TestDirectorConfigs_FieldsPresent(t *testing.T) {
	t.Parallel()
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, openDirectorTestStore(t), &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	var configs []configJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &configs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	for _, c := range configs {
		if c.Name == "" {
			t.Errorf("config entry has empty name: %+v", c)
		}
		if c.Runtime == "" {
			t.Errorf("config %q has empty runtime", c.Name)
		}
	}
}

// TestDirectorCreateGetList_RoundTrip verifies POST + GET + list round-trip.
func TestDirectorCreateGetList_RoundTrip(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello","label":"my-label"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("POST sessions status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}

	var created directorSessionJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.ID == "" {
		t.Fatal("created.ID is empty")
	}
	if created.AgentName != "claude" {
		t.Errorf("agentName = %q, want claude", created.AgentName)
	}
	if created.Label != "my-label" {
		t.Errorf("label = %q, want my-label", created.Label)
	}

	// GET by id.
	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+created.ID, nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("GET session status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}

	// GET list.
	req3 := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr3 := httptest.NewRecorder()
	mux.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusOK {
		t.Fatalf("GET sessions status = %d, want 200; body=%s", rr3.Code, rr3.Body.String())
	}
	var listResp map[string]json.RawMessage
	if err := json.Unmarshal(rr3.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if _, ok := listResp["sessions"]; !ok {
		t.Error("list response missing 'sessions' key")
	}
}

// TestDirectorCreate_UnknownAgent returns 400 for unknown agent_name.
func TestDirectorCreate_UnknownAgent(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"agent_name":"nonexistent","plan_mode":false,"prompt":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorCreate_OpencodeAgentRejected verifies a handcrafted session-create
// request naming an OpenCode agent returns a clear 4xx (not a 500 from the
// downstream ErrRuntimeUnsupported spawn guard), and creates no session state,
// no tmux window (Spawn is never called), and no upload residue: a real
// staged attachment submitted alongside the rejected request is left exactly
// where it was staged, and no per-session upload directory is created.
func TestDirectorCreate_OpencodeAgentRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	customs := []agentcfg.Agent{
		{Name: "opencode-glm", Family: agentcfg.FamilyOpencode, Model: "llamacoder/glm", ReviewerName: "claude"},
	}
	merged := agentcfg.MergeWithDefaults(customs)
	reg, err := agentcfg.NewRegistry(merged, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	rt := &stubRuntime{store: store}
	mux := buildDirectorMuxWithProjectDir(reg, store, rt, projectDir)

	attachmentID, storedName, err := directorsess.SaveStagingUpload(projectDir, tinyPNG, "image/png", "evidence.png")
	if err != nil {
		t.Fatalf("SaveStagingUpload: %v", err)
	}
	stagedPath, err := directorsess.ResolveStagingUpload(projectDir, attachmentID)
	if err != nil {
		t.Fatalf("ResolveStagingUpload before request: %v", err)
	}

	body := fmt.Sprintf(`{"agent_name":"opencode-glm","plan_mode":false,"prompt":"hi","attachments":[%q]}`, attachmentID)
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 || rr.Code >= 500 {
		t.Fatalf("status = %d, want a 4xx; body=%s", rr.Code, rr.Body.String())
	}
	if rt.spawnCalled {
		t.Error("Spawn was called for a rejected opencode agent; expected rejection before any tmux window spawn")
	}

	sessions, err := store.List(context.Background(), true)
	if err != nil {
		t.Fatalf("store.List: %v", err)
	}
	if len(sessions) != 0 {
		t.Errorf("session state created for rejected opencode agent: %+v", sessions)
	}

	// The staged file must still be exactly where it was staged — the
	// rejection must fire before MoveStagedUpload ever runs.
	if _, err := os.Stat(stagedPath); err != nil {
		t.Errorf("staged upload no longer present at %s: %v", stagedPath, err)
	}
	if resolved, err := directorsess.ResolveStagingUpload(projectDir, attachmentID); err != nil || filepath.Base(resolved) != storedName {
		t.Errorf("staged upload no longer resolvable after rejected request: resolved=%q err=%v", resolved, err)
	}

	// No per-session upload directory may exist: only the staging
	// pseudo-session directory is present under director_uploads.
	uploadsRoot := filepath.Join(projectDir, ".orcha", "director_uploads")
	entries, err := os.ReadDir(uploadsRoot)
	if err != nil {
		t.Fatalf("ReadDir uploadsRoot: %v", err)
	}
	for _, e := range entries {
		if e.Name() != "_staging" {
			t.Errorf("unexpected session upload directory created for rejected request: %s", e.Name())
		}
	}
}

// TestDirectorCreate_EmptyPrompt returns 400 for empty/whitespace prompt.
func TestDirectorCreate_EmptyPrompt(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	for _, prompt := range []string{"", "   "} {
		body := fmt.Sprintf(`{"agent_name":"claude","plan_mode":false,"prompt":%q}`, prompt)
		req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("prompt=%q: status = %d, want 400; body=%s", prompt, rr.Code, rr.Body.String())
		}
	}
}

// TestDirectorGetSession_NotFound returns 404 for unknown session id.
func TestDirectorGetSession_NotFound(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/d-xxxx", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorApprove_InvalidDecision returns 400 for invalid decision value.
func TestDirectorApprove_InvalidDecision(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	// Create a session first.
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"request_id":"req-1","decision":"maybe"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorApprove_NoPendingPermission returns 409 when no pending request.
func TestDirectorApprove_NoPendingPermission(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{respondErr: directorsess.ErrNoPendingPermission}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"request_id":"req-1","decision":"allow"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorSetPlanMode_Success returns 204 and forwards the enabled flag
// to the runtime.
func TestDirectorSetPlanMode_Success(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"enabled":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/plan-mode", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.setPlanModeCalled {
		t.Error("SetPlanMode was not called")
	}
	if !rt.lastSetPlanModeEnabled {
		t.Error("SetPlanMode called with enabled=false, want true")
	}
}

// TestDirectorSetPlanMode_SessionNotFound returns 404 for an unknown session id.
func TestDirectorSetPlanMode_SessionNotFound(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"enabled":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/does-not-exist/plan-mode", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorSetPlanMode_MalformedBody returns 400 on invalid JSON.
func TestDirectorSetPlanMode_MalformedBody(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/plan-mode", strings.NewReader("not json"))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorSetPlanMode_PaneBusy returns 409 when the runtime reports the
// pane is showing an interactive form or prompt.
func TestDirectorSetPlanMode_PaneBusy(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	rt := &stubRuntime{setPlanModeErr: directorsess.ErrPaneBusy}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"enabled":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/plan-mode", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorDelete_HidesFromList verifies DELETE causes session to vanish from default list.
func TestDirectorDelete_HidesFromList(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	mux := buildDirectorMux(reg, store, rt)

	// Create via POST.
	body := `{"agent_name":"claude","plan_mode":false,"prompt":"start"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var created directorSessionJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// DELETE.
	req2 := httptest.NewRequest(http.MethodDelete, "/api/director/sessions/"+created.ID, nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusNoContent {
		t.Fatalf("delete: status=%d body=%s", rr2.Code, rr2.Body.String())
	}

	// List should not include the deleted session.
	req3 := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr3 := httptest.NewRecorder()
	mux.ServeHTTP(rr3, req3)
	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr3.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	for _, s := range resp.Sessions {
		if s.ID == created.ID {
			t.Errorf("deleted session %q still appears in list", created.ID)
		}
	}
}

// TestDirectorMessages_SinceFilter verifies since= param filters by seq.
func TestDirectorMessages_SinceFilter(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	// Append two messages.
	for i := range 3 {
		payload := json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))
		if _, err := store.AppendMessage(context.Background(), sess.ID, "assistant", payload); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}

	// since=1 should return messages with seq > 1, i.e. seq 2 and 3.
	url := "/api/director/sessions/" + sess.ID + "/messages?since=1"
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Messages  []directorMessageJSON `json:"messages"`
		NextSince int64                 `json:"next_since"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Messages) != 2 {
		t.Errorf("len(messages) = %d, want 2", len(resp.Messages))
	}
	for _, m := range resp.Messages {
		if m.Seq <= 1 {
			t.Errorf("message with seq=%d returned but since=1", m.Seq)
		}
	}
	if resp.NextSince != 3 {
		t.Errorf("next_since = %d, want 3", resp.NextSince)
	}
}

// TestDirectorMessages_EmptyNextSince verifies next_since equals since when no messages returned.
func TestDirectorMessages_EmptyNextSince(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	url := "/api/director/sessions/" + sess.ID + "/messages?since=5"
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	var resp struct {
		Messages  []directorMessageJSON `json:"messages"`
		NextSince int64                 `json:"next_since"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.NextSince != 5 {
		t.Errorf("next_since = %d, want 5 (since param) when no messages", resp.NextSince)
	}
}

// TestDirectorMessages_TotalCount verifies that total_count equals the full timeline length
// regardless of the since filter, so the viewer polling loop never quiesces prematurely.
func TestDirectorMessages_TotalCount(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	for i := range 4 {
		payload := json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))
		if _, err := store.AppendMessage(context.Background(), sess.ID, "assistant", payload); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}

	// With since=2, only 2 messages are returned in the page, but total_count must be 4.
	url := "/api/director/sessions/" + sess.ID + "/messages?since=2"
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Messages   []directorMessageJSON `json:"messages"`
		NextSince  int64                 `json:"next_since"`
		TotalCount int64                 `json:"total_count"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Messages) != 2 {
		t.Errorf("len(messages) = %d, want 2", len(resp.Messages))
	}
	if resp.TotalCount != 4 {
		t.Errorf("total_count = %d, want 4 (full timeline, not filtered page)", resp.TotalCount)
	}
}

// TestDirectorHandlers_SkipRegistrationWhenNil verifies DirectorHandlers is a no-op with nil deps.
func TestDirectorHandlers_SkipRegistrationWhenNil(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	DirectorHandlers(mux, nil, nil, nil, nil, nil, nil, nil, "", BuildInfo{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Errorf("expected 404 when no deps registered, got %d", rr.Code)
	}
}

func TestDirectorCreate_SpawnErrorClosesSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"unexpected", errors.New("spawn failed"), http.StatusInternalServerError},
		{"workspace trust", fmt.Errorf("%w. Confirm trust, then retry", directorsess.ErrClaudeWorkspaceTrustRequired), http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openDirectorTestStore(t)
			reg := defaultTestRegistry(t)
			rt := &stubRuntime{store: store, spawnErr: tc.err}
			mux := buildDirectorMux(reg, store, rt)

			body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
			req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)

			if rr.Code != tc.status || !strings.Contains(rr.Body.String(), tc.err.Error()) {
				t.Fatalf("status = %d, body = %s, want %d with %q", rr.Code, rr.Body.String(), tc.status, tc.err)
			}
			sessions, err := store.List(context.Background(), false)
			if err != nil {
				t.Fatalf("store.List: %v", err)
			}
			if len(sessions) != 0 {
				t.Errorf("expected 0 active sessions after spawn error, got %d", len(sessions))
			}
		})
	}
}

// TestDirectorCreate_MalformedUserEmailRejected verifies 400 when user_email is not a valid address.
func TestDirectorCreate_MalformedUserEmailRejected(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello","user_email":"not-an-email"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorCreate_ValidUserEmailThreadedToSpawn verifies that a valid user_email
// is set on the session that reaches Spawn.
func TestDirectorCreate_ValidUserEmailThreadedToSpawn(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	var spawnedSession directorsess.Session
	rt := &capturingRuntime{store: store, onSpawn: func(s directorsess.Session) { spawnedSession = s }}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"go","user_email":"alice@example.com"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if spawnedSession.UserEmail != "alice@example.com" {
		t.Fatalf("UserEmail = %q, want alice@example.com", spawnedSession.UserEmail)
	}
}

// capturingRuntime is a stubRuntime variant that captures the session (and,
// via onSpawnPrompt, the initial prompt) passed to Spawn.
type capturingRuntime struct {
	store         *directorsess.Store
	onSpawn       func(directorsess.Session)
	onSpawnPrompt func(directorsess.Session, string)
	onSendPrompt  func(sessionID, text string)
}

func (c *capturingRuntime) Spawn(_ context.Context, s directorsess.Session, initialPrompt string, _ bool) error {
	if c.onSpawn != nil {
		c.onSpawn(s)
	}
	if c.onSpawnPrompt != nil {
		c.onSpawnPrompt(s, initialPrompt)
	}
	return nil
}
func (c *capturingRuntime) SendPrompt(_ context.Context, sessionID, text string, _ bool) error {
	if c.onSendPrompt != nil {
		c.onSendPrompt(sessionID, text)
	}
	return nil
}
func (c *capturingRuntime) SetPlanMode(_ context.Context, _ string, _ bool) error {
	return nil
}
func (c *capturingRuntime) RespondPermission(_ context.Context, _, _, _ string) error { return nil }
func (c *capturingRuntime) AnswerPlan(_ context.Context, _, _, _ string) error        { return nil }
func (c *capturingRuntime) RetryPostApproval(_ context.Context, _ string) error       { return nil }
func (c *capturingRuntime) AnswerQuestion(_ context.Context, _ string, _ []directorsess.QuestionSpec, _ []directorsess.AnswerEntry) error {
	return nil
}
func (c *capturingRuntime) DetectPendingPrompt(_ context.Context, _ string) (*tuipending.PendingPrompt, error) {
	return nil, nil
}
func (c *capturingRuntime) DetectAskUserQuestionForm(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (c *capturingRuntime) DetectPendingAskUserQuestion(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (c *capturingRuntime) AnswerPrompt(_ context.Context, _, _, _ string) error { return nil }
func (c *capturingRuntime) ReconcileAttention(_ context.Context, _ string) error {
	return nil
}
func (c *capturingRuntime) Interrupt(_ context.Context, _ string) error { return nil }
func (c *capturingRuntime) Close(ctx context.Context, id string) error {
	if c.store != nil {
		return c.store.Close(ctx, id)
	}
	return nil
}
func (c *capturingRuntime) EndSession(ctx context.Context, id string) error {
	if c.store != nil {
		return c.store.Close(ctx, id)
	}
	return nil
}

// TestDirectorEndSession_Success verifies POST /end returns 204 and marks session closed.
func TestDirectorEndSession_Success(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	mux := buildDirectorMux(reg, store, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/end", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.endSessionCalled {
		t.Error("EndSession not called on runtime")
	}
}

// TestDirectorEndSession_NotFound returns 404 for unknown session.
func TestDirectorEndSession_NotFound(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/d-notexist/end", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorEndSession_Idempotent verifies that ending an already-closed session returns 204.
func TestDirectorEndSession_Idempotent(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	mux := buildDirectorMux(reg, store, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	// End once.
	req1 := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/end", nil)
	rr1 := httptest.NewRecorder()
	mux.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusNoContent {
		t.Fatalf("first end: status = %d, want 204; body=%s", rr1.Code, rr1.Body.String())
	}

	// End again — stubRuntime.EndSession calls store.Close which is idempotent
	// (UPDATE returns 1 row even if status is already closed). Expect 204.
	req2 := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/end", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusNoContent {
		t.Fatalf("second end: status = %d, want 204; body=%s", rr2.Code, rr2.Body.String())
	}
}

// TestDirectorMessages_UserStreamJSONShape verifies that a user message stored in
// stream-json envelope shape is returned correctly by the messages endpoint.
// This is the shape runtime.go writes after orcha-4ted: the payload field must
// contain a stream-json user event so the InlineConversationViewer can render it.
func TestDirectorMessages_UserStreamJSONShape(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	// Simulate the stream-json payload that runtime.Spawn / runtime.SendPrompt now writes.
	const promptText = "hello director"
	streamPayload := json.RawMessage(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + promptText + `"}]}}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "user", streamPayload); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	url := "/api/director/sessions/" + sess.ID + "/messages?since=0"
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Messages []struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Messages) != 1 {
		t.Fatalf("len(messages) = %d, want 1", len(resp.Messages))
	}
	msg := resp.Messages[0]
	if msg.Type != "user" {
		t.Errorf("message type = %q, want user", msg.Type)
	}

	// Verify payload has the stream-json envelope: message.content[0].text == promptText.
	var p struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if p.Type != "user" {
		t.Errorf("payload.type = %q, want user", p.Type)
	}
	if p.Message.Role != "user" {
		t.Errorf("payload.message.role = %q, want user", p.Message.Role)
	}
	if len(p.Message.Content) == 0 {
		t.Fatal("payload.message.content is empty")
	}
	if p.Message.Content[0].Type != "text" {
		t.Errorf("content[0].type = %q, want text", p.Message.Content[0].Type)
	}
	if p.Message.Content[0].Text != promptText {
		t.Errorf("content[0].text = %q, want %q", p.Message.Content[0].Text, promptText)
	}
}

// TestDirectorJSONErrorEnvelope verifies error responses use {"error":"..."} shape.
// TestDirectorConfigs_Order verifies that the handler returns built-ins first in
// the fixed order [claude-director, codex-director, claude, codex], then custom
// agents alphabetically.
func TestDirectorConfigs_Order(t *testing.T) {
	t.Parallel()

	customs := []agentcfg.Agent{
		{Name: "claude-zzz", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
		{Name: "claude-aaa", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
	}
	merged := agentcfg.MergeWithDefaults(customs)
	reg, err := agentcfg.NewRegistry(merged, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	mux := buildDirectorMux(reg, openDirectorTestStore(t), &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var configs []configJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &configs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	want := []string{"claude-director", "codex-director", "claude", "codex", "claude-aaa", "claude-zzz"}
	got := make([]string, len(configs))
	for i, c := range configs {
		got[i] = c.Name
	}
	if len(got) != len(want) {
		t.Fatalf("config count = %d, want %d; names=%v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("configs[%d] = %q, want %q; full order=%v", i, got[i], want[i], got)
		}
	}
}

// TestDirectorConfigs_CodexDirectorFields verifies GET /api/director/configs
// exposes codex-director with the codex runtime, gpt-6.2-sol model, and medium
// effort, positioned second (right after claude-director).
func TestDirectorConfigs_CodexDirectorFields(t *testing.T) {
	t.Parallel()
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, openDirectorTestStore(t), &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var configs []configJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &configs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(configs) < 2 {
		t.Fatalf("expected at least 2 configs, got %d", len(configs))
	}
	if configs[1].Name != "codex-director" {
		t.Fatalf("configs[1].Name = %q, want %q (position 2, after claude-director)", configs[1].Name, "codex-director")
	}
	if configs[1].Runtime != "codex" {
		t.Errorf("codex-director runtime = %q, want %q", configs[1].Runtime, "codex")
	}
	if configs[1].Model != "gpt-6.2-sol" {
		t.Errorf("codex-director model = %q, want %q", configs[1].Model, "gpt-6.2-sol")
	}
	if configs[1].Effort != "medium" {
		t.Errorf("codex-director effort = %q, want %q", configs[1].Effort, "medium")
	}
}

// TestDirectorConfigs_ExcludesOpencodeAgents verifies GET /api/director/configs
// filters out every FamilyOpencode agent, including custom-named ones, while
// leaving Claude/Codex entries and their relative ordering unchanged.
// OpenCode is worker-only for this release: directorsess.Runtime.Spawn rejects
// it with ErrRuntimeUnsupported, so advertising it here would offer a
// selection that fails after session creation.
func TestDirectorConfigs_ExcludesOpencodeAgents(t *testing.T) {
	t.Parallel()

	customs := []agentcfg.Agent{
		{Name: "claude-zzz", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
		{Name: "opencode", Family: agentcfg.FamilyOpencode, Model: "llamacoder/qwen3-coder-next", ReviewerName: "claude"},
		{Name: "opencode-glm", Family: agentcfg.FamilyOpencode, Model: "llamacoder/glm", ReviewerName: "claude"},
	}
	merged := agentcfg.MergeWithDefaults(customs)
	reg, err := agentcfg.NewRegistry(merged, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	mux := buildDirectorMux(reg, openDirectorTestStore(t), &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var configs []configJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &configs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	want := []string{"claude-director", "codex-director", "claude", "codex", "claude-zzz"}
	got := make([]string, len(configs))
	for i, c := range configs {
		got[i] = c.Name
	}
	if len(got) != len(want) {
		t.Fatalf("config count = %d, want %d; names=%v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("configs[%d] = %q, want %q; full order=%v", i, got[i], want[i], got)
		}
	}
	for _, c := range configs {
		if c.Runtime == "opencode" {
			t.Errorf("unexpected opencode entry in configs: %+v", c)
		}
	}
}

// TestDirectorConfigs_ExcludesOpencodeAgents_NameBased proves the exclusion
// boundary is name-based (agentcfg.ParseFamily(a.Name)), not the stored
// Agent.Family field. NewRegistry validates the name regex but never checks
// that Family matches the name prefix, so a direct (non-MergeWithDefaults)
// registry can contain an opencode-named agent tagged FamilyClaude; it must
// still be excluded and rejected.
func TestDirectorConfigs_ExcludesOpencodeAgents_NameBased(t *testing.T) {
	t.Parallel()

	mismatched := []agentcfg.Agent{
		{Name: "opencode-glm", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
	}
	reg, err := agentcfg.NewRegistry(mismatched, "opencode-glm")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	mux := buildDirectorMux(reg, openDirectorTestStore(t), &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var configs []configJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &configs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, c := range configs {
		if c.Name == "opencode-glm" {
			t.Errorf("opencode-glm advertised despite Family=FamilyClaude on a name-mismatched registry entry: %+v", configs)
		}
	}
}

// TestDirectorCreate_OpencodeAgentRejected_NameBased is the create-handler
// counterpart of TestDirectorConfigs_ExcludesOpencodeAgents_NameBased: a
// registry entry named like an OpenCode agent but tagged FamilyClaude must
// still be rejected with a 4xx, not accepted because Agent.Family says Claude.
func TestDirectorCreate_OpencodeAgentRejected_NameBased(t *testing.T) {
	t.Parallel()

	mismatched := []agentcfg.Agent{
		{Name: "opencode-glm", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
	}
	reg, err := agentcfg.NewRegistry(mismatched, "opencode-glm")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	store := openDirectorTestStore(t)
	rt := &stubRuntime{store: store}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"agent_name":"opencode-glm","plan_mode":false,"prompt":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 || rr.Code >= 500 {
		t.Fatalf("status = %d, want a 4xx; body=%s", rr.Code, rr.Body.String())
	}
	if rt.spawnCalled {
		t.Error("Spawn was called for a name-mismatched opencode agent; expected rejection before any tmux window spawn")
	}
}

// TestDirectorConfigs_FallbackWhenNoClaudeDirector verifies the handler still
// works when claude-director is absent from the registry (custom-only deploy).
func TestDirectorConfigs_FallbackWhenNoClaudeDirector(t *testing.T) {
	t.Parallel()

	only := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "gpt-5.5", Effort: "medium"},
	}
	reg, err := agentcfg.NewRegistry(only, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	mux := buildDirectorMux(reg, openDirectorTestStore(t), &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/configs", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var configs []configJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &configs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(configs) != 2 {
		t.Fatalf("expected 2 configs, got %d: %v", len(configs), configs)
	}
	if configs[0].Name != "claude" {
		t.Errorf("first config = %q, want %q", configs[0].Name, "claude")
	}
}

// TestDirectorApprovePlan_InvalidDecision returns 400 for an unrecognised decision.
func TestDirectorApprovePlan_InvalidDecision(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"decision":"maybe"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorApprovePlan_SessionNotFound returns 404 for an unknown session.
func TestDirectorApprovePlan_SessionNotFound(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"decision":"approve"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/d-notexist/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorApprovePlan_NoUnresolvedPlan returns 409 when AnswerPlan reports ErrNoUnresolvedPlan.
func TestDirectorApprovePlan_NoUnresolvedPlan(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{answerPlanErr: directorsess.ErrNoUnresolvedPlan}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"decision":"approve"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorApprovePlan_StaleToolUseID returns 409 when AnswerPlan reports
// ErrStalePlanDecision (a mismatched tool_use_id or a pane not showing the
// plan dialog).
func TestDirectorApprovePlan_StaleToolUseID(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{answerPlanErr: directorsess.ErrStalePlanDecision}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"decision":"approve","tool_use_id":"toolu_stale"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if rt.lastPlanToolUseID != "toolu_stale" {
		t.Errorf("tool_use_id not forwarded to AnswerPlan: got %q", rt.lastPlanToolUseID)
	}
}

// TestDirectorApprovePlan_ForwardsToolUseID verifies that an optional
// tool_use_id in the request body is passed through to AnswerPlan alongside
// decision.
func TestDirectorApprovePlan_ForwardsToolUseID(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"decision":"approve","tool_use_id":"toolu_current"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if rt.lastPlanDecision != "approve" {
		t.Errorf("decision not forwarded: got %q", rt.lastPlanDecision)
	}
	if rt.lastPlanToolUseID != "toolu_current" {
		t.Errorf("tool_use_id not forwarded: got %q", rt.lastPlanToolUseID)
	}
}

// TestDirectorApprovePlan_Approve returns 204 for a valid approve decision.
func TestDirectorApprovePlan_Approve(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"decision":"approve"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorApprovePlan_Reject returns 204 for a valid reject decision.
func TestDirectorApprovePlan_Reject(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"decision":"reject"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorApprovePlan_ReminderNotDelivered returns a distinct non-2xx
// status, distinguishable from 204 success and from the 409 stale-plan case,
// when AnswerPlan reports the partial-success sentinel: approval recorded,
// reminder delivery unconfirmed.
func TestDirectorApprovePlan_ReminderNotDelivered(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{answerPlanErr: fmt.Errorf("wrap: %w", directorsess.ErrReminderNotDelivered)}
	mux := buildDirectorMux(reg, store, rt)

	body := `{"decision":"approve"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/approve-plan", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code == http.StatusNoContent || rr.Code == http.StatusConflict {
		t.Fatalf("status = %d, must differ from 204 success and 409 stale-plan", rr.Code)
	}
	if rr.Code < 400 {
		t.Fatalf("status = %d, want a non-2xx status", rr.Code)
	}
	var respBody struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &respBody); err != nil {
		t.Fatalf("decode body: %v; body=%s", err, rr.Body.String())
	}
	if respBody.Code != "reminder_not_delivered" {
		t.Errorf("code = %q, want %q", respBody.Code, "reminder_not_delivered")
	}
	if respBody.Error == "" {
		t.Errorf("error message empty, want a description of the condition")
	}
}

// TestDirectorRetryPostApproval_Success returns 204 and calls through to the
// runtime's RetryPostApproval when the session exists.
func TestDirectorRetryPostApproval_Success(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{}
	mux := buildDirectorMux(reg, store, rt)

	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/retry-post-approval", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.retryPostApprovalCalled {
		t.Errorf("RetryPostApproval was not called")
	}
}

// TestDirectorRetryPostApproval_AlreadyDelivered verifies that calling retry
// against a session whose reminder is already recorded still succeeds (the
// runtime's idempotency, exercised through the handler) rather than erroring.
func TestDirectorRetryPostApproval_AlreadyDelivered(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{retryPostApprovalErr: nil} // runtime idempotency already made this a no-op success
	mux := buildDirectorMux(reg, store, rt)

	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/retry-post-approval", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorRetryPostApproval_SessionNotFound returns 404 for an unknown session.
func TestDirectorRetryPostApproval_SessionNotFound(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/d-notexist/retry-post-approval", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorRetryPostApproval_NoPlanApprovalRecorded returns a 4xx (not a
// silent success) when the runtime reports there is no plan approval on
// record for the session to retry the post-approval sequence for.
func TestDirectorRetryPostApproval_NoPlanApprovalRecorded(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{retryPostApprovalErr: directorsess.ErrNoPlanApprovalRecorded}
	mux := buildDirectorMux(reg, store, rt)

	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/retry-post-approval", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 || rr.Code >= 500 {
		t.Fatalf("status = %d, want a 4xx; body=%s", rr.Code, rr.Body.String())
	}
}

func TestDirectorJSONErrorEnvelope(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/d-missing", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
	var envelope map[string]string
	if err := json.NewDecoder(bytes.NewReader(rr.Body.Bytes())).Decode(&envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if _, ok := envelope["error"]; !ok {
		t.Errorf("error response missing 'error' key; got %v", envelope)
	}
}

// --- AnswerQuestion endpoint tests ---

func TestDirectorAnswerQuestion_Success(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	mux := buildDirectorMux(reg, store, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@80")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := `{"request_id":"toolu_abc","questions":[{"multiSelect":false,"options":["Opt A","Opt B"]}],"answers":[{"selectedOptions":["Opt A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204; body: %s", rr.Code, rr.Body.String())
	}
	if len(rt.lastAnswers) == 0 {
		t.Error("AnswerQuestion not called on runtime")
	}
}

func TestDirectorAnswerQuestion_NotFound(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	body := `{"request_id":"toolu_x","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/d-nosuch/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rr.Code)
	}
}

func TestDirectorAnswerQuestion_MissingRequestID(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "@81")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := `{"request_id":"","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestDirectorAnswerQuestion_EmptyAnswers(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "@82")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := `{"request_id":"toolu_x","questions":[],"answers":[]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

// TestDirectorAnswerQuestion_MismatchedLengths returns 400 when questions and answers have different lengths.
func TestDirectorAnswerQuestion_MismatchedLengths(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "@83")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := `{"request_id":"toolu_x","questions":[{"multiSelect":false,"options":["A","B"]}],"answers":[]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

// TestDirectorMessages_ToolCallRowsIncluded verifies that tool_call rows from
// the conversation.Store are included in the director messages endpoint response.
// This is the regression test for the bug where only "assistant" rows were merged
// from convStore, causing AskUserQuestion tool_call rows to be silently dropped
// before reaching the viewer (which classifies them as kind "askuserquestion").
func TestDirectorMessages_ToolCallRowsIncluded(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	// Seed the conversation store with the director conv key.
	convKey := "director:" + sess.ID
	windowID := "win-test-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Simulate an AskUserQuestion tool_call row as the JSONL ingest pipeline would produce.
	askPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"toolu_test","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	events := []conversation.MessageEvent{
		{
			Role:         "tool_call",
			ToolName:     "AskUserQuestion",
			ToolCallID:   "toolu_test",
			PayloadJSON:  askPayload,
			RenderedText: "AskUserQuestion",
		},
	}
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", events, 100); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	found := false
	for _, m := range resp.Messages {
		if m.Type == "tool_call" {
			found = true
			break
		}
	}
	if !found {
		types := make([]string, len(resp.Messages))
		for i, m := range resp.Messages {
			types[i] = m.Type
		}
		t.Errorf("no tool_call row in messages response; got types: %v", types)
	}
}

// TestDirectorPreToolUseHook_SyntheticRow verifies that POST
// /api/director/hook/pretooluse inserts a synthetic tool_call row for
// AskUserQuestion and that GET /messages returns it.
func TestDirectorPreToolUseHook_SyntheticRow(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	windowID := "win-hook-" + sess.ID
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}

	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	// Use a realistic transcript_path for the capture logfile_path.
	transcriptPath := "/tmp/fake-hook-" + sess.ID + ".jsonl"
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// POST a PreToolUse hook payload for AskUserQuestion.
	hookBody := `{
		"session_id": "` + sess.ID + `",
		"transcript_path": "` + transcriptPath + `",
		"cwd": "/tmp",
		"tool_name": "AskUserQuestion",
		"tool_input": {"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse",
		strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	// Now fetch /messages and verify the synthetic tool_call row is present.
	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusOK {
		t.Fatalf("messages status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}

	var resp struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	var found *directorMessageJSON
	for i := range resp.Messages {
		if resp.Messages[i].Type == "tool_call" {
			found = &resp.Messages[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no tool_call row in messages; got %d messages", len(resp.Messages))
	}
}

// TestDirectorPreToolUseHook_ExitPlanModeSyntheticRow verifies that POST
// /api/director/hook/pretooluse inserts a synthetic tool_call row for
// ExitPlanMode and that GET /messages returns it before the JSONL flushes.
func TestDirectorPreToolUseHook_ExitPlanModeSyntheticRow(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	windowID := "win-epm-" + sess.ID
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}

	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	transcriptPath := "/tmp/fake-epm-" + sess.ID + ".jsonl"
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// POST a PreToolUse hook payload for ExitPlanMode.
	hookBody := `{
		"session_id": "` + sess.ID + `",
		"transcript_path": "` + transcriptPath + `",
		"cwd": "/tmp",
		"tool_name": "ExitPlanMode",
		"tool_input": {"plan":"Step 1: do the thing\nStep 2: verify"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse",
		strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	// Fetch /messages and verify the synthetic ExitPlanMode tool_call row is present.
	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusOK {
		t.Fatalf("messages status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}

	var resp struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	var found *directorMessageJSON
	for i := range resp.Messages {
		if resp.Messages[i].Type == "tool_call" {
			found = &resp.Messages[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("no tool_call row in messages after ExitPlanMode hook; got %d messages", len(resp.Messages))
	}

	// Verify the payload encodes ExitPlanMode (not some other tool_call).
	var payloadEnv struct {
		Message struct {
			Content []struct {
				Name string `json:"name"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(found.Payload, &payloadEnv); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if len(payloadEnv.Message.Content) == 0 || payloadEnv.Message.Content[0].Name != "ExitPlanMode" {
		t.Errorf("payload tool name = %v, want ExitPlanMode", payloadEnv.Message.Content)
	}

	// Fire the hook a second time with the same input — must remain idempotent.
	req3 := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse",
		strings.NewReader(hookBody))
	req3.Header.Set("Content-Type", "application/json")
	rr3 := httptest.NewRecorder()
	mux.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusOK {
		t.Fatalf("second hook status = %d, want 200", rr3.Code)
	}

	req4 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr4 := httptest.NewRecorder()
	mux.ServeHTTP(rr4, req4)
	var resp2 struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr4.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal second: %v", err)
	}
	var toolCallCount int
	for _, m := range resp2.Messages {
		if m.Type == "tool_call" {
			toolCallCount++
		}
	}
	if toolCallCount != 1 {
		t.Errorf("idempotency: expected 1 tool_call row after double hook fire, got %d", toolCallCount)
	}
}

// TestDirectorPreToolUseHook_WriteSynthesizesDraftNotSynth verifies that a
// Write hook under ~/.claude/plans/ synthesizes a row with an orcha-draft-*
// id, not orcha-synth-* — the draft/actionable separation that keeps a
// still-drafting plan from ever being treated as a pending approval.
func TestDirectorPreToolUseHook_WriteSynthesizesDraftNotSynth(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	windowID := "win-draft-" + sess.ID
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}
	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	transcriptPath := "/tmp/fake-draft-" + sess.ID + ".jsonl"
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{
		"session_id": "` + sess.ID + `",
		"transcript_path": "` + transcriptPath + `",
		"cwd": "/tmp",
		"tool_name": "Write",
		"tool_input": {"file_path": "~/.claude/plans/plan.md", "content": "Step 1: draft"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	msgs, _, err := cs.ListMessages(context.Background(), convKey, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var found *conversation.Message
	for i := range msgs {
		if msgs[i].Role == "tool_call" && msgs[i].ToolName == "ExitPlanMode" {
			found = &msgs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no ExitPlanMode tool_call row synthesized from Write hook")
	}
	var env struct {
		Message struct {
			Content []struct {
				ID string `json:"id"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(found.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if len(env.Message.Content) == 0 || !strings.HasPrefix(env.Message.Content[0].ID, "orcha-draft-") {
		t.Errorf("Write-synthesized id = %v, want orcha-draft-* prefix", env.Message.Content)
	}

	// A draft-only row must never be reported as a pending plan.
	if _, found, err := cs.FindPendingExitPlanModeID(context.Background(), convKey); err != nil {
		t.Fatalf("FindPendingExitPlanModeID: %v", err)
	} else if found {
		t.Error("a draft-only row must not be reported as a pending plan")
	}
}

// TestDirectorMessages_DraftThenFinalPlan_IncrementalPollSeesFinal is the
// regression test for the plan-staleness root cause: a draft Write mutates a
// row in place (low positional seq, never re-crossed by an incremental
// since=cursor poll), but the real ExitPlanMode event is a freshly INSERTed
// row above the cursor — so it must be visible on the next incremental poll,
// not only after a full since=0 reload.
func TestDirectorMessages_DraftThenFinalPlan_IncrementalPollSeesFinal(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	convKey := "director:" + sess.ID
	windowID := "win-stale-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-stale.jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Step 1: a draft Write synthesizes a draft row.
	draftPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-draft-stale1","name":"ExitPlanMode","input":{"plan":"draft v1"}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "orcha-draft-stale1", PayloadJSON: draftPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (draft): %v", err)
	}

	// Poll once to establish the incremental cursor a real client would hold.
	req1 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr1 := httptest.NewRecorder()
	mux.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("first poll status = %d, want 200; body=%s", rr1.Code, rr1.Body.String())
	}
	var resp1 struct {
		Messages  []directorMessageJSON `json:"messages"`
		NextSince int64                 `json:"next_since"`
	}
	if err := json.Unmarshal(rr1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal first poll: %v", err)
	}
	cursor := resp1.NextSince
	if cursor == 0 {
		t.Fatal("expected a non-zero cursor after the draft row was returned")
	}

	// Step 2: a second draft Write mutates the SAME row in place (still below
	// the cursor).
	draftPayload2 := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-draft-stale2","name":"ExitPlanMode","input":{"plan":"draft v2, more detail"}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "orcha-draft-stale2", PayloadJSON: draftPayload2, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (draft update): %v", err)
	}

	// Step 3: the real ExitPlanMode arrives via the JSONL ingest path — this
	// is a normal INSERT with a fresh row (dedup only matches orcha-synth-*,
	// not orcha-draft-*), so it lands above the cursor.
	finalPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_final_plan","name":"ExitPlanMode","input":{"plan":"FINAL plan content"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "ExitPlanMode\n", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "toolu_final_plan", PayloadJSON: finalPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}, 100); err != nil {
		t.Fatalf("AppendMessages (real final plan): %v", err)
	}

	// Step 4: an INCREMENTAL poll (since=cursor, not since=0) must see the
	// final actionable plan.
	req2 := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/director/sessions/%s/messages?since=%d", sess.ID, cursor), nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("incremental poll status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}
	var resp2 struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal incremental poll: %v", err)
	}
	foundFinal := false
	for _, m := range resp2.Messages {
		if strings.Contains(string(m.Payload), "FINAL plan content") {
			foundFinal = true
		}
	}
	if !foundFinal {
		t.Errorf("incremental poll (since=%d) did not return the final plan; got %d messages: %s",
			cursor, len(resp2.Messages), rr2.Body.String())
	}
}

// TestDirectorPreToolUseHook_NonDirectorConvKey verifies that the hook is a
// no-op when the capture's convKey does not have the "director:" prefix.
func TestDirectorPreToolUseHook_NonDirectorConvKey(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	// Register a capture with a non-director convKey.
	transcriptPath := "/tmp/non-director.jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), "orcha-some-task", "t", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), "win-nondirector", "orcha-some-task", transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{"session_id":"x","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"ExitPlanMode","tool_input":{"plan":"p"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse",
		strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}

	// No messages should have been inserted.
	msgs, total, err := cs.ListMessages(context.Background(), "orcha-some-task", 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if total != 0 {
		t.Errorf("expected 0 messages for non-director key, got %d: %v", total, msgs)
	}
}

// TestDirectorPreToolUseHook_NonAskUserQuestion verifies that the hook is a
// no-op for tool names other than AskUserQuestion or ExitPlanMode.
func TestDirectorPreToolUseHook_NonAskUserQuestion(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	convKey := "director:" + sess.ID
	transcriptPath := "/tmp/noop-" + sess.ID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "t", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), "win-noop-"+sess.ID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{"session_id":"` + sess.ID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"Bash","tool_input":{"command":"ls"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse",
		strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}

	msgs, total, _ := cs.ListMessages(context.Background(), convKey, 0, 100)
	if total != 0 {
		t.Errorf("expected 0 messages for non-AUQ tool, got %d: %v", total, msgs)
	}
}

// TestDirectorGetSession_IncludesPendingPrompt verifies that GET
// /api/director/sessions/{id} includes pendingPrompt when the runtime detects one.
func TestDirectorGetSession_IncludesPendingPrompt(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{
		store: store,
		pendingPrompt: &tuipending.PendingPrompt{
			Question: "Do you want to proceed?",
			Options: []tuipending.PromptOption{
				{Key: "1", Label: "Yes"},
				{Key: "2", Label: "No"},
			},
		},
	}
	mux := buildDirectorMux(reg, store, rt)

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	pp, ok := body["pendingPrompt"].(map[string]any)
	if !ok {
		t.Fatalf("pendingPrompt field missing or wrong type: %v", body["pendingPrompt"])
	}
	if pp["question"] != "Do you want to proceed?" {
		t.Errorf("question = %v, want %q", pp["question"], "Do you want to proceed?")
	}
	opts, _ := pp["options"].([]any)
	if len(opts) != 2 {
		t.Fatalf("len(options) = %d, want 2", len(opts))
	}
}

// TestDirectorGetSession_NoPendingPromptOmitted verifies pendingPrompt is
// absent when the runtime returns nil.
func TestDirectorGetSession_NoPendingPromptOmitted(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, &stubRuntime{store: store})

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if _, found := body["pendingPrompt"]; found {
		t.Errorf("pendingPrompt should be absent, got %v", body["pendingPrompt"])
	}
}

// TestDirectorAnswerPrompt_NoContent verifies 204 when AnswerPrompt succeeds.
func TestDirectorAnswerPrompt_NoContent(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, &stubRuntime{store: store})
	body := `{"key":"1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-prompt",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorAnswerPrompt_ConflictWhenNoPendingPrompt verifies 409 when
// AnswerPrompt returns ErrNoPendingPrompt.
func TestDirectorAnswerPrompt_ConflictWhenNoPendingPrompt(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{store: store, answerPromptErr: directorsess.ErrNoPendingPrompt}
	mux := buildDirectorMux(reg, store, rt)
	body := `{"key":"1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-prompt",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorAnswerPrompt_NotFoundForUnknownSession verifies 404 for unknown session.
func TestDirectorAnswerPrompt_NotFoundForUnknownSession(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{store: store})

	body := `{"key":"1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/no-such-id/answer-prompt",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

// TestDirectorGetSession_SelectPromptReportsAttentionAndKind verifies AC6:
// when the runtime detects a select-kind pending prompt, GET
// /api/director/sessions/{id} reports windowStatus "attention" and a
// pendingPrompt whose kind is "select" with the two options in screen order.
func TestDirectorGetSession_SelectPromptReportsAttentionAndKind(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{
		store: store,
		pendingPrompt: &tuipending.PendingPrompt{
			Kind:     "select",
			Question: "Fable 5 now uses usage credits",
			Options: []tuipending.PromptOption{
				{Key: "switch-to-sonnet-5-and-continue", Label: "Switch to Sonnet 5 and continue", Active: true},
				{Key: "continue-with-fable-5", Label: "Continue with Fable 5", Active: false},
			},
		},
	}
	mux := buildDirectorMux(reg, store, rt)

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["windowStatus"] != "attention" {
		t.Errorf("windowStatus = %v, want %q", body["windowStatus"], "attention")
	}
	pp, ok := body["pendingPrompt"].(map[string]any)
	if !ok {
		t.Fatalf("pendingPrompt field missing or wrong type: %v", body["pendingPrompt"])
	}
	if pp["kind"] != "select" {
		t.Errorf("pendingPrompt.kind = %v, want %q", pp["kind"], "select")
	}
	opts, _ := pp["options"].([]any)
	if len(opts) != 2 {
		t.Fatalf("len(options) = %d, want 2", len(opts))
	}
	opt0, _ := opts[0].(map[string]any)
	if opt0["key"] != "switch-to-sonnet-5-and-continue" || opt0["label"] != "Switch to Sonnet 5 and continue" || opt0["active"] != true {
		t.Errorf("options[0] = %v, want the active switch-to-sonnet option", opt0)
	}
	opt1, _ := opts[1].(map[string]any)
	if opt1["key"] != "continue-with-fable-5" || opt1["label"] != "Continue with Fable 5" {
		t.Errorf("options[1] = %v, want the continue-with-fable option", opt1)
	}
}

// TestDirectorAnswerPrompt_PromptIDThreadedToRuntime verifies AC11: the
// endpoint accepts a prompt_id field in its JSON body and threads it through
// to DirectorRuntime.AnswerPrompt unchanged.
func TestDirectorAnswerPrompt_PromptIDThreadedToRuntime(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{store: store}
	mux := buildDirectorMux(reg, store, rt)
	body := `{"key":"switch-to-sonnet-5-and-continue","prompt_id":"abc123"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-prompt",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if rt.lastAnswerPromptKey != "switch-to-sonnet-5-and-continue" {
		t.Errorf("AnswerPrompt key = %q, want %q", rt.lastAnswerPromptKey, "switch-to-sonnet-5-and-continue")
	}
	if rt.lastAnswerPromptID != "abc123" {
		t.Errorf("AnswerPrompt promptID = %q, want %q", rt.lastAnswerPromptID, "abc123")
	}
}

// TestDirectorAnswerPrompt_PromptIDOmittedBehavesAsBefore verifies AC13: when
// prompt_id is omitted, the endpoint still succeeds and threads an empty
// promptID through — the guard is opt-in and does not break existing callers.
func TestDirectorAnswerPrompt_PromptIDOmittedBehavesAsBefore(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	rt := &stubRuntime{store: store}
	mux := buildDirectorMux(reg, store, rt)
	body := `{"key":"1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-prompt",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if rt.lastAnswerPromptID != "" {
		t.Errorf("AnswerPrompt promptID = %q, want empty when prompt_id omitted", rt.lastAnswerPromptID)
	}
}

// TestDirectorUpdateSession_HappyPath verifies PATCH /api/director/sessions/{id}
// renames the label and returns the updated session JSON.
func TestDirectorUpdateSession_HappyPath(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	body := `{"label":"My Renamed Session"}`
	req := httptest.NewRequest(http.MethodPatch, "/api/director/sessions/"+sess.ID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rr.Code, rr.Body.String())
	}

	var out directorSessionJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if out.Label != "My Renamed Session" {
		t.Errorf("label = %q, want %q", out.Label, "My Renamed Session")
	}
	if out.ID != sess.ID {
		t.Errorf("id = %q, want %q", out.ID, sess.ID)
	}

	// Verify persisted.
	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Label != "My Renamed Session" {
		t.Errorf("persisted label = %q, want %q", got.Label, "My Renamed Session")
	}
}

// TestDirectorUpdateSession_EmptyLabelReverts verifies that an empty label
// is replaced by DefaultLabel computed from the session's StartedAt.
func TestDirectorUpdateSession_EmptyLabelReverts(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "custom", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	req := httptest.NewRequest(http.MethodPatch, "/api/director/sessions/"+sess.ID,
		strings.NewReader(`{"label":""}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rr.Code, rr.Body.String())
	}

	var out directorSessionJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	// Label must match DefaultLabel format and NOT be empty.
	if out.Label == "" || out.Label == "custom" {
		t.Errorf("empty-label revert: got %q, want DefaultLabel format", out.Label)
	}
}

// TestDirectorUpdateSession_NotFound verifies 404 for an unknown session id.
func TestDirectorUpdateSession_NotFound(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	req := httptest.NewRequest(http.MethodPatch, "/api/director/sessions/no-such-id",
		strings.NewReader(`{"label":"whatever"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

// TestDirectorUpdateSession_LabelTooLong verifies 400 when the label exceeds 200 runes.
func TestDirectorUpdateSession_LabelTooLong(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	// 201 runes — should be rejected. Use a multi-byte char to verify rune counting.
	label := strings.Repeat("é", 201)
	body, _ := json.Marshal(map[string]string{"label": label})
	req := httptest.NewRequest(http.MethodPatch, "/api/director/sessions/"+sess.ID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rr.Code, rr.Body.String())
	}

	// 200 runes — should be accepted.
	label200 := strings.Repeat("é", 200)
	body200, _ := json.Marshal(map[string]string{"label": label200})
	req2 := httptest.NewRequest(http.MethodPatch, "/api/director/sessions/"+sess.ID, bytes.NewReader(body200))
	req2.Header.Set("Content-Type", "application/json")
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusOK {
		t.Fatalf("200-rune label: status = %d, want 200; body: %s", rr2.Code, rr2.Body.String())
	}
}

// TestDirectorPreToolUseHook_SetsAttentionStatus verifies that the AskUserQuestion
// hook sets the DB session status to "attention" and that GET /sessions returns
// windowStatus == "attention".
func TestDirectorPreToolUseHook_SetsAttentionStatus(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	windowID := "win-attn-" + sess.ID
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}

	convKey := "director:" + sess.ID
	transcriptPath := "/tmp/fake-hook-attn-" + sess.ID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{"session_id":"` + sess.ID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	// GET /sessions should return windowStatus == "attention".
	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}

	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var found *directorSessionJSON
	for i := range resp.Sessions {
		if resp.Sessions[i].ID == sess.ID {
			found = &resp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found in list", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Fatalf("windowStatus = %q, want %q", found.WindowStatus, "attention")
	}
}

// TestDirectorPreToolUseHook_RejectsClosedSession verifies that a hook event
// whose capture maps to a closed director session is dropped: no message is
// appended and the session stays closed.
func TestDirectorPreToolUseHook_RejectsClosedSession(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	windowID := "win-closed-" + sess.ID
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}
	if err := store.Close(context.Background(), sess.ID); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	convKey := "director:" + sess.ID
	transcriptPath := "/tmp/fake-closed-" + sess.ID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{"session_id":"` + sess.ID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("messages status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}
	var resp struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Messages) != 0 {
		t.Fatalf("expected no messages appended to closed session, got %d", len(resp.Messages))
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "closed" {
		t.Fatalf("session status = %q, want %q", got.Status, "closed")
	}
}

// TestDirectorPreToolUseHook_RejectsWindowMismatch verifies that a hook event
// whose capture window differs from the session's tmux window is dropped.
func TestDirectorPreToolUseHook_RejectsWindowMismatch(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, "win-real-"+sess.ID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}

	convKey := "director:" + sess.ID
	transcriptPath := "/tmp/fake-mismatch-" + sess.ID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	// Register the capture under a DIFFERENT window than the session's
	// current tmux window, simulating a stale capture claiming a new
	// transcript.
	if err := cs.RegisterCapture(context.Background(), "win-stale-"+sess.ID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{"session_id":"` + sess.ID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("messages status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}
	var resp struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Messages) != 0 {
		t.Fatalf("expected no messages appended on window mismatch, got %d", len(resp.Messages))
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status == "attention" {
		t.Fatalf("session status flipped to attention despite window mismatch")
	}
}

// TestDirectorPreToolUseHook_RejectsMissingSession verifies that a hook event
// whose capture maps to a session id no longer present in the director store
// is dropped without panicking or returning a 5xx.
func TestDirectorPreToolUseHook_RejectsMissingSession(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	// Register a capture that points at a session id that was never created.
	missingID := "ghost-session-id"
	convKey := "director:" + missingID
	transcriptPath := "/tmp/fake-missing-" + missingID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+missingID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), "win-ghost-"+missingID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{"session_id":"` + missingID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorPreToolUseHook_RejectsSessionIDMismatch verifies that a hook
// event whose body.session_id does not match the session's stored
// ClaudeSessionID is dropped, even though the window and status checks would
// otherwise pass. This is the identity check orcha-zj3tnt adds: the capture
// window and status can look right while an ambiguous/mis-assigned transcript
// still carries a different Claude session UUID.
func TestDirectorPreToolUseHook_RejectsSessionIDMismatch(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	windowID := "win-idmismatch-" + sess.ID
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}
	const storedUUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := store.SetClaudeSessionID(context.Background(), sess.ID, storedUUID); err != nil {
		t.Fatalf("SetClaudeSessionID: %v", err)
	}

	convKey := "director:" + sess.ID
	transcriptPath := "/tmp/fake-idmismatch-" + sess.ID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// A different UUID than the one stored on the session.
	const wrongUUID = "11111111-2222-3333-4444-555555555555"
	hookBody := `{"session_id":"` + wrongUUID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("messages status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}
	var resp struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Messages) != 0 {
		t.Fatalf("expected no messages appended on session_id mismatch, got %d", len(resp.Messages))
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status == "attention" {
		t.Fatalf("session status flipped to attention despite session_id mismatch")
	}
}

// TestDirectorPreToolUseHook_AcceptsMatchingSessionID verifies that a hook
// event whose body.session_id matches the session's stored ClaudeSessionID is
// processed normally (message synthesized, attention status set).
func TestDirectorPreToolUseHook_AcceptsMatchingSessionID(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	windowID := "win-idmatch-" + sess.ID
	if err := store.UpdateTmuxWindow(context.Background(), sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}
	const storedUUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := store.SetClaudeSessionID(context.Background(), sess.ID, storedUUID); err != nil {
		t.Fatalf("SetClaudeSessionID: %v", err)
	}

	convKey := "director:" + sess.ID
	transcriptPath := "/tmp/fake-idmatch-" + sess.ID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	hookBody := `{"session_id":"` + storedUUID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hook status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sess.ID+"/messages", nil)
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("messages status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}
	var resp struct {
		Messages []directorMessageJSON `json:"messages"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 synthesized message for matching session_id, got %d", len(resp.Messages))
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Fatalf("session status = %q, want %q after matching AskUserQuestion hook", got.Status, "attention")
	}
}

// TestDirectorAnswerQuestion_ClearsAttentionStatus verifies that after a
// successful answer-question call the session status is set back to "active"
// so the sidebar windowStatus no longer shows "attention".
func TestDirectorAnswerQuestion_ClearsAttentionStatus(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	// Use nil convStore to skip the "already answered" check — this test
	// focuses on the UpdateStatus("active") path, not conversation resolution.
	mux := buildDirectorMux(reg, store, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@80")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Directly set session to "attention" state (simulating a prior AskUserQuestion hook).
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	// Verify the list shows windowStatus == "attention".
	listReq := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	listRR := httptest.NewRecorder()
	mux.ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200", listRR.Code)
	}
	var listResp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	var found *directorSessionJSON
	for i := range listResp.Sessions {
		if listResp.Sessions[i].ID == sess.ID {
			found = &listResp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found before answer", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Fatalf("windowStatus before answer = %q, want %q", found.WindowStatus, "attention")
	}

	// Answer the question.
	body := `{"request_id":"toolu_abc","questions":[{"multiSelect":false,"options":["Opt A","Opt B"]}],"answers":[{"selectedOptions":["Opt A"],"customText":""}]}`
	ansReq := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	ansReq.Header.Set("Content-Type", "application/json")
	ansRR := httptest.NewRecorder()
	mux.ServeHTTP(ansRR, ansReq)
	if ansRR.Code != http.StatusNoContent {
		t.Fatalf("answer status = %d, want 204; body: %s", ansRR.Code, ansRR.Body.String())
	}

	// Verify the list now shows empty windowStatus (no longer attention).
	listReq2 := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	listRR2 := httptest.NewRecorder()
	mux.ServeHTTP(listRR2, listReq2)
	if listRR2.Code != http.StatusOK {
		t.Fatalf("list2 status = %d, want 200", listRR2.Code)
	}
	var listResp2 struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(listRR2.Body.Bytes(), &listResp2); err != nil {
		t.Fatalf("unmarshal list2: %v", err)
	}
	var found2 *directorSessionJSON
	for i := range listResp2.Sessions {
		if listResp2.Sessions[i].ID == sess.ID {
			found2 = &listResp2.Sessions[i]
			break
		}
	}
	if found2 == nil {
		t.Fatalf("session %s not found after answer", sess.ID)
	}
	if found2.WindowStatus != "" {
		t.Fatalf("windowStatus after answer = %q, want empty (cleared attention)", found2.WindowStatus)
	}
}

// TestDirectorAnswerQuestion_IsErrorToolResult verifies that when Claude records
// an AskUserQuestion tool_result with is_error:true, the handler returns an
// error response and leaves the session status as "attention" (not "active").
func TestDirectorAnswerQuestion_IsErrorToolResult(t *testing.T) {
	// Not parallel: overrides answerResultTimeout.
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@81")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-iserror-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-iserror-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_iserror_test"
	// Insert the AUQ tool_call so the pre-flight "already resolved" check sees it as unresolved.
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"A"}]}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	// Asynchronously insert the is_error tool_result after a short delay so the
	// pre-flight "already resolved" check does not see it before the handler runs,
	// but pollForToolResult picks it up during the poll loop.
	errResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","is_error":true,"content":[{"type":"text","text":"No answer provided"}]}]}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: errResultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code == http.StatusNoContent {
		t.Errorf("status = 204, want error status when is_error:true tool_result")
	}
	if rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422 (rejected answer); body: %s", rr.Code, rr.Body.String())
	}

	// Session must still be "attention" — not cleared to "active".
	listReq := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	listRR := httptest.NewRecorder()
	mux.ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK {
		t.Fatalf("list status = %d", listRR.Code)
	}
	var listResp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	var found *directorSessionJSON
	for i := range listResp.Sessions {
		if listResp.Sessions[i].ID == sess.ID {
			found = &listResp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Errorf("windowStatus = %q, want %q (session must stay in attention after rejected answer)", found.WindowStatus, "attention")
	}
}

// TestDirectorAnswerQuestion_SelectionMismatch is the regression test for
// orcha-x1i57: a stale/misdirected Enter in the tmux multi-select driver can
// toggle the wrong option, so the persisted tool_result can silently omit a
// requested selection. Before this fix the handler returned 204 as long as a
// non-error tool_result existed; it must instead compare the recorded
// selections against what was requested and return a non-2xx error on
// mismatch. The tool call is already resolved by the time this fires (Claude
// may have continued past it), so there is nothing left to retry; the
// session is cleared out of "attention" rather than left stuck (orcha-yfsgv).
func TestDirectorAnswerQuestion_SelectionMismatch(t *testing.T) {
	// Not parallel: overrides answerResultTimeout.
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@83")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-mismatch-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-mismatch-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_mismatch_test"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Which planets should be included?","header":"Planets","multiSelect":true,"options":[{"label":"Mercury"},{"label":"Venus"},{"label":"Earth"},{"label":"Mars"}]}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	// Asynchronously insert a tool_result that only records 2 of the 4 requested
	// selections (simulating a toggle Enter racing the async render and
	// silently unchecking Mercury and Earth), after a short delay so the
	// pre-flight "already resolved" check does not see it before the handler
	// runs, but pollForToolResult picks it up during the poll loop.
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"Venus,Mars"}]}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"multiSelect":true,"options":["Mercury","Venus","Earth","Mars"]}],"answers":[{"selectedOptions":["Mercury","Venus","Earth","Mars"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code == http.StatusNoContent {
		t.Errorf("status = 204, want error status when recorded selections do not match requested selections")
	}
	if rr.Code < 400 {
		t.Errorf("status = %d, want a non-2xx status; body: %s", rr.Code, rr.Body.String())
	}
	var mismatchResp struct {
		Error      string `json:"error"`
		Mismatches []struct {
			Question         string   `json:"question"`
			RequestedOptions []string `json:"requestedOptions"`
			RecordedOptions  []string `json:"recordedOptions"`
		} `json:"mismatches"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &mismatchResp); err != nil {
		t.Fatalf("unmarshal mismatch response: %v; body: %s", err, rr.Body.String())
	}
	if strings.Contains(strings.ToLower(mismatchResp.Error), "retry") {
		t.Errorf("error message %q must not instruct the caller to retry the resolved AUQ", mismatchResp.Error)
	}
	if len(mismatchResp.Mismatches) != 1 {
		t.Fatalf("mismatches = %+v, want exactly 1 entry", mismatchResp.Mismatches)
	}
	if got, want := mismatchResp.Mismatches[0].RecordedOptions, []string{"Venus", "Mars"}; !stringSetsEqual(got, want) {
		t.Errorf("recordedOptions = %v, want %v", got, want)
	}

	// The tool call is already resolved, so there is nothing left to retry —
	// the session must be cleared out of "attention", not left stuck.
	listReq := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	listRR := httptest.NewRecorder()
	mux.ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK {
		t.Fatalf("list status = %d", listRR.Code)
	}
	var listResp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	var found *directorSessionJSON
	for i := range listResp.Sessions {
		if listResp.Sessions[i].ID == sess.ID {
			found = &listResp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found", sess.ID)
	}
	if found.WindowStatus == "attention" {
		t.Errorf("windowStatus = %q, want cleared out of attention (the resolved AUQ cannot be retried)", found.WindowStatus)
	}
}

// TestDirectorAnswerQuestion_SelectionMatch verifies that when the persisted
// tool_result selections match the requested SelectedOptions exactly, the
// handler still returns 204 — the new mismatch check in
// directorAnswerQuestionHandler must not produce false positives on a correct
// multi-select answer.
func TestDirectorAnswerQuestion_SelectionMatch(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@84")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-match-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-match-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_match_test"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Which planets should be included?","header":"Planets","multiSelect":true,"options":[{"label":"Mercury"},{"label":"Venus"},{"label":"Earth"},{"label":"Mars"}]}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"Mercury,Venus,Earth,Mars"}]}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"multiSelect":true,"options":["Mercury","Venus","Earth","Mars"]}],"answers":[{"selectedOptions":["Mercury","Venus","Earth","Mars"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204 when recorded selections match requested selections; body: %s", rr.Code, rr.Body.String())
	}
}

// TestParseAUQAnswers covers the prose-parsing compatibility fallback in
// parseAUQAnswers: both formatted-marker wordings Claude Code has used, the
// bare tmux/test-fixture shapes, custom text (including quotes/punctuation),
// and an unrecognized single-line prose format that must NOT be reported as
// confidently decoded (orcha-yfsgv: this is what previously produced a false
// selection-mismatch 422).
func TestParseAUQAnswers(t *testing.T) {
	singleSelect := directorsess.QuestionSpec{Question: "Which target should be changed?", MultiSelect: false, Options: []string{"First only", "Both binaries"}}
	multiSelect := directorsess.QuestionSpec{Question: "Which of these apply?", MultiSelect: true, Options: []string{"A", "B", "C"}}
	customQ := directorsess.QuestionSpec{Question: "How should the SHA be captured?", MultiSelect: false, Options: []string{"New ldflags var", "Parse VERSION string"}}

	t.Run("old marker: Your questions have been answered", func(t *testing.T) {
		content := `Your questions have been answered: "Which target should be changed?"="Both binaries". You can now continue with these answers in mind.`
		got := parseAUQAnswers([]directorsess.QuestionSpec{singleSelect}, content)
		if !got[0].Decoded || !stringSetsEqual(got[0].SelectedOptions, []string{"Both binaries"}) {
			t.Errorf("got %+v, want decoded selection of Both binaries", got[0])
		}
	})

	t.Run("new marker: The user answered", func(t *testing.T) {
		content := `The user answered: "Which target should be changed?"="Both binaries". Read the answers carefully.`
		got := parseAUQAnswers([]directorsess.QuestionSpec{singleSelect}, content)
		if !got[0].Decoded || !stringSetsEqual(got[0].SelectedOptions, []string{"Both binaries"}) {
			t.Errorf("got %+v, want decoded selection of Both binaries", got[0])
		}
	})

	t.Run("new marker: custom text with quotes and punctuation", func(t *testing.T) {
		customText := `Use a new -X main.commit populated by the build script; native builds show "unspecified", don't change that.`
		content := `The user answered: "How should the SHA be captured?"="` + customText + `".`
		got := parseAUQAnswers([]directorsess.QuestionSpec{customQ}, content)
		// The regex value group is non-greedy up to the first embedded quote,
		// so only assert decoding recognized this as custom (not a listed option).
		if !got[0].Decoded {
			t.Errorf("got %+v, want Decoded=true", got[0])
		}
		if len(got[0].SelectedOptions) != 0 {
			t.Errorf("got %+v, want no matched options for free text", got[0])
		}
	})

	t.Run("bare: single-question single-select label", func(t *testing.T) {
		got := parseAUQAnswers([]directorsess.QuestionSpec{singleSelect}, "Both binaries")
		if !got[0].Decoded || !stringSetsEqual(got[0].SelectedOptions, []string{"Both binaries"}) {
			t.Errorf("got %+v, want decoded selection of Both binaries", got[0])
		}
	})

	t.Run("bare: multi-select comma-separated labels", func(t *testing.T) {
		got := parseAUQAnswers([]directorsess.QuestionSpec{multiSelect}, "A,C")
		if !got[0].Decoded || !stringSetsEqual(got[0].SelectedOptions, []string{"A", "C"}) {
			t.Errorf("got %+v, want decoded selection of A,C", got[0])
		}
	})

	t.Run("bare: option plus custom text mixed into a multi-select answer", func(t *testing.T) {
		got := parseAUQAnswers([]directorsess.QuestionSpec{multiSelect}, "A, something else")
		if !got[0].Decoded {
			t.Fatalf("got %+v, want Decoded=true", got[0])
		}
		if !stringSetsEqual(got[0].SelectedOptions, []string{"A"}) {
			t.Errorf("SelectedOptions = %v, want [A]", got[0].SelectedOptions)
		}
		if got[0].CustomText != "something else" {
			t.Errorf("CustomText = %q, want %q", got[0].CustomText, "something else")
		}
	})

	t.Run("unknown prose format is not confidently decoded", func(t *testing.T) {
		// A single line of free-form prose (no recognized marker) paired with
		// more than one question is ambiguous: earlier code applied the whole
		// blob to every question, which is exactly the kind of guess that
		// produced a false mismatch when Claude's wording changed again.
		content := "I'll go with the second option and capture the SHA a different way."
		got := parseAUQAnswers([]directorsess.QuestionSpec{singleSelect, customQ}, content)
		for i, a := range got {
			if a.Decoded {
				t.Errorf("question %d: Decoded = true, want false for an unrecognized single-line prose format", i)
			}
		}
	})
}

// TestAuqSplitAnswer_MultiSelectMixedOptionAndCustomText covers bd
// orcha-ond4xu AC9: a raw answer string mixing a recognized option label with
// custom text (the shape Claude Code v2.1.233+ persists for a multi-select
// question answered with both, e.g. "Red, Purple" when "Red" is a listed
// option and "Purple" is typed custom text) must land the recognized label in
// SelectedOptions and the free text in CustomText, not lump both into one
// field or the other.
func TestAuqSplitAnswer_MultiSelectMixedOptionAndCustomText(t *testing.T) {
	multiSelect := directorsess.QuestionSpec{Question: "Which colors do you like?", MultiSelect: true, Options: []string{"Red", "Green", "Blue"}}

	got := auqSplitAnswer(multiSelect, "Red, Purple")
	if !stringSetsEqual(got.SelectedOptions, []string{"Red"}) {
		t.Errorf("SelectedOptions = %v, want [Red]", got.SelectedOptions)
	}
	if got.CustomText != "Purple" {
		t.Errorf("CustomText = %q, want %q", got.CustomText, "Purple")
	}
}

// TestResolveAUQAnswersFromToolUseResult_OmittedQuestionIsDecodedMismatch is
// the regression test for review round 1 on orcha-32ghn: a question whose
// exact text is absent from a *present* toolUseResult.answers map must be
// treated as a recorded omission (Decoded=true, empty answer), not as an
// undecodable format. The map is authoritative once present, so silently
// skipping verification for a missing key would let a requested selection or
// custom text that Claude never recorded pass through as a false 204.
func TestResolveAUQAnswersFromToolUseResult_OmittedQuestionIsDecodedMismatch(t *testing.T) {
	specs := []directorsess.QuestionSpec{
		{Question: "Which target should be changed?", MultiSelect: false, Options: []string{"First only", "Both binaries"}},
		{Question: "How should the SHA be captured?", MultiSelect: false, Options: []string{"New ldflags var", "Parse VERSION string"}},
	}
	// The map only records an answer for the first question; the second is
	// entirely absent, simulating Claude dropping a question from the
	// structured answers map while still resolving the tool call.
	answers := map[string]string{
		"Which target should be changed?": "Both binaries",
	}

	got := resolveAUQAnswersFromToolUseResult(specs, answers, nil)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if !got[0].Decoded || !stringSetsEqual(got[0].SelectedOptions, []string{"Both binaries"}) {
		t.Errorf("got[0] = %+v, want decoded selection of Both binaries", got[0])
	}
	if !got[1].Decoded {
		t.Errorf("got[1].Decoded = false, want true: an absent key in a present map is a recorded omission, not an undecodable format")
	}
	if len(got[1].SelectedOptions) != 0 || got[1].CustomText != "" {
		t.Errorf("got[1] = %+v, want empty recorded answer for the omitted question", got[1])
	}
}

// TestResolveAUQAnswersFromToolUseResult_NotesOnly covers the "n to add
// notes" affordance's persisted shape: answers[question] == "(notes only)"
// and annotations[question].notes carries the actual user text. Resolution
// must produce zero selected options and CustomText == the note, not the
// literal sentinel (bd orcha-dkk3s2 acceptance #1).
func TestResolveAUQAnswersFromToolUseResult_NotesOnly(t *testing.T) {
	specs := []directorsess.QuestionSpec{
		{Question: "Which approach would you prefer for API error handling?", MultiSelect: false, Options: []string{"Option A", "Option B"}},
	}
	answers := map[string]string{
		"Which approach would you prefer for API error handling?": "(notes only)",
	}
	annotations := map[string]auqAnnotation{
		"Which approach would you prefer for API error handling?": {Notes: "Prefer explicit error surfaces."},
	}

	got := resolveAUQAnswersFromToolUseResult(specs, answers, annotations)
	if len(got) != 1 {
		t.Fatalf("len(got) = %d, want 1", len(got))
	}
	if !got[0].Decoded {
		t.Errorf("Decoded = false, want true")
	}
	if len(got[0].SelectedOptions) != 0 {
		t.Errorf("SelectedOptions = %v, want none", got[0].SelectedOptions)
	}
	if got[0].CustomText != "Prefer explicit error surfaces." {
		t.Errorf("CustomText = %q, want the note text, not the sentinel", got[0].CustomText)
	}
}

// TestResolveAUQAnswersFromToolUseResult_NotesOnlyWithoutAnnotation covers
// acceptance #4: a "(notes only)" sentinel with no matching annotation entry
// must not silently resolve to an empty successful answer — it stays Decoded
// with empty CustomText so a caller that requested custom text sees a
// mismatch rather than a false 204.
func TestResolveAUQAnswersFromToolUseResult_NotesOnlyWithoutAnnotation(t *testing.T) {
	specs := []directorsess.QuestionSpec{
		{Question: "Q", MultiSelect: false, Options: []string{"A", "B"}},
	}
	answers := map[string]string{"Q": "(notes only)"}

	got := resolveAUQAnswersFromToolUseResult(specs, answers, nil)
	if !got[0].Decoded {
		t.Errorf("Decoded = false, want true")
	}
	if len(got[0].SelectedOptions) != 0 || got[0].CustomText != "" {
		t.Errorf("got[0] = %+v, want empty recorded answer with no annotation present", got[0])
	}
}

// TestResolveAUQAnswersFromToolUseResult_OptionPlusNotes covers acceptance
// #5: Claude can record both a selected option in answers and a note in
// annotations for the same question. Both must be preserved.
func TestResolveAUQAnswersFromToolUseResult_OptionPlusNotes(t *testing.T) {
	specs := []directorsess.QuestionSpec{
		{Question: "Q", MultiSelect: false, Options: []string{"Go generator program", "Other"}},
	}
	answers := map[string]string{"Q": "Go generator program"}
	annotations := map[string]auqAnnotation{
		"Q": {Notes: "also please keep the fallback"},
	}

	got := resolveAUQAnswersFromToolUseResult(specs, answers, annotations)
	if !stringSetsEqual(got[0].SelectedOptions, []string{"Go generator program"}) {
		t.Errorf("SelectedOptions = %v, want [Go generator program]", got[0].SelectedOptions)
	}
	if got[0].CustomText != "also please keep the fallback" {
		t.Errorf("CustomText = %q, want the note text", got[0].CustomText)
	}
}

// TestResolveAUQAnswersFromToolUseResult_NoAnnotationsUnchanged covers
// acceptance #6: ordinary option selection with no annotations present at
// all must resolve exactly as before.
func TestResolveAUQAnswersFromToolUseResult_NoAnnotationsUnchanged(t *testing.T) {
	specs := []directorsess.QuestionSpec{
		{Question: "Q", MultiSelect: false, Options: []string{"A", "B"}},
	}
	answers := map[string]string{"Q": "A"}

	got := resolveAUQAnswersFromToolUseResult(specs, answers, nil)
	if !got[0].Decoded || !stringSetsEqual(got[0].SelectedOptions, []string{"A"}) || got[0].CustomText != "" {
		t.Errorf("got[0] = %+v, want decoded selection of A with no custom text", got[0])
	}
}

// TestDirectorAnswerQuestion_ClaudeCode2_1_217Regression is the exact
// regression fixture from the bd card: a raw Claude Code 2.1.217-style JSONL
// tool_result envelope whose content begins with the new "The user answered:"
// marker and carries a structured toolUseResult.answers map. Before this fix,
// both the old-marker-only prose parser and the len(want)==0 skip on custom
// text caused this to either misparse or under-verify; the handler must
// return 204 with the session active and the recorded values matching what
// was requested.
func TestDirectorAnswerQuestion_ClaudeCode2_1_217Regression(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@217")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-217-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-217-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_TEST"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Which target should be changed?","header":"Scope","options":[{"label":"First only"},{"label":"Both binaries"}],"multiSelect":false},{"question":"How should the SHA be captured?","header":"SHA source","options":[{"label":"New ldflags var"},{"label":"Parse VERSION string"}],"multiSelect":false}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	// Exact 2.1.217-style envelope from the bd card notes.
	resultPayload := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"The user answered: \"Which target should be changed?\"=\"Both binaries\", \"How should the SHA be captured?\"=\"Use a new -X main.commit populated by the build script; native builds show unspecified\". Read the answers carefully - they may request clarification, changes, or that you not proceed - and follow what they actually say."}]},"toolUseResult":{"questions":[{"question":"Which target should be changed?","header":"Scope","options":[{"label":"First only"},{"label":"Both binaries"}],"multiSelect":false},{"question":"How should the SHA be captured?","header":"SHA source","options":[{"label":"New ldflags var"},{"label":"Parse VERSION string"}],"multiSelect":false}],"answers":{"Which target should be changed?":"Both binaries","How should the SHA be captured?":"Use a new -X main.commit populated by the build script; native builds show unspecified"},"annotations":{}}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[` +
		`{"question":"Which target should be changed?","multiSelect":false,"options":["First only","Both binaries"]},` +
		`{"question":"How should the SHA be captured?","multiSelect":false,"options":["New ldflags var","Parse VERSION string"]}` +
		`],"answers":[` +
		`{"selectedOptions":["Both binaries"],"customText":""},` +
		`{"selectedOptions":[],"customText":"Use a new -X main.commit populated by the build script; native builds show unspecified"}` +
		`]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body: %s", rr.Code, rr.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	listRR := httptest.NewRecorder()
	mux.ServeHTTP(listRR, listReq)
	var listResp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	for _, s := range listResp.Sessions {
		if s.ID == sess.ID && s.WindowStatus == "attention" {
			t.Errorf("windowStatus = attention, want active/cleared after a successful recorded answer")
		}
	}
}

// TestDirectorAnswerQuestion_StructuredMismatch verifies the mismatch
// protection from orcha-x1i57 still fires when using the structured
// toolUseResult.answers path: a requested selection that is actually
// recorded differently must still surface as a mismatch, not a false 204.
func TestDirectorAnswerQuestion_StructuredMismatch(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@218")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-structmismatch-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-structmismatch-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_structmismatch"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Which target?","header":"Scope","options":[{"label":"First only"},{"label":"Both binaries"}],"multiSelect":false}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	// Requested "Both binaries" but the structured map records "First only".
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"The user answered: \"Which target?\"=\"First only\"."}]},"toolUseResult":{"answers":{"Which target?":"First only"}}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"question":"Which target?","multiSelect":false,"options":["First only","Both binaries"]}],"answers":[{"selectedOptions":["Both binaries"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 {
		t.Errorf("status = %d, want non-2xx when structured answer mismatches request; body: %s", rr.Code, rr.Body.String())
	}
}

// TestDirectorAnswerQuestion_StructuredOmittedQuestionMismatch is the
// HTTP-handler-level regression test for review round 1 on orcha-32ghn: a
// structured toolUseResult.answers map that is present but omits one of the
// requested questions must still be detected as a mismatch for that
// question, not silently accepted as 204. Before the fix, an absent map key
// left that question's Decoded=false, and the handler's "skip verification
// for undecoded answers" rule let the omission through unreported.
func TestDirectorAnswerQuestion_StructuredOmittedQuestionMismatch(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@220")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-structomit-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-structomit-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_structomit"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Which target should be changed?","header":"Scope","options":[{"label":"First only"},{"label":"Both binaries"}],"multiSelect":false},{"question":"How should the SHA be captured?","header":"SHA source","options":[{"label":"New ldflags var"},{"label":"Parse VERSION string"}],"multiSelect":false}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	// The structured answers map only records the first question; the second
	// requested question ("How should the SHA be captured?") is entirely
	// absent from the map even though the map itself is present.
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"The user answered: \"Which target should be changed?\"=\"Both binaries\"."}]},"toolUseResult":{"answers":{"Which target should be changed?":"Both binaries"}}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[` +
		`{"question":"Which target should be changed?","multiSelect":false,"options":["First only","Both binaries"]},` +
		`{"question":"How should the SHA be captured?","multiSelect":false,"options":["New ldflags var","Parse VERSION string"]}` +
		`],"answers":[` +
		`{"selectedOptions":["Both binaries"],"customText":""},` +
		`{"selectedOptions":[],"customText":"Use a new -X main.commit populated by the build script"}` +
		`]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 {
		t.Fatalf("status = %d, want non-2xx when a requested question is omitted from a present structured answers map; body: %s", rr.Code, rr.Body.String())
	}
	var mismatchResp struct {
		Mismatches []struct {
			Question            string   `json:"question"`
			RequestedCustomText string   `json:"requestedCustomText"`
			RecordedOptions     []string `json:"recordedOptions"`
			RecordedCustomText  string   `json:"recordedCustomText"`
		} `json:"mismatches"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &mismatchResp); err != nil {
		t.Fatalf("unmarshal mismatch response: %v; body: %s", err, rr.Body.String())
	}
	var found bool
	for _, m := range mismatchResp.Mismatches {
		if m.Question == "How should the SHA be captured?" {
			found = true
			if len(m.RecordedOptions) != 0 || m.RecordedCustomText != "" {
				t.Errorf("mismatch for omitted question = %+v, want empty recorded values", m)
			}
		}
	}
	if !found {
		t.Errorf("mismatches = %+v, want an entry for the omitted question", mismatchResp.Mismatches)
	}
}

// TestDirectorAnswerQuestion_StructuredEmptyAnswersMapMismatch is the
// regression test for review round 2 on orcha-32ghn: a toolUseResult.answers
// field that is explicitly present but empty (`{}`) must still be treated as
// the authoritative structured source, not fall back to prose (or skip
// verification) because len(map) == 0. json.Unmarshal leaves the Answers map
// nil when the "answers" key is absent and non-nil (empty) when present as
// `{}`, so the handler must key its structured/prose branch on a nil check,
// not len()>0. Before the fix, a present-but-empty map fell through the
// `len(...)>0` guard to the prose fallback, and prose parsing of an
// unrecognized/empty content string left every answer undecoded and skipped
// — silently accepting a request for real selections/custom text as 204.
func TestDirectorAnswerQuestion_StructuredEmptyAnswersMapMismatch(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@221")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-structempty-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-structempty-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_structempty"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Which target should be changed?","header":"Scope","options":[{"label":"First only"},{"label":"Both binaries"}],"multiSelect":false}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	// toolUseResult.answers is present but empty. The prose content is also
	// deliberately some unrecognized string (not a known marker, not a plain
	// bare label) so that if the handler wrongly fell back to prose parsing,
	// it would find nothing decodable and silently accept the request.
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"some unrelated non-marker text"}]},"toolUseResult":{"answers":{}}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"question":"Which target should be changed?","multiSelect":false,"options":["First only","Both binaries"]}],"answers":[{"selectedOptions":["Both binaries"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 {
		t.Fatalf("status = %d, want non-2xx when toolUseResult.answers is present but empty and a selection was requested; body: %s", rr.Code, rr.Body.String())
	}
	var mismatchResp struct {
		Mismatches []struct {
			Question         string   `json:"question"`
			RequestedOptions []string `json:"requestedOptions"`
			RecordedOptions  []string `json:"recordedOptions"`
		} `json:"mismatches"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &mismatchResp); err != nil {
		t.Fatalf("unmarshal mismatch response: %v; body: %s", err, rr.Body.String())
	}
	if len(mismatchResp.Mismatches) != 1 {
		t.Fatalf("mismatches = %+v, want exactly 1 entry", mismatchResp.Mismatches)
	}
	if len(mismatchResp.Mismatches[0].RecordedOptions) != 0 {
		t.Errorf("recordedOptions = %v, want empty (nothing recorded in the empty map)", mismatchResp.Mismatches[0].RecordedOptions)
	}
	if !stringSetsEqual(mismatchResp.Mismatches[0].RequestedOptions, []string{"Both binaries"}) {
		t.Errorf("requestedOptions = %v, want [Both binaries]", mismatchResp.Mismatches[0].RequestedOptions)
	}
}

// TestDirectorAnswerQuestion_CustomTextMismatchDetected verifies custom-text
// answers are actually verified: previously the handler skipped verification
// entirely whenever the requested SelectedOptions was empty, so a mismatched
// custom-text answer was never caught.
func TestDirectorAnswerQuestion_CustomTextMismatchDetected(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@219")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-customtextmismatch-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-customtextmismatch-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	realID := "toolu_customtextmismatch"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"How should the SHA be captured?","header":"SHA","options":[{"label":"New ldflags var"},{"label":"Parse VERSION string"}],"multiSelect":false}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	// Requested custom text differs from what got recorded.
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"The user answered: \"How should the SHA be captured?\"=\"something completely different\"."}]}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"question":"How should the SHA be captured?","multiSelect":false,"options":["New ldflags var","Parse VERSION string"]}],"answers":[{"selectedOptions":[],"customText":"use a new -X main.commit flag"}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 {
		t.Errorf("status = %d, want non-2xx when recorded custom text differs from requested; body: %s", rr.Code, rr.Body.String())
	}
}

// TestDirectorAnswerQuestion_NotesOnlyMatchesRequestedCustomText is the
// HTTP-handler-level regression test for bd orcha-dkk3s2 acceptance #2: a
// tool result recording answers[Q]=="(notes only)" plus the matching
// annotations[Q].notes, answered by a request that asked for that same
// custom text, must succeed with 204 and no mismatch.
func TestDirectorAnswerQuestion_NotesOnlyMatchesRequestedCustomText(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@2.1.220")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-notesonly-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-notesonly-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	question := "Which approach would you prefer for API error handling?"
	realID := "toolu_notesonly"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"` + question + `","header":"Approach","options":[{"label":"Option A"},{"label":"Option B"}],"multiSelect":false}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"notes only"}]},"toolUseResult":{"answers":{"` + question + `":"(notes only)"},"annotations":{"` + question + `":{"notes":"Prefer explicit error surfaces."}}}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"question":"` + question + `","multiSelect":false,"options":["Option A","Option B"]}],"answers":[{"selectedOptions":[],"customText":"Prefer explicit error surfaces."}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204; body: %s", rr.Code, rr.Body.String())
	}
}

// TestDirectorAnswerQuestion_NotesOnlyMismatchReportsAnnotationNotSentinel is
// the HTTP-handler-level regression test for bd orcha-dkk3s2 acceptance #3: a
// tool result whose annotations[Q].notes differs from the requested custom
// text must still produce a mismatch response naming Q, reporting the actual
// annotation text as RecordedCustomText — never the literal "(notes only)"
// sentinel.
func TestDirectorAnswerQuestion_NotesOnlyMismatchReportsAnnotationNotSentinel(t *testing.T) {
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@2.1.220")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-notesmismatch-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-notesmismatch-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	question := "Q"
	realID := "toolu_notesmismatch"
	toolCallPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"` + question + `","header":"H","options":[{"label":"A"},{"label":"B"}],"multiSelect":false}]}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, windowID, "TOOL[AskUserQuestion]\n", []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   realID,
		PayloadJSON:  toolCallPayload,
		RenderedText: "AskUserQuestion",
	}}, 0); err != nil {
		t.Fatalf("AppendMessages tool_call: %v", err)
	}

	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","content":"notes only"}]},"toolUseResult":{"answers":{"` + question + `":"(notes only)"},"annotations":{"` + question + `":{"notes":"actual recorded note"}}}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: resultPayload,
		}})
	}()

	body := `{"request_id":"` + realID + `","questions":[{"question":"` + question + `","multiSelect":false,"options":["A","B"]}],"answers":[{"selectedOptions":[],"customText":"requested but different text"}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/answer-question", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Mismatches []auqMismatchQuestion `json:"mismatches"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Mismatches) != 1 || resp.Mismatches[0].Question != question {
		t.Fatalf("mismatches = %+v, want one mismatch for %q", resp.Mismatches, question)
	}
	if resp.Mismatches[0].RecordedCustomText != "actual recorded note" {
		t.Errorf("RecordedCustomText = %q, want the actual annotation text, not the sentinel", resp.Mismatches[0].RecordedCustomText)
	}
}

// TestDirectorAnswerQuestion_RuntimeUnsupportedInputReturns422 covers bd
// orcha-ond4xu: when the runtime rejects the request as input it genuinely
// cannot drive — multi-select with custom text in the preview/notes layout,
// which has no free-text entry point at all — the handler must return 422,
// not the blanket 500 it used to return for every runtime error. Ordinary
// numbered/description multi-select custom text is no longer in this
// category (bd orcha-ond4xu narrowed the guard); see
// TestAnswerQuestionMultiSelectCustomTextNonFinal /
// ...MultiSelectCustomTextFinal in internal/directorsess for that path.
func TestDirectorAnswerQuestion_RuntimeUnsupportedInputReturns422(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.answerErr = directorsess.ErrAskUserQuestionCustomTextRowUnavailable
	mux := buildDirectorMux(reg, store, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@2.1.220")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := `{"request_id":"toolu_unsupported","questions":[{"multiSelect":true,"options":["Opt A","Opt B"]}],"answers":[{"selectedOptions":["Opt A"],"customText":"also this"}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422; body: %s", rr.Code, rr.Body.String())
	}
}

// TestDirectorAnswerQuestion_FormStateReturns409 covers bdd orcha-534g4i: a
// question form the runtime cannot identify (e.g. clipped, or unrelated to
// the submitted questions) is a recoverable conflict, not a server error.
func TestDirectorAnswerQuestion_FormStateReturns409(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.answerErr = fmt.Errorf("%w does not show a known question; pane: ...", directorsess.ErrQuestionFormState)
	mux := buildDirectorMux(reg, store, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@2.1.339")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := `{"request_id":"toolu_clipped","questions":[{"multiSelect":false,"options":["Opt A"]}],"answers":[{"selectedOptions":["Opt A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409; body: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "does not show a known question") {
		t.Errorf("body = %s, want the runtime's message", rr.Body.String())
	}
}

// TestDirectorAnswerQuestion_RuntimeInfraErrorStill500 covers bd
// orcha-dkk3s2 acceptance #8: genuine infrastructure failures from
// AnswerQuestion (e.g. tmux capture failure) must still return 500.
func TestDirectorAnswerQuestion_RuntimeInfraErrorStill500(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.answerErr = errors.New("tmux: capture-pane failed")
	mux := buildDirectorMux(reg, store, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@2.1.220")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := `{"request_id":"toolu_infra","questions":[{"multiSelect":false,"options":["Opt A"]}],"answers":[{"selectedOptions":["Opt A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500; body: %s", rr.Code, rr.Body.String())
	}
}

// TestDirectorListSessions_IdleSessionHasEmptyWindowStatus verifies that a
// session that is not working and not in attention has windowStatus == "".
func TestDirectorListSessions_IdleSessionHasEmptyWindowStatus(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMux(reg, store, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var found *directorSessionJSON
	for i := range resp.Sessions {
		if resp.Sessions[i].ID == sess.ID {
			found = &resp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found in list", sess.ID)
	}
	if found.WindowStatus != "" {
		t.Fatalf("windowStatus = %q, want empty string for idle session", found.WindowStatus)
	}
}

// TestComputeWindowStatus_ExitPlanMode verifies that a session with an
// unresolved synthetic ExitPlanMode tool_call returns windowStatus "attention".
func TestComputeWindowStatus_ExitPlanMode(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "test", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	synthID := "orcha-synth-exitplan01"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "ExitPlanMode",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "ExitPlanMode",
		Ts:           time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var found *directorSessionJSON
	for i := range resp.Sessions {
		if resp.Sessions[i].ID == sess.ID {
			found = &resp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found in list", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Fatalf("windowStatus = %q, want attention (unresolved ExitPlanMode)", found.WindowStatus)
	}
}

// TestComputeWindowStatus_ExitPlanModeResolved verifies that after plan approval
// (a tool_result for the ExitPlanMode call_id exists) GET /sessions no longer
// returns windowStatus "attention" — without any explicit clear call.
func TestComputeWindowStatus_ExitPlanModeResolved(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "test", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	synthID := "orcha-synth-exitresolved"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"ExitPlanMode","input":{"plan":"done"}}]}}`
	resultPayload := `{"type":"tool_result","tool_use_id":"` + synthID + `"}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{
		{
			Role:         "tool_call",
			ToolName:     "ExitPlanMode",
			ToolCallID:   synthID,
			PayloadJSON:  synthPayload,
			RenderedText: "ExitPlanMode",
			Ts:           time.Now().UTC(),
		},
		{
			Role:        "tool_result",
			ToolCallID:  synthID,
			PayloadJSON: resultPayload,
			Ts:          time.Now().UTC(),
		},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var found *directorSessionJSON
	for i := range resp.Sessions {
		if resp.Sessions[i].ID == sess.ID {
			found = &resp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found in list", sess.ID)
	}
	if found.WindowStatus == "attention" {
		t.Fatalf("windowStatus = attention after plan resolved; want non-attention (read-time derivation)")
	}
}

// TestComputeWindowStatus_UnresolvedAskUserQuestion is a regression guard: the
// existing AskUserQuestion-based attention path still works via conv-store
// derivation (not only persisted status).
func TestComputeWindowStatus_UnresolvedAskUserQuestion(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithConv(reg, store, cs, &stubRuntime{})

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "test", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	synthID := "orcha-synth-auqregress"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[]}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var found *directorSessionJSON
	for i := range resp.Sessions {
		if resp.Sessions[i].ID == sess.ID {
			found = &resp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found in list", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Fatalf("windowStatus = %q, want attention (unresolved AskUserQuestion)", found.WindowStatus)
	}
}

// TestComputeWindowStatus_PendingTUIPrompt verifies that a TUI pending prompt
// detected by DetectPendingPrompt also causes windowStatus "attention".
func TestComputeWindowStatus_PendingTUIPrompt(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{
		store:         store,
		pendingPrompt: &tuipending.PendingPrompt{ID: "test-prompt", Question: "Continue?"},
	}
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var found *directorSessionJSON
	for i := range resp.Sessions {
		if resp.Sessions[i].ID == sess.ID {
			found = &resp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found in list", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Fatalf("windowStatus = %q, want attention (pending TUI prompt)", found.WindowStatus)
	}
}

// TestDirectorAnswerQuestion_SyntheticRowNotReady verifies that when the
// request_id is an orcha-synth-* ID, no real toolu_* has appeared in the
// conversation store yet, AND the AskUserQuestion TUI form is NOT detected in
// the pane, the handler returns 409 without sending any tmux key events.
func TestDirectorAnswerQuestion_SyntheticRowNotReady(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@200")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	// Seed the conversation store with only a synthetic row (no real toolu_*).
	convKey := "director:" + sess.ID
	windowID := "win-synth-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-synth-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-aabbccdd"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	ev := conversation.MessageEvent{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{ev}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409 (TUI form not ready); body: %s", rr.Code, rr.Body.String())
	}
	if rt.lastAnswers != nil {
		t.Error("AnswerQuestion was called on runtime; expected no key events to be sent")
	}
}

// TestDirectorAnswerQuestion_SyntheticRowFormActive verifies that when the
// request_id is an orcha-synth-* ID, no real toolu_* has appeared yet, but the
// AskUserQuestion TUI form IS detected active in the pane, the handler calls
// rt.AnswerQuestion and then waits for durable evidence before returning 204.
// This is scenario (a): synth ID resolved quickly — tool_result appears before
// the first poll completes.
func TestDirectorAnswerQuestion_SyntheticRowFormActive(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@200")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	// Seed the conversation store with only a synthetic row (no real toolu_*).
	convKey := "director:" + sess.ID
	windowID := "win-formactive-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-formactive-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-formactive11"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	ev := conversation.MessageEvent{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{ev}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	// Simulate dedup resolving the synth row shortly after keys are sent: append
	// a tool_result for synthID so FindPendingAskUserQuestionID returns not-found.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:         "tool_result",
			ToolCallID:   synthID,
			PayloadJSON:  `{"type":"tool_result","tool_use_id":"` + synthID + `"}`,
			RenderedText: "tool_result",
			Ts:           time.Now(),
		}})
	}()

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204 (form active, synth resolved); body: %s", rr.Code, rr.Body.String())
	}
	if rt.lastAnswers == nil {
		t.Error("AnswerQuestion was not called on runtime; expected key events to be sent")
	}
}

// TestDirectorAnswerQuestion_SynthSubmitTabDetected verifies that the handler
// accepts a synth-ID answer when DetectPendingAskUserQuestion returns true —
// including the v2.1.166 Submit-tab layout where the narrow DetectAskUserQuestionForm
// would have returned false. The handler must call AnswerQuestion (not 409).
func TestDirectorAnswerQuestion_SynthSubmitTabDetected(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	// Simulate the submit-tab layout: DetectPendingAskUserQuestion = true.
	rt.pendingAskUserQuestionActive = true

	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "submit-tab", "@submit-tab-test")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-submittab-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Submit tab "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-submittab-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-submittab1"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	ev := conversation.MessageEvent{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{ev}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	// Resolve the synth row shortly after AnswerQuestion is called.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:         "tool_result",
			ToolCallID:   synthID,
			PayloadJSON:  `{"type":"tool_result","tool_use_id":"` + synthID + `"}`,
			RenderedText: "tool_result",
			Ts:           time.Now(),
		}})
	}()

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	// With DetectPendingAskUserQuestion=true the handler must not return 409.
	if rr.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204 (submit-tab form active → answer accepted); body: %s", rr.Code, rr.Body.String())
	}
	if rt.lastAnswers == nil {
		t.Error("AnswerQuestion was not called; handler must drive the form even on the Submit tab")
	}
}

// TestDirectorAnswerQuestion_SynthDetectPendingError verifies that when
// DetectPendingAskUserQuestion returns an error (e.g. tmux capture failed),
// the handler logs the warning and still returns 409 — it must NOT call
// AnswerQuestion when form detection itself fails.
func TestDirectorAnswerQuestion_SynthDetectPendingError(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	// Detection error: form status is unknown — treat as not ready.
	rt.pendingAskUserQuestionErr = fmt.Errorf("tmux capture failed")

	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@det-err")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-deterr-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "DetErr "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-deterr-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-deterr1"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	ev := conversation.MessageEvent{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{ev}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	// Detection error → formActive=false → 409 (same as "form not ready").
	if rr.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409 (detect error → form not ready); body: %s", rr.Code, rr.Body.String())
	}
	if rt.lastAnswers != nil {
		t.Error("AnswerQuestion was called; handler must not drive form when detection fails")
	}
}

// TestDirectorAnswerQuestion_SynthIsErrorToolResult is a regression guard for
// the synth-ID path: when the tool_result for the original orcha-synth-* ID
// carries is_error:true, the handler must return an error and leave the session
// status as "attention" (not "active"). This tests the FindPendingAskUserQuestionID
// !found branch where resolvedID falls back to body.RequestID (the synth ID).
func TestDirectorAnswerQuestion_SynthIsErrorToolResult(t *testing.T) {
	// Not parallel: overrides answerResultTimeout.
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@210")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-synthiserr-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-synthiserr-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-iserrorpath"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}}); err != nil {
		t.Fatalf("AppendSyntheticMessages synth: %v", err)
	}

	// Asynchronously insert an is_error tool_result for the synth ID after keys are
	// sent. FindPendingAskUserQuestionID will then return !found, triggering the
	// case-1 branch of pollForSynthAwareToolResult. The handler must fall back to
	// body.RequestID to look up the payload and detect is_error:true.
	errResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + synthID + `","is_error":true,"content":[{"type":"text","text":"No answer provided"}]}]}}`
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  synthID,
			PayloadJSON: errResultPayload,
			Ts:          time.Now(),
		}})
	}()

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code == http.StatusNoContent {
		t.Errorf("status = 204, want error status when synth path receives is_error:true tool_result")
	}
	if rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422 (rejected synth answer); body: %s", rr.Code, rr.Body.String())
	}

	// Session must still be "attention" — not cleared to "active".
	listReq := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	listRR := httptest.NewRecorder()
	mux.ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK {
		t.Fatalf("list status = %d", listRR.Code)
	}
	var listResp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	var found *directorSessionJSON
	for i := range listResp.Sessions {
		if listResp.Sessions[i].ID == sess.ID {
			found = &listResp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Errorf("windowStatus = %q, want %q (session must stay in attention after synth rejected answer)", found.WindowStatus, "attention")
	}
}

// TestDirectorAnswerQuestion_SynthDedupedIsErrorToolResult is a regression guard
// for the race where dedupSyntheticAskUserQuestion rewrites the synth tool_call
// row to a real toolu_* ID AND Claude records an is_error:true tool_result for
// that real ID before the poll loop observes the intermediate pending-real state.
// FindPendingAskUserQuestionID then returns !found immediately, and the handler
// must still detect the is_error and leave status as "attention".
func TestDirectorAnswerQuestion_SynthDedupedIsErrorToolResult(t *testing.T) {
	// Not parallel: overrides answerResultTimeout.
	old := answerResultTimeout
	answerResultTimeout = 5 * time.Second
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@211")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-synthdedup-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-synthdedup-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-deduped-iserr"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick","header":"Q","multiSelect":false,"options":[{"label":"A","description":"A"}]}]}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}}); err != nil {
		t.Fatalf("AppendSyntheticMessages synth: %v", err)
	}

	realID := "toolu_deduped_real_iserr"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick","header":"Q","multiSelect":false,"options":[{"label":"A","description":"A"}]}]}}]}}`

	// Simulate dedup + is_error result arriving before the poll loop runs:
	// AppendMessages triggers dedupSyntheticAskUserQuestion which rewrites the
	// synth tool_call row's tool_call_id to realID. Then we insert an is_error
	// tool_result for realID. By the time the poll fires, FindPendingAskUserQuestionID
	// returns !found (realID row + its tool_result both exist).
	go func() {
		time.Sleep(100 * time.Millisecond)
		// Dedup: ingesting the real tool_call rewrites synthID → realID in-place.
		_ = cs.AppendMessages(context.Background(), convKey, windowID, "", []conversation.MessageEvent{{
			Role:         "tool_call",
			ToolName:     "AskUserQuestion",
			ToolCallID:   realID,
			PayloadJSON:  realPayload,
			RenderedText: "AskUserQuestion",
			Ts:           time.Now(),
		}}, 0)
		// Insert is_error tool_result for the real ID.
		errResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + realID + `","is_error":true,"content":[{"type":"text","text":"No answer provided"}]}]}}`
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:        "tool_result",
			ToolCallID:  realID,
			PayloadJSON: errResultPayload,
			Ts:          time.Now(),
		}})
	}()

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code == http.StatusNoContent {
		t.Errorf("status = 204, want error status when deduped synth path receives is_error:true tool_result")
	}
	if rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want 422 (deduped synth rejected answer); body: %s", rr.Code, rr.Body.String())
	}

	// Session must still be "attention" — not cleared to "active".
	listReq := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	listRR := httptest.NewRecorder()
	mux.ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK {
		t.Fatalf("list status = %d", listRR.Code)
	}
	var listResp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	var found *directorSessionJSON
	for i := range listResp.Sessions {
		if listResp.Sessions[i].ID == sess.ID {
			found = &listResp.Sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("session %s not found", sess.ID)
	}
	if found.WindowStatus != "attention" {
		t.Errorf("windowStatus = %q, want %q (session must stay in attention after deduped synth rejected answer)", found.WindowStatus, "attention")
	}
}

// TestDirectorAnswerQuestion_SynthTransitionsToRealID verifies scenario (b):
// the pending AUQ ID transitions from a synth to a real toolu_* mid-poll (via
// dedup rewriting the synthID row in-place), and a tool_result for the real ID
// arrives, causing the handler to delegate to pollForToolResult and return 204.
func TestDirectorAnswerQuestion_SynthTransitionsToRealID(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@200")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-synthreal-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-synthreal-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-transitioning"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}}); err != nil {
		t.Fatalf("AppendSyntheticMessages synth: %v", err)
	}

	realID := "toolu_real_deduped_123"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + realID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`

	// Simulate dedup at T+50ms: AppendMessages triggers dedupSyntheticAskUserQuestion
	// which rewrites the synthID row's tool_call_id to realID in-place. After this,
	// FindPendingAskUserQuestionID returns realID (not synth), so pollForSynthAwareToolResult
	// delegates to pollForToolResult(realID).
	// At T+100ms, add the tool_result so pollForToolResult succeeds.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = cs.AppendMessages(context.Background(), convKey, windowID, "", []conversation.MessageEvent{{
			Role:         "tool_call",
			ToolName:     "AskUserQuestion",
			ToolCallID:   realID,
			PayloadJSON:  realPayload,
			RenderedText: "AskUserQuestion",
			Ts:           time.Now(),
		}}, 0)

		time.Sleep(50 * time.Millisecond)
		_ = cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
			Role:         "tool_result",
			ToolCallID:   realID,
			PayloadJSON:  `{"type":"tool_result","tool_use_id":"` + realID + `"}`,
			RenderedText: "tool_result",
			Ts:           time.Now(),
		}})
	}()

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204 (synth→real transition with tool_result); body: %s", rr.Code, rr.Body.String())
	}
	if rt.lastAnswers == nil {
		t.Error("AnswerQuestion not called; expected key events to be sent")
	}
}

// TestDirectorAnswerQuestion_SynthIDNeverResolves verifies scenario (c):
// the synth ID is never resolved within answerResultTimeout; the handler returns
// 504 and leaves session status as "attention" so the web UI stays visible.
func TestDirectorAnswerQuestion_SynthIDNeverResolves(t *testing.T) {
	// Not parallel: temporarily overrides the package-level answerResultTimeout.
	old := answerResultTimeout
	answerResultTimeout = 200 * time.Millisecond
	t.Cleanup(func() { answerResultTimeout = old })

	store := openDirectorTestStore(t)
	cs := openTestConvStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	rt.pendingAskUserQuestionActive = true
	mux := buildDirectorMuxWithConv(reg, store, cs, rt)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@200")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	// Set session to "attention" (simulates the PreToolUse hook having fired).
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	convKey := "director:" + sess.ID
	windowID := "win-timeout-" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/tmp/fake-timeout-"+sess.ID+".jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	synthID := "orcha-synth-neverresolves"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + synthID + `","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{{
		Role:         "tool_call",
		ToolName:     "AskUserQuestion",
		ToolCallID:   synthID,
		PayloadJSON:  synthPayload,
		RenderedText: "AskUserQuestion",
		Ts:           time.Now(),
	}}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	body := `{"request_id":"` + synthID + `","questions":[{"multiSelect":false,"options":["A"]}],"answers":[{"selectedOptions":["A"],"customText":""}]}`
	req := httptest.NewRequest(http.MethodPost,
		"/api/director/sessions/"+sess.ID+"/answer-question",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504 (timeout, synth never resolved); body: %s", rr.Code, rr.Body.String())
	}

	// Status must remain "attention" — the web UI must keep the question visible.
	sess2, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if sess2.Status != "attention" {
		t.Errorf("session status = %q after 504, want %q (attention preserved)", sess2.Status, "attention")
	}
}

// TestDirectorUpdateSession_InvalidJSON verifies 400 for a malformed body.
func TestDirectorUpdateSession_InvalidJSON(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	sess, err := store.Create(context.Background(), "claude", false, "", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	mux := buildDirectorMux(reg, store, newStubRuntime(store))

	req := httptest.NewRequest(http.MethodPatch, "/api/director/sessions/"+sess.ID,
		strings.NewReader(`not json`))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

// ─── sanitizeTitle unit tests ──────────────────────────────────────────────────

func TestSanitizeTitle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "plain", input: "Fix login bug", want: "Fix login bug"},
		{name: "double_quotes", input: `"Fix login bug"`, want: "Fix login bug"},
		{name: "single_quotes", input: `'Fix login bug'`, want: "Fix login bug"},
		{name: "backticks", input: "`Fix login bug`", want: "Fix login bug"},
		{name: "title_prefix", input: "Title: Fix login bug", want: "Fix login bug"},
		{name: "extra_whitespace", input: "  Fix   login  bug  ", want: "Fix login bug"},
		{name: "blank", input: "   ", want: ""},
		{name: "empty", input: "", want: ""},
		{name: "truncate_exact_20", input: "12345678901234567890XYZ", want: "12345678901234567890"},
		{name: "exactly_20_runes", input: "12345678901234567890", want: "12345678901234567890"},
		// "Hi " = 3 runes, so 17 emoji fill the remaining 17 slots to reach 20 total.
		{name: "multibyte_emoji_truncate", input: "Hi 🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉", want: "Hi 🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeTitle(tc.input)
			if got != tc.want {
				t.Errorf("sanitizeTitle(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if len([]rune(got)) > 20 {
				t.Errorf("sanitizeTitle(%q) rune length %d > 20", tc.input, len([]rune(got)))
			}
		})
	}
}

// ─── create handler + LLM title generation integration tests ──────────────────

func buildLLMTitleServer(t *testing.T, response string) (*httptest.Server, *llm.Client) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := `{"choices":[{"message":{"role":"assistant","content":"` + response + `"}}]}`
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	return srv, llm.New(srv.URL, "test-model")
}

func createDirectorSession(t *testing.T, mux *http.ServeMux, prompt string) directorSessionJSON {
	t.Helper()
	body := `{"agent_name":"claude","plan_mode":false,"prompt":"` + prompt + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create session: status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	var sess directorSessionJSON
	if err := json.NewDecoder(rr.Body).Decode(&sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	return sess
}

func TestDirectorCreate_TitleGeneratedWhenLLMReachable(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	_, client := buildLLMTitleServer(t, "Refactor Auth")

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, client, "", BuildInfo{})

	sess := createDirectorSession(t, mux, "refactor the auth module")

	// Poll for the title update with a short deadline.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		current, err := store.Get(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("store.Get: %v", err)
		}
		if current.Label == "Refactor Auth" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	current, _ := store.Get(context.Background(), sess.ID)
	t.Errorf("label = %q, want %q after title generation", current.Label, "Refactor Auth")
}

func TestDirectorCreate_TitleNotOverriddenWhenPreRenamed(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}

	// Use a slow LLM server so we can rename the session before the title arrives.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Generated Title"}}]}`))
	}))
	t.Cleanup(slowSrv.Close)
	client := llm.New(slowSrv.URL, "test-model")

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, client, "", BuildInfo{})

	sess := createDirectorSession(t, mux, "do something")

	// Rename the session immediately, before the LLM responds.
	const customLabel = "My Custom Name"
	if err := store.UpdateLabel(context.Background(), sess.ID, customLabel); err != nil {
		t.Fatalf("UpdateLabel: %v", err)
	}

	// Wait long enough for the goroutine to complete.
	time.Sleep(400 * time.Millisecond)

	current, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if current.Label != customLabel {
		t.Errorf("label = %q, want custom label %q (LLM must not override user rename)", current.Label, customLabel)
	}
}

// newStaleAttentionSession creates a session persisted at "attention" for
// reconcile-fallback tests.
func newStaleAttentionSession(t *testing.T, store *directorsess.Store) directorsess.Session {
	t.Helper()
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}
	sess, err = store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	return sess
}

// listWindowStatus runs GET /api/director/sessions and returns the
// windowStatus reported for sessionID.
func listWindowStatus(t *testing.T, mux *http.ServeMux, sessionID string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	for _, s := range resp.Sessions {
		if s.ID == sessionID {
			return s.WindowStatus
		}
	}
	t.Fatalf("session %s not found in list", sessionID)
	return ""
}

// listSessionJSON runs GET /api/director/sessions and returns the full
// decoded entry for sessionID.
func listSessionJSON(t *testing.T, mux *http.ServeMux, sessionID string) directorSessionJSON {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Sessions []directorSessionJSON `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	for _, s := range resp.Sessions {
		if s.ID == sessionID {
			return s
		}
	}
	t.Fatalf("session %s not found in list", sessionID)
	return directorSessionJSON{}
}

// getWindowStatus runs GET /api/director/sessions/{id} and returns the
// windowStatus reported for sessionID.
func getWindowStatus(t *testing.T, mux *http.ServeMux, sessionID string) string {
	t.Helper()
	return getSessionJSON(t, mux, sessionID).WindowStatus
}

// getSessionJSON runs GET /api/director/sessions/{id} and returns the full
// decoded response body.
func getSessionJSON(t *testing.T, mux *http.ServeMux, sessionID string) directorSessionJSON {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/director/sessions/"+sessionID, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp directorSessionJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal get: %v", err)
	}
	return resp
}

// TestComputeWindowStatus_ReconcilesStaleAttention_List verifies AC1 for the
// list endpoint in isolation: a session persisted at "attention" with
// nothing currently justifying it (simulated here by a ReconcileAttention
// that mirrors the real Runtime's decision to clear) is reported as no
// longer "attention" by GET /api/director/sessions, and the persisted
// sessions.status has been updated to "active" — not just the derived
// windowStatus in the response.
func TestComputeWindowStatus_ReconcilesStaleAttention_List(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	rt.reconcileAttentionFunc = func(ctx context.Context, sessionID string) error {
		return store.UpdateStatus(ctx, sessionID, "active")
	}
	mux := buildDirectorMux(reg, store, rt)
	sess := newStaleAttentionSession(t, store)

	entry := listSessionJSON(t, mux, sess.ID)
	if entry.WindowStatus == "attention" {
		t.Errorf("list windowStatus = %q, want not attention (stale flag must self-heal)", entry.WindowStatus)
	}
	if entry.Status == "attention" {
		t.Errorf("list response status = %q, want not attention (same response must reflect the healed persisted status, not just windowStatus)", entry.Status)
	}
	if !rt.reconcileAttentionCalled {
		t.Error("ReconcileAttention was not called by the list handler")
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("persisted status = %q, want %q (reconcile must clear the DB field, not just the response)", got.Status, "active")
	}
}

// TestComputeWindowStatus_ReconcilesStaleAttention_Get verifies AC1 for the
// get endpoint in isolation (a fresh session, never touched by list first),
// so the get handler's own call into ReconcileAttention is what proves the
// self-heal, not a status already cleared by a prior list call.
func TestComputeWindowStatus_ReconcilesStaleAttention_Get(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	rt.reconcileAttentionFunc = func(ctx context.Context, sessionID string) error {
		return store.UpdateStatus(ctx, sessionID, "active")
	}
	mux := buildDirectorMux(reg, store, rt)
	sess := newStaleAttentionSession(t, store)

	entry := getSessionJSON(t, mux, sess.ID)
	if entry.WindowStatus == "attention" {
		t.Errorf("get windowStatus = %q, want not attention (stale flag must self-heal)", entry.WindowStatus)
	}
	if entry.Status == "attention" {
		t.Errorf("get response status = %q, want not attention (same response must reflect the healed persisted status, not just windowStatus)", entry.Status)
	}
	if !rt.reconcileAttentionCalled {
		t.Error("ReconcileAttention was not called by the get handler")
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("persisted status = %q, want %q (reconcile must clear the DB field, not just the response)", got.Status, "active")
	}
}

// TestComputeWindowStatus_PreservesLiveAttention verifies AC2: when
// ReconcileAttention declines to clear the flag because a live condition
// (e.g. an unresolved AskUserQuestion form) still justifies it, both the
// list and get endpoints keep reporting "attention" and the persisted status
// is untouched.
func TestComputeWindowStatus_PreservesLiveAttention(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	rt.reconcileAttentionFunc = func(ctx context.Context, sessionID string) error {
		return nil // no-op: mirrors the real Runtime declining to clear
	}
	mux := buildDirectorMux(reg, store, rt)
	sess := newStaleAttentionSession(t, store)

	if got := listWindowStatus(t, mux, sess.ID); got != "attention" {
		t.Errorf("list windowStatus = %q, want attention (live condition must survive reconcile)", got)
	}
	if got := getWindowStatus(t, mux, sess.ID); got != "attention" {
		t.Errorf("get windowStatus = %q, want attention (live condition must survive reconcile)", got)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("persisted status = %q, want %q (no live condition means no clear, status must stay)", got.Status, "attention")
	}
}

// TestComputeWindowStatus_PreservesFailedReminderAttention_List and _Get
// verify AC3 at the handler level: when ReconcileAttention declines to clear
// because the sticky failed-reminder guard applies (simulated here by a
// no-op reconcile, matching what the real Runtime's lastReminderOutcomeFailed
// branch returns — nil error, no mutation), each endpoint independently
// keeps reporting "attention" and leaves the persisted status untouched. The
// real Runtime.ReconcileAttention decision itself — that a failed
// post_approval_reminder record makes it decline to clear — is covered
// directly in internal/directorsess (TestReconcileAttention_PreservesFailedReminderAttention).
func TestComputeWindowStatus_PreservesFailedReminderAttention_List(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	rt.reconcileAttentionFunc = func(ctx context.Context, sessionID string) error {
		return nil // mirrors lastReminderOutcomeFailed: no-op, nil error
	}
	mux := buildDirectorMux(reg, store, rt)
	sess := newStaleAttentionSession(t, store)

	if got := listWindowStatus(t, mux, sess.ID); got != "attention" {
		t.Errorf("list windowStatus = %q, want attention (sticky failed-reminder attention must survive reconcile)", got)
	}

	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Status != "attention" {
		t.Errorf("persisted status = %q, want %q (no live condition to clear means no mutation)", persisted.Status, "attention")
	}
}

func TestComputeWindowStatus_PreservesFailedReminderAttention_Get(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	rt.reconcileAttentionFunc = func(ctx context.Context, sessionID string) error {
		return nil // mirrors lastReminderOutcomeFailed: no-op, nil error
	}
	mux := buildDirectorMux(reg, store, rt)
	sess := newStaleAttentionSession(t, store)

	if got := getWindowStatus(t, mux, sess.ID); got != "attention" {
		t.Errorf("get windowStatus = %q, want attention (sticky failed-reminder attention must survive reconcile)", got)
	}

	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Status != "attention" {
		t.Errorf("persisted status = %q, want %q (no live condition to clear means no mutation)", persisted.Status, "attention")
	}
}

// TestComputeWindowStatus_ReconcileErrorFallback_List and _Get verify AC4:
// a ReconcileAttention error (e.g. a transient store failure while checking
// for a live condition) must never fail the request or clear the persisted
// status — it degrades to the pre-existing behaviour of honouring whatever
// was already persisted.
func TestComputeWindowStatus_ReconcileErrorFallback_List(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	rt.reconcileAttentionFunc = func(ctx context.Context, sessionID string) error {
		return errors.New("simulated: transient store failure during reconcile")
	}
	mux := buildDirectorMux(reg, store, rt)
	sess := newStaleAttentionSession(t, store)

	if got := listWindowStatus(t, mux, sess.ID); got != "attention" {
		t.Errorf("list windowStatus = %q, want attention (reconcile error must fall back to persisted status)", got)
	}

	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Status != "attention" {
		t.Errorf("persisted status = %q, want %q (a reconcile error must not mutate the DB)", persisted.Status, "attention")
	}
}

func TestComputeWindowStatus_ReconcileErrorFallback_Get(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	rt.reconcileAttentionFunc = func(ctx context.Context, sessionID string) error {
		return errors.New("simulated: transient store failure during reconcile")
	}
	mux := buildDirectorMux(reg, store, rt)
	sess := newStaleAttentionSession(t, store)

	if got := getWindowStatus(t, mux, sess.ID); got != "attention" {
		t.Errorf("get windowStatus = %q, want attention (reconcile error must fall back to persisted status)", got)
	}

	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Status != "attention" {
		t.Errorf("persisted status = %q, want %q (a reconcile error must not mutate the DB)", persisted.Status, "attention")
	}
}

// TestComputeWindowStatus_NilRuntimeFallback verifies AC4's nil rt case
// directly against computeWindowStatus — the function both
// directorListSessionsHandler and directorGetSessionHandler call to derive
// windowStatus. This is exercised at the function level rather than through
// the HTTP handlers: DirectorHandlers itself refuses to register any
// /api/director routes when rt is nil (director.go:398), and the get/list
// handlers separately call other unguarded rt methods for unrelated fields
// (e.g. DetectPendingPrompt), so a real nil DirectorRuntime can only ever
// reach computeWindowStatus's own internal `rt != nil` guard through a
// direct call, never through the live HTTP path.
func TestComputeWindowStatus_NilRuntimeFallback(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	sess := newStaleAttentionSession(t, store)

	got, resolved, _ := computeWindowStatus(context.Background(), store, sess, nil, nil, nil)
	if got != "attention" {
		t.Errorf("windowStatus = %q, want attention (nil runtime must fall back to persisted status)", got)
	}
	if resolved.Status != "attention" {
		t.Errorf("resolved session status = %q, want attention", resolved.Status)
	}

	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Status != "attention" {
		t.Errorf("persisted status = %q, want %q (nil runtime must not mutate the DB)", persisted.Status, "attention")
	}
}

// ─── session kind (director / bug_report) ──────────────────────────────────────

// postDirectorSession posts a raw JSON payload to POST /api/director/sessions
// and returns the status code and decoded response body.
func postDirectorSession(t *testing.T, mux *http.ServeMux, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil && rr.Code == http.StatusCreated {
		t.Fatalf("decode response: %v; body=%s", err, rr.Body.String())
	}
	return rr.Code, resp
}

// TestDirectorCreate_NoKindPromptVerbatim is the regression guard for AC5: a
// request without any kind field must behave exactly as before kinds existed —
// session created (201, kind "director" in the response and the store) and the
// caller's prompt delivered to Spawn verbatim (no attachments, so no markers).
func TestDirectorCreate_NoKindPromptVerbatim(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, "", BuildInfo{Version: "9.9.9-test", Commit: "cafe1234"})

	code, resp := postDirectorSession(t, mux, `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%v", code, resp)
	}
	if resp["kind"] != directorsess.KindDirector {
		t.Errorf("response kind = %v, want director", resp["kind"])
	}

	persisted, err := store.Get(context.Background(), resp["id"].(string))
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Kind != directorsess.KindDirector {
		t.Errorf("stored kind = %q, want director", persisted.Kind)
	}
	if !rt.spawnCalled {
		t.Fatal("Spawn was not called")
	}
	if rt.lastInitialPrompt != "hello" {
		t.Errorf("kickoff prompt = %q, want the caller's prompt verbatim", rt.lastInitialPrompt)
	}
}

// TestDirectorCreate_KindDirectorEquivalentToOmitted verifies AC6: an explicit
// "kind": "director" must be indistinguishable from omitting the field.
func TestDirectorCreate_KindDirectorEquivalentToOmitted(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, "", BuildInfo{})

	code, resp := postDirectorSession(t, mux, `{"agent_name":"claude","plan_mode":false,"prompt":"hello","kind":"director"}`)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%v", code, resp)
	}
	if resp["kind"] != directorsess.KindDirector {
		t.Errorf("response kind = %v, want director", resp["kind"])
	}
	persisted, err := store.Get(context.Background(), resp["id"].(string))
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Kind != directorsess.KindDirector {
		t.Errorf("stored kind = %q, want director", persisted.Kind)
	}
	if rt.lastInitialPrompt != "hello" {
		t.Errorf("kickoff prompt = %q, want the caller's prompt verbatim", rt.lastInitialPrompt)
	}
}

// TestDirectorCreate_BugReportKindRendersTemplate verifies AC7 and AC14: a
// bug_report session persists kind "bug_report", its kickoff prompt handed to
// Spawn is the rendered server-side template — not the caller's raw prompt —
// carrying the submitted context_url, the build version/commit threaded
// through DirectorHandlers, and the caller's prompt as the trailing block.
// The label is left to the default (no synthesis), which the title generator
// may later replace.
func TestDirectorCreate_BugReportKindRendersTemplate(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, "", BuildInfo{Version: "9.9.9-test", Commit: "cafe1234"})

	const desc = "the app crashes when I close the window with two unsaved tabs"
	body := `{"agent_name":"claude","plan_mode":false,"prompt":` + fmt.Sprintf("%q", desc) +
		`,"kind":"bug_report","context_url":"https://dashboard.example/app?tab=director"}`
	code, resp := postDirectorSession(t, mux, body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%v", code, resp)
	}
	if resp["kind"] != directorsess.KindBugReport {
		t.Errorf("response kind = %v, want bug_report", resp["kind"])
	}

	persisted, err := store.Get(context.Background(), resp["id"].(string))
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if persisted.Kind != directorsess.KindBugReport {
		t.Errorf("stored kind = %q, want bug_report", persisted.Kind)
	}
	labelRe := regexp.MustCompile(`^Director · \d{1,2}:\d{2} (AM|PM)$`)
	if !labelRe.MatchString(persisted.Label) {
		t.Errorf("label = %q, want the default label (handler must not synthesise one)", persisted.Label)
	}

	if !rt.spawnCalled {
		t.Fatal("Spawn was not called")
	}
	got := rt.lastInitialPrompt
	if got == desc {
		t.Fatal("kickoff prompt is the caller's raw prompt; want the rendered template")
	}
	// Positions the template puts the substitutions in:
	// - context_url in the "I was on ... when I hit this" sentence,
	// - version and commit together in the build sentence,
	// - the caller's prompt as the trailing block.
	if !strings.Contains(got, "I was on https://dashboard.example/app?tab=director when I hit this") {
		t.Errorf("rendered prompt missing context_url in place; got:\n%s", got)
	}
	if !strings.Contains(got, "orcha 9.9.9-test (commit cafe1234)") {
		t.Errorf("rendered prompt missing version/commit in place; got:\n%s", got)
	}
	if !strings.HasSuffix(got, desc+"\n") {
		t.Errorf("caller's prompt must be the trailing block of the rendered prompt; got:\n%s", got)
	}
	if !strings.Contains(got, "help me debug orcha") {
		t.Errorf("rendered prompt should carry the template's opening line; got:\n%s", got)
	}
}

// TestDirectorCreate_UnknownKindRejected verifies AC8: any kind value other
// than the two recognized ones — including an explicitly spelled empty string,
// which must not silently count as omitted — is a 400 that creates no session
// row and spawns no tmux window.
func TestDirectorCreate_UnknownKindRejected(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, "", BuildInfo{})

	for _, kind := range []string{"agent", "", "BUG_REPORT", "Bug_Report"} {
		body := fmt.Sprintf(`{"agent_name":"claude","plan_mode":false,"prompt":"hi","kind":%q}`, kind)
		code, resp := postDirectorSession(t, mux, body)
		if code != http.StatusBadRequest {
			t.Errorf("kind %q: status = %d, want 400; body=%v", kind, code, resp)
		}
	}
	// A wrong-typed kind (e.g. a number) is also a 400. JSON null is
	// present-but-valueless: json.Unmarshal of null into a string is a no-op,
	// so without an explicit check it would leave the default director kind
	// in place and count as omitted. It is an explicitly supplied value and
	// must be rejected like any other unrecognized kind.
	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hi","kind":5}`
	code, _ := postDirectorSession(t, mux, body)
	if code != http.StatusBadRequest {
		t.Errorf("kind 5: status = %d, want 400", code)
	}
	code, _ = postDirectorSession(t, mux, `{"agent_name":"claude","plan_mode":false,"prompt":"hi","kind":null}`)
	if code != http.StatusBadRequest {
		t.Errorf("kind null: status = %d, want 400", code)
	}

	if rt.spawnCalled {
		t.Error("Spawn was called for a rejected kind; expected zero residue")
	}
	sessions, err := store.List(context.Background(), true)
	if err != nil {
		t.Fatalf("store.List: %v", err)
	}
	if len(sessions) != 0 {
		t.Errorf("session rows created for rejected kinds: %+v", sessions)
	}
}

// TestDirectorCreate_BugReportEmptyContextURL verifies AC9: context_url is a
// cosmetic, optional field — a bug_report request without one still returns
// 201 and the rendered prompt carries the literal "<unknown>" placeholder
// where the URL would have gone.
func TestDirectorCreate_BugReportEmptyContextURL(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}
	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, "", BuildInfo{Version: "9.9.9-test", Commit: "cafe1234"})

	for _, ctxURL := range []string{"absent", "", "   "} {
		body := `{"agent_name":"claude","plan_mode":false,"prompt":"log pane is blank","kind":"bug_report"`
		if ctxURL != "absent" {
			body += `,"context_url":` + fmt.Sprintf("%q", ctxURL)
		}
		body += `}`
		code, resp := postDirectorSession(t, mux, body)
		if code != http.StatusCreated {
			t.Errorf("context_url %q: status = %d, want 201; body=%v", ctxURL, code, resp)
			continue
		}
		if !rt.spawnCalled {
			t.Fatalf("context_url %q: Spawn was not called", ctxURL)
		}
		got := rt.lastInitialPrompt
		if !strings.Contains(got, "I was on <unknown> when I hit this") {
			t.Errorf("context_url %q: rendered prompt missing <unknown> placeholder; got:\n%s", ctxURL, got)
		}
		rt.spawnCalled = false
		rt.lastInitialPrompt = ""
	}
}

// TestDirectorCreate_BugReportTitleGenUsesRawDescription verifies AC13: the
// async LLM title generator is fed the user's raw description, never the
// rendered template — so generated titles reflect the reported bug and not
// the template's boilerplate.
func TestDirectorCreate_BugReportTitleGenUsesRawDescription(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := &stubRuntime{store: store}

	var mu sync.Mutex
	var recorded string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		recorded = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Crash On Close"}}]}`))
	}))
	t.Cleanup(srv.Close)
	client := llm.New(srv.URL, "test-model")

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, client, "", BuildInfo{Version: "9.9.9-test", Commit: "cafe1234"})

	const desc = "the app crashes when I close the window with two unsaved tabs"
	body := `{"agent_name":"claude","plan_mode":false,"prompt":` + fmt.Sprintf("%q", desc) +
		`,"kind":"bug_report","context_url":"https://dashboard.example/app"}`
	code, resp := postDirectorSession(t, mux, body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%v", code, resp)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := recorded
		mu.Unlock()
		if got != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	got := recorded
	mu.Unlock()
	if got == "" {
		t.Fatal("title generator was never called")
	}
	if !strings.Contains(got, desc) {
		t.Errorf("title generator payload missing the raw description; got:\n%s", got)
	}
	if strings.Contains(got, "help me debug orcha") || strings.Contains(got, "https://dashboard.example/app") {
		t.Errorf("title generator payload must be the raw description, not the rendered template; got:\n%s", got)
	}
}
