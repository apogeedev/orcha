package conversation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"
)

// WaitForCodexUserTurn polls the Codex rollout JSONL transcript for cwd until
// a user turn (response_item -> message -> role:user -> input_text) whose
// text contains needle appears with a per-event timestamp at or after
// baseline, then returns true. Returns false on deadline or context cancel.
//
// Unlike Claude's project directory, the Codex rollout path is not
// deterministic from cwd, so discoverCodexRolloutFile is re-run on every poll
// iteration until the file appears. A temporarily missing rollout is a normal
// pre-first-write condition and is treated as (false, nil), not an error, so
// the caller (SendPromptVerified) keeps retrying Enter instead of aborting.
func WaitForCodexUserTurn(ctx context.Context, cwd string, baseline time.Time, needle string, deadline time.Duration) (bool, error) {
	root := codexSessionsRoot()

	timer := time.NewTimer(deadline)
	defer timer.Stop()
	pollTicker := time.NewTicker(jsonlWaitPollInterval)
	defer pollTicker.Stop()

	for {
		found, err := scanCodexRolloutForUserTurn(root, cwd, baseline, needle)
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
			return scanCodexRolloutForUserTurn(root, cwd, baseline, needle)
		case <-pollTicker.C:
		}
	}
}

// scanCodexRolloutForUserTurn re-discovers the rollout file for cwd (it may
// not exist yet, or may not have existed at the time of a prior poll) and
// scans it for a matching user turn.
func scanCodexRolloutForUserTurn(root, cwd string, baseline time.Time, needle string) (bool, error) {
	if root == "" {
		return false, nil
	}
	path, err := discoverCodexRolloutFile(time.Now().UTC(), root, cwd, baseline)
	if err != nil {
		return false, err
	}
	if path == "" {
		return false, nil
	}
	return fileContainsCodexUserTurn(path, needle, baseline)
}

// fileContainsCodexUserTurn scans a Codex rollout JSONL file for a user turn
// whose input_text content contains needle and whose per-event timestamp is
// at or after baseline.
func fileContainsCodexUserTurn(path, needle string, baseline time.Time) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if codexUserTurnContains(line, needle, baseline) {
			return true, nil
		}
	}
	if err := sc.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// codexUserTurnContains reports whether line is a response_item user-message
// event whose input_text content contains needle and whose timestamp is at
// or after baseline. Unlike Claude's fallback for timestamp-less events, a
// Codex event without a parseable timestamp is rejected outright — Codex
// rollout events always carry one, so a missing/malformed timestamp is
// treated as not-yet-trustworthy rather than falling back to needle-only
// matching.
func codexUserTurnContains(line []byte, needle string, baseline time.Time) bool {
	var top codexTopLevel
	if err := json.Unmarshal(line, &top); err != nil {
		return false
	}
	if top.Type != "response_item" {
		return false
	}
	if top.Timestamp == "" {
		return false
	}
	ts, err := time.Parse(time.RFC3339Nano, top.Timestamp)
	if err != nil || ts.Before(baseline) {
		return false
	}

	var item codexResponseItem
	if err := json.Unmarshal(top.Payload, &item); err != nil {
		return false
	}
	if item.Type != "message" || item.Role != "user" {
		return false
	}
	return strings.Contains(joinCodexContent(item.Content), needle)
}
