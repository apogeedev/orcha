package llmserver

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"orcha/internal/config"
)

func TestModelFilePath(t *testing.T) {
	t.Parallel()

	home, _ := os.UserHomeDir()
	cases := []struct {
		name      string
		modelsDir string
		hfRepo    string
		modelFile string
		want      string
	}{
		{
			name:      "default empty dir",
			modelsDir: "",
			hfRepo:    "unsloth/gemma-4-E4B-it-GGUF",
			modelFile: "model.gguf",
			want:      filepath.Join(home, "local-llm", "models", "gemma-4-E4B-it-GGUF", "model.gguf"),
		},
		{
			name:      "explicit dir",
			modelsDir: "/tmp/models",
			hfRepo:    "org/repo",
			modelFile: "weights.gguf",
			want:      "/tmp/models/repo/weights.gguf",
		},
		{
			name:      "tilde expansion",
			modelsDir: "~/llm",
			hfRepo:    "vendor/model-GGUF",
			modelFile: "q4.gguf",
			want:      filepath.Join(home, "llm", "model-GGUF", "q4.gguf"),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.LLM{ModelsDir: tc.modelsDir, HFRepo: tc.hfRepo, ModelFile: tc.modelFile}
			got := ModelFilePath(cfg)
			if got != tc.want {
				t.Fatalf("ModelFilePath() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestManagerPIDFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	m := New(config.LLM{}, dir, nil)
	want := filepath.Join(dir, ".orcha", "llama-server.pid")
	if got := m.PIDFile(); got != want {
		t.Fatalf("PIDFile() = %q, want %q", got, want)
	}
}

func TestManagerConfigPort(t *testing.T) {
	t.Parallel()

	cases := []struct {
		baseURL string
		want    int
	}{
		{"http://localhost:8083", 8083},
		{"http://127.0.0.1:9999", 9999},
		{"http://localhost", 8083}, // no port → default
		{"not-a-url", 8083},        // parse error → default
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.baseURL, func(t *testing.T) {
			t.Parallel()
			m := New(config.LLM{BaseURL: tc.baseURL}, t.TempDir(), nil)
			if got := m.configPort(); got != tc.want {
				t.Fatalf("configPort() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestExtractPort(t *testing.T) {
	t.Parallel()

	cases := []struct {
		args []string
		want int
	}{
		{[]string{"llama-server", "--model", "a.gguf", "--port", "8083"}, 8083},
		{[]string{"llama-server", "--model", "a.gguf"}, 0},
		{[]string{"--port"}, 0}, // missing value
	}

	for _, tc := range cases {
		got := extractPort(tc.args)
		if got != tc.want {
			t.Fatalf("extractPort(%v) = %d, want %d", tc.args, got, tc.want)
		}
	}
}

func TestManagerNoopWhenManageServerFalse(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.LLM{ManageServer: false}
	m := New(cfg, dir, nil)

	// Start should be a no-op and not return an error even with nothing configured.
	if err := m.Start(t.Context()); err != nil {
		t.Fatalf("Start() with manage-server=false: %v", err)
	}
	// Stop should also be a no-op.
	if err := m.Stop(0); err != nil {
		t.Fatalf("Stop() with manage-server=false: %v", err)
	}
}

func TestManagerReuseExistingServer(t *testing.T) {
	t.Parallel()

	// Serve a minimal /v1/models response listing our alias.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gemma-4-e4b"}]}`))
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	dir := t.TempDir()
	cfg := config.LLM{
		ManageServer: true,
		BaseURL:      srv.URL,
		Model:        "gemma-4-e4b",
		ServerBinary: "llama-server",
	}
	m := New(cfg, dir, nil)
	m.cfg.BaseURL = "http://" + u.Host

	// Should detect existing server and return nil without trying to spawn.
	if err := m.Start(t.Context()); err != nil {
		t.Fatalf("Start() with existing server: %v", err)
	}
	// No PID file should be created when reusing.
	if _, err := os.Stat(m.PIDFile()); !os.IsNotExist(err) {
		t.Fatalf("PID file should not exist when reusing existing server")
	}
}

func TestManagerCleansStalePIDBeforeReusingHealthyServer(t *testing.T) {
	// This test exercises crash recovery ordering: a previous managed
	// llama-server can still be healthy at llm.base-url after orcha is killed.
	// Start must kill the PID-file child before considering reuse.
	dir := t.TempDir()
	orchaDir := filepath.Join(dir, ".orcha")
	if err := os.MkdirAll(orchaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin) //nolint:gosec
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	waited := false
	defer func() {
		if waited {
			return
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
	}()

	if err := os.WriteFile(filepath.Join(orchaDir, "llama-server.pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gemma-4-e4b"}]}`))
	}))
	defer srv.Close()

	m := New(config.LLM{
		ManageServer: true,
		BaseURL:      srv.URL,
		Model:        "gemma-4-e4b",
		ServerBinary: "llama-server",
	}, dir, nil)

	if err := m.Start(t.Context()); err != nil {
		t.Fatalf("Start() with stale PID and existing server: %v", err)
	}

	select {
	case <-waitDone:
		waited = true
	case <-time.After(2 * time.Second):
		t.Fatal("stale llama-server process was not killed before reuse")
	}

	if _, err := os.Stat(m.PIDFile()); !os.IsNotExist(err) {
		t.Fatalf("PID file should be removed after stale cleanup, got err=%v", err)
	}
}

func TestManagerDoesNotReuseMalformedModelsPayload(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`not-json`))
	}))
	defer srv.Close()

	m := New(config.LLM{
		ManageServer: true,
		BaseURL:      srv.URL,
		Model:        "gemma-4-e4b",
	}, t.TempDir(), nil)

	if m.probeExisting(t.Context()) {
		t.Fatal("probeExisting reused a malformed /v1/models response")
	}
}

func TestManagerDoesNotReuseMissingModel(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"other-model"}]}`))
	}))
	defer srv.Close()

	m := New(config.LLM{
		ManageServer: true,
		BaseURL:      srv.URL,
		Model:        "gemma-4-e4b",
	}, t.TempDir(), nil)

	if m.probeExisting(t.Context()) {
		t.Fatal("probeExisting reused a server that did not list the configured model")
	}
}

func TestManagerStartupHealthRequiresConfiguredModel(t *testing.T) {
	oldTimeout := startupHealthTimeout
	oldInterval := healthPollInterval
	startupHealthTimeout = 150 * time.Millisecond
	healthPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		startupHealthTimeout = oldTimeout
		healthPollInterval = oldInterval
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"other-model"}]}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".orcha"), 0o755); err != nil {
		t.Fatal(err)
	}
	modelDir := filepath.Join(dir, "models", "repo")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "model.gguf"), []byte("test model"), 0o644); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	m := New(config.LLM{
		ManageServer: true,
		BaseURL:      srv.URL,
		Model:        "gemma-4-e4b",
		ServerBinary: bin,
		ModelsDir:    filepath.Join(dir, "models"),
		HFRepo:       "vendor/repo",
		ModelFile:    "model.gguf",
		CtxSize:      128,
	}, dir, nil)

	err := m.Start(t.Context())
	if err == nil {
		t.Fatal("Start() should fail when /v1/models does not list the configured model")
	}
	if !strings.Contains(err.Error(), `configured model "gemma-4-e4b"`) {
		t.Fatalf("Start() error = %q, want configured model detail", err.Error())
	}
	if _, statErr := os.Stat(m.PIDFile()); !os.IsNotExist(statErr) {
		t.Fatalf("PID file should be removed after failed startup, got err=%v", statErr)
	}
}

func TestManagerErrorsOnMissingModelFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.LLM{
		ManageServer: true,
		BaseURL:      "http://localhost:19999", // nothing listening
		Model:        "test-model",
		ServerBinary: "llama-server",
		ModelsDir:    dir,
		HFRepo:       "vendor/repo",
		ModelFile:    "nonexistent.gguf",
		CtxSize:      128,
	}
	m := New(cfg, dir, nil)

	err := m.Start(t.Context())
	if err == nil {
		t.Fatal("Start() should fail when model file is missing")
	}
	if _, ok := err.(interface{ Error() string }); !ok {
		t.Fatal("error should implement Error()")
	}
}

func TestDraftModelFilePath(t *testing.T) {
	t.Parallel()

	home, _ := os.UserHomeDir()
	cases := []struct {
		name           string
		modelsDir      string
		hfRepo         string
		draftModelFile string
		want           string
	}{
		{
			name:           "draft present",
			modelsDir:      "/tmp/models",
			hfRepo:         "unsloth/gemma-4-12B-it-qat-GGUF",
			draftModelFile: "mtp-gemma-4-12B-it.gguf",
			want:           "/tmp/models/gemma-4-12B-it-qat-GGUF/mtp-gemma-4-12B-it.gguf",
		},
		{
			name:           "empty draft",
			modelsDir:      "/tmp/models",
			hfRepo:         "unsloth/gemma-4-12B-it-qat-GGUF",
			draftModelFile: "",
			want:           "",
		},
		{
			name:           "default models dir",
			modelsDir:      "",
			hfRepo:         "unsloth/gemma-4-12B-it-qat-GGUF",
			draftModelFile: "mtp.gguf",
			want:           filepath.Join(home, "local-llm", "models", "gemma-4-12B-it-qat-GGUF", "mtp.gguf"),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.LLM{ModelsDir: tc.modelsDir, HFRepo: tc.hfRepo, DraftModelFile: tc.draftModelFile}
			got := DraftModelFilePath(cfg)
			if got != tc.want {
				t.Fatalf("DraftModelFilePath() = %q, want %q", got, tc.want)
			}
		})
	}
}

// argValue returns the value immediately following flag in args, or "" if not found.
func argValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func TestMTPFlagsWithDrafter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	modelDir := filepath.Join(dir, "models", "gemma-4-12B-it-qat-GGUF")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "main.gguf"), []byte("main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "draft.gguf"), []byte("draft"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.LLM{
		BaseURL:        "http://localhost:8083",
		ModelsDir:      filepath.Join(dir, "models"),
		HFRepo:         "unsloth/gemma-4-12B-it-qat-GGUF",
		ModelFile:      "main.gguf",
		DraftModelFile: "draft.gguf",
		CtxSize:        128,
	}
	m := New(cfg, dir, nil)
	args := m.buildArgs(ModelFilePath(cfg))

	wantDraftPath := DraftModelFilePath(cfg)
	if got := argValue(args, "--model-draft"); got != wantDraftPath {
		t.Errorf("--model-draft = %q, want %q", got, wantDraftPath)
	}
	if got := argValue(args, "--spec-type"); got != "draft-mtp" {
		t.Errorf("--spec-type = %q, want draft-mtp", got)
	}
	if got := argValue(args, "--spec-draft-n-max"); got != strconv.Itoa(config.DefaultLLMSpecDraftNMax) {
		t.Errorf("--spec-draft-n-max = %q, want %d", got, config.DefaultLLMSpecDraftNMax)
	}
}

func TestMTPFlagsWithoutDrafter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	modelDir := filepath.Join(dir, "models", "gemma-4-12B-it-qat-GGUF")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "main.gguf"), []byte("main"), 0o644); err != nil {
		t.Fatal(err)
	}
	// DraftModelFile is set in config but the file does not exist on disk.
	cfg := config.LLM{
		BaseURL:        "http://localhost:8083",
		ModelsDir:      filepath.Join(dir, "models"),
		HFRepo:         "unsloth/gemma-4-12B-it-qat-GGUF",
		ModelFile:      "main.gguf",
		DraftModelFile: "draft.gguf",
		CtxSize:        128,
	}
	m := New(cfg, dir, nil)
	args := m.buildArgs(ModelFilePath(cfg))

	for _, forbidden := range []string{"--model-draft", "--spec-type", "--spec-draft-n-max"} {
		if argValue(args, forbidden) != "" {
			t.Errorf("unexpected flag %q in args %v", forbidden, args)
		}
	}
}
