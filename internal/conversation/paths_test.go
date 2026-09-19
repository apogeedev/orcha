package conversation

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureDirsCreatesTree(t *testing.T) {
	root := t.TempDir()
	if err := EnsureDirs(root); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	logs := filepath.Join(root, ".orcha", SubdirRoot, SubdirLogs)
	info, err := os.Stat(logs)
	if err != nil {
		t.Fatalf("stat %s: %v", logs, err)
	}
	if !info.IsDir() {
		t.Fatalf("%s: expected directory", logs)
	}
}

func TestEnsureDirsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := EnsureDirs(root); err != nil {
		t.Fatalf("first EnsureDirs: %v", err)
	}
	if err := EnsureDirs(root); err != nil {
		t.Fatalf("second EnsureDirs: %v", err)
	}
}

func TestEnsureDirsEmptyRoot(t *testing.T) {
	if err := EnsureDirs(""); err == nil {
		t.Fatal("expected error for empty rootDir")
	}
}
