package agentruntime

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestLaunchArgs(t *testing.T) {
	t.Parallel()

	prompt := "line one\nline two"

	cases := []struct {
		name    string
		runtime Name
		want    []string
	}{
		{
			name:    "claude adds non-interactive flag",
			runtime: Claude,
			want:    []string{"claude", "--dangerously-skip-permissions"},
		},
		{
			name:    "codex adds worker flags and startup prompt",
			runtime: Codex,
			want: []string{
				"codex",
				"--dangerously-bypass-approvals-and-sandbox",
				"--no-alt-screen",
				prompt,
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := tc.runtime.LaunchArgs(prompt); !slices.Equal(got, tc.want) {
				t.Fatalf("LaunchArgs() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestLaunchArgsClaudePermissionMode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		mode ClaudePermissionMode
		want []string
	}{
		{
			name: "zero value produces dangerously-skip-permissions",
			mode: ClaudePermissionYolo,
			want: []string{"claude", "--dangerously-skip-permissions"},
		},
		{
			name: "auto produces permission-mode acceptEdits",
			mode: ClaudePermissionAuto,
			want: []string{"claude", "--permission-mode", "acceptEdits"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Claude.LaunchArgs("", LaunchOptions{ClaudePermMode: tc.mode}); !slices.Equal(got, tc.want) {
				t.Fatalf("LaunchArgs() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestLaunchArgsCodexPermissionMode(t *testing.T) {
	t.Parallel()

	prompt := "fix the bug"

	cases := []struct {
		name string
		mode CodexPermissionMode
		want []string
	}{
		{
			name: "zero value produces dangerously-bypass-approvals-and-sandbox",
			mode: CodexPermissionYolo,
			want: []string{"codex", "--dangerously-bypass-approvals-and-sandbox", "--no-alt-screen", prompt},
		},
		{
			name: "auto uses workspace-write and on-request approval",
			mode: CodexPermissionAuto,
			want: []string{"codex", "--sandbox", "workspace-write", "--ask-for-approval", "on-request", "--no-alt-screen", prompt},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Codex.LaunchArgs(prompt, LaunchOptions{CodexPermMode: tc.mode}); !slices.Equal(got, tc.want) {
				t.Fatalf("LaunchArgs() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestLaunchArgsModelAndEffort(t *testing.T) {
	t.Parallel()

	prompt := "fix the bug"

	cases := []struct {
		name    string
		runtime Name
		opts    LaunchOptions
		want    []string
	}{
		{
			name:    "claude includes model and effort before permission flag",
			runtime: Claude,
			opts:    LaunchOptions{Model: "opus", Effort: "medium"},
			want:    []string{"claude", "--model", "opus", "--effort", "medium", "--dangerously-skip-permissions"},
		},
		{
			name:    "codex includes model effort config and prompt remains final arg",
			runtime: Codex,
			opts:    LaunchOptions{Model: "gpt-5.5", Effort: "medium"},
			want: []string{
				"codex",
				"--dangerously-bypass-approvals-and-sandbox",
				"--no-alt-screen",
				"--model",
				"gpt-5.5",
				"-c",
				"model_reasoning_effort=\"medium\"",
				prompt,
			},
		},
		{
			name:    "empty model and effort add no args",
			runtime: Codex,
			opts:    LaunchOptions{},
			want:    []string{"codex", "--dangerously-bypass-approvals-and-sandbox", "--no-alt-screen", prompt},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.runtime.LaunchArgs(prompt, tc.opts); !slices.Equal(got, tc.want) {
				t.Fatalf("LaunchArgs() = %#v, want %#v", got, tc.want)
			}
			if tc.runtime == Codex && len(tc.want) > 0 && tc.want[len(tc.want)-1] == prompt {
				got := tc.runtime.LaunchArgs(prompt, tc.opts)
				if got[len(got)-1] != prompt {
					t.Fatalf("LaunchArgs() final arg = %q, want prompt", got[len(got)-1])
				}
			}
		})
	}
}

func TestLaunchArgsOpencode(t *testing.T) {
	t.Parallel()
	prompt := "implement $special -- safely\nwith a second line"
	correlationID := "opaque/[worker]: 123"

	cases := []struct {
		name string
		opts LaunchOptions
		want []string
	}{
		{
			name: "model only uses the worker command",
			opts: LaunchOptions{Model: "llamacoder/qwen3-coder-next"},
			want: []string{OpencodeWorkerCommand, "--title", correlationID, "--model", "llamacoder/qwen3-coder-next", "--", prompt},
		},
		{
			name: "with effort appends variant",
			opts: LaunchOptions{Model: "llamacoder/qwen3-coder-next", Effort: "high", CorrelationID: correlationID},
			want: []string{OpencodeWorkerCommand, "--title", correlationID, "--model", "llamacoder/qwen3-coder-next", "--variant", "high", "--", prompt},
		},
		{
			name: "without effort omits variant",
			opts: LaunchOptions{Model: "llamacoder/qwen3-coder-next", CorrelationID: correlationID},
			want: []string{OpencodeWorkerCommand, "--title", correlationID, "--model", "llamacoder/qwen3-coder-next", "--", prompt},
		},
		{
			name: "title is passed verbatim",
			opts: LaunchOptions{CorrelationID: correlationID},
			want: []string{OpencodeWorkerCommand, "--title", correlationID, "--", prompt},
		},
		{
			name: "session id continues the session and omits title",
			opts: LaunchOptions{Model: "llamacoder/qwen3-coder-next", Effort: "high", CorrelationID: correlationID, OpencodeSessionID: "ses_abc123"},
			want: []string{OpencodeWorkerCommand, "--session", "ses_abc123", "--model", "llamacoder/qwen3-coder-next", "--variant", "high", "--", prompt},
		},
		{
			name: "session id alone omits title",
			opts: LaunchOptions{CorrelationID: correlationID, OpencodeSessionID: "ses_abc123"},
			want: []string{OpencodeWorkerCommand, "--session", "ses_abc123", "--", prompt},
		},
		{
			name: "passes the dispatch readiness budget",
			opts: LaunchOptions{OpencodeReadyTimeout: 25 * time.Second},
			want: []string{OpencodeWorkerCommand, "--ready-timeout", "25s", "--title", correlationID, "--", prompt},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.opts.CorrelationID == "" {
				tc.opts.CorrelationID = correlationID
			}
			if got := Opencode.LaunchArgs(prompt, tc.opts); !slices.Equal(got, tc.want) {
				t.Fatalf("LaunchArgs() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestParseOpencode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input string
		want  Name
	}{
		{"opencode", Opencode},
		{"OPENCODE", Opencode},
		{"Open-code", Opencode},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()
			got, err := Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("Parse(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestKickoffDelivery(t *testing.T) {
	t.Parallel()

	if got := Claude.KickoffDelivery(); got != KickoffViaPrompt {
		t.Fatalf("Claude.KickoffDelivery() = %v, want %v", got, KickoffViaPrompt)
	}
	if got := Codex.KickoffDelivery(); got != KickoffAtLaunch {
		t.Fatalf("Codex.KickoffDelivery() = %v, want %v", got, KickoffAtLaunch)
	}
	if got := Opencode.KickoffDelivery(); got != KickoffAtLaunch {
		t.Fatalf("Opencode.KickoffDelivery() = %v, want %v", got, KickoffAtLaunch)
	}
}

func TestIsReady(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		runtime Name
		command string
		pane    string
		want    bool
	}{
		{name: "foreground is claude without banner", runtime: Claude, command: "claude", pane: "", want: false},
		{name: "foreground claude with path without banner", runtime: Claude, command: "/usr/local/bin/claude", pane: "", want: false},
		{name: "version string without banner not ready", runtime: Claude, command: "2.1.109", pane: "❯", want: false},
		{name: "version string with banner but no input marker", runtime: Claude, command: "2.1.109", pane: "▐▛███▜▌ Claude Code v2.1.109 ▝▜█████▛▘ Opus 4.6", want: false},
		{name: "banner alone is not enough", runtime: Claude, command: "node", pane: "Claude Code v2.1.0 starting", want: false},
		{name: "banner and input marker is ready", runtime: Claude, command: "2.1.109", pane: "▐▛███▜▌ Claude Code v2.1.109 ▝▜█████▛▘ Opus 4.6\n❯", want: true},
		{name: "input marker only without banner is not ready", runtime: Claude, command: "2.1.109", pane: "❯ hello world", want: false},
		{name: "codex command is enough", runtime: Codex, command: "codex", pane: "", want: true},
		{name: "codex packaged binary counts", runtime: Codex, command: "/usr/local/bin/codex-aarch64-apple-darwin", pane: "", want: true},
		// Command-name match is true even while codex's one-time per-directory
		// trust dialog is showing (the process is already running) — this is
		// intentional: IsReady is a general-purpose contract shared by recovery
		// paths, so it cannot special-case a transient startup dialog. Callers
		// that spawn a fresh process and must not race that dialog check
		// CodexBannerMarker/CodexTrustDialogMarker explicitly instead (see
		// directorsess.Runtime.waitForReadyRuntime).
		{name: "codex command matches even during trust dialog", runtime: Codex, command: "codex", pane: "Do you trust the contents of this directory?\n1. Yes, continue\n2. No, quit", want: true},
		{name: "shell with command-not-found fails", runtime: Claude, command: "zsh", pane: "zsh: command not found: claude", want: false},
		{name: "shell noise fails", runtime: Claude, command: "zsh", pane: "last login: today\n%", want: false},
		{name: "empty is not ready", runtime: Claude, command: "", pane: "", want: false},
		{name: "opencode live process needs verifier", runtime: Opencode, command: "opencode", pane: "OpenCode 1.18.23", want: false},
		{name: "opencode pane alone is not ready", runtime: Opencode, command: "", pane: "OpenCode 1.18.23", want: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.runtime.IsReady(tc.command, tc.pane); got != tc.want {
				t.Fatalf("IsReady(%q, %q, %q) = %v, want %v", tc.runtime, tc.command, tc.pane, got, tc.want)
			}
		})
	}
}

func TestOpencodeReadyWithVerification(t *testing.T) {
	t.Parallel()

	called := false
	verify := func(_ context.Context, windowID, cwd, correlationID, prompt string) (bool, error) {
		called = true
		if windowID != "@1" || cwd != "/worktree" || correlationID != "opaque-id" || prompt != "kickoff" {
			t.Fatalf("unexpected verifier inputs = (%q, %q, %q, %q)", windowID, cwd, correlationID, prompt)
		}
		return true, nil
	}
	ready, err := Opencode.IsReadyWithVerification(context.Background(), "opencode", "OpenCode 1.18.23", "@1", "/worktree", "opaque-id", "kickoff", verify)
	if err != nil || !ready || !called {
		t.Fatalf("IsReadyWithVerification() = (%v, %v), called=%v; want (true, nil), true", ready, err, called)
	}
	ready, err = Opencode.IsReadyWithVerification(context.Background(), "zsh", "opencode: command not found", "@1", "/worktree", "opaque-id", "kickoff", verify)
	if err != nil || ready {
		t.Fatalf("dead process IsReadyWithVerification() = (%v, %v), want (false, nil)", ready, err)
	}
}

func TestIsLive(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		runtime Name
		command string
		pane    string
		want    bool
	}{
		{name: "claude command is live", runtime: Claude, command: "claude", pane: "❯", want: true},
		{name: "claude with path is live", runtime: Claude, command: "/usr/local/bin/claude", pane: "❯", want: true},
		{name: "claude version binary is live without banner", runtime: Claude, command: "2.1.109", pane: "❯", want: true},
		{name: "claude version binary with path is live without banner", runtime: Claude, command: "/opt/homebrew/bin/2.1.113", pane: "❯", want: true},
		{name: "claude version binary with banner is live", runtime: Claude, command: "2.1.109", pane: "Claude Code v2.1.109 ❯", want: true},
		{name: "claude version binary rejects suffix noise without banner", runtime: Claude, command: "2.1.109-beta", pane: "❯", want: false},
		{name: "claude single-digit command is not live", runtime: Claude, command: "2", pane: "❯", want: false},
		{name: "codex command is live", runtime: Codex, command: "codex", pane: "", want: true},
		{name: "codex rejects dotted-numeric command", runtime: Codex, command: "2.1.109", pane: "❯", want: false},
		{name: "shell is not live for claude", runtime: Claude, command: "zsh", pane: "last login: today\n%", want: false},
		{name: "empty is not live", runtime: Claude, command: "", pane: "", want: false},
		{name: "opencode command is live", runtime: Opencode, command: "opencode", pane: "", want: true},
		{name: "opencode with version line is live", runtime: Opencode, command: "", pane: "OpenCode 1.14.33", want: true},
		{name: "opencode stale banner does not mask shell", runtime: Opencode, command: "zsh", pane: "OpenCode 1.18.23\ncompleted run\n%", want: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.runtime.IsLive(tc.command, tc.pane); got != tc.want {
				t.Fatalf("IsLive(%q, %q, %q) = %v, want %v", tc.runtime, tc.command, tc.pane, got, tc.want)
			}
		})
	}
}
