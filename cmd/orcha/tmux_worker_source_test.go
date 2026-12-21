package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/apogeedev/bdd"
	"orcha/internal/tmux"
)

// TestRuntimeLabelValue covers reading the runtime:<family> label, the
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
		{"agent name in runtime label", []string{"runtime:opencode-glm"}, ""},
		{"pending override", []string{"agent:codex", "runtime:opencode"}, "opencode"},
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

func TestTmuxWorkerSource_AgentNameForWindow(t *testing.T) {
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
		Labels: []string{"role:programmer", "runtime:opencode", "launched-agent:opencode-glm"},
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

	if got := src.agentNameForWindow(ctx, tmux.Window{CardID: claudeCard.ID}); got != "claude" {
		t.Errorf("agentNameForCard(claude card) = %q, want %q", got, "claude")
	}
	if got := src.agentNameForWindow(ctx, tmux.Window{CardID: opencodeCard.ID}); got != "opencode" {
		t.Errorf("agentNameForCard(opencode card) = %q, want %q", got, "opencode")
	}
	if got := src.agentNameForWindow(ctx, tmux.Window{CardID: noRuntimeCard.ID}); got != "" {
		t.Errorf("agentNameForCard(no runtime label) = %q, want empty", got)
	}
	if got := src.agentNameForWindow(ctx, tmux.Window{CardID: "nonexistent-card"}); got != "" {
		t.Errorf("agentNameForCard(missing card) = %q, want empty", got)
	}

	// Empty cardID (stale pre-CardID window) must not touch the store at all
	// and must not panic.
	if got := src.agentNameForWindow(ctx, tmux.Window{CardID: ""}); got != "" {
		t.Errorf("agentNameForCard(empty cardID) = %q, want empty", got)
	}
}

// A replacement window uses its own launch record.
func TestTmuxWorkerSource_CacheIsScopedToWindowInstance(t *testing.T) {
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

	window := tmux.Window{CardID: card.ID, Instance: "first"}
	if got := src.agentNameForWindow(ctx, window); got != "claude" {
		t.Fatalf("first lookup = %q, want %q", got, "claude")
	}

	src.cache = map[string]string{window.Instance: "claude"}
	if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{
		AddLabels: []string{"runtime:codex"}, RemoveLabels: []string{"runtime:claude"},
	}); err != nil {
		t.Fatal(err)
	}

	if got := src.agentNameForWindow(ctx, window); got != "claude" {
		t.Errorf("cached lookup = %q, want claude", got)
	}
	window.Instance = "replacement"
	if got := src.agentNameForWindow(ctx, window); got != "codex" {
		t.Errorf("replacement lookup = %q, want codex", got)
	}
}
