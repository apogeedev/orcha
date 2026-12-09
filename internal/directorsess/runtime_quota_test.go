package directorsess

import (
	"context"
	"testing"
)

// directorQuotaMenuPane is Claude's /rate-limit-options menu as the bottom of
// a Director pane shows it.
const directorQuotaMenuPane = "⏺ Working on the change.\n" +
	"  ⎿  You've hit your limit · resets 3pm (America/New_York)\n" +
	"     /rate-limit-options\n" +
	"\n" +
	" What do you want to do?\n" +
	"\n" +
	" ❯ 1. Stop and wait for limit to reset\n" +
	"   2. Wait here, then continue automatically at 3pm\n" +
	"   3. Add funds to continue with usage credits\n" +
	"   4. Upgrade your plan\n" +
	"\n" +
	" Enter to confirm · Esc to cancel\n"

const directorIdlePane = "Claude Code v2.0\n❯ "

// sendKeysSequence flattens send-keys calls into the keys or literal text they
// deliver, in order.
func sendKeysSequence(fr *fakeRunner) []string {
	var out []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			out = append(out, "text:"+text)
			continue
		}
		out = append(out, "key:"+call[len(call)-1])
	}
	return out
}

func TestSendPrompt_QuotaMenuSendsEscapeBeforeText(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{"capture-pane": {directorQuotaMenuPane, directorIdlePane}}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@10")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.SendPrompt(context.Background(), sess.ID, "continue", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	seq := sendKeysSequence(fr)
	escIdx, textIdx := -1, -1
	for i, s := range seq {
		if s == "key:Escape" && escIdx < 0 {
			escIdx = i
		}
		if s == "text:continue" && textIdx < 0 {
			textIdx = i
		}
	}
	if escIdx < 0 || textIdx < 0 || escIdx > textIdx {
		t.Fatalf("want Escape before the prompt text; send-keys sequence = %v", seq)
	}
}

func TestSendPrompt_NoQuotaMenuSendsNoEscape(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": "", "capture-pane": directorIdlePane})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@10")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.SendPrompt(context.Background(), sess.ID, "hello", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	for _, s := range sendKeysSequence(fr) {
		if s == "key:Escape" {
			t.Fatalf("no quota menu: Escape must not be sent; sequence = %v", sendKeysSequence(fr))
		}
	}
}

func TestDetectPendingPrompt_QuotaMenuIsNotAPrompt(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": directorQuotaMenuPane})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@10")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	p, err := rt.DetectPendingPrompt(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("DetectPendingPrompt: %v", err)
	}
	if p != nil {
		t.Fatalf("quota menu must not be reported as a pending prompt; got %+v", p)
	}
}
