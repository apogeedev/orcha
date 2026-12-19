package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeCreds(t *testing.T, dir, token string) string {
	t.Helper()
	path := filepath.Join(dir, ".credentials.json")
	body := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q}}`, token)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	return path
}

// newFetcher wires a UsageFetcher against a test server.
func newFetcher(srvURL, credPath string, ttl time.Duration) *UsageFetcher {
	f := NewUsageFetcher(credPath, ttl)
	f.endpoint = srvURL
	return f
}

func TestUsageFetcher_CacheHitWithinTTL(t *testing.T) {
	t.Parallel()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":12.7},"seven_day":{"utilization":47.2}}`))
	}))
	defer srv.Close()

	credPath := writeCreds(t, t.TempDir(), "tok")
	f := newFetcher(srv.URL, credPath, time.Hour)

	got1, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	got2, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if !got1.FetchedAt.Equal(got2.FetchedAt) {
		t.Errorf("cache hit: fetchedAt changed (%v vs %v)", got1.FetchedAt, got2.FetchedAt)
	}
	if got1.FiveHour == nil || *got1.FiveHour != 13 || got1.SevenDay != 47 {
		t.Errorf("rounded = (%v,%d), want (13,47)", derefInt(got1.FiveHour), got1.SevenDay)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("upstream calls = %d, want 1", n)
	}
}

func TestUsageFetcher_RefetchAfterTTL(t *testing.T) {
	t.Parallel()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":1},"seven_day":{"utilization":2}}`))
	}))
	defer srv.Close()

	credPath := writeCreds(t, t.TempDir(), "tok")
	f := newFetcher(srv.URL, credPath, time.Millisecond)

	if _, err := f.Get(context.Background()); err != nil {
		t.Fatalf("first Get: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := f.Get(context.Background()); err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Errorf("upstream calls = %d, want 2", n)
	}
}

func TestUsageFetcher_MissingCredFile(t *testing.T) {
	// Don't run in parallel: on darwin we override the keychain fallback so
	// this case still produces an error (file missing AND keychain missing).
	prev := keychainReader
	t.Cleanup(func() { keychainReader = prev })
	keychainReader = func() ([]byte, error) {
		return nil, fmt.Errorf("no keychain entry")
	}
	f := NewUsageFetcher(filepath.Join(t.TempDir(), "missing.json"), time.Minute)
	_, err := f.Get(context.Background())
	if err == nil {
		t.Fatalf("expected error for missing cred file")
	}
}

func TestUsageFetcher_KeychainFallbackOnDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("keychain fallback is darwin-only")
	}
	// Don't run in parallel: this test swaps the package-level keychainReader.
	prev := keychainReader
	t.Cleanup(func() { keychainReader = prev })
	keychainReader = func() ([]byte, error) {
		return []byte(`{"claudeAiOauth":{"accessToken":"kc-tok"}}`), nil
	}

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":1},"seven_day":{"utilization":2}}`))
	}))
	defer srv.Close()

	// Point at a path that does not exist so the file read fails with
	// os.ErrNotExist and the keychain fallback kicks in.
	f := newFetcher(srv.URL, filepath.Join(t.TempDir(), "missing.json"), time.Minute)
	if _, err := f.Get(context.Background()); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotAuth != "Bearer kc-tok" {
		t.Errorf("Authorization = %q, want Bearer kc-tok", gotAuth)
	}
}

func TestUsageFetcher_UpstreamNon2xx(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad token"))
	}))
	defer srv.Close()

	credPath := writeCreds(t, t.TempDir(), "tok")
	f := newFetcher(srv.URL, credPath, time.Minute)

	_, err := f.Get(context.Background())
	if err == nil {
		t.Fatalf("expected upstream error")
	}
	if !strings.Contains(err.Error(), "/login") {
		t.Errorf("error = %v, want it to contain /login hint", err)
	}
}

func TestUsageFetcher_ParseAndRound(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify the auth + beta headers are sent.
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("anthropic-beta"); got != usageBetaHeader {
			t.Errorf("anthropic-beta = %q", got)
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":12.7},"seven_day":{"utilization":47.2}}`))
	}))
	defer srv.Close()

	credPath := writeCreds(t, t.TempDir(), "tok")
	f := newFetcher(srv.URL, credPath, time.Minute)

	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHour == nil || *got.FiveHour != 13 || got.SevenDay != 47 {
		t.Errorf("rounded = (%v,%d), want (13,47)", derefInt(got.FiveHour), got.SevenDay)
	}
}

func writeCodexCreds(t *testing.T, dir, token string) string {
	t.Helper()
	path := filepath.Join(dir, "auth.json")
	body := fmt.Sprintf(`{"tokens":{"access_token":%q}}`, token)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write codex creds: %v", err)
	}
	return path
}

func newCodexFetcher(srvURL, credPath string, ttl time.Duration) *CodexUsageFetcher {
	f := NewCodexUsageFetcher(credPath, ttl)
	f.endpoint = srvURL
	return f
}

func TestUsageHandler_BothProvidersSucceed(t *testing.T) {
	t.Parallel()
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":10},"seven_day":{"utilization":26}}`))
	}))
	defer claudeSrv.Close()
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":15},"secondary_window":{"used_percent":50}}}`))
	}))
	defer codexSrv.Close()

	cf := newFetcher(claudeSrv.URL, writeCreds(t, t.TempDir(), "tok"), time.Minute)
	xf := newCodexFetcher(codexSrv.URL, writeCodexCreds(t, t.TempDir(), "ctok"), time.Minute)

	rr := httptest.NewRecorder()
	UsageHandler(cf, xf, nil).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/usage", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	var resp CombinedUsageResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rr.Body.String())
	}
	if resp.Claude == nil || resp.Claude.FiveHour == nil || *resp.Claude.FiveHour != 10 || resp.Claude.SevenDay != 26 {
		t.Errorf("claude = %+v", resp.Claude)
	}
	if resp.Codex == nil || resp.Codex.FiveHour == nil || *resp.Codex.FiveHour != 15 || resp.Codex.SevenDay != 50 {
		t.Errorf("codex = %+v", resp.Codex)
	}
	if resp.ClaudeError != "" || resp.CodexError != "" {
		t.Errorf("errors set: claude=%q codex=%q", resp.ClaudeError, resp.CodexError)
	}
	assertPercentRange(t, resp)
}

func TestUsageHandler_CodexFailsClaudeSucceeds(t *testing.T) {
	t.Parallel()
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":3},"seven_day":{"utilization":4}}`))
	}))
	defer claudeSrv.Close()
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer codexSrv.Close()

	cf := newFetcher(claudeSrv.URL, writeCreds(t, t.TempDir(), "tok"), time.Minute)
	xf := newCodexFetcher(codexSrv.URL, writeCodexCreds(t, t.TempDir(), "ctok"), time.Minute)

	rr := httptest.NewRecorder()
	UsageHandler(cf, xf, nil).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/usage", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	var resp CombinedUsageResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Claude == nil {
		t.Errorf("claude expected non-nil")
	}
	if resp.Codex != nil {
		t.Errorf("codex expected nil, got %+v", resp.Codex)
	}
	if resp.CodexError == "" {
		t.Errorf("codexError expected non-empty")
	}
	assertPercentRange(t, resp)
}

func TestUsageHandler_BothFailReturns200(t *testing.T) {
	// Don't run in parallel: overrides keychain fallback for the Claude path.
	prev := keychainReader
	t.Cleanup(func() { keychainReader = prev })
	keychainReader = func() ([]byte, error) {
		return nil, fmt.Errorf("no keychain entry")
	}
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer claudeSrv.Close()
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer codexSrv.Close()

	// Both fetchers point at non-existent credential files so both error
	// before reaching the (also-failing) upstreams.
	cf := newFetcher(claudeSrv.URL, filepath.Join(t.TempDir(), "missing-claude.json"), time.Minute)
	xf := newCodexFetcher(codexSrv.URL, filepath.Join(t.TempDir(), "missing-codex.json"), time.Minute)

	rr := httptest.NewRecorder()
	UsageHandler(cf, xf, nil).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/usage", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var resp CombinedUsageResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Claude != nil || resp.Codex != nil {
		t.Errorf("expected both nil, got claude=%+v codex=%+v", resp.Claude, resp.Codex)
	}
	if resp.ClaudeError == "" || resp.CodexError == "" {
		t.Errorf("expected both errors set")
	}
}

func TestUsageHandler_HTTP200EvenWhenBothUpstreams500(t *testing.T) {
	// Don't run in parallel: shares the keychain override path with the
	// previous test; not strictly required but keeps t-state simple.
	prev := keychainReader
	t.Cleanup(func() { keychainReader = prev })
	keychainReader = func() ([]byte, error) {
		return nil, fmt.Errorf("no keychain entry")
	}
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer claudeSrv.Close()
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer codexSrv.Close()

	// Real credentials so we actually reach the upstream and observe the 500.
	cf := newFetcher(claudeSrv.URL, writeCreds(t, t.TempDir(), "tok"), time.Minute)
	xf := newCodexFetcher(codexSrv.URL, writeCodexCreds(t, t.TempDir(), "ctok"), time.Minute)

	rr := httptest.NewRecorder()
	UsageHandler(cf, xf, nil).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/usage", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
}

// TestUsageHandler_NoWarnLogOnCredentialFailure asserts that a missing-credentials
// error does not produce a WARN log line (acceptance criterion: errors surface only
// in the JSON response body, not in daemon log output).
func TestUsageHandler_NoWarnLogOnCredentialFailure(t *testing.T) {
	prev := keychainReader
	t.Cleanup(func() { keychainReader = prev })
	keychainReader = func() ([]byte, error) { return nil, fmt.Errorf("no keychain entry") }

	cf := newFetcher("http://127.0.0.1:0", filepath.Join(t.TempDir(), "missing-claude.json"), time.Minute)
	xf := newCodexFetcher("http://127.0.0.1:0", filepath.Join(t.TempDir(), "missing-codex.json"), time.Minute)

	var warnSeen atomic.Bool
	h := &warnCapture{fn: func() { warnSeen.Store(true) }}
	logger := slog.New(h)

	rr := httptest.NewRecorder()
	UsageHandler(cf, xf, logger).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/usage", nil))

	if warnSeen.Load() {
		t.Error("WARN log emitted on credential failure; expected silence")
	}
	var resp CombinedUsageResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.ClaudeError == "" || resp.CodexError == "" {
		t.Errorf("expected both error fields set in JSON response, got claude=%q codex=%q", resp.ClaudeError, resp.CodexError)
	}
}

// warnCapture is a minimal slog.Handler that fires fn on any WARN-or-above record.
type warnCapture struct{ fn func() }

func (w *warnCapture) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}
func (w *warnCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		w.fn()
	}
	return nil
}
func (w *warnCapture) WithAttrs(_ []slog.Attr) slog.Handler { return w }
func (w *warnCapture) WithGroup(_ string) slog.Handler      { return w }

func assertPercentRange(t *testing.T, r CombinedUsageResponse) {
	t.Helper()
	for _, p := range []*providerUsage{r.Claude, r.Codex} {
		if p == nil {
			continue
		}
		if (p.FiveHour != nil && (*p.FiveHour < 0 || *p.FiveHour > 100)) || p.SevenDay < 0 || p.SevenDay > 100 {
			t.Errorf("percent out of range: %+v", p)
		}
	}
}

func TestUsageFetcher_ParseResetTimestamps(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":12.7,"resets_at":"2026-12-19T21:45:00+02:00"},"seven_day":{"utilization":47.2,"resets_at":"2026-12-26T14:30:00.123456Z"}}`))
	}))
	defer srv.Close()

	credPath := writeCreds(t, t.TempDir(), "tok")
	f := newFetcher(srv.URL, credPath, time.Minute)

	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHourResetsAt != "2026-12-19T19:45:00Z" {
		t.Errorf("FiveHourResetsAt = %q, want 2026-12-19T19:45:00Z", got.FiveHourResetsAt)
	}
	if got.SevenDayResetsAt != "2026-12-26T14:30:00Z" {
		t.Errorf("SevenDayResetsAt = %q, want 2026-12-26T14:30:00Z", got.SevenDayResetsAt)
	}
}

func TestUsageFetcher_MalformedResetMetadataUnavailable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{name: "missing", body: `{"five_hour":{"utilization":12},"seven_day":{"utilization":47}}`},
		{name: "null", body: `{"five_hour":{"utilization":12,"resets_at":null},"seven_day":{"utilization":47,"resets_at":null}}`},
		{name: "wrong type", body: `{"five_hour":{"utilization":12,"resets_at":12345},"seven_day":{"utilization":47,"resets_at":{"bad":true}}}`},
		{name: "not a timestamp", body: `{"five_hour":{"utilization":12,"resets_at":"tomorrow"},"seven_day":{"utilization":47,"resets_at":""}}`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			f := newFetcher(srv.URL, writeCreds(t, t.TempDir(), "tok"), time.Minute)
			got, err := f.Get(context.Background())
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.FiveHour == nil || *got.FiveHour != 12 || got.SevenDay != 47 {
				t.Errorf("percentages = (%v,%d), want (12,47)", derefInt(got.FiveHour), got.SevenDay)
			}
			if got.FiveHourResetsAt != "" || got.SevenDayResetsAt != "" {
				t.Errorf("resets = (%q,%q), want empty", got.FiveHourResetsAt, got.SevenDayResetsAt)
			}
		})
	}
}

func TestUsageHandler_ReturnsResetTimestamps(t *testing.T) {
	t.Parallel()
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":10,"resets_at":"2026-12-19T21:45:00+02:00"},"seven_day":{"utilization":26,"resets_at":"2026-12-26T14:30:00Z"}}`))
	}))
	defer claudeSrv.Close()
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":15,"limit_window_seconds":18000,"reset_at":1797709500},"secondary_window":{"used_percent":50,"limit_window_seconds":604800,"reset_at":1798295400}}}`))
	}))
	defer codexSrv.Close()

	cf := newFetcher(claudeSrv.URL, writeCreds(t, t.TempDir(), "tok"), time.Minute)
	xf := newCodexFetcher(codexSrv.URL, writeCodexCreds(t, t.TempDir(), "ctok"), time.Minute)

	rr := httptest.NewRecorder()
	UsageHandler(cf, xf, nil).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/usage", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	var resp CombinedUsageResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, rr.Body.String())
	}
	if resp.Claude == nil || resp.Claude.FiveHourResetsAt != "2026-12-19T19:45:00Z" || resp.Claude.SevenDayResetsAt != "2026-12-26T14:30:00Z" {
		t.Errorf("claude resets = %+v", resp.Claude)
	}
	if resp.Codex == nil || resp.Codex.FiveHourResetsAt != "2026-12-19T19:45:00Z" || resp.Codex.SevenDayResetsAt != "2026-12-26T14:30:00Z" {
		t.Errorf("codex resets = %+v", resp.Codex)
	}
	if resp.Claude.FiveHour == nil || *resp.Claude.FiveHour != 10 || resp.Claude.SevenDay != 26 {
		t.Errorf("claude percentages = %+v", resp.Claude)
	}
	if resp.Codex.FiveHour == nil || *resp.Codex.FiveHour != 15 || resp.Codex.SevenDay != 50 {
		t.Errorf("codex percentages = %+v", resp.Codex)
	}
}
