// Package projectdb initializes an orcha project's local bdd workspace.
package projectdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/apogeedev/bdd"
)

// InitOptions describes a single 'orcha db init' invocation.
type InitOptions struct {
	ProjectDir string
	Name       string
}

// Init creates .bdd/bdd.sqlite for the project. Existing workspaces are left
// untouched, making init safe to repeat.
func Init(ctx context.Context, opts InitOptions) (prefix string, err error) {
	if strings.TrimSpace(opts.ProjectDir) == "" {
		return "", errors.New("projectdb: ProjectDir is required")
	}
	if strings.TrimSpace(opts.Name) == "" {
		return "", errors.New("projectdb: Name is required")
	}
	prefix = Prefix(opts.Name)
	if prefix == "" {
		return "", fmt.Errorf("projectdb: %q cannot produce a workspace prefix", opts.Name)
	}

	path := filepath.Join(opts.ProjectDir, ".bdd", "bdd.sqlite")
	if info, statErr := os.Stat(path); statErr == nil {
		if info.IsDir() {
			return "", fmt.Errorf("projectdb: %s is a directory", path)
		}
		return prefix, nil
	} else if !os.IsNotExist(statErr) {
		return "", fmt.Errorf("projectdb: stat %s: %w", path, statErr)
	}

	db, err := bdd.Init(ctx, bdd.InitOptions{Workspace: opts.ProjectDir, Prefix: prefix})
	if err != nil {
		if errors.Is(err, bdd.ErrAlreadyExists) {
			return prefix, nil
		}
		return "", fmt.Errorf("projectdb: initialize bdd workspace: %w", err)
	}
	if err := db.Close(); err != nil {
		return "", fmt.Errorf("projectdb: close initialized workspace: %w", err)
	}
	return prefix, nil
}

// Prefix converts a project name to bdd's ASCII-only prefix grammar. It
// mirrors bdd init's derived-prefix behavior, including its "bdd" fallback.
func Prefix(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var out strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			out.WriteRune(r)
		} else {
			out.WriteByte('-')
		}
	}
	prefix := strings.Trim(out.String(), "-")
	for len(prefix) > 0 && prefix[0] >= '0' && prefix[0] <= '9' {
		prefix = prefix[1:]
	}
	prefix = strings.Trim(prefix, "-")
	if len(prefix) > 32 {
		prefix = strings.TrimRight(prefix[:32], "-")
	}
	if prefix == "" {
		return "bdd"
	}
	return prefix
}
