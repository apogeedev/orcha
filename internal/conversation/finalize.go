package conversation

import (
	"context"
	"database/sql"
	"errors"
)

// FinalizeCapture performs conversation-capture cleanup for a tmux window on
// any teardown path (explicit close, vanished window, or startup sweep). A
// resolved transcript is drained first, via OnWindowClosed, so final
// messages are captured before the row is removed. A capture that is still
// an unresolved sentinel is deleted directly, WITHOUT draining: draining an
// unresolved sentinel is precisely the discovery step that can let cleanup
// itself claim an unrelated future transcript.
func FinalizeCapture(ctx context.Context, store *Store, windowID string, opts ...ReaperOption) error {
	if store == nil {
		return nil
	}
	capture, err := store.GetCapture(ctx, windowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if isUnresolvedCaptureSentinel(capture.LogfilePath) {
		return store.DeleteCapture(ctx, windowID)
	}
	return OnWindowClosed(ctx, store, windowID, opts...)
}

// isUnresolvedCaptureSentinel reports whether path is still a heuristic
// sentinel awaiting discovery, rather than a resolved transcript path.
func isUnresolvedCaptureSentinel(path string) bool {
	if _, _, ok := ParseClaudeJSONLSentinel(path); ok {
		return true
	}
	return IsCodexJSONLSentinel(path) || IsOpencodeDBSentinel(path)
}
