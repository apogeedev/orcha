package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const jsonlWaitPollInterval = 150 * time.Millisecond

// afterInitialScanHookForTest, if non-nil, is called once after the initial
// synchronous scan in WaitForUserTurn returns without a match. It runs
// synchronously before the select, so a write performed inside the hook is
// guaranteed to be visible to the final-scan-on-deadline code path. This hook
// is nil in production and is set only by TestWaitForUserTurnFinalScanCatchesLateArrival.
var afterInitialScanHookForTest func()

// maxJSONLLineBytes is the upper bound for lines we attempt to decode.
// Lines wider than this are drained and skipped. The value matches the
// prior bufio.Scanner buffer size so that any user turn that was previously
// decodable remains decodable.
const maxJSONLLineBytes = 4 * 1024 * 1024

// WaitForUserTurn polls the Claude JSONL transcript directory for cwd until a
// user turn whose text content contains needle appears in a file modified after
// baseline, then returns true. Returns false on deadline or context cancel.
// Only unexpected I/O errors produce a non-nil error; a missing project dir
// (normal when Claude has not yet written its first event) is treated as a
// transient condition and returns false on deadline.
func WaitForUserTurn(ctx context.Context, cwd string, baseline time.Time, needle string, deadline time.Duration) (bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, fmt.Errorf("conversation/jsonl_wait: home dir: %w", err)
	}
	projectDir := ClaudeProjectDir(home, cwd)

	timer := time.NewTimer(deadline)
	defer timer.Stop()
	pollTicker := time.NewTicker(jsonlWaitPollInterval)
	defer pollTicker.Stop()

	for {
		found, err := scanForUserTurn(projectDir, baseline, needle)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}

		if hook := afterInitialScanHookForTest; hook != nil {
			afterInitialScanHookForTest = nil
			hook()
		}

		select {
		case <-ctx.Done():
			return false, nil
		case <-timer.C:
			// One final scan before reporting deadline — the turn may have landed
			// in the last poll interval.
			return scanForUserTurn(projectDir, baseline, needle)
		case <-pollTicker.C:
		}
	}
}

// WaitForClaudeSessionUserTurn polls the exact <claudeSessionID>.jsonl
// transcript file for cwd (as returned by ClaudeJSONLKnownPath) until a user
// turn whose text content contains needle appears with a timestamp at or
// after baseline, then returns true. Returns false on deadline or context
// cancel. Unlike WaitForUserTurn, this never scans other transcript files in
// the same project directory: it is session-scoped so that concurrent
// sessions submitting identical text (e.g. two directors both sent "test")
// cannot satisfy each other's delivery check.
//
// A missing transcript file is the normal pre-first-write condition and
// returns (false, nil), not an error. claudeSessionID must be non-empty;
// an empty value returns an error rather than silently degrading to an
// unscoped scan.
func WaitForClaudeSessionUserTurn(ctx context.Context, cwd, claudeSessionID string, baseline time.Time, needle string, deadline time.Duration) (bool, error) {
	if strings.TrimSpace(claudeSessionID) == "" {
		return false, fmt.Errorf("conversation/jsonl_wait: claudeSessionID is required")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false, fmt.Errorf("conversation/jsonl_wait: home dir: %w", err)
	}
	path := ClaudeJSONLKnownPath(home, cwd, claudeSessionID)

	timer := time.NewTimer(deadline)
	defer timer.Stop()
	pollTicker := time.NewTicker(jsonlWaitPollInterval)
	defer pollTicker.Stop()

	for {
		found, err := scanClaudeSessionFile(path, baseline, needle)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}

		select {
		case <-ctx.Done():
			return false, nil
		case <-timer.C:
			// One final scan before reporting deadline — the turn may have landed
			// in the last poll interval.
			return scanClaudeSessionFile(path, baseline, needle)
		case <-pollTicker.C:
		}
	}
}

// scanClaudeSessionFile scans the single transcript file at path for a user
// turn whose text content contains needle and whose timestamp is at or after
// baseline. A missing file is the normal pre-first-write condition and
// returns (false, nil).
func scanClaudeSessionFile(path string, baseline time.Time, needle string) (bool, error) {
	found, err := fileContainsUserTurn(path, needle, baseline)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("conversation/jsonl_wait: read %s: %w", filepath.Base(path), err)
	}
	return found, nil
}

// scanForUserTurn reads all *.jsonl files in projectDir that have been
// modified at or after baseline (with a 1s tolerance for filesystem
// timestamp resolution) and returns true if any contain a user turn whose
// text content includes needle.
func scanForUserTurn(projectDir string, baseline time.Time, needle string) (bool, error) {
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("conversation/jsonl_wait: read project dir: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if os.IsNotExist(err) {
				// File removed between ReadDir and stat — normal race, skip.
				continue
			}
			return false, fmt.Errorf("conversation/jsonl_wait: stat %s: %w", entry.Name(), err)
		}
		// 1s tolerance for coarse-resolution filesystems (e.g. HFS+).
		if !info.ModTime().Add(time.Second).After(baseline) {
			continue
		}
		path := filepath.Join(projectDir, entry.Name())
		found, err := fileContainsUserTurn(path, needle, baseline)
		if err != nil {
			if os.IsNotExist(err) {
				// File removed between stat and open — normal race, skip.
				continue
			}
			return false, fmt.Errorf("conversation/jsonl_wait: read %s: %w", entry.Name(), err)
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

// fileContainsUserTurn scans a JSONL file for a user turn whose text content
// contains needle and whose per-event timestamp is at or after baseline (with
// 1s tolerance). Events that carry a parseable timestamp are filtered by it;
// events without a timestamp fall through to needle matching (file mtime
// already guards them via the caller).
//
// Lines wider than the 64 KiB reader buffer are accumulated chunk-by-chunk up
// to maxJSONLLineBytes (4 MiB). This preserves decoding for large but valid
// kickoff prompts that Claude records as a single user JSONL line. Lines
// exceeding the 4 MiB cap are drained and skipped — they are overwhelmingly
// oversized assistant/tool-result turns.
func fileContainsUserTurn(path, needle string, baseline time.Time) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, isPrefix, err := r.ReadLine()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		if isPrefix {
			// Line is wider than the 64 KiB reader buffer. Accumulate chunks up
			// to maxJSONLLineBytes; if the cap is exceeded, drain and skip.
			accumulated := append([]byte(nil), line...)
			tooLarge := false
			for isPrefix {
				var chunk []byte
				chunk, isPrefix, err = r.ReadLine()
				if err != nil {
					break
				}
				if tooLarge {
					continue // drain remaining chunks without accumulating
				}
				if len(accumulated)+len(chunk) > maxJSONLLineBytes {
					tooLarge = true
					continue
				}
				accumulated = append(accumulated, chunk...)
			}
			if err == io.EOF {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if !tooLarge && jsonlUserTurnContains(accumulated, needle, baseline) {
				return true, nil
			}
			continue
		}

		if jsonlUserTurnContains(line, needle, baseline) {
			return true, nil
		}
	}
}

// jsonlUserTurnContains reports whether line is a user turn event whose text
// content contains needle and whose timestamp is at or after baseline.
func jsonlUserTurnContains(line []byte, needle string, baseline time.Time) bool {
	var evt jsonlEvent
	if err := json.Unmarshal(line, &evt); err != nil {
		return false
	}
	if evt.Type != "user" {
		return false
	}
	// When the event carries a parseable timestamp, require it to be strictly
	// at or after baseline — no tolerance. The file-mtime layer already applies
	// a 1s coarse-resolution tolerance for filesystem clock skew; applying
	// the same tolerance here would accept pre-existing user turns recorded
	// up to 1s before baseline (e.g. a prior prompt round), reintroducing the
	// false-positive failure mode this verifier is designed to eliminate.
	if evt.Timestamp != "" {
		ts, err := time.Parse(time.RFC3339Nano, evt.Timestamp)
		if err != nil || ts.Before(baseline) {
			return false
		}
	}
	if len(evt.Message) == 0 {
		return false
	}
	var msg jsonlMessage
	if err := json.Unmarshal(evt.Message, &msg); err != nil {
		return false
	}
	if len(msg.Content) == 0 {
		return false
	}
	if msg.Content[0] == '"' {
		var text string
		if err := json.Unmarshal(msg.Content, &text); err != nil {
			return false
		}
		return strings.Contains(text, needle)
	}
	if msg.Content[0] == '[' {
		var blocks []jsonlContentBlock
		if err := json.Unmarshal(msg.Content, &blocks); err != nil {
			return false
		}
		for _, b := range blocks {
			if b.Type == "text" && strings.Contains(b.Text, needle) {
				return true
			}
		}
	}
	return false
}
