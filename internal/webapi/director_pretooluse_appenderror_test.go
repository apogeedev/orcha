// Handler-level test for the enriched PreToolUse append_error log (bd
// orcha-d4worg): when AppendSyntheticMessages fails, the log record must
// identify the affected director and tool — conv_key, director session id,
// tool name, and transcript path — so a lost synthetic delivery can be
// traced from the daemon log alone.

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

func TestDirectorPreToolUseHook_AppendErrorLogIdentifiesSession(t *testing.T) {
	root := t.TempDir()
	cs, err := conversation.Open(root)
	if err != nil {
		t.Fatalf("conversation.Open: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	ctx := context.Background()
	const (
		sessID     = "auq-appenderr"
		convKey    = "director:" + sessID
		transcript = "/tmp/auq-appenderr.jsonl"
	)
	if err := cs.RegisterCapture(ctx, "win-auq-appenderr", convKey, transcript); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// A competing writer holds the conversation DB's write lock so the
	// handler's append blocks; the request's short context then aborts it,
	// producing a deterministic append failure. WAL reads (the capture lookup)
	// are unaffected by the writer.
	dbPath := filepath.Join(root, ".orcha", conversation.SubdirRoot, "db.sqlite")
	compDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open competitor: %v", err)
	}
	t.Cleanup(func() { _ = compDB.Close() })
	lockTx, err := compDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx competitor: %v", err)
	}
	t.Cleanup(func() { _ = lockTx.Rollback() })
	if _, err := lockTx.Exec(`INSERT OR REPLACE INTO capture_state
		(window_id, card_id, logfile_path, byte_offset, started_at)
		VALUES ('@appenderr-lock', 'lock-card', '/tmp/lock', 0, ?)`, time.Now().UTC()); err != nil {
		t.Fatalf("competitor lock insert: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	body := `{"session_id":"` + sessID + `","transcript_path":"` + transcript + `","cwd":"/tmp","tool_name":"AskUserQuestion","tool_input":{"questions":[]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/hook/pretooluse", strings.NewReader(body))
	reqCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	req = req.WithContext(reqCtx)
	rec := httptest.NewRecorder()

	// store = nil: the ownership checks are skipped, the append still runs.
	directorPreToolUseHookHandler(nil, cs, logger).ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (the hook must still see a retryable failure); body=%s", rec.Code, rec.Body.String())
	}
	logText := logBuf.String()
	for _, want := range []string{
		"msg=api.director.hook.pretooluse.append_error",
		"conv_key=" + convKey,
		"session_id=" + sessID,
		"tool_name=AskUserQuestion",
		"transcript_path=" + transcript,
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("append_error log missing %q; log:\n%s", want, logText)
		}
	}
}
