package conversation

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"orcha/internal/directorobs"
)

const (
	defaultIngestInterval = time.Second
	maxIngestBytesPerTick = 1 << 20
)

// Ingester tails registered capture logfiles into conversation rows.
type Ingester struct {
	store    *Store
	interval time.Duration
}

// NewIngester returns an Ingester. A non-positive interval uses the default
// one-second polling cadence.
func NewIngester(store *Store, interval time.Duration) *Ingester {
	return &Ingester{
		store:    store,
		interval: interval,
	}
}

// Run drains each active capture logfile on a ticker until ctx is canceled.
// Per-capture errors are logged and do not stop subsequent captures or ticks.
func (i *Ingester) Run(ctx context.Context) error {
	interval := i.interval
	if interval <= 0 {
		interval = defaultIngestInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			i.drainAll(ctx)
		}
	}
}

func (i *Ingester) drainAll(ctx context.Context) {
	if i == nil || i.store == nil {
		slog.Default().Warn("conversation.ingest.no_store")
		return
	}

	if ctx.Err() != nil {
		return
	}

	captures, err := i.store.ListCaptures(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		slog.Default().Warn("conversation.ingest.list_failed", slog.Any("err", err))
		return
	}

	for _, capture := range captures {
		if ctx.Err() != nil {
			return
		}
		if err := DrainOne(ctx, i.store, capture); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Default().Warn(
				"conversation.ingest.capture_failed",
				slog.String("issue", capture.CardID),
				slog.String("window", capture.WindowID),
				slog.String("path", capture.LogfilePath),
				slog.Any("err", err),
			)
			if strings.HasPrefix(capture.CardID, "director:") {
				directorobs.RecordCaptureFailure(slog.Default(),
					"director.capture.ingest_failed",
					slog.String("issue", capture.CardID),
					slog.String("window", capture.WindowID),
					slog.String("path", capture.LogfilePath),
					slog.Any("err", err),
				)
			}
		}
	}
}

// DrainOne drains one capture logfile into its conversation row and advances
// that capture's byte offset. It is shared by the ticker and the window-close
// reaper so the final tail bytes are persisted before capture cleanup.
//
// Claude and Codex captures (JSONL-based) are dispatched to a JSONLTailer
// with the appropriate RuntimeAdapter. Opencode captures query the opencode
// SQLite DB directly. All other captures fall through to the historical
// pipe-pane regex/ANSI cleaning pipeline.
func DrainOne(ctx context.Context, store *Store, capture Capture) error {
	if store == nil {
		return nil
	}
	if IsOpencodeDBPath(capture.LogfilePath) {
		return DrainOpencodeDB(ctx, store, capture)
	}
	if adapter := jsonlAdapterFor(capture.LogfilePath, store); adapter != nil {
		return NewJSONLTailer(store, adapter).DrainOne(ctx, capture)
	}
	f, err := os.Open(capture.LogfilePath)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.Seek(capture.ByteOffset, io.SeekStart); err != nil {
		return err
	}

	newBytes, err := io.ReadAll(io.LimitReader(f, maxIngestBytesPerTick))
	if err != nil {
		return err
	}
	if len(newBytes) == 0 {
		return nil
	}

	raw := cleanCapture(string(newBytes))
	plain := cleanCapture(StripANSI(string(newBytes)))
	if err := store.AppendOutput(ctx, capture.CardID, raw, plain); err != nil {
		return err
	}
	return store.AdvanceOffset(ctx, capture.WindowID, capture.ByteOffset+int64(len(newBytes)))
}

// jsonlAdapterFor returns the RuntimeAdapter for the given logfile path, or
// nil when the path belongs to the legacy regex/ANSI pipeline.
// store is threaded into claudeAdapter so Discover can skip candidates already
// claimed by another capture (collision guard). A nil store bypasses the check.
func jsonlAdapterFor(logfilePath string, store *Store) RuntimeAdapter {
	if IsClaudeJSONLPath(logfilePath) {
		return claudeAdapter{store: store}
	}
	if IsCodexJSONLSentinel(logfilePath) || IsCodexJSONLPath(logfilePath) {
		return codexAdapter{}
	}
	return nil
}
