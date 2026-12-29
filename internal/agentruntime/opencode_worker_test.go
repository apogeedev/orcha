package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const (
	fakeOpenCodeSession  = "ses_fixture"
	fakeOpenCodePassword = "fixture-generated-password"
	fakeOpenCodePrompt   = "--Read  example.txt.\nSecond line with 'quotes', `ticks` && $symbols.\n"
)

func TestRunOpencodeWorkerSubmitsKickoff(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const title = "opaque/session title"
	createBody := func(model string) string {
		return fmt.Sprintf(`{"title":%q,"location":{"directory":%q}%s}`, title, cwd, model)
	}
	promptBody, err := json.Marshal(map[string]string{"text": fakeOpenCodePrompt})
	if err != nil {
		t.Fatal(err)
	}
	const sessionPath = "/api/session/" + fakeOpenCodeSession
	submit := openCodeCall{"POST", sessionPath + "/prompt", string(promptBody)}

	for _, tc := range []struct {
		name string
		opts LaunchOptions
		want []openCodeCall
	}{
		{
			name: "new session, model with several slashes",
			opts: LaunchOptions{CorrelationID: title, Model: "openrouter/vendor/name", Effort: "high"},
			want: []openCodeCall{{"POST", "/api/session", createBody(`,"model":{"providerID":"openrouter","id":"vendor/name","variant":"high"}`)}, submit},
		},
		{
			name: "new session, no variant",
			opts: LaunchOptions{CorrelationID: title, Model: "fixture/model"},
			want: []openCodeCall{{"POST", "/api/session", createBody(`,"model":{"providerID":"fixture","id":"model"}`)}, submit},
		},
		{
			name: "new session, no model",
			opts: LaunchOptions{CorrelationID: title, Effort: "high"},
			want: []openCodeCall{{"POST", "/api/session", createBody("")}, submit},
		},
		{
			name: "continuation",
			opts: LaunchOptions{OpencodeSessionID: fakeOpenCodeSession, Model: "fixture/vendor/model", Effort: "high"},
			want: []openCodeCall{{"POST", sessionPath + "/model", `{"model":{"providerID":"fixture","id":"vendor/model","variant":"high"}}`}, submit},
		},
		{
			name: "continuation, no model",
			opts: LaunchOptions{OpencodeSessionID: fakeOpenCodeSession},
			want: []openCodeCall{submit},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeOpenCode(t)
			fake.starting.Store(2)
			worker := fake.run(t, context.Background(), tc.opts)
			var got []openCodeCall
			for range tc.want {
				got = append(got, fake.nextCall(t, worker))
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("API calls:\n got %q\nwant %q", got, tc.want)
			}
			if left := fake.starting.Load(); left >= 0 {
				t.Fatalf("session API used before the server was ready (%d pending 503s)", left)
			}
			if args, want := fake.read(t, "serve.args"), "serve --hostname 127.0.0.1 --port 0"; args != want {
				t.Fatalf("server args = %q, want %q", args, want)
			}
			if args, want := fake.read(t, "tui.args"), "--server "+fake.url+" --auto --session "+fakeOpenCodeSession; args != want {
				t.Fatalf("TUI args = %q, want %q", args, want)
			}
			// The server's environment reaches the agent's shell commands.
			if password := fake.read(t, "serve.password"); password != "" {
				t.Fatalf("server environment contains a password: %q", password)
			}
			if password := fake.read(t, "tui.password"); password != fakeOpenCodePassword {
				t.Fatalf("TUI password = %q, want only the generated one", password)
			}
			fake.finishTUI(t)
			if err := worker.wait(t); err != nil {
				t.Fatalf("worker error after a clean TUI exit: %v", err)
			}
			fake.requireStopped(t)
			if len(fake.calls) != 0 {
				t.Fatalf("unexpected extra API call: %q", <-fake.calls)
			}
		})
	}
}

func TestRunOpencodeWorkerStartupFailures(t *testing.T) {
	for _, model := range []string{"model", "/model", "provider/"} {
		t.Run("invalid model "+model, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			err := RunOpencodeWorker(context.Background(), LaunchOptions{Model: model}, "kickoff", "tmux")
			if err == nil || !strings.Contains(err.Error(), "invalid OpenCode model") {
				t.Fatalf("worker error = %v, want invalid model", err)
			}
		})
	}

	newSession := LaunchOptions{CorrelationID: "title", Model: "fixture/model"}
	resume := LaunchOptions{OpencodeSessionID: fakeOpenCodeSession, Model: "fixture/model"}
	const stderrNote = "OpenCode server stderr: fixture server note"
	for _, tc := range []struct {
		name, mode, failPath string
		opts                 LaunchOptions
		timeout              time.Duration
		want                 []string
		is                   error
	}{
		{name: "server exits early", mode: "serve-exit", opts: newSession,
			want: []string{"wait for OpenCode server address and password", "OpenCode server exited: exit status 3", "fixture server failure"}},
		{name: "no listening line", mode: "serve-silent", opts: newSession, timeout: 300 * time.Millisecond,
			want: []string{"wait for OpenCode server address and password", stderrNote}, is: context.DeadlineExceeded},
		{name: "no password line", mode: "serve-no-password", opts: newSession, timeout: 300 * time.Millisecond,
			want: []string{"wait for OpenCode server address and password", stderrNote}, is: context.DeadlineExceeded},
		{name: "never ready", failPath: "/api/info", opts: newSession, timeout: 500 * time.Millisecond,
			want: []string{"wait for OpenCode server readiness", stderrNote}, is: context.DeadlineExceeded},
		{name: "create rejected", failPath: "/api/session", opts: newSession,
			want: []string{"create OpenCode session", "HTTP 503", stderrNote}},
		{name: "model rejected", failPath: "/api/session/" + fakeOpenCodeSession + "/model", opts: resume,
			want: []string{"set OpenCode session model", "HTTP 503", stderrNote}},
		{name: "prompt rejected", failPath: "/api/session/" + fakeOpenCodeSession + "/prompt", opts: resume,
			want: []string{"submit OpenCode kickoff", "HTTP 503", stderrNote}},
		{name: "TUI exits before submission", mode: "tui-exit", opts: resume,
			want: []string{"OpenCode TUI exited before kickoff submission", stderrNote}},
		{name: "composer never appears", mode: "tui-blank", opts: resume, timeout: time.Second,
			want: []string{"wait for OpenCode's auto-mode composer", stderrNote}, is: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeOpenCode(t)
			fake.failPath = tc.failPath
			t.Setenv("FAKE_OPENCODE_MODE", tc.mode)
			if tc.timeout != 0 {
				tc.opts.OpencodeReadyTimeout = tc.timeout
			}
			err := fake.run(t, context.Background(), tc.opts).wait(t)
			if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("worker error = %v, want %v", err, tc.is)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("worker error = %q, want it to contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "discarded prefix") || len(err.Error()) > 4400 {
				t.Errorf("server stderr in the error is not bounded: %d bytes", len(err.Error()))
			}
			if strings.Contains(err.Error(), fakeOpenCodePassword) {
				t.Error("worker error contains the server password")
			}
			fake.requireStopped(t)
		})
	}
}

func TestRunOpencodeWorkerStopsChildren(t *testing.T) {
	opts := LaunchOptions{OpencodeSessionID: fakeOpenCodeSession}

	t.Run("worker canceled during startup", func(t *testing.T) {
		fake := newFakeOpenCode(t)
		t.Setenv("FAKE_OPENCODE_MODE", "tui-blank")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		worker := fake.run(t, ctx, opts)
		fake.pid(t, "tui.pid")
		cancel()
		if err := worker.wait(t); !errors.Is(err, context.Canceled) {
			t.Fatalf("worker error = %v, want cancellation", err)
		}
		fake.requireStopped(t)
	})

	// The command cancels the worker's context on SIGHUP and SIGTERM.
	t.Run("worker canceled after kickoff", func(t *testing.T) {
		fake := newFakeOpenCode(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		worker := fake.run(t, ctx, opts)
		fake.nextCall(t, worker)
		cancel()
		if err := worker.wait(t); err == nil {
			t.Fatal("canceled worker reported success")
		}
		fake.requireStopped(t)
	})

	t.Run("server dies after kickoff", func(t *testing.T) {
		fake := newFakeOpenCode(t)
		worker := fake.run(t, context.Background(), opts)
		fake.nextCall(t, worker)
		if err := syscall.Kill(fake.pid(t, "serve.pid"), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		if err := worker.wait(t); err == nil || !strings.Contains(err.Error(), "OpenCode server exited: signal: killed") {
			t.Fatalf("worker error = %v, want server exit", err)
		}
		fake.requireStopped(t)
	})
}

func TestOpenCodeEndpointWriter(t *testing.T) {
	const (
		listening = "server listening on http://127.0.0.1:4321\n"
		password  = "server password fixture-secret\n"
	)
	want := openCodeEndpoint{base: "http://127.0.0.1:4321", password: "fixture-secret"}
	for _, tc := range []struct {
		name   string
		writes []string
		want   openCodeEndpoint
	}{
		{"split across writes", []string{"starting\nserver list", "ening on http://127.0.0.1:43", "21\nserver pass", "word fixture-secret\nlater output"}, want},
		{"password first", []string{password + listening}, want},
		{"after an overlong line", []string{strings.Repeat("x", 10000), "\n" + listening + password}, want},
		{"only the first endpoint", []string{listening + password + "server listening on http://127.0.0.1:1\nserver password other\n"}, want},
		{"no password", []string{listening}, openCodeEndpoint{}},
		{"incomplete password line", []string{listening + strings.TrimSpace(password)}, openCodeEndpoint{}},
		{"incomplete address line", []string{password + strings.TrimSpace(listening)}, openCodeEndpoint{}},
		{"not loopback", []string{"server listening on http://192.0.2.1:4321\n" + password}, openCodeEndpoint{}},
		{"invalid port", []string{"server listening on http://127.0.0.1:0\nserver listening on http://127.0.0.1:1@example.com\n" + password}, openCodeEndpoint{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := make(chan openCodeEndpoint, 1)
			w := &openCodeEndpointWriter{endpoint: endpoint}
			for _, data := range tc.writes {
				if n, err := w.Write([]byte(data)); n != len(data) || err != nil {
					t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(data))
				}
			}
			var got openCodeEndpoint
			if len(endpoint) > 0 {
				got = <-endpoint
			}
			if got != tc.want {
				t.Fatalf("endpoint = %+v, want %+v", got, tc.want)
			}
		})
	}
}

type openCodeCall struct{ method, path, body string }

// fakeOpenCode puts fake opencode and tmux commands on PATH. The fake server
// process only announces the address of an HTTP server run by the test.
type fakeOpenCode struct {
	dir, url string
	failPath string // always answered with 503
	starting atomic.Int32
	calls    chan openCodeCall
}

func newFakeOpenCode(t *testing.T) *fakeOpenCode {
	t.Helper()
	fake := &fakeOpenCode{dir: t.TempDir(), calls: make(chan openCodeCall, 8)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		if user != "opencode" || password != fakeOpenCodePassword {
			t.Error("request lacks the generated server credentials")
		}
		if r.URL.RawQuery != "" {
			t.Errorf("unexpected query %q", r.URL.RawQuery)
		}
		if r.URL.Path == fake.failPath {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/info" {
			if fake.starting.Add(-1) >= 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s is not a JSON request: %v", r.Method, r.URL.Path, err)
		}
		switch r.URL.Path {
		case "/api/session":
			fmt.Fprintf(w, `{"data":{"id":%q}}`, fakeOpenCodeSession)
		case "/api/session/" + fakeOpenCodeSession + "/model":
			w.WriteHeader(http.StatusNoContent)
		}
		fake.calls <- openCodeCall{r.Method, r.URL.Path, string(body)}
	}))
	t.Cleanup(server.Close)
	fake.url = server.URL

	t.Setenv("FAKE_OPENCODE_DIR", fake.dir)
	t.Setenv("FAKE_OPENCODE_API", server.URL)
	t.Setenv("FAKE_OPENCODE_MODE", "")
	t.Setenv("FAKE_OPENCODE_SECRET", fakeOpenCodePassword)
	t.Setenv("OPENCODE_PASSWORD", "inherited")
	t.Setenv("OPENCODE_SERVER_PASSWORD", "inherited")
	t.Setenv("TMUX_PANE", "%8")
	t.Setenv("PATH", fake.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const opencode = `#!/bin/sh
cd "$FAKE_OPENCODE_DIR" || exit 1
kind=tui
[ "$1" = serve ] && kind=serve
printf %s "$*" >$kind.args
printf %s "$OPENCODE_PASSWORD$OPENCODE_SERVER_PASSWORD" >$kind.password
echo $$ >$kind.tmp && mv $kind.tmp $kind.pid
if [ $kind = serve ]; then
	if [ "$FAKE_OPENCODE_MODE" = serve-exit ]; then
		printf 'discarded prefix\n%5000s\nfixture server failure\n' x >&2
		exit 3
	fi
	echo 'fixture server note' >&2
	[ "$FAKE_OPENCODE_MODE" = serve-silent ] && exec /bin/sleep 60
	echo "server listening on $FAKE_OPENCODE_API"
	if [ "$FAKE_OPENCODE_MODE" != serve-no-password ]; then
		echo "leaked $FAKE_OPENCODE_SECRET" >&2
		echo "server password $FAKE_OPENCODE_SECRET"
	fi
	exec /bin/sleep 60
fi
case "$FAKE_OPENCODE_MODE" in
	tui-exit) exit 0 ;;
	tui-blank) exec /bin/sleep 60 ;;
esac
[ "$OPENCODE_PASSWORD" = "$FAKE_OPENCODE_SECRET" ] || exit 4
: >composer
while [ ! -f finish ]; do /bin/sleep 0.05; done
`
	const tmux = `#!/bin/sh
[ "$*" = 'capture-pane -p -t %8' ] || exit 1
[ ! -f "$FAKE_OPENCODE_DIR/composer" ] || printf '  Build auto · fixture model\n'
`
	for name, script := range map[string]string{"opencode": opencode, "tmux": tmux} {
		if err := os.WriteFile(filepath.Join(fake.dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return fake
}

type openCodeWorkerRun struct {
	done chan struct{}
	err  error
}

func (fake *fakeOpenCode) run(t *testing.T, ctx context.Context, opts LaunchOptions) *openCodeWorkerRun {
	t.Helper()
	if opts.OpencodeReadyTimeout == 0 {
		opts.OpencodeReadyTimeout = 10 * time.Second
	}
	ctx, cancel := context.WithCancel(ctx)
	worker := &openCodeWorkerRun{done: make(chan struct{})}
	go func() {
		defer close(worker.done)
		worker.err = RunOpencodeWorker(ctx, opts, fakeOpenCodePrompt, filepath.Join(fake.dir, "tmux"))
	}()
	t.Cleanup(func() {
		cancel()
		<-worker.done
	})
	return worker
}

func (worker *openCodeWorkerRun) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-worker.done:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the worker to exit")
	}
	return worker.err
}

func (fake *fakeOpenCode) nextCall(t *testing.T, worker *openCodeWorkerRun) openCodeCall {
	t.Helper()
	select {
	case call := <-fake.calls:
		return call
	case <-worker.done:
		t.Fatalf("worker exited before the expected API call: %v", worker.err)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for an API call")
	}
	return openCodeCall{}
}

func (fake *fakeOpenCode) read(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fake.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (fake *fakeOpenCode) finishTUI(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(fake.dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
}

// pid waits for a fake process to start and returns its process ID.
func (fake *fakeOpenCode) pid(t *testing.T, name string) int {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if raw, err := os.ReadFile(filepath.Join(fake.dir, name)); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireStopped checks the processes that were started. The worker reaps its
// children before returning, so a surviving process ID means a leak.
func (fake *fakeOpenCode) requireStopped(t *testing.T) {
	t.Helper()
	for _, name := range []string{"serve.pid", "tui.pid"} {
		if _, err := os.Stat(filepath.Join(fake.dir, name)); name == "tui.pid" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := syscall.Kill(fake.pid(t, name), 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("%s is still running after the worker returned (kill: %v)", name, err)
		}
	}
}
