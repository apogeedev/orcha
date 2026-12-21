package dispatch

import (
	"context"
	"log/slog"
	"sync"

	"orcha/internal/agentcfg"

	"github.com/apogeedev/bdd"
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

// launchedAgentOf resolves the configured agent of the latest window.
func (d *Dispatcher) launchedAgentOf(c bdd.Card) *agentcfg.Agent {
	return d.agentForRuntime(labelValue(c.Labels, launchedAgentLabelPrefix))
}

func (d *Dispatcher) windowAgentOf(c bdd.Card) *agentcfg.Agent {
	return d.launchedAgentOf(c)
}

// lastRequestedAgentOf returns the previous launch's choice before fallback.
func lastRequestedAgentOf(c bdd.Card) string {
	if from := labelValue(c.Labels, FallbackFromLabelPrefix); from != "" {
		return from
	}
	return labelValue(c.Labels, launchedAgentLabelPrefix)
}

// recordLaunch persists metadata in one update after the window is created.
func (d *Dispatcher) recordLaunch(ctx context.Context, c bdd.Card, agent *agentcfg.Agent, requested string) {
	var in bdd.UpdateCard
	syncAgentLabels(&in, c.Labels, agent)
	applyFallbackLabels(&in, c.Labels, requested, agent)
	if len(in.AddLabels)+len(in.RemoveLabels) == 0 {
		return
	}
	if _, err := d.store.UpdateCard(ctx, c.ID, in); err != nil {
		d.opFailed(ctx, c.ID, "labels", err)
	} else {
		d.opSucceeded(c.ID, "labels")
	}
}

// runtimeMu orders agent edits against window launches in this process.
var runtimeMu sync.Mutex

// LockRuntime blocks worker launches and other agent edits until unlock is
// called. The dashboard holds it while changing a card's agent:.
func LockRuntime() (unlock func()) {
	runtimeMu.Lock()
	return runtimeMu.Unlock
}

// applyFallbackLabels records the fallback and the agent it replaced.
func applyFallbackLabels(in *bdd.UpdateCard, labels []string, requested string, effective *agentcfg.Agent) {
	if requested != "" && effective.Name != requested {
		setLabelValue(in, labels, fallbackAgentLabelPrefix, effective.Name)
		setLabelValue(in, labels, FallbackFromLabelPrefix, requested)
		return
	}
	removeLabelsWithPrefix(in, labels, fallbackAgentLabelPrefix)
	removeLabelsWithPrefix(in, labels, FallbackFromLabelPrefix)
}
