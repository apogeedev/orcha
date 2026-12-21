package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"
)

func TestIssueDetailHandler(t *testing.T) {
	t.Parallel()
	rec := Record{
		ID:          "orcha-42",
		Title:       "[programmer] sample",
		Status:      "in_progress",
		Description: "the description",
		Dependencies: []Record{
			{ID: "orcha-1", Title: "first dep", Status: "closed"},
			{ID: "orcha-2", Title: "second dep", Status: "open"},
		},
	}
	lister := &fakeLister{shown: map[string]Record{"orcha-42": rec}}

	cases := []struct {
		name       string
		path       string
		wantStatus int
		// asserts run only when wantStatus == 200
		assert func(t *testing.T, body IssueDetail)
	}{
		{
			name:       "happy path with deps",
			path:       "/api/issue/orcha-42",
			wantStatus: http.StatusOK,
			assert: func(t *testing.T, body IssueDetail) {
				if body.ID != "orcha-42" || body.Title != "[programmer] sample" || body.Status != "in_progress" {
					t.Errorf("body = %+v", body)
				}
				if body.Description != "the description" {
					t.Errorf("description = %q", body.Description)
				}
				if len(body.Deps) != 2 {
					t.Fatalf("deps len = %d, want 2", len(body.Deps))
				}
				if body.Deps[0] != (IssueDep{ID: "orcha-1", Title: "first dep", Status: "closed"}) {
					t.Errorf("deps[0] = %+v", body.Deps[0])
				}
				if body.Deps[1] != (IssueDep{ID: "orcha-2", Title: "second dep", Status: "open"}) {
					t.Errorf("deps[1] = %+v", body.Deps[1])
				}
			},
		},
		{
			name:       "empty id is 400",
			path:       "/api/issue/",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "id with slash is 400",
			path:       "/api/issue/orcha-42/extra",
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := IssueDetailHandler(lister, nil)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			if tc.assert != nil {
				var body IssueDetail
				if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				tc.assert(t, body)
			} else {
				// error responses must include an error field.
				if !strings.Contains(rr.Body.String(), `"error"`) {
					t.Errorf("error body missing error field: %s", rr.Body.String())
				}
			}
		})
	}
}

func TestIssueDetailHandler_OwnerPassthrough(t *testing.T) {
	t.Parallel()
	rec := Record{
		ID:    "orcha-55",
		Title: "test card",
		Owner: "creator@example.com",
	}
	lister := &fakeLister{shown: map[string]Record{"orcha-55": rec}}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/orcha-55", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var body IssueDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Owner != "creator@example.com" {
		t.Errorf("owner = %q, want %q", body.Owner, "creator@example.com")
	}
}

func TestIssueDetailHandler_RoleRuntimeModelEffortFromLabels(t *testing.T) {
	t.Parallel()
	rec := Record{
		ID:     "orcha-77",
		Title:  "test card",
		Labels: []string{"role:programmer", "runtime:claude", "launched-agent:claude-director", "model:opus", "effort:high"},
	}
	lister := &fakeLister{shown: map[string]Record{"orcha-77": rec}}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/orcha-77", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var body IssueDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Role != "programmer" || body.Runtime != "claude" || body.Model != "opus" || body.Effort != "high" {
		t.Errorf("got Role=%q Runtime=%q Model=%q Effort=%q, want programmer/claude/opus/high",
			body.Role, body.Runtime, body.Model, body.Effort)
	}
}

func TestIssueDetailHandler_BDError(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{err: errors.New("bd boom")}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/orcha-99", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rr.Code, rr.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !strings.Contains(body.Error, "bd boom") {
		t.Errorf("error = %q", body.Error)
	}
}

func TestIssueDetailHandler_HumanFlag(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{shown: map[string]Record{
		"orcha-human":  {ID: "orcha-human", Title: "escalated", Labels: []string{"human"}},
		"orcha-normal": {ID: "orcha-normal", Title: "ordinary"},
	}}

	for _, tc := range []struct {
		id         string
		wantHuman  bool
		wantReason string
	}{
		{id: "orcha-human", wantHuman: true, wantReason: ""},
		{id: "orcha-normal", wantHuman: false, wantReason: ""},
	} {
		h := IssueDetailHandler(lister, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/issue/"+tc.id, nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status = %d; body=%s", tc.id, rr.Code, rr.Body.String())
		}
		var body IssueDetail
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: unmarshal: %v", tc.id, err)
		}
		if body.Human != tc.wantHuman {
			t.Errorf("%s: Human = %v, want %v", tc.id, body.Human, tc.wantHuman)
		}
		// fakeLister does not implement issueNoteLister; the handler must
		// still respond successfully with an empty reason (acceptance #8).
		if body.EscalationReason != tc.wantReason {
			t.Errorf("%s: EscalationReason = %q, want %q", tc.id, body.EscalationReason, tc.wantReason)
		}
	}
}

func TestStoreListerIssueDetail_EscalationReasonFromNotes(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	card := mustCreateWebAPITestCard(t, store, "impl card")
	if _, err := store.AddNote(ctx, card.ID, "an earlier, unrelated note"); err != nil {
		t.Fatalf("AddNote: %v", err)
	}
	if _, err := store.HumanCard(ctx, card.ID, "", "review round 11 exceeds the cap of 10; human decision needed"); err != nil {
		t.Fatalf("HumanCard: %v", err)
	}

	lister := &StoreLister{Store: store}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/"+card.ID, nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var body IssueDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !body.Human {
		t.Fatal("Human = false, want true after HumanCard")
	}
	if body.EscalationReason != "review round 11 exceeds the cap of 10; human decision needed" {
		t.Errorf("EscalationReason = %q, want the most recent (escalation) note", body.EscalationReason)
	}
}

func TestStoreListerIssueDetail_Attachments(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	card := mustCreateWebAPITestCard(t, store, "impl card")

	db := store.DB()
	first, err := db.AddAttachment(ctx, bdd.AddAttachment{CardID: card.ID, Filename: "first.png", MimeType: "image/png", Data: []byte("first-bytes")})
	if err != nil {
		t.Fatalf("AddAttachment: %v", err)
	}
	second, err := db.AddAttachment(ctx, bdd.AddAttachment{CardID: card.ID, Filename: "second.txt", MimeType: "text/plain", Data: []byte("second-bytes")})
	if err != nil {
		t.Fatalf("AddAttachment: %v", err)
	}

	lister := &StoreLister{Store: store}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/"+card.ID, nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var body IssueDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(body.Attachments) != 2 {
		t.Fatalf("attachments len = %d, want 2", len(body.Attachments))
	}
	want := []IssueAttachment{
		{UUID: first.UUID, Filename: "first.png", MimeType: "image/png", Size: int64(len("first-bytes"))},
		{UUID: second.UUID, Filename: "second.txt", MimeType: "text/plain", Size: int64(len("second-bytes"))},
	}
	if body.Attachments[0] != want[0] || body.Attachments[1] != want[1] {
		t.Errorf("attachments = %+v, want %+v", body.Attachments, want)
	}
}

func TestIssueDetailHandler_NoAttachmentsKeyOmitted(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	card := mustCreateWebAPITestCard(t, store, "no attachments")

	lister := &StoreLister{Store: store}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/"+card.ID, nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `"attachments"`) {
		t.Errorf("expected no attachments key, got body=%s", rr.Body.String())
	}
}

func TestIssueDetailHandler_FakeListerWithoutAttachmentSupport(t *testing.T) {
	t.Parallel()
	rec := Record{ID: "orcha-42", Title: "sample"}
	lister := &fakeLister{shown: map[string]Record{"orcha-42": rec}}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/orcha-42", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var body IssueDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Attachments != nil {
		t.Errorf("attachments = %+v, want nil", body.Attachments)
	}
}

func TestStoreListerShowIncludesParentsAsDependencies(t *testing.T) {
	t.Parallel()
	store := newWebAPITestTrackerStore(t)
	ctx := context.Background()
	dep := mustCreateWebAPITestCard(t, store, "dep card")
	card := mustCreateWebAPITestCard(t, store, "impl card")
	if err := store.AddParent(ctx, card.ID, dep.ID); err != nil {
		t.Fatalf("AddParent: %v", err)
	}

	lister := &StoreLister{Store: store}
	rec, err := lister.Show(ctx, card.ID)
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if rec.ID != card.ID || len(rec.Dependencies) != 1 || rec.Dependencies[0].ID != dep.ID {
		t.Fatalf("rec = %+v", rec)
	}
}
