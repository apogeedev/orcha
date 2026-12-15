package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"
	_ "modernc.org/sqlite"
	"orcha/internal/roles"
)

func settingsPath(dir string) string {
	return filepath.Join(dir, ".claude", "settings.json")
}

func writeSettings(t *testing.T, dir string, v any) {
	t.Helper()
	path := settingsPath(dir)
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

func initBDDWorkspace(t *testing.T, dir string) {
	t.Helper()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: dir, Prefix: "tst"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func hookEntry(matcher, command string) any {
	return map[string]any{
		"matcher": matcher,
		"hooks": []any{
			map[string]any{"type": "command", "command": command},
		},
	}
}

// absoluteHookSettings returns a settings fixture whose PreToolUse entries all
// use the given absolute binary path as the hook command.
func absoluteHookSettings(binaryPath string) any {
	cmd := binaryPath + " hook pretooluse"
	return map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				hookEntry("AskUserQuestion", cmd),
				hookEntry("ExitPlanMode", cmd),
				hookEntry("Write", cmd),
			},
		},
	}
}

// bareOrchaHookSettings returns a settings fixture whose PreToolUse entries use
// the legacy bare "orcha hook pretooluse" command.
func bareOrchaHookSettings() any {
	cmd := "orcha hook pretooluse"
	return map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				hookEntry("AskUserQuestion", cmd),
				hookEntry("ExitPlanMode", cmd),
				hookEntry("Write", cmd),
			},
		},
	}
}

func customHookSettings() any {
	return map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				hookEntry("AskUserQuestion", "my-custom-tool"),
			},
		},
	}
}

// staleHookSettings returns a settings fixture whose PreToolUse entries use a
// stale absolute orcha path that differs from the running binary.
func staleHookSettings() any {
	cmd := "/usr/local/bin/orcha hook pretooluse"
	return map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				hookEntry("AskUserQuestion", cmd),
				hookEntry("ExitPlanMode", cmd),
				hookEntry("Write", cmd),
			},
		},
	}
}

// TestCheckPreToolUseHookMissing: no settings.json → WARN missing.
func TestCheckPreToolUseHookMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	result := checkPreToolUseHook(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "missing") {
		t.Errorf("message = %q, want 'missing'", result.Message)
	}
	if !strings.Contains(result.Message, "--fix") {
		t.Errorf("message = %q, want '--fix' hint", result.Message)
	}
}

// TestCheckPreToolUseHookOK: absolute-path hook matching running binary → OK.
func TestCheckPreToolUseHookOK(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeSettings(t, dir, absoluteHookSettings(exe))

	result := checkPreToolUseHook(dir)

	if result.Level != levelOK {
		t.Errorf("level = %v, want OK; message: %s", result.Level, result.Message)
	}
}

// TestCheckPreToolUseHookBareOrcha: bare "orcha hook pretooluse" → WARN with migration hint.
func TestCheckPreToolUseHookBareOrcha(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeSettings(t, dir, bareOrchaHookSettings())

	result := checkPreToolUseHook(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "absolute path") {
		t.Errorf("message = %q, want 'absolute path' migration hint", result.Message)
	}
}

// TestCheckPreToolUseHookStale: stale absolute orcha path → WARN with stale message and --fix hint.
func TestCheckPreToolUseHookStale(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeSettings(t, dir, staleHookSettings())

	result := checkPreToolUseHook(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "stale") {
		t.Errorf("message = %q, want 'stale'", result.Message)
	}
	if !strings.Contains(result.Message, "--fix") {
		t.Errorf("message = %q, want '--fix' hint", result.Message)
	}
	if strings.Contains(result.Message, "non-orcha") {
		t.Errorf("message = %q, must not say 'non-orcha' (reserved for custom hooks)", result.Message)
	}
}

// TestCheckPreToolUseHookCustom: non-orcha command → WARN custom.
func TestCheckPreToolUseHookCustom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeSettings(t, dir, customHookSettings())

	result := checkPreToolUseHook(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "non-orcha") {
		t.Errorf("message = %q, want 'non-orcha'", result.Message)
	}
}

// TestRunDoctorFixInstallsMissingHook: --fix on missing hook installs it and
// re-run reports OK.
func TestRunDoctorFixInstallsMissingHook(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	initBDDWorkspace(t, dir)
	makeSetupProject(t, dir, "testproject")

	var out bytes.Buffer
	if err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "WARN") {
		t.Errorf("output = %q, want initial WARN", output)
	}
	if !strings.Contains(output, "fixed") {
		t.Errorf("output = %q, want '→ fixed'", output)
	}

	// Second run: should now be OK.
	var out2 bytes.Buffer
	if err := runDoctor(nil, &out2, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor second run: %v", err)
	}
	if !strings.Contains(out2.String(), "OK  ") {
		t.Errorf("second run output = %q, want OK", out2.String())
	}
}

// TestRunDoctorFixMigratesBareOrcha: --fix on bare-orcha entries rewrites to
// absolute path; second run reports OK.
func TestRunDoctorFixMigratesBareOrcha(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	initBDDWorkspace(t, dir)
	makeSetupProject(t, dir, "testproject")
	writeSettings(t, dir, bareOrchaHookSettings())

	var out bytes.Buffer
	if err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "WARN") {
		t.Errorf("output = %q, want initial WARN", output)
	}
	if !strings.Contains(output, "fixed") {
		t.Errorf("output = %q, want '→ fixed'", output)
	}

	// Second run: should now be OK.
	var out2 bytes.Buffer
	if err := runDoctor(nil, &out2, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor second run: %v", err)
	}
	if !strings.Contains(out2.String(), "OK  ") {
		t.Errorf("second run output = %q, want OK", out2.String())
	}
}

// TestRunDoctorFixRepairsStaleHook: --fix on stale absolute-path entries rewrites
// to the running binary; second run reports OK.
func TestRunDoctorFixRepairsStaleHook(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	initBDDWorkspace(t, dir)
	makeSetupProject(t, dir, "testproject")
	writeSettings(t, dir, staleHookSettings())

	var out bytes.Buffer
	if err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "WARN") {
		t.Errorf("output = %q, want initial WARN", output)
	}
	if !strings.Contains(output, "fixed") {
		t.Errorf("output = %q, want '→ fixed'", output)
	}

	// Second run: should now be OK.
	var out2 bytes.Buffer
	if err := runDoctor(nil, &out2, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor second run: %v", err)
	}
	if !strings.Contains(out2.String(), "OK  ") {
		t.Errorf("second run output = %q, want OK", out2.String())
	}
}

// TestRunDoctorFixIdempotent: running --fix twice does not error.
func TestRunDoctorFixIdempotent(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	initBDDWorkspace(t, dir)
	makeSetupProject(t, dir, "testproject")

	for i := range 2 {
		var out bytes.Buffer
		if err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("run %d: runDoctor --fix: %v", i+1, err)
		}
	}
}

// TestRunDoctorFixLeavesCustomHookAlone: --fix with a custom AskUserQuestion
// hook preserves the custom command while still adding the ExitPlanMode entry.
func TestRunDoctorFixLeavesCustomHookAlone(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	initBDDWorkspace(t, dir)
	makeSetupProject(t, dir, "testproject")
	writeSettings(t, dir, customHookSettings())

	var out bytes.Buffer
	if err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: %v", err)
	}

	// The custom AskUserQuestion command must be preserved.
	raw, err := os.ReadFile(settingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "my-custom-tool") {
		t.Errorf("settings.json: custom AskUserQuestion command was overwritten; file:\n%s", raw)
	}
	// ExitPlanMode and Write entries must have been added.
	if !strings.Contains(string(raw), "ExitPlanMode") {
		t.Errorf("settings.json: ExitPlanMode entry was not added; file:\n%s", raw)
	}
	if !strings.Contains(string(raw), `"Write"`) {
		t.Errorf("settings.json: Write entry was not added; file:\n%s", raw)
	}

	// Output should still report WARN (AskUserQuestion is still custom).
	output := out.String()
	if !strings.Contains(output, "WARN") {
		t.Errorf("output = %q, want WARN", output)
	}
}

// TestRunDoctorHelpListsChecks: -h output includes the check name.
func TestRunDoctorHelpListsChecks(t *testing.T) {
	t.Parallel()
	var errBuf bytes.Buffer
	err := runDoctor([]string{"-h"}, &bytes.Buffer{}, &errBuf)
	// flag.ContinueOnError returns ErrHelp on -h.
	if err == nil {
		t.Fatal("expected error (ErrHelp), got nil")
	}
	help := errBuf.String()
	for _, c := range doctorChecks {
		if !strings.Contains(help, c.Name) {
			t.Errorf("help output = %q, want check name %q", help, c.Name)
		}
	}
	if !strings.Contains(help, "--fix") && !strings.Contains(help, "-fix") {
		t.Errorf("help output = %q, want --fix flag mentioned", help)
	}
}

// TestRunDoctorFixSuccessExitsZero: a FAIL check whose Fix succeeds must exit
// zero — the pre-fix levelFail must not poison the exit code after remediation.
func TestRunDoctorFixSuccessExitsZero(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	fixed := false
	saved := doctorChecks
	t.Cleanup(func() { doctorChecks = saved })
	doctorChecks = []Check{
		{
			Name: "fail-until-fixed check",
			Run: func(string) Result {
				if fixed {
					return Result{Level: levelOK, Message: "ok"}
				}
				return Result{Level: levelFail, Message: "not configured"}
			},
			Fix: func(string) error {
				fixed = true
				return nil
			},
		},
	}

	var out bytes.Buffer
	if err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: expected nil error after successful fix, got %v; output=%q", err, out.String())
	}
	if !strings.Contains(out.String(), "fixed") {
		t.Errorf("output = %q, want '→ fixed'", out.String())
	}
}

// TestRunDoctorFixFailureExitsNonZero: if a fix attempt errors, the command
// must return a non-nil error (exit 1), not silently succeed.
func TestRunDoctorFixFailureExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	// Inject a check whose Fix always fails.
	saved := doctorChecks
	t.Cleanup(func() { doctorChecks = saved })
	doctorChecks = []Check{
		{
			Name: "always-warn check",
			Run:  func(string) Result { return Result{Level: levelWarn, Message: "broken"} },
			Fix:  func(string) error { return fmt.Errorf("permission denied") },
		},
	}

	var out bytes.Buffer
	err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{})
	if err == nil {
		t.Fatalf("runDoctor --fix: expected non-nil error when fix fails, got nil; output=%q", out.String())
	}
	if !strings.Contains(out.String(), "fix failed") {
		t.Errorf("output = %q, want 'fix failed' in output", out.String())
	}
}

// --- Role wisp check tests ---

// writeRolesMD writes a minimal two-role ROLES.md to dir and returns the two
// role titles and descriptions for use in lister construction.
func writeRolesMD(t *testing.T, dir string) (dirTitle, dirDesc, progTitle, progDesc string) {
	t.Helper()
	dirTitle = "[role] Director — orcha — human interface"
	dirDesc = "The director manages things."
	progTitle = "[role] Programmer — orcha — Go implementation"
	progDesc = "The programmer writes Go."
	content := "# Orcha Roles\n\n## Roles\n\n" +
		"### Director — `" + dirTitle + "`\n\n" +
		dirDesc + "\n\n---\n\n" +
		"### Programmer — `" + progTitle + "`\n\n" +
		progDesc + "\n\n---\n"
	if err := os.WriteFile(filepath.Join(dir, "ROLES.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return
}

func injectLister(t *testing.T, liveRoles []roles.Role) {
	t.Helper()
	saved := roleWispDiscoverOpts
	roleWispDiscoverOpts = []roles.Option{roles.WithStaticRoles(liveRoles)}
	t.Cleanup(func() { roleWispDiscoverOpts = saved })
}

// TestCheckRoleWispsAllMatch: all roles match after normalization → OK.
func TestCheckRoleWispsAllMatch(t *testing.T) {
	dir := t.TempDir()
	dirTitle, dirDesc, progTitle, progDesc := writeRolesMD(t, dir)

	injectLister(t, []roles.Role{
		{Tag: "director", BdID: "wisp-d", Title: dirTitle, Description: dirDesc},
		{Tag: "programmer", BdID: "wisp-p", Title: progTitle, Description: progDesc},
	})

	result := checkRoleWisps(dir)

	if result.Level != levelOK {
		t.Errorf("level = %v, want OK; message: %s", result.Level, result.Message)
	}
	if !strings.Contains(result.Message, "2 roles in sync") {
		t.Errorf("message = %q, want '2 roles in sync'", result.Message)
	}
}

// TestCheckRoleWispsDescriptionDrift: wisp with stale description → WARN naming tag.
func TestCheckRoleWispsDescriptionDrift(t *testing.T) {
	dir := t.TempDir()
	dirTitle, _, progTitle, progDesc := writeRolesMD(t, dir)

	injectLister(t, []roles.Role{
		{Tag: "director", BdID: "wisp-d", Title: dirTitle, Description: "old stale description"},
		{Tag: "programmer", BdID: "wisp-p", Title: progTitle, Description: progDesc},
	})

	result := checkRoleWisps(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "diverged") {
		t.Errorf("message = %q, want 'diverged'", result.Message)
	}
	if !strings.Contains(result.Message, "director") {
		t.Errorf("message = %q, want tag 'director' named", result.Message)
	}
}

// TestCheckRoleWispsTitleDrift: wisp with stale title → WARN naming tag.
func TestCheckRoleWispsTitleDrift(t *testing.T) {
	dir := t.TempDir()
	_, dirDesc, progTitle, progDesc := writeRolesMD(t, dir)

	injectLister(t, []roles.Role{
		{Tag: "director", BdID: "wisp-d", Title: "[role] Director — orcha — old title", Description: dirDesc},
		{Tag: "programmer", BdID: "wisp-p", Title: progTitle, Description: progDesc},
	})

	result := checkRoleWisps(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "director") {
		t.Errorf("message = %q, want tag 'director' named", result.Message)
	}
}

// TestCheckRoleWispsMissingAndExtra: a missing role and an extra wisp are classified correctly.
func TestCheckRoleWispsMissingAndExtra(t *testing.T) {
	dir := t.TempDir()
	dirTitle, dirDesc, _, _ := writeRolesMD(t, dir) // defines director + programmer

	injectLister(t, []roles.Role{
		// director is present and correct — but programmer is absent
		{Tag: "director", BdID: "wisp-d", Title: dirTitle, Description: dirDesc},
		// extra wisp not in ROLES.md
		{Tag: "qa", BdID: "wisp-q", Title: "[role] QA — orcha — verification", Description: "QA does tests."},
	})

	result := checkRoleWisps(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "missing") {
		t.Errorf("message = %q, want 'missing'", result.Message)
	}
	if !strings.Contains(result.Message, "programmer") {
		t.Errorf("message = %q, want missing tag 'programmer'", result.Message)
	}
	if !strings.Contains(result.Message, "extra") {
		t.Errorf("message = %q, want 'extra'", result.Message)
	}
	if !strings.Contains(result.Message, "qa") {
		t.Errorf("message = %q, want extra tag 'qa'", result.Message)
	}
}

// TestCheckRoleWispsWrapOnly: wisp description differs only by line-wrapping → OK.
func TestCheckRoleWispsWrapOnly(t *testing.T) {
	dir := t.TempDir()
	dirTitle, _, progTitle, progDesc := writeRolesMD(t, dir)
	// ROLES.md director description is "The director manages things."
	// Wisp stores it with a mid-word newline (as if bd reflowed it).
	wrappedDesc := "The director\nmanages things."

	injectLister(t, []roles.Role{
		{Tag: "director", BdID: "wisp-d", Title: dirTitle, Description: wrappedDesc},
		{Tag: "programmer", BdID: "wisp-p", Title: progTitle, Description: progDesc},
	})

	result := checkRoleWisps(dir)

	if result.Level != levelOK {
		t.Errorf("level = %v (msg: %s), want OK (normalization should ignore line-wrapping)", result.Level, result.Message)
	}
}

// TestCheckRoleWispsNoRolesFile: absent ROLES.md → WARN with clear message, no crash.
func TestCheckRoleWispsNoRolesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // no ROLES.md written

	result := checkRoleWisps(dir)

	if result.Level != levelWarn {
		t.Errorf("level = %v, want WARN", result.Level)
	}
	if !strings.Contains(result.Message, "ROLES.md not found") {
		t.Errorf("message = %q, want 'ROLES.md not found'", result.Message)
	}
}

func TestFixRoleWispsUpdatesProtectedRune(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	title, body, _, _ := writeRolesMD(t, dir)
	makeSetupProject(t, dir, "testproject")
	initBDDWorkspace(t, dir)

	store, err := openRoleStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	staleTitle := "[role] Director — stale"
	staleBody := "stale role instructions"
	protected := true
	if _, err := store.PutRune(context.Background(), bdd.PutRune{
		Key:  "role/director",
		Kind: "role",
		Mutation: bdd.RuneMutation{
			Title:     &staleTitle,
			Body:      &staleBody,
			Protected: &protected,
		},
	}); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runDoctor([]string{"--fix"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runDoctor --fix: %v; output=%s", err, out.String())
	}
	result := checkRoleWisps(dir)
	if result.Level != levelOK {
		t.Fatalf("checkRoleWisps after fix = %+v, want OK", result)
	}

	store, err = openRoleStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rune, err := store.GetRune(context.Background(), "role/director")
	if err != nil {
		t.Fatal(err)
	}
	if rune.Title != title || rune.Body != body {
		t.Fatalf("protected rune = (%q, %q), want (%q, %q)", rune.Title, rune.Body, title, body)
	}
}

func TestConventionsRuneMissingAndStubCanBeRepaired(t *testing.T) {
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")
	initBDDWorkspace(t, dir)

	result := checkConventionsRune(dir)
	if result.Level != levelWarn || !strings.Contains(result.Message, "missing conventions/main") {
		t.Fatalf("missing result = %+v, want actionable warning", result)
	}
	if err := fixConventionsRune(dir); err != nil {
		t.Fatalf("fix missing conventions: %v", err)
	}
	if result = checkConventionsRune(dir); result.Level != levelOK {
		t.Fatalf("missing repair result = %+v, want OK", result)
	}

	store, err := openRoleStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	title := "stub"
	body := "Working agreements for the testproject orcha team.\n\n" + conventionsStubMarker + ". Update this rune as the team agrees on its workflow.\n\nSee orcha-k10 for the default orcha team conventions template."
	if _, err := store.PutRune(context.Background(), bdd.PutRune{
		Key:      conventionsRuneKey,
		Kind:     "conventions",
		Mutation: bdd.RuneMutation{Title: &title, Body: &body},
	}); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	result = checkConventionsRune(dir)
	if result.Level != levelWarn || !strings.Contains(result.Message, "TODO stub") {
		t.Fatalf("stub result = %+v, want actionable warning", result)
	}
	if err := fixConventionsRune(dir); err != nil {
		t.Fatalf("fix stub conventions: %v", err)
	}
	if result = checkConventionsRune(dir); result.Level != levelOK {
		t.Fatalf("stub repair result = %+v, want OK", result)
	}
}

func TestConventionsRuneWithCustomizedLegacyMarkerIsPreserved(t *testing.T) {
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")
	initBDDWorkspace(t, dir)

	store, err := openRoleStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	title := "custom conventions"
	body := "Working agreements for the testproject orcha team.\n\n" + conventionsStubMarker + ".\n\nCustom rule: always leave a handoff note."
	if _, err := store.PutRune(context.Background(), bdd.PutRune{
		Key:      conventionsRuneKey,
		Kind:     "conventions",
		Mutation: bdd.RuneMutation{Title: &title, Body: &body},
	}); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	if result := checkConventionsRune(dir); result.Level != levelOK {
		t.Fatalf("customized result = %+v, want OK", result)
	}
	if err := fixConventionsRune(dir); err != nil {
		t.Fatalf("fix customized conventions: %v", err)
	}

	store, err = openRoleStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rune, err := store.GetRune(context.Background(), conventionsRuneKey)
	if err != nil {
		t.Fatal(err)
	}
	if rune.Title != title || rune.Body != body {
		t.Fatalf("customized rune = (%q, %q), want (%q, %q)", rune.Title, rune.Body, title, body)
	}
}

func TestCheckBDDSchema(t *testing.T) {
	dir := t.TempDir()
	initBDDWorkspace(t, dir)
	if result := checkBDDSchema(dir); result.Level != levelOK {
		t.Fatalf("result = %+v, want OK", result)
	}
}

func TestCheckBDDSchemaMissingWorkspace(t *testing.T) {
	result := checkBDDSchema(t.TempDir())
	if result.Level != levelFail || !strings.Contains(result.Message, "could not open") {
		t.Fatalf("result = %+v, want actionable failure", result)
	}
}

func TestCheckBDDSchemaOutdated(t *testing.T) {
	dir := t.TempDir()
	initBDDWorkspace(t, dir)
	path := filepath.Join(dir, ".bdd", "bdd.sqlite")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec("PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	result := checkBDDSchema(dir)
	if result.Level != levelFail || !strings.Contains(result.Message, "bdd status --upgrade") {
		t.Fatalf("result = %+v, want upgrade guidance", result)
	}
}

// TestDoctorChecksExtensible: adding a second check takes ~10 lines.
// This test verifies the framework accepts additional checks by temporarily
// appending one and confirming it runs.
func TestDoctorChecksExtensible(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	called := false
	extra := Check{
		Name: "example extra check",
		Run: func(projectDir string) Result {
			called = true
			return Result{Level: levelOK, Message: "ok"}
		},
		Fix: nil,
	}

	saved := doctorChecks
	t.Cleanup(func() { doctorChecks = saved })
	doctorChecks = append(doctorChecks, extra)

	var out bytes.Buffer
	_ = runDoctor(nil, &out, &bytes.Buffer{})

	if !called {
		t.Error("extra check was not called")
	}
	if !strings.Contains(out.String(), "example extra check") {
		t.Errorf("output = %q, want extra check name", out.String())
	}
}
