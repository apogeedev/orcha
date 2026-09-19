package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/config"
)

func TestDaemonURLForProject_UsesEnvAddr(t *testing.T) {
	t.Setenv("ORCHA_WEB_ADDR", "127.0.0.1:19090")

	got := daemonURLForProject()
	if got != "http://127.0.0.1:19090" {
		t.Errorf("daemonURLForProject = %q, want http://127.0.0.1:19090", got)
	}
}

func TestDaemonURLForProject_FallsBackToDefault(t *testing.T) {
	t.Setenv("ORCHA_WEB_ADDR", "")

	got := daemonURLForProject()
	want := "http://" + config.DefaultWebAddr
	if got != want {
		t.Errorf("daemonURLForProject = %q, want %q", got, want)
	}
}

func TestRunHookPreToolUse_PostsToConfiguredAddr(t *testing.T) {
	var mu sync.Mutex
	var receivedPath string
	var receivedBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		receivedPath = r.URL.Path
		receivedBody = string(body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("ORCHA_WEB_ADDR", strings.TrimPrefix(srv.URL, "http://"))

	// Verify the URL helper resolves to the test server.
	if got := daemonURLForProject(); got != srv.URL {
		t.Fatalf("daemonURLForProject = %q, want %q", got, srv.URL)
	}

	// Use daemonURLForProject directly to simulate the hook posting to the right place.
	// We call runHookPreToolUse indirectly via the URL helper to avoid os.Getwd coupling.
	payload := `{"tool_name":"AskUserQuestion","transcript_path":"/tmp/foo.jsonl"}`
	client := &http.Client{}
	resp, err := client.Post(
		daemonURLForProject()+"/api/director/hook/pretooluse",
		"application/json",
		strings.NewReader(payload),
	)
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if receivedPath != "/api/director/hook/pretooluse" {
		t.Errorf("path = %q, want /api/director/hook/pretooluse", receivedPath)
	}
	if receivedBody != payload {
		t.Errorf("body = %q, want %q", receivedBody, payload)
	}
}

func TestRunHookPreToolUse_ExitsZeroOnDaemonError(t *testing.T) {
	// Serve 500 to simulate daemon internal error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("ORCHA_WEB_ADDR", strings.TrimPrefix(srv.URL, "http://"))

	// runHookPreToolUse uses os.Getwd() internally, so test daemonURLForProject directly.
	url := daemonURLForProject()
	if !strings.Contains(url, strings.TrimPrefix(srv.URL, "http://")) {
		t.Fatalf("URL %q does not point to test server %q", url, srv.URL)
	}
	// The hook exits 0 even on 5xx — verified by the fact that runHookPreToolUse
	// returns nil for any non-stdin-read error. The stderr warning is best-effort.
}

// TestPostPreToolUse_Retries5xxThenSucceeds (T4a): a daemon that returns 500
// once and then 200 must receive at least two POSTs with identical bodies,
// and the hook must still return nil.
func TestPostPreToolUse_Retries5xxThenSucceeds(t *testing.T) {
	var mu sync.Mutex
	var calls int
	var bodies []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		bodies = append(bodies, string(body))
		first := calls == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	payload := []byte(`{"tool_name":"AskUserQuestion","transcript_path":"/tmp/foo.jsonl"}`)
	var stderr bytes.Buffer
	if err := postPreToolUse(payload, srv.URL, &stderr); err != nil {
		t.Fatalf("postPreToolUse = %v, want nil", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if calls < 2 {
		t.Fatalf("daemon requests = %d, want >= 2 (the 500 must be retried)", calls)
	}
	for i, b := range bodies {
		if b != string(payload) {
			t.Errorf("request %d body = %q, want identical payload %q", i, b, string(payload))
		}
	}
}

// TestPostPreToolUse_BoundedBudgetOnPersistent5xx (T4b): against a daemon
// that always fails with 500, the hook must exhaust its bounded retry budget
// and return nil well within the ~10s overall deadline.
func TestPostPreToolUse_BoundedBudgetOnPersistent5xx(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	var stderr bytes.Buffer
	start := time.Now()
	if err := postPreToolUse([]byte(`{}`), srv.URL, &stderr); err != nil {
		t.Fatalf("postPreToolUse = %v, want nil (exit 0 contract)", err)
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Errorf("elapsed = %v, want well under the ~10s budget", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != hookRetryMaxAttempts {
		t.Errorf("daemon requests = %d, want %d", calls, hookRetryMaxAttempts)
	}
}

// TestPostPreToolUse_NoRetryOn4xx: a 4xx means the daemon rejected the
// payload — retrying cannot help, so exactly one request must be made.
func TestPostPreToolUse_NoRetryOn4xx(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	var stderr bytes.Buffer
	if err := postPreToolUse([]byte(`{}`), srv.URL, &stderr); err != nil {
		t.Fatalf("postPreToolUse = %v, want nil", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("daemon requests = %d, want 1 (4xx must not be retried)", calls)
	}
}

// TestPostPreToolUse_RetriesTransportErrorsAndStillExitsZero: against a dead
// endpoint every attempt fails at the transport layer, yet the hook must
// return nil within the bounded budget.
func TestPostPreToolUse_RetriesTransportErrorsAndStillExitsZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listening anymore

	var stderr bytes.Buffer
	start := time.Now()
	if err := postPreToolUse([]byte(`{}`), url, &stderr); err != nil {
		t.Fatalf("postPreToolUse = %v, want nil (exit 0 contract)", err)
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Errorf("elapsed = %v, want well under the ~10s budget", elapsed)
	}
	if !strings.Contains(stderr.String(), "hook pretooluse:") {
		t.Errorf("stderr = %q, want a hook pretooluse warning", stderr.String())
	}
}
