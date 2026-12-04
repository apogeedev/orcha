package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRunOpencodeWorkerSubmitsKickoff(t *testing.T) {
	for _, name := range []string{"new session", "resume session"} {
		t.Run(name, func(t *testing.T) {
			tmux := fakeOpenCodeCommands(t)
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			const prompt = "--Read  example.txt.\nSecond line with 'quotes' and $symbols.\n"
			const title = "opaque/session title"
			const sessionID = "ses_fixture"
			resume := name == "resume session"
			opts := LaunchOptions{CorrelationID: title, Model: "fixture/vendor/model", Effort: "high", OpencodeReadyTimeout: 5 * time.Second}
			if resume {
				opts.OpencodeSessionID = sessionID
			}

			type call struct {
				method, path, directory, username, password, contentType string
				authenticated                                            bool
				body                                                     json.RawMessage
			}
			calls := make(chan call, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				user, password, ok := r.BasicAuth()
				calls <- call{r.Method, r.URL.Path, r.URL.Query().Get("directory"), user, password, r.Header.Get("Content-Type"), ok, body}
				if r.URL.Path == "/session" {
					fmt.Fprintf(w, `{"id":%q}`, sessionID)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			t.Setenv("FAKE_OPENCODE_API", server.URL)

			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			done := make(chan struct{})
			exited := make(chan error, 1)
			go func() {
				defer close(done)
				exited <- RunOpencodeWorker(ctx, opts, prompt, tmux)
			}()
			defer func() {
				cancel()
				<-done
			}()
			nextCall := func(path string) call {
				t.Helper()
				select {
				case req := <-calls:
					if req.path != path || req.method != http.MethodPost {
						t.Fatalf("request = %s %s, want POST %s", req.method, req.path, path)
					}
					if req.directory != cwd || !req.authenticated || req.username != "opencode" || req.password == "" || req.contentType != "application/json" {
						t.Fatal("request missing the expected directory, JSON content type, or generated Basic Auth")
					}
					return req
				case err := <-exited:
					t.Fatalf("worker exited before request to %s: %v", path, err)
				case <-ctx.Done():
					t.Fatalf("timed out waiting for request to %s", path)
				}
				return call{}
			}

			var password string
			if !resume {
				create := nextCall("/session")
				var data struct{ Title string }
				if err := json.Unmarshal(create.body, &data); err != nil || data.Title != title {
					t.Fatalf("create payload = %s, want title %q (decode error: %v)", create.body, title, err)
				}
				password = create.password
			}
			submit := nextCall("/session/" + sessionID + "/prompt_async")
			if password != "" && password != submit.password {
				t.Fatal("bootstrap and prompt requests used different passwords")
			}
			var got openCodePrompt
			if err := json.Unmarshal(submit.body, &got); err != nil {
				t.Fatal(err)
			}
			wantModel := openCodeModel{ProviderID: "fixture", ModelID: "vendor/model"}
			wantParts := []openCodeText{{Type: "text", Text: prompt}}
			if got.Model == nil || *got.Model != wantModel || got.Variant != "high" || !slices.Equal(got.Parts, wantParts) {
				t.Fatalf("unexpected prompt payload: %s", submit.body)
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

	t.Run("TUI exits before submission", func(t *testing.T) {
		tmux := fakeOpenCodeCommands(t)
		t.Setenv("FAKE_OPENCODE_MODE", "exit")
		opts := LaunchOptions{OpencodeSessionID: "ses_fixture", OpencodeReadyTimeout: 5 * time.Second}
		err := RunOpencodeWorker(context.Background(), opts, "kickoff", tmux)
		if err == nil || !strings.Contains(err.Error(), "exited before kickoff submission") {
			t.Fatalf("worker error = %v, want early TUI exit", err)
		}
	})

	t.Run("composer timeout", func(t *testing.T) {
		tmux := fakeOpenCodeCommands(t)
		t.Setenv("FAKE_OPENCODE_MODE", "no-composer")
		opts := LaunchOptions{OpencodeSessionID: "ses_fixture", OpencodeReadyTimeout: 200 * time.Millisecond}
		err := RunOpencodeWorker(context.Background(), opts, "kickoff", tmux)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waiting for OpenCode's auto-mode composer") {
			t.Fatalf("worker error = %v, want composer deadline", err)
		}
	})

	t.Run("bootstrap stderr tail", func(t *testing.T) {
		tmux := fakeOpenCodeCommands(t)
		t.Setenv("FAKE_OPENCODE_MODE", "bootstrap-error")
		opts := LaunchOptions{OpencodeReadyTimeout: 5 * time.Second}
		err := RunOpencodeWorker(context.Background(), opts, "kickoff", tmux)
		if err == nil || !strings.Contains(err.Error(), "did not report its listening address") ||
			!strings.HasSuffix(err.Error(), "fixture bootstrap failure") ||
			strings.Contains(err.Error(), "discarded prefix") || len(err.Error()) > 4300 {
			t.Fatalf("worker error missing bounded bootstrap diagnostics: %v", err)
		}
	})
}

func fakeOpenCodeCommands(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OPENCODE_TEST_BINARY", binary)
	t.Setenv("FAKE_OPENCODE_MODE", "")
	t.Setenv("FAKE_OPENCODE_TUI_READY", filepath.Join(dir, "ready"))
	t.Setenv("TMUX_PANE", "%8")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const opencode = `#!/bin/sh
if [ "$1" = serve ]; then
	case "$FAKE_OPENCODE_MODE" in
	bootstrap-error)
		printf 'discarded prefix\n%5000s\nfixture bootstrap failure\n' x >&2
		exit 1 ;;
	esac
	printf 'opencode server listening on %s\n' "$FAKE_OPENCODE_API"
	exec /bin/sleep 60
fi
case "$FAKE_OPENCODE_MODE" in
	exit) exit 0 ;;
	no-composer) exec /bin/sleep 60 ;;
esac
exec "$FAKE_OPENCODE_TEST_BINARY" -test.run '^TestOpenCodeTUIHelper$' -- "$@"
`
	const tmux = `#!/bin/sh
[ "$*" = 'capture-pane -p -t %8' ] || exit 1
if [ -f "$FAKE_OPENCODE_TUI_READY" ]; then
	printf '  auto · fixture model\n'
fi
`
	for name, script := range map[string]string{"opencode": opencode, "tmux": tmux} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "tmux")
}

// TestOpenCodeTUIHelper runs only as the fake OpenCode child. It binds the
// requested TUI port and relays prompt requests to the test's HTTP server.
func TestOpenCodeTUIHelper(t *testing.T) {
	if os.Getenv("FAKE_OPENCODE_TEST_BINARY") == "" {
		return
	}
	delimiter := slices.Index(os.Args, "--")
	if delimiter < 0 {
		t.Fatal("missing TUI argument separator")
	}
	flags := flag.NewFlagSet("fake OpenCode TUI", flag.ContinueOnError)
	host := flags.String("hostname", "", "")
	port := flags.String("port", "", "")
	session := flags.String("session", "", "")
	model := flags.String("model", "", "")
	auto := flags.Bool("auto", false, "")
	noMDNS := flags.Bool("no-mdns", false, "")
	args := os.Args[delimiter+1:]
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	if *host != "127.0.0.1" || *session != "ses_fixture" || *model != "fixture/vendor/model" || !*auto || !*noMDNS {
		t.Fatalf("unexpected TUI args: %q", args)
	}
	target, err := url.Parse(os.Getenv("FAKE_OPENCODE_API"))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(*host, *port))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("FAKE_OPENCODE_TUI_READY"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Fatal(http.Serve(listener, httputil.NewSingleHostReverseProxy(target)))
}
