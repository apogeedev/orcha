package directorsess

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveUpload_ResolveUpload_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	id, name, err := SaveUpload(dir, "sess", []byte("data"), "image/png", "photo.png")
	if err != nil {
		t.Fatalf("SaveUpload: %v", err)
	}
	if name != "photo.png" {
		t.Errorf("storedName = %q, want %q", name, "photo.png")
	}
	path, err := ResolveUpload(dir, "sess", id)
	if err != nil {
		t.Fatalf("ResolveUpload: %v", err)
	}
	if filepath.Base(path) != "photo.png" {
		t.Errorf("resolved path = %q, want basename %q", path, "photo.png")
	}
}

// TestSaveUpload_ForcesImageExtension covers acceptance criterion 8: an
// image whose filename claims a different type is stored with the extension
// of its sniffed type, never the claimed one.
func TestSaveUpload_ForcesImageExtension(t *testing.T) {
	dir := t.TempDir()
	id, name, err := SaveUpload(dir, "sess", []byte("data"), "image/png", "notes.md")
	if err != nil {
		t.Fatalf("SaveUpload: %v", err)
	}
	if name != "notes.png" {
		t.Errorf("storedName = %q, want %q", name, "notes.png")
	}
	path, err := ResolveUpload(dir, "sess", id)
	if err != nil {
		t.Fatalf("ResolveUpload: %v", err)
	}
	if !strings.HasSuffix(path, ".png") {
		t.Errorf("resolved path %q does not end in .png", path)
	}
}

// TestSaveUpload_PreservesTextFilename covers acceptance criterion 6: a
// non-image (text) upload preserves the caller's filename verbatim (after
// sanitization), extension and all.
func TestSaveUpload_PreservesTextFilename(t *testing.T) {
	dir := t.TempDir()
	_, name, err := SaveUpload(dir, "sess", []byte("# hello\n"), "text/plain; charset=utf-8", "spec.md")
	if err != nil {
		t.Fatalf("SaveUpload: %v", err)
	}
	if name != "spec.md" {
		t.Errorf("storedName = %q, want %q", name, "spec.md")
	}
}

// TestSaveUpload_SanitizesFilename covers acceptance criterion 7: path
// separators, "..", and characters outside [A-Za-z0-9._-] cannot escape the
// upload directory or produce a dotfile; an empty/fully-stripped name still
// yields a usable file; an over-long name is truncated.
func TestSaveUpload_SanitizesFilename(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		want string
	}{
		{"../../etc/passwd", "passwd"},
		{"..", "file"},
		{"...", "file"},
		{"", "file"},
		{"a/b/c.txt", "c.txt"},
		{"weird name!@#.txt", "weird_name___.txt"},
		{strings.Repeat("x", 200) + ".txt", strings.Repeat("x", 100)},
	}
	for _, tc := range cases {
		_, name, err := SaveUpload(dir, "sess", []byte("data"), "text/plain", tc.name)
		if err != nil {
			t.Fatalf("SaveUpload(%q): %v", tc.name, err)
		}
		if name != tc.want {
			t.Errorf("SaveUpload(%q) storedName = %q, want %q", tc.name, name, tc.want)
		}
		if strings.HasPrefix(name, ".") || strings.Contains(name, "/") || strings.Contains(name, "..") {
			t.Errorf("SaveUpload(%q) storedName = %q is unsafe", tc.name, name)
		}
	}
}

func TestResolveUpload_UnknownID(t *testing.T) {
	dir := t.TempDir()
	if _, err := ResolveUpload(dir, "sess", "deadbeefdeadbeefdeadbeefdeadbeef"); !errors.Is(err, ErrUploadNotFound) {
		t.Errorf("err = %v, want ErrUploadNotFound", err)
	}
}

// TestResolveUpload_RejectsPathTraversal guards against a crafted id being
// used to escape the session's upload directory. Covers acceptance
// criterion 9: only exactly 32 lowercase hex characters is accepted.
func TestResolveUpload_RejectsPathTraversal(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{
		"../secret",
		"..%2Fsecret",
		"/etc/passwd",
		"a",
		"",
		"deadbeefdeadbeefdeadbeefdeadbeef.exe",
		"deadbeefdeadbeefdeadbeefdeadbeef/../x",
		"DEADBEEFDEADBEEFDEADBEEFDEADBEEF",
	} {
		if _, err := ResolveUpload(dir, "sess", id); !errors.Is(err, ErrUploadNotFound) {
			t.Errorf("ResolveUpload(%q) err = %v, want ErrUploadNotFound", id, err)
		}
	}
}

func TestResolveUpload_WrongSessionRejected(t *testing.T) {
	dir := t.TempDir()
	id, _, err := SaveUpload(dir, "sess-a", []byte("data"), "image/png", "photo.png")
	if err != nil {
		t.Fatalf("SaveUpload: %v", err)
	}
	if _, err := ResolveUpload(dir, "sess-b", id); !errors.Is(err, ErrUploadNotFound) {
		t.Errorf("cross-session resolve err = %v, want ErrUploadNotFound", err)
	}
}

// TestAttachmentKindForPath covers the kind-from-extension derivation used
// by FormatAttachmentMarkers's callers.
func TestAttachmentKindForPath(t *testing.T) {
	cases := map[string]string{
		"/a/b/photo.png":  AttachmentKindImage,
		"/a/b/photo.jpg":  AttachmentKindImage,
		"/a/b/photo.gif":  AttachmentKindImage,
		"/a/b/photo.webp": AttachmentKindImage,
		"/a/b/PHOTO.PNG":  AttachmentKindImage,
		"/a/b/spec.md":    AttachmentKindFile,
		"/a/b/notes.txt":  AttachmentKindFile,
		"/a/b/noext":      AttachmentKindFile,
	}
	for path, want := range cases {
		if got := AttachmentKindForPath(path); got != want {
			t.Errorf("AttachmentKindForPath(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestFormatAttachmentMarkers_MixedKinds covers acceptance criterion 11: one
// image and one text attachment produce the corresponding marker lines in
// order.
func TestFormatAttachmentMarkers_MixedKinds(t *testing.T) {
	got := FormatAttachmentMarkers("look at these", []Attachment{
		{Path: "/tmp/a.png", Kind: AttachmentKindImage},
		{Path: "/tmp/b.md", Kind: AttachmentKindFile},
	})
	want := "look at these\n\n[image: /tmp/a.png]\n[file: /tmp/b.md]"
	if got != want {
		t.Errorf("FormatAttachmentMarkers = %q, want %q", got, want)
	}
}

func TestFormatAttachmentMarkers_Empty(t *testing.T) {
	if got := FormatAttachmentMarkers("hello", nil); got != "hello" {
		t.Errorf("FormatAttachmentMarkers with no attachments = %q, want unchanged text", got)
	}
}

// TestMoveStagedUpload_PreservesFilename covers acceptance criterion 6 for
// the staging -> session move path.
func TestMoveStagedUpload_PreservesFilename(t *testing.T) {
	dir := t.TempDir()
	id, _, err := SaveStagingUpload(dir, []byte("# spec\n"), "text/plain; charset=utf-8", "brief.md")
	if err != nil {
		t.Fatalf("SaveStagingUpload: %v", err)
	}
	path, err := MoveStagedUpload(dir, "sess-1", id)
	if err != nil {
		t.Fatalf("MoveStagedUpload: %v", err)
	}
	if filepath.Base(path) != "brief.md" {
		t.Errorf("moved path = %q, want basename %q", path, "brief.md")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("moved file missing: %v", err)
	}
	if _, err := ResolveStagingUpload(dir, id); !errors.Is(err, ErrUploadNotFound) {
		t.Errorf("staged upload still resolves after move: %v", err)
	}
}
