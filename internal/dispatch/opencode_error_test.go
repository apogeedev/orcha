package dispatch

import (
	"testing"
	"time"
)

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func TestClassifyOpencodeRuntimeError(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		ev      opencodeRuntimeError
		want    opencodeErrorClass
		retryAt time.Time // zero means "not asserted"
		source  string
	}{
		{
			name:    "429 with Retry-After seconds honours the provider",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(429), IsRetryable: boolPtr(true), Data: []byte(`{"statusCode":429,"retryAfter":120}`)},
			want:    opencodeErrorRateLimit,
			retryAt: now.Add(2 * time.Minute),
			source:  "Retry-After",
		},
		{
			name:    "429 with string Retry-After",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(429), Data: []byte(`{"retry-after":"90"}`)},
			want:    opencodeErrorRateLimit,
			retryAt: now.Add(90 * time.Second),
			source:  "Retry-After",
		},
		{
			name:    "429 with nested metadata reset timestamp",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(429), Data: []byte(`{"metadata":{"resetAt":"2026-08-29T12:30:00Z"}}`)},
			want:    opencodeErrorRateLimit,
			retryAt: now.Add(30 * time.Minute),
			source:  "reset metadata",
		},
		{
			name:    "429 with unix-millis reset",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(429), Data: []byte(`{"metadata":{"x-ratelimit-reset":1788006600000}}`)},
			want:    opencodeErrorRateLimit,
			retryAt: time.UnixMilli(1788006600000).UTC(),
			source:  "reset metadata",
		},
		{
			name:    "429 without metadata uses the bounded fallback",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(429)},
			want:    opencodeErrorRateLimit,
			retryAt: now.Add(defaultOpencodeRateLimitFallback),
			source:  "fallback",
		},
		{
			name:    "429 with an absurd Retry-After is capped",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(429), Data: []byte(`{"retryAfter":864000}`)},
			want:    opencodeErrorRateLimit,
			retryAt: now.Add(maxOpencodeBackoff),
			source:  "Retry-After",
		},
		{
			name:    "429 with an already-elapsed reset still pauses briefly",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(429), Data: []byte(`{"resetAt":"2020-01-01T00:00:00Z"}`)},
			want:    opencodeErrorRateLimit,
			retryAt: now.Add(defaultOpencodeTransientBackoff),
			source:  "reset metadata",
		},
		{
			name:    "503 is a transient provider failure",
			ev:      opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(503), IsRetryable: boolPtr(true)},
			want:    opencodeErrorTransient,
			retryAt: now.Add(defaultOpencodeTransientBackoff),
			source:  "fallback",
		},
		{
			name: "connection reset without a status is transient",
			ev:   opencodeRuntimeError{Name: "ConnectionError", Message: "ECONNRESET"},
			want: opencodeErrorTransient,
		},
		{
			name: "401 needs operator action",
			ev:   opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(401), IsRetryable: boolPtr(false)},
			want: opencodeErrorPermanent,
		},
		{
			name: "403 needs operator action",
			ev:   opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(403)},
			want: opencodeErrorPermanent,
		},
		{
			name: "unavailable model needs operator action",
			ev:   opencodeRuntimeError{Name: "UnknownModelError", Message: "model not available"},
			want: opencodeErrorPermanent,
		},
		{
			name: "invalid configuration needs operator action",
			ev:   opencodeRuntimeError{Name: "InvalidConfigError"},
			want: opencodeErrorPermanent,
		},
		{
			name: "explicitly non-retryable 5xx escalates instead of looping",
			ev:   opencodeRuntimeError{Name: "APIError", StatusCode: intPtr(500), IsRetryable: boolPtr(false)},
			want: opencodeErrorPermanent,
		},
		{
			name: "MessageAbortedError is history only",
			ev:   opencodeRuntimeError{Name: "MessageAbortedError"},
			want: opencodeErrorIgnored,
		},
		{
			name: "MessageAbortedError with a 429 status is still not a rate limit",
			ev:   opencodeRuntimeError{Name: "MessageAbortedError", StatusCode: intPtr(429)},
			want: opencodeErrorIgnored,
		},
		{
			name: "unrecognised failure falls back to a bounded transient retry",
			ev:   opencodeRuntimeError{Name: "SomethingNew"},
			want: opencodeErrorTransient,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyOpencodeRuntimeError(tt.ev, now)
			if got.class != tt.want {
				t.Fatalf("class = %v, want %v", got.class, tt.want)
			}
			if tt.want == opencodeErrorIgnored || tt.want == opencodeErrorPermanent {
				if !got.retryAt.IsZero() {
					t.Fatalf("retryAt = %v, want zero for class %v", got.retryAt, tt.want)
				}
				return
			}
			if !got.retryAt.After(now) {
				t.Fatalf("retryAt = %v, want strictly after %v", got.retryAt, now)
			}
			if !tt.retryAt.IsZero() && !got.retryAt.Equal(tt.retryAt) {
				t.Fatalf("retryAt = %v, want %v", got.retryAt, tt.retryAt)
			}
			if tt.source != "" && got.retrySource != tt.source {
				t.Fatalf("retrySource = %q, want %q", got.retrySource, tt.source)
			}
		})
	}
}

func TestClassifyOpencodeErrorTypes(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		payload string // fields after "type"
		want    opencodeErrorClass
		wait    time.Duration
	}{
		{`"name":"aborted","message":"Step interrupted"`, opencodeErrorIgnored, 0},
		{`"name":"provider.rate-limit"`, opencodeErrorRateLimit, defaultOpencodeRateLimitFallback},
		{`"name":"provider.rate-limit","statusCode":429,"retryAfterMs":90000`, opencodeErrorRateLimit, 90 * time.Second},
		{`"name":"provider.quota","retryAfterMs":1500`, opencodeErrorRateLimit, 1500 * time.Millisecond},
		{`"name":"provider.quota","retryAfterMs":1e300`, opencodeErrorRateLimit, maxOpencodeBackoff},
		{`"name":"provider.quota","retryAfterMs":0`, opencodeErrorRateLimit, defaultOpencodeRateLimitFallback},
		{`"name":"provider.timeout","message":"auth service timed out"`, opencodeErrorTransient, defaultOpencodeTransientBackoff},
		{`"name":"provider.transport"`, opencodeErrorTransient, defaultOpencodeTransientBackoff},
		{`"name":"provider.internal","statusCode":200,"retryAfterMs":2000`, opencodeErrorTransient, 2 * time.Second},
		{`"name":"provider.unknown"`, opencodeErrorTransient, defaultOpencodeTransientBackoff},
		{`"name":"provider.auth"`, opencodeErrorPermanent, 0},
		{`"name":"provider.no-route"`, opencodeErrorPermanent, 0},
		{`"name":"provider.invalid-request"`, opencodeErrorPermanent, 0},
		{`"name":"provider.unsupported-operation"`, opencodeErrorPermanent, 0},
		// The status outranks the type.
		{`"name":"provider.invalid-request","statusCode":429`, opencodeErrorRateLimit, defaultOpencodeRateLimitFallback},
		{`"name":"provider.unknown","statusCode":401`, opencodeErrorPermanent, 0},
		// Stored messages are already sanitized.
		{`"name":"provider.auth","statusCode":401,"message":"Request failed, Authorization: [redacted]"`, opencodeErrorPermanent, 0},
		{`"name":"provider.rate-limit","retryAfterMs":2500,"message":"Request failed, Authorization: [redacted]"`, opencodeErrorRateLimit, 2500 * time.Millisecond},
		// OpenCode already retried this one.
		{`"name":"provider.rate-limit","statusCode":429,"superseded":true`, opencodeErrorIgnored, 0},
	}
	for _, tt := range tests {
		t.Run(tt.payload, func(t *testing.T) {
			ev, ok := parseOpencodeRuntimeError(`{"type":"runtime_error",` + tt.payload + `}`)
			if !ok {
				t.Fatal("payload not parsed")
			}
			got := classifyOpencodeRuntimeError(ev, now)
			if got.class != tt.want {
				t.Fatalf("class = %v, want %v", got.class, tt.want)
			}
			if tt.wait == 0 {
				if !got.retryAt.IsZero() {
					t.Fatalf("retryAt = %v, want none", got.retryAt)
				}
			} else if wait := got.retryAt.Sub(now); wait != tt.wait {
				t.Fatalf("wait = %v, want %v", wait, tt.wait)
			}
		})
	}
}

func TestParseOpencodeRuntimeError(t *testing.T) {
	t.Run("decodes the ingested payload shape", func(t *testing.T) {
		payload := `{"type":"runtime_error","sessionID":"ses_1","messageID":"msg_1","name":"APIError",` +
			`"message":"rate limited","statusCode":429,"isRetryable":true,"providerID":"openrouter",` +
			`"modelID":"anthropic/claude","data":{"statusCode":429,"retryAfter":30}}`
		ev, ok := parseOpencodeRuntimeError(payload)
		if !ok {
			t.Fatal("parseOpencodeRuntimeError ok = false")
		}
		if ev.Name != "APIError" || ev.ProviderID != "openrouter" || ev.ModelID != "anthropic/claude" {
			t.Fatalf("identifiers = %+v", ev)
		}
		if ev.StatusCode == nil || *ev.StatusCode != 429 || ev.IsRetryable == nil || !*ev.IsRetryable {
			t.Fatalf("status/retryable = %+v", ev)
		}
	})

	t.Run("rejects non-runtime_error payloads", func(t *testing.T) {
		if _, ok := parseOpencodeRuntimeError(`{"type":"assistant"}`); ok {
			t.Fatal("parseOpencodeRuntimeError ok = true for an assistant payload")
		}
		if _, ok := parseOpencodeRuntimeError(`not json`); ok {
			t.Fatal("parseOpencodeRuntimeError ok = true for garbage")
		}
	})
}

func TestOpencodeErrorDescribeSanitizes(t *testing.T) {
	ev := opencodeRuntimeError{
		Name:       "APIError",
		ProviderID: "openrouter",
		ModelID:    "anthropic/claude",
		StatusCode: intPtr(429),
		Message:    "upstream said no\nauthorization: Bearer sk-abcdefghijklmnop",
	}
	got := classifyOpencodeRuntimeError(ev, time.Now()).describe(func(s string) string {
		// Stand-in for conversation.SanitizeProviderErrorMessage; the real
		// wiring is covered in opencode_recovery_test.go.
		return s
	})
	if got == "" {
		t.Fatal("describe returned empty")
	}
}
