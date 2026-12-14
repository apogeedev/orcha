package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
)

// PipePaneToLog starts a tmux pipe-pane process that appends pane bytes to
// logfilePath. The -o flag makes tmux leave an existing pipe untouched.
func (c *Client) PipePaneToLog(ctx context.Context, session, window, logfilePath string) error {
	if err := validateName(session); err != nil {
		return err
	}
	if strings.TrimSpace(window) == "" {
		return errors.New("tmux: window name is required")
	}
	if strings.TrimSpace(logfilePath) == "" {
		return errors.New("tmux: logfile path is required")
	}
	if err := os.MkdirAll(filepath.Dir(logfilePath), 0o755); err != nil {
		return fmt.Errorf("tmux: ensure pipe-pane log dir: %w", err)
	}

	target := pipePaneTarget(session, window)
	command := "cat >> " + shellQuote(logfilePath)
	if _, err := c.run(ctx, "pipe-pane", "-o", "-t", target, command); err != nil {
		return fmt.Errorf("pipe-pane %s to %q: %w", target, logfilePath, err)
	}
	return nil
}

// StopPipePane stops an existing pipe-pane process for the target window.
func (c *Client) StopPipePane(ctx context.Context, session, window string) error {
	if err := validateName(session); err != nil {
		return err
	}
	if strings.TrimSpace(window) == "" {
		return errors.New("tmux: window name is required")
	}

	target := pipePaneTarget(session, window)
	if _, err := c.run(ctx, "pipe-pane", "-t", target); err != nil {
		return fmt.Errorf("pipe-pane stop %s: %w", target, err)
	}
	return nil
}

// RegisterDirectorCapture starts persistent capture for the dispatcher window.
func (c *Client) RegisterDirectorCapture(ctx context.Context, session string) error {
	if strings.TrimSpace(c.captureRootDir) == "" {
		return errors.New("tmux: conversation capture root is required")
	}
	if c.captureStore == nil {
		return errors.New("tmux: conversation capture store is required")
	}

	windows, err := c.ListWindows(ctx, session)
	if err != nil {
		return err
	}
	var directorWindowID string
	for _, window := range windows {
		if window.Index == 0 {
			directorWindowID = window.ID
			break
		}
	}
	if directorWindowID == "" {
		return fmt.Errorf("tmux: session %q has no window index 0", session)
	}

	logfilePath := filepath.Join(c.captureRootDir, ".orcha", conversation.SubdirRoot, conversation.SubdirLogs, conversation.DirectorCardID+".log")
	if err := c.PipePaneToLog(ctx, session, directorWindowID, logfilePath); err != nil {
		return err
	}
	if _, err := c.captureStore.GetOrCreateConversation(ctx, conversation.DirectorCardID, "Director", "Orcha dispatcher window"); err != nil {
		return err
	}
	if err := c.captureStore.RegisterPersistentCapture(ctx, directorWindowID, conversation.DirectorCardID, logfilePath); err != nil {
		return err
	}
	return nil
}

// RegisterWindowCapture wires conversation capture for a specific tmux window.
// It is the exported counterpart of registerConversationCapture and is used by
// directorsess to register per-session director capture without the deprecated
// pipe-pane log path.
//
// transcriptID, when non-empty, ties the window to exactly one transcript. For
// Claude it is the UUID orcha passed to `claude --session-id <uuid>`, which
// names the <uuid>.jsonl file directly. For Codex it is the ID in the
// conversation.CodexSessionMarker line that ends the window's kickoff. Pass ""
// when the caller has neither (heuristic discovery is used instead).
func (c *Client) RegisterWindowCapture(ctx context.Context, session, windowID string, runtimeName agentruntime.Name, conversationKey, title, description, cwd string, captureBaseline time.Time, transcriptID string) {
	c.registerConversationCapture(ctx, session, windowID, runtimeName, conversationKey, title, description, cwd, captureBaseline, transcriptID, agentruntime.LaunchOptions{}, "")
}

// UnregisterWindowCapture removes the capture-state row for a specific tmux
// window. It is the rollback counterpart to RegisterWindowCapture: callers
// use it on a failed spawn (deleting the sentinel directly, never draining
// it — draining an unresolved sentinel is precisely the act that can claim
// an unrelated future transcript) and on normal teardown after any drain has
// already run. Best-effort: failures are logged, not surfaced as fatal.
func (c *Client) UnregisterWindowCapture(ctx context.Context, session, windowID string) error {
	if c.captureStore == nil {
		return nil
	}
	if err := c.captureStore.DeleteCapture(ctx, windowID); err != nil {
		c.captureLogger.Warn("conversation.capture.unregister_failed", "session", session, "window", windowID, "err", err)
		return err
	}
	return nil
}

// FinalizeWindowCapture performs conversation-capture cleanup for a tmux
// window on normal teardown (Close/EndSession). A resolved transcript is
// drained first, via conversation.OnWindowClosed, so final messages are
// captured before the row is removed. A capture that is still an unresolved
// sentinel is deleted directly, WITHOUT draining: draining an unresolved
// sentinel is precisely the discovery step that can let cleanup itself claim
// an unrelated future transcript.
func (c *Client) FinalizeWindowCapture(ctx context.Context, session, windowID string) error {
	if c.captureStore == nil {
		return nil
	}
	return conversation.FinalizeCapture(ctx, c.captureStore, windowID,
		conversation.WithReaperLogger(c.captureLogger),
		conversation.WithStopPipeFunc(func(ctx context.Context, wID string) error {
			return c.StopPipePane(ctx, session, wID)
		}),
	)
}

func pipePaneTarget(session, window string) string {
	if strings.HasPrefix(window, "@") {
		return sessionTarget(session) + ":" + window
	}
	return windowTarget(session, window)
}

func (c *Client) registerConversationCapture(ctx context.Context, session, windowID string, runtimeName agentruntime.Name, cardID, title, description, cwd string, captureBaseline time.Time, transcriptID string, launchOpt agentruntime.LaunchOptions, opencodeDBPath string) {
	if strings.TrimSpace(c.captureRootDir) == "" {
		return
	}

	// Defensive backstop: a caller that forgets to plumb a baseline would
	// otherwise encode time.Time{}'s sentinel-encoded UnixNano (a large
	// negative number) into the sentinel, which round-trips to a non-zero
	// baseline and skips the legacy capture.StartedAt fallback. Falling back
	// to time.Now() reproduces the pre-fix racy behaviour rather than
	// silently rejecting valid transcript files.
	if captureBaseline.IsZero() {
		captureBaseline = time.Now()
	}

	switch agentruntime.OrDefault(runtimeName) {
	case agentruntime.Claude:
		if c.captureStore == nil {
			return
		}
		if _, err := c.captureStore.GetOrCreateConversation(ctx, cardID, title, description); err != nil {
			c.captureLogger.Warn("conversation.capture.conversation_register_failed", "issue", cardID, "window", windowID, "err", err)
		}
		logPath := conversation.ClaudeJSONLSentinel(cwd, captureBaseline)
		if transcriptID != "" {
			// Deterministic path: skip the heuristic sentinel entirely and
			// register capture directly against the file Claude Code will
			// name after the UUID orcha generated and passed via
			// --session-id. No discovery needed.
			if home, err := os.UserHomeDir(); err == nil {
				logPath = conversation.ClaudeJSONLKnownPath(home, cwd, transcriptID)
			} else {
				c.captureLogger.Warn("conversation.capture.known_path_home_dir_failed", "issue", cardID, "window", windowID, "err", err)
			}
		}
		if err := c.captureStore.RegisterCapture(ctx, windowID, cardID, logPath); err != nil {
			c.captureLogger.Warn("conversation.capture.state_register_failed", "issue", cardID, "window", windowID, "path", logPath, "err", err)
		}
		return
	case agentruntime.Codex:
		c.registerCodexJSONLCapture(ctx, windowID, cardID, title, description, cwd, captureBaseline, transcriptID)
		return
	case agentruntime.Opencode:
		c.registerOpencodeDBCapture(ctx, windowID, cardID, title, description, cwd, captureBaseline, launchOpt, opencodeDBPath)
		return
	}

	logfilePath := filepath.Join(c.captureRootDir, ".orcha", conversation.SubdirRoot, conversation.SubdirLogs, sanitizedWindowIDForLog(windowID)+".log")
	if err := c.PipePaneToLog(ctx, session, windowID, logfilePath); err != nil {
		c.captureLogger.Warn("conversation.capture.pipe_failed", "window", windowID, "path", logfilePath, "err", err)
		return
	}

	if c.captureStore == nil {
		return
	}
	if _, err := c.captureStore.GetOrCreateConversation(ctx, cardID, title, description); err != nil {
		c.captureLogger.Warn("conversation.capture.conversation_register_failed", "issue", cardID, "window", windowID, "err", err)
	}
	if err := c.captureStore.RegisterCapture(ctx, windowID, cardID, logfilePath); err != nil {
		c.captureLogger.Warn("conversation.capture.state_register_failed", "issue", cardID, "window", windowID, "path", logfilePath, "err", err)
	}
}

// registerOpencodeDBCapture writes the versioned OpenCode capture sentinel.
// dbPath is the database location resolved pre-spawn under the agent's
// effective launch environment (SpawnAgent samples it alongside the capture
// baseline); an empty value is resolved here as a defensive backstop for
// callers that did not plumb it.
func (c *Client) registerOpencodeDBCapture(ctx context.Context, windowID, cardID, title, description, cwd string, baseline time.Time, launchOpt agentruntime.LaunchOptions, dbPath string) {
	if c.captureStore == nil {
		return
	}
	if _, err := c.captureStore.GetOrCreateConversation(ctx, cardID, title, description); err != nil {
		c.captureLogger.Warn("conversation.capture.conversation_register_failed", "issue", cardID, "window", windowID, "err", err)
	}
	if baseline.IsZero() {
		baseline = time.Now()
	}
	if dbPath == "" {
		dbPath = conversation.ResolveOpencodeDBPath(ctx, launchOpt.Env, cwd)
	}
	realCwd := ""
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil && resolved != cwd {
		realCwd = resolved
	}
	sentinel := conversation.OpencodeDBSentinelV2(conversation.OpencodeCaptureMeta{
		CorrelationID: launchOpt.CorrelationID,
		Cwd:           cwd,
		RealCwd:       realCwd,
		DBPath:        dbPath,
		Model:         launchOpt.Model,
		BaselineMs:    baseline.UnixMilli(),
	})
	if err := c.captureStore.RegisterCapture(ctx, windowID, cardID, sentinel); err != nil {
		c.captureLogger.Warn("conversation.capture.state_register_failed", "issue", cardID, "window", windowID, "path", sentinel, "err", err)
	}
}

func (c *Client) registerCodexJSONLCapture(ctx context.Context, windowID, cardID, title, description, cwd string, baseline time.Time, markerID string) {
	if c.captureStore == nil {
		return
	}
	if _, err := c.captureStore.GetOrCreateConversation(ctx, cardID, title, description); err != nil {
		c.captureLogger.Warn("conversation.capture.conversation_register_failed", "issue", cardID, "window", windowID, "err", err)
	}
	// baseline is sampled by SpawnAgent before the new-window invocation so
	// it is strictly older than the rollout file's first write. The fallback
	// to time.Now() is a defensive backstop for callers that forget to plumb
	// a baseline; it reproduces the racy behaviour only when truly nothing
	// was supplied rather than encoding 1970-01-01.
	if baseline.IsZero() {
		baseline = time.Now()
	}
	sentinel := conversation.CodexJSONLSentinel(cwd, baseline)
	if markerID != "" {
		sentinel = conversation.CodexJSONLMarkedSentinel(markerID, cwd, baseline)
	}
	if err := c.captureStore.RegisterCapture(ctx, windowID, cardID, sentinel); err != nil {
		c.captureLogger.Warn("conversation.capture.state_register_failed", "issue", cardID, "window", windowID, "path", sentinel, "err", err)
	}
}

func sanitizedWindowIDForLog(windowID string) string {
	// tmux IDs look like "@42"; encode "@" as "at" and ":" as "_" so the
	// resulting name is shell- and path-friendly if future targets are richer.
	s := strings.ReplaceAll(windowID, "@", "at")
	s = strings.ReplaceAll(s, ":", "_")
	s = strings.ReplaceAll(s, string(filepath.Separator), "_")
	return s
}
