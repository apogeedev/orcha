package conversation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsSQLiteBusy(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"unrelated", errors.New("boom"), false},
		{"busy text", errors.New("conversation: AppendSyntheticMessages insert: database is locked (5) (SQLITE_BUSY)"), true},
		{"locked text", errors.New("database table is locked (6) (SQLITE_LOCKED)"), true},
		{"wrapped busy text", fmt.Errorf("conversation: seq: %w", errors.New("database is locked (5) (SQLITE_BUSY)")), true},
	}
	for _, tc := range cases {
		if got := isSQLiteBusy(tc.err); got != tc.want {
			t.Errorf("%s: isSQLiteBusy = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRetryOnBusyRetriesBusyThenSucceeds(t *testing.T) {
	calls := 0
	err := retryOnBusy(context.Background(), func() error {
		calls++
		if calls < 3 {
			return errors.New("database is locked (5) (SQLITE_BUSY)")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryOnBusy = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

func TestRetryOnBusyReturnsNonBusyImmediately(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	err := retryOnBusy(context.Background(), func() error {
		calls++
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("retryOnBusy = %v, want the original error", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (non-busy errors must not retry)", calls)
	}
}

func TestRetryOnBusyExhaustsAttemptsAndReturnsLastError(t *testing.T) {
	busyErr := errors.New("database is locked (5) (SQLITE_BUSY)")
	calls := 0
	err := retryOnBusy(context.Background(), func() error {
		calls++
		return busyErr
	})
	if !errors.Is(err, busyErr) {
		t.Fatalf("retryOnBusy = %v, want the last busy error", err)
	}
	if calls != busyRetryMaxAttempts {
		t.Fatalf("calls = %d, want %d", calls, busyRetryMaxAttempts)
	}
}

func TestRetryOnBusyStopsWhenContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	busyErr := errors.New("database is locked (5) (SQLITE_BUSY)")
	calls := 0
	err := retryOnBusy(ctx, func() error {
		calls++
		return busyErr
	})
	if !errors.Is(err, busyErr) {
		t.Fatalf("retryOnBusy = %v, want the last busy error (not the ctx error)", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (cancelled context must stop the loop early)", calls)
	}
}

// openTestStoreBusyTimeout mirrors Open with a caller-supplied busy_timeout so
// a first write attempt fails with SQLITE_BUSY deterministically instead of
// waiting out the production 5s busy window. Test-only; the production DSN in
// Open is untouched.
func openTestStoreBusyTimeout(t *testing.T, root string, busyTimeoutMS int) *Store {
	t.Helper()
	if err := EnsureDirs(root); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	dbPath := filepath.Join(root, ".orcha", SubdirRoot, dbFilename)
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(%d)&_pragma=foreign_keys(1)", dbPath, busyTimeoutMS)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatalf("enable WAL: %v", err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	s := &Store{db: db}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// countUnresolvedToolCalls returns the number of unresolved (no matching
// tool_result) tool_call rows for cardID with the given tool name, optionally
// restricted to orcha-draft-* call ids.
func countUnresolvedToolCalls(t *testing.T, s *Store, cardID, toolName string, draftOnly bool) int {
	t.Helper()
	query := `SELECT COUNT(*) FROM messages m
		WHERE m.card_id = ? AND m.role = 'tool_call' AND m.tool_name = ?
		  AND NOT EXISTS (
		      SELECT 1 FROM messages r
		      WHERE r.card_id = m.card_id AND r.role = 'tool_result'
		            AND r.tool_call_id = m.tool_call_id
		  )`
	args := []any{cardID, toolName}
	if draftOnly {
		query += ` AND m.tool_call_id LIKE 'orcha-draft-%'`
	} else {
		query += ` AND (m.tool_call_id IS NULL OR m.tool_call_id NOT LIKE 'orcha-draft-%')`
	}
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count unresolved %s: %v", toolName, err)
	}
	return n
}

func synthToolCallEvent(toolName, callID string) MessageEvent {
	return MessageEvent{
		Role:         "tool_call",
		ToolName:     toolName,
		ToolCallID:   callID,
		PayloadJSON:  fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":%q,"name":%q,"input":{}}]}}`, callID, toolName),
		RenderedText: toolName,
		Ts:           time.Now().UTC(),
	}
}

// TestAppendSyntheticMessagesRetriesBusyAndKeepsExactlyOneRow (T1): a
// synthetic append whose first write attempt collides with a competing writer
// must ultimately succeed, leaving exactly one unresolved AskUserQuestion row.
// The store is opened with a 1ms busy_timeout so the first attempt fails with
// SQLITE_BUSY as soon as it collides, instead of waiting out the production
// 5s busy window; without the transaction retry this append fails permanently.
func TestAppendSyntheticMessagesRetriesBusyAndKeepsExactlyOneRow(t *testing.T) {
	root := t.TempDir()
	s := openTestStoreBusyTimeout(t, root, 1)
	ctx := context.Background()

	const cardID = "director:busy-retry"
	ev := synthToolCallEvent("AskUserQuestion", "orcha-synth-busy1")

	// A competing writer (separate connection pool on the same DB file) holds
	// the write lock while the append starts, then releases it shortly after.
	comp, err := Open(root)
	if err != nil {
		t.Fatalf("Open competitor: %v", err)
	}
	t.Cleanup(func() { _ = comp.Close() })
	lockTx, err := comp.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx competitor: %v", err)
	}
	now := time.Now().UTC()
	if _, err := lockTx.Exec(
		`INSERT OR IGNORE INTO conversations (card_id, title, description, raw_history, plain_history, created_at, updated_at)
		 VALUES (?, 'lock', '', '', '', ?, ?)`, cardID, now, now); err != nil {
		t.Fatalf("competitor lock insert: %v", err)
	}
	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = lockTx.Rollback()
	}()

	if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{ev}); err != nil {
		t.Fatalf("AppendSyntheticMessages: %v (first-attempt SQLITE_BUSY must be retried)", err)
	}
	if got := countUnresolvedToolCalls(t, s, cardID, "AskUserQuestion", false); got != 1 {
		t.Fatalf("unresolved AskUserQuestion rows = %d, want exactly 1", got)
	}
}

// TestAppendSyntheticMessagesReplayDoesNotDuplicate (T2): delivering the same
// synthetic payload more than once (hook retry, daemon retry, or both) must
// never produce a duplicate widget — all three synthesized tool kinds stay at
// exactly one unresolved row.
func TestAppendSyntheticMessagesReplayDoesNotDuplicate(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()

	const cardID = "director:replay"
	auq := synthToolCallEvent("AskUserQuestion", "orcha-synth-replay-auq")
	epm := synthToolCallEvent("ExitPlanMode", "orcha-synth-replay-epm")
	draft := synthToolCallEvent("ExitPlanMode", "orcha-draft-replay")

	for attempt := 0; attempt < 2; attempt++ {
		for _, ev := range []MessageEvent{auq, epm, draft} {
			if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{ev}); err != nil {
				t.Fatalf("AppendSyntheticMessages attempt %d: %v", attempt, err)
			}
		}
	}

	if got := countUnresolvedToolCalls(t, s, cardID, "AskUserQuestion", false); got != 1 {
		t.Errorf("unresolved AskUserQuestion rows = %d, want 1", got)
	}
	if got := countUnresolvedToolCalls(t, s, cardID, "ExitPlanMode", false); got != 1 {
		t.Errorf("unresolved ExitPlanMode rows = %d, want 1", got)
	}
	if got := countUnresolvedToolCalls(t, s, cardID, "ExitPlanMode", true); got != 1 {
		t.Errorf("unresolved draft ExitPlanMode rows = %d, want 1", got)
	}
}

// TestAppendSyntheticMessagesConcurrentWithIngest (T3): concurrent normal
// JSONL ingest writes and synthetic PreToolUse appends lose no events — every
// card ends with all its normal and synthetic rows, and seq allocation under
// contention never violates the (card_id, seq) uniqueness. Must pass with -race.
//
// The harness retries the harness-side AppendMessages calls on busy errors:
// AppendMessages itself is intentionally unretried in production (the tailer
// owns redelivery there), so without a harness-level retry a plain
// SQLITE_BUSY from the deferred-tx upgrade race would surface as a worker
// error even though the synthetic path — the code under test — survives.
func TestAppendSyntheticMessagesConcurrentWithIngest(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()

	const workers = 8
	const rounds = 4

	var wg sync.WaitGroup
	errs := make([]error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			cardID := fmt.Sprintf("director:conc-%d", w)
			winID := fmt.Sprintf("win-conc-%d", w)
			if _, err := s.GetOrCreateConversation(ctx, cardID, "conc", ""); err != nil {
				errs[w] = fmt.Errorf("GetOrCreateConversation: %w", err)
				return
			}
			if err := s.RegisterCapture(ctx, winID, cardID, fmt.Sprintf("/tmp/conc-%d.jsonl", w)); err != nil {
				errs[w] = fmt.Errorf("RegisterCapture: %w", err)
				return
			}
			for k := 0; k < rounds; k++ {
				rendered := fmt.Sprintf("note %d-%d\n", w, k)
				normal := []MessageEvent{{
					Role:         "assistant",
					PayloadJSON:  fmt.Sprintf(`{"w":%d,"k":%d}`, w, k),
					RenderedText: rendered,
					Ts:           time.Now().UTC(),
				}}
				if err := retryOnBusy(ctx, func() error {
					return s.AppendMessages(ctx, cardID, winID, rendered, normal, int64(k+1)*100)
				}); err != nil {
					errs[w] = fmt.Errorf("AppendMessages w=%d k=%d: %w", w, k, err)
					return
				}
				// k%3 covers all three synthesized kinds; k=3 replays the AUQ,
				// which the dedup guard must collapse into the existing row.
				var synth MessageEvent
				switch k % 3 {
				case 0:
					synth = synthToolCallEvent("AskUserQuestion", fmt.Sprintf("orcha-synth-conc-%d-auq", w))
				case 1:
					synth = synthToolCallEvent("ExitPlanMode", fmt.Sprintf("orcha-synth-conc-%d-epm", w))
				case 2:
					synth = synthToolCallEvent("ExitPlanMode", fmt.Sprintf("orcha-draft-conc-%d", w))
				}
				if err := s.AppendSyntheticMessages(ctx, cardID, []MessageEvent{synth}); err != nil {
					errs[w] = fmt.Errorf("AppendSyntheticMessages w=%d k=%d: %w", w, k, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", w, err)
		}
	}

	for w := 0; w < workers; w++ {
		cardID := fmt.Sprintf("director:conc-%d", w)
		// rounds normal events + one synthetic per kind (the k=3 AUQ replay is
		// deduped, not inserted).
		wantTotal := int64(rounds + 3)
		_, total, err := s.ListMessages(ctx, cardID, 0, 1000)
		if err != nil {
			t.Fatalf("ListMessages %s: %v", cardID, err)
		}
		if total != wantTotal {
			t.Errorf("card %s: total rows = %d, want %d (no event may be lost)", cardID, total, wantTotal)
		}
		if got := countUnresolvedToolCalls(t, s, cardID, "AskUserQuestion", false); got != 1 {
			t.Errorf("card %s: unresolved AskUserQuestion rows = %d, want 1", cardID, got)
		}
		if got := countUnresolvedToolCalls(t, s, cardID, "ExitPlanMode", false); got != 1 {
			t.Errorf("card %s: unresolved ExitPlanMode rows = %d, want 1", cardID, got)
		}
		if got := countUnresolvedToolCalls(t, s, cardID, "ExitPlanMode", true); got != 1 {
			t.Errorf("card %s: unresolved draft rows = %d, want 1", cardID, got)
		}
	}
}

// TestSyntheticEventsUnchangedForOtherMethods guards behavior criterion 7: the
// retry wrapper must not leak into other store methods — a plain AppendMessages
// under the same contention returns its own error unchanged.
func TestSyntheticEventsUnchangedForOtherMethods(t *testing.T) {
	root := t.TempDir()
	s := openTestStoreBusyTimeout(t, root, 1)
	ctx := context.Background()

	const cardID = "director:other-methods"
	if _, err := s.GetOrCreateConversation(ctx, cardID, "t", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	comp, err := Open(root)
	if err != nil {
		t.Fatalf("Open competitor: %v", err)
	}
	t.Cleanup(func() { _ = comp.Close() })
	lockTx, err := comp.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx competitor: %v", err)
	}
	if _, err := lockTx.Exec(`INSERT INTO capture_state (window_id, card_id, logfile_path, byte_offset, started_at)
		VALUES ('@lock2', ?, '/tmp/lock2', 0, ?)`, cardID, time.Now().UTC()); err != nil {
		t.Fatalf("competitor lock insert: %v", err)
	}
	// No release: AppendMessages has no retry, so the very first write must
	// fail (after its own short busy wait) rather than hang past the lock.
	events := []MessageEvent{{Role: "assistant", PayloadJSON: "{}", RenderedText: "hi\n", Ts: time.Now().UTC()}}
	err = s.AppendMessages(ctx, cardID, "@lock2", "hi\n", events, 10)
	_ = lockTx.Rollback()
	if err == nil {
		t.Fatal("AppendMessages unexpectedly succeeded while the write lock was held; it must remain unretried")
	}
	if strings.Contains(err.Error(), "AppendSyntheticMessages") {
		t.Errorf("AppendMessages error mutated: %v", err)
	}
}
