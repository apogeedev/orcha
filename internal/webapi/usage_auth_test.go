package webapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeFullCreds(t *testing.T, dir string, c claudeOAuth, extras map[string]any) string {
	t.Helper()
	top := map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":  c.AccessToken,
			"refreshToken": c.RefreshToken,
			"expiresAt":    c.ExpiresAt,
			"scopes":       c.Scopes,
		},
	}
	for k, v := range extras {
		top[k] = v
	}
	body, err := json.Marshal(top)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	path := filepath.Join(dir, ".credentials.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}
	return path
}

func TestUsageFetcher_ExpiredTokenSkipsPoll(t *testing.T) {
	t.Parallel()

	var usageCalls int32
	usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&usageCalls, 1)
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":5},"seven_day":{"utilization":10}}`))
	}))
	defer usageSrv.Close()

	expired := time.Now().Add(-1 * time.Hour).UnixMilli()
	path := writeFullCreds(t, t.TempDir(), claudeOAuth{
		AccessToken:  "old-at",
		RefreshToken: "rt-secret-do-not-leak",
		ExpiresAt:    expired,
	}, map[string]any{"someOtherField": "keep-me"})

	f := NewUsageFetcher(path, time.Minute)
	f.endpoint = usageSrv.URL

	_, err := f.Get(context.Background())
	if err == nil {
		t.Fatalf("expected expired token error")
	}
	if !strings.Contains(err.Error(), "/login") {
		t.Errorf("error = %q, want it to mention /login", err.Error())
	}
	if strings.Contains(err.Error(), "old-at") || strings.Contains(err.Error(), "rt-secret-do-not-leak") {
		t.Errorf("error leaked token material: %q", err.Error())
	}
	if n := atomic.LoadInt32(&usageCalls); n != 0 {
		t.Errorf("usage calls = %d, want 0", n)
	}

	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(persisted, &top); err != nil {
		t.Fatalf("parse persisted: %v", err)
	}
	if got := string(top["someOtherField"]); got != `"keep-me"` {
		t.Errorf("unrelated top-level field changed: %s", got)
	}
	creds, err := readOAuth(persisted)
	if err != nil {
		t.Fatalf("readOAuth: %v", err)
	}
	if creds.AccessToken != "old-at" || creds.RefreshToken != "rt-secret-do-not-leak" {
		t.Errorf("credentials were modified: %+v", creds)
	}
}

func TestUsageFetcher_UnauthorizedDoesNotRefreshOrRetry(t *testing.T) {
	t.Parallel()

	var usageCalls int32
	usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&usageCalls, 1)
		if n > 1 {
			t.Errorf("unexpected retry %d", n)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer old-at" {
			t.Errorf("auth = %q, want Bearer old-at", auth)
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Invalid authentication credentials old-at rt-secret-do-not-leak"))
	}))
	defer usageSrv.Close()

	future := time.Now().Add(24 * time.Hour).UnixMilli()
	path := writeFullCreds(t, t.TempDir(), claudeOAuth{
		AccessToken:  "old-at",
		RefreshToken: "rt-secret-do-not-leak",
		ExpiresAt:    future,
	}, nil)

	f := NewUsageFetcher(path, time.Minute)
	f.endpoint = usageSrv.URL

	_, err := f.Get(context.Background())
	if err == nil {
		t.Fatalf("expected unauthorized error")
	}
	if !strings.Contains(err.Error(), "/login") {
		t.Errorf("error = %q, want it to mention /login", err.Error())
	}
	for _, secret := range []string{"old-at", "rt-secret-do-not-leak"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("secret %q leaked in error %q", secret, err.Error())
		}
	}
	if n := atomic.LoadInt32(&usageCalls); n != 1 {
		t.Errorf("usage calls = %d, want 1", n)
	}
}

func TestUsageHandler_ClaudeAuthFailureReturnsNull(t *testing.T) {
	t.Parallel()

	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Invalid authentication credentials old-at rt-secret-do-not-leak"))
	}))
	defer claudeSrv.Close()
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":7},"secondary_window":{"used_percent":11}}}`))
	}))
	defer codexSrv.Close()

	future := time.Now().Add(24 * time.Hour).UnixMilli()
	cf := NewUsageFetcher(writeFullCreds(t, t.TempDir(), claudeOAuth{
		AccessToken:  "old-at",
		RefreshToken: "rt-secret-do-not-leak",
		ExpiresAt:    future,
	}, nil), time.Minute)
	cf.endpoint = claudeSrv.URL
	xf := newCodexFetcher(codexSrv.URL, writeCodexCreds(t, t.TempDir(), "ctok"), time.Minute)

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	rr := httptest.NewRecorder()
	UsageHandler(cf, xf, logger).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/usage", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var resp CombinedUsageResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Claude != nil {
		t.Errorf("claude expected nil")
	}
	if resp.ClaudeError == "" || !strings.Contains(resp.ClaudeError, "/login") {
		t.Errorf("claudeError = %q, want /login hint", resp.ClaudeError)
	}
	if resp.Codex == nil || resp.Codex.FiveHour == nil || *resp.Codex.FiveHour != 7 || resp.Codex.SevenDay != 11 {
		t.Errorf("codex = %+v, want unaffected", resp.Codex)
	}

	combined := logBuf.String() + " " + rr.Body.String()
	for _, secret := range []string{"rt-secret-do-not-leak", "old-at"} {
		if strings.Contains(combined, secret) {
			t.Errorf("secret %q leaked into logs/response", secret)
		}
	}
}

func TestClaudeOAuth_Expired(t *testing.T) {
	t.Parallel()
	now := time.Now()
	cases := []struct {
		name    string
		creds   claudeOAuth
		leeway  time.Duration
		expired bool
	}{
		{"unset returns false", claudeOAuth{ExpiresAt: 0}, time.Minute, false},
		{"future no leeway", claudeOAuth{ExpiresAt: now.Add(time.Hour).UnixMilli()}, 0, false},
		{"past no leeway", claudeOAuth{ExpiresAt: now.Add(-time.Second).UnixMilli()}, 0, true},
		{"near future within leeway", claudeOAuth{ExpiresAt: now.Add(30 * time.Second).UnixMilli()}, time.Minute, true},
		{"far future beyond leeway", claudeOAuth{ExpiresAt: now.Add(2 * time.Hour).UnixMilli()}, time.Minute, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.creds.expired(now, tc.leeway); got != tc.expired {
				t.Errorf("expired = %v, want %v", got, tc.expired)
			}
		})
	}
}
