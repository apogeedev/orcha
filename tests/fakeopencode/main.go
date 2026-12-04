// Command fakeopencode is a hermetic stand-in for the `opencode` CLI, built
// by the smoke suite as a binary literally named `opencode` and placed ahead
// of any real install on the agent's PATH.
//
// A compiled binary rather than a shell script, because it has to serve HTTP and
// write SQLite. Orcha runs it underneath its `_opencode-worker` pane command, as
// the real CLI is run.
//
// What it reproduces of the persistent worker contract
// (internal/agentruntime/opencode_worker.go, written against OpenCode 1.19.6):
//
//   - `opencode serve --hostname 127.0.0.1 --port 0 --no-mdns`: the bootstrap
//     server that announces its address and accepts an authenticated
//     POST /session, creating a session titled with the correlation ID;
//   - `opencode --hostname 127.0.0.1 --port P --no-mdns --auto --session ID
//     [--model M]`: the persistent TUI, which paints the auto-mode composer and
//     then accepts an authenticated POST /session/ID/prompt_async. A prompt
//     sent before the composer is painted is refused;
//   - `opencode db path`, the probe conversation.ResolveOpencodeDBPath falls
//     back to when ORCHA_OPENCODE_DB_PATH is not set;
//   - the SQLite schema internal/conversation/opencode_sqlite.go reads: the
//     session plus message/part rows;
//   - a TUI permission dialog internal/tuipending.DetectOpencode parses, with
//     working arrow-key navigation and Enter confirmation.
//
// Both argv shapes and both API requests are validated strictly, so contract
// drift fails the smoke instead of silently degrading.
//
// Behaviour is selected with ORCHA_FAKE_OPENCODE_MODE:
//
//	ready       on prompt_async, write the user turn to the database, paint
//	            it, then idle. The runtime becomes ready and stays alive.
//	permission  as ready, then present three sequential permission dialogs and
//	            record which option each one was answered with.
//	pane-only   paint the prompt into the pane but write NO database user
//	            turn. This is the regression shape the smoke's negative check
//	            asserts on: pane-visible delivery alone must never be accepted
//	            as readiness.
//	premature-stop  for the first prompt of a session: write the user turn,
//	            then a step-finish part with reason "stop", pause briefly
//	            (standing in for a real working turn — long enough for the
//	            window to be discoverable and the kickoff verifiable), then
//	            exit 0 without idling — the tmux window disappears with the card
//	            untouched, exactly the shape orcha's continuation logic must
//	            recover from. For a later prompt to the same session (the
//	            continuation orcha is expected to issue), behave like `ready`.
//
// All database state goes to ORCHA_OPENCODE_DB_PATH, which the smoke points at
// a file inside its throwaway instance — the real ~/.local/share/opencode path
// is never touched.
package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// version is the OpenCode release whose launch argv and TUI fixtures this fake
// reproduces. Recorded in the session row the way opencode records its own.
const version = "1.19.6"

// permissionOptions is the dialog fixture, in the order OpenCode paints it.
// The labels must stay byte-identical to what tuipending.DetectOpencode
// matches; the keys are what the web API accepts in an answer request.
var permissionOptions = []struct{ key, label string }{
	{"once", "Allow once"},
	{"always", "Allow always"},
	{"reject", "Reject"},
}

// permissionDialogCount is how many dialogs `permission` mode presents. Three
// lets a caller exercise every option key — and therefore every arrow-key
// navigation distance — in a single run.
const permissionDialogCount = 3

func main() {
	if err := run(os.Args[1:]); err != nil {
		// In the TUI, waitUntilReady's opencodeStartupFailure scans the pane for
		// an "error:" prefix. The bootstrap server's stderr is quoted by the
		// worker in its own error.
		out := os.Stdout
		if len(os.Args) > 1 && os.Args[1] == "serve" {
			out = os.Stderr
		}
		fmt.Fprintf(out, "error: %v\r\n", err)
		os.Exit(2)
	}
}

func run(argv []string) error {
	if len(argv) == 2 && argv[0] == "db" && argv[1] == "path" {
		fmt.Println(dbPath())
		return nil
	}
	if err := appendRecord("invocations.jsonl", map[string]any{"pid": os.Getpid(), "argv": argv}); err != nil {
		return err
	}
	if os.Getenv("OPENCODE_SERVER_USERNAME") == "" || os.Getenv("OPENCODE_SERVER_PASSWORD") == "" {
		return errors.New("fake opencode: server credentials are not set")
	}
	if len(argv) > 0 && argv[0] == "serve" {
		return serve(argv)
	}
	return tui(argv)
}

// serve is the bootstrap server the worker starts to create a new session.
func serve(argv []string) error {
	want := []string{"serve", "--hostname", "127.0.0.1", "--port", "0", "--no-mdns"}
	if !slices.Equal(argv, want) {
		return fmt.Errorf("fake opencode: serve argv %q, want %q", argv, want)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /session", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Title string `json:"title"`
		}
		if !acceptRequest(w, r, &body) {
			return
		}
		if strings.TrimSpace(body.Title) == "" {
			http.Error(w, "title (the correlation ID) must not be empty", http.StatusBadRequest)
			return
		}
		id, err := createSession(body.Title)
		if err == nil {
			err = appendRecord("sessions.jsonl", map[string]any{"id": id, "title": body.Title})
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	})
	fmt.Printf("opencode server listening on http://%s\n", listener.Addr())
	return http.Serve(listener, mux)
}

// acceptRequest enforces what every API call from the worker must carry (Basic
// Auth with the generated password, the worktree as `directory`, a JSON body
// with no unknown fields) and decodes the body. It writes the error response
// itself when it returns false.
func acceptRequest(w http.ResponseWriter, r *http.Request, body any) bool {
	user, password, ok := r.BasicAuth()
	if !ok || user != os.Getenv("OPENCODE_SERVER_USERNAME") || password != os.Getenv("OPENCODE_SERVER_PASSWORD") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	cwd, err := os.Getwd()
	if err != nil || r.URL.Query().Get("directory") != cwd {
		http.Error(w, "directory does not match the launch directory", http.StatusBadRequest)
		return false
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || decoder.Decode(body) != nil {
		http.Error(w, "invalid JSON request", http.StatusBadRequest)
		return false
	}
	return true
}

// tuiArgs is the parsed form of the TUI argv.
type tuiArgs struct {
	port      string
	sessionID string
	model     string
}

// parseTUIArgs enforces the exact argv the worker emits, positionally rather
// than with a permissive flag parser.
func parseTUIArgs(argv []string) (tuiArgs, error) {
	var args tuiArgs
	bad := fmt.Errorf("fake opencode: unexpected TUI argv %q", argv)
	if len(argv) != 8 && len(argv) != 10 {
		return args, bad
	}
	args.port, args.sessionID = argv[3], argv[7]
	want := []string{"--hostname", "127.0.0.1", "--port", args.port, "--no-mdns", "--auto", "--session", args.sessionID}
	if len(argv) == 10 {
		args.model = argv[9]
		want = append(want, "--model", args.model)
	}
	if !slices.Equal(argv, want) || args.sessionID == "" || args.port == "" || args.port == "0" {
		return args, bad
	}
	return args, nil
}

type promptRequest struct {
	Model *struct {
		ProviderID string `json:"providerID"`
		ModelID    string `json:"modelID"`
	} `json:"model,omitempty"`
	Variant string `json:"variant,omitempty"`
	Parts   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"parts"`
}

// tui is the persistent terminal UI: it paints the composer, waits for the
// kickoff on prompt_async and then behaves according to the mode.
func tui(argv []string) error {
	args, err := parseTUIArgs(argv)
	if err != nil {
		return err
	}
	mode := os.Getenv("ORCHA_FAKE_OPENCODE_MODE")
	if mode == "" {
		mode = "ready"
	}
	switch mode {
	case "ready", "permission", "pane-only", "premature-stop":
	default:
		return fmt.Errorf("fake opencode: unknown ORCHA_FAKE_OPENCODE_MODE %q", mode)
	}

	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	var priorTurns int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM message WHERE session_id = s.id)
		FROM session s WHERE s.id = ?`, args.sessionID).Scan(&priorTurns); err != nil {
		return fmt.Errorf("fake opencode: open session %q: %w", args.sessionID, err)
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:"+args.port)
	if err != nil {
		return err
	}
	var composer atomic.Bool
	prompts := make(chan string, 1)
	var accepted atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("POST /session/{id}/prompt_async", func(w http.ResponseWriter, r *http.Request) {
		var body promptRequest
		if !acceptRequest(w, r, &body) {
			return
		}
		switch {
		case r.PathValue("id") != args.sessionID:
			http.Error(w, "unknown session", http.StatusNotFound)
		case !composer.Load():
			http.Error(w, "prompt sent before the composer was ready", http.StatusConflict)
		case len(body.Parts) != 1 || body.Parts[0].Type != "text" || strings.TrimSpace(body.Parts[0].Text) == "":
			http.Error(w, "want exactly one non-empty text part", http.StatusBadRequest)
		case !accepted.CompareAndSwap(false, true):
			http.Error(w, "kickoff submitted twice", http.StatusConflict)
		default:
			if err := appendRecord("prompts.jsonl", map[string]any{"session": args.sessionID, "body": body}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			prompts <- body.Parts[0].Text
		}
	})
	served := make(chan error, 1)
	go func() { served <- http.Serve(listener, mux) }()

	// Suppress echo for the whole session: the daemon nudges idle panes, and an
	// echoed nudge would register as pane activity and defeat stuck detection.
	// Raw mode additionally delivers arrow keys byte-by-byte without waiting
	// for a newline, which the permission dialog needs.
	sttyRaw()

	fmt.Printf("OpenCode %s\r\n", version)
	fmt.Printf("model %s  session %s\r\n\r\n", args.model, args.sessionID)
	// The server listens before the composer is drawn, as the real TUI does, so
	// a worker that stops waiting for the composer is refused above. The flag is
	// set first: the worker may read the footer the instant it is painted.
	time.Sleep(500 * time.Millisecond)
	composer.Store(true)
	fmt.Print("Build auto · fake-model\r\n\r\n")

	var prompt string
	select {
	case prompt = <-prompts:
	case err := <-served:
		return err
	}
	// The prompt is painted verbatim so a caller can assert what reached the
	// pane independently of what reached the database — the two must not be
	// confused for one another, which is the whole point of the negative check.
	for _, line := range strings.Split(prompt, "\n") {
		fmt.Printf("%s\r\n", line)
	}
	fmt.Print("\r\n")

	if mode == "pane-only" {
		// Deliberately no database write: the prompt exists only as pane text.
		fmt.Print("(fake opencode: pane-only mode, no database turn recorded)\r\n")
		idle()
	}
	if err := appendTurn(db, args.sessionID, "user", prompt); err != nil {
		return err
	}

	if mode == "premature-stop" && priorTurns == 0 {
		// A normal completion that describes a next action without ever issuing
		// its tool call. Record the step-finish part orcha's continuation logic
		// keys on, then exit rather than idling.
		if err := appendStepFinish(db, args.sessionID, "stop"); err != nil {
			return err
		}
		fmt.Print("(fake opencode: premature-stop mode, ending turn before the card is complete)\r\n")
		// Stands in for the turn's duration: exiting at once would race the
		// dispatcher's own bootstrap, which is not the path under test.
		time.Sleep(3 * time.Second)
		return nil
	}

	if marker := os.Getenv("ORCHA_FAKE_OPENCODE_MARKER"); marker != "" {
		// Gives the conversation ingester an assistant part to drain, so a
		// caller can assert the transcript reached the history database.
		if err := appendTurn(db, args.sessionID, "assistant", marker); err != nil {
			return err
		}
	}
	if mode == "permission" {
		if err := presentPermissionDialogs(db, args.sessionID); err != nil {
			return err
		}
	}
	idle()
	return nil
}

// stateFile returns a path inside ORCHA_FAKE_OPENCODE_STATE_DIR namespaced by
// the launch directory, so concurrent agents in different worktrees never
// overwrite each other's records. Returns "" when no state dir is configured.
func stateFile(suffix string) string {
	dir := os.Getenv("ORCHA_FAKE_OPENCODE_STATE_DIR")
	if dir == "" {
		return ""
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, filepath.Base(cwd)+"."+suffix)
}

// appendRecord appends one JSON line to a state file, so a caller can assert the
// exact argv and API payloads orcha sent, across every process of a launch and
// its continuations.
func appendRecord(suffix string, record any) error {
	path := stateFile(suffix)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("fake opencode: create state dir: %w", err)
	}
	blob, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("fake opencode: encode record: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("fake opencode: open record: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(blob, '\n')); err != nil {
		return fmt.Errorf("fake opencode: write record: %w", err)
	}
	return nil
}

// dbPath mirrors OpenCode's own resolution order closely enough for the probe
// in conversation.ResolveOpencodeDBPath: the orcha override wins, then XDG.
func dbPath() string {
	if p := os.Getenv("ORCHA_OPENCODE_DB_PATH"); p != "" {
		return p
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode", "opencode.db")
	}
	return filepath.Join(os.Getenv("HOME"), ".local", "share", "opencode", "opencode.db")
}

// openDB opens the database, creating it and its schema if needed.
func openDB() (*sql.DB, error) {
	path := dbPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("fake opencode: create database dir: %w", err)
	}
	// busy_timeout absorbs the overlap with the daemon's read-only readers and
	// with a second fake writing to the same shared database.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("fake opencode: open database %q: %w", path, err)
	}
	if err := createSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// createSession inserts the session row the capture sentinel binds to: title is
// the correlation ID, directory is the launch cwd, and time_created is sampled
// now — after the daemon's pre-spawn baseline, which discovery requires.
func createSession(title string) (string, error) {
	db, err := openDB()
	if err != nil {
		return "", err
	}
	defer db.Close()
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("fake opencode: getwd: %w", err)
	}
	sessionID := "ses_" + randomHex()
	now := time.Now().UnixMilli()
	if _, err := db.Exec(
		`INSERT INTO session (id, project_id, slug, directory, title, version, agent, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, "prj_smoke", "smoke", cwd, title, version, "build", now, now); err != nil {
		return "", fmt.Errorf("fake opencode: insert session: %w", err)
	}
	return sessionID, nil
}

// createSchema creates the tables internal/conversation reads. It matches the
// column set of OpenCode (recorded from 1.18.23) rather than the minimum orcha queries need, so
// a query that starts selecting another existing column keeps working here.
func createSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS session (
			id TEXT PRIMARY KEY,
			project_id TEXT NOT NULL DEFAULT '',
			slug TEXT NOT NULL DEFAULT '',
			directory TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			version TEXT NOT NULL DEFAULT '',
			agent TEXT NOT NULL DEFAULT '',
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL,
			data TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS part (
			id TEXT PRIMARY KEY,
			message_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL,
			data TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS todo (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			priority TEXT NOT NULL DEFAULT '',
			position INTEGER NOT NULL DEFAULT 0,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		);
	`)
	if err != nil {
		return fmt.Errorf("fake opencode: create schema: %w", err)
	}
	return nil
}

// appendTurn writes one message row and its single text part, the shape both
// the readiness verifier (scanOpencodeUserTurn) and the ingester (DrainOpencodeDB)
// expect: role lives in message.data, text lives in part.data.
func appendTurn(db *sql.DB, sessionID, role, text string) error {
	messageID := "msg_" + randomHex()
	partID := "prt_" + randomHex()
	now := time.Now().UnixMilli()

	messageData, err := json.Marshal(map[string]any{
		"id":        messageID,
		"sessionID": sessionID,
		"role":      role,
	})
	if err != nil {
		return fmt.Errorf("fake opencode: encode message: %w", err)
	}
	partData, err := json.Marshal(map[string]any{
		"id":        partID,
		"messageID": messageID,
		"sessionID": sessionID,
		"type":      "text",
		"text":      text,
	})
	if err != nil {
		return fmt.Errorf("fake opencode: encode part: %w", err)
	}

	if _, err := db.Exec(
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		messageID, sessionID, now, now, string(messageData)); err != nil {
		return fmt.Errorf("fake opencode: insert message: %w", err)
	}
	if _, err := db.Exec(
		`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?)`,
		partID, messageID, sessionID, now, now, string(partData)); err != nil {
		return fmt.Errorf("fake opencode: insert part: %w", err)
	}
	if _, err := db.Exec(`UPDATE session SET time_updated = ? WHERE id = ?`, now, sessionID); err != nil {
		return fmt.Errorf("fake opencode: touch session: %w", err)
	}
	return nil
}

// appendStepFinish writes one assistant message carrying a single step-finish
// part with the given reason, the shape opencodeStepFinishPartToEvents
// (internal/conversation/opencode_sqlite.go) reads into a turn_finish event.
// This is what orcha's continuation logic keys on: a "stop" reason on the
// newest turn_finish event for a card with no live window is the durable
// signal that the run ended without completing the card.
func appendStepFinish(db *sql.DB, sessionID, reason string) error {
	messageID := "msg_" + randomHex()
	partID := "prt_" + randomHex()
	now := time.Now().UnixMilli()

	messageData, err := json.Marshal(map[string]any{
		"id":        messageID,
		"sessionID": sessionID,
		"role":      "assistant",
	})
	if err != nil {
		return fmt.Errorf("fake opencode: encode step-finish message: %w", err)
	}
	partData, err := json.Marshal(map[string]any{
		"id":        partID,
		"messageID": messageID,
		"sessionID": sessionID,
		"type":      "step-finish",
		"reason":    reason,
	})
	if err != nil {
		return fmt.Errorf("fake opencode: encode step-finish part: %w", err)
	}

	if _, err := db.Exec(
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		messageID, sessionID, now, now, string(messageData)); err != nil {
		return fmt.Errorf("fake opencode: insert step-finish message: %w", err)
	}
	if _, err := db.Exec(
		`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?)`,
		partID, messageID, sessionID, now, now, string(partData)); err != nil {
		return fmt.Errorf("fake opencode: insert step-finish part: %w", err)
	}
	if _, err := db.Exec(`UPDATE session SET time_updated = ? WHERE id = ?`, now, sessionID); err != nil {
		return fmt.Errorf("fake opencode: touch session: %w", err)
	}
	return nil
}

// presentPermissionDialogs paints permissionDialogCount dialogs in sequence,
// waiting for each to be answered before painting the next. Each answer is
// appended to the state dir and recorded as an assistant turn, so a caller can
// assert which option the navigation actually landed on rather than only that
// some key was accepted.
func presentPermissionDialogs(db *sql.DB, sessionID string) error {
	for i := 1; i <= permissionDialogCount; i++ {
		key, err := awaitPermissionAnswer(i)
		if err != nil {
			return err
		}
		if err := recordAnswer(key); err != nil {
			return err
		}
		if err := appendTurn(db, sessionID, "assistant", "PERMISSION ANSWERED: "+key); err != nil {
			return err
		}
		// Clear the dialog before the next one so a caller polling for prompt
		// N+1 can never match the answered dialog's still-painted rows.
		fmt.Print("\x1b[2J\x1b[H")
		fmt.Printf("permission %d answered: %s\r\n", i, key)
		time.Sleep(500 * time.Millisecond)
	}
	return nil
}

// awaitPermissionAnswer paints one dialog and drives its cursor from stdin
// until Enter, returning the semantic key of the option that was selected.
// Arrow keys arrive as either the normal (ESC [ A/B) or application-cursor
// (ESC O A/B) form depending on how tmux encodes them, so both are accepted.
func awaitPermissionAnswer(index int) (string, error) {
	cursor := 0
	paint := func() {
		fmt.Print("\x1b[2J\x1b[H")
		// DetectOpencode reads the two non-empty lines above the option run as
		// the request's context and question, in that order.
		fmt.Printf("Bash(./scripts/fake-tool-%d.sh)\r\n", index)
		fmt.Printf("OpenCode wants to run a command (request %d of %d)\r\n", index, permissionDialogCount)
		for i, opt := range permissionOptions {
			prefix := "  "
			if i == cursor {
				prefix = "❯ "
			}
			fmt.Printf("%s%s\r\n", prefix, opt.label)
		}
	}
	paint()

	buf := make([]byte, 64)
	var pending []byte
	for {
		n, err := os.Stdin.Read(buf)
		if n == 0 {
			if err != nil {
				return "", fmt.Errorf("fake opencode: read permission input: %w", err)
			}
			continue
		}
		pending = append(pending, buf[:n]...)

		// Consume whole keystrokes only. An escape sequence split across two
		// reads is left in the buffer until its remaining bytes arrive.
		for len(pending) > 0 {
			if pending[0] == '\r' || pending[0] == '\n' {
				return permissionOptions[cursor].key, nil
			}
			if pending[0] != 0x1b {
				pending = pending[1:]
				continue
			}
			if len(pending) < 3 {
				break
			}
			if (pending[1] == '[' || pending[1] == 'O') && (pending[2] == 'A' || pending[2] == 'B') {
				if pending[2] == 'A' && cursor > 0 {
					cursor--
				}
				if pending[2] == 'B' && cursor < len(permissionOptions)-1 {
					cursor++
				}
				paint()
			}
			pending = pending[3:]
		}
	}
}

// recordAnswer appends one answered option key to the state dir, one per line
// in the order the dialogs were answered.
func recordAnswer(key string) error {
	path := stateFile("answers.txt")
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("fake opencode: record answer: %w", err)
	}
	defer f.Close()
	if _, err := fmt.Fprintln(f, key); err != nil {
		return fmt.Errorf("fake opencode: record answer: %w", err)
	}
	return nil
}

// sttyRaw puts the controlling terminal into raw mode with echo off. Failures
// are ignored: without a tty (a direct CLI invocation) there is nothing to
// configure, and the interactive paths are not reachable anyway.
func sttyRaw() {
	cmd := exec.Command("stty", "raw", "-echo")
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}

// idle keeps the process — and therefore the tmux window's `opencode`
// foreground command — alive without consuming input or producing output.
func idle() {
	for {
		time.Sleep(time.Hour)
	}
}

func randomHex() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
