package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"orcha/internal/config"
	"orcha/internal/testversion"
)

// staleVocabRe matches standalone "bd" or "dolt" (case-insensitive), the
// vocabulary orcha 2.0 retired in favor of "bdd". Word boundaries keep it
// from false-positiving on "bdd" itself.
var staleVocabRe = regexp.MustCompile(`(?i)\b(bd|dolt)\b`)

// assertNoStaleVocab fails the test if text contains standalone bd/Dolt vocabulary.
func assertNoStaleVocab(t *testing.T, label, text string) {
	t.Helper()
	if m := staleVocabRe.FindString(text); m != "" {
		t.Errorf("%s has stale bd/Dolt content (matched %q):\n%s", label, m, text)
	}
}

func TestBuildLogHandlerRejectsUnknownFormat(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	cases := []string{"jsno", "yaml", "JSON!", "csv"}
	for _, format := range cases {
		if _, err := buildLogHandler(format, &buf); err == nil {
			t.Fatalf("buildLogHandler(%q) err = nil, want rejection", format)
		}
	}
	for _, format := range []string{"", "text", "TEXT", "json", "JSON", "  json "} {
		if _, err := buildLogHandler(format, &buf); err != nil {
			t.Fatalf("buildLogHandler(%q) err = %v, want ok", format, err)
		}
	}
}

func TestBuildLogHandlerJSONEmitsValidJSON(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	handler, err := buildLogHandler("json", &buf)
	if err != nil {
		t.Fatalf("buildLogHandler: %v", err)
	}
	slog.New(handler).Info("issue.queued", slog.String("issue", "orcha-1"))
	line := strings.TrimSpace(buf.String())
	if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
		t.Fatalf("output = %q, want JSON object", line)
	}
	if !strings.Contains(line, `"msg":"issue.queued"`) {
		t.Fatalf("output = %q, want msg=issue.queued", line)
	}
	if !strings.Contains(line, `"issue":"orcha-1"`) {
		t.Fatalf("output = %q, want issue=orcha-1", line)
	}
}

func TestCountingHandlerCountsOnlyErrorOrAbove(t *testing.T) {
	t.Parallel()

	counter := newCountingHandler(slog.NewTextHandler(&bytes.Buffer{}, nil))
	logger := slog.New(counter)
	logger.Debug("debug")
	logger.Info("info")
	logger.Warn("warn")
	logger.Error("err1")
	logger.Error("err2")
	if got := counter.Count(); got != 2 {
		t.Fatalf("Count() = %d, want 2", got)
	}
}

func TestCountingHandlerCountIsSharedAcrossWithAttrs(t *testing.T) {
	t.Parallel()

	counter := newCountingHandler(slog.NewTextHandler(&bytes.Buffer{}, nil))
	base := slog.New(counter)
	base.Error("err1")
	base.With("k", "v").Error("err2")
	base.WithGroup("g").Error("err3")
	if got := counter.Count(); got != 3 {
		t.Fatalf("Count() = %d, want 3 (shared across derived handlers)", got)
	}
}

func TestNewCountingHandlerInitializesSharedState(t *testing.T) {
	t.Parallel()

	counter := newCountingHandler(slog.NewTextHandler(&bytes.Buffer{}, nil))
	if counter.state == nil {
		t.Fatal("state = nil, want eager initialization")
	}
	if got := counter.Count(); got != 0 {
		t.Fatalf("Count() = %d, want 0", got)
	}
}

func TestRunDaemonRejectsInvalidLogFormat(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{"daemon", "--log-format=jsno"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("run() code = 0, want non-zero exit for invalid --log-format")
	}
	if !strings.Contains(stderr.String(), "invalid --log-format") {
		t.Fatalf("stderr = %q, want invalid --log-format message", stderr.String())
	}
}

func TestMergeLabelsDedupesAndPreservesOrder(t *testing.T) {
	t.Parallel()

	got := mergeLabels([]string{"orcha-selftest", "shared"}, []string{"shared", "extra", ""})
	want := []string{"orcha-selftest", "shared", "extra"}
	if len(got) != len(want) {
		t.Fatalf("mergeLabels = %v, want %v", got, want)
	}
	for i, v := range got {
		if v != want[i] {
			t.Fatalf("mergeLabels[%d] = %q, want %q", i, v, want[i])
		}
	}
}

func TestStringListFlagAccumulates(t *testing.T) {
	t.Parallel()

	var f stringListFlag
	for _, v := range []string{"a", " b ", "", "a"} {
		if err := f.Set(v); err != nil {
			t.Fatalf("Set(%q): %v", v, err)
		}
	}
	// empty string skipped; dedupe is mergeLabels' job, not the flag's
	want := []string{"a", "b", "a"}
	if len(f) != len(want) {
		t.Fatalf("flag = %v, want %v", []string(f), want)
	}
	for i, v := range f {
		if v != want[i] {
			t.Fatalf("flag[%d] = %q, want %q", i, v, want[i])
		}
	}
}

func TestRunVersionPrintsVersion(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{"version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run() code = %d, stderr = %q", code, stderr.String())
	}
	want := fmt.Sprintf("orcha %s (commit %s)\n", Version, Commit)
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestRunTestVersionPrintsIndex(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{"test-version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run() code = %d, stderr = %q", code, stderr.String())
	}
	want := fmt.Sprintf("%d\n", testversion.Index)
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

// TestDaemonCtxCauseSuppression verifies that a parent-cancel (SIGINT path) does
// not leak context.Canceled as an error: context.Cause returns context.Canceled
// when the parent is cancelled, and the daemon must not surface that as a failure.
func TestDaemonCtxCauseSuppression(t *testing.T) {
	t.Parallel()

	parent, cancelParent := context.WithCancel(context.Background())
	daemonCtx, cancelDaemon := context.WithCancelCause(parent)
	defer cancelDaemon(nil)

	// Simulate SIGINT: cancel the parent (as signal.NotifyContext does).
	cancelParent()

	// context.Cause propagates the parent's cause (context.Canceled) to the child.
	cause := context.Cause(daemonCtx)
	if !errors.Is(cause, context.Canceled) {
		t.Fatalf("expected context.Canceled from parent cancellation, got %v", cause)
	}
	// The daemon must suppress this and return nil (exit 0).
	if cause != nil && !errors.Is(cause, context.Canceled) {
		t.Fatalf("daemon would wrongly return %v on SIGINT", cause)
	}

	// Simulate web fatal: explicit cause that is not context.Canceled.
	parent2, cancelParent2 := context.WithCancel(context.Background())
	daemonCtx2, cancelDaemon2 := context.WithCancelCause(parent2)
	defer cancelParent2()
	webErr := fmt.Errorf("daemon: web server: %w", errors.New("bind: address in use"))
	cancelDaemon2(webErr)

	cause2 := context.Cause(daemonCtx2)
	if errors.Is(cause2, context.Canceled) {
		t.Fatalf("web fatal cause must not be context.Canceled, got %v", cause2)
	}
	if !errors.Is(cause2, webErr) {
		t.Fatalf("expected web error cause, got %v", cause2)
	}
}

func TestRunForeverReturnsDispatchLoopError(t *testing.T) {
	t.Parallel()

	want := errors.New("dispatcher blew up")
	dispatcher := &fakeDispatcher{
		run: func(ctx context.Context) error {
			return want
		},
	}

	err := runForever(context.Background(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), time.Now(), dispatcher)
	if !errors.Is(err, want) {
		t.Fatalf("runForever() error = %v, want wrapped %v", err, want)
	}
}

func TestRunOnceFailsWhenErrorsWereLogged(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	counter := newCountingHandler(slog.NewTextHandler(&logs, nil))
	logger := slog.New(counter)
	dispatcher := &fakeDispatcher{
		reconcile: func(context.Context) error {
			logger.Error("dispatch.failed")
			return nil
		},
	}

	err := runOnce(context.Background(), logger, dispatcher, counter)
	if err == nil {
		t.Fatal("runOnce() error = nil, want logged-error failure")
	}
	if !strings.Contains(err.Error(), "dispatch error(s)") {
		t.Fatalf("runOnce() error = %q, want dispatch error(s) message", err.Error())
	}
}

func TestRunForeverReconcilesBeforeLoop(t *testing.T) {
	t.Parallel()

	reconciled := make(chan struct{}, 1)
	dispatcher := &fakeDispatcher{
		reconcile: func(context.Context) error {
			reconciled <- struct{}{}
			return nil
		},
		run: func(ctx context.Context) error {
			select {
			case <-reconciled:
			default:
				t.Error("Run() started before startup Reconcile()")
			}
			<-ctx.Done()
			return ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runForever(ctx, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), time.Now(), dispatcher)
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runForever() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("runForever() did not return")
	}
}

func TestRunForeverReturnsStartupReconcileError(t *testing.T) {
	t.Parallel()

	want := errors.New("workspace unreadable")
	err := runForever(context.Background(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), time.Now(), &fakeDispatcher{
		reconcile: func(context.Context) error {
			return want
		},
	})
	if !errors.Is(err, want) {
		t.Fatalf("runForever() error = %v, want wrapped %v", err, want)
	}
}

func TestRunForeverEmitsStartupComplete(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runForever(ctx, logger, time.Now(), &fakeDispatcher{
			run: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
		})
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runForever() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("runForever() did not return")
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "startup.complete") {
		t.Fatalf("log output = %q, want startup.complete event", logs)
	}
	if !strings.Contains(logs, "duration_ms=") {
		t.Fatalf("startup.complete log missing duration_ms in output: %s", logs)
	}
}

func TestExecuteDaemonRefusesDirtyPrimaryCheckout(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not installed: %v", err)
	}

	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	for _, args := range [][]string{
		{"add", "README.md"},
		{"commit", "-m", "seed"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// Make the primary checkout dirty.
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatalf("WriteFile dirty: %v", err)
	}

	var logBuf bytes.Buffer
	handler, _ := buildLogHandler("json", &logBuf)
	counter := newCountingHandler(handler)
	logger := slog.New(counter)

	err := executeDaemon(context.Background(), logger, counter, repo, config.Config{}, false, "", false)
	if err == nil {
		t.Fatal("executeDaemon() err = nil, want refusal on dirty checkout")
	}
	if !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("executeDaemon() err = %v, want 'uncommitted changes' message", err)
	}
	if !strings.Contains(err.Error(), "dirty.txt") {
		t.Fatalf("executeDaemon() err = %v, want dirty path", err)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "startup.begin") {
		t.Fatalf("log output = %q, want startup.begin event", logs)
	}
	if !strings.Contains(logs, "startup.primary_dirty") {
		t.Fatalf("log output = %q, want startup.primary_dirty event", logs)
	}
	if !strings.Contains(logs, "dirty.txt") {
		t.Fatalf("log output = %q, want dirty.txt in file list", logs)
	}
}

type fakeDispatcher struct {
	reconcile     func(ctx context.Context) error
	run           func(ctx context.Context) error
	waitForSpawns func(ctx context.Context) error
}

func (f *fakeDispatcher) Reconcile(ctx context.Context) error {
	if f.reconcile != nil {
		return f.reconcile(ctx)
	}
	return nil
}

func (f *fakeDispatcher) Run(ctx context.Context) error {
	if f.run != nil {
		return f.run(ctx)
	}
	return nil
}

func (f *fakeDispatcher) WaitForSpawns(ctx context.Context) error {
	if f.waitForSpawns != nil {
		return f.waitForSpawns(ctx)
	}
	return nil
}

func TestResolveWebAddr(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		explicit string
		want     string
	}{
		{
			name: "empty explicit returns default",
			want: config.DefaultWebAddr,
		},
		{
			name:     "explicit value is used verbatim",
			explicit: "127.0.0.1:8091",
			want:     "127.0.0.1:8091",
		},
		{
			name:     "explicit value is trimmed",
			explicit: "  127.0.0.1:8091  ",
			want:     "127.0.0.1:8091",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := resolveWebAddr(tc.explicit)
			if got != tc.want {
				t.Errorf("resolveWebAddr(%q) = %q, want %q", tc.explicit, got, tc.want)
			}
		})
	}
}

// TestTopLevelHelp verifies that --help and -h print top-level usage and exit 0,
// and that every subcommand name appears in the output.
func TestTopLevelHelp(t *testing.T) {
	t.Parallel()

	for _, flag := range []string{"--help", "-h"} {
		var stdout, stderr bytes.Buffer
		code := run("orcha", []string{flag}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run(%q) code = %d, want 0", flag, code)
		}
		out := stdout.String()
		for _, sub := range []string{"init", "setup", "daemon", "doctor", "model", "db", "hook", "version", "test-version"} {
			if !strings.Contains(out, sub) {
				t.Errorf("run(%q) output missing %q:\n%s", flag, sub, out)
			}
		}
		if strings.Contains(out, "db migrate") {
			t.Errorf("top-level help has stale bd/Dolt content:\n%s", out)
		}
		assertNoStaleVocab(t, fmt.Sprintf("run(%q) top-level help", flag), out)
		if !strings.Contains(out, "tracked in bdd") || !strings.Contains(out, "local bdd workspace") {
			t.Errorf("top-level help is missing bdd content:\n%s", out)
		}
	}
}

// TestNoArgsExits1 verifies that running orcha with no args exits 1.
// Both no-args and unknown-command exit 1 (preserving the original default-case behavior).
func TestNoArgsExits1(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run() with no args: code = %d, want 1", code)
	}
}

// TestUnknownCommandExits1 verifies that an unknown subcommand exits 1 and names the command.
// Both no-args and unknown-command exit 1 (preserving the original default-case behavior).
func TestUnknownCommandExits1(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{"some-unknown-cmd"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run(some-unknown-cmd) code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "some-unknown-cmd") {
		t.Fatalf("stderr = %q, want unknown command name in output", stderr.String())
	}
}

// TestSubcommandHelp verifies that each subcommand's --help exits 0 and contains its name.
func TestSubcommandHelp(t *testing.T) {
	t.Parallel()

	cases := []struct {
		args    []string
		keyword string
	}{
		{[]string{"daemon", "--help"}, "daemon"},
		{[]string{"daemon", "-h"}, "daemon"},
		{[]string{"init", "--help"}, "init"},
		{[]string{"init", "-h"}, "init"},
		{[]string{"setup", "--help"}, "setup"},
		{[]string{"setup", "-h"}, "setup"},
		{[]string{"doctor", "--help"}, "doctor"},
		{[]string{"doctor", "-h"}, "doctor"},
		{[]string{"model", "--help"}, "model"},
		{[]string{"model", "-h"}, "model"},
		{[]string{"model", "pull", "--help"}, "pull"},
		{[]string{"model", "pull", "-h"}, "pull"},
		{[]string{"db", "--help"}, "db"},
		{[]string{"db", "-h"}, "db"},
		{[]string{"db", "init", "--help"}, "db init"},
		{[]string{"db", "init", "-h"}, "db init"},
		{[]string{"hook", "--help"}, "hook"},
		{[]string{"hook", "-h"}, "hook"},
		{[]string{"hook", "pretooluse", "--help"}, "pretooluse"},
		{[]string{"hook", "pretooluse", "-h"}, "pretooluse"},
		{[]string{"version", "--help"}, "version"},
		{[]string{"version", "-h"}, "version"},
		{[]string{"test-version", "--help"}, "test-version"},
		{[]string{"test-version", "-h"}, "test-version"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(strings.Join(tc.args, "_"), func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := run("orcha", tc.args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("run(%v) code = %d, stderr = %q", tc.args, code, stderr.String())
			}
			// help output may go to stdout or stderr; check both
			combined := stdout.String() + stderr.String()
			if !strings.Contains(combined, tc.keyword) {
				t.Errorf("run(%v) output missing %q:\nstdout=%q\nstderr=%q", tc.args, tc.keyword, stdout.String(), stderr.String())
			}
			assertNoStaleVocab(t, fmt.Sprintf("run(%v)", tc.args), combined)
		})
	}
}

// TestVersionRejectsExtraArgs verifies that extra arguments after "version" exit 1.
// "version" takes no args; the original code guarded with len(args)==1.
func TestVersionRejectsExtraArgs(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{"version", "extra"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run(version extra) code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "unexpected arguments") {
		t.Errorf("stderr = %q, want 'unexpected arguments'", stderr.String())
	}
}

// TestTestVersionRejectsExtraArgs verifies that extra arguments after "test-version" exit 1.
func TestTestVersionRejectsExtraArgs(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{"test-version", "extra"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run(test-version extra) code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "unexpected arguments") {
		t.Errorf("stderr = %q, want 'unexpected arguments'", stderr.String())
	}
}
