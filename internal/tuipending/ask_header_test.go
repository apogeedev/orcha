package tuipending

import (
	"os"
	"strings"
	"testing"
)

func readPane(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + "_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const claudeIdleComposer = "\n────────────\n❯ \n────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"

func TestAskUserQuestionFormFixtures(t *testing.T) {
	for name, headerLayout := range map[string]bool{
		"askuserquestion_v2.1.220":                    false, // separator layout
		"askuserquestion_v2.1.339_four_questions":     true,
		"askuserquestion_v2.1.339_one_question":       true,
		"askuserquestion_v2.1.339_tall":               true, // header and cursor above the 20-line window
		"askuserquestion_v2.1.339_clipped":            true, // header and cursor off the pane
		"askuserquestion_v2.1.339_clipped_typed":      true, // typed text replaces "Type something else"
		"askuserquestion_v2.1.339_multiselect":        true, // "Space to toggle" footer
		"askuserquestion_v2.1.339_multiselect_next":   true, // cursor on the unnumbered Next row
		"askuserquestion_v2.1.339_custom_focus_80col": true, // footer without "↑/↓ to navigate"
		"askuserquestion_v2.1.339_narrow":             true, // footer wrapped onto two lines
		"askuserquestion_v2.1.339_review":             true,
		"askuserquestion_v2.1.339_review_clipped":     true, // long answers push the header off the pane
		"askuserquestion_v2.1.339_typed_tail":         true, // typed text pushes its own row off the pane
		"askuserquestion_v2.1.339_typed_tail_next":    true, // same, cursor on Next
	} {
		t.Run(name, func(t *testing.T) {
			pane := readPane(t, name)
			if got := Classify(pane); got != PaneClassAskUserQuestion {
				t.Errorf("Classify = %q, want %q", got, PaneClassAskUserQuestion)
			}
			if !DetectAskUserQuestionForm(pane) {
				t.Error("DetectAskUserQuestionForm = false")
			}
			if got := DetectAskHeaderForm(pane); got != headerLayout {
				t.Errorf("DetectAskHeaderForm = %v, want %v", got, headerLayout)
			}
		})
	}
}

// Text inside the form that looks like a header, cursor, rule or row must not
// confuse the parser.
func TestParseAskFormIgnoresLookalikeText(t *testing.T) {
	pane := readPane(t, "askuserquestion_v2.1.339_one_question")
	for _, text := range []string{"Ask · Choice appears in the toolbar.", "Ask  First   Submit", "❯ 2. B", "❯ Submit", "────────", "2. B", "❯ prompt"} {
		for _, anchor := range []string{"       The first option\n", "       The second option\n"} {
			got := strings.Replace(pane, anchor, "       "+text+"\n"+anchor, 1)
			form, ok := ParseAskForm(got)
			if !ok || Classify(got) != PaneClassAskUserQuestion || !DetectAskUserQuestionForm(got) {
				t.Errorf("%q: form not detected (Classify = %q)", text, Classify(got))
			}
			if form.Cursor != 1 || len(form.Rows) != 3 || form.Review() || !strings.HasPrefix(form.Text, "  Ask · Choice\n") {
				t.Errorf("%q: parsed as %+v", text, form)
			}
		}
		// In the question, text is indented like the header.
		got := strings.Replace(pane, "  Which option", "  "+text+"\n  Which option", 1)
		if form, ok := ParseAskForm(got); !ok || form.Cursor != 1 || len(form.Rows) != 3 || !strings.HasPrefix(form.Text, "  Ask · Choice\n") {
			t.Errorf("%q in the question: parsed as %+v, %v", text, form, ok)
		}
	}
}

func TestParseAskFormRowsAndCursor(t *testing.T) {
	for name, want := range map[string]struct {
		rows, cursor int
		review       bool
	}{
		"four_questions":     {3, 1, false},
		"custom_focus_80col": {3, 3, false},
		"multiselect":        {4, 1, false},
		"multiselect_next":   {4, 5, false},
		"tall":               {5, 1, false},
		"clipped":            {4, 0, false},
		"review":             {2, 1, true},
		"review_clipped":     {2, 1, true},
		"typed_tail":         {0, 0, false},
		"typed_tail_next":    {0, 0, false},
	} {
		form, _ := ParseAskForm(readPane(t, "askuserquestion_v2.1.339_"+name))
		if len(form.Rows) != want.rows || form.Cursor != want.cursor || form.Review() != want.review {
			t.Errorf("%s: parsed as %+v, want %+v", name, form, want)
		}
	}
	for name, onAction := range map[string]bool{"typed_tail": false, "typed_tail_next": true} {
		form, _ := ParseAskForm(readPane(t, "askuserquestion_v2.1.339_"+name))
		if form.OnAction != onAction || !strings.HasPrefix(form.Tail, "m143 ") || !strings.HasSuffix(form.Tail, "x199") {
			t.Errorf("%s: OnAction = %v, Tail = %q", name, form.OnAction, form.Tail)
		}
	}
	form, _ := ParseAskForm(readPane(t, "askuserquestion_v2.1.339_multiselect_next"))
	if red, _ := form.Row(1); red != (AskRow{Num: 1, Label: "Red", Checked: true, Text: "Red\n           A warm color"}) {
		t.Errorf("row 1 = %+v", red)
	}
	if green, _ := form.Row(2); green.Checked {
		t.Errorf("row 2 = %+v", green)
	}
}

func TestAskTallFixtureHeaderOutsideScanWindow(t *testing.T) {
	for _, line := range lastNonEmptyLines(readPane(t, "askuserquestion_v2.1.339_tall"), bottomScanLines) {
		if askHeaderRe.MatchString(line) || strings.HasPrefix(line, "❯") {
			t.Fatalf("fixture too short: %q is inside the scan window", line)
		}
	}
}

func TestAskHeaderFormRequiresLiveForm(t *testing.T) {
	permission := readPane(t, "claude_v2.1.339_permission")
	if got := Classify(permission); got != PaneClassPermission {
		t.Errorf("Classify(permission dialog) = %q, want %q", got, PaneClassPermission)
	}
	if DetectAskUserQuestionForm(permission) {
		t.Error("permission dialog detected as a question form")
	}
	for _, form := range []string{"four_questions", "one_question", "tall", "clipped", "review", "review_clipped", "typed_tail", "typed_tail_next"} {
		quoted := readPane(t, "askuserquestion_v2.1.339_"+form)
		if DetectAskHeaderForm(quoted + permission) {
			t.Errorf("%s quoted above a permission dialog matched", form)
		}
		if DetectAskHeaderForm(quoted + claudeIdleComposer) {
			t.Errorf("%s quoted above the composer matched", form)
		}
	}
	// A footer alone, or under text that is not a form, is not enough.
	const footer = "\n\n  ↑/↓ to navigate · Enter to select · Esc to cancel\n"
	for _, body := range []string{"", "Pick a theme\n❯ 1. Dark\n  2. Light", "Ask · Choice\n\nNo options here"} {
		if DetectAskHeaderForm(body + footer) {
			t.Errorf("matched %q", body)
		}
	}
}
