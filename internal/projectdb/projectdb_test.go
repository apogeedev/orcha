package projectdb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrefix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"orcha", "orcha"}, {"Demo App", "demo-app"}, {"123 app", "app"},
		{"---weird---", "weird"}, {"Café", "caf"}, {"東京", "bdd"}, {"", "bdd"},
	} {
		if got := Prefix(tc.in); got != tc.want {
			t.Errorf("Prefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := Prefix(strings.Repeat("a", 100)); len(got) != 32 {
		t.Errorf("long prefix length = %d, want 32", len(got))
	}
}

func TestInitCreatesWorkspaceForNonASCIIname(t *testing.T) {
	dir := t.TempDir()
	prefix, err := Init(context.Background(), InitOptions{ProjectDir: dir, Name: "Café"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if prefix != "caf" {
		t.Fatalf("prefix = %q, want caf", prefix)
	}
	if _, err := os.Stat(filepath.Join(dir, ".bdd", "bdd.sqlite")); err != nil {
		t.Fatalf("workspace database missing: %v", err)
	}
}

func TestInitCreatesBDDWorkspaceAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	prefix, err := Init(context.Background(), InitOptions{ProjectDir: dir, Name: "Demo App"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if prefix != "demo-app" {
		t.Fatalf("prefix = %q, want demo-app", prefix)
	}
	path := filepath.Join(dir, ".bdd", "bdd.sqlite")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("workspace database missing: %v", err)
	}
	if _, err := Init(context.Background(), InitOptions{ProjectDir: dir, Name: "Demo App"}); err != nil {
		t.Fatalf("second Init: %v", err)
	}
}

func TestInitRequiresProjectDirectoryAndName(t *testing.T) {
	t.Parallel()
	if _, err := Init(context.Background(), InitOptions{Name: "demo"}); err == nil {
		t.Fatal("Init without ProjectDir succeeded")
	}
	if _, err := Init(context.Background(), InitOptions{ProjectDir: t.TempDir()}); err == nil {
		t.Fatal("Init without Name succeeded")
	}
}
