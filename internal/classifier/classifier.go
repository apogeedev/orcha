// Package classifier picks a role for cards without a role label.
package classifier

import (
	"context"
	"errors"
	"fmt"
	"strings"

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

// Classifier picks a role via an injected LLM decider.
type Classifier struct {
	decider LLMDecider
}

func New(decider LLMDecider) *Classifier {
	return &Classifier{decider: decider}
}

// Classify returns one canonical role tag.
func (c *Classifier) Classify(ctx context.Context, title, description string, available []roles.Role) (string, error) {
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
		return "", errNoRolesAvailable
	}
	if c.decider == nil {
		return "", errLLMDeciderNil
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
			return tag, nil
		}

		lastErr = fmt.Errorf("classifier: invalid role tag %q", tag)
	}

	return "", lastErr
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
