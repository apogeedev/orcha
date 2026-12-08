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
	for _, form := range []string{"four_questions", "one_question", "tall", "clipped", "review"} {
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
