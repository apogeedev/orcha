package conversation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// chromeRegex is acceptance criteria #1 from orcha-ewc6: when rendered Codex
// output contains zero matches against this regex, we know no TUI chrome from
// the rendered terminal has leaked into raw_history.
var chromeRegex = regexp.MustCompile(
	`(?m)(Working…|^[✶✻✽✳✢·]+$|⏵⏵|↓ ?\d.*tokens|^[wW][a-z]{1,3}$)`,
)

// fixtureRolloutEvents is a redacted slice of representative rollout events.
// One per category we explicitly handle, plus a couple we explicitly skip.
const fixtureRolloutEvents = `{"timestamp":"2026-05-05T09:13:08.231Z","type":"session_meta","payload":{"id":"abc","cwd":"/work/dir","cli_version":"0.128.0"}}
{"timestamp":"2026-05-05T09:13:08.232Z","type":"turn_context","payload":{"turn":1}}
{"timestamp":"2026-05-05T09:13:08.232Z","type":"event_msg","payload":{"type":"task_started"}}
{"timestamp":"2026-05-05T09:13:08.500Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"please claim orcha-ewc6"}]}}
{"timestamp":"2026-05-05T09:13:08.600Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"plan: read brief, claim card"}],"content":null}}
{"timestamp":"2026-05-05T09:13:08.700Z","type":"response_item","payload":{"type":"reasoning","summary":[],"content":null,"encrypted_content":"OPAQUE"}}
{"timestamp":"2026-05-05T09:13:08.800Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"On it. ⏵⏵ Working… ✶ ↓ 12 tokens"}]}}
{"timestamp":"2026-05-05T09:13:09.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"bd update orcha-ewc6 --claim\",\"workdir\":\"/work/dir\"}","call_id":"call_1"}}
{"timestamp":"2026-05-05T09:13:09.500Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10}}}}
{"timestamp":"2026-05-05T09:13:09.600Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call_1","output":"Updated issue: orcha-ewc6"}}
{"timestamp":"2026-05-05T09:13:10.000Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"<permissions instructions>...</permissions instructions>"}]}}
{"timestamp":"2026-05-05T09:13:10.100Z","type":"some_unknown_future_type","payload":{"foo":"bar"}}
`

func TestRenderCodexJSONLProducesCanonicalShape(t *testing.T) {
	t.Parallel()

	got := RenderCodexJSONL([]byte(fixtureRolloutEvents))

	want := strings.Join([]string{
		"SESSION: codex 0.128.0 · cwd=/work/dir\n\n",
		"USER: please claim orcha-ewc6\n\n",
		"THINKING: plan: read brief, claim card\n\n",
		"ASSISTANT: On it. ⏵⏵ Working… ✶ ↓ 12 tokens\n\n",
		"TOOL[exec_command] bd update orcha-ewc6 --claim\n",
		"RESULT: Updated issue: orcha-ewc6\n\n",
	}, "")
	if got != want {
		t.Fatalf("RenderCodexJSONL mismatch\n got: %q\nwant: %q", got, want)
	}
}

// TestRenderCodexJSONLChromeFreeForStructuredEvents asserts acceptance #1: a
// rendered transcript contains no TUI chrome shapes when the source events do
// not embed those shapes inside structured text fields. The fixture above
// intentionally hides chrome substrings inside an assistant message to
// distinguish "leaked chrome" (false positive on the regex) from
// "user/assistant text that happens to match" (which is allowed).
func TestRenderCodexJSONLChromeFreeForStructuredEvents(t *testing.T) {
	t.Parallel()

	chromeFreeFixture := `{"timestamp":"2026-05-05T09:13:08.231Z","type":"session_meta","payload":{"cwd":"/x","cli_version":"0"}}
{"timestamp":"2026-05-05T09:13:08.500Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}
{"timestamp":"2026-05-05T09:13:08.800Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"world"}]}}
{"timestamp":"2026-05-05T09:13:09.500Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":3000,"output_tokens":4}}}}
`
	got := RenderCodexJSONL([]byte(chromeFreeFixture))
	if loc := chromeRegex.FindStringIndex(got); loc != nil {
		t.Fatalf("rendered output matched chrome regex at %v: %q", loc, got)
	}
	if !strings.Contains(got, "USER: hello") || !strings.Contains(got, "ASSISTANT: world") {
		t.Fatalf("unexpected render: %q", got)
	}
	if strings.Contains(got, "token_count") || strings.Contains(got, "rate_limits") || strings.Contains(got, "↓") {
		t.Fatalf("event_msg leaked into rendered output: %q", got)
	}
}

func TestRenderCodexJSONLTruncatesLargeResults(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("A", codexMaxResultBytes+1024)
	line := `{"type":"response_item","payload":{"type":"function_call_output","call_id":"x","output":` + jsonString(big) + `}}` + "\n"
	got := RenderCodexJSONL([]byte(line))
	if !strings.Contains(got, "[truncated]") {
		t.Fatalf("expected truncation marker, got %q", got[:200])
	}
	if strings.Count(got, "A") > codexMaxResultBytes+1 {
		t.Fatalf("output not actually truncated: %d A's", strings.Count(got, "A"))
	}
}

func TestRenderCodexJSONLSkipsEmptyReasoning(t *testing.T) {
	t.Parallel()

	line := `{"type":"response_item","payload":{"type":"reasoning","summary":[],"content":null,"encrypted_content":"OPAQUE"}}` + "\n"
	got := RenderCodexJSONL([]byte(line))
	if got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
}

func TestDiscoverCodexRolloutFilePicksByCwdMatch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	day := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(root, "2026", "05", "05")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Three rollout files: one matching cwd, two with different cwds.
	otherCwd := "/some/other/path"
	wantCwd := "/Users/me/work/orcha"
	wantPath := filepath.Join(dir, "rollout-2026-05-05T05-13-00-aaa.jsonl")
	writeRollout(t, filepath.Join(dir, "rollout-2026-05-05T05-12-00-bbb.jsonl"), otherCwd)
	writeRollout(t, wantPath, wantCwd)
	writeRollout(t, filepath.Join(dir, "rollout-2026-05-05T05-14-00-ccc.jsonl"), otherCwd)

	got, err := discoverCodexRolloutFile(day, root, wantCwd, time.Time{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if got != wantPath {
		t.Fatalf("got %q, want %q", got, wantPath)
	}
}

func TestDiscoverCodexRolloutFileSkipsBeforeBaseline(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	day := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(root, "2026", "05", "05")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	wantCwd := "/work"
	stalePath := filepath.Join(dir, "rollout-stale.jsonl")
	writeRollout(t, stalePath, wantCwd)
	pastTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stalePath, pastTime, pastTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	baseline := time.Now().Add(-1 * time.Hour)
	got, err := discoverCodexRolloutFile(day, root, wantCwd, baseline)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty (stale file before baseline), got %q", got)
	}
}

func TestDiscoverCodexRolloutFileFallsBackToYesterday(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	now := time.Date(2026, 5, 6, 0, 30, 0, 0, time.UTC)
	yesterdayDir := filepath.Join(root, "2026", "05", "05")
	if err := os.MkdirAll(yesterdayDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	wantCwd := "/work"
	wantPath := filepath.Join(yesterdayDir, "rollout-2026-05-05T23-59-00-aaa.jsonl")
	writeRollout(t, wantPath, wantCwd)

	got, err := discoverCodexRolloutFile(now, root, wantCwd, time.Time{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if got != wantPath {
		t.Fatalf("got %q, want %q", got, wantPath)
	}
}

// TestDiscoverCodexRolloutFileAcceptsMtimeAtOrAfterBaseline pins the
// orcha-62ou round-1 fix: a rollout file whose mtime is exactly at or just
// after the sentinel baseline must be discoverable. The bug was that baseline
// was sampled AFTER tmux's new-window call, so codex's rollout mtime could
// land slightly before baseline and be rejected forever. This test asserts
// both boundary behaviours so a future regression that re-introduces
// .Before(baseline) without "or equal" handling fails fast.
func TestDiscoverCodexRolloutFileAcceptsMtimeAtOrAfterBaseline(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	day := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(root, "2026", "05", "05")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	cwd := "/work"
	cases := []struct {
		name     string
		mtimeRel time.Duration
	}{
		{"mtime equals baseline", 0},
		{"mtime 5ms after baseline", 5 * time.Millisecond},
		{"mtime 1ns after baseline", 1 * time.Nanosecond},
	}
	for i, tc := range cases {
		tc := tc
		i := i
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, fmt.Sprintf("rollout-case-%d.jsonl", i))
			writeRollout(t, path, cwd)
			baseline := time.Now()
			mtime := baseline.Add(tc.mtimeRel)
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatalf("chtimes: %v", err)
			}

			got, err := discoverCodexRolloutFile(day, root, cwd, baseline)
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			if got != path {
				t.Fatalf("got %q, want %q (mtime %v vs baseline %v)", got, path, mtime, baseline)
			}
			if err := os.Remove(path); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
		})
	}
}

// TestDiscoverCodexRolloutFileSimulatesPostSpawnRace exercises the realistic
// orcha-62ou scenario at the discovery layer: capture baseline, simulate
// codex writing the rollout shortly after, assert discovery finds it.
func TestDiscoverCodexRolloutFileSimulatesPostSpawnRace(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	day := time.Now().UTC()
	dir := filepath.Join(root, day.Format("2006"), day.Format("01"), day.Format("02"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	baseline := time.Now()
	time.Sleep(2 * time.Millisecond)
	cwd := "/work/orcha"
	path := filepath.Join(dir, "rollout-post-spawn.jsonl")
	writeRollout(t, path, cwd)

	got, err := discoverCodexRolloutFile(day, root, cwd, baseline)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if got != path {
		t.Fatalf("got %q, want %q", got, path)
	}
}

func TestDiscoverCodexRolloutFileMissingDirNoError(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	got, err := discoverCodexRolloutFile(time.Now(), root, "/work", time.Time{})
	if err != nil {
		t.Fatalf("expected nil err for missing dirs, got %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty path, got %q", got)
	}
}

func TestDrainCodexJSONLResolvesSymlinkedCwdAndAdvancesOffset(t *testing.T) {
	// Cannot run in parallel: mutates package-level codexSessionsRootOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve test directory: %v", err)
	}
	project := filepath.Join(physicalRoot, "projects", "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Dir(project), alias); err != nil {
		t.Fatalf("symlink project parent: %v", err)
	}
	cwd := filepath.Join(alias, filepath.Base(project))
	sessionsRoot := filepath.Join(root, "fakecodex")
	dayDir := todayRolloutDir(t, sessionsRoot)
	baseline := time.Now().Truncate(time.Second).Add(-time.Minute)
	rolloutPath := filepath.Join(dayDir, "rollout-codex-1.jsonl")
	writeRollout(t, rolloutPath, project)
	// Append additional events after the session_meta line.
	appendRolloutLine(t, rolloutPath,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`)

	// Both distractors would precede the intended rollout in mtime order.
	stalePath := filepath.Join(dayDir, "rollout-stale.jsonl")
	writeRollout(t, stalePath, project)
	staleTime := baseline.Add(-time.Second)
	if err := os.Chtimes(stalePath, staleTime, staleTime); err != nil {
		t.Fatalf("set stale rollout mtime: %v", err)
	}
	otherProject := filepath.Join(physicalRoot, "other", filepath.Base(project))
	if err := os.MkdirAll(otherProject, 0o755); err != nil {
		t.Fatalf("mkdir unrelated project: %v", err)
	}
	otherPath := filepath.Join(dayDir, "rollout-other.jsonl")
	writeRollout(t, otherPath, otherProject)
	if err := os.Chtimes(otherPath, baseline, baseline); err != nil {
		t.Fatalf("set unrelated rollout mtime: %v", err)
	}

	withSessionsRoot(t, sessionsRoot)

	ctx := context.Background()
	cardID := "orcha-codex-1"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "title", "desc"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	sentinel := CodexJSONLSentinel(cwd, baseline)
	if err := store.RegisterCapture(ctx, "@1", cardID, sentinel); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, err := store.GetCapture(ctx, "@1")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if err := DrainCodexJSONL(ctx, store, cap1); err != nil {
		t.Fatalf("DrainCodexJSONL: %v", err)
	}

	cap2, err := store.GetCapture(ctx, "@1")
	if err != nil {
		t.Fatalf("GetCapture post-drain: %v", err)
	}
	if cap2.LogfilePath != rolloutPath {
		t.Fatalf("logfile_path not resolved: %q", cap2.LogfilePath)
	}
	if cap2.ByteOffset == 0 {
		t.Fatalf("byte_offset did not advance: %d", cap2.ByteOffset)
	}

	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "SESSION: codex") {
		t.Fatalf("missing SESSION line: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "USER: hi") {
		t.Fatalf("missing USER line: %q", conv.RawHistory)
	}
	if conv.RawHistory != conv.PlainHistory {
		t.Fatalf("raw and plain should match for codex: raw=%q plain=%q", conv.RawHistory, conv.PlainHistory)
	}
	if loc := chromeRegex.FindStringIndex(conv.RawHistory); loc != nil {
		t.Fatalf("rendered output matched chrome regex at %v: %q", loc, conv.RawHistory)
	}

	// Append more events; second drain must only render the new bytes.
	appendRolloutLine(t, rolloutPath,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}}`)

	cap3, err := store.GetCapture(ctx, "@1")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if err := DrainCodexJSONL(ctx, store, cap3); err != nil {
		t.Fatalf("DrainCodexJSONL second tick: %v", err)
	}

	conv2, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv2.RawHistory, "ASSISTANT: hello") {
		t.Fatalf("second drain missed assistant line: %q", conv2.RawHistory)
	}
	if strings.Count(conv2.RawHistory, "USER: hi") != 1 {
		t.Fatalf("user line duplicated across drains: %q", conv2.RawHistory)
	}
}

func TestDrainCodexJSONLNoErrorWhenRolloutMissing(t *testing.T) {
	// Cannot run in parallel: mutates package-level codexSessionsRootOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	withSessionsRoot(t, filepath.Join(root, "empty-codex-root"))

	ctx := context.Background()
	cardID := "orcha-codex-2"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	sentinel := CodexJSONLSentinel("/no/such/cwd", time.Now())
	if err := store.RegisterCapture(ctx, "@2", cardID, sentinel); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, err := store.GetCapture(ctx, "@2")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if err := DrainCodexJSONL(ctx, store, cap1); err != nil {
		t.Fatalf("DrainCodexJSONL: %v", err)
	}

	cap2, err := store.GetCapture(ctx, "@2")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if !IsCodexJSONLSentinel(cap2.LogfilePath) {
		t.Fatalf("sentinel resolved despite missing file: %q", cap2.LogfilePath)
	}
}

func TestDrainCodexJSONLWaitsForCompleteLine(t *testing.T) {
	// Cannot run in parallel: mutates package-level codexSessionsRootOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cwd := "/work"
	day := time.Now().UTC()
	dayDir := filepath.Join(root, "codex", day.Format("2006"), day.Format("01"), day.Format("02"))
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rolloutPath := filepath.Join(dayDir, "rollout-x.jsonl")
	writeRollout(t, rolloutPath, cwd)
	// Append a complete line plus a partial trailing line (no \n yet).
	appendRolloutLine(t, rolloutPath,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"complete"}]}}`)
	if err := appendRaw(rolloutPath, `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"partia`); err != nil {
		t.Fatalf("append partial: %v", err)
	}

	withSessionsRoot(t, filepath.Join(root, "codex"))

	ctx := context.Background()
	cardID := "orcha-codex-3"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@3", cardID, CodexJSONLSentinel(cwd, time.Time{})); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	cap1, err := store.GetCapture(ctx, "@3")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if err := DrainCodexJSONL(ctx, store, cap1); err != nil {
		t.Fatalf("DrainCodexJSONL: %v", err)
	}

	cap2, err := store.GetCapture(ctx, "@3")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	info, err := os.Stat(rolloutPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if cap2.ByteOffset >= info.Size() {
		t.Fatalf("byte_offset advanced into partial line: %d >= filesize %d", cap2.ByteOffset, info.Size())
	}

	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: complete") {
		t.Fatalf("expected complete user line: %q", conv.RawHistory)
	}
	if strings.Contains(conv.RawHistory, "partia") {
		t.Fatalf("partial line leaked: %q", conv.RawHistory)
	}

	// Complete the trailing line — next drain should pick it up.
	if err := appendRaw(rolloutPath, `l"}]}}`+"\n"); err != nil {
		t.Fatalf("complete partial: %v", err)
	}
	cap3, err := store.GetCapture(ctx, "@3")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if err := DrainCodexJSONL(ctx, store, cap3); err != nil {
		t.Fatalf("DrainCodexJSONL: %v", err)
	}
	conv2, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv2.RawHistory, "USER: partial") {
		t.Fatalf("expected completed user line: %q", conv2.RawHistory)
	}
}

func TestReaperDoesNotDeleteCodexJSONL(t *testing.T) {
	// Cannot run in parallel: mutates package-level codexSessionsRootOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cwd := "/work"
	day := time.Now().UTC()
	dayDir := filepath.Join(root, "codex", day.Format("2006"), day.Format("01"), day.Format("02"))
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rolloutPath := filepath.Join(dayDir, "rollout-r.jsonl")
	writeRollout(t, rolloutPath, cwd)
	appendRolloutLine(t, rolloutPath,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"final"}]}}`)
	withSessionsRoot(t, filepath.Join(root, "codex"))

	ctx := context.Background()
	cardID := "orcha-reap-codex"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@9", cardID, CodexJSONLSentinel(cwd, time.Time{})); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	stopped := false
	if err := OnWindowClosed(ctx, store, "@9", WithStopPipeFunc(func(_ context.Context, _ string) error {
		stopped = true
		return nil
	})); err != nil {
		t.Fatalf("OnWindowClosed: %v", err)
	}

	if stopped {
		t.Fatalf("StopPipe should not be called for codex captures")
	}
	if _, err := os.Stat(rolloutPath); err != nil {
		t.Fatalf("rollout file removed by reaper: %v", err)
	}

	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "ASSISTANT: final") {
		t.Fatalf("final tail not drained on reap: %q", conv.RawHistory)
	}
	caps, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	if len(caps) != 0 {
		t.Fatalf("capture row not deleted: %+v", caps)
	}
}

// TestParseCodexEventsGolden feeds the fixtureRolloutEvents through
// parseCodexEvents and checks role/tool_name mapping.
func TestParseCodexEventsGolden(t *testing.T) {
	t.Parallel()

	events := parseCodexEvents([]byte(fixtureRolloutEvents))

	// Expected events from fixtureRolloutEvents (skipping turn_context, event_msg,
	// developer message, unknown type, empty-reasoning):
	// 1. session_meta
	// 2. user message
	// 3. reasoning (non-empty summary)
	// 4. assistant message (with TUI chrome — text is preserved as-is)
	// 5. function_call exec_command
	// 6. function_call_output
	if len(events) != 6 {
		t.Fatalf("len(events) = %d, want 6; events=%+v", len(events), events)
	}

	cases := []struct {
		role       string
		toolName   string
		toolCallID string
	}{
		{"session_meta", "", ""},
		{"user", "", ""},
		{"reasoning", "", ""},
		{"assistant", "", ""},
		{"tool_call", "exec_command", "call_1"},
		{"tool_result", "", "call_1"}, // name resolved by AppendMessages; ToolCallID links to call_1
	}
	for i, want := range cases {
		got := events[i]
		if got.Role != want.role {
			t.Errorf("event[%d].Role = %q, want %q", i, got.Role, want.role)
		}
		if got.ToolName != want.toolName {
			t.Errorf("event[%d].ToolName = %q, want %q", i, got.ToolName, want.toolName)
		}
		if got.ToolCallID != want.toolCallID {
			t.Errorf("event[%d].ToolCallID = %q, want %q", i, got.ToolCallID, want.toolCallID)
		}
		if got.PayloadJSON == "" {
			t.Errorf("event[%d].PayloadJSON is empty", i)
		}
		if got.RenderedText == "" {
			t.Errorf("event[%d].RenderedText is empty", i)
		}
	}

	// Concatenated rendered_text must match standalone RenderCodexJSONL.
	var combined strings.Builder
	for _, ev := range events {
		combined.WriteString(ev.RenderedText)
	}
	want := RenderCodexJSONL([]byte(fixtureRolloutEvents))
	if combined.String() != want {
		t.Fatalf("concatenated rendered_text mismatch:\n got: %q\nwant: %q", combined.String(), want)
	}
}

func TestCodexPlanItemNormalizesToExitPlanModeAndDeduplicates(t *testing.T) {
	line, err := os.ReadFile("testdata/codex_plan_item.jsonl")
	if err != nil {
		t.Fatalf("ReadFile fixture: %v", err)
	}
	events := parseCodexEvents(line)
	if len(events) != 1 {
		t.Fatalf("parseCodexEvents produced %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.Role != "tool_call" || ev.ToolName != "ExitPlanMode" || ev.ToolCallID != "codex-plan-turn-42-plan" {
		t.Fatalf("normalized event = %+v", ev)
	}
	if !strings.Contains(ev.PayloadJSON, `"plan":"- inspect\n- implement\n"`) {
		t.Fatalf("plan payload does not preserve item.text: %s", ev.PayloadJSON)
	}

	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	const cardID, windowID = "director:codex-plan", "@codex-plan"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "Codex plan", ""); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, windowID, cardID, CodexJSONLSentinel("/tmp/codex-plan", time.Now())); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := store.AppendMessages(ctx, cardID, windowID, ev.RenderedText, events, int64(len(line))); err != nil {
			t.Fatalf("AppendMessages replay %d: %v", i, err)
		}
	}
	msgs, _, err := store.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	planRows := 0
	for _, msg := range msgs {
		if msg.Role == "tool_call" && msg.ToolName == "ExitPlanMode" {
			planRows++
		}
	}
	if planRows != 1 {
		t.Fatalf("plan rows after replay = %d, want 1", planRows)
	}
	if id, found, err := store.FindPendingExitPlanModeID(ctx, cardID); err != nil || !found || id != ev.ToolCallID {
		t.Fatalf("FindPendingExitPlanModeID = (%q, %v, %v), want (%q, true, nil)", id, found, err, ev.ToolCallID)
	}
}

func TestCodexCollaborationModeEventsBecomeStateRows(t *testing.T) {
	data := []byte("{\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"collaboration_mode_kind\":\"plan\"}}\n" +
		"{\"type\":\"world_state\",\"collaboration_mode\":{\"mode\":\"default\"}}\n")
	events := parseCodexEvents(data)
	if len(events) != 2 {
		t.Fatalf("collaboration event count = %d, want 2: %+v", len(events), events)
	}
	for i, ev := range events {
		if ev.Role != "collaboration_mode" || ev.RenderedText != "" {
			t.Errorf("event[%d] = %+v, want non-rendered collaboration_mode row", i, ev)
		}
	}
}

func TestDrainCodexJSONLPopulatesMessagesTable(t *testing.T) {
	// Cannot run in parallel: mutates package-level codexSessionsRootOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cwd := "/work/orcha-msg"
	day := time.Now().UTC()
	dayDir := filepath.Join(root, "fakecodex2", day.Format("2006"), day.Format("01"), day.Format("02"))
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rolloutPath := filepath.Join(dayDir, "rollout-msg.jsonl")
	writeRollout(t, rolloutPath, cwd)
	appendRolloutLine(t, rolloutPath,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"do it"}]}}`)
	appendRolloutLine(t, rolloutPath,
		`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"ls\"}","call_id":"c1"}}`)
	appendRolloutLine(t, rolloutPath,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok"}}`)

	withSessionsRoot(t, filepath.Join(root, "fakecodex2"))

	ctx := context.Background()
	cardID := "orcha-codex-msg"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@msg1", cardID, CodexJSONLSentinel(cwd, time.Now().Add(-time.Minute))); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, err := store.GetCapture(ctx, "@msg1")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if err := DrainCodexJSONL(ctx, store, cap1); err != nil {
		t.Fatalf("DrainCodexJSONL: %v", err)
	}

	msgs, total, err := store.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// session_meta + user + function_call + function_call_output = 4
	if total != 4 {
		t.Fatalf("total = %d, want 4", total)
	}
	if msgs[0].Role != "session_meta" {
		t.Fatalf("msgs[0].Role = %q, want session_meta", msgs[0].Role)
	}
	if msgs[1].Role != "user" {
		t.Fatalf("msgs[1].Role = %q, want user", msgs[1].Role)
	}
	if msgs[2].Role != "tool_call" || msgs[2].ToolName != "exec_command" {
		t.Fatalf("msgs[2]: role=%q tool_name=%q want tool_call/exec_command", msgs[2].Role, msgs[2].ToolName)
	}
	if msgs[3].Role != "tool_result" || msgs[3].ToolName != "exec_command" {
		t.Fatalf("msgs[3]: role=%q tool_name=%q want tool_result/exec_command", msgs[3].Role, msgs[3].ToolName)
	}

	// raw_history must also be populated (dual-write).
	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: do it") {
		t.Fatalf("raw_history missing USER: do it: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "TOOL[exec_command]") {
		t.Fatalf("raw_history missing TOOL[exec_command]: %q", conv.RawHistory)
	}
}

// helpers

func withSessionsRoot(t *testing.T, root string) {
	t.Helper()
	prev := codexSessionsRootOverride
	codexSessionsRootOverride = root
	t.Cleanup(func() { codexSessionsRootOverride = prev })
}

func writeRollout(t *testing.T, path, cwd string) {
	t.Helper()
	line := `{"type":"session_meta","timestamp":"2026-05-05T00:00:00Z","payload":{"cwd":` + jsonString(cwd) + `,"cli_version":"0.128.0","id":"test"}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatalf("write rollout: %v", err)
	}
}

func appendRolloutLine(t *testing.T, path, line string) {
	t.Helper()
	if err := appendRaw(path, line+"\n"); err != nil {
		t.Fatalf("append: %v", err)
	}
}

func appendRaw(path, s string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(s)
	return err
}

// jsonString quotes s as a JSON string literal. Used inside fixture lines so
// embedded paths or large blobs survive the JSONL parser unchanged.
func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				const hex = "0123456789abcdef"
				b.WriteByte(hex[(r>>4)&0xf])
				b.WriteByte(hex[r&0xf])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
