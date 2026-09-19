package directorsess

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"orcha/internal/tmux"
)

// TestDirectorEnv_StampsBDDActorInSpawnedWindow is the acceptance-required
// regression test for the ask_user_email launch path: it exercises directorEnv
// (the function Spawn uses to build the tmux window's environment) end to end
// against a real tmux window and a real bdd workspace, confirming that a card
// created by an agent running inside that window is attributed to the
// configured actor via bdd's BDD_ACTOR precedence (not the retired
// BEADS_ACTOR). This is the integration seam the pure directorEnv unit test
// (TestDirectorEnv) does not cover.
func TestDirectorEnv_StampsBDDActorInSpawnedWindow(t *testing.T) {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skipf("tmux not installed: %v", err)
	}
	bddBin, err := exec.LookPath("bdd")
	if err != nil {
		t.Skipf("bdd not installed: %v", err)
	}

	workspaceDir := t.TempDir()
	if out, err := exec.Command(bddBin, "init", workspaceDir).CombinedOutput(); err != nil {
		t.Fatalf("bdd init: %v\n%s", err, out)
	}

	socketDir, err := os.MkdirTemp("", "orcha-actor-stamp-tmux-")
	if err != nil {
		t.Fatalf("mkdir temp socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "s")

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		full := append([]string{"-S", socket}, args...)
		cmd := exec.CommandContext(ctx, tmuxBin, full...)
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

	client := tmux.New(tmux.WithRunner(runner))
	ctx := context.Background()
	session := "orcha-actor-stamp-test"
	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	const actorEmail = "director@example.com"
	doneFile := filepath.Join(workspaceDir, "card.json")
	// Simulates an agent process launched inside the director tmux window
	// (e.g. `bdd create ...`) inheriting the window's environment, the same
	// way ask_user_email-triggered card creation would.
	script := bddBin + " -C " + workspaceDir + " create actor-stamp-check --json > " + doneFile + " 2>&1"

	env := directorEnv(actorEmail, "")
	if _, err := client.NewWindow(ctx, session, "actor-stamp", workspaceDir, []string{"/bin/sh", "-c", script}, env); err != nil {
		t.Fatalf("NewWindow: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var data []byte
	for time.Now().Before(deadline) {
		data, err = os.ReadFile(doneFile)
		if err == nil && len(data) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(data) == 0 {
		t.Fatalf("bdd create did not produce output in time (last read err: %v)", err)
	}

	var card struct {
		CreatedBy string `json:"created_by"`
	}
	if err := json.Unmarshal(data, &card); err != nil {
		t.Fatalf("unmarshal bdd create output %q: %v", data, err)
	}
	if card.CreatedBy != actorEmail {
		t.Errorf("card created_by = %q, want %q (BDD_ACTOR from directorEnv was not honored)", card.CreatedBy, actorEmail)
	}
}
