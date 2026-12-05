package dispatch

import (
	"context"
	"log/slog"
	"sync"

	"orcha/internal/agentcfg"

	"github.com/viq111/bdd"
)

// UsageSource reports how much of an agent family's account usage is spent.
// ok is false when usage is unknown (fetch error, untracked family), which
// never counts as over the threshold.
type UsageSource interface {
	Usage(ctx context.Context, family agentcfg.Family) (pct int, ok bool)
}

// effectiveAgent resolves the agent a FRESH launch of cardID should use. It
// follows requested's fallback chain while the current agent is over the usage
// threshold or in rate-limit backoff; the last agent of a chain is returned
// even when it is over too. Continuations (resume, adopt) must not call this:
// they use launchedAgentOf.
func (d *Dispatcher) effectiveAgent(ctx context.Context, cardID string, requested *agentcfg.Agent) *agentcfg.Agent {
	if d.cfg.Usage == nil {
		return requested
	}
	current := requested
	visited := map[string]bool{current.Name: true}
	var reason string
	var triggerPct int
	for current.FallbackName != "" {
		why, pct := "", 0
		if d.agentBackoffActive(current) {
			why = "rate_limit_backoff"
		}
		if current.Family != agentcfg.FamilyOpencode {
			if p, ok := d.cfg.Usage.Usage(ctx, current.Family); ok {
				pct = p
				if why == "" && p >= d.cfg.FallbackThreshold {
					why = "usage"
				}
			}
		}
		if why == "" {
			break
		}
		next, ok := d.cfg.Registry.Get(current.FallbackName)
		if !ok || visited[next.Name] {
			break
		}
		if current == requested {
			reason, triggerPct = why, pct
		}
		visited[next.Name] = true
		current = next
	}
	if current != requested {
		d.logger.Info("agent.fallback",
			slog.String("card", cardID),
			slog.String("requested", requested.Name),
			slog.String("effective", current.Name),
			slog.Int("usage_pct", triggerPct),
			slog.String("reason", reason),
		)
	}
	return current
}

// launchedAgentOf returns the agent the card was last launched with: the one
// named by fallback-agent: when present (and still configured), otherwise the
// runtime: agent. While a runtime override is pending, runtime: names the NEXT
// agent, so the recorded launched-agent: wins: it owns the submitted work (and
// so its reviewer) and any OpenCode session.
func (d *Dispatcher) launchedAgentOf(c bdd.Card) *agentcfg.Agent {
	if hasLabel(c.Labels, RuntimeOverrideLabel) {
		if a, ok := d.cfg.Registry.Get(labelValue(c.Labels, launchedAgentLabelPrefix)); ok {
			return a
		}
	}
	if a, ok := d.cfg.Registry.Get(fallbackAgentOf(c)); ok {
		return a
	}
	return d.agentForRuntime(runtimeOf(c))
}

// windowAgentOf returns the agent running in the card's live window. Unlike
// launchedAgentOf it ignores runtime edits, which only affect the next launch.
// The window is named by the launched-agent: record, or without one by
// fallback-agent:, else runtime:. A name that is not configured, a stale record
// included, means the default agent: the dashboard resolves the family the same
// way, and the two must agree on what the pane is.
func (d *Dispatcher) windowAgentOf(c bdd.Card) *agentcfg.Agent {
	name := labelValue(c.Labels, launchedAgentLabelPrefix)
	if name == "" {
		name = fallbackAgentOf(c)
	}
	if name == "" {
		name = runtimeOf(c)
	}
	return d.agentForRuntime(name)
}

// recordLaunchedAgent persists the identity windowAgentOf reads. Best effort:
// the window already exists.
func (d *Dispatcher) recordLaunchedAgent(ctx context.Context, cardID string, agent *agentcfg.Agent) {
	c, err := d.store.GetCard(ctx, cardID)
	if err == nil {
		err = d.setLabelValue(ctx, c, launchedAgentLabelPrefix, agent.Name)
	}
	if err != nil {
		d.logger.Warn("launch.agent_record_failed", slog.String("card", cardID), slog.Any("err", err))
	}
}

// runtimeMu orders runtime edits against window launches in this process.
var runtimeMu sync.Mutex

// LockRuntime blocks worker launches and other runtime edits until unlock is
// called. The dashboard holds it while changing a card's runtime:.
func LockRuntime() (unlock func()) {
	runtimeMu.Lock()
	return runtimeMu.Unlock
}

// applyFallbackLabels records the outcome of a launch decision on the card. A
// fallback launch sets fallback-agent: and points model:/effort: at the
// effective agent; a regular launch clears whatever an earlier fallback left.
// switched reports that the card's labels may describe another agent for a
// reason the fallback record does not show, so they must be rewritten.
func (d *Dispatcher) applyFallbackLabels(ctx context.Context, c *bdd.Card, requested, effective *agentcfg.Agent, switched bool) error {
	if effective.Name != requested.Name {
		// fallback-agent: goes first so a partial failure is still cleaned up
		// by a later regular launch.
		if err := d.setLabelValue(ctx, c, fallbackAgentLabelPrefix, effective.Name); err != nil {
			return err
		}
		return d.replaceAgentLabels(ctx, c, effective)
	}
	if !switched && fallbackAgentOf(*c) == "" {
		return nil
	}
	// model:/effort: may still show another agent; restore them before
	// dropping the label that says so.
	if err := d.replaceAgentLabels(ctx, c, requested); err != nil {
		return err
	}
	return d.removeLabelsWithPrefix(ctx, c, fallbackAgentLabelPrefix)
}
