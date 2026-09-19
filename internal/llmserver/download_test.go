package llmserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"orcha/internal/config"
)

// overrideHFBaseURL sets hfBaseURL to srv for the duration of the test and
// restores it on cleanup. Must not be used with t.Parallel() because it
// mutates a package-level variable.
func overrideHFBaseURL(t *testing.T, base string) {
	t.Helper()
	orig := hfBaseURL
	hfBaseURL = base
	t.Cleanup(func() { hfBaseURL = orig })
}

func TestPullModelDownloadsFile(t *testing.T) {
	// Not parallel: overrides package-level hfBaseURL.
	payload := []byte("fake-gguf-bytes-for-testing")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	overrideHFBaseURL(t, srv.URL)

	dir := t.TempDir()
	cfg := config.LLM{
		ModelsDir: dir,
		HFRepo:    "testrepo/testmodel",
		ModelFile: "test.gguf",
	}

	if err := PullModel(context.Background(), cfg, nil); err != nil {
		t.Fatalf("PullModel() error = %v", err)
	}

	modelPath := ModelFilePath(cfg)
	got, err := os.ReadFile(modelPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", modelPath, err)
	}
	if string(got) != string(payload) {
		t.Fatalf("file content = %q, want %q", got, payload)
	}
	if _, err := os.Stat(modelPath + ".part"); !os.IsNotExist(err) {
		t.Fatalf(".part file still present after successful download")
	}

	// Idempotent: calling again returns nil without re-fetching.
	if err := PullModel(context.Background(), cfg, nil); err != nil {
		t.Fatalf("PullModel() second call error = %v", err)
	}
}

func TestPullModelURLConstruction(t *testing.T) {
	// Not parallel: overrides package-level hfBaseURL.
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data"))
	}))
	defer srv.Close()
	overrideHFBaseURL(t, srv.URL)

	dir := t.TempDir()
	cfg := config.LLM{
		ModelsDir:      dir,
		HFRepo:         "unsloth/gemma-4-12B-it-qat-GGUF",
		ModelFile:      "gemma-4-12B-it-qat-UD-Q4_K_XL.gguf",
		DraftModelFile: "mtp-gemma-4-12B-it.gguf",
	}

	if err := PullModel(context.Background(), cfg, nil); err != nil {
		t.Fatalf("PullModel() error = %v", err)
	}

	if len(gotPaths) != 2 {
		t.Fatalf("expected 2 HTTP requests, got %d: %v", len(gotPaths), gotPaths)
	}
	wantMain := "/unsloth/gemma-4-12B-it-qat-GGUF/resolve/main/gemma-4-12B-it-qat-UD-Q4_K_XL.gguf"
	wantDraft := "/unsloth/gemma-4-12B-it-qat-GGUF/resolve/main/mtp-gemma-4-12B-it.gguf"
	if gotPaths[0] != wantMain {
		t.Errorf("main URL path = %q, want %q", gotPaths[0], wantMain)
	}
	if gotPaths[1] != wantDraft {
		t.Errorf("draft URL path = %q, want %q", gotPaths[1], wantDraft)
	}
}

func TestPullModelMainPresentDraftMissing(t *testing.T) {
	// Regression: PullModel must fetch the drafter even when the main GGUF is
	// already on disk. The original early-exit in model.go would have skipped
	// both files in this scenario.
	// Not parallel: overrides package-level hfBaseURL.
	var fetchedPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchedPaths = append(fetchedPaths, r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("draft-data"))
	}))
	defer srv.Close()
	overrideHFBaseURL(t, srv.URL)

	dir := t.TempDir()
	cfg := config.LLM{
		ModelsDir:      dir,
		HFRepo:         "unsloth/gemma-4-12B-it-qat-GGUF",
		ModelFile:      "main.gguf",
		DraftModelFile: "draft.gguf",
	}

	// Pre-create the main model file so it looks already downloaded.
	mainPath := ModelFilePath(cfg)
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("main-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := PullModel(context.Background(), cfg, nil); err != nil {
		t.Fatalf("PullModel() error = %v", err)
	}

	// Main was already present, so only the draft should have been fetched.
	if len(fetchedPaths) != 1 {
		t.Fatalf("expected 1 HTTP request (for drafter), got %d: %v", len(fetchedPaths), fetchedPaths)
	}
	wantDraft := "/unsloth/gemma-4-12B-it-qat-GGUF/resolve/main/draft.gguf"
	if fetchedPaths[0] != wantDraft {
		t.Errorf("fetched URL path = %q, want %q", fetchedPaths[0], wantDraft)
	}

	// Both files should now exist.
	if _, err := os.Stat(DraftModelFilePath(cfg)); err != nil {
		t.Fatalf("draft file missing after PullModel: %v", err)
	}
}

func TestPullModelResumesPartialDownload(t *testing.T) {
	t.Parallel()

	full := []byte("abcdefghijklmnopqrstuvwxyz")
	partial := full[:10]

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHdr := r.Header.Get("Range")
		if rangeHdr == "bytes=10-" {
			w.Header().Set("Content-Range", "bytes 10-25/26")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(full[10:])
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(full)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := config.LLM{
		ModelsDir: dir,
		HFRepo:    "testrepo/testmodel",
		ModelFile: "resume.gguf",
	}

	// Pre-write the partial file.
	modelPath := ModelFilePath(cfg)
	if err := os.MkdirAll(filepath.Dir(modelPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelPath+".part", partial, 0o644); err != nil {
		t.Fatal(err)
	}

	dlURL := srv.URL + "/" + cfg.HFRepo + "/resolve/main/" + cfg.ModelFile
	if err := pullModelFromURL(context.Background(), ModelFilePath(cfg), dlURL, nil); err != nil {
		t.Fatalf("pullModelFromURL() error = %v", err)
	}

	got, _ := os.ReadFile(modelPath)
	if string(got) != string(full) {
		t.Fatalf("content = %q, want %q", got, full)
	}
}
