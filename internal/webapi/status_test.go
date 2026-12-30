package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/apogeedev/bdd"
	_ "modernc.org/sqlite"

	"orcha/internal/dispatch"
	"orcha/internal/trackerstore"
)

// newWebAPITestTrackerStore creates a fresh bdd workspace under a temp dir
// and returns a Store over it. Everything runs in-process through the bdd Go
// library — no bd or bdd subprocess is ever spawned.
func newWebAPITestTrackerStore(t *testing.T) *trackerstore.Store {
	t.Helper()
	dir := t.TempDir()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: dir, Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	store := trackerstore.NewWithDB(db)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func mustCreateWebAPITestCard(t *testing.T, store *trackerstore.Store, title string) *bdd.Card {
	t.Helper()
	card, err := store.CreateCard(context.Background(), bdd.CreateCard{
		Title:     title,
		Type:      bdd.CardTypeTask,
		CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateCard(%q) error = %v", title, err)
	}
	return card
}

type fakeLister struct {
	ready, inFlight, inReview, closed []Record
	shown                             map[string]Record
	err                               error
}

func (f *fakeLister) Ready(context.Context) ([]Record, error) { return f.ready, f.err }
func (f *fakeLister) InFlight(context.Context) ([]Record, error) {
	return f.inFlight, f.err
}
func (f *fakeLister) AwaitingReview(context.Context) ([]Record, error) {
	return f.inReview, f.err
}
func (f *fakeLister) Closed(context.Context) ([]Record, error) { return f.closed, f.err }
func (f *fakeLister) Show(_ context.Context, id string) (Record, error) {
	if f.err != nil {
		return Record{}, f.err
	}
	if r, ok := f.shown[id]; ok {
		return r, nil
	}
	return Record{}, fmt.Errorf("not found: %s", id)
}

func TestStatusHandler_ParsesAndCounts(t *testing.T) {
	t.Parallel()
	lister := &fakeReviewRoundLister{
		fakeLister: fakeLister{
			ready: []Record{
				{ID: "orcha-1", Title: "feature one", Status: "open", Labels: []string{"role:programmer"}},
				{ID: "orcha-2", Title: "feature two", Status: "open", Labels: []string{"role:programmer", "runtime:codex"}},
			},
			inFlight: []Record{
				{ID: "orcha-3", Title: "verify dispatch", Status: "in_progress", Labels: []string{"role:qa"}},
			},
			inReview: []Record{
				{ID: "orcha-4", Title: "review orcha-3", Labels: []string{"role:programmer", "runtime:claude"}},
			},
			closed: []Record{
				// orcha-old was closed first but has the newest UpdatedAt (e.g.
				// from a note appended after closing). Sorting by ClosedAt should
				// still surface orcha-new first.
				{
					ID:        "orcha-old",
					Title:     "[programmer] old",
					UpdatedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
					ClosedAt:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				},
				{
					ID:        "orcha-new",
					Title:     "[programmer] new",
					UpdatedAt: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
					ClosedAt:  time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
				},
			},
		},
		rounds: map[string]int{"orcha-4": 2},
	}

	rr := serveStatus(t, lister, 4)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("content-type = %q", got)
	}

	var resp StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	wantStats := Stats{Ready: 2, InFlight: 1, MaxActive: 4, Completed: 2}
	if resp.Stats != wantStats {
		t.Errorf("stats = %+v, want %+v", resp.Stats, wantStats)
	}
	if got := resp.Issues.Ready[1]; got.Runtime != "codex" || got.Role != "programmer" {
		t.Errorf("ready[1] = %+v, want role=programmer runtime=codex", got)
	}
	if got := resp.Issues.InReview[0]; got.Round != 2 || got.Runtime != "claude" {
		t.Errorf("inReview[0] = %+v, want round=2 runtime=claude", got)
	}
	if resp.Issues.Done[0].ID != "orcha-new" {
		t.Errorf("done order: first = %q, want orcha-new (most recent closed_at)", resp.Issues.Done[0].ID)
	}
}

func TestStatusHandler_AgentOverrideLabel(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		ready: []Record{
			{ID: "orcha-custom", Title: "custom agent", Status: "open", Labels: []string{"agent:codex-sol"}},
		},
		inFlight: []Record{
			{ID: "orcha-unlabeled", Title: "unlabeled", Status: "in_progress"},
			{ID: "orcha-fallback", Title: "fallback", Status: "in_progress", Labels: []string{"agent:codex-sol", "runtime:claude", "fallback-agent:claude-director", "launched-fallback-for:codex-sol"}},
		},
	}

	rr := serveStatus(t, lister, 4)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if got := resp.Issues.Ready[0]; got.AgentOverride != "codex-sol" || got.Runtime != "" {
		t.Errorf("ready[0] agentOverride=%q runtime=%q, want codex-sol/empty", got.AgentOverride, got.Runtime)
	}
	byID := make(map[string]Issue, len(resp.Issues.InProgress))
	for _, i := range resp.Issues.InProgress {
		byID[i.ID] = i
	}
	if got := byID["orcha-unlabeled"]; got.AgentOverride != "" || got.Runtime != "" {
		t.Errorf("unlabeled agentOverride=%q runtime=%q, want both empty", got.AgentOverride, got.Runtime)
	}
	if got := byID["orcha-fallback"]; got.AgentOverride != "codex-sol" || got.Runtime != "claude" || !got.Fallback {
		t.Errorf("fallback agentOverride=%q runtime=%q fallback=%v, want codex-sol/claude/true", got.AgentOverride, got.Runtime, got.Fallback)
	}

	var raw struct {
		Issues struct {
			InProgress []map[string]json.RawMessage `json:"inProgress"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	for _, obj := range raw.Issues.InProgress {
		var id string
		if err := json.Unmarshal(obj["id"], &id); err != nil {
			t.Fatalf("unmarshal id: %v", err)
		}
		_, hasAgentOverride := obj["agentOverride"]
		if id == "orcha-unlabeled" && hasAgentOverride {
			t.Error("unlabeled issue JSON contains agentOverride key, want it omitted")
		}
		if id != "orcha-unlabeled" && !hasAgentOverride {
			t.Errorf("%s issue JSON missing agentOverride key", id)
		}
	}
}

func TestStatusHandler_HumanEscalatedIssueFlagged(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		inReview: []Record{
			{ID: "orcha-human", Title: "escalated review", Labels: []string{"role:programmer", "runtime:claude", "human"}},
			{ID: "orcha-normal", Title: "ordinary review", Labels: []string{"role:programmer", "runtime:claude"}},
		},
	}

	rr := serveStatus(t, lister, 4)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Issues.InReview) != 2 {
		t.Fatalf("inReview = %d issues, want 2", len(resp.Issues.InReview))
	}
	byID := make(map[string]Issue, len(resp.Issues.InReview))
	for _, i := range resp.Issues.InReview {
		byID[i.ID] = i
	}
	if !byID["orcha-human"].Human {
		t.Errorf("orcha-human.Human = false, want true (carries the human label)")
	}
	if byID["orcha-normal"].Human {
		t.Errorf("orcha-normal.Human = true, want false (no human label)")
	}
}

func TestStatusHandler_DoneCappedAt50(t *testing.T) {
	t.Parallel()
	closed := make([]Record, 0, 75)
	for i := 0; i < 75; i++ {
		closed = append(closed, Record{
			ID:       fmt.Sprintf("orcha-%03d", i),
			Title:    "[programmer] x",
			ClosedAt: time.Unix(int64(i), 0),
		})
	}
	rr := serveStatus(t, &fakeLister{closed: closed}, 1)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.Done) != DoneLimit {
		t.Errorf("done len = %d, want %d", len(resp.Issues.Done), DoneLimit)
	}
	if resp.Issues.Done[0].ID != "orcha-074" {
		t.Errorf("done[0] = %q, want orcha-074 (newest closed_at)", resp.Issues.Done[0].ID)
	}
	if resp.Stats.Completed != len(closed) {
		t.Errorf("stats.completed = %d, want %d", resp.Stats.Completed, len(closed))
	}
}

func TestStatusHandler_CompletedCountsAllClosedIssues(t *testing.T) {
	t.Parallel()
	closed := make([]Record, 0, DoneLimit+7)
	for i := 0; i < DoneLimit+7; i++ {
		closed = append(closed, Record{
			ID:       fmt.Sprintf("orcha-%03d", i),
			Title:    "[programmer] x",
			ClosedAt: time.Unix(int64(i), 0),
		})
	}
	rr := serveStatus(t, &fakeLister{closed: closed}, 1)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.Done) != DoneLimit {
		t.Errorf("done len = %d, want %d", len(resp.Issues.Done), DoneLimit)
	}
	if resp.Stats.Completed != len(closed) {
		t.Errorf("stats.completed = %d, want %d", resp.Stats.Completed, len(closed))
	}
}

func TestStoreListerReadyFiltersByLabel(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	mustCreateWebAPITestCard(t, store, "plain card")
	tagged := mustCreateWebAPITestCard(t, store, "tagged card")
	if _, err := store.AddLabel(ctx, tagged.ID, "codex"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}

	lister := &StoreLister{Store: store, IssueLabels: []string{"codex"}}
	records, err := lister.Ready(ctx)
	if err != nil {
		t.Fatalf("Ready() error = %v", err)
	}
	if len(records) != 1 || records[0].ID != tagged.ID {
		t.Fatalf("records = %+v, want only %s", records, tagged.ID)
	}
}

func TestStoreListerClosedFetchesAllIssues(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	card := mustCreateWebAPITestCard(t, store, "done card")
	if _, err := store.CloseCard(ctx, card.ID, "test", ""); err != nil {
		t.Fatalf("CloseCard: %v", err)
	}

	lister := &StoreLister{Store: store}
	records, err := lister.Closed(ctx)
	if err != nil {
		t.Fatalf("Closed() error = %v", err)
	}
	if len(records) != 1 || records[0].ID != card.ID || records[0].Status != "closed" {
		t.Fatalf("records = %+v", records)
	}
}

func TestStoreListerInFlightAndAwaitingReview(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	wip := mustCreateWebAPITestCard(t, store, "in progress card")
	if _, err := store.ClaimCard(ctx, wip.ID, "alice"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	review := mustCreateWebAPITestCard(t, store, "awaiting review card")
	if _, err := store.ClaimCard(ctx, review.ID, "bob"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	if _, err := store.UpdateCard(ctx, review.ID, bdd.UpdateCard{Status: statusPtr(bdd.StatusAwaitingReview)}); err != nil {
		t.Fatalf("UpdateCard: %v", err)
	}

	lister := &StoreLister{Store: store}
	inFlight, err := lister.InFlight(ctx)
	if err != nil {
		t.Fatalf("InFlight() error = %v", err)
	}
	if len(inFlight) != 1 || inFlight[0].ID != wip.ID || inFlight[0].Assignee != "alice" {
		t.Fatalf("inFlight = %+v", inFlight)
	}

	inReview, err := lister.AwaitingReview(ctx)
	if err != nil {
		t.Fatalf("AwaitingReview() error = %v", err)
	}
	if len(inReview) != 1 || inReview[0].ID != review.ID || inReview[0].Status != "awaiting_review" {
		t.Fatalf("inReview = %+v", inReview)
	}
}

func statusPtr(s bdd.Status) *bdd.Status { return &s }

// TestStoreListerReviewRoundForImpl_FromEvents verifies the round is derived
// from the review card's audit trail (add_labels events for
// review-changes-needed), not from any label currently present on the card.
// The daemon strips the verdict label after each bounce so it can reuse the
// review card (dispatch.go's handleReviewApproved comment), so a correct
// implementation must survive the label being absent by the time it reads.
func TestStoreListerReviewRoundForImpl_FromEvents(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()

	impl := mustCreateWebAPITestCard(t, store, "[programmer] add feature")
	review := mustCreateWebAPITestCard(t, store, "[qa] [runtime:codex] review "+impl.ID)
	if _, err := store.AddLabel(ctx, review.ID, dispatch.ReviewOfLabel(impl.ID)); err != nil {
		t.Fatalf("AddLabel(review-of): %v", err)
	}

	lister := &StoreLister{Store: store}

	// Never bounced: round defaults to 1.
	round, found := lister.ReviewRoundForImpl(ctx, impl.ID)
	if !found || round != 1 {
		t.Fatalf("ReviewRoundForImpl() before any bounce = (%d, %v), want (1, true)", round, found)
	}

	// First bounce: add then strip the verdict label, as the daemon does.
	if _, err := store.AddLabel(ctx, review.ID, "review-changes-needed"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if _, err := store.RemoveLabel(ctx, review.ID, "review-changes-needed"); err != nil {
		t.Fatalf("RemoveLabel: %v", err)
	}
	round, found = lister.ReviewRoundForImpl(ctx, impl.ID)
	if !found || round != 2 {
		t.Fatalf("ReviewRoundForImpl() after 1 bounce = (%d, %v), want (2, true)", round, found)
	}

	// Second bounce.
	if _, err := store.AddLabel(ctx, review.ID, "review-changes-needed"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if _, err := store.RemoveLabel(ctx, review.ID, "review-changes-needed"); err != nil {
		t.Fatalf("RemoveLabel: %v", err)
	}
	round, found = lister.ReviewRoundForImpl(ctx, impl.ID)
	if !found || round != 3 {
		t.Fatalf("ReviewRoundForImpl() after 2 bounces = (%d, %v), want (3, true)", round, found)
	}

	// No review card at all for an unrelated impl id: not found.
	if _, found := lister.ReviewRoundForImpl(ctx, "orcha-nonexistent"); found {
		t.Fatalf("ReviewRoundForImpl() for impl with no review card: found = true, want false")
	}
}

// TestBuildStatus_InReviewRoundFromReviewCardEvents exercises the full
// buildStatus path against a real store: the impl card sits in
// awaiting_review with no review-round-N label at all, and the round must
// still come through correctly by reading the linked review card's events.
func TestBuildStatus_InReviewRoundFromReviewCardEvents(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()

	impl := mustCreateWebAPITestCard(t, store, "[programmer] add feature")
	if _, err := store.ClaimCard(ctx, impl.ID, "alice"); err != nil {
		t.Fatalf("ClaimCard: %v", err)
	}
	if _, err := store.UpdateCard(ctx, impl.ID, bdd.UpdateCard{Status: statusPtr(bdd.StatusAwaitingReview)}); err != nil {
		t.Fatalf("UpdateCard: %v", err)
	}
	review := mustCreateWebAPITestCard(t, store, "[qa] [runtime:codex] review "+impl.ID)
	if _, err := store.AddLabel(ctx, review.ID, dispatch.ReviewOfLabel(impl.ID)); err != nil {
		t.Fatalf("AddLabel(review-of): %v", err)
	}
	if _, err := store.AddLabel(ctx, review.ID, "review-changes-needed"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if _, err := store.RemoveLabel(ctx, review.ID, "review-changes-needed"); err != nil {
		t.Fatalf("RemoveLabel: %v", err)
	}

	lister := &StoreLister{Store: store}
	resp, err := buildStatus(ctx, lister, 1, nil)
	if err != nil {
		t.Fatalf("buildStatus() error = %v", err)
	}
	if len(resp.Issues.InReview) != 1 || resp.Issues.InReview[0].ID != impl.ID {
		t.Fatalf("InReview = %+v, want exactly %s", resp.Issues.InReview, impl.ID)
	}
	if got := resp.Issues.InReview[0].Round; got != 2 {
		t.Errorf("InReview[0].Round = %d, want 2 (1 bounce recorded on the review card's audit trail)", got)
	}
}

func TestStatusHandler_PropagatesListerError(t *testing.T) {
	t.Parallel()
	rr := serveStatus(t, &fakeLister{err: errors.New("boom")}, 2)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Error == "" {
		t.Errorf("error body = %q, want non-empty", body.Error)
	}
}

// fakeReviewRoundLister augments fakeLister with a canned ReviewRoundForImpl,
// simulating a StoreLister that has already located an impl's linked review
// card (via its review-of:<id> label) and derived its round from that
// card's audit events.
type fakeReviewRoundLister struct {
	fakeLister
	rounds map[string]int // implID -> round; absent means "no review card found"
}

func (f *fakeReviewRoundLister) ReviewRoundForImpl(_ context.Context, implID string) (int, bool) {
	n, ok := f.rounds[implID]
	return n, ok
}

func TestToIssuesModes(t *testing.T) {
	t.Parallel()

	// roundAlways: no lookup available (fake doesn't implement
	// reviewRoundLookup) defaults to 1.
	t.Run("roundAlways_defaults_to_1", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-1", Title: "[qa] review orcha-x"}}
		issues := toIssues(context.Background(), &fakeLister{}, records, roundAlways)
		if issues[0].Round != 1 {
			t.Errorf("roundAlways no signal: Round = %d, want 1", issues[0].Round)
		}
	})

	// roundAlways: round comes from the linked review card's event-derived
	// round, per docs/WORKFLOW.md — never from a label or title.
	t.Run("roundAlways_from_review_card_events", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-1", Title: "[qa] review orcha-x"}}
		lister := &fakeReviewRoundLister{rounds: map[string]int{"orcha-1": 3}}
		issues := toIssues(context.Background(), lister, records, roundAlways)
		if issues[0].Round != 3 {
			t.Errorf("roundAlways from events: Round = %d, want 3", issues[0].Round)
		}
	})

	// roundIfBounced: a round of exactly 1 (never bounced) is suppressed.
	t.Run("roundIfBounced_hides_round_1", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-2", Title: "[programmer] feat"}}
		lister := &fakeReviewRoundLister{rounds: map[string]int{"orcha-2": 1}}
		issues := toIssues(context.Background(), lister, records, roundIfBounced)
		if issues[0].Round != 0 {
			t.Errorf("roundIfBounced round=1: Round = %d, want 0 (suppressed)", issues[0].Round)
		}
	})

	t.Run("roundIfBounced_shows_when_bounced", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-2", Title: "[programmer] feat"}}
		lister := &fakeReviewRoundLister{rounds: map[string]int{"orcha-2": 2}}
		issues := toIssues(context.Background(), lister, records, roundIfBounced)
		if issues[0].Round != 2 {
			t.Errorf("roundIfBounced round=2: Round = %d, want 2", issues[0].Round)
		}
	})

	t.Run("roundIfBounced_hides_fresh_card", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-3", Title: "[programmer] fresh"}}
		issues := toIssues(context.Background(), &fakeLister{}, records, roundIfBounced)
		if issues[0].Round != 0 {
			t.Errorf("roundIfBounced no signal: Round = %d, want 0", issues[0].Round)
		}
	})

	// roundNever: always 0 regardless of any lookup result.
	t.Run("roundNever_ignores_lookup", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-4", Title: "[programmer] done"}}
		lister := &fakeReviewRoundLister{rounds: map[string]int{"orcha-4": 5}}
		issues := toIssues(context.Background(), lister, records, roundNever)
		if issues[0].Round != 0 {
			t.Errorf("roundNever: Round = %d, want 0", issues[0].Round)
		}
	})

	// Issue.Model/Effort come from the model:/effort: labels and are omitted
	// entirely (empty string, and json:",omitempty") when absent.
	t.Run("model_and_effort_from_labels", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-5", Title: "has both", Labels: []string{"model:opus", "effort:high"}}}
		issues := toIssues(context.Background(), &fakeLister{}, records, roundNever)
		if issues[0].Model != "opus" || issues[0].Effort != "high" {
			t.Errorf("got Model=%q Effort=%q, want Model=opus Effort=high", issues[0].Model, issues[0].Effort)
		}
	})

	t.Run("model_and_effort_absent_when_no_labels", func(t *testing.T) {
		t.Parallel()
		records := []Record{{ID: "orcha-6", Title: "no labels"}}
		issues := toIssues(context.Background(), &fakeLister{}, records, roundNever)
		if issues[0].Model != "" || issues[0].Effort != "" {
			t.Errorf("got Model=%q Effort=%q, want both empty", issues[0].Model, issues[0].Effort)
		}
	})
}

// TestResolveRuntime establishes that runtime selection reads only the
// runtime:<v> label, per docs/WORKFLOW.md §11 ("Nothing is ever parsed from
// titles or descriptions"). Bracketed title text — even a well-formed
// [runtime:X] tag — must never select a runtime on its own.
func TestResolveRuntime(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		labels []string
		title  string
		want   string
	}{
		{
			name:   "label selects runtime",
			labels: []string{"runtime:claude"},
			title:  "do thing",
			want:   "claude",
		},
		{
			name:   "title tag alone is not read",
			labels: nil,
			title:  "[runtime:codex] do thing",
			want:   "",
		},
		{
			name:   "label wins even when title tag disagrees",
			labels: []string{"runtime:opencode"},
			title:  "[runtime:codex] do thing",
			want:   "opencode",
		},
		{
			name:   "unknown label value yields no runtime",
			labels: []string{"runtime:foobar"},
			title:  "[runtime:codex] do thing",
			want:   "",
		},
		{
			name:   "no label at all yields no runtime",
			labels: nil,
			title:  "plain title",
			want:   "",
		},
		{
			name:   "opencode label",
			labels: []string{"runtime:opencode"},
			title:  "do thing",
			want:   "opencode",
		},
		{
			name:   "agent name is not a runtime family",
			labels: []string{"runtime:claude-director"},
			title:  "do thing",
			want:   "",
		},
		{
			name:   "another agent name is not a family",
			labels: []string{"runtime:codex-mini"},
			title:  "do thing",
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveRuntime(tc.labels); got != tc.want {
				t.Errorf("resolveRuntime(%v) [title %q ignored] = %q, want %q", tc.labels, tc.title, got, tc.want)
			}
		})
	}
}

// TestResolveModelAndEffort establishes that model/effort are open value
// spaces read verbatim from their labels with no whitelist, unlike
// role/runtime.
func TestResolveModelAndEffort(t *testing.T) {
	t.Parallel()
	labels := []string{"model:gpt-6-luna", "effort:high"}
	if got := resolveModel(labels); got != "gpt-6-luna" {
		t.Errorf("resolveModel(%v) = %q, want %q", labels, got, "gpt-6-luna")
	}
	if got := resolveEffort(labels); got != "high" {
		t.Errorf("resolveEffort(%v) = %q, want %q", labels, got, "high")
	}
	if got := resolveModel(nil); got != "" {
		t.Errorf("resolveModel(nil) = %q, want empty", got)
	}
	if got := resolveEffort(nil); got != "" {
		t.Errorf("resolveEffort(nil) = %q, want empty", got)
	}
}

// TestResolveRole establishes that role selection reads only the role:<v>
// label, per docs/WORKFLOW.md §11. Bracketed title text — even a well-formed
// [role] tag — must never select a role on its own.
func TestResolveRole(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		labels []string
		title  string
		want   string
	}{
		{
			name:   "label selects role",
			labels: []string{"role:qa"},
			title:  "do thing",
			want:   "qa",
		},
		{
			name:   "title tag alone is not read",
			labels: nil,
			title:  "[programmer] do thing",
			want:   "",
		},
		{
			name:   "label wins even when title tag disagrees",
			labels: []string{"role:qa"},
			title:  "[programmer] do thing",
			want:   "qa",
		},
		{
			name:   "unknown label value yields no role",
			labels: []string{"role:foobar"},
			title:  "[programmer] do thing",
			want:   "",
		},
		{
			name:   "no label at all yields no role",
			labels: nil,
			title:  "plain title",
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveRole(tc.labels); got != tc.want {
				t.Errorf("resolveRole(%v) [title %q ignored] = %q, want %q", tc.labels, tc.title, got, tc.want)
			}
		})
	}
}

// TestIsDirectorCardReadsRoleLabelNotTitle establishes that director-card
// filtering reads the role:director label, never a "[director]" title tag.
func TestIsDirectorCardReadsRoleLabelNotTitle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		labels []string
		title  string
		want   bool
	}{
		{"role label present", []string{"role:director"}, "plan sprint", true},
		{"title tag alone is not read", nil, "[director] plan sprint", false},
		{"non-director role label", []string{"role:programmer"}, "[director] plan sprint", false},
		{"no label", nil, "plan sprint", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isDirectorCard(tc.labels); got != tc.want {
				t.Errorf("isDirectorCard(%v) [title %q ignored] = %v, want %v", tc.labels, tc.title, got, tc.want)
			}
		})
	}
}

func TestBuildStatus_AwaitingReviewLandsInInReview(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		inReview: []Record{
			{ID: "orcha-5", Title: "[programmer] feat", Status: "awaiting_review", Assignee: "alice"},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Issues.InReview) != 1 || resp.Issues.InReview[0].ID != "orcha-5" {
		t.Errorf("InReview = %+v, want [orcha-5]", resp.Issues.InReview)
	}
	if len(resp.Issues.Ready) != 0 {
		t.Errorf("Ready = %+v, want empty", resp.Issues.Ready)
	}
	if len(resp.Issues.InProgress) != 0 {
		t.Errorf("InProgress = %+v, want empty", resp.Issues.InProgress)
	}
}

func TestStatusHandler_ReopenedAfterReview(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-1", Title: "[programmer] feat", Status: "open", Assignee: "alice", StartedAt: started},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.InProgress) != 1 || resp.Issues.InProgress[0].ID != "orcha-1" {
		t.Errorf("InProgress = %+v, want [orcha-1]", resp.Issues.InProgress)
	}
	if len(resp.Issues.Ready) != 0 {
		t.Errorf("Ready = %+v, want empty", resp.Issues.Ready)
	}
	if resp.Stats.InFlight != 1 {
		t.Errorf("Stats.InFlight = %d, want 1", resp.Stats.InFlight)
	}
}

func TestStatusHandler_BlockedGoesToInProgress(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-2", Title: "[programmer] feat", Status: "blocked"},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.InProgress) != 1 || resp.Issues.InProgress[0].ID != "orcha-2" {
		t.Errorf("InProgress = %+v, want [orcha-2]", resp.Issues.InProgress)
	}
	if resp.Stats.InFlight != 1 {
		t.Errorf("Stats.InFlight = %d, want 1", resp.Stats.InFlight)
	}
}

func TestStatusHandler_DeferredGoesToInProgress(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-3", Title: "[programmer] feat", Status: "deferred"},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.InProgress) != 1 || resp.Issues.InProgress[0].ID != "orcha-3" {
		t.Errorf("InProgress = %+v, want [orcha-3]", resp.Issues.InProgress)
	}
	if resp.Stats.InFlight != 1 {
		t.Errorf("Stats.InFlight = %d, want 1", resp.Stats.InFlight)
	}
}

func TestStatusHandler_InProgressRegression(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-4", Title: "[qa] verify", Status: "in_progress"},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.InProgress) != 1 || resp.Issues.InProgress[0].ID != "orcha-4" {
		t.Errorf("InProgress = %+v, want [orcha-4]", resp.Issues.InProgress)
	}
}

func TestStatusHandler_ReadyNoDoubleCount(t *testing.T) {
	t.Parallel()
	// open + unclaimed card is in both Ready (returned by lister.Ready) and
	// InFlight (status=open). It should appear in Ready only.
	lister := &fakeLister{
		ready: []Record{
			{ID: "orcha-5", Title: "[programmer] untouched", Status: "open", Assignee: ""},
		},
		inFlight: []Record{
			{ID: "orcha-5", Title: "[programmer] untouched", Status: "open", Assignee: ""},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.Ready) != 1 || resp.Issues.Ready[0].ID != "orcha-5" {
		t.Errorf("Ready = %+v, want [orcha-5]", resp.Issues.Ready)
	}
	if len(resp.Issues.InProgress) != 0 {
		t.Errorf("InProgress = %+v, want empty (no double-count)", resp.Issues.InProgress)
	}
	if resp.Stats.Ready != 1 {
		t.Errorf("Stats.Ready = %d, want 1", resp.Stats.Ready)
	}
	if resp.Stats.InFlight != 0 {
		t.Errorf("Stats.InFlight = %d, want 0", resp.Stats.InFlight)
	}
}

func TestStatusHandler_HiddenDepsBlockedUntouched(t *testing.T) {
	t.Parallel()
	// open + unclaimed + never started + not in bd ready (deps-blocked) → no column.
	lister := &fakeLister{
		// ready returns nothing for this card (deps-blocked so bd ready excludes it)
		inFlight: []Record{
			{ID: "orcha-6", Title: "[programmer] dep-blocked", Status: "open", StartedAt: time.Time{}},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.Ready) != 0 {
		t.Errorf("Ready = %+v, want empty", resp.Issues.Ready)
	}
	if len(resp.Issues.InProgress) != 0 {
		t.Errorf("InProgress = %+v, want empty", resp.Issues.InProgress)
	}
}

// TestStatusHandler_OpenHumanCardsInProgress verifies that open, unstarted
// human-labeled cards (released after escalation) land exactly once in In
// Progress, while unlabeled and director cards stay hidden.
func TestStatusHandler_OpenHumanCardsInProgress(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		inFlight: []Record{
			{ID: "orcha-rev", Title: "held review", Status: "open", Labels: []string{"role:programmer", dispatch.ReviewOfLabel("orcha-impl"), "human"}},
			{ID: "orcha-work", Title: "held work", Status: "open", Labels: []string{"role:programmer", "human"}},
			{ID: "orcha-plain", Title: "plain", Status: "open", Labels: []string{"role:programmer"}},
			{ID: "orcha-dir", Title: "director", Status: "open", Labels: []string{"role:director", "human"}},
		},
		inReview: []Record{{ID: "orcha-impl", Title: "impl", Status: "awaiting_review"}},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := map[string]Issue{}
	for _, i := range resp.Issues.InProgress {
		got[i.ID] = i
	}
	if len(resp.Issues.InProgress) != 2 || !got["orcha-rev"].Human || !got["orcha-work"].Human {
		t.Fatalf("InProgress = %+v, want orcha-rev and orcha-work with Human=true", resp.Issues.InProgress)
	}
	if len(resp.Issues.Ready) != 0 || len(resp.Issues.Done) != 0 {
		t.Errorf("Ready=%+v Done=%+v, want empty", resp.Issues.Ready, resp.Issues.Done)
	}
	if len(resp.Issues.InReview) != 1 || resp.Issues.InReview[0].ID != "orcha-impl" {
		t.Errorf("InReview = %+v, want only orcha-impl", resp.Issues.InReview)
	}
	if resp.Stats.InFlight != len(resp.Issues.InProgress) {
		t.Errorf("Stats.InFlight = %d, want %d", resp.Stats.InFlight, len(resp.Issues.InProgress))
	}
}

func TestBuildStatus_StoreListerOpenHumanCardWithParents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newWebAPITestTrackerStore(t)
	first := mustCreateWebAPITestCard(t, store, "first prerequisite")
	second := mustCreateWebAPITestCard(t, store, "second prerequisite")
	gate := mustCreateWebAPITestCard(t, store, "manual approval")
	if _, err := store.AddLabel(ctx, gate.ID, "human"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	for _, parent := range []*bdd.Card{first, second} {
		if err := store.AddParent(ctx, gate.ID, parent.ID); err != nil {
			t.Fatalf("AddParent(%s): %v", parent.ID, err)
		}
	}

	lister := &StoreLister{Store: store}
	checkGate := func(t *testing.T, wantInFlight int) {
		t.Helper()
		resp, err := buildStatus(ctx, lister, 4, nil)
		if err != nil {
			t.Fatalf("buildStatus: %v", err)
		}
		for _, group := range [][]Issue{resp.Issues.Ready, resp.Issues.InReview, resp.Issues.Done} {
			for _, issue := range group {
				if issue.ID == gate.ID {
					t.Errorf("gate %s appeared outside In Progress", gate.ID)
				}
			}
		}
		if got := resp.Issues.InProgress; len(got) != wantInFlight ||
			(wantInFlight == 1 && (got[0].ID != gate.ID || !got[0].Human)) {
			t.Errorf("InProgress = %+v, want %d entries for gate %s with Human=true", got, wantInFlight, gate.ID)
		}
		if resp.Stats.InFlight != wantInFlight {
			t.Errorf("Stats.InFlight = %d, want %d", resp.Stats.InFlight, wantInFlight)
		}
	}

	t.Run("both parents open", func(t *testing.T) { checkGate(t, 0) })
	if _, err := store.CloseCard(ctx, first.ID, "test", ""); err != nil {
		t.Fatalf("CloseCard(%s): %v", first.ID, err)
	}
	t.Run("one parent open", func(t *testing.T) { checkGate(t, 0) })
	if _, err := store.CloseCard(ctx, second.ID, "test", ""); err != nil {
		t.Fatalf("CloseCard(%s): %v", second.ID, err)
	}
	t.Run("both parents closed", func(t *testing.T) { checkGate(t, 1) })

	if err := store.DB().ConfigSet(ctx, bdd.ConfigKeyStatusCustom, "verified:done", "test"); err != nil {
		t.Fatalf("ConfigSet: %v", err)
	}
	verified := bdd.Status("verified")
	if _, err := store.UpdateCard(ctx, second.ID, bdd.UpdateCard{Status: &verified}); err != nil {
		t.Fatalf("UpdateCard(%s, verified): %v", second.ID, err)
	}
	t.Run("custom done parent", func(t *testing.T) { checkGate(t, 1) })

	if _, err := store.ClaimCard(ctx, gate.ID, "test"); err != nil {
		t.Fatalf("ClaimCard(%s): %v", gate.ID, err)
	}
	open := bdd.StatusOpen
	started, err := store.UpdateCard(ctx, gate.ID, bdd.UpdateCard{Status: &open})
	if err != nil || started.StartedAt == nil {
		t.Fatalf("UpdateCard(%s, open) = %+v, %v, want a started card", gate.ID, started, err)
	}
	if _, err := store.ReopenCard(ctx, first.ID, "test"); err != nil {
		t.Fatalf("ReopenCard(%s): %v", first.ID, err)
	}
	t.Run("started gate with an open parent", func(t *testing.T) { checkGate(t, 1) })
}

// TestBuildStatus_StoreListerOpenHumanReviewCard uses a real store: a review
// card that is open, unclaimed, never started and human-labeled is excluded
// from Ready yet must still appear once in In Progress.
func TestBuildStatus_StoreListerOpenHumanReviewCard(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	impl := mustCreateWebAPITestCard(t, store, "implementation")
	review := mustCreateWebAPITestCard(t, store, "review")
	for _, l := range []string{dispatch.ReviewOfLabel(impl.ID), "human"} {
		if _, err := store.AddLabel(ctx, review.ID, l); err != nil {
			t.Fatalf("AddLabel(%q): %v", l, err)
		}
	}

	lister := &StoreLister{Store: store}
	ready, err := lister.Ready(ctx)
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	for _, r := range ready {
		if r.ID == review.ID {
			t.Fatalf("Ready returned human review card %s", review.ID)
		}
	}

	resp, err := buildStatus(ctx, lister, 4, nil)
	if err != nil {
		t.Fatalf("buildStatus: %v", err)
	}
	count := 0
	for _, i := range resp.Issues.InProgress {
		if i.ID == review.ID {
			count++
			if !i.Human {
				t.Errorf("Human = false, want true")
			}
		}
	}
	if count != 1 {
		t.Fatalf("review card in InProgress %d times, want 1; got %+v", count, resp.Issues.InProgress)
	}
	if resp.Stats.InFlight != len(resp.Issues.InProgress) {
		t.Errorf("Stats.InFlight = %d, want %d", resp.Stats.InFlight, len(resp.Issues.InProgress))
	}
}

// TestStatusHandler_DirectorEverywhereHidden verifies director filtering
// reads the role:director label (case-insensitively, like all labels), not
// a "[director]" title tag — titles here are deliberately plain prose to
// prove the filter no longer depends on them.
func TestStatusHandler_DirectorEverywhereHidden(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lister := &fakeLister{
		ready: []Record{
			{ID: "d-open", Title: "choose work", Status: "open", Labels: []string{"role:director"}},
		},
		inFlight: []Record{
			{ID: "d-ip", Title: "plan sprint", Status: "in_progress", StartedAt: started, Labels: []string{"role:director"}},
			{ID: "d-open2", Title: "triage backlog", Status: "open", StartedAt: started, Labels: []string{"Role:Director"}},
		},
		inReview: []Record{
			{ID: "d-ar", Title: "review milestone", Status: "awaiting_review", Labels: []string{"role:director"}},
		},
		closed: []Record{
			{ID: "d-cl", Title: "retrospective", Status: "closed", ClosedAt: time.Now(), Labels: []string{"role:director"}},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.Ready) != 0 {
		t.Errorf("Ready = %+v, want empty (director filtered)", resp.Issues.Ready)
	}
	if len(resp.Issues.InProgress) != 0 {
		t.Errorf("InProgress = %+v, want empty (director filtered)", resp.Issues.InProgress)
	}
	if len(resp.Issues.InReview) != 0 {
		t.Errorf("InReview = %+v, want empty (director filtered)", resp.Issues.InReview)
	}
	if len(resp.Issues.Done) != 0 {
		t.Errorf("Done = %+v, want empty (director filtered)", resp.Issues.Done)
	}
}

// TestStatusHandler_DirectorTitleTagAloneNotFiltered is the converse of
// TestStatusHandler_DirectorEverywhereHidden: a "[director]" title tag with
// no role:director label must NOT be filtered, proving the filter reads only
// the label.
func TestStatusHandler_DirectorTitleTagAloneNotFiltered(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{
		ready: []Record{
			{ID: "not-director", Title: "[director] choose work", Status: "open"},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.Ready) != 1 || resp.Issues.Ready[0].ID != "not-director" {
		t.Errorf("Ready = %+v, want [not-director] (title tag alone must not trigger director filtering)", resp.Issues.Ready)
	}
}

func TestStatusHandler_InReviewPreserved(t *testing.T) {
	t.Parallel()
	lister := &fakeReviewRoundLister{
		fakeLister: fakeLister{
			inReview: []Record{
				{ID: "orcha-7", Title: "[qa] review orcha-5", Status: "awaiting_review"},
			},
		},
		rounds: map[string]int{"orcha-7": 2},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Issues.InReview) != 1 {
		t.Fatalf("InReview = %+v, want 1 item", resp.Issues.InReview)
	}
	got := resp.Issues.InReview[0]
	if got.Round != 2 {
		t.Errorf("InReview[0].Round = %d, want 2", got.Round)
	}
}

func TestStatusHandler_StatsParity(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	closed := make([]Record, 3)
	for i := range closed {
		closed[i] = Record{
			ID:       fmt.Sprintf("orcha-c%d", i),
			Title:    "[programmer] done",
			Status:   "closed",
			ClosedAt: time.Unix(int64(i), 0),
		}
	}
	lister := &fakeLister{
		ready: []Record{
			{ID: "orcha-r1", Title: "[programmer] ready", Status: "open"},
		},
		inFlight: []Record{
			{ID: "orcha-ip", Title: "[programmer] wip", Status: "in_progress"},
			{ID: "orcha-bl", Title: "[programmer] stuck", Status: "blocked"},
			{ID: "orcha-re", Title: "[programmer] reopen", Status: "open", StartedAt: started, Assignee: "bob"},
		},
		closed: closed,
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Stats.Ready != len(resp.Issues.Ready) {
		t.Errorf("Stats.Ready %d != len(Issues.Ready) %d", resp.Stats.Ready, len(resp.Issues.Ready))
	}
	if resp.Stats.InFlight != len(resp.Issues.InProgress) {
		t.Errorf("Stats.InFlight %d != len(Issues.InProgress) %d", resp.Stats.InFlight, len(resp.Issues.InProgress))
	}
	if resp.Stats.Completed != len(closed) {
		t.Errorf("Stats.Completed %d != total closed %d", resp.Stats.Completed, len(closed))
	}
}

func TestStatusHandler_ReviewCardsHiddenFromDone(t *testing.T) {
	t.Parallel()
	now := time.Now()
	lister := &fakeLister{
		closed: []Record{
			{ID: "orcha-impl1", Title: "[programmer] do thing", ClosedAt: now},
			{ID: "orcha-rev1", Title: "Review orcha-impl1: do thing", Labels: []string{"review-of:orcha-impl1"}, ClosedAt: now.Add(-time.Second)},
		},
	}
	rr := serveStatus(t, lister, 4)
	var resp StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Issues.Done) != 1 {
		t.Errorf("Done len = %d, want 1; got %+v", len(resp.Issues.Done), resp.Issues.Done)
	}
	if len(resp.Issues.Done) > 0 && resp.Issues.Done[0].ID != "orcha-impl1" {
		t.Errorf("Done[0].ID = %q, want orcha-impl1", resp.Issues.Done[0].ID)
	}
	if resp.Stats.Completed != 1 {
		t.Errorf("Stats.Completed = %d, want 1", resp.Stats.Completed)
	}
}

func serveStatus(t *testing.T, lister Lister, maxActive int) *httptest.ResponseRecorder {
	t.Helper()
	h := StatusHandler(lister, maxActive, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// Compile-time check that we don't accidentally drop the io import some
// future test may depend on.
var _ = io.Discard
