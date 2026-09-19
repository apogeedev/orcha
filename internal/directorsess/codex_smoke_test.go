// Codex director smoke tests — validate the acceptance criteria for codex
// director session support (orcha-caykc).
//
// These tests run unconditionally (no env gate). They cover:
//   1. Codex director boots without ErrRuntimeUnsupported.
//   2. Codex kickoff is embedded in the launch argv and stored in the store.
//   3. Codex plan mode launches bare, enters Plan, then delivers the kickoff.
//   4. DetectPendingPrompt is family-aware: codex panes use DetectCodex.
//   5. Allow and deny keystrokes are correctly mapped for codex sessions via
//      both AnswerPrompt (direct key) and RespondPermission (semantic decision).
//   6. A combined smoke scenario exercises all of the above in sequence.
//
// Regression guard: if any of the above behaviors regress, these tests fail.

package directorsess

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/tmux"
)

// codexPermDialogPane is a synthetic tmux pane capture containing a codex-style
// numbered approval dialog. The › cursor (U+203A) is required by DetectCodex.
//
// This matches the codex TUI output for a Bash command approval prompt:
//
//	Would you like to run the following command?
//	$ bd list --status=open
//	› 1. Yes, proceed (y)
//	  2. Yes, and don't ask again for commands that start with `bd` (p)
//	  3. No, and tell Codex what to do differently (esc)
const codexPermDialogPane = `Working...

Would you like to run the following command?
$ bd list --status=open
› 1. Yes, proceed (y)
  2. Yes, and don't ask again for commands that start with ` + "`bd`" + ` (p)
  3. No, and tell Codex what to do differently (esc)

  Press enter to confirm or esc to cancel`

// claudePermDialogPane is a synthetic Claude TUI pane with a per-tool permission
// dialog. It uses the ❯ cursor (U+276F) — distinct from the codex › cursor.
const claudePermDialogPane = `Running...
Do you want to allow this?
❯ 1. Yes, once
  2. Yes, always
  3. No`

// makeCodexRegistry constructs a Registry containing a codex agent with
// CodexPermissionAuto (--full-auto), matching the acceptance criteria requirement
// that permission prompts are raised under auto mode.
func makeCodexAutoRegistry(t *testing.T) *agentcfg.Registry {
	t.Helper()
	agents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "gpt-5",
			CodexPermMode: agentruntime.CodexPermissionAuto},
	})
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("makeCodexAutoRegistry: NewRegistry: %v", err)
	}
	return reg
}

// makeCodexSession creates a codex director session with the given tmux window ID.
func makeCodexSession(t *testing.T, store *Store, windowID string) Session {
	t.Helper()
	sess, err := store.Create(context.Background(), "codex", false, "test", windowID)
	if err != nil {
		t.Fatalf("makeCodexSession: %v", err)
	}
	return sess
}

// TestCodexDirector_BootsWithoutErrRuntimeUnsupported verifies that Spawn with a
// codex-family agent does not return ErrRuntimeUnsupported, and that a tmux window
// is created. This is AC 1: the "directorsess/runtime: runtime not supported" error
// is gone for codex.
func TestCodexDirector_BootsWithoutErrRuntimeUnsupported(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@codex-boot", "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "codex", false, "codex director smoke", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.Spawn(context.Background(), sess, "direct the team", false)
	if errors.Is(err, ErrRuntimeUnsupported) {
		t.Fatal("Spawn codex: must not return ErrRuntimeUnsupported — codex director support is expected")
	}
	if err != nil {
		t.Fatalf("Spawn codex: unexpected error: %v", err)
	}

	if calls := fr.calledWith("new-window"); len(calls) == 0 {
		t.Error("Spawn codex: expected new-window call, got none")
	}
}

// TestCodexDirector_KickoffEmbeddedInArgv verifies that the codex kickoff prompt
// appears as a positional argv argument (KickoffAtLaunch) in the new-window
// command. The director system prompt is prepended as a preamble. No post-ready
// send-keys delivery should occur for codex.
//
// This is AC 2: the session receives its kickoff prompt.
func TestCodexDirector_KickoffEmbeddedInArgv(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@codex-kick", "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	const kickoff = "create a bd card for the upcoming sprint"
	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.Spawn(context.Background(), sess, kickoff, false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	newWinCalls := fr.calledWith("new-window")
	if len(newWinCalls) == 0 {
		t.Fatal("no new-window call")
	}
	command := strings.Join(newWinCalls[0], " ")

	// Kickoff must be in argv (KickoffAtLaunch), not via send-keys.
	if !strings.Contains(command, kickoff) {
		t.Errorf("codex kickoff %q not found in new-window command: %q", kickoff, command)
	}

	// Director system prompt preamble must precede the kickoff.
	// "two confidence bars" is the testDirectorMDContent marker.
	if !strings.Contains(command, "two confidence bars") {
		t.Errorf("director system prompt preamble missing from codex launch command: %q", command)
	}
	dirIdx := strings.Index(command, "two confidence bars")
	kickIdx := strings.Index(command, kickoff)
	if dirIdx > kickIdx {
		t.Errorf("director preamble (pos %d) must precede kickoff (pos %d) in argv", dirIdx, kickIdx)
	}

	// No send-keys delivery: codex receives kickoff at launch, not via stdin after boot.
	for _, c := range fr.calledWith("send-keys") {
		if txt, ok := extractSendKeysText(c); ok && strings.Contains(txt, kickoff) {
			t.Errorf("codex kickoff must not be delivered via send-keys (KickoffAtLaunch), got: %v", c)
		}
	}

	// Kickoff stored in store (without the preamble — only the user-visible text).
	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("no messages stored after codex Spawn")
	}
	var storedText string
	if jsonErr := json.Unmarshal(msgs[0].Payload, &storedText); jsonErr != nil {
		t.Fatalf("unmarshal stored text: %v", jsonErr)
	}
	if storedText != kickoff {
		t.Errorf("stored kickoff = %q, want %q (must be user-visible text only, not preamble)", storedText, kickoff)
	}
}

// TestCodexDirector_PlanMode verifies that plan sessions launch and enter Plan
// mode before the kickoff is delivered.
func TestCodexDirector_PlanMode(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"new-window": "@codex-plan", "send-keys": ""})
	// Captures 1-2: the composer settle wait; capture 3: verification's
	// pre-BTab capture; capture 4: post-BTab Plan mode footer; capture 5: the
	// pre-kickoff plan-mode recheck (idempotent, no extra BTab); capture 6:
	// paste render; captures 7-8: post-Enter delivery checks.
	fr.seqResp = map[string][]string{"capture-pane": {
		"Default", "Default", "Default",
		"Plan mode (shift+tab to cycle)", "Plan mode (shift+tab to cycle)", "plan something", "", "",
	}}
	rt := makeRuntimeWithFake(t, store, fr)
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err = rt.Spawn(context.Background(), sess, "plan something", true); err != nil {
		t.Fatalf("Spawn codex planMode=true: %v", err)
	}
	if calls := fr.calledWith("new-window"); len(calls) != 1 {
		t.Errorf("Spawn codex planMode=true: got %d new-window calls, want 1", len(calls))
	}
}

// TestCodexDirector_DetectPendingPrompt_FamilyAware verifies that
// DetectPendingPrompt dispatches to tuipending.DetectCodex for codex-family
// sessions and returns a structured prompt when the pane shows a codex approval
// dialog. This is AC 3: permission prompts raised by codex are detected and
// surfaced through the dashboard API path.
func TestCodexDirector_DetectPendingPrompt_FamilyAware(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"capture-pane": codexPermDialogPane,
	})
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-perm")

	prompt, err := rt.DetectPendingPrompt(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("DetectPendingPrompt: %v", err)
	}
	if prompt == nil {
		t.Fatal("DetectPendingPrompt returned nil for codex pane with permission dialog — expected a detected prompt")
	}
	if len(prompt.Options) != 3 {
		t.Errorf("DetectPendingPrompt: got %d options, want 3", len(prompt.Options))
	}
	// Verify the three option keys match the codex numeric mapping.
	keys := make([]string, len(prompt.Options))
	for i, opt := range prompt.Options {
		keys[i] = opt.Key
	}
	if !slicesEqual(keys, []string{"1", "2", "3"}) {
		t.Errorf("option keys = %v, want [1 2 3]", keys)
	}
}

// TestCodexDirector_DetectPendingPrompt_ClaudePaneReturnsNil verifies that a
// codex session with a Claude-formatted permission pane returns nil. The codex
// detector requires the › cursor (U+203A); Claude panes use ❯ (U+276F).
func TestCodexDirector_DetectPendingPrompt_ClaudePaneReturnsNil(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"capture-pane": claudePermDialogPane,
	})
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-claude-pane")

	// A codex session with a Claude-formatted pane: DetectCodex sees ❯ but
	// codexMenuRowRe requires the › cursor pattern, so it returns nil.
	prompt, err := rt.DetectPendingPrompt(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("DetectPendingPrompt: %v", err)
	}
	if prompt != nil {
		t.Errorf("DetectPendingPrompt for codex session with Claude-format pane: expected nil, got %+v", prompt)
	}
}

// TestCodexDirector_AnswerPrompt_AllowSendsKey1 verifies that AnswerPrompt with
// key "1" (Yes, proceed) sends the "1" keystroke to the codex process. This is
// the "allow_once" equivalent in the codex permission model.
func TestCodexDirector_AnswerPrompt_AllowSendsKey1(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	// First capture: dialog pane for AnswerPrompt's detection call.
	// Subsequent captures: empty, so SendPrompt's post-send verification succeeds
	// (the dialog pane would contain "1" and confuse the needle check).
	fr.seqResp = map[string][]string{
		"capture-pane": {codexPermDialogPane, ""},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-allow")

	if err := rt.AnswerPrompt(context.Background(), sess.ID, "1", ""); err != nil {
		t.Fatalf("AnswerPrompt key=1: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("no send-keys call after AnswerPrompt")
	}
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "1" {
		t.Errorf("AnswerPrompt allow: sent keystroke = %q, want \"1\"", sentText)
	}
}

// TestCodexDirector_AnswerPrompt_DenySendsKey3 verifies that AnswerPrompt with
// key "3" (No, tell Codex what to do differently) sends the "3" keystroke.
func TestCodexDirector_AnswerPrompt_DenySendsKey3(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {codexPermDialogPane, ""},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-deny")

	if err := rt.AnswerPrompt(context.Background(), sess.ID, "3", ""); err != nil {
		t.Fatalf("AnswerPrompt key=3: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("no send-keys call after AnswerPrompt")
	}
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "3" {
		t.Errorf("AnswerPrompt deny: sent keystroke = %q, want \"3\"", sentText)
	}
}

// TestCodexDirector_AnswerPrompt_InvalidKeyReturnsError verifies that AnswerPrompt
// with a key not present in the detected options returns ErrNoPendingPrompt.
func TestCodexDirector_AnswerPrompt_InvalidKeyReturnsError(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {codexPermDialogPane, ""},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-badkey")

	err := rt.AnswerPrompt(context.Background(), sess.ID, "9", "")
	if !errors.Is(err, ErrNoPendingPrompt) {
		t.Errorf("AnswerPrompt invalid key: got %v, want ErrNoPendingPrompt", err)
	}
}

// TestCodexDirector_RespondPermission_Allow verifies that RespondPermission
// with "allow" sends keystroke "2" (Yes, and don't ask again) to a codex session.
// The keystroke mapping is identical for Claude and codex per the RespondPermission
// contract: allow_once→"1", allow→"2", deny→"3".
func TestCodexDirector_RespondPermission_Allow(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-resp-allow")

	// Store a permission_request so RespondPermission can look it up.
	perm := json.RawMessage(`{"type":"permission_request","request_id":"codex_req_001","tool_name":"Bash","input":{"command":"bd list"}}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "permission_request", perm); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	if err := rt.RespondPermission(context.Background(), sess.ID, "codex_req_001", "allow"); err != nil {
		t.Fatalf("RespondPermission allow: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) == 0 {
		t.Fatal("no send-keys call after RespondPermission")
	}
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "2" {
		t.Errorf("RespondPermission allow: keystroke = %q, want \"2\" (Yes, and don't ask again)", sentText)
	}
}

// TestCodexDirector_RespondPermission_AllowOnce verifies that RespondPermission
// with "allow_once" sends keystroke "1" (Yes, proceed) to a codex session.
func TestCodexDirector_RespondPermission_AllowOnce(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-resp-once")
	perm := json.RawMessage(`{"type":"permission_request","request_id":"codex_req_002","tool_name":"Bash"}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "permission_request", perm); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	if err := rt.RespondPermission(context.Background(), sess.ID, "codex_req_002", "allow_once"); err != nil {
		t.Fatalf("RespondPermission allow_once: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "1" {
		t.Errorf("RespondPermission allow_once: keystroke = %q, want \"1\" (Yes, proceed)", sentText)
	}
}

// TestCodexDirector_RespondPermission_Deny verifies that RespondPermission with
// "deny" sends keystroke "3" (No) to a codex session.
func TestCodexDirector_RespondPermission_Deny(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-resp-deny")
	perm := json.RawMessage(`{"type":"permission_request","request_id":"codex_req_003","tool_name":"Bash"}`)
	if _, err := store.AppendMessage(context.Background(), sess.ID, "permission_request", perm); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	if err := rt.RespondPermission(context.Background(), sess.ID, "codex_req_003", "deny"); err != nil {
		t.Fatalf("RespondPermission deny: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "3" {
		t.Errorf("RespondPermission deny: keystroke = %q, want \"3\" (No)", sentText)
	}
}

// TestCodexDirector_RespondPermission_UnknownRequestID verifies that
// RespondPermission returns ErrNoPendingPermission when the request_id is not
// in the session's message log (no outstanding permission_request).
func TestCodexDirector_RespondPermission_UnknownRequestID(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(nil)
	rt := makeRuntimeWithFake(t, store, fr)

	sess := makeCodexSession(t, store, "@codex-unknown-req")

	err := rt.RespondPermission(context.Background(), sess.ID, "nonexistent_req", "allow")
	if !errors.Is(err, ErrNoPendingPermission) {
		t.Errorf("RespondPermission unknown request: got %v, want ErrNoPendingPermission", err)
	}
}

// TestCodexDirector_SmokeScenario exercises all acceptance criteria in one
// combined flow to catch interactions between the behaviors:
//
//  1. Codex director boots (Spawn returns no ErrRuntimeUnsupported).
//  2. Kickoff is embedded in the launch argv and stored in the directorsess store.
//  3. Plan-mode request returns a clear error without creating a window.
//  4. Permission prompt is detected via the codex-family dispatcher.
//  5. Allow decision sends keystroke "2"; deny decision sends keystroke "3".
//
// This test uses a CodexPermissionAuto (--full-auto) agent to match the
// acceptance criteria requirement that prompts are raised under auto mode.
func TestCodexDirector_SmokeScenario(t *testing.T) {
	// Step 0: set up a codex-auto registry and runtime.
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":  "@smoke-codex",
		"send-keys":   "",
		"kill-window": "",
	})
	// DetectPendingPrompt needs the dialog pane for detection; RespondPermission's
	// SendPrompt calls need an empty pane so needle verification succeeds.
	// Captures 1-2: the composer settle wait of the plan-mode spawn; captures
	// 3-4: plan-mode verification (pre-BTab, post-BTab); capture 5: the
	// pre-kickoff plan-mode recheck (idempotent, no extra BTab); capture 6:
	// paste render; captures 7-8: post-Enter delivery checks; capture 9: the
	// permission dialog pane; capture 10+: empty panes for the decision sends.
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"Default", "Default", "Default",
			"Plan mode (shift+tab to cycle)", "Plan mode (shift+tab to cycle)", "plan this", "", "",
			codexPermDialogPane, "",
		},
	}
	reg := makeCodexAutoRegistry(t)
	tc := tmux.New(tmux.WithRunner(fr.run))
	rt := NewRuntime(store, tc, reg, "smoke-session", t.TempDir(), "", nil)
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond

	ctx := context.Background()

	// Step 1: boot — codex director must not return ErrRuntimeUnsupported.
	sess, err := store.Create(ctx, "codex", false, "codex-smoke", "")
	if err != nil {
		t.Fatalf("Create codex session: %v", err)
	}
	const kickoff = "create a bd card for sprint planning"
	if err := rt.Spawn(ctx, sess, kickoff, false); err != nil {
		if errors.Is(err, ErrRuntimeUnsupported) {
			t.Fatal("AC1 FAIL: codex Spawn returned ErrRuntimeUnsupported — codex director support is expected")
		}
		t.Fatalf("Spawn codex: %v", err)
	}
	if calls := fr.calledWith("new-window"); len(calls) == 0 {
		t.Error("AC1 FAIL: no tmux window created")
	}

	// Step 2: kickoff embedded in argv, stored without preamble.
	newWinCalls := fr.calledWith("new-window")
	command := strings.Join(newWinCalls[0], " ")
	if !strings.Contains(command, kickoff) {
		t.Errorf("AC2 FAIL: kickoff %q not in codex launch argv: %q", kickoff, command)
	}
	msgs, err := store.Messages(ctx, sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("AC2 FAIL: no messages stored after Spawn")
	}
	var storedText string
	if jsonErr := json.Unmarshal(msgs[0].Payload, &storedText); jsonErr != nil {
		t.Fatalf("unmarshal stored kickoff: %v", jsonErr)
	}
	if storedText != kickoff {
		t.Errorf("AC2 FAIL: stored kickoff = %q, want %q", storedText, kickoff)
	}

	// Step 3: plan-mode startup — a separate session to test planMode=true.
	// (The boot session above is already active; create a fresh one.)
	planSess, err := store.Create(ctx, "codex", false, "plan-test", "")
	if err != nil {
		t.Fatalf("Create plan session: %v", err)
	}
	if planErr := rt.Spawn(ctx, planSess, "plan this", true); planErr != nil {
		t.Fatalf("AC4 FAIL: Spawn codex planMode=true: %v", planErr)
	}

	// Step 4: permission prompt detected for the booted codex session.
	// Reload session from store (Spawn stored the window ID).
	boosted, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("store.Get after Spawn: %v", err)
	}
	if boosted.TmuxWindow == "" {
		t.Fatal("TmuxWindow not set after Spawn; cannot test DetectPendingPrompt")
	}
	prompt, err := rt.DetectPendingPrompt(ctx, sess.ID)
	if err != nil {
		t.Fatalf("DetectPendingPrompt: %v", err)
	}
	if prompt == nil {
		t.Fatal("AC3 FAIL: DetectPendingPrompt returned nil for codex pane with permission dialog")
	}
	if len(prompt.Options) != 3 {
		t.Errorf("AC3 FAIL: expected 3 permission options, got %d", len(prompt.Options))
	}

	// Step 5a: allow sends "2".
	const allowReqID = "smoke_allow_req"
	allowPerm := json.RawMessage(`{"type":"permission_request","request_id":"` + allowReqID + `","tool_name":"Bash"}`)
	if _, err := store.AppendMessage(ctx, sess.ID, "permission_request", allowPerm); err != nil {
		t.Fatalf("AppendMessage allow: %v", err)
	}
	if err := rt.RespondPermission(ctx, sess.ID, allowReqID, "allow"); err != nil {
		t.Fatalf("RespondPermission allow: %v", err)
	}
	skCalls := fr.calledWith("send-keys")
	var lastSentText string
	for _, c := range skCalls {
		if txt, ok := extractSendKeysText(c); ok {
			lastSentText = txt
		}
	}
	if lastSentText != "2" {
		t.Errorf("AC3 FAIL (allow): sent keystroke = %q, want \"2\"", lastSentText)
	}

	// Step 5b: deny sends "3".
	fr.mu.Lock()
	fr.calls = nil // reset recorded calls
	fr.mu.Unlock()

	const denyReqID = "smoke_deny_req"
	denyPerm := json.RawMessage(`{"type":"permission_request","request_id":"` + denyReqID + `","tool_name":"Bash"}`)
	if _, err := store.AppendMessage(ctx, sess.ID, "permission_request", denyPerm); err != nil {
		t.Fatalf("AppendMessage deny: %v", err)
	}
	if err := rt.RespondPermission(ctx, sess.ID, denyReqID, "deny"); err != nil {
		t.Fatalf("RespondPermission deny: %v", err)
	}
	skCalls = fr.calledWith("send-keys")
	lastSentText = ""
	for _, c := range skCalls {
		if txt, ok := extractSendKeysText(c); ok {
			lastSentText = txt
		}
	}
	if lastSentText != "3" {
		t.Errorf("AC3 FAIL (deny): sent keystroke = %q, want \"3\"", lastSentText)
	}
}

// TestCodexDirector_ClaudeSessionsUnchanged verifies that the existing Claude
// director path is unaffected by the codex changes. A Claude director session
// must still boot, receive its kickoff via send-keys (not argv), and use the
// Claude permission dialog detector.
//
// This is AC 5: Claude director e2e behavior is unchanged.
func TestCodexDirector_ClaudeSessionsUnchanged(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window":   "@claude-unchanged",
		"send-keys":    "",
		"capture-pane": claudePermDialogPane,
	})
	rt := makeRuntimeWithFake(t, store, fr)

	ctx := context.Background()

	// Claude session boots without error.
	sess := makeSpawnableSession(t, store)
	const kickoff = "direct the claude team"
	if err := rt.Spawn(ctx, sess, kickoff, false); err != nil {
		t.Fatalf("Claude Spawn: %v", err)
	}

	// Claude kickoff delivered via send-keys (KickoffViaPrompt), not positional argv.
	foundInArgv := false
	for _, c := range fr.calledWith("new-window") {
		if strings.Contains(strings.Join(c, " "), kickoff) {
			foundInArgv = true
		}
	}
	foundInSendKeys := false
	for _, c := range fr.calledWith("send-keys") {
		if txt, ok := extractSendKeysText(c); ok && txt == kickoff {
			foundInSendKeys = true
		}
	}
	if foundInArgv && !foundInSendKeys {
		t.Error("Claude kickoff must be delivered via send-keys, not only in argv")
	}
	if !foundInSendKeys {
		t.Error("Claude kickoff not found in send-keys calls")
	}

	// Claude session DetectPendingPrompt uses DetectClaude: the Claude pane
	// (with ❯ cursor and numbered options) must be detected.
	prompt, err := rt.DetectPendingPrompt(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Claude DetectPendingPrompt: %v", err)
	}
	if prompt == nil {
		t.Fatal("Claude DetectPendingPrompt: expected a detected prompt for Claude pane, got nil")
	}
	if len(prompt.Options) == 0 {
		t.Error("Claude DetectPendingPrompt: no options detected")
	}
}
