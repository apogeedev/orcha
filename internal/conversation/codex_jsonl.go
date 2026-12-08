package conversation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// codexRolloutSentinelPrefix marks a placeholder logfile_path for a freshly
// spawned Codex agent. It is replaced with the resolved
// ~/.codex/sessions/.../rollout-*.jsonl path on the first ingest tick whose
// session_meta.cwd matches.
const codexRolloutSentinelPrefix = "codex-rollout:"

// codexMaxResultBytes caps the size of a function_call_output rendered into
// raw_history. Real outputs can be quite large; truncating keeps a single
// tool result from dwarfing the rest of the transcript.
const codexMaxResultBytes = 8 * 1024

// codexSessionsRootOverride lets tests redirect ~/.codex/sessions/. Empty in
// production.
var codexSessionsRootOverride string

// CodexJSONLSentinel returns the placeholder logfile_path for a Codex agent
// whose rollout file does not yet exist (or has not yet been discovered). The
// sentinel embeds the worktree cwd and a baseline timestamp so the ingester
// can match exactly one rollout file even when several Codex sessions are
// running concurrently on the box.
func CodexJSONLSentinel(cwd string, baseline time.Time) string {
	return fmt.Sprintf("%s%d:%s", codexRolloutSentinelPrefix, baseline.UnixNano(), cwd)
}

// IsCodexJSONLSentinel reports whether s is a Codex sentinel.
func IsCodexJSONLSentinel(s string) bool {
	return strings.HasPrefix(s, codexRolloutSentinelPrefix)
}

// IsCodexJSONLPath reports whether s looks like a resolved Codex rollout
// JSONL file path. Used by the ingester and the reaper to dispatch on the
// runtime branch without re-reading the bd card.
func IsCodexJSONLPath(s string) bool {
	base := filepath.Base(s)
	return strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, ".jsonl")
}

// ParseCodexJSONLSentinel decodes a Codex sentinel produced by
// CodexJSONLSentinel back into its (cwd, baseline) pair. It is exported so
// integration tests in sibling packages (e.g. tmux) can assert that the
// sentinel's baseline was sampled before the new-window invocation — see
// orcha-ewc6 review notes for why that ordering matters.
func ParseCodexJSONLSentinel(s string) (cwd string, baseline time.Time, ok bool) {
	return parseCodexJSONLSentinel(s)
}

func parseCodexJSONLSentinel(s string) (cwd string, baseline time.Time, ok bool) {
	if !IsCodexJSONLSentinel(s) {
		return "", time.Time{}, false
	}
	rest := strings.TrimPrefix(s, codexRolloutSentinelPrefix)
	colon := strings.IndexByte(rest, ':')
	if colon <= 0 {
		return "", time.Time{}, false
	}
	nano, err := strconv.ParseInt(rest[:colon], 10, 64)
	if err != nil {
		return "", time.Time{}, false
	}
	return rest[colon+1:], time.Unix(0, nano), true
}

// codexAdapter implements RuntimeAdapter for Codex rollout JSONL transcripts.
type codexAdapter struct{}

func (codexAdapter) IsSentinel(path string) bool {
	return IsCodexJSONLSentinel(path)
}

func (codexAdapter) Discover(_ context.Context, capture Capture) (string, error) {
	cwd, baseline, ok := parseCodexJSONLSentinel(capture.LogfilePath)
	if !ok {
		return "", fmt.Errorf("conversation: malformed codex sentinel %q", capture.LogfilePath)
	}
	root := codexSessionsRoot()
	if root == "" {
		return "", nil
	}
	return discoverCodexRolloutFile(time.Now().UTC(), root, cwd, baseline)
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
	return NewJSONLTailer(store, codexAdapter{}).DrainOne(ctx, capture)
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

// discoverCodexRolloutFile scans today and yesterday in UTC for rollout-*.jsonl
// files with mtime >= baseline whose first JSONL line is a session_meta event
// whose payload.cwd refers to cwd. Returns "" with nil error when no match
// exists yet (race with Codex starting up); the ingester retries on the next tick.
func discoverCodexRolloutFile(now time.Time, sessionsRoot, cwd string, baseline time.Time) (string, error) {
	now = now.UTC()
	days := []time.Time{now, now.Add(-24 * time.Hour)}
	type cand struct {
		path    string
		modTime time.Time
	}
	var matched []cand
	for _, day := range days {
		dir := filepath.Join(sessionsRoot, day.Format("2006"), day.Format("01"), day.Format("02"))
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return "", err
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(baseline) {
				continue
			}
			full := filepath.Join(dir, name)
			if !codexLineOneCwdMatches(full, cwd) {
				continue
			}
			matched = append(matched, cand{path: full, modTime: info.ModTime()})
		}
	}
	if len(matched) == 0 {
		return "", nil
	}
	// First match wins, ordered by mtime ascending so the oldest qualifying
	// rollout is picked. This matters when an agent is resumed: the original
	// rollout is older and is the one tmux is still attached to.
	sort.Slice(matched, func(i, j int) bool { return matched[i].modTime.Before(matched[j].modTime) })
	return matched[0].path, nil
}

func codexLineOneCwdMatches(path, cwd string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)
	line, err := br.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return false
	}
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			Cwd string `json:"cwd"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line), &meta); err != nil {
		return false
	}
	recordedCwd := meta.Payload.Cwd
	if meta.Type != "session_meta" || recordedCwd == "" {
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
