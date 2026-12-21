package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"orcha/internal/conversation"
	"orcha/internal/tmux"
)

// agentsQuotaMenuPane is Claude's /rate-limit-options menu at the bottom of a
// worker pane.
const agentsQuotaMenuPane = "  ⎿  You've hit your limit · resets 3pm (America/New_York)\n" +
	"     /rate-limit-options\n" +
	"\n" +
	" What do you want to do?\n" +
	"\n" +
	" ❯ 1. Stop and wait for limit to reset\n" +
	"   2. Wait here, then continue automatically at 3pm\n" +
	"   3. Add funds to continue with usage credits\n" +
	"   4. Upgrade your plan\n" +
	"\n" +
	" Enter to confirm · Esc to cancel\n"

// seedClaudeUsageLimit stores the runtime_error row the Claude transcript
// parser derives from the synthetic 429 assistant line
// ({"type":"assistant","error":"rate_limit","isApiErrorMessage":true,"apiErrorStatus":429,...}).
func seedClaudeUsageLimit(t *testing.T, store *conversation.Store, cardID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, cardID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSyntheticMessages(ctx, cardID, []conversation.MessageEvent{
		{Role: "user", PayloadJSON: `{"type":"user","message":{"role":"user","content":"hello"}}`},
		{Role: conversation.RoleRuntimeError, PayloadJSON: `{"type":"runtime_error","runtime":"claude","name":"Turn failed","code":"rate_limit","statusCode":429,"message":"You've hit your limit · resets 3pm (America/New_York)"}`},
	}); err != nil {
		t.Fatal(err)
	}
}

func getAgents(t *testing.T, tmuxClient *fakeTmuxClient, lister Lister, opts ...AgentsOption) []Agent {
	t.Helper()
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil, opts...).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("decode: %v; body = %s", err, rr.Body.String())
	}
	return agents
}

func TestAgentsQuotaStatus(t *testing.T) {
	t.Parallel()
	record := Record{ID: "orcha-123", Status: "in_progress", Assignee: "claude-1", Worktree: "/work/orcha-123", Labels: []string{"role:programmer", "runtime:claude"}}
	newTmux := func(pane string) *fakeTmuxClient {
		return &fakeTmuxClient{
			windows:  []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] orcha-123 x"}},
			captured: map[string]string{"@1": pane},
		}
	}

	t.Run("quota menu with limit record", func(t *testing.T) {
		store := openWebAPITestStore(t)
		seedClaudeUsageLimit(t, store, "orcha-123")
		agents := getAgents(t, newTmux(agentsQuotaMenuPane), &fakeLister{inFlight: []Record{record}}, WithUsageLimits(store))
		if len(agents) != 1 {
			t.Fatalf("agents = %#v", agents)
		}
		a := agents[0]
		if a.Status != "quota" || a.PendingPrompt != nil {
			t.Fatalf("status = %q, pendingPrompt = %+v; want quota and none", a.Status, a.PendingPrompt)
		}
		if a.UsageLimit == nil || a.UsageLimit.Provider != "claude" || a.UsageLimit.Message == "" {
			t.Fatalf("usageLimit = %+v, want claude", a.UsageLimit)
		}
	})

	t.Run("quota menu without store", func(t *testing.T) {
		agents := getAgents(t, newTmux(agentsQuotaMenuPane), &fakeLister{inFlight: []Record{record}})
		if len(agents) != 1 || agents[0].Status != "quota" || agents[0].PendingPrompt != nil || agents[0].UsageLimit != nil {
			t.Fatalf("agents = %#v, want quota without pendingPrompt or usageLimit", agents)
		}
	})

	t.Run("limit record with idle composer", func(t *testing.T) {
		store := openWebAPITestStore(t)
		seedClaudeUsageLimit(t, store, "orcha-123")
		agents := getAgents(t, newTmux("❯ \n"), &fakeLister{inFlight: []Record{record}}, WithUsageLimits(store))
		if len(agents) != 1 || agents[0].Status != "quota" {
			t.Fatalf("agents = %#v, want quota", agents)
		}
	})

	t.Run("finished wrap-up turn", func(t *testing.T) {
		store := openWebAPITestStore(t)
		if err := store.AppendSyntheticMessages(context.Background(), "orcha-123", []conversation.MessageEvent{
			{Role: conversation.RoleRuntimeError, PayloadJSON: `{"type":"runtime_error","runtime":"claude","name":"Usage limit reached","code":"usage_limit_wrap_up","message":"wrap up"}`},
			{Role: "tool_call", PayloadJSON: `{}`},
		}); err != nil {
			t.Fatal(err)
		}
		get := func() Agent {
			agents := getAgents(t, newTmux("❯ \n"), &fakeLister{inFlight: []Record{record}}, WithUsageLimits(store))
			if len(agents) != 1 {
				t.Fatalf("agents = %#v", agents)
			}
			return agents[0]
		}
		if a := get(); a.Status != "running" || a.UsageLimit != nil {
			t.Fatalf("still wrapping up: status = %q, usageLimit = %+v; want running and none", a.Status, a.UsageLimit)
		}
		if err := store.AppendSyntheticMessages(context.Background(), "orcha-123", []conversation.MessageEvent{
			{Role: "assistant", PayloadJSON: `{"type":"assistant","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Stopping here."}]}}`},
		}); err != nil {
			t.Fatal(err)
		}
		if a := get(); a.Status != "quota" || a.UsageLimit == nil || a.UsageLimit.Provider != "claude" {
			t.Fatalf("status = %q, usageLimit = %+v; want quota from claude", a.Status, a.UsageLimit)
		}
	})

	t.Run("permission prompt still input", func(t *testing.T) {
		store := openWebAPITestStore(t)
		seedClaudeUsageLimit(t, store, "orcha-123")
		pane := "  ⎿  You've hit your limit\n     /rate-limit-options\nDo you want to proceed?\n❯ 1. Yes\n  2. No\n"
		agents := getAgents(t, newTmux(pane), &fakeLister{inFlight: []Record{record}}, WithUsageLimits(store))
		if len(agents) != 1 || agents[0].Status != "input" || agents[0].PendingPrompt == nil {
			t.Fatalf("agents = %#v, want input with pendingPrompt", agents)
		}
	})

	t.Run("review wins", func(t *testing.T) {
		review := record
		review.Status = "awaiting_review"
		agents := getAgents(t, newTmux(agentsQuotaMenuPane), &fakeLister{inReview: []Record{review}})
		if len(agents) != 1 || agents[0].Status != "review" {
			t.Fatalf("agents = %#v, want review", agents)
		}
	})
}
