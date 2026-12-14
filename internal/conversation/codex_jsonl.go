package conversation

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Placeholder logfile_path formats for a freshly spawned Codex agent. The
// placeholder is replaced with the resolved ~/.codex/sessions/.../rollout-*.jsonl
// path once discovery finds the agent's rollout. v2 carries a session marker
// ID; v1 has none and stays in use for workers and reviewers.
const (
	codexRolloutSentinelPrefix   = "codex-rollout:"
	codexRolloutSentinelV2Prefix = "codex-rollout-v2:"
)

// codexMaxResultBytes caps the size of a function_call_output rendered into
// raw_history. Real outputs can be quite large; truncating keeps a single
// tool result from dwarfing the rest of the transcript.
const codexMaxResultBytes = 8 * 1024

// codexSessionsRootOverride lets tests redirect ~/.codex/sessions/. Empty in
// production.
var codexSessionsRootOverride string

// CodexSessionMarker returns the line orcha appends to a Codex kickoff so the
// rollout recording that kickoff can be bound to the session that sent it.
func CodexSessionMarker(markerID string) string {
	return "<!-- orcha:" + markerID + " -->"
}

// codexMarkerSuffix matches text ending with any session's CodexSessionMarker.
var codexMarkerSuffix = regexp.MustCompile(`<!-- orcha:\S+ -->$`)

// codexCaptureMeta is the spawn-time metadata a Codex sentinel carries.
type codexCaptureMeta struct {
	// MarkerID identifies the session in its kickoff (see CodexSessionMarker).
	// Empty for captures without a marker.
	MarkerID string `json:"markerID,omitempty"`
	Cwd      string `json:"cwd"`
	// BaselineNs is the pre-spawn time in Unix nanoseconds; rollouts last
	// modified before it are never candidates.
	BaselineNs int64 `json:"baselineNs"`
}

// CodexJSONLSentinel returns the placeholder logfile_path for a Codex agent
// whose kickoff carries no session marker. Its rollout is matched by the
// worktree cwd and a baseline timestamp.
func CodexJSONLSentinel(cwd string, baseline time.Time) string {
	return fmt.Sprintf("%s%d:%s", codexRolloutSentinelPrefix, baseline.UnixNano(), cwd)
}

// CodexJSONLMarkedSentinel returns the placeholder logfile_path for a Codex
// session whose kickoff ends with CodexSessionMarker(markerID). Only a rollout
// containing that kickoff resolves it.
func CodexJSONLMarkedSentinel(markerID, cwd string, baseline time.Time) string {
	b, _ := json.Marshal(codexCaptureMeta{MarkerID: markerID, Cwd: cwd, BaselineNs: baseline.UnixNano()})
	return codexRolloutSentinelV2Prefix + string(b)
}

// IsCodexJSONLSentinel reports whether s is a Codex sentinel in either format.
func IsCodexJSONLSentinel(s string) bool {
	return strings.HasPrefix(s, codexRolloutSentinelPrefix) ||
		strings.HasPrefix(s, codexRolloutSentinelV2Prefix)
}

// IsCodexJSONLPath reports whether s looks like a resolved Codex rollout
// JSONL file path. Used by the ingester and the reaper to dispatch on the
// runtime branch without re-reading the bd card.
func IsCodexJSONLPath(s string) bool {
	base := filepath.Base(s)
	return strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, ".jsonl")
}

// ParseCodexJSONLSentinel decodes a Codex sentinel of either format back into
// its (cwd, baseline) pair. It is exported so integration tests in sibling
// packages (e.g. tmux) can assert that the sentinel's baseline was sampled
// before the new-window invocation — see orcha-ewc6 review notes for why that
// ordering matters.
func ParseCodexJSONLSentinel(s string) (cwd string, baseline time.Time, ok bool) {
	meta, ok := parseCodexCaptureMeta(s)
	if !ok {
		return "", time.Time{}, false
	}
	return meta.Cwd, time.Unix(0, meta.BaselineNs), true
}

func parseCodexCaptureMeta(s string) (codexCaptureMeta, bool) {
	if rest, ok := strings.CutPrefix(s, codexRolloutSentinelV2Prefix); ok {
		var meta codexCaptureMeta
		// A v2 sentinel without a marker must not degrade to cwd matching.
		if err := json.Unmarshal([]byte(rest), &meta); err != nil || meta.MarkerID == "" || meta.Cwd == "" {
			return codexCaptureMeta{}, false
		}
		return meta, true
	}
	rest, ok := strings.CutPrefix(s, codexRolloutSentinelPrefix)
	if !ok {
		return codexCaptureMeta{}, false
	}
	colon := strings.IndexByte(rest, ':')
	if colon <= 0 {
		return codexCaptureMeta{}, false
	}
	nano, err := strconv.ParseInt(rest[:colon], 10, 64)
	if err != nil {
		return codexCaptureMeta{}, false
	}
	return codexCaptureMeta{Cwd: rest[colon+1:], BaselineNs: nano}, true
}

// codexAdapter implements RuntimeAdapter for Codex rollout JSONL transcripts.
type codexAdapter struct {
	store *Store
}

func (codexAdapter) IsSentinel(path string) bool {
	return IsCodexJSONLSentinel(path)
}

// Discover finds the rollout for an unresolved capture. A marked capture only
// ever matches the rollout holding its marked kickoff. An unmarked one takes
// the oldest-modified rollout for its cwd that no other capture holds and that
// does not belong to a marked session.
func (a codexAdapter) Discover(ctx context.Context, capture Capture) (string, error) {
	meta, ok := parseCodexCaptureMeta(capture.LogfilePath)
	if !ok {
		return "", fmt.Errorf("conversation: malformed codex sentinel %q", capture.LogfilePath)
	}
	root := codexSessionsRoot()
	if root == "" {
		return "", nil
	}
	baseline := time.Unix(0, meta.BaselineNs)
	days := recentCodexDays(time.Now())
	if meta.MarkerID != "" {
		// Codex files a rollout under its launch date, in local time. The
		// capture may resolve much later, after daemon downtime.
		days = append(days, baseline.Add(-24*time.Hour), baseline, baseline.Add(24*time.Hour))
	}
	candidates, err := codexRolloutCandidates(days, root, meta.Cwd, baseline)
	if err != nil {
		return "", err
	}
	if meta.MarkerID != "" {
		return markedCodexRollout(candidates, CodexSessionMarker(meta.MarkerID)), nil
	}
	if len(candidates) == 0 {
		return "", nil
	}
	captures, err := a.store.ListCaptures(ctx)
	if err != nil {
		return "", err
	}
	return unmarkedCodexRollout(candidates, capture.WindowID, meta.Cwd, captures), nil
}

// unmarkedCodexRollout returns the oldest-modified candidate that the unmarked
// capture windowID may take, or "". Rollouts held by another capture or opened
// by a marked kickoff are skipped. Codex writes a rollout's header before its
// kickoff, so while a marked capture is pending in cwd, a rollout that could
// still turn out to be its own blocks the choice until its owner is known.
func unmarkedCodexRollout(candidates []codexRollout, windowID, cwd string, captures []Capture) string {
	held := make(map[string]bool, len(captures))
	var pendingBaselines []time.Time
	for _, c := range captures {
		if c.WindowID == windowID {
			continue
		}
		held[c.LogfilePath] = true
		if meta, ok := parseCodexCaptureMeta(c.LogfilePath); ok && meta.MarkerID != "" && codexCwdMatches(meta.Cwd, cwd) {
			pendingBaselines = append(pendingBaselines, time.Unix(0, meta.BaselineNs))
		}
	}
	slices.SortFunc(candidates, func(a, b codexRollout) int { return a.modTime.Compare(b.modTime) })
	for _, c := range candidates {
		if held[c.path] {
			continue
		}
		marked, answered := scanCodexKickoff(c.path, codexMarkerSuffix.MatchString)
		if marked {
			continue
		}
		if !answered && slices.ContainsFunc(pendingBaselines, func(b time.Time) bool { return !c.modTime.Before(b) }) {
			return ""
		}
		return c.path
	}
	return ""
}

func (a codexAdapter) Claim(ctx context.Context, capture Capture, resolvedPath string) (bool, error) {
	return a.store.ClaimCodexRollout(ctx, capture.WindowID, resolvedPath)
}

func (codexAdapter) ParseEvents(data []byte) []MessageEvent {
	return parseCodexEvents(data)
}

// DrainCodexJSONL is the JSONL-aware entry point for Codex rollout captures.
// It delegates to JSONLTailer with a codexAdapter so the byte-offset tail loop
// and NDJSON splitting are shared with the Claude ingester.
func DrainCodexJSONL(ctx context.Context, store *Store, capture Capture) error {
	if store == nil {
		return nil
	}
	return NewJSONLTailer(store, codexAdapter{store: store}).DrainOne(ctx, capture)
}

// codexSessionsRoot returns ~/.codex/sessions/ unless overridden for tests.
func codexSessionsRoot() string {
	if codexSessionsRootOverride != "" {
		return codexSessionsRootOverride
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codex", "sessions")
}

// codexRollout is a rollout file that passed the cwd and baseline filters.
type codexRollout struct {
	path    string
	modTime time.Time
	// created is the session start time recorded in session_meta. Zero when
	// the file does not carry a readable one.
	created time.Time
}

// discoverCodexRolloutFile returns the oldest-modified rollout for cwd with
// mtime >= baseline. Returns "" with nil error when no match exists yet (race
// with Codex starting up); callers retry.
func discoverCodexRolloutFile(now time.Time, sessionsRoot, cwd string, baseline time.Time) (string, error) {
	candidates, err := codexRolloutCandidates(recentCodexDays(now), sessionsRoot, cwd, baseline)
	if err != nil {
		return "", err
	}
	return oldestModifiedCodexRollout(candidates), nil
}

// oldestModifiedCodexRollout picks the candidate with the earliest mtime. This
// matters when an agent is resumed: the original rollout is older and is the
// one tmux is still attached to.
func oldestModifiedCodexRollout(candidates []codexRollout) string {
	if len(candidates) == 0 {
		return ""
	}
	return slices.MinFunc(candidates, func(a, b codexRollout) int { return a.modTime.Compare(b.modTime) }).path
}

// markedCodexRollout returns the earliest-created candidate whose kickoff ends
// with marker, or "". Creation time decides, not mtime: a forked sub-agent's
// rollout may copy its parent's history, marker included.
func markedCodexRollout(candidates []codexRollout, marker string) string {
	slices.SortFunc(candidates, func(a, b codexRollout) int {
		if a.created.IsZero() != b.created.IsZero() {
			if a.created.IsZero() {
				return 1
			}
			return -1
		}
		return cmp.Or(a.created.Compare(b.created), cmp.Compare(a.path, b.path))
	})
	isMarked := func(text string) bool { return strings.HasSuffix(text, marker) }
	for _, c := range candidates {
		if found, _ := scanCodexKickoff(c.path, isMarked); found {
			return c.path
		}
	}
	return ""
}

// recentCodexDays returns today and yesterday.
func recentCodexDays(now time.Time) []time.Time {
	return []time.Time{now, now.Add(-24 * time.Hour)}
}

// codexRolloutCandidates scans the day directories for days (in UTC, repeats
// allowed) for rollout-*.jsonl files with mtime >= baseline whose first JSONL
// line is a session_meta event whose payload.cwd refers to cwd.
func codexRolloutCandidates(days []time.Time, sessionsRoot, cwd string, baseline time.Time) ([]codexRollout, error) {
	var matched []codexRollout
	scanned := make(map[string]bool, len(days))
	for _, day := range days {
		dir := filepath.Join(sessionsRoot, filepath.FromSlash(day.UTC().Format("2006/01/02")))
		if scanned[dir] {
			continue
		}
		scanned[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() || !IsCodexJSONLPath(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil || info.ModTime().Before(baseline) {
				continue
			}
			full := filepath.Join(dir, e.Name())
			meta, ok := readCodexSessionMeta(full)
			if !ok || !codexCwdMatches(meta.Cwd, cwd) {
				continue
			}
			created, _ := time.Parse(time.RFC3339Nano, meta.Timestamp)
			matched = append(matched, codexRollout{path: full, modTime: info.ModTime(), created: created})
		}
	}
	return matched, nil
}

// readCodexSessionMeta decodes the session_meta event on a rollout's first line.
func readCodexSessionMeta(path string) (codexSessionMeta, bool) {
	f, err := os.Open(path)
	if err != nil {
		return codexSessionMeta{}, false
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(f, 64*1024).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return codexSessionMeta{}, false
	}
	var ev struct {
		Type    string           `json:"type"`
		Payload codexSessionMeta `json:"payload"`
	}
	if err := json.Unmarshal(line, &ev); err != nil || ev.Type != "session_meta" {
		return codexSessionMeta{}, false
	}
	return ev.Payload, true
}

func codexCwdMatches(recordedCwd, cwd string) bool {
	if recordedCwd == "" {
		return false
	}
	if recordedCwd == cwd {
		return true
	}
	if !filepath.IsAbs(cwd) || !filepath.IsAbs(recordedCwd) {
		return false
	}
	// Codex may record the physical cwd while tmux retains the launch path.
	realCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return false
	}
	realRecordedCwd, err := filepath.EvalSymlinks(recordedCwd)
	return err == nil && realRecordedCwd == realCwd
}

// scanCodexKickoff reports whether the trimmed text of a user message in the
// rollout at path satisfies isMarked, and otherwise whether the model has
// responded or the turn has ended, which means the kickoff is already recorded.
// isMarked must test the end of the text, because a prompt may quote another
// session's marker. The scan stops at the first assistant message, which the
// kickoff always precedes: unresolved captures rescan on every ingest tick and
// rollouts can reach tens of megabytes.
func scanCodexKickoff(path string, isMarked func(text string) bool) (marked, answered bool) {
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	// Not a bufio.Scanner: its line limit would abort the scan.
	br := bufio.NewReaderSize(f, 64*1024)
	for {
		line, readErr := br.ReadBytes('\n')
		var ev codexEvent
		var item codexResponseItem
		if json.Unmarshal(line, &ev) == nil && json.Unmarshal(ev.Payload, &item) == nil {
			switch {
			case ev.Type == "event_msg":
				answered = answered || item.Type == "task_complete"
			case ev.Type != "response_item":
			case item.Type == "reasoning" || strings.HasSuffix(item.Type, "_call"):
				answered = true
			case item.Type == "message" && item.Role == "assistant":
				return false, true
			case item.Type == "message" && item.Role == "user":
				if isMarked(strings.TrimSpace(joinCodexContent(item.Content))) {
					return true, answered
				}
			}
		}
		if readErr != nil {
			return false, answered
		}
	}
}

// RenderCodexJSONL turns one or more newline-delimited Codex rollout events
// into the flat SESSION/USER/ASSISTANT/TOOL/RESULT/THINKING shape stored in
// raw_history. Unknown event types are skipped silently for forward
// compatibility with future Codex CLI versions.
func RenderCodexJSONL(b []byte) string {
	var out strings.Builder
	sc := bufio.NewScanner(bytes.NewReader(b))
	// Allow long lines: developer messages and tool outputs can be tens of
	// kilobytes. The default 64KiB scanner buffer is too small.
	sc.Buffer(make([]byte, 1<<16), 1<<22)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		renderCodexEvent(line, &out)
	}
	return out.String()
}

type codexEvent struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type codexResponseItem struct {
	Type      string                  `json:"type"`
	Role      string                  `json:"role,omitempty"`
	Content   []codexResponseContent  `json:"content,omitempty"`
	Name      string                  `json:"name,omitempty"`
	Arguments string                  `json:"arguments,omitempty"`
	CallID    string                  `json:"call_id,omitempty"`
	Output    string                  `json:"output,omitempty"`
	Summary   []codexReasoningSummary `json:"summary,omitempty"`
}

type codexResponseContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexEventMessage struct {
	Type string        `json:"type"`
	Item codexPlanItem `json:"item"`
}

type codexPlanItem struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Text string `json:"text"`
}

type codexSessionMeta struct {
	CliVersion string `json:"cli_version"`
	Cwd        string `json:"cwd"`
	Timestamp  string `json:"timestamp"`
}

func renderCodexEvent(line []byte, out *strings.Builder) {
	var ev codexEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return
	}
	switch ev.Type {
	case "session_meta":
		var meta codexSessionMeta
		if err := json.Unmarshal(ev.Payload, &meta); err != nil {
			return
		}
		fmt.Fprintf(out, "SESSION: codex %s · cwd=%s\n\n", meta.CliVersion, meta.Cwd)
	case "response_item":
		var item codexResponseItem
		if err := json.Unmarshal(ev.Payload, &item); err != nil {
			return
		}
		renderCodexResponseItem(item, out)
	case "event_msg":
		if taskErr, ok := codexTaskError(ev.Payload); ok {
			out.WriteString(taskErr.rendered())
			return
		}
		var msg codexEventMessage
		if json.Unmarshal(ev.Payload, &msg) != nil || msg.Type != "item_completed" || msg.Item.Type != "Plan" {
			return
		}
		fmt.Fprintln(out, "TOOL[ExitPlanMode] plan proposed")
	default:
		// turn_context, world_state, and any future event types: skip.
	}
}

func renderCodexResponseItem(item codexResponseItem, out *strings.Builder) {
	switch item.Type {
	case "message":
		text := joinCodexContent(item.Content)
		if strings.TrimSpace(text) == "" {
			return
		}
		switch item.Role {
		case "user":
			out.WriteString("USER: ")
			out.WriteString(text)
			out.WriteString("\n\n")
		case "assistant":
			out.WriteString("ASSISTANT: ")
			out.WriteString(text)
			out.WriteString("\n\n")
		}
	case "function_call":
		summary := summarizeCodexFunctionArgs(item.Arguments)
		fmt.Fprintf(out, "TOOL[%s] %s\n", item.Name, summary)
	case "function_call_output":
		text := truncateCodexResult(item.Output, codexMaxResultBytes)
		out.WriteString("RESULT: ")
		out.WriteString(text)
		out.WriteString("\n\n")
	case "reasoning":
		text := joinCodexReasoning(item.Summary)
		if strings.TrimSpace(text) == "" {
			return
		}
		out.WriteString("THINKING: ")
		out.WriteString(text)
		out.WriteString("\n\n")
	}
}

func joinCodexContent(c []codexResponseContent) string {
	var parts []string
	for _, item := range c {
		switch item.Type {
		case "input_text", "output_text", "text":
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func joinCodexReasoning(s []codexReasoningSummary) string {
	var parts []string
	for _, item := range s {
		if item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// summarizeCodexFunctionArgs collapses the JSON-encoded arguments of a
// function_call into a one-line summary suitable for the TOOL[name] header.
// It tries to surface the "primary" field of common Codex tools (cmd / path)
// and falls back to a compact JSON rendering for unknown tools.
func summarizeCodexFunctionArgs(arguments string) string {
	arguments = strings.TrimSpace(arguments)
	if arguments == "" {
		return ""
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return firstLine(arguments, 200)
	}
	for _, key := range []string{"cmd", "command", "path", "file_path", "url"} {
		if v, ok := args[key].(string); ok && v != "" {
			return firstLine(v, 200)
		}
	}
	out, err := json.Marshal(args)
	if err != nil {
		return firstLine(arguments, 200)
	}
	return firstLine(string(out), 200)
}

func firstLine(s string, max int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

func truncateCodexResult(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n…[truncated]"
}

// parseCodexEvents converts a block of complete JSONL lines into structured
// MessageEvents. One event is produced per line that generates rendered output.
func parseCodexEvents(data []byte) []MessageEvent {
	var out []MessageEvent
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1<<16), 1<<22)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if ev, ok := codexLineToEvent(line); ok {
			out = append(out, ev)
		}
	}
	return out
}

// codexTopLevel is the minimal struct for extracting top-level fields from a
// Codex rollout event line.
type codexTopLevel struct {
	Type                  string          `json:"type"`
	Timestamp             string          `json:"timestamp"`
	Payload               json.RawMessage `json:"payload"`
	CollaborationModeKind string          `json:"collaboration_mode_kind"`
	CollaborationMode     struct {
		Mode string `json:"mode"`
	} `json:"collaboration_mode"`
}

func codexLineToEvent(line []byte) (MessageEvent, bool) {
	var top codexTopLevel
	if err := json.Unmarshal(line, &top); err != nil {
		return MessageEvent{}, false
	}

	// Collaboration-mode events are state signals for the plan detector. Keep
	// them as structured rows without adding TUI-internal noise to raw_history.
	if mode := codexCollaborationMode(top); mode != "" {
		return MessageEvent{
			Role:        "collaboration_mode",
			PayloadJSON: string(line),
			Ts:          codexEventTimestamp(top),
		}, true
	}

	// Render first; if empty this line is housekeeping and we skip it.
	var sb strings.Builder
	renderCodexEvent(line, &sb)
	rendered := sb.String()
	if rendered == "" {
		return MessageEvent{}, false
	}

	ts := codexEventTimestamp(top)

	role, toolName, toolCallID := codexRoleFromEvent(top)
	payloadJSON := string(line)
	if role == RoleRuntimeError {
		taskErr, _ := codexTaskError(top.Payload)
		payloadJSON = taskErr.json()
	}
	if role == "tool_call" && toolName == "ExitPlanMode" {
		var msg codexEventMessage
		if json.Unmarshal(top.Payload, &msg) != nil {
			return MessageEvent{}, false
		}
		payloadJSON = codexPlanToolCallPayload(toolCallID, msg.Item.Text)
	}

	if role == "tool_call" && toolName == codexQuestionTool {
		var item codexResponseItem
		if json.Unmarshal(top.Payload, &item) == nil {
			if converted, ok := codexQuestionCallPayload(toolCallID, item.Arguments); ok {
				toolName, payloadJSON = "AskUserQuestion", converted
			}
		}
	}

	return MessageEvent{
		Role:         role,
		ToolName:     toolName,
		ToolCallID:   toolCallID,
		PayloadJSON:  payloadJSON,
		RenderedText: rendered,
		Ts:           ts,
	}, true
}

func codexEventTimestamp(top codexTopLevel) time.Time {
	ts := time.Now().UTC()
	if top.Timestamp != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, top.Timestamp); err == nil {
			return parsed.UTC()
		}
	}
	return ts
}

func codexPlanToolCallPayload(id, plan string) string {
	payload := struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type  string `json:"type"`
				ID    string `json:"id"`
				Name  string `json:"name"`
				Input struct {
					Plan string `json:"plan"`
				} `json:"input"`
			} `json:"content"`
		} `json:"message"`
	}{Type: "assistant"}
	payload.Message.Content = make([]struct {
		Type  string `json:"type"`
		ID    string `json:"id"`
		Name  string `json:"name"`
		Input struct {
			Plan string `json:"plan"`
		} `json:"input"`
	}, 1)
	payload.Message.Content[0].Type = "tool_use"
	payload.Message.Content[0].ID = id
	payload.Message.Content[0].Name = "ExitPlanMode"
	payload.Message.Content[0].Input.Plan = plan
	b, _ := json.Marshal(payload)
	return string(b)
}

// codexCollaborationMode extracts both known Codex rollout representations:
// event_msg task_started.collaboration_mode_kind and
// world_state.collaboration_mode.mode.
func codexCollaborationMode(top codexTopLevel) string {
	if top.CollaborationModeKind != "" {
		return strings.ToLower(top.CollaborationModeKind)
	}
	if top.CollaborationMode.Mode != "" {
		return strings.ToLower(top.CollaborationMode.Mode)
	}
	var payload map[string]any
	if json.Unmarshal(top.Payload, &payload) != nil {
		return ""
	}
	if mode, _ := payload["collaboration_mode_kind"].(string); mode != "" {
		return strings.ToLower(mode)
	}
	if collaboration, ok := payload["collaboration_mode"].(map[string]any); ok {
		if mode, _ := collaboration["mode"].(string); mode != "" {
			return strings.ToLower(mode)
		}
	}
	return ""
}

// codexRoleFromEvent determines the role, tool_name, and tool_call_id for a
// Codex event. For function_call the call_id is the tool's own identifier;
// for function_call_output the call_id links the result back to its call.
func codexRoleFromEvent(top codexTopLevel) (role, toolName, toolCallID string) {
	switch top.Type {
	case "session_meta":
		return "session_meta", "", ""
	case "response_item":
		var item codexResponseItem
		if err := json.Unmarshal(top.Payload, &item); err != nil {
			return "assistant", "", ""
		}
		switch item.Type {
		case "message":
			switch item.Role {
			case "user":
				return "user", "", ""
			default:
				return "assistant", "", ""
			}
		case "function_call":
			return "tool_call", item.Name, item.CallID
		case "function_call_output":
			return "tool_result", "", item.CallID
		case "reasoning":
			return "reasoning", "", ""
		default:
			return "assistant", "", ""
		}
	case "event_msg":
		if _, ok := codexTaskError(top.Payload); ok {
			return RoleRuntimeError, "", ""
		}
		var msg codexEventMessage
		if json.Unmarshal(top.Payload, &msg) == nil && msg.Type == "item_completed" && msg.Item.Type == "Plan" && msg.Item.ID != "" {
			return "tool_call", "ExitPlanMode", "codex-plan-" + msg.Item.ID
		}
		return "assistant", "", ""
	default:
		return "assistant", "", ""
	}
}
