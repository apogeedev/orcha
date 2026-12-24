package tuipending

import (
	"os"
	"slices"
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
		"askuserquestion_v2.1.220":                      false, // separator layout
		"askuserquestion_v2.1.339_four_questions":       true,
		"askuserquestion_v2.1.339_one_question":         true,
		"askuserquestion_v2.1.339_tall":                 true, // header and cursor above the 20-line window
		"askuserquestion_v2.1.339_clipped":              true, // header and cursor off the pane
		"askuserquestion_v2.1.339_clipped_typed":        true, // typed text replaces "Type something else"
		"askuserquestion_v2.1.339_multiselect":          true, // "Space to toggle" footer
		"askuserquestion_v2.1.339_multiselect_next":     true, // cursor on the unnumbered Next row
		"askuserquestion_v2.1.339_custom_focus_80col":   true, // footer without "↑/↓ to navigate"
		"askuserquestion_v2.1.339_narrow":               true, // footer wrapped onto two lines
		"askuserquestion_v2.1.339_review":               true,
		"askuserquestion_v2.1.339_review_clipped":       true, // long answers push the header off the pane
		"askuserquestion_v2.1.339_typed_tail":           true, // typed text pushes its own row off the pane
		"askuserquestion_v2.1.339_typed_tail_next":      true, // same, cursor on Next
		"askuserquestion_v2.1.340_gutter_full":          true, // question lines start with "│"
		"askuserquestion_v2.1.340_gutter_clipped":       true,
		"askuserquestion_v2.1.340_gutter_two_questions": true,
		"askuserquestion_v2.1.340_gutter_clipped_rows":  true,
		"askuserquestion_v2.1.340_review":               true,
		"askuserquestion_v2.1.347_one_question":         true, // lowercase footer hints
		"askuserquestion_v2.1.347_custom_focus":         true,
		"askuserquestion_v2.1.347_multiselect":          true,
		"askuserquestion_v2.1.347_multiselect_next":     true,
		"askuserquestion_v2.1.347_review":               true,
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
	for _, text := range []string{"Planning: x\n\n  Ask · Choice", "Ask · Choice appears in the toolbar.", "Ask  First   Submit", "❯ 2. B", "❯ Submit", "────────", "2. B", "❯ prompt"} {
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

// Claude Code 2.1.347 writes the footer hints in lowercase.
func TestParseAskFormLowercaseFooter(t *testing.T) {
	for name, want := range map[string]struct {
		labels         []string
		cursor         int
		review, action bool
	}{
		"one_question":     {[]string{"A", "B", AskCustomRowLabel}, 1, false, false},
		"custom_focus":     {[]string{"A", "B", AskCustomRowLabel}, 3, false, false},
		"multiselect":      {[]string{"Red", "Green", "Blue", AskCustomRowLabel}, 1, false, false},
		"multiselect_next": {[]string{"Red", "Green", "Blue", AskCustomRowLabel}, 5, false, true},
		"review":           {[]string{"Submit answers", "Cancel"}, 1, true, false},
	} {
		form, ok := ParseAskForm(readPane(t, "askuserquestion_v2.1.347_"+name))
		var labels []string
		for _, row := range form.Rows {
			labels = append(labels, row.Label)
		}
		if !ok || !slices.Equal(labels, want.labels) || form.Cursor != want.cursor || form.Review() != want.review || form.OnAction != want.action {
			t.Errorf("%s: parsed as %+v, %v, want %+v", name, form, ok, want)
		}
	}
}

func TestAskLowercaseFormRequiresLiveForm(t *testing.T) {
	permission := readPane(t, "claude_v2.1.339_permission")
	lowerPermission := strings.ReplaceAll(strings.ReplaceAll(permission, "Esc to", "esc to"), "Enter to", "enter to")
	lowerPermission = strings.ReplaceAll(lowerPermission, "Tab to", "tab to")
	if lowerPermission == permission {
		t.Fatal("permission fixture has no hints to lowercase")
	}
	if got := Classify(lowerPermission); got != PaneClassPermission {
		t.Errorf("Classify(lowercase permission dialog) = %q, want %q", got, PaneClassPermission)
	}
	for _, name := range []string{"one_question", "custom_focus", "multiselect", "multiselect_next", "review"} {
		quoted := readPane(t, "askuserquestion_v2.1.347_"+name)
		for below, pane := range map[string]string{
			"permission dialog": permission, "lowercase permission dialog": lowerPermission, "composer": claudeIdleComposer,
		} {
			if DetectAskHeaderForm(quoted + pane) {
				t.Errorf("%s quoted above the %s matched", name, below)
			}
		}
	}
}

// Claude Code 2.1.340 prefixes each question line with a "│" gutter; the
// parser must return the plain question text.
func TestParseAskFormStripsQuestionGutter(t *testing.T) {
	const full = "Your team keeps customer records for a small web application and must decide where to store them. " +
		"Some data is written by many users at once, some is rarely changed, and the team has limited time for operations work, " +
		"so which storage approach would you choose for the first release?"
	const twoQuestions = "Your team keeps customer records for a small web application, and some data is written by many users at once, " +
		"so which storage approach would you choose for the first release?"
	nospace := func(s string) string { return strings.Join(strings.Fields(s), "") }
	for name, want := range map[string]struct {
		question     string
		suffix       bool // question is only the visible end
		rows, cursor int
		clipped      bool
	}{
		"gutter_full":          {full, false, 4, 1, false},
		"gutter_clipped":       {"decide where to store them. Some data is written by many users at once, some is rarely changed, and the team has limited time for operations work, so which storage approach would you choose for the first release?", true, 4, 4, true},
		"gutter_two_questions": {twoQuestions, false, 3, 1, false},
	} {
		form, ok := ParseAskForm(readPane(t, "askuserquestion_v2.1.340_"+name))
		if !ok {
			t.Errorf("%s: not parsed", name)
			continue
		}
		if strings.Contains(form.Question, "│") {
			t.Errorf("%s: Question keeps the gutter: %q", name, form.Question)
		}
		got, wantQ := nospace(form.Question), nospace(want.question)
		if got != wantQ || (want.suffix && !strings.HasSuffix(nospace(full), got)) {
			t.Errorf("%s: Question = %q, want %q", name, got, wantQ)
		}
		if len(form.Rows) != want.rows || form.Cursor != want.cursor || form.Clipped != want.clipped {
			t.Errorf("%s: rows=%d cursor=%d clipped=%v, want %d, %d, %v", name, len(form.Rows), form.Cursor, form.Clipped, want.rows, want.cursor, want.clipped)
		}
	}
	// Rows hidden above the viewport: the question is not attributed to row 1.
	if form, ok := ParseAskForm(readPane(t, "askuserquestion_v2.1.340_gutter_clipped_rows")); !ok || form.Question != "" || len(form.Rows) != 2 || form.Cursor != 4 || !form.Clipped {
		t.Errorf("clipped_rows: parsed as %+v, %v", form, ok)
	}
	form, ok := ParseAskForm(readPane(t, "askuserquestion_v2.1.340_review"))
	if !ok || !form.Review() || form.Cursor != 1 {
		t.Errorf("review: parsed as %+v, %v", form, ok)
	}
}

// Text that only looks like a gutter is left alone.
func TestParseAskFormKeepsNonGutterBars(t *testing.T) {
	pane := readPane(t, "askuserquestion_v2.1.339_one_question")
	for name, question := range map[string]string{
		"bar mid-line":         "  Pick a | b │ c?",
		"bar on one line":      "  │ first line\n  second line",
		"bar on the last line": "  first line\n  │ second line",
	} {
		got := strings.Replace(pane, "  Which option do you pick?", question, 1)
		form, ok := ParseAskForm(got)
		if !ok || form.Question != strings.TrimSpace(question) {
			t.Errorf("%s: Question = %q (ok %v), want %q", name, form.Question, ok, strings.TrimSpace(question))
		}
	}
}

func TestParseAskFormPlanMode(t *testing.T) {
	const question = "Imagine you are arranging a general-purpose workshop for a mixed group of about twenty people, some of whom already know each other and some of whom are meeting for the first time. The session includes a short introduction, a hands-on activity, and a closing discussion. Which room layout would you like to use so that everyone can see, move around, and take part comfortably?"
	permission := readPane(t, "claude_v2.1.339_permission")
	for _, name := range []string{"clipped", "tall", "wrapped", "review"} {
		t.Run(name, func(t *testing.T) {
			pane := readPane(t, "askuserquestion_v2.1.358_plan_"+name)
			if got := Classify(pane); got != PaneClassAskUserQuestion {
				t.Errorf("Classify = %q, want %q", got, PaneClassAskUserQuestion)
			}
			form, ok := ParseAskForm(pane)
			if !ok || form.Clipped || form.Cursor != 1 || !strings.HasPrefix(form.Text, "  Ask  Layout") {
				t.Fatalf("ParseAskForm = %+v, %v", form, ok)
			}
			var labels []string
			for _, row := range form.Rows {
				labels = append(labels, row.Label)
			}
			wantLabels := []string{"Small table clusters", "U-shaped seating", "Rows facing front", AskCustomRowLabel}
			wantQuestion := question
			if name == "review" {
				wantLabels = []string{"Submit answers", "Cancel"}
				wantQuestion = "Layout:    Open circle with movable tables\n  Schedule:  Morning\n  Format:    Online"
			} else if name == "tall" {
				wantLabels[3] = "Open circle with movable tables"
			}
			if !slices.Equal(labels, wantLabels) || strings.ReplaceAll(form.Question, "\n", " ") != strings.ReplaceAll(wantQuestion, "\n", " ") || form.Review() != (name == "review") {
				t.Errorf("rows=%v question=%q review=%v, want %v, %q, %v", labels, form.Question, form.Review(), wantLabels, wantQuestion, name == "review")
			}
			if DetectAskHeaderForm(pane+permission) || DetectAskHeaderForm(pane+claudeIdleComposer) {
				t.Error("a quoted plan-mode form was detected as live")
			}
		})
	}
}

func TestParseAskFormPlanBannerClipping(t *testing.T) {
	wrapped := readPane(t, "askuserquestion_v2.1.358_plan_wrapped")
	_, banner, _ := strings.Cut(wrapped, "\n")
	_, tail, _ := strings.Cut(banner, "\n")
	_, blank, _ := strings.Cut(tail, "\n")
	for name, pane := range map[string]string{
		"no rule":                  banner,
		"only blank before header": blank,
		"path on next line":        strings.Replace(banner, "Planning: ", "Planning:\n  ", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if form, ok := ParseAskForm(pane); !ok || form.Clipped || !strings.HasPrefix(form.Text, "  Ask  Layout") {
				t.Errorf("ParseAskForm = %+v, %v", form, ok)
			}
		})
	}
	for _, pane := range []string{tail, "  An earlier line\n" + blank, "  An earlier line\n" + banner} {
		if form, ok := ParseAskForm(pane); ok && !form.Clipped {
			t.Errorf("unexpected header for pane starting with %q", strings.SplitN(pane, "\n", 2)[0])
		}
	}
}
