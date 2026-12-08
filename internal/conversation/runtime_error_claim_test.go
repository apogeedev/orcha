package conversation

import (
	"context"
	"testing"
	"time"
)

func seedRuntimeErrors(t *testing.T, s *Store, cardID string, sourceIDs ...string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	events := []MessageEvent{{
		Role:         "assistant",
		PayloadJSON:  `{"type":"assistant"}`,
		RenderedText: "hello\n",
		Ts:           time.Unix(1, 0).UTC(),
		SourceID:     "oc:part:p1",
	}}
	for i, id := range sourceIDs {
		events = append(events, MessageEvent{
			Role:         RoleRuntimeError,
			PayloadJSON:  `{"type":"runtime_error","name":"APIError","statusCode":429}`,
			RenderedText: "ERROR[APIError]\n",
			Ts:           time.Unix(int64(2+i), 0).UTC(),
			SourceID:     id,
		})
	}
	if err := s.RegisterCapture(ctx, "@"+cardID, cardID, "/tmp/"+cardID+".log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	if err := s.AppendMessages(ctx, cardID, "@"+cardID, "history\n", events, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
}

func TestUnhandledRuntimeErrorsReturnsOnlyUnclaimedErrorRows(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	seedRuntimeErrors(t, s, "c-1", "oc:msgerr:m1", "oc:msgerr:m2")

	rows, err := s.UnhandledRuntimeErrors(ctx, "c-1")
	if err != nil {
		t.Fatalf("UnhandledRuntimeErrors: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (assistant rows must be excluded): %+v", len(rows), rows)
	}
	if rows[0].SourceID != "oc:msgerr:m1" || rows[1].SourceID != "oc:msgerr:m2" {
		t.Fatalf("rows out of order: %q, %q", rows[0].SourceID, rows[1].SourceID)
	}
	if rows[0].Role != RoleRuntimeError || rows[0].PayloadJSON == "" {
		t.Fatalf("row missing role/payload: %+v", rows[0])
	}

	claimed, err := s.ClaimRuntimeError(ctx, "c-1", "oc:msgerr:m1", time.Now())
	if err != nil {
		t.Fatalf("ClaimRuntimeError: %v", err)
	}
	if !claimed {
		t.Fatal("first ClaimRuntimeError = false, want true")
	}

	rows, err = s.UnhandledRuntimeErrors(ctx, "c-1")
	if err != nil {
		t.Fatalf("UnhandledRuntimeErrors: %v", err)
	}
	if len(rows) != 1 || rows[0].SourceID != "oc:msgerr:m2" {
		t.Fatalf("rows after claim = %+v, want only oc:msgerr:m2", rows)
	}
}

func TestClaimRuntimeErrorIsExactlyOnce(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	seedRuntimeErrors(t, s, "c-1", "oc:msgerr:m1")

	now := time.Now()
	first, err := s.ClaimRuntimeError(ctx, "c-1", "oc:msgerr:m1", now)
	if err != nil {
		t.Fatalf("ClaimRuntimeError: %v", err)
	}
	second, err := s.ClaimRuntimeError(ctx, "c-1", "oc:msgerr:m1", now)
	if err != nil {
		t.Fatalf("ClaimRuntimeError (repeat): %v", err)
	}
	if !first || second {
		t.Fatalf("claims = (%v, %v), want (true, false)", first, second)
	}

	// A different card with the same source ID is a distinct error.
	other, err := s.ClaimRuntimeError(ctx, "c-2", "oc:msgerr:m1", now)
	if err != nil {
		t.Fatalf("ClaimRuntimeError (other card): %v", err)
	}
	if !other {
		t.Fatal("claim for a different card = false, want true")
	}

	if empty, err := s.ClaimRuntimeError(ctx, "c-1", "  ", now); err != nil || empty {
		t.Fatalf("ClaimRuntimeError(empty source) = (%v, %v), want (false, nil)", empty, err)
	}
}

func TestClaimSurvivesReopen(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	seedRuntimeErrors(t, s, "c-1", "oc:msgerr:m1")
	if claimed, err := s.ClaimRuntimeError(ctx, "c-1", "oc:msgerr:m1", time.Now()); err != nil || !claimed {
		t.Fatalf("ClaimRuntimeError = (%v, %v)", claimed, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Daemon restart: the same database must still report the error handled.
	reopened, err := Open(root)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { reopened.Close() })
	rows, err := reopened.UnhandledRuntimeErrors(ctx, "c-1")
	if err != nil {
		t.Fatalf("UnhandledRuntimeErrors after reopen: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows after reopen = %+v, want none", rows)
	}
}

func TestUnhandledRuntimeErrorsSkipsRowsWithoutSourceIdentity(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	if _, err := s.GetOrCreateConversation(ctx, "c-1", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, "@c-1", "c-1", "/tmp/c-1.log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	if err := s.AppendMessages(ctx, "c-1", "@c-1", "history\n", []MessageEvent{{
		Role:         RoleRuntimeError,
		PayloadJSON:  `{"type":"runtime_error"}`,
		RenderedText: "ERROR\n",
		Ts:           time.Unix(1, 0).UTC(),
	}}, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	rows, err := s.UnhandledRuntimeErrors(ctx, "c-1")
	if err != nil {
		t.Fatalf("UnhandledRuntimeErrors: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %+v, want none: a row with no stable identity cannot be handled exactly once", rows)
	}
}

func TestUnhandledEventsByRoleAndClaimHandledEventGeneralizeAcrossRoles(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	cardID := "c-turnfinish"
	if _, err := s.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := s.RegisterCapture(ctx, "@"+cardID, cardID, "/tmp/"+cardID+".log"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	events := []MessageEvent{
		{
			Role:         RoleTurnFinish,
			PayloadJSON:  `{"type":"turn_finish","reason":"stop"}`,
			RenderedText: "",
			Ts:           time.Unix(1, 0).UTC(),
			SourceID:     "oc:part:p1",
		},
		{
			Role:         RoleTurnFinish,
			PayloadJSON:  `{"type":"turn_finish","reason":"stop"}`,
			RenderedText: "",
			Ts:           time.Unix(2, 0).UTC(),
			SourceID:     "oc:part:p2",
		},
		{
			// No stable identity: must never be returned.
			Role:         RoleTurnFinish,
			PayloadJSON:  `{"type":"turn_finish","reason":"stop"}`,
			RenderedText: "",
			Ts:           time.Unix(3, 0).UTC(),
		},
	}
	if err := s.AppendMessages(ctx, cardID, "@"+cardID, "", events, 0); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	rows, err := s.UnhandledEventsByRole(ctx, cardID, RoleTurnFinish)
	if err != nil {
		t.Fatalf("UnhandledEventsByRole: %v", err)
	}
	if len(rows) != 2 || rows[0].SourceID != "oc:part:p1" || rows[1].SourceID != "oc:part:p2" {
		t.Fatalf("rows = %+v, want [p1, p2] in order", rows)
	}

	// Two concurrent claimers of the same (card, source): exactly one wins.
	first, err := s.ClaimHandledEvent(ctx, cardID, "oc:part:p1", time.Now())
	if err != nil {
		t.Fatalf("ClaimHandledEvent: %v", err)
	}
	second, err := s.ClaimHandledEvent(ctx, cardID, "oc:part:p1", time.Now())
	if err != nil {
		t.Fatalf("ClaimHandledEvent (repeat): %v", err)
	}
	if !first || second {
		t.Fatalf("claims = (%v, %v), want (true, false)", first, second)
	}

	rows, err = s.UnhandledEventsByRole(ctx, cardID, RoleTurnFinish)
	if err != nil {
		t.Fatalf("UnhandledEventsByRole after claim: %v", err)
	}
	if len(rows) != 1 || rows[0].SourceID != "oc:part:p2" {
		t.Fatalf("rows after claim = %+v, want only p2", rows)
	}

	// A different role sees nothing, proving the role filter works.
	other, err := s.UnhandledEventsByRole(ctx, cardID, RoleRuntimeError)
	if err != nil {
		t.Fatalf("UnhandledEventsByRole(other role): %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("other-role rows = %+v, want none", other)
	}
}

// TestUnhandledRuntimeErrorsSkipsCodexAndClaudeRows keeps Codex and Claude
// failures out of opencode recovery, which reads the same role and can see
// them after a card switches runtime.
func TestUnhandledRuntimeErrorsSkipsCodexAndClaudeRows(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	seedRuntimeErrors(t, s, "c-1", "oc:msgerr:m1")
	events := append(parseCodexEvents([]byte(codexLimitLine)), parseClaudeEvents([]byte(claudeLimitLine))...)
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if err := s.AppendMessages(ctx, "c-1", "@c-1", "", events, 0); err != nil {
		t.Fatal(err)
	}
	rows, err := s.UnhandledRuntimeErrors(ctx, "c-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SourceID != "oc:msgerr:m1" {
		t.Fatalf("rows = %+v, want only the opencode row", rows)
	}
}
