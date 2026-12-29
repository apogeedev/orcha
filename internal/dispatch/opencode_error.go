package dispatch

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// OpenCode provider failures arrive as structured runtime-error events
// ingested from the opencode SQLite conversation database (error type,
// statusCode, retryAfterMs, providerID/modelID). They are classified
// here rather than by scraping the pane: provider error strings vary far too
// widely to match reliably, which is why pane-based detection for the
// opencode family stays disabled in rate_limit.go.

const (
	// defaultOpencodeRateLimitFallback is the bounded backoff used for a 429
	// that carries no Retry-After / reset metadata.
	defaultOpencodeRateLimitFallback = 5 * time.Minute
	// defaultOpencodeTransientBackoff is the short pause applied before a
	// retryable transport/5xx failure is retried.
	defaultOpencodeTransientBackoff = 1 * time.Minute
	// maxOpencodeBackoff caps whatever a provider asks for. A hostile or
	// buggy Retry-After must not park an agent indefinitely.
	maxOpencodeBackoff = time.Hour
)

// opencodeErrorClass is what the dispatcher does about one runtime-error event.
type opencodeErrorClass int

const (
	// opencodeErrorIgnored is a failure that is history only — the agent (or
	// orcha) aborted the message. Never a rate limit, never a backoff.
	opencodeErrorIgnored opencodeErrorClass = iota
	// opencodeErrorRateLimit is a provider quota/rate limit: recycle the
	// window and resume after the scoped backoff.
	opencodeErrorRateLimit
	// opencodeErrorTransient is a retryable transport or 5xx failure:
	// recycle and resume after a short scoped backoff.
	opencodeErrorTransient
	// opencodeErrorPermanent needs operator action (bad credentials, an
	// unavailable model, invalid configuration). Retrying cannot fix it, so
	// it routes through the repeated-operation escalation path instead of
	// being recycled until the stuck-pane watchdog fires.
	opencodeErrorPermanent
)

func (c opencodeErrorClass) String() string {
	switch c {
	case opencodeErrorRateLimit:
		return "rate_limit"
	case opencodeErrorTransient:
		return "transient"
	case opencodeErrorPermanent:
		return "permanent"
	default:
		return "ignored"
	}
}

// opencodeRuntimeError is the decoded payload of a runtime_error message
// event. Pointer fields preserve absent-vs-zero, which the classifier relies
// on: "no statusCode" and "statusCode 0" mean different things.
type opencodeRuntimeError struct {
	Name        string          `json:"name"`
	Message     string          `json:"message"`
	StatusCode  *int            `json:"statusCode"`
	IsRetryable *bool           `json:"isRetryable"`
	ProviderID  string          `json:"providerID"`
	ModelID     string          `json:"modelID"`
	MessageID   string          `json:"messageID"`
	Data        json.RawMessage `json:"data"`
	// RetryAfterMs is the provider's requested delay in milliseconds.
	RetryAfterMs *float64 `json:"retryAfterMs"`
	// Superseded marks a failure OpenCode already moved past by itself, for
	// example by retrying the step. It is history only.
	Superseded bool `json:"superseded"`
}

// opencodeErrorDecision is the classification result plus the recovery timing
// derived from it.
type opencodeErrorDecision struct {
	class opencodeErrorClass
	err   opencodeRuntimeError
	// retryAt is when the (provider, agent) pair may dispatch again. Zero for
	// the ignored and permanent classes, which set no backoff.
	retryAt time.Time
	// retrySource records where retryAt came from, for the card note.
	retrySource string
}

// parseOpencodeRuntimeError decodes a runtime_error payload. It reports false
// for a payload that is not a runtime_error event or cannot be decoded.
func parseOpencodeRuntimeError(payloadJSON string) (opencodeRuntimeError, bool) {
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &probe); err != nil {
		return opencodeRuntimeError{}, false
	}
	if probe.Type != "runtime_error" {
		return opencodeRuntimeError{}, false
	}
	var out opencodeRuntimeError
	if err := json.Unmarshal([]byte(payloadJSON), &out); err != nil {
		return opencodeRuntimeError{}, false
	}
	return out, true
}

// opencodeAbortNames are the error names opencode uses when a message was
// deliberately stopped. They are visible history and nothing more: treating
// an abort as a rate limit would back off a perfectly healthy provider.
func isOpencodeAbort(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return n == "messageabortederror" || n == "aborterror" || strings.Contains(n, "aborted")
}

// opencodeErrorTypes classifies the error types OpenCode 2.x reports. Types
// not listed fall through to the name patterns below.
var opencodeErrorTypes = map[string]opencodeErrorClass{
	"provider.rate-limit":            opencodeErrorRateLimit,
	"provider.quota":                 opencodeErrorRateLimit,
	"provider.timeout":               opencodeErrorTransient,
	"provider.transport":             opencodeErrorTransient,
	"provider.internal":              opencodeErrorTransient,
	"provider.auth":                  opencodeErrorPermanent,
	"provider.no-route":              opencodeErrorPermanent,
	"provider.invalid-request":       opencodeErrorPermanent,
	"provider.unsupported-operation": opencodeErrorPermanent,
}

// opencodePermanentNamePatterns match failures that no amount of retrying
// fixes: credentials, an unavailable/unknown model, or broken configuration.
var opencodePermanentNamePatterns = []string{
	"auth",
	"credential",
	"unauthorized",
	"forbidden",
	"permission",
	"unknownmodel",
	"modelnotfound",
	"unavailablemodel",
	"modelunavailable",
	"nosuchmodel",
	"invalidconfig",
	"configerror",
	"providerinit",
	"unknownprovider",
	"invalidapikey",
}

// opencodeTransientNamePatterns match transport-level failures that usually
// clear on their own.
var opencodeTransientNamePatterns = []string{
	"timeout",
	"timedout",
	"connection",
	"econnreset",
	"econnrefused",
	"enotfound",
	"socket",
	"network",
	"fetchfailed",
	"overloaded",
	"unavailable",
	"temporar",
}

func matchesAny(name string, patterns []string) bool {
	n := strings.ToLower(strings.NewReplacer(" ", "", "_", "", "-", "").Replace(strings.TrimSpace(name)))
	if n == "" {
		return false
	}
	for _, p := range patterns {
		if strings.Contains(n, p) {
			return true
		}
	}
	return false
}

// classifyOpencodeRuntimeError maps one structured runtime-error event onto a
// recovery decision. Status code is the strongest signal, then the error
// type, then name patterns, then the provider's own isRetryable hint. An event carrying none of
// those is treated as transient: a bounded pause and one retry is the
// conservative response to an unrecognised failure, and the
// repeated-operation escalation still catches a pathological loop.
func classifyOpencodeRuntimeError(ev opencodeRuntimeError, now time.Time) opencodeErrorDecision {
	d := opencodeErrorDecision{err: ev}

	if ev.Superseded || isOpencodeAbort(ev.Name) {
		d.class = opencodeErrorIgnored
		return d
	}

	typeClass, knownType := opencodeErrorTypes[strings.ToLower(strings.TrimSpace(ev.Name))]

	status := 0
	if ev.StatusCode != nil {
		status = *ev.StatusCode
	}

	switch {
	case status == 429:
		d.class = opencodeErrorRateLimit
	case status == 401 || status == 402 || status == 403 || status == 404 ||
		status == 400 || status == 405 || status == 422:
		d.class = opencodeErrorPermanent
	case status == 408 || status == 409 || status == 425:
		d.class = opencodeErrorTransient
	case status >= 500:
		d.class = opencodeErrorTransient
	case knownType:
		d.class = typeClass
	case matchesAny(ev.Name, opencodePermanentNamePatterns) || matchesAny(ev.Message, opencodePermanentNamePatterns):
		d.class = opencodeErrorPermanent
	case matchesAny(ev.Name, opencodeTransientNamePatterns):
		d.class = opencodeErrorTransient
	case ev.IsRetryable != nil && !*ev.IsRetryable:
		d.class = opencodeErrorPermanent
	default:
		d.class = opencodeErrorTransient
	}

	// A provider that explicitly says "not retryable" outranks a 5xx: the
	// request will fail the same way next time, so escalate instead of
	// recycling forever.
	if d.class == opencodeErrorTransient && ev.IsRetryable != nil && !*ev.IsRetryable &&
		!matchesAny(ev.Name, opencodeTransientNamePatterns) {
		d.class = opencodeErrorPermanent
	}

	switch d.class {
	case opencodeErrorRateLimit:
		if at, src, ok := opencodeRetryAfter(ev, now); ok {
			d.retryAt, d.retrySource = at, src
		} else {
			d.retryAt, d.retrySource = now.Add(defaultOpencodeRateLimitFallback), "fallback"
		}
	case opencodeErrorTransient:
		if at, src, ok := opencodeRetryAfter(ev, now); ok {
			d.retryAt, d.retrySource = at, src
		} else {
			d.retryAt, d.retrySource = now.Add(defaultOpencodeTransientBackoff), "fallback"
		}
	}
	return d
}

// opencodeRetryAfterKeys are the field names providers use for "wait this
// many seconds". Values may be numbers or strings.
var opencodeRetryAfterKeys = []string{
	"retryAfter", "retry_after", "Retry-After", "retry-after",
	"retryAfterSeconds", "retryAfterSecs", "retry_after_seconds",
	"retryDelay", "retry_delay",
}

// opencodeResetKeys are the field names providers use for "the window resets
// at this absolute time" (RFC3339, or a unix timestamp in seconds/millis).
var opencodeResetKeys = []string{
	"resetAt", "reset_at", "resetsAt", "resets_at", "reset",
	"rateLimitReset", "x-ratelimit-reset", "X-RateLimit-Reset",
}

// opencodeRetryAfter extracts the provider's own recovery time from the error
// payload: retryAfterMs, then error.data and any nested metadata object. Whatever it
// finds is clamped into (now, now+maxOpencodeBackoff]: the provider's number
// is a hint, not a licence to park an agent for a day.
func opencodeRetryAfter(ev opencodeRuntimeError, now time.Time) (time.Time, string, bool) {
	if ms := ev.RetryAfterMs; ms != nil && *ms > 0 {
		// Cap before converting: a huge value would overflow Duration.
		capped := math.Min(*ms, float64(maxOpencodeBackoff.Milliseconds()))
		return clampOpencodeBackoff(now, now.Add(time.Duration(capped*float64(time.Millisecond)))), "Retry-After", true
	}
	fields := flattenOpencodeErrorData(ev.Data)
	if len(fields) == 0 {
		return time.Time{}, "", false
	}

	for _, key := range opencodeRetryAfterKeys {
		raw, ok := fields[strings.ToLower(key)]
		if !ok {
			continue
		}
		if secs, ok := opencodeSeconds(raw, now); ok && secs > 0 {
			return clampOpencodeBackoff(now, now.Add(time.Duration(secs*float64(time.Second)))), "Retry-After", true
		}
	}

	for _, key := range opencodeResetKeys {
		raw, ok := fields[strings.ToLower(key)]
		if !ok {
			continue
		}
		if at, ok := opencodeResetTime(raw, now); ok {
			return clampOpencodeBackoff(now, at), "reset metadata", true
		}
	}
	return time.Time{}, "", false
}

// flattenOpencodeErrorData collects the scalar fields of error.data plus one
// level of nested objects (providers commonly hang the useful numbers off a
// "metadata" or "headers" sub-object), keyed by lowercased field name.
func flattenOpencodeErrorData(data json.RawMessage) map[string]json.RawMessage {
	if len(data) == 0 {
		return nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(top))
	var nested []map[string]json.RawMessage
	for k, v := range top {
		out[strings.ToLower(k)] = v
		var sub map[string]json.RawMessage
		if err := json.Unmarshal(v, &sub); err == nil && len(sub) > 0 {
			nested = append(nested, sub)
		}
	}
	// Nested values only fill gaps; a top-level field wins.
	for _, sub := range nested {
		for k, v := range sub {
			lk := strings.ToLower(k)
			if _, exists := out[lk]; !exists {
				out[lk] = v
			}
		}
	}
	return out
}

// opencodeSeconds reads a JSON number or numeric string as a second count.
func opencodeSeconds(raw json.RawMessage, now time.Time) (float64, bool) {
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f, true
	}
	// Retry-After also allows an HTTP-date.
	if t, err := http1123(s); err == nil {
		return t.Sub(now).Seconds(), true
	}
	return 0, false
}

func http1123(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC1123, time.RFC1123Z, time.RFC850, time.ANSIC} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("not an HTTP-date: %q", s)
}

// opencodeResetTime reads an absolute reset instant: RFC3339, or a unix
// timestamp in seconds or milliseconds (disambiguated by magnitude).
func opencodeResetTime(raw json.RawMessage, now time.Time) (time.Time, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t, true
		}
		if t, err := http1123(s); err == nil {
			return t, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return unixish(f), true
		}
		return time.Time{}, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return time.Time{}, false
	}
	if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return time.Time{}, false
	}
	return unixish(f), true
}

// unixish reads a numeric epoch as milliseconds when it is too large to be a
// plausible second-precision timestamp.
func unixish(f float64) time.Time {
	const millisThreshold = 1e11 // ~year 5138 in seconds; anything above is millis
	if f >= millisThreshold {
		return time.UnixMilli(int64(f)).UTC()
	}
	return time.Unix(int64(f), 0).UTC()
}

// clampOpencodeBackoff keeps a provider-supplied instant inside a sane band:
// a value in the past (clock skew, an already-elapsed reset) becomes a short
// pause rather than "retry immediately and hammer the provider", and an
// absurdly distant one is capped.
func clampOpencodeBackoff(now, at time.Time) time.Time {
	if !at.After(now) {
		return now.Add(defaultOpencodeTransientBackoff)
	}
	if max := now.Add(maxOpencodeBackoff); at.After(max) {
		return max
	}
	return at
}

// describe renders a one-line, note-safe summary of the failure. The
// provider-supplied message is untrusted free text (it has been observed to
// embed response bodies and credentials), so it is passed through the
// conversation package's sanitizer before it reaches a card note.
func (d opencodeErrorDecision) describe(sanitize func(string) string) string {
	var sb strings.Builder
	name := strings.TrimSpace(d.err.Name)
	if name == "" {
		name = "provider error"
	}
	sb.WriteString(name)
	if d.err.ProviderID != "" || d.err.ModelID != "" {
		fmt.Fprintf(&sb, " (%s/%s)", d.err.ProviderID, d.err.ModelID)
	}
	if d.err.StatusCode != nil {
		fmt.Fprintf(&sb, " status=%d", *d.err.StatusCode)
	}
	if msg := strings.TrimSpace(sanitize(d.err.Message)); msg != "" {
		sb.WriteString(": " + msg)
	}
	return sb.String()
}
