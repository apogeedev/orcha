package trackerstore

// These tests exercise the store against a real temp workspace created with
// bdd.Init. Everything runs in-process through the bdd Go library — no bd or
// bdd subprocess is ever spawned.

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"
	_ "modernc.org/sqlite"
)

// newTestStore creates a fresh bdd workspace under a temp dir and returns a
// Store over it plus the workspace dir.
func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: dir, Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	store := NewWithDB(db)
	t.Cleanup(func() { _ = store.Close() })
	return store, dir
}

func mustCreate(t *testing.T, store *Store, title string) *bdd.Card {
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

func readyIDs(t *testing.T, store *Store) map[string]bool {
	t.Helper()
	cards, err := store.ReadyCards(context.Background(), nil, 0)
	if err != nil {
		t.Fatalf("ReadyCards() error = %v", err)
	}
	ids := make(map[string]bool, len(cards))
	for _, c := range cards {
		ids[c.ID] = true
	}
	return ids
}

func TestStoreCardLifecycle(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	ctx := context.Background()

	card := mustCreate(t, store, "[programmer] implement widget")
	if card.Status != bdd.StatusOpen {
		t.Fatalf("new card status = %s, want open", card.Status)
	}

	// Ready listing includes the fresh card.
	if ids := readyIDs(t, store); !ids[card.ID] {
		t.Fatalf("ReadyCards() missing fresh card %s", card.ID)
	}

	// Claim moves it to in_progress and out of ready.
	claimed, err := store.ClaimCard(ctx, card.ID, "worker-1")
	if err != nil {
		t.Fatalf("ClaimCard() error = %v", err)
	}
	if claimed.Status != bdd.StatusInProgress || claimed.Assignee != "worker-1" {
		t.Fatalf("claimed = (%s, %s), want (in_progress, worker-1)", claimed.Status, claimed.Assignee)
	}
	if ids := readyIDs(t, store); ids[card.ID] {
		t.Fatalf("ReadyCards() still lists claimed card %s", card.ID)
	}

	// Claiming for another actor surfaces bdd.ErrClaimed.
	if _, err := store.ClaimCard(ctx, card.ID, "worker-2"); !errors.Is(err, bdd.ErrClaimed) {
		t.Fatalf("ClaimCard(other actor) error = %v, want bdd.ErrClaimed", err)
	}

	// Release returns it to the ready pool with assignee cleared.
	released, err := store.ReleaseCard(ctx, card.ID, "worker-1", "requeueing")
	if err != nil {
		t.Fatalf("ReleaseCard() error = %v", err)
	}
	if released.Status != bdd.StatusOpen || released.Assignee != "" {
		t.Fatalf("released = (%s, %q), want (open, \"\")", released.Status, released.Assignee)
	}
	if ids := readyIDs(t, store); !ids[card.ID] {
		t.Fatalf("ReadyCards() missing released card %s", card.ID)
	}

	// Close is terminal and idempotent; reopen brings it back.
	closed, err := store.CloseCard(ctx, card.ID, "", "done")
	if err != nil {
		t.Fatalf("CloseCard() error = %v", err)
	}
	if closed.Status != bdd.StatusClosed || closed.ClosedAt == nil {
		t.Fatalf("closed = (%s, %v), want closed with ClosedAt", closed.Status, closed.ClosedAt)
	}
	if _, err := store.CloseCard(ctx, card.ID, "", ""); err != nil {
		t.Fatalf("CloseCard() second call error = %v, want idempotent nil", err)
	}
	reopened, err := store.ReopenCard(ctx, card.ID, "")
	if err != nil {
		t.Fatalf("ReopenCard() error = %v", err)
	}
	if reopened.Status != bdd.StatusOpen {
		t.Fatalf("reopened status = %s, want open", reopened.Status)
	}
}

func TestStoreLabelsAndNotes(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	ctx := context.Background()

	card := mustCreate(t, store, "label target")

	if _, err := store.AddLabel(ctx, card.ID, "review-approved"); err != nil {
		t.Fatalf("AddLabel() error = %v", err)
	}
	got, err := store.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatalf("GetCard() error = %v", err)
	}
	if len(got.Labels) != 1 || got.Labels[0] != "review-approved" {
		t.Fatalf("Labels = %v, want [review-approved]", got.Labels)
	}

	if _, err := store.RemoveLabel(ctx, card.ID, "review-approved"); err != nil {
		t.Fatalf("RemoveLabel() error = %v", err)
	}
	got, err = store.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatalf("GetCard() error = %v", err)
	}
	if len(got.Labels) != 0 {
		t.Fatalf("Labels after remove = %v, want empty", got.Labels)
	}

	if _, err := store.AddNote(ctx, card.ID, "progress update"); err != nil {
		t.Fatalf("AddNote() error = %v", err)
	}
	notes, err := store.Notes(ctx, card.ID)
	if err != nil {
		t.Fatalf("Notes() error = %v", err)
	}
	if len(notes) != 1 || notes[0].Body != "progress update" || notes[0].Author != DefaultActor {
		t.Fatalf("Notes = %+v, want one note by %s", notes, DefaultActor)
	}

	events, err := store.Events(ctx, card.ID)
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	if len(events) == 0 {
		t.Fatal("Events() empty, want audit trail entries")
	}
}

func TestStoreParentEdgeGatesReadiness(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	ctx := context.Background()

	parent := mustCreate(t, store, "blocking parent")
	child := mustCreate(t, store, "gated child")

	if err := store.AddParent(ctx, child.ID, parent.ID); err != nil {
		t.Fatalf("AddParent() error = %v", err)
	}

	// A cycle is rejected with the bdd sentinel.
	if err := store.AddParent(ctx, parent.ID, child.ID); !errors.Is(err, bdd.ErrCycle) {
		t.Fatalf("AddParent(cycle) error = %v, want bdd.ErrCycle", err)
	}

	ids := readyIDs(t, store)
	if ids[child.ID] {
		t.Fatalf("child %s ready while parent open", child.ID)
	}
	if !ids[parent.ID] {
		t.Fatalf("parent %s not ready", parent.ID)
	}

	if _, err := store.CloseCard(ctx, parent.ID, "", ""); err != nil {
		t.Fatalf("CloseCard(parent) error = %v", err)
	}
	if ids := readyIDs(t, store); !ids[child.ID] {
		t.Fatalf("child %s not ready after parent closed", child.ID)
	}
}

func TestStoreWorktreeSetAndClear(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	ctx := context.Background()

	card := mustCreate(t, store, "worktree target")

	updated, err := store.SetWorktree(ctx, card.ID, "/tmp/wt/orcha-1")
	if err != nil {
		t.Fatalf("SetWorktree() error = %v", err)
	}
	if updated.Worktree != "/tmp/wt/orcha-1" {
		t.Fatalf("Worktree = %q, want /tmp/wt/orcha-1", updated.Worktree)
	}

	cleared, err := store.ClearWorktree(ctx, card.ID)
	if err != nil {
		t.Fatalf("ClearWorktree() error = %v", err)
	}
	if cleared.Worktree != "" {
		t.Fatalf("Worktree after clear = %q, want empty", cleared.Worktree)
	}
}

func TestStoreHumanCard(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	ctx := context.Background()

	card := mustCreate(t, store, "needs human")
	flagged, err := store.HumanCard(ctx, card.ID, "", "ambiguous requirements")
	if err != nil {
		t.Fatalf("HumanCard() error = %v", err)
	}
	found := false
	for _, l := range flagged.Labels {
		if l == bdd.HumanLabel {
			found = true
		}
	}
	if !found {
		t.Fatalf("Labels = %v, want %q present", flagged.Labels, bdd.HumanLabel)
	}
	if ids := readyIDs(t, store); ids[card.ID] {
		t.Fatalf("human-flagged card %s still ready", card.ID)
	}
}

func TestStorePutRune(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	ctx := context.Background()

	title := "[role] Programmer — Go implementor"
	body := "Writes Go code."
	created, err := store.PutRune(ctx, bdd.PutRune{
		Key:  "role/programmer",
		Kind: "role",
		Mutation: bdd.RuneMutation{
			Title: &title,
			Body:  &body,
		},
	})
	if err != nil {
		t.Fatalf("PutRune(create) error = %v", err)
	}
	if created.CreatedBy != DefaultActor {
		t.Errorf("CreatedBy = %q, want default actor %q", created.CreatedBy, DefaultActor)
	}

	updatedBody := "Writes Go code and tests."
	updated, err := store.PutRune(ctx, bdd.PutRune{
		Key:  "role/programmer",
		Kind: "role",
		Mutation: bdd.RuneMutation{
			Body: &updatedBody,
		},
	})
	if err != nil {
		t.Fatalf("PutRune(update) error = %v", err)
	}
	if updated.Body != updatedBody {
		t.Errorf("Body = %q, want %q", updated.Body, updatedBody)
	}
	if updated.Title != title {
		t.Errorf("Title = %q, want unchanged %q", updated.Title, title)
	}

	got, err := store.GetRune(ctx, "role/programmer")
	if err != nil {
		t.Fatalf("GetRune() error = %v", err)
	}
	if got.Body != updatedBody {
		t.Errorf("GetRune Body = %q, want %q", got.Body, updatedBody)
	}
}

func TestOpenAbortsOnOutdatedSchema(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: dir, Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// Rewind the on-disk schema version so the workspace looks like it was
	// written by an older bdd build.
	raw, err := sql.Open("sqlite", filepath.Join(dir, ".bdd", "bdd.sqlite"))
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	_, err = Open(context.Background(), dir)
	if err == nil {
		t.Fatal("Open() error = nil, want schema-too-old failure")
	}
	if !errors.Is(err, bdd.ErrSchemaTooOld) {
		t.Fatalf("Open() error = %v, want bdd.ErrSchemaTooOld", err)
	}
	if !strings.Contains(err.Error(), "bdd status --upgrade") {
		t.Fatalf("Open() error = %q, want mention of `bdd status --upgrade`", err)
	}
}

func TestOpenRoundTripsInitializedWorkspace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: dir, Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	store, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()

	if _, err := store.CreateCard(context.Background(), bdd.CreateCard{
		Title: "post-open card", Type: bdd.CardTypeTask, CreatedBy: "test",
	}); err != nil {
		t.Fatalf("CreateCard() after Open error = %v", err)
	}
}
