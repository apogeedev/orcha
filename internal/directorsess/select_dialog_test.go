// Tests for AnswerPrompt's handling of Claude's unnumbered, arrow-selected
// startup chooser dialogs (orcha-hb5rmn). These assert the exact tmux key
// sequences sent — never a literal SendPrompt/SendLiteral — and the
// prompt_id stability guard.

package directorsess

import (
	"context"
	"errors"
	"testing"
)

// claudeSelectDialogPane is a synthetic Claude TUI pane showing the
// unnumbered arrow-select startup chooser, cursor on the first option
// ("Switch to Sonnet 5 and continue").
const claudeSelectDialogPane = "" +
	"────────────────────────────────────────\n" +
	"      Fable 5 now uses usage credits\n" +
	"\n" +
	"      Fable 5 runs on usage credits — you have $38.43 in credits.\n" +
	"\n" +
	"  ❯ Switch to Sonnet 5 and continue\n" +
	"    Continue with Fable 5\n" +
	"\n" +
	"\n" +
	"      Enter to confirm · Esc to cancel\n"

func makeClaudeSelectSession(t *testing.T, store *Store, windowID string) Session {
	t.Helper()
	sess, err := store.Create(context.Background(), "claude", false, "test", windowID)
	if err != nil {
		t.Fatalf("makeClaudeSelectSession: %v", err)
	}
	return sess
}

// TestAnswerPrompt_SelectDialog_ActiveOptionSendsOnlyEnter verifies AC7:
// answering the already-active option sends exactly ["Enter"] — no arrow
// keys — and never a literal SendPrompt/SendLiteral keystroke (AC9).
func TestAnswerPrompt_SelectDialog_ActiveOptionSendsOnlyEnter(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": claudeSelectDialogPane, "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeClaudeSelectSession(t, store, "@select-active")

	if err := rt.AnswerPrompt(context.Background(), sess.ID, "switch-to-sonnet-5-and-continue", ""); err != nil {
		t.Fatalf("AnswerPrompt: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) != 1 {
		t.Fatalf("send-keys call count = %d, want 1; calls=%v", len(skCalls), skCalls)
	}
	assertNamedKeySequence(t, skCalls, []string{"Enter"})
}

// TestAnswerPrompt_SelectDialog_DownOptionSendsDownEnter verifies AC8:
// answering the second (non-active) option sends exactly ["Down", "Enter"].
func TestAnswerPrompt_SelectDialog_DownOptionSendsDownEnter(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": claudeSelectDialogPane, "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeClaudeSelectSession(t, store, "@select-down")

	if err := rt.AnswerPrompt(context.Background(), sess.ID, "continue-with-fable-5", ""); err != nil {
		t.Fatalf("AnswerPrompt: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	if len(skCalls) != 2 {
		t.Fatalf("send-keys call count = %d, want 2; calls=%v", len(skCalls), skCalls)
	}
	assertNamedKeySequence(t, skCalls, []string{"Down", "Enter"})
}

// TestAnswerPrompt_SelectDialog_InvalidKeyReturnsConflictNoKeys verifies AC10:
// answering with a key that is not a visible option returns ErrNoPendingPrompt
// (mapped to 409 at the HTTP layer) and sends zero SendKey calls.
func TestAnswerPrompt_SelectDialog_InvalidKeyReturnsConflictNoKeys(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": claudeSelectDialogPane, "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeClaudeSelectSession(t, store, "@select-badkey")

	err := rt.AnswerPrompt(context.Background(), sess.ID, "not-an-option", "")
	if !errors.Is(err, ErrNoPendingPrompt) {
		t.Errorf("AnswerPrompt invalid key: got %v, want ErrNoPendingPrompt", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 0 {
		t.Errorf("AnswerPrompt with invalid key must send zero keys, got calls: %v", calls)
	}
}

// TestAnswerPrompt_SelectDialog_PromptIDMismatchReturnsConflictNoKeys verifies
// AC12: a promptID that does not match the currently visible prompt's ID
// returns ErrNoPendingPrompt and sends zero SendKey calls.
func TestAnswerPrompt_SelectDialog_PromptIDMismatchReturnsConflictNoKeys(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": claudeSelectDialogPane, "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeClaudeSelectSession(t, store, "@select-stale-id")

	err := rt.AnswerPrompt(context.Background(), sess.ID, "switch-to-sonnet-5-and-continue", "stale-prompt-id")
	if !errors.Is(err, ErrNoPendingPrompt) {
		t.Errorf("AnswerPrompt with mismatched prompt_id: got %v, want ErrNoPendingPrompt", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 0 {
		t.Errorf("AnswerPrompt with mismatched prompt_id must send zero keys, got calls: %v", calls)
	}
}

// TestAnswerPrompt_SelectDialog_MatchingPromptIDSucceeds verifies the guard is
// opt-in: a promptID matching the freshly detected prompt's ID (AC13's
// counterpart for the matching case) proceeds normally.
func TestAnswerPrompt_SelectDialog_MatchingPromptIDSucceeds(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": claudeSelectDialogPane, "send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)
	sess := makeClaudeSelectSession(t, store, "@select-matching-id")

	prompt, err := rt.DetectPendingPrompt(context.Background(), sess.ID)
	if err != nil || prompt == nil {
		t.Fatalf("DetectPendingPrompt: prompt=%v err=%v", prompt, err)
	}
	if prompt.Kind != "select" {
		t.Fatalf("prompt.Kind = %q, want %q", prompt.Kind, "select")
	}

	if err := rt.AnswerPrompt(context.Background(), sess.ID, "switch-to-sonnet-5-and-continue", prompt.ID); err != nil {
		t.Fatalf("AnswerPrompt with matching prompt_id: %v", err)
	}
	skCalls := fr.calledWith("send-keys")
	if len(skCalls) != 1 {
		t.Fatalf("send-keys call count = %d, want 1; calls=%v", len(skCalls), skCalls)
	}
}

// assertNamedKeySequence asserts that skCalls (each a raw send-keys argv) sent
// exactly the given sequence of named keys via SendKey (no "-l" literal
// flag), and never a literal SendPrompt/SendLiteral keystroke — the point of
// AC9 is that option label text is never typed into the composer.
func assertNamedKeySequence(t *testing.T, skCalls [][]string, want []string) {
	t.Helper()
	if len(skCalls) != len(want) {
		t.Fatalf("send-keys call count = %d, want %d; calls=%v", len(skCalls), len(want), skCalls)
	}
	for i, call := range skCalls {
		if _, isLiteral := extractSendKeysText(call); isLiteral {
			t.Errorf("call[%d] = %v is a literal (-l) send-keys call, want a named key", i, call)
			continue
		}
		got := call[len(call)-1]
		if got != want[i] {
			t.Errorf("call[%d] key = %q, want %q; full call=%v", i, got, want[i], call)
		}
	}
}
