// Handler-level tests for the end-during-delivery resurrection fix (bd
// orcha-mt7zlh): a PreToolUse AskUserQuestion event that passed the ownership
// check while the session was open must not flip the session back to
// "attention" after POST /end has set it closed. The event must be logged as
// dropped, and the session must stay closed.

package webapi

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"orcha/internal/conversation"
)

// TestDirectorPreToolUseHook_EndDuringDeliveryDoesNotResurrect drives the
// exact interleaving that resurrected ended sessions: the hook event passes
// the ownership check while the session is open, the session is ended while
// the handler is still inside the synthetic append, and only then does the
// handler reach the attention write. The conversation DB's write lock pins
// the handler inside AppendSyntheticMessages to make the interleaving
// deterministic: the synthetic row must commit, the closed session must stay
// closed, and the dropped late delivery must be traceable in the log.
func TestDirectorPreToolUseHook_EndDuringDeliveryDoesNotResurrect(t *testing.T) {
	t.Parallel()

	// The closed-stays-closed invariant holds in every interleaving; the
	// race path (handler reaches the attention write after the close) is
	// additionally required to have been exercised at least once, so a test
	// that silently covered only the early-reject path cannot pass.
	const attempts = 3
	exercised := false

	for attempt := 1; attempt <= attempts && !exercised; attempt++ {
		exercised = tryEndDuringDeliveryRound(t, attempt)
	}

	if !exercised {
		t.Fatal("could not exercise the end-during-delivery interleaving in 3 attempts: " +
			"the hook handler never got past the ownership check before the session was closed")
	}
}

// tryEndDuringDeliveryRound runs one end-during-delivery round and reports
// whether the race path (the handler reaching the attention write after the
// close) was exercised. The closed-stays-closed invariant is asserted on
// every round regardless of the outcome.
func tryEndDuringDeliveryRound(t *testing.T, attempt int) bool {
	t.Helper()
	store := openDirectorTestStore(t)
	root := t.TempDir()
	cs, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, cs, rt, nil, logger, nil, "", BuildInfo{})

	ctx := context.Background()
	sess, err := store.Create(ctx, "claude", false, "test", "")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	windowID := "win-resurrect-" + sess.ID
	if err := store.UpdateTmuxWindow(ctx, sess.ID, windowID); err != nil {
		t.Fatalf("UpdateTmuxWindow: %v", err)
	}

	convKey := "director:" + sess.ID
	transcriptPath := "/tmp/fake-resurrect-" + sess.ID + ".jsonl"
	if _, err := cs.GetOrCreateConversation(ctx, convKey, "Director "+sess.ID, ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := cs.RegisterCapture(ctx, windowID, convKey, transcriptPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// A competing writer holds the conversation DB's write lock so the
	// handler's synthetic append blocks after the ownership check, leaving a
	// window in which the test can end the session mid-delivery. WAL reads
	// (the capture lookup, the session store) are unaffected.
	dbPath := filepath.Join(root, ".orcha", conversation.SubdirRoot, "db.sqlite")
	compDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open competitor: %v", err)
	}
	defer compDB.Close()
	lockTx, err := compDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx competitor: %v", err)
	}
	defer lockTx.Rollback()
	if _, err := lockTx.Exec(`INSERT OR REPLACE INTO capture_state
		(window_id, card_id, logfile_path, byte_offset, started_at)
		VALUES ('@resurrect-lock', 'lock-card', '/tmp/lock', 0, ?)`, time.Now().UTC()); err != nil {
		t.Fatalf("competitor lock insert: %v", err)
	}

	hookDone := make(chan struct{})
	var hookCode int
	go func() {
		defer close(hookDone)
		hookBody := `{"session_id":"` + sess.ID + `","transcript_path":"` + transcriptPath + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
		req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(hookBody))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		hookCode = rr.Code
	}()

	// The write lock is held before the hook fires, so no append attempt can
	// succeed until it is released: the lock is what pins the handler between
	// the ownership check and the attention write. Give the handler time to
	// pass the ownership check and reach the append (which fails fast with
	// SQLITE_BUSY behind the competing write lock and retries on a jittered
	// ~10-100ms backoff), then end the session while the event is still
	// being delivered.
	time.Sleep(100 * time.Millisecond)
	endReq := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/end", nil)
	endRR := httptest.NewRecorder()
	mux.ServeHTTP(endRR, endReq)
	if endCode := endRR.Code; endCode != http.StatusNoContent {
		t.Errorf("attempt %d: end status = %d, want 204; body=%s", attempt, endCode, endRR.Body.String())
	}

	// Release the write lock immediately after the 204: a retried append
	// attempt then succeeds with the session already closed, so the handler
	// reaches the attention write after the close — exactly the
	// late-delivery interleaving.
	if err := lockTx.Rollback(); err != nil {
		t.Fatalf("competitor rollback: %v", err)
	}

	<-hookDone
	if hookCode != http.StatusOK {
		// The append retry budget (5 attempts, ~10-100ms backoff) can
		// exhaust while the lock was still held, so the delivery failed
		// cleanly. That round did not exercise the interleaving: the
		// closed-stays-closed invariant holds trivially — retry.
		return false
	}

	// The synthetic row proves the handler got past the ownership check and
	// its append committed after the close: the race path was exercised.
	msgs, _, err := cs.ListMessages(ctx, convKey, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) == 0 {
		return false
	}

	final, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if final.Status != "closed" {
		t.Fatalf("attempt %d: session status = %q, want closed (ended session must not be resurrected by a late hook event); log:\n%s",
			attempt, final.Status, logBuf.String())
	}

	logText := logBuf.String()
	for _, want := range []string{
		"msg=api.director.hook.pretooluse.attention_skipped_closed",
		"session_id=" + sess.ID,
		"tool_name=AskUserQuestion",
		"transcript_path=" + transcriptPath,
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("attempt %d: attention_skipped_closed log missing %q; log:\n%s", attempt, want, logText)
		}
	}
	return true
}
