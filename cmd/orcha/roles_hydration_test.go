package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStageRolesHydratesFromModifiedRolesFile verifies that when ROLES.md
// exists with a custom marker in the director section, stageRoles re-creates
// all wisps using the ROLES.md content (not the embedded list). The role
// runes are read back from the store to confirm the marker made it into the
// director's body.
func TestStageRolesHydratesFromModifiedRolesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "roundtrip-test")

	// Build a ROLES.md with a unique marker in the director section,
	// simulating the smoke test's Python injection.
	marker := "test-hydration-marker-unique-12345"
	rendered := renderRolesFile(canonicalRoles)
	// Inject marker before the first --- separator (same logic as smoke test).
	modified := strings.Replace(rendered, "\n---\n", "\n\n"+marker+"\n\n---\n", 1)
	if modified == rendered {
		t.Fatal("marker injection failed: no --- separator found in rendered ROLES.md")
	}
	rfPath := filepath.Join(dir, "ROLES.md")
	if err := os.WriteFile(rfPath, []byte(modified), 0o644); err != nil {
		t.Fatal(err)
	}

	store := newSetupRoleStore(t)

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		projectDir: dir,
		store:      store,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	ok, err := sr.stageRoles()
	if err != nil {
		t.Fatalf("stageRoles: unexpected error: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
	}
	if !ok {
		t.Fatalf("stageRoles returned false\nstdout=%q\nstderr=%q", stdout.String(), stderr.String())
	}

	// The director role rune must have been written with the marker.
	rn, err := store.GetRune(context.Background(), "role/director")
	if err != nil {
		t.Fatalf("GetRune(role/director): %v", err)
	}
	if !strings.Contains(rn.Body, marker) {
		t.Errorf("marker %q not found in director role rune body\ngot body:\n%s\nstdout=%q\nstderr=%q",
			marker, rn.Body, stdout.String(), stderr.String())
	} else {
		t.Logf("marker found in director role rune ✓")
	}

	// Verify ROLES.md was NOT overwritten.
	afterContent, _ := os.ReadFile(rfPath)
	if !strings.Contains(string(afterContent), marker) {
		t.Error("ROLES.md was overwritten (marker no longer present)")
	}
}
