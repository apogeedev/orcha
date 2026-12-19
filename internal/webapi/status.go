// Package webapi implements the JSON HTTP endpoints consumed by the dashboard.
package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/apogeedev/bdd"

	"orcha/internal/agentcfg"
	"orcha/internal/dispatch"
	"orcha/internal/trackerstore"
)

// DoneLimit caps how many recently closed issues the API returns.
const DoneLimit = 50

// Record is the subset of bd issue fields the status API consumes.
type Record struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Status       string    `json:"status"`
	Assignee     string    `json:"assignee"`
	Worktree     string    `json:"worktree"`
	Description  string    `json:"description"`
	Labels       []string  `json:"labels"`
	Priority     int       `json:"priority"`
	IssueType    string    `json:"issue_type"`
	StartedAt    time.Time `json:"started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	ClosedAt     time.Time `json:"closed_at"`
	CreatedAt    time.Time `json:"created_at"`
	Dependencies []Record  `json:"dependencies"`
	Owner        string    `json:"owner"`
}

// Lister fetches bd issue records grouped by status.
//
// Ready returns dispatchable open issues (mirrors `bd ready --json` filtered
// the same way the daemon watcher filters them).
// InFlight returns all in-flight records (in_progress, blocked, deferred, open)
// so buildStatus can route them to the correct UI column.
type Lister interface {
	Ready(ctx context.Context) ([]Record, error)
	InFlight(ctx context.Context) ([]Record, error)
	AwaitingReview(ctx context.Context) ([]Record, error)
	Closed(ctx context.Context) ([]Record, error)
	Show(ctx context.Context, id string) (Record, error)
}

// Issue is the per-card payload returned to the dashboard.
type Issue struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Role    string `json:"role"`
	Runtime string `json:"runtime"`
	// RuntimeAgent is the raw runtime:<agent-name> label value (e.g.
	// "codex-sol"); Runtime stays the worker's runtime family.
	RuntimeAgent string `json:"runtimeAgent,omitempty"`
	Model        string `json:"model,omitempty"`
	Effort       string `json:"effort,omitempty"`
	// Fallback reports that the card was launched on a fallback agent;
	// Runtime/Model/Effort then describe that agent. RequestedAgent is the
	// current runtime: label value. FallbackFor is the agent the launch
	// replaced, which differs after a runtime edit on a live worker. Both are
	// set only on a fallback.
	Fallback       bool   `json:"fallback"`
	RequestedAgent string `json:"requestedAgent,omitempty"`
	FallbackFor    string `json:"fallbackFor,omitempty"`
	// RuntimeOverride is the runtime a human last chose, for display only.
	RuntimeOverride string `json:"runtimeOverride,omitempty"`
	Round           int    `json:"round,omitempty"`
	Window          string `json:"window,omitempty"`
	Human           bool   `json:"human,omitempty"`
}

// Stats is the headline counts row.
type Stats struct {
	Ready     int  `json:"ready"`
	InFlight  int  `json:"inFlight"`
	MaxActive int  `json:"maxActive"`
	Completed int  `json:"completed"`
	Paused    bool `json:"paused"`
	Active    int  `json:"active"`
}

// IssueGroups is the payload's per-column issue lists.
type IssueGroups struct {
	Ready      []Issue `json:"ready"`
	InProgress []Issue `json:"inProgress"`
	InReview   []Issue `json:"inReview"`
	Done       []Issue `json:"done"`
}

// StatusResponse is the body of GET /api/status.
type StatusResponse struct {
	Stats  Stats       `json:"stats"`
	Issues IssueGroups `json:"issues"`
}

// StatusHandler returns an http.Handler that serves /api/status.
//
// It reads bd state via lister and uses maxActive from daemon config.
// pause may be nil, in which case Paused and Active are omitted (zero).
func StatusHandler(lister Lister, maxActive int, pause PauseStateAccessor, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := buildStatus(r.Context(), lister, maxActive, pause)
		if err != nil {
			logger.Warn("api.status.error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

// sortRecordsByDispatchPriority reorders records in-place using the same tier
// ordering the daemon uses: review cards > P0 > bug > feature/task, then
// numeric priority asc, then oldest CreatedAt first.
func sortRecordsByDispatchPriority(records []Record) {
	refs := make([]trackerstore.IssueRef, len(records))
	for i, r := range records {
		refs[i] = trackerstore.IssueRef{
			ID:        r.ID,
			Title:     r.Title,
			Priority:  r.Priority,
			IssueType: r.IssueType,
			CreatedAt: r.CreatedAt,
			Labels:    r.Labels,
		}
	}
	dispatch.Sort(refs)
	byID := make(map[string]int, len(records))
	for i, r := range records {
		byID[r.ID] = i
	}
	sorted := make([]Record, len(records))
	for i, ref := range refs {
		sorted[i] = records[byID[ref.ID]]
	}
	copy(records, sorted)
}

func buildStatus(ctx context.Context, lister Lister, maxActive int, pause PauseStateAccessor) (StatusResponse, error) {
	if lister == nil {
		return StatusResponse{}, errors.New("webapi: lister is required")
	}

	readyRaw, err := lister.Ready(ctx)
	if err != nil {
		return StatusResponse{}, fmt.Errorf("ready: %w", err)
	}
	inFlight, err := lister.InFlight(ctx)
	if err != nil {
		return StatusResponse{}, fmt.Errorf("in_flight: %w", err)
	}
	inReviewRaw, err := lister.AwaitingReview(ctx)
	if err != nil {
		return StatusResponse{}, fmt.Errorf("awaiting_review: %w", err)
	}
	closedRaw, err := lister.Closed(ctx)
	if err != nil {
		return StatusResponse{}, fmt.Errorf("closed: %w", err)
	}

	// Apply director filter to ready (CommandLister already filters, but
	// fakeLister in tests does not — apply uniformly here).
	ready := make([]Record, 0, len(readyRaw))
	for _, r := range readyRaw {
		if !isDirectorCard(r.Labels) {
			ready = append(ready, r)
		}
	}

	// Build ready ID set to avoid double-counting open+started cards.
	readyIDs := make(map[string]struct{}, len(ready))
	for _, r := range ready {
		readyIDs[r.ID] = struct{}{}
	}

	// Route InFlight records: in_progress/blocked/deferred always go to In
	// Progress; open goes to In Progress when it is held for a person (carries
	// the human label, whatever its started_at or parent state — e.g. a card
	// whose worker claim was released on escalation) or when started_at is
	// set; either way only if the card is not already in the Ready column.
	// Other open cards with no started_at stay hidden. Director cards are
	// excluded.
	inProgress := make([]Record, 0, len(inFlight))
	for _, r := range inFlight {
		if isDirectorCard(r.Labels) {
			continue
		}
		switch strings.ToLower(r.Status) {
		case "in_progress", "blocked", "deferred":
			inProgress = append(inProgress, r)
		case "open":
			if !r.StartedAt.IsZero() || isHumanLabeled(r.Labels) {
				if _, inReady := readyIDs[r.ID]; !inReady {
					inProgress = append(inProgress, r)
				}
			}
		}
	}

	// Apply director filter to inReview and closed columns.
	inReview := make([]Record, 0, len(inReviewRaw))
	for _, r := range inReviewRaw {
		if !isDirectorCard(r.Labels) {
			inReview = append(inReview, r)
		}
	}
	closed := make([]Record, 0, len(closedRaw))
	for _, r := range closedRaw {
		if !isDirectorCard(r.Labels) && !dispatch.IsReviewCard(r.Labels) {
			closed = append(closed, r)
		}
	}

	// Sort done by ClosedAt desc, then truncate. Using closed_at (not
	// updated_at) keeps recently-closed issues pinned even when later notes
	// bump updated_at.
	sort.SliceStable(closed, func(i, j int) bool {
		return closed[i].ClosedAt.After(closed[j].ClosedAt)
	})
	completed := len(closed)
	if len(closed) > DoneLimit {
		closed = closed[:DoneLimit]
	}

	sortRecordsByDispatchPriority(ready)
	sortRecordsByDispatchPriority(inProgress)
	sortRecordsByDispatchPriority(inReview)

	var paused bool
	var active int
	if pause != nil {
		paused = pause.IsPaused()
		active = pause.ActiveCount()
	}

	return StatusResponse{
		Stats: Stats{
			Ready:     len(ready),
			InFlight:  len(inProgress),
			MaxActive: maxActive,
			Completed: completed,
			Paused:    paused,
			Active:    active,
		},
		Issues: IssueGroups{
			Ready:      toIssues(ctx, lister, ready, roundNever),
			InProgress: toIssues(ctx, lister, inProgress, roundIfBounced),
			InReview:   toIssues(ctx, lister, inReview, roundAlways),
			Done:       toIssues(ctx, lister, closed, roundNever),
		},
	}, nil
}

// reviewRoundLookup is implemented by listers backed by a real bdd store
// (StoreLister) that can look up a card's linked review card (via its
// review-of:<id> label, per docs/WORKFLOW.md) and derive its round from the
// review card's own audit trail. Fakes used in unit tests need not implement
// it; toIssues omits the round pill when it is absent or no review card is
// found yet.
type reviewRoundLookup interface {
	ReviewRoundForImpl(ctx context.Context, implID string) (int, bool)
}

func toIssues(ctx context.Context, lister Lister, records []Record, mode roundMode) []Issue {
	rl, _ := lister.(reviewRoundLookup)
	out := make([]Issue, 0, len(records))
	for _, r := range records {
		worker := workerAgentOf(r.Status, r.Labels)
		issue := Issue{
			ID:           r.ID,
			Title:        r.Title,
			Role:         resolveRole(r.Labels),
			Runtime:      agentRuntime(lister, worker.name),
			RuntimeAgent: requestedAgent(r.Labels),
			Model:        resolveModel(r.Labels),
			Effort:       resolveEffort(r.Labels),
			Human:        isHumanLabeled(r.Labels),

			Fallback:       worker.fallback,
			RequestedAgent: worker.requested,
			FallbackFor:    worker.fallbackFor,

			RuntimeOverride: runtimeOverrideOf(r.Labels),
		}
		switch mode {
		case roundAlways:
			issue.Round = 1
			if rl != nil {
				if n, ok := rl.ReviewRoundForImpl(ctx, r.ID); ok {
					issue.Round = n
				}
			}
		case roundIfBounced:
			if rl != nil {
				if n, ok := rl.ReviewRoundForImpl(ctx, r.ID); ok && n > 1 {
					issue.Round = n
				}
			}
		}
		out = append(out, issue)
	}
	return out
}

// roundMode controls whether/how the round pill is emitted for a column.
type roundMode int

const (
	roundNever     roundMode = iota // Ready, Done — never show a round pill
	roundIfBounced                  // InProgress — show when a real round marker exists (bounced back)
	roundAlways                     // InReview — show, defaulting to 1 when no markers exist
)

// runtimeFamilies are the recognized runtime families a runtime: label value
// may resolve to. The label itself may hold an agent NAME (claude-director,
// codex-mini) rather than a bare family, so resolution matches by prefix.
var runtimeFamilies = []string{"claude", "codex", "opencode"}

// labelValue returns the raw, trimmed, lowercased value of the first label
// with the given prefix, or "" when absent. No whitelist is applied here —
// callers that need one (resolveRuntime, resolveRole) apply it themselves.
func labelValue(labels []string, prefix string) string {
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if !strings.HasPrefix(l, prefix) {
			continue
		}
		if v := strings.TrimSpace(l[len(prefix):]); v != "" {
			return v
		}
	}
	return ""
}

// requestedAgent returns the agent named by the card's runtime: label.
func requestedAgent(labels []string) string {
	return labelValue(labels, "runtime:")
}

// runtimeOverrideOf returns the agent named by the card's override: label, or
// "" when it no longer matches runtime: (e.g. after a bdd CLI edit).
func runtimeOverrideOf(labels []string) string {
	if v := labelValue(labels, dispatch.OverrideDisplayLabelPrefix); v == requestedAgent(labels) {
		return v
	}
	return ""
}

// workerAgent describes the agent a card's worker runs on.
type workerAgent struct {
	name     string // agent name
	fallback bool
	// requested is the current runtime: agent and fallbackFor the agent the
	// launch replaced; both are set only on a fallback.
	requested   string
	fallbackFor string
}

// workerAgentOf reads the card's worker agent from its launch records; usage
// is never recomputed here. Normally that is fallback-agent:, else runtime:.
// While a runtime edit is pending on a card that is not open, runtime: names
// only the next launch, so the recorded launched-agent: is reported, as a
// fallback if the edit saved launched-fallback-for:.
func workerAgentOf(status string, labels []string) workerAgent {
	if status != string(bdd.StatusOpen) && hasRuntimeOverride(labels) {
		if launched := labelValue(labels, dispatch.LaunchedAgentLabelPrefix); launched != "" {
			from := labelValue(labels, dispatch.FallbackFromLabelPrefix)
			if from == "" {
				return workerAgent{name: launched}
			}
			return workerAgent{name: launched, fallback: true, requested: requestedAgent(labels), fallbackFor: from}
		}
	}
	if v := labelValue(labels, dispatch.FallbackAgentLabelPrefix); v != "" {
		requested := requestedAgent(labels)
		return workerAgent{name: v, fallback: true, requested: requested, fallbackFor: requested}
	}
	return workerAgent{name: requestedAgent(labels)}
}

func hasRuntimeOverride(labels []string) bool {
	return slices.ContainsFunc(labels, func(l string) bool {
		return strings.EqualFold(strings.TrimSpace(l), dispatch.RuntimeOverrideLabel)
	})
}

// agentFamilyLookup is implemented by listers that know the configured agents
// (StoreLister). Without it, or for an unconfigured name, the family is read
// from the name's prefix.
type agentFamilyLookup interface {
	AgentFamily(name string) (string, bool)
	DefaultAgentFamily() (string, bool)
}

// agentRuntime returns the runtime family to display for an agent name, from
// the registry when lister can look it up.
func agentRuntime(lister any, name string) string {
	if reg, ok := lister.(agentFamilyLookup); ok {
		if family, ok := reg.AgentFamily(name); ok {
			return family
		}
	}
	return resolveRuntime([]string{"runtime:" + name})
}

// liveWindowRuntime returns the runtime family of a card's live window: that of
// the launched-agent: record, or without one that of the worker agent named by
// the card. A name that is not configured, a stale record included, gets the
// default agent's family. Without a registry the family is read from the worker
// name's prefix.
func liveWindowRuntime(lister any, labels []string, worker string) string {
	if reg, ok := lister.(agentFamilyLookup); ok {
		name := labelValue(labels, dispatch.LaunchedAgentLabelPrefix)
		if name == "" {
			name = worker
		}
		if family, ok := reg.AgentFamily(name); ok {
			return family
		}
		if family, ok := reg.DefaultAgentFamily(); ok {
			return family
		}
	}
	return agentRuntime(lister, worker)
}

// resolveRuntime returns the runtime family named by a card's runtime:<v>
// label, by prefix. The value may be a bare family (claude) or an agent name
// built on top of one (claude-director). Per docs/WORKFLOW.md §11 ("Nothing is
// ever parsed from titles or descriptions"), there is no title-tag fallback: a
// card with no runtime label, or an unrecognized value, displays no runtime.
func resolveRuntime(labels []string) string {
	v := requestedAgent(labels)
	for _, family := range runtimeFamilies {
		if strings.HasPrefix(v, family) {
			return family
		}
	}
	return ""
}

// resolveModel returns the model to display for a card, read exclusively
// from its model:<v> label. Model names are an open value space (any string
// a user puts in config), so there is no whitelist: whatever the label says
// is rendered as-is (trimmed, lowercased).
func resolveModel(labels []string) string {
	return labelValue(labels, "model:")
}

// resolveEffort returns the effort level to display for a card, read
// exclusively from its effort:<v> label. Like resolveModel, this is an open
// value space with no whitelist.
func resolveEffort(labels []string) string {
	return labelValue(labels, "effort:")
}

// isDirectorCard reports whether a card's role:<name> label is "director".
// Director meta-work is excluded from all dashboard columns. Per
// docs/WORKFLOW.md §11, role selection reads only the role: label — never
// title prose.
func isDirectorCard(labels []string) bool {
	return resolveRole(labels) == "director"
}

// isHumanLabeled reports whether a card carries the "human" label, i.e. the
// dispatcher has escalated it for a human decision (internal/dispatch's
// humanLabel constant).
func isHumanLabeled(labels []string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), "human") {
			return true
		}
	}
	return false
}

// knownRoles is the set of role tags surfaced as `role` on a card. We avoid
// embedding orcha/internal/roles to keep this package handler-only and to
// allow tests to run without bd available.
var knownRoles = map[string]struct{}{
	"programmer": {},
	"qa":         {},
	"it":         {},
	"director":   {},
}

// resolveRole returns the role to display for a card, read exclusively from
// its role:<v> label. Per docs/WORKFLOW.md §11 ("Nothing is ever parsed from
// titles or descriptions"), there is no title-tag fallback: a card with no
// role label, or an unrecognized value, displays no role.
func resolveRole(labels []string) string {
	const prefix = "role:"
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if !strings.HasPrefix(l, prefix) {
			continue
		}
		v := strings.TrimSpace(l[len(prefix):])
		if _, ok := knownRoles[v]; ok {
			return v
		}
	}
	return ""
}

func writeJSONError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: err.Error()})
}

type noopWriter struct{}

func (noopWriter) Write(p []byte) (int, error) { return len(p), nil }

// StoreLister implements Lister directly against a trackerstore.Store,
// replacing the bd-subprocess CommandLister. It shares the daemon's single
// open bdd handle instead of shelling out to `bd` per request.
type StoreLister struct {
	Store *trackerstore.Store
	// IssueLabels are AND-filtered into ReadyCards so the status API mirrors
	// the daemon's dispatchable queue.
	IssueLabels []string
	// Registry resolves agent names to families; nil reads the name prefix.
	Registry *agentcfg.Registry
}

// AgentFamily implements agentFamilyLookup.
func (s *StoreLister) AgentFamily(name string) (string, bool) {
	if s.Registry == nil {
		return "", false
	}
	a, ok := s.Registry.Get(name)
	if !ok {
		return "", false
	}
	return familyToString(a.Family), true
}

// DefaultAgentFamily implements agentFamilyLookup.
func (s *StoreLister) DefaultAgentFamily() (string, bool) {
	if s.Registry == nil || s.Registry.Default() == nil {
		return "", false
	}
	return familyToString(s.Registry.Default().Family), true
}

// Ready returns dispatchable cards. bdd's ReadyCards predicate already
// restricts results to active-status, unassigned, human-unlabeled cards
// whose parents are all done, matching what the CLI's `bd ready` used to
// filter for by hand.
func (l *StoreLister) Ready(ctx context.Context) ([]Record, error) {
	cards, err := l.Store.ReadyCards(ctx, l.IssueLabels, 0)
	if err != nil {
		return nil, err
	}
	return recordsFromCards(cards), nil
}

func (l *StoreLister) InFlight(ctx context.Context) ([]Record, error) {
	cards, err := l.Store.ListByStatus(ctx, bdd.StatusOpen, bdd.StatusInProgress, bdd.StatusBlocked, bdd.StatusDeferred)
	if err != nil {
		return nil, err
	}
	return recordsFromCards(cards), nil
}

func (l *StoreLister) AwaitingReview(ctx context.Context) ([]Record, error) {
	cards, err := l.Store.ListByStatus(ctx, bdd.StatusAwaitingReview)
	if err != nil {
		return nil, err
	}
	return recordsFromCards(cards), nil
}

// ReviewRoundForImpl locates implID's linked review card via its
// review-of:<id> label — the only 2.0 linkage mechanism (docs/WORKFLOW.md;
// never parsed from title prose) — and derives its round from the review
// card's own audit trail (dispatch.ReviewRoundFromEvents). Searches across
// all statuses, including closed/done cards, since a resolved review can
// still be the most recent one for a bounced-back implementation. Returns
// (0, false) when no review card exists yet for implID. If more than one
// review card carries the label (the daemon treats this as an escalation
// case and normally prevents it), the most recently created one is used.
func (l *StoreLister) ReviewRoundForImpl(ctx context.Context, implID string) (int, bool) {
	cards, err := l.Store.ListCards(ctx, bdd.ListOptions{Labels: []string{dispatch.ReviewOfLabel(implID)}, All: true})
	if err != nil || len(cards) == 0 {
		return 0, false
	}
	review := cards[0]
	for _, c := range cards[1:] {
		if c.CreatedAt.After(review.CreatedAt) {
			review = c
		}
	}
	events, err := l.Store.Events(ctx, review.ID)
	if err != nil {
		return 0, false
	}
	return dispatch.ReviewRoundFromEvents(events), true
}

func (l *StoreLister) Closed(ctx context.Context) ([]Record, error) {
	cards, err := l.Store.ListByStatus(ctx, bdd.StatusClosed)
	if err != nil {
		return nil, err
	}
	return recordsFromCards(cards), nil
}

// Notes returns cardID's notes, satisfying issueNoteLister so
// IssueDetailHandler can read the escalation reason recorded by HumanCard.
func (l *StoreLister) Notes(ctx context.Context, cardID string) ([]bdd.Note, error) {
	return l.Store.Notes(ctx, cardID)
}

// Attachments returns cardID's attachments, satisfying issueAttachmentLister
// so IssueDetailHandler can surface them to the dashboard.
func (l *StoreLister) Attachments(ctx context.Context, cardID string) ([]bdd.Attachment, error) {
	return l.Store.Attachments(ctx, cardID)
}

// UpdateCard applies in to id through the shared store handle, satisfying
// RuntimeCardStore so the card runtime PATCH handler can read and mutate the
// card via a single IssueRuntimeStore value.
func (l *StoreLister) UpdateCard(ctx context.Context, id string, in bdd.UpdateCard) (*bdd.Card, error) {
	return l.Store.UpdateCard(ctx, id, in)
}

// Show returns one card's full-fat record.
func (l *StoreLister) Show(ctx context.Context, id string) (Record, error) {
	card, err := l.Store.GetCard(ctx, id)
	if err != nil {
		return Record{}, err
	}
	return recordFromCard(*card), nil
}

// recordFromCard projects a bdd.Card (and its parent edges, when present)
// into a Record.
func recordFromCard(c bdd.Card) Record {
	rec := Record{
		ID:          c.ID,
		Title:       c.Title,
		Status:      string(c.Status),
		Assignee:    c.Assignee,
		Worktree:    c.Worktree,
		Description: c.Description,
		Labels:      append([]string(nil), c.Labels...),
		Priority:    int(c.Priority),
		IssueType:   string(c.Type),
		CreatedAt:   c.CreatedAt,
		UpdatedAt:   c.UpdatedAt,
		Owner:       c.Owner,
	}
	if c.StartedAt != nil {
		rec.StartedAt = *c.StartedAt
	}
	if c.ClosedAt != nil {
		rec.ClosedAt = *c.ClosedAt
	}
	if len(c.Parents) > 0 {
		rec.Dependencies = make([]Record, 0, len(c.Parents))
		for _, p := range c.Parents {
			rec.Dependencies = append(rec.Dependencies, Record{ID: p.ID, Title: p.Title, Status: string(p.Status), IssueType: string(p.Type)})
		}
	}
	return rec
}

func recordsFromCards(cards []bdd.Card) []Record {
	out := make([]Record, 0, len(cards))
	for _, c := range cards {
		out = append(out, recordFromCard(c))
	}
	return out
}
