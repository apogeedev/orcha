package directorsess

import (
	"context"
	"log/slog"
	"testing"

	"orcha/internal/conversation"
	"orcha/internal/tmux"
)

type fakeWindowLister struct {
	windows []tmux.Window
	err     error
}

func (f *fakeWindowLister) ListWindows(context.Context, string) ([]tmux.Window, error) {
	return f.windows, f.err
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(nopWriter{}, nil))
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestReconcileCapturesSweepsClosedSessionAndPreservesConversationRow(t *testing.T) {
	ctx := context.Background()

	convStore, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open conversation store: %v", err)
	}
	defer convStore.Close()

	dirStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open director store: %v", err)
	}
	defer dirStore.Shutdown()

	sess, err := dirStore.Create(ctx, "claude", false, "", "@1")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := dirStore.Close(ctx, sess.ID); err != nil {
		t.Fatalf("close session: %v", err)
	}

	cardID := "director:" + sess.ID
	if _, err := convStore.GetOrCreateConversation(ctx, cardID, "title", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := convStore.RegisterCapture(ctx, "@1", cardID, "sentinel-path"); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	lister := &fakeWindowLister{windows: []tmux.Window{{ID: "@1", Index: 0}}}

	if err := ReconcileCaptures(ctx, convStore, dirStore, lister, "orcha", discardLogger()); err != nil {
		t.Fatalf("ReconcileCaptures() error = %v", err)
	}

	if _, err := convStore.GetCapture(ctx, "@1"); err == nil {
		t.Fatalf("expected capture for closed session to be removed")
	}
	if _, err := convStore.GetConversation(ctx, cardID); err != nil {
		t.Fatalf("conversation row should survive sweep: %v", err)
	}
}

func TestReconcileCapturesRetainsLiveSessionWithLiveWindow(t *testing.T) {
	ctx := context.Background()

	convStore, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open conversation store: %v", err)
	}
	defer convStore.Close()

	dirStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open director store: %v", err)
	}
	defer dirStore.Shutdown()

	sess, err := dirStore.Create(ctx, "claude", false, "", "@2")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	cardID := "director:" + sess.ID
	if _, err := convStore.GetOrCreateConversation(ctx, cardID, "title", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := convStore.RegisterCapture(ctx, "@2", cardID, "sentinel-path"); err != nil {
		t.Fatalf("register capture: %v", err)
	}
	if err := convStore.AdvanceOffset(ctx, "@2", 7); err != nil {
		t.Fatalf("advance offset: %v", err)
	}

	lister := &fakeWindowLister{windows: []tmux.Window{{ID: "@2", Index: 0}}}

	if err := ReconcileCaptures(ctx, convStore, dirStore, lister, "orcha", discardLogger()); err != nil {
		t.Fatalf("ReconcileCaptures() error = %v", err)
	}

	capture, err := convStore.GetCapture(ctx, "@2")
	if err != nil {
		t.Fatalf("expected capture for live session to be retained: %v", err)
	}
	if capture.LogfilePath != "sentinel-path" || capture.ByteOffset != 7 {
		t.Fatalf("capture = %+v, want unchanged logfile_path/byte_offset", capture)
	}
}

func TestReconcileCapturesSweepsSessionMissingFromDirectorStore(t *testing.T) {
	ctx := context.Background()

	convStore, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open conversation store: %v", err)
	}
	defer convStore.Close()

	dirStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open director store: %v", err)
	}
	defer dirStore.Shutdown()

	cardID := "director:d-ghost"
	if _, err := convStore.GetOrCreateConversation(ctx, cardID, "title", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := convStore.RegisterCapture(ctx, "@3", cardID, "sentinel-path"); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	lister := &fakeWindowLister{}

	if err := ReconcileCaptures(ctx, convStore, dirStore, lister, "orcha", discardLogger()); err != nil {
		t.Fatalf("ReconcileCaptures() error = %v", err)
	}

	if _, err := convStore.GetCapture(ctx, "@3"); err == nil {
		t.Fatalf("expected capture for missing session to be removed")
	}
}

func TestReconcileCapturesSweepsWindowGone(t *testing.T) {
	ctx := context.Background()

	convStore, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open conversation store: %v", err)
	}
	defer convStore.Close()

	dirStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open director store: %v", err)
	}
	defer dirStore.Shutdown()

	sess, err := dirStore.Create(ctx, "claude", false, "", "@4")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	cardID := "director:" + sess.ID
	if _, err := convStore.GetOrCreateConversation(ctx, cardID, "title", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := convStore.RegisterCapture(ctx, "@4", cardID, "sentinel-path"); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	// No windows currently live: the session's tmux_window ("@4") is gone.
	lister := &fakeWindowLister{}

	if err := ReconcileCaptures(ctx, convStore, dirStore, lister, "orcha", discardLogger()); err != nil {
		t.Fatalf("ReconcileCaptures() error = %v", err)
	}

	if _, err := convStore.GetCapture(ctx, "@4"); err == nil {
		t.Fatalf("expected capture with dead window to be removed")
	}
}

func TestReconcileCapturesIgnoresNonDirectorAndSharedDirectorCapture(t *testing.T) {
	ctx := context.Background()

	convStore, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open conversation store: %v", err)
	}
	defer convStore.Close()

	dirStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open director store: %v", err)
	}
	defer dirStore.Shutdown()

	if _, err := convStore.GetOrCreateConversation(ctx, "orcha-worker-1", "title", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := convStore.RegisterCapture(ctx, "@5", "orcha-worker-1", "sentinel-path"); err != nil {
		t.Fatalf("register capture: %v", err)
	}
	if _, err := convStore.GetOrCreateConversation(ctx, conversation.DirectorCardID, "Director", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := convStore.RegisterCapture(ctx, "@0", conversation.DirectorCardID, "sentinel-path"); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	// No live windows at all -- if these rows were treated as director
	// captures, both would be swept as "window gone".
	lister := &fakeWindowLister{}

	if err := ReconcileCaptures(ctx, convStore, dirStore, lister, "orcha", discardLogger()); err != nil {
		t.Fatalf("ReconcileCaptures() error = %v", err)
	}

	if _, err := convStore.GetCapture(ctx, "@5"); err != nil {
		t.Fatalf("non-director capture should survive: %v", err)
	}
	if _, err := convStore.GetCapture(ctx, "@0"); err != nil {
		t.Fatalf("shared dispatcher director capture should survive: %v", err)
	}
}
