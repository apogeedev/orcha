package conversation

import "time"

// DirectorCardID is the synthetic conversation key for the dispatcher pane.
const DirectorCardID = "__director__"

// RoleRuntimeError is the message role carrying a structured runtime failure
// reported by the agent runtime itself: opencode message-level provider
// errors, failed Codex turns, and Claude usage-limit errors. Consumers
// classify off the payload, never the rendering. Codex and Claude rows leave
// SourceID empty, which keeps them out of opencode recovery (see
// UnhandledEventsByRole).
const RoleRuntimeError = "runtime_error"

// RoleTurnFinish is the message role carrying a normal assistant-turn-ended
// signal (currently a finished opencode assistant message). RenderedText is always
// empty: the event exists so dispatch can durably claim "this turn ended",
// not to be shown in the conversation.
const RoleTurnFinish = "turn_finish"

// Conversation is a persisted agent conversation row keyed by bd card id.
type Conversation struct {
	ID           int64
	CardID       string
	Title        string
	Description  string
	RawHistory   string
	PlainHistory string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Capture tracks a tmux logfile being tailed into the store.
type Capture struct {
	WindowID    string
	CardID      string
	LogfilePath string
	ByteOffset  int64
	StartedAt   time.Time
}

// MessageEvent is one structured event parsed from a JSONL line, ready to be
// persisted in the messages table alongside the existing raw_history blob.
type MessageEvent struct {
	// Role is one of: user | assistant | tool_call | tool_result | reasoning | session_meta |
	// collaboration_mode | runtime_error, plus the opencode-only roles.
	Role string
	// ToolName is set for tool_call and tool_result events; empty otherwise.
	ToolName string
	// ToolCallID is the runtime-assigned call identifier:
	//   - tool_call events: the ID of this call (e.g. tool_use.id or function_call.call_id)
	//   - tool_result events: the ID of the call whose result this is
	// Used by AppendMessages to resolve tool_result.ToolName from the matching tool_call.
	ToolCallID string
	// PayloadJSON is the raw JSONL line for full-fidelity storage, or a
	// normalized payload for plan and runtime_error rows.
	PayloadJSON string
	// RenderedText is the same plain-text snippet that goes into raw_history.
	RenderedText string
	// Ts is the event timestamp parsed from the source (JSONL line or SQLite
	// row) or time.Now() as fallback.
	Ts time.Time
	// SourceID is a stable identity for the source event (e.g. an opencode
	// part or message ID). When non-empty, AppendMessages skips the insert if
	// a row with the same (card_id, source_id) already exists, so mutable or
	// replayed source rows cannot create duplicate messages. Empty means "no
	// stable identity" and disables the dedup.
	SourceID string
}

// Message is one row from the messages table.
type Message struct {
	Seq          int64
	Ts           time.Time
	Role         string
	ToolName     string
	PayloadJSON  string
	RenderedText string
	SourceID     string
}
