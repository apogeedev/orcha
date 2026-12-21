package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"orcha/internal/tmux"
)

func TestCardPillFields(t *testing.T) {
	for _, tt := range []struct {
		name   string
		labels []string
		want   string
	}{
		{
			name: "present",
			labels: []string{
				"launched-agent:codex-reviewer", "override-max-rounds:15",
				"runtime:opencode", "model:openrouter/provider/example-model", "effort:high", "human",
			},
			want: `{"launchedAgent":"codex-reviewer","maxRoundsOverride":15,"model":"openrouter/provider/example-model","human":true}`,
		},
		{name: "absent", want: `{}`},
		{name: "non-numeric", labels: []string{"override-max-rounds:lots", "launched-agent:"}, want: `{}`},
		{name: "zero", labels: []string{"override-max-rounds:0"}, want: `{}`},
		{name: "negative", labels: []string{"override-max-rounds:-1"}, want: `{}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record := Record{ID: "orcha-example", Status: "in_progress", Labels: tt.labels}
			lister := &fakeLister{
				inFlight: []Record{record},
				shown:    map[string]Record{record.ID: record},
			}
			tmuxClient := &fakeTmuxClient{windows: []tmux.Window{{Index: 1, CardID: record.ID}}}
			status := serveStatus(t, lister, 1)
			issue := httptest.NewRecorder()
			IssueDetailHandler(lister, nil).ServeHTTP(issue,
				httptest.NewRequest(http.MethodGet, "/api/issue/"+record.ID, nil))
			agents := httptest.NewRecorder()
			AgentsHandler(tmuxClient, "example", lister, nil).ServeHTTP(agents,
				httptest.NewRequest(http.MethodGet, "/api/agents", nil))

			for name, response := range map[string]*httptest.ResponseRecorder{
				"status": status, "issue": issue, "agents": agents,
			} {
				t.Run(name, func(t *testing.T) {
					if response.Code != http.StatusOK {
						t.Fatalf("status = %d, body = %s", response.Code, response.Body)
					}
					var raw json.RawMessage = response.Body.Bytes()
					switch name {
					case "status":
						var body struct {
							Issues struct{ InProgress []json.RawMessage }
						}
						if err := json.Unmarshal(raw, &body); err != nil || len(body.Issues.InProgress) != 1 {
							t.Fatalf("expected one in-progress card: %s (%v)", raw, err)
						}
						raw = body.Issues.InProgress[0]
					case "agents":
						var body []json.RawMessage
						if err := json.Unmarshal(raw, &body); err != nil || len(body) != 1 {
							t.Fatalf("expected one agent: %s (%v)", raw, err)
						}
						raw = body[0]
					}
					var got, want map[string]any
					if err := json.Unmarshal(raw, &got); err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
						t.Fatal(err)
					}
					for _, key := range []string{"launchedAgent", "maxRoundsOverride", "model", "human"} {
						if value, ok := got[key]; value != want[key] || (ok && want[key] == nil) {
							t.Errorf("%s = %v (present: %t), want %v", key, value, ok, want[key])
						}
					}
					if name == "agents" && tt.name == "present" {
						if got["launchedRuntime"] != "opencode" || got["runtime"] != "codex" {
							t.Errorf("launched runtime = %v, live runtime = %v, want opencode and codex", got["launchedRuntime"], got["runtime"])
						}
					}
				})
			}
		})
	}
}
