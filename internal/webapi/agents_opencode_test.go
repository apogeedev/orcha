package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"orcha/internal/tmux"
	"orcha/internal/tuipending"
)

// opencodePane reads a styled capture of the full-screen OpenCode 2.7.0 TUI.
func opencodePane(t *testing.T, name string) string {
	t.Helper()
	pane, err := os.ReadFile("../tuipending/testdata/opencode_v2.7.0_" + name + "_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(pane)
}

// fakeOpencodeTUI replays captures of an OpenCode dialog. The arrow keys move
// between the panes of a menu, which wraps around as OpenCode's does.
//
// With form set, the menu belongs to a child session: Enter on "reject" opens
// the feedback form, and Escape returns to the first option of the menu.
type fakeOpencodeTUI struct {
	panes  []string
	active int
	keys   []string
	typed  []string
	form   string
	inForm bool
	// onKey runs after a key is handled, to change what is on screen.
	onKey func(f *fakeOpencodeTUI, key string)
	// onType replaces the form when text is typed.
	onType string
	// lag is the number of captures that still show the previous pane after
	// a key.
	lag     int
	pending int
	last    string
}

var sgrRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func (f *fakeOpencodeTUI) CapturePane(ctx context.Context, session, window string, lastN int) (string, error) {
	pane, err := f.CapturePaneStyled(ctx, session, window, lastN)
	return sgrRe.ReplaceAllString(pane, ""), err
}

func (f *fakeOpencodeTUI) CapturePaneStyled(context.Context, string, string, int) (string, error) {
	if f.pending > 0 {
		f.pending--
		return f.last, nil
	}
	return f.screen(), nil
}

func (f *fakeOpencodeTUI) screen() string {
	if f.inForm {
		return f.form
	}
	return f.panes[f.active]
}

func (f *fakeOpencodeTUI) press(key string) {
	switch {
	case f.inForm && key == "Escape":
		f.inForm, f.active = false, 0
	case f.inForm:
	case key == "Left":
		f.active = (f.active + len(f.panes) - 1) % len(f.panes)
	case key == "Right":
		f.active = (f.active + 1) % len(f.panes)
	case key == "Enter" && f.form != "" && f.active == len(f.panes)-1:
		f.inForm = true
	}
}

func (f *fakeOpencodeTUI) SendKey(ctx context.Context, session, window, key string) error {
	return f.SendKeys(ctx, session, window, key)
}

// SendKeys records the keys of one command joined with "+". onKey runs between
// commands only.
func (f *fakeOpencodeTUI) SendKeys(_ context.Context, _, _ string, keys ...string) error {
	f.last, f.pending = f.screen(), f.lag
	command := strings.Join(keys, "+")
	f.keys = append(f.keys, command)
	for _, key := range keys {
		f.press(key)
	}
	if f.onKey != nil {
		f.onKey(f, command)
	}
	return nil
}

func (f *fakeOpencodeTUI) SendLiteral(_ context.Context, _, _, text string) error {
	f.typed = append(f.typed, text)
	if f.onType != "" {
		f.form = f.onType
	}
	return nil
}

func (f *fakeOpencodeTUI) SendPrompt(_ context.Context, _, _, prompt string) error {
	f.typed = append(f.typed, prompt)
	return nil
}

func answerOpencode(t *testing.T, f *fakeOpencodeTUI, key, id, reason string) int {
	t.Helper()
	return postOpencodeAnswer(t, agentAnswerPromptMux(f, "orcha"), key, id, reason)
}

func postOpencodeAnswer(t *testing.T, handler http.Handler, key, id, reason string) int {
	t.Helper()
	body, err := json.Marshal(map[string]string{"key": key, "prompt_id": id, "reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha:1/answer-prompt", strings.NewReader(string(body)))
	handler.ServeHTTP(rec, req)
	return rec.Code
}

func opencodePromptID(t *testing.T, pane string) string {
	t.Helper()
	prompt := tuipending.DetectOpencode(pane)
	if prompt == nil {
		t.Fatal("DetectOpencode() = nil")
	}
	return prompt.ID
}

func TestAgentAnswerPromptHandler_OpencodeMenu(t *testing.T) {
	t.Parallel()
	wide, narrow := opencodeMenu(t, "wide"), opencodeMenu(t, "narrow")
	two := []string{opencodePane(t, "wide_two_once"), opencodePane(t, "wide_two_reject")}
	// Another request, whose dialog starts with its first option active.
	other := slices.Clone(wide)
	for i := range other {
		other[i] = strings.ReplaceAll(other[i], "git log", "git tag")
	}
	// Another request that "always" would save the same patterns for.
	samePatterns := []string{
		strings.ReplaceAll(wide[0], "--oneline -5", "--oneline -9"), wide[1],
		strings.ReplaceAll(wide[2], "--oneline -5", "--oneline -9"),
	}
	if opencodePromptID(t, samePatterns[0]) == opencodePromptID(t, wide[0]) {
		t.Fatal("the replacement request is not different")
	}
	replaceAfter := func(n int, panes []string, active int) func(*fakeOpencodeTUI, string) {
		return func(f *fakeOpencodeTUI, _ string) {
			if len(f.keys) == n {
				f.panes, f.active = panes, active
			}
		}
	}

	for _, tc := range []struct {
		name   string
		panes  []string
		active int
		key    string
		id     string // default: the prompt on screen
		onKey  func(*fakeOpencodeTUI, string)
		status int
		keys   string
	}{
		{name: "once", panes: wide, key: "once", status: 204, keys: "Enter"},
		{name: "reject", panes: wide, key: "reject", status: 204, keys: "Right Right Enter"},
		{name: "back to once", panes: narrow, active: 2, key: "once", status: 204, keys: "Left Left Enter"},
		// The patterns replace the request, so nothing is checked in between.
		{name: "always", panes: wide, key: "always", status: 204, keys: "Right+Enter"},
		{name: "always in a narrow pane", panes: narrow, key: "always", status: 204, keys: "Right+Enter"},
		{name: "always from reject", panes: wide, active: 2, key: "always", status: 204, keys: "Left+Enter"},
		// The patterns do not identify the request: show it again instead.
		{name: "always already active", panes: wide, active: 1, key: "always", status: 409, keys: "Left"},
		{name: "once from always", panes: wide, active: 1, key: "once", status: 409, keys: "Left"},
		{name: "reject from always", panes: narrow, active: 1, key: "reject", status: 409, keys: "Left"},
		{name: "replaced by a request with the same patterns", panes: samePatterns, active: 1, key: "once", id: opencodePromptID(t, wide[1]), status: 409, keys: "Left"},
		{name: "two options: once", panes: two, key: "once", status: 204, keys: "Enter"},
		{name: "two options: reject", panes: two, key: "reject", status: 204, keys: "Right Enter"},
		{name: "two options: always is not offered", panes: two, key: "always", status: 409},
		{name: "unknown key", panes: wide, key: "approve", status: 409},
		{name: "stale ID", panes: other, key: "once", id: opencodePromptID(t, wide[0]), status: 409},
		{name: "unknown highlight", panes: []string{sgrRe.ReplaceAllString(narrow[0], "")}, key: "once", status: 409},
		{name: "gone before Enter", panes: wide, key: "reject", onKey: replaceAfter(2, []string{opencodePane(t, "wide_idle")}, 0), status: 409, keys: "Right Right"},
		{name: "replaced before reject", panes: wide, key: "reject", onKey: replaceAfter(2, other, 2), status: 409, keys: "Right Right"},
		{name: "replaced on the way to reject, same patterns", panes: wide, key: "reject", onKey: replaceAfter(1, samePatterns, 0), status: 409, keys: "Right Right"},
		{name: "replaced by a two-option request", panes: wide, key: "reject", onKey: replaceAfter(1, two, 0), status: 409, keys: "Right Right"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := tc.id
			if id == "" {
				id = opencodePromptID(t, tc.panes[tc.active])
			}
			for _, lag := range []int{0, 2} {
				f := &fakeOpencodeTUI{panes: tc.panes, active: tc.active, onKey: tc.onKey, lag: lag}
				if got := answerOpencode(t, f, tc.key, id, ""); got != tc.status || strings.Join(f.keys, " ") != tc.keys || len(f.typed) != 0 {
					t.Errorf("lag %d: status %d, keys %v, typed %v; want %d, %q", lag, got, f.keys, f.typed, tc.status, tc.keys)
				}
			}
		})
	}
}

// opencodeRejection answers "reject" for a child session's request and returns
// the handler, its fake TUI showing the feedback form, and the listed prompt.
func opencodeRejection(t *testing.T, panes []string, onType string, lag int) (http.Handler, *fakeOpencodeTUI, *tuipending.PendingPrompt) {
	t.Helper()
	f := &fakeOpencodeTUI{panes: panes, form: opencodePane(t, "wide_feedback_empty"), onType: onType, lag: lag}
	locks := &AgentWindowLocks{}
	mux := http.NewServeMux()
	mux.Handle("POST /api/agents/{name}/answer-prompt", AgentAnswerPromptHandler(f, "orcha", locks, nil))
	if got := postOpencodeAnswer(t, mux, "reject", opencodePromptID(t, panes[0]), ""); got != 204 || !f.inForm {
		t.Fatalf("reject: status %d, form open: %v", got, f.inForm)
	}
	f.keys, f.pending = nil, 0

	windows := &fakeTmuxClient{
		windows:  []tmux.Window{{ID: "@1", Index: 1, Name: "[programmer] orcha-o1 example"}},
		captured: map[string]string{"@1": f.form},
	}
	lister := &fakeLister{inFlight: []Record{{ID: "orcha-o1", Status: "in_progress", Labels: []string{"runtime:opencode"}}}}
	rec := httptest.NewRecorder()
	AgentsHandler(windows, "orcha", lister, nil, WithAgentWindowLocks(locks)).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	var agents []Agent
	if err := json.Unmarshal(rec.Body.Bytes(), &agents); err != nil || len(agents) != 1 || agents[0].PendingPrompt == nil {
		t.Fatalf("agents = %s, err %v", rec.Body, err)
	}
	return mux, f, agents[0].PendingPrompt
}

func opencodeMenu(t *testing.T, width string) []string {
	return []string{opencodePane(t, width+"_once"), opencodePane(t, width+"_always"), opencodePane(t, width+"_reject")}
}

func TestAgentAnswerPromptHandler_OpencodeRejectionFeedback(t *testing.T) {
	t.Parallel()
	const reopen = "Escape Right Right Enter"
	menu := opencodeMenu(t, "wide")
	clipped := opencodePane(t, "narrow_feedback_clipped")
	long := strings.Repeat("explain why each file had to change ", 40)
	type test struct {
		name, onType, reason string
		shown                string // feedback already in the form
		status               int
		keys                 string
		typed                []string
	}
	tests := []test{
		{name: "no feedback", status: 204, keys: reopen + " Enter"},
		{name: "dismissed before confirm", onType: opencodePane(t, "wide_idle"), reason: "Stop", status: 409, keys: reopen, typed: []string{"Stop"}},
		{name: "multi-line feedback", reason: "one\ntwo", status: 400},
		// A reason that does not fit the pane is confirmed from its beginning.
		{name: "clipped", onType: clipped, reason: long, status: 204, keys: reopen + " Enter", typed: []string{long}},
		{name: "clipped, other text", onType: clipped, reason: "Something else", status: 409, keys: reopen, typed: []string{"Something else"}},
		{name: "clipped, already typed", shown: clipped, reason: long, status: 409},
	}
	for _, width := range []string{"wide", "narrow", "column"} {
		typed := opencodePane(t, width+"_feedback_typed")
		reason := strings.ReplaceAll(tuipending.DetectOpencode(typed).Input, "\n", " ")
		tests = append(tests,
			test{name: width + " feedback", onType: typed, reason: reason, status: 204, keys: reopen + " Enter", typed: []string{reason}},
			test{name: width + " other feedback already typed", shown: typed, reason: "Something else", status: 409},
			test{name: width + " feedback already typed, none requested", shown: typed, status: 409},
		)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, lag := range []int{0, 2} {
				mux, f, prompt := opencodeRejection(t, menu, tc.onType, lag)
				if tc.shown != "" {
					f.form = tc.shown
				}
				if got := postOpencodeAnswer(t, mux, "confirm-reject", prompt.ID, tc.reason); got != tc.status || strings.Join(f.keys, " ") != tc.keys || !slices.Equal(f.typed, tc.typed) {
					t.Errorf("lag %d: status %d, keys %v, typed %q; want %d, %q, %q", lag, got, f.keys, f.typed, tc.status, tc.keys, tc.typed)
				}
			}
		})
	}
}

// The form looks the same for every request, so its request is checked on the
// menu before the rejection is confirmed.
func TestAgentAnswerPromptHandler_OpencodeRejectionOfAnotherRequest(t *testing.T) {
	t.Parallel()
	menu := opencodeMenu(t, "wide")
	other := slices.Clone(menu)
	for i := range other {
		other[i] = strings.ReplaceAll(other[i], "--oneline -5", "--oneline -9")
	}

	t.Run("replaced", func(t *testing.T) {
		mux, f, prompt := opencodeRejection(t, menu, "", 0)
		f.panes = other // its form was opened in the terminal
		if got := postOpencodeAnswer(t, mux, "confirm-reject", prompt.ID, "Stop"); got != 409 || !slices.Equal(f.keys, []string{"Escape"}) || len(f.typed) != 0 || f.inForm {
			t.Errorf("status %d, keys %v, typed %v, form open: %v", got, f.keys, f.typed, f.inForm)
		}
	})
	t.Run("ID of an earlier form", func(t *testing.T) {
		_, _, old := opencodeRejection(t, menu, "", 0)
		mux, f, current := opencodeRejection(t, other, "", 0)
		if old.ID == current.ID {
			t.Error("forms of different requests have the same ID")
		}
		if got := postOpencodeAnswer(t, mux, "confirm-reject", old.ID, ""); got != 409 || len(f.keys) != 0 {
			t.Errorf("status %d, keys %v", got, f.keys)
		}
	})
	t.Run("replaced while returning to the form", func(t *testing.T) {
		mux, f, prompt := opencodeRejection(t, menu, "", 0)
		f.onKey = func(f *fakeOpencodeTUI, key string) {
			if key == "Enter" {
				f.panes, f.active, f.inForm = other, 0, false
			}
		}
		if got := postOpencodeAnswer(t, mux, "confirm-reject", prompt.ID, "Stop"); got != 409 || strings.Join(f.keys, " ") != "Escape Right Right Enter" || len(f.typed) != 0 {
			t.Errorf("status %d, keys %v, typed %v", got, f.keys, f.typed)
		}
	})
	t.Run("opened in the terminal", func(t *testing.T) {
		f := &fakeOpencodeTUI{panes: menu, form: opencodePane(t, "wide_feedback_empty"), inForm: true}
		id := opencodePromptID(t, f.form)
		for _, tc := range []struct {
			key, id string
			status  int
			keys    []string
		}{
			{"confirm-reject", "", 400, nil},
			{"reject", id, 409, nil},
			{"confirm-reject", id, 409, []string{"Escape"}},
		} {
			if got := answerOpencode(t, f, tc.key, tc.id, ""); got != tc.status || !slices.Equal(f.keys, tc.keys) {
				t.Errorf("%s %q: status %d, keys %v; want %d, %v", tc.key, tc.id, got, f.keys, tc.status, tc.keys)
			}
		}
	})
}
