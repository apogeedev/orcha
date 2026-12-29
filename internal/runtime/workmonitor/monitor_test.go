package workmonitor

import (
	"context"
	"testing"
	"time"
)

// fakeTmux is a TmuxClient stub keyed by window name.
type fakeTmux struct {
	panes map[string]string
}

func (f *fakeTmux) CapturePane(_ context.Context, _, window string, _ int) (string, error) {
	return f.panes[window], nil
}

// fakeWorkerSource returns a fixed set of WorkerWindows.
type fakeWorkerSource struct {
	windows []WorkerWindow
}

func (f *fakeWorkerSource) Windows(_ context.Context) []WorkerWindow {
	return f.windows
}

func newTestMonitor(tc TmuxClient, workers WorkerSource) *Monitor {
	return &Monitor{
		tmux:        tc,
		tmuxSession: "test-session",
		dirStore:    nil,
		workers:     workers,
		panelines:   50,
		now:         time.Now,
		states:      make(map[string]*winState),
	}
}

// TestMonitor_NeverChangedPaneIsIdle covers AC #2: a never-changed pane is
// always reported as idle, regardless of how many ticks have elapsed.
func TestMonitor_NeverChangedPaneIsIdle(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "static content"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}
	m := newTestMonitor(ft, ws)

	ctx := context.Background()
	m.tick(ctx)
	m.tick(ctx)
	m.tick(ctx)

	if m.Status("win1").Working {
		t.Errorf("expected Working=false for static pane, got true")
	}
}

// TestMonitor_ChangingPaneIsWorking covers AC #1/#3: a pane change flips
// the window to Working=true with label "Working".
func TestMonitor_ChangingPaneIsWorking(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "content v1"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}
	m := newTestMonitor(ft, ws)

	ctx := context.Background()
	m.tick(ctx)
	ft.panes["win1"] = "content v2"
	m.tick(ctx)

	got := m.Status("win1")
	if !got.Working {
		t.Errorf("expected Working=true after pane change, got false")
	}
	if got.Label != "Working" {
		t.Errorf("expected Label=%q, got %q", "Working", got.Label)
	}
}

// TestMonitor_WorkingContinuesThroughGapShorterThan4s covers AC #3:
// momentary gaps where the pane is unchanged for <4 s stay Working=true.
func TestMonitor_WorkingContinuesThroughGapShorterThan4s(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "v1"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}

	fakeNow := time.Now()
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	ft.panes["win1"] = "v2"
	fakeNow = fakeNow.Add(1 * time.Second)
	m.tick(ctx) // change observed; burst starts

	// Pane stops changing for 2 s — within the 4 s threshold.
	fakeNow = fakeNow.Add(2 * time.Second)
	m.tick(ctx)

	if !m.Status("win1").Working {
		t.Errorf("expected Working=true during gap <4 s, got false")
	}
}

// TestMonitor_IdleAfter4sWithNoChange covers AC #4: after 4 s without a pane
// change the window is reported as idle.
func TestMonitor_IdleAfter4sWithNoChange(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "v1"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}

	fakeNow := time.Now()
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	ft.panes["win1"] = "v2"
	fakeNow = fakeNow.Add(1 * time.Second)
	m.tick(ctx) // burst starts

	// Advance 5 s without further changes.
	fakeNow = fakeNow.Add(5 * time.Second)
	m.tick(ctx)

	if m.Status("win1").Working {
		t.Errorf("expected Working=false after 5 s idle, got true")
	}
}

// TestMonitor_ElapsedSecondsFromBurstStart covers AC #5: ElapsedSeconds counts
// from when the current burst began, not from session start.
func TestMonitor_ElapsedSecondsFromBurstStart(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "v1"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}

	base := time.Now()
	fakeNow := base
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	// Burst starts at base+1.
	ft.panes["win1"] = "v2"
	fakeNow = base.Add(1 * time.Second)
	m.tick(ctx)

	// Query at base+3: elapsed should be ~2 s.
	fakeNow = base.Add(3 * time.Second)
	got := m.Status("win1")
	if !got.Working {
		t.Fatalf("expected Working=true")
	}
	if got.ElapsedSeconds < 1 || got.ElapsedSeconds > 3 {
		t.Errorf("ElapsedSeconds = %d, want ~2", got.ElapsedSeconds)
	}
}

// TestMonitor_ElapsedResetsOnNewBurst covers AC #5: ElapsedSeconds resets
// toward 0 on each idle→working transition.
func TestMonitor_ElapsedResetsOnNewBurst(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "v1"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}

	base := time.Now()
	fakeNow := base
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	// First burst at base+1.
	ft.panes["win1"] = "v2"
	fakeNow = base.Add(1 * time.Second)
	m.tick(ctx)

	// Let the pane go idle for 5 s.
	fakeNow = base.Add(6 * time.Second)
	m.tick(ctx)

	if m.Status("win1").Working {
		t.Fatal("expected idle after 5 s without change")
	}

	// Second burst at base+7.
	ft.panes["win1"] = "v3"
	fakeNow = base.Add(7 * time.Second)
	m.tick(ctx)

	// Query at base+8: elapsed should be ~1 s, not ~7 s.
	fakeNow = base.Add(8 * time.Second)
	got := m.Status("win1")
	if !got.Working {
		t.Fatal("expected Working=true on second burst")
	}
	if got.ElapsedSeconds > 3 {
		t.Errorf("ElapsedSeconds = %d after burst reset, want ≤3 (burst not reset)", got.ElapsedSeconds)
	}
}

// TestMonitor_PendingPromptForcesIdleImmediately covers AC #6: when a
// pending prompt is detected the window is idle without waiting 4 s.
func TestMonitor_PendingPromptForcesIdleImmediately(t *testing.T) {
	// A pane that tuipending.DetectClaude will classify as having a pending prompt.
	pendingPane := "some content\n❯ 1. Yes\n  2. No\n"

	ft := &fakeTmux{panes: map[string]string{"win1": "working content"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}

	fakeNow := time.Now()
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	// Change the pane so the window becomes Working.
	ft.panes["win1"] = "working content v2"
	fakeNow = fakeNow.Add(1 * time.Second)
	m.tick(ctx)

	if !m.Status("win1").Working {
		t.Fatal("expected Working=true before pending prompt")
	}

	// Pending prompt appears (different content → checksum changes, but pendingForced wins).
	ft.panes["win1"] = pendingPane
	fakeNow = fakeNow.Add(500 * time.Millisecond)
	m.tick(ctx)

	if m.Status("win1").Working {
		t.Errorf("expected Working=false immediately when pending prompt detected")
	}
}

// TestMonitor_CodexFamilyDetectsPending covers the explicit Codex dispatch
// branch: a codex-family window's pane is checked with DetectCodex, forcing
// idle when a codex approval dialog is present.
func TestMonitor_CodexFamilyDetectsPending(t *testing.T) {
	for name, pendingPane := range map[string]string{
		"approval": "$ rm -rf /tmp/x\n› 1. Yes\n  2. No\n",
		"question": "  Question 1/1 (1 unanswered)\n  Which?\n\n  › 1. A\n    2. B\n\n  enter to submit answer | esc to interrupt\n",
	} {
		t.Run(name, func(t *testing.T) { testCodexPendingForcesIdle(t, pendingPane) })
	}
}

func testCodexPendingForcesIdle(t *testing.T, pendingPane string) {

	ft := &fakeTmux{panes: map[string]string{"win1": "working content"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "codex"}}}

	fakeNow := time.Now()
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	ft.panes["win1"] = "working content v2"
	fakeNow = fakeNow.Add(1 * time.Second)
	m.tick(ctx)

	if !m.Status("win1").Working {
		t.Fatal("expected Working=true before pending dialog")
	}

	ft.panes["win1"] = pendingPane
	fakeNow = fakeNow.Add(500 * time.Millisecond)
	m.tick(ctx)

	if m.Status("win1").Working {
		t.Errorf("expected Working=false immediately when codex pending dialog detected")
	}
}

// TestMonitor_OpencodeFamilyDetectsPending covers the explicit OpenCode
// dispatch branch (previously missing entirely, so OpenCode permission
// dialogs were never forced idle): DetectOpencode must be invoked for
// opencode-family windows, including custom agent names like "opencode-glm".
func TestMonitor_OpencodeFamilyDetectsPending(t *testing.T) {
	// The monitor takes plain captures.
	pendingPane := "  ┃\n  ┃  △ Permission required\n  ┃\n  ┃  $ git status\n  ┃\n" +
		"  ┃   Allow once   Always allow   Reject  ctrl+f fullscreen  ⇆ select  enter con\n  ┃\n"

	ft := &fakeTmux{panes: map[string]string{"win1": "working content"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "opencode-glm"}}}

	fakeNow := time.Now()
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	ft.panes["win1"] = "working content v2"
	fakeNow = fakeNow.Add(1 * time.Second)
	m.tick(ctx)

	if !m.Status("win1").Working {
		t.Fatal("expected Working=true before pending dialog")
	}

	ft.panes["win1"] = pendingPane
	fakeNow = fakeNow.Add(500 * time.Millisecond)
	m.tick(ctx)

	if m.Status("win1").Working {
		t.Errorf("expected Working=false immediately when opencode permission dialog detected")
	}
}

// TestMonitor_UnknownFamilyNoClaudeFallback covers the case where a window
// has an empty or unparseable AgentName (missing card, missing runtime
// label, or a stale pre-CardID window): the monitor must not fall back to
// Claude-detection, since Claude-shaped pending text in a Codex/OpenCode pane
// would wrongly force idle. Checksum-based working/idle tracking still works.
func TestMonitor_UnknownFamilyNoClaudeFallback(t *testing.T) {
	// Content DetectClaude would treat as a pending prompt if (wrongly) applied.
	claudeShapedPending := "some content\n❯ 1. Yes\n  2. No\n"

	ft := &fakeTmux{panes: map[string]string{"win1": "working content"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: ""}}}

	fakeNow := time.Now()
	m := newTestMonitor(ft, ws)
	m.now = func() time.Time { return fakeNow }

	ctx := context.Background()
	m.tick(ctx)

	ft.panes["win1"] = claudeShapedPending
	fakeNow = fakeNow.Add(1 * time.Second)
	m.tick(ctx)

	if !m.Status("win1").Working {
		t.Errorf("expected Working=true: unknown family must not trigger Claude-detection fallback")
	}
}

// TestMonitor_PrunesStaleWindowState covers AC #7: when a window leaves the
// watch set its per-window state is removed.
func TestMonitor_PrunesStaleWindowState(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "v1", "win2": "v1"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{
		{Window: "win1", AgentName: "claude"},
		{Window: "win2", AgentName: "claude"},
	}}
	m := newTestMonitor(ft, ws)

	ctx := context.Background()
	m.tick(ctx)

	// win2 leaves the watch set.
	ws.windows = []WorkerWindow{{Window: "win1", AgentName: "claude"}}
	m.tick(ctx)

	m.mu.RLock()
	_, win2exists := m.states["win2"]
	m.mu.RUnlock()

	if win2exists {
		t.Errorf("expected win2 state pruned after leaving watch set")
	}
}

// TestMonitor_UnknownWindowIsIdle covers the boundary: Status for a window
// that was never in the watch set returns Working=false.
func TestMonitor_UnknownWindowIsIdle(t *testing.T) {
	m := newTestMonitor(&fakeTmux{panes: map[string]string{}}, &fakeWorkerSource{})
	if m.Status("nonexistent").Working {
		t.Errorf("expected idle for unknown window")
	}
}

// TestMonitor_FirstObservationIsAlwaysIdle covers AC #2: on first observation
// (neverChanged=true) Status returns idle even though the window is watched.
func TestMonitor_FirstObservationIsAlwaysIdle(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "some content"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}
	m := newTestMonitor(ft, ws)

	m.tick(context.Background())

	if m.Status("win1").Working {
		t.Errorf("expected idle on first observation before any change")
	}
}

// TestMonitor_ConcurrentTickAndStatus verifies no data races when Status is
// called concurrently with tick. Run with -race to validate.
func TestMonitor_ConcurrentTickAndStatus(t *testing.T) {
	ft := &fakeTmux{panes: map[string]string{"win1": "v1"}}
	ws := &fakeWorkerSource{windows: []WorkerWindow{{Window: "win1", AgentName: "claude"}}}
	m := newTestMonitor(ft, ws)

	ctx := context.Background()
	done := make(chan struct{})

	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			if i%3 == 0 {
				ft.panes["win1"] = string(rune('a' + i))
			}
			m.tick(ctx)
		}
	}()

	for {
		select {
		case <-done:
			return
		default:
			_ = m.Status("win1")
		}
	}
}
