package conversation

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
)

// RuntimeAdapter is the per-runtime plug-in for JSONLTailer. Only the
// genuinely runtime-specific bits live here: where to find the file and how
// to turn raw JSONL events into structured messages. Everything generic
// (byte-offset tracking, NDJSON line splitting, store writes,
// retry-on-missing-file) lives in the tailer.
type RuntimeAdapter interface {
	// IsSentinel reports whether logfilePath is an unresolved placeholder.
	// When true, Discover is called before tailing begins.
	IsSentinel(logfilePath string) bool

	// Discover resolves a sentinel to the real JSONL file path. Returns
	// ("", nil) when the file does not exist yet; the tailer retries on the
	// next tick without advancing the offset.
	Discover(ctx context.Context, capture Capture) (resolvedPath string, err error)

	// Claim binds capture to the path Discover returned and resets its offset.
	// Returns false when another capture holds that path; the capture then
	// stays unresolved and the tailer retries on the next tick.
	Claim(ctx context.Context, capture Capture, resolvedPath string) (claimed bool, err error)

	// ParseEvents parses a block of complete JSONL lines into structured
	// MessageEvents. Each line that produces rendered output becomes one event.
	// Lines that produce no output (housekeeping / unknown events) are omitted.
	ParseEvents(data []byte) []MessageEvent
}

// JSONLTailer owns the byte-offset tail loop, NDJSON line splitting, and
// store writes. Runtime-specific logic is delegated to a RuntimeAdapter so the
// two near-identical Claude and Codex ingesters share one implementation.
type JSONLTailer struct {
	store   *Store
	adapter RuntimeAdapter
}

// NewJSONLTailer constructs a JSONLTailer bound to the given store and adapter.
func NewJSONLTailer(store *Store, adapter RuntimeAdapter) *JSONLTailer {
	return &JSONLTailer{store: store, adapter: adapter}
}

// DrainOne tails one JSONL capture: resolves a sentinel if present, reads up
// to maxIngestBytesPerTick of complete NDJSON lines, parses them via the
// adapter, and atomically persists the structured events, rendered text, and
// advanced byte offset in a single transaction.
func (t *JSONLTailer) DrainOne(ctx context.Context, capture Capture) error {
	logPath := capture.LogfilePath
	offset := capture.ByteOffset

	if t.adapter.IsSentinel(logPath) {
		resolved, err := t.adapter.Discover(ctx, capture)
		if err != nil {
			return err
		}
		if resolved == "" {
			return nil // file not yet available; retry next tick
		}
		claimed, err := t.adapter.Claim(ctx, capture, resolved)
		if err != nil {
			return err
		}
		if !claimed {
			return nil
		}
		logPath = resolved
		offset = 0
	}

	f, err := os.Open(logPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}

	chunk, err := io.ReadAll(io.LimitReader(f, maxIngestBytesPerTick))
	if err != nil {
		return err
	}
	if len(chunk) == 0 {
		return nil
	}

	// Only consume through the last newline so a partial JSONL event at the
	// tail is re-read on the next tick rather than being split mid-line.
	lastNL := bytes.LastIndexByte(chunk, '\n')
	if lastNL < 0 {
		return nil
	}
	complete := chunk[:lastNL+1]

	events := t.adapter.ParseEvents(complete)

	var sb strings.Builder
	for _, ev := range events {
		sb.WriteString(ev.RenderedText)
	}
	rendered := sb.String()

	return t.store.AppendMessages(ctx, capture.CardID, capture.WindowID,
		rendered, events, offset+int64(len(complete)))
}
