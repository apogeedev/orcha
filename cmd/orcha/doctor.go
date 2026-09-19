package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"orcha/internal/projecthook"
)

type checkLevel int

const (
	levelOK   checkLevel = iota
	levelWarn            // non-zero output, exit 0
	levelFail            // exit 1
)

func (l checkLevel) String() string {
	switch l {
	case levelOK:
		return "OK  "
	case levelWarn:
		return "WARN"
	case levelFail:
		return "FAIL"
	default:
		return "????"
	}
}

// Result is the outcome of a single diagnostic check.
type Result struct {
	Level   checkLevel
	Message string
}

// Check is a single diagnostic check. Fix is nil when the issue is not
// auto-remediable (e.g. a custom user configuration).
type Check struct {
	Name string
	Run  func(projectDir string) Result
	Fix  func(projectDir string) error
}

var doctorChecks = []Check{
	{
		Name: "PreToolUse hooks (AskUserQuestion, ExitPlanMode, Write)",
		Run:  checkPreToolUseHook,
		Fix:  fixPreToolUseHook,
	},
	{
		Name: "Role runes match ROLES.md",
		Run:  checkRoleWisps,
		Fix:  fixRoleWisps,
	},
	{
		Name: "Shared team conventions",
		Run:  checkConventionsRune,
		Fix:  fixConventionsRune,
	},
	{
		Name: "bdd workspace schema",
		Run:  checkBDDSchema,
	},
	{
		Name: "bdd minimum version",
		Run:  checkBDDVersion,
	},
	{
		Name: "OpenCode worker environments",
		Run:  checkOpenCode,
	},
}

func checkPreToolUseHook(projectDir string) Result {
	settingsPath := filepath.Join(projectDir, ".claude", "settings.json")
	exe, err := os.Executable()
	if err != nil {
		return Result{Level: levelFail, Message: "could not determine running binary path: " + err.Error()}
	}
	status, err := projecthook.InspectAskUserQuestionHook(settingsPath, exe)
	if err != nil {
		return Result{Level: levelFail, Message: "could not read settings: " + err.Error()}
	}
	switch status {
	case projecthook.HookOK:
		return Result{Level: levelOK, Message: "configured correctly"}
	case projecthook.HookMissing:
		return Result{Level: levelWarn, Message: "one or more entries missing; run 'orcha doctor --fix' to install"}
	case projecthook.HookBareOrcha:
		return Result{Level: levelWarn, Message: "hook command uses bare orcha; run orcha doctor --fix to rewrite to absolute path"}
	case projecthook.HookStale:
		return Result{Level: levelWarn, Message: fmt.Sprintf("hook points to a stale orcha path; run orcha doctor --fix to repoint to %s", exe)}
	default: // HookCustom
		return Result{Level: levelWarn, Message: "an entry points to a non-orcha command; not overwriting custom configuration"}
	}
}

func fixPreToolUseHook(projectDir string) error {
	settingsPath := filepath.Join(projectDir, ".claude", "settings.json")
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("could not determine running binary path: %w", err)
	}
	return projecthook.EnsureAskUserQuestionHook(settingsPath, exe)
}

func runDoctor(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: orcha doctor [--fix]\n\nChecks:\n")
		for _, c := range doctorChecks {
			_, _ = fmt.Fprintf(stderr, "  %s\n", c.Name)
		}
		_, _ = fmt.Fprintf(stderr, "\nFlags:\n")
		flags.PrintDefaults()
	}
	fix := flags.Bool("fix", false, "attempt to fix remediable issues")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("doctor: unexpected arguments: %s", flags.Args())
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("doctor: get working directory: %w", err)
	}

	anyFail := false
	for _, check := range doctorChecks {
		if runCheckAndFix(check, projectDir, *fix, stdout) == levelFail {
			anyFail = true
		}
	}

	if anyFail {
		return fmt.Errorf("doctor: one or more checks failed")
	}
	return nil
}

// runCheckAndFix runs check.Run, optionally applies check.Fix, and returns the
// final checkLevel that determines whether the overall doctor command fails.
// When fix is true and the check is not OK and Fix is available:
//   - Fix error → prints "fix failed", returns levelFail.
//   - Fix success → re-runs Run, prints "→ fixed" or "→ no change", returns
//     the post-fix level. A successful fix that brings the check to levelOK
//     returns levelOK, never the original pre-fix levelFail.
func runCheckAndFix(check Check, projectDir string, fix bool, stdout io.Writer) checkLevel {
	result := check.Run(projectDir)
	_, _ = fmt.Fprintf(stdout, "[%s] %s: %s\n", result.Level, check.Name, result.Message)

	if !fix || result.Level == levelOK || check.Fix == nil {
		return result.Level
	}

	if fixErr := check.Fix(projectDir); fixErr != nil {
		_, _ = fmt.Fprintf(stdout, "       fix failed: %v\n", fixErr)
		return levelFail
	}

	result = check.Run(projectDir)
	if result.Level == levelOK {
		_, _ = fmt.Fprintf(stdout, "       → fixed\n")
	} else {
		_, _ = fmt.Fprintf(stdout, "       → no change (%s)\n", result.Message)
	}
	return result.Level
}
