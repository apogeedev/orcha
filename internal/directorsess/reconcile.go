package directorsess

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"orcha/internal/conversation"
	"orcha/internal/tmux"
)

const directorCardPrefix = "director:"

// captureWindowLister is the minimal tmux surface ReconcileCaptures needs.
// Windows are listed once up front and tested by membership, rather than
// issuing a tmux call per capture row.
type captureWindowLister interface {
	ListWindows(ctx context.Context, session string) ([]tmux.Window, error)
}

// ReconcileCaptures sweeps capture_state at daemon startup for director
// capture rows left behind by a director session that closed, disappeared,
// or lost its tmux window outside the normal spawn/teardown lifecycle (a
// daemon crash, a machine restart, or a tmux window killed out of band). Such
// a row is otherwise still eligible to claim an unrelated future transcript
// (internal/conversation/jsonl.go's grace-window discovery), which is the
// ghost-director bug this sweep prevents.
//
// Only rows whose card_id carries the "director:" prefix are considered; the
// shared dispatcher capture (conversation.DirectorCardID) and all
// non-director captures are left untouched. A row is never drained before
// deletion -- conversation.OnWindowClosed drains first, and draining an
// unresolved sentinel is exactly the act that can claim an unrelated future
// transcript, which is the bug being fixed here. A failure to remove one row
// is logged and does not abort the sweep.
func ReconcileCaptures(ctx context.Context, convStore *conversation.Store, dirStore *Store, tmuxClient captureWindowLister, session string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}

	windows, err := tmuxClient.ListWindows(ctx, session)
	if err != nil {
		return err
	}
	liveWindows := make(map[string]bool, len(windows))
	for _, w := range windows {
		liveWindows[w.ID] = true
	}

	captures, err := convStore.ListCaptures(ctx)
	if err != nil {
		return err
	}

	for _, capture := range captures {
		if !strings.HasPrefix(capture.CardID, directorCardPrefix) {
			continue
		}
		sessionID := strings.TrimPrefix(capture.CardID, directorCardPrefix)

		reason, stale, err := staleDirectorCapture(ctx, dirStore, capture, sessionID, liveWindows)
		if err != nil {
			logger.Warn("directorsess.reconcile.session_lookup_failed",
				slog.String("window", capture.WindowID),
				slog.String("conv_key", capture.CardID),
				slog.Any("err", err),
			)
			continue
		}
		if !stale {
			continue
		}

		if err := convStore.DeleteCapture(ctx, capture.WindowID); err != nil {
			logger.Warn("directorsess.reconcile.capture_delete_failed",
				slog.String("window", capture.WindowID),
				slog.String("conv_key", capture.CardID),
				slog.String("reason", reason),
				slog.Any("err", err),
			)
			continue
		}
		logger.Info("directorsess.reconcile.capture_removed",
			slog.String("window", capture.WindowID),
			slog.String("conv_key", capture.CardID),
			slog.String("reason", reason),
		)
	}
	return nil
}

// staleDirectorCapture reports whether a director capture row is stale and,
// if so, why. err is non-nil only for an unexpected session-store failure
// other than ErrSessionNotFound.
func staleDirectorCapture(ctx context.Context, dirStore *Store, capture conversation.Capture, sessionID string, liveWindows map[string]bool) (reason string, stale bool, err error) {
	sess, err := dirStore.Get(ctx, sessionID)
	if errors.Is(err, ErrSessionNotFound) {
		return "session missing", true, nil
	}
	if err != nil {
		return "", false, err
	}
	if sess.Status == "closed" {
		return "session closed", true, nil
	}
	if !liveWindows[sess.TmuxWindow] {
		return "window gone", true, nil
	}
	return "", false, nil
}
