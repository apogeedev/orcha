// Package classifier picks a role and agent for cards that carry no role:
// or runtime: label. It is strictly the fallback path of the Orcha 2.0
// dispatch loop: labeled cards never reach it, titles are plain prose, and
// nothing is parsed from titles or descriptions — the card text is only LLM
// input for the role decision.
package classifier

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"orcha/internal/agentcfg"
	"orcha/internal/roles"
)

const maxDescriptionRunes = 500

var (
	errNoRolesAvailable = errors.New("classifier: no roles available")
	errLLMDeciderNil    = errors.New("classifier: llm decider is required")
)

// LLMDecider chooses one role tag from the allowed set.
type LLMDecider interface {
	PickRole(ctx context.Context, title, description string, allowed []string) (string, error)
}

// Classifier picks the role for an unlabeled card via an injected LLM-backed
// decider with one retry on invalid output. The agent is always the registry
// default; explicit runtime selection happens via runtime: labels upstream.
type Classifier struct {
	decider  LLMDecider
	registry *agentcfg.Registry
}

// New constructs a Classifier using the built-in default agent registry.
func New(decider LLMDecider) *Classifier {
	agents := agentcfg.MergeWithDefaults(nil)
	reg, _ := agentcfg.NewRegistry(agents, "claude")
	return NewWithRegistry(decider, reg)
}

// NewWithRegistry constructs a Classifier whose fallback agent is
// registry.Default().
func NewWithRegistry(decider LLMDecider, registry *agentcfg.Registry) *Classifier {
	return &Classifier{decider: decider, registry: registry}
}

// Classify returns a single canonical role tag and the registry's default
// agent for a card missing role/runtime labels.
func (c *Classifier) Classify(ctx context.Context, title, description string, available []roles.Role) (string, *agentcfg.Agent, error) {
	allowed := make([]string, 0, len(available))
	allowedSet := make(map[string]struct{}, len(available))
	for _, role := range available {
		tag := strings.TrimSpace(strings.ToLower(role.Tag))
		if tag == "" {
			continue
		}
		if _, ok := allowedSet[tag]; ok {
			continue
		}
		allowed = append(allowed, tag)
		allowedSet[tag] = struct{}{}
	}
	if len(allowed) == 0 {
		return "", nil, errNoRolesAvailable
	}
	if c.decider == nil {
		return "", nil, errLLMDeciderNil
	}

	description = truncateRunes(description, maxDescriptionRunes)
	var lastErr error
	for range 2 {
		tag, err := c.decider.PickRole(ctx, title, description, allowed)
		if err != nil {
			lastErr = err
			continue
		}

		tag = strings.TrimSpace(strings.ToLower(tag))
		if _, ok := allowedSet[tag]; ok {
			return tag, c.registry.Default(), nil
		}

		lastErr = fmt.Errorf("classifier: invalid role tag %q", tag)
	}

	return "", nil, lastErr
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}

	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}
