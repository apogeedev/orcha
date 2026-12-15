package roles

import (
	"context"
	"testing"

	"orcha/internal/trackerstore"

	"github.com/apogeedev/bdd"
)

func newRoleStore(t *testing.T) *trackerstore.Store {
	t.Helper()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: t.TempDir(), Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	store := trackerstore.NewWithDB(db)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func putRoleRune(t *testing.T, store *trackerstore.Store, name, title, body string) {
	t.Helper()
	if _, err := store.DB().PutRune(context.Background(), bdd.PutRune{
		Key:  "role/" + name,
		Kind: "role",
		Mutation: bdd.RuneMutation{
			Title: &title,
			Body:  &body,
		},
		Actor: "test",
	}); err != nil {
		t.Fatalf("PutRune(%s) error = %v", name, err)
	}
}

func TestDiscoverWithStoreReadsRoleRunes(t *testing.T) {
	t.Parallel()
	store := newRoleStore(t)

	putRoleRune(t, store, "programmer", "Programmer", "Writes Go code.")
	putRoleRune(t, store, "qa", "Quality assurance", "Owns e2e tests.")

	d := NewDiscoverer("", WithStore(store), WithCacheTTL(0))
	got, err := d.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Discover() = %d roles, want 2: %+v", len(got), got)
	}

	byTag := make(map[string]Role, len(got))
	for _, r := range got {
		byTag[r.Tag] = r
	}
	prog, ok := byTag["programmer"]
	if !ok {
		t.Fatalf("Discover() missing programmer tag: %+v", got)
	}
	if prog.BdID != "role/programmer" {
		t.Fatalf("programmer BdID = %q, want role/programmer", prog.BdID)
	}
	if prog.Description != "Writes Go code." {
		t.Fatalf("programmer Description = %q", prog.Description)
	}
	if prog.Title != "Programmer" {
		t.Fatalf("programmer Title = %q, want descriptive rune title", prog.Title)
	}
}
