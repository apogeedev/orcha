package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"orcha/internal/config"
	"orcha/internal/llmserver"
)

// makeModelProject writes a minimal .orcha/config.yaml with a custom
// models-dir to dir. Returns the loaded config.
func makeModelProject(t *testing.T, dir string) config.Config {
	t.Helper()
	modelsDir := filepath.Join(dir, "models")
	cfgPath := filepath.Join(dir, config.DefaultRelativePath)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "project:\n  name: testproject\ndispatch:\n  max-active: 1\nllm:\n  models-dir: " + modelsDir + "\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestRunModelPullBothPresentSkips verifies that runModelPull returns early
// (prints "Model already at" and returns nil) when both the main GGUF and
// the drafter are already present on disk.
func TestRunModelPullBothPresentSkips(t *testing.T) {
	// Not parallel: uses chdir.
	dir := t.TempDir()
	chdir(t, dir)

	cfg := makeModelProject(t, dir)

	// Create both main and draft files.
	mainPath := llmserver.ModelFilePath(cfg.LLM)
	draftPath := llmserver.DraftModelFilePath(cfg.LLM)
	for _, p := range []string{mainPath, draftPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer
	err := runModelPull(nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runModelPull error = %v", err)
	}
	if !strings.Contains(stdout.String(), "Model already at") {
		t.Errorf("expected early-exit message; got stdout=%q", stdout.String())
	}
}

// TestRunModelPullMainPresentDraftMissing is a regression test for the
// original bug where runModelPull exited early if only the main GGUF existed,
// leaving the drafter undownloaded. It verifies that runModelPull does NOT
// print "Model already at" when the drafter is absent.
func TestRunModelPullMainPresentDraftMissing(t *testing.T) {
	// Not parallel: uses chdir.
	dir := t.TempDir()
	chdir(t, dir)

	cfg := makeModelProject(t, dir)

	// Create the main model file but NOT the drafter.
	mainPath := llmserver.ModelFilePath(cfg.LLM)
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("fake-main"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	// runModelPull will attempt to download the drafter and fail (no server).
	// That is expected — what matters is it did NOT early-exit.
	_ = runModelPull(nil, &stdout, &stderr)

	if strings.Contains(stdout.String(), "Model already at") {
		t.Errorf("runModelPull early-exited when drafter was missing; stdout=%q", stdout.String())
	}
}
