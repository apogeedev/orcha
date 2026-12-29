package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/config"
	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/dispatch"
	"orcha/internal/llm"
	"orcha/internal/runtime/workingstatus"
	"orcha/internal/runtime/workmonitor"
	"orcha/internal/tmux"
	"orcha/internal/trackerstore"
	"orcha/internal/webapi"
	webui "orcha/web_ui"
)

const (
	defaultWebAddr       = "127.0.0.1:8090"
	webShutdownTimeout   = 5 * time.Second
	webReadHeaderTimeout = 5 * time.Second
)

// bindWebListener binds addr and returns the listener. Callers that need the
// real bound address (e.g. when addr uses port 0) before wiring up other
// components should bind first and pass the listener to startWebServer,
// rather than passing addr to startWebServer directly.
func bindWebListener(addr string) (net.Listener, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("web: listen %s: %w", addr, err)
	}
	return listener, nil
}

type webDaemon interface {
	webapi.PauseStateAccessor
	webapi.AgentResetter
}

// startWebServer wires all HTTP routes onto listener and starts serving in a
// background goroutine. Returns the server (call Shutdown to stop it) and a
// buffered error channel that receives a non-nil error if the server crashes
// (closed when the goroutine exits). The actual listen address is logged —
// useful when the listener was bound with port 0.
func startWebServer(listener net.Listener, store *conversation.Store, trackerStore *trackerstore.Store, issueLabels []string, maxActive int, projectDir string, registry *agentcfg.Registry, dirSess *directorsess.Store, dirRuntime webapi.DirectorRuntime, tmuxSession string, mon webapi.WorkingMonitor, daemon webDaemon, llmClient *llm.Client, usageFetcher *webapi.UsageFetcher, codexUsageFetcher *webapi.CodexUsageFetcher, logger *slog.Logger) (*http.Server, <-chan error, error) {
	mux := http.NewServeMux()
	mux.Handle("/api/status", buildStatusHandler(trackerStore, registry, issueLabels, maxActive, daemon, logger))
	mux.Handle("POST /api/push", buildPushHandler(projectDir, logger))
	mux.Handle("/api/version", buildVersionHandler())
	mux.Handle("/api/config", buildConfigHandler(projectDir, logger))
	mux.Handle("/api/pause", webapi.PauseHandler(daemon, logger))
	mux.Handle("/api/issue/", buildIssueDetailHandler(trackerStore, registry, logger))
	mux.Handle("PATCH /api/issue/{id}", buildIssueRuntimeHandler(trackerStore, registry, logger))
	if daemon != nil {
		mux.Handle("POST /api/issue/{id}/reset-agent", webapi.AgentResetHandler(daemon, logger))
	}
	mux.Handle("GET /api/runtimes", webapi.RuntimesHandler(registry, logger))
	mux.Handle("/api/attachment/", webapi.AttachmentHandler(trackerStore, logger))
	mux.Handle("/api/agents/search", buildAgentSearchHandler(trackerStore, issueLabels, logger))
	agentLocks := &webapi.AgentWindowLocks{}
	mux.Handle("/api/agents", buildAgentsHandler(trackerStore, store, registry, issueLabels, tmuxSession, agentLocks, logger, daemon))
	mux.Handle("POST /api/agents/{name}/answer-prompt", webapi.AgentAnswerPromptHandler(tmux.New(), tmuxSession, agentLocks, logger))
	// Card workers have no director session: this runtime only drives keystrokes.
	agentDriver := directorsess.NewRuntime(nil, tmux.New(), registry, tmuxSession, projectDir, "", nil)
	mux.Handle("POST /api/agents/{window}/answer-question", webapi.AgentAnswerQuestionHandler(tmux.New(), agentDriver, store, tmuxSession, agentLocks, logger))
	mux.Handle("GET /api/agents/{window}/answer-question", webapi.AgentQuestionStateHandler(tmux.New(), store, tmuxSession, logger))
	mux.Handle("/api/agent/", buildAgentOutputHandler(projectDir, store, logger))
	mux.Handle("/api/conversations", webapi.ConversationsHandler(store, logger))
	mux.Handle("GET /api/conversation/{cardID}/messages", webapi.MessagesHandler(store, buildAgentWorkingStatusFn(projectDir, mon), logger))
	mux.Handle("/api/conversation/", webapi.ConversationHandler(store, logger))
	webapi.DirectorHandlers(mux, registry, dirSess, store, dirRuntime, mon, logger, llmClient, projectDir, webapi.BuildInfo{Version: Version, Commit: Commit})
	mux.Handle("/api/usage", webapi.UsageHandler(usageFetcher, codexUsageFetcher, logger))
	mux.Handle("/", webui.DashboardHandler())

	srv := &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           mux,
		ReadHeaderTimeout: webReadHeaderTimeout,
	}

	logger.Info("web.started", "addr", listener.Addr().String())

	errCh := make(chan error, 1)
	go func() {
		defer close(errCh)
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	return srv, errCh, nil
}

// buildVersionHandler pre-serialises the version payload once and serves it on every request.
func buildVersionHandler() http.Handler {
	b, _ := json.Marshal(struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}{Version: Version, Commit: Commit})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(b)
	})
}

// buildConfigHandler returns project config metadata. Config is loaded lazily
// on every request; failures surface as a JSON 500.
func buildConfigHandler(projectDir string, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg, err := config.Load(projectDir)
		if err != nil {
			logger.Warn("api.config.config_error", "err", err)
			writeJSONErr(w, http.StatusInternalServerError, err)
			return
		}
		b, _ := json.Marshal(struct {
			Project struct {
				Name string `json:"name"`
			} `json:"project"`
			AskUserEmail bool `json:"ask_user_email"`
		}{
			Project: struct {
				Name string `json:"name"`
			}{Name: cfg.Project.Name},
			AskUserEmail: cfg.AskUserEmail,
		})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(b)
	})
}

// buildStatusHandler wires the webapi handler against the daemon's open
// trackerstore handle. Unlike the former bd-subprocess CommandLister, the
// store is opened once at daemon startup, so requests read the shared handle
// directly instead of shelling out or reloading project config per request.
func buildStatusHandler(store *trackerstore.Store, registry *agentcfg.Registry, issueLabels []string, maxActive int, daemon webapi.PauseStateAccessor, logger *slog.Logger) http.Handler {
	lister := &webapi.StoreLister{Store: store, IssueLabels: issueLabels, Registry: registry}
	return webapi.StatusHandler(lister, maxActive, daemon, logger)
}

func buildPushHandler(projectDir string, logger *slog.Logger) http.Handler {
	return webapi.PushHandler(webapi.DefaultGitRunner, projectDir, logger)
}

func buildIssueDetailHandler(store *trackerstore.Store, registry *agentcfg.Registry, logger *slog.Logger) http.Handler {
	lister := &webapi.StoreLister{Store: store, Registry: registry}
	return webapi.IssueDetailHandler(lister, logger)
}

// buildIssueRuntimeHandler wires the card agent PATCH against the daemon's
// open trackerstore handle and the agent registry that validates the
// requested agent name.
func buildIssueRuntimeHandler(store *trackerstore.Store, registry *agentcfg.Registry, logger *slog.Logger) http.Handler {
	lister := &webapi.StoreLister{Store: store, Registry: registry}
	return webapi.IssueRuntimeHandler(registry, lister, logger)
}

func buildAgentsHandler(store *trackerstore.Store, convStore *conversation.Store, registry *agentcfg.Registry, issueLabels []string, tmuxSession string, locks *webapi.AgentWindowLocks, logger *slog.Logger, resetter webapi.AgentResetter) http.Handler {
	lister := &webapi.StoreLister{Store: store, IssueLabels: issueLabels, Registry: registry}
	return webapi.AgentsHandler(tmux.New(), tmuxSession, lister, logger, webapi.WithUsageLimits(convStore), webapi.WithAgentResets(resetter), webapi.WithAgentWindowLocks(locks))
}

func buildAgentSearchHandler(store *trackerstore.Store, issueLabels []string, logger *slog.Logger) http.Handler {
	lister := &webapi.StoreLister{Store: store, IssueLabels: issueLabels}
	return webapi.AgentSearchHandler(lister, logger)
}

func buildAgentOutputHandler(projectDir string, store *conversation.Store, logger *slog.Logger) http.Handler {
	return buildPaneOutputHandler(projectDir, store, "", logger)
}

func buildPaneOutputHandler(projectDir string, store *conversation.Store, window string, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg, err := config.Load(projectDir)
		if err != nil {
			logger.Warn("api.pane.config_error", "err", err)
			writeJSONErr(w, http.StatusInternalServerError, err)
			return
		}
		webapi.PaneOutputHandler(
			store,
			cfg.Project.Name,
			window,
			webapi.NoAssignments{},
			logger,
		).ServeHTTP(w, r)
	})
}

// buildAgentWorkingStatusFn returns a WorkingStatusFn that resolves a
// cardID to its deterministic worker window (the window whose name carries
// the card ID) and delegates to the monitor. Returns nil when mon is nil.
func buildAgentWorkingStatusFn(projectDir string, mon webapi.WorkingMonitor) webapi.WorkingStatusFn {
	if mon == nil {
		return nil
	}
	return func(ctx context.Context, cardID string) workingstatus.Status {
		cfg, err := config.Load(projectDir)
		if err != nil {
			return workingstatus.Status{}
		}
		windows, err := tmux.New().ListWindows(ctx, cfg.Project.Name)
		if err != nil {
			return workingstatus.Status{}
		}
		for _, w := range windows {
			for _, field := range strings.Fields(w.Name) {
				if field == cardID {
					return mon.Status(w.ID)
				}
			}
		}
		return workingstatus.Status{}
	}
}

// tmuxWorkerSource derives worker windows from tmux directly: 2.0 stores no
// assignments file, and worker windows are identified by their deterministic
// "[<role>] <card-id> ..." names.
//
// The runtime family is resolved from the window's explicit CardID binding (the
// cardIDWindowOption tmux window option), never from the window title/name,
// from the card's runtime:<family> label. Card lookups are cached by window
// instance so a replacement can pick up its new family.
type tmuxWorkerSource struct {
	session string
	store   *trackerstore.Store
	logger  *slog.Logger

	cache map[string]string // window instance -> runtime family
}

func (s *tmuxWorkerSource) Windows(ctx context.Context) []workmonitor.WorkerWindow {
	if s.session == "" {
		return nil
	}
	windows, err := tmux.New().ListWindows(ctx, s.session)
	if err != nil {
		return nil
	}
	out := make([]workmonitor.WorkerWindow, 0, len(windows))
	current := make(map[string]string, len(windows))
	for _, w := range windows {
		if strings.HasPrefix(w.Name, "[") {
			name := s.agentNameForWindow(ctx, w)
			out = append(out, workmonitor.WorkerWindow{Window: w.ID, AgentName: name})
			if w.Instance != "" && name != "" {
				current[w.Instance] = name
			}
		}
	}
	s.cache = current
	return out
}

// agentNameForWindow reads metadata after any in-progress launch has recorded it.
func (s *tmuxWorkerSource) agentNameForWindow(ctx context.Context, window tmux.Window) string {
	if window.CardID == "" {
		return ""
	}
	if name, ok := s.cache[window.Instance]; ok {
		return name
	}
	unlock := dispatch.LockRuntime()
	defer unlock()
	return s.lookupRuntime(ctx, window.CardID)
}

func (s *tmuxWorkerSource) lookupRuntime(ctx context.Context, cardID string) string {
	if s.store == nil {
		return ""
	}
	card, err := s.store.GetCard(ctx, cardID)
	if err != nil {
		s.logger.Warn("workmonitor.card_lookup_failed", "card_id", cardID, "err", err)
		return ""
	}
	name := runtimeLabelValue(card.Labels)
	if name == "" {
		s.logger.Warn("workmonitor.missing_runtime_label", "card_id", cardID)
	}
	return name
}

// runtimeLabelValue reads a card's runtime:<family> label value. Labels
// are the sole source of runtime identity; window titles are display-only
// and are never parsed for this.
func runtimeLabelValue(labels []string) string {
	const prefix = "runtime:"
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if v, ok := strings.CutPrefix(l, prefix); ok {
			switch v = strings.TrimSpace(v); v {
			case "claude", "codex", "opencode":
				return v
			}
		}
	}
	return ""
}

// newWorkMonitor creates and starts a Monitor that tracks all director and
// worker panes. Returns nil when tmuxClient is nil or tmuxSession is empty.
func newWorkMonitor(ctx context.Context, tmuxClient webapi.TmuxClient, tmuxSession string, dirStore *directorsess.Store, trackerStore *trackerstore.Store, logger *slog.Logger) *workmonitor.Monitor {
	if tmuxClient == nil || tmuxSession == "" {
		return nil
	}
	worker := &tmuxWorkerSource{session: tmuxSession, store: trackerStore, logger: logger}
	mon := workmonitor.New(tmuxClient, tmuxSession, dirStore, worker)
	mon.Start(ctx)
	return mon
}

func writeJSONErr(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`, err.Error())
}

// serveWeb runs srv on listener until ctx is cancelled, then shuts it down
// with webShutdownTimeout.
func serveWeb(ctx context.Context, logger *slog.Logger, srv *http.Server, listener net.Listener, stdout io.Writer) error {
	logger.Info("web.started", "addr", listener.Addr().String())
	_, _ = fmt.Fprintf(stdout, "orcha web listening on http://%s/\n", listener.Addr().String())

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		logger.Info("web.shutting_down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), webShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("web: shutdown: %w", err)
		}
		<-errCh
		logger.Info("web.shutdown")
		return nil
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("web: serve: %w", err)
		}
		return nil
	}
}
