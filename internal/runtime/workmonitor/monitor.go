// Package workmonitor tracks active tmux panes by screen-checksum and exposes
// a working/idle status per window without regex parsing of TUI output.
package workmonitor

import (
	"context"
	"hash/crc32"
	"log/slog"
	"strings"
	"sync"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/directorsess"
	"orcha/internal/runtime/workingstatus"
	"orcha/internal/tuipending"
)

const (
	tickInterval  = 1 * time.Second
	idleThreshold = 4 * time.Second
	captureLines  = 50
)

// TmuxClient is the subset of tmux functionality needed by the monitor.
type TmuxClient interface {
	CapturePane(ctx context.Context, session, window string, lastN int) (string, error)
}

// WorkerWindow is one active worker agent window entry.
type WorkerWindow struct {
	Window    string
	AgentName string
}

// WorkerSource provides the current active worker windows on each tick.
type WorkerSource interface {
	Windows(ctx context.Context) []WorkerWindow
}

// Monitor tracks watched tmux panes by checksum and exposes working status.
// A zero value is not usable; use New.
type Monitor struct {
	tmux        TmuxClient
	tmuxSession string
	dirStore    *directorsess.Store
	workers     WorkerSource
	panelines   int
	now         func() time.Time // injectable for tests

	mu     sync.RWMutex
	states map[string]*winState
}

type winState struct {
	checksum     uint32
	lastChangeAt time.Time
	burstStartAt time.Time
	// neverChanged is true until the first checksum change is observed.
	// A window that has only ever had one checksum value is always idle.
	neverChanged bool
}

// New creates a Monitor. Call Start to begin background ticking.
func New(tc TmuxClient, tmuxSession string, dirStore *directorsess.Store, workers WorkerSource) *Monitor {
	return &Monitor{
		tmux:        tc,
		tmuxSession: tmuxSession,
		dirStore:    dirStore,
		workers:     workers,
		panelines:   captureLines,
		now:         time.Now,
		states:      make(map[string]*winState),
	}
}

// Start spawns the background ticker goroutine. It runs until ctx is cancelled.
func (m *Monitor) Start(ctx context.Context) {
	go m.run(ctx)
}

// Status returns the current working status for the given tmux window name.
// Returns Working=false for windows that have never changed, have been static
// for ≥4 s, or have a pending prompt. ElapsedSeconds counts from the start of
// the current working burst and resets to 0 on each idle→working transition.
func (m *Monitor) Status(window string) workingstatus.Status {
	m.mu.RLock()
	defer m.mu.RUnlock()

	s, ok := m.states[window]
	if !ok || s.neverChanged {
		return workingstatus.Status{}
	}
	now := m.now()
	if now.Sub(s.lastChangeAt) >= idleThreshold {
		return workingstatus.Status{}
	}
	elapsed := int(now.Sub(s.burstStartAt).Seconds())
	if elapsed < 0 {
		elapsed = 0
	}
	return workingstatus.Status{
		Working:        true,
		ElapsedSeconds: elapsed,
		Label:          "Working",
	}
}

func (m *Monitor) run(ctx context.Context) {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tick(ctx)
		}
	}
}

// paneSnapshot is the result of one CapturePane call plus derived fields.
type paneSnapshot struct {
	checksum      uint32
	pendingForced bool
	err           error
}

// tick captures each watched pane once and updates window states.
// All I/O (CapturePane, pending-prompt detection) happens outside the mutex
// so that Status() readers are never blocked by slow tmux calls.
// Exposed as a non-exported method so package-level tests can drive it directly.
func (m *Monitor) tick(ctx context.Context) {
	if m.tmux == nil || strings.TrimSpace(m.tmuxSession) == "" {
		return
	}
	watchSet := m.buildWatchSet(ctx)

	// Capture panes and compute checksums outside the lock.
	snapshots := make(map[string]paneSnapshot, len(watchSet))
	for win, agentName := range watchSet {
		pane, err := m.tmux.CapturePane(ctx, m.tmuxSession, win, m.panelines)
		if err != nil {
			snapshots[win] = paneSnapshot{err: err}
			continue
		}
		var pendingForced bool
		if family, err := agentcfg.ParseFamily(agentName); err != nil {
			// Unknown/empty family: no runtime-specific pending-prompt
			// detector applies. Falling back to Claude detection here would
			// misclassify Codex/OpenCode panes (or windows whose card/runtime
			// label lookup failed) as pending on Claude-shaped text, so we
			// degrade to checksum-only status instead.
			slog.Default().Warn("workmonitor.unknown_agent_family",
				"window", win, "agent_name", agentName, "err", err)
		} else {
			switch family {
			case agentcfg.FamilyCodex:
				pendingForced = tuipending.DetectCodex(pane) != nil || tuipending.DetectCodexQuestionForm(pane)
			case agentcfg.FamilyOpencode:
				pendingForced = tuipending.DetectOpencode(pane) != nil
			case agentcfg.FamilyClaude:
				pendingForced = tuipending.DetectClaude(pane) != nil
			}
		}
		snapshots[win] = paneSnapshot{
			checksum:      crc32.ChecksumIEEE([]byte(pane)),
			pendingForced: pendingForced,
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()

	// Prune states for windows that left the watch set.
	for win := range m.states {
		if _, ok := watchSet[win]; !ok {
			delete(m.states, win)
		}
	}

	for win, snap := range snapshots {
		if snap.err != nil {
			continue
		}

		s, exists := m.states[win]
		if !exists {
			m.states[win] = &winState{checksum: snap.checksum, neverChanged: true}
			continue
		}

		if snap.pendingForced {
			// Force idle: clear burst tracking and update checksum to current so
			// the next tick with the same (pending) pane detects no change.
			s.checksum = snap.checksum
			s.neverChanged = true
			s.lastChangeAt = time.Time{}
			s.burstStartAt = time.Time{}
			continue
		}

		if snap.checksum != s.checksum {
			// On idle→working transition reset the burst start time.
			prevIdle := s.neverChanged || now.Sub(s.lastChangeAt) >= idleThreshold
			if prevIdle {
				s.burstStartAt = now
			}
			s.checksum = snap.checksum
			s.lastChangeAt = now
			s.neverChanged = false
		}
	}
}

// buildWatchSet collects all currently watched windows as window→agentName.
func (m *Monitor) buildWatchSet(ctx context.Context) map[string]string {
	result := make(map[string]string)

	if m.dirStore != nil {
		if sessions, err := m.dirStore.List(ctx, false); err == nil {
			for _, sess := range sessions {
				if sess.TmuxWindow != "" {
					result[sess.TmuxWindow] = sess.AgentName
				}
			}
		}
	}

	if m.workers != nil {
		for _, w := range m.workers.Windows(ctx) {
			if w.Window != "" {
				result[w.Window] = w.AgentName
			}
		}
	}

	return result
}
