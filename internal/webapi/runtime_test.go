package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"

	"orcha/internal/agentcfg"
	"orcha/internal/trackerstore"
)

func newRuntimeTestRegistry(t *testing.T) *agentcfg.Registry {
	t.Helper()
	agents := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
		{Name: "codex-director", Family: agentcfg.FamilyCodex, Model: "gpt-6-sol", Effort: "medium"},
		{Name: "opencode-worker", Family: agentcfg.FamilyOpencode, Model: "qwen3", Effort: "high", ReviewerName: "claude"},
	}
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	return reg
}

func newRuntimeTestStore(t *testing.T) (*trackerstore.Store, *StoreLister) {
	t.Helper()
	store := newWebAPITestTrackerStore(t)
	lister := &StoreLister{Store: store}
	return store, lister
}

func newRuntimeTestMux(reg *agentcfg.Registry, lister *StoreLister) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("PATCH /api/issue/{id}", IssueRuntimeHandler(reg, lister, nil))
	return mux
}

func getCardLabels(t *testing.T, store *trackerstore.Store, id string) []string {
	t.Helper()
	card, err := store.GetCard(context.Background(), id)
	if err != nil {
		t.Fatalf("GetCard(%s): %v", id, err)
	}
	return card.Labels
}

func TestRuntimesHandler_UnfilteredAllFamilies(t *testing.T) {
	t.Parallel()
	h := RuntimesHandler(newRuntimeTestRegistry(t), nil)
	req := httptest.NewRequest(http.MethodGet, "/api/runtimes", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var got []runtimeConfigJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	byName := make(map[string]runtimeConfigJSON, len(got))
	for _, c := range got {
		byName[c.Name] = c
	}
	// The OpenCode family must NOT be filtered out: worker cards run it.
	want := map[string]runtimeConfigJSON{
		"claude":          {Name: "claude", Runtime: "claude", Model: "sonnet", Effort: "medium"},
		"codex-director":  {Name: "codex-director", Runtime: "codex", Model: "gpt-6-sol", Effort: "medium"},
		"opencode-worker": {Name: "opencode-worker", Runtime: "opencode", Model: "qwen3", Effort: "high"},
	}
	if len(got) != len(want) {
		t.Fatalf("runtimes = %+v, want exactly %d entries", got, len(want))
	}
	for name, w := range want {
		if got := byName[name]; got != w {
			t.Errorf("entry %s = %+v, want %+v", name, got, w)
		}
	}
}

func TestIssueRuntimeHandlerSetsAndClearsAgent(t *testing.T) {
	t.Parallel()
	for _, review := range []bool{false, true} {
		name := "implementation"
		if review {
			name = "review"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, lister := newRuntimeTestStore(t)
			preserved := []string{"runtime:claude", "launched-agent:claude", "model:sonnet", "effort:high",
				"fallback-agent:claude", "launched-fallback-for:codex-director"}
			if review {
				preserved = append(preserved, "review-of:orcha-original")
			}
			card, err := store.CreateCard(ctx, bdd.CreateCard{
				Title: "card", Type: bdd.CardTypeTask,
				Labels: append(slices.Clone(preserved), " Agent:CLAUDE ", "agent:codex-director"),
			})
			if err != nil {
				t.Fatal(err)
			}
			mux := newRuntimeTestMux(newRuntimeTestRegistry(t), lister)
			for _, tc := range []struct {
				body, want string
			}{
				{`{"agent":" Codex-Director "}`, "codex-director"},
				{`{"agent":"codex-director"}`, "codex-director"},
				{`{"agent":""}`, ""},
			} {
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(tc.body)))
				var got IssueDetail
				if err := json.Unmarshal(rr.Body.Bytes(), &got); rr.Code != http.StatusOK || err != nil {
					t.Fatalf("PATCH %s = %d: %s (%v)", tc.body, rr.Code, rr.Body, err)
				}
				if got.AgentOverride != tc.want || got.Runtime != "claude" || !got.Fallback || got.FallbackFor != "codex-director" {
					t.Fatalf("PATCH %s returned %+v", tc.body, got)
				}
				want := slices.Clone(preserved)
				if tc.want != "" {
					want = append(want, "agent:"+tc.want)
				}
				slices.Sort(want)
				if labels := getCardLabels(t, store, card.ID); !slices.Equal(labels, want) {
					t.Fatalf("PATCH %s labels = %v, want %v", tc.body, labels, want)
				}
			}
		})
	}
}

func TestIssueRuntimeHandlerRejectsInvalidEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, lister := newRuntimeTestStore(t)
	mux := newRuntimeTestMux(newRuntimeTestRegistry(t), lister)
	card := mustCreateWebAPITestCard(t, store, "open")
	closed := mustCreateWebAPITestCard(t, store, "closed")
	if _, err := store.CloseCard(ctx, closed.ID, "test", "finished"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, body string
		want     int
	}{
		{card.ID, `{"agent":"unknown"}`, http.StatusBadRequest},
		{card.ID, `{"runtime":"claude"}`, http.StatusBadRequest},
		{card.ID, `{"agent":null}`, http.StatusBadRequest},
		{card.ID, `{"agent":`, http.StatusBadRequest},
		{closed.ID, `{"agent":""}`, http.StatusConflict},
		{"orcha-missing", `{"agent":"claude"}`, http.StatusNotFound},
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPatch, "/api/issue/"+tc.id, strings.NewReader(tc.body)))
		if rr.Code != tc.want {
			t.Errorf("PATCH %s %s = %d, want %d: %s", tc.id, tc.body, rr.Code, tc.want, rr.Body)
		}
	}
	for _, id := range []string{card.ID, closed.ID} {
		if labels := getCardLabels(t, store, id); len(labels) != 0 {
			t.Errorf("rejected edit changed %s labels to %v", id, labels)
		}
	}
}
