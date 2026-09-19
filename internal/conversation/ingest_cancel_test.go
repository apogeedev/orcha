package conversation

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"orcha/internal/directorobs"
)

// countingErrContext wraps a real, live context but overrides Err() to
// return context.Canceled once it has been called more than threshold
// times. Done() and Value() delegate to the embedded context untouched, so
// it does not interfere with any internal cancellation plumbing (e.g.
// database/sql selecting on ctx.Done()) — only explicit ctx.Err() checks
// observe the simulated cancellation.
type countingErrContext struct {
	context.Context
	calls     *int32
	threshold int32
}

func (c countingErrContext) Err() error {
	n := atomic.AddInt32(c.calls, 1)
	if n > c.threshold {
		return context.Canceled
	}
	return nil
}

// TestDrainAll_AlreadyCanceled_NoWarningsNoCounter covers AC1: a drainAll
// pass invoked with an already-canceled context must not log
// conversation.ingest.list_failed or conversation.ingest.capture_failed, and
// must not increment the director capture-failure counter, even with
// multiple registered captures.
func TestDrainAll_AlreadyCanceled_NoWarningsNoCounter(t *testing.T) {
	h := &captureObsHandler{}
	setDefaultLogger(t, h)

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	bg := context.Background()
	for _, id := range []string{"director:sess-a", "orcha-agent-b"} {
		if _, err := store.GetOrCreateConversation(bg, id, "title", "desc"); err != nil {
			t.Fatalf("GetOrCreateConversation(%s): %v", id, err)
		}
		if err := store.RegisterCapture(bg, "win-"+id, id, filepath.Join(root, id+".log")); err != nil {
			t.Fatalf("RegisterCapture(%s): %v", id, err)
		}
	}

	before := directorobs.CaptureFailureCount()

	canceledCtx, cancel := context.WithCancel(bg)
	cancel()

	ingester := NewIngester(store, 0)
	ingester.drainAll(canceledCtx)

	if got := directorobs.CaptureFailureCount() - before; got != 0 {
		t.Errorf("CaptureFailureCount delta = %d, want 0", got)
	}
	for _, r := range h.records {
		if r.Message == "conversation.ingest.list_failed" || r.Message == "conversation.ingest.capture_failed" {
			t.Errorf("unexpected log on already-canceled pass: %s", r.Message)
		}
	}
}

// TestDrainAll_CanceledMidPass_StopsRemainingCaptures covers AC2: when the
// context is canceled part-way through a multi-capture pass, drainAll stops
// immediately — captures after the cancellation point are never drained.
func TestDrainAll_CanceledMidPass_StopsRemainingCaptures(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	bg := context.Background()
	ids := []string{"orcha-agent-1", "orcha-agent-2", "orcha-agent-3"}
	for i, id := range ids {
		if _, err := store.GetOrCreateConversation(bg, id, "title", "desc"); err != nil {
			t.Fatalf("GetOrCreateConversation(%s): %v", id, err)
		}
		logfile := filepath.Join(root, id+".log")
		if err := os.WriteFile(logfile, []byte("payload\n"), 0o644); err != nil {
			t.Fatalf("write logfile: %v", err)
		}
		if err := store.RegisterCapture(bg, "win-"+id, id, logfile); err != nil {
			t.Fatalf("RegisterCapture(%s): %v", id, err)
		}
		// Space out started_at so ListCaptures ORDER BY started_at is
		// deterministic across the three rows.
		_ = i
		time.Sleep(2 * time.Millisecond)
	}

	// drainAll checks ctx.Err() once on entry, then once per capture before
	// DrainOne. threshold=2 lets the entry check and the first capture's
	// check pass (calls 1, 2), then cancels before the second capture's
	// check (call 3) — so exactly one capture should be drained.
	var calls int32
	fakeCtx := countingErrContext{Context: bg, calls: &calls, threshold: 2}

	ingester := NewIngester(store, 0)
	ingester.drainAll(fakeCtx)

	drained := 0
	for _, id := range ids {
		conv, err := store.GetConversation(bg, id)
		if err != nil {
			t.Fatalf("GetConversation(%s): %v", id, err)
		}
		if conv.RawHistory != "" {
			drained++
		}
	}
	if drained != 1 {
		t.Errorf("drained captures = %d, want 1 (pass should stop at cancellation point)", drained)
	}
}

// TestIngesterRun_CanceledBeforeTick_SkipsDrainAll covers the Run ticker
// guard: when ctx is already canceled by the time the ticker fires, Run must
// not enter drainAll for that tick.
func TestIngesterRun_CanceledBeforeTick_SkipsDrainAll(t *testing.T) {
	h := &captureObsHandler{}
	setDefaultLogger(t, h)

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	bg := context.Background()
	if _, err := store.GetOrCreateConversation(bg, "director:sess-x", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(bg, "win-x", "director:sess-x", filepath.Join(root, "missing.log")); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	ctx, cancel := context.WithCancel(bg)
	cancel()

	if err := NewIngester(store, time.Millisecond).Run(ctx); err == nil {
		t.Fatalf("Run returned nil error, want ctx.Err()")
	}
	for _, r := range h.records {
		if r.Message == "conversation.ingest.capture_failed" {
			t.Errorf("unexpected capture_failed log after cancellation: %v", r)
		}
	}
	_ = slog.Default()
}
