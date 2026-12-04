package dispatch

import (
	"strings"
	"testing"
	"time"

	"orcha/internal/agentruntime"
)

func TestSuperviseCodexUsageLimitCapture(t *testing.T) {
	h := newHarness(t, nil)
	c := h.newImpl("Codex usage limit", "role:programmer", "runtime:codex")
	w := &worker{
		cardID: c.ID,
		window: h.tmux.addWindow("[programmer] " + c.ID),
		agent:  h.d.agentForRuntime("codex"),
		kind:   workerImplementer,
	}
	h.d.trackWorker(w)

	const warningCapture = `⚠ Heads up, you’ve used over 90% of your 5h limit. Run /status for a breakdown.

› `
	h.tmux.panes[w.window] = warningCapture
	h.d.superviseWorker(h.ctx, *c, w)
	if h.d.getWorker(c.ID) != w || len(h.tmux.killed) != 0 {
		t.Fatal("remaining-quota warning recycled the worker")
	}
	if h.d.backoffActive(agentruntime.Codex) {
		t.Fatal("remaining-quota warning triggered Codex backoff")
	}

	const hardLimitCapture = `■ You’ve hit your usage limit.

› `
	h.tmux.panes[w.window] = hardLimitCapture
	h.d.superviseWorker(h.ctx, *c, w)
	if h.d.getWorker(c.ID) != nil || len(h.tmux.killed) != 1 || h.tmux.killed[0] != w.window {
		t.Fatalf("hard-limit capture should recycle the worker, killed windows = %v", h.tmux.killed)
	}
	if note := h.lastNote(c.ID); !strings.Contains(note, "codex rate limit detected") {
		t.Errorf("worker note = %q, want Codex rate-limit detection", note)
	}
	if h.d.backoffActive(agentruntime.Claude) {
		t.Error("Codex hard limit triggered Claude backoff")
	}
	h.advance(30*time.Minute - time.Second)
	if !h.d.backoffActive(agentruntime.Codex) {
		t.Error("Codex backoff expired before 30 minutes")
	}
	h.advance(time.Second)
	if h.d.backoffActive(agentruntime.Codex) {
		t.Error("Codex backoff remained active after 30 minutes")
	}
}
