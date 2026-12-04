package tuipending

import (
	"regexp"
	"strings"
)

const (
	KindOpencodeHorizontal    = "opencode-horizontal"
	KindOpencodeReject        = "opencode-reject"
	opencodePermissionHeading = "△ Permission required"
	opencodeRejectHeading     = "△ Reject permission"
	opencodeRejectPlaceholder = "Tell OpenCode what to do differently"
)

var (
	opencodeMiniOptions  = regexp.MustCompile(`^\s*(Allow once)\s+(Allow always)\s+(Reject)(?:\s+|$)`)
	opencodeMiniFooter   = regexp.MustCompile(`^⇆\s+select\s+enter\s+confirm\s+esc\s+reject$`)
	opencodeRejectFooter = regexp.MustCompile(`(?:^|\s+)enter\s+confirm\s+esc\s+cancel$`)
)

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

	last := len(lines) - 1
	if footer := opencodeRejectFooter.FindStringIndex(lines[last]); footer != nil {
		for i := last - 1; i >= 0; i-- {
			if lines[i] == opencodeRejectHeading && lines[i+1] == opencodeRejectPlaceholder {
				context := ""
				for j := i - 1; j >= 0; j-- {
					if strings.HasPrefix(lines[j], "→ ") {
						context = strings.TrimPrefix(strings.Join(lines[j:i], "\n"), "→ ")
						break
					}
					if strings.HasPrefix(lines[j], "› ") {
						break
					}
				}
				input := strings.TrimSpace(lines[last][:footer[0]])
				// Narrow panes can put the confirmation footer below the field.
				if footer[0] == 0 && last > i+2 {
					input = lines[last-1]
				}
				if input == opencodeRejectPlaceholder {
					input = ""
				}
				options := []PromptOption{{Key: "confirm-reject", Label: "Confirm rejection"}}
				return &PendingPrompt{
					ID:   PromptIDWithContext(opencodeRejectHeading, context, options),
					Kind: KindOpencodeReject, Question: "Reject permission",
					Context: context, Options: options, Input: input,
				}
			}
		}
	}

	menu := last
	// In a narrow pane, OpenCode puts the hotkeys below the choices.
	if opencodeMiniFooter.MatchString(lines[last]) {
		menu--
	}
	if menu < 0 {
		return nil
	}
	row := stripANSI(raw[rows[menu]])
	match := opencodeMiniOptions.FindStringSubmatchIndex(row)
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
	if !opencodeMiniFooter.MatchString(footer) {
		return nil
	}

	var options []PromptOption
	var backgrounds [3]string
	rowStart := 0
	for _, line := range raw[:rows[menu]] {
		rowStart += len(line) + 1
	}
	for i := range backgrounds {
		labelStart := match[2+2*i]
		label := row[labelStart:match[3+2*i]]
		options = append(options, PromptOption{Key: opencodeKeyForLabel[label], Label: label})
		backgrounds[i] = backgroundAt(pane, rowStart, labelStart)
	}
	for i, background := range backgrounds {
		if background != backgrounds[(i+1)%3] && backgrounds[(i+1)%3] == backgrounds[(i+2)%3] {
			options[i].Active = true
		}
	}

	// The request body can include several paths or wrapped commands. Retain
	// all visible rows belonging to the dialog for the stale-prompt check.
	start := menu
	for i := menu - 1; i >= 0; i-- {
		if lines[i] == opencodePermissionHeading {
			start = i + 1
			break
		}
		if strings.HasPrefix(lines[i], "› ") || opencodeMiniOptions.MatchString(lines[i]) {
			break
		}
		start = i
	}
	if start == menu {
		return nil
	}
	context := strings.Join(lines[start:menu], "\n")
	return &PendingPrompt{
		ID:   PromptIDWithContext(opencodePermissionHeading, context, options),
		Kind: KindOpencodeHorizontal, Question: "Permission required",
		Context: context, Options: options,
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
