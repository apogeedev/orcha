package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"orcha/internal/conversation"
	"orcha/internal/tmux"
	"orcha/internal/trackerstore"
	"orcha/internal/tuipending"
)

type fakeTmuxClient struct {
	windows       []tmux.Window
	captured      map[string]string
	captureWindow string
	captureLines  int
}

func (f *fakeTmuxClient) ListWindows(context.Context, string) ([]tmux.Window, error) {
	return f.windows, nil
}

func (f *fakeTmuxClient) CapturePaneStyled(ctx context.Context, session, window string, lastN int) (string, error) {
	return f.CapturePane(ctx, session, window, lastN)
}

func (f *fakeTmuxClient) CapturePane(_ context.Context, _, window string, lastN int) (string, error) {
	f.captureWindow = window
	f.captureLines = lastN
	if f.captured != nil {
		if pane, ok := f.captured[window]; ok {
			return pane, nil
		}
	}
	return "", nil
}

type fakeAssignmentLoader struct {
	assignments []AgentAssignment
}

func (f fakeAssignmentLoader) Load(context.Context) ([]AgentAssignment, error) {
	return f.assignments, nil
}

func TestAgentsHandlerBuildsAgentsFromTmuxAndRecords(t *testing.T) {
	t.Parallel()
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@0", Index: 0, Name: "director"},
		{ID: "@1", Index: 1, Name: "[programmer] orcha-123 implement api"},
		{ID: "@2", Index: 2, Name: "[qa] orcha-456 review orcha-123"},
		{ID: "@3", Index: 3, Name: "[programmer] orcha-789 abandoned"},
		{ID: "@9", Index: 9, Name: "director-abc123"},
	}}
	lister := &fakeLister{
		inFlight: []Record{{ID: "orcha-123", Title: "implement api", Status: "in_progress", Assignee: "claude-1", Worktree: "/work/orcha-123", Labels: []string{"role:programmer", "runtime:claude"}}},
		inReview: []Record{{ID: "orcha-456", Title: "review orcha-123", Status: "awaiting_review", Assignee: "codex-1", Labels: []string{"role:qa", "runtime:codex"}}},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// orcha-789's window ("[programmer] orcha-789 abandoned") has no matching
	// in-flight/in-review record, so — per the label-only contract — it gets
	// no Role at all rather than falling back to the window name's bracket
	// tag.
	want := []Agent{
		{ID: "orcha-123", IssueID: "orcha-123", CardID: "orcha-123", Role: "programmer", Runtime: "claude", LaunchedRuntime: "claude", Status: "running", Window: "orcha:1"},
		{ID: "orcha-456", IssueID: "orcha-456", CardID: "orcha-456", Role: "qa", Runtime: "codex", LaunchedRuntime: "codex", Status: "review", Window: "orcha:2"},
		{ID: "orcha-789", IssueID: "orcha-789", CardID: "orcha-789", Status: "attention", Window: "orcha:3"},
	}
	if !reflect.DeepEqual(agents, want) {
		t.Fatalf("agents = %#v, want %#v", agents, want)
	}
	for _, a := range agents {
		if a.Window == "orcha:9" {
			t.Fatalf("director-abc123 window must not appear in agents listing, got %#v", a)
		}
	}
}

// TestAgentsModelAndEffortFromLabels verifies model:/effort: labels surface
// on the live-agent payload using the same resolvers as the status API.
func TestAgentsModelAndEffortFromLabels(t *testing.T) {
	t.Parallel()
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@0", Index: 0, Name: "director"},
		{ID: "@1", Index: 1, Name: "[programmer] orcha-123 implement api"},
	}}
	lister := &fakeLister{
		inFlight: []Record{{ID: "orcha-123", Title: "implement api", Status: "in_progress", Assignee: "claude-1", Worktree: "/work/orcha-123", Labels: []string{"role:programmer", "runtime:claude", "model:opus", "effort:high"}}},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if agents[0].Model != "opus" || agents[0].Effort != "high" {
		t.Errorf("got Model=%q Effort=%q, want Model=opus Effort=high", agents[0].Model, agents[0].Effort)
	}
}

// TestAgentsStaleWindowWithoutWorktreeMarkedAttention verifies that a window
// whose parsed issue ID resolves to a claimed, non-review, in-flight card
// with no stored worktree is downgraded to "attention" rather than
// "running". Per docs/WORKFLOW.md, every in-flight card except a review
// persists its worktree path; a claimed implementation card with none means
// the daemon does not consider this real recoverable work, so a lingering
// window pointing at it is stale (e.g. the card was released and reclaimed
// under a fresh assignee, or the worktree field was cleared, since the last
// time this window was spawned).
func TestAgentsStaleWindowWithoutWorktreeMarkedAttention(t *testing.T) {
	t.Parallel()
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@0", Index: 0, Name: "director"},
		{ID: "@1", Index: 1, Name: "[programmer] orcha-stale reclaimed card"},
	}}
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-stale", Title: "reclaimed card", Status: "in_progress", Assignee: "claude-2", Worktree: "", Labels: []string{"role:programmer", "runtime:claude"}},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if got := agents[0].Status; got != "attention" {
		t.Errorf("Status = %q, want attention (claimed non-review card with no worktree is stale)", got)
	}
}

// TestAgentsReviewWindowWithoutWorktreeStillRunning verifies that a review
// card — which per docs/WORKFLOW.md carries no filesystem WIP and so
// legitimately has an empty worktree — is not penalized by the stale-worktree
// check while it is still in_progress (before it moves to awaiting_review).
func TestAgentsReviewWindowWithoutWorktreeStillRunning(t *testing.T) {
	t.Parallel()
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@0", Index: 0, Name: "director"},
		{ID: "@1", Index: 1, Name: "[qa] orcha-rev1 review orcha-123"},
	}}
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-rev1", Title: "review orcha-123", Status: "in_progress", Assignee: "codex-1", Labels: []string{"role:qa", "runtime:codex", "review-of:orcha-123"}, Worktree: ""},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if got := agents[0].Status; got != "running" {
		t.Errorf("Status = %q, want running (review cards legitimately have no worktree)", got)
	}
}

// TestAgentsMismatchedWorktreeWindowMarkedAttention verifies that a window
// whose parsed issue ID resolves to a claimed, non-review, in-flight card
// with a *nonempty* stored worktree is still downgraded to "attention" when
// the window's own live pane directory (tmux.Window.Path) does not match
// that stored worktree. A nonempty worktree alone isn't proof the window is
// the one doing the work: the card could have been reclaimed into a new
// worktree while this window — whose name still parses to the same issue
// ID — is left sitting in the old directory.
func TestAgentsMismatchedWorktreeWindowMarkedAttention(t *testing.T) {
	t.Parallel()
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@0", Index: 0, Name: "director"},
		{ID: "@1", Index: 1, Name: "[programmer] orcha-mismatch stale window", Path: "/work/orcha-mismatch-old"},
	}}
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-mismatch", Title: "reclaimed card", Status: "in_progress", Assignee: "claude-3", Worktree: "/work/orcha-mismatch-new", Labels: []string{"role:programmer", "runtime:claude"}},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if got := agents[0].Status; got != "attention" {
		t.Errorf("Status = %q, want attention (window path does not match the card's stored worktree)", got)
	}
}

// TestAgentsMatchingWorktreeWindowStillRunning verifies that a window whose
// live pane directory matches the card's stored worktree is still reported
// "running" — the mismatch check in agentStatus must not false-positive on
// the legitimate case.
func TestAgentsMatchingWorktreeWindowStillRunning(t *testing.T) {
	t.Parallel()
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@0", Index: 0, Name: "director"},
		{ID: "@1", Index: 1, Name: "[programmer] orcha-match live window", Path: "/work/orcha-match"},
	}}
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-match", Title: "implement api", Status: "in_progress", Assignee: "claude-4", Worktree: "/work/orcha-match", Labels: []string{"role:programmer", "runtime:claude"}},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if got := agents[0].Status; got != "running" {
		t.Errorf("Status = %q, want running (window path matches the card's stored worktree)", got)
	}
}

// TestAgentsRoleResolvedFromLabelNotTitle verifies that buildAgents derives
// the displayed role exclusively from the card's role:<name> label per
// docs/WORKFLOW.md §11 ("Nothing is ever parsed from titles or
// descriptions"). The card's title and the tmux window name both carry a
// "[programmer]" bracket tag that disagrees with the role:qa label and with
// each other's issue-adjacent decoration; neither must influence the
// result.
func TestAgentsRoleResolvedFromLabelNotTitle(t *testing.T) {
	t.Parallel()
	tmuxClient := &fakeTmuxClient{windows: []tmux.Window{
		{ID: "@0", Index: 0, Name: "director"},
		{ID: "@1", Index: 1, Name: "[programmer] orcha-relabel implement api", Path: "/work/orcha-relabel"},
	}}
	lister := &fakeLister{
		inFlight: []Record{
			{
				ID:       "orcha-relabel",
				Title:    "[programmer] [runtime:claude] implement api",
				Status:   "in_progress",
				Assignee: "claude-5",
				Worktree: "/work/orcha-relabel",
				Labels:   []string{"role:qa", "runtime:claude"},
			},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if got := agents[0].Role; got != "qa" {
		t.Errorf("Role = %q, want qa (role: label is authoritative; title/window bracket tags are never read)", got)
	}
}

// TestAgentsPendingPromptGatedToClaudeRuntime verifies that a Claude window
// whose pane contains a permission dialog gets a PendingPrompt, while a Codex
// window with identical pane text does not.
func TestAgentsPendingPromptGatedToClaudeRuntime(t *testing.T) {
	t.Parallel()

	permPane := "Do you want to proceed?\n❯ 1. Yes\n  2. No\n"
	tmuxClient := &fakeTmuxClient{
		windows: []tmux.Window{
			{ID: "@0", Index: 0, Name: "director"},
			{ID: "@1", Index: 1, Name: "[programmer] orcha-c1 claude-task"},
			{ID: "@2", Index: 2, Name: "[qa] orcha-c2 codex-task"},
		},
		captured: map[string]string{
			"@1": permPane,
			"@2": permPane, // same pane text — should be ignored for Codex
		},
	}
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-c1", Title: "claude-task", Status: "in_progress", Assignee: "claude-1", Labels: []string{"role:programmer", "runtime:claude"}},
			{ID: "orcha-c2", Title: "codex-task", Status: "in_progress", Assignee: "codex-1", Labels: []string{"role:qa", "runtime:codex"}},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("len(agents) = %d, want 2", len(agents))
	}
	claudeAgent := agents[0]
	codexAgent := agents[1]
	if claudeAgent.Runtime != "claude" {
		t.Fatalf("agents[0].Runtime = %q, want claude", claudeAgent.Runtime)
	}
	if claudeAgent.PendingPrompt == nil {
		t.Fatal("Claude agent PendingPrompt = nil, want non-nil")
	}
	if claudeAgent.PendingPrompt.Question != "Do you want to proceed?" {
		t.Errorf("PendingPrompt.Question = %q, want %q", claudeAgent.PendingPrompt.Question, "Do you want to proceed?")
	}
	if codexAgent.Runtime != "codex" {
		t.Fatalf("agents[1].Runtime = %q, want codex", codexAgent.Runtime)
	}
	if codexAgent.PendingPrompt != nil {
		t.Errorf("Codex agent PendingPrompt = %+v, want nil", codexAgent.PendingPrompt)
	}
}

// TestAgentsPendingPromptSelectDialog verifies buildAgents (via /api/agents)
// surfaces a role agent's unnumbered Claude startup select dialog — the same
// detection precedence AgentAnswerPromptHandler already applies — so the
// dashboard's AgentPane can render and answer it, not just the answer
// endpoint.
func TestAgentsPendingPromptSelectDialog(t *testing.T) {
	t.Parallel()

	tmuxClient := &fakeTmuxClient{
		windows: []tmux.Window{
			{ID: "@0", Index: 0, Name: "director"},
			{ID: "@1", Index: 1, Name: "[programmer] orcha-c1 claude-task"},
		},
		captured: map[string]string{
			"@1": agentSelectDialogPane,
		},
	}
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-c1", Title: "claude-task", Status: "in_progress", Assignee: "claude-1", Labels: []string{"role:programmer", "runtime:claude"}},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	prompt := agents[0].PendingPrompt
	if prompt == nil {
		t.Fatal("PendingPrompt = nil, want non-nil select dialog")
	}
	if prompt.Kind != "select" {
		t.Errorf("PendingPrompt.Kind = %q, want %q", prompt.Kind, "select")
	}
	if len(prompt.Options) != 2 {
		t.Fatalf("len(Options) = %d, want 2", len(prompt.Options))
	}
	if prompt.Options[0].Key != "switch-to-sonnet-5-and-continue" || !prompt.Options[0].Active {
		t.Errorf("Options[0] = %+v, want active switch-to-sonnet-5-and-continue", prompt.Options[0])
	}
	if prompt.Options[1].Key != "continue-with-fable-5" || prompt.Options[1].Active {
		t.Errorf("Options[1] = %+v, want inactive continue-with-fable-5", prompt.Options[1])
	}
}

// fakeAgentPromptSender is a test double for AgentPromptSender.
type fakeAgentPromptSender struct {
	pane          string
	paneSequence  []string
	captures      int
	captureErr    error
	sentPrompts   []string
	sentLiterals  []string
	sentKeys      []string
	sendPromptErr error
	sendKeyErr    error
}

func (f *fakeAgentPromptSender) CapturePaneStyled(ctx context.Context, session, window string, lastN int) (string, error) {
	return f.CapturePane(ctx, session, window, lastN)
}

func (f *fakeAgentPromptSender) SendLiteral(_ context.Context, _, _, text string) error {
	f.sentLiterals = append(f.sentLiterals, text)
	return nil
}

func (f *fakeAgentPromptSender) CapturePane(_ context.Context, _, _ string, _ int) (string, error) {
	if len(f.paneSequence) > 0 {
		idx := min(f.captures, len(f.paneSequence)-1)
		f.captures++
		return f.paneSequence[idx], f.captureErr
	}
	return f.pane, f.captureErr
}

func (f *fakeAgentPromptSender) SendPrompt(_ context.Context, _, _, prompt string) error {
	if f.sendPromptErr != nil {
		return f.sendPromptErr
	}
	f.sentPrompts = append(f.sentPrompts, prompt)
	return nil
}

func (f *fakeAgentPromptSender) SendKey(_ context.Context, _, _, key string) error {
	if f.sendKeyErr != nil {
		return f.sendKeyErr
	}
	f.sentKeys = append(f.sentKeys, key)
	if key == "Down" || key == "Up" {
		f.pane = moveFakeOpencodeCursor(f.pane, key)
	}
	return nil
}

// moveFakeOpencodeCursor gives answer-handler tests a realistic pane on the
// verification capture after an arrow key is sent.
func moveFakeOpencodeCursor(pane, key string) string {
	lines := strings.Split(pane, "\n")
	var rows []int
	active := -1
	for i, line := range lines {
		visible := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "❯"))
		switch visible {
		case "Once", "Always", "Reject", "Allow once", "Allow always":
			rows = append(rows, i)
			if strings.Contains(line, "❯") {
				active = len(rows) - 1
			}
		}
	}
	if active < 0 || len(rows) == 0 {
		return pane
	}
	target := active + 1
	if key == "Up" {
		target = active - 1
	}
	if target < 0 || target >= len(rows) {
		return pane
	}
	for _, row := range rows {
		indent := lines[row][:len(lines[row])-len(strings.TrimLeft(lines[row], " \t"))]
		label := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[row]), "❯"))
		lines[row] = indent + label
	}
	row := rows[target]
	indent := lines[row][:len(lines[row])-len(strings.TrimLeft(lines[row], " \t"))]
	lines[row] = indent + "❯ " + strings.TrimSpace(lines[row])
	return strings.Join(lines, "\n")
}

func TestAgentsPendingPromptOpencode(t *testing.T) {
	t.Parallel()

	opencodePermPane := "  bash: echo hello\n❯ Once\n  Always\n  Reject\n  tab agents  ctrl+p commands"
	claudePermPane := "Do you want to proceed?\n❯ 1. Yes\n  2. No\n"

	tmuxClient := &fakeTmuxClient{
		windows: []tmux.Window{
			{ID: "@0", Index: 0, Name: "director"},
			{ID: "@1", Index: 1, Name: "[programmer] orcha-o1 opencode-task"},
			{ID: "@2", Index: 2, Name: "[programmer] orcha-c1 claude-task"},
		},
		captured: map[string]string{
			"@1": opencodePermPane,
			"@2": claudePermPane,
		},
	}
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-o1", Title: "opencode-task", Status: "in_progress", Assignee: "opencode-1", Labels: []string{"role:programmer", "runtime:opencode"}},
			{ID: "orcha-c1", Title: "claude-task", Status: "in_progress", Assignee: "claude-1", Labels: []string{"role:programmer", "runtime:claude"}},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	rr := httptest.NewRecorder()
	AgentsHandler(tmuxClient, "orcha", lister, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var agents []Agent
	if err := json.Unmarshal(rr.Body.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("len(agents) = %d, want 2", len(agents))
	}

	opencodeAgent := agents[0]
	if opencodeAgent.Runtime != "opencode" {
		t.Fatalf("agents[0].Runtime = %q, want opencode", opencodeAgent.Runtime)
	}
	if opencodeAgent.PendingPrompt == nil {
		t.Fatal("opencode agent PendingPrompt = nil, want non-nil")
	}
	if len(opencodeAgent.PendingPrompt.Options) != 3 {
		t.Fatalf("PendingPrompt has %d options, want 3", len(opencodeAgent.PendingPrompt.Options))
	}
	keys := make([]string, len(opencodeAgent.PendingPrompt.Options))
	for i, opt := range opencodeAgent.PendingPrompt.Options {
		keys[i] = opt.Key
	}
	for _, want := range []string{"once", "always", "reject"} {
		found := false
		for _, k := range keys {
			if k == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("PendingPrompt.Options missing key %q; got %v", want, keys)
		}
	}
}

// agentAnswerPromptMux builds a mux with the answer-prompt route registered
// so that r.PathValue("name") is populated in tests.
func agentAnswerPromptMux(sender AgentPromptSender, session string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("POST /api/agents/{name}/answer-prompt", AgentAnswerPromptHandler(sender, session, &AgentWindowLocks{}, nil))
	return mux
}

func TestAgentAnswerPromptHandler_Claude(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{
		pane: "Allow this tool?\n❯ 1. Yes\n  2. No\n",
	}

	body := strings.NewReader(`{"key":"1"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if len(sender.sentPrompts) != 1 || sender.sentPrompts[0] != "1" {
		t.Errorf("sentPrompts = %v, want [\"1\"]", sender.sentPrompts)
	}
	if len(sender.sentKeys) != 0 {
		t.Errorf("sentKeys = %v, want empty (Claude uses SendPrompt)", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Claude_WithPromptID(t *testing.T) {
	t.Parallel()

	pane := "Allow this tool?\n❯ 1. Yes\n  2. No\n"
	sender := &fakeAgentPromptSender{pane: pane}

	// Send with the correct prompt_id.
	p := tuipending.DetectClaude(pane)
	if p == nil {
		t.Fatal("DetectClaude returned nil")
	}
	body := strings.NewReader(`{"key":"1","prompt_id":"` + p.ID + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentAnswerPromptHandler_Claude_PromptIDMismatch(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{
		pane: "Allow this tool?\n❯ 1. Yes\n  2. No\n",
	}

	// Stale prompt_id (from a previous dialog that has since been answered).
	body := strings.NewReader(`{"key":"1","prompt_id":"stale-dialog|1,2"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 Conflict (prompt_id mismatch); body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentAnswerPromptHandler_Opencode_Once(t *testing.T) {
	t.Parallel()

	// Cursor is on "Once" (index 0). Selecting "once" requires no navigation.
	sender := &fakeAgentPromptSender{
		pane: "  bash: echo hello\n❯ Once\n  Always\n  Reject",
	}

	body := strings.NewReader(`{"key":"once"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	// No navigation needed; just Enter.
	if len(sender.sentKeys) != 1 || sender.sentKeys[0] != "Enter" {
		t.Errorf("sentKeys = %v, want [Enter]", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_Always(t *testing.T) {
	t.Parallel()

	// Cursor is on "Once" (index 0). Selecting "always" (index 1) requires 1×Down.
	sender := &fakeAgentPromptSender{
		pane: "  bash: ls /tmp\n❯ Once\n  Always\n  Reject",
	}

	body := strings.NewReader(`{"key":"always"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(sender.sentKeys, []string{"Down", "Enter"}) {
		t.Errorf("sentKeys = %v, want [Down Enter]", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_Reject(t *testing.T) {
	t.Parallel()

	// Cursor is on "Once" (index 0). Selecting "reject" (index 2) requires 2×Down.
	sender := &fakeAgentPromptSender{
		pane: "  bash: rm /tmp/x\n❯ Once\n  Always\n  Reject",
	}

	body := strings.NewReader(`{"key":"reject"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(sender.sentKeys, []string{"Down", "Down", "Enter"}) {
		t.Errorf("sentKeys = %v, want [Down Down Enter]", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_NavigateUp(t *testing.T) {
	t.Parallel()

	// Cursor is on "Reject" (index 2). Selecting "once" (index 0) requires 2×Up.
	sender := &fakeAgentPromptSender{
		pane: "  bash: cat /etc\n  Once\n  Always\n❯ Reject",
	}

	body := strings.NewReader(`{"key":"once"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(sender.sentKeys, []string{"Up", "Up", "Enter"}) {
		t.Errorf("sentKeys = %v, want [Up Up Enter]", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_WithPromptID(t *testing.T) {
	t.Parallel()

	pane := "  bash: ls\n❯ Once\n  Always\n  Reject"
	sender := &fakeAgentPromptSender{pane: pane}

	p := tuipending.DetectOpencode(pane)
	if p == nil {
		t.Fatal("DetectOpencode returned nil")
	}
	body := strings.NewReader(`{"key":"once","prompt_id":"` + p.ID + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentAnswerPromptHandler_Opencode_PromptIDMismatch(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{
		pane: "  bash: ls\n❯ Once\n  Always\n  Reject",
	}

	// Stale prompt_id from a previous dialog.
	body := strings.NewReader(`{"key":"once","prompt_id":"old-dialog|once,always,reject"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 Conflict (prompt_id mismatch); body=%s", rr.Code, rr.Body.String())
	}
	// No keys must have been sent.
	if len(sender.sentKeys) != 0 {
		t.Errorf("sentKeys = %v, want empty on mismatch", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_PromptIDRejectsContextOnlyDrift(t *testing.T) {
	t.Parallel()
	initial := "Permission A\nshell: same\n❯ Allow once\n  Allow always\n  Reject"
	prompt := tuipending.DetectOpencode(initial)
	if prompt == nil {
		t.Fatal("DetectOpencode(initial) = nil")
	}

	sender := &fakeAgentPromptSender{pane: "Permission B\nshell: same\n❯ Allow once\n  Allow always\n  Reject"}
	body := strings.NewReader(`{"key":"once","prompt_id":"` + prompt.ID + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if len(sender.sentKeys) != 0 {
		t.Errorf("sentKeys = %v, want empty on context-only drift", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_InvalidKey(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{
		pane: "  bash: echo\n❯ Once\n  Always\n  Reject",
	}

	body := strings.NewReader(`{"key":"approve"}`) // not a valid opencode key
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 Conflict; body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentAnswerPromptHandler_Opencode_DialogDriftsBeforeEnter(t *testing.T) {
	t.Parallel()
	initial := "Permission required\nshell: one\n❯ Allow once\n  Allow always\n  Reject"
	sender := &fakeAgentPromptSender{paneSequence: []string{initial, "Permission required\nshell: replacement\n  Allow once\n❯ Allow always\n  Reject"}}
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", strings.NewReader(`{"key":"always"}`))
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(sender.sentKeys, []string{"Down"}) {
		t.Errorf("sentKeys = %v, want [Down]", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_ContextOnlyDriftBeforeEnter(t *testing.T) {
	t.Parallel()
	initial := "Permission A\nshell: same\n❯ Allow once\n  Allow always\n  Reject"
	replacement := "Permission B\nshell: same\n  Allow once\n❯ Allow always\n  Reject"
	sender := &fakeAgentPromptSender{paneSequence: []string{initial, replacement}}
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", strings.NewReader(`{"key":"always"}`))
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(sender.sentKeys, []string{"Down"}) {
		t.Errorf("sentKeys = %v, want [Down]", sender.sentKeys)
	}
}

func TestAgentAnswerPromptHandler_Opencode_DialogDisappearsBeforeEnter(t *testing.T) {
	t.Parallel()
	sender := &fakeAgentPromptSender{paneSequence: []string{"Permission required\nshell: one\n❯ Allow once\n  Allow always\n  Reject", "working..."}}
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", strings.NewReader(`{"key":"always"}`))
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(sender.sentKeys, []string{"Down"}) {
		t.Errorf("sentKeys = %v, want [Down]", sender.sentKeys)
	}
}

// agentSelectDialogPane is a synthetic Claude TUI pane showing the unnumbered
// arrow-select startup chooser, cursor on the first option.
const agentSelectDialogPane = "" +
	"────────────────────────────────────────\n" +
	"      Fable 5 now uses usage credits\n" +
	"\n" +
	"      Fable 5 runs on usage credits — you have $38.43 in credits.\n" +
	"\n" +
	"  ❯ Switch to Sonnet 5 and continue\n" +
	"    Continue with Fable 5\n" +
	"\n" +
	"\n" +
	"      Enter to confirm · Esc to cancel\n"

// TestAgentAnswerPromptHandler_SelectDialog_ActiveOption verifies that role
// agents hitting the identical unnumbered startup chooser answer via
// navigation (Enter only, since the requested option is already active), and
// never via SendPrompt (which would type the option label into the composer).
func TestAgentAnswerPromptHandler_SelectDialog_ActiveOption(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{pane: agentSelectDialogPane}

	body := strings.NewReader(`{"key":"switch-to-sonnet-5-and-continue"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if got := sender.sentKeys; len(got) != 1 || got[0] != "Enter" {
		t.Errorf("sentKeys = %v, want [\"Enter\"]", got)
	}
	if len(sender.sentPrompts) != 0 {
		t.Errorf("sentPrompts = %v, want empty — select dialogs must never use SendPrompt", sender.sentPrompts)
	}
}

// TestAgentAnswerPromptHandler_SelectDialog_DownOption verifies navigating to
// the second, non-active option sends exactly ["Down", "Enter"].
func TestAgentAnswerPromptHandler_SelectDialog_DownOption(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{pane: agentSelectDialogPane}

	body := strings.NewReader(`{"key":"continue-with-fable-5"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if want := []string{"Down", "Enter"}; !slices.Equal(sender.sentKeys, want) {
		t.Errorf("sentKeys = %v, want %v", sender.sentKeys, want)
	}
	if len(sender.sentPrompts) != 0 {
		t.Errorf("sentPrompts = %v, want empty — select dialogs must never use SendPrompt", sender.sentPrompts)
	}
}

// TestAgentAnswerPromptHandler_SelectDialog_InvalidKey verifies an unknown key
// returns 409 and sends zero keys.
func TestAgentAnswerPromptHandler_SelectDialog_InvalidKey(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{pane: agentSelectDialogPane}

	body := strings.NewReader(`{"key":"not-an-option"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 Conflict; body=%s", rr.Code, rr.Body.String())
	}
	if len(sender.sentKeys) != 0 || len(sender.sentPrompts) != 0 {
		t.Errorf("expected zero keys/prompts sent, got sentKeys=%v sentPrompts=%v", sender.sentKeys, sender.sentPrompts)
	}
}

// TestAgentAnswerPromptHandler_SelectDialog_PromptIDMismatch verifies a
// mismatched prompt_id returns 409 and sends zero keys.
func TestAgentAnswerPromptHandler_SelectDialog_PromptIDMismatch(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{pane: agentSelectDialogPane}

	body := strings.NewReader(`{"key":"switch-to-sonnet-5-and-continue","prompt_id":"stale"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 Conflict; body=%s", rr.Code, rr.Body.String())
	}
	if len(sender.sentKeys) != 0 || len(sender.sentPrompts) != 0 {
		t.Errorf("expected zero keys/prompts sent, got sentKeys=%v sentPrompts=%v", sender.sentKeys, sender.sentPrompts)
	}
}

func TestAgentAnswerPromptHandler_NoPrompt(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{
		pane: "Working on task...\n✓ Done",
	}

	body := strings.NewReader(`{"key":"1"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 Conflict; body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentAnswerPromptHandler_DuplicateSubmit_NoCursor(t *testing.T) {
	t.Parallel()

	// Pane shows the dialog labels but no cursor (prompt already answered).
	sender := &fakeAgentPromptSender{
		pane: "  bash: echo\n  Once\n  Always\n  Reject",
	}

	body := strings.NewReader(`{"key":"once"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	agentAnswerPromptMux(sender, "orcha").ServeHTTP(rr, req)
	// No prompt detected at all (no cursor → DetectOpencode returns nil).
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 Conflict; body=%s", rr.Code, rr.Body.String())
	}
}

// blockingAgentPromptSender blocks CapturePane until released, allowing tests
// to simulate a request already in flight while a second one arrives.
// lockAcquired is closed by the first CapturePane call (which runs after the
// per-window lock is held), giving the test a deterministic signal to wait on.
type blockingAgentPromptSender struct {
	fakeAgentPromptSender
	captureReady chan struct{} // close to unblock CapturePane
	lockAcquired chan struct{} // closed when first CapturePane call begins
	lockOnce     sync.Once
}

func (b *blockingAgentPromptSender) CapturePane(ctx context.Context, _, _ string, _ int) (string, error) {
	b.lockOnce.Do(func() { close(b.lockAcquired) })
	select {
	case <-b.captureReady:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return b.pane, b.captureErr
}

func TestAgentAnswerPromptHandler_ConcurrentDuplicateReturns409(t *testing.T) {
	// Not parallel: blockingAgentPromptSender has shared state.

	captureReady := make(chan struct{})
	sender := &blockingAgentPromptSender{
		fakeAgentPromptSender: fakeAgentPromptSender{
			pane: "  bash: echo\n❯ Once\n  Always\n  Reject",
		},
		captureReady: captureReady,
		lockAcquired: make(chan struct{}),
	}

	mux := agentAnswerPromptMux(sender, "orcha")

	// First request: acquires the per-window lock, then blocks in CapturePane.
	firstDone := make(chan int, 1)
	go func() {
		body := strings.NewReader(`{"key":"once"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		firstDone <- rr.Code
	}()

	// Wait until the first request is inside CapturePane (lock already held).
	<-sender.lockAcquired

	// Second request must now see the lock taken and return 409 immediately.
	body := strings.NewReader(`{"key":"once"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Errorf("concurrent second request status = %d, want 409", rr.Code)
	}

	// Unblock the first request and collect its result.
	close(captureReady)
	firstCode := <-firstDone
	if firstCode != http.StatusNoContent {
		t.Errorf("first request status = %d, want 204", firstCode)
	}
}

// TestAgentAnswerPromptHandler_InFlightReleasedBetweenRequests verifies that the
// per-window in-flight lock is released after each answer so that a sequential
// second request to the same window succeeds. This tests the production wiring
// invariant: AgentAnswerPromptHandler is registered once per route (not rebuilt
// per request), so the inFlight sync.Map persists across requests and the
// defer-delete must clean up correctly or all future answers to the same window
// would get 409.
func TestAgentAnswerPromptHandler_InFlightReleasedBetweenRequests(t *testing.T) {
	t.Parallel()

	sender := &fakeAgentPromptSender{
		pane: "  bash: echo\n❯ Once\n  Always\n  Reject",
	}
	mux := agentAnswerPromptMux(sender, "orcha")

	for i := 0; i < 2; i++ {
		body := strings.NewReader(`{"key":"once"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha%3A1/answer-prompt", body)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("request %d: status = %d, want 204; body=%s", i+1, rr.Code, rr.Body.String())
		}
	}
}

func TestPaneOutputHandlerDefaultReturnsLast200Lines(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	seedConversation(t, store, "orcha-123", numberedLines(205))
	assignments := fakeAssignmentLoader{assignments: []AgentAssignment{{
		Issue:  trackerstore.IssueRef{ID: "orcha-123"},
		Window: "@1",
	}}}

	req := httptest.NewRequest(http.MethodGet, "/api/agent/orcha%3A1/output", nil)
	rr := httptest.NewRecorder()
	PaneOutputHandler(store, "orcha", "", assignments, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp PaneOutput
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Lines) != 200 {
		t.Fatalf("len(lines) = %d, want 200", len(resp.Lines))
	}
	if resp.Lines[0] != "line-006" || resp.Lines[199] != "line-205" {
		t.Fatalf("lines bounds = %q..%q, want line-006..line-205", resp.Lines[0], resp.Lines[199])
	}
}

func TestPaneOutputHandlerReturnsOffsetLimitRange(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	seedConversation(t, store, "orcha-123", "0123456789\x1b[31mred\x1b[0m\nnext")
	assignments := fakeAssignmentLoader{assignments: []AgentAssignment{{
		Issue:  trackerstore.IssueRef{ID: "orcha-123"},
		Window: "@1",
	}}}

	req := httptest.NewRequest(http.MethodGet, "/api/agent/orcha%3A1/output?offset=10&limit=12", nil)
	rr := httptest.NewRecorder()
	PaneOutputHandler(store, "orcha", "", assignments, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp PaneOutput
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(resp.Lines, []string{"red"}) {
		t.Fatalf("lines = %#v, want ANSI-stripped byte range", resp.Lines)
	}
}

func TestPaneOutputHandlerDirectorUsesDirectorConversation(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	seedConversation(t, store, conversation.DirectorCardID, "director\nline\n")

	req := httptest.NewRequest(http.MethodGet, "/api/director/output?offset=0&limit=8", nil)
	rr := httptest.NewRecorder()
	PaneOutputHandler(store, "orcha", conversation.DirectorCardID, nil, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp PaneOutput
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(resp.Lines, []string{"director"}) {
		t.Fatalf("lines = %#v, want director line", resp.Lines)
	}
}

func TestPaneOutputHandlerUnknownWindowReturnsNotFound(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	seedConversation(t, store, "orcha-123", "hello")

	req := httptest.NewRequest(http.MethodGet, "/api/agent/orcha%3A9/output", nil)
	rr := httptest.NewRecorder()
	PaneOutputHandler(store, "orcha", "", fakeAssignmentLoader{}, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

func openWebAPITestStore(t *testing.T) *conversation.Store {
	t.Helper()
	store, err := conversation.Open(t.TempDir())
	if err != nil {
		t.Fatalf("conversation.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func seedConversation(t *testing.T, store *conversation.Store, cardID, raw string) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, cardID, "", ""); err != nil {
		t.Fatalf("GetOrCreateConversation() error = %v", err)
	}
	if err := store.AppendOutput(ctx, cardID, raw, conversation.StripANSI(raw)); err != nil {
		t.Fatalf("AppendOutput() error = %v", err)
	}
}

func numberedLines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString("line-")
		b.WriteString(strconv.Itoa(1000 + i)[1:])
		b.WriteByte('\n')
	}
	return b.String()
}

func TestAgentAnswerPromptHandler_OpencodeMiniReject(t *testing.T) {
	const context = "△ Permission required\n→ Read example.txt\nPath: example.txt\n"
	const footer = "   ⇆ select  enter confirm  esc reject"
	const once = context + "\x1b[46mAllow once\x1b[49m   Allow always   Reject" + footer
	const reject = context + "Allow once   Allow always   \x1b[46mReject\x1b[49m" + footer
	const heading = "→ Read example.txt\n△ Reject permission\nTell OpenCode what to do differently\n"
	const feedback = heading + "Tell OpenCode what to do differently    enter confirm  esc cancel"
	const reason = "Use the fixture summary instead;"
	const longReason = "The first rows are outside the viewport. " + reason
	const wrapped = heading + "Use the fix\nture summary\ninstead;\nenter confirm  esc cancel"
	const centered = heading + "Use the fix\nture summary     enter confirm  esc cancel\ninstead;"
	menu := tuipending.DetectOpencode(once)
	form := tuipending.DetectOpencode(feedback)
	if menu == nil || form == nil {
		t.Fatalf("invalid fixtures: menu=%+v form=%+v", menu, form)
	}

	for _, tc := range []struct {
		name     string
		reason   string
		panes    []string
		id       string
		key      string
		wantCode int
		keys     []string
		literals []string
	}{
		{"select reject", reason, []string{once, once, once, reject}, menu.ID, "reject", 204, []string{"Right", "Right", "Enter"}, nil},
		{"menu replaced", reason, []string{once, once, strings.ReplaceAll(reject, "example.txt", "other.txt")}, menu.ID, "reject", 409, []string{"Right", "Right"}, nil},
		{"stale menu on feedback screen", reason, []string{feedback}, menu.ID, "reject", 409, nil, nil},
		{"wait for feedback", reason, []string{feedback, feedback, feedback, wrapped}, form.ID, "confirm-reject", 204, []string{"Enter"}, []string{reason}},
		{"wait for feedback with centered hotkeys", reason, []string{feedback, feedback, feedback, centered}, form.ID, "confirm-reject", 204, []string{"Enter"}, []string{reason}},
		{"retry wrapped feedback", reason, []string{wrapped}, form.ID, "confirm-reject", 204, []string{"Enter"}, nil},
		{"different feedback already typed", reason, []string{strings.Replace(wrapped, "instead;", "instead", 1)}, form.ID, "confirm-reject", 409, nil, nil},
		{"literal not rendered as requested", reason, []string{feedback, feedback, strings.Replace(wrapped, "instead;", "instead", 1)}, form.ID, "confirm-reject", 409, nil, []string{reason}},
		{"feedback dismissed before confirm", reason, []string{feedback, feedback, once}, form.ID, "confirm-reject", 409, nil, []string{reason}},
		{"new content below centered hotkeys", reason, []string{feedback, feedback, centered + "\n\n  BUILD   ctrl+p cmd"}, form.ID, "confirm-reject", 409, nil, []string{reason}},
		{"wait for clipped feedback", longReason, []string{feedback, feedback, wrapped}, form.ID, "confirm-reject", 204, []string{"Enter"}, []string{longReason}},
		{"retry clipped feedback", longReason, []string{wrapped, wrapped, wrapped, feedback, wrapped}, form.ID, "confirm-reject", 204, []string{"Home", "C-k", "Enter"}, []string{longReason}},
		{"retry clipped feedback with centered hotkeys", longReason, []string{centered, centered, centered, feedback, centered}, form.ID, "confirm-reject", 204, []string{"Home", "C-k", "Enter"}, []string{longReason}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeAgentPromptSender{paneSequence: tc.panes}
			body, err := json.Marshal(map[string]string{"key": tc.key, "prompt_id": tc.id, "reason": tc.reason})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/agents/orcha:1/answer-prompt", strings.NewReader(string(body)))
			agentAnswerPromptMux(sender, "orcha").ServeHTTP(rec, request)
			if rec.Code != tc.wantCode || !slices.Equal(sender.sentKeys, tc.keys) || !slices.Equal(sender.sentLiterals, tc.literals) {
				t.Errorf("got status %d, keys %v, literals %v, response %s", rec.Code, sender.sentKeys, sender.sentLiterals, rec.Body)
			}
		})
	}
}

func TestAgentAnswerPromptHandler_OpencodeMiniAlways(t *testing.T) {
	const request = "→ Read example.txt\n△ Always allow\nThis will allow the following patterns until OpenCode is restarted.\n- example.txt\n"
	const footer = "   ⇆ select  enter confirm  esc cancel"
	const confirm = request + "  \x1b[46mConfirm\x1b[49m   Cancel" + footer
	const cancel = request + "  Confirm   \x1b[46mCancel\x1b[49m" + footer
	const menu = "△ Permission required\n→ Read example.txt\nPath: example.txt\n  Allow once   Allow always   Reject   ⇆ select  enter confirm  esc reject"
	form := tuipending.DetectOpencode(confirm)
	initial := tuipending.DetectOpencode(menu)
	if form == nil || initial == nil {
		t.Fatalf("invalid fixtures: form=%+v menu=%+v", form, initial)
	}

	for _, tc := range []struct {
		name    string
		panes   []string
		id, key string
		status  int
		keys    []string
	}{
		{"confirm", []string{cancel, cancel, cancel, confirm}, form.ID, "confirm-always", 204, []string{"Left", "Enter"}},
		{"cancel", []string{confirm, confirm, cancel}, form.ID, "cancel-always", 204, []string{"Right", "Enter"}},
		{"stale menu ID", []string{confirm}, initial.ID, "confirm-always", 409, nil},
		{"missing ID", []string{confirm}, "", "confirm-always", 400, nil},
		{"unknown highlight", []string{confirm, request + "  Confirm   Cancel" + footer}, form.ID, "cancel-always", 409, nil},
		{"replaced pattern", []string{cancel, cancel, strings.Replace(confirm, "- example.txt", "- other.txt", 1)}, form.ID, "confirm-always", 409, []string{"Left"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeAgentPromptSender{paneSequence: tc.panes}
			body, err := json.Marshal(map[string]string{"key": tc.key, "prompt_id": tc.id})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha:1/answer-prompt", strings.NewReader(string(body)))
			agentAnswerPromptMux(sender, "orcha").ServeHTTP(rec, req)
			if rec.Code != tc.status || !slices.Equal(sender.sentKeys, tc.keys) || len(sender.sentLiterals) != 0 || len(sender.sentPrompts) != 0 {
				t.Errorf("status %d, keys %v, literals %v, prompts %v, response %s", rec.Code, sender.sentKeys, sender.sentLiterals, sender.sentPrompts, rec.Body)
			}
		})
	}
}
