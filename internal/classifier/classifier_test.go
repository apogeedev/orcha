package classifier

import (
	"context"
	"errors"
	"testing"

	"orcha/internal/agentcfg"
	"orcha/internal/roles"
)

func buildTestRegistry(t *testing.T, extra []agentcfg.Agent, defaultName string) *agentcfg.Registry {
	t.Helper()
	agents := agentcfg.MergeWithDefaults(extra)
	reg, err := agentcfg.NewRegistry(agents, defaultName)
	if err != nil {
		t.Fatalf("NewRegistry() err = %v", err)
	}
	return reg
}

var testRoles = []roles.Role{
	{Tag: "programmer"},
	{Tag: "qa"},
}

func TestClassifyUsesDecider(t *testing.T) {
	decider := &stubDecider{tag: "qa"}
	c := NewWithRegistry(decider, buildTestRegistry(t, nil, "claude"))

	tag, agent, err := c.Classify(context.Background(), "Harden the smoke harness against flaky tmux", "make the e2e suite retry", testRoles)
	if err != nil {
		t.Fatalf("Classify() err = %v", err)
	}
	if tag != "qa" {
		t.Fatalf("Classify() tag = %q, want qa", tag)
	}
	if agent == nil || agent.Name != "claude" {
		t.Fatalf("Classify() agent = %+v, want registry default claude", agent)
	}
	if decider.calls != 1 {
		t.Fatalf("decider calls = %d, want 1", decider.calls)
	}
}

func TestClassifyIgnoresBracketTagsInTitle(t *testing.T) {
	// Titles are plain prose in 2.0; a bracket tag must not short-circuit the
	// decider or influence the outcome.
	decider := &stubDecider{tag: "programmer"}
	c := NewWithRegistry(decider, buildTestRegistry(t, nil, "claude"))

	tag, _, err := c.Classify(context.Background(), "[qa] [runtime:codex] legacy-styled title", "", testRoles)
	if err != nil {
		t.Fatalf("Classify() err = %v", err)
	}
	if tag != "programmer" {
		t.Fatalf("Classify() tag = %q, want decider's programmer", tag)
	}
	if decider.calls == 0 {
		t.Fatal("decider was not called; title parsing must be gone")
	}
}

func TestClassifyRetriesInvalidOutputOnce(t *testing.T) {
	decider := &stubDecider{sequence: []string{"cook", "programmer"}}
	c := NewWithRegistry(decider, buildTestRegistry(t, nil, "claude"))

	tag, _, err := c.Classify(context.Background(), "Fix the daemon crash on startup", "", testRoles)
	if err != nil {
		t.Fatalf("Classify() err = %v", err)
	}
	if tag != "programmer" {
		t.Fatalf("Classify() tag = %q, want programmer", tag)
	}
	if decider.calls != 2 {
		t.Fatalf("decider calls = %d, want 2", decider.calls)
	}
}

func TestClassifyFailsAfterTwoInvalidOutputs(t *testing.T) {
	decider := &stubDecider{sequence: []string{"cook", "janitor"}}
	c := NewWithRegistry(decider, buildTestRegistry(t, nil, "claude"))

	if _, _, err := c.Classify(context.Background(), "anything", "", testRoles); err == nil {
		t.Fatal("Classify() err = nil, want invalid-tag error")
	}
}

func TestClassifyFailsWithoutDecider(t *testing.T) {
	c := NewWithRegistry(nil, buildTestRegistry(t, nil, "claude"))
	if _, _, err := c.Classify(context.Background(), "some task", "", testRoles); !errors.Is(err, errLLMDeciderNil) {
		t.Fatalf("Classify() err = %v, want errLLMDeciderNil", err)
	}
}

func TestClassifyFailsWithoutRoles(t *testing.T) {
	c := NewWithRegistry(&stubDecider{tag: "qa"}, buildTestRegistry(t, nil, "claude"))
	if _, _, err := c.Classify(context.Background(), "some task", "", nil); !errors.Is(err, errNoRolesAvailable) {
		t.Fatalf("Classify() err = %v, want errNoRolesAvailable", err)
	}
}

func TestClassifyUsesConfiguredDefaultAgent(t *testing.T) {
	reg := buildTestRegistry(t, nil, "codex")
	c := NewWithRegistry(&stubDecider{tag: "programmer"}, reg)

	_, agent, err := c.Classify(context.Background(), "small refactor", "", testRoles)
	if err != nil {
		t.Fatalf("Classify() err = %v", err)
	}
	if agent == nil || agent.Name != "codex" {
		t.Fatalf("Classify() agent = %+v, want codex default", agent)
	}
}

func TestClassifyTruncatesLongDescriptions(t *testing.T) {
	long := make([]rune, 0, 2*maxDescriptionRunes)
	for i := 0; i < 2*maxDescriptionRunes; i++ {
		long = append(long, 'x')
	}
	decider := &stubDecider{tag: "qa"}
	c := NewWithRegistry(decider, buildTestRegistry(t, nil, "claude"))

	if _, _, err := c.Classify(context.Background(), "t", string(long), testRoles); err != nil {
		t.Fatalf("Classify() err = %v", err)
	}
	if got := len([]rune(decider.lastDescription)); got != maxDescriptionRunes {
		t.Fatalf("decider description length = %d, want %d", got, maxDescriptionRunes)
	}
}

type stubDecider struct {
	tag             string
	sequence        []string
	calls           int
	lastDescription string
}

func (s *stubDecider) PickRole(_ context.Context, _ string, description string, _ []string) (string, error) {
	s.lastDescription = description
	idx := s.calls
	s.calls++
	if len(s.sequence) > 0 {
		if idx >= len(s.sequence) {
			idx = len(s.sequence) - 1
		}
		return s.sequence[idx], nil
	}
	return s.tag, nil
}
