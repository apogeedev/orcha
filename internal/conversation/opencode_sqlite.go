package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	opencodeDBSentinelPrefix = "opencode-sqlite:"
	opencodeSessionPrefix    = "opencode-session:"
	opencodeMaxResultBytes   = 8 * 1024
)

// opencodeDBOverride lets tests substitute a different opencode SQLite DB path.
var opencodeDBOverride string

// IsOpencodeDBPath reports whether path is an opencode sentinel or a resolved
// session path, in either the legacy v1 or the versioned v2 format. Used by
// the ingester and reaper to dispatch on the runtime branch without
// re-reading the bd card.
func IsOpencodeDBPath(path string) bool {
	return IsOpencodeDBSentinel(path) ||
		strings.HasPrefix(path, opencodeSessionPrefix) ||
		strings.HasPrefix(path, opencodeSessionV2Prefix)
}

// OpencodeDBSentinel returns the placeholder logfile_path stored at register
// time before discovery resolves the actual opencode session ID. The sentinel
// embeds the worktree cwd and a baseline timestamp sampled BEFORE tmux
// new-window so the ingester can match the correct session even when multiple
// opencode sessions are running in different worktrees.
func OpencodeDBSentinel(cwd string, baseline time.Time) string {
	return fmt.Sprintf("%s%d:%s", opencodeDBSentinelPrefix, baseline.UnixNano(), cwd)
}

// ParseOpencodeDBSentinel decodes a sentinel produced by OpencodeDBSentinel.
// Returns ok=false for already-resolved paths.
func ParseOpencodeDBSentinel(s string) (cwd string, baseline time.Time, ok bool) {
	if !strings.HasPrefix(s, opencodeDBSentinelPrefix) {
		return "", time.Time{}, false
	}
	rest := strings.TrimPrefix(s, opencodeDBSentinelPrefix)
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

// opencodeDBPath is the daemon-local fallback DB location, used only for
// legacy captures whose metadata predates per-agent DB path resolution.
// v2 captures carry the resolved path in their sentinel/resolved metadata.
func opencodeDBPath() string {
	if opencodeDBOverride != "" {
		return opencodeDBOverride
	}
	if p := os.Getenv(OpencodeDBPathEnvVar); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return home + "/.local/share/opencode/opencode.db"
}

// opencodeOpenDB opens the opencode SQLite DB read-only. Returns nil when the
// DB file does not exist yet (normal while the agent is starting up).
func opencodeOpenDB(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil
	}
	dsn := "file:" + dbPath + "?mode=ro&_pragma=busy_timeout(3000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("conversation/opencode: open db: %w", err)
	}
	return db, nil
}

// DrainOpencodeDB is the SQLite-based entry point for opencode captures. It
// resolves a sentinel to the matching opencode session ID, then tails part rows
// ordered by rowid using ByteOffset as a monotonic cursor (rowid of the last
// consumed part row, or 0 before any parts are ingested).
func DrainOpencodeDB(ctx context.Context, store *Store, capture Capture) error {
	if store == nil {
		return nil
	}

	logPath := capture.LogfilePath
	cursor := capture.ByteOffset

	if IsOpencodeDBSentinel(logPath) {
		meta, ok := ParseOpencodeCaptureMeta(logPath)
		if !ok {
			return fmt.Errorf("conversation/opencode: malformed sentinel %q", logPath)
		}
		discoverDB := meta.DBPath
		if discoverDB == "" {
			discoverDB = opencodeDBPath()
		}
		if discoverDB == "" {
			return nil
		}
		sessionID, err := discoverOpencodeSessionFromMeta(ctx, discoverDB, meta)
		if err != nil {
			return err
		}
		if sessionID == "" {
			return nil // not yet available; retry next tick
		}
		// Legacy sentinels resolve to the legacy path form so a mid-upgrade
		// downgrade keeps reading them; v2 sentinels carry the DB path forward
		// into the resolved metadata.
		resolved := opencodeSessionPrefix + sessionID
		if meta.Version >= 2 {
			resolved = OpencodeResolvedSessionPathForCapture(sessionID, meta)
		}
		claimed, err := store.ClaimOpencodeSession(ctx, capture.WindowID, sessionID, resolved)
		if err != nil {
			return err
		}
		if !claimed {
			return fmt.Errorf("conversation/opencode: session %s is already claimed by another capture; leaving window %s unresolved", sessionID, capture.WindowID)
		}
		logPath = resolved
		cursor = 0
	}

	sessionID, dbPath, ok := ParseOpencodeResolvedSessionPath(logPath)
	if !ok {
		return fmt.Errorf("conversation/opencode: unrecognized capture path %q", logPath)
	}
	if dbPath == "" {
		dbPath = opencodeDBPath()
	}
	if dbPath == "" {
		return nil
	}

	// Open read-only; opencode may hold a write lock on the WAL.
	db, err := opencodeOpenDB(dbPath)
	if err != nil {
		return err
	}
	if db == nil {
		return nil // DB file does not exist yet
	}
	defer db.Close()

	// Emit a synthetic session_meta event on the very first ingest (cursor == 0).
	// cursor == -1 means session_meta was already emitted on a previous tick but
	// no part rows were committed (e.g. all parts were non-terminal tools). The
	// -1 sentinel is stored in byte_offset so the next tick can distinguish "never
	// ingested anything" from "session_meta written but parts still pending".
	// -1 also works naturally as the rowid floor: WHERE rowid > -1 selects all
	// existing rows (SQLite rowids start at 1).
	var prefixEvents []MessageEvent
	if cursor == 0 {
		if ev, ok := opencodeSessionMeta(ctx, db, sessionID); ok {
			prefixEvents = append(prefixEvents, ev)
		}
	}

	// Tail part rows using rowid as a monotonic cursor. Source identity
	// (part/message IDs) and the part's source timestamp are threaded into
	// the emitted events so replays dedup and ordering follows source time.
	rows, err := db.QueryContext(ctx, `
		SELECT p.rowid, p.id, p.message_id, p.time_created, p.data, m.data
		FROM part p
		JOIN message m ON m.id = p.message_id
		WHERE p.session_id = ? AND p.rowid > ?
		ORDER BY p.rowid
		LIMIT 500`,
		sessionID, cursor)
	if err != nil {
		return fmt.Errorf("conversation/opencode: query parts: %w", err)
	}
	defer rows.Close()

	var partEvents []MessageEvent
	var lastRowID int64 = cursor
	for rows.Next() {
		var rowID, createdMs int64
		var partID, messageID, partData, msgData string
		if err := rows.Scan(&rowID, &partID, &messageID, &createdMs, &partData, &msgData); err != nil {
			return fmt.Errorf("conversation/opencode: scan part: %w", err)
		}
		// Tool rows in a non-terminal state (running/pending) are mutable: opencode
		// will update the same row in-place when the tool finishes. Advancing the
		// cursor past them now would prevent tool_result from ever being emitted.
		// Stop here and re-read the row on the next tick when it reaches a terminal
		// state (completed/error), at which point both tool_call and tool_result are
		// emitted together.
		if opencodePartIsNonTerminalTool(partData) {
			break
		}
		src := opencodePartSource{
			PartID:    partID,
			MessageID: messageID,
			SessionID: sessionID,
			Ts:        time.UnixMilli(createdMs).UTC(),
		}
		evs := opencodePartToEvents(partData, msgData, src)
		partEvents = append(partEvents, evs...)
		lastRowID = rowID
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("conversation/opencode: iterate parts: %w", err)
	}

	// Message-level errors (e.g. API failures) live on the message row, not in
	// part rows — an errored message may have ZERO parts, which the part-rowid
	// cursor can never reach. Progress is tracked independently of that cursor
	// by source identity: each error message is ingested exactly once, keyed by
	// its opencode message ID.
	errorEvents, err := opencodeScanMessageErrors(ctx, db, store, capture.CardID, sessionID)
	if err != nil {
		return err
	}

	// Query the current todo state and emit a snapshot event if it changed.
	var todoEvents []MessageEvent
	todos, todoErr := opencodeQueryToDos(ctx, db, sessionID)
	if todoErr != nil {
		return todoErr
	}
	todoEv, todoPayload := buildOpencodeToDoEvent(todos)
	lastTodoPayload, _ := store.LastOpencodeToDoPayload(ctx, capture.CardID)
	// Do not create an initial empty todo row for sessions that never used
	// todos. Once a non-empty snapshot exists, though, an empty table is a
	// meaningful cleared state that must reach the viewer.
	if todoPayload != lastTodoPayload && (len(todos) > 0 || lastTodoPayload != "") {
		// Emit an empty snapshot too: without it the UI keeps displaying a
		// stale non-empty todo list after OpenCode clears the table.
		todoEvents = append(todoEvents, todoEv)
	}

	if lastRowID == cursor && len(prefixEvents) == 0 && len(todoEvents) == 0 && len(errorEvents) == 0 {
		return nil // nothing new
	}

	events := append(append(append(prefixEvents, partEvents...), errorEvents...), todoEvents...)

	// Order the batch by source time rather than by which query produced it:
	// message errors come from a separate scan than part rows, so a zero-part
	// error that happened mid-session would otherwise land after every part of
	// this batch. The sort is stable, so events sharing a timestamp — notably
	// the tool_call/tool_result pair emitted from one part — keep their
	// relative order.
	sort.SliceStable(events, func(i, j int) bool { return events[i].Ts.Before(events[j].Ts) })

	var sb strings.Builder
	for _, ev := range events {
		sb.WriteString(ev.RenderedText)
	}

	// When session_meta was emitted but no part rows were committed (all parts
	// were non-terminal tools), advance cursor to -1 so the next tick skips
	// re-emitting session_meta. -1 as a rowid floor is equivalent to 0 for the
	// query (rowid > -1 selects all rows since SQLite rowids start at 1), but
	// it lets us distinguish "before any ingest" from "session_meta emitted,
	// parts still pending".
	newOffset := lastRowID
	if cursor == 0 && lastRowID == 0 {
		newOffset = -1
	}
	return store.AppendMessages(ctx, capture.CardID, capture.WindowID, sb.String(), events, newOffset)
}

// opencode DB row types for JSON unmarshalling.

type opencodeMessageData struct {
	Role string `json:"role"`
}

type opencodePartData struct {
	Type   string          `json:"type"`
	Text   string          `json:"text"`
	Tool   string          `json:"tool"`
	CallID string          `json:"callID"`
	State  json.RawMessage `json:"state"`
	Reason string          `json:"reason"`
}

type opencodeToolState struct {
	Status string          `json:"status"`
	Input  json.RawMessage `json:"input"`
	Output string          `json:"output"`
	Title  string          `json:"title"`
}

// opencodeSessionMeta returns a synthetic session_meta MessageEvent for the
// first ingest tick, analogous to the Codex session_meta line. The event is
// stamped with the session's source creation time, not ingest time.
func opencodeSessionMeta(ctx context.Context, db *sql.DB, sessionID string) (MessageEvent, bool) {
	var directory, version, agent string
	var createdMs int64
	err := db.QueryRowContext(ctx,
		`SELECT directory, COALESCE(version,''), COALESCE(agent,''), time_created FROM session WHERE id = ?`, sessionID).
		Scan(&directory, &version, &agent, &createdMs)
	if err != nil {
		// Retry without agent — older opencode versions may not have that column.
		err = db.QueryRowContext(ctx,
			`SELECT directory, COALESCE(version,''), time_created FROM session WHERE id = ?`, sessionID).
			Scan(&directory, &version, &createdMs)
		if err != nil {
			return MessageEvent{}, false
		}
	}
	payload := map[string]string{
		"type":      "session_meta",
		"sessionID": sessionID,
		"directory": directory,
		"version":   version,
	}
	if agent != "" {
		payload["agent"] = agent
	}
	payloadBytes, _ := json.Marshal(payload)
	rendered := fmt.Sprintf("SESSION: opencode %s · cwd=%s\n\n", version, directory)
	ts := time.Now().UTC()
	if createdMs > 0 {
		ts = time.UnixMilli(createdMs).UTC()
	}
	return MessageEvent{
		Role:         "session_meta",
		PayloadJSON:  string(payloadBytes),
		RenderedText: rendered,
		Ts:           ts,
		SourceID:     "oc:session:" + sessionID,
	}, true
}

// opencodeToDoItem is one row from the opencode todo table.
// Priority is TEXT in the real opencode schema (values: 'high', 'medium', 'low').
type opencodeToDoItem struct {
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
	Position int    `json:"position"`
}

// opencodeQueryToDos returns all todo rows for the given session, ordered by
// position then creation time. Returns nil with no error when the todo table
// does not exist (older opencode versions). Any other query or scan error is
// returned so the caller can decide whether to propagate or log it.
func opencodeQueryToDos(ctx context.Context, db *sql.DB, sessionID string) ([]opencodeToDoItem, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT content, COALESCE(status,''), COALESCE(priority,''), COALESCE(position,0)
		FROM todo
		WHERE session_id = ?
		ORDER BY position, time_created`, sessionID)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, fmt.Errorf("conversation/opencode: query todos: %w", err)
	}
	defer rows.Close()
	var out []opencodeToDoItem
	for rows.Next() {
		var item opencodeToDoItem
		if err := rows.Scan(&item.Content, &item.Status, &item.Priority, &item.Position); err != nil {
			return nil, fmt.Errorf("conversation/opencode: scan todo: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// buildOpencodeToDoEvent serialises the current todo state into a MessageEvent
// with role="opencode_todo". The returned payloadJSON is used both for storage
// and to detect whether the state has changed since the last emission.
func buildOpencodeToDoEvent(todos []opencodeToDoItem) (MessageEvent, string) {
	type payload struct {
		Type  string             `json:"type"`
		Items []opencodeToDoItem `json:"items"`
	}
	p := payload{Type: "opencode_todo", Items: todos}
	payloadBytes, _ := json.Marshal(p)

	var sb strings.Builder
	pending, done := 0, 0
	for _, t := range todos {
		if t.Status == "completed" {
			done++
		} else {
			pending++
		}
	}
	fmt.Fprintf(&sb, "TODO: %d items (%d pending, %d done)\n\n", len(todos), pending, done)

	ev := MessageEvent{
		Role:         "opencode_todo",
		PayloadJSON:  string(payloadBytes),
		RenderedText: sb.String(),
		Ts:           time.Now().UTC(),
	}
	return ev, string(payloadBytes)
}

// opencodePartIsNonTerminalTool reports whether the part is a tool row whose
// state is not yet terminal (i.e. still "running" or "pending"). Such rows are
// mutable: opencode updates them in-place when the tool finishes. The drain
// loop must not advance the cursor past them so that the completed/error data
// is visible on the next tick.
func opencodePartIsNonTerminalTool(partData string) bool {
	var probe struct {
		Type  string `json:"type"`
		State struct {
			Status string `json:"status"`
		} `json:"state"`
	}
	if err := json.Unmarshal([]byte(partData), &probe); err != nil {
		return false
	}
	if probe.Type != "tool" {
		return false
	}
	switch probe.State.Status {
	case "completed", "error":
		return false
	default:
		return true
	}
}

// opencodePartSource identifies where a part row came from: the opencode
// part/message/session IDs plus the part's source creation timestamp.
type opencodePartSource struct {
	PartID    string
	MessageID string
	SessionID string
	Ts        time.Time
}

// sourceID returns the stable dedup identity for events emitted from this
// part. suffix distinguishes multiple events from one part (e.g. ":result").
func (s opencodePartSource) sourceID(suffix string) string {
	return "oc:part:" + s.PartID + suffix
}

// opencodeKnownSkippedPartTypes are part types that intentionally produce no
// events. Anything not listed here and not handled by opencodePartToEvents is
// unknown — likely schema drift in a newer opencode — and is logged so drift
// gets noticed instead of silently dropped.
var opencodeKnownSkippedPartTypes = map[string]bool{
	"step-start": true,
	"snapshot":   true,
}

// opencodePartToEvents converts one opencode part row (partData JSON + its
// parent message's data JSON) into zero or more MessageEvents. Parts that
// carry no user-visible content (step-start, snapshot) produce no events.
// Non-terminal tool rows are never passed here — they are filtered by
// the drain loop via opencodePartIsNonTerminalTool. Terminal tool rows emit a
// tool_call and a tool_result together.
//
// Emitted event roles (downstream consumers — viewer, rate-limit recovery —
// key off these shapes):
//   - user / assistant  text parts
//   - reasoning         reasoning parts
//   - tool_call + tool_result  terminal tool parts
//   - file_checkpoint   patch parts (file list + snapshot hash; opencode does
//     not record a diff, so none is fabricated)
//   - compaction        context-compaction markers
//   - turn_finish       step-finish parts (RenderedText empty; see RoleTurnFinish)
//
// (DrainOpencodeDB additionally emits session_meta, opencode_todo, and
// runtime_error events — the latter from message-level errors, see
// opencodeScanMessageErrors.)
func opencodePartToEvents(partData, msgData string, src opencodePartSource) []MessageEvent {
	var part opencodePartData
	if err := json.Unmarshal([]byte(partData), &part); err != nil {
		return nil
	}

	var msg opencodeMessageData
	_ = json.Unmarshal([]byte(msgData), &msg)
	role := msg.Role // "user" or "assistant"
	if role == "" {
		role = "assistant"
	}

	ts := src.Ts
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	switch part.Type {
	case "text":
		text := strings.TrimSpace(part.Text)
		if text == "" {
			return nil
		}
		var rendered string
		switch role {
		case "user":
			rendered = "USER: " + text + "\n\n"
		default:
			rendered = "ASSISTANT: " + text + "\n\n"
		}
		ev := MessageEvent{
			Role:         role,
			PayloadJSON:  partData,
			RenderedText: rendered,
			Ts:           ts,
			SourceID:     src.sourceID(""),
		}
		return []MessageEvent{ev}

	case "reasoning":
		text := strings.TrimSpace(part.Text)
		if text == "" {
			return nil
		}
		rendered := "THINKING: " + text + "\n\n"
		return []MessageEvent{{
			Role:         "reasoning",
			PayloadJSON:  partData,
			RenderedText: rendered,
			Ts:           ts,
			SourceID:     src.sourceID(""),
		}}

	case "tool":
		return opencodeToolPartToEvents(partData, part, ts, src)

	case "patch":
		return opencodePatchPartToEvents(partData, ts, src)

	case "compaction":
		return opencodeCompactionPartToEvents(partData, ts, src)

	case "step-finish":
		return opencodeStepFinishPartToEvents(part, ts, src)

	default:
		if !opencodeKnownSkippedPartTypes[part.Type] {
			// Unknown future part type: skip safely, but leave a diagnostic so
			// schema drift is noticeable in the daemon log.
			slog.Default().Warn("conversation.opencode.unknown_part_type",
				slog.String("part_type", part.Type),
				slog.String("part_id", src.PartID),
				slog.String("session_id", src.SessionID),
			)
		}
		return nil
	}
}

// opencodePatchPartToEvents converts a patch part into a file_checkpoint
// event carrying the changed-file list and opencode's snapshot hash. OpenCode
// records only paths and a hash for patches — no diff exists in the source, so
// none is fabricated here; richer change details come from the edit/write tool
// parts, which are retained separately.
func opencodePatchPartToEvents(partData string, ts time.Time, src opencodePartSource) []MessageEvent {
	var patch struct {
		Hash  string   `json:"hash"`
		Files []string `json:"files"`
	}
	_ = json.Unmarshal([]byte(partData), &patch)

	shortHash := patch.Hash
	if len(shortHash) > 12 {
		shortHash = shortHash[:12]
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "CHECKPOINT[%s]: %d file(s) changed\n", shortHash, len(patch.Files))
	for _, f := range patch.Files {
		sb.WriteString("  " + f + "\n")
	}
	sb.WriteString("\n")

	return []MessageEvent{{
		Role:         "file_checkpoint",
		PayloadJSON:  partData,
		RenderedText: sb.String(),
		Ts:           ts,
		SourceID:     src.sourceID(""),
	}}
}

// opencodeCompactionPartToEvents converts a compaction part into a small
// system context-compaction event.
func opencodeCompactionPartToEvents(partData string, ts time.Time, src opencodePartSource) []MessageEvent {
	var comp struct {
		Auto     bool `json:"auto"`
		Overflow bool `json:"overflow"`
	}
	_ = json.Unmarshal([]byte(partData), &comp)

	rendered := "SYSTEM: context compacted"
	if comp.Auto {
		rendered += " (auto)"
	}
	rendered += "\n\n"

	return []MessageEvent{{
		Role:         "compaction",
		PayloadJSON:  partData,
		RenderedText: rendered,
		Ts:           ts,
		SourceID:     src.sourceID(""),
	}}
}

// opencodeStepFinishPartToEvents converts a step-finish part into a
// turn_finish event: a durable, claimable record that this assistant turn
// ended, with no rendered text so the conversation viewer is unchanged.
func opencodeStepFinishPartToEvents(part opencodePartData, ts time.Time, src opencodePartSource) []MessageEvent {
	payload := map[string]string{
		"type":      "turn_finish",
		"reason":    part.Reason,
		"messageID": src.MessageID,
		"sessionID": src.SessionID,
	}
	payloadBytes, _ := json.Marshal(payload)
	return []MessageEvent{{
		Role:         RoleTurnFinish,
		PayloadJSON:  string(payloadBytes),
		RenderedText: "",
		Ts:           ts,
		SourceID:     src.sourceID(""),
	}}
}

func opencodeToolPartToEvents(partData string, part opencodePartData, now time.Time, src opencodePartSource) []MessageEvent {
	var state opencodeToolState
	if len(part.State) > 0 {
		_ = json.Unmarshal(part.State, &state)
	}

	toolName := part.Tool
	callID := part.CallID

	// Summarise the tool input for the rendered line.
	inputSummary := summarizeToolInput(state.Input)

	callRendered := fmt.Sprintf("TOOL[%s] %s\n", toolName, inputSummary)
	callEvent := MessageEvent{
		Role:         "tool_call",
		ToolName:     toolName,
		ToolCallID:   callID,
		PayloadJSON:  partData,
		RenderedText: callRendered,
		Ts:           now,
		SourceID:     src.sourceID(""),
	}

	// Non-terminal rows are filtered by the drain loop and never reach here.
	// Emit both call and result for terminal states (completed/error).
	output := state.Output
	if len(output) > opencodeMaxResultBytes {
		output = output[:opencodeMaxResultBytes] + "\n…[truncated]"
	}
	resultRendered := "RESULT: " + output + "\n\n"

	// Wrap the result payload as a distinct JSON object so it has its own
	// identity in the messages table.
	resultPayload := map[string]string{
		"type":   "tool_result",
		"callID": callID,
		"tool":   toolName,
		"output": state.Output,
		"status": state.Status,
	}
	resultBytes, _ := json.Marshal(resultPayload)

	resultEvent := MessageEvent{
		Role:         "tool_result",
		ToolName:     toolName,
		ToolCallID:   callID,
		PayloadJSON:  string(resultBytes),
		RenderedText: resultRendered,
		Ts:           now,
		SourceID:     src.sourceID(":result"),
	}
	return []MessageEvent{callEvent, resultEvent}
}

const (
	// opencodeMsgErrSourcePrefix keys runtime_error events by opencode message
	// ID, independent of the part-row cursor.
	opencodeMsgErrSourcePrefix = "oc:msgerr:"
	// opencodeMaxErrorRenderBytes caps how much of the error message text is
	// placed into rendered history.
	opencodeMaxErrorRenderBytes = 2048
)

// opencodeMessageError mirrors the error-bearing fields of an opencode
// assistant message row's data JSON.
type opencodeMessageError struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
	Time       struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Error *struct {
		Name string          `json:"name"`
		Data json.RawMessage `json:"data"`
	} `json:"error"`
}

// opencodeScanMessageErrors finds message rows carrying a structured error
// that has not been ingested yet and converts each into a runtime_error event.
// Error state is written onto the message row itself (often with ZERO part
// rows, e.g. an API failure before any output), so the part-rowid cursor can
// never observe it; progress is instead tracked by source identity — the set
// of already-ingested opencode message IDs — making each error observable
// exactly once even across replays and daemon restarts.
func opencodeScanMessageErrors(ctx context.Context, db *sql.DB, store *Store, cardID, sessionID string) ([]MessageEvent, error) {
	// Cheap prefilter in SQL; the Go-side unmarshal below is the authority on
	// whether an actual error field is present.
	rows, err := db.QueryContext(ctx, `
		SELECT id, time_created, data FROM message
		WHERE session_id = ? AND data LIKE '%"error"%'
		ORDER BY rowid`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("conversation/opencode: query message errors: %w", err)
	}
	defer rows.Close()

	type errRow struct {
		id        string
		createdMs int64
		data      string
	}
	var candidates []errRow
	for rows.Next() {
		var r errRow
		if err := rows.Scan(&r.id, &r.createdMs, &r.data); err != nil {
			return nil, fmt.Errorf("conversation/opencode: scan message error: %w", err)
		}
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("conversation/opencode: iterate message errors: %w", err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	ingested, err := store.IngestedSourceIDs(ctx, cardID, opencodeMsgErrSourcePrefix)
	if err != nil {
		return nil, err
	}

	var out []MessageEvent
	for _, r := range candidates {
		sourceID := opencodeMsgErrSourcePrefix + r.id
		if _, done := ingested[sourceID]; done {
			continue
		}
		var msg opencodeMessageError
		if err := json.Unmarshal([]byte(r.data), &msg); err != nil || msg.Error == nil {
			continue // prefilter false positive or malformed row
		}
		ev, ok := buildOpencodeRuntimeErrorEvent(r.id, sessionID, r.createdMs, msg)
		if !ok {
			continue
		}
		ev.SourceID = sourceID
		out = append(out, ev)
	}
	return out, nil
}

// opencodeErrorData mirrors the structured fields opencode places inside
// error.data. Pointers preserve absent-vs-zero for the rate-limit classifier.
type opencodeErrorData struct {
	Message     string          `json:"message"`
	StatusCode  *int            `json:"statusCode"`
	IsRetryable *bool           `json:"isRetryable"`
	Metadata    json.RawMessage `json:"metadata"`
}

// opencodeSecretPatterns match credential-shaped text that providers routinely
// echo back inside error.data.message — the message is provider-controlled
// free text and has been observed to embed the failing request's headers or a
// verbatim response body. Rendered history must not carry any of that, so each
// match is replaced before the message reaches raw_history/plain_history. The
// unredacted text stays in the debug payload only.
var opencodeSecretPatterns = []*regexp.Regexp{
	// Bare "Bearer <token>" anywhere in the text. Runs before the key/value
	// pattern so `authorization: Bearer <token>` loses the token, not just the
	// literal word "Bearer".
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`),
	// name: value / name=value / "name":"value" for credential-bearing keys.
	regexp.MustCompile(`(?i)("?\b(?:authorization|proxy-authorization|cookie|set-cookie|x-api-key|api[-_]?key|apikey|access[-_]?token|refresh[-_]?token|id[-_]?token|session[-_]?token|secret|password|passwd)\b"?)\s*[:=]\s*"?[^\s",;})]+"?`),
	// Common provider/vendor key shapes.
	regexp.MustCompile(`\b(?:sk|pk|rk)-[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`\b(?:xox[abporsu]-[A-Za-z0-9-]{8,}|gh[pousr]_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9_]{8,}|AKIA[0-9A-Z]{12,})`),
	// JWTs (three base64url segments) — often a whole credential on its own.
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`),
}

// opencodeSecretKeyPattern extracts the key half of a `name: value` match so
// the redacted rendering keeps the field name (useful for diagnosis) and drops
// only the value.
var opencodeSecretKeyPattern = regexp.MustCompile(`(?i)^"?([A-Za-z0-9._-]+)"?\s*[:=]`)

// opencodeBodyMarkers flag a message that is carrying an embedded HTTP
// response body rather than a human-readable summary.
var opencodeBodyMarkers = regexp.MustCompile(`(?i)\b(?:response ?body|responseBody|response ?headers|responseHeaders)\b\s*[:=]`)

// sanitizeOpencodeErrorMessage turns a provider-supplied error message into a
// string that is safe to place in rendered history. Provider messages are
// untrusted free text: they may embed response bodies, request/response
// headers, or credentials. The sanitizer collapses the text to a single line
// (bodies and header dumps are multi-line), redacts credential-shaped values
// and anything following a response-body/headers marker, and truncates. The
// full original stays in the structured debug payload, which is not rendered.
func sanitizeOpencodeErrorMessage(msg string) string {
	m := strings.TrimSpace(msg)
	if m == "" {
		return ""
	}
	// Collapse all whitespace runs (including newlines) into single spaces so
	// a multi-line header/body dump cannot smuggle structure into history.
	m = strings.Join(strings.Fields(m), " ")

	// Drop everything from the first response-body/headers marker onward: the
	// remainder is the raw payload, never a summary worth showing.
	if loc := opencodeBodyMarkers.FindStringIndex(m); loc != nil {
		m = strings.TrimSpace(m[:loc[0]]) + " [redacted]"
	}

	for _, re := range opencodeSecretPatterns {
		m = re.ReplaceAllStringFunc(m, func(match string) string {
			if key := opencodeSecretKeyPattern.FindStringSubmatch(match); key != nil {
				return key[1] + ": [redacted]"
			}
			return "[redacted]"
		})
	}

	m = strings.TrimSpace(m)
	if len(m) > opencodeMaxErrorRenderBytes {
		m = m[:opencodeMaxErrorRenderBytes] + "…[truncated]"
	}
	return m
}

// SanitizeProviderErrorMessage exposes the provider-message sanitizer to
// consumers outside this package (the dispatcher puts a short form of the
// failure into a card note). Callers must never surface the raw
// provider-supplied message: it is untrusted free text.
func SanitizeProviderErrorMessage(msg string) string {
	return sanitizeOpencodeErrorMessage(msg)
}

// buildOpencodeRuntimeErrorEvent converts one errored opencode message into a
// runtime_error MessageEvent. The payload preserves error name, status,
// retryability, and provider/model identifiers verbatim (the rate-limit
// recovery card classifies off these), plus the error data JSON for debugging
// minus response headers, which can carry credentials/cookies. Rendered
// history gets only the identifiers and a truncated message — never response
// bodies or headers.
func buildOpencodeRuntimeErrorEvent(messageID, sessionID string, rowCreatedMs int64, msg opencodeMessageError) (MessageEvent, bool) {
	var errData opencodeErrorData
	if len(msg.Error.Data) > 0 {
		_ = json.Unmarshal(msg.Error.Data, &errData)
	}

	// Debug payload: full error.data minus responseHeaders.
	var debugData json.RawMessage
	if len(msg.Error.Data) > 0 {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(msg.Error.Data, &m); err == nil {
			delete(m, "responseHeaders")
			if b, err := json.Marshal(m); err == nil {
				debugData = b
			}
		}
	}

	payload := map[string]any{
		"type":      RoleRuntimeError,
		"sessionID": sessionID,
		"messageID": messageID,
		"name":      msg.Error.Name,
	}
	if errData.Message != "" {
		payload["message"] = errData.Message
	}
	if errData.StatusCode != nil {
		payload["statusCode"] = *errData.StatusCode
	}
	if errData.IsRetryable != nil {
		payload["isRetryable"] = *errData.IsRetryable
	}
	if msg.ProviderID != "" {
		payload["providerID"] = msg.ProviderID
	}
	if msg.ModelID != "" {
		payload["modelID"] = msg.ModelID
	}
	if len(debugData) > 0 {
		payload["data"] = debugData
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return MessageEvent{}, false
	}

	var sb strings.Builder
	sb.WriteString("ERROR[" + msg.Error.Name + "]")
	if msg.ProviderID != "" || msg.ModelID != "" {
		fmt.Fprintf(&sb, " %s/%s", msg.ProviderID, msg.ModelID)
	}
	if errData.StatusCode != nil {
		fmt.Fprintf(&sb, " status=%d", *errData.StatusCode)
	}
	if errData.IsRetryable != nil {
		fmt.Fprintf(&sb, " retryable=%v", *errData.IsRetryable)
	}
	if m := sanitizeOpencodeErrorMessage(errData.Message); m != "" {
		sb.WriteString(": " + m)
	}
	sb.WriteString("\n\n")

	ts := time.Now().UTC()
	switch {
	case msg.Time.Completed > 0:
		ts = time.UnixMilli(msg.Time.Completed).UTC()
	case msg.Time.Created > 0:
		ts = time.UnixMilli(msg.Time.Created).UTC()
	case rowCreatedMs > 0:
		ts = time.UnixMilli(rowCreatedMs).UTC()
	}

	return MessageEvent{
		Role:         RoleRuntimeError,
		PayloadJSON:  string(payloadBytes),
		RenderedText: sb.String(),
		Ts:           ts,
	}, true
}
