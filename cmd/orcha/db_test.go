package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"orcha/internal/projectdb"
)

func TestRunDBInitUsesConfiguredName(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	writeDBConfig(t, dir, "demo")
	var got projectdb.InitOptions
	prev := projectDBInit
	projectDBInit = func(_ context.Context, opts projectdb.InitOptions) (string, error) { got = opts; return "demo", nil }
	t.Cleanup(func() { projectDBInit = prev })
	if err := runDBInit(nil, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got.ProjectDir == "" || got.Name != "demo" {
		t.Fatalf("InitOptions = %+v, want non-empty project and name demo", got)
	}
}

func TestRunDBRejectsMigrate(t *testing.T) {
	if got := runDB([]string{"migrate"}, &bytes.Buffer{}, &bytes.Buffer{}); got == 0 {
		t.Fatal("db migrate unexpectedly succeeded")
	}
}

func writeDBConfig(t *testing.T, dir, name string) {
	t.Helper()
	path := filepath.Join(dir, ".orcha", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("project:\n  name: "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
