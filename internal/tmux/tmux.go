// Package tmux wraps the tmux CLI for the operations orcha needs.
//
// One orcha project maps to one tmux session. Each dispatched agent gets its
// own window within that session.
package tmux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"

	"orcha/internal/conversation"
)

// ErrSessionNotFound is returned when a tmux session does not exist.
var ErrSessionNotFound = errors.New("tmux session not found")

// ErrWindowNotFound is returned when a tmux window does not exist.
var ErrWindowNotFound = errors.New("tmux window not found")

// Window describes a tmux window within a session.
type Window struct {
	ID       string // permanent @N identifier assigned by tmux
	Instance string // server lifetime and window ID
	Index    int
	Name     string
	Active   bool
	// Path is the active pane's current working directory
	// (tmux's #{pane_current_path}). Callers use it to validate a window
	// against a card's stored worktree path rather than trusting the window
	// name alone.
	Path string
	// CardID is the bdd card ID bound to this window via the
	// cardIDWindowOption tmux window option at spawn time (see
	// Client.SpawnAgent). Empty for windows created before this binding
	// existed; callers fall back to name matching only in that case.
	CardID string
}

// cardIDWindowOption is the tmux window user option SpawnAgent sets to the
// bdd card ID, making the window⇄card link explicit instead of inferred from
// window-name text (which can contain another card's ID as a substring, e.g.
// a review window whose title embeds the implementation's card ID).
const cardIDWindowOption = "@orcha_card_id"

const windowInstanceFormat = "#{pid}-#{start_time}-#{window_id}"

// Runner executes a tmux command and returns its combined output.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// Client wraps the tmux CLI.
type Client struct {
	run            Runner
	captureRootDir string
	captureStore   *conversation.Store
	captureLogger  *slog.Logger
	// Set by EnableQuestionHook.
	questionHookBinary string
	questionHookAddr   string
}

// Option customizes a Client.
type Option func(*Client)

// WithRunner overrides the tmux command runner (mainly for tests).
func WithRunner(run Runner) Option {
	return func(c *Client) {
		c.run = run
	}
}

// WithConversationCapture enables best-effort tmux pipe-pane capture for new
// agent windows. If store is nil, pane bytes are still piped to log files but
// no SQLite capture metadata is registered.
func WithConversationCapture(rootDir string, store *conversation.Store, logger *slog.Logger) Option {
	return func(c *Client) {
		c.captureRootDir = rootDir
		c.captureStore = store
		c.captureLogger = logger
	}
}

// EnableQuestionHook makes every Claude window SpawnAgent opens from now on
// report its AskUserQuestion calls to the daemon at webAddr, through the
// "hook pretooluse" subcommand of the executable at binaryPath. Call it before
// any spawn: it is not safe to call concurrently with SpawnAgent.
func (c *Client) EnableQuestionHook(binaryPath, webAddr string) {
	c.questionHookBinary, c.questionHookAddr = binaryPath, webAddr
}

// New constructs a Client. Without options it shells out to the `tmux` binary
// on PATH.
func New(opts ...Option) *Client {
	c := &Client{
		run:           execRunner("tmux"),
		captureLogger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.captureLogger == nil {
		c.captureLogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return c
}

// HasSession reports whether the named session exists.
func (c *Client) HasSession(ctx context.Context, name string) (bool, error) {
	if err := validateName(name); err != nil {
		return false, err
	}

	_, err := c.run(ctx, "has-session", "-t", sessionTarget(name))
	if err == nil {
		return true, nil
	}
	if isMissingTarget(err) {
		return false, nil
	}
	return false, err
}

// EnsureSession creates the named session if missing. Idempotent.
func (c *Client) EnsureSession(ctx context.Context, name string) error {
	exists, err := c.HasSession(ctx, name)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	if _, err := c.run(ctx, "new-session", "-d", "-s", name); err != nil {
		return fmt.Errorf("create tmux session %q: %w", name, err)
	}
	return nil
}

// ListWindows returns the windows in the named session.
func (c *Client) ListWindows(ctx context.Context, session string) ([]Window, error) {
	if err := validateName(session); err != nil {
		return nil, err
	}

	out, err := c.run(ctx, "list-windows", "-t", sessionTarget(session), "-F", "#{window_id}\t#{window_index}\t#{window_name}\t#{window_active}\t#{pane_current_path}\t#{"+cardIDWindowOption+"}\t"+windowInstanceFormat)
	if err != nil {
		if isMissingTarget(err) {
			return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, session)
		}
		return nil, fmt.Errorf("list windows for %q: %w", session, err)
	}

	return parseWindows(out)
}

// KillWindow removes the named window. Idempotent: missing windows are a noop.
func (c *Client) KillWindow(ctx context.Context, session, window string) error {
	if err := validateName(session); err != nil {
		return err
	}
	if strings.TrimSpace(window) == "" {
		return errors.New("tmux: window name is required")
	}

	target := windowTarget(session, window)
	if _, err := c.run(ctx, "kill-window", "-t", target); err != nil {
		if isMissingTarget(err) {
			return nil
		}
		return fmt.Errorf("kill window %s: %w", target, err)
	}
	return nil
}

// InterruptWindowInstance sends an interrupt key only while the window instance
// still matches. The check and command run in the same tmux server queue.
func (c *Client) InterruptWindowInstance(ctx context.Context, win Window, key string) error {
	if key != "Escape" && key != "C-c" {
		return errors.New("tmux: invalid interrupt key")
	}
	return c.runForWindowInstance(ctx, win, "send-keys -t "+win.ID+" "+key)
}

// CloseWindowInstance closes only the identified instance of the window.
func (c *Client) CloseWindowInstance(ctx context.Context, win Window) error {
	return c.runForWindowInstance(ctx, win, "kill-window -t "+win.ID)
}

func (c *Client) runForWindowInstance(ctx context.Context, win Window, command string) error {
	pid, rest, _ := strings.Cut(win.Instance, "-")
	start, id, _ := strings.Cut(rest, "-")
	if !strings.HasPrefix(id, "@") || id != win.ID {
		return errors.New("tmux: invalid window instance")
	}
	for _, n := range []string{pid, start, id[1:]} {
		if _, err := strconv.ParseUint(n, 10, 64); err != nil {
			return errors.New("tmux: invalid window instance")
		}
	}
	match := "#{==:" + windowInstanceFormat + "," + win.Instance + "}"
	_, err := c.run(ctx, "if-shell", "-F", "-t", win.ID, match, command)
	if isMissingTarget(err) {
		return nil
	}
	return err
}

func parseWindows(raw []byte) ([]Window, error) {
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	windows := make([]Window, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 7)
		if len(parts) < 6 {
			return nil, fmt.Errorf("tmux: unexpected list-windows line %q", line)
		}
		index, err := strconv.Atoi(parts[1])
		if err != nil {
			return nil, fmt.Errorf("tmux: parse window index %q: %w", parts[1], err)
		}
		instance := ""
		if len(parts) == 7 {
			instance = parts[6]
		}
		windows = append(windows, Window{
			Instance: instance,
			ID:       parts[0],
			Index:    index,
			Name:     parts[2],
			Active:   parts[3] == "1",
			Path:     parts[4],
			CardID:   parts[5],
		})
	}
	return windows, nil
}

func validateName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("tmux: session name is required")
	}
	if strings.ContainsAny(name, ":.") {
		return fmt.Errorf("tmux: session name %q must not contain ':' or '.'", name)
	}
	return nil
}

func sessionTarget(name string) string {
	return "=" + name
}

// windowTarget returns a tmux target string for the given session and window.
// If window is a tmux window ID (@N), it is used directly — window IDs are
// globally unique and require no session prefix or pattern matching.
// Otherwise the target is =session:window (exact-match session, name window).
func windowTarget(session, window string) string {
	if strings.HasPrefix(window, "@") {
		return window
	}
	return sessionTarget(session) + ":" + window
}

func isMissingTarget(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	msg := strings.ToLower(string(exitErr.Stderr))
	return strings.Contains(msg, "can't find session") ||
		strings.Contains(msg, "no server running") ||
		strings.Contains(msg, "session not found") ||
		strings.Contains(msg, "window not found") ||
		strings.Contains(msg, "can't find window") ||
		strings.Contains(msg, "error connecting to")
}

func execRunner(binary string) Runner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, args...)
		out, err := cmd.Output()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				if len(exitErr.Stderr) == 0 {
					exitErr.Stderr = out
				}
				if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
					return out, fmt.Errorf("%s %s: %w: %s", binary, strings.Join(args, " "), err, stderr)
				}
			}
			return out, err
		}
		return out, nil
	}
}
