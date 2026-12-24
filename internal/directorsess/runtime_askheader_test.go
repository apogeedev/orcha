package directorsess

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/tmux"
	"orcha/internal/tuipending"
)

// fakeAskTUI reproduces how the Claude Code 2.1.339 question form looks and
// reacts to keys (see docs/internal/AskUserQuestionsScenarios.md).
type fakeAskTUI struct {
	mu      sync.Mutex
	specs   []QuestionSpec
	tab     int // len(specs) is the review screen
	row     int // len(Options) is the free-text row, len(Options)+1 is Next/Submit
	checked []map[int]bool
	custom  []string
	closed  bool
	frozen  bool                // ignores Up and Down
	height  int                 // pane height; 0 means unlimited
	keys    []string            // everything received; typed text is quoted
	resizes []int               // heights from resize-window, in order
	descs   map[string][]string // description lines drawn under an option
	gutter  bool                // Claude Code 2.1.340: every question line starts with "│ "
	lower   bool                // Claude Code 2.1.347: lowercase footer hints
	plan    bool                // Claude Code 2.1.358: plan-file banner

	// transcript is shown above the form, and above the composer once it closed.
	transcript              string
	reviewEnters, strayKeys int
}

func newFakeAskTUI(specs []QuestionSpec) *fakeAskTUI {
	f := &fakeAskTUI{specs: specs, custom: make([]string, len(specs))}
	for range specs {
		f.checked = append(f.checked, map[int]bool{})
	}
	return f
}

func (f *fakeAskTUI) run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch args[0] {
	case "capture-pane":
		return []byte(f.render()), nil
	case "display-message":
		if f.height == 0 {
			return []byte("24\n"), nil
		}
		return []byte(fmt.Sprintf("%d\n", f.height)), nil
	case "resize-window":
		h, err := strconv.Atoi(args[slices.Index(args, "-y")+1])
		if err != nil {
			return nil, err
		}
		f.height = h
		f.resizes = append(f.resizes, h)
	case "send-keys":
		if text, ok := extractSendKeysText(args); ok {
			f.keys = append(f.keys, fmt.Sprintf("%q", text))
			for _, r := range text {
				f.press(string(r))
			}
			return nil, nil
		}
		key := args[len(args)-1]
		f.keys = append(f.keys, key)
		f.press(key)
	}
	return nil, nil
}

func (f *fakeAskTUI) goTo(tab int) {
	if len(f.specs) == 1 && tab == 1 {
		f.closed = true // one question: no review screen
	}
	f.tab, f.row = min(max(tab, 0), len(f.specs)), 0
}

func (f *fakeAskTUI) press(key string) {
	if f.closed {
		f.strayKeys++
		return
	}
	if f.tab == len(f.specs) {
		switch key {
		case "Enter":
			f.reviewEnters++
			f.closed = true
		case "Left":
			f.goTo(f.tab - 1)
		}
		return
	}
	spec, checked := f.specs[f.tab], f.checked[f.tab]
	customRow := len(spec.Options)
	lastRow := customRow
	if spec.MultiSelect {
		lastRow++
	}
	choose := func(row int) {
		if spec.MultiSelect {
			checked[row] = !checked[row]
			return
		}
		clear(checked)
		checked[row] = true
		f.goTo(f.tab + 1)
	}
	switch {
	case f.frozen && (key == "Down" || key == "Up"):
	case key == "Down":
		f.row = min(f.row+1, lastRow)
	case key == "Up":
		f.row = max(f.row-1, 0)
	case key == "Enter" && f.row > customRow:
		f.goTo(f.tab + 1)
	case key == "Enter" && f.row == customRow && spec.MultiSelect:
		f.row++
	case key == "Enter":
		choose(f.row)
	case f.row == customRow && len(key) == 1:
		f.custom[f.tab] += key
		checked[customRow] = spec.MultiSelect
	case f.row == customRow: // Left and Right move inside the text
	case key == "Right" && len(f.specs) == 1:
		f.row = lastRow
	case key == "Right":
		f.goTo(f.tab + 1)
	case key == "Left":
		f.goTo(f.tab - 1)
	case len(key) == 1 && key[0] >= '1' && int(key[0]-'1') < customRow:
		choose(int(key[0] - '1'))
	case len(key) == 1: // the free-text row's number, or any other character
		f.row = customRow
		if key != fmt.Sprint(customRow+1) {
			f.custom[f.tab] += key
		}
	}
}

// render cuts a form taller than the pane off at the top, like Claude does.
func (f *fakeAskTUI) render() string {
	pane := f.renderAll()
	lines := strings.Split(strings.TrimSuffix(pane, "\n"), "\n")
	cut := len(lines) - f.height
	if f.height == 0 || cut <= 0 || f.closed {
		return pane
	}
	footer := lines[len(lines)-1]
	lines = lines[cut : len(lines)-2]
	return strings.Join(lines, "\n") + fmt.Sprintf("\n ↑ %d more lines\n%s\n", cut, footer)
}

// questionLines draws the question as the form does: 2.1.340 wraps it and
// prefixes every line with a gutter.
func (f *fakeAskTUI) questionLines(question string) string {
	if !f.gutter {
		return "  " + question + "\n"
	}
	var b strings.Builder
	line := ""
	for _, word := range strings.Fields(question) {
		if line != "" && len(line)+1+len(word) > 74 {
			b.WriteString("  │ " + line + "\n")
			line = ""
		}
		line = strings.TrimSpace(line + " " + word)
	}
	b.WriteString("  │ " + line + "\n")
	return b.String()
}

// wrapTyped wraps typed text like the real form: continuation lines are indented.
func wrapTyped(text, indent string) string {
	var lines []string
	for ; len(text) > 60; text = text[60:] {
		lines = append(lines, text[:60])
	}
	return strings.Join(append(lines, text), "\n"+indent)
}

func (f *fakeAskTUI) renderAll() string {
	var b strings.Builder
	// The user's prompt stays visible above the form and repeats its text.
	b.WriteString("❯ Ask me these. Notes: keep [ ] literal.\n")
	for _, spec := range f.specs {
		b.WriteString("  " + spec.Question + "\n")
	}
	b.WriteString(f.transcript + "\n────────────────────\n")
	if f.closed {
		return b.String() + "❯ \n────────────────────\n  ⏵⏵ bypass permissions on\n"
	}
	if f.plan && f.tab < len(f.specs) {
		b.WriteString("  Planning: /home/example/.claude/plans/workshop.md\n\n")
	}
	if len(f.specs) == 1 {
		b.WriteString("  Ask · Q1\n\n")
	} else {
		b.WriteString("  Ask")
		for i := range f.specs {
			fmt.Fprintf(&b, "  Q%d ", i+1)
		}
		b.WriteString("  Submit\n\n")
	}
	if f.tab == len(f.specs) {
		for i, answer := range f.answers() {
			fmt.Fprintf(&b, "  Q%d:  %s\n", i+1, wrapTyped(strings.Join(answer, ", "), "       "))
		}
		return b.String() + "\n  ❯ 1. Submit answers\n    2. Cancel\n" + f.footer("↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel")
	}
	spec := f.specs[f.tab]
	b.WriteString(f.questionLines(spec.Question))
	custom := f.custom[f.tab]
	if custom == "" {
		custom = "Type something else"
	} else if spec.MultiSelect {
		custom = wrapTyped(custom, "           ")
	} else {
		custom = wrapTyped(custom, "       ")
	}
	for i, label := range append(slices.Clone(spec.Options), custom) {
		cursor, box := " ", ""
		if i == f.row {
			cursor = "❯"
		}
		if spec.MultiSelect {
			box = "[ ] "
			if f.checked[f.tab][i] {
				box = "[✔] "
			}
		} else if f.checked[f.tab][i] {
			label += " ✔"
		}
		fmt.Fprintf(&b, "  %s %d. %s%s\n", cursor, i+1, box, label)
		if i < len(spec.Options) {
			for _, line := range f.descs[spec.Options[i]] {
				b.WriteString("       " + line + "\n")
			}
		}
	}
	footer := "Enter to select"
	if spec.MultiSelect {
		action, cursor := "Next", " "
		if len(f.specs) == 1 {
			action = "Submit"
		}
		if f.row > len(spec.Options) {
			cursor = "❯"
		}
		fmt.Fprintf(&b, "  %s    %s\n", cursor, action)
		footer = "Space to toggle"
		if f.row >= len(spec.Options) {
			footer = "Enter to confirm"
		}
	}
	if f.row == len(spec.Options) {
		if !spec.MultiSelect {
			footer = "Enter to submit"
		}
		footer += " · ctrl+g to edit in VS Code"
	}
	return b.String() + f.footer("↑/↓ to navigate · "+footer+" · Esc to cancel")
}

// footer ends the pane with the footer line hints.
func (f *fakeAskTUI) footer(hints string) string {
	if f.lower {
		hints = strings.NewReplacer("Enter to", "enter to", "Space to", "space to", "Esc to", "esc to").Replace(hints)
	}
	return "\n  " + hints + "\n"
}

// answers returns what the form recorded, per question.
func (f *fakeAskTUI) answers() [][]string {
	var out [][]string
	for i, spec := range f.specs {
		var got []string
		for j, label := range append(slices.Clone(spec.Options), f.custom[i]) {
			if f.checked[i][j] {
				got = append(got, label)
			}
		}
		out = append(out, got)
	}
	return out
}

func newAskRuntime(t *testing.T, tui *fakeAskTUI) *Runtime {
	t.Helper()
	rt := NewRuntime(openTestStoreRT(t), tmux.New(tmux.WithRunner(tui.run)), makeRegistry(t), "test-session", t.TempDir(), "", nil)
	rt.askUserQuestionSubmitDrainTimeout = 50 * time.Millisecond
	rt.askUserQuestionSubmitPollInterval = 2 * time.Millisecond
	return rt
}

// TestAnswerQuestion_AskHeaderFormFailsClosed checks that the driver records
// nothing when the form is not in a state it can answer from.
func TestAnswerQuestion_AskHeaderFormFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		setup  func(*fakeAskTUI)
		answer AnswerEntry
	}{
		"cursor does not move":     {func(f *fakeAskTUI) { f.row, f.frozen = 1, true }, AnswerEntry{SelectedOptions: []string{"A"}}},
		"other free text present":  {func(f *fakeAskTUI) { f.custom[0] = "old" }, AnswerEntry{CustomText: "new"}},
		"answered mark or typed ✔": {func(f *fakeAskTUI) { f.custom[0] = "new ✔" }, AnswerEntry{CustomText: "new"}},
		"option repeats the question": {func(f *fakeAskTUI) {
			f.specs = []QuestionSpec{{Question: "Which?", Options: []string{"Only?", "C"}}}
		}, AnswerEntry{SelectedOptions: []string{"A"}}},
		"same question, other options": {func(f *fakeAskTUI) {
			f.specs = []QuestionSpec{{Question: "Only?", Options: []string{"Apple", "B"}}}
		}, AnswerEntry{SelectedOptions: []string{"A"}}},
		"unknown option":     {func(*fakeAskTUI) {}, AnswerEntry{SelectedOptions: []string{"C"}}},
		"different question": {func(f *fakeAskTUI) { f.specs = []QuestionSpec{{Question: "Other?", Options: []string{"X", "Y"}}} }, AnswerEntry{SelectedOptions: []string{"A"}}},
	} {
		t.Run(name, func(t *testing.T) {
			specs := []QuestionSpec{{Question: "Only?", Options: []string{"A", "B"}}}
			tui := newFakeAskTUI(specs)
			tc.setup(tui)
			err := newAskRuntime(t, tui).AnswerQuestionInWindow(context.Background(), "win1", specs, []AnswerEntry{tc.answer})
			if err == nil || tui.closed || slices.Contains(tui.keys, "Enter") || slices.Contains(tui.keys, `"new"`) {
				t.Errorf("err=%v closed=%v keys=%v, want an error and nothing recorded", err, tui.closed, tui.keys)
			}
		})
	}
}

// A retry must not take a typed "✔" for the "answered" mark.
func TestAnswerQuestion_AskHeaderFormKeepsTypedCheckmark(t *testing.T) {
	specs := []QuestionSpec{{Question: "Only?", MultiSelect: true, Options: []string{"Red", "Blue"}}}
	for want, ok := range map[string]bool{"Purple": false, "Purple ✔": true} {
		tui := newFakeAskTUI(specs)
		tui.custom[0], tui.checked[0][2] = "Purple ✔", true
		err := newAskRuntime(t, tui).AnswerQuestionInWindow(context.Background(), "win1", specs,
			[]AnswerEntry{{SelectedOptions: []string{"Red"}, CustomText: want}})
		if (err == nil) != ok || tui.closed != ok {
			t.Errorf("%q: err=%v closed=%v, want success %v", want, err, tui.closed, ok)
		}
	}
}

func TestAnswerQuestion_AskHeaderForm(t *testing.T) {
	// Over 100 lines in the form, so it is taller than the enlarged window.
	long := strings.TrimSpace(strings.Repeat("some long text ", 450))
	ab := func(question string, multi bool) QuestionSpec {
		return QuestionSpec{Question: question, MultiSelect: multi, Options: []string{"A", "B"}}
	}
	pick := func(labels ...string) AnswerEntry { return AnswerEntry{SelectedOptions: labels} }
	for name, tc := range map[string]struct {
		specs        []QuestionSpec
		answers      []AnswerEntry
		want         [][]string
		reviewEnters int
		keys         []string // checked when set
		setup        func(*fakeAskTUI)
	}{
		"four single-select, custom text last": {
			specs:        []QuestionSpec{ab("First?", false), ab("Second?", false), ab("Third?", false), ab("Fourth?", false)},
			answers:      []AnswerEntry{pick("A"), pick("A"), pick("A"), {CustomText: "newest on top"}},
			want:         [][]string{{"A"}, {"A"}, {"A"}, {"newest on top"}},
			reviewEnters: 1,
			keys:         []string{"Enter", "Enter", "Enter", "Down", "Down", `"newest on top"`, "Enter", "Enter"},
		},
		"text taller than the pane": {
			specs:        []QuestionSpec{ab("First?", false), ab("Second?", true), ab("Third?", false)},
			answers:      []AnswerEntry{{CustomText: long}, {SelectedOptions: []string{"B"}, CustomText: long}, pick("B")},
			want:         [][]string{{long}, {"B", long}, {"B"}},
			reviewEnters: 1,
			setup:        func(f *fakeAskTUI) { f.height = 24 },
		},
		"text taller than the pane, one single-select question": {
			specs:   []QuestionSpec{ab("Only?", false)},
			answers: []AnswerEntry{{CustomText: long}},
			want:    [][]string{{long}},
			setup:   func(f *fakeAskTUI) { f.height = 24 },
		},
		"text taller than the pane, one multi-select question": {
			specs:   []QuestionSpec{ab("Only?", true)},
			answers: []AnswerEntry{{CustomText: long}},
			want:    [][]string{{long}},
			setup:   func(f *fakeAskTUI) { f.height = 24 },
		},
		"custom text in the middle": {
			specs:        []QuestionSpec{ab("First?", false), ab("Second?", false), ab("Third?", false)},
			answers:      []AnswerEntry{pick("B"), {CustomText: "2 weeks"}, pick("B")},
			want:         [][]string{{"B"}, {"2 weeks"}, {"B"}},
			reviewEnters: 1,
		},
		"multi-select with custom text": {
			specs:        []QuestionSpec{ab("First?", true), ab("Second?", true)},
			answers:      []AnswerEntry{{SelectedOptions: []string{"B"}, CustomText: "1 more"}, {SelectedOptions: []string{"A"}, CustomText: "extra"}},
			want:         [][]string{{"B", "1 more"}, {"A", "extra"}},
			reviewEnters: 1,
		},
		"multi-select without custom text": {
			specs:        []QuestionSpec{ab("First?", true), ab("Second?", true)},
			answers:      []AnswerEntry{pick("A", "B"), pick("B")},
			want:         [][]string{{"A", "B"}, {"B"}},
			reviewEnters: 1,
		},
		"one single-select question": {
			specs:   []QuestionSpec{ab("Only?", false)},
			answers: []AnswerEntry{pick("B")},
			want:    [][]string{{"B"}},
		},
		"one multi-select question": {
			specs:   []QuestionSpec{ab("Only?", true)},
			answers: []AnswerEntry{pick("A", "B")},
			want:    [][]string{{"A", "B"}},
		},
		"one multi-select question, cursor on option 2": {
			specs:   []QuestionSpec{ab("Only?", true)},
			answers: []AnswerEntry{pick("A")},
			want:    [][]string{{"A"}},
			setup:   func(f *fakeAskTUI) { f.row = 1 },
		},
		"multi-select, cursor on Next and B already checked": {
			specs:        []QuestionSpec{ab("First?", true), ab("Second?", true)},
			answers:      []AnswerEntry{pick("A"), pick("B")},
			want:         [][]string{{"A"}, {"B"}},
			reviewEnters: 1,
			setup:        func(f *fakeAskTUI) { f.row, f.checked[0][1], f.checked[1][1] = 3, true, true },
		},
		"single-select, cursor on the free-text row": {
			specs:   []QuestionSpec{ab("Only [ ]?", false)},
			answers: []AnswerEntry{pick("A")},
			want:    [][]string{{"A"}},
			setup:   func(f *fakeAskTUI) { f.row = 2 },
		},
		"starts on the free-text row of question 2": {
			specs:        []QuestionSpec{ab("First?", false), ab("Second?", false)},
			answers:      []AnswerEntry{pick("B"), pick("A")},
			want:         [][]string{{"B"}, {"A"}},
			reviewEnters: 1,
			setup:        func(f *fakeAskTUI) { f.tab, f.row = 1, 2 },
		},
		"retry from the review screen": {
			specs:        []QuestionSpec{ab("First?", false), ab("Second?", true)},
			answers:      []AnswerEntry{pick("B"), {CustomText: "mine"}},
			want:         [][]string{{"B"}, {"mine"}},
			reviewEnters: 1,
			setup: func(f *fakeAskTUI) {
				f.tab, f.custom[1] = 2, "mine"
				f.checked[0][0], f.checked[1][2] = true, true
			},
		},
		"option repeats a later question": {
			specs:        []QuestionSpec{{Question: "Which label?", Options: []string{"Keep this label?", "C"}}, ab("Keep this label?", false)},
			answers:      []AnswerEntry{pick("C"), pick("A")},
			want:         [][]string{{"C"}, {"A"}},
			reviewEnters: 1,
		},
		"Submit answers in the question text": {
			specs:   []QuestionSpec{ab("Should we Submit answers now?", false)},
			answers: []AnswerEntry{pick("B")},
			want:    [][]string{{"B"}},
		},
		"Submit answers in the transcript": {
			specs:   []QuestionSpec{ab("Only?", false)},
			answers: []AnswerEntry{pick("B")},
			want:    [][]string{{"B"}},
			keys:    []string{"Down", "Enter"},
			setup:   func(f *fakeAskTUI) { f.transcript = "\n⏺ Earlier output: Submit answers when finished.\n" },
		},
		"options named like the review screen": {
			specs:        []QuestionSpec{{Question: "First?", Options: []string{"Submit answers", "Cancel"}}, ab("Second?", false)},
			answers:      []AnswerEntry{pick("Cancel"), pick("A")},
			want:         [][]string{{"Cancel"}, {"A"}},
			reviewEnters: 1,
		},
	} {
		for _, lower := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, lowercase=%v", name, lower), func(t *testing.T) {
				tui := newFakeAskTUI(tc.specs)
				tui.lower = lower
				if tc.setup != nil {
					tc.setup(tui)
				}
				rt := newAskRuntime(t, tui)
				if err := rt.AnswerQuestionInWindow(context.Background(), "win1", tc.specs, tc.answers); err != nil {
					t.Fatalf("AnswerQuestionInWindow: %v\nkeys: %v\n%s", err, tui.keys, tui.render())
				}
				if got := tui.answers(); !reflect.DeepEqual(got, tc.want) {
					t.Errorf("recorded %v, want %v (keys %v)", got, tc.want, tui.keys)
				}
				if !tui.closed || tui.reviewEnters != tc.reviewEnters {
					t.Errorf("closed=%v reviewEnters=%d, want true and %d", tui.closed, tui.reviewEnters, tc.reviewEnters)
				}
				if tc.keys != nil && !slices.Equal(tui.keys, tc.keys) {
					t.Errorf("keys = %v, want %v", tui.keys, tc.keys)
				}
				if tui.strayKeys != 0 {
					t.Errorf("%d keys sent after the form closed; keys %v", tui.strayKeys, tui.keys)
				}
			})
		}
	}
}

// TestDetectPendingPrompt_AskHeaderForm checks that the new layout is never
// reported as a generic permission prompt.
func TestDetectPendingPrompt_AskHeaderForm(t *testing.T) {
	for _, form := range []string{
		"2.1.339_four_questions", "2.1.339_one_question", "2.1.339_tall", "2.1.339_clipped", "2.1.339_multiselect",
		"2.1.347_one_question", "2.1.347_custom_focus", "2.1.347_multiselect", "2.1.347_multiselect_next", "2.1.347_review",
		"2.1.358_plan_clipped", "2.1.358_plan_tall", "2.1.358_plan_wrapped", "2.1.358_plan_review",
	} {
		pane, err := os.ReadFile("../tuipending/testdata/askuserquestion_v" + form + "_pane.txt")
		if err != nil {
			t.Fatal(err)
		}
		store := openTestStoreRT(t)
		rt := makeRuntimeWithFake(t, store, newFakeRunner(map[string]string{"capture-pane": string(pane)}))
		sess, err := store.Create(context.Background(), "claude", false, "ask", "win1")
		if err != nil {
			t.Fatal(err)
		}
		if prompt, err := rt.DetectPendingPrompt(context.Background(), sess.ID); err != nil || prompt != nil {
			t.Errorf("%s: DetectPendingPrompt = %+v, %v; want nil, nil", form, prompt, err)
		}
	}
}

// clippedAskTUI returns a fake showing a long three-question form in a pane so
// short that only the last numbered row, "↑ N more lines" and the footer of the
// first question are visible, as in bdd orcha-534g4i.
func clippedAskTUI(t *testing.T, specs []QuestionSpec) *fakeAskTUI {
	t.Helper()
	tui := newFakeAskTUI(specs)
	tui.descs = map[string][]string{}
	for _, spec := range specs {
		for _, option := range spec.Options {
			tui.descs[option] = []string{
				"A longer explanation of what choosing " + option + " means for the",
				"project, which takes several lines in the form and pushes the",
				"question and the first options off the top of a short pane.",
			}
		}
	}
	tui.height = 3
	form, ok := tuipending.ParseAskForm(tui.render())
	if !ok || !form.Clipped || len(form.Rows) != 1 {
		t.Fatalf("precondition: ParseAskForm = ok %v, clipped %v, %d rows; want a clipped form with one row\n%s",
			ok, form.Clipped, len(form.Rows), tui.render())
	}
	return tui
}

func clippedAskSpecs() []QuestionSpec {
	q := func(topic string) QuestionSpec {
		return QuestionSpec{
			Question: "Which approach should we take for the " + topic + " part of the project, considering cost, effort, maintenance and how the team works today?",
			Options:  []string{topic + " option one", topic + " option two", topic + " option three"},
		}
	}
	return []QuestionSpec{q("storage"), q("deployment"), q("testing")}
}

// TestAnswerQuestion_AskHeaderFormClipped covers bdd orcha-534g4i: a form
// clipped at the top cannot be identified, so the window is enlarged first and
// put back afterwards.
func TestAnswerQuestion_AskHeaderFormClipped(t *testing.T) {
	specs := clippedAskSpecs()
	tui := clippedAskTUI(t, specs)
	answers := make([]AnswerEntry, len(specs))
	var want [][]string
	for i, spec := range specs {
		answers[i] = AnswerEntry{SelectedOptions: []string{spec.Options[0]}}
		want = append(want, []string{spec.Options[0]})
	}
	if err := newAskRuntime(t, tui).AnswerQuestionInWindow(context.Background(), "win1", specs, answers); err != nil {
		t.Fatalf("AnswerQuestionInWindow: %v\nkeys: %v", err, tui.keys)
	}
	if got := tui.answers(); !reflect.DeepEqual(got, want) {
		t.Errorf("recorded %v, want %v", got, want)
	}
	if !tui.closed || tui.reviewEnters != 1 || tui.strayKeys != 0 {
		t.Errorf("closed=%v reviewEnters=%d strayKeys=%d, want true, 1, 0", tui.closed, tui.reviewEnters, tui.strayKeys)
	}
	if !slices.Equal(tui.resizes, []int{askAnswerWindowHeight, 3}) || tui.height != 3 {
		t.Errorf("resizes=%v height=%d, want [%d 3] and back at 3", tui.resizes, tui.height, askAnswerWindowHeight)
	}
}

// TestAnswerQuestion_AskHeaderFormClippedFailsClosed checks that a form that
// cannot be identified even when enlarged gets no keys and a recoverable error.
func TestAnswerQuestion_AskHeaderFormClippedFailsClosed(t *testing.T) {
	for name, submit := range map[string]func([]QuestionSpec) []QuestionSpec{
		"other questions": func([]QuestionSpec) []QuestionSpec {
			return []QuestionSpec{
				{Question: "Unrelated first question?", Options: []string{"X", "Y"}},
				{Question: "Unrelated second question?", Options: []string{"X", "Y"}},
				{Question: "Unrelated third question?", Options: []string{"X", "Y"}},
			}
		},
		"two specs match": func(shown []QuestionSpec) []QuestionSpec {
			return []QuestionSpec{shown[0], shown[0], shown[2]}
		},
	} {
		t.Run(name, func(t *testing.T) {
			shown := clippedAskSpecs()
			tui := clippedAskTUI(t, shown)
			specs := submit(shown)
			answers := make([]AnswerEntry, len(specs))
			for i, spec := range specs {
				answers[i] = AnswerEntry{SelectedOptions: []string{spec.Options[0]}}
			}
			err := newAskRuntime(t, tui).AnswerQuestionInWindow(context.Background(), "win1", specs, answers)
			if !errors.Is(err, ErrQuestionFormState) {
				t.Errorf("err = %v, want ErrQuestionFormState", err)
			}
			if len(tui.keys) != 0 || tui.closed {
				t.Errorf("keys=%v closed=%v, want no keys", tui.keys, tui.closed)
			}
			if !slices.Equal(tui.resizes, []int{askAnswerWindowHeight, 3}) || tui.height != 3 {
				t.Errorf("resizes=%v height=%d, want [%d 3] and back at 3", tui.resizes, tui.height, askAnswerWindowHeight)
			}
		})
	}
}

// TestAnswerQuestion_AskHeaderFormWithoutGrow checks that a tmux client
// without GrowWindow still answers at the current size.
func TestAnswerQuestion_AskHeaderFormWithoutGrow(t *testing.T) {
	specs := []QuestionSpec{{Question: "First?", Options: []string{"A", "B"}}, {Question: "Second?", Options: []string{"A", "B"}}}
	tui := newFakeAskTUI(specs)
	rt := newAskRuntime(t, tui)
	rt.tmux = struct{ directorTmux }{rt.tmux}
	answers := []AnswerEntry{{SelectedOptions: []string{"B"}}, {SelectedOptions: []string{"A"}}}
	if err := rt.AnswerQuestionInWindow(context.Background(), "win1", specs, answers); err != nil {
		t.Fatalf("AnswerQuestionInWindow: %v", err)
	}
	if got := tui.answers(); !reflect.DeepEqual(got, [][]string{{"B"}, {"A"}}) || !tui.closed || len(tui.resizes) != 0 {
		t.Errorf("recorded %v closed=%v resizes=%v, want [[B] [A]], true, none", got, tui.closed, tui.resizes)
	}
}

// TestAnswerQuestion_AskHeaderFormGrowFails checks that no keys are sent when
// the window cannot be enlarged.
func TestAnswerQuestion_AskHeaderFormGrowFails(t *testing.T) {
	specs := []QuestionSpec{{Question: "Only?", Options: []string{"A", "B"}}}
	tui := newFakeAskTUI(specs)
	rt := newAskRuntime(t, tui)
	rt.tmux = tmux.New(tmux.WithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "display-message" {
			return nil, errors.New("no such window")
		}
		return tui.run(ctx, args...)
	}))
	err := rt.AnswerQuestionInWindow(context.Background(), "win1", specs, []AnswerEntry{{SelectedOptions: []string{"A"}}})
	if err == nil || !strings.Contains(err.Error(), "enlarge question window") {
		t.Errorf("err = %v, want an enlarge error", err)
	}
	if len(tui.keys) != 0 || tui.closed {
		t.Errorf("keys=%v closed=%v, want no keys", tui.keys, tui.closed)
	}
}

const gutterQuestion = "Your team keeps customer records for a small web application and must decide where to store them. Some data is written by many users at once, so which storage approach would you choose for the first release?"

// Claude Code 2.1.340 prefixes the question lines with "│". The answer must
// still be typed (bdd orcha-4brjby).
func TestAnswerQuestion_AskHeaderFormGutter(t *testing.T) {
	specs := []QuestionSpec{{Question: gutterQuestion, Options: []string{"Managed service", "Self-hosted", "Plain files"}}}
	for name, tc := range map[string]struct {
		answer AnswerEntry
		want   [][]string
	}{
		"custom Other text": {AnswerEntry{CustomText: "Something else entirely"}, [][]string{{"Something else entirely"}}},
		"numbered option":   {AnswerEntry{SelectedOptions: []string{"Self-hosted"}}, [][]string{{"Self-hosted"}}},
	} {
		t.Run(name, func(t *testing.T) {
			tui := newFakeAskTUI(specs)
			tui.gutter = true
			if !strings.Contains(tui.render(), "  │ ") {
				t.Fatalf("precondition: no gutter in\n%s", tui.render())
			}
			if err := newAskRuntime(t, tui).AnswerQuestionInWindow(context.Background(), "win1", specs, []AnswerEntry{tc.answer}); err != nil {
				t.Fatalf("AnswerQuestionInWindow: %v\nkeys: %v", err, tui.keys)
			}
			if got := tui.answers(); !reflect.DeepEqual(got, tc.want) || !tui.closed {
				t.Errorf("recorded %v closed=%v, want %v and closed", got, tui.closed, tc.want)
			}
		})
	}
}

// A gutter form whose question differs from the spec still fails closed.
func TestAnswerQuestion_AskHeaderFormGutterFailsClosed(t *testing.T) {
	shown := []QuestionSpec{{Question: gutterQuestion, Options: []string{"Managed service", "Self-hosted"}}}
	specs := []QuestionSpec{{Question: "Where should the application run once the first release is ready for customers?", Options: []string{"Managed service", "Self-hosted"}}}
	for name, answer := range map[string]AnswerEntry{
		"custom text": {CustomText: "typed answer"},
		"option":      {SelectedOptions: []string{"Self-hosted"}},
	} {
		t.Run(name, func(t *testing.T) {
			tui := newFakeAskTUI(shown)
			tui.gutter = true
			err := newAskRuntime(t, tui).AnswerQuestionInWindow(context.Background(), "win1", specs, []AnswerEntry{answer})
			if !errors.Is(err, ErrQuestionFormState) {
				t.Errorf("err = %v, want ErrQuestionFormState", err)
			}
			if len(tui.keys) != 0 || tui.closed {
				t.Errorf("keys=%v closed=%v, want no keys", tui.keys, tui.closed)
			}
		})
	}
}

func TestAnswerQuestion_AskHeaderFormPlanBanner(t *testing.T) {
	specs := []QuestionSpec{
		{
			Question: "Imagine you are arranging a general-purpose workshop for a mixed group of about twenty people, some of whom already know each other and some of whom are meeting for the first time. The session includes a short introduction, a hands-on activity, and a closing discussion. Which room layout would you like to use so that everyone can see, move around, and take part comfortably?",
			Options:  []string{"Small table clusters", "U-shaped seating", "Rows facing front"},
		},
		{Question: "Which time should we use?", Options: []string{"Morning", "Afternoon"}},
		{Question: "Which format should we use?", Options: []string{"Online", "In person"}},
	}
	const custom = "Open circle with movable tables"
	answers := []AnswerEntry{
		{CustomText: custom},
		{SelectedOptions: []string{"Morning"}},
		{SelectedOptions: []string{"Online"}},
	}
	for _, height := range []int{24, 40} {
		for _, mismatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("height=%d/mismatch=%v", height, mismatch), func(t *testing.T) {
				shown := slices.Clone(specs)
				if mismatch {
					shown[0].Question = "Which layout was used at last year's workshop?"
				}
				tui := newFakeAskTUI(shown)
				tui.plan, tui.gutter, tui.lower = true, true, true
				tui.height = height
				tui.descs = make(map[string][]string)
				for _, option := range shown[0].Options {
					tui.descs[option] = []string{
						"This arrangement provides space for people to move around",
						"between activities and to see each other during the workshop.",
						"Participants can also share materials during the discussion.",
					}
				}
				err := newAskRuntime(t, tui).AnswerQuestionInWindow(context.Background(), "win1", specs, answers)
				if tui.height != height || !slices.Equal(tui.resizes, []int{askAnswerWindowHeight, height}) {
					t.Errorf("resizes=%v height=%d, want grow and restore to %d", tui.resizes, tui.height, height)
				}
				if mismatch {
					if !errors.Is(err, ErrQuestionFormState) || len(tui.keys) != 0 {
						t.Errorf("err=%v keys=%v, want ErrQuestionFormState and no keys", err, tui.keys)
					}
					return
				}
				if err != nil {
					t.Fatalf("AnswerQuestionInWindow: %v\nkeys: %v", err, tui.keys)
				}
				if got, want := tui.answers(), ([][]string{{custom}, {"Morning"}, {"Online"}}); !reflect.DeepEqual(got, want) {
					t.Errorf("recorded %v, want %v", got, want)
				}
				if !tui.closed || tui.reviewEnters != 1 || tui.strayKeys != 0 {
					t.Errorf("closed=%v reviewEnters=%d strayKeys=%d, want true, 1, 0", tui.closed, tui.reviewEnters, tui.strayKeys)
				}
			})
		}
	}
}
