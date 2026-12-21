package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/apogeedev/bdd"

	"orcha/internal/agentcfg"
	"orcha/internal/dispatch"
)

// runtimeConfigJSON is the JSON shape of GET /api/runtimes entries. It
// mirrors configJSON (director.go) so the dashboard can feed the response
// straight into ConfigPill, which keys on opt.name.
type runtimeConfigJSON struct {
	Name    string `json:"name"`
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
}

// RuntimesHandler returns an http.Handler for GET /api/runtimes: the
// UNFILTERED list of configured agents. Unlike GET /api/director/configs it
// keeps OpenCode-family agents, because worker cards run them and the card
// agent dropdown would otherwise offer an incomplete list.
func RuntimesHandler(registry *agentcfg.Registry, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents := registry.All()
		out := make([]runtimeConfigJSON, 0, len(agents))
		for _, a := range agents {
			// Family is derived from the agent's name (not the stored
			// Agent.Family field) so the advertised family holds even for a
			// registry entry whose Family disagrees with its name. The
			// parse cannot fail for a registry entry (construction already
			// enforces the name pattern), but fall back to the stored family
			// rather than dropping the agent: this endpoint promises every
			// configured agent.
			fam, err := agentcfg.ParseFamily(a.Name)
			if err != nil {
				logger.Warn("api.runtimes.family_parse", "agent", a.Name, "err", err)
				fam = a.Family
			}
			out = append(out, runtimeConfigJSON{
				Name:    a.Name,
				Runtime: familyToString(fam),
				Model:   a.Model,
				Effort:  a.Effort,
			})
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	})
}

// RuntimeCardStore is the subset of trackerstore.Store the agent PATCH
// handler needs. StoreLister-backed stores satisfy it via the shared daemon
// handle; tests may substitute a fake.
type RuntimeCardStore interface {
	UpdateCard(ctx context.Context, id string, in bdd.UpdateCard) (*bdd.Card, error)
}

// IssueRuntimeStore is everything PATCH /api/issue/{id} needs: card reads
// for validation and the refreshed response (IssueShower), plus the one
// label mutation (RuntimeCardStore). *StoreLister over a trackerstore.Store
// implements it.
type IssueRuntimeStore interface {
	IssueShower
	RuntimeCardStore
}

// IssueRuntimeHandler sets or clears the user-owned agent override for a card.
func IssueRuntimeHandler(registry *agentcfg.Registry, store IssueRuntimeStore, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			Agent *string `json:"agent"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Agent == nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("expected an agent string"))
			return
		}
		want := ""
		if name := strings.TrimSpace(*body.Agent); name != "" {
			agent, ok := registry.Get(name)
			if !ok {
				writeJSONError(w, http.StatusBadRequest, fmt.Errorf("unknown agent %q", name))
				return
			}
			want = dispatch.AgentLabelPrefix + agent.Name
		}

		// Held from this read to the write, so a launch sees either all of
		// the edit or none of it.
		unlock := sync.OnceFunc(dispatch.LockRuntime())
		defer unlock()

		card, err := store.Show(r.Context(), id)
		if err != nil {
			if errors.Is(err, bdd.ErrNotFound) {
				writeJSONError(w, http.StatusNotFound, err)
				return
			}
			logger.Warn("api.issue.agent.show_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		if bdd.BuiltinStatusCategories[bdd.Status(card.Status)] == bdd.StatusCategoryDone {
			writeJSONError(w, http.StatusConflict, errors.New("card is closed; its agent cannot be changed"))
			return
		}
		var in bdd.UpdateCard
		found := false
		for _, label := range card.Labels {
			if want != "" && label == want {
				found = true
			} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(label)), dispatch.AgentLabelPrefix) {
				in.RemoveLabels = append(in.RemoveLabels, label)
			}
		}
		if want != "" && !found {
			in.AddLabels = []string{want}
		}
		if len(in.AddLabels)+len(in.RemoveLabels) != 0 {
			if _, err := store.UpdateCard(r.Context(), id, in); err != nil {
				logger.Warn("api.issue.agent.update_error", "id", id, "err", err)
				writeJSONError(w, http.StatusInternalServerError, err)
				return
			}
		}

		unlock()

		refreshed, err := store.Show(r.Context(), id)
		if err != nil {
			logger.Warn("api.issue.agent.refresh_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(buildIssueDetail(r.Context(), store, refreshed, logger))
	})
}
