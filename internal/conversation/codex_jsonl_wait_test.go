package conversation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// codexUserTurnLine builds a response_item/message/user event line with the
// given timestamp and text, matching the shape Codex writes to its rollout.
func codexUserTurnLine(ts, text string) string {
	return fmt.Sprintf(
		`{"type":"response_item","timestamp":%s,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%s}]}}`,
		jsonString(ts), jsonString(text),
	)
}

func codexAssistantTurnLine(ts, text string) string {
	return fmt.Sprintf(
		`{"type":"response_item","timestamp":%s,"payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":%s}]}}`,
		jsonString(ts), jsonString(text),
	)
}

// todayRolloutDir creates and returns today's ~/.codex/sessions/YYYY/MM/DD
// dir under root, mirroring discoverCodexRolloutFile's day-bucket layout.
func todayRolloutDir(t *testing.T, root string) string {
	t.Helper()
	day := time.Now().UTC()
	dir := filepath.Join(root, day.Format("2006"), day.Format("01"), day.Format("02"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir rollout dir: %v", err)
	}
	return dir
}

// TestWaitForCodexUserTurnFindsNewUserTurn is the end-to-end happy path: a
// rollout file matching cwd contains a user turn with the needle and a
// timestamp after baseline.
func TestWaitForCodexUserTurnFindsNewUserTurn(t *testing.T) {
	// Not parallel — mutates package-level codexSessionsRootOverride.
	root := t.TempDir()
	withSessionsRoot(t, root)

	cwd := "/work/orcha-happy-path"
	dir := todayRolloutDir(t, root)
	path := filepath.Join(dir, "rollout-happy.jsonl")
	writeRollout(t, path, cwd)

	baseline := time.Now()
	newTS := baseline.Add(50 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	appendRolloutLine(t, path, codexUserTurnLine(newTS, "codex-needle-happy"))

	ctx := context.Background()
	ok, err := WaitForCodexUserTurn(ctx, cwd, baseline, "codex-needle-happy", time.Second)
	if err != nil {
		t.Fatalf("WaitForCodexUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForCodexUserTurn() = false, want true: new user turn with needle must be found")
	}
}

// TestWaitForCodexUserTurnRejectsOldTimestamp is the regression test for
// acceptance criterion 3: a matching user event whose timestamp precedes
// baseline (e.g. left over from a prior prompt round) must NOT satisfy
// verification.
func TestWaitForCodexUserTurnRejectsOldTimestamp(t *testing.T) {
	// Not parallel — mutates package-level codexSessionsRootOverride.
	root := t.TempDir()
	withSessionsRoot(t, root)

	cwd := "/work/orcha-old-ts"
	dir := todayRolloutDir(t, root)
	path := filepath.Join(dir, "rollout-old.jsonl")
	writeRollout(t, path, cwd)

	baseline := time.Now()
	// Old user turn, well before baseline.
	oldTS := baseline.Add(-10 * time.Second).UTC().Format(time.RFC3339Nano)
	appendRolloutLine(t, path, codexUserTurnLine(oldTS, "codex-needle-stale"))
	// Bump the file's mtime past baseline via a newer unrelated event, so the
	// file isn't excluded purely by discoverCodexRolloutFile's mtime filter.
	newTS := baseline.Add(200 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	appendRolloutLine(t, path, codexAssistantTurnLine(newTS, "unrelated reply"))

	ctx := context.Background()
	ok, err := WaitForCodexUserTurn(ctx, cwd, baseline, "codex-needle-stale", 300*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForCodexUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForCodexUserTurn() = true, want false: stale user turn before baseline must not satisfy verification")
	}
}

// TestWaitForCodexUserTurnNoUserEventReturnsFalse verifies that when the
// prompt text shows up only outside a user turn (e.g. echoed by an assistant
// message), verification returns false rather than matching on text alone.
func TestWaitForCodexUserTurnNoUserEventReturnsFalse(t *testing.T) {
	// Not parallel — mutates package-level codexSessionsRootOverride.
	root := t.TempDir()
	withSessionsRoot(t, root)

	cwd := "/work/orcha-no-user-event"
	dir := todayRolloutDir(t, root)
	path := filepath.Join(dir, "rollout-noturn.jsonl")
	writeRollout(t, path, cwd)

	baseline := time.Now()
	newTS := baseline.Add(50 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	appendRolloutLine(t, path, codexAssistantTurnLine(newTS, "codex-needle-echoed"))

	ctx := context.Background()
	ok, err := WaitForCodexUserTurn(ctx, cwd, baseline, "codex-needle-echoed", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForCodexUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForCodexUserTurn() = true, want false: needle in a non-user event must not satisfy verification")
	}
}

// TestWaitForCodexUserTurnMissingRolloutIsRetryableNotError is the regression
// test for acceptance criterion 5: a rollout file that does not exist yet
// (normal pre-first-write race) must return (false, nil), not an error.
func TestWaitForCodexUserTurnMissingRolloutIsRetryableNotError(t *testing.T) {
	// Not parallel — mutates package-level codexSessionsRootOverride.
	root := t.TempDir()
	withSessionsRoot(t, root)

	ctx := context.Background()
	ok, err := WaitForCodexUserTurn(ctx, "/work/never-appears", time.Now(), "anything", 150*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForCodexUserTurn() error = %v, want nil for missing rollout", err)
	}
	if ok {
		t.Fatal("WaitForCodexUserTurn() = true, want false for missing rollout")
	}
}

// TestWaitForCodexUserTurnEventuallyFindsLateRollout verifies that
// WaitForCodexUserTurn re-runs discovery on each poll: the rollout file does
// not exist at call time and is written shortly after, while the deadline is
// still open.
func TestWaitForCodexUserTurnEventuallyFindsLateRollout(t *testing.T) {
	// Not parallel — mutates package-level codexSessionsRootOverride.
	root := t.TempDir()
	withSessionsRoot(t, root)

	cwd := "/work/orcha-late-rollout"
	dir := todayRolloutDir(t, root)
	path := filepath.Join(dir, "rollout-late.jsonl")

	baseline := time.Now()

	go func() {
		time.Sleep(75 * time.Millisecond)
		writeRollout(t, path, cwd)
		newTS := time.Now().UTC().Format(time.RFC3339Nano)
		appendRolloutLine(t, path, codexUserTurnLine(newTS, "codex-needle-late"))
	}()

	ctx := context.Background()
	ok, err := WaitForCodexUserTurn(ctx, cwd, baseline, "codex-needle-late", 2*time.Second)
	if err != nil {
		t.Fatalf("WaitForCodexUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForCodexUserTurn() = false, want true: verifier must re-discover a rollout written after the call started")
	}
}

// TestWaitForCodexUserTurnResumedSessionMatchesByCwd verifies that when
// multiple rollout files exist, the verifier finds the user turn in the one
// whose session_meta.payload.cwd matches the worktree, ignoring a
// differently-cwd'd rollout even if it also contains a matching needle.
func TestWaitForCodexUserTurnResumedSessionMatchesByCwd(t *testing.T) {
	// Not parallel — mutates package-level codexSessionsRootOverride.
	root := t.TempDir()
	withSessionsRoot(t, root)

	wantCwd := "/work/orcha-resumed"
	otherCwd := "/work/orcha-other"
	dir := todayRolloutDir(t, root)

	baseline := time.Now()
	newTS := baseline.Add(50 * time.Millisecond).UTC().Format(time.RFC3339Nano)

	otherPath := filepath.Join(dir, "rollout-other-cwd.jsonl")
	writeRollout(t, otherPath, otherCwd)
	appendRolloutLine(t, otherPath, codexUserTurnLine(newTS, "codex-needle-resumed"))

	wantPath := filepath.Join(dir, "rollout-resumed.jsonl")
	writeRollout(t, wantPath, wantCwd)
	appendRolloutLine(t, wantPath, codexUserTurnLine(newTS, "codex-needle-resumed"))

	ctx := context.Background()
	ok, err := WaitForCodexUserTurn(ctx, wantCwd, baseline, "codex-needle-resumed", time.Second)
	if err != nil {
		t.Fatalf("WaitForCodexUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForCodexUserTurn() = false, want true: must find the turn in the cwd-matching rollout")
	}
}

// TestWaitForCodexUserTurnRespectsContextCancel verifies prompt return on
// context cancellation rather than waiting for the full deadline.
func TestWaitForCodexUserTurnRespectsContextCancel(t *testing.T) {
	// Not parallel — mutates package-level codexSessionsRootOverride.
	root := t.TempDir()
	withSessionsRoot(t, root)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	ok, err := WaitForCodexUserTurn(ctx, "/work/never-appears-cancel", time.Now(), "never-matches", 5*time.Second)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("WaitForCodexUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForCodexUserTurn() = true, want false on context cancel")
	}
	if elapsed >= time.Second {
		t.Fatalf("did not return promptly on context cancel: elapsed %v", elapsed)
	}
}
