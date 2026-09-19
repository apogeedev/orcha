package conversation

import (
	"context"
	"log/slog"
	"strings"
)

// directorCardPrefix mirrors directorsess.directorCardPrefix; capture rows
// carrying it belong to directorsess.ReconcileCaptures and are never touched
// here.
const directorCardPrefix = "director:"

// ReconcileWorkerCaptures sweeps capture_state at daemon startup for worker
// capture rows left behind by a tmux window that vanished outside the normal
// spawn/teardown lifecycle (a daemon crash, a machine restart, a tmux window
// killed out of band, or an older orcha version that leaked the row). Every
// other cleanup path (killWindow, dispatch.pruneWorkers) only reclaims a
// capture when the daemon is running continuously; this sweep is what
// reclaims what those paths missed across a restart.
//
// Staleness is decided purely from tmux window liveness in this project
// session: a row for a live window is kept even if its card is closed, and
// windows in unrelated tmux sessions are never consulted. Rows carrying the
// "director:" prefix and the persistent DirectorCardID row are left to
// directorsess.ReconcileCaptures and RegisterDirectorCapture respectively.
// A stale row is finalized via FinalizeCapture -- an unresolved sentinel is
// deleted outright, a resolved transcript is drained one last time before
// its row is removed -- so trailing messages are not lost on the very rows
// this sweep exists to reclaim. A failure on one row is logged and does not
// abort the sweep.
func ReconcileWorkerCaptures(ctx context.Context, store *Store, liveWindowIDs []string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if store == nil {
		return nil
	}

	live := make(map[string]bool, len(liveWindowIDs))
	for _, id := range liveWindowIDs {
		live[id] = true
	}

	captures, err := store.ListCaptures(ctx)
	if err != nil {
		return err
	}

	for _, capture := range captures {
		if capture.CardID == DirectorCardID {
			continue
		}
		if strings.HasPrefix(capture.CardID, directorCardPrefix) {
			continue
		}
		if live[capture.WindowID] {
			continue
		}

		if err := FinalizeCapture(ctx, store, capture.WindowID); err != nil {
			logger.Warn("conversation.reconcile.capture_finalize_failed",
				slog.String("window", capture.WindowID),
				slog.String("card", capture.CardID),
				slog.Any("err", err),
			)
			continue
		}
		logger.Info("conversation.reconcile.capture_removed",
			slog.String("window", capture.WindowID),
			slog.String("card", capture.CardID),
		)
	}
	return nil
}
