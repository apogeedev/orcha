package projecthook

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	askUserQuestionMatcher = "AskUserQuestion"
	exitPlanModeMatcher    = "ExitPlanMode"
	writeMatcher           = "Write"
	bareOrchaCommand       = "orcha hook pretooluse"
	bddPrimeCommand        = "bdd prime"
	legacyBDPrimeCommand   = "bd prime"
	hookType               = "command"
)

var sessionHookEvents = []string{"SessionStart", "PreCompact"}

// QuestionHookSettings returns inline Claude settings JSON (for --settings)
// that installs only the AskUserQuestion PreToolUse hook. binaryPath must
// already be quoted for the shell.
func QuestionHookSettings(binaryPath string) string {
	out, _ := json.Marshal(map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{hookEntryFor(askUserQuestionMatcher, absHookCommand(binaryPath))},
	}}) // strings, slices and maps only: cannot fail
	return string(out)
}

func absHookCommand(binaryPath string) string {
	return binaryPath + " hook pretooluse"
}

// EnsureAskUserQuestionHook merges the managed PreToolUse entries and bdd prime
// SessionStart/PreCompact entries into the Claude settings.json at the given path,
// using binaryPath as the absolute orcha executable. It is idempotent: entries
// already pointing to the absolute command are left alone; any orcha-managed
// entry (bare "orcha hook pretooluse" or a stale absolute path) is rewritten to
// the current exe; user-customised entries are preserved.
func EnsureAskUserQuestionHook(settingsPath, binaryPath string) error {
	raw, err := os.ReadFile(settingsPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("projecthook: read %s: %w", settingsPath, err)
	}

	var root map[string]any
	if os.IsNotExist(err) {
		root = map[string]any{}
	} else {
		if err := json.Unmarshal(raw, &root); err != nil {
			return fmt.Errorf("projecthook: parse %s: %w", settingsPath, err)
		}
	}

	if !needsHook(root, binaryPath) && !needsSessionHooks(root) {
		return nil
	}

	mergeHook(root, binaryPath)
	mergeSessionHooks(root)

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("projecthook: marshal: %w", err)
	}
	out = append(out, '\n')

	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		return fmt.Errorf("projecthook: mkdir %s: %w", filepath.Dir(settingsPath), err)
	}
	if err := os.WriteFile(settingsPath, out, 0o644); err != nil {
		return fmt.Errorf("projecthook: write %s: %w", settingsPath, err)
	}
	return nil
}

func needsSessionHooks(root map[string]any) bool {
	for _, event := range sessionHookEvents {
		if sessionEventBDDPrimeCount(root, event) != 1 || sessionEventHasLegacyBDPrime(root, event) {
			return true
		}
	}
	return false
}

func sessionEventBDDPrimeCount(root map[string]any, event string) int {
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
			if m, ok := hook.(map[string]any); ok && m["command"] == bddPrimeCommand {
				count++
			}
		}
	}
	return count
}

func sessionEventHasLegacyBDPrime(root map[string]any, event string) bool {
	hooks, _ := root["hooks"].(map[string]any)
	entries, _ := hooks[event].([]any)
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if ok && entry["matcher"] == "" && entryHasCommand(entry, legacyBDPrimeCommand) {
			return true
		}
	}
	return false
}

func mergeSessionHooks(root map[string]any) {
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
		root["hooks"] = hooks
	}
	for _, event := range sessionHookEvents {
		entries, _ := hooks[event].([]any)
		var managedEntry map[string]any
		hasBDDPrime := false
		for _, item := range entries {
			entry, ok := item.(map[string]any)
			if !ok || entry["matcher"] != "" {
				continue
			}
			if managedEntry == nil {
				managedEntry = entry
			}
			hooksList, _ := entry["hooks"].([]any)
			filtered := make([]any, 0, len(hooksList))
			for _, hook := range hooksList {
				m, ok := hook.(map[string]any)
				if !ok {
					filtered = append(filtered, hook)
					continue
				}
				cmd, _ := m["command"].(string)
				if cmd == legacyBDPrimeCommand || cmd == bddPrimeCommand {
					if hasBDDPrime {
						continue
					}
					m["command"] = bddPrimeCommand
					hasBDDPrime = true
				}
				filtered = append(filtered, hook)
			}
			entry["hooks"] = filtered
		}
		if hasBDDPrime {
			continue
		}
		if managedEntry != nil {
			hooksList, _ := managedEntry["hooks"].([]any)
			managedEntry["hooks"] = append(hooksList, map[string]any{"type": hookType, "command": bddPrimeCommand})
			continue
		}
		hooks[event] = append(entries, hookEntryFor("", bddPrimeCommand))
	}
}

func sessionEventHasBDDPrime(root map[string]any, event string) bool {
	hooks, _ := root["hooks"].(map[string]any)
	entries, _ := hooks[event].([]any)
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if ok && entry["matcher"] == "" && entryHasCommand(entry, bddPrimeCommand) {
			return true
		}
	}
	return false
}

// HookStatus describes the state of the PreToolUse hooks.
type HookStatus int

const (
	HookOK        HookStatus = iota // all entries present and pointing to the absolute-path command
	HookMissing                     // one or more entries absent
	HookBareOrcha                   // entries present but using bare "orcha hook pretooluse" (legacy, auto-fixable)
	HookStale                       // entries present but using a stale absolute orcha path (auto-fixable)
	HookCustom                      // an entry exists but points to a non-orcha command
)

// allMatchers lists all PreToolUse matchers managed by orcha.
var allMatchers = []string{askUserQuestionMatcher, exitPlanModeMatcher, writeMatcher}

// InspectAskUserQuestionHook returns the current state of the PreToolUse hooks
// (AskUserQuestion, ExitPlanMode, and Write) in settingsPath, relative to the
// expected absolute binaryPath. Returns HookMissing if the file does not exist.
//
// Each matcher entry is classified independently by classifyHooksList, then the
// results are aggregated: HookMissing and HookCustom short-circuit immediately;
// HookStale and HookBareOrcha accumulate; HookOK is returned only when every
// entry independently classifies as HookOK.
func InspectAskUserQuestionHook(settingsPath, binaryPath string) (HookStatus, error) {
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return HookMissing, nil
		}
		return HookMissing, fmt.Errorf("projecthook: read %s: %w", settingsPath, err)
	}

	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return HookMissing, fmt.Errorf("projecthook: parse %s: %w", settingsPath, err)
	}

	expectedCmd := absHookCommand(binaryPath)
	hasStale := false
	hasBare := false
	for _, matcher := range allMatchers {
		entry := findEntry(root, matcher)
		if entry == nil {
			return HookMissing, nil
		}
		hooksList, _ := entry["hooks"].([]any)
		switch s := classifyHooksList(hooksList, expectedCmd); s {
		case HookOK:
			// entry is fully correct; continue to the next matcher
		case HookBareOrcha:
			hasBare = true
		case HookStale:
			hasStale = true
		default: // HookMissing or HookCustom: dominant, short-circuit
			return s, nil
		}
	}
	if hasStale {
		return HookStale, nil
	}
	if hasBare {
		return HookBareOrcha, nil
	}
	return HookOK, nil
}

// FirstHookCommand returns the first configured hook command for matcher in
// settingsPath, or "" if the file, the matcher entry, or a command within it
// is absent. It exists to produce actionable error messages that name the
// offending command (e.g. a stale orcha path); it does not affect
// EnsureAskUserQuestionHook or InspectAskUserQuestionHook semantics.
func FirstHookCommand(settingsPath, matcher string) (string, error) {
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("projecthook: read %s: %w", settingsPath, err)
	}

	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", fmt.Errorf("projecthook: parse %s: %w", settingsPath, err)
	}

	entry := findEntry(root, matcher)
	if entry == nil {
		return "", nil
	}
	hooksList, _ := entry["hooks"].([]any)
	for _, h := range hooksList {
		if m, ok := h.(map[string]any); ok {
			if cmd, ok := m["command"].(string); ok && cmd != "" {
				return cmd, nil
			}
		}
	}
	return "", nil
}

// classifyHooksList classifies the hooks list of a single PreToolUse matcher
// entry. It is called once per managed matcher by InspectAskUserQuestionHook
// and needsHook/mergeHook. Non-map items (JSON null, etc.) are transparent and
// do not affect classification.
//
// Return value precedence (highest to lowest):
//
//	HookCustom   — a hook MAP item carries a non-orcha command; stop, preserve.
//	HookMissing  — no managed command found at all: empty list, only non-map
//	               items, or only hook map items with non-string / unrecognised
//	               commands (those short-circuit to HookCustom above, so this
//	               case is reached only for empty lists and non-map-only lists).
//	HookStale    — every command is managed; at least one is a stale absolute path.
//	HookBareOrcha — every command is managed; at least one is the legacy bare form.
//	HookOK       — every command equals the current-exe expected command.
func classifyHooksList(hooksList []any, expectedCmd string) HookStatus {
	foundManaged := false
	stale := false
	bare := false
	for _, h := range hooksList {
		hm, ok := h.(map[string]any)
		if !ok {
			// Non-map items (e.g. JSON null) are transparent: skip.
			continue
		}
		cmd, _ := hm["command"].(string)
		switch {
		case cmd == expectedCmd:
			foundManaged = true
		case cmd == bareOrchaCommand:
			foundManaged = true
			bare = true
		case isOrchaManagedCommand(cmd):
			foundManaged = true
			stale = true
		default:
			// Non-orcha-managed command (non-string, empty, or unrecognised):
			// this entry is custom — stop and signal the caller to preserve it.
			return HookCustom
		}
	}
	// Map items either set foundManaged or return HookCustom above. If we reach
	// here with foundManaged=false, the list was empty or contained only non-map
	// items; either way no runnable orcha command is present.
	if !foundManaged {
		return HookMissing
	}
	if stale {
		return HookStale
	}
	if bare {
		return HookBareOrcha
	}
	return HookOK
}

// needsHook returns true when any managed matcher entry needs to be written or
// rewritten: entry absent, has a stale/bare managed command, or is present but
// has no managed command at all and no custom commands to preserve.
func needsHook(root map[string]any, binaryPath string) bool {
	expectedCmd := absHookCommand(binaryPath)
	for _, m := range allMatchers {
		entry := findEntry(root, m)
		if entry == nil {
			return true
		}
		hooksList, _ := entry["hooks"].([]any)
		switch classifyHooksList(hooksList, expectedCmd) {
		case HookOK:
			// already correct, nothing to do
		case HookCustom:
			// custom entry: preserve, do not rewrite
		default:
			// HookMissing, HookBareOrcha, HookStale: needs repair
			return true
		}
	}
	return false
}

// mergeHook adds missing managed matcher entries and rewrites every orcha-managed
// command (bare or any stale absolute path) to the current absolute-path command.
// Multiple managed commands within a single entry are all rewritten. Existing
// entries with non-orcha commands are left untouched.
func mergeHook(root map[string]any, binaryPath string) {
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
		root["hooks"] = hooks
	}
	preToolUse, _ := hooks["PreToolUse"].([]any)

	cmd := absHookCommand(binaryPath)
	for _, matcher := range allMatchers {
		entry := findEntry(root, matcher)
		if entry == nil {
			preToolUse = append(preToolUse, hookEntryFor(matcher, cmd))
			continue
		}
		hooksList, _ := entry["hooks"].([]any)
		switch classifyHooksList(hooksList, cmd) {
		case HookOK:
			// already correct, nothing to do
		case HookCustom:
			// custom entry: preserve untouched
		default: // HookMissing, HookBareOrcha, HookStale: repair
			rewriteAllOrchaManagedCommands(entry, cmd)
			// After rewriting stale/bare commands, the expected command is now
			// present. For HookMissing (empty or null-only hooks) no rewrite
			// happened, so inject the expected command.
			if !entryHasExpectedCommand(entry, cmd) {
				hooksList2, _ := entry["hooks"].([]any)
				entry["hooks"] = append(hooksList2, map[string]any{
					"type":    hookType,
					"command": cmd,
				})
			}
		}
	}
	hooks["PreToolUse"] = preToolUse
}

func findEntry(root map[string]any, matcher string) map[string]any {
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		return nil
	}
	preToolUse, _ := hooks["PreToolUse"].([]any)
	for _, item := range preToolUse {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if m["matcher"] == matcher {
			return m
		}
	}
	return nil
}

// isOrchaManagedCommand reports whether cmd is an orcha-managed hook command:
// exactly "<token> hook pretooluse" where filepath.Base(<token>) == "orcha".
func isOrchaManagedCommand(cmd string) bool {
	parts := strings.Fields(cmd)
	return len(parts) == 3 && parts[1] == "hook" && parts[2] == "pretooluse" && filepath.Base(parts[0]) == "orcha"
}

// entryHasExpectedCommand reports whether entry contains a hook command equal to expectedCmd.
func entryHasExpectedCommand(entry map[string]any, expectedCmd string) bool {
	return entryHasCommand(entry, expectedCmd)
}

func entryHasCommand(entry map[string]any, command string) bool {
	hooksList, _ := entry["hooks"].([]any)
	for _, h := range hooksList {
		if m, ok := h.(map[string]any); ok {
			if cmd, ok := m["command"].(string); ok && cmd == command {
				return true
			}
		}
	}
	return false
}

// rewriteAllOrchaManagedCommands rewrites every orcha-managed hook command in
// entry whose value differs from newCmd. Non-managed (custom) commands are
// left untouched.
func rewriteAllOrchaManagedCommands(entry map[string]any, newCmd string) {
	hooksList, _ := entry["hooks"].([]any)
	for _, h := range hooksList {
		m, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if cmd, ok := m["command"].(string); ok && isOrchaManagedCommand(cmd) && cmd != newCmd {
			m["command"] = newCmd
		}
	}
}

func hookEntryFor(matcher, cmd string) map[string]any {
	return map[string]any{
		"matcher": matcher,
		"hooks": []any{
			map[string]any{
				"type":    hookType,
				"command": cmd,
			},
		},
	}
}
