package agentruntime

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// Name identifies the worker runtime orcha should launch for an issue.
type Name string

const (
	Claude   Name = "claude"
	Codex    Name = "codex"
	Opencode Name = "opencode"
	Default       = Claude
)

// KickoffDelivery describes how a runtime expects the dispatcher's kickoff
// prompt to be delivered.
type KickoffDelivery uint8

const (
	// KickoffViaPrompt means the runtime should start first and receive the
	// kickoff text after it becomes interactive.
	KickoffViaPrompt KickoffDelivery = iota
	// KickoffAtLaunch means the kickoff prompt should be passed as part of the
	// runtime launch command.
	KickoffAtLaunch
)

// Parse normalizes a runtime string and validates that it maps to a supported
// runtime name.
func Parse(raw string) (Name, error) {
	switch normalize(raw) {
	case Claude:
		return Claude, nil
	case Codex:
		return Codex, nil
	case Opencode:
		return Opencode, nil
	default:
		return "", fmt.Errorf("unsupported runtime %q", strings.TrimSpace(raw))
	}
}

// OrDefault returns the canonical runtime, or Claude when the input is blank.
func OrDefault(name Name) Name {
	if strings.TrimSpace(string(name)) == "" {
		return Default
	}
	parsed, err := Parse(string(name))
	if err != nil {
		return name
	}
	return parsed
}

// Valid reports whether the runtime is one of the supported canonical names.
func (n Name) Valid() bool {
	_, err := Parse(string(n))
	return err == nil
}

// Command returns the executable name used to launch the runtime.
func (n Name) Command() string {
	return string(OrDefault(n))
}

// ClaudePermissionMode controls which permission flag is passed when launching
// Claude. The zero value maps to the historical default (--dangerously-skip-permissions).
type ClaudePermissionMode string

const (
	// ClaudePermissionYolo is the default; passes --dangerously-skip-permissions.
	ClaudePermissionYolo ClaudePermissionMode = ""
	// ClaudePermissionAuto passes --permission-mode acceptEdits.
	ClaudePermissionAuto ClaudePermissionMode = "auto"
)

// CodexPermissionMode controls which permission flags are passed when launching
// Codex. The zero value maps to the historical default (--dangerously-bypass-approvals-and-sandbox).
type CodexPermissionMode string

const (
	// CodexPermissionYolo is the default; passes --dangerously-bypass-approvals-and-sandbox.
	CodexPermissionYolo CodexPermissionMode = ""
	// CodexPermissionAuto uses the workspace-write sandbox with on-request approvals.
	CodexPermissionAuto CodexPermissionMode = "auto"
)

// OpencodePermissionMode controls permission behavior when launching Opencode.
type OpencodePermissionMode string

const (
	// OpencodePermissionYolo is the only supported OpenCode permission mode.
	// It passes --auto to the terminal UI.
	OpencodePermissionYolo OpencodePermissionMode = ""
)

// OpencodeReadinessVerifier verifies that the worker has
// persisted its kickoff user turn. Implementations normally query OpenCode's
// database through the window's capture metadata. The correlation ID and
// prompt are passed through unchanged so delivery verification is session- and
// content-scoped without coupling this package to the storage implementation.
type OpencodeReadinessVerifier func(ctx context.Context, windowID, workingDir, correlationID, prompt string) (bool, error)

// LaunchOptions bundles per-runtime permission modes for LaunchArgs.
// The zero value preserves historical defaults for all runtimes.
type LaunchOptions struct {
	ClaudePermMode   ClaudePermissionMode
	CodexPermMode    CodexPermissionMode
	OpencodePermMode OpencodePermissionMode
	Model            string
	Effort           string
	// CorrelationID is used verbatim as the OpenCode session title. Its value is
	// generated and bound by the spawner/database integration.
	CorrelationID string
	// OpencodeSessionID, when set, continues an existing OpenCode session
	// instead of creating one. The session keeps its original title; a
	// configured Model and Effort are applied to it before the kickoff.
	OpencodeSessionID string
	// OpencodeReadyTimeout is the dispatch readiness budget for OpenCode.
	OpencodeReadyTimeout time.Duration
	Env                  map[string]string
}

// LaunchArgs returns the argv used to start the runtime. For runtimes that
// accept an initial prompt on the command line, kickoff is appended as the
// final argument when non-empty. The optional opts argument controls
// per-runtime permission flags; omitting it preserves historical defaults.
// OpenCode returns arguments for the internal Orcha worker command.
func (n Name) LaunchArgs(kickoff string, opts ...LaunchOptions) []string {
	runtimeName := OrDefault(n)

	var opt LaunchOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	switch runtimeName {
	case Claude:
		args := []string{runtimeName.Command()}
		if strings.TrimSpace(opt.Model) != "" {
			args = append(args, "--model", strings.TrimSpace(opt.Model))
		}
		if strings.TrimSpace(opt.Effort) != "" {
			args = append(args, "--effort", strings.TrimSpace(opt.Effort))
		}
		if opt.ClaudePermMode == ClaudePermissionAuto {
			return append(args, "--permission-mode", "acceptEdits")
		}
		return append(args, "--dangerously-skip-permissions")
	case Codex:
		args := []string{runtimeName.Command()}
		if opt.CodexPermMode == CodexPermissionAuto {
			args = append(args, "--sandbox", "workspace-write", "--ask-for-approval", "on-request")
		} else {
			args = append(args, "--dangerously-bypass-approvals-and-sandbox")
		}
		args = append(args, "--no-alt-screen")
		if strings.TrimSpace(opt.Model) != "" {
			args = append(args, "--model", strings.TrimSpace(opt.Model))
		}
		if strings.TrimSpace(opt.Effort) != "" {
			args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", strings.TrimSpace(opt.Effort)))
		}
		if strings.TrimSpace(kickoff) != "" {
			args = append(args, kickoff)
		}
		return args
	case Opencode:
		args := []string{OpencodeWorkerCommand}
		if opt.OpencodeReadyTimeout > 0 {
			args = append(args, "--ready-timeout", opt.OpencodeReadyTimeout.String())
		}
		if sessionID := strings.TrimSpace(opt.OpencodeSessionID); sessionID != "" {
			args = append(args, "--session", sessionID)
		} else {
			args = append(args, "--title", opt.CorrelationID)
		}
		if model := strings.TrimSpace(opt.Model); model != "" {
			args = append(args, "--model", model)
		}
		if variant := strings.TrimSpace(opt.Effort); variant != "" {
			args = append(args, "--variant", variant)
		}
		return append(args, "--", kickoff)
	default:
		return []string{runtimeName.Command()}
	}
}

// KickoffDelivery reports how the runtime wants to receive the shared kickoff
// prompt.
func (n Name) KickoffDelivery() KickoffDelivery {
	switch OrDefault(n) {
	case Codex, Opencode:
		return KickoffAtLaunch
	default:
		return KickoffViaPrompt
	}
}

// IsReady reports whether the runtime has fully bootstrapped and is ready to
// receive its kickoff prompt. For Claude, both the banner AND the input-box
// marker must be visible — the banner appears before the TUI input handler is
// bound, so banner-only means Claude has painted its UI but may still drop
// send-keys input. The input marker (❯) is rendered at the same moment the
// handler is wired, making it the reliable "safe to type" signal.
// Command-name match is intentionally skipped because claude transiently
// matches its own name during re-exec before the TTY is input-ready.
func (n Name) IsReady(command, pane string) bool {
	runtimeName := OrDefault(n)
	if runtimeName == Claude {
		return strings.Contains(pane, claudeBannerMarker) && strings.Contains(pane, claudeInputMarker)
	}
	if runtimeName == Opencode {
		// A live OpenCode process alone is intentionally not enough: it may
		// still be starting or have failed before creating a user turn. Use
		// IsReadyWithVerification for this runtime.
		return false
	}
	return runtimeCommandMatches(runtimeName, command)
}

// IsReadyWithVerification applies the durable OpenCode readiness contract.
// Other runtimes retain IsReady's existing behavior. OpenCode is ready only
// once its process is live and the injected verifier confirms the initial
// user turn in the OpenCode database.
func (n Name) IsReadyWithVerification(ctx context.Context, command, pane, windowID, workingDir, correlationID, prompt string, verifier OpencodeReadinessVerifier) (bool, error) {
	if OrDefault(n) != Opencode {
		return n.IsReady(command, pane), nil
	}
	if !n.IsLive(command, pane) || verifier == nil {
		return false, nil
	}
	return verifier(ctx, windowID, workingDir, correlationID, prompt)
}

// IsLive reports whether the runtime process is still running in a tmux window.
// This is a weaker check than IsReady — it accepts a matching foreground
// command without requiring any startup banner, making it suitable for
// recovering already-running sessions where the banner has long since scrolled
// away.
func (n Name) IsLive(command, pane string) bool {
	runtimeName := OrDefault(n)
	if runtimeCommandMatches(runtimeName, command) {
		return true
	}
	if runtimeName == Claude {
		return strings.Contains(pane, claudeBannerMarker)
	}
	if runtimeName == Opencode {
		// A populated foreground command is the current process in the pane, so
		// it takes precedence over OpenCode text retained from an earlier screen.
		// In particular, an exited OpenCode process may return to a shell while its
		// startup banner remains in tmux scrollback. Only fall back to pane
		// evidence during the brief startup race where tmux has not reported a
		// foreground command yet.
		if strings.TrimSpace(command) != "" {
			return false
		}
		return strings.Contains(pane, "OpenCode ")
	}
	return false
}

// claudeBannerMarker is a stable substring in the Claude Code startup banner
// ("▐▛███▜▌ Claude Code v<version> ▝▜█████▛▘ ..."). Claude 2.x sometimes
// reports its own version string as the tmux foreground command, so the
// command-name check alone is not sufficient; the banner is a reliable
// positive signal that Claude has successfully bootstrapped.
const claudeBannerMarker = "Claude Code v"

// claudeInputMarker is the input-prompt prefix rendered by the Claude TUI
// (U+276F HEAVY RIGHT-POINTING ANGLE QUOTATION MARK ORNAMENT). It appears in
// the pane only once the TUI input handler is fully bound — after the banner
// has already been painted. IsReady requires both markers; IsLive uses
// banner-only because already-running sessions may have scrolled the input box
// off-screen.
const claudeInputMarker = "❯"

// CodexBannerMarker is a stable substring in the header Codex prints
// during startup (">_ OpenAI Codex (vX.Y.Z)"). Unlike
// Claude/Opencode, codex's foreground process name matches "codex" for the
// entire lifetime of the process — including while it is blocked on the
// one-time per-directory trust dialog — so IsReady's command-name check alone
// cannot distinguish "ready" from "waiting on the trust prompt" for Codex.
// Newer Codex versions can also paint this header in a preview before trust.
// IsReady deliberately does not require this marker itself (that would change
// behavior for every Codex consumer, including recovery paths that reconnect
// to sessions whose banner has long since scrolled away); callers that spawn
// a brand-new Codex process and need to distinguish "process started" from
// "past the trust prompt" — see directorsess.Runtime.waitForReadyRuntime —
// should also check the pane for startup dialogs and a fully initialized frame.
const CodexBannerMarker = "OpenAI Codex ("

// CodexTrustDialogMarker is a stable substring of the legacy Codex
// per-directory prompt ("Do you trust the contents of this directory?"),
// shown the first time codex runs in a directory it hasn't seen before.
// Callers waiting on IsReady for Codex can watch for this marker and dismiss
// the dialog (selecting "1. Yes, continue") so startup can proceed to the
// normal ready banner instead of hanging.
const CodexTrustDialogMarker = "Do you trust the contents of this directory?"

// CodexLoadingPlaceholderMarkers are the placeholder lines codex paints in its
// boxed header during initialization, before the real values are known
// ("model: loading", "directory: loading"). They coexist with
// CodexBannerMarker: codex draws the banner frame early and fills the header
// fields in as they resolve, so a pane showing the banner plus any of these
// placeholders is only HALF-painted — the TUI is still initializing and its
// mode footer must not be trusted yet. Callers that are about to send
// mode-changing keystrokes (directorsess.Runtime.isDirectorRuntimeReady)
// require the banner AND the absence of every placeholder here — evaluated
// against the LATEST header frame only (orcha-o34jks): codex 0.15x repaints
// its boxed header several times during startup and each repaint leaves the
// previous frame in tmux scrollback, so a whole-pane placeholder check never
// passes on a real TUI. IsReady deliberately stays lax for its other callers
// (recovery paths reconnecting to sessions whose banner scrolled away).
var CodexLoadingPlaceholderMarkers = []string{
	"model: loading",
	"directory: loading",
}

func runtimeCommandMatches(runtimeName Name, command string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(command)))
	want := strings.ToLower(runtimeName.Command())
	if base == want || strings.HasPrefix(base, want+"-") {
		return true
	}
	// Claude re-execs into a version-named binary (e.g. "2.1.113") after
	// startup, so tmux reports that as the foreground command. Accept purely
	// dotted numeric names as a Claude command match — this is only consulted
	// by IsLive (IsReady for Claude still requires the banner), so it cannot
	// revive the kickoff race.
	return runtimeName == Claude && looksLikeDottedVersion(base)
}

func looksLikeDottedVersion(command string) bool {
	if command == "" {
		return false
	}
	parts := strings.Split(command, ".")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, r := range part {
			if !unicode.IsDigit(r) {
				return false
			}
		}
	}
	return true
}

func normalize(raw string) Name {
	token := strings.ToLower(strings.TrimSpace(raw))
	token = strings.ReplaceAll(token, "-", "")
	token = strings.ReplaceAll(token, "_", "")
	token = strings.ReplaceAll(token, " ", "")

	switch token {
	case "claude":
		return Claude
	case "codex":
		return Codex
	case "opencode":
		return Opencode
	default:
		return Name(strings.ToLower(strings.TrimSpace(raw)))
	}
}
