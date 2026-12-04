package tuipending

import (
	"slices"
	"strings"
	"testing"
)

func TestDetectOpencodeMiniPermission(t *testing.T) {
	const bar = "\x1b[48;2;15;23;42m"
	const selection = "\x1b[48;5;6m"
	const request = "  △ Permission required\n\n   → Read example.txt\n\n  Path: example.txt\n\n"
	const footer = "⇆ select  enter confirm  esc reject"
	// tmux sets the bar background on the line above the options. The
	// selected option uses a separate background, including its padding.
	rows := []string{
		selection + " Allow once " + bar + "  Allow always   Reject",
		" Allow once  " + selection + " Allow always " + bar + "  Reject",
		" Allow once   Allow always  " + selection + " Reject " + bar,
	}
	keys := []string{"once", "always", "reject"}
	var id string
	for active, row := range rows {
		pane := request + bar + "\n  " + row + "   " + footer + "\n\x1b[0m\n"
		prompt := DetectOpencode(pane)
		if prompt == nil || prompt.Kind != KindOpencodeHorizontal || len(prompt.Options) != len(keys) {
			t.Fatalf("selection %d: %+v", active, prompt)
		}
		for i, opt := range prompt.Options {
			if opt.Key != keys[i] || opt.Active != (i == active) {
				t.Errorf("selection %d: option %d = %+v", active, i, opt)
			}
		}
		if active == 0 {
			id = prompt.ID
		} else if id != prompt.ID {
			t.Errorf("ID changed on navigation: %q to %q", id, prompt.ID)
		}
		if active == 1 {
			got, err := NavigationKeys(prompt, "once")
			if err != nil || !slices.Equal(got, []string{"Left", "Enter"}) {
				t.Errorf("navigate left: %v, %v", got, err)
			}
			got, err = NavigationKeys(prompt, "reject")
			if err != nil || !slices.Equal(got, []string{"Right", "Enter"}) {
				t.Errorf("navigate right: %v, %v", got, err)
			}
		}
	}

	pane := request + bar + "\n  " + rows[2] + "\n  " + footer
	if got := DetectOpencode(pane); got == nil || got.ID != id || !got.Options[2].Active {
		t.Errorf("wrapped footer: %+v", got)
	}
	if got := DetectOpencode(strings.ReplaceAll(pane, "example.txt", "other.txt")); got == nil || got.ID == id {
		t.Errorf("replacement request: %+v", got)
	}
	if got := DetectOpencode(pane + "\n BUILD   ctrl+p cmd\n"); got != nil {
		t.Errorf("stale menu: %+v", got)
	}
	plain := DetectOpencode(stripANSI(pane))
	if plain == nil || slices.ContainsFunc(plain.Options, func(opt PromptOption) bool { return opt.Active }) {
		t.Errorf("unstyled selection must remain unknown: %+v", plain)
	}
}

func TestDetectOpencodeMiniRejection(t *testing.T) {
	const heading = "→ Read example.txt\n\n  △ Reject permission\n\n  Tell OpenCode what to do differently\n\n"
	initial := DetectOpencode(heading + "  Tell OpenCode what to do differently     enter confirm  esc cancel\n")
	if initial == nil || initial.Kind != KindOpencodeReject || initial.Input != "" {
		t.Fatalf("initial rejection: %+v", initial)
	}
	typed := DetectOpencode(heading + "  Leave the file unread.\n  enter confirm  esc cancel")
	if typed == nil || typed.ID != initial.ID || typed.Input != "Leave the file unread." {
		t.Fatalf("rejection with typed feedback: %+v", typed)
	}
	replaced := strings.Replace(heading, "→ Read example.txt", "→ Read a directory/\nwith a long path", 1)
	if got := DetectOpencode(replaced + "  Tell OpenCode what to do differently     enter confirm  esc cancel"); got == nil || got.ID == initial.ID {
		t.Errorf("replacement rejection: %+v", got)
	}
	if got := DetectOpencode(heading + "\n BUILD   ctrl+p cmd"); got != nil {
		t.Errorf("stale rejection: %+v", got)
	}
}

func TestDetectOpencodeMiniAlways(t *testing.T) {
	const gutter = "\x1b[48;2;15;23;42m"
	const active = "\x1b[48;5;6m"
	const body = "→ Read example.txt\n\n  △ Always allow\n\n  This will allow the following patterns until OpenCode\n  is restarted.\n\n  - example.txt\n  - sample.txt\n\n"
	const footer = "⇆ select  enter confirm  esc cancel"

	confirm := body + gutter + "\n  " + active + " Confirm " + gutter + "  Cancel\n\n  " + footer
	cancel := body + gutter + "\n   Confirm  " + active + " Cancel " + gutter + "  " + footer
	first, second := DetectOpencode(confirm), DetectOpencode(cancel)
	if first == nil || second == nil || first.Kind != KindOpencodeAlways || first.ID != second.ID {
		t.Fatalf("confirm=%+v cancel=%+v", first, second)
	}
	if first.Question != "Always allow" || !strings.Contains(first.Context, "- example.txt\n- sample.txt") {
		t.Errorf("confirmation scope: %+v", first)
	}
	if !slices.Equal(first.Options, []PromptOption{{Key: "confirm-always", Label: "Confirm", Active: true}, {Key: "cancel-always", Label: "Cancel"}}) ||
		!slices.Equal(second.Options, []PromptOption{{Key: "confirm-always", Label: "Confirm"}, {Key: "cancel-always", Label: "Cancel", Active: true}}) {
		t.Errorf("confirm options=%+v cancel options=%+v", first.Options, second.Options)
	}
	plain := DetectOpencode(stripANSI(confirm))
	if plain == nil || slices.ContainsFunc(plain.Options, func(opt PromptOption) bool { return opt.Active }) {
		t.Errorf("unstyled selection: %+v", plain)
	}
	if got := DetectOpencode(strings.Replace(confirm, "- sample.txt", "- other.txt", 1)); got == nil || got.ID == first.ID {
		t.Errorf("replacement scope: %+v", got)
	}
	if got := DetectOpencode(strings.Replace(confirm, "→ Read example.txt", "→ Read sample.txt", 1)); got == nil || got.ID == first.ID {
		t.Errorf("replacement tool request: %+v", got)
	}
	if got := DetectOpencode(confirm + "\n BUILD   ctrl+p cmd"); got != nil {
		t.Errorf("stale always confirmation: %+v", got)
	}
}

func TestDetectOpencodeMiniWrappedRejection(t *testing.T) {
	const heading = "→ Read example.txt\n\n△ Reject permission\n\nTell OpenCode what to do differently\n\n"
	const input = "Keep this file unread\nuse the fixture summary\nand answer directly;"
	initial := DetectOpencode(heading + "Tell OpenCode what to do differently     enter confirm  esc cancel")
	if initial == nil {
		t.Fatal("initial rejection prompt missing")
	}
	for _, footer := range []string{"\n  enter confirm  esc cancel", "     enter confirm  esc cancel"} {
		if got := DetectOpencode(heading + input + footer); got == nil || got.ID != initial.ID || got.Input != input {
			t.Errorf("wrapped rejection with footer %q: %+v", footer, got)
		}
	}
	centered := heading + strings.Replace(input, "summary\n", "summary     enter confirm  esc cancel\n", 1)
	if got := DetectOpencode(centered); got == nil || got.ID != initial.ID || got.Input != input {
		t.Errorf("centered rejection footer: %+v", got)
	}
	for _, stale := range []string{
		centered + "\n  BUILD   ctrl+p cmd",
		heading + "Keep this file unread\nuse the fixture summary     enter confirm  esc cancel\n\n  BUILD   ctrl+p cmd",
	} {
		if got := DetectOpencode(stale); got != nil {
			t.Errorf("stale rejection footer: %+v", got)
		}
	}
	placeholder := "→ Read example.txt\n△ Reject permission\n  \x1b[38;5;8m" + opencodeRejectPlaceholder + "\n  "
	for _, tc := range []struct{ ansi, want string }{
		{"\x1b[38;5;8m", ""},
		{"\x1b[39m", opencodeRejectPlaceholder},
	} {
		got := DetectOpencode(placeholder + tc.ansi + opencodeRejectPlaceholder + "\n  enter confirm  esc cancel")
		if got == nil || got.Input != tc.want {
			t.Errorf("placeholder with styling %q: %+v", tc.ansi, got)
		}
	}
}
