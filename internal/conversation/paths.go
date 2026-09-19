// Package conversation owns on-disk layout for orcha's persistent
// conversation-history feature. Later cards layer the SQLite store and log
// writers on top of these paths; this file only handles directory scaffolding.
package conversation

import (
	"fmt"
	"os"
	"path/filepath"
)

// SubdirRoot is the conversation-history root, relative to a project's .orcha/
// state directory.
const SubdirRoot = "conversation_history"

// SubdirLogs is the per-session log directory under SubdirRoot.
const SubdirLogs = "logs"

// EnsureDirs creates the conversation-history directory tree under
// rootDir/.orcha/. rootDir is typically the orcha project directory. The call
// is idempotent: running against an existing tree is a no-op.
func EnsureDirs(rootDir string) error {
	if rootDir == "" {
		return fmt.Errorf("conversation: EnsureDirs: rootDir is empty")
	}
	logs := filepath.Join(rootDir, ".orcha", SubdirRoot, SubdirLogs)
	if err := os.MkdirAll(logs, 0o755); err != nil {
		return fmt.Errorf("conversation: ensure dirs: %w", err)
	}
	return nil
}
