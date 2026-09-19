// Tests for the AskUserQuestion / generic-permission mutual exclusion
// boundary in Runtime.DetectPendingPrompt and Runtime.AnswerPrompt
// (bd orcha-epuw7a). An AskUserQuestion form must never be reported or
// answerable as a generic per-tool permission dialog.

package directorsess

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// askUserQuestionShapedPane is a minimal AskUserQuestion-shaped pane: a
// numbered option block carrying the ❯ cursor, followed by a separator line
// and meta-options — the shape tuipending.Classify reports as
// PaneClassAskUserQuestion.
const askUserQuestionShapedPane = "Pick one\n" +
	"❯ 1. Option A\n" +
	"  2. Option B\n" +
	"─────────────────────\n" +
	"  4. Chat about this\n"

// loadAskUserQuestionFixture reads the verbatim Claude 2.1.220 AskUserQuestion
// pane capture committed under internal/tuipending/testdata, so this package's
// tests exercise the same fixture the tuipending classifier tests use rather
// than a retyped copy.
func loadAskUserQuestionFixture(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../tuipending/testdata/askuserquestion_v2.1.220_pane.txt")
	if err != nil {
		t.Fatalf("read AskUserQuestion fixture: %v", err)
	}
	return string(data)
}

func TestDetectPendingPrompt_AskUserQuestionPaneReturnsNil(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": askUserQuestionShapedPane})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@auq-detect")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	prompt, err := rt.DetectPendingPrompt(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("DetectPendingPrompt: %v", err)
	}
	if prompt != nil {
		t.Errorf("DetectPendingPrompt for AskUserQuestion-shaped pane: expected nil, got %+v", prompt)
	}
}

func TestAnswerPrompt_AskUserQuestionPaneReturnsErrNoPendingPrompt(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": askUserQuestionShapedPane})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@auq-answer")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.AnswerPrompt(context.Background(), sess.ID, "1", "")
	if !errors.Is(err, ErrNoPendingPrompt) {
		t.Errorf("AnswerPrompt on AskUserQuestion-shaped pane: got %v, want ErrNoPendingPrompt", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 0 {
		t.Errorf("AnswerPrompt must not send keys into an AskUserQuestion form, got calls: %v", calls)
	}
}

// TestAnswerPrompt_AskUserQuestionFixtureReturnsErrNoPendingPrompt exercises
// AnswerPrompt against the committed verbatim v2.1.220 AskUserQuestion pane
// capture (not a retyped inline pane), matching the acceptance criteria that
// require the fixture itself to drive this rejection.
func TestAnswerPrompt_AskUserQuestionFixtureReturnsErrNoPendingPrompt(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": loadAskUserQuestionFixture(t)})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@auq-fixture-answer")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = rt.AnswerPrompt(context.Background(), sess.ID, "1", "")
	if !errors.Is(err, ErrNoPendingPrompt) {
		t.Errorf("AnswerPrompt on fixture AskUserQuestion pane: got %v, want ErrNoPendingPrompt", err)
	}
	if calls := fr.calledWith("send-keys"); len(calls) != 0 {
		t.Errorf("AnswerPrompt must not send keys into the fixture AskUserQuestion form, got calls: %v", calls)
	}
}

// TestDetectPendingPrompt_GenericPermissionStillDetected guards against
// over-broad suppression: a real permission dialog with no separator/
// meta-options must still be returned as a pending prompt.
func TestDetectPendingPrompt_GenericPermissionStillDetected(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"capture-pane": claudePermDialogPane})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@perm-detect")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	prompt, err := rt.DetectPendingPrompt(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("DetectPendingPrompt: %v", err)
	}
	if prompt == nil {
		t.Fatal("DetectPendingPrompt for generic permission pane: expected non-nil, got nil")
	}
	if !strings.Contains(prompt.Question, "allow this") {
		t.Errorf("Question = %q, want it to reference the permission dialog text", prompt.Question)
	}
}

// loadMultiSelectCustomTextCheckedFixture reads the verbatim Claude
// 2.1.233 pane capture showing a multi-select question whose custom
// ("Type something") row has been auto-checked by typing into it. Claude
// Code renders the checked custom row with a "[✔] " glyph rather than the
// "[x] "/"[X] " ASCII checkbox used elsewhere, which is why paneOptionChecked
// must recognize it — see bd orcha-ond4xu AC6.
func loadMultiSelectCustomTextCheckedFixture(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../tuipending/testdata/askuserquestion_v2.1.233_multiselect_customtext_pane.txt")
	if err != nil {
		t.Fatalf("read multi-select custom-text fixture: %v", err)
	}
	return string(data)
}

// TestPaneOptionChecked_MultiSelectCustomTextGlyph verifies (bd orcha-ond4xu
// AC6) that paneOptionChecked recognizes the "[✔] " glyph Claude Code
// actually renders for a multi-select custom row auto-checked by typing,
// against a verbatim committed pane fixture — not a retyped/guessed pane.
// The fixture also carries an ordinary "[x] " checked option and an
// unchecked "[ ] " option, both of which must keep working.
func TestPaneOptionChecked_MultiSelectCustomTextGlyph(t *testing.T) {
	pane := loadMultiSelectCustomTextCheckedFixture(t)

	if !paneOptionChecked(pane, 4) {
		t.Errorf("paneOptionChecked(pane, 4) = false, want true for the auto-checked custom row (\"[✔] Purple\")")
	}
	if !paneOptionChecked(pane, 1) {
		t.Errorf("paneOptionChecked(pane, 1) = false, want true for the ordinary checked option (\"[x] Red\")")
	}
	if paneOptionChecked(pane, 2) {
		t.Errorf("paneOptionChecked(pane, 2) = true, want false for the unchecked option (\"[ ] Green\")")
	}
}
