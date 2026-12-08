package directorsess

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/tmux"
)

// fakeCodexTUI reproduces how the Codex 0.174.0 question form looks and reacts
// to keys (see docs/internal/AskUserQuestionsScenarios.md).
type fakeCodexTUI struct {
	mu      sync.Mutex
	specs   []QuestionSpec
	q       int
	row     []int // highlighted row per question, 1-based
	notes   []string
	open    []bool
	done    []bool
	submits int
	keys    []string
}

func newFakeCodexTUI(specs []QuestionSpec) *fakeCodexTUI {
	f := &fakeCodexTUI{specs: specs, row: make([]int, len(specs)), notes: make([]string, len(specs)),
		open: make([]bool, len(specs)), done: make([]bool, len(specs))}
	for i := range f.row {
		f.row[i] = 1
	}
	return f
}

func (f *fakeCodexTUI) run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch args[0] {
	case "capture-pane":
		return []byte(f.render()), nil
	case "display-message":
		return []byte("24\n"), nil
	case "send-keys":
		if text, ok := extractSendKeysText(args); ok {
			f.keys = append(f.keys, fmt.Sprintf("%q", text))
			if f.open[f.q] {
				f.notes[f.q] += text
			}
			return nil, nil
		}
		key := args[len(args)-1]
		f.keys = append(f.keys, key)
		f.press(key)
	}
	return nil, nil
}

func (f *fakeCodexTUI) press(key string) {
	if f.submits > 0 {
		return
	}
	n, rows := len(f.specs), len(f.specs[f.q].Options)+1
	switch key {
	case "Up":
		f.row[f.q] = (f.row[f.q]+rows-2)%rows + 1
	case "Down":
		f.row[f.q] = f.row[f.q]%rows + 1
	case "Left", "Right":
		if !f.open[f.q] { // in the notes box these move the text cursor
			step := 1
			if key == "Left" {
				step = n - 1
			}
			f.q = (f.q + step) % n
		}
	case "Tab":
		f.open[f.q], f.notes[f.q] = !f.open[f.q], ""
	case "Enter":
		f.done[f.q] = true
		if f.q+1 < n {
			f.q++
		} else if !slices.Contains(f.done, false) {
			f.submits++
		}
	}
}

func (f *fakeCodexTUI) render() string {
	if f.submits > 0 {
		return "• Working\n\n› Ask Codex to do anything\n"
	}
	var b strings.Builder
	spec := f.specs[f.q]
	fmt.Fprintf(&b, "  Question %d/%d (1 unanswered)\n  %s\n\n", f.q+1, len(f.specs), spec.Question)
	for i, o := range append(slices.Clone(spec.Options), codexNoneLabel) {
		cursor := " "
		if i+1 == f.row[f.q] {
			cursor = "›"
		}
		fmt.Fprintf(&b, "  %s %d. %s  Description.\n", cursor, i+1, o)
	}
	submit := "answer"
	if len(f.specs) > 1 && f.q == len(f.specs)-1 {
		submit = "all"
	}
	if !f.open[f.q] {
		fmt.Fprintf(&b, "\n  tab to add notes | enter to submit %s\n  esc to interrupt\n", submit)
		return b.String()
	}
	text := f.notes[f.q]
	if text == "" {
		text = "Add notes"
	} else if len(text) > 1000 {
		text = fmt.Sprintf("[Pasted Content %d chars]", len([]rune(text)))
	}
	lines := strings.Split(text, "\n")
	lines = lines[max(0, len(lines)-codexNotesMaxLines):]
	fmt.Fprintf(&b, "  ────────\n  › %s\n  ────────\n  tab or esc to clear notes | enter to submit %s\n",
		strings.Join(lines, "\n    "), submit)
	return b.String()
}

func newCodexAskRuntime(t *testing.T, tui *fakeCodexTUI) (*Runtime, string) {
	t.Helper()
	store := openTestStoreRT(t)
	rt := NewRuntime(store, tmux.New(tmux.WithRunner(tui.run)), makeRegistry(t), "test-session", t.TempDir(), "", nil)
	rt.askUserQuestionSubmitDrainTimeout = 50 * time.Millisecond
	rt.askUserQuestionSubmitPollInterval = 2 * time.Millisecond
	sess, err := store.Create(context.Background(), "codex-director", true, "t", "@1")
	if err != nil {
		t.Fatal(err)
	}
	if !rt.isCodex(sess) {
		t.Fatal("codex-director is not a codex agent")
	}
	return rt, sess.ID
}

var codexTestSpecs = []QuestionSpec{
	{Question: "Which platform?", Options: []string{"Web", "Desktop", "Mobile"}},
	{Question: "Where to store notes?", Options: []string{"Files", "SQLite"}},
	{Question: "How to sync?", Options: []string{"Cloud", "Manual"}},
}

func TestAnswerQuestion_Codex(t *testing.T) {
	long := "first\n" + strings.Repeat("x", 1200)
	lines := "a\nb\nc\nd\ne\nf\ng\nh"
	cases := []struct {
		name    string
		specs   []QuestionSpec
		answers []AnswerEntry
		setup   func(*fakeCodexTUI)
		rows    []int
		notes   []string
	}{
		{name: "one question", specs: codexTestSpecs[:1],
			answers: []AnswerEntry{{SelectedOptions: []string{"Desktop"}}},
			rows:    []int{2}, notes: []string{""}},
		{name: "three questions, option with note, text only", specs: codexTestSpecs,
			answers: []AnswerEntry{
				{SelectedOptions: []string{"Mobile"}, CustomText: "iOS first\r\nthen\tAndroid"},
				{CustomText: long},
				{CustomText: lines},
			},
			rows: []int{3, 3, 3}, notes: []string{"iOS first\nthen    Android", long, lines}},
		{name: "left on a later question with a stale note and cursor", specs: codexTestSpecs,
			setup: func(f *fakeCodexTUI) {
				f.q, f.row[0], f.row[2], f.open[2], f.notes[2] = 2, 3, 2, true, "stale"
			},
			answers: []AnswerEntry{
				{SelectedOptions: []string{"Web"}}, {SelectedOptions: []string{"SQLite"}}, {SelectedOptions: []string{"Cloud"}},
			},
			rows: []int{1, 2, 1}, notes: []string{"", "", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tui := newFakeCodexTUI(tc.specs)
			if tc.setup != nil {
				tc.setup(tui)
			}
			rt, id := newCodexAskRuntime(t, tui)
			if err := rt.AnswerQuestion(context.Background(), id, tc.specs, tc.answers); err != nil {
				t.Fatal(err)
			}
			if tui.submits != 1 || !slices.Equal(tui.row, tc.rows) || !slices.Equal(tui.notes, tc.notes) {
				t.Fatalf("submits=%d rows=%v notes=%q keys=%v", tui.submits, tui.row, tui.notes, tui.keys)
			}
		})
	}
}

func TestAnswerQuestion_CodexUnrelatedPaneSendsNothing(t *testing.T) {
	tui := newFakeCodexTUI(codexTestSpecs[:1])
	rt, id := newCodexAskRuntime(t, tui)
	other := []QuestionSpec{{Question: "Something else?", Options: []string{"Web", "Desktop", "Mobile"}}}
	err := rt.AnswerQuestion(context.Background(), id, other, []AnswerEntry{{SelectedOptions: []string{"Web"}}})
	if err == nil || len(tui.keys) != 0 {
		t.Fatalf("err=%v keys=%v", err, tui.keys)
	}
}

func TestCodexQuestionFormGuards(t *testing.T) {
	tui := newFakeCodexTUI(codexTestSpecs[:1])
	rt, id := newCodexAskRuntime(t, tui)
	ctx := context.Background()
	if p, err := rt.DetectPendingPrompt(ctx, id); p != nil || err != nil {
		t.Fatalf("DetectPendingPrompt = %+v, %v", p, err)
	}
	if err := rt.AnswerPrompt(ctx, id, "", "1"); !errors.Is(err, ErrNoPendingPrompt) {
		t.Fatalf("AnswerPrompt = %v", err)
	}
	for name, detect := range map[string]func(context.Context, string) (bool, error){
		"form": rt.DetectAskUserQuestionForm, "pending": rt.DetectPendingAskUserQuestion,
	} {
		if ok, err := detect(ctx, id); !ok || err != nil {
			t.Fatalf("%s = %v, %v", name, ok, err)
		}
	}
	if err := rt.SetPlanMode(ctx, id, false); !errors.Is(err, ErrPaneBusy) {
		t.Fatalf("SetPlanMode = %v", err)
	}
	if err := rt.restoreBypassOnce(ctx, "@1"); err != nil || len(tui.keys) != 0 {
		t.Fatalf("restoreBypassOnce = %v, keys %v", err, tui.keys)
	}
}
