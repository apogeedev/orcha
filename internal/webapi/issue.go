package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/apogeedev/bdd"
)

// IssueDep is one direct dependency entry returned alongside an issue detail.
type IssueDep struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

// IssueAttachment is one attachment entry returned alongside an issue detail.
type IssueAttachment struct {
	UUID     string `json:"uuid"`
	Filename string `json:"filename"`
	MimeType string `json:"mimeType"`
	Size     int64  `json:"size"`
}

// IssueDetail is the body of GET /api/issue/{id} and of a successful
// PATCH /api/issue/{id}.
type IssueDetail struct {
	ID string `json:"id"`
	// RuntimeAgent is the RAW runtime:<agent-name> label value (e.g.
	// "claude-director"). Runtime is the family-collapsed form (e.g.
	// "claude") kept for RuntimeChip rendering; the agent dropdown needs the
	// exact agent name to preselect and to round-trip a PATCH.
	RuntimeAgent string `json:"runtimeAgent,omitempty"`
	// EffectiveAgent is the agent the worker runs on, set only on a
	// fallback. Runtime is its family.
	EffectiveAgent   string            `json:"effectiveAgent,omitempty"`
	Fallback         bool              `json:"fallback"`
	RequestedAgent   string            `json:"requestedAgent,omitempty"`
	FallbackFor      string            `json:"fallbackFor,omitempty"`
	RuntimeOverride  string            `json:"runtimeOverride,omitempty"`
	Title            string            `json:"title"`
	Status           string            `json:"status"`
	Description      string            `json:"description"`
	Deps             []IssueDep        `json:"deps"`
	Owner            string            `json:"owner"`
	Role             string            `json:"role,omitempty"`
	Runtime          string            `json:"runtime,omitempty"`
	Model            string            `json:"model,omitempty"`
	Effort           string            `json:"effort,omitempty"`
	Human            bool              `json:"human,omitempty"`
	EscalationReason string            `json:"escalationReason,omitempty"`
	Attachments      []IssueAttachment `json:"attachments,omitempty"`
}

// IssueShower is the subset of Lister used by the issue detail handler.
type IssueShower interface {
	Show(ctx context.Context, id string) (Record, error)
}

// issueNoteLister is implemented by listers backed by a real bdd store
// (StoreLister) that can read a card's notes. Fakes used in unit tests need
// not implement it; IssueDetailHandler omits the escalation reason when it is
// absent, mirroring the reviewRoundLookup pattern in status.go.
type issueNoteLister interface {
	Notes(ctx context.Context, cardID string) ([]bdd.Note, error)
}

// issueAttachmentLister is implemented by listers backed by a real bdd store
// (StoreLister) that can read a card's attachments. Fakes used in unit tests
// need not implement it; IssueDetailHandler omits the attachments field when
// it is absent or listing fails, mirroring the issueNoteLister pattern.
type issueAttachmentLister interface {
	Attachments(ctx context.Context, cardID string) ([]bdd.Attachment, error)
}

// IssueDetailHandler serves /api/issue/{id} by shelling to bd via shower.
//
// id is parsed from the URL path. Empty or slash-bearing ids return 400; bd
// errors return 500 (see writeJSONError).
func IssueDetailHandler(shower IssueShower, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/issue/")
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, errors.New("issue id is required"))
			return
		}
		if strings.ContainsAny(id, "/?#") {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid issue id"))
			return
		}
		rec, err := shower.Show(r.Context(), id)
		if err != nil {
			logger.Warn("api.issue.error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		detail := buildIssueDetail(r.Context(), shower, rec, logger)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(detail)
	})
}

// buildIssueDetail projects a Record into an IssueDetail, enriching it with
// notes (escalation reason) and attachments when shower is backed by a real
// bdd store. Shared by GET /api/issue/{id} and the PATCH /api/issue/{id}
// refreshed-card response so both bodies stay identical in shape.
func buildIssueDetail(ctx context.Context, shower IssueShower, rec Record, logger *slog.Logger) IssueDetail {
	worker := workerAgentOf(rec.Status, rec.Labels)
	detail := IssueDetail{
		Fallback:       worker.fallback,
		RequestedAgent: worker.requested,
		FallbackFor:    worker.fallbackFor,

		RuntimeOverride: runtimeOverrideOf(rec.Labels),

		ID:           rec.ID,
		Title:        rec.Title,
		Status:       rec.Status,
		Description:  rec.Description,
		Deps:         make([]IssueDep, 0, len(rec.Dependencies)),
		Owner:        rec.Owner,
		Role:         resolveRole(rec.Labels),
		RuntimeAgent: requestedAgent(rec.Labels),
		Runtime:      agentRuntime(shower, worker.name),
		Model:        resolveModel(rec.Labels),
		Effort:       resolveEffort(rec.Labels),
		Human:        isHumanLabeled(rec.Labels),
	}
	if detail.Fallback {
		detail.EffectiveAgent = worker.name
	}
	if detail.Human {
		if nl, ok := shower.(issueNoteLister); ok {
			if notes, err := nl.Notes(ctx, rec.ID); err == nil && len(notes) > 0 {
				detail.EscalationReason = notes[len(notes)-1].Body
			}
		}
	}
	if al, ok := shower.(issueAttachmentLister); ok {
		if attachments, err := al.Attachments(ctx, rec.ID); err != nil {
			logger.Warn("api.issue.attachments_error", "id", rec.ID, "err", err)
		} else if len(attachments) > 0 {
			detail.Attachments = make([]IssueAttachment, 0, len(attachments))
			for _, a := range attachments {
				detail.Attachments = append(detail.Attachments, IssueAttachment{
					UUID:     a.UUID,
					Filename: a.Filename,
					MimeType: a.MimeType,
					Size:     a.Size,
				})
			}
		}
	}
	for _, d := range rec.Dependencies {
		detail.Deps = append(detail.Deps, IssueDep{
			ID:     d.ID,
			Title:  d.Title,
			Status: d.Status,
		})
	}
	return detail
}
