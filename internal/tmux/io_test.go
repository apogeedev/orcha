package tmux

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"orcha/internal/conversation"
)

func TestSendPromptDeliversMultiLineAndCapturePaneReadsBack(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	session := "orcha-test-io"

	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() error = %v", err)
	}

	// Spawn a fresh window running `cat`, which echoes every line we send.
	if _, err := client.run(ctx, "new-window", "-t", sessionTarget(session), "-n", "echo", "cat"); err != nil {
		t.Fatalf("new-window cat error = %v", err)
	}

	prompt := "hello orcha\nsecond line\nthird line"
	if err := client.SendPrompt(ctx, session, "echo", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}

	got := waitForCapture(t, client, session, "echo", 200, func(s string) bool {
		return strings.Contains(s, "hello orcha") && strings.Contains(s, "third line")
	})

	if !strings.Contains(got, "hello orcha") || !strings.Contains(got, "third line") {
		t.Fatalf("CapturePane() = %q, missing prompt lines", got)
	}
}

func TestSendPromptRoutesLongPromptsThroughBuffer(t *testing.T) {
	t.Parallel()

	// For long prompts we verify the tmux CLI contract (load-buffer +
	// paste-buffer) rather than terminal echo — cooked ptys truncate very
	// long single lines at MAX_CANON, which would flake the echo check.
	var calls [][]string
	prompt := strings.Repeat("a", inlinePromptThreshold+64)
	needle := pasteNeedle(prompt)
	var enterSent bool
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				// Gate check: return needle so waitForPasteRendered passes immediately.
				return []byte(needle + "\n"), nil
			}
			// Post-Enter verification: needle gone (submitted successfully).
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}

	var sawLoad, sawPaste, sawEnter, sawBracketFlag bool
	for _, c := range calls {
		switch {
		case len(c) > 0 && c[0] == "load-buffer":
			sawLoad = true
		case len(c) > 0 && c[0] == "paste-buffer":
			sawPaste = true
			for _, a := range c {
				if a == "-p" {
					sawBracketFlag = true
				}
			}
		case len(c) >= 2 && c[0] == "send-keys" && lastArg(c) == "Enter":
			sawEnter = true
		case len(c) > 0 && c[0] == "send-keys":
			// -l with the literal prompt must NOT be used for long payloads.
			for _, a := range c {
				if a == "-l" {
					t.Fatalf("long prompt used send-keys -l: %v", c)
				}
			}
		}
	}
	if !sawLoad || !sawPaste || !sawEnter {
		t.Fatalf("missing expected calls; got %v", calls)
	}
	if !sawBracketFlag {
		t.Fatalf("paste-buffer call missing -p flag; got %v", calls)
	}
}

func TestSendPromptUsesDistinctBuffersForConcurrentLongPrompts(t *testing.T) {
	t.Parallel()

	var (
		mu           sync.Mutex
		calls        [][]string
		loadNames    []string
		pasteNames   []string
		deleteNames  []string
		enterSentFor = make(map[string]bool)
		loadReady    = make(chan struct{}, 2)
		releaseLoad  = make(chan struct{})
	)

	prompt := strings.Repeat("a", inlinePromptThreshold+64)
	needle := pasteNeedle(prompt)

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, append([]string(nil), args...))
		mu.Unlock()

		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "load-buffer":
			name, ok := bufferNameArg(args)
			if !ok {
				return nil, fmt.Errorf("missing -b arg in %v", args)
			}
			mu.Lock()
			loadNames = append(loadNames, name)
			mu.Unlock()
			loadReady <- struct{}{}
			<-releaseLoad
		case "paste-buffer":
			name, ok := bufferNameArg(args)
			if !ok {
				return nil, fmt.Errorf("missing -b arg in %v", args)
			}
			mu.Lock()
			pasteNames = append(pasteNames, name)
			mu.Unlock()
		case "delete-buffer":
			name, ok := bufferNameArg(args)
			if !ok {
				return nil, fmt.Errorf("missing -b arg in %v", args)
			}
			mu.Lock()
			deleteNames = append(deleteNames, name)
			mu.Unlock()
		case "send-keys":
			if lastArg(args) == "Enter" {
				target := targetFromArgs(args)
				mu.Lock()
				enterSentFor[target] = true
				mu.Unlock()
			}
		case "capture-pane":
			target := targetFromArgs(args)
			mu.Lock()
			entered := enterSentFor[target]
			mu.Unlock()
			if !entered {
				// Gate check: return needle so waitForPasteRendered passes immediately.
				return []byte(needle + "\n"), nil
			}
			// Post-Enter verification: needle gone (submitted successfully).
			return nil, nil
		}

		return nil, nil
	}

	client := New(WithRunner(runner))

	errCh := make(chan error, 2)
	go func() {
		errCh <- client.SendPrompt(context.Background(), "sess", "win-a", prompt)
	}()
	go func() {
		errCh <- client.SendPrompt(context.Background(), "sess", "win-b", prompt)
	}()

	for range 2 {
		select {
		case <-loadReady:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for concurrent load-buffer calls; got %v", calls)
		}
	}
	close(releaseLoad)

	for range 2 {
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("SendPrompt() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for SendPrompt completion; got %v", calls)
		}
	}

	mu.Lock()
	defer mu.Unlock()

	if len(loadNames) != 2 {
		t.Fatalf("load-buffer names = %v, want 2 entries", loadNames)
	}
	if loadNames[0] == loadNames[1] {
		t.Fatalf("concurrent load-buffer names = %v, want distinct buffer names", loadNames)
	}
	if len(pasteNames) != 2 || len(deleteNames) != 2 {
		t.Fatalf("paste names = %v delete names = %v, want 2 each", pasteNames, deleteNames)
	}

	want := map[string]int{
		loadNames[0]: 1,
		loadNames[1]: 1,
	}
	for _, name := range pasteNames {
		want[name]--
	}
	for _, name := range deleteNames {
		want[name]--
	}
	for name, remaining := range want {
		if remaining != -1 {
			t.Fatalf("buffer %q did not get one paste and one delete; load=%v paste=%v delete=%v", name, loadNames, pasteNames, deleteNames)
		}
	}
}

func lastArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[len(args)-1]
}

func bufferNameArg(args []string) (string, bool) {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-b" {
			return args[i+1], true
		}
	}
	return "", false
}

func targetFromArgs(args []string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-t" {
			return args[i+1]
		}
	}
	return ""
}

func TestCapturePaneOnMissingWindowReturnsSentinel(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	session := "orcha-test-missing-win"

	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() error = %v", err)
	}

	_, err := client.CapturePane(ctx, session, "does-not-exist", 10)
	if !errors.Is(err, ErrWindowNotFound) {
		t.Fatalf("CapturePane() err = %v, want ErrWindowNotFound", err)
	}
}

func TestCurrentCommandReportsForegroundProcess(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	session := "orcha-test-current-command"

	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() error = %v", err)
	}

	if _, err := client.run(ctx, "new-window", "-t", sessionTarget(session), "-n", "echo", "cat"); err != nil {
		t.Fatalf("new-window cat error = %v", err)
	}

	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Fatalf("cat not found in PATH: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(catPath)
	if err != nil {
		t.Fatalf("resolve cat symlinks: %v", err)
	}
	wantCmd := filepath.Base(resolved)

	command := waitForCurrentCommand(t, client, session, "echo", func(s string) bool {
		return s == wantCmd
	})
	if command != wantCmd {
		t.Fatalf("CurrentCommand() = %q, want %q", command, wantCmd)
	}
}

func TestCurrentCommandReportsMarkedOpenCodePaneState(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	const session = "orcha-test-opencode-command"
	const window = "open-worker"
	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	target := windowTarget(session, window)
	for _, args := range [][]string{
		{"new-window", "-t", sessionTarget(session), "-n", window, "cat"},
		{"set-option", "-p", "-t", target, opencodeWorkerPaneOption, "1"},
		{"set-option", "-w", "-t", target, "remain-on-exit", "on"},
	} {
		if _, err := client.run(ctx, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}

	if got, err := client.CurrentCommand(ctx, session, window); got != "opencode" || err != nil {
		t.Fatalf("CurrentCommand() = %q, %v, want opencode", got, err)
	}
	if err := client.SendKey(ctx, session, window, "C-d"); err != nil {
		t.Fatal(err)
	}
	if got := waitForCurrentCommand(t, client, session, window, func(s string) bool { return s == "dead" }); got != "dead" {
		t.Fatalf("CurrentCommand() = %q, want dead", got)
	}
}

func TestInspectWindowOnMissingWindowReturnsSentinel(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	session := "orcha-test-inspect-missing"

	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatalf("EnsureSession() error = %v", err)
	}

	_, err := client.InspectWindow(ctx, session, "does-not-exist", 10)
	if !errors.Is(err, ErrWindowNotFound) {
		t.Fatalf("InspectWindow() err = %v, want ErrWindowNotFound", err)
	}
}

func TestSendKeysUsesOneCommand(t *testing.T) {
	t.Parallel()
	var calls [][]string
	client := New(WithRunner(func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		return nil, nil
	}))
	if err := client.SendKeys(context.Background(), "sess", "win", "Right", "Enter"); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"send-keys", "-t", "=sess:win", "Right", "Enter"}}; !reflect.DeepEqual(calls, want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
	for _, keys := range [][]string{nil, {"Right", ""}} {
		if err := client.SendKeys(context.Background(), "sess", "win", keys...); err == nil {
			t.Errorf("SendKeys(%q) error = nil", keys)
		}
	}
}

func TestSendPromptDoubleDashBeforeArgvHostilePayloads(t *testing.T) {
	t.Parallel()

	payloads := []string{"-", "-l", "--help", "- markdown bullet"}
	for _, payload := range payloads {
		payload := payload
		t.Run(payload, func(t *testing.T) {
			t.Parallel()

			var captured [][]string
			runner := func(ctx context.Context, args ...string) ([]byte, error) {
				captured = append(captured, append([]string(nil), args...))
				return nil, nil
			}
			client := New(WithRunner(runner))

			if err := client.SendPrompt(context.Background(), "sess", "win", payload); err != nil {
				t.Fatalf("SendPrompt() error = %v", err)
			}

			var sendKeysCall []string
			for _, call := range captured {
				if len(call) > 0 && call[0] == "send-keys" && len(call) > 1 && call[1] != "-t" {
					continue
				}
				if len(call) > 0 && call[0] == "send-keys" {
					// find the -l flag call (not the Enter call)
					for i, a := range call {
						if a == "-l" && i+2 < len(call) && call[i+1] == "--" {
							sendKeysCall = call
							break
						}
					}
				}
			}

			// Verify the exact argv ordering: send-keys -t <target> -l -- <payload>
			want := []string{"send-keys", "-t", "=sess:win", "-l", "--", payload}
			if sendKeysCall == nil {
				t.Fatalf("no send-keys call with -l -- found; calls = %v", captured)
			}
			if len(sendKeysCall) != len(want) {
				t.Fatalf("send-keys argv = %v, want %v", sendKeysCall, want)
			}
			for i, a := range want {
				if sendKeysCall[i] != a {
					t.Fatalf("send-keys argv[%d] = %q, want %q; full argv = %v", i, sendKeysCall[i], a, sendKeysCall)
				}
			}
		})
	}
}

func TestSendLiteralDoubleDashBeforeArgvHostilePayloads(t *testing.T) {
	t.Parallel()

	payloads := []string{"-", "-l", "--help", "- markdown bullet"}
	for _, payload := range payloads {
		payload := payload
		t.Run(payload, func(t *testing.T) {
			t.Parallel()

			var captured [][]string
			runner := func(ctx context.Context, args ...string) ([]byte, error) {
				captured = append(captured, append([]string(nil), args...))
				return nil, nil
			}
			client := New(WithRunner(runner))

			if err := client.SendLiteral(context.Background(), "sess", "win", payload); err != nil {
				t.Fatalf("SendLiteral() error = %v", err)
			}

			if len(captured) != 1 {
				t.Fatalf("expected exactly 1 call, got %v", captured)
			}
			call := captured[0]
			want := []string{"send-keys", "-t", "=sess:win", "-l", "--", payload}
			if len(call) != len(want) {
				t.Fatalf("send-keys argv = %v, want %v", call, want)
			}
			for i, a := range want {
				if call[i] != a {
					t.Fatalf("send-keys argv[%d] = %q, want %q; full argv = %v", i, call[i], a, call)
				}
			}
		})
	}
}

func TestSendLiteralPreservesTrailingSemicolon(t *testing.T) {
	t.Parallel()

	client := newIsolatedTmuxClient(t)
	ctx := context.Background()
	const session = "orcha-test-literal"
	if err := client.EnsureSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	if _, err := client.run(ctx, "new-window", "-t", sessionTarget(session), "-n", "echo", "stty -echo; printf 'ready\\n'; cat"); err != nil {
		t.Fatal(err)
	}
	waitForCapture(t, client, session, "echo", 20, func(s string) bool {
		return strings.Contains(s, "ready")
	})
	for _, payload := range []string{"do not read;", ";", "two;;", `backslash\;`} {
		if err := client.SendLiteral(ctx, session, "echo", payload); err != nil {
			t.Fatal(err)
		}
		if err := client.SendKey(ctx, session, "echo", "Enter"); err != nil {
			t.Fatal(err)
		}
		expected := "\n" + payload + "\n"
		got := waitForCapture(t, client, session, "echo", 20, func(s string) bool {
			return strings.Contains("\n"+s+"\n", expected)
		})
		if !strings.Contains("\n"+got+"\n", expected) {
			t.Fatalf("capture missing exact line %q: %q", payload, got)
		}
	}
}

func TestSendPromptRetriesEnterWhenInputStuck(t *testing.T) {
	t.Parallel()

	var enterCount int
	captureCall := 0
	prompt := "hello world"

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			captureCall++
			if captureCall == 1 {
				// First verify: prompt still on the input line.
				return []byte(prompt + "\n"), nil
			}
			// Second verify: input cleared.
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if enterCount != 2 {
		t.Fatalf("Enter sends = %d, want 2 (initial + 1 retry)", enterCount)
	}
}

func TestSendPromptReturnsErrorOnPersistentStuckInput(t *testing.T) {
	t.Parallel()

	prompt := "hello world"
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "capture-pane" {
			// Always report prompt still in input.
			return []byte(prompt + "\n"), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	err := client.SendPrompt(context.Background(), "sess", "win", prompt)
	if err == nil {
		t.Fatalf("SendPrompt() error = nil, want non-nil after %d attempts", sendPromptMaxRetries+1)
	}
}

func TestSendPromptDetectsStuckInputBehindFooterLines(t *testing.T) {
	// Regression: old implementation checked only the absolute last captured
	// line, so a TUI that renders a separator + status bar below the input area
	// would silently return nil while the prompt was still in the input box.
	t.Parallel()

	var enterCount int
	captureCall := 0
	prompt := "hello world"
	// Simulate a TUI whose visible pane looks like:
	//   ...history...
	//   > hello world   ← input line (stuck)
	//   ──────────────  ← separator
	//   [status bar]    ← status
	//   (blank row)     ← remaining terminal row
	stuckPane := "...history...\n> hello world\n──────────────\n[status bar]\n\n"

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			captureCall++
			if captureCall == 1 {
				return []byte(stuckPane), nil
			}
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if enterCount != 2 {
		t.Fatalf("Enter sends = %d, want 2 (initial + 1 retry after footer-obscured stuck input)", enterCount)
	}
}

func TestSendPromptDetectsStuckInputInTallPane(t *testing.T) {
	// Regression: when the terminal is tall (e.g. 40 rows) Claude Code renders
	// the input box near the top of the pane (row 2), with separator + status
	// rows below it and many blank rows filling the rest of the screen. A fixed
	// bottom-N scan misses the needle entirely.
	//
	// The fix uses display-message #{cursor_y} to anchor the scan to the cursor
	// row. This test exercises that production path by returning cursor_y=2 from
	// the mock runner so promptStillInInput scans rows [2, 2+sendPromptCheckLines]
	// and finds the stuck needle at row 2.
	t.Parallel()

	var enterCount int
	captureCall := 0
	prompt := "hello world"
	// Simulate the failing live pane shape: banner, separator, input (stuck),
	// separator, status, then 35 blank rows — 40 rows total.
	// "❯ hello world" is at row 2 (0-indexed); that matches cursor_y below.
	stuckPane := "Claude Code\n────────────────\n❯ hello world\n────────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n" +
		strings.Repeat("\n", 35)

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{pane_width}" {
				return []byte("80\n"), nil
			}
			// cursor_y: cursor is on the input line (row 2: "❯ hello world").
			return []byte("2\n"), nil
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			captureCall++
			if captureCall == 1 {
				return []byte(stuckPane), nil
			}
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if enterCount != 2 {
		t.Fatalf("Enter sends = %d, want 2 (initial + 1 retry for tall-pane stuck input)", enterCount)
	}
}

func TestSendPromptDoesNotFalselyDetectNeedleAboveCursor(t *testing.T) {
	// Guard: when submitted text echoed by the terminal (e.g. cat) leaves the
	// needle visible above the cursor, the cursor-anchored scan must not report
	// it as stuck input.
	//
	// Pane layout after cat echoes the submitted prompt:
	//   row 0: "hello world"   ← needle (echoed output, already submitted)
	//   row 1: ""              ← blank
	//   row 2: ""              ← blank
	//   row 3: ""              ← cursor (cat waiting for next line)
	//   rows 4+: ""            ← blank
	//
	// display-message returns cursor_y=3, so the scan covers rows [3, 7] —
	// all blank — and promptStillInInput returns false. SendPrompt must
	// succeed after exactly one Enter with no retries.
	t.Parallel()

	var enterCount int
	prompt := "hello world"
	// Needle at row 0; cursor at row 3 (blank line).
	echoPane := "hello world\n\n\n\n" + strings.Repeat("\n", 36)

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{pane_width}" {
				return []byte("80\n"), nil
			}
			// cursor_y: cursor on the blank line below the echoed text.
			return []byte("3\n"), nil
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			// Always return pane with needle above cursor.
			return []byte(echoPane), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if enterCount != 1 {
		t.Fatalf("Enter sends = %d, want 1 (needle above cursor must not trigger retry)", enterCount)
	}
}

func TestSendPromptEmptyPromptSendsOneEnterNoVerification(t *testing.T) {
	t.Parallel()

	var enterCount, captureCount int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			captureCount++
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", ""); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if enterCount != 1 {
		t.Fatalf("Enter sends = %d, want 1", enterCount)
	}
	if captureCount != 0 {
		t.Fatalf("capture-pane calls = %d, want 0 (empty prompt skips verification)", captureCount)
	}
}

func TestSendPromptRejectsEmptyWindow(t *testing.T) {
	t.Parallel()
	client := New()
	if err := client.SendPrompt(context.Background(), "sess", "  ", "hi"); err == nil {
		t.Fatalf("SendPrompt(blank window) err = nil, want error")
	}
}

func TestSendPromptWaitForPasteRenderedRetriesUntilNeedleVisible(t *testing.T) {
	// Gate should poll until needle appears; Enter must not be sent before needle
	// is visible (capture call count when Enter fires must be >= 2).
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)
	needle := pasteNeedle(prompt)

	var captureCount, enterAfterCapture int
	var enterSent bool

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" && !enterSent {
				enterSent = true
				enterAfterCapture = captureCount
			}
		case "capture-pane":
			captureCount++
			if !enterSent {
				// Gate calls: needle absent on first call, present on second.
				if captureCount >= 2 {
					return []byte(needle + "\n"), nil
				}
				return nil, nil
			}
			// Post-Enter verification: needle gone.
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if captureCount < 2 {
		t.Fatalf("capture-pane calls = %d, want >= 2 (gate must retry)", captureCount)
	}
	if enterAfterCapture < 2 {
		t.Fatalf("Enter sent after %d capture calls, want >= 2 (Enter must wait for needle)", enterAfterCapture)
	}
}

func TestSendPromptWaitForPasteRenderedTimeoutReturnsError(t *testing.T) {
	// When needle never appears, SendPrompt must return a non-nil error instead
	// of falsely succeeding with an unsubmitted prompt.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "display-message" && lastArg(args) == "#{bracket_paste_flag}" {
			return []byte("1\n"), nil
		}
		// capture-pane always returns empty — needle never visible.
		return nil, nil
	}
	client := New(WithRunner(runner))

	err := client.SendPrompt(context.Background(), "sess", "win", prompt)
	if err == nil {
		t.Fatal("SendPrompt() error = nil, want timeout error when paste never renders")
	}
}

func TestSendPromptWaitForPasteRenderedFoldedPlaceholder(t *testing.T) {
	// Claude Code v2.1+ folds multi-line pastes into "[Pasted text #N +M lines]"
	// placeholders. The raw-text needle will never appear, but the folded marker
	// alone must be sufficient for waitForPasteRendered to return nil.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)

	var enterSent bool
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				// Gate: return folded placeholder with no raw needle.
				return []byte("❯ [Pasted text #1 +5 lines]\n"), nil
			}
			// Post-Enter verification: pane cleared.
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v, want nil (folded placeholder must satisfy gate)", err)
	}
}

func TestSendPromptWaitForPasteRenderedCodexFoldedPlaceholder(t *testing.T) {
	// The codex CLI composer folds long pastes into "[Pasted Content N chars]"
	// placeholders — a different marker string than Claude Code's. The
	// raw-text needle will never appear, but the codex folded marker alone
	// must be sufficient for waitForPasteRendered to return nil.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)

	var enterSent bool
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				// Gate: return folded placeholder with no raw needle.
				return []byte("› [Pasted Content 2309 chars]\n"), nil
			}
			// Post-Enter verification: pane cleared.
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v, want nil (codex folded placeholder must satisfy gate)", err)
	}
}

func TestSendPromptRefusesPasteWhenBracketedPasteNotEnabled(t *testing.T) {
	// Regression for the silent-split bug: paste-buffer without -p replaces
	// LF with CR and emits no bracket markers, so a pane that has not
	// requested bracketed-paste mode must never be pasted into — the send
	// must fail loudly instead of guessing. Covers every "not 1" reading:
	// "0", empty/unparseable output, and a failing display-message call.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)

	cases := []struct {
		name   string
		output []byte
		err    error
	}{
		{name: "reports 0", output: []byte("0\n")},
		{name: "empty output", output: []byte("")},
		{name: "unparseable output", output: []byte("garbage\n")},
		{name: "display-message fails", err: errors.New("no such pane")},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls [][]string
			runner := func(ctx context.Context, args ...string) ([]byte, error) {
				calls = append(calls, append([]string(nil), args...))
				if args[0] == "display-message" && lastArg(args) == "#{bracket_paste_flag}" {
					return tc.output, tc.err
				}
				return nil, nil
			}
			client := New(WithRunner(runner))

			err := client.SendPrompt(context.Background(), "sess", "win", prompt)
			if err == nil {
				t.Fatal("SendPrompt() error = nil, want non-nil when pane has not enabled bracketed paste")
			}
			if !strings.Contains(err.Error(), "=sess:win") {
				t.Fatalf("SendPrompt() error = %v, want it to identify the pane", err)
			}

			for _, c := range calls {
				if len(c) > 0 && c[0] == "paste-buffer" {
					t.Fatalf("paste-buffer was called despite bracketed paste not being enabled: %v", calls)
				}
				if len(c) >= 2 && c[0] == "send-keys" && lastArg(c) == "Enter" {
					t.Fatalf("Enter was sent despite bracketed paste not being enabled: %v", calls)
				}
			}
		})
	}
}

func TestCheckBracketedPasteQueriesBracketPasteFlag(t *testing.T) {
	// Regression for the wrong-format-variable bug: "#{pane_bracket_paste}" is
	// not a real tmux format variable and always resolves empty, so the check
	// must query "#{bracket_paste_flag}" specifically, or a future rename
	// could silently reintroduce the always-fails bug undetected.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)
	needle := pasteNeedle(prompt)

	var queried bool
	var enterSent bool
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				queried = true
			}
			return []byte("1\n"), nil
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				return []byte(needle + "\n"), nil
			}
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if !queried {
		t.Fatal("checkBracketedPaste never queried \"#{bracket_paste_flag}\"")
	}
}

func TestSendPromptFoldedPasteMarkerStillInInputAfterEnterIsNotSuccess(t *testing.T) {
	// Regression: a folded-paste placeholder still sitting in the active
	// composer after Enter means the runtime received the paste but never
	// submitted it. The old code only checked whether the last-line needle
	// had disappeared, which is also true in this state (the needle is
	// folded away, not literally present) — so it would falsely report
	// success. The fold marker must keep the retry loop going and the call
	// must ultimately fail once retries are exhausted.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)
	var enterCount int

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			// Always shows the folded placeholder, before and after every Enter.
			return []byte("❯ [Pasted text #1 +5 lines]\n"), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	err := client.SendPrompt(context.Background(), "sess", "win", prompt)
	if err == nil {
		t.Fatal("SendPrompt() error = nil, want non-nil when folded-paste marker never clears from the input")
	}
	if enterCount != sendPromptMaxRetries+1 {
		t.Fatalf("Enter sends = %d, want %d (initial + all retries exhausted)", enterCount, sendPromptMaxRetries+1)
	}
}

func TestSendPromptVerifiedFoldedPasteMarkerStillInInputAfterEnterIsNotSuccess(t *testing.T) {
	// Same regression as TestSendPromptFoldedPasteMarkerStillInInputAfterEnterIsNotSuccess,
	// but for the SendPromptVerified path: even when verify() reports the
	// runtime recorded a turn, a folded-paste marker still present in the
	// active composer means the long prompt itself was never actually
	// submitted, so the send must not be reported as successful.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)
	var enterCount int

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			// Always shows the folded placeholder.
			return []byte("❯ [Pasted text #1 +5 lines]\n"), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	verifier := func(_ context.Context) (bool, error) { return true, nil }

	err := client.SendPromptVerified(context.Background(), "sess", "win", prompt, verifier)
	if err == nil {
		t.Fatal("SendPromptVerified() error = nil, want non-nil when folded-paste marker never clears despite verify() reporting true")
	}
	if enterCount != sendPromptMaxRetries+1 {
		t.Fatalf("Enter sends = %d, want %d (initial + all retries exhausted)", enterCount, sendPromptMaxRetries+1)
	}
	// The failure must be attributed to the folded paste, not the generic
	// "did not record a user turn" message — verify() did report true here,
	// so that message would be actively misleading (AC3).
	if !strings.Contains(err.Error(), "folded paste still in input") {
		t.Fatalf("SendPromptVerified() error = %q, want it to describe the folded paste still sitting in the input", err.Error())
	}
	if strings.Contains(err.Error(), "did not record a user turn") {
		t.Fatalf("SendPromptVerified() error = %q, should not claim no user turn was recorded when verify() reported true", err.Error())
	}
}

func TestSendPromptVerifiedNilVerifierFoldedPasteMarkerStillInInputAfterEnterIsNotSuccess(t *testing.T) {
	// AC4: neither delivery path may return nil while a folded-paste marker
	// remains in the active composer — including when the caller passes a
	// nil verify function. Before this regression, SendPromptVerified
	// returned nil immediately after the nil check without ever inspecting
	// the pane for a folded marker.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)
	var enterCount int

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			// Always shows the folded placeholder, before and after every Enter.
			return []byte("❯ [Pasted text #1 +5 lines]\n"), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	err := client.SendPromptVerified(context.Background(), "sess", "win", prompt, nil)
	if err == nil {
		t.Fatal("SendPromptVerified() with nil verifier error = nil, want non-nil when folded-paste marker never clears from the input")
	}
	if enterCount != sendPromptMaxRetries+1 {
		t.Fatalf("Enter sends = %d, want %d (initial + all retries exhausted)", enterCount, sendPromptMaxRetries+1)
	}
	if !strings.Contains(err.Error(), "folded paste still in input") {
		t.Fatalf("SendPromptVerified() error = %q, want it to describe the folded paste still sitting in the input", err.Error())
	}
}

func TestSendPromptVerifiedFalseVerifierFoldedPasteMarkerStillInInputReportsFoldedPasteReason(t *testing.T) {
	// AC3/AC4: when verify() reports false on every attempt AND a folded-paste
	// marker never clears from the composer, the exhausted-retry error must
	// still describe the folded paste, not fall back to the generic "did not
	// record a user turn" message. Before this regression, attempt() returned
	// as soon as verify() reported false, without ever checking for the
	// folded marker, so foldedSeen stayed false and the wrong message won.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+1)
	var enterCount int

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			// Always shows the folded placeholder.
			return []byte("❯ [Pasted text #1 +5 lines]\n"), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	verifier := func(_ context.Context) (bool, error) { return false, nil }

	err := client.SendPromptVerified(context.Background(), "sess", "win", prompt, verifier)
	if err == nil {
		t.Fatal("SendPromptVerified() error = nil, want non-nil when verify() always reports false and a folded-paste marker never clears")
	}
	if enterCount != sendPromptMaxRetries+1 {
		t.Fatalf("Enter sends = %d, want %d (initial + all retries exhausted)", enterCount, sendPromptMaxRetries+1)
	}
	if !strings.Contains(err.Error(), "folded paste still in input") {
		t.Fatalf("SendPromptVerified() error = %q, want it to describe the folded paste still sitting in the input", err.Error())
	}
}

func TestSendPromptVerifiedEmptyPromptSkipsVerificationEvenWithFoldedMarker(t *testing.T) {
	// AC5: the empty-prompt ("press Enter only") path must skip verification
	// and return nil, exactly like SendPrompt. Before this regression,
	// SendPromptVerified ran attempt() unconditionally after the initial
	// Enter, so a folded-paste marker left over in the pane from unrelated
	// prior content would drive retries and an eventual error even though
	// there was no prompt content to verify.
	t.Parallel()

	var enterCount, captureCount int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			captureCount++
			// Folded placeholder present even though the prompt is empty.
			return []byte("❯ [Pasted text #1 +5 lines]\n"), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	verifier := func(_ context.Context) (bool, error) {
		t.Fatal("verify() called, want it skipped for an empty prompt")
		return false, nil
	}

	if err := client.SendPromptVerified(context.Background(), "sess", "win", "", verifier); err != nil {
		t.Fatalf("SendPromptVerified() error = %v, want nil for empty prompt", err)
	}
	if enterCount != 1 {
		t.Fatalf("Enter sends = %d, want 1", enterCount)
	}
	if captureCount != 0 {
		t.Fatalf("capture-pane calls = %d, want 0 (empty prompt skips verification)", captureCount)
	}
}

func TestPasteNeedle(t *testing.T) {
	t.Parallel()

	// Below threshold: returned unchanged.
	short := strings.Repeat("x", conversation.PasteNeedleMaxLen-1)
	if got := pasteNeedle(short + "\n"); got != short {
		t.Fatalf("pasteNeedle(short) = %q, want %q", got, short)
	}

	// At threshold: returned unchanged.
	exact := strings.Repeat("x", conversation.PasteNeedleMaxLen)
	if got := pasteNeedle(exact); got != exact {
		t.Fatalf("pasteNeedle(exact) = %q, want %q", got, exact)
	}

	// Above threshold: last conversation.PasteNeedleMaxLen bytes returned.
	long := strings.Repeat("a", 100) + strings.Repeat("b", conversation.PasteNeedleMaxLen)
	want := strings.Repeat("b", conversation.PasteNeedleMaxLen)
	if got := pasteNeedle(long); got != want {
		t.Fatalf("pasteNeedle(long) = %q, want %q", got, want)
	}
}

// TestPasteNeedleNRightTrimsAndHonoursCap checks that the pane-scrape needle
// is right-trimmed of trailing whitespace — the same normalization the JSONL
// verifier gets, since both delegate to conversation.PasteNeedleN — and that
// the caller-supplied maxLen cap (the pane-width-derived value computed in
// SendPrompt) is still applied to the trimmed line.
func TestPasteNeedleNRightTrimsAndHonoursCap(t *testing.T) {
	t.Parallel()

	// Trailing whitespace stripped from the last non-empty line.
	if got := pasteNeedleN("hello \t\n", maxPasteNeedleLen); got != "hello" {
		t.Fatalf("pasteNeedleN() = %q, want %q (trailing whitespace must be right-trimmed)", got, "hello")
	}

	// Cap applied after trimming: the trailing maxLen bytes of the
	// right-trimmed line, not of the raw line.
	last := strings.Repeat("a", 100) + "   "
	const maxLen = 75
	wantTrimmed := strings.Repeat("a", maxLen)
	if got := pasteNeedleN(last, maxLen); got != wantTrimmed {
		t.Fatalf("pasteNeedleN() = %q, want %q (trailing %d bytes of the trimmed line)", got, wantTrimmed, maxLen)
	}

	// Delegates to conversation.PasteNeedleN.
	prompt := "tail  \t\n"
	if got, want := pasteNeedleN(prompt, conversation.PasteNeedleMaxLen), conversation.PasteNeedleN(prompt, conversation.PasteNeedleMaxLen); got != want {
		t.Fatalf("pasteNeedleN(%q) = %q, want conversation.PasteNeedleN result %q", prompt, got, want)
	}
}

func TestSendPromptLongLastLineWrapsButStillSucceeds(t *testing.T) {
	// Regression: when the last line of a long prompt exceeds the terminal
	// width, tmux wraps it across two rows. The old code passed the full last
	// line as a needle; strings.Contains on individual rows never matched it
	// and waitForPasteRendered timed out. pasteNeedleN caps at effectiveMax
	// (maxPasteNeedleLen - pasteNeedleMargin = 75 when pane_width is unavailable)
	// so the suffix always fits on one row.
	t.Parallel()

	// Build a prompt whose last line is 163 chars — longer than conversation.PasteNeedleMaxLen.
	suffix := strings.Repeat("z", 163)
	prompt := strings.Repeat("a", inlinePromptThreshold+1) + "\n" + suffix

	// When display-message is not mocked, paneWidth falls back to maxPasteNeedleLen
	// and effectiveMax = maxPasteNeedleLen - pasteNeedleMargin.
	const effectiveMax = maxPasteNeedleLen - pasteNeedleMargin
	needle := pasteNeedleN(prompt, effectiveMax) // last effectiveMax bytes of suffix

	// Simulate a pane where the last line is ONLY the suffix of the last line
	// (as it would appear after wrapping on a narrower terminal).
	wrappedPane := suffix[len(suffix)-effectiveMax:] + "\n"

	var enterSent bool
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
			// pane_width / cursor_y intentionally not mocked here; see comment above.
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				// Gate: return pane with needle visible (suffix row).
				return []byte(wrappedPane), nil
			}
			// Post-Enter: needle gone.
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() with long last line error = %v (needle=%q)", err, needle)
	}
	if !enterSent {
		t.Fatalf("Enter was never sent")
	}
}

func TestSendPromptPasteSettleDelayOnLongPrompt(t *testing.T) {
	// Long prompts go through paste-buffer; a settle delay must elapse between
	// the last paste-buffer call and the first send-keys Enter so that Claude's
	// terminal parser can exit bracketed-paste mode before \r arrives.
	t.Parallel()

	prompt := strings.Repeat("a", inlinePromptThreshold+64)
	needle := pasteNeedle(prompt)

	var pasteTime, enterTime time.Time
	var enterSent bool

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{bracket_paste_flag}" {
				return []byte("1\n"), nil
			}
		case "paste-buffer":
			pasteTime = time.Now()
		case "send-keys":
			if lastArg(args) == "Enter" && !enterSent {
				enterSent = true
				enterTime = time.Now()
			}
		case "capture-pane":
			if !enterSent {
				return []byte(needle + "\n"), nil
			}
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if !enterSent {
		t.Fatal("Enter was never sent")
	}
	elapsed := enterTime.Sub(pasteTime)
	if elapsed < sendPromptPasteSettleDelay {
		t.Fatalf("settle delay = %v, want >= %v (paste-buffer to first Enter)", elapsed, sendPromptPasteSettleDelay)
	}
}

func TestSendPromptNoSettleDelayOnShortPrompt(t *testing.T) {
	// Short prompts use send-keys -l and must NOT incur the paste settle delay;
	// verify that Enter arrives well before sendPromptPasteSettleDelay elapses.
	t.Parallel()

	prompt := "short prompt"

	var firstCallTime, enterTime time.Time
	var firstCallDone, enterDone bool

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		now := time.Now()
		if !firstCallDone {
			firstCallDone = true
			firstCallTime = now
		}
		switch args[0] {
		case "send-keys":
			if lastArg(args) == "Enter" && !enterDone {
				enterDone = true
				enterTime = now
			}
		case "capture-pane":
			return nil, nil // needle immediately gone
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if !enterDone {
		t.Fatal("Enter was never sent")
	}
	elapsed := enterTime.Sub(firstCallTime)
	if elapsed >= sendPromptPasteSettleDelay {
		t.Fatalf("short prompt took %v to reach Enter, want < %v (no paste settle delay)", elapsed, sendPromptPasteSettleDelay)
	}
}

func TestSendPromptVerificationRaceOnCursorRow(t *testing.T) {
	// Test A: display-message #{cursor_y} first returns a row outside the
	// visible pane (simulating a mid-redraw cursor hop), causing
	// promptStillInInput to return false even though the needle is present.
	// The double-check must catch this: the second cursor_y call returns the
	// correct input row, promptStillInInput returns true, and SendPrompt falls
	// through to the retry loop rather than falsely returning nil.
	// After exhausting sendPromptMaxRetries (needle always present), must error.
	t.Parallel()

	prompt := "hello world"
	var enterCount int
	var cursorYCallCount int

	// Pane has 1 content line: the needle at row 0.
	stuckPane := prompt + "\n"

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			if lastArg(args) == "#{pane_width}" {
				// paneWidth: return a normal width so effectiveMax is not clamped low.
				return []byte("80\n"), nil
			}
			// cursor_y: first call simulates a mid-redraw hop (cursor outside pane).
			cursorYCallCount++
			if cursorYCallCount == 1 {
				// Cursor outside pane (>= len(lines)) — causes promptStillInInput
				// to return false (false negative) on the first post-Enter check.
				return []byte("99\n"), nil
			}
			// Subsequent calls: cursor on the input row.
			return []byte("0\n"), nil
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
			}
		case "capture-pane":
			// Needle always present on the input line.
			return []byte(stuckPane), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	err := client.SendPrompt(context.Background(), "sess", "win", prompt)
	if err == nil {
		t.Fatal("SendPrompt() error = nil, want non-nil (verification race must not produce a false positive)")
	}
	if enterCount < 2 {
		t.Fatalf("Enter sends = %d, want >= 2 (initial + at least one retry)", enterCount)
	}
}

func TestSendPromptMidRedrawTransientEmptyCapture(t *testing.T) {
	// Test B: the first post-Enter capture-pane returns an empty pane (needle
	// absent) due to a mid-redraw transient. The double-check's second capture
	// returns the needle — confirming the first was a false negative — so
	// SendPrompt falls into the retry loop. Once the input eventually clears in
	// subsequent captures, SendPrompt must return nil.
	t.Parallel()

	prompt := "hello world"
	var enterCount int
	var postEnterCaptureCount int
	var enterSent bool

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterCount++
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				return nil, nil // not reached for short prompts
			}
			postEnterCaptureCount++
			switch postEnterCaptureCount {
			case 1:
				// Transient blank: needle absent (mid-redraw false negative).
				return nil, nil
			case 2:
				// Double-check reveals needle is actually still present.
				return []byte(prompt + "\n"), nil
			default:
				// Input has cleared — needle gone.
				return nil, nil
			}
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() error = %v", err)
	}
	if enterCount <= 1 {
		t.Fatalf("Enter sends = %d, want > 1 (retry path must fire after false-negative is caught)", enterCount)
	}
}

func TestSendPromptNarrowPaneNeedleFitsRow(t *testing.T) {
	// Regression: when pane_width=80 and the TUI adds ~5 cols of left padding,
	// the needle must be capped at 75 chars so it fits on one wrapped row.
	// The pane row contains only the last 75 chars of the 80-char last line
	// (simulating a wrap at col 75); the old 80-char needle would never match
	// and waitForPasteRendered would time out.
	t.Parallel()

	const paneWidth = 80
	const lastLineLen = 80

	lastLine := strings.Repeat("z", lastLineLen)
	prompt := strings.Repeat("a", inlinePromptThreshold+1) + "\n" + lastLine

	// effectiveMax = paneWidth - pasteNeedleMargin = 75
	effectiveMax := paneWidth - pasteNeedleMargin
	needle := pasteNeedleN(prompt, effectiveMax) // last 75 z's

	// Simulate terminal: last line wraps, pane row contains only 75 chars.
	wrappedRow := lastLine[lastLineLen-effectiveMax:] + "\n"

	var enterSent bool
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			switch lastArg(args) {
			case "#{pane_width}":
				return []byte(fmt.Sprintf("%d\n", paneWidth)), nil
			case "#{bracket_paste_flag}":
				return []byte("1\n"), nil
			}
			// cursor_y: -1 fallback (not needed for this path)
			return nil, fmt.Errorf("simulated cursor_y failure")
		case "load-buffer", "delete-buffer":
			return nil, nil
		case "paste-buffer":
			return nil, nil
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				// waitForPasteRendered: pane shows only the wrapped row.
				return []byte(wrappedRow), nil
			}
			// Post-Enter: needle gone (Claude submitted).
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() narrow-pane error = %v (needle=%q, wrappedRow=%q)", err, needle, wrappedRow)
	}
	if !enterSent {
		t.Fatal("Enter was never sent")
	}
}

func TestSendPromptVeryNarrowPaneEffectiveMaxClampedToFloor(t *testing.T) {
	// pane_width=12: pw-pasteNeedleMargin=7, below the floor of 10, so
	// effectiveMax is clamped to 10. The pane shows only the last 7 chars of
	// the last line — enough for an unclamped 7-char needle but NOT for the
	// floor-clamped 10-char needle. SendPrompt must return an error (paste
	// timeout), proving the floor clamp is active. Without the clamp,
	// effectiveMax=7 would match the pane and produce a false-positive success.
	t.Parallel()

	const paneWidth = 12   // effectiveMax = max(12-5, 10) = max(7, 10) = 10
	const unclampedMax = 7 // pw - pasteNeedleMargin without the floor

	// Non-repeating last line so the 10-char and 7-char needles are distinct
	// and cannot accidentally overlap.
	lastLine := "ABCDEFGHIJKLMNOPQRST" // 20 unique chars
	prompt := strings.Repeat("a", inlinePromptThreshold+1) + "\n" + lastLine

	// Pane shows only the last unclampedMax chars: "NOPQRST" (7 chars).
	// The floor-clamped needle is "KLMNOPQRST" (10 chars), which is NOT in the
	// pane, so waitForPasteRendered must time out.
	paneRow := lastLine[len(lastLine)-unclampedMax:] + "\n"

	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			switch lastArg(args) {
			case "#{pane_width}":
				return []byte(fmt.Sprintf("%d\n", paneWidth)), nil
			case "#{bracket_paste_flag}":
				return []byte("1\n"), nil
			}
			return nil, fmt.Errorf("simulated cursor_y failure")
		case "load-buffer", "delete-buffer":
			return nil, nil
		case "paste-buffer":
			return nil, nil
		case "capture-pane":
			return []byte(paneRow), nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	// Short deadline so the test exits after the first poll miss rather than
	// waiting the full sendPromptPasteRenderTimeout (500 ms).
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	if err := client.SendPrompt(ctx, "sess", "win", prompt); err == nil {
		t.Fatalf("SendPrompt() should have failed: floor-clamped needle %q is not in pane %q",
			lastLine[len(lastLine)-10:], paneRow)
	}
}

func TestSendPromptWidePaneEffectiveMaxClampedToCap(t *testing.T) {
	// pane_width=200: pw-pasteNeedleMargin=195, above the cap (maxPasteNeedleLen=80),
	// so effectiveMax is clamped to 80. The last line is maxPasteNeedleLen+1=81
	// chars; pasteNeedleN with the cap returns the last 80 chars. The pane shows
	// only those 80 chars, so an uncapped needle of 81 chars would NOT match, but
	// the cap-clamped 80-char needle does. SendPrompt must succeed.
	t.Parallel()

	const paneWidth = 200
	const lastLineLen = maxPasteNeedleLen + 1 // 81: one more than the cap

	lastLine := strings.Repeat("z", lastLineLen)
	prompt := strings.Repeat("a", inlinePromptThreshold+1) + "\n" + lastLine

	// Pane shows exactly the last maxPasteNeedleLen chars (the cap-clamped needle).
	// An uncapped needle of 81 z's would NOT be contained in these 80 z's.
	paneContent := lastLine[lastLineLen-maxPasteNeedleLen:] + "\n"

	var enterSent bool
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "display-message":
			switch lastArg(args) {
			case "#{pane_width}":
				return []byte(fmt.Sprintf("%d\n", paneWidth)), nil
			case "#{bracket_paste_flag}":
				return []byte("1\n"), nil
			}
			return nil, fmt.Errorf("simulated cursor_y failure")
		case "load-buffer", "delete-buffer":
			return nil, nil
		case "paste-buffer":
			return nil, nil
		case "send-keys":
			if lastArg(args) == "Enter" {
				enterSent = true
			}
		case "capture-pane":
			if !enterSent {
				return []byte(paneContent), nil
			}
			return nil, nil
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPrompt(context.Background(), "sess", "win", prompt); err != nil {
		t.Fatalf("SendPrompt() wide-pane error = %v (needle=%q)", err, pasteNeedleN(prompt, maxPasteNeedleLen))
	}
	if !enterSent {
		t.Fatal("Enter was never sent")
	}
}

func waitForCapture(t *testing.T, c *Client, session, window string, lines int, ok func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		out, err := c.CapturePane(context.Background(), session, window, lines)
		if err != nil {
			t.Fatalf("CapturePane() error = %v", err)
		}
		last = out
		if ok(out) {
			return out
		}
		time.Sleep(50 * time.Millisecond)
	}
	return last
}

func waitForCurrentCommand(t *testing.T, c *Client, session, window string, ok func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		out, err := c.CurrentCommand(context.Background(), session, window)
		if err != nil {
			t.Fatalf("CurrentCommand() error = %v", err)
		}
		last = out
		if ok(out) {
			return out
		}
		time.Sleep(50 * time.Millisecond)
	}
	return last
}

func TestSendCodexPromptVerifiedRetriesOnlyVisibleDraft(t *testing.T) {
	const prompt = "Revise the plan.\nUse the revised title."
	const busyComposer = "• Working (6s • esc to interrupt)\n\n› Ask Codex to do anything\n\n  Plan mode"
	tests := []struct {
		name       string
		pane       string
		cursorRow  string
		cursorCol  string
		wasBusy    bool
		wantEnters int
		wantOK     bool
	}{
		{"wrapped draft", "› Revise the plan.\n\n  Use the revised\n  title.\n\n  Plan mode", "3", "", false, 2, true},
		{"folded draft", "› [Pasted Content 40 chars]\n\n  Plan mode", "0", "", false, 2, true},
		{"idle composer", "› Revise the plan.\n  Use the revised title.\n\n› Suggest a change\n\n  Plan mode", "3", "2", false, 1, false},
		{"composer absent", "› Revise the plan.\n  Use the revised title.\n\n• Working (6s • esc to interrupt)\n", "3", "2", true, 1, false},
		{"active before and after Enter", busyComposer, "2", "2", true, 1, true},
		{"active only after Enter", busyComposer, "2", "2", false, 1, false},
		{"busy composer with other text", "• Working (6s • esc to interrupt)\n\n› Something else\n\n  Plan mode", "2", "16", true, 1, false},
		{"busy composer with matching draft", "• Working (6s • esc to interrupt)\n\n› [Pasted Content 40 chars]\n\n  Plan mode", "2", "2", true, 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pastes, enters int
			runner := func(_ context.Context, args ...string) ([]byte, error) {
				switch args[0] {
				case "display-message":
					if lastArg(args) == "#{cursor_y}" {
						if enters == 0 {
							if pastes == 0 && tt.wasBusy {
								return []byte("2"), nil
							}
							return []byte("0"), nil
						}
						return []byte(tt.cursorRow), nil
					}
					if lastArg(args) == "#{cursor_x}" {
						return []byte(tt.cursorCol), nil
					}
					return []byte("1"), nil
				case "paste-buffer":
					pastes++
				case "capture-pane":
					if pastes == 0 {
						if tt.wasBusy {
							return []byte(busyComposer), nil
						}
						return []byte("› Ask Codex to do anything"), nil
					}
					if enters == 0 {
						return []byte("› [Pasted Content 40 chars]"), nil
					}
					return []byte(tt.pane), nil
				case "send-keys":
					if lastArg(args) == "Enter" {
						enters++
					}
				}
				return nil, nil
			}
			client := New(WithRunner(runner))
			err := client.SendCodexPromptVerified(context.Background(), "sess", "win", prompt, func(context.Context) (bool, error) {
				return enters == 2, nil
			})
			if pastes != 1 || enters != tt.wantEnters {
				t.Fatalf("pastes = %d, Enter sends = %d, want 1 paste and %d Enter sends", pastes, enters, tt.wantEnters)
			}
			if (err == nil) != tt.wantOK {
				t.Fatalf("SendCodexPromptVerified() error = %v after %d Enter sends", err, enters)
			}
		})
	}
}

func TestSendPromptVerifiedRetryOnFalseThenTrue(t *testing.T) {
	// verifier returns false on first call, true on second → exactly one Enter
	// retry, function returns nil.
	t.Parallel()

	var enterCount int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && lastArg(args) == "Enter" {
			enterCount++
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	verifyCall := 0
	verifier := func(_ context.Context) (bool, error) {
		verifyCall++
		return verifyCall >= 2, nil // false on first, true on second
	}

	if err := client.SendPromptVerified(context.Background(), "sess", "win", "hello", verifier); err != nil {
		t.Fatalf("SendPromptVerified() error = %v", err)
	}
	// Initial Enter + 1 retry = 2 Enter sends.
	if enterCount != 2 {
		t.Fatalf("Enter sends = %d, want 2 (initial + 1 retry)", enterCount)
	}
	if verifyCall != 2 {
		t.Fatalf("verify calls = %d, want 2", verifyCall)
	}
}

func TestSendPromptVerifiedFailsAfterAllRetries(t *testing.T) {
	// verifier always returns false → returns error after sendPromptMaxRetries+1
	// Enter sends.
	t.Parallel()

	var enterCount int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && lastArg(args) == "Enter" {
			enterCount++
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	verifier := func(_ context.Context) (bool, error) { return false, nil }

	err := client.SendPromptVerified(context.Background(), "sess", "win", "hello", verifier)
	if err == nil {
		t.Fatalf("SendPromptVerified() error = nil, want non-nil after all retries exhausted")
	}
	// sendPromptMaxRetries=3 retries + 1 initial = 4 total Enter sends.
	wantEnters := sendPromptMaxRetries + 1
	if enterCount != wantEnters {
		t.Fatalf("Enter sends = %d, want %d", enterCount, wantEnters)
	}
}

func TestSendPromptVerifiedVerifierErrorPropagates(t *testing.T) {
	// When the verifier returns a non-nil error, SendPromptVerified must
	// propagate it (wrapped) immediately without retrying.
	t.Parallel()

	var enterCount int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && lastArg(args) == "Enter" {
			enterCount++
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	verifyErr := errors.New("jsonl: permission denied")
	verifier := func(_ context.Context) (bool, error) {
		return false, verifyErr
	}

	err := client.SendPromptVerified(context.Background(), "sess", "win", "hello", verifier)
	if err == nil {
		t.Fatalf("SendPromptVerified() error = nil, want non-nil when verifier returns error")
	}
	if !errors.Is(err, verifyErr) {
		t.Fatalf("SendPromptVerified() error = %v, want to wrap %v", err, verifyErr)
	}
	// Error on first verify call must not trigger retry — only 1 Enter sent.
	if enterCount != 1 {
		t.Fatalf("Enter sends = %d, want 1 (verifier error must not trigger retry)", enterCount)
	}
}

func TestSendPromptVerifiedNilVerifierSendsOnce(t *testing.T) {
	// A nil verifier bypasses all verification: exactly one Enter is sent and nil
	// is returned. This documents the opt-out path for callers that want the
	// Enter delivery of SendPromptVerified without JSONL verification.
	t.Parallel()

	var enterCount int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && lastArg(args) == "Enter" {
			enterCount++
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	if err := client.SendPromptVerified(context.Background(), "sess", "win", "hello", nil); err != nil {
		t.Fatalf("SendPromptVerified() with nil verifier: %v", err)
	}
	if enterCount != 1 {
		t.Fatalf("Enter sends = %d, want 1 for nil verifier", enterCount)
	}
}

func TestSendPromptVerifiedRespectsContextCancelDuringRetry(t *testing.T) {
	// When ctx is cancelled during the retry backoff sleep, SendPromptVerified
	// must return ctx.Err() promptly rather than completing the sleep.
	t.Parallel()

	var enterCount int
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "send-keys" && lastArg(args) == "Enter" {
			enterCount++
		}
		return nil, nil
	}
	client := New(WithRunner(runner))

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel after a short delay — the verifier always returns false so the
	// retry loop starts, hits the backoff select, and ctx is cancelled before
	// sendPromptRetryBackoff (150 ms) expires.
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := client.SendPromptVerified(ctx, "sess", "win", "hello", func(_ context.Context) (bool, error) {
		return false, nil
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("SendPromptVerified() error = nil, want non-nil on context cancel")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SendPromptVerified() error = %v, want context.Canceled", err)
	}
	// Must return well before the full backoff would expire (3 retries × 150 ms = 450 ms).
	if elapsed >= sendPromptRetryBackoff {
		t.Fatalf("SendPromptVerified took %v to return on ctx cancel, want < %v", elapsed, sendPromptRetryBackoff)
	}
	// Only the initial Enter was sent before the first retry backoff fired the cancel.
	if enterCount != 1 {
		t.Fatalf("Enter sends = %d, want 1 (cancel before first retry Enter)", enterCount)
	}
}

// ErrPromptNotSubmitted marks only failures before Enter was pressed; a
// failure after it (e.g. verification) may follow a delivered turn.
func TestSendPromptNotSubmittedMarksPreEnterFailures(t *testing.T) {
	t.Parallel()

	keysErr := errors.New("no such pane")
	for _, tc := range []struct {
		name      string
		failOn    string // "text" or "enter"
		verify    func(context.Context) (bool, error)
		verified  bool
		submitted bool
	}{
		{name: "plain text send fails", failOn: "text"},
		{name: "plain enter fails", failOn: "enter"},
		{name: "verified text send fails", failOn: "text", verified: true},
		{name: "verified enter fails", failOn: "enter", verified: true},
		{
			name:      "verified verifier fails after enter",
			verified:  true,
			verify:    func(context.Context) (bool, error) { return false, errors.New("jsonl: read failed") },
			submitted: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := func(_ context.Context, args ...string) ([]byte, error) {
				if args[0] != "send-keys" {
					return nil, nil
				}
				if enter := lastArg(args) == "Enter"; (enter && tc.failOn == "enter") || (!enter && tc.failOn == "text") {
					return nil, keysErr
				}
				return nil, nil
			}
			client := New(WithRunner(runner))
			var err error
			if tc.verified {
				err = client.SendPromptVerified(context.Background(), "sess", "win", "go on", tc.verify)
			} else {
				err = client.SendPrompt(context.Background(), "sess", "win", "go on")
			}
			if err == nil {
				t.Fatal("error = nil, want a failure")
			}
			if got := errors.Is(err, ErrPromptNotSubmitted); got == tc.submitted {
				t.Fatalf("errors.Is(%v, ErrPromptNotSubmitted) = %v, want %v", err, got, !tc.submitted)
			}
		})
	}
}
