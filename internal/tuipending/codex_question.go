package tuipending

import (
	"regexp"
	"strconv"
	"strings"
)

// CodexQuestionForm is the live request_user_input form at the bottom of a
// Codex pane. See "Codex Question Form" in
// docs/internal/AskUserQuestionsScenarios.md.
type CodexQuestionForm struct {
	// Confirm is the "Submit with unanswered questions?" screen. No other
	// field is set on it.
	Confirm bool
	// Index (1-based) and Total come from the "Question N/M" header.
	Index, Total int
	// Question is every line between the header and the first visible option.
	// When the options are scrolled it can carry text after the question.
	Question string
	// Rows are the visible numbered options, including "None of the above".
	// Long forms scroll, so numbering may not start at 1.
	Rows []CodexQuestionRow
	// Cursor is the number of the highlighted row, or 0.
	Cursor int
	// NotesOpen reports that the question has a notes box, focused or not. Notes holds its
	// visible lines; it is empty when the pane is too short to show the box.
	NotesOpen bool
	Notes     []string
	// Footer is the key hint line, which also changes with the focus.
	Footer string
}

// CodexQuestionRow is one numbered option. Text is the label followed by the
// description, as wrapped by the pane, joined with spaces.
type CodexQuestionRow struct {
	Num  int
	Text string
}

// CodexNotesPlaceholder is what an empty notes box shows.
const CodexNotesPlaceholder = "Add notes"

const (
	codexConfirmTitle  = "Submit with unanswered questions?"
	codexConfirmFooter = "Press enter to confirm or esc to go back"
	// codexFooterMaxLines bounds how far a narrow pane can wrap the footer.
	codexFooterMaxLines = 6
)

var (
	codexQuestionHeaderRe = regexp.MustCompile(`^\s*Question (\d+)/(\d+)(?:\s+\([^)]*\))?\s*$`)
	// codexQuestionFooterRe matches the footer with separators removed.
	codexQuestionFooterRe = regexp.MustCompile(`^(?:option \d+/\d+ )?(?:(?:tab to add notes|tab or esc to clear notes) )?` +
		`enter to submit (?:answer|all)(?: ←/→ to navigate questions)?(?: esc to interrupt)?$`)
	codexQuestionRowRe = regexp.MustCompile(`^ {0,4}(?:(›) )?\s*(\d+)\. (.*)$`)
)

// DetectCodexQuestionForm reports whether a Codex pane is waiting on a
// request_user_input form.
func DetectCodexQuestionForm(pane string) bool {
	_, ok := ParseCodexQuestionForm(pane)
	return ok
}

// ParseCodexQuestionForm parses the form. It matches only when the form's
// footer is the last thing on the pane, so a form quoted in the transcript
// above the composer or an approval does not match.
func ParseCodexQuestionForm(pane string) (CodexQuestionForm, bool) {
	lines := strings.Split(strings.TrimRight(pane, " \t\r\n"), "\n")
	last := len(lines) - 1

	if strings.TrimSpace(lines[last]) == codexConfirmFooter {
		for i := last - 1; i >= 0 && i >= last-12; i-- {
			if strings.TrimSpace(lines[i]) == codexConfirmTitle {
				return CodexQuestionForm{Confirm: true}, true
			}
		}
		return CodexQuestionForm{}, false
	}

	footer := -1
	for i := last; i >= 0 && i > last-codexFooterMaxLines; i-- {
		joined := strings.ReplaceAll(strings.Join(lines[i:], " "), "|", " ")
		if codexQuestionFooterRe.MatchString(strings.Join(strings.Fields(joined), " ")) {
			footer = i
		}
	}
	if footer < 0 {
		return CodexQuestionForm{}, false
	}

	var form CodexQuestionForm
	header := -1
	for i := footer - 1; i >= 0; i-- {
		if m := codexQuestionHeaderRe.FindStringSubmatch(lines[i]); m != nil {
			header = i
			form.Index, _ = strconv.Atoi(m[1])
			form.Total, _ = strconv.Atoi(m[2])
			break
		}
	}
	if header < 0 {
		return CodexQuestionForm{}, false
	}
	body := lines[header+1 : footer]
	form.Footer = strings.Join(strings.Fields(strings.Join(lines[footer:], " ")), " ")
	form.NotesOpen = strings.Contains(form.Footer, "clear notes")
	if form.NotesOpen {
		body, form.Notes = splitCodexNotes(body)
	}

	var question []string
	for _, line := range body {
		trimmed := strings.TrimSpace(line)
		if m := codexQuestionRowRe.FindStringSubmatch(line); m != nil {
			num, _ := strconv.Atoi(m[2])
			form.Rows = append(form.Rows, CodexQuestionRow{Num: num, Text: strings.TrimSpace(m[3])})
			if m[1] != "" {
				form.Cursor = num
			}
		} else if trimmed != "" {
			if n := len(form.Rows); n > 0 {
				form.Rows[n-1].Text += " " + trimmed
			} else {
				question = append(question, trimmed)
			}
		}
	}
	form.Question = strings.Join(question, " ")
	return form, len(form.Rows) > 0
}

// splitCodexNotes cuts the notes box, drawn between two rules, off the end of
// the form body. A short pane draws neither.
func splitCodexNotes(body []string) (rest, notes []string) {
	end := len(body) - 1
	for end >= 0 && strings.TrimSpace(body[end]) == "" {
		end--
	}
	if end < 0 || !isSeparatorLine(strings.TrimSpace(body[end])) {
		return body, nil
	}
	for start := end - 1; start >= 0; start-- {
		if !isSeparatorLine(strings.TrimSpace(body[start])) {
			continue
		}
		for i, line := range body[start+1 : end] {
			line = strings.TrimSpace(line)
			if i == 0 {
				line = strings.TrimSpace(strings.TrimPrefix(line, "›"))
			}
			notes = append(notes, line)
		}
		return body[:start], notes
	}
	return body, nil
}
