// Package directorsess persists director sessions and per-session message logs
// in a local SQLite database under <projectDir>/.orcha/director_sessions/.
package directorsess

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrSessionNotFound is returned by Get when no session matches the given id.
var ErrSessionNotFound = errors.New("directorsess: session not found")

// ErrInvalidKind is returned by CreateKind when kind is not one of the two
// valid session kinds (KindDirector or KindBugReport). Nothing is persisted.
var ErrInvalidKind = errors.New("directorsess: invalid session kind")

// Session kinds. A session's kind selects which kickoff prompt the create
// handler renders; persistence, renaming, ending and the conversation viewer
// are shared across kinds. Only these two values are valid.
const (
	// KindDirector is the ordinary director session kind, and the default for
	// rows that predate the kind column.
	KindDirector = "director"
	// KindBugReport marks an investigation session that produces a
	// copy/paste-able orcha bug report and never edits orcha code.
	KindBugReport = "bug_report"
)

// Session is one director session row.
type Session struct {
	ID             string
	Label          string
	AgentName      string
	PlanMode       bool
	Status         string
	TmuxWindow     string
	StartedAt      time.Time
	LastActivityAt time.Time
	Kind           string
	UserEmail      string // optional; when set, stamped as GIT_AUTHOR_EMAIL and BDD_ACTOR on the spawned window
	// ClaudeSessionID is the UUID orcha generated and passed to `claude
	// --session-id <uuid>` for this session's spawn, when the session's
	// agent is FamilyClaude. Empty for sessions created before this field
	// existed, and for non-Claude director sessions (codex/opencode);
	// callers must gate the deterministic transcript-resolution path on a
	// non-empty value and fall back to heuristic discovery otherwise.
	ClaudeSessionID string
}

// Message is one structured event appended to a session's log.
type Message struct {
	SessionID string
	Seq       int64
	Type      string
	Payload   json.RawMessage
	CreatedAt time.Time
}

// Store owns the SQLite database that persists director sessions and messages.
type Store struct {
	db *sql.DB
}

const subdirRoot = "director_sessions"
const dbFilename = "db.sqlite"

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
    id               TEXT PRIMARY KEY,
    label            TEXT NOT NULL,
    agent_name       TEXT NOT NULL,
    plan_mode        INTEGER NOT NULL DEFAULT 0,
    status           TEXT NOT NULL,
    tmux_window      TEXT NOT NULL,
    started_at       DATETIME NOT NULL,
    last_activity_at DATETIME NOT NULL,
    user_email       TEXT NOT NULL DEFAULT '',
    kind             TEXT NOT NULL DEFAULT 'director'
);
CREATE TABLE IF NOT EXISTS messages (
    session_id TEXT NOT NULL REFERENCES sessions(id),
    seq        INTEGER NOT NULL,
    type       TEXT NOT NULL,
    payload    TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    PRIMARY KEY (session_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_messages_session_seq ON messages(session_id, seq);
`

// Open creates the directory if missing, opens (or creates) the SQLite
// database, applies schema migrations, and enables WAL mode. Idempotent.
func Open(projectDir string) (*Store, error) {
	dir := filepath.Join(projectDir, ".orcha", subdirRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("directorsess: ensure dir: %w", err)
	}
	dbPath := filepath.Join(dir, dbFilename)
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("directorsess: open db: %w", err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("directorsess: enable WAL: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("directorsess: migrate: %w", err)
	}
	// Idempotent migration: add user_email to existing DBs that predate the column.
	_, err = db.Exec(`ALTER TABLE sessions ADD COLUMN user_email TEXT NOT NULL DEFAULT ''`)
	if err != nil && !isDuplicateColumnError(err) {
		db.Close()
		return nil, fmt.Errorf("directorsess: migrate user_email: %w", err)
	}
	// Idempotent migration: add claude_session_id to existing DBs that predate
	// the column. Existing rows default to '', which gates them onto the
	// heuristic transcript-discovery fallback.
	_, err = db.Exec(`ALTER TABLE sessions ADD COLUMN claude_session_id TEXT NOT NULL DEFAULT ''`)
	if err != nil && !isDuplicateColumnError(err) {
		db.Close()
		return nil, fmt.Errorf("directorsess: migrate claude_session_id: %w", err)
	}
	// Idempotent migration: add kind to existing DBs that predate the column.
	// Existing rows default to 'director' — the only kind that existed before
	// bug_report sessions were introduced.
	_, err = db.Exec(`ALTER TABLE sessions ADD COLUMN kind TEXT NOT NULL DEFAULT 'director'`)
	if err != nil && !isDuplicateColumnError(err) {
		db.Close()
		return nil, fmt.Errorf("directorsess: migrate kind: %w", err)
	}
	return &Store{db: db}, nil
}

// isDuplicateColumnError returns true when SQLite rejects an ALTER TABLE ADD
// COLUMN because the column already exists.
func isDuplicateColumnError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "duplicate column name")
}

// Shutdown closes the underlying database connection.
func (s *Store) Shutdown() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// idAlphabet is a lowercase base32 alphabet (a-z2-7) for session IDs.
const idAlphabet = "abcdefghijklmnopqrstuvwxyz234567"

// newID returns a new "d-xxxx" session ID using 20 bits from crypto/rand.
func newID() (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("directorsess: rand read: %w", err)
	}
	n := uint32(b[0])<<12 | uint32(b[1])<<4 | uint32(b[2])>>4
	chars := [4]byte{
		idAlphabet[(n>>15)&0x1f],
		idAlphabet[(n>>10)&0x1f],
		idAlphabet[(n>>5)&0x1f],
		idAlphabet[n&0x1f],
	}
	return "d-" + string(chars[:]), nil
}

// DefaultLabel returns the default label for a director session started at t,
// using the format "Director · <12-hour time>". Used by Create and by the PATCH
// rename handler when an empty label is saved (which reverts to the session's
// own start time, not the current wall clock).
func DefaultLabel(t time.Time) string {
	return "Director · " + t.Format("3:04 PM")
}

// Create inserts a new ordinary director session (kind "director"). Label is
// set to "Director · <12-hour time>" if empty. Status is "active";
// StartedAt == LastActivityAt == now.
func (s *Store) Create(ctx context.Context, agentName string, planMode bool, label string, tmuxWindow string) (Session, error) {
	return s.CreateKind(ctx, KindDirector, agentName, planMode, label, tmuxWindow)
}

// CreateKind inserts a new session of the given kind. Only KindDirector and
// KindBugReport are valid; any other value — including the empty string —
// returns an error wrapping ErrInvalidKind and leaves no session row.
// Otherwise identical to Create: label defaults to
// "Director · <12-hour time>" when empty, status is "active", and
// StartedAt == LastActivityAt == now.
func (s *Store) CreateKind(ctx context.Context, kind string, agentName string, planMode bool, label string, tmuxWindow string) (Session, error) {
	switch kind {
	case KindDirector, KindBugReport:
	default:
		return Session{}, fmt.Errorf("directorsess: create: %w %q (want %q or %q)",
			ErrInvalidKind, kind, KindDirector, KindBugReport)
	}
	now := time.Now()
	if label == "" {
		label = DefaultLabel(now)
	}

	var id string
	for range 2 {
		candidate, err := newID()
		if err != nil {
			return Session{}, err
		}
		var existing string
		err = s.db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE id = ?`, candidate).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			id = candidate
			break
		}
		if err != nil {
			return Session{}, fmt.Errorf("directorsess: id collision check: %w", err)
		}
	}
	if id == "" {
		return Session{}, fmt.Errorf("directorsess: could not generate unique session ID")
	}

	planModeInt := 0
	if planMode {
		planModeInt = 1
	}
	nowUTC := now.UTC()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, label, agent_name, plan_mode, status, tmux_window, started_at, last_activity_at, kind)
		 VALUES (?, ?, ?, ?, 'active', ?, ?, ?, ?)`,
		id, label, agentName, planModeInt, tmuxWindow, nowUTC, nowUTC, kind)
	if err != nil {
		return Session{}, fmt.Errorf("directorsess: create: %w", err)
	}
	return Session{
		ID:             id,
		Label:          label,
		AgentName:      agentName,
		PlanMode:       planMode,
		Status:         "active",
		TmuxWindow:     tmuxWindow,
		StartedAt:      nowUTC,
		LastActivityAt: nowUTC,
		Kind:           kind,
	}, nil
}

// Get returns the session with the given id. Returns ErrSessionNotFound if no
// such session exists.
func (s *Store) Get(ctx context.Context, id string) (Session, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, label, agent_name, plan_mode, status, tmux_window, started_at, last_activity_at, user_email, claude_session_id, kind
		 FROM sessions WHERE id = ?`, id)
	sess, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("directorsess: get: %w", err)
	}
	return sess, nil
}

// List returns all sessions ordered newest-first by started_at. When
// includeClosed is false, sessions with status=="closed" are omitted.
func (s *Store) List(ctx context.Context, includeClosed bool) ([]Session, error) {
	q := `SELECT id, label, agent_name, plan_mode, status, tmux_window, started_at, last_activity_at, user_email, claude_session_id, kind
	      FROM sessions`
	if !includeClosed {
		q += ` WHERE status != 'closed'`
	}
	q += ` ORDER BY started_at DESC`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("directorsess: list: %w", err)
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// UpdateStatus sets the status field for the given session.
func (s *Store) UpdateStatus(ctx context.Context, id string, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("directorsess: update status: %w", err)
	}
	return requireOneRow(res, "UpdateStatus", id)
}

// MarkAttentionIfOpen atomically sets the status to "attention" unless the
// session is already closed, and reports whether the status was applied. The
// status check and the write are a single UPDATE, so a session ended between
// the caller's ownership check and this write stays closed: a late hook event
// must never resurrect an ended session (bd orcha-mt7zlh). A closed or
// vanished session yields (false, nil) — an expected outcome for a late
// delivery, not an error.
func (s *Store) MarkAttentionIfOpen(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET status = 'attention' WHERE id = ? AND status != 'closed'`, id)
	if err != nil {
		return false, fmt.Errorf("directorsess: mark attention if open: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("directorsess: mark attention if open: rows affected: %w", err)
	}
	return n > 0, nil
}

// UpdateLastActivity sets last_activity_at for the given session.
func (s *Store) UpdateLastActivity(ctx context.Context, id string, t time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET last_activity_at = ? WHERE id = ?`, t.UTC(), id)
	if err != nil {
		return fmt.Errorf("directorsess: update last activity: %w", err)
	}
	return requireOneRow(res, "UpdateLastActivity", id)
}

// Close sets the session status to "closed" and updates last_activity_at.
func (s *Store) Close(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET status = 'closed', last_activity_at = ? WHERE id = ?`,
		time.Now().UTC(), id)
	if err != nil {
		return fmt.Errorf("directorsess: close session: %w", err)
	}
	return requireOneRow(res, "Close", id)
}

// AppendMessage appends a message to the session's log. Seq is assigned as
// MAX(seq)+1 per session, starting at 1. Returns ErrSessionNotFound if the
// session does not exist (FK constraint).
func (s *Store) AppendMessage(ctx context.Context, sessionID string, msgType string, payload json.RawMessage) (Message, error) {
	return s.AppendMessageAt(ctx, sessionID, msgType, payload, time.Now())
}

// AppendMessageAt is AppendMessage with an explicit creation time, for rows
// saved after the event they describe.
func (s *Store) AppendMessageAt(ctx context.Context, sessionID string, msgType string, payload json.RawMessage, at time.Time) (Message, error) {
	at = at.UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()

	var seq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE session_id = ?`,
		sessionID).Scan(&seq); err != nil {
		return Message{}, fmt.Errorf("directorsess: seq alloc: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO messages (session_id, seq, type, payload, created_at) VALUES (?, ?, ?, ?, ?)`,
		sessionID, seq, msgType, string(payload), at); err != nil {
		return Message{}, fmt.Errorf("directorsess: append message: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Message{}, err
	}
	return Message{
		SessionID: sessionID,
		Seq:       seq,
		Type:      msgType,
		Payload:   payload,
		CreatedAt: at,
	}, nil
}

// Messages returns messages for sessionID with Seq > sinceSeq, ordered by Seq
// ascending, capped at limit rows.
func (s *Store) Messages(ctx context.Context, sessionID string, sinceSeq int64, limit int) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT session_id, seq, type, payload, created_at
		 FROM messages WHERE session_id = ? AND seq > ?
		 ORDER BY seq LIMIT ?`, sessionID, sinceSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("directorsess: messages: %w", err)
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var payloadStr string
		if err := rows.Scan(&m.SessionID, &m.Seq, &m.Type, &payloadStr, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.Payload = json.RawMessage(payloadStr)
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpdateLabel sets the label field for the given session. Returns
// ErrSessionNotFound if no session with the given id exists.
func (s *Store) UpdateLabel(ctx context.Context, id, label string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET label = ? WHERE id = ?`, label, id)
	if err != nil {
		return fmt.Errorf("directorsess: update label: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// UpdatePlanMode sets the plan_mode field for the given session.
func (s *Store) UpdatePlanMode(ctx context.Context, id string, planMode bool) error {
	planModeInt := 0
	if planMode {
		planModeInt = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET plan_mode = ? WHERE id = ?`, planModeInt, id)
	if err != nil {
		return fmt.Errorf("directorsess: update plan mode: %w", err)
	}
	return requireOneRow(res, "UpdatePlanMode", id)
}

// UpdateTmuxWindow sets the tmux_window field for the given session.
func (s *Store) UpdateTmuxWindow(ctx context.Context, id string, window string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET tmux_window = ? WHERE id = ?`, window, id)
	if err != nil {
		return fmt.Errorf("directorsess: update tmux window: %w", err)
	}
	return requireOneRow(res, "UpdateTmuxWindow", id)
}

// scanSession is a helper that scans a session row from either *sql.Row or *sql.Rows.
func scanSession(row interface {
	Scan(dest ...any) error
}) (Session, error) {
	var sess Session
	var planModeInt int
	if err := row.Scan(&sess.ID, &sess.Label, &sess.AgentName, &planModeInt, &sess.Status,
		&sess.TmuxWindow, &sess.StartedAt, &sess.LastActivityAt, &sess.UserEmail, &sess.ClaudeSessionID, &sess.Kind); err != nil {
		return Session{}, err
	}
	sess.PlanMode = planModeInt != 0
	return sess, nil
}

// SetUserEmail persists the user email for the given session. Follows the same
// pattern as UpdateStatus.
func (s *Store) SetUserEmail(ctx context.Context, id string, email string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET user_email = ? WHERE id = ?`, email, id)
	if err != nil {
		return fmt.Errorf("directorsess: set user email: %w", err)
	}
	return requireOneRow(res, "SetUserEmail", id)
}

// SetClaudeSessionID persists the UUID orcha passed to `claude --session-id`
// for this session. Follows the same pattern as SetUserEmail.
func (s *Store) SetClaudeSessionID(ctx context.Context, id string, claudeSessionID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET claude_session_id = ? WHERE id = ?`, claudeSessionID, id)
	if err != nil {
		return fmt.Errorf("directorsess: set claude session id: %w", err)
	}
	return requireOneRow(res, "SetClaudeSessionID", id)
}

func requireOneRow(res sql.Result, op, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("directorsess: %s: no session with id=%q", op, id)
	}
	return nil
}
