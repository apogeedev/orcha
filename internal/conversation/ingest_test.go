package conversation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIngesterPersistsOffsetAcrossRestart(t *testing.T) {
	root := t.TempDir()
	logfile := filepath.Join(root, "capture.log")
	if err := os.WriteFile(logfile, []byte("first \x1b[31mred\x1b[0m\n"), 0o644); err != nil {
		t.Fatalf("write logfile: %v", err)
	}

	ctx := context.Background()
	s1, err := Open(root)
	if err != nil {
		t.Fatalf("open first store: %v", err)
	}
	if _, err := s1.GetOrCreateConversation(ctx, "orcha-ingest", "title", "description"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := s1.RegisterCapture(ctx, "win-1", "orcha-ingest", logfile); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	runIngesterUntilRawLen(t, s1, "orcha-ingest", len("first \x1b[31mred\x1b[0m\n"))
	c1, err := s1.GetConversation(ctx, "orcha-ingest")
	if err != nil {
		t.Fatalf("get first conversation: %v", err)
	}
	if c1.RawHistory != "first \x1b[31mred\x1b[0m\n" {
		t.Fatalf("first raw_history = %q", c1.RawHistory)
	}
	if c1.PlainHistory != "first red\n" {
		t.Fatalf("first plain_history = %q", c1.PlainHistory)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	s2, err := Open(root)
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	defer s2.Close()

	runIngesterFor(t, s2, 50*time.Millisecond)
	c2, err := s2.GetConversation(ctx, "orcha-ingest")
	if err != nil {
		t.Fatalf("get second conversation: %v", err)
	}
	if c2.RawHistory != c1.RawHistory {
		t.Fatalf("raw_history duplicated after restart: %q", c2.RawHistory)
	}

	f, err := os.OpenFile(logfile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open logfile append: %v", err)
	}
	if _, err := f.WriteString("second\n"); err != nil {
		f.Close()
		t.Fatalf("append logfile: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close logfile append: %v", err)
	}

	runIngesterUntilRawLen(t, s2, "orcha-ingest", len(c1.RawHistory)+len("second\n"))
	c3, err := s2.GetConversation(ctx, "orcha-ingest")
	if err != nil {
		t.Fatalf("get third conversation: %v", err)
	}
	if c3.RawHistory != c1.RawHistory+"second\n" {
		t.Fatalf("raw_history after append = %q", c3.RawHistory)
	}

	captures, err := s2.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("list captures: %v", err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures len = %d", len(captures))
	}
	if captures[0].ByteOffset != int64(len(c3.RawHistory)) {
		t.Fatalf("byte_offset = %d, want %d", captures[0].ByteOffset, len(c3.RawHistory))
	}
}

// TestDrainOneSkipsClaimedCandidateViaIngesterPath is the regression test for
// orcha-xqpv: exercises the full production path (DrainOne → jsonlAdapterFor →
// claudeAdapter{store}) so the collision guard fires on the real reaper/ingester
// code path, not only via the DrainClaudeJSONL test helper.
func TestDrainOneSkipsClaimedCandidateViaIngesterPath(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/tmp/orcha-drainone-collision"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	ctx := context.Background()

	// Timeline: baseline(-3m) < fileY(-2m) < fileX(-1m, newest).
	// Without the claimed-candidate guard the mtime sort would pick file X
	// (capture A's already-resolved file) for capture B — the exact collision
	// described in orcha-xqpv. With the guard, file X is skipped and file Y wins.
	now := time.Now()
	baselineB := now.Add(-3 * time.Minute)
	mtimeY := now.Add(-2 * time.Minute)
	mtimeX := now.Add(-1 * time.Minute) // newest → old code would wrongly pick this

	// Write file Y first (capture B's legitimate transcript, older mtime).
	// firstTs ≥ baselineB so it is eligible for capture B's discovery.
	fileY := filepath.Join(projectDir, "session-b.jsonl")
	tsY := baselineB.Add(time.Second).UTC().Format(time.RFC3339Nano)
	contentY := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
		`{"type":"user","message":{"role":"user","content":"session B"}}`+"\n", cwd, tsY)
	if err := os.WriteFile(fileY, []byte(contentY), 0o644); err != nil {
		t.Fatalf("write fileY: %v", err)
	}
	if err := os.Chtimes(fileY, mtimeY, mtimeY); err != nil {
		t.Fatalf("chtimes fileY: %v", err)
	}

	// Write file X (capture A's transcript, newer mtime).
	// firstTs ≥ baselineB as well; only the collision guard (claimed by A) excludes it for B.
	fileX := filepath.Join(projectDir, "session-a.jsonl")
	tsX := baselineB.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	contentX := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
		`{"type":"user","message":{"role":"user","content":"session A"}}`+"\n", cwd, tsX)
	if err := os.WriteFile(fileX, []byte(contentX), 0o644); err != nil {
		t.Fatalf("write fileX: %v", err)
	}
	if err := os.Chtimes(fileX, mtimeX, mtimeX); err != nil {
		t.Fatalf("chtimes fileX: %v", err)
	}

	if _, err := store.GetOrCreateConversation(ctx, "orcha-drain-a", "title A", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation A: %v", err)
	}
	// Register capture A with the already-resolved path (not a sentinel).
	if err := store.RegisterCapture(ctx, "@A", "orcha-drain-a", fileX); err != nil {
		t.Fatalf("RegisterCapture A: %v", err)
	}

	if _, err := store.GetOrCreateConversation(ctx, "orcha-drain-b", "title B", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation B: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@B", "orcha-drain-b", ClaudeJSONLSentinel(cwd, baselineB)); err != nil {
		t.Fatalf("RegisterCapture B: %v", err)
	}

	captureB, err := store.GetCapture(ctx, "@B")
	if err != nil {
		t.Fatalf("GetCapture B: %v", err)
	}

	// DrainOne via the production ingester path must resolve B to file Y.
	if err := DrainOne(ctx, store, captureB); err != nil {
		t.Fatalf("DrainOne B: %v", err)
	}

	resolved, err := store.GetCapture(ctx, "@B")
	if err != nil {
		t.Fatalf("GetCapture B after drain: %v", err)
	}
	if resolved.LogfilePath != fileY {
		t.Fatalf("capture B resolved to %q, want %q (file X must be skipped as it belongs to capture A)",
			resolved.LogfilePath, fileY)
	}

	// Capture A must be undisturbed.
	captureA, err := store.GetCapture(ctx, "@A")
	if err != nil {
		t.Fatalf("GetCapture A: %v", err)
	}
	if captureA.LogfilePath != fileX {
		t.Fatalf("capture A logfile changed to %q, want %q", captureA.LogfilePath, fileX)
	}
}

func runIngesterUntilRawLen(t *testing.T, store *Store, cardID string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runIngesterFor(t, store, 20*time.Millisecond)
		c, err := store.GetConversation(context.Background(), cardID)
		if err != nil {
			t.Fatalf("get conversation: %v", err)
		}
		if len(c.RawHistory) >= want {
			return
		}
	}
	t.Fatalf("timed out waiting for raw_history length %d", want)
}

func runIngesterFor(t *testing.T, store *Store, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	err := NewIngester(store, time.Millisecond).Run(ctx)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ingester run: %v", err)
	}
}
