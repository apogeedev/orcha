// Package trackerstore wraps the bdd Go library (github.com/apogeedev/bdd) with
// the tracker operations the orcha daemon and web API need. It replaces the
// former bd-subprocess clients (internal/bdclient, internal/bdenv,
// internal/bdwatch): the daemon owns a single *bdd.DB handle opened once at
// startup, and every read/mutation goes through the library instead of
// shelling out to the bd binary.
//
// The facade is intentionally thin: methods accept and return bdd types
// (bdd.Card, bdd.ListOptions, ...) directly, and bdd sentinel errors
// (bdd.ErrNotFound, bdd.ErrClaimed, bdd.ErrInvalidTransition, bdd.ErrCycle,
// ...) propagate unchanged so callers can branch on them with errors.Is.
//
// The library path does not fire bd CLI hooks; that is acceptable because the
// orcha 2.0 dispatch loop is poll-based.
package trackerstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/apogeedev/bdd"
)

// DefaultActor is recorded on daemon-initiated mutations when the caller does
// not supply an actor.
const DefaultActor = "orcha-daemon"

// Store is a typed facade over an open bdd workspace database. It is safe for
// concurrent use; the daemon opens one Store at startup and shares it.
type Store struct {
	db    *bdd.DB
	actor string
}

// Open resolves and opens the bdd workspace database under workspace
// (<workspace>/.bdd/bdd.sqlite, walking upward per bdd discovery rules). It
// fails fast with an actionable message when the on-disk schema does not
// match this build's bdd library: an outdated schema must be upgraded with
// `bdd status --upgrade` before the daemon starts.
func Open(ctx context.Context, workspace string) (*Store, error) {
	db, err := bdd.Open(ctx, bdd.OpenOptions{Workspace: workspace})
	if err != nil {
		if errors.Is(err, bdd.ErrSchemaTooNew) {
			return nil, fmt.Errorf("trackerstore: workspace %s uses a schema newer than this orcha build supports; upgrade orcha (or use a matching bdd): %w", workspace, err)
		}
		return nil, fmt.Errorf("trackerstore: open workspace %s: %w", workspace, err)
	}

	onDisk, current, err := db.SchemaVersions(ctx)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("trackerstore: read schema version of %s: %w", db.Path(), err)
	}
	if onDisk < current {
		_ = db.Close()
		return nil, fmt.Errorf("trackerstore: database %s has schema version %d but this build expects %d; run `bdd status --upgrade` in the workspace, then restart the daemon: %w",
			db.Path(), onDisk, current, bdd.ErrSchemaTooOld)
	}

	return &Store{db: db, actor: DefaultActor}, nil
}

// NewWithDB wraps an already-open bdd handle. Intended for tests that create
// a temp workspace with bdd.Init.
func NewWithDB(db *bdd.DB) *Store {
	return &Store{db: db, actor: DefaultActor}
}

// Close releases the underlying database handle.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the underlying bdd handle for callers that need operations not
// wrapped here.
func (s *Store) DB() *bdd.DB { return s.db }

// Path returns the resolved filesystem path of the workspace database.
func (s *Store) Path() string { return s.db.Path() }

// Actor returns the actor recorded on daemon-initiated mutations.
func (s *Store) Actor() string { return s.actor }

// --- Card reads ---

// GetCard returns the full record for id, including labels and edges.
func (s *Store) GetCard(ctx context.Context, id string) (*bdd.Card, error) {
	return s.db.GetCard(ctx, id)
}

// ReadyCards returns cards eligible for dispatch per bdd's readiness
// predicate (active status, unassigned, no human label, all parents done),
// AND-filtered by labels.
func (s *Store) ReadyCards(ctx context.Context, labels []string, limit int) ([]bdd.Card, error) {
	return s.db.ReadyCards(ctx, bdd.ReadyOptions{Labels: labels, Limit: limit})
}

// ListCards lists cards per opts (see bdd.ListOptions).
func (s *Store) ListCards(ctx context.Context, opts bdd.ListOptions) ([]bdd.Card, error) {
	return s.db.ListCards(ctx, opts)
}

// ListByStatus lists all cards in the given statuses.
func (s *Store) ListByStatus(ctx context.Context, statuses ...bdd.Status) ([]bdd.Card, error) {
	return s.db.ListCards(ctx, bdd.ListOptions{Statuses: statuses})
}

// SearchCards searches cards per opts (see bdd.SearchOptions).
func (s *Store) SearchCards(ctx context.Context, opts bdd.SearchOptions) ([]bdd.Card, error) {
	return s.db.SearchCards(ctx, opts)
}

// Notes returns every note attached to cardID, in chronological order.
func (s *Store) Notes(ctx context.Context, cardID string) ([]bdd.Note, error) {
	return s.db.Notes(ctx, cardID)
}

// Attachments returns every attachment on cardID, oldest first.
func (s *Store) Attachments(ctx context.Context, cardID string) ([]bdd.Attachment, error) {
	return s.db.Attachments(ctx, cardID)
}

// Attachment returns the metadata for the attachment identified by uuid.
func (s *Store) Attachment(ctx context.Context, uuid string) (*bdd.Attachment, error) {
	return s.db.Attachment(ctx, uuid)
}

// AttachmentData returns the raw bytes for the attachment identified by uuid.
func (s *Store) AttachmentData(ctx context.Context, uuid string) ([]byte, error) {
	return s.db.AttachmentData(ctx, uuid)
}

// Events returns cardID's append-only audit trail.
func (s *Store) Events(ctx context.Context, cardID string) ([]bdd.Event, error) {
	return s.db.Events(ctx, cardID)
}

// --- Card mutations ---

// CreateCard creates a new card.
func (s *Store) CreateCard(ctx context.Context, in bdd.CreateCard) (*bdd.Card, error) {
	return s.db.CreateCard(ctx, in)
}

// UpdateCard applies in to id; nil pointer fields are left unchanged.
// Worktree set/clear rides on bdd.UpdateCard.Worktree / ClearWorktree.
func (s *Store) UpdateCard(ctx context.Context, id string, in bdd.UpdateCard) (*bdd.Card, error) {
	if in.Actor == "" {
		in.Actor = s.actor
	}
	return s.db.UpdateCard(ctx, id, in)
}

// SetWorktree records the worktree path on the card.
func (s *Store) SetWorktree(ctx context.Context, id, worktree string) (*bdd.Card, error) {
	return s.UpdateCard(ctx, id, bdd.UpdateCard{Worktree: &worktree})
}

// ClearWorktree clears the worktree recorded on the card.
func (s *Store) ClearWorktree(ctx context.Context, id string) (*bdd.Card, error) {
	return s.UpdateCard(ctx, id, bdd.UpdateCard{ClearWorktree: true})
}

// ClaimCard claims id for actor (in_progress + assignee). Claiming a card
// already claimed by another actor returns bdd.ErrClaimed.
func (s *Store) ClaimCard(ctx context.Context, id, actor string) (*bdd.Card, error) {
	if actor == "" {
		actor = s.actor
	}
	return s.db.ClaimCard(ctx, id, actor)
}

// ReleaseCard returns an abandoned in-progress card to open, clearing
// assignee and started_at.
func (s *Store) ReleaseCard(ctx context.Context, id, actor, reason string) (*bdd.Card, error) {
	if actor == "" {
		actor = s.actor
	}
	return s.db.ReleaseCard(ctx, id, bdd.ReleaseCard{Actor: actor, Reason: reason})
}

// ReopenCard reopens a done-category card.
func (s *Store) ReopenCard(ctx context.Context, id, actor string) (*bdd.Card, error) {
	if actor == "" {
		actor = s.actor
	}
	return s.db.ReopenCard(ctx, id, actor)
}

// CloseCard closes id, recording reason as a note when non-empty. Idempotent
// on already-closed cards.
func (s *Store) CloseCard(ctx context.Context, id, actor, reason string) (*bdd.Card, error) {
	if actor == "" {
		actor = s.actor
	}
	return s.db.CloseCard(ctx, id, bdd.CloseCard{Actor: actor, Reason: reason})
}

// HumanCard parks id for human decision: adds the "human" label and records
// reason as a note.
func (s *Store) HumanCard(ctx context.Context, id, actor, reason string) (*bdd.Card, error) {
	if actor == "" {
		actor = s.actor
	}
	return s.db.HumanCard(ctx, id, actor, reason)
}

// AddLabel idempotently adds label to id.
func (s *Store) AddLabel(ctx context.Context, id, label string) (*bdd.Card, error) {
	return s.db.AddLabel(ctx, id, label, s.actor)
}

// RemoveLabel idempotently removes label from id.
func (s *Store) RemoveLabel(ctx context.Context, id, label string) (*bdd.Card, error) {
	return s.db.RemoveLabel(ctx, id, label, s.actor)
}

// AddParent adds a blocking edge: parentID must close before childID is
// ready. Cycles return bdd.ErrCycle.
func (s *Store) AddParent(ctx context.Context, childID, parentID string) error {
	return s.db.AddParent(ctx, childID, parentID, s.actor)
}

// AddNote appends a note to cardID.
func (s *Store) AddNote(ctx context.Context, cardID, body string) (*bdd.Note, error) {
	return s.db.AddNote(ctx, bdd.AddNote{CardID: cardID, Body: body, Author: s.actor})
}

// --- Runes ---

// ListRunes lists rune summaries per q.
func (s *Store) ListRunes(ctx context.Context, q bdd.RuneQuery) ([]bdd.RuneSummary, error) {
	return s.db.ListRunes(ctx, q)
}

// GetRune returns the full rune stored under key ("<kind>/<name>").
func (s *Store) GetRune(ctx context.Context, key string) (*bdd.Rune, error) {
	return s.db.GetRune(ctx, key)
}

// PutRune creates or updates the rune identified by in.Key, defaulting Actor
// to the store's configured actor when the caller leaves it unset.
func (s *Store) PutRune(ctx context.Context, in bdd.PutRune) (*bdd.Rune, error) {
	if in.Actor == "" {
		in.Actor = s.actor
	}
	return s.db.PutRune(ctx, in)
}
