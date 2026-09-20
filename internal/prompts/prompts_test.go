package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedCopiesMatchSources guards the invariant that running
// `go generate ./...` on a clean tree leaves no diff: each committed embedded
// copy must be byte-identical to the source template it is copied from. If
// this test fails, someone edited prompts/*.md without regenerating, so the
// binary would serve a stale prompt.
func TestEmbeddedCopiesMatchSources(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"director.md", "local_director_title.md", "bug_report.md"} {
		want, err := os.ReadFile(filepath.Join("..", "..", "prompts", name))
		if err != nil {
			t.Fatalf("read source prompts/%s: %v", name, err)
		}
		got, err := os.ReadFile(filepath.Join("embedded", name))
		if err != nil {
			t.Fatalf("read embedded/%s: %v", name, err)
		}
		if string(got) != string(want) {
			t.Errorf("embedded/%s is stale; run go generate ./... to refresh it from prompts/%s", name, name)
		}
	}
}

// TestBugReportNonEmpty verifies the embedded bug-report template made it into
// the binary as a usable, non-empty string.
func TestBugReportNonEmpty(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(BugReport) == "" {
		t.Fatal("prompts.BugReport is empty")
	}
	if !strings.Contains(BugReport, "{{.PageURL}}") ||
		!strings.Contains(BugReport, "{{.Version}}") ||
		!strings.Contains(BugReport, "{{.Commit}}") ||
		!strings.Contains(BugReport, "{{.Description}}") {
		t.Error("prompts.BugReport is missing one or more of the PageURL/Version/Commit/Description template fields")
	}
}
