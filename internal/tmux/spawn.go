package tmux

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/projecthook"
)

// The OpenCode supervisor owns the pane and its native TUI subprocess.
const opencodeWorkerPaneOption = "@orcha_opencode_worker"

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ErrWindowExists is returned when SpawnAgent is asked to create a window that
// already exists in the target session. The caller decides whether to reuse
// the window or pick a different short description.
var ErrWindowExists = errors.New("tmux: window already exists")

// ErrInvalidEnvKey is returned when an env key does not match the identifier
// pattern ^[A-Za-z_][A-Za-z0-9_]*$.
var ErrInvalidEnvKey = errors.New("tmux: env key is not a valid identifier")

// ErrEnvValueNewline is returned when an env value contains a newline character.
var ErrEnvValueNewline = errors.New("tmux: env value must not contain newlines")

// maxWindowNameLen caps the final window name length. tmux itself has no hard
// limit, but long names make status lines unreadable and targeting awkward.
const maxWindowNameLen = 80

// SpawnAgent opens a new tmux window running the selected runtime inside cwd and returns
// the resolved window name.
//
// The window name follows the canonical format '[<role>] <cardID> <shortDesc>'.
// shortDesc is sanitized and truncated so the whole name fits within tmux's
// practical limits; role and cardID are taken verbatim after light validation.
//
// If a window with the resolved name already exists in the session, the
// function returns ErrWindowExists without creating anything.
func (c *Client) SpawnAgent(ctx context.Context, session string, runtimeName agentruntime.Name, kickoffPrompt, role, cardID, bdTitle, bdDescription, shortDesc, cwd string, claudePermMode agentruntime.ClaudePermissionMode, codexPermMode agentruntime.CodexPermissionMode, launchOpts ...agentruntime.LaunchOptions) (string, error) {
	if err := validateName(session); err != nil {
		return "", err
	}
	runtimeName, err := agentruntime.Parse(runtimeName.Command())
	if err != nil {
		return "", fmt.Errorf("tmux: runtime: %w", err)
	}
	if err := validateWindowField("role", role); err != nil {
		return "", err
	}
	if err := validateWindowField("card id", cardID); err != nil {
		return "", err
	}
	if strings.TrimSpace(cwd) == "" {
		return "", errors.New("tmux: cwd is required")
	}

	name := buildWindowName(role, cardID, shortDesc)

	windows, err := c.ListWindows(ctx, session)
	if err != nil {
		return "", err
	}
	for _, w := range windows {
		if w.Name == name {
			// Return the existing window's stable ID so callers can target it
			// without relying on name-based pattern matching.
			return w.ID, fmt.Errorf("%w: %s", ErrWindowExists, name)
		}
	}

	launchOpt := agentruntime.LaunchOptions{ClaudePermMode: claudePermMode, CodexPermMode: codexPermMode}
	if len(launchOpts) > 0 {
		launchOpt = launchOpts[0]
	}
	env := launchOpt.Env
	args := runtimeName.LaunchArgs(kickoffPrompt, launchOpt)
	// Set only when the question hook is on; see below.
	claudeSessionID := ""
	if runtimeName == agentruntime.Claude && c.questionHookBinary != "" {
		// Workers run in worktrees, which the project's .claude/settings.json
		// hooks do not reach, so the hook travels with the launch command.
		args = append(args, "--settings", projecthook.QuestionHookSettings(shellQuote(c.questionHookBinary)))
		env = maps.Clone(env)
		if env == nil {
			env = map[string]string{}
		}
		env["ORCHA_WEB_ADDR"] = c.questionHookAddr
		// The hook is matched to its worker by transcript path, and Claude can
		// ask before writing anything transcript discovery could find. Choosing
		// the session ID here lets the capture name the exact path before the
		// kickoff prompt is sent.
		claudeSessionID = uuid.NewString()
		args = append(args, "--session-id", claudeSessionID)
	}
	envFlags, err := buildEnvFlags(env)
	if err != nil {
		return "", err
	}
	if runtimeName == agentruntime.Opencode {
		executable, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("tmux: locate orcha executable for OpenCode: %w", err)
		}
		workerArgs := []string{executable, args[0]}
		if tmuxBinary, err := exec.LookPath("tmux"); err == nil {
			workerArgs = append(workerArgs, "--tmux", tmuxBinary)
		}
		args = append(workerArgs, args[1:]...)
	}
	command := shellJoin(args)
	if runtimeName == agentruntime.Opencode {
		command = "exec " + command
	}
	// -P -F '#{window_id}' makes new-window print the permanent @N ID of the
	// created window. We use this ID for all subsequent targeting so that tmux
	// never pattern-matches the window name (which can contain glob chars like
	// '[' and ']') and so that auto-rename cannot lose the window handle.
	//
	// Target an explicit free index ("=session:N") rather than session-only
	// ("=session"). With a session-only target tmux inserts relative to the
	// session's current window: when the daemon runs inside the same session
	// at the active window 0, tmux tries to insert at index 0 and fails with
	// "index 0 in use" instead of scanning forward. Computing the next free
	// index from ListWindows above and passing it explicitly avoids that.
	target := sessionTarget(session) + ":" + strconv.Itoa(nextFreeWindowIndex(windows))
	// -e flags must precede -P/-F per the tmux man page: option flags must
	// come before the shell-command argument that ends the new-window argv.
	newWindowArgs := append([]string{"-d", "-t", target, "-n", name, "-c", cwd}, envFlags...)
	newWindowArgs = append(newWindowArgs, "-P", "-F", "#{window_id}", command)
	// captureBaseline must be sampled BEFORE new-window for both the Claude
	// and Codex JSONL ingesters: the freshly-launched runtime can write its
	// transcript file before RegisterCapture returns, and discovery rejects
	// any file whose mtime predates the baseline. Sampling baseline after
	// c.run leaves a slow-host gap that loses legitimate matches (Codex
	// rejects via mtime.Before(baseline); Claude rejects when mtime+1s tol
	// still trails capture.StartedAt). See orcha-62ou (Codex round 1) and
	// orcha-wv42 (Claude round 1) reviews.
	captureBaseline := time.Now()
	// The OpenCode DB path depends on the agent's effective launch environment
	// (XDG overrides are per-agent), so it is resolved here, pre-spawn, and
	// carried into the capture sentinel rather than rediscovered from the
	// daemon's home on ingest ticks.
	opencodeDB := ""
	if runtimeName == agentruntime.Opencode {
		opencodeDB = conversation.ResolveOpencodeDBPath(ctx, launchOpt.Env, cwd)
	}
	out, err := c.run(ctx, append([]string{"new-window"}, newWindowArgs...)...)
	if err != nil {
		return "", fmt.Errorf("new-window %q in %q: %w", name, session, err)
	}
	windowID := strings.TrimSpace(string(out))
	if windowID == "" {
		return name, nil // should not happen; fall back to name
	}
	// Bind the card ID to the window explicitly via a tmux window option
	// rather than relying solely on window-name text: a window name can
	// contain another card's ID as a substring (e.g. a review window whose
	// title embeds the implementation card it reviews), which would
	// otherwise let that window be mistaken for the other card's.
	if _, err := c.run(ctx, "set-option", "-t", windowID, "-w", cardIDWindowOption, cardID); err != nil {
		return "", fmt.Errorf("tag window %s with card id %q: %w", windowID, cardID, err)
	}
	if runtimeName == agentruntime.Opencode {
		if _, err := c.run(ctx, "set-option", "-t", windowID, "-p", opencodeWorkerPaneOption, "1"); err != nil {
			return "", fmt.Errorf("mark OpenCode worker pane %s: %w", windowID, err)
		}
	}
	c.registerConversationCapture(ctx, session, windowID, runtimeName, cardID, bdTitle, bdDescription, cwd, captureBaseline, claudeSessionID, launchOpt, opencodeDB)
	return windowID, nil
}

// NewWindow opens a new detached tmux window named windowName running the given
// args (args[0] is the executable) in cwd. env sets additional environment
// variables on the window (KEY=VALUE pairs via -e flags); nil or empty map
// preserves today's behavior. Returns the stable @N window ID assigned by
// tmux, or windowName if the ID cannot be parsed.
func (c *Client) NewWindow(ctx context.Context, session, windowName, cwd string, args []string, env map[string]string) (string, error) {
	if err := validateName(session); err != nil {
		return "", err
	}
	if strings.TrimSpace(windowName) == "" {
		return "", errors.New("tmux: window name is required")
	}
	if strings.TrimSpace(cwd) == "" {
		return "", errors.New("tmux: cwd is required")
	}

	windows, err := c.ListWindows(ctx, session)
	if err != nil {
		return "", err
	}
	envFlags, err := buildEnvFlags(env)
	if err != nil {
		return "", err
	}
	target := sessionTarget(session) + ":" + strconv.Itoa(nextFreeWindowIndex(windows))
	command := shellJoin(args)
	// -e flags must precede -P/-F per the tmux man page.
	newWindowArgs := append([]string{"-d", "-t", target, "-n", windowName, "-c", cwd}, envFlags...)
	newWindowArgs = append(newWindowArgs, "-P", "-F", "#{window_id}", command)
	out, err := c.run(ctx, append([]string{"new-window"}, newWindowArgs...)...)
	if err != nil {
		return "", fmt.Errorf("new-window %q in %q: %w", windowName, session, err)
	}
	windowID := strings.TrimSpace(string(out))
	if windowID == "" {
		return windowName, nil
	}
	return windowID, nil
}

// nextFreeWindowIndex returns one past the highest existing window index, or 0
// if the session has no windows. Using max+1 (rather than the lowest gap) keeps
// window indexes monotonic, which matches user expectation when reading the
// status bar and avoids re-use of a slot recently freed by KillWindow.
func nextFreeWindowIndex(windows []Window) int {
	next := 0
	for _, w := range windows {
		if w.Index >= next {
			next = w.Index + 1
		}
	}
	return next
}

func buildWindowName(role, cardID, shortDesc string) string {
	role = sanitizeNameField(role)
	cardID = sanitizeNameField(cardID)
	desc := sanitizeNameField(shortDesc)

	prefix := fmt.Sprintf("[%s] %s", role, cardID)
	if desc == "" {
		return truncateWindowName(prefix)
	}
	return truncateWindowName(prefix + " " + desc)
}

// sanitizeNameField strips characters that confuse tmux targeting (':' and
// '.') or act as tmux parser metacharacters (';', '#', '$', '`') and
// collapses internal whitespace/newlines to single spaces.
func sanitizeNameField(s string) string {
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, ".", "")
	s = strings.ReplaceAll(s, ";", "")
	s = strings.ReplaceAll(s, "#", "")
	s = strings.ReplaceAll(s, "$", "")
	s = strings.ReplaceAll(s, "`", "")
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func truncateWindowName(name string) string {
	if len(name) <= maxWindowNameLen {
		return name
	}
	return strings.TrimRight(name[:maxWindowNameLen], " ")
}

func validateWindowField(label, v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("tmux: %s is required", label)
	}
	if strings.ContainsAny(v, ":.\n") {
		return fmt.Errorf("tmux: %s %q must not contain ':', '.', or newline", label, v)
	}
	return nil
}

// buildEnvFlags converts an env map to sorted -e KEY=VAL flag pairs.
// Keys must match ^[A-Za-z_][A-Za-z0-9_]*$; values must not contain newlines.
func buildEnvFlags(env map[string]string) ([]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	flags := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidEnvKey, k)
		}
		v := env[k]
		if strings.ContainsAny(v, "\n\r") {
			return nil, fmt.Errorf("%w: key %q", ErrEnvValueNewline, k)
		}
		flags = append(flags, "-e", k+"="+v)
	}
	return flags, nil
}

func shellJoin(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return strings.Join(quoted, " ")
}

func shellQuote(arg string) string {
	if arg == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(arg, "'", `'"'"'`) + "'"
}
