package directorsess

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ErrUploadNotFound is returned by ResolveUpload when id does not resolve to
// a file in the session's upload directory.
var ErrUploadNotFound = errors.New("directorsess: upload not found")

const uploadsSubdirRoot = "director_uploads"

// uploadIDPattern matches only IDs this package generates itself: 32 lowercase
// hex characters, nothing else. Validating against this fixed shape — rather
// than merely rejecting path separators — rules out any path traversal via a
// crafted id, since no client input ever reaches the filesystem path
// directly; the human-supplied filename lives one level below, as the
// sanitized leaf name inside the id's own directory.
var uploadIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// imageExtensionForContentType maps a sniffed image content type to the
// canonical file extension SaveUpload forces the stored file to use. Only
// these four types are recognized as images; any other content is stored
// verbatim (as a generic/text attachment) provided the caller already
// determined it is acceptable.
func imageExtensionForContentType(contentType string) (string, bool) {
	switch contentType {
	case "image/png":
		return "png", true
	case "image/jpeg":
		return "jpg", true
	case "image/gif":
		return "gif", true
	case "image/webp":
		return "webp", true
	default:
		return "", false
	}
}

// filenameSanitizeMaxLen bounds the sanitized filename SaveUpload stores.
const filenameSanitizeMaxLen = 100

// sanitizeFilename reduces name to a safe leaf filename: only
// [A-Za-z0-9._-] survive (everything else becomes "_"), leading dots are
// stripped (so neither ".." nor a dotfile can result), and the result is
// truncated to filenameSanitizeMaxLen bytes. A name that sanitizes to
// nothing falls back to "file".
func sanitizeFilename(name string) string {
	name = filepath.Base(name)
	var sb strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			sb.WriteRune(r)
		default:
			sb.WriteRune('_')
		}
	}
	s := strings.TrimLeft(sb.String(), ".")
	if len(s) > filenameSanitizeMaxLen {
		s = s[:filenameSanitizeMaxLen]
	}
	if s == "" {
		s = "file"
	}
	return s
}

// forceImageExtension replaces name's extension (if any) with ext, so the
// stored filename never contradicts the sniffed image bytes regardless of
// what the client claimed.
func forceImageExtension(name, ext string) string {
	base := name
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		base = base[:dot]
	}
	if base == "" {
		base = "file"
	}
	return base + "." + ext
}

// AttachmentKindImage and AttachmentKindFile are the marker kinds
// FormatAttachmentMarkers understands; AttachmentKindForPath derives one from
// a stored attachment's path.
const (
	AttachmentKindImage = "image"
	AttachmentKindFile  = "file"
)

// AttachmentKindForPath derives an attachment's kind from its stored file
// extension. Image extensions are always server-forced by SaveUpload, so an
// extension match is authoritative — no sidecar metadata is needed.
func AttachmentKindForPath(path string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	switch ext {
	case "png", "jpg", "gif", "webp":
		return AttachmentKindImage
	default:
		return AttachmentKindFile
	}
}

// Attachment pairs an attachment's resolved filesystem path with its marker
// kind, as passed to FormatAttachmentMarkers.
type Attachment struct {
	Path string
	Kind string
}

// UploadDir returns the directory attachments for sessionID are stored
// under.
func UploadDir(projectDir, sessionID string) string {
	return filepath.Join(projectDir, ".orcha", uploadsSubdirRoot, sessionID)
}

// SaveUpload writes data to a new server-generated directory inside
// sessionID's upload directory (created 0700 if missing), using filename
// (sanitized) as the stored leaf name. contentType must be the sniffed
// content type — callers are responsible for sniffing it and deciding
// whether to accept it; SaveUpload does not re-sniff data. When contentType
// is one of the four recognized image types, the stored filename's
// extension is forced to match regardless of what filename claims. Returns
// the opaque id used to resolve the file later via ResolveUpload, and the
// filename actually stored.
func SaveUpload(projectDir, sessionID string, data []byte, contentType, filename string) (id, storedName string, err error) {
	dir := UploadDir(projectDir, sessionID)
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("directorsess: generate upload id: %w", err)
	}
	id = hex.EncodeToString(buf)

	storedName = sanitizeFilename(filename)
	if ext, ok := imageExtensionForContentType(contentType); ok {
		storedName = forceImageExtension(storedName, ext)
	}

	uploadDir := filepath.Join(dir, id)
	if err := os.MkdirAll(uploadDir, 0o700); err != nil {
		return "", "", fmt.Errorf("directorsess: ensure upload dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(uploadDir, storedName), data, 0o600); err != nil {
		return "", "", fmt.Errorf("directorsess: write upload: %w", err)
	}
	return id, storedName, nil
}

// ResolveUpload validates id and returns the absolute path to the
// previously-saved file within sessionID's upload directory. Returns
// ErrUploadNotFound if id is not a well-formed upload id or the file does
// not exist.
func ResolveUpload(projectDir, sessionID, id string) (string, error) {
	if !uploadIDPattern.MatchString(id) {
		return "", ErrUploadNotFound
	}
	dir := filepath.Join(UploadDir(projectDir, sessionID), id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", ErrUploadNotFound
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			return filepath.Join(dir, e.Name()), nil
		}
	}
	return "", ErrUploadNotFound
}

// RemoveUploads removes sessionID's upload directory, if any. Failures are
// logged and swallowed — cleanup must never block session close/end.
func RemoveUploads(projectDir, sessionID string) {
	dir := UploadDir(projectDir, sessionID)
	if err := os.RemoveAll(dir); err != nil {
		slog.Default().Warn("directorsess: remove upload dir", slog.String("session_id", sessionID), slog.Any("err", err))
	}
}

// stagingSessionID is the pseudo-session directory staged attachments live
// under before a real director session exists (i.e. while the user is still
// on the New session landing screen). Real session IDs are always "d-xxxx"
// (see newID in store.go), so a leading underscore can never collide with
// one — see TestStagingSessionID_NeverCollidesWithSessionID.
const stagingSessionID = "_staging"

// stagingMaxAge is how long a staged upload may sit unclaimed before the
// next staging upload sweeps it away. Staged files only leak when a user
// attaches a file and then abandons the landing screen without starting a
// session, which is rare and small — a sweep on the next upload is enough;
// there is no daemon-startup hook or background timer.
const stagingMaxAge = 24 * time.Hour

// SaveStagingUpload stores data in the session-less staging area, sweeping
// staged entries older than stagingMaxAge first. It returns the same opaque
// id shape SaveUpload does, plus the filename actually stored; resolve the
// id later with ResolveStagingUpload.
func SaveStagingUpload(projectDir string, data []byte, contentType, filename string) (id, storedName string, err error) {
	sweepStaging(projectDir)
	return SaveUpload(projectDir, stagingSessionID, data, contentType, filename)
}

// ResolveStagingUpload resolves id to an absolute path in the staging
// directory. Returns ErrUploadNotFound if id is not well-formed or the file
// does not exist.
func ResolveStagingUpload(projectDir, id string) (string, error) {
	return ResolveUpload(projectDir, stagingSessionID, id)
}

// sweepStaging removes staging entries older than stagingMaxAge. Failures
// (including a missing staging directory, the common case) are swallowed —
// this is best-effort housekeeping, not a correctness requirement.
func sweepStaging(projectDir string) {
	dir := UploadDir(projectDir, stagingSessionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-stagingMaxAge)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

// MoveStagedUpload moves a previously staged upload identified by id into
// sessionID's upload directory (os.Rename, same filesystem) and returns the
// file's new absolute path. Returns ErrUploadNotFound if id does not resolve
// to a staged file.
func MoveStagedUpload(projectDir, sessionID, id string) (string, error) {
	if _, err := ResolveUpload(projectDir, stagingSessionID, id); err != nil {
		return "", err
	}
	srcDir := filepath.Join(UploadDir(projectDir, stagingSessionID), id)
	dstParent := UploadDir(projectDir, sessionID)
	if err := os.MkdirAll(dstParent, 0o700); err != nil {
		return "", fmt.Errorf("directorsess: ensure upload dir: %w", err)
	}
	dstDir := filepath.Join(dstParent, id)
	if err := os.Rename(srcDir, dstDir); err != nil {
		return "", fmt.Errorf("directorsess: move staged upload: %w", err)
	}
	return ResolveUpload(projectDir, sessionID, id)
}

// FormatAttachmentMarkers appends one "[<kind>: <path>]" marker line per
// attachment, in order, after text and a blank line. This is the marker
// syntax the transcript viewer strips and renders as an attachment chip
// (web_ui/dashboard/conversation/viewer.js IMAGE_ATTACHMENT_MARKER_RE).
// Returns text unchanged when attachments is empty.
func FormatAttachmentMarkers(text string, attachments []Attachment) string {
	if len(attachments) == 0 {
		return text
	}
	var sb strings.Builder
	sb.WriteString(text)
	sb.WriteString("\n\n")
	for i, a := range attachments {
		if i > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("[")
		sb.WriteString(a.Kind)
		sb.WriteString(": ")
		sb.WriteString(a.Path)
		sb.WriteString("]")
	}
	return sb.String()
}
