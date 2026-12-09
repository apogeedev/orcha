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

// chromeArtefactRe is the same regex listed in orcha-3jfj's acceptance
// criterion #1; if any of these patterns ever appears in rendered Claude
// output, ingestion has regressed.
var chromeArtefactRe = regexp.MustCompile(
	`(Working…|thinking with .* effort|almost done thinking|⏵⏵|⏵⏵bypass|↓ ?\d.*tokens|^[✶✻✽✳✢·]+$)`,
)

const sampleJSONL = `{"type":"last-prompt","leafUuid":"x","sessionId":"s"}
{"type":"permission-mode","permissionMode":"bypassPermissions","sessionId":"s"}
{"type":"system","subtype":"summary","sessionId":"s"}
{"type":"attachment","attachment":{"type":"hook_success"},"cwd":"/tmp/work","sessionId":"s"}
{"type":"user","message":{"role":"user","content":"hello, please do the thing"}}
{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"plan it"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"OK, running ls."}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls /tmp","description":"list tmp"}}]}}
{"type":"user","message":{"role":"user","content":[{"tool_use_id":"t1","type":"tool_result","content":"file1\nfile2\n"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"done."}]}}
{"type":"ai-title","title":"do the thing"}
`

func TestRenderClaudeJSONLProducesCanonicalShape(t *testing.T) {
	t.Parallel()

	got := RenderClaudeJSONL([]byte(sampleJSONL))

	want := strings.Join([]string{
		"USER: hello, please do the thing",
		"",
		"THINKING: plan it",
		"",
		"ASSISTANT: OK, running ls.",
		"",
		"TOOL[Bash] ls /tmp",
		"RESULT: file1\nfile2\n",
		"",
		"ASSISTANT: done.",
		"",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("RenderClaudeJSONL mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if chromeArtefactRe.MatchString(got) {
		t.Fatalf("rendered output contains TUI chrome artefact: %q", got)
	}
}

func TestRenderClaudeJSONLSkipsEmptyThinking(t *testing.T) {
	t.Parallel()

	jsonl := `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"","signature":"abc"},{"type":"text","text":"hi"}]}}` + "\n"
	got := RenderClaudeJSONL([]byte(jsonl))
	if strings.Contains(got, "THINKING:") {
		t.Fatalf("empty-thinking block should be skipped: %q", got)
	}
	if !strings.Contains(got, "ASSISTANT: hi") {
		t.Fatalf("text block missing: %q", got)
	}
}

func TestRenderClaudeJSONLTruncatesLargeToolResults(t *testing.T) {
	t.Parallel()

	huge := strings.Repeat("x", maxToolResultBytes+1024)
	jsonl := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"t1","type":"tool_result","content":%q}]}}`+"\n", huge)
	got := RenderClaudeJSONL([]byte(jsonl))
	if !strings.Contains(got, "[truncated]") {
		t.Fatalf("expected truncation marker, got %q", got[:200])
	}
	if len(got) > maxToolResultBytes+200 {
		t.Fatalf("rendered output too large: %d bytes", len(got))
	}
}

func TestRenderClaudeJSONLToolResultArrayContent(t *testing.T) {
	t.Parallel()

	jsonl := `{"type":"user","message":{"role":"user","content":[{"tool_use_id":"t1","type":"tool_result","content":[{"type":"text","text":"line"}]}]}}` + "\n"
	got := RenderClaudeJSONL([]byte(jsonl))
	if !strings.Contains(got, "RESULT: line") {
		t.Fatalf("expected RESULT: line, got %q", got)
	}
}

func TestDiscoverClaudeJSONLFileMatchesCwd(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cwd := "/Users/test/project"
	other := "/Users/test/somewhere-else"
	ts := time.Now().UTC().Format(time.RFC3339Nano)

	matchPath := filepath.Join(dir, "match.jsonl")
	mismatchPath := filepath.Join(dir, "mismatch.jsonl")

	// last-prompt has no timestamp; attachment carries one so the probe finds it.
	matchContent := fmt.Sprintf(`{"type":"last-prompt","sessionId":"s"}`+"\n"+
		`{"type":"attachment","cwd":%q,"timestamp":%q,"sessionId":"s"}`+"\n", cwd, ts)
	mismatchContent := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q,"sessionId":"s"}`+"\n", other, ts)

	if err := os.WriteFile(matchPath, []byte(matchContent), 0o644); err != nil {
		t.Fatalf("write match: %v", err)
	}
	if err := os.WriteFile(mismatchPath, []byte(mismatchContent), 0o644); err != nil {
		t.Fatalf("write mismatch: %v", err)
	}

	got, ok, err := discoverClaudeJSONLFile(context.Background(), dir, cwd, time.Now().Add(-time.Hour), time.Time{}, nil, "")
	if err != nil {
		t.Fatalf("discoverClaudeJSONLFile error = %v", err)
	}
	if !ok {
		t.Fatal("discoverClaudeJSONLFile: ok = false, want true")
	}
	if got != matchPath {
		t.Fatalf("got %q, want %q", got, matchPath)
	}
}

func TestDiscoverClaudeJSONLFileFiltersByMTime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cwd := "/Users/test/project"
	stale := filepath.Join(dir, "stale.jsonl")
	stalePast := time.Now().Add(-2 * time.Hour)
	if err := os.WriteFile(stale, []byte(fmt.Sprintf(`{"type":"attachment","cwd":%q}`+"\n", cwd)), 0o644); err != nil {
		t.Fatalf("write stale: %v", err)
	}
	if err := os.Chtimes(stale, stalePast, stalePast); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	_, ok, err := discoverClaudeJSONLFile(context.Background(), dir, cwd, time.Now(), time.Time{}, nil, "")
	if err != nil {
		t.Fatalf("discoverClaudeJSONLFile error = %v", err)
	}
	if ok {
		t.Fatal("discoverClaudeJSONLFile returned a stale file")
	}
}

func TestDiscoverClaudeJSONLFilePicksSmallestTimestampWhenMultipleMatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cwd := "/Users/test/project"
	baseline := time.Now().Add(-time.Hour)

	// earlyTs < lateTs; selection must pick the file with earlyTs regardless of mtime.
	earlyTs := time.Now().Add(-30 * time.Minute).UTC()
	lateTs := time.Now().Add(-10 * time.Minute).UTC()

	early := filepath.Join(dir, "early.jsonl")
	late := filepath.Join(dir, "late.jsonl")

	writeFixture := func(path string, ts time.Time) {
		t.Helper()
		content := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n",
			cwd, ts.Format(time.RFC3339Nano))
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	writeFixture(early, earlyTs)
	writeFixture(late, lateTs)

	// Give early a newer mtime than late to ensure mtime is not the selection criterion.
	newerMtime := time.Now().Add(-5 * time.Minute)
	olderMtime := time.Now().Add(-20 * time.Minute)
	if err := os.Chtimes(early, newerMtime, newerMtime); err != nil {
		t.Fatalf("chtimes early: %v", err)
	}
	if err := os.Chtimes(late, olderMtime, olderMtime); err != nil {
		t.Fatalf("chtimes late: %v", err)
	}

	got, ok, err := discoverClaudeJSONLFile(context.Background(), dir, cwd, baseline, time.Time{}, nil, "")
	if err != nil {
		t.Fatalf("discoverClaudeJSONLFile error = %v", err)
	}
	if !ok || got != early {
		t.Fatalf("got %q, ok=%v; want %q (smallest firstTs wins, not newest mtime)", got, ok, early)
	}
}

func TestSanitizeCwdForClaude(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"/Users/test/tests/.orcha/work/x", "-Users-test-tests--orcha-work-x"},
		{"/Users/test/demo_project/work_tree", "-Users-test-demo-project-work-tree"},
	}
	for _, tc := range cases {
		got := sanitizeCwdForClaude(tc.in)
		if got != tc.want {
			t.Errorf("sanitizeCwdForClaude(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDrainClaudeJSONLResolvesSentinelAndAdvancesOffset(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/tmp/orcha-jsonl-test"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	jsonl := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
		`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n", cwd, ts)
	if err := os.WriteFile(jsonlPath, []byte(jsonl), 0o644); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-jsonl", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@77", "orcha-jsonl", ClaudeJSONLSentinel(cwd, time.Now().Add(-time.Hour))); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	captures, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures len = %d", len(captures))
	}
	if err := DrainClaudeJSONL(ctx, store, captures[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL: %v", err)
	}

	resolved, err := store.GetCapture(ctx, "@77")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if resolved.LogfilePath != jsonlPath {
		t.Fatalf("LogfilePath = %q, want %q", resolved.LogfilePath, jsonlPath)
	}
	if resolved.ByteOffset != int64(len(jsonl)) {
		t.Fatalf("ByteOffset = %d, want %d", resolved.ByteOffset, len(jsonl))
	}

	conv, err := store.GetConversation(ctx, "orcha-jsonl")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: hi") {
		t.Fatalf("RawHistory = %q, want USER: hi", conv.RawHistory)
	}
	if chromeArtefactRe.MatchString(conv.RawHistory) {
		t.Fatalf("RawHistory contains chrome artefact: %q", conv.RawHistory)
	}
	if conv.RawHistory != conv.PlainHistory {
		t.Fatalf("PlainHistory must equal RawHistory for JSONL captures; got\nraw=%q\nplain=%q", conv.RawHistory, conv.PlainHistory)
	}

	// Append a new event and drain again — offset should advance, no
	// duplicates should appear.
	more := `{"type":"assistant","message":{"content":[{"type":"text","text":"bye"}]}}` + "\n"
	f, err := os.OpenFile(jsonlPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.WriteString(more); err != nil {
		f.Close()
		t.Fatalf("append: %v", err)
	}
	f.Close()

	captures2, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	if err := DrainClaudeJSONL(ctx, store, captures2[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL second: %v", err)
	}

	conv2, err := store.GetConversation(ctx, "orcha-jsonl")
	if err != nil {
		t.Fatalf("GetConversation 2: %v", err)
	}
	if strings.Count(conv2.RawHistory, "USER: hi") != 1 {
		t.Fatalf("USER: hi duplicated: %q", conv2.RawHistory)
	}
	if !strings.Contains(conv2.RawHistory, "ASSISTANT: bye") {
		t.Fatalf("ASSISTANT: bye missing: %q", conv2.RawHistory)
	}
}

// TestClaudeJSONLKnownPathDrainsWithoutDiscovery verifies that a capture
// registered directly against ClaudeJSONLKnownPath's result (the transcript
// path for a session whose UUID orcha generated itself) is drained straight
// away — no sentinel, no Discover call, no first-event-timestamp/mtime/grace
// window heuristics — even when other candidate JSONL files with mismatched
// cwd or stale mtimes exist in the same project directory and would have
// confused (or been rejected by) discoverClaudeJSONLFile.
func TestClaudeJSONLKnownPathDrainsWithoutDiscovery(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	cwd := "/tmp/orcha-known-path-test"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	sessionID := "5b1e3c2a-2222-4444-8888-abcdefabcdef"
	knownPath := ClaudeJSONLKnownPath(home, cwd, sessionID)
	if filepath.Base(knownPath) != sessionID+".jsonl" {
		t.Fatalf("ClaudeJSONLKnownPath = %q, want basename %s.jsonl", knownPath, sessionID)
	}

	// A decoy file that a heuristic scan (wrong cwd, but a very old mtime) must
	// never be confused with. Its presence proves the direct path is used
	// rather than any directory scan.
	decoyPath := filepath.Join(projectDir, "decoy-session.jsonl")
	decoy := fmt.Sprintf(`{"type":"user","cwd":%q,"timestamp":%q,"message":{"role":"user","content":"decoy"}}`+"\n",
		"/tmp/some-other-cwd", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(decoyPath, []byte(decoy), 0o644); err != nil {
		t.Fatalf("write decoy jsonl: %v", err)
	}

	jsonl := `{"type":"user","message":{"role":"user","content":"hello from known path"}}` + "\n"
	if err := os.WriteFile(knownPath, []byte(jsonl), 0o644); err != nil {
		t.Fatalf("write known-path jsonl: %v", err)
	}

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "director:d-known", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	// Registered directly against the resolved path -- not a sentinel.
	if err := store.RegisterCapture(ctx, "@known1", "director:d-known", knownPath); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	captures, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures len = %d", len(captures))
	}
	if (claudeAdapter{}).IsSentinel(captures[0].LogfilePath) {
		t.Fatalf("known-path capture must not be treated as an unresolved sentinel: %q", captures[0].LogfilePath)
	}
	if err := DrainClaudeJSONL(ctx, store, captures[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL: %v", err)
	}

	resolved, err := store.GetCapture(ctx, "@known1")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if resolved.LogfilePath != knownPath {
		t.Fatalf("LogfilePath = %q, want %q (unchanged -- no discovery rewrite)", resolved.LogfilePath, knownPath)
	}

	conv, err := store.GetConversation(ctx, "director:d-known")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "hello from known path") {
		t.Fatalf("RawHistory = %q, want the known-path transcript's content", conv.RawHistory)
	}
	if strings.Contains(conv.RawHistory, "decoy") {
		t.Fatalf("RawHistory = %q, must not contain the decoy file's content", conv.RawHistory)
	}
}

// TestDrainClaudeJSONLResolvesSentinelUnderSymlinkedCwd is the regression
// test for orcha-kt2y5: on macOS the default TMPDIR (and thus t.TempDir())
// lives under /var, a symlink to /private/var. Claude Code records cwd in
// the JSONL already resolved via EvalSymlinks, but the sentinel embeds the
// project's raw, unresolved cwd. Discover must resolve its cwd the same way
// before both the project-dir lookup and the per-candidate cwd equality
// check, or the candidate is rejected forever and DrainOne never advances
// past offset 0.
func TestDrainClaudeJSONLResolvesSentinelUnderSymlinkedCwd(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	realDir := t.TempDir()
	linkParent := t.TempDir()
	linkDir := filepath.Join(linkParent, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("cannot create symlink (likely unsupported): %v", err)
	}
	resolvedCwd, err := filepath.EvalSymlinks(linkDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(linkDir): %v", err)
	}
	if resolvedCwd == linkDir {
		t.Skip("symlink did not actually resolve to a different path on this host")
	}

	// The transcript's project dir and cwd field are both keyed off the
	// resolved path, matching Claude Code's real behaviour.
	projectDir := ClaudeProjectDir(home, resolvedCwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	jsonl := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
		`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n", resolvedCwd, ts)
	if err := os.WriteFile(jsonlPath, []byte(jsonl), 0o644); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-jsonl-symlink", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	// The registered cwd is the raw, unresolved symlink path — the sentinel
	// as it would actually be created for a session whose projectDir lives
	// under a symlinked path (e.g. t.TempDir() on macOS).
	if err := store.RegisterCapture(ctx, "@88", "orcha-jsonl-symlink", ClaudeJSONLSentinel(linkDir, time.Now().Add(-time.Hour))); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	captures, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	if len(captures) != 1 {
		t.Fatalf("captures len = %d", len(captures))
	}
	if err := DrainClaudeJSONL(ctx, store, captures[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL: %v", err)
	}

	resolved, err := store.GetCapture(ctx, "@88")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if resolved.LogfilePath != jsonlPath {
		t.Fatalf("LogfilePath = %q, want %q (sentinel never resolved — symlinked cwd bug)", resolved.LogfilePath, jsonlPath)
	}
	if resolved.ByteOffset != int64(len(jsonl)) {
		t.Fatalf("ByteOffset = %d, want %d", resolved.ByteOffset, len(jsonl))
	}

	conv, err := store.GetConversation(ctx, "orcha-jsonl-symlink")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: hi") {
		t.Fatalf("RawHistory = %q, want USER: hi", conv.RawHistory)
	}
}

func TestDrainClaudeJSONLNoErrorWhenSessionFileMissing(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-pending", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@1", "orcha-pending", ClaudeJSONLSentinel("/tmp/nope", time.Now())); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	captures, _ := store.ListCaptures(ctx)
	if err := DrainClaudeJSONL(ctx, store, captures[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL on missing project dir = %v, want nil", err)
	}

	got, _ := store.GetCapture(ctx, "@1")
	if !strings.HasPrefix(got.LogfilePath, claudeJSONLScheme) {
		t.Fatalf("LogfilePath = %q, want unresolved sentinel", got.LogfilePath)
	}
}

// TestDrainClaudeJSONLDiscoversFileWrittenBeforeRegisterCapture is the
// regression test for the discovery race the original card surfaced:
// Claude Code may write its first JSONL events before RegisterCapture
// returns, so capture.StartedAt is *after* the file's mtime. A sentinel
// without an embedded pre-new-window baseline would (with only a 1-second
// tolerance against StartedAt) reject the file forever and leave the
// conversation row empty. The fix samples a baseline pre-new-window and
// embeds it in the sentinel so discovery uses a wall-clock floor that
// always precedes the JSONL file's mtime.
func TestDrainClaudeJSONLDiscoversFileWrittenBeforeRegisterCapture(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/tmp/orcha-jsonl-race"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Simulate the timeline: baseline sampled at T-10s, JSONL file written
	// with mtime T-5s, RegisterCapture called now (started_at = now). The
	// gap (5s) is well past the historical 1-second tolerance, so the
	// pre-fix code would reject this file even though it is the correct
	// transcript for this run.
	baseline := time.Now().Add(-10 * time.Second)
	jsonlMTime := time.Now().Add(-5 * time.Second)

	jsonlPath := filepath.Join(projectDir, "race.jsonl")
	// timestamp inside the file is the moment Claude wrote the first event
	// (approximated by jsonlMTime); it must be ≥ baseline so discovery selects it.
	body := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
		`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n",
		cwd, jsonlMTime.UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(jsonlPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}
	if err := os.Chtimes(jsonlPath, jsonlMTime, jsonlMTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-race", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@99", "orcha-race", ClaudeJSONLSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	captures, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	// Sanity: started_at must be strictly after the JSONL mtime so this
	// test exercises the race (and would fail under the pre-fix code).
	if !captures[0].StartedAt.After(jsonlMTime) {
		t.Fatalf("test setup invalid: StartedAt %v is not after jsonl mtime %v",
			captures[0].StartedAt, jsonlMTime)
	}

	if err := DrainClaudeJSONL(ctx, store, captures[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL: %v", err)
	}

	resolved, err := store.GetCapture(ctx, "@99")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if resolved.LogfilePath != jsonlPath {
		t.Fatalf("LogfilePath = %q, want %q (race: file written before RegisterCapture)", resolved.LogfilePath, jsonlPath)
	}
	conv, err := store.GetConversation(ctx, "orcha-race")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: hi") {
		t.Fatalf("RawHistory missing 'USER: hi': %q", conv.RawHistory)
	}
}

func TestDrainClaudeJSONLStaleSentinelCannotClaimFutureDirectorTranscript(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	ctx := context.Background()
	cwd := "/tmp/orcha-jsonl-stale-director"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	staleBaseline := time.Now().Add(-20 * time.Minute).Truncate(time.Millisecond)
	staleStarted := staleBaseline.Add(2 * time.Second)
	freshBaseline := staleBaseline.Add(15 * time.Minute)
	freshStarted := freshBaseline.Add(2 * time.Second)
	freshFirstEvent := freshBaseline.Add(time.Second)

	freshPath := filepath.Join(projectDir, "fresh-director.jsonl")
	body := fmt.Sprintf(
		`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
			`{"type":"assistant","message":{"content":[{"type":"text","text":"fresh director"}]}}`+"\n",
		cwd, freshFirstEvent.UTC().Format(time.RFC3339Nano),
	)
	if err := os.WriteFile(freshPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write fresh JSONL: %v", err)
	}
	if err := os.Chtimes(freshPath, freshFirstEvent, freshFirstEvent); err != nil {
		t.Fatalf("chtimes fresh JSONL: %v", err)
	}

	if _, err := store.GetOrCreateConversation(ctx, "director:stale", "stale", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation stale: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@stale", "director:stale", ClaudeJSONLSentinel(cwd, staleBaseline)); err != nil {
		t.Fatalf("RegisterCapture stale: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE capture_state SET started_at = ? WHERE window_id = ?`, staleStarted, "@stale"); err != nil {
		t.Fatalf("set stale started_at: %v", err)
	}

	if _, err := store.GetOrCreateConversation(ctx, "director:fresh", "fresh", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation fresh: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@fresh", "director:fresh", ClaudeJSONLSentinel(cwd, freshBaseline)); err != nil {
		t.Fatalf("RegisterCapture fresh: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE capture_state SET started_at = ? WHERE window_id = ?`, freshStarted, "@fresh"); err != nil {
		t.Fatalf("set fresh started_at: %v", err)
	}

	NewIngester(store, 0).drainAll(ctx)

	stale, err := store.GetCapture(ctx, "@stale")
	if err != nil {
		t.Fatalf("GetCapture stale: %v", err)
	}
	if stale.LogfilePath != ClaudeJSONLSentinel(cwd, staleBaseline) {
		t.Fatalf("stale capture claimed %q, want unresolved sentinel", stale.LogfilePath)
	}

	fresh, err := store.GetCapture(ctx, "@fresh")
	if err != nil {
		t.Fatalf("GetCapture fresh: %v", err)
	}
	if fresh.LogfilePath != freshPath {
		t.Fatalf("fresh capture resolved to %q, want %q", fresh.LogfilePath, freshPath)
	}

	conv, err := store.GetConversation(ctx, "director:fresh")
	if err != nil {
		t.Fatalf("GetConversation fresh: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "fresh director") {
		t.Fatalf("fresh conversation missing JSONL content: %q", conv.RawHistory)
	}
}

// TestDrainClaudeJSONLStaleSentinelClaimsTranscriptInsideGraceWindow documents
// the boundary the 15-minute case above does not exercise: when a fresh
// director's first JSONL event falls INSIDE the stale sentinel's 2-minute
// claudeJSONLLaunchGrace window (here 45s after the stale capture's
// started_at), ListCaptures' oldest-first drain order lets the stale,
// unresolved capture discover and claim the fresh transcript before the
// fresh capture's own drain runs — reproducing the "ghost director" bug from
// the card's real-world instance. This is precisely why a capture must never
// be allowed to survive its tmux window: the discovery heuristic itself is
// unchanged (out of scope for this card) and remains vulnerable whenever a
// stale row lingers.
func TestDrainClaudeJSONLStaleSentinelClaimsTranscriptInsideGraceWindow(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	ctx := context.Background()
	cwd := "/tmp/orcha-jsonl-stale-director-inside-grace"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	staleBaseline := time.Now().Add(-20 * time.Minute).Truncate(time.Millisecond)
	staleStarted := staleBaseline.Add(2 * time.Second)
	// 45s after staleStarted: inside the 2-minute claudeJSONLLaunchGrace window
	// measured from staleStarted (claudeAdapter.Discover: latestFirstEvent =
	// capture.StartedAt.Add(claudeJSONLLaunchGrace)).
	freshBaseline := staleStarted.Add(45 * time.Second)
	freshStarted := freshBaseline.Add(2 * time.Second)
	freshFirstEvent := freshBaseline.Add(time.Second)

	freshPath := filepath.Join(projectDir, "fresh-director-inside-grace.jsonl")
	body := fmt.Sprintf(
		`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
			`{"type":"assistant","message":{"content":[{"type":"text","text":"fresh director inside grace"}]}}`+"\n",
		cwd, freshFirstEvent.UTC().Format(time.RFC3339Nano),
	)
	if err := os.WriteFile(freshPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write fresh JSONL: %v", err)
	}
	if err := os.Chtimes(freshPath, freshFirstEvent, freshFirstEvent); err != nil {
		t.Fatalf("chtimes fresh JSONL: %v", err)
	}

	if _, err := store.GetOrCreateConversation(ctx, "director:stale-grace", "stale", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation stale: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@stale-grace", "director:stale-grace", ClaudeJSONLSentinel(cwd, staleBaseline)); err != nil {
		t.Fatalf("RegisterCapture stale: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE capture_state SET started_at = ? WHERE window_id = ?`, staleStarted, "@stale-grace"); err != nil {
		t.Fatalf("set stale started_at: %v", err)
	}

	if _, err := store.GetOrCreateConversation(ctx, "director:fresh-grace", "fresh", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation fresh: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@fresh-grace", "director:fresh-grace", ClaudeJSONLSentinel(cwd, freshBaseline)); err != nil {
		t.Fatalf("RegisterCapture fresh: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE capture_state SET started_at = ? WHERE window_id = ?`, freshStarted, "@fresh-grace"); err != nil {
		t.Fatalf("set fresh started_at: %v", err)
	}

	NewIngester(store, 0).drainAll(ctx)

	stale, err := store.GetCapture(ctx, "@stale-grace")
	if err != nil {
		t.Fatalf("GetCapture stale: %v", err)
	}
	if stale.LogfilePath != freshPath {
		t.Fatalf("stale capture resolved to %q, want it to have claimed %q (grace-window boundary bug)", stale.LogfilePath, freshPath)
	}

	fresh, err := store.GetCapture(ctx, "@fresh-grace")
	if err != nil {
		t.Fatalf("GetCapture fresh: %v", err)
	}
	if fresh.LogfilePath != ClaudeJSONLSentinel(cwd, freshBaseline) {
		t.Fatalf("fresh capture resolved to %q, want it to remain unresolved (file already claimed by stale capture)", fresh.LogfilePath)
	}
}

// TestParseClaudeJSONLSentinelLegacyFormat keeps backward compatibility for
// any capture rows persisted before the sentinel was changed to embed a
// baseline timestamp. Old rows should still parse with a zero baseline so
// claudeAdapter.Discover can fall back to capture.StartedAt.
func TestParseClaudeJSONLSentinelLegacyFormat(t *testing.T) {
	t.Parallel()
	cwd, baseline, ok := ParseClaudeJSONLSentinel("claude-jsonl:/Users/test/work")
	if !ok {
		t.Fatal("legacy sentinel not parsed")
	}
	if cwd != "/Users/test/work" {
		t.Fatalf("cwd = %q, want /Users/test/work", cwd)
	}
	if !baseline.IsZero() {
		t.Fatalf("legacy sentinel produced non-zero baseline %v", baseline)
	}
}

func TestIsClaudeJSONLPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path string
		want bool
	}{
		{"claude-jsonl:/tmp/work", true},
		{"/Users/test/.claude/projects/abc/foo.jsonl", true},
		{"/tmp/orcha/logs/at42.log", false},
		{"", false},
	}
	for _, c := range cases {
		if got := IsClaudeJSONLPath(c.path); got != c.want {
			t.Errorf("IsClaudeJSONLPath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

// TestParseClaudeEventsGolden feeds the sampleJSONL fixture through
// parseClaudeEvents and asserts the resulting rows match expected fields.
// Note: tool_result.ToolName is empty at parse time — name resolution happens
// in AppendMessages using ToolCallID. This test verifies ToolCallID is wired
// correctly so AppendMessages can do the lookup.
func TestParseClaudeEventsGolden(t *testing.T) {
	t.Parallel()

	events := parseClaudeEvents([]byte(sampleJSONL))

	// Expected events from sampleJSONL (housekeeping lines are skipped):
	// 1. user text "hello, please do the thing"
	// 2. assistant thinking "plan it"
	// 3. assistant text "OK, running ls."
	// 4. tool_call Bash (id="t1")
	// 5. tool_result (tool_use_id="t1")
	// 6. assistant text "done."
	if len(events) != 6 {
		t.Fatalf("len(events) = %d, want 6; events=%+v", len(events), events)
	}

	cases := []struct {
		role       string
		toolName   string
		toolCallID string
	}{
		{"user", "", ""},
		{"reasoning", "", ""},
		{"assistant", "", ""},
		{"tool_call", "Bash", "t1"},
		{"tool_result", "", "t1"}, // name resolved by AppendMessages; ToolCallID links to t1
		{"assistant", "", ""},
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

	// rendered_text concatenated must match the standalone RenderClaudeJSONL output.
	var combined strings.Builder
	for _, ev := range events {
		combined.WriteString(ev.RenderedText)
	}
	want := RenderClaudeJSONL([]byte(sampleJSONL))
	if combined.String() != want {
		t.Fatalf("concatenated rendered_text mismatch:\n got: %q\nwant: %q", combined.String(), want)
	}
}

func TestDrainClaudeJSONLPopulatesMessagesTable(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	cwd := "/tmp/orcha-messages-test"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	jsonlPath := filepath.Join(projectDir, "session.jsonl")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	jsonl := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
		`{"type":"user","message":{"role":"user","content":"hello"}}`+"\n"+
		`{"type":"assistant","message":{"content":[{"type":"text","text":"world"}]}}`+"\n"+
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}`+"\n"+
		`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"t1","type":"tool_result","content":"ok\n"}]}}`+"\n", cwd, ts)
	if err := os.WriteFile(jsonlPath, []byte(jsonl), 0o644); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-msg-claude", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@m1", "orcha-msg-claude", ClaudeJSONLSentinel(cwd, time.Now().Add(-time.Hour))); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	captures, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	if err := DrainClaudeJSONL(ctx, store, captures[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL: %v", err)
	}

	msgs, total, err := store.ListMessages(ctx, "orcha-msg-claude", 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// user + assistant + tool_call + tool_result = 4
	if total != 4 {
		t.Fatalf("total = %d, want 4", total)
	}
	if msgs[0].Role != "user" || msgs[1].Role != "assistant" {
		t.Fatalf("roles[0,1] = %q,%q want user,assistant", msgs[0].Role, msgs[1].Role)
	}
	if msgs[0].Seq != 1 || msgs[1].Seq != 2 {
		t.Fatalf("seqs = %d,%d want 1,2", msgs[0].Seq, msgs[1].Seq)
	}
	if msgs[2].Role != "tool_call" || msgs[2].ToolName != "Bash" {
		t.Fatalf("msgs[2]: role=%q tool_name=%q want tool_call/Bash", msgs[2].Role, msgs[2].ToolName)
	}
	// tool_result must have tool_name resolved from the in-batch tool_call.
	if msgs[3].Role != "tool_result" || msgs[3].ToolName != "Bash" {
		t.Fatalf("msgs[3]: role=%q tool_name=%q want tool_result/Bash", msgs[3].Role, msgs[3].ToolName)
	}

	// raw_history must still be populated (dual-write).
	conv, err := store.GetConversation(ctx, "orcha-msg-claude")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: hello") {
		t.Fatalf("raw_history missing USER: hello: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "ASSISTANT: world") {
		t.Fatalf("raw_history missing ASSISTANT: world: %q", conv.RawHistory)
	}

	// Second drain must not duplicate messages rows.
	captures2, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures 2: %v", err)
	}
	if err := DrainClaudeJSONL(ctx, store, captures2[0]); err != nil {
		t.Fatalf("DrainClaudeJSONL 2: %v", err)
	}
	_, total2, err := store.ListMessages(ctx, "orcha-msg-claude", 0, 100)
	if err != nil {
		t.Fatalf("ListMessages 2: %v", err)
	}
	if total2 != 4 {
		t.Fatalf("after second drain total = %d, want 4 (no duplicates)", total2)
	}
}

func TestReaperDoesNotDeleteClaudeJSONL(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := "/tmp/reap-cwd"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	jsonlPath := filepath.Join(projectDir, "s.jsonl")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	body := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
		`{"type":"assistant","message":{"content":[{"type":"text","text":"final"}]}}`+"\n", cwd, ts)
	if err := os.WriteFile(jsonlPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}

	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-reap-jsonl", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@7", "orcha-reap-jsonl", ClaudeJSONLSentinel(cwd, time.Now().Add(-time.Hour))); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	stopPipeCalls := 0
	if err := OnWindowClosed(ctx, store, "@7", WithStopPipeFunc(func(_ context.Context, _ string) error {
		stopPipeCalls++
		return nil
	})); err != nil {
		t.Fatalf("OnWindowClosed: %v", err)
	}
	if stopPipeCalls != 0 {
		t.Fatalf("StopPipe was called %d times for a JSONL capture; want 0", stopPipeCalls)
	}
	if _, err := os.Stat(jsonlPath); err != nil {
		t.Fatalf("Claude JSONL file was deleted by reaper: %v", err)
	}

	conv, err := store.GetConversation(ctx, "orcha-reap-jsonl")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "ASSISTANT: final") {
		t.Fatalf("final assistant text missing: %q", conv.RawHistory)
	}
}

// TestDiscoverClaudeJSONLFileSkipsClaimedCandidates is the regression test for
// orcha-xqpv: when two director sessions share the same cwd, discovery for the
// second session must not resolve to a file already claimed by the first.
func TestDiscoverClaudeJSONLFileSkipsClaimedCandidates(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	cwd := "/tmp/orcha-collision-test"

	// Project dir shared by both sessions (same cwd → same Claude project dir).
	projectDir := t.TempDir()

	// Timeline: baseline(-3m) < fileY(-2m) < fileX(-1m, newest).
	// Without the claimed-candidate guard the mtime sort would pick file X
	// (the already-claimed session-A file) for capture B — the exact collision
	// described in orcha-xqpv. With the guard, file X is skipped and file Y wins.
	baseline := time.Now()
	baselineB := baseline.Add(-3 * time.Minute)
	mtimeY := baseline.Add(-2 * time.Minute)
	mtimeX := baseline.Add(-1 * time.Minute) // newest → old code would pick this

	// Write file Y first (capture B's legitimate transcript, older mtime).
	// firstTs is set to just after baselineB so it is eligible for capture B.
	fileY := filepath.Join(projectDir, "session-b.jsonl")
	tsY := baselineB.Add(time.Second).UTC().Format(time.RFC3339Nano)
	contentY := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n", cwd, tsY)
	if err := os.WriteFile(fileY, []byte(contentY), 0o644); err != nil {
		t.Fatalf("write fileY: %v", err)
	}
	if err := os.Chtimes(fileY, mtimeY, mtimeY); err != nil {
		t.Fatalf("chtimes fileY: %v", err)
	}

	// Write file X (capture A's transcript, newer mtime).
	// firstTs is also ≥ baselineB so the timestamp filter alone would not exclude it;
	// only the collision guard (claimed by capture A) must skip it for capture B.
	fileX := filepath.Join(projectDir, "session-a.jsonl")
	tsX := baselineB.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	contentX := fmt.Sprintf(`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n", cwd, tsX)
	if err := os.WriteFile(fileX, []byte(contentX), 0o644); err != nil {
		t.Fatalf("write fileX: %v", err)
	}
	if err := os.Chtimes(fileX, mtimeX, mtimeX); err != nil {
		t.Fatalf("chtimes fileX: %v", err)
	}

	// Register capture A → file X in the store.
	if _, err := store.GetOrCreateConversation(ctx, "orcha-coll-a", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation A: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@A", "orcha-coll-a", fileX); err != nil {
		t.Fatalf("RegisterCapture A: %v", err)
	}

	// Register capture B as a sentinel (not yet resolved).
	if _, err := store.GetOrCreateConversation(ctx, "orcha-coll-b", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation B: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@B", "orcha-coll-b", ClaudeJSONLSentinel(cwd, baselineB)); err != nil {
		t.Fatalf("RegisterCapture B: %v", err)
	}

	// discoverClaudeJSONLFile for capture B must skip file X (claimed by A)
	// and return file Y.
	got, ok, err := discoverClaudeJSONLFile(ctx, projectDir, cwd, baselineB, time.Time{}, store, "orcha-coll-b")
	if err != nil {
		t.Fatalf("discoverClaudeJSONLFile: %v", err)
	}
	if !ok {
		t.Fatal("discoverClaudeJSONLFile: ok = false, want true")
	}
	if got != fileY {
		t.Fatalf("got %q, want %q (file X must be skipped as it belongs to capture A)", got, fileY)
	}
}

// TestDiscoverClaudeJSONLFileSelectsByFirstEventTimestamp is the regression
// test for the mis-assignment bug diagnosed in orcha-13i4: when multiple
// Claude directors run concurrently in the same cwd, the old newest-mtime
// selection assigned each director to a sibling's JSONL. The fix selects the
// candidate whose first-event timestamp is the smallest value ≥ baseline.
//
// Setup: two JSONL files in one project dir where file A has firstTs=T1 and
// file B has firstTs=T2 (T2 > T1), but file A's mtime is NEWER than file B's
// mtime (inverse order). The old code would pick file A for both captures;
// the new code picks file A for dirA (baseline T1-1ms) and file B for dirB
// (baseline T2-1ms) because T1 < T2-1ms and is excluded.
func TestDiscoverClaudeJSONLFileSelectsByFirstEventTimestamp(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)

	ctx := context.Background()
	cwd := "/tmp/orcha-ts-select-test"
	projectDir := ClaudeProjectDir(home, cwd)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// T1 < T2 (1 minute apart, well beyond any tie-break threshold).
	// Both are in the past so mtime pre-filters pass when baselines are set just before them.
	T1 := time.Now().Add(-5 * time.Minute).Truncate(time.Millisecond)
	T2 := T1.Add(time.Minute)

	// mtime for file A is newer than file B's mtime (inverted relative to firstTs).
	// This is the scenario that broke the old mtime-based selection.
	mtimeA := time.Now().Add(-30 * time.Second) // newer mtime
	mtimeB := time.Now().Add(-90 * time.Second) // older mtime

	// File A: firstTs=T1, content says cwd matches.
	fileA := filepath.Join(projectDir, "aaaaaaaa-0000-0000-0000-000000000001.jsonl")
	contentA := fmt.Sprintf(
		`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
			`{"type":"user","message":{"role":"user","content":"session A"}}`+"\n",
		cwd, T1.UTC().Format(time.RFC3339Nano),
	)
	if err := os.WriteFile(fileA, []byte(contentA), 0o644); err != nil {
		t.Fatalf("write fileA: %v", err)
	}
	if err := os.Chtimes(fileA, mtimeA, mtimeA); err != nil {
		t.Fatalf("chtimes fileA: %v", err)
	}

	// File B: firstTs=T2, older mtime so old code would not prefer it for dirB.
	fileB := filepath.Join(projectDir, "bbbbbbbb-0000-0000-0000-000000000002.jsonl")
	contentB := fmt.Sprintf(
		`{"type":"attachment","cwd":%q,"timestamp":%q}`+"\n"+
			`{"type":"user","message":{"role":"user","content":"session B"}}`+"\n",
		cwd, T2.UTC().Format(time.RFC3339Nano),
	)
	if err := os.WriteFile(fileB, []byte(contentB), 0o644); err != nil {
		t.Fatalf("write fileB: %v", err)
	}
	if err := os.Chtimes(fileB, mtimeB, mtimeB); err != nil {
		t.Fatalf("chtimes fileB: %v", err)
	}

	baselineA := T1.Add(-time.Millisecond)
	baselineB := T2.Add(-time.Millisecond)

	// dirA: baseline just before T1 — both files pass baseline filter but T1 < T2, so file A wins.
	if _, err := store.GetOrCreateConversation(ctx, "orcha-ts-a", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation A: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@tsA", "orcha-ts-a", ClaudeJSONLSentinel(cwd, baselineA)); err != nil {
		t.Fatalf("RegisterCapture A: %v", err)
	}

	// dirB: baseline just before T2 — file A's firstTs=T1 < T2-1ms, so only file B is eligible.
	if _, err := store.GetOrCreateConversation(ctx, "orcha-ts-b", "title", "desc"); err != nil {
		t.Fatalf("GetOrCreateConversation B: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@tsB", "orcha-ts-b", ClaudeJSONLSentinel(cwd, baselineB)); err != nil {
		t.Fatalf("RegisterCapture B: %v", err)
	}

	// Drain dirA first.
	capturesA, err := store.ListCaptures(ctx)
	if err != nil {
		t.Fatalf("ListCaptures: %v", err)
	}
	var capA, capB Capture
	for _, c := range capturesA {
		if c.CardID == "orcha-ts-a" {
			capA = c
		} else if c.CardID == "orcha-ts-b" {
			capB = c
		}
	}

	// Drain dirA — must claim file A.
	if err := DrainClaudeJSONL(ctx, store, capA); err != nil {
		t.Fatalf("DrainClaudeJSONL A: %v", err)
	}
	resolvedA, err := store.GetCapture(ctx, "@tsA")
	if err != nil {
		t.Fatalf("GetCapture A: %v", err)
	}
	if resolvedA.LogfilePath != fileA {
		t.Fatalf("dirA resolved to %q, want %q (file A has firstTs=T1, the smallest ≥ baselineA)", resolvedA.LogfilePath, fileA)
	}

	// Drain dirB — file A is now claimed by dirA; must resolve to file B.
	if err := DrainClaudeJSONL(ctx, store, capB); err != nil {
		t.Fatalf("DrainClaudeJSONL B: %v", err)
	}
	resolvedB, err := store.GetCapture(ctx, "@tsB")
	if err != nil {
		t.Fatalf("GetCapture B: %v", err)
	}
	if resolvedB.LogfilePath != fileB {
		t.Fatalf("dirB resolved to %q, want %q (file B has firstTs=T2 ≥ baselineB; file A excluded by firstTs < baselineB)", resolvedB.LogfilePath, fileB)
	}
}

// TestClaudeProjectDirResolvesSymlinks verifies that ClaudeProjectDir uses the
// real path (after symlink resolution) when computing the project slug, so that
// the result matches what Claude Code produces on systems like macOS where /var
// and /tmp are symlinks to /private/var and /private/tmp.
func TestClaudeJSONLKnownPath(t *testing.T) {
	home := "/home/orcha"
	cwd := "/does/not/exist/on/disk"
	sessionID := "11111111-2222-3333-4444-555555555555"

	got := ClaudeJSONLKnownPath(home, cwd, sessionID)
	want := filepath.Join(ClaudeProjectDir(home, cwd), sessionID+".jsonl")
	if got != want {
		t.Errorf("ClaudeJSONLKnownPath = %q, want %q", got, want)
	}
	if !strings.HasSuffix(got, sessionID+".jsonl") {
		t.Errorf("ClaudeJSONLKnownPath = %q, want suffix %s.jsonl", got, sessionID)
	}
}

func TestClaudeProjectDirResolvesSymlinks(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	// (a) cwd under an explicit symlink: result must use the resolved real path
	// (not the symlink path slug). We create link -> realDir and confirm
	// ClaudeProjectDir(home, link) == ClaudeProjectDir(home, EvalSymlinks(link)).
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("cannot create symlink (likely unsupported): %v", err)
	}

	resolvedLink, err := filepath.EvalSymlinks(linkDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(linkDir): %v", err)
	}
	got := ClaudeProjectDir(home, linkDir)
	want := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(resolvedLink))
	if got != want {
		t.Errorf("symlinked cwd: got %q, want %q (slug of resolved real path)", got, want)
	}
	// Negative: the result must not use the unresolved link path as the slug.
	wrongSlug := sanitizeCwdForClaude(linkDir)
	if got == filepath.Join(home, ".claude", "projects", wrongSlug) {
		t.Errorf("symlinked cwd: result incorrectly uses symlink path slug: %q", got)
	}

	// (b) Any existing cwd: ClaudeProjectDir resolves consistently, so calling
	// it with a cwd and calling it with EvalSymlinks(cwd) must produce the same
	// result. This holds for both symlinked roots (macOS /var -> /private/var)
	// and truly non-symlinked paths.
	plain := realDir
	resolvedPlain, err := filepath.EvalSymlinks(plain)
	if err != nil {
		t.Fatalf("EvalSymlinks(plain): %v", err)
	}
	gotPlain := ClaudeProjectDir(home, plain)
	wantPlain := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(resolvedPlain))
	if gotPlain != wantPlain {
		t.Errorf("existing cwd: got %q, want %q (resolved slug)", gotPlain, wantPlain)
	}

	// (c) Non-existent cwd: must not error; falls back to the raw cwd slug.
	nonexistent := "/this/path/does/not/exist/on/any/real/system/abc123"
	gotNX := ClaudeProjectDir(home, nonexistent)
	wantNX := filepath.Join(home, ".claude", "projects", sanitizeCwdForClaude(nonexistent))
	if gotNX != wantNX {
		t.Errorf("non-existent cwd: got %q, want %q (fallback to raw cwd)", gotNX, wantNX)
	}
}
