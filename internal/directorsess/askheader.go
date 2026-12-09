package directorsess

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"orcha/internal/tuipending"
)

const (
	// askFormTimeout bounds each wait for the form to react to a key.
	askFormTimeout = 5 * time.Second
	// askAnswerWindowHeight is tall enough that a long multi-question form is
	// not clipped at the top. In a ~24-line pane only its last rows show, and
	// the question cannot be identified.
	askAnswerWindowHeight = 100
)

// ErrQuestionFormState reports that the question form in the pane did not show
// what the driver expected, e.g. an unknown or ambiguous question. Nothing more
// is sent after it, and a retry is safe because the driver restarts from
// wherever the form is.
//
// Its text is the start of the message askFormDriver.fail wraps it in.
var ErrQuestionFormState = errors.New("directorsess/runtime: question form")

// windowGrower can enlarge a tmux window for the duration of an answer.
type windowGrower interface {
	GrowWindow(ctx context.Context, session, window string, height int) (restore func(), err error)
}

// askFormDriver answers one Claude Code 2.1.339+ question form. See "Ask Header
// Layout" in docs/internal/AskUserQuestionsScenarios.md for the keys.
//
// It never assumes where the form is: every key that can record something is
// sent only after the pane shows the expected question and focused row, and
// anything unexpected is an error with no further keys.
type askFormDriver struct {
	r      *Runtime
	window string
	specs  []QuestionSpec
}

func (r *Runtime) answerAskHeaderForm(ctx context.Context, window string, specs []QuestionSpec, answers []AnswerEntry) error {
	if len(specs) == 0 || len(answers) != len(specs) {
		return fmt.Errorf("directorsess/runtime: got %d answers for %d questions", len(answers), len(specs))
	}
	for i, ans := range answers {
		for _, label := range ans.SelectedOptions {
			if !slices.Contains(specs[i].Options, label) {
				return fmt.Errorf("directorsess/runtime: question %d has no option %q", i+1, label)
			}
		}
	}
	// A clipped form cannot be identified, so grow before looking at it. All
	// driving, including closing the form, happens at the larger size.
	if g, ok := r.tmux.(windowGrower); ok {
		restore, err := g.GrowWindow(ctx, r.projectName, window, askAnswerWindowHeight)
		if err != nil {
			return fmt.Errorf("directorsess/runtime: enlarge question window: %w", err)
		}
		defer restore()
	}
	d := askFormDriver{r: r, window: window, specs: specs}
	if err := d.rewind(ctx); err != nil {
		return err
	}
	for q := range specs {
		if err := d.answer(ctx, q, answers[q]); err != nil {
			return err
		}
	}
	if len(specs) == 1 {
		return nil // a one-question form has no review screen
	}
	// Enter on "Cancel" would discard the answers.
	if err := d.focus(ctx, 1); err != nil {
		return err
	}
	if err := d.key(ctx, "Enter"); err != nil {
		return err
	}
	return d.wait(ctx, "the form to close", func(form tuipending.AskForm, ok bool) bool {
		return !ok || !form.Review()
	})
}

// rewind moves to the first question from wherever the user, or an earlier
// failed attempt, left the form.
func (d askFormDriver) rewind(ctx context.Context) error {
	at := -1
	if err := d.wait(ctx, "a known question", func(form tuipending.AskForm, ok bool) bool {
		at = d.position(form, ok)
		return at >= 0
	}); err != nil {
		return err
	}
	for ; at > 0; at-- {
		// Left does not switch tabs while the free-text row has focus.
		if err := d.focus(ctx, 1); err != nil {
			return err
		}
		if err := d.key(ctx, "Left"); err != nil {
			return err
		}
		if err := d.waitPosition(ctx, at-1); err != nil {
			return err
		}
	}
	return nil
}

// answer makes question q, which must be on screen, match ans and moves on.
func (d askFormDriver) answer(ctx context.Context, q int, ans AnswerEntry) error {
	spec := d.specs[q]
	customRow := len(spec.Options) + 1
	custom := strings.TrimSpace(ans.CustomText) != ""

	if spec.MultiSelect {
		for i, label := range spec.Options {
			if err := d.setChecked(ctx, i+1, slices.Contains(ans.SelectedOptions, label)); err != nil {
				return err
			}
		}
		if custom {
			tall, err := d.typeCustom(ctx, customRow, ans.CustomText, spec.MultiSelect)
			if err != nil {
				return err
			}
			if tall {
				// The cursor is on the free-text row, which typing has checked,
				// but that row is off screen. Next or Submit is one below it.
				if err := d.key(ctx, "Down"); err != nil {
					return err
				}
				if err := d.wait(ctx, "the cursor below the typed text", func(form tuipending.AskForm, ok bool) bool {
					return ok && form.OnAction && askTailMatches(form, ans.CustomText)
				}); err != nil {
					return err
				}
				return d.advance(ctx, q, "Enter")
			}
		}
		if err := d.wait(ctx, "the right free-text checkbox", func(form tuipending.AskForm, ok bool) bool {
			row, found := form.Row(customRow)
			return ok && found && row.Checked == custom
		}); err != nil {
			return err
		}
		if err := d.focus(ctx, customRow+1); err != nil { // Next or Submit
			return err
		}
		return d.advance(ctx, q, "Enter")
	}

	switch {
	case custom:
		if _, err := d.typeCustom(ctx, customRow, ans.CustomText, spec.MultiSelect); err != nil {
			return err
		}
	case len(ans.SelectedOptions) > 0:
		if err := d.focus(ctx, slices.Index(spec.Options, ans.SelectedOptions[0])+1); err != nil {
			return err
		}
	case len(d.specs) == 1:
		return errors.New("directorsess/runtime: no answer given")
	default:
		if err := d.focus(ctx, 1); err != nil {
			return err
		}
		return d.advance(ctx, q, "Right") // leave it unanswered
	}
	return d.advance(ctx, q, "Enter")
}

// advance sends key and waits until the form has left question q.
func (d askFormDriver) advance(ctx context.Context, q int, key string) error {
	before, _, err := d.read(ctx)
	if err != nil {
		return err
	}
	if err := d.key(ctx, key); err != nil {
		return err
	}
	if len(d.specs) == 1 {
		// Long typed text can hide the question, so an unknown position alone
		// does not mean that the form closed.
		return d.wait(ctx, "the form to close", func(form tuipending.AskForm, ok bool) bool {
			return !ok || (d.position(form, ok) != 0 && form.Text != before.Text)
		})
	}
	return d.waitPosition(ctx, q+1)
}

// setChecked toggles a multi-select option unless it already has the wanted
// state, e.g. from an earlier attempt.
func (d askFormDriver) setChecked(ctx context.Context, num int, want bool) error {
	form, ok, err := d.read(ctx)
	if err != nil {
		return err
	}
	row, found := form.Row(num)
	if !ok || !found {
		return d.fail(ctx, fmt.Sprintf("option %d", num))
	}
	if row.Checked == want {
		return nil
	}
	if err := d.focus(ctx, num); err != nil {
		return err
	}
	if err := d.key(ctx, "Enter"); err != nil {
		return err
	}
	return d.wait(ctx, fmt.Sprintf("option %d to toggle", num), func(form tuipending.AskForm, ok bool) bool {
		row, found := form.Row(num)
		return ok && found && row.Checked == want
	})
}

// typeCustom focuses the free-text row, which accepts text right away, and
// types text. Other text already in the row is an error: typing would append.
// So is single-select text ending in " ✔", which may be the "answered" mark or
// part of the text. tall reports that the text pushed its own row off the top of
// the pane, so that only its end could be checked.
func (d askFormDriver) typeCustom(ctx context.Context, num int, text string, multi bool) (tall bool, err error) {
	if err := d.focus(ctx, num); err != nil {
		return false, err
	}
	form, ok, err := d.read(ctx)
	if err != nil {
		return false, err
	}
	row, found := form.Row(num)
	shown := strings.Join(strings.Fields(row.Text), " ")
	ambiguous := !multi && strings.HasSuffix(shown, " ✔")
	switch {
	case ok && found && !ambiguous && shown == strings.Join(strings.Fields(text), " ") && shown != tuipending.AskCustomRowLabel:
		return false, nil // already there from an earlier attempt
	case !ok || !found || shown != tuipending.AskCustomRowLabel:
		return false, d.fail(ctx, "an empty free-text row")
	}
	if err := d.r.tmux.SendLiteral(ctx, d.r.projectName, d.window, text); err != nil {
		return false, fmt.Errorf("directorsess/runtime: type custom text: %w", err)
	}
	err = d.wait(ctx, "the typed text", func(form tuipending.AskForm, ok bool) bool {
		row, found := form.Row(num)
		tall = ok && !form.OnAction && askTailMatches(form, text)
		return tall || (ok && found && withoutSpace(row.Text) == withoutSpace(text))
	})
	return tall, err
}

// askTailMatches reports whether the pane shows only the end of text, because
// the first line of the free-text row is off screen.
func askTailMatches(form tuipending.AskForm, text string) bool {
	return form.Tail != "" && strings.HasSuffix(withoutSpace(text), withoutSpace(form.Tail))
}

// focus moves the cursor from wherever it is to row num and confirms it.
func (d askFormDriver) focus(ctx context.Context, num int) error {
	form, ok, err := d.read(ctx)
	if err != nil {
		return err
	}
	if !ok || form.Cursor == 0 {
		return d.fail(ctx, "a visible cursor")
	}
	key, steps := "Down", num-form.Cursor
	if steps < 0 {
		key, steps = "Up", -steps
	}
	for range steps {
		if err := d.key(ctx, key); err != nil {
			return err
		}
	}
	return d.wait(ctx, fmt.Sprintf("the cursor on row %d", num), func(form tuipending.AskForm, ok bool) bool {
		return ok && form.Cursor == num
	})
}

// position returns the index of the question on screen, len(specs) for the
// review screen, or -1 when neither can be identified.
func (d askFormDriver) position(form tuipending.AskForm, ok bool) int {
	switch {
	case !ok:
		return -1
	case form.Review():
		return len(d.specs)
	}
	for _, match := range []func(form tuipending.AskForm, question string) bool{askQuestionEqual, askQuestionSimilar} {
		found := -1
		for i, spec := range d.specs {
			if !match(form, spec.Question) || !askOptionsMatch(form, spec.Options) {
				continue
			}
			if found >= 0 {
				return -1 // ambiguous
			}
			found = i
		}
		if found >= 0 {
			return found
		}
	}
	return -1
}

// withoutSpace makes text comparable regardless of where the pane wrapped it.
func withoutSpace(s string) string { return strings.Join(strings.Fields(s), "") }

func askQuestionEqual(form tuipending.AskForm, question string) bool {
	return form.Question != "" && withoutSpace(form.Question) == withoutSpace(question)
}

// askQuestionSimilar accepts the visible end of a question whose top is cut
// off, or a long question that only differs after its first
// askUserQuestionMatchPrefixChars characters.
func askQuestionSimilar(form tuipending.AskForm, question string) bool {
	shown, want := withoutSpace(form.Question), withoutSpace(question)
	if form.Clipped {
		return shown != "" && strings.HasSuffix(want, shown)
	}
	s, w := []rune(shown), []rune(want)
	const n = askUserQuestionMatchPrefixChars
	return len(s) >= n && len(w) >= n && slices.Equal(s[:n], w[:n])
}

// askOptionsMatch reports whether the numbered rows are exactly options plus
// the free-text row. Labels may wrap and are followed by their description.
func askOptionsMatch(form tuipending.AskForm, options []string) bool {
	if len(form.Rows) != len(options)+1 {
		return false
	}
	for i, option := range options {
		row, ok := form.Row(i + 1)
		want := withoutSpace(option)
		if !ok || !strings.HasPrefix(want, withoutSpace(row.Label)) || !strings.HasPrefix(withoutSpace(row.Text), want) {
			return false
		}
	}
	return true
}

func (d askFormDriver) waitPosition(ctx context.Context, want int) error {
	what := "the review screen"
	if want < len(d.specs) {
		what = fmt.Sprintf("question %d %q", want+1, d.specs[want].Question)
	}
	return d.wait(ctx, what, func(form tuipending.AskForm, ok bool) bool {
		return d.position(form, ok) == want
	})
}

func (d askFormDriver) key(ctx context.Context, key string) error {
	if err := d.r.tmux.SendKey(ctx, d.r.projectName, d.window, key); err != nil {
		return fmt.Errorf("directorsess/runtime: send key %q: %w", key, err)
	}
	return nil
}

func (d askFormDriver) capture(ctx context.Context) (string, error) {
	pane, err := d.r.tmux.CapturePane(ctx, d.r.projectName, d.window, pendingPromptCaptureLines)
	if err != nil {
		return "", fmt.Errorf("directorsess/runtime: capture question form: %w", err)
	}
	return pane, nil
}

func (d askFormDriver) read(ctx context.Context) (tuipending.AskForm, bool, error) {
	pane, err := d.capture(ctx)
	if err != nil {
		return tuipending.AskForm{}, false, err
	}
	form, ok := tuipending.ParseAskForm(pane)
	return form, ok, nil
}

// wait polls until cond holds. It sends no keys.
func (d askFormDriver) wait(ctx context.Context, what string, cond func(form tuipending.AskForm, ok bool) bool) error {
	timeout, interval := askFormTimeout, askUserQuestionSubmitPollInterval
	if d.r.askUserQuestionSubmitDrainTimeout != 0 {
		timeout = d.r.askUserQuestionSubmitDrainTimeout
	}
	if d.r.askUserQuestionSubmitPollInterval != 0 {
		interval = d.r.askUserQuestionSubmitPollInterval
	}
	for deadline := time.Now().Add(timeout); ; {
		form, ok, err := d.read(ctx)
		if err != nil {
			return err
		}
		if cond(form, ok) {
			return nil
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

// fail reports that the form did not show what was expected.
func (d askFormDriver) fail(ctx context.Context, want string) error {
	pane, err := d.capture(ctx)
	if err != nil {
		return err
	}
	return fmt.Errorf("%w does not show %s; pane: %s", ErrQuestionFormState, want, sanitizeAskUserQuestionPaneExcerpt(pane))
}
