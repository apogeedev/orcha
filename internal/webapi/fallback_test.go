package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"

	"orcha/internal/agentcfg"
	"orcha/internal/dispatch"
	"orcha/internal/tmux"
)

func TestWorkerPayloadsShowEffectiveAgent(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		labels                   []string
		runtime, model, effort   string
		requested, effectiveName string
		runtimeAgent             string
		fallback                 bool
	}{
		{
			name:    "fallback",
			labels:  []string{"role:programmer", "runtime:claude", "fallback-agent:codex-test", "model:test-model", "effort:low"},
			runtime: "codex", model: "test-model", effort: "low",
			requested: "claude", effectiveName: "codex-test", runtimeAgent: "claude", fallback: true,
		},
		{
			name:    "regular",
			labels:  []string{"role:programmer", "runtime:claude", "model:sonnet", "effort:medium"},
			runtime: "claude", model: "sonnet", effort: "medium", runtimeAgent: "claude",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := Record{ID: "orcha-a", Status: "in_progress", Assignee: "claude", Worktree: "/tmp/wt", Labels: tc.labels}
			lister := &fakeLister{inFlight: []Record{rec}, shown: map[string]Record{rec.ID: rec}}
			check := func(endpoint, runtime, model, effort, requested, fallbackFor string, fallback bool) {
				t.Helper()
				if runtime != tc.runtime || model != tc.model || effort != tc.effort || requested != tc.requested || fallbackFor != tc.requested || fallback != tc.fallback {
					t.Errorf("%s = %q/%q/%q requested=%q fallbackFor=%q fallback=%v", endpoint, runtime, model, effort, requested, fallbackFor, fallback)
				}
			}

			status, err := buildStatus(context.Background(), lister, 1, nil)
			if err != nil || len(status.Issues.InProgress) != 1 {
				t.Fatalf("buildStatus = %+v, %v", status, err)
			}
			i := status.Issues.InProgress[0]
			check("status", i.Runtime, i.Model, i.Effort, i.RequestedAgent, i.FallbackFor, i.Fallback)
			if i.RuntimeAgent != tc.runtimeAgent {
				t.Errorf("status runtimeAgent = %q, want %q", i.RuntimeAgent, tc.runtimeAgent)
			}

			windows := &fakeTmuxClient{windows: []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] orcha-a", Path: "/tmp/wt"}}}
			agents, err := buildAgents(context.Background(), windows, "orcha", lister, nil)
			if err != nil || len(agents) != 1 {
				t.Fatalf("buildAgents = %+v, %v", agents, err)
			}
			a := agents[0]
			check("agents", a.Runtime, a.Model, a.Effort, a.RequestedAgent, a.FallbackFor, a.Fallback)

			w := httptest.NewRecorder()
			IssueDetailHandler(lister, nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/issue/orcha-a", nil))
			var d IssueDetail
			if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
			check("issue", d.Runtime, d.Model, d.Effort, d.RequestedAgent, d.FallbackFor, d.Fallback)
			if d.RuntimeAgent != "claude" || d.EffectiveAgent != tc.effectiveName {
				t.Errorf("runtimeAgent=%q effectiveAgent=%q", d.RuntimeAgent, d.EffectiveAgent)
			}
		})
	}
}

// A runtime edit applies to the next run: the live worker's payloads must not
// change, and the next regular launch clears the pill.
func TestRuntimeEditKeepsLiveWorkerAgent(t *testing.T) {
	ctx := context.Background()
	reg := newRuntimeTestRegistry(t)
	for _, tc := range []struct {
		name      string
		labels    []string
		requested string // runtime: label while the first session runs
		fallback  bool
	}{
		{
			name:      "fallback",
			labels:    []string{"runtime:codex-director", "fallback-agent:claude", "launched-agent:claude"},
			requested: "codex-director", fallback: true,
		},
		{
			name:      "fallback without launch record",
			labels:    []string{"runtime:codex-director", "fallback-agent:claude"},
			requested: "codex-director", fallback: true,
		},
		{
			name:   "regular, with a stale record",
			labels: []string{"runtime:claude", "launched-agent:claude", "launched-fallback-for:codex-director"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, lister := newRuntimeTestStore(t)
			lister.Registry = reg
			card := mustCreateWebAPITestCard(t, store, "live")
			for _, l := range append([]string{"role:programmer", "model:test-model", "effort:low"}, tc.labels...) {
				if _, err := store.AddLabel(ctx, card.ID, l); err != nil {
					t.Fatal(err)
				}
			}
			status := bdd.StatusInProgress
			worktree := t.TempDir()
			if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{Status: &status, Worktree: &worktree}); err != nil {
				t.Fatal(err)
			}
			mux := newRuntimeTestMux(reg, lister)
			mux.Handle("GET /api/issue/{id}", IssueDetailHandler(lister, nil))
			mux.Handle("/api/status", StatusHandler(lister, 1, nil, nil))
			windows := &fakeTmuxClient{windows: []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] " + card.ID, Path: worktree}}}
			mux.Handle("/api/agents", AgentsHandler(windows, "orcha", lister, nil))
			get := func(path string, out any) {
				t.Helper()
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
					t.Fatalf("%s: %v: %s", path, err, w.Body)
				}
			}
			check := func(runtimeAgent, fallbackFor string, fallback bool) {
				t.Helper()
				var d IssueDetail
				var st StatusResponse
				var agents []Agent
				get("/api/issue/"+card.ID, &d)
				get("/api/status", &st)
				get("/api/agents", &agents)
				if len(st.Issues.InProgress) != 1 || len(agents) != 1 {
					t.Fatalf("status = %+v, agents = %+v", st.Issues, agents)
				}
				i, a := st.Issues.InProgress[0], agents[0]
				requested := ""
				if fallback {
					requested = runtimeAgent
				}
				want := fmt.Sprintf("claude test-model low %q %q %v", requested, fallbackFor, fallback)
				for endpoint, got := range map[string]string{
					"issue":  fmt.Sprintf("%s %s %s %q %q %v", d.Runtime, d.Model, d.Effort, d.RequestedAgent, d.FallbackFor, d.Fallback),
					"status": fmt.Sprintf("%s %s %s %q %q %v", i.Runtime, i.Model, i.Effort, i.RequestedAgent, i.FallbackFor, i.Fallback),
					"agents": fmt.Sprintf("%s %s %s %q %q %v", a.Runtime, a.Model, a.Effort, a.RequestedAgent, a.FallbackFor, a.Fallback),
				} {
					if got != want {
						t.Errorf("%s = %s, want %s", endpoint, got, want)
					}
				}
				if d.RuntimeAgent != runtimeAgent {
					t.Errorf("runtimeAgent = %q, want %q", d.RuntimeAgent, runtimeAgent)
				}
			}
			edit := func(name string) {
				t.Helper()
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"`+name+`"}`)))
				if w.Code != http.StatusOK {
					t.Fatalf("PATCH = %d: %s", w.Code, w.Body)
				}
			}

			first := "claude"
			if tc.fallback {
				first = "codex-director"
			}
			check(first, tc.requested, tc.fallback)
			edit("opencode-worker")
			check("opencode-worker", tc.requested, tc.fallback)
			edit("codex-director")
			check("codex-director", tc.requested, tc.fallback)

			// What a regular launch of claude leaves behind.
			edit("claude")
			if _, err := store.RemoveLabel(ctx, card.ID, dispatch.RuntimeOverrideLabel); err != nil {
				t.Fatal(err)
			}
			check("claude", "", false)
		})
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
