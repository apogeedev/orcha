package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"orcha/internal/config"
	"orcha/internal/projecthook"
)

// chdir switches to dir for the duration of the test.
func chdir(t *testing.T, dir string) {
	t.Helper()
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
}

func TestRunInitRefusesWhenConfigExists(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	cfgPath := filepath.Join(dir, config.DefaultRelativePath)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := []byte("project:\n  name: preexisting\n")
	if err := os.WriteFile(cfgPath, existing, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runInit(nil, &stdout, &stderr); err != nil {
		t.Fatalf("runInit: %v", err)
	}
	if !strings.Contains(stderr.String(), "already exists") {
		t.Fatalf("stderr = %q, want warning", stderr.String())
	}
	got, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, existing) {
		t.Fatalf("config overwritten: %q", got)
	}
}

func TestRunInitCreatesBDDWorkspaceAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	if err := runInit([]string{"--name", "Demo App"}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("first runInit: %v", err)
	}
	dbPath := filepath.Join(dir, ".bdd", "bdd.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("bdd database missing: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if status, err := projecthook.InspectAskUserQuestionHook(settingsPath(dir), exe); err != nil || status != projecthook.HookOK {
		t.Fatalf("hook status = %v, err = %v; want HookOK", status, err)
	}
	settings, err := os.ReadFile(settingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"SessionStart", "PreCompact"} {
		if !strings.Contains(string(settings), event) || !strings.Contains(string(settings), "bdd prime") {
			t.Fatalf("settings.json missing managed %s bdd prime hook: %s", event, settings)
		}
	}

	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := runInit([]string{"--name", "Demo App"}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("second runInit: %v", err)
	}
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("second runInit modified bdd.sqlite")
	}
}

func TestRunInitCreatesWorkspaceForNonASCIIName(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	if err := runInit([]string{"--name", "Café"}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runInit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".bdd", "bdd.sqlite")); err != nil {
		t.Fatalf("bdd database missing: %v", err)
	}
	// A second init must recover/confirm the workspace without modifying config.
	if err := runInit([]string{"--name", "Café"}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("second runInit: %v", err)
	}
}

func TestRunInitRepairsMissingWorkspaceForExistingConfig(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	writeExistingConfig(t, dir)
	if err := runInit(nil, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runInit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".bdd", "bdd.sqlite")); err != nil {
		t.Fatalf("bdd database missing after existing-config init: %v", err)
	}
}

// writeExistingConfig seeds a minimal .orcha/config.yaml so runInit takes the
// "already exists" early-return path, keeping hook-focused tests from
// exercising the full (network/Dolt-dependent) init flow.
func writeExistingConfig(t *testing.T, dir string) {
	t.Helper()
	cfgPath := filepath.Join(dir, config.DefaultRelativePath)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("project:\n  name: preexisting\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunInitRepairsStaleHookWhenConfigExists verifies that runInit reconciles
// a stale managed PreToolUse hook even when .orcha/config.yaml already exists
// (acceptance criteria 7), while still leaving the config file untouched and
// still printing the "already exists" message.
func TestRunInitRepairsStaleHookWhenConfigExists(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	cfgPath := filepath.Join(dir, config.DefaultRelativePath)
	writeExistingConfig(t, dir)
	existing, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeSettings(t, dir, staleHookSettings())

	var stdout, stderr bytes.Buffer
	if err := runInit(nil, &stdout, &stderr); err != nil {
		t.Fatalf("runInit: %v", err)
	}
	if !strings.Contains(stderr.String(), "already exists") {
		t.Fatalf("stderr = %q, want warning", stderr.String())
	}

	got, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, existing) {
		t.Fatalf("config overwritten: %q", got)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status, err := projecthook.InspectAskUserQuestionHook(settingsPath(dir), exe)
	if err != nil {
		t.Fatalf("InspectAskUserQuestionHook: %v", err)
	}
	if status != projecthook.HookOK {
		t.Fatalf("hook status = %v, want HookOK after repair", status)
	}
}

// TestRunInitIsIdempotent verifies that running runInit twice in a row makes
// no further change to .claude/settings.json on the second run (acceptance
// criteria 8).
func TestRunInitIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	writeExistingConfig(t, dir)
	writeSettings(t, dir, staleHookSettings())

	var stdout, stderr bytes.Buffer
	if err := runInit(nil, &stdout, &stderr); err != nil {
		t.Fatalf("runInit (first run): %v", err)
	}

	firstRun, err := os.ReadFile(settingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	if err := runInit(nil, &stdout, &stderr); err != nil {
		t.Fatalf("runInit (second run): %v", err)
	}

	secondRun, err := os.ReadFile(settingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstRun, secondRun) {
		t.Fatalf("second runInit changed settings.json:\nfirst:  %s\nsecond: %s", firstRun, secondRun)
	}
}

// TestRunInitPreservesCustomHook verifies that a user-authored non-orcha
// PreToolUse hook survives runInit (acceptance criteria 9).
func TestRunInitPreservesCustomHook(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	writeExistingConfig(t, dir)
	writeSettings(t, dir, customHookSettings())

	var stdout, stderr bytes.Buffer
	if err := runInit(nil, &stdout, &stderr); err != nil {
		t.Fatalf("runInit: %v", err)
	}

	got, err := os.ReadFile(settingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "my-custom-tool") {
		t.Fatalf("settings.json no longer contains the custom hook command: %s", got)
	}
}

func TestRunInitRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"empty name", []string{"--name", "  "}, "name"},
		{"bad concurrency", []string{"--concurrency-cap", "0"}, "concurrency"},
		{"empty llama", []string{"--llama-url", ""}, "llama-url"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sub := t.TempDir()
			chdir(t, sub)
			var stdout, stderr bytes.Buffer
			err := runInit(c.args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want substring %q", err, c.want)
			}
			if _, statErr := os.Stat(filepath.Join(sub, config.DefaultRelativePath)); !os.IsNotExist(statErr) {
				t.Fatalf("config file should not be created on validation error")
			}
		})
	}
}

func TestWriteConfigProducesLoadableYAML(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, config.DefaultRelativePath)

	if err := writeConfig(cfgPath, "demo-project", 5, "http://localhost:9090"); err != nil {
		t.Fatalf("writeConfig: %v", err)
	}

	// Verify the raw YAML contains the new model fields explicitly written by the
	// template (not just inherited from LoadFile defaults).
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	rawStr := string(raw)
	if !strings.Contains(rawStr, "model: "+config.DefaultLLMModel) {
		t.Errorf("generated config missing 'model: %s'; got:\n%s", config.DefaultLLMModel, rawStr)
	}
	if !strings.Contains(rawStr, "draft-model-file: "+config.DefaultLLMDraftModelFile) {
		t.Errorf("generated config missing 'draft-model-file: %s'; got:\n%s", config.DefaultLLMDraftModelFile, rawStr)
	}

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.Project.Name != "demo-project" {
		t.Errorf("project.name = %q", cfg.Project.Name)
	}
	if cfg.Dispatch.MaxActive != 5 {
		t.Errorf("dispatch.max-active = %d", cfg.Dispatch.MaxActive)
	}
	if cfg.LLM.BaseURL != "http://localhost:9090" {
		t.Errorf("llm.base-url = %q", cfg.LLM.BaseURL)
	}
	if cfg.LLM.Model != config.DefaultLLMModel {
		t.Errorf("llm.model = %q, want %q", cfg.LLM.Model, config.DefaultLLMModel)
	}
	if cfg.LLM.DraftModelFile != config.DefaultLLMDraftModelFile {
		t.Errorf("llm.draft-model-file = %q, want %q", cfg.LLM.DraftModelFile, config.DefaultLLMDraftModelFile)
	}
}

func TestWriteRuntimeGitignoreCreatesDefaultEntries(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, ".orcha", ".gitignore")

	if err := writeRuntimeGitignore(path); err != nil {
		t.Fatalf("writeRuntimeGitignore: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	if string(got) != runtimeGitignoreContents {
		t.Fatalf(".gitignore = %q, want %q", string(got), runtimeGitignoreContents)
	}
}

func TestWriteRuntimeGitignoreLeavesExistingFileAlone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, ".orcha", ".gitignore")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	want := []byte("custom-entry\n")
	if err := os.WriteFile(path, want, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := writeRuntimeGitignore(path); err != nil {
		t.Fatalf("writeRuntimeGitignore: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf(".gitignore overwritten: got %q want %q", got, want)
	}
}
