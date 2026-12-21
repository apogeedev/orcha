package conversation

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// claudeJSONLScheme marks a capture row whose JSONL file has not been
// resolved yet; the value following the colon is the worktree cwd.
const claudeJSONLScheme = "claude-jsonl:"

// claudeProjectsSegment identifies a resolved Claude transcript path so the
// ingester and reaper can distinguish it from pipe-pane log files.
const claudeProjectsSegment = "/.claude/projects/"

// maxToolResultBytes caps each rendered tool-result block. Tool output can be
// many MB (full file dumps); the rendered text view truncates to keep the
// SQLite row reasonable while still preserving the head of the result.
const maxToolResultBytes = 8 * 1024

// claudeJSONLLaunchGrace is the amount of time after RegisterCapture that a
// first JSONL event may still be considered part of the launch represented by
// the sentinel baseline. It keeps stale unresolved sentinels from claiming
// future sessions in the same cwd while leaving room for slow Claude startup.
const claudeJSONLLaunchGrace = 2 * time.Minute

// IsClaudeJSONLPath reports whether the capture's logfile_path refers to a
// Claude Code JSONL transcript — either an unresolved sentinel
// ("claude-jsonl:<unix_nano>:<cwd>" or legacy "claude-jsonl:<cwd>") or an
// already-resolved file under ~/.claude/projects/.
func IsClaudeJSONLPath(path string) bool {
	return strings.HasPrefix(path, claudeJSONLScheme) || strings.Contains(path, claudeProjectsSegment)
}

// ClaudeJSONLSentinel returns the placeholder logfile_path stored at register
// time before discovery resolves the actual <uuid>.jsonl file. The sentinel
// embeds a baseline timestamp sampled BEFORE tmux new-window so discovery has
// a wall-clock floor that is guaranteed to precede the JSONL file's mtime
// even when Claude Code writes the file before RegisterCapture runs.
func ClaudeJSONLSentinel(cwd string, baseline time.Time) string {
	return fmt.Sprintf("%s%d:%s", claudeJSONLScheme, baseline.UnixNano(), cwd)
}

// ParseClaudeJSONLSentinel extracts the cwd and baseline timestamp from a
// sentinel value. Returns ok=false for already-resolved paths. Legacy
// sentinels without an embedded baseline ("claude-jsonl:<cwd>") parse with a
// zero baseline so callers can fall back to capture.StartedAt.
func ParseClaudeJSONLSentinel(path string) (cwd string, baseline time.Time, ok bool) {
	if !strings.HasPrefix(path, claudeJSONLScheme) {
		return "", time.Time{}, false
	}
	rest := strings.TrimPrefix(path, claudeJSONLScheme)
	if colon := strings.IndexByte(rest, ':'); colon > 0 {
		if nano, err := strconv.ParseInt(rest[:colon], 10, 64); err == nil {
			return rest[colon+1:], time.Unix(0, nano), true
		}
	}
	// Legacy sentinel format: "claude-jsonl:<cwd>" with no baseline.
	return rest, time.Time{}, true
}

// ClaudeProjectDir returns the absolute path to the directory under
// ~/.claude/projects/ that Claude Code will use for the given cwd. The
// sanitisation rule replaces every non-alphanumeric character with '-' (no
// run-collapsing), matching Claude Code's actual encoding.
//
// On macOS /var and /tmp are symlinks to /private/var and /private/tmp.
// Claude Code canonicalises the cwd via filepath.EvalSymlinks before computing
// the project dir slug, so we must do the same or the paths disagree.
// If EvalSymlinks fails (path does not yet exist) the raw cwd is used so
// behaviour is unchanged for not-yet-created directories.
func ClaudeProjectDir(homeDir, cwd string) string {
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}
	return filepath.Join(homeDir, ".claude", "projects", sanitizeCwdForClaude(cwd))
}

// ClaudeJSONLKnownPath returns the exact transcript path for a Claude Code
// session whose UUID orcha generated itself and passed via `claude
// --session-id <uuid>`: <ClaudeProjectDir>/<sessionID>.jsonl. Callers that
// know the session's UUID up front should register capture directly against
// this path instead of a sentinel — it needs no discovery (no first-event
// timestamp, mtime, or grace-window heuristics) because Claude Code names the
// file after the UUID it was given.
func ClaudeJSONLKnownPath(homeDir, cwd, sessionID string) string {
	return filepath.Join(ClaudeProjectDir(homeDir, cwd), sessionID+".jsonl")
}

func sanitizeCwdForClaude(cwd string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, cwd)
}

// claudeAdapter implements RuntimeAdapter for Claude Code JSONL transcripts.
type claudeAdapter struct {
	store *Store
}

func (claudeAdapter) IsSentinel(path string) bool {
	_, _, ok := ParseClaudeJSONLSentinel(path)
	return ok
}

func (a claudeAdapter) Discover(ctx context.Context, capture Capture) (string, error) {
	cwd, baseline, _ := ParseClaudeJSONLSentinel(capture.LogfilePath)
	// Legacy sentinels without an embedded baseline fall back to the
	// capture's started_at column. New sentinels carry a baseline sampled
	// pre-new-window which is guaranteed to precede the JSONL file's mtime
	// even when Claude Code writes its first event before RegisterCapture
	// returns — closing the race that capture.StartedAt + 1s tolerance left
	// open on slow hosts.
	if baseline.IsZero() {
		baseline = capture.StartedAt
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("conversation/jsonl: home dir: %w", err)
	}
	// Claude Code records cwd in the JSONL already symlink-resolved (e.g.
	// macOS /var/folders/... -> /private/var/folders/...). Resolve here too
	// so the cwd used for the project-dir lookup and the per-candidate
	// equality check in claudeJSONLProbe agree with what's on disk.
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}
	projectDir := ClaudeProjectDir(home, cwd)
	latestFirstEvent := capture.StartedAt.Add(claudeJSONLLaunchGrace)
	resolved, ok, err := discoverClaudeJSONLFile(ctx, projectDir, cwd, baseline, latestFirstEvent, a.store, capture.CardID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return resolved, nil
}

func (a claudeAdapter) Claim(ctx context.Context, capture Capture, resolvedPath string) (bool, error) {
	if err := a.store.UpdateCaptureLogPath(ctx, capture.WindowID, resolvedPath); err != nil {
		return false, err
	}
	return true, nil
}

func (claudeAdapter) ParseEvents(data []byte) []MessageEvent {
	return parseClaudeEvents(data)
}

// DrainClaudeJSONL is the JSONL-aware entry point for Claude Code captures.
// It delegates to JSONLTailer with a claudeAdapter so the byte-offset tail
// loop and NDJSON splitting are shared with the Codex ingester.
func DrainClaudeJSONL(ctx context.Context, store *Store, capture Capture) error {
	if store == nil {
		return nil
	}
	return NewJSONLTailer(store, claudeAdapter{store: store}).DrainOne(ctx, capture)
}

// discoverClaudeJSONLFile walks projectDir for *.jsonl files and returns the
// path of the one that best matches this orcha session: an mtime ≥ baseline,
// a first-event timestamp in [baseline, latestFirstEvent] when latestFirstEvent
// is non-zero, AND a `cwd` field (in the first events) equal to cwd. Among
// candidates that pass those filters, the one whose first-event timestamp is
// the smallest value ≥ baseline wins (tie-break: lexicographic path order). This prevents the
// off-by-one mis-assignment that occurred when multiple director sessions ran
// concurrently in the same cwd — mtime advances on every Claude turn, so the
// newest-mtime heuristic assigned each director to a sibling's JSONL.
//
// Candidates whose first 16 events carry no timestamp are skipped: a missing
// timestamp is indistinguishable from a JSONL that predates this launch, so
// it cannot be safely assigned.
//
// baseline must be sampled BEFORE tmux new-window so it is guaranteed to
// precede the JSONL file's mtime; using capture.StartedAt would race with
// Claude Code's first write on slow hosts.
//
// When store is non-nil, each candidate is checked via FindCaptureByLogPath.
// A candidate already claimed by a different cardID is skipped. Candidates
// with no existing row (sql.ErrNoRows) are still eligible.
func discoverClaudeJSONLFile(ctx context.Context, projectDir, cwd string, baseline, latestFirstEvent time.Time, store *Store, cardID string) (string, bool, error) {
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("conversation/jsonl: read project dir: %w", err)
	}

	type candidate struct {
		path    string
		mtime   time.Time
		firstTs time.Time // zero if no timestamp found in first 16 events
	}
	var candidates []candidate
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		// Coarse-resolution filesystems (HFS+ rounds mtime to 1s) can record
		// a file written immediately after baseline as having the same or
		// slightly earlier mtime. Shift baseline back by one second so we
		// don't reject the legitimate match.
		if !info.ModTime().Add(time.Second).After(baseline) {
			continue
		}
		full := filepath.Join(projectDir, entry.Name())
		cwdMatch, firstTs := claudeJSONLProbe(full, cwd)
		if !cwdMatch {
			continue
		}
		if store != nil {
			existing, err := store.FindCaptureByLogPath(ctx, full)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				continue // DB error — skip candidate to be safe
			}
			if err == nil && existing.CardID != cardID {
				continue // file is claimed by a different capture
			}
		}
		candidates = append(candidates, candidate{path: full, mtime: info.ModTime(), firstTs: firstTs})
	}
	if len(candidates) == 0 {
		return "", false, nil
	}

	// Select by first-event timestamp: smallest value ≥ baseline wins.
	// Candidates with no timestamp in the first 16 events are skipped.
	// Tie-break by path for determinism.
	var preferred []candidate
	for _, c := range candidates {
		if !c.firstTs.IsZero() && !c.firstTs.Before(baseline) && (latestFirstEvent.IsZero() || !c.firstTs.After(latestFirstEvent)) {
			preferred = append(preferred, c)
		}
		// firstTs.IsZero(), firstTs < baseline, or firstTs > latestFirstEvent: skip.
	}
	if len(preferred) == 0 {
		return "", false, nil
	}
	sort.Slice(preferred, func(i, j int) bool {
		if preferred[i].firstTs.Equal(preferred[j].firstTs) {
			return preferred[i].path < preferred[j].path
		}
		return preferred[i].firstTs.Before(preferred[j].firstTs)
	})
	return preferred[0].path, true, nil
}

// claudeJSONLProbe scans the first 16 events of a Claude JSONL file and
// returns whether the file's cwd matches the supplied cwd, and the earliest
// timestamp found within those events (zero if none). Reading cwd and the
// first timestamp in one pass avoids opening the file twice.
func claudeJSONLProbe(path, cwd string) (cwdMatch bool, firstTs time.Time) {
	f, err := os.Open(path)
	if err != nil {
		return false, time.Time{}
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	cwdFound := false
	for scanned := 0; scanned < 16 && scanner.Scan(); scanned++ {
		var probe struct {
			Cwd       string `json:"cwd"`
			Timestamp string `json:"timestamp"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &probe); err != nil {
			continue
		}
		if !cwdFound && probe.Cwd != "" {
			if probe.Cwd != cwd {
				return false, time.Time{}
			}
			cwdFound = true
		}
		if firstTs.IsZero() && probe.Timestamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, probe.Timestamp); err == nil {
				firstTs = ts.UTC()
			}
		}
	}
	return cwdFound, firstTs
}

// RenderClaudeJSONL converts a contiguous block of complete JSONL events into
// the deterministic plain-text shape used by the conversation UI:
//
//	USER: <text>\n\n
//	ASSISTANT: <text>\n\n
//	TOOL[<name>] <one-line args>\n
//	RESULT: <text, truncated>\n\n
//	THINKING: <text>\n\n
//	ERROR[claude rate_limit] <status>: <text>\n\n
//
// Unknown / housekeeping events (system, attachment, file-history-snapshot,
// last-prompt, permission-mode, queue-operation, ai-title, summary, …) are
// silently dropped. The output never contains TUI chrome by construction.
func RenderClaudeJSONL(data []byte) string {
	var b strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		renderJSONLEvent(&b, line)
	}
	return b.String()
}

type jsonlEvent struct {
	Type      string          `json:"type"`
	Message   json.RawMessage `json:"message"`
	Timestamp string          `json:"timestamp"`
}

type jsonlMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type jsonlContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"` // tool_use.id — the call identifier
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"` // tool_result: links back to tool_use.id
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func renderJSONLEvent(b *strings.Builder, line []byte) {
	if limit, ok := claudeUsageLimitError(line); ok {
		b.WriteString(limit.rendered())
		return
	}
	var evt jsonlEvent
	if err := json.Unmarshal(line, &evt); err != nil {
		return
	}
	switch evt.Type {
	case "user", "assistant":
		// handled below
	default:
		// system / attachment / file-history-snapshot / last-prompt /
		// permission-mode / queue-operation / ai-title / summary etc.
		return
	}
	if len(evt.Message) == 0 {
		return
	}
	var msg jsonlMessage
	if err := json.Unmarshal(evt.Message, &msg); err != nil {
		return
	}
	if len(msg.Content) == 0 {
		return
	}

	// Content can be a plain string or an array of typed blocks.
	if msg.Content[0] == '"' {
		var text string
		if err := json.Unmarshal(msg.Content, &text); err != nil {
			return
		}
		writeTextMessage(b, evt.Type, text)
		return
	}
	if msg.Content[0] != '[' {
		return
	}
	var blocks []jsonlContentBlock
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		return
	}

	var textBuf strings.Builder
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if textBuf.Len() > 0 {
				textBuf.WriteString("\n")
			}
			textBuf.WriteString(block.Text)
		case "thinking":
			thinking := strings.TrimSpace(block.Thinking)
			if thinking == "" {
				continue
			}
			b.WriteString("THINKING: ")
			b.WriteString(thinking)
			b.WriteString("\n\n")
		case "tool_use":
			summary := summarizeToolInput(block.Input)
			b.WriteString("TOOL[")
			b.WriteString(block.Name)
			b.WriteString("] ")
			b.WriteString(summary)
			b.WriteString("\n")
		case "tool_result":
			text := stringifyToolResultContent(block.Content)
			if len(text) > maxToolResultBytes {
				text = text[:maxToolResultBytes] + "\n…[truncated]"
			}
			b.WriteString("RESULT: ")
			b.WriteString(text)
			b.WriteString("\n\n")
		}
	}
	if textBuf.Len() > 0 {
		writeTextMessage(b, evt.Type, textBuf.String())
	}
}

func writeTextMessage(b *strings.Builder, kind, text string) {
	switch kind {
	case "user":
		b.WriteString("USER: ")
	case "assistant":
		b.WriteString("ASSISTANT: ")
	default:
		return
	}
	b.WriteString(text)
	b.WriteString("\n\n")
}

// summarizeToolInput renders a tool_use input as a single line. For common
// shapes it picks a salient field; otherwise it falls back to compact JSON.
// The result is squeezed to one line and capped to 200 chars so a giant
// command stays readable in the conversation pane.
func summarizeToolInput(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(input, &generic); err != nil {
		return oneLine(string(input))
	}
	for _, key := range []string{"command", "file_path", "path", "pattern", "query", "url", "description"} {
		raw, ok := generic[key]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil && s != "" {
			return oneLine(s)
		}
	}
	compact := bytes.Buffer{}
	if err := json.Compact(&compact, input); err != nil {
		return oneLine(string(input))
	}
	return oneLine(compact.String())
}

func stringifyToolResultContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	case '[':
		var blocks []jsonlContentBlock
		if err := json.Unmarshal(raw, &blocks); err == nil {
			var b strings.Builder
			for i, block := range blocks {
				if block.Type != "text" {
					continue
				}
				if i > 0 && b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(block.Text)
			}
			return b.String()
		}
	}
	return string(raw)
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	s = strings.TrimSpace(s)
	const maxLen = 200
	if len(s) > maxLen {
		s = s[:maxLen] + "…"
	}
	return s
}

// parseClaudeEvents converts a block of complete JSONL lines into structured
// MessageEvents. One event is produced per line that generates rendered output;
// housekeeping lines (system, attachment, ai-title, etc.) are omitted.
func parseClaudeEvents(data []byte) []MessageEvent {
	var out []MessageEvent
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if ev, ok := claudeLineToEvent(line); ok {
			out = append(out, ev)
		}
	}
	return out
}

// claudeEventTimestamp is the minimal struct for extracting the timestamp
// field that Claude Code embeds in some JSONL events.
type claudeEventTimestamp struct {
	Timestamp string `json:"timestamp"`
}

func claudeLineToEvent(line []byte) (MessageEvent, bool) {
	// Render first; if empty this is a housekeeping event we skip.
	var sb strings.Builder
	renderJSONLEvent(&sb, line)
	rendered := sb.String()
	if rendered == "" {
		return MessageEvent{}, false
	}

	var tsProbe claudeEventTimestamp
	ts := time.Now().UTC()
	if err := json.Unmarshal(line, &tsProbe); err == nil && tsProbe.Timestamp != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, tsProbe.Timestamp); err == nil {
			ts = parsed.UTC()
		}
	}

	if limit, ok := claudeUsageLimitError(line); ok {
		return MessageEvent{
			Role:         RoleRuntimeError,
			PayloadJSON:  limit.json(),
			RenderedText: rendered,
			Ts:           ts,
		}, true
	}

	var evt jsonlEvent
	if err := json.Unmarshal(line, &evt); err != nil {
		return MessageEvent{}, false
	}

	role := evt.Type // "user" or "assistant" as default
	toolName := ""
	toolCallID := ""

	if len(evt.Message) > 0 {
		var msg jsonlMessage
		if err := json.Unmarshal(evt.Message, &msg); err == nil && len(msg.Content) > 1 && msg.Content[0] == '[' {
			var blocks []jsonlContentBlock
			if err := json.Unmarshal(msg.Content, &blocks); err == nil {
				role, toolName, toolCallID = claudeRoleFromBlocks(evt.Type, blocks)
			}
		}
	}

	return MessageEvent{
		Role:         role,
		ToolName:     toolName,
		ToolCallID:   toolCallID,
		PayloadJSON:  string(line),
		RenderedText: rendered,
		Ts:           ts,
	}, true
}

// claudeRoleFromBlocks derives the role, tool_name, and tool_call_id from
// content blocks within a Claude JSONL message.
// Priority: tool_use > tool_result > reasoning (thinking-only) > basic user/assistant.
func claudeRoleFromBlocks(evtType string, blocks []jsonlContentBlock) (role, toolName, toolCallID string) {
	role = evtType
	hasText := false
	for _, b := range blocks {
		switch b.Type {
		case "tool_use":
			// b.ID is the call identifier; b.Name is the tool name.
			return "tool_call", b.Name, b.ID
		case "tool_result":
			// b.ToolUseID links this result back to the originating tool_use.
			return "tool_result", "", b.ToolUseID
		case "thinking":
			if !hasText {
				role = "reasoning"
			}
		case "text":
			hasText = true
			if role == "reasoning" {
				role = evtType // reset: mixed thinking+text → basic role
			}
		}
	}
	return role, "", ""
}
