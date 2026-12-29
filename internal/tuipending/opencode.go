package tuipending

import (
	"regexp"
	"slices"
	"strings"
)

const (
	KindOpencodeHorizontal = "opencode-horizontal"
	KindOpencodeReject     = "opencode-reject"

	opencodeGutter            = '┃'
	opencodePermissionHeading = "△ Permission required"
	opencodeRejectHeading     = "△ Reject permission"
	opencodeRejectPrompt      = "Tell OpenCode what to do differently"
)

var (
	// The heading ends with "· from <title>" when a side session shows a
	// request of its parent. OpenCode shortens that text to fit the pane.
	opencodePermissionRe = regexp.MustCompile(`^` + opencodePermissionHeading + `(?:\s+·\s+(\S.*?))?(?:\s{2,}.*)?$`)
	opencodeRejectRe     = regexp.MustCompile(`^` + opencodeRejectHeading + `(?:\s{2,}.*)?$`)
	// "Always allow" is missing when the request has no pattern to save.
	opencodeOptionsRe = regexp.MustCompile(`^(Allow once)(?:\s+(Always allow))?\s+(Reject)(?:\s+|$)`)
	// The hints can start with a fullscreen toggle and are clipped at the
	// panel edge, which cuts "enter confirm" short in an 80-column pane.
	opencodeHintsRe       = regexp.MustCompile(`^(?:\S.*\s)?⇆\s+select(?:\s|$)`)
	opencodeRejectHintsRe = regexp.MustCompile(`(?:^|\s)enter\s+confirm\s+esc\s+cancel(?:\s{2,}.*)?$`)

	opencodeOptionKeys = []string{"once", "always", "reject"}

	// ansiEscapeRe matches terminal control sequences that tmux may preserve
	// in a capture.
	ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
)

// DetectOpencode returns the permission dialog shown by OpenCode's full-screen
// TUI, or nil when none is active. Only OpenCode panes should be passed.
//
// The permission menu has the semantic keys "once", "always" and "reject",
// limited to the options on screen. Rejecting a child session's request opens
// a second dialog for feedback, with the single key "confirm-reject".
//
// The active option is marked only by its background, so it is known only in a
// styled capture. Highlighting "Always allow" replaces the request with the
// patterns that would be saved, so the prompt has a different Context and ID
// while that option is active.
func DetectOpencode(pane string) *PendingPrompt {
	var lines []opencodeLine
	for _, line := range opencodePanel(pane) {
		if line = line.trim(); line.text != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	if heading := opencodePermissionRe.FindStringSubmatch(lines[0].text); heading != nil {
		return detectOpencodePermission(heading[1], lines[1:])
	}
	if opencodeRejectRe.MatchString(lines[0].text) {
		return detectOpencodeRejection(lines[1:])
	}
	return nil
}

func detectOpencodePermission(origin string, lines []opencodeLine) *PendingPrompt {
	menu := -1
	var match []int
	for i := len(lines) - 1; i >= 0 && menu < 0; i-- {
		if match = opencodeOptionsRe.FindStringSubmatchIndex(lines[i].text); match != nil {
			menu = i
		}
	}
	if menu < 0 {
		return nil
	}
	// In a narrow pane the hints are below the options.
	row := lines[menu]
	hints := row.text[match[1]:]
	if hints == "" && menu+1 < len(lines) {
		hints = lines[menu+1].text
	}
	if !opencodeHintsRe.MatchString(hints) {
		return nil
	}

	var options []PromptOption
	active := -1
	for i, key := range opencodeOptionKeys {
		start, end := match[2+2*i], match[3+2*i]
		if start < 0 {
			continue
		}
		if row.backgroundAt(start) != row.bar {
			if active >= 0 {
				// More than one highlight: the selection is unknown.
				active = len(opencodeOptionKeys)
			} else {
				active = len(options)
			}
		}
		options = append(options, PromptOption{Key: key, Label: row.text[start:end]})
	}
	if active >= 0 && active < len(options) {
		options[active].Active = true
	}

	var context []string
	if origin != "" {
		context = append(context, origin)
	}
	for _, line := range lines[:menu] {
		context = append(context, line.text)
	}
	request := strings.Join(context, "\n")
	return &PendingPrompt{
		ID:   PromptIDWithContext(opencodePermissionHeading, request, options),
		Kind: KindOpencodeHorizontal, Question: strings.TrimPrefix(opencodePermissionHeading, "△ "),
		Context: request, Options: options,
	}
}

// detectOpencodeRejection reads the feedback form. OpenCode does not show which
// request is being rejected.
func detectOpencodeRejection(lines []opencodeLine) *PendingPrompt {
	if len(lines) == 0 || !strings.HasPrefix(lines[0].text, opencodeRejectPrompt) {
		return nil
	}
	var input []string
	hints := false
	// The hints are beside the middle row of the feedback, or below it in a
	// narrow pane. Feedback that does not fit the pane pushes them off screen.
	for _, line := range slices.Backward(lines[1:]) {
		text := line.text
		if !hints {
			if at := opencodeRejectHintsRe.FindStringIndex(text); at != nil {
				hints = true
				text = strings.TrimSpace(text[:at[0]])
			}
		}
		if text != "" {
			input = append(input, text)
		}
	}
	slices.Reverse(input)
	options := []PromptOption{{Key: "confirm-reject", Label: "Confirm rejection"}}
	return &PendingPrompt{
		ID:   PromptIDWithContext(opencodeRejectHeading, "", options),
		Kind: KindOpencodeReject, Question: strings.TrimPrefix(opencodeRejectHeading, "△ "),
		Options: options, Input: strings.Join(input, "\n"), InputClipped: !hints,
	}
}

// opencodeLine is one pane row with the background of each of its bytes.
type opencodeLine struct {
	text        string
	backgrounds []string
	// bar is the background of the panel at the start of the row.
	bar string
}

func (l opencodeLine) slice(start, end int) opencodeLine {
	return opencodeLine{text: l.text[start:end], backgrounds: l.backgrounds[start:end], bar: l.bar}
}

func (l opencodeLine) trim() opencodeLine {
	start := len(l.text) - len(strings.TrimLeft(l.text, " \t"))
	return l.slice(start, max(start, len(strings.TrimRight(l.text, " \t\r"))))
}

func (l opencodeLine) backgroundAt(i int) string { return l.backgrounds[i] }

// opencodePanel returns the contents of the block at the bottom of the pane, or
// nil if the pane does not end with one. OpenCode draws a gutter to the left of
// each message, the composer and its dialogs. A dialog replaces the composer,
// so an active one is always the last block, while dialog text quoted in the
// transcript has another block below it.
func opencodePanel(pane string) []opencodeLine {
	rows := parseOpencodeLines(pane)
	end := len(rows)
	for end > 0 && strings.TrimSpace(rows[end-1].text) == "" {
		end--
	}
	var panel []opencodeLine
	for _, row := range slices.Backward(rows[:end]) {
		content, ok := opencodePanelRow(row)
		if !ok {
			break
		}
		panel = append(panel, content)
	}
	slices.Reverse(panel)
	return panel
}

// opencodePanelRow returns the part of a row inside the panel. In a wide pane
// the session sidebar continues on the same rows, after a gap that has the same
// background as the margin left of the gutter.
func opencodePanelRow(row opencodeLine) (opencodeLine, bool) {
	gutter := strings.IndexRune(row.text, opencodeGutter)
	if gutter < 0 || strings.TrimSpace(row.text[:gutter]) != "" {
		return opencodeLine{}, false
	}
	content := row.slice(gutter+len(string(opencodeGutter)), len(row.text))
	if content.text == "" {
		return content, true
	}
	content.bar = content.backgrounds[0]
	if gutter == 0 || row.backgrounds[gutter] == row.backgrounds[0] {
		return content, true
	}
	margin := row.backgrounds[0]
	end := len(content.text)
	for end > 0 && content.backgrounds[end-1] != margin {
		end--
	}
	if end == 0 {
		return content, true
	}
	for end > 0 && content.backgrounds[end-1] == margin {
		end--
	}
	return content.slice(0, end), true
}

// parseOpencodeLines splits a capture into rows of visible text. tmux carries
// styling over from one row to the next.
func parseOpencodeLines(pane string) []opencodeLine {
	var rows []opencodeLine
	background := ""
	for _, raw := range strings.Split(pane, "\n") {
		var text strings.Builder
		var backgrounds []string
		add := func(s string) {
			text.WriteString(s)
			for range len(s) {
				backgrounds = append(backgrounds, background)
			}
		}
		pos := 0
		for _, match := range ansiEscapeRe.FindAllStringIndex(raw, -1) {
			add(raw[pos:match[0]])
			background = sgrBackground(raw[match[0]:match[1]], background)
			pos = match[1]
		}
		add(raw[pos:])
		rows = append(rows, opencodeLine{text: text.String(), backgrounds: backgrounds})
	}
	return rows
}

// sgrBackground returns the background after an escape sequence.
func sgrBackground(seq, background string) string {
	if !strings.HasSuffix(seq, "m") {
		return background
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
	return background
}
