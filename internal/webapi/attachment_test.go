package webapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/apogeedev/bdd"
)

func TestAttachmentHandler(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	card := mustCreateWebAPITestCard(t, store, "attachment card")
	db := store.DB()

	png, err := db.AddAttachment(ctx, bdd.AddAttachment{CardID: card.ID, Filename: "shot.png", MimeType: "image/png", Data: []byte("png-bytes")})
	if err != nil {
		t.Fatalf("AddAttachment(png): %v", err)
	}
	html, err := db.AddAttachment(ctx, bdd.AddAttachment{CardID: card.ID, Filename: "evil.html", MimeType: "text/html", Data: []byte("<script>alert(1)</script>")})
	if err != nil {
		t.Fatalf("AddAttachment(html): %v", err)
	}
	svg, err := db.AddAttachment(ctx, bdd.AddAttachment{CardID: card.ID, Filename: "logo.svg", MimeType: "image/svg+xml", Data: []byte("<svg onload=alert(1)></svg>")})
	if err != nil {
		t.Fatalf("AddAttachment(svg): %v", err)
	}

	h := AttachmentHandler(store, nil)

	t.Run("image byte-identical with inline content type", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/attachment/"+png.UUID, nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
		}
		if !bytes.Equal(rr.Body.Bytes(), []byte("png-bytes")) {
			t.Errorf("body = %q, want %q", rr.Body.Bytes(), "png-bytes")
		}
		if got := rr.Header().Get("Content-Type"); got != "image/png" {
			t.Errorf("Content-Type = %q, want image/png", got)
		}
		if got := rr.Header().Get("Content-Disposition"); got != "" {
			t.Errorf("Content-Disposition = %q, want empty for inline image", got)
		}
		if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
	})

	t.Run("non-image mime served as octet-stream download", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/attachment/"+html.UUID, nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Errorf("Content-Type = %q, want application/octet-stream", got)
		}
		if got := rr.Header().Get("Content-Disposition"); got != `attachment; filename="evil.html"` {
			t.Errorf("Content-Disposition = %q", got)
		}
		if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
	})

	t.Run("svg is excluded from the inline safelist", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/attachment/"+svg.UUID, nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Errorf("Content-Type = %q, want application/octet-stream", got)
		}
		if got := rr.Header().Get("Content-Disposition"); got != `attachment; filename="logo.svg"` {
			t.Errorf("Content-Disposition = %q", got)
		}
	})

	t.Run("unknown uuid is 404 and does not create the sidecar", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/attachment/01912345-6789-7abc-8def-0123456789ab", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("empty uuid is 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/attachment/", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("malformed uuid is 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/attachment/not-a-uuid/extra", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("slash-free malformed uuid is 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/api/attachment/not-a-uuid", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
}

func TestAttachmentHandler_ReadDoesNotCreateSidecar(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: dir, Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	h := AttachmentHandler(&attachmentStoreAdapter{db: db}, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/attachment/01912345-6789-7abc-8def-0123456789ab", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, ".bdd", "attachments.sqlite")); !os.IsNotExist(err) {
		t.Errorf("expected no attachments sidecar, stat err = %v", err)
	}
}

// attachmentStoreAdapter adapts a raw *bdd.DB to AttachmentGetter for tests
// that need a bare workspace without going through trackerstore.Store.
type attachmentStoreAdapter struct {
	db *bdd.DB
}

func (a *attachmentStoreAdapter) Attachment(ctx context.Context, uuid string) (*bdd.Attachment, error) {
	return a.db.Attachment(ctx, uuid)
}

func (a *attachmentStoreAdapter) AttachmentData(ctx context.Context, uuid string) ([]byte, error) {
	return a.db.AttachmentData(ctx, uuid)
}
