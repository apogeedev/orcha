package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"orcha/internal/directorsess"
)

// tinyPNG is a minimal valid 1x1 PNG, long enough for http.DetectContentType
// to sniff it as image/png.
var tinyPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
	0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
	0x42, 0x60, 0x82,
}

func newUploadRequestNamed(t *testing.T, fieldName, filename string, data []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/director/uploads", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func newUploadRequest(t *testing.T, fieldName string, data []byte) *http.Request {
	t.Helper()
	return newUploadRequestNamed(t, fieldName, "whatever.bin", data)
}

// TestDirectorStagingUpload_ValidPNG covers acceptance criterion 5: a valid
// PNG upload returns 201 with an opaque id, no filesystem path, and the
// stored (sanitized) filename in "name".
func TestDirectorStagingUpload_ValidPNG(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	req := newUploadRequest(t, "file", tinyPNG)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatal("response has no id")
	}
	if strings.Contains(rr.Body.String(), projectDir) {
		t.Errorf("response body leaks the project dir / filesystem path: %s", rr.Body.String())
	}
	// The uploaded field's filename claimed ".bin"; the sniffed content is
	// image/png, so the server-forced extension must win (acceptance
	// criterion 8).
	if name, _ := body["name"].(string); name != "whatever.png" {
		t.Errorf(`name = %q, want "whatever.png"`, name)
	}
}

// TestDirectorStagingUpload_OversizeRejected covers acceptance criterion 5.
func TestDirectorStagingUpload_OversizeRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	big := make([]byte, 11<<20) // 11 MB, over the 10 MB limit
	copy(big, tinyPNG)
	req := newUploadRequest(t, "file", big)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorStagingUpload_BinaryRejected covers acceptance criterion 3: a
// binary file that is not one of the four supported image types is rejected
// with 415 and no file is written to disk.
func TestDirectorStagingUpload_BinaryRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	// ELF magic followed by NUL bytes: not an image, not valid text.
	elfish := append([]byte{0x7F, 'E', 'L', 'F'}, make([]byte, 32)...)
	req := newUploadRequest(t, "file", elfish)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415; body=%s", rr.Code, rr.Body.String())
	}
	entries, _ := os.ReadDir(directorsess.UploadDir(projectDir, "_staging"))
	if len(entries) != 0 {
		t.Errorf("rejected upload left %d entries on disk, want 0", len(entries))
	}
}

// TestDirectorStagingUpload_RenamedPDFRejected covers acceptance criterion 3:
// a PDF renamed to .png is rejected — its bytes are neither a sniffed image
// nor valid plain text.
func TestDirectorStagingUpload_RenamedPDFRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	pdfBytes := append([]byte("%PDF-1.4\n"), make([]byte, 64)...)
	req := newUploadRequestNamed(t, "file", "totally-a.png", pdfBytes)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorStagingUpload_PlainTextAccepted covers acceptance criteria 1
// and 2: any UTF-8 text file is accepted regardless of extension or absence
// of one.
func TestDirectorStagingUpload_PlainTextAccepted(t *testing.T) {
	t.Parallel()
	for _, filename := range []string{"spec.md", "notes.txt", "data.json", "table.csv", "run.log", "config.yaml", "noextension"} {
		filename := filename
		t.Run(filename, func(t *testing.T) {
			t.Parallel()
			projectDir := t.TempDir()
			store := openDirectorTestStore(t)
			reg := defaultTestRegistry(t)
			mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

			req := newUploadRequestNamed(t, "file", filename, []byte("# Title\n\nsome plain text content\n"))
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)

			if rr.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if name, _ := body["name"].(string); name != filename {
				t.Errorf("name = %q, want %q", name, filename)
			}
		})
	}
}

// TestDirectorStagingUpload_NulByteRejected covers acceptance criterion 4: a
// file containing a NUL byte is rejected with 415 even if its name ends in
// .md.
func TestDirectorStagingUpload_NulByteRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	req := newUploadRequestNamed(t, "file", "notes.md", []byte("hello\x00world"))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorStagingUpload_InvalidUTF8Rejected covers acceptance criterion
// 4: invalid UTF-8 is rejected with 415 even if its name ends in .md.
func TestDirectorStagingUpload_InvalidUTF8Rejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	req := newUploadRequestNamed(t, "file", "notes.md", []byte{0xff, 0xfe, 0xfd})
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorStagingUpload_SweepsOldEntries covers acceptance criterion 6:
// staged entries older than 24h are removed on the next staging upload;
// entries younger than 24h are not.
func TestDirectorStagingUpload_SweepsOldEntries(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	oldID := doStagingUpload(t, mux)
	freshID := doStagingUpload(t, mux)

	stagingDir := directorsess.UploadDir(projectDir, "_staging")
	oldPath := filepath.Join(stagingDir, oldID)
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(oldPath, old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	// Trigger the sweep with a third upload.
	doStagingUpload(t, mux)

	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("stale staged entry still present: err=%v", err)
	}
	if _, err := directorsess.ResolveStagingUpload(projectDir, freshID); err != nil {
		t.Errorf("fresh staged entry was swept: %v", err)
	}
}

// TestStagingSessionID_NeverCollidesWithSessionID covers acceptance
// criterion 7: the staging directory name cannot collide with a valid
// session id. Session ids are always "d-" prefixed (directorsess.newID); the
// staging directory name starts with an underscore instead.
func TestStagingSessionID_NeverCollidesWithSessionID(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	for i := 0; i < 50; i++ {
		sess, err := store.Create(context.Background(), "claude", false, "test", "")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if sess.ID == "_staging" {
			t.Fatalf("generated session id collided with the staging directory name")
		}
		if !strings.HasPrefix(sess.ID, "d-") {
			t.Fatalf("session id %q does not start with the expected d- prefix", sess.ID)
		}
	}
}

func doStagingUpload(t *testing.T, mux http.Handler) string {
	t.Helper()
	req := newUploadRequest(t, "file", tinyPNG)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal upload response: %v", err)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatal("upload response has no id")
	}
	return id
}

// doTextStagingUpload stages a plain-text attachment with the given filename
// and content, returning its id.
func doTextStagingUpload(t *testing.T, mux http.Handler, filename, content string) string {
	t.Helper()
	req := newUploadRequestNamed(t, "file", filename, []byte(content))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal upload response: %v", err)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatal("upload response has no id")
	}
	return id
}

// TestDirectorCreateSession_AttachmentsMovedAndMarkersAppended covers
// acceptance criterion 11: N attachment ids are moved out of staging into the
// session's upload dir, and the kickoff prompt ends with exactly N marker
// lines, in order, after the user text — one "[image: <path>]" for an image
// attachment and one "[file: <path>]" for a text attachment.
func TestDirectorCreateSession_AttachmentsMovedAndMarkersAppended(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	id1 := doStagingUpload(t, mux)
	id2 := doTextStagingUpload(t, mux, "brief.md", "# Brief\n")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand(exe+" hook pretooluse"))

	var spawnedSession directorsess.Session
	var spawnedPrompt string
	rt := &capturingRuntime{store: store, onSpawnPrompt: func(s directorsess.Session, prompt string) {
		spawnedSession = s
		spawnedPrompt = prompt
	}}
	mux2 := http.NewServeMux()
	DirectorHandlers(mux2, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	payload := `{"agent_name":"claude","prompt":"look at these","attachments":["` + id1 + `","` + id2 + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux2.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if spawnedSession.ID == "" {
		t.Fatal("Spawn was not called with a session")
	}

	wantPath1 := filepath.Join(directorsess.UploadDir(projectDir, spawnedSession.ID), id1, "whatever.png")
	wantPath2 := filepath.Join(directorsess.UploadDir(projectDir, spawnedSession.ID), id2, "brief.md")
	wantPrompt := "look at these\n\n[image: " + wantPath1 + "]\n[file: " + wantPath2 + "]"
	if spawnedPrompt != wantPrompt {
		t.Errorf("kickoff prompt = %q, want %q", spawnedPrompt, wantPrompt)
	}

	if _, err := os.Stat(wantPath1); err != nil {
		t.Errorf("attachment 1 not present in session upload dir: %v", err)
	}
	if _, err := os.Stat(wantPath2); err != nil {
		t.Errorf("attachment 2 not present in session upload dir: %v", err)
	}

	// Acceptance criterion 9: staging no longer holds the moved files.
	if _, err := directorsess.ResolveStagingUpload(projectDir, id1); err == nil {
		t.Error("attachment 1 still resolves in staging after create")
	}
	if _, err := directorsess.ResolveStagingUpload(projectDir, id2); err == nil {
		t.Error("attachment 2 still resolves in staging after create")
	}
}

// TestDirectorCreateSession_UnresolvedAttachmentRejected covers acceptance
// criterion 10: an attachment id that doesn't resolve is a 400, no session
// is created, and no tmux window is spawned.
func TestDirectorCreateSession_UnresolvedAttachmentRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand(exe+" hook pretooluse"))
	mux := buildDirectorMuxWithProjectDir(reg, store, rt, projectDir)

	before, err := store.List(context.Background(), false)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	payload := `{"agent_name":"claude","prompt":"hi","attachments":["deadbeefdeadbeefdeadbeefdeadbeef"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	if rt.spawnCalled {
		t.Error("Spawn must not be called when an attachment is unresolved")
	}
	after, err := store.List(context.Background(), false)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("session count changed: before=%d after=%d, want no new session", len(before), len(after))
	}
}

// TestDirectorCreateSession_DuplicateAttachmentRejected covers the review
// finding on orcha-wg2yy7: repeating the same attachment id twice must be a
// 400, not a 500 from a second failed move on an already-relocated file, and
// must not leave a closed session or a leaked upload dir behind.
func TestDirectorCreateSession_DuplicateAttachmentRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand(exe+" hook pretooluse"))
	mux := buildDirectorMuxWithProjectDir(reg, store, rt, projectDir)

	id := doStagingUpload(t, mux)

	before, err := store.List(context.Background(), false)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	payload := `{"agent_name":"claude","prompt":"hi","attachments":["` + id + `","` + id + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	if rt.spawnCalled {
		t.Error("Spawn must not be called when attachments contain a duplicate id")
	}
	after, err := store.List(context.Background(), false)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("session count changed: before=%d after=%d, want no new session", len(before), len(after))
	}
	// The attachment must still resolve in staging: rejecting the request must
	// not have moved it out from under a duplicate-id check.
	if _, err := directorsess.ResolveStagingUpload(projectDir, id); err != nil {
		t.Errorf("attachment no longer resolves in staging after a rejected duplicate request: %v", err)
	}
}

// TestDirectorCreateSession_SpawnFailureCleansUpMovedAttachments covers the
// review finding on orcha-wg2yy7: when Spawn fails after attachments have
// already been moved into the session's upload dir, the session upload dir
// must be removed rather than leaked.
func TestDirectorCreateSession_SpawnFailureCleansUpMovedAttachments(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand(exe+" hook pretooluse"))
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	id := doStagingUpload(t, mux)

	rt := &stubRuntime{store: store, spawnErr: fmt.Errorf("spawn failed")}
	mux2 := http.NewServeMux()
	DirectorHandlers(mux2, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	payload := `{"agent_name":"claude","prompt":"hi","attachments":["` + id + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux2.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.spawnCalled {
		t.Fatal("Spawn should have been called")
	}

	sessions, err := store.List(context.Background(), true)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var sessID string
	for _, s := range sessions {
		if s.Status == "closed" {
			sessID = s.ID
		}
	}
	if sessID == "" {
		t.Fatal("expected a closed session from the failed spawn")
	}
	if _, err := os.Stat(directorsess.UploadDir(projectDir, sessID)); !os.IsNotExist(err) {
		t.Errorf("session upload dir was not cleaned up after spawn failure: err=%v", err)
	}
}

// TestDirectorCreateSession_EmptyPromptWithAttachmentSucceeds covers
// acceptance criterion 14 (empty prompt/text, at least one attachment).
func TestDirectorCreateSession_EmptyPromptWithAttachmentSucceeds(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand(exe+" hook pretooluse"))
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	id := doStagingUpload(t, mux)

	payload := `{"agent_name":"claude","prompt":"","attachments":["` + id + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
}

// TestDirectorSendMessage_AttachmentsMovedAndMarkersAppended covers
// acceptance criterion 12: an existing session's follow-up message accepts
// an "attachments" array; each id is moved into the session upload dir and
// its marker is appended to the message text before delivery.
func TestDirectorSendMessage_AttachmentsMovedAndMarkersAppended(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	id := doTextStagingUpload(t, mux, "followup.md", "more detail\n")

	var sentText string
	rt := &capturingRuntime{store: store, onSendPrompt: func(_, text string) {
		sentText = text
	}}
	mux2 := http.NewServeMux()
	DirectorHandlers(mux2, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	payload := `{"text":"see attached","attachments":["` + id + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/messages", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux2.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}

	wantPath := filepath.Join(directorsess.UploadDir(projectDir, sess.ID), id, "followup.md")
	wantText := "see attached\n\n[file: " + wantPath + "]"
	if sentText != wantText {
		t.Errorf("sent text = %q, want %q", sentText, wantText)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Errorf("attachment not present in session upload dir: %v", err)
	}
	if _, err := directorsess.ResolveStagingUpload(projectDir, id); err == nil {
		t.Error("attachment still resolves in staging after send")
	}
}

// TestDirectorSendMessage_UnresolvedAttachmentRejected covers acceptance
// criterion 13: an unresolved attachment id is rejected with 400 before any
// file is moved and before any prompt is delivered.
func TestDirectorSendMessage_UnresolvedAttachmentRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	rt := newStubRuntime(store)
	mux := buildDirectorMuxWithProjectDir(reg, store, rt, projectDir)

	payload := `{"text":"hi","attachments":["deadbeefdeadbeefdeadbeefdeadbeef"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/messages", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	if rt.sendCalled {
		t.Error("SendPrompt must not be called when an attachment is unresolved")
	}
}

// TestDirectorSendMessage_DuplicateAttachmentRejected covers acceptance
// criterion 13: a duplicate attachment id is rejected with 400 before any
// file is moved.
func TestDirectorSendMessage_DuplicateAttachmentRejected(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := doStagingUpload(t, mux)

	rt := newStubRuntime(store)
	mux2 := http.NewServeMux()
	DirectorHandlers(mux2, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	payload := `{"text":"hi","attachments":["` + id + `","` + id + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/messages", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux2.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	if rt.sendCalled {
		t.Error("SendPrompt must not be called when attachments contain a duplicate id")
	}
	if _, err := directorsess.ResolveStagingUpload(projectDir, id); err != nil {
		t.Errorf("attachment no longer resolves in staging after a rejected duplicate request: %v", err)
	}
}

// TestDirectorSendMessage_EmptyTextWithAttachmentSucceeds covers acceptance
// criterion 14 for the follow-up-message path.
func TestDirectorSendMessage_EmptyTextWithAttachmentSucceeds(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	mux := buildDirectorMuxWithProjectDir(reg, store, newStubRuntime(store), projectDir)

	sess, err := store.Create(context.Background(), "claude", false, "test", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := doStagingUpload(t, mux)

	rt := newStubRuntime(store)
	mux2 := http.NewServeMux()
	DirectorHandlers(mux2, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	payload := `{"text":"","attachments":["` + id + `"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions/"+sess.ID+"/messages", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	mux2.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.sendCalled {
		t.Error("SendPrompt should have been called")
	}
}
