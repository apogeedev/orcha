package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"

	"orcha/internal/agentcfg"
	"orcha/internal/tmux"
)

func TestAgentOverrideKeepsLiveFallbackInWorkerPayloads(t *testing.T) {
	ctx := context.Background()
	reg := newRuntimeTestRegistry(t)
	store, lister := newRuntimeTestStore(t)
	lister.Registry = reg
	worktree := t.TempDir()
	card, err := store.CreateCard(ctx, bdd.CreateCard{
		Title: "live", Type: bdd.CardTypeTask,
		Labels: []string{"role:programmer", "runtime:claude", "launched-agent:claude", "model:test-model",
			"effort:low", "fallback-agent:claude", "launched-fallback-for:codex-director"},
	})
	if err != nil {
		t.Fatal(err)
	}
	status := bdd.StatusInProgress
	if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{Status: &status, Worktree: &worktree}); err != nil {
		t.Fatal(err)
	}
	mux := newRuntimeTestMux(reg, lister)
	windows := &fakeTmuxClient{windows: []tmux.Window{{ID: "@1", Index: 1, CardID: card.ID, Path: worktree}}}
	for _, override := range []string{"opencode-worker", "codex-director", ""} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"agent":"`+override+`"}`)))
		var detail IssueDetail
		if err := json.Unmarshal(w.Body.Bytes(), &detail); w.Code != http.StatusOK || err != nil {
			t.Fatalf("PATCH = %d: %s (%v)", w.Code, w.Body, err)
		}
		st, err := buildStatus(ctx, lister, 1, nil)
		if err != nil || len(st.Issues.InProgress) != 1 {
			t.Fatalf("buildStatus = %+v, %v", st, err)
		}
		agents, err := buildAgents(ctx, windows, "orcha", lister, nil)
		if err != nil || len(agents) != 1 {
			t.Fatalf("buildAgents = %+v, %v", agents, err)
		}
		check := func(endpoint, runtime, model, effort, agentOverride, fallbackFor string, fallback bool) {
			t.Helper()
			if runtime != "claude" || model != "test-model" || effort != "low" || agentOverride != override ||
				!fallback || fallbackFor != "codex-director" {
				t.Errorf("%s = %q/%q/%q override=%q fallback=%v fallbackFor=%q", endpoint, runtime, model, effort, agentOverride, fallback, fallbackFor)
			}
		}
		i, a := st.Issues.InProgress[0], agents[0]
		check("issue", detail.Runtime, detail.Model, detail.Effort, detail.AgentOverride, detail.FallbackFor, detail.Fallback)
		check("status", i.Runtime, i.Model, i.Effort, i.AgentOverride, i.FallbackFor, i.Fallback)
		check("agents", a.Runtime, a.Model, a.Effort, a.AgentOverride, a.FallbackFor, a.Fallback)
	}
}

// The family comes from the configured agent, not only from its name.
func TestAgentRuntimeUsesRegistry(t *testing.T) {
	reg, err := agentcfg.NewRegistry([]agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude},
		{Name: "codex-test", Family: agentcfg.FamilyCodex},
		{Name: "claude-alias", Family: agentcfg.FamilyCodex},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	lister := &StoreLister{Registry: reg}
	for name, want := range map[string]string{"codex-test": "codex", "claude-alias": "codex", "opencode-gone": "opencode", "": ""} {
		if got := agentRuntime(lister, name); got != want {
			t.Errorf("agentRuntime(%q) = %q, want %q", name, got, want)
		}
	}
}
