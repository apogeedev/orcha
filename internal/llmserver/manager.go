package llmserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"orcha/internal/config"
)

// Manager controls the lifecycle of a local llama-server process.
type Manager struct {
	cfg        config.LLM
	projectDir string
	logger     *slog.Logger
	cmd        *exec.Cmd
	waitDone   chan error
	logFile    *os.File
}

var (
	startupHealthTimeout = 60 * time.Second
	healthPollInterval   = 2 * time.Second
)

// New creates a Manager. logger may be nil (discards logs).
func New(cfg config.LLM, projectDir string, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Manager{cfg: cfg, projectDir: projectDir, logger: logger}
}

// repoModelDir resolves the per-repo model directory from a config.LLM,
// handling default path, env expansion, and tilde expansion.
func repoModelDir(cfg config.LLM) string {
	dir := cfg.ModelsDir
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, "local-llm", "models")
	}
	dir = os.ExpandEnv(dir)
	if strings.HasPrefix(dir, "~/") {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, dir[2:])
	}
	return filepath.Join(dir, filepath.Base(cfg.HFRepo))
}

// ModelFilePath resolves the GGUF model file path from a config.LLM.
func ModelFilePath(cfg config.LLM) string {
	return filepath.Join(repoModelDir(cfg), cfg.ModelFile)
}

// DraftModelFilePath resolves the MTP drafter GGUF path from a config.LLM.
// Returns "" when DraftModelFile is empty.
func DraftModelFilePath(cfg config.LLM) string {
	if cfg.DraftModelFile == "" {
		return ""
	}
	return filepath.Join(repoModelDir(cfg), cfg.DraftModelFile)
}

// PIDFile returns the path to the llama-server PID file.
func (m *Manager) PIDFile() string {
	return filepath.Join(m.projectDir, ".orcha", "llama-server.pid")
}

// Start launches the managed llama-server, reusing an existing one if healthy.
// It is a no-op when ManageServer is false.
func (m *Manager) Start(ctx context.Context) error {
	if !m.cfg.ManageServer {
		m.logger.Info("llmserver: manage-server=false, leaving llama-server to user")
		return nil
	}

	// Kill stale child left from a prior crash.
	if err := m.cleanupStalePID(); err != nil {
		m.logger.Warn("llmserver: stale PID cleanup error", slog.Any("err", err))
	}

	// Probe whether a healthy server matching our model is already up.
	if m.probeExisting(ctx) {
		m.logger.Info("llmserver: reusing existing llama-server", slog.Bool("reused", true))
		return nil
	}

	// Warn about competing servers on other ports.
	if others, _ := OtherLlamaServers(os.Getpid(), m.configPort()); len(others) > 0 {
		for _, s := range others {
			m.logger.Warn("llmserver: competing llama-server detected (possible RAM contention)",
				slog.Int("pid", s.PID), slog.String("cmd", s.Command))
		}
	}

	// Verify model file.
	modelPath := ModelFilePath(m.cfg)
	if _, err := os.Stat(modelPath); os.IsNotExist(err) {
		return fmt.Errorf("llmserver: model file not found at %s; run `orcha model pull`", modelPath)
	}

	// Warn on low RAM (best-effort).
	if ramGB, err := SystemRAMGB(); err == nil && m.cfg.MinRAMGB > 0 && ramGB < m.cfg.MinRAMGB {
		m.logger.Warn("llmserver: low system RAM",
			slog.Int("have_gb", ramGB), slog.Int("want_gb", m.cfg.MinRAMGB))
	}

	// Locate the server binary.
	binPath, err := exec.LookPath(m.cfg.ServerBinary)
	if err != nil {
		return fmt.Errorf("llmserver: %s not found in PATH; install via: brew install llama.cpp", m.cfg.ServerBinary)
	}

	port := m.configPort()
	args := m.buildArgs(modelPath)

	// Open log file.
	logPath := filepath.Join(m.projectDir, ".orcha", "llama-server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return fmt.Errorf("llmserver: open log: %w", err)
	}

	// Spawn in its own process group so Stop can signal the whole group.
	cmd := exec.Command(binPath, args...) //nolint:gosec
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("llmserver: start: %w", err)
	}
	m.cmd = cmd
	waitDone := make(chan error, 1)
	m.waitDone = waitDone
	m.logFile = logFile
	go func() {
		waitDone <- cmd.Wait()
		close(waitDone)
	}()

	// Write PID file for crash-recovery on next startup.
	if err := os.WriteFile(m.PIDFile(), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		m.logger.Warn("llmserver: write PID file failed", slog.Any("err", err))
	}

	// Wait until healthy.
	if err := m.waitHealthy(ctx, startupHealthTimeout); err != nil {
		_ = m.Stop(5 * time.Second)
		return fmt.Errorf("llmserver: server did not become healthy within %v: %w", startupHealthTimeout, err)
	}

	m.logger.Info("llmserver: started", slog.Int("pid", cmd.Process.Pid), slog.Int("port", port))
	return nil
}

// Stop sends SIGTERM to the server process group, waits up to timeout, then
// falls back to SIGKILL. It removes the PID file and closes the log.
func (m *Manager) Stop(timeout time.Duration) error {
	if m.cmd == nil || m.cmd.Process == nil {
		return nil
	}

	pgid := -m.cmd.Process.Pid

	if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		m.logger.Warn("llmserver: SIGTERM failed", slog.Any("err", err))
	}

	select {
	case <-m.waitDone:
	case <-time.After(timeout):
		_ = syscall.Kill(pgid, syscall.SIGKILL)
		<-m.waitDone
	}

	if m.logFile != nil {
		m.logFile.Close()
		m.logFile = nil
	}
	_ = os.Remove(m.PIDFile())
	m.cmd = nil
	m.waitDone = nil

	m.logger.Info("llmserver: stopped")
	return nil
}

// probeExisting returns true if the configured base URL serves /v1/models with
// our model alias listed in the response payload.
func (m *Manager) probeExisting(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	ok, err := m.probeModels(probeCtx)
	if err != nil && strings.Contains(err.Error(), "invalid JSON") {
		m.logger.Warn("llmserver: existing /v1/models response was not valid JSON", slog.Any("err", err))
	}
	return ok
}

// cleanupStalePID reads the PID file and kills the process if it still exists
// and looks like a llama-server leftover from a prior crash.
func (m *Manager) cleanupStalePID() error {
	data, err := os.ReadFile(m.PIDFile())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		_ = os.Remove(m.PIDFile())
		return nil
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		_ = os.Remove(m.PIDFile())
		return nil
	}
	// Signal 0: check liveness without sending a real signal.
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		_ = os.Remove(m.PIDFile())
		return nil
	}

	// Verify the process is actually a llama-server before killing it.
	if cmdLine, _ := processCmdLine(pid); !strings.Contains(cmdLine, "llama-server") {
		_ = os.Remove(m.PIDFile())
		return nil
	}

	m.logger.Info("llmserver: killing stale child from prior run", slog.Int("pid", pid))
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.Sleep(500 * time.Millisecond)
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = os.Remove(m.PIDFile())
	return nil
}

// waitHealthy polls /v1/models until it lists the configured model alias or
// timeout. A generic 2xx response is not enough: a different service may be
// bound to the same port while the child we spawned fails to bind.
func (m *Manager) waitHealthy(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return fmt.Errorf("timed out after %v: %w", timeout, lastErr)
			}
			return fmt.Errorf("timed out after %v", timeout)
		}

		if m.waitDone != nil {
			select {
			case err := <-m.waitDone:
				return fmt.Errorf("server process exited during startup: %v; check .orcha/llama-server.log", err)
			default:
			}
		}

		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		ok, err := m.probeModels(probeCtx)
		cancel()
		if ok {
			return nil
		}
		if err != nil {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(healthPollInterval):
		}
	}
}

func (m *Manager) probeModels(ctx context.Context) (bool, error) {
	probeURL := strings.TrimRight(m.cfg.BaseURL, "/") + "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("/v1/models returned status %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, fmt.Errorf("invalid JSON from /v1/models: %w", err)
	}
	for _, d := range payload.Data {
		if d.ID == m.cfg.Model {
			return true, nil
		}
	}
	return false, fmt.Errorf("/v1/models did not list configured model %q", m.cfg.Model)
}

// buildArgs constructs the llama-server argument list for the given model path,
// including MTP flags when the drafter file is present on disk.
func (m *Manager) buildArgs(modelPath string) []string {
	port := m.configPort()
	args := []string{
		"--model", modelPath,
		"--alias", m.cfg.Model,
		"--ctx-size", strconv.Itoa(m.cfg.CtxSize),
		"--port", strconv.Itoa(port),
	}
	args = append(args, m.cfg.ServerArgs...)
	if draftPath := DraftModelFilePath(m.cfg); draftPath != "" {
		if _, err := os.Stat(draftPath); err == nil {
			args = append(args,
				"--model-draft", draftPath,
				"--spec-type", "draft-mtp",
				"--spec-draft-n-max", strconv.Itoa(config.DefaultLLMSpecDraftNMax),
			)
		}
	}
	return args
}

// configPort extracts the port from cfg.BaseURL, defaulting to 8083.
func (m *Manager) configPort() int {
	u, err := url.Parse(m.cfg.BaseURL)
	if err != nil {
		return 8083
	}
	portStr := u.Port()
	if portStr == "" {
		return 8083
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 8083
	}
	return port
}
