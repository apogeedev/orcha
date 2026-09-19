package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"orcha/internal/conversation"
)

func TestConversationsHandlerReturnsUpdatedAtDescending(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	seedConversationWithMeta(t, store, "orcha-old", "old title", "old desc", "old")
	time.Sleep(time.Millisecond)
	seedConversationWithMeta(t, store, conversation.DirectorCardID, "director title", "director desc", "director")
	time.Sleep(time.Millisecond)
	seedConversationWithMeta(t, store, "orcha-new", "new title", "new desc", "newer")

	req := httptest.NewRequest(http.MethodGet, "/api/conversations", nil)
	rr := httptest.NewRecorder()
	ConversationsHandler(store, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var got []ConversationSummary
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ids := make([]string, 0, len(got))
	lengths := map[string]int64{}
	for _, c := range got {
		ids = append(ids, c.CardID)
		lengths[c.CardID] = c.Length
	}
	wantIDs := []string{"orcha-new", conversation.DirectorCardID, "orcha-old"}
	if !reflect.DeepEqual(ids, wantIDs) {
		t.Fatalf("ids = %#v, want %#v", ids, wantIDs)
	}
	if lengths["orcha-new"] != int64(len("newer")) {
		t.Fatalf("length for orcha-new = %d, want %d", lengths["orcha-new"], len("newer"))
	}
}

func TestConversationHandlerReturnsPagedContent(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	seedConversationWithMeta(t, store, "orcha-123", "title", "desc", "0123456789abcdef")

	req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-123?offset=4&limit=6", nil)
	rr := httptest.NewRecorder()
	ConversationHandler(store, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var got ConversationPage
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := ConversationPage{
		CardID:      "orcha-123",
		Title:       "title",
		Description: "desc",
		TotalLength: int64(len("0123456789abcdef")),
		Offset:      4,
		Content:     "456789",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("page = %#v, want %#v", got, want)
	}
}

func TestConversationHandlerUnknownBDCardReturnsNotFound(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)

	req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-missing", nil)
	rr := httptest.NewRecorder()
	ConversationHandler(store, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

func TestConversationHandlerLargeContentStitches(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	raw := strings.Repeat("0123456789abcdef", 70000)
	if len(raw) <= 1<<20 {
		t.Fatalf("test raw length = %d, want > 1MiB", len(raw))
	}
	seedConversationWithMeta(t, store, "orcha-large", "large", "", raw)

	var stitched strings.Builder
	const limit = 65537
	for offset := int64(0); offset < int64(len(raw)); offset += limit {
		req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-large?offset="+strconvInt64(offset)+"&limit="+strconvInt64(limit), nil)
		rr := httptest.NewRecorder()
		ConversationHandler(store, nil).ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("offset %d status = %d, want 200; body=%s", offset, rr.Code, rr.Body.String())
		}
		var got ConversationPage
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("offset %d unmarshal: %v", offset, err)
		}
		if got.TotalLength != int64(len(raw)) {
			t.Fatalf("offset %d total_length = %d, want %d", offset, got.TotalLength, len(raw))
		}
		stitched.WriteString(got.Content)
	}
	if stitched.String() != raw {
		t.Fatal("stitched content did not reproduce raw history")
	}
}

func TestConversationHandlerDefaultLimit(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	raw := strings.Repeat("x", int(defaultConversationLimit)+10)
	seedConversationWithMeta(t, store, "orcha-default", "", "", raw)

	req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-default", nil)
	rr := httptest.NewRecorder()
	ConversationHandler(store, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var got ConversationPage
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Content) != int(defaultConversationLimit) {
		t.Fatalf("content length = %d, want %d", len(got.Content), defaultConversationLimit)
	}
}

func seedConversationWithMeta(t *testing.T, store *conversation.Store, cardID, title, description, raw string) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, cardID, title, description); err != nil {
		t.Fatalf("GetOrCreateConversation() error = %v", err)
	}
	if err := store.AppendOutput(ctx, cardID, raw, conversation.StripANSI(raw)); err != nil {
		t.Fatalf("AppendOutput() error = %v", err)
	}
}

func strconvInt64(n int64) string {
	return strconv.FormatInt(n, 10)
}

func TestMessagesHandlerReturnsRowsInSeqOrder(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-msgs", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "win-msgs", "orcha-msgs", "/tmp/f"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	now := time.Now().UTC()
	events := []conversation.MessageEvent{
		{Role: "user", PayloadJSON: `{"type":"user","msg":"hi"}`, RenderedText: "USER: hi\n\n", Ts: now},
		{Role: "assistant", PayloadJSON: `{"type":"assistant","msg":"ok"}`, RenderedText: "ASSISTANT: ok\n\n", Ts: now},
		{Role: "tool_call", ToolName: "Bash", ToolCallID: "t1", PayloadJSON: `{"type":"tool"}`, RenderedText: "TOOL[Bash] ls\n", Ts: now},
		{Role: "tool_result", ToolCallID: "t1", PayloadJSON: `{"type":"tool_result"}`, RenderedText: "RESULT: ok\n\n", Ts: now},
	}
	if err := store.AppendMessages(ctx, "orcha-msgs", "win-msgs", "USER: hi\n\nASSISTANT: ok\n\nTOOL[Bash] ls\nRESULT: ok\n\n", events, 1); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	// Use Go 1.22 pattern for the test request; MessagesHandler reads PathValue("cardID").
	req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-msgs/messages", nil)
	req.SetPathValue("cardID", "orcha-msgs")
	rr := httptest.NewRecorder()
	MessagesHandler(store, nil, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp MessagesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.TotalCount != 4 {
		t.Fatalf("total_count = %d, want 4", resp.TotalCount)
	}
	if len(resp.Messages) != 4 {
		t.Fatalf("len(messages) = %d, want 4", len(resp.Messages))
	}
	if resp.Messages[0].Seq != 1 || resp.Messages[1].Seq != 2 || resp.Messages[2].Seq != 3 || resp.Messages[3].Seq != 4 {
		t.Fatalf("seqs = %d,%d,%d,%d want 1,2,3,4", resp.Messages[0].Seq, resp.Messages[1].Seq, resp.Messages[2].Seq, resp.Messages[3].Seq)
	}
	if resp.Messages[0].Role != "user" {
		t.Fatalf("messages[0].role = %q, want user", resp.Messages[0].Role)
	}
	if resp.Messages[2].ToolName == nil || *resp.Messages[2].ToolName != "Bash" {
		t.Fatalf("messages[2].tool_name want Bash")
	}
	// tool_result must carry the resolved tool_name from the linked tool_call.
	if resp.Messages[3].ToolName == nil || *resp.Messages[3].ToolName != "Bash" {
		t.Fatalf("messages[3] (tool_result) tool_name want Bash, got %v", resp.Messages[3].ToolName)
	}
	// Payload must be a JSON object, not a string.
	var payloadObj map[string]any
	if err := json.Unmarshal(resp.Messages[0].Payload, &payloadObj); err != nil {
		t.Fatalf("payload must be JSON object: %v", err)
	}
}

func TestMessagesHandlerSinceAndLimit(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-page2", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "win-page2", "orcha-page2", "/tmp/f"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	now := time.Now().UTC()
	var evs []conversation.MessageEvent
	for i := 0; i < 5; i++ {
		evs = append(evs, conversation.MessageEvent{Role: "assistant", PayloadJSON: `{}`, RenderedText: "A\n", Ts: now})
	}
	if err := store.AppendMessages(ctx, "orcha-page2", "win-page2", "", evs, 1); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-page2/messages?since=2&limit=2", nil)
	req.SetPathValue("cardID", "orcha-page2")
	rr := httptest.NewRecorder()
	MessagesHandler(store, nil, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp MessagesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.TotalCount != 5 {
		t.Fatalf("total_count = %d, want 5", resp.TotalCount)
	}
	if len(resp.Messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2", len(resp.Messages))
	}
	if resp.Messages[0].Seq != 3 || resp.Messages[1].Seq != 4 {
		t.Fatalf("seqs = %d,%d want 3,4", resp.Messages[0].Seq, resp.Messages[1].Seq)
	}
}

func TestMessagesHandlerEmptyForUnknownBD(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)

	req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-none/messages", nil)
	req.SetPathValue("cardID", "orcha-none")
	rr := httptest.NewRecorder()
	MessagesHandler(store, nil, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp MessagesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.TotalCount != 0 || len(resp.Messages) != 0 {
		t.Fatalf("expected empty response for unknown bd, got %+v", resp)
	}
}

func TestMessagesHandlerLimitZero(t *testing.T) {
	t.Parallel()
	store := openWebAPITestStore(t)
	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, "orcha-limitz", "t", "d"); err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	if err := store.RegisterCapture(ctx, "win-limitz", "orcha-limitz", "/tmp/f"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	now := time.Now().UTC()
	events := []conversation.MessageEvent{
		{Role: "user", PayloadJSON: `{}`, RenderedText: "USER: hi\n\n", Ts: now},
		{Role: "assistant", PayloadJSON: `{}`, RenderedText: "ASSISTANT: ok\n\n", Ts: now},
	}
	if err := store.AppendMessages(ctx, "orcha-limitz", "win-limitz", "USER: hi\n\nASSISTANT: ok\n\n", events, 1); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	// ?limit=0 must return zero rows but still report total_count.
	req := httptest.NewRequest(http.MethodGet, "/api/conversation/orcha-limitz/messages?limit=0", nil)
	req.SetPathValue("cardID", "orcha-limitz")
	rr := httptest.NewRecorder()
	MessagesHandler(store, nil, nil).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var resp MessagesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.TotalCount != 2 {
		t.Fatalf("total_count = %d, want 2", resp.TotalCount)
	}
	if len(resp.Messages) != 0 {
		t.Fatalf("messages = %d rows, want 0 for limit=0", len(resp.Messages))
	}
}
