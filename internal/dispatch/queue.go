package dispatch

import (
	"sort"
	"strings"

	"orcha/internal/trackerstore"

	"github.com/apogeedev/bdd"
)

// Dispatch queue tiers, most urgent first. Implementation resumes are handled
// before the ready queue and never appear here.
const (
	tierReview = iota
	tierP0
	tierBug
	tierRest
)

func tierOfLabels(labels []string, issueType string, priority int) int {
	switch {
	case IsReviewCard(labels):
		return tierReview
	case priority == 0:
		return tierP0
	case strings.EqualFold(issueType, string(bdd.CardTypeBug)):
		return tierBug
	default:
		return tierRest
	}
}

// Sort orders refs in dispatch-priority order: review cards, then P0 cards,
// then bugs, then everything else; within a tier by numeric priority
// ascending, then oldest creation time, then ID for determinism.
func Sort(refs []trackerstore.IssueRef) {
	sort.SliceStable(refs, func(i, j int) bool {
		a, b := refs[i], refs[j]
		ta := tierOfLabels(a.Labels, a.IssueType, a.Priority)
		tb := tierOfLabels(b.Labels, b.IssueType, b.Priority)
		if ta != tb {
			return ta < tb
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}

// sortCards orders ready cards in dispatch-priority order (same rule as Sort).
func sortCards(cards []bdd.Card) {
	sort.SliceStable(cards, func(i, j int) bool {
		a, b := cards[i], cards[j]
		ta := tierOfLabels(a.Labels, string(a.Type), int(a.Priority))
		tb := tierOfLabels(b.Labels, string(b.Type), int(b.Priority))
		if ta != tb {
			return ta < tb
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}
