// Integration tests for directorsess + real tmux.
//
// TestDirectorRuntimeBootWithArgvHostilePrompts: gated behind
// ORCHA_DIRECTORSESS_INTEGRATION=1. Exercises tmux argv construction; does not
// touch bdd.
//
// TestCodexDirectorBootSmoke_FakeCodex: NO env-var gate. Requires only tmux
// and go in PATH. Uses testdata/fakecodeX stub binary — the stub writes a
// marker file instead of running bdd create, so the test is fully isolated from
// the real bdd tracker and runs safely during ordinary `go test ./...`.
//
// To run all integration tests:
//
//	ORCHA_DIRECTORSESS_INTEGRATION=1 go test ./internal/directorsess/...
//
// To run the fake-codex smoke (no gate):
//
//	go test ./internal/directorsess/... -run TestCodexDirectorBootSmoke_FakeCodex

package directorsess

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"orcha/internal/tmux"
)

// newIsolatedTmuxClientWithSocket is like newIsolatedTmuxClientForInteg but also
// returns the binary path and socket path so the caller can inject extra env vars
// into sessions via `tmux set-environment`.
func newIsolatedTmuxClientWithSocket(t *testing.T) (client *tmux.Client, binary, socket string) {
	t.Helper()

	binary, lookErr := exec.LookPath("tmux")
	if lookErr != nil {
		t.Skipf("tmux not installed: %v", lookErr)
	}

	dir, err := os.MkdirTemp("", "orcha-directorsess-integ-")
	if err != nil {
		t.Fatalf("mkdir temp socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket = filepath.Join(dir, "s")

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		full := append([]string{"-S", socket}, args...)
		cmd := exec.CommandContext(ctx, binary, full...)
		out, err := cmd.Output()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && len(exitErr.Stderr) == 0 {
				exitErr.Stderr = out
			}
			return out, err
		}
		return out, nil
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = runner(ctx, "kill-server")
	})

	return tmux.New(tmux.WithRunner(runner)), binary, socket
}

// newIsolatedTmuxClientForInteg creates a tmux.Client using an isolated socket,
// mirroring the pattern from internal/tmux/tmux_test.go:150 (newIsolatedTmuxClient).
// Skips the test if tmux is not installed.
func newIsolatedTmuxClientForInteg(t *testing.T) *tmux.Client {
	t.Helper()

	binary, lookErr := exec.LookPath("tmux")
	if lookErr != nil {
		t.Skipf("tmux not installed: %v", lookErr)
	}

	dir, err := os.MkdirTemp("", "orcha-directorsess-integ-")
	if err != nil {
		t.Fatalf("mkdir temp socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		full := append([]string{"-S", socket}, args...)
		cmd := exec.CommandContext(ctx, binary, full...)
		out, err := cmd.Output()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && len(exitErr.Stderr) == 0 {
				exitErr.Stderr = out
			}
			return out, err
		}
		return out, nil
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = runner(ctx, "kill-server")
	})

	return tmux.New(tmux.WithRunner(runner))
}

// TestDirectorRuntimeBootWithArgvHostilePrompts verifies that directorsess.Runtime
// can deliver an argv-hostile kickoff prompt (first character is '-') through a real
// tmux.Client without tmux rejecting the send-keys call with "invalid flag".
//
// This test exercises the seam between directorsess.Runtime and tmux.Client that
// fakeTmux unit tests cannot cover: the actual tmux send-keys argv construction.
// It is the regression test for the 2026-05-10 incident (orcha-kxxn) where a
// kickoff prompt starting with '-' triggered "invalid flag" in tmux.
func TestDirectorRuntimeBootWithArgvHostilePrompts(t *testing.T) {
	if os.Getenv("ORCHA_DIRECTORSESS_INTEGRATION") != "1" {
		t.Skip("set ORCHA_DIRECTORSESS_INTEGRATION=1 to run integration tests")
	}

	payloads := []struct {
		name   string
		prompt string
	}{
		{"leading-dash", "- can you check ready cards on completion?"},
		{"double-dash", "-- list the open issues"},
		{"dash-l", "-l show me the task details"},
	}

	for _, tc := range payloads {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := newIsolatedTmuxClientForInteg(t)
			ctx := context.Background()

			const tmuxSession = "orcha-integ-director"
			if err := client.EnsureSession(ctx, tmuxSession); err != nil {
				t.Fatalf("EnsureSession: %v", err)
			}

			store := openTestStoreRT(t)
			projectDir := t.TempDir()
			makeDirectorPromptFile(t, projectDir)

			reg := makeRegistry(t)
			rt := NewRuntime(store, client, reg, tmuxSession, projectDir, "", nil)
			// Skip banner polling — we don't have a real claude TUI running.
			rt.readyFn = func(_ context.Context, _ string) error { return nil }

			sess, err := store.Create(ctx, "claude", false, "integration-test", "")
			if err != nil {
				t.Fatalf("store.Create: %v", err)
			}

			if err := rt.Spawn(ctx, sess, tc.prompt, false); err != nil {
				t.Fatalf("Spawn(%q) error = %v; want nil — tmux rejected the argv-hostile prompt", tc.prompt, err)
			}
		})
	}
}

// injectEnvIntoTmuxSession injects env vars into a named tmux session via
// `tmux set-environment`. Isolated tmux panes start a fresh shell that does
// not inherit the test process's env (e.g. PATH, ORCHA_SMOKE_MARKER_FILE).
// Call this after EnsureSession.
func injectEnvIntoTmuxSession(t *testing.T, binary, socket, session string, vars map[string]string) {
	t.Helper()
	ctx := context.Background()
	for k, v := range vars {
		if v == "" {
			continue
		}
		args := []string{"-S", socket, "set-environment", "-t", session, k, v}
		cmd := exec.CommandContext(ctx, binary, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Logf("set-environment %s: %v (%s)", k, err, out)
		}
	}
}

// buildFakeCodexBinary compiles testdata/fakecodeX into a binary named "codex"
// in a fresh temp directory and returns that directory. Prepend the directory to
// PATH before creating the isolated tmux so the fake binary takes precedence.
func buildFakeCodexBinary(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go toolchain not in PATH (%v) — cannot build fake codex", err)
	}

	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "codex")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, ".")
	cmd.Dir = filepath.Join("testdata", "fakecodeX")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake codex: %v\n%s", err, out)
	}
	return binDir
}

// TestCodexDirectorBootSmoke_FakeCodex validates codex director spawn plumbing
// end-to-end using testdata/fakecodeX — a stub "codex" binary that writes a
// marker file instead of running real bdd commands.
//
// The stub parses the kickoff argument delivered by spawnCodex, extracts the
// "bdd create" line from the user-kickoff section (after the "\n\n---\n\n"
// separator), and writes it to a temp file. The test polls the file, proving:
//
//	(a) Spawn completes without ErrRuntimeUnsupported (AC1); and
//	(b) the kickoff was delivered in argv with the separator intact and the
//	    command line correctly extracted (AC2 plumbing).
//
// No bdd tracker is touched: the test is fully isolated and runs during ordinary
// `go test ./...` without any env-var gate. Requires only tmux and go in PATH.
func TestCodexDirectorBootSmoke_FakeCodex(t *testing.T) {
	// Build the stub before modifying PATH so the build uses the normal toolchain.
	fakeCodexDir := buildFakeCodexBinary(t)

	// Prepend the stub directory so the isolated tmux pane sees "codex".
	// t.Setenv restores PATH after the test.
	t.Setenv("PATH", fakeCodexDir+":"+os.Getenv("PATH"))

	// newIsolatedTmuxClientWithSocket skips if tmux is not installed.
	// Returns the binary/socket so we can inject env vars into the session.
	client, tmuxBin, tmuxSocket := newIsolatedTmuxClientWithSocket(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	store := openTestStoreRT(t)
	reg := makeRegistry(t)
	projectDir := t.TempDir()

	const tmuxSession = "orcha-codex-fakecodeX-smoke"
	if err := client.EnsureSession(ctx, tmuxSession); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	// markerFile is written by fakecodeX when it successfully extracts the
	// "bdd create" line from the kickoff — proving AC2 plumbing without touching
	// the real bdd tracker. t.TempDir() is auto-cleaned by the test runner.
	markerFile := filepath.Join(t.TempDir(), "smoke-marker")

	injectEnvIntoTmuxSession(t, tmuxBin, tmuxSocket, tmuxSession, map[string]string{
		"PATH":                    os.Getenv("PATH"),
		"ORCHA_SMOKE_MARKER_FILE": markerFile,
	})

	rt := NewRuntime(store, client, reg, tmuxSession, projectDir, "", nil)

	sess, err := store.Create(ctx, "codex", false, "codex-director-fake-smoke", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	kickoff := fmt.Sprintf(
		"You are the Director. Your only deliverable is one bdd card.\n"+
			"Run exactly this command and nothing else:\n"+
			"  bdd create --title=\"codex-fake-smoke-%s\" --type=task --priority=4\n"+
			"After bdd create succeeds, output the card ID and stop.",
		sess.ID,
	)

	// AC1: Spawn must not return ErrRuntimeUnsupported for codex-family agents.
	if err := rt.Spawn(ctx, sess, kickoff, false); err != nil {
		t.Fatalf("Spawn codex director (AC1 FAIL — ErrRuntimeUnsupported or boot error): %v", err)
	}
	t.Logf("fake codex director session spawned (id=%s)", sess.ID)

	// AC2 plumbing: poll until fakecodeX writes the marker file, proving the
	// kickoff was delivered in argv, the separator was present, and the bdd create
	// line was extracted correctly.
	const (
		pollInterval = 2 * time.Second
		pollTimeout  = 60 * time.Second
	)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	deadline := time.Now().Add(pollTimeout)

	for {
		select {
		case <-ctx.Done():
			t.Fatalf("context expired before fakecodeX wrote marker — kickoff plumbing broken")
		case <-ticker.C:
		}

		if _, statErr := os.Stat(markerFile); statErr == nil {
			content, _ := os.ReadFile(markerFile)
			t.Logf("AC2 PASS: fakecodeX wrote marker, extracted command: %s", strings.TrimSpace(string(content)))
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("AC2 FAIL: fakecodeX did not write marker within %s — kickoff not delivered or parsing broken", pollTimeout)
		}
	}
}
