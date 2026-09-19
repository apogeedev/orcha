// Command fakeopencode is a hermetic stand-in for the `opencode` CLI, built
// by the smoke suite as a binary literally named `opencode` and placed ahead
// of any real install on the agent's PATH.
//
// Why a compiled binary rather than a shell script (the smoke_write_fake_claude
// pattern): OpenCode readiness requires agentruntime.IsLive to hold, and for
// this runtime that means tmux's #{pane_current_command} must be `opencode` or
// `opencode-*`. tmux reports the interpreter of a script (`bash`), and
// waitUntilReady treats a live pane whose foreground command does not match as
// "bootstrap failed before ready". Copying a system binary to an `opencode-*`
// name is not an option either — macOS SIGKILLs a copy of a signed system
// binary. A real binary built from this package is the only shape that
// satisfies the launch contract on both platforms.
//
// What it reproduces from OpenCode 1.18.23:
//
//   - the launch argv agentruntime.LaunchArgs emits:
//     `opencode run --interactive --auto [--model M] [--variant V] --title T -- <kickoff>`,
//     validated strictly so launch-contract drift fails the smoke instead of
//     silently degrading;
//   - `opencode db path`, the probe conversation.ResolveOpencodeDBPath falls
//     back to when ORCHA_OPENCODE_DB_PATH is not set;
//   - the SQLite schema internal/conversation/opencode_sqlite.go reads: a
//     session titled with the correlation ID, plus message/part rows;
//   - the TUI permission dialog internal/tuipending.DetectOpencode parses, with
//     working arrow-key navigation and Enter confirmation.
//
// Behaviour is selected with ORCHA_FAKE_OPENCODE_MODE:
//
//	ready       write the kickoff user turn to the database, paint the pane,
//	            then idle. The runtime becomes ready and stays alive.
//	permission  as ready, then present three sequential permission dialogs and
//	            record which option each one was answered with.
//	pane-only   paint the kickoff into the pane but write NO database user
//	            turn. This is the regression shape the smoke's negative check
//	            asserts on: pane-visible delivery alone must never be accepted
//	            as readiness.
//	premature-stop  on the first invocation (no --session on argv, i.e. a
//	            fresh --title launch): write the kickoff user turn, then a
//	            step-finish part with reason "stop", pause briefly (standing in
//	            for a real working turn — long enough for the window to be
//	            discoverable and the kickoff verifiable), then exit 0 without
//	            idling — the tmux window disappears with the card untouched,
//	            exactly the shape orcha's continuation logic must recover
//	            from. On a later invocation launched with --session <id> (the
//	            continuation orcha is expected to issue), append to that same
//	            session instead of creating a new one, then behave like
//	            `ready`: write the kickoff as a user turn, optionally the
//	            marker assistant turn, and idle.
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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// version is the OpenCode release whose launch argv and TUI fixtures this fake
// reproduces. Recorded in the session row the way opencode records its own.
const version = "1.18.23"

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
		// waitUntilReady's opencodeStartupFailure scans for an "error:" prefix,
		// so a contract violation surfaces as a fast bootstrap failure rather
		// than a ready-timeout.
		fmt.Printf("error: %v\r\n", err)
		os.Exit(2)
	}
}

func run(argv []string) error {
	if len(argv) == 2 && argv[0] == "db" && argv[1] == "path" {
		fmt.Println(dbPath())
		return nil
	}

	args, err := parseRunArgs(argv)
	if err != nil {
		return err
	}
	if err := recordArgv(argv); err != nil {
		return err
	}

	mode := os.Getenv("ORCHA_FAKE_OPENCODE_MODE")
	if mode == "" {
		mode = "ready"
	}

	// Suppress echo for the whole session: the daemon nudges idle panes, and an
	// echoed nudge would register as pane activity and defeat stuck detection.
	// Raw mode additionally delivers arrow keys byte-by-byte without waiting
	// for a newline, which the permission dialog needs.
	sttyRaw()

	label := args.title
	if label == "" {
		label = args.sessionID
	}
	fmt.Printf("OpenCode %s\r\n", version)
	fmt.Printf("model %s  session %s\r\n", args.model, label)
	fmt.Print("\r\n")
	// The kickoff is painted verbatim so a caller can assert what reached the
	// pane independently of what reached the database — the two must not be
	// confused for one another, which is the whole point of the negative check.
	for _, line := range strings.Split(args.kickoff, "\n") {
		fmt.Printf("%s\r\n", line)
	}
	fmt.Print("\r\n")

	switch mode {
	case "pane-only":
		// Deliberately no database write: the kickoff exists only as pane text.
		fmt.Print("(fake opencode: pane-only mode, no database turn recorded)\r\n")
		idle()
		return nil
	case "ready", "permission", "premature-stop":
	default:
		return fmt.Errorf("fake opencode: unknown ORCHA_FAKE_OPENCODE_MODE %q", mode)
	}

	db, sessionID, err := openOrResumeSession(args)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := appendTurn(db, sessionID, "user", args.kickoff); err != nil {
		return err
	}

	if mode == "premature-stop" && args.sessionID == "" {
		// The first invocation of this scenario: a normal completion that
		// describes a next action without ever issuing its tool call. Record
		// the step-finish part orcha's continuation logic keys on, then exit
		// rather than idling — no marker, no permission dialog, no further
		// pane output. The tmux window disappears with the card still
		// incomplete.
		if err := appendStepFinish(db, sessionID, "stop"); err != nil {
			return err
		}
		fmt.Print("(fake opencode: premature-stop mode, ending turn before the card is complete)\r\n")
		// A brief pause before exiting, not an immediate return: in the real
		// premature-stop shape the process is alive (and its window
		// discoverable, its kickoff turn verifiable) for a real working turn
		// before it stops. Exiting with zero delay races the dispatcher's own
		// bootstrap — the tmux window can disappear before the daemon has
		// even looked it up, which fails bootstrap as "window not found"
		// rather than exercising the reconciliation path this scenario
		// exists to cover. This sleep only stands in for that turn's
		// duration; it is not a timing dependency the assertions rely on.
		time.Sleep(3 * time.Second)
		return nil
	}

	if marker := os.Getenv("ORCHA_FAKE_OPENCODE_MARKER"); marker != "" {
		// Gives the conversation ingester an assistant part to drain, so a
		// caller can assert the transcript reached the history database.
		if err := appendTurn(db, sessionID, "assistant", marker); err != nil {
			return err
		}
	}

	if mode == "permission" {
		if err := presentPermissionDialogs(db, sessionID); err != nil {
			return err
		}
	}

	idle()
	return nil
}

// runArgs is the parsed form of the launch argv.
type runArgs struct {
	model     string
	variant   string
	title     string
	sessionID string
	kickoff   string
}

// parseRunArgs enforces the exact argv shape agentruntime.LaunchArgs emits for
// OpenCode, positionally rather than with a permissive flag parser. Anything
// else — a reordered flag, a missing separator, an unknown flag, a second
// positional — is a launch-contract change that must fail loudly here rather
// than be silently absorbed.
func parseRunArgs(argv []string) (runArgs, error) {
	var args runArgs
	if len(argv) < 1 || argv[0] != "run" {
		return args, fmt.Errorf("fake opencode: expected `run` as the first argument, got %q", strings.Join(argv, " "))
	}
	rest := argv[1:]

	// expect consumes one literal token; value consumes the flag plus its
	// argument. Both fail rather than skip, which is what makes a reordered or
	// renamed flag a hard error.
	expect := func(token string) error {
		if len(rest) == 0 || rest[0] != token {
			return fmt.Errorf("fake opencode: expected %s, got %q", token, strings.Join(rest, " "))
		}
		rest = rest[1:]
		return nil
	}
	value := func(flag string) (string, error) {
		if err := expect(flag); err != nil {
			return "", err
		}
		if len(rest) == 0 {
			return "", fmt.Errorf("fake opencode: %s is missing its value", flag)
		}
		v := rest[0]
		rest = rest[1:]
		return v, nil
	}

	// --session is emitted instead of --title when this run continues an
	// existing session (agentruntime.LaunchOptions.OpencodeSessionID); the two
	// are mutually exclusive, matching the real launch contract.
	if len(rest) > 0 && rest[0] == "--session" {
		v, err := value("--session")
		if err != nil {
			return args, err
		}
		if strings.TrimSpace(v) == "" {
			return args, errors.New("fake opencode: --session must not be empty")
		}
		args.sessionID = v
	}
	if err := expect("--interactive"); err != nil {
		return args, err
	}
	if err := expect("--auto"); err != nil {
		return args, err
	}
	// --model and --variant are emitted only when the agent config sets them,
	// so both are optional — but only in this position and this order.
	if len(rest) > 0 && rest[0] == "--model" {
		v, err := value("--model")
		if err != nil {
			return args, err
		}
		args.model = v
	}
	if len(rest) > 0 && rest[0] == "--variant" {
		v, err := value("--variant")
		if err != nil {
			return args, err
		}
		args.variant = v
	}
	if args.sessionID == "" {
		title, err := value("--title")
		if err != nil {
			return args, err
		}
		if strings.TrimSpace(title) == "" {
			return args, errors.New("fake opencode: --title (the correlation ID) must not be empty")
		}
		args.title = title
	}

	if err := expect("--"); err != nil {
		return args, err
	}
	if len(rest) != 1 {
		return args, fmt.Errorf("fake opencode: expected exactly one kickoff argument after --, got %d", len(rest))
	}
	args.kickoff = rest[0]
	if strings.TrimSpace(args.kickoff) == "" {
		return args, errors.New("fake opencode: the kickoff prompt must not be empty")
	}
	return args, nil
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

// recordArgv archives the accepted launch argv so a caller can assert the exact
// flags orcha passed, which tmux pane capture would wrap and truncate.
func recordArgv(argv []string) error {
	path := stateFile("argv.json")
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("fake opencode: create state dir: %w", err)
	}
	blob, err := json.Marshal(argv)
	if err != nil {
		return fmt.Errorf("fake opencode: encode argv: %w", err)
	}
	if err := os.WriteFile(path, append(blob, '\n'), 0o644); err != nil {
		return fmt.Errorf("fake opencode: record argv: %w", err)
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

// openSession creates the database if needed and inserts the session row the
// capture sentinel binds to: title is the correlation ID, directory is the
// launch cwd, and time_created is sampled now — after the daemon's pre-spawn
// baseline, which discovery requires.
func openSession(args runArgs) (*sql.DB, string, error) {
	path := dbPath()
	if path == "" {
		return nil, "", errors.New("fake opencode: no database path (set ORCHA_OPENCODE_DB_PATH)")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, "", fmt.Errorf("fake opencode: create database dir: %w", err)
	}
	// busy_timeout absorbs the overlap with the daemon's read-only readers and
	// with a second fake writing to the same shared database.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, "", fmt.Errorf("fake opencode: open database %q: %w", path, err)
	}
	if err := createSchema(db); err != nil {
		db.Close()
		return nil, "", err
	}

	cwd, err := os.Getwd()
	if err != nil {
		db.Close()
		return nil, "", fmt.Errorf("fake opencode: getwd: %w", err)
	}
	sessionID := "ses_" + randomHex()
	now := time.Now().UnixMilli()
	_, err = db.Exec(
		`INSERT INTO session (id, project_id, slug, directory, title, version, agent, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, "prj_smoke", "smoke", cwd, args.title, version, "build", now, now)
	if err != nil {
		db.Close()
		return nil, "", fmt.Errorf("fake opencode: insert session: %w", err)
	}
	return db, sessionID, nil
}

// openOrResumeSession opens the database for this invocation. When args
// carries --session (a continuation launch), it reuses that exact session ID
// rather than inserting a new session row — orcha's continuation reads the
// same session's rowid cursor forward, and a second row with the same ID
// would collide. Otherwise it creates a fresh session, exactly like a
// first-time --title launch.
func openOrResumeSession(args runArgs) (*sql.DB, string, error) {
	if args.sessionID == "" {
		return openSession(args)
	}
	path := dbPath()
	if path == "" {
		return nil, "", errors.New("fake opencode: no database path (set ORCHA_OPENCODE_DB_PATH)")
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, "", fmt.Errorf("fake opencode: open database %q: %w", path, err)
	}
	if err := createSchema(db); err != nil {
		db.Close()
		return nil, "", err
	}
	return db, args.sessionID, nil
}

// createSchema creates the tables internal/conversation reads. It matches the
// column set of OpenCode 1.18.23 rather than the minimum orcha queries need, so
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
