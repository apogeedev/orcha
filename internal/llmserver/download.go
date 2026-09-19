package llmserver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"orcha/internal/config"
)

// hfBaseURL is the Hugging Face base URL used by PullModel. Tests override it
// to point at a local httptest server so PullModel itself can be exercised.
var hfBaseURL = "https://huggingface.co"

// PullModel downloads the GGUF model file specified in cfg to the local models
// directory. When DraftModelFile is set, the MTP drafter is downloaded after
// the main model. Already-complete files are skipped (idempotent). It supports
// resuming incomplete downloads via a .part file. progress is called with
// (bytesDownloaded, totalBytes) after each write; totalBytes may be -1 if
// unknown. Passing nil for progress disables callbacks.
func PullModel(ctx context.Context, cfg config.LLM, progress func(downloaded, total int64)) error {
	mainURL := fmt.Sprintf("%s/%s/resolve/main/%s", hfBaseURL, cfg.HFRepo, cfg.ModelFile)
	if err := pullModelFromURL(ctx, ModelFilePath(cfg), mainURL, progress); err != nil {
		return err
	}
	if cfg.DraftModelFile != "" {
		draftURL := fmt.Sprintf("%s/%s/resolve/main/%s", hfBaseURL, cfg.HFRepo, cfg.DraftModelFile)
		if err := pullModelFromURL(ctx, DraftModelFilePath(cfg), draftURL, progress); err != nil {
			return err
		}
	}
	return nil
}

// pullModelFromURL downloads dlURL to outputPath, resuming via a .part file.
func pullModelFromURL(ctx context.Context, outputPath string, dlURL string, progress func(downloaded, total int64)) error {
	modelPath := outputPath
	partPath := modelPath + ".part"

	if err := os.MkdirAll(filepath.Dir(modelPath), 0o755); err != nil {
		return fmt.Errorf("pull: mkdir: %w", err)
	}

	// Skip if already complete.
	if _, err := os.Stat(modelPath); err == nil {
		return nil
	}

	// Resume: check how much we already have.
	var startByte int64
	if info, err := os.Stat(partPath); err == nil {
		startByte = info.Size()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return fmt.Errorf("pull: build request: %w", err)
	}
	if startByte > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", startByte))
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("pull: GET %s: %w", dlURL, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// Server ignored Range; start fresh.
		startByte = 0
	case http.StatusPartialContent:
		// Server honours resume.
	default:
		return fmt.Errorf("pull: unexpected HTTP %d from %s", resp.StatusCode, dlURL)
	}

	// Compute total size.
	var totalSize int64 = -1
	if startByte > 0 && resp.StatusCode == http.StatusPartialContent {
		// Content-Range: bytes <start>-<end>/<total>
		var total int64
		if n, _ := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %*d-%*d/%d", &total); n == 1 {
			totalSize = total
		} else if resp.ContentLength >= 0 {
			totalSize = resp.ContentLength + startByte
		}
	} else if resp.ContentLength >= 0 {
		totalSize = resp.ContentLength
	}

	flags := os.O_WRONLY | os.O_CREATE
	if startByte > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}

	f, err := os.OpenFile(partPath, flags, 0o644)
	if err != nil {
		return fmt.Errorf("pull: open part file: %w", err)
	}
	defer f.Close()

	downloaded := startByte
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := f.Write(buf[:n]); writeErr != nil {
				return fmt.Errorf("pull: write: %w", writeErr)
			}
			downloaded += int64(n)
			if progress != nil {
				progress(downloaded, totalSize)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("pull: read: %w", readErr)
		}
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("pull: close part file: %w", err)
	}

	// Sanity-check size.
	if totalSize > 0 && downloaded != totalSize {
		return fmt.Errorf("pull: size mismatch: got %d bytes, expected %d", downloaded, totalSize)
	}

	if err := os.Rename(partPath, modelPath); err != nil {
		return fmt.Errorf("pull: rename: %w", err)
	}

	return nil
}
