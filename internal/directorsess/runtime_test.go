package directorsess

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/tmux"
	"orcha/internal/tuipending"
)

// --- helpers ---

func openTestStoreRT(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Shutdown() })
	return s
}

// fakeRunner records tmux calls and returns configurable responses.
type fakeRunner struct {
	mu      sync.Mutex
	calls   [][]string
	resp    map[string]string   // fixed per-command responses
	errResp map[string]error    // fixed per-command errors (checked before resp)
	seqResp map[string][]string // per-command sequential responses; last element repeats
	seqIdx  map[string]int      // current index into seqResp per command
	fmtResp map[string]string   // per-format-variable overrides for "display-message" queries
	// (e.g. "#{bracket_paste_flag}" -> "1"), keyed on the queried "#{...}"
	// token rather than the fixed "display-message" command name so distinct
	// display-message queries can be answered independently. Set by a test to
	// override a built-in default (see displayMessageResponse); unset entries
	// fall back to those defaults, and "#{pane_current_command}" always falls
	// through to resp["display-message"] so existing tests are unaffected.
}

func newFakeRunner(responses map[string]string) *fakeRunner {
	if responses == nil {
		responses = make(map[string]string)
	}
	return &fakeRunner{resp: responses, seqIdx: make(map[string]int)}
}

// displayMessageFormatVar returns the "#{...}" format token requested by a
// display-message invocation, e.g. args = ["display-message", "-p", "-t",
// target, "#{bracket_paste_flag}"] -> "#{bracket_paste_flag}". Returns "" if
// no such token is present.
func displayMessageFormatVar(args []string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "#{") && strings.HasSuffix(a, "}") {
			return a
		}
	}
	return ""
}

// displayMessageResponse answers a "display-message" call per the requested
// format variable. "#{pane_current_command}" (and any unrecognized/absent
// format variable) returns ok=false so the caller falls back to
// resp["display-message"], preserving existing per-test configuration.
// "#{bracket_paste_flag}", "#{pane_width}" and "#{cursor_y}"/"#{pane_pid}"
// get sane built-in defaults, overridable per test via fmtResp.
func (f *fakeRunner) displayMessageResponse(args []string) (string, bool) {
	fv := displayMessageFormatVar(args)
	if fv == "" || fv == "#{pane_current_command}" {
		return "", false
	}
	if val, ok := f.fmtResp[fv]; ok {
		return val, true
	}
	switch fv {
	case "#{bracket_paste_flag}":
		return "1", true
	case "#{pane_width}":
		return "80", true
	case "#{cursor_y}":
		return "0", true
	}
	return "", false
}

func (f *fakeRunner) run(ctx context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string(nil), args...))
	if len(args) == 0 {
		return nil, nil
	}
	cmd := args[0]
	if f.errResp != nil {
		if err, ok := f.errResp[cmd]; ok {
			return nil, err
		}
	}
	if cmd == "display-message" {
		if val, ok := f.displayMessageResponse(args); ok {
			return []byte(val), nil
		}
	}
	if f.seqResp != nil {
		if seq, ok := f.seqResp[cmd]; ok && len(seq) > 0 {
			idx := f.seqIdx[cmd]
			out := seq[idx]
			if idx+1 < len(seq) {
				f.seqIdx[cmd] = idx + 1
			}
			// A seqResp entry of the form "\x00ERR:<message>" injects an error at
			// that specific position in the sequence, letting tests simulate a
			// capture-pane/send-keys failure after N prior successful calls —
			// errResp only supports failing every call of a command, not the Nth.
			if msg, isErr := strings.CutPrefix(out, "\x00ERR:"); isErr {
				return nil, errors.New(msg)
			}
			return []byte(out), nil
		}
	}
	if out, ok := f.resp[cmd]; ok {
		return []byte(out), nil
	}
	return nil, nil
}

func (f *fakeRunner) calledWith(cmd string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if len(c) > 0 && c[0] == cmd {
			out = append(out, c)
		}
	}
	return out
}

func makeRegistry(t *testing.T) *agentcfg.Registry {
	t.Helper()
	agents := agentcfg.MergeWithDefaults(nil)
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

// testDirectorMDContent is the synthetic director prompt written into test
// project dirs. The substring "two confidence bars" matches a known phrase in
// the real prompts/director.md and is used to assert injection.
const testDirectorMDContent = "# test director\n\ntwo confidence bars\n"

// testFinalSubmitTabPane is a minimal pane rendering that satisfies
// paneLooksLikeAskUserQuestionSubmitTab: a tab row with "✔ Submit" and an
// arrow, no ❯ cursor line, and a recognized footer. Used as the settle-loop
// target after AnswerQuestion presses Right on the final question.
const testFinalSubmitTabPane = "←  ✔ Submit  →\nTab to switch questions"

// testAskUserQuestionIdlePane is a pane with no AskUserQuestion UI present,
// used so drainAskUserQuestionSubmit's initial check returns immediately.
const testAskUserQuestionIdlePane = "Claude is working"

// makeDirectorPromptFile writes testDirectorMDContent to
// <projectDir>/prompts/director.md so Spawn() does not fail with a
// missing-file error in tests that don't care about the prompt content.
func makeDirectorPromptFile(t *testing.T, projectDir string) {
	t.Helper()
	promDir := filepath.Join(projectDir, "prompts")
	if err := os.MkdirAll(promDir, 0o755); err != nil {
		t.Fatalf("mkdirall prompts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(promDir, "director.md"), []byte(testDirectorMDContent), 0o644); err != nil {
		t.Fatalf("write director.md: %v", err)
	}
}

// alwaysVerifiedFn is a verifyClaudeSessionUserTurnFn stub that immediately
// reports the user turn as recorded. It is the default in every test runtime
// constructor so Spawn's/SendPrompt's SendPromptVerified kickoff path
// succeeds without depending on a real Claude JSONL transcript under $HOME;
// tests exercising verification specifics override rt.verifyClaudeSessionUserTurnFn
// after construction.
func alwaysVerifiedFn(context.Context, string, string, time.Time, string, time.Duration) (bool, error) {
	return true, nil
}

func makeRuntimeWithFake(t *testing.T, store *Store, fr *fakeRunner) *Runtime {
	t.Helper()
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	// Skip banner polling — the fake tmux has no real pane output.
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	// Fast defaults for the AskUserQuestion submit-drain / final-advance polls
	// so tests that don't script a matching capture-pane response don't block
	// for the production timeout. Tests that assert on timeout behavior
	// override these explicitly after calling this helper.
	rt.askUserQuestionSubmitDrainTimeout = 50 * time.Millisecond
	rt.askUserQuestionSubmitPollInterval = 2 * time.Millisecond
	return rt
}

func openTestConvStore(t *testing.T) *conversation.Store {
	t.Helper()
	cs, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("conversation.Open: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// makeRuntimeWithCapture wires a Runtime whose tmux.Client has a live
// conversation.Store attached via WithConversationCapture, so
// RegisterWindowCapture/UnregisterWindowCapture/FinalizeWindowCapture
// actually touch capture_state rows instead of being no-ops.
func makeRuntimeWithCapture(t *testing.T, store *Store, fr *fakeRunner) (*Runtime, *conversation.Store) {
	t.Helper()
	capStore := openTestConvStore(t)
	tc := tmux.New(tmux.WithRunner(fr.run), tmux.WithConversationCapture(t.TempDir(), capStore, nil))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.askUserQuestionSubmitDrainTimeout = 50 * time.Millisecond
	rt.askUserQuestionSubmitPollInterval = 2 * time.Millisecond
	return rt, capStore
}

// assertNoCaptureRow fails the test if a capture_state row still exists for windowID.
func assertNoCaptureRow(t *testing.T, capStore *conversation.Store, windowID string) {
	t.Helper()
	if _, err := capStore.GetCapture(context.Background(), windowID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("capture row for window %q still present (err=%v), want sql.ErrNoRows", windowID, err)
	}
}

// makeSpawnableSession creates a session with agentName="claude" (FamilyClaude).
func makeSpawnableSession(t *testing.T, store *Store) Session {
	t.Helper()
	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	return sess
}

// extractStoredText reads the plain-text payload stored by Spawn/SendPrompt.
func extractStoredText(t *testing.T, payload []byte) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(payload, &s); err != nil {
		t.Fatalf("unmarshal plain-text payload: %v", err)
	}
	return s
}

// extractSendKeysText returns the literal text argument from a send-keys call.
// Returns "" and false if the call does not contain a -l flag.
// Handles the -- end-of-options sentinel inserted by the flag-injection fix:
// the argv form is "send-keys -t <target> -l -- <text>".
func extractSendKeysText(call []string) (text string, ok bool) {
	for i, arg := range call {
		if arg == "-l" && i+1 < len(call) {
			next := call[i+1]
			if next == "--" && i+2 < len(call) {
				return call[i+2], true
			}
			return next, true
		}
	}
	return "", false
}

// --- Spawn tests ---

// TestSpawnClaude_WaitForReadyCalledAndErrorPropagated verifies that Spawn
// delegates to waitForReady and returns its error when the TUI never becomes
// ready (e.g. context deadline or banner timeout).
func TestSpawnClaude_WaitForReadyCalledAndErrorPropagated(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@99",
		"kill-window": "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	wantErr := errors.New("simulated timeout")
	rt.readyFn = func(_ context.Context, _ string) error { return wantErr }

	sess := makeSpawnableSession(t, store)
	err := rt.Spawn(context.Background(), sess, "hello", false)
	if err == nil {
		t.Fatal("Spawn: want error when waitForReady fails, got nil")
	}
	if !strings.Contains(err.Error(), wantErr.Error()) {
		t.Errorf("Spawn error %q does not contain %q", err.Error(), wantErr.Error())
	}
	// Window must be killed on readiness failure.
	if calls := fr.calledWith("kill-window"); len(calls) == 0 {
		t.Error("expected kill-window after waitForReady failure, got none")
	}
}

// --- Capture rollback tests (orcha-mysohy) ---
//
// These assert the root-cause fix: a director spawn that registers
// conversation capture and then fails on any of the three post-registration
// failure paths (readiness, plan-mode verification, initial-prompt delivery)
// must leave no capture_state row behind, for both the Claude and Codex
// director paths. A stale row would otherwise be free to claim the next
// director's transcript within the 2-minute claudeJSONLLaunchGrace window.

func TestSpawnClaude_ReadyFailure_RemovesCapture(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@rc1",
		"kill-window": "",
	})
	rt, capStore := makeRuntimeWithCapture(t, store, fr)
	rt.readyFn = func(_ context.Context, _ string) error { return errors.New("simulated timeout") }

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "hello", false); err == nil {
		t.Fatal("Spawn: want error when waitForReady fails, got nil")
	}
	assertNoCaptureRow(t, capStore, "@rc1")
}

func TestSpawnClaude_WorkspaceTrustRequiredUntilAccepted(t *testing.T) {
	const trustPane = "Accessing workspace:\n\n /example/project\n\n ❯ No, exit\n   Yes, I trust this folder\n\n Enter to confirm · Esc to cancel"
	const readyPane = "Claude Code v2.1.336\n❯ Try asking a question\n  ⏸ plan mode on"
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@trust", "display-message": "2.1.336"})
	fr.seqResp = map[string][]string{
		"capture-pane": {trustPane, trustPane, trustPane + "\n" + readyPane, readyPane},
	}
	rt, capStore := makeRuntimeWithCapture(t, store, fr)
	rt.readyFn = nil

	ctx := context.Background()
	err := rt.Spawn(ctx, makeSpawnableSession(t, store), "hello", true)
	if !errors.Is(err, ErrClaudeWorkspaceTrustRequired) {
		t.Fatalf("Spawn error = %v, want workspace trust error", err)
	}
	for _, instruction := range []string{rt.projectDir, "run claude", "Yes, I trust this folder", "retry starting the director"} {
		if !strings.Contains(err.Error(), instruction) {
			t.Errorf("Spawn error %q is missing %q", err, instruction)
		}
	}
	if keys := fr.calledWith("send-keys"); len(keys) != 0 {
		t.Errorf("sent keys at the trust prompt: %v", keys)
	}
	if kills := fr.calledWith("kill-window"); len(kills) != 1 {
		t.Errorf("kill-window calls = %v, want one", kills)
	}
	assertNoCaptureRow(t, capStore, "@trust")

	// Simulate retrying after the user accepts trust. Any old dialog text
	// in scrollback must not block the now-ready composer.
	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(ctx, sess, "hello", true); err != nil {
		t.Fatalf("Spawn after trust: %v", err)
	}
	if len(fr.calledWith("send-keys")) == 0 {
		t.Error("expected kickoff delivery after trust")
	}
}

func TestSpawnClaude_PlanModeFailure_RemovesCapture(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@rc2",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "no plan mode footer",
	})
	rt, capStore := makeRuntimeWithCapture(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "plan this", true); err == nil {
		t.Fatal("Spawn: want error when plan mode never confirmed, got nil")
	}
	assertNoCaptureRow(t, capStore, "@rc2")
}

func TestSpawnClaude_SendPromptFailure_RemovesCapture(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@rc3",
		"kill-window": "",
	})
	fr.errResp = map[string]error{"send-keys": errors.New("simulated send-keys failure")}
	rt, capStore := makeRuntimeWithCapture(t, store, fr)

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "hello", false); err == nil {
		t.Fatal("Spawn: want error when send-keys fails, got nil")
	}
	assertNoCaptureRow(t, capStore, "@rc3")
}

// TestSpawnClaude_KickoffNeverVerified_KillsWindowAndFails verifies AC3: when
// the transcript verifier never reports the turn recorded (a genuinely
// undelivered prompt, not a false negative), Spawn still fails —
// rollbackCapture runs, the window is killed, and the error is wrapped.
func TestSpawnClaude_KickoffNeverVerified_KillsWindowAndFails(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@rc9",
		"send-keys":    "",
		"capture-pane": "",
		"kill-window":  "",
	})
	rt, capStore := makeRuntimeWithCapture(t, store, fr)
	rt.verifyClaudeSessionUserTurnFn = func(context.Context, string, string, time.Time, string, time.Duration) (bool, error) {
		return false, nil
	}

	sess := makeSpawnableSession(t, store)
	err := rt.Spawn(context.Background(), sess, "test", false)
	if err == nil {
		t.Fatal("Spawn: want error when the verifier never reports the turn recorded, got nil")
	}
	if !strings.Contains(err.Error(), "send initial prompt") {
		t.Errorf("error = %v, want wrapped with \"send initial prompt\"", err)
	}
	if calls := fr.calledWith("kill-window"); len(calls) == 0 {
		t.Error("kill-window was never called for a genuinely undelivered kickoff")
	}
	assertNoCaptureRow(t, capStore, "@rc9")
}

func TestSpawnCodex_ReadyFailure_RemovesCapture(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@rc4",
		"kill-window": "",
	})
	rt, capStore := makeRuntimeWithCapture(t, store, fr)
	rt.readyFn = func(_ context.Context, _ string) error { return errors.New("codex simulated timeout") }

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "hello", false); err == nil {
		t.Fatal("Spawn codex: want error when waitForReady fails, got nil")
	}
	assertNoCaptureRow(t, capStore, "@rc4")
}

func TestSpawnCodex_PlanModeFailure_RemovesCapture(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@rc5",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "no plan mode footer",
	})
	rt, capStore := makeRuntimeWithCapture(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "plan this", true); err == nil {
		t.Fatal("Spawn codex: want error when plan mode never confirmed, got nil")
	}
	assertNoCaptureRow(t, capStore, "@rc5")
}

func TestSpawnCodex_SendPromptFailure_RemovesCapture(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@rc6",
		"kill-window":  "",
		"capture-pane": "Plan mode (shift+tab to cycle)",
	})
	// The codex kickoff (director preamble + prompt) exceeds inlinePromptThreshold,
	// so SendPrompt routes through sendViaBuffer; failing load-buffer fails fast
	// instead of waiting out the paste-render poll loop.
	fr.errResp = map[string]error{"load-buffer": errors.New("simulated load-buffer failure")}
	rt, capStore := makeRuntimeWithCapture(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "plan this", true); err == nil {
		t.Fatal("Spawn codex: want error when send-keys fails, got nil")
	}
	assertNoCaptureRow(t, capStore, "@rc6")
}

// TestWaitForComposerSettle covers both branches of the marker-free settle
// wait: a stable pane returns after two consecutive identical captures, and a
// pane that keeps changing runs to the (overridden) budget and returns
// without any error path.
func TestWaitForComposerSettle(t *testing.T) {
	t.Run("stable_pane_returns_promptly", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{"capture-pane": "static codex footer"})
		rt := makeRuntimeWithFake(t, store, fr)
		rt.composerSettlePollInterval = time.Millisecond
		rt.composerSettleTimeout = time.Second

		start := time.Now()
		rt.waitForComposerSettle(context.Background(), "@settle1")
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("settle on a stable pane took %s, want prompt return", elapsed)
		}
		if captures := len(fr.calledWith("capture-pane")); captures != 2 {
			t.Errorf("stable pane: capture-pane calls = %d, want 2 (two consecutive identical captures)", captures)
		}
	})

	t.Run("changing_pane_runs_to_budget", func(t *testing.T) {
		store := openTestStoreRT(t)
		var captureN atomic.Int64
		baseRunner := newFakeRunner(map[string]string{"send-keys": ""})
		runner := func(ctx context.Context, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "capture-pane" {
				return []byte(fmt.Sprintf("redraw frame %d", captureN.Add(1))), nil
			}
			return baseRunner.run(ctx, args...)
		}
		tc := tmux.New(tmux.WithRunner(runner))
		rt := NewRuntime(store, tc, makeRegistry(t), "test-session", t.TempDir(), "", nil)
		rt.composerSettlePollInterval = time.Millisecond
		rt.composerSettleTimeout = 30 * time.Millisecond

		start := time.Now()
		rt.waitForComposerSettle(context.Background(), "@settle2")
		if elapsed := time.Since(start); elapsed < 25*time.Millisecond {
			t.Errorf("changing pane: settle returned after %s, want it to run to the budget", elapsed)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("changing pane: settle took %s, want it bounded by the budget", elapsed)
		}
		if n := captureN.Load(); n < 3 {
			t.Errorf("changing pane: capture count = %d, want repeated polling", n)
		}
	})
}

// TestSpawnCodex_ComposerSettleBeforeFirstBTab verifies that spawnCodex waits
// for composer redraw quiescence between waitForReadyRuntime and the first
// plan-mode BTab, and that a pane which never settles neither fails the spawn
// nor prevents plan-mode verification from running.
func TestSpawnCodex_ComposerSettleBeforeFirstBTab(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@settle-codex", "send-keys": ""})
	// Captures 1-2: the settle wait (two consecutive identical captures end
	// it); capture 3: verification's pre-BTab capture; capture 4: post-BTab
	// Plan mode footer; capture 5: the pre-kickoff plan-mode recheck (idempotent,
	// no extra BTab); capture 6: paste render; captures 7-8: post-Enter checks.
	fr.seqResp = map[string][]string{"capture-pane": {
		"Default mode", "Default mode", "Default mode",
		"Plan mode (shift+tab to cycle)", "Plan mode (shift+tab to cycle)", "[Pasted Content 11200 chars]", "", "",
	}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn codex planMode=true: %v", err)
	}

	// The settle wait must have run before the first BTab: at least its two
	// consecutive captures plus verification's own pre-BTab capture.
	btabPos := -1
	for i, call := range fr.calls {
		if slices.Contains(call, "BTab") {
			btabPos = i
			break
		}
	}
	if btabPos == -1 {
		t.Fatal("no BTab send-keys call recorded")
	}
	capturesBeforeBTab := 0
	for _, call := range fr.calls[:btabPos] {
		if len(call) > 0 && call[0] == "capture-pane" {
			capturesBeforeBTab++
		}
	}
	if capturesBeforeBTab < 3 {
		t.Errorf("expected ≥3 capture-pane calls before the first BTab (2 settle + 1 pre-BTab), got %d", capturesBeforeBTab)
	}
}

// evidenceOrderHandler wraps a slog.Handler, recording the order in which a
// specific error-level event is emitted relative to externally recorded
// teardown events, and mirrors the record into a buffer for content checks.
type evidenceOrderHandler struct {
	slog.Handler
	mu     *sync.Mutex
	events *[]string
	msg    string
	buf    *bytes.Buffer
}

func (h *evidenceOrderHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level == slog.LevelError && r.Message == h.msg {
		h.mu.Lock()
		*h.events = append(*h.events, "log")
		h.mu.Unlock()
	}
	return h.Handler.Handle(ctx, r)
}

// TestSpawnCodex_PlanModeFailure_LogsEvidenceBeforeTeardown verifies that on
// plan-mode budget exhaustion spawnCodex emits an error-level structured log
// carrying the session id, window id, attempt count and the last full pane
// capture, BEFORE rollbackCapture and KillWindow destroy the pane. Teardown
// behaviour itself is unchanged.
func TestSpawnCodex_PlanModeFailure_LogsEvidenceBeforeTeardown(t *testing.T) {
	store := openTestStoreRT(t)
	const footer = "ODD-FOOTER-EVIDENCE-TOKEN 0.153.0"
	fr := newFakeRunner(map[string]string{
		"new-window":   "@evidence",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": footer,
	})
	var events []string
	var eventsMu sync.Mutex
	baseRun := fr.run
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "kill-window" {
			eventsMu.Lock()
			events = append(events, "kill-window")
			eventsMu.Unlock()
		}
		return baseRun(ctx, args...)
	}
	capStore := openTestConvStore(t)
	tc := tmux.New(tmux.WithRunner(runner), tmux.WithConversationCapture(t.TempDir(), capStore, nil))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	var buf bytes.Buffer
	h := &evidenceOrderHandler{
		Handler: slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}),
		mu:      &eventsMu,
		events:  &events,
		msg:     "director.spawn.plan_mode_unconfirmed",
		buf:     &buf,
	}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(h))
	err = rt.Spawn(context.Background(), sess, "plan this", true)
	slog.SetDefault(prevLogger)

	if err == nil {
		t.Fatal("expected plan-mode verification failure, got nil")
	}
	if !strings.Contains(err.Error(), "plan mode not confirmed") {
		t.Errorf("error %q must keep the load-bearing prefix", err.Error())
	}

	eventsMu.Lock()
	defer eventsMu.Unlock()
	if !slices.Contains(events, "log") {
		t.Fatalf("evidence log record was not emitted; events=%v", events)
	}
	if !slices.Contains(events, "kill-window") {
		t.Fatal("kill-window was never called; teardown must stay unchanged")
	}
	logIdx, killIdx := slices.Index(events, "log"), slices.Index(events, "kill-window")
	if logIdx > killIdx {
		t.Errorf("evidence log (pos %d) must precede kill-window (pos %d); events=%v", logIdx, killIdx, events)
	}
	for _, want := range []string{sess.ID, "@evidence", `"btab_attempts":6`, footer} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("evidence log record missing %q; got %s", want, buf.String())
		}
	}
	assertNoCaptureRow(t, capStore, "@evidence")
}

// TestClose_RemovesCapture_PreservesConversation verifies that a normally
// closed session (Runtime.Close) leaves no capture_state row for its window,
// while the conversations row (message history) is preserved. The spawned
// session never resolves its sentinel (fakeRunner has no real Claude JSONL
// file), so this also exercises the unresolved-sentinel direct-delete path.
func TestClose_RemovesCapture_PreservesConversation(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@rc7",
		"kill-window": "",
	})
	rt, capStore := makeRuntimeWithCapture(t, store, fr)

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "hello", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	convKey := "director:" + sess.ID
	if _, err := capStore.GetConversation(context.Background(), convKey); err != nil {
		t.Fatalf("conversation row missing before Close: %v", err)
	}

	if err := rt.Close(context.Background(), sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	assertNoCaptureRow(t, capStore, "@rc7")
	if _, err := capStore.GetConversation(context.Background(), convKey); err != nil {
		t.Errorf("conversation row should be preserved after Close, got err: %v", err)
	}
}

// TestEndSession_RemovesCapture verifies EndSession also cleans up the
// capture-state row for its window.
func TestEndSession_RemovesCapture(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@rc8",
		"kill-window": "",
	})
	rt, capStore := makeRuntimeWithCapture(t, store, fr)

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "hello", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if err := rt.EndSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("EndSession: %v", err)
	}

	assertNoCaptureRow(t, capStore, "@rc8")
}

func TestSpawnUnsupportedFamily(t *testing.T) {
	// codex is now supported; opencode is not.
	t.Run("opencode_returns_unsupported", func(t *testing.T) {
		agents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
			{Name: "opencode", Family: agentcfg.FamilyOpencode, Model: "gpt-4o", ReviewerName: "claude"},
		})
		reg, err := agentcfg.NewRegistry(agents, "claude")
		if err != nil {
			t.Fatalf("NewRegistry: %v", err)
		}
		store := openTestStoreRT(t)
		fr := newFakeRunner(nil)
		tc := tmux.New(tmux.WithRunner(fr.run))
		rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
		rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
		rt.readyFn = func(_ context.Context, _ string) error { return nil }

		sess, err := store.Create(context.Background(), "opencode", false, "test", "")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		err = rt.Spawn(context.Background(), sess, "initial prompt", false)
		if !errors.Is(err, ErrRuntimeUnsupported) {
			t.Errorf("Spawn opencode: got %v, want ErrRuntimeUnsupported", err)
		}
		if calls := fr.calledWith("new-window"); len(calls) != 0 {
			t.Errorf("expected no new-window calls for opencode, got %d", len(calls))
		}
	})

	t.Run("codex_does_not_return_unsupported", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{"new-window": "@codex1", "send-keys": ""})
		rt := makeRuntimeWithFake(t, store, fr)

		sess, err := store.Create(context.Background(), "codex", false, "test", "")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		err = rt.Spawn(context.Background(), sess, "initial prompt", false)
		if errors.Is(err, ErrRuntimeUnsupported) {
			t.Errorf("Spawn codex: must not return ErrRuntimeUnsupported, got %v", err)
		}
	})
}

// --- Codex Spawn tests ---

// TestSpawnCodex_PlanModeLaunchesBareThenPrompts verifies the ordering required
// to keep the kickoff from auto-submitting before Codex enters Plan mode.
func TestSpawnCodex_PlanModeLaunchesBareThenPrompts(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@codex-plan", "send-keys": ""})
	// Captures 1-2: the composer settle wait (two consecutive identical
	// captures end it); capture 3: verification's pre-BTab capture; capture 4:
	// post-BTab Plan mode footer; capture 5: the pre-kickoff plan-mode recheck
	// (idempotent, no extra BTab); capture 6: paste render; captures 7-8:
	// post-Enter delivery checks.
	fr.seqResp = map[string][]string{"capture-pane": {
		"Default mode", "Default mode", "Default mode",
		"Plan mode (shift+tab to cycle)", "Plan mode (shift+tab to cycle)", "[Pasted Content 11200 chars]", "", "",
	}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err = rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn codex planMode=true: %v", err)
	}
	newWindows := fr.calledWith("new-window")
	if len(newWindows) != 1 {
		t.Fatalf("new-window calls = %d, want 1", len(newWindows))
	}
	if strings.Contains(strings.Join(newWindows[0], " "), "plan this") {
		t.Error("plan kickoff must not be present in launch argv")
	}
	btab, prompt := -1, -1
	fr.mu.Lock()
	allCalls := append([][]string(nil), fr.calls...)
	fr.mu.Unlock()
	for i, call := range allCalls {
		if slices.Contains(call, "BTab") {
			btab = i
		}
		if len(call) > 0 && call[0] == "paste-buffer" {
			prompt = i
		}
	}
	if btab < 0 || prompt < 0 || btab >= prompt {
		t.Errorf("BTab must precede prompt delivery; BTab=%d prompt=%d calls=%v", btab, prompt, allCalls)
	}

	// Regression guard for the unbracketed-paste bug (orcha 2.3.0 / commit
	// 09d3240): the combined ~11KB director-preamble + kickoff must go out via
	// paste-buffer with "-p" (bracketed), never as a send-keys -l literal,
	// which would have tmux fold every newline into a submit.
	pasteBufCalls := fr.calledWith("paste-buffer")
	if len(pasteBufCalls) != 1 {
		t.Fatalf("paste-buffer calls = %d, want 1", len(pasteBufCalls))
	}
	if !slices.Contains(pasteBufCalls[0], "-p") {
		t.Errorf("paste-buffer call missing -p (bracketed paste): %v", pasteBufCalls[0])
	}
	for _, c := range fr.calledWith("send-keys") {
		if txt, ok := extractSendKeysText(c); ok && strings.Contains(txt, "two confidence bars") {
			t.Errorf("Director preamble delivered via send-keys -l instead of bracketed paste-buffer: %v", c)
		}
	}
}

// TestSpawnCodex_LaunchArgsFromHelper verifies that the argv produced for a codex
// director session is built via agentruntime.Codex.LaunchArgs: it contains the
// correct permission flags, --no-alt-screen, model, effort, and the kickoff positional
// argument (KickoffAtLaunch — not sent via a post-ready SendPrompt).
func TestSpawnCodex_LaunchArgsFromHelper(t *testing.T) {
	agents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "gpt-5", Effort: "high",
			CodexPermMode: agentruntime.CodexPermissionAuto},
	})
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@cx1", "send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	const prompt = "build a thing"
	if err := rt.Spawn(context.Background(), sess, prompt, false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call for codex Spawn")
	}
	command := strings.Join(newWinCalls[0], " ")

	for _, want := range []string{"'--sandbox' 'workspace-write'", "'--ask-for-approval' 'on-request'"} {
		if !strings.Contains(command, want) {
			t.Errorf("codex argv missing %q: %q", want, command)
		}
	}
	if !strings.Contains(command, "--no-alt-screen") {
		t.Errorf("codex argv missing --no-alt-screen: %q", command)
	}
	if !strings.Contains(command, "--model") || !strings.Contains(command, "gpt-5") {
		t.Errorf("codex argv missing --model gpt-5: %q", command)
	}
	// Kickoff must appear as a positional arg (KickoffAtLaunch), not via send-keys.
	if !strings.Contains(command, prompt) {
		t.Errorf("codex argv missing kickoff positional arg: %q", command)
	}
	// No post-ready send-keys prompt delivery for codex (KickoffAtLaunch).
	for _, c := range fr.calledWith("send-keys") {
		if txt, ok := extractSendKeysText(c); ok && strings.Contains(txt, prompt) {
			t.Errorf("codex kickoff must not be delivered via send-keys (KickoffAtLaunch): %v", c)
		}
	}
}

// TestSpawnCodex_DirectorPromptInPreamble verifies that the director system
// prompt (prompts.Director content) is included in the kickoff delivered to
// the codex process, prepended as a preamble before the user's initial prompt.
func TestSpawnCodex_DirectorPromptInPreamble(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@cx2", "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	const userPrompt = "start directing"
	if err := rt.Spawn(context.Background(), sess, userPrompt, false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	// The shell command (last arg to new-window) contains the codex argv.
	command := strings.Join(newWinCalls[0], " ")

	// Director prompt content must appear in the argv (preamble injection).
	if !strings.Contains(command, "two confidence bars") {
		t.Errorf("codex argv missing director prompt preamble (\"two confidence bars\"): %q", command)
	}
	// User prompt must also appear (after the separator), then the marker.
	marker := conversation.CodexSessionMarker(sess.ID)
	if !strings.HasSuffix(command, "\n\n---\n\n"+userPrompt+"\n\n"+marker+"'") {
		t.Errorf("codex kickoff must end with the user prompt and the session marker: %q", command)
	}
	if n := strings.Count(command, marker); n != 1 {
		t.Errorf("session marker appears %d times in the kickoff, want 1", n)
	}
	// The director prompt should appear BEFORE the user prompt in the kickoff.
	dirIdx := strings.Index(command, "two confidence bars")
	userIdx := strings.Index(command, userPrompt)
	if dirIdx > userIdx {
		t.Errorf("director preamble (pos %d) must precede user prompt (pos %d)", dirIdx, userIdx)
	}
}

// TestSpawnCodex_KickoffStoredInStore verifies that the user-visible kickoff
// (the original initialPrompt, not the director preamble) is persisted to
// directorsess.Store so the UI can display it.
func TestSpawnCodex_KickoffStoredInStore(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@cx3", "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	const userPrompt = "do the work"
	if err := rt.Spawn(context.Background(), sess, userPrompt, false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("no messages stored after codex Spawn")
	}
	if storedText := extractStoredText(t, msgs[0].Payload); storedText != userPrompt {
		t.Errorf("stored kickoff = %q, want %q (not the preamble)", storedText, userPrompt)
	}
}

// TestSpawnCodex_WaitForReadyCalledAndErrorPropagated verifies that Spawn
// delegates to waitForReadyRuntime for codex and propagates its error.
func TestSpawnCodex_WaitForReadyCalledAndErrorPropagated(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@cx4",
		"kill-window": "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	wantErr := errors.New("codex simulated timeout")
	rt.readyFn = func(_ context.Context, _ string) error { return wantErr }

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	err = rt.Spawn(context.Background(), sess, "hello", false)
	if err == nil {
		t.Fatal("Spawn codex: want error when waitForReady fails, got nil")
	}
	if !strings.Contains(err.Error(), wantErr.Error()) {
		t.Errorf("Spawn codex error %q does not contain %q", err.Error(), wantErr.Error())
	}
	if calls := fr.calledWith("kill-window"); len(calls) == 0 {
		t.Error("expected kill-window after codex readiness failure, got none")
	}
}

// TestSpawnCodex_NoBTabOrBypassPoller verifies that a codex Spawn does not send
// any BTab keystrokes (plan-mode or bypass-mode entry) and does not start the
// bypass-restore poller. The bypass poller is Claude-only.
func TestSpawnCodex_NoBTabOrBypassPoller(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@cx5", "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "work", false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("codex Spawn must not send BTab: %v", call)
			}
		}
	}
	// Verify no bypass poller is running by checking no cancel func is stored
	// (cancelFuncs keyed by sessionID is the poller marker).
	rt.cancelMu.Lock()
	_, hasPoller := rt.cancelFuncs[sess.ID]
	rt.cancelMu.Unlock()
	if hasPoller {
		t.Error("codex Spawn must not start the bypass-restore poller")
	}
}

// TestSpawnCodex_DismissesTrustDialogBeforeReady reproduces bdd orcha-yq6jne:
// codex shows a one-time per-directory "Do you trust the contents of this
// directory?" prompt before painting its normal ready banner. Spawn must
// detect that dialog and select "1. Yes, continue" instead of racing straight
// into plan-mode verification's BTab loop, which does nothing to the dialog.
func TestSpawnCodex_DismissesTrustDialogBeforeReady(t *testing.T) {
	store := openTestStoreRT(t)
	trustDialogPane := "Do you trust the contents of this directory?\n\n1. Yes, continue\n2. No, quit"
	bannerPane := "│ >_ OpenAI Codex (v0.135.0)                   │"
	fr := newFakeRunner(map[string]string{
		"new-window":      "@cx-trust",
		"display-message": "codex",
		"send-keys":       "",
	})
	fr.seqResp = map[string][]string{
		"capture-pane": {trustDialogPane, trustDialogPane, bannerPane},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.readyFn = nil // exercise the real waitForReadyRuntime poll loop

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "hello", false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	var sawDismissKey, sawEnter bool
	for _, call := range fr.calledWith("send-keys") {
		if len(call) == 0 {
			continue
		}
		switch call[len(call)-1] {
		case "1":
			sawDismissKey = true
		case "Enter":
			sawEnter = true
		}
	}
	if !sawDismissKey {
		t.Error("expected Spawn to send \"1\" to dismiss the codex trust dialog")
	}
	if !sawEnter {
		t.Error("expected Spawn to send Enter after selecting the trust dialog option")
	}
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("codex trust dialog dismissal must not send BTab: %v", call)
			}
		}
	}
}

func TestIsDirectorRuntimeReady_CodexRequiresBannerAndLiveProcess(t *testing.T) {
	bannerPane := "│ >_ OpenAI Codex (v0.135.0)                   │"
	cases := []struct {
		name    string
		command string
		pane    string
		want    bool
	}{
		{"banner and live codex process: ready", "codex", bannerPane, true},
		{"no banner yet: not ready", "codex", "starting up...", false},
		{"kickoff scrolled the header away: ready", "codex", "› Ask Codex to do anything\n  ← for agents · ? for shortcuts", true},
		{"footer present but process exited: not ready", "zsh", "› Ask Codex to do anything\n  ← for agents · ? for shortcuts", false},
		{
			// Regression: tmux panes retain scrollback after the process exits, so
			// a window whose Codex has already exited (foreground command back to
			// a shell) but whose capture still shows the banner in scrollback must
			// not be reported ready.
			"banner present but process no longer codex: not ready",
			"zsh", bannerPane, false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDirectorRuntimeReady(agentruntime.Codex, tc.command, tc.pane); got != tc.want {
				t.Errorf("isDirectorRuntimeReady(Codex, %q, %q) = %v, want %v", tc.command, tc.pane, got, tc.want)
			}
		})
	}
}

func TestSpawnCodex_ConfirmsFolderAccessWithOneEnter(t *testing.T) {
	const preview = "  >_ OpenAI Codex (v0.173.0)\n     /example/project\n› Ask Codex to do anything\n  ? for shortcuts\n"
	const dialog = preview + "  Folder access\n  /example/project\n  Trust this folder? Codex can read, edit, and run files here.\n"
	const unfocused = dialog + "  1. Trust and continue\n› 2. Back to Agent Command Center\n  enter continue · esc back\n"
	const focused = dialog + "› 1. Trust and continue\n  2. Back to Agent Command Center\n  enter continue · esc back\n"
	const ready = focused + preview + "  ← for agents · ? for shortcuts\n"

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":      "@cx-folder-access",
		"display-message": "codex",
	})
	fr.seqResp = map[string][]string{"capture-pane": {preview, unfocused, focused, focused, ready}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.readyFn = nil

	ctx := context.Background()
	sess, err := store.Create(ctx, "codex", false, "test", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Spawn(ctx, sess, "hello", false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	var keys []string
	captures := 0
	for _, call := range fr.calls {
		switch call[0] {
		case "capture-pane":
			captures++
		case "send-keys":
			keys = append(keys, call[len(call)-1])
			if captures != 3 {
				t.Errorf("sent %q after capture %d, want only after the first focused dialog", keys, captures)
			}
		}
	}
	if !slices.Equal(keys, []string{"Enter"}) || captures != 5 {
		t.Errorf("startup sent keys %v and took %d captures, want [Enter] and 5 captures", keys, captures)
	}
}

func TestWaitForReadyRuntime_ReportsCodexTrustKeyFailure(t *testing.T) {
	fr := newFakeRunner(map[string]string{
		"display-message": "codex",
		"capture-pane":    "Folder access\nTrust this folder?\n› 1. Trust and continue",
	})
	keyErr := errors.New("pane lost")
	fr.errResp = map[string]error{"send-keys": keyErr}
	rt := makeRuntimeWithFake(t, openTestStoreRT(t), fr)
	rt.readyFn = nil

	err := rt.waitForReadyRuntime(context.Background(), "@cx-folder-access", agentruntime.Codex)
	if !errors.Is(err, keyErr) || !strings.Contains(err.Error(), "confirm folder trust, then retry starting the director") {
		t.Errorf("waitForReadyRuntime error = %v, want actionable folder trust error wrapping %v", err, keyErr)
	}
}

func TestSpawnClaude_CreatesWindowAndUpdatesStore(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "@5\t1\texisting\t0\t/tmp\t",
		"new-window":   "@6",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.TmuxWindow != "@6" {
		t.Errorf("TmuxWindow = %q, want @6", got.TmuxWindow)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("expected new-window call")
	}
	wantName := "director-" + sess.ID
	found := false
	for _, arg := range newWinCalls[0] {
		if arg == wantName {
			found = true
		}
	}
	if !found {
		t.Errorf("new-window args %v do not contain window name %q", newWinCalls[0], wantName)
	}

	// pipe-pane must NOT be called — replaced by RegisterWindowCapture.
	if calls := fr.calledWith("pipe-pane"); len(calls) != 0 {
		t.Errorf("pipe-pane must not be called (use RegisterWindowCapture instead), got %d calls", len(calls))
	}
}

func TestSpawnClaude_NoStreamJsonFlags(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@7",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	command := strings.Join(newWinCalls[0], " ")
	for _, banned := range []string{"--print", "--output-format", "--input-format", "--verbose"} {
		if strings.Contains(command, banned) {
			t.Errorf("new-window command must not contain %q: %q", banned, command)
		}
	}
}

// TestSpawnClaude_SessionIDArgvAndPersisted verifies that Spawn generates a
// fresh UUID, passes it via --session-id in the argv recorded by tmux
// new-window, and persists it on the session row so a store round-trip
// (Create then Get) returns it.
func TestSpawnClaude_SessionIDArgvAndPersisted(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@11",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)
	if sess.ClaudeSessionID != "" {
		t.Fatalf("freshly created session should have no claude session id, got %q", sess.ClaudeSessionID)
	}

	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	// The final new-window arg is a single shell-quoted command string (each
	// token wrapped in ''), not a raw argv slice — match the '--session-id' '<uuid>' pair.
	command := strings.Join(newWinCalls[0], " ")
	const marker = "'--session-id' '"
	markerIdx := strings.Index(command, marker)
	if markerIdx == -1 {
		t.Fatalf("new-window command missing --session-id <uuid>: %q", command)
	}
	rest := command[markerIdx+len(marker):]
	end := strings.IndexByte(rest, '\'')
	if end == -1 {
		t.Fatalf("could not extract --session-id value from command: %q", command)
	}
	argvSessionID := rest[:end]
	if _, err := uuid.Parse(argvSessionID); err != nil {
		t.Fatalf("--session-id value %q is not a valid UUID: %v", argvSessionID, err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ClaudeSessionID != argvSessionID {
		t.Errorf("stored ClaudeSessionID = %q, want %q (argv value)", got.ClaudeSessionID, argvSessionID)
	}
}

// TestSpawnClaude_KickoffVerifiedDeliverySucceedsDespitePaneStillShowingPrompt
// reproduces the orcha-kksaob false negative directly: a Claude Code 2.1.251
// pane where the submitted prompt still renders next to a ❯ glyph near the
// cursor (because ❯ also prefixes SUBMITTED user turns in that version's
// transcript rendering, not just the active composer). Before this fix,
// promptStillInInput's backward walk from the cursor would match that row and
// Spawn would treat the kickoff as undelivered.
//
// SendPromptVerified never calls promptStillInInput at all, so it is immune
// to this false negative by construction. This test asserts AC1-AC2: with an
// injected verifier reporting the turn recorded, Spawn succeeds even though
// capture-pane keeps showing "❯ <prompt>" near the cursor, exactly one Enter
// is sent, and KillWindow is never called.
func TestSpawnClaude_KickoffVerifiedDeliverySucceedsDespitePaneStillShowingPrompt(t *testing.T) {
	store := openTestStoreRT(t)
	const prompt = "test"
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@41",
		"send-keys":    "",
		// Simulates the 2.1.251 false negative: the submitted prompt still
		// appears next to a ❯ glyph near the cursor after Enter is sent.
		"capture-pane": "❯ " + prompt + "\n",
		"kill-window":  "",
	})
	rt := makeRuntimeWithFake(t, store, fr)

	var verifyCalls int
	rt.verifyClaudeSessionUserTurnFn = func(_ context.Context, _, _ string, _ time.Time, _ string, _ time.Duration) (bool, error) {
		verifyCalls++
		return true, nil
	}

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, prompt, false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if verifyCalls == 0 {
		t.Fatal("verifyClaudeSessionUserTurnFn was never called")
	}

	enterCount := 0
	for _, key := range collectSendKeysCalls(fr.calledWith("send-keys")) {
		if key == "Enter" {
			enterCount++
		}
	}
	if enterCount != 1 {
		t.Errorf("Enter keystroke count = %d, want exactly 1 (verify succeeding on the first attempt must not trigger the retry-Enter loop)", enterCount)
	}

	if calls := fr.calledWith("kill-window"); len(calls) != 0 {
		t.Errorf("kill-window called %d times, want 0: a successfully-verified kickoff must not kill the window", len(calls))
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("Status = %q, want active: director-session record must stay active after a successfully-verified kickoff", got.Status)
	}
}

func TestSpawnClaude_InitialPromptStoredAndDeliveredAsPlainText(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@9",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	const prompt = "do the thing"
	if err := rt.Spawn(context.Background(), sess, prompt, false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	// Initial prompt must be stored as a plain JSON string.
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("no messages stored after Spawn")
	}
	if storedText := extractStoredText(t, msgs[0].Payload); storedText != prompt {
		t.Errorf("stored text = %q, want %q", storedText, prompt)
	}

	// The prompt must NOT appear as a positional arg in new-window
	// (vanilla TUI does not take positional prompts; the --print startup gate is gone).
	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	shellCmd := newWinCalls[0][len(newWinCalls[0])-1]
	if strings.HasSuffix(strings.TrimSpace(shellCmd), "'"+prompt+"'") {
		t.Errorf("initial prompt must NOT be the last positional arg in new-window (--print gate is gone): %q", shellCmd)
	}

	// The prompt must be delivered as plain text via send-keys.
	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("expected send-keys call for initial prompt")
	}
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != prompt {
		t.Errorf("send-keys text = %q, want %q", sentText, prompt)
	}
	if strings.HasPrefix(sentText, "{") {
		t.Errorf("send-keys must deliver plain text, not a JSON object: %q", sentText)
	}
}

func TestSpawnClaude_PlanModeStoredWithPrefix(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@10",
		"send-keys":    "",
		// Return a pane that already shows plan mode on so verification succeeds
		// immediately without sending any BTab keystrokes.
		"capture-pane": "❯ shift+tab to cycle  plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	const prompt = "plan this"
	if err := rt.Spawn(context.Background(), sess, prompt, true); err != nil {
		t.Fatalf("Spawn planMode=true: %v", err)
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("no messages stored after Spawn")
	}
	storedText := extractStoredText(t, msgs[0].Payload)
	if !strings.HasPrefix(storedText, "Plan Mode\n\n") {
		t.Errorf("planMode=true stored text %q does not start with 'Plan Mode\\n\\n'", storedText)
	}
	if !strings.HasSuffix(storedText, prompt) {
		t.Errorf("planMode=true stored text %q does not end with %q", storedText, prompt)
	}

	// The text sent to claude via send-keys must be the bare prompt (no Plan Mode prefix).
	// Find the first send-keys call that carries a -l literal flag (the prompt delivery).
	var promptSKCall []string
	for _, c := range fr.calledWith("send-keys") {
		if _, ok := extractSendKeysText(c); ok {
			promptSKCall = c
			break
		}
	}
	if promptSKCall == nil {
		t.Fatal("expected send-keys call with -l for initial prompt")
	}
	sentText, _ := extractSendKeysText(promptSKCall)
	if strings.HasPrefix(sentText, "Plan Mode") {
		t.Errorf("planMode=true: Plan Mode prefix must not be sent to claude, got %q", sentText)
	}
	if sentText != prompt {
		t.Errorf("planMode=true: text sent to claude = %q, want %q", sentText, prompt)
	}
}

// TestSpawnClaude_PlanModeArgv_Yolo asserts that planMode=true with
// the default Yolo perm-mode emits --dangerously-skip-permissions
// (NOT --permission-mode plan). Plan mode is then entered after TUI ready via
// enterPlanModeWithVerification (BTab loop). The bypass-restore poller must not
// start until orcha records the plan_approval event.
func TestSpawnClaude_PlanModeArgv_Yolo(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@11",
		"send-keys":    "",
		"kill-window":  "",
	})
	// First capture returns no plan mode footer; second returns plan mode on,
	// so the verification loop sends exactly one BTab.
	fr.seqResp = map[string][]string{
		"capture-pane": {"no footer yet", "footer shift+tab plan mode on"},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.tuiApprovalPollInterval = time.Hour // prevent detector from running
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn planMode=true: %v", err)
	}
	t.Cleanup(func() { rt.cancelTuiApprovalDetector(sess.ID) })

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	command := strings.Join(newWinCalls[0], " ")

	// Yolo plan-mode sessions must use --dangerously-skip-permissions so
	// bypass mode remains in the Shift+Tab cycle. --permission-mode plan must NOT appear.
	if !strings.Contains(command, "--dangerously-skip-permissions") {
		t.Errorf("planMode=true Yolo: must emit --dangerously-skip-permissions in argv: %q", command)
	}
	if strings.Contains(command, "--permission-mode plan") {
		t.Errorf("planMode=true Yolo: must NOT emit --permission-mode plan in argv: %q", command)
	}
	if strings.Contains(command, "acceptEdits") {
		t.Errorf("planMode=true Yolo: unexpected acceptEdits in argv: %q", command)
	}
	if !strings.Contains(command, "--append-system-prompt") {
		t.Errorf("planMode=true Yolo: expected --append-system-prompt in argv: %q", command)
	}
	if !strings.Contains(command, "Plan Mode") {
		t.Errorf("planMode=true Yolo: expected plan mode instruction text in --append-system-prompt: %q", command)
	}

	// enterPlanModeWithVerification must still run: first capture missed plan mode,
	// second confirmed it, so exactly one BTab should be sent.
	skCalls := fr.calledWith("send-keys")
	sTabCount := 0
	for _, call := range skCalls {
		for _, arg := range call {
			if arg == "BTab" {
				sTabCount++
			}
		}
	}
	if sTabCount != 1 {
		t.Errorf("planMode=true Yolo: expected exactly 1 BTab send-keys (plan-mode entry), got %d", sTabCount)
	}
	// The BTab call must precede the prompt literal send-keys.
	sTabPos, promptPos := -1, -1
	for i, call := range skCalls {
		for _, arg := range call {
			if arg == "BTab" && sTabPos == -1 {
				sTabPos = i
			}
		}
		if _, ok := extractSendKeysText(call); ok && promptPos == -1 {
			promptPos = i
		}
	}
	if sTabPos == -1 {
		t.Error("planMode=true Yolo: BTab send-keys call not found")
	}
	if promptPos == -1 {
		t.Error("planMode=true Yolo: prompt literal send-keys call not found")
	}
	if sTabPos != -1 && promptPos != -1 && sTabPos > promptPos {
		t.Errorf("planMode=true Yolo: BTab (pos %d) must appear before prompt send-keys (pos %d)", sTabPos, promptPos)
	}
}

// TestSpawnClaude_PlanModeArgv_Auto asserts that planMode=true with
// ClaudePermissionAuto emits only --permission-mode plan (no
// --dangerously-skip-permissions), preserving the safer permission mode on exit.
func TestSpawnClaude_PlanModeArgv_Auto(t *testing.T) {
	agents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto},
	})
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@14",
		"send-keys":    "",
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn planMode=true Auto: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	command := strings.Join(newWinCalls[0], " ")

	if strings.Contains(command, "--dangerously-skip-permissions") {
		t.Errorf("planMode=true Auto: unexpected --dangerously-skip-permissions in argv: %q", command)
	}
	if !strings.Contains(command, "--permission-mode") {
		t.Errorf("planMode=true Auto: expected --permission-mode in argv: %q", command)
	}
	if !strings.Contains(command, "plan") {
		t.Errorf("planMode=true Auto: expected 'plan' in --permission-mode value: %q", command)
	}
	if strings.Contains(command, "acceptEdits") {
		t.Errorf("planMode=true Auto: unexpected acceptEdits in argv: %q", command)
	}

	// Auto agents must NOT receive a BTab keystroke; they enter plan mode via
	// --permission-mode plan flag alone.
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("planMode=true Auto: unexpected BTab send-keys call: %v", call)
			}
		}
	}
}

// TestSpawnClaude_PlanModeVerification_HappyPath verifies that the verification
// loop sends exactly K BTab keystrokes when the first K pane captures do not
// contain "plan mode on" and the (K+1)-th does. AC 7a.
func TestSpawnClaude_PlanModeVerification_HappyPath(t *testing.T) {
	const K = 2
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@20",
		"send-keys":    "",
		"kill-window":  "",
	})
	// First K captures return no footer; the (K+1)-th returns plan mode on.
	seqPanes := make([]string, K+1)
	for i := 0; i < K; i++ {
		seqPanes[i] = "no footer yet"
	}
	seqPanes[K] = "footer shift+tab plan mode on"
	fr.seqResp = map[string][]string{"capture-pane": seqPanes}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	sTabCount := 0
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				sTabCount++
			}
		}
	}
	if sTabCount != K {
		t.Errorf("expected exactly %d BTab send-keys calls, got %d", K, sTabCount)
	}
	if calls := fr.calledWith("kill-window"); len(calls) != 0 {
		t.Errorf("kill-window must not be called on happy path, got %d calls", len(calls))
	}
}

// TestSpawnClaude_PlanModeVerification_AlreadyOn verifies that when the first
// pane capture already contains "plan mode on", zero BTab keystrokes are sent.
// AC 7b.
func TestSpawnClaude_PlanModeVerification_AlreadyOn(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@21",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "footer shift+tab to cycle  plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("already-on path: unexpected BTab send-keys call: %v", call)
			}
		}
	}
	if calls := fr.calledWith("kill-window"); len(calls) != 0 {
		t.Errorf("kill-window must not be called on already-on path, got %d calls", len(calls))
	}
}

// TestSpawnClaude_PlanModeVerification_Timeout verifies that when plan mode is
// never confirmed, Spawn kills the window and returns an error containing
// "plan mode". AC 7c.
func TestSpawnClaude_PlanModeVerification_Timeout(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@22",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "no plan mode footer",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	sess := makeSpawnableSession(t, store)

	err := rt.Spawn(context.Background(), sess, "plan this", true)
	if err == nil {
		t.Fatal("expected error when plan mode never confirmed, got nil")
	}
	if !strings.Contains(err.Error(), "plan mode") {
		t.Errorf("error %q does not contain 'plan mode'", err.Error())
	}
	if calls := fr.calledWith("kill-window"); len(calls) == 0 {
		t.Error("expected kill-window to be called after plan mode timeout")
	}
}

// TestSpawnClaude_YoloPlanMode_WaitForReadyError_NoFallback verifies
// that when waitForReady fails for a Yolo plan-mode session, Spawn
// kills the window and returns the error directly. The old fallback path that
// relaunched with --dangerously-skip-permissions is gone; exactly one new-window
// call is made.
func TestSpawnClaude_YoloPlanMode_WaitForReadyError_NoFallback(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@nf1",
		"kill-window": "",
		"send-keys":   "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	wantErr := errors.New("simulated TUI timeout")
	rt.readyFn = func(_ context.Context, _ string) error { return wantErr }

	sess, err := store.Create(context.Background(), "claude", true, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.Spawn(context.Background(), sess, "plan this", true)
	if err == nil {
		t.Fatal("Spawn: expected error when waitForReady fails, got nil")
	}
	if !strings.Contains(err.Error(), wantErr.Error()) {
		t.Errorf("Spawn error %q does not contain %q", err.Error(), wantErr.Error())
	}

	// Exactly one new-window call — no fallback relaunch.
	if newWinCalls := fr.calledWith("new-window"); len(newWinCalls) != 1 {
		t.Errorf("expected exactly 1 new-window call, got %d (fallback path must be gone)", len(newWinCalls))
	}

	// The window must have been killed.
	if killCalls := fr.calledWith("kill-window"); len(killCalls) == 0 {
		t.Error("expected kill-window after waitForReady failure, got none")
	}
}

// TestSpawnClaude_NoPlanModeInSystemPromptWhenOff asserts that planMode=false
// does NOT include plan-mode instruction text in --append-system-prompt.
func TestSpawnClaude_NoPlanModeInSystemPromptWhenOff(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@12",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "do the thing", false); err != nil {
		t.Fatalf("Spawn planMode=false: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	command := strings.Join(newWinCalls[0], " ")

	if !strings.Contains(command, "--append-system-prompt") {
		t.Errorf("planMode=false: expected --append-system-prompt (director prompt) in argv: %q", command)
	}
	if strings.Contains(command, "Plan Mode") {
		t.Errorf("planMode=false: plan mode instruction must not appear in argv: %q", command)
	}
}

// TestSpawnClaude_NoSTabWhenPlanModeOff asserts that planMode=false with the
// default Yolo agent does NOT send a BTab keystroke.
func TestSpawnClaude_NoSTabWhenPlanModeOff(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@15",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "do the thing", false); err != nil {
		t.Fatalf("Spawn planMode=false: %v", err)
	}

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("planMode=false Yolo: unexpected BTab send-keys call: %v", call)
			}
		}
	}
}

// TestSpawnClaude_PlanModeSystemPromptComposedWithDirectorPrompt asserts that
// planMode=true composes the director prompt and plan-mode addendum into a
// single --append-system-prompt value.
func TestSpawnClaude_PlanModeSystemPromptComposedWithDirectorPrompt(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@13",
		"send-keys":    "",
		"capture-pane": "❯ shift+tab to cycle  plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn planMode=true: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	shellCmd := newWinCalls[0][len(newWinCalls[0])-1]

	appendCount := strings.Count(shellCmd, "--append-system-prompt")
	if appendCount != 1 {
		t.Errorf("planMode=true: expected exactly 1 --append-system-prompt in command, got %d: %q", appendCount, shellCmd)
	}
	if !strings.Contains(shellCmd, "two confidence bars") {
		t.Errorf("planMode=true: director prompt content (\"two confidence bars\") not found in command: %q", shellCmd)
	}
	if !strings.Contains(shellCmd, "Plan Mode") {
		t.Errorf("planMode=true: plan mode instruction not found in command: %q", shellCmd)
	}
}

func TestSpawnClaude_PermissionModeAuto(t *testing.T) {
	agents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto},
	})
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@8",
		"send-keys":    "",
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	command := strings.Join(newWinCalls[0], " ")
	if !strings.Contains(command, "--permission-mode") {
		t.Errorf("planMode=false Auto: expected --permission-mode in command: %q", command)
	}
	if !strings.Contains(command, "acceptEdits") {
		t.Errorf("planMode=false Auto: expected acceptEdits as permission-mode value in command: %q", command)
	}
	if strings.Contains(command, "--dangerously-skip-permissions") {
		t.Errorf("planMode=false Auto: unexpected --dangerously-skip-permissions in auto-mode command: %q", command)
	}
}

// TestSpawnClaude_NoPlanModeArgv_Yolo asserts that planMode=false with
// the default Yolo perm-mode emits --dangerously-skip-permissions and
// no --permission-mode flag (unchanged from pre-bug-fix behavior).
func TestSpawnClaude_NoPlanModeArgv_Yolo(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@15",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "do the thing", false); err != nil {
		t.Fatalf("Spawn planMode=false Yolo: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	command := strings.Join(newWinCalls[0], " ")

	if !strings.Contains(command, "--dangerously-skip-permissions") {
		t.Errorf("planMode=false Yolo: expected --dangerously-skip-permissions in argv: %q", command)
	}
	if strings.Contains(command, "--permission-mode") {
		t.Errorf("planMode=false Yolo: unexpected --permission-mode in argv: %q", command)
	}
}

// TestSpawnClaude_DirectorPromptInjectedInArgv asserts that Spawn includes
// --append-system-prompt with the contents of prompts/director.md.
func TestSpawnClaude_DirectorPromptInjectedInArgv(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@60",
		"send-keys":    "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "test prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	command := strings.Join(newWinCalls[0], " ")
	if !strings.Contains(command, "--append-system-prompt") {
		t.Errorf("expected --append-system-prompt in argv: %q", command)
	}
	if !strings.Contains(command, "two confidence bars") {
		t.Errorf("expected director prompt content (\"two confidence bars\") in argv: %q", command)
	}
}

// --- SendPrompt tests ---

func TestSendPrompt_PlainMode(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@10")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "hello", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	// Stored payload must be a plain JSON string.
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("no messages stored")
	}
	if storedText := extractStoredText(t, msgs[0].Payload); storedText != "hello" {
		t.Errorf("payload text = %q, want hello", storedText)
	}

	// The text delivered to the pane must be plain text, not a JSON object.
	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("no send-keys call")
	}
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "hello" {
		t.Errorf("text sent to pane = %q, want %q", sentText, "hello")
	}
	if strings.HasPrefix(sentText, "{") {
		t.Errorf("send-keys must deliver plain text, not a JSON object: %q", sentText)
	}
}

// TestSendPromptFollowUp_EmptyClaudeSessionIDUsesUnverifiedPath verifies AC4's
// fallback half: a session with no persisted ClaudeSessionID (e.g. one
// created before this change, or never Spawned in this test) delivers a
// follow-up prompt through the plain unverified tmux.SendPrompt path, never
// invoking the transcript verifier.
func TestSendPromptFollowUp_EmptyClaudeSessionIDUsesUnverifiedPath(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)
	verifierCalled := false
	rt.verifyClaudeSessionUserTurnFn = func(context.Context, string, string, time.Time, string, time.Duration) (bool, error) {
		verifierCalled = true
		return true, nil
	}

	sess, err := store.Create(context.Background(), "claude", false, "test", "@70b")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.ClaudeSessionID != "" {
		t.Fatalf("freshly created session should have no claude session id, got %q", sess.ClaudeSessionID)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "follow up", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	if verifierCalled {
		t.Error("verifyClaudeSessionUserTurnFn must not be called when the session has no persisted ClaudeSessionID")
	}
}

func TestSendPromptFollowUp_CodexRejectsWrongModeTurn(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": "  Plan mode"})
	rt := makeRuntimeWithFake(t, store, fr)
	cs := openTestConvStore(t)
	rt.convStore = cs

	ctx := context.Background()
	sess, err := store.Create(ctx, "codex", true, "test", "@70c")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(ctx, convKey, "", ""); err != nil {
		t.Fatal(err)
	}
	rt.tmux = tmux.New(tmux.WithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && args[len(args)-1] == "Enter" {
			err := cs.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{
				{Role: "collaboration_mode", PayloadJSON: `{"payload":{"collaboration_mode_kind":"default"}}`, Ts: time.Now()},
				{Role: "user", RenderedText: "USER: follow up\n\n", Ts: time.Now()},
			})
			if err != nil {
				return nil, err
			}
		}
		return fr.run(ctx, args...)
	}))
	if err := rt.SendPrompt(ctx, sess.ID, "follow up", true); err == nil || !strings.Contains(err.Error(), `mode "default"`) {
		t.Fatalf("SendPrompt error = %v, want verification failure for Default mode", err)
	}
	if keys := collectSendKeysCalls(fr.calledWith("send-keys")); !slices.Equal(keys, []string{"Enter"}) {
		t.Fatalf("send keys = %q, want one submission", keys)
	}
	if msgs, err := store.Messages(ctx, sess.ID, 0, 10); err != nil || len(msgs) != 0 {
		t.Fatalf("director messages = %v, err = %v, want no persisted follow-up", msgs, err)
	}
}

func TestWaitForCodexFollowup(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		name := "ignores a matching user row before baseline"
		if delayed {
			name = "verifies delayed steering against the active turn mode"
		}
		t.Run(name, func(t *testing.T) {
			cs := openTestConvStore(t)
			rt := &Runtime{convStore: cs}
			ctx := context.Background()
			const convKey = "director:test"
			const prompt = "revise this"
			if _, err := cs.GetOrCreateConversation(ctx, convKey, "", ""); err != nil {
				t.Fatal(err)
			}
			baseline := time.Now()
			old := baseline.Add(-time.Second)
			if err := cs.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{
				{Role: "collaboration_mode", PayloadJSON: `{"payload":{"collaboration_mode_kind":"plan"}}`, Ts: old},
				{Role: "user", RenderedText: "USER: " + prompt, Ts: old},
			}); err != nil {
				t.Fatal(err)
			}

			budget := 20 * time.Millisecond
			if delayed {
				budget = 2 * time.Second
				appendDone := make(chan error, 1)
				time.AfterFunc(50*time.Millisecond, func() {
					appendDone <- cs.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{
						{Role: "user", RenderedText: "USER: " + prompt, Ts: time.Now()},
					})
				})
				defer func() {
					if err := <-appendDone; err != nil {
						t.Error(err)
					}
				}()
			}
			ok, err := rt.waitForCodexFollowup(ctx, convKey, baseline, prompt, true, budget)
			if err != nil || ok != delayed {
				t.Fatalf("waitForCodexFollowup() = %v, %v, want %v, nil", ok, err, delayed)
			}
		})
	}
}

func TestSendPromptFollowUp_CodexSlashCommandDoesNotRequireRollout(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)
	var submits int
	rt.tmux = tmux.New(tmux.WithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "capture-pane":
			if submits < 2 {
				return []byte("› /status"), nil
			}
			return []byte("› Ask Codex to do anything"), nil
		case "display-message":
			return []byte("0"), nil
		case "send-keys":
			if args[len(args)-1] == "Enter" {
				submits++
			}
		}
		return fr.run(ctx, args...)
	}))
	ctx := context.Background()
	sess, err := store.Create(ctx, "codex", false, "test", "@status")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SendPrompt(ctx, sess.ID, "/status", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 3 || submits != 2 {
		t.Fatalf("send keys = %v, want one command and one Enter retry", calls)
	}
}

// TestSendPromptFollowUp_ClaudeWithSessionIDUsesVerifiedPath verifies AC4's
// primary condition: a claude-family session with a persisted ClaudeSessionID
// routes the follow-up prompt through the verified path, invoking
// verifyClaudeSessionUserTurnFn scoped to that session's ClaudeSessionID.
func TestSendPromptFollowUp_ClaudeWithSessionIDUsesVerifiedPath(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	const wantSessionID = "77777777-7777-7777-7777-777777777777"
	var gotSessionID string
	var verifierCalled bool
	rt.verifyClaudeSessionUserTurnFn = func(_ context.Context, _, claudeSessionID string, _ time.Time, _ string, _ time.Duration) (bool, error) {
		verifierCalled = true
		gotSessionID = claudeSessionID
		return true, nil
	}

	sess, err := store.Create(context.Background(), "claude", false, "test", "@70d")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.SetClaudeSessionID(context.Background(), sess.ID, wantSessionID); err != nil {
		t.Fatalf("SetClaudeSessionID: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "follow up", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	if !verifierCalled {
		t.Fatal("verifyClaudeSessionUserTurnFn was not called for a claude session with a persisted ClaudeSessionID")
	}
	if gotSessionID != wantSessionID {
		t.Errorf("verifier called with claudeSessionID = %q, want %q", gotSessionID, wantSessionID)
	}
}

// TestSendPromptFollowUp_UnknownRegistryAgentUsesUnverifiedPath guards against
// isClaude defaulting to true when the session's AgentName is no longer
// present in the registry (e.g. a custom Claude agent config was removed
// after the session was created). Even with a persisted ClaudeSessionID, an
// unresolvable agent must fall back to the unverified path rather than
// defaulting to claude-family.
func TestSendPromptFollowUp_UnknownRegistryAgentUsesUnverifiedPath(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)
	verifierCalled := false
	rt.verifyClaudeSessionUserTurnFn = func(context.Context, string, string, time.Time, string, time.Duration) (bool, error) {
		verifierCalled = true
		return true, nil
	}

	sess, err := store.Create(context.Background(), "removed-custom-agent", false, "test", "@70e")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.SetClaudeSessionID(context.Background(), sess.ID, "should-be-ignored-for-unknown-agent"); err != nil {
		t.Fatalf("SetClaudeSessionID: %v", err)
	}
	if _, ok := rt.registry.Get(sess.AgentName); ok {
		t.Fatalf("test setup: agent %q unexpectedly found in registry", sess.AgentName)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "follow up", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	if verifierCalled {
		t.Error("verifyClaudeSessionUserTurnFn must not be called when the session's agent is not found in the registry")
	}
}

func TestSendPrompt_PlanModePrefix(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "footer shift+tab to cycle  plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	// Create session with PlanMode=true so this is not a transition — avoids
	// the registry lookup and approval detector setup, keeping the test focused
	// on the prefix and plain-text delivery assertions.
	sess, err := store.Create(context.Background(), "claude", true, "test", "@11")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "plan this", true); err != nil {
		t.Fatalf("SendPrompt planMode=true: %v", err)
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	storedText := extractStoredText(t, msgs[0].Payload)
	if !strings.HasPrefix(storedText, "Plan Mode\n\n") {
		t.Errorf("planMode=true stored text %q does not start with 'Plan Mode\\n\\n'", storedText)
	}
	if !strings.HasSuffix(storedText, "plan this") {
		t.Errorf("planMode=true stored text %q does not end with 'plan this'", storedText)
	}

	// The text sent to the claude process must be the original prompt only.
	// BTab is not expected here since plan mode is already on (idempotent path).
	skCalls := fr.calledWith("send-keys")
	var textCalls [][]string
	for _, c := range skCalls {
		if _, ok := extractSendKeysText(c); ok {
			textCalls = append(textCalls, c)
		}
	}
	if len(textCalls) == 0 {
		t.Fatal("no literal send-keys call for prompt text")
	}
	sentText, _ := extractSendKeysText(textCalls[0])
	if strings.HasPrefix(sentText, "Plan Mode") {
		t.Errorf("planMode=true: plan mode prefix should NOT be sent to claude, got %q", sentText)
	}
	if sentText != "plan this" {
		t.Errorf("planMode=true: text sent to claude = %q, want %q", sentText, "plan this")
	}
}

// TestSendPrompt_PlanMode_Transition_BTabBeforeText verifies that when
// planMode=true and the session's stored PlanMode is false (a transition),
// a BTab keystroke is sent to the TUI before the prompt text.
func TestSendPrompt_PlanMode_Transition_BTabBeforeText(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// First capture is SendPrompt's usage-limit-menu check; second shows no
	// plan mode footer; third (after BTab) shows "plan mode on".
	fr.seqResp = map[string][]string{
		"capture-pane": {"no footer yet", "no footer yet", "footer shift+tab to cycle  plan mode on"},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	// PlanMode=false in store so transition path is taken.
	sess, err := store.Create(context.Background(), "claude", false, "test", "@pm-trans")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "plan this again", true); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	// Verify BTab was sent at least once.
	btabCalls := collectSendKeysCalls(fr.calledWith("send-keys"))
	hasBTab := false
	for _, k := range btabCalls {
		if k == "BTab" {
			hasBTab = true
		}
	}
	if !hasBTab {
		t.Error("expected BTab send-keys call when transitioning to plan mode, got none")
	}

	// Verify BTab precedes the literal prompt text in the recorded call order.
	allCalls := fr.calledWith("send-keys")
	btabIdx, textIdx := -1, -1
	for i, c := range allCalls {
		if len(c) > 0 && c[len(c)-1] == "BTab" {
			if btabIdx == -1 {
				btabIdx = i
			}
		}
		if txt, ok := extractSendKeysText(c); ok && txt == "plan this again" {
			textIdx = i
		}
	}
	if btabIdx == -1 {
		t.Fatal("no BTab send-keys call found")
	}
	if textIdx == -1 {
		t.Fatal("no literal send-keys call for prompt text found")
	}
	if btabIdx >= textIdx {
		t.Errorf("BTab call (index %d) must precede prompt text call (index %d)", btabIdx, textIdx)
	}
}

// TestSendPrompt_PlanMode_Transition_UpdatesStore verifies that a planMode=true
// send on a PlanMode=false session updates the store plan_mode back to true.
func TestSendPrompt_PlanMode_Transition_UpdatesStore(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "footer shift+tab to cycle  plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "claude", false, "test", "@pm-store")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "replan", true); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	updated, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if !updated.PlanMode {
		t.Error("store PlanMode should be true after transition send, got false")
	}
}

// TestSendPrompt_PlanMode_AlreadyOn_Idempotent verifies that when planMode=true
// and the pane already shows "plan mode on", no BTab cycles occur.
func TestSendPrompt_PlanMode_AlreadyOn_Idempotent(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "footer shift+tab to cycle  plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	// PlanMode already true — idempotent path.
	sess, err := store.Create(context.Background(), "claude", true, "test", "@pm-idem")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "idempotent prompt", true); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	// No BTab should be sent (pane already shows plan mode on).
	for _, k := range collectSendKeysCalls(fr.calledWith("send-keys")) {
		if k == "BTab" {
			t.Errorf("idempotent path: unexpected BTab send-keys call")
		}
	}

	// Prompt text must still be delivered.
	var found bool
	for _, c := range fr.calledWith("send-keys") {
		if txt, ok := extractSendKeysText(c); ok && txt == "idempotent prompt" {
			found = true
		}
	}
	if !found {
		t.Error("prompt text not delivered to TUI on idempotent path")
	}
}

// TestSendPrompt_PlanMode_VerificationFailure_AbortNoMessage verifies that when
// plan-mode re-entry cannot be confirmed, SendPrompt returns a non-nil error and
// neither the prompt text nor a user message is stored.
func TestSendPrompt_PlanMode_VerificationFailure_AbortNoMessage(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "no plan mode footer here",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "claude", false, "test", "@pm-fail")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.SendPrompt(context.Background(), sess.ID, "should not be delivered", true)
	if err == nil {
		t.Fatal("expected error when plan-mode verification fails, got nil")
	}
	if !strings.Contains(err.Error(), "plan mode") {
		t.Errorf("error %q does not contain 'plan mode'", err.Error())
	}

	// No user message should be stored.
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("expected 0 stored messages after verification failure, got %d", len(msgs))
	}

	// Prompt text must not have been sent to the TUI.
	for _, c := range fr.calledWith("send-keys") {
		if txt, ok := extractSendKeysText(c); ok && txt == "should not be delivered" {
			t.Errorf("prompt text must not be sent to TUI on verification failure, got call %v", c)
		}
	}
}

func TestSendPrompt_NoPlanModePrefix(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@12")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "hello", false); err != nil {
		t.Fatalf("SendPrompt planMode=false: %v", err)
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	storedText := extractStoredText(t, msgs[0].Payload)
	if strings.HasPrefix(storedText, "Plan Mode") {
		t.Errorf("planMode=false: stored text %q should not start with Plan Mode", storedText)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("no send-keys call")
	}
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if strings.HasPrefix(sentText, "{") {
		t.Errorf("planMode=false: send-keys must deliver plain text, not JSON: %q", sentText)
	}
}

// TestSendPrompt_FailedSendDoesNotStoreMessage verifies that if tmux.SendPrompt
// fails (e.g. window already gone), no user message is written to the store.
func TestSendPrompt_FailedSendDoesNotStoreMessage(t *testing.T) {
	store := openTestStoreRT(t)
	fr := &fakeRunner{resp: map[string]string{}}
	origRun := fr.run
	failRun := func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "send-keys" {
			return nil, fmt.Errorf("tmux: no such window")
		}
		return origRun(ctx, args...)
	}
	tc := tmux.New(tmux.WithRunner(failRun))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn

	sess, err := store.Create(context.Background(), "claude", false, "test", "@failwin")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.SendPrompt(context.Background(), sess.ID, "should not store", false)
	if err == nil {
		t.Fatal("expected error when send fails, got nil")
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("expected 0 stored messages after failed send, got %d", len(msgs))
	}
}

// --- RespondPermission tests ---

func TestRespondPermission_UnknownRequestID(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@20")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.RespondPermission(context.Background(), sess.ID, "req_unknown", "allow")
	if !errors.Is(err, ErrNoPendingPermission) {
		t.Errorf("got %v, want ErrNoPendingPermission", err)
	}
}

func TestRespondPermission_Allow(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@21")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	perm := json.RawMessage(`{"type":"permission_request","request_id":"req_001","tool_name":"Bash","input":{"command":"ls"}}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "permission_request", perm); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}

	if err := rt.RespondPermission(context.Background(), sess.ID, "req_001", "allow"); err != nil {
		t.Fatalf("RespondPermission: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("Status = %q, want active", got.Status)
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	found := false
	for _, m := range msgs {
		if m.Type != "system" {
			continue
		}
		var p struct {
			Kind      string `json:"kind"`
			RequestID string `json:"request_id"`
			Decision  string `json:"decision"`
		}
		if json.Unmarshal(m.Payload, &p) == nil && p.Kind == "permission_decision" {
			if p.RequestID == "req_001" && p.Decision == "allow" {
				found = true
			}
		}
	}
	if !found {
		t.Error("permission_decision system message not found")
	}

	// send-keys must deliver the plain keystroke "2" (Yes always).
	skCalls := fr.calledWith("send-keys")
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "2" {
		t.Errorf("allow keystroke text = %q, want \"2\"", sentText)
	}
}

func TestRespondPermission_AllowOnce(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@22")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	perm := json.RawMessage(`{"type":"permission_request","request_id":"req_002","tool_name":"Edit"}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "permission_request", perm); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	if err := rt.RespondPermission(context.Background(), sess.ID, "req_002", "allow_once"); err != nil {
		t.Fatalf("RespondPermission: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "1" {
		t.Errorf("allow_once keystroke text = %q, want \"1\"", sentText)
	}
}

func TestRespondPermission_Deny(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@23")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	perm := json.RawMessage(`{"type":"permission_request","request_id":"req_003","tool_name":"Bash"}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "permission_request", perm); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	if err := rt.RespondPermission(context.Background(), sess.ID, "req_003", "deny"); err != nil {
		t.Fatalf("RespondPermission: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "3" {
		t.Errorf("deny keystroke text = %q, want \"3\"", sentText)
	}
}

func TestRespondPermission_InvalidDecision(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@24")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	perm := json.RawMessage(`{"type":"permission_request","request_id":"req_004"}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "permission_request", perm); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	err = rt.RespondPermission(context.Background(), sess.ID, "req_004", "maybe")
	if err == nil {
		t.Error("expected error for invalid decision, got nil")
	}
}

// --- Close tests ---

func TestClose_SetsStatusClosed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "@5\t1\texisting\t0\t/tmp\t",
		"new-window":   "@40",
		"send-keys":    "",
		"kill-window":  "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if err := rt.Close(context.Background(), sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "closed" {
		t.Errorf("Status = %q, want closed", got.Status)
	}
}

func TestClose_Idempotent(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@41",
		"send-keys":    "",
		"kill-window":  "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if err := rt.Close(context.Background(), sess.ID); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	err := rt.Close(context.Background(), sess.ID)
	if err != nil && !strings.Contains(err.Error(), "no session") {
		t.Errorf("second Close: %v", err)
	}
}

// --- EndSession tests ---

func TestEndSession_SetsStatusClosed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "@5\t1\texisting\t0\t/tmp\t",
		"new-window":   "@42",
		"send-keys":    "",
		"kill-window":  "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if err := rt.EndSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("EndSession: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "closed" {
		t.Errorf("Status = %q, want closed", got.Status)
	}
}

func TestEndSession_Idempotent(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@43",
		"send-keys":    "",
		"kill-window":  "",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeSpawnableSession(t, store)

	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if err := rt.EndSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("first EndSession: %v", err)
	}
	if err := rt.EndSession(context.Background(), sess.ID); err != nil {
		t.Errorf("second EndSession: got %v, want nil", err)
	}
}

func TestEndSession_UnknownSessionIsNoop(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)

	if err := rt.EndSession(context.Background(), "d-nosuchsession"); err != nil {
		t.Errorf("EndSession on unknown session: got %v, want nil", err)
	}
}

// --- UpdateTmuxWindow store test ---

func TestUpdateTmuxWindow(t *testing.T) {
	s := openTestStoreRT(t)
	ctx := context.Background()

	sess, err := s.Create(ctx, "claude-director", false, "", "old-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := s.UpdateTmuxWindow(ctx, sess.ID, "@99"); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.TmuxWindow != "@99" {
		t.Errorf("TmuxWindow = %q, want @99", got.TmuxWindow)
	}
}

// TestSpawnClaude_MessageStoredBeforeDelivery verifies the kickoff message is
// in the store before send-keys is called.
func TestSpawnClaude_MessageStoredBeforeDelivery(t *testing.T) {
	store := openTestStoreRT(t)
	var sessID string
	var msgCountAtSendKeys int

	innerFr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@77",
	})
	checkRun := func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "send-keys" && sessID != "" {
			msgs, _ := store.Messages(ctx, sessID, 0, 10000)
			msgCountAtSendKeys = len(msgs)
		}
		return innerFr.run(ctx, args...)
	}
	tc := tmux.New(tmux.WithRunner(checkRun))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess := makeSpawnableSession(t, store)
	sessID = sess.ID
	if err := rt.Spawn(context.Background(), sess, "kick", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if msgCountAtSendKeys < 1 {
		t.Errorf("expected at least 1 stored message when send-keys was called, got %d", msgCountAtSendKeys)
	}
}

// --- AnswerQuestion tests ---

// collectSendKeysCalls extracts the sequence of tmux key-name arguments from
// all send-keys calls (those without -l flag, i.e. named keys like "Down",
// "Enter") in the order they were recorded by the fakeRunner.
func collectSendKeysCalls(calls [][]string) []string {
	var keys []string
	for _, call := range calls {
		if len(call) == 0 || call[0] != "send-keys" {
			continue
		}
		// Named-key send-keys: "send-keys" "-t" TARGET KEY (no -l flag)
		// Skip calls that have -l flag (those are literal text sends).
		hasLiteral := false
		for _, arg := range call {
			if arg == "-l" {
				hasLiteral = true
				break
			}
		}
		if hasLiteral {
			continue
		}
		// Last element is the key name.
		if last := call[len(call)-1]; last != "-t" {
			keys = append(keys, last)
		}
	}
	return keys
}

// TestAnswerQuestion_DefaultOptionSelectsWithEnter verifies that selecting the
// first (default) option of a single-select question emits Enter to select, then
// Right to the Submit tab and Enter — no Down-to-Submit row, no Space.
func TestAnswerQuestion_DefaultOptionSelectsWithEnter(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", ""},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@30")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Alpha"}, CustomText: ""}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Enter selects Alpha (idx 0, no Downs needed), Right to Submit tab, Enter submits.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_NonDefaultOptionNavigates verifies that selecting a
// non-default option navigates to it with Down before the Enter select, then
// Right to Submit tab and Enter.
func TestAnswerQuestion_NonDefaultOptionNavigates(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", ""},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@31")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Beta"}, CustomText: ""}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Down to Beta (idx 1), Enter selects it, Right to Submit tab, Enter submits.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (selecting non-default option must navigate there first)", got, want)
	}
}

// TestAnswerQuestion_MultiSelectTogglesWithEnter verifies that multi-select
// questions navigate to each selected option and send Enter to toggle it
// (not Space as in the old TUI model).
func TestAnswerQuestion_MultiSelectTogglesWithEnter(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", ""},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@32")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: true, Options: []string{"X", "Y", "Z"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"X", "Z"}, CustomText: ""}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// X at idx 0: Enter (toggle). Z at idx 2: Down×2, Enter (toggle). Right to Submit tab, Enter submits.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Down", "Down", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_FinalMultiSelectMultipleSelections is a regression test
// for orcha-repfw: when the final question of a two-question form is a
// multi-select with multiple options selected, the pane just before the
// trailing Right press still shows an ACTIVE question tab (❯ option cursor
// present) even though "✔ Submit" already appears in the tab row. The old
// pre-Right shortcut used paneHasPendingAskUserQuestionSubmit, which ORs in
// tuipending.DetectAskUserQuestionForm and matches this active pane, so it
// skipped the required Right+Enter and drained a form still on the question
// tab (timing out with "form remained after submit attempt"). This test
// fails against the unfixed code and passes once the shortcut is narrowed to
// paneLooksLikeAskUserQuestionReviewSubmit / paneLooksLikeAskUserQuestionSubmitTab.
func TestAnswerQuestion_FinalMultiSelectMultipleSelections(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	activeMultiSelectPane := "← ☒ Q1  ☐ Q2  ✔ Submit →\n" +
		"\n" +
		"Which options apply?\n" +
		"  1. [✔] X\n" +
		"❯ 2. [✔] Y\n" +
		"  3. [✔] Z\n" +
		"  4. [ ] W\n" +
		"─────────────────────────────\n" +
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel\n"
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip",             // normalization check — not submit-tab
			"q0-presig",                              // Q0 selectPrePane
			"1. Alpha\n2. Beta",                      // Q0 resolve: still active → Right is needed
			"1. [ ] X\n2. [ ] Y\n3. [ ] Z\n4. [ ] W", // advance-wait: Q1 body accepted
			activeMultiSelectPane,                    // pre-Right capture on final question
			"pane-submitted",                         // drain capture: form gone after Right+Enter
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@50")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Alpha", "Beta"}},
		{MultiSelect: true, Options: []string{"X", "Y", "Z", "W"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Alpha"}},
		{SelectedOptions: []string{"X", "Y", "Z"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Enter (select Alpha), Right (advance to Q1 tab).
	// Q1: Enter (X), Down, Enter (Y), Down, Enter (Z), Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Down", "Enter", "Down", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_CustomTextNavigatesToOtherField verifies that a non-empty
// CustomText navigates past all regular options (to the "Other" slot), presses
// Enter to open the input, waits for the pane to change, types the literal,
// commits with Enter, waits for the input to close, then presses Right+Enter to submit.
func TestAnswerQuestion_CustomTextNavigatesToOtherField(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture sequence for single-question custom text (last Q → no preSig capture):
	//   1. openSig capture (before Enter to open input)
	//   2. open-wait poll (input opens → different from openSig)
	//   3. commit-wait poll (input closes → different from postOpenSig)
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"pane-custom-before",
			"pane-custom-after",
			"pane-committed",
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@33")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"A", "B"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{}, CustomText: "custom answer"}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Down×2 to Other slot, Enter (open input), Enter (commit text), Right (Submit tab), Enter (submit).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"Down", "Down", "Enter", "Enter", "Right", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("named keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "custom answer" {
		t.Errorf("literal texts = %v, want [\"custom answer\"]", literalTexts)
	}
}

// TestAnswerQuestion_TwoSingleSelectDefaultOptions verifies that a 2-question
// single-select form with the first option selected for each question emits
// Right to advance between tabs and Right+Enter to submit the last.
func TestAnswerQuestion_TwoSingleSelectDefaultOptions(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// 2-question form: advance-wait pane contains Q1's numbered options.
	// A separate non-numbered selectPrePane for Q1 prevents numbered-form detection.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-presig",
			"1. Alpha\n2. Beta\n3. Gamma", // Q0 resolve: still active → Right is needed
			"1. Red\n2. Green\n3. Blue",   // advance-wait: Q1 options → accepted
			"q1-select-pre",               // Q1 selectPrePane (no "1. " → non-numbered)
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@40")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Alpha", "Beta", "Gamma"}},
		{MultiSelect: false, Options: []string{"Red", "Green", "Blue"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Alpha"}},
		{SelectedOptions: []string{"Red"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Enter (select Alpha), Right (advance to Q1 tab).
	// Q1: Enter (select Red), Right (advance to Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_TwoSingleSelectNonDefaultOptions verifies that navigating
// to non-default options in a 2-question form works correctly. Q1's navigation
// must start fresh from its own first option, not from Q0's final cursor position.
func TestAnswerQuestion_TwoSingleSelectNonDefaultOptions(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", "q0-presig", "1. Alpha\n2. Beta\n3. Gamma", "1. Red\n2. Green\n3. Blue", "q1-select-pre"},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@41")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Alpha", "Beta", "Gamma"}},
		{MultiSelect: false, Options: []string{"Red", "Green", "Blue"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Beta"}},
		{SelectedOptions: []string{"Red"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Down (to Beta), Enter (select), Right (advance to Q1 tab).
	// Q1: Enter (select Red), Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_TwoSingleSelectBothNonDefault verifies navigation when
// both questions have non-default selections. Q1's navigation must start fresh
// from its own first option, not from Q0's final position.
func TestAnswerQuestion_TwoSingleSelectBothNonDefault(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", "q0-presig", "1. Alpha\n2. Beta\n3. Gamma", "1. Red\n2. Green\n3. Blue", "q1-select-pre"},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@42")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Alpha", "Beta", "Gamma"}},
		{MultiSelect: false, Options: []string{"Red", "Green", "Blue"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Gamma"}},
		{SelectedOptions: []string{"Blue"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Down×2 (to Gamma), Enter, Right (advance to Q1 tab).
	// Q1: Down×2 (to Blue), Enter, Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Down", "Enter", "Right", "Down", "Down", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_SingleSelectAndMultiSelectMixed verifies correct key
// emission for a form with one single-select question followed by one
// multi-select question.
func TestAnswerQuestion_SingleSelectAndMultiSelectMixed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", "q0-presig", "1. Alpha\n2. Beta\n3. Gamma", "1. X\n2. Y\n3. Z"},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@43")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Alpha", "Beta", "Gamma"}},
		{MultiSelect: true, Options: []string{"X", "Y", "Z"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Beta"}},
		{SelectedOptions: []string{"X", "Z"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Down (to Beta), Enter (select), Right (advance to Q1 tab).
	// Q1: Enter (X idx 0), Down×2 (to Z), Enter (Z), Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Enter", "Right", "Enter", "Down", "Down", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_CustomTextInFirstOfTwoQuestions verifies that a custom
// text answer in Q0 followed by a radio selection in Q1 emits the correct keys.
// After committing the text, the driver presses Right to advance (not Down-to-Next).
func TestAnswerQuestion_CustomTextInFirstOfTwoQuestions(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture-pane sequence for Q0 CustomText in a multi-question form:
	//   "pane-q0-custom-before" openSig before the open-input Enter
	//   "pane-q0-custom-after"  open-wait fires → postOpenSig
	//   "pane-q0-committed"     commit-wait fires (input closed)
	//   "1. A\n2. B"            resolve capture right before Right advance — still Q0
	//   "1. X\n2. Y"           advance-wait: Q1 numbered options in body → accepted
	//   "q1-select-pre X Y"    selectPrePane for Q1 (last, non-numbered)
	//   "q1-select-pre X Y"    pre-Right check — still active question, not submit/review
	//   testFinalSubmitTabPane post-Right settle wait — Submit tab focused
	//   testAskUserQuestionIdlePane post-submit drain check — AUQ UI gone
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"pane-q0-custom-before",
			"pane-q0-custom-after",
			"pane-q0-committed",
			"1. A\n2. B",        // Q0 resolve: still active → Right is needed
			"1. X\n2. Y",        // Q1 numbered options → advance accepted
			"q1-select-pre X Y", // selectPrePane for Q1 (last)
			"q1-select-pre X Y", // pre-Right check
			testFinalSubmitTabPane,
			testAskUserQuestionIdlePane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@44")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A", "B"}},
		{MultiSelect: false, Options: []string{"X", "Y"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{}, CustomText: "hello"},
		{SelectedOptions: []string{"Y"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Down×2 (to Other), Enter (open), [literal "hello"], Enter (commit), Right (advance to Q1 tab).
	// Q1: Down (to Y), Enter (select Y), Right (Submit tab), Enter (submit).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"Down", "Down", "Enter", "Enter", "Right", "Down", "Enter", "Right", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("named keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "hello" {
		t.Errorf("literal texts = %v, want [\"hello\"]", literalTexts)
	}

	if got := len(fr.calledWith("capture-pane")); got != 10 {
		t.Errorf("capture-pane call count = %d, want 10", got)
	}
}

// TestAnswerQuestion_AllCustomTextTwoQuestions is a regression guard for
// multi-question forms where every answer uses CustomText. Each question emits:
// Down×N (to Other), Enter (open input), literal text, Enter (commit), Right (advance/submit).
func TestAnswerQuestion_AllCustomTextTwoQuestions(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture sequence:
	// Q0: openSig, open-wait, commit-wait, preSig, advance-wait (Q1 options) = 5 captures
	// Q1: openSig, open-wait, commit-wait = 3 captures (last Q, no preSig)
	//   + pre-Right check + post-Right settle wait + post-submit drain check = 3.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-open-before", "q0-open-after", "q0-committed",
			"1. A\n2. B", "1. X\n2. Y", // resolve (still Q0), advance-wait: Q1 numbered options
			"q1-open-before", "q1-open-after", "q1-committed",
			"q1-committed", // pre-Right check — still active question, not submit/review
			testFinalSubmitTabPane,
			testAskUserQuestionIdlePane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@45")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A", "B"}},
		{MultiSelect: false, Options: []string{"X", "Y"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{}, CustomText: "answer0"},
		{SelectedOptions: []string{}, CustomText: "answer1"},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Down×2 (Other), Enter (open), Enter (commit), Right (advance to Q1 tab).
	// Q1: Down×2 (Other), Enter (open), Enter (commit), Right (Submit tab), Enter (submit).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{
		"Down", "Down", "Enter", "Enter", "Right",
		"Down", "Down", "Enter", "Enter", "Right", "Enter",
	}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("named keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	wantLiterals := []string{"answer0", "answer1"}
	if !slicesEqual(literalTexts, wantLiterals) {
		t.Errorf("literal texts = %v, want %v", literalTexts, wantLiterals)
	}

	if got := len(fr.calledWith("capture-pane")); got != 12 {
		t.Errorf("capture-pane call count = %d, want 12", got)
	}
}

// TestAnswerQuestion_SessionNotFound returns an error for unknown sessions.
func TestAnswerQuestion_SessionNotFound(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"A", "B"}}}
	err := rt.AnswerQuestion(context.Background(), "d-nosuch", specs, []AnswerEntry{{SelectedOptions: []string{"A"}}})
	if err == nil {
		t.Fatal("expected error for unknown session, got nil")
	}
}

// TestAnswerQuestion_PerQuestionPacing_HappyPath verifies that a 2-question form
// sends all key batches in order and returns nil when the pane changes between
// questions. This exercises the capture preSig → Right → poll loop.
func TestAnswerQuestion_PerQuestionPacing_HappyPath(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Q0 non-last: advance-wait requires Q1 body content (numbered options).
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", "q0-presig", "1. Yes\n2. No", "1. Red\n2. Blue", "q1-select-pre"},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@50")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Yes", "No"}},
		{MultiSelect: false, Options: []string{"Red", "Blue"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"No"}},
		{SelectedOptions: []string{"Red"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion happy path: %v", err)
	}

	// Q0: Down (to No), Enter (select), Right (advance to Q1 tab).
	// Q1: Enter (select Red), Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// 2 capture-pane calls: preSig0, advance-poll0.
	captureCalls := fr.calledWith("capture-pane")
	if len(captureCalls) < 2 {
		t.Errorf("capture-pane calls = %d, want >= 2", len(captureCalls))
	}
}

// TestAnswerQuestion_PerQuestionPacing_Timeout verifies that AnswerQuestion
// returns a non-nil error identifying the stalled question, and sends no
// further keys, when the pane never resolves to any known question tab
// before the manual-advance Right (orcha-4izcsx acceptance test 8).
func TestAnswerQuestion_PerQuestionPacing_Timeout(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// selectPrePane and the resolve capture both return "stuck-pane" — it
	// matches neither spec, so the active tab can never be identified.
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", "stuck-pane"},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@51")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Yes", "No"}},
		{MultiSelect: false, Options: []string{"A", "B"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Yes"}},
		{SelectedOptions: []string{"A"}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion timeout: want error when the active tab cannot be identified, got nil")
	}
	if !strings.Contains(err.Error(), "question 2") {
		t.Errorf("error %q does not mention question 2 (one-based expected next question)", err.Error())
	}

	// No key beyond the Q0 selection Enter may be sent once the active tab
	// cannot be identified.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (no keys sent past the unresolved transition)", got, want)
	}
}

// TestAnswerQuestion_LateDetectionAlreadyAdvanced is the direct regression
// test for orcha-4izcsx: selecting question 2's option auto-advances the TUI
// to question 3 before the resolve capture runs. The old code sent an
// unconditional Right in this situation, which skipped question 3 entirely
// (it landed on question 4 instead) and left it unanswered. The fix must
// send no Right at that transition and drive question 3 normally.
func TestAnswerQuestion_LateDetectionAlreadyAdvanced(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip",    // normalization check — not submit-tab
			"q0-pre",                        // Q0 selectPrePane (non-numbered)
			"Backend scope pane",            // Q0 resolve: still active → Right is needed
			"Card split pane",               // Q1 advance-wait: matches spec[1]
			"q1-pre",                        // Q1 selectPrePane (non-numbered)
			"QA card pane already advanced", // Q1 resolve: pane already shows Q2 — no Right here
			"QA card select pane",           // Q2 selectPrePane (non-numbered)
			"QA card pane still active",     // Q2 resolve: still active → Right is needed
			"Runtime pane options",          // Q3 advance-wait: matches spec[3]
			"q3-pre",                        // Q3 selectPrePane (last, non-numbered)
			"q3-pre",                        // pre-Right check (isLastQ, unaffected)
			testFinalSubmitTabPane,          // post-Right settle wait
			testAskUserQuestionIdlePane,     // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@70")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Backend scope"},
		{MultiSelect: false, Options: []string{"A1", "B1"}, Question: "Card split"},
		{MultiSelect: false, Options: []string{"A2", "B2"}, Question: "QA card"},
		{MultiSelect: false, Options: []string{"A3", "B3"}, Question: "Runtime"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{"A1"}},
		{SelectedOptions: []string{"A2"}},
		{SelectedOptions: []string{"A3"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// The two Enters for Q1 and Q2 selection are adjacent with no Right
	// between them — proof that no Right was sent at the already-advanced
	// transition, and that question 3 (QA card) was driven, not skipped.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (question 3 must be driven, never skipped)", got, want)
	}
}

// TestAnswerQuestion_OvershootRewindsWithLeft is the regression test for
// resolution-ladder case 3 (orcha-4izcsx): the resolve capture shows the pane
// has landed past the expected next question. The driver must rewind with
// exactly (active - expected) Left presses — never a blind Right — and then
// confirm it landed on the expected question.
func TestAnswerQuestion_OvershootRewindsWithLeft(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-pre",                     // Q0 selectPrePane (non-numbered)
			"Zero picker pane",           // Q0 resolve: still active → Right is needed
			"One picker pane",            // Q1 advance-wait: matches spec[1]
			"q1-pre",                     // Q1 selectPrePane (non-numbered)
			"Three picker pane",          // Q1 resolve: pane overshot to Q3 (active=3, expected=2)
			"Two picker pane",            // post-Left wait: now shows Q2 — accepted
			"q2-pre",                     // Q2 selectPrePane (non-numbered)
			"Two picker pane",            // Q2 resolve: still active → Right is needed
			"Three picker pane",          // Q3 advance-wait: matches spec[3]
			"q3-pre",                     // Q3 selectPrePane (last, non-numbered)
			"q3-pre",                     // pre-Right check (isLastQ, unaffected)
			testFinalSubmitTabPane,
			testAskUserQuestionIdlePane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@71")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Zero picker"},
		{MultiSelect: false, Options: []string{"A1", "B1"}, Question: "One picker"},
		{MultiSelect: false, Options: []string{"A2", "B2"}, Question: "Two picker"},
		{MultiSelect: false, Options: []string{"A3", "B3"}, Question: "Three picker"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{"A1"}},
		{SelectedOptions: []string{"A2"}},
		{SelectedOptions: []string{"A3"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Left", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (exactly one Left, no Right, at the overshoot transition)", got, want)
	}

	leftCount := 0
	for _, k := range got {
		if k == "Left" {
			leftCount++
		}
	}
	if leftCount != 1 {
		t.Errorf("Left presses = %d, want exactly 1", leftCount)
	}
}

// TestAnswerQuestion_TransitionErrorUsesOneBasedNumbers verifies that a
// stalled second-to-third-question transition reports one-based question
// numbers ("question 3" / "question 2"), not the old zero-based phrasing
// ("question 2" / "question 1") that misdescribed which questions were
// involved (orcha-4izcsx). The error must also carry the expected question
// text and a pane excerpt.
func TestAnswerQuestion_TransitionErrorUsesOneBasedNumbers(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-pre",                     // Q0 selectPrePane (non-numbered)
			"Alpha check pane",           // Q0 resolve: still active → Right is needed
			"Beta check pane",            // Q1 advance-wait: matches spec[1]
			"q1-pre",                     // Q1 selectPrePane (non-numbered)
			"Beta check pane",            // Q1 resolve: still active → Right is needed
			"stuck pane no match",        // waitForTabContent poll for Q2: never matches — times out
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@72")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Alpha check"},
		{MultiSelect: false, Options: []string{"A1", "B1"}, Question: "Beta check"},
		{MultiSelect: false, Options: []string{"A2", "B2"}, Question: "Gamma check"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{"A1"}},
		{SelectedOptions: []string{"A2"}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when question 3's tab never appears, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 3", "question 2", "Gamma check"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "after question 1") {
		t.Errorf("error %q still uses the old zero-based phrasing (\"after question 1\")", msg)
	}
}

// TestAnswerQuestion_ResolveCaptureFailureIncludesDiagnostics verifies that
// the pre-advance resolve-capture error in AnswerQuestion's non-last
// resolution ladder (review orcha-jgel22, note 1471) names the expected
// question (one-based) and reports "no pane captured yet" since no pane was
// captured before this failure.
func TestAnswerQuestion_ResolveCaptureFailureIncludesDiagnostics(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip",             // normalization check — not submit-tab
			"q0-pre",                                 // Q0 selectPrePane (non-numbered)
			"\x00ERR:simulated capture-pane failure", // Q0 resolve capture: fails
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@73")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Alpha check"},
		{MultiSelect: false, Options: []string{"A1", "B1"}, Question: "Beta check"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{"A1"}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when the resolve capture fails, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 2", "Beta check", "no pane captured yet", "simulated capture-pane failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestAnswerQuestion_SendRightFailureIncludesDiagnostics verifies that when
// the resolve capture positively identifies the current tab (active==qIdx)
// but the subsequent Right key-send fails, the error names the expected next
// question and embeds the resolved pane's excerpt (review orcha-jgel22, note
// 1471).
func TestAnswerQuestion_SendRightFailureIncludesDiagnostics(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-pre",                     // Q0 selectPrePane (non-numbered)
			"Alpha check pane",           // Q0 resolve: still active → Right is attempted
		},
		"send-keys": {
			"",                                    // Enter selecting Q0's option
			"\x00ERR:simulated send-keys failure", // Right: fails
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@74")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Alpha check"},
		{MultiSelect: false, Options: []string{"A1", "B1"}, Question: "Beta check"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{"A1"}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when the Right send fails, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 2", "Beta check", "Alpha check pane", "simulated send-keys failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestAnswerQuestion_SendLeftFailureIncludesDiagnostics verifies that when
// the resolve capture detects an overshoot (active > qIdx+1) but a rewind
// Left key-send fails, the error names the expected next question and embeds
// the resolved pane's excerpt (review orcha-jgel22, note 1471).
func TestAnswerQuestion_SendLeftFailureIncludesDiagnostics(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-pre",                     // Q0 selectPrePane (non-numbered)
			"Two picker pane",            // Q0 resolve: overshot to question 3 (active=2)
		},
		"send-keys": {
			"",                                    // Enter selecting Q0's option
			"\x00ERR:simulated send-keys failure", // Left rewind: fails
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@75")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Zero picker"},
		{MultiSelect: false, Options: []string{"A1", "B1"}, Question: "One picker"},
		{MultiSelect: false, Options: []string{"A2", "B2"}, Question: "Two picker"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{"A1"}},
		{SelectedOptions: []string{"A2"}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when the Left rewind send fails, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 2", "One picker", "Two picker pane", "simulated send-keys failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestAnswerQuestion_ContentfulToContentless_UnresolvedFailsClosed verifies
// that when the CURRENT question has content (so its selection keypress could
// race an auto-advance) but the NEXT question spec is contentless (no Options,
// no Question), an unresolvable resolve-pane still fails closed with a
// diagnosable error rather than blindly sending Right. Only the narrower case
// where BOTH the current and next specs are contentless (no keypress could
// have raced anything) is exempt from resolution — see
// TestAnswerQuestion_EmptySpec_FallsBackToPaneChange.
func TestAnswerQuestion_ContentfulToContentless_UnresolvedFailsClosed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip",           // normalization check — not submit-tab
			"q0-pre",                               // Q0 selectPrePane (non-numbered)
			"unrecognized pane, TUI state unknown", // Q0 resolve: matches nothing → unresolved
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@73")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Zero pane"},
		{MultiSelect: false}, // contentless
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when the transition to a contentless next question is unresolvable, got nil")
	}
	if !strings.Contains(err.Error(), "cannot identify active tab") {
		t.Errorf("error %q does not report the unresolved-tab failure", err.Error())
	}

	// Only the Q0 selection Enter — no Right/Left sent from an unresolved position.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (no key sent once the active tab is unresolved)", got, want)
	}
}

// TestAnswerQuestion_ContentlessQuestionAlreadyAdvanced_NoRightSent verifies
// that a contentless middle question (no Options, no Question) which the TUI
// has already advanced past is detected via the general resolution ladder
// (active == qIdx+1) rather than a blind Right — the contentless question
// itself never receives a selection keypress, so there is nothing to answer
// on it, but the transition into it and past it must still be resolved
// positively wherever content allows.
func TestAnswerQuestion_ContentlessQuestionAlreadyAdvanced_NoRightSent(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-pre",                     // Q0 selectPrePane (non-numbered)
			"Zero pane matches",          // Q0 resolve: still active → Right is needed
			"Q1 landed, sig change",      // waitForTabContent falls back to waitForPaneChangeForTransition for contentless Q1: sig differs → accepted
			"Two pane matches",           // Q1 resolve: pane already shows Q2 (active=qIdx+1=2) → no Right
			"q2-pre",                     // Q2 selectPrePane (last, non-numbered)
			"q2-pre",                     // pre-Right check (isLastQ, unaffected)
			testFinalSubmitTabPane,       // post-Right settle wait
			testAskUserQuestionIdlePane,  // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@74")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Zero pane"},
		{MultiSelect: false}, // contentless
		{MultiSelect: false, Options: []string{"A2", "B2"}, Question: "Two pane"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{}},
		{SelectedOptions: []string{"A2"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (no key sent while transitioning past the already-advanced contentless question)", got, want)
	}
}

// TestWaitForTabContent_CtxDoneIncludesExpectedAndPane verifies that the
// ctx-done branch of waitForTabContent — previously bare, per review
// orcha-jgel22 — names the expected question and embeds a sanitized pane
// excerpt (falling back to an explicit "no pane captured yet" marker when the
// context is cancelled before any capture completes) so the failure remains
// diagnosable.
func TestWaitForTabContent_CtxDoneIncludesExpectedAndPane(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": "stuck pane, no match"})
	rt := makeRuntimeWithFake(t, store, fr)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	specs := []QuestionSpec{
		{Options: []string{"A", "B"}},
		{Options: []string{"A", "B"}}, // qIdx=1: advancing from here
		{Options: []string{"A", "B"}, Question: "Gamma check"},
	}
	_, err := rt.waitForTabContent(ctx, "window", "pre-sig", specs, 2, 1)
	if err == nil {
		t.Fatal("waitForTabContent: want error on cancelled context, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 3", "question 2", "Gamma check", "no pane captured yet"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestWaitForTabContent_CaptureErrorIncludesExpectedAndPane verifies that the
// capture-pane-error branch of waitForTabContent names the expected question
// and embeds a sanitized pane excerpt of the last successful capture.
func TestWaitForTabContent_CaptureErrorIncludesExpectedAndPane(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	fr.errResp = map[string]error{"capture-pane": errors.New("simulated capture-pane failure")}
	rt := makeRuntimeWithFake(t, store, fr)

	specs := []QuestionSpec{
		{Options: []string{"A", "B"}},
		{Options: []string{"A", "B"}}, // qIdx=1: advancing from here
		{Options: []string{"A", "B"}, Question: "Gamma check"},
	}
	_, err := rt.waitForTabContent(context.Background(), "window", "pre-sig", specs, 2, 1)
	if err == nil {
		t.Fatal("waitForTabContent: want error on capture-pane failure, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 3", "Gamma check", "no pane captured yet", "simulated capture-pane failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestWaitForNextQuestionContent_CtxDoneIncludesExpectedAndPane mirrors
// TestWaitForTabContent_CtxDoneIncludesExpectedAndPane for
// waitForNextQuestionContent's ctx-done branch.
func TestWaitForNextQuestionContent_CtxDoneIncludesExpectedAndPane(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": "stuck pane, no match"})
	rt := makeRuntimeWithFake(t, store, fr)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	specs := []QuestionSpec{
		{Options: []string{"A", "B"}}, // qIdx=0: advancing from here
		{Options: []string{"A", "B"}, Question: "Beta check"},
	}
	_, err := rt.waitForNextQuestionContent(ctx, "window", "pre-sig", specs, 1, 0, 2*time.Second)
	if err == nil {
		t.Fatal("waitForNextQuestionContent: want error on cancelled context, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 2", "question 1", "Beta check", "no pane captured yet"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestWaitForNextQuestionContent_CaptureErrorIncludesExpectedAndPane mirrors
// TestWaitForTabContent_CaptureErrorIncludesExpectedAndPane for
// waitForNextQuestionContent's capture-pane-error branch.
func TestWaitForNextQuestionContent_CaptureErrorIncludesExpectedAndPane(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	fr.errResp = map[string]error{"capture-pane": errors.New("simulated capture-pane failure")}
	rt := makeRuntimeWithFake(t, store, fr)

	specs := []QuestionSpec{
		{Options: []string{"A", "B"}}, // qIdx=0: advancing from here
		{Options: []string{"A", "B"}, Question: "Beta check"},
	}
	_, err := rt.waitForNextQuestionContent(context.Background(), "window", "pre-sig", specs, 1, 0, 2*time.Second)
	if err == nil {
		t.Fatal("waitForNextQuestionContent: want error on capture-pane failure, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 2", "Beta check", "no pane captured yet", "simulated capture-pane failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestWaitForPaneChangeForTransition_CtxDoneIncludesExpectedAndPane verifies
// that the contentless-next-question fallback path (per review orcha-jgel22:
// waitForTabContent delegates to waitForPaneChangeForTransition, not the
// diagnostics-free waitForPaneChange, when next has no Options and no
// Question) reports one-based question numbers, the expected question text,
// and a sanitized pane excerpt on its ctx-done branch — this is the
// contentful-to-contentless transition the review flagged as still using bare
// zero-based errors.
func TestWaitForPaneChangeForTransition_CtxDoneIncludesExpectedAndPane(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": "stuck pane, no match"})
	rt := makeRuntimeWithFake(t, store, fr)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	next := QuestionSpec{} // contentless — the case that reaches waitForPaneChangeForTransition
	_, err := rt.waitForPaneChangeForTransition(ctx, "window", "pre-sig", next, 1)
	if err == nil {
		t.Fatal("waitForPaneChangeForTransition: want error on cancelled context, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 3", "question 2", "no pane captured yet"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "after question 1") {
		t.Errorf("error %q still uses zero-based phrasing (\"after question 1\")", msg)
	}
}

// TestWaitForPaneChangeForTransition_CaptureErrorIncludesExpectedAndPane
// mirrors TestWaitForPaneChangeForTransition_CtxDoneIncludesExpectedAndPane
// for the capture-pane-error branch.
func TestWaitForPaneChangeForTransition_CaptureErrorIncludesExpectedAndPane(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	fr.errResp = map[string]error{"capture-pane": errors.New("simulated capture-pane failure")}
	rt := makeRuntimeWithFake(t, store, fr)

	next := QuestionSpec{} // contentless
	_, err := rt.waitForPaneChangeForTransition(context.Background(), "window", "pre-sig", next, 1)
	if err == nil {
		t.Fatal("waitForPaneChangeForTransition: want error on capture-pane failure, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 3", "no pane captured yet", "simulated capture-pane failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestAnswerQuestion_ContentfulToContentless_TransitionTimeoutIncludesDiagnostics
// exercises the reachable end-to-end path from AnswerQuestion: the current
// question has content (active == qIdx, so Right is sent) and the next
// question is contentless, so waitForTabContent delegates to
// waitForPaneChangeForTransition, which never observes a pane-signature
// change and times out. The resulting error must use one-based question
// numbers and embed the expected question text plus a sanitized pane excerpt
// — not the bare zero-based errors waitForPaneChange (without the
// ForTransition diagnostics) previously produced on this path.
func TestAnswerQuestion_ContentfulToContentless_TransitionTimeoutIncludesDiagnostics(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-pre",                     // Q0 selectPrePane (non-numbered)
			"Zero pane matches",          // Q0 resolve: still active → Right is needed
			"Zero pane matches",          // waitForPaneChangeForTransition polls: sig never changes → times out
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@75")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A0", "B0"}, Question: "Zero pane"},
		{MultiSelect: false}, // contentless
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A0"}},
		{SelectedOptions: []string{}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when the contentless transition never observes a pane change, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"question 2", "question 1", "Zero pane matches"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "after question 0") {
		t.Errorf("error %q still uses zero-based phrasing (\"after question 0\")", msg)
	}
}

// TestAnswerQuestion_SingleQuestion_CapturesAfterSubmit verifies that a single-question
// form captures the pane once before selection and once after submit.
func TestAnswerQuestion_SingleQuestion_CapturesAfterSubmit(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// selectPrePane for Beta selection (non-numbered), then drain check.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"Alpha\nBeta",                // selectPrePane — non-numbered, fallback path
			"Alpha\nBeta",                // pre-Right check — still active question, not submit/review
			testFinalSubmitTabPane,       // post-Right settle wait — Submit tab focused
			testAskUserQuestionIdlePane,  // post-submit drain check — AUQ UI gone
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@52")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Beta"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion single-question: %v", err)
	}

	// normalization check + selectPrePane + pre-Right check + post-Right settle wait + post-submit drain check.
	if calls := fr.calledWith("capture-pane"); len(calls) != 5 {
		t.Errorf("capture-pane called %d times, want 5 (normalization check + selectPrePane + pre-Right check + post-Right settle wait + post-submit drain check)", len(calls))
	}

	// Down to Beta, Enter (select), Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

func TestAnswerQuestion_FinalSubmitConfirmsReviewScreen(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture sequence: selectPrePane (non-numbered), then pre-Right check sees review screen
	// (description-layout auto-advance), then drain initial still sees review and sends Enter,
	// then idle pane confirms submission.
	const reviewPane = "Review your answers\nReady to submit your answers?\n❯ 1. Submit answers"
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"Alpha\nBeta",                // selectPrePane for Alpha (non-numbered)
			reviewPane,                   // pre-Right isLastQ check: already at review → call drainAskUserQuestionSubmit
			reviewPane,                   // drain initial capture: still review → sends Enter to confirm
			"Claude is working",          // drain poll: form gone → return nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@53")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Alpha"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion review-submit: %v", err)
	}

	// pre-Right check detects auto-advance to review screen; no Right is sent.
	// drain confirms the review screen with Enter; total: [Enter (select), Enter (confirm review)].
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

func TestAnswerQuestion_FinalSubmitReviewScreenStuckReturnsError(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// selectPrePane shows the non-numbered question pane; drain polls repeatedly
	// see the stuck review-submit screen.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"Alpha\nBeta",                // selectPrePane — non-numbered question pane
			"Review your answers\nReady to submit your answers?\n❯ 1. Submit answers",
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.askUserQuestionSubmitDrainTimeout = 20 * time.Millisecond
	rt.askUserQuestionSubmitPollInterval = time.Millisecond

	sess, err := store.Create(context.Background(), "claude", false, "test", "@54")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Alpha"}}}
	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion stuck review-submit: want error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "review-submit screen remained") {
		t.Fatalf("AnswerQuestion error = %q, want review-submit screen remained", msg)
	}
	// The diagnostic error must carry enough state to debug a stuck review
	// screen without reproducing it: the last classified UI state, the pane
	// signature, how many confirmation Enters were attempted, and an excerpt
	// of the pane itself.
	for _, want := range []string{"state=review", "sig=", "confirmAttempts=", "pane="} {
		if !strings.Contains(msg, want) {
			t.Errorf("AnswerQuestion error = %q, want it to contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "confirmAttempts=0") {
		t.Errorf("AnswerQuestion error = %q, want at least one confirmation attempt recorded", msg)
	}
}

// TestAnswerQuestion_FinalSubmitAutoAdvanceRacesToReviewScreen models the
// timing-dependent race from the bug report: the final question's selection
// Enter can auto-advance straight to the review screen ~50ms later, landing
// after the pre-Right snapshot but before Right would have been sent. The
// driver must observe this via the post-Right settle wait and must NEVER
// send a stray Right against the review screen once it's showing.
func TestAnswerQuestion_FinalSubmitAutoAdvanceRacesToReviewScreen(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	const reviewPane = "Review your answers\nReady to submit your answers?\n❯ 1. Submit answers"
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"Alpha\nBeta",                // selectPrePane for Alpha (non-numbered)
			"Alpha\nBeta",                // pre-Right check: still the active question — Right is needed
			reviewPane,                   // post-Right settle wait: landed directly on review (race) — no Submit tab observed
			reviewPane,                   // drain initial capture: still review → sends Enter to confirm
			"Claude is working",          // drain poll: AUQ UI gone → return nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@race1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Alpha"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Right is sent exactly once (the driver did not yet know it would race to
	// review); the settle wait observes review directly, so no Submit-tab Enter
	// is sent — only the review-confirm Enter from drain.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (no stray Right against the review screen)", got, want)
	}
}

// TestAnswerQuestion_FinalSubmitLostReviewConfirmationRetries is the
// regression test for the reported bug: the review screen's first
// confirmation Enter can be swallowed mid-transition (rendered again
// unchanged one poll later). The driver must bounded-retry the confirmation
// Enter rather than latching a permanent "already sent" flag, must not
// report success while the review screen is still visible, and must stop
// sending keys the instant the AskUserQuestion UI disappears so no Enter
// leaks into Claude's next normal prompt.
func TestAnswerQuestion_FinalSubmitLostReviewConfirmationRetries(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	const activeQ4 = "Alpha\nBeta"
	const reviewPane = "Review your answers\nReady to submit your answers?\n❯ 1. Submit answers"
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			activeQ4,                     // selectPrePane for Alpha (non-numbered)
			activeQ4,                     // pre-Right check: still active Q4 — Right is needed
			activeQ4,                     // post-Right settle wait, attempt 1: render not complete yet
			reviewPane,                   // post-Right settle wait, attempt 2: now showing review
			reviewPane,                   // drain initial capture: review → sends first confirm Enter
			reviewPane,                   // drain poll: review UNCHANGED — first Enter had no effect → bounded retry sends a second Enter
			"Claude is working",          // drain poll: AUQ UI gone → return nil, no further keys
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@race2")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Alpha"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Enter (select), Right (advance), Enter (first review confirm), Enter
	// (bounded retry after the first was swallowed) — and nothing further:
	// once the idle pane is observed, no additional key is sent.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// All 8 scripted captures must have been consumed — a capture-pane call
	// beyond the idle pane would mean a key could have leaked into it.
	if got := len(fr.calledWith("capture-pane")); got != 8 {
		t.Errorf("capture-pane call count = %d, want 8 (no extra captures/keys after the AUQ UI disappears)", got)
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAnswerQuestion_ThreeQ_FirstSecondFirst verifies correct key emission for
// a 3-question form with selections [option1, option2, option1], the exact
// pattern from the user bug report (Stack=first, Card split=second, Chart frame=first).
// Advance-wait panes contain the next question's numbered options (body-content detection).
func TestAnswerQuestion_ThreeQ_FirstSecondFirst(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture sequence for a 3-question form:
	//   Q0 non-last: selectPrePane (no numbered opts), advance-wait (Q1 question text + numbered options)
	//   Q1 non-last: selectPrePane (no numbered opts), advance-wait (Q2 question text + numbered options)
	//   Q2 last: selectPrePane (non-numbered), drain check
	// When BOTH Options and Question are set, paneMatchesQuestionContent requires
	// both to be present — the question text disambiguates shared option sets.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-presig stack options here",
			"Stack\n1. Phaser 3\n2. Unity",      // Q0 resolve: still active → Right is needed
			"Card split\n1. 1 card\n2. 2 cards", // Q1 question text + numbered options
			"q1-presig after selecting second option",
			"Card split\n1. 1 card\n2. 2 cards",         // Q1 resolve: still active → Right is needed
			"Chart frame\n1. In scope\n2. Out of scope", // Q2 question text + numbered options
			"q2-select-pre In scope Out of scope",       // selectPrePane for Q2 (last)
			"q2-select-pre In scope Out of scope",       // pre-Right check
			testFinalSubmitTabPane,                      // post-Right settle wait
			testAskUserQuestionIdlePane,                 // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@60")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Phaser 3", "Unity"}, Question: "Stack"},
		{MultiSelect: false, Options: []string{"1 card", "2 cards"}, Question: "Card split"},
		{MultiSelect: false, Options: []string{"In scope", "Out of scope"}, Question: "Chart frame"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Phaser 3"}}, // first option
		{SelectedOptions: []string{"2 cards"}},  // second option
		{SelectedOptions: []string{"In scope"}}, // first option
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion 3Q [first,second,first]: %v", err)
	}

	// Q0: Enter (select Phaser 3, idx 0), Right (advance to Q1 tab).
	// Q1: Down (to 2 cards, idx 1), Enter (select), Right (advance to Q2 tab).
	// Q2: Enter (select In scope, idx 0), Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Down", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// 11 capture-pane calls: normalization check, Q0 preSig, Q0 resolve,
	// Q0 advance-wait, Q1 preSig, Q1 resolve, Q1 advance-wait, Q2 selectPrePane,
	// pre-Right check, post-Right settle wait, final post-submit drain check.
	if got := len(fr.calledWith("capture-pane")); got != 11 {
		t.Errorf("capture-pane call count = %d, want 11", got)
	}
}

// TestAnswerQuestion_ThreeQ_IntraRepaintBeforeTabSwitch is the regression test
// for the original bug: an intra-question repaint after pressing Right (e.g. the
// answered-state marker appearing on the current tab) must not be mistaken for
// a tab advance. The driver must wait for the next question's numbered options
// to appear in the pane body before proceeding.
//
// Intra-repaint panes still show the current question's options ("1. Phaser 3"
// etc.) so paneLooksLikeNumberedOptions blocks the escape hatch and forces the
// poller to wait for the correct next-question options to appear.
func TestAnswerQuestion_ThreeQ_IntraRepaintBeforeTabSwitch(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture sequence with intra-question repaints before actual tab switches:
	//   Q0 selectPrePane: no numbered opts (non-numbered form path)
	//   After Q0 Right:
	//     Poll 1: Q0 intra-repaint — Q0 question text + Q0 options; Q1 options check fails → rejected
	//     Poll 2: Q1 tab active — Q1 question text + Q1 numbered options → accepted
	//   Q1 selectPrePane: no numbered opts
	//   After Q1 Right:
	//     Poll 1: Q1 intra-repaint — Q1 question text + Q1 options; Q2 options check fails → rejected
	//     Poll 2: Q2 tab active — Q2 question text + Q2 numbered options → accepted
	// Note: with BOTH Options and Question set, paneMatchesQuestionContent requires
	// both. Intra-repaint panes are rejected because Q1/Q2 options aren't present.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip",                // normalization check — not submit-tab
			"q0-before-right Phaser 3 Unity",            // Q0 selectPrePane (no "1. ")
			"Stack\n1. Phaser 3\n2. Unity",              // intra-repaint: Q0 opts only → Q1 opts absent → rejected
			"Card split\n1. 1 card\n2. 2 cards",         // Q1 question text + options → accepted
			"q1-after-select 2 cards selected",          // Q1 selectPrePane (no "1. ")
			"Card split\n1. 1 card\n2. 2 cards",         // intra-repaint: Q1 opts → Q2 opts absent → rejected
			"Chart frame\n1. In scope\n2. Out of scope", // Q2 question text + options → accepted
			"q2-select-pre In scope Out of scope",       // selectPrePane for Q2 (last, no "1. ")
			"q2-select-pre In scope Out of scope",       // pre-Right check
			testFinalSubmitTabPane,                      // post-Right settle wait
			testAskUserQuestionIdlePane,                 // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@61")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Phaser 3", "Unity"}, Question: "Stack"},
		{MultiSelect: false, Options: []string{"1 card", "2 cards"}, Question: "Card split"},
		{MultiSelect: false, Options: []string{"In scope", "Out of scope"}, Question: "Chart frame"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Phaser 3"}},
		{SelectedOptions: []string{"2 cards"}},
		{SelectedOptions: []string{"In scope"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion intra-repaint regression: %v", err)
	}

	// Q0: Enter (Phaser 3), Right (advance).
	// Q1: Down (to 2 cards), Enter, Right (advance).
	// Q2: Enter (In scope), Right (Submit), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Down", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// 11 capture-pane calls: normalization check, Q0 preSig + 2 polls,
	// Q1 preSig + 2 polls, Q2 selectPrePane, pre-Right check, post-Right settle
	// wait, final post-submit drain check.
	if got := len(fr.calledWith("capture-pane")); got != 11 {
		t.Errorf("capture-pane call count = %d, want 11 (normalization check, 2 polls per non-last question including intra-repaint, Q2 selectPrePane, pre-Right check, post-Right settle wait, plus final drain)", got)
	}
}

// TestAnswerQuestion_ThreeQ_OptionsOnly verifies that with Options set but no
// Question, the driver uses paneContainsNumberedOptions to detect the active tab.
// The advance-wait pane must contain the next question's numbered option labels.
func TestAnswerQuestion_ThreeQ_OptionsOnly(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// 2 non-last questions, each advance-wait pane contains the next question's
	// numbered option labels. A plain pane-signature change is no longer sufficient.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-presig",
			"1. A\n2. B", // Q0 resolve: still active → Right is needed
			"1. X\n2. Y", // Q1 numbered options → advance accepted
			"q1-presig",
			"1. X\n2. Y",        // Q1 resolve: still active → Right is needed
			"1. P\n2. Q",        // Q2 numbered options → advance accepted
			"q2-select-pre P Q", // Q2 selectPrePane (no "1. " → non-numbered)
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@62")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A", "B"}},
		{MultiSelect: false, Options: []string{"X", "Y"}},
		{MultiSelect: false, Options: []string{"P", "Q"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A"}},
		{SelectedOptions: []string{"Y"}},
		{SelectedOptions: []string{"P"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion options-only: %v", err)
	}

	// Q0: Enter (A, idx 0), Right. Q1: Down (Y, idx 1), Enter, Right. Q2: Enter (P, idx 0), Right, Enter.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Down", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_EmptySpec_FallsBackToPaneChange verifies that a spec with
// no Options and no Question falls back to waitForPaneChange (any pane-signature
// change advances the driver). This is the only path where a bare signature diff
// suffices — all specs with Options require numbered option labels in the pane.
func TestAnswerQuestion_EmptySpec_FallsBackToPaneChange(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Plain pane-signature changes are accepted because all specs are empty.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-presig",
			"q0-advanced", // sig change → waitForPaneChange accepts immediately
			"q1-presig",
			"q1-advanced", // sig change → accepted
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@62b")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Truly empty specs — no Options, no Question — use waitForPaneChange fallback.
	specs := []QuestionSpec{
		{MultiSelect: false},
		{MultiSelect: false},
		{MultiSelect: false},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{}},
		{SelectedOptions: []string{}},
		{SelectedOptions: []string{}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion empty-spec fallback: %v", err)
	}

	// No selection keys emitted (empty Options means no option loop iterations).
	// Right advances each tab; last tab Right+Enter submits.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Right", "Right", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_TransientPaneDoesNotAdvanceDriver verifies that an
// intermediate changed pane that lacks both the Q1 question text and Q1
// numbered options does NOT advance the driver. The driver must keep polling
// until the real Q1 body content appears. This is the core guarantee removed
// by the old escape hatch: a transient/loading pane can no longer satisfy the
// advance-wait for a spec with Options set.
func TestAnswerQuestion_TransientPaneDoesNotAdvanceDriver(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// After Q0 Right:
	//   Poll 1: "loading..." — sig changed, no Q1 options, no Q1 question text → rejected
	//     (old escape hatch: !paneLooksLikeNumberedOptions → would have accepted, causing wrong advance)
	//   Poll 2: real Q1 pane — Q1 options + Question present → accepted
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-presig",
			"Which option?\n1. A\n2. B", // Q0 resolve: still active → Right is needed
			"loading...",                // transient pane: sig changed, no Q1 content → rejected
			"Pick one?\n1. Yes\n2. No",  // Q1 body: question + options → accepted
			"q1-select-pre",             // Q1 selectPrePane (no "1. " → non-numbered)
			"q1-select-pre",             // pre-Right check
			testFinalSubmitTabPane,      // post-Right settle wait
			testAskUserQuestionIdlePane, // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@63d")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"A", "B"}, Question: "Which option?"},
		{MultiSelect: false, Options: []string{"Yes", "No"}, Question: "Pick one?"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A"}},
		{SelectedOptions: []string{"Yes"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion transient-pane: %v", err)
	}

	// Q0: Enter (A, idx 0), Right. Q1: Enter (Yes, idx 0), Right (Submit), Enter.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// 9 capture-pane calls: normalization check, Q0 selectPrePane, Q0 resolve,
	// 2 advance-wait polls, Q1 selectPrePane, pre-Right check, post-Right
	// settle wait, drain check.
	if got := len(fr.calledWith("capture-pane")); got != 9 {
		t.Errorf("capture-pane call count = %d, want 9 (normalization check + Q0 selectPrePane + Q0 resolve + 2 polls + Q1 selectPrePane + pre-Right check + post-Right settle wait + drain)", got)
	}
}

// TestAnswerQuestion_HeaderDistinctFromQuestion verifies that active-tab
// detection uses body content (numbered options), not the ☒/☐ tab markers.
// When Header="Esc + draft" but the tab row shows "☐ Esc + draft" (unanswered,
// not "☒"), the old "☒ <Header>" logic would time out. The new options-based
// detection succeeds by finding "1. Keep draft\n2. Discard draft" in the body.
//
// Fixture derived from the real TUI layout (detect_test.go:569):
//
//	tab row: "← ☒ Esc scope  ☐ Esc + draft  ✔ Submit →"  (Q0 answered, Q1 active)
//	body:    "1. Keep draft\n2. Discard draft"             (Q1 numbered options)
func TestAnswerQuestion_HeaderDistinctFromQuestion(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Q0 selectPrePane: Q0 active (no numbered opts, non-numbered path).
	// Q0→Q1 advance-wait: tab row shows "☐ Esc + draft" (Q1 tab, unanswered);
	//   old "☒ Esc + draft" logic fails here. New combined logic succeeds:
	//   both Q1's numbered options AND Q1's Question text are in the pane body.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-presig ← ☐ Esc scope ☐ Esc + draft ✔ Submit → Anywhere Only",
			"When should pressing Esc forward to the tmux pane?", // Q0 resolve: still active → Right is needed
			"← ☒ Esc scope ☐ Esc + draft ✔ Submit →\nWhen should Esc behave differently?\n1. Keep draft\n2. Discard draft",
			"q1-select-pre Keep draft Discard draft", // selectPrePane for Q1 (last)
			"q1-select-pre Keep draft Discard draft", // pre-Right check
			testFinalSubmitTabPane,                   // post-Right settle wait
			testAskUserQuestionIdlePane,              // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@63")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{
			MultiSelect: false,
			Options:     []string{"Anywhere in AgentPane", "Only composer textarea"},
			Header:      "Esc scope",
			Question:    "When should pressing Esc forward to the tmux pane?",
		},
		{
			MultiSelect: false,
			Options:     []string{"Keep draft", "Discard draft"},
			Header:      "Esc + draft",
			Question:    "When should Esc behave differently?",
		},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Anywhere in AgentPane"}},
		{SelectedOptions: []string{"Keep draft"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion header-distinct-from-question: %v", err)
	}

	// Q0: Enter (first option), Right (advance to Q1 tab).
	// Q1: Enter (first option), Right (Submit), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// 8 capture-pane calls: normalization check, Q0 selectPrePane, Q0 resolve,
	// Q0 advance-wait (matched by Q1 numbered options), Q1 selectPrePane,
	// pre-Right check, post-Right settle wait, final post-submit drain check.
	if got := len(fr.calledWith("capture-pane")); got != 8 {
		t.Errorf("capture-pane call count = %d, want 8", got)
	}
}

// TestAnswerQuestion_ActiveTabShowsUncheckedMarker is the regression test for
// the production failure reported 2026-06-01: Q0 is answered (☒ in tab row),
// Q1 becomes the active question but its tab shows ☐ (unanswered/unchecked),
// not ☒. The old "☒ <Header>" detection would time out waiting for
// "☒ Resume scope" while the pane shows "☐ Resume scope". The new body-content
// detection finds Q1's numbered options and succeeds.
//
// This test FAILS on the pre-fix (☒-Header) logic and PASSES after the fix.
// Answers [2, 1, 1] mirror the reported failure.
func TestAnswerQuestion_ActiveTabShowsUncheckedMarker(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Three-question form. Each advance-wait pane shows the active question's
	// ☐ (not ☒) in the tab row, but body contains question text + numbered options.
	// Old logic: searched for "☒ Resume scope" — not found (tab shows "☐ Resume scope") → timeout.
	// New logic: requires BOTH Q1 options AND Q1 Question text → succeeds.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"← ☐ Default mode ☐ Resume scope ☐ Accepted values ✔ Submit →",
			"What is the default permission mode?", // Q0 resolve: still active → Right is needed
			// Q0→Q1 advance-wait: Q0 answered (☒), Q1 active with ☐, body has Q1 question + options.
			"← ☒ Default mode ☐ Resume scope ☐ Accepted values ✔ Submit →\nShould resuming an existing session also honor the configured permission_mode?\n1. Yes\n2. No",
			"← ☒ Default mode ☐ Resume scope ☐ Accepted values ✔ Submit → Q1 presig",
			"Should resuming an existing session also honor the configured permission_mode?", // Q1 resolve: still active → Right is needed
			// Q1→Q2 advance-wait: Q0+Q1 answered (☒), Q2 active with ☐, body has Q2 question + options.
			"← ☒ Default mode ☒ Resume scope ☐ Accepted values ✔ Submit →\nWhich values are accepted for permission_mode?\n1. all\n2. localOnly\n3. none",
			"Q2 select-pre all localOnly none", // Q2 selectPrePane (last, no "1. ")
			"Q2 select-pre all localOnly none", // pre-Right check
			testFinalSubmitTabPane,             // post-Right settle wait
			testAskUserQuestionIdlePane,        // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@63b")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{
			MultiSelect: false,
			Options:     []string{"Permitted", "Denied"},
			Header:      "Default mode",
			Question:    "What is the default permission mode?",
		},
		{
			MultiSelect: false,
			Options:     []string{"Yes", "No"},
			Header:      "Resume scope",
			Question:    "Should resuming an existing session also honor the configured permission_mode?",
		},
		{
			MultiSelect: false,
			Options:     []string{"all", "localOnly", "none"},
			Header:      "Accepted values",
			Question:    "Which values are accepted for permission_mode?",
		},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Denied"}}, // Q0: option 2
		{SelectedOptions: []string{"Yes"}},    // Q1: option 1
		{SelectedOptions: []string{"all"}},    // Q2: option 1
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion 3Q [2,1,1]: %v", err)
	}

	// Q0: Down (to Denied, idx 1), Enter, Right.
	// Q1: Enter (Yes, idx 0), Right.
	// Q2: Enter (all, idx 0), Right (Submit), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Enter", "Right", "Enter", "Right", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// 11 capture-pane calls: normalization check, Q0 selectPrePane, Q0 resolve,
	// Q0 advance-wait, Q1 selectPrePane, Q1 resolve, Q1 advance-wait,
	// Q2 selectPrePane, pre-Right check, post-Right settle wait, final
	// post-submit drain check.
	if got := len(fr.calledWith("capture-pane")); got != 11 {
		t.Errorf("capture-pane call count = %d, want 11", got)
	}
}

// TestAnswerQuestion_SharedOptions_QuestionTextDisambiguates verifies that when
// two adjacent questions have identical option sets (both "Yes/No"), the driver
// uses the Question text to distinguish them. An intra-repaint that still shows
// Q0's question text with Q1's options (same labels) is rejected; only the pane
// with Q1's question text AND Q1's options is accepted.
//
// This test FAILS under an options-only predicate and PASSES after the fix that
// requires BOTH options AND Question text when both are present in the spec.
func TestAnswerQuestion_SharedOptions_QuestionTextDisambiguates(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Two questions, both with options ["Yes", "No"] and distinct Question text.
	// After Q0 Right:
	//   Poll 1: intra-repaint still shows Q0 question — options match but question text doesn't → rejected
	//   Poll 2: Q1 active — Q1 question text AND Q1 options present → accepted
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip",     // normalization check — not submit-tab
			"q0-presig yes no",               // Q0 selectPrePane (no "1. ")
			"Which answer A?\n1. Yes\n2. No", // intra-repaint: Q0 question, Q1 question absent → rejected
			"Which answer B?\n1. Yes\n2. No", // Q1 active: Q1 question + options → accepted
			"q1-select-pre Yes No",           // Q1 selectPrePane (last, no "1. ")
			"q1-select-pre Yes No",           // pre-Right check
			testFinalSubmitTabPane,           // post-Right settle wait
			testAskUserQuestionIdlePane,      // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@63c")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Yes", "No"}, Question: "Which answer A?"},
		{MultiSelect: false, Options: []string{"Yes", "No"}, Question: "Which answer B?"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Yes"}},
		{SelectedOptions: []string{"No"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion shared-options: %v", err)
	}

	// Q0: Enter (Yes, idx 0), Right (advance).
	// Q1: Down (to No, idx 1), Enter, Right (Submit), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Down", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// 8 capture-pane calls: normalization check, Q0 selectPrePane, 2 advance-wait
	// polls, Q1 selectPrePane, pre-Right check, post-Right settle wait, drain check.
	if got := len(fr.calledWith("capture-pane")); got != 8 {
		t.Errorf("capture-pane call count = %d, want 8", got)
	}
}

// TestAnswerQuestion_NumberedFormLastQAfterCustomText is the regression test for
// the d-gfem bug: after a custom-text answer, the next (final) question pane can
// render with ❯ cursor on a non-first option. The driver must use the numeric
// keypress path (send "1") to select option 1, NOT a bare Enter from the
// assumed-cursor-0 path that would commit to whatever option ❯ sits on.
func TestAnswerQuestion_NumberedFormLastQAfterCustomText(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Q0 (non-last, custom text, non-numbered):
	//   openPane, open-wait, commit-wait, preSig, advance-wait (Q1 options) = 5 captures
	// Q1 (last, numbered, cursor on option 2):
	//   selectPrePane = 1 capture
	// drain: 1 capture — total 7
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"q0-custom-before",
			"q0-custom-after",
			"q0-committed",
			"1. opt1\n2. opt2",                  // Q0 resolve: still active → Right is needed
			"1. firstOption\n2. secondOption",   // advance-wait: Q1 numbered options
			"❯ 2. secondOption\n1. firstOption", // Q1 selectPrePane: cursor on option 2
			"1. firstOption\n2. secondOption",   // pre-Right check (post-select, cursor now on 1)
			testFinalSubmitTabPane,              // post-Right settle wait
			testAskUserQuestionIdlePane,         // post-submit drain check
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@65")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"opt1", "opt2"}},
		{MultiSelect: false, Options: []string{"firstOption", "secondOption"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{}, CustomText: "my custom text"},
		{SelectedOptions: []string{"firstOption"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Down×2 (to Other slot), Enter (open input), Enter (commit), Right (advance to Q1).
	// Q1: "1" (numeric select regardless of ❯ cursor position), Right (Submit), Enter (submit).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"Down", "Down", "Enter", "Enter", "Right", "1", "Right", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("keys = %v, want %v", namedKeys, wantNamed)
	}

	if got := len(fr.calledWith("capture-pane")); got != 10 {
		t.Errorf("capture-pane call count = %d, want 10", got)
	}
}

// TestAnswerQuestion_NumberedFormCustomTextMiddleQAutoAdvance is the regression
// test for orcha-qwiho: when a numbered form auto-advances to the next question
// after committing custom text on a NON-last question, the driver must detect
// the advance from the captured pane and continue questionLoop WITHOUT emitting
// any Down/Enter into that already-active next question.
//
// Sequence: Q0 (numbered, opt 1), Q1 (numbered, custom text, auto-advances to Q2),
// Q2 (numbered, last, opt 1). The failing code would send a blind Down+Enter into
// Q2 after Q1's custom-text commit, corrupting Q2's selection.
func TestAnswerQuestion_NumberedFormCustomTextMiddleQAutoAdvance(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture sequence:
	//   Q0 selectPrePane: "1. alpha\n2. beta"      → numbered form
	//   Q0 advance-wait:  "1. red\n2. green"       → Q1 content → advanced
	//   Q1 openPane:      "1. red\n2. green"       → numbered → customFromNumberedForm=true
	//   Q1 waitForPaneChange (open):  "q1-input-open"
	//   Q1 waitForPaneChange (commit): "1. yes\n2. no" → TUI already shows Q2 (auto-advance)
	//   Q1 customPane:    "1. yes\n2. no"          → paneMatchesQuestionContent(Q2) → continue (NO Down/Enter)
	//   Q2 selectPrePane: "1. yes\n2. no"          → numbered form
	//   drain:            "done"                   → not pending → return
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"1. alpha\n2. beta",
			"1. red\n2. green",
			"1. red\n2. green",
			"q1-input-open",
			"1. yes\n2. no",
			"1. yes\n2. no",
			"1. yes\n2. no",
			"1. yes\n2. no",        // pre-Right check
			testFinalSubmitTabPane, // post-Right settle wait
			"done",
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@66")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"alpha", "beta"}},
		{MultiSelect: false, Options: []string{"red", "green"}},
		{MultiSelect: false, Options: []string{"yes", "no"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"alpha"}},
		{SelectedOptions: []string{}, CustomText: "my custom text"},
		{SelectedOptions: []string{"yes"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: "1" (numeric for alpha, oIdx=0).
	// Q1: "3" (numeric to open Other/custom, len(opts)+1=3), [literal], "Enter" (commit).
	//     NO Down/Enter — TUI already showed Q2, driver detects and continues.
	// Q2: "1" (numeric for yes, oIdx=0), "Right" (Submit tab), "Enter" (submit).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"1", "3", "Enter", "1", "Right", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "my custom text" {
		t.Errorf("literal texts = %v, want [\"my custom text\"]", literalTexts)
	}

	if got := len(fr.calledWith("capture-pane")); got != 11 {
		t.Errorf("capture-pane call count = %d, want 11", got)
	}
}

// TestAnswerQuestion_NumberedFormLastQCustomTextAutoAdvanceToSubmit is the
// regression test for the isLastQ branch of the orcha-qwiho fix: when the TUI
// auto-advances directly to the submit/review screen after committing custom
// text on the LAST numbered question, the driver must go straight to
// drainAskUserQuestionSubmit without sending any Down/Enter navigation keys.
//
// Pre-fix code sent a blind Down+Enter before drain; the key-sequence assertion
// catches that if the regression is reintroduced.
func TestAnswerQuestion_NumberedFormLastQCustomTextAutoAdvanceToSubmit(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// Capture sequence:
	//   Q0 selectPrePane: "1. alpha\n2. beta"   → numbered form
	//   Q0 advance-wait:  "1. red\n2. green"    → Q1 content → advanced
	//   Q1 openPane:      "1. red\n2. green"    → numbered → customFromNumberedForm=true
	//   Q1 waitForPaneChange (open): "q1-input-open"
	//   Q1 waitForPaneChange (commit): "Review your answers" → TUI auto-advanced to submit
	//   Q1 customPane:    "Review your answers" → paneLooksLikeAskUserQuestionReviewSubmit → drain
	//   drain initial:    "Review your answers" → sends Enter (review-submit)
	//   drain loop:       "done"                → not pending → return
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab
			"1. alpha\n2. beta",
			"1. red\n2. green",
			"1. red\n2. green",
			"q1-input-open",
			"Review your answers",
			"Review your answers",
			"Review your answers",
			"done",
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	// Drain loop polls at askUserQuestionSubmitPollInterval; override to keep
	// the test fast (default is 100ms).
	rt.askUserQuestionSubmitDrainTimeout = 20 * time.Millisecond
	rt.askUserQuestionSubmitPollInterval = time.Millisecond

	sess, err := store.Create(context.Background(), "claude", false, "test", "@67")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"alpha", "beta"}},
		{MultiSelect: false, Options: []string{"red", "green"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"alpha"}},
		{SelectedOptions: []string{}, CustomText: "custom last text"},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: "1" (numeric for alpha).
	// Q1: "3" (numeric to open Other/custom, len(opts)+1=3), [literal], "Enter" (commit).
	//     NO Down/Enter — submit screen already shown, drain called directly.
	// drain: "Enter" (confirm review-submit).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"1", "3", "Enter", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "custom last text" {
		t.Errorf("literal texts = %v, want [\"custom last text\"]", literalTexts)
	}

	if got := len(fr.calledWith("capture-pane")); got != 9 {
		t.Errorf("capture-pane call count = %d, want 9", got)
	}
}

// TestSpawnClaude_CaptureBaselineSampledBeforeNewWindow verifies that
// captureBaseline is sampled before new-window is called. This is a
// documentation test: the ordering prevents the JSONL file discovery from
// rejecting files written before RegisterWindowCapture returns.
func TestSpawnClaude_CaptureBaselineSampledBeforeNewWindow(t *testing.T) {
	store := openTestStoreRT(t)
	var newWindowCalledAt time.Time
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@55",
		"send-keys":    "",
	})
	wrappedRun := func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "new-window" {
			newWindowCalledAt = time.Now()
		}
		return fr.run(ctx, args...)
	}
	tc := tmux.New(tmux.WithRunner(wrappedRun))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess := makeSpawnableSession(t, store)
	before := time.Now()
	if err := rt.Spawn(context.Background(), sess, "test", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if newWindowCalledAt.Before(before) {
		t.Errorf("new-window was called before the test started: newWindowAt=%v, testStart=%v", newWindowCalledAt, before)
	}
}

// --- AnswerPlan tests ---

// TestAnswerPlan_InvalidDecision verifies that a decision other than approve/reject returns an error.
func TestAnswerPlan_InvalidDecision(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@30")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.AnswerPlan(context.Background(), sess.ID, "maybe", "")
	if err == nil {
		t.Fatal("expected error for invalid decision, got nil")
	}
	if fr.calledWith("send-keys") != nil {
		t.Error("send-keys must not be called for invalid decision")
	}
}

// TestAnswerPlan_NoConvStore verifies that when convStore is nil the unresolved
// check is skipped and the keystroke is sent without error.
func TestAnswerPlan_NoConvStore(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr) // nil convStore

	sess, err := store.Create(context.Background(), "claude", false, "test", "@31")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", ""); err != nil {
		t.Fatalf("AnswerPlan with nil convStore: %v", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) == 0 {
		t.Fatal("expected send-keys call")
	}
}

// TestAnswerPlan_NoExitPlanMode verifies ErrNoUnresolvedPlan when no ExitPlanMode
// tool_call exists in the conversation.
func TestAnswerPlan_NoExitPlanMode(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(nil)
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "claude", false, "test", "@32")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "")
	if !errors.Is(err, ErrNoUnresolvedPlan) {
		t.Errorf("got %v, want ErrNoUnresolvedPlan", err)
	}
}

// TestAnswerPlan_AlreadyResolved verifies ErrNoUnresolvedPlan when the latest
// ExitPlanMode tool_call has a matching tool_result.
func TestAnswerPlan_AlreadyResolved(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(nil)
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "claude", false, "test", "@33")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	// Append a resolved ExitPlanMode tool_call + tool_result pair.
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_abc","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	toolResultPayload := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_abc","content":[],"is_error":false}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_abc", PayloadJSON: toolCallPayload, Ts: time.Now()},
		{Role: "tool_result", ToolCallID: "tu_abc", PayloadJSON: toolResultPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "")
	if !errors.Is(err, ErrNoUnresolvedPlan) {
		t.Errorf("got %v, want ErrNoUnresolvedPlan (plan already resolved)", err)
	}
}

// TestAnswerPlan_ApproveKeystroke verifies that approve sends Enter (position-independent).
func TestAnswerPlan_ApproveKeystroke(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "claude", false, "test", "@34")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_def","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_def", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", ""); err != nil {
		t.Fatalf("AnswerPlan approve: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("expected send-keys call")
	}
	// SendKey("Enter") produces send-keys without -l flag; check the key name directly.
	foundEnter := false
	for _, arg := range skCalls[0] {
		if arg == "Enter" {
			foundEnter = true
		}
	}
	if !foundEnter {
		t.Errorf("approve must send Enter key; got send-keys args: %v", skCalls[0])
	}
	if _, hasLiteral := extractSendKeysText(skCalls[0]); hasLiteral {
		t.Error("approve must use SendKey (no -l flag), not SendPrompt/SendLiteral")
	}
}

// TestAnswerPlan_RejectKeystroke verifies that reject sends Escape (position-independent),
// leaves plan_mode true, and records no plan_approval event.
func TestAnswerPlan_RejectKeystroke(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	// Create a plan-mode session so we can verify plan_mode is NOT flipped.
	sess, err := store.Create(context.Background(), "claude", true, "test", "@35")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_ghi","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_ghi", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "reject", ""); err != nil {
		t.Fatalf("AnswerPlan reject: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("expected send-keys call")
	}
	// SendKey("Escape") produces send-keys without -l flag; check the key name directly.
	foundEscape := false
	for _, arg := range skCalls[0] {
		if arg == "Escape" {
			foundEscape = true
		}
	}
	if !foundEscape {
		t.Errorf("reject must send Escape key; got send-keys args: %v", skCalls[0])
	}
	if _, hasLiteral := extractSendKeysText(skCalls[0]); hasLiteral {
		t.Error("reject must use SendKey (no -l flag), not SendPrompt/SendLiteral")
	}

	// plan_mode must remain true after reject.
	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if !got.PlanMode {
		t.Error("reject must NOT flip plan_mode to false")
	}

	// No plan_approval event must be recorded.
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	for _, m := range msgs {
		if m.Type == "plan_approval" {
			t.Error("reject must not record a plan_approval event")
		}
	}
}

func TestAnswerPlan_CodexRejectSends3AndReplanIsIdempotent(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{"capture-pane": {"Plan mode (shift+tab to cycle)", "", ""}}
	reg, err := agentcfg.NewRegistry(agentcfg.MergeWithDefaults([]agentcfg.Agent{{
		Name: "codex", Family: agentcfg.FamilyCodex, CodexPermMode: agentruntime.CodexPermissionYolo,
	}}), "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	rt := NewRuntime(store, tmux.New(tmux.WithRunner(fr.run)), reg, "test-session", t.TempDir(), "", cs)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", true, "test", "@codex-reject")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(context.Background(), "@cap-codex-reject", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	const planID = "codex-plan-turn-reject-plan"
	planPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + planID + `","name":"ExitPlanMode","input":{"plan":"do it"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "@cap-codex-reject", "", []conversation.MessageEvent{{
		Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: planID, PayloadJSON: planPayload, Ts: time.Now(),
	}}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "reject", ""); err != nil {
		t.Fatalf("AnswerPlan reject: %v", err)
	}
	rt.tmux = tmux.New(tmux.WithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && args[len(args)-1] == "Enter" {
			err := cs.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{
				{Role: "collaboration_mode", PayloadJSON: `{"payload":{"collaboration_mode_kind":"plan"}}`, Ts: time.Now()},
				{Role: "user", RenderedText: "USER: revise the plan\n\n", Ts: time.Now()},
			})
			if err != nil {
				return nil, err
			}
		}
		return fr.run(ctx, args...)
	}))
	if err := rt.SendPrompt(context.Background(), sess.ID, "revise the plan", true); err != nil {
		t.Fatalf("SendPrompt replan: %v", err)
	}
	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	if !slices.Contains(keys, "3") || slices.Contains(keys, "Escape") || slices.Contains(keys, "BTab") {
		t.Fatalf("Codex reject/replan keys = %v, want 3 and no Escape/BTab", keys)
	}
	updated, _ := store.Get(context.Background(), sess.ID)
	if !updated.PlanMode {
		t.Error("Codex reject must leave plan_mode true")
	}
	if _, found, err := cs.FindPendingExitPlanModeID(context.Background(), convKey); err != nil || found {
		t.Fatalf("pending plan after reject = %v, err=%v; want false", found, err)
	}
}

func TestDetectAndRecordCodexPlanDecision(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        string
		wantApprove bool
	}{
		{name: "approval", mode: "default", wantApprove: true},
		{name: "denial", mode: "plan", wantApprove: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStoreRT(t)
			cs := openTestConvStore(t)
			fr := newFakeRunner(map[string]string{"send-keys": ""})
			panes := []string{codexPlanDialogTestPane, tc.mode + " mode"}
			if tc.wantApprove {
				panes = append(panes, "›", "[Pasted text #1]")
			}
			fr.seqResp = map[string][]string{"capture-pane": panes}
			reg, err := agentcfg.NewRegistry(agentcfg.MergeWithDefaults([]agentcfg.Agent{{
				Name: "codex", Family: agentcfg.FamilyCodex, CodexPermMode: agentruntime.CodexPermissionYolo,
			}}), "claude")
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			rt := NewRuntime(store, tmux.New(tmux.WithRunner(fr.run)), reg, "test-session", t.TempDir(), "", cs)
			rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
			rt.postApprovalReadyPollInterval = time.Millisecond
			rt.postApprovalEscapeObserveWindow = time.Millisecond
			rt.postApprovalEscapeObservePollInterval = time.Millisecond
			rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
				return deadline != postApprovalIdempotencyCheckDeadline, nil
			}

			sess, err := store.Create(context.Background(), "codex", true, "test", "@codex-observed")
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			convKey := "director:" + sess.ID
			if _, err := cs.GetOrCreateConversation(context.Background(), convKey, "", ""); err != nil {
				t.Fatalf("GetOrCreateConversation: %v", err)
			}
			if err := cs.RegisterCapture(context.Background(), "@cap-observed", convKey, "/dev/null"); err != nil {
				t.Fatalf("RegisterCapture: %v", err)
			}
			const planID = "codex-plan-observed-plan"
			planPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + planID + `","name":"ExitPlanMode","input":{"plan":"observed"}}]}}`
			modePayload := `{"type":"world_state","payload":{"collaboration_mode":{"mode":"` + tc.mode + `"}}}`
			if err := cs.AppendMessages(context.Background(), convKey, "@cap-observed", "", []conversation.MessageEvent{
				{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: planID, PayloadJSON: planPayload, Ts: time.Now()},
				{Role: "collaboration_mode", PayloadJSON: modePayload, Ts: time.Now()},
			}, 0); err != nil {
				t.Fatalf("AppendMessages: %v", err)
			}
			agent, _ := reg.Get("codex")
			seen := false
			if done := rt.detectAndRecordTuiApproval(context.Background(), sess.ID, sess.TmuxWindow, *agent, &seen); done || !seen {
				t.Fatalf("first detector poll = done:%v seen:%v, want false/true", done, seen)
			}
			if done := rt.detectAndRecordTuiApproval(context.Background(), sess.ID, sess.TmuxWindow, *agent, &seen); !done {
				t.Fatal("second detector poll did not finish decision")
			}

			updated, _ := store.Get(context.Background(), sess.ID)
			if updated.PlanMode == tc.wantApprove {
				t.Errorf("PlanMode = %v after %s", updated.PlanMode, tc.name)
			}
			msgs, _ := store.Messages(context.Background(), sess.ID, 0, 100)
			approvals := 0
			for _, msg := range msgs {
				if msg.Type == "plan_approval" {
					approvals++
				}
			}
			if approvals != map[bool]int{true: 1, false: 0}[tc.wantApprove] {
				t.Errorf("plan_approval count = %d for %s", approvals, tc.name)
			}
			if _, found, err := cs.FindPendingExitPlanModeID(context.Background(), convKey); err != nil || found {
				t.Fatalf("pending plan after %s = %v, err=%v", tc.name, found, err)
			}
			rt.cancelBypassPoller(sess.ID)
		})
	}
}

const codexPlanDialogTestPane = `Implement this plan?
› 1. Yes, implement this plan
  2. Yes, clear context and implement
  3. No, stay in Plan mode
Press enter to confirm or esc to go back`

func TestUserTurnVerifierDispatchesByRuntime(t *testing.T) {
	if got, want := reflect.ValueOf(userTurnVerifierForRuntime(agentruntime.Codex)).Pointer(), reflect.ValueOf(conversation.WaitForCodexUserTurn).Pointer(); got != want {
		t.Fatalf("Codex verifier pointer = %x, want WaitForCodexUserTurn %x", got, want)
	}
	if got, want := reflect.ValueOf(userTurnVerifierForRuntime(agentruntime.Claude)).Pointer(), reflect.ValueOf(conversation.WaitForUserTurn).Pointer(); got != want {
		t.Fatalf("Claude verifier pointer = %x, want WaitForUserTurn %x", got, want)
	}
}

// (TestAnswerPlan_ApproveAutoKeystroke, TestAnswerPlan_ApproveManualKeystroke,
// TestAnswerPlan_RefineRemoteKeystroke, TestAnswerPlan_FeedbackKeystrokes deleted:
// these decisions no longer exist in the two-button model.)

// --- AnswerPlan revision-binding tests (tool_use_id + pane-dialog check) ---

// TestAnswerPlan_StaleToolUseID verifies that a toolUseID not matching the
// current latest unresolved ExitPlanMode id returns ErrStalePlanDecision,
// sends NO tmux keystroke, and leaves plan_mode unchanged.
func TestAnswerPlan_StaleToolUseID(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "claude", true, "test", "@50")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_current","name":"ExitPlanMode","input":{"plan":"current plan"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_current", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "tu_stale")
	if !errors.Is(err, ErrStalePlanDecision) {
		t.Fatalf("got %v, want ErrStalePlanDecision", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 0 {
		t.Errorf("expected no send-keys call, got %v", calls)
	}
	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if !got.PlanMode {
		t.Error("plan_mode must remain unchanged (true) after a stale tool_use_id decision")
	}
}

// TestAnswerPlan_NoDialogInPane verifies that a decision issued when the pane
// does not show the plan-approval dialog returns ErrStalePlanDecision, sends
// NO tmux keystroke, and leaves plan_mode unchanged — even when the
// tool_use_id matches the current latest unresolved plan.
func TestAnswerPlan_NoDialogInPane(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "Claude is working on something else\nno dialog here\n",
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "claude", true, "test", "@51")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_nodlg","name":"ExitPlanMode","input":{"plan":"current plan"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_nodlg", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "tu_nodlg")
	if !errors.Is(err, ErrStalePlanDecision) {
		t.Fatalf("got %v, want ErrStalePlanDecision", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 0 {
		t.Errorf("expected no send-keys call, got %v", calls)
	}
	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if !got.PlanMode {
		t.Error("plan_mode must remain unchanged (true) when the pane shows no plan dialog")
	}
}

// TestAnswerPlan_ValidToolUseIDAndDialog verifies that a decision whose
// tool_use_id matches the current latest unresolved plan AND whose pane shows
// the plan dialog resolves exactly that tool_use_id and sends the correct key.
func TestAnswerPlan_ValidToolUseIDAndDialog(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{
		"send-keys": "",
		// The trailing bare "❯" row represents the composer that reappears
		// once the plan dialog is dismissed post-approval; the earlier
		// "❯ 1. ..." row is the dialog's menu cursor, not the composer.
		"capture-pane": "Claude has written up a plan and is ready to execute\n❯ 1. Yes, and auto-accept edits\n  2. No, keep planning\n\n❯",
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@52")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_valid","name":"ExitPlanMode","input":{"plan":"current plan"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_valid", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", "tu_valid"); err != nil {
		t.Fatalf("AnswerPlan: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("expected send-keys call")
	}
	foundEnter := false
	for _, arg := range skCalls[0] {
		if arg == "Enter" {
			foundEnter = true
		}
	}
	if !foundEnter {
		t.Errorf("approve must send Enter key; got send-keys args: %v", skCalls[0])
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.PlanMode {
		t.Error("plan_mode must be flipped to false after a valid approve")
	}

	msgs, _, err := cs.ListMessages(context.Background(), convKey, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if hasUnresolvedExitPlanMode(msgs) {
		t.Error("expected the tool_use_id-bound plan to be resolved after a valid approve")
	}
}

// TestAnswerPlan_CompactV2120Dialog is the regression test for the Claude
// Code 2.1.220 compact ExitPlanMode dialog (bdd orcha-buh4ht): a pane with
// none of the legacy plan-approval option-label markers, only the compact
// "Exit plan mode?" / "Claude wants to exit plan mode" heading over a
// cursor-bearing Yes/No menu. AnswerPlan must recognise it as the live
// dialog and approve, not return ErrStalePlanDecision.
func TestAnswerPlan_CompactV2120Dialog(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{
		"send-keys": "",
		"capture-pane": "Exit plan mode?\n" +
			"\n" +
			"Claude wants to exit plan mode\n" +
			"\n" +
			"❯ 1. Yes\n" +
			"  2. No\n" +
			"\n" +
			"❯", // composer that reappears once the dialog is dismissed post-approval
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@53")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_compact","name":"ExitPlanMode","input":{"plan":"current plan"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_compact", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", "tu_compact"); err != nil {
		t.Fatalf("AnswerPlan: got %v, want nil", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("expected send-keys call")
	}
	foundEnter := false
	for _, arg := range skCalls[0] {
		if arg == "Enter" {
			foundEnter = true
		}
	}
	if !foundEnter {
		t.Errorf("approve must send Enter key; got send-keys args: %v", skCalls[0])
	}
}

// TestUnresolvedExitPlanModeID_SkipsDraftRow verifies that unresolvedExitPlanModeID
// never returns a draft (orcha-draft-*) tool_use id, even when the draft is the
// most recent unresolved ExitPlanMode row. Draft rows render plan content but
// must never be treated as a pending plan awaiting approval.
func TestUnresolvedExitPlanModeID_SkipsDraftRow(t *testing.T) {
	draftPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"orcha-draft-abc123","name":"ExitPlanMode","input":{"plan":"still drafting"}}]}}`
	msgs := []conversation.Message{
		{Seq: 1, Role: "tool_call", ToolName: "ExitPlanMode", PayloadJSON: draftPayload},
	}
	if got := unresolvedExitPlanModeID(msgs); got != "" {
		t.Errorf("got %q, want \"\" (a lone draft row must never be actionable)", got)
	}

	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu_real","name":"ExitPlanMode","input":{"plan":"final"}}]}}`
	msgs = append(msgs, conversation.Message{Seq: 2, Role: "tool_call", ToolName: "ExitPlanMode", PayloadJSON: realPayload})
	if got := unresolvedExitPlanModeID(msgs); got != "tu_real" {
		t.Errorf("got %q, want %q (must skip the draft and find the real actionable row)", got, "tu_real")
	}

	// A later draft row (e.g. a stray Write after the real plan was already
	// synthesized) must be skipped when scanning backward, so the earlier real
	// unresolved row is still found instead of being masked by the draft.
	laterDraftPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"orcha-draft-later","name":"ExitPlanMode","input":{"plan":"stray draft"}}]}}`
	msgsWithLaterDraft := []conversation.Message{
		{Seq: 1, Role: "tool_call", ToolName: "ExitPlanMode", PayloadJSON: realPayload},
		{Seq: 2, Role: "tool_call", ToolName: "ExitPlanMode", PayloadJSON: laterDraftPayload},
	}
	if got := unresolvedExitPlanModeID(msgsWithLaterDraft); got != "tu_real" {
		t.Errorf("got %q, want %q (a trailing draft must not mask an earlier unresolved real plan)", got, "tu_real")
	}
}

// TestAnswerPlan_WritePlanSyntheticResolved is the regression test for the
// Write→~/.claude/plans/* flow: AnswerPlan must persist a synthetic tool_result
// so that the plan banner does not re-appear on the next messages poll.
//
// Scenario:
//  1. A Write-to-plans PreToolUse hook synthesises an ExitPlanMode tool_call
//     row (orcha-synth-* id) via AppendSyntheticMessages.
//  2. The user clicks Approve → AnswerPlan is called.
//  3. After AnswerPlan, hasUnresolvedExitPlanMode must return false (the
//     synthetic row is resolved by the injected tool_result).
//  4. The ExitPlanMode tool_call row must still be visible in ListMessages
//     (the plan transcript is preserved).
func TestAnswerPlan_WritePlanSyntheticResolved(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "claude", false, "test", "@40")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID

	// Step 1: simulate what the Write→plans hook does — inject a synthetic
	// ExitPlanMode tool_call row with an orcha-synth-* id.
	const synthID = "orcha-synth-writeplan01"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"orcha-synth-writeplan01","name":"ExitPlanMode","input":{"plan":"Do things."}}]}}`
	if err := cs.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: synthID, PayloadJSON: synthPayload, Ts: time.Now()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	// Verify unresolved before approve.
	msgs, _, err := cs.ListMessages(context.Background(), convKey, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages (before): %v", err)
	}
	if !hasUnresolvedExitPlanMode(msgs) {
		t.Fatal("expected unresolved ExitPlanMode before approve, got resolved")
	}

	// Step 2: approve the plan.
	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", ""); err != nil {
		t.Fatalf("AnswerPlan: %v", err)
	}

	// Step 3: after approve, the synthetic row must be resolved.
	msgs, _, err = cs.ListMessages(context.Background(), convKey, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages (after): %v", err)
	}
	if hasUnresolvedExitPlanMode(msgs) {
		t.Error("plan banner must be resolved after AnswerPlan, but hasUnresolvedExitPlanMode is still true")
	}

	// Step 4: the ExitPlanMode tool_call row must still be visible (plan transcript preserved).
	var foundPlanCall bool
	for _, m := range msgs {
		if m.Role == "tool_call" && m.ToolName == "ExitPlanMode" {
			foundPlanCall = true
			if !strings.Contains(m.PayloadJSON, "Do things.") {
				t.Errorf("ExitPlanMode tool_call payload does not contain plan content: %s", m.PayloadJSON)
			}
		}
	}
	if !foundPlanCall {
		t.Error("ExitPlanMode tool_call row not found in messages after AnswerPlan (plan transcript must persist)")
	}

	// Step 5: a second AnswerPlan call must return ErrNoUnresolvedPlan (idempotent guard).
	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "")
	if !errors.Is(err, ErrNoUnresolvedPlan) {
		t.Errorf("second AnswerPlan: got %v, want ErrNoUnresolvedPlan", err)
	}
}

// failingAppendConvStore wraps a real conversation store but makes
// AppendSyntheticMessages always return a configurable error.
// It satisfies the planConvStore interface.
type failingAppendConvStore struct {
	inner     *conversation.Store
	appendErr error
}

func (f *failingAppendConvStore) ListMessages(ctx context.Context, cardID string, since, limit int64) ([]conversation.Message, int64, error) {
	return f.inner.ListMessages(ctx, cardID, since, limit)
}

func (f *failingAppendConvStore) AppendSyntheticMessages(ctx context.Context, cardID string, events []conversation.MessageEvent) error {
	return f.appendErr
}

func (f *failingAppendConvStore) FindPendingAskUserQuestionID(ctx context.Context, cardID string) (string, bool, error) {
	return f.inner.FindPendingAskUserQuestionID(ctx, cardID)
}

func (f *failingAppendConvStore) FindPendingExitPlanModeID(ctx context.Context, cardID string) (string, bool, error) {
	return f.inner.FindPendingExitPlanModeID(ctx, cardID)
}

// TestAnswerPlan_AppendSyntheticMessagesFails verifies that AnswerPlan propagates
// the error from AppendSyntheticMessages and does not silently succeed.
// Regression test for: the banner can reappear on the next poll when the
// synthetic tool_result write fails but AnswerPlan returns nil.
func TestAnswerPlan_AppendSyntheticMessagesFails(t *testing.T) {
	t.Parallel()

	store := openTestStoreRT(t)
	realCS := openTestConvStore(t)
	// Wrap real store so ListMessages works (AnswerPlan reads conversation state)
	// but AppendSyntheticMessages always fails.
	injectErr := errors.New("disk full")
	cs := &failingAppendConvStore{inner: realCS, appendErr: injectErr}

	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }

	sess, err := store.Create(context.Background(), "claude", false, "test", "@40")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	convKey := "director:" + sess.ID

	// Inject a synthetic ExitPlanMode tool_call row via the real inner store so
	// ListMessages (proxied through failingAppendConvStore) sees an unresolved row.
	const synthID = "orcha-synth-fail01"
	synthPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"orcha-synth-fail01","name":"ExitPlanMode","input":{"plan":"Fail plan."}}]}}`
	if err := realCS.AppendSyntheticMessages(context.Background(), convKey, []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: synthID, PayloadJSON: synthPayload, Ts: time.Now()},
	}); err != nil {
		t.Fatalf("seed AppendSyntheticMessages: %v", err)
	}

	// AnswerPlan must return an error wrapping the injected failure.
	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "")
	if err == nil {
		t.Fatal("AnswerPlan: got nil error, want non-nil when AppendSyntheticMessages fails")
	}
	if !errors.Is(err, injectErr) {
		t.Errorf("AnswerPlan: got %v, want error wrapping %v", err, injectErr)
	}
}

// --- bypass-restore poller tests ---

// TestRestoreBypassOnce_DefaultFooter verifies that restoreBypassOnce sends
// BTab keystrokes when the pane shows neither plan mode nor bypass mode,
// stopping once "bypass permissions on" appears.
func TestRestoreBypassOnce_DefaultFooter(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// First CapturePane returns default footer; after BTab returns bypass.
	fr.seqResp = map[string][]string{
		"capture-pane": {"default permissions footer", "bypass permissions on"},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	rt.restoreBypassOnce(context.Background(), "@10")

	skCalls := fr.calledWith("send-keys")
	sTabCount := 0
	for _, call := range skCalls {
		for _, arg := range call {
			if arg == "BTab" {
				sTabCount++
			}
		}
	}
	if sTabCount != 1 {
		t.Errorf("restoreBypassOnce default footer: expected 1 BTab, got %d", sTabCount)
	}
}

// TestRestoreBypassOnce_PlanModeFooter verifies that restoreBypassOnce sends
// NO BTab when the pane shows "plan mode on".
func TestRestoreBypassOnce_PlanModeFooter(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "footer shift+tab plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)

	rt.restoreBypassOnce(context.Background(), "@10")

	skCalls := fr.calledWith("send-keys")
	for _, call := range skCalls {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("restoreBypassOnce plan mode footer: unexpected BTab; call=%v", call)
			}
		}
	}
}

// TestRestoreBypassOnce_BypassFooter verifies that restoreBypassOnce sends NO
// BTab when the pane already shows "bypass permissions on".
func TestRestoreBypassOnce_BypassFooter(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "bypass permissions on",
	})
	rt := makeRuntimeWithFake(t, store, fr)

	rt.restoreBypassOnce(context.Background(), "@10")

	skCalls := fr.calledWith("send-keys")
	for _, call := range skCalls {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("restoreBypassOnce bypass footer: unexpected BTab; call=%v", call)
			}
		}
	}
}

// TestRestoreBypassOnce_AskUserQuestionForm verifies that restoreBypassOnce
// sends NO BTab when the captured pane shows a live AskUserQuestion form
// (cursor row + box-drawing separator, no plan/bypass footer).
func TestRestoreBypassOnce_AskUserQuestionForm(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	auqPane := strings.Join([]string{
		"Pick one",
		"❯ 1. Option A",
		"  2. Option B",
		"─────────────────────",
		"  ↵ Submit",
	}, "\n")
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": auqPane,
	})
	rt := makeRuntimeWithFake(t, store, fr)

	rt.restoreBypassOnce(context.Background(), "@10")

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("restoreBypassOnce AUQ form: unexpected BTab; call=%v", call)
			}
		}
	}
}

// TestRestoreBypassOnce_CodexApprovalPane verifies that restoreBypassOnce sends
// NO BTab when the captured pane shows a Codex approval dialog (› cursor, no
// plan/bypass footer). Codex dialogs use › (U+203A) not ❯, so DetectClaude
// returns nil; this test ensures DetectCodex is also consulted.
func TestRestoreBypassOnce_CodexApprovalPane(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	codexPane := strings.Join([]string{
		"  Would you like to run the following command?",
		"  $ rm /nonexistent/path",
		"› 1. Yes, proceed (y)",
		"  2. Yes, and don't ask again for commands that start with `rm` (p)",
		"  3. No, and tell Codex what to do differently (esc)",
	}, "\n")
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": codexPane,
	})
	rt := makeRuntimeWithFake(t, store, fr)

	rt.restoreBypassOnce(context.Background(), "@10")

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("restoreBypassOnce Codex approval pane: unexpected BTab; call=%v", call)
			}
		}
	}
}

// TestRestoreBypassOnce_SuspendedWhileInflight verifies that restoreBypassOnce
// sends NO BTab and does NOT capture the pane while answerQuestionInflight is
// non-zero. The early return must happen before CapturePane, not just before
// SendKey, so that the poller does not observe or disturb the TUI at all.
func TestRestoreBypassOnce_SuspendedWhileInflight(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "default permissions footer",
	})
	rt := makeRuntimeWithFake(t, store, fr)

	rt.answerQuestionInflight.Add(1)
	rt.restoreBypassOnce(context.Background(), "@10")

	if calls := fr.calledWith("capture-pane"); len(calls) != 0 {
		t.Errorf("restoreBypassOnce suspended: CapturePane must not be called while inflight > 0; got %d call(s)", len(calls))
	}
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("restoreBypassOnce suspended: unexpected BTab while inflight > 0; call=%v", call)
			}
		}
	}
}

// TestRestoreBypassOnce_StopsLoopWhenAUQAppearsAfterBTab verifies that the
// in-loop guard fires correctly: when the first pane is idle (Layer 1 passes
// and the first BTab is sent) but the subsequent capture shows an AUQ form,
// the loop stops immediately — exactly one BTab is sent, not more.
func TestRestoreBypassOnce_StopsLoopWhenAUQAppearsAfterBTab(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	auqPane := strings.Join([]string{
		"Pick one",
		"❯ 1. Option A",
		"  2. Option B",
		"─────────────────────",
		"  ↵ Submit",
	}, "\n")
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		// First capture: idle footer (Layer 1 passes) → BTab fires.
		// Second capture (inside loop): AUQ form → in-loop guard stops the loop.
		"capture-pane": {"default permissions footer", auqPane},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.bypassRestoreMaxAttempts = 4 // ensure max attempts don't limit before the guard fires

	rt.restoreBypassOnce(context.Background(), "@10")

	btabCount := 0
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				btabCount++
			}
		}
	}
	if btabCount != 1 {
		t.Errorf("restoreBypassOnce loop guard: expected exactly 1 BTab (before AUQ detected), got %d", btabCount)
	}
}

// TestRestoreBypassOnce_StopsLoopWhenCodexApprovalAppearsAfterBTab verifies
// that the in-loop DetectCodex guard fires: the first pane is idle (BTab
// fires), the second pane is a Codex approval dialog (› cursor, no ❯), which
// DetectAskUserQuestionForm and DetectClaude miss but DetectCodex catches.
// Exactly one BTab should be sent.
func TestRestoreBypassOnce_StopsLoopWhenCodexApprovalAppearsAfterBTab(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	codexPane := strings.Join([]string{
		"  Would you like to run the following command?",
		"  $ ls /tmp",
		"› 1. Yes, proceed (y)",
		"  2. Yes, and don't ask again for commands that start with `ls /tmp` (p)",
		"  3. No, and tell Codex what to do differently (esc)",
	}, "\n")
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		// First capture: idle footer → Layer 1 passes, BTab fires.
		// Second capture: Codex approval pane → DetectCodex fires, loop stops.
		"capture-pane": {"default permissions footer", codexPane},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.bypassRestoreMaxAttempts = 4

	rt.restoreBypassOnce(context.Background(), "@10")

	btabCount := 0
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				btabCount++
			}
		}
	}
	if btabCount != 1 {
		t.Errorf("restoreBypassOnce Codex in-loop guard: expected exactly 1 BTab, got %d", btabCount)
	}
}

// TestBypassPoller_SpawnStartsPollerForYolo verifies that Spawn
// registers a cancel entry for Yolo sessions.
func TestBypassPoller_SpawnStartsPollerForYolo(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@72",
		"send-keys":    "",
		"capture-pane": "bypass permissions on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.bypassPollInterval = 5 * time.Millisecond

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "go", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	rt.cancelMu.Lock()
	_, exists := rt.cancelFuncs[sess.ID]
	rt.cancelMu.Unlock()
	if !exists {
		t.Error("cancelFuncs entry missing for Yolo session after Spawn")
	}

	rt.cancelBypassPoller(sess.ID)
}

// TestBypassPoller_AutoAgent_NoPoller verifies that for ClaudePermissionAuto
// agents, no bypass poller is started.
func TestBypassPoller_AutoAgent_NoPoller(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@73",
		"send-keys":    "",
		"capture-pane": "default permissions footer",
	})

	autoAgents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto},
	})
	autoReg, err := agentcfg.NewRegistry(autoAgents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry auto: %v", err)
	}
	tc := tmux.New(tmux.WithRunner(fr.run))
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, autoReg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.bypassPollInterval = 5 * time.Millisecond

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "go", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	rt.cancelMu.Lock()
	pollerCount := len(rt.cancelFuncs)
	rt.cancelMu.Unlock()
	if pollerCount != 0 {
		t.Errorf("bypass poller: expected no poller for Auto agent, got %d entries in cancelFuncs", pollerCount)
	}

	skCalls := fr.calledWith("send-keys")
	for _, call := range skCalls {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("bypass poller: unexpected BTab for Auto agent; call=%v", call)
			}
		}
	}
}

// TestBypassPoller_TerminatesOnCancel verifies that cancelBypassPoller removes
// the entry from cancelFuncs (goroutine lifecycle management).
func TestBypassPoller_TerminatesOnCancel(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@74",
		"send-keys":    "",
		"capture-pane": "bypass permissions on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.bypassPollInterval = 5 * time.Millisecond

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "go", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	rt.cancelMu.Lock()
	_, exists := rt.cancelFuncs[sess.ID]
	rt.cancelMu.Unlock()
	if !exists {
		t.Fatal("cancelFuncs entry missing right after Spawn")
	}

	rt.cancelBypassPoller(sess.ID)

	rt.cancelMu.Lock()
	_, stillExists := rt.cancelFuncs[sess.ID]
	rt.cancelMu.Unlock()
	if stillExists {
		t.Error("cancelFuncs entry still present after cancelBypassPoller")
	}
}

// TestBypassPoller_TerminatesOnWindowGone verifies that when CapturePane returns
// ErrWindowNotFound the poller self-cancels and removes its cancelFuncs entry.
func TestBypassPoller_TerminatesOnWindowGone(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	// capture-pane returns "bypass permissions on" during Spawn so SendPrompt
	// succeeds. After Spawn we switch it to ErrWindowNotFound so the first
	// poller tick triggers the window-gone self-cancellation path.
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@76",
		"send-keys":    "",
		"capture-pane": "bypass permissions on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.bypassPollInterval = 5 * time.Millisecond

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "go", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	// Switch capture-pane to ErrWindowNotFound now that Spawn has finished.
	// The poller goroutine will see this on its next tick.
	fr.mu.Lock()
	fr.errResp = map[string]error{
		"capture-pane": fmt.Errorf("%w: @76", tmux.ErrWindowNotFound),
	}
	fr.mu.Unlock()

	// Poll until the poller self-cancels or the deadline expires.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		rt.cancelMu.Lock()
		_, stillExists := rt.cancelFuncs[sess.ID]
		rt.cancelMu.Unlock()
		if !stillExists {
			return // success: poller removed itself
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("cancelFuncs entry still present 500ms after window-gone detection; poller did not self-cancel")
}

// TestRestoreBypassOnce_RestoreMaxAttemptsHook verifies that the
// bypassRestoreMaxAttempts Runtime field overrides the package constant,
// limiting how many BTab keystrokes are sent per tick.
func TestRestoreBypassOnce_RestoreMaxAttemptsHook(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "default permissions footer", // never returns bypass
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.bypassRestoreMaxAttempts = 2 // override the default of 4

	rt.restoreBypassOnce(context.Background(), "@10") //nolint:errcheck

	skCalls := fr.calledWith("send-keys")
	sTabCount := 0
	for _, call := range skCalls {
		for _, arg := range call {
			if arg == "BTab" {
				sTabCount++
			}
		}
	}
	if sTabCount != 2 {
		t.Errorf("bypassRestoreMaxAttempts=2: expected 2 BTab sends, got %d", sTabCount)
	}
}

// --- plan-mode bypass-poller gating tests (AC 2) ---

// TestBypassPoller_PlanModeNoBypassPollerOnSpawn verifies that Spawn with
// planMode=true does NOT register a bypass-restore poller for Yolo
// sessions. The bypass poller must only start after orcha records a
// plan_approval event.
func TestBypassPoller_PlanModeNoBypassPollerOnSpawn(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "",
		"new-window":   "@90",
		"send-keys":    "",
		"capture-pane": "footer shift+tab plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.bypassPollInterval = 5 * time.Millisecond
	rt.tuiApprovalPollInterval = time.Hour // disable detector for this test

	sess, err := store.Create(context.Background(), "claude", true, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { rt.cancelTuiApprovalDetector(sess.ID) })

	// Give the goroutine scheduler a chance to start any spurious pollers.
	time.Sleep(30 * time.Millisecond)

	rt.cancelMu.Lock()
	_, bypassPollerRunning := rt.cancelFuncs[sess.ID]
	rt.cancelMu.Unlock()

	if bypassPollerRunning {
		t.Error("AC 2: bypass-restore poller must NOT be registered while plan_mode=true; found cancelFuncs entry for sess.ID")
	}

	// Verify no BTab was sent (the bypass poller sends BTab; the plan-mode
	// verification used a pane that already showed "plan mode on" so no BTab there either).
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("AC 2: unexpected BTab while in plan mode (bypass poller must not run): call=%v", call)
			}
		}
	}
}

// --- enterBypassModeWithVerification tests ---

// TestEnterBypassModeWithVerification_HappyPath verifies that the helper sends
// exactly K BTab keystrokes when the first K pane captures do not contain
// "bypass permissions on" and the (K+1)-th does.
func TestEnterBypassModeWithVerification_HappyPath(t *testing.T) {
	const K = 2
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	seqPanes := make([]string, K+1)
	for i := 0; i < K; i++ {
		seqPanes[i] = "default permissions footer"
	}
	seqPanes[K] = "bypass permissions on"
	fr.seqResp = map[string][]string{"capture-pane": seqPanes}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	if err := rt.enterBypassModeWithVerification(context.Background(), "@10"); err != nil {
		t.Fatalf("enterBypassModeWithVerification: %v", err)
	}

	sTabCount := 0
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				sTabCount++
			}
		}
	}
	if sTabCount != K {
		t.Errorf("expected exactly %d BTab keystrokes, got %d", K, sTabCount)
	}
}

// TestEnterBypassModeWithVerification_AlreadyOn verifies that when the first
// capture already shows "bypass permissions on", zero BTab keystrokes are sent.
func TestEnterBypassModeWithVerification_AlreadyOn(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "bypass permissions on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	if err := rt.enterBypassModeWithVerification(context.Background(), "@10"); err != nil {
		t.Fatalf("enterBypassModeWithVerification: %v", err)
	}

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("already-on path: unexpected BTab; call=%v", call)
			}
		}
	}
}

// TestEnterBypassModeWithVerification_Timeout verifies that when bypass mode is
// never confirmed the helper returns an error containing "bypass".
func TestEnterBypassModeWithVerification_Timeout(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "default permissions footer",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	err := rt.enterBypassModeWithVerification(context.Background(), "@10")
	if err == nil {
		t.Fatal("expected error when bypass mode never confirmed, got nil")
	}
	if !strings.Contains(err.Error(), "bypass") {
		t.Errorf("error %q does not contain 'bypass'", err.Error())
	}
}

// TestEnterPlanModeWithVerification_AckDrivenSingleBTab is the regression test
// for the reported 2.4.1 flake ("plan mode not confirmed after 6 BTab
// attempts"): the old loop slept planModeVerifyPollInterval once per attempt
// and fired the next BTab while the previous transition was still rendering,
// over-cycling past Codex's Plan mode. The acknowledgement-driven helper must
// instead poll within one ack window until the marker appears, sending
// EXACTLY ONE BTab. Against the pre-change loop this test fails (that loop
// sends 2+ BTabs for this sequence).
func TestEnterPlanModeWithVerification_AckDrivenSingleBTab(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// The Codex footer keeps showing the old mode for several consecutive
	// polls after the first BTab and only then lands on the Plan mode marker.
	const oldFooter = "Default mode (shift+tab to cycle)"
	fr.seqResp = map[string][]string{
		"capture-pane": {oldFooter, oldFooter, oldFooter, "Plan mode (shift+tab to cycle)"},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval = time.Millisecond
	rt.planModeAckWindow = 30 * time.Millisecond

	if err := rt.enterPlanModeWithVerification(context.Background(), "@ack1", agentruntime.Codex); err != nil {
		t.Fatalf("enterPlanModeWithVerification: %v", err)
	}

	btabs := 0
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				btabs++
			}
		}
	}
	if btabs != 1 {
		t.Errorf("ack-driven verification must send exactly 1 BTab when the footer lands within the ack window, got %d", btabs)
	}
}

// TestEnterPlanModeWithVerification_AlreadyOn verifies idempotence for the
// plan-mode fragment: when the very first capture already contains it, zero
// BTab keystrokes are sent and the call returns nil immediately. (The
// bypass-mode fragment is covered by TestEnterBypassModeWithVerification_AlreadyOn.)
func TestEnterPlanModeWithVerification_AlreadyOn(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "Plan mode (shift+tab to cycle)",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	if err := rt.enterPlanModeWithVerification(context.Background(), "@idem", agentruntime.Codex); err != nil {
		t.Fatalf("enterPlanModeWithVerification: %v", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 0 {
		t.Errorf("already-on path must not send any keystrokes, got %v", calls)
	}
}

// TestCycleModeWithVerification_ExhaustionCarriesFooterExcerpt verifies that
// when the footer never shows the target fragment, the returned error keeps
// the load-bearing "<mode> not confirmed after %d BTab attempts" prefix (the
// codex kickoff e2e greps for it) AND appends a whitespace-collapsed excerpt
// of the final capture. The plan-mode subtest also demonstrates the
// acknowledgement budget is real: each of the 6 attempts polls the pane
// repeatedly within its ack window instead of abandoning after one sleep.
func TestCycleModeWithVerification_ExhaustionCarriesFooterExcerpt(t *testing.T) {
	t.Run("plan_mode", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{
			"send-keys":    "",
			"capture-pane": "DEFAULT MODE FOOTER distinct-codex-footer-token",
		})
		rt := makeRuntimeWithFake(t, store, fr)
		rt.planModePollInterval = time.Millisecond
		rt.planModeAckWindow = 20 * time.Millisecond

		err := rt.enterPlanModeWithVerification(context.Background(), "@exh1", agentruntime.Claude)
		if err == nil {
			t.Fatal("expected error when plan mode is never confirmed, got nil")
		}
		if !strings.Contains(err.Error(), "plan mode not confirmed after 6 BTab attempts") {
			t.Errorf("error %q must keep the load-bearing prefix with the attempt count", err.Error())
		}
		if !strings.Contains(err.Error(), "distinct-codex-footer-token") {
			t.Errorf("error %q must carry an excerpt of the final capture", err.Error())
		}
		// Budget realism: with a 20ms ack window and 1ms polls, the 6 attempts
		// must perform well over one poll each (the pre-change loop performed
		// exactly 7 captures: 1 initial + 1 per attempt).
		if captures := len(fr.calledWith("capture-pane")); captures < 12 {
			t.Errorf("expected ≥2 polls per attempt (≥12 captures over 6 attempts), got %d", captures)
		}
	})

	t.Run("bypass_mode", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{
			"send-keys":    "",
			"capture-pane": "plan mode on TOKEN-BYPASS-NEVER-SHOWN",
		})
		rt := makeRuntimeWithFake(t, store, fr)
		rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

		err := rt.enterBypassModeWithVerification(context.Background(), "@exh2")
		if err == nil {
			t.Fatal("expected error when bypass mode is never confirmed, got nil")
		}
		if !strings.Contains(err.Error(), "bypass mode not confirmed after 6 BTab attempts") {
			t.Errorf("error %q must keep the load-bearing prefix", err.Error())
		}
		if !strings.Contains(err.Error(), "TOKEN-BYPASS-NEVER-SHOWN") {
			t.Errorf("error %q must carry an excerpt of the final capture", err.Error())
		}
	})
}

// TestFooterExcerpt_CollapsedAndCapped verifies the excerpt shape that
// surfaces in HTTP 500 bodies: the last few non-empty lines joined onto one
// line with whitespace collapsed, capped at ~200 characters.
func TestFooterExcerpt_CollapsedAndCapped(t *testing.T) {
	got := footerExcerpt("noise line 1\nnoise line 2\n  Spaced\t\tout \n   \nfinal   line  here\n")
	want := "noise line 2 Spaced out final line here"
	if got != want {
		t.Errorf("footerExcerpt = %q, want %q", got, want)
	}
	if got := footerExcerpt(strings.Repeat("x", 500)); len(got) != 200 {
		t.Errorf("footerExcerpt length = %d, want capped at 200", len(got))
	}
	if got := footerExcerpt("\n \n\t\n"); got != "" {
		t.Errorf("footerExcerpt of a blank pane = %q, want empty", got)
	}
}

// --- AnswerPlan bypass-mode entry on approve tests ---

// TestAnswerPlan_ApproveYolo_BypassBeforeReminder verifies that on
// AnswerPlan approve for a Yolo plan-mode session, the tmux operations
// are ordered: decision keystroke → Escape → BTab-to-bypass → reminder SendPrompt.
// The bypass verification must complete before the reminder is sent.
func TestAnswerPlan_ApproveYolo_BypassBeforeReminder(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// capture-pane returns bypass mode on AND the composer-ready marker
	// immediately, so both bypass verification and the post-Escape
	// readiness poll complete on the first capture.
	fr.resp["capture-pane"] = "bypass permissions on ❯"
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.bypassPollInterval = time.Hour
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	// The reminder's transcript-verified delivery is stubbed to succeed
	// immediately — this test asserts keystroke ordering, not JSONL wiring
	// (that is covered by TestRunPostApprovalSideEffects_*JSONL* below).
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@ap_btab")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_btab","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_btab", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", ""); err != nil {
		t.Fatalf("AnswerPlan: %v", err)
	}
	t.Cleanup(func() { rt.cancelBypassPoller(sess.ID) })

	// Collect the ordered sequence of tmux operations.
	allCalls := fr.calledWith("send-keys")

	// Find: Escape key, reminder literal, and any BTab calls.
	escPos, reminderPos := -1, -1
	for i, call := range allCalls {
		for _, arg := range call {
			if arg == "Escape" && escPos == -1 {
				escPos = i
			}
		}
		if text, ok := extractSendKeysText(call); ok {
			if strings.Contains(text, "Director") && reminderPos == -1 {
				// reminder contains "Director" from directorPostApproveReminder
				reminderPos = i
			}
		}
	}

	if escPos == -1 {
		t.Error("Escape keystroke not found in send-keys calls")
	}
	if reminderPos == -1 {
		t.Error("director post-approve reminder send-keys call not found")
	}
	if escPos != -1 && reminderPos != -1 && escPos >= reminderPos {
		t.Errorf("Escape (pos %d) must appear before reminder (pos %d)", escPos, reminderPos)
	}

	// AC2/AC8: the load-bearing acceptance signal is that Claude recorded the
	// reminder as a user turn, not merely that tmux received the keystrokes —
	// assert the durable "delivered" outcome was persisted.
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	delivered := false
	for _, m := range msgs {
		if m.Type != "post_approval_reminder" {
			continue
		}
		var p postApprovalReminderPayload
		if err := json.Unmarshal(m.Payload, &p); err == nil && p.Status == "delivered" {
			delivered = true
		}
	}
	if !delivered {
		t.Error("expected a delivered post_approval_reminder outcome to be persisted")
	}
}

// TestAnswerPlan_ApproveYolo_BypassBTabBeforeReminder verifies that
// when bypass mode is not yet active, BTab keystrokes from
// enterBypassModeWithVerification appear between the Escape and the reminder
// SendPrompt. capture-pane never returns bypass so all 6 attempts are exhausted
// (warn is logged and reminder still sent). This catches regressions that drop
// enterBypassModeWithVerification or swap its position relative to the reminder.
func TestAnswerPlan_ApproveYolo_BypassBTabBeforeReminder(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	// capture-pane always returns "default permissions footer ❯" — the
	// composer-ready marker is present (so waitForComposerReady succeeds
	// immediately) but bypass is never confirmed, so
	// enterBypassModeWithVerification exhausts all BTabs and warns. The BTab
	// calls still appear in fr.calls before the reminder.
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "default permissions footer ❯",
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.bypassPollInterval = time.Hour
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@ap_ord")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_ord","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_ord", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", ""); err != nil {
		t.Fatalf("AnswerPlan: %v", err)
	}
	t.Cleanup(func() { rt.cancelBypassPoller(sess.ID) })

	allCalls := fr.calledWith("send-keys")

	escPos, btabPos, reminderPos := -1, -1, -1
	for i, call := range allCalls {
		for _, arg := range call {
			if arg == "Escape" && escPos == -1 {
				escPos = i
			}
			if arg == "BTab" && btabPos == -1 {
				btabPos = i
			}
		}
		if text, ok := extractSendKeysText(call); ok {
			if strings.Contains(text, "Director") && reminderPos == -1 {
				reminderPos = i
			}
		}
	}

	if escPos == -1 {
		t.Error("Escape keystroke not found")
	}
	if btabPos == -1 {
		t.Error("BTab keystroke not found — enterBypassModeWithVerification must be called before the reminder")
	}
	if reminderPos == -1 {
		t.Error("director post-approve reminder not found")
	}
	if escPos != -1 && btabPos != -1 && escPos >= btabPos {
		t.Errorf("Escape (pos %d) must appear before BTab (pos %d)", escPos, btabPos)
	}
	if btabPos != -1 && reminderPos != -1 && btabPos >= reminderPos {
		t.Errorf("BTab (pos %d) must appear before reminder (pos %d)", btabPos, reminderPos)
	}

	// AC8: assert the user-turn postcondition, not just keystroke ordering —
	// a bypass step that never confirms must not prevent the reminder from
	// being confirmed delivered.
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	delivered := false
	for _, m := range msgs {
		if m.Type != "post_approval_reminder" {
			continue
		}
		var p postApprovalReminderPayload
		if err := json.Unmarshal(m.Payload, &p); err == nil && p.Status == "delivered" {
			delivered = true
		}
	}
	if !delivered {
		t.Error("expected a delivered post_approval_reminder outcome despite bypass never confirming")
	}
}

// TestRunPostApprovalSideEffects_EscapeFailContinues verifies that a transient
// SendKey Escape failure does not permanently suppress the reminder: it fails
// only the attempt it occurred in, and the bounded whole-sequence retry (AC1
// deliverable 3) sends Escape again on the next attempt and succeeds.
func TestRunPostApprovalSideEffects_EscapeFailContinues(t *testing.T) {
	store := openTestStoreRT(t)

	var callMu sync.Mutex
	var sendKeysCalls [][]string
	var escapeCalls int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		callMu.Lock()
		defer callMu.Unlock()
		if len(args) == 0 {
			return nil, nil
		}
		switch args[0] {
		case "send-keys":
			cp := append([]string(nil), args...)
			sendKeysCalls = append(sendKeysCalls, cp)
			for _, a := range args {
				if a == "Escape" {
					escapeCalls++
					if escapeCalls == 1 {
						// First Escape attempt fails — the whole-sequence retry
						// must send it again on the next attempt.
						return nil, errors.New("simulated Escape failure")
					}
				}
			}
		case "capture-pane":
			// Composer-ready marker and bypass footer both present so the
			// second attempt clears readiness and bypass-verify immediately.
			return []byte("bypass permissions on ❯"), nil
		}
		return nil, nil
	}

	tc := tmux.New(tmux.WithRunner(runner))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	callMu.Lock()
	calls := append([][]string(nil), sendKeysCalls...)
	callMu.Unlock()

	reminderFound := false
	for _, call := range calls {
		if text, ok := extractSendKeysText(call); ok && strings.Contains(text, "Director") {
			reminderFound = true
			break
		}
	}
	if !reminderFound {
		t.Error("directorPostApproveReminder must eventually be sent even when the first Escape attempt fails")
	}
}

// --- AC1/AC2/AC3/AC4 hardened post-approval reminder delivery tests (AC8) ---

// TestRunPostApprovalSideEffects_WaitsForComposerReady verifies AC1: the
// runtime polls for the composer-ready marker after Escape rather than
// gating the reminder on a fixed sleep. capture-pane returns a not-ready pane
// for the first two polls, then the composer-ready marker — the reminder must
// still be delivered once readiness is observed, even though real Claude
// sometimes takes longer than the old 300ms fixed sleep to return to the
// composer.
func TestRunPostApprovalSideEffects_WaitsForComposerReady(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"Interrupted by user",     // not ready: attempt 1
			"Interrupted by user",     // not ready: attempt 2
			"bypass permissions on ❯", // ready from here on
		},
	}
	fr.seqIdx = map[string]int{}
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	captureCalls := fr.calledWith("capture-pane")
	if len(captureCalls) < 3 {
		t.Errorf("expected at least 3 capture-pane polls (2 not-ready + 1 ready), got %d", len(captureCalls))
	}

	reminderFound := false
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok && strings.Contains(text, "Director") {
			reminderFound = true
		}
	}
	if !reminderFound {
		t.Error("reminder must be delivered once the composer becomes ready, even after a slow readiness poll")
	}
}

// TestRunPostApprovalSideEffects_SwallowedEnterRetried verifies AC2: when the
// first reminder Enter is swallowed (verify returns false once),
// SendPromptVerified's internal retry resends Enter and the delivery is
// confirmed on the next verify call — the outer whole-sequence retry is never
// needed.
func TestRunPostApprovalSideEffects_SwallowedEnterRetried(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond

	var verifyCalls int
	var callMu sync.Mutex
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		if deadline == postApprovalIdempotencyCheckDeadline {
			return false, nil // idempotency pre-check: never yet delivered
		}
		callMu.Lock()
		defer callMu.Unlock()
		verifyCalls++
		return verifyCalls >= 2, nil // false on first (swallowed), true on retry
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	callMu.Lock()
	got := verifyCalls
	callMu.Unlock()
	if got != 2 {
		t.Errorf("verify calls = %d, want 2 (initial swallowed + 1 retry)", got)
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	attempt := -1
	for _, m := range msgs {
		if m.Type != "post_approval_reminder" {
			continue
		}
		var p postApprovalReminderPayload
		if err := json.Unmarshal(m.Payload, &p); err == nil && p.Status == "delivered" {
			attempt = p.Attempt
		}
	}
	if attempt != 1 {
		t.Errorf("delivered outcome attempt = %d, want 1 (SendPromptVerified's internal Enter retry must not count as a whole-sequence retry)", attempt)
	}
}

// TestWaitForComposerReady_BusyPaneNeverReady verifies AC1 directly against
// waitForComposerReady: a pane that always shows the persistent "❯" composer
// bar alongside an active "esc to interrupt" status line never satisfies
// readiness, and the call fails once its bounded timeout is exhausted rather
// than returning nil immediately (the pre-fix bug).
func TestWaitForComposerReady_BusyPaneNeverReady(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"capture-pane": "✻ Thinking… (3s · esc to interrupt)\n----------------------------------------\n❯\n----------------------------------------\n  esc to interrupt",
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalReadyTimeout = 20 * time.Millisecond

	err := rt.waitForComposerReady(context.Background(), "test-window", agentruntime.Claude)
	if err == nil {
		t.Fatal("waitForComposerReady() = nil for a pane stuck showing esc-to-interrupt, want an error")
	}
}

// TestRunPostApprovalSideEffects_EscapeRetriedWhenGenerationStartsLate
// verifies AC4: when Claude has not yet begun its automatic post-approval
// continuation at the moment the first Escape is sent (nothing to
// interrupt), and generation becomes observable shortly afterwards, the
// runtime sends Escape a second time before proceeding — rather than pasting
// the reminder into what is now a busy pane.
func TestRunPostApprovalSideEffects_EscapeRetriedWhenGenerationStartsLate(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	workingPane := "✻ Thinking… (3s · esc to interrupt)\n----------------------------------------\n❯\n----------------------------------------\n  esc to interrupt"
	idlePane := "----------------------------------------\n❯\n----------------------------------------\n  ? for shortcuts"
	fr.seqResp = map[string][]string{
		// Pre-Escape capture (sendInterruptEscape's first probe): idle, so
		// the first Escape has nothing to interrupt.
		"capture-pane": {
			idlePane,
			// Post-Escape observe-window probe: generation has now started.
			workingPane,
			// After the second Escape, settle to idle and stay there through
			// waitForComposerReady's stability requirement.
			idlePane, idlePane, idlePane, idlePane,
		},
	}
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = 500 * time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// ClaudePermMode Auto skips the bypass-restore step so the fake
	// capture-pane sequence below only needs to model the interrupt/ready
	// polls this test is actually about.
	agent := agentcfg.Agent{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	escapeCount := 0
	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "Escape" {
				escapeCount++
			}
		}
	}
	if escapeCount < 2 {
		t.Errorf("Escape sent %d times, want at least 2 (initial no-op + interrupt once generation was observed)", escapeCount)
	}
}

// TestRunPostApprovalSideEffects_NoDuplicateReminderAcrossRetries verifies
// AC5: across whole-sequence retries, the composer never accumulates more
// than one copy of the reminder text. The fake pane keeps showing the
// previous (unconfirmed) reminder paste in the composer on attempt 2 until
// an Escape clears it, at which point delivery is confirmed.
func TestRunPostApprovalSideEffects_NoDuplicateReminderAcrossRetries(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	staleComposerPane := "----------------------------------------\n❯ " + conversation.PasteNeedle(directorPostApproveReminder) + "\n----------------------------------------\n  ? for shortcuts"
	clearComposerPane := "----------------------------------------\n❯\n----------------------------------------\n  ? for shortcuts"

	// Stateful fake pane: a reminder paste leaves the composer showing the
	// pasted text (pending) until it has seen two Escape keystrokes since
	// that paste — modelling attempt 2's interrupt Escape (which does not by
	// itself clear stale draft text) followed by ensureComposerClear's
	// explicit clearing Escape.
	var mu sync.Mutex
	pending := false
	escapesSincePaste := 0
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := fr.run(ctx, args...)
		if len(args) == 0 {
			return out, err
		}
		mu.Lock()
		defer mu.Unlock()
		switch args[0] {
		case "send-keys":
			for _, a := range args {
				if a == "Escape" && pending {
					escapesSincePaste++
					if escapesSincePaste >= 2 {
						pending = false
					}
				}
			}
			if text, ok := extractSendKeysText(args); ok && strings.Contains(text, "Director") {
				pending = true
				escapesSincePaste = 0
			}
		case "capture-pane":
			if pending {
				return []byte(staleComposerPane), nil
			}
			return []byte(clearComposerPane), nil
		}
		return out, err
	}
	tc := tmux.New(tmux.WithRunner(runner))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond

	var verifyCalls int
	var callMu sync.Mutex
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		if deadline == postApprovalIdempotencyCheckDeadline {
			return false, nil
		}
		callMu.Lock()
		defer callMu.Unlock()
		verifyCalls++
		// SendPromptVerified calls verify once, then up to sendPromptMaxRetries
		// (3) more times on false — 4 calls total per attempt. Fail all 4 for
		// attempt 1 so it exhausts its own internal retries entirely (leaving
		// stray text in the composer) before attempt 2's first call succeeds.
		return verifyCalls > 4, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent := agentcfg.Agent{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	pasteCount := 0
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok && strings.Contains(text, "Director") {
			pasteCount++
		}
	}
	if pasteCount != 2 {
		t.Errorf("reminder pasted %d times, want exactly 2 (one per whole-sequence attempt, no accumulation)", pasteCount)
	}
}

// TestRunPostApprovalSideEffects_NoDuplicateReminderAcrossRetries_WrappedDraft
// is a regression test for the review finding on this card: a real Claude
// Code composer wraps a reminder-length draft across several rows below the
// "❯" glyph row, so the paste-verification needle (the tail of the prompt's
// last line) lands on a wrapped continuation row rather than on the glyph
// row itself. ensureComposerClear must still recognize this as a stale draft
// and clear it rather than pasting a duplicate on top.
func TestRunPostApprovalSideEffects_NoDuplicateReminderAcrossRetries_WrappedDraft(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	// Simulates the composer wrapping directorPostApproveReminder across
	// multiple rows: the glyph row only holds the opening words, and the
	// PasteNeedle tail ("...and stop.") is on a later continuation row with
	// no "❯" prefix — the shape the review flagged as breaking the old
	// same-line needle match.
	staleComposerPane := "----------------------------------------\n" +
		"❯ You are acting as the Director — see ROLES.md. Your deliverable for\n" +
		"  this approved plan is bdd cards. Do not run Edit, Write, or shell\n" +
		"  commands that modify files. After creating cards, give the user a\n" +
		"  short summary (card ids + one-line purpose each) and stop.\n" +
		"----------------------------------------\n" +
		"  ? for shortcuts"
	clearComposerPane := "----------------------------------------\n❯\n----------------------------------------\n  ? for shortcuts"

	needle := conversation.PasteNeedle(directorPostApproveReminder)
	if strings.Contains("❯ You are acting as the Director — see ROLES.md. Your deliverable for", needle) {
		t.Fatalf("test fixture invalid: needle %q unexpectedly present on the glyph row", needle)
	}

	var mu sync.Mutex
	pending := false
	escapesSincePaste := 0
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := fr.run(ctx, args...)
		if len(args) == 0 {
			return out, err
		}
		mu.Lock()
		defer mu.Unlock()
		switch args[0] {
		case "send-keys":
			for _, a := range args {
				if a == "Escape" && pending {
					escapesSincePaste++
					if escapesSincePaste >= 2 {
						pending = false
					}
				}
			}
			if text, ok := extractSendKeysText(args); ok && strings.Contains(text, "Director") {
				pending = true
				escapesSincePaste = 0
			}
		case "capture-pane":
			if pending {
				return []byte(staleComposerPane), nil
			}
			return []byte(clearComposerPane), nil
		}
		return out, err
	}
	tc := tmux.New(tmux.WithRunner(runner))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond

	var verifyCalls int
	var callMu sync.Mutex
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		if deadline == postApprovalIdempotencyCheckDeadline {
			return false, nil
		}
		callMu.Lock()
		defer callMu.Unlock()
		verifyCalls++
		return verifyCalls > 4, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent := agentcfg.Agent{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	pasteCount := 0
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok && strings.Contains(text, "Director") {
			pasteCount++
		}
	}
	if pasteCount != 2 {
		t.Errorf("reminder pasted %d times, want exactly 2 (one per whole-sequence attempt, no accumulation) — a wrapped stale draft must still be detected and cleared", pasteCount)
	}
}

// TestRunPostApprovalSideEffects_PreservesInformativeError verifies AC6: when
// every attempt fails and the outer detachedCtx deadline expires on the last
// attempt (producing a bare "context deadline exceeded"), the error returned
// to the caller still names the earlier, more specific delivery cause rather
// than the deadline error.
func TestRunPostApprovalSideEffects_PreservesInformativeError(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalReminderMaxAttempts = 2

	const specificCause = "claude did not record a user turn after 4 Enter attempts"
	var attempt int
	var callMu sync.Mutex
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		if deadline == postApprovalIdempotencyCheckDeadline {
			return false, nil
		}
		callMu.Lock()
		defer callMu.Unlock()
		attempt++
		if attempt == 1 {
			return false, errors.New(specificCause)
		}
		return false, context.DeadlineExceeded
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	err = rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent)
	if err == nil {
		t.Fatal("runPostApprovalSideEffects() = nil, want error")
	}
	if !errors.Is(err, ErrReminderNotDelivered) {
		t.Errorf("error does not wrap ErrReminderNotDelivered: %v", err)
	}
	if !strings.Contains(err.Error(), specificCause) {
		t.Errorf("error = %q, want it to contain the earlier specific cause %q, not just the later deadline error", err.Error(), specificCause)
	}
}

// TestRunPostApprovalSideEffects_BookkeepingSurvivesExpiredContext verifies
// AC7: even after the overall delivery budget (detachedCtx) has expired, the
// failed post_approval_reminder record is persisted and the session is moved
// to "attention" — the cleanup writes must run under a fresh context, not the
// expired one.
func TestRunPostApprovalSideEffects_BookkeepingSurvivesExpiredContext(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalReminderMaxAttempts = 1
	// Force the detachedCtx budget to already be exhausted by the time the
	// single attempt's failure is recorded.
	rt.postApprovalSideEffectsTimeout = time.Nanosecond
	rt.verifyUserTurnFn = func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
		return false, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	err = rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent)
	if !errors.Is(err, ErrReminderNotDelivered) {
		t.Fatalf("runPostApprovalSideEffects() err = %v, want ErrReminderNotDelivered", err)
	}

	got, getErr := store.Get(context.Background(), sess.ID)
	if getErr != nil {
		t.Fatalf("store.Get: %v", getErr)
	}
	if got.Status != "attention" {
		t.Errorf("session status = %q, want %q (bookkeeping must survive an already-expired detachedCtx)", got.Status, "attention")
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	found := false
	for _, m := range msgs {
		if m.Type != "post_approval_reminder" {
			continue
		}
		var p postApprovalReminderPayload
		if json.Unmarshal(m.Payload, &p) == nil && p.Status == "failed" {
			found = true
		}
	}
	if !found {
		t.Error("no failed post_approval_reminder record persisted despite an expired detachedCtx")
	}
}

// TestRunPostApprovalSideEffects_NeverRecorded_AttentionAndSentinel verifies
// AC3: when the reminder is never recorded as a JSONL user turn within the
// bounded retry budget, the runtime (a) persists a "failed" delivery record,
// (b) sets the session status to attention, and (c) returns an error
// distinguishable via errors.Is(err, ErrReminderNotDelivered) — not silently
// swallowed into a log warning, and not mistaken for approval failure (the
// approval keystroke and plan_approval audit row already landed by this
// point, verified below).
func TestRunPostApprovalSideEffects_NeverRecorded_AttentionAndSentinel(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.bypassPollInterval = time.Hour
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalReminderMaxAttempts = 1 // keep the test fast; 1 attempt is enough to exhaust the budget
	rt.verifyUserTurnFn = func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
		return false, nil // never recorded, no matter the baseline
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@never")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_never","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_never", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "")
	t.Cleanup(func() { rt.cancelBypassPoller(sess.ID) })
	if err == nil {
		t.Fatal("AnswerPlan: got nil error, want ErrReminderNotDelivered when the reminder is never recorded")
	}
	if !errors.Is(err, ErrReminderNotDelivered) {
		t.Errorf("AnswerPlan error = %v, want errors.Is(err, ErrReminderNotDelivered)", err)
	}
	// Must not be mistaken for a fully failed approval: plan_approval was
	// already recorded and plan_mode already flipped before the reminder ran.
	if errors.Is(err, ErrNoUnresolvedPlan) || errors.Is(err, ErrStalePlanDecision) {
		t.Errorf("AnswerPlan error = %v must not also match an approval-failure sentinel", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("session status = %q, want %q after exhausting reminder delivery retries", got.Status, "attention")
	}
	if got.PlanMode {
		t.Error("plan_mode must still be false: approval itself succeeded despite the reminder failing")
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	sawPlanApproval, sawFailedReminder := false, false
	for _, m := range msgs {
		switch m.Type {
		case "plan_approval":
			sawPlanApproval = true
		case "post_approval_reminder":
			var p postApprovalReminderPayload
			if err := json.Unmarshal(m.Payload, &p); err == nil && p.Status == "failed" {
				sawFailedReminder = true
			}
		}
	}
	if !sawPlanApproval {
		t.Error("plan_approval audit row must still be recorded even though the reminder failed")
	}
	if !sawFailedReminder {
		t.Error("expected a failed post_approval_reminder outcome to be persisted")
	}
}

// TestRetryPostApproval_RecoveryClearsAttention verifies the reviewer fix for
// orcha-lv3xwg: a successful RetryPostApproval call, run against a session
// that was left in "attention" by an earlier exhausted delivery, resets the
// status back to "active" so the dashboard stops showing it as needing
// attention once the resend actually lands.
func TestRetryPostApproval_RecoveryClearsAttention(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.bypassPollInterval = time.Hour
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalReminderMaxAttempts = 1
	delivered := false
	rt.verifyUserTurnFn = func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
		return delivered, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@recover")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_recover","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_recover", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "")
	t.Cleanup(func() { rt.cancelBypassPoller(sess.ID) })
	if !errors.Is(err, ErrReminderNotDelivered) {
		t.Fatalf("AnswerPlan error = %v, want ErrReminderNotDelivered to set up the attention precondition", err)
	}
	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Fatalf("session status = %q, want %q before retry", got.Status, "attention")
	}

	delivered = true
	if err := rt.RetryPostApproval(context.Background(), sess.ID); err != nil {
		t.Fatalf("RetryPostApproval: %v", err)
	}

	got, err = store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("session status after recovered retry = %q, want %q", got.Status, "active")
	}
}

// TestRetryPostApproval_UnrelatedAttentionPreserved verifies the reviewer fix
// does not overreach: when a session is in "attention" for a reason other
// than a failed reminder (no "failed" post_approval_reminder record on
// file), a successful RetryPostApproval call must leave that status alone —
// clearing it would mask an unrelated attention condition the dashboard
// still needs to surface.
func TestRetryPostApproval_UnrelatedAttentionPreserved(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.verifyUserTurnFn = func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
		return true, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	approvalPayload := json.RawMessage(`{"tool_use_id":"tu_unrelated"}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "plan_approval", approvalPayload); err != nil {
		t.Fatalf("AppendMessage plan_approval: %v", err)
	}
	// Attention here comes from an unrelated cause (e.g. a pending permission
	// prompt), never from a reminder delivery failure: no "failed"
	// post_approval_reminder record exists for this session.
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}

	if err := rt.RetryPostApproval(context.Background(), sess.ID); err != nil {
		t.Fatalf("RetryPostApproval: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("session status = %q, want %q: retry must not clear an attention reason it did not cause", got.Status, "attention")
	}
}

// TestRetryPostApproval_CompetingAttentionPreserved verifies the review fix
// for orcha-z27kvu round 2: a reminder-delivery failure that put the session
// into "attention" must not let a later, successful RetryPostApproval clear
// that status if some other cause has independently started driving
// "attention" in the meantime — here, a pending AskUserQuestion recorded
// after the reminder failure. lastReminderOutcomeFailed alone cannot see
// this: its most-recent-record check only proves the reminder once failed,
// not that nothing else now justifies "attention". clearReminderAttention
// must re-check the live signals before clearing.
func TestRetryPostApproval_CompetingAttentionPreserved(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.bypassPollInterval = time.Hour
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalReminderMaxAttempts = 1
	delivered := false
	rt.verifyUserTurnFn = func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
		return delivered, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@competing")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_competing","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_competing", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	// Step 1: exhaust reminder delivery -- records "failed" and sets attention.
	err = rt.AnswerPlan(context.Background(), sess.ID, "approve", "")
	t.Cleanup(func() { rt.cancelBypassPoller(sess.ID) })
	if !errors.Is(err, ErrReminderNotDelivered) {
		t.Fatalf("AnswerPlan error = %v, want ErrReminderNotDelivered to set up the attention precondition", err)
	}

	// Step 2: an unrelated AskUserQuestion becomes pending on the same
	// session -- the pre-tool hook path modeled directly against the
	// conversation store, since that's what FindPendingAskUserQuestionID reads.
	auqPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_auq","name":"AskUserQuestion","input":{}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "tu_auq", PayloadJSON: auqPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages AskUserQuestion: %v", err)
	}

	// Step 3: the reminder now lands -- RetryPostApproval must succeed but
	// leave "attention" alone because the AskUserQuestion is still pending.
	delivered = true
	if err := rt.RetryPostApproval(context.Background(), sess.ID); err != nil {
		t.Fatalf("RetryPostApproval: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("session status after retry = %q, want %q: a pending AskUserQuestion must survive the reminder recovery", got.Status, "attention")
	}
}

// TestRunPostApprovalSideEffects_Idempotent verifies AC4: invoking the
// post-approval sequence again for a session whose reminder is already
// recorded delivered performs no tmux send and reports success, so running it
// twice never produces two reminder user turns.
func TestRunPostApprovalSideEffects_Idempotent(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	// The idempotency check (a one-shot scan) and the real send-verify call
	// use distinct deadlines; use that, not the baseline, to tell them apart —
	// the idempotency baseline is now the session's StartedAt (non-zero), not
	// the zero value, so it can no longer double as the discriminator.
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("first runPostApprovalSideEffects: %v", err)
	}

	firstSendKeysCalls := len(fr.calledWith("send-keys"))
	if firstSendKeysCalls == 0 {
		t.Fatal("expected at least one send-keys call on first delivery")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("second runPostApprovalSideEffects: %v", err)
	}

	if got := len(fr.calledWith("send-keys")); got != firstSendKeysCalls {
		t.Errorf("send-keys calls after repeat invocation = %d, want %d (no-op: re-running must not resend anything)", got, firstSendKeysCalls)
	}

	reminderMsgs := 0
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	for _, m := range msgs {
		if m.Type == "post_approval_reminder" {
			reminderMsgs++
		}
	}
	if reminderMsgs != 1 {
		t.Errorf("post_approval_reminder message count = %d, want 1 (idempotent: no duplicate delivery record)", reminderMsgs)
	}
}

// TestRunPostApprovalSideEffects_IdempotentViaJSONLOnly verifies the second
// idempotency signal (AC4/AC7 design note): a session with no persisted
// delivery record, but whose reminder needle is already present in the
// JSONL transcript (e.g. delivered by a prior process that crashed before
// persisting the outcome), is also treated as a no-op.
func TestRunPostApprovalSideEffects_IdempotentViaJSONLOnly(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	// Simulate the needle already present in the JSONL transcript regardless
	// of baseline — no persisted "delivered" record exists for this session.
	rt.verifyUserTurnFn = func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
		return true, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	if got := len(fr.calledWith("send-keys")); got != 0 {
		t.Errorf("send-keys calls = %d, want 0: a needle already present in JSONL must short-circuit before any tmux send", got)
	}
}

// TestRunPostApprovalSideEffects_RealJSONLIntegration is an end-to-end
// integration test that exercises the real conversation.WaitForUserTurn
// verifier (no verifyUserTurnFn override) against an actual JSONL file on
// disk, mirroring TestWaitForUserTurnFindsUserTurnViaJSONL in
// internal/conversation. This proves the wiring described in AC2/AC8: a send
// whose Enter is swallowed on the first attempt is retried and, once a
// matching JSONL user turn is written to disk mid-poll, reports success.
//
// Not parallel — uses t.Setenv("HOME", ...).
func TestRunPostApprovalSideEffects_RealJSONLIntegration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	store := openTestStoreRT(t)
	projectDir := t.TempDir()

	var sendKeysCount int
	var mu sync.Mutex
	needle := conversation.PasteNeedle(directorPostApproveReminder)
	projDir := conversation.ClaudeProjectDir(home, projectDir)

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(args) == 0 {
			return nil, nil
		}
		switch args[0] {
		case "capture-pane":
			return []byte("bypass permissions on ❯"), nil
		case "send-keys":
			for _, a := range args {
				if a == "Enter" {
					sendKeysCount++
					if sendKeysCount == 1 {
						// First Enter is "swallowed": write the JSONL user turn
						// only after the SECOND Enter, so the first
						// SendPromptVerified verify() call must return false.
						return nil, nil
					}
					if sendKeysCount == 2 {
						if err := os.MkdirAll(projDir, 0o755); err != nil {
							t.Errorf("mkdir project dir: %v", err)
							return nil, nil
						}
						line := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%q},"timestamp":%q}`,
							needle, time.Now().UTC().Format(time.RFC3339Nano))
						f, err := os.OpenFile(filepath.Join(projDir, "session.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
						if err != nil {
							t.Errorf("open jsonl: %v", err)
							return nil, nil
						}
						_, _ = f.WriteString(line + "\n")
						f.Close()
					}
				}
			}
		}
		return nil, nil
	}

	tc := tmux.New(tmux.WithRunner(runner))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	// Just above conversation package's internal 150ms JSONL poll interval, so
	// the first (swallowed) verify() gets one real poll before its deadline —
	// keeps the test fast without racing the poller.
	rt.postApprovalVerifyDeadline = 300 * time.Millisecond

	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	mu.Lock()
	got := sendKeysCount
	mu.Unlock()
	if got < 2 {
		t.Errorf("Enter sends = %d, want >= 2 (first swallowed, retry finds the real JSONL turn)", got)
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	delivered := false
	for _, m := range msgs {
		if m.Type != "post_approval_reminder" {
			continue
		}
		var p postApprovalReminderPayload
		if err := json.Unmarshal(m.Payload, &p); err == nil && p.Status == "delivered" {
			delivered = true
		}
	}
	if !delivered {
		t.Error("expected a delivered outcome once the real JSONL verifier found the user turn")
	}
}

// TestRunPostApprovalSideEffects_IgnoresOlderSessionsReminder is a regression
// test for review feedback on orcha-gt6hvj: the idempotency JSONL fallback
// must not match a reminder delivered by an older, unrelated Director session
// in the same project directory. conversation.WaitForUserTurn matches any
// transcript file modified at or after its baseline, so scanning with a zero
// baseline made every later session see the old session's reminder needle and
// incorrectly no-op before ever sending Escape or the reminder. The fallback
// must be scoped to this session's StartedAt.
//
// Not parallel — uses t.Setenv("HOME", ...).
func TestRunPostApprovalSideEffects_IgnoresOlderSessionsReminder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	store := openTestStoreRT(t)
	projectDir := t.TempDir()
	needle := conversation.PasteNeedle(directorPostApproveReminder)
	projDir := conversation.ClaudeProjectDir(home, projectDir)

	// Simulate an older session's already-delivered reminder: a JSONL file
	// containing the needle, written and modified well before the new
	// session is created below.
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}
	oldTs := time.Now().Add(-1 * time.Hour)
	oldLine := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%q},"timestamp":%q}`,
		needle, oldTs.UTC().Format(time.RFC3339Nano))
	oldPath := filepath.Join(projDir, "old-session.jsonl")
	if err := os.WriteFile(oldPath, []byte(oldLine+"\n"), 0o600); err != nil {
		t.Fatalf("write old jsonl: %v", err)
	}
	if err := os.Chtimes(oldPath, oldTs, oldTs); err != nil {
		t.Fatalf("chtimes old jsonl: %v", err)
	}

	var sendKeysCount int
	var mu sync.Mutex
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(args) == 0 {
			return nil, nil
		}
		switch args[0] {
		case "capture-pane":
			return []byte("bypass permissions on ❯"), nil
		case "send-keys":
			for _, a := range args {
				if a == "Enter" {
					sendKeysCount++
					newLine := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%q},"timestamp":%q}`,
						needle, time.Now().UTC().Format(time.RFC3339Nano))
					f, err := os.OpenFile(filepath.Join(projDir, "new-session.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
					if err != nil {
						t.Errorf("open jsonl: %v", err)
						return nil, nil
					}
					_, _ = f.WriteString(newLine + "\n")
					f.Close()
				}
			}
		}
		return nil, nil
	}

	tc := tmux.New(tmux.WithRunner(runner))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalVerifyDeadline = 2 * time.Second

	// The new session's StartedAt is after the old JSONL file's mtime, so
	// the idempotency scan (scoped to StartedAt) must not match it.
	sess, err := store.Create(context.Background(), "claude", true, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	if err := rt.runPostApprovalSideEffects(context.Background(), sess.ID, "test-window", *agent); err != nil {
		t.Fatalf("runPostApprovalSideEffects: %v", err)
	}

	mu.Lock()
	got := sendKeysCount
	mu.Unlock()
	if got == 0 {
		t.Fatal("expected the reminder to be sent for a new session despite an older session's matching JSONL turn")
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	delivered := false
	for _, m := range msgs {
		if m.Type != "post_approval_reminder" {
			continue
		}
		var p postApprovalReminderPayload
		if err := json.Unmarshal(m.Payload, &p); err == nil && p.Status == "delivered" {
			delivered = true
		}
	}
	if !delivered {
		t.Error("expected a delivered outcome; the old session's reminder must not have short-circuited this session's delivery")
	}
}

// TestTuiApprovalDetector_ReminderNeverRecorded_AttentionSet verifies AC6:
// the TUI-observed approval path gets the same attention-on-failure behaviour
// as the dashboard path (AnswerPlan) when the reminder is never recorded.
func TestTuiApprovalDetector_ReminderNeverRecorded_AttentionSet(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.tuiApprovalPollInterval = 10 * time.Millisecond
	rt.bypassPollInterval = time.Hour
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalReminderMaxAttempts = 1
	rt.verifyUserTurnFn = func(context.Context, string, time.Time, string, time.Duration) (bool, error) {
		return false, nil
	}

	sess, err := store.Create(context.Background(), "claude", true, "test", "@tuinever")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_tuinever","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	toolResultPayload := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_tuinever","content":[{"type":"text","text":"User has approved your plan."}],"is_error":false}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_tuinever", PayloadJSON: toolCallPayload, Ts: time.Now()},
		{Role: "tool_result", ToolCallID: "tu_tuinever", PayloadJSON: toolResultPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	rt.startTuiApprovalDetector(sess.ID, "@tuinever", *agent)
	t.Cleanup(func() { rt.cancelTuiApprovalDetector(sess.ID); rt.cancelBypassPoller(sess.ID) })

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := store.Get(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("store.Get: %v", err)
		}
		if got.Status == "attention" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("expected session status to become attention after the TUI-observed path exhausts reminder delivery retries")
}

// --- plan_approval audit event tests (AC 3) ---

// TestAnswerPlan_ApprovePlanMode_RecordsPlanApproval verifies that AnswerPlan
// with an approve decision on a plan-mode session (sess.PlanMode=true):
//   - appends a plan_approval message with source="orcha"
//   - flips the session's plan_mode to false
//   - starts the bypass-restore poller for Yolo agents
func TestAnswerPlan_ApprovePlanMode_RecordsPlanApproval(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.bypassPollInterval = time.Hour                                                  // don't let poller tick during test
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond // speed up enterBypassModeWithVerification
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	// Create a plan-mode session (PlanMode=true).
	sess, err := store.Create(context.Background(), "claude", true, "test", "@91")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_ap1","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_ap1", PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	if err := rt.AnswerPlan(context.Background(), sess.ID, "approve", ""); err != nil {
		t.Fatalf("AnswerPlan approve_manual: %v", err)
	}

	// Verify plan_approval event was appended.
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	var approvalMsg *Message
	for i := range msgs {
		if msgs[i].Type == "plan_approval" {
			approvalMsg = &msgs[i]
			break
		}
	}
	if approvalMsg == nil {
		t.Fatal("AC 3: expected plan_approval message in directorsess store, got none")
	}

	var payload struct {
		Decision  string `json:"decision"`
		Source    string `json:"source"`
		ToolUseID string `json:"tool_use_id"`
	}
	if err := json.Unmarshal(approvalMsg.Payload, &payload); err != nil {
		t.Fatalf("unmarshal plan_approval payload: %v", err)
	}
	if payload.Decision != "approve" {
		t.Errorf("plan_approval decision = %q, want %q", payload.Decision, "approve")
	}
	if payload.Source != "orcha" {
		t.Errorf("plan_approval source = %q, want %q", payload.Source, "orcha")
	}
	if payload.ToolUseID != "tu_ap1" {
		t.Errorf("plan_approval tool_use_id = %q, want %q", payload.ToolUseID, "tu_ap1")
	}

	// Verify plan_mode flipped to false.
	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.PlanMode {
		t.Error("AC 3: plan_mode must be false after AnswerPlan approve, still true")
	}

	// Verify bypass-restore poller was started for Yolo agent.
	rt.cancelMu.Lock()
	_, pollerRunning := rt.cancelFuncs[sess.ID]
	rt.cancelMu.Unlock()
	if !pollerRunning {
		t.Error("AC 3: bypass-restore poller must start after plan approval for Yolo agent")
	}
	rt.cancelBypassPoller(sess.ID)
}

// --- TUI-observed approval detector tests (AC 4, AC 5) ---

// TestTuiApprovalDetector_DetectsRealResultAndRecords verifies that when the
// conversation store contains a real (non-synthetic) ExitPlanMode tool_result,
// the TUI-observed approval detector:
//   - appends a plan_approval event with source="tui_observed"
//   - flips plan_mode to false
//   - starts the bypass-restore poller for Yolo agents (AC 4)
//   - sends directorPostApproveReminder to the pane (AC 6)
func TestTuiApprovalDetector_DetectsRealResultAndRecords(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	// capture-pane returns bypass mode on AND the composer-ready marker
	// immediately, so bypass verification and the post-Escape readiness poll
	// both complete on the first capture.
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": "bypass permissions on ❯"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.tuiApprovalPollInterval = 10 * time.Millisecond
	rt.bypassPollInterval = time.Hour
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalEscapeObserveWindow = time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.verifyUserTurnFn = func(_ context.Context, _ string, _ time.Time, _ string, deadline time.Duration) (bool, error) {
		return deadline != postApprovalIdempotencyCheckDeadline, nil
	}

	// Create a plan-mode session.
	sess, err := store.Create(context.Background(), "claude", true, "test", "@93")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Append ExitPlanMode tool_call and a real tool_result (non-empty content).
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_tui1","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	toolResultPayload := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_tui1","content":[{"type":"text","text":"User has approved your plan."}],"is_error":false}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_tui1", PayloadJSON: toolCallPayload, Ts: time.Now()},
		{Role: "tool_result", ToolCallID: "tu_tui1", PayloadJSON: toolResultPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	// Get agent for the detector.
	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}

	// Start the TUI approval detector directly.
	rt.startTuiApprovalDetector(sess.ID, "@93", *agent)

	// Poll until plan_approval is recorded or deadline.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
		if err != nil {
			t.Fatalf("store.Messages: %v", err)
		}
		for _, m := range msgs {
			if m.Type != "plan_approval" {
				continue
			}
			// Found it — verify payload.
			var payload struct {
				Decision  string `json:"decision"`
				Source    string `json:"source"`
				ToolUseID string `json:"tool_use_id"`
			}
			if err := json.Unmarshal(m.Payload, &payload); err != nil {
				t.Fatalf("unmarshal plan_approval: %v", err)
			}
			if payload.Source != "tui_observed" {
				t.Errorf("AC 4: plan_approval source = %q, want %q", payload.Source, "tui_observed")
			}
			if payload.ToolUseID != "tu_tui1" {
				t.Errorf("AC 4: plan_approval tool_use_id = %q, want %q", payload.ToolUseID, "tu_tui1")
			}

			// Verify plan_mode flipped.
			got, err := store.Get(context.Background(), sess.ID)
			if err != nil {
				t.Fatalf("store.Get: %v", err)
			}
			if got.PlanMode {
				t.Error("AC 4: plan_mode must be false after TUI-observed approval, still true")
			}

			// Verify bypass poller started.
			rt.cancelMu.Lock()
			_, pollerRunning := rt.cancelFuncs[sess.ID]
			rt.cancelMu.Unlock()
			if !pollerRunning {
				t.Error("AC 4: bypass-restore poller must start after TUI-observed approval for Yolo agent")
			}
			rt.cancelBypassPoller(sess.ID)

			// Wait for the post-approval side effects to run.
			time.Sleep(500 * time.Millisecond)

			// AC 6: reminder must be sent via TUI-observed path.
			reminderFound := false
			for _, call := range fr.calledWith("send-keys") {
				if text, ok := extractSendKeysText(call); ok && strings.Contains(text, "Director") {
					reminderFound = true
					break
				}
			}
			if !reminderFound {
				t.Error("AC 6: directorPostApproveReminder not sent by TUI-observed approval path")
			}

			// AC6/AC8(e): the TUI-observed path gets the same transcript-verified
			// delivery outcome as the dashboard path. msgs was captured before the
			// side effects ran, so re-fetch.
			msgs2, err := store.Messages(context.Background(), sess.ID, 0, 100)
			if err != nil {
				t.Fatalf("store.Messages: %v", err)
			}
			delivered := false
			for _, mm := range msgs2 {
				if mm.Type != "post_approval_reminder" {
					continue
				}
				var p postApprovalReminderPayload
				if err := json.Unmarshal(mm.Payload, &p); err == nil && p.Status == "delivered" {
					delivered = true
				}
			}
			if !delivered {
				t.Error("AC6: expected a delivered post_approval_reminder outcome via the TUI-observed path")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("AC 4: plan_approval event not detected by TUI-observed approval detector within 500ms")
}

// TestTuiApprovalDetector_StringContentApproval verifies that the detector
// recognises the canonical real TUI approval shape where tool_result.content is
// an approval-marker string ("User has approved your plan.") rather than an array.
func TestTuiApprovalDetector_StringContentApproval(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.tuiApprovalPollInterval = 10 * time.Millisecond
	rt.bypassPollInterval = time.Hour

	sess, err := store.Create(context.Background(), "claude", true, "test", "@95")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Use the canonical string-content shape produced by the real Claude TUI.
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_str","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	toolResultPayload := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_str","content":"User has approved your plan.","is_error":false}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_str", PayloadJSON: toolCallPayload, Ts: time.Now()},
		{Role: "tool_result", ToolCallID: "tu_str", PayloadJSON: toolResultPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found in registry")
	}
	rt.startTuiApprovalDetector(sess.ID, "@95", *agent)

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
		if err != nil {
			t.Fatalf("store.Messages: %v", err)
		}
		for _, m := range msgs {
			if m.Type != "plan_approval" {
				continue
			}
			var p struct {
				Source    string `json:"source"`
				ToolUseID string `json:"tool_use_id"`
			}
			if err := json.Unmarshal(m.Payload, &p); err != nil {
				t.Fatalf("unmarshal plan_approval: %v", err)
			}
			if p.Source != "tui_observed" {
				t.Errorf("string-content approval: source = %q, want tui_observed", p.Source)
			}
			if p.ToolUseID != "tu_str" {
				t.Errorf("string-content approval: tool_use_id = %q, want tu_str", p.ToolUseID)
			}
			rt.cancelBypassPoller(sess.ID)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("string-content TUI approval not detected within 500ms (toolResultIsApproval must match approval-marker string content)")
}

// TestTuiApprovalDetector_NonApprovalResult verifies that the detector does NOT
// fire when the ExitPlanMode tool_result content does not match any approval
// marker — e.g. a refine/feedback/reject outcome that produces different text.
// This is the regression test for AC 4/6: the bypass poller must not start until
// a confirmed plan-approval event is persisted.
func TestTuiApprovalDetector_NonApprovalResult(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.tuiApprovalPollInterval = 10 * time.Millisecond

	sess, err := store.Create(context.Background(), "claude", true, "test", "@96")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Non-approval ExitPlanMode result: refine/feedback text that does NOT match
	// any exitPlanModeApprovalMarkers entry.
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_rej","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	toolResultPayload := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_rej","content":"User requested plan refinement.","is_error":false}]}}`
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_rej", PayloadJSON: toolCallPayload, Ts: time.Now()},
		{Role: "tool_result", ToolCallID: "tu_rej", PayloadJSON: toolResultPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found")
	}
	rt.startTuiApprovalDetector(sess.ID, "@96", *agent)

	// Wait; no plan_approval should appear and plan_mode must remain true.
	time.Sleep(80 * time.Millisecond)
	rt.cancelTuiApprovalDetector(sess.ID)

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	for _, m := range msgs {
		if m.Type == "plan_approval" {
			t.Errorf("non-approval ExitPlanMode result must not create plan_approval event; got: %s", m.Payload)
		}
	}

	// plan_mode must still be true.
	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if !got.PlanMode {
		t.Error("plan_mode must remain true after non-approval ExitPlanMode result")
	}

	// bypass poller must not have started.
	rt.cancelMu.Lock()
	_, pollerRunning := rt.cancelFuncs[sess.ID]
	rt.cancelMu.Unlock()
	if pollerRunning {
		t.Error("bypass-restore poller must not start after a non-approval ExitPlanMode result")
		rt.cancelBypassPoller(sess.ID)
	}
}

// TestTuiApprovalDetector_IgnoresSyntheticResult verifies that the detector
// does NOT fire when the only ExitPlanMode tool_result is the synthetic empty-
// content one written by AnswerPlan (buildSyntheticPlanResultPayload).
func TestTuiApprovalDetector_IgnoresSyntheticResult(t *testing.T) {
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	projectDir := t.TempDir()
	makeDirectorPromptFile(t, projectDir)
	rt := NewRuntime(store, tc, reg, "test-session", projectDir, "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.tuiApprovalPollInterval = 10 * time.Millisecond

	sess, err := store.Create(context.Background(), "claude", true, "test", "@94")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	convKey := "director:" + sess.ID
	if err := cs.RegisterCapture(context.Background(), "test-window", convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Append ExitPlanMode tool_call and the SYNTHETIC empty-content result
	// that AnswerPlan writes. The detector must ignore this.
	toolCallPayload := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_syn","name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`
	syntheticResult := buildSyntheticPlanResultPayload("tu_syn")
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "tu_syn", PayloadJSON: toolCallPayload, Ts: time.Now()},
		{Role: "tool_result", ToolCallID: "tu_syn", PayloadJSON: syntheticResult, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	agent, ok := reg.Get("claude")
	if !ok {
		t.Fatal("claude agent not found")
	}

	rt.startTuiApprovalDetector(sess.ID, "@94", *agent)

	// Wait briefly; no plan_approval should appear.
	time.Sleep(80 * time.Millisecond)
	rt.cancelTuiApprovalDetector(sess.ID)

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("store.Messages: %v", err)
	}
	for _, m := range msgs {
		if m.Type == "plan_approval" {
			t.Errorf("detector must ignore synthetic tool_result; got unexpected plan_approval: %s", m.Payload)
		}
	}
}

// TestPaneLooksLikeAskUserQuestionSubmitTab verifies the v2.1.166+ submit-tab
// detector using the live pane layout from the task report.
func TestPaneLooksLikeAskUserQuestionSubmitTab(t *testing.T) {
	t.Parallel()

	// Verbatim fixture from the live Claude Code v2.1.166 TUI (Submit tab focused).
	submitTabPane := strings.Join([]string{
		"←  ☐ Rewrite policy  ☐ Custom guard  ✔ Submit  →",
		"When doctor --fix ...?   1. Always rewrite to current exe   2. Only when path is missing  ...  Chat about this  Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel",
	}, "\n")

	if !paneLooksLikeAskUserQuestionSubmitTab(submitTabPane) {
		t.Error("paneLooksLikeAskUserQuestionSubmitTab() = false for live submit-tab pane, want true")
	}
	if !paneHasPendingAskUserQuestionSubmit(submitTabPane) {
		t.Error("paneHasPendingAskUserQuestionSubmit() = false for live submit-tab pane, want true")
	}

	// Negative: plain permission dialog (numbered rows, ❯ cursor, no tab row, no footer).
	permissionPane := strings.Join([]string{
		"Run command: bash echo hello",
		"❯ 1. Yes",
		"  2. No",
		"  3. No, and don't ask again",
	}, "\n")
	if paneLooksLikeAskUserQuestionSubmitTab(permissionPane) {
		t.Error("paneLooksLikeAskUserQuestionSubmitTab() = true for permission dialog, want false")
	}

	// Negative: idle/blank pane.
	if paneLooksLikeAskUserQuestionSubmitTab("  ⏵⏵ bypass permissions on   ~  claude ✓  ") {
		t.Error("paneLooksLikeAskUserQuestionSubmitTab() = true for idle pane, want false")
	}

	// Negative: AUQ tab row present but no footer signal — should not fire.
	noFooterPane := "←  ☐ Q1  ✔ Submit  →\nSome question here"
	if paneLooksLikeAskUserQuestionSubmitTab(noFooterPane) {
		t.Error("paneLooksLikeAskUserQuestionSubmitTab() = true for tab-row-only pane (no footer), want false")
	}

	// Negative: normal v2.1.166 active question-tab pane — has ✔ Submit in the
	// tab row AND footer signals, but also has a ❯ option cursor.  Must NOT fire
	// the submit-tab detector, otherwise AnswerQuestion would wrongly try to
	// navigate Left before selecting and would end up on the wrong tab.
	activeQPane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
		"When doctor --fix ...?",
		"❯ 1. Always rewrite to current exe",
		"  2. Only when path is missing",
		"Chat about this  Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel",
	}, "\n")
	if paneLooksLikeAskUserQuestionSubmitTab(activeQPane) {
		t.Error("paneLooksLikeAskUserQuestionSubmitTab() = true for active question-tab pane with ❯ cursor, want false")
	}

	// Negative: verbatim real-world v2.1.152 capture (also used in tuipending
	// detect_test.go).  It has ✔ Submit in the tab row, "Chat about this" as a
	// numbered option, AND a leading ❯ cursor on option 1.  Must NOT fire.
	v2152Pane := strings.Join([]string{
		"←  ☒ Esc scope  ☐ Esc + draft  ✔ Submit  →",
		"When should pressing Esc forward to the tmux pane?",
		"❯ 1. Anywhere in the AgentPane ✔     Esc forwards to tmux whenever any part of the AgentPane is focused ...",
		"  2. Only when composer textarea is focused     Esc only forwards when the message-input textarea has focus. ...",
		"  3. Pane has focus OR no other interactive element     Add a listener on the AgentPane root div (tabindex) ...",
		"  4. Type something.",
		"────────────────────────────────────────────────",
		"  5. Chat about this",
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
	}, "\n")
	if paneLooksLikeAskUserQuestionSubmitTab(v2152Pane) {
		t.Error("paneLooksLikeAskUserQuestionSubmitTab() = true for v2.1.152 real-world fixture (has ❯ cursor), want false")
	}

	// Positive: Submit-tab pane whose option-description text happens to contain
	// the ❯ character (e.g., "Filter ❯ 100").  The ❯ is embedded mid-line, not
	// leading a line, so it is NOT the option cursor — the detector must still
	// return true.  This exercises the line-level cursor check: a full-pane
	// strings.Contains(pane, "❯") would incorrectly return false here.
	submitTabEmbeddedArrow := strings.Join([]string{
		"←  ☐ Q0  ✔ Submit  →",
		"Filter results?  1. Keep all  2. Filter ❯ 100  Chat about this  Tab to switch questions",
	}, "\n")
	if !paneLooksLikeAskUserQuestionSubmitTab(submitTabEmbeddedArrow) {
		t.Error("paneLooksLikeAskUserQuestionSubmitTab() = false for submit-tab pane with ❯ embedded in option text, want true")
	}
}

// TestAnswerQuestion_SubmitTabNormalizesBeforeSelecting verifies that when the
// tmux pane is focused on the ✔ Submit tab at the start of AnswerQuestion, the
// driver sends Left presses to navigate back to Q0 before driving selections.
func TestAnswerQuestion_SubmitTabNormalizesBeforeSelecting(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// The initial normalization capture returns a submit-tab pane; subsequent
	// captures return the Q0 content after navigating Left.
	submitTabPane := strings.Join([]string{
		"←  ☐ Rewrite policy  ✔ Submit  →",
		"When doctor --fix ...?   1. Always rewrite   2. Only sometimes  Chat about this  Tab to switch questions",
	}, "\n")
	q0Pane := "1. Always rewrite\n2. Only sometimes" // numbered Q0 pane after Left navigation
	fr.seqResp = map[string][]string{
		"capture-pane": {
			submitTabPane, // normalization check — IS submit-tab → navigate Left
			q0Pane,        // waitForTabContent poll: Q0 content appeared → accepted
			q0Pane,        // Q0 selectPrePane (numbered)
			// drain check: empty → not pending → return
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@submit-norm")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Always rewrite", "Only sometimes"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Always rewrite"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Normalization: 1 Left press (len(specs) = 1).
	// Q0: "1" (numeric for Always rewrite, oIdx=0), Right (Submit tab), Enter (submit).
	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantKeys := []string{"Left", "1", "Right", "Enter"}
	if !slicesEqual(keys, wantKeys) {
		t.Errorf("keys = %v, want %v (Left from normalization, then numeric select + submit)", keys, wantKeys)
	}
}

// TestAnswerQuestion_SubmitTabNormalizesTwoQuestions verifies that when the pane
// starts on the ✔ Submit tab and there are N=2 questions, the driver sends Left×2
// (not Left×1) before driving selections so both question loops start from Q0.
func TestAnswerQuestion_SubmitTabNormalizesTwoQuestions(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	submitTabPane := strings.Join([]string{
		"←  ☐ Colour  ☐ Shape  ✔ Submit  →",
		"Questions answered.  1. Red  2. Blue  1. Circle  2. Square  Chat about this  Tab to switch questions",
	}, "\n")
	// After Left×2 the pane shows Q0 (numbered options, matches specs[0]).
	q0Pane := "1. Red\n2. Blue"
	// After Q0→Right the pane shows Q1 (numbered options, matches specs[1]).
	q1Pane := "1. Circle\n2. Square"
	fr.seqResp = map[string][]string{
		"capture-pane": {
			submitTabPane, // normalization check — IS submit-tab → Left×2
			q0Pane,        // waitForTabContent: Q0 appeared → accepted
			q0Pane,        // Q0 selectPrePane (numbered → numeric press)
			q1Pane,        // waitForNextQuestionContent: Q1 options appeared → auto-advance (no Right sent)
			q1Pane,        // Q1 selectPrePane (numbered → numeric press)
			// drain check: default empty → not pending → nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@submit-norm2")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Red", "Blue"}},
		{MultiSelect: false, Options: []string{"Circle", "Square"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Red"}},
		{SelectedOptions: []string{"Square"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Left Left (normalization N=2), 1 (Q0 Red=option0), 2 (Q1 Square=option1),
	// Right (advance to Submit tab), Enter (submit).
	// No Right between Q0 and Q1 because waitForNextQuestionContent detected Q1
	// auto-advance after the numeric press and continued the question loop.
	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantKeys := []string{"Left", "Left", "1", "2", "Right", "Enter"}
	if !slicesEqual(keys, wantKeys) {
		t.Errorf("keys = %v, want %v (Left×2 normalization, Q0 select, Q1 select, submit)", keys, wantKeys)
	}
}

// TestAnswerQuestion_NonFirstQuestionTabNormalizesBeforeSelecting verifies that
// when the pane starts on a visible non-first question tab, the driver navigates
// back to Q0 before applying answers. Without this normalization, the Q0 numeric
// selection would be sent while the TUI focus is still on Q1.
func TestAnswerQuestion_NonFirstQuestionTabNormalizesBeforeSelecting(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	q1ActivePane := strings.Join([]string{
		"←  ☒ Colour  ☐ Shape  ✔ Submit  →",
		"Choose shape?",
		"❯ 1. Circle",
		"  2. Square",
		"Chat about this  Tab to switch questions",
	}, "\n")
	q0Pane := "Choose colour?\n1. Red\n2. Blue"
	q1Pane := "Choose shape?\n1. Circle\n2. Square"
	fr.seqResp = map[string][]string{
		"capture-pane": {
			q1ActivePane, // normalization check — Q1 active → Left×1
			q0Pane,       // waitForTabContent: Q0 appeared → accepted
			q0Pane,       // Q0 selectPrePane (numbered → numeric press)
			q1Pane,       // waitForNextQuestionContent: Q1 appeared → auto-advance
			q1Pane,       // Q1 selectPrePane (numbered → numeric press)
			// drain check: default empty → not pending → nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@q1-norm")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{Question: "Choose colour?", MultiSelect: false, Options: []string{"Red", "Blue"}},
		{Question: "Choose shape?", MultiSelect: false, Options: []string{"Circle", "Square"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Blue"}},
		{SelectedOptions: []string{"Circle"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantKeys := []string{"Left", "2", "1", "Right", "Enter"}
	if !slicesEqual(keys, wantKeys) {
		t.Errorf("keys = %v, want %v (Left normalization from Q1, then Q0/Q1 selections)", keys, wantKeys)
	}
}

// TestAnswerQuestion_NormalQuestionTabSkipsNormalization verifies that when
// AnswerQuestion starts with the pane already on a normal AUQ question-tab
// (❯ option cursor visible, ✔ Submit present in tab row, footer signals
// present), the driver does NOT send any Left key-presses — the submit-tab
// normalisation path must be bypassed because the cursor proves this is an
// active question tab, not the Submit tab.
//
// The fixture uses numbered options matching the real v2.1.166 AUQ format so
// the question loop takes the numeric-keypress path (send "1") rather than
// the cursor-navigation path (send Enter); this exercises the same numbered
// form that submit-tab normalization targets.
func TestAnswerQuestion_NormalQuestionTabSkipsNormalization(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	// Normal question-tab pane: has ✔ Submit in the tab row AND footer signals
	// that normally fire the submit-tab detector, PLUS an active ❯ option cursor.
	// paneLooksLikeAskUserQuestionSubmitTab must return false for this pane
	// because "❯ 1. Always" starts with ❯, triggering the early-return guard.
	normalQPane := strings.Join([]string{
		"←  ☒ Q0  ✔ Submit  →",
		"When should I do X?",
		"❯ 1. Always",
		"  2. Sometimes",
		"Chat about this  Tab to switch questions",
	}, "\n")
	fr.seqResp = map[string][]string{
		"capture-pane": {
			normalQPane, // normalization check — NOT submit-tab (❯ present) → no Left
			normalQPane, // Q0 selectPrePane (numbered) → paneLooksLikeNumberedOptions → send "1"
			// drain check: repeated normalQPane → not pending → return nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@norm-skip")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Always", "Sometimes"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Always"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// No Left: pane has ❯ cursor so normalisation is skipped.
	// Q0: "1" (numeric press for Always = option 0 in numbered form), Right
	// (advance to Submit tab), Enter (submit).
	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantKeys := []string{"1", "Right", "Enter"}
	if !slicesEqual(keys, wantKeys) {
		t.Errorf("keys = %v, want %v (no Left normalisation for normal question-tab pane)", keys, wantKeys)
	}
}

// TestAnswerQuestion_ReviewScreenEntryPane_ErrorsNoKeys covers bd orcha-ymrbiw
// AC 1/9: when AnswerQuestion is entered on the review/confirm screen (the
// pane a retry can land on after a prior partial-form failure), it must
// return an error and send NO keys — in particular no "1" (which is "Submit
// answers" on that screen) and no "Enter". Answering into this screen risks
// submitting an incomplete form.
func TestAnswerQuestion_ReviewScreenEntryPane_ErrorsNoKeys(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	reviewPane := strings.Join([]string{
		"Review your answers",
		"❯ 1. Submit answers",
		"  2. Edit answers",
		"Ready to submit your answers?",
	}, "\n")
	fr.seqResp = map[string][]string{
		"capture-pane": {reviewPane},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@review-entry")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{Question: "Choose colour?", MultiSelect: false, Options: []string{"Red", "Blue"}},
		{Question: "Choose shape?", MultiSelect: false, Options: []string{"Circle", "Square"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Red"}},
		{SelectedOptions: []string{"Circle"}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when entry pane is the review/confirm screen, got nil")
	}
	for _, want := range []string{"question 1", "Choose colour?"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}

	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	if len(keys) != 0 {
		t.Fatalf("keys = %v, want none sent (review/confirm screen must not be driven)", keys)
	}
}

// TestAnswerQuestion_UnidentifiableEntryPane_ErrorsNoKeys covers bd
// orcha-ymrbiw AC 2/3/10: when the entry pane matches no question spec, is
// not the Submit tab and is not the review screen, AnswerQuestion must
// return an error and send NO keys rather than falling through and driving
// answers from an unknown position.
func TestAnswerQuestion_UnidentifiableEntryPane_ErrorsNoKeys(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	unknownPane := "Claude is working on something unrelated"
	fr.seqResp = map[string][]string{
		"capture-pane": {unknownPane},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@unknown-entry")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{Question: "Choose colour?", MultiSelect: false, Options: []string{"Red", "Blue"}},
	}
	answers := []AnswerEntry{{SelectedOptions: []string{"Red"}}}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when entry pane cannot be identified, got nil")
	}
	for _, want := range []string{"question 1", "Choose colour?"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}

	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	if len(keys) != 0 {
		t.Fatalf("keys = %v, want none sent (unidentifiable entry pane must not be driven)", keys)
	}
}

// TestAnswerQuestion_AmbiguousEntryPane_ErrorsNoKeys covers bd orcha-ymrbiw
// AC 3: when two specs both match the entry pane (paneActiveAskUserQuestionIndex
// returns -1 for ambiguity, not just for no-match), AnswerQuestion errors and
// sends no keys, same as the no-match case.
func TestAnswerQuestion_AmbiguousEntryPane_ErrorsNoKeys(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	ambiguousPane := "❯ 1. Yes\n  2. No\nTab to switch questions"
	fr.seqResp = map[string][]string{
		"capture-pane": {ambiguousPane},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@ambiguous-entry")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Yes", "No"}},
		{MultiSelect: false, Options: []string{"Yes", "No"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Yes"}},
		{SelectedOptions: []string{"No"}},
	}

	err = rt.AnswerQuestion(context.Background(), sess.ID, specs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when entry pane is ambiguous between two specs, got nil")
	}

	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	if len(keys) != 0 {
		t.Fatalf("keys = %v, want none sent (ambiguous entry pane must not be driven)", keys)
	}
}

// TestAnswerQuestion_QuestionTabZeroEntryPane_NoLeftPresses covers bd
// orcha-ymrbiw AC 6/13: when the entry pane is positively identified as
// question tab 0 (paneActiveAskUserQuestionIndex returns 0, a match rather
// than a fallthrough), AnswerQuestion sends zero Left presses and drives the
// questions normally.
func TestAnswerQuestion_QuestionTabZeroEntryPane_NoLeftPresses(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	q0ActivePane := strings.Join([]string{
		"Choose colour?",
		"❯ 1. Red",
		"  2. Blue",
		"Tab to switch questions",
	}, "\n")
	fr.seqResp = map[string][]string{
		"capture-pane": {
			q0ActivePane, // normalization check — positively Q0 → zero Left presses
			q0ActivePane, // Q0 selectPrePane (numbered → numeric press)
			// drain check: repeated q0ActivePane → not pending → return nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@q0-entry")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{Question: "Choose colour?", MultiSelect: false, Options: []string{"Red", "Blue"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Red"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantKeys := []string{"1", "Right", "Enter"}
	if !slicesEqual(keys, wantKeys) {
		t.Errorf("keys = %v, want %v (no Left presses when positively identified as Q0)", keys, wantKeys)
	}
}

func TestPaneActiveAskUserQuestionIndex(t *testing.T) {
	t.Parallel()

	specs := []QuestionSpec{
		{Question: "Choose colour?", Options: []string{"Red", "Blue"}},
		{Question: "Choose shape?", Options: []string{"Circle", "Square"}},
	}
	q1Pane := "Choose shape?\n❯ 1. Circle\n  2. Square\nTab to switch questions"
	if got := paneActiveAskUserQuestionIndex(q1Pane, specs); got != 1 {
		t.Fatalf("paneActiveAskUserQuestionIndex(q1Pane) = %d, want 1", got)
	}

	ambiguousSpecs := []QuestionSpec{
		{Options: []string{"Yes", "No"}},
		{Options: []string{"Yes", "No"}},
	}
	ambiguousPane := "❯ 1. Yes\n  2. No\nTab to switch questions"
	if got := paneActiveAskUserQuestionIndex(ambiguousPane, ambiguousSpecs); got != -1 {
		t.Fatalf("paneActiveAskUserQuestionIndex(ambiguousPane) = %d, want -1", got)
	}
}

// TestDetectPendingAskUserQuestion covers AC item 4: the method returns
// (false, nil) when the session has no tmux window and when the window is not
// found by tmux — not an error in either case. Also verifies that an idle
// pane (no AUQ form visible) returns (false, nil).
func TestDetectPendingAskUserQuestion(t *testing.T) {
	t.Parallel()

	t.Run("no_tmux_window", func(t *testing.T) {
		t.Parallel()
		store := openTestStoreRT(t)
		fr := newFakeRunner(nil)
		rt := makeRuntimeWithFake(t, store, fr)

		// Create session with no TmuxWindow (empty string).
		sess, err := store.Create(context.Background(), "claude", false, "test", "")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		got, err := rt.DetectPendingAskUserQuestion(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("DetectPendingAskUserQuestion() error = %v, want nil", err)
		}
		if got {
			t.Error("DetectPendingAskUserQuestion() = true for session with no TmuxWindow, want false")
		}
		// Must not have issued any capture-pane call.
		if calls := fr.calledWith("capture-pane"); len(calls) != 0 {
			t.Errorf("capture-pane called %d times, want 0 (no tmux window)", len(calls))
		}
	})

	t.Run("window_not_found", func(t *testing.T) {
		t.Parallel()
		store := openTestStoreRT(t)
		fr := newFakeRunner(nil)
		fr.errResp = map[string]error{
			"capture-pane": fmt.Errorf("%w: @win-gone", tmux.ErrWindowNotFound),
		}
		rt := makeRuntimeWithFake(t, store, fr)

		sess, err := store.Create(context.Background(), "claude", false, "test", "@win-gone")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		got, err := rt.DetectPendingAskUserQuestion(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("DetectPendingAskUserQuestion() error = %v, want nil (ErrWindowNotFound must be swallowed)", err)
		}
		if got {
			t.Error("DetectPendingAskUserQuestion() = true when window not found, want false")
		}
	})

	t.Run("submit_tab_detected", func(t *testing.T) {
		t.Parallel()
		store := openTestStoreRT(t)
		submitTabPane := strings.Join([]string{
			"←  ☐ Q0  ✔ Submit  →",
			"Pick one?   1. A   2. B  Chat about this  Tab to switch questions",
		}, "\n")
		fr := newFakeRunner(map[string]string{"capture-pane": submitTabPane})
		rt := makeRuntimeWithFake(t, store, fr)

		sess, err := store.Create(context.Background(), "claude", false, "test", "@submit-detect")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		got, err := rt.DetectPendingAskUserQuestion(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("DetectPendingAskUserQuestion() error = %v, want nil", err)
		}
		if !got {
			t.Error("DetectPendingAskUserQuestion() = false for submit-tab pane, want true")
		}
	})

	t.Run("not_pending", func(t *testing.T) {
		t.Parallel()
		store := openTestStoreRT(t)
		// Idle bypass-mode pane: no AUQ form, no permission dialog.
		idlePane := "  ⏵⏵ bypass permissions on   ~  claude ✓  "
		fr := newFakeRunner(map[string]string{"capture-pane": idlePane})
		rt := makeRuntimeWithFake(t, store, fr)

		sess, err := store.Create(context.Background(), "claude", false, "test", "@idle-detect")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		got, err := rt.DetectPendingAskUserQuestion(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("DetectPendingAskUserQuestion() error = %v, want nil", err)
		}
		if got {
			t.Error("DetectPendingAskUserQuestion() = true for idle pane, want false")
		}
	})
}

// TestPaneIsPreviewNotesLayout verifies that the preview/notes layout detector
// fires on panes containing the "n to add notes" footer affordance and stays
// quiet for plain numbered forms that omit it.
func TestPaneIsPreviewNotesLayout(t *testing.T) {
	t.Parallel()

	// Positive: active question-tab pane in preview/notes layout.
	previewQ := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ✔ Submit  →",
		"Which approach?",
		"❯ 1. Backend fix + visible UI",
		"   error",
		"  2. Simple approach",
		"Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel",
	}, "\n")
	if !paneIsPreviewNotesLayout(previewQ) {
		t.Error("paneIsPreviewNotesLayout() = false for preview/notes question pane, want true")
	}

	// Positive: pane with "Notes:" heading (alternate layout signal).
	notesHeading := "1. Option A\nNotes:\nsome note text"
	if !paneIsPreviewNotesLayout(notesHeading) {
		t.Error("paneIsPreviewNotesLayout() = false for pane with Notes: heading, want true")
	}

	// Negative: plain numbered single-select form (no notes affordance).
	plainNumbered := strings.Join([]string{
		"←  ☐ Q0  ✔ Submit  →",
		"Pick one?",
		"❯ 1. Alpha",
		"  2. Beta",
		"Enter to select · Tab to switch questions · Esc to cancel",
	}, "\n")
	if paneIsPreviewNotesLayout(plainNumbered) {
		t.Error("paneIsPreviewNotesLayout() = true for plain numbered form, want false")
	}

	// Negative: idle pane.
	if paneIsPreviewNotesLayout("  ⏵⏵ bypass permissions on   ~  claude ✓  ") {
		t.Error("paneIsPreviewNotesLayout() = true for idle pane, want false")
	}
}

// TestPaneMatchesQuestionContent_PreviewNotesLayout verifies both fix axes for
// the preview/notes layout:
//   - Defect 1: when Question + Options are both set, option-label wrapping is
//     ignored; only the question text is used as the active-tab signal.
//   - The adjacent-same-options guard still holds: two specs sharing an identical
//     option set are disambiguated by their distinct question texts.
func TestPaneMatchesQuestionContent_PreviewNotesLayout(t *testing.T) {
	t.Parallel()

	// Simulated ~80-col pane: Q1 is active, option labels soft-wrap and the full
	// label text ("Backend fix + visible UI error") is NOT a contiguous substring.
	// "n to add notes" in the footer flags this as preview/notes layout.
	q1ActivePane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
		"Which fix approach?",
		"❯ 1. Backend fix + visible UI",
		"   error",
		"  2. Simple approach",
		"Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel",
	}, "\n")

	specQ0 := QuestionSpec{
		Question: "Which scope?",
		Options:  []string{"Backend fix + visible UI error", "Simple approach"},
	}
	specQ1 := QuestionSpec{
		Question: "Which fix approach?",
		Options:  []string{"Backend fix + visible UI error", "Simple approach"},
	}

	// Q1 pane: specQ1 matches (question text present), specQ0 does not (different question text).
	if !paneMatchesQuestionContent(q1ActivePane, specQ1) {
		t.Error("paneMatchesQuestionContent(q1ActivePane, specQ1) = false, want true (question text matches despite label wrap)")
	}
	if paneMatchesQuestionContent(q1ActivePane, specQ0) {
		t.Error("paneMatchesQuestionContent(q1ActivePane, specQ0) = true, want false (adjacent-same-options guard: specQ0.Question not in pane)")
	}

	// Plain numbered pane (no "n to add notes"): both Options and Question are
	// required; full label text must be a contiguous substring.
	plainQ0Pane := strings.Join([]string{
		"Which scope?",
		"❯ 1. Alpha",
		"  2. Beta",
		"Enter to select · Tab to switch questions",
	}, "\n")
	specPlain := QuestionSpec{
		Question: "Which scope?",
		Options:  []string{"Alpha", "Beta"},
	}
	if !paneMatchesQuestionContent(plainQ0Pane, specPlain) {
		t.Error("paneMatchesQuestionContent(plainQ0Pane, specPlain) = false for plain numbered pane, want true")
	}

	// Absent option in preview/notes layout: question text not present → false.
	absentSpecInPreview := QuestionSpec{
		Question: "Unrelated question?",
		Options:  []string{"Backend fix + visible UI error", "Simple approach"},
	}
	if paneMatchesQuestionContent(q1ActivePane, absentSpecInPreview) {
		t.Error("paneMatchesQuestionContent(q1ActivePane, absentSpec) = true, want false (question text absent)")
	}
}

// TestAnswerQuestion_PreviewNotesLayout_ThreeQ is the end-to-end regression
// test for both defects in the preview/notes layout:
//   - Defect 1: after selecting Q0 the driver correctly recognises Q1 as the
//     active question even though Q1 option labels wrap and interleave with the
//     preview column (paneMatchesQuestionContent uses question text, not options).
//   - Defect 2: the selector sends Down+Enter (cursor-navigation) rather than a
//     numeric keypress for every question, even though paneLooksLikeNumberedOptions
//     is true for these panes.
//
// Fixture panes carry "n to add notes" in the footer to trigger both fixes.
func TestAnswerQuestion_PreviewNotesLayout_ThreeQ(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	// Preview/notes footer signal shared across all fixture panes.
	const previewFooter = "Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel"

	// Q0 active pane: numeric options visible but preview/notes layout.
	q0Pane := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ☐ Q2  ✔ Submit  →",
		"Which scope?",
		"❯ 1. Backend fix + visible UI",
		"   error",
		"  2. Simple approach",
		previewFooter,
	}, "\n")

	// Q1 active pane returned after Q0 is answered (auto-advance via Enter).
	q1Pane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ☐ Q2  ✔ Submit  →",
		"Which method?",
		"❯ 1. Cursor nav always",
		"   (recommended)",
		"  2. Numeric shortcut",
		previewFooter,
	}, "\n")

	// Q2 active pane returned after Q1 is answered.
	q2Pane := strings.Join([]string{
		"←  ☒ Q0  ☒ Q1  ☐ Q2  ✔ Submit  →",
		"Which priority?",
		"❯ 1. P0",
		"  2. P1",
		previewFooter,
	}, "\n")

	// Q0 pane with cursor moved to option 2 (after Down), returned by waitForCursorOnOption.
	q0PaneCursor2 := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ☐ Q2  ✔ Submit  →",
		"Which scope?",
		"  1. Backend fix + visible UI",
		"   error",
		"❯ 2. Simple approach",
		previewFooter,
	}, "\n")

	// Capture sequence. waitForCursorOnOption now runs unconditionally before
	// every cursor-nav Enter on a description/preview layout — including when
	// oIdx == 0 and no Down was needed to get there (orcha-x1i57 review round 1
	// fix: the wait used to live inside the `for qCursor < oIdx` loop, so it
	// never ran when the loop body never executed).
	//   [0] normalization: not submit-tab → no Left
	//   [1] Q0 selectPrePane: preview/notes → selectFromNumberedForm=false
	//   [2] waitForCursorOnOption (Q0 Down to opt 2): cursor ❯ on option 2 → accepted immediately
	//   [3] Q0 advance-wait poll: Q1 pane appears (question text + "n to add notes") → accepted
	//   [4] Q1 selectPrePane: preview/notes → selectFromNumberedForm=false
	//   [5] waitForCursorOnOption (Q1, oIdx=0, no Down needed): q1Pane cursor already on option 1 → accepted immediately
	//   [6] Q1 advance-wait poll: Q2 pane appears → accepted
	//   [7] Q2 selectPrePane (last Q): preview/notes → selectFromNumberedForm=false
	//   [8] waitForCursorOnOption (Q2, oIdx=0, no Down needed): q2Pane cursor already on option 1 → accepted immediately
	//   (pre-Right check: repeated q2Pane → not pending → fall through)
	//   (drain check: repeated q2Pane → not pending → return nil)
	fr.seqResp = map[string][]string{
		"capture-pane": {
			q0Pane,        // normalization check
			q0Pane,        // Q0 selectPrePane
			q0PaneCursor2, // waitForCursorOnOption: cursor on option 2 → accepted
			q1Pane,        // Q0 advance-wait poll → Q1 question text + preview/notes → accepted
			q1Pane,        // Q1 selectPrePane
			q1Pane,        // waitForCursorOnOption (Q1 oIdx=0): cursor already on option 1 → accepted
			q2Pane,        // Q1 advance-wait poll → Q2 question text + preview/notes → accepted
			q2Pane,        // Q2 selectPrePane (last Q)
			q2Pane,        // waitForCursorOnOption (Q2 oIdx=0): cursor already on option 1 → accepted
			// pre-Right check + drain: repeated q2Pane → not pending → return nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@preview-3q")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{Question: "Which scope?", Options: []string{"Backend fix + visible UI error", "Simple approach"}},
		{Question: "Which method?", Options: []string{"Cursor nav always", "Numeric shortcut"}},
		{Question: "Which priority?", Options: []string{"P0", "P1"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Simple approach"}},   // oIdx=1 → needs one Down
		{SelectedOptions: []string{"Cursor nav always"}}, // oIdx=0 → no Down, just Enter
		{SelectedOptions: []string{"P0"}},                // oIdx=0 → no Down, just Enter
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion preview/notes 3Q: %v", err)
	}

	// Q0: Down (to Simple approach, oIdx=1), Enter (select; auto-advances in preview/notes layout).
	// Q1: Enter (Cursor nav always, oIdx=0; auto-advances).
	// Q2: Enter (P0, oIdx=0), Right (advance to Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Down", "Enter", "Enter", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_PlainNumbered_StillUsesNumericKey verifies that the
// preview/notes fix does not regress plain numbered single-select forms: the
// driver must still send a numeric keypress (not Down+Enter) when the pane has
// "1. " prefixed options but NO "n to add notes" footer.
func TestAnswerQuestion_PlainNumbered_StillUsesNumericKey(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	plainPane := strings.Join([]string{
		"←  ☐ Q0  ✔ Submit  →",
		"Choose one?",
		"❯ 1. Alpha",
		"  2. Beta",
		"Enter to select · Tab to switch questions · Esc to cancel",
	}, "\n")
	fr.seqResp = map[string][]string{
		"capture-pane": {
			plainPane, // normalization check — not submit-tab (❯ present)
			plainPane, // Q0 selectPrePane: no "n to add notes" → selectFromNumberedForm=true
			// drain: repeated plainPane → not pending → nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@plain-num")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{{MultiSelect: false, Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Alpha"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion plain numbered: %v", err)
	}

	// Q0: "1" (numeric keypress for Alpha = oIdx 0), Right (Submit tab), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"1", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v (plain numbered form must use numeric key, not cursor-nav)", got, want)
	}
}

// TestPaneIsDescriptionLayout verifies that the description layout detector
// fires on panes with [ ] checkboxes in numbered options but no "n to add notes",
// and stays quiet for preview/notes and plain numbered forms.
func TestPaneIsDescriptionLayout(t *testing.T) {
	t.Parallel()

	const descFooter = "Enter to select · Tab/Arrow keys to navigate · Esc to cancel"

	// Positive: description layout — numbered options with [ ] checkboxes, no preview/notes footer.
	descPane := strings.Join([]string{
		"←  ☐ Access policy  ☐ Planets  ✔ Submit  →",
		"Which access policy?",
		"❯ 1. [ ] Read only",
		"   Allow read access without",
		"   modification rights",
		"  2. [ ] Read and write",
		"   Allow full access",
		descFooter,
	}, "\n")
	if !paneIsDescriptionLayout(descPane) {
		t.Error("paneIsDescriptionLayout() = false for description layout pane, want true")
	}

	// Negative: preview/notes layout (has "n to add notes").
	previewPane := strings.Join([]string{
		"←  ☐ Q0  ✔ Submit  →",
		"Which approach?",
		"❯ 1. Backend fix + visible UI",
		"   error",
		"Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel",
	}, "\n")
	if paneIsDescriptionLayout(previewPane) {
		t.Error("paneIsDescriptionLayout() = true for preview/notes pane, want false")
	}

	// Negative: plain numbered form (no [ ] checkboxes).
	plainPane := strings.Join([]string{
		"←  ☐ Q0  ✔ Submit  →",
		"Pick one?",
		"❯ 1. Alpha",
		"  2. Beta",
		"Enter to select · Tab to switch questions · Esc to cancel",
	}, "\n")
	if paneIsDescriptionLayout(plainPane) {
		t.Error("paneIsDescriptionLayout() = true for plain numbered form, want false")
	}
}

// TestPaneMatchesQuestionContent_DescriptionLayout verifies that
// paneMatchesQuestionContent and paneActiveAskUserQuestionIndex correctly identify
// the active question in the description layout even when option labels soft-wrap
// across rows (making them non-contiguous substrings). The adjacent-same-options
// guard must still hold.
func TestPaneMatchesQuestionContent_DescriptionLayout(t *testing.T) {
	t.Parallel()

	const descFooter = "Enter to select · Tab/Arrow keys to navigate · Esc to cancel"

	// Q1 active pane: description layout with long option labels that soft-wrap.
	// Labels "Read only long policy label here" and "Read and write long policy
	// label here" wrap past the ~80-col boundary, so the full text is NOT a
	// contiguous substring of the pane.
	q1ActivePane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
		"Which access policy?",
		"❯ 1. [ ] Read only long policy",
		"   label here",
		"   Allow read access",
		"  2. [ ] Read and write long",
		"   policy label here",
		"   Allow full access",
		descFooter,
	}, "\n")

	// Two specs sharing the same options (adjacent-same-options guard test).
	specQ0 := QuestionSpec{
		Question: "Which scope?",
		Options:  []string{"Read only long policy label here", "Read and write long policy label here"},
	}
	specQ1 := QuestionSpec{
		Question: "Which access policy?",
		Options:  []string{"Read only long policy label here", "Read and write long policy label here"},
	}

	// Q1 pane: specQ1 matches (question text present despite label wrap).
	if !paneMatchesQuestionContent(q1ActivePane, specQ1) {
		t.Error("paneMatchesQuestionContent(q1ActivePane, specQ1) = false, want true (description layout: question text matches despite label wrap)")
	}
	// Adjacent-same-options guard: specQ0 must NOT match (different question text).
	if paneMatchesQuestionContent(q1ActivePane, specQ0) {
		t.Error("paneMatchesQuestionContent(q1ActivePane, specQ0) = true, want false (adjacent-same-options guard: specQ0.Question not in pane)")
	}
	// Absent question: neither options nor question text → false.
	absentSpec := QuestionSpec{
		Question: "Unrelated question?",
		Options:  []string{"Read only long policy label here", "Read and write long policy label here"},
	}
	if paneMatchesQuestionContent(q1ActivePane, absentSpec) {
		t.Error("paneMatchesQuestionContent(q1ActivePane, absentSpec) = true, want false (question text absent)")
	}

	// paneActiveAskUserQuestionIndex: Q1 pane must resolve to index 1.
	specs := []QuestionSpec{specQ0, specQ1}
	if got := paneActiveAskUserQuestionIndex(q1ActivePane, specs); got != 1 {
		t.Errorf("paneActiveAskUserQuestionIndex(q1ActivePane) = %d, want 1", got)
	}
}

// TestPaneMatchesQuestionContent_OptionsOnlyDescriptionLayout verifies that when
// spec.Options is set but spec.Question is empty (options-only), description-layout
// panes with long soft-wrapped labels are detected correctly by
// paneMatchesQuestionContent and paneActiveAskUserQuestionIndex.
//
// Before the orcha-gv4sr fix, the options-only branch fell through to
// paneContainsNumberedOptions (contiguous match), which failed when labels
// wrapped in a narrow pane. This test would FAIL on the pre-fix code path.
func TestPaneMatchesQuestionContent_OptionsOnlyDescriptionLayout(t *testing.T) {
	t.Parallel()

	const descFooter = "Enter to select · Tab/Arrow keys to navigate · Esc to cancel"
	const plainFooter = "Enter to select · Tab to switch questions · Esc to cancel"

	// Q0 pane: plain numbered form, short labels, no [ ] — not description layout.
	q0Pane := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ✔ Submit  →",
		"❯ 1. Alpha",
		"  2. Beta",
		"  3. Gamma",
		plainFooter,
	}, "\n")

	// Q1 pane: description layout — [ ] checkboxes, long labels that soft-wrap.
	// Labels from the live TestAskUserQuestionMultiQuestionReviewSubmit test.
	q1Pane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
		"❯ 1. [ ] Enable full disk access for all",
		"   users in the organization",
		"   Allow unrestricted disk access",
		"  2. [ ] Enable restricted access for",
		"   administrative users only",
		"   Limit disk access to admin accounts",
		"  3. [ ] Keep current permission",
		"   settings unchanged",
		"   No changes applied",
		descFooter,
	}, "\n")

	specQ0 := QuestionSpec{Options: []string{"Alpha", "Beta", "Gamma"}}
	specQ1 := QuestionSpec{Options: []string{
		"Enable full disk access for all users in the organization",
		"Enable restricted access for administrative users only",
		"Keep current permission settings unchanged",
	}}

	// Q0 plain pane: specQ0 matches (short labels, contiguous match succeeds).
	if !paneMatchesQuestionContent(q0Pane, specQ0) {
		t.Error("paneMatchesQuestionContent(q0Pane, specQ0) = false, want true (plain form, short labels)")
	}
	// Q0 pane must not match specQ1.
	if paneMatchesQuestionContent(q0Pane, specQ1) {
		t.Error("paneMatchesQuestionContent(q0Pane, specQ1) = true, want false (Q1 options not in Q0 pane)")
	}

	// Q1 description pane: specQ1 matches (wrap-tolerant matching, options-only).
	if !paneMatchesQuestionContent(q1Pane, specQ1) {
		t.Error("paneMatchesQuestionContent(q1Pane, specQ1) = false, want true (description layout, wrap-tolerant options-only)")
	}
	// Q1 pane must not match specQ0 (different options).
	if paneMatchesQuestionContent(q1Pane, specQ0) {
		t.Error("paneMatchesQuestionContent(q1Pane, specQ0) = true, want false (Q0 options not in Q1 pane)")
	}

	// paneActiveAskUserQuestionIndex resolves to the correct index for each pane.
	specs := []QuestionSpec{specQ0, specQ1}
	if got := paneActiveAskUserQuestionIndex(q0Pane, specs); got != 0 {
		t.Errorf("paneActiveAskUserQuestionIndex(q0Pane) = %d, want 0", got)
	}
	if got := paneActiveAskUserQuestionIndex(q1Pane, specs); got != 1 {
		t.Errorf("paneActiveAskUserQuestionIndex(q1Pane) = %d, want 1", got)
	}
}

// askUserQuestionGutterRepro is the production repro question text: 300+
// characters, containing an em dash, straight double quotes, and a
// slash-prefixed token, representative of the incident that motivated
// orcha-rar57b (a two-question form where question 2's wrapped text was never
// recognised because a box-drawing gutter glyph was inserted at a wrap
// boundary).
const askUserQuestionGutterRepro = `Why does the AskUserQuestion driver never re-evaluate whether the pane belongs to question 1 once the handler ever resets it to "active" -- so answering in tmux for a long multi-line question spanning several wrapped rows with a slash-prefixed token like /compact and an em dash — never succeeds reliably across different terminal widths and gutter renderings?`

// askUserQuestionGutterReproPane renders askUserQuestionGutterRepro wrapped
// across four lines the way Claude Code's box-drawing gutter renders a long
// question: a leading │ on every continuation line.
var askUserQuestionGutterReproPane = strings.Join([]string{
	"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
	"Why does the AskUserQuestion driver never re-evaluate whether the pane belongs to question 1 once the handler ever resets",
	`│ it to "active" -- so answering in tmux for a long multi-line question spanning`,
	"│ several wrapped rows with a slash-prefixed token like /compact and an em dash —",
	"│ never succeeds reliably across different terminal widths and gutter renderings?",
	"❯ 1. [ ] Yes",
	"   Proceed with the change",
	"  2. [ ] No",
	"   Do not proceed",
	"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
}, "\n")

// TestPaneMatchesQuestionContent_GutterDecoration covers AC items 1, 2, 3, 6
// and 7 for paneMatchesQuestionContent: a long, decorated question (the
// production repro) matches via gutter-stripping; the same question with no
// decoration still matches (no regression on the plain path); a pane showing
// only a truncated leading portion matches via the prefix fallback; and a
// gutter glyph appearing MID-LINE (inside option/preview text, not as the
// leading token of a line) is left alone and must not cause a false match.
func TestPaneMatchesQuestionContent_GutterDecoration(t *testing.T) {
	t.Parallel()

	spec := QuestionSpec{
		Question: askUserQuestionGutterRepro,
		Options:  []string{"Yes", "No"},
	}

	// AC 1: gutter-decorated pane (production repro) matches.
	if !paneMatchesQuestionContent(askUserQuestionGutterReproPane, spec) {
		t.Error("paneMatchesQuestionContent(gutter pane) = false, want true (decoration should be stripped)")
	}

	// AC 2: the same question with no decoration (single unwrapped line) still
	// matches via the plain full-text path — no regression.
	plainPane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
		askUserQuestionGutterRepro,
		"❯ 1. [ ] Yes",
		"  2. [ ] No",
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
	}, "\n")
	if !paneMatchesQuestionContent(plainPane, spec) {
		t.Error("paneMatchesQuestionContent(plain pane) = false, want true (undecorated full text should still match)")
	}

	// AC 3: only a truncated leading portion of the question is rendered (the
	// rest cut off, simulating an unrecognisable decoration deeper in the
	// string). The prefix fallback must still match.
	truncatedPane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
		"Why does the AskUserQuestion driver never re-evaluate whether the pane belon...",
		"❯ 1. [ ] Yes",
		"  2. [ ] No",
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
	}, "\n")
	if !paneMatchesQuestionContent(truncatedPane, spec) {
		t.Error("paneMatchesQuestionContent(truncated pane) = false, want true (prefix fallback should match)")
	}

	// AC 6: options-only and question-only specs are unaffected — this is the
	// existing wrap-tolerant options-only path, unchanged by this card.
	optionsOnlySpec := QuestionSpec{Options: []string{"Yes", "No"}}
	if !paneMatchesQuestionContent(askUserQuestionGutterReproPane, optionsOnlySpec) {
		t.Error("paneMatchesQuestionContent(gutter pane, options-only spec) = false, want true")
	}
	questionOnlySpec := QuestionSpec{Question: askUserQuestionGutterRepro}
	if !paneMatchesQuestionContent(askUserQuestionGutterReproPane, questionOnlySpec) {
		t.Error("paneMatchesQuestionContent(gutter pane, question-only spec) = false, want true")
	}

	// Regression: the prefix fallback must NOT apply to the Question-only
	// branch. With no options to disambiguate, a prefix-only match on a long
	// question could match an unrelated pane that merely shares the opening
	// words. truncatedPane above only satisfies the prefix, not the full
	// normalized text, so a question-only spec must not match it.
	if paneMatchesQuestionContent(truncatedPane, questionOnlySpec) {
		t.Error("paneMatchesQuestionContent(truncated pane, question-only spec) = true, want false (no prefix fallback without options)")
	}

	// AC 7: a gutter glyph appearing MID-LINE — e.g. the right-hand border of a
	// side-by-side preview box, where the SAME line legitimately starts with a
	// leading │ (left border, stripped) and also contains a later │ separating
	// the two columns (kept) — must not be stripped, only the leading one is.
	previewBoxLine := "│ Grid mockup line one        │ List mockup line one"
	normalized := normalizePaneTextForMatch(previewBoxLine)
	if strings.HasPrefix(normalized, "│") {
		t.Errorf("normalizePaneTextForMatch(%q) = %q, leading │ should have been stripped", previewBoxLine, normalized)
	}
	if !strings.Contains(normalized, "│") {
		t.Errorf("normalizePaneTextForMatch(%q) = %q, mid-line │ should NOT have been stripped", previewBoxLine, normalized)
	}

	// A spec whose question text spans what would be a contiguous match ONLY
	// if the mid-line │ were also stripped must not match.
	previewBoxPane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ✔ Submit  →",
		"Which layout should we use?",
		previewBoxLine,
		"Enter to select · n to add notes · Tab to switch questions · Esc to cancel",
	}, "\n")
	corruptionProbeSpec := QuestionSpec{
		Question: "Which layout should we use? Grid mockup line one List mockup line one",
		Options:  []string{"Grid", "List"},
	}
	if paneMatchesQuestionContent(previewBoxPane, corruptionProbeSpec) {
		t.Error("paneMatchesQuestionContent(preview-box pane, corruption-probe spec) = true, want false (mid-line │ must not be stripped)")
	}
}

// TestPaneActiveAskUserQuestionIndex_PrefixDisambiguation covers AC items 4
// and 5 for paneActiveAskUserQuestionIndex: two adjacent questions with
// identical option sets but different question texts are still told apart
// (even when one pane is gutter-decorated), and two questions whose texts
// share a common prefix longer than askUserQuestionMatchPrefixChars are
// reported ambiguous (-1) rather than one being silently picked, when only
// that shared prefix is visible in the pane.
func TestPaneActiveAskUserQuestionIndex_PrefixDisambiguation(t *testing.T) {
	t.Parallel()

	// AC 4: identical option sets, distinct question texts, one pane decorated.
	identicalOptionsSpecs := []QuestionSpec{
		{Question: "Which scope?", Options: []string{"Yes", "No"}},
		{Question: askUserQuestionGutterRepro, Options: []string{"Yes", "No"}},
	}
	if got := paneActiveAskUserQuestionIndex(askUserQuestionGutterReproPane, identicalOptionsSpecs); got != 1 {
		t.Errorf("paneActiveAskUserQuestionIndex(gutter pane) = %d, want 1", got)
	}
	q0Pane := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ✔ Submit  →",
		"Which scope?",
		"❯ 1. [ ] Yes",
		"  2. [ ] No",
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
	}, "\n")
	if got := paneActiveAskUserQuestionIndex(q0Pane, identicalOptionsSpecs); got != 0 {
		t.Errorf("paneActiveAskUserQuestionIndex(q0Pane) = %d, want 0", got)
	}

	// AC 5: two questions sharing a common prefix LONGER than
	// askUserQuestionMatchPrefixChars, where the pane renders only that shared
	// prefix (both full-text matches fail, and both prefix matches succeed
	// against the same pane text) must resolve as ambiguous (-1).
	sharedPrefix := "Which of the following long-form configuration options should be applied to the deployment pipeline"
	if len([]rune(sharedPrefix)) <= askUserQuestionMatchPrefixChars {
		t.Fatalf("sharedPrefix is %d runes, want > askUserQuestionMatchPrefixChars (%d)", len([]rune(sharedPrefix)), askUserQuestionMatchPrefixChars)
	}
	ambiguousSpecs := []QuestionSpec{
		{Question: sharedPrefix + " before the staging rollout begins?", Options: []string{"Yes", "No"}},
		{Question: sharedPrefix + " after the staging rollout completes?", Options: []string{"Yes", "No"}},
	}
	sharedPrefixOnlyPane := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ✔ Submit  →",
		sharedPrefix + " ...",
		"❯ 1. [ ] Yes",
		"  2. [ ] No",
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
	}, "\n")
	if got := paneActiveAskUserQuestionIndex(sharedPrefixOnlyPane, ambiguousSpecs); got != -1 {
		t.Errorf("paneActiveAskUserQuestionIndex(sharedPrefixOnlyPane) = %d, want -1 (ambiguous)", got)
	}
}

// topClippedRelayQuestion mirrors the reported incident (orcha-fjfhko): a
// ~460-character AskUserQuestion question whose rendered form exceeded an
// 80x24 pane, so Claude Code clipped the tab header and roughly the first
// half of the question text off the top of the pane. The full text and its
// leading askUserQuestionMatchPrefixChars prefix are both absent from the
// capture; only the question's tail and the numbered options remain visible.
const topClippedRelayQuestion = "That line isn't benign noise — it marks a permanently stuck relay entry. The mirror file has 0 bytes but the sender is at offset ~1.99 MB, and the entry is retried ~1x/s forever until the operator intervenes manually through the relay console. The retry loop has been running for six hours, the relay log shows no progress, and the receiving side has meanwhile moved on to newer segments that can no longer be applied. How should the stuck relay be handled?"

// topClippedRelaySpecs is the submitted two-question form for the incident.
var topClippedRelaySpecs = []QuestionSpec{
	{Question: topClippedRelayQuestion, Options: []string{"Restart the relay daemon now", "Leave the relay stuck"}},
	{Question: "Which follow-up should be scheduled?", Options: []string{"Postmortem review", "Nothing further"}},
}

// topClippedRelayPane renders the live 80x24 capture from the incident: the
// first visible row starts mid-question (everything above it — tab header
// included — is gone), every visible question row carries the U+2502 gutter
// glyph Claude renders on wrapped rows, and the numbered option rows plus the
// AUQ footer are intact.
var topClippedRelayPane = strings.Join([]string{
	"│ retried ~1x/s forever until the operator intervenes manually through the relay",
	"│ console. The retry loop has been running for six hours, the relay log shows no",
	"│ progress, and the receiving side has meanwhile moved on to newer segments that",
	"│ can no longer be applied. How should the stuck relay be handled?",
	"❯ 1. [ ] Restart the relay daemon now",
	"   Immediate reconnect with a fresh mirror offset",
	"  2. [ ] Leave the relay stuck",
	"   Wait for the operator to intervene",
	"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
}, "\n")

// TestPaneActiveAskUserQuestionIndex_TopClippedQuestionPane covers orcha-fjfhko
// AC 1/8: a pane whose opening question rows (and tab header) were clipped off
// the top because the rendered AUQ form exceeded the pane height must resolve
// to the matching spec through the weak tier — question suffix + option
// labels — where the strong tier (full text or leading prefix) finds nothing.
func TestPaneActiveAskUserQuestionIndex_TopClippedQuestionPane(t *testing.T) {
	t.Parallel()

	// The fixture must be long enough that its leading prefix and trailing
	// suffix are disjoint (the report used ~491 chars), and genuinely clipped:
	// neither the full question text nor its first
	// askUserQuestionMatchPrefixChars normalized characters may appear in the
	// pane, while the last askUserQuestionMatchSuffixChars characters must.
	if got := len([]rune(topClippedRelayQuestion)); got <= askUserQuestionMatchPrefixChars+askUserQuestionMatchSuffixChars {
		t.Fatalf("topClippedRelayQuestion is %d runes, want > %d so prefix and suffix are disjoint", got, askUserQuestionMatchPrefixChars+askUserQuestionMatchSuffixChars)
	}
	normPane := normalizePaneTextForMatch(topClippedRelayPane)
	normQuestion := strings.Join(strings.Fields(topClippedRelayQuestion), " ")
	if strings.Contains(normPane, normQuestion) {
		t.Fatal("fixture broken: full question text present in pane, want it clipped away")
	}
	prefix := []rune(normQuestion)[:askUserQuestionMatchPrefixChars]
	if strings.Contains(normPane, string(prefix)) {
		t.Fatal("fixture broken: leading prefix present in pane, want it clipped away")
	}

	spec := topClippedRelaySpecs[0]

	// Pre-fix behavior: the strong tier alone cannot resolve the clipped pane.
	if paneMatchesQuestionContent(topClippedRelayPane, spec) {
		t.Error("paneMatchesQuestionContent(topClippedRelayPane, spec) = true, want false (strong tier: text fully/partially clipped)")
	}

	// The pane weakly matches spec 0 and nothing else.
	if got := paneQuestionMatchStrength(topClippedRelayPane, spec); got != paneQuestionWeakMatch {
		t.Errorf("paneQuestionMatchStrength(topClippedRelayPane, spec0) = %v, want paneQuestionWeakMatch", got)
	}
	if got := paneQuestionMatchStrength(topClippedRelayPane, topClippedRelaySpecs[1]); got != paneQuestionNoMatch {
		t.Errorf("paneQuestionMatchStrength(topClippedRelayPane, spec1) = %v, want paneQuestionNoMatch", got)
	}

	// AC 8: the clipped pane resolves to the matching spec's index.
	if got := paneActiveAskUserQuestionIndex(topClippedRelayPane, topClippedRelaySpecs); got != 0 {
		t.Errorf("paneActiveAskUserQuestionIndex(topClippedRelayPane) = %d, want 0 (weak tier: suffix + option labels)", got)
	}
}

// topClippedAmbiguousSpecs is a pair of questions that are indistinguishable
// from a top-clipped pane: their openings differ but were clipped away, and
// both share the same visible trailing sentence and the same option labels.
var topClippedAmbiguousSpecs = []QuestionSpec{
	{
		Question: "Relay mirror stuck at zero bytes while the sender advanced past the mirror offset and the entry is retried every second forever until an operator intervenes manually through the relay console.",
		Options:  []string{"Restart the relay daemon", "Escalate to the on-call engineer"},
	},
	{
		Question: "Relay mirror stalled because the consumer crashed mid-transfer before the offset was reset and the entry is retried every second forever until an operator intervenes manually through the relay console.",
		Options:  []string{"Restart the relay daemon", "Escalate to the on-call engineer"},
	},
}

// topClippedAmbiguousPane shows only the shared trailing sentence and the
// shared numbered option labels — the two submitted questions cannot be told
// apart from what is visible.
var topClippedAmbiguousPane = strings.Join([]string{
	"│ retried every second forever until an operator intervenes manually through the relay console.",
	"❯ 1. [ ] Restart the relay daemon",
	"  2. [ ] Escalate to the on-call engineer",
	"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
}, "\n")

// TestAnswerQuestion_AmbiguousTopClippedPane_ErrorsNoKeys covers orcha-fjfhko
// AC 3/10: when two submitted specs share the visible question suffix AND the
// option labels, the weak tier matches both, resolution is ambiguous (-1),
// AnswerQuestion errors at focus normalization — before sending ANY keys —
// and the error says the pane matched more than one question. Fail-closed
// behavior is preserved even where the weak tier could have guessed.
func TestAnswerQuestion_AmbiguousTopClippedPane_ErrorsNoKeys(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {topClippedAmbiguousPane},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@clipped-ambiguous")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	idx, ambiguous := paneActiveAskUserQuestionIndexResult(topClippedAmbiguousPane, topClippedAmbiguousSpecs)
	if idx != -1 || !ambiguous {
		t.Fatalf("paneActiveAskUserQuestionIndexResult = (%d, %v), want (-1, true)", idx, ambiguous)
	}

	answers := []AnswerEntry{
		{SelectedOptions: []string{"Restart the relay daemon"}},
		{SelectedOptions: []string{"Escalate to the on-call engineer"}},
	}
	err = rt.AnswerQuestion(context.Background(), sess.ID, topClippedAmbiguousSpecs, answers)
	if err == nil {
		t.Fatal("AnswerQuestion: want error when the clipped pane is ambiguous between two specs, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"pane matched more than one question", "question 1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}

	if keys := collectSendKeysCalls(fr.calledWith("send-keys")); len(keys) != 0 {
		t.Fatalf("keys = %v, want none sent (ambiguous pane must fail closed)", keys)
	}
}

// TestPaneQuestionMatchStrength_WeakTierGuardOnNonFormPane covers orcha-fjfhko
// AC 4/11: the weak tier must not fire on a pane that is not an AskUserQuestion
// form. Prose containing a question's trailing sentence — even together with
// the option labels — resolves nothing when the pane has no numbered option
// rows, so arbitrary transcript/log text can never be mistaken for a form.
func TestPaneQuestionMatchStrength_WeakTierGuardOnNonFormPane(t *testing.T) {
	t.Parallel()

	spec := topClippedAmbiguousSpecs[0]

	// Log output echoing the question's trailing sentence: no numbered rows.
	logPane := "2026-08-31T14:22:45Z WARN relay: the entry is retried every second forever until an operator intervenes manually through the relay console. (relay.go:214)"
	if got := paneQuestionMatchStrength(logPane, spec); got != paneQuestionNoMatch {
		t.Errorf("paneQuestionMatchStrength(logPane, spec) = %v, want paneQuestionNoMatch (no numbered option rows)", got)
	}
	if got := paneActiveAskUserQuestionIndex(logPane, []QuestionSpec{spec}); got != -1 {
		t.Errorf("paneActiveAskUserQuestionIndex(logPane) = %d, want -1 (non-form pane)", got)
	}

	// Chat text containing BOTH the trailing sentence and the option labels,
	// still without a numbered form: the guard must hold.
	chatPane := "operator: how do we proceed — Restart the relay daemon, or Escalate to the on-call engineer? and the entry is retried every second forever until an operator intervenes manually through the relay console."
	if got := paneQuestionMatchStrength(chatPane, spec); got != paneQuestionNoMatch {
		t.Errorf("paneQuestionMatchStrength(chatPane, spec) = %v, want paneQuestionNoMatch (no numbered option rows)", got)
	}
	if got := paneActiveAskUserQuestionIndex(chatPane, topClippedAmbiguousSpecs); got != -1 {
		t.Errorf("paneActiveAskUserQuestionIndex(chatPane) = %d, want -1 (non-form pane)", got)
	}
}

// TestAnswerQuestion_TopClippedEntryPaneDrivesTwoQuestionForm covers
// orcha-fjfhko AC 2/9: AnswerQuestion entered on the top-clipped pane from the
// reported incident drives the full two-question form to completion — focus
// normalization resolves Q0 through the weak tier (zero Left presses), Q0 is
// selected, the transition to Q1 is confirmed, and Q1 is selected and
// submitted — with the exact expected key sequence and no error.
func TestAnswerQuestion_TopClippedEntryPaneDrivesTwoQuestionForm(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	q1Pane := strings.Join([]string{
		"←  ☐ Relay  ☐ Follow-up  ✔ Submit  →",
		"Which follow-up should be scheduled?",
		"❯ 1. Postmortem review",
		"  2. Nothing further",
		"Tab to switch questions",
	}, "\n")
	fr.seqResp = map[string][]string{
		"capture-pane": {
			topClippedRelayPane, // normalization: weak-matches Q0 → activeIdx 0, no Left
			topClippedRelayPane, // Q0 selectPrePane (description layout)
			topClippedRelayPane, // waitForCursorOnOption: ❯ on option 1
			q1Pane,              // waitForNextQuestionContent: Q1 auto-advanced (strong match)
			q1Pane,              // Q1 selectPrePane (numbered form)
			testFinalSubmitTabPane,
			testAskUserQuestionIdlePane, // drain: form gone → done
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@clipped-entry")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	answers := []AnswerEntry{
		{SelectedOptions: []string{"Restart the relay daemon now"}},
		{SelectedOptions: []string{"Postmortem review"}},
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, topClippedRelaySpecs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0: Enter (description-layout select of option 1 — no Down needed, no
	// Left since the clipped pane weakly resolved to Q0). Q1: "1" (numeric
	// select in the plain numbered form). Submit: Enter.
	keys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantKeys := []string{"Enter", "1", "Enter"}
	if !slicesEqual(keys, wantKeys) {
		t.Errorf("keys = %v, want %v (weak-tier normalization, then per-question selects and submit)", keys, wantKeys)
	}
}

// TestWaitForTabContent_TopClippedTargetConfirmed covers orcha-fjfhko AC 6:
// the same tiered matching applies during question transitions — a transition
// to a next question whose opening rows were clipped off the pane is
// confirmed through the weak tier.
func TestWaitForTabContent_TopClippedTargetConfirmed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": topClippedRelayPane})
	rt := makeRuntimeWithFake(t, store, fr)

	// spec 0 is a placeholder for the question being advanced FROM; the target
	// (index 1) is the top-clipped relay question.
	specs := []QuestionSpec{{Options: []string{"opt1", "opt2"}, Question: "First question?"}, topClippedRelaySpecs[0]}
	sig, err := rt.waitForTabContent(context.Background(), "window", "pre-sig", specs, 1, 0)
	if err != nil {
		t.Fatalf("waitForTabContent: %v", err)
	}
	if sig != tuipending.PaneSignature(topClippedRelayPane) {
		t.Errorf("waitForTabContent sig = %q, want the captured pane's signature", sig)
	}
}

// TestWaitForNextQuestionContent_TopClippedTargetConfirmed mirrors
// TestWaitForTabContent_TopClippedTargetConfirmed for the auto-advance poll.
func TestWaitForNextQuestionContent_TopClippedTargetConfirmed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": topClippedRelayPane})
	rt := makeRuntimeWithFake(t, store, fr)

	specs := []QuestionSpec{{Options: []string{"opt1", "opt2"}, Question: "First question?"}, topClippedRelaySpecs[0]}
	advanced, err := rt.waitForNextQuestionContent(context.Background(), "window", "pre-sig", specs, 1, 0, 2*time.Second)
	if err != nil {
		t.Fatalf("waitForNextQuestionContent: %v", err)
	}
	if !advanced {
		t.Error("waitForNextQuestionContent advanced = false, want true (clipped target confirmed via weak tier)")
	}
}

// TestWaitForTabContent_AmbiguousTargetNotConfirmed covers the fail-closed
// half of orcha-fjfhko AC 6: when the visible pane is ambiguous between two
// specs (shared suffix + shared option labels), no transition is confirmed
// and the poll times out with an error instead of advancing on a guess.
func TestWaitForTabContent_AmbiguousTargetNotConfirmed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": topClippedAmbiguousPane})
	rt := makeRuntimeWithFake(t, store, fr)

	// Ambiguous pair as the whole form: no index ever resolves.
	if got := paneActiveAskUserQuestionIndex(topClippedAmbiguousPane, topClippedAmbiguousSpecs); got != -1 {
		t.Fatalf("paneActiveAskUserQuestionIndex(topClippedAmbiguousPane) = %d, want -1 (ambiguous)", got)
	}
	_, err := rt.waitForTabContent(context.Background(), "window", "pre-sig", topClippedAmbiguousSpecs, 1, 0)
	if err == nil {
		t.Fatal("waitForTabContent: want timeout error when the target pane is ambiguous, got nil")
	}
	if !strings.Contains(err.Error(), "did not appear") {
		t.Errorf("error %q does not contain %q", err.Error(), "did not appear")
	}
}

// TestWaitForNextQuestionContent_AmbiguousTargetNotConfirmed mirrors
// TestWaitForTabContent_AmbiguousTargetNotConfirmed for the auto-advance poll:
// an ambiguous pane is never reported as advanced.
func TestWaitForNextQuestionContent_AmbiguousTargetNotConfirmed(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": topClippedAmbiguousPane})
	rt := makeRuntimeWithFake(t, store, fr)

	advanced, err := rt.waitForNextQuestionContent(context.Background(), "window", "pre-sig", topClippedAmbiguousSpecs, 1, 0, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("waitForNextQuestionContent: %v", err)
	}
	if advanced {
		t.Error("waitForNextQuestionContent advanced = true, want false (ambiguous pane must not confirm a transition)")
	}
}

// TestAnswerQuestion_GutterDecoratedFinalQuestion is the AC 10 end-to-end
// production repro: a two-question single-select description-layout form
// where question 2 (the final question) renders with its long question text
// wrapped inside a box-drawing gutter. Before this card's fix,
// waitForNextQuestionContent could never recognise question 2 as active (the
// gutter glyph defeated the full-text match), so AnswerQuestion returned the
// "question 1 tab did not appear" error with question 2 left unanswered. With
// the fix, both questions are answered and no error is returned.
func TestAnswerQuestion_GutterDecoratedFinalQuestion(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	const descFooter = "Enter to select · Tab/Arrow keys to navigate · Esc to cancel"

	// Q0 active pane: description layout, short question, default option.
	q0Pane := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ✔ Submit  →",
		"Which access policy?",
		"❯ 1. [ ] Read only",
		"   Allow read access",
		"  2. [ ] Read and write",
		"   Allow full access",
		descFooter,
	}, "\n")

	specs := []QuestionSpec{
		{Question: "Which access policy?", Options: []string{"Read only", "Read and write"}},
		// Q1 (final question) is the production repro: a 300+ character question
		// rendered wrapped inside a box-drawing gutter (askUserQuestionGutterReproPane).
		{Question: askUserQuestionGutterRepro, Options: []string{"Yes", "No"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Read only"}},
		{SelectedOptions: []string{"Yes"}},
	}

	// Capture sequence:
	//   [0] normalization: q0Pane is active tab 0 → no Left
	//   [1] Q0 selectPrePane: description layout, cursor already on option 1
	//   [2] waitForCursorOnOption (Q0, targetIdx=1): cursor already on option 1 → accepted
	//   [3] waitForNextQuestionContent poll: gutter-decorated Q1 pane → accepted via
	//       the gutter-stripped/prefix match (this is the fix under test)
	//   [4] Q1 selectPrePane: description layout, cursor already on option 1
	//   [5] waitForCursorOnOption (Q1, targetIdx=1): cursor already on option 1 → accepted
	//   [6] pre-Right check (last Q): still on Q1, not review/submit-tab → Right sent
	//   [7] waitForFinalQuestionAdvance: Submit tab reached
	//   [8] drainAskUserQuestionSubmit: idle pane, not pending → return nil
	fr.seqResp = map[string][]string{
		"capture-pane": {
			q0Pane,
			q0Pane,
			q0Pane,
			askUserQuestionGutterReproPane,
			askUserQuestionGutterReproPane,
			askUserQuestionGutterReproPane,
			askUserQuestionGutterReproPane,
			testFinalSubmitTabPane,
			testAskUserQuestionIdlePane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@gutter-repro")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion gutter-decorated final question: %v", err)
	}

	// Q0: Enter (select, description layout, auto-advances).
	// Q1: Enter (select), Right (advance to Submit), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_DescriptionLayout_ThreeQ is the end-to-end regression test
// for the description layout:
//   - When an intermediate question uses the description layout ([ ] checkboxes,
//     long wrapping labels, no preview box), the driver recognises it as the
//     active question after auto-advance from the prior plain numbered form.
//   - The selector sends Down+Enter (cursor-navigation) rather than a numeric
//     keypress for the description layout question.
//   - The prior plain numbered form and the subsequent plain form are unaffected.
func TestAnswerQuestion_DescriptionLayout_ThreeQ(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	const plainFooter = "Enter to select · Tab to switch questions · Esc to cancel"
	const descFooter = "Enter to select · Tab/Arrow keys to navigate · Esc to cancel"

	// Q0 active pane: plain numbered single-select (no [ ], no notes).
	q0Pane := strings.Join([]string{
		"←  ☐ Q0  ☐ Q1  ☐ Q2  ✔ Submit  →",
		"Which letter?",
		"❯ 1. Alpha",
		"  2. Beta",
		plainFooter,
	}, "\n")

	// Q1 active pane: description layout — [ ] checkboxes, wrapping long labels.
	q1Pane := strings.Join([]string{
		"←  ☒ Q0  ☐ Q1  ☐ Q2  ✔ Submit  →",
		"Which access policy?",
		"❯ 1. [ ] Read only long policy",
		"   label here",
		"   Allow read access",
		"  2. [ ] Read and write long",
		"   policy label here",
		"   Allow full access",
		descFooter,
	}, "\n")

	// Q2 active pane: plain numbered (last question).
	q2Pane := strings.Join([]string{
		"←  ☒ Q0  ☒ Q1  ☐ Q2  ✔ Submit  →",
		"Which priority?",
		"❯ 1. P0",
		"  2. P1",
		plainFooter,
	}, "\n")

	// Capture sequence. waitForCursorOnOption now runs unconditionally before
	// every cursor-nav Enter on a description/preview layout — including when
	// oIdx == 0 and no Down was needed (orcha-x1i57 review round 1 fix). Q1
	// here is answered at oIdx=0 in the description layout, so it now consumes
	// one extra capture-pane call that immediately matches (cursor already on
	// option 1 in q1Pane).
	//   [0] normalization: not submit-tab (❯ present) → no Left
	//   [1] Q0 selectPrePane: plain form → selectFromNumberedForm=true
	//   [2] Q0 advance-wait poll: Q1 pane appears (description layout, question text matches) → accepted
	//   [3] Q1 selectPrePane: description layout → selectFromNumberedForm=false, selectIsDescriptionLayout=true
	//   [4] waitForCursorOnOption (Q1, oIdx=0, no Down needed): q1Pane cursor already on option 1 → accepted immediately
	//   [5] Q1 advance-wait poll: Q2 pane appears → accepted
	//   [6] Q2 selectPrePane: plain form (last Q) → selectFromNumberedForm=true (no wait: numbered form, not description/preview)
	//   (drain: repeated q2Pane → not pending → nil)
	fr.seqResp = map[string][]string{
		"capture-pane": {
			q0Pane, // normalization check
			q0Pane, // Q0 selectPrePane
			q1Pane, // Q0 advance-wait poll → description layout, question text matches → accepted
			q1Pane, // Q1 selectPrePane
			q1Pane, // waitForCursorOnOption (Q1 oIdx=0): cursor already on option 1 → accepted
			q2Pane, // Q1 advance-wait poll → Q2 plain form → accepted
			q2Pane, // Q2 selectPrePane (last Q)
			// drain: empty → return nil
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@desc-3q")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{Question: "Which letter?", Options: []string{"Alpha", "Beta"}},
		{Question: "Which access policy?", Options: []string{"Read only long policy label here", "Read and write long policy label here"}},
		{Question: "Which priority?", Options: []string{"P0", "P1"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Alpha"}},                            // oIdx=0 → numeric "1" (plain form)
		{SelectedOptions: []string{"Read only long policy label here"}}, // oIdx=0 → Enter (description layout, cursor-nav)
		{SelectedOptions: []string{"P1"}},                               // oIdx=1 → numeric "2" (plain form)
	}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion description layout 3Q: %v", err)
	}

	// Q0: "1" (numeric, plain form, auto-advances).
	// Q1: Enter (cursor-nav for description layout, oIdx=0, auto-advances).
	// Q2: "2" (numeric, plain form, last Q), Right (advance to Submit), Enter (submit).
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"1", "Enter", "2", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestAnswerQuestion_MultiSelectDescriptionLayout_FirstOptionWaitsForCursor is
// the focused regression test requested in orcha-0phfy review round 1: the
// cursor-wait fix for multi-select description/preview layouts (orcha-x1i57)
// must fire before EVERY toggle Enter, including the very first selected
// option (oIdx == 0), where the `for qCursor < oIdx` loop body never runs and
// so previously never captured a pane to verify the cursor position.
//
// The initial pane's ❯ cursor sits on option 3 (Earth) — a stale position,
// simulating the async TUI render lagging behind a prior action — even though
// the driver assumes qCursor starts at 0 (option 1, Mercury). Without the
// fix, AnswerQuestion sends Enter immediately after the selectPrePane capture
// and this test's fixture would run dry (the fake runner has no capture-pane
// response describing option 1 as toggled), so the checkbox-checked wait
// would time out against the wrong pane and the test would still show Mercury
// unchecked. With the fix, waitForCursorOnOption polls until the cursor
// glyph reports option 1 before Enter is sent.
func TestAnswerQuestion_MultiSelectDescriptionLayout_FirstOptionWaitsForCursor(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})

	const auqFooter = "Enter to select · Tab/Arrow keys to navigate · Esc to cancel"
	const question = "Which planets should be included?"

	// Cursor stale on option 3 (Earth) — NOT on option 1 (Mercury), the option
	// actually being selected first.
	staleCursorPane := strings.Join([]string{
		"←  ☐ Q0  ✔ Submit  →",
		question,
		"  1. [ ] Mercury",
		"  2. [ ] Venus",
		"❯ 3. [ ] Earth",
		"  4. [ ] Mars",
		auqFooter,
	}, "\n")

	// Cursor has caught up to option 1.
	fixedCursorPane := strings.Join([]string{
		"←  ☐ Q0  ✔ Submit  →",
		question,
		"❯ 1. [ ] Mercury",
		"  2. [ ] Venus",
		"  3. [ ] Earth",
		"  4. [ ] Mars",
		auqFooter,
	}, "\n")

	// Mercury now checked after the (correctly cursor-aligned) toggle Enter.
	mercuryCheckedPane := strings.Join([]string{
		"←  ☒ Q0  ✔ Submit  →",
		question,
		"❯ 1. [x] Mercury",
		"  2. [ ] Venus",
		"  3. [ ] Earth",
		"  4. [ ] Mars",
		auqFooter,
	}, "\n")

	const postSubmitPane = "Task complete. All done.\n"

	// Capture sequence:
	//   [0] normalization: question text matches spec 0, activeIdx=0 → no Left
	//   [1] Q0 selectPrePane (oIdx=0 Mercury): description layout, cursor stale on option 3
	//   [2] waitForCursorOnOption poll 1: still stale on option 3 → not yet matched, poll again
	//   [3] waitForCursorOnOption poll 2: cursor now on option 1 → matched → Enter sent
	//   [4] waitForCheckboxChecked poll 1: Mercury shows [x] → matched
	//   [5] pre-Right check (last Q): not review, not submit-tab → Right sent
	//   [6+] waitForFinalQuestionAdvance polls + drain check: form gone → Enter (submit), drain returns nil
	fr.seqResp = map[string][]string{
		"capture-pane": {
			staleCursorPane,
			staleCursorPane,
			staleCursorPane,
			fixedCursorPane,
			mercuryCheckedPane,
			mercuryCheckedPane,
			postSubmitPane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@multiselect-stale-cursor")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	specs := []QuestionSpec{
		{Question: question, MultiSelect: true, Options: []string{"Mercury", "Venus", "Earth", "Mars"}},
	}
	answers := []AnswerEntry{{SelectedOptions: []string{"Mercury"}}}
	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion multi-select stale-cursor first option: %v", err)
	}

	// No Down presses: Mercury is oIdx=0. Enter toggles it (only after the
	// cursor-wait confirms the cursor actually reached option 1), then Right
	// advances to Submit and Enter submits.
	got := collectSendKeysCalls(fr.calledWith("send-keys"))
	want := []string{"Enter", "Right", "Enter"}
	if !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// Decisive check: count capture-pane calls strictly before the first Enter
	// in the raw, time-ordered call log (fr.calls interleaves every command).
	// With the fix, that Enter is preceded by 4 captures: normalization,
	// selectPrePane, and 2 waitForCursorOnOption polls (stale, then fixed).
	// Without the fix (the bug this test targets), waitForCursorOnOption is
	// never called for oIdx==0, so only 2 captures (normalization,
	// selectPrePane) precede Enter — a count-based assertion the checkbox-only
	// wait cannot satisfy by coincidence, unlike a assertion on final state.
	foundEnter := false
	capturesBeforeFirstEnter := 0
	for _, call := range fr.calls {
		if len(call) == 0 {
			continue
		}
		if call[0] == "capture-pane" {
			capturesBeforeFirstEnter++
			continue
		}
		if call[0] == "send-keys" && call[len(call)-1] == "Enter" {
			foundEnter = true
			break
		}
	}
	if !foundEnter {
		t.Fatalf("no Enter send-keys call found in %v", fr.calls)
	}
	if capturesBeforeFirstEnter < 4 {
		t.Errorf("capture-pane calls before first Enter = %d, want >= 4 (normalization + selectPrePane + 2 waitForCursorOnOption polls); this means waitForCursorOnOption did not run before the first (oIdx=0) toggle Enter", capturesBeforeFirstEnter)
	}
}

func TestDirectorEnv(t *testing.T) {
	t.Parallel()

	if got := directorEnv("", ""); got != nil {
		t.Errorf("directorEnv(\"\", \"\") = %v, want nil", got)
	}

	got := directorEnv("user@example.com", "")
	want := map[string]string{"GIT_AUTHOR_EMAIL": "user@example.com", "BDD_ACTOR": "user@example.com"}
	if !mapsEqual(got, want) {
		t.Errorf("directorEnv(email, \"\") = %v, want %v", got, want)
	}

	got = directorEnv("", "127.0.0.1:8099")
	want = map[string]string{"ORCHA_WEB_ADDR": "127.0.0.1:8099"}
	if !mapsEqual(got, want) {
		t.Errorf("directorEnv(\"\", addr) = %v, want %v", got, want)
	}

	got = directorEnv("user@example.com", "127.0.0.1:8099")
	want = map[string]string{
		"GIT_AUTHOR_EMAIL": "user@example.com",
		"BDD_ACTOR":        "user@example.com",
		"ORCHA_WEB_ADDR":   "127.0.0.1:8099",
	}
	if !mapsEqual(got, want) {
		t.Errorf("directorEnv(email, addr) = %v, want %v", got, want)
	}
}

// TestSpawnClaude_ORCHA_WEB_ADDR_UsesResolvedEphemeralPort is a regression
// test for bdd orcha-b2zipf: a daemon started with a wildcard/ephemeral
// --web-addr (e.g. "127.0.0.1:0") must propagate the *resolved* listener
// address to spawned Director sessions, not the raw unresolved flag value.
// This mirrors the fix in cmd/orcha/main.go, which now binds the web
// listener before constructing directorsess.NewRuntime so the runtime never
// sees a literal ":0" address.
func TestSpawnClaude_ORCHA_WEB_ADDR_UsesResolvedEphemeralPort(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer listener.Close()
	resolvedAddr := listener.Addr().String()
	if strings.HasSuffix(resolvedAddr, ":0") {
		t.Fatalf("resolvedAddr = %q, want a concrete non-zero port", resolvedAddr)
	}

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"list-windows": "@5\t1\texisting\t0\t/tmp\t",
		"new-window":   "@6",
		"send-keys":    "",
	})
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), resolvedAddr, nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.askUserQuestionSubmitDrainTimeout = 50 * time.Millisecond
	rt.askUserQuestionSubmitPollInterval = 2 * time.Millisecond

	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "initial prompt", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("expected new-window call")
	}
	wantFlag := "ORCHA_WEB_ADDR=" + resolvedAddr
	found := false
	for i, arg := range newWinCalls[0] {
		if arg == "-e" && i+1 < len(newWinCalls[0]) && newWinCalls[0][i+1] == wantFlag {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("new-window args %v do not contain -e %q", newWinCalls[0], wantFlag)
	}

	// Confirm the resolved address is actually dialable, unlike a literal
	// "127.0.0.1:0" which fails with "can't assign requested address".
	conn, err := net.Dial("tcp", resolvedAddr)
	if err != nil {
		t.Fatalf("net.Dial(%q): %v", resolvedAddr, err)
	}
	conn.Close()
}

// --- ReconcileAttention tests ---
//
// These exercise the real Runtime.ReconcileAttention end to end — including
// its real hasCompetingAttentionCondition and lastReminderOutcomeFailed
// guards — rather than a stub standing in for the decision. The webapi-level
// tests in internal/webapi/director_test.go cover only that the handlers
// call into ReconcileAttention and fall back correctly; they program a
// stubRuntime and so never exercise these guards themselves.

// registerTestCapture registers a capture_state row for windowID/convKey so
// cs.AppendMessages (which requires a capture row to exist) accepts writes.
func registerTestCapture(t *testing.T, cs *conversation.Store, windowID, convKey string) {
	t.Helper()
	if err := cs.RegisterCapture(context.Background(), windowID, convKey, "/dev/null"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
}

// appendResolvedAskUserQuestion appends a resolved AskUserQuestion
// tool_call/tool_result pair to cs for convKey, leaving no pending question.
func appendResolvedAskUserQuestion(t *testing.T, cs *conversation.Store, convKey, toolCallID string) {
	t.Helper()
	toolCallPayload := fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"AskUserQuestion","input":{}}]}}`, toolCallID)
	toolResultPayload := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":[],"is_error":false}]}}`, toolCallID)
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: toolCallID, PayloadJSON: toolCallPayload, Ts: time.Now()},
		{Role: "tool_result", ToolCallID: toolCallID, PayloadJSON: toolResultPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages resolved AskUserQuestion: %v", err)
	}
}

// appendUnresolvedAskUserQuestion appends an AskUserQuestion tool_call to cs
// for convKey with no matching tool_result, leaving it pending.
func appendUnresolvedAskUserQuestion(t *testing.T, cs *conversation.Store, convKey, toolCallID string) {
	t.Helper()
	toolCallPayload := fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"AskUserQuestion","input":{}}]}}`, toolCallID)
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: toolCallID, PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages unresolved AskUserQuestion: %v", err)
	}
}

// appendUnresolvedExitPlanMode appends an ExitPlanMode tool_call to cs for
// convKey with no matching tool_result, leaving it pending.
func appendUnresolvedExitPlanMode(t *testing.T, cs *conversation.Store, convKey, toolCallID string) {
	t.Helper()
	toolCallPayload := fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"ExitPlanMode","input":{"plan":"do the thing"}}]}}`, toolCallID)
	if err := cs.AppendMessages(context.Background(), convKey, "test-window", "", []conversation.MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: toolCallID, PayloadJSON: toolCallPayload, Ts: time.Now()},
	}, 0); err != nil {
		t.Fatalf("AppendMessages unresolved ExitPlanMode: %v", err)
	}
}

// reconcileAttentionPendingPromptPane is a pane rendering that
// tuipending.DetectClaude recognizes as a live pending permission prompt.
const reconcileAttentionPendingPromptPane = "Do you want to proceed?\n❯ 1. Yes\n  2. No\n\n  ⏵⏵ bypass permissions on"

// reconcileAttentionAUQFormPane is a pane rendering that
// tuipending.DetectAskUserQuestionForm recognizes as a live AskUserQuestion
// numbered-options form.
const reconcileAttentionAUQFormPane = "Pick one\n❯ 1. Option A\n  2. Option B\n─────────────────────\n  ↵ Submit"

// TestReconcileAttention_ClearsWhenStale verifies the stale case underlying
// AC1: a session persisted at "attention" with a resolved AskUserQuestion in
// the conversation store, no tmux window (so no live pane signal), and no
// failed post_approval_reminder record self-heals back to "active".
func TestReconcileAttention_ClearsWhenStale(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFakeAndConv(t, store, fr, cs)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}
	registerTestCapture(t, cs, "test-window", "director:"+sess.ID)
	appendResolvedAskUserQuestion(t, cs, "director:"+sess.ID, "tu_resolved")

	if err := rt.ReconcileAttention(context.Background(), sess.ID); err != nil {
		t.Fatalf("ReconcileAttention: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("status = %q, want %q (stale attention with no live signal must clear)", got.Status, "active")
	}
}

// TestReconcileAttention_PreservesUnresolvedAskUserQuestion verifies AC2 via
// the real hasCompetingAttentionCondition path: an unresolved AskUserQuestion
// in the conversation store must keep the session at "attention".
func TestReconcileAttention_PreservesUnresolvedAskUserQuestion(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFakeAndConv(t, store, fr, cs)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}
	registerTestCapture(t, cs, "test-window", "director:"+sess.ID)
	appendUnresolvedAskUserQuestion(t, cs, "director:"+sess.ID, "tu_pending")

	if err := rt.ReconcileAttention(context.Background(), sess.ID); err != nil {
		t.Fatalf("ReconcileAttention: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("status = %q, want %q (unresolved AskUserQuestion must survive reconcile)", got.Status, "attention")
	}
}

// TestReconcileAttention_PreservesUnresolvedExitPlanMode verifies AC2 via the
// real hasCompetingAttentionCondition path: an unresolved ExitPlanMode in the
// conversation store must keep the session at "attention".
func TestReconcileAttention_PreservesUnresolvedExitPlanMode(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFakeAndConv(t, store, fr, cs)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}
	registerTestCapture(t, cs, "test-window", "director:"+sess.ID)
	appendUnresolvedExitPlanMode(t, cs, "director:"+sess.ID, "tu_plan_pending")

	if err := rt.ReconcileAttention(context.Background(), sess.ID); err != nil {
		t.Fatalf("ReconcileAttention: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("status = %q, want %q (unresolved ExitPlanMode must survive reconcile)", got.Status, "attention")
	}
}

// TestReconcileAttention_PreservesVisibleAskUserQuestionForm verifies AC2 via
// the real hasCompetingAttentionCondition path: an AskUserQuestion form
// currently visible in the tmux pane must keep the session at "attention",
// even with no matching row in the conversation store (a hook failure must
// not make the session look idle).
func TestReconcileAttention_PreservesVisibleAskUserQuestionForm(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": reconcileAttentionAUQFormPane})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	if err := rt.ReconcileAttention(context.Background(), sess.ID); err != nil {
		t.Fatalf("ReconcileAttention: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("status = %q, want %q (visible AskUserQuestion form must survive reconcile)", got.Status, "attention")
	}
}

// TestReconcileAttention_PreservesPendingPrompt verifies AC2 via the real
// hasCompetingAttentionCondition path: a pending permission prompt currently
// visible in the tmux pane must keep the session at "attention".
func TestReconcileAttention_PreservesPendingPrompt(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": reconcileAttentionPendingPromptPane})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "test-window")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}

	if err := rt.ReconcileAttention(context.Background(), sess.ID); err != nil {
		t.Fatalf("ReconcileAttention: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("status = %q, want %q (pending prompt must survive reconcile)", got.Status, "attention")
	}
}

// TestReconcileAttention_PreservesFailedReminderAttention verifies AC3 via
// the real lastReminderOutcomeFailed guard: a session persisted at
// "attention" whose most recent post_approval_reminder record has status
// "failed", with no live pane/conversation condition, must stay at
// "attention" — that attention has no live signal and is deliberately sticky
// so the dashboard resend affordance remains visible.
func TestReconcileAttention_PreservesFailedReminderAttention(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFakeAndConv(t, store, fr, cs)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(context.Background(), sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus attention: %v", err)
	}
	failedPayload, err := json.Marshal(postApprovalReminderPayload{Status: "failed", Attempt: 1, Ts: time.Now().Format(time.RFC3339)})
	if err != nil {
		t.Fatalf("marshal postApprovalReminderPayload: %v", err)
	}
	if _, err := store.AppendMessage(context.Background(), sess.ID, "post_approval_reminder", failedPayload); err != nil {
		t.Fatalf("AppendMessage post_approval_reminder: %v", err)
	}

	if err := rt.ReconcileAttention(context.Background(), sess.ID); err != nil {
		t.Fatalf("ReconcileAttention: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("status = %q, want %q (sticky failed-reminder attention must survive reconcile)", got.Status, "attention")
	}
}

// TestReconcileAttention_NoopWhenNotAttention verifies ReconcileAttention
// leaves a non-"attention" status untouched.
func TestReconcileAttention_NoopWhenNotAttention(t *testing.T) {
	t.Parallel()
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.ReconcileAttention(context.Background(), sess.ID); err != nil {
		t.Fatalf("ReconcileAttention: %v", err)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Status != "active" {
		t.Errorf("status = %q, want %q (reconcile must not touch a non-attention status)", got.Status, "active")
	}
}

// makeRuntimeWithFakeAndConv is makeRuntimeWithFake but with a real
// conversation.Store wired in as convStore, needed to exercise
// hasCompetingAttentionCondition's FindPendingAskUserQuestionID /
// FindPendingExitPlanModeID checks.
func makeRuntimeWithFakeAndConv(t *testing.T, store *Store, fr *fakeRunner, cs *conversation.Store) *Runtime {
	t.Helper()
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.askUserQuestionSubmitPollInterval = 2 * time.Millisecond
	return rt
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// --- SetPlanMode ---

// TestSetPlanMode_EnableFromBypass_SendsBTabUntilPlanMode verifies that
// SetPlanMode(enabled=true) cycles BTab until the "plan mode on" footer
// fragment appears, then persists plan_mode=true.
func TestSetPlanMode_EnableFromBypass_SendsBTabUntilPlanMode(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"bypass permissions on", "no footer yet", "footer shift+tab to cycle  plan mode on"},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "claude", false, "test", "@spm-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SetPlanMode(context.Background(), sess.ID, true); err != nil {
		t.Fatalf("SetPlanMode: %v", err)
	}

	if !slices.Contains(collectSendKeysCalls(fr.calledWith("send-keys")), "BTab") {
		t.Error("expected BTab send-keys call when enabling plan mode, got none")
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.PlanMode {
		t.Error("stored plan_mode = false, want true after SetPlanMode(true)")
	}
}

// TestSetPlanMode_DisableFromPlan_SendsBTabUntilBypass verifies that
// SetPlanMode(enabled=false) cycles BTab until the "bypass permissions on"
// footer fragment appears, then persists plan_mode=false.
func TestSetPlanMode_DisableFromPlan_SendsBTabUntilBypass(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"footer shift+tab to cycle  plan mode on", "no footer yet", "bypass permissions on"},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.bypassPollInterval = time.Hour // avoid a real poller firing during the test

	sess, err := store.Create(context.Background(), "claude", true, "test", "@spm-2")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SetPlanMode(context.Background(), sess.ID, false); err != nil {
		t.Fatalf("SetPlanMode: %v", err)
	}

	if !slices.Contains(collectSendKeysCalls(fr.calledWith("send-keys")), "BTab") {
		t.Error("expected BTab send-keys call when disabling plan mode, got none")
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.PlanMode {
		t.Error("stored plan_mode = true, want false after SetPlanMode(false)")
	}

	rt.cancelBypassPoller(sess.ID)
}

// TestSetPlanMode_AlreadyInTargetMode_NoBTab verifies idempotency in both
// directions: when the pane already shows the target footer fragment, no
// BTab is sent and the call still succeeds.
func TestSetPlanMode_AlreadyInTargetMode_NoBTab(t *testing.T) {
	t.Run("enable_already_plan_mode", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{
			"send-keys":    "",
			"capture-pane": "footer shift+tab to cycle  plan mode on",
		})
		rt := makeRuntimeWithFake(t, store, fr)
		rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

		sess, err := store.Create(context.Background(), "claude", true, "test", "@spm-3")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := rt.SetPlanMode(context.Background(), sess.ID, true); err != nil {
			t.Fatalf("SetPlanMode: %v", err)
		}
		if slices.Contains(collectSendKeysCalls(fr.calledWith("send-keys")), "BTab") {
			t.Error("idempotent enable: unexpected BTab send-keys call")
		}
	})

	t.Run("disable_already_bypass", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{
			"send-keys":    "",
			"capture-pane": "bypass permissions on",
		})
		rt := makeRuntimeWithFake(t, store, fr)
		rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
		rt.bypassPollInterval = time.Hour

		sess, err := store.Create(context.Background(), "claude", false, "test", "@spm-4")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := rt.SetPlanMode(context.Background(), sess.ID, false); err != nil {
			t.Fatalf("SetPlanMode: %v", err)
		}
		if slices.Contains(collectSendKeysCalls(fr.calledWith("send-keys")), "BTab") {
			t.Error("idempotent disable: unexpected BTab send-keys call")
		}
		rt.cancelBypassPoller(sess.ID)
	})
}

// TestSetPlanMode_VerificationFailure_StoreUnchanged verifies that when pane
// verification never confirms the target footer, SetPlanMode returns an
// error and the stored plan_mode is left untouched.
func TestSetPlanMode_VerificationFailure_StoreUnchanged(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "no matching footer here",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "claude", false, "test", "@spm-5")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SetPlanMode(context.Background(), sess.ID, true); err == nil {
		t.Fatal("expected error when plan-mode verification fails, got nil")
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.PlanMode {
		t.Error("stored plan_mode changed to true despite verification failure")
	}
}

// TestSetPlanMode_ClaudePermissionAuto_NoBTab verifies that for agents with
// ClaudePermMode == ClaudePermissionAuto, neither direction sends BTab or
// starts a bypass poller, but the store is still updated.
func TestSetPlanMode_ClaudePermissionAuto_NoBTab(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": "default permissions footer",
	})
	autoAgents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto},
	})
	autoReg, err := agentcfg.NewRegistry(autoAgents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry auto: %v", err)
	}
	tc := tmux.New(tmux.WithRunner(fr.run))
	rt := NewRuntime(store, tc, autoReg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn

	sess, err := store.Create(context.Background(), "claude", false, "test", "@spm-6")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SetPlanMode(context.Background(), sess.ID, true); err != nil {
		t.Fatalf("SetPlanMode(true): %v", err)
	}
	if err := rt.SetPlanMode(context.Background(), sess.ID, false); err != nil {
		t.Fatalf("SetPlanMode(false): %v", err)
	}

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("Auto agent: unexpected BTab send-keys call: %v", call)
			}
		}
	}

	rt.cancelMu.Lock()
	pollerCount := len(rt.cancelFuncs)
	rt.cancelMu.Unlock()
	if pollerCount != 0 {
		t.Errorf("Auto agent: expected no poller started, got %d entries in cancelFuncs", pollerCount)
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.PlanMode {
		t.Error("stored plan_mode = true, want false after the final SetPlanMode(false)")
	}
}

// TestSetPlanMode_ClaudePermissionAuto_PaneBusy_StillSucceeds verifies that
// for ClaudePermissionAuto agents the pane-busy guard is bypassed entirely:
// even with a pane showing an active permission prompt, SetPlanMode sends no
// BTab, returns no error, and still persists the requested mode.
func TestSetPlanMode_ClaudePermissionAuto_PaneBusy_StillSucceeds(t *testing.T) {
	store := openTestStoreRT(t)
	permPane := "Do you want to make this edit to foo.go?\n❯ 1. Yes\n  2. No\n  3. No, and tell Claude what to do differently\n"
	fr := newFakeRunner(map[string]string{
		"send-keys":    "",
		"capture-pane": permPane,
	})
	autoAgents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, ClaudePermMode: agentruntime.ClaudePermissionAuto},
	})
	autoReg, err := agentcfg.NewRegistry(autoAgents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry auto: %v", err)
	}
	tc := tmux.New(tmux.WithRunner(fr.run))
	rt := NewRuntime(store, tc, autoReg, "test-session", t.TempDir(), "", nil)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn

	sess, err := store.Create(context.Background(), "claude", false, "test", "@spm-8")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SetPlanMode(context.Background(), sess.ID, true); err != nil {
		t.Fatalf("SetPlanMode(true) with busy pane on auto agent: %v", err)
	}

	for _, call := range fr.calledWith("send-keys") {
		for _, arg := range call {
			if arg == "BTab" {
				t.Errorf("Auto agent with busy pane: unexpected BTab send-keys call: %v", call)
			}
		}
	}

	got, err := store.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.PlanMode {
		t.Error("stored plan_mode = false, want true: auto agent must persist mode despite busy pane")
	}
}

// TestSetPlanMode_EnableCancelsBypassPoller_DisableStartsPollerAndCancelsDetector
// verifies acceptance criterion 8: enabling plan mode cancels the
// bypass-restore poller before any BTab is sent, and disabling plan mode
// cancels the TUI approval detector and starts the bypass-restore poller.
func TestSetPlanMode_EnableCancelsBypassPoller_DisableStartsPollerAndCancelsDetector(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"bypass permissions on", "no footer yet", "footer shift+tab to cycle  plan mode on",
		},
	}
	cs := openTestConvStore(t)
	tc := tmux.New(tmux.WithRunner(fr.run))
	reg := makeRegistry(t)
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", cs)
	rt.verifyClaudeSessionUserTurnFn = alwaysVerifiedFn
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.bypassPollInterval = time.Hour

	sess, err := store.Create(context.Background(), "claude", false, "test", "@spm-7")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Simulate a pre-existing bypass poller for this session.
	rt.startBypassPoller(sess.ID, sess.TmuxWindow)

	if err := rt.SetPlanMode(context.Background(), sess.ID, true); err != nil {
		t.Fatalf("SetPlanMode(true): %v", err)
	}

	rt.cancelMu.Lock()
	_, bypassPollerStillRunning := rt.cancelFuncs[sess.ID]
	_, detectorRunning := rt.cancelFuncs[sess.ID+tuiApprovalDetectorKeySuffix]
	rt.cancelMu.Unlock()
	if bypassPollerStillRunning {
		t.Error("bypass poller was not cancelled before entering plan mode")
	}
	if !detectorRunning {
		t.Error("TUI approval detector was not started after entering plan mode")
	}

	// Reconfigure the fake pane sequence for the disable direction.
	fr.mu.Lock()
	fr.seqResp["capture-pane"] = []string{
		"footer shift+tab to cycle  plan mode on", "no footer yet", "bypass permissions on",
	}
	fr.seqIdx["capture-pane"] = 0
	fr.mu.Unlock()

	if err := rt.SetPlanMode(context.Background(), sess.ID, false); err != nil {
		t.Fatalf("SetPlanMode(false): %v", err)
	}

	rt.cancelMu.Lock()
	_, bypassPollerRunning := rt.cancelFuncs[sess.ID]
	_, detectorStillRunning := rt.cancelFuncs[sess.ID+tuiApprovalDetectorKeySuffix]
	rt.cancelMu.Unlock()
	if detectorStillRunning {
		t.Error("TUI approval detector was not cancelled after disabling plan mode")
	}
	if !bypassPollerRunning {
		t.Error("bypass-restore poller was not started after disabling plan mode")
	}

	rt.cancelBypassPoller(sess.ID)
}

// --- Codex plan-mode kickoff hardening (orcha-bnzdvn) ---

// TestIsDirectorRuntimeReady_CodexRejectsLoadingPlaceholders is AC1: a Codex
// window whose banner is only half-painted — the "OpenAI Codex (" frame is up
// but the header still reads the initialization placeholders "model: loading"
// / "directory: loading" — must NOT be reported ready, because the TUI mode
// footer cannot be trusted yet. Once the same pane shows a real header and no
// placeholders it is ready. The process-liveness rule is unchanged: a banner
// in scrollback with the foreground command back to a shell is never ready.
func TestIsDirectorRuntimeReady_CodexRejectsLoadingPlaceholders(t *testing.T) {
	halfPainted := "│ >_ OpenAI Codex (v0.153.1)     │\nmodel: loading\ndirectory: loading"
	halfModel := "│ >_ OpenAI Codex (v0.153.1)     │\nmodel: loading\ndirectory: ~/proj"
	halfDir := "│ >_ OpenAI Codex (v0.153.1)     │\nmodel: gpt-5.6-sol medium\ndirectory: loading"
	fullyPainted := "│ >_ OpenAI Codex (v0.153.1)     │\nmodel: gpt-5.6-sol medium\ndirectory: ~/proj\npermissions: YOLO mode"
	cases := []struct {
		name    string
		command string
		pane    string
		want    bool
	}{
		{"half-painted banner with both placeholders: not ready", "codex", halfPainted, false},
		{"model placeholder alone: not ready", "codex", halfModel, false},
		{"directory placeholder alone: not ready", "codex", halfDir, false},
		{"fully painted banner: ready", "codex", fullyPainted, true},
		{"banner scrolled off but process exited: still not ready", "zsh", fullyPainted, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDirectorRuntimeReady(agentruntime.Codex, tc.command, tc.pane); got != tc.want {
				t.Errorf("isDirectorRuntimeReady(Codex, %q, pane) = %v, want %v", tc.command, got, tc.want)
			}
		})
	}
}

// TestIsDirectorRuntimeReady_CodexStackedHeaderFrames is the orcha-o34jks
// regression fixture: real codex 0.15x TUIs repaint their boxed header
// several times during startup (model resolves, tips/MCP lines arrive, box
// width grows) and each repaint leaves the previous frame in tmux scrollback,
// so the captured pane permanently contains 2-3 stacked headers with the
// older ones still showing "model: loading" / "directory: loading". A
// whole-pane placeholder check therefore never passes and every codex-director
// spawn times out. Scrollback is chronological (newest last), so readiness
// must evaluate placeholder absence against the LATEST header frame only:
//
//   - stale frames above the newest banner must NOT block readiness;
//   - placeholders at/after the newest banner (live frame still loading)
//     must still block readiness.
func TestIsDirectorRuntimeReady_CodexStackedHeaderFrames(t *testing.T) {
	// stackedResolved reproduces the observed live failure: three stacked
	// header frames from successive repaints. The first two still show the
	// loading placeholders; the newest (bottom) frame is fully resolved.
	stackedResolved := strings.Join([]string{
		"│ >_ OpenAI Codex (v0.153.2)        │",
		"model: loading",
		"directory: loading",
		"│ >_ OpenAI Codex (v0.153.2)          │",
		"model: loading",
		"directory: ~/proj",
		"│ >_ OpenAI Codex (v0.153.2)             │",
		"model: gpt-5.3-codex medium",
		"directory: ~/proj",
		"›",
	}, "\n")
	// stackedLiveLoading is the same stack but the newest frame is itself
	// still half-painted (model not yet resolved) — readiness must hold.
	stackedLiveLoading := strings.Join([]string{
		"│ >_ OpenAI Codex (v0.153.2)        │",
		"model: loading",
		"directory: loading",
		"│ >_ OpenAI Codex (v0.153.2)          │",
		"model: loading",
		"directory: ~/proj",
	}, "\n")
	// placeholderOnlyBelowLatestBanner pins the ordering rule: a placeholder
	// line below the last banner occurrence is part of the live frame and
	// blocks readiness even though an older resolved frame exists above.
	placeholderBelowLatest := strings.Join([]string{
		"│ >_ OpenAI Codex (v0.153.2)      │",
		"model: gpt-5.3-codex medium",
		"directory: ~/proj",
		"│ >_ OpenAI Codex (v0.153.2)       │",
		"model: loading",
		"directory: ~/proj",
	}, "\n")
	cases := []struct {
		name    string
		command string
		pane    string
		want    bool
	}{
		{"stacked frames, stale ones loading, latest resolved: ready", "codex", stackedResolved, true},
		{"stacked frames, latest still loading: not ready", "codex", stackedLiveLoading, false},
		{"placeholder below latest banner (live frame): not ready", "codex", placeholderBelowLatest, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDirectorRuntimeReady(agentruntime.Codex, tc.command, tc.pane); got != tc.want {
				t.Errorf("isDirectorRuntimeReady(Codex, %q, pane) = %v, want %v", tc.command, got, tc.want)
			}
		})
	}
}

// TestWaitForReadyRuntime_CodexStackedHeaderFramesReady is the orcha-o34jks
// integration check: the real readiness poll loop returns promptly (does not
// exhaust its 10s budget) when the pane contains stacked header frames whose
// older copies still show loading placeholders but whose newest frame is
// fully resolved — the exact scrollback a real codex 0.15x TUI produces.
func TestWaitForReadyRuntime_CodexStackedHeaderFramesReady(t *testing.T) {
	store := openTestStoreRT(t)
	stacked := strings.Join([]string{
		"│ >_ OpenAI Codex (v0.153.2)        │",
		"model: loading",
		"directory: loading",
		"│ >_ OpenAI Codex (v0.153.2)          │",
		"model: loading",
		"directory: ~/proj",
		"│ >_ OpenAI Codex (v0.153.2)             │",
		"model: gpt-5.3-codex medium",
		"directory: ~/proj",
	}, "\n")
	fr := newFakeRunner(map[string]string{
		"display-message": "codex",
	})
	fr.seqResp = map[string][]string{"capture-pane": {stacked}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.readyFn = nil // exercise the real waitForReadyRuntime poll loop

	start := time.Now()
	if err := rt.waitForReadyRuntime(context.Background(), "@stacked", agentruntime.Codex); err != nil {
		t.Fatalf("waitForReadyRuntime: %v", err)
	}
	if elapsed := time.Since(start); elapsed > directorReadyTimeout/2 {
		t.Errorf("waitForReadyRuntime took %s; a stacked-frames pane must be ready on the first poll", elapsed)
	}
}

// TestWaitForReadyRuntime_CodexHalfPaintedBannerNotReady is the AC1
// integration check: the real readiness poll loop keeps polling while the
// pane shows a half-painted banner and only returns once the header is fully
// painted.
func TestWaitForReadyRuntime_CodexHalfPaintedBannerNotReady(t *testing.T) {
	store := openTestStoreRT(t)
	half := "│ >_ OpenAI Codex (v0.153.1)     │\nmodel: loading\ndirectory: loading"
	full := "│ >_ OpenAI Codex (v0.153.1)     │\nmodel: gpt-5.6-sol medium\ndirectory: ~/proj"
	fr := newFakeRunner(map[string]string{
		"display-message": "codex",
	})
	fr.seqResp = map[string][]string{"capture-pane": {half, half, full}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.readyFn = nil // exercise the real waitForReadyRuntime poll loop

	if err := rt.waitForReadyRuntime(context.Background(), "@half", agentruntime.Codex); err != nil {
		t.Fatalf("waitForReadyRuntime: %v", err)
	}
	if captures := len(fr.calledWith("capture-pane")); captures < 3 {
		t.Errorf("capture-pane calls = %d, want >=3 (half-painted captures must be rejected)", captures)
	}
}

// TestSpawnCodex_PlanModeRevertedBeforeKickoff_RerunsVerification is AC2: a
// transient plan-mode footer that satisfies enterPlanModeWithVerification but
// reverts before kickoff delivery must be caught by the pre-kickoff recheck —
// the kickoff is re-verified with another BTab cycle instead of being sent
// into a Default-mode composer.
func TestSpawnCodex_PlanModeRevertedBeforeKickoff_RerunsVerification(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@revert", "send-keys": ""})
	// Captures 1-2: settle wait; 3: verification pre-BTab; 4: post-BTab Plan
	// footer (verification succeeds); 5: the pre-kickoff recheck sees the
	// footer REVERTED to Default; 6: post-recheck-BTab Plan footer again;
	// 7-8: paste render / post-Enter delivery checks (last repeats).
	fr.seqResp = map[string][]string{"capture-pane": {
		"Default mode", "Default mode", "Default mode",
		"Plan mode (shift+tab to cycle)", "Default mode", "Plan mode (shift+tab to cycle)",
		"› Plan mode (shift+tab to cycle)\n[Pasted Content 11200 chars]", "", "",
	}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn codex planMode=true: %v", err)
	}

	btabs := 0
	for _, call := range fr.calledWith("send-keys") {
		if slices.Contains(call, "BTab") {
			btabs++
		}
	}
	if btabs != 2 {
		t.Errorf("BTab count = %d, want exactly 2 (one for initial entry, one for the recheck after the revert)", btabs)
	}
	if len(fr.calledWith("paste-buffer")) == 0 {
		t.Fatal("kickoff was never delivered after the recheck re-verified plan mode")
	}
}

// collabModeProber appends a collaboration_mode rollout row to convStore once
// the Nth paste-buffer (kickoff delivery) has been observed, simulating the
// asynchronous Codex rollout ingest. `modes[i]` is appended after delivery
// i+1. It also answers capture-pane with a phase-aware pane: the first
// capture after a paste shows the pasted needle (render wait), later captures
// show an idle plan-mode composer (needle delivered, footer verified).
type collabModeProber struct {
	fr *fakeRunner
	// capturesSincePaste starts above 1 so pre-kickoff captures (settle wait,
	// verification) all see the idle pane; only the first capture after a
	// paste-buffer shows the pasted needle.
	capturesSincePaste atomic.Int64
	convKey            string
	conv               *conversation.Store
	modes              []string
	pasteCnt           atomic.Int64
	mu                 sync.Mutex
	appended           []string
	// pasted holds the text of each composer paste.
	pasted []string
}

func (p *collabModeProber) start(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			n := int(p.pasteCnt.Load())
			p.mu.Lock()
			appended := len(p.appended)
			p.mu.Unlock()
			if n > appended && appended < len(p.modes) {
				mode := p.modes[appended]
				if err := p.conv.AppendSyntheticMessages(context.Background(), p.convKey, []conversation.MessageEvent{{
					Role:        "collaboration_mode",
					PayloadJSON: `{"collaboration_mode_kind":"` + mode + `"}`,
					Ts:          time.Now().UTC(),
				}}); err == nil {
					p.mu.Lock()
					p.appended = append(p.appended, mode)
					p.mu.Unlock()
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func (p *collabModeProber) runner(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) > 0 {
		switch args[0] {
		case "load-buffer":
			content, err := os.ReadFile(args[len(args)-1])
			if err != nil {
				return nil, err
			}
			p.mu.Lock()
			p.pasted = append(p.pasted, string(content))
			p.mu.Unlock()
		case "paste-buffer":
			p.pasteCnt.Add(1)
			p.capturesSincePaste.Store(0)
		case "capture-pane":
			if p.capturesSincePaste.Add(1) == 1 {
				// First capture right after the paste: the folded paste is
				// visible in the composer (paste-render wait passes).
				return []byte("› Plan mode (shift+tab to cycle)\n[Pasted Content 11200 chars]"), nil
			}
			// Steady state: needle submitted (gone), plan-mode footer shown.
			return []byte("› Plan mode (shift+tab to cycle)"), nil
		}
	}
	return p.fr.run(ctx, args...)
}

// hardenCodexTestRuntime builds a capture-wired runtime with fast timing
// overrides for the post-kickoff confirmation tests.
func hardenCodexTestRuntime(t *testing.T, store *Store, fr *fakeRunner, runner tmux.Runner) (*Runtime, *conversation.Store) {
	t.Helper()
	capStore := openTestConvStore(t)
	if runner == nil {
		runner = fr.run
	}
	tc := tmux.New(tmux.WithRunner(runner), tmux.WithConversationCapture(t.TempDir(), capStore, nil))
	rt := NewRuntime(store, tc, makeRegistry(t), "test-session", t.TempDir(), "", capStore)
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	rt.kickoffModeConfirmTimeout = 500 * time.Millisecond
	rt.kickoffModeConfirmPollInterval = 2 * time.Millisecond
	rt.postApprovalEscapeObserveWindow = 10 * time.Millisecond
	rt.postApprovalEscapeObservePollInterval = time.Millisecond
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalReadyTimeout = 200 * time.Millisecond
	rt.tuiApprovalPollInterval = time.Second
	return rt, capStore
}

func (r *Runtime) stopAllDetectors(t *testing.T) {
	t.Helper()
	r.cancelMu.Lock()
	defer r.cancelMu.Unlock()
	for _, cancel := range r.cancelFuncs {
		cancel()
	}
	r.cancelFuncs = nil
}

// TestSpawnCodex_KickoffTurnDefaultMode_RecoveryFailsSpawn covers AC3+AC4:
// the rollout proves the first turn ran in Default mode, exactly one recovery
// attempt is made, a second "default" observation fails the spawn (window
// killed, capture rolled back, distinct error, evidence logged before
// teardown) instead of persisting planMode:true.
func TestSpawnCodex_KickoffTurnDefaultMode_RecoveryFailsSpawn(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@default-fail",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "› Plan mode (shift+tab to cycle)",
	})
	prober := &collabModeProber{fr: fr, convKey: "", conv: nil, modes: []string{"default", "default"}}
	prober.capturesSincePaste.Store(10)
	rt, capStore := hardenCodexTestRuntime(t, store, fr, prober.runner)
	prober.conv = capStore

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	prober.convKey = "director:" + sess.ID
	prober.start(t)

	var buf bytes.Buffer
	h := &evidenceOrderHandler{
		Handler: slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}),
		mu:      &sync.Mutex{},
		events:  &[]string{},
		msg:     "director.spawn.default_mode_turn",
		buf:     &buf,
	}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(h))
	spawnErr := rt.Spawn(context.Background(), sess, "plan this", true)
	slog.SetDefault(prevLogger)
	defer rt.stopAllDetectors(t)

	if spawnErr == nil {
		t.Fatal("want spawn failure after a second default-mode observation, got nil")
	}
	if strings.Contains(spawnErr.Error(), "not confirmed after") {
		t.Errorf("error %q must be distinguishable from modeVerificationError's load-bearing text", spawnErr.Error())
	}
	if !strings.Contains(spawnErr.Error(), "collaboration mode") {
		t.Errorf("error %q must name the proven collaboration mode condition", spawnErr.Error())
	}
	if len(fr.calledWith("kill-window")) == 0 {
		t.Error("window must be killed after failed recovery")
	}
	assertNoCaptureRow(t, capStore, "@default-fail")
	for _, want := range []string{"director.spawn.default_mode_turn", sess.ID, "@default-fail", `"observed_mode":"default"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("error log record missing %q; got %s", want, buf.String())
		}
	}
	if pastes := prober.pasteCnt.Load(); pastes != 2 {
		t.Errorf("paste-buffer deliveries = %d, want exactly 2 (kickoff + recovery re-send)", pastes)
	}
}

// TestSpawnCodex_KickoffTurnDefaultMode_RecoverySucceeds covers AC3+AC5: one
// recovery attempt is made on a proven Default-mode first turn and a "plan"
// second observation lets the spawn complete: no kill, no rollback, the TUI
// approval detector starts, and the kickoff is persisted.
func TestSpawnCodex_KickoffTurnDefaultMode_RecoverySucceeds(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@default-recover",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "› Plan mode (shift+tab to cycle)",
	})
	prober := &collabModeProber{fr: fr, convKey: "", conv: nil, modes: []string{"default", "plan"}}
	prober.capturesSincePaste.Store(10)
	rt, capStore := hardenCodexTestRuntime(t, store, fr, prober.runner)
	prober.conv = capStore

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	prober.convKey = "director:" + sess.ID
	prober.start(t)

	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn codex planMode=true: %v", err)
	}
	defer rt.stopAllDetectors(t)

	if len(fr.calledWith("kill-window")) != 0 {
		t.Error("window must NOT be killed after a successful recovery")
	}
	if _, err := capStore.GetCapture(context.Background(), "@default-recover"); err != nil {
		t.Errorf("capture row must remain after a successful recovery: %v", err)
	}
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("kickoff not persisted (msgs=%d err=%v)", len(msgs), err)
	}
	rt.cancelMu.Lock()
	_, hasDetector := rt.cancelFuncs[sess.ID+tuiApprovalDetectorKeySuffix]
	rt.cancelMu.Unlock()
	if !hasDetector {
		t.Error("TUI approval detector must be started after a successful recovery")
	}
	prober.mu.Lock()
	defer prober.mu.Unlock()
	wantEnd := "\n\n---\n\nplan this\n\n" + conversation.CodexSessionMarker(sess.ID)
	if len(prober.pasted) != 2 || prober.pasted[0] != prober.pasted[1] || !strings.HasSuffix(prober.pasted[0], wantEnd) {
		t.Errorf("recovery must re-send the same marked kickoff; pasted = %q", prober.pasted)
	}
}

// TestSpawnCodex_NoNewCollabModeRow_SpawnSucceeds covers AC6: missing rollout
// evidence inside the budget is INCONCLUSIVE — the spawn succeeds, nothing is
// killed, and the capture row survives.
func TestSpawnCodex_NoNewCollabModeRow_SpawnSucceeds(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@inconclusive",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "› Plan mode (shift+tab to cycle)",
	})
	prober := &collabModeProber{fr: fr, convKey: "", conv: nil, modes: nil}
	prober.capturesSincePaste.Store(10)
	rt, capStore := hardenCodexTestRuntime(t, store, fr, prober.runner)
	rt.kickoffModeConfirmTimeout = 50 * time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn codex planMode=true: %v", err)
	}
	defer rt.stopAllDetectors(t)

	if len(fr.calledWith("kill-window")) != 0 {
		t.Error("ingest latency alone must never kill the window")
	}
	if _, err := capStore.GetCapture(context.Background(), "@inconclusive"); err != nil {
		t.Errorf("capture row must remain on an inconclusive confirmation: %v", err)
	}
}

// TestSpawnCodex_FirstDefaultThenNoRetryRow_SpawnSucceeds covers the retry
// half of the AC6 asymmetry: after a proven Default-mode first turn triggers
// the single recovery attempt, a retry wait that yields NO new
// collaboration_mode row is INCONCLUSIVE — the spawn succeeds, nothing is
// killed, and the capture row survives. Only a second proven "default" (or a
// recovery-step error) may fail the spawn.
func TestSpawnCodex_FirstDefaultThenNoRetryRow_SpawnSucceeds(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@default-inconclusive",
		"send-keys":    "",
		"kill-window":  "",
		"capture-pane": "› Plan mode (shift+tab to cycle)",
	})
	// Exactly one rollout row ("default") after the first delivery; the
	// recovery re-send never gains a row within the budget.
	prober := &collabModeProber{fr: fr, convKey: "", conv: nil, modes: []string{"default"}}
	prober.capturesSincePaste.Store(10)
	rt, capStore := hardenCodexTestRuntime(t, store, fr, prober.runner)
	rt.kickoffModeConfirmTimeout = 50 * time.Millisecond
	prober.conv = capStore

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	prober.convKey = "director:" + sess.ID
	prober.start(t)

	if err := rt.Spawn(context.Background(), sess, "plan this", true); err != nil {
		t.Fatalf("Spawn codex planMode=true: %v (inconclusive retry evidence must not fail the spawn)", err)
	}
	defer rt.stopAllDetectors(t)

	if len(fr.calledWith("kill-window")) != 0 {
		t.Error("an inconclusive retry wait must never kill the window")
	}
	if _, err := capStore.GetCapture(context.Background(), "@default-inconclusive"); err != nil {
		t.Errorf("capture row must remain on an inconclusive retry wait: %v", err)
	}
	if pastes := prober.pasteCnt.Load(); pastes != 2 {
		t.Errorf("paste-buffer deliveries = %d, want exactly 2 (kickoff + recovery re-send)", pastes)
	}
}

func TestSpawn_ReportsStartupFailures(t *testing.T) {
	missing := func(ctx context.Context) error {
		// tmux's real response for a vanished window.
		_, err := exec.CommandContext(ctx, "sh", "-c", "echo \"can't find window: @9\" >&2; exit 1").Output()
		return err
	}
	cases := []struct {
		name        string
		paneExit    string
		missing     bool
		timeout     time.Duration
		want        []string
		wantMissing bool
	}{
		{name: "window gone", missing: true, want: []string{"tmux window disappeared"}, wantMissing: true},
		{name: "dead pane with code", paneExit: "1:42", want: []string{"exited during startup with exit code 42"}},
		{name: "dead pane without code", paneExit: "1:", want: []string{"exited during startup"}},
		{name: "running but unready", paneExit: "0:", timeout: 20 * time.Millisecond, want: []string{"timeout after 20ms", "running but the TUI was not ready"}},
	}
	for _, agent := range []string{"claude", "codex"} {
		for _, tc := range cases {
			t.Run(agent+"/"+tc.name, func(t *testing.T) {
				store := openTestStoreRT(t)
				fr := newFakeRunner(map[string]string{"new-window": "@9"})
				rt := makeRuntimeWithFake(t, store, fr)
				rt.readyFn = nil
				rt.readyTimeout = tc.timeout
				rt.tmux = tmux.New(tmux.WithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
					out, err := fr.run(ctx, args...)
					switch {
					case args[0] == "capture-pane" && tc.missing:
						return nil, missing(ctx)
					case args[0] == "capture-pane":
						return []byte("SECRET pane text"), nil
					case args[0] == "display-message" && strings.Contains(args[len(args)-1], "pane_dead_status"):
						return []byte(tc.paneExit), nil
					}
					return out, err
				}))
				sess, err := store.Create(context.Background(), agent, false, "test", "")
				if err != nil {
					t.Fatal(err)
				}

				start := time.Now()
				err = rt.Spawn(context.Background(), sess, "SECRET prompt", false)
				var startupErr *StartupError
				if !errors.As(err, &startupErr) {
					t.Fatalf("Spawn error = %v, want *StartupError", err)
				}
				for _, want := range tc.want {
					if !strings.Contains(startupErr.Error(), want) {
						t.Errorf("error %q does not contain %q", startupErr, want)
					}
				}
				if got := errors.Is(err, tmux.ErrWindowNotFound); got != tc.wantMissing {
					t.Errorf("errors.Is(ErrWindowNotFound) = %v, want %v", got, tc.wantMissing)
				}
				if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), rt.projectDir) {
					t.Errorf("error leaks private detail: %q", err)
				}
				if elapsed := time.Since(start); elapsed > 5*time.Second {
					t.Errorf("Spawn took %s, want prompt failure", elapsed)
				}
				if len(fr.calledWith("kill-window")) == 0 {
					t.Error("expected kill-window cleanup")
				}
			})
		}
	}
}

func TestWaitForReadyRuntime_RetriesTransientInspectFailure(t *testing.T) {
	rt := makeRuntimeWithFake(t, openTestStoreRT(t), newFakeRunner(nil))
	rt.readyFn = nil
	captures := 0
	rt.tmux = tmux.New(tmux.WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "capture-pane" {
			captures++
			if captures == 1 {
				return nil, errors.New("transient")
			}
			return []byte("OpenAI Codex\n? for shortcuts\n  ← for agents · ? for shortcuts"), nil
		}
		return []byte("codex"), nil
	}))
	if err := rt.waitForReadyRuntime(context.Background(), "@9", agentruntime.Codex); err != nil {
		t.Fatalf("waitForReadyRuntime: %v", err)
	}
	if captures != 2 {
		t.Errorf("captures = %d, want 2", captures)
	}
}

// The keystroke engine drives any window target in the project session, with no
// director session or store behind it.
func TestAnswerQuestionInWindow_NonDirectorWindow(t *testing.T) {
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {"\x00ERR:normalization skip", ""},
	}
	rt := makeRuntimeWithFake(t, nil, fr)

	specs := []QuestionSpec{{Options: []string{"Alpha", "Beta"}}}
	answers := []AnswerEntry{{SelectedOptions: []string{"Beta"}}}
	if err := rt.AnswerQuestionInWindow(context.Background(), "@77", specs, answers); err != nil {
		t.Fatalf("AnswerQuestionInWindow: %v", err)
	}

	calls := fr.calledWith("send-keys")
	want := []string{"Down", "Enter", "Right", "Enter"}
	if got := collectSendKeysCalls(calls); !slicesEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
	for _, call := range calls {
		if !strings.Contains(strings.Join(call, " "), "-t @77 ") {
			t.Errorf("send-keys targeted the wrong window: %v", call)
		}
	}
}

// --- role prompt per session kind ---

// spawnCommand returns the shell command of the only new-window call.
func spawnCommand(t *testing.T, fr *fakeRunner) string {
	t.Helper()
	calls := fr.calledWith("new-window")
	if len(calls) != 1 {
		t.Fatalf("new-window calls = %d, want 1", len(calls))
	}
	return calls[0][len(calls[0])-1]
}

// makeBugReportSession creates a bug_report session for the named agent.
func makeBugReportSession(t *testing.T, store *Store, agent string, planMode bool) Session {
	t.Helper()
	sess, err := store.CreateKind(context.Background(), KindBugReport, agent, planMode, "test", "")
	if err != nil {
		t.Fatalf("CreateKind: %v", err)
	}
	return sess
}

// TestSpawn_EmptyKindGetsDirectorPrompt verifies a session without a kind is
// treated as a director session on both runtimes.
func TestSpawn_EmptyKindGetsDirectorPrompt(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			store := openTestStoreRT(t)
			fr := newFakeRunner(map[string]string{"new-window": "@61"})
			rt := makeRuntimeWithFake(t, store, fr)
			sess, err := store.Create(context.Background(), agent, false, "test", "")
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			sess.Kind = ""
			if err := rt.Spawn(context.Background(), sess, "test prompt", false); err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			if command := spawnCommand(t, fr); !strings.Contains(command, "two confidence bars") {
				t.Errorf("expected director prompt content in argv: %q", command)
			}
		})
	}
}

// TestSpawnClaude_BugReportOmitsSystemPrompt verifies a bug_report session
// launches without any appended system prompt when plan mode is off.
func TestSpawnClaude_BugReportOmitsSystemPrompt(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@62"})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeBugReportSession(t, store, "claude", false)

	if err := rt.Spawn(context.Background(), sess, "investigate this", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	command := spawnCommand(t, fr)
	if strings.Contains(command, "--append-system-prompt") {
		t.Errorf("bug_report session must not pass --append-system-prompt: %q", command)
	}
	if strings.Contains(command, "two confidence bars") {
		t.Errorf("bug_report session must not receive the director prompt: %q", command)
	}
}

// TestSpawnClaude_BugReportPlanModeGetsAddendumOnly verifies a plan-mode
// bug_report session gets the Plan Mode addendum without the director prompt.
func TestSpawnClaude_BugReportPlanModeGetsAddendumOnly(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@63",
		"capture-pane": "❯ shift+tab to cycle  plan mode on",
	})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeBugReportSession(t, store, "claude", true)

	if err := rt.Spawn(context.Background(), sess, "investigate this", true); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	command := spawnCommand(t, fr)
	if !strings.Contains(command, "'--append-system-prompt' '## Plan Mode") {
		t.Errorf("system prompt must start with the Plan Mode addendum: %q", command)
	}
	if strings.Contains(command, "two confidence bars") {
		t.Errorf("bug_report session must not receive the director prompt: %q", command)
	}
}

// TestSpawnCodex_BugReportKickoffIsPromptOnly verifies the codex launch
// argument of a bug_report session is the initial prompt and session marker.
func TestSpawnCodex_BugReportKickoffIsPromptOnly(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@cx64"})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeBugReportSession(t, store, "codex", false)

	if err := rt.Spawn(context.Background(), sess, "investigate this", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	command := spawnCommand(t, fr)
	// The prompt is a quoted argument of its own: nothing precedes it.
	want := " 'investigate this\n\n" + conversation.CodexSessionMarker(sess.ID) + "'"
	if !strings.HasSuffix(command, want) {
		t.Errorf("codex kickoff must be exactly the initial prompt and marker: %q", command)
	}
	if strings.Contains(command, "two confidence bars") {
		t.Errorf("bug_report session must not receive the director prompt: %q", command)
	}
}

// TestSpawnCodex_BugReportPlanModePastesPromptOnly verifies the text pasted
// into the codex composer for a plan-mode bug_report session is exactly the
// initial prompt and session marker.
func TestSpawnCodex_BugReportPlanModePastesPromptOnly(t *testing.T) {
	// Over the inline-send limit, like a rendered bug report, so it is pasted.
	prompt := strings.Repeat("investigate this problem\n", 100) + "end of report"

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@cx65"})
	fr.seqResp = map[string][]string{"capture-pane": {
		"Default mode", "Default mode", "Default mode",
		"Plan mode (shift+tab to cycle)", "Plan mode (shift+tab to cycle)", "[Pasted Content 2500 chars]", "", "",
	}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
	// The buffer file is removed after delivery, so read it when tmux would.
	var pasted []string
	rt.tmux = tmux.New(tmux.WithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "load-buffer" {
			content, err := os.ReadFile(args[len(args)-1])
			if err != nil {
				return nil, err
			}
			pasted = append(pasted, string(content))
		}
		return fr.run(ctx, args...)
	}))
	sess := makeBugReportSession(t, store, "codex", true)

	if err := rt.Spawn(context.Background(), sess, prompt, true); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if command := spawnCommand(t, fr); strings.Contains(command, "investigate this") {
		t.Errorf("plan kickoff must not be in launch argv: %q", command)
	}
	if want := prompt + "\n\n" + conversation.CodexSessionMarker(sess.ID); len(pasted) != 1 || pasted[0] != want {
		t.Errorf("pasted text = %q, want %q", pasted, want)
	}
}

// TestCodexReminderConfirmedOnlyByOwnTranscript verifies that another Codex
// session's reminder in the same project directory neither marks this
// session's reminder as already sent nor confirms a new delivery.
//
// Not parallel: uses t.Setenv("HOME", ...).
func TestCodexReminderConfirmedOnlyByOwnTranscript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ctx := context.Background()
	store := openTestStoreRT(t)
	cs := openTestConvStore(t)
	projectDir := t.TempDir()
	dayDir := filepath.Join(home, ".codex", "sessions", time.Now().UTC().Format("2006/01/02"))
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sess, err := store.Create(ctx, "codex", true, "test", "@own")
	if err != nil {
		t.Fatal(err)
	}
	convKey := "director:" + sess.ID
	if _, err := cs.GetOrCreateConversation(ctx, convKey, "", ""); err != nil {
		t.Fatal(err)
	}

	ownRecords := false
	// Every Enter makes the other session record the reminder in its rollout.
	// This session's capture records it only when ownRecords is set.
	runner := func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "capture-pane":
			return []byte("› Ask Codex to do anything"), nil
		case "send-keys":
			if args[len(args)-1] != "Enter" {
				return nil, nil
			}
			writeCodexReminderRollout(t, filepath.Join(dayDir, "rollout-other.jsonl"), projectDir)
			if ownRecords {
				return nil, cs.AppendSyntheticMessages(ctx, convKey, []conversation.MessageEvent{
					{Role: "user", RenderedText: "USER: " + directorPostApproveReminder + "\n\n", Ts: time.Now()},
				})
			}
		}
		return nil, nil
	}
	rt := NewRuntime(store, tmux.New(tmux.WithRunner(runner)), makeRegistry(t), "test-session", projectDir, "", cs)
	rt.postApprovalReadyPollInterval = time.Millisecond
	rt.postApprovalVerifyDeadline = 300 * time.Millisecond
	rt.postApprovalReminderMaxAttempts = 1
	agent, _ := rt.registry.Get("codex")

	writeCodexReminderRollout(t, filepath.Join(dayDir, "rollout-other.jsonl"), projectDir)
	if rt.reminderAlreadyDelivered(ctx, sess.ID) {
		t.Error("another session's reminder was taken for this session's")
	}
	if err := rt.runPostApprovalSideEffects(ctx, sess.ID, "@own", *agent); !errors.Is(err, ErrReminderNotDelivered) {
		t.Fatalf("delivery confirmed by another session's rollout: err = %v", err)
	}

	ownRecords = true
	if err := rt.runPostApprovalSideEffects(ctx, sess.ID, "@own", *agent); err != nil {
		t.Fatalf("delivery recorded in this session's transcript was not confirmed: %v", err)
	}
}

func writeCodexReminderRollout(t *testing.T, path, cwd string) {
	t.Helper()
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	for _, event := range []map[string]any{
		{"timestamp": ts, "type": "session_meta", "payload": map[string]any{"cwd": cwd, "timestamp": ts}},
		{"timestamp": ts, "type": "response_item", "payload": map[string]any{
			"type": "message", "role": "user",
			"content": []map[string]any{{"type": "input_text", "text": directorPostApproveReminder}},
		}},
	} {
		if err := enc.Encode(event); err != nil {
			t.Error(err)
		}
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Error(err)
	}
}
