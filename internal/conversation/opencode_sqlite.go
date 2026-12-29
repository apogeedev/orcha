package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	opencodeMaxResultBytes = 8 * 1024
	// opencodeDrainBatch caps the messages consumed per drain.
	opencodeDrainBatch = 500
)

// IsOpencodeDBPath reports whether path is an opencode sentinel or a resolved
// session path, in any format including those recorded under OpenCode 1.x.
// Used by the ingester and reaper to dispatch on the runtime branch without
// re-reading the bd card.
func IsOpencodeDBPath(path string) bool {
	return IsOpencodeDBSentinel(path) ||
		strings.HasPrefix(path, opencodeSessionV3Prefix) ||
		isLegacyOpencodeCapture(path)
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
// resolves a sentinel to the matching opencode session ID, then tails
// session_message rows in seq order. ByteOffset holds the seq of the last
// fully consumed message; 0 means nothing was ingested yet, and -1 means
// session_meta was written but no message has been consumed.
//
// Captures recorded under OpenCode 1.x are left alone.
func DrainOpencodeDB(ctx context.Context, store *Store, capture Capture) error {
	if store == nil || isLegacyOpencodeCapture(capture.LogfilePath) {
		return nil
	}

	logPath := capture.LogfilePath
	cursor := capture.ByteOffset

	if IsOpencodeDBSentinel(logPath) {
		meta, ok := ParseOpencodeCaptureMeta(logPath)
		if !ok {
			return fmt.Errorf("conversation/opencode: malformed sentinel %q", logPath)
		}
		if meta.DBPath == "" {
			return nil
		}
		sessionID, err := discoverOpencodeSessionFromMeta(ctx, meta.DBPath, meta)
		if err != nil {
			return err
		}
		if sessionID == "" {
			return nil // not yet available; retry next tick
		}
		resolved := OpencodeResolvedSessionPathForCapture(sessionID, meta)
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

	// One read transaction, so a message and its parts come from the same
	// snapshot: a message seen as finished has its final parts.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("conversation/opencode: begin read: %w", err)
	}
	defer tx.Rollback()
	r := opencodeReader{tx: tx, sessionID: sessionID}

	var events []MessageEvent
	if cursor == 0 {
		if ev, ok := r.sessionMeta(ctx); ok {
			events = append(events, ev)
		}
	}

	last := cursor
	if last <= 0 {
		last = -1 // seq may start at 0
	}
	messages, err := r.messagesAfter(ctx, last)
	if err != nil {
		return err
	}
	for _, m := range messages {
		evs, done, err := r.messageEvents(ctx, m)
		if err != nil {
			return err
		}
		if done {
			events = append(events, evs...)
			last = m.seq
			continue
		}
		// The message is still changing. Emit what is final in it, but keep
		// the cursor before it so the rest is read again. Drop what an earlier
		// tick already stored, so an idle tick writes nothing.
		if len(evs) > 0 {
			seen, err := store.IngestedSourceIDs(ctx, capture.CardID, m.sourceID(""))
			if err != nil {
				return err
			}
			for _, ev := range evs {
				if _, dup := seen[ev.SourceID]; !dup {
					events = append(events, ev)
				}
			}
		}
		break
	}

	newOffset := last
	if newOffset <= 0 {
		newOffset = -1
		if cursor == 0 && len(events) == 0 {
			newOffset = 0 // session_meta is still owed
		}
	}
	if len(events) == 0 && newOffset == cursor {
		return nil // nothing new
	}

	var sb strings.Builder
	for _, ev := range events {
		sb.WriteString(ev.RenderedText)
	}
	return store.AppendMessages(ctx, capture.CardID, capture.WindowID, sb.String(), events, newOffset)
}

// opencodeReader reads one OpenCode session inside a read transaction.
type opencodeReader struct {
	tx        *sql.Tx
	sessionID string
}

// opencodeMessageRow is one session_message row.
type opencodeMessageRow struct {
	id        string
	kind      string
	seq       int64
	createdMs int64
	data      string
}

// sourceID returns the stable dedup identity of an event from this message.
// Items use their ordinal, which is the same whether the item is a
// session_part row or an entry of the message's inline content.
func (m opencodeMessageRow) sourceID(suffix string) string {
	return "oc:msg:" + m.id + ":" + suffix
}

// opencodeError is the error shape OpenCode uses on messages, idle markers,
// compactions and tool states. response.body is deliberately not decoded.
type opencodeError struct {
	Type         string   `json:"type"`
	Message      string   `json:"message"`
	Status       *int     `json:"status"`
	RetryAfterMs *float64 `json:"retryAfterMs"`
}

// sameAs reports whether both describe the same failure. OpenCode repeats a
// step's error on the idle message that ends the run.
func (e *opencodeError) sameAs(o *opencodeError) bool {
	return e != nil && o != nil && e.Type == o.Type && e.Message == o.Message
}

// fillFrom copies the recovery metadata that e lacks from o.
func (e *opencodeError) fillFrom(o *opencodeError) {
	if e.Status == nil {
		e.Status = o.Status
	}
	if e.RetryAfterMs == nil {
		e.RetryAfterMs = o.RetryAfterMs
	}
}

type opencodeModelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
}

type opencodeAssistantData struct {
	Time struct {
		Streamed  int64 `json:"streamed"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Model    opencodeModelRef  `json:"model"`
	Content  []json.RawMessage `json:"content"`
	Snapshot struct {
		End   string   `json:"end"`
		Files []string `json:"files"`
	} `json:"snapshot"`
	Finish string         `json:"finish"`
	Error  *opencodeError `json:"error"`
}

// finished reports whether OpenCode is done with the message.
func (a opencodeAssistantData) finished() bool {
	return a.Time.Completed > 0 || a.Error != nil
}

// opencodeItem is one text, reasoning or tool item of an assistant message.
type opencodeItem struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	State struct {
		Status  string          `json:"status"`
		Input   json.RawMessage `json:"input"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Error *opencodeError `json:"error"`
	} `json:"state"`
	Time struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`

	ordinal   int64
	createdMs int64
}

// decodeOpencodeJSON tolerates fields of an unexpected type, so drift in one
// field does not lose the rest of the row.
func decodeOpencodeJSON(data string, v any) bool {
	err := json.Unmarshal([]byte(data), v)
	var typeErr *json.UnmarshalTypeError
	return err == nil || errors.As(err, &typeErr)
}

// opencodeTime converts the first positive Unix-millisecond value.
func opencodeTime(ms ...int64) time.Time {
	for _, v := range ms {
		if v > 0 {
			return time.UnixMilli(v).UTC()
		}
	}
	return time.Now().UTC()
}

// sessionMeta returns a synthetic session_meta event for the first ingest
// tick, analogous to the Codex session_meta line. It is stamped with the
// session's source creation time, not ingest time.
func (r opencodeReader) sessionMeta(ctx context.Context) (MessageEvent, bool) {
	var directory, version, agent string
	var createdMs int64
	if err := r.tx.QueryRowContext(ctx,
		`SELECT directory, COALESCE(version,''), COALESCE(agent,''), time_created FROM session_v2 WHERE id = ?`, r.sessionID).
		Scan(&directory, &version, &agent, &createdMs); err != nil {
		return MessageEvent{}, false
	}
	payload := map[string]string{
		"type":      "session_meta",
		"sessionID": r.sessionID,
		"directory": directory,
		"version":   version,
	}
	if agent != "" {
		payload["agent"] = agent
	}
	return MessageEvent{
		Role:         "session_meta",
		PayloadJSON:  opencodeJSON(payload),
		RenderedText: fmt.Sprintf("SESSION: opencode %s · cwd=%s\n\n", version, directory),
		Ts:           opencodeTime(createdMs),
		SourceID:     "oc:session:" + r.sessionID,
	}, true
}

func (r opencodeReader) messagesAfter(ctx context.Context, seq int64) ([]opencodeMessageRow, error) {
	rows, err := r.tx.QueryContext(ctx, `
		SELECT id, type, seq, time_created, data FROM session_message
		WHERE session_id = ? AND seq > ?
		ORDER BY seq LIMIT ?`, r.sessionID, seq, opencodeDrainBatch)
	if err != nil {
		return nil, fmt.Errorf("conversation/opencode: query messages: %w", err)
	}
	defer rows.Close()
	var out []opencodeMessageRow
	for rows.Next() {
		var m opencodeMessageRow
		if err := rows.Scan(&m.id, &m.kind, &m.seq, &m.createdMs, &m.data); err != nil {
			return nil, fmt.Errorf("conversation/opencode: scan message: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("conversation/opencode: iterate messages: %w", err)
	}
	return out, nil
}

// opencodeSilentMessageTypes are message types that intentionally produce no
// events. A type that is neither here nor handled by messageEvents is likely
// schema drift and is logged.
var opencodeSilentMessageTypes = map[string]bool{
	"system":            true,
	"synthetic":         true,
	"shell":             true,
	"skill":             true,
	"agent-switched":    true,
	"model-switched":    true,
	"location-switched": true,
}

// messageEvents converts one message into events. done=false means the message
// can still change, so the cursor must stay before it.
//
// Emitted roles (the viewer and dispatch recovery key off these shapes):
//   - user / assistant / reasoning  text
//   - tool_call + tool_result       finished tools, always as a pair
//   - file_checkpoint               changed files and snapshot hash
//   - compaction                    completed context compactions
//   - turn_finish                   finished assistant messages (not rendered)
//   - runtime_error                 failed assistant messages and runs
func (r opencodeReader) messageEvents(ctx context.Context, m opencodeMessageRow) (evs []MessageEvent, done bool, err error) {
	switch m.kind {
	case "user":
		var data struct {
			Text string `json:"text"`
		}
		decodeOpencodeJSON(m.data, &data)
		if ev, ok := opencodeTextEvent("user", "text", "USER: ", data.Text); ok {
			ev.Ts = opencodeTime(m.createdMs)
			ev.SourceID = m.sourceID("text")
			evs = append(evs, ev)
		}
		return evs, true, nil
	case "assistant":
		return r.assistantEvents(ctx, m)
	case "idle":
		return r.idleEvents(ctx, m)
	case "compaction":
		return r.compactionEvents(ctx, m)
	}
	if !opencodeSilentMessageTypes[m.kind] {
		warnUnknownOpencodeType("message", m.kind, r.sessionID)
	}
	return nil, true, nil
}

func (r opencodeReader) assistantEvents(ctx context.Context, m opencodeMessageRow) ([]MessageEvent, bool, error) {
	var msg opencodeAssistantData
	if !decodeOpencodeJSON(m.data, &msg) {
		return nil, true, nil
	}
	items, err := r.items(ctx, m, msg)
	if err != nil {
		return nil, false, err
	}

	// The next step or end of run, looked up only when it matters.
	var next opencodeBoundary
	if msg.finished() {
		if next, err = r.nextBoundary(ctx, m.seq); err != nil {
			return nil, false, err
		}
	}

	var evs []MessageEvent
	for i, item := range items {
		hasLater := i < len(items)-1
		switch item.Type {
		case "tool":
			if s := item.State.Status; s != "completed" && s != "error" {
				// A prompt can arrive while tools still run, so by itself it
				// only settles the tools of a failed step.
				if next.kind == "" && !(next.newPrompt && msg.Error != nil) {
					return evs, false, nil
				}
				// The session moved on without settling this tool.
				item.State.Status = "error"
				item.State.Error = &opencodeError{Message: "Tool did not finish"}
			}
		case "text", "reasoning":
			// OpenCode inserts text rows empty and writes them whole once the
			// stream ends, so an empty one can still be filled in even when
			// later items already exist.
			settled := msg.finished() || hasLater && (item.Text != "" || msg.Time.Streamed > 0)
			if !settled {
				return evs, false, nil
			}
		default:
			// Nothing is known about when such an item ends, and it has no
			// events to keep in order, so it must not hold back later items.
			warnUnknownOpencodeType("item", item.Type, r.sessionID)
			continue
		}
		evs = append(evs, opencodeItemEvents(m, item)...)
	}
	if !msg.finished() {
		return evs, false, nil
	}

	ts := opencodeTime(msg.Time.Completed, m.createdMs)
	if len(msg.Snapshot.Files) > 0 {
		evs = append(evs, opencodeCheckpointEvent(m, msg, ts))
	}

	reason := msg.Finish
	if reason == "" {
		reason = "unknown"
		if msg.Error != nil {
			reason = "error"
		}
	}
	evs = append(evs, MessageEvent{
		Role: RoleTurnFinish,
		PayloadJSON: opencodeJSON(map[string]string{
			"type":      "turn_finish",
			"reason":    reason,
			"messageID": m.id,
			"sessionID": r.sessionID,
		}),
		Ts:       ts,
		SourceID: m.sourceID("finish"),
	})

	if msg.Error == nil {
		return evs, true, nil
	}
	superseded := false
	if msg.Error.Type != "aborted" {
		// OpenCode retries some failed steps itself, in a new message. Acting
		// on such an error would kill a worker that is about to recover, so
		// wait until the run either ends or moves on.
		if next.kind == "" && !next.newPrompt {
			return evs, false, nil
		}
		// A new prompt also moves on: if that run fails, it reports itself.
		superseded = !next.failed || next.newPrompt
		if !superseded && msg.Error.sameAs(next.err) {
			// idleEvents skips the repeated error, so keep what only it has.
			msg.Error.fillFrom(next.err)
		}
	}
	ev := r.runtimeErrorEvent(m, *msg.Error, msg.Model, superseded)
	ev.Ts = ts
	return append(evs, ev), true, nil
}

// opencodeBoundary is what follows a message: the next assistant or idle
// message, and whether a user prompt came first. kind is empty when there is
// no such message yet; newPrompt can already be set then.
type opencodeBoundary struct {
	kind   string
	failed bool // an idle message reporting a failed run
	err    *opencodeError
	// newPrompt is set when a user message comes before the boundary, which
	// may then belong to a later run.
	newPrompt bool
}

func (r opencodeReader) nextBoundary(ctx context.Context, seq int64) (opencodeBoundary, error) {
	var b opencodeBoundary
	var data sql.NullString
	err := r.tx.QueryRowContext(ctx, `
		WITH next AS (
			SELECT seq, type, data FROM session_message
			WHERE session_id = ?1 AND seq > ?2 AND type IN ('assistant', 'idle')
			ORDER BY seq LIMIT 1)
		SELECT COALESCE((SELECT type FROM next), ''), (SELECT data FROM next), EXISTS (
			SELECT 1 FROM session_message
			WHERE session_id = ?1 AND type = 'user' AND seq > ?2
			  AND seq < COALESCE((SELECT seq FROM next), 9223372036854775807))`,
		r.sessionID, seq).Scan(&b.kind, &data, &b.newPrompt)
	if err != nil {
		return b, fmt.Errorf("conversation/opencode: query next step: %w", err)
	}
	if b.kind == "idle" {
		var idle opencodeIdleData
		decodeOpencodeJSON(data.String, &idle)
		b.failed, b.err = idle.Outcome == "failed", idle.Error
	}
	return b, nil
}

// items returns the message's content: session_part rows, or the inline
// content of a session migrated from OpenCode 1.x.
func (r opencodeReader) items(ctx context.Context, m opencodeMessageRow, msg opencodeAssistantData) ([]opencodeItem, error) {
	rows, err := r.tx.QueryContext(ctx, `
		SELECT ordinal, type, time_created, data FROM session_part
		WHERE message_id = ? ORDER BY ordinal`, m.id)
	if err != nil {
		return nil, fmt.Errorf("conversation/opencode: query parts: %w", err)
	}
	defer rows.Close()
	var out []opencodeItem
	for rows.Next() {
		var item opencodeItem
		var kind, data string
		var ordinal, createdMs int64
		if err := rows.Scan(&ordinal, &kind, &createdMs, &data); err != nil {
			return nil, fmt.Errorf("conversation/opencode: scan part: %w", err)
		}
		decodeOpencodeJSON(data, &item)
		item.Type, item.ordinal, item.createdMs = kind, ordinal, createdMs
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("conversation/opencode: iterate parts: %w", err)
	}
	if len(out) > 0 {
		return out, nil
	}
	for i, raw := range msg.Content {
		var item opencodeItem
		decodeOpencodeJSON(string(raw), &item)
		item.ordinal, item.createdMs = int64(i), item.Time.Created
		out = append(out, item)
	}
	return out, nil
}

func opencodeItemEvents(m opencodeMessageRow, item opencodeItem) []MessageEvent {
	sourceID := m.sourceID(fmt.Sprint(item.ordinal))
	ts := opencodeTime(item.createdMs, m.createdMs)

	var ev MessageEvent
	var ok bool
	switch item.Type {
	case "text":
		ev, ok = opencodeTextEvent("assistant", "text", "ASSISTANT: ", item.Text)
	case "reasoning":
		ev, ok = opencodeTextEvent("reasoning", "reasoning", "THINKING: ", item.Text)
	case "tool":
		return opencodeToolEvents(item, sourceID, ts)
	}
	if !ok {
		return nil
	}
	ev.Ts, ev.SourceID = ts, sourceID
	return []MessageEvent{ev}
}

func opencodeTextEvent(role, payloadType, prefix, text string) (MessageEvent, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return MessageEvent{}, false
	}
	return MessageEvent{
		Role:         role,
		PayloadJSON:  opencodeJSON(map[string]string{"type": payloadType, "text": text}),
		RenderedText: prefix + trimmed + "\n\n",
	}, true
}

// opencodeToolEvents converts a finished tool into a call and its result, in
// the payload shapes the conversation viewer reads.
func opencodeToolEvents(item opencodeItem, sourceID string, ts time.Time) []MessageEvent {
	state := item.State
	var output string
	if state.Status == "error" {
		if state.Error != nil {
			// Any failure can quote request headers or a response body, not
			// just a provider's.
			output = sanitizeOpencodeErrorMessage(state.Error.Message)
		}
	} else {
		var texts []string
		for _, c := range state.Content {
			if c.Type == "text" {
				texts = append(texts, c.Text)
			}
		}
		output = strings.Join(texts, "\n")
	}

	rendered := output
	if len(rendered) > opencodeMaxResultBytes {
		rendered = rendered[:opencodeMaxResultBytes] + "\n…[truncated]"
	}
	callState := map[string]any{"status": state.Status, "output": output}
	if len(state.Input) > 0 {
		callState["input"] = state.Input
	}

	return []MessageEvent{{
		Role:       "tool_call",
		ToolName:   item.Name,
		ToolCallID: item.ID,
		PayloadJSON: opencodeJSON(map[string]any{
			"type": "tool", "tool": item.Name, "callID": item.ID, "state": callState,
		}),
		RenderedText: fmt.Sprintf("TOOL[%s] %s\n", item.Name, summarizeToolInput(state.Input)),
		Ts:           ts,
		SourceID:     sourceID,
	}, {
		Role:       "tool_result",
		ToolName:   item.Name,
		ToolCallID: item.ID,
		PayloadJSON: opencodeJSON(map[string]string{
			"type": "tool_result", "callID": item.ID, "tool": item.Name,
			"output": output, "status": state.Status,
		}),
		RenderedText: "RESULT: " + rendered + "\n\n",
		Ts:           opencodeTime(item.Time.Completed, ts.UnixMilli()),
		SourceID:     sourceID + ":result",
	}}
}

// opencodeCheckpointEvent records the files a step changed. OpenCode stores
// only paths and a snapshot hash, so no diff is fabricated here.
func opencodeCheckpointEvent(m opencodeMessageRow, msg opencodeAssistantData, ts time.Time) MessageEvent {
	hash, files := msg.Snapshot.End, msg.Snapshot.Files
	shortHash := hash
	if len(shortHash) > 12 {
		shortHash = shortHash[:12]
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "CHECKPOINT[%s]: %d file(s) changed\n", shortHash, len(files))
	for _, f := range files {
		sb.WriteString("  " + f + "\n")
	}
	sb.WriteString("\n")
	return MessageEvent{
		Role:         "file_checkpoint",
		PayloadJSON:  opencodeJSON(map[string]any{"type": "patch", "hash": hash, "files": files}),
		RenderedText: sb.String(),
		Ts:           ts,
		SourceID:     m.sourceID("checkpoint"),
	}
}

func (r opencodeReader) compactionEvents(ctx context.Context, m opencodeMessageRow) ([]MessageEvent, bool, error) {
	var comp struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	decodeOpencodeJSON(m.data, &comp)
	switch comp.Status {
	case "completed":
	case "running":
		// Wait for the outcome, unless the session already moved on.
		next, err := r.nextBoundary(ctx, m.seq)
		return nil, next.kind != "", err
	default:
		// Nothing was compacted. If this failed the run, the idle message
		// that follows carries the error.
		return nil, true, nil
	}
	auto := comp.Reason == "auto"
	rendered := "SYSTEM: context compacted"
	if auto {
		rendered += " (auto)"
	}
	return []MessageEvent{{
		Role:         "compaction",
		PayloadJSON:  opencodeJSON(map[string]any{"type": "compaction", "auto": auto}),
		RenderedText: rendered + "\n\n",
		Ts:           opencodeTime(m.createdMs),
		SourceID:     m.sourceID("compaction"),
	}}, true, nil
}

type opencodeIdleData struct {
	Outcome string         `json:"outcome"`
	Error   *opencodeError `json:"error"`
}

// idleEvents reports a failed run, unless the run's last assistant message
// already carried the same error. An interrupted run may have no idle message,
// so a user message starts a new run too.
func (r opencodeReader) idleEvents(ctx context.Context, m opencodeMessageRow) ([]MessageEvent, bool, error) {
	var idle opencodeIdleData
	decodeOpencodeJSON(m.data, &idle)
	if idle.Outcome != "failed" || idle.Error == nil {
		return nil, true, nil
	}
	var data string
	err := r.tx.QueryRowContext(ctx, `
		SELECT data FROM session_message
		WHERE session_id = ?1 AND type = 'assistant' AND seq < ?2
		  AND seq > COALESCE((SELECT MAX(seq) FROM session_message
		                      WHERE session_id = ?1 AND type IN ('idle', 'user') AND seq < ?2), -1)
		ORDER BY seq DESC LIMIT 1`, r.sessionID, m.seq).Scan(&data)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("conversation/opencode: query failed step: %w", err)
	}
	var msg opencodeAssistantData
	if err == nil {
		decodeOpencodeJSON(data, &msg)
	}
	if msg.Error.sameAs(idle.Error) {
		return nil, true, nil
	}
	ev := r.runtimeErrorEvent(m, *idle.Error, msg.Model, false)
	ev.Ts = opencodeTime(m.createdMs)
	return []MessageEvent{ev}, true, nil
}

var opencodeWarnedTypes sync.Map

// warnUnknownOpencodeType logs a type this reader does not know, once per
// process, so schema drift is noticeable without flooding the log.
func warnUnknownOpencodeType(where, typ, sessionID string) {
	if _, seen := opencodeWarnedTypes.LoadOrStore(where+":"+typ, true); seen {
		return
	}
	slog.Default().Warn("conversation.opencode.unknown_type",
		slog.String("where", where),
		slog.String("type", typ),
		slog.String("session_id", sessionID),
	)
}

func opencodeJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// opencodeMaxErrorRenderBytes caps how much of the error message text is
// placed into rendered history.
const opencodeMaxErrorRenderBytes = 2048

// opencodeSecretPatterns match credential-shaped text that providers routinely
// echo back inside the error message — the message is provider-controlled
// free text and has been observed to embed the failing request's headers or a
// verbatim response body. Neither rendered history nor event payloads (which the
// viewer renders) may carry any of that, so each match is replaced first.
var opencodeSecretPatterns = []*regexp.Regexp{
	// Bare "Bearer <token>" anywhere in the text. Runs before the key/value
	// pattern so `authorization: Bearer <token>` loses the token, not just the
	// literal word "Bearer".
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`),
	// name: value / name=value / "name":"value" for credential-bearing keys.
	// A quoted value runs to its closing quote, or to the end of the text when
	// the quote is escaped or never closed: its real end is then unknown.
	regexp.MustCompile(`(?i)` + opencodeSecretKeyNames + `\b[\\"']*\s*[:=]\s*` +
		`(?:"(?:[^"\\]|\\.)*(?:"|\\?$)|'(?:[^'\\]|\\.)*(?:'|\\?$)|\\+["'].*|[^\s"'\\]\S*)`),
	// Common provider/vendor key shapes.
	regexp.MustCompile(`\b(?:sk|pk|rk)-[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`\b(?:xox[abporsu]-[A-Za-z0-9-]{8,}|gh[pousr]_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9_]{8,}|AKIA[0-9A-Z]{12,})`),
	// JWTs (three base64url segments) — often a whole credential on its own.
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`),
}

// opencodeSecretKeyNames match the names of credential-bearing fields.
const opencodeSecretKeyNames = `[\w-]*(?:api[-_]?key|(?:access|refresh|id|session|auth)[-_]?token|secret|password|passwd|passphrase|private[-_]?key)`

// opencodeSecretHeaderPattern matches credential-bearing headers. Their value
// can have several parts (cookie pairs, a comma-separated key list, an
// authorization scheme and its parameters), so all of it is redacted: to the
// closing quote for a quoted JSON field, otherwise to the end of the line and
// any folded continuation lines, and at least to the end of a quoted value or
// list that starts it. It must be applied before lines are collapsed.
//
// "name=value" counts as a header only for hyphenated names. Other names with
// "=" are single fields and are left to opencodeSecretPatterns.
var opencodeSecretHeaderPattern = func() *regexp.Regexp {
	const (
		headers    = `(?:set-)?cookie|(?:proxy-)?authorization`
		hyphenated = `[\w-]*-(?:token|key|secret|signature|credential|password|auth)`
		value      = `\s*(?:"(?:[^"\\]|\\.)*(?:"|\\?\z)|'(?:[^'\\]|\\.)*(?:'|\\?\z)|\[[^\]]*(?:\]|\z)|\\+["'].*)?` +
			`[^\r\n]*(?:\r?\n[ \t]+[^\r\n]*)*`
	)
	return regexp.MustCompile(`(?is)` +
		`"(` + headers + `|` + hyphenated + `|` + opencodeSecretKeyNames + `)"\s*:\s*"(?:[^"\\]|\\.)*"` +
		`|\b(` + headers + `|` + hyphenated + `)\b[\\"']*\s*[:=]` + value +
		`|\b(` + opencodeSecretKeyNames + `)\b[\\"']*\s*:` + value)
}()

// opencodeSecretKeyPattern extracts the key half of a `name: value` match so
// the redacted rendering keeps the field name (useful for diagnosis) and drops
// only the value.
var opencodeSecretKeyPattern = regexp.MustCompile(`(?i)^([A-Za-z0-9._-]+)[\\"']*\s*[:=]`)

// opencodeDumpMarkers match the start of raw data inside a message: a body or
// headers field, a raw HTTP response, or any serialized object. An object is
// cut whatever its keys are, because a response can be nested under any of them
// and no list of key names would be complete. Its keys may be quoted, escaped
// or bare. This is applied to the original text, so line breaks can occur
// between the words.
var opencodeDumpMarkers = regexp.MustCompile(`(?i)\b(?:(?:request|response)[\s._-]*)?(?:body|headers)\b[\\"']*\s*[:=]` +
	`|\bHTTP/\d(?:\.\d)?\s+\d{3}[^\r\n]*\r?\n` +
	`|\{(?:\s|\\[nrt])*(?:[\\"']|[\w$-]+\s*[:=])`)

// sanitizeOpencodeErrorMessage turns a provider-supplied error message into a
// string that is safe to store and render. Provider messages are
// untrusted free text: they may embed response bodies, request/response
// headers, or credentials. The sanitizer drops everything from the first
// dump marker onward, redacts credential-shaped values, collapses the
// text to a single line and truncates it.
func sanitizeOpencodeErrorMessage(msg string) string {
	m := strings.TrimSpace(msg)
	if m == "" {
		return ""
	}

	// Drop everything from the first dump marker onward: the remainder
	// is the raw dump, never a summary worth showing. This comes first because
	// redacting a header on the same line would consume the marker and leave
	// the following lines of the body behind.
	marker := ""
	if loc := opencodeDumpMarkers.FindStringIndex(m); loc != nil {
		m, marker = m[:loc[0]], " [redacted]"
	}

	// Needs the original line breaks to know where a header value ends.
	m = opencodeSecretHeaderPattern.ReplaceAllString(m, "${1}${2}${3}: [redacted]")

	// Collapse all whitespace runs (including newlines) into single spaces so
	// a multi-line header/body dump cannot smuggle structure into history.
	m = strings.Join(strings.Fields(m), " ") + marker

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

// runtimeErrorEvent converts an OpenCode error into a runtime_error event. The
// payload keeps the type, status and retry delay that dispatch classifies on.
// The response body is dropped, and both the payload, which the viewer renders,
// and rendered history get only the sanitized message.
//
// superseded marks an error OpenCode already recovered from by itself. It is
// shown in history but must not trigger recovery.
func (r opencodeReader) runtimeErrorEvent(m opencodeMessageRow, e opencodeError, model opencodeModelRef, superseded bool) MessageEvent {
	payload := map[string]any{
		"type":      RoleRuntimeError,
		"sessionID": r.sessionID,
		"messageID": m.id,
		"name":      e.Type,
	}
	message := sanitizeOpencodeErrorMessage(e.Message)
	if message != "" {
		payload["message"] = message
	}
	if e.Status != nil {
		payload["statusCode"] = *e.Status
	}
	if e.RetryAfterMs != nil {
		payload["retryAfterMs"] = *e.RetryAfterMs
	}
	if model.ProviderID != "" {
		payload["providerID"] = model.ProviderID
	}
	if model.ID != "" {
		payload["modelID"] = model.ID
	}
	if superseded {
		payload["superseded"] = true
	}

	var sb strings.Builder
	sb.WriteString("ERROR[" + e.Type + "]")
	if model.ProviderID != "" || model.ID != "" {
		fmt.Fprintf(&sb, " %s/%s", model.ProviderID, model.ID)
	}
	if e.Status != nil {
		fmt.Fprintf(&sb, " status=%d", *e.Status)
	}
	if message != "" {
		sb.WriteString(": " + message)
	}
	sb.WriteString("\n\n")

	return MessageEvent{
		Role:         RoleRuntimeError,
		PayloadJSON:  opencodeJSON(payload),
		RenderedText: sb.String(),
		SourceID:     m.sourceID("error"),
	}
}
