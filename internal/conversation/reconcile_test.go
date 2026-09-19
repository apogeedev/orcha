package conversation

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReconcileWorkerCapturesRemovesStaleKeepsLiveAndDirector(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// Stale worker capture: window no longer live.
	if _, err := store.GetOrCreateConversation(ctx, "orcha-stale", "stale", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	staleSentinel := CodexJSONLSentinel(root, time.Now().Add(-time.Hour))
	if err := store.RegisterCapture(ctx, "@stale", "orcha-stale", staleSentinel); err != nil {
		t.Fatalf("register stale capture: %v", err)
	}

	// Live worker capture: window still present.
	if _, err := store.GetOrCreateConversation(ctx, "orcha-live", "live", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	liveSentinel := CodexJSONLSentinel(root, time.Now().Add(-time.Hour))
	if err := store.RegisterCapture(ctx, "@live", "orcha-live", liveSentinel); err != nil {
		t.Fatalf("register live capture: %v", err)
	}

	// Director-session capture (owned by directorsess.ReconcileCaptures):
	// must never be touched here even though its window is not live.
	if _, err := store.GetOrCreateConversation(ctx, "director:sess1", "dir", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@dirsess", "director:sess1", CodexJSONLSentinel(root, time.Now())); err != nil {
		t.Fatalf("register director-session capture: %v", err)
	}

	// Persistent dispatcher capture: must never be touched here.
	if _, err := store.GetOrCreateConversation(ctx, DirectorCardID, "Director", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@director", DirectorCardID, CodexJSONLSentinel(root, time.Now())); err != nil {
		t.Fatalf("register director capture: %v", err)
	}

	if err := ReconcileWorkerCaptures(ctx, store, []string{"@live"}, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("ReconcileWorkerCaptures() error = %v", err)
	}

	remaining := make(map[string]bool)
	captures, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("list captures: %v", err)
	}
	for _, c := range captures {
		remaining[c.WindowID] = true
	}

	if remaining["@stale"] {
		t.Error("stale worker capture should have been removed")
	}
	if !remaining["@live"] {
		t.Error("live worker capture should have been preserved")
	}
	if !remaining["@dirsess"] {
		t.Error("director-session capture must be left to directorsess.ReconcileCaptures")
	}
	if !remaining["@director"] {
		t.Error("persistent dispatcher capture must never be removed")
	}
}

func TestReconcileWorkerCapturesDeletesUnresolvedSentinelWithoutDraining(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if _, err := store.GetOrCreateConversation(ctx, "orcha-unresolved", "title", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	// An unresolved sentinel whose target file does not exist: draining it
	// would attempt discovery and could bind to an unrelated future
	// transcript. It must be deleted outright.
	sentinel := CodexJSONLSentinel(filepath.Join(root, "nonexistent-cwd"), time.Now())
	if err := store.RegisterCapture(ctx, "@ghost", "orcha-unresolved", sentinel); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	if err := ReconcileWorkerCaptures(ctx, store, nil, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("ReconcileWorkerCaptures() error = %v", err)
	}

	if _, err := store.GetCapture(ctx, "@ghost"); err == nil {
		t.Fatal("unresolved sentinel capture should have been deleted")
	}
}

func TestReconcileWorkerCapturesDrainsResolvedTranscriptBeforeDeleting(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	logfile := filepath.Join(root, "capture.log")
	if err := os.WriteFile(logfile, []byte("final message\n"), 0o644); err != nil {
		t.Fatalf("write logfile: %v", err)
	}
	store, err := Open(root)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if _, err := store.GetOrCreateConversation(ctx, "orcha-resolved", "title", "desc"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@resolved", "orcha-resolved", logfile); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	if err := ReconcileWorkerCaptures(ctx, store, nil, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("ReconcileWorkerCaptures() error = %v", err)
	}

	if _, err := store.GetCapture(ctx, "@resolved"); err == nil {
		t.Fatal("resolved capture row should have been removed")
	}
	conv, err := store.GetConversation(ctx, "orcha-resolved")
	if err != nil {
		t.Fatalf("get conversation: %v", err)
	}
	if conv.RawHistory == "" {
		t.Fatal("expected final transcript content to be drained before deletion")
	}
}
