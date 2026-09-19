// fakecodeX is a stub used by TestCodexDirectorBootSmoke_FakeCodex to exercise
// the codex director spawn plumbing without real API credentials or bdd access.
//
// spawnCodex (in runtime.go) builds the kickoff as:
//
//	<director-system-prompt> + "\n\n---\n\n" + <user-kickoff>
//
// and passes it as the last positional argument to the codex binary. fakecodeX
// splits on the "\n\n---\n\n" separator to isolate the user-kickoff portion,
// then finds the first line starting with "bdd create" and writes it to the
// file named by ORCHA_SMOKE_MARKER_FILE. Writing the command (rather than
// running it) proves the kickoff was delivered and parsed correctly without
// touching the real bdd tracker. After writing the marker, fakecodeX sleeps so
// the tmux window stays alive long enough for the test to observe the file.
//
// The binary must be named "codex" so agentruntime.Name.IsReady (command-name
// match) recognises it as ready. directorsess.isDirectorRuntimeReady is
// stricter still: it also requires the boxed "OpenAI Codex (vX.Y.Z)" banner to
// be visible in the pane (not just the process name — codex's foreground
// command also matches "codex" while it is blocked on its one-time
// per-directory trust dialog), so this stub prints a banner line on startup
// to mimic it.
package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const kickoffSeparator = "\n\n---\n\n"

func main() {
	fmt.Println("│ >_ OpenAI Codex (v0.0.0-fake)                 │")
	writeMarker()
	// Sleep until the integration test kills the tmux window (up to 10 minutes).
	time.Sleep(10 * time.Minute)
}

// writeMarker finds the "bdd create" line in the user-kickoff section of argv
// and writes it to the marker file (ORCHA_SMOKE_MARKER_FILE). The marker file
// is polled by the test to assert AC2 plumbing without real bdd invocation.
func writeMarker() {
	markerFile := os.Getenv("ORCHA_SMOKE_MARKER_FILE")
	if markerFile == "" {
		return
	}
	for _, arg := range os.Args[1:] {
		// The codex kickoff format is: <system-prompt><sep><user-kickoff>.
		// Only search the user-kickoff section to avoid false matches on the
		// many "bdd create" examples in the director system prompt.
		parts := strings.SplitN(arg, kickoffSeparator, 2)
		if len(parts) < 2 {
			continue
		}
		userKickoff := parts[1]
		for _, line := range strings.Split(userKickoff, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "bdd create") {
				_ = os.WriteFile(markerFile, []byte(trimmed+"\n"), 0644)
				return
			}
		}
	}
}
