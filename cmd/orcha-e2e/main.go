// Command orcha-e2e drives the orcha self-hosting dogfood run end-to-end with
// no human in the loop, against a throwaway orcha instance it creates itself.
//
// Isolation is a hard requirement: the harness never touches the developer's
// live daemon, bdd workspace, or repo checkout. It builds its own project under
// /tmp with its own git repo, its own `.bdd/bdd.sqlite`, and a tmux session
// named after that project, and it removes all of it on the way out.
//
// Flow:
//  1. Build orcha (unless -orcha points at a binary).
//  2. Create /tmp/orcha_selftest_<ts>: git repo containing a single
//     `test-version.txt` holding an integer, plus `orcha init` state, role and
//     conventions runes, a deferred conventions card, and a config that never
//     manages a llama-server.
//  3. Start `orcha daemon --label orcha-selftest` as a child process with the
//     project as its working directory, piping output to a captured log.
//  4. Create a bdd card labeled `orcha-selftest`, `role:programmer`, and
//     `runtime:<name>` asking the agent to increment `test-version.txt`.
//  5. Poll `bdd show <id> --json` until status=closed or timeout. The daemon
//     claims the card, spawns the agent, treats the agent's `awaiting_review`
//     as approved (self-test cards skip review), merges the branch into the
//     project's primary branch, and closes the card.
//  6. Verify the merged `test-version.txt` in the primary checkout reads
//     baseline+1.
//  7. Terminate the daemon; print the captured log; exit 0 on success.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"orcha/internal/agentruntime"
)

const (
	selftestLabel = "orcha-selftest"
	selftestRole  = "programmer"

	// defaultTrackerCLI is the single place the tracker CLI is named. Tests
	// that need to assert against the pre-2.0 CLI derive its name from this
	// value rather than spelling it, so the package contains no reference to
	// the retired tooling.
	defaultTrackerCLI = "bdd"

	// versionFile is the only file the self-test payload touches. Keeping the
	// payload to one integer in one file makes the merge-back assertion exact
	// and keeps the throwaway project free of any build tooling.
	versionFile = "test-version.txt"

	taskTitle = "Increment the self-test version counter"

	taskBody = "Increment the integer in `" + versionFile + "` at the root of this worktree by exactly 1.\n" +
		"The file contains nothing but that integer and a trailing newline; keep it that way.\n" +
		"\n" +
		"Commit the change on the current branch, then submit with\n" +
		"`bdd update <this-card> --status awaiting_review`. Do not close the card,\n" +
		"merge the branch, or create any review card — the daemon owns all of that.\n" +
		"\n" +
		"This card is the payload for the orcha self-test dogfood harness\n" +
		"(cmd/orcha-e2e), which verifies that the counter increments by 1 end to end.\n" +
		"Because the card carries the `" + selftestLabel + "` label, the daemon treats\n" +
		"`awaiting_review` as approved and finalizes without a review round. Treat\n" +
		"`bdd note` as best-effort on this path: if a note fails after the work is\n" +
		"verified, do not block the handoff on it."
)

type opts struct {
	bddBin       string
	orchaBin     string
	orchaSrcDir  string
	runtime      string
	timeout      time.Duration
	pollInterval time.Duration
	keep         bool
}

func main() {
	var o opts
	flag.StringVar(&o.bddBin, "bdd", defaultTrackerCLI, "path to the bdd binary")
	flag.StringVar(&o.orchaBin, "orcha", "", "path to a pre-built orcha binary (default: build one in a temp dir)")
	flag.StringVar(&o.orchaSrcDir, "src", ".", "orcha repo root (used for `go build` when -orcha is empty)")
	flag.StringVar(&o.runtime, "runtime", "", "agent runtime for the created self-test card (default: the registry default)")
	flag.DurationVar(&o.timeout, "timeout", 15*time.Minute, "overall timeout waiting for the dispatched card to close")
	flag.DurationVar(&o.pollInterval, "poll-interval", 5*time.Second, "how often to poll bdd for card status")
	flag.BoolVar(&o.keep, "keep", false, "on failure, keep the throwaway project and tmux session for inspection")
	flag.Parse()

	if err := run(o); err != nil {
		fmt.Fprintf(os.Stderr, "orcha-e2e: %v\n", err)
		os.Exit(1)
	}
}

func run(o opts) (err error) {
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancel := context.WithTimeout(signalCtx, o.timeout+2*time.Minute)
	defer cancel()

	runtimeName, err := parseRuntimeFlag(o.runtime)
	if err != nil {
		return err
	}

	if o.orchaBin == "" {
		bin, cleanup, buildErr := buildOrcha(ctx, o.orchaSrcDir)
		if buildErr != nil {
			return fmt.Errorf("build orcha: %w", buildErr)
		}
		defer cleanup()
		o.orchaBin = bin
	}

	inst, err := newInstance()
	if err != nil {
		return err
	}
	fmt.Printf("[harness] isolated instance: project=%s tmux=%s\n", inst.dir, inst.name)
	defer func() {
		if err != nil && o.keep {
			fmt.Printf("[harness] -keep set and the run failed; leaving %s and tmux session %s\n", inst.dir, inst.name)
			return
		}
		inst.cleanup()
	}()

	if err = inst.bootstrap(ctx, o.orchaBin, o.bddBin); err != nil {
		return err
	}

	baseline, err := inst.readVersion()
	if err != nil {
		return fmt.Errorf("baseline %s: %w", versionFile, err)
	}
	fmt.Printf("[harness] baseline %s = %d\n", versionFile, baseline)

	daemon, daemonLog, err := startDaemon(ctx, o.orchaBin, inst.dir)
	if err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}
	defer stopDaemon(daemon)
	fmt.Printf("[harness] started daemon pid=%d (--label %s)\n", daemon.Process.Pid, selftestLabel)

	cardID, err := inst.createSelftestCard(ctx, o.bddBin, runtimeName)
	if err != nil {
		return fmt.Errorf("create bdd card: %w", err)
	}
	fmt.Printf("[harness] created bdd card %s\n", cardID)

	if err = inst.waitForClosed(ctx, o.bddBin, cardID, o.pollInterval, o.timeout); err != nil {
		dumpLog(daemonLog)
		return fmt.Errorf("wait for %s closed: %w", cardID, err)
	}
	fmt.Printf("[harness] card %s closed by the daemon\n", cardID)

	after, err := inst.readVersion()
	if err != nil {
		dumpLog(daemonLog)
		return fmt.Errorf("post-run %s: %w", versionFile, err)
	}
	fmt.Printf("[harness] post-run %s = %d\n", versionFile, after)

	if after != baseline+1 {
		dumpLog(daemonLog)
		return fmt.Errorf("%s did not increment by 1 in the primary checkout: baseline=%d after=%d",
			versionFile, baseline, after)
	}

	fmt.Printf("[harness] SUCCESS: card %s closed; %s %d -> %d\n", cardID, versionFile, baseline, after)
	fmt.Println("[harness] --- captured daemon log ---")
	dumpLog(daemonLog)
	return nil
}

// ---------------------------------------------------------------------------
// Isolated instance
// ---------------------------------------------------------------------------

// instance is one throwaway orcha project under /tmp.
type instance struct {
	name string // project name, and therefore the tmux session name
	dir  string // project directory
}

// tmpRoot is where every throwaway instance lives. It is /tmp explicitly, not
// os.TempDir(): on macOS os.TempDir() is a per-user /var/folders path, and the
// project requires validation to run from /tmp.
const tmpRoot = "/tmp"

func newInstance() (*instance, error) {
	name := fmt.Sprintf("orcha_selftest_%s_%d", time.Now().Format("20060102_150405"), os.Getpid())
	dir := filepath.Join(tmpRoot, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create project dir: %w", err)
	}
	return &instance{name: name, dir: dir}, nil
}

// worktreeRoot mirrors gitworktree's default: <parent>/.orcha/worktrees/<name>.
func (i *instance) worktreeRoot() string {
	return filepath.Join(filepath.Dir(i.dir), ".orcha", "worktrees", i.name)
}

func (i *instance) cleanup() {
	_ = exec.Command("tmux", "kill-session", "-t", i.name).Run()
	_ = os.RemoveAll(i.worktreeRoot())
	_ = os.RemoveAll(i.dir)
}

// bootstrap creates the git repo, the payload file, the bdd workspace, the
// role/conventions runes, the conventions card, and the daemon config.
func (i *instance) bootstrap(ctx context.Context, orchaBin, bddBin string) error {
	if err := i.git(ctx, "init", "-q"); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if err := os.WriteFile(filepath.Join(i.dir, versionFile), []byte("0\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", versionFile, err)
	}
	// The bdd workspace is runtime state, and its SQLite WAL/SHM files appear
	// and disappear as the daemon works. Leaving them untracked would make the
	// primary checkout dirty and the daemon would refuse to start.
	if err := os.WriteFile(filepath.Join(i.dir, ".gitignore"), []byte(".bdd/\n.orcha/\n"), 0o644); err != nil {
		return fmt.Errorf("write .gitignore: %w", err)
	}

	if err := i.orcha(ctx, orchaBin, "init", "--name", i.name); err != nil {
		return fmt.Errorf("orcha init: %w", err)
	}
	if _, err := os.Stat(filepath.Join(i.dir, ".bdd", "bdd.sqlite")); err != nil {
		return fmt.Errorf("orcha init did not create the bdd workspace: %w", err)
	}

	if err := i.bdd(ctx, bddBin, "rune", "set", "role/"+selftestRole,
		"--kind", "role",
		"--title", "Programmer — orcha self-test",
		"--body", "Implements small, well-scoped changes in this worktree and submits them for review.",
		"--silent",
	); err != nil {
		return fmt.Errorf("create role rune: %w", err)
	}
	if err := i.bdd(ctx, bddBin, "rune", "set", "conventions/main",
		"--kind", "conventions",
		"--title", "Team conventions",
		"--body", "Throwaway conventions for the orcha self-test dogfood run.",
		"--silent",
	); err != nil {
		return fmt.Errorf("create conventions rune: %w", err)
	}

	convID, err := i.bddOut(ctx, bddBin, "create",
		"--title", "Conventions — orcha self-test",
		"--description", "Throwaway conventions card for the orcha self-test dogfood run.",
		"--type", "task", "--priority", "3", "--silent",
	)
	if err != nil {
		return fmt.Errorf("create conventions card: %w", err)
	}
	// Deferred is frozen-category, so the conventions card never enters the
	// ready queue while remaining readable with `bdd show`.
	if err := i.bdd(ctx, bddBin, "defer", convID); err != nil {
		return fmt.Errorf("defer conventions card: %w", err)
	}

	if err := i.writeConfig(convID); err != nil {
		return err
	}
	// The daemon refuses to start against a dirty primary checkout.
	if err := i.git(ctx, "add", "-A"); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	if err := i.git(ctx, "-c", "user.email=selftest@orcha", "-c", "user.name=orcha-e2e",
		"commit", "-q", "-m", "selftest: bootstrap"); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	return nil
}

// writeConfig replaces the config `orcha init` generated. manage-server is
// forced off so the harness never downloads a model or spawns llama-server;
// the classifier is never consulted because the self-test card carries
// explicit role: and runtime: labels.
func (i *instance) writeConfig(conventionsID string) error {
	contents := fmt.Sprintf(`project:
  name: %s
  conventions-id: %s
dispatch:
  max-active: 1
llm:
  base-url: http://127.0.0.1:8083
  model: selftest
  manage-server: false
`, i.name, conventionsID)
	path := filepath.Join(i.dir, ".orcha", "config.yaml")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (i *instance) readVersion() (int, error) {
	raw, err := os.ReadFile(filepath.Join(i.dir, versionFile))
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", string(raw), err)
	}
	return n, nil
}

func (i *instance) git(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = i.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (i *instance) orcha(ctx context.Context, orchaBin string, args ...string) error {
	cmd := exec.CommandContext(ctx, orchaBin, args...)
	cmd.Dir = i.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// bddArgs scopes every bdd invocation to the throwaway workspace.
func (i *instance) bddArgs(args []string) []string {
	return append([]string{"-C", i.dir}, args...)
}

func (i *instance) bdd(ctx context.Context, bddBin string, args ...string) error {
	_, err := i.bddOut(ctx, bddBin, args...)
	return err
}

// bddOut runs bdd and returns trimmed stdout. bdd emits diagnostics on stderr,
// so stdout alone carries the machine-readable payload (`--silent` prints the
// bare ID on create; `--json` prints a bare object or array).
func (i *instance) bddOut(ctx context.Context, bddBin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bddBin, i.bddArgs(args)...)
	cmd.Dir = i.dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("bdd %s: %w (stderr: %s)",
			strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// ---------------------------------------------------------------------------
// Card lifecycle
// ---------------------------------------------------------------------------

// selftestLabels is the complete label set the harness puts on its card: the
// self-test bypass plus the authoritative role/runtime selection. Nothing is
// encoded in the title — 2.0 parses no bracket-tag grammar.
func selftestLabels(runtimeName agentruntime.Name) []string {
	labels := []string{selftestLabel, "role:" + selftestRole}
	if name := strings.TrimSpace(string(runtimeName)); name != "" {
		labels = append(labels, "runtime:"+name)
	}
	return labels
}

func (i *instance) createSelftestCard(ctx context.Context, bddBin string, runtimeName agentruntime.Name) (string, error) {
	args := []string{"create",
		"--title", taskTitle,
		"--description", taskBody,
		"--type", "task",
		"--priority", "2",
	}
	for _, l := range selftestLabels(runtimeName) {
		args = append(args, "--label", l)
	}
	args = append(args, "--silent")

	id, err := i.bddOut(ctx, bddBin, args...)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", errors.New("bdd create returned an empty card ID")
	}
	return id, nil
}

func (i *instance) waitForClosed(ctx context.Context, bddBin, id string, poll, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		status, err := i.cardStatus(ctx, bddBin, id)
		if err != nil {
			return err
		}
		if status == "closed" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout after %s (last status: %s)", timeout, status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (i *instance) cardStatus(ctx context.Context, bddBin, id string) (string, error) {
	out, err := i.bddOut(ctx, bddBin, "show", id, "--json")
	if err != nil {
		return "", err
	}
	// `bdd show --json` emits a single bare object — no envelope, no array.
	var card struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &card); err != nil {
		return "", fmt.Errorf("decode bdd show output: %w (raw: %s)", err, out)
	}
	return card.Status, nil
}

func parseRuntimeFlag(raw string) (agentruntime.Name, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	runtimeName, err := agentruntime.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse -runtime: %w", err)
	}
	return runtimeName, nil
}

// ---------------------------------------------------------------------------
// Build and daemon plumbing
// ---------------------------------------------------------------------------

func buildOrcha(ctx context.Context, srcDir string) (string, func(), error) {
	tmp, err := os.MkdirTemp("", "orcha-e2e-build-*")
	if err != nil {
		return "", nil, err
	}
	bin := filepath.Join(tmp, "orcha")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/orcha")
	cmd.Dir = srcDir
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(tmp)
		return "", nil, err
	}
	return bin, func() { _ = os.RemoveAll(tmp) }, nil
}

// lockedBuffer is a goroutine-safe bytes.Buffer view. The daemon child writes
// to it from a pump goroutine; the harness reads from the main goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func startDaemon(ctx context.Context, orchaBin, projectDir string) (*exec.Cmd, *lockedBuffer, error) {
	logBuf := &lockedBuffer{}
	cmd := exec.CommandContext(ctx, orchaBin, "daemon",
		"--label", selftestLabel,
		"--web-addr", "127.0.0.1:0",
	)
	cmd.Dir = projectDir
	// Mirror daemon output to both stderr (live) and the buffer (final dump).
	cmd.Stdout = io.MultiWriter(os.Stderr, logBuf)
	cmd.Stderr = io.MultiWriter(os.Stderr, logBuf)
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return cmd, logBuf, nil
}

func stopDaemon(daemon *exec.Cmd) {
	_ = daemon.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- daemon.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = daemon.Process.Kill()
		<-done
	}
}

func dumpLog(buf *lockedBuffer) {
	if buf == nil {
		return
	}
	if s := buf.String(); s != "" {
		fmt.Println(s)
	}
}
