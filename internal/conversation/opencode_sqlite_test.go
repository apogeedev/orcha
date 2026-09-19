package conversation

import (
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

// withOpencodeDB redirects the opencode DB path to a temp file for the
// duration of the test. Cannot be run in parallel.
func withOpencodeDB(t *testing.T, dbPath string) {
	t.Helper()
	prev := opencodeDBOverride
	opencodeDBOverride = dbPath
	t.Cleanup(func() { opencodeDBOverride = prev })
}

// newOpencodeTestDB creates a temporary SQLite database with the opencode
// schema and returns the path. The caller must clean up via t.TempDir.
func newOpencodeTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/opencode.db"

	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			project_id TEXT NOT NULL DEFAULT '',
			slug TEXT NOT NULL DEFAULT '',
			directory TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			version TEXT NOT NULL DEFAULT '',
			agent TEXT NOT NULL DEFAULT '',
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL,
			data TEXT NOT NULL
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			message_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL,
			data TEXT NOT NULL
		);
		CREATE TABLE todo (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			priority TEXT NOT NULL DEFAULT '',
			position INTEGER NOT NULL DEFAULT 0,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		);
	`)
	if err != nil {
		t.Fatalf("create schema: %v", err)
	}
	return path, db
}

func insertSession(t *testing.T, db *sql.DB, id, directory, version string, createdMs int64) {
	t.Helper()
	insertSessionWithAgent(t, db, id, directory, version, "", createdMs)
}

func insertSessionWithAgent(t *testing.T, db *sql.DB, id, directory, version, agent string, createdMs int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO session (id, directory, version, agent, time_created, time_updated)
		VALUES (?, ?, ?, ?, ?, ?)`, id, directory, version, agent, createdMs, createdMs)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
}

func insertTodo(t *testing.T, db *sql.DB, id, sessionID, content, status, priority string, position int, createdMs int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO todo (id, session_id, content, status, priority, position, time_created, time_updated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, sessionID, content, status, priority, position, createdMs, createdMs)
	if err != nil {
		t.Fatalf("insert todo: %v", err)
	}
}

func insertMessage(t *testing.T, db *sql.DB, id, sessionID, role string, createdMs int64) {
	t.Helper()
	data := fmt.Sprintf(`{"role":%q}`, role)
	_, err := db.Exec(`INSERT INTO message (id, session_id, time_created, time_updated, data)
		VALUES (?, ?, ?, ?, ?)`, id, sessionID, createdMs, createdMs, data)
	if err != nil {
		t.Fatalf("insert message: %v", err)
	}
}

func insertPart(t *testing.T, db *sql.DB, id, messageID, sessionID, partJSON string, createdMs int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data)
		VALUES (?, ?, ?, ?, ?, ?)`, id, messageID, sessionID, createdMs, createdMs, partJSON)
	if err != nil {
		t.Fatalf("insert part: %v", err)
	}
}

// --- Sentinel round-trip ---

func TestOpencodeDBSentinelRoundTrip(t *testing.T) {
	t.Parallel()

	cwd := "/Users/me/work/orcha"
	baseline := time.Now().UTC().Truncate(time.Millisecond)
	sentinel := OpencodeDBSentinel(cwd, baseline)

	if !IsOpencodeDBPath(sentinel) {
		t.Fatalf("IsOpencodeDBPath(%q) = false, want true", sentinel)
	}

	gotCwd, gotBaseline, ok := ParseOpencodeDBSentinel(sentinel)
	if !ok {
		t.Fatalf("ParseOpencodeDBSentinel(%q) ok=false", sentinel)
	}
	if gotCwd != cwd {
		t.Fatalf("cwd = %q, want %q", gotCwd, cwd)
	}
	if !gotBaseline.Equal(baseline) {
		t.Fatalf("baseline = %v, want %v", gotBaseline, baseline)
	}
}

func TestOpencodeSessionPathIsDetected(t *testing.T) {
	t.Parallel()

	path := opencodeSessionPrefix + "ses_abc123"
	if !IsOpencodeDBPath(path) {
		t.Fatalf("IsOpencodeDBPath(%q) = false for resolved path", path)
	}
}

func TestParseSentinelRejectsNonSentinel(t *testing.T) {
	t.Parallel()

	_, _, ok := ParseOpencodeDBSentinel("/some/file.jsonl")
	if ok {
		t.Fatalf("expected ok=false for non-sentinel path")
	}
}

// --- Discovery ---

func TestDiscoverOpencodeSessionMatchesByDirectoryAndBaseline(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	baselineMs := baseline.UnixMilli()
	cwd := "/work/orcha"

	insertSession(t, db, "ses_match", cwd, "1.14.48", baselineMs+100)
	insertSession(t, db, "ses_old", cwd, "1.14.48", baselineMs-5000) // before baseline

	ctx := context.Background()
	meta := OpencodeCaptureMeta{Version: 1, Cwd: cwd, BaselineMs: baselineMs}
	got, err := discoverOpencodeSessionFromMeta(ctx, dbPath, meta)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if got != "ses_match" {
		t.Fatalf("got %q, want ses_match", got)
	}
}

func TestDiscoverOpencodeSessionNoMatch(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	ctx := context.Background()
	meta := OpencodeCaptureMeta{Version: 1, Cwd: "/no/match", BaselineMs: time.Now().UnixMilli()}
	got, err := discoverOpencodeSessionFromMeta(ctx, dbPath, meta)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
}

// Legacy sentinels have no correlation ID, so two sessions in the same cwd at
// or after the baseline are ambiguous: discovery must refuse to pick one
// rather than binding the arbitrary earliest candidate.
func TestDiscoverOpencodeSessionLegacyAmbiguityIsReported(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/multi"
	insertSession(t, db, "ses_later", cwd, "1.14.48", ms+500)
	insertSession(t, db, "ses_earlier", cwd, "1.14.48", ms+100)

	ctx := context.Background()
	meta := OpencodeCaptureMeta{Version: 1, Cwd: cwd, BaselineMs: ms}
	got, err := discoverOpencodeSessionFromMeta(ctx, dbPath, meta)
	if err == nil {
		t.Fatalf("expected ambiguity error, got session %q", got)
	}
	if !strings.Contains(err.Error(), "ses_earlier") || !strings.Contains(err.Error(), "ses_later") {
		t.Fatalf("diagnostic should name both candidates: %v", err)
	}
}

// testPartSource builds an opencodePartSource for direct opencodePartToEvents
// calls in tests.
func testPartSource(partID string) opencodePartSource {
	return opencodePartSource{
		PartID:    partID,
		MessageID: "msg_test",
		SessionID: "ses_test",
		Ts:        time.Now().UTC(),
	}
}

// --- Part parsing ---

func TestOpencodePartToEventsTextUser(t *testing.T) {
	t.Parallel()

	partData := `{"type":"text","text":"hello world"}`
	msgData := `{"role":"user"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 1 {
		t.Fatalf("len(evs) = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Role != "user" {
		t.Fatalf("Role = %q, want user", ev.Role)
	}
	if !strings.Contains(ev.RenderedText, "USER: hello world") {
		t.Fatalf("RenderedText = %q, want USER: hello world", ev.RenderedText)
	}
}

func TestOpencodePartToEventsTextAssistant(t *testing.T) {
	t.Parallel()

	partData := `{"type":"text","text":"done"}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 1 {
		t.Fatalf("len(evs) = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Role != "assistant" {
		t.Fatalf("Role = %q, want assistant", ev.Role)
	}
	if !strings.Contains(ev.RenderedText, "ASSISTANT: done") {
		t.Fatalf("RenderedText = %q", ev.RenderedText)
	}
}

func TestOpencodePartToEventsReasoning(t *testing.T) {
	t.Parallel()

	partData := `{"type":"reasoning","text":"let me think"}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 1 {
		t.Fatalf("len(evs) = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Role != "reasoning" {
		t.Fatalf("Role = %q, want reasoning", ev.Role)
	}
	if !strings.Contains(ev.RenderedText, "THINKING: let me think") {
		t.Fatalf("RenderedText = %q", ev.RenderedText)
	}
}

func TestOpencodePartToEventsToolCompleted(t *testing.T) {
	t.Parallel()

	partData := `{"type":"tool","tool":"bash","callID":"call_abc",` +
		`"state":{"status":"completed","input":{"command":"ls /tmp"},"output":"file.txt\n"}}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 2 {
		t.Fatalf("len(evs) = %d, want 2 (call + result)", len(evs))
	}
	call, result := evs[0], evs[1]
	if call.Role != "tool_call" {
		t.Fatalf("evs[0].Role = %q, want tool_call", call.Role)
	}
	if call.ToolName != "bash" {
		t.Fatalf("evs[0].ToolName = %q, want bash", call.ToolName)
	}
	if call.ToolCallID != "call_abc" {
		t.Fatalf("evs[0].ToolCallID = %q, want call_abc", call.ToolCallID)
	}
	if !strings.Contains(call.RenderedText, "TOOL[bash]") {
		t.Fatalf("call.RenderedText = %q", call.RenderedText)
	}
	if result.Role != "tool_result" {
		t.Fatalf("evs[1].Role = %q, want tool_result", result.Role)
	}
	if result.ToolCallID != "call_abc" {
		t.Fatalf("evs[1].ToolCallID = %q, want call_abc", result.ToolCallID)
	}
	if !strings.Contains(result.RenderedText, "RESULT:") {
		t.Fatalf("result.RenderedText = %q", result.RenderedText)
	}
	if !strings.Contains(result.RenderedText, "file.txt") {
		t.Fatalf("result.RenderedText missing output: %q", result.RenderedText)
	}
}

// TestOpencodePartIsNonTerminalTool verifies the helper used by the drain loop
// to stop the cursor before mutable tool rows.
func TestOpencodePartIsNonTerminalTool(t *testing.T) {
	t.Parallel()

	cases := []struct {
		partData string
		want     bool
	}{
		{`{"type":"tool","tool":"bash","state":{"status":"running"}}`, true},
		{`{"type":"tool","tool":"bash","state":{"status":"pending"}}`, true},
		{`{"type":"tool","tool":"bash","state":{"status":"completed"}}`, false},
		{`{"type":"tool","tool":"bash","state":{"status":"error"}}`, false},
		{`{"type":"text","text":"hi"}`, false},
		{`{"type":"reasoning","text":"think"}`, false},
		{`{"type":"step-start"}`, false},
	}
	for _, tc := range cases {
		got := opencodePartIsNonTerminalTool(tc.partData)
		if got != tc.want {
			t.Errorf("opencodePartIsNonTerminalTool(%q) = %v, want %v", tc.partData, got, tc.want)
		}
	}
}

func TestOpencodePartToEventsToolError(t *testing.T) {
	t.Parallel()

	partData := `{"type":"tool","tool":"bash","callID":"call_err",` +
		`"state":{"status":"error","input":{"command":"false"},"output":"exit 1"}}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 2 {
		t.Fatalf("len(evs) = %d, want 2 (call + result for error status)", len(evs))
	}
	if evs[1].Role != "tool_result" {
		t.Fatalf("evs[1].Role = %q, want tool_result", evs[1].Role)
	}
}

func TestOpencodePartToEventsStepStartSkipped(t *testing.T) {
	t.Parallel()

	partData := `{"type":"step-start","snapshot":"abc123"}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 0 {
		t.Fatalf("step-start should produce no events, got %d", len(evs))
	}
}

func TestOpencodePartToEventsStepFinishEmitsTurnFinish(t *testing.T) {
	t.Parallel()

	partData := `{"type":"step-finish","reason":"stop","tokens":{"total":100}}`
	msgData := `{"role":"assistant"}`
	src := testPartSource("prt_test")
	evs := opencodePartToEvents(partData, msgData, src)
	if len(evs) != 1 {
		t.Fatalf("len(evs) = %d, want 1 turn_finish event", len(evs))
	}
	ev := evs[0]
	if ev.Role != RoleTurnFinish {
		t.Fatalf("Role = %q, want %q", ev.Role, RoleTurnFinish)
	}
	if ev.RenderedText != "" {
		t.Fatalf("RenderedText = %q, want empty", ev.RenderedText)
	}
	wantSourceID := src.sourceID("")
	if ev.SourceID != wantSourceID {
		t.Fatalf("SourceID = %q, want %q", ev.SourceID, wantSourceID)
	}
	var payload struct {
		Type      string `json:"type"`
		Reason    string `json:"reason"`
		MessageID string `json:"messageID"`
		SessionID string `json:"sessionID"`
	}
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Type != "turn_finish" || payload.Reason != "stop" || payload.MessageID != src.MessageID || payload.SessionID != src.SessionID {
		t.Fatalf("payload = %+v, want reason=stop messageID=%q sessionID=%q", payload, src.MessageID, src.SessionID)
	}
}

func TestOpencodePartToEventsEmptyTextSkipped(t *testing.T) {
	t.Parallel()

	partData := `{"type":"text","text":""}`
	msgData := `{"role":"user"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 0 {
		t.Fatalf("empty text part should produce no events, got %d", len(evs))
	}
}

func TestOpencodeToolResultTruncation(t *testing.T) {
	t.Parallel()

	bigOutput := strings.Repeat("X", opencodeMaxResultBytes+100)
	partData := fmt.Sprintf(
		`{"type":"tool","tool":"bash","callID":"c1","state":{"status":"completed","input":{},"output":%s}}`,
		jsonString(bigOutput),
	)
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 2 {
		t.Fatalf("len(evs) = %d, want 2", len(evs))
	}
	result := evs[1]
	if !strings.Contains(result.RenderedText, "[truncated]") {
		t.Fatalf("expected truncation marker in %q", result.RenderedText[:200])
	}
}

// --- Full drain integration ---

func TestDrainOpencodeDBResolvesSentinelAndTailsParts(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	baselineMs := baseline.UnixMilli()
	cwd := "/work/orcha-drain"
	sessID := "ses_drain1"
	insertSession(t, odb, sessID, cwd, "1.14.48", baselineMs+50)

	msgID := "msg_1"
	insertMessage(t, odb, msgID, sessID, "user", baselineMs+100)
	insertPart(t, odb, "prt_1", msgID, sessID, `{"type":"text","text":"claim orcha-jl5t"}`, baselineMs+101)

	ctx := context.Background()
	cardID := "orcha-oc-1"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "title", "desc"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	sentinel := OpencodeDBSentinel(cwd, baseline)
	if err := store.RegisterCapture(ctx, "@oc1", cardID, sentinel); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, err := store.GetCapture(ctx, "@oc1")
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("DrainOpencodeDB: %v", err)
	}

	cap2, err := store.GetCapture(ctx, "@oc1")
	if err != nil {
		t.Fatalf("GetCapture post-drain: %v", err)
	}
	wantLogPath := opencodeSessionPrefix + sessID
	if cap2.LogfilePath != wantLogPath {
		t.Fatalf("logfile_path = %q, want %q", cap2.LogfilePath, wantLogPath)
	}
	if cap2.ByteOffset == 0 {
		t.Fatalf("byte_offset did not advance after first drain")
	}

	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "SESSION: opencode") {
		t.Fatalf("missing SESSION line: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "USER: claim orcha-jl5t") {
		t.Fatalf("missing USER line: %q", conv.RawHistory)
	}
}

func TestDrainOpencodeDBNoDuplicatesOnSecondTick(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/dup-test"
	sessID := "ses_dup"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)

	msgID := "msg_dup"
	insertMessage(t, odb, msgID, sessID, "assistant", ms+20)
	insertPart(t, odb, "prt_a", msgID, sessID, `{"type":"text","text":"first"}`, ms+21)

	ctx := context.Background()
	cardID := "orcha-oc-dup"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@dup", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, _ := store.GetCapture(ctx, "@dup")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("first drain: %v", err)
	}

	// Insert a new part, then drain again.
	insertPart(t, odb, "prt_b", msgID, sessID, `{"type":"text","text":"second"}`, ms+30)

	cap2, _ := store.GetCapture(ctx, "@dup")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("second drain: %v", err)
	}

	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if strings.Count(conv.RawHistory, "ASSISTANT: first") != 1 {
		t.Fatalf("first part duplicated: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "ASSISTANT: second") {
		t.Fatalf("second part missing: %q", conv.RawHistory)
	}
}

func TestDrainOpencodeDBNoSessionYet(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	ctx := context.Background()
	cardID := "orcha-oc-nosess"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@nosess", cardID,
		OpencodeDBSentinel("/no/such/cwd", time.Now())); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, _ := store.GetCapture(ctx, "@nosess")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("DrainOpencodeDB with missing session should not error: %v", err)
	}

	cap2, _ := store.GetCapture(ctx, "@nosess")
	// Sentinel must remain unresolved.
	if !strings.HasPrefix(cap2.LogfilePath, opencodeDBSentinelPrefix) {
		t.Fatalf("sentinel resolved despite missing session: %q", cap2.LogfilePath)
	}
}

func TestDrainOpencodeDBPopulatesMessagesTable(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/msgs"
	sessID := "ses_msgs"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)

	uMsgID := "msg_u"
	aMsgID := "msg_a"
	insertMessage(t, odb, uMsgID, sessID, "user", ms+20)
	insertMessage(t, odb, aMsgID, sessID, "assistant", ms+30)

	insertPart(t, odb, "prt_u1", uMsgID, sessID, `{"type":"text","text":"do it"}`, ms+21)
	insertPart(t, odb, "prt_r1", aMsgID, sessID, `{"type":"reasoning","text":"thinking"}`, ms+31)
	insertPart(t, odb, "prt_t1", aMsgID, sessID,
		`{"type":"tool","tool":"bash","callID":"c1","state":{"status":"completed","input":{"command":"ls"},"output":"ok"}}`,
		ms+32)

	ctx := context.Background()
	cardID := "orcha-oc-msgs"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@msgs", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, _ := store.GetCapture(ctx, "@msgs")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("DrainOpencodeDB: %v", err)
	}

	msgs, total, err := store.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// session_meta + user_text + reasoning + tool_call + tool_result = 5
	if total != 5 {
		t.Fatalf("total = %d, want 5; msgs=%+v", total, msgs)
	}
	if msgs[0].Role != "session_meta" {
		t.Fatalf("msgs[0].Role = %q, want session_meta", msgs[0].Role)
	}
	if msgs[1].Role != "user" {
		t.Fatalf("msgs[1].Role = %q, want user", msgs[1].Role)
	}
	if msgs[2].Role != "reasoning" {
		t.Fatalf("msgs[2].Role = %q, want reasoning", msgs[2].Role)
	}
	if msgs[3].Role != "tool_call" || msgs[3].ToolName != "bash" {
		t.Fatalf("msgs[3]: role=%q tool_name=%q, want tool_call/bash", msgs[3].Role, msgs[3].ToolName)
	}
	if msgs[4].Role != "tool_result" || msgs[4].ToolName != "bash" {
		t.Fatalf("msgs[4]: role=%q tool_name=%q, want tool_result/bash", msgs[4].Role, msgs[4].ToolName)
	}

	// raw_history dual-write check.
	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: do it") {
		t.Fatalf("raw_history missing USER: do it: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "TOOL[bash]") {
		t.Fatalf("raw_history missing TOOL[bash]: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "THINKING:") {
		t.Fatalf("raw_history missing THINKING: %q", conv.RawHistory)
	}
}

func TestDrainOpencodeDBDispatchedViaIngest(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/dispatch"
	sessID := "ses_dispatch"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)
	msgID := "msg_d"
	insertMessage(t, odb, msgID, sessID, "user", ms+20)
	insertPart(t, odb, "prt_d1", msgID, sessID, `{"type":"text","text":"hello"}`, ms+21)

	ctx := context.Background()
	cardID := "orcha-oc-dispatch"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@disp", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, _ := store.GetCapture(ctx, "@disp")
	// DrainOne must dispatch to DrainOpencodeDB.
	if err := DrainOne(ctx, store, cap1); err != nil {
		t.Fatalf("DrainOne: %v", err)
	}

	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !strings.Contains(conv.RawHistory, "USER: hello") {
		t.Fatalf("DrainOne did not delegate to opencode path: %q", conv.RawHistory)
	}
}

func TestReaperSkipsPipeStopForOpencode(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	ctx := context.Background()
	cardID := "orcha-oc-reap"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	// Register a resolved session path to skip discovery.
	if err := store.RegisterCapture(ctx, "@reap", cardID, opencodeSessionPrefix+"ses_gone"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	stopCalled := false
	if err := OnWindowClosed(ctx, store, "@reap", WithStopPipeFunc(func(_ context.Context, _ string) error {
		stopCalled = true
		return nil
	})); err != nil {
		// Drain may fail because no real DB row for ses_gone; ignore non-fatal path.
		if !strings.Contains(err.Error(), "busy_timeout") {
			t.Logf("OnWindowClosed non-fatal: %v", err)
		}
	}

	if stopCalled {
		t.Fatalf("StopPipe should not be called for opencode captures")
	}

	// Temporary file must NOT have been removed (there is none for opencode).
	// The capture row itself should be gone.
	caps, _ := store.ListCaptures(ctx)
	for _, c := range caps {
		if c.WindowID == "@reap" {
			t.Fatalf("capture row not deleted after reap")
		}
	}
}

// TestOpencodeSessionMissingDBNoError verifies that a missing opencode DB
// returns a nil error (the agent may not have written its first session yet).
func TestOpencodeSessionMissingDBNoError(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	withOpencodeDB(t, "/no/such/opencode.db")

	ctx := context.Background()
	meta := OpencodeCaptureMeta{Version: 1, Cwd: "/work", BaselineMs: time.Now().UnixMilli()}
	got, err := discoverOpencodeSessionFromMeta(ctx, "/no/such/opencode.db", meta)
	if err != nil {
		t.Fatalf("expected nil error for missing DB, got: %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty session ID, got %q", got)
	}
}

// TestIsOpencodeDBPathDistinguishesOtherPaths asserts that IsOpencodeDBPath
// returns false for Claude, Codex, and pipe-pane log paths.
func TestIsOpencodeDBPathDistinguishesOtherPaths(t *testing.T) {
	t.Parallel()

	paths := []string{
		"claude-jsonl:1234:/work",
		"/home/user/.claude/projects/-work-/abc.jsonl",
		"codex-rollout:1234:/work",
		"/home/user/.codex/sessions/2026/05/14/rollout-foo.jsonl",
		"/tmp/orcha/.orcha/conversation_history/logs/at42.log",
	}
	for _, p := range paths {
		if IsOpencodeDBPath(p) {
			t.Errorf("IsOpencodeDBPath(%q) = true, want false", p)
		}
	}
}

func TestOpencodeSessionMissingDBDrainNoError(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	withOpencodeDB(t, "/no/such/path/opencode.db")

	ctx := context.Background()
	cardID := "orcha-oc-nodb"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@nodb", cardID, OpencodeDBSentinel("/work", time.Now())); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	cap1, _ := store.GetCapture(ctx, "@nodb")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("DrainOpencodeDB with no DB should not error: %v", err)
	}
}

func TestOpencodeToolCallAndResultHaveStableToolName(t *testing.T) {
	t.Parallel()

	partData := `{"type":"tool","tool":"exec_command","callID":"cid1","state":{"status":"completed","input":{"command":"bd show x"},"output":"result text"}}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_test"))
	if len(evs) != 2 {
		t.Fatalf("len(evs) = %d, want 2", len(evs))
	}
	for i, ev := range evs {
		if ev.ToolName != "exec_command" {
			t.Errorf("evs[%d].ToolName = %q, want exec_command", i, ev.ToolName)
		}
		if ev.ToolCallID != "cid1" {
			t.Errorf("evs[%d].ToolCallID = %q, want cid1", i, ev.ToolCallID)
		}
	}
}

// TestDrainOpencodeDBNoDoubleSessionMeta verifies that session_meta is emitted
// exactly once even when the cursor stays at 0 across multiple ticks because a
// non-terminal tool row blocks cursor advancement.
func TestDrainOpencodeDBNoDoubleSessionMeta(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/no-dup-sm"
	sessID := "ses_ndsm"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)
	msgID := "msg_ndsm"
	insertMessage(t, odb, msgID, sessID, "assistant", ms+20)
	insertPart(t, odb, "prt_ndsm1", msgID, sessID,
		`{"type":"tool","tool":"bash","callID":"c_ndsm","state":{"status":"running","input":{},"output":""}}`,
		ms+21)

	ctx := context.Background()
	cardID := "orcha-oc-ndsm"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@ndsm", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Tick 1: session_meta emitted, running tool blocked → cursor moves to -1.
	cap1, _ := store.GetCapture(ctx, "@ndsm")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	// Tick 2: still running — session_meta must NOT be emitted again.
	cap2, _ := store.GetCapture(ctx, "@ndsm")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("tick 2: %v", err)
	}

	msgs, _, _ := store.ListMessages(ctx, cardID, 0, 100)
	var sessionMetaCount int
	for _, m := range msgs {
		if m.Role == "session_meta" {
			sessionMetaCount++
		}
	}
	if sessionMetaCount != 1 {
		t.Fatalf("session_meta count = %d, want exactly 1", sessionMetaCount)
	}
	conv, _ := store.GetConversation(ctx, cardID)
	if strings.Count(conv.RawHistory, "SESSION:") != 1 {
		t.Fatalf("SESSION line in raw_history count = %d, want 1: %q",
			strings.Count(conv.RawHistory, "SESSION:"), conv.RawHistory)
	}
}

// TestDrainOpencodeDBRunningToolBecomesCompleted is the regression test for
// the mutable-row problem: a tool part inserted as "running" must not cause the
// cursor to advance past it before the tool finishes. After opencode updates the
// same row to "completed", the next drain tick must emit exactly one tool_call
// and one tool_result with no duplicates.
func TestDrainOpencodeDBRunningToolBecomesCompleted(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/running-tool"
	sessID := "ses_rt"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)

	msgID := "msg_rt"
	insertMessage(t, odb, msgID, sessID, "assistant", ms+20)

	// Insert the tool part in "running" state.
	runningPart := `{"type":"tool","tool":"bash","callID":"call_rt1","state":{"status":"running","input":{"command":"sleep 10"},"output":""}}`
	insertPart(t, odb, "prt_rt1", msgID, sessID, runningPart, ms+21)

	ctx := context.Background()
	cardID := "orcha-oc-rt"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@rt", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Tick 1: running tool — cursor must NOT advance past it, nothing emitted.
	cap1, _ := store.GetCapture(ctx, "@rt")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("tick 1 drain: %v", err)
	}

	cap2, _ := store.GetCapture(ctx, "@rt")
	// Cursor must still be 0 (nothing committed) even after session_meta prefix logic.
	// The session is discovered so logfile_path is now the session path, but
	// byte_offset must be 0 because the only part was non-terminal.
	resolvedPath := opencodeSessionPrefix + sessID
	if cap2.LogfilePath != resolvedPath {
		t.Fatalf("logfile_path = %q, want %q", cap2.LogfilePath, resolvedPath)
	}

	msgs1, total1, _ := store.ListMessages(ctx, cardID, 0, 100)
	// Only session_meta should be present (cursor=0 → session_meta emitted on first tick).
	// The running tool row is not emitted.
	for _, m := range msgs1 {
		if m.Role == "tool_call" || m.Role == "tool_result" {
			t.Fatalf("tick 1 emitted tool event despite running status: role=%q total=%d msgs=%+v", m.Role, total1, msgs1)
		}
	}

	// Now opencode "updates" the part to completed.
	completedPart := `{"type":"tool","tool":"bash","callID":"call_rt1","state":{"status":"completed","input":{"command":"sleep 10"},"output":"done"}}`
	if _, err := odb.Exec(`UPDATE part SET data = ?, time_updated = ? WHERE id = ?`,
		completedPart, ms+5000, "prt_rt1"); err != nil {
		t.Fatalf("update part: %v", err)
	}

	// Tick 2: completed tool — must emit tool_call + tool_result, cursor advances.
	cap3, _ := store.GetCapture(ctx, "@rt")
	if err := DrainOpencodeDB(ctx, store, cap3); err != nil {
		t.Fatalf("tick 2 drain: %v", err)
	}

	msgs2, total2, err := store.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}

	var toolCallCount, toolResultCount int
	for _, m := range msgs2 {
		if m.Role == "tool_call" {
			toolCallCount++
		}
		if m.Role == "tool_result" {
			toolResultCount++
		}
	}
	if toolCallCount != 1 {
		t.Fatalf("tool_call count = %d, want 1 (no duplicate); total=%d msgs=%+v", toolCallCount, total2, msgs2)
	}
	if toolResultCount != 1 {
		t.Fatalf("tool_result count = %d, want 1; total=%d msgs=%+v", toolResultCount, total2, msgs2)
	}

	// Cursor must have advanced past the part row.
	cap4, _ := store.GetCapture(ctx, "@rt")
	if cap4.ByteOffset == 0 {
		t.Fatalf("byte_offset did not advance after tick 2")
	}

	// Tick 3: no new rows — nothing changes.
	if err := DrainOpencodeDB(ctx, store, cap4); err != nil {
		t.Fatalf("tick 3 drain: %v", err)
	}
	_, total3, _ := store.ListMessages(ctx, cardID, 0, 100)
	if total3 != total2 {
		t.Fatalf("tick 3 added rows: total went from %d to %d", total2, total3)
	}
}

// TestDrainOpencodeDBRunningToolBlocksLaterRows verifies that rows written
// after a running tool part are also withheld until the tool completes, because
// their rowids are beyond the stalled cursor.
func TestDrainOpencodeDBRunningToolBlocksLaterRows(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/block-later"
	sessID := "ses_bl"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)

	aMsgID := "msg_bl_a"
	insertMessage(t, odb, aMsgID, sessID, "assistant", ms+20)

	// text → running tool → text (later rows)
	insertPart(t, odb, "prt_bl_text1", aMsgID, sessID, `{"type":"text","text":"before"}`, ms+21)
	runningPart := `{"type":"tool","tool":"bash","callID":"c_bl","state":{"status":"running","input":{"command":"ls"},"output":""}}`
	insertPart(t, odb, "prt_bl_tool", aMsgID, sessID, runningPart, ms+22)
	insertPart(t, odb, "prt_bl_text2", aMsgID, sessID, `{"type":"text","text":"after"}`, ms+23)

	ctx := context.Background()
	cardID := "orcha-oc-bl"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@bl", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Tick 1: "before" text emitted, cursor stops at running tool.
	cap1, _ := store.GetCapture(ctx, "@bl")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	conv1, _ := store.GetConversation(ctx, cardID)
	if !strings.Contains(conv1.RawHistory, "ASSISTANT: before") {
		t.Fatalf("tick 1 missing 'before' text: %q", conv1.RawHistory)
	}
	if strings.Contains(conv1.RawHistory, "ASSISTANT: after") {
		t.Fatalf("tick 1 leaked 'after' text past running tool: %q", conv1.RawHistory)
	}

	// Update tool to completed.
	completedPart := `{"type":"tool","tool":"bash","callID":"c_bl","state":{"status":"completed","input":{"command":"ls"},"output":"file.txt"}}`
	if _, err := odb.Exec(`UPDATE part SET data = ?, time_updated = ? WHERE id = ?`,
		completedPart, ms+9000, "prt_bl_tool"); err != nil {
		t.Fatalf("update part: %v", err)
	}

	// Tick 2: completed tool + "after" text.
	cap2, _ := store.GetCapture(ctx, "@bl")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	conv2, _ := store.GetConversation(ctx, cardID)
	if !strings.Contains(conv2.RawHistory, "TOOL[bash]") {
		t.Fatalf("tick 2 missing TOOL[bash]: %q", conv2.RawHistory)
	}
	if !strings.Contains(conv2.RawHistory, "RESULT:") {
		t.Fatalf("tick 2 missing RESULT: %q", conv2.RawHistory)
	}
	if !strings.Contains(conv2.RawHistory, "ASSISTANT: after") {
		t.Fatalf("tick 2 missing 'after' text: %q", conv2.RawHistory)
	}
	if strings.Count(conv2.RawHistory, "ASSISTANT: before") != 1 {
		t.Fatalf("'before' duplicated: %q", conv2.RawHistory)
	}
}

// os.ErrNotExist behavior: when the DB file is missing, sql.Open with
// mode=ro returns an error on first query, not on Open. Verify DrainOpencodeDB
// handles that gracefully.
func TestDrainOpencodeDBMissingDBIsGraceful(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	withOpencodeDB(t, root+"/nonexistent.db")

	ctx := context.Background()
	cardID := "orcha-oc-missingdb"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@mdb", cardID, opencodeSessionPrefix+"ses_fake"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	cap1, _ := store.GetCapture(ctx, "@mdb")
	// Should not panic; may error or silently no-op.
	// We accept any outcome that is not a panic.
	_ = DrainOpencodeDB(ctx, store, cap1)
}

// --- Agent field in session_meta ---

func TestOpencodeSessionMetaIncludesAgent(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	sessID := "ses_plan_agent"
	insertSessionWithAgent(t, db, sessID, "/work/plan", "1.14.48", "plan", ms+10)

	ctx := context.Background()
	odb, err := opencodeOpenDB(dbPath)
	if err != nil || odb == nil {
		t.Fatalf("opencodeOpenDB: %v", err)
	}
	defer odb.Close()

	ev, ok := opencodeSessionMeta(ctx, odb, sessID)
	if !ok {
		t.Fatalf("opencodeSessionMeta returned ok=false")
	}

	var payload map[string]string
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["agent"] != "plan" {
		t.Fatalf("payload[agent] = %q, want plan; full payload: %v", payload["agent"], payload)
	}
	if payload["version"] != "1.14.48" {
		t.Fatalf("payload[version] = %q, want 1.14.48", payload["version"])
	}
}

func TestOpencodeSessionMetaNoAgentOmitsField(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	sessID := "ses_no_agent"
	insertSession(t, db, sessID, "/work/build", "1.14.48", ms+10)

	ctx := context.Background()
	odb, err := opencodeOpenDB(dbPath)
	if err != nil || odb == nil {
		t.Fatalf("opencodeOpenDB: %v", err)
	}
	defer odb.Close()

	ev, ok := opencodeSessionMeta(ctx, odb, sessID)
	if !ok {
		t.Fatalf("opencodeSessionMeta returned ok=false")
	}

	var payload map[string]string
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if _, present := payload["agent"]; present {
		t.Fatalf("agent field should be absent when empty; got: %v", payload)
	}
}

// --- Todo table ---

func TestOpencodeQueryToDosReturnsItems(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	ms := time.Now().UnixMilli()
	sessID := "ses_todo_q"
	insertSession(t, db, sessID, "/work", "1.14.48", ms)
	insertTodo(t, db, "td_1", sessID, "write tests", "pending", "medium", 1, ms+10)
	insertTodo(t, db, "td_2", sessID, "review code", "completed", "low", 2, ms+20)

	ctx := context.Background()
	odb, err := opencodeOpenDB(dbPath)
	if err != nil || odb == nil {
		t.Fatalf("opencodeOpenDB: %v", err)
	}
	defer odb.Close()

	items, err := opencodeQueryToDos(ctx, odb, sessID)
	if err != nil {
		t.Fatalf("opencodeQueryToDos: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	if items[0].Content != "write tests" || items[0].Status != "pending" {
		t.Fatalf("items[0] = %+v, want {write tests pending}", items[0])
	}
	if items[1].Content != "review code" || items[1].Status != "completed" {
		t.Fatalf("items[1] = %+v, want {review code completed}", items[1])
	}
}

// TestOpencodeQueryToDosTextPriority verifies that the real opencode schema
// (priority TEXT with values like 'high', 'medium', 'low') is scanned
// correctly. This is the regression test for the int-vs-text bug caught in
// the first review: the old code used COALESCE(priority,0) and modelled
// Priority as int, which caused a scan error for any non-numeric priority value.
func TestOpencodeQueryToDosTextPriority(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	ms := time.Now().UnixMilli()
	sessID := "ses_prio_text"
	insertSession(t, db, sessID, "/work", "1.14.48", ms)
	// Use the real priority values that opencode stores — text, not integers.
	insertTodo(t, db, "td_h", sessID, "urgent task", "pending", "high", 1, ms+10)
	insertTodo(t, db, "td_m", sessID, "normal task", "pending", "medium", 2, ms+20)
	insertTodo(t, db, "td_l", sessID, "nice to have", "pending", "low", 3, ms+30)

	ctx := context.Background()
	odb, err := opencodeOpenDB(dbPath)
	if err != nil || odb == nil {
		t.Fatalf("opencodeOpenDB: %v", err)
	}
	defer odb.Close()

	items, err := opencodeQueryToDos(ctx, odb, sessID)
	if err != nil {
		t.Fatalf("opencodeQueryToDos with text priority: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}
	if items[0].Priority != "high" {
		t.Fatalf("items[0].Priority = %q, want high", items[0].Priority)
	}
	if items[1].Priority != "medium" {
		t.Fatalf("items[1].Priority = %q, want medium", items[1].Priority)
	}
	if items[2].Priority != "low" {
		t.Fatalf("items[2].Priority = %q, want low", items[2].Priority)
	}
}

func TestOpencodeQueryToDosEmptySession(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	dbPath, db := newOpencodeTestDB(t)
	defer db.Close()
	withOpencodeDB(t, dbPath)

	ctx := context.Background()
	odb, err := opencodeOpenDB(dbPath)
	if err != nil || odb == nil {
		t.Fatalf("opencodeOpenDB: %v", err)
	}
	defer odb.Close()

	items, err := opencodeQueryToDos(ctx, odb, "no-such-session")
	if err != nil {
		t.Fatalf("opencodeQueryToDos: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected 0 items for unknown session, got %d", len(items))
	}
}

func TestDrainOpencodeDBEmitsTodoEvent(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/todo-drain"
	sessID := "ses_todo_drain"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)

	msgID := "msg_td"
	insertMessage(t, odb, msgID, sessID, "assistant", ms+20)
	insertPart(t, odb, "prt_td1", msgID, sessID, `{"type":"text","text":"working on it"}`, ms+21)
	insertTodo(t, odb, "td_a", sessID, "implement feature", "pending", "high", 1, ms+30)
	insertTodo(t, odb, "td_b", sessID, "write tests", "completed", "medium", 2, ms+31)

	ctx := context.Background()
	cardID := "orcha-oc-todo-drain"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "title", "desc"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@tdrain", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, _ := store.GetCapture(ctx, "@tdrain")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("DrainOpencodeDB: %v", err)
	}

	msgs, total, err := store.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}

	var todoRows []Message
	for _, m := range msgs {
		if m.Role == "opencode_todo" {
			todoRows = append(todoRows, m)
		}
	}
	if len(todoRows) != 1 {
		t.Fatalf("opencode_todo row count = %d, want 1; total=%d msgs=%+v", len(todoRows), total, msgs)
	}

	var payload struct {
		Type  string             `json:"type"`
		Items []opencodeToDoItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(todoRows[0].PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal todo payload: %v", err)
	}
	if payload.Type != "opencode_todo" {
		t.Fatalf("payload.type = %q, want opencode_todo", payload.Type)
	}
	if len(payload.Items) != 2 {
		t.Fatalf("payload.items len = %d, want 2; items=%+v", len(payload.Items), payload.Items)
	}

	// A cleared table is a real state transition too. It must append an empty
	// snapshot so clients can replace the previous non-empty todo block.
	if _, err := odb.Exec(`DELETE FROM todo WHERE session_id = ?`, sessID); err != nil {
		t.Fatalf("clear todos: %v", err)
	}
	cap2, _ := store.GetCapture(ctx, "@tdrain")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("DrainOpencodeDB after clear: %v", err)
	}
	msgs, _, err = store.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages after clear: %v", err)
	}
	todoRows = todoRows[:0]
	for _, m := range msgs {
		if m.Role == "opencode_todo" {
			todoRows = append(todoRows, m)
		}
	}
	if len(todoRows) != 2 {
		t.Fatalf("opencode_todo row count after clear = %d, want 2", len(todoRows))
	}
	if err := json.Unmarshal([]byte(todoRows[1].PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal cleared todo payload: %v", err)
	}
	if len(payload.Items) != 0 {
		t.Fatalf("cleared payload.items len = %d, want 0", len(payload.Items))
	}
}

func TestDrainOpencodeDBTodoNotDuplicatedOnRepeatDrain(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/todo-nodup"
	sessID := "ses_todo_nodup"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)

	msgID := "msg_tnd"
	insertMessage(t, odb, msgID, sessID, "user", ms+20)
	insertPart(t, odb, "prt_tnd1", msgID, sessID, `{"type":"text","text":"hello"}`, ms+21)
	insertTodo(t, odb, "td_nd", sessID, "do the thing", "pending", "high", 1, ms+30)

	ctx := context.Background()
	cardID := "orcha-oc-todo-nodup"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@tnd", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Tick 1: drain parts + todo.
	cap1, _ := store.GetCapture(ctx, "@tnd")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	// Tick 2: same todo state — no new todo row should be appended.
	cap2, _ := store.GetCapture(ctx, "@tnd")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("tick 2: %v", err)
	}

	msgs, _, _ := store.ListMessages(ctx, cardID, 0, 100)
	var todoCount int
	for _, m := range msgs {
		if m.Role == "opencode_todo" {
			todoCount++
		}
	}
	if todoCount != 1 {
		t.Fatalf("opencode_todo rows = %d, want exactly 1 (no duplicate on unchanged state)", todoCount)
	}
}

func TestDrainOpencodeDBTodoUpdatedWhenStateChanges(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/todo-update"
	sessID := "ses_todo_upd"
	insertSession(t, odb, sessID, cwd, "1.14.48", ms+10)

	msgID := "msg_tupd"
	insertMessage(t, odb, msgID, sessID, "user", ms+20)
	insertPart(t, odb, "prt_tupd1", msgID, sessID, `{"type":"text","text":"start"}`, ms+21)
	insertTodo(t, odb, "td_upd", sessID, "task A", "pending", "high", 1, ms+30)

	ctx := context.Background()
	cardID := "orcha-oc-todo-upd"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@tupd", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Tick 1: drain with 1 pending todo.
	cap1, _ := store.GetCapture(ctx, "@tupd")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	// Complete the todo item.
	if _, err := odb.Exec(`UPDATE todo SET status = 'completed', time_updated = ? WHERE id = ?`,
		ms+5000, "td_upd"); err != nil {
		t.Fatalf("update todo: %v", err)
	}

	// Tick 2: todo state changed — a new opencode_todo row should be appended.
	cap2, _ := store.GetCapture(ctx, "@tupd")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("tick 2: %v", err)
	}

	msgs, _, _ := store.ListMessages(ctx, cardID, 0, 100)
	var todoRows []Message
	for _, m := range msgs {
		if m.Role == "opencode_todo" {
			todoRows = append(todoRows, m)
		}
	}
	if len(todoRows) != 2 {
		t.Fatalf("opencode_todo rows = %d, want 2 (one per state change)", len(todoRows))
	}

	// The last row should show task A as completed.
	var payload struct {
		Items []opencodeToDoItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(todoRows[1].PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0].Status != "completed" {
		t.Fatalf("latest todo payload wrong: %+v", payload.Items)
	}
}

func TestDrainOpencodeDBNoTodoTableIsGraceful(t *testing.T) {
	// Verify that a DB without a todo table does not cause an error.
	// We use a minimal DB that has session/message/part but no todo.

	t.Parallel()

	dir := t.TempDir()
	path := dir + "/opencode-notodo.db"
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, err = db.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT NOT NULL, version TEXT NOT NULL DEFAULT '', time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT NOT NULL, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
	`)
	if err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	items, err := opencodeQueryToDos(ctx, db, "any-session")
	if err != nil {
		t.Fatalf("opencodeQueryToDos with no todo table should not error: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected 0 items, got %d", len(items))
	}
}

// TestDiscoverOpencodeSession tests use a temp DB via withOpencodeDB so they
// never touch the real ~/.local/share/opencode/opencode.db.

// --- 1.18.x schema: patch, compaction, message errors, source identity ---

func TestOpencodePartToEventsPatch(t *testing.T) {
	t.Parallel()

	partData := `{"type":"patch","hash":"48ec971552b079b5d4acd4541547f6bea14a8b1c",` +
		`"files":["/work/a.go","/work/b.go"]}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_patch"))
	if len(evs) != 1 {
		t.Fatalf("len(evs) = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Role != "file_checkpoint" {
		t.Fatalf("Role = %q, want file_checkpoint", ev.Role)
	}
	if !strings.Contains(ev.RenderedText, "CHECKPOINT[48ec971552b0]") {
		t.Fatalf("RenderedText missing short hash: %q", ev.RenderedText)
	}
	if !strings.Contains(ev.RenderedText, "2 file(s)") {
		t.Fatalf("RenderedText missing file count: %q", ev.RenderedText)
	}
	if !strings.Contains(ev.RenderedText, "/work/a.go") || !strings.Contains(ev.RenderedText, "/work/b.go") {
		t.Fatalf("RenderedText missing file list: %q", ev.RenderedText)
	}
	// No fabricated diff: rendered output has no diff markers.
	if strings.Contains(ev.RenderedText, "+++") || strings.Contains(ev.RenderedText, "@@") {
		t.Fatalf("patch event must not fabricate a diff: %q", ev.RenderedText)
	}
	if ev.PayloadJSON != partData {
		t.Fatalf("PayloadJSON = %q, want raw part data", ev.PayloadJSON)
	}
	if ev.SourceID != "oc:part:prt_patch" {
		t.Fatalf("SourceID = %q, want oc:part:prt_patch", ev.SourceID)
	}
}

func TestOpencodePartToEventsCompaction(t *testing.T) {
	t.Parallel()

	partData := `{"type":"compaction","auto":true,"overflow":true}`
	msgData := `{"role":"assistant"}`
	evs := opencodePartToEvents(partData, msgData, testPartSource("prt_comp"))
	if len(evs) != 1 {
		t.Fatalf("len(evs) = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Role != "compaction" {
		t.Fatalf("Role = %q, want compaction", ev.Role)
	}
	if !strings.Contains(ev.RenderedText, "context compacted (auto)") {
		t.Fatalf("RenderedText = %q", ev.RenderedText)
	}
	if ev.SourceID != "oc:part:prt_comp" {
		t.Fatalf("SourceID = %q", ev.SourceID)
	}
}

func TestOpencodePartToEventsUsesSourceTimestamp(t *testing.T) {
	t.Parallel()

	srcTs := time.UnixMilli(1776253789542).UTC()
	src := opencodePartSource{PartID: "prt_ts", MessageID: "msg_ts", SessionID: "ses_ts", Ts: srcTs}
	evs := opencodePartToEvents(`{"type":"text","text":"hi"}`, `{"role":"user"}`, src)
	if len(evs) != 1 {
		t.Fatalf("len(evs) = %d, want 1", len(evs))
	}
	if !evs[0].Ts.Equal(srcTs) {
		t.Fatalf("Ts = %v, want source timestamp %v", evs[0].Ts, srcTs)
	}
}

// TestOpencodeUnknownPartTypeSkippedWithDiagnostic verifies that an unknown
// future part type produces no events but leaves a drift diagnostic in the log.
func TestOpencodeUnknownPartTypeSkippedWithDiagnostic(t *testing.T) {
	// Cannot run in parallel: swaps the default slog logger.

	var buf strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	evs := opencodePartToEvents(`{"type":"future-widget","payload":123}`, `{"role":"assistant"}`,
		testPartSource("prt_future"))
	if len(evs) != 0 {
		t.Fatalf("unknown part type must produce no events, got %d", len(evs))
	}
	log := buf.String()
	if !strings.Contains(log, "conversation.opencode.unknown_part_type") {
		t.Fatalf("missing drift diagnostic, log: %q", log)
	}
	if !strings.Contains(log, "future-widget") || !strings.Contains(log, "prt_future") {
		t.Fatalf("diagnostic should name the type and part id: %q", log)
	}

	// Known no-content types stay silent.
	buf.Reset()
	for _, p := range []string{`{"type":"step-start"}`, `{"type":"snapshot"}`} {
		if evs := opencodePartToEvents(p, `{"role":"assistant"}`, testPartSource("prt_known")); len(evs) != 0 {
			t.Fatalf("known skip type %q produced events", p)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("known skip types must not log diagnostics: %q", buf.String())
	}
}

// insertMessageData inserts a message row with arbitrary data JSON.
func insertMessageData(t *testing.T, db *sql.DB, id, sessionID, data string, createdMs int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO message (id, session_id, time_created, time_updated, data)
		VALUES (?, ?, ?, ?, ?)`, id, sessionID, createdMs, createdMs, data)
	if err != nil {
		t.Fatalf("insert message: %v", err)
	}
}

// TestDrainOpencodeDBZeroPartErrorIngestedExactlyOnce is the core regression
// test for the part-cursor blind spot: an API error recorded on a message row
// with no part rows must be ingested exactly once across repeated drains.
func TestDrainOpencodeDBZeroPartErrorIngestedExactlyOnce(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/zero-part-err"
	sessID := "ses_zpe"
	insertSession(t, odb, sessID, cwd, "1.18.3", ms+10)

	errMsgData := `{"role":"assistant","providerID":"openrouter","modelID":"some/model",` +
		`"time":{"created":` + fmt.Sprint(ms+20) + `,"completed":` + fmt.Sprint(ms+25) + `},` +
		`"error":{"name":"APIError","data":{"message":"rate limited","statusCode":429,"isRetryable":true}}}`
	insertMessageData(t, odb, "msg_zpe_err", sessID, errMsgData, ms+20)

	ctx := context.Background()
	cardID := "orcha-oc-zpe"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@zpe", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	// Drain three times; the error must appear exactly once.
	for tick := 1; tick <= 3; tick++ {
		cap1, _ := store.GetCapture(ctx, "@zpe")
		if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
			t.Fatalf("tick %d: %v", tick, err)
		}
	}

	msgs, _, _ := store.ListMessages(ctx, cardID, 0, 100)
	var errRows []Message
	for _, m := range msgs {
		if m.Role == "runtime_error" {
			errRows = append(errRows, m)
		}
	}
	if len(errRows) != 1 {
		t.Fatalf("runtime_error rows = %d, want exactly 1; msgs=%+v", len(errRows), msgs)
	}
	er := errRows[0]
	if er.SourceID != "oc:msgerr:msg_zpe_err" {
		t.Fatalf("SourceID = %q, want oc:msgerr:msg_zpe_err", er.SourceID)
	}
	if er.Ts.UnixMilli() != ms+25 {
		t.Fatalf("Ts = %v (%d), want source completed time %d", er.Ts, er.Ts.UnixMilli(), ms+25)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(er.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["name"] != "APIError" || payload["statusCode"] != float64(429) ||
		payload["isRetryable"] != true || payload["providerID"] != "openrouter" ||
		payload["modelID"] != "some/model" {
		t.Fatalf("payload missing structured fields: %v", payload)
	}
	if !strings.Contains(er.RenderedText, "ERROR[APIError]") ||
		!strings.Contains(er.RenderedText, "status=429") ||
		!strings.Contains(er.RenderedText, "retryable=true") ||
		!strings.Contains(er.RenderedText, "openrouter/some/model") ||
		!strings.Contains(er.RenderedText, "rate limited") {
		t.Fatalf("rendered error missing fields: %q", er.RenderedText)
	}
}

// TestDrainOpencodeDBErrorWithPartsIngestedOnce covers an errored message that
// also has part rows: the parts and the error are each ingested exactly once.
func TestDrainOpencodeDBErrorWithPartsIngestedOnce(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/err-with-parts"
	sessID := "ses_ewp"
	insertSession(t, odb, sessID, cwd, "1.18.3", ms+10)

	errMsgData := `{"role":"assistant","providerID":"prov","modelID":"mod",` +
		`"time":{"created":` + fmt.Sprint(ms+20) + `},` +
		`"error":{"name":"UnknownError","data":{"message":"network lost"}}}`
	insertMessageData(t, odb, "msg_ewp", sessID, errMsgData, ms+20)
	insertPart(t, odb, "prt_ewp1", "msg_ewp", sessID, `{"type":"text","text":"partial answer"}`, ms+21)

	ctx := context.Background()
	cardID := "orcha-oc-ewp"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@ewp", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	for tick := 1; tick <= 2; tick++ {
		cap1, _ := store.GetCapture(ctx, "@ewp")
		if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
			t.Fatalf("tick %d: %v", tick, err)
		}
	}

	msgs, _, _ := store.ListMessages(ctx, cardID, 0, 100)
	var textCount, errCount int
	for _, m := range msgs {
		switch {
		case m.Role == "assistant" && strings.Contains(m.RenderedText, "partial answer"):
			textCount++
		case m.Role == "runtime_error":
			errCount++
		}
	}
	if textCount != 1 {
		t.Fatalf("text part rows = %d, want 1", textCount)
	}
	if errCount != 1 {
		t.Fatalf("runtime_error rows = %d, want 1", errCount)
	}
}

// TestOpencodeRuntimeErrorSanitization verifies that response headers never
// reach the stored payload and that response bodies/headers never reach
// rendered history, while the structured classifier fields are preserved.
func TestOpencodeRuntimeErrorSanitization(t *testing.T) {
	t.Parallel()

	errJSON := `{"role":"assistant","providerID":"openrouter","modelID":"m",` +
		`"time":{"created":100,"completed":200},` +
		`"error":{"name":"APIError","data":{` +
		`"message":"No endpoints found",` +
		`"statusCode":404,"isRetryable":false,` +
		`"responseHeaders":{"set-cookie":"secret-cookie-value","authorization":"Bearer sk-secret"},` +
		`"responseBody":"{\"error\":{\"message\":\"body-content-here\"}}",` +
		`"metadata":{"url":"https://openrouter.ai/api/v1/chat/completions"}}}}`

	var msg opencodeMessageError
	if err := json.Unmarshal([]byte(errJSON), &msg); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	ev, ok := buildOpencodeRuntimeErrorEvent("msg_x", "ses_x", 50, msg)
	if !ok {
		t.Fatalf("buildOpencodeRuntimeErrorEvent ok=false")
	}

	// Rendered history: no bodies, headers, or credentials.
	for _, banned := range []string{"secret-cookie-value", "sk-secret", "body-content-here", "responseHeaders", "responseBody"} {
		if strings.Contains(ev.RenderedText, banned) {
			t.Fatalf("rendered text leaked %q: %q", banned, ev.RenderedText)
		}
	}
	if !strings.Contains(ev.RenderedText, "ERROR[APIError]") || !strings.Contains(ev.RenderedText, "No endpoints found") {
		t.Fatalf("rendered text missing safe fields: %q", ev.RenderedText)
	}

	// Payload: headers (credential risk) stripped; body kept for debugging;
	// structured fields verbatim.
	if strings.Contains(ev.PayloadJSON, "secret-cookie-value") || strings.Contains(ev.PayloadJSON, "sk-secret") {
		t.Fatalf("payload leaked credentials: %q", ev.PayloadJSON)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["name"] != "APIError" || payload["statusCode"] != float64(404) || payload["isRetryable"] != false {
		t.Fatalf("payload structured fields wrong: %v", payload)
	}
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		t.Fatalf("payload missing debug data: %v", payload)
	}
	if _, present := data["responseHeaders"]; present {
		t.Fatalf("debug data must not contain responseHeaders: %v", data)
	}
	if data["responseBody"] == nil {
		t.Fatalf("debug data should keep responseBody for debugging: %v", data)
	}
	if ev.Ts.UnixMilli() != 200 {
		t.Fatalf("Ts = %d, want completed time 200", ev.Ts.UnixMilli())
	}
}

// TestDrainOpencodeDBReplayDoesNotDuplicateMessages simulates a cursor reset
// (e.g. capture re-registration) and asserts the messages table stays free of
// duplicates thanks to source-identity dedup.
func TestDrainOpencodeDBReplayDoesNotDuplicateMessages(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/replay"
	sessID := "ses_replay"
	insertSession(t, odb, sessID, cwd, "1.18.3", ms+10)
	insertMessage(t, odb, "msg_rp", sessID, "assistant", ms+20)
	insertPart(t, odb, "prt_rp1", "msg_rp", sessID, `{"type":"text","text":"alpha"}`, ms+21)
	insertPart(t, odb, "prt_rp2", "msg_rp", sessID,
		`{"type":"tool","tool":"bash","callID":"c_rp","state":{"status":"completed","input":{"command":"ls"},"output":"ok"}}`, ms+22)
	insertPart(t, odb, "prt_rp3", "msg_rp", sessID,
		`{"type":"patch","hash":"deadbeef","files":["/f.go"]}`, ms+23)

	ctx := context.Background()
	cardID := "orcha-oc-replay"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@rp", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap1, _ := store.GetCapture(ctx, "@rp")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("drain 1: %v", err)
	}
	_, totalBefore, _ := store.ListMessages(ctx, cardID, 0, 100)
	convBefore, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if convBefore.RawHistory == "" {
		t.Fatalf("first drain wrote no rendered history")
	}

	// Simulate a replay: force the part cursor back to 0 and drain again.
	if err := store.AdvanceOffset(ctx, "@rp", 0); err != nil {
		t.Fatalf("AdvanceOffset: %v", err)
	}
	cap2, _ := store.GetCapture(ctx, "@rp")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("drain 2 (replay): %v", err)
	}

	msgs, totalAfter, _ := store.ListMessages(ctx, cardID, 0, 100)
	if totalAfter != totalBefore {
		t.Fatalf("replay added rows: %d -> %d; msgs=%+v", totalBefore, totalAfter, msgs)
	}

	// Rendered history must be deduped alongside the messages table: a replay
	// that inserts no rows must not append a second copy of the transcript
	// (session_meta included) to raw_history/plain_history.
	convAfter, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation after replay: %v", err)
	}
	if convAfter.RawHistory != convBefore.RawHistory {
		t.Fatalf("replay duplicated raw_history:\nbefore=%q\nafter=%q", convBefore.RawHistory, convAfter.RawHistory)
	}
	if convAfter.PlainHistory != convBefore.PlainHistory {
		t.Fatalf("replay duplicated plain_history:\nbefore=%q\nafter=%q", convBefore.PlainHistory, convAfter.PlainHistory)
	}
	if n := strings.Count(convAfter.RawHistory, "SESSION:"); n != 1 {
		t.Fatalf("session_meta appears %d times in rendered history: %q", n, convAfter.RawHistory)
	}
	if n := strings.Count(convAfter.RawHistory, "alpha"); n != 1 {
		t.Fatalf("text part appears %d times in rendered history: %q", n, convAfter.RawHistory)
	}
}

// TestDrainOpencodeDBReplayAppendsOnlyNewRenderedHistory checks the partial
// case: a replay that re-reads already-ingested rows AND finds one new row
// appends only the new row's rendered text.
func TestDrainOpencodeDBReplayAppendsOnlyNewRenderedHistory(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/replaypartial"
	sessID := "ses_rpp"
	insertSession(t, odb, sessID, cwd, "1.18.3", ms+10)
	insertMessage(t, odb, "msg_rpp", sessID, "assistant", ms+20)
	insertPart(t, odb, "prt_rpp1", "msg_rpp", sessID, `{"type":"text","text":"alpha"}`, ms+21)

	ctx := context.Background()
	cardID := "orcha-oc-replay-partial"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@rpp", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	cap1, _ := store.GetCapture(ctx, "@rpp")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("drain 1: %v", err)
	}
	convBefore, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}

	// New row arrives, and the cursor is reset so drain 2 re-reads everything.
	insertPart(t, odb, "prt_rpp2", "msg_rpp", sessID, `{"type":"text","text":"bravo"}`, ms+22)
	if err := store.AdvanceOffset(ctx, "@rpp", 0); err != nil {
		t.Fatalf("AdvanceOffset: %v", err)
	}
	cap2, _ := store.GetCapture(ctx, "@rpp")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("drain 2: %v", err)
	}

	convAfter, err := store.GetConversation(ctx, cardID)
	if err != nil {
		t.Fatalf("GetConversation after replay: %v", err)
	}
	if !strings.HasPrefix(convAfter.RawHistory, convBefore.RawHistory) {
		t.Fatalf("replay rewrote earlier history:\nbefore=%q\nafter=%q", convBefore.RawHistory, convAfter.RawHistory)
	}
	added := strings.TrimPrefix(convAfter.RawHistory, convBefore.RawHistory)
	if !strings.Contains(added, "bravo") {
		t.Fatalf("new part missing from appended history: %q", added)
	}
	if strings.Contains(added, "alpha") || strings.Contains(added, "SESSION:") {
		t.Fatalf("replay re-appended already-ingested history: %q", added)
	}
	if n := strings.Count(convAfter.PlainHistory, "alpha"); n != 1 {
		t.Fatalf("text part appears %d times in plain history: %q", n, convAfter.PlainHistory)
	}
}

// TestOpencodeRuntimeErrorMessageIsSanitized covers the case where the
// credential/body leak lives inside error.data.message itself — provider
// messages are untrusted free text and have been observed echoing back the
// failing request's headers and the raw response body.
func TestOpencodeRuntimeErrorMessageIsSanitized(t *testing.T) {
	t.Parallel()

	leaky := "Request failed\nauthorization: Bearer sk-live-ABCDEF1234567890\n" +
		"set-cookie: session=deadbeefcafe\n" +
		"responseBody: {\"error\":{\"message\":\"body-content-here\"}}"
	dataJSON, err := json.Marshal(map[string]any{
		"message":     leaky,
		"statusCode":  429,
		"isRetryable": true,
	})
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	errJSON, err := json.Marshal(map[string]any{
		"role":       "assistant",
		"providerID": "anthropic",
		"modelID":    "claude",
		"time":       map[string]any{"created": 100, "completed": 200},
		"error":      map[string]any{"name": "RateLimitError", "data": json.RawMessage(dataJSON)},
	})
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}

	var msg opencodeMessageError
	if err := json.Unmarshal(errJSON, &msg); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	ev, ok := buildOpencodeRuntimeErrorEvent("msg_leak", "ses_leak", 50, msg)
	if !ok {
		t.Fatalf("buildOpencodeRuntimeErrorEvent ok=false")
	}

	for _, banned := range []string{"sk-live-ABCDEF1234567890", "deadbeefcafe", "body-content-here", "Bearer sk-"} {
		if strings.Contains(ev.RenderedText, banned) {
			t.Fatalf("rendered text leaked %q: %q", banned, ev.RenderedText)
		}
	}
	if strings.Contains(ev.RenderedText[:len(ev.RenderedText)-2], "\n") {
		t.Fatalf("rendered error message kept multi-line structure: %q", ev.RenderedText)
	}
	// The safe identifiers and the human-readable head of the message survive.
	for _, want := range []string{"ERROR[RateLimitError]", "status=429", "retryable=true", "Request failed", "[redacted]"} {
		if !strings.Contains(ev.RenderedText, want) {
			t.Fatalf("rendered text missing %q: %q", want, ev.RenderedText)
		}
	}
	// The debug payload keeps the original message for diagnosis.
	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["message"] != leaky {
		t.Fatalf("payload lost the original message: %v", payload["message"])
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

// TestDrainOpencodeDBStoresSourceIdentityAndTimestamps checks that stored
// events carry opencode part/message IDs in source_id and source timestamps.
func TestDrainOpencodeDBStoresSourceIdentityAndTimestamps(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/src-id"
	sessID := "ses_srcid"
	insertSession(t, odb, sessID, cwd, "1.18.3", ms+10)
	insertMessage(t, odb, "msg_si", sessID, "user", ms+20)
	insertPart(t, odb, "prt_si1", "msg_si", sessID, `{"type":"text","text":"hello"}`, ms+21)

	ctx := context.Background()
	cardID := "orcha-oc-srcid"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@si", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	cap1, _ := store.GetCapture(ctx, "@si")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("drain: %v", err)
	}

	msgs, _, _ := store.ListMessages(ctx, cardID, 0, 100)
	if len(msgs) != 2 {
		t.Fatalf("len(msgs) = %d, want 2 (session_meta + user)", len(msgs))
	}
	if msgs[0].Role != "session_meta" || msgs[0].SourceID != "oc:session:"+sessID {
		t.Fatalf("session_meta source id = %q", msgs[0].SourceID)
	}
	if msgs[0].Ts.UnixMilli() != ms+10 {
		t.Fatalf("session_meta Ts = %d, want session time_created %d", msgs[0].Ts.UnixMilli(), ms+10)
	}
	if msgs[1].SourceID != "oc:part:prt_si1" {
		t.Fatalf("part source id = %q, want oc:part:prt_si1", msgs[1].SourceID)
	}
	if msgs[1].Ts.UnixMilli() != ms+21 {
		t.Fatalf("part Ts = %d, want part time_created %d", msgs[1].Ts.UnixMilli(), ms+21)
	}
}

// TestDrainOpencodeDBPatchAndCompactionEndToEnd drains patch and compaction
// parts through the full pipeline.
func TestDrainOpencodeDBPatchAndCompactionEndToEnd(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/patch-comp"
	sessID := "ses_pc"
	insertSession(t, odb, sessID, cwd, "1.18.3", ms+10)
	insertMessage(t, odb, "msg_pc", sessID, "assistant", ms+20)
	insertPart(t, odb, "prt_pc1", "msg_pc", sessID,
		`{"type":"patch","hash":"0b7cef8ce843ad53","files":["/work/x.go"]}`, ms+21)
	insertPart(t, odb, "prt_pc2", "msg_pc", sessID,
		`{"type":"compaction","auto":true,"overflow":true}`, ms+22)

	ctx := context.Background()
	cardID := "orcha-oc-pc"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@pc", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	cap1, _ := store.GetCapture(ctx, "@pc")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("drain: %v", err)
	}

	msgs, _, _ := store.ListMessages(ctx, cardID, 0, 100)
	var checkpointCount, compactionCount int
	for _, m := range msgs {
		switch m.Role {
		case "file_checkpoint":
			checkpointCount++
			if !strings.Contains(m.PayloadJSON, "0b7cef8ce843ad53") {
				t.Fatalf("file_checkpoint payload missing hash: %q", m.PayloadJSON)
			}
		case "compaction":
			compactionCount++
		}
	}
	if checkpointCount != 1 || compactionCount != 1 {
		t.Fatalf("checkpoint=%d compaction=%d, want 1/1; msgs=%+v", checkpointCount, compactionCount, msgs)
	}

	conv, _ := store.GetConversation(ctx, cardID)
	if !strings.Contains(conv.RawHistory, "CHECKPOINT[") {
		t.Fatalf("raw_history missing CHECKPOINT: %q", conv.RawHistory)
	}
	if !strings.Contains(conv.RawHistory, "context compacted") {
		t.Fatalf("raw_history missing compaction line: %q", conv.RawHistory)
	}

	// Cursor advanced past both parts: a second drain adds nothing.
	cap2, _ := store.GetCapture(ctx, "@pc")
	if err := DrainOpencodeDB(ctx, store, cap2); err != nil {
		t.Fatalf("drain 2: %v", err)
	}
	_, totalAfter, _ := store.ListMessages(ctx, cardID, 0, 100)
	if totalAfter != int64(len(msgs)) {
		t.Fatalf("second drain added rows: %d -> %d", len(msgs), totalAfter)
	}
}

// TestDrainOpencodeDBOrdersBatchBySourceTime checks that stored message order
// follows source timestamps rather than which query produced each event. The
// zero-part error is found by a separate scan than the part rows, so without
// a source-time sort it would land after every part of the batch even though
// it happened between them.
func TestDrainOpencodeDBOrdersBatchBySourceTime(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/order"
	sessID := "ses_order"
	insertSession(t, odb, sessID, cwd, "1.18.3", ms+10)

	// Part rows are inserted first (lower rowids) but the error message
	// happened between them in source time.
	insertMessage(t, odb, "msg_o", sessID, "assistant", ms+20)
	insertPart(t, odb, "prt_o1", "msg_o", sessID, `{"type":"text","text":"early"}`, ms+100)
	insertPart(t, odb, "prt_o2", "msg_o", sessID, `{"type":"text","text":"late"}`, ms+300)
	insertMessageData(t, odb, "msg_oerr", sessID,
		fmt.Sprintf(`{"role":"assistant","providerID":"p","modelID":"m",`+
			`"time":{"created":%d,"completed":%d},`+
			`"error":{"name":"APIError","data":{"message":"mid-batch failure","statusCode":429,"isRetryable":true}}}`,
			ms+200, ms+200), ms+200)

	ctx := context.Background()
	cardID := "orcha-oc-order"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@ord", cardID, OpencodeDBSentinel(cwd, baseline)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	cap1, _ := store.GetCapture(ctx, "@ord")
	if err := DrainOpencodeDB(ctx, store, cap1); err != nil {
		t.Fatalf("drain: %v", err)
	}

	msgs, _, err := store.ListMessages(ctx, cardID, 0, 100)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.Role)
	}
	want := []string{"session_meta", "assistant", "runtime_error", "assistant"}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", roles, want)
	}
	// Sequence numbers must be monotonic in source time.
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Ts.Before(msgs[i-1].Ts) {
			t.Fatalf("seq %d ts %v precedes seq %d ts %v", msgs[i].Seq, msgs[i].Ts, msgs[i-1].Seq, msgs[i-1].Ts)
		}
	}
	if msgs[1].RenderedText == "" || !strings.Contains(msgs[1].RenderedText, "early") {
		t.Fatalf("expected 'early' text at index 1: %q", msgs[1].RenderedText)
	}
	if !strings.Contains(msgs[3].RenderedText, "late") {
		t.Fatalf("expected 'late' text at index 3: %q", msgs[3].RenderedText)
	}
}
