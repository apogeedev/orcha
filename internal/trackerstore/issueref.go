package trackerstore

import (
	"time"

	"github.com/apogeedev/bdd"
)

// IssueRef is the minimal issue payload consumed by the dispatch loop, the
// classifier, and the web API. It is a projection of bdd.Card, formerly
// defined in the deleted internal/bdwatch package.
type IssueRef struct {
	ID          string
	Title       string
	Description string
	// Priority mirrors bdd's numeric priority (0=critical, ascending = lower
	// urgency, default 2).
	Priority int
	// IssueType is the card type (task, bug, feature, ...).
	IssueType string
	// Status is the card status string (open, in_progress, ...).
	Status string
	// CreatedAt is used as a starvation-guard tie-break when sorting ready
	// issues.
	CreatedAt time.Time
	// Labels are the labels attached to the card.
	Labels []string
}

// RefFromCard projects a bdd.Card into an IssueRef.
func RefFromCard(c bdd.Card) IssueRef {
	return IssueRef{
		ID:          c.ID,
		Title:       c.Title,
		Description: c.Description,
		Priority:    int(c.Priority),
		IssueType:   string(c.Type),
		Status:      string(c.Status),
		CreatedAt:   c.CreatedAt,
		Labels:      append([]string(nil), c.Labels...),
	}
}

// RefsFromCards projects a slice of cards into IssueRefs.
func RefsFromCards(cards []bdd.Card) []IssueRef {
	refs := make([]IssueRef, 0, len(cards))
	for _, c := range cards {
		refs = append(refs, RefFromCard(c))
	}
	return refs
}
