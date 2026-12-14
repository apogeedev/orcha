package directorsess

import (
	"context"
	"testing"
	"time"

	"orcha/internal/tmux"
)

// userRowTime returns the creation time of the session's only message.
func userRowTime(t *testing.T, store *Store, sessionID string) time.Time {
	t.Helper()
	msgs, err := store.Messages(context.Background(), sessionID, 0, 10)
	if err != nil || len(msgs) != 1 || msgs[0].Type != "user" {
		t.Fatalf("messages = %+v, err = %v, want one user row", msgs, err)
	}
	return msgs[0].CreatedAt
}

// TestUserRowsAreTimestampedBeforeDelivery covers the paths that save the user
// row after the prompt was delivered: an error logged during delivery must
// still sort after its prompt.
func TestUserRowsAreTimestampedBeforeDelivery(t *testing.T) {
	ctx := context.Background()

	// recordFirst wraps fr so the first tmux call named cmd stores its time.
	recordFirst := func(fr *fakeRunner, cmd string, at *time.Time) *tmux.Client {
		return tmux.New(tmux.WithRunner(func(ctx context.Context, args ...string) ([]byte, error) {
			if args[0] == cmd && at.IsZero() {
				*at = time.Now()
			}
			return fr.run(ctx, args...)
		}))
	}

	t.Run("SendPrompt", func(t *testing.T) {
		store := openTestStoreRT(t)
		rt := makeRuntimeWithFake(t, store, newFakeRunner(map[string]string{"send-keys": ""}))
		sess, err := store.Create(ctx, "claude", false, "test", "@order1")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetClaudeSessionID(ctx, sess.ID, "00000000-0000-0000-0000-000000000001"); err != nil {
			t.Fatal(err)
		}
		var verifiedAt time.Time
		rt.verifyClaudeSessionUserTurnFn = func(context.Context, string, string, time.Time, string, time.Duration) (bool, error) {
			verifiedAt = time.Now()
			return true, nil
		}
		start := time.Now()
		if err := rt.SendPrompt(ctx, sess.ID, "follow up", false); err != nil {
			t.Fatal(err)
		}
		if at := userRowTime(t, store, sess.ID); at.Before(start) || !at.Before(verifiedAt) {
			t.Errorf("user row at %v, want between %v and %v", at, start, verifiedAt)
		}
	})

	t.Run("Codex launch kickoff", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{"new-window": "@order2", "send-keys": ""})
		rt := makeRuntimeWithFake(t, store, fr)
		var launchedAt time.Time
		rt.tmux = recordFirst(fr, "new-window", &launchedAt)
		sess, err := store.Create(ctx, "codex", false, "test", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Spawn(ctx, sess, "kickoff", false); err != nil {
			t.Fatal(err)
		}
		if at := userRowTime(t, store, sess.ID); at.After(launchedAt) {
			t.Errorf("user row at %v, want no later than launch at %v", at, launchedAt)
		}
	})

	t.Run("Codex plan kickoff", func(t *testing.T) {
		store := openTestStoreRT(t)
		fr := newFakeRunner(map[string]string{"new-window": "@order3", "send-keys": ""})
		fr.seqResp = map[string][]string{"capture-pane": {
			"Default mode", "Default mode", "Default mode",
			"Plan mode (shift+tab to cycle)", "Plan mode (shift+tab to cycle)", "[Pasted Content 11200 chars]", "", "",
		}}
		rt := makeRuntimeWithFake(t, store, fr)
		rt.planModePollInterval, rt.planModeAckWindow = time.Millisecond, time.Millisecond
		var pastedAt time.Time
		rt.tmux = recordFirst(fr, "paste-buffer", &pastedAt)
		sess, err := store.Create(ctx, "codex", false, "test", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Spawn(ctx, sess, "plan this", true); err != nil {
			t.Fatal(err)
		}
		if at := userRowTime(t, store, sess.ID); at.After(pastedAt) {
			t.Errorf("user row at %v, want no later than the paste at %v", at, pastedAt)
		}
	})
}
