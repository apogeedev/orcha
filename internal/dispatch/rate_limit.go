package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
)

const defaultClaudeRateLimitFallback = 30 * time.Minute
const defaultCodexRateLimitFallback = 30 * time.Minute

// claudePaneLimitTailLines is how many trailing non-blank pane lines the
// Claude limit matcher looks at. A live limit dialog sits at the bottom of the
// screen; the same phrase further up is scrollback (a --resume replay, or tool
// output that printed quota-related source, tests or logs) and is ignored.
const claudePaneLimitTailLines = 10

// claudeRateLimitResetPattern matches the reset clause of a Claude limit
// message, with or without a date: "resets Jan 2 at 3pm (Zone)" or
// "resets 3:30pm (Zone)".
var claudeRateLimitResetPattern = regexp.MustCompile(`(?i)\bresets?\s+((?:[A-Za-z]{3,9}\s+\d{1,2}(?:[,\s]+\d{4})?\s+at\s+)?\d{1,2}(?::\d{2})?\s*[ap]m)(?:\s+\(([^)]+)\))?`)

// hasBareClaudeLimitPhrase reports whether pane contains the bare phrase
// "you hit your limit" outside of the forward-looking conditional "if you hit
// your limit" used by Claude Code startup banners (e.g. the Fable 5 promo).
// The exclusion is occurrence-specific: only the conditional occurrences are
// ignored, so a pane that retains banner history and later shows a real bare
// rate-limit message is still detected. The real rate-limit dialog is
// possessive/past-tense ("You've hit your limit") and/or carries
// "/rate-limit-options" plus a reset timestamp; the promo is a conditional.
func hasBareClaudeLimitPhrase(normalized string) bool {
	withoutConditional := strings.ReplaceAll(normalized, "if you hit your limit", "")
	return strings.Contains(withoutConditional, "you hit your limit")
}

type runtimeRateLimitStatus struct {
	ResetAt   time.Time
	NextRetry time.Time
	RawReset  string
	ParseErr  error
}

type runtimeRateLimitError struct {
	runtime agentruntime.Name
	status  runtimeRateLimitStatus
	pane    string
}

func (e *runtimeRateLimitError) Error() string {
	return fmt.Sprintf("%s rate limit dialog detected: %s", e.runtime, summarizePane(e.pane))
}

func detectRuntimeRateLimit(family agentcfg.Family, pane string, now time.Time) (runtimeRateLimitStatus, bool) {
	switch family {
	case agentcfg.FamilyClaude:
		return detectClaudeRateLimit(pane, now)
	case agentcfg.FamilyCodex:
		return detectCodexRateLimit(pane, now)
	case agentcfg.FamilyOpencode:
		// OpenCode is never classified from pane text: provider error strings
		// vary too widely to match reliably. Its failures are classified from
		// the structured runtime-error events ingested out of the opencode
		// conversation database instead — see opencode_error.go and
		// Dispatcher.handleOpencodeRuntimeErrors. The watchdog StuckThreshold
		// path still applies as a backstop.
		return runtimeRateLimitStatus{}, false
	default:
		return runtimeRateLimitStatus{}, false
	}
}

// detectClaudeRateLimit is the pane-text Claude limit matcher. It is used at
// bootstrap and as the supervision fallback when no conversation store is
// configured; a supervised worker with a store is judged from its transcript
// instead (see Dispatcher.handleClaudeUsageLimit). Only the trailing
// claudePaneLimitTailLines non-blank lines count.
func detectClaudeRateLimit(pane string, now time.Time) (runtimeRateLimitStatus, bool) {
	tail := trailingNonBlankLines(pane, claudePaneLimitTailLines)
	normalized := strings.ToLower(tail)
	if !strings.Contains(normalized, "you've hit your limit") &&
		!strings.Contains(normalized, "/rate-limit-options") &&
		!hasBareClaudeLimitPhrase(normalized) {
		return runtimeRateLimitStatus{}, false
	}
	return claudeRateLimitStatus(tail, now, now), true
}

// trailingNonBlankLines returns the last n non-blank lines of s, in order.
func trailingNonBlankLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, n)
	for i := len(lines) - 1; i >= 0 && len(kept) < n; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			kept = append(kept, lines[i])
		}
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return strings.Join(kept, "\n")
}

// claudeRateLimitStatus derives the retry time for a detected Claude limit
// from the limit text (a pane tail or a transcript message): the parsed reset
// time when there is one, else now + defaultClaudeRateLimitFallback.
//
// observedAt is when the limit was shown: now for a live pane, the transcript
// event time for a stored row. A reset without a full date ("resets 3:30pm")
// is resolved relative to observedAt, so a row read after ingestion or
// polling delay still maps to the reset it advertised rather than to the next
// day. A reset already behind now yields NextRetry = now: the worker is still
// recycled, but no backoff is left in force.
func claudeRateLimitStatus(text string, observedAt, now time.Time) runtimeRateLimitStatus {
	status := runtimeRateLimitStatus{
		NextRetry: now.Add(defaultClaudeRateLimitFallback),
	}

	matches := claudeRateLimitResetPattern.FindStringSubmatch(text)
	if len(matches) == 0 {
		return status
	}

	rawReset := strings.TrimSpace(matches[1])
	timezone := strings.TrimSpace(matches[2])
	if timezone != "" {
		rawReset = rawReset + " (" + timezone + ")"
	}
	status.RawReset = rawReset

	if observedAt.IsZero() || observedAt.After(now) {
		observedAt = now
	}
	resetAt, err := parseClaudeRateLimitResetTimestamp(matches[1], timezone, observedAt)
	if err != nil {
		status.ParseErr = err
		return status
	}

	status.ResetAt = resetAt
	status.NextRetry = resetAt
	if !resetAt.After(now) {
		status.NextRetry = now
	}
	return status
}

func detectCodexRateLimit(pane string, now time.Time) (runtimeRateLimitStatus, bool) {
	normalized := strings.ReplaceAll(strings.ToLower(pane), "’", "'")
	detected := strings.Contains(normalized, "rate_limit_exceeded") ||
		strings.Contains(normalized, "rate limit exceeded") ||
		strings.Contains(normalized, "you've reached your usage limit") ||
		strings.Contains(normalized, "you have reached your usage limit") ||
		strings.Contains(normalized, "you've hit your usage limit") ||
		strings.Contains(normalized, "you hit your usage limit") ||
		strings.Contains(normalized, "usage limit reached") ||
		strings.Contains(normalized, "quota exceeded") ||
		strings.Contains(normalized, "exceeded your current quota") ||
		strings.Contains(normalized, "check your plan and billing")
	if !detected {
		return runtimeRateLimitStatus{}, false
	}

	return runtimeRateLimitStatus{
		NextRetry: now.Add(defaultCodexRateLimitFallback),
	}, true
}

func parseClaudeRateLimitResetTimestamp(raw, timezone string, reference time.Time) (time.Time, error) {
	location := reference.Location()
	if location == nil {
		location = time.Local
	}

	if zone := strings.TrimSpace(timezone); zone != "" {
		loaded, err := time.LoadLocation(zone)
		if err != nil {
			return time.Time{}, fmt.Errorf("load timezone %q: %w", zone, err)
		}
		location = loaded
	}

	fields := strings.Fields(strings.ReplaceAll(strings.TrimSpace(raw), ",", " "))
	parts := make([]string, 0, len(fields))
	for _, field := range fields {
		if !strings.EqualFold(field, "at") {
			parts = append(parts, field)
		}
	}
	timeOnly := len(parts) == 1
	if timeOnly {
		// "resets 3:30pm": the next occurrence of that wall-clock time.
		day := reference.In(location)
		parts = []string{day.Format("Jan"), fmt.Sprintf("%d", day.Day()), parts[0]}
	}
	if len(parts) != 3 && len(parts) != 4 {
		return time.Time{}, fmt.Errorf("unexpected reset timestamp %q", raw)
	}

	explicitYear := len(parts) == 4
	if !explicitYear {
		parts = []string{
			parts[0],
			parts[1],
			fmt.Sprintf("%d", reference.In(location).Year()),
			parts[2],
		}
	}

	candidate := strings.Join(parts, " ")
	layouts := []string{
		"Jan 2 2006 3:04pm",
		"Jan 2 2006 3pm",
		"January 2 2006 3:04pm",
		"January 2 2006 3pm",
	}

	var (
		parsed time.Time
		err    error
	)
	for _, layout := range layouts {
		parsed, err = time.ParseInLocation(layout, candidate, location)
		if err == nil {
			break
		}
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("parse reset timestamp %q: %w", raw, err)
	}

	if timeOnly && !parsed.After(reference.In(location)) {
		parsed = parsed.AddDate(0, 0, 1)
	} else if !explicitYear && !parsed.After(reference.In(location)) {
		parsed = parsed.AddDate(1, 0, 0)
	}
	if !parsed.After(reference) {
		return time.Time{}, fmt.Errorf("parsed reset time %s is not in the future", parsed.Format(time.RFC3339))
	}
	return parsed, nil
}

// claudeUsageLimitClaimPrefix namespaces the durable claim for a Claude
// usage-limit row in handled_runtime_errors.
const claudeUsageLimitClaimPrefix = "claude-usage-limit:"

// claimClaudeUsageLimit reports whether cardID's conversation is currently
// stopped on a Claude usage limit that no earlier pass (or earlier daemon)
// has acted on, and claims it. The retry time comes from the row's message.
// A query or claim error is logged and treated as no limit for this pass; the
// pane is deliberately not consulted instead.
func (d *Dispatcher) claimClaudeUsageLimit(ctx context.Context, cardID string) (runtimeRateLimitStatus, bool) {
	store := d.cfg.UsageLimits
	if store == nil {
		return runtimeRateLimitStatus{}, false
	}
	limit, err := store.ActiveUsageLimit(ctx, cardID)
	if err != nil {
		d.logger.Warn("claude.usage_limit.query_failed", slog.String("card", cardID), slog.Any("err", err))
		return runtimeRateLimitStatus{}, false
	}
	if limit == nil || limit.Provider != "claude" {
		return runtimeRateLimitStatus{}, false
	}
	now := d.now()
	claimed, err := store.ClaimHandledEvent(ctx, cardID, fmt.Sprintf("%s%d", claudeUsageLimitClaimPrefix, limit.Seq), now)
	if err != nil {
		d.logger.Warn("claude.usage_limit.claim_failed", slog.String("card", cardID), slog.Int64("seq", limit.Seq), slog.Any("err", err))
		return runtimeRateLimitStatus{}, false
	}
	if !claimed {
		return runtimeRateLimitStatus{}, false
	}
	return claudeRateLimitStatus(limit.Message, limit.Ts, now), true
}
