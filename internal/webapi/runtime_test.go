package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"

	"orcha/internal/agentcfg"
	"orcha/internal/dispatch"
	"orcha/internal/trackerstore"
)

func newRuntimeTestRegistry(t *testing.T) *agentcfg.Registry {
	t.Helper()
	agents := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"},
		{Name: "codex-director", Family: agentcfg.FamilyCodex, Model: "gpt-6-sol", Effort: "medium"},
		{Name: "opencode-worker", Family: agentcfg.FamilyOpencode, Model: "qwen3", Effort: "high", ReviewerName: "claude"},
	}
	reg, err := agentcfg.NewRegistry(agents, "claude")
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	return reg
}

func newRuntimeTestStore(t *testing.T) (*trackerstore.Store, *StoreLister) {
	t.Helper()
	store := newWebAPITestTrackerStore(t)
	lister := &StoreLister{Store: store}
	return store, lister
}

func newRuntimeTestMux(reg *agentcfg.Registry, lister *StoreLister) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("PATCH /api/issue/{id}", IssueRuntimeHandler(reg, lister, nil))
	return mux
}

func getCardLabels(t *testing.T, store *trackerstore.Store, id string) []string {
	t.Helper()
	card, err := store.GetCard(context.Background(), id)
	if err != nil {
		t.Fatalf("GetCard(%s): %v", id, err)
	}
	return card.Labels
}

func labelsWithPrefix(labels []string, prefix string) []string {
	var out []string
	for _, l := range labels {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), prefix) {
			out = append(out, l)
		}
	}
	return out
}

func TestRuntimesHandler_UnfilteredAllFamilies(t *testing.T) {
	t.Parallel()
	h := RuntimesHandler(newRuntimeTestRegistry(t), nil)
	req := httptest.NewRequest(http.MethodGet, "/api/runtimes", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var got []runtimeConfigJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	byName := make(map[string]runtimeConfigJSON, len(got))
	for _, c := range got {
		byName[c.Name] = c
	}
	// The OpenCode family must NOT be filtered out: worker cards run it.
	want := map[string]runtimeConfigJSON{
		"claude":          {Name: "claude", Runtime: "claude", Model: "sonnet", Effort: "medium"},
		"codex-director":  {Name: "codex-director", Runtime: "codex", Model: "gpt-6-sol", Effort: "medium"},
		"opencode-worker": {Name: "opencode-worker", Runtime: "opencode", Model: "qwen3", Effort: "high"},
	}
	if len(got) != len(want) {
		t.Fatalf("runtimes = %+v, want exactly %d entries", got, len(want))
	}
	for name, w := range want {
		if got := byName[name]; got != w {
			t.Errorf("entry %s = %+v, want %+v", name, got, w)
		}
	}
}

func TestIssueRuntimeHandler_Success(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	store, lister := newRuntimeTestStore(t)
	ctx := context.Background()
	card := mustCreateWebAPITestCard(t, store, "impl card")
	for _, l := range []string{"role:programmer", "runtime:claude", "model:opus", "effort:high"} {
		if _, err := store.AddLabel(ctx, card.ID, l); err != nil {
			t.Fatalf("AddLabel(%s): %v", l, err)
		}
	}
	if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{Description: strPtr("the description")}); err != nil {
		t.Fatalf("set description: %v", err)
	}

	mux := newRuntimeTestMux(reg, lister)
	req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"codex-director"}`))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	var body IssueDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// The refreshed detail must carry the RAW agent name, not the family.
	if body.RuntimeAgent != "codex-director" {
		t.Errorf("runtimeAgent = %q, want codex-director", body.RuntimeAgent)
	}
	if body.Runtime != "codex" {
		t.Errorf("family runtime = %q, want codex", body.Runtime)
	}
	if body.ID != card.ID || body.Status != "open" || body.Description != "the description" {
		t.Errorf("detail = %+v", body)
	}

	// Exactly one runtime: label, carrying the new value.
	rt := labelsWithPrefix(getCardLabels(t, store, card.ID), "runtime:")
	if len(rt) != 1 || rt[0] != "runtime:codex-director" {
		t.Errorf("runtime labels = %v, want [runtime:codex-director]", rt)
	}
	// Nothing else on the card changed: model/effort/role stay, status,
	// title, priority, description untouched.
	labels := getCardLabels(t, store, card.ID)
	for _, want := range []string{"role:programmer", "model:opus", "effort:high"} {
		found := false
		for _, l := range labels {
			if l == want {
				found = true
			}
		}
		if !found {
			t.Errorf("label %s missing after PATCH; labels = %v", want, labels)
		}
	}
	fresh, err := store.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatalf("GetCard: %v", err)
	}
	if fresh.Title != "impl card" || fresh.Status != bdd.StatusOpen || fresh.Description != "the description" || fresh.Priority != card.Priority {
		t.Errorf("card mutated beyond the runtime label: %+v", fresh)
	}
}

func TestIssueRuntimeHandler_SameRuntimeIsNoOp(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	store, lister := newRuntimeTestStore(t)
	card := mustCreateWebAPITestCard(t, store, "impl card")
	if _, err := store.AddLabel(context.Background(), card.ID, "runtime:claude"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}

	mux := newRuntimeTestMux(reg, lister)
	req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"claude"}`))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	rt := labelsWithPrefix(getCardLabels(t, store, card.ID), "runtime:")
	// bdd applies a single UpdateCard's additions before its removals, so a
	// same-value PATCH must not remove-and-not-re-add the label.
	if len(rt) != 1 || rt[0] != "runtime:claude" {
		t.Errorf("runtime labels = %v, want exactly [runtime:claude]", rt)
	}
}

func TestIssueRuntimeHandler_AddsRuntimeWhenAbsent(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	store, lister := newRuntimeTestStore(t)
	card := mustCreateWebAPITestCard(t, store, "impl card")

	mux := newRuntimeTestMux(reg, lister)
	req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"opencode-worker"}`))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	rt := labelsWithPrefix(getCardLabels(t, store, card.ID), "runtime:")
	if len(rt) != 1 || rt[0] != "runtime:opencode-worker" {
		t.Errorf("runtime labels = %v, want [runtime:opencode-worker]", rt)
	}
}

func TestIssueRuntimeHandler_NormalizesDuplicateRuntimeLabels(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	store, lister := newRuntimeTestStore(t)
	card := mustCreateWebAPITestCard(t, store, "impl card")
	// Duplicate matching forms (runtime:claude and Runtime:CLAUDE normalize
	// to the same value) plus a stale different-value form.
	for _, l := range []string{"runtime:claude", "Runtime:CLAUDE", "runtime:codex-director"} {
		if _, err := store.AddLabel(context.Background(), card.ID, l); err != nil {
			t.Fatalf("AddLabel(%s): %v", l, err)
		}
	}

	mux := newRuntimeTestMux(reg, lister)
	req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"claude"}`))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	rt := labelsWithPrefix(getCardLabels(t, store, card.ID), "runtime:")
	// Exactly one runtime: label survives: the first stored form carrying
	// the wanted value in the card's label order (dispatch.setLabelValue
	// keeps that canonical one too — bdd returns labels sorted, so either
	// stored form of "claude" may win); every duplicate and stale form is
	// removed.
	if len(rt) != 1 {
		t.Fatalf("runtime labels = %v, want exactly one", rt)
	}
	if v := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rt[0])), "runtime:"))); v != "claude" {
		t.Errorf("runtime label = %q, want the value claude", rt[0])
	}
}

func TestIssueRuntimeHandler_Rejections(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	ctx := context.Background()

	setup := map[string]func(t *testing.T, store *trackerstore.Store) string{
		"unknown runtime": func(t *testing.T, store *trackerstore.Store) string {
			return mustCreateWebAPITestCard(t, store, "impl card").ID
		},
		"missing runtime field": func(t *testing.T, store *trackerstore.Store) string {
			return mustCreateWebAPITestCard(t, store, "impl card").ID
		},
		"empty runtime": func(t *testing.T, store *trackerstore.Store) string {
			return mustCreateWebAPITestCard(t, store, "impl card").ID
		},
		"invalid json": func(t *testing.T, store *trackerstore.Store) string {
			return mustCreateWebAPITestCard(t, store, "impl card").ID
		},
		"closed card": func(t *testing.T, store *trackerstore.Store) string {
			card := mustCreateWebAPITestCard(t, store, "done card")
			if _, err := store.CloseCard(ctx, card.ID, "", "finished"); err != nil {
				t.Fatalf("CloseCard: %v", err)
			}
			return card.ID
		},
		"review card": func(t *testing.T, store *trackerstore.Store) string {
			card := mustCreateWebAPITestCard(t, store, "review card")
			if _, err := store.AddLabel(ctx, card.ID, "review-of:tst-impl"); err != nil {
				t.Fatalf("AddLabel: %v", err)
			}
			return card.ID
		},
	}
	cases := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{name: "unknown runtime", body: `{"runtime":"not-an-agent"}`, wantStatus: http.StatusBadRequest},
		{name: "missing runtime field", body: `{}`, wantStatus: http.StatusBadRequest},
		{name: "empty runtime", body: `{"runtime":"  "}`, wantStatus: http.StatusBadRequest},
		{name: "invalid json", body: `{"runtime":`, wantStatus: http.StatusBadRequest},
		{name: "closed card", body: `{"runtime":"claude"}`, wantStatus: http.StatusConflict},
		{name: "review card", body: `{"runtime":"claude"}`, wantStatus: http.StatusConflict},
		{name: "unknown card", body: `{"runtime":"claude"}`, wantStatus: http.StatusNotFound},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, lister := newRuntimeTestStore(t)
			id := "tst-does-not-exist"
			if mk, ok := setup[tc.name]; ok {
				id = mk(t, store)
			}
			before, err := store.GetCard(ctx, id)
			hadBefore := err == nil

			mux := newRuntimeTestMux(reg, lister)
			req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+id, strings.NewReader(tc.body))
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			var errBody struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &errBody); err != nil || errBody.Error == "" {
				t.Fatalf("rejection must carry a non-empty JSON error field; body=%s", rr.Body.String())
			}
			// A rejected request must leave the card completely unmodified.
			if hadBefore {
				after, err := store.GetCard(ctx, id)
				if err != nil {
					t.Fatalf("GetCard after rejection: %v", err)
				}
				if after.Revision != before.Revision {
					t.Errorf("card revision changed on rejected PATCH: %d -> %d", before.Revision, after.Revision)
				}
				if strings.Join(after.Labels, ",") != strings.Join(before.Labels, ",") {
					t.Errorf("labels changed on rejected PATCH: %v -> %v", before.Labels, after.Labels)
				}
			}
		})
	}
}

func TestIssueDetailHandler_RuntimeAgentRawValue(t *testing.T) {
	t.Parallel()
	lister := &fakeLister{shown: map[string]Record{
		"orcha-88": {ID: "orcha-88", Title: "raw agent", Labels: []string{"runtime:claude-director"}},
	}}
	h := IssueDetailHandler(lister, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/issue/orcha-88", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var body IssueDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.RuntimeAgent != "claude-director" {
		t.Errorf("runtimeAgent = %q, want claude-director (raw label value)", body.RuntimeAgent)
	}
	if body.Runtime != "claude" {
		t.Errorf("family runtime = %q, want claude (unchanged collapse)", body.Runtime)
	}
}

func strPtr(s string) *string { return &s }

func TestIssueRuntimeHandler_FallbackAgentLabel(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	for _, tc := range []struct {
		runtime string
		kept    bool
	}{
		{"claude", true}, // unchanged runtime keeps the record
		{"codex-director", false},
	} {
		store, lister := newRuntimeTestStore(t)
		ctx := context.Background()
		card := mustCreateWebAPITestCard(t, store, "impl card")
		for _, l := range []string{"runtime:claude", "fallback-agent:opencode-worker"} {
			if _, err := store.AddLabel(ctx, card.ID, l); err != nil {
				t.Fatalf("AddLabel: %v", err)
			}
		}
		req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"`+tc.runtime+`"}`))
		rr := httptest.NewRecorder()
		newRuntimeTestMux(reg, lister).ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body)
		}
		got, err := store.GetCard(ctx, card.ID)
		if err != nil {
			t.Fatalf("GetCard: %v", err)
		}
		if has := slices.Contains(got.Labels, "fallback-agent:opencode-worker"); has != tc.kept {
			t.Errorf("runtime %s: labels = %v, fallback kept = %v, want %v", tc.runtime, got.Labels, has, tc.kept)
		}
		if has := slices.Contains(got.Labels, dispatch.RuntimeOverrideLabel); has == tc.kept {
			t.Errorf("runtime %s: labels = %v, override marker = %v, want %v", tc.runtime, got.Labels, has, !tc.kept)
		}
	}
}

func TestIssueRuntimeHandler_NewEditIdentity(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	store, lister := newRuntimeTestStore(t)
	card := mustCreateWebAPITestCard(t, store, "impl card")
	patch := func(to string) string {
		req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"`+to+`"}`))
		rr := httptest.NewRecorder()
		newRuntimeTestMux(reg, lister).ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rr.Code, rr.Body)
		}
		ids := labelsWithPrefix(getCardLabels(t, store, card.ID), dispatch.RuntimeEditLabelPrefix)
		if len(ids) != 1 {
			t.Fatalf("edit labels = %v, want one", ids)
		}
		return ids[0]
	}
	first := patch("claude")
	if same := patch("claude"); same != first {
		t.Errorf("no-op PATCH changed the identity: %s -> %s", first, same)
	}
	second := patch("codex-director")
	if third := patch("claude"); third == first || third == second {
		t.Errorf("identity reused: %s, %s, %s", first, second, third)
	}
}

// A card launched before launched-agent: existed gets its identity recorded
// before the first override replaces runtime:, and keeps it after later ones.
func TestIssueRuntimeHandler_RecordsUnrecordedLaunch(t *testing.T) {
	t.Parallel()
	reg := newRuntimeTestRegistry(t)
	for _, tc := range []struct {
		name   string
		status bdd.Status
		labels []string
		want   string
	}{
		{"running", bdd.StatusInProgress, []string{"runtime:claude"}, "claude"},
		{"running on fallback", bdd.StatusInProgress, []string{"runtime:claude", "fallback-agent:opencode-worker"}, "opencode-worker"},
		{"awaiting review", bdd.Status("awaiting_review"), []string{"runtime:claude"}, "claude"},
		{"never launched", bdd.StatusOpen, []string{"runtime:claude"}, ""},
	} {
		store, lister := newRuntimeTestStore(t)
		ctx := context.Background()
		card := mustCreateWebAPITestCard(t, store, "impl card")
		for _, l := range tc.labels {
			if _, err := store.AddLabel(ctx, card.ID, l); err != nil {
				t.Fatalf("AddLabel: %v", err)
			}
		}
		if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{Status: &tc.status}); err != nil {
			t.Fatalf("%s: set status: %v", tc.name, err)
		}
		for _, to := range []string{"codex-director", "opencode-worker"} {
			req := httptest.NewRequest(http.MethodPatch, "/api/issue/"+card.ID, strings.NewReader(`{"runtime":"`+to+`"}`))
			rr := httptest.NewRecorder()
			newRuntimeTestMux(reg, lister).ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s: status = %d: %s", tc.name, rr.Code, rr.Body)
			}
		}
		got, err := store.GetCard(ctx, card.ID)
		if err != nil {
			t.Fatalf("GetCard: %v", err)
		}
		var launched []string
		for _, l := range got.Labels {
			if v, ok := strings.CutPrefix(l, dispatch.LaunchedAgentLabelPrefix); ok {
				launched = append(launched, v)
			}
		}
		if strings.Join(launched, ",") != tc.want {
			t.Errorf("%s: labels = %v, want launched-agent %q", tc.name, got.Labels, tc.want)
		}
	}
}

func TestIssueRuntimeHandler_OverrideDisplayLabel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := newRuntimeTestRegistry(t)
	for _, status := range []bdd.Status{bdd.StatusInProgress, bdd.StatusAwaitingReview} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			store, lister := newRuntimeTestStore(t)
			card := mustCreateWebAPITestCard(t, store, "live")
			if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{
				Status:    &status,
				AddLabels: []string{"runtime:claude", "launched-agent:claude", "override-max-rounds:20"},
			}); err != nil {
				t.Fatal(err)
			}
			mux := newRuntimeTestMux(reg, lister)
			mux.Handle("GET /api/issue/{id}", IssueDetailHandler(lister, nil))
			mux.Handle("/api/status", StatusHandler(lister, 1, nil, nil))
			closed := false
			serve := func(method, path, body string, out any) {
				t.Helper()
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
				want := http.StatusOK
				switch {
				case strings.Contains(body, "not-an-agent"):
					want = http.StatusBadRequest
				case method == http.MethodPatch && closed:
					want = http.StatusConflict
				}
				if w.Code != want {
					t.Fatalf("%s %s %s: code = %d, want %d: %s", method, path, body, w.Code, want, w.Body)
				}
				if out == nil {
					return
				}
				if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
					t.Fatalf("%s: %v: %s", path, err, w.Body)
				}
			}
			patch := func(name string) {
				t.Helper()
				serve(http.MethodPatch, "/api/issue/"+card.ID, `{"runtime":"`+name+`"}`, nil)
			}
			check := func(shown string, stored ...string) {
				t.Helper()
				if got := labelsWithPrefix(getCardLabels(t, store, card.ID), "override:"); !slices.Equal(got, stored) {
					t.Errorf("override labels = %q, want %q", got, stored)
				}
				var d IssueDetail
				var st StatusResponse
				serve(http.MethodGet, "/api/issue/"+card.ID, "", &d)
				serve(http.MethodGet, "/api/status", "", &st)
				issues := slices.Concat(st.Issues.InProgress, st.Issues.InReview, st.Issues.Done)
				if len(issues) != 1 {
					t.Fatalf("status issues = %+v", st.Issues)
				}
				if d.RuntimeOverride != shown || issues[0].RuntimeOverride != shown {
					t.Errorf("runtimeOverride = %q / %q, want %q", d.RuntimeOverride, issues[0].RuntimeOverride, shown)
				}
			}
			cliRuntime := func(from, to string) {
				t.Helper()
				if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{
					AddLabels: []string{"runtime:" + to}, RemoveLabels: []string{"runtime:" + from},
				}); err != nil {
					t.Fatal(err)
				}
			}
			// cleanupSave saves the current runtime over a duplicate label.
			cleanupSave := func() {
				t.Helper()
				if _, err := store.AddLabel(ctx, card.ID, "Runtime:CLAUDE"); err != nil {
					t.Fatal(err)
				}
				patch("claude")
				got := labelsWithPrefix(getCardLabels(t, store, card.ID), "runtime:")
				if len(got) != 1 {
					t.Fatalf("runtime labels after cleanup = %q, want one", got)
				}
				// Restore the canonical form for the CLI edits below.
				if _, err := store.UpdateCard(ctx, card.ID, bdd.UpdateCard{
					AddLabels: []string{"runtime:claude"}, RemoveLabels: []string{"Runtime:CLAUDE"},
				}); err != nil {
					t.Fatal(err)
				}
			}

			check("")
			cleanupSave()
			check("")
			patch("claude") // unchanged runtime
			patch("not-an-agent")
			check("")

			patch("codex-director")
			check("codex-director", "override:codex-director")
			var d IssueDetail
			serve(http.MethodGet, "/api/issue/"+card.ID, "", &d)
			if d.Runtime != "claude" {
				t.Errorf("runtime = %q, want the live claude", d.Runtime)
			}

			patch("claude")
			check("claude", "override:claude")

			// Cleaning up a duplicate runtime: label is not a new choice.
			cleanupSave()
			check("claude", "override:claude")

			// A CLI edit hides the tag; choosing the stored value keeps one.
			cliRuntime("claude", "codex-director")
			check("", "override:claude")
			patch("claude")
			check("claude", "override:claude")

			if _, err := store.RemoveLabel(ctx, card.ID, dispatch.RuntimeOverrideLabel); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CloseCard(ctx, card.ID, "", "finished"); err != nil {
				t.Fatal(err)
			}
			closed = true
			patch("codex-director") // rejected
			check("claude", "override:claude")
			if !slices.Contains(getCardLabels(t, store, card.ID), "override-max-rounds:20") {
				t.Error("override-max-rounds label lost")
			}
		})
	}
}
