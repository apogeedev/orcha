package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnsureSessionAndListWindowsAgainstRealTmux(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	session := "orcha-test-ensure"

	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() error = %v", err)
	}

	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() second call error = %v", err)
	}

	has, err := client.HasSession(ctx, session)
	if err != nil {
		t.Fatalf("HasSession() error = %v", err)
	}
	if !has {
		t.Fatalf("HasSession() = false, want true")
	}

	windows, err := client.ListWindows(ctx, session)
	if err != nil {
		t.Fatalf("ListWindows() error = %v", err)
	}
	if len(windows) != 1 {
		t.Fatalf("ListWindows() len = %d, want 1", len(windows))
	}
	if !windows[0].Active {
		t.Fatalf("ListWindows()[0].Active = false, want true")
	}
}

func TestKillWindowIsIdempotent(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	session := "orcha-test-kill"

	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() error = %v", err)
	}

	if _, err := client.run(ctx, "new-window", "-t", sessionTarget(session), "-n", "extra"); err != nil {
		t.Fatalf("new-window error = %v", err)
	}

	windows, err := client.ListWindows(ctx, session)
	if err != nil {
		t.Fatalf("ListWindows() error = %v", err)
	}
	if len(windows) != 2 {
		t.Fatalf("ListWindows() len = %d, want 2", len(windows))
	}

	if err := client.KillWindow(ctx, session, "extra"); err != nil {
		t.Fatalf("KillWindow() error = %v", err)
	}

	if err := client.KillWindow(ctx, session, "extra"); err != nil {
		t.Fatalf("KillWindow() second call error = %v", err)
	}

	windows, err = client.ListWindows(ctx, session)
	if err != nil {
		t.Fatalf("ListWindows() after kill error = %v", err)
	}
	if len(windows) != 1 {
		t.Fatalf("ListWindows() after kill len = %d, want 1", len(windows))
	}
}

func TestListWindowsOnMissingSessionReturnsSentinel(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()

	_, err := client.ListWindows(ctx, "nope-does-not-exist")
	if !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("ListWindows() err = %v, want ErrSessionNotFound", err)
	}
}

func TestValidateNameRejectsSeparators(t *testing.T) {
	t.Parallel()

	client := New()
	ctx := context.Background()
	if _, err := client.HasSession(ctx, "bad:name"); err == nil {
		t.Fatalf("HasSession(bad:name) err = nil, want error")
	}
	if err := client.EnsureSession(ctx, " "); err == nil {
		t.Fatalf("EnsureSession(blank) err = nil, want error")
	}
}

func TestParseWindowsHandlesEmptyAndMalformed(t *testing.T) {
	t.Parallel()

	got, err := parseWindows([]byte(""))
	if err != nil {
		t.Fatalf("parseWindows(empty) err = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("parseWindows(empty) = %v, want []", got)
	}

	if _, err := parseWindows([]byte("@1\tnot-a-number\tname\t1\n")); err == nil {
		t.Fatalf("parseWindows(bad index) err = nil, want error")
	}
}

func TestExecRunnerWrapsStderr(t *testing.T) {
	t.Parallel()

	script := "#!/bin/sh\necho 'tmux rejected: no space' >&2\nexit 1\n"
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "faketmux")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	run := execRunner(scriptPath)
	_, err := run(context.Background(), "new-window", "-t", "orcha:0")
	if err == nil {
		t.Fatal("execRunner() err = nil, want error")
	}
	if !strings.Contains(err.Error(), "tmux rejected: no space") {
		t.Fatalf("execRunner() err = %q, want it to contain tmux stderr", err.Error())
	}
}

func newIsolatedTmuxClient(t *testing.T) *Client {
	t.Helper()

	binary, lookErr := exec.LookPath("tmux")
	if lookErr != nil {
		t.Skipf("tmux not installed: %v", lookErr)
	}

	dir, err := os.MkdirTemp("", "orcha-tmux-")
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

	return New(WithRunner(runner))
}
