package dispatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"orcha/internal/agentruntime"
	"orcha/internal/conversation"
	"orcha/internal/tmux"

	"github.com/apogeedev/bdd"
)

// ErrResetConflict means the card is no longer eligible for the supplied target.
var ErrResetConflict = errors.New("agent reset is unavailable for this target")

var errResetBootstrap = errors.New("bootstrap canceled for agent reset")

type agentReset struct {
	WindowID  string
	Instance  string
	Runtime   agentruntime.Name
	Assignee  string
	StartedAt *time.Time
	ReviewOf  string
}

func resetPath(project string) string {
	return filepath.Join(project, ".orcha", "agent-resets.json")
}

func loadAgentResets(project string) (map[string]agentReset, error) {
	resets := make(map[string]agentReset)
	raw, err := os.ReadFile(resetPath(project))
	if errors.Is(err, os.ErrNotExist) {
		return resets, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &resets)
	}
	if err != nil {
		return nil, fmt.Errorf("load agent reset requests: %w", err)
	}
	return resets, nil
}

// changeAgentReset publishes the durable snapshot before exposing it in memory.
func (d *Dispatcher) changeAgentReset(id string, request *agentReset) error {
	resets := make(map[string]agentReset, len(d.resets)+1)
	maps.Copy(resets, d.resets)
	if request == nil {
		delete(resets, id)
	} else {
		resets[id] = *request
	}
	path := resetPath(d.cfg.ProjectDir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), "agent-resets-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(resets)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return err
	}
	d.resets = resets
	return nil
}

func resetTarget(win tmux.Window) string {
	return base64.RawURLEncoding.EncodeToString([]byte(win.Instance))
}

// AgentResetTargets returns the eligible window instances and their opaque
// targets for the agents feed. Eligibility is checked again when submitted.
func (d *Dispatcher) AgentResetTargets(ctx context.Context) map[string]string {
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()
	if d.IsPaused() {
		return nil
	}
	windows, err := d.tmux.ListWindows(ctx, d.cfg.Session)
	if err != nil {
		return nil
	}
	targets := make(map[string]string)
	for _, win := range windows {
		if win.CardID == "" || win.Instance == "" || win.Index == 0 ||
			d.resets[win.CardID].Instance != "" || d.findWindow(windows, win.CardID) != win.ID {
			continue
		}
		c, err := d.store.GetCard(ctx, win.CardID)
		if err == nil {
			if eligible, _ := d.resetEligible(ctx, *c); eligible && resetWindowMatchesCard(win, *c) {
				targets[win.Instance] = resetTarget(win)
			}
		}
	}
	return targets
}

// RequestAgentReset queues a reset for the exact eligible window observed in
// the feed. Reconcile owns all teardown and replacement.
func (d *Dispatcher) RequestAgentReset(ctx context.Context, id, target string) error {
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()
	c, err := d.store.GetCard(ctx, id)
	if err != nil {
		return err
	}
	if d.IsPaused() || d.resets[id].Instance != "" {
		return ErrResetConflict
	}
	windows, err := d.tmux.ListWindows(ctx, d.cfg.Session)
	if errors.Is(err, tmux.ErrSessionNotFound) {
		return ErrResetConflict
	}
	if err != nil {
		return err
	}
	bound := d.findWindow(windows, id)
	for _, win := range windows {
		if win.ID != bound || win.CardID != id || win.Index == 0 || win.Instance == "" || target != resetTarget(win) {
			continue
		}
		c, err = d.store.GetCard(ctx, id)
		if err != nil {
			return err
		}
		eligible, err := d.resetEligible(ctx, *c)
		if err != nil {
			return err
		}
		if !eligible || !resetWindowMatchesCard(win, *c) || d.IsPaused() {
			break
		}
		runtime := familyRuntime(d.windowAgentOf(*c).Family)
		if w := d.getWorker(id); w != nil && w.window == win.ID {
			runtime = familyRuntime(w.agent.Family)
		}
		if state, err := d.tmux.InspectWindow(ctx, d.cfg.Session, win.ID, 0); err == nil {
			if running, err := agentruntime.Parse(filepath.Base(state.CurrentCommand)); err == nil {
				runtime = running
			}
		}
		return d.changeAgentReset(id, &agentReset{
			WindowID: win.ID, Instance: win.Instance, Runtime: runtime,
			Assignee: c.Assignee, StartedAt: c.StartedAt, ReviewOf: reviewTargetOf(*c),
		})
	}
	return ErrResetConflict
}

func resetWindowMatchesCard(win tmux.Window, c bdd.Card) bool {
	if reviewTargetOf(c) != "" || win.Path == "" || filepath.Clean(win.Path) == filepath.Clean(c.Worktree) {
		return true
	}
	// tmux may report a symlink-resolved directory for the same worktree.
	worktree, err := os.Stat(c.Worktree)
	if err != nil {
		return false
	}
	pane, err := os.Stat(win.Path)
	return err == nil && os.SameFile(worktree, pane)
}

func (d *Dispatcher) resetEligible(ctx context.Context, c bdd.Card) (bool, error) {
	if c.Status != bdd.StatusInProgress || c.Assignee == "" || hasLabel(c.Labels, humanLabel) {
		return false, nil
	}
	if id := reviewTargetOf(c); id != "" {
		if verdictOf(c) != "" {
			return false, nil
		}
		impl, err := d.store.GetCard(ctx, id)
		if errors.Is(err, bdd.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return impl.Status == bdd.StatusAwaitingReview && !hasLabel(impl.Labels, humanLabel), nil
	}
	return strings.TrimSpace(c.Worktree) != "", nil
}

func (r agentReset) matches(c bdd.Card) bool {
	return r.Assignee == c.Assignee && r.ReviewOf == reviewTargetOf(c) &&
		((r.StartedAt == nil && c.StartedAt == nil) ||
			(r.StartedAt != nil && c.StartedAt != nil && r.StartedAt.Equal(*c.StartedAt)))
}

func (d *Dispatcher) finishAgentReset(id string) {
	if err := d.changeAgentReset(id, nil); err != nil {
		d.logger.Warn("reset.retire_failed", "card", id, "err", err)
	}
}

func (d *Dispatcher) reconcileAgentResets(ctx context.Context, windows []tmux.Window, acts *passActions) map[string]bool {
	handled := make(map[string]bool, len(d.resets))
	for id, request := range d.resets {
		c, err := d.store.GetCard(ctx, id)
		if errors.Is(err, bdd.ErrNotFound) {
			d.finishAgentReset(id)
			continue
		}
		handled[id] = true
		if err != nil {
			d.logger.Warn("reset.card_read_failed", "card", id, "err", err)
			continue
		}
		eligible, err := d.resetEligible(ctx, *c)
		if err != nil {
			d.logger.Warn("reset.eligibility_failed", "card", id, "err", err)
			continue
		}
		if !eligible || !request.matches(*c) {
			d.finishAgentReset(id)
			if c.Status == bdd.StatusInProgress && reviewTargetOf(*c) != "" && verdictOf(*c) != "" {
				d.reconcileInProgressReview(ctx, *c, windows)
			} else if hasLabel(c.Labels, humanLabel) {
				delete(handled, id)
			}
			continue
		}

		var original tmux.Window
		replacement, reusedID := false, false
		for _, win := range windows {
			if win.CardID == id && win.Instance == request.Instance {
				original = win
			} else {
				reusedID = reusedID || win.ID == request.WindowID
				replacement = replacement || win.CardID == id
			}
		}

		if original.ID != "" {
			d.stopResetWorker(ctx, *c, original, request)
			continue
		}
		if w := d.getWorker(id); w != nil && w.window == request.WindowID {
			if d.cancelResetBootstrap(id) {
				continue
			}
			d.removeWorker(id)
		}
		// A replacement window may already exist after a daemon restart.
		if replacement {
			d.finishAgentReset(id)
			delete(handled, id)
			continue
		}
		if !reusedID {
			if err := conversation.FinalizeCapture(ctx, d.cfg.ConversationStore, request.WindowID, conversation.WithReaperLogger(d.logger)); err != nil {
				d.logger.Warn("reset.capture_finalize_failed", "card", id, "err", err)
				continue
			}
		}
		if err := d.retireResetContinuations(ctx, id); err != nil {
			d.logger.Warn("reset.continuation_retire_failed", "card", id, "err", err)
			continue
		}
		d.clearOpencodeContinueCooldown(id)
		if request.ReviewOf != "" {
			acts.resetReviews = append(acts.resetReviews, *c)
		} else {
			acts.resumes = append(acts.resumes, resumeItem{card: *c, kind: resumeReset})
		}
	}
	return handled
}

func (d *Dispatcher) cancelResetBootstrap(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.workers[id]
	if w == nil || !w.spawning {
		return false
	}
	if w.cancelBootstrap != nil {
		w.cancelBootstrap(errResetBootstrap)
	}
	return true
}

func (d *Dispatcher) stopResetWorker(ctx context.Context, c bdd.Card, win tmux.Window, request agentReset) {
	// Count the original against the slot budget until tmux confirms it is gone.
	if d.getWorker(c.ID) == nil {
		kind := workerImplementer
		if request.ReviewOf != "" {
			kind = workerReviewer
		}
		d.trackWorker(&worker{cardID: c.ID, window: win.ID, agent: d.windowAgentOf(c), kind: kind})
	}
	if d.IsPaused() || d.cancelResetBootstrap(c.ID) {
		return
	}
	key := "Escape"
	if request.Runtime == agentruntime.Codex {
		key = "C-c"
	}
	if err := d.tmux.InterruptWindowInstance(ctx, win, key); err != nil {
		d.logger.Warn("reset.interrupt_failed", "card", c.ID, "err", err)
	}
	if err := d.tmux.CloseWindowInstance(ctx, win); err != nil {
		d.logger.Warn("reset.close_failed", "card", c.ID, "err", err)
	}
}

// Finalization can ingest one last stop event. Retire it along with any
// earlier pending continuation so the new session cannot inherit either.
func (d *Dispatcher) retireResetContinuations(ctx context.Context, id string) error {
	store := d.cfg.TurnFinishEvents
	if store == nil {
		return nil
	}
	events, err := store.UnhandledEventsByRole(ctx, id, conversation.RoleTurnFinish)
	if err != nil {
		return err
	}
	for _, ev := range events {
		if _, err := store.ClaimHandledEvent(ctx, id, ev.SourceID, d.now()); err != nil {
			return err
		}
	}
	_, source, pending, err := d.recoverOpencodeContinuePending(ctx, id)
	if err != nil || !pending {
		return err
	}
	return store.MarkOpencodeContinueLaunched(ctx, id, source, d.now())
}

func (d *Dispatcher) resetLaunchEligible(ctx context.Context, c bdd.Card) bool {
	request, pending := d.resets[c.ID]
	if d.IsPaused() || !pending || !request.matches(c) {
		return false
	}
	eligible, err := d.resetEligible(ctx, c)
	if err != nil {
		d.logger.Warn("reset.launch_eligibility_failed", "card", c.ID, "err", err)
	}
	return eligible && err == nil
}
