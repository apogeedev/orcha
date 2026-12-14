package conversation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const dbFilename = "db.sqlite"

const legacyCardColumn = "bd" + "_card_id"
const legacyMessageIndex = "idx_messages_bd" + "_card_seq"

const schema = `
CREATE TABLE IF NOT EXISTS conversations (
  id INTEGER PRIMARY KEY,
  card_id TEXT UNIQUE NOT NULL,
  title TEXT,
  description TEXT,
  raw_history TEXT NOT NULL DEFAULT '',
  plain_history TEXT NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL
);
CREATE TABLE IF NOT EXISTS capture_state (
  window_id TEXT PRIMARY KEY,
  card_id TEXT NOT NULL,
  logfile_path TEXT NOT NULL,
  byte_offset INTEGER NOT NULL DEFAULT 0,
  started_at DATETIME NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
  id            INTEGER PRIMARY KEY,
  card_id    TEXT NOT NULL,
  seq           INTEGER NOT NULL,
  ts            DATETIME NOT NULL,
  role          TEXT NOT NULL,
  tool_name     TEXT,
  tool_call_id  TEXT,
  source_id     TEXT,
  payload_json  TEXT NOT NULL,
  rendered_text TEXT NOT NULL,
  UNIQUE(card_id, seq)
);
CREATE TABLE IF NOT EXISTS handled_runtime_errors (
  card_id    TEXT NOT NULL,
  source_id  TEXT NOT NULL,
  handled_at DATETIME NOT NULL,
  PRIMARY KEY (card_id, source_id)
);
CREATE TABLE IF NOT EXISTS opencode_continue_launches (
  card_id     TEXT NOT NULL,
  source_id   TEXT NOT NULL,
  launched_at DATETIME NOT NULL,
  PRIMARY KEY (card_id, source_id)
);
`

// Store owns the SQLite database that persists conversation history.
type Store struct {
	db *sql.DB
}

// Open ensures the conversation-history directory tree exists under rootDir,
// opens (creating if needed) the SQLite database, applies migrations, and
// enables WAL mode.
func Open(rootDir string) (*Store, error) {
	if err := EnsureDirs(rootDir); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(rootDir, ".orcha", SubdirRoot, dbFilename)
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("conversation: open db: %w", err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("conversation: enable WAL: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("conversation: migrate: %w", err)
	}
	if err := migrateCardID(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("conversation: rename card id: %w", err)
	}
	// Incremental migration: add tool_call_id to existing databases that were
	// created before this column was introduced. SQLite returns an error for
	// duplicate column names; we suppress it so Open is idempotent.
	_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN tool_call_id TEXT`)
	// Incremental migration: source_id carries a stable source-event identity
	// (e.g. opencode part/message IDs) used for replay/mutation dedup.
	_, _ = db.Exec(`ALTER TABLE messages ADD COLUMN source_id TEXT`)
	return &Store{db: db}, nil
}

// migrateCardID renames the pre-tracker-neutral card column on existing
// history databases. SQLite's column rename preserves the rows, constraints,
// and dependent indexes, while the explicit index replacement keeps its name
// consistent with the new schema.
func migrateCardID(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, table := range []string{"conversations", "capture_state", "messages"} {
		var count int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, legacyCardColumn).Scan(&count); err != nil {
			return fmt.Errorf("inspect %s columns: %w", table, err)
		}
		if count == 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + table + ` RENAME COLUMN ` + legacyCardColumn + ` TO card_id`); err != nil {
			return fmt.Errorf("rename %s column: %w", table, err)
		}
	}
	if _, err := tx.Exec(`DROP INDEX IF EXISTS ` + legacyMessageIndex); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_card_seq ON messages(card_id, seq)`); err != nil {
		return err
	}
	return tx.Commit()
}

// Close closes the underlying database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// GetOrCreateConversation returns the id for the given bd card id, creating
// the row on first call. Subsequent calls return the same id and do NOT
// overwrite title/description.
func (s *Store) GetOrCreateConversation(ctx context.Context, cardID, title, description string) (int64, error) {
	if cardID == "" {
		return 0, errors.New("conversation: cardID is empty")
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO conversations
		(card_id, title, description, raw_history, plain_history, created_at, updated_at)
		VALUES (?, ?, ?, '', '', ?, ?)`,
		cardID, title, description, now, now); err != nil {
		return 0, fmt.Errorf("conversation: insert: %w", err)
	}

	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM conversations WHERE card_id = ?`, cardID).Scan(&id); err != nil {
		return 0, fmt.Errorf("conversation: lookup: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// AppendOutput appends raw and plain segments to the matching conversation
// row using a single atomic UPDATE so concurrent writers cannot lose bytes.
// Returns an error if the conversation row does not exist.
func (s *Store) AppendOutput(ctx context.Context, cardID, raw, plain string) error {
	if cardID == "" {
		return errors.New("conversation: cardID is empty")
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `UPDATE conversations
		SET raw_history = raw_history || ?,
		    plain_history = plain_history || ?,
		    updated_at = ?
		WHERE card_id = ?`,
		raw, plain, now, cardID)
	if err != nil {
		return fmt.Errorf("conversation: append: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("conversation: AppendOutput: no row for card_id=%q", cardID)
	}
	return nil
}

// GetConversation returns the full conversation row for the given bd card id.
func (s *Store) GetConversation(ctx context.Context, cardID string) (Conversation, error) {
	var c Conversation
	err := s.db.QueryRowContext(ctx, `SELECT id, card_id, COALESCE(title,''), COALESCE(description,''),
		raw_history, plain_history, created_at, updated_at
		FROM conversations WHERE card_id = ?`, cardID).Scan(
		&c.ID, &c.CardID, &c.Title, &c.Description,
		&c.RawHistory, &c.PlainHistory, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Conversation{}, err
		}
		return Conversation{}, fmt.Errorf("conversation: get: %w", err)
	}
	return c, nil
}

// ListConversations returns all conversation rows ordered by updated_at DESC.
func (s *Store) ListConversations(ctx context.Context) ([]Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, card_id, COALESCE(title,''), COALESCE(description,''),
		raw_history, plain_history, created_at, updated_at
		FROM conversations ORDER BY updated_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("conversation: list: %w", err)
	}
	defer rows.Close()
	var out []Conversation
	for rows.Next() {
		var c Conversation
		if err := rows.Scan(&c.ID, &c.CardID, &c.Title, &c.Description,
			&c.RawHistory, &c.PlainHistory, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RegisterCapture inserts (or replaces) a capture-state row for the given
// tmux window. byte_offset starts at 0; started_at is set to now.
func (s *Store) RegisterCapture(ctx context.Context, windowID, cardID, logfilePath string) error {
	if windowID == "" {
		return errors.New("conversation: windowID is empty")
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO capture_state
		(window_id, card_id, logfile_path, byte_offset, started_at)
		VALUES (?, ?, ?, 0, ?)`, windowID, cardID, logfilePath, now)
	if err != nil {
		return fmt.Errorf("conversation: register capture: %w", err)
	}
	return nil
}

// RegisterPersistentCapture inserts or updates capture state while preserving
// any existing offset for the same card/logfile pair. It is intended for
// long-lived captures that survive daemon restarts.
func (s *Store) RegisterPersistentCapture(ctx context.Context, windowID, cardID, logfilePath string) error {
	if windowID == "" {
		return errors.New("conversation: windowID is empty")
	}
	if cardID == "" {
		return errors.New("conversation: cardID is empty")
	}

	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var offset int64
	err = tx.QueryRowContext(ctx, `SELECT byte_offset FROM capture_state
		WHERE card_id = ? AND logfile_path = ?
		ORDER BY started_at DESC LIMIT 1`, cardID, logfilePath).Scan(&offset)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("conversation: lookup persistent capture offset: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM capture_state WHERE card_id = ? AND window_id <> ?`,
		cardID, windowID); err != nil {
		return fmt.Errorf("conversation: delete stale persistent captures: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO capture_state
		(window_id, card_id, logfile_path, byte_offset, started_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(window_id) DO UPDATE SET
		  card_id = excluded.card_id,
		  logfile_path = excluded.logfile_path,
		  byte_offset = excluded.byte_offset,
		  started_at = excluded.started_at`,
		windowID, cardID, logfilePath, offset, now); err != nil {
		return fmt.Errorf("conversation: register persistent capture: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// FindCaptureByLogPath returns the capture-state row whose logfile_path equals
// the given path. Returns sql.ErrNoRows when no matching row exists.
func (s *Store) FindCaptureByLogPath(ctx context.Context, logfilePath string) (Capture, error) {
	var c Capture
	err := s.db.QueryRowContext(ctx, `SELECT window_id, card_id, logfile_path, byte_offset, started_at
		FROM capture_state WHERE logfile_path = ?`, logfilePath).Scan(
		&c.WindowID, &c.CardID, &c.LogfilePath, &c.ByteOffset, &c.StartedAt)
	if err != nil {
		return Capture{}, err
	}
	return c, nil
}

// GetCapture returns the capture-state row for a tmux window.
func (s *Store) GetCapture(ctx context.Context, windowID string) (Capture, error) {
	var c Capture
	err := s.db.QueryRowContext(ctx, `SELECT window_id, card_id, logfile_path, byte_offset, started_at
		FROM capture_state WHERE window_id = ?`, windowID).Scan(
		&c.WindowID, &c.CardID, &c.LogfilePath, &c.ByteOffset, &c.StartedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Capture{}, err
		}
		return Capture{}, fmt.Errorf("conversation: get capture: %w", err)
	}
	return c, nil
}

// ListCaptures returns all rows from capture_state ordered by started_at.
func (s *Store) ListCaptures(ctx context.Context) ([]Capture, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT window_id, card_id, logfile_path, byte_offset, started_at
		FROM capture_state ORDER BY started_at`)
	if err != nil {
		return nil, fmt.Errorf("conversation: list captures: %w", err)
	}
	defer rows.Close()
	var out []Capture
	for rows.Next() {
		var c Capture
		if err := rows.Scan(&c.WindowID, &c.CardID, &c.LogfilePath, &c.ByteOffset, &c.StartedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateCaptureLogPath replaces the logfile_path for the given window and
// resets byte_offset to 0. Called when a Claude sentinel placeholder resolves
// to the real transcript file; Codex uses ClaimCodexRollout.
func (s *Store) UpdateCaptureLogPath(ctx context.Context, windowID, logfilePath string) error {
	if windowID == "" {
		return errors.New("conversation: windowID is empty")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE capture_state
		SET logfile_path = ?, byte_offset = 0
		WHERE window_id = ?`, logfilePath, windowID)
	if err != nil {
		return fmt.Errorf("conversation: update logfile path: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("conversation: UpdateCaptureLogPath: no capture for window_id=%q", windowID)
	}
	return nil
}

// ClaimCodexRollout atomically binds the capture for windowID to a Codex
// rollout file and resets its byte_offset, unless another capture already holds
// that file. The claim is a single SQL statement, so captures racing for one
// rollout serialize inside SQLite and exactly one wins.
//
// Returns claimed=false (with nil error), leaving the row unchanged, when
// another capture holds the file.
func (s *Store) ClaimCodexRollout(ctx context.Context, windowID, rolloutPath string) (bool, error) {
	if windowID == "" {
		return false, errors.New("conversation: windowID is empty")
	}
	if rolloutPath == "" {
		return false, errors.New("conversation: rolloutPath is empty")
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE capture_state SET logfile_path = ?, byte_offset = 0
		WHERE window_id = ?
		  AND NOT EXISTS (
		    SELECT 1 FROM capture_state other
		    WHERE other.window_id <> capture_state.window_id
		      AND other.logfile_path = ?
		  )`, rolloutPath, windowID, rolloutPath)
	if err != nil {
		return false, fmt.Errorf("conversation: claim codex rollout: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	// Zero rows: either the capture row is gone or another capture holds the
	// file. Distinguish so callers get a real error for the former.
	if _, err := s.GetCapture(ctx, windowID); errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("conversation: ClaimCodexRollout: no capture for window_id=%q", windowID)
	} else if err != nil {
		return false, err
	}
	return false, nil
}

// AdvanceOffset updates the byte_offset for the given window.
func (s *Store) AdvanceOffset(ctx context.Context, windowID string, newOffset int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE capture_state SET byte_offset = ? WHERE window_id = ?`,
		newOffset, windowID)
	if err != nil {
		return fmt.Errorf("conversation: advance offset: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("conversation: AdvanceOffset: no capture for window_id=%q", windowID)
	}
	return nil
}

// DeleteCapture removes a capture-state row by window id.
func (s *Store) DeleteCapture(ctx context.Context, windowID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM capture_state WHERE window_id = ?`, windowID)
	if err != nil {
		return fmt.Errorf("conversation: delete capture: %w", err)
	}
	return nil
}

// AppendMessages atomically appends rendered text to raw_history/plain_history,
// inserts structured event rows into the messages table, and advances the
// capture byte offset. All writes happen in a single transaction so a daemon
// crash cannot leave the messages table and offset in an inconsistent state.
// seq for each event is allocated as MAX(seq)+1 within the transaction; SQLite
// serialises writes so there is no race between concurrent callers.
func (s *Store) AppendMessages(ctx context.Context, cardID, windowID, rendered string, events []MessageEvent, newOffset int64) error {
	if cardID == "" {
		return errors.New("conversation: cardID is empty")
	}
	if windowID == "" {
		return errors.New("conversation: windowID is empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Build a call-ID → tool-name map from tool_call events in this batch so
	// that tool_result events in the same chunk can carry the correct tool_name.
	callIDToName := make(map[string]string)
	for _, ev := range events {
		if ev.Role == "tool_call" && ev.ToolCallID != "" && ev.ToolName != "" {
			callIDToName[ev.ToolCallID] = ev.ToolName
		}
	}

	// Rendered history must describe only the events actually inserted. When
	// source-identity dedup suppresses a replayed event, the caller-supplied
	// rendered text (built from the whole batch) would otherwise append a
	// duplicate transcript entry even though no message row was written, so we
	// rebuild it from the surviving events instead.
	var insertedRendered strings.Builder
	sourceSuppressed := false

	for _, ev := range events {
		// Source-identity dedup: events carrying a stable SourceID (e.g.
		// opencode part/message IDs) are inserted at most once per card, so
		// mutable source rows re-read after a cursor reset cannot create
		// duplicate messages.
		if ev.SourceID != "" {
			var existing int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM messages WHERE card_id = ? AND source_id = ?`,
				cardID, ev.SourceID).Scan(&existing); err != nil {
				return fmt.Errorf("conversation: AppendMessages source dedup: %w", err)
			}
			if existing > 0 {
				sourceSuppressed = true
				continue
			}
		}
		// Codex Plan event_msg lines have a stable item id. A tailer retry or
		// replay of the same line must not create a second plan row.
		if ev.Role == "tool_call" && ev.ToolName == "ExitPlanMode" && ev.ToolCallID != "" {
			var existing int
			_ = tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'ExitPlanMode' AND tool_call_id = ?`,
				cardID, ev.ToolCallID).Scan(&existing)
			if existing > 0 {
				continue
			}
		}
		// A card worker's hook records the question under its real call ID, so
		// the transcript's copy of the same call is already stored.
		if ev.Role == "tool_call" && ev.ToolName == "AskUserQuestion" {
			exists, err := askUserQuestionExists(ctx, tx, cardID, ev.ToolCallID)
			if err != nil {
				return err
			}
			if exists {
				continue
			}
		}
		// Dedup: when ingesting a real tool_call that may have a synthetic
		// placeholder row (orcha-synth-* prefix) from the PreToolUse hook,
		// rewrite the placeholder and skip the normal INSERT.
		if ev.Role == "tool_call" && ev.ToolName == "AskUserQuestion" {
			if dedupSyntheticAskUserQuestion(ctx, tx, cardID, ev) {
				continue
			}
		}
		if ev.Role == "tool_call" && ev.ToolName == "ExitPlanMode" {
			if dedupSyntheticExitPlanMode(ctx, tx, cardID, ev) {
				continue
			}
		}

		if isCodexTurnStart(ev) {
			if err := abandonPendingQuestions(ctx, tx, cardID, ev.Ts); err != nil {
				return err
			}
		}

		var seq int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE card_id = ?`,
			cardID).Scan(&seq); err != nil {
			return fmt.Errorf("conversation: AppendMessages seq alloc: %w", err)
		}

		// Resolve tool_name for tool_result rows.
		toolName := ev.ToolName
		if ev.Role == "tool_result" && toolName == "" && ev.ToolCallID != "" {
			if name, ok := callIDToName[ev.ToolCallID]; ok {
				toolName = name
			} else {
				// Cross-chunk fallback: look up the most recent tool_call with this ID
				// from previously committed rows.
				_ = tx.QueryRowContext(ctx,
					`SELECT COALESCE(tool_name,'') FROM messages
					 WHERE card_id = ? AND role = 'tool_call' AND tool_call_id = ?
					 ORDER BY seq DESC LIMIT 1`,
					cardID, ev.ToolCallID).Scan(&toolName)
			}
		}

		// Done here because only here is the output's tool name known.
		if ev.Role == "tool_result" && toolName == "AskUserQuestion" {
			if err := convertCodexQuestionResult(ctx, tx, cardID, &ev); err != nil {
				return err
			}
		}

		toolNameSQL := sql.NullString{String: toolName, Valid: toolName != ""}
		toolCallIDSQL := sql.NullString{String: ev.ToolCallID, Valid: ev.ToolCallID != ""}
		sourceIDSQL := sql.NullString{String: ev.SourceID, Valid: ev.SourceID != ""}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages (card_id, seq, ts, role, tool_name, tool_call_id, source_id, payload_json, rendered_text)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			cardID, seq, ev.Ts.UTC(), ev.Role, toolNameSQL, toolCallIDSQL, sourceIDSQL, ev.PayloadJSON, ev.RenderedText,
		); err != nil {
			return fmt.Errorf("conversation: AppendMessages insert: %w", err)
		}
		insertedRendered.WriteString(ev.RenderedText)
	}

	// Callers that carry source identities (opencode) build `rendered` as the
	// concatenation of the batch's RenderedText, so rebuilding from the
	// inserted subset is identical when nothing was suppressed. Callers whose
	// rendered text is not derived from events never set SourceID and keep the
	// caller-supplied string.
	if sourceSuppressed {
		rendered = insertedRendered.String()
	}
	if rendered != "" {
		now := time.Now().UTC()
		res, err := tx.ExecContext(ctx, `UPDATE conversations
			SET raw_history = raw_history || ?,
			    plain_history = plain_history || ?,
			    updated_at = ?
			WHERE card_id = ?`, rendered, rendered, now, cardID)
		if err != nil {
			return fmt.Errorf("conversation: AppendMessages update raw: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("conversation: AppendMessages: no conversation row for card_id=%q", cardID)
		}
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE capture_state SET byte_offset = ? WHERE window_id = ?`, newOffset, windowID)
	if err != nil {
		return fmt.Errorf("conversation: AppendMessages advance offset: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("conversation: AppendMessages: no capture for window_id=%q", windowID)
	}
	return tx.Commit()
}

// AppendSyntheticMessages inserts structured event rows into the messages table
// without touching capture_state or conversations.raw_history. Used by the
// PreToolUse hook to synthesize rows outside the normal JSONL ingest path.
// The whole transaction is retried on transient SQLite busy/locked errors (up
// to busyRetryMaxAttempts attempts with randomized backoff, bounded by ctx):
// the deferred transaction's read-to-write upgrade can lose the race against
// concurrent JSONL ingest writers, and a synthetic row lost that way is never
// re-emitted by the normal ingest path. Re-runs are idempotent via the
// per-event dedup guards.
func (s *Store) AppendSyntheticMessages(ctx context.Context, cardID string, events []MessageEvent) error {
	if cardID == "" {
		return errors.New("conversation: cardID is empty")
	}
	return retryOnBusy(ctx, func() error {
		return s.appendSyntheticMessagesTx(ctx, cardID, events)
	})
}

// appendSyntheticMessagesTx runs a single AppendSyntheticMessages attempt on a
// fresh transaction; each retry must start from a new BeginTx because a
// rolled-back transaction cannot be reused.
func (s *Store) appendSyntheticMessagesTx(ctx context.Context, cardID string, events []MessageEvent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, ev := range events {
		// Idempotency guard: skip if an unresolved synthetic placeholder row with
		// the same input already exists. Prevents duplicate widgets when the
		// PreToolUse hook fires twice for the same tool call.
		// A row with a real call ID is one question invocation: only a repeat
		// of that ID is a duplicate. A synthetic ID identifies nothing, so any
		// pending question absorbs it.
		if ev.Role == "tool_call" && ev.ToolName == "AskUserQuestion" {
			if !strings.HasPrefix(ev.ToolCallID, "orcha-synth-") {
				exists, err := askUserQuestionExists(ctx, tx, cardID, ev.ToolCallID)
				if err != nil {
					return err
				}
				if exists {
					continue
				}
			} else if syntheticAUQAlreadyPending(ctx, tx, cardID, ev) {
				continue
			}
		}
		if ev.Role == "tool_call" && ev.ToolName == "ExitPlanMode" {
			if syntheticExitPlanModeAlreadyPending(ctx, tx, cardID, ev) {
				continue
			}
		}

		var seq int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE card_id = ?`,
			cardID).Scan(&seq); err != nil {
			return fmt.Errorf("conversation: AppendSyntheticMessages seq: %w", err)
		}
		toolNameSQL := sql.NullString{String: ev.ToolName, Valid: ev.ToolName != ""}
		toolCallIDSQL := sql.NullString{String: ev.ToolCallID, Valid: ev.ToolCallID != ""}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages (card_id, seq, ts, role, tool_name, tool_call_id, payload_json, rendered_text)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			cardID, seq, ev.Ts.UTC(), ev.Role, toolNameSQL, toolCallIDSQL, ev.PayloadJSON, ev.RenderedText,
		); err != nil {
			return fmt.Errorf("conversation: AppendSyntheticMessages insert: %w", err)
		}
	}

	return tx.Commit()
}

// LastOpencodeToDoPayload returns the payload_json of the most recently
// inserted opencode_todo row for cardID, or "" when none exists.
func (s *Store) LastOpencodeToDoPayload(ctx context.Context, cardID string) (string, error) {
	var payload string
	err := s.db.QueryRowContext(ctx,
		`SELECT payload_json FROM messages WHERE card_id = ? AND role = 'opencode_todo'
		 ORDER BY seq DESC LIMIT 1`, cardID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("conversation: LastOpencodeToDoPayload: %w", err)
	}
	return payload, nil
}

// ListMessages returns message rows for cardID with seq > since, ordered by
// seq ascending, capped at limit rows. Also returns the total row count for
// that cardID. Returns an empty slice (not an error) when no rows exist.
func (s *Store) ListMessages(ctx context.Context, cardID string, since, limit int64) ([]Message, int64, error) {
	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ?`, cardID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("conversation: ListMessages count: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, ts, role, COALESCE(tool_name,''), COALESCE(source_id,''), payload_json, rendered_text
		 FROM messages WHERE card_id = ? AND seq > ?
		 ORDER BY seq LIMIT ?`, cardID, since, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("conversation: ListMessages query: %w", err)
	}
	defer rows.Close()

	var out []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.Seq, &m.Ts, &m.Role, &m.ToolName, &m.SourceID, &m.PayloadJSON, &m.RenderedText); err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// UnhandledEventsByRole returns the rows of the given role for cardID whose
// source identity has not yet been claimed via ClaimHandledEvent, oldest
// first. Rows without a stable source_id are skipped: without an identity
// there is no way to guarantee they are acted on exactly once, and acting
// twice would recycle a healthy window or resend a completion signal.
func (s *Store) UnhandledEventsByRole(ctx context.Context, cardID, role string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT m.seq, m.ts, m.role, COALESCE(m.tool_name,''), m.source_id, m.payload_json, m.rendered_text
		 FROM messages m
		 LEFT JOIN handled_runtime_errors h
		   ON h.card_id = m.card_id AND h.source_id = m.source_id
		 WHERE m.card_id = ? AND m.role = ? AND m.source_id IS NOT NULL AND m.source_id != ''
		   AND h.source_id IS NULL
		 ORDER BY m.seq`, cardID, role)
	if err != nil {
		return nil, fmt.Errorf("conversation: UnhandledEventsByRole: %w", err)
	}
	defer rows.Close()

	var out []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.Seq, &m.Ts, &m.Role, &m.ToolName, &m.SourceID, &m.PayloadJSON, &m.RenderedText); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ClaimHandledEvent marks (cardID, sourceID) as handled and reports whether
// THIS call is the one that claimed it. The insert is the claim: a second
// caller — a concurrent reconciliation pass, or the same daemon after a
// restart replaying an already-processed event — gets false and must not act.
func (s *Store) ClaimHandledEvent(ctx context.Context, cardID, sourceID string, at time.Time) (bool, error) {
	if strings.TrimSpace(sourceID) == "" {
		return false, nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO handled_runtime_errors (card_id, source_id, handled_at)
		 VALUES (?, ?, ?)`, cardID, sourceID, at.UTC())
	if err != nil {
		return false, fmt.Errorf("conversation: ClaimHandledEvent: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("conversation: ClaimHandledEvent rows: %w", err)
	}
	return affected > 0, nil
}

// LatestEventByRole returns the newest row of the given role for cardID
// regardless of claim state, plus whether it has already been claimed via
// ClaimHandledEvent. UnhandledEventsByRole excludes claimed rows entirely,
// so it cannot answer "what was the most recent event, and was it already
// acted on" - the question a caller needs after a process restart to
// durably recover a claimed-but-not-yet-acted-on event rather than losing
// it with an in-memory flag. Reports found=false (not an error) when the
// card has no row of that role with a stable source_id.
func (s *Store) LatestEventByRole(ctx context.Context, cardID, role string) (Message, bool, bool, error) {
	var m Message
	var claimed bool
	err := s.db.QueryRowContext(ctx,
		`SELECT m.seq, m.ts, m.role, COALESCE(m.tool_name,''), m.source_id, m.payload_json, m.rendered_text,
		        h.source_id IS NOT NULL
		 FROM messages m
		 LEFT JOIN handled_runtime_errors h
		   ON h.card_id = m.card_id AND h.source_id = m.source_id
		 WHERE m.card_id = ? AND m.role = ? AND m.source_id IS NOT NULL AND m.source_id != ''
		 ORDER BY m.seq DESC LIMIT 1`, cardID, role).
		Scan(&m.Seq, &m.Ts, &m.Role, &m.ToolName, &m.SourceID, &m.PayloadJSON, &m.RenderedText, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, false, nil
	}
	if err != nil {
		return Message{}, false, false, fmt.Errorf("conversation: LatestEventByRole: %w", err)
	}
	return m, claimed, true, nil
}

// MarkOpencodeContinueLaunched durably records that a continuation was
// actually launched off (cardID, sourceID), distinct from the claim
// ClaimHandledEvent records on the same source event. The claim only means
// "acted on, do not rescan" — the newest turn_finish event stays claimed
// forever after a continuation, so without this separate record a restart or
// a later pass with no fresh turn_finish event cannot tell "claimed, launch
// still owed" (recoverable via the durable pending path) apart from
// "claimed, and its continuation already launched" (nothing left to do; a
// missing later event means the card genuinely has no recoverable work).
func (s *Store) MarkOpencodeContinueLaunched(ctx context.Context, cardID, sourceID string, at time.Time) error {
	if strings.TrimSpace(sourceID) == "" {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO opencode_continue_launches (card_id, source_id, launched_at)
		 VALUES (?, ?, ?)`, cardID, sourceID, at.UTC()); err != nil {
		return fmt.Errorf("conversation: MarkOpencodeContinueLaunched: %w", err)
	}
	return nil
}

// OpencodeContinueLaunched reports whether a continuation has already been
// durably recorded as launched off (cardID, sourceID) via
// MarkOpencodeContinueLaunched.
func (s *Store) OpencodeContinueLaunched(ctx context.Context, cardID, sourceID string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM opencode_continue_launches WHERE card_id = ? AND source_id = ?`,
		cardID, sourceID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("conversation: OpencodeContinueLaunched: %w", err)
	}
	return true, nil
}

// UnhandledRuntimeErrors returns the runtime_error rows for cardID whose
// source identity has not yet been claimed via ClaimRuntimeError, oldest
// first. Thin wrapper over UnhandledEventsByRole kept for existing callers.
func (s *Store) UnhandledRuntimeErrors(ctx context.Context, cardID string) ([]Message, error) {
	return s.UnhandledEventsByRole(ctx, cardID, RoleRuntimeError)
}

// ClaimRuntimeError marks (cardID, sourceID) as handled and reports whether
// THIS call is the one that claimed it. Thin wrapper over ClaimHandledEvent
// kept for existing callers.
func (s *Store) ClaimRuntimeError(ctx context.Context, cardID, sourceID string, at time.Time) (bool, error) {
	return s.ClaimHandledEvent(ctx, cardID, sourceID, at)
}

// IngestedSourceIDs returns the set of non-empty source_id values already
// stored for cardID whose value starts with prefix. Used by source-scan
// ingestion paths (e.g. opencode message errors, which have no monotonic
// cursor) to determine which source events are still pending.
func (s *Store) IngestedSourceIDs(ctx context.Context, cardID, prefix string) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT source_id FROM messages
		 WHERE card_id = ? AND source_id IS NOT NULL AND source_id LIKE ? || '%'`,
		cardID, prefix)
	if err != nil {
		return nil, fmt.Errorf("conversation: IngestedSourceIDs: %w", err)
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// FindPendingAskUserQuestionID returns the tool_call_id of the most recent
// unresolved AskUserQuestion tool_call row for cardID and whether one was
// found. "Unresolved" means no matching tool_result row exists for that ID.
// Returns "", false, nil when no unresolved AskUserQuestion exists.
func (s *Store) FindPendingAskUserQuestionID(ctx context.Context, cardID string) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT tool_call_id FROM messages
		 WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'
		   AND tool_call_id IS NOT NULL AND tool_call_id != ''
		   AND NOT EXISTS (
		       SELECT 1 FROM messages r
		       WHERE r.card_id = messages.card_id
		         AND r.role = 'tool_result' AND r.tool_call_id = messages.tool_call_id
		   )
		 ORDER BY seq DESC LIMIT 1`, cardID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("conversation: FindPendingAskUserQuestionID: %w", err)
	}
	return id, true, nil
}

// FindPendingExitPlanModeID returns the tool_call_id of the most recent
// unresolved ExitPlanMode tool_call row for cardID and whether one was found.
// "Unresolved" means no matching tool_result row exists for that call ID.
// Draft rows (tool_call_id LIKE 'orcha-draft-%', synthesized from plan-file
// Write hooks while Claude is still drafting) are excluded: they render as
// plan content but never become an actionable pending plan.
// Returns "", false, nil when no unresolved ExitPlanMode exists.
func (s *Store) FindPendingExitPlanModeID(ctx context.Context, cardID string) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT tool_call_id FROM messages
		 WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'ExitPlanMode'
		   AND tool_call_id IS NOT NULL AND tool_call_id != ''
		   AND tool_call_id NOT LIKE 'orcha-draft-%'
		   AND NOT EXISTS (
		       SELECT 1 FROM messages r
		       WHERE r.card_id = messages.card_id
		         AND r.role = 'tool_result' AND r.tool_call_id = messages.tool_call_id
		   )
		 ORDER BY seq DESC LIMIT 1`, cardID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("conversation: FindPendingExitPlanModeID: %w", err)
	}
	return id, true, nil
}

// PendingAskUserQuestionSince is FindPendingAskUserQuestionID limited to the
// worker that started at since: it ignores a question recorded before then, which
// an earlier session left behind.
func (s *Store) PendingAskUserQuestionSince(ctx context.Context, cardID string, since time.Time) (callID string, found bool, err error) {
	var ts time.Time
	err = s.db.QueryRowContext(ctx,
		`SELECT tool_call_id, ts FROM messages
		 WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'
		   AND tool_call_id IS NOT NULL AND tool_call_id != ''
		   AND NOT EXISTS (
		       SELECT 1 FROM messages r
		       WHERE r.card_id = messages.card_id
		         AND r.role = 'tool_result' AND r.tool_call_id = messages.tool_call_id
		   )
		 ORDER BY seq DESC LIMIT 1`, cardID).Scan(&callID, &ts)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && ts.Before(since)) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("conversation: PendingAskUserQuestionSince: %w", err)
	}
	return callID, true, nil
}

// askUserQuestionExists reports whether cardID already has the AskUserQuestion
// call callID.
func askUserQuestionExists(ctx context.Context, tx *sql.Tx, cardID, callID string) (bool, error) {
	if callID == "" {
		return false, nil
	}
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages
		 WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion' AND tool_call_id = ?`,
		cardID, callID).Scan(&n); err != nil {
		return false, fmt.Errorf("conversation: AskUserQuestion dedup: %w", err)
	}
	return n > 0, nil
}

// HasToolResult reports whether a tool_result row exists for toolCallID in cardID.
func (s *Store) HasToolResult(ctx context.Context, cardID, toolCallID string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_call_id = ?`,
		cardID, toolCallID).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("conversation: HasToolResult: %w", err)
	}
	return count > 0, nil
}

// GetLatestResolvedAUQToolCallID returns the tool_call_id of the most recent
// tool_result row that has a matching AskUserQuestion tool_call row. This covers
// both the case where the tool_result was recorded against the original synth ID
// and the case where dedup rewrote the tool_call row to a real toolu_* before
// the tool_result arrived. Returns ("", false, nil) when not found.
func (s *Store) GetLatestResolvedAUQToolCallID(ctx context.Context, cardID string) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `
		SELECT m.tool_call_id FROM messages m
		WHERE m.card_id = ? AND m.role = 'tool_result'
		  AND EXISTS (
		    SELECT 1 FROM messages tc
		    WHERE tc.card_id = m.card_id AND tc.role = 'tool_call'
		      AND tc.tool_name = 'AskUserQuestion' AND tc.tool_call_id = m.tool_call_id
		  )
		ORDER BY m.seq DESC LIMIT 1`, cardID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("conversation: GetLatestResolvedAUQToolCallID: %w", err)
	}
	return id, true, nil
}

// GetToolResultPayload returns the payload_json for the most recent tool_result
// row matching toolCallID in cardID. Returns ("", false, nil) when not found.
func (s *Store) GetToolResultPayload(ctx context.Context, cardID, toolCallID string) (string, bool, error) {
	var payload string
	err := s.db.QueryRowContext(ctx,
		`SELECT payload_json FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_call_id = ? ORDER BY seq DESC LIMIT 1`,
		cardID, toolCallID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("conversation: GetToolResultPayload: %w", err)
	}
	return payload, true, nil
}
