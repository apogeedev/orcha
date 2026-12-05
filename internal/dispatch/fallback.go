package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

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
// runtime: agent.
func (d *Dispatcher) launchedAgentOf(c bdd.Card) *agentcfg.Agent {
	if a, ok := d.cfg.Registry.Get(fallbackAgentOf(c)); ok {
		return a
	}
	return d.agentForRuntime(runtimeOf(c))
}

// applyFallbackLabels records the outcome of a fresh launch on the card. A
// fallback launch sets fallback-agent: and points model:/effort: at the
// effective agent; a regular launch clears whatever an earlier fallback left.
func (d *Dispatcher) applyFallbackLabels(ctx context.Context, c *bdd.Card, requested, effective *agentcfg.Agent) error {
	if effective.Name != requested.Name {
		// fallback-agent: goes first so a partial failure is still cleaned up
		// by a later regular launch.
		if err := d.setLabelValue(ctx, c, fallbackAgentLabelPrefix, effective.Name); err != nil {
			return err
		}
		return d.syncAgentLabels(ctx, c, effective, true)
	}

	var stale, kept []string
	for _, l := range c.Labels {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), fallbackAgentLabelPrefix) {
			stale = append(stale, l)
		} else {
			kept = append(kept, l)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	c.Labels = kept
	// model:/effort: still show the fallback; restore them before dropping the
	// label that says so.
	if err := d.syncAgentLabels(ctx, c, requested, true); err != nil {
		return err
	}
	for _, l := range stale {
		if _, err := d.store.RemoveLabel(ctx, c.ID, l); err != nil {
			return fmt.Errorf("remove fallback-agent label: %w", err)
		}
	}
	return nil
}
