package webapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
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
// runtime dropdown would otherwise offer an incomplete list.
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

// RuntimeCardStore is the subset of trackerstore.Store the runtime PATCH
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

// IssueRuntimeHandler returns an http.Handler for PATCH /api/issue/{id} with
// body {"runtime": "<agent-name>"}: it replaces the card's runtime: label
// (when it rewrites them, also dropping any fallback-agent: label and adding
// runtime-override and a new runtime-edit: value; when the chosen agent also
// differs from the current one, replacing any override: label with the
// display-only override:<agent>) and nothing else. Changing the runtime affects only the NEXT run of the
// card — nothing here kills, restarts, or signals any agent — and it never
// touches model:/effort: (the daemon rewrites those at the next spawn) or
// any other card field.
//
// Responses: 200 with the refreshed IssueDetail; 400 for a malformed body or
// an unknown/missing runtime; 404 for an unknown card; 409 for a
// done-category card or a review card. Every rejection leaves the card
// completely unmodified.
func IssueRuntimeHandler(registry *agentcfg.Registry, store IssueRuntimeStore, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(noopWriter{}, nil))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		var body struct {
			Runtime string `json:"runtime"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
		// Validate against the registry: dispatch.agentForRuntime silently
		// falls back to the registry default for an unknown name, so an
		// unvalidated typo would look accepted and then run the wrong agent.
		agent, ok := registry.Get(strings.TrimSpace(body.Runtime))
		if !ok {
			writeJSONError(w, http.StatusBadRequest, fmt.Errorf("unknown runtime %q", body.Runtime))
			return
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
			logger.Warn("api.issue.runtime.show_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		if bdd.BuiltinStatusCategories[bdd.Status(card.Status)] == bdd.StatusCategoryDone {
			writeJSONError(w, http.StatusConflict, errors.New("card is closed; its runtime cannot be changed"))
			return
		}
		// After the parent card a review card's runtime is re-derived by the
		// daemon from its implementation's runtime at dispatch, so a manual
		// edit would be silently overwritten. Refuse instead of lying.
		if dispatch.IsReviewCard(card.Labels) {
			writeJSONError(w, http.StatusConflict, errors.New("review card runtime is daemon-owned; change the implementation card instead"))
			return
		}

		stale, canonical := normalizeRuntimeLabels(card.Labels, agent.Name)
		in := bdd.UpdateCard{RemoveLabels: stale}
		// Only add the new label when no existing runtime:* label already
		// carries the wanted value: bdd applies a single UpdateCard's
		// additions before its removals, so removing a same-value label the
		// addition just re-ensured would leave the card with no runtime
		// label at all.
		if !canonical {
			in.AddLabels = []string{"runtime:" + agent.Name}
		}
		// The display tag records a changed choice only, not a save that just
		// cleans up duplicate runtime: labels.
		if !strings.EqualFold(agent.Name, requestedAgent(card.Labels)) {
			override := dispatch.OverrideDisplayLabelPrefix + agent.Name
			in.AddLabels = append(in.AddLabels, override)
			for _, l := range card.Labels {
				// Additions run before removals: keep an identical label.
				if l != override && strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), dispatch.OverrideDisplayLabelPrefix) {
					in.RemoveLabels = append(in.RemoveLabels, l)
				}
			}
		}
		// A human-chosen runtime starts fresh: drop the fallback record so the
		// next launch uses the new choice and re-evaluates fallback.
		// The override marker makes a changes-needed resume re-evaluate too.
		// Every configured fallback-agent: value is removed, not only those
		// read above, so one the daemon wrote since that read goes as well.
		if len(stale) > 0 || !canonical {
			in.AddLabels = append(in.AddLabels, dispatch.RuntimeOverrideLabel,
				dispatch.RuntimeEditLabelPrefix+strings.ToLower(rand.Text()))
			for _, l := range card.Labels {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), dispatch.RuntimeEditLabelPrefix) {
					in.RemoveLabels = append(in.RemoveLabels, l)
				}
			}
			// The first edit since a launch rewrites the display record of
			// that launch's fallback; later edits keep it.
			if !hasRuntimeOverride(card.Labels) {
				for _, l := range card.Labels {
					if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), dispatch.FallbackFromLabelPrefix) {
						in.RemoveLabels = append(in.RemoveLabels, l)
					}
				}
				if l := fallbackFromLabel(card.Labels); l != "" {
					// Additions run before removals: keep an identical label.
					in.RemoveLabels = slices.DeleteFunc(in.RemoveLabels, func(old string) bool { return old == l })
					in.AddLabels = append(in.AddLabels, l)
				}
			}
			if l := unrecordedLaunchLabel(registry, card); l != "" {
				in.AddLabels = append(in.AddLabels, l)
			}
			for _, a := range registry.All() {
				if l := dispatch.FallbackAgentLabelPrefix + a.Name; !slices.Contains(card.Labels, l) {
					in.RemoveLabels = append(in.RemoveLabels, l)
				}
			}
			for _, l := range card.Labels {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), dispatch.FallbackAgentLabelPrefix) {
					in.RemoveLabels = append(in.RemoveLabels, l)
				}
			}
		}
		if _, err := store.UpdateCard(r.Context(), id, in); err != nil {
			logger.Warn("api.issue.runtime.update_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}

		unlock()

		refreshed, err := store.Show(r.Context(), id)
		if err != nil {
			logger.Warn("api.issue.runtime.refresh_error", "id", id, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(buildIssueDetail(r.Context(), store, refreshed, logger))
	})
}

// fallbackFromLabel returns the launched-fallback-for: label to add before an
// edit drops fallback-agent:, or "" when the latest window is not a fallback.
func fallbackFromLabel(labels []string) string {
	fallback := labelValue(labels, dispatch.FallbackAgentLabelPrefix)
	launched := labelValue(labels, dispatch.LaunchedAgentLabelPrefix)
	requested := requestedAgent(labels)
	if fallback == "" || requested == "" || (launched != "" && launched != fallback) {
		return ""
	}
	return dispatch.FallbackFromLabelPrefix + requested
}

// unrecordedLaunchLabel returns the launched-agent: label to add before an edit
// replaces runtime: on a card launched without one (it was running at upgrade),
// or "". Such a card may still own a live session or work awaiting review, and
// its current labels are the only record of which agent that is. With an
// override already pending, runtime: no longer says, so nothing is recorded.
func unrecordedLaunchLabel(registry *agentcfg.Registry, card Record) string {
	if card.Status == string(bdd.StatusOpen) && strings.TrimSpace(card.Worktree) == "" {
		return ""
	}
	var runtime, fallback string
	for _, l := range card.Labels {
		key, value, _ := strings.Cut(strings.ToLower(strings.TrimSpace(l)), ":")
		value = strings.TrimSpace(value)
		switch key + ":" {
		case dispatch.LaunchedAgentLabelPrefix, dispatch.RuntimeOverrideLabel + ":":
			return ""
		case "runtime:":
			if runtime == "" {
				runtime = value
			}
		case dispatch.FallbackAgentLabelPrefix:
			if fallback == "" {
				fallback = value
			}
		}
	}
	agent, ok := registry.Get(fallback)
	if !ok {
		if agent, ok = registry.Get(runtime); !ok {
			agent = registry.Default()
		}
	}
	return dispatch.LaunchedAgentLabelPrefix + agent.Name
}

// normalizeRuntimeLabels computes the removals needed to leave the card with
// exactly one runtime:* label carrying the value want (the normalized agent
// name), mirroring dispatch.setLabelValue. The FIRST runtime:* label whose
// normalized value equals want is kept as the canonical one; every other
// runtime:* label — a different value or a duplicate of the same value, e.g.
// [runtime:claude, Runtime:CLAUDE] — is returned in stale, as its exact
// stored form: bdd stores labels verbatim and removes them by exact match,
// so a stored ' runtime:old ' must be passed back verbatim or it would be
// recognized as stale yet survive removal. The second return reports whether
// a canonical label was found: when it is false the caller must add
// runtime:<agent.Name> (the adds of one UpdateCard run before its removes,
// which is safe here because no stale label can equal that added form — they
// all normalize to a different value).
func normalizeRuntimeLabels(labels []string, want string) (stale []string, canonical bool) {
	want = strings.ToLower(strings.TrimSpace(want))
	for _, l := range labels {
		folded := strings.ToLower(strings.TrimSpace(l))
		if !strings.HasPrefix(folded, "runtime:") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(folded, "runtime:"))
		if !canonical && v == want {
			canonical = true
			continue
		}
		stale = append(stale, l)
	}
	return stale, canonical
}
