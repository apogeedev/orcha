package directorsess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"orcha/internal/conversation"
)

const askUserQuestionIntegrationPrompt = `I'm testing AskUserQuestions tool and writing to this folder.
Can you ask me 4 questions via AskUserQuestions:
1/ Select A, B, C as radio button, with the exact question text "Which single letter?"
2/ Select M, N, O, P as checkboxes (so user can choose multiples), with the exact question text "Which letters from M to P?"
3/ Select Q, R, S as checkboxes (so user can choose multiples), with the exact question text "Which letters from Q to S?"
4/ Just Yes / No, with the exact question text "Yes or no?"
After I answer, write in a file in this folder named "answer" with the answer for question separated as new lines. If multiple answers (such as checkbox, comma-separate answers (no space)). For the fourth answer, write "maybe" if I choose No.`

const askUserQuestionSingleChoicePrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly one single-choice question via AskUserQuestions with radio options: A, B, C.
Use the exact question text "Which letter from A to C?".
After I answer, write the selected option to a file named "answer1" in this folder.`

const askUserQuestionSingleCustomTextPrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly one single-choice question via AskUserQuestions with radio options: X, Y, Z. The form adds its own free-text option, so do not add one.
Use the exact question text "Which letter from X to Z?".
After I answer, write the answer (or the custom text if I chose Other) to a file named "answer2" in this folder.`

const askUserQuestionMultiQuestionPrompt = `I'm testing a multi-question AskUserQuestions flow and writing to this folder.
Ask me 4 questions via AskUserQuestions:
1/ Question text "Which Greek letter?", single-select radio: Alpha, Beta, Gamma
2/ Question text "Which access policy?", single-select radio with these long option labels (include label descriptions so the preview pane appears): "Enable full disk access for all users in the organization", "Enable restricted access for administrative users only", "Keep current permission settings unchanged"
3/ Question text "Which planets?", multi-select checkboxes: Mercury, Venus, Earth, Mars
4/ Question text "Which colors?", multi-select checkboxes: Red, Green, Blue
Use exactly these question texts.
After I answer, write a file named "answer" with exactly 4 lines, one per question. Comma-separate multiple selections (no spaces).`

// askUserQuestion3QSingleSelectPrompt produces a 3-question single-select form
// with fixed header, question, and option values. auqSpecInterceptor captures the
// real AUQ payload before the form renders; when the hook fires, paneMatchesQuestionContent
// receives the actual question text Claude used (guaranteed match). When the hook
// does not fire (e.g. Claude Code loads settings only from the git-root project),
// the test falls back to specs matching these exact header/question values —
// Claude reliably puts verbatim field values into the AskUserQuestion tool input.
const askUserQuestion3QSingleSelectPrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly 3 single-select radio questions via AskUserQuestions, using these exact header and question values:
1/ header: "Mode", question: "What is the default mode?", options: Permitted, Denied
2/ header: "Scope", question: "What is the resume scope?", options: Yes, No
3/ header: "Values", question: "Which values are accepted?", options: all, localOnly, none
After I answer, write a file named "answer3q" with exactly 3 lines (one per question answer).`

// askUserQuestion3QAllDescriptionsPrompt produces a 3-question single-select form
// where EVERY option has a description field and NO preview, forcing the description
// layout ([ ] checkboxes, no "n to add notes" footer). Used by
// TestAskUserQuestion3QSingleSelect_TwoOneTwo to reproduce the orcha-n7nfp race:
// without cursor-wait between Down and Enter, answers record as [1,1,1] instead
// of [2,1,2] because Enter races the async cursor render.
const askUserQuestion3QAllDescriptionsPrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly 3 single-select radio questions via AskUserQuestions where EVERY option has a description (use the description field, not preview), using these exact header and question values:
1/ header: "Format", question: "What is the output format?", options: JSON (description: "Machine-readable JSON output"), YAML (description: "Human-readable YAML output")
2/ header: "Mode", question: "What is the processing mode?", options: Batch (description: "Process all items at once"), Stream (description: "Process items one by one")
3/ header: "Level", question: "What is the verbosity level?", options: Quiet (description: "Minimal output"), Verbose (description: "Full debug output")
After I answer, write a file named "answer3qdesc" with exactly 3 lines (one per question answer).`

// askUserQuestion4QCustomMiddlePrompt produces a 4-question single-select form
// with fixed header, question, and option values. The second question includes an
// "Other" free-text option to exercise the orcha-qwiho bug. auqSpecInterceptor
// captures the real AUQ payload (same rationale as 3Q prompt); falls back to
// the exact values stated here when the hook does not fire.
const askUserQuestion4QCustomMiddlePrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly 4 single-select radio questions via AskUserQuestions, using these exact header and question values:
1/ header: "Detection", question: "What is the detection method?", options: Automatic, Manual
2/ header: "Cadence", question: "What is the cadence?", options: Daily, Weekly — include an Other free-text option so users can type custom cadence
3/ header: "Storage", question: "Where is data stored?", options: Local, Cloud
4/ header: "Display", question: "What is the display position?", options: Header, Footer
After I answer, write a file named "answer4q" with exactly 4 lines (one per question answer). For custom cadence, write the exact text the user typed.`

// askUserQuestion3QPreviewFirstPrompt produces a 3-question single-select form
// where Q1's options each carry a multiline preview (forcing the Claude Code
// preview/notes layout — side-by-side preview box, "n to add notes" footer,
// no free-text row) and Q2/Q3 are plain. Used by
// TestAskUserQuestion3QSingleSelect_PreviewFirstNoFalseReject (orcha-9mwws) to
// verify answering Q1 by option selection (not custom text, which the
// preview/notes layout cannot accept) no longer produces the false
// "user wants to clarify" rejection.
const askUserQuestion3QPreviewFirstPrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly 3 single-select radio questions via AskUserQuestions, using these exact header and question values:
1/ header: "Layout", question: "Which layout should we use?", options each with a multiline preview (use the preview field, not description, with several lines of example content so the side-by-side preview pane appears): "Grid" (preview a multi-line ASCII grid mockup), "List" (preview a multi-line ASCII list mockup)
2/ header: "Theme", question: "Which theme should we use?", options: Light, Dark
3/ header: "Density", question: "Which density should we use?", options: Compact, Comfortable
After I answer, write a file named "answer3qpreview" with exactly 3 lines (one per question answer).`

// askUserQuestion2QMultiSelectCustomTextPrompt produces a 2-question
// multi-select form with fixed header/question/option values, both in the
// ordinary numbered/description layout (no preview text, so no preview/notes
// layout). Used by TestAnswerQuestionMultiSelectCustomTextLive (bd
// orcha-ond4xu AC10) to drive a NON-FINAL multi-select question and a FINAL
// multi-select question, each answered with an authored option plus custom
// text, through the real Claude Code TUI.
const askUserQuestion2QMultiSelectCustomTextPrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly 2 multi-select checkbox questions via AskUserQuestions, using these exact header and question values:
1/ header: "Colors", question: "Which colors do you like?", options: Red, Green, Blue
2/ header: "Fruits", question: "Which fruits do you like?", options: Apple, Banana, Cherry
After I answer, write a file named "answer2qmsct" with exactly 2 lines (one per question, comma-separating every selected option and any custom text you typed, no spaces after commas).`

func TestAskUserQuestion3QSingleSelect_PreviewFirstNoFalseReject(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-3qpf"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	specsFromHook := auqSpecInterceptor(t, tmpDir)

	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-3qpf", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-3qpf", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestion3QPreviewFirstPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	specs := specsFromHook()
	if len(specs) == 0 {
		// Acceptable fallback: this test's scope is TUI keystroke navigation
		// (rt.AnswerQuestion), not hook delivery — hook-delivery verification
		// against the real webapi handler lives in
		// internal/webapi/director_askuserquestion_e2e_test.go (bd orcha-4p046x).
		// The fallback specs are the exact header/question/option values the
		// prompt above instructs Claude to use verbatim, so navigation is
		// unaffected by whether the PreToolUse hook fired.
		t.Logf("AUQ hook payload not received; using prompt-derived fallback specs")
		specs = []QuestionSpec{
			{Header: "Layout", Question: "Which layout should we use?", MultiSelect: false, Options: []string{"Grid", "List"}},
			{Header: "Theme", Question: "Which theme should we use?", MultiSelect: false, Options: []string{"Light", "Dark"}},
			{Header: "Density", Question: "Which density should we use?", MultiSelect: false, Options: []string{"Compact", "Comfortable"}},
		}
	} else {
		t.Logf("AUQ specs from hook: %+v", specs)
	}
	if len(specs) != 3 {
		t.Fatalf("expected 3 question specs, got %d: %v", len(specs), specs)
	}

	// Q1 (preview/notes layout): answer by option selection only — custom text
	// is unsupported there and the widget/backend now refuse it (orcha-9mwws).
	answers := []AnswerEntry{
		{SelectedOptions: []string{specs[0].Options[0]}}, // Q0 Layout: option 1
		{SelectedOptions: []string{specs[1].Options[0]}}, // Q1 Theme: option 1
		{SelectedOptions: []string{specs[2].Options[0]}}, // Q2 Density: option 1
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion 3Q preview-first [1,1,1]: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answerPath := filepath.Join(tmpDir, "answer3qpreview")
	waitForFile(t, ctx, client, tmuxSession, windowName, answerPath, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answerBytes, err := os.ReadFile(answerPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(answerBytes)), "\n")
	// All three questions must be answered; before the fix a preview-layout
	// custom-text attempt on Q0 drove the TUI into the notes/chat affordance,
	// producing a false "user wants to clarify" rejection and no answer file.
	if len(lines) < 3 {
		t.Fatalf("answer3qpreview has %d lines, want at least 3 (all questions answered); content:\n%s", len(lines), string(answerBytes))
	}
	assertLineContainsAll(t, lines[0], answers[0].SelectedOptions[0])
	assertLineContainsAll(t, lines[1], answers[1].SelectedOptions[0])
	assertLineContainsAll(t, lines[2], answers[2].SelectedOptions[0])
}

func TestAskUserQuestionIntegration(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-integ"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-integ", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestionIntegrationPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	specs := []QuestionSpec{
		{Question: "Which single letter?", MultiSelect: false, Options: []string{"A", "B", "C"}},
		{Question: "Which letters from M to P?", MultiSelect: true, Options: []string{"M", "N", "O", "P"}},
		{Question: "Which letters from Q to S?", MultiSelect: true, Options: []string{"Q", "R", "S"}},
		{Question: "Yes or no?", MultiSelect: false, Options: []string{"Yes", "No"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"C"}},
		{SelectedOptions: []string{"N", "P"}},
		{SelectedOptions: []string{"R"}},
		{SelectedOptions: []string{"Yes"}},
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answerPath := filepath.Join(tmpDir, "answer")
	waitForFile(t, ctx, client, tmuxSession, windowName, answerPath, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answerBytes, err := os.ReadFile(answerPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(answerBytes)), "\n")
	if len(lines) < 4 {
		t.Fatalf("answer file has %d lines, want at least 4; content:\n%s", len(lines), string(answerBytes))
	}
	assertLineContainsAll(t, lines[0], "C")
	assertLineContainsAll(t, lines[1], "N", "P")
	assertLineContainsAll(t, lines[2], "R")
	assertLineContainsAll(t, lines[3], "Yes")
}

func TestAskUserQuestionSingleQuestionImmediate(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-single"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-single", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-single", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	// Sub-test (a): single-choice "B" from A/B/C.
	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestionSingleChoicePrompt); err != nil {
		t.Fatalf("SendPrompt (choice): %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	specs1 := []QuestionSpec{{Question: "Which letter from A to C?", MultiSelect: false, Options: []string{"A", "B", "C"}}}
	answers1 := []AnswerEntry{{SelectedOptions: []string{"B"}}}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs1, answers1); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion (choice) failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion (choice): %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answer1Path := filepath.Join(tmpDir, "answer1")
	waitForFile(t, ctx, client, tmuxSession, windowName, answer1Path, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answer1Bytes, err := os.ReadFile(answer1Path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answer1Path, err)
	}
	assertLineContainsAll(t, strings.TrimSpace(string(answer1Bytes)), "B")

	// Sub-test (b): long custom free-form answer via the "Other" text input.
	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestionSingleCustomTextPrompt); err != nil {
		t.Fatalf("SendPrompt (custom text): %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	const longCustomText = "boot config: enable verbose tracing, disable plan mode gates, allow direct permission bypass for trusted sessions"
	specs2 := []QuestionSpec{{Question: "Which letter from X to Z?", MultiSelect: false, Options: []string{"X", "Y", "Z"}}}
	answers2 := []AnswerEntry{{CustomText: longCustomText}}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs2, answers2); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion (custom text) failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion (custom text): %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answer2Path := filepath.Join(tmpDir, "answer2")
	waitForFile(t, ctx, client, tmuxSession, windowName, answer2Path, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answer2Bytes, err := os.ReadFile(answer2Path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answer2Path, err)
	}
	assertLineContainsAll(t, strings.TrimSpace(string(answer2Bytes)), longCustomText)
}

func TestAskUserQuestionMultiQuestionReviewSubmit(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-multi"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-multi", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-multi", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestionMultiQuestionPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	specs := []QuestionSpec{
		{Question: "Which Greek letter?", MultiSelect: false, Options: []string{"Alpha", "Beta", "Gamma"}},
		{
			Question:    "Which access policy?",
			MultiSelect: false,
			Options: []string{
				"Enable full disk access for all users in the organization",
				"Enable restricted access for administrative users only",
				"Keep current permission settings unchanged",
			},
		},
		{Question: "Which planets?", MultiSelect: true, Options: []string{"Mercury", "Venus", "Earth", "Mars"}},
		{Question: "Which colors?", MultiSelect: true, Options: []string{"Red", "Green", "Blue"}},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Beta"}},
		{SelectedOptions: []string{"Enable restricted access for administrative users only"}},
		{SelectedOptions: []string{"Mercury", "Earth"}},
		{SelectedOptions: []string{"Green", "Blue"}},
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answerPath := filepath.Join(tmpDir, "answer")
	waitForFile(t, ctx, client, tmuxSession, windowName, answerPath, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answerBytes, err := os.ReadFile(answerPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(answerBytes)), "\n")
	if len(lines) < 4 {
		t.Fatalf("answer file has %d lines, want at least 4; content:\n%s", len(lines), string(answerBytes))
	}
	assertLineContainsAll(t, lines[0], "Beta")
	assertLineContainsAll(t, lines[1], "restricted")
	assertLineContainsAll(t, lines[2], "Mercury", "Earth")
	assertLineContainsAll(t, lines[3], "Green", "Blue")
}

// TestAskUserQuestion3QSingleSelect_TwoOneOne exercises the Question-text active-tab
// detection path fixed in orcha-px0o8/x9li3. auqSpecInterceptor intercepts the
// PreToolUse hook payload that Claude Code fires before the form renders, giving
// the test the real Header + Question + Options from Claude's AUQ tool input. With
// Question populated, paneMatchesQuestionContent uses containsNormalizedText (the
// production-shaped path) rather than the options-only fallback. When the hook
// does not fire, the test falls back to hardcoded specs derived from the prompt's
// verbatim header/question values — either path exercises the Question-text branch.
// Answers [2, 1, 1] mirror the originally reported failure.
func TestAskUserQuestion3QSingleSelect_TwoOneOne(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-3qss"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	// Wire up the AUQ hook interceptor before NewWindow so Claude loads the
	// settings.json that fires on every AskUserQuestion PreToolUse event.
	specsFromHook := auqSpecInterceptor(t, tmpDir)

	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-3qss", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-3qss", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestion3QSingleSelectPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	// Preferred: collect the real QuestionSpec list from the PreToolUse hook
	// payload (Header + Question + Options straight from Claude's tool_input).
	// paneMatchesQuestionContent then receives the actual question text Claude
	// rendered in the pane, so containsNormalizedText is guaranteed to match
	// (orcha-px0o8/x9li3 production-shaped path).
	//
	// Fallback: if Claude Code did not load tmpDir/.claude/settings.json (e.g.
	// because it resolves settings only from the git-root project), the hook
	// does not fire and specs derived from the prompt's verbatim header/question
	// values are used instead. Either path populates Header + Question so
	// paneMatchesQuestionContent exercises the Question-text branch.
	specs := specsFromHook()
	if len(specs) == 0 {
		// Acceptable fallback: this test's scope is TUI keystroke navigation
		// (rt.AnswerQuestion), not hook delivery — hook-delivery verification
		// against the real webapi handler lives in
		// internal/webapi/director_askuserquestion_e2e_test.go (bd orcha-4p046x).
		// The fallback specs are the exact header/question/option values the
		// prompt above instructs Claude to use verbatim, so navigation is
		// unaffected by whether the PreToolUse hook fired.
		t.Logf("AUQ hook payload not received; using prompt-derived fallback specs")
		specs = []QuestionSpec{
			{Header: "Mode", Question: "What is the default mode?", MultiSelect: false, Options: []string{"Permitted", "Denied"}},
			{Header: "Scope", Question: "What is the resume scope?", MultiSelect: false, Options: []string{"Yes", "No"}},
			{Header: "Values", Question: "Which values are accepted?", MultiSelect: false, Options: []string{"all", "localOnly", "none"}},
		}
	} else {
		t.Logf("AUQ specs from hook: %+v", specs)
	}
	if len(specs) != 3 {
		t.Fatalf("expected 3 question specs, got %d: %v", len(specs), specs)
	}

	// Answer [2, 1, 1]: second option for Q0, first for Q1, first for Q2.
	answers := []AnswerEntry{
		{SelectedOptions: []string{specs[0].Options[1]}}, // Q0: option 2
		{SelectedOptions: []string{specs[1].Options[0]}}, // Q1: option 1
		{SelectedOptions: []string{specs[2].Options[0]}}, // Q2: option 1
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion 3Q [2,1,1]: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answerPath := filepath.Join(tmpDir, "answer3q")
	waitForFile(t, ctx, client, tmuxSession, windowName, answerPath, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answerBytes, err := os.ReadFile(answerPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(answerBytes)), "\n")
	if len(lines) < 3 {
		t.Fatalf("answer3q file has %d lines, want at least 3; content:\n%s", len(lines), string(answerBytes))
	}
	assertLineContainsAll(t, lines[0], answers[0].SelectedOptions[0])
	assertLineContainsAll(t, lines[1], answers[1].SelectedOptions[0])
	assertLineContainsAll(t, lines[2], answers[2].SelectedOptions[0])
}

// TestAskUserQuestion4QSingleSelect_CustomMiddle is the integration regression
// test for orcha-qwiho: a 4-question single-select form where the MIDDLE question
// (Q1 / Cadence) is answered with custom text and the final question (Display) was
// previously dropped because the blind Down+Enter after the custom-text commit
// landed on the already-active Storage question.
//
// Answers: [option 1, custom long text, option 2, option 2].
// auqSpecInterceptor captures the real AUQ payload; falls back to prompt-derived
// hardcoded specs when the hook does not fire (same pattern as 3Q test).
// All FOUR answer output lines must be present.
func TestAskUserQuestion4QSingleSelect_CustomMiddle(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-4qcm"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	// Wire up the AUQ hook interceptor before NewWindow (same rationale as 3Q test).
	specsFromHook := auqSpecInterceptor(t, tmpDir)

	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-4qcm", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-4qcm", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestion4QCustomMiddlePrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	// Same preferred/fallback pattern as the 3Q test.
	// Q1 (Cadence): auqSpecInterceptor strips "Other" from the options list so
	// AnswerQuestion reaches the built-in Other text input via len(spec.Options)+1.
	// The fallback omits "Other" from the Cadence options for the same reason.
	specs := specsFromHook()
	if len(specs) == 0 {
		// Acceptable fallback: this test's scope is TUI keystroke navigation
		// (rt.AnswerQuestion), not hook delivery — hook-delivery verification
		// against the real webapi handler lives in
		// internal/webapi/director_askuserquestion_e2e_test.go (bd orcha-4p046x).
		// The fallback specs are the exact header/question/option values the
		// prompt above instructs Claude to use verbatim, so navigation is
		// unaffected by whether the PreToolUse hook fired.
		t.Logf("AUQ hook payload not received; using prompt-derived fallback specs")
		specs = []QuestionSpec{
			{Header: "Detection", Question: "What is the detection method?", MultiSelect: false, Options: []string{"Automatic", "Manual"}},
			{Header: "Cadence", Question: "What is the cadence?", MultiSelect: false, Options: []string{"Daily", "Weekly"}},
			{Header: "Storage", Question: "Where is data stored?", MultiSelect: false, Options: []string{"Local", "Cloud"}},
			{Header: "Display", Question: "What is the display position?", MultiSelect: false, Options: []string{"Header", "Footer"}},
		}
	} else {
		t.Logf("AUQ specs from hook: %+v", specs)
	}
	if len(specs) != 4 {
		t.Fatalf("expected 4 question specs, got %d: %v", len(specs), specs)
	}

	const customCadenceText = "every 3 days for automated pipeline runs"
	answers := []AnswerEntry{
		{SelectedOptions: []string{specs[0].Options[0]}},             // Q0 Detection: first option
		{SelectedOptions: []string{}, CustomText: customCadenceText}, // Q1 Cadence: custom text
		{SelectedOptions: []string{specs[2].Options[1]}},             // Q2 Storage: second option
		{SelectedOptions: []string{specs[3].Options[1]}},             // Q3 Display: second option
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion 4Q custom-middle [1,custom,2,2]: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answerPath := filepath.Join(tmpDir, "answer4q")
	waitForFile(t, ctx, client, tmuxSession, windowName, answerPath, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answerBytes, err := os.ReadFile(answerPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(answerBytes)), "\n")
	// All four questions must be answered; the last line (Display) was previously
	// dropped due to the blind Down+Enter consuming the Storage question's input.
	if len(lines) < 4 {
		t.Fatalf("answer4q has %d lines, want at least 4 (all questions answered); content:\n%s", len(lines), string(answerBytes))
	}
	assertLineContainsAll(t, lines[0], answers[0].SelectedOptions[0])
	// Q1 (custom text): Claude echoes the typed text into the file; verify key
	// words from customCadenceText appear on this line.
	assertLineContainsAll(t, lines[1], "every", "3", "days")
	assertLineContainsAll(t, lines[2], answers[2].SelectedOptions[0])
	assertLineContainsAll(t, lines[3], answers[3].SelectedOptions[0])
}

// TestAskUserQuestion3QSingleSelect_TwoOneTwo is the integration regression test
// for orcha-n7nfp: a 3-question single-select form where EVERY option has a
// description field and NO preview (description layout), with answers [2,1,2].
// Without the cursor-wait fix, Enter races the async cursor render on 2.1.193
// and all three questions record option 1 (the previously-focused default).
// auqSpecInterceptor captures the real AUQ payload; falls back to prompt-derived
// hardcoded specs (same pattern as 3Q test). Asserts option 2 on Q0, option 1
// on Q1, option 2 on Q2.
func TestAskUserQuestion3QSingleSelect_TwoOneTwo(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-3q212"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	specsFromHook := auqSpecInterceptor(t, tmpDir)

	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-3q212", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-3q212", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestion3QAllDescriptionsPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	// Preferred: real specs from the PreToolUse hook payload (all-descriptions form
	// → description layout → exercises the cursor-wait path).
	// Fallback: prompt-derived specs matching the verbatim header/question values.
	specs := specsFromHook()
	if len(specs) == 0 {
		// Acceptable fallback: this test's scope is TUI keystroke navigation
		// (rt.AnswerQuestion), not hook delivery — hook-delivery verification
		// against the real webapi handler lives in
		// internal/webapi/director_askuserquestion_e2e_test.go (bd orcha-4p046x).
		// The fallback specs are the exact header/question/option values the
		// prompt above instructs Claude to use verbatim, so navigation is
		// unaffected by whether the PreToolUse hook fired.
		t.Logf("AUQ hook payload not received; using prompt-derived fallback specs")
		specs = []QuestionSpec{
			{Header: "Format", Question: "What is the output format?", MultiSelect: false, Options: []string{"JSON", "YAML"}},
			{Header: "Mode", Question: "What is the processing mode?", MultiSelect: false, Options: []string{"Batch", "Stream"}},
			{Header: "Level", Question: "What is the verbosity level?", MultiSelect: false, Options: []string{"Quiet", "Verbose"}},
		}
	} else {
		t.Logf("AUQ specs from hook: %+v", specs)
	}
	if len(specs) != 3 {
		t.Fatalf("expected 3 question specs, got %d: %v", len(specs), specs)
	}

	// Answer [2, 1, 2]: second option for Q0, first for Q1, second for Q2.
	// Without the cursor-wait fix, answers record as [1,1,1] due to async cursor race.
	answers := []AnswerEntry{
		{SelectedOptions: []string{specs[0].Options[1]}}, // Q0: option 2
		{SelectedOptions: []string{specs[1].Options[0]}}, // Q1: option 1
		{SelectedOptions: []string{specs[2].Options[1]}}, // Q2: option 2
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion 3Q [2,1,2]: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	answerPath := filepath.Join(tmpDir, "answer3qdesc")
	waitForFile(t, ctx, client, tmuxSession, windowName, answerPath, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	answerBytes, err := os.ReadFile(answerPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", answerPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(answerBytes)), "\n")
	if len(lines) < 3 {
		t.Fatalf("answer3qdesc file has %d lines, want at least 3; content:\n%s", len(lines), string(answerBytes))
	}
	assertLineContainsAll(t, lines[0], answers[0].SelectedOptions[0]) // Q0: option 2
	assertLineContainsAll(t, lines[1], answers[1].SelectedOptions[0]) // Q1: option 1
	assertLineContainsAll(t, lines[2], answers[2].SelectedOptions[0]) // Q2: option 2
}

// askUserQuestion4QMultiSelectAllFourPrompt produces a 4-question form:
// Q0 plain single-select, Q1 single-select answered via custom text, Q2 (NON-FINAL)
// a multi-select with FOUR DESCRIBED options (every option carries a description,
// no preview, forcing the description layout), Q3 plain single-select. Used by
// TestAskUserQuestion4Q_MultiSelectAllFourDescribedNonFinal (orcha-x1i57) to
// reproduce the reported bug: selecting all four Q2 checkboxes reached Claude
// with only options 2 and 4 because the multi-select toggle path never waited
// for the observed ❯ cursor before pressing the toggle Enter.
const askUserQuestion4QMultiSelectAllFourPrompt = `I'm testing AskUserQuestions and writing to this folder.
Ask me exactly 4 questions via AskUserQuestions, using these exact header and question values:
1/ header: "Format", question: "What is the output format?", single-select radio options: JSON, YAML
2/ header: "Cadence", question: "What is the cadence?", single-select radio options: Daily, Weekly — include an Other free-text option so users can type custom cadence
3/ header: "Planets", question: "Which planets should be included?", multi-select checkboxes where EVERY option has a description (use the description field, not preview): Mercury (description: "Closest planet to the sun"), Venus (description: "Second planet from the sun"), Earth (description: "Third planet from the sun"), Mars (description: "Fourth planet from the sun")
4/ header: "Confirm", question: "Do you want to proceed?", single-select radio options: Yes, No
Do not write any files; just wait after I answer.`

// claudeJSONLLine and claudeJSONLContentBlock are minimal shapes for reading
// the raw Claude Code transcript directly, mirroring the JSONL schema already
// used elsewhere in this codebase (see internal/conversation/jsonl.go and the
// literal payload fixtures in internal/webapi/director_test.go). Reading the
// JSONL transcript directly (rather than trusting a file Claude writes itself)
// is required by orcha-x1i57's acceptance criteria: Claude's own restatement
// of an answer could mask a selection that was corrupted before it ever
// reached the model.
type claudeJSONLLine struct {
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeJSONLContentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

// claudeJSONLContentText extracts the plain-text body of a tool_result content
// block; Claude Code writes it as either a bare string or an array of
// {"type":"text","text":"..."} blocks.
func claudeJSONLContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var sb strings.Builder
		for _, b := range blocks {
			if b.Type == "text" {
				sb.WriteString(b.Text)
			}
		}
		return sb.String()
	}
	return ""
}

// findAskUserQuestionToolUseID scans the Claude JSONL transcript for tmpDir's
// project directory for an AskUserQuestion tool_use block and returns its ID.
func findAskUserQuestionToolUseID(t *testing.T, tmpDir string) (string, bool) {
	t.Helper()
	found := ""
	ok := forEachClaudeJSONLBlock(t, tmpDir, func(b claudeJSONLContentBlock) bool {
		if b.Type == "tool_use" && b.Name == "AskUserQuestion" {
			found = b.ID
			return true
		}
		return false
	})
	return found, ok
}

// findAskUserQuestionToolResultContent scans the Claude JSONL transcript for
// the tool_result matching toolUseID and returns its extracted text content.
func findAskUserQuestionToolResultContent(t *testing.T, tmpDir, toolUseID string) (string, bool) {
	t.Helper()
	found := ""
	ok := forEachClaudeJSONLBlock(t, tmpDir, func(b claudeJSONLContentBlock) bool {
		if b.Type == "tool_result" && b.ToolUseID == toolUseID {
			found = claudeJSONLContentText(b.Content)
			return true
		}
		return false
	})
	return found, ok
}

// forEachClaudeJSONLBlock reads every .jsonl transcript file in tmpDir's
// Claude project directory and calls match on each content block across every
// line, in file order. It returns true (short-circuiting) as soon as match
// returns true.
func forEachClaudeJSONLBlock(t *testing.T, tmpDir string, match func(claudeJSONLContentBlock) bool) bool {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	dir := conversation.ClaudeProjectDir(home, tmpDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var evt claudeJSONLLine
			if json.Unmarshal([]byte(line), &evt) != nil || len(evt.Message.Content) == 0 {
				continue
			}
			var blocks []claudeJSONLContentBlock
			if json.Unmarshal(evt.Message.Content, &blocks) != nil {
				continue
			}
			for _, b := range blocks {
				if match(b) {
					return true
				}
			}
		}
	}
	return false
}

func waitForAskUserQuestionToolUseID(t *testing.T, tmpDir string, timeout time.Duration) string {
	t.Helper()
	var id string
	pollUntil(t, timeout, func() (bool, string) {
		if found, ok := findAskUserQuestionToolUseID(t, tmpDir); ok {
			id = found
			return true, ""
		}
		return false, "AskUserQuestion tool_use not yet found in Claude JSONL transcript"
	})
	return id
}

func waitForAskUserQuestionToolResultContent(t *testing.T, tmpDir, toolUseID string, timeout time.Duration) string {
	t.Helper()
	var content string
	pollUntil(t, timeout, func() (bool, string) {
		if found, ok := findAskUserQuestionToolResultContent(t, tmpDir, toolUseID); ok {
			content = found
			return true, ""
		}
		return false, "tool_result for " + toolUseID + " not yet found in Claude JSONL transcript"
	})
	return content
}

// claudeJSONLToolResultLine captures the top-level toolUseResult object that
// Claude Code writes alongside a tool_result content block, mirroring
// internal/webapi/director.go's askUserQuestionToolResultEnv.ToolUseResult
// shape. It is a distinct type from claudeJSONLLine because toolUseResult is
// a sibling of "message" at the JSONL line's top level, not nested inside
// message.content.
type claudeJSONLToolResultLine struct {
	Message struct {
		Content []struct {
			Type      string `json:"type"`
			ToolUseID string `json:"tool_use_id"`
		} `json:"content"`
	} `json:"message"`
	ToolUseResult struct {
		Answers map[string]string `json:"answers"`
	} `json:"toolUseResult"`
}

// findAskUserQuestionToolUseResultAnswers scans the Claude JSONL transcript
// for tmpDir's project directory for the line carrying the tool_result for
// toolUseID and returns its raw toolUseResult.answers map — the
// version-stable, question-text-keyed source AnswerQuestion's post-submit
// verification prefers (see resolveAUQAnswersFromToolUseResult in
// internal/webapi/director.go). Reading this directly (not a file Claude
// writes itself, and not the human-facing prose tool_result content) is
// required by bd orcha-ond4xu AC10: it must reflect exactly what Claude Code
// persisted for the multi-select-plus-custom-text answer, not Claude's own
// restatement of it.
func findAskUserQuestionToolUseResultAnswers(t *testing.T, tmpDir, toolUseID string) (map[string]string, bool) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, false
	}
	dir := conversation.ClaudeProjectDir(home, tmpDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var evt claudeJSONLToolResultLine
			if json.Unmarshal([]byte(line), &evt) != nil {
				continue
			}
			if evt.ToolUseResult.Answers == nil {
				continue
			}
			for _, c := range evt.Message.Content {
				if c.Type == "tool_result" && c.ToolUseID == toolUseID {
					return evt.ToolUseResult.Answers, true
				}
			}
		}
	}
	return nil, false
}

func waitForAskUserQuestionToolUseResultAnswers(t *testing.T, tmpDir, toolUseID string, timeout time.Duration) map[string]string {
	t.Helper()
	var answers map[string]string
	pollUntil(t, timeout, func() (bool, string) {
		if found, ok := findAskUserQuestionToolUseResultAnswers(t, tmpDir, toolUseID); ok {
			answers = found
			return true, ""
		}
		return false, "toolUseResult.answers for " + toolUseID + " not yet found in Claude JSONL transcript"
	})
	return answers
}

// TestAskUserQuestion4Q_MultiSelectAllFourDescribedNonFinal is the integration
// regression test for orcha-x1i57: a user reported that a four-option
// multi-select AskUserQuestion, submitted with all four boxes checked, reached
// Claude with only options 2 and 4 selected — the tmux keyboard driver
// corrupted the answer because the observed-cursor wait added for single-select
// description layouts (orcha-n7nfp) lived under an `if !spec.MultiSelect` guard
// and so never protected the multi-select toggle-Enter path.
//
// This test drives a 4-question form where Q1 is answered via custom text and
// Q2 (NON-FINAL) is a multi-select with FOUR DESCRIBED options, selecting all
// four. It asserts against the raw persisted Claude JSONL tool_result — not a
// file Claude writes itself — so a corrupted selection cannot be masked by
// Claude's own restatement of the answer. All four option labels must appear,
// in the order they were selected.
func TestAskUserQuestion4Q_MultiSelectAllFourDescribedNonFinal(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-4qms"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	specsFromHook := auqSpecInterceptor(t, tmpDir)

	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-4qms", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-4qms", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestion4QMultiSelectAllFourPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	specs := specsFromHook()
	if len(specs) == 0 {
		// Acceptable fallback: this test's scope is TUI keystroke navigation
		// (rt.AnswerQuestion), not hook delivery — hook-delivery verification
		// against the real webapi handler lives in
		// internal/webapi/director_askuserquestion_e2e_test.go (bd orcha-4p046x).
		// The fallback specs are the exact header/question/option values the
		// prompt above instructs Claude to use verbatim, so navigation is
		// unaffected by whether the PreToolUse hook fired.
		t.Logf("AUQ hook payload not received; using prompt-derived fallback specs")
		specs = []QuestionSpec{
			{Header: "Format", Question: "What is the output format?", MultiSelect: false, Options: []string{"JSON", "YAML"}},
			{Header: "Cadence", Question: "What is the cadence?", MultiSelect: false, Options: []string{"Daily", "Weekly"}},
			{Header: "Planets", Question: "Which planets should be included?", MultiSelect: true, Options: []string{"Mercury", "Venus", "Earth", "Mars"}},
			{Header: "Confirm", Question: "Do you want to proceed?", MultiSelect: false, Options: []string{"Yes", "No"}},
		}
	} else {
		t.Logf("AUQ specs from hook: %+v", specs)
	}
	if len(specs) != 4 {
		t.Fatalf("expected 4 question specs, got %d: %v", len(specs), specs)
	}

	const customCadenceText = "every 5 days for the batch export job"
	allFourPlanets := append([]string{}, specs[2].Options...)
	answers := []AnswerEntry{
		{SelectedOptions: []string{specs[0].Options[0]}},
		{SelectedOptions: []string{}, CustomText: customCadenceText},
		{SelectedOptions: allFourPlanets},
		{SelectedOptions: []string{specs[3].Options[0]}},
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion 4Q multi-select-all-four: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	toolUseID := waitForAskUserQuestionToolUseID(t, tmpDir, 60*time.Second)
	resultContent := waitForAskUserQuestionToolResultContent(t, tmpDir, toolUseID, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	lastIdx := -1
	for _, opt := range allFourPlanets {
		idx := strings.Index(resultContent, opt)
		if idx < 0 {
			t.Fatalf("persisted tool_result missing selected planet %q; content:\n%s", opt, resultContent)
		}
		if idx <= lastIdx {
			t.Fatalf("persisted tool_result options out of order (expected %v in order); content:\n%s", allFourPlanets, resultContent)
		}
		lastIdx = idx
	}
}

// TestAnswerQuestionMultiSelectCustomTextLive is the live, env-gated
// counterpart of TestAnswerQuestionMultiSelectCustomTextNonFinal /
// ...Final (bd orcha-ond4xu AC10): it drives a real two-question form
// through the installed Claude Code TUI — Q0 (NON-FINAL) multi-select with an
// authored option plus custom text, Q1 (FINAL) multi-select with an authored
// option plus custom text — via Runtime.AnswerQuestion, then asserts against
// the raw persisted Claude JSONL toolUseResult.answers map (not a file Claude
// writes itself, and not Claude's own prose restatement) that BOTH the
// authored selection and the exact custom text survive for each question.
func TestAnswerQuestionMultiSelectCustomTextLive(t *testing.T) {
	if os.Getenv("TEST_CLAUDE_QUESTIONS") == "" {
		t.Skip("set TEST_CLAUDE_QUESTIONS=1 to run AskUserQuestion integration test")
	}

	client := newIsolatedTmuxClientForInteg(t)
	ctx := context.Background()

	const tmuxSession = "orcha-auq-2qmsct"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	tmpDir := t.TempDir()
	specsFromHook := auqSpecInterceptor(t, tmpDir)

	windowName, err := client.NewWindow(ctx, tmuxSession, "claude-auq-2qmsct", tmpDir, []string{"claude", "--dangerously-skip-permissions", "--model=sonnet"}, nil)
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	rt := NewRuntime(store, client, reg, tmuxSession, tmpDir, "", nil)
	rt.readyFn = func(context.Context, string) error { return nil }

	sess, err := store.Create(ctx, "claude", false, "auq-2qmsct", windowName)
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	waitForClaudeInputPrompt(t, ctx, client, tmuxSession, windowName, 30*time.Second)

	if err := client.SendPrompt(ctx, tmuxSession, windowName, askUserQuestion2QMultiSelectCustomTextPrompt); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	waitForAskUserQuestionForm(t, ctx, rt, client, tmuxSession, windowName, sess.ID, 60*time.Second)

	specs := specsFromHook()
	if len(specs) == 0 {
		t.Logf("AUQ hook payload not received; using prompt-derived fallback specs")
		specs = []QuestionSpec{
			{Header: "Colors", Question: "Which colors do you like?", MultiSelect: true, Options: []string{"Red", "Green", "Blue"}},
			{Header: "Fruits", Question: "Which fruits do you like?", MultiSelect: true, Options: []string{"Apple", "Banana", "Cherry"}},
		}
	} else {
		t.Logf("AUQ specs from hook: %+v", specs)
	}
	if len(specs) != 2 {
		t.Fatalf("expected 2 question specs, got %d: %v", len(specs), specs)
	}

	const q0Custom = "Purple"
	const q1Custom = "Mango"
	answers := []AnswerEntry{
		{SelectedOptions: []string{specs[0].Options[0]}, CustomText: q0Custom},
		{SelectedOptions: []string{specs[1].Options[0]}, CustomText: q1Custom},
	}
	if err := rt.AnswerQuestion(ctx, sess.ID, specs, answers); err != nil {
		if pane, captureErr := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines); captureErr == nil {
			t.Logf("pane after AnswerQuestion failure:\n%s", pane)
		}
		t.Fatalf("AnswerQuestion multi-select custom text: %v", err)
	}
	assertNoAskUserQuestionSubmitPrompt(t, ctx, client, tmuxSession, windowName)

	toolUseID := waitForAskUserQuestionToolUseID(t, tmpDir, 60*time.Second)
	rawAnswers := waitForAskUserQuestionToolUseResultAnswers(t, tmpDir, toolUseID, 120*time.Second)
	waitForClaudeIdle(t, ctx, client, tmuxSession, windowName, 120*time.Second)

	got0, ok := rawAnswers[specs[0].Question]
	if !ok {
		t.Fatalf("toolUseResult.answers missing entry for Q0 (%q); answers: %+v", specs[0].Question, rawAnswers)
	}
	if !strings.Contains(got0, specs[0].Options[0]) || !strings.Contains(got0, q0Custom) {
		t.Errorf("Q0 answers[%q] = %q, want it to contain both %q and %q", specs[0].Question, got0, specs[0].Options[0], q0Custom)
	}

	got1, ok := rawAnswers[specs[1].Question]
	if !ok {
		t.Fatalf("toolUseResult.answers missing entry for Q1 (%q); answers: %+v", specs[1].Question, rawAnswers)
	}
	if !strings.Contains(got1, specs[1].Options[0]) || !strings.Contains(got1, q1Custom) {
		t.Errorf("Q1 answers[%q] = %q, want it to contain both %q and %q", specs[1].Question, got1, specs[1].Options[0], q1Custom)
	}
}

// TestAnswerQuestionMultiSelectCustomTextPreviewNotesGuard verifies the
// narrowed guard: a multiSelect question paired with non-empty trimmed
// CustomText still returns an error — now ErrAskUserQuestionCustomTextRowUnavailable
// — when the captured pane is the preview/notes layout, which has no
// free-text row at all. This replaces TestAnswerQuestionMultiSelectCustomTextGuard,
// whose blanket-guard behavior no longer exists: ordinary numbered/description
// multi-select layouts are now driven to completion instead (see
// TestAnswerQuestionMultiSelectCustomTextNonFinal / ...Final below).
func TestAnswerQuestionMultiSelectCustomTextPreviewNotesGuard(t *testing.T) {
	const previewPane = "Layout\nWhich layout should we use?\n" +
		"❯ Grid  |  preview: a multi-line ASCII grid mockup\n" +
		"  List  |  preview: a multi-line ASCII list mockup\n\n" +
		"n to add notes\n"

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab, no active question
			previewPane,
			previewPane, // capture inside the custom-text block
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)
	ctx := context.Background()

	sess, err := store.Create(ctx, "claude", false, "guard-test", "win1")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: true, Options: []string{"Grid", "List"}, Question: "Which layout should we use?"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"Grid"}, CustomText: "some extra text"},
	}

	err = rt.AnswerQuestion(ctx, sess.ID, specs, answers)
	if !errors.Is(err, ErrAskUserQuestionCustomTextRowUnavailable) {
		t.Fatalf("want ErrAskUserQuestionCustomTextRowUnavailable, got %v", err)
	}

	// The selected option ("Grid") is still driven normally before the error;
	// only the custom-text step must send zero navigation keys, and in
	// particular must never open the notes affordance ("n") — that affordance
	// does not support multi-select.
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	for _, k := range namedKeys {
		if k == "n" || k == "Down" {
			t.Fatalf("must not navigate toward the notes affordance for a multi-select question; got named keys %v", namedKeys)
		}
	}
}

// TestAnswerQuestionMultiSelectCustomTextNonFinal covers AC1-AC3: an ordinary
// (non-preview/notes) multi-select question answered with both a selected
// option and non-empty CustomText is driven to completion without error, and
// the exact key sequence for the custom-text step is Down× (to the built-in
// custom row), Enter (open), [literal text], Down, Enter — with no Enter
// between the literal send and the Down (typing itself auto-checks the
// custom row on Claude Code v2.1.233+; a follow-up Enter would toggle it back
// off). This is a NON-FINAL question, so after the trailing Down+Enter the
// driver must detect the next question's content and continue driving it.
func TestAnswerQuestionMultiSelectCustomTextNonFinal(t *testing.T) {
	const q0Pane = "Which apply?\n1. A\n2. B\n3. C\n"
	const q0OpenedPane = "Which apply?\nType your custom answer:\n> \n"
	const q0CheckedPane = "Which apply?\n1. A\n2. B\n3. C\n4. [x] extra\n"
	const q1ContentPane = "Confirm?\n❯ Only\n"

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab, no active question
			q0Pane,                       // Q0 selectPrePane for option A (idx 0)
			q0Pane,                       // Q0 openPane before the custom-text block
			q0OpenedPane,                 // waitForPaneChange poll after Enter opens the field
			q0CheckedPane,                // waitForCheckboxChecked poll — option 4 now checked
			q0CheckedPane,                // navPane capture before the trailing Down
			q1ContentPane,                // waitForNextQuestionContent poll — Q1 now active
			q1ContentPane,                // Q1 selectPrePane for option "Only"
			q1ContentPane,                // pre-Right capture on the final question
			testFinalSubmitTabPane,
			testAskUserQuestionIdlePane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "multiselect-customtext-nonfinal", "win1")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: true, Options: []string{"A", "B", "C"}, Question: "Which apply?"},
		{MultiSelect: false, Options: []string{"Only"}, Question: "Confirm?"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A"}, CustomText: "extra"},
		{SelectedOptions: []string{"Only"}},
	}

	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"Enter", "Down", "Down", "Down", "Enter", "Down", "Enter", "Enter", "Right", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("named keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "extra" {
		t.Errorf("literal texts = %v, want [\"extra\"]", literalTexts)
	}
}

// TestAnswerQuestionMultiSelectCustomTextFinal is the FINAL-question
// counterpart of TestAnswerQuestionMultiSelectCustomTextNonFinal (AC1-AC3):
// after the trailing Down+Enter of the custom-text step, the driver must
// detect that this was the last question and drain the review/submit screen
// rather than falling through to the shared Right-based advance.
func TestAnswerQuestionMultiSelectCustomTextFinal(t *testing.T) {
	const q0Pane = "Which apply?\n1. A\n2. B\n3. C\n"
	const q0OpenedPane = "Which apply?\nType your custom answer:\n> \n"
	const q0CheckedPane = "Which apply?\n1. A\n2. B\n3. C\n4. [x] extra\n"

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab, no active question
			q0Pane,                       // selectPrePane for option A (idx 0)
			q0Pane,                       // openPane before the custom-text block
			q0OpenedPane,                 // waitForPaneChange poll after Enter opens the field
			q0CheckedPane,                // waitForCheckboxChecked poll — option 4 now checked
			q0CheckedPane,                // navPane capture before the trailing Down
			testAskUserQuestionIdlePane,  // drainAskUserQuestionSubmit's initial capture
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "multiselect-customtext-final", "win1")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: true, Options: []string{"A", "B", "C"}, Question: "Which apply?"},
	}
	answers := []AnswerEntry{
		{SelectedOptions: []string{"A"}, CustomText: "extra"},
	}

	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// No Enter between the literal send and the Down (AC2): typing auto-checks
	// the custom row on Claude Code v2.1.233+, so a follow-up Enter there would
	// toggle it back off.
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"Enter", "Down", "Down", "Down", "Enter", "Down", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("named keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "extra" {
		t.Errorf("literal texts = %v, want [\"extra\"]", literalTexts)
	}
}

// TestAnswerQuestionPreviewNotesLayoutCustomTextNonFinal is the fast
// unit-level regression test for orcha-efjpzo: on a single-select question
// whose options carry a preview string, Claude Code renders the preview/notes
// TUI layout (side-by-side preview box, no free-text row, "n to add notes"
// footer affordance). Before this card, AnswerQuestion refused any CustomText
// on this layout with an HTTP-500-triggering error (orcha-9mwws's guard).
// This test verifies the replacement: the driver presses "n" to open the
// notes input, types the literal CustomText, presses Enter to commit, sends
// no Down keypress, and — since this is a NON-FINAL question — detects the
// TUI's auto-advance to the next question and continues driving it (here, a
// plain numbered single-select) through to submission.
func TestAnswerQuestionPreviewNotesLayoutCustomTextNonFinal(t *testing.T) {
	const q0PreviewPane = "Layout\nWhich layout should we use?\n" +
		"❯ Grid  |  preview: a multi-line ASCII grid mockup\n" +
		"  List  |  preview: a multi-line ASCII list mockup\n\n" +
		"n to add notes\n"
	const q0NotesOpenPane = "Layout\nWhich layout should we use?\n\nType your note:\n> \n"
	const q1ContentPane = "Theme\nWhich theme should we use?\n1. Light\n2. Dark\n"

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab, no active question
			q0PreviewPane,
			q0NotesOpenPane,
			q1ContentPane, // postOpenSig poll: notes committed, TUI already advanced
			q1ContentPane, // explicit notesPane capture
			q1ContentPane, // Q1 selectPrePane
			testFinalSubmitTabPane,
			testAskUserQuestionIdlePane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "notes-nonfinal", "win1")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Grid", "List"}, Question: "Which layout should we use?"},
		{MultiSelect: false, Options: []string{"Light", "Dark"}, Question: "Which theme should we use?"},
	}
	answers := []AnswerEntry{
		{CustomText: "prefer grid layout"},
		{SelectedOptions: []string{"Light"}},
	}

	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Q0 (preview/notes, notes path): n (open notes), [literal text], Enter (commit) — no Down.
	// Q1 (plain numbered): 1 (select Light by number).
	// Final: Enter (submit).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"n", "Enter", "1", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("named keys = %v, want %v", namedKeys, wantNamed)
	}
	for _, k := range namedKeys {
		if k == "Down" {
			t.Fatalf("notes path must never send Down; got named keys %v", namedKeys)
		}
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "prefer grid layout" {
		t.Errorf("literal texts = %v, want [\"prefer grid layout\"]", literalTexts)
	}
}

// TestAnswerQuestionPreviewNotesLayoutCustomTextFinal covers the same notes
// path as TestAnswerQuestionPreviewNotesLayoutCustomTextNonFinal for the LAST
// question in the form: after committing the note, the TUI has advanced
// straight to the review/submit screen, and the driver must detect that and
// drain the submission rather than pressing Right.
func TestAnswerQuestionPreviewNotesLayoutCustomTextFinal(t *testing.T) {
	const q0PreviewPane = "Layout\nWhich layout should we use?\n" +
		"❯ Grid  |  preview: a multi-line ASCII grid mockup\n" +
		"  List  |  preview: a multi-line ASCII list mockup\n\n" +
		"n to add notes\n"
	const q0NotesOpenPane = "Layout\nWhich layout should we use?\n\nType your note:\n> \n"
	const q0NotesCommittedPane = "Layout\nWhich layout should we use?\n\n(note recorded)\n"
	const reviewPane = "Ready to submit your answers?\n"

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	fr.seqResp = map[string][]string{
		"capture-pane": {
			"\x00ERR:normalization skip", // normalization check — not submit-tab, no active question
			q0PreviewPane,
			q0NotesOpenPane,
			q0NotesCommittedPane,
			reviewPane, // explicit notesPane capture — TUI advanced straight to review
			reviewPane, // drainAskUserQuestionSubmit's initial capture
			testAskUserQuestionIdlePane,
		},
	}
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "notes-final", "win1")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	specs := []QuestionSpec{
		{MultiSelect: false, Options: []string{"Grid", "List"}, Question: "Which layout should we use?"},
	}
	answers := []AnswerEntry{
		{CustomText: "go with grid"},
	}

	if err := rt.AnswerQuestion(context.Background(), sess.ID, specs, answers); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Notes path: n (open notes), [literal text], Enter (commit) — no Down.
	// Then the driver observes the review screen directly and drains it with
	// the confirmation Enter (no Right is sent).
	namedKeys := collectSendKeysCalls(fr.calledWith("send-keys"))
	wantNamed := []string{"n", "Enter", "Enter"}
	if !slicesEqual(namedKeys, wantNamed) {
		t.Errorf("named keys = %v, want %v", namedKeys, wantNamed)
	}

	var literalTexts []string
	for _, call := range fr.calledWith("send-keys") {
		if text, ok := extractSendKeysText(call); ok {
			literalTexts = append(literalTexts, text)
		}
	}
	if len(literalTexts) != 1 || literalTexts[0] != "go with grid" {
		t.Errorf("literal texts = %v, want [\"go with grid\"]", literalTexts)
	}
}

func waitForClaudeInputPrompt(t *testing.T, ctx context.Context, client capturePaneClient, session, window string, timeout time.Duration) {
	t.Helper()
	pollUntil(t, timeout, func() (bool, string) {
		pane, err := client.CapturePane(ctx, session, window, pendingPromptCaptureLines)
		if err != nil {
			return false, "CapturePane: " + err.Error()
		}
		if strings.Contains(pane, "❯") || strings.Contains(pane, ">") {
			return true, ""
		}
		return false, pane
	})
}

func waitForAskUserQuestionForm(t *testing.T, ctx context.Context, rt *Runtime, client capturePaneClient, tmuxSession, windowName, sessionID string, timeout time.Duration) {
	t.Helper()
	pollUntil(t, timeout, func() (bool, string) {
		ok, err := rt.DetectAskUserQuestionForm(ctx, sessionID)
		if err != nil {
			return false, "DetectAskUserQuestionForm: " + err.Error()
		}
		if ok {
			return true, ""
		}
		pane, err := client.CapturePane(ctx, tmuxSession, windowName, pendingPromptCaptureLines)
		if err != nil {
			return false, "AskUserQuestion form not detected; CapturePane: " + err.Error()
		}
		return false, "AskUserQuestion form not detected; pane:\n" + pane
	})
}

func assertNoAskUserQuestionSubmitPrompt(t *testing.T, ctx context.Context, client capturePaneClient, session, window string) {
	t.Helper()
	pane, err := client.CapturePane(ctx, session, window, pendingPromptCaptureLines)
	if err != nil {
		t.Fatalf("CapturePane after AnswerQuestion: %v", err)
	}
	if paneLooksLikeAskUserQuestionReviewSubmit(pane) {
		t.Fatalf("AskUserQuestion review-submit prompt still active after AnswerQuestion:\n%s", pane)
	}
}

func waitForClaudeIdle(t *testing.T, ctx context.Context, client capturePaneClient, session, window string, timeout time.Duration) {
	t.Helper()
	pollUntil(t, timeout, func() (bool, string) {
		pane, err := client.CapturePane(ctx, session, window, pendingPromptCaptureLines)
		if err != nil {
			return false, "CapturePane: " + err.Error()
		}
		// Claude is working while "esc to interrupt" appears in the status line.
		if strings.Contains(pane, "esc to interrupt)") {
			return false, pane
		}
		return true, ""
	})
}

func waitForFile(t *testing.T, ctx context.Context, client capturePaneClient, session, window, path string, timeout time.Duration) {
	t.Helper()
	pollUntil(t, timeout, func() (bool, string) {
		if _, err := os.Stat(path); err == nil {
			return true, ""
		} else if !os.IsNotExist(err) {
			return false, "Stat: " + err.Error()
		}
		pane, err := client.CapturePane(ctx, session, window, pendingPromptCaptureLines)
		if err != nil {
			return false, path + " does not exist; CapturePane: " + err.Error()
		}
		return false, path + " does not exist; pane:\n" + pane
	})
}

type capturePaneClient interface {
	CapturePane(ctx context.Context, session, window string, lastN int) (string, error)
}

func pollUntil(t *testing.T, timeout time.Duration, fn func() (bool, string)) {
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

func assertLineContainsAll(t *testing.T, line string, needles ...string) {
	t.Helper()
	lowerLine := strings.ToLower(line)
	for _, needle := range needles {
		if !strings.Contains(lowerLine, strings.ToLower(needle)) {
			t.Fatalf("line %q does not contain %q", line, needle)
		}
	}
}

// auqSpecInterceptor starts a minimal HTTP server that receives the AskUserQuestion
// PreToolUse hook payload from Claude Code and extracts the real QuestionSpec list
// from tool_input.questions. It writes tmpDir/.claude/settings.json before the
// test calls NewWindow, so Claude loads the hook configuration at startup.
//
// The PreToolUse hook fires when Claude invokes AskUserQuestion — before the TUI
// form renders — so by the time waitForAskUserQuestionForm returns the payload has
// already arrived. Call the returned getter immediately after to collect the specs.
//
// This mirrors the production flow (orcha hook pretooluse → daemon →
// convStore.FindPendingAskUserQuestionID) without requiring a running daemon:
// a curl-based hook command forwards the raw Claude Code hook payload directly to
// the test server, and the server extracts QuestionSpec with the real Header,
// Question, and Options that Claude put in the tool input. With Question non-empty,
// paneMatchesQuestionContent takes the containsNormalizedText(pane, spec.Question)
// branch (the production-shaped path fixed in orcha-px0o8/x9li3), and because
// spec.Question IS the text Claude rendered in the pane the match is guaranteed.
//
// Options with label "other" (case-insensitive) are excluded: the Claude Code TUI
// appends a built-in Other text input unconditionally after the listed options, and
// AnswerQuestion reaches it via len(spec.Options)+1, so an explicit "Other" label
// must not be counted among spec.Options.
func auqSpecInterceptor(t *testing.T, tmpDir string) func() []QuestionSpec {
	t.Helper()

	ch := make(chan []QuestionSpec, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/pretooluse", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ToolInput struct {
				Questions []struct {
					Header      string `json:"header"`
					Question    string `json:"question"`
					MultiSelect bool   `json:"multiSelect"`
					Options     []struct {
						Label string `json:"label"`
					} `json:"options"`
				} `json:"questions"`
			} `json:"tool_input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		specs := make([]QuestionSpec, 0, len(body.ToolInput.Questions))
		for _, q := range body.ToolInput.Questions {
			var opts []string
			for _, o := range q.Options {
				if strings.EqualFold(o.Label, "other") {
					continue
				}
				opts = append(opts, o.Label)
			}
			specs = append(specs, QuestionSpec{
				Header:      q.Header,
				Question:    q.Question,
				MultiSelect: q.MultiSelect,
				Options:     opts,
			})
		}
		select {
		case ch <- specs:
		default:
		}
		w.WriteHeader(http.StatusOK)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("auqSpecInterceptor: listen: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	port := ln.Addr().(*net.TCPAddr).Port

	// Write .claude/settings.json so Claude fires the PreToolUse hook on every
	// AskUserQuestion tool call. The hook command pipes the JSON payload (which
	// Claude Code delivers on stdin) directly to our interceptor server.
	claudeDir := filepath.Join(tmpDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("auqSpecInterceptor: mkdir .claude: %v", err)
	}
	hookCmd := fmt.Sprintf(
		"curl -s -X POST http://127.0.0.1:%d/pretooluse -H 'Content-Type: application/json' --data-binary @-",
		port,
	)
	settings := fmt.Sprintf(
		`{"hooks":{"PreToolUse":[{"hooks":[{"command":%s,"type":"command"}],"matcher":"AskUserQuestion"}]}}`,
		strconv.Quote(hookCmd),
	)
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatalf("auqSpecInterceptor: write settings.json: %v", err)
	}

	return func() []QuestionSpec {
		select {
		case specs := <-ch:
			return specs
		default:
			return nil
		}
	}
}
