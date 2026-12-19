package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

const (
	codexUsageEndpoint    = "https://chatgpt.com/backend-api/wham/usage"
	codexUsageHTTPTimeout = 5 * time.Second

	// codexFiveHourCutoffSeconds separates the short ("5h") rate-limit window
	// from the long ("7d"/weekly) one. Confirmed live: the weekly window
	// reports limit_window_seconds=604800 (7 days); the 5h window is expected
	// to report ~18000 (5 hours). Any window under a day is treated as the
	// short window.
	codexFiveHourCutoffSeconds = int64(24 * 60 * 60)
)

// upstreamCodexWindow matches one rate-limit window in the
// chatgpt.com/backend-api/wham/usage response. The API returns used_percent
// directly (NOT remaining percent — do not invert). LimitWindowSeconds is the
// window's duration, used to classify it as the 5h or weekly window instead
// of trusting its primary/secondary position (confirmed live field name via
// direct curl: the weekly-only response has
// primary_window.limit_window_seconds=604800 and secondary_window=null).
type upstreamCodexWindow struct {
	UsedPercent        float64         `json:"used_percent"`
	LimitWindowSeconds *int64          `json:"limit_window_seconds"`
	ResetAt            json.RawMessage `json:"reset_at"`
}

// upstreamCodexUsage matches the relevant subset of the
// chatgpt.com/backend-api/wham/usage response. Either window may be absent
// (null) upstream, e.g. codex currently reports only the weekly window.
type upstreamCodexUsage struct {
	RateLimit struct {
		PrimaryWindow   *upstreamCodexWindow `json:"primary_window"`
		SecondaryWindow *upstreamCodexWindow `json:"secondary_window"`
	} `json:"rate_limit"`
}

// classifyCodexWindows maps upstream rate-limit windows to (fiveHour,
// sevenDay) percentages by classifying each window's actual duration rather
// than trusting its primary/secondary position. This makes the mapping
// self-correcting: if OpenAI restores the 5h window (in either JSON slot),
// it is classified into fiveHour with no code change. fiveHour is nil when
// no window classifies as the short (~5h) window.
//
// When neither window carries duration metadata at all, this falls back to
// the historic positional mapping (primary->5h, secondary->7d) so nothing
// crashes or silently regresses if the upstream field is renamed or removed.
func classifyCodexWindows(primary, secondary *upstreamCodexWindow) (fiveHour *int, sevenDay int) {
	fh, _, sd, _ := classifyCodexWindowsWithResets(primary, secondary)
	return fh, sd
}

// classifyCodexWindowsWithResets is classifyCodexWindows, also returning the
// reset timestamp paired with each classified window.
func classifyCodexWindowsWithResets(primary, secondary *upstreamCodexWindow) (fiveHour *int, fiveHourReset string, sevenDay int, sevenDayReset string) {
	type window struct {
		percent    float64
		seconds    int64
		hasSeconds bool
		reset      string
	}
	var windows []window
	if primary != nil {
		w := window{percent: primary.UsedPercent, reset: parseCodexReset(primary.ResetAt)}
		if primary.LimitWindowSeconds != nil {
			w.seconds, w.hasSeconds = *primary.LimitWindowSeconds, true
		}
		windows = append(windows, w)
	}
	if secondary != nil {
		w := window{percent: secondary.UsedPercent, reset: parseCodexReset(secondary.ResetAt)}
		if secondary.LimitWindowSeconds != nil {
			w.seconds, w.hasSeconds = *secondary.LimitWindowSeconds, true
		}
		windows = append(windows, w)
	}

	hasAnyDuration := false
	for _, w := range windows {
		if w.hasSeconds {
			hasAnyDuration = true
			break
		}
	}
	if !hasAnyDuration {
		if primary != nil {
			v := roundPercent(primary.UsedPercent)
			fiveHour = &v
			fiveHourReset = windows[0].reset
		}
		if secondary != nil {
			sevenDay = roundPercent(secondary.UsedPercent)
			sevenDayReset = windows[len(windows)-1].reset
		}
		return fiveHour, fiveHourReset, sevenDay, sevenDayReset
	}

	// Windows with known duration sort first (ascending by duration);
	// windows without duration metadata sort last, treated as long/weekly.
	sort.SliceStable(windows, func(i, j int) bool {
		wi, wj := windows[i], windows[j]
		if wi.hasSeconds != wj.hasSeconds {
			return wi.hasSeconds
		}
		return wi.seconds < wj.seconds
	})

	if len(windows) == 1 {
		w := windows[0]
		if w.hasSeconds && w.seconds < codexFiveHourCutoffSeconds {
			v := roundPercent(w.percent)
			fiveHour = &v
			fiveHourReset = w.reset
		} else {
			sevenDay = roundPercent(w.percent)
			sevenDayReset = w.reset
		}
		return fiveHour, fiveHourReset, sevenDay, sevenDayReset
	}

	shortest, longest := windows[0], windows[1]
	v := roundPercent(shortest.percent)
	fiveHour = &v
	fiveHourReset = shortest.reset
	sevenDay = roundPercent(longest.percent)
	sevenDayReset = longest.reset
	return fiveHour, fiveHourReset, sevenDay, sevenDayReset
}

// codexCredentialsFile is the on-disk shape of ~/.codex/auth.json. We accept
// either an OAuth-style nested access token under `tokens.access_token` or a
// top-level `OPENAI_API_KEY` fallback (matches CodexBar behavior).
type codexCredentialsFile struct {
	Tokens struct {
		AccessToken string `json:"access_token"`
	} `json:"tokens"`
	OpenAIAPIKey string `json:"OPENAI_API_KEY"`
}

// CodexUsageFetcher fetches Codex usage utilization from the OpenAI/ChatGPT
// wham/usage API and caches the result for TTL. Single-flight is enforced via
// a mutex (same shape as UsageFetcher).
type CodexUsageFetcher struct {
	client   *http.Client
	endpoint string
	credPath string
	ttl      time.Duration

	mu       sync.Mutex
	cached   UsageResponse
	cachedAt time.Time
	hasCache bool
}

// NewCodexUsageFetcher constructs a CodexUsageFetcher.
//
// credPath defaults to "$CODEX_HOME/auth.json" when CODEX_HOME is set, else
// "$HOME/.codex/auth.json". ttl defaults to DefaultUsageTTL when <= 0.
func NewCodexUsageFetcher(credPath string, ttl time.Duration) *CodexUsageFetcher {
	if credPath == "" {
		if codexHome := os.Getenv("CODEX_HOME"); codexHome != "" {
			credPath = codexHome + "/auth.json"
		} else if home, err := os.UserHomeDir(); err == nil {
			credPath = home + "/.codex/auth.json"
		}
	}
	if ttl <= 0 {
		ttl = DefaultUsageTTL
	}
	return &CodexUsageFetcher{
		client:   &http.Client{Timeout: codexUsageHTTPTimeout},
		endpoint: codexUsageEndpoint,
		credPath: credPath,
		ttl:      ttl,
	}
}

// Get returns a cached usage value when fresh, otherwise refetches under a
// mutex. The token is re-read from disk on every refetch.
func (u *CodexUsageFetcher) Get(ctx context.Context) (UsageResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.hasCache && time.Since(u.cachedAt) < u.ttl {
		return u.cached, nil
	}

	token, err := readCodexAccessToken(u.credPath)
	if err != nil {
		return UsageResponse{}, err
	}

	upstream, err := u.fetch(ctx, token)
	if err != nil {
		return UsageResponse{}, err
	}

	fiveHour, fiveHourReset, sevenDay, sevenDayReset := classifyCodexWindowsWithResets(upstream.RateLimit.PrimaryWindow, upstream.RateLimit.SecondaryWindow)
	resp := UsageResponse{
		FiveHour:         fiveHour,
		SevenDay:         sevenDay,
		FiveHourResetsAt: fiveHourReset,
		SevenDayResetsAt: sevenDayReset,
		FetchedAt:        time.Now().UTC(),
	}
	u.cached = resp
	u.cachedAt = time.Now()
	u.hasCache = true
	return resp, nil
}

func (u *CodexUsageFetcher) fetch(ctx context.Context, token string) (upstreamCodexUsage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.endpoint, nil)
	if err != nil {
		return upstreamCodexUsage{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := u.client.Do(req)
	if err != nil {
		return upstreamCodexUsage{}, fmt.Errorf("codex usage request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return upstreamCodexUsage{}, fmt.Errorf("read codex usage body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(body)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return upstreamCodexUsage{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}

	var parsed upstreamCodexUsage
	if err := json.Unmarshal(body, &parsed); err != nil {
		return upstreamCodexUsage{}, fmt.Errorf("parse codex usage body: %w", err)
	}
	return parsed, nil
}

func readCodexAccessToken(path string) (string, error) {
	if path == "" {
		return "", errors.New("codex usage: credentials path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read codex credentials: %w", err)
	}
	var creds codexCredentialsFile
	if err := json.Unmarshal(data, &creds); err != nil {
		return "", fmt.Errorf("parse codex credentials: %w", err)
	}
	if creds.Tokens.AccessToken != "" {
		return creds.Tokens.AccessToken, nil
	}
	if creds.OpenAIAPIKey != "" {
		return creds.OpenAIAPIKey, nil
	}
	return "", errors.New("codex usage: no access_token or OPENAI_API_KEY in auth.json")
}
