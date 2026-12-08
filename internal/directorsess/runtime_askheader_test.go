package directorsess

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/tmux"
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
	keys    []string // everything received; typed text is quoted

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

func (f *fakeAskTUI) render() string {
	var b strings.Builder
	// The user's prompt stays visible above the form and repeats its text.
	b.WriteString("❯ Ask me these. Notes: keep [ ] literal.\n")
	for _, spec := range f.specs {
		b.WriteString("  " + spec.Question + "\n")
	}
	b.WriteString("\n────────────────────\n")
	if f.closed {
		return b.String() + "❯ \n────────────────────\n  ⏵⏵ bypass permissions on\n"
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
		return b.String() + "  Q1:  A\n\n  ❯ 1. Submit answers\n    2. Cancel\n\n  ↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel\n"
	}
	spec := f.specs[f.tab]
	b.WriteString("  " + spec.Question + "\n")
	custom := f.custom[f.tab]
	if custom == "" {
		custom = "Type something else"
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
		}
		fmt.Fprintf(&b, "  %s %d. %s%s\n", cursor, i+1, box, label)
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
	return b.String() + "\n  ↑/↓ to navigate · " + footer + " · Esc to cancel\n"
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

func TestAnswerQuestion_AskHeaderForm(t *testing.T) {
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
	}{
		"four single-select, custom text last": {
			specs:        []QuestionSpec{ab("First?", false), ab("Second?", false), ab("Third?", false), ab("Fourth?", false)},
			answers:      []AnswerEntry{pick("A"), pick("A"), pick("A"), {CustomText: "newest on top"}},
			want:         [][]string{{"A"}, {"A"}, {"A"}, {"newest on top"}},
			reviewEnters: 1,
			keys:         []string{"1", "1", "1", "3", `"newest on top"`, "Enter", "Enter"},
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
	} {
		t.Run(name, func(t *testing.T) {
			tui := newFakeAskTUI(tc.specs)
			rt := NewRuntime(openTestStoreRT(t), tmux.New(tmux.WithRunner(tui.run)), makeRegistry(t), "test-session", t.TempDir(), "", nil)
			rt.askUserQuestionSubmitDrainTimeout = 50 * time.Millisecond
			rt.askUserQuestionSubmitPollInterval = 2 * time.Millisecond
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
			if slices.Contains(tui.keys[max(0, len(tui.keys)-tui.strayKeys):], "Enter") {
				t.Errorf("Enter sent after the form closed; keys %v", tui.keys)
			}
		})
	}
}

// TestDetectPendingPrompt_AskHeaderForm checks that the new layout is never
// reported as a generic permission prompt.
func TestDetectPendingPrompt_AskHeaderForm(t *testing.T) {
	for _, form := range []string{"four_questions", "one_question", "tall", "clipped", "multiselect"} {
		pane, err := os.ReadFile("../tuipending/testdata/askuserquestion_v2.1.339_" + form + "_pane.txt")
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
