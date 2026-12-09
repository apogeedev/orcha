package webapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestAgentSearchHandlerFiltersSortsAndSearchesClosedIssues(t *testing.T) {
	t.Parallel()
	closed := []Record{
		closedSearchRecord("orcha-old", "[programmer] old archived", 1),
		closedSearchRecord("orcha-abc", "[programmer] archived abc", 5),
		closedSearchRecord("orcha-042", "[qa] numeric id", 4),
		closedSearchRecord("orcha-queue", "[programmer] fix Queue leak", 3),
		closedSearchRecord("orcha-new", "[it] latest archived", 6),
		closedSearchRecord("orcha-mid", "[director] middle archived", 2),
		{ID: "orcha-open", Title: "[programmer] open", Status: "open", UpdatedAt: searchTime(9)},
		{ID: "orcha-progress", Title: "[programmer] in progress", Status: "in_progress", UpdatedAt: searchTime(8)},
		{ID: "orcha-review", Title: "[qa] review", Status: "awaiting_review", UpdatedAt: searchTime(7)},
	}
	cases := []struct {
		name string
		path string
		want []string
	}{
		{
			name: "empty query returns recent closed limited by updated_at",
			path: "/api/agents/search?limit=3",
			want: []string{"orcha-new", "orcha-abc", "orcha-042"},
		},
		{
			name: "id substring",
			path: "/api/agents/search?q=abc",
			want: []string{"orcha-abc"},
		},
		{
			name: "title substring case insensitive",
			path: "/api/agents/search?q=Queue",
			want: []string{"orcha-queue"},
		},
		{
			name: "bare id substring",
			path: "/api/agents/search?q=042",
			want: []string{"orcha-042"},
		},
		{
			name: "no matches",
			path: "/api/agents/search?q=xyz",
			want: []string{},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rr := serveAgentSearch(t, &fakeLister{closed: closed}, tc.path)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			resp := decodeAgentSearchResponse(t, rr)
			if got := agentSearchResultIDs(resp.Results); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ids = %#v, want %#v", got, tc.want)
			}
			for _, result := range resp.Results {
				if result.Status != "done" {
					t.Fatalf("result status = %q, want done", result.Status)
				}
			}
		})
	}
}

func TestAgentSearchHandlerLimitHandling(t *testing.T) {
	t.Parallel()
	closed := make([]Record, 0, 250)
	for i := 0; i < 250; i++ {
		closed = append(closed, closedSearchRecord(fmt.Sprintf("orcha-%03d", i), "[programmer] archived", i))
	}
	cases := []struct {
		name    string
		limit   string
		wantLen int
	}{
		{name: "explicit limit", limit: "2", wantLen: 2},
		{name: "zero uses default", limit: "0", wantLen: defaultAgentSearchLimit},
		{name: "negative uses default", limit: "-5", wantLen: defaultAgentSearchLimit},
		{name: "too large clamps", limit: "9999", wantLen: maxAgentSearchLimit},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rr := serveAgentSearch(t, &fakeLister{closed: closed}, "/api/agents/search?limit="+tc.limit)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			resp := decodeAgentSearchResponse(t, rr)
			if len(resp.Results) != tc.wantLen {
				t.Fatalf("len(results) = %d, want %d", len(resp.Results), tc.wantLen)
			}
			if len(resp.Results) > 1 && resp.Results[0].ID != "orcha-249" {
				t.Fatalf("first result = %q, want newest orcha-249", resp.Results[0].ID)
			}
		})
	}
}

func TestAgentSearchHandlerListerErrorReturnsEmpty500(t *testing.T) {
	t.Parallel()
	rr := serveAgentSearch(t, &fakeLister{err: errors.New("boom")}, "/api/agents/search")
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}
	if rr.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rr.Body.String())
	}
}

func TestAgentSearchHandlerRejectsNonGET(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		method := method
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(method, "/api/agents/search", nil)
			rr := httptest.NewRecorder()
			AgentSearchHandler(&fakeLister{}, nil).ServeHTTP(rr, req)
			if rr.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want 405", rr.Code)
			}
		})
	}
}

func serveAgentSearch(t *testing.T, lister Lister, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rr := httptest.NewRecorder()
	AgentSearchHandler(lister, nil).ServeHTTP(rr, req)
	return rr
}

func decodeAgentSearchResponse(t *testing.T, rr *httptest.ResponseRecorder) AgentSearchResponse {
	t.Helper()
	var resp AgentSearchResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return resp
}

func agentSearchResultIDs(results []AgentSearchResult) []string {
	ids := make([]string, 0, len(results))
	for _, result := range results {
		ids = append(ids, result.ID)
	}
	return ids
}

func closedSearchRecord(id, title string, updatedOffset int) Record {
	return Record{
		ID:        id,
		Title:     title,
		Status:    "closed",
		UpdatedAt: searchTime(updatedOffset),
	}
}

func searchTime(offset int) time.Time {
	return time.Date(2026, 5, 2, 12, 0, offset, 0, time.UTC)
}

func TestAgentSearchBareIDDemoPrefix(t *testing.T) {
	t.Parallel()
	closed := []Record{
		closedSearchRecord("demo-042", "[qa] demo numeric id", 1),
	}
	rr := serveAgentSearch(t, &fakeLister{closed: closed}, "/api/agents/search?q=042")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	resp := decodeAgentSearchResponse(t, rr)
	ids := agentSearchResultIDs(resp.Results)
	if len(ids) != 1 || ids[0] != "demo-042" {
		t.Fatalf("ids = %#v, want [\"demo-042\"] (bare-ID strip works for non-orcha prefix)", ids)
	}
}
