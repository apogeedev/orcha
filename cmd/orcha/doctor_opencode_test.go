package main

import (
	"bytes"
	"fmt"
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
  "--version ") echo "${OPENCODE_VERSION:-opencode v2.7.0}" ;;
  "--help ") echo "$OPENCODE_HELP" ;;
  "service get") echo "${OPENCODE_SERVICE_DISABLED-true}"; [ -n "${OPENCODE_SERVICE_DISABLED-true}" ] ;;
  "debug paths") echo "a diagnostic" >&2; echo "$OPENCODE_DB" ;;
  "auth list") echo "[{\"id\":\"$OPENCODE_AUTH\",\"name\":\"Display Name\"}]" ;;
  "models --standalone") echo "$OPENCODE_MODELS" ;;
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
	if result.Level != levelFail || !strings.Contains(result.Message, "not found") || !strings.Contains(result.Message, "'npm install -g @opencode/cli'") {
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
      OPENCODE_HELP: --server --auto --session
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
      OPENCODE_HELP: --server --auto --session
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
      OPENCODE_HELP: --server --auto --session
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
      OPENCODE_COUNT: `+countPath+`
  - name: opencode-two
    model: acme/model-one
    reviewer: claude
    envs:
      PATH: `+binDir+`
      OPENCODE_DB: `+dbPath+`
      OPENCODE_HELP: --server --auto --session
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
	if got := strings.Count(strings.TrimSpace(string(calls)), "\n") + 1; got != 6 {
		t.Fatalf("OpenCode invocation count = %d, want 6 (one environment)", got)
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
      OPENCODE_HELP: --server --auto --session
      OPENCODE_MODELS: other/model
`)
	result := checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "absent from 'opencode models --standalone'") {
		t.Fatalf("result = %+v, want missing model failure", result)
	}

	configPath := filepath.Join(dir, ".orcha", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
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
      OPENCODE_HELP: --server --automatic --session-list
      OPENCODE_MODELS: acme/model-one-preview
      OPENCODE_AUTH: acme
`)
	result := checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "--auto") {
		t.Fatalf("result = %+v, want exact capability failure", result)
	}

	configPath := filepath.Join(dir, ".orcha", "config.yaml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "--server --automatic --session-list", "--server --auto --session", 1))
	if err := os.WriteFile(configPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	result = checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "absent from 'opencode models --standalone'") {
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
      OPENCODE_HELP: --server --auto --session
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
`)
	result := checkOpenCode(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "database is not readable") {
		t.Fatalf("result = %+v, want inaccessible database failure", result)
	}
}

// checkFakeOpenCode runs the check for one otherwise healthy agent with extra
// environment entries, and returns the CLI calls it made.
func checkFakeOpenCode(t *testing.T, model string, envs map[string]string) (Result, []string) {
	t.Helper()
	dir := t.TempDir()
	writeFakeOpenCode(t, dir)
	countPath := filepath.Join(dir, "calls")
	dbPath := filepath.Join(dir, "opencode.db")
	if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider, _, _ := strings.Cut(model, "/")
	all := map[string]string{
		"PATH":            dir,
		"OPENCODE_DB":     dbPath,
		"OPENCODE_HELP":   "--server --auto --session",
		"OPENCODE_MODELS": model,
		"OPENCODE_AUTH":   provider,
		"OPENCODE_COUNT":  countPath,
	}
	for key, value := range envs {
		all[key] = value
	}
	config := "agents:\n  - name: opencode\n    model: " + model + "\n    reviewer: claude\n    envs:\n"
	for key, value := range all {
		config += fmt.Sprintf("      %s: %q\n", key, value)
	}
	writeOpenCodeConfig(t, dir, config)
	result := checkOpenCode(dir)
	calls, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatal(err)
	}
	return result, strings.Split(strings.TrimSpace(string(calls)), "\n")
}

func TestCheckOpenCodeVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		level   checkLevel
		message string
	}{
		{"opencode v2.7.0", levelOK, "ready"},
		{"2.0.0", levelOK, "ready"},
		{"10.0.0", levelOK, "ready"},
		{"1.99.9", levelFail, "https://v2.opencode.ai/migrate-v1"},
		{"opencode v1.4.0", levelFail, "upgrade to OpenCode 2.x"},
		{"local build", levelWarn, "could not parse"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			result, calls := checkFakeOpenCode(t, "acme/model-one", map[string]string{"OPENCODE_VERSION": tc.version})
			if result.Level != tc.level || !strings.Contains(result.Message, tc.message) {
				t.Fatalf("result = %+v, want level %v and %q", result, tc.level, tc.message)
			}
			if tc.level == levelFail && len(calls) != 1 {
				t.Fatalf("calls = %q, want only --version on an unsupported CLI", calls)
			}
		})
	}
}

func TestCheckOpenCodeSharedServiceWarning(t *testing.T) {
	// The fake CLI fails the lookup when the value is empty.
	for name, value := range map[string]string{"enabled": "false", "unknown": ""} {
		t.Run(name, func(t *testing.T) {
			result, _ := checkFakeOpenCode(t, "acme/model-one", map[string]string{"OPENCODE_SERVICE_DISABLED": value})
			if result.Level != levelWarn {
				t.Fatalf("result = %+v, want warning", result)
			}
			for _, want := range []string{"private server", "two agents could edit one worktree", "'opencode service set disabled true'", "pairing"} {
				if !strings.Contains(result.Message, want) {
					t.Errorf("message %q does not mention %q", result.Message, want)
				}
			}
		})
	}
}

func TestCheckOpenCodeMatchesCredentialsByProviderID(t *testing.T) {
	if result, _ := checkFakeOpenCode(t, "some-cloud/model-one", nil); result.Level != levelOK {
		t.Fatalf("result = %+v, want OK", result)
	}
	result, _ := checkFakeOpenCode(t, "some-cloud/model-one", map[string]string{"OPENCODE_AUTH": "some-cloud-eu"})
	if result.Level != levelWarn || !strings.Contains(result.Message, "could not confirm credentials") {
		t.Fatalf("result = %+v, want credentials warning", result)
	}
}

func TestCheckOpenCodeRejectsInMemoryDB(t *testing.T) {
	result, _ := checkFakeOpenCode(t, "acme/model-one", map[string]string{"OPENCODE_DB": ":memory:"})
	if result.Level != levelFail || !strings.Contains(result.Message, "OPENCODE_DB") {
		t.Fatalf("result = %+v, want database failure", result)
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
      OPENCODE_HELP: --server --auto --session
      OPENCODE_MODELS: acme/model-one
      OPENCODE_AUTH: acme
      OPENCODE_SERVICE_DISABLED: "false"
      OPENCODE_COUNT: `+countPath+`
`)
	chdir(t, dir)
	saved := doctorChecks
	t.Cleanup(func() { doctorChecks = saved })
	doctorChecks = []Check{{Name: "OpenCode worker environments", Run: checkOpenCode}}
	var stdout bytes.Buffer
	if err := runDoctor([]string{"--fix"}, &stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: %v", err)
	}
	if !strings.Contains(stdout.String(), "opencode service set disabled true") {
		t.Fatalf("output = %q, want the command to disable the service", stdout.String())
	}
	calls, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Split(strings.TrimSpace(string(calls)), "\n"), []string{
		"--version", "--help", "service get disabled", "models --standalone", "debug paths db", "auth list --standalone --format json",
	}; !sameStrings(got, want) {
		t.Fatalf("OpenCode calls = %q, want diagnostic-only calls %q", got, want)
	}
}

func sameStrings(got, want []string) bool {
	return strings.Join(got, "\n") == strings.Join(want, "\n")
}
