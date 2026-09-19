package webapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"unicode/utf8"

	"orcha/internal/directorsess"
)

// maxUploadBytes bounds the total request body for a director attachment
// upload. The daemon sets no body limits anywhere else today, so this
// handler must enforce its own.
const maxUploadBytes = 10 << 20 // 10 MB

// directorUploadResponse is the JSON body returned on a successful upload.
// The absolute filesystem path is deliberately never included here — the
// server resolves id -> path only when the upload is claimed by a session
// (directorCreateSessionHandler / directorSendMessageHandler), so the client
// never learns where the file lives on disk.
type directorUploadResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// isPlainText reports whether data is safe to treat as a plain-text
// attachment: valid UTF-8, no NUL byte, and no C0 control byte other than
// tab/newline/CR. This is content-based, not extension-based — deliberately
// not gated on http.DetectContentType, since that reports "text/html" for a
// markdown file that happens to start with an HTML tag.
func isPlainText(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	for _, b := range data {
		if b == 0 {
			return false
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return false
		}
	}
	return true
}

// readUpload parses a single multipart/form-data field named "file" from r,
// enforcing the 10 MB cap and sniffing the content type server-side — never
// trusting the client-declared Content-Type header. A sniffed image
// (png/jpeg/gif/webp) or any UTF-8 plain-text file is accepted; anything
// else is rejected as 415. On failure it writes the appropriate error
// response itself and returns ok=false.
func readUpload(w http.ResponseWriter, r *http.Request) (data []byte, contentType, filename string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, errors.New("upload exceeds maximum size of 10 MB"))
			return nil, "", "", false
		}
		writeJSONError(w, http.StatusBadRequest, errors.New("invalid multipart body"))
		return nil, "", "", false
	}
	defer r.MultipartForm.RemoveAll()

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, errors.New(`missing "file" form field`))
		return nil, "", "", false
	}
	defer file.Close()

	data, err = io.ReadAll(file)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, errors.New("upload exceeds maximum size of 10 MB"))
			return nil, "", "", false
		}
		writeJSONError(w, http.StatusBadRequest, errors.New("failed to read upload"))
		return nil, "", "", false
	}

	// Sniffed from content, never from the client-supplied Content-Type
	// header — http.DetectContentType only ever examines the first 512
	// bytes regardless of the slice length passed in.
	contentType = http.DetectContentType(data)
	switch contentType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return data, contentType, header.Filename, true
	}
	if isPlainText(data) {
		return data, contentType, header.Filename, true
	}
	writeJSONError(w, http.StatusUnsupportedMediaType, fmt.Errorf("unsupported file type %q", contentType))
	return nil, "", "", false
}

// directorStagingUploadHandler registers POST /api/director/uploads: a
// session-less staging endpoint for attachments picked before a director
// session exists (the New session landing composer). Files land under a
// fixed staging directory (directorsess.SaveStagingUpload) and are moved
// into the real session's upload directory by directorCreateSessionHandler
// (or directorSendMessageHandler, for a follow-up message) once claimed.
func directorStagingUploadHandler(logger *slog.Logger, projectDir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, contentType, filename, ok := readUpload(w, r)
		if !ok {
			return
		}

		uploadID, storedName, err := directorsess.SaveStagingUpload(projectDir, data, contentType, filename)
		if err != nil {
			logger.Warn("api.director.upload.staging_save_error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(directorUploadResponse{ID: uploadID, Name: storedName})
	})
}
