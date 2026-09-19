package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"orcha/internal/roles"
)

const rolesFilePreamble = "# Orcha Roles\n\n" +
	"> **Why this file exists.** Roles are stored as bdd runes (`role/<tag>`),\n" +
	"> which live in a local bdd workspace and do **not** sync across laptops on\n" +
	"> their own. Commit this file to share role definitions across machines. On\n" +
	"> a fresh machine, `orcha setup` reads it and recreates the role runes\n" +
	"> automatically.\n\n" +
	"## Roles\n\n"

// RolesFileError describes a parse failure with location context.
type RolesFileError struct {
	Line int
	Msg  string
}

func (e *RolesFileError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("ROLES.md:%d: %s", e.Line, e.Msg)
	}
	return "ROLES.md: " + e.Msg
}

// parseRolesFile parses ROLES.md content into role specs.
// Returns *RolesFileError on malformed input (e.g. no role sections found,
// or a `[role]` title header with an unclosed backtick).
func parseRolesFile(content string) ([]roleSpec, error) {
	lines := strings.Split(content, "\n")
	var result []roleSpec
	var current *roleSpec
	var descLines []string

	for i, line := range lines {
		lineNum := i + 1

		if strings.HasPrefix(line, "### ") {
			title, ok, malformed := extractRolesFileTitle(line)
			if malformed {
				return nil, &RolesFileError{Line: lineNum, Msg: "unclosed backtick in role header"}
			}
			if ok {
				if current != nil {
					current.description = strings.TrimSpace(strings.Join(descLines, "\n"))
					result = append(result, *current)
				}
				tag := roles.ExtractTag(title) // Backward compatibility for legacy files.
				if tag == "" {
					tag = roleTagFromHeader(line)
				}
				if tag == "" {
					return nil, &RolesFileError{Line: lineNum, Msg: fmt.Sprintf("could not parse role tag from title %q", title)}
				}
				current = &roleSpec{tag: tag, title: title}
				descLines = nil
				continue
			}
		}

		if current != nil {
			if strings.TrimSpace(line) == "---" {
				current.description = strings.TrimSpace(strings.Join(descLines, "\n"))
				result = append(result, *current)
				current = nil
				descLines = nil
				continue
			}
			descLines = append(descLines, line)
		}
	}

	// EOF without a final --- closes the last open section.
	if current != nil {
		current.description = strings.TrimSpace(strings.Join(descLines, "\n"))
		result = append(result, *current)
	}

	if len(result) == 0 {
		return nil, &RolesFileError{Msg: "no role sections found (expected '### Name — `[role] ...' headers)"}
	}
	return result, nil
}

// extractRolesFileTitle looks for a backtick-quoted title on a ### header line.
// It accepts legacy `[role] ...` titles and descriptive rune titles alike.
func extractRolesFileTitle(line string) (title string, ok bool, malformed bool) {
	start := strings.Index(line, "`")
	if start < 0 {
		return "", false, false
	}
	rest := line[start+1:] // skip the opening backtick
	end := strings.Index(rest, "`")
	if end < 0 {
		return "", false, true
	}
	return rest[:end], true, false
}

// roleTagFromHeader derives the durable role tag from a rendered section name,
// such as "### Game Director — `...`". Legacy files use ExtractTag above.
func roleTagFromHeader(line string) string {
	heading := strings.TrimPrefix(line, "### ")
	name, _, ok := strings.Cut(heading, " — `")
	if !ok {
		return ""
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return strings.Join(strings.Fields(strings.ToLower(name)), "-")
}

// renderRolesFile serializes role specs to ROLES.md format.
// The output is round-trip stable: parse(render(specs)) produces specs with
// identical tags, titles, and trimmed descriptions.
func renderRolesFile(specs []roleSpec) string {
	var sb strings.Builder
	sb.WriteString(rolesFilePreamble)
	for _, spec := range specs {
		name := roleDisplayName(spec.title)
		if name == "" {
			name = spec.tag
		}
		sb.WriteString("### ")
		sb.WriteString(name)
		sb.WriteString(" — `")
		sb.WriteString(spec.title)
		sb.WriteString("`\n\n")
		sb.WriteString(strings.TrimSpace(spec.description))
		sb.WriteString("\n\n---\n\n")
	}
	return sb.String()
}

// roleDisplayName extracts the human-readable name from a role title.
// "[role] Director — orcha — ..." → "Director"
func roleDisplayName(title string) string {
	t := strings.TrimSpace(title)
	const prefix = "[role] "
	if len(t) < len(prefix) || !strings.EqualFold(t[:len(prefix)], prefix) {
		return ""
	}
	t = t[len(prefix):]
	for _, sep := range []string{" — ", " – ", " - "} {
		if i := strings.Index(t, sep); i >= 0 {
			return strings.TrimSpace(t[:i])
		}
	}
	return strings.TrimSpace(t)
}

// rolesFilePath returns the absolute path to ROLES.md in projectDir.
func rolesFilePath(projectDir string) string {
	return filepath.Join(projectDir, "ROLES.md")
}
