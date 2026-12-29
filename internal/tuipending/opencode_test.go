package tuipending

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// opencodePane reads a styled capture of the full-screen OpenCode 2.7.0 TUI.
// "wide" panes are 160 columns and show the session sidebar, "narrow" ones are
// 80 columns, and "column" ones are narrow enough to stack the hints below the
// options.
func opencodePane(t *testing.T, name string) string {
	t.Helper()
	pane, err := os.ReadFile("testdata/opencode_v2.7.0_" + name + "_pane.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(pane)
}

func TestDetectOpencodePermission(t *testing.T) {
	const (
		shell    = "$ git log --oneline -5"
		patterns = "This will always allow the following patterns for this project.\n- git log *"
		external = "← Access external directory\nPatterns\n- *"
	)
	three, two := []string{"once", "always", "reject"}, []string{"once", "reject"}
	for _, tc := range []struct {
		pane    string
		keys    []string
		active  string
		context string
	}{
		{"wide_once", three, "once", shell},
		{"wide_always", three, "always", patterns},
		{"wide_reject", three, "reject", shell},
		{"narrow_once", three, "once", shell},
		{"narrow_always", three, "always", patterns},
		{"narrow_reject", three, "reject", shell},
		{"column_always", three, "always", "This will always allow the following\npatterns for this project.\n- git log *"},
		{"fullscreen_always", three, "always", patterns},
		{"wide_two_once", two, "once", external},
		{"wide_two_reject", two, "reject", external},
		{"narrow_two_once", two, "once", external},
		{"narrow_two_reject", two, "reject", external},
		{"column_two_once", two, "once", external},
		{"wide_origin", three, "once", "from Main work\n- git status --short"},
		{"narrow_origin", three, "once", "from Main work\n- git status --short"},
		{"column_origin", three, "once", "fro... work\n- git status --short"},
		{"wide_edit", three, "once", "→ Edit notes.txt\n1 + one\n2 + two\n3 + three"},
		{"wide_edit_always", three, "always", "→ Edit notes.txt\nThis will always allow edit for this project."},
		// The pattern list does not fit, and OpenCode shows none of it.
		{"narrow_long_always", three, "always", ""},
	} {
		t.Run(tc.pane, func(t *testing.T) {
			pane := opencodePane(t, tc.pane)
			got := DetectOpencode(pane)
			if got == nil {
				t.Fatal("DetectOpencode() = nil")
			}
			if got.Kind != KindOpencodeHorizontal || got.Question != "Permission required" || got.Context != tc.context {
				t.Errorf("kind %q, question %q, context %q; want context %q", got.Kind, got.Question, got.Context, tc.context)
			}
			var keys, active []string
			for _, opt := range got.Options {
				keys = append(keys, opt.Key)
				if opt.Active {
					active = append(active, opt.Key)
				}
			}
			if !slices.Equal(keys, tc.keys) || !slices.Equal(active, []string{tc.active}) {
				t.Errorf("keys %v, active %v; want %v, active %s", keys, active, tc.keys, tc.active)
			}

			plain := DetectOpencode(ansiEscapeRe.ReplaceAllString(pane, ""))
			if plain == nil || len(plain.Options) != len(tc.keys) {
				t.Fatalf("plain capture: %+v", plain)
			}
			if slices.ContainsFunc(plain.Options, func(opt PromptOption) bool { return opt.Active }) {
				t.Errorf("plain capture reports a selection: %+v", plain.Options)
			}
		})
	}
}

func TestDetectOpencodeLongRequestIsClipped(t *testing.T) {
	got := DetectOpencode(opencodePane(t, "narrow_long_once"))
	if got == nil || !got.Options[0].Active || !strings.HasPrefix(got.Context, "$ echo example-line-01") {
		t.Fatalf("long request: %+v", got)
	}
}

func TestDetectOpencodePromptID(t *testing.T) {
	id := func(pane string) string {
		t.Helper()
		prompt := DetectOpencode(pane)
		if prompt == nil {
			t.Fatal("DetectOpencode() = nil")
		}
		return prompt.ID
	}
	once := opencodePane(t, "wide_once")
	if id(once) != id(opencodePane(t, "wide_reject")) || id(once) != id(opencodePane(t, "narrow_once")) {
		t.Error("ID depends on the active option or pane width")
	}
	// The sidebar is beside the dialog and does not belong to it.
	if id(once) != id(strings.ReplaceAll(once, "/workspace/example:main", "/workspace/example:next")) {
		t.Error("ID depends on the sidebar")
	}
	for name, other := range map[string]string{
		"command": strings.ReplaceAll(once, "git log", "git gui"),
		"origin":  strings.ReplaceAll(opencodePane(t, "wide_origin"), "Main work", "Next work"),
	} {
		if id(other) == id(once) || id(other) == id(opencodePane(t, "wide_origin")) {
			t.Errorf("ID ignores the %s", name)
		}
	}
}

func TestDetectOpencodeRejection(t *testing.T) {
	const feedback = "Tell OpenCode what to do differentlyUse the fixture summary instead"
	for _, tc := range []struct{ pane, prefix string }{
		{"wide_feedback_empty", ""},
		{"wide_feedback_typed", feedback},
		{"narrow_feedback_typed", feedback},
		{"column_feedback_typed", feedback},
		{"narrow_feedback_clipped", "explain why each file had to change explain why"},
	} {
		got := DetectOpencode(opencodePane(t, tc.pane))
		if got == nil || got.Kind != KindOpencodeReject || len(got.Options) != 1 || got.Options[0].Key != "confirm-reject" {
			t.Errorf("%s: %+v", tc.pane, got)
			continue
		}
		if got.InputClipped != (tc.pane == "narrow_feedback_clipped") {
			t.Errorf("%s: InputClipped = %v", tc.pane, got.InputClipped)
		}
		input := strings.ReplaceAll(got.Input, "\n", " ")
		if !strings.HasPrefix(input, tc.prefix) || (tc.prefix == "") != (input == "") || strings.Contains(input, "esc cancel") {
			t.Errorf("%s: input %q", tc.pane, got.Input)
		}
	}
}

func TestDetectOpencodeIgnoresInactivePanes(t *testing.T) {
	panes := map[string]string{
		"empty":       "",
		"other tool":  "Allow this tool?\n❯ 1. Yes\n  2. No\n",
		"1.x menu":    "Permission required\nshell: git status\n❯ Allow once\n  Allow always\n  Reject",
		"new content": opencodePane(t, "wide_once") + "\n  ┃  Ask anything\n  ╹▀▀▀▀\n",
		"exited":      opencodePane(t, "wide_once") + "\n$ ",
	}
	for _, name := range []string{"wide_idle", "narrow_idle", "wide_running", "narrow_running", "wide_quoted", "narrow_quoted"} {
		panes[name] = opencodePane(t, name)
	}
	for name, pane := range panes {
		for _, capture := range []string{pane, ansiEscapeRe.ReplaceAllString(pane, "")} {
			if got := DetectOpencode(capture); got != nil {
				t.Errorf("%s: %+v", name, got)
			}
		}
	}
}
