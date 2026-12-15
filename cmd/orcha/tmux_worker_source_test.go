package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/apogeedev/bdd"
)

// TestRuntimeLabelValue covers reading the runtime:<agent-name> label, the
// sole source of truth for a card's runtime identity — window titles must
// never be parsed for this.
func TestRuntimeLabelValue(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		want   string
	}{
		{"claude", []string{"role:programmer", "runtime:claude"}, "claude"},
		{"codex", []string{"runtime:codex", "model:gpt-5"}, "codex"},
		{"custom opencode agent", []string{"runtime:opencode-glm"}, "opencode-glm"},
		{"missing", []string{"role:programmer"}, ""},
		{"empty label list", nil, ""},
		{"empty value", []string{"runtime:"}, ""},
		{"uppercase normalized", []string{"Runtime:Claude"}, "claude"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runtimeLabelValue(tc.labels); got != tc.want {
				t.Errorf("runtimeLabelValue(%v) = %q, want %q", tc.labels, got, tc.want)
			}
		})
	}
}

func TestTmuxWorkerSource_AgentNameForCard(t *testing.T) {
	store := newTestTrackerStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	claudeCard, err := store.CreateCard(ctx, bdd.CreateCard{
		Title:  "claude worker",
		Type:   bdd.CardTypeTask,
		Labels: []string{"role:programmer", "runtime:claude"},
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	opencodeCard, err := store.CreateCard(ctx, bdd.CreateCard{
		Title:  "opencode worker",
		Type:   bdd.CardTypeTask,
		Labels: []string{"role:programmer", "runtime:opencode-glm"},
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	noRuntimeCard, err := store.CreateCard(ctx, bdd.CreateCard{
		Title:  "no runtime label",
		Type:   bdd.CardTypeTask,
		Labels: []string{"role:programmer"},
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	src := &tmuxWorkerSource{session: "test", store: store, logger: logger}

	if got := src.agentNameForCard(ctx, claudeCard.ID); got != "claude" {
		t.Errorf("agentNameForCard(claude card) = %q, want %q", got, "claude")
	}
	if got := src.agentNameForCard(ctx, opencodeCard.ID); got != "opencode-glm" {
		t.Errorf("agentNameForCard(opencode card) = %q, want %q", got, "opencode-glm")
	}
	if got := src.agentNameForCard(ctx, noRuntimeCard.ID); got != "" {
		t.Errorf("agentNameForCard(no runtime label) = %q, want empty", got)
	}
	if got := src.agentNameForCard(ctx, "nonexistent-card"); got != "" {
		t.Errorf("agentNameForCard(missing card) = %q, want empty", got)
	}

	// Empty cardID (stale pre-CardID window) must not touch the store at all
	// and must not panic.
	if got := src.agentNameForCard(ctx, ""); got != "" {
		t.Errorf("agentNameForCard(empty cardID) = %q, want empty", got)
	}
}

// TestTmuxWorkerSource_CachesBetweenCalls verifies the cardID->agent lookup
// is cached: once resolved, a later label change on the card does not change
// the cached result, proving the store isn't re-queried on every call (the
// acceptance criterion barring per-tick full-card scans).
func TestTmuxWorkerSource_CachesBetweenCalls(t *testing.T) {
	store := newTestTrackerStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	card, err := store.CreateCard(ctx, bdd.CreateCard{
		Title:  "worker",
		Type:   bdd.CardTypeTask,
		Labels: []string{"runtime:claude"},
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	src := &tmuxWorkerSource{session: "test", store: store, logger: logger}

	if got := src.agentNameForCard(ctx, card.ID); got != "claude" {
		t.Fatalf("first lookup = %q, want %q", got, "claude")
	}

	if _, err := store.AddLabel(ctx, card.ID, "runtime:codex"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}

	if got := src.agentNameForCard(ctx, card.ID); got != "claude" {
		t.Errorf("cached lookup = %q, want stale cached %q (store must not be re-queried)", got, "claude")
	}
}
