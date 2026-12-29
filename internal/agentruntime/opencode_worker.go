package agentruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// OpencodeWorkerCommand is the internal Orcha subcommand run in the worker pane.
const OpencodeWorkerCommand = "_opencode-worker"

// DefaultOpencodeReadyTimeout covers the server and TUI startup, kickoff
// submission, and the dispatcher's database ingestion and readiness polls.
const DefaultOpencodeReadyTimeout = 30 * time.Second

// openCodeStopDelay bounds a graceful shutdown before a child is killed. It
// also bounds waiting for output pipes inherited by a child's own children.
const openCodeStopDelay = 2 * time.Second

// RunOpencodeWorker runs a private OpenCode server for the life of the worker,
// attaches the persistent TUI to it, and submits the initial turn through its
// API. The server is not shared because a shared one would keep a turn running
// after the worker's window is killed. The API sets the session title and model
// variant, which have no TUI flags, and preserves the prompt text verbatim.
func RunOpencodeWorker(ctx context.Context, opts LaunchOptions, prompt, tmuxBinary string) (resultErr error) {
	model, err := parseOpenCodeModel(opts.Model, opts.Effort)
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	timeout := opts.OpencodeReadyTimeout
	if timeout <= 0 {
		timeout = DefaultOpencodeReadyTimeout
	}
	// The server passes its environment on to the shell commands it runs for the
	// agent, so it must not contain the password. Without one the server
	// generates its own and prints it to standard output, which only we read.
	env := openCodeEnvWithoutPassword(os.Environ())
	server, err := startOpenCodeServer(ctx, env)
	if err != nil {
		return fmt.Errorf("start OpenCode server: %w", err)
	}
	var endpoint openCodeEndpoint
	includeStderr := true
	defer func() {
		server.stop()
		if resultErr == nil || !includeStderr {
			return
		}
		tail := strings.TrimSpace(string(server.stderr))
		if endpoint.password != "" {
			tail = strings.ReplaceAll(tail, endpoint.password, "[redacted]")
		}
		if tail != "" {
			resultErr = fmt.Errorf("%w; OpenCode server stderr: %s", resultErr, tail)
		}
	}()
	startup, stopStartup := context.WithTimeout(server.ctx, timeout)
	defer stopStartup()
	// A canceled startup fails whichever step is in progress. Report why it was
	// canceled, such as the server exiting, rather than the cancellation.
	failed := func(step string, err error) error {
		if cause := context.Cause(startup); cause != nil {
			err = cause
		}
		return fmt.Errorf("%s: %w", step, err)
	}

	select {
	case endpoint = <-server.endpoint:
	case <-startup.Done():
		return failed("wait for OpenCode server address and password", startup.Err())
	}
	api := openCodeAPI{
		openCodeEndpoint: endpoint,
		// Use a direct connection and never forward authentication on redirects.
		client: &http.Client{
			Transport:     &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	defer api.client.CloseIdleConnections()
	if err := api.waitUntilReady(startup); err != nil {
		return failed("wait for OpenCode server readiness", err)
	}

	id := opts.OpencodeSessionID
	if id == "" {
		id, err = api.createSession(startup, opts.CorrelationID, dir, model)
		if err != nil {
			return failed("create OpenCode session", err)
		}
	} else if model != nil {
		body := map[string]any{"model": model}
		if err := api.request(startup, http.MethodPost, openCodeSessionPath(id, "model"), body, nil); err != nil {
			return failed("set OpenCode session model", err)
		}
	}

	// The TUI shares the server's context, so it stops when the server exits.
	tuiCtx, stopTUI := context.WithCancel(server.ctx)
	defer stopTUI()
	tuiEnv := append(env, "OPENCODE_PASSWORD="+api.password)
	tui := openCodeCommand(tuiCtx, tuiEnv, "--server", api.base, "--auto", "--session", id)
	tui.Stdin, tui.Stdout, tui.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := tui.Start(); err != nil {
		return failed("start OpenCode TUI", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- tui.Wait() }()
	submitted := make(chan error, 1)
	go func() {
		if err := waitForOpenCodeComposer(startup, tmuxBinary); err != nil {
			submitted <- failed("wait for OpenCode's auto-mode composer", err)
			return
		}
		body := map[string]string{"text": prompt}
		if err := api.request(startup, http.MethodPost, openCodeSessionPath(id, "prompt"), body, nil); err != nil {
			submitted <- failed("submit OpenCode kickoff", err)
			return
		}
		submitted <- nil
	}()

	select {
	case err := <-exited:
		if cause := context.Cause(server.ctx); cause != nil {
			return fmt.Errorf("OpenCode TUI stopped before kickoff submission: %w", cause)
		}
		if err != nil {
			return fmt.Errorf("OpenCode TUI exited before kickoff submission: %w", err)
		}
		return errors.New("OpenCode TUI exited before kickoff submission")
	case err := <-submitted:
		if err != nil {
			stopTUI()
			<-exited
			return err
		}
	}
	stopStartup()
	err = <-exited
	if cause := context.Cause(server.ctx); cause != nil {
		return cause
	}
	includeStderr = false
	return err
}

// openCodeEnvWithoutPassword drops both names under which OpenCode 2.x reads the
// server password.
func openCodeEnvWithoutPassword(env []string) []string {
	return slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == "OPENCODE_PASSWORD" || name == "OPENCODE_SERVER_PASSWORD"
	})
}

// openCodeCommand builds an OpenCode child that is asked to exit when ctx ends,
// letting it clean up, and is killed if it does not. Children stay in the
// worker's process group so that closing the pane also hangs them up.
func openCodeCommand(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, Opencode.Command(), args...)
	cmd.Env = env
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = openCodeStopDelay
	return cmd
}

type openCodeEndpoint struct {
	base     string
	password string
}

type openCodeServer struct {
	// ctx ends when the server exits, is stopped, or the worker is canceled.
	// Its cause reports an unexpected exit.
	ctx      context.Context
	cancel   context.CancelCauseFunc
	endpoint chan openCodeEndpoint
	done     chan struct{}
	stderr   openCodeStderrTail // safe to read once done is closed
}

func startOpenCodeServer(ctx context.Context, env []string) (*openCodeServer, error) {
	server := &openCodeServer{endpoint: make(chan openCodeEndpoint, 1), done: make(chan struct{})}
	server.ctx, server.cancel = context.WithCancelCause(ctx)
	cmd := openCodeCommand(server.ctx, env, "serve", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Stdout = &openCodeEndpointWriter{endpoint: server.endpoint}
	cmd.Stderr = &server.stderr
	if err := cmd.Start(); err != nil {
		server.cancel(err)
		return nil, err
	}
	go func() {
		defer close(server.done)
		if err := cmd.Wait(); err != nil {
			server.cancel(fmt.Errorf("OpenCode server exited: %w", err))
			return
		}
		server.cancel(errors.New("OpenCode server exited"))
	}()
	return server, nil
}

func (server *openCodeServer) stop() {
	server.cancel(context.Canceled)
	<-server.done
}

// openCodeEndpointWriter receives the server's standard output. It reports the
// base URL and generated password, which the server prints on separate lines,
// and discards everything else, so the server never blocks on a full pipe and
// never writes to the pane.
type openCodeEndpointWriter struct {
	endpoint chan<- openCodeEndpoint // buffered; receives at most one value
	line     []byte
	found    openCodeEndpoint
	sent     bool
}

func (w *openCodeEndpointWriter) Write(p []byte) (int, error) {
	const maxLine = 4096
	for rest := p; !w.sent && len(rest) > 0; {
		part, after, complete := bytes.Cut(rest, []byte("\n"))
		rest = after
		w.line = append(w.line, part[:min(len(part), maxLine-len(w.line))]...)
		if !complete {
			break
		}
		w.readLine(strings.TrimSpace(string(w.line)))
		w.line = w.line[:0]
		if w.found.base != "" && w.found.password != "" {
			w.sent = true
			w.endpoint <- w.found
		}
	}
	return len(p), nil
}

func (w *openCodeEndpointWriter) readLine(line string) {
	if password, ok := strings.CutPrefix(line, "server password "); ok {
		w.found.password = password
		return
	}
	// Credentials are only ever sent to a loopback address.
	if port, ok := strings.CutPrefix(line, "server listening on http://127.0.0.1:"); ok {
		if n, err := strconv.ParseUint(port, 10, 16); err == nil && n != 0 {
			w.found.base = "http://127.0.0.1:" + port
		}
	}
}

type openCodeAPI struct {
	openCodeEndpoint
	client *http.Client
}

type openCodeModel struct {
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Variant    string `json:"variant,omitempty"`
}

type openCodeLocation struct {
	Directory string `json:"directory"`
}

type openCodeNewSession struct {
	Title    string           `json:"title"`
	Location openCodeLocation `json:"location"`
	Model    *openCodeModel   `json:"model,omitempty"`
}

// parseOpenCodeModel splits "provider/model" on the first slash; model IDs may
// contain more. It returns nil when no model is configured. OpenCode has no way
// to select a variant without a model, so the variant is then unused.
func parseOpenCodeModel(name, variant string) (*openCodeModel, error) {
	if name == "" {
		return nil, nil
	}
	provider, id, ok := strings.Cut(name, "/")
	if !ok || provider == "" || id == "" {
		return nil, fmt.Errorf("invalid OpenCode model %q", name)
	}
	return &openCodeModel{ProviderID: provider, ID: id, Variant: variant}, nil
}

func openCodeSessionPath(id, action string) string {
	return "/api/session/" + url.PathEscape(id) + "/" + action
}

func (api openCodeAPI) createSession(ctx context.Context, title, dir string, model *openCodeModel) (string, error) {
	body := openCodeNewSession{Title: title, Location: openCodeLocation{Directory: dir}, Model: model}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := api.request(ctx, http.MethodPost, "/api/session", body, &created); err != nil {
		return "", err
	}
	if created.Data.ID == "" {
		return "", errors.New("OpenCode returned an empty session ID")
	}
	return created.Data.ID, nil
}

// waitUntilReady polls the server, which answers 503 while it is starting.
func (api openCodeAPI) waitUntilReady(ctx context.Context) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := api.request(ctx, http.MethodGet, "/api/info", nil, nil)
		var status *openCodeStatusError
		if !errors.As(err, &status) || status.code != http.StatusServiceUnavailable {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type openCodeStatusError struct {
	method, path string
	code         int
}

func (err *openCodeStatusError) Error() string {
	return fmt.Sprintf("OpenCode %s %s returned HTTP %d", err.method, err.path, err.code)
}

type openCodeStderrTail []byte

func (tail *openCodeStderrTail) Write(p []byte) (int, error) {
	const limit = 4096
	if len(p) >= limit {
		*tail = append((*tail)[:0], p[len(p)-limit:]...)
		return len(p), nil
	}
	if drop := len(*tail) + len(p) - limit; drop > 0 {
		retained := copy(*tail, (*tail)[drop:])
		*tail = (*tail)[:retained]
	}
	*tail = append(*tail, p...)
	return len(p), nil
}

// The TUI, not the server, approves permissions in auto mode, so a prompt sent
// before the TUI is attached could stall on its first permission request.
// The composer footer reads "<agent> auto · <model>" (OpenCode 2.7.0).
func waitForOpenCodeComposer(ctx context.Context, tmuxBinary string) error {
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return errors.New("OpenCode worker requires a tmux pane")
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		out, err := exec.CommandContext(ctx, tmuxBinary, "capture-pane", "-p", "-t", pane).Output()
		if err == nil && bytes.Contains(out, []byte(" auto · ")) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (api openCodeAPI) request(ctx context.Context, method, path string, data, result any) error {
	var body io.Reader
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, api.base+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth("opencode", api.password)
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := api.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &openCodeStatusError{method: method, path: path, code: resp.StatusCode}
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}
