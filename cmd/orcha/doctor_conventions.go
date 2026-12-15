package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"orcha/internal/config"

	"github.com/apogeedev/bdd"
)

func checkConventionsRune(projectDir string) Result {
	store, err := openRoleStore(projectDir)
	if err != nil {
		return Result{Level: levelWarn, Message: "could not open tracker workspace: " + err.Error()}
	}
	defer store.Close()

	rune, err := store.GetRune(context.Background(), conventionsRuneKey)
	if errors.Is(err, bdd.ErrNotFound) {
		return Result{Level: levelWarn, Message: "missing conventions/main; run 'orcha doctor --fix' to install default team conventions"}
	}
	if err != nil {
		return Result{Level: levelWarn, Message: "could not read conventions/main: " + err.Error()}
	}
	if isLegacyConventionsStub(rune.Body) {
		return Result{Level: levelWarn, Message: "conventions/main is still the setup TODO stub; run 'orcha doctor --fix' to install default team conventions"}
	}
	return Result{Level: levelOK, Message: "conventions/main contains team working agreements"}
}

func fixConventionsRune(projectDir string) error {
	store, err := openRoleStore(projectDir)
	if err != nil {
		return fmt.Errorf("open tracker workspace: %w", err)
	}
	defer store.Close()

	ctx := context.Background()
	rune, err := store.GetRune(ctx, conventionsRuneKey)
	if err != nil && !errors.Is(err, bdd.ErrNotFound) {
		return fmt.Errorf("read conventions/main: %w", err)
	}
	if err == nil && !isLegacyConventionsStub(rune.Body) {
		return nil
	}

	cfg, err := config.Load(projectDir)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	title, body := defaultConventions(cfg.Project.Name)
	_, err = store.PutRune(ctx, bdd.PutRune{
		Key:  conventionsRuneKey,
		Kind: "conventions",
		Mutation: bdd.RuneMutation{
			Title: &title,
			Body:  &body,
		},
	})
	if err != nil {
		return fmt.Errorf("write conventions/main: %w", err)
	}
	return nil
}

// isLegacyConventionsStub reports whether body is the complete conventions
// template written by older versions of setup. The marker alone is not enough:
// teams may legitimately retain that sentence while adding their own rules.
func isLegacyConventionsStub(body string) bool {
	body = strings.ReplaceAll(strings.TrimSpace(body), "\r\n", "\n")
	const prefix = "Working agreements for the "
	const suffix = "\n\nTODO: flesh out conventions with your team. Update this rune as the team agrees on its workflow.\n\nSee orcha-k10 for the default orcha team conventions template."
	if !strings.HasPrefix(body, prefix) || !strings.HasSuffix(body, suffix) {
		return false
	}
	projectName := strings.TrimSuffix(strings.TrimPrefix(body, prefix), suffix)
	return projectName != "" && !strings.Contains(projectName, "\n")
}
