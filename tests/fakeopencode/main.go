// Command fakeopencode is a hermetic stand-in for the `opencode` CLI, built
// by the smoke suite as a binary literally named `opencode` and placed ahead
// of any real install on the agent's PATH.
//
// It reproduces what orcha uses of OpenCode 2.x (recorded from 2.7.0). As in the
// real CLI, one binary has two roles that run as separate processes:
//
//   - `opencode serve --hostname 127.0.0.1 --port 0` is the server (server.go).
//     It prints its address and generated password, serves the authenticated
//     /api endpoints, runs the turn and is the only writer of the database
//     (database.go).
//   - `opencode --server URL --auto --session ID` is the TUI (tui.go), a client
//     that paints what the server recorded and sends back permission answers.
//
// `opencode debug paths db` reports the database path, as the probe in
// conversation.ResolveOpencodeDBPath expects.
//
// Any other argv, endpoint or request body is refused, including the ones
// OpenCode 1.x accepted, so contract drift fails the smoke instead of silently
// degrading. A refusal is also recorded in the state directory.
//
// Behaviour is selected with ORCHA_FAKE_OPENCODE_MODE:
//
//	ready       on the prompt, write the user turn to the database, answer it,
//	            then idle. The runtime becomes ready and stays alive.
//	permission  as ready, but present three sequential permission dialogs
//	            before the turn ends and record which option each one was
//	            answered with.
//	pane-only   accept the prompt and show it in the TUI, but write NO database
//	            user turn. This is the regression shape the smoke's negative
//	            check asserts on: pane-visible delivery alone must never be
//	            accepted as readiness.
//	premature-stop  for the first prompt of a session: write the user turn and
//	            an assistant message with finish "stop", pause briefly (standing
//	            in for a real working turn: long enough for the window to be
//	            discoverable and the kickoff verifiable), then have the TUI
//	            exit. The tmux window disappears with the card untouched, exactly
//	            the shape orcha's continuation logic must recover from. For a
//	            later prompt to the same session (the continuation orcha is
//	            expected to issue), behave like `ready`.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// version is the OpenCode release whose contract and dialogs this fake
// reproduces. Recorded in the session row the way OpenCode records its own.
const version = "2.7.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		// The dispatcher's opencodeStartupFailure scans the pane for an "error:"
		// prefix. The worker quotes the server's stderr in its own error.
		fmt.Fprintf(os.Stderr, "error: %v\r\n", err)
		os.Exit(2)
	}
}

func run(argv []string) error {
	if slices.Equal(argv, []string{"debug", "paths", "db"}) {
		appendRecord("probes.jsonl", map[string]any{"argv": argv})
		fmt.Println(dbPath())
		return nil
	}
	if slices.Equal(argv, []string{"serve", "--hostname", "127.0.0.1", "--port", "0"}) {
		return serve(argv)
	}
	if len(argv) == 5 && slices.Equal(argv, []string{"--server", argv[1], "--auto", "--session", argv[4]}) &&
		strings.HasPrefix(argv[1], "http://127.0.0.1:") && argv[4] != "" {
		return tui(argv, argv[1], argv[4])
	}
	return refuseLaunch("unexpected argv %q", argv)
}

// refuseLaunch records a launch that breaks the contract and returns its error.
func refuseLaunch(format string, args ...any) error {
	err := fmt.Errorf("fake opencode: "+format, args...)
	appendRecord("rejected.jsonl", map[string]any{"argv": os.Args[1:], "error": err.Error()})
	return err
}

// appendRecord appends one JSON line to a state file, so a caller can assert the
// exact argv and API payloads orcha sent, across every process of a launch and
// its continuations. Files are namespaced by the launch directory, so concurrent
// agents in different worktrees never mix their records.
//
// A record that cannot be written ends the process: an assertion on missing
// records must not be mistaken for a contract failure.
func appendRecord(suffix string, record any) {
	dir := os.Getenv("ORCHA_FAKE_OPENCODE_STATE_DIR")
	if dir == "" {
		return
	}
	err := func() error {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		blob, err := json.Marshal(record)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(dir, filepath.Base(cwd)+"."+suffix), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(blob, '\n'))
		return err
	}()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: fake opencode: write %s: %v\r\n", suffix, err)
		os.Exit(3)
	}
}

func randomHex() string {
	var b [12]byte
	rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}
