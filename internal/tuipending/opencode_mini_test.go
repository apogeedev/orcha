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
