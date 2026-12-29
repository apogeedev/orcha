package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// dbPath follows OpenCode's own resolution order: OPENCODE_DB, then XDG. It
// knows nothing of orcha's ORCHA_OPENCODE_DB_PATH, so orcha has to find the
// database the way it does with a real install.
func dbPath() string {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(os.Getenv("HOME"), ".local", "share")
	}
	name := os.Getenv("OPENCODE_DB")
	if filepath.IsAbs(name) {
		return name
	}
	if name == "" {
		name = "opencode.db"
	}
	return filepath.Join(data, "opencode", name)
}

// openDB opens the database, creating it and its schema if needed.
func openDB() (*sql.DB, error) {
	path := dbPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("fake opencode: create database dir: %w", err)
	}
	// busy_timeout absorbs the overlap with the daemon's readers and with
	// another fake server writing to the same database.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("fake opencode: open database %q: %w", path, err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("fake opencode: create schema: %w", err)
	}
	return db, nil
}

// schema has the tables internal/conversation reads, with every column that
// OpenCode 2.7.0 gives them, so a query that starts selecting another existing
// column keeps working here. The 1.x session, message and part tables are absent.
const schema = `
CREATE TABLE IF NOT EXISTS session_v2 (
	id text PRIMARY KEY,
	project_id text NOT NULL,
	workspace_id text,
	parent_id text,
	fork_session_id text,
	fork_boundary text,
	slug text NOT NULL,
	directory text NOT NULL,
	path text,
	title text,
	version text NOT NULL,
	share_url text,
	summary_additions integer,
	summary_deletions integer,
	summary_files integer,
	summary_diffs text,
	metadata text,
	cost real DEFAULT 0 NOT NULL,
	tokens_input integer DEFAULT 0 NOT NULL,
	tokens_output integer DEFAULT 0 NOT NULL,
	tokens_reasoning integer DEFAULT 0 NOT NULL,
	tokens_cache_read integer DEFAULT 0 NOT NULL,
	tokens_cache_write integer DEFAULT 0 NOT NULL,
	revert text,
	permission text,
	agent text,
	model text,
	time_created integer NOT NULL,
	time_updated integer NOT NULL,
	time_busy integer,
	time_idle integer,
	time_viewed integer,
	idle_outcome text,
	time_compacting integer,
	time_archived integer,
	time_suspended integer,
	resume_attempts integer DEFAULT 0 NOT NULL,
	doorbell integer DEFAULT false NOT NULL
);
CREATE TABLE IF NOT EXISTS session_message (
	id text PRIMARY KEY,
	session_id text NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
	type text NOT NULL,
	seq integer NOT NULL,
	time_created integer NOT NULL,
	time_updated integer NOT NULL,
	data text NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS session_message_session_seq_idx ON session_message (session_id, seq);
CREATE TABLE IF NOT EXISTS session_part (
	message_id text NOT NULL REFERENCES session_message(id) ON DELETE CASCADE,
	session_id text NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
	ordinal integer NOT NULL,
	type text NOT NULL,
	call_id text,
	time_created integer NOT NULL,
	time_updated integer NOT NULL,
	data text NOT NULL,
	PRIMARY KEY (message_id, ordinal)
);`

// insertSession adds the session row the capture sentinel binds to: title is the
// correlation ID, directory is the launch cwd, and time_created is sampled now,
// after the daemon's pre-spawn baseline, which discovery requires.
func insertSession(db *sql.DB, title, directory string, model *modelRef) (string, error) {
	id := "ses_" + randomHex()
	now := time.Now().UnixMilli()
	var modelJSON any
	if model != nil {
		modelJSON = encode(model)
	}
	_, err := db.Exec(`
		INSERT INTO session_v2 (id, project_id, slug, directory, title, version, model, time_created, time_updated)
		VALUES (?, 'prj_smoke', 'smoke', ?, ?, ?, ?, ?, ?)`,
		id, directory, title, version, modelJSON, now, now)
	if err != nil {
		return "", fmt.Errorf("fake opencode: insert session: %w", err)
	}
	return id, nil
}

func sessionExists(db *sql.DB, id string) (exists bool, err error) {
	err = db.QueryRow(`SELECT EXISTS (SELECT 1 FROM session_v2 WHERE id = ?)`, id).Scan(&exists)
	return exists, err
}

func updateSessionModel(db *sql.DB, id string, model *modelRef) error {
	_, err := db.Exec(`UPDATE session_v2 SET model = ? WHERE id = ?`, encode(model), id)
	return err
}

func isFirstPrompt(db *sql.DB, sessionID string) (first bool, err error) {
	err = db.QueryRow(`SELECT NOT EXISTS (SELECT 1 FROM session_message WHERE session_id = ? AND type = 'user')`,
		sessionID).Scan(&first)
	return first, err
}

func insertUserMessage(db *sql.DB, sessionID, text string) error {
	return inTx(db, func(tx *sql.Tx) error {
		_, err := insertMessage(tx, sessionID, "user", map[string]any{
			"time": map[string]int64{"created": time.Now().UnixMilli()}, "text": text,
		})
		return err
	})
}

// insertAssistantMessage writes one completed step: a message whose text is in
// session_part. A step that does not continue with tool calls ends the run,
// which OpenCode marks with an idle message.
func insertAssistantMessage(db *sql.DB, sessionID, text, finish string) error {
	return inTx(db, func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		id, err := insertMessage(tx, sessionID, "assistant", map[string]any{
			"time":     map[string]int64{"created": now, "streamed": now, "completed": now},
			"agent":    "build",
			"model":    modelRef{ProviderID: "fake", ID: "model"},
			"content":  []any{},
			"snapshot": map[string]any{"start": "0000", "end": "0000", "files": []string{}},
			"finish":   finish,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO session_part (message_id, session_id, ordinal, type, time_created, time_updated, data)
			VALUES (?, ?, 0, 'text', ?, ?, ?)`,
			id, sessionID, now, now, encode(map[string]string{"type": "text", "text": text})); err != nil {
			return err
		}
		if finish == "tool-calls" {
			return nil
		}
		_, err = insertMessage(tx, sessionID, "idle", map[string]any{
			"time": map[string]int64{"created": now}, "outcome": "succeeded",
		})
		return err
	})
}

func insertMessage(tx *sql.Tx, sessionID, kind string, data any) (string, error) {
	id := "msg_" + randomHex()
	now := time.Now().UnixMilli()
	if _, err := tx.Exec(`
		INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data)
		SELECT ?1, ?2, ?3, COALESCE(MAX(seq), 0) + 1, ?4, ?4, ?5 FROM session_message WHERE session_id = ?2`,
		id, sessionID, kind, now, encode(data)); err != nil {
		return "", err
	}
	_, err := tx.Exec(`UPDATE session_v2 SET time_updated = ? WHERE id = ?`, now, sessionID)
	return id, err
}

func inTx(db *sql.DB, write func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("fake opencode: write message: %w", err)
	}
	defer tx.Rollback()
	if err := write(tx); err != nil {
		return fmt.Errorf("fake opencode: write message: %w", err)
	}
	return tx.Commit()
}

func encode(v any) string {
	blob, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain maps and structs are encoded
	}
	return string(blob)
}
