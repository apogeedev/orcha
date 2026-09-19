package conversation

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
)

// writeJSONLLine appends a single JSON line to path.
func writeJSONLLine(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSONL line: %v", err)
	}
	b = append(b, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("open JSONL file: %v", err)
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		t.Fatalf("write JSONL line: %v", err)
	}
}

type testJSONLEvent struct {
	Type      string       `json:"type"`
	Message   testJSONLMsg `json:"message"`
	Timestamp string       `json:"timestamp,omitempty"`
}

type testJSONLMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// makeTestProjectDir creates a temp directory tree and returns the project dir path.
func makeTestProjectDir(t *testing.T) (projectDir string) {
	t.Helper()
	home := t.TempDir()
	cwd := "/test/worktree"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}
	return dir
}

// Tests for scanForUserTurn (the inner file-scanning logic) use the projectDir
// directly and avoid os.UserHomeDir so they can safely run in parallel.

func TestScanForUserTurnMatchesNeedle(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)

	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "assistant",
		Message: testJSONLMsg{Role: "assistant", Content: "Hello"},
	})
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "needle-text here"},
	})

	found, err := scanForUserTurn(projectDir, baseline, "needle-text")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if !found {
		t.Fatal("scanForUserTurn() = false, want true")
	}
}

func TestScanForUserTurnIgnoresAssistantTurns(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)

	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "assistant",
		Message: testJSONLMsg{Role: "assistant", Content: "needle-text in assistant"},
	})

	found, err := scanForUserTurn(projectDir, baseline, "needle-text")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if found {
		t.Fatal("scanForUserTurn() = true, want false (needle in assistant turn must not match)")
	}
}

func TestScanForUserTurnRespectsBaseline(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)

	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "pre-baseline needle"},
	})

	// Baseline far in the future: the file's mtime is before it.
	baseline := time.Now().Add(30 * time.Second)

	found, err := scanForUserTurn(projectDir, baseline, "pre-baseline needle")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if found {
		t.Fatal("scanForUserTurn() = true, want false (file mtime before baseline must be rejected)")
	}
}

func TestScanForUserTurnMatchesSecondUserTurn(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)

	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "first user turn"},
	})
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "assistant",
		Message: testJSONLMsg{Role: "assistant", Content: "response"},
	})
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "second user turn with needle-x"},
	})

	found, err := scanForUserTurn(projectDir, baseline, "needle-x")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if !found {
		t.Fatal("scanForUserTurn() = false, want true for needle in second user turn")
	}
}

func TestScanForUserTurnToleratesMissingDir(t *testing.T) {
	t.Parallel()

	projectDir := filepath.Join(t.TempDir(), "does-not-exist")
	baseline := time.Now()

	found, err := scanForUserTurn(projectDir, baseline, "anything")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v, want nil for missing dir", err)
	}
	if found {
		t.Fatal("scanForUserTurn() = true, want false for missing dir")
	}
}

// Tests for WaitForUserTurn verify the API (deadline, context cancel, missing dir).
// The integration tests below use t.Setenv("HOME", ...) to point WaitForUserTurn
// at a temp directory; these cannot call t.Parallel() because t.Setenv is not
// safe to use concurrently with other parallel tests.

// TestWaitForUserTurnFindsUserTurnViaJSONL is an end-to-end integration test for
// WaitForUserTurn: it exercises the full path through os.UserHomeDir() →
// ClaudeProjectDir → scanForUserTurn with a real JSONL file on disk.
func TestWaitForUserTurnFindsUserTurnViaJSONL(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	baseline := time.Now()
	jsonlPath := filepath.Join(dir, "session.jsonl")
	newTS := baseline.Add(500 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "integration-needle-xyz"},
		Timestamp: newTS,
	})

	ctx := context.Background()
	ok, err := WaitForUserTurn(ctx, cwd, baseline, "integration-needle-xyz", time.Second)
	if err != nil {
		t.Fatalf("WaitForUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForUserTurn() = false, want true: should find JSONL user turn via home dir")
	}
}

// TestWaitForUserTurnPropagatesIOError verifies that WaitForUserTurn surfaces
// unexpected I/O errors from the underlying scanForUserTurn rather than silently
// converting them into a false/deadline result.
func TestWaitForUserTurnPropagatesIOError(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read any file; permission test meaningless")
	}
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	baseline := time.Now().Add(-time.Second)
	jsonlPath := filepath.Join(dir, "unreadable.jsonl")
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "io-error-needle"},
	})
	if err := os.Chmod(jsonlPath, 0000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { os.Chmod(jsonlPath, 0600) }) //nolint:errcheck // best-effort restore

	ctx := context.Background()
	_, err := WaitForUserTurn(ctx, cwd, baseline, "io-error-needle", time.Second)
	if err == nil {
		t.Fatal("WaitForUserTurn() error = nil, want non-nil for unreadable JSONL file")
	}
}

func TestWaitForUserTurnReturnsOnDeadline(t *testing.T) {
	t.Parallel()

	// Non-existent cwd so no match is ever found.
	cwd := "/nonexistent/worktree/path/deadline-test"
	baseline := time.Now()

	ctx := context.Background()
	start := time.Now()
	ok, err := WaitForUserTurn(ctx, cwd, baseline, "never-matches", 200*time.Millisecond)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("WaitForUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForUserTurn() = true, want false on deadline")
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("returned too quickly (%v), want at least 150ms", elapsed)
	}
}

func TestWaitForUserTurnRespectsContextCancel(t *testing.T) {
	t.Parallel()

	// Non-existent cwd so no match is ever found.
	cwd := "/nonexistent/worktree/path/cancel-test"
	baseline := time.Now()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	ok, err := WaitForUserTurn(ctx, cwd, baseline, "never-matches", 5*time.Second)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("WaitForUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForUserTurn() = true, want false on context cancel")
	}
	if elapsed >= time.Second {
		t.Fatalf("did not return promptly on context cancel: elapsed %v", elapsed)
	}
}

func TestWaitForUserTurnToleratesNonExistentDir(t *testing.T) {
	t.Parallel()

	cwd := "/nonexistent/worktree/for/tolerance/test"
	baseline := time.Now()

	ctx := context.Background()
	ok, err := WaitForUserTurn(ctx, cwd, baseline, "anything", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForUserTurn() error = %v, want nil for missing dir", err)
	}
	if ok {
		t.Fatal("WaitForUserTurn() = true, want false for missing dir")
	}
}

// TestScanForUserTurnMatchesContentBlockFormat verifies that user turns whose
// content is written as an array of content blocks ([{"type":"text","text":"..."}])
// are correctly matched. Claude Code writes user turn content in this format.
func TestScanForUserTurnMatchesContentBlockFormat(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)

	// Write a user turn whose content is an array of content blocks, matching
	// the format Claude Code actually produces in JSONL transcripts.
	type contentBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type msgWithBlocks struct {
		Role    string         `json:"role"`
		Content []contentBlock `json:"content"`
	}
	type eventWithBlocks struct {
		Type    string        `json:"type"`
		Message msgWithBlocks `json:"message"`
	}

	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	writeJSONLLine(t, jsonlPath, eventWithBlocks{
		Type: "user",
		Message: msgWithBlocks{
			Role: "user",
			Content: []contentBlock{
				{Type: "text", Text: "block-needle here"},
			},
		},
	})

	found, err := scanForUserTurn(projectDir, baseline, "block-needle")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if !found {
		t.Fatal("scanForUserTurn() = false, want true: content block array format must be matched")
	}
}

// TestScanForUserTurnIgnoresNonTextContentBlocks verifies that content blocks
// with types other than "text" are ignored and do not produce false matches.
func TestScanForUserTurnIgnoresNonTextContentBlocks(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)

	type contentBlock struct {
		Type   string `json:"type"`
		Source string `json:"source,omitempty"`
		Text   string `json:"text,omitempty"`
	}
	type msgWithBlocks struct {
		Role    string         `json:"role"`
		Content []contentBlock `json:"content"`
	}
	type eventWithBlocks struct {
		Type    string        `json:"type"`
		Message msgWithBlocks `json:"message"`
	}

	// An image block whose source field contains the needle — must not match.
	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	writeJSONLLine(t, jsonlPath, eventWithBlocks{
		Type: "user",
		Message: msgWithBlocks{
			Role: "user",
			Content: []contentBlock{
				{Type: "image", Source: "tool-block-needle"},
			},
		},
	})

	found, err := scanForUserTurn(projectDir, baseline, "tool-block-needle")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if found {
		t.Fatal("scanForUserTurn() = true, want false: non-text content block must not match on needle")
	}
}

// TestScanForUserTurnPropagatesUnreadableFileError verifies that an unexpected
// I/O error (e.g. permission denied) on a candidate JSONL file is surfaced as
// an error rather than silently skipped.
func TestScanForUserTurnPropagatesUnreadableFileError(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read any file; permission test meaningless")
	}
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)

	jsonlPath := filepath.Join(projectDir, "unreadable.jsonl")
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "needle-perm"},
	})
	if err := os.Chmod(jsonlPath, 0000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { os.Chmod(jsonlPath, 0600) }) //nolint:errcheck // best-effort restore for cleanup

	_, err := scanForUserTurn(projectDir, baseline, "needle-perm")
	if err == nil {
		t.Fatal("scanForUserTurn() error = nil, want non-nil for unreadable JSONL file")
	}
}

// TestScanForUserTurnRejectsOldTurnInNewFile is the regression test for the
// false-positive failure mode: a JSONL file contains an old user turn whose
// text matches the needle, but the file's mtime is after baseline because a
// later assistant event was appended. The per-event timestamp must reject the
// stale match.
func TestScanForUserTurnRejectsOldTurnInNewFile(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now()

	jsonlPath := filepath.Join(projectDir, "session.jsonl")

	// Old user turn with a timestamp BEFORE baseline — must not match.
	oldTS := baseline.Add(-10 * time.Second).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "needle-old"},
		Timestamp: oldTS,
	})
	// Later assistant turn that bumps the file mtime to AFTER baseline.
	newTS := baseline.Add(time.Second).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:      "assistant",
		Message:   testJSONLMsg{Role: "assistant", Content: "response"},
		Timestamp: newTS,
	})

	found, err := scanForUserTurn(projectDir, baseline, "needle-old")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if found {
		t.Fatal("scanForUserTurn() = true, want false: old user turn must not match even if file mtime is after baseline")
	}
}

// TestScanForUserTurnRejectsSlightlyOldTimestamp is the regression test for the
// false-positive the reviewer identified: a user turn whose timestamp is a few
// hundred milliseconds before baseline (e.g. from a prior prompt round in the
// same JSONL file) must NOT match, even though the file mtime is after baseline
// (because a later event bumped it). Previously the 1s clock-skew tolerance on
// the event timestamp caused such turns to pass (ts + 1s >= baseline).
func TestScanForUserTurnRejectsSlightlyOldTimestamp(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now()

	jsonlPath := filepath.Join(projectDir, "session.jsonl")

	// Old user turn 500ms before baseline — must be rejected.
	oldTS := baseline.Add(-500 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "slightly-old-needle"},
		Timestamp: oldTS,
	})
	// Newer assistant event to push the file mtime past baseline so the file is
	// not excluded by the mtime filter.
	newTS := baseline.Add(200 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:      "assistant",
		Message:   testJSONLMsg{Role: "assistant", Content: "response"},
		Timestamp: newTS,
	})

	found, err := scanForUserTurn(projectDir, baseline, "slightly-old-needle")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if found {
		t.Fatal("scanForUserTurn() = true, want false: user turn 500ms before baseline must not match")
	}
}

// TestScanForUserTurnMatchesNewTurnWithTimestamp verifies that a user turn
// carrying a per-event timestamp after baseline IS accepted.
func TestScanForUserTurnMatchesNewTurnWithTimestamp(t *testing.T) {
	t.Parallel()

	projectDir := makeTestProjectDir(t)
	baseline := time.Now()

	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	newTS := baseline.Add(time.Second).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "needle-new"},
		Timestamp: newTS,
	})

	found, err := scanForUserTurn(projectDir, baseline, "needle-new")
	if err != nil {
		t.Fatalf("scanForUserTurn() error = %v", err)
	}
	if !found {
		t.Fatal("scanForUserTurn() = false, want true: new user turn with timestamp after baseline must match")
	}
}

// TestFileContainsUserTurnHandlesOversizedLine verifies that a JSONL line
// exceeding the 4 MiB scanner buffer (e.g. a large assistant tool-result
// turn) is treated as "not found" rather than surfaced as an error. The user
// kickoff turn we seek is almost always small; large lines are overwhelmingly
// assistant turns and should not abort verification.
func TestFileContainsUserTurnHandlesOversizedLine(t *testing.T) {
	t.Parallel()

	dir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)
	jsonlPath := filepath.Join(dir, "session.jsonl")

	// Write a valid user turn first (will be scanned before the oversized line).
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "needle-before-big"},
	})

	// Append a raw line that is larger than the 4 MiB scanner buffer.
	bigLine := make([]byte, 5*1024*1024) // 5 MiB
	for i := range bigLine {
		bigLine[i] = 'x'
	}
	bigLine = append(bigLine, '\n')
	f, err := os.OpenFile(jsonlPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	if _, err := f.Write(bigLine); err != nil {
		f.Close()
		t.Fatalf("write big line: %v", err)
	}
	f.Close()

	// The user turn BEFORE the oversized line must still be found.
	found, err := fileContainsUserTurn(jsonlPath, "needle-before-big", baseline)
	if err != nil {
		t.Fatalf("fileContainsUserTurn() error = %v, want nil", err)
	}
	if !found {
		t.Fatal("fileContainsUserTurn() = false, want true: user turn before oversized line must be found")
	}

	// A file that has ONLY an oversized line must return false, nil (not error).
	jsonlPath2 := filepath.Join(dir, "big-only.jsonl")
	f2, err := os.OpenFile(jsonlPath2, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("create big-only file: %v", err)
	}
	if _, err := f2.Write(bigLine); err != nil {
		f2.Close()
		t.Fatalf("write big-only line: %v", err)
	}
	f2.Close()

	found2, err2 := fileContainsUserTurn(jsonlPath2, "xxxxxxxxxxx", baseline)
	if err2 != nil {
		t.Fatalf("fileContainsUserTurn() on big-only file: error = %v, want nil", err2)
	}
	if found2 {
		t.Fatal("fileContainsUserTurn() = true, want false for oversized non-JSON line")
	}
}

// TestFileContainsUserTurnSkipsOversizedLineBeforeMatch is the regression test
// for the ordering that was broken before the bufio.Reader fix: a JSONL file
// whose first line exceeds the reader buffer (64 KiB) — e.g. a large assistant
// tool-result in an old transcript — must not prevent the reader from reaching
// a subsequent user turn that contains the needle. With bufio.Scanner the scan
// stopped permanently at ErrTooLong and the user turn was never reachable.
func TestFileContainsUserTurnSkipsOversizedLineBeforeMatch(t *testing.T) {
	t.Parallel()

	dir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)
	jsonlPath := filepath.Join(dir, "big-then-user.jsonl")

	// Append a raw line larger than the 64 KiB reader buffer — simulates a
	// long assistant turn (tool result payload) from earlier in the transcript.
	bigLine := make([]byte, 128*1024) // 128 KiB — clearly above the 64 KiB buffer
	for i := range bigLine {
		bigLine[i] = 'x'
	}
	bigLine = append(bigLine, '\n')
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatalf("create file: %v", err)
	}
	if _, err := f.Write(bigLine); err != nil {
		f.Close()
		t.Fatalf("write big line: %v", err)
	}
	f.Close()

	// Append a normal user turn AFTER the big line — this is what the verifier
	// must find.
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: "needle-after-big"},
	})

	found, err := fileContainsUserTurn(jsonlPath, "needle-after-big", baseline)
	if err != nil {
		t.Fatalf("fileContainsUserTurn() error = %v, want nil", err)
	}
	if !found {
		t.Fatal("fileContainsUserTurn() = false, want true: user turn after oversized line must be found")
	}
}

// TestFileContainsUserTurnHandlesLargeValidLine is the regression test for the
// round-11 fix: a valid user turn whose JSON-encoded line is larger than the
// 64 KiB bufio.Reader buffer but smaller than the 4 MiB accumulation cap must
// still be found. This covers large kickoff prompts recorded as a single user
// JSONL line — previously they were silently skipped as if they were oversized
// assistant turns.
func TestFileContainsUserTurnHandlesLargeValidLine(t *testing.T) {
	t.Parallel()

	dir := makeTestProjectDir(t)
	baseline := time.Now().Add(-time.Second)
	jsonlPath := filepath.Join(dir, "large-valid.jsonl")

	// Build a content field that is clearly > 64 KiB but < 4 MiB after JSON
	// encoding. The needle is embedded in the middle so that partial accumulation
	// cannot accidentally produce a match.
	largeContent := strings.Repeat("A", 100*1024) + "large-valid-needle" + strings.Repeat("B", 100*1024)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:    "user",
		Message: testJSONLMsg{Role: "user", Content: largeContent},
	})

	found, err := fileContainsUserTurn(jsonlPath, "large-valid-needle", baseline)
	if err != nil {
		t.Fatalf("fileContainsUserTurn() error = %v, want nil", err)
	}
	if !found {
		t.Fatal("fileContainsUserTurn() = false, want true: large valid user turn (>64 KiB, <4 MiB) must be found")
	}
}

// TestWaitForUserTurnFindsPreExistingTurnWithShortDeadline verifies that
// WaitForUserTurn finds a user turn that is already present when the function
// is called, even when the deadline is shorter than one poll interval (150ms).
// In this scenario only the initial synchronous scan and the final scan on
// deadline execute — the ticker never fires. This covers kickoffs where Claude
// processes the prompt and writes the JSONL turn synchronously before the
// verifier even starts polling.
func TestWaitForUserTurnFindsPreExistingTurnWithShortDeadline(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree-preexisting-turn"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	baseline := time.Now()
	jsonlPath := filepath.Join(dir, "session.jsonl")
	newTS := baseline.Add(50 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, jsonlPath, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "preexisting-needle"},
		Timestamp: newTS,
	})

	// 10ms deadline is shorter than one poll interval (150ms): ensures only the
	// initial scan and the final scan-on-deadline execute (ticker never fires).
	// The initial scan must find the turn that was already written above.
	ctx := context.Background()
	ok, err := WaitForUserTurn(ctx, cwd, baseline, "preexisting-needle", 10*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForUserTurn() = false, want true: pre-existing turn must be found by initial scan")
	}
}

// TestWaitForUserTurnFinalScanCatchesLateArrival verifies that WaitForUserTurn
// performs one final scan when the deadline timer fires, so that a user turn
// written after the initial scan but before the deadline is not missed.
//
// The test uses afterInitialScanHookForTest to write the JSONL synchronously
// inside WaitForUserTurn, after the initial scan has returned without a match
// and before the select runs. This guarantees the write precedes the final
// scan without any timing dependency on goroutine scheduling.
//
// With a 1ms deadline (shorter than one poll interval of 150ms), the only
// code paths that execute are:
//
//	initial scan → not found → hook writes JSONL → select: timer.C fires →
//	final scan finds the turn → returns (true, nil).
func TestWaitForUserTurnFinalScanCatchesLateArrival(t *testing.T) {
	// Not parallel — uses t.Setenv and afterInitialScanHookForTest.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree-final-scan-late"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	baseline := time.Now()
	jsonlPath := filepath.Join(dir, "session.jsonl")
	newTS := baseline.Add(time.Millisecond).UTC().Format(time.RFC3339Nano)

	// Set the hook: it runs synchronously after the initial scan misses, writing
	// the JSONL before the select. When the 1ms deadline timer fires, the final
	// scan is guaranteed to find the turn.
	afterInitialScanHookForTest = func() {
		writeJSONLLine(t, jsonlPath, testJSONLEvent{
			Type:      "user",
			Message:   testJSONLMsg{Role: "user", Content: "late-arrival-needle"},
			Timestamp: newTS,
		})
	}
	t.Cleanup(func() { afterInitialScanHookForTest = nil })

	ctx := context.Background()
	ok, err := WaitForUserTurn(ctx, cwd, baseline, "late-arrival-needle", time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForUserTurn() = false, want true: final scan on deadline must find turn written after initial scan")
	}
}

// --- Tests for WaitForClaudeSessionUserTurn ---

// TestWaitForClaudeSessionUserTurnScopedToItsOwnFile writes two <uuid>.jsonl
// files in the same project dir, both containing the same post-baseline user
// turn text, and asserts only the configured session id satisfies the
// verifier — a matching turn in a sibling session's transcript file must not
// count as delivery for this session (AC5, AC10).
func TestWaitForClaudeSessionUserTurnScopedToItsOwnFile(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	const configuredID = "11111111-1111-1111-1111-111111111111"
	const otherID = "22222222-2222-2222-2222-222222222222"

	baseline := time.Now()
	ts := baseline.Add(500 * time.Millisecond).UTC().Format(time.RFC3339Nano)

	// Only the OTHER session's file gets the matching turn.
	otherPath := filepath.Join(dir, otherID+".jsonl")
	writeJSONLLine(t, otherPath, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "shared-needle-text"},
		Timestamp: ts,
	})

	ctx := context.Background()
	ok, err := WaitForClaudeSessionUserTurn(ctx, cwd, configuredID, baseline, "shared-needle-text", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForClaudeSessionUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForClaudeSessionUserTurn() = true, want false: match in a different session's file must not satisfy this session's verifier")
	}

	// Now write the same turn to the CONFIGURED session's file too.
	configuredPath := filepath.Join(dir, configuredID+".jsonl")
	writeJSONLLine(t, configuredPath, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "shared-needle-text"},
		Timestamp: ts,
	})

	ok, err = WaitForClaudeSessionUserTurn(ctx, cwd, configuredID, baseline, "shared-needle-text", time.Second)
	if err != nil {
		t.Fatalf("WaitForClaudeSessionUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForClaudeSessionUserTurn() = false, want true once the configured session's own file contains the turn")
	}
}

// TestWaitForClaudeSessionUserTurnMissingFileReturnsFalse verifies that a
// missing transcript file (the normal pre-first-write condition) returns
// (false, nil), not an error (AC6).
func TestWaitForClaudeSessionUserTurnMissingFileReturnsFalse(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree/missing-file"
	baseline := time.Now()

	ctx := context.Background()
	ok, err := WaitForClaudeSessionUserTurn(ctx, cwd, "33333333-3333-3333-3333-333333333333", baseline, "anything", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForClaudeSessionUserTurn() error = %v, want nil for missing file", err)
	}
	if ok {
		t.Fatal("WaitForClaudeSessionUserTurn() = true, want false for missing file")
	}
}

// TestWaitForClaudeSessionUserTurnRejectsPreBaselineTurn verifies that a user
// turn in the correct file whose timestamp predates baseline does not satisfy
// the verifier (AC8).
func TestWaitForClaudeSessionUserTurnRejectsPreBaselineTurn(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree/pre-baseline"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	const sessionID = "44444444-4444-4444-4444-444444444444"
	path := filepath.Join(dir, sessionID+".jsonl")

	baseline := time.Now()
	oldTS := baseline.Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, path, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "pre-baseline-needle"},
		Timestamp: oldTS,
	})

	ctx := context.Background()
	ok, err := WaitForClaudeSessionUserTurn(ctx, cwd, sessionID, baseline, "pre-baseline-needle", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitForClaudeSessionUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForClaudeSessionUserTurn() = true, want false: a turn timestamped before baseline must not satisfy the verifier")
	}
}

// TestWaitForClaudeSessionUserTurnEmptySessionIDErrors verifies that an empty
// claudeSessionID returns an error rather than silently degrading to an
// unscoped scan (AC7).
func TestWaitForClaudeSessionUserTurnEmptySessionIDErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	_, err := WaitForClaudeSessionUserTurn(ctx, "/test/worktree", "", time.Now(), "anything", 50*time.Millisecond)
	if err == nil {
		t.Fatal("WaitForClaudeSessionUserTurn() error = nil, want non-nil for empty claudeSessionID")
	}
}

// TestWaitForClaudeSessionUserTurnRespectsContextCancel verifies that context
// cancellation returns (false, nil) — not an error — the same way
// WaitForUserTurn does (AC6).
func TestWaitForClaudeSessionUserTurnRespectsContextCancel(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree/cancel-test"
	baseline := time.Now()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	ok, err := WaitForClaudeSessionUserTurn(ctx, cwd, "55555555-5555-5555-5555-555555555555", baseline, "never-matches", 5*time.Second)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("WaitForClaudeSessionUserTurn() error = %v", err)
	}
	if ok {
		t.Fatal("WaitForClaudeSessionUserTurn() = true, want false on context cancel")
	}
	if elapsed >= time.Second {
		t.Fatalf("did not return promptly on context cancel: elapsed %v", elapsed)
	}
}

// TestWaitForClaudeSessionUserTurnFindsMatchViaKnownPath is an end-to-end
// integration test exercising the full path through os.UserHomeDir() ->
// ClaudeJSONLKnownPath -> fileContainsUserTurn with a real JSONL file on disk.
func TestWaitForClaudeSessionUserTurnFindsMatchViaKnownPath(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree/known-path"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	const sessionID = "66666666-6666-6666-6666-666666666666"
	path := filepath.Join(dir, sessionID+".jsonl")

	baseline := time.Now()
	ts := baseline.Add(500 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	writeJSONLLine(t, path, testJSONLEvent{
		Type:      "user",
		Message:   testJSONLMsg{Role: "user", Content: "known-path-needle"},
		Timestamp: ts,
	})

	ctx := context.Background()
	ok, err := WaitForClaudeSessionUserTurn(ctx, cwd, sessionID, baseline, "known-path-needle", time.Second)
	if err != nil {
		t.Fatalf("WaitForClaudeSessionUserTurn() error = %v", err)
	}
	if !ok {
		t.Fatal("WaitForClaudeSessionUserTurn() = false, want true: should find JSONL user turn via ClaudeJSONLKnownPath")
	}
}

// TestWaitForClaudeSessionUserTurnMatchesTrimmedPasteNeedle is the regression
// test for the reported delivery failure: a prompt whose last non-empty line
// ends in trailing whitespace is normalized by Claude before it is written to
// the JSONL transcript (the trailing whitespace is stripped), so the needle
// used by the verifier must be right-trimmed too. Against the pre-fix needle
// builder this test fails: PasteNeedle kept the trailing whitespace and
// strings.Contains never matched the recorded turn, so orcha resent Enter,
// rolled back capture and killed the live window despite successful delivery.
func TestWaitForClaudeSessionUserTurnMatchesTrimmedPasteNeedle(t *testing.T) {
	// Not parallel — uses t.Setenv.
	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/test/worktree/trimmed-needle"
	dir := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}

	baseline := time.Now()
	ts := baseline.Add(500 * time.Millisecond).UTC().Format(time.RFC3339Nano)

	cases := []struct {
		name      string
		sessionID string
		prompt    string
	}{
		{
			name:      "single line ending in space",
			sessionID: "77777777-7777-7777-7777-777777777777",
			prompt:    "Please investigate this. ",
		},
		{
			name:      "multi line with trailing whitespace on last line",
			sessionID: "88888888-8888-8888-8888-888888888888",
			prompt:    "header line\nPlease investigate this. \t",
		},
	}

	type contentBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type msgWithBlocks struct {
		Role    string         `json:"role"`
		Content []contentBlock `json:"content"`
	}
	type eventWithBlocks struct {
		Type      string        `json:"type"`
		Message   msgWithBlocks `json:"message"`
		Timestamp string        `json:"timestamp,omitempty"`
	}

	// Seed each session's transcript with a user turn in the content-block
	// format Claude Code writes, recording the prompt the way Claude
	// normalizes it: trailing whitespace stripped from the text.
	for _, tc := range cases {
		recorded := strings.TrimRightFunc(tc.prompt, unicode.IsSpace)
		writeJSONLLine(t, filepath.Join(dir, tc.sessionID+".jsonl"), eventWithBlocks{
			Type: "user",
			Message: msgWithBlocks{
				Role: "user",
				Content: []contentBlock{
					{Type: "text", Text: recorded},
				},
			},
			Timestamp: ts,
		})
	}

	ctx := context.Background()
	for _, tc := range cases {
		needle := PasteNeedle(tc.prompt)
		ok, err := WaitForClaudeSessionUserTurn(ctx, cwd, tc.sessionID, baseline, needle, time.Second)
		if err != nil {
			t.Fatalf("WaitForClaudeSessionUserTurn() error = %v", err)
		}
		if !ok {
			t.Fatalf("WaitForClaudeSessionUserTurn() = false for prompt %q (needle %q), want true: Claude recorded the turn with trailing whitespace stripped, so the needle must be right-trimmed", tc.prompt, needle)
		}
	}
}
