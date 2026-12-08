package tmux

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// PasteText delivers text as one bracketed paste, so that the program in the
// window cannot mistake any of it for key presses. It sends no Enter.
func (c *Client) PasteText(ctx context.Context, session, window, text string) error {
	if err := validateName(session); err != nil {
		return err
	}
	return c.sendViaBuffer(ctx, windowTarget(session, window), text)
}

// GrowWindow makes the window at least height lines tall and returns a function
// that puts its size back. It does nothing to a window already that tall.
func (c *Client) GrowWindow(ctx context.Context, session, window string, height int) (func(), error) {
	if err := validateName(session); err != nil {
		return nil, err
	}
	target := windowTarget(session, window)
	out, err := c.run(ctx, "display-message", "-p", "-t", target, "#{window_height}")
	if err != nil {
		return nil, fmt.Errorf("window height of %s: %w", target, err)
	}
	old, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, fmt.Errorf("window height of %s: %w", target, err)
	}
	if old >= height {
		return func() {}, nil
	}
	if _, err := c.run(ctx, "resize-window", "-t", target, "-y", strconv.Itoa(height)); err != nil {
		return nil, fmt.Errorf("resize %s: %w", target, err)
	}
	return func() {
		// Restore even when the request has been cancelled.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = c.run(ctx, "resize-window", "-t", target, "-y", strconv.Itoa(old))
		// resize-window pins the size; let attached clients drive it again.
		_, _ = c.run(ctx, "set-option", "-w", "-u", "-t", target, "window-size")
	}, nil
}
