package tuipending

import (
	"testing"

	"orcha/internal/agentruntime"
)

func TestAwaitingInput(t *testing.T) {
	t.Parallel()
	permission := "Bash command\n\n  ls\n\nDo you want to proceed?\n❯ 1. Yes\n  2. No\n"
	tests := []struct {
		name    string
		runtime agentruntime.Name
		pane    string
		want    bool
	}{
		{"claude ask user question", agentruntime.Claude, askUserQuestionV2120Pane, true},
		{"claude permission", agentruntime.Claude, permission, true},
		{"claude select", agentruntime.Claude, claudeV2251SelectUsageCreditsPane, true},
		{"claude plan", agentruntime.Claude, exitPlanModeV2120Pane, true},
		{"claude idle", agentruntime.Claude, claudeV2234IdlePane, false},
		{"claude working", agentruntime.Claude, claudeV2234WorkingPane, false},
		{"codex approval", agentruntime.Codex, codexApprovalPane, true},
		{"codex idle", agentruntime.Codex, "› \n", false},
		{"opencode permission", agentruntime.Opencode, opencodePane(t, "wide_once"), true},
		{"opencode permission in a plain capture", agentruntime.Opencode, ansiEscapeRe.ReplaceAllString(opencodePane(t, "wide_once"), ""), true},
		{"opencode rejection feedback", agentruntime.Opencode, opencodePane(t, "wide_feedback_empty"), true},
		{"opencode idle", agentruntime.Opencode, opencodePane(t, "wide_idle"), false},
		{"opencode running", agentruntime.Opencode, opencodePane(t, "narrow_running"), false},
		{"unknown runtime", "", askUserQuestionV2120Pane, false},
	}
	for _, tt := range tests {
		if got := AwaitingInput(tt.runtime, tt.pane); got != tt.want {
			t.Errorf("%s: AwaitingInput() = %v, want %v", tt.name, got, tt.want)
		}
	}
}
