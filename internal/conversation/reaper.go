package conversation

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
)

// StopPipeFunc stops tmux pipe-pane for the provided window.
type StopPipeFunc func(context.Context, string) error

// ReaperOption customizes best-effort window-close cleanup.
type ReaperOption func(*reaperConfig)

type reaperConfig struct {
	logger   *slog.Logger
	stopPipe StopPipeFunc
}

// WithReaperLogger sets the logger used for best-effort cleanup warnings.
func WithReaperLogger(logger *slog.Logger) ReaperOption {
	return func(cfg *reaperConfig) {
		cfg.logger = logger
	}
}

// WithStopPipeFunc sets the tmux pipe-pane stopper used before logfile removal.
func WithStopPipeFunc(stop StopPipeFunc) ReaperOption {
	return func(cfg *reaperConfig) {
		cfg.stopPipe = stop
	}
}

// OnWindowClosed performs the final conversation-capture cleanup for a tmux
// window. The conversation row is intentionally preserved.
func OnWindowClosed(ctx context.Context, store *Store, windowID string, opts ...ReaperOption) error {
	if store == nil {
		return nil
	}

	cfg := reaperConfig{logger: slog.Default()}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}

	capture, err := store.GetCapture(ctx, windowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}

	if err := DrainOne(ctx, store, capture); err != nil {
		return err
	}

	if capture.CardID == DirectorCardID {
		return nil
	}

	// JSONL captures (Claude or Codex) and opencode DB captures have no
	// pipe-pane to stop and no local logfile to remove on reap.
	jsonlCapture := IsClaudeJSONLPath(capture.LogfilePath) ||
		IsCodexJSONLSentinel(capture.LogfilePath) || IsCodexJSONLPath(capture.LogfilePath) ||
		IsOpencodeDBPath(capture.LogfilePath)

	if cfg.stopPipe != nil && !jsonlCapture {
		if err := cfg.stopPipe(ctx, windowID); err != nil {
			cfg.logger.Warn(
				"conversation.reaper.pipe_stop_failed",
				slog.String("window", windowID),
				slog.Any("err", err),
			)
		}
	}

	if !jsonlCapture {
		if err := os.Remove(capture.LogfilePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			cfg.logger.Warn(
				"conversation.reaper.log_remove_failed",
				slog.String("window", windowID),
				slog.String("path", capture.LogfilePath),
				slog.Any("err", err),
			)
		}
	}

	return store.DeleteCapture(ctx, windowID)
}
