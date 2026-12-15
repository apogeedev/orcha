package main

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"orcha/internal/config"
	"orcha/internal/llmserver"
	"orcha/internal/roles"
	"orcha/internal/trackerstore"

	"github.com/apogeedev/bdd"
)

//go:embed setup_roles/director.txt
var roleDirectorDesc string

//go:embed setup_roles/programmer.txt
var roleProgrammerDesc string

//go:embed setup_roles/it.txt
var roleITDesc string

//go:embed setup_roles/qa.txt
var roleQADesc string

type roleSpec struct {
	tag         string
	title       string
	description string
}

var canonicalRoles = []roleSpec{
	{
		tag:         "director",
		title:       "Director — orcha — human interface, task dispatcher",
		description: roleDirectorDesc,
	},
	{
		tag:         "programmer",
		title:       "Programmer — orcha — Go implementation",
		description: roleProgrammerDesc,
	},
	{
		tag:         "it",
		title:       "IT — orcha — local infra and services",
		description: roleITDesc,
	},
	{
		tag:         "qa",
		title:       "QA — orcha — verification and smoke tests",
		description: roleQADesc,
	},
}

type setupRunner struct {
	yes        bool
	pullModel  bool
	projectDir string
	store      *trackerstore.Store
	stdin      io.Reader
	stdout     io.Writer
	stderr     io.Writer
}

func runSetup(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "Usage: orcha setup [flags]\n\nInteractive bootstrap wizard. Safe to re-run (idempotent).\nRun after `orcha init` to create roles, conventions, and verify dependencies.\n\nFlags:\n")
		flags.PrintDefaults()
	}
	yes := flags.Bool("yes", false, "auto-accept all prompts (except model pull; combine with --pull-model for that)")
	pullModel := flags.Bool("pull-model", false, "also accept the model download prompt (use with --yes for fully non-interactive)")

	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("setup: unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}

	if !*yes && !isTerminal(stdin) {
		return fmt.Errorf("setup: stdin is not a terminal; use --yes for non-interactive use")
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("setup: get working directory: %w", err)
	}

	cfg, err := config.Load(projectDir)
	if err != nil {
		return fmt.Errorf("setup: load config: %w", err)
	}

	workspacePath := strings.TrimSpace(cfg.Workspace.Path)
	if workspacePath == "" {
		workspacePath = projectDir
	}
	store, err := trackerstore.Open(context.Background(), workspacePath)
	if err != nil {
		return fmt.Errorf("setup: open tracker workspace: %w", err)
	}
	defer func() { _ = store.Close() }()

	sr := &setupRunner{
		yes:        *yes,
		pullModel:  *pullModel,
		projectDir: projectDir,
		store:      store,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
	}

	rolesOK, err := sr.stageRoles()
	if err != nil {
		return err
	}
	conventionsOK := sr.stageConventions(cfg)
	modelOK := sr.stageModel(cfg)
	binaryOK := sr.stageBinary(cfg)

	_, _ = fmt.Fprintln(stdout, "\nSummary:")
	printStageLine(stdout, "roles", rolesOK)
	printStageLine(stdout, "conventions", conventionsOK)
	printStageLine(stdout, "model", modelOK)
	printStageLine(stdout, "binary", binaryOK)
	_, _ = fmt.Fprintln(stdout, "\nRun `orcha daemon` to start.")

	return nil
}

func printStageLine(w io.Writer, stage string, ok bool) {
	symbol := "✓"
	if !ok {
		symbol = "✗"
	}
	_, _ = fmt.Fprintf(w, "  %-12s %s\n", stage, symbol)
}

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func (sr *setupRunner) promptYN(message string, defaultYes bool) bool {
	_, _ = fmt.Fprint(sr.stdout, message)
	reader := bufio.NewReader(sr.stdin)
	line, _ := reader.ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	if line == "" {
		return defaultYes
	}
	return line == "y" || line == "yes"
}

func (sr *setupRunner) stageRoles() (bool, error) {
	ctx := context.Background()

	// Determine the source of role specs and whether to write ROLES.md after.
	// Parse first so a malformed ROLES.md fails before mutating role runes.
	rfPath := rolesFilePath(sr.projectDir)
	var sourceSpecs []roleSpec
	shouldWriteRolesFile := false

	if data, readErr := os.ReadFile(rfPath); readErr == nil {
		// ROLES.md exists — treat it as the canonical source of truth.
		parsed, parseErr := parseRolesFile(string(data))
		if parseErr != nil {
			// Fail loudly; do not silently fall back to embedded list.
			return false, fmt.Errorf("roles: %w", parseErr)
		}
		sourceSpecs = parsed
	} else {
		// No ROLES.md — use the embedded canonical list and write the file
		// after wisps are created so the next machine can hydrate from it.
		sourceSpecs = canonicalRoles
		shouldWriteRolesFile = true
	}

	discoverer := roles.NewDiscoverer(sr.projectDir,
		roles.WithStore(sr.store),
		roles.WithCacheTTL(0),
	)
	existing, err := discoverer.Discover(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(sr.stderr, "  roles: error discovering roles: %v\n", err)
		return false, nil
	}

	have := make(map[string]bool, len(existing))
	for _, r := range existing {
		have[r.Tag] = true
	}

	var missing []roleSpec
	for _, spec := range sourceSpecs {
		if !have[spec.tag] {
			missing = append(missing, spec)
		}
	}

	if len(missing) == 0 {
		if shouldWriteRolesFile {
			if writeErr := sr.writeRolesFile(sourceSpecs); writeErr != nil {
				_, _ = fmt.Fprintf(sr.stderr, "  roles: warning: could not write ROLES.md: %v\n", writeErr)
			} else {
				_, _ = fmt.Fprintf(sr.stdout, "  wrote ROLES.md\n")
			}
		}
		_, _ = fmt.Fprintln(sr.stdout, "  roles: ✓")
		return true, nil
	}

	accept := sr.yes || sr.promptYN("Create default orcha roles (Director, Programmer, IT, QA) from template? [Y/n] ", true)
	if !accept {
		_, _ = fmt.Fprintln(sr.stdout, "  roles: skipped (daemon may not dispatch correctly without all four roles)")
		return false, nil
	}

	for _, spec := range missing {
		if err := putRoleRune(ctx, sr.store, spec); err != nil {
			_, _ = fmt.Fprintf(sr.stderr, "  roles: failed to create %q: %v\n", spec.tag, err)
			return false, nil
		}
		_, _ = fmt.Fprintf(sr.stdout, "  created role: %s\n", spec.title)
	}

	if shouldWriteRolesFile {
		if writeErr := sr.writeRolesFile(sourceSpecs); writeErr != nil {
			_, _ = fmt.Fprintf(sr.stderr, "  roles: warning: could not write ROLES.md: %v\n", writeErr)
		} else {
			_, _ = fmt.Fprintf(sr.stdout, "  wrote ROLES.md\n")
		}
	}

	_, _ = fmt.Fprintln(sr.stdout, "  roles: ✓")
	return true, nil
}

func (sr *setupRunner) writeRolesFile(specs []roleSpec) error {
	return os.WriteFile(rolesFilePath(sr.projectDir), []byte(renderRolesFile(specs)), 0o644)
}

// conventionsRuneKey is the rune key holding the shared team conventions,
// mirroring the "role/<tag>" convention roles.go uses for role runes.
const conventionsRuneKey = "conventions/main"

const conventionsStubMarker = "TODO: flesh out conventions with your team"

// defaultConventions returns the usable baseline shared instructions installed
// for a new or repaired workspace. Teams may edit the rune afterwards.
func defaultConventions(projectName string) (title, body string) {
	if projectName == "" {
		projectName = "orcha"
	}
	title = fmt.Sprintf("%s — working agreements", projectName)
	body = `Shared ground rules every orcha role agent follows. AGENTS.md and docs/WORKFLOW.md are authoritative for the task lifecycle; this rune covers the team agreements around it.

Communication
- Roles communicate only through bdd cards, card notes, and labels. No side channels, no markdown TODO files, no MEMORY files.
- Handoffs happen by creating a card for the target role. Wire real prerequisites as bdd parents at create time (bdd create --parent <id>).

Lifecycle
- The daemon owns claims, review cards, merges, and closes. Never claim a card, create or reopen a review card, close a card, or merge your own branch.
- Work only in the worktree the daemon spawned you in.
- Signal completion by setting the card to awaiting_review after verifying and committing your change.
- Reviewers apply exactly one verdict label: review-approved or review-changes-needed.

Scope and verification
- Stay in your assigned role; file a card for work outside it.
- Any validation that runs orcha uses an isolated instance from /tmp with a distinct tmux session name.`
	return title, body
}

func (sr *setupRunner) stageConventions(cfg config.Config) bool {
	ctx := context.Background()

	if _, err := sr.store.GetRune(ctx, conventionsRuneKey); err == nil {
		_, _ = fmt.Fprintln(sr.stdout, "  conventions: ✓")
		return true
	} else if !errors.Is(err, bdd.ErrNotFound) {
		_, _ = fmt.Fprintf(sr.stderr, "  conventions: could not read %s: %v\n", conventionsRuneKey, err)
		return false
	}

	accept := sr.yes || sr.promptYN("Create default conventions rune? [Y/n] ", true)
	if !accept {
		_, _ = fmt.Fprintln(sr.stdout, "  conventions: skipped (daemon will refuse to start without conventions/main)")
		return false
	}

	title, body := defaultConventions(cfg.Project.Name)
	if _, err := sr.store.PutRune(ctx, bdd.PutRune{
		Key:  conventionsRuneKey,
		Kind: "conventions",
		Mutation: bdd.RuneMutation{
			Title: &title,
			Body:  &body,
		},
	}); err != nil {
		_, _ = fmt.Fprintf(sr.stderr, "  conventions: failed to create rune: %v\n", err)
		return false
	}

	_, _ = fmt.Fprintf(sr.stdout, "  created conventions rune: %s (%s)\n", title, conventionsRuneKey)
	_, _ = fmt.Fprintln(sr.stdout, "  conventions: ✓")
	return true
}

func (sr *setupRunner) stageModel(cfg config.Config) bool {
	modelPath := llmserver.ModelFilePath(cfg.LLM)
	draftPath := llmserver.DraftModelFilePath(cfg.LLM)

	_, mainErr := os.Stat(modelPath)
	mainExists := mainErr == nil
	var draftOK bool
	if draftPath == "" {
		draftOK = true
	} else {
		_, err := os.Stat(draftPath)
		draftOK = err == nil
	}

	if mainExists && draftOK {
		_, _ = fmt.Fprintln(sr.stdout, "  model: ✓")
		return true
	}

	if !mainExists {
		_, _ = fmt.Fprintf(sr.stdout, "  model: ✗ (not found at %s)\n", modelPath)
	} else {
		_, _ = fmt.Fprintf(sr.stdout, "  model: ✗ (drafter not found at %s)\n", draftPath)
	}

	var accept bool
	if sr.pullModel {
		accept = true
	} else if sr.yes {
		// --yes alone does not trigger a ~7 GB download
		_, _ = fmt.Fprintln(sr.stdout, "  model: skipped (use --pull-model to download, or run `orcha model pull`)")
		return false
	} else {
		accept = sr.promptYN("Download model now (~6.7 GB + ~0.25 GB drafter)? [y/N] ", false)
	}

	if !accept {
		_, _ = fmt.Fprintln(sr.stdout, "  Run `orcha model pull` to download the model.")
		return false
	}

	exe, err := os.Executable()
	if err != nil {
		_, _ = fmt.Fprintf(sr.stderr, "  model: cannot resolve executable: %v\n", err)
		return false
	}

	cmd := exec.Command(exe, "model", "pull") //nolint:gosec
	cmd.Dir = sr.projectDir
	cmd.Stdout = sr.stdout
	cmd.Stderr = sr.stderr
	_ = cmd.Run() // wizard continues regardless of download result

	_, mainStatErr := os.Stat(modelPath)
	if mainStatErr != nil {
		return false
	}
	if draftPath == "" {
		return true
	}
	_, draftStatErr := os.Stat(draftPath)
	return draftStatErr == nil
}

func (sr *setupRunner) stageBinary(cfg config.Config) bool {
	binary := cfg.LLM.ServerBinary
	if binary == "" {
		binary = config.DefaultLLMServerBinary
	}
	if _, err := exec.LookPath(binary); err == nil {
		_, _ = fmt.Fprintln(sr.stdout, "  binary: ✓")
		return true
	}
	_, _ = fmt.Fprintf(sr.stdout, "  binary: ✗ — install with: brew install llama.cpp\n")
	return false
}
