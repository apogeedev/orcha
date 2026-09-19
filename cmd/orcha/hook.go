package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"time"

	"orcha/internal/config"
)

// PreToolUse hook delivery policy. A transient daemon-side failure (transport
// error or HTTP 5xx) must not permanently discard a synthetic PreToolUse
// event — an unresolved AskUserQuestion row is never re-emitted by the normal
// JSONL ingest path — so delivery is retried with the same budget the
// conversation store uses internally: up to 5 attempts with a randomized
// 10-100ms backoff, under an overall deadline that keeps a persistently down
// or wedged daemon from blocking the model's tool call for long. 2xx and 4xx
// are terminal: a 4xx means the daemon rejected the payload and retrying
// cannot help.
const (
	hookRetryMaxAttempts = 5
	hookRetryBackoffMin  = 10 * time.Millisecond
	hookRetryBackoffMax  = 100 * time.Millisecond
	hookOverallDeadline  = 10 * time.Second
	hookRequestTimeout   = 5 * time.Second
)

func runHook(args []string, stdout, stderr io.Writer) error {
	_ = stdout
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		_, _ = fmt.Fprintln(stderr, "Usage: orcha hook <subcommand>\n\nSubcommands:\n  pretooluse    Forward a Claude Code PreToolUse event to the daemon webhook")
		if len(args) > 0 {
			return nil
		}
		return fmt.Errorf("hook: subcommand required")
	}
	switch args[0] {
	case "pretooluse":
		return runHookPreToolUse(args[1:], stderr)
	default:
		return fmt.Errorf("hook: unknown subcommand %q (want: pretooluse)", args[0])
	}
}

// runHookPreToolUse reads Claude Code's PreToolUse JSON payload from stdin
// and forwards it to the daemon's /api/director/hook/pretooluse endpoint.
// Delivery is retried on transient failures (see postPreToolUse) and it
// always returns nil (exit 0) so a daemon failure never blocks the model's
// tool call.
func runHookPreToolUse(args []string, stderr io.Writer) error {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(stderr, "Usage: orcha hook pretooluse\n\nReads a Claude Code PreToolUse JSON payload from stdin and forwards it\nto the running orcha daemon's webhook endpoint. Always exits 0 so hook\nfailures never block the model's tool call.")
		return nil
	}
	payload, err := io.ReadAll(os.Stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "hook pretooluse: read stdin: %v\n", err)
		return nil
	}

	return postPreToolUse(payload, daemonURLForProject(), stderr)
}

// postPreToolUse POSTs the PreToolUse payload to the daemon webhook with
// bounded retries: up to hookRetryMaxAttempts attempts with a randomized
// hookRetryBackoffMin–hookRetryBackoffMax backoff, retrying transport errors
// and HTTP 5xx only, under an overall hookOverallDeadline. 2xx and 4xx are
// terminal. It always returns nil: a daemon failure must never block the
// model's tool call. On final failure a warning is printed to stderr.
func postPreToolUse(payload []byte, daemonURL string, stderr io.Writer) error {
	endpoint := daemonURL + "/api/director/hook/pretooluse"
	ctx, cancel := context.WithTimeout(context.Background(), hookOverallDeadline)
	defer cancel()
	client := &http.Client{Timeout: hookRequestTimeout}

	var lastErr error
	for attempt := 1; attempt <= hookRetryMaxAttempts; attempt++ {
		// A fresh bytes.Reader per attempt: an io.Reader cannot be replayed.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			lastErr = err
			break
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err == nil {
			if resp.StatusCode < 500 {
				// 2xx delivered; 4xx means the daemon rejected the payload.
				_ = resp.Body.Close()
				return nil
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("daemon returned %d", resp.StatusCode)
		} else {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
		}
		if attempt == hookRetryMaxAttempts {
			break
		}
		if err := sleepHookBackoff(ctx); err != nil {
			break
		}
	}
	_, _ = fmt.Fprintf(stderr, "hook pretooluse: %v\n", lastErr)
	return nil
}

// sleepHookBackoff waits a randomized duration in
// [hookRetryBackoffMin, hookRetryBackoffMax], or returns ctx's error when the
// overall deadline is hit first.
func sleepHookBackoff(ctx context.Context) error {
	d := hookRetryBackoffMin + time.Duration(rand.Int64N(int64(hookRetryBackoffMax-hookRetryBackoffMin)+1))
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// daemonURLForProject returns the full HTTP base URL for the orcha daemon.
// The daemon injects ORCHA_WEB_ADDR into the director pane's environment when
// it spawns the session, so the hook (a separate process with no access to
// daemon CLI flags) reads it from there; otherwise it falls back to the
// default address.
func daemonURLForProject() string {
	if addr := os.Getenv("ORCHA_WEB_ADDR"); addr != "" {
		return "http://" + addr
	}
	return "http://" + config.DefaultWebAddr
}
