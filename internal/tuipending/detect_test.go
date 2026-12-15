package tuipending

import (
	_ "embed"
	"errors"
	"slices"
	"strings"
	"testing"
)

// opencodePermPane is a minimal opencode TUI pane with a permission dialog.
// The cursor (❯) is on "Once" (the default/first option).
const opencodePermPane = "  bash: echo hello\n❯ Once\n  Always\n  Reject\n  tab agents  ctrl+p commands"

//go:embed testdata/codex_approval_pane.txt
var codexApprovalPane string

//go:embed testdata/codex_plan_dialog_pane.txt
var codexPlanDialogPane string

//go:embed testdata/askuserquestion_v2.1.220_pane.txt
var askUserQuestionV2120Pane string

//go:embed testdata/exitplanmode_v2.1.220_pane.txt
var exitPlanModeV2120Pane string

//go:embed testdata/claude_v2.1.234_working_pane.txt
var claudeV2234WorkingPane string

//go:embed testdata/claude_v2.1.234_idle_pane.txt
var claudeV2234IdlePane string

//go:embed testdata/opencode_v1.18.23_once_pane.txt
var opencodeV11823OncePane string

//go:embed testdata/opencode_v1.18.23_always_pane.txt
var opencodeV11823AlwaysPane string

//go:embed testdata/opencode_v1.18.23_reject_pane.txt
var opencodeV11823RejectPane string

//go:embed testdata/opencode_legacy_indented_footer_pane.txt
var opencodeLegacyIndentedFooterPane string

//go:embed testdata/opencode_stale_pane.txt
var opencodeStalePane string

//go:embed testdata/opencode_disappeared_mid_navigation_pane.txt
var opencodeDisappearedPane string

//go:embed testdata/claude_v2.1.251_select_usage_credits_pane.txt
var claudeV2251SelectUsageCreditsPane string

func TestDetectClaude_TwoOption(t *testing.T) {
	t.Parallel()
	pane := "Some preceding output\n" +
		"\n" +
		"Do you want to proceed?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n" +
		"\n" +
		"  ⏵⏵ bypass permissions on"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if got.Question != "Do you want to proceed?" {
		t.Errorf("Question = %q, want %q", got.Question, "Do you want to proceed?")
	}
	if len(got.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2", len(got.Options))
	}
	if got.Options[0].Key != "1" || got.Options[0].Label != "Yes" {
		t.Errorf("Options[0] = {%q, %q}, want {1, Yes}", got.Options[0].Key, got.Options[0].Label)
	}
	if got.Options[1].Key != "2" || got.Options[1].Label != "No" {
		t.Errorf("Options[1] = {%q, %q}, want {2, No}", got.Options[1].Key, got.Options[1].Label)
	}
}

func TestDetectClaude_ThreeOption(t *testing.T) {
	t.Parallel()
	pane := "Do you want to proceed?\n" +
		"❯ 1. Yes\n" +
		"  2. Yes, and don't ask again\n" +
		"  3. No\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if len(got.Options) != 3 {
		t.Fatalf("len(Options) = %d, want 3; options=%v", len(got.Options), got.Options)
	}
	if got.Options[1].Key != "2" || got.Options[1].Label != "Yes, and don't ask again" {
		t.Errorf("Options[1] = %+v, want {2, Yes, and don't ask again}", got.Options[1])
	}
	if got.Options[2].Key != "3" || got.Options[2].Label != "No" {
		t.Errorf("Options[2] = %+v, want {3, No}", got.Options[2])
	}
}

func TestDetectClaude_NoPromptReturnsNil(t *testing.T) {
	t.Parallel()
	panes := []string{
		"",
		"Just some regular output\nAnother line\n",
		"❯ cursor prompt but no numbered options",
		"Working on task...\n✓ Done",
	}
	for _, pane := range panes {
		if got := DetectClaude(pane); got != nil {
			t.Errorf("DetectClaude(%q) = %+v, want nil", pane, got)
		}
	}
}

func TestDetectClaude_ExitPlanModeSkipped(t *testing.T) {
	t.Parallel()
	// ExitPlanMode dialog contains "auto-accept edits" — must return nil.
	pane := "Would you like to exit plan mode?\n" +
		"❯ 1. Yes, and auto-accept edits\n" +
		"  2. Yes, and manually approve edits\n" +
		"  3. No, keep planning\n"

	if got := DetectClaude(pane); got != nil {
		t.Errorf("DetectClaude() = %+v on ExitPlanMode pane, want nil", got)
	}
}

// TestDetectClaude_PlanApprovalVariants verifies that all known plan-approval
// option-label variants cause DetectClaude to return nil. Each sub-test also
// checks a pane where only the question text is present (primary marker), and
// a pane where only the option label is present (partial-capture guard).
func TestDetectClaude_PlanApprovalVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		pane string
	}{
		{
			name: "primary_question_text",
			pane: "Claude has written up a plan and is ready to execute. Would you like to proceed?\n" +
				"❯ 1. Yes, and bypass permissions\n" +
				"  2. Yes, manually approve edits\n" +
				"  3. Tell Claude what to change\n",
		},
		{
			name: "bypass_permissions_option",
			pane: "Would you like to proceed?\n" +
				"❯ 1. Yes, and bypass permissions\n" +
				"  2. Yes, manually approve edits\n" +
				"  3. Tell Claude what to change\n",
		},
		{
			name: "auto_accept_edits_legacy",
			pane: "Would you like to exit plan mode?\n" +
				"❯ 1. Yes, and auto-accept edits\n" +
				"  2. Yes, and manually approve edits\n" +
				"  3. No, keep planning\n",
		},
		{
			name: "manually_approve_edits_option",
			pane: "Claude has a plan ready.\n" +
				"❯ 1. Yes, manually approve edits\n" +
				"  2. Tell Claude what to change\n",
		},
		{
			name: "tell_claude_what_to_change_option",
			pane: "Claude has a plan ready.\n" +
				"❯ 1. Yes, approve\n" +
				"  2. Tell Claude what to change\n",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := DetectClaude(tc.pane); got != nil {
				t.Errorf("DetectClaude() = %+v on plan-approval pane %q, want nil", got, tc.name)
			}
		})
	}
}

// TestIsPlanDialog_TruePositives verifies that IsPlanDialog returns true for
// the same plan-approval panes DetectClaude treats as "skip — handled by the
// plan banner" (see TestDetectClaude_ExitPlanModeSkipped and
// TestDetectClaude_PlanApprovalVariants above). AnswerPlan relies on
// IsPlanDialog to confirm the dialog is actually on screen before acting on a
// decision, since DetectClaude itself returns nil in this situation.
func TestIsPlanDialog_TruePositives(t *testing.T) {
	t.Parallel()
	panes := []string{
		"Would you like to exit plan mode?\n" +
			"❯ 1. Yes, and auto-accept edits\n" +
			"  2. Yes, and manually approve edits\n" +
			"  3. No, keep planning\n",
		"Claude has written up a plan and is ready to execute. Would you like to proceed?\n" +
			"❯ 1. Yes, and bypass permissions\n" +
			"  2. Yes, manually approve edits\n" +
			"  3. Tell Claude what to change\n",
		"Would you like to proceed?\n" +
			"❯ 1. Yes, and bypass permissions\n" +
			"  2. Yes, manually approve edits\n" +
			"  3. Tell Claude what to change\n",
		"Claude has a plan ready.\n" +
			"❯ 1. Yes, manually approve edits\n" +
			"  2. Tell Claude what to change\n",
		// Claude Code 2.1.220 compact dialog: no legacy option-label markers,
		// relies on the structural "exit plan mode" heading + cursor-menu rule.
		"Exit plan mode?\n" +
			"\n" +
			"Claude wants to exit plan mode\n" +
			"\n" +
			"❯ 1. Yes\n" +
			"  2. No\n",
		exitPlanModeV2120Pane,
	}
	for i, pane := range panes {
		if !IsPlanDialog(pane) {
			t.Errorf("case %d: IsPlanDialog() = false, want true for pane %q", i, pane)
		}
	}
}

// TestIsPlanDialog_FalsePositives verifies that IsPlanDialog returns false for
// panes with no plan-dialog markers: an idle pane, a generic numbered
// permission dialog, and an AskUserQuestion form.
func TestIsPlanDialog_FalsePositives(t *testing.T) {
	t.Parallel()
	panes := []string{
		"",
		"Claude is working on something else\nno dialog here\n",
		"Do you want to make this edit to foo.go?\n❯ 1. Yes\n  2. No\n  3. No, and tell Claude what to do differently\n",
		// "exit plan mode" appears in prose (a director summary / transcript
		// echo) but there is no cursor-bearing numbered menu below it — must
		// not be classified as a live plan dialog.
		"The director asked Claude to exit plan mode earlier in this session.\n" +
			"Working on something unrelated now.\n",
	}
	for i, pane := range panes {
		if IsPlanDialog(pane) {
			t.Errorf("case %d: IsPlanDialog() = true, want false for pane %q", i, pane)
		}
	}
}

// TestPlanDialog_CompactV2120_AllEntryPointsAgree is the regression test for
// the Claude Code 2.1.220 compact ExitPlanMode dialog. It reproduces the
// exact live-reported wording (no legacy option-label markers present) and
// verifies IsPlanDialog, Classify and DetectClaude all agree it is a plan
// dialog.
func TestPlanDialog_CompactV2120_AllEntryPointsAgree(t *testing.T) {
	t.Parallel()
	panes := []string{
		"Exit plan mode?\n" +
			"\n" +
			"Claude wants to exit plan mode\n" +
			"\n" +
			"❯ 1. Yes\n" +
			"  2. No\n",
		exitPlanModeV2120Pane,
	}
	for i, pane := range panes {
		if !IsPlanDialog(pane) {
			t.Errorf("case %d: IsPlanDialog() = false, want true", i)
		}
		if got := Classify(pane); got != PaneClassPlan {
			t.Errorf("case %d: Classify() = %q, want %q", i, got, PaneClassPlan)
		}
		if got := DetectClaude(pane); got != nil {
			t.Errorf("case %d: DetectClaude() = %+v, want nil (handled by plan banner)", i, got)
		}
	}
}

// TestPlanDialog_ProseMention_AllEntryPointsAgree verifies that a pane where
// "exit plan mode" appears only in prose (no cursor-bearing numbered menu
// below it) is NOT classified as a plan dialog by any of the three entry
// points, and a generic permission dialog remains unaffected.
func TestPlanDialog_ProseMention_AllEntryPointsAgree(t *testing.T) {
	t.Parallel()
	prosePane := "The director asked Claude to exit plan mode earlier in this session.\n" +
		"Working on something unrelated now.\n"
	if IsPlanDialog(prosePane) {
		t.Error("IsPlanDialog() = true for prose mention, want false")
	}
	if got := Classify(prosePane); got != PaneClassNone {
		t.Errorf("Classify() = %q, want %q", got, PaneClassNone)
	}
	if got := DetectClaude(prosePane); got != nil {
		t.Errorf("DetectClaude() = %+v, want nil", got)
	}

	permPane := "Do you want to make this edit to foo.go?\n❯ 1. Yes\n  2. No\n  3. No, and tell Claude what to do differently\n"
	if IsPlanDialog(permPane) {
		t.Error("IsPlanDialog() = true for generic permission dialog, want false")
	}
	if got := Classify(permPane); got != PaneClassPermission {
		t.Errorf("Classify() = %q, want %q", got, PaneClassPermission)
	}
	if got := DetectClaude(permPane); got == nil {
		t.Error("DetectClaude() = nil for generic permission dialog, want non-nil")
	}
}

// TestDetectClaude_GenericPermissionDialogStillDetected ensures that a real
// generic permission dialog containing none of the plan markers is still
// returned correctly (guards against over-broad suppression).
func TestDetectClaude_GenericPermissionDialogStillDetected(t *testing.T) {
	t.Parallel()
	pane := "Run bash command: rm -rf /tmp/scratch\n" +
		"❯ 1. Yes\n" +
		"  2. No\n" +
		"  3. No, and don't ask again\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil for generic permission dialog, want non-nil")
	}
	if len(got.Options) != 3 {
		t.Fatalf("len(Options) = %d, want 3", len(got.Options))
	}
}

func TestDetectClaude_FooterLinesBelow(t *testing.T) {
	t.Parallel()
	// Reproduce the common Claude layout where TUI footer rows appear after options.
	pane := "Do you want to proceed?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n" +
		"──────────────\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle)"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if len(got.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2", len(got.Options))
	}
}

func TestDetectClaude_QuestionAboveMenu(t *testing.T) {
	t.Parallel()
	pane := "irrelevant earlier output\n" +
		"Allow this tool?\n" +
		"❯ 1. Allow\n" +
		"  2. Deny\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if got.Question != "Allow this tool?" {
		t.Errorf("Question = %q, want %q", got.Question, "Allow this tool?")
	}
}

// TestDetectClaude_FourOptionWithDescriptions_ClassifiesAsAskUserQuestion
// reproduces the AskUserQuestion layout: each option has an indented
// description line beneath the label, followed by a separator and
// meta-options. Classify must report ask_user_question for this pane, not
// permission — DetectClaude's raw parse is no longer asserted to return this
// shape as a generic permission dialog (that was the bug this card fixes).
func TestDetectClaude_FourOptionWithDescriptions_ClassifiesAsAskUserQuestion(t *testing.T) {
	t.Parallel()
	pane := "How should we handle quiesce?\n" +
		"❯ 1. Remove quiesce entirely (Recommended)\n" +
		"   Keep polling forever at 1.5s while the viewer is mounted...\n" +
		"  2. Tie quiesce to agent/session status\n" +
		"   Only stop polling when the agent/session is terminal...\n" +
		"  3. Backoff instead of stopping\n" +
		"   After 5s idle, slow polling to e.g. 5s; never stop...\n" +
		"  4. Type something.\n" +
		"──────────────────────────────\n" +
		"  5. Chat about this\n" +
		"  6. Skip interview and plan immediately\n"

	if got := Classify(pane); got != PaneClassAskUserQuestion {
		t.Errorf("Classify() = %q, want %q", got, PaneClassAskUserQuestion)
	}
	if !DetectAskUserQuestionForm(pane) {
		t.Error("DetectAskUserQuestionForm() = false, want true")
	}
}

func TestDetectClaude_NoCursorNumberedListReturnsNil(t *testing.T) {
	t.Parallel()
	// Director closing summary: numbered list with no ❯ cursor on any row.
	// Must not be detected as a permission dialog.
	pane := "Here is what I did:\n" +
		"1. orcha-AAA — implement foo\n" +
		"2. orcha-BBB — wire bar\n" +
		"3. orcha-CCC — add tests\n"

	if got := DetectClaude(pane); got != nil {
		t.Errorf("DetectClaude() = %+v on cursor-less numbered list, want nil", got)
	}
}

func TestDetectClaude_CursorOnOneOptionParsedBoth(t *testing.T) {
	t.Parallel()
	// Real permission dialog: ❯ on exactly one option; both options must be parsed.
	pane := "Allow this tool?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if len(got.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2; options=%v", len(got.Options), got.Options)
	}
	if got.Options[0].Key != "1" || got.Options[0].Label != "Yes" {
		t.Errorf("Options[0] = {%q, %q}, want {1, Yes}", got.Options[0].Key, got.Options[0].Label)
	}
	if got.Options[1].Key != "2" || got.Options[1].Label != "No" {
		t.Errorf("Options[1] = {%q, %q}, want {2, No}", got.Options[1].Key, got.Options[1].Label)
	}
}

func TestDetectClaude_StopsAtSeparator(t *testing.T) {
	t.Parallel()
	// Options above the separator are collected; options below are not.
	pane := "Choose an action\n" +
		"❯ 1. Option A\n" +
		"  2. Option B\n" +
		"──────────────────────────────\n" +
		"  3. Chat about this\n" +
		"  4. Skip\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if len(got.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2; options=%v", len(got.Options), got.Options)
	}
	if got.Options[0].Key != "1" || got.Options[1].Key != "2" {
		t.Errorf("unexpected options: %v", got.Options)
	}

	// The separator followed by meta-options below the cursor-bearing block is
	// exactly the AskUserQuestion shape: Classify must route this pane to
	// ask_user_question, not permission, even though DetectClaude's raw parse
	// (above) still returns the pre-separator options for callers that want
	// the unclassified parse.
	if class := Classify(pane); class != PaneClassAskUserQuestion {
		t.Errorf("Classify() = %q, want %q", class, PaneClassAskUserQuestion)
	}
}

func TestDetectClaude_StaleNumberedProseAboveRealDialogDetected(t *testing.T) {
	t.Parallel()
	// A cursorless numbered-prose block (e.g. Claude summarizing context) is
	// immediately followed by a separator and then the real permission dialog
	// carrying the cursor. The stale block must be discarded, not treated as
	// the final answer (which would return nil since it lacks a cursor).
	pane := strings.Join([]string{
		"1. Earlier prose",
		"2. More earlier prose",
		"──────────────────────────────",
		"Allow this tool?",
		"❯ 1. Yes",
		"  2. No",
	}, "\n")

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil (real dialog masked by stale numbered prose)")
	}
	if len(got.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2; options=%v", len(got.Options), got.Options)
	}
	if got.Options[0].Key != "1" || got.Options[0].Label != "Yes" {
		t.Errorf("Options[0] = {%q, %q}, want {1, Yes}", got.Options[0].Key, got.Options[0].Label)
	}
	if got.Options[1].Key != "2" || got.Options[1].Label != "No" {
		t.Errorf("Options[1] = {%q, %q}, want {2, No}", got.Options[1].Key, got.Options[1].Label)
	}
}

func TestDetectClaude_ContextPopulated(t *testing.T) {
	t.Parallel()
	// Two context lines appear above the question; both should be captured in Context.
	pane := "Earlier session output\n" +
		"╭─ Bash ─────────────────────────────────────────────╮\n" +
		"│ echo hello world                                    │\n" +
		"╰─────────────────────────────────────────────────────╯\n" +
		"tool_call_line_A\n" +
		"tool_call_line_B\n" +
		"Do you want to proceed?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if got.Question != "Do you want to proceed?" {
		t.Errorf("Question = %q, want %q", got.Question, "Do you want to proceed?")
	}
	if got.Context == "" {
		t.Error("Context is empty, want non-empty")
	}
	// Context must include both tool_call lines but not the box border.
	if !strings.Contains(got.Context, "tool_call_line_A") {
		t.Errorf("Context = %q, want it to contain %q", got.Context, "tool_call_line_A")
	}
	if !strings.Contains(got.Context, "tool_call_line_B") {
		t.Errorf("Context = %q, want it to contain %q", got.Context, "tool_call_line_B")
	}
	// Box-border lines must not bleed into Context.
	if strings.Contains(got.Context, "╰") || strings.Contains(got.Context, "╭") {
		t.Errorf("Context = %q, must not contain box-border characters", got.Context)
	}
}

func TestDetectClaude_ContextEmptyWhenNoPrecedingLines(t *testing.T) {
	t.Parallel()
	// Question is the very first non-empty line; no context to capture.
	pane := "Do you want to proceed?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if got.Context != "" {
		t.Errorf("Context = %q, want empty when no lines precede the question", got.Context)
	}
}

func TestDetectClaude_ContextEmptyWhenOnlyBorderAboveQuestion(t *testing.T) {
	t.Parallel()
	// A box-border line immediately above the question must stop capture, leaving Context empty.
	pane := "╰─────────────────────────────────────────────────────╯\n" +
		"Do you want to proceed?\n" +
		"❯ 1. Yes\n" +
		"  2. No\n"

	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil, want non-nil")
	}
	if got.Context != "" {
		t.Errorf("Context = %q, want empty when only box-border precedes the question", got.Context)
	}
}

// ---- DetectOpencode tests ----

func TestDetectOpencode_BasicDialog(t *testing.T) {
	t.Parallel()
	got := DetectOpencode(opencodePermPane)
	if got == nil {
		t.Fatal("DetectOpencode() = nil, want non-nil")
	}
	if got.Question != "bash: echo hello" {
		t.Errorf("Question = %q, want %q", got.Question, "bash: echo hello")
	}
	if got.ID == "" {
		t.Error("PendingPrompt.ID is empty, want non-empty stable id")
	}
	// ID must be stable: same question, context, and options regardless of
	// cursor position.
	wantID := PromptIDWithContext(got.Question, got.Context, got.Options)
	if got.ID != wantID {
		t.Errorf("ID = %q, want %q (PromptID output)", got.ID, wantID)
	}
	if len(got.Options) != 3 {
		t.Fatalf("len(Options) = %d, want 3; options=%v", len(got.Options), got.Options)
	}
	for _, tc := range []struct {
		idx    int
		key    string
		label  string
		active bool
	}{
		{0, "once", "Once", true},
		{1, "always", "Always", false},
		{2, "reject", "Reject", false},
	} {
		opt := got.Options[tc.idx]
		if opt.Key != tc.key || opt.Label != tc.label || opt.Active != tc.active {
			t.Errorf("Options[%d] = {%q,%q,active=%v}, want {%q,%q,active=%v}",
				tc.idx, opt.Key, opt.Label, opt.Active, tc.key, tc.label, tc.active)
		}
	}
}

func TestDetectOpencode_CurrentLabelsFixtures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, pane string
		active     int
	}{
		{"once", opencodeV11823OncePane, 0}, {"always", opencodeV11823AlwaysPane, 1}, {"reject", opencodeV11823RejectPane, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectOpencode(tc.pane)
			if got == nil {
				t.Fatal("DetectOpencode() = nil")
			}
			if got.Question != "shell: git status" || got.Context != "Permission required" {
				t.Errorf("question/context = %q/%q", got.Question, got.Context)
			}
			for i, want := range []string{"once", "always", "reject"} {
				if got.Options[i].Key != want || got.Options[i].Active != (i == tc.active) {
					t.Errorf("Options[%d] = %+v, want key %q active %v", i, got.Options[i], want, i == tc.active)
				}
			}
		})
	}
}

func TestDetectOpencode_LegacyAndStyledFixtures(t *testing.T) {
	t.Parallel()
	got := DetectOpencode(opencodeLegacyIndentedFooterPane)
	if got == nil {
		t.Fatal("DetectOpencode() = nil for legacy fixture")
	}
	if got.Question != "bash: printf hello" || got.Context != "Run a command?" {
		t.Errorf("question/context = %q/%q", got.Question, got.Context)
	}
	styled := "Permission required\n\x1b[36mshell: echo styled\x1b[0m\n  Allow once\n\x1b[1m❯ Allow always\x1b[0m\n  Reject"
	if got := DetectOpencode(styled); got == nil || !got.Options[1].Active {
		t.Errorf("styled pane = %+v, want Allow always active", got)
	}
}

func TestDetectOpencode_StaleFixtureIgnored(t *testing.T) {
	t.Parallel()
	got := DetectOpencode(opencodeStalePane)
	if got == nil || got.Question != "shell: current-command" {
		t.Errorf("DetectOpencode(stale fixture) = %+v, want current prompt", got)
	}
}

func TestDetectOpencode_DisappearedFixtureHasNoPrompt(t *testing.T) {
	t.Parallel()
	if got := DetectOpencode(opencodeDisappearedPane); got != nil {
		t.Errorf("DetectOpencode(disappeared fixture) = %+v, want nil", got)
	}
}

func TestDetectOpencode_IDStableAcrossCursorMoves(t *testing.T) {
	t.Parallel()
	// Same dialog with cursor on different options must produce the same ID.
	pane1 := "  bash: ls\n❯ Once\n  Always\n  Reject" // cursor on Once
	pane2 := "  bash: ls\n  Once\n❯ Always\n  Reject" // cursor on Always
	pane3 := "  bash: ls\n  Once\n  Always\n❯ Reject" // cursor on Reject

	p1 := DetectOpencode(pane1)
	p2 := DetectOpencode(pane2)
	p3 := DetectOpencode(pane3)
	if p1 == nil || p2 == nil || p3 == nil {
		t.Fatal("all three panes should detect a prompt")
	}
	if p1.ID == "" {
		t.Error("ID is empty")
	}
	if p1.ID != p2.ID || p2.ID != p3.ID {
		t.Errorf("IDs differ across cursor positions: %q %q %q", p1.ID, p2.ID, p3.ID)
	}
}

func TestDetectOpencode_IDIncludesContext(t *testing.T) {
	t.Parallel()
	promptA := DetectOpencode("Permission A\nshell: same\n❯ Allow once\n  Allow always\n  Reject")
	promptB := DetectOpencode("Permission B\nshell: same\n❯ Allow once\n  Allow always\n  Reject")
	if promptA == nil || promptB == nil {
		t.Fatal("both panes should detect a prompt")
	}
	if promptA.ID == promptB.ID {
		t.Errorf("IDs match across context change: %q", promptA.ID)
	}
}

func TestDetectClaude_IDPresent(t *testing.T) {
	t.Parallel()
	pane := "Allow this tool?\n❯ 1. Yes\n  2. No\n"
	got := DetectClaude(pane)
	if got == nil {
		t.Fatal("DetectClaude() = nil")
	}
	if got.ID == "" {
		t.Error("PendingPrompt.ID is empty, want non-empty stable id")
	}
	wantID := PromptID(got.Question, got.Options)
	if got.ID != wantID {
		t.Errorf("ID = %q, want %q", got.ID, wantID)
	}
}

func TestDetectOpencode_CursorOnAlways(t *testing.T) {
	t.Parallel()
	pane := "  bash: ls /tmp\n  Once\n❯ Always\n  Reject"
	got := DetectOpencode(pane)
	if got == nil {
		t.Fatal("DetectOpencode() = nil, want non-nil")
	}
	if got.Options[0].Active || !got.Options[1].Active || got.Options[2].Active {
		t.Errorf("active flags wrong: %v", got.Options)
	}
}

func TestDetectOpencode_CursorOnReject(t *testing.T) {
	t.Parallel()
	pane := "  bash: rm /tmp/x\n  Once\n  Always\n❯ Reject"
	got := DetectOpencode(pane)
	if got == nil {
		t.Fatal("DetectOpencode() = nil, want non-nil")
	}
	if got.Options[0].Active || got.Options[1].Active || !got.Options[2].Active {
		t.Errorf("active flags wrong: %v", got.Options)
	}
}

func TestDetectOpencode_NilWhenNoPrompt(t *testing.T) {
	t.Parallel()
	panes := []string{
		"",
		"tab agents  ctrl+p commands",
		"Working on task...\n✓ Done",
		// Only two options — not a complete dialog.
		"❯ Once\n  Always",
		// All three options but no cursor.
		"  Once\n  Always\n  Reject",
	}
	for _, pane := range panes {
		if got := DetectOpencode(pane); got != nil {
			t.Errorf("DetectOpencode(%q) = %+v, want nil", pane, got)
		}
	}
}

func TestDetectOpencode_NilForClaudePane(t *testing.T) {
	t.Parallel()
	// A Claude numbered dialog must not be detected as an opencode prompt.
	claudePane := "Allow this tool?\n❯ 1. Yes\n  2. No\n"
	if got := DetectOpencode(claudePane); got != nil {
		t.Errorf("DetectOpencode(claudePane) = %+v, want nil", got)
	}
}

func TestDetectOpencode_IndentedCursor(t *testing.T) {
	t.Parallel()
	// Some opencode TUI themes indent the cursor.
	pane := "  bash: cat /etc/hosts\n  ❯ Once\n    Always\n    Reject"
	got := DetectOpencode(pane)
	if got == nil {
		t.Fatal("DetectOpencode() = nil, want non-nil for indented cursor")
	}
	if !got.Options[0].Active {
		t.Errorf("Options[0].Active = false, want true (cursor on Once)")
	}
}

func TestDetectOpencode_StaleBlockIgnored(t *testing.T) {
	t.Parallel()
	// Stale permission block (no cursor) followed by a fresh live block.
	// DetectOpencode must return only the live block (cursor on Once).
	pane := "  stale command\n  Once\n  Always\n  Reject\n" +
		"  live command\n❯ Once\n  Always\n  Reject"
	got := DetectOpencode(pane)
	if got == nil {
		t.Fatal("DetectOpencode() = nil, want non-nil (live block)")
	}
	if got.Question != "live command" {
		t.Errorf("Question = %q, want %q", got.Question, "live command")
	}
	if len(got.Options) != 3 {
		t.Fatalf("len(Options) = %d, want 3", len(got.Options))
	}
	if !got.Options[0].Active {
		t.Error("Options[0].Active = false, want true (cursor on Once in live block)")
	}
}

func TestDetectOpencode_StableKeyAcrossTicks(t *testing.T) {
	t.Parallel()
	// Same dialog with different prefix content should produce the same key.
	pane1 := "earlier output line\n  bash: echo hi\n❯ Once\n  Always\n  Reject"
	pane2 := "different prefix\n  bash: echo hi\n❯ Once\n  Always\n  Reject"
	p1 := DetectOpencode(pane1)
	p2 := DetectOpencode(pane2)
	if p1 == nil || p2 == nil {
		t.Fatal("both panes should detect a prompt")
	}
	key1 := p1.Question + "|" + p1.Options[0].Key + "," + p1.Options[1].Key + "," + p1.Options[2].Key
	key2 := p2.Question + "|" + p2.Options[0].Key + "," + p2.Options[1].Key + "," + p2.Options[2].Key
	if key1 != key2 {
		t.Errorf("keys differ: %q vs %q", key1, key2)
	}
}

// --- DetectAskUserQuestionForm tests ---

// TestDetectAskUserQuestionForm_NumberedFormWithSeparator verifies that a pane
// showing a numbered AskUserQuestion form (with ❯ cursor and separator line) is
// detected as active.
func TestDetectAskUserQuestionForm_NumberedFormWithSeparator(t *testing.T) {
	t.Parallel()
	pane := strings.Join([]string{
		"Pick one",
		"❯ 1. Option A",
		"  2. Option B",
		"─────────────────────",
		"  ↵ Submit",
	}, "\n")
	if !DetectAskUserQuestionForm(pane) {
		t.Error("DetectAskUserQuestionForm() = false, want true (numbered form with separator)")
	}
}

// TestDetectAskUserQuestionForm_V2152TopTabRowPane verifies that the real
// Claude Code v2.1.152 AskUserQuestion pane layout (top tab row, separator
// before meta-options) is detected as an active form.
func TestDetectAskUserQuestionForm_V2152TopTabRowPane(t *testing.T) {
	t.Parallel()
	// Verbatim capture from the live Claude Code v2.1.152 TUI (question 0 of 2).
	pane := strings.Join([]string{
		"←  ☒ Esc scope  ☐ Esc + draft  ✔ Submit  →",
		"When should pressing Esc forward to the tmux pane?",
		"❯ 1. Anywhere in the AgentPane ✔     Esc forwards to tmux whenever any part of the AgentPane is focused ...",
		"  2. Only when composer textarea is focused     Esc only forwards when the message-input textarea has focus. ...",
		"  3. Pane has focus OR no other interactive element     Add a listener on the AgentPane root div (tabindex) ...",
		"  4. Type something.",
		"────────────────────────────────────────────────",
		"  5. Chat about this",
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel",
	}, "\n")
	if !DetectAskUserQuestionForm(pane) {
		t.Error("DetectAskUserQuestionForm() = false, want true (v2.1.152 top-tab-row pane)")
	}
}

// TestDetectAskUserQuestionForm_PermissionDialogOnly verifies that a plain
// permission dialog (numbered rows, no separator) is NOT detected as an
// AskUserQuestion form.
func TestDetectAskUserQuestionForm_PermissionDialogOnly(t *testing.T) {
	t.Parallel()
	pane := strings.Join([]string{
		"Run command: bash echo hello",
		"❯ 1. Yes",
		"  2. No",
		"  3. No, and don't ask again",
	}, "\n")
	if DetectAskUserQuestionForm(pane) {
		t.Error("DetectAskUserQuestionForm() = true, want false (permission dialog has no separator)")
	}
}

// TestDetectAskUserQuestionForm_IdlePane verifies that an idle/blank pane
// returns false.
func TestDetectAskUserQuestionForm_IdlePane(t *testing.T) {
	t.Parallel()
	pane := "  ⏵⏵ bypass permissions on   ~  claude ✓  "
	if DetectAskUserQuestionForm(pane) {
		t.Error("DetectAskUserQuestionForm() = true, want false (idle pane)")
	}
}

// TestDetectAskUserQuestionForm_NoCursor verifies that a numbered list without
// the ❯ cursor (plain text, not an interactive dialog) returns false.
func TestDetectAskUserQuestionForm_NoCursor(t *testing.T) {
	t.Parallel()
	pane := strings.Join([]string{
		"Summary of results:",
		"  1. First item",
		"  2. Second item",
		"─────────────────────",
		"  done",
	}, "\n")
	if DetectAskUserQuestionForm(pane) {
		t.Error("DetectAskUserQuestionForm() = true, want false (no ❯ cursor)")
	}
}

// TestDetectAskUserQuestionForm_StaleNumberedProseAboveRealFormDetected verifies
// that a cursorless numbered-prose block followed by a separator, immediately
// above the real AskUserQuestion form, does not mask the real form. Previously
// the separator after the stale prose block caused an early false return.
func TestDetectAskUserQuestionForm_StaleNumberedProseAboveRealFormDetected(t *testing.T) {
	t.Parallel()
	pane := strings.Join([]string{
		"1. Earlier prose",
		"2. More earlier prose",
		"──────────────────────────────",
		"←  ☐ Q1  ☐ Q2  ✔ Submit  →",
		"Question",
		"❯ 1. Option A",
		"  2. Option B",
		"  3. Type something.",
		"──────────────────────────────",
		"  4. Chat about this",
		"Enter to select ...",
	}, "\n")
	if !DetectAskUserQuestionForm(pane) {
		t.Error("DetectAskUserQuestionForm() = false, want true (real form masked by stale numbered prose)")
	}
}

// --- Classify tests ---

// TestClassify_AskUserQuestionFixture verifies that Classify reports
// ask_user_question for a verbatim Claude 2.1.220 AskUserQuestion pane
// capture (tab row, question, numbered options, separator, meta-options),
// and that the overlapping generic-permission classification is false.
func TestClassify_AskUserQuestionFixture(t *testing.T) {
	t.Parallel()
	if got := Classify(askUserQuestionV2120Pane); got != PaneClassAskUserQuestion {
		t.Errorf("Classify() = %q, want %q", got, PaneClassAskUserQuestion)
	}
	if !DetectAskUserQuestionForm(askUserQuestionV2120Pane) {
		t.Error("DetectAskUserQuestionForm() = false, want true for the fixture")
	}
}

// TestClassify_GenericPermissionDialog verifies that a real generic
// permission dialog (numbered rows, no separator/meta-options) classifies as
// permission, not ask_user_question.
func TestClassify_GenericPermissionDialog(t *testing.T) {
	t.Parallel()
	pane := "Run bash command: rm -rf /tmp/scratch\n" +
		"❯ 1. Yes\n" +
		"  2. No\n" +
		"  3. No, and don't ask again\n"
	if got := Classify(pane); got != PaneClassPermission {
		t.Errorf("Classify() = %q, want %q", got, PaneClassPermission)
	}
}

// TestClassify_PlanDialog verifies that Classify reports plan for an
// ExitPlanMode dialog, taking precedence over the numbered-options parse.
func TestClassify_PlanDialog(t *testing.T) {
	t.Parallel()
	pane := "Would you like to exit plan mode?\n" +
		"❯ 1. Yes, and auto-accept edits\n" +
		"  2. Yes, and manually approve edits\n" +
		"  3. No, keep planning\n"
	if got := Classify(pane); got != PaneClassPlan {
		t.Errorf("Classify() = %q, want %q", got, PaneClassPlan)
	}
}

// TestClassify_NoDialog verifies that Classify reports none for idle panes
// and cursor-less numbered prose.
func TestClassify_NoDialog(t *testing.T) {
	t.Parallel()
	panes := []string{
		"",
		"Just some regular output\nAnother line\n",
		"Here is what I did:\n1. orcha-AAA — implement foo\n2. orcha-BBB — wire bar\n",
	}
	for _, pane := range panes {
		if got := Classify(pane); got != PaneClassNone {
			t.Errorf("Classify(%q) = %q, want %q", pane, got, PaneClassNone)
		}
	}
}

// ---- DetectCodex tests ----

// TestDetectCodex_RealPane parses the committed testdata fixture (a real codex
// --full-auto approval pane captured from codex v0.135.0) and verifies all fields.
func TestDetectCodex_RealPane(t *testing.T) {
	t.Parallel()
	got := DetectCodex(codexApprovalPane)
	if got == nil {
		t.Fatal("DetectCodex(codexApprovalPane) = nil, want non-nil")
	}
	// Question is the "$ command" context line directly above the options.
	if got.Question != "$ rm /nonexistent/path/xyz" {
		t.Errorf("Question = %q, want %q", got.Question, "$ rm /nonexistent/path/xyz")
	}
	// Context is the human-readable question text above the command line.
	if !strings.Contains(got.Context, "Would you like to run") {
		t.Errorf("Context = %q, want it to contain %q", got.Context, "Would you like to run")
	}
	if len(got.Options) != 3 {
		t.Fatalf("len(Options) = %d, want 3; options=%v", len(got.Options), got.Options)
	}
	for _, tc := range []struct {
		idx    int
		key    string
		active bool
	}{
		{0, "1", true},
		{1, "2", false},
		{2, "3", false},
	} {
		opt := got.Options[tc.idx]
		if opt.Key != tc.key {
			t.Errorf("Options[%d].Key = %q, want %q", tc.idx, opt.Key, tc.key)
		}
		if opt.Active != tc.active {
			t.Errorf("Options[%d].Active = %v, want %v", tc.idx, opt.Active, tc.active)
		}
	}
	if got.ID == "" {
		t.Error("ID is empty")
	}
	wantID := PromptID(got.Question, got.Options)
	if got.ID != wantID {
		t.Errorf("ID = %q, want %q", got.ID, wantID)
	}
}

func TestDetectCodex_PlanDialogCarvedOut(t *testing.T) {
	if !IsPlanDialog(codexPlanDialogPane) {
		t.Fatal("IsPlanDialog(codex plan pane) = false, want true")
	}
	if got := DetectCodex(codexPlanDialogPane); got != nil {
		t.Fatalf("DetectCodex(codex plan pane) = %+v, want nil", got)
	}
	if got := DetectCodex(codexApprovalPane); got == nil {
		t.Fatal("ordinary codex approval pane must remain detectable")
	}
}

// TestDetectCodex_IDStableAcrossCursorMoves asserts that the same codex approval
// dialog produces the same ID regardless of which option the › cursor is on.
func TestDetectCodex_IDStableAcrossCursorMoves(t *testing.T) {
	t.Parallel()
	base := "  Would you like to run the following command?\n  $ ls /tmp\n"
	pane1 := base + "› 1. Yes, proceed (y)\n  2. Yes, and don't ask again for commands that start with `ls /tmp` (p)\n  3. No, and tell Codex what to do differently (esc)\n"
	pane2 := base + "  1. Yes, proceed (y)\n› 2. Yes, and don't ask again for commands that start with `ls /tmp` (p)\n  3. No, and tell Codex what to do differently (esc)\n"
	pane3 := base + "  1. Yes, proceed (y)\n  2. Yes, and don't ask again for commands that start with `ls /tmp` (p)\n› 3. No, and tell Codex what to do differently (esc)\n"

	p1 := DetectCodex(pane1)
	p2 := DetectCodex(pane2)
	p3 := DetectCodex(pane3)
	if p1 == nil || p2 == nil || p3 == nil {
		t.Fatalf("all three panes should detect a prompt; got %v, %v, %v", p1, p2, p3)
	}
	if p1.ID == "" {
		t.Error("ID is empty")
	}
	if p1.ID != p2.ID || p2.ID != p3.ID {
		t.Errorf("IDs differ across cursor positions: %q %q %q", p1.ID, p2.ID, p3.ID)
	}
}

// TestDetectCodex_NilWhenNoPrompt verifies that idle and non-dialog panes return nil.
func TestDetectCodex_NilWhenNoPrompt(t *testing.T) {
	t.Parallel()
	panes := []string{
		"",
		"  gpt-5.5 medium · /private/tmp",
		"• Running some task...",
		// Numbered list without › cursor.
		"1. First item\n2. Second item\n3. Third item",
		// Options without cursor.
		"  Would you like to run?\n  $ ls\n  1. Yes, proceed (y)\n  2. Yes, always\n  3. No",
		// yolo-mode idle pane (no dialog).
		"✓ Done\n\n› my prompt\n\n  gpt-5.5 medium · /tmp",
	}
	for _, pane := range panes {
		if got := DetectCodex(pane); got != nil {
			t.Errorf("DetectCodex(%q) = %+v, want nil", pane, got)
		}
	}
}

// TestDetectCodex_NilForClaudePane asserts that a Claude numbered dialog is not
// mistakenly detected as a codex prompt (❯ vs › are different codepoints).
func TestDetectCodex_NilForClaudePane(t *testing.T) {
	t.Parallel()
	claudePane := "Allow this tool?\n❯ 1. Yes\n  2. No\n"
	if got := DetectCodex(claudePane); got != nil {
		t.Errorf("DetectCodex(claudePane) = %+v, want nil", got)
	}
}

// TestDetectCodex_OptionLabelsPreserved checks that option labels (including hint
// suffixes) are captured correctly.
func TestDetectCodex_OptionLabelsPreserved(t *testing.T) {
	t.Parallel()
	pane := "  Would you like to run the following command?\n  $ echo hello\n" +
		"› 1. Yes, proceed (y)\n" +
		"  2. Yes, and don't ask again for commands that start with `echo hello` (p)\n" +
		"  3. No, and tell Codex what to do differently (esc)\n"
	got := DetectCodex(pane)
	if got == nil {
		t.Fatal("DetectCodex() = nil, want non-nil")
	}
	if got.Options[0].Label != "Yes, proceed (y)" {
		t.Errorf("Options[0].Label = %q, want %q", got.Options[0].Label, "Yes, proceed (y)")
	}
	if !strings.Contains(got.Options[1].Label, "don't ask again") {
		t.Errorf("Options[1].Label = %q, want it to contain %q", got.Options[1].Label, "don't ask again")
	}
	if got.Options[2].Label != "No, and tell Codex what to do differently (esc)" {
		t.Errorf("Options[2].Label = %q, want %q", got.Options[2].Label, "No, and tell Codex what to do differently (esc)")
	}
}

// --- ClaudeComposerIdle / DetectClaudeComposerState (orcha-hiz5wy) ---

// TestClaudeComposerIdle_WorkingPaneNotReady verifies that a realistic Claude
// Code 2.x pane where the persistent "❯" composer bar coexists with an active
// "esc to interrupt" status line is NOT classified as idle-ready. This is the
// deterministic reproduction from the bug report: strings.Contains(pane, "❯")
// alone would wrongly report ready.
func TestClaudeComposerIdle_WorkingPaneNotReady(t *testing.T) {
	t.Parallel()
	if ClaudeComposerIdle(claudeV2234WorkingPane) {
		t.Error("ClaudeComposerIdle() = true for a working pane with esc-to-interrupt status, want false")
	}
	state := DetectClaudeComposerState(claudeV2234WorkingPane)
	if !state.Working {
		t.Error("DetectClaudeComposerState().Working = false, want true")
	}
	if !state.ComposerPresent {
		t.Error("DetectClaudeComposerState().ComposerPresent = false, want true (the ❯ bar is on screen)")
	}
}

// TestClaudeComposerIdle_IdlePaneReady verifies a pane with no active
// generation signal and the composer bar present classifies as idle-ready.
func TestClaudeComposerIdle_IdlePaneReady(t *testing.T) {
	t.Parallel()
	if !ClaudeComposerIdle(claudeV2234IdlePane) {
		t.Error("ClaudeComposerIdle() = false for a genuinely idle pane, want true")
	}
}

// TestClaudeComposerIdle_ScrollbackOnlyCursorNotReady verifies AC3: a "❯" that
// only appears in scrollback (outside the active bottom-scan window) does not
// make the pane ready when an active-generation status line is present within
// the scan window.
func TestClaudeComposerIdle_ScrollbackOnlyCursorNotReady(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("❯ You are acting as the Director — see ROLES.md.\n")
	for i := 0; i < bottomScanLines+5; i++ {
		b.WriteString("  some scrollback filler line\n")
	}
	b.WriteString("✻ Thinking… (3s · esc to interrupt)\n")
	pane := b.String()

	if ClaudeComposerIdle(pane) {
		t.Error("ClaudeComposerIdle() = true when the only ❯ is scrolled out of the active region, want false")
	}
}

// TestClaudeComposerContent_ReturnsComposerText verifies ClaudeComposerContent
// extracts the stray reminder text left in the composer by a prior failed
// paste attempt, so the runtime can detect and clear it before retrying.
func TestClaudeComposerContent_ReturnsComposerText(t *testing.T) {
	t.Parallel()
	pane := "❯ You are acting as the Director\n  ? for shortcuts"
	text, present := ClaudeComposerContent(pane)
	if !present {
		t.Fatal("ClaudeComposerContent() present = false, want true")
	}
	if !strings.Contains(text, "acting as the Director") {
		t.Errorf("ClaudeComposerContent() text = %q, want it to contain the stray reminder text", text)
	}
}

// TestClaudeComposerContent_MenuCursorRowNotComposer verifies the numbered
// permission-dialog cursor row ("❯ 1. Yes") is not mistaken for the composer.
func TestClaudeComposerContent_MenuCursorRowNotComposer(t *testing.T) {
	t.Parallel()
	pane := "  Run this command?\n❯ 1. Yes\n  2. No"
	if _, present := ClaudeComposerContent(pane); present {
		t.Error("ClaudeComposerContent() present = true for a menu cursor row, want false")
	}
}

// TestDetectClaudeSelectDialog_UsageCreditsFixture verifies detection against
// the committed verbatim fixture reproducing the "Fable 5 now uses usage
// credits" unnumbered startup chooser (orcha-hb5rmn).
func TestDetectClaudeSelectDialog_UsageCreditsFixture(t *testing.T) {
	t.Parallel()
	got := DetectClaudeSelectDialog(claudeV2251SelectUsageCreditsPane)
	if got == nil {
		t.Fatal("DetectClaudeSelectDialog() = nil, want non-nil")
	}
	if got.Kind != "select" {
		t.Errorf("Kind = %q, want %q", got.Kind, "select")
	}
	if got.Question != "Fable 5 now uses usage credits" {
		t.Errorf("Question = %q, want %q", got.Question, "Fable 5 now uses usage credits")
	}
	if len(got.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2; options=%+v", len(got.Options), got.Options)
	}
	want := []PromptOption{
		{Key: "switch-to-sonnet-5-and-continue", Label: "Switch to Sonnet 5 and continue", Active: true},
		{Key: "continue-with-fable-5", Label: "Continue with Fable 5", Active: false},
	}
	for i, w := range want {
		g := got.Options[i]
		if g.Key != w.Key || g.Label != w.Label || g.Active != w.Active {
			t.Errorf("Options[%d] = %+v, want %+v", i, g, w)
		}
	}
}

// TestClassify_UsageCreditsFixtureIsSelect verifies Classify returns
// PaneClassSelect for the usage-credits fixture.
func TestClassify_UsageCreditsFixtureIsSelect(t *testing.T) {
	t.Parallel()
	if got := Classify(claudeV2251SelectUsageCreditsPane); got != PaneClassSelect {
		t.Errorf("Classify() = %q, want %q", got, PaneClassSelect)
	}
}

// TestDetectClaudeSelectDialog_FooterCase verifies the footer marker is matched
// without regard to case.
func TestDetectClaudeSelectDialog_FooterCase(t *testing.T) {
	t.Parallel()
	for _, footer := range []string{"Enter to confirm · Esc to cancel", "enter to confirm · esc to cancel"} {
		pane := "      Pick one\n\n  ❯ Option A\n    Option B\n\n      " + footer
		if got := DetectClaudeSelectDialog(pane); got == nil || len(got.Options) != 2 {
			t.Errorf("%q: DetectClaudeSelectDialog() = %+v, want two options", footer, got)
		}
	}
}

// TestDetectClaudeSelectDialog_NoFooterReturnsNil verifies nil when the
// "Enter to confirm" footer marker is absent, even though the rest of the
// dialog shape (two option rows, one cursor) is present.
func TestDetectClaudeSelectDialog_NoFooterReturnsNil(t *testing.T) {
	t.Parallel()
	pane := "      Pick one\n\n  ❯ Option A\n    Option B\n\n      Esc to cancel"
	if got := DetectClaudeSelectDialog(pane); got != nil {
		t.Errorf("DetectClaudeSelectDialog() = %+v, want nil (no footer marker)", got)
	}
}

// TestDetectClaudeSelectDialog_TooFewOptionsReturnsNil verifies nil when the
// option block above the footer has fewer than two rows.
func TestDetectClaudeSelectDialog_TooFewOptionsReturnsNil(t *testing.T) {
	t.Parallel()
	pane := "      Pick one\n\n  ❯ Only option\n\n      Enter to confirm · Esc to cancel"
	if got := DetectClaudeSelectDialog(pane); got != nil {
		t.Errorf("DetectClaudeSelectDialog() = %+v, want nil (fewer than 2 options)", got)
	}
}

// TestDetectClaudeSelectDialog_NoCursorReturnsNil verifies nil when no option
// row carries the ❯ cursor — the dialog state is ambiguous, so the detector
// must not guess an active option.
func TestDetectClaudeSelectDialog_NoCursorReturnsNil(t *testing.T) {
	t.Parallel()
	pane := "      Pick one\n\n    Option A\n    Option B\n\n      Enter to confirm · Esc to cancel"
	if got := DetectClaudeSelectDialog(pane); got != nil {
		t.Errorf("DetectClaudeSelectDialog() = %+v, want nil (no cursor)", got)
	}
}

// TestDetectClaudeSelectDialog_TwoCursorsReturnsNil verifies nil when more
// than one option row carries the ❯ cursor — an impossible/ambiguous state
// that must not be guessed at.
func TestDetectClaudeSelectDialog_TwoCursorsReturnsNil(t *testing.T) {
	t.Parallel()
	pane := "      Pick one\n\n  ❯ Option A\n  ❯ Option B\n\n      Enter to confirm · Esc to cancel"
	if got := DetectClaudeSelectDialog(pane); got != nil {
		t.Errorf("DetectClaudeSelectDialog() = %+v, want nil (two cursors)", got)
	}
}

// TestDetectClaudeSelectDialog_IgnoresIdleAndWorkingPanes verifies the
// detector returns nil (no false positive on the ordinary "❯" composer row
// between horizontal rules) for the existing idle and working pane fixtures.
func TestDetectClaudeSelectDialog_IgnoresIdleAndWorkingPanes(t *testing.T) {
	t.Parallel()
	panes := map[string]string{
		"idle":    claudeV2234IdlePane,
		"working": claudeV2234WorkingPane,
	}
	for name, pane := range panes {
		if got := DetectClaudeSelectDialog(pane); got != nil {
			t.Errorf("DetectClaudeSelectDialog(%s) = %+v, want nil", name, got)
		}
	}
}

// TestDetectClaudeSelectDialog_TallPaneWithTrailingBlankPadding is a
// regression test for orcha-bfypuk's review-changes-needed finding: a tmux
// pane taller than the dialog's content is padded with blank rows down to the
// pane's full height, and a fixed-size trailing scan window that counted that
// padding could push the dialog's heading (and thus Question) out of the
// window even though the dialog is still the most recent real content. This
// pads the committed fixture with far more trailing blank lines than its own
// 45-row capture, simulating a pane much taller than production's old 30-line
// capture depth, and asserts detection is unaffected.
func TestDetectClaudeSelectDialog_TallPaneWithTrailingBlankPadding(t *testing.T) {
	t.Parallel()
	tall := claudeV2251SelectUsageCreditsPane + strings.Repeat("\n", 200)
	got := DetectClaudeSelectDialog(tall)
	if got == nil {
		t.Fatal("DetectClaudeSelectDialog() = nil, want non-nil on a tall, blank-padded pane")
	}
	if got.Question != "Fable 5 now uses usage credits" {
		t.Errorf("Question = %q, want %q", got.Question, "Fable 5 now uses usage credits")
	}
	if len(got.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2; options=%+v", len(got.Options), got.Options)
	}
}

// TestDetectClaudeSelectDialog_ProductionCaptureDepth verifies detection
// survives an *undersized* trailing capture the way production's pane
// capture depth once behaved (a fixed 30-line tail from CapturePane, before
// pendingPromptCaptureLines/agentPaneCaptureLines were changed to 0 to
// capture the full visible pane instead). It slices the fixture down to its
// last 30 raw lines, exactly as the old fixed-depth capture would have, and
// asserts the Question is empty — pinning down the pre-fix bug the review
// caught — so this test documents why the capture depth was changed rather
// than re-tuned to a larger fixed number.
func TestDetectClaudeSelectDialog_ProductionCaptureDepth(t *testing.T) {
	t.Parallel()
	const oldFixedCaptureLines = 30
	raw := strings.Split(claudeV2251SelectUsageCreditsPane, "\n")
	if len(raw) <= oldFixedCaptureLines {
		t.Fatalf("fixture has %d lines, want more than %d for this regression test to be meaningful", len(raw), oldFixedCaptureLines)
	}
	truncated := strings.Join(raw[len(raw)-oldFixedCaptureLines:], "\n")

	got := DetectClaudeSelectDialog(truncated)
	if got == nil {
		t.Fatal("DetectClaudeSelectDialog() = nil on a 30-line tail; want non-nil (options/footer still fit)")
	}
	if got.Question != "" {
		t.Errorf("Question = %q, want empty: a fixed 30-line tail truncates the heading off this fixture, which is exactly why the capture depth was changed to capture the full pane instead", got.Question)
	}
}

// TestDetectClaudeSelectDialog_StaleFooterInHistoryReturnsNil is a regression
// test for orcha-bfypuk's third review round: a captured pane can contain an
// older, already-resolved select dialog (heading, options, and its own
// "Enter to confirm" footer) earlier in the scan window, followed by later
// screen content. The detector must not latch onto that historical footer —
// it must consider only the bottommost ("Enter to confirm" is only a stable
// marker for the most recent dialog state) match. Here the bottommost footer
// has no valid option block directly above it (just unrelated later content),
// so detection must return nil rather than resurrecting the stale dialog
// above it.
func TestDetectClaudeSelectDialog_StaleFooterInHistoryReturnsNil(t *testing.T) {
	t.Parallel()
	pane := "      Old dialog heading\n" +
		"\n" +
		"  ❯ Old option A\n" +
		"    Old option B\n" +
		"\n" +
		"      Enter to confirm · Esc to cancel\n" +
		"\n" +
		"  Some unrelated later screen content\n" +
		"  that is not a select dialog at all.\n" +
		"\n" +
		"      Enter to confirm · Esc to cancel\n"
	if got := DetectClaudeSelectDialog(pane); got != nil {
		t.Errorf("DetectClaudeSelectDialog() = %+v, want nil: the most recent (bottommost) footer has no valid option block above it, and the stale earlier dialog must not be mistaken for the live one", got)
	}
}

// TestDetectClaudeSelectDialog_PrefersMostRecentDialog is a companion
// regression test: when the scan window contains an older resolved dialog
// followed by a newer, distinct live dialog, detection must surface the
// newer one (matched from the bottommost footer), not the stale one above it.
func TestDetectClaudeSelectDialog_PrefersMostRecentDialog(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 40)
	pane := rule + "\n" +
		"      Old dialog heading\n" +
		"\n" +
		"  ❯ Old option A\n" +
		"    Old option B\n" +
		"\n" +
		"      Enter to confirm · Esc to cancel\n" +
		"\n" +
		rule + "\n" +
		"      New dialog heading\n" +
		"\n" +
		"    New option A\n" +
		"  ❯ New option B\n" +
		"\n" +
		"      Enter to confirm · Esc to cancel\n"
	got := DetectClaudeSelectDialog(pane)
	if got == nil {
		t.Fatal("DetectClaudeSelectDialog() = nil, want non-nil for the newer dialog")
	}
	if got.Question != "New dialog heading" {
		t.Errorf("Question = %q, want %q (must surface the newer dialog, not the stale one)", got.Question, "New dialog heading")
	}
	if len(got.Options) != 2 || got.Options[0].Label != "New option A" || got.Options[1].Label != "New option B" {
		t.Errorf("Options = %+v, want New option A/B", got.Options)
	}
}

// TestNavigationKeys verifies the exact key sequence NavigationKeys computes
// for a select-kind prompt, including the already-active option (no arrow
// keys) and error cases.
func TestNavigationKeys(t *testing.T) {
	t.Parallel()
	prompt := &PendingPrompt{
		Kind: "select",
		Options: []PromptOption{
			{Key: "switch-to-sonnet-5-and-continue", Label: "Switch to Sonnet 5 and continue", Active: true},
			{Key: "continue-with-fable-5", Label: "Continue with Fable 5", Active: false},
		},
	}

	got, err := NavigationKeys(prompt, "switch-to-sonnet-5-and-continue")
	if err != nil {
		t.Fatalf("NavigationKeys(active option): %v", err)
	}
	if want := []string{"Enter"}; !slices.Equal(got, want) {
		t.Errorf("NavigationKeys(active) = %v, want %v", got, want)
	}

	got, err = NavigationKeys(prompt, "continue-with-fable-5")
	if err != nil {
		t.Fatalf("NavigationKeys(one down): %v", err)
	}
	if want := []string{"Down", "Enter"}; !slices.Equal(got, want) {
		t.Errorf("NavigationKeys(one down) = %v, want %v", got, want)
	}

	if _, err := NavigationKeys(prompt, "not-an-option"); !errors.Is(err, ErrKeyNotInOptions) {
		t.Errorf("NavigationKeys(unknown key) err = %v, want ErrKeyNotInOptions", err)
	}

	noActive := &PendingPrompt{Options: []PromptOption{
		{Key: "a", Label: "A"},
		{Key: "b", Label: "B"},
	}}
	if _, err := NavigationKeys(noActive, "b"); !errors.Is(err, ErrNoActiveOption) {
		t.Errorf("NavigationKeys(no active) err = %v, want ErrNoActiveOption", err)
	}
}

// TestNavigationKeys_MultiStepUp verifies a multi-step upward navigation
// produces the correct repeated arrow-key count.
func TestNavigationKeys_MultiStepUp(t *testing.T) {
	t.Parallel()
	prompt := &PendingPrompt{Options: []PromptOption{
		{Key: "a", Label: "A"},
		{Key: "b", Label: "B"},
		{Key: "c", Label: "C", Active: true},
	}}
	got, err := NavigationKeys(prompt, "a")
	if err != nil {
		t.Fatalf("NavigationKeys: %v", err)
	}
	if want := []string{"Up", "Up", "Enter"}; !slices.Equal(got, want) {
		t.Errorf("NavigationKeys = %v, want %v", got, want)
	}
}
