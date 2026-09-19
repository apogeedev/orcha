package conversation

import (
	"strings"
	"unicode"
)

// PasteNeedleMaxLen is the maximum byte length of the string returned by
// PasteNeedle. Exported so the tmux package can reference the cap in tests
// without re-defining it.
const PasteNeedleMaxLen = 80

// PasteNeedle returns the last min(len, PasteNeedleMaxLen) bytes of the last
// non-empty line in prompt, right-trimmed of trailing whitespace. Both the
// tmux send path and the JSONL verifier use this function so they always
// agree on the needle value.
func PasteNeedle(prompt string) string {
	return PasteNeedleN(prompt, PasteNeedleMaxLen)
}

// PasteNeedleN is PasteNeedle with a caller-supplied byte cap. It returns the
// last non-empty line in prompt, right-trimmed of trailing whitespace, then
// truncated to its trailing maxLen bytes.
//
// The right-trim exists because runtimes such as Claude Code normalize the
// submitted prompt before recording it in their transcript (e.g. stripping a
// trailing ASCII space), so a needle that carries trailing whitespace can
// never match the recorded turn. Trimming MORE than the runtime does can only
// weaken the match, never break it, and trimming LESS is the bug — hence
// strings.TrimRightFunc with unicode.IsSpace rather than a hand-picked list
// of characters. Leading whitespace is preserved: the runtime keeps it and
// the needle is a tail-of-line substring anyway. The trim runs before the
// byte cap is applied, so the needle is the tail of the trimmed line.
//
// The result is never empty for a non-empty prompt: an empty needle makes
// strings.Contains match any text, turning the delivery verifier into a
// rubber stamp that reports success for prompts that were never delivered.
// The only way trimming yields an empty string is the all-blank-prompt
// fallback of lastNonEmptyLine (which returns the whole string); that case
// falls back to the untrimmed line so a whitespace-only prompt fails loudly
// instead of falsely succeeding.
func PasteNeedleN(prompt string, maxLen int) string {
	line := lastNonEmptyLine(prompt)
	if trimmed := strings.TrimRightFunc(line, unicode.IsSpace); trimmed != "" {
		line = trimmed
	}
	if len(line) <= maxLen {
		return line
	}
	return line[len(line)-maxLen:]
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return lines[i]
		}
	}
	return s
}
