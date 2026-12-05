package dispatch

import (
	"os"
	"strings"
	"testing"
	"time"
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
