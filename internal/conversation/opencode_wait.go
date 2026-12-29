package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// afterInitialOpencodeWaitScanHookForTest makes the deadline final-scan race
// deterministic in tests. It is nil in production.
var afterInitialOpencodeWaitScanHookForTest func()

// WaitForOpencodeUserTurn polls dbPath for a user message belonging to
// exactly sessionID. A match must be written at or after
// baseline, and contain needle. Missing databases and sessions are normal
// while OpenCode starts; malformed/unreadable databases are returned with
// enough context to diagnose the failing path.
func WaitForOpencodeUserTurn(ctx context.Context, dbPath, sessionID string, baseline time.Time, needle string, deadline time.Duration) (bool, error) {
	if strings.TrimSpace(dbPath) == "" {
		return false, fmt.Errorf("conversation/opencode: database path is required")
	}
	if strings.TrimSpace(sessionID) == "" {
		return false, fmt.Errorf("conversation/opencode: session ID is required")
	}
	return waitForOpencode(ctx, deadline, func() (bool, error) {
		return scanOpencodeUserTurn(ctx, dbPath, sessionID, baseline, needle)
	})
}

// WaitForOpencodeCaptureUserTurn verifies a launch-time kickoff using the
// window's registered capture metadata. The database path and pre-spawn
// baseline come from that metadata. It waits for the ingester to resolve the
// sentinel, then reads only the exact session ID claimed in the resolved
// reference; it never rediscovers a session by title.
func WaitForOpencodeCaptureUserTurn(ctx context.Context, store *Store, windowID, correlationID, prompt string, deadline time.Duration) (bool, error) {
	if store == nil {
		return false, fmt.Errorf("conversation/opencode: capture store is required")
	}
	needle := PasteNeedle(prompt)
	return waitForOpencode(ctx, deadline, func() (bool, error) {
		capture, err := store.GetCapture(ctx, windowID)
		if err != nil {
			return false, fmt.Errorf("conversation/opencode: get capture for window %s: %w", windowID, err)
		}
		if IsOpencodeDBSentinel(capture.LogfilePath) {
			// The ingester has not yet claimed the uniquely correlated session.
			// Poll rather than rediscovering it here, which would race that claim.
			return false, nil
		}
		ref, ok := parseOpencodeResolvedRef(capture.LogfilePath)
		if !ok {
			return false, fmt.Errorf("conversation/opencode: window %s has no resolved OpenCode capture reference", windowID)
		}
		if ref.DBPath == "" || ref.CorrelationID == "" || ref.BaselineMs == 0 {
			return false, fmt.Errorf("conversation/opencode: window %s resolved capture lacks launch metadata", windowID)
		}
		if ref.CorrelationID != correlationID {
			return false, fmt.Errorf("conversation/opencode: window %s capture correlation does not match launch", windowID)
		}
		return scanOpencodeUserTurn(ctx, ref.DBPath, ref.SessionID, time.UnixMilli(ref.BaselineMs), needle)
	})
}

func waitForOpencode(ctx context.Context, deadline time.Duration, scan func() (bool, error)) (bool, error) {
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	ticker := time.NewTicker(jsonlWaitPollInterval)
	defer ticker.Stop()
	initial := true
	for {
		select {
		case <-ctx.Done():
			return false, nil
		default:
		}
		found, err := scan()
		if err != nil || found {
			return found, err
		}
		if initial {
			initial = false
			if hook := afterInitialOpencodeWaitScanHookForTest; hook != nil {
				afterInitialOpencodeWaitScanHookForTest = nil
				hook()
			}
		}
		select {
		case <-ctx.Done():
			return false, nil
		case <-timer.C:
			return scan() // final scan catches a write in the last poll interval
		case <-ticker.C:
		}
	}
}

func scanOpencodeUserTurn(ctx context.Context, dbPath, sessionID string, baseline time.Time, needle string) (bool, error) {
	db, err := opencodeOpenDB(dbPath)
	if err != nil {
		return false, fmt.Errorf("conversation/opencode: open database %q: %w", dbPath, err)
	}
	if db == nil {
		return false, nil
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `
		SELECT data FROM session_message
		WHERE session_id = ? AND type = 'user' AND time_created >= ?
		ORDER BY seq`, sessionID, baseline.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("conversation/opencode: query user turns for session %q in %q: %w", sessionID, dbPath, err)
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return false, fmt.Errorf("conversation/opencode: scan user turn for session %q: %w", sessionID, err)
		}
		var message struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(data), &message) == nil && strings.Contains(message.Text, needle) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("conversation/opencode: iterate user turns for session %q: %w", sessionID, err)
	}
	return false, nil
}
