package tuipending

import (
	"os"
	"testing"

	"orcha/internal/agentruntime"
)

// claudeRateLimitScrollback is the text Claude prints above its usage-limit
// menu. Left in scrollback it must never classify a pane on its own.
const claudeRateLimitScrollback = "⏺ Working on the change.\n" +
	"  ⎿  You've hit your limit · resets 3pm (America/New_York)\n" +
	"     /rate-limit-options\n" +
	"\n"

// ClaudeQuotaMenuPane is Claude's /rate-limit-options menu as the bottom of a
// pane shows it.
const claudeQuotaMenuPane = claudeRateLimitScrollback +
	" What do you want to do?\n" +
	"\n" +
	" ❯ 1. Stop and wait for limit to reset\n" +
	"   2. Wait here, then continue automatically at 3pm\n" +
	"   3. Add funds to continue with usage credits\n" +
	"   4. Upgrade your plan\n" +
	"\n" +
	" Enter to confirm · Esc to cancel\n"

func TestClassifyQuotaMenu(t *testing.T) {
	t.Parallel()
	if got := Classify(claudeQuotaMenuPane); got != PaneClassQuota {
		t.Fatalf("Classify() = %q, want %q", got, PaneClassQuota)
	}
	if got := DetectClaude(claudeQuotaMenuPane); got != nil {
		t.Fatalf("DetectClaude() = %+v, want nil", got)
	}
	if !DetectClaudeQuotaMenu(claudeQuotaMenuPane) {
		t.Fatal("DetectClaudeQuotaMenu() = false, want true")
	}
	if AwaitingInput(agentruntime.Claude, claudeQuotaMenuPane) {
		t.Fatal("AwaitingInput(claude) = true for the quota menu, want false")
	}
}

func TestPermissionPromptWithRateLimitScrollback(t *testing.T) {
	t.Parallel()
	pane := claudeRateLimitScrollback +
		"Do you want to proceed?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n"
	if got := Classify(pane); got != PaneClassPermission {
		t.Fatalf("Classify() = %q, want %q", got, PaneClassPermission)
	}
	if DetectClaude(pane) == nil {
		t.Fatal("DetectClaude() = nil, want a permission prompt")
	}
	if DetectClaudeQuotaMenu(pane) {
		t.Fatal("DetectClaudeQuotaMenu() = true for a permission prompt")
	}
	if !AwaitingInput(agentruntime.Claude, pane) {
		t.Fatal("AwaitingInput(claude) = false, want true")
	}
}

func TestAskUserQuestionWithRateLimitScrollback(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("testdata/askuserquestion_v2.1.220_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	pane := claudeRateLimitScrollback + string(b)
	if got := Classify(pane); got != PaneClassAskUserQuestion {
		t.Fatalf("Classify() = %q, want %q", got, PaneClassAskUserQuestion)
	}
	if DetectClaudeQuotaMenu(pane) {
		t.Fatal("DetectClaudeQuotaMenu() = true for an AskUserQuestion form")
	}
}

// Rate-limit text alone, with an idle composer, is not the quota menu.
func TestRateLimitScrollbackAloneIsNotQuota(t *testing.T) {
	t.Parallel()
	pane := claudeRateLimitScrollback + "❯ \n"
	if got := Classify(pane); got != PaneClassNone {
		t.Fatalf("Classify() = %q, want none", got)
	}
}

// One matching label is not enough.
func TestSingleQuotaLabelIsPermission(t *testing.T) {
	t.Parallel()
	pane := "Switch plan?\n" +
		"❯ 1. Upgrade your plan\n" +
		"  2. No thanks\n"
	if got := Classify(pane); got == PaneClassQuota {
		t.Fatal("Classify() = quota with a single matching label")
	}
}
