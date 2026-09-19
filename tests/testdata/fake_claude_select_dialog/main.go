// Command fake_claude_select_dialog is a scripted stand-in for the real
// `claude` binary, built and put on PATH by
// tests/select_dialog_answer_e2e.sh (bdd orcha-coppzb).
//
// WHY THIS EXISTS: that e2e harness needs a live tmux window showing Claude
// Code's unnumbered, arrow-selected startup chooser (the "Fable 5 now uses
// usage credits" dialog and its future siblings; bdd orcha-hb5rmn) so it can
// exercise the real GET/POST /api/director/sessions/{id}[/answer-prompt] path
// against real tmux key delivery. That specific dialog depends on account
// state and the installed Claude Code build and cannot be summoned on
// demand — see orcha-coppzb's Design section. This stand-in paints a
// structurally identical dialog (unnumbered ❯-cursor option rows + an "Enter
// to confirm" footer, the same shape internal/tuipending/detect.go's
// DetectClaudeSelectDialog requires) into a real tmux pane and answers real
// Up/Down/Enter keystrokes exactly the way a real terminal delivers them,
// so the harness still exercises genuine tmux key delivery, the detector,
// the HTTP API, and answer sequencing end-to-end — everything except
// Claude Code's own rendering.
//
// NON-VACUOUSNESS: this program deliberately does NOT just render a
// hardcoded "confirmed" screen once any input arrives. It distinguishes, at
// the byte level, real cursor-navigation input (the ESC-'['-'A'/'B'
// sequences a terminal delivers for the Up/Down key names — confirmed
// empirically against tmux 3.7c while building this harness) from literal
// typed text. If a regression ever routes select-dialog answers back through
// SendPrompt (literal keystrokes) instead of NavigationKeys/SendKey, this
// stand-in surfaces that as leftover text in the post-answer composer,
// exactly the bug class orcha-coppzb's composer-cleanliness assertion (AC6)
// exists to catch. A stand-in that always rendered a clean composer
// regardless of what it received would make that assertion vacuous.
//
// Lifecycle:
//  1. Print the Claude Code banner + idle composer (satisfies
//     agentruntime.Name.IsReady's claudeBannerMarker/claudeInputMarker gate).
//  2. Read one line of kickoff (delivered as literal keystrokes + a
//     separate Enter by tmux.Client.SendPromptVerified for short prompts —
//     arrives as a single newline-terminated read in the pty's default
//     canonical mode). Record it as a Claude JSONL user turn at the
//     deterministic path conversation.ClaudeJSONLKnownPath computes from
//     the real home directory, the working directory, and the --session-id
//     argument, so directorsess.Runtime.Spawn's kickoff-delivery
//     verification (WaitForClaudeSessionUserTurn) succeeds against this
//     stand-in exactly as it would against a real claude process.
//  3. Print the select-dialog frame (two option rows, one active, an "Enter
//     to confirm" footer).
//  4. Read one more line: the navigated answer. Parse it into
//     Up/Down move tokens plus any leftover literal bytes.
//  5. Print the idle composer frame again, with the composer showing the
//     leftover literal text (empty in the non-regressed case).
//  6. Block forever so the tmux window — and the frame just printed —
//     survive for the harness's post-answer and stale-prompt-id assertions.
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// clearHome resets the terminal screen and moves the cursor to the top-left,
// so each redraw fully replaces the previous frame in tmux's captured
// current-visible-pane content (matching how a real full-screen TUI redraws
// in place) rather than scrolling frames one after another.
const clearHome = "\x1b[2J\x1b[H"

// optionLabels are the two select-dialog option labels, reusing the exact
// labels from the parent card's committed real-world fixture
// (internal/tuipending/testdata/claude_v2.1.251_select_usage_credits_pane.txt)
// for continuity. Index 0 starts active; index 1 requires cursor movement to
// reach — see orcha-coppzb acceptance criterion 4.
var optionLabels = []string{
	"Switch to Sonnet 5 and continue",
	"Continue with Fable 5",
}

func main() {
	disableEcho()

	activeIdx := 0
	printIdleFrame("")
	kickoff := readLine(os.Stdin)
	recordKickoffTurn(kickoff)

	printDialogFrame(activeIdx)
	answer := readLine(os.Stdin)
	moves, leftover := parseAnswer(answer)
	activeIdx = clamp(activeIdx+moves, 0, len(optionLabels)-1)
	_ = activeIdx // selection outcome is asserted by the harness via the API, not by this stand-in

	printIdleFrame(leftover)

	// Keep the tmux window alive (and the frame just printed on screen) for
	// as long as the harness needs to capture it, including the stale
	// prompt_id assertion, which sends no further keystrokes at all.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// disableEcho turns off local echo on the controlling terminal so navigation
// keystrokes (raw ESC sequences) and any leftover literal text are never
// reflected back into the tmux pane by the tty driver itself — mirroring a
// real full-screen TUI, which always manages its own rendering. Best-effort:
// if `stty` is unavailable the frames below still render correctly, just
// with keystrokes potentially echoed underneath them.
func disableEcho() {
	cmd := exec.Command("stty", "-echo")
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}

func printIdleFrame(composerText string) {
	fmt.Print(clearHome)
	fmt.Print("     ▐▛███▛█   Claude Code v0.0.0-fake\n")
	fmt.Print("    ▝▜██████▀  fake stand-in for orcha-coppzb\n")
	fmt.Print("\n\n")
	fmt.Printf("❯ %s\n", composerText)
}

func printDialogFrame(activeIdx int) {
	fmt.Print(clearHome)
	fmt.Print("     ▐▛███▛█   Claude Code v0.0.0-fake\n")
	fmt.Print("    ▝▜██████▀  fake stand-in for orcha-coppzb\n")
	fmt.Print("\n\n")
	fmt.Print(strings.Repeat("─", 40))
	fmt.Print("\n\n")
	fmt.Print("      A scripted select-dialog stand-in\n\n")
	for i, label := range optionLabels {
		if i == activeIdx {
			fmt.Printf("  ❯ %s\n", label)
		} else {
			fmt.Printf("    %s\n", label)
		}
	}
	fmt.Print("\n\n      Enter to confirm · Esc to cancel\n")
}

// readLine blocks for one newline-terminated read from r. tmux delivers a
// short SendPrompt (literal text + a separate Enter) and a select-dialog
// answer (N x Up/Down + Enter) each as a single such line, since the pty
// stays in the default canonical mode (ICANON+ICRNL) that this stand-in
// never disables: it only turns off ECHO. Returns "" at EOF.
func readLine(r io.Reader) string {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && line == "" {
		return ""
	}
	return line
}

// parseAnswer scans a raw answer line for the exact 3-byte ESC sequences a
// terminal delivers for the tmux "Up"/"Down" key names — 0x1b 0x5b 0x41 and
// 0x1b 0x5b 0x42 respectively, confirmed empirically against tmux 3.7c while
// building this harness (see the package doc comment) — and tallies net
// cursor movement (Down: +1, Up: -1). Any other byte, aside from the
// trailing CR/LF the terminal appends for the concluding Enter, is treated
// as literal typed text and returned as leftover: this is what happens if a
// regression sends a select-dialog answer via literal keystrokes (SendPrompt)
// instead of navigation (NavigationKeys/SendKey).
func parseAnswer(line string) (moves int, leftover string) {
	b := []byte(line)
	var lit []byte
	for i := 0; i < len(b); {
		if b[i] == 0x1b && i+2 < len(b) && b[i+1] == '[' && (b[i+2] == 'A' || b[i+2] == 'B') {
			if b[i+2] == 'A' {
				moves--
			} else {
				moves++
			}
			i += 3
			continue
		}
		if b[i] == '\r' || b[i] == '\n' {
			i++
			continue
		}
		lit = append(lit, b[i])
		i++
	}
	return moves, string(lit)
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// recordKickoffTurn writes kickoff as a Claude JSONL user turn at the
// deterministic path directorsess.Runtime.Spawn's kickoff-delivery
// verification expects: conversation.ClaudeJSONLKnownPath(home, cwd,
// sessionID), reimplemented here rather than imported so this stand-in stays
// a dependency-free throwaway binary (see testdata/fakecodeX's identical
// precedent). home is the real os.UserHomeDir() — the orcha daemon process
// that runs conversation.WaitForClaudeSessionUserTurn always reads the same
// real $HOME (there is no per-instance override, exactly as for a real
// `claude` process; see tests/director_long_prompt_delivery_e2e.sh's
// identical acceptance of this), so this stand-in must agree with it rather
// than write somewhere the daemon will never look. sessionID is parsed from
// the --session-id argv flag directorsess.Runtime.Spawn always passes. A
// missing or malformed kickoff (or a missing --session-id) is a fatal
// harness setup error, not a dialog-detection condition, so this exits
// loudly rather than limping on.
func recordKickoffTurn(kickoff string) {
	sessionID := argValue("--session-id")
	if sessionID == "" {
		fatal("fake_claude_select_dialog: --session-id not found in argv")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fatal("fake_claude_select_dialog: no home dir: " + err.Error())
	}
	cwd, err := os.Getwd()
	if err != nil {
		fatal("fake_claude_select_dialog: getwd: " + err.Error())
	}
	// conversation.ClaudeProjectDir resolves symlinks in cwd before sanitizing
	// (e.g. macOS's /tmp -> /private/tmp) — without mirroring that here, this
	// stand-in would write its transcript to a directory the production
	// verifier never looks in. Falls back to the raw cwd if it does not
	// resolve, exactly like the production helper.
	resolvedCwd := cwd
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		resolvedCwd = resolved
	}
	sanitized := sanitizeCwd(resolvedCwd)
	dir := filepath.Join(home, ".claude", "projects", sanitized)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fatal("fake_claude_select_dialog: mkdir " + dir + ": " + err.Error())
	}
	path := filepath.Join(dir, sessionID+".jsonl")

	text := strings.TrimRight(kickoff, "\r\n")
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	line := fmt.Sprintf(
		`{"type":"user","cwd":%s,"timestamp":%s,"message":{"role":"user","content":[{"type":"text","text":%s}]}}`+"\n",
		jsonString(cwd), jsonString(now), jsonString(text),
	)
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		fatal("fake_claude_select_dialog: write " + path + ": " + err.Error())
	}
}

// sanitizeCwd mirrors conversation.sanitizeCwdForClaude exactly (non
// alphanumeric ASCII -> '-') so this stand-in's JSONL lands where the
// production verifier looks for it.
func sanitizeCwd(cwd string) string {
	out := make([]byte, len(cwd))
	for i := 0; i < len(cwd); i++ {
		c := cwd[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			out[i] = c
		} else {
			out[i] = '-'
		}
	}
	return string(out)
}

// argValue returns the value following flag in os.Args, or "".
func argValue(flag string) string {
	for i, a := range os.Args {
		if a == flag && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

// jsonString minimally escapes s as a JSON string literal (quotes,
// backslashes, and control characters) without pulling in encoding/json for
// a single-field, single-line use.
func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
