package conversation

import (
	"context"
	"log/slog"
	"testing"

	"orcha/internal/directorobs"
)

// captureObsHandler records slog records for assertion.
type captureObsHandler struct {
	records []slog.Record
}

func (h *captureObsHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureObsHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r)
	return nil
}
func (h *captureObsHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureObsHandler) WithGroup(string) slog.Handler      { return h }

// setDefaultLogger temporarily overrides slog.Default for the duration of the test.
func setDefaultLogger(t *testing.T, h slog.Handler) {
	t.Helper()
	orig := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(orig) })
}

// TestDrainAll_DirectorCaptureFailed_LogsErrorAndIncrementsCounter verifies that
// when a director-prefixed capture fails to drain, drainAll logs at Error level
// with event "director.capture.ingest_failed" AND increments CaptureFailureCount.
// The existing Warn-level "conversation.ingest.capture_failed" must also be present.
func TestDrainAll_DirectorCaptureFailed_LogsErrorAndIncrementsCounter(t *testing.T) {
	h := &captureObsHandler{}
	setDefaultLogger(t, h)

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	// Register a director-prefixed capture whose logfile does not exist so
	// DrainOne returns a not-found error via the legacy os.Open path.
	if _, err := store.GetOrCreateConversation(ctx, "director:sess-test", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	nonExistent := root + "/does-not-exist.log"
	if err := store.RegisterCapture(ctx, "win-director", "director:sess-test", nonExistent); err != nil {
		t.Fatalf("RegisterCapture director: %v", err)
	}

	before := directorobs.CaptureFailureCount()

	ingester := NewIngester(store, 0)
	ingester.drainAll(ctx)

	// Counter must have incremented by exactly one for the director capture.
	if got := directorobs.CaptureFailureCount() - before; got != 1 {
		t.Errorf("CaptureFailureCount delta = %d, want 1", got)
	}

	// Must have logged a Warn record (the existing generic log).
	var warnFound, errorFound bool
	for _, r := range h.records {
		if r.Level == slog.LevelWarn && r.Message == "conversation.ingest.capture_failed" {
			warnFound = true
		}
		if r.Level == slog.LevelError && r.Message == "director.capture.ingest_failed" {
			errorFound = true
		}
	}
	if !warnFound {
		t.Error("expected Warn log conversation.ingest.capture_failed not found")
	}
	if !errorFound {
		t.Error("expected Error log director.capture.ingest_failed not found")
	}
}

// TestDrainAll_NonDirectorCaptureFailed_NoDirectorCounter verifies that when a
// non-director capture fails to drain, the director CaptureFailureCount is NOT
// incremented (only the existing Warn log is emitted).
func TestDrainAll_NonDirectorCaptureFailed_NoDirectorCounter(t *testing.T) {
	h := &captureObsHandler{}
	setDefaultLogger(t, h)

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-agent-1", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	nonExistent := root + "/also-missing.log"
	if err := store.RegisterCapture(ctx, "win-agent", "orcha-agent-1", nonExistent); err != nil {
		t.Fatalf("RegisterCapture agent: %v", err)
	}

	before := directorobs.CaptureFailureCount()

	ingester := NewIngester(store, 0)
	ingester.drainAll(ctx)

	// Director counter must NOT increase.
	if got := directorobs.CaptureFailureCount() - before; got != 0 {
		t.Errorf("CaptureFailureCount incremented by %d for non-director capture, want 0", got)
	}

	// The existing Warn log must still be present.
	var warnFound bool
	for _, r := range h.records {
		if r.Level == slog.LevelWarn && r.Message == "conversation.ingest.capture_failed" {
			warnFound = true
		}
	}
	if !warnFound {
		t.Error("expected Warn log conversation.ingest.capture_failed not found for agent capture")
	}
}
