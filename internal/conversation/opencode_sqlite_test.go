package conversation

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// opencodeTestSchema is the subset of the OpenCode 2.x schema orcha reads,
// next to the 1.x tables, which 2.x keeps but no longer writes.
const opencodeTestSchema = `
	CREATE TABLE session_v2 (
		id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT NOT NULL, title TEXT,
		version TEXT NOT NULL, agent TEXT, model TEXT,
		time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL
	);
	CREATE TABLE session_message (
		id TEXT PRIMARY KEY, session_id TEXT NOT NULL, type TEXT NOT NULL, seq INTEGER NOT NULL,
		time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL
	);
	CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message (session_id, seq);
	CREATE TABLE session_part (
		message_id TEXT NOT NULL, session_id TEXT NOT NULL, ordinal INTEGER NOT NULL,
		type TEXT NOT NULL, call_id TEXT,
		time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL,
		PRIMARY KEY (message_id, ordinal)
	);
	CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER);
	CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
	CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT);`

func newOpencodeTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := t.TempDir() + "/opencode.db"
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(3000)")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	mustExec(t, db, opencodeTestSchema)
	return path, db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// insertSession adds a session without a title, which 2.x stores as NULL.
func insertSession(t *testing.T, db *sql.DB, id, directory, version string, createdMs int64) {
	t.Helper()
	mustExec(t, db, `INSERT INTO session_v2 (id, directory, version, time_created, time_updated)
		VALUES (?, ?, ?, ?, ?)`, id, directory, version, createdMs, createdMs)
}

// putMessage inserts a message or updates it in place, as OpenCode does.
func putMessage(t *testing.T, db *sql.DB, sessionID, id, typ string, seq, createdMs int64, data string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO UPDATE SET data = excluded.data`,
		id, sessionID, typ, seq, createdMs, createdMs, data)
}

// putPart inserts a part or updates it in place, as OpenCode does.
func putPart(t *testing.T, db *sql.DB, sessionID, messageID string, ordinal int, createdMs int64, data string) {
	t.Helper()
	var item struct{ Type string }
	if err := json.Unmarshal([]byte(data), &item); err != nil {
		t.Fatalf("part fixture: %v", err)
	}
	mustExec(t, db, `INSERT INTO session_part (message_id, session_id, ordinal, type, time_created, time_updated, data)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (message_id, ordinal) DO UPDATE SET data = excluded.data`,
		messageID, sessionID, ordinal, item.Type, createdMs, createdMs, data)
}

// insertUser appends a user message to the session.
func insertUser(t *testing.T, db *sql.DB, id, sessionID, text string, createdMs int64) {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"text": text})
	var seq int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(seq), 0) + 3 FROM session_message WHERE session_id = ?`, sessionID).Scan(&seq); err != nil {
		t.Fatalf("next seq: %v", err)
	}
	putMessage(t, db, sessionID, id, "user", seq, createdMs, string(data))
}

const (
	ocRunning  = `{"time":{"created":2000},"model":{"id":"m1","providerID":"acme"},"content":[]}`
	ocStop     = `{"time":{"created":2000,"completed":3000},"model":{"id":"m1","providerID":"acme"},"content":[],"finish":"stop"}`
	ocToolDone = `{"type":"tool","id":"c1","name":"shell","state":{"status":"completed","input":{"command":"ls"},"content":[{"type":"text","text":"a"},{"type":"file","uri":"file:///x"},{"type":"text","text":"b"}]},"time":{"created":2002,"completed":2500}}`
	ocToolRun  = `{"type":"tool","id":"c1","name":"shell","state":{"status":"running","input":{"command":"ls"}},"time":{"created":2002}}`
	ocAuthErr  = `{"type":"provider.auth","message":"bad key","status":401,"response":{"body":"private-body"}}`
)

func ocFailed(errJSON string) string {
	return `{"time":{"created":2000,"completed":3000},"model":{"id":"m1","providerID":"acme"},"content":[],"finish":"error","error":` + errJSON + `}`
}

func ocIdle(outcome, errJSON string) string {
	if errJSON == "" {
		return `{"time":{"created":3001},"outcome":"` + outcome + `"}`
	}
	return `{"time":{"created":3001},"outcome":"` + outcome + `","error":` + errJSON + `}`
}

// ocHarness is a card whose capture is bound to session "ses" of a fixture DB.
type ocHarness struct {
	t     *testing.T
	root  string
	store *Store
	db    *sql.DB
}

func newOCHarness(t *testing.T) *ocHarness {
	t.Helper()
	h := &ocHarness{t: t, root: t.TempDir()}
	h.open()
	t.Cleanup(func() { _ = h.store.Close() })
	path, db := newOpencodeTestDB(t)
	h.db = db
	t.Cleanup(func() { _ = db.Close() })
	insertSession(t, db, "ses", "/work/repo", "2.7.0", 1000)
	if _, err := h.store.GetOrCreateConversation(context.Background(), "card", "t", "d"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RegisterCapture(context.Background(), "@1", "card", OpencodeResolvedSessionPath("ses", path)); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *ocHarness) open() {
	h.t.Helper()
	store, err := Open(h.root)
	if err != nil {
		h.t.Fatalf("Open: %v", err)
	}
	h.store = store
}

func (h *ocHarness) msg(id, typ string, seq int64, data string) {
	h.t.Helper()
	putMessage(h.t, h.db, "ses", id, typ, seq, 2000, data)
}

func (h *ocHarness) part(id string, ordinal int, data string) {
	h.t.Helper()
	putPart(h.t, h.db, "ses", id, ordinal, 2000+int64(ordinal), data)
}

func (h *ocHarness) capture() Capture {
	h.t.Helper()
	c, err := h.store.GetCapture(context.Background(), "@1")
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *ocHarness) drain() []Message {
	h.t.Helper()
	if err := DrainOne(context.Background(), h.store, h.capture()); err != nil {
		h.t.Fatalf("drain: %v", err)
	}
	msgs, _, err := h.store.ListMessages(context.Background(), "card", 0, 2000)
	if err != nil {
		h.t.Fatal(err)
	}
	return msgs
}

func (h *ocHarness) history() string {
	h.t.Helper()
	conv, err := h.store.GetConversation(context.Background(), "card")
	if err != nil {
		h.t.Fatal(err)
	}
	return conv.RawHistory
}

// want drains and compares the roles stored after session_meta.
func (h *ocHarness) want(roles ...string) []Message {
	h.t.Helper()
	msgs := h.drain()
	if len(msgs) == 0 || msgs[0].Role != "session_meta" {
		h.t.Fatalf("first event is not session_meta: %+v", msgs)
	}
	var got []string
	for _, m := range msgs[1:] {
		got = append(got, m.Role)
	}
	if strings.Join(got, " ") != strings.Join(roles, " ") {
		h.t.Fatalf("roles = %v\nwant    %v", got, roles)
	}
	return msgs[1:]
}

func payloadOf(t *testing.T, m Message) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal([]byte(m.PayloadJSON), &p); err != nil {
		t.Fatalf("payload %q: %v", m.PayloadJSON, err)
	}
	return p
}

// The same conversation must produce the same events and source IDs whether
// its items are session_part rows or inline content.
func TestDrainOpencodeDBContentLocations(t *testing.T) {
	t.Parallel()
	items := []string{
		`{"type":"reasoning","text":"thinking","time":{"created":2000,"completed":2001}}`,
		`{"type":"text","text":"on it","time":{"created":2001}}`,
		ocToolDone,
		`{"type":"tool","id":"c2","name":"read","state":{"status":"error","input":{"path":"x"},"error":{"type":"tool.execution","message":"File not found"}},"time":{"created":2003,"completed":2600}}`,
	}
	step := `{"time":{"created":2000,"completed":3000},"content":[%s],"snapshot":{"start":"aaa","end":"0123456789abcdef","files":["a.txt","b.txt"]},"finish":"tool-calls"}`

	run := func(t *testing.T, inline bool) []Message {
		h := newOCHarness(t)
		h.msg("sys", "system", 1, `{"text":"hidden"}`)
		h.msg("u1", "user", 4, `{"text":"do it"}`)
		if inline {
			h.msg("a1", "assistant", 5, fmt.Sprintf(step, strings.Join(items, ",")))
		} else {
			h.msg("a1", "assistant", 5, fmt.Sprintf(step, ""))
			for i, item := range items {
				h.part("a1", i, item)
			}
		}
		h.msg("k1", "compaction", 20, `{"status":"completed","reason":"auto","summary":"private summary"}`)
		h.msg("a2", "assistant", 25, ocStop)
		h.part("a2", 0, `{"type":"text","text":"done"}`)
		h.msg("i1", "idle", 31, ocIdle("succeeded", ""))

		roles := []string{"user", "reasoning", "assistant", "tool_call", "tool_result", "tool_call", "tool_result",
			"file_checkpoint", "turn_finish", "compaction", "assistant", "turn_finish"}
		h.want(roles...)
		msgs := h.want(roles...) // a second drain adds nothing
		if got := h.capture().ByteOffset; got != 31 {
			t.Fatalf("cursor = %d, want the last seq 31", got)
		}
		history := h.history()
		for _, want := range []string{"USER: do it", "THINKING: thinking", "TOOL[shell]", "RESULT: a\nb", "RESULT: File not found",
			"CHECKPOINT[0123456789ab]: 2 file(s) changed", "context compacted (auto)"} {
			if strings.Count(history, want) != 1 {
				t.Errorf("history has %q %d times, want once:\n%s", want, strings.Count(history, want), history)
			}
		}
		if strings.Contains(history, "hidden") || strings.Contains(history, "private summary") {
			t.Errorf("history shows internal text:\n%s", history)
		}
		return msgs
	}

	parts, inline := run(t, false), run(t, true)
	for i := range parts {
		if parts[i].SourceID != inline[i].SourceID || parts[i].PayloadJSON != inline[i].PayloadJSON {
			t.Errorf("event %d differs by location:\n%+v\n%+v", i, parts[i], inline[i])
		}
	}

	// The payload shapes viewer.js reads.
	call, result := payloadOf(t, parts[3]), payloadOf(t, parts[4])
	state, _ := call["state"].(map[string]any)
	if call["type"] != "tool" || call["tool"] != "shell" || call["callID"] != "c1" || state["status"] != "completed" || state["output"] != "a\nb" {
		t.Errorf("tool_call payload = %v", call)
	}
	if input, _ := state["input"].(map[string]any); input["command"] != "ls" {
		t.Errorf("tool_call input = %v", state["input"])
	}
	if result["type"] != "tool_result" || result["callID"] != "c1" || result["output"] != "a\nb" || result["status"] != "completed" {
		t.Errorf("tool_result payload = %v", result)
	}
	if failed := payloadOf(t, parts[6]); failed["status"] != "error" || failed["output"] != "File not found" {
		t.Errorf("failed tool payload = %v", failed)
	}
	if p := payloadOf(t, parts[7]); p["type"] != "patch" || p["hash"] != "0123456789abcdef" || len(p["files"].([]any)) != 2 {
		t.Errorf("checkpoint payload = %v", p)
	}
	if p := payloadOf(t, parts[8]); p["reason"] != "tool-calls" || p["sessionID"] != "ses" {
		t.Errorf("turn_finish payload = %v", p)
	}
	if p := payloadOf(t, parts[11]); p["reason"] != "stop" {
		t.Errorf("final turn_finish payload = %v", p)
	}
	if !parts[4].Ts.Equal(time.UnixMilli(2500)) {
		t.Errorf("tool_result ts = %v, want the tool's completion time", parts[4].Ts)
	}
}

// A message is followed while it runs: finished items appear at once, a
// running tool holds back what comes after it, and the cursor stays put.
func TestDrainOpencodeDBFollowsRunningMessage(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	h.want() // session_meta alone
	if got := h.capture().ByteOffset; got != -1 {
		t.Fatalf("cursor = %d, want -1 once session_meta is stored", got)
	}
	h.msg("u1", "user", 4, `{"text":"go"}`)
	h.msg("a1", "assistant", 5, ocRunning)
	// OpenCode inserts text empty and fills it in when the stream ends.
	h.part("a1", 0, `{"type":"text","text":""}`)
	h.part("a1", 1, `{"type":"tool","id":"c1","name":"shell","state":{"status":"streaming","input":"{\"comm"}}`)
	h.want("user")

	h.part("a1", 0, `{"type":"text","text":"running tools"}`)
	h.part("a1", 1, ocToolDone)
	h.part("a1", 2, strings.Replace(ocToolRun, "c1", "c2", 1))
	h.part("a1", 3, strings.Replace(ocToolDone, "c1", "c3", 1))
	h.msg("s1", "shell", 9, `{"command":"ls","status":"exited"}`)
	first := []string{"user", "assistant", "tool_call", "tool_result"}
	h.want(first...)
	h.want(first...)
	if got := h.capture().ByteOffset; got != 4 {
		t.Fatalf("cursor = %d, want 4 while message 5 runs", got)
	}

	// Restart the daemon, then finish the tool in place.
	_ = h.store.Close()
	h.open()
	h.part("a1", 2, strings.Replace(ocToolDone, "c1", "c2", 1))
	all := append(first, "tool_call", "tool_result", "tool_call", "tool_result")
	msgs := h.want(all...)
	if payloadOf(t, msgs[4])["callID"] != "c2" || payloadOf(t, msgs[6])["callID"] != "c3" {
		t.Fatalf("tools out of order: %+v", msgs)
	}

	h.msg("a1", "assistant", 5, ocStop)
	h.want(append(all, "turn_finish")...)
	if got := h.capture().ByteOffset; got != 9 {
		t.Fatalf("cursor = %d, want 9", got)
	}
}

func TestDrainOpencodeDBBatchLimit(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	for i := 0; i < opencodeDrainBatch+5; i++ {
		h.msg(fmt.Sprintf("u%d", i), "user", int64(2*i+1), `{"text":"hi"}`)
	}
	h.drain()
	if got := len(h.drain()); got != opencodeDrainBatch+6 {
		t.Fatalf("stored %d events, want every message plus session_meta", got)
	}
}

func TestDrainOpencodeDBErrors(t *testing.T) {
	t.Parallel()
	const overload = `{"type":"provider.internal","message":"overloaded"}`
	type row struct{ typ, data string }
	tests := []struct {
		name string
		rows []row
		want []string
		// superseded lists the flag of each runtime_error, in order.
		superseded []bool
	}{
		{"idle repeats the step's error", []row{{"assistant", ocFailed(ocAuthErr)}, {"idle", ocIdle("failed", ocAuthErr)}},
			[]string{"turn_finish", "runtime_error"}, []bool{false}},
		{"held until the run's outcome is known", []row{{"assistant", ocFailed(overload)}},
			[]string{"turn_finish"}, nil},
		{"OpenCode retried the step itself", []row{{"assistant", ocFailed(overload)}, {"assistant", ocStop}, {"idle", ocIdle("succeeded", "")}},
			[]string{"turn_finish", "runtime_error", "turn_finish"}, []bool{true}},
		{"last retry fails the run", []row{{"assistant", ocFailed(overload)}, {"assistant", ocFailed(overload)}, {"idle", ocIdle("failed", overload)}},
			[]string{"turn_finish", "runtime_error", "turn_finish", "runtime_error"}, []bool{true, false}},
		{"run fails outside a step", []row{{"assistant", ocStop}, {"idle", ocIdle("failed", overload)}},
			[]string{"turn_finish", "runtime_error"}, []bool{false}},
		{"same error in an earlier run does not hide a new one", []row{
			{"assistant", ocFailed(ocAuthErr)}, {"idle", ocIdle("failed", ocAuthErr)}, {"user", `{"text":"again"}`}, {"idle", ocIdle("failed", ocAuthErr)}},
			[]string{"turn_finish", "runtime_error", "user", "runtime_error"}, []bool{false, false}},
		{"new prompt after a run without an idle marker", []row{
			{"assistant", ocFailed(ocAuthErr)}, {"user", `{"text":"again"}`}, {"idle", ocIdle("failed", ocAuthErr)}},
			[]string{"turn_finish", "runtime_error", "user", "runtime_error"}, []bool{true, false}},
		{"new prompt's step fails after a run without an idle marker", []row{
			{"assistant", ocFailed(ocAuthErr)}, {"user", `{"text":"again"}`}, {"assistant", ocFailed(ocAuthErr)}, {"idle", ocIdle("failed", ocAuthErr)}},
			[]string{"turn_finish", "runtime_error", "user", "turn_finish", "runtime_error"}, []bool{true, false}},
		{"abort needs no outcome", []row{{"assistant", ocFailed(`{"type":"aborted","message":"Step interrupted"}`)}},
			[]string{"turn_finish", "runtime_error"}, []bool{false}},
		{"retry in progress is not an error", []row{{"assistant", `{"time":{"created":2000},"content":[],"retry":{"attempt":2,"at":9,"error":` + overload + `}}`}},
			nil, nil},
		{"interrupted run without error", []row{{"idle", ocIdle("interrupted", "")}}, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newOCHarness(t)
			for i, r := range tt.rows {
				h.msg(fmt.Sprintf("m%d", i), r.typ, int64(3*i+4), r.data)
			}
			h.want(tt.want...)
			var flags []bool
			for _, m := range h.want(tt.want...) {
				if m.Role == RoleRuntimeError {
					flags = append(flags, payloadOf(t, m)["superseded"] == true)
				}
			}
			if fmt.Sprint(flags) != fmt.Sprint(tt.superseded) {
				t.Fatalf("superseded = %v, want %v", flags, tt.superseded)
			}
		})
	}
}

// A new prompt must show up even if its run never gets as far as a step.
func TestDrainOpencodeDBPromptAfterFailedStep(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	h.msg("a1", "assistant", 5, ocFailed(ocAuthErr))
	h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"running","input":{}}}`)
	h.want()
	h.msg("u1", "user", 7, `{"text":"again"}`)
	want := []string{"tool_call", "tool_result", "turn_finish", "runtime_error", "user"}
	msgs := h.want(want...)
	if payloadOf(t, msgs[3])["superseded"] != true {
		t.Fatalf("old error is still actionable: %s", msgs[3].PayloadJSON)
	}
	h.msg("i1", "idle", 9, ocIdle("failed", ocAuthErr))
	msgs = h.want(append(want, "runtime_error")...)
	if payloadOf(t, msgs[5])["superseded"] == true {
		t.Fatalf("new error is not actionable: %s", msgs[5].PayloadJSON)
	}
}

// A prompt sent while a tool runs must not settle that tool.
func TestDrainOpencodeDBPromptDuringRunningTool(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	h.msg("a1", "assistant", 5, ocStop)
	h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"running","input":{}}}`)
	h.msg("u1", "user", 7, `{"text":"also this"}`)
	h.want()
	h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"completed","input":{},"content":[{"type":"text","text":"done"}]}}`)
	msgs := h.want("tool_call", "tool_result", "turn_finish", "user")
	if got := payloadOf(t, msgs[1])["output"]; got != "done" {
		t.Fatalf("output = %v", got)
	}
}

func TestDrainOpencodeDBErrorPayloadAndSanitization(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	errJSON := `{"type":"provider.rate-limit","message":"Slow down\nauthorization: Bearer sk-live-ABCDEF1234567890","status":429,` +
		`"response":{"body":"private-body"},"retryAfterMs":2500}`
	h.msg("a1", "assistant", 5, ocFailed(errJSON))
	h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"error","input":{},"error":`+errJSON+`}}`)
	h.msg("i1", "idle", 7, ocIdle("failed", errJSON))
	msgs := h.want("tool_call", "tool_result", "turn_finish", "runtime_error")

	p := payloadOf(t, msgs[3])
	if p["name"] != "provider.rate-limit" || p["statusCode"] != 429.0 || p["retryAfterMs"] != 2500.0 ||
		p["providerID"] != "acme" || p["modelID"] != "m1" {
		t.Fatalf("payload = %v", p)
	}
	for _, m := range msgs {
		for _, banned := range []string{"private-body", "sk-live"} {
			if strings.Contains(m.PayloadJSON, banned) {
				t.Errorf("payload of %s leaked %q: %s", m.Role, banned, m.PayloadJSON)
			}
		}
	}
	history := h.history()
	for _, banned := range []string{"private-body", "sk-live"} {
		if strings.Contains(history, banned) {
			t.Errorf("history leaked %q: %s", banned, history)
		}
	}
	for _, want := range []string{"ERROR[provider.rate-limit] acme/m1 status=429: Slow down", "[redacted]"} {
		if !strings.Contains(history, want) {
			t.Errorf("history missing %q: %s", want, history)
		}
	}
}

// OpenCode may put the retry delay only on the idle message that repeats the
// step's error. The single event must still carry it.
func TestDrainOpencodeDBMergesRepeatedErrorMetadata(t *testing.T) {
	t.Parallel()
	const bare = `{"type":"provider.rate-limit","message":"Slow down"}`
	const full = `{"type":"provider.rate-limit","message":"Slow down","status":429,"retryAfterMs":2500}`
	for _, tt := range []struct{ name, step, idle string }{
		{"only on idle", bare, full},
		{"only on the step", full, bare},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newOCHarness(t)
			h.msg("a1", "assistant", 5, ocFailed(tt.step))
			h.want("turn_finish")
			h.msg("i1", "idle", 7, ocIdle("failed", tt.idle))
			msgs := h.want("turn_finish", "runtime_error")
			if p := payloadOf(t, msgs[1]); p["retryAfterMs"] != 2500.0 || p["statusCode"] != 429.0 {
				t.Fatalf("payload = %v", p)
			}
		})
	}
}

func TestDrainOpencodeDBSanitizesFailedTools(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	h.msg("a1", "assistant", 5, ocStop)
	h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"error","input":{"command":"fetch"},"error":`+
		`{"type":"tool.execution","message":"Request failed\nx-api-key: example-credential\nCookie: first=fixture-first-value; second=fixture-second-value\nresponse body: private-body"}}}`)
	msgs := h.want("tool_call", "tool_result", "turn_finish")

	texts := []string{h.history()}
	for _, m := range msgs[:2] {
		texts = append(texts, m.PayloadJSON)
	}
	for _, text := range texts {
		for _, banned := range []string{"example-credential", "fixture-first-value", "fixture-second-value", "private-body"} {
			if strings.Contains(text, banned) {
				t.Errorf("leaked %q: %s", banned, text)
			}
		}
		if !strings.Contains(text, "Request failed") {
			t.Errorf("diagnostic lost: %s", text)
		}
	}
}

// A header and a multi-line body on the same line must both go, in history and
// in every payload the viewer renders.
func TestDrainOpencodeDBSanitizesMixedHeaderAndBody(t *testing.T) {
	t.Parallel()
	message := func(text string) string {
		b, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	h := newOCHarness(t)
	authErr := `{"type":"provider.auth","status":401,"retryAfterMs":2500,"message":` +
		message(`Request failed, Authorization: Digest username="fixture-user", response="fixture-digest"`) + `}`
	h.msg("a1", "assistant", 5, ocFailed(authErr))
	h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"error","input":{},"error":{"type":"tool.execution","message":`+
		message("Request failed, Authorization: Basic fixture-credential; response body: {\n\"value\": \"fixture-private-body\"\n}")+`}}}`)
	h.msg("i1", "idle", 7, ocIdle("failed", authErr))
	msgs := h.want("tool_call", "tool_result", "turn_finish", "runtime_error")

	for _, text := range []string{h.history(), msgs[0].PayloadJSON, msgs[1].PayloadJSON, msgs[3].PayloadJSON} {
		for _, banned := range []string{"fixture-credential", "fixture-private-body", "fixture-user", "fixture-digest"} {
			if strings.Contains(text, banned) {
				t.Errorf("leaked %q: %s", banned, text)
			}
		}
		if !strings.Contains(text, "Request failed") {
			t.Errorf("diagnostic lost: %s", text)
		}
	}
	p := payloadOf(t, msgs[3])
	if p["message"] != "Request failed, Authorization: [redacted]" || p["name"] != "provider.auth" ||
		p["statusCode"] != 401.0 || p["retryAfterMs"] != 2500.0 {
		t.Errorf("runtime_error payload = %v", p)
	}
}

// Serialized responses and quoted credentials inside the message text must not
// reach history or any payload, while the summary and the typed fields stay.
func TestDrainOpencodeDBSanitizesSerializedMessages(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, message, banned string }{
		{"nested response", `request failed {"response":{"body":{"detail":"fixture-private-body"}}}`, "fixture-private-body"},
		{"quoted password in an object", `request failed {"password":"fixture-word fixture-password-tail"}`, "fixture-password-tail"},
		{"API key list", "request failed\nX-API-Key: fixture-first-key, fixture-second-key", "fixture-second-key"},
		{"quoted password", `request failed password="fixture-word fixture-password-tail"`, "fixture-password-tail"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text, err := json.Marshal(tt.message)
			if err != nil {
				t.Fatal(err)
			}
			errJSON := `{"type":"provider.rate-limit","status":429,"retryAfterMs":2500,"message":` + string(text) + `}`
			h := newOCHarness(t)
			h.msg("a1", "assistant", 5, ocFailed(errJSON))
			h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"error","input":{},"error":`+errJSON+`}}`)
			h.msg("i1", "idle", 7, ocIdle("failed", errJSON))
			msgs := h.want("tool_call", "tool_result", "turn_finish", "runtime_error")
			for _, text := range []string{h.history(), msgs[0].PayloadJSON, msgs[1].PayloadJSON, msgs[3].PayloadJSON} {
				if strings.Contains(text, tt.banned) {
					t.Errorf("leaked %q: %s", tt.banned, text)
				}
				if !strings.Contains(text, "request failed") {
					t.Errorf("diagnostic lost: %s", text)
				}
			}
			p := payloadOf(t, msgs[3])
			if p["name"] != "provider.rate-limit" || p["statusCode"] != 429.0 || p["retryAfterMs"] != 2500.0 {
				t.Errorf("runtime_error payload = %v", p)
			}
		})
	}
}

func TestDrainOpencodeDBCompactionStates(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	h.msg("k0", "compaction", 2, `{"status":"failed","reason":"manual","error":{"type":"compaction.failed","message":"x"}}`)
	h.msg("k1", "compaction", 4, `{"status":"running","reason":"manual","summary":""}`)
	h.want()
	if got := h.capture().ByteOffset; got != 2 {
		t.Fatalf("cursor = %d, want 2 while a compaction runs", got)
	}
	h.msg("k1", "compaction", 4, `{"status":"completed","reason":"manual","summary":"s"}`)
	if p := payloadOf(t, h.want("compaction")[0]); p["type"] != "compaction" || p["auto"] != false {
		t.Fatalf("payload = %v", p)
	}
}

func TestDrainOpencodeDBUnknownTypesAreLoggedOnce(t *testing.T) {
	// Cannot run in parallel: replaces the default logger.
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newOCHarness(t)
	h.msg("x1", "test-new-message", 4, `{}`)
	h.msg("x2", "test-new-message", 5, `{}`)
	h.msg("sw", "agent-switched", 6, `{"agent":"build"}`)
	h.msg("a1", "assistant", 7, ocStop)
	h.part("a1", 0, `{"type":"test-new-item"}`)
	h.part("a1", 1, `{"type":"text","text":"still here"}`)
	h.want("assistant", "turn_finish")
	for _, typ := range []string{"test-new-message", "test-new-item"} {
		if n := strings.Count(buf.String(), "type="+typ); n != 1 {
			t.Errorf("%s logged %d times, want 1:\n%s", typ, n, buf.String())
		}
	}
	if strings.Contains(buf.String(), "agent-switched") {
		t.Errorf("known silent type was logged:\n%s", buf.String())
	}
}

func TestDrainOpencodeDBUnknownItemDoesNotHoldBackTools(t *testing.T) {
	// Cannot run in parallel: replaces the default logger.
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newOCHarness(t)
	h.msg("k1", "compaction", 4, `{"status":"completed","reason":"manual"}`)
	h.msg("a1", "assistant", 5, ocRunning)
	h.part("a1", 0, `{"type":"test-open-item"}`)
	h.part("a1", 1, `{"type":"tool","id":"c1","name":"shell","state":{"status":"completed","input":{},"content":[{"type":"text","text":"ok"}]}}`)
	h.want("compaction", "tool_call", "tool_result")
	if got := h.capture().ByteOffset; got != 4 {
		t.Fatalf("cursor = %d, want 4 while the message is open", got)
	}
	h.msg("a1", "assistant", 5, ocStop)
	h.want("compaction", "tool_call", "tool_result", "turn_finish")
	if n := strings.Count(buf.String(), "type=test-open-item"); n != 1 {
		t.Errorf("unknown item logged %d times, want 1:\n%s", n, buf.String())
	}
}

func TestDrainOpencodeDBTruncatesRenderedToolOutput(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	long := strings.Repeat("x", opencodeMaxResultBytes+100)
	h.msg("a1", "assistant", 5, ocStop)
	h.part("a1", 0, `{"type":"tool","id":"c1","name":"shell","state":{"status":"completed","input":{},"content":[{"type":"text","text":"`+long+`"}]}}`)
	msgs := h.want("tool_call", "tool_result", "turn_finish")
	if !strings.Contains(msgs[1].RenderedText, "[truncated]") {
		t.Error("rendered output was not truncated")
	}
	if payloadOf(t, msgs[1])["output"] != long {
		t.Error("payload output was truncated")
	}
}

// Captures recorded under OpenCode 1.x are inert: no error, no events, no
// change to the row, and no session offered for continuation. Closing their
// window still removes them.
func TestOpencodeLegacyCapturesAreLeftAlone(t *testing.T) {
	t.Parallel()
	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	insertSessionTitled(t, db, "ses", "/work/repo", "corr", 2000)
	insertUser(t, db, "u1", "ses", "hello", 2001)
	for name, path := range map[string]string{
		"v1 sentinel": "opencode-sqlite:1000:/work/repo",
		"v1 resolved": "opencode-session:ses",
		"v2 sentinel": `opencode-sqlite-v2:{"v":2,"correlationID":"corr","cwd":"/work/repo","dbPath":"` + dbPath + `","baselineMs":1}`,
		"v2 resolved": `opencode-session-v2:{"v":2,"sessionID":"ses","dbPath":"` + dbPath + `","correlationID":"corr","baselineMs":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if _, err := store.GetOrCreateConversation(ctx, "card", "t", "d"); err != nil {
				t.Fatal(err)
			}
			if err := store.RegisterCapture(ctx, "@1", "card", path); err != nil {
				t.Fatal(err)
			}
			if err := store.AdvanceOffset(ctx, "@1", 42); err != nil {
				t.Fatal(err)
			}
			before, _ := store.GetCapture(ctx, "@1")
			if !IsOpencodeDBPath(path) {
				t.Error("not recognized as an OpenCode capture")
			}
			if err := DrainOne(ctx, store, before); err != nil {
				t.Errorf("drain: %v", err)
			}
			if after, _ := store.GetCapture(ctx, "@1"); after != before {
				t.Errorf("capture changed: %+v", after)
			}
			if _, total, _ := store.ListMessages(ctx, "card", 0, 10); total != 0 {
				t.Errorf("ingested %d events", total)
			}
			if _, found, err := store.LatestResolvedOpencodeCapture(ctx, "card"); found || err != nil {
				t.Errorf("LatestResolvedOpencodeCapture = (%v, %v), want not found", found, err)
			}
			stopped := false
			if err := FinalizeCapture(ctx, store, "@1", WithStopPipeFunc(func(context.Context, string) error {
				stopped = true
				return nil
			})); err != nil {
				t.Errorf("finalize: %v", err)
			}
			if _, err := store.GetCapture(ctx, "@1"); err != sql.ErrNoRows {
				t.Errorf("capture not removed: %v", err)
			}
			if stopped {
				t.Error("tried to stop a pipe an OpenCode capture does not have")
			}
		})
	}
}

func TestDrainOpencodeDBMissingDBIsGraceful(t *testing.T) {
	t.Parallel()
	h := newOCHarness(t)
	for _, path := range []string{"/no/such/opencode.db", ""} {
		if err := h.store.RegisterCapture(context.Background(), "@1", "card", OpencodeResolvedSessionPath("ses", path)); err != nil {
			t.Fatal(err)
		}
		if msgs := h.drain(); len(msgs) != 0 {
			t.Fatalf("events without a database: %+v", msgs)
		}
	}
}

func TestIsOpencodeDBPathDistinguishesOtherPaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/tmp/x.log", "/home/u/.claude/projects/a/b.jsonl", ""} {
		if IsOpencodeDBPath(path) {
			t.Errorf("IsOpencodeDBPath(%q) = true", path)
		}
	}
}

func TestSanitizeOpencodeErrorMessage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		in     string
		banned []string
		wanted []string
	}{
		{
			name:   "plain message untouched",
			in:     "No endpoints found",
			wanted: []string{"No endpoints found"},
		},
		{
			name:   "authorization header value",
			in:     `authorization: Bearer abcdef0123456789`,
			banned: []string{"abcdef0123456789"},
			wanted: []string{"authorization: [redacted]"},
		},
		{
			name:   "api key assignment",
			in:     `overloaded (api_key=sk-proj-XYZ1234567890abcd)`,
			banned: []string{"sk-proj-XYZ1234567890abcd"},
			wanted: []string{"overloaded", "[redacted]"},
		},
		{
			name:   "jwt token",
			in:     "token rejected: eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abcdEFGH1234",
			banned: []string{"eyJhbGciOiJIUzI1NiJ9"},
			wanted: []string{"[redacted]"},
		},
		{
			name:   "response body dropped",
			in:     `upstream error responseBody: {"secret":"leak-me"}`,
			banned: []string{"leak-me", "secret"},
			wanted: []string{"upstream error", "[redacted]"},
		},
		{
			name:   "basic authorization value",
			in:     "request failed, Authorization: Basic ZXhhbXBsZTpleGFtcGxl",
			banned: []string{"ZXhhbXBsZTpleGFtcGxl"},
			wanted: []string{"request failed", "[redacted]"},
		},
		{
			name:   "cookie header keeps the next line",
			in:     "failed\nSet-Cookie: a=leak-a; Path=/; b=leak-b\nstatus 500",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"failed Set-Cookie: [redacted] status 500"},
		},
		{
			name:   "folded cookie header",
			in:     "failed\r\nCookie: a=leak-a;\r\n b=leak-b\r\nstatus 500",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"Cookie: [redacted] status 500"},
		},
		{
			name:   "quoted cookie key keeps later fields",
			in:     `failed "cookie": "a=leak-a; b=\"leak-b\"", "code": 7`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"cookie: [redacted]", `"code": 7`},
		},
		{
			name:   "cookie list",
			in:     `failed "set-cookie":["a=leak-a","b=leak-b"]`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"set-cookie: [redacted]"},
		},
		{
			name:   "authorization parameters",
			in:     `failed, Authorization: Digest username="leak-a", response="leak-b"`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"Authorization: [redacted]"},
		},
		{
			name:   "quoted response body key",
			in:     `request failed {"response_body": "leak-me"}`,
			banned: []string{"leak-me"},
			wanted: []string{"request failed", "[redacted]"},
		},
		{
			name:   "body marker after a header on the same line",
			in:     "failed, Cookie: a=leak-a; response body: {\n\"v\": \"leak-b\"\n}",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"failed, Cookie: [redacted]"},
		},
		{
			name:   "body marker split across lines",
			in:     "failed\nresponse\nbody: leak-a",
			banned: []string{"leak-a"},
			wanted: []string{"failed [redacted]"},
		},
		{
			name:   "request body dropped",
			in:     `failed {\"requestBody\": {\"v\": \"leak-a\"}}`,
			banned: []string{"leak-a"},
			wanted: []string{"failed", "[redacted]"},
		},
		{
			name:   "nested response body",
			in:     `failed {"response":{"body":{"detail":"leak-a"}}}`,
			banned: []string{"leak-a"},
			wanted: []string{"failed [redacted]"},
		},
		{
			name:   "object under an unknown key",
			in:     "failed: [{\n  \"data\": {\"detail\": \"leak-a\"}}]",
			banned: []string{"leak-a"},
			wanted: []string{"failed: [ [redacted]"},
		},
		{
			name:   "escaped object",
			in:     `failed "{\n  \"data\": \"leak-a\"}"`,
			banned: []string{"leak-a"},
			wanted: []string{"failed"},
		},
		{
			name:   "object with bare keys",
			in:     "failed { response: { data: 'leak-a' } }",
			banned: []string{"leak-a"},
			wanted: []string{"failed [redacted]"},
		},
		{
			name:   "body property",
			in:     "failed, response.body = leak-a",
			banned: []string{"leak-a"},
			wanted: []string{"failed, [redacted]"},
		},
		{
			name:   "raw HTTP response",
			in:     "failed\nHTTP/1.1 500 Internal Server Error\r\nX-Id: 1\r\n\r\nleak-a",
			banned: []string{"leak-a"},
			wanted: []string{"failed [redacted]"},
		},
		{
			name:   "braces in prose are kept",
			in:     "unexpected token } after {name} in {}",
			wanted: []string{"unexpected token } after {name} in {}"},
		},
		{
			name:   "quoted password with spaces",
			in:     `failed "password":"leak-a leak-b" on host`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"password: [redacted] on host"},
		},
		{
			name:   "quoted password with escaped quotes",
			in:     `failed password="leak-a \" leak-b" on host`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"password: [redacted] on host"},
		},
		{
			name:   "single-quoted secret with a prefixed name",
			in:     `failed client_secret='leak-a, leak-b' on host`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"client_secret: [redacted] on host"},
		},
		{
			name:   "escaped quoting",
			in:     `failed \"password\":\"leak-a leak-b\"`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"password: [redacted]"},
		},
		{
			name:   "unterminated quoted password",
			in:     "failed password=\"leak-a\nleak-b",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"password: [redacted]"},
		},
		{
			name:   "API key list ends with its line",
			in:     "failed\nX-API-Key: leak-a, leak-b\n leak-c\nstatus: 401",
			banned: []string{"leak-a", "leak-b", "leak-c"},
			wanted: []string{"failed X-API-Key: [redacted] status: 401"},
		},
		{
			name:   "quoted API key list",
			in:     "failed X-API-Key: \"leak-a\", \"leak-b\"\nstatus: 401",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"failed X-API-Key: [redacted] status: 401"},
		},
		{
			name:   "API key array",
			in:     "failed \"x-api-key\": [\n\"leak-a\",\n\"leak-b\"\n]\nstatus: 401",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"x-api-key: [redacted] status: 401"},
		},
		{
			name:   "API key header with equals sign",
			in:     "failed x-goog-api-key=leak-a, leak-b",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"failed x-goog-api-key: [redacted]"},
		},
		{
			name:   "other token and key headers",
			in:     "failed\nX-Amz-Security-Token: leak-a, leak-b\nOcp-Apim-Subscription-Key: leak-c, leak-d",
			banned: []string{"leak-a", "leak-b", "leak-c", "leak-d"},
			wanted: []string{"X-Amz-Security-Token: [redacted] Ocp-Apim-Subscription-Key: [redacted]"},
		},
		{
			name:   "header value on the next line",
			in:     "failed\nX-API-Key:\nleak-a, leak-b",
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"failed X-API-Key: [redacted]"},
		},
		{
			name:   "quoted JSON API key keeps later fields",
			in:     `failed "x-api-key": "leak-a, leak-b", "code": 7`,
			banned: []string{"leak-a", "leak-b"},
			wanted: []string{"x-api-key: [redacted]", `"code": 7`},
		},
		{
			name:   "single field keeps the rest of the line",
			in:     "failed api_key=leak-a status 401",
			banned: []string{"leak-a"},
			wanted: []string{"api_key: [redacted] status 401"},
		},
		{
			name:   "multiline collapsed",
			in:     "line one\nline two",
			banned: []string{"\n"},
			wanted: []string{"line one line two"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeOpencodeErrorMessage(tc.in)
			for _, b := range tc.banned {
				if strings.Contains(got, b) {
					t.Fatalf("sanitized %q leaked %q: %q", tc.in, b, got)
				}
			}
			for _, w := range tc.wanted {
				if !strings.Contains(got, w) {
					t.Fatalf("sanitized %q missing %q: %q", tc.in, w, got)
				}
			}
		})
	}
}

func TestSanitizeOpencodeErrorMessageTruncates(t *testing.T) {
	t.Parallel()

	got := sanitizeOpencodeErrorMessage(strings.Repeat("a", opencodeMaxErrorRenderBytes+100))
	if !strings.Contains(got, "[truncated]") {
		t.Fatalf("long message not truncated: len=%d", len(got))
	}
}
