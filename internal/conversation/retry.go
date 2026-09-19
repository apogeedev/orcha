package conversation

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Retry policy for transient SQLite write contention. Synthetic PreToolUse
// appends (AppendSyntheticMessages) run in a deferred transaction whose
// read-to-write upgrade can lose the race against concurrent JSONL ingest
// writers and fail with SQLITE_BUSY; an AskUserQuestion/ExitPlanMode row lost
// that way is never re-emitted by the normal ingest path, so a transient lock
// must never permanently discard it. Retrying the whole transaction is safe
// because the per-event dedup guards (dedup.go) make re-runs idempotent.
const (
	busyRetryMaxAttempts = 5
	busyRetryBackoffMin  = 10 * time.Millisecond
	busyRetryBackoffMax  = 100 * time.Millisecond
)

// isSQLiteBusy reports whether err is (or wraps) a SQLite busy/locked error:
// SQLITE_BUSY (5), SQLITE_LOCKED (6), or one of their extended variants. The
// message fallback covers errors that surface the condition only as text.
func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	var serr *sqlite.Error
	if errors.As(err, &serr) {
		switch serr.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

// retryOnBusy runs fn up to busyRetryMaxAttempts times, retrying only when the
// error is a SQLite busy/locked error and sleeping a randomized
// busyRetryBackoffMin–busyRetryBackoffMax between attempts. Any other error
// returns immediately, and the loop aborts with the last error once ctx is
// done. After the final attempt the last error is returned unchanged so
// callers still see the original failure. fn must be safe to re-run: each
// attempt starts fresh (e.g. a new transaction).
func retryOnBusy(ctx context.Context, fn func() error) error {
	var lastErr error
	for attempt := 1; attempt <= busyRetryMaxAttempts; attempt++ {
		err := fn()
		if err == nil || !isSQLiteBusy(err) {
			return err
		}
		lastErr = err
		if attempt == busyRetryMaxAttempts || ctx.Err() != nil {
			return lastErr
		}
		if err := sleepJitter(ctx, busyRetryBackoffMin, busyRetryBackoffMax); err != nil {
			return lastErr
		}
	}
	return lastErr
}

// sleepJitter waits a randomized duration in [minDelay, maxDelay], or returns
// ctx's error when the context is done first.
func sleepJitter(ctx context.Context, minDelay, maxDelay time.Duration) error {
	d := minDelay + time.Duration(rand.Int64N(int64(maxDelay-minDelay)+1))
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
