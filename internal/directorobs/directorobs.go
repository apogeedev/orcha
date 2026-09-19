// Package directorobs provides a shared observability surface for
// director-session capture failures: a structured Error log plus a
// process-wide counter that both internal/directorsess and
// internal/conversation can increment without creating an import cycle.
package directorobs

import (
	"log/slog"
	"sync/atomic"
)

var captureFailureCount atomic.Int64

// RecordCaptureFailure emits a single slog record at Error level with the
// given event name and attributes, then increments the process-wide capture
// failure counter. Use event names prefixed with "director.capture.".
func RecordCaptureFailure(logger *slog.Logger, event string, attrs ...slog.Attr) {
	logger.LogAttrs(nil, slog.LevelError, event, attrs...)
	captureFailureCount.Add(1)
}

// CaptureFailureCount returns the cumulative number of director capture
// failures recorded since process start.
func CaptureFailureCount() int64 {
	return captureFailureCount.Load()
}
