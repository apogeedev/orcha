package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Colours of the OpenCode 2.7.0 TUI. tuipending.DetectOpencode reads the active
// option from the backgrounds.
const (
	margin    = "\x1b[48;2;8;8;8m"
	panel     = "\x1b[48;2;20;20;20m"
	optionBar = "\x1b[48;2;32;32;32m"
	highlight = "\x1b[48;2;35;52;75m"
	reset     = "\x1b[0m"
)

// permissionOptions is the dialog's menu, in the order OpenCode paints it.
var permissionOptions = []struct{ key, label string }{
	{"once", "Allow once"},
	{"always", "Always allow"},
	{"reject", "Reject"},
}

// client is the TUI's connection to its server.
type client struct{ base, session, password string }

// tui is the persistent terminal client. It never opens the database: it paints
// what the server reports.
func tui(argv []string, base, session string) error {
	appendRecord("invocations.jsonl", map[string]any{"pid": os.Getpid(), "argv": argv})
	c := client{base, session, os.Getenv("OPENCODE_PASSWORD")}
	if c.password == "" {
		return refuseLaunch("the TUI environment has no OPENCODE_PASSWORD")
	}
	// Suppress echo for the whole session: the daemon nudges idle panes, and an
	// echoed nudge would register as pane activity and defeat stuck detection.
	// Raw mode additionally delivers arrow keys byte by byte without waiting
	// for a newline, which the permission dialog needs. Without a tty there is
	// nothing to configure, so failures are ignored.
	stty := exec.Command("stty", "raw", "-echo")
	stty.Stdin = os.Stdin
	_ = stty.Run()
	keys := make(chan string)
	go readKeys(os.Stdin, keys)

	// The session is open before the composer is drawn, as in the real TUI, so
	// a worker that stops waiting for the composer is refused by the server.
	// The server is told first: the worker may read the footer the instant it
	// is painted.
	var current screen
	if err := c.call("GET", "screen", nil, &current); err != nil {
		return err
	}
	fmt.Print("Loading session\r\n")
	time.Sleep(500 * time.Millisecond)
	if err := c.call("POST", "composer", nil, nil); err != nil {
		return err
	}
	cursor := 0
	paint(current, cursor)

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case key, ok := <-keys:
			if !ok {
				return errors.New("fake opencode: the terminal closed")
			}
			if current.Dialog == 0 {
				continue
			}
			switch key {
			case "left":
				cursor = max(cursor-1, 0)
			case "right":
				cursor = min(cursor+1, len(permissionOptions)-1)
			case "enter":
				answer := permissionAnswer{Dialog: current.Dialog, Key: permissionOptions[cursor].key}
				if err := c.call("POST", "answer", answer, nil); err != nil {
					return err
				}
				current.Dialog = 0
			}
			paint(current, cursor)
		case <-ticker.C:
			var next screen
			if err := c.call("GET", "screen", nil, &next); err != nil {
				return err
			}
			if next.Exit {
				return nil
			}
			if next.Dialog == current.Dialog && slices.Equal(next.Lines, current.Lines) {
				continue
			}
			if next.Dialog != current.Dialog {
				cursor = 0
			}
			current = next
			paint(current, cursor)
		}
	}
}

func (c client) call(method, action string, data, result any) error {
	var body io.Reader
	if data != nil {
		body = bytes.NewReader([]byte(encode(data)))
	}
	req, err := http.NewRequest(method, c.base+"/fake/session/"+c.session+"/"+action, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth("opencode", c.password)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		message, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("fake opencode: %s %s: %s", method, action, bytes.TrimSpace(message))
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}

// readKeys reports the keys the dialog understands. Arrow keys arrive as either
// the normal (ESC [ C/D) or application-cursor (ESC O C/D) form depending on how
// tmux encodes them. Everything else is dropped.
func readKeys(in io.Reader, keys chan<- string) {
	defer close(keys)
	buf := make([]byte, 64)
	var pending []byte
	for {
		n, err := in.Read(buf)
		if err != nil {
			return
		}
		pending = append(pending, buf[:n]...)
		for len(pending) > 0 {
			size := 1
			if pending[0] == 0x1b {
				// An escape sequence split across two reads stays in the
				// buffer until its remaining bytes arrive.
				if len(pending) < 3 {
					break
				}
				size = 3
			}
			switch string(pending[:size]) {
			case "\r", "\n":
				keys <- "enter"
			case "\x1b[C", "\x1bOC":
				keys <- "right"
			case "\x1b[D", "\x1bOD":
				keys <- "left"
			}
			pending = pending[size:]
		}
	}
}

// paint redraws the conversation with the composer below it. A permission dialog
// replaces the composer.
func paint(s screen, cursor int) {
	var out strings.Builder
	out.WriteString(reset + "\x1b[2J\x1b[H")
	for _, line := range s.Lines {
		out.WriteString(line + "\r\n")
	}
	out.WriteString("\r\n")
	if s.Dialog > 0 {
		paintDialog(&out, s.Dialog, cursor)
	} else {
		row(&out, panel, "")
		// The worker waits for " auto · " before it submits the kickoff.
		row(&out, panel, "  Build auto · Fake model")
		out.WriteString("  ╹" + strings.Repeat("▀", panelWidth) + "\r\n")
	}
	fmt.Print(out.String())
}

// panelWidth is the width of a panel in an 80-column pane.
const panelWidth = 75

func paintDialog(out *strings.Builder, number, cursor int) {
	command := fmt.Sprintf("./scripts/fake-tool-%d.sh", number)
	request := []string{"  $ " + command}
	if permissionOptions[cursor].key == "always" {
		// Highlighting this option hides the request behind what it would save.
		request = []string{
			"  This will always allow the following patterns for this project.", "", "  - " + command + " *",
		}
	}
	row(out, panel, "")
	row(out, panel, "  △ Permission required")
	row(out, panel, "")
	for _, line := range request {
		row(out, panel, line)
	}
	row(out, panel, "")
	row(out, optionBar, "")
	menu := []string{"  "}
	for i, option := range permissionOptions {
		label := " " + option.label + " "
		if i == cursor {
			label = highlight + label + optionBar
		}
		menu = append(menu, label, " ")
	}
	row(out, optionBar, append(menu, " ctrl+f fullscreen  ⇆ select  enter confirm")...)
	row(out, optionBar, "")
}

// row paints one line of a panel. Text beyond the panel's edge is clipped, as
// the hints are in the real dialog.
func row(out *strings.Builder, background string, cells ...string) {
	out.WriteString(margin + "  " + panel + "┃" + background)
	left := panelWidth
	for _, cell := range cells {
		for cell != "" {
			if strings.HasPrefix(cell, "\x1b") {
				end := strings.IndexByte(cell, 'm') + 1
				out.WriteString(cell[:end])
				cell = cell[end:]
				continue
			}
			_, size := utf8.DecodeRuneInString(cell)
			if left > 0 {
				out.WriteString(cell[:size])
				left--
			}
			cell = cell[size:]
		}
	}
	out.WriteString(strings.Repeat(" ", left) + reset + "\r\n")
}
