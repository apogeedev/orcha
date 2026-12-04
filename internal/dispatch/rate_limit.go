package dispatch

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
)

const defaultClaudeRateLimitFallback = 30 * time.Minute
const defaultCodexRateLimitFallback = 30 * time.Minute

var claudeRateLimitResetPattern = regexp.MustCompile(`(?i)\bresets?\s+([A-Za-z]{3,9}\s+\d{1,2}(?:[,\s]+\d{4})?\s+at\s+\d{1,2}(?::\d{2})?\s*[ap]m)(?:\s+\(([^)]+)\))?`)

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

func detectClaudeRateLimit(pane string, now time.Time) (runtimeRateLimitStatus, bool) {
	normalized := strings.ToLower(pane)
	if !strings.Contains(normalized, "you've hit your limit") &&
		!strings.Contains(normalized, "/rate-limit-options") &&
		!hasBareClaudeLimitPhrase(normalized) {
		return runtimeRateLimitStatus{}, false
	}

	status := runtimeRateLimitStatus{
		NextRetry: now.Add(defaultClaudeRateLimitFallback),
	}

	matches := claudeRateLimitResetPattern.FindStringSubmatch(pane)
	if len(matches) == 0 {
		return status, true
	}

	rawReset := strings.TrimSpace(matches[1])
	timezone := strings.TrimSpace(matches[2])
	if timezone != "" {
		rawReset = rawReset + " (" + timezone + ")"
	}
	status.RawReset = rawReset

	resetAt, err := parseClaudeRateLimitResetTimestamp(matches[1], timezone, now)
	if err != nil {
		status.ParseErr = err
		return status, true
	}

	status.ResetAt = resetAt
	status.NextRetry = resetAt
	return status, true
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

	if !explicitYear && !parsed.After(reference.In(location)) {
		parsed = parsed.AddDate(1, 0, 0)
	}
	if !parsed.After(reference) {
		return time.Time{}, fmt.Errorf("parsed reset time %s is not in the future", parsed.Format(time.RFC3339))
	}
	return parsed, nil
}
