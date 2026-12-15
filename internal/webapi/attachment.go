package webapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/apogeedev/bdd"
	"github.com/google/uuid"
)

// inlineAttachmentMimeTypes is the safelist of MIME types served inline with
// their stored content type. Everything else - including image/svg+xml,
// which can carry script - is served as application/octet-stream with a
// Content-Disposition: attachment header. Attachment MIME types are
// caller-supplied and stored verbatim, so serving arbitrary stored types
// inline from the dashboard origin would be stored XSS.
var inlineAttachmentMimeTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

// AttachmentGetter is the subset of trackerstore.Store used by
// AttachmentHandler.
type AttachmentGetter interface {
	Attachment(ctx context.Context, uuid string) (*bdd.Attachment, error)
	AttachmentData(ctx context.Context, uuid string) ([]byte, error)
}

// AttachmentHandler serves GET /api/attachment/{uuid}, returning the raw
// bytes of a bdd card attachment. It is a flat route (not nested under
// /api/issue/) because attachment UUIDs are already globally unique.
func AttachmentHandler(getter AttachmentGetter, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/attachment/")
		if _, err := uuid.Parse(id); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid attachment uuid"))
			return
		}
		meta, err := getter.Attachment(r.Context(), id)
		if err != nil {
			if errors.Is(err, bdd.ErrNotFound) {
				writeJSONError(w, http.StatusNotFound, err)
				return
			}
			logger.Warn("api.attachment.error", "uuid", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		data, err := getter.AttachmentData(r.Context(), id)
		if err != nil {
			if errors.Is(err, bdd.ErrNotFound) {
				writeJSONError(w, http.StatusNotFound, err)
				return
			}
			logger.Warn("api.attachment.error", "uuid", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		if inlineAttachmentMimeTypes[meta.MimeType] {
			w.Header().Set("Content-Type", meta.MimeType)
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", meta.Filename))
		}
		_, _ = w.Write(data)
	})
}
