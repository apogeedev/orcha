package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
)

func TestLoadFileParsesNestedConfig(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()
	configDir := filepath.Join(projectDir, ".orcha")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	path := filepath.Join(configDir, "config.yaml")
	data := `project:
  name: dogfood
dispatch:
  max-active: 4
  poll-interval: 3s
  ready-timeout: 9s
  ready-poll-interval: 150ms
  status-poll-interval: 7s
  idle-reap-threshold: 65s
  watchdog-backoff: 45s
workspace:
  path: /tmp/bdd-workspace
llm:
  base-url: http://127.0.0.1:8080
  model: qwen3.5-9b
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	if cfg.Project.Name != "dogfood" {
		t.Fatalf("Project.Name = %q, want dogfood", cfg.Project.Name)
	}
	if cfg.Dispatch.MaxActive != 4 {
		t.Fatalf("Dispatch.MaxActive = %d, want 4", cfg.Dispatch.MaxActive)
	}
	if cfg.Dispatch.PollInterval != 3*time.Second {
		t.Fatalf("Dispatch.PollInterval = %s, want 3s", cfg.Dispatch.PollInterval)
	}
	if cfg.Dispatch.ReadyTimeout != 9*time.Second {
		t.Fatalf("Dispatch.ReadyTimeout = %s, want 9s", cfg.Dispatch.ReadyTimeout)
	}
	if cfg.Dispatch.ReadyPollInterval != 150*time.Millisecond {
		t.Fatalf("Dispatch.ReadyPollInterval = %s, want 150ms", cfg.Dispatch.ReadyPollInterval)
	}
	if cfg.Dispatch.StatusPollInterval != 7*time.Second {
		t.Fatalf("Dispatch.StatusPollInterval = %s, want 7s", cfg.Dispatch.StatusPollInterval)
	}
	if cfg.Dispatch.IdleReapThreshold != 65*time.Second {
		t.Fatalf("Dispatch.IdleReapThreshold = %s, want 65s", cfg.Dispatch.IdleReapThreshold)
	}
	if cfg.Dispatch.WatchdogBackoff != 45*time.Second {
		t.Fatalf("Dispatch.WatchdogBackoff = %s, want 45s", cfg.Dispatch.WatchdogBackoff)
	}
	if cfg.Workspace.Path != "/tmp/bdd-workspace" {
		t.Fatalf("Workspace.Path = %q, want /tmp/bdd-workspace", cfg.Workspace.Path)
	}
	if cfg.LLM.BaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("LLM.BaseURL = %q, want http://127.0.0.1:8080", cfg.LLM.BaseURL)
	}
	if cfg.LLM.Model != "qwen3.5-9b" {
		t.Fatalf("LLM.Model = %q, want qwen3.5-9b", cfg.LLM.Model)
	}
}

func TestLoadFileSupportsFlatAliasesAndDefaults(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()
	configDir := filepath.Join(projectDir, ".orcha")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	path := filepath.Join(configDir, "config.yaml")
	data := `concurrency-cap: 2
llama-url: http://localhost:9000
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	if cfg.Project.Name != filepath.Base(projectDir) {
		t.Fatalf("Project.Name = %q, want %q", cfg.Project.Name, filepath.Base(projectDir))
	}
	if cfg.Dispatch.MaxActive != 2 {
		t.Fatalf("Dispatch.MaxActive = %d, want 2", cfg.Dispatch.MaxActive)
	}
	if cfg.LLM.BaseURL != "http://localhost:9000" {
		t.Fatalf("LLM.BaseURL = %q, want http://localhost:9000", cfg.LLM.BaseURL)
	}
	if cfg.LLM.Model != DefaultLLMModel {
		t.Fatalf("LLM.Model = %q, want %q", cfg.LLM.Model, DefaultLLMModel)
	}
}

func TestLoadFileSupportsNestedAliasesAndInlineMappings(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `project: {name: inline-project}
dispatch:
  concurrency-cap: 6
llama:
  url: http://localhost:11434
  model: qwen-inline
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	if cfg.Project.Name != "inline-project" {
		t.Fatalf("Project.Name = %q, want inline-project", cfg.Project.Name)
	}
	if cfg.Dispatch.MaxActive != 6 {
		t.Fatalf("Dispatch.MaxActive = %d, want 6", cfg.Dispatch.MaxActive)
	}
	if cfg.LLM.BaseURL != "http://localhost:11434" {
		t.Fatalf("LLM.BaseURL = %q, want http://localhost:11434", cfg.LLM.BaseURL)
	}
	if cfg.LLM.Model != "qwen-inline" {
		t.Fatalf("LLM.Model = %q, want qwen-inline", cfg.LLM.Model)
	}
}

func TestLoadFileRejectsUnknownKeys(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("project:\n  nope: value\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if _, err := LoadFile(path); err == nil {
		t.Fatal("LoadFile() error = nil, want unknown key error")
	}
}

func TestLoadFileEdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    string
		check   func(t *testing.T, cfg Config)
		wantErr string
	}{
		{
			name: "comments inside and outside quotes",
			data: "project:\n" +
				"  name: \"dog#food\" # trailing comment\n" +
				"workspace:\n" +
				"  path: '/tmp/ws#quoted' # ignore me\n",
			check: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.Project.Name != "dog#food" {
					t.Fatalf("Project.Name = %q, want dog#food", cfg.Project.Name)
				}
				if cfg.Workspace.Path != "/tmp/ws#quoted" {
					t.Fatalf("Workspace.Path = %q, want /tmp/ws#quoted", cfg.Workspace.Path)
				}
			},
		},
		{
			name:    "invalid duration",
			data:    "dispatch:\n  poll-interval: notaduration\n",
			wantErr: "config: dispatch.poll-interval must be a duration",
		},
		{
			name:    "invalid integer",
			data:    "dispatch:\n  max-active: abc\n",
			wantErr: "config: dispatch.max-active must be an integer",
		},
		{
			name:    "negative llm-healthcheck-interval rejected",
			data:    "dispatch:\n  llm-healthcheck-interval: -5s\n",
			wantErr: "config: dispatch.llm-healthcheck-interval must be >= 0",
		},
		{
			name:    "tab indentation",
			data:    "project:\n\tname: bad\n",
			wantErr: "config: parse yaml",
		},
		{
			name: "empty file returns defaults",
			data: "",
			check: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.Project.Name == "" {
					t.Fatal("Project.Name = empty, want inferred project name")
				}
				if cfg.Workspace.Path != "" {
					t.Fatalf("Workspace.Path = %q, want empty (project root)", cfg.Workspace.Path)
				}
				if cfg.LLM.BaseURL != DefaultLLMBaseURL {
					t.Fatalf("LLM.BaseURL = %q, want %q", cfg.LLM.BaseURL, DefaultLLMBaseURL)
				}
				if cfg.LLM.Model != DefaultLLMModel {
					t.Fatalf("LLM.Model = %q, want %q", cfg.LLM.Model, DefaultLLMModel)
				}
			},
		},
		{
			name: "value with embedded colon",
			data: "workspace:\n  path: dir:with:colons\n",
			check: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.Workspace.Path != "dir:with:colons" {
					t.Fatalf("Workspace.Path = %q, want dir:with:colons", cfg.Workspace.Path)
				}
			},
		},
		{
			name:    "bd.path rejected with actionable message",
			data:    "bd:\n  path: /opt/homebrew/bin/bd\n",
			wantErr: "'bd.path' is no longer supported",
		},
		{
			name:    "bd-path alias rejected",
			data:    "bd-path: custom-bd\n",
			wantErr: "'bd.path' is no longer supported",
		},
		{
			name:    "dolt.connection rejected with actionable message",
			data:    "dolt:\n  connection: user:pass@host\n",
			wantErr: "'dolt.connection' is no longer supported",
		},
		{
			name:    "dolt.dsn alias rejected",
			data:    "dolt:\n  dsn: user:pass@host/db\n",
			wantErr: "'dolt.connection' is no longer supported",
		},
		{
			name:    "project.conventions-id rejected with actionable message",
			data:    "project:\n  name: x\n  conventions-id: orcha-k10\n",
			wantErr: "'project.conventions-id' is no longer supported",
		},
		{
			name:    "conventions-id alias rejected",
			data:    "conventions-id: orcha-k10\n",
			wantErr: "'project.conventions-id' is no longer supported",
		},
		{
			name: "quoted value with escapes",
			data: "project:\n  name: \"project\\\"with\\\"quotes\"\n",
			check: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.Project.Name != `project"with"quotes` {
					t.Fatalf("Project.Name = %q, want %q", cfg.Project.Name, `project"with"quotes`)
				}
			},
		},
		{
			name:    "sequence is not supported for scalar fields",
			data:    "workspace:\n  path:\n    - /tmp/ws\n",
			wantErr: "config: workspace.path must be a scalar or mapping",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tt.data), 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			cfg, err := LoadFile(path)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("LoadFile() error = nil, want substring %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("LoadFile() error = %q, want substring %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadFile() error = %v", err)
			}
			if tt.check != nil {
				tt.check(t, cfg)
			}
		})
	}
}

func TestLoadFileParsesIssueLabels(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "yaml sequence",
			body: "project:\n  name: x\ndispatch:\n  issue-labels:\n    - orcha-selftest\n    - sandbox\n",
			want: []string{"orcha-selftest", "sandbox"},
		},
		{
			name: "comma-separated scalar",
			body: "project:\n  name: x\ndispatch:\n  issue-labels: orcha-selftest, sandbox\n",
			want: []string{"orcha-selftest", "sandbox"},
		},
		{
			name: "empty list when unset",
			body: "project:\n  name: x\n",
			want: nil,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			cfg, err := LoadFile(path)
			if err != nil {
				t.Fatalf("LoadFile: %v", err)
			}
			if len(cfg.Dispatch.IssueLabels) != len(tc.want) {
				t.Fatalf("IssueLabels = %v, want %v", cfg.Dispatch.IssueLabels, tc.want)
			}
			for i, got := range cfg.Dispatch.IssueLabels {
				if got != tc.want[i] {
					t.Fatalf("IssueLabels[%d] = %q, want %q", i, got, tc.want[i])
				}
			}
		})
	}
}

func TestLoadFileParsesNewLLMFields(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `llm:
  base-url: http://localhost:8083
  model: gemma-4-e4b
  manage-server: false
  models-dir: /data/models
  hf-repo: unsloth/gemma-4-E4B-it-GGUF
  model-file: model.gguf
  ctx-size: 65536
  min-ram-gb: 20
  server-binary: custom-llama
  server-args:
    - --temp
    - "0.9"
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	if cfg.LLM.ManageServer != false {
		t.Fatalf("LLM.ManageServer = %v, want false", cfg.LLM.ManageServer)
	}
	if cfg.LLM.ModelsDir != "/data/models" {
		t.Fatalf("LLM.ModelsDir = %q, want /data/models", cfg.LLM.ModelsDir)
	}
	if cfg.LLM.HFRepo != "unsloth/gemma-4-E4B-it-GGUF" {
		t.Fatalf("LLM.HFRepo = %q", cfg.LLM.HFRepo)
	}
	if cfg.LLM.ModelFile != "model.gguf" {
		t.Fatalf("LLM.ModelFile = %q", cfg.LLM.ModelFile)
	}
	if cfg.LLM.CtxSize != 65536 {
		t.Fatalf("LLM.CtxSize = %d, want 65536", cfg.LLM.CtxSize)
	}
	if cfg.LLM.MinRAMGB != 20 {
		t.Fatalf("LLM.MinRAMGB = %d, want 20", cfg.LLM.MinRAMGB)
	}
	if cfg.LLM.ServerBinary != "custom-llama" {
		t.Fatalf("LLM.ServerBinary = %q, want custom-llama", cfg.LLM.ServerBinary)
	}
	if len(cfg.LLM.ServerArgs) != 2 || cfg.LLM.ServerArgs[0] != "--temp" || cfg.LLM.ServerArgs[1] != "0.9" {
		t.Fatalf("LLM.ServerArgs = %v, want [--temp 0.9]", cfg.LLM.ServerArgs)
	}
}

func TestLoadFileLLMDefaults(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(""), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	if !cfg.LLM.ManageServer {
		t.Fatal("LLM.ManageServer default = false, want true")
	}
	if cfg.LLM.Model != DefaultLLMModel {
		t.Fatalf("LLM.Model default = %q, want %q", cfg.LLM.Model, DefaultLLMModel)
	}
	if cfg.LLM.CtxSize != DefaultLLMCtxSize {
		t.Fatalf("LLM.CtxSize default = %d, want %d", cfg.LLM.CtxSize, DefaultLLMCtxSize)
	}
	if cfg.LLM.MinRAMGB != DefaultLLMMinRAMGB {
		t.Fatalf("LLM.MinRAMGB default = %d, want %d", cfg.LLM.MinRAMGB, DefaultLLMMinRAMGB)
	}
	if cfg.LLM.ServerBinary != DefaultLLMServerBinary {
		t.Fatalf("LLM.ServerBinary default = %q, want %q", cfg.LLM.ServerBinary, DefaultLLMServerBinary)
	}
	if cfg.LLM.HFRepo != DefaultLLMHFRepo {
		t.Fatalf("LLM.HFRepo default = %q, want %q", cfg.LLM.HFRepo, DefaultLLMHFRepo)
	}
	if cfg.LLM.ModelFile != DefaultLLMModelFile {
		t.Fatalf("LLM.ModelFile default = %q, want %q", cfg.LLM.ModelFile, DefaultLLMModelFile)
	}
}

func TestLoadFileAskUserEmail(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		yaml    string
		want    bool
		wantErr bool
	}{
		{name: "true", yaml: "ask_user_email: true\n", want: true},
		{name: "false", yaml: "ask_user_email: false\n", want: false},
		{name: "absent", yaml: "", want: false},
		{name: "invalid", yaml: "ask_user_email: notabool\n", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			cfg, err := LoadFile(path)
			if tc.wantErr {
				if err == nil {
					t.Fatal("LoadFile() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadFile() error = %v", err)
			}
			if cfg.AskUserEmail != tc.want {
				t.Fatalf("AskUserEmail = %v, want %v", cfg.AskUserEmail, tc.want)
			}
		})
	}
}

func TestLoadFileMissingFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "missing.yaml")
	if _, err := LoadFile(path); err == nil {
		t.Fatal("LoadFile() error = nil, want missing file error")
	}
}

// TestLoadFileAgentsWorkedExample tests the full docs/config.md worked example.
func TestLoadFileAgentsWorkedExample(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `default_agent: claude-pro
agents:
  - name: claude-pro
    model: opus
    effort: high
    permission_mode: yolo
    reviewer: claude-pro
    envs:
      ANTHROPIC_API_KEY: sk-ant-xxx
      DISABLE_AUTO_COMPACT: "1"
  - name: codex
    model: sonnet
    effort: medium
    permission_mode: yolo
    reviewer: claude-pro
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	def := cfg.Registry.Default()
	if def.Name != "claude-pro" {
		t.Fatalf("Default().Name = %q, want claude-pro", def.Name)
	}
	if def.Model != "opus" {
		t.Fatalf("claude-pro Model = %q, want opus", def.Model)
	}
	if def.Effort != "high" {
		t.Fatalf("claude-pro Effort = %q, want high", def.Effort)
	}
	if def.ClaudePermMode != agentruntime.ClaudePermissionYolo {
		t.Fatalf("claude-pro ClaudePermMode = %q, want yolo", def.ClaudePermMode)
	}
	if def.ReviewerName != "claude-pro" {
		t.Fatalf("claude-pro ReviewerName = %q, want claude-pro", def.ReviewerName)
	}
	if def.Envs["ANTHROPIC_API_KEY"] != "sk-ant-xxx" {
		t.Fatalf("claude-pro Envs[ANTHROPIC_API_KEY] = %q, want sk-ant-xxx", def.Envs["ANTHROPIC_API_KEY"])
	}
	if def.Envs["DISABLE_AUTO_COMPACT"] != "1" {
		t.Fatalf("claude-pro Envs[DISABLE_AUTO_COMPACT] = %q, want 1", def.Envs["DISABLE_AUTO_COMPACT"])
	}

	codex, ok := cfg.Registry.Get("codex")
	if !ok {
		t.Fatal("Registry.Get(codex) = not found")
	}
	if codex.Model != "sonnet" {
		t.Fatalf("codex Model = %q, want sonnet", codex.Model)
	}
	if codex.ReviewerName != "claude-pro" {
		t.Fatalf("codex ReviewerName = %q, want claude-pro", codex.ReviewerName)
	}
}

// TestLoadFileAgentsEmptyConfig verifies built-in defaults when no agents are specified.
func TestLoadFileAgentsEmptyConfig(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(""), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	if cfg.Registry == nil {
		t.Fatal("Registry = nil, want non-nil")
	}
	def := cfg.Registry.Default()
	if def.Name != "claude" {
		t.Fatalf("Default().Name = %q, want claude", def.Name)
	}
	if _, ok := cfg.Registry.Get("claude"); !ok {
		t.Fatal("Registry missing built-in claude")
	}
	if _, ok := cfg.Registry.Get("codex"); !ok {
		t.Fatal("Registry missing built-in codex")
	}
}

// TestLoadFileAgentsDefaultAgentCodex verifies default_agent: codex with empty agents list.
func TestLoadFileAgentsDefaultAgentCodex(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("default_agent: codex\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	if cfg.Registry.Default().Name != "codex" {
		t.Fatalf("Default().Name = %q, want codex", cfg.Registry.Default().Name)
	}
}

// TestLoadFileAgentsOverrideClaudeOnly verifies that overriding claude leaves codex at built-in defaults.
func TestLoadFileAgentsOverrideClaudeOnly(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `agents:
  - name: claude
    model: opus
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	claude, ok := cfg.Registry.Get("claude")
	if !ok {
		t.Fatal("Registry.Get(claude) = not found")
	}
	if claude.Model != "opus" {
		t.Fatalf("claude Model = %q, want opus", claude.Model)
	}

	codex, ok := cfg.Registry.Get("codex")
	if !ok {
		t.Fatal("Registry.Get(codex) = not found")
	}
	if codex.Model != "gpt-6.2-sol" {
		t.Fatalf("codex Model = %q, want gpt-6.2-sol (built-in default)", codex.Model)
	}
}

// TestLoadFileAgentsUserDefinedInheritance verifies family inheritance for user-defined agents with no fields.
func TestLoadFileAgentsUserDefinedInheritance(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `agents:
  - name: claude-pro
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	a, ok := cfg.Registry.Get("claude-pro")
	if !ok {
		t.Fatal("Registry.Get(claude-pro) = not found")
	}
	if a.Model != "sonnet" {
		t.Fatalf("claude-pro Model = %q, want sonnet (inherited)", a.Model)
	}
	if a.Effort != "medium" {
		t.Fatalf("claude-pro Effort = %q, want medium (inherited)", a.Effort)
	}
	if a.ClaudePermMode != agentruntime.ClaudePermissionYolo {
		t.Fatalf("claude-pro ClaudePermMode = %q, want yolo (inherited)", a.ClaudePermMode)
	}
	if a.ReviewerName != "codex" {
		t.Fatalf("claude-pro ReviewerName = %q, want codex (inherited)", a.ReviewerName)
	}
}

func TestLoadFileFallbackThreshold(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		data    string
		want    int
		wantErr bool
	}{
		{name: "empty file", data: "", want: 90},
		{name: "absent", data: "default_agent: claude\n", want: 90},
		{name: "empty value", data: "fallback_threshold:\n", wantErr: true},
		{name: "explicit null", data: "fallback_threshold: null\n", wantErr: true},
		{name: "leading zero is YAML octal", data: "fallback_threshold: 0100\n", want: 64},
		{name: "hex", data: "fallback_threshold: 0x4b\n", want: 75},
		{name: "hex too high", data: "fallback_threshold: 0x65\n", wantErr: true},
		{name: "int", data: "fallback_threshold: 75\n", want: 75},
		{name: "quoted percent", data: "fallback_threshold: \"75%\"\n", want: 75},
		{name: "plain percent", data: "fallback_threshold: 75%\n", want: 75},
		{name: "dash spelling", data: "fallback-threshold: 75\n", want: 75},
		{name: "zero", data: "fallback_threshold: 0\n", want: 0},
		{name: "hundred", data: "fallback_threshold: 100\n", want: 100},
		{name: "too high", data: "fallback_threshold: 101\n", wantErr: true},
		{name: "negative", data: "fallback_threshold: -1\n", wantErr: true},
		{name: "word", data: "fallback_threshold: \"abc\"\n", wantErr: true},
		{name: "float", data: "fallback_threshold: 95.5\n", wantErr: true},
		{name: "percent too high", data: "fallback_threshold: \"150%\"\n", wantErr: true},
		{name: "string without percent", data: "fallback_threshold: \"75\"\n", wantErr: true},
		{name: "bool", data: "fallback_threshold: true\n", wantErr: true},
		{name: "list", data: "fallback_threshold: [75]\n", wantErr: true},
		{name: "mapping", data: "fallback_threshold: {}\n", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.data), 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			cfg, err := LoadFile(path)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "fallback_threshold") {
					t.Fatalf("LoadFile() error = %v, want error mentioning fallback_threshold", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadFile() error = %v", err)
			}
			if cfg.FallbackThreshold != tc.want {
				t.Fatalf("FallbackThreshold = %d, want %d", cfg.FallbackThreshold, tc.want)
			}
		})
	}
}

func TestLoadFileAgentFallback(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		data string
		want map[string]string // agent -> FallbackName
	}{
		{
			name: "user-defined target, case-insensitive",
			data: "agents:\n  - name: claude\n    fallback: Codex-Test\n  - name: codex-test\n",
			want: map[string]string{"claude": "codex-test", "codex-test": ""},
		},
		{
			name: "unlisted built-in target",
			data: "agents:\n  - name: claude\n    fallback: codex\n",
			want: map[string]string{"claude": "codex", "codex": ""},
		},
		{
			name: "opencode source and target",
			data: "agents:\n  - name: claude\n    fallback: opencode\n  - name: opencode\n    model: p/m\n    reviewer: claude\n    fallback: codex\n",
			want: map[string]string{"claude": "opencode", "opencode": "codex"},
		},
		{
			name: "not inherited by same-family agents",
			data: "agents:\n  - name: claude\n    fallback: codex\n  - name: claude-pro\n",
			want: map[string]string{"claude-pro": ""},
		},
		{
			name: "built-ins have none",
			data: "",
			want: map[string]string{"claude": "", "codex": "", "claude-director": "", "codex-director": ""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.data), 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			cfg, err := LoadFile(path)
			if err != nil {
				t.Fatalf("LoadFile() error = %v", err)
			}
			for name, want := range tc.want {
				a, ok := cfg.Registry.Get(name)
				if !ok {
					t.Fatalf("agent %q not found", name)
				}
				if a.FallbackName != want {
					t.Errorf("%s FallbackName = %q, want %q", name, a.FallbackName, want)
				}
			}
		})
	}
}

func TestLoadFileAgentsErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		data    string
		wantErr string
	}{
		{
			name:    "old runtimes key rejected",
			data:    "runtimes:\n  default: claude\n",
			wantErr: "'runtimes:' is no longer supported",
		},
		{
			name:    "bad agent name uppercase",
			data:    "agents:\n  - name: Claude\n",
			wantErr: "agent name",
		},
		{
			name:    "bad agent name no prefix",
			data:    "agents:\n  - name: foo\n",
			wantErr: "agent name",
		},
		{
			name:    "bad agent name underscore",
			data:    "agents:\n  - name: claude_x\n",
			wantErr: "agent name",
		},
		{
			name:    "duplicate agent names",
			data:    "agents:\n  - name: claude\n  - name: claude\n",
			wantErr: "duplicate agent name",
		},
		{
			name:    "unknown reviewer",
			data:    "agents:\n  - name: claude\n    reviewer: nobody\n",
			wantErr: "undefined reviewer",
		},
		{
			name:    "unknown default_agent",
			data:    "default_agent: nobody\n",
			wantErr: "default agent",
		},
		{
			name:    "permission_mode mismatch bogus on claude",
			data:    "agents:\n  - name: claude\n    permission_mode: bogus\n",
			wantErr: "not valid for claude-family",
		},
		{
			name:    "permission_mode mismatch bogus on codex",
			data:    "agents:\n  - name: codex\n    permission_mode: bogus\n",
			wantErr: "not valid for codex-family",
		},
		{
			name:    "unknown agent key",
			data:    "agents:\n  - name: claude\n    fallbacks: codex\n",
			wantErr: "unknown key",
		},
		{
			name:    "unknown fallback",
			data:    "agents:\n  - name: claude\n    fallback: nope\n",
			wantErr: `agent "claude" references undefined fallback "nope"`,
		},
		{
			name:    "non-scalar fallback",
			data:    "agents:\n  - name: claude\n    fallback: [codex]\n",
			wantErr: "agents.fallback must be a scalar",
		},
		{
			name:    "self fallback",
			data:    "agents:\n  - name: claude\n    fallback: claude\n",
			wantErr: "fallback cycle: claude -> claude",
		},
		{
			name:    "two-agent fallback cycle",
			data:    "agents:\n  - name: claude\n    fallback: codex-test\n  - name: codex-test\n    fallback: claude\n",
			wantErr: "fallback cycle: claude -> codex-test -> claude",
		},
		{
			name:    "three-agent fallback cycle",
			data:    "agents:\n  - name: claude\n    fallback: codex\n  - name: codex\n    fallback: codex-test\n  - name: codex-test\n    fallback: claude\n",
			wantErr: "fallback cycle: claude -> codex -> codex-test -> claude",
		},
		{
			name:    "fallback cycle behind a tail",
			data:    "agents:\n  - name: claude\n    fallback: codex\n  - name: codex\n    fallback: codex-test\n  - name: codex-test\n    fallback: codex\n",
			wantErr: "fallback cycle: codex -> codex-test -> codex",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.data), 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			_, err := LoadFile(path)
			if err == nil {
				t.Fatalf("LoadFile() error = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadFile() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestLoadFileOpencodeAgentParsesYolo verifies an opencode agent with permission_mode yolo parses correctly.
func TestLoadFileOpencodeAgentParsesYolo(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `agents:
  - name: opencode
    model: llamacoder/qwen3-coder-next
    permission_mode: yolo
    reviewer: claude
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	a, ok := cfg.Registry.Get("opencode")
	if !ok {
		t.Fatal("Registry.Get(\"opencode\") = not found")
	}
	if a.Family != agentcfg.FamilyOpencode {
		t.Fatalf("Family = %v, want FamilyOpencode", a.Family)
	}
	if a.Model != "llamacoder/qwen3-coder-next" {
		t.Fatalf("Model = %q, want llamacoder/qwen3-coder-next", a.Model)
	}
	if a.OpencodePermMode != agentruntime.OpencodePermissionYolo {
		t.Fatalf("OpencodePermMode = %q, want OpencodePermissionYolo", a.OpencodePermMode)
	}
	if a.ReviewerName != "claude" {
		t.Fatalf("ReviewerName = %q, want claude", a.ReviewerName)
	}
}

// TestLoadFileOpencodeAgentRejectsBadPermMode verifies unsupported permission_mode values are rejected.
func TestLoadFileOpencodeAgentRejectsBadPermMode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		permMode string
	}{
		{"dangerously-skip rejected", "dangerously-skip"},
		{"auto rejected", "auto"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.yaml")
			data := "agents:\n  - name: opencode\n    model: llamacoder/qwen3-coder-next\n    permission_mode: " + tc.permMode + "\n    reviewer: claude\n"
			if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			_, err := LoadFile(path)
			if err == nil {
				t.Fatal("LoadFile() error = nil, want error")
			}
			if !strings.Contains(err.Error(), "opencode-family") {
				t.Fatalf("LoadFile() error = %q, want substring \"opencode-family\"", err.Error())
			}
		})
	}
}

// TestLoadFileOpencodeAgentMissingModelErrors verifies a missing model is caught by NewRegistry.
func TestLoadFileOpencodeAgentMissingModelErrors(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `agents:
  - name: opencode
    reviewer: claude
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	_, err := LoadFile(path)
	if err == nil {
		t.Fatal("LoadFile() error = nil, want error about model")
	}
	if !strings.Contains(err.Error(), "model") {
		t.Fatalf("LoadFile() error = %q, want substring \"model\"", err.Error())
	}
}

// TestLoadFileAgentsRegistryAll verifies All() returns all merged agents in order.
func TestLoadFileAgentsRegistryAll(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `agents:
  - name: claude-pro
    model: opus
`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	all := cfg.Registry.All()
	// Should have: claude (built-in), claude-director (built-in), claude-pro,
	// codex (built-in), codex-director (built-in)
	if len(all) != 5 {
		names := make([]string, len(all))
		for i, a := range all {
			names[i] = a.Name
		}
		t.Fatalf("Registry.All() len = %d, want 5; got %v", len(all), names)
	}
	for _, a := range all {
		fam, err := agentcfg.ParseFamily(a.Name)
		if err != nil {
			t.Fatalf("ParseFamily(%q) error = %v", a.Name, err)
		}
		if a.Family != fam {
			t.Fatalf("agent %q Family = %v, want %v", a.Name, a.Family, fam)
		}
	}
}

func TestLoadFileRejectsWebAddr(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	configDir := filepath.Join(dir, ".orcha")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	path := filepath.Join(configDir, "config.yaml")
	data := "project:\n  name: test\nweb:\n  addr: 127.0.0.1:19090\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, err := LoadFile(path)
	if err == nil {
		t.Fatal("LoadFile err = nil, want unknown-key error for web.addr")
	}
	if !strings.Contains(err.Error(), `unknown key "web.addr"`) {
		t.Errorf("LoadFile err = %q, want unknown key %q", err.Error(), "web.addr")
	}
}

func TestLLMDefaults(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("project:\n  name: test\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	if cfg.LLM.Model != DefaultLLMModel {
		t.Errorf("LLM.Model = %q, want %q", cfg.LLM.Model, DefaultLLMModel)
	}
	if cfg.LLM.HFRepo != DefaultLLMHFRepo {
		t.Errorf("LLM.HFRepo = %q, want %q", cfg.LLM.HFRepo, DefaultLLMHFRepo)
	}
	if cfg.LLM.ModelFile != DefaultLLMModelFile {
		t.Errorf("LLM.ModelFile = %q, want %q", cfg.LLM.ModelFile, DefaultLLMModelFile)
	}
	if cfg.LLM.DraftModelFile != DefaultLLMDraftModelFile {
		t.Errorf("LLM.DraftModelFile = %q, want %q", cfg.LLM.DraftModelFile, DefaultLLMDraftModelFile)
	}
	if cfg.LLM.CtxSize != DefaultLLMCtxSize {
		t.Errorf("LLM.CtxSize = %d, want %d", cfg.LLM.CtxSize, DefaultLLMCtxSize)
	}
	if cfg.LLM.MinRAMGB != DefaultLLMMinRAMGB {
		t.Errorf("LLM.MinRAMGB = %d, want %d", cfg.LLM.MinRAMGB, DefaultLLMMinRAMGB)
	}
}

func TestLLMDraftModelFileConfigKey(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	data := "project:\n  name: test\nllm:\n  draft-model-file: custom-drafter.gguf\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if cfg.LLM.DraftModelFile != "custom-drafter.gguf" {
		t.Errorf("LLM.DraftModelFile = %q, want custom-drafter.gguf", cfg.LLM.DraftModelFile)
	}
}
