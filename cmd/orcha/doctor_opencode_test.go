package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeOpenCodeConfig(t *testing.T, dir, agents string) {
	t.Helper()
	configDir := filepath.Join(dir, ".orcha")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("project:\n  name: test\n"+agents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeFakeOpenCode(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "opencode")
	const script = `#!/bin/sh
if [ -n "$OPENCODE_COUNT" ]; then echo "$*" >> "$OPENCODE_COUNT"; fi
case "$1 $2" in
  "--version ") echo "OpenCode 1.18.23" ;;
  "run --help") echo "$OPENCODE_HELP" ;;
  "db path") echo "$OPENCODE_DB" ;;
  "auth list") echo "$OPENCODE_AUTH" ;;
  "models ") echo "$OPENCODE_MODELS" ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckOpenCodeSkipsProjectsWithoutExplicitOpenCodeAgents(t *testing.T) {
	dir := t.TempDir()
	writeOpenCodeConfig(t, dir, "agents:\n  - name: codex\n")
	result := checkOpenCode(dir)
	if result.Level != levelOK || result.Message != "not configured" {
		t.Fatalf("result = %+v, want skipped OK", result)
	}
}

func TestCheckOpenCodeMissingBinaryFails(t *testing.T) {
	dir := t.TempDir()
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+filepath.Join(dir, "empty-bin")+`
`)
	result := checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "not found") {
		t.Fatalf("result = %+v, want missing binary failure", result)
	}
}

func TestCheckOpenCodeDiagnostics(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpenCode(t, binDir)
	dbPath := filepath.Join(dir, "opencode.db")
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode
    model: acme/model-one
    effort: high
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --interactive --auto --model --title --variant
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
`)
	result := checkOpenCode(dir)
	if result.Level != levelOK {
		t.Fatalf("result = %+v, want OK", result)
	}
}

func TestCheckOpenCodeMissingDBWarnsAndNeverLeaksSecrets(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpenCode(t, binDir)
	secret := "do-not-print-this-secret"
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+filepath.Join(dir, "missing.db")+`
      OPENCODE_HELP: --interactive --auto --model --title
      OPENCODE_MODELS: acme/model-one
      ACME_API_KEY: `+secret+`
`)
	result := checkOpenCode(dir)
	if result.Level != levelWarn || !strings.Contains(result.Message, "database has not been created") {
		t.Fatalf("result = %+v, want missing DB warning", result)
	}
	if strings.Contains(result.Message, secret) {
		t.Fatalf("message leaked a secret: %q", result.Message)
	}
}

func TestCheckOpenCodeDeduplicatesSharedEnvironment(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpenCode(t, binDir)
	dbPath := filepath.Join(dir, "opencode.db")
	countPath := filepath.Join(dir, "calls")
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode-one
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --interactive --auto --model --title --variant
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
      OPENCODE_COUNT: `+countPath+`
  - name: opencode-two
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --interactive --auto --model --title --variant
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
      OPENCODE_COUNT: `+countPath+`
`)
	result := checkOpenCode(dir)
	if result.Level != levelOK {
		t.Fatalf("result = %+v, want OK", result)
	}
	calls, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(calls)), "\n") + 1; got != 5 {
		t.Fatalf("OpenCode invocation count = %d, want 5 (one environment)", got)
	}
}

func TestCheckOpenCodeReportsCapabilityModelAndAuthProblems(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpenCode(t, binDir)
	dbPath := filepath.Join(dir, "custom.db")
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode
    model: acme/model-one
    effort: high
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --interactive --auto --model --title
      OPENCODE_MODELS: other/model
`)
	result := checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "--variant") {
		t.Fatalf("result = %+v, want missing variant failure", result)
	}

	// Once the CLI surface works, an unavailable model is a separate failure.
	configPath := filepath.Join(dir, ".orcha", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "--interactive --auto --model --title", "--interactive --auto --model --title --variant", 1))
	if err := os.WriteFile(configPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	result = checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "absent from 'opencode models'") {
		t.Fatalf("result = %+v, want missing model failure", result)
	}

	data = []byte(strings.Replace(string(data), "other/model", "acme/model-one", 1))
	if err := os.WriteFile(configPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	result = checkOpenCode(dir)
	if result.Level != levelWarn || !strings.Contains(result.Message, "could not confirm credentials") {
		t.Fatalf("result = %+v, want uncertain auth warning", result)
	}
}

func TestCheckOpenCodeRejectsNearCollisionCapabilitiesAndModels(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpenCode(t, binDir)
	dbPath := filepath.Join(dir, "opencode.db")
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --automatic --model-file --titlecase --interactive-mode
      OPENCODE_MODELS: acme/model-one-preview
      OPENCODE_AUTH: acme
`)
	result := checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "--interactive") {
		t.Fatalf("result = %+v, want exact capability failure", result)
	}

	configPath := filepath.Join(dir, ".orcha", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "--automatic --model-file --titlecase --interactive-mode", "--interactive --auto --model --title", 1))
	if err := os.WriteFile(configPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	result = checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "absent from 'opencode models'") {
		t.Fatalf("result = %+v, want exact model failure", result)
	}
}

func TestCheckOpenCodeInaccessibleDBFails(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpenCode(t, binDir)
	dbPath := filepath.Join(dir, "opencode.db")
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o000); err != nil {
		t.Fatal(err)
	}
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --interactive --auto --model --title
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
`)
	result := checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "database is not readable") {
		t.Fatalf("result = %+v, want inaccessible database failure", result)
	}
}

func TestDoctorFixDoesNotMutateOpenCode(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpenCode(t, binDir)
	dbPath := filepath.Join(dir, "opencode.db")
	countPath := filepath.Join(dir, "calls")
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOpenCodeConfig(t, dir, `agents:
  - name: opencode
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --interactive --auto --model --title
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
      OPENCODE_COUNT: `+countPath+`
`)
	chdir(t, dir)
	saved := doctorChecks
	t.Cleanup(func() { doctorChecks = saved })
	doctorChecks = []Check{{Name: "OpenCode worker environments", Run: checkOpenCode}}
	if err := runDoctor([]string{"--fix"}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: %v", err)
	}
	calls, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Split(strings.TrimSpace(string(calls)), "\n"), []string{"--version", "run --help", "db path", "models", "auth list"}; !sameStrings(got, want) {
		t.Fatalf("OpenCode calls = %q, want diagnostic-only calls %q", got, want)
	}
}

func sameStrings(got, want []string) bool {
	return strings.Join(got, "\n") == strings.Join(want, "\n")
}
