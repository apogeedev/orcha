package directorsess_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"orcha/internal/directorsess"
)

func openTestStore(t *testing.T) *directorsess.Store {
	t.Helper()
	s, err := directorsess.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Shutdown() })
	return s
}

func TestOpenIdempotent(t *testing.T) {
	dir := t.TempDir()
	s1, err := directorsess.Open(dir)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	sess, err := s1.Create(context.Background(), "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	s1.Shutdown()

	s2, err := directorsess.Open(dir)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer s2.Shutdown()

	got, err := s2.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if got.ID != sess.ID {
		t.Errorf("ID mismatch: got %q, want %q", got.ID, sess.ID)
	}
}

func TestCreateGetRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	idRe := regexp.MustCompile(`^d-[a-z2-7]{4}$`)

	sess, err := s.Create(ctx, "claude-director", true, "My Session", "window-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if !idRe.MatchString(sess.ID) {
		t.Errorf("ID %q does not match ^d-[a-z2-7]{4}$", sess.ID)
	}
	if sess.Status != "active" {
		t.Errorf("Status = %q, want active", sess.Status)
	}
	if sess.Label != "My Session" {
		t.Errorf("Label = %q, want My Session", sess.Label)
	}
	if sess.AgentName != "claude-director" {
		t.Errorf("AgentName = %q, want claude-director", sess.AgentName)
	}
	if !sess.PlanMode {
		t.Error("PlanMode should be true")
	}
	if sess.TmuxWindow != "window-1" {
		t.Errorf("TmuxWindow = %q, want window-1", sess.TmuxWindow)
	}
	if !sess.StartedAt.Equal(sess.LastActivityAt) {
		t.Errorf("StartedAt (%v) != LastActivityAt (%v)", sess.StartedAt, sess.LastActivityAt)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != sess.ID || got.AgentName != sess.AgentName || got.Status != sess.Status {
		t.Errorf("Get returned %+v, want %+v", got, sess)
	}
}

func TestCreateDefaultLabel(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	before := time.Now()
	sess, err := s.Create(ctx, "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_ = before

	labelRe := regexp.MustCompile(`^Director · \d{1,2}:\d{2} (AM|PM)$`)
	if !labelRe.MatchString(sess.Label) {
		t.Errorf("Label %q does not match expected format", sess.Label)
	}
}

func TestListOrderAndClosedFilter(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Create sessions with slight delays so started_at ordering is stable.
	s1, _ := s.Create(ctx, "agent-a", false, "first", "w1")
	time.Sleep(2 * time.Millisecond)
	s2, _ := s.Create(ctx, "agent-b", false, "second", "w2")
	time.Sleep(2 * time.Millisecond)
	s3, _ := s.Create(ctx, "agent-c", false, "third", "w3")

	if err := s.Close(ctx, s2.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	open, err := s.List(ctx, false)
	if err != nil {
		t.Fatalf("List(false): %v", err)
	}
	if len(open) != 2 {
		t.Fatalf("List(false) len = %d, want 2", len(open))
	}
	// Newest first: s3, s1
	if open[0].ID != s3.ID || open[1].ID != s1.ID {
		t.Errorf("List(false) order wrong: got [%s, %s], want [%s, %s]",
			open[0].ID, open[1].ID, s3.ID, s1.ID)
	}

	all, err := s.List(ctx, true)
	if err != nil {
		t.Fatalf("List(true): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("List(true) len = %d, want 3", len(all))
	}
	// Newest first: s3, s2, s1
	if all[0].ID != s3.ID || all[1].ID != s2.ID || all[2].ID != s1.ID {
		t.Errorf("List(true) order wrong")
	}
}

func TestUpdateStatusAndLastActivity(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, _ := s.Create(ctx, "claude-director", false, "", "")

	if err := s.UpdateStatus(ctx, sess.ID, "attention"); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}

	later := time.Now().Add(5 * time.Minute).UTC().Truncate(time.Second)
	if err := s.UpdateLastActivity(ctx, sess.ID, later); err != nil {
		t.Fatalf("UpdateLastActivity: %v", err)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("Status = %q, want attention", got.Status)
	}
	if !got.LastActivityAt.Truncate(time.Second).Equal(later) {
		t.Errorf("LastActivityAt = %v, want %v", got.LastActivityAt, later)
	}
}

func TestCloseSession(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, _ := s.Create(ctx, "claude-director", false, "", "")
	before := time.Now()

	if err := s.Close(ctx, sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get after Close: %v", err)
	}
	if got.Status != "closed" {
		t.Errorf("Status = %q, want closed", got.Status)
	}
	if !got.LastActivityAt.After(before) && !got.LastActivityAt.Equal(before) {
		t.Errorf("LastActivityAt (%v) should be >= before (%v)", got.LastActivityAt, before)
	}
}

func TestMarkAttentionIfOpen(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Open session: the status is applied.
	sess, _ := s.Create(ctx, "claude-director", false, "", "")
	applied, err := s.MarkAttentionIfOpen(ctx, sess.ID)
	if err != nil {
		t.Fatalf("MarkAttentionIfOpen: %v", err)
	}
	if !applied {
		t.Error("MarkAttentionIfOpen on an open session: applied = false, want true")
	}
	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "attention" {
		t.Errorf("Status = %q, want attention", got.Status)
	}

	// A session ended after the caller's ownership check must stay closed:
	// the late-delivery case must not flip it back to attention.
	if err := s.Close(ctx, sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	applied, err = s.MarkAttentionIfOpen(ctx, sess.ID)
	if err != nil {
		t.Fatalf("MarkAttentionIfOpen on closed session: %v", err)
	}
	if applied {
		t.Error("MarkAttentionIfOpen on a closed session: applied = true, want false")
	}
	got, err = s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get after closed MarkAttentionIfOpen: %v", err)
	}
	if got.Status != "closed" {
		t.Errorf("Status = %q, want closed (closed session must not be resurrected)", got.Status)
	}

	// A vanished session is not an error either.
	applied, err = s.MarkAttentionIfOpen(ctx, "d-ghost")
	if err != nil {
		t.Fatalf("MarkAttentionIfOpen on missing session: %v", err)
	}
	if applied {
		t.Error("MarkAttentionIfOpen on a missing session: applied = true, want false")
	}
}

func TestAppendMessageMonotonicSeq(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, _ := s.Create(ctx, "claude-director", false, "", "")

	payload1 := json.RawMessage(`{"text":"hello"}`)
	m1, err := s.AppendMessage(ctx, sess.ID, "user", payload1)
	if err != nil {
		t.Fatalf("AppendMessage 1: %v", err)
	}
	if m1.Seq != 1 {
		t.Errorf("first message Seq = %d, want 1", m1.Seq)
	}

	payload2 := json.RawMessage(`{"text":"world"}`)
	m2, err := s.AppendMessage(ctx, sess.ID, "assistant", payload2)
	if err != nil {
		t.Fatalf("AppendMessage 2: %v", err)
	}
	if m2.Seq != 2 {
		t.Errorf("second message Seq = %d, want 2", m2.Seq)
	}

	// Seq is per-session, not global.
	sess2, _ := s.Create(ctx, "claude-director", false, "", "")
	m3, err := s.AppendMessage(ctx, sess2.ID, "user", payload1)
	if err != nil {
		t.Fatalf("AppendMessage on second session: %v", err)
	}
	if m3.Seq != 1 {
		t.Errorf("first message on second session Seq = %d, want 1", m3.Seq)
	}
}

func TestAppendMessageFKReject(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	_, err := s.AppendMessage(ctx, "d-fake", "user", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("expected error appending to non-existent session, got nil")
	}
}

func TestMessagessinceSeq(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, _ := s.Create(ctx, "claude-director", false, "", "")
	for i := 0; i < 5; i++ {
		s.AppendMessage(ctx, sess.ID, "user", json.RawMessage(`{}`))
	}

	msgs, err := s.Messages(ctx, sess.ID, 1, 100)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("Messages(sinceSeq=1) len = %d, want 4", len(msgs))
	}
	if msgs[0].Seq != 2 {
		t.Errorf("first result Seq = %d, want 2", msgs[0].Seq)
	}

	// sinceSeq=0 returns all 5
	all, err := s.Messages(ctx, sess.ID, 0, 100)
	if err != nil {
		t.Fatalf("Messages(0): %v", err)
	}
	if len(all) != 5 {
		t.Fatalf("Messages(sinceSeq=0) len = %d, want 5", len(all))
	}
}

func TestMessagesLimit(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, _ := s.Create(ctx, "claude-director", false, "", "")
	for i := 0; i < 10; i++ {
		s.AppendMessage(ctx, sess.ID, "user", json.RawMessage(`{}`))
	}

	msgs, err := s.Messages(ctx, sess.ID, 0, 3)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("Messages limit=3 returned %d", len(msgs))
	}
}

func TestErrSessionNotFound(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	_, err := s.Get(ctx, "d-0000")
	if !errors.Is(err, directorsess.ErrSessionNotFound) {
		t.Errorf("Get missing id: got %v, want ErrSessionNotFound", err)
	}
}

func TestDefaultLabel(t *testing.T) {
	fixed := time.Date(2024, 6, 15, 9, 5, 0, 0, time.UTC)
	got := directorsess.DefaultLabel(fixed)
	want := "Director · 9:05 AM"
	if got != want {
		t.Errorf("DefaultLabel = %q, want %q", got, want)
	}
}

func TestUpdateLabel(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, _ := s.Create(ctx, "claude-director", false, "", "")

	if err := s.UpdateLabel(ctx, sess.ID, "My Custom Label"); err != nil {
		t.Fatalf("UpdateLabel: %v", err)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get after UpdateLabel: %v", err)
	}
	if got.Label != "My Custom Label" {
		t.Errorf("Label = %q, want %q", got.Label, "My Custom Label")
	}
}

func TestUpdateLabelNotFound(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	err := s.UpdateLabel(ctx, "d-0000", "anything")
	if !errors.Is(err, directorsess.ErrSessionNotFound) {
		t.Errorf("UpdateLabel unknown id: got %v, want ErrSessionNotFound", err)
	}
}

func TestSetUserEmailRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, err := s.Create(ctx, "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.UserEmail != "" {
		t.Errorf("UserEmail after Create = %q, want empty", sess.UserEmail)
	}

	if err := s.SetUserEmail(ctx, sess.ID, "alice@example.com"); err != nil {
		t.Fatalf("SetUserEmail: %v", err)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get after SetUserEmail: %v", err)
	}
	if got.UserEmail != "alice@example.com" {
		t.Errorf("UserEmail = %q, want alice@example.com", got.UserEmail)
	}
}

func TestSetUserEmailEmptyDefault(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, err := s.Create(ctx, "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.UserEmail != "" {
		t.Errorf("UserEmail without SetUserEmail = %q, want empty", got.UserEmail)
	}
}

func TestSetClaudeSessionIDRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	sess, err := s.Create(ctx, "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.ClaudeSessionID != "" {
		t.Errorf("ClaudeSessionID after Create = %q, want empty", sess.ClaudeSessionID)
	}

	const wantID = "33f59097-a109-4b38-bc7a-84f712a90de8"
	if err := s.SetClaudeSessionID(ctx, sess.ID, wantID); err != nil {
		t.Fatalf("SetClaudeSessionID: %v", err)
	}

	got, err := s.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get after SetClaudeSessionID: %v", err)
	}
	if got.ClaudeSessionID != wantID {
		t.Errorf("ClaudeSessionID = %q, want %q", got.ClaudeSessionID, wantID)
	}
}

func TestOpenIdempotentMigration(t *testing.T) {
	dir := t.TempDir()

	s1, err := directorsess.Open(dir)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	sess, err := s1.Create(context.Background(), "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s1.SetUserEmail(context.Background(), sess.ID, "bob@example.com"); err != nil {
		t.Fatalf("SetUserEmail: %v", err)
	}
	const wantClaudeSessionID = "6f2c5e6a-6a1b-4e6a-9c2a-0b6f2c5e6a6a"
	if err := s1.SetClaudeSessionID(context.Background(), sess.ID, wantClaudeSessionID); err != nil {
		t.Fatalf("SetClaudeSessionID: %v", err)
	}
	s1.Shutdown()

	// Second Open must not fail ("duplicate column name" is tolerated).
	s2, err := directorsess.Open(dir)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer s2.Shutdown()

	got, err := s2.Get(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if got.UserEmail != "bob@example.com" {
		t.Errorf("UserEmail after reopen = %q, want bob@example.com", got.UserEmail)
	}
	if got.ClaudeSessionID != wantClaudeSessionID {
		t.Errorf("ClaudeSessionID after reopen = %q, want %q", got.ClaudeSessionID, wantClaudeSessionID)
	}

	// A pre-existing row created before the column existed on disk still
	// opens without error or data loss — simulated here by a session that
	// never had SetClaudeSessionID called; its column defaults to ''.
	legacySess, err := s2.Create(context.Background(), "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("Create legacy-shaped session: %v", err)
	}
	legacyGot, err := s2.Get(context.Background(), legacySess.ID)
	if err != nil {
		t.Fatalf("Get legacy-shaped session: %v", err)
	}
	if legacyGot.ClaudeSessionID != "" {
		t.Errorf("ClaudeSessionID for session with no stored UUID = %q, want empty", legacyGot.ClaudeSessionID)
	}
}

func TestCreateKindRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	bug, err := s.CreateKind(ctx, directorsess.KindBugReport, "claude-director", true, "Report the crash", "win-bug")
	if err != nil {
		t.Fatalf("CreateKind(bug_report): %v", err)
	}
	if bug.Kind != directorsess.KindBugReport {
		t.Errorf("CreateKind returned Kind = %q, want bug_report", bug.Kind)
	}

	dirKind, err := s.CreateKind(ctx, directorsess.KindDirector, "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("CreateKind(director): %v", err)
	}
	if dirKind.Kind != directorsess.KindDirector {
		t.Errorf("CreateKind returned Kind = %q, want director", dirKind.Kind)
	}

	// The unchanged Create keeps producing director-kind sessions.
	plain, err := s.Create(ctx, "claude-director", false, "plain", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if plain.Kind != directorsess.KindDirector {
		t.Errorf("Create returned Kind = %q, want director", plain.Kind)
	}

	got, err := s.Get(ctx, bug.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != directorsess.KindBugReport {
		t.Errorf("Get Kind = %q, want bug_report", got.Kind)
	}

	list, err := s.List(ctx, true)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	kinds := make(map[string]string, len(list))
	for _, sess := range list {
		kinds[sess.ID] = sess.Kind
	}
	if kinds[bug.ID] != directorsess.KindBugReport {
		t.Errorf("List Kind for bug session = %q, want bug_report", kinds[bug.ID])
	}
	if kinds[dirKind.ID] != directorsess.KindDirector {
		t.Errorf("List Kind for director session = %q, want director", kinds[dirKind.ID])
	}
	if kinds[plain.ID] != directorsess.KindDirector {
		t.Errorf("List Kind for Create session = %q, want director", kinds[plain.ID])
	}
}

// TestCreateKindRejectsInvalidKind verifies that CreateKind refuses any kind
// other than the two valid values (including the empty string and
// case/space variants), returns an error matching ErrInvalidKind, and leaves
// no session row behind.
func TestCreateKindRejectsInvalidKind(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	for _, kind := range []string{"agent", "", "BUG_REPORT", "Bug_Report", "director ", "bug-report"} {
		sess, err := s.CreateKind(ctx, kind, "claude-director", false, "", "")
		if !errors.Is(err, directorsess.ErrInvalidKind) {
			t.Errorf("CreateKind(%q) error = %v, want ErrInvalidKind", kind, err)
		}
		if sess.ID != "" {
			t.Errorf("CreateKind(%q) returned session %q, want zero Session", kind, sess.ID)
		}
	}

	list, err := s.List(ctx, true)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("List after rejected CreateKind calls = %d rows, want 0", len(list))
	}

	// The valid kinds still create rows after the rejections.
	valid, err := s.CreateKind(ctx, directorsess.KindBugReport, "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("CreateKind(bug_report) after rejections: %v", err)
	}
	if valid.Kind != directorsess.KindBugReport {
		t.Errorf("CreateKind(bug_report) returned Kind = %q, want bug_report", valid.Kind)
	}
}

// TestOpenMigratesLegacyDBWithoutKindColumn hand-builds a database with the
// pre-kind sessions schema (the state every directorsess DB was in before
// bug-report sessions existed), points Open at it, and verifies the migration
// adds the column with rows reading back as "director". A second Open on the
// same directory must also succeed — the ALTER is guarded against duplicate
// column errors.
func TestOpenMigratesLegacyDBWithoutKindColumn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbDir := filepath.Join(dir, ".orcha", "director_sessions")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	dbPath := filepath.Join(dbDir, "db.sqlite")

	legacyDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	legacySchema := `
CREATE TABLE IF NOT EXISTS sessions (
    id               TEXT PRIMARY KEY,
    label            TEXT NOT NULL,
    agent_name       TEXT NOT NULL,
    plan_mode        INTEGER NOT NULL DEFAULT 0,
    status           TEXT NOT NULL,
    tmux_window      TEXT NOT NULL,
    started_at       DATETIME NOT NULL,
    last_activity_at DATETIME NOT NULL,
    user_email       TEXT NOT NULL DEFAULT '',
    claude_session_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS messages (
    session_id TEXT NOT NULL REFERENCES sessions(id),
    seq        INTEGER NOT NULL,
    type       TEXT NOT NULL,
    payload    TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    PRIMARY KEY (session_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_messages_session_seq ON messages(session_id, seq);
`
	if _, err := legacyDB.Exec(legacySchema); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	started := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := legacyDB.Exec(
		`INSERT INTO sessions (id, label, agent_name, plan_mode, status, tmux_window, started_at, last_activity_at, user_email, claude_session_id)
		 VALUES (?, ?, ?, ?, 'active', ?, ?, ?, 'legacy@example.com', '')`,
		"d-legacy", "legacy session", "claude-director", 0, "win", started, started); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// Open must migrate the legacy DB without error.
	s1, err := directorsess.Open(dir)
	if err != nil {
		t.Fatalf("Open on legacy db: %v", err)
	}
	got, err := s1.Get(ctx, "d-legacy")
	if err != nil {
		t.Fatalf("Get legacy row: %v", err)
	}
	if got.Kind != directorsess.KindDirector {
		t.Errorf("legacy row Kind = %q, want director (column default)", got.Kind)
	}
	if err := s1.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// A second Open must also succeed: the migration is idempotent.
	s2, err := directorsess.Open(dir)
	if err != nil {
		t.Fatalf("second Open on legacy db: %v", err)
	}
	defer s2.Shutdown()
	got2, err := s2.Get(ctx, "d-legacy")
	if err != nil {
		t.Fatalf("Get legacy row after reopen: %v", err)
	}
	if got2.Kind != directorsess.KindDirector {
		t.Errorf("legacy row Kind after reopen = %q, want director", got2.Kind)
	}

	// The migrated table still accepts new sessions of both kinds.
	created, err := s2.CreateKind(ctx, directorsess.KindBugReport, "claude-director", false, "", "")
	if err != nil {
		t.Fatalf("CreateKind after migration: %v", err)
	}
	fresh, err := s2.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get after migration: %v", err)
	}
	if fresh.Kind != directorsess.KindBugReport {
		t.Errorf("new session Kind after migration = %q, want bug_report", fresh.Kind)
	}
}
