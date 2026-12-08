package tuipending

import (
	"os"
	"strings"
	"testing"

	"orcha/internal/agentruntime"
)

func codexFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseCodexQuestionForm_Captures(t *testing.T) {
	cases := []struct {
		name                       string
		confirm, notesOpen         bool
		index, total, cursor, rows int
		notes                      int
	}{
		{name: "question", index: 1, total: 3, cursor: 1, rows: 4},
		{name: "single", index: 1, total: 1, cursor: 1, rows: 3},
		{name: "notes", index: 1, total: 3, cursor: 2, rows: 4, notesOpen: true, notes: 3},
		{name: "notes_hidden", index: 3, total: 3, cursor: 4, rows: 3, notesOpen: true},
		{name: "wrapped_80x24", index: 3, total: 3, cursor: 1, rows: 3},
		{name: "no_cursor", index: 1, total: 3, rows: 4},
		{name: "confirm", confirm: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pane := codexFixture(t, "codex_question_v0.174.0_"+tc.name+"_pane.txt")
			f, ok := ParseCodexQuestionForm(pane)
			if !ok {
				t.Fatal("not detected")
			}
			if f.Confirm != tc.confirm || f.Index != tc.index || f.Total != tc.total || f.Cursor != tc.cursor ||
				len(f.Rows) != tc.rows || f.NotesOpen != tc.notesOpen || len(f.Notes) != tc.notes {
				t.Fatalf("form = %+v", f)
			}
			if p := DetectCodex(pane); p != nil {
				t.Fatalf("DetectCodex = %+v, want nil", p)
			}
			if !AwaitingInput(agentruntime.Codex, pane) {
				t.Fatal("AwaitingInput = false")
			}
		})
	}
}

func TestParseCodexQuestionForm_NotLive(t *testing.T) {
	quoted := codexFixture(t, "codex_question_v0.174.0_question_pane.txt")
	composer := "\n────────\n› Ask Codex to do anything\n────────\n  GPT · /tmp/project\n"
	for name, below := range map[string]string{
		"composer": composer,
		"approval": "\n" + codexFixture(t, "codex_approval_pane.txt"),
		"plan":     "\n" + codexFixture(t, "codex_plan_dialog_pane.txt"),
	} {
		if DetectCodexQuestionForm(strings.TrimRight(quoted, "\n") + "\n" + below) {
			t.Errorf("%s: quoted form detected", name)
		}
	}
	if DetectCodex(quoted+"\n"+codexFixture(t, "codex_approval_pane.txt")) == nil {
		t.Error("approval below a quoted form no longer detected")
	}
}
