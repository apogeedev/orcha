package agentruntime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// OpencodeWorkerCommand is the internal Orcha subcommand run in the worker pane.
const OpencodeWorkerCommand = "_opencode-worker"

// DefaultOpencodeReadyTimeout covers the server and TUI startup, kickoff
// submission, and the dispatcher's database ingestion and readiness polls.
const DefaultOpencodeReadyTimeout = 30 * time.Second

// RunOpencodeWorker opens OpenCode's persistent TUI and submits the initial
// turn through its local API. On OpenCode 1.19.6, "run --interactive" exits
// after one turn, and the TUI has no title or variant flags. The API also
// preserves prompt text verbatim when resuming, where the TUI ignores --prompt.
func RunOpencodeWorker(ctx context.Context, opts LaunchOptions, prompt, tmuxBinary string) error {
	payload := openCodePrompt{Variant: opts.Effort, Parts: []openCodeText{{Type: "text", Text: prompt}}}
	if opts.Model != "" {
		provider, model, ok := strings.Cut(opts.Model, "/")
		if !ok || provider == "" || model == "" {
			return fmt.Errorf("invalid OpenCode model %q", opts.Model)
		}
		payload.Model = &openCodeModel{ProviderID: provider, ModelID: model}
	}

	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	api := openCodeAPI{
		password:  rand.Text(),
		directory: dir,
		// Use a direct connection and never forward authentication on redirects.
		client: &http.Client{
			Transport:     &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	defer api.client.CloseIdleConnections()
	env := append(os.Environ(), "OPENCODE_SERVER_USERNAME=opencode", "OPENCODE_SERVER_PASSWORD="+api.password)
	timeout := opts.OpencodeReadyTimeout
	if timeout <= 0 {
		timeout = DefaultOpencodeReadyTimeout
	}
	startup, stopStartup := context.WithTimeout(ctx, timeout)
	defer stopStartup()

	id := opts.OpencodeSessionID
	if id == "" {
		id, err = api.createSession(startup, env, opts.CorrelationID)
		if err != nil {
			return fmt.Errorf("create OpenCode session: %w", err)
		}
	}
	port, err := openCodeLoopbackPort()
	if err != nil {
		return err
	}
	api.base = "http://127.0.0.1:" + port
	tuiArgs := []string{"--hostname", "127.0.0.1", "--port", port, "--no-mdns", "--auto", "--session", id}
	if opts.Model != "" {
		tuiArgs = append(tuiArgs, "--model", opts.Model)
	}

	tuiCtx, stopTUI := context.WithCancel(ctx)
	defer stopTUI()
	tui := exec.CommandContext(tuiCtx, Opencode.Command(), tuiArgs...)
	tui.Env = env
	tui.Stdin, tui.Stdout, tui.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := tui.Start(); err != nil {
		return fmt.Errorf("start OpenCode TUI: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- tui.Wait() }()
	submitted := make(chan error, 1)
	go func() {
		if err := waitForOpenCodeComposer(startup, tmuxBinary); err != nil {
			submitted <- err
			return
		}
		submitted <- api.request(startup, http.MethodPost, "/session/"+url.PathEscape(id)+"/prompt_async", payload, nil)
	}()

	select {
	case err := <-exited:
		if err != nil {
			return fmt.Errorf("OpenCode TUI exited before kickoff submission: %w", err)
		}
		return errors.New("OpenCode TUI exited before kickoff submission")
	case err := <-submitted:
		if err != nil {
			stopTUI()
			<-exited
			return fmt.Errorf("submit OpenCode kickoff: %w", err)
		}
	}
	stopStartup()
	return <-exited
}

type openCodeAPI struct {
	base      string
	password  string
	directory string
	client    *http.Client
}

type openCodeModel struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
}

type openCodeText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type openCodePrompt struct {
	Model   *openCodeModel `json:"model,omitempty"`
	Variant string         `json:"variant,omitempty"`
	Parts   []openCodeText `json:"parts"`
}

func (api openCodeAPI) createSession(ctx context.Context, env []string, title string) (id string, resultErr error) {
	serverCtx, stop := context.WithCancel(ctx)
	defer stop()
	server := exec.CommandContext(serverCtx, Opencode.Command(), "serve", "--hostname", "127.0.0.1", "--port", "0", "--no-mdns")
	server.Env = env
	// A child of a launcher script can inherit its output pipes.
	server.WaitDelay = time.Second
	var stderr openCodeStderrTail
	server.Stderr = &stderr
	out, err := server.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := server.Start(); err != nil {
		return "", err
	}
	closeOutput := context.AfterFunc(serverCtx, func() { _ = out.Close() })
	defer closeOutput()
	defer func() {
		stop()
		_ = server.Wait()
		if tail := strings.TrimSpace(string(stderr)); resultErr != nil && tail != "" {
			resultErr = fmt.Errorf("%w; OpenCode bootstrap stderr: %s", resultErr, tail)
		}
	}()

	scanner := bufio.NewScanner(out)
	for scanner.Scan() {
		address, found := strings.CutPrefix(scanner.Text(), "opencode server listening on http://127.0.0.1:")
		if !found {
			continue
		}
		port, err := strconv.ParseUint(address, 10, 16)
		if err != nil || port == 0 {
			return "", fmt.Errorf("invalid OpenCode server port")
		}
		api.base = "http://127.0.0.1:" + address
		var session struct{ ID string }
		err = api.request(ctx, http.MethodPost, "/session", map[string]string{"title": title}, &session)
		if err == nil && session.ID == "" {
			err = fmt.Errorf("OpenCode returned an empty session ID")
		}
		return session.ID, err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read OpenCode bootstrap server address: %w", err)
	}
	return "", fmt.Errorf("OpenCode bootstrap server did not report its listening address")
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

// The control server starts before the TUI subscribes to session events.
// Waiting for the auto-mode composer keeps the first permission request on
// the same native TUI event path as later turns.
// " auto · " is the composer footer rendered by OpenCode 1.19.6.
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
			return fmt.Errorf("waiting for OpenCode's auto-mode composer: %w", ctx.Err())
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
	query := url.Values{"directory": {api.directory}}
	req, err := http.NewRequestWithContext(ctx, method, api.base+path+"?"+query.Encode(), body)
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
		return fmt.Errorf("OpenCode %s %s returned HTTP %d", method, path, resp.StatusCode)
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}

func openCodeLoopbackPort() (string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer listener.Close()
	return strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), nil
}
