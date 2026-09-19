package directorsess

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
	"orcha/internal/directorobs"
	"orcha/internal/tmux"
)

// captureTestHandler is a slog.Handler that records all log records.
type captureTestHandler struct {
	records []slog.Record
}

func (h *captureTestHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureTestHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r)
	return nil
}
func (h *captureTestHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureTestHandler) WithGroup(string) slog.Handler      { return h }

// withDefaultLogger temporarily replaces slog.Default with a logger backed by
// h and restores the original on test cleanup.
func withDefaultLogger(t *testing.T, h slog.Handler) {
	t.Helper()
	orig := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(orig) })
}

// makeSpawnableCodexRuntime creates a Runtime with a fake tmux and a codex agent registry.
func makeSpawnableCodexRuntime(t *testing.T, store *Store) (*Runtime, *fakeRunner) {
	t.Helper()
	agents := agentcfg.MergeWithDefaults([]agentcfg.Agent{
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "gpt-5",
			CodexPermMode: agentruntime.CodexPermissionAuto},
	})
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	fr := newFakeRunner(map[string]string{"new-window": "@codex99"})
	tc := tmux.New(tmux.WithRunner(fr.run))
	rt := NewRuntime(store, tc, reg, "test-session", t.TempDir(), "", nil)
	rt.readyFn = func(_ context.Context, _ string) error { return nil }
	return rt, fr
}

// TestSpawnClaude_PersistFailure_LogsErrorAndIncrementsCounter verifies that a
// failed AppendMessage in the Spawn (Claude) path emits an Error-level log with
// event "director.capture.persist_failed" and increments CaptureFailureCount.
func TestSpawnClaude_PersistFailure_LogsErrorAndIncrementsCounter(t *testing.T) {
	h := &captureTestHandler{}
	withDefaultLogger(t, h)

	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window": "@spawn-obs1",
		"send-keys":  "",
	})
	rt := makeRuntimeWithFake(t, store, fr)

	wantErr := errors.New("disk full")
	rt.appendMessageFn = func(_ context.Context, _, _ string, _ json.RawMessage) (Message, error) {
		return Message{}, wantErr
	}

	before := directorobs.CaptureFailureCount()
	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "kickoff", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	// Counter must have incremented by exactly one.
	if got := directorobs.CaptureFailureCount() - before; got != 1 {
		t.Errorf("CaptureFailureCount delta = %d, want 1", got)
	}

	// Must have logged an Error record with the expected event.
	var errorRecs []slog.Record
	for _, r := range h.records {
		if r.Level == slog.LevelError {
			errorRecs = append(errorRecs, r)
		}
	}
	if len(errorRecs) == 0 {
		t.Fatal("no Error-level log record captured")
	}
	const wantEvent = "director.capture.persist_failed"
	found := false
	for _, r := range errorRecs {
		if r.Message == wantEvent {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no Error record with message %q; got %v", wantEvent, errorRecs)
	}
}

// TestSpawnCodex_PersistFailure_LogsErrorAndIncrementsCounter verifies that a
// failed AppendMessage in the spawnCodex path emits an Error-level log with
// event "director.capture.persist_failed" and increments CaptureFailureCount.
func TestSpawnCodex_PersistFailure_LogsErrorAndIncrementsCounter(t *testing.T) {
	h := &captureTestHandler{}
	withDefaultLogger(t, h)

	store := openTestStoreRT(t)
	rt, _ := makeSpawnableCodexRuntime(t, store)

	wantErr := errors.New("write failed")
	rt.appendMessageFn = func(_ context.Context, _, _ string, _ json.RawMessage) (Message, error) {
		return Message{}, wantErr
	}

	before := directorobs.CaptureFailureCount()
	sess, err := store.Create(context.Background(), "codex", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rt.Spawn(context.Background(), sess, "kickoff", false); err != nil {
		t.Fatalf("Spawn codex: %v", err)
	}

	if got := directorobs.CaptureFailureCount() - before; got != 1 {
		t.Errorf("CaptureFailureCount delta = %d, want 1", got)
	}

	var errorRecs []slog.Record
	for _, r := range h.records {
		if r.Level == slog.LevelError {
			errorRecs = append(errorRecs, r)
		}
	}
	if len(errorRecs) == 0 {
		t.Fatal("no Error-level log record captured")
	}
	const wantEvent = "director.capture.persist_failed"
	found := false
	for _, r := range errorRecs {
		if r.Message == wantEvent {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no Error record with message %q; got %v", wantEvent, errorRecs)
	}
}

// TestSpawnClaude_PersistSuccess_NoCounter verifies that a successful
// AppendMessage in the Spawn path does NOT increment CaptureFailureCount.
func TestSpawnClaude_PersistSuccess_NoCounter(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{
		"new-window": "@spawn-obs2",
		"send-keys":  "",
	})
	rt := makeRuntimeWithFake(t, store, fr)

	before := directorobs.CaptureFailureCount()
	sess := makeSpawnableSession(t, store)
	if err := rt.Spawn(context.Background(), sess, "kickoff", false); err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if got := directorobs.CaptureFailureCount() - before; got != 0 {
		t.Errorf("CaptureFailureCount unexpectedly incremented by %d on success", got)
	}
}
