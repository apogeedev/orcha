package webapi

import (
	"context"
	"os"
	"testing"

	"orcha/internal/tmux"
)

func TestBuildAgentsInputStatus(t *testing.T) {
	t.Parallel()
	auq, err := os.ReadFile("../tuipending/testdata/askuserquestion_v2.1.220_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, runtime, pane, cardStatus, want string
	}{
		{"dialog", "claude", string(auq), "in_progress", "input"},
		{"no dialog", "claude", "working\n", "in_progress", "running"},
		{"review wins", "claude", string(auq), "awaiting_review", "review"},
		{"opencode permission", "opencode", opencodePane(t, "narrow_two_once"), "in_progress", "input"},
		{"opencode feedback", "opencode", opencodePane(t, "wide_feedback_empty"), "in_progress", "input"},
		{"opencode idle", "opencode", opencodePane(t, "wide_idle"), "in_progress", "running"},
		{"opencode running", "opencode", opencodePane(t, "wide_running"), "in_progress", "running"},
		{"opencode quoted dialog", "opencode", opencodePane(t, "wide_quoted"), "in_progress", "running"},
	} {
		tmuxClient := &fakeTmuxClient{
			windows:  []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] orcha-123 x"}},
			captured: map[string]string{"@1": tt.pane},
		}
		record := Record{ID: "orcha-123", Status: tt.cardStatus, Assignee: tt.runtime + "-1", Worktree: "/work/orcha-123", Labels: []string{"role:programmer", "runtime:" + tt.runtime}}
		lister := &fakeLister{inFlight: []Record{record}}
		agents, err := buildAgents(context.Background(), tmuxClient, "orcha", lister, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(agents) != 1 || agents[0].Status != tt.want {
			t.Errorf("%s: agents = %#v, want status %q", tt.name, agents, tt.want)
		}
	}
}
