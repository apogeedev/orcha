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
type fakeOpencodeTUI struct {
	panes  []string
	active int
	keys   []string
	typed  []string
	// onKey runs after a key is handled, to change what is on screen.
	onKey func(f *fakeOpencodeTUI, key string)
	// onType replaces the pane when text is typed.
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
	return f.panes[f.active], nil
}

func (f *fakeOpencodeTUI) SendKey(_ context.Context, _, _, key string) error {
	f.last, f.pending = f.panes[f.active], f.lag
	f.keys = append(f.keys, key)
	switch key {
	case "Left":
		f.active = (f.active + len(f.panes) - 1) % len(f.panes)
	case "Right":
		f.active = (f.active + 1) % len(f.panes)
	}
	if f.onKey != nil {
		f.onKey(f, key)
	}
	return nil
}

func (f *fakeOpencodeTUI) SendLiteral(_ context.Context, _, _, text string) error {
	f.typed = append(f.typed, text)
	if f.onType != "" {
		f.panes = []string{f.onType}
	}
	return nil
}

func (f *fakeOpencodeTUI) SendPrompt(_ context.Context, _, _, prompt string) error {
	f.typed = append(f.typed, prompt)
	return nil
}

func answerOpencode(t *testing.T, f *fakeOpencodeTUI, key, id, reason string) int {
	t.Helper()
	body, err := json.Marshal(map[string]string{"key": key, "prompt_id": id, "reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/agents/orcha:1/answer-prompt", strings.NewReader(string(body)))
	agentAnswerPromptMux(f, "orcha").ServeHTTP(rec, req)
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
	menu := func(width string) []string {
		return []string{opencodePane(t, width+"_once"), opencodePane(t, width+"_always"), opencodePane(t, width+"_reject")}
	}
	wide, narrow := menu("wide"), menu("narrow")
	two := []string{opencodePane(t, "wide_two_once"), opencodePane(t, "wide_two_reject")}
	// Another request, whose dialog starts with its first option active.
	other := slices.Clone(wide)
	for i := range other {
		other[i] = strings.ReplaceAll(other[i], "git log", "git tag")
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
		// The patterns replace the request, so it is checked by going back.
		{name: "always", panes: wide, key: "always", status: 204, keys: "Right Left Right Enter"},
		{name: "always in a narrow pane", panes: narrow, key: "always", status: 204, keys: "Right Left Right Enter"},
		{name: "always already active", panes: wide, active: 1, key: "always", status: 204, keys: "Enter"},
		{name: "once from always", panes: wide, active: 1, key: "once", status: 204, keys: "Left Right Left Enter"},
		{name: "two options: once", panes: two, key: "once", status: 204, keys: "Enter"},
		{name: "two options: reject", panes: two, key: "reject", status: 204, keys: "Right Enter"},
		{name: "two options: always is not offered", panes: two, key: "always", status: 409},
		{name: "unknown key", panes: wide, key: "approve", status: 409},
		{name: "stale ID", panes: other, key: "once", id: opencodePromptID(t, wide[0]), status: 409},
		{name: "unknown highlight", panes: []string{sgrRe.ReplaceAllString(narrow[0], "")}, key: "once", status: 409},
		{name: "gone before Enter", panes: wide, key: "reject", onKey: replaceAfter(2, []string{opencodePane(t, "wide_idle")}, 0), status: 409, keys: "Right Right"},
		{name: "replaced before reject", panes: wide, key: "reject", onKey: replaceAfter(2, other, 2), status: 409, keys: "Right Right"},
		{name: "replaced before always", panes: wide, key: "always", onKey: replaceAfter(1, other, 1), status: 409, keys: "Right Left"},
		{name: "replaced while checking always", panes: wide, key: "always", onKey: replaceAfter(3, other, 1), status: 409, keys: "Right Left Right"},
		{name: "replaced by a two-option request", panes: wide, key: "always", onKey: replaceAfter(1, two, 0), status: 409, keys: "Right"},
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

func TestAgentAnswerPromptHandler_OpencodeRejectionFeedback(t *testing.T) {
	t.Parallel()
	empty, idle := opencodePane(t, "wide_feedback_empty"), opencodePane(t, "wide_idle")
	id := opencodePromptID(t, empty)
	for _, width := range []string{"wide", "narrow", "column"} {
		typed := opencodePane(t, width+"_feedback_typed")
		reason := strings.ReplaceAll(tuipending.DetectOpencode(typed).Input, "\n", " ")
		for _, tc := range []struct {
			name, pane, onType, id, key, reason string
			status                              int
			keys, literals                      []string
		}{
			{"no feedback", empty, "", id, "confirm-reject", "", 204, []string{"Enter"}, nil},
			{"type feedback", empty, typed, id, "confirm-reject", reason, 204, []string{"Enter"}, []string{reason}},
			{"retry typed feedback", typed, "", id, "confirm-reject", reason, 204, []string{"Enter"}, nil},
			{"other feedback already typed", typed, "", id, "confirm-reject", "Something else", 409, nil, nil},
			{"feedback already typed, none requested", typed, "", id, "confirm-reject", "", 409, nil, nil},
			{"dismissed before confirm", empty, idle, id, "confirm-reject", reason, 409, nil, []string{reason}},
			{"multi-line feedback", empty, "", id, "confirm-reject", "one\ntwo", 400, nil, nil},
			{"missing ID", empty, "", "", "confirm-reject", "", 400, nil, nil},
			{"menu key", empty, "", id, "reject", "", 409, nil, nil},
		} {
			t.Run(width+"/"+tc.name, func(t *testing.T) {
				f := &fakeOpencodeTUI{panes: []string{tc.pane}, onType: tc.onType}
				if got := answerOpencode(t, f, tc.key, tc.id, tc.reason); got != tc.status || !slices.Equal(f.keys, tc.keys) || !slices.Equal(f.typed, tc.literals) {
					t.Errorf("status %d, keys %v, typed %v; want %d, %v, %v", got, f.keys, f.typed, tc.status, tc.keys, tc.literals)
				}
			})
		}
	}
}

// A reason that does not fit the pane is confirmed from its visible beginning,
// but only when this request typed it.
func TestAgentAnswerPromptHandler_OpencodeClippedFeedback(t *testing.T) {
	t.Parallel()
	empty, clipped := opencodePane(t, "wide_feedback_empty"), opencodePane(t, "narrow_feedback_clipped")
	id := opencodePromptID(t, empty)
	reason := strings.Repeat("explain why each file had to change ", 40)
	for _, tc := range []struct {
		name, pane, reason string
		status             int
		keys               []string
	}{
		{"typed now", empty, reason, 204, []string{"Enter"}},
		{"other text on screen", empty, "Something else", 409, nil},
		{"already typed", clipped, reason, 409, nil},
	} {
		f := &fakeOpencodeTUI{panes: []string{tc.pane}, onType: clipped}
		if got := answerOpencode(t, f, "confirm-reject", id, tc.reason); got != tc.status || !slices.Equal(f.keys, tc.keys) {
			t.Errorf("%s: status %d, keys %v; want %d, %v", tc.name, got, f.keys, tc.status, tc.keys)
		}
	}
}
