package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"orcha/internal/agentruntime"
	"orcha/internal/classifier"
	"orcha/internal/config"
	"orcha/internal/conversation"
	"orcha/internal/directorsess"
	"orcha/internal/dispatch"
	"orcha/internal/gitworktree"
	"orcha/internal/llm"
	"orcha/internal/llmserver"
	"orcha/internal/roles"
	"orcha/internal/testversion"
	"orcha/internal/tmux"
	"orcha/internal/trackerstore"
	"orcha/internal/webapi"

	"github.com/apogeedev/bdd"
)

const daemonShutdownTimeout = 5 * time.Second

// issueDispatcher is the reconciliation-loop surface the daemon drives: one
// startup pass, then the periodic loop, then a graceful spawn drain.
type issueDispatcher interface {
	Reconcile(ctx context.Context) error
	Run(ctx context.Context) error
	WaitForSpawns(ctx context.Context) error
}

func main() {
	os.Exit(run(os.Args[0], os.Args[1:], os.Stdout, os.Stderr))
}

const topLevelHelp = `orcha — coordinate project work tracked in bdd

Usage:
  orcha <command> [flags]

Commands:
  init          Initialize a new orcha project in the current directory
  setup         Interactive bootstrap wizard (run after init)
  daemon        Run the orcha dispatcher daemon
  doctor        Check (and optionally fix) local orcha setup
  model pull    Download the default local LLM model
  db init       Create the local bdd workspace
  hook pretooluse  Forward a Claude Code PreToolUse event to the daemon
  version       Print orcha version and commit
  test-version  Print the internal test-version index

Run "orcha <command> --help" for command-specific usage.
See docs/development.md for build and dev-loop instructions.
`

func printTopLevelHelp(w io.Writer) {
	_, _ = fmt.Fprint(w, topLevelHelp)
}

func run(program string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printTopLevelHelp(stderr)
		return 1
	}
	if args[0] == "--help" || args[0] == "-h" {
		printTopLevelHelp(stdout)
		return 0
	}
	switch args[0] {
	case agentruntime.OpencodeWorkerCommand:
		flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
		flags.SetOutput(stderr)
		var opts agentruntime.LaunchOptions
		tmuxBinary := flags.String("tmux", "tmux", "")
		flags.StringVar(&opts.OpencodeSessionID, "session", "", "")
		flags.StringVar(&opts.CorrelationID, "title", "", "")
		flags.StringVar(&opts.Model, "model", "", "")
		flags.StringVar(&opts.Effort, "variant", "", "")
		flags.DurationVar(&opts.OpencodeReadyTimeout, "ready-timeout", agentruntime.DefaultOpencodeReadyTimeout, "")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 1 {
			fmt.Fprintln(stderr, "Error: invalid OpenCode worker launch arguments")
			return 1
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM)
		defer stop()
		if err := agentruntime.RunOpencodeWorker(ctx, opts, flags.Arg(0), *tmuxBinary); err != nil {
			fmt.Fprintln(stderr, "Error:", err)
			return 1
		}
		return 0
	case "version":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			_, _ = fmt.Fprintln(stderr, "Usage: orcha version\n\nPrints the orcha binary version and embedded commit SHA.")
			return 0
		}
		if len(args) != 1 {
			_, _ = fmt.Fprintf(stderr, "orcha version: unexpected arguments: %s\n", strings.Join(args[1:], " "))
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "orcha %s (commit %s)\n", Version, Commit)
		return 0
	case "test-version":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			_, _ = fmt.Fprintln(stderr, "Usage: orcha test-version\n\nPrints the internal test-version index. Used for testing build freshness.")
			return 0
		}
		if len(args) != 1 {
			_, _ = fmt.Fprintf(stderr, "orcha test-version: unexpected arguments: %s\n", strings.Join(args[1:], " "))
			return 1
		}
		_, _ = fmt.Fprintln(stdout, testversion.Index)
		return 0
	case "daemon":
		if err := runDaemon(args[1:], stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "db":
		return runDB(args[1:], stdout, stderr)
	case "init":
		if err := runInit(args[1:], stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "setup":
		if err := runSetup(args[1:], os.Stdin, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "model":
		if err := runModel(args[1:], stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "hook":
		if err := runHook(args[1:], stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "doctor":
		if err := runDoctor(args[1:], stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "orcha: unknown command %q\n\n", args[0])
		printTopLevelHelp(stderr)
		return 1
	}
}

func runDaemon(args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: orcha daemon [flags]\n\nRuns the orcha dispatcher daemon. Reads .orcha/config.yaml from the current\ndirectory, manages a local llama-server, and dispatches ready bdd cards to\nagent workers in tmux windows. See docs/config.md for configuration details.\n\nFlags:\n")
		flags.PrintDefaults()
	}

	once := flags.Bool("once", false, "process the current ready issues once, then exit")
	logFormat := flags.String("log-format", "text", "log output format: text or json")
	webAddr := flags.String("web-addr", "", "address for the web UI server (host:port; defaults to config.DefaultWebAddr)")
	startStopped := flags.Bool("start-stopped", false, "start the daemon in a paused state (no new agents dispatched until resumed)")
	var labelFlags stringListFlag
	flags.Var(&labelFlags, "label", "only dispatch bdd cards carrying this label (repeatable; AND-combined with dispatch.issue-labels from config)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("daemon: unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	handler, err := buildLogHandler(*logFormat, stderr)
	if err != nil {
		return err
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("daemon: get working directory: %w", err)
	}

	cfg, err := config.Load(projectDir)
	if err != nil {
		return err
	}

	if err := conversation.EnsureDirs(projectDir); err != nil {
		return fmt.Errorf("daemon: ensure conversation-history dirs: %w", err)
	}

	bindAddr := resolveWebAddr(*webAddr)

	cfg.Dispatch.IssueLabels = mergeLabels(cfg.Dispatch.IssueLabels, labelFlags)

	counter := newCountingHandler(handler)
	logger := slog.New(counter)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return executeDaemon(ctx, logger, counter, projectDir, cfg, *once, bindAddr, *startStopped)
}

// resolveWebAddr returns the address the daemon should bind: the trimmed
// --web-addr flag value if non-empty, else config.DefaultWebAddr. Since the
// daemon propagates its own resolved address to the hook via ORCHA_WEB_ADDR,
// there is no config value to reconcile against.
func resolveWebAddr(explicit string) string {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		return explicit
	}
	return config.DefaultWebAddr
}

// buildLogHandler returns a slog.Handler matching the requested format. Unknown
// formats are rejected with a usage error so a typo like --log-format=jsno
// fails loudly instead of silently falling back to text.
func buildLogHandler(format string, w io.Writer) (slog.Handler, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "text":
		return slog.NewTextHandler(w, nil), nil
	case "json":
		return slog.NewJSONHandler(w, nil), nil
	default:
		return nil, fmt.Errorf("daemon: invalid --log-format %q: must be \"text\" or \"json\"", format)
	}
}

// mergeLabels unions two label slices preserving first-seen order.
func mergeLabels(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, src := range [][]string{a, b} {
		for _, label := range src {
			label = strings.TrimSpace(label)
			if label == "" {
				continue
			}
			if _, ok := seen[label]; ok {
				continue
			}
			seen[label] = struct{}{}
			out = append(out, label)
		}
	}
	return out
}

type stringListFlag []string

func (s *stringListFlag) String() string {
	if s == nil {
		return ""
	}
	return strings.Join(*s, ",")
}

func (s *stringListFlag) Set(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	*s = append(*s, v)
	return nil
}

func executeDaemon(ctx context.Context, logger *slog.Logger, counter *countingHandler, projectDir string, cfg config.Config, once bool, webAddr string, startStopped bool) error {
	startTime := time.Now()
	logger.Info("startup.begin",
		slog.Int("pid", os.Getpid()),
		slog.String("version", Version),
		slog.String("config_path", cfg.Path),
	)

	if dirtyFiles, err := gitworktree.DirtyFiles(ctx, projectDir); err != nil {
		return fmt.Errorf("daemon: check primary checkout: %w", err)
	} else if len(dirtyFiles) > 0 {
		logger.Error("startup.primary_dirty",
			slog.String("dir", projectDir),
			slog.Any("files", dirtyFiles),
		)
		return fmt.Errorf("daemon: primary checkout %q has uncommitted changes; commit or discard them before starting:\n  %s",
			projectDir, strings.Join(dirtyFiles, "\n  "))
	}

	workspacePath := strings.TrimSpace(cfg.Workspace.Path)
	if workspacePath == "" {
		workspacePath = projectDir
	}
	store, err := trackerstore.Open(ctx, workspacePath)
	if err != nil {
		return fmt.Errorf("daemon: open tracker workspace: %w", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := store.GetRune(ctx, conventionsRuneKey); err != nil {
		if errors.Is(err, bdd.ErrNotFound) {
			return fmt.Errorf("daemon: project not fully configured. Run `orcha setup` to finish bootstrapping.")
		}
		return fmt.Errorf("daemon: read %s rune: %w", conventionsRuneKey, err)
	}

	mgr := llmserver.New(cfg.LLM, projectDir, logger)
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("daemon: start llama-server: %w", err)
	}
	defer func() { _ = mgr.Stop(5 * time.Second) }()

	conversationStore, err := conversation.Open(projectDir)
	if err != nil {
		return fmt.Errorf("daemon: open conversation store: %w", err)
	}
	defer conversationStore.Close()

	dirSessStore, err := directorsess.Open(projectDir)
	if err != nil {
		return fmt.Errorf("daemon: open director sessions store: %w", err)
	}
	defer func() { _ = dirSessStore.Shutdown() }()

	tmuxOpts := []tmux.Option{tmux.WithConversationCapture(projectDir, conversationStore, logger)}
	tmuxClient := tmux.New(tmuxOpts...)
	if err := tmuxClient.EnsureSession(ctx, cfg.Project.Name); err != nil {
		return fmt.Errorf("daemon: ensure tmux session %q: %w", cfg.Project.Name, err)
	}
	if err := tmuxClient.RegisterDirectorCapture(ctx, cfg.Project.Name); err != nil {
		return fmt.Errorf("daemon: register director conversation capture: %w", err)
	}
	if err := directorsess.ReconcileCaptures(ctx, conversationStore, dirSessStore, tmuxClient, cfg.Project.Name, logger); err != nil {
		return fmt.Errorf("daemon: reconcile director captures: %w", err)
	}
	projectWindows, err := tmuxClient.ListWindows(ctx, cfg.Project.Name)
	if err != nil {
		return fmt.Errorf("daemon: list tmux windows for capture reconcile: %w", err)
	}
	liveWindowIDs := make([]string, len(projectWindows))
	for i, w := range projectWindows {
		liveWindowIDs[i] = w.ID
	}
	if err := conversation.ReconcileWorkerCaptures(ctx, conversationStore, liveWindowIDs, logger); err != nil {
		return fmt.Errorf("daemon: reconcile worker captures: %w", err)
	}

	// One fetcher per provider, shared by /api/usage and the dispatcher so
	// both read the same cache.
	usageFetcher := webapi.NewUsageFetcher("", 0)
	codexUsageFetcher := webapi.NewCodexUsageFetcher("", 0)

	dispatcher, err := dispatch.New(
		dispatch.Config{
			Session:             cfg.Project.Name,
			ProjectDir:          projectDir,
			WorkspaceDir:        workspacePath,
			MaxActive:           cfg.Dispatch.MaxActive,
			Interval:            cfg.Dispatch.PollInterval,
			ReadyTimeout:        cfg.Dispatch.ReadyTimeout,
			ReadyPollInterval:   cfg.Dispatch.ReadyPollInterval,
			IssueLabels:         cfg.Dispatch.IssueLabels,
			Registry:            cfg.Registry,
			Usage:               usageSource{claude: usageFetcher, codex: codexUsageFetcher, logger: logger},
			FallbackThreshold:   cfg.FallbackThreshold,
			ConversationStore:   conversationStore,
			SendVerifiedPrompts: true,
		},
		store,
		classifier.NewWithRegistry(llmRoleDecider{client: llm.New(cfg.LLM.BaseURL, cfg.LLM.Model)}, cfg.Registry),
		roles.NewDiscoverer(projectDir, roles.WithStore(store)),
		tmuxClient,
		nil,
		logger,
	)
	if err != nil {
		return fmt.Errorf("daemon: build dispatcher: %w", err)
	}
	if startStopped {
		dispatcher.Pause()
		logger.Info("startup.paused", slog.String("reason", "--start-stopped flag"))
	}

	ingestCtx, cancelIngest := context.WithCancel(ctx)
	ingestDone := make(chan struct{})
	defer func() {
		cancelIngest()
		<-ingestDone
	}()
	ingester := conversation.NewIngester(conversationStore, 0)
	go func() {
		defer close(ingestDone)
		if err := ingester.Run(ingestCtx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Warn("conversation.ingest.stopped", slog.Any("err", err))
		}
	}()

	if cfg.Dispatch.LLMHealthcheckInterval != 0 {
		hc := llm.NewHealthChecker(
			llm.NewURLProbe(cfg.LLM.BaseURL),
			cfg.Dispatch.LLMHealthcheckInterval,
			logger,
		)
		go hc.Run(ctx)
	}

	// Bind the web listener up front so the Director runtime is wired with
	// the real bound address (listener.Addr().String()) rather than the raw
	// --web-addr flag value, which may be an ephemeral/wildcard port like
	// "127.0.0.1:0" that no other process can dial.
	webListener, err := bindWebListener(webAddr)
	if err != nil {
		return fmt.Errorf("daemon: start web server: %w", err)
	}
	resolvedWebAddr := webListener.Addr().String()
	if exe, err := os.Executable(); err != nil {
		logger.Warn("daemon.question_hook_disabled", slog.Any("err", err))
	} else {
		tmuxClient.EnableQuestionHook(exe, resolvedWebAddr)
	}

	dirRuntime := directorsess.NewRuntime(dirSessStore, tmuxClient, cfg.Registry, cfg.Project.Name, projectDir, resolvedWebAddr, conversationStore)

	// Create daemonCtx before the web server so the working monitor can use it.
	daemonCtx, cancelDaemon := context.WithCancelCause(ctx)
	defer cancelDaemon(nil)

	titleClient := llm.New(cfg.LLM.BaseURL, cfg.LLM.Model)
	mon := newWorkMonitor(daemonCtx, tmuxClient, cfg.Project.Name, dirSessStore, store, logger)
	webSrv, webErrCh, err := startWebServer(webListener, conversationStore, store, cfg.Dispatch.IssueLabels, cfg.Dispatch.MaxActive, projectDir, cfg.Registry, dirSessStore, dirRuntime, cfg.Project.Name, mon, dispatcher, titleClient, usageFetcher, codexUsageFetcher, logger)
	if err != nil {
		return fmt.Errorf("daemon: start web server: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), daemonShutdownTimeout)
		defer cancel()
		_ = webSrv.Shutdown(shutdownCtx)
	}()

	// Cancel daemonCtx with the web error so the dispatch loop stops and we
	// can surface the right exit error.
	go func() {
		select {
		case <-daemonCtx.Done():
		case webErr := <-webErrCh:
			if webErr != nil {
				logger.Error("web.fatal", slog.Any("err", webErr))
				cancelDaemon(fmt.Errorf("daemon: web server: %w", webErr))
			}
		}
	}()

	llmStatus := "healthy"
	probeCtx, probeCancel := context.WithTimeout(daemonCtx, llm.HealthcheckProbeTimeout)
	if err := llm.NewURLProbe(cfg.LLM.BaseURL)(probeCtx); err != nil {
		llmStatus = "unreachable"
	}
	probeCancel()
	logger.Info("daemon.started",
		slog.Int("concurrency", cfg.Dispatch.MaxActive),
		slog.String("localllm", llmStatus),
	)

	if once {
		return runOnce(daemonCtx, logger, dispatcher, counter)
	}

	if err := runForever(daemonCtx, logger, startTime, dispatcher); err != nil {
		return err
	}
	// Only surface the cancellation cause if it came from a web server crash,
	// not from a normal SIGINT/SIGTERM (which propagates context.Canceled from
	// the parent signal.NotifyContext).
	if cause := context.Cause(daemonCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}

func runOnce(ctx context.Context, logger *slog.Logger, dispatcher issueDispatcher, counter *countingHandler) error {
	if err := dispatcher.Reconcile(ctx); err != nil {
		return fmt.Errorf("daemon: reconcile once: %w", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), daemonShutdownTimeout)
	defer cancel()
	if err := dispatcher.WaitForSpawns(shutdownCtx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("daemon: wait for spawns: %w", err)
	}
	if failures := counter.Count(); failures > 0 {
		return fmt.Errorf("daemon: completed with %d dispatch error(s)", failures)
	}
	logger.Info("daemon.once_complete")
	return nil
}

func runForever(ctx context.Context, logger *slog.Logger, startTime time.Time, dispatcher issueDispatcher) error {
	// Startup contract: one full reconciliation pass must succeed before the
	// periodic loop begins; the daemon never dispatches against partially
	// reconciled state.
	if err := dispatcher.Reconcile(ctx); err != nil {
		return fmt.Errorf("daemon: startup reconciliation: %w", err)
	}
	logger.Info("startup.complete",
		slog.Int64("duration_ms", time.Since(startTime).Milliseconds()),
	)

	if err := dispatcher.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("daemon: dispatch loop: %w", err)
	}

	logger.Info("daemon.shutting_down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), daemonShutdownTimeout)
	defer cancel()
	if err := dispatcher.WaitForSpawns(shutdownCtx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("daemon: wait for spawns: %w", err)
	}
	return nil
}

type llmRoleDecider struct {
	client *llm.Client
}

func (d llmRoleDecider) PickRole(ctx context.Context, title, description string, allowed []string) (string, error) {
	system := fmt.Sprintf(
		"You are a router. Given a task, pick exactly one of: %s. Respond with only the tag, lowercase, no punctuation.",
		strings.Join(allowed, ", "),
	)
	user := fmt.Sprintf("Title: %s\nDescription: %s", title, description)
	return d.client.ChatOnce(ctx, system, user, llm.WithMaxTokens(10))
}

type countingState struct {
	mu    sync.Mutex
	count int
}

// countingHandler wraps a slog.Handler and counts records at ERROR level or
// above. Used by --once mode to fail loud when dispatch surfaced errors only
// through structured logs. Counter state is shared across any derived handlers
// produced by WithAttrs / WithGroup so a single Count() sees every failure.
type countingHandler struct {
	inner slog.Handler
	state *countingState
}

func newCountingHandler(inner slog.Handler) *countingHandler {
	return &countingHandler{
		inner: inner,
		state: &countingState{},
	}
}

func (h *countingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *countingHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelError {
		h.state.mu.Lock()
		h.state.count++
		h.state.mu.Unlock()
	}
	return h.inner.Handle(ctx, record)
}

func (h *countingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &countingHandler{inner: h.inner.WithAttrs(attrs), state: h.state}
}

func (h *countingHandler) WithGroup(name string) slog.Handler {
	return &countingHandler{inner: h.inner.WithGroup(name), state: h.state}
}

func (h *countingHandler) Count() int {
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	return h.state.count
}
