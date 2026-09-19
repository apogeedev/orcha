package directorsess

import (
	"context"
	"os"
	"testing"
)

// TestSendPrompt_NoAttachmentParameter verifies SendPrompt no longer accepts
// or produces attachment markers: it is a 4-arg call and plain text passes
// through byte-identical, per orcha-wg2yy7 (attachments moved off the
// in-session composer entirely).
func TestSendPrompt_NoAttachmentParameter(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"send-keys": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@22")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := rt.SendPrompt(context.Background(), sess.ID, "plain text", false); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}

	skCalls := fr.calledWith("send-keys")
	sentText, ok := extractSendKeysText(skCalls[0])
	if !ok {
		t.Fatalf("no -l arg in send-keys call: %v", skCalls[0])
	}
	if sentText != "plain text" {
		t.Errorf("text sent to pane = %q, want byte-identical %q", sentText, "plain text")
	}

	msgs, err := store.Messages(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if storedText := extractStoredText(t, msgs[0].Payload); storedText != "plain text" {
		t.Errorf("stored text = %q, want byte-identical %q", storedText, "plain text")
	}
}

// TestClose_RemovesUploadDir covers acceptance criterion 17 (Close path).
func TestClose_RemovesUploadDir(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"kill-window": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@23")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, _, err := SaveUpload(rt.projectDir, sess.ID, []byte("fake png bytes"), "image/png", "attachment.png"); err != nil {
		t.Fatalf("SaveUpload: %v", err)
	}
	dir := UploadDir(rt.projectDir, sess.ID)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("upload dir missing before Close: %v", err)
	}

	if err := rt.Close(context.Background(), sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("upload dir still exists after Close: err=%v", err)
	}
}

// TestEndSession_RemovesUploadDir covers acceptance criterion 17 (EndSession path).
func TestEndSession_RemovesUploadDir(t *testing.T) {
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"kill-window": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@24")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, _, err := SaveUpload(rt.projectDir, sess.ID, []byte("fake png bytes"), "image/png", "attachment.png"); err != nil {
		t.Fatalf("SaveUpload: %v", err)
	}
	dir := UploadDir(rt.projectDir, sess.ID)

	if err := rt.EndSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("EndSession: %v", err)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("upload dir still exists after EndSession: err=%v", err)
	}
}

// TestClose_SurvivesUploadDirRemovalFailure covers acceptance criterion 18:
// a failure to remove the upload directory must not fail Close. Skipped when
// running as root, since root bypasses the directory permission this test
// relies on to induce a removal failure.
func TestClose_SurvivesUploadDirRemovalFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: directory permissions do not block removal")
	}
	store := openTestStoreRT(t)
	fr := newFakeRunner(map[string]string{"kill-window": ""})
	rt := makeRuntimeWithFake(t, store, fr)

	sess, err := store.Create(context.Background(), "claude", false, "test", "@25")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, _, err := SaveUpload(rt.projectDir, sess.ID, []byte("fake png bytes"), "image/png", "attachment.png"); err != nil {
		t.Fatalf("SaveUpload: %v", err)
	}
	dir := UploadDir(rt.projectDir, sess.ID)
	// Strip write permission on the upload dir itself so RemoveAll cannot
	// unlink the file it contains.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod upload dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if err := rt.Close(context.Background(), sess.ID); err != nil {
		t.Fatalf("Close must not fail when upload dir removal fails: %v", err)
	}
}
