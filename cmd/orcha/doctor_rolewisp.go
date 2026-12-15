package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"orcha/internal/config"
	"orcha/internal/roles"
	"orcha/internal/trackerstore"

	"github.com/apogeedev/bdd"
)

// roleWispDiscoverOpts are additional Discoverer options injected in tests to
// avoid touching a real tracker workspace. Nil in production.
var roleWispDiscoverOpts []roles.Option

func normalizeWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// openRoleStore opens the tracker workspace store for projectDir, resolving
// the workspace path the same way the daemon does.
func openRoleStore(projectDir string) (*trackerstore.Store, error) {
	cfg, err := config.Load(projectDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	workspacePath := strings.TrimSpace(cfg.Workspace.Path)
	if workspacePath == "" {
		workspacePath = projectDir
	}
	return trackerstore.Open(context.Background(), workspacePath)
}

// roleDiscoverOptions returns Discoverer options for listing role runes. When
// roleWispDiscoverOpts is set (tests), it is used as-is and no store is
// opened. Otherwise the tracker workspace is opened for real; the caller must
// close the returned store when non-nil.
func roleDiscoverOptions(projectDir string) ([]roles.Option, *trackerstore.Store, error) {
	if len(roleWispDiscoverOpts) > 0 {
		return append([]roles.Option{roles.WithCacheTTL(0)}, roleWispDiscoverOpts...), nil, nil
	}
	store, err := openRoleStore(projectDir)
	if err != nil {
		return nil, nil, err
	}
	return []roles.Option{roles.WithStore(store), roles.WithCacheTTL(0)}, store, nil
}

func checkRoleWisps(projectDir string) Result {
	rfPath := rolesFilePath(projectDir)
	data, err := os.ReadFile(rfPath)
	if err != nil {
		return Result{Level: levelWarn, Message: "ROLES.md not found; cannot verify role runes"}
	}
	specs, parseErr := parseRolesFile(string(data))
	if parseErr != nil {
		return Result{Level: levelWarn, Message: "ROLES.md parse error: " + parseErr.Error()}
	}

	opts, store, err := roleDiscoverOptions(projectDir)
	if err != nil {
		return Result{Level: levelWarn, Message: "could not open tracker workspace: " + err.Error()}
	}
	if store != nil {
		defer store.Close()
	}
	disc := roles.NewDiscoverer(projectDir, opts...)
	live, err := disc.Discover(context.Background())
	if err != nil {
		return Result{Level: levelWarn, Message: "could not discover live role runes: " + err.Error()}
	}

	diverged, missing, extra := classifyRoleWisps(specs, live)
	if len(diverged)+len(missing)+len(extra) == 0 {
		return Result{Level: levelOK, Message: fmt.Sprintf("%d roles in sync", len(specs))}
	}

	var parts []string
	if len(diverged) > 0 {
		parts = append(parts, "diverged: "+strings.Join(diverged, ", "))
	}
	if len(missing) > 0 {
		parts = append(parts, "missing: "+strings.Join(missing, ", "))
	}
	if len(extra) > 0 {
		parts = append(parts, "extra (not in ROLES.md): "+strings.Join(extra, ", "))
	}
	return Result{
		Level:   levelWarn,
		Message: strings.Join(parts, "; ") + "; run 'orcha doctor --fix' to sync",
	}
}

func fixRoleWisps(projectDir string) error {
	rfPath := rolesFilePath(projectDir)
	data, err := os.ReadFile(rfPath)
	if err != nil {
		return nil // ROLES.md absent — nothing to fix; Run will still report WARN
	}
	specs, parseErr := parseRolesFile(string(data))
	if parseErr != nil {
		return nil // parse error — nothing to fix; Run will still report WARN
	}

	opts, store, err := roleDiscoverOptions(projectDir)
	if err != nil {
		return fmt.Errorf("open tracker workspace: %w", err)
	}
	if store != nil {
		defer store.Close()
	}
	disc := roles.NewDiscoverer(projectDir, opts...)
	live, err := disc.Discover(context.Background())
	if err != nil {
		return fmt.Errorf("discover role runes: %w", err)
	}

	diverged, missing, _ := classifyRoleWisps(specs, live)
	if len(diverged)+len(missing) == 0 {
		return nil
	}

	if store == nil {
		store, err = openRoleStore(projectDir)
		if err != nil {
			return fmt.Errorf("open tracker workspace: %w", err)
		}
		defer store.Close()
	}

	specByTag := make(map[string]roleSpec, len(specs))
	for _, s := range specs {
		specByTag[s.tag] = s
	}

	ctx := context.Background()
	for _, tag := range missing {
		if err := putRoleRune(ctx, store, specByTag[tag]); err != nil {
			return fmt.Errorf("create role rune %q: %w", tag, err)
		}
	}
	for _, tag := range diverged {
		if err := putRoleRune(ctx, store, specByTag[tag]); err != nil {
			return fmt.Errorf("update role rune %q: %w", tag, err)
		}
	}
	return nil
}

// classifyRoleWisps compares parsed specs against live role runes using
// whitespace-normalized equality. Returns tag lists for diverged (present in
// both but title or description differs), missing (in specs but no wisp), and
// extra (rune whose tag is not in specs).
func classifyRoleWisps(specs []roleSpec, live []roles.Role) (diverged, missing, extra []string) {
	liveByTag := make(map[string]roles.Role, len(live))
	for _, r := range live {
		liveByTag[r.Tag] = r
	}
	specByTag := make(map[string]bool, len(specs))
	for _, s := range specs {
		specByTag[s.tag] = true
	}
	for _, spec := range specs {
		r, ok := liveByTag[spec.tag]
		if !ok {
			missing = append(missing, spec.tag)
			continue
		}
		if normalizeWS(r.Title) != normalizeWS(spec.title) ||
			normalizeWS(r.Description) != normalizeWS(spec.description) {
			diverged = append(diverged, spec.tag)
		}
	}
	for _, r := range live {
		if !specByTag[r.Tag] {
			extra = append(extra, r.Tag)
		}
	}
	return
}

// putRoleRune creates or updates the rune backing the role spec
// ("role/<tag>"), upserting title and body in one call.
func putRoleRune(ctx context.Context, store *trackerstore.Store, spec roleSpec) error {
	title := spec.title
	body := strings.TrimSpace(spec.description)
	_, err := store.PutRune(ctx, bdd.PutRune{
		Key:  "role/" + spec.tag,
		Kind: "role",
		// ROLES.md is the committed source of truth for role runes. In
		// particular, bdd-migration imports them as protected, so doctor must
		// deliberately override that protection to repair migrated workspaces.
		Force: true,
		Mutation: bdd.RuneMutation{
			Title: &title,
			Body:  &body,
		},
	})
	return err
}
