package main

import (
	"errors"
	"strings"
	"testing"
)

// TestRolesFileRoundTrip verifies that rendering canonical roles and then
// parsing and re-rendering produces byte-identical output.
func TestRolesFileRoundTrip(t *testing.T) {
	t.Parallel()
	first := renderRolesFile(canonicalRoles)
	parsed, err := parseRolesFile(first)
	if err != nil {
		t.Fatalf("parseRolesFile(rendered canonical): %v", err)
	}
	second := renderRolesFile(parsed)
	if first != second {
		t.Errorf("render → parse → render is not byte-identical\n\nfirst:\n%s\n\nsecond:\n%s", first, second)
	}
}

// TestRolesFileParsesRoleHeaders verifies the four canonical tags are extracted
// from a rendered ROLES.md.
func TestRolesFileParsesRoleHeaders(t *testing.T) {
	t.Parallel()
	content := renderRolesFile(canonicalRoles)
	specs, err := parseRolesFile(content)
	if err != nil {
		t.Fatalf("parseRolesFile: %v", err)
	}
	if len(specs) != len(canonicalRoles) {
		t.Fatalf("len(specs) = %d, want %d", len(specs), len(canonicalRoles))
	}
	tags := make(map[string]bool, len(specs))
	for _, s := range specs {
		tags[s.tag] = true
	}
	for _, want := range []string{"director", "programmer", "it", "qa"} {
		if !tags[want] {
			t.Errorf("tag %q not found after parse", want)
		}
	}
}

// TestRolesFileDescriptionPreserved verifies that trimmed descriptions survive
// a parse → render cycle.
func TestRolesFileDescriptionPreserved(t *testing.T) {
	t.Parallel()
	content := renderRolesFile(canonicalRoles)
	parsed, err := parseRolesFile(content)
	if err != nil {
		t.Fatalf("parseRolesFile: %v", err)
	}
	byTag := make(map[string]string, len(parsed))
	for _, s := range parsed {
		byTag[s.tag] = s.description
	}
	for _, orig := range canonicalRoles {
		want := strings.TrimSpace(orig.description)
		got := byTag[orig.tag]
		if got != want {
			t.Errorf("tag %q description mismatch\nwant: %q\n got: %q", orig.tag, want, got)
		}
	}
}

// TestRolesFileMalformedUnclosedBacktick expects a *RolesFileError with a line
// number when a role header has an unclosed backtick.
func TestRolesFileMalformedUnclosedBacktick(t *testing.T) {
	t.Parallel()
	bad := "## Roles\n\n### Director — `[role] Director — unclosed\n\nsome body\n\n---\n"
	_, err := parseRolesFile(bad)
	if err == nil {
		t.Fatal("expected error for unclosed backtick, got nil")
	}
	var rfe *RolesFileError
	if !errors.As(err, &rfe) {
		t.Fatalf("expected *RolesFileError, got %T: %v", err, err)
	}
	if rfe.Line == 0 {
		t.Error("expected non-zero line number in RolesFileError")
	}
}

// TestRolesFileMalformedNoSections expects an error when no role sections exist.
func TestRolesFileMalformedNoSections(t *testing.T) {
	t.Parallel()
	bad := "# Orcha Roles\n\nThis file has no role sections at all.\n"
	_, err := parseRolesFile(bad)
	if err == nil {
		t.Fatal("expected error for file with no role sections, got nil")
	}
	if !strings.Contains(err.Error(), "no role sections") {
		t.Errorf("error = %q, want 'no role sections' message", err.Error())
	}
}

// TestRolesFileParseWithPreamble verifies the parser tolerates extra sections
// before the role headers (as found in the committed ROLES.md).
func TestRolesFileParseWithPreamble(t *testing.T) {
	t.Parallel()
	withPreamble := "# Orcha Roles\n\n" +
		"> Some preamble text here.\n\n" +
		"## How orcha discovers roles\n\n" +
		"Some explanation.\n\n" +
		"## Roles\n\n" +
		"### Director — `[role] Director — orcha — human interface`\n\n" +
		"The Director role.\n\n" +
		"---\n\n" +
		"### QA — `[role] QA — orcha — verification`\n\n" +
		"The QA role.\n\n" +
		"---\n"
	specs, err := parseRolesFile(withPreamble)
	if err != nil {
		t.Fatalf("parseRolesFile with preamble: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("len(specs) = %d, want 2", len(specs))
	}
	if specs[0].tag != "director" {
		t.Errorf("specs[0].tag = %q, want %q", specs[0].tag, "director")
	}
	if specs[1].tag != "qa" {
		t.Errorf("specs[1].tag = %q, want %q", specs[1].tag, "qa")
	}
}

// TestRolesFileRoleDisplayName verifies display name extraction from titles.
func TestRolesFileRoleDisplayName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		title string
		want  string
	}{
		{"[role] Director — orcha — human interface", "Director"},
		{"[role] IT — orcha — local infra", "IT"},
		{"[role] QA — orcha — verification", "QA"},
		{"[role] Programmer — orcha — Go implementation", "Programmer"},
		{"not a role title", ""},
		{"[role] NoDash", "NoDash"},
	}
	for _, tc := range cases {
		got := roleDisplayName(tc.title)
		if got != tc.want {
			t.Errorf("roleDisplayName(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

// TestRolesFileErrorFormat verifies RolesFileError produces a useful message.
func TestRolesFileErrorFormat(t *testing.T) {
	t.Parallel()
	e := &RolesFileError{Line: 7, Msg: "unclosed backtick in role header"}
	if !strings.Contains(e.Error(), "ROLES.md:7") {
		t.Errorf("error = %q, want ROLES.md:7 prefix", e.Error())
	}
	e2 := &RolesFileError{Msg: "no role sections found"}
	if !strings.HasPrefix(e2.Error(), "ROLES.md: ") {
		t.Errorf("error without line = %q, want ROLES.md: prefix", e2.Error())
	}
}
