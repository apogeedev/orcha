package conversation

import (
	"regexp"
	"strings"
)

// W-prefixed tokens need no \b — capital W distinguishes them from prose even
// when fragments are concatenated without a separator (e.g. "WorkWorki").
// Lowercase tails keep \b to avoid matching inside real words. See orcha-076d.
var spinnerRegex = regexp.MustCompile(
	`((?:[•\s]*(?:(?:Working|Workin|Worki|Work|Wor|Wo|W)|\b(?:orking|rking|king|ing|ng|g)\b)){3,}(?:[•\s\d]*(?:\(\d+s\s*•[^)]*\))?)*)`,
)

// StripANSI removes terminal escape/control sequences while preserving
// printable text plus newline, tab, and carriage return.
func StripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == 0x1b {
			i = skipEscape(s, i)
			continue
		}
		if isControl(ch) {
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func skipEscape(s string, esc int) int {
	if esc+1 >= len(s) {
		return esc
	}

	switch s[esc+1] {
	case '[':
		for i := esc + 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i
			}
		}
		return len(s) - 1
	case ']':
		for i := esc + 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 1
			}
		}
		return len(s) - 1
	default:
		if s[esc+1] >= 0x40 && s[esc+1] <= 0x5f {
			return esc + 1
		}
		return esc
	}
}

func isControl(ch byte) bool {
	return (ch < 0x20 && ch != '\n' && ch != '\t' && ch != '\r') || ch == 0x7f
}

func collapseSpinnerNoise(s string) string {
	return spinnerRegex.ReplaceAllString(s, "Working…")
}

// cleanCapture applies noise-cleaning passes to a captured conversation chunk.
// This is the single entry point used by ingest.go (opencode path).
func cleanCapture(s string) string {
	return collapseSpinnerNoise(s)
}
