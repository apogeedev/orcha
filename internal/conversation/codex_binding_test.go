package conversation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests here mutate the package-level codexSessionsRootOverride through
// withSessionsRoot, so none of them run in parallel.

const bindingCwd = "/work/project"

type codexBindingFixture struct {
	t     *testing.T
	store *Store
	day   string
	start time.Time
}

func newCodexBindingFixture(t *testing.T) *codexBindingFixture {
	t.Helper()
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sessions := filepath.Join(root, "sessions")
	withSessionsRoot(t, sessions)
	return &codexBindingFixture{t: t, store: store, day: todayRolloutDir(t, sessions), start: time.Now().Add(-time.Minute)}
}

// rollout writes a rollout created the given number of seconds after the
// fixture's start, followed by lines.
func (f *codexBindingFixture) rollout(name string, createdAfter int, lines ...string) string {
	f.t.Helper()
	path := filepath.Join(f.day, "rollout-"+name+".jsonl")
	created := f.start.Add(time.Duration(createdAfter) * time.Second).UTC().Format(time.RFC3339Nano)
	meta := fmt.Sprintf(`{"type":"session_meta","payload":{"cwd":%s,"timestamp":%q}}`, jsonString(bindingCwd), created)
	content := strings.Join(append([]string{meta}, lines...), "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *codexBindingFixture) modified(path string, after int) {
	f.t.Helper()
	at := f.start.Add(time.Duration(after) * time.Second)
	if err := os.Chtimes(path, at, at); err != nil {
		f.t.Fatal(err)
	}
}

func (f *codexBindingFixture) register(window, path string) {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.store.GetOrCreateConversation(ctx, "card-"+window, "", ""); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.RegisterCapture(ctx, window, "card-"+window, path); err != nil {
		f.t.Fatal(err)
	}
}

func (f *codexBindingFixture) marked(id string) string {
	return CodexJSONLMarkedSentinel(id, bindingCwd, f.start)
}

// drain runs one ingest pass over window and returns its capture row.
func (f *codexBindingFixture) drain(window string) Capture {
	f.t.Helper()
	ctx := context.Background()
	capture, err := f.store.GetCapture(ctx, window)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := DrainOne(ctx, f.store, capture); err != nil {
		f.t.Fatal(err)
	}
	if capture, err = f.store.GetCapture(ctx, window); err != nil {
		f.t.Fatal(err)
	}
	return capture
}

func (f *codexBindingFixture) wantPath(window, want string) {
	f.t.Helper()
	if got := f.drain(window).LogfilePath; got != want {
		f.t.Errorf("%s: logfile_path = %q, want %q", window, got, want)
	}
}

// wantUnresolved drains window and checks its row and messages are untouched.
func (f *codexBindingFixture) wantUnresolved(window, sentinel string) {
	f.t.Helper()
	capture := f.drain(window)
	if capture.LogfilePath != sentinel || capture.ByteOffset != 0 {
		f.t.Errorf("%s: capture = %q at %d, want the unchanged sentinel", window, capture.LogfilePath, capture.ByteOffset)
	}
	msgs, _, err := f.store.ListMessages(context.Background(), "card-"+window, 0, 10)
	if err != nil || len(msgs) != 0 {
		f.t.Errorf("%s: ingested %d messages (err %v), want none", window, len(msgs), err)
	}
}

func codexMessage(role, text string) string {
	kind := "input_text"
	if role == "assistant" {
		kind = "output_text"
	}
	return fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":%q,"content":[{"type":%q,"text":%s}]}}`, role, kind, jsonString(text))
}

func markedPrompt(prompt, id string) string {
	return codexMessage("user", prompt+"\n\n"+CodexSessionMarker(id)+"\n")
}

func TestCodexSentinelFormats(t *testing.T) {
	baseline := time.Unix(0, 1700000000123456789)
	const cwd = `/work/a:b "c"`
	marked := CodexJSONLMarkedSentinel("d-aaaa", cwd, baseline)
	for _, s := range []string{CodexJSONLSentinel(cwd, baseline), marked} {
		gotCwd, gotBaseline, ok := ParseCodexJSONLSentinel(s)
		if !ok || gotCwd != cwd || !gotBaseline.Equal(baseline) {
			t.Errorf("parse %q = %q, %v, %v", s, gotCwd, gotBaseline, ok)
		}
		if !IsCodexJSONLSentinel(s) || !isUnresolvedCaptureSentinel(s) || IsCodexJSONLPath(s) {
			t.Errorf("%q must be recognised as an unresolved sentinel only", s)
		}
	}
	if meta, _ := parseCodexCaptureMeta(marked); meta.MarkerID != "d-aaaa" {
		t.Errorf("marker ID = %q", meta.MarkerID)
	}
	// A v2 sentinel that lost its marker must not match by cwd.
	if _, _, ok := ParseCodexJSONLSentinel(`codex-rollout-v2:{"cwd":"/work","baselineNs":1}`); ok {
		t.Error("v2 sentinel without a marker ID must not parse")
	}
}

func TestMarkedCodexCaptureMatchesOnlyItsKickoff(t *testing.T) {
	marker := CodexSessionMarker("d-aaaa")
	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"kickoff after an earlier user message", []string{codexMessage("user", "# AGENTS.md instructions"), markedPrompt("go", "d-aaaa")}, true},
		{"very long line before the kickoff", []string{codexMessage("developer", strings.Repeat("x", 5<<20)), markedPrompt("go", "d-aaaa")}, true},
		{"no kickoff yet", nil, false},
		{"unmarked kickoff", []string{codexMessage("user", "go")}, false},
		{"another session's kickoff", []string{markedPrompt("go", "d-bbbb")}, false},
		{"another session quoting the marker", []string{markedPrompt("see "+marker, "d-bbbb")}, false},
		{"marker in a developer message", []string{codexMessage("developer", marker)}, false},
		{"marker after the first assistant message", []string{markedPrompt("go", "d-bbbb"), codexMessage("assistant", "ok"), codexMessage("user", marker)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexBindingFixture(t)
			path := f.rollout("one", 1, tc.lines...)
			f.register("@1", f.marked("d-aaaa"))
			if tc.want {
				f.wantPath("@1", path)
			} else {
				f.wantUnresolved("@1", f.marked("d-aaaa"))
			}
		})
	}
}

func TestMarkedCodexCapturePrefersEarliestCreatedRollout(t *testing.T) {
	f := newCodexBindingFixture(t)
	parent := f.rollout("parent", 1, markedPrompt("go", "d-aaaa"))
	fork := f.rollout("fork", 2, markedPrompt("go", "d-aaaa"))
	f.modified(fork, 10)
	f.modified(parent, 20)
	f.register("@1", f.marked("d-aaaa"))
	f.wantPath("@1", parent)
}

func TestMarkedCodexCaptureWaitsWhileRolloutIsHeld(t *testing.T) {
	f := newCodexBindingFixture(t)
	path := f.rollout("one", 1, markedPrompt("go", "d-aaaa"))
	f.register("@holder", path)
	f.register("@1", f.marked("d-aaaa"))
	f.wantUnresolved("@1", f.marked("d-aaaa"))
	if err := f.store.DeleteCapture(context.Background(), "@holder"); err != nil {
		t.Fatal(err)
	}
	f.wantPath("@1", path)
}

// TestUnmarkedCodexCaptureSkipsHeldRollouts uses a literal pre-upgrade sentinel.
func TestUnmarkedCodexCaptureSkipsHeldRollouts(t *testing.T) {
	f := newCodexBindingFixture(t)
	legacy := fmt.Sprintf("codex-rollout:%d:%s", f.start.UnixNano(), bindingCwd)
	first := f.rollout("first", 1, codexMessage("user", "go"))
	f.modified(first, 10)
	f.register("@1", legacy)
	f.register("@2", legacy)
	f.wantPath("@1", first)
	f.wantUnresolved("@2", legacy)

	second := f.rollout("second", 2, codexMessage("user", "go"))
	third := f.rollout("third", 3, codexMessage("user", "go"))
	f.modified(third, 20)
	f.modified(second, 30)
	f.wantPath("@2", third)
}

// TestUnmarkedCodexCaptureLeavesMarkedRollouts drains the unmarked capture
// first at every stage of the marked session's rollout.
func TestUnmarkedCodexCaptureLeavesMarkedRollouts(t *testing.T) {
	f := newCodexBindingFixture(t)
	legacy := CodexJSONLSentinel(bindingCwd, f.start)
	f.register("@legacy", legacy)
	f.register("@director", f.marked("d-aaaa"))

	f.rollout("director", 1)
	f.wantUnresolved("@legacy", legacy)
	f.wantUnresolved("@director", f.marked("d-aaaa"))

	f.rollout("director", 1, codexMessage("user", "# AGENTS.md instructions"))
	f.wantUnresolved("@legacy", legacy)

	director := f.rollout("director", 1, codexMessage("user", "# AGENTS.md instructions"), markedPrompt("go", "d-aaaa"), codexMessage("assistant", "director reply"))
	f.modified(director, 10)
	f.wantUnresolved("@legacy", legacy)

	own := f.rollout("legacy", 2, codexMessage("user", "go"), codexMessage("assistant", "legacy reply"))
	f.modified(own, 20)
	f.wantPath("@legacy", own)
	f.wantPath("@director", director)
	for window, want := range map[string]string{"@legacy": "legacy reply", "@director": "director reply"} {
		conv, err := f.store.GetConversation(context.Background(), "card-"+window)
		if err != nil || strings.Count(conv.RawHistory, "ASSISTANT:") != 1 || !strings.Contains(conv.RawHistory, want) {
			t.Errorf("%s: history = %q (err %v), want only %q", window, conv.RawHistory, err, want)
		}
	}
}

// TestUnmarkedCodexCaptureWaitsOnlyForPossibleOwner covers rollouts with no
// marker and no assistant message while a marked capture is pending.
func TestUnmarkedCodexCaptureWaitsOnlyForPossibleOwner(t *testing.T) {
	for _, tc := range []struct {
		name            string
		pendingCwd      string
		pendingBaseline int
		line            string
		resolves        bool
	}{
		{"could be the pending session's", bindingCwd, 0, "", false},
		{"pending in another directory", "/work/other", 0, "", true},
		{"last written before the pending launch", bindingCwd, 30, "", true},
		{"model already responding", bindingCwd, 0, `{"type":"response_item","payload":{"type":"function_call","name":"exec_command"}}`, true},
		{"turn failed", bindingCwd, 0, `{"type":"event_msg","payload":{"type":"task_complete","error":{"message":"limit"}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexBindingFixture(t)
			legacy := CodexJSONLSentinel(bindingCwd, f.start)
			f.register("@legacy", legacy)
			f.register("@director", CodexJSONLMarkedSentinel("d-aaaa", tc.pendingCwd, f.start.Add(time.Duration(tc.pendingBaseline)*time.Second)))
			path := f.rollout("one", 1, codexMessage("user", "go"), tc.line)
			f.modified(path, 10)
			if tc.resolves {
				f.wantPath("@legacy", path)
			} else {
				f.wantUnresolved("@legacy", legacy)
			}
		})
	}
}

// TestMarkedCodexCaptureResolvesAfterDowntime covers a first ingest days after
// launch. Codex names day directories by local date, which can differ from the
// UTC launch date by one day either way.
func TestMarkedCodexCaptureResolvesAfterDowntime(t *testing.T) {
	for _, dayOffset := range []int{-1, 0, 1} {
		t.Run(fmt.Sprintf("directory day %+d", dayOffset), func(t *testing.T) {
			f := newCodexBindingFixture(t)
			f.start = time.Now().AddDate(0, 0, -5)
			f.day = filepath.Join(codexSessionsRootOverride, f.start.UTC().AddDate(0, 0, dayOffset).Format("2006/01/02"))
			if err := os.MkdirAll(f.day, 0o755); err != nil {
				t.Fatal(err)
			}
			other := f.rollout("other", 1, markedPrompt("go", "d-bbbb"))
			f.modified(other, 5)
			f.register("@1", f.marked("d-aaaa"))
			f.wantUnresolved("@1", f.marked("d-aaaa"))
			own := f.rollout("own", 2, markedPrompt("go", "d-aaaa"), codexMessage("assistant", "ok"))
			f.modified(own, 10)

			// Restart: only the persisted sentinel survives.
			root := filepath.Dir(codexSessionsRootOverride)
			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			f.store = store
			f.wantPath("@1", own)
		})
	}
}

func TestClaimCodexRolloutConcurrent(t *testing.T) {
	f := newCodexBindingFixture(t)
	const n = 8
	for i := range n {
		f.register(fmt.Sprintf("@%d", i), f.marked("d-aaaa"))
	}
	const path = "/sessions/rollout-one.jsonl"
	claimed := make([]bool, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			var err error
			if claimed[i], err = f.store.ClaimCodexRollout(context.Background(), fmt.Sprintf("@%d", i), path); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	winners := 0
	for i, ok := range claimed {
		want := f.marked("d-aaaa")
		if ok {
			winners++
			want = path
		}
		if c, err := f.store.GetCapture(context.Background(), fmt.Sprintf("@%d", i)); err != nil || c.LogfilePath != want {
			t.Errorf("@%d: path = %q (err %v), want %q", i, c.LogfilePath, err, want)
		}
	}
	if winners != 1 {
		t.Errorf("%d captures claimed the rollout, want 1", winners)
	}
	if _, err := f.store.ClaimCodexRollout(context.Background(), "@gone", path); err == nil {
		t.Error("claim for a missing capture must fail")
	}
}
