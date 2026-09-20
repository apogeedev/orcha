package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hookCheckSettingsPath(dir string) string {
	return filepath.Join(dir, ".claude", "settings.json")
}

func writeHookCheckSettings(t *testing.T, dir string, v any) {
	t.Helper()
	path := hookCheckSettingsPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func hookCheckEntry(matcher, command string) any {
	return map[string]any{
		"matcher": matcher,
		"hooks": []any{
			map[string]any{"type": "command", "command": command},
		},
	}
}

func hookCheckSettingsWithCommand(cmd string) any {
	return map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				hookCheckEntry("AskUserQuestion", cmd),
				hookCheckEntry("ExitPlanMode", cmd),
				hookCheckEntry("Write", cmd),
			},
		},
	}
}

// TestDirectorCreate_RefusesOnStaleHook verifies that when the project's
// .claude/settings.json points the managed PreToolUse hook at an orcha path
// that no longer exists, director creation is refused with a 4xx, the error
// names the stale and expected paths, and no tmux window is spawned.
func TestDirectorCreate_RefusesOnStaleHook(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	projectDir := t.TempDir()
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand("/usr/local/bin/orcha hook pretooluse"))

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 || rr.Code >= 500 {
		t.Fatalf("status = %d, want 4xx; body=%s", rr.Code, rr.Body.String())
	}
	if rt.spawnCalled {
		t.Errorf("Spawn was called; want spawn refused before reaching runtime")
	}
	if !strings.Contains(rr.Body.String(), "/usr/local/bin/orcha hook pretooluse") {
		t.Errorf("body = %q, want it to name the stale path", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "doctor --fix") {
		t.Errorf("body = %q, want it to mention `orcha doctor --fix`", rr.Body.String())
	}
}

// TestDirectorCreate_RefusesOnMissingHook verifies that an entirely absent
// PreToolUse hook also refuses spawn.
func TestDirectorCreate_RefusesOnMissingHook(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	projectDir := t.TempDir() // no .claude/settings.json at all

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code < 400 || rr.Code >= 500 {
		t.Fatalf("status = %d, want 4xx; body=%s", rr.Code, rr.Body.String())
	}
	if rt.spawnCalled {
		t.Errorf("Spawn was called; want spawn refused before reaching runtime")
	}
	if !strings.Contains(rr.Body.String(), "doctor --fix") {
		t.Errorf("body = %q, want it to mention `orcha doctor --fix`", rr.Body.String())
	}
}

// TestDirectorCreate_AllowsBareOrchaHook verifies that the legacy bare
// "orcha hook pretooluse" form does not block spawn.
func TestDirectorCreate_AllowsBareOrchaHook(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	projectDir := t.TempDir()
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand("orcha hook pretooluse"))

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.spawnCalled {
		t.Errorf("Spawn was not called; want spawn to proceed for HookBareOrcha")
	}
}

// TestDirectorCreate_AllowsCustomHook verifies that a user-authored non-orcha
// PreToolUse hook does not block spawn.
func TestDirectorCreate_AllowsCustomHook(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	projectDir := t.TempDir()
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand("my-custom-tool"))

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.spawnCalled {
		t.Errorf("Spawn was not called; want spawn to proceed for HookCustom")
	}

	// The custom hook must survive untouched.
	raw, err := os.ReadFile(hookCheckSettingsPath(projectDir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "my-custom-tool") {
		t.Errorf("settings.json no longer contains the custom hook command: %s", raw)
	}
}

// TestDirectorCreate_AllowsCorrectHook verifies that an already-correct
// absolute-path hook (matching the running test binary) does not block spawn.
func TestDirectorCreate_AllowsCorrectHook(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand(exe+" hook pretooluse"))

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.spawnCalled {
		t.Errorf("Spawn was not called; want spawn to proceed for HookOK")
	}
}

// TestDirectorCreate_EmptyProjectDirSkipsHookCheck verifies backward
// compatibility: an empty projectDir (as used by tests that don't care about
// the hook check) never triggers the spawn refusal.
func TestDirectorCreate_EmptyProjectDirSkipsHookCheck(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)
	mux := buildDirectorMux(reg, store, rt)

	body := `{"agent_name":"claude","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.spawnCalled {
		t.Errorf("Spawn was not called; want spawn to proceed when projectDir is empty")
	}
}

// TestDirectorCreate_CodexIgnoresStaleHook verifies that the Claude-specific
// PreToolUse hook invariant does not block a Codex-family director: Codex
// never emits AskUserQuestion, so a stale/missing Claude hook is irrelevant
// to it and must not refuse its spawn.
func TestDirectorCreate_CodexIgnoresStaleHook(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	projectDir := t.TempDir()
	writeHookCheckSettings(t, projectDir, hookCheckSettingsWithCommand("/usr/local/bin/orcha hook pretooluse"))

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	body := `{"agent_name":"codex","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.spawnCalled {
		t.Errorf("Spawn was not called; want Codex spawn to proceed despite stale Claude hook")
	}
}

// TestDirectorCreate_CodexIgnoresMissingHook verifies the same for a
// Codex-family director when the hook is entirely absent.
func TestDirectorCreate_CodexIgnoresMissingHook(t *testing.T) {
	t.Parallel()
	store := openDirectorTestStore(t)
	reg := defaultTestRegistry(t)
	rt := newStubRuntime(store)

	projectDir := t.TempDir() // no .claude/settings.json at all

	mux := http.NewServeMux()
	DirectorHandlers(mux, reg, store, nil, rt, nil, nil, nil, projectDir, BuildInfo{})

	body := `{"agent_name":"codex","plan_mode":false,"prompt":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/api/director/sessions", strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if !rt.spawnCalled {
		t.Errorf("Spawn was not called; want Codex spawn to proceed despite missing Claude hook")
	}
}
