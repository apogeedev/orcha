package tuipending

import (
	"regexp"
	"strings"
)

const (
	KindOpencodeHorizontal    = "opencode-horizontal"
	KindOpencodeAlways        = "opencode-always"
	KindOpencodeReject        = "opencode-reject"
	opencodePermissionHeading = "△ Permission required"
	opencodeAlwaysHeading     = "△ Always allow"
	opencodeRejectHeading     = "△ Reject permission"
	opencodeRejectPlaceholder = "Tell OpenCode what to do differently"
)

type opencodeMiniMenu struct {
	kind, heading   string
	options, footer *regexp.Regexp
	keys            []string
}

var opencodeMiniMenus = []opencodeMiniMenu{
	{
		kind: KindOpencodeHorizontal, heading: opencodePermissionHeading,
		options: regexp.MustCompile(`^\s*(Allow once)\s+(Allow always)\s+(Reject)(?:\s+|$)`),
		footer:  regexp.MustCompile(`^⇆\s+select\s+enter\s+confirm\s+esc\s+reject$`),
		keys:    []string{"once", "always", "reject"},
	},
	{
		kind: KindOpencodeAlways, heading: opencodeAlwaysHeading,
		options: regexp.MustCompile(`^\s*(Confirm)\s+(Cancel)(?:\s+|$)`),
		footer:  regexp.MustCompile(`^⇆\s+select\s+enter\s+confirm\s+esc\s+cancel$`),
		keys:    []string{"confirm-always", "cancel-always"},
	},
}

var opencodeRejectFooter = regexp.MustCompile(`(?:^|\s+)enter\s+confirm\s+esc\s+cancel$`)

func detectOpencodeMini(pane string) *PendingPrompt {
	// Strip SGR when locating visible content, but keep the raw row and its
	// preceding SGR state for reading the selected option's background.
	raw := strings.Split(pane, "\n")
	var rows []int
	var lines []string
	for i, line := range raw {
		if visible := strings.TrimSpace(stripANSI(line)); visible != "" {
			rows = append(rows, i)
			lines = append(lines, visible)
		}
	}
	if len(lines) == 0 {
		return nil
	}

	for _, dialog := range opencodeMiniMenus {
		if prompt := detectOpencodeMiniMenu(pane, raw, rows, lines, dialog); prompt != nil {
			return prompt
		}
	}

	return detectOpencodeMiniRejection(raw, rows, lines)
}

func detectOpencodeMiniRejection(raw []string, rows []int, lines []string) *PendingPrompt {
	const maxInputRows = 3
	last := len(lines) - 1
	// The footer can follow the three-row textarea or share one of its rows.
	// Bound the scan to a dialog that ends at the bottom of the visible content.
	for i := last - 2; i >= max(0, last-maxInputRows-2); i-- {
		if lines[i] != opencodeRejectHeading || lines[i+1] != opencodeRejectPlaceholder {
			continue
		}
		first := i + 2
		footerRow := last
		footer := opencodeRejectFooter.FindStringIndex(lines[last])
		// When three consecutive feedback rows share the layout with the
		// footer, OpenCode aligns the hotkeys beside the middle row.
		if last-first == 2 && rows[last] == rows[first]+2 {
			if middle := opencodeRejectFooter.FindStringIndex(lines[first+1]); middle != nil && middle[0] > 0 {
				footerRow, footer = first+1, middle
			}
		}
		if footer == nil || (last-first == maxInputRows && footer[0] != 0) {
			return nil
		}
		inputRows := append([]string(nil), lines[first:]...)
		inputRows[footerRow-first] = lines[footerRow][:footer[0]]
		input := strings.TrimSpace(strings.Join(inputRows, "\n"))
		if input == opencodeRejectPlaceholder {
			titlePrefix, _, _ := strings.Cut(raw[rows[i+1]], opencodeRejectPlaceholder)
			inputPrefix, _, _ := strings.Cut(raw[rows[first]], opencodeRejectPlaceholder)
			if stripANSI(titlePrefix) == titlePrefix || titlePrefix == inputPrefix {
				input = ""
			}
		}
		context := opencodeToolContext(lines, i)
		options := []PromptOption{{Key: "confirm-reject", Label: "Confirm rejection"}}
		return &PendingPrompt{
			ID:   PromptIDWithContext(opencodeRejectHeading, context, options),
			Kind: KindOpencodeReject, Question: "Reject permission",
			Context: context, Options: options, Input: input,
		}
	}
	return nil
}

func opencodeToolContext(lines []string, heading int) string {
	for j := heading - 1; j >= 0; j-- {
		if strings.HasPrefix(lines[j], "→ ") {
			return strings.TrimPrefix(strings.Join(lines[j:heading], "\n"), "→ ")
		}
		if strings.HasPrefix(lines[j], "› ") {
			break
		}
	}
	return ""
}

func detectOpencodeMiniMenu(pane string, raw []string, rows []int, lines []string, dialog opencodeMiniMenu) *PendingPrompt {
	last := len(lines) - 1
	menu := last
	// In a narrow pane, OpenCode puts the hotkeys below the choices.
	if dialog.footer.MatchString(lines[last]) {
		menu--
	}
	if menu < 0 {
		return nil
	}
	row := stripANSI(raw[rows[menu]])
	match := dialog.options.FindStringSubmatchIndex(row)
	if match == nil {
		return nil
	}
	footer := strings.TrimSpace(row[match[1]:])
	if menu != last {
		if footer != "" {
			return nil
		}
		footer = lines[last]
	}
	if !dialog.footer.MatchString(footer) {
		return nil
	}

	// The request body can include several paths or wrapped commands. Retain
	// all visible rows belonging to the dialog for the stale-prompt check.
	start := menu
	for i := menu - 1; i >= 0; i-- {
		if lines[i] == dialog.heading {
			start = i + 1
			break
		}
		if strings.HasPrefix(lines[i], "› ") || dialog.options.MatchString(lines[i]) {
			break
		}
		start = i
	}
	if start == menu {
		return nil
	}
	context := strings.Join(lines[start:menu], "\n")
	if dialog.kind == KindOpencodeAlways {
		if start == 0 || lines[start-1] != dialog.heading {
			return nil
		}
		if tool := opencodeToolContext(lines, start-1); tool != "" {
			context = tool + "\n\n" + context
		}
	}

	options := make([]PromptOption, len(dialog.keys))
	backgrounds := make([]string, len(dialog.keys))
	rowStart := 0
	for _, line := range raw[:rows[menu]] {
		rowStart += len(line) + 1
	}
	for i, key := range dialog.keys {
		labelStart := match[2+2*i]
		options[i] = PromptOption{Key: key, Label: row[labelStart:match[3+2*i]]}
		backgrounds[i] = backgroundAt(pane, rowStart, labelStart)
	}
	if dialog.kind == KindOpencodeAlways {
		// Both choices differ when one is selected. Compare to the menu
		// background in the gutter before either choice.
		if match[2] > 0 && backgrounds[0] != backgrounds[1] {
			bar := backgroundAt(pane, rowStart, 0)
			options[0].Active = backgrounds[1] == bar
			options[1].Active = backgrounds[0] == bar
		}
	} else {
		for i, background := range backgrounds {
			if background != backgrounds[(i+1)%3] && backgrounds[(i+1)%3] == backgrounds[(i+2)%3] {
				options[i].Active = true
			}
		}
	}
	return &PendingPrompt{
		ID:   PromptIDWithContext(dialog.heading, context, options),
		Kind: dialog.kind, Question: strings.TrimPrefix(dialog.heading, "△ "), Context: context, Options: options,
	}
}

// backgroundAt reads the tmux SGR background at a visible byte offset on a
// row. tmux can set the bar background on a preceding otherwise blank row.
func backgroundAt(pane string, rowStart, column int) string {
	background := ""
	escapeBytes := 0
	for _, match := range ansiEscapeRe.FindAllStringIndex(pane, -1) {
		if match[0] >= rowStart {
			if match[0]-rowStart-escapeBytes > column {
				break
			}
			escapeBytes += match[1] - match[0]
		}
		seq := pane[match[0]:match[1]]
		if !strings.HasSuffix(seq, "m") {
			continue
		}
		params := strings.Split(seq[2:len(seq)-1], ";")
		for i := 0; i < len(params); i++ {
			switch p := params[i]; p {
			case "", "0", "49":
				background = ""
			case "40", "41", "42", "43", "44", "45", "46", "47",
				"100", "101", "102", "103", "104", "105", "106", "107":
				background = p
			case "38", "48", "58":
				if i+1 == len(params) {
					continue
				}
				n := 0
				switch params[i+1] {
				case "5":
					n = 2
				case "2":
					n = 4
				}
				if n > 0 && i+n < len(params) {
					if p == "48" {
						background = strings.Join(params[i+1:i+n+1], ";")
					}
					i += n
				}
			}
		}
	}
	return background
}
