package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apogeedev/bdd"

	"orcha/internal/agentcfg"
	"orcha/internal/tmux"
)

// /api/agents reports, and detects prompts for, the family of the agent the
// dispatcher launched, not the family a runtime: name happens to start with.
func TestAgentsRuntimeFollowsLaunchedAgent(t *testing.T) {
	reg, err := agentcfg.NewRegistry([]agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude},
		{Name: "codex-test", Family: agentcfg.FamilyCodex},
	}, "claude")
	if err != nil {
		t.Fatal(err)
	}
	const permissionDialog = "Do you want to proceed?\n❯ 1. Yes\n  2. No\n"

	for _, tc := range []struct {
		name       string
		labels     []string
		want       string
		wantPrompt bool
	}{
		{"unconfigured runtime with record", []string{"runtime:codex-x", "launched-agent:claude"}, "claude", true},
		{"unconfigured runtime without record", []string{"runtime:codex-x"}, "claude", true},
		{"record no longer configured", []string{"runtime:codex-x", "launched-agent:codex-gone"}, "claude", true},
		{"stale record beats configured runtime", []string{"runtime:codex-test", "launched-agent:codex-gone"}, "claude", true},
		{"stale record beats configured fallback", []string{"runtime:claude", "fallback-agent:codex-test", "launched-agent:codex-gone"}, "claude", true},
		{"no runtime label", nil, "claude", true},
		{"launched agent", []string{"runtime:codex", "launched-agent:codex-test"}, "codex", false},
		{"record wins over runtime", []string{"runtime:claude", "launched-agent:codex-test"}, "codex", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, lister := newRuntimeTestStore(t)
			lister.Registry = reg
			card := mustCreateWebAPITestCard(t, store, "live")
			for _, l := range tc.labels {
				if _, err := store.AddLabel(ctx, card.ID, l); err != nil {
					t.Fatal(err)
				}
			}
			status, worktree := bdd.StatusInProgress, t.TempDir()
			if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{Status: &status, Worktree: &worktree}); err != nil {
				t.Fatal(err)
			}
			windows := &fakeTmuxClient{
				windows:  []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] " + card.ID, Path: worktree}},
				captured: map[string]string{"@1": permissionDialog},
			}

			w := httptest.NewRecorder()
			AgentsHandler(windows, "orcha", lister, nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
			var agents []Agent
			if err := json.Unmarshal(w.Body.Bytes(), &agents); err != nil || len(agents) != 1 {
				t.Fatalf("agents: %v: %s", err, w.Body)
			}
			if got := agents[0].Runtime; got != tc.want {
				t.Errorf("runtime = %q, want %q", got, tc.want)
			}
			if got := agents[0].PendingPrompt != nil; got != tc.wantPrompt {
				t.Errorf("pendingPrompt present = %v, want %v", got, tc.wantPrompt)
			}
		})
	}
}
