package directorsess

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"orcha/internal/tuipending"
)

const (
	// codexNoneLabel is the free-form row Codex adds to every question.
	codexNoneLabel = "None of the above"
	// codexNotesMaxLines is the most lines the notes box shows; longer notes
	// scroll, leaving only their end visible.
	codexNotesMaxLines = 6
	// codexAnswerWindowHeight is tall enough that options do not scroll and
	// the notes box is drawn. At 24 lines long descriptions push it off.
	codexAnswerWindowHeight = 100
)

// codexTmux is what the Codex driver needs beyond directorTmux.
type codexTmux interface {
	// PasteText is used instead of typing: Codex guesses that fast typing is a
	// paste and can then take the Enter that follows as a newline.
	PasteText(ctx context.Context, session, window, text string) error
	GrowWindow(ctx context.Context, session, window string, height int) (restore func(), err error)
}

// codexAskDriver answers one Codex request_user_input form. Like
// askFormDriver, it sends a key only after the pane shows the expected state.
type codexAskDriver struct {
	askFormDriver
	tmux codexTmux
}

// answerCodexQuestion types answers into the Codex form in window. A selected
// option with custom text is recorded as that option with a note; custom text
// alone goes with "None of the above".
func (r *Runtime) answerCodexQuestion(ctx context.Context, window string, specs []QuestionSpec, answers []AnswerEntry) error {
	if len(specs) == 0 || len(answers) != len(specs) {
		return fmt.Errorf("directorsess/runtime: got %d answers for %d questions", len(answers), len(specs))
	}
	targets := make([]int, len(specs))
	notes := make([]string, len(specs))
	for i, ans := range answers {
		notes[i] = CodexNoteText(ans.CustomText)
		switch {
		case len(ans.SelectedOptions) == 1 && slices.Contains(specs[i].Options, ans.SelectedOptions[0]):
			targets[i] = slices.Index(specs[i].Options, ans.SelectedOptions[0]) + 1
		case len(ans.SelectedOptions) == 0 && notes[i] != "":
			targets[i] = len(specs[i].Options) + 1
		default:
			return fmt.Errorf("directorsess/runtime: question %d needs one of its options or a note", i+1)
		}
	}

	tc, ok := r.tmux.(codexTmux)
	if !ok {
		return fmt.Errorf("directorsess/runtime: tmux client cannot answer Codex questions")
	}
	d := codexAskDriver{askFormDriver: askFormDriver{r: r, window: window, specs: specs}, tmux: tc}
	// Identify the form before touching the window or sending anything.
	form, err := d.waitForm(ctx, "a known question", d.known)
	if err != nil {
		return err
	}
	restore, err := tc.GrowWindow(ctx, r.projectName, window, codexAnswerWindowHeight)
	if err != nil {
		return fmt.Errorf("directorsess/runtime: enlarge question window: %w", err)
	}
	defer restore()
	if form, err = d.waitForm(ctx, "a known question", d.known); err != nil {
		return err
	}

	// Go back to the first question, wherever the user left the form.
	for at := form.Index; at > 1; at-- {
		if err := d.closeNotes(ctx); err != nil {
			return err
		}
		if err := d.key(ctx, "Left"); err != nil {
			return err
		}
		if _, err := d.waitForm(ctx, fmt.Sprintf("question %d", at-1), d.at(at-1)); err != nil {
			return err
		}
	}
	for q := range specs {
		if err := d.answer(ctx, q+1, targets[q], notes[q]); err != nil {
			return err
		}
	}
	return nil
}

// CodexNoteText is text as the Codex notes box records it. Carriage returns
// would submit the form and Tab would clear the note, so neither is typed.
func CodexNoteText(text string) string {
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", "    ").Replace(text)
	text = strings.Map(func(c rune) rune {
		if c != '\n' && unicode.IsControl(c) {
			return -1
		}
		return c
	}, text)
	return strings.TrimSpace(text)
}

// answer selects row target of question num, which must be on screen, adds
// note and submits it.
func (d codexAskDriver) answer(ctx context.Context, num, target int, note string) error {
	if _, err := d.waitForm(ctx, fmt.Sprintf("question %d %q", num, d.specs[num-1].Question), d.at(num)); err != nil {
		return err
	}
	// Drop a note left by the user or an earlier attempt.
	if err := d.closeNotes(ctx); err != nil {
		return err
	}
	if err := d.focusRow(ctx, num, target); err != nil {
		return err
	}
	if note != "" {
		if err := d.key(ctx, "Tab"); err != nil {
			return err
		}
		empty := func(f tuipending.CodexQuestionForm) bool {
			return d.at(num)(f) && f.Cursor == target && f.NotesOpen &&
				len(f.Notes) == 1 && f.Notes[0] == tuipending.CodexNotesPlaceholder
		}
		if _, err := d.waitForm(ctx, "an empty notes box", empty); err != nil {
			return err
		}
		if err := d.tmux.PasteText(ctx, d.r.projectName, d.window, note); err != nil {
			return fmt.Errorf("directorsess/runtime: paste note: %w", err)
		}
		typed := func(f tuipending.CodexQuestionForm) bool {
			return d.at(num)(f) && f.Cursor == target && f.NotesOpen && codexNotesMatch(f.Notes, note)
		}
		if _, err := d.waitForm(ctx, "the typed note", typed); err != nil {
			return err
		}
	}
	if err := d.key(ctx, "Enter"); err != nil {
		return err
	}
	if num < len(d.specs) {
		_, err := d.waitForm(ctx, fmt.Sprintf("question %d", num+1), d.at(num+1))
		return err
	}
	return d.waitClosed(ctx)
}

// closeNotes clears and closes the notes box. On a question revisited with a
// note, the box is shown without the focus: the first Tab only focuses it.
func (d codexAskDriver) closeNotes(ctx context.Context) error {
	for range 2 {
		form, err := d.waitForm(ctx, "a known question", d.known)
		if err != nil || !form.NotesOpen {
			return err
		}
		if err := d.key(ctx, "Tab"); err != nil {
			return err
		}
		if _, err := d.waitForm(ctx, "the notes box to react", func(f tuipending.CodexQuestionForm) bool {
			return d.known(f) && !reflect.DeepEqual(f, form)
		}); err != nil {
			return err
		}
	}
	_, err := d.waitForm(ctx, "the notes box closed", func(f tuipending.CodexQuestionForm) bool {
		return d.known(f) && !f.NotesOpen
	})
	return err
}

// focusRow moves the cursor to row target. A question whose answer was cleared
// has no cursor until the first Down.
func (d codexAskDriver) focusRow(ctx context.Context, num, target int) error {
	form, err := d.waitForm(ctx, "a known question", d.at(num))
	if err != nil {
		return err
	}
	if form.Cursor == 0 {
		if err := d.key(ctx, "Down"); err != nil {
			return err
		}
		if form, err = d.waitForm(ctx, "a cursor", func(f tuipending.CodexQuestionForm) bool {
			return d.at(num)(f) && f.Cursor != 0
		}); err != nil {
			return err
		}
	}
	key, steps := "Down", target-form.Cursor
	if steps < 0 {
		key, steps = "Up", -steps
	}
	for range steps {
		if err := d.key(ctx, key); err != nil {
			return err
		}
	}
	_, err = d.waitForm(ctx, fmt.Sprintf("the cursor on row %d", target), func(f tuipending.CodexQuestionForm) bool {
		return d.at(num)(f) && f.Cursor == target
	})
	return err
}

// known reports whether form shows one of the submitted questions: its
// position, text and every visible option must agree.
func (d codexAskDriver) known(form tuipending.CodexQuestionForm) bool {
	if form.Confirm || form.Total != len(d.specs) || form.Index < 1 || form.Index > len(d.specs) {
		return false
	}
	spec := d.specs[form.Index-1]
	want := withoutSpace(spec.Question)
	if want == "" || !strings.HasPrefix(withoutSpace(form.Question), want) {
		return false
	}
	options := append(slices.Clone(spec.Options), codexNoneLabel)
	return !slices.ContainsFunc(form.Rows, func(row tuipending.CodexQuestionRow) bool {
		return row.Num < 1 || row.Num > len(options) ||
			!strings.HasPrefix(withoutSpace(row.Text), withoutSpace(options[row.Num-1]))
	})
}

func (d codexAskDriver) at(num int) func(tuipending.CodexQuestionForm) bool {
	return func(form tuipending.CodexQuestionForm) bool { return d.known(form) && form.Index == num }
}

func (d codexAskDriver) read(ctx context.Context) (tuipending.CodexQuestionForm, bool, error) {
	pane, err := d.capture(ctx)
	if err != nil {
		return tuipending.CodexQuestionForm{}, false, err
	}
	form, ok := tuipending.ParseCodexQuestionForm(pane)
	return form, ok, nil
}

// waitForm polls until the form satisfies cond. It sends no keys.
func (d codexAskDriver) waitForm(ctx context.Context, what string, cond func(tuipending.CodexQuestionForm) bool) (tuipending.CodexQuestionForm, error) {
	var form tuipending.CodexQuestionForm
	err := d.poll(ctx, what, func() (bool, error) {
		f, ok, err := d.read(ctx)
		form = f
		return ok && cond(f), err
	})
	return form, err
}

// waitClosed waits for the submitted form to leave the screen. A different
// question there means Codex has already asked again.
func (d codexAskDriver) waitClosed(ctx context.Context) error {
	return d.poll(ctx, "the form to close", func() (bool, error) {
		form, ok, err := d.read(ctx)
		return !ok || (!form.Confirm && !d.at(len(d.specs))(form)), err
	})
}

func (d codexAskDriver) poll(ctx context.Context, what string, done func() (bool, error)) error {
	timeout, interval := askFormTimeout, askUserQuestionSubmitPollInterval
	if d.r.askUserQuestionSubmitDrainTimeout != 0 {
		timeout = d.r.askUserQuestionSubmitDrainTimeout
	}
	if d.r.askUserQuestionSubmitPollInterval != 0 {
		interval = d.r.askUserQuestionSubmitPollInterval
	}
	for deadline := time.Now().Add(timeout); ; {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		if !time.Now().Before(deadline) {
			return d.fail(ctx, what)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("directorsess/runtime: waiting for %s: %w", what, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// codexPasteRe matches the stand-in Codex draws for a long run of typed text,
// with whitespace removed.
var codexPasteRe = regexp.MustCompile(`\[PastedContent(\d+)chars\](?:#\d+)?`)

// codexNotesMatch reports whether the visible notes box holds note. It compares
// from the end, because a full box may have scrolled past the start.
func codexNotesMatch(lines []string, note string) bool {
	shown := withoutSpace(strings.Join(lines, " "))
	if shown == "" {
		return false
	}
	return codexSuffixMatch(shown, []rune(note), len(lines) >= codexNotesMaxLines)
}

func codexSuffixMatch(shown string, note []rune, scrolled bool) bool {
	trimmed := []rune(strings.TrimRightFunc(string(note), unicode.IsSpace))
	if shown == "" {
		return scrolled || len(trimmed) == 0
	}
	if all := codexPasteRe.FindAllStringSubmatchIndex(shown, -1); len(all) > 0 {
		if m := all[len(all)-1]; m[1] == len(shown) {
			n, err := strconv.Atoi(shown[m[2]:m[3]])
			if err != nil {
				return false
			}
			// The pasted run may or may not include trailing whitespace.
			for _, rest := range [][]rune{note, trimmed} {
				if n <= len(rest) && codexSuffixMatch(shown[:m[0]], rest[:len(rest)-n], scrolled) {
					return true
				}
			}
			return false
		}
	}
	s := []rune(shown)
	if len(trimmed) == 0 || trimmed[len(trimmed)-1] != s[len(s)-1] {
		return false
	}
	return codexSuffixMatch(string(s[:len(s)-1]), trimmed[:len(trimmed)-1], scrolled)
}
