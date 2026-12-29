package dispatch

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"
	"time"

	"orcha/internal/agentruntime"
)

func TestWatchdogSparesWorkerAwaitingInput(t *testing.T) {
	auq, err := os.ReadFile("../tuipending/testdata/askuserquestion_v2.1.220_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(c *Config) { c.StuckThreshold = 10 * time.Minute })
	impl := h.newImpl("waits on a question")
	h.pass()
	setPane := func(pane string) {
		h.tmux.mu.Lock()
		defer h.tmux.mu.Unlock()
		h.tmux.panes["@1"] = pane
	}
	killed := func() int {
		h.tmux.mu.Lock()
		defer h.tmux.mu.Unlock()
		return len(h.tmux.killed)
	}
	watchdogNotes := func() int {
		notes, err := h.store.Notes(h.ctx, impl.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, note := range notes {
			if strings.Contains(note.Body, "orcha-watchdog") {
				n++
			}
		}
		return n
	}
	before := h.card(impl.ID)

	setPane(string(auq))
	for range 4 {
		h.pass()
		h.advance(9 * time.Minute)
	}
	h.pass()
	if killed() != 0 || watchdogNotes() != 0 {
		t.Fatalf("pending dialog: killed = %d, notes = %d, want none", killed(), watchdogNotes())
	}
	after := h.card(impl.ID)
	if after.Status != before.Status || strings.Join(after.Labels, ",") != strings.Join(before.Labels, ",") {
		t.Fatalf("card changed: %s %v -> %s %v", before.Status, before.Labels, after.Status, after.Labels)
	}

	// Dialog gone: the idle clock starts fresh.
	setPane("idle\n")
	h.pass()
	h.advance(9 * time.Minute)
	h.pass()
	if killed() != 0 {
		t.Fatal("recycled before StuckThreshold after the dialog cleared")
	}
	h.advance(2 * time.Minute)
	h.pass()
	if killed() != 1 || watchdogNotes() != 1 {
		t.Fatalf("idle pane: killed = %d, notes = %d, want 1 each", killed(), watchdogNotes())
	}
}

// inputWatch is a supervised worker driven directly through superviseWorker.
func inputWatch(t *testing.T, h *harness, runtimeLabel string) (*worker, func()) {
	t.Helper()
	c := h.newImpl("waits on a question", "role:programmer", "agent:"+runtimeLabel)
	w := &worker{
		cardID: c.ID,
		window: h.tmux.addWindow("[programmer] " + c.ID),
		agent:  h.d.agentForRuntime(runtimeLabel),
		kind:   workerImplementer,
	}
	h.d.trackWorker(w)
	return w, func() { h.d.superviseWorker(h.ctx, *c, w) }
}

func askUserQuestionPane(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../tuipending/testdata/askuserquestion_v2.1.220_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Live input takes precedence over a structured Claude quota limit. Once
// the prompt clears, the worker waits for quota and keeps its window.
func TestPendingInputOutranksScrollbackRateLimit(t *testing.T) {
	f := newClaudeLimitFixture(t)
	h, w := f.h, f.w
	auq := askUserQuestionPane(t)
	f.appendRows(claudeLimitRow(t, "You've hit your limit"))
	h.tmux.panes[w.window] = "You've hit your limit\n" + auq
	h.tmux.visible[w.window] = auq

	f.supervise()
	if len(h.tmux.killed) != 0 || h.d.backoffActive(agentruntime.Claude) {
		t.Fatalf("pending dialog: killed = %v, backoff = %v", h.tmux.killed, h.d.backoffActive(agentruntime.Claude))
	}

	h.tmux.visible[w.window] = "idle\n"
	f.supervise()
	if len(h.tmux.killed) != 0 || h.d.getWorker(w.cardID) != w || !h.d.backoffActive(agentruntime.Claude) {
		t.Fatalf("cleared dialog: killed = %v, worker kept = %v, backoff = %v", h.tmux.killed, h.d.getWorker(w.cardID) == w, h.d.backoffActive(agentruntime.Claude))
	}
}

func TestWatchdogDefersOnCaptureFailure(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.StuckThreshold = 10 * time.Minute })
	w, supervise := inputWatch(t, h, "claude")
	h.tmux.panes[w.window] = "unchanged\n"
	h.tmux.visible[w.window] = askUserQuestionPane(t)
	supervise()

	h.advance(11 * time.Minute)
	h.tmux.capErrs[w.window] = errors.New("transient capture failure")
	supervise()
	if len(h.tmux.killed) != 0 || strings.Contains(h.lastNote(w.cardID), "orcha-watchdog") {
		t.Fatalf("failed capture: killed = %v, note = %q", h.tmux.killed, h.lastNote(w.cardID))
	}

	delete(h.tmux.capErrs, w.window)
	h.tmux.visible[w.window] = "idle\n"
	supervise()
	h.advance(9 * time.Minute)
	supervise()
	if len(h.tmux.killed) != 0 {
		t.Fatal("recycled before StuckThreshold after the dialog cleared")
	}
	h.advance(2 * time.Minute)
	supervise()
	if len(h.tmux.killed) != 1 || !strings.Contains(h.lastNote(w.cardID), "orcha-watchdog") {
		t.Fatalf("idle pane: killed = %v, note = %q", h.tmux.killed, h.lastNote(w.cardID))
	}
}

func TestWatchdogSparesOpencodePermissionDialog(t *testing.T) {
	for _, name := range []string{"narrow_once", "wide_two_once", "wide_feedback_empty"} {
		t.Run(name, func(t *testing.T) {
			dialog, err := os.ReadFile("../tuipending/testdata/opencode_v2.7.0_" + name + "_pane.txt")
			if err != nil {
				t.Fatal(err)
			}
			h := newHarness(t, func(c *Config) {
				c.StuckThreshold = 10 * time.Minute
				c.Registry = opencodeRegistry(t)
			})
			w, supervise := inputWatch(t, h, "opencode-router")
			h.tmux.panes[w.window] = "unchanged\n"
			h.tmux.visible[w.window] = string(dialog)
			for range 4 {
				supervise()
				h.advance(9 * time.Minute)
			}
			if len(h.tmux.killed) != 0 {
				t.Fatalf("pending dialog: killed = %v", h.tmux.killed)
			}

			h.tmux.visible[w.window] = "idle\n"
			supervise()
			h.advance(11 * time.Minute)
			supervise()
			if len(h.tmux.killed) != 1 {
				t.Fatalf("idle pane: killed = %v, want one", h.tmux.killed)
			}
		})
	}
}

// Structured OpenCode errors stay unclaimed while a prompt is pending, so
// their recovery still runs after it clears.
func TestPendingInputOutranksOpencodeRuntimeError(t *testing.T) {
	prompt, err := os.ReadFile("../tuipending/testdata/opencode_v2.7.0_wide_once_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	errs := newFakeRuntimeErrors()
	reg := opencodeRegistry(t)
	h := newHarness(t, func(cfg *Config) {
		cfg.Registry = reg
		cfg.RuntimeErrors = errs
	})
	w, supervise := inputWatch(t, h, "opencode-router")
	errs.add(w.cardID, "oc:msgerr:1", rateLimitPayload("60"))
	h.tmux.visible[w.window] = string(prompt)

	supervise()
	if len(h.tmux.killed) != 0 {
		t.Fatalf("pending dialog: killed = %v", h.tmux.killed)
	}

	h.tmux.visible[w.window] = "idle\n"
	supervise()
	if len(h.tmux.killed) != 1 {
		t.Fatalf("cleared dialog: killed = %v", h.tmux.killed)
	}
}

// An adopted window whose launch record names an agent that is no longer
// configured is read with the default family, as the dashboard reads it, not
// with the family of the runtime: agent.
func TestAdoptStaleLaunchRecordSparesPendingInput(t *testing.T) {
	h := fallbackHarness(t, fallbackRegistry(t, nil), claudeAt(0))
	impl := h.newImpl("waits on a question", "role:programmer", "agent:codex-test")
	h.pass()
	var in bdd.UpdateCard
	setLabelValue(&in, h.card(impl.ID).Labels, launchedAgentLabelPrefix, "claude-removed")
	if _, err := h.store.UpdateCard(h.ctx, impl.ID, in); err != nil {
		t.Fatal(err)
	}
	h.d.removeWorker(impl.ID) // daemon restart with the window still alive
	h.tmux.mu.Lock()
	h.tmux.panes["@1"] = askUserQuestionPane(t)
	h.tmux.mu.Unlock()

	h.pass()
	h.advance(h.d.cfg.StuckThreshold + time.Minute)
	h.pass()

	if got := h.workerAgent(impl.ID); got != "claude" {
		t.Fatalf("adopted agent = %s, want the default claude", got)
	}
	h.tmux.mu.Lock()
	defer h.tmux.mu.Unlock()
	if len(h.tmux.killed) != 0 || strings.Contains(h.lastNote(impl.ID), "orcha-watchdog") {
		t.Fatalf("pending dialog: killed = %v, note = %q", h.tmux.killed, h.lastNote(impl.ID))
	}
}
