package dispatch

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/apogeedev/bdd"
)

// FallbackAgentLabelPrefix marks a card whose latest fresh launch used a
// fallback agent instead of the one named by runtime:.
const FallbackAgentLabelPrefix = "fallback-agent:"

// LaunchedAgentLabelPrefix records the agent of the card's latest window.
const LaunchedAgentLabelPrefix = "launched-agent:"

// FallbackFromLabelPrefix records, for the dashboard, which agent the latest
// window's fallback replaced. A runtime edit writes it when it has to drop
// fallback-agent:; it is meaningful only while runtime-override is present.
const FallbackFromLabelPrefix = "launched-fallback-for:"

// RuntimeOverrideLabel marks a card whose runtime: label a human changed and
// that has not been launched since: its next launch re-evaluates fallback.
const RuntimeOverrideLabel = "runtime-override"

// RuntimeEditLabelPrefix identifies the latest dashboard runtime edit. Every
// actual edit writes a new value, so a launch can tell that one happened even
// when all other labels ended up as they were.
const RuntimeEditLabelPrefix = "runtime-edit:"

// OverrideDisplayLabelPrefix records, for the dashboard only, the agent a human
// last chose as the card's runtime. It outlives launches and closing; dispatch
// never reads it to choose an agent.
const OverrideDisplayLabelPrefix = "override:"

// Complete label vocabulary the 2.0 dispatcher attaches meaning to. Role and
// runtime selection read only these labels; nothing is parsed from titles.
const (
	roleLabelPrefix              = "role:"
	runtimeLabelPrefix           = "runtime:"
	modelLabelPrefix             = "model:"
	effortLabelPrefix            = "effort:"
	reviewOfLabelPrefix          = "review-of:"
	fallbackAgentLabelPrefix     = FallbackAgentLabelPrefix
	launchedAgentLabelPrefix     = LaunchedAgentLabelPrefix
	overrideMaxRoundsLabelPrefix = "override-max-rounds:"

	verdictApprovedLabel      = "review-approved"
	verdictChangesNeededLabel = "review-changes-needed"

	humanLabel    = "human"
	selfTestLabel = "orcha-selftest"
)

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), want) {
			return true
		}
	}
	return false
}

// labelValue returns the value of the first label with the given prefix,
// lowercased, or "" when absent.
func labelValue(labels []string, prefix string) string {
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if strings.HasPrefix(l, prefix) {
			if v := strings.TrimSpace(strings.TrimPrefix(l, prefix)); v != "" {
				return v
			}
		}
	}
	return ""
}

func roleOf(c bdd.Card) string    { return labelValue(c.Labels, roleLabelPrefix) }
func runtimeOf(c bdd.Card) string { return labelValue(c.Labels, runtimeLabelPrefix) }
func runtimeEditOf(c bdd.Card) string {
	return labelValue(c.Labels, RuntimeEditLabelPrefix)
}
func fallbackAgentOf(c bdd.Card) string {
	return labelValue(c.Labels, fallbackAgentLabelPrefix)
}
func modelOf(c bdd.Card) string  { return labelValue(c.Labels, modelLabelPrefix) }
func effortOf(c bdd.Card) string { return labelValue(c.Labels, effortLabelPrefix) }

// maxRoundsOverrideOf returns the per-card review-round cap from an
// override-max-rounds:<N> label. ok is false when the label is absent or
// its value is not a positive integer.
func maxRoundsOverrideOf(c bdd.Card) (int, bool) {
	raw := labelValue(c.Labels, overrideMaxRoundsLabelPrefix)
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// reviewTargetOf returns the implementation card ID a review card points at
// via its review-of:<id> label, or "" when the card is not a review card.
func reviewTargetOf(c bdd.Card) string {
	return labelValue(c.Labels, reviewOfLabelPrefix)
}

// IsReviewCard reports whether labels mark a card as a daemon-owned review
// card (it carries a review-of:<id> linkage label).
func IsReviewCard(labels []string) bool {
	return labelValue(labels, reviewOfLabelPrefix) != ""
}

// ReviewOfLabel returns the review-of:<implID> label a review card carries to
// link back to its implementation card. Callers outside this package (e.g.
// the web API) use it to search for a card's linked review by label instead
// of parsing titles.
func ReviewOfLabel(implID string) string {
	return reviewOfLabelPrefix + implID
}

// ReviewRoundFromEvents derives a review card's current round from its own
// audit trail: 1 + the number of times "review-changes-needed" was added.
// The round is never stored on a label (see docs/WORKFLOW.md's "Review
// rounds" section).
func ReviewRoundFromEvents(events []bdd.Event) int {
	return reviewRound(events)
}

func isSelfTest(c bdd.Card) bool { return hasLabel(c.Labels, selfTestLabel) }

// verdictOf returns the review card's current verdict label, or "".
func verdictOf(c bdd.Card) string {
	switch {
	case hasLabel(c.Labels, verdictApprovedLabel):
		return verdictApprovedLabel
	case hasLabel(c.Labels, verdictChangesNeededLabel):
		return verdictChangesNeededLabel
	default:
		return ""
	}
}

// eventAddsLabel reports whether ev is an update event whose payload adds the
// given label (bdd records label changes as {"add_labels": [...]}).
func eventAddsLabel(ev bdd.Event, label string) bool {
	if ev.Action != "update" {
		return false
	}
	var payload struct {
		AddLabels []string `json:"add_labels"`
	}
	if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil {
		return false
	}
	return hasLabel(payload.AddLabels, label)
}

// reviewRound derives the current review round from the review card's audit
// events: 1 + the number of changes-needed verdicts ever applied. The round
// number is never stored on a label.
func reviewRound(events []bdd.Event) int {
	round := 1
	for _, ev := range events {
		if eventAddsLabel(ev, verdictChangesNeededLabel) {
			round++
		}
	}
	return round
}

// lastEnteredAwaitingReview returns the time of the most recent event that
// moved the card into awaiting_review status, or the zero time when the card
// never entered that status via a recorded event.
func lastEnteredAwaitingReview(events []bdd.Event) time.Time {
	var last time.Time
	for _, ev := range events {
		if ev.Action != "update" {
			continue
		}
		var payload struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil {
			continue
		}
		if payload.Status == string(bdd.StatusAwaitingReview) && ev.CreatedAt.After(last) {
			last = ev.CreatedAt
		}
	}
	return last
}

// shortDescription condenses a plain-prose card title into a few words for
// tmux window naming.
func shortDescription(title string) string {
	fields := strings.Fields(title)
	if len(fields) > 5 {
		fields = fields[:5]
	}
	return strings.Join(fields, " ")
}
