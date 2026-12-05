package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
)

func TestBuildWindowName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		role   string
		cardID string
		desc   string
		want   string
	}{
		{"canonical", "programmer", "orcha-4n5", "bootstrap go", "[programmer] orcha-4n5 bootstrap go"},
		{"strips separators", "pro:gra.mmer", "orcha-4n5", "boot.strap", "[programmer] orcha-4n5 bootstrap"},
		{"collapses whitespace", "programmer", "orcha-4n5", "  bootstrap\tgo\n", "[programmer] orcha-4n5 bootstrap go"},
		{"empty desc", "programmer", "orcha-4n5", "   ", "[programmer] orcha-4n5"},
		{"strips semicolon in desc", "programmer", "orcha-4n5", "make webapi workspace-aware;", "[programmer] orcha-4n5 make webapi workspace-aware"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildWindowName(tc.role, tc.cardID, tc.desc); got != tc.want {
				t.Fatalf("buildWindowName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildWindowNameTruncates(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("abcd ", 40)
	got := buildWindowName("programmer", "orcha-4n5", long)
	if len(got) > maxWindowNameLen {
		t.Fatalf("buildWindowName len = %d, want <= %d (%q)", len(got), maxWindowNameLen, got)
	}
	if !strings.HasPrefix(got, "[programmer] orcha-4n5 ") {
		t.Fatalf("buildWindowName lost prefix: %q", got)
	}
}

func TestSpawnAgentValidatesInputs(t *testing.T) {
	t.Parallel()

	c := New()
	ctx := context.Background()

	perm := agentruntime.ClaudePermissionYolo
	codexPerm := agentruntime.CodexPermissionYolo
	if _, err := c.SpawnAgent(ctx, "", agentruntime.Claude, "", "programmer", "orcha-1", "", "", "x", "/tmp", perm, codexPerm); err == nil {
		t.Fatal("empty session: err = nil, want error")
	}
	if _, err := c.SpawnAgent(ctx, "sess", agentruntime.Claude, "", "", "orcha-1", "", "", "x", "/tmp", perm, codexPerm); err == nil {
		t.Fatal("empty role: err = nil, want error")
	}
	if _, err := c.SpawnAgent(ctx, "sess", agentruntime.Claude, "", "programmer", "", "", "", "x", "/tmp", perm, codexPerm); err == nil {
		t.Fatal("empty bd id: err = nil, want error")
	}
	if _, err := c.SpawnAgent(ctx, "sess", agentruntime.Claude, "", "programmer", "orcha:1", "", "", "x", "/tmp", perm, codexPerm); err == nil {
		t.Fatal("bd id with ':': err = nil, want error")
	}
	if _, err := c.SpawnAgent(ctx, "sess", agentruntime.Claude, "", "programmer", "orcha-1", "", "", "x", "  ", perm, codexPerm); err == nil {
		t.Fatal("blank cwd: err = nil, want error")
	}
	if _, err := c.SpawnAgent(ctx, "sess", "cursor", "", "programmer", "orcha-1", "", "", "x", "/tmp", perm, codexPerm); err == nil {
		t.Fatal("invalid runtime: err = nil, want error")
	}
}

func TestSpawnAgentBuildsCodexLaunchCommand(t *testing.T) {
	t.Parallel()

	var calls [][]string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "list-windows" {
			return []byte(""), nil
		}
		if len(args) > 0 && args[0] == "new-window" {
			return []byte("@42\n"), nil
		}
		return nil, nil
	}))

	prompt := "claim the task\nthen work"
	windowID, err := client.SpawnAgent(context.Background(), "sess", agentruntime.Codex, prompt, "programmer", "orcha-vcp", "", "", "spawn agent", "/tmp", agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	if windowID != "@42" {
		t.Fatalf("SpawnAgent() windowID = %q, want @42", windowID)
	}

	if len(calls) != 3 {
		t.Fatalf("runner calls = %v, want list-windows + new-window + set-option", calls)
	}
	got := calls[1]
	if len(got) == 0 || got[0] != "new-window" {
		t.Fatalf("new-window call = %v", got)
	}
	// Verify -P and -F flags are present so we capture the window ID.
	hasPFlag := strings.Contains(strings.Join(got, " "), "-P")
	hasFFlag := strings.Contains(strings.Join(got, " "), "-F")
	if !hasPFlag || !hasFFlag {
		t.Fatalf("new-window call missing -P/-F flags: %v", got)
	}
	command := got[len(got)-1]
	for _, want := range []string{
		"'codex'",
		"'--dangerously-bypass-approvals-and-sandbox'",
		"'--no-alt-screen'",
		"'claim the task\nthen work'",
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("new-window command = %q, missing %q", command, want)
		}
	}
}

func TestSpawnAgentClaudeRegistersJSONLSentinelAndSkipsPipePane(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var calls [][]string
	client := New(
		WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			switch args[0] {
			case "list-windows":
				return []byte(""), nil
			case "new-window":
				return []byte("@42\n"), nil
			default:
				return nil, nil
			}
		}),
		WithConversationCapture(root, store, nil),
	)

	cwd := "/tmp/orcha-claude-cwd"
	windowID, err := client.SpawnAgent(context.Background(), "sess", agentruntime.Claude, "", "programmer", "orcha-vcp", "Full title", "Full description", "spawn agent", cwd, agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	if windowID != "@42" {
		t.Fatalf("SpawnAgent() windowID = %q, want @42", windowID)
	}

	for _, call := range calls {
		if len(call) > 0 && call[0] == "pipe-pane" {
			t.Fatalf("Claude spawn issued pipe-pane: %v", call)
		}
	}

	captures, err := store.ListCaptures(context.Background())
	if err != nil {
		t.Fatalf("ListCaptures() error = %v", err)
	}
	if len(captures) != 1 || captures[0].WindowID != "@42" || captures[0].CardID != "orcha-vcp" {
		t.Fatalf("captures = %+v, want one row @42/orcha-vcp", captures)
	}
	got := captures[0].LogfilePath
	gotCwd, gotBaseline, ok := conversation.ParseClaudeJSONLSentinel(got)
	if !ok {
		t.Fatalf("LogfilePath = %q, want a Claude JSONL sentinel", got)
	}
	if gotCwd != cwd {
		t.Fatalf("sentinel cwd = %q, want %q", gotCwd, cwd)
	}
	if gotBaseline.IsZero() {
		t.Fatalf("sentinel baseline is zero, want a sampled pre-new-window timestamp (sentinel %q)", got)
	}
	conv, err := store.GetConversation(context.Background(), "orcha-vcp")
	if err != nil {
		t.Fatalf("GetConversation() error = %v", err)
	}
	if conv.Title != "Full title" || conv.Description != "Full description" {
		t.Fatalf("conversation metadata = (%q, %q), want full title/description", conv.Title, conv.Description)
	}
}

// TestSpawnAgentCodexSkipsPipePaneAndRegistersJSONLSentinel asserts the
// orcha-ewc6 contract: a Codex window must NOT have a pipe-pane logfile
// because the conversation ingester tails the rollout JSONL written by the
// codex CLI. The capture row holds a sentinel logfile_path embedding the
// worktree cwd; the ingester resolves it to the real rollout file on its
// first tick.
func TestSpawnAgentCodexSkipsPipePaneAndRegistersJSONLSentinel(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var calls [][]string
	client := New(
		WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			switch args[0] {
			case "list-windows":
				return []byte(""), nil
			case "new-window":
				return []byte("@7\n"), nil
			default:
				return nil, nil
			}
		}),
		WithConversationCapture(root, store, nil),
	)

	const cwd = "/work/orcha"
	windowID, err := client.SpawnAgent(context.Background(), "sess", agentruntime.Codex, "kickoff", "programmer", "orcha-cdx", "Title", "Desc", "spawn", cwd, agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	if windowID != "@7" {
		t.Fatalf("SpawnAgent() windowID = %q, want @7", windowID)
	}

	for _, call := range calls {
		if len(call) > 0 && call[0] == "pipe-pane" {
			t.Fatalf("pipe-pane was called for codex spawn: %v", call)
		}
	}

	captures, err := store.ListCaptures(context.Background())
	if err != nil {
		t.Fatalf("ListCaptures() error = %v", err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures = %+v, want exactly one", captures)
	}
	got := captures[0]
	if got.WindowID != "@7" || got.CardID != "orcha-cdx" {
		t.Fatalf("capture fields = %+v", got)
	}
	if !conversation.IsCodexJSONLSentinel(got.LogfilePath) {
		t.Fatalf("LogfilePath = %q, want codex sentinel", got.LogfilePath)
	}
	if !strings.Contains(got.LogfilePath, cwd) {
		t.Fatalf("LogfilePath = %q, must embed cwd %q", got.LogfilePath, cwd)
	}
	// The sentinel embeds a baseline timestamp. SpawnAgent samples it
	// pre-new-window so a rollout file written before RegisterCapture
	// returns can still be discovered (symmetric to the Claude fix).
	// We can't reach parseCodexJSONLSentinel from outside the package, but
	// the baseline is the digits between "codex-rollout:" and the next ":".
	rest := strings.TrimPrefix(got.LogfilePath, "codex-rollout:")
	colon := strings.IndexByte(rest, ':')
	if colon <= 0 {
		t.Fatalf("malformed codex sentinel: %q", got.LogfilePath)
	}
	nano, err := time.ParseDuration(rest[:colon] + "ns")
	if err != nil {
		t.Fatalf("baseline not numeric in %q: %v", got.LogfilePath, err)
	}
	baselineTime := time.Unix(0, int64(nano))
	if time.Since(baselineTime) > 30*time.Second || time.Since(baselineTime) < 0 {
		t.Fatalf("codex sentinel baseline %v is not recent (now=%v)", baselineTime, time.Now())
	}
}

// TestSpawnAgentCodexBaselineSampledBeforeNewWindow is the regression test
// for the orcha-62ou (round-1) finding: if the sentinel baseline is sampled
// AFTER tmux's new-window call, the freshly-launched codex CLI can have
// already written its rollout-*.jsonl file before our timestamp, causing
// discovery to reject it forever via mtime.Before(baseline). This test
// records the moment new-window is invoked and asserts the parsed sentinel
// baseline is at or before that moment.
func TestSpawnAgentCodexBaselineSampledBeforeNewWindow(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var newWindowAt time.Time
	client := New(
		WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			switch args[0] {
			case "list-windows":
				return []byte(""), nil
			case "new-window":
				newWindowAt = time.Now()
				// Simulate codex writing its rollout before our runner
				// returns. If baseline were sampled after new-window, it
				// would land after this delay and exceed the rollout mtime.
				time.Sleep(20 * time.Millisecond)
				return []byte("@11\n"), nil
			default:
				return nil, nil
			}
		}),
		WithConversationCapture(root, store, nil),
	)

	_, err = client.SpawnAgent(context.Background(), "sess", agentruntime.Codex, "kickoff", "programmer", "orcha-bsl", "T", "D", "spawn", "/work", agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	if newWindowAt.IsZero() {
		t.Fatalf("new-window was never invoked")
	}

	captures, err := store.ListCaptures(context.Background())
	if err != nil {
		t.Fatalf("ListCaptures() error = %v", err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures = %+v, want 1", captures)
	}
	_, baseline, ok := conversation.ParseCodexJSONLSentinel(captures[0].LogfilePath)
	if !ok {
		t.Fatalf("ParseCodexJSONLSentinel(%q) failed", captures[0].LogfilePath)
	}
	if baseline.After(newWindowAt) {
		t.Fatalf("sentinel baseline %v is after new-window invocation %v — race regression",
			baseline, newWindowAt)
	}
}

func TestRegisterDirectorCaptureUsesWindowZeroAndPersistentLog(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var calls [][]string
	client := New(
		WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			switch args[0] {
			case "list-windows":
				return []byte("@9\t1\tworker\t0\t/tmp\t\n@0\t0\tdirector\t1\t/tmp\t\n"), nil
			case "pipe-pane":
				return nil, nil
			default:
				return nil, nil
			}
		}),
		WithConversationCapture(root, store, nil),
	)

	if err := client.RegisterDirectorCapture(context.Background(), "sess"); err != nil {
		t.Fatalf("RegisterDirectorCapture() error = %v", err)
	}

	wantLog := filepath.Join(root, ".orcha", conversation.SubdirRoot, conversation.SubdirLogs, conversation.DirectorCardID+".log")
	wantPipe := []string{"pipe-pane", "-o", "-t", "=sess:@0", "cat >> " + shellQuote(wantLog)}
	if len(calls) != 2 {
		t.Fatalf("runner calls = %v, want list-windows + pipe-pane", calls)
	}
	if strings.Join(calls[1], "\x00") != strings.Join(wantPipe, "\x00") {
		t.Fatalf("pipe-pane call = %v, want %v", calls[1], wantPipe)
	}

	captures, err := store.ListCaptures(context.Background())
	if err != nil {
		t.Fatalf("ListCaptures() error = %v", err)
	}
	if len(captures) != 1 || captures[0].WindowID != "@0" || captures[0].CardID != conversation.DirectorCardID || captures[0].LogfilePath != wantLog {
		t.Fatalf("captures = %+v, want @0/%s/%s", captures, conversation.DirectorCardID, wantLog)
	}
	conv, err := store.GetConversation(context.Background(), conversation.DirectorCardID)
	if err != nil {
		t.Fatalf("GetConversation() error = %v", err)
	}
	if conv.Title != "Director" || conv.Description != "Orcha dispatcher window" {
		t.Fatalf("conversation metadata = (%q, %q), want director metadata", conv.Title, conv.Description)
	}
}

func TestStopPipePaneUsesWindowIDTarget(t *testing.T) {
	t.Parallel()

	var calls [][]string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		return nil, nil
	}))

	if err := client.StopPipePane(context.Background(), "sess", "@42"); err != nil {
		t.Fatalf("StopPipePane() error = %v", err)
	}

	want := []string{"pipe-pane", "-t", "=sess:@42"}
	if len(calls) != 1 || strings.Join(calls[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func TestSpawnAgentDoesNotFailWhenPipePaneFails(t *testing.T) {
	t.Parallel()

	client := New(
		WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			switch args[0] {
			case "list-windows":
				return []byte(""), nil
			case "new-window":
				return []byte("@42\n"), nil
			case "pipe-pane":
				return nil, errors.New("pipe failed")
			default:
				return nil, nil
			}
		}),
		WithConversationCapture(t.TempDir(), nil, nil),
	)

	windowID, err := client.SpawnAgent(context.Background(), "sess", agentruntime.Codex, "k", "programmer", "orcha-vcp", "Full title", "Full description", "spawn agent", "/tmp", agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v, want nil", err)
	}
	if windowID != "@42" {
		t.Fatalf("SpawnAgent() windowID = %q, want @42", windowID)
	}
}

func TestSpawnAgentPassesRuntimeLaunchOptions(t *testing.T) {
	t.Parallel()

	var command string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "list-windows" {
			return []byte(""), nil
		}
		if len(args) > 0 && args[0] == "new-window" {
			command = args[len(args)-1]
			return []byte("@42\n"), nil
		}
		return nil, nil
	}))

	prompt := "claim the task"
	_, err := client.SpawnAgent(
		context.Background(),
		"sess",
		agentruntime.Codex,
		prompt,
		"programmer",
		"orcha-vcp",
		"", "", "spawn agent",
		"/tmp",
		agentruntime.ClaudePermissionYolo,
		agentruntime.CodexPermissionYolo,
		agentruntime.LaunchOptions{CodexPermMode: agentruntime.CodexPermissionAuto, Model: "gpt-5.5", Effort: "medium"},
	)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}

	for _, want := range []string{
		"'--sandbox' 'workspace-write'",
		"'--ask-for-approval' 'on-request'",
		"'--model' 'gpt-5.5'",
		"'-c' 'model_reasoning_effort=\"medium\"'",
		"'claim the task'",
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("new-window command = %q, missing %q", command, want)
		}
	}
	if !strings.HasSuffix(command, "'claim the task'") {
		t.Fatalf("new-window command = %q, want prompt as final arg", command)
	}
}

func TestSpawnAgentBuildsClaudeAutoLaunchCommand(t *testing.T) {
	t.Parallel()

	var calls [][]string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "list-windows" {
			return []byte(""), nil
		}
		if len(args) > 0 && args[0] == "new-window" {
			return []byte("@7\n"), nil
		}
		return nil, nil
	}))

	_, err := client.SpawnAgent(context.Background(), "sess", agentruntime.Claude, "", "programmer", "orcha-xyz", "", "", "auto mode", "/tmp", agentruntime.ClaudePermissionAuto, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}

	if len(calls) != 3 {
		t.Fatalf("runner calls = %v, want list-windows + new-window + set-option", calls)
	}
	command := calls[1][len(calls[1])-1]
	if !strings.Contains(command, "'--permission-mode'") {
		t.Fatalf("command = %q, want --permission-mode", command)
	}
	if !strings.Contains(command, "'acceptEdits'") {
		t.Fatalf("command = %q, want acceptEdits", command)
	}
	if strings.Contains(command, "dangerously") {
		t.Fatalf("command = %q, must not contain dangerously-skip-permissions", command)
	}
}

func TestSpawnAgentBuildsCodexAutoLaunchCommand(t *testing.T) {
	t.Parallel()

	var calls [][]string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "list-windows" {
			return []byte(""), nil
		}
		if len(args) > 0 && args[0] == "new-window" {
			return []byte("@9\n"), nil
		}
		return nil, nil
	}))

	prompt := "fix the bug"
	_, err := client.SpawnAgent(context.Background(), "sess", agentruntime.Codex, prompt, "programmer", "orcha-abc", "", "", "codex auto", "/tmp", agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionAuto)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}

	if len(calls) != 3 {
		t.Fatalf("runner calls = %v, want list-windows + new-window + set-option", calls)
	}
	command := calls[1][len(calls[1])-1]
	for _, want := range []string{"'--sandbox' 'workspace-write'", "'--ask-for-approval' 'on-request'"} {
		if !strings.Contains(command, want) {
			t.Fatalf("command = %q, missing %q", command, want)
		}
	}
	if strings.Contains(command, "dangerously-bypass") {
		t.Fatalf("command = %q, must not contain dangerously-bypass-approvals-and-sandbox", command)
	}
	if !strings.Contains(command, "'--no-alt-screen'") {
		t.Fatalf("command = %q, want --no-alt-screen", command)
	}
}

// TestSpawnAgentTargetsExplicitFreeIndex is a regression test for orcha-7g5:
// when the target session's only window is at index 0 (e.g. the daemon itself),
// SpawnAgent must pass an explicit `=session:N` target with N free, not a
// session-only target like `=session` — tmux otherwise tries to insert at the
// active window's index and fails with "index 0 in use".
func TestSpawnAgentTargetsExplicitFreeIndex(t *testing.T) {
	t.Parallel()

	var newWindowArgs []string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "list-windows":
			// One existing window at index 0 — the scenario from the bug report.
			return []byte("@1\t0\tdaemon\t1\t/tmp\t\n"), nil
		case "new-window":
			newWindowArgs = append([]string(nil), args...)
			// Reject session-only targets the way tmux does in the failing
			// scenario, so any regression to the old behavior fails this test.
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" && !strings.Contains(args[i+1], ":") {
					return nil, errors.New("create window failed: index 0 in use")
				}
			}
			return []byte("@2\n"), nil
		}
		return nil, nil
	}))

	windowID, err := client.SpawnAgent(context.Background(), "orcha", agentruntime.Claude, "", "programmer", "orcha-v79", "", "", "spawn", "/tmp", agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	if windowID != "@2" {
		t.Fatalf("SpawnAgent() windowID = %q, want @2", windowID)
	}

	// Find the -t value used and assert it is `=orcha:N` with N != 0.
	var target string
	for i := 0; i < len(newWindowArgs)-1; i++ {
		if newWindowArgs[i] == "-t" {
			target = newWindowArgs[i+1]
			break
		}
	}
	if target == "" {
		t.Fatalf("new-window call missing -t flag: %v", newWindowArgs)
	}
	if !strings.HasPrefix(target, "=orcha:") {
		t.Fatalf("new-window target = %q, want prefix %q", target, "=orcha:")
	}
	if strings.HasSuffix(target, ":0") {
		t.Fatalf("new-window target = %q, must not reuse occupied index 0", target)
	}
}

func TestSpawnAgentAgainstRealTmux(t *testing.T) {
	// Uses t.Setenv to stub `claude`, so cannot run in parallel.
	ctx := context.Background()
	session := "orcha-test-spawn"

	// Stub out `claude` BEFORE EnsureSession so the tmux server starts with
	// the stub in PATH. New windows inherit the server's environment, so
	// setting PATH after server start would be too late.
	binDir := t.TempDir()
	markerDir := t.TempDir()
	markerFile := filepath.Join(markerDir, "claude-ran")
	stubScript := "#!/bin/sh\ntouch " + markerFile + "\nexec sh -c 'while :; do sleep 1; done'\n"
	stub := filepath.Join(binDir, "claude")
	if err := os.WriteFile(stub, []byte(stubScript), 0o755); err != nil {
		t.Fatalf("write claude stub: %v", err)
	}
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+origPath)

	client := newIsolatedTmuxClient(t)
	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() error = %v", err)
	}

	cwd := t.TempDir()
	windowID, err := client.SpawnAgent(ctx, session, agentruntime.Claude, "", "programmer", "orcha-vcp", "", "", "spawn agent", cwd, agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	// SpawnAgent must return a tmux window ID (@N), not a display name.
	if !strings.HasPrefix(windowID, "@") {
		t.Fatalf("SpawnAgent() windowID = %q, want @N format", windowID)
	}

	// The window must have been created with the correct display name.
	wantName := "[programmer] orcha-vcp spawn agent"
	windows, err := client.ListWindows(ctx, session)
	if err != nil {
		t.Fatalf("ListWindows() error = %v", err)
	}
	found := false
	for _, w := range windows {
		if w.Name == wantName {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ListWindows() missing %q: %+v", wantName, windows)
	}

	// Confirm the stub actually ran, not just any process named claude.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(markerFile); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("stub marker not created: claude stub was not executed (PATH may not have been inherited by tmux server)")
	}

	// Second call with the same inputs should surface ErrWindowExists and
	// return the existing window's @N ID.
	dupID, dupErr := client.SpawnAgent(ctx, session, agentruntime.Claude, "", "programmer", "orcha-vcp", "", "", "spawn agent", cwd, agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo)
	if !errors.Is(dupErr, ErrWindowExists) {
		t.Fatalf("SpawnAgent() duplicate err = %v, want ErrWindowExists", dupErr)
	}
	if dupID != windowID {
		t.Fatalf("SpawnAgent() duplicate windowID = %q, want %q (same window)", dupID, windowID)
	}

	// Targeting by the returned @N ID must work (this is the core regression test:
	// window names containing '[' break name-based targeting).
	if _, err := client.CapturePane(ctx, session, windowID, 5); err != nil {
		t.Fatalf("CapturePane() by window ID error = %v", err)
	}

	// Clean shutdown — KillWindow via the @N ID.
	if err := client.KillWindow(ctx, session, windowID); err != nil {
		t.Fatalf("KillWindow() error = %v", err)
	}
}

func TestSpawnAgentPassesEnvFlagsLexicographically(t *testing.T) {
	t.Parallel()

	var newWindowArgs []string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "list-windows" {
			return []byte(""), nil
		}
		if args[0] == "new-window" {
			newWindowArgs = append([]string(nil), args...)
			return []byte("@5\n"), nil
		}
		return nil, nil
	}))

	_, err := client.SpawnAgent(
		context.Background(),
		"sess", agentruntime.Claude, "", "programmer", "orcha-env", "", "", "env test", "/tmp",
		agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo,
		agentruntime.LaunchOptions{
			ClaudePermMode: agentruntime.ClaudePermissionYolo,
			Env:            map[string]string{"FOO": "bar", "BAZ": "qux"},
		},
	)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}

	// Find -e flags and assert they appear in lexicographic order before the command.
	var eFlags []string
	for i := 0; i < len(newWindowArgs)-1; i++ {
		if newWindowArgs[i] == "-e" {
			eFlags = append(eFlags, newWindowArgs[i+1])
			i++
		}
	}
	if len(eFlags) != 2 {
		t.Fatalf("expected 2 -e flags, got %v from args %v", eFlags, newWindowArgs)
	}
	if eFlags[0] != "BAZ=qux" || eFlags[1] != "FOO=bar" {
		t.Fatalf("-e flags = %v, want [BAZ=qux FOO=bar]", eFlags)
	}
	// Ensure -e flags appear before the final command argument.
	lastArg := newWindowArgs[len(newWindowArgs)-1]
	for i, a := range newWindowArgs {
		if a == "-e" && i > len(newWindowArgs)-3 {
			t.Fatalf("-e flag at index %d is not before the command (last arg index %d)", i, len(newWindowArgs)-1)
		}
		_ = lastArg
	}
}

func TestSpawnAgentNoEnvFlagsWhenEnvsEmpty(t *testing.T) {
	t.Parallel()

	var newWindowArgs []string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "list-windows" {
			return []byte(""), nil
		}
		if args[0] == "new-window" {
			newWindowArgs = append([]string(nil), args...)
			return []byte("@5\n"), nil
		}
		return nil, nil
	}))

	_, err := client.SpawnAgent(
		context.Background(),
		"sess", agentruntime.Claude, "", "programmer", "orcha-noenv", "", "", "no env", "/tmp",
		agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo,
	)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}

	for _, a := range newWindowArgs {
		if a == "-e" {
			t.Fatalf("unexpected -e flag in new-window args: %v", newWindowArgs)
		}
	}
}

func TestSpawnAgentRejectsInvalidEnvKey(t *testing.T) {
	t.Parallel()

	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "list-windows" {
			return []byte(""), nil
		}
		return []byte("@5\n"), nil
	}))

	for _, badKey := range []string{"my-var", "$VAR", "123KEY", ""} {
		_, err := client.SpawnAgent(
			context.Background(),
			"sess", agentruntime.Claude, "", "programmer", "orcha-badkey", "", "", "bad key", "/tmp",
			agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo,
			agentruntime.LaunchOptions{Env: map[string]string{badKey: "value"}},
		)
		if !errors.Is(err, ErrInvalidEnvKey) {
			t.Fatalf("SpawnAgent() with key %q: err = %v, want ErrInvalidEnvKey", badKey, err)
		}
	}
}

func TestSpawnAgentRejectsEnvValueWithNewline(t *testing.T) {
	t.Parallel()

	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "list-windows" {
			return []byte(""), nil
		}
		return []byte("@5\n"), nil
	}))

	for _, badVal := range []string{"line1\nline2", "line1\rline2"} {
		_, err := client.SpawnAgent(
			context.Background(),
			"sess", agentruntime.Claude, "", "programmer", "orcha-bval", "", "", "bad val", "/tmp",
			agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo,
			agentruntime.LaunchOptions{Env: map[string]string{"VALID_KEY": badVal}},
		)
		if !errors.Is(err, ErrEnvValueNewline) {
			t.Fatalf("SpawnAgent() with value %q: err = %v, want ErrEnvValueNewline", badVal, err)
		}
	}
}

// TestNewWindowEnvFlagsPositionedBeforePF verifies that when env vars are
// supplied, the -e flags appear in the new-window argv before -P -F.
func TestNewWindowEnvFlagsPositionedBeforePF(t *testing.T) {
	t.Parallel()

	var gotArgs []string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "list-windows" {
			return []byte(""), nil
		}
		gotArgs = append([]string(nil), args...)
		return []byte("@7\n"), nil
	}))

	_, err := client.NewWindow(context.Background(), "sess", "win", "/tmp", []string{"sh"}, map[string]string{
		"GIT_AUTHOR_EMAIL": "user@example.com",
		"BDD_ACTOR":        "user@example.com",
	})
	if err != nil {
		t.Fatalf("NewWindow() error = %v", err)
	}

	// Find positions of -e, -P, -F in the new-window sub-command args.
	var ePos, pPos int = -1, len(gotArgs)
	for i, a := range gotArgs {
		if a == "-e" && ePos == -1 {
			ePos = i
		}
		if a == "-P" && i < pPos {
			pPos = i
		}
	}
	if ePos == -1 {
		t.Fatal("no -e flag found in new-window argv")
	}
	if ePos >= pPos {
		t.Fatalf("-e at index %d is not before -P at index %d; argv=%v", ePos, pPos, gotArgs)
	}
}

// TestNewWindowNilEnvProducesNoEFlags verifies that nil env adds no -e flags.
func TestNewWindowNilEnvProducesNoEFlags(t *testing.T) {
	t.Parallel()

	var gotArgs []string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "list-windows" {
			return []byte(""), nil
		}
		gotArgs = append([]string(nil), args...)
		return []byte("@8\n"), nil
	}))

	if _, err := client.NewWindow(context.Background(), "sess", "win", "/tmp", []string{"sh"}, nil); err != nil {
		t.Fatalf("NewWindow() error = %v", err)
	}
	for _, a := range gotArgs {
		if a == "-e" {
			t.Fatalf("unexpected -e flag in new-window argv: %v", gotArgs)
		}
	}
}

// TestSpawnAgentOpencodeRegistersV2SentinelWithCorrelationID verifies the
// OpenCode capture registration path: the sentinel is the versioned v2 format
// carrying the correlation ID, launch cwd, model, pre-spawn baseline, and the
// DB path resolved under the agent's effective environment (here via the
// supported ORCHA_OPENCODE_DB_PATH override, so no CLI is executed).
func TestSpawnAgentOpencodeRegistersV2SentinelWithCorrelationID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var newWindowAt time.Time
	var markedWorkerPane bool
	client := New(
		WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			switch args[0] {
			case "list-windows":
				return []byte(""), nil
			case "new-window":
				newWindowAt = time.Now()
				if command := args[len(args)-1]; !strings.HasPrefix(command, "exec ") ||
					!strings.Contains(command, "'"+agentruntime.OpencodeWorkerCommand+"'") {
					t.Errorf("new-window command = %s, want the OpenCode worker supervisor", command)
				}
				return []byte("@9\n"), nil
			case "set-option":
				if slices.Equal(args, []string{"set-option", "-t", "@9", "-p", opencodeWorkerPaneOption, "1"}) {
					markedWorkerPane = true
				}
				return nil, nil
			default:
				return nil, nil
			}
		}),
		WithConversationCapture(root, store, nil),
	)

	const cwd = "/work/opencode"
	const dbPath = "/smoke/opencode.db"
	_, err = client.SpawnAgent(context.Background(), "sess", agentruntime.Opencode,
		"kickoff", "programmer", "orcha-oc", "Title", "Desc", "spawn", cwd,
		agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo,
		agentruntime.LaunchOptions{
			CorrelationID: "corr-spawn-1",
			Model:         "llamacoder/qwen3-coder-next",
			Env:           map[string]string{conversation.OpencodeDBPathEnvVar: dbPath},
		},
	)
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}

	if !markedWorkerPane {
		t.Error("OpenCode worker pane was not marked for liveness inspection")
	}

	captures, err := store.ListCaptures(context.Background())
	if err != nil {
		t.Fatalf("ListCaptures() error = %v", err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures = %+v, want exactly one", captures)
	}
	meta, ok := conversation.ParseOpencodeCaptureMeta(captures[0].LogfilePath)
	if !ok {
		t.Fatalf("capture path %q is not an opencode sentinel", captures[0].LogfilePath)
	}
	if meta.Version != 2 {
		t.Fatalf("sentinel version = %d, want 2", meta.Version)
	}
	if meta.CorrelationID != "corr-spawn-1" {
		t.Fatalf("correlation ID = %q", meta.CorrelationID)
	}
	if meta.Cwd != cwd {
		t.Fatalf("cwd = %q, want %q", meta.Cwd, cwd)
	}
	if meta.DBPath != dbPath {
		t.Fatalf("db path = %q, want %q (resolved under the agent env)", meta.DBPath, dbPath)
	}
	if meta.Model != "llamacoder/qwen3-coder-next" {
		t.Fatalf("model = %q", meta.Model)
	}
	baseline := time.UnixMilli(meta.BaselineMs)
	if baseline.After(newWindowAt) {
		t.Fatalf("baseline %v sampled after new-window at %v", baseline, newWindowAt)
	}
	if time.Since(baseline) > 30*time.Second {
		t.Fatalf("baseline %v is not recent", baseline)
	}
}

func TestSpawnAgentQuestionHook(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []agentruntime.Name{agentruntime.Claude, agentruntime.Codex} {
		var command string
		client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "new-window" {
				command = strings.Join(args, " ")
				return []byte("@42\n"), nil
			}
			return nil, nil
		}))
		client.EnableQuestionHook("/opt/bin/orcha", "127.0.0.1:9999")
		if _, err := client.SpawnAgent(context.Background(), "sess", runtimeName, "", "programmer", "orcha-1", "", "", "x", "/tmp", agentruntime.ClaudePermissionYolo, agentruntime.CodexPermissionYolo); err != nil {
			t.Fatalf("%s: SpawnAgent: %v", runtimeName, err)
		}
		for _, want := range []string{"--settings", "--session-id", "hook pretooluse", "AskUserQuestion", "ORCHA_WEB_ADDR=127.0.0.1:9999"} {
			if got := strings.Contains(command, want); got != (runtimeName == agentruntime.Claude) {
				t.Errorf("%s: command contains %q = %v; command: %s", runtimeName, want, got, command)
			}
		}
	}
}
