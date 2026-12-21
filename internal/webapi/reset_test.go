package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"orcha/internal/dispatch"
	"orcha/internal/tmux"

	"github.com/apogeedev/bdd"
)

type testAgentResetter struct {
	targets map[string]string
	request func(id, target string) error
}

func (s testAgentResetter) AgentResetTargets(context.Context) map[string]string {
	return s.targets
}

func (s testAgentResetter) RequestAgentReset(_ context.Context, id, target string) error {
	return s.request(id, target)
}

func TestAgentResetHandler(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		err  error
		want int
	}{
		{"accepted", `{"target":"opaque"}`, nil, http.StatusAccepted},
		{"unknown card", `{"target":"opaque"}`, bdd.ErrNotFound, http.StatusNotFound},
		{"stale or duplicate", `{"target":"opaque"}`, dispatch.ErrResetConflict, http.StatusConflict},
		{"persistence failure", `{"target":"opaque"}`, errors.New("write failed"), http.StatusInternalServerError},
		{"missing target", `{}`, nil, http.StatusBadRequest},
		{"extra JSON", `{"target":"opaque"} {}`, nil, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			resetter := testAgentResetter{request: func(id, target string) error {
				calls++
				if id != "test-card" || target != "opaque" {
					t.Errorf("dispatcher called with %q, %q", id, target)
				}
				return tc.err
			}}
			mux := http.NewServeMux()
			mux.Handle("POST /api/issue/{id}/reset-agent", AgentResetHandler(resetter, nil))
			resp := httptest.NewRecorder()
			mux.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/issue/test-card/reset-agent", strings.NewReader(tc.body)))
			if resp.Code != tc.want || (calls == 0) != (tc.want == http.StatusBadRequest) {
				t.Fatalf("response = %d %s, dispatcher calls = %d", resp.Code, resp.Body, calls)
			}
			if tc.want != http.StatusAccepted {
				var errBody struct{ Error string }
				if err := json.Unmarshal(resp.Body.Bytes(), &errBody); err != nil || errBody.Error == "" {
					t.Fatalf("expected error for inline display: %s", resp.Body)
				}
			}
		})
	}
}

func TestAgentsFeedAttachesResetTargetToBoundCard(t *testing.T) {
	_, lister := newRuntimeTestStore(t)
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@1", Index: 2, Instance: "instance-a", CardID: "test-review", Name: "[reviewer] test-other"},
		{ID: "@2", Index: 3, Instance: "instance-b", CardID: "test-other", Name: "[programmer] test-other"},
	}}
	resetter := testAgentResetter{targets: map[string]string{"instance-a": "opaque"}}
	resp := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "test", lister, nil, WithAgentResets(resetter)).
		ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	var feed []Agent
	if err := json.Unmarshal(resp.Body.Bytes(), &feed); err != nil || len(feed) != 2 {
		t.Fatalf("agents feed: %v %s", err, resp.Body)
	}
	if feed[0].CardID != "test-review" || feed[0].ResetTarget != "opaque" || feed[1].ResetTarget != "" {
		t.Fatalf("unexpected targets in feed: %s", resp.Body)
	}
	var payload []map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if _, present := payload[1]["resetTarget"]; present {
		t.Fatal("ineligible agent has a reset field")
	}
}
