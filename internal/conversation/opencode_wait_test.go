package conversation

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWaitForOpencodeUserTurn(t *testing.T) {
	baseline := time.Now().Add(-time.Second).Truncate(time.Millisecond)

	t.Run("matches exact session user text and PasteNeedle", func(t *testing.T) {
		dbPath, db := newOpencodeTestDB(t)
		defer db.Close()
		insertSession(t, db, "ses-right", "/work", "", baseline.UnixMilli())
		insertSession(t, db, "ses-wrong", "/work", "", baseline.UnixMilli())
		prompt := "header\n" + strings.Repeat("x", PasteNeedleMaxLen+10)
		needle := PasteNeedle(prompt)
		insertMessage(t, db, "m-wrong", "ses-wrong", "user", baseline.UnixMilli()+1)
		insertPart(t, db, "p-wrong", "m-wrong", "ses-wrong", `{"type":"text","text":"`+needle+`"}`, baseline.UnixMilli()+1)
		insertMessage(t, db, "m-right", "ses-right", "user", baseline.UnixMilli()+1)
		insertPart(t, db, "p-right", "m-right", "ses-right", `{"type":"text","text":"prefix `+needle+`"}`, baseline.UnixMilli()+1)
		got, err := WaitForOpencodeUserTurn(context.Background(), dbPath, "ses-right", baseline, needle, time.Second)
		if err != nil || !got {
			t.Fatalf("WaitForOpencodeUserTurn() = (%v, %v), want (true, nil)", got, err)
		}
	})

	t.Run("rejects assistant and tool echoes", func(t *testing.T) {
		dbPath, db := newOpencodeTestDB(t)
		defer db.Close()
		insertSession(t, db, "ses", "/work", "", baseline.UnixMilli())
		insertMessage(t, db, "assistant", "ses", "assistant", baseline.UnixMilli()+1)
		insertPart(t, db, "assistant-part", "assistant", "ses", `{"type":"text","text":"needle"}`, baseline.UnixMilli()+1)
		insertMessage(t, db, "tool", "ses", "user", baseline.UnixMilli()+1)
		insertPart(t, db, "tool-part", "tool", "ses", `{"type":"tool","tool":"echo","state":{"input":"needle"}}`, baseline.UnixMilli()+1)
		got, err := WaitForOpencodeUserTurn(context.Background(), dbPath, "ses", baseline, "needle", 10*time.Millisecond)
		if err != nil || got {
			t.Fatalf("WaitForOpencodeUserTurn() = (%v, %v), want (false, nil)", got, err)
		}
	})

	t.Run("final scan catches late write", func(t *testing.T) {
		dbPath, db := newOpencodeTestDB(t)
		defer db.Close()
		insertSession(t, db, "ses", "/work", "", baseline.UnixMilli())
		afterInitialOpencodeWaitScanHookForTest = func() {
			insertMessage(t, db, "m", "ses", "user", baseline.UnixMilli()+1)
			insertPart(t, db, "p", "m", "ses", `{"type":"text","text":"needle"}`, baseline.UnixMilli()+1)
		}
		got, err := WaitForOpencodeUserTurn(context.Background(), dbPath, "ses", baseline, "needle", time.Millisecond)
		if err != nil || !got {
			t.Fatalf("WaitForOpencodeUserTurn() = (%v, %v), want final match", got, err)
		}
	})

	t.Run("context cancellation returns promptly", func(t *testing.T) {
		dbPath, db := newOpencodeTestDB(t)
		defer db.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		started := time.Now()
		got, err := WaitForOpencodeUserTurn(ctx, dbPath, "ses", baseline, "needle", time.Second)
		if err != nil || got || time.Since(started) > 100*time.Millisecond {
			t.Fatalf("cancellation = (%v, %v) in %s", got, err, time.Since(started))
		}
	})

	t.Run("reports malformed database", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bad.db")
		if err := writeBadDB(path); err != nil {
			t.Fatal(err)
		}
		_, err := WaitForOpencodeUserTurn(context.Background(), path, "ses", baseline, "needle", time.Second)
		if err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("error = %v, want database path", err)
		}
	})
}

func writeBadDB(path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rwc")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE bad (id INTEGER)`)
	return err
}

func TestWaitForOpencodeCaptureUserTurnWaitsForLateSession(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.GetOrCreateConversation(context.Background(), "card", "", ""); err != nil {
		t.Fatal(err)
	}
	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	baseline := time.Now().Add(-time.Millisecond).UnixMilli()
	if err := store.RegisterCapture(context.Background(), "@1", "card", OpencodeDBSentinelV2(OpencodeCaptureMeta{CorrelationID: "corr", Cwd: "/work", DBPath: dbPath, BaselineMs: baseline})); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		insertSessionTitled(t, db, "ses", "/work", "corr", baseline+1)
		insertMessage(t, db, "m", "ses", "user", baseline+1)
		insertPart(t, db, "p", "m", "ses", `{"type":"text","text":"needle"}`, baseline+1)
		capture, err := store.GetCapture(context.Background(), "@1")
		if err == nil {
			_ = DrainOpencodeDB(context.Background(), store, capture)
		}
	}()
	got, err := WaitForOpencodeCaptureUserTurn(context.Background(), store, "@1", "corr", "needle", time.Second)
	if err != nil || !got {
		t.Fatalf("capture wait = (%v, %v), want (true, nil)", got, err)
	}
}

func TestWaitForOpencodeCaptureUserTurnUsesClaimedResolvedSession(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.GetOrCreateConversation(context.Background(), "card", "", ""); err != nil {
		t.Fatal(err)
	}

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	baseline := time.Now().Add(-time.Second).UnixMilli()
	meta := OpencodeCaptureMeta{
		CorrelationID: "corr",
		Cwd:           "/work",
		DBPath:        dbPath,
		BaselineMs:    baseline,
	}
	if err := store.RegisterCapture(context.Background(), "@1", "card", OpencodeDBSentinelV2(meta)); err != nil {
		t.Fatal(err)
	}
	insertSessionTitled(t, db, "ses-stale", "/work", "corr", baseline-1)
	insertSessionTitled(t, db, "ses-claimed", "/work", "corr", baseline+1)
	// This pre-baseline part proves the verifier retains and observes the
	// launch baseline even after the capture path is rewritten on claim.
	insertMessage(t, db, "old", "ses-claimed", "user", baseline-1)
	insertPart(t, db, "old-part", "old", "ses-claimed", `{"type":"text","text":"needle"}`, baseline-1)
	capture, err := store.GetCapture(context.Background(), "@1")
	if err != nil {
		t.Fatal(err)
	}
	if err := DrainOpencodeDB(context.Background(), store, capture); err != nil {
		t.Fatal(err)
	}
	resolved, err := store.GetCapture(context.Background(), "@1")
	if err != nil {
		t.Fatal(err)
	}
	if IsOpencodeDBSentinel(resolved.LogfilePath) {
		t.Fatal("capture remained unresolved after DrainOpencodeDB")
	}

	// A prompt echo in another session must not satisfy the claimed reference.
	insertSession(t, db, "ses-other", "/work", "", baseline+1)
	insertMessage(t, db, "other", "ses-other", "user", baseline+1)
	insertPart(t, db, "other-part", "other", "ses-other", `{"type":"text","text":"needle"}`, baseline+1)
	insertMessage(t, db, "new", "ses-claimed", "user", baseline+1)
	insertPart(t, db, "new-part", "new", "ses-claimed", `{"type":"text","text":"needle"}`, baseline+1)

	got, err := WaitForOpencodeCaptureUserTurn(context.Background(), store, "@1", "corr", "needle", time.Second)
	if err != nil || !got {
		t.Fatalf("capture wait after claim = (%v, %v), want (true, nil)", got, err)
	}
}
