package conversation

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestOnWindowClosedFlushesAndRemovesCaptureOnly(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	logfile := filepath.Join(root, "capture.log")
	if err := os.WriteFile(logfile, []byte("before\nfinal \x1b[32mtail\x1b[0m\n"), 0o644); err != nil {
		t.Fatalf("write logfile: %v", err)
	}

	store, err := Open(root)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if _, err := store.GetOrCreateConversation(ctx, "orcha-reap", "title", "description"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@42", "orcha-reap", logfile); err != nil {
		t.Fatalf("register capture: %v", err)
	}
	if err := store.AdvanceOffset(ctx, "@42", int64(len("before\n"))); err != nil {
		t.Fatalf("advance offset: %v", err)
	}

	var stopped []string
	if err := OnWindowClosed(ctx, store, "@42", WithStopPipeFunc(func(_ context.Context, windowID string) error {
		stopped = append(stopped, windowID)
		return nil
	})); err != nil {
		t.Fatalf("OnWindowClosed() error = %v", err)
	}

	if len(stopped) != 1 || stopped[0] != "@42" {
		t.Fatalf("stopped = %v, want [@42]", stopped)
	}
	if _, err := os.Stat(logfile); !os.IsNotExist(err) {
		t.Fatalf("logfile stat err = %v, want not exist", err)
	}
	captures, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("list captures: %v", err)
	}
	if len(captures) != 0 {
		t.Fatalf("captures = %+v, want none", captures)
	}

	conv, err := store.GetConversation(ctx, "orcha-reap")
	if err != nil {
		t.Fatalf("get conversation: %v", err)
	}
	if conv.RawHistory != "final \x1b[32mtail\x1b[0m\n" {
		t.Fatalf("raw history = %q", conv.RawHistory)
	}
	if conv.PlainHistory != "final tail\n" {
		t.Fatalf("plain history = %q", conv.PlainHistory)
	}
	if conv.Title != "title" || conv.Description != "description" {
		t.Fatalf("conversation metadata = (%q, %q)", conv.Title, conv.Description)
	}
}

func TestOnWindowClosedSkipsDirectorCaptureCleanup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	logfile := filepath.Join(root, "director.log")
	if err := os.WriteFile(logfile, []byte("director tail\n"), 0o644); err != nil {
		t.Fatalf("write logfile: %v", err)
	}

	store, err := Open(root)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if _, err := store.GetOrCreateConversation(ctx, DirectorCardID, "Director", "Orcha dispatcher window"); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@0", DirectorCardID, logfile); err != nil {
		t.Fatalf("register capture: %v", err)
	}

	var stopped []string
	if err := OnWindowClosed(ctx, store, "@0", WithStopPipeFunc(func(_ context.Context, windowID string) error {
		stopped = append(stopped, windowID)
		return nil
	})); err != nil {
		t.Fatalf("OnWindowClosed() error = %v", err)
	}

	if len(stopped) != 0 {
		t.Fatalf("stopped = %v, want none", stopped)
	}
	if _, err := os.Stat(logfile); err != nil {
		t.Fatalf("logfile stat err = %v, want still present", err)
	}
	capture, err := store.GetCapture(ctx, "@0")
	if err != nil {
		t.Fatalf("GetCapture() error = %v", err)
	}
	if capture.CardID != DirectorCardID || capture.ByteOffset != int64(len("director tail\n")) {
		t.Fatalf("capture = %+v, want director capture with drained offset", capture)
	}
}
