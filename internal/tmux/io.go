package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"orcha/internal/conversation"
)

// WindowState captures the current process and recent pane output for a tmux
// window.
type WindowState struct {
	CurrentCommand string
	Pane           string
}

// inlinePromptThreshold is the max prompt size that is sent via send-keys
// directly. Larger prompts go through a buffer file to avoid argv limits and
// to preserve whitespace faithfully.
const inlinePromptThreshold = 2048

const (
	sendPromptMaxRetries   = 3
	sendPromptRetryBackoff = 150 * time.Millisecond
	// sendPromptCaptureLines=0 captures the full current visible pane (no -S
	// scrollback flag). This is intentional: we want every blank terminal row
	// below the cursor, so that a short cat/shell session correctly shows blank
	// rows at the bottom of the screen rather than content rows.
	sendPromptCaptureLines = 0
	// sendPromptCheckLines is the number of rows scanned below the cursor by
	// promptStillInInput. Claude Code renders a separator + status bar (≈2 rows)
	// plus optional padding below the active input line, so 4 covers all current
	// footer layouts with room to spare.
	sendPromptCheckLines = 4
	// sendPromptPasteRenderTimeout is how long to wait for paste-buffer content
	// to appear in the pane before sending Enter.
	sendPromptPasteRenderTimeout = 4 * time.Second
	// sendPromptPasteRenderInterval is the poll interval while waiting.
	sendPromptPasteRenderInterval = 20 * time.Millisecond
	// maxPasteNeedleLen caps the needle used by waitForPasteRendered and
	// promptStillInInput so that a long last line that wraps across terminal
	// rows is never passed as a single substring to strings.Contains — no
	// individual row would contain it and the match would always fail.
	maxPasteNeedleLen = 80
	// pasteNeedleMargin is subtracted from the pane width when computing the
	// effective needle cap. Claude Code's TUI input box uses ~3 cols of left
	// padding; 5 gives a conservative buffer so the needle always fits on one
	// row even on narrow panes.
	pasteNeedleMargin = 5
	// claudeFoldedPasteMarker is the prefix Claude Code v2.1+ renders in the
	// input box when a multi-line paste is folded into a placeholder. When this
	// string appears in the pane, the paste has been received and we can send
	// Enter without waiting for the raw-text needle.
	claudeFoldedPasteMarker = "[Pasted text #"
	// codexFoldedPasteMarker is the prefix the codex CLI composer renders when
	// a long paste is folded into a placeholder, e.g. "[Pasted Content 2309
	// chars]". Recognising it lets waitForPasteRendered confirm codex-director
	// paste delivery the same way it does for Claude Code's own fold marker.
	codexFoldedPasteMarker = "[Pasted Content "

	// sendPromptPasteSettleDelay is the pause inserted between paste-buffer
	// completion and the first Enter on the long-prompt branch. Claude's
	// terminal parser needs this time to process \e[201~ and exit
	// bracketed-paste mode before \r arrives; without it Enter can be absorbed
	// into the paste content rather than interpreted as a submit.
	sendPromptPasteSettleDelay = 100 * time.Millisecond
	// sendPromptVerifyConfirmDelay is the pause between a "needle gone" capture
	// and the confirming second capture. A single capture during a mid-redraw
	// window can return stale state; the second capture must also show the
	// needle absent before SendPrompt treats the send as successful.
	sendPromptVerifyConfirmDelay = 100 * time.Millisecond
)

var promptBufferSeq atomic.Uint64

// ErrPromptNotSubmitted marks a SendPrompt / SendPromptVerified failure that
// happened before Enter was pressed, so the runtime cannot have received the
// prompt as a turn. Any other error from those calls may follow a submission
// that already reached the runtime: a caller that must not send a prompt
// twice treats it as possibly delivered.
var ErrPromptNotSubmitted = errors.New("tmux: prompt not submitted")

func notSubmitted(err error) error {
	return fmt.Errorf("%w: %w", ErrPromptNotSubmitted, err)
}

// SendPrompt delivers a prompt to the given window and presses Enter.
//
// The prompt is sent as a literal string: tmux does not interpret shell
// metacharacters or tmux key names in its content. Long prompts are routed
// through `tmux load-buffer` to sidestep argv limits.
func (c *Client) SendPrompt(ctx context.Context, session, window, prompt string) error {
	if err := validateName(session); err != nil {
		return notSubmitted(err)
	}
	if strings.TrimSpace(window) == "" {
		return notSubmitted(errors.New("tmux: window name is required"))
	}

	target := windowTarget(session, window)

	pw := c.paneWidth(ctx, target)
	effectiveMax := pw - pasteNeedleMargin
	if effectiveMax < 10 {
		effectiveMax = 10
	}
	if effectiveMax > maxPasteNeedleLen {
		effectiveMax = maxPasteNeedleLen
	}

	if len(prompt) > inlinePromptThreshold {
		if err := c.sendViaBuffer(ctx, target, prompt); err != nil {
			return notSubmitted(err)
		}
		if err := c.waitForPasteRendered(ctx, target, pasteNeedleN(prompt, effectiveMax), nil); err != nil {
			return notSubmitted(err)
		}
		// Give Claude's terminal parser time to process \e[201~ and exit
		// bracketed-paste mode before \r arrives; without this Enter can be
		// absorbed into paste content rather than interpreted as a submit.
		time.Sleep(sendPromptPasteSettleDelay)
	} else if prompt != "" {
		if _, err := c.run(ctx, "send-keys", "-t", target, "-l", "--", prompt); err != nil {
			return notSubmitted(fmt.Errorf("send-keys to %s: %w", target, err))
		}
	}

	if _, err := c.run(ctx, "send-keys", "-t", target, "Enter"); err != nil {
		return notSubmitted(fmt.Errorf("send Enter to %s: %w", target, err))
	}

	// Empty-prompt ("press Enter only") skips verification — there is nothing
	// to detect in the pane.
	if prompt == "" {
		return nil
	}

	needle := pasteNeedleN(prompt, effectiveMax)

	pane, err := c.CapturePane(ctx, session, window, sendPromptCaptureLines)
	if err != nil {
		return fmt.Errorf("capture-pane after send to %s: %w", target, err)
	}
	if promptDelivered(pane, needle, c.cursorRow(ctx, target)) {
		// Needle appears gone and no folded-paste marker remains; confirm with
		// a second capture to rule out a transient mid-redraw false negative
		// (e.g. cursor_y briefly out of range, or capture returning stale
		// state during a screen redraw).
		time.Sleep(sendPromptVerifyConfirmDelay)
		pane2, err2 := c.CapturePane(ctx, session, window, sendPromptCaptureLines)
		if err2 == nil && promptDelivered(pane2, needle, c.cursorRow(ctx, target)) {
			return nil
		}
		// Second capture shows needle or fold marker present (or failed) —
		// treat the first capture as a false negative and fall through to the
		// retry loop.
	}

	for i := 0; i < sendPromptMaxRetries; i++ {
		time.Sleep(sendPromptRetryBackoff)
		if _, err := c.run(ctx, "send-keys", "-t", target, "Enter"); err != nil {
			return fmt.Errorf("send Enter to %s: %w", target, err)
		}
		pane, err = c.CapturePane(ctx, session, window, sendPromptCaptureLines)
		if err != nil {
			return fmt.Errorf("capture-pane after send to %s: %w", target, err)
		}
		if promptDelivered(pane, needle, c.cursorRow(ctx, target)) {
			// Same double-check before declaring success from the retry path.
			time.Sleep(sendPromptVerifyConfirmDelay)
			pane2, err2 := c.CapturePane(ctx, session, window, sendPromptCaptureLines)
			if err2 == nil && promptDelivered(pane2, needle, c.cursorRow(ctx, target)) {
				return nil
			}
			// False negative — consume this retry slot and try again.
		}
	}

	return fmt.Errorf("tmux: send-keys Enter to %s: prompt still in input after %d attempts", target, sendPromptMaxRetries+1)
}

// SendLiteral sends text to the window without pressing Enter. Unlike
// SendPrompt, this does not append a newline — use it to type text into an
// already-focused input field (e.g. the "Other" free-text box of an
// AskUserQuestion form) before a separate Enter or key press commits it.
func (c *Client) SendLiteral(ctx context.Context, session, window, text string) error {
	if err := validateName(session); err != nil {
		return err
	}
	if strings.TrimSpace(window) == "" {
		return errors.New("tmux: window name is required")
	}
	if text == "" {
		return nil
	}
	// tmux splits commands at a trailing semicolon even after -l --.
	if prefix, ok := strings.CutSuffix(text, ";"); ok {
		text = prefix + `\;`
	}
	target := windowTarget(session, window)
	if _, err := c.run(ctx, "send-keys", "-t", target, "-l", "--", text); err != nil {
		return fmt.Errorf("send-literal to %s: %w", target, err)
	}
	return nil
}

// SendKey sends a single named key to the window without the -l literal flag,
// so tmux interprets key names (e.g. "Down", "Up", "Space", "Enter").
// Use this for interactive-form navigation where the target process reads raw
// key codes rather than text lines.
func (c *Client) SendKey(ctx context.Context, session, window, key string) error {
	return c.SendKeys(ctx, session, window, key)
}

// SendKeys is SendKey for several keys, delivered together by one tmux command.
func (c *Client) SendKeys(ctx context.Context, session, window string, keys ...string) error {
	if err := validateName(session); err != nil {
		return err
	}
	if strings.TrimSpace(window) == "" {
		return errors.New("tmux: window name is required")
	}
	if len(keys) == 0 || slices.ContainsFunc(keys, func(key string) bool { return strings.TrimSpace(key) == "" }) {
		return errors.New("tmux: key name is required")
	}
	target := windowTarget(session, window)
	if _, err := c.run(ctx, append([]string{"send-keys", "-t", target}, keys...)...); err != nil {
		return fmt.Errorf("send-key %q to %s: %w", strings.Join(keys, " "), target, err)
	}
	return nil
}

// CapturePane returns up to the last N lines of scrollback for the window.
// A lastN of 0 or negative captures the current visible pane only.
func (c *Client) CapturePane(ctx context.Context, session, window string, lastN int) (string, error) {
	return c.capturePane(ctx, session, window, lastN, false)
}

// CapturePaneStyled is CapturePane with terminal styling preserved.
func (c *Client) CapturePaneStyled(ctx context.Context, session, window string, lastN int) (string, error) {
	return c.capturePane(ctx, session, window, lastN, true)
}

func (c *Client) capturePane(ctx context.Context, session, window string, lastN int, styled bool) (string, error) {
	if err := validateName(session); err != nil {
		return "", err
	}
	if strings.TrimSpace(window) == "" {
		return "", errors.New("tmux: window name is required")
	}

	target := windowTarget(session, window)
	args := []string{"capture-pane", "-t", target, "-p"}
	if styled {
		args = append(args, "-e")
	}
	if lastN > 0 {
		args = append(args, "-S", fmt.Sprintf("-%d", lastN))
	}

	out, err := c.run(ctx, args...)
	if err != nil {
		if isMissingTarget(err) {
			return "", fmt.Errorf("%w: %s", ErrWindowNotFound, target)
		}
		return "", fmt.Errorf("capture-pane %s: %w", target, err)
	}
	return string(out), nil
}

// CurrentCommand returns tmux's current foreground command for the window's
// active pane. For an OpenCode worker it reports the runtime monitored by
// the pane supervisor.
func (c *Client) CurrentCommand(ctx context.Context, session, window string) (string, error) {
	if err := validateName(session); err != nil {
		return "", err
	}
	if strings.TrimSpace(window) == "" {
		return "", errors.New("tmux: window name is required")
	}

	target := windowTarget(session, window)
	format := "#{?#{" + opencodeWorkerPaneOption + "},#{?pane_dead,dead,opencode},#{pane_current_command}}"
	out, err := c.run(ctx, "display-message", "-p", "-t", target, format)
	if err != nil {
		if isMissingTarget(err) {
			return "", fmt.Errorf("%w: %s", ErrWindowNotFound, target)
		}
		return "", fmt.Errorf("display-message %s current command: %w", target, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// PaneExit reports whether the window's active pane is dead (retained by
// tmux's remain-on-exit). status is the process exit code, or empty when tmux
// has none to report. A missing window may report not dead: tmux's
// display-message succeeds with empty output for unknown targets.
func (c *Client) PaneExit(ctx context.Context, session, window string) (dead bool, status string, err error) {
	if err := validateName(session); err != nil {
		return false, "", err
	}
	if strings.TrimSpace(window) == "" {
		return false, "", errors.New("tmux: window name is required")
	}

	target := windowTarget(session, window)
	out, err := c.run(ctx, "display-message", "-p", "-t", target, "#{pane_dead}:#{pane_dead_status}")
	if err != nil {
		if isMissingTarget(err) {
			return false, "", fmt.Errorf("%w: %s", ErrWindowNotFound, target)
		}
		return false, "", fmt.Errorf("display-message %s pane exit: %w", target, err)
	}
	flag, code, _ := strings.Cut(strings.TrimSpace(string(out)), ":")
	if flag != "1" {
		return false, "", nil
	}
	return true, code, nil
}

// InspectWindow returns the current foreground command plus recent pane output.
func (c *Client) InspectWindow(ctx context.Context, session, window string, lastN int) (WindowState, error) {
	command, err := c.CurrentCommand(ctx, session, window)
	if err != nil {
		return WindowState{}, err
	}

	pane, err := c.CapturePane(ctx, session, window, lastN)
	if err != nil {
		return WindowState{}, err
	}

	return WindowState{
		CurrentCommand: command,
		Pane:           pane,
	}, nil
}

// PanePID returns the PID of the foreground process in the window's active pane.
func (c *Client) PanePID(ctx context.Context, session, window string) (int, error) {
	if err := validateName(session); err != nil {
		return 0, err
	}
	if strings.TrimSpace(window) == "" {
		return 0, errors.New("tmux: window name is required")
	}

	target := windowTarget(session, window)
	out, err := c.run(ctx, "display-message", "-p", "-F", "#{pane_pid}", "-t", target)
	if err != nil {
		if isMissingTarget(err) {
			return 0, fmt.Errorf("%w: %s", ErrWindowNotFound, target)
		}
		return 0, fmt.Errorf("display-message pane_pid %s: %w", target, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse pane pid %q: %w", strings.TrimSpace(string(out)), err)
	}
	return pid, nil
}

// cursorRow returns the 0-indexed row of the cursor in the target pane via
// display-message #{cursor_y}. Returns -1 if the position cannot be determined
// (missing target, parse error, etc.) so callers can fall back gracefully.
func (c *Client) cursorRow(ctx context.Context, target string) int {
	out, err := c.run(ctx, "display-message", "-p", "-t", target, "#{cursor_y}")
	if err != nil {
		return -1
	}
	row, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return -1
	}
	return row
}

// paneWidth returns the column width of the target pane via display-message
// #{pane_width}. Returns maxPasteNeedleLen on any error or zero value so that
// callers fall back to the conservative global cap.
func (c *Client) paneWidth(ctx context.Context, target string) int {
	out, err := c.run(ctx, "display-message", "-p", "-t", target, "#{pane_width}")
	if err != nil {
		return maxPasteNeedleLen
	}
	w, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || w <= 0 {
		return maxPasteNeedleLen
	}
	return w
}

// waitForPasteRendered polls capture-pane until the paste is visible in the
// pane. Three acceptance forms are recognised: (1) the raw-text needle
// appears anywhere in the pane — the behaviour for Claude Code pre-2.1 that
// displays paste verbatim; (2) the pane contains claudeFoldedPasteMarker —
// the folded-placeholder form introduced in Claude Code v2.1+; (3) the pane
// contains codexFoldedPasteMarker — the folded-placeholder form the codex CLI
// composer renders for long pastes. Returns an error if none of these
// conditions is satisfied within sendPromptPasteRenderTimeout.
func (c *Client) waitForPasteRendered(ctx context.Context, target, needle string, draftVisible func(string) bool) error {
	if draftVisible == nil {
		draftVisible = func(pane string) bool {
			return promptStillInInput(pane, needle, -1) ||
				strings.Contains(pane, claudeFoldedPasteMarker) ||
				strings.Contains(pane, codexFoldedPasteMarker)
		}
	}
	deadline := time.Now().Add(sendPromptPasteRenderTimeout)
	pollTicker := time.NewTicker(sendPromptPasteRenderInterval)
	defer pollTicker.Stop()
	for {
		out, err := c.run(ctx, "capture-pane", "-t", target, "-p")
		if err != nil {
			return fmt.Errorf("capture-pane waiting for paste on %s: %w", target, err)
		}
		if draftVisible(string(out)) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("tmux: paste to %s: content not visible after %s", target, sendPromptPasteRenderTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pollTicker.C:
		}
	}
}

func (c *Client) sendViaBuffer(ctx context.Context, target, prompt string) error {
	if err := c.checkBracketedPaste(ctx, target); err != nil {
		return err
	}

	f, err := os.CreateTemp("", "orcha-prompt-*.txt")
	if err != nil {
		return fmt.Errorf("create prompt buffer: %w", err)
	}
	path := f.Name()
	defer os.Remove(path)

	if _, err := f.WriteString(prompt); err != nil {
		f.Close()
		return fmt.Errorf("write prompt buffer: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close prompt buffer: %w", err)
	}

	bufferName := nextPromptBufferName()
	if _, err := c.run(ctx, "load-buffer", "-b", bufferName, path); err != nil {
		return fmt.Errorf("load-buffer: %w", err)
	}
	defer func() {
		_, _ = c.run(ctx, "delete-buffer", "-b", bufferName)
	}()

	if _, err := c.run(ctx, "paste-buffer", "-b", bufferName, "-t", target, "-d", "-p"); err != nil {
		return fmt.Errorf("paste-buffer to %s: %w", target, err)
	}
	return nil
}

// checkBracketedPaste verifies the target pane has bracketed-paste mode
// enabled before a long prompt is delivered via paste-buffer. Unlike
// paneWidth, which falls back to a default on error, this fails loudly on any
// non-"1" reading: silently guessing here is exactly the failure mode this
// fix closes, so an unknown bracketed-paste state must refuse the send rather
// than risk it being split into multiple submissions.
func (c *Client) checkBracketedPaste(ctx context.Context, target string) error {
	out, err := c.run(ctx, "display-message", "-p", "-t", target, "#{bracket_paste_flag}")
	if err != nil {
		return fmt.Errorf("tmux: pane %s: bracketed-paste state unavailable: %w", target, err)
	}
	if val := strings.TrimSpace(string(out)); val != "1" {
		return fmt.Errorf("tmux: pane %s: bracketed-paste mode not enabled (bracket_paste_flag=%q); refusing to send long prompt", target, val)
	}
	return nil
}

func nextPromptBufferName() string {
	return fmt.Sprintf("orcha-prompt-%d", promptBufferSeq.Add(1))
}

// pasteNeedle delegates to conversation.PasteNeedle so that both the pane-
// scrape path and the JSONL verifier always agree on the needle value.
func pasteNeedle(prompt string) string {
	return conversation.PasteNeedle(prompt)
}

// pasteNeedleN delegates to conversation.PasteNeedleN so that the pane-scrape
// path and the JSONL verifier always agree on the needle value — including
// the right-trim of trailing whitespace and the trailing-maxLen-bytes
// truncation that keeps the needle within a single terminal row.
func pasteNeedleN(prompt string, maxLen int) string {
	return conversation.PasteNeedleN(prompt, maxLen)
}

// SendPromptVerified delivers prompt to window exactly like SendPrompt, then
// calls verify to confirm that the runtime recorded the turn. On false from
// verify, Enter is resent up to sendPromptMaxRetries times. A non-nil error
// from verify is propagated immediately. After all retries are exhausted with
// false, a descriptive error is returned.
//
// verify passing is necessary but not sufficient: if a folded-paste
// placeholder is still sitting in the active composer, the runtime has not
// actually submitted the prompt even though verify may have observed a turn
// (e.g. a prior one), so that case is also treated as not-yet-delivered and
// retried the same way a false verify result is.
func (c *Client) SendPromptVerified(ctx context.Context, session, window, prompt string, verify func(context.Context) (bool, error)) error {
	return c.sendPromptVerified(ctx, session, window, prompt, verify, false)
}

// SendCodexPromptVerified stages a follow-up once and retries Enter only while
// the composer holds the draft. A nil verifier is for local slash commands,
// which can clear the draft without recording a rollout turn.
func (c *Client) SendCodexPromptVerified(ctx context.Context, session, window, prompt string, verify func(context.Context) (bool, error)) error {
	return c.sendPromptVerified(ctx, session, window, prompt, verify, true)
}

func (c *Client) sendPromptVerified(ctx context.Context, session, window, prompt string, verify func(context.Context) (bool, error), codex bool) error {
	if err := validateName(session); err != nil {
		return notSubmitted(err)
	}
	if strings.TrimSpace(window) == "" {
		return notSubmitted(errors.New("tmux: window name is required"))
	}

	target := windowTarget(session, window)

	var codexTurnActive bool
	if codex && verify != nil && prompt != "" {
		pane, err := c.CapturePane(ctx, session, window, sendPromptCaptureLines)
		if err != nil {
			return notSubmitted(err)
		}
		codexTurnActive = codexBusyComposer(pane, c.cursorRow(ctx, target))
	}

	buffered := len(prompt) > inlinePromptThreshold || (codex && strings.ContainsAny(prompt, "\r\n"))
	if buffered {
		if err := c.sendViaBuffer(ctx, target, prompt); err != nil {
			return notSubmitted(err)
		}
	} else if prompt != "" {
		if _, err := c.run(ctx, "send-keys", "-t", target, "-l", "--", prompt); err != nil {
			return notSubmitted(fmt.Errorf("send-keys to %s: %w", target, err))
		}
	}
	if buffered || (codex && verify == nil && prompt != "") {
		var draftVisible func(string) bool
		if codex {
			draftVisible = func(pane string) bool {
				return codexComposerContainsDraft(pane, prompt, c.cursorRow(ctx, target))
			}
		}
		if err := c.waitForPasteRendered(ctx, target, pasteNeedle(prompt), draftVisible); err != nil {
			return notSubmitted(err)
		}
		time.Sleep(sendPromptPasteSettleDelay)
	}

	if _, err := c.run(ctx, "send-keys", "-t", target, "Enter"); err != nil {
		return notSubmitted(fmt.Errorf("send Enter to %s: %w", target, err))
	}

	// The empty-prompt ("press Enter only") path skips verification entirely
	// and returns immediately, matching SendPrompt's behavior (AC5) — there is
	// no prompt content to fold or verify a turn for.
	if prompt == "" {
		return nil
	}
	if codex {
		return c.verifyCodexSubmission(ctx, session, window, target, prompt, codexTurnActive, verify)
	}

	// foldedSeen records whether the most recent attempt found a folded-paste
	// placeholder still sitting in the active composer, so the exhausted-retry
	// error below can describe that specific reason instead of the generic
	// "did not record a user turn" message, which would be inaccurate when
	// verify did in fact observe a turn.
	foldedSeen := false

	// attempt runs the verify+folded-marker check for one Enter press. It
	// reports done=true only when both verify (if non-nil) reports the turn
	// was recorded AND no folded-paste marker remains in the composer — a nil
	// verify vacuously passes the first half, so a folded marker still blocks
	// success on that path too (AC4). The folded-marker check always runs,
	// even when verify reports false, so foldedSeen (and thus the
	// exhausted-retry error message) reflects the composer's actual state
	// instead of being short-circuited by a false verify result.
	attempt := func() (done bool, err error) {
		verified := true
		if verify != nil {
			ok, verr := verify(ctx)
			if verr != nil {
				return false, fmt.Errorf("tmux: verify user turn for %s: %w", target, verr)
			}
			verified = ok
		}
		folded, ferr := c.foldedPasteStillInInput(ctx, session, window, target)
		if ferr != nil {
			return false, fmt.Errorf("tmux: verify user turn for %s: %w", target, ferr)
		}
		foldedSeen = folded
		return verified && !folded, nil
	}

	done, err := attempt()
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	for i := 0; i < sendPromptMaxRetries; i++ {
		backoff := time.NewTimer(sendPromptRetryBackoff)
		select {
		case <-ctx.Done():
			backoff.Stop()
			return ctx.Err()
		case <-backoff.C:
		}
		if _, err := c.run(ctx, "send-keys", "-t", target, "Enter"); err != nil {
			return fmt.Errorf("send Enter to %s: %w", target, err)
		}
		done, err = attempt()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}

	if foldedSeen {
		return fmt.Errorf("tmux: prompt to %s: folded paste still in input after %d Enter attempts", target, sendPromptMaxRetries+1)
	}
	return fmt.Errorf("tmux: prompt to %s: claude did not record a user turn after %d Enter attempts", target, sendPromptMaxRetries+1)
}

func (c *Client) verifyCodexSubmission(ctx context.Context, session, window, target, prompt string, turnWasActive bool, verify func(context.Context) (bool, error)) error {
	for attempt := 0; ; attempt++ {
		if verify != nil {
			ok, err := verify(ctx)
			if err != nil {
				return fmt.Errorf("tmux: verify user turn for %s: %w", target, err)
			}
			if ok {
				return nil
			}
		} else {
			// Give the TUI time to redraw after Enter on a local command.
			time.Sleep(sendPromptRetryBackoff)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		pane, err := c.CapturePane(ctx, session, window, sendPromptCaptureLines)
		if err != nil {
			return err
		}
		cursorRow := c.cursorRow(ctx, target)
		if codexComposerContainsDraft(pane, prompt, cursorRow) {
			if attempt < sendPromptMaxRetries {
				if err := c.SendKey(ctx, session, window, "Enter"); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("tmux: prompt to %s: draft still in Codex composer after %d Enter attempts", target, attempt+1)
		}
		if verify == nil {
			return nil
		}
		// Only existing turns can accept steering without starting a new
		// rollout turn. An idle send still requires the matching user row.
		if turnWasActive && codexBusyComposer(pane, cursorRow) {
			col, err := c.run(ctx, "display-message", "-p", "-t", target, "#{cursor_x}")
			// An empty Codex composer puts the cursor after "› ", even
			// when it shows a placeholder in the rest of the row.
			if err == nil && strings.TrimSpace(string(col)) == "2" {
				return nil
			}
		}
		return fmt.Errorf("tmux: prompt to %s: Codex did not record the user turn", target)
	}
}

func codexBusyComposer(pane string, cursorRow int) bool {
	lines := strings.Split(pane, "\n")
	if cursorRow < 0 || cursorRow >= len(lines) || !strings.HasPrefix(lines[cursorRow], "›") {
		return false
	}
	for i := cursorRow - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			// The working status is immediately above the composer,
			// separated by blank lines.
			return (strings.HasPrefix(line, "• ") || strings.HasPrefix(line, "◦ ")) &&
				strings.Contains(line, "• esc to interrupt)")
		}
	}
	return false
}

func codexComposerContainsDraft(pane, prompt string, cursorRow int) bool {
	lines := strings.Split(strings.TrimRight(pane, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		draft, ok := strings.CutPrefix(line, "›")
		if !ok {
			continue
		}
		// Codex wraps composer text across indented rows. The last composer
		// glyph distinguishes the draft from the submitted prompt above it.
		end := i + 1
		for end < len(lines) && (strings.HasPrefix(lines[end], "  ") || lines[end] == "") {
			end++
		}
		if cursorRow < i || cursorRow >= end {
			return false
		}
		composer := draft + "\n" + strings.Join(lines[i+1:end], "\n")
		// Ignore spaces inserted by wrapping, including breaks within words.
		needle := strings.Join(strings.Fields(pasteNeedle(prompt)), "")
		return strings.Contains(draft, codexFoldedPasteMarker) ||
			(needle != "" && strings.Contains(strings.Join(strings.Fields(composer), ""), needle))
	}
	return false
}

// foldedPasteStillInInput reports whether a folded-paste placeholder is still
// present in the active input region of the window's pane.
func (c *Client) foldedPasteStillInInput(ctx context.Context, session, window, target string) (bool, error) {
	pane, err := c.CapturePane(ctx, session, window, sendPromptCaptureLines)
	if err != nil {
		return false, fmt.Errorf("capture-pane checking folded paste on %s: %w", target, err)
	}
	return activeInputHasFoldedPaste(pane, c.cursorRow(ctx, target)), nil
}

// activeInputRegion splits pane into lines (dropping a single trailing empty
// line from capture-pane's output) and returns the [start, end) slice bounds
// of the active input region, anchored to cursorRow the same way
// promptStillInInput and activeInputHasFoldedPaste both need it. ok is false
// when cursorRow points past the end of the captured pane, meaning the region
// cannot be determined.
func activeInputRegion(pane string, cursorRow int) (lines []string, start, end int, ok bool) {
	lines = strings.Split(pane, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	start, end = 0, len(lines)
	if cursorRow >= 0 {
		start = cursorRow
		if start >= len(lines) {
			return lines, 0, 0, false
		}
		end = cursorRow + sendPromptCheckLines + 1
		if end > len(lines) {
			end = len(lines)
		}
	}
	return lines, start, end, true
}

// activeInputHasFoldedPaste reports whether a folded-paste placeholder for
// either supported runtime (claudeFoldedPasteMarker or codexFoldedPasteMarker)
// is still present in the active input region of the captured pane. It scans
// the same cursor-anchored region as promptStillInInput so the two checks
// stay in agreement: a folded marker sitting in scrollback above the input
// must not spuriously block success.
func activeInputHasFoldedPaste(pane string, cursorRow int) bool {
	lines, start, end, ok := activeInputRegion(pane, cursorRow)
	if !ok {
		return false
	}
	for _, line := range lines[start:end] {
		if strings.Contains(line, claudeFoldedPasteMarker) || strings.Contains(line, codexFoldedPasteMarker) {
			return true
		}
	}
	return false
}

// promptDelivered reports whether pane shows the prompt as having left the
// active input: the needle is gone AND no folded-paste marker remains. A
// folded-paste placeholder still sitting in the composer means the runtime
// received the paste but has not submitted it — reporting success on the
// needle check alone would be a false positive in that case.
func promptDelivered(pane, needle string, cursorRow int) bool {
	return !promptStillInInput(pane, needle, cursorRow) && !activeInputHasFoldedPaste(pane, cursorRow)
}

// promptStillInInput reports whether needle appears in the active input region
// of the captured pane.
//
// cursorRow is the 0-indexed row of the terminal cursor, obtained via
// display-message #{cursor_y}. When >= 0 the scan covers rows
// [cursorRow, cursorRow+sendPromptCheckLines], which anchors the search to the
// current input line and its footer regardless of where that line falls in a
// tall terminal. A cat/shell session leaves the cursor on the blank line below
// any echoed output, so starting from cursorRow skips the echoed text and
// avoids false positives.
//
// When cursorRow is -1 (cursor position unavailable), the full visible pane is
// scanned. Claude Code redraws the screen on submission so the needle
// disappears; unit-test mock runners that return no cursor position rely on
// this fallback.
func promptStillInInput(pane, needle string, cursorRow int) bool {
	lines, start, end, ok := activeInputRegion(pane, cursorRow)
	if !ok {
		return false
	}

	for _, line := range lines[start:end] {
		if strings.Contains(line, needle) {
			return true
		}
	}
	if cursorRow >= 0 {
		for i := cursorRow; i >= 0; i-- {
			if !strings.Contains(lines[i], "❯") {
				continue
			}
			blockEnd := cursorRow + sendPromptCheckLines + 1
			if blockEnd > len(lines) {
				blockEnd = len(lines)
			}
			if normalizedContains(strings.Join(lines[i:blockEnd], " "), needle) {
				return true
			}
			for _, line := range lines[i:blockEnd] {
				if strings.Contains(line, needle) {
					return true
				}
			}
			break
		}
	}
	return false
}

func normalizedContains(haystack, needle string) bool {
	return strings.Contains(strings.Join(strings.Fields(haystack), " "), strings.Join(strings.Fields(needle), " "))
}
