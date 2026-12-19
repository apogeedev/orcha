package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// macKeychainService is the keychain entry name Claude Code writes its OAuth
// credentials into on macOS. The dashboard is loopback-only, so reading this
// from the user's login keychain does not widen the trust boundary.
const macKeychainService = "Claude Code-credentials"

// keychainReader is overridable in tests. Returns the raw JSON blob that
// Claude Code stores under the macKeychainService entry (same shape as the
// on-disk .credentials.json file).
var keychainReader = readMacKeychainCredentials

// DefaultUsageTTL is the cache lifetime for the upstream Anthropic usage call.
// The dashboard polls /api/usage at the same cadence, so concurrent tabs share
// a single upstream fetch every TTL window.
const DefaultUsageTTL = 2 * time.Minute

const (
	usageEndpoint     = "https://api.anthropic.com/api/oauth/usage"
	usageBetaHeader   = "oauth-2025-04-20"
	usageHTTPTimeout  = 10 * time.Second
	usageAuthErrorMsg = "usage: claude OAuth token expired or rejected; run `claude /login` to re-authenticate"
)

// UsageResponse is the body returned by GET /api/usage on success. FiveHour
// is nil when the provider has no ~5h-duration rate-limit window (currently
// possible for codex; Claude always reports both windows).
type UsageResponse struct {
	FiveHour         *int      `json:"fiveHour"`
	SevenDay         int       `json:"sevenDay"`
	FiveHourResetsAt string    `json:"fiveHourResetsAt,omitempty"`
	SevenDayResetsAt string    `json:"sevenDayResetsAt,omitempty"`
	FetchedAt        time.Time `json:"fetchedAt"`
}

// upstreamUsage matches the relevant subset of the Anthropic OAuth usage API
// response.
type upstreamUsage struct {
	FiveHour struct {
		Utilization float64         `json:"utilization"`
		ResetsAt    json.RawMessage `json:"resets_at"`
	} `json:"five_hour"`
	SevenDay struct {
		Utilization float64         `json:"utilization"`
		ResetsAt    json.RawMessage `json:"resets_at"`
	} `json:"seven_day"`
}

// UsageFetcher fetches Claude usage utilization from the Anthropic OAuth API
// and caches the result for TTL. Concurrent callers share a single upstream
// fetch via the mutex (single-flight is "good enough" here since misses are
// rare and the call returns within seconds).
type UsageFetcher struct {
	client   *http.Client
	endpoint string
	store    credentialStore
	ttl      time.Duration

	mu       sync.Mutex
	cached   UsageResponse
	cachedAt time.Time
	hasCache bool
}

// NewUsageFetcher constructs a UsageFetcher.
//
// credPath defaults to "$HOME/.claude/.credentials.json" when empty. ttl
// defaults to DefaultUsageTTL when <= 0.
func NewUsageFetcher(credPath string, ttl time.Duration) *UsageFetcher {
	if credPath == "" {
		if home, err := os.UserHomeDir(); err == nil {
			credPath = home + "/.claude/.credentials.json"
		}
	}
	if ttl <= 0 {
		ttl = DefaultUsageTTL
	}
	return &UsageFetcher{
		client:   &http.Client{Timeout: usageHTTPTimeout},
		endpoint: usageEndpoint,
		store:    &adaptiveCredentialStore{path: credPath},
		ttl:      ttl,
	}
}

// httpStatusError is returned by fetch when the upstream returns a non-2xx status.
type httpStatusError struct {
	Status int
	Body   string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body)
}

// Get returns a cached usage value when fresh. On miss it reads Claude Code's
// current credentials and calls the upstream usage endpoint. It never refreshes
// Claude OAuth tokens because Claude Code owns the refresh-token rotation chain.
func (u *UsageFetcher) Get(ctx context.Context) (UsageResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.hasCache && time.Since(u.cachedAt) < u.ttl {
		return u.cached, nil
	}

	raw, err := u.store.Read()
	if err != nil {
		return UsageResponse{}, err
	}
	creds, err := readOAuth(raw)
	if err != nil {
		return UsageResponse{}, err
	}

	if creds.expired(time.Now(), 0) {
		return UsageResponse{}, errors.New(usageAuthErrorMsg)
	}

	upstream, err := u.fetch(ctx, creds.AccessToken)
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.Status == http.StatusUnauthorized {
			return UsageResponse{}, errors.New(usageAuthErrorMsg)
		}
		return UsageResponse{}, err
	}

	fiveHour := roundPercent(upstream.FiveHour.Utilization)
	resp := UsageResponse{
		FiveHour:         &fiveHour,
		SevenDay:         roundPercent(upstream.SevenDay.Utilization),
		FiveHourResetsAt: parseClaudeReset(upstream.FiveHour.ResetsAt),
		SevenDayResetsAt: parseClaudeReset(upstream.SevenDay.ResetsAt),
		FetchedAt:        time.Now().UTC(),
	}
	u.cached = resp
	u.cachedAt = time.Now()
	u.hasCache = true
	return resp, nil
}

func (u *UsageFetcher) fetch(ctx context.Context, token string) (upstreamUsage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.endpoint, nil)
	if err != nil {
		return upstreamUsage{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", usageBetaHeader)

	resp, err := u.client.Do(req)
	if err != nil {
		return upstreamUsage{}, fmt.Errorf("usage request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return upstreamUsage{}, fmt.Errorf("read usage body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(body)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return upstreamUsage{}, &httpStatusError{Status: resp.StatusCode, Body: snippet}
	}

	var parsed upstreamUsage
	if err := json.Unmarshal(body, &parsed); err != nil {
		return upstreamUsage{}, fmt.Errorf("parse usage body: %w", err)
	}
	return parsed, nil
}

// readMacKeychainCredentials shells out to `security find-generic-password`
// to retrieve the JSON blob Claude Code stored under macKeychainService.
// Output is the same shape as ~/.claude/.credentials.json on Linux.
func readMacKeychainCredentials() ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("keychain reader: not darwin")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "security", "find-generic-password", "-s", macKeychainService, "-w")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("security: %s", string(ee.Stderr))
		}
		return nil, fmt.Errorf("security: %w", err)
	}
	return out, nil
}

// parseClaudeReset decodes an upstream resets_at value that is expected to be
// an RFC 3339 timestamp string. Missing, null, or malformed values yield the
// empty string (unavailable) without failing the usage response.
func parseClaudeReset(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || strings.TrimSpace(s) == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ""
	}
	return formatResetTime(t)
}

func formatResetTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// parseCodexReset decodes an upstream reset_at value that is expected to be
// Unix seconds. Missing, null, or malformed values yield the empty string
// (unavailable) without failing the usage response.
func parseCodexReset(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var secs int64
	if err := json.Unmarshal(raw, &secs); err != nil {
		return ""
	}
	return formatResetTime(time.Unix(secs, 0))
}

func roundPercent(v float64) int {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 100 {
		v = 100
	}
	return int(math.Round(v))
}

// providerUsage is the per-provider sub-shape returned by the combined
// /api/usage handler. FiveHour serializes as null when the provider has no
// ~5h-duration rate-limit window.
type providerUsage struct {
	FiveHour         *int   `json:"fiveHour"`
	SevenDay         int    `json:"sevenDay"`
	FiveHourResetsAt string `json:"fiveHourResetsAt,omitempty"`
	SevenDayResetsAt string `json:"sevenDayResetsAt,omitempty"`
}

// CombinedUsageResponse is the body returned by GET /api/usage. Either
// provider may be null when its fetch fails or its credentials are absent;
// the dashboard hides the chip entirely when both are null.
type CombinedUsageResponse struct {
	Claude      *providerUsage `json:"claude"`
	Codex       *providerUsage `json:"codex"`
	FetchedAt   time.Time      `json:"fetchedAt"`
	ClaudeError string         `json:"claudeError,omitempty"`
	CodexError  string         `json:"codexError,omitempty"`
}

// UsageHandler serves GET /api/usage. The handler always returns HTTP 200 so
// the dashboard can degrade gracefully on machines without Claude/Codex
// credentials. Per-provider failures surface as a null body field plus a
// non-empty *Error field.
//
// Both fetchers run in parallel. Either argument may be nil; in that case the
// corresponding provider is reported as null with an explanatory error.
func UsageHandler(claude *UsageFetcher, codex *CodexUsageFetcher, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		var (
			wg         sync.WaitGroup
			claudeResp UsageResponse
			codexResp  UsageResponse
			claudeErr  error
			codexErr   error
		)

		wg.Add(2)
		go func() {
			defer wg.Done()
			if claude == nil {
				claudeErr = errors.New("claude usage fetcher not configured")
				return
			}
			claudeResp, claudeErr = claude.Get(r.Context())
		}()
		go func() {
			defer wg.Done()
			if codex == nil {
				codexErr = errors.New("codex usage fetcher not configured")
				return
			}
			codexResp, codexErr = codex.Get(r.Context())
		}()
		wg.Wait()

		out := CombinedUsageResponse{FetchedAt: time.Now().UTC()}
		if claudeErr != nil {
			out.ClaudeError = claudeErr.Error()
		} else {
			out.Claude = &providerUsage{
				FiveHour:         claudeResp.FiveHour,
				SevenDay:         claudeResp.SevenDay,
				FiveHourResetsAt: claudeResp.FiveHourResetsAt,
				SevenDayResetsAt: claudeResp.SevenDayResetsAt,
			}
			if !claudeResp.FetchedAt.IsZero() {
				out.FetchedAt = claudeResp.FetchedAt
			}
		}
		if codexErr != nil {
			out.CodexError = codexErr.Error()
		} else {
			out.Codex = &providerUsage{
				FiveHour:         codexResp.FiveHour,
				SevenDay:         codexResp.SevenDay,
				FiveHourResetsAt: codexResp.FiveHourResetsAt,
				SevenDayResetsAt: codexResp.SevenDayResetsAt,
			}
		}

		_ = json.NewEncoder(w).Encode(out)
	})
}
