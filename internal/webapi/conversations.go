package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"orcha/internal/conversation"
	"orcha/internal/runtime/workingstatus"
)

const defaultMessagesLimit int64 = 1000

const defaultConversationLimit int64 = 65536

// ConversationSummary is one row returned by GET /api/conversations.
type ConversationSummary struct {
	CardID      string    `json:"card_id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	UpdatedAt   time.Time `json:"updated_at"`
	Length      int64     `json:"length"`
}

// ConversationPage is returned by GET /api/conversation/{cardID}?offset=<int>&limit=<int>.
//
// JSON shape:
// { card_id: string, title: string, description: string, total_length: int64, offset: int64, content: string }
type ConversationPage struct {
	CardID      string `json:"card_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	TotalLength int64  `json:"total_length"`
	Offset      int64  `json:"offset"`
	Content     string `json:"content"`
}

// ConversationsHandler returns an http.Handler for GET /api/conversations.
func ConversationsHandler(store *conversation.Store, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := buildConversations(r.Context(), store)
		if err != nil {
			logger.Warn("api.conversations.error", "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

// ConversationHandler returns an http.Handler for GET /api/conversation/{cardID}.
func ConversationHandler(store *conversation.Store, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cardID, err := cardIDFromConversationPath(r.URL.Path)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err)
			return
		}
		resp, err := buildConversationPage(r.Context(), store, cardID, r.URL.Query())
		if err != nil {
			logger.Warn("api.conversation.error", "card_id", cardID, "err", err)
			if errors.Is(err, sql.ErrNoRows) {
				writeJSONError(w, http.StatusNotFound, err)
				return
			}
			if errors.Is(err, errInvalidConversationRange) {
				writeJSONError(w, http.StatusBadRequest, err)
				return
			}
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

func buildConversations(ctx context.Context, store *conversation.Store) ([]ConversationSummary, error) {
	if store == nil {
		return nil, errors.New("webapi: conversation store is required")
	}
	conversations, err := store.ListConversations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ConversationSummary, 0, len(conversations))
	for _, c := range conversations {
		out = append(out, ConversationSummary{
			CardID:      c.CardID,
			Title:       c.Title,
			Description: c.Description,
			UpdatedAt:   c.UpdatedAt,
			Length:      int64(len(c.RawHistory)),
		})
	}
	return out, nil
}

func buildConversationPage(ctx context.Context, store *conversation.Store, cardID string, values url.Values) (ConversationPage, error) {
	if store == nil {
		return ConversationPage{}, errors.New("webapi: conversation store is required")
	}
	conv, err := store.GetConversation(ctx, cardID)
	if err != nil {
		return ConversationPage{}, err
	}
	offset, limit, err := parseConversationRange(values)
	if err != nil {
		return ConversationPage{}, err
	}
	total := int64(len(conv.RawHistory))
	content := ""
	if offset < total && limit > 0 {
		end := offset + limit
		if end < offset || end > total {
			end = total
		}
		content = conv.RawHistory[int(offset):int(end)]
	}
	return ConversationPage{
		CardID:      conv.CardID,
		Title:       conv.Title,
		Description: conv.Description,
		TotalLength: total,
		Offset:      offset,
		Content:     content,
	}, nil
}

var errInvalidConversationRange = errors.New("webapi: invalid conversation range")

func parseConversationRange(values url.Values) (offset int64, limit int64, err error) {
	offset, err = parseConversationNonNegative(values.Get("offset"))
	if err != nil {
		return 0, 0, err
	}
	if strings.TrimSpace(values.Get("limit")) == "" {
		return offset, defaultConversationLimit, nil
	}
	limit, err = parseConversationNonNegative(values.Get("limit"))
	if err != nil {
		return 0, 0, err
	}
	return offset, limit, nil
}

func parseConversationNonNegative(raw string) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return 0, errInvalidConversationRange
	}
	return n, nil
}

func cardIDFromConversationPath(path string) (string, error) {
	const prefix = "/api/conversation/"
	if !strings.HasPrefix(path, prefix) {
		return "", errors.New("not found")
	}
	encoded := strings.TrimPrefix(path, prefix)
	if strings.TrimSpace(encoded) == "" || strings.Contains(encoded, "/") {
		return "", errors.New("not found")
	}
	decoded, err := url.PathUnescape(encoded)
	if err != nil {
		return "", errInvalidConversationRange
	}
	if strings.TrimSpace(decoded) == "" {
		return "", errors.New("not found")
	}
	return decoded, nil
}

// WorkingStatusFn resolves the current working status for a given cardID.
// It returns a zero Status when the agent is idle or the lookup fails.
// A nil WorkingStatusFn always returns inactive status.
type WorkingStatusFn func(ctx context.Context, cardID string) workingstatus.Status

// WorkingStatusJSON is the "working" field in MessagesResponse.
type WorkingStatusJSON struct {
	Active         bool   `json:"active"`
	ElapsedSeconds int    `json:"elapsedSeconds"`
	Label          string `json:"label"`
}

func toWorkingStatusJSON(s workingstatus.Status) WorkingStatusJSON {
	return WorkingStatusJSON{
		Active:         s.Working,
		ElapsedSeconds: s.ElapsedSeconds,
		Label:          s.Label,
	}
}

// MessageRow is one element in the MessagesResponse array.
type MessageRow struct {
	Seq          int64           `json:"seq"`
	Ts           time.Time       `json:"ts"`
	Role         string          `json:"role"`
	ToolName     *string         `json:"tool_name"`
	Payload      json.RawMessage `json:"payload"`
	RenderedText string          `json:"rendered_text"`
}

// MessagesResponse is returned by GET /api/conversation/{cardID}/messages.
type MessagesResponse struct {
	Messages   []MessageRow      `json:"messages"`
	TotalCount int64             `json:"total_count"`
	Working    WorkingStatusJSON `json:"working"`
}

// MessagesHandler returns an http.Handler for
// GET /api/conversation/{cardID}/messages?since=<seq>&limit=<n>.
// {cardID} is read from the Go 1.22 path-value "cardID".
// workingFn is optional; when nil, the "working" field is always inactive.
func MessagesHandler(store *conversation.Store, workingFn WorkingStatusFn, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cardID := r.PathValue("cardID")
		if strings.TrimSpace(cardID) == "" {
			writeJSONError(w, http.StatusNotFound, errors.New("not found"))
			return
		}
		resp, err := buildMessagesPage(r.Context(), store, cardID, workingFn, r.URL.Query())
		if err != nil {
			logger.Warn("api.messages.error", "card_id", cardID, "err", err)
			if errors.Is(err, errInvalidConversationRange) {
				writeJSONError(w, http.StatusBadRequest, err)
				return
			}
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

func buildMessagesPage(ctx context.Context, store *conversation.Store, cardID string, workingFn WorkingStatusFn, values url.Values) (MessagesResponse, error) {
	if store == nil {
		return MessagesResponse{}, errors.New("webapi: conversation store is required")
	}
	since, err := parseConversationNonNegative(values.Get("since"))
	if err != nil {
		return MessagesResponse{}, err
	}
	limit := defaultMessagesLimit
	if values.Get("limit") != "" {
		limit, err = parseConversationNonNegative(values.Get("limit"))
		if err != nil {
			return MessagesResponse{}, err
		}
		// Explicit limit=0 means "return zero rows"; the default only applies
		// when the parameter is omitted entirely.
	}

	msgs, total, err := store.ListMessages(ctx, cardID, since, limit)
	if err != nil {
		return MessagesResponse{}, err
	}

	rows := make([]MessageRow, 0, len(msgs))
	for _, m := range msgs {
		row := MessageRow{
			Seq:          m.Seq,
			Ts:           m.Ts,
			Role:         m.Role,
			RenderedText: m.RenderedText,
		}
		if m.ToolName != "" {
			tn := m.ToolName
			row.ToolName = &tn
		}
		row.Payload = json.RawMessage(m.PayloadJSON)
		if !json.Valid(row.Payload) {
			row.Payload = json.RawMessage(`null`)
		}
		rows = append(rows, row)
	}
	var working WorkingStatusJSON
	if workingFn != nil {
		working = toWorkingStatusJSON(workingFn(ctx, cardID))
	}
	return MessagesResponse{
		Messages:   rows,
		TotalCount: total,
		Working:    working,
	}, nil
}
