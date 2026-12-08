package conversation

import (
	"context"
	"database/sql"
	"strings"
)

// dedupSyntheticAskUserQuestion checks whether an unresolved synthetic
// placeholder row for AskUserQuestion exists for cardID inside tx. If found,
// it rewrites the most-recent synthetic row's tool_call_id and payload_json to
// the real values from ev, deletes all other unresolved synthetic AUQ rows
// (zombie cleanup), and returns true (the caller should skip the normal INSERT).
// Input equality is intentionally not checked: a session has at most one
// outstanding question at a time, so any unresolved synthetic is the same
// logical event. This mirrors dedupSyntheticExitPlanMode.
//
// If the synthetic row is already resolved (e.g. the user answered the
// question in the dashboard before the real JSONL tool_call arrived), the
// matching tool_result is re-pointed to the real tool_call_id too, so the
// logical row stays resolved across the id rewrite instead of leaving behind
// a duplicate, unresolved real-id row that would make the question popup
// reappear.
func dedupSyntheticAskUserQuestion(ctx context.Context, tx *sql.Tx, cardID string, ev MessageEvent) bool {
	var synthRowID int64
	var synthCallID string
	err := tx.QueryRowContext(ctx, `
		SELECT id, tool_call_id
		FROM messages
		WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'
		      AND tool_call_id LIKE 'orcha-synth-%'
		ORDER BY seq DESC LIMIT 1`, cardID).Scan(&synthRowID, &synthCallID)
	if err != nil {
		return false
	}

	// If the synthetic row is already resolved (matched tool_result), re-point
	// that tool_result to the real id along with the tool_call rewrite below,
	// so the row remains resolved instead of becoming a duplicate unresolved one.
	var resolvedCount int
	_ = tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_call_id = ?`,
		cardID, synthCallID).Scan(&resolvedCount)
	if resolvedCount > 0 {
		_, _ = tx.ExecContext(ctx,
			`UPDATE messages SET tool_call_id = ? WHERE card_id = ? AND role = 'tool_result' AND tool_call_id = ?`,
			ev.ToolCallID, cardID, synthCallID)
	}

	// Rewrite the most-recent synthetic row with the real tool_call_id and payload.
	_, _ = tx.ExecContext(ctx,
		`UPDATE messages SET tool_call_id = ?, payload_json = ? WHERE id = ?`,
		ev.ToolCallID, ev.PayloadJSON, synthRowID)

	// Delete all other unresolved synthetic AUQ rows (zombie cleanup).
	_, _ = tx.ExecContext(ctx, `
		DELETE FROM messages
		WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'
		      AND tool_call_id LIKE 'orcha-synth-%' AND id != ?
		      AND NOT EXISTS (
		          SELECT 1 FROM messages r
		          WHERE r.card_id = messages.card_id AND r.role = 'tool_result'
		                AND r.tool_call_id = messages.tool_call_id
		      )`, cardID, synthRowID)
	return true
}

// syntheticAUQAlreadyPending reports true when any unresolved AskUserQuestion
// tool_call row (synthetic OR real) exists for cardID inside tx. A session
// has at most one outstanding question at a time, so any pending row represents
// the same logical event. When the existing row is synthetic (orcha-synth-*),
// updates its payload to the latest content. When it is real (toolu_*), skips
// the payload update — the authoritative JSONL payload must not be overwritten.
// Returns true in either case to prevent inserting a duplicate synth row.
// Mirrors syntheticExitPlanModeAlreadyPending.
func syntheticAUQAlreadyPending(ctx context.Context, tx *sql.Tx, cardID string, ev MessageEvent) bool {
	var rowID int64
	var rowCallID string
	err := tx.QueryRowContext(ctx, `
		SELECT m.id, m.tool_call_id FROM messages m
		WHERE m.card_id = ? AND m.role = 'tool_call' AND m.tool_name = 'AskUserQuestion'
		      AND NOT EXISTS (
		          SELECT 1 FROM messages r
		          WHERE r.card_id = m.card_id AND r.role = 'tool_result'
		                AND r.tool_call_id = m.tool_call_id
		      )
		ORDER BY m.seq DESC LIMIT 1`, cardID).Scan(&rowID, &rowCallID)
	if err != nil {
		return false
	}
	// Only update payload when the existing row is itself synthetic; the real
	// JSONL payload is authoritative and must not be overwritten. The
	// tool_call_id column is rewritten in the same UPDATE so it never diverges
	// from the tool_use.id embedded in the refreshed payload_json.
	if strings.HasPrefix(rowCallID, "orcha-synth-") {
		_, _ = tx.ExecContext(ctx,
			`UPDATE messages SET tool_call_id = ?, payload_json = ? WHERE id = ?`,
			ev.ToolCallID, ev.PayloadJSON, rowID)
	}
	return true
}

// dedupSyntheticExitPlanMode checks whether an unresolved synthetic placeholder
// row for ExitPlanMode exists for cardID inside tx. If found, it rewrites the
// most-recent synthetic row's tool_call_id and payload_json to the real values
// from ev, deletes all other unresolved synthetic EPM rows (zombie cleanup), and
// returns true (the caller should skip the normal INSERT for that event).
//
// If the synthetic row is already resolved (e.g. Reject wrote a synthetic
// tool_result for it before the real JSONL tool_call arrived), the matching
// tool_result is re-pointed to the real tool_call_id too, so the logical row
// stays resolved across the id rewrite instead of leaving behind a duplicate,
// unresolved real-id row that would make a dismissed plan banner reappear.
func dedupSyntheticExitPlanMode(ctx context.Context, tx *sql.Tx, cardID string, ev MessageEvent) bool {
	var synthRowID int64
	var synthCallID string
	err := tx.QueryRowContext(ctx, `
		SELECT id, tool_call_id
		FROM messages
		WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'ExitPlanMode'
		      AND tool_call_id LIKE 'orcha-synth-%'
		ORDER BY seq DESC LIMIT 1`, cardID).Scan(&synthRowID, &synthCallID)
	if err != nil {
		return false
	}

	// If the synthetic row is already resolved (matched tool_result), re-point
	// that tool_result to the real id along with the tool_call rewrite below,
	// so the row remains resolved instead of becoming a duplicate unresolved one.
	var resolvedCount int
	_ = tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_call_id = ?`,
		cardID, synthCallID).Scan(&resolvedCount)
	if resolvedCount > 0 {
		_, _ = tx.ExecContext(ctx,
			`UPDATE messages SET tool_call_id = ? WHERE card_id = ? AND role = 'tool_result' AND tool_call_id = ?`,
			ev.ToolCallID, cardID, synthCallID)
	}

	// Rewrite the most-recent synthetic row with the real tool_call_id and payload.
	_, _ = tx.ExecContext(ctx,
		`UPDATE messages SET tool_call_id = ?, payload_json = ? WHERE id = ?`,
		ev.ToolCallID, ev.PayloadJSON, synthRowID)

	// Delete all other unresolved synthetic EPM rows (zombie cleanup).
	_, _ = tx.ExecContext(ctx, `
		DELETE FROM messages
		WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'ExitPlanMode'
		      AND tool_call_id LIKE 'orcha-synth-%' AND id != ?
		      AND NOT EXISTS (
		          SELECT 1 FROM messages r
		          WHERE r.card_id = messages.card_id AND r.role = 'tool_result'
		                AND r.tool_call_id = messages.tool_call_id
		      )`, cardID, synthRowID)
	return true
}

// syntheticExitPlanModeAlreadyPending reports true when a matching unresolved
// ExitPlanMode tool_call row exists for cardID inside tx, and if so updates
// it in place to prevent inserting a duplicate row.
//
// Draft rows (tool_call_id LIKE 'orcha-draft-%', written by repeated plan-file
// Write hooks while Claude is still drafting) and actionable rows (orcha-synth-*
// from the real ExitPlanMode PreToolUse hook, or real toolu_* from the JSONL
// transcript) are tracked separately: a draft event only matches an existing
// draft row, and a non-draft event only matches an existing non-draft row. This
// keeps at most one pending draft while still letting the real ExitPlanMode
// hook create its own actionable row even if a draft is already pending — the
// draft must never be mistaken for (or clobbered by) the authoritative plan.
//
// A draft row never gets a tool_result of its own, so "unresolved" alone does
// not say which planning round it belongs to. A draft event therefore only
// matches a draft row that comes after every non-draft ExitPlanMode call for
// the card and after every tool_result of those calls (matched by tool_call_id,
// since synthetic results may carry no tool_name). The results matter as well
// as the calls: a draft delivered late, after its own plan was submitted, still
// belongs to that finished round. With no such row the caller inserts a new one,
// so the next round's draft lands below the plan it replaces.
//
// When the existing row is itself synthetic (orcha-synth-* or orcha-draft-*),
// its payload_json AND tool_call_id are updated to the latest values so the
// two never diverge. When it is real (toolu_*), it is left untouched — the
// authoritative JSONL payload must not be overwritten. Returns true in either
// case to prevent inserting a duplicate synth row.
func syntheticExitPlanModeAlreadyPending(ctx context.Context, tx *sql.Tx, cardID string, ev MessageEvent) bool {
	isDraft := strings.HasPrefix(ev.ToolCallID, "orcha-draft-")

	query := `
		SELECT m.id, m.tool_call_id FROM messages m
		WHERE m.card_id = ? AND m.role = 'tool_call' AND m.tool_name = 'ExitPlanMode'
		      AND NOT EXISTS (
		          SELECT 1 FROM messages r
		          WHERE r.card_id = m.card_id AND r.role = 'tool_result'
		                AND r.tool_call_id = m.tool_call_id
		      )`
	args := []any{cardID}
	if isDraft {
		query += ` AND m.tool_call_id LIKE 'orcha-draft-%'
		      AND m.seq > COALESCE((
		          SELECT MAX(s.seq) FROM messages s
		          WHERE s.card_id = ? AND (
		              (s.role = 'tool_call' AND s.tool_name = 'ExitPlanMode'
		               AND (s.tool_call_id IS NULL OR s.tool_call_id NOT LIKE 'orcha-draft-%'))
		              OR (s.role = 'tool_result' AND s.tool_call_id IN (
		                  SELECT p.tool_call_id FROM messages p
		                  WHERE p.card_id = ? AND p.role = 'tool_call' AND p.tool_name = 'ExitPlanMode'
		                        AND p.tool_call_id NOT LIKE 'orcha-draft-%'
		              ))
		          )
		      ), 0)`
		args = append(args, cardID, cardID)
	} else {
		query += ` AND (m.tool_call_id IS NULL OR m.tool_call_id NOT LIKE 'orcha-draft-%')`
	}
	query += ` ORDER BY m.seq DESC LIMIT 1`

	var rowID int64
	var rowCallID string
	err := tx.QueryRowContext(ctx, query, args...).Scan(&rowID, &rowCallID)
	if err != nil {
		return false
	}
	// Only update payload when the existing row is itself synthetic; the real
	// JSONL payload is authoritative and must not be overwritten.
	if strings.HasPrefix(rowCallID, "orcha-synth-") || strings.HasPrefix(rowCallID, "orcha-draft-") {
		_, _ = tx.ExecContext(ctx,
			`UPDATE messages SET tool_call_id = ?, payload_json = ? WHERE id = ?`,
			ev.ToolCallID, ev.PayloadJSON, rowID)
	}
	return true
}
