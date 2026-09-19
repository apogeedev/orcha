package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAgentSearchLimit = 50
	maxAgentSearchLimit     = 200
)

// AgentSearchResult is one archived agent row returned by GET /api/agents/search.
type AgentSearchResult struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// AgentSearchResponse is returned by GET /api/agents/search.
type AgentSearchResponse struct {
	Results []AgentSearchResult `json:"results"`
}

// AgentSearchHandler returns an http.Handler for GET /api/agents/search.
func AgentSearchHandler(lister Lister, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		resp, err := buildAgentSearch(r.Context(), lister, r.URL.Query())
		if err != nil {
			logger.Warn("api.agents.search.error", "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

func buildAgentSearch(ctx context.Context, lister Lister, values url.Values) (AgentSearchResponse, error) {
	if lister == nil {
		return AgentSearchResponse{}, errors.New("webapi: lister is required")
	}
	query := strings.ToLower(strings.TrimSpace(values.Get("q")))
	limit := parseAgentSearchLimit(values.Get("limit"))

	closed, err := lister.Closed(ctx)
	if err != nil {
		return AgentSearchResponse{}, err
	}
	matches := make([]Record, 0, len(closed))
	for _, rec := range closed {
		if rec.Status != "closed" {
			continue
		}
		if query == "" || agentSearchMatches(rec, query) {
			matches = append(matches, rec)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].UpdatedAt.After(matches[j].UpdatedAt)
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}

	results := make([]AgentSearchResult, 0, len(matches))
	for _, rec := range matches {
		results = append(results, AgentSearchResult{
			ID:        rec.ID,
			Title:     rec.Title,
			Status:    "done",
			UpdatedAt: rec.UpdatedAt,
		})
	}
	return AgentSearchResponse{Results: results}, nil
}

func parseAgentSearchLimit(raw string) int {
	if strings.TrimSpace(raw) == "" {
		return defaultAgentSearchLimit
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return defaultAgentSearchLimit
	}
	if n > maxAgentSearchLimit {
		return maxAgentSearchLimit
	}
	return n
}

func agentSearchMatches(rec Record, query string) bool {
	id := strings.ToLower(rec.ID)
	title := strings.ToLower(rec.Title)
	bareID := id
	if i := strings.Index(id, "-"); i >= 0 {
		bareID = id[i+1:]
	}
	return strings.Contains(id, query) ||
		strings.Contains(title, query) ||
		strings.Contains(bareID, query)
}
