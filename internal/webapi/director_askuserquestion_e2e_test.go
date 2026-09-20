// TestDirectorAnswerQuestion_HTTPHandlerEndToEnd is the env-gated end-to-end
// regression test for orcha-gc7rr: the existing AskUserQuestion integration
// suite in internal/directorsess drives a real Claude runtime + real tmux but
// answers by calling rt.AnswerQuestion directly, so it never exercises
// directorAnswerQuestionHandler's post-submit verification — the exact
// boundary where the Claude Code 2.1.217 tool-result format-drift false-422
// bug (fixed by orcha-yfsgv) lived.
//
// This test crosses the full runtime -> JSONL ingest -> webapi handler
// boundary in one flow:
//  1. A real Claude runtime (real tmux, real `claude` CLI) is driven to render
//     a 2-question single-select AskUserQuestion form.
//  2. A PreToolUse hook (configured via .claude/settings.json, curling this
//     test's own httptest server) fires the *real* directorPreToolUseHookHandler,
//     exactly as the orcha daemon's hook script would. This is not optional
//     scaffolding: Claude Code does not write the AskUserQuestion tool_use line
//     to its JSONL transcript until the tool_result is also available (i.e. the
//     form has been answered), so the pending request_id used by the real UI
//     always comes from this hook's synthesized row, never from JSONL alone.
//  3. A real conversation.Ingester tails the live Claude JSONL transcript in
//     the background — exactly as the orcha daemon does — so the eventual
//     structured tool_result (including toolUseResult.answers) lands in the
//     same conversation.Store the handler reads from.
//  4. The answer is submitted by POSTing to
//     /api/director/sessions/{id}/answer-question through the real
//     http.ServeMux built by DirectorHandlers — never by calling
//     rt.AnswerQuestion directly.
//
// "Session no longer in attention" is checked via the same computeWindowStatus
// path the sidebar UI uses (GET /api/director/sessions), which derives
// "attention" from convStore.FindPendingAskUserQuestionID — so the pre-answer
// check is a real, non-vacuous "this is currently pending" assertion, and the
// post-answer check confirms the real transition.
//
// Gated behind TEST_CLAUDE_QUESTIONS=1 (same gate as
// internal/directorsess/runtime_askuserquestion_integration_test.go) and
// skipped when tmux or the claude CLI are not on PATH. Runs an isolated tmux
// server (unique socket + session name) and isolated temp directories for
// every stateful component — never the developer's live tmux/daemon.
package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/projecthook"
	"orcha/internal/tmux"
)

// askUserQuestion2QAnswerHTTPPrompt asks Claude for exactly 2 single-select
// questions plus a third multi-select question, all with fixed
// header/question/option text, mirroring the exact-value prompt pattern
// already validated in
// internal/directorsess/runtime_askuserquestion_integration_test.go (e.g.
// askUserQuestion3QSingleSelectPrompt) — Claude reliably places verbatim
// field values into the AskUserQuestion tool input, so specs can be hardcoded
// rather than intercepted from the tool_input payload.
//
// The third question (bd orcha-b6kqbh) exists to prove — over the real HTTP
// answer-question endpoint and a real Claude runtime, not just mocked HTTP or
// a direct rt.AnswerQuestion call — that a multi-select answer carrying BOTH
// an authored selection and custom text round-trips end to end. Reusing this
// same invocation instead of a second one avoids doubling the runtime of an
// already-slow, real-Claude-driven test.
const askUserQuestion2QAnswerHTTPPrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly 3 questions via AskUserQuestions, using these exact header and question values:
1/ (single-select radio) header: "Format", question: "Which format do you want?", options: JSON, YAML
2/ (single-select radio) header: "Notes", question: "Any additional notes?", options: Short, Detailed — include an Other free-text option so users can type custom notes
3/ (multi-select checkbox) header: "Colors", question: "Which colors do you like?", options: Red, Blue — include an Other free-text option so users can type custom notes
After I answer, write a file named "answerhttp" with exactly 3 lines (one per question answer, comma-separating every selected option and any custom text you typed for question 3, no spaces after commas). For custom notes, write the exact text the user typed.`

// newIsolatedTmuxClientForHTTPAUQ creates a tmux.Client using an isolated
// socket (mirroring newIsolatedTmuxClientForInteg in
// internal/directorsess/runtime_integration_test.go) with conversation
// capture wired to convStore. Skips the test if tmux is not installed.
func newIsolatedTmuxClientForHTTPAUQ(t *testing.T, captureRootDir string, convStore *conversation.Store) *tmux.Client {
	t.Helper()

	binary, lookErr := exec.LookPath("tmux")
	if lookErr != nil {
		t.Skipf("tmux not installed: %v", lookErr)
	}

	dir, err := os.MkdirTemp("", "orcha-webapi-auq-http-")
	if err != nil {
		t.Fatalf("mkdir temp socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		full := append([]string{"-S", socket}, args...)
		cmd := exec.CommandContext(ctx, binary, full...)
		out, err := cmd.Output()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && len(exitErr.Stderr) == 0 {
				exitErr.Stderr = out
			}
			return out, err
		}
		return out, nil
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = runner(ctx, "kill-server")
	})

	return tmux.New(tmux.WithRunner(runner), tmux.WithConversationCapture(captureRootDir, convStore, nil))
}

// writeAUQPreToolUseHookSettings writes tmpDir/.claude/settings.json so Claude
// Code fires the PreToolUse hook on every AskUserQuestion tool call, curling
// the raw hook payload (delivered on stdin) to hookURL — the real
// directorPreToolUseHookHandler endpoint on this test's httptest server. This
// mirrors production: the orcha daemon's hook script forwards Claude Code's
// PreToolUse payload to exactly this endpoint.
func writeAUQPreToolUseHookSettings(t *testing.T, tmpDir, hookURL string) {
	t.Helper()
	claudeDir := filepath.Join(tmpDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	hookCmd := fmt.Sprintf(
		"curl -s -X POST %s -H 'Content-Type: application/json' --data-binary @-",
		hookURL,
	)
	settings := fmt.Sprintf(
		`{"hooks":{"PreToolUse":[{"hooks":[{"command":%s,"type":"command"}],"matcher":"AskUserQuestion"}]}}`,
		strconv.Quote(hookCmd),
	)
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
}

func pollUntilHTTPAUQ(t *testing.T, timeout time.Duration, fn func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		ok, detail := fn()
		if ok {
			return
		}
		last = detail
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s; last detail:\n%s", timeout, last)
}

func waitForClaudeInputPromptHTTPAUQ(t *testing.T, ctx context.Context, client *tmux.Client, session, window string, timeout time.Duration) {
	t.Helper()
	pollUntilHTTPAUQ(t, timeout, func() (bool, string) {
		pane, err := client.CapturePane(ctx, session, window, 30)
		if err != nil {
			return false, "CapturePane: " + err.Error()
		}
		if strings.Contains(pane, "❯") || strings.Contains(pane, ">") {
			return true, ""
		}
		return false, pane
	})
}

func waitForFileHTTPAUQ(t *testing.T, ctx context.Context, client *tmux.Client, session, window, path string, timeout time.Duration) {
	t.Helper()
	pollUntilHTTPAUQ(t, timeout, func() (bool, string) {
		if _, err := os.Stat(path); err == nil {
			return true, ""
		} else if !os.IsNotExist(err) {
			return false, "Stat: " + err.Error()
		}
		pane, err := client.CapturePane(ctx, session, window, 30)
		if err != nil {
			return false, path + " does not exist; CapturePane: " + err.Error()
		}
		return false, path + " does not exist; pane:\n" + pane
	})
}

// auqHTTPToolResultEnv mirrors askUserQuestionToolResultEnv (director.go) for
// this test's independent assertion against the raw persisted tool_result —
// the test must not rely solely on the handler's own internal comparison to
// judge success.
type auqHTTPToolResultEnv struct {
	ToolUseResult struct {
		Answers map[string]string `json:"answers"`
	} `json:"toolUseResult"`
}

// directorSessionsListResponse mirrors the JSON shape written by
// directorListSessionsHandler.
type directorSessionsListResponse struct {
	Sessions []directorSessionJSON `json:"sessions"`
}

// fetchWindowStatus GETs /api/director/sessions through serverURL and returns
// the windowStatus field for sessionID, mirroring exactly what the sidebar UI
// reads to decide whether a session needs attention.
func fetchWindowStatus(t *testing.T, serverURL, sessionID string) string {
	t.Helper()
	resp, err := http.Get(serverURL + "/api/director/sessions")
	if err != nil {
		t.Fatalf("GET sessions: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET sessions status = %d, want 200", resp.StatusCode)
	}
	var out directorSessionsListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode sessions list: %v", err)
	}
	for _, s := range out.Sessions {
		if s.ID == sessionID {
			return s.WindowStatus
		}
	}
	t.Fatalf("session %q not found in GET /api/director/sessions response", sessionID)
	return ""
}

// fetchDirectorSession GETs /api/director/sessions/{id} through serverURL and
// decodes the full directorSessionJSON — used to assert the key UI invariant
// that a generic pendingPrompt is never exposed while an AskUserQuestion form
// is on screen (bd orcha-4p046x).
func fetchDirectorSession(t *testing.T, serverURL, sessionID string) directorSessionJSON {
	t.Helper()
	resp, err := http.Get(serverURL + "/api/director/sessions/" + sessionID)
	if err != nil {
		t.Fatalf("GET session: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET session status = %d, want 200", resp.StatusCode)
	}
	var out directorSessionJSON
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	return out
}

// directorMessagesListResponse mirrors the JSON shape written by
// directorGetMessagesHandler.
type directorMessagesListResponse struct {
	Messages []directorMessageJSON `json:"messages"`
}

// fetchDirectorMessages GETs /api/director/sessions/{id}/messages through
// serverURL and decodes the full message list.
func fetchDirectorMessages(t *testing.T, serverURL, sessionID string) []directorMessageJSON {
	t.Helper()
	resp, err := http.Get(serverURL + "/api/director/sessions/" + sessionID + "/messages?limit=1000")
	if err != nil {
		t.Fatalf("GET messages: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET messages status = %d, want 200", resp.StatusCode)
	}
	var out directorMessagesListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	return out.Messages
}

// auqToolCallContentBlock and auqToolCallEnvelope decode the payload_json shape
// buildSyntheticToolCallPayload writes for a tool_call row (director.go):
// {"type":"assistant","message":{"content":[{"type":"tool_use","id":...,"name":...,"input":...}]}}.
type auqToolCallContentBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}
type auqToolCallEnvelope struct {
	Message struct {
		Content []auqToolCallContentBlock `json:"content"`
	} `json:"message"`
}

// auqToolResultContentBlock decodes the tool_result envelope shape ingested
// from the real Claude JSONL transcript: {"message":{"content":[{"type":"tool_result","tool_use_id":...}]}}.
type auqToolResultContentBlock struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
}
type auqToolResultEnvelope struct {
	Message struct {
		Content []auqToolResultContentBlock `json:"content"`
	} `json:"message"`
}

// auqQuestionOptionInput and auqQuestionInput decode the AskUserQuestion tool
// input's questions[] payload, e.g.
// {"questions":[{"header":"Format","question":"...","multiSelect":false,"options":[{"label":"JSON"},{"label":"YAML"}]}]}.
type auqQuestionOptionInput struct {
	Label string `json:"label"`
}
type auqQuestionInput struct {
	Header      string                   `json:"header"`
	Question    string                   `json:"question"`
	MultiSelect bool                     `json:"multiSelect"`
	Options     []auqQuestionOptionInput `json:"options"`
}
type auqToolInputQuestions struct {
	Questions []auqQuestionInput `json:"questions"`
}

// findUnresolvedAskUserQuestionToolCalls scans messages (as returned by
// fetchDirectorMessages) for AskUserQuestion tool_call rows that have no
// matching tool_result row — i.e. the pending row the dashboard's AUQ widget
// is driven from. Asserting this directly against the messages endpoint (not
// merely via computeWindowStatus) is the non-vacuous check this card exists
// to add: it proves the complete questions[] payload the widget would render,
// not just that "something" is pending.
func findUnresolvedAskUserQuestionToolCalls(t *testing.T, messages []directorMessageJSON) []auqToolInputQuestions {
	t.Helper()

	resolved := make(map[string]bool)
	for _, m := range messages {
		if m.Type != "tool_result" {
			continue
		}
		var env auqToolResultEnvelope
		if err := json.Unmarshal(m.Payload, &env); err != nil {
			continue
		}
		for _, b := range env.Message.Content {
			if b.Type == "tool_result" && b.ToolUseID != "" {
				resolved[b.ToolUseID] = true
			}
		}
	}

	var pending []auqToolInputQuestions
	for _, m := range messages {
		if m.Type != "tool_call" {
			continue
		}
		var env auqToolCallEnvelope
		if err := json.Unmarshal(m.Payload, &env); err != nil {
			continue
		}
		for _, b := range env.Message.Content {
			if b.Type != "tool_use" || b.Name != "AskUserQuestion" {
				continue
			}
			if resolved[b.ID] {
				continue
			}
			var input auqToolInputQuestions
			if err := json.Unmarshal(b.Input, &input); err != nil {
				t.Fatalf("unmarshal AskUserQuestion tool_call input: %v; raw=%s", err, b.Input)
			}
			pending = append(pending, input)
		}
	}
	return pending
}

// buildOrchaBinaryForAUQHook compiles the real cmd/orcha entrypoint into a
// fresh temp directory and returns its absolute path. Used by the
// managed-hook variant of the AskUserQuestion HTTP e2e test so the hook
// command Claude Code actually executes is the real `orcha hook pretooluse`
// codepath, not a curl substitute. Per bd orcha-4p046x AC4, when the binary
// cannot be produced the test must skip with an explicit message rather than
// silently falling back to the curl hook — the caller is responsible for
// calling t.Skipf, not this helper, so it returns an error.
func buildOrchaBinaryForAUQHook(t *testing.T) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		return "", fmt.Errorf("go toolchain not in PATH: %w", err)
	}
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "orcha")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "orcha/cmd/orcha")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build orcha/cmd/orcha: %w\n%s", err, out)
	}
	return binPath, nil
}

// runDirectorAnswerQuestionHTTPEndToEnd is the shared body for the AUQ HTTP
// end-to-end regression test. When useManagedHook is false, the hook is a
// direct curl substitute (writeAUQPreToolUseHookSettings) exercising the
// handler contract as a fast path. When true, the hook is installed via
// projecthook.EnsureAskUserQuestionHook against a real, freshly built orcha
// binary and ORCHA_WEB_ADDR is set in the Claude window's environment, so the
// test exercises the real `orcha hook pretooluse` invocation end-to-end
// (bd orcha-4p046x item 2) instead of substituting the curl hook. Both
// variants are kept side by side: the curl hook remains a legitimate fast
// path for the handler contract, while this variant is the only one that
// proves the managed hook itself works.
func runDirectorAnswerQuestionHTTPEndToEnd(t *testing.T, useManagedHook bool) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion HTTP end-to-end test")
	}
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skipf("claude CLI not installed: %v", err)
	}

	// Claude Code resolves its cwd through macOS's /var/folders -> /private/var/folders
	// symlink before recording it in the JSONL transcript, but the JSONL discovery
	// path (conversation.claudeAdapter.Discover) compares against the cwd exactly as
	// given, unresolved. Resolve up front so discovery's string-equality check
	// against the JSONL "cwd" field actually matches.
	tmpDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(tmpDir): %v", err)
	}
	convStore, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("conversation.Open: %v", err)
	}
	t.Cleanup(func() { _ = convStore.Close() })

	tmuxSession := "orcha-auq-http-e2e"
	if useManagedHook {
		tmuxSession = "orcha-auq-http-e2e-managed"
	}
	client := newIsolatedTmuxClientForHTTPAUQ(t, tmpDir, convStore)
	ctx := context.Background()

	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := directorsess.NewRuntime(store, client, reg, tmuxSession, tmpDir, "", convStore)

	// Build the real webapi mux (same DirectorHandlers wiring the daemon uses)
	// behind an httptest server so the POST in this test goes through actual
	// HTTP transport, not an in-process ServeHTTP call.
	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, convStore, rt, nil, nil, nil, "", BuildInfo{})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	var windowEnv map[string]string
	if useManagedHook {
		binPath, buildErr := buildOrchaBinaryForAUQHook(t)
		if buildErr != nil {
			t.Skipf("cannot build orcha binary for managed-hook variant: %v", buildErr)
		}
		settingsPath := filepath.Join(tmpDir, ".claude", "settings.json")
		if err := projecthook.EnsureAskUserQuestionHook(settingsPath, binPath); err != nil {
			t.Fatalf("EnsureAskUserQuestionHook: %v", err)
		}
		// The hook subprocess (orcha hook pretooluse) has no access to this
		// test's in-process httptest server address other than through the
		// environment — mirroring how the daemon injects ORCHA_WEB_ADDR into
		// the director pane in production (cmd/orcha/hook.go daemonURLForProject).
		windowEnv = map[string]string{"ORCHA_WEB_ADDR": server.Listener.Addr().String()}
	} else {
		writeAUQPreToolUseHookSettings(t, tmpDir, server.URL+"/api/director/hook/pretooluse")
	}

	// Start a real conversation.Ingester so the live Claude JSONL transcript is
	// continuously tailed into convStore, exactly as the orcha daemon does.
	ingestCtx, cancelIngest := context.WithCancel(context.Background())
	t.Cleanup(cancelIngest)
	ingester := conversation.NewIngester(convStore, 200*time.Millisecond)
	go func() { _ = ingester.Run(ingestCtx) }()

	// Sample captureBaseline BEFORE creating the window, mirroring
	// Runtime.Spawn, so Claude JSONL discovery does not reject files written
	// before RegisterWindowCapture returns.
	captureBaseline := time.Now()

	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-http-e2e", tmpDir,
		[]string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, windowEnv)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	sess, err := store.Create(ctx, "claude", false, "auq-http-e2e", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	convKey := "director:" + sess.ID
	client.RegisterWindowCapture(ctx, tmuxSession, windowName, agentruntime.Claude, convKey,
		"Director "+sess.ID, "HTTP AUQ e2e session "+sess.ID, tmpDir, captureBaseline, "")

	waitForClaudeInputPromptHTTPAUQ(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestion2QAnswerHTTPPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	// Wait for the AskUserQuestion form to render.
	pollUntilHTTPAUQ(t, 60*time.Second, func() (bool, string) {
		ok, derr := rt.DetectAskUserQuestionForm(ctx, sess.ID)
		if derr != nil {
			return false, "DetectAskUserQuestionForm: " + derr.Error()
		}
		if ok {
			return true, ""
		}
		pane, perr := client.CapturePane(ctx, tmuxSession, windowName, 30)
		if perr != nil {
			return false, "AskUserQuestion form not detected; CapturePane: " + perr.Error()
		}
		return false, "AskUserQuestion form not detected; pane:\n" + pane
	})

	// Find the pending AskUserQuestion request_id the same way the real UI
	// would: via the pending row the PreToolUse hook synthesized (see the
	// package doc comment above — the real JSONL tool_use line for
	// AskUserQuestion is not written until the tool_result is also available).
	var requestID string
	pollUntilHTTPAUQ(t, 30*time.Second, func() (bool, string) {
		id, found, ferr := convStore.FindPendingAskUserQuestionID(ctx, convKey)
		if ferr != nil {
			return false, "FindPendingAskUserQuestionID: " + ferr.Error()
		}
		if !found {
			return false, "no pending AskUserQuestion row yet"
		}
		requestID = id
		return true, ""
	})

	// Non-vacuous pre-check: computeWindowStatus (the same path the sidebar UI
	// uses) must already report "attention" from the pending tool_call row
	// before we answer, so the post-answer check below is a real transition.
	if got := fetchWindowStatus(t, server.URL, sess.ID); got != "attention" {
		t.Fatalf("windowStatus = %q before answering, want %q", got, "attention")
	}

	// AC1: the key UI invariant this card exists to protect — while the AUQ
	// form is on screen, GET /api/director/sessions/{id} must never expose a
	// generic pendingPrompt. Before orcha-epuw7a, a naive parser could
	// misclassify the AUQ form's numbered-cursor-block shape as a per-tool
	// permission dialog here.
	if sessJSON := fetchDirectorSession(t, server.URL, sess.ID); sessJSON.PendingPrompt != nil {
		t.Fatalf("pendingPrompt = %+v while AskUserQuestion form is active, want nil", sessJSON.PendingPrompt)
	}

	// AC2: exactly one unresolved AskUserQuestion tool_call row must be
	// visible via the messages endpoint, carrying the complete questions[]
	// payload (every question, every option — not just the first tab).
	expectedQuestions := []struct {
		header, question string
		options          []string
		multiSelect      bool
	}{
		{"Format", "Which format do you want?", []string{"JSON", "YAML"}, false},
		{"Notes", "Any additional notes?", []string{"Short", "Detailed"}, false},
		{"Colors", "Which colors do you like?", []string{"Red", "Blue"}, true},
	}
	pending := findUnresolvedAskUserQuestionToolCalls(t, fetchDirectorMessages(t, server.URL, sess.ID))
	if len(pending) != 1 {
		t.Fatalf("unresolved AskUserQuestion tool_call rows = %d, want exactly 1; rows=%+v", len(pending), pending)
	}
	gotQuestions := pending[0].Questions
	if len(gotQuestions) != len(expectedQuestions) {
		t.Fatalf("tool_call questions[] has %d entries, want %d (all questions, not just the first tab): %+v",
			len(gotQuestions), len(expectedQuestions), gotQuestions)
	}
	for i, want := range expectedQuestions {
		got := gotQuestions[i]
		if got.Header != want.header {
			t.Errorf("questions[%d].header = %q, want %q", i, got.Header, want.header)
		}
		if got.Question != want.question {
			t.Errorf("questions[%d].question = %q, want %q", i, got.Question, want.question)
		}
		if got.MultiSelect != want.multiSelect {
			t.Errorf("questions[%d].multiSelect = %v, want %v", i, got.MultiSelect, want.multiSelect)
		}
		if len(got.Options) < len(want.options) {
			t.Fatalf("questions[%d].options = %+v, want at least %v", i, got.Options, want.options)
		}
		for j, wantLabel := range want.options {
			if got.Options[j].Label != wantLabel {
				t.Errorf("questions[%d].options[%d].label = %q, want %q", i, j, got.Options[j].Label, wantLabel)
			}
		}
	}

	specs := []directorsess.QuestionSpec{
		{Header: "Format", Question: "Which format do you want?", MultiSelect: false, Options: []string{"JSON", "YAML"}},
		{Header: "Notes", Question: "Any additional notes?", MultiSelect: false, Options: []string{"Short", "Detailed"}},
		{Header: "Colors", Question: "Which colors do you like?", MultiSelect: true, Options: []string{"Red", "Blue"}},
	}
	const customNotes = "please double-check the retry backoff before merging"
	const colorsCustomText = "and also a dash of Purple"
	answers := []directorsess.AnswerEntry{
		{SelectedOptions: []string{"YAML"}},
		{CustomText: customNotes},
		{SelectedOptions: []string{"Red"}, CustomText: colorsCustomText},
	}

	reqBody := struct {
		RequestID string                      `json:"request_id"`
		Questions []directorsess.QuestionSpec `json:"questions"`
		Answers   []directorsess.AnswerEntry  `json:"answers"`
	}{
		RequestID: requestID,
		Questions: specs,
		Answers:   answers,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}

	// Submit through the real HTTP handler — NOT rt.AnswerQuestion directly.
	resp, err := http.Post(server.URL+"/api/director/sessions/"+sess.ID+"/answer-question",
		"application/json", bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("POST answer-question: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		var errBody bytes.Buffer
		_, _ = errBody.ReadFrom(resp.Body)
		if pane, perr := client.CapturePane(ctx, tmuxSession, windowName, 30); perr == nil {
			t.Logf("pane after non-204 response:\n%s", pane)
		}
		t.Fatalf("POST answer-question status = %d, want 204; body=%s", resp.StatusCode, errBody.String())
	}

	// AC: session must no longer be in "attention" after a successful answer.
	if got := fetchWindowStatus(t, server.URL, sess.ID); got == "attention" {
		t.Fatalf("windowStatus still %q after 204 response from answer-question", "attention")
	}

	// AC: recorded structured answers (toolUseResult.answers) must exactly
	// match the request. Poll GetToolResultPayload directly rather than
	// trusting only the handler's own internal mismatch check.
	//
	// requestID may be a synth ID (orcha-synth-...) synthesized by the
	// PreToolUse hook before JSONL dedup rewrote the row to the real toolu_*;
	// GetLatestResolvedAUQToolCallID resolves to whichever ID the tool_result
	// actually landed under, exactly as pollForSynthAwareToolResult does in
	// the real handler.
	var resolvedID string
	var recorded map[string]string
	pollUntilHTTPAUQ(t, 30*time.Second, func() (bool, string) {
		id, found, rerr := convStore.GetLatestResolvedAUQToolCallID(ctx, convKey)
		if rerr != nil {
			return false, "GetLatestResolvedAUQToolCallID: " + rerr.Error()
		}
		if !found {
			return false, "no resolved AskUserQuestion tool_result yet"
		}
		resolvedID = id
		payload, found, gerr := convStore.GetToolResultPayload(ctx, convKey, resolvedID)
		if gerr != nil {
			return false, "GetToolResultPayload: " + gerr.Error()
		}
		if !found {
			return false, "no tool_result recorded yet for " + resolvedID
		}
		var env auqHTTPToolResultEnv
		if err := json.Unmarshal([]byte(payload), &env); err != nil {
			return false, "unmarshal tool_result payload: " + err.Error()
		}
		if env.ToolUseResult.Answers == nil {
			return false, "toolUseResult.answers not present yet in payload:\n" + payload
		}
		recorded = env.ToolUseResult.Answers
		return true, ""
	})

	if got, want := recorded[specs[0].Question], "YAML"; got != want {
		t.Errorf("recorded answer for %q = %q, want %q", specs[0].Question, got, want)
	}
	if got, want := strings.TrimSpace(recorded[specs[1].Question]), customNotes; got != want {
		t.Errorf("recorded answer for %q = %q, want %q", specs[1].Question, got, want)
	}
	// The multi-select question's recorded value is composed by the real
	// AskUserQuestion TUI from both the authored selection and the custom
	// text (e.g. "Red, and also a dash of Purple") — its exact join format is
	// not part of orcha's contract, so this asserts both pieces survive
	// rather than a specific string shape, mirroring
	// TestAnswerQuestionMultiSelectCustomTextLive in internal/directorsess.
	gotColors, ok := recorded[specs[2].Question]
	if !ok {
		t.Fatalf("toolUseResult.answers missing entry for %q; answers: %+v", specs[2].Question, recorded)
	}
	if !strings.Contains(gotColors, "Red") || !strings.Contains(gotColors, colorsCustomText) {
		t.Errorf("recorded answer for %q = %q, want it to contain both %q and %q", specs[2].Question, gotColors, "Red", colorsCustomText)
	}

	// The checks above only look up the expected keys, so a toolUseResult.answers
	// map carrying an extra/stale entry (e.g. leftover from a prior question in the
	// same session, or a key typo) would still pass them silently. Assert the key
	// set is exactly the 3 expected questions, and — for the two questions whose
	// recorded value has a known exact shape — compare those values for exact
	// equality too, so no extra, missing, or misnamed key survives.
	normalizedRecorded := make(map[string]string, len(recorded))
	for k, v := range recorded {
		normalizedRecorded[k] = strings.TrimSpace(v)
	}
	wantKeys := map[string]bool{specs[0].Question: true, specs[1].Question: true, specs[2].Question: true}
	gotKeys := make(map[string]bool, len(normalizedRecorded))
	for k := range normalizedRecorded {
		gotKeys[k] = true
	}
	if !maps.Equal(gotKeys, wantKeys) {
		t.Errorf("toolUseResult.answers keys = %v, want exactly %v", gotKeys, wantKeys)
	}
	wantExactRecorded := map[string]string{
		specs[0].Question: "YAML",
		specs[1].Question: customNotes,
	}
	for q, want := range wantExactRecorded {
		if got := normalizedRecorded[q]; got != want {
			t.Errorf("toolUseResult.answers[%q] = %q, want exactly %q", q, got, want)
		}
	}

	// Extra end-to-end confidence: Claude should have continued past the
	// AskUserQuestion call and written the answer file it was asked to write.
	answerPath := filepath.Join(tmpDir, "answerhttp")
	waitForFileHTTPAUQ(t, ctx, client, tmuxSession, windowName, answerPath, 120*time.Second)

	answerBytes, err := os.ReadFile(answerPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(answerBytes)), "\n")
	if len(lines) < 3 {
		t.Fatalf("answerhttp has %d lines, want at least 3; content:\n%s", len(lines), string(answerBytes))
	}
	if !strings.Contains(strings.ToLower(lines[0]), "yaml") {
		t.Errorf("answerhttp line 1 = %q, want it to contain %q", lines[0], "yaml")
	}
	if !strings.Contains(lines[1], customNotes) {
		t.Errorf("answerhttp line 2 = %q, want it to contain %q", lines[1], customNotes)
	}
	if !strings.Contains(lines[2], "Red") || !strings.Contains(lines[2], colorsCustomText) {
		t.Errorf("answerhttp line 3 = %q, want it to contain both %q and %q", lines[2], "Red", colorsCustomText)
	}
}

// TestDirectorAnswerQuestion_HTTPHandlerEndToEnd is the fast-path variant:
// the PreToolUse hook is a direct curl substitute exercising the handler
// contract, as documented in the package doc comment above.
func TestDirectorAnswerQuestion_HTTPHandlerEndToEnd(t *testing.T) {
	runDirectorAnswerQuestionHTTPEndToEnd(t, false)
}

// TestDirectorAnswerQuestion_HTTPHandlerEndToEnd_ManagedHook is the
// production-shaped variant (bd orcha-4p046x item 2): the PreToolUse hook is
// installed via projecthook.EnsureAskUserQuestionHook against a real orcha
// binary built for this test, so Claude Code actually invokes
// `orcha hook pretooluse` — the exact codepath production runs — instead of
// a curl substitute. If the binary cannot be built, the test skips with an
// explicit message; it never silently falls back to the curl hook.
func TestDirectorAnswerQuestion_HTTPHandlerEndToEnd_ManagedHook(t *testing.T) {
	runDirectorAnswerQuestionHTTPEndToEnd(t, true)
}

// TestDirectorCreate_StaleOrMissingHook_NeverExposesAUQAsGenericPrompt covers
// bd orcha-4p046x item 3: when the project's .claude/settings.json points the
// managed PreToolUse hook at a nonexistent orcha path (or omits it entirely),
// director spawn must be refused with the actionable orcha-528481 error
// before any tmux window — and therefore before any pane an AUQ-vs-generic-
// permission misclassification could occur against — ever exists. Gated
// behind TEST_CLAUDE_QUESTIONS per this card's design decision that all new
// tests here stay env-gated, even though (unlike the tests above) this one
// needs neither tmux nor the claude CLI.
func TestDirectorCreate_StaleOrMissingHook_NeverExposesAUQAsGenericPrompt(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion HTTP end-to-end test")
	}

	run := func(t *testing.T, projectDir string) {
		store := openDirectorTestStore(t)
		reg := defaultTestRegistry(t)
		rt := newStubRuntime(store)

		mux := http.NewServeMux()
		DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)

		body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
		resp, err := http.Post(server.URL+"/api/director/sessions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST sessions: %v", err)
		}
		defer resp.Body.Close()
		var errBody bytes.Buffer
		_, _ = errBody.ReadFrom(resp.Body)

		if resp.StatusCode < 400 || resp.StatusCode >= 500 {
			t.Fatalf("status = %d, want 4xx; body=%s", resp.StatusCode, errBody.String())
		}
		if !strings.Contains(errBody.String(), "doctor --fix") {
			t.Errorf("body = %q, want it to mention `orcha doctor --fix`", errBody.String())
		}
		if strings.Contains(errBody.String(), "Tool permission") {
			t.Errorf("body = %q, must never expose a generic \"Tool permission\" prompt for a refused spawn", errBody.String())
		}

		// No session was created, so the sidebar list must be empty — there is
		// no window, no pane, and therefore nothing that could be exposed as a
		// generic pendingPrompt in place of the AUQ form.
		listResp, err := http.Get(server.URL + "/api/director/sessions")
		if err != nil {
			t.Fatalf("GET sessions: %v", err)
		}
		defer listResp.Body.Close()
		var out directorSessionsListResponse
		if err := json.NewDecoder(listResp.Body).Decode(&out); err != nil {
			t.Fatalf("decode sessions list: %v", err)
		}
		if len(out.Sessions) != 0 {
			t.Errorf("sessions = %+v, want none created after refused spawn", out.Sessions)
		}
	}

	t.Run("stale", func(t *testing.T) {
		projectDir := t.TempDir()
		writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand("/usr/local/bin/orcha hook pretooluse"))
		run(t, projectDir)
	})
	t.Run("missing", func(t *testing.T) {
		run(t, t.TempDir()) // no .claude/settings.json at all
	})
}
