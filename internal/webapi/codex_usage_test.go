package webapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodexUsageFetcher_CacheHitWithinTTL(t *testing.T) {
	t.Parallel()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":12.7},"secondary_window":{"used_percent":47.2}}}`))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "tok")
	f := newCodexFetcher(srv.URL, credPath, time.Hour)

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
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("upstream calls = %d, want 1", n)
	}
}

func TestCodexUsageFetcher_RefetchAfterTTL(t *testing.T) {
	t.Parallel()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":1},"secondary_window":{"used_percent":2}}}`))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "tok")
	f := newCodexFetcher(srv.URL, credPath, time.Millisecond)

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

func TestCodexUsageFetcher_MissingAuthFile(t *testing.T) {
	t.Parallel()
	f := NewCodexUsageFetcher(filepath.Join(t.TempDir(), "missing.json"), time.Minute)
	if _, err := f.Get(context.Background()); err == nil {
		t.Fatalf("expected error for missing auth.json")
	}
}

func TestCodexUsageFetcher_UpstreamNon2xx(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad token"))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "tok")
	f := newCodexFetcher(srv.URL, credPath, time.Minute)

	_, err := f.Get(context.Background())
	if err == nil {
		t.Fatalf("expected upstream error")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error = %v, want it to contain status 401", err)
	}
}

func TestCodexUsageFetcher_ParseAndRound(t *testing.T) {
	t.Parallel()
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":12.7,"limit_window_seconds":18000},"secondary_window":{"used_percent":47.2,"limit_window_seconds":604800}}}`))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "tok")
	f := newCodexFetcher(srv.URL, credPath, time.Minute)

	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHour == nil || *got.FiveHour != 13 || got.SevenDay != 47 {
		t.Errorf("rounded = (%v,%d), want (13,47)", derefInt(got.FiveHour), got.SevenDay)
	}
	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization = %q, want Bearer tok", gotAuth)
	}
}

// derefInt formats a nullable int for test error messages.
func derefInt(v *int) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprintf("%d", *v)
}

func TestCodexUsageFetcher_WeeklyOnly_FiveHourAbsent(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":11.3,"limit_window_seconds":604800},"secondary_window":null}}`))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "tok")
	f := newCodexFetcher(srv.URL, credPath, time.Minute)

	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHour != nil {
		t.Errorf("FiveHour = %v, want nil (absent)", derefInt(got.FiveHour))
	}
	if got.SevenDay != 11 {
		t.Errorf("SevenDay = %d, want 11", got.SevenDay)
	}
}

func TestCodexUsageFetcher_ShortWindowEmpty_FiveHourAbsent(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":9,"limit_window_seconds":604800}}}`))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "tok")
	f := newCodexFetcher(srv.URL, credPath, time.Minute)

	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHour != nil {
		t.Errorf("FiveHour = %v, want nil (absent)", derefInt(got.FiveHour))
	}
	if got.SevenDay != 9 {
		t.Errorf("SevenDay = %d, want 9", got.SevenDay)
	}
}

func TestCodexUsageFetcher_BothWindows_OrderIndependent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
	}{
		{
			name: "primary is 5h, secondary is weekly",
			body: `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":60,"limit_window_seconds":604800}}}`,
		},
		{
			name: "primary is weekly, secondary is 5h",
			body: `{"rate_limit":{"primary_window":{"used_percent":60,"limit_window_seconds":604800},"secondary_window":{"used_percent":20,"limit_window_seconds":18000}}}`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			credPath := writeCodexCreds(t, t.TempDir(), "tok")
			f := newCodexFetcher(srv.URL, credPath, time.Minute)

			got, err := f.Get(context.Background())
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.FiveHour == nil || *got.FiveHour != 20 {
				t.Errorf("FiveHour = %v, want 20", derefInt(got.FiveHour))
			}
			if got.SevenDay != 60 {
				t.Errorf("SevenDay = %d, want 60", got.SevenDay)
			}
		})
	}
}

func TestCodexUsageFetcher_NoDurationMetadata_FallsBackPositional(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":12.7},"secondary_window":{"used_percent":47.2}}}`))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "tok")
	f := newCodexFetcher(srv.URL, credPath, time.Minute)

	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHour == nil || *got.FiveHour != 13 || got.SevenDay != 47 {
		t.Errorf("rounded = (%v,%d), want (13,47)", derefInt(got.FiveHour), got.SevenDay)
	}
}

func TestCodexUsageFetcher_OpenAIAPIKeyFallback(t *testing.T) {
	t.Parallel()
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":1},"secondary_window":{"used_percent":2}}}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, []byte(`{"OPENAI_API_KEY":"sk-fallback"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	f := newCodexFetcher(srv.URL, path, time.Minute)

	if _, err := f.Get(context.Background()); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotAuth != "Bearer sk-fallback" {
		t.Errorf("Authorization = %q, want Bearer sk-fallback", gotAuth)
	}
}

func TestCodexUsageFetcher_AuthHeaderSent(t *testing.T) {
	t.Parallel()
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":0},"secondary_window":{"used_percent":0}}}`))
	}))
	defer srv.Close()

	credPath := writeCodexCreds(t, t.TempDir(), "secret-token")
	f := newCodexFetcher(srv.URL, credPath, time.Minute)
	if _, err := f.Get(context.Background()); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Errorf("Authorization = %q", gotAuth)
	}
}

func TestCodexUsageFetcher_WeeklyOnly_OnlySevenDayReset(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":11.3,"limit_window_seconds":604800,"reset_at":1798296300},"secondary_window":null}}`))
	}))
	defer srv.Close()

	f := newCodexFetcher(srv.URL, writeCodexCreds(t, t.TempDir(), "tok"), time.Minute)
	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHour != nil {
		t.Errorf("FiveHour = %v, want nil", derefInt(got.FiveHour))
	}
	if got.FiveHourResetsAt != "" {
		t.Errorf("FiveHourResetsAt = %q, want empty", got.FiveHourResetsAt)
	}
	if got.SevenDay != 11 {
		t.Errorf("SevenDay = %d, want 11", got.SevenDay)
	}
	if got.SevenDayResetsAt != "2026-12-26T14:45:00Z" {
		t.Errorf("SevenDayResetsAt = %q, want 2026-12-26T14:45:00Z", got.SevenDayResetsAt)
	}
}

func TestCodexUsageFetcher_ReversedOrderPairsResets(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":60,"limit_window_seconds":604800,"reset_at":1798296300},"secondary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_at":1797709500}}}`))
	}))
	defer srv.Close()

	f := newCodexFetcher(srv.URL, writeCodexCreds(t, t.TempDir(), "tok"), time.Minute)
	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHour == nil || *got.FiveHour != 20 {
		t.Errorf("FiveHour = %v, want 20", derefInt(got.FiveHour))
	}
	if got.FiveHourResetsAt != "2026-12-19T19:45:00Z" {
		t.Errorf("FiveHourResetsAt = %q, want 2026-12-19T19:45:00Z", got.FiveHourResetsAt)
	}
	if got.SevenDay != 60 {
		t.Errorf("SevenDay = %d, want 60", got.SevenDay)
	}
	if got.SevenDayResetsAt != "2026-12-26T14:45:00Z" {
		t.Errorf("SevenDayResetsAt = %q, want 2026-12-26T14:45:00Z", got.SevenDayResetsAt)
	}
}

func TestCodexUsageFetcher_MalformedResetMetadataUnavailable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{name: "missing", body: `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":60,"limit_window_seconds":604800}}}`},
		{name: "null", body: `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_at":null},"secondary_window":{"used_percent":60,"limit_window_seconds":604800,"reset_at":null}}}`},
		{name: "malformed string", body: `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_at":"nope"},"secondary_window":{"used_percent":60,"limit_window_seconds":604800,"reset_at":"nope"}}}`},
		{name: "fraction", body: `{"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":18000,"reset_at":1.5},"secondary_window":{"used_percent":60,"limit_window_seconds":604800,"reset_at":{}}}}`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			f := newCodexFetcher(srv.URL, writeCodexCreds(t, t.TempDir(), "tok"), time.Minute)
			got, err := f.Get(context.Background())
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.FiveHour == nil || *got.FiveHour != 20 || got.SevenDay != 60 {
				t.Errorf("percentages = (%v,%d), want (20,60)", derefInt(got.FiveHour), got.SevenDay)
			}
			if got.FiveHourResetsAt != "" || got.SevenDayResetsAt != "" {
				t.Errorf("resets = (%q,%q), want empty", got.FiveHourResetsAt, got.SevenDayResetsAt)
			}
		})
	}
}

func TestCodexUsageFetcher_PositionalFallbackPairsResets(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rate_limit":{"primary_window":{"used_percent":12,"reset_at":1797709500},"secondary_window":{"used_percent":47,"reset_at":1798296300}}}`))
	}))
	defer srv.Close()

	f := newCodexFetcher(srv.URL, writeCodexCreds(t, t.TempDir(), "tok"), time.Minute)
	got, err := f.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FiveHourResetsAt != "2026-12-19T19:45:00Z" || got.SevenDayResetsAt != "2026-12-26T14:45:00Z" {
		t.Errorf("resets = (%q,%q)", got.FiveHourResetsAt, got.SevenDayResetsAt)
	}
}
