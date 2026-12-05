package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/conversation"
)

// opencodeProviderOp is the concrete-operation key under which permanent
// OpenCode provider failures accumulate. Reaching Config.MaxOpFailures
// escalates the card with HumanCard through the existing repeated-operation
// machinery — deliberately reusing it rather than adding a parallel one. The
// counter is never cleared on readiness: a permanent failure stays permanent,
// and clearing it on every respawn would mean it could never escalate.
const opencodeProviderOp = "opencode-provider"

// handleOpencodeRuntimeErrors classifies the structured runtime-error events
// ingested for this card and recovers from them. It returns true when it took
// ownership of the worker (recycled the window), in which case the caller
// must not continue supervising it.
//
// Every event it acts on is claimed exactly once via the conversation store,
// so a concurrent reconciliation pass, an adopted worker after a daemon
// restart, or a replayed source row can never trigger a second recycle for
// the same provider failure. At most one error recycles the window per pass;
// the actionable errors behind it are left unclaimed for the next pass rather
// than being swallowed.
func (d *Dispatcher) handleOpencodeRuntimeErrors(ctx context.Context, cardID string, w *worker) bool {
	if w == nil || w.agent == nil || w.agent.Family != agentcfg.FamilyOpencode {
		return false
	}
	store := d.cfg.RuntimeErrors
	if store == nil {
		return false
	}

	rows, err := store.UnhandledRuntimeErrors(ctx, cardID)
	if err != nil {
		d.logger.Warn("opencode.runtime_errors.query_failed",
			slog.String("card", cardID), slog.Any("err", err))
		return false
	}
	if len(rows) == 0 {
		return false
	}

	now := d.now()
	acted := false
	for _, row := range rows {
		ev, ok := parseOpencodeRuntimeError(row.PayloadJSON)
		if !ok {
			// Not a decodable runtime_error payload. Claim it anyway so it is
			// not re-parsed on every pass forever.
			if _, err := store.ClaimRuntimeError(ctx, cardID, row.SourceID, now); err != nil {
				d.logger.Warn("opencode.runtime_errors.claim_failed",
					slog.String("card", cardID), slog.String("source", row.SourceID), slog.Any("err", err))
			}
			continue
		}

		// Classify before claiming: an error this pass will not act on must
		// stay unclaimed so a later pass still applies its recovery.
		decision := classifyOpencodeRuntimeError(ev, now)
		if acted && decision.class != opencodeErrorIgnored {
			// The window is already being recycled for an earlier error in
			// this batch. Leave the rest unclaimed: the fresh worker's first
			// supervision pass picks them up, so a 401 queued behind a 503
			// still gets its operator-action note and escalation.
			break
		}

		claimed, err := store.ClaimRuntimeError(ctx, cardID, row.SourceID, now)
		if err != nil {
			d.logger.Warn("opencode.runtime_errors.claim_failed",
				slog.String("card", cardID), slog.String("source", row.SourceID), slog.Any("err", err))
			return acted
		}
		if !claimed {
			continue // someone else owns this error
		}

		d.logger.Info("opencode.runtime_error",
			slog.String("card", cardID),
			slog.String("source", row.SourceID),
			slog.String("class", decision.class.String()),
			slog.String("name", ev.Name),
			slog.String("provider", opencodeProviderOf(w.agent, ev)),
		)
		if decision.class == opencodeErrorIgnored {
			// An aborted message is visible history and nothing else: no
			// backoff, no recycle, no escalation.
			continue
		}
		acted = d.recoverFromOpencodeError(ctx, cardID, w, decision)
	}
	return acted
}

// recoverFromOpencodeError applies one non-ignorable decision: an actionable
// note first (so the record exists even if the kill races a crash), then
// either a provider-scoped backoff plus a recycle, or the repeated-operation
// escalation path for a failure retrying cannot fix.
func (d *Dispatcher) recoverFromOpencodeError(ctx context.Context, cardID string, w *worker, decision opencodeErrorDecision) bool {
	provider := opencodeProviderOf(w.agent, decision.err)
	summary := decision.describe(conversation.SanitizeProviderErrorMessage)

	switch decision.class {
	case opencodeErrorRateLimit, opencodeErrorTransient:
		kind := "rate limit"
		if decision.class == opencodeErrorTransient {
			kind = "transient failure"
		}
		d.setOpencodeBackoff(provider, w.agent.Name, decision.retryAt)
		d.noteBestEffort(ctx, cardID, fmt.Sprintf(
			"orcha: opencode provider %s — %s. Window recycled; %s/%s resumes after %s (%s). Other opencode agents are unaffected.",
			kind, summary, provider, w.agent.Name,
			decision.retryAt.UTC().Format(time.RFC3339), decision.retrySource))
		d.logger.Warn("opencode.provider_backoff",
			slog.String("card", cardID),
			slog.String("class", decision.class.String()),
			slog.String("provider", provider),
			slog.String("agent", w.agent.Name),
			slog.Time("retry_at", decision.retryAt),
		)

	case opencodeErrorPermanent:
		d.noteBestEffort(ctx, cardID, fmt.Sprintf(
			"orcha: opencode provider error needs operator action — %s. Retrying cannot clear this; check the credentials, model availability, and agent configuration for %s/%s. No backoff applied.",
			summary, provider, w.agent.Name))
		d.opFailed(ctx, cardID, opencodeProviderOp, errors.New(summary))

	default:
		return false
	}

	d.excuseWorkerExit(cardID)
	d.killWindow(ctx, w.window)
	d.removeWorker(cardID)
	return true
}

// opencodeProviderOf resolves the provider a failure belongs to: the ID the
// runtime reported, falling back to the provider half of the agent's
// configured "provider/model" string, and finally to the agent name so the
// backoff key is never empty.
func opencodeProviderOf(agent *agentcfg.Agent, ev opencodeRuntimeError) string {
	if p := strings.TrimSpace(ev.ProviderID); p != "" {
		return p
	}
	if agent != nil {
		if provider, _, ok := strings.Cut(strings.TrimSpace(agent.Model), "/"); ok && provider != "" {
			return provider
		}
	}
	if agent != nil {
		return agent.Name
	}
	return "unknown"
}
