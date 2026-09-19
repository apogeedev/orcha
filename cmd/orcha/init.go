package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"orcha/internal/config"
	"orcha/internal/llmserver"
	"orcha/internal/projectdb"
	"orcha/internal/projecthook"
)

const defaultConcurrencyCap = 1

const runtimeGitignoreContents = `worktrees/
llama-server.log
llama-server.pid
conversation_history/
director_sessions/
`

func runInit(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: orcha init [flags]\n\nInitializes a new orcha project in the current directory. Creates\n.orcha/config.yaml and wires up the Claude Code pre-tool-use hook.\nSkips silently if .orcha/config.yaml already exists.\n\nFlags:\n")
		flags.PrintDefaults()
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("init: get working directory: %w", err)
	}

	name := flags.String("name", filepath.Base(projectDir), "project name (default: current directory basename)")
	concurrency := flags.Int("concurrency-cap", defaultConcurrencyCap, "max concurrent dispatches")
	llamaURL := flags.String("llama-url", config.DefaultLLMBaseURL, "local LLM base URL")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("init: unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("init: resolve executable path: %w", err)
	}
	if err := projecthook.EnsureAskUserQuestionHook(filepath.Join(projectDir, ".claude", "settings.json"), exe); err != nil {
		return err
	}

	configPath := filepath.Join(projectDir, config.DefaultRelativePath)
	if _, err := os.Stat(configPath); err == nil {
		cfg, loadErr := config.Load(projectDir)
		if loadErr != nil {
			return fmt.Errorf("init: load existing config: %w", loadErr)
		}
		if _, initErr := projectdb.Init(context.Background(), projectdb.InitOptions{
			ProjectDir: projectDir,
			Name:       cfg.Project.Name,
		}); initErr != nil {
			return initErr
		}
		_, _ = fmt.Fprintf(stderr, "orcha init: %s already exists; leaving it alone.\n", configPath)
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("init: stat %s: %w", configPath, err)
	}

	resolvedName := strings.TrimSpace(*name)
	if resolvedName == "" {
		return fmt.Errorf("init: --name may not be empty")
	}
	if *concurrency < 1 {
		return fmt.Errorf("init: --concurrency-cap must be >= 1")
	}
	if strings.TrimSpace(*llamaURL) == "" {
		return fmt.Errorf("init: --llama-url may not be empty")
	}
	if err := writeConfig(configPath, resolvedName, *concurrency, strings.TrimSpace(*llamaURL)); err != nil {
		return err
	}
	if err := writeRuntimeGitignore(filepath.Join(projectDir, ".orcha", ".gitignore")); err != nil {
		return err
	}

	prefix, err := projectdb.Init(context.Background(), projectdb.InitOptions{
		ProjectDir: projectDir,
		Name:       resolvedName,
	})
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(stdout, "Initialized orcha project %q (bdd workspace prefix %q).\n", resolvedName, prefix)

	// Check whether the model file and server binary are ready.
	defaultLLM := config.LLM{
		ManageServer: true,
		HFRepo:       config.DefaultLLMHFRepo,
		ModelFile:    config.DefaultLLMModelFile,
		CtxSize:      config.DefaultLLMCtxSize,
		MinRAMGB:     config.DefaultLLMMinRAMGB,
		ServerBinary: config.DefaultLLMServerBinary,
	}
	modelPath := llmserver.ModelFilePath(defaultLLM)
	if _, err := os.Stat(modelPath); os.IsNotExist(err) {
		_, _ = fmt.Fprintf(stdout, "\nModel file not found at %s.\nRun `orcha model pull` to download (~6.7 GB).\n", modelPath)
	}
	if _, err := exec.LookPath(config.DefaultLLMServerBinary); err != nil {
		_, _ = fmt.Fprintln(stdout, "Note: llama-server not found in PATH. Install via: brew install llama.cpp")
	}

	_, _ = fmt.Fprintln(stdout, "\nRun `orcha setup` to finish bootstrapping.")
	return nil
}

func writeConfig(path, name string, concurrency int, llamaURL string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("init: create config dir: %w", err)
	}
	home, _ := os.UserHomeDir()
	modelsDir := filepath.Join(home, "local-llm", "models")
	contents := fmt.Sprintf(`project:
  name: %s
dispatch:
  max-active: %d
llm:
  base-url: %s
  model: %s
  manage-server: true
  models-dir: %s
  hf-repo: %s
  model-file: %s
  draft-model-file: %s
  ctx-size: %d
  min-ram-gb: %d
  server-binary: %s
  server-args:
    - --temp
    - "1.0"
    - --top-p
    - "0.95"
    - --min-p
    - "0.01"
    - --top-k
    - "64"
`, name, concurrency, llamaURL,
		config.DefaultLLMModel,
		modelsDir,
		config.DefaultLLMHFRepo,
		config.DefaultLLMModelFile,
		config.DefaultLLMDraftModelFile,
		config.DefaultLLMCtxSize,
		config.DefaultLLMMinRAMGB,
		config.DefaultLLMServerBinary)
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		return fmt.Errorf("init: write %s: %w", path, err)
	}
	return nil
}

func writeRuntimeGitignore(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("init: stat %s: %w", path, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("init: create runtime dir: %w", err)
	}
	if err := os.WriteFile(path, []byte(runtimeGitignoreContents), 0o644); err != nil {
		return fmt.Errorf("init: write %s: %w", path, err)
	}
	return nil
}
