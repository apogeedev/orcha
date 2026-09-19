package directorobs

import (
	"context"
	"errors"
	"log/slog"
	"testing"
)

// captureHandler is a slog.Handler that collects records for assertion.
type captureHandler struct {
	records []slog.Record
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r)
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func TestRecordCaptureFailure_LogsAtErrorLevelAndIncrementsCounter(t *testing.T) {
	captureFailureCount.Store(0)
	h := &captureHandler{}
	logger := slog.New(h)

	RecordCaptureFailure(logger, "director.capture.persist_failed",
		slog.String("session_id", "sess-1"),
		slog.String("message_type", "user"),
		slog.Any("err", errors.New("disk full")),
	)

	if len(h.records) != 1 {
		t.Fatalf("want 1 log record, got %d", len(h.records))
	}
	r := h.records[0]
	if r.Level != slog.LevelError {
		t.Errorf("want level Error, got %v", r.Level)
	}
	if r.Message != "director.capture.persist_failed" {
		t.Errorf("want message %q, got %q", "director.capture.persist_failed", r.Message)
	}
	if got := CaptureFailureCount(); got != 1 {
		t.Errorf("CaptureFailureCount() = %d, want 1", got)
	}
}

func TestRecordCaptureFailure_CounterAccumulates(t *testing.T) {
	captureFailureCount.Store(0)
	h := &captureHandler{}
	logger := slog.New(h)

	RecordCaptureFailure(logger, "director.capture.persist_failed")
	RecordCaptureFailure(logger, "director.capture.ingest_failed")

	if got := CaptureFailureCount(); got != 2 {
		t.Errorf("CaptureFailureCount() = %d, want 2", got)
	}
}
