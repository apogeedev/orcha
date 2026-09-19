package conversation

import (
	"strings"
	"testing"
)

// TestPasteNeedleRightTrimsTrailingWhitespace covers acceptance criterion 1
// and the exact reported failure: a prompt whose last non-empty line ends in
// an ASCII space (or tab) must yield a needle with the trailing whitespace
// removed, because Claude strips it before recording the user turn in JSONL.
func TestPasteNeedleRightTrimsTrailingWhitespace(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"hello ":       "hello",
		"hello \t":     "hello",
		"hello\t ":     "hello",
		"hello  \t \n": "hello",
	}
	for prompt, want := range cases {
		if got := PasteNeedle(prompt); got != want {
			t.Fatalf("PasteNeedle(%q) = %q, want %q (trailing whitespace must be right-trimmed)", prompt, got, want)
		}
	}
}

// TestPasteNeedleSelectsLastNonEmptyLine covers acceptance criterion 2:
// trailing blank lines are still skipped, the last non-empty line is selected,
// its trailing whitespace is removed, and its leading whitespace is preserved.
func TestPasteNeedleSelectsLastNonEmptyLine(t *testing.T) {
	t.Parallel()

	prompt := "first line\n  \n\t\n   second line  \t \n\n"
	want := "   second line"
	if got := PasteNeedle(prompt); got != want {
		t.Fatalf("PasteNeedle(%q) = %q, want %q (trailing blank lines skipped, leading whitespace preserved, trailing whitespace trimmed)", prompt, got, want)
	}
}

// TestPasteNeedleTrimsBeforeTruncating covers acceptance criterion 3: for a
// last non-empty line longer than PasteNeedleMaxLen that ends in whitespace,
// the needle is exactly the trailing PasteNeedleMaxLen bytes of the
// RIGHT-TRIMMED line — trim first, truncate second.
func TestPasteNeedleTrimsBeforeTruncating(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("a", 100) + " \t"
	want := strings.Repeat("a", PasteNeedleMaxLen)
	if got := PasteNeedle(line); got != want {
		t.Fatalf("PasteNeedle(last line of %d bytes + trailing whitespace) = %q, want %q (trailing %d bytes of the trimmed line)", len(line), got, want, PasteNeedleMaxLen)
	}
}

// TestPasteNeedleNeverReturnsEmptyForNonEmptyPrompt covers acceptance
// criterion 4: a prompt consisting only of spaces, tabs and newlines still
// produces a non-empty needle. An empty needle would make strings.Contains
// match any text and turn the delivery verifier into a rubber stamp; the
// all-blank fallback must return the untrimmed line instead so delivery
// fails loudly.
func TestPasteNeedleNeverReturnsEmptyForNonEmptyPrompt(t *testing.T) {
	t.Parallel()

	for _, prompt := range []string{" ", " \t \n \n  ", "\n\n   \n\t"} {
		got := PasteNeedle(prompt)
		if got == "" {
			t.Fatalf("PasteNeedle(%q) = \"\", want non-empty (empty needle would rubber-stamp the verifier)", prompt)
		}
		if got != prompt {
			t.Fatalf("PasteNeedle(%q) = %q, want the untrimmed fallback line %q", prompt, got, prompt)
		}
	}
}

// TestPasteNeedleNCapsAndMatchesPasteNeedle covers acceptance criterion 5:
// PasteNeedleN honours the caller-supplied cap, and PasteNeedle(p) is
// equivalent to PasteNeedleN(p, PasteNeedleMaxLen).
func TestPasteNeedleNCapsAndMatchesPasteNeedle(t *testing.T) {
	t.Parallel()

	if got := PasteNeedleN("abcdef  ", 3); got != "def" {
		t.Fatalf("PasteNeedleN(%q, 3) = %q, want %q (trimmed, then last 3 bytes)", "abcdef  ", got, "def")
	}
	if got := PasteNeedleN("ab  ", 100); got != "ab" {
		t.Fatalf("PasteNeedleN(%q, 100) = %q, want %q (cap above line length returns the trimmed line)", "ab  ", got, "ab")
	}

	prompts := []string{
		"hello",
		"hello  ",
		"a\nb\t \n",
		strings.Repeat("x", 200) + "  ",
	}
	for _, p := range prompts {
		if got, want := PasteNeedle(p), PasteNeedleN(p, PasteNeedleMaxLen); got != want {
			t.Fatalf("PasteNeedle(%q) = %q, want PasteNeedleN with PasteNeedleMaxLen result %q", p, got, want)
		}
	}
}

// TestPasteNeedleUnchangedWithoutTrailingWhitespace covers acceptance
// criterion 8: for prompts without trailing whitespace on the last non-empty
// line, needle values are byte-identical to the pre-fix behavior.
func TestPasteNeedleUnchangedWithoutTrailingWhitespace(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"hello":                  "hello",
		"multi\nline\nlast":      "last",
		strings.Repeat("a", 100): strings.Repeat("a", PasteNeedleMaxLen),
		"  leading preserved":    "  leading preserved",
		"first\n\n  kept\n":      "  kept",
	}
	for prompt, want := range cases {
		if got := PasteNeedle(prompt); got != want {
			t.Fatalf("PasteNeedle(%q) = %q, want %q (unchanged without trailing whitespace)", prompt, got, want)
		}
	}
}
