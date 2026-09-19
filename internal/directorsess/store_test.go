package directorsess_test

import (
	"context"
	"encoding/json"
	"errors"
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
