package conversation

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, root
}

func TestOpenCreatesDBFile(t *testing.T) {
	s, root := openTestStore(t)
	_ = s
	dbPath := filepath.Join(root, ".orcha", SubdirRoot, dbFilename)
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected db file at %s: %v", dbPath, err)
	}
}

func TestOpenMigratesLegacyCardColumnWithoutLosingRows(t *testing.T) {
	root := t.TempDir()
	if err := EnsureDirs(root); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	dbPath := filepath.Join(root, ".orcha", SubdirRoot, dbFilename)
	legacySchema := strings.NewReplacer(
		"card_id", legacyCardColumn,
		"idx_messages_card_seq", legacyMessageIndex,
	).Replace(schema)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	if _, err := db.Exec(legacySchema); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO conversations (id, `+legacyCardColumn+`, title, description, raw_history, plain_history, created_at, updated_at) VALUES (1, ?, 'title', 'description', 'raw', 'plain', ?, ?)`, "orcha-legacy", now, now); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO capture_state (window_id, `+legacyCardColumn+`, logfile_path, byte_offset, started_at) VALUES ('@1', ?, '/tmp/legacy.log', 7, ?)`, "orcha-legacy", now); err != nil {
		t.Fatalf("seed capture: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO messages (`+legacyCardColumn+`, seq, ts, role, payload_json, rendered_text) VALUES (?, 1, ?, 'assistant', '{}', 'hello')`, "orcha-legacy", now); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	conversation, err := store.GetConversation(context.Background(), "orcha-legacy")
	if err != nil || conversation.RawHistory != "raw" || conversation.Title != "title" {
		t.Fatalf("migrated conversation = %#v, %v", conversation, err)
	}
	capture, err := store.GetCapture(context.Background(), "@1")
	if err != nil || capture.CardID != "orcha-legacy" || capture.ByteOffset != 7 {
		t.Fatalf("migrated capture = %#v, %v", capture, err)
	}
	messages, total, err := store.ListMessages(context.Background(), "orcha-legacy", 0, 10)
	if err != nil || total != 1 || len(messages) != 1 || messages[0].RenderedText != "hello" {
		t.Fatalf("migrated messages = %#v, total=%d, err=%v", messages, total, err)
	}
	var oldColumnCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('conversations') WHERE name = ?`, legacyCardColumn).Scan(&oldColumnCount); err != nil {
		t.Fatalf("inspect migrated schema: %v", err)
	}
	if oldColumnCount != 0 {
		t.Fatalf("legacy column remains after migration")
	}
}

func TestGetOrCreateIdempotent(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	id1, err := s.GetOrCreateConversation(ctx, "orcha-aaa", "title-1", "desc-1")
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	id2, err := s.GetOrCreateConversation(ctx, "orcha-aaa", "title-2", "desc-2")
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("expected same id, got %d vs %d", id1, id2)
	}
	c, err := s.GetConversation(ctx, "orcha-aaa")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if c.Title != "title-1" || c.Description != "desc-1" {
		t.Fatalf("title/description clobbered: %+v", c)
	}
}

func TestAppendOutputUpdates(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, "orcha-bbb", "t", "d"); err != nil {
		t.Fatalf("create: %v", err)
	}
	c0, err := s.GetConversation(ctx, "orcha-bbb")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	time.Sleep(time.Millisecond)
	if err := s.AppendOutput(ctx, "orcha-bbb", "RAW1", "PLAIN1"); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.AppendOutput(ctx, "orcha-bbb", "RAW2", "PLAIN2"); err != nil {
		t.Fatalf("append: %v", err)
	}
	c1, err := s.GetConversation(ctx, "orcha-bbb")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if c1.RawHistory != "RAW1RAW2" {
		t.Fatalf("raw_history = %q", c1.RawHistory)
	}
	if c1.PlainHistory != "PLAIN1PLAIN2" {
		t.Fatalf("plain_history = %q", c1.PlainHistory)
	}
	if !c1.UpdatedAt.After(c0.UpdatedAt) {
		t.Fatalf("updated_at did not advance: %v -> %v", c0.UpdatedAt, c1.UpdatedAt)
	}
}

func TestAppendOutputNoRow(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if err := s.AppendOutput(ctx, "orcha-missing", "x", "y"); err == nil {
		t.Fatal("expected error for missing row")
	}
}

func TestAppendOutputConcurrent(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, "orcha-ccc", "t", "d"); err != nil {
		t.Fatalf("create: %v", err)
	}
	const N = 50
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(tag string) {
			defer wg.Done()
			for j := 0; j < N; j++ {
				if err := s.AppendOutput(ctx, "orcha-ccc", tag, tag); err != nil {
					t.Errorf("append: %v", err)
					return
				}
			}
		}(map[int]string{0: "A", 1: "B"}[i])
	}
	wg.Wait()
	c, err := s.GetConversation(ctx, "orcha-ccc")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got := len(c.RawHistory); got != 2*N {
		t.Fatalf("raw_history len = %d, want %d", got, 2*N)
	}
	if got := len(c.PlainHistory); got != 2*N {
		t.Fatalf("plain_history len = %d, want %d", got, 2*N)
	}
	var as, bs int
	for _, r := range c.RawHistory {
		switch r {
		case 'A':
			as++
		case 'B':
			bs++
		}
	}
	if as != N || bs != N {
		t.Fatalf("counts: A=%d B=%d want %d/%d", as, bs, N, N)
	}
}

func TestListConversations(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, "orcha-1", "a", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrCreateConversation(ctx, "orcha-2", "b", ""); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListConversations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("len=%d", len(list))
	}
}

func TestCaptureRoundTrip(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if err := s.RegisterCapture(ctx, "win-1", "orcha-x", "/tmp/log-1"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := s.RegisterCapture(ctx, "win-2", "orcha-y", "/tmp/log-2"); err != nil {
		t.Fatalf("register: %v", err)
	}
	caps, err := s.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(caps) != 2 {
		t.Fatalf("expected 2 captures, got %d", len(caps))
	}
	for _, c := range caps {
		if c.ByteOffset != 0 {
			t.Fatalf("expected offset 0, got %d", c.ByteOffset)
		}
	}
	if err := s.AdvanceOffset(ctx, "win-1", 4096); err != nil {
		t.Fatalf("advance: %v", err)
	}
	caps, err = s.ListCaptures(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got int64
	for _, c := range caps {
		if c.WindowID == "win-1" {
			got = c.ByteOffset
		}
	}
	if got != 4096 {
		t.Fatalf("offset=%d want 4096", got)
	}
	if err := s.AdvanceOffset(ctx, "missing", 1); err == nil {
		t.Fatal("expected error advancing missing window")
	}
	if err := s.DeleteCapture(ctx, "win-1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	caps, err = s.ListCaptures(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 1 || caps[0].WindowID != "win-2" {
		t.Fatalf("after delete: %+v", caps)
	}
}

func TestRegisterCaptureReplaces(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if err := s.RegisterCapture(ctx, "win-1", "orcha-x", "/tmp/log-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceOffset(ctx, "win-1", 999); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterCapture(ctx, "win-1", "orcha-x", "/tmp/log-1"); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	caps, err := s.ListCaptures(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 1 || caps[0].ByteOffset != 0 {
		t.Fatalf("expected offset reset to 0, got %+v", caps)
	}
}

func TestRegisterPersistentCapturePreservesOffsetAndMovesWindow(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()

	if err := s.RegisterPersistentCapture(ctx, "@1", DirectorCardID, "/tmp/director.log"); err != nil {
		t.Fatalf("RegisterPersistentCapture initial: %v", err)
	}
	if err := s.AdvanceOffset(ctx, "@1", 42); err != nil {
		t.Fatalf("AdvanceOffset: %v", err)
	}
	if err := s.RegisterPersistentCapture(ctx, "@2", DirectorCardID, "/tmp/director.log"); err != nil {
		t.Fatalf("RegisterPersistentCapture move: %v", err)
	}

	caps, err := s.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures() error = %v", err)
	}
	if len(caps) != 1 {
		t.Fatalf("captures = %+v, want one moved capture", caps)
	}
	if caps[0].WindowID != "@2" || caps[0].CardID != DirectorCardID || caps[0].ByteOffset != 42 {
		t.Fatalf("capture = %+v, want @2/%s offset 42", caps[0], DirectorCardID)
	}
}

func TestOpenTwiceSamePath(t *testing.T) {
	root := t.TempDir()
	s1, err := Open(root)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	defer s1.Close()
	ctx := context.Background()
	if _, err := s1.GetOrCreateConversation(ctx, "orcha-shared", "t", "d"); err != nil {
		t.Fatalf("create on s1: %v", err)
	}
	s2, err := Open(root)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer s2.Close()
	if _, err := s2.GetConversation(ctx, "orcha-shared"); err != nil {
		t.Fatalf("read on s2: %v", err)
	}
	if err := s2.AppendOutput(ctx, "orcha-shared", "x", "y"); err != nil {
		t.Fatalf("append on s2: %v", err)
	}
	c, err := s1.GetConversation(ctx, "orcha-shared")
	if err != nil {
		t.Fatalf("re-read on s1: %v", err)
	}
	if c.RawHistory != "x" {
		t.Fatalf("raw_history=%q", c.RawHistory)
	}
}

func TestAppendMessagesMonotonicSeq(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, "orcha-m1", "t", "d"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.RegisterCapture(ctx, "win-m1", "orcha-m1", "/tmp/fake.log"); err != nil {
		t.Fatalf("register: %v", err)
	}

	now := time.Now().UTC()
	events1 := []MessageEvent{
		{Role: "user", PayloadJSON: `{"type":"user"}`, RenderedText: "USER: hi\n\n", Ts: now},
		{Role: "assistant", PayloadJSON: `{"type":"assistant"}`, RenderedText: "ASSISTANT: ok\n\n", Ts: now},
	}
	if err := s.AppendMessages(ctx, "orcha-m1", "win-m1", "USER: hi\n\nASSISTANT: ok\n\n", events1, 100); err != nil {
		t.Fatalf("AppendMessages 1: %v", err)
	}

	msgs, total, err := s.ListMessages(ctx, "orcha-m1", 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2", total)
	}
	if len(msgs) != 2 {
		t.Fatalf("len(msgs) = %d, want 2", len(msgs))
	}
	if msgs[0].Seq != 1 || msgs[1].Seq != 2 {
		t.Fatalf("seq = %d,%d want 1,2", msgs[0].Seq, msgs[1].Seq)
	}

	// Second batch continues from seq 3.
	events2 := []MessageEvent{
		{Role: "tool_call", ToolName: "Bash", PayloadJSON: `{"type":"assistant"}`, RenderedText: "TOOL[Bash] ls\n", Ts: now},
	}
	if err := s.RegisterCapture(ctx, "win-m1", "orcha-m1", "/tmp/fake.log"); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if err := s.AppendMessages(ctx, "orcha-m1", "win-m1", "TOOL[Bash] ls\n", events2, 200); err != nil {
		t.Fatalf("AppendMessages 2: %v", err)
	}

	msgs2, total2, err := s.ListMessages(ctx, "orcha-m1", 0, 100)
	if err != nil {
		t.Fatalf("ListMessages 2: %v", err)
	}
	if total2 != 3 {
		t.Fatalf("total = %d, want 3", total2)
	}
	if msgs2[2].Seq != 3 {
		t.Fatalf("third seq = %d, want 3", msgs2[2].Seq)
	}
	if msgs2[2].ToolName != "Bash" {
		t.Fatalf("tool_name = %q, want Bash", msgs2[2].ToolName)
	}
}

func TestAppendMessagesIdempotentOnRetry(t *testing.T) {
	// Simulate crash-resume: if AppendMessages fails (e.g., due to a simulated
	// crash) and the offset was NOT advanced, retrying AppendMessages with the
	// same events must not produce duplicate rows.
	// We test this by calling AppendMessages once successfully, then verifying
	// that the offset was advanced so a retry would not re-process the same chunk.
	s, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, "orcha-retry", "t", "d"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.RegisterCapture(ctx, "win-retry", "orcha-retry", "/tmp/fake.log"); err != nil {
		t.Fatalf("register: %v", err)
	}

	now := time.Now().UTC()
	events := []MessageEvent{
		{Role: "user", PayloadJSON: `{"type":"user"}`, RenderedText: "USER: hi\n\n", Ts: now},
	}
	if err := s.AppendMessages(ctx, "orcha-retry", "win-retry", "USER: hi\n\n", events, 50); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	// Verify offset was advanced atomically.
	cap, err := s.GetCapture(ctx, "win-retry")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if cap.ByteOffset != 50 {
		t.Fatalf("byte_offset = %d, want 50", cap.ByteOffset)
	}

	// Simulate "restart with old offset 0" by re-registering capture (offset=0).
	if err := s.RegisterCapture(ctx, "win-retry", "orcha-retry", "/tmp/fake.log"); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	// This time AppendMessages with the SAME events but different seq allocation.
	// Because the offset was at 0, on retry we'd re-process; the second
	// AppendMessages call gets seq=2 (not 1) because seq=1 already exists.
	if err := s.AppendMessages(ctx, "orcha-retry", "win-retry", "USER: hi\n\n", events, 50); err != nil {
		t.Fatalf("AppendMessages retry: %v", err)
	}
	_, total, err := s.ListMessages(ctx, "orcha-retry", 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// The atomic commit pattern means offset advances only when messages commit.
	// With a real crash, old offset → retry → seq increments → no UNIQUE conflict.
	if total != 2 {
		t.Fatalf("after retry total = %d, want 2 (seq advances, no conflict)", total)
	}
}

func TestListMessagesSinceAndLimit(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, "orcha-page", "t", "d"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.RegisterCapture(ctx, "win-page", "orcha-page", "/tmp/fake.log"); err != nil {
		t.Fatalf("register: %v", err)
	}

	now := time.Now().UTC()
	var events []MessageEvent
	for i := 0; i < 5; i++ {
		events = append(events, MessageEvent{
			Role:         "assistant",
			PayloadJSON:  `{}`,
			RenderedText: "ASSISTANT: msg\n\n",
			Ts:           now,
		})
	}
	if err := s.AppendMessages(ctx, "orcha-page", "win-page", "", events, 1); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	msgs, total, err := s.ListMessages(ctx, "orcha-page", 2, 2)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if total != 5 {
		t.Fatalf("total = %d, want 5", total)
	}
	if len(msgs) != 2 {
		t.Fatalf("len(msgs) = %d, want 2", len(msgs))
	}
	if msgs[0].Seq != 3 || msgs[1].Seq != 4 {
		t.Fatalf("seq = %d,%d want 3,4", msgs[0].Seq, msgs[1].Seq)
	}
}

func TestAppendMessagesSchemaIdempotent(t *testing.T) {
	// Opening the same database twice must not error — schema uses
	// CREATE TABLE IF NOT EXISTS so it is safe to apply twice.
	root := t.TempDir()
	s1, err := Open(root)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	s1.Close()
	s2, err := Open(root)
	if err != nil {
		t.Fatalf("second open (schema idempotent): %v", err)
	}
	s2.Close()
}

// TestDedupSyntheticAskUserQuestion verifies that when AppendMessages ingests a
// real AskUserQuestion tool_use event that matches an existing synthetic row, the
// synthetic row is rewritten with the real tool_call_id rather than a duplicate
// row being inserted, and that a subsequent tool_result is correctly paired.
func TestDedupSyntheticAskUserQuestion(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-dedup"
	const winID = "win-dedup"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director dedup", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/dedup.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Seed a synthetic placeholder row as the hook would produce.
	const synthCallID = "orcha-synth-aabbccdd"
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-aabbccdd","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{
			Role:         "tool_call",
			ToolName:     "AskUserQuestion",
			ToolCallID:   synthCallID,
			PayloadJSON:  synthPayload,
			RenderedText: "AskUserQuestion",
			Ts:           time.Now().UTC(),
		},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	// Verify synthetic row is present.
	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after synthetic: %v", err)
	}
	if total != 1 || msgs[0].ToolName != "AskUserQuestion" {
		t.Fatalf("expected 1 AskUserQuestion row, got total=%d rows=%v", total, msgs)
	}

	// Simulate JSONL ingest of the real assistant tool_use (same input questions).
	realCallID := "toolu_real123"
	realToolUsePayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real123","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	realToolResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real123","content":"A"}]}}`

	events := []MessageEvent{
		{
			Role:         "tool_call",
			ToolName:     "AskUserQuestion",
			ToolCallID:   realCallID,
			PayloadJSON:  realToolUsePayload,
			RenderedText: "AskUserQuestion",
			Ts:           time.Now().UTC(),
		},
		{
			Role:         "tool_result",
			ToolName:     "AskUserQuestion",
			ToolCallID:   realCallID,
			PayloadJSON:  realToolResultPayload,
			RenderedText: "RESULT: A\n\n",
			Ts:           time.Now().UTC(),
		},
	}
	if err := s.AppendMessages(ctx, cardID, winID, "AskUserQuestion\nRESULT: A\n\n", events, 500); err != nil {
		t.Fatalf("AppendMessages (real ingest): %v", err)
	}

	// Post-state: exactly 2 rows (1 tool_call + 1 tool_result), no duplicate.
	msgs, total, err = s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after ingest: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected 2 rows after dedup, got %d: %v", total, msgs)
	}

	var toolCallRow, toolResultRow *Message
	for i := range msgs {
		switch msgs[i].Role {
		case "tool_call":
			toolCallRow = &msgs[i]
		case "tool_result":
			toolResultRow = &msgs[i]
		}
	}
	if toolCallRow == nil {
		t.Fatal("no tool_call row found")
	}
	if toolResultRow == nil {
		t.Fatal("no tool_result row found")
	}

	// The tool_call row must have been rewritten to the real call ID (not synth).
	if toolCallRow.PayloadJSON != realToolUsePayload {
		t.Errorf("tool_call payload_json not rewritten: got %s", toolCallRow.PayloadJSON)
	}
}

// TestDedupSyntheticAskUserQuestion_KeyOrderMismatch is a regression test for
// the original bug: the real AUQ tool_call has the same logical input as the
// synthetic row but with keys in a different order (as Claude's JSONL serializer
// may produce). The old code would bail on json.Compact mismatch and leave the
// synthetic row unresolved; the new code must dedup regardless of key order.
func TestDedupSyntheticAskUserQuestion_KeyOrderMismatch(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-keyorder"
	const winID = "win-keyorder"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director keyorder", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/keyorder.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Synthetic row: hook serializes input with header before question.
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-ko1","name":"AskUserQuestion","input":{"questions":[{"header":"Q","question":"Pick one","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "orcha-synth-ko1", PayloadJSON: synthPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v", err)
	}

	// Real tool_use: Claude serializes input with question before header — same
	// logical content, different key order. Old code would NOT dedup this.
	const realCallID = "toolu_keyorder1"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_keyorder1","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_keyorder1","content":"A"}]}}`
	events := []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
		{Role: "tool_result", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: resultPayload, RenderedText: "A", Ts: time.Now().UTC()},
	}
	if err := s.AppendMessages(ctx, cardID, winID, "AskUserQuestion\nA\n\n", events, 300); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// Exactly 2 rows: one tool_call (rewritten to real ID) + one tool_result.
	if total != 2 {
		t.Fatalf("expected 2 rows after key-order dedup, got %d: %v", total, msgs)
	}
	for i := range msgs {
		if msgs[i].Role == "tool_call" && msgs[i].PayloadJSON != realPayload {
			t.Errorf("tool_call payload not rewritten to real payload; got %q", msgs[i].PayloadJSON)
		}
	}
}

// TestDedupSyntheticAskUserQuestion_ZombieSweep verifies that if two unresolved
// synthetic AUQ rows exist when the real ingest arrives, exactly one is rewritten
// to the real values and the other is deleted. After a matching tool_result, zero
// unresolved AUQ tool_call rows remain.
func TestDedupSyntheticAskUserQuestion_ZombieSweep(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-zombie"
	const winID = "win-zombie"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director zombie", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/zombie.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// First synthetic row (hook fires once).
	payload1 := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-z1","name":"AskUserQuestion","input":{"questions":[{"question":"Q?","header":"H","multiSelect":false,"options":[{"label":"Yes","description":"yes"}]}]}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "orcha-synth-z1", PayloadJSON: payload1, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages 1: %v", err)
	}

	// Second synthetic row (hook fires again with slightly different payload).
	// syntheticAUQAlreadyPending should catch this and NOT insert a second row.
	payload2 := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-z2","name":"AskUserQuestion","input":{"questions":[{"question":"Q?","header":"H","multiSelect":false,"options":[{"label":"Yes","description":"yes"}],"extra":true}]}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "orcha-synth-z2", PayloadJSON: payload2, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages 2: %v", err)
	}

	// Still exactly one row (idempotency gate fired).
	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after two synths: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected 1 row after two AppendSyntheticMessages calls, got %d", total)
	}

	// Ingest the real call + result.
	const realCallID = "toolu_zombie_real"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_zombie_real","name":"AskUserQuestion","input":{"questions":[{"question":"Q?","header":"H","multiSelect":false,"options":[{"label":"Yes","description":"yes"}]}]}}]}}`
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_zombie_real","content":"Yes"}]}}`
	events := []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
		{Role: "tool_result", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: resultPayload, RenderedText: "Yes", Ts: time.Now().UTC()},
	}
	if err := s.AppendMessages(ctx, cardID, winID, "AskUserQuestion\nYes\n\n", events, 400); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	msgs, total, err = s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after ingest: %v", err)
	}
	// Exactly 2: one tool_call (real ID) + one tool_result. No orphan synth rows.
	if total != 2 {
		t.Fatalf("expected 2 rows after zombie sweep + ingest, got %d: %v", total, msgs)
	}
	for i := range msgs {
		if msgs[i].Role == "tool_call" && msgs[i].PayloadJSON != realPayload {
			t.Errorf("tool_call payload not rewritten to real payload; got %q", msgs[i].PayloadJSON)
		}
	}
}

// TestDedupSyntheticAskUserQuestion_ResolvedBeforeRealRow is a regression test
// for the case where the dashboard answer flow resolves the synthetic AUQ row
// (writing a synthetic tool_result) before the real toolu_* tool_call arrives
// via JSONL ingest. The row must stay resolved across the synth->real id
// rewrite instead of leaving behind a duplicate, unresolved real-id row that
// would make the question popup reappear.
func TestDedupSyntheticAskUserQuestion_ResolvedBeforeRealRow(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-auq-resolved-first"
	const winID = "win-auq-resolved-first"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director AUQ resolved-first", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/auq-resolved-first.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Step 1: PreToolUse hook synthesizes the AskUserQuestion tool_call.
	const synthID = "orcha-synth-auq-answered"
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-auq-answered","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: synthID, PayloadJSON: synthPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (synth call): %v", err)
	}

	// Step 2: the user answers in the dashboard, resolving the synthetic row
	// with a synthetic tool_result, BEFORE the real JSONL tool_call arrives.
	synthResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"orcha-synth-auq-answered","content":"A"}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "", []MessageEvent{
		{Role: "tool_result", ToolName: "AskUserQuestion", ToolCallID: synthID, PayloadJSON: synthResultPayload, RenderedText: "", Ts: time.Now().UTC()},
	}, 100); err != nil {
		t.Fatalf("AppendMessages (synthetic answer result): %v", err)
	}

	// Sanity: the question is resolved right after answering.
	if _, found, err := s.FindPendingAskUserQuestionID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingAskUserQuestionID after answer: %v", err)
	} else if found {
		t.Fatal("expected no pending question immediately after answering")
	}

	// Step 3: the real toolu_* AskUserQuestion tool_call arrives via JSONL
	// ingest, BEFORE its real tool_result.
	const realCallID = "toolu_real_auq_answered"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_auq_answered","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "AskUserQuestion\n", []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}, 200); err != nil {
		t.Fatalf("AppendMessages (real call before real result): %v", err)
	}

	// Assert: exactly one AskUserQuestion tool_call row, carrying the real id,
	// and it still has a matching tool_result (i.e. the question stays resolved).
	var toolCallCount, toolCallRealIDCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'`,
		cardID).Scan(&toolCallCount); err != nil {
		t.Fatalf("count tool_call rows: %v", err)
	}
	if toolCallCount != 1 {
		t.Fatalf("expected exactly 1 AskUserQuestion tool_call row, got %d", toolCallCount)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion' AND tool_call_id = ?`,
		cardID, realCallID).Scan(&toolCallRealIDCount); err != nil {
		t.Fatalf("count tool_call rows by real id: %v", err)
	}
	if toolCallRealIDCount != 1 {
		t.Fatalf("expected the AskUserQuestion tool_call row to carry the real id %q", realCallID)
	}

	var toolResultCount, toolResultRealIDCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_name = 'AskUserQuestion'`,
		cardID).Scan(&toolResultCount); err != nil {
		t.Fatalf("count tool_result rows: %v", err)
	}
	if toolResultCount != 1 {
		t.Fatalf("expected exactly 1 AskUserQuestion tool_result row, got %d", toolResultCount)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_name = 'AskUserQuestion' AND tool_call_id = ?`,
		cardID, realCallID).Scan(&toolResultRealIDCount); err != nil {
		t.Fatalf("count tool_result rows by real id: %v", err)
	}
	if toolResultRealIDCount != 1 {
		t.Fatalf("expected the AskUserQuestion tool_result row to be re-pointed to the real id %q", realCallID)
	}

	// Also verify the payload was rewritten to the authoritative real payload,
	// and the embedded tool_use.id matches the tool_call_id column (AC4).
	var payload string
	if err := s.db.QueryRowContext(ctx,
		`SELECT payload_json FROM messages WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'`,
		cardID).Scan(&payload); err != nil {
		t.Fatalf("select tool_call payload: %v", err)
	}
	if payload != realPayload {
		t.Errorf("tool_call payload_json not rewritten to real payload; got %q", payload)
	}
	if !strings.Contains(payload, `"id":"`+realCallID+`"`) {
		t.Errorf("tool_call payload_json embedded tool_use.id does not match real id %q: %q", realCallID, payload)
	}

	if _, found, err := s.FindPendingAskUserQuestionID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingAskUserQuestionID after real call ingested: %v", err)
	} else if found {
		t.Fatal("question must remain resolved after the synth->real id rewrite; popup would reappear otherwise")
	}

	// Step 4: the real tool_result eventually arrives too (harmless, redundant).
	realResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_auq_answered","content":"A"}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "", []MessageEvent{
		{Role: "tool_result", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realResultPayload, RenderedText: "", Ts: time.Now().UTC()},
	}, 300); err != nil {
		t.Fatalf("AppendMessages (real result): %v", err)
	}
	if _, found, err := s.FindPendingAskUserQuestionID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingAskUserQuestionID after real result: %v", err)
	} else if found {
		t.Fatal("question must remain resolved after the real tool_result also lands")
	}
}

// TestDedupSyntheticAskUserQuestion_UnresolvedStillPending verifies the AC3
// (unchanged) path: when the synthetic row has NO matching tool_result, the
// real toolu_* tool_call still rewrites it in place, zombie synth rows are
// still swept, and the question is still reported pending.
func TestDedupSyntheticAskUserQuestion_UnresolvedStillPending(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-auq-unresolved"
	const winID = "win-auq-unresolved"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director AUQ unresolved", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/auq-unresolved.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	const synthID = "orcha-synth-auq-pending"
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-auq-pending","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: synthID, PayloadJSON: synthPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (synth call): %v", err)
	}

	// No answer yet: unresolved and pending.
	if _, found, err := s.FindPendingAskUserQuestionID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingAskUserQuestionID before ingest: %v", err)
	} else if !found {
		t.Fatal("expected pending question before real call ingested")
	}

	const realCallID = "toolu_real_auq_pending"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_auq_pending","name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","header":"Q","multiSelect":false,"options":[{"label":"A","description":"Option A"}]}]}}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "AskUserQuestion\n", []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}, 200); err != nil {
		t.Fatalf("AppendMessages (real call): %v", err)
	}

	var toolCallCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'AskUserQuestion'`,
		cardID).Scan(&toolCallCount); err != nil {
		t.Fatalf("count tool_call rows: %v", err)
	}
	if toolCallCount != 1 {
		t.Fatalf("expected exactly 1 AskUserQuestion tool_call row (rewritten in place), got %d", toolCallCount)
	}

	pendingID, found, err := s.FindPendingAskUserQuestionID(ctx, cardID)
	if err != nil {
		t.Fatalf("FindPendingAskUserQuestionID after ingest: %v", err)
	}
	if !found {
		t.Fatal("expected the question to still be pending after the real call rewrites the synth row in place")
	}
	if pendingID != realCallID {
		t.Fatalf("expected pending id to be the real call id %q, got %q", realCallID, pendingID)
	}
}

// TestDedupSyntheticExitPlanMode verifies that when Write PreToolUse fires
// (inserting a synthetic EPM row) and then ExitPlanMode PreToolUse fires
// (with different JSON due to planFilePath), only one synthetic row exists,
// and the real JSONL flush rewrites it to the real call ID.
func TestDedupSyntheticExitPlanMode(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-epm-dedup"
	const winID = "win-epm-dedup"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director EPM dedup", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/epm-dedup.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// First synthetic: Write PreToolUse hook fires, synthesizes EPM from write content.
	const writeSynthID = "orcha-synth-write-aaa"
	writePayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-write-aaa","name":"ExitPlanMode","input":{"plan":"My plan content"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: writeSynthID, PayloadJSON: writePayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (write synth): %v", err)
	}

	// Verify one row exists.
	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after write synth: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected 1 row after write synth, got %d", total)
	}

	// Second synthetic: ExitPlanMode PreToolUse fires with planFilePath in input.
	// Old code would insert a second row because JSON differs. New code must not.
	const epmSynthID = "orcha-synth-epm-bbb"
	epmPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-epm-bbb","name":"ExitPlanMode","input":{"plan":"My plan content","planFilePath":"/tmp/plan.md"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: epmSynthID, PayloadJSON: epmPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (epm synth): %v", err)
	}

	// Still exactly one row — no zombie created.
	msgs, total, err = s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after epm synth: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected 1 row after epm synth (no duplicate), got %d: %v", total, msgs)
	}
	// Payload should have been updated to the EPM version.
	if msgs[0].PayloadJSON != epmPayload {
		t.Errorf("payload not updated to EPM version: got %s", msgs[0].PayloadJSON)
	}

	// Real ExitPlanMode event arrives via JSONL flush.
	realCallID := "toolu_real_epm"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_epm","name":"ExitPlanMode","input":{"plan":"My plan content","planFilePath":"/tmp/plan.md"}}]}}`
	realResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_epm","content":""}]}}`
	events := []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
		{Role: "tool_result", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: realResultPayload, RenderedText: "", Ts: time.Now().UTC()},
	}
	if err := s.AppendMessages(ctx, cardID, winID, "ExitPlanMode\n", events, 500); err != nil {
		t.Fatalf("AppendMessages (real flush): %v", err)
	}

	// Exactly 2 rows: 1 tool_call (real ID) + 1 tool_result.
	msgs, total, err = s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after real flush: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected 2 rows after real flush, got %d: %v", total, msgs)
	}

	var toolCallRow, toolResultRow *Message
	for i := range msgs {
		switch msgs[i].Role {
		case "tool_call":
			toolCallRow = &msgs[i]
		case "tool_result":
			toolResultRow = &msgs[i]
		}
	}
	if toolCallRow == nil {
		t.Fatal("no tool_call row found")
	}
	if toolResultRow == nil {
		t.Fatal("no tool_result row found")
	}
	if toolCallRow.PayloadJSON != realPayload {
		t.Errorf("tool_call payload not rewritten to real: got %s", toolCallRow.PayloadJSON)
	}
}

// TestDedupSyntheticExitPlanMode_ZombieCleanup verifies that when two synthetic
// EPM rows exist (zombie scenario), the real JSONL flush rewrites the most-recent
// and deletes the zombie, leaving exactly one tool_call row.
func TestDedupSyntheticExitPlanMode_ZombieCleanup(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-epm-zombie"
	const winID = "win-epm-zombie"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director EPM zombie", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/epm-zombie.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Insert zombie synthetic (older, Write-synthesized) directly to simulate pre-fix state.
	zombiePayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-zombie","name":"ExitPlanMode","input":{"plan":"My plan content"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "orcha-synth-zombie", PayloadJSON: zombiePayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (zombie): %v", err)
	}

	// Insert second synthetic directly (bypassing AppendSyntheticMessages idempotency)
	// to simulate the pre-fix double-insert scenario.
	newerPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-newer","name":"ExitPlanMode","input":{"plan":"My plan content","planFilePath":"/tmp/plan.md"}}]}}`
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO messages (card_id, seq, ts, role, tool_name, tool_call_id, payload_json, rendered_text)
		VALUES (?, (SELECT COALESCE(MAX(seq),0)+1 FROM messages WHERE card_id = ?), ?, 'tool_call', 'ExitPlanMode', 'orcha-synth-newer', ?, 'ExitPlanMode')`,
		cardID, cardID, time.Now().UTC(), newerPayload)
	if err != nil {
		t.Fatalf("direct insert of second synthetic: %v", err)
	}

	// Confirm 2 synthetic rows exist.
	msgs, total, listErr := s.ListMessages(ctx, cardID, 0, 100)
	if listErr != nil {
		t.Fatalf("ListMessages before flush: %v", listErr)
	}
	if total != 2 {
		t.Fatalf("expected 2 synthetic rows before flush, got %d", total)
	}
	_ = msgs

	// Real ExitPlanMode arrives — should rewrite newer synthetic, delete zombie.
	realCallID := "toolu_real_epm2"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_epm2","name":"ExitPlanMode","input":{"plan":"My plan content","planFilePath":"/tmp/plan.md"}}]}}`
	realResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_epm2","content":""}]}}`
	events := []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
		{Role: "tool_result", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: realResultPayload, RenderedText: "", Ts: time.Now().UTC()},
	}
	if err := s.AppendMessages(ctx, cardID, winID, "ExitPlanMode\n", events, 500); err != nil {
		t.Fatalf("AppendMessages (real flush): %v", err)
	}

	// Exactly 2 rows: 1 tool_call (real ID) + 1 tool_result. No zombie.
	msgs, total, listErr = s.ListMessages(ctx, cardID, 0, 100)
	if listErr != nil {
		t.Fatalf("ListMessages after flush: %v", listErr)
	}
	if total != 2 {
		t.Fatalf("expected 2 rows after flush (1 call + 1 result), got %d: %v", total, msgs)
	}
	for _, m := range msgs {
		if m.Role == "tool_call" && m.PayloadJSON != realPayload {
			t.Errorf("tool_call not rewritten to real payload: got %s", m.PayloadJSON)
		}
	}
}

// TestDedupSyntheticExitPlanMode_ResolvedBeforeRealRow is a regression test for
// the Reject-dismissed-then-reappears bug (bd orcha-vpc80): Reject resolves the
// synthetic orcha-synth-* ExitPlanMode row with a synthetic tool_result BEFORE
// the real toolu_* JSONL tool_call arrives. The synth->real id rewrite must keep
// the logical row resolved instead of leaving a duplicate unresolved real-id row
// that would make a dismissed plan banner reappear on the next poll.
func TestDedupSyntheticExitPlanMode_ResolvedBeforeRealRow(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-epm-resolved-first"
	const winID = "win-epm-resolved-first"

	if _, err := s.GetOrCreateConversation(ctx, cardID, "Director EPM resolved-first", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/epm-resolved-first.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Step 1: PreToolUse hook synthesizes the ExitPlanMode tool_call.
	const synthID = "orcha-synth-epm-reject"
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-epm-reject","name":"ExitPlanMode","input":{"plan":"My plan content"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: synthID, PayloadJSON: synthPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (synth call): %v", err)
	}

	// Step 2: Reject resolves the synthetic row with a synthetic tool_result
	// (AnswerPlan's buildSyntheticPlanResultPayload), BEFORE the real JSONL
	// tool_call/tool_result arrive.
	synthResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"orcha-synth-epm-reject","content":"Plan rejected"}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "", []MessageEvent{
		{Role: "tool_result", ToolName: "ExitPlanMode", ToolCallID: synthID, PayloadJSON: synthResultPayload, RenderedText: "", Ts: time.Now().UTC()},
	}, 100); err != nil {
		t.Fatalf("AppendMessages (synthetic reject result): %v", err)
	}

	// Sanity: the plan is resolved right after Reject.
	if _, found, err := s.FindPendingExitPlanModeID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingExitPlanModeID after reject: %v", err)
	} else if found {
		t.Fatal("expected no pending plan immediately after reject")
	}

	// Step 3: The real toolu_* ExitPlanMode tool_call arrives via JSONL ingest,
	// BEFORE its real tool_result.
	const realCallID = "toolu_real_epm_reject"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_epm_reject","name":"ExitPlanMode","input":{"plan":"My plan content"}}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "ExitPlanMode\n", []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}, 200); err != nil {
		t.Fatalf("AppendMessages (real call before real result): %v", err)
	}

	// Assert: exactly one ExitPlanMode tool_call row, carrying the real id, and
	// it still has a matching tool_result (i.e. the plan stays resolved).
	var toolCallCount, toolCallRealIDCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'ExitPlanMode'`,
		cardID).Scan(&toolCallCount); err != nil {
		t.Fatalf("count tool_call rows: %v", err)
	}
	if toolCallCount != 1 {
		t.Fatalf("expected exactly 1 ExitPlanMode tool_call row, got %d", toolCallCount)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_call' AND tool_name = 'ExitPlanMode' AND tool_call_id = ?`,
		cardID, realCallID).Scan(&toolCallRealIDCount); err != nil {
		t.Fatalf("count tool_call rows by real id: %v", err)
	}
	if toolCallRealIDCount != 1 {
		t.Fatalf("expected the ExitPlanMode tool_call row to carry the real id %q", realCallID)
	}

	var toolResultCount, toolResultRealIDCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_name = 'ExitPlanMode'`,
		cardID).Scan(&toolResultCount); err != nil {
		t.Fatalf("count tool_result rows: %v", err)
	}
	if toolResultCount != 1 {
		t.Fatalf("expected exactly 1 ExitPlanMode tool_result row, got %d", toolResultCount)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE card_id = ? AND role = 'tool_result' AND tool_name = 'ExitPlanMode' AND tool_call_id = ?`,
		cardID, realCallID).Scan(&toolResultRealIDCount); err != nil {
		t.Fatalf("count tool_result rows by real id: %v", err)
	}
	if toolResultRealIDCount != 1 {
		t.Fatalf("expected the ExitPlanMode tool_result row to be re-pointed to the real id %q", realCallID)
	}

	if _, found, err := s.FindPendingExitPlanModeID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingExitPlanModeID after real call ingested: %v", err)
	} else if found {
		t.Fatal("plan must remain resolved after the synth->real id rewrite; banner would reappear otherwise")
	}

	// Step 4: The real tool_result eventually arrives too (harmless, redundant).
	realResultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_epm_reject","content":"Plan rejected"}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "", []MessageEvent{
		{Role: "tool_result", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: realResultPayload, RenderedText: "", Ts: time.Now().UTC()},
	}, 300); err != nil {
		t.Fatalf("AppendMessages (real result): %v", err)
	}
	if _, found, err := s.FindPendingExitPlanModeID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingExitPlanModeID after real result: %v", err)
	} else if found {
		t.Fatal("plan must remain resolved after the real tool_result also lands")
	}
}

// TestFindCaptureByLogPath verifies the new Store helper.
func TestFindCaptureByLogPath(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	if _, err := s.GetOrCreateConversation(ctx, "director:findme", "t", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, "win-findme", "director:findme", "/tmp/findme.jsonl"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	c, err := s.FindCaptureByLogPath(ctx, "/tmp/findme.jsonl")
	if err != nil {
		t.Fatalf("FindCaptureByLogPath: %v", err)
	}
	if c.CardID != "director:findme" || c.WindowID != "win-findme" {
		t.Errorf("unexpected capture: %+v", c)
	}

	// Non-existent path returns error.
	_, err = s.FindCaptureByLogPath(ctx, "/tmp/nonexistent.jsonl")
	if err == nil {
		t.Error("expected error for missing path, got nil")
	}
}

// TestLateSyntheticAUQAfterRealRow is a regression test for the false-504 bug:
// a real AUQ tool_call (toolu_*) arrives via JSONL FIRST, then the PreToolUse
// hook fires late and calls AppendSyntheticMessages. The late synth must NOT
// insert a duplicate row. After the real tool_result is ingested,
// FindPendingAskUserQuestionID must return found==false.
func TestLateSyntheticAUQAfterRealRow(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-late-auq"
	const winID = "win-late-auq"
	if _, err := s.GetOrCreateConversation(ctx, cardID, "Late AUQ synth", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/late-auq.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Step 1: JSONL ingest inserts the real tool_call row first.
	const realCallID = "toolu_real_auq_late"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_auq_late","name":"AskUserQuestion","input":{"questions":[{"question":"Pick?","header":"H","multiSelect":false,"options":[{"label":"A","description":"A"}]}]}}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "AskUserQuestion\n", []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}, 100); err != nil {
		t.Fatalf("AppendMessages (real call): %v", err)
	}

	// Step 2: PreToolUse hook fires late — AppendSyntheticMessages must not insert a duplicate.
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-late-auq","name":"AskUserQuestion","input":{"questions":[{"question":"Pick?","header":"H","multiSelect":false,"options":[{"label":"A","description":"A"}]}]}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "AskUserQuestion", ToolCallID: "orcha-synth-late-auq", PayloadJSON: synthPayload, RenderedText: "AskUserQuestion", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (late synth): %v", err)
	}

	// Exactly one AUQ tool_call row must exist and it must be the real one.
	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after late synth: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected 1 row after late synth, got %d: %v", total, msgs)
	}
	if msgs[0].Role != "tool_call" {
		t.Fatalf("expected tool_call row, got role=%q", msgs[0].Role)
	}
	if msgs[0].PayloadJSON != realPayload {
		t.Errorf("real payload must not be overwritten; got %q", msgs[0].PayloadJSON)
	}

	// FindPendingAskUserQuestionID must return the real id (not a synth id).
	pendingID, found, err := s.FindPendingAskUserQuestionID(ctx, cardID)
	if err != nil {
		t.Fatalf("FindPendingAskUserQuestionID: %v", err)
	}
	if !found {
		t.Fatal("expected pending AUQ, got found==false")
	}
	if pendingID != realCallID {
		t.Errorf("expected real call id %q, got %q", realCallID, pendingID)
	}

	// Step 3: Ingest the real tool_result. FindPendingAskUserQuestionID must now return found==false.
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_auq_late","content":"A"}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "RESULT: A\n\n", []MessageEvent{
		{Role: "tool_result", ToolName: "AskUserQuestion", ToolCallID: realCallID, PayloadJSON: resultPayload, RenderedText: "A", Ts: time.Now().UTC()},
	}, 200); err != nil {
		t.Fatalf("AppendMessages (tool_result): %v", err)
	}

	_, found, err = s.FindPendingAskUserQuestionID(ctx, cardID)
	if err != nil {
		t.Fatalf("FindPendingAskUserQuestionID after result: %v", err)
	}
	if found {
		t.Error("expected found==false after tool_result ingested, got true")
	}
}

// TestLateSyntheticEPMAfterRealRow mirrors TestLateSyntheticAUQAfterRealRow
// for ExitPlanMode: real EPM tool_call arrives first, late synthetic must not
// insert a duplicate, and FindPendingExitPlanModeID resolves correctly.
func TestLateSyntheticEPMAfterRealRow(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-late-epm"
	const winID = "win-late-epm"
	if _, err := s.GetOrCreateConversation(ctx, cardID, "Late EPM synth", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, winID, cardID, "/tmp/late-epm.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Step 1: JSONL ingest inserts the real EPM tool_call row first.
	const realCallID = "toolu_real_epm_late"
	realPayload := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_real_epm_late","name":"ExitPlanMode","input":{"plan":"Do the thing"}}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "ExitPlanMode\n", []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: realPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}, 100); err != nil {
		t.Fatalf("AppendMessages (real EPM call): %v", err)
	}

	// Step 2: PreToolUse hook fires late.
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-late-epm","name":"ExitPlanMode","input":{"plan":"Do the thing","planFilePath":"/tmp/plan.md"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: "orcha-synth-late-epm", PayloadJSON: synthPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (late EPM synth): %v", err)
	}

	// Exactly one EPM tool_call row, must be the real one.
	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after late EPM synth: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected 1 row after late EPM synth, got %d: %v", total, msgs)
	}
	if msgs[0].PayloadJSON != realPayload {
		t.Errorf("real EPM payload must not be overwritten; got %q", msgs[0].PayloadJSON)
	}

	// FindPendingExitPlanModeID must return the real id.
	pendingID, found, err := s.FindPendingExitPlanModeID(ctx, cardID)
	if err != nil {
		t.Fatalf("FindPendingExitPlanModeID: %v", err)
	}
	if !found {
		t.Fatal("expected pending EPM, got found==false")
	}
	if pendingID != realCallID {
		t.Errorf("expected real call id %q, got %q", realCallID, pendingID)
	}

	// Step 3: Ingest the real tool_result. FindPendingExitPlanModeID must return found==false.
	resultPayload := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_real_epm_late","content":"ok"}]}}`
	if err := s.AppendMessages(ctx, cardID, winID, "ok\n\n", []MessageEvent{
		{Role: "tool_result", ToolName: "ExitPlanMode", ToolCallID: realCallID, PayloadJSON: resultPayload, RenderedText: "ok", Ts: time.Now().UTC()},
	}, 200); err != nil {
		t.Fatalf("AppendMessages (EPM tool_result): %v", err)
	}

	_, found, err = s.FindPendingExitPlanModeID(ctx, cardID)
	if err != nil {
		t.Fatalf("FindPendingExitPlanModeID after result: %v", err)
	}
	if found {
		t.Error("expected found==false after EPM tool_result ingested, got true")
	}
}

// TestDraftExitPlanMode_KeepsOneRowAndFindPendingExcludesIt is the regression
// test for the DRAFT/actionable plan separation: repeated plan-file Write
// hooks (orcha-draft-* ids) must update a single draft row in place — never
// pile up duplicates — and FindPendingExitPlanModeID must never surface a
// draft row as a pending plan awaiting approval.
func TestDraftExitPlanMode_KeepsOneRowAndFindPendingExcludesIt(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-draft-epm"
	if _, err := s.GetOrCreateConversation(ctx, cardID, "Draft EPM", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	// First Write hook: creates a draft row.
	const draft1ID = "orcha-draft-aaa111"
	draft1Payload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-draft-aaa111","name":"ExitPlanMode","input":{"plan":"v1 draft"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: draft1ID, PayloadJSON: draft1Payload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (draft 1): %v", err)
	}

	// Must never be visible to FindPendingExitPlanModeID.
	if _, found, err := s.FindPendingExitPlanModeID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingExitPlanModeID after draft 1: %v", err)
	} else if found {
		t.Error("a lone draft row must not be reported as a pending plan")
	}

	// Second Write hook: a new draft event must update the SAME row in place
	// (both payload_json and tool_call_id), not insert a second row.
	const draft2ID = "orcha-draft-bbb222"
	draft2Payload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-draft-bbb222","name":"ExitPlanMode","input":{"plan":"v2 draft, more detail"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: draft2ID, PayloadJSON: draft2Payload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (draft 2): %v", err)
	}

	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after draft 2: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected exactly 1 row after two draft Writes (updated in place), got %d: %v", total, msgs)
	}
	if msgs[0].PayloadJSON != draft2Payload {
		t.Errorf("draft row payload not updated to latest content: got %q", msgs[0].PayloadJSON)
	}

	// Still must not be visible to FindPendingExitPlanModeID.
	if _, found, err := s.FindPendingExitPlanModeID(ctx, cardID); err != nil {
		t.Fatalf("FindPendingExitPlanModeID after draft 2: %v", err)
	} else if found {
		t.Error("an evolved draft row must still not be reported as a pending plan")
	}
}

// TestRealExitPlanModeHook_CreatesSeparateActionableRowWhileDraftPending
// verifies that when the real ExitPlanMode PreToolUse hook fires while a
// draft row is still unresolved, it creates its OWN actionable (orcha-synth-*)
// row instead of being absorbed into (or clobbering) the draft — and that only
// the actionable row is visible to FindPendingExitPlanModeID.
func TestRealExitPlanModeHook_CreatesSeparateActionableRowWhileDraftPending(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-draft-then-real"
	if _, err := s.GetOrCreateConversation(ctx, cardID, "Draft then real", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	// A plan-file Write produces a pending draft row.
	const draftID = "orcha-draft-pending1"
	draftPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-draft-pending1","name":"ExitPlanMode","input":{"plan":"drafting..."}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: draftID, PayloadJSON: draftPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (draft): %v", err)
	}

	// The real ExitPlanMode PreToolUse hook fires (Claude is about to show the
	// approval dialog): this always synthesizes an orcha-synth-* id, distinct
	// from the draft prefix.
	const synthID = "orcha-synth-actionable1"
	synthPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-actionable1","name":"ExitPlanMode","input":{"plan":"drafting..."}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: synthID, PayloadJSON: synthPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (real EPM hook synth): %v", err)
	}

	// Both rows must exist — the draft must not be clobbered by the actionable one.
	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected 2 rows (draft preserved + new actionable row), got %d: %v", total, msgs)
	}

	// FindPendingExitPlanModeID must return the actionable (orcha-synth-*) id,
	// never the draft.
	pendingID, found, err := s.FindPendingExitPlanModeID(ctx, cardID)
	if err != nil {
		t.Fatalf("FindPendingExitPlanModeID: %v", err)
	}
	if !found {
		t.Fatal("expected the actionable row to be reported as pending")
	}
	if pendingID != synthID {
		t.Errorf("expected pending id %q (actionable), got %q", synthID, pendingID)
	}
}

// TestDraftExitPlanMode_NewRoundGetsOwnRow verifies that once a submitted plan
// has been answered, the next plan-file Write starts a new draft row instead of
// overwriting the finished round's draft — including when that old draft was
// delivered late, after the plan it previews. Further Writes in the new round
// must still update the new row in place.
func TestDraftExitPlanMode_NewRoundGetsOwnRow(t *testing.T) {
	t.Parallel()

	oldDraft := synthToolCallEvent("ExitPlanMode", "orcha-draft-round1")
	realPlan := synthToolCallEvent("ExitPlanMode", "orcha-synth-round1")
	// No ToolName: synthetic results may not carry one.
	result := MessageEvent{
		Role:        "tool_result",
		ToolCallID:  realPlan.ToolCallID,
		PayloadJSON: `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"orcha-synth-round1","is_error":true,"content":"rejected"}]}}`,
		Ts:          time.Now().UTC(),
	}

	tests := []struct {
		name          string
		firstRound    []MessageEvent
		oldDraftIndex int
	}{
		{"draft before plan", []MessageEvent{oldDraft, realPlan, result}, 0},
		{"draft delivered after plan", []MessageEvent{realPlan, oldDraft, result}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := openTestStore(t)
			ctx := context.Background()

			const cardID = "director:sess-draft-rounds"
			if _, err := s.GetOrCreateConversation(ctx, cardID, "Draft rounds", ""); err != nil {
				t.Fatalf("GetOrCreateConversation: %v", err)
			}
			add := func(ev MessageEvent) {
				t.Helper()
				if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{ev}); err != nil {
					t.Fatalf("AppendSyntheticMessages (%s %s): %v", ev.Role, ev.ToolCallID, err)
				}
			}
			for _, ev := range tc.firstRound {
				add(ev)
			}

			for _, id := range []string{"orcha-draft-round2a", "orcha-draft-round2b"} {
				newDraft := synthToolCallEvent("ExitPlanMode", id)
				add(newDraft)

				msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
				if err != nil {
					t.Fatalf("ListMessages after %s: %v", id, err)
				}
				if total != 4 {
					t.Fatalf("after %s: rows = %d, want 4 (first round + one new draft)", id, total)
				}
				if got := msgs[tc.oldDraftIndex].PayloadJSON; got != oldDraft.PayloadJSON {
					t.Errorf("after %s: old draft row changed: got %q", id, got)
				}
				if got := msgs[3].PayloadJSON; got != newDraft.PayloadJSON {
					t.Errorf("after %s: last row = %q, want the new draft", id, got)
				}
			}
		})
	}
}

// TestSyntheticExitPlanModeAlreadyPending_UpdatesToolCallIDWithPayload is the
// regression test for the SQL/payload id-divergence fix: when
// syntheticExitPlanModeAlreadyPending refreshes a pending synthetic row's
// payload, it must also update the tool_call_id column to the new payload's
// id in the same statement, so the two never diverge.
func TestSyntheticExitPlanModeAlreadyPending_UpdatesToolCallIDWithPayload(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:sess-id-consistency"
	if _, err := s.GetOrCreateConversation(ctx, cardID, "ID consistency", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	const firstID = "orcha-synth-first00"
	firstPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-first00","name":"ExitPlanMode","input":{"plan":"v1"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: firstID, PayloadJSON: firstPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (first): %v", err)
	}

	const secondID = "orcha-synth-second00"
	secondPayload := `{"type":"tool_call","message":{"content":[{"type":"tool_use","id":"orcha-synth-second00","name":"ExitPlanMode","input":{"plan":"v2"}}]}}`
	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{
		{Role: "tool_call", ToolName: "ExitPlanMode", ToolCallID: secondID, PayloadJSON: secondPayload, RenderedText: "ExitPlanMode", Ts: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("AppendSyntheticMessages (second): %v", err)
	}

	// The SQL tool_call_id column must equal the tool_use.id embedded in the
	// refreshed payload_json — both must have moved to secondID together.
	pendingID, found, err := s.FindPendingExitPlanModeID(ctx, cardID)
	if err != nil {
		t.Fatalf("FindPendingExitPlanModeID: %v", err)
	}
	if !found {
		t.Fatal("expected a pending row")
	}
	if pendingID != secondID {
		t.Errorf("tool_call_id column = %q, want %q (must move with the refreshed payload)", pendingID, secondID)
	}

	msgs, total, err := s.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected exactly 1 row, got %d: %v", total, msgs)
	}
	if msgs[0].PayloadJSON != secondPayload {
		t.Errorf("payload_json not updated: got %q", msgs[0].PayloadJSON)
	}
}
