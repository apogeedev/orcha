package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/bdd"
	_ "modernc.org/sqlite"

	"orcha/internal/agentcfg"
	"orcha/internal/directorsess"
	"orcha/internal/trackerstore"
	"orcha/internal/tuipending"
)

// newTestTrackerStore opens a fresh bdd workspace under a temp dir for tests
// that need a *trackerstore.Store to wire into startWebServer.
func newTestTrackerStore(t *testing.T) *trackerstore.Store {
	t.Helper()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: t.TempDir(), Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	store := trackerstore.NewWithDB(db)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestStartWebServer_BindsAndServes(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	listener, err := bindWebListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("bindWebListener: %v", err)
	}
	srv, errCh, err := startWebServer(listener, nil, newTestTrackerStore(t), nil, 0, t.TempDir(), nil, nil, nil, "", nil, nil, nil, nil, nil, logger)
	if err != nil {
		t.Fatalf("startWebServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), webShutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	}()

	resp, err := http.Get("http://" + srv.Addr + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == 0 {
		t.Fatal("expected non-zero status code")
	}
}

// TestStartWebServer_RuntimeEndpoints exercises the two new routes in the
// real mux: PATCH /api/issue/{id} must beat the /api/issue/ prefix under
// ServeMux precedence, GET /api/runtimes must list every configured agent
// (OpenCode included), and the label change must actually land on the card.
func TestStartWebServer_RuntimeEndpoints(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := newTestTrackerStore(t)
	reg, err := agentcfg.NewRegistry(agentcfg.MergeWithDefaults(nil), "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	listener, err := bindWebListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("bindWebListener: %v", err)
	}
	srv, errCh, err := startWebServer(listener, nil, store, nil, 0, t.TempDir(), reg, nil, nil, "", nil, nil, nil, nil, nil, logger)
	if err != nil {
		t.Fatalf("startWebServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), webShutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	}()
	base := "http://" + srv.Addr

	ctx := context.Background()
	card, err := store.CreateCard(ctx, bdd.CreateCard{Title: "impl card", Type: bdd.CardTypeTask, CreatedBy: "test", Labels: []string{"runtime:claude"}})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	// GET /api/runtimes: unfiltered, includes the OpenCode family when
	// configured (none by default) and every built-in agent.
	resp, err := http.Get(base + "/api/runtimes")
	if err != nil {
		t.Fatalf("GET /api/runtimes: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/runtimes: status = %d, body=%s", resp.StatusCode, body)
	}
	var runtimes []map[string]string
	if err := json.Unmarshal(body, &runtimes); err != nil {
		t.Fatalf("decode runtimes: %v", err)
	}
	names := make(map[string]bool, len(runtimes))
	for _, r := range runtimes {
		names[r["name"]] = true
	}
	for _, want := range []string{"claude", "codex", "claude-director", "codex-director"} {
		if !names[want] {
			t.Errorf("GET /api/runtimes missing built-in agent %q; got %v", want, names)
		}
	}

	// PATCH /api/issue/{id} sets the agent override and returns the
	// refreshed detail.
	patch := func(id, payload string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPatch, base+"/api/issue/"+id, strings.NewReader(payload))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PATCH: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, b
	}
	status, body := patch(card.ID, `{"agent":"codex-director"}`)
	if status != http.StatusOK {
		t.Fatalf("PATCH status = %d, want 200; body=%s", status, body)
	}
	var detail map[string]any
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail["agentOverride"] != "codex-director" {
		t.Errorf("agentOverride = %v, want codex-director", detail["agentOverride"])
	}
	if detail["runtime"] != "claude" {
		t.Errorf("family runtime = %v, want claude", detail["runtime"])
	}
	fresh, err := store.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatalf("GetCard: %v", err)
	}
	rtCount := 0
	for _, l := range fresh.Labels {
		if strings.HasPrefix(strings.ToLower(l), "agent:") {
			rtCount++
			if l != "agent:codex-director" {
				t.Errorf("agent label = %q, want agent:codex-director", l)
			}
		}
	}
	if rtCount != 1 {
		t.Errorf("agent label count = %d, want 1; labels = %v", rtCount, fresh.Labels)
	}

	// GET /api/issue/{id} still serves through the prefix route and now
	// exposes the raw agent next to the collapsed family.
	resp, err = http.Get(base + "/api/issue/" + card.ID)
	if err != nil {
		t.Fatalf("GET /api/issue/%s: %v", card.ID, err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/issue/%s: status = %d", card.ID, resp.StatusCode)
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode issue detail: %v", err)
	}
	if detail["agentOverride"] != "codex-director" || detail["runtime"] != "claude" {
		t.Errorf("issue detail agentOverride/runtime = %v/%v, want codex-director/claude", detail["agentOverride"], detail["runtime"])
	}

	// Rejections still surface the JSON error body through the real server.
	status, body = patch(card.ID, `{"agent":"nope"}`)
	if status != http.StatusBadRequest || !strings.Contains(string(body), `"error"`) {
		t.Errorf("unknown-agent PATCH: status = %d body = %s, want 400 with error field", status, body)
	}
}

// TestBindWebListener_ResolvesEphemeralPort is a regression test for bdd
// orcha-b2zipf: binding "127.0.0.1:0" must yield a listener whose Addr()
// carries the real OS-assigned port, not a literal ":0" — main.go relies on
// this resolved value (rather than the raw --web-addr flag) when wiring up
// the Director runtime's ORCHA_WEB_ADDR env var.
func TestBindWebListener_ResolvesEphemeralPort(t *testing.T) {
	t.Parallel()

	listener, err := bindWebListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("bindWebListener: %v", err)
	}
	defer listener.Close()

	addr := listener.Addr().String()
	if strings.HasSuffix(addr, ":0") {
		t.Fatalf("listener.Addr() = %q, want a concrete non-zero port", addr)
	}

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("net.Dial(%q): %v", addr, err)
	}
	conn.Close()
}

func TestBindWebListener_FailsOnUnavailablePort(t *testing.T) {
	t.Parallel()

	// Bind a port and hold it so bindWebListener can't bind the same one.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pre-bind: %v", err)
	}
	defer ln.Close()

	_, err = bindWebListener(ln.Addr().String())
	if err == nil {
		t.Fatal("bindWebListener: expected error for port-in-use, got nil")
	}
	if !strings.Contains(err.Error(), "web: listen") {
		t.Errorf("bindWebListener: error = %v, want 'web: listen' prefix", err)
	}
}

func TestServeWeb_ServesAndShutsDownOnContextCancel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}),
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- serveWeb(ctx, logger, srv, listener, io.Discard)
	}()

	// Use a dedicated client with keep-alives disabled so the request
	// connection closes as soon as the response body is read, instead of
	// lingering in the shared http.DefaultTransport's idle pool where, under
	// full-suite parallel load, it can delay serveWeb's graceful Shutdown
	// past webShutdownTimeout.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()

	// Wait for the server to be reachable.
	url := "http://" + listener.Addr().String() + "/"
	if err := waitForHTTP(client, url, 2*time.Second); err != nil {
		cancel()
		t.Fatalf("server never became reachable: %v", err)
	}

	resp, err := client.Get(url)
	if err != nil {
		cancel()
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Errorf("GET body = %q, want \"ok\"", body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serveWeb returned error: %v", err)
		}
	case <-time.After(webShutdownTimeout + time.Second):
		t.Fatal("serveWeb did not shut down within timeout")
	}
}

func TestServeWeb_LogsStartedAndShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	srv := &http.Server{Handler: http.NewServeMux()}
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- serveWeb(ctx, logger, srv, listener, io.Discard)
	}()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	if err := waitForHTTP(client, "http://"+listener.Addr().String()+"/", 2*time.Second); err != nil {
		cancel()
		t.Fatalf("not reachable: %v", err)
	}
	cancel()
	<-done

	out := logBuf.String()
	for _, want := range []string{"web.started", "web.shutdown"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q; got:\n%s", want, out)
		}
	}
}

// TestBuildConfigHandler_AskUserEmail verifies that /api/config reflects ask_user_email from config.
func TestBuildConfigHandler_AskUserEmail(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		yaml         string
		wantAskEmail bool
	}{
		{name: "true", yaml: "ask_user_email: true\n", wantAskEmail: true},
		{name: "false", yaml: "ask_user_email: false\n", wantAskEmail: false},
		{name: "absent", yaml: "", wantAskEmail: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			projectDir := t.TempDir()
			orcaDir := filepath.Join(projectDir, ".orcha")
			if err := os.MkdirAll(orcaDir, 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(orcaDir, "config.yaml"), []byte(tc.yaml), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			handler := buildConfigHandler(projectDir, logger)
			req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			var got struct {
				AskUserEmail bool `json:"ask_user_email"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal: %v; body=%s", err, rr.Body.String())
			}
			if got.AskUserEmail != tc.wantAskEmail {
				t.Fatalf("ask_user_email = %v, want %v", got.AskUserEmail, tc.wantAskEmail)
			}
		})
	}
}

func waitForHTTP(client *http.Client, url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return context.DeadlineExceeded
}

// promptCapturingRuntime is a minimal webapi.DirectorRuntime stub that records
// every Spawn kickoff prompt so tests can inspect what the server rendered.
type promptCapturingRuntime struct {
	mu      sync.Mutex
	prompts []string
}

func (r *promptCapturingRuntime) record(prompt string) {
	r.mu.Lock()
	r.prompts = append(r.prompts, prompt)
	r.mu.Unlock()
}

func (r *promptCapturingRuntime) Spawn(_ context.Context, _ directorsess.Session, initialPrompt string, _ bool) error {
	r.record(initialPrompt)
	return nil
}

func (r *promptCapturingRuntime) SendPrompt(_ context.Context, _, _ string, _ bool) error { return nil }
func (r *promptCapturingRuntime) SetPlanMode(_ context.Context, _ string, _ bool) error   { return nil }
func (r *promptCapturingRuntime) RespondPermission(_ context.Context, _, _, _ string) error {
	return nil
}
func (r *promptCapturingRuntime) AnswerPlan(_ context.Context, _, _, _ string) error  { return nil }
func (r *promptCapturingRuntime) RetryPostApproval(_ context.Context, _ string) error { return nil }
func (r *promptCapturingRuntime) AnswerQuestion(_ context.Context, _ string, _ []directorsess.QuestionSpec, _ []directorsess.AnswerEntry) error {
	return nil
}
func (r *promptCapturingRuntime) DetectPendingPrompt(_ context.Context, _ string) (*tuipending.PendingPrompt, error) {
	return nil, nil
}
func (r *promptCapturingRuntime) DetectAskUserQuestionForm(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (r *promptCapturingRuntime) DetectPendingAskUserQuestion(_ context.Context, _ string) (bool, error) {
	return false, nil
}
func (r *promptCapturingRuntime) AnswerPrompt(_ context.Context, _, _, _ string) error { return nil }
func (r *promptCapturingRuntime) ReconcileAttention(_ context.Context, _ string) error { return nil }
func (r *promptCapturingRuntime) Interrupt(_ context.Context, _ string) error          { return nil }
func (r *promptCapturingRuntime) Close(_ context.Context, _ string) error              { return nil }
func (r *promptCapturingRuntime) EndSession(_ context.Context, _ string) error         { return nil }

// TestBugReportPromptCarriesVersionHandlerValues verifies AC10 at the wiring
// level: startWebServer feeds DirectorHandlers a BuildInfo built from the same
// package main Version/Commit vars that buildVersionHandler serializes, so a
// rendered bug-report kickoff prompt always carries exactly what
// GET /api/version reports for the same running binary.
func TestBugReportPromptCarriesVersionHandlerValues(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dirSess, err := directorsess.Open(t.TempDir())
	if err != nil {
		t.Fatalf("directorsess.Open: %v", err)
	}
	t.Cleanup(func() { _ = dirSess.Shutdown() })
	reg, err := agentcfg.NewRegistry(agentcfg.MergeWithDefaults(nil), "claude")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	rt := &promptCapturingRuntime{}
	listener, err := bindWebListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("bindWebListener: %v", err)
	}
	// projectDir is empty so the PreToolUse hook check is skipped; no tmux
	// session, monitor, or LLM client is needed for this path.
	srv, errCh, err := startWebServer(listener, nil, newTestTrackerStore(t), nil, 0, "", reg, dirSess, rt, "", nil, nil, nil, nil, nil, logger)
	if err != nil {
		t.Fatalf("startWebServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), webShutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-errCh
	}()
	base := "http://" + srv.Addr

	// What the running binary reports about itself.
	resp, err := http.Get(base + "/api/version")
	if err != nil {
		t.Fatalf("GET /api/version: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/version: status = %d, body=%s", resp.StatusCode, body)
	}
	var versionResp struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if err := json.Unmarshal(body, &versionResp); err != nil {
		t.Fatalf("decode version: %v; body=%s", err, body)
	}

	payload := `{"agent_name":"claude","plan_mode":false,"prompt":"log pane is blank","kind":"bug_report","context_url":"http://dashboard.local/x"}`
	createResp, err := http.Post(base+"/api/director/sessions", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("POST sessions: %v", err)
	}
	b, _ := io.ReadAll(createResp.Body)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST sessions: status = %d, body=%s", createResp.StatusCode, b)
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.prompts) != 1 {
		t.Fatalf("Spawn calls = %d, want 1", len(rt.prompts))
	}
	prompt := rt.prompts[0]
	if !strings.Contains(prompt, "orcha "+versionResp.Version+" (commit "+versionResp.Commit+")") {
		t.Errorf("rendered prompt does not carry GET /api/version's version/commit (%q / %q);\nprompt:\n%s", versionResp.Version, versionResp.Commit, prompt)
	}
}
