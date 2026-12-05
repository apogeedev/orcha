package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"orcha/internal/tmux"
)

func TestWorkerPayloadsShowEffectiveAgent(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		labels                   []string
		runtime, model, effort   string
		requested, effectiveName string
		fallback                 bool
	}{
		{
			name:    "fallback",
			labels:  []string{"role:programmer", "runtime:claude", "fallback-agent:codex-test", "model:test-model", "effort:low"},
			runtime: "codex", model: "test-model", effort: "low",
			requested: "claude", effectiveName: "codex-test", fallback: true,
		},
		{
			name:    "regular",
			labels:  []string{"role:programmer", "runtime:claude", "model:sonnet", "effort:medium"},
			runtime: "claude", model: "sonnet", effort: "medium",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := Record{ID: "orcha-a", Status: "in_progress", Assignee: "claude", Worktree: "/tmp/wt", Labels: tc.labels}
			lister := &fakeLister{inFlight: []Record{rec}, shown: map[string]Record{rec.ID: rec}}
			check := func(endpoint, runtime, model, effort, requested string, fallback bool) {
				t.Helper()
				if runtime != tc.runtime || model != tc.model || effort != tc.effort || requested != tc.requested || fallback != tc.fallback {
					t.Errorf("%s = %q/%q/%q requested=%q fallback=%v", endpoint, runtime, model, effort, requested, fallback)
				}
			}

			status, err := buildStatus(context.Background(), lister, 1, nil)
			if err != nil || len(status.Issues.InProgress) != 1 {
				t.Fatalf("buildStatus = %+v, %v", status, err)
			}
			i := status.Issues.InProgress[0]
			check("status", i.Runtime, i.Model, i.Effort, i.RequestedAgent, i.Fallback)

			windows := &fakeTmuxClient{windows: []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] orcha-a", Path: "/tmp/wt"}}}
			agents, err := buildAgents(context.Background(), windows, "orcha", lister)
			if err != nil || len(agents) != 1 {
				t.Fatalf("buildAgents = %+v, %v", agents, err)
			}
			a := agents[0]
			check("agents", a.Runtime, a.Model, a.Effort, a.RequestedAgent, a.Fallback)

			w := httptest.NewRecorder()
			IssueDetailHandler(lister, nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/issue/orcha-a", nil))
			var d IssueDetail
			if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
			check("issue", d.Runtime, d.Model, d.Effort, d.RequestedAgent, d.Fallback)
			if d.RuntimeAgent != "claude" || d.EffectiveAgent != tc.effectiveName {
				t.Errorf("runtimeAgent=%q effectiveAgent=%q", d.RuntimeAgent, d.EffectiveAgent)
			}
		})
	}
}
