package projecthook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

const testBinaryPath = "/opt/orcha/bin/orcha"

func settingsPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), ".claude", "settings.json")
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func preToolUseEntries(t *testing.T, root map[string]any) []any {
	t.Helper()
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		return nil
	}
	arr, _ := hooks["PreToolUse"].([]any)
	return arr
}

func findMatcher(entries []any, matcher string) map[string]any {
	for _, e := range entries {
		m, _ := e.(map[string]any)
		if m["matcher"] == matcher {
			return m
		}
	}
	return nil
}

func assertOrchaEntry(t *testing.T, entries []any, matcher, expectedCmd string) {
	t.Helper()
	entry := findMatcher(entries, matcher)
	if entry == nil {
		t.Fatalf("%s entry not found", matcher)
	}
	hooksArr, _ := entry["hooks"].([]any)
	if len(hooksArr) != 1 {
		t.Fatalf("%s: want 1 hook, got %d", matcher, len(hooksArr))
	}
	h, _ := hooksArr[0].(map[string]any)
	if h["type"] != hookType || h["command"] != expectedCmd {
		t.Fatalf("%s: unexpected hook: %v", matcher, h)
	}
}

func assertBDDPrimeSessionHook(t *testing.T, root map[string]any, event string) {
	t.Helper()
	hooks, _ := root["hooks"].(map[string]any)
	entries, _ := hooks[event].([]any)
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if ok && entry["matcher"] == "" && entryHasCommand(entry, bddPrimeCommand) {
			return
		}
	}
	t.Fatalf("%s has no managed %q hook", event, bddPrimeCommand)
}

func sessionPrimeCount(root map[string]any, event, command string) int {
	hooks, _ := root["hooks"].(map[string]any)
	entries, _ := hooks[event].([]any)
	count := 0
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok || entry["matcher"] != "" {
			continue
		}
		hooksList, _ := entry["hooks"].([]any)
		for _, hook := range hooksList {
			if m, ok := hook.(map[string]any); ok && m["command"] == command {
				count++
			}
		}
	}
	return count
}

// (a) No settings.json: file is created with all three hooks using absolute path.
func TestEnsureAskUserQuestionHook_NoFile(t *testing.T) {
	path := settingsPath(t)
	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	expectedCmd := absHookCommand(testBinaryPath)
	assertOrchaEntry(t, entries, askUserQuestionMatcher, expectedCmd)
	assertOrchaEntry(t, entries, exitPlanModeMatcher, expectedCmd)
	assertOrchaEntry(t, entries, writeMatcher, expectedCmd)
	assertBDDPrimeSessionHook(t, root, "SessionStart")
	assertBDDPrimeSessionHook(t, root, "PreCompact")
}

func TestEnsureAskUserQuestionHookMigratesLegacySessionHooks(t *testing.T) {
	path := settingsPath(t)
	initial := `{"hooks":{"SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"bd prime"}]}],"PreCompact":[{"matcher":"","hooks":[{"type":"command","command":"bd prime"}]}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatal(err)
	}
	root := readJSON(t, path)
	assertBDDPrimeSessionHook(t, root, "SessionStart")
	assertBDDPrimeSessionHook(t, root, "PreCompact")
	if string(mustReadFile(t, path)) == initial {
		t.Fatal("legacy session hooks were not updated")
	}
}

func TestEnsureAskUserQuestionHookMigratesMixedSessionHooks(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{"hooks":{"PreToolUse":[{"matcher":"AskUserQuestion","hooks":[{"type":"command","command":"` + absCmd + `"}]},{"matcher":"ExitPlanMode","hooks":[{"type":"command","command":"` + absCmd + `"}]},{"matcher":"Write","hooks":[{"type":"command","command":"` + absCmd + `"}]}],"SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"bdd prime"},{"type":"command","command":"bd prime"}]}],"PreCompact":[{"matcher":"","hooks":[{"type":"command","command":"bdd prime"},{"type":"command","command":"bd prime"}]}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatal(err)
	}
	root := readJSON(t, path)
	for _, event := range sessionHookEvents {
		assertBDDPrimeSessionHook(t, root, event)
		if got := sessionPrimeCount(root, event, bddPrimeCommand); got != 1 {
			t.Fatalf("%s has %d %q hooks, want exactly one", event, got, bddPrimeCommand)
		}
		if sessionEventHasLegacyBDPrime(root, event) {
			t.Fatalf("%s still has legacy %q hook", event, legacyBDPrimeCommand)
		}
	}
}

func TestEnsureAskUserQuestionHookDeduplicatesBDDOnlySessionHooks(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{"hooks":{"PreToolUse":[{"matcher":"AskUserQuestion","hooks":[{"type":"command","command":"` + absCmd + `"}]},{"matcher":"ExitPlanMode","hooks":[{"type":"command","command":"` + absCmd + `"}]},{"matcher":"Write","hooks":[{"type":"command","command":"` + absCmd + `"}]}],"SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"bdd prime"},{"type":"command","command":"bdd prime"}]}],"PreCompact":[{"matcher":"","hooks":[{"type":"command","command":"bdd prime"},{"type":"command","command":"bdd prime"}]}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatal(err)
	}
	root := readJSON(t, path)
	for _, event := range sessionHookEvents {
		if got := sessionPrimeCount(root, event, bddPrimeCommand); got != 1 {
			t.Fatalf("%s has %d %q hooks, want exactly one", event, got, bddPrimeCommand)
		}
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// (b) settings.json with unrelated hooks: all three entries added, others preserved.
func TestEnsureAskUserQuestionHook_UnrelatedHooks(t *testing.T) {
	path := settingsPath(t)
	initial := `{
  "hooks": {
    "PreCompact": [
      {
        "matcher": "",
		"hooks": [{"type": "command", "command": "bdd prime"}]
      }
    ],
    "SessionStart": [
      {
        "matcher": "",
		"hooks": [{"type": "command", "command": "bdd prime"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)

	// Unrelated hooks preserved.
	hooks, _ := root["hooks"].(map[string]any)
	if hooks["PreCompact"] == nil {
		t.Error("PreCompact hook was removed")
	}
	if hooks["SessionStart"] == nil {
		t.Error("SessionStart hook was removed")
	}

	entries := preToolUseEntries(t, root)
	expectedCmd := absHookCommand(testBinaryPath)
	assertOrchaEntry(t, entries, askUserQuestionMatcher, expectedCmd)
	assertOrchaEntry(t, entries, exitPlanModeMatcher, expectedCmd)
	assertOrchaEntry(t, entries, writeMatcher, expectedCmd)
}

// (c) All three entries already present with absolute path: file is not rewritten (idempotent).
func TestEnsureAskUserQuestionHook_AlreadyPresent_Idempotent(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ],
    "SessionStart": [
      {"matcher": "", "hooks": [{"type": "command", "command": "bdd prime"}]}
    ],
    "PreCompact": [
      {"matcher": "", "hooks": [{"type": "command", "command": "bdd prime"}]}
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	info1, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	info2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info1.ModTime() != info2.ModTime() {
		t.Error("file was rewritten despite all hooks already being correct")
	}
}

// (c2) All three entries have bare "orcha hook pretooluse": file is rewritten with absolute path.
func TestEnsureAskUserQuestionHook_BareOrcha_Rewritten(t *testing.T) {
	path := settingsPath(t)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "orcha hook pretooluse"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "orcha hook pretooluse"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "orcha hook pretooluse"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	expectedCmd := absHookCommand(testBinaryPath)
	assertOrchaEntry(t, entries, askUserQuestionMatcher, expectedCmd)
	assertOrchaEntry(t, entries, exitPlanModeMatcher, expectedCmd)
	assertOrchaEntry(t, entries, writeMatcher, expectedCmd)
}

// (d) AskUserQuestion has a user custom command: preserved; ExitPlanMode and Write are added.
func TestEnsureAskUserQuestionHook_UserCustomEntry_Preserved(t *testing.T) {
	path := settingsPath(t)
	customCmd := "my-custom-pretooluse-script"
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + customCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)

	// Custom AskUserQuestion preserved.
	entry := findMatcher(entries, askUserQuestionMatcher)
	if entry == nil {
		t.Fatal("AskUserQuestion entry was removed")
	}
	hooksArr, _ := entry["hooks"].([]any)
	h, _ := hooksArr[0].(map[string]any)
	if h["command"] != customCmd {
		t.Fatalf("user custom command was overwritten: got %s, want %s", h["command"], customCmd)
	}

	// ExitPlanMode and Write added with absolute path.
	expectedCmd := absHookCommand(testBinaryPath)
	assertOrchaEntry(t, entries, exitPlanModeMatcher, expectedCmd)
	assertOrchaEntry(t, entries, writeMatcher, expectedCmd)
}

// (e) AskUserQuestion and ExitPlanMode present (ours), Write missing: Write is added.
func TestEnsureAskUserQuestionHook_OnlyWriteMissing(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	assertOrchaEntry(t, entries, askUserQuestionMatcher, absCmd)
	assertOrchaEntry(t, entries, exitPlanModeMatcher, absCmd)
	assertOrchaEntry(t, entries, writeMatcher, absCmd)
}

// (f) InspectAskUserQuestionHook: all three entries with absolute path → HookOK.
func TestInspectAskUserQuestionHook_AllPresent(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookOK {
		t.Fatalf("want HookOK, got %v", status)
	}
}

// (g) InspectAskUserQuestionHook: Write missing → HookMissing.
func TestInspectAskUserQuestionHook_WriteMissing(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookMissing {
		t.Fatalf("want HookMissing, got %v", status)
	}
}

// (h) InspectAskUserQuestionHook: AskUserQuestion custom → HookCustom.
func TestInspectAskUserQuestionHook_CustomEntry(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "my-custom-hook"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookCustom {
		t.Fatalf("want HookCustom, got %v", status)
	}
}

// (j) InspectAskUserQuestionHook: all entries use a stale absolute orcha path → HookStale.
func TestInspectAskUserQuestionHook_StaleAbsolutePath(t *testing.T) {
	path := settingsPath(t)
	staleCmd := "/usr/local/bin/orcha hook pretooluse"
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + staleCmd + `"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + staleCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + staleCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookStale {
		t.Fatalf("want HookStale, got %v", status)
	}
}

// (k) EnsureAskUserQuestionHook: stale absolute path entries are rewritten to the current exe.
func TestEnsureAskUserQuestionHook_StaleAbsolutePath_Rewritten(t *testing.T) {
	path := settingsPath(t)
	staleCmd := "/usr/local/bin/orcha hook pretooluse"
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + staleCmd + `"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + staleCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + staleCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	expectedCmd := absHookCommand(testBinaryPath)
	assertOrchaEntry(t, entries, askUserQuestionMatcher, expectedCmd)
	assertOrchaEntry(t, entries, exitPlanModeMatcher, expectedCmd)
	assertOrchaEntry(t, entries, writeMatcher, expectedCmd)
}

// (l) InspectAskUserQuestionHook: custom commands are still HookCustom, not HookStale.
func TestInspectAskUserQuestionHook_CustomNegatives(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
	}{
		{"arbitrary tool", "my-custom-tool"},
		{"orcha-wrap basename", "/opt/orcha-wrap hook pretooluse"},
		{"wrong suffix", "orcha hook somethingelse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := settingsPath(t)
			absCmd := absHookCommand(testBinaryPath)
			initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + tc.cmd + `"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
				t.Fatal(err)
			}

			status, err := InspectAskUserQuestionHook(path, testBinaryPath)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status != HookCustom {
				t.Fatalf("cmd %q: want HookCustom, got %v", tc.cmd, status)
			}
		})
	}
}

// (m) EnsureAskUserQuestionHook: genuinely custom commands are preserved untouched.
func TestEnsureAskUserQuestionHook_CustomNegatives_Preserved(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
	}{
		{"arbitrary tool", "my-custom-tool"},
		{"orcha-wrap basename", "/opt/orcha-wrap hook pretooluse"},
		{"wrong suffix", "orcha hook somethingelse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := settingsPath(t)
			initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "` + tc.cmd + `"}]
      }
    ]
  }
}`
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			root := readJSON(t, path)
			entries := preToolUseEntries(t, root)
			entry := findMatcher(entries, askUserQuestionMatcher)
			if entry == nil {
				t.Fatal("AskUserQuestion entry was removed")
			}
			hooksArr, _ := entry["hooks"].([]any)
			h, _ := hooksArr[0].(map[string]any)
			if h["command"] != tc.cmd {
				t.Fatalf("cmd %q was overwritten with %q", tc.cmd, h["command"])
			}
		})
	}
}

// (i) InspectAskUserQuestionHook: all entries bare "orcha hook pretooluse" → HookBareOrcha.
func TestInspectAskUserQuestionHook_BareOrcha(t *testing.T) {
	path := settingsPath(t)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": "orcha hook pretooluse"}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "orcha hook pretooluse"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "orcha hook pretooluse"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookBareOrcha {
		t.Fatalf("want HookBareOrcha, got %v", status)
	}
}

// (s) InspectAskUserQuestionHook: AskUserQuestion has a hook item whose "command" is not a
// string → HookCustom (cmd="" falls through as non-managed), not HookOK or HookMissing.
// Paired with (r) which covers the EnsureAskUserQuestionHook repair path.
func TestInspectAskUserQuestionHook_NonStringCommand_IsCustom(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": 42}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookCustom {
		t.Fatalf("want HookCustom (non-string command is non-managed), got %v", status)
	}
}

// (r) EnsureAskUserQuestionHook: entry with a hook item whose "command" is not a string is
// treated as custom and NOT injected — consistent with InspectAskUserQuestionHook returning
// HookCustom for the same item (cmd="" falls through as non-managed).
func TestEnsureAskUserQuestionHook_NonStringCommand_NotInjected(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	// AskUserQuestion has a hook item with a numeric "command" value (malformed but possible).
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [{"type": "command", "command": 42}]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	entry := findMatcher(entries, askUserQuestionMatcher)
	if entry == nil {
		t.Fatal("AskUserQuestion entry was removed")
	}
	hooksArr, _ := entry["hooks"].([]any)
	if len(hooksArr) != 1 {
		t.Fatalf("AskUserQuestion hooks len: want 1 (original only), got %d", len(hooksArr))
	}
	h, _ := hooksArr[0].(map[string]any)
	if cmd, ok := h["command"].(float64); !ok || cmd != 42 {
		t.Fatalf("AskUserQuestion hook command was modified; want numeric 42, got %v", h["command"])
	}
}

// (p) InspectAskUserQuestionHook: AskUserQuestion has empty hooks array, other two correct → HookMissing, not HookOK.
// Regression: the hooks-list loop is vacuously true for empty slices, allowing a false HookOK.
func TestInspectAskUserQuestionHook_EmptyHooksList_IsMissing(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": []
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookMissing {
		t.Fatalf("want HookMissing (empty hooks array is not OK), got %v", status)
	}
}

// (q) EnsureAskUserQuestionHook: AskUserQuestion has empty hooks array → repaired to expected command.
func TestEnsureAskUserQuestionHook_EmptyHooksList_Repaired(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": []
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	assertOrchaEntry(t, entries, askUserQuestionMatcher, absCmd)
	assertOrchaEntry(t, entries, exitPlanModeMatcher, absCmd)
	assertOrchaEntry(t, entries, writeMatcher, absCmd)
}

// (n) InspectAskUserQuestionHook: entry with both expected cmd and extra stale cmd → HookStale, not HookOK.
// Regression: short-circuiting on entryHasCommand(expected) would miss the stale command.
func TestInspectAskUserQuestionHook_ExpectedPlusStale_IsStale(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	staleCmd := "/usr/local/bin/orcha hook pretooluse"
	// AskUserQuestion has both the expected command AND a stale one in its hooks list.
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [
          {"type": "command", "command": "` + absCmd + `"},
          {"type": "command", "command": "` + staleCmd + `"}
        ]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookStale {
		t.Fatalf("want HookStale (mixed entry has stale command), got %v", status)
	}
}

// (t) InspectAskUserQuestionHook: entry with only a non-map hook item (e.g. null) → HookMissing.
// Non-map items (JSON null, strings, etc.) are transparent: they are not custom commands, so the
// entry behaves as if empty. EnsureAskUserQuestionHook will inject the expected command alongside them.
func TestInspectAskUserQuestionHook_NonMapHookItem_IsMissing(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	// AskUserQuestion entry has a JSON null as its only hook item — no managed command present.
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [null]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != HookMissing {
		t.Fatalf("want HookMissing (non-map item treated as absent, not custom), got %v", status)
	}
}

// (u) EnsureAskUserQuestionHook: entry with only a non-map hook item → expected command added alongside it.
// After repair the entry holds both the original null and the expected command; Inspect then returns HookOK.
func TestEnsureAskUserQuestionHook_NonMapHookItem_Repaired(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [null]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	entry := findMatcher(entries, askUserQuestionMatcher)
	if entry == nil {
		t.Fatal("AskUserQuestion entry was removed")
	}
	hooksArr, _ := entry["hooks"].([]any)
	found := false
	for _, h := range hooksArr {
		if m, ok := h.(map[string]any); ok {
			if cmd, _ := m["command"].(string); cmd == absCmd {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected command %q not injected; hooks: %v", absCmd, hooksArr)
	}
	// Inspect after repair must return HookOK: non-map item alongside a managed command is OK.
	status, err := InspectAskUserQuestionHook(path, testBinaryPath)
	if err != nil {
		t.Fatalf("unexpected inspect error: %v", err)
	}
	if status != HookOK {
		t.Fatalf("want HookOK after repair (non-map + managed cmd), got %v", status)
	}
}

// (o) EnsureAskUserQuestionHook: entry with expected cmd + extra stale cmd → stale rewritten, expected preserved.
// Regression: a single-command rewrite would miss the stale command when the first managed cmd is already current.
func TestEnsureAskUserQuestionHook_ExpectedPlusStale_StaleRewritten(t *testing.T) {
	path := settingsPath(t)
	absCmd := absHookCommand(testBinaryPath)
	staleCmd := "/usr/local/bin/orcha hook pretooluse"
	initial := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "AskUserQuestion",
        "hooks": [
          {"type": "command", "command": "` + absCmd + `"},
          {"type": "command", "command": "` + staleCmd + `"}
        ]
      },
      {
        "matcher": "ExitPlanMode",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      },
      {
        "matcher": "Write",
        "hooks": [{"type": "command", "command": "` + absCmd + `"}]
      }
    ]
  }
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureAskUserQuestionHook(path, testBinaryPath); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	root := readJSON(t, path)
	entries := preToolUseEntries(t, root)
	entry := findMatcher(entries, askUserQuestionMatcher)
	if entry == nil {
		t.Fatal("AskUserQuestion entry was removed")
	}
	hooksArr, _ := entry["hooks"].([]any)
	for _, h := range hooksArr {
		hm, _ := h.(map[string]any)
		if cmd, _ := hm["command"].(string); cmd == staleCmd {
			t.Fatalf("stale command %q was not rewritten", staleCmd)
		}
	}
	// All commands in the entry should now equal the expected command.
	for _, h := range hooksArr {
		hm, _ := h.(map[string]any)
		if cmd, _ := hm["command"].(string); cmd != absCmd {
			t.Fatalf("unexpected command %q after rewrite; want %q", cmd, absCmd)
		}
	}
}
