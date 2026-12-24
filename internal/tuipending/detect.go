// Package tuipending detects per-tool permission dialogs in Claude and opencode
// TUI pane captures and returns structured data suitable for the dashboard API.
package tuipending

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// PendingPrompt is a detected per-tool permission dialog in a TUI pane.
//
// ID is a stable opaque identifier derived from the question, context (when
// present), and option keys.
// It remains constant across consecutive pane captures for the same dialog
// even as the Active cursor moves between options. Clients should include ID
// in answer-prompt requests so the server can detect duplicate submissions.
type PendingPrompt struct {
	ID       string         `json:"id"`
	Question string         `json:"question"`
	Context  string         `json:"context,omitempty"`
	Options  []PromptOption `json:"options"`
	// Kind distinguishes the dialog family so callers can decide navigate-vs-type
	// and pick the right UI treatment without inferring it from option shape.
	// "select" for an unnumbered arrow-select dialog (see
	// DetectClaudeSelectDialog); empty for the existing numbered permission/
	// AskUserQuestion/plan/codex paths.
	Kind string `json:"kind,omitempty"`
	// Input is the visible text in the OpenCode rejection feedback field,
	// with newlines between wrapped rows.
	Input string `json:"-"`
}

// UsesHorizontalNavigation reports whether the options are arranged left to right.
func (p *PendingPrompt) UsesHorizontalNavigation() bool {
	return p.Kind == KindOpencodeHorizontal || p.Kind == KindOpencodeAlways
}

// PromptOption is one selectable entry in the permission dialog.
// Active is true when the TUI cursor is currently on this option; it is
// used by the answer handler to navigate from the current position to the
// desired option without resetting the cursor unconditionally.
type PromptOption struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Active bool   `json:"active,omitempty"`
}

// bottomScanLines is the number of non-empty lines from the bottom of the pane
// to scan. Claude renders its permission dialog in the lower portion of the
// screen with footer rows below it. AskUserQuestion menus can have 4+ options
// with description lines each, so use a larger window.
const bottomScanLines = 20

// planDialogMarkers contains substrings that uniquely identify the
// ExitPlanMode plan-approval dialog. When any marker is found in the bottom
// scan window, DetectClaude returns nil so the plan banner handles it
// exclusively, avoiding double-rendering. The primary marker is the stable
// question text; the option-label variants guard against partial pane captures
// where the question line has scrolled out of the scan window.
var planDialogMarkers = []string{
	"Claude has written up a plan and is ready to execute", // primary — stable across versions
	"Yes, and bypass permissions",                          // Claude Code >= 2.1.146
	"Yes, and auto-accept edits",                           // legacy option label
	"Yes, manually approve edits",
	"Tell Claude what to change",
	"Implement this plan?",     // Codex plan approval heading
	"Yes, implement this plan", // Codex option 1
	"No, stay in Plan mode",    // Codex option 3
}

// menuRowRe matches Claude's numbered permission-dialog option rows.
//
// Examples:
//
//	❯ 1. Yes
//	  2. No
//	  3. No, and don't ask again
//
// Group 1: digit key. Group 2: label text.
var menuRowRe = regexp.MustCompile(`^(?:❯\s+|\s+)?(\d+)\.\s+(.+)$`)

// PaneClass is the mutually exclusive classification of what a Claude TUI
// pane currently shows, as determined by Classify.
type PaneClass string

const (
	// PaneClassNone means no dialog is detected in the pane.
	PaneClassNone PaneClass = "none"
	// PaneClassPermission means a generic per-tool permission dialog is
	// detected (a cursor-bearing numbered block that is not a question form).
	PaneClassPermission PaneClass = "permission"
	// PaneClassAskUserQuestion means an AskUserQuestion form is detected,
	// in either layout (see isAskUserQuestionForm).
	PaneClassAskUserQuestion PaneClass = "ask_user_question"
	// PaneClassPlan means the ExitPlanMode plan-approval dialog is detected.
	PaneClassPlan PaneClass = "plan"
	// PaneClassSelect means an unnumbered, arrow-selected startup chooser
	// (e.g. Claude Code's "now uses usage credits" model-switch dialog) is
	// detected.
	PaneClassSelect PaneClass = "select"
	// PaneClassQuota means Claude's usage-limit menu (/rate-limit-options:
	// "Stop and wait for limit to reset", "Wait here, then continue
	// automatically", "Add funds…", "Upgrade your plan") is the current
	// cursor-bearing menu. It is not a tool permission prompt and does not
	// wait on a human: orcha continues the session once quota frees up.
	PaneClassQuota PaneClass = "quota"
)

// quotaMenuLabelMarkers are lower-cased substrings of Claude's usage-limit
// menu option labels. A block counts as the quota menu only when at least
// quotaMenuMinMatches of its option labels contain one of them.
var quotaMenuLabelMarkers = []string{
	"stop and wait for limit to reset",
	"wait here",
	"continue automatically",
	"usage credits",
	"add funds",
	"upgrade your plan",
}

const quotaMenuMinMatches = 2

// isQuotaMenuBlock reports whether the current cursor-bearing numbered block
// is Claude's usage-limit menu. It reads only the block's option labels, so
// rate-limit text left in scrollback ("You've hit your limit",
// "/rate-limit-options") can never classify a pane as quota on its own.
func isQuotaMenuBlock(block menuBlock) bool {
	if !block.cursorSeen || len(block.options) < quotaMenuMinMatches {
		return false
	}
	matches := 0
	for _, opt := range block.options {
		label := strings.ToLower(opt.Label)
		for _, marker := range quotaMenuLabelMarkers {
			if strings.Contains(label, marker) {
				matches++
				break
			}
		}
	}
	return matches >= quotaMenuMinMatches
}

// DetectClaudeQuotaMenu reports whether a Claude pane currently shows the
// usage-limit menu (Classify == PaneClassQuota).
func DetectClaudeQuotaMenu(pane string) bool {
	return Classify(pane) == PaneClassQuota
}

// menuBlock is the result of scanning a pane's bottom lines for a
// numbered-option dialog block. It is the shared parse shared by DetectClaude,
// DetectAskUserQuestionForm and Classify.
type menuBlock struct {
	// firstMenuIdx is the index (into the scanned lines) of the first row of
	// the surviving option block, or -1 if no block was found.
	firstMenuIdx int
	options      []PromptOption
	// cursorSeen is true when the ❯ cursor was found on one of the options.
	cursorSeen bool
	// separatorAfterCursor is true when a horizontal-rule separator line
	// immediately ended the cursor-bearing block (i.e. meta-options are
	// rendered below it, as in the AskUserQuestion form).
	separatorAfterCursor bool
}

// scanMenuBlock walks lines looking for consecutive blocks of numbered menu
// rows. Description lines (indented non-numbered text beneath an option
// label) are skipped within a block. A separator line (box-drawing chars)
// ends the current block: if it carried the ❯ cursor, scanning stops there so
// meta-options rendered below a horizontal rule are excluded; otherwise the
// block is stale numbered prose (e.g. a preceding summary) — it is discarded
// and scanning continues for a later, cursor-bearing block.
func scanMenuBlock(lines []string) menuBlock {
	firstMenuIdx := -1
	var options []PromptOption
	cursorSeen := false
	separatorAfterCursor := false
	for i, line := range lines {
		m := menuRowRe.FindStringSubmatch(line)
		if m == nil {
			if len(options) > 0 {
				if isSeparatorLine(line) {
					if cursorSeen {
						separatorAfterCursor = true
						break
					}
					firstMenuIdx = -1
					options = nil
					cursorSeen = false
				}
				continue // skip description lines interleaved with options
			}
			continue
		}
		if firstMenuIdx == -1 {
			firstMenuIdx = i
		}
		if strings.HasPrefix(line, "❯") {
			cursorSeen = true
		}
		options = append(options, PromptOption{Key: m[1], Label: strings.TrimSpace(m[2])})
	}
	return menuBlock{
		firstMenuIdx:         firstMenuIdx,
		options:              options,
		cursorSeen:           cursorSeen,
		separatorAfterCursor: separatorAfterCursor,
	}
}

// matchesPlanDialogMarker reports whether any line in lines contains one of
// the planDialogMarkers substrings.
func matchesPlanDialogMarker(lines []string) bool {
	for _, line := range lines {
		for _, marker := range planDialogMarkers {
			if strings.Contains(line, marker) {
				return true
			}
		}
	}
	return false
}

// exitPlanModeHeadingRe matches a normalised "exit plan mode" heading,
// case-insensitively and tolerant of surrounding punctuation/box padding
// (e.g. "Exit plan mode?", "Claude wants to exit plan mode"). It is
// deliberately loose about spacing since callers already trim each line.
var exitPlanModeHeadingRe = regexp.MustCompile(`(?i)exit\s+plan\s+mode`)

// isPlanDialogLines is the single predicate that decides whether the scanned
// bottom lines of a Claude pane show the ExitPlanMode plan-approval dialog.
// IsPlanDialog, Classify and DetectClaude all route through this function
// (on the same scanMenuBlock result) so the three can never disagree.
//
// Returns true when either holds:
//  1. A legacy option-label marker (planDialogMarkers) is present anywhere in
//     lines. These are dialog-specific labels, so no menu-structure gate is
//     required; this guards partial pane captures where the heading itself
//     has scrolled out of the scan window.
//  2. A normalised "exit plan mode" heading appears above the first menu row
//     of a cursor-bearing, at-least-two-option block. The structural gate
//     (cursor + numbered menu below the heading) is what stops ordinary
//     prose that merely mentions exiting plan mode — a director summary, a
//     transcript echo — from being misread as a live dialog.
func isPlanDialogLines(lines []string, block menuBlock) bool {
	if matchesPlanDialogMarker(lines) {
		return true
	}
	if !block.cursorSeen || len(block.options) < 2 || block.firstMenuIdx <= 0 {
		return false
	}
	for i := 0; i < block.firstMenuIdx && i < len(lines); i++ {
		if exitPlanModeHeadingRe.MatchString(lines[i]) {
			return true
		}
	}
	return false
}

// Classify parses the bottom portion of a Claude TUI pane and reports which
// single, mutually exclusive dialog state it shows. Precedence order:
//  1. PaneClassPlan — the ExitPlanMode plan-approval dialog.
//  2. PaneClassSelect — an unnumbered, arrow-selected startup chooser.
//  3. PaneClassQuota — Claude's usage-limit menu, identified only from the
//     option labels of the current cursor-bearing block (see
//     isQuotaMenuBlock), never from rate-limit text in scrollback.
//  4. PaneClassAskUserQuestion — a question form (see isAskUserQuestionForm).
//  5. PaneClassPermission — any other cursor-bearing numbered option block.
//  6. PaneClassNone — no dialog detected.
//
// Only Claude-family panes are supported. For other runtimes, callers should
// not call this function.
func Classify(pane string) PaneClass {
	lines := lastNonEmptyLines(pane, bottomScanLines)
	block := scanMenuBlock(lines)

	if isPlanDialogLines(lines, block) {
		return PaneClassPlan
	}

	if DetectClaudeSelectDialog(pane) != nil {
		return PaneClassSelect
	}

	if isQuotaMenuBlock(block) {
		return PaneClassQuota
	}

	// Checked before the cursor requirement below: on a tall form the cursor
	// row can sit above the bottomScanLines window.
	if isAskUserQuestionForm(pane, block) {
		return PaneClassAskUserQuestion
	}
	if len(block.options) == 0 || !block.cursorSeen {
		return PaneClassNone
	}
	return PaneClassPermission
}

// DetectClaude parses the bottom portion of a Claude TUI pane and returns the
// detected per-tool permission dialog, or nil when:
//   - no numbered menu rows are found in the bottom scan window, or
//   - the pane shows the ExitPlanMode dialog (handled by the plan banner), or
//   - the pane shows Claude's usage-limit menu (PaneClassQuota), which is a
//     quota wait, not a permission prompt.
//
// Only Claude-family panes are supported. For other runtimes, callers should
// not call this function and treat the result as nil.
func DetectClaude(pane string) *PendingPrompt {
	lines := lastNonEmptyLines(pane, bottomScanLines)
	block := scanMenuBlock(lines)

	// Skip the ExitPlanMode plan-decision dialog — the dashboard has a
	// dedicated plan banner for it.
	if isPlanDialogLines(lines, block) {
		return nil
	}
	if isQuotaMenuBlock(block) {
		return nil
	}

	firstMenuIdx, options := block.firstMenuIdx, block.options

	if len(options) == 0 {
		return nil
	}

	// Require the ❯ cursor on at least one option. Without it the block is
	// plain numbered text (e.g. a director closing summary), not a dialog.
	if !block.cursorSeen {
		return nil
	}

	// The question line immediately precedes the first menu row.
	question := ""
	if firstMenuIdx > 0 {
		question = strings.TrimSpace(lines[firstMenuIdx-1])
	}

	// Gather context lines above the question (up to 5, stop at box/separator borders).
	var context string
	if firstMenuIdx > 1 {
		var ctxLines []string
		for i := firstMenuIdx - 2; i >= 0 && len(ctxLines) < 5; i-- {
			l := lines[i]
			if isSeparatorLine(l) || isBoxBorderLine(l) {
				break
			}
			ctxLines = append(ctxLines, l)
		}
		// Reverse to original top-to-bottom order.
		for i, j := 0, len(ctxLines)-1; i < j; i, j = i+1, j-1 {
			ctxLines[i], ctxLines[j] = ctxLines[j], ctxLines[i]
		}
		context = strings.TrimSpace(strings.Join(ctxLines, "\n"))
	}

	return &PendingPrompt{
		ID:       PromptID(question, options),
		Question: question,
		Context:  context,
		Options:  options,
	}
}

// selectDialogRawScanLines is the number of raw (untrimmed) trailing pane
// lines scanned by DetectClaudeSelectDialog. Unlike bottomScanLines, this
// bound is applied before blank lines are dropped, since the detector
// depends on blank-line gaps and exact indentation that lastNonEmptyLines
// would destroy.
const selectDialogRawScanLines = 40

// selectDialogFooterMarker is the stable marker identifying Claude's
// unnumbered arrow-select startup chooser family (e.g. the "Fable 5 now uses
// usage credits" model-switch dialog). The heading and option text vary
// dialog to dialog, so detection gates on this footer plus option-block
// structure rather than any dialog-specific copy. It is lowercase and matched
// without regard to case: the capitals of footer hints vary between releases.
const selectDialogFooterMarker = "enter to confirm"

// selectOptionRowRe matches one row of Claude's unnumbered arrow-select
// dialog, on a raw (untrimmed) pane line. The cursor row is exactly two
// spaces, the ❯ glyph, and one space before the label; the non-cursor row is
// exactly four spaces before the label. This indentation is the only signal
// distinguishing an option row from the ordinary "❯" composer row, so it is
// matched against raw lines rather than the trimmed lines lastNonEmptyLines
// produces.
var selectOptionRowRe = regexp.MustCompile(`^(?:  ❯ |    )(\S.*?)\s*$`)

// numberedLabelRe matches a label that is itself a numbered menu entry
// ("1. Yes"). Rows whose label matches this are excluded from the select
// dialog's option block — numbered dialogs are DetectClaude's exclusive
// domain.
var numberedLabelRe = regexp.MustCompile(`^\d+\.\s`)

// slugNonAlnumRe matches runs of characters that are not lowercase ASCII
// letters or digits, used by slugifyOptionLabel to build stable option keys.
var slugNonAlnumRe = regexp.MustCompile(`[^a-z0-9]+`)

// slugifyOptionLabel derives a stable, URL/JSON-safe option key from a select
// dialog's option label, e.g. "Switch to Sonnet 5 and continue" ->
// "switch-to-sonnet-5-and-continue". Keys are used (rather than indices) so
// they stay meaningful and collision-free across arbitrary future dialogs.
func slugifyOptionLabel(label string) string {
	s := strings.ToLower(label)
	s = slugNonAlnumRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// rawTailLines returns the last n lines of pane, split on "\n" and otherwise
// untouched (no trimming, internal blank lines retained), in original
// top-to-bottom order. Wholly-blank trailing lines are dropped before the
// window is taken: tmux pads a captured pane with blank rows down to the
// pane's full height, and on a tall pane that padding can otherwise push a
// dialog rendered near the top of the content out of a fixed-size tail
// window even though it is the most recent real content.
func rawTailLines(pane string, n int) []string {
	raw := strings.Split(pane, "\n")
	end := len(raw)
	for end > 0 && strings.TrimSpace(raw[end-1]) == "" {
		end--
	}
	raw = raw[:end]
	if len(raw) <= n {
		return raw
	}
	return raw[len(raw)-n:]
}

// DetectClaudeSelectDialog parses the trailing raw lines of a Claude TUI pane
// and returns the detected unnumbered, arrow-selected startup chooser (e.g.
// the "Fable 5 now uses usage credits" model-switch dialog), or nil when no
// such dialog is present.
//
// Detection requires, all conditions:
//   - A footer line containing "Enter to confirm", in any case.
//   - Above that footer (skipping any blank lines directly above it), a
//     contiguous run of at least 2 option rows matching selectOptionRowRe.
//   - Exactly one of those rows carries the ❯ cursor; zero or more than one
//     means the dialog state is ambiguous and nil is returned rather than
//     guessing.
//   - None of the option rows are themselves numbered ("1. Yes") — those stay
//     on DetectClaude.
//
// The returned prompt's Question is the heading line of the message block
// above the option rows (e.g. "Fable 5 now uses usage credits"); Context
// holds any additional body lines between the heading and the options.
// Option keys are slugified labels (see slugifyOptionLabel), not indices, so
// they remain stable across consecutive captures as the cursor moves and are
// structurally distinct from a numbered dialog's digit keys.
func DetectClaudeSelectDialog(pane string) *PendingPrompt {
	lines := rawTailLines(pane, selectDialogRawScanLines)

	// Search from the bottom: a captured pane can include an older,
	// already-resolved chooser earlier in its transcript in addition to the
	// live screen state. Taking the first (topmost) footer match would treat
	// that stale dialog as live even though later pane content shows it has
	// already been dismissed. The bottommost match is the one closest to the
	// pane's current state.
	footerIdx := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(strings.ToLower(lines[i]), selectDialogFooterMarker) {
			footerIdx = i
			break
		}
	}
	if footerIdx == -1 {
		return nil
	}

	// Skip blank lines directly above the footer.
	i := footerIdx - 1
	for i >= 0 && strings.TrimSpace(lines[i]) == "" {
		i--
	}
	if i < 0 {
		return nil
	}

	// Walk upward collecting the contiguous run of option rows.
	var options []PromptOption
	cursorCount := 0
	firstOptionIdx := -1
	for i >= 0 {
		line := lines[i]
		m := selectOptionRowRe.FindStringSubmatch(line)
		if m == nil {
			break
		}
		label := strings.TrimSpace(m[1])
		if numberedLabelRe.MatchString(label) {
			break
		}
		active := strings.HasPrefix(line, "  ❯ ")
		if active {
			cursorCount++
		}
		options = append(options, PromptOption{Key: slugifyOptionLabel(label), Label: label, Active: active})
		firstOptionIdx = i
		i--
	}
	if len(options) < 2 || cursorCount != 1 {
		return nil
	}
	// options were collected bottom-to-top; reverse to screen order.
	for a, b := 0, len(options)-1; a < b; a, b = a+1, b-1 {
		options[a], options[b] = options[b], options[a]
	}

	// Gather the message block above the options: a contiguous run of lines
	// bounded by a separator/box-border line (or the top of the scan window).
	// The first non-blank line of that block is the heading (Question); the
	// rest is Context.
	var msgLines []string
	for j := firstOptionIdx - 1; j >= 0; j-- {
		trimmed := strings.TrimSpace(lines[j])
		if isSeparatorLine(trimmed) || isBoxBorderLine(trimmed) {
			break
		}
		msgLines = append(msgLines, trimmed)
	}
	for a, b := 0, len(msgLines)-1; a < b; a, b = a+1, b-1 {
		msgLines[a], msgLines[b] = msgLines[b], msgLines[a]
	}
	for len(msgLines) > 0 && msgLines[0] == "" {
		msgLines = msgLines[1:]
	}
	for len(msgLines) > 0 && msgLines[len(msgLines)-1] == "" {
		msgLines = msgLines[:len(msgLines)-1]
	}

	question := ""
	context := ""
	if len(msgLines) > 0 {
		question = msgLines[0]
		context = strings.TrimSpace(strings.Join(msgLines[1:], "\n"))
	}

	return &PendingPrompt{
		ID:       PromptID(question, options),
		Question: question,
		Context:  context,
		Options:  options,
		Kind:     "select",
	}
}

// NavigationKeys computes the tmux key sequence to navigate a select-kind
// PendingPrompt from its currently Active option to the option identified by
// key, followed by a confirming "Enter". For example, moving from an active
// option to the one two rows below returns ["Down", "Down", "Enter"]; when
// key is already active it returns ["Enter"] with no arrow keys.
//
// Returns an error, and no keys, when key does not match any option (the
// caller must never guess) or when no option is currently Active (the cursor
// position is unknown, so a direction cannot be computed).
func NavigationKeys(prompt *PendingPrompt, key string) ([]string, error) {
	if prompt == nil {
		return nil, errors.New("tuipending: prompt is nil")
	}
	activeIdx := -1
	targetIdx := -1
	for i, opt := range prompt.Options {
		if opt.Active {
			activeIdx = i
		}
		if opt.Key == key {
			targetIdx = i
		}
	}
	if targetIdx < 0 {
		return nil, ErrKeyNotInOptions
	}
	if activeIdx < 0 {
		return nil, ErrNoActiveOption
	}

	steps := targetIdx - activeIdx
	backward, forward := "Up", "Down"
	if prompt.UsesHorizontalNavigation() {
		backward, forward = "Left", "Right"
	}
	arrowKey := forward
	if steps < 0 {
		steps = -steps
		arrowKey = backward
	}
	keys := make([]string, 0, steps+1)
	for i := 0; i < steps; i++ {
		keys = append(keys, arrowKey)
	}
	keys = append(keys, "Enter")
	return keys, nil
}

// ErrKeyNotInOptions is returned by NavigationKeys when the requested key is
// not one of the prompt's current options.
var ErrKeyNotInOptions = errors.New("tuipending: key not in options")

// ErrNoActiveOption is returned by NavigationKeys when no option in the
// prompt is currently Active, so the cursor's position (and therefore the
// navigation direction) is unknown.
var ErrNoActiveOption = errors.New("tuipending: no active option")

// PromptID derives a stable string identifier from a prompt's question and
// option keys. It excludes the Active (cursor) field so the ID remains
// constant while the user navigates between options. The same dialog seen on
// consecutive pane captures always produces the same ID.
func PromptID(question string, options []PromptOption) string {
	keys := make([]string, len(options))
	for i, opt := range options {
		keys[i] = opt.Key
	}
	return question + "|" + strings.Join(keys, ",")
}

// PromptIDWithContext derives a stable identifier for dialogs whose context is
// part of the request being authorized. Like PromptID, it deliberately omits
// the Active cursor field so navigation does not make a prompt stale.
func PromptIDWithContext(question, context string, options []PromptOption) string {
	keys := make([]string, len(options))
	for i, opt := range options {
		keys[i] = opt.Key
	}
	// Escape text components so IDs remain safe opaque strings for API clients
	// even when context contains newlines or quotes.
	return url.QueryEscape(question) + "|" + url.QueryEscape(context) + "|" + strings.Join(keys, ",")
}

// claudeActiveGenerationMarker is the substring Claude Code renders in its
// status line while a turn is actively generating, e.g.
// "✻ Thinking... (3s · esc to interrupt)". Unlike the older TUI, Claude Code
// 2.x keeps the "❯" input bar rendered on screen throughout generation, so
// this marker — not the presence/absence of "❯" — is what actually
// distinguishes a busy pane from an idle one.
const claudeActiveGenerationMarker = "esc to interrupt"

// ClaudeComposerState is the readiness classification of the active bottom
// region of a Claude TUI pane, used to gate actions (like the director
// post-approval reminder) that must never be sent into a busy pane.
type ClaudeComposerState struct {
	// Working is true when an active-generation status signal is present in
	// the active bottom region.
	Working bool
	// ComposerPresent is true when the input composer's "❯" row is present in
	// the active bottom region (as opposed to a numbered-dialog cursor row, or
	// a "❯" that has scrolled out of the active region into history).
	ComposerPresent bool
}

// DetectClaudeComposerState classifies pane's active bottom region for
// generation activity and composer presence. See ClaudeComposerIdle for the
// conjunctive readiness predicate callers should normally use.
func DetectClaudeComposerState(pane string) ClaudeComposerState {
	lines := lastNonEmptyLines(pane, bottomScanLines)
	var state ClaudeComposerState
	for _, line := range lines {
		if strings.Contains(line, claudeActiveGenerationMarker) {
			state.Working = true
		}
		if isComposerLine(line) {
			state.ComposerPresent = true
		}
	}
	return state
}

// ClaudeComposerIdle reports whether pane's active bottom region shows the
// Claude Code composer genuinely idle and ready to accept input: no
// active-generation signal, and the composer row present. A single call is a
// single-poll snapshot — callers that must not act on a transient gap between
// tool calls should require this to hold across several consecutive polls.
func ClaudeComposerIdle(pane string) bool {
	state := DetectClaudeComposerState(pane)
	return !state.Working && state.ComposerPresent
}

// ClaudeComposerContent returns the trimmed text following the "❯" glyph on
// the composer row within pane's active bottom region, and whether a
// composer row was found at all. Used to detect a stray reminder copy left
// over in the composer from a previous failed delivery attempt.
func ClaudeComposerContent(pane string) (text string, present bool) {
	lines := lastNonEmptyLines(pane, bottomScanLines)
	for _, line := range lines {
		if !isComposerLine(line) {
			continue
		}
		if idx := strings.Index(line, "❯"); idx >= 0 {
			text = strings.TrimSpace(line[idx+len("❯"):])
		}
		present = true
	}
	return text, present
}

// isComposerLine reports whether line is (or contains) the Claude Code
// input-composer row: a "❯" prompt glyph, optionally preceded or followed by
// other footer text, and optionally followed by typed/pasted content. It
// deliberately excludes numbered-dialog cursor rows (e.g. "❯ 1. Yes"), which
// share the same glyph but are a menu selection, not the composer.
func isComposerLine(line string) bool {
	if !strings.Contains(line, "❯") {
		return false
	}
	return menuRowRe.FindStringSubmatch(line) == nil
}

// isSeparatorLine reports whether line is a horizontal separator drawn with
// Unicode box-drawing characters (─ U+2500, ━ U+2501, ═ U+2550). Claude
// AskUserQuestion renders one between primary options and meta-options.
func isSeparatorLine(line string) bool {
	return strings.HasPrefix(line, "─") ||
		strings.HasPrefix(line, "━") ||
		strings.HasPrefix(line, "═")
}

// isBoxBorderLine reports whether line starts with a box-drawing corner
// character (╭ U+256D, ╰ U+2570). Claude renders these as panel borders.
func isBoxBorderLine(line string) bool {
	return strings.HasPrefix(line, "╭") || strings.HasPrefix(line, "╰")
}

// DetectAskUserQuestionForm reports whether the Claude TUI pane currently shows
// an active AskUserQuestion form. It shares isAskUserQuestionForm with Classify.
func DetectAskUserQuestionForm(pane string) bool {
	return isAskUserQuestionForm(pane, scanMenuBlock(lastNonEmptyLines(pane, bottomScanLines)))
}

// isAskUserQuestionForm is the single predicate for "a question form is on
// screen". block is the scanMenuBlock result for pane's bottom lines. It
// accepts either layout:
//   - Before Claude Code 2.1.339: a separator line directly after the
//     cursor-bearing option block. Permission dialogs never contain one.
//   - Claude Code 2.1.339 and later: see DetectAskHeaderForm.
func isAskUserQuestionForm(pane string, block menuBlock) bool {
	return (block.cursorSeen && block.separatorAfterCursor) || DetectAskHeaderForm(pane)
}

// askHeaderRe matches the first line of a 2.1.339 question form:
// "Ask · Choice" for one question, "Ask  First ✔   Second   Submit" for several.
var askHeaderRe = regexp.MustCompile(`^ {0,2}Ask(?: · |\s{2,})\S`)

// moreLinesRe matches the "↑ 9 more lines" row Claude draws at the bottom of
// the screen when a form is taller than the pane.
var moreLinesRe = regexp.MustCompile(`^[↑↓] \d+ more lines?$`)

// askFooterActions are the footer hints a 2.1.339 question form can show,
// depending on which row has focus. Permission dialogs show none of them.
// 2.1.347 shows them in lowercase, so they are matched against a lowercased
// footer.
var askFooterActions = []string{"enter to select", "enter to submit", "enter to confirm", "space to toggle"}

// AskCustomRowLabel is the placeholder of the free-text row.
const AskCustomRowLabel = "Type something else"

// DetectAskHeaderForm reports whether pane shows a live question form (or its
// review screen) in the Claude Code 2.1.339 layout:
//
//	Ask  First   Second   Submit
//
//	Which option do you pick?
//	❯ 1. A
//	     Description of A.
//	  2. B
//	     Description of B.
//	  3. Type something else
//
//	↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel
//
// It starts at the footer and reads up through the whole pane, because long
// descriptions push the header out of the bottomScanLines window. The footer
// must be the last thing on screen, so a form quoted in the transcript, with
// the composer or another dialog below it, does not match.
//
// "↑/↓ to navigate" is not required: Claude drops it when the footer does not
// fit, which already happens at 80 columns while the free-text row has focus.
//
// When the form is taller than the pane, its header, and often its cursor, are
// cut off the top. The free-text row then stands in for the header and the
// "↑ N more lines" row for the cursor.
func DetectAskHeaderForm(pane string) bool {
	_, ok := ParseAskForm(pane)
	return ok
}

// AskForm is a parsed Claude Code 2.1.339 question form or review screen.
type AskForm struct {
	// Text is the part of the pane that belongs to the form: everything from
	// its header down, or the whole pane when the header is cut off. The
	// transcript above the form often repeats the question text.
	Text string
	// Question is the text between the header and row 1, or what is left of it
	// when Clipped. It is empty when row 1 is not visible.
	Question string
	// Clipped means the header is cut off the top of the pane.
	Clipped bool
	// Rows are the visible numbered rows, top to bottom. The last row of a
	// question is its free-text row.
	Rows []AskRow
	// Cursor is the number of the focused row. The unnumbered Next/Submit row
	// counts as one more than the last numbered row. 0 means not visible.
	Cursor int
	// Tail is set, and Rows is empty, when typed free text is so long that even
	// the first line of its row is cut off. It is the visible end of that text.
	Tail string
	// OnAction means the cursor is on the unnumbered Next/Submit row.
	OnAction bool
}

// AskRow is one numbered row of an AskForm.
type AskRow struct {
	Num     int
	Label   string // first rendered line, without the checkbox or "answered" mark
	Checked bool
	// Text is everything rendered in the row after its checkbox: the label or
	// typed text, any wrapped lines, and the description. Nothing is stripped
	// from its end, so a typed "✔" is kept. In a single-select row a final " ✔"
	// can also be the "answered" mark.
	Text string
}

// Review reports whether the form is on its review screen. A question always
// has a free-text row after its options, so options that happen to have the
// same labels do not match.
func (f AskForm) Review() bool {
	return len(f.Rows) == 2 && f.Rows[0].Num == 1 &&
		f.Rows[0].Label == "Submit answers" && f.Rows[1].Label == "Cancel"
}

// Row returns the visible row with the given number.
func (f AskForm) Row(num int) (AskRow, bool) {
	for _, row := range f.Rows {
		if row.Num == num {
			return row, true
		}
	}
	return AskRow{}, false
}

// Rows are recognised by their exact indentation. Descriptions and wrapped
// labels are indented further, so text in them that looks like a row, a cursor
// or a header is not mistaken for one.
var (
	askRowRe       = regexp.MustCompile(`^  (❯| ) (\d+)\. (?:\[(.)\] )?\s*(.*)$`)
	askActionRowRe = regexp.MustCompile(`^  ❯\s+(?:Next|Submit)\s*$`)
	// askActionLineRe also matches the action row without the cursor.
	askActionLineRe = regexp.MustCompile(`^  (?:❯| ) {4}(?:Next|Submit)\s*$`)
)

// askHeaderAtTop checks the pane lines above a candidate Ask header.
func askHeaderAtTop(above []string) bool {
	i := len(above) - 1
	if i < 0 || isSeparatorLine(above[i]) {
		return true
	}
	if strings.TrimSpace(above[i]) != "" {
		return false
	}
	for i >= 0 && strings.TrimSpace(above[i]) == "" {
		i--
	}
	if i < 0 {
		return true // The capture starts in the gap below the plan banner.
	}

	// Claude indents the banner and each wrapped path line by two spaces.
	// Anchor the banner to the top rule or the capture boundary so similar
	// text among the question lines cannot start a form.
	last := i
	for ; i >= 0 && strings.HasPrefix(above[i], "  ") && strings.TrimSpace(above[i]) != ""; i-- {
		path, banner := strings.CutPrefix(strings.TrimRight(above[i], " "), "  Planning:")
		if banner && (strings.HasPrefix(path, " ") || (path == "" && i < last)) {
			return i == 0 || isSeparatorLine(above[i-1])
		}
	}
	return false
}

// ParseAskForm parses the live form DetectAskHeaderForm describes.
func ParseAskForm(pane string) (form AskForm, ok bool) {
	raw := strings.Split(pane, "\n")
	lines, _ := trimMoreLinesRows(raw)
	if len(lines) == 0 {
		return AskForm{}, false
	}
	footer := strings.TrimSpace(lines[len(lines)-1])
	lines = lines[:len(lines)-1]
	// A narrow pane wraps the footer after a "·".
	if n := len(lines); n > 0 && strings.HasSuffix(strings.TrimSpace(lines[n-1]), "·") {
		footer = strings.TrimSpace(lines[n-1]) + " " + footer
		lines = lines[:n-1]
	}
	footer = strings.ToLower(footer)
	if !strings.HasSuffix(footer, "esc to cancel") || !containsAny(footer, askFooterActions) {
		return AskForm{}, false
	}
	lines, clipped := trimMoreLinesRows(lines)

	// Only multi-select questions have an action row.
	multi := strings.Contains(footer, "enter to confirm") || strings.Contains(footer, "space to toggle")
	typing := strings.Contains(footer, "ctrl+g to edit")
	header := false
	var below []string // lines between the current one and the row below it
	form.Text = pane
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if askHeaderRe.MatchString(line) && askHeaderAtTop(lines[:i]) {
			header = true
			form.Text = strings.Join(raw[i:], "\n")
			break
		}
		// A rule without the header below it, the composer, or an earlier
		// prompt: not a form. Inside a form these would be indented.
		if isSeparatorLine(line) || strings.HasPrefix(line, "❯") {
			return AskForm{}, false
		}
		if len(form.Rows) == 0 && askActionRowRe.MatchString(line) {
			form.OnAction = true
		}
		// Numbers count down to 1. Anything above row 1 is question text.
		if m := askRowRe.FindStringSubmatch(line); m != nil {
			num, err := strconv.Atoi(m[2])
			if err != nil || (len(form.Rows) > 0 && num != form.Rows[0].Num-1) || num < 1 {
				below = append([]string{line}, below...)
				continue
			}
			label := strings.TrimSpace(m[4])
			if m[3] == "" {
				label = strings.TrimSpace(strings.TrimSuffix(label, " ✔"))
			} else if len(form.Rows) == 0 {
				below = trimActionRow(below)
			}
			text := strings.TrimSpace(strings.Join(append([]string{m[4]}, below...), "\n"))
			below = nil
			row := AskRow{Num: num, Label: label, Checked: m[3] != "" && m[3] != " ", Text: text}
			form.Rows = append([]AskRow{row}, form.Rows...)
			if m[1] == "❯" {
				form.Cursor = num
			}
			continue
		}
		below = append([]string{line}, below...)
	}
	form.Clipped = !header
	if len(form.Rows) == 0 {
		if header || !clipped || !(typing || form.OnAction) {
			return AskForm{}, false
		}
		if multi {
			below = trimActionRow(below)
		}
		form.Tail = strings.TrimSpace(strings.Join(below, "\n"))
		return form, form.Tail != ""
	}
	if form.Rows[0].Num == 1 {
		form.Question = strings.TrimSpace(strings.Join(stripAskGutter(below), "\n"))
	}
	last := form.Rows[len(form.Rows)-1]
	if form.OnAction {
		form.Cursor = last.Num + 1
	}
	if header {
		return form, form.Cursor > 0
	}
	// Long answers push the header off the review screen.
	if form.Review() {
		return form, form.Cursor > 0 && clipped
	}
	// Typing replaces the free-text placeholder, but changes the footer too.
	customRow := last.Label == AskCustomRowLabel || typing
	return form, customRow && (form.Cursor > 0 || clipped)
}

// askGutterRe is the prefix Claude Code 2.1.340 puts on every question line:
// optional indentation, "│", and at most one space.
var askGutterRe = regexp.MustCompile(`^\s*│ ?`)

// stripAskGutter removes the question gutter, but only when every non-blank
// line carries it. A question that merely contains "│", or starts with it on
// one line, is left as it is.
func stripAskGutter(lines []string) []string {
	found := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !askGutterRe.MatchString(line) {
			return lines
		}
		found = true
	}
	if !found {
		return lines
	}
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = askGutterRe.ReplaceAllString(line, "")
	}
	return out
}

// trimActionRow drops the Next/Submit row, and blank lines after it, from the
// lines that follow the last numbered row of a multi-select question.
func trimActionRow(lines []string) []string {
	for n := len(lines); n > 0; n-- {
		if strings.TrimSpace(lines[n-1]) == "" {
			continue
		}
		if askActionLineRe.MatchString(lines[n-1]) {
			return lines[:n-1]
		}
		break
	}
	return lines
}

// trimMoreLinesRows drops trailing blank and "↑ N more lines" rows and reports
// whether there were any of the latter.
func trimMoreLinesRows(lines []string) (trimmed []string, found bool) {
	n := len(lines)
	for ; n > 0; n-- {
		line := strings.TrimSpace(lines[n-1])
		if moreLinesRe.MatchString(line) {
			found = true
		} else if line != "" {
			break
		}
	}
	return lines[:n], found
}

func containsAny(s string, substrs []string) bool {
	for _, sub := range substrs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// IsPlanDialog reports whether the bottom portion of a Claude TUI pane
// currently shows the ExitPlanMode plan-approval dialog. DetectClaude returns
// nil in this situation (the plan banner handles it exclusively), so callers
// that need to confirm a plan dialog is actually on screen — e.g. before
// acting on an approve/reject decision — must use this helper instead.
func IsPlanDialog(pane string) bool {
	lines := lastNonEmptyLines(pane, bottomScanLines)
	block := scanMenuBlock(lines)
	return isPlanDialogLines(lines, block)
}

// PaneSignature returns a stable digest of the last bottomScanLines non-empty
// lines of pane. Two captures with identical bottom content produce equal
// digests; differing bottom content produces unequal digests.
func PaneSignature(pane string) string {
	return strings.Join(lastNonEmptyLines(pane, bottomScanLines), "\n")
}

// lastNonEmptyLines returns up to n of the most-recent non-empty trimmed lines
// from pane, in top-to-bottom (original) order.
func lastNonEmptyLines(pane string, n int) []string {
	raw := strings.Split(pane, "\n")
	var bottom []string
	for i := len(raw) - 1; i >= 0 && len(bottom) < n; i-- {
		line := strings.TrimSpace(raw[i])
		if line != "" {
			bottom = append(bottom, line)
		}
	}
	for i, j := 0, len(bottom)-1; i < j; i, j = i+1, j-1 {
		bottom[i], bottom[j] = bottom[j], bottom[i]
	}
	return bottom
}

// codexMenuRowRe matches codex's numbered approval-dialog option rows.
// The cursor indicator is › (U+203A SINGLE RIGHT-POINTING ANGLE QUOTATION MARK).
// After TrimSpace, active options start with "› N." and inactive options start with "N.".
//
// Examples (after TrimSpace):
//
//	› 1. Yes, proceed (y)
//	2. Yes, and don't ask again for commands that start with `cmd` (p)
//	3. No, and tell Codex what to do differently (esc)
var codexMenuRowRe = regexp.MustCompile(`^(?:›\s+)?(\d+)\.\s+(.+)$`)

// DetectCodex parses the bottom portion of a codex TUI pane and returns the
// detected approval dialog, or nil when:
//   - the pane shows a request_user_input form (see ParseCodexQuestionForm),
//   - no numbered menu rows with the › cursor are found in the bottom scan window, or
//   - the pane shows no approval dialog (e.g. yolo-mode panes, idle panes).
//
// The codex approval dialog structure is:
//
//	  Would you like to run the following command?
//
//	  $ <command>
//
//	› 1. Yes, proceed (y)
//	  2. Yes, and don't ask again for commands that start with `<cmd>` (p)
//	  3. No, and tell Codex what to do differently (esc)
//
//	  Press enter to confirm or esc to cancel
//
// Question is set to the line immediately before the options block (the "$ command"
// context line), which is command-specific and stable within a single dialog. Context
// is the human-readable question line above that ("Would you like to run...").
// Only codex-family panes should be passed; for other runtimes callers should not
// call this function.
func DetectCodex(pane string) *PendingPrompt {
	lines := lastNonEmptyLines(pane, bottomScanLines)
	if IsPlanDialog(pane) || DetectCodexQuestionForm(pane) {
		return nil
	}

	firstMenuIdx := -1
	var options []PromptOption
	cursorSeen := false
	for i, line := range lines {
		m := codexMenuRowRe.FindStringSubmatch(line)
		if m == nil {
			if len(options) > 0 {
				if isSeparatorLine(line) {
					break
				}
				continue
			}
			continue
		}
		if firstMenuIdx == -1 {
			firstMenuIdx = i
		}
		active := strings.HasPrefix(line, "›")
		if active {
			cursorSeen = true
		}
		options = append(options, PromptOption{Key: m[1], Label: strings.TrimSpace(m[2]), Active: active})
	}

	if len(options) == 0 || !cursorSeen {
		return nil
	}

	// The line immediately before the options block is the "$ command" context line.
	// It serves as the question (unique per command, stable across cursor moves).
	// The human-readable question text above it ("Would you like to run...") becomes Context.
	question := ""
	context := ""
	if firstMenuIdx > 0 {
		prevLine := strings.TrimSpace(lines[firstMenuIdx-1])
		if strings.HasPrefix(prevLine, "$") {
			// prevLine is the "$ command" context — use as question for unique stable IDs.
			question = prevLine
			if firstMenuIdx > 1 {
				context = strings.TrimSpace(lines[firstMenuIdx-2])
			}
		} else {
			question = prevLine
		}
	}

	return &PendingPrompt{
		ID:       PromptID(question, options),
		Question: question,
		Context:  context,
		Options:  options,
	}
}

// opencodeMenuRowRe matches an opencode permission-dialog option row. The three
// canonical labels (Allow once, Allow always, Reject; formerly Once, Always,
// Reject) may appear with a leading ❯ cursor
// and optional surrounding whitespace, or with leading spaces only (non-active).
//
// Examples:
//
//	❯ Once
//	  Always
//	  Reject
//	  ❯ Once   (cursor indented)
var opencodeMenuRowRe = regexp.MustCompile(`^\s*(?:❯\s+)?(Allow once|Allow always|Once|Always|Reject)\s*$`)

// ansiEscapeRe removes terminal control sequences that tmux may preserve in a
// capture. Permission matching is deliberately based on visible text only.
var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

func stripANSI(s string) string { return ansiEscapeRe.ReplaceAllString(s, "") }

// opencodeKeyForLabel maps the displayLabel to the semantic key sent to the API.
var opencodeKeyForLabel = map[string]string{
	"Once":         "once",
	"Always":       "always",
	"Reject":       "reject",
	"Allow once":   "once",
	"Allow always": "always",
}

// DetectOpencode parses the bottom portion of an opencode TUI pane and returns
// the detected permission dialog, or nil when the dialog is not active.
//
// The permission menu has three options with semantic keys "once", "always",
// and "reject". Mini renders them horizontally and marks the active option with
// a distinct background, which requires a styled capture. Mini has separate
// dialogs for confirming an always-allow rule and entering rejection feedback.
//
// Vertical menu detection finds the contiguous run of Once/Always/Reject rows
// that contains the ❯ cursor and all three canonical keys. Stale dialog blocks
// that no longer have a cursor are ignored, preventing navigation against stale
// row positions when a new dialog replaces a previous one. Only opencode-family
// panes should be passed; for other runtimes callers should not call this function.
func DetectOpencode(pane string) *PendingPrompt {
	if prompt := detectOpencodeMini(pane); prompt != nil {
		return prompt
	}
	lines := lastNonEmptyLines(stripANSI(pane), bottomScanLines)

	type optMatch struct {
		lineIdx int
		key     string
		label   string
		active  bool
	}

	// Group option rows into maximal contiguous runs. A run is broken when a
	// non-option line appears between option rows.
	var allRuns [][]optMatch
	var currentRun []optMatch

	for i, line := range lines {
		m := opencodeMenuRowRe.FindStringSubmatch(line)
		if m != nil {
			label := m[1]
			key, ok := opencodeKeyForLabel[label]
			if !ok {
				if len(currentRun) > 0 {
					allRuns = append(allRuns, currentRun)
					currentRun = nil
				}
				continue
			}
			// Cursor is present when ❯ appears anywhere in the raw line.
			// TrimLeft strips leading spaces to expose the cursor character.
			active := strings.HasPrefix(strings.TrimLeft(line, " \t"), "❯")
			currentRun = append(currentRun, optMatch{lineIdx: i, key: key, label: label, active: active})
		} else {
			if len(currentRun) > 0 {
				allRuns = append(allRuns, currentRun)
				currentRun = nil
			}
		}
	}
	if len(currentRun) > 0 {
		allRuns = append(allRuns, currentRun)
	}

	// Find the contiguous run that contains the ❯ cursor and all three canonical
	// keys. Stale blocks without a cursor are skipped.
	for _, run := range allRuns {
		found := map[string]bool{}
		cursorSeen := false
		for _, om := range run {
			found[om.key] = true
			if om.active {
				cursorSeen = true
			}
		}
		if !cursorSeen || !found["once"] || !found["always"] || !found["reject"] {
			continue
		}

		// The two non-empty lines immediately before the menu identify the
		// permission request. They are intentionally found from menu structure,
		// rather than a footer, box border, or theme-specific indentation.
		question := ""
		context := ""
		firstOptLineIdx := run[0].lineIdx
		if firstOptLineIdx > 0 {
			candidate := lines[firstOptLineIdx-1]
			// Don't adopt a line that is itself an option row.
			if opencodeMenuRowRe.FindString(candidate) == "" {
				question = candidate
			}
			if firstOptLineIdx > 1 {
				candidate = lines[firstOptLineIdx-2]
				if opencodeMenuRowRe.FindString(candidate) == "" {
					context = candidate
				}
			}
		}

		options := make([]PromptOption, len(run))
		for i, om := range run {
			options[i] = PromptOption{Key: om.key, Label: om.label, Active: om.active}
		}

		return &PendingPrompt{
			// OpenCode's question line can remain the same while the preceding
			// permission/tool context changes. Include both in the stable dialog
			// identity so an answer cannot be committed to the replacement.
			ID:       PromptIDWithContext(question, context, options),
			Question: question,
			Context:  context,
			Options:  options,
		}
	}
	return nil
}
