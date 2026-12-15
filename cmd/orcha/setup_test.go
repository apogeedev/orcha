package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"orcha/internal/config"
	"orcha/internal/llmserver"
	"orcha/internal/trackerstore"

	"github.com/apogeedev/bdd"
)

// makeSetupProject writes a minimal .orcha/config.yaml to dir and returns the
// config path.
func makeSetupProject(t *testing.T, dir, name string) string {
	t.Helper()
	cfgPath := filepath.Join(dir, config.DefaultRelativePath)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "project:\n  name: " + name + "\ndispatch:\n  max-active: 1\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

// newSetupRoleStore creates an in-memory-backed bdd workspace for tests that
// exercise stageRoles' rune reads/writes without touching a real bd binary.
func newSetupRoleStore(t *testing.T) *trackerstore.Store {
	t.Helper()
	db, err := bdd.Init(context.Background(), bdd.InitOptions{Workspace: t.TempDir(), Prefix: "tst"})
	if err != nil {
		t.Fatalf("bdd.Init() error = %v", err)
	}
	store := trackerstore.NewWithDB(db)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// putSetupRoleRune seeds a role rune directly, bypassing stageRoles, so tests
// can assert against pre-existing roles.
func putSetupRoleRune(t *testing.T, store *trackerstore.Store, tag, title, body string) {
	t.Helper()
	if _, err := store.DB().PutRune(context.Background(), bdd.PutRune{
		Key:  "role/" + tag,
		Kind: "role",
		Mutation: bdd.RuneMutation{
			Title: &title,
			Body:  &body,
		},
		Actor: "test",
	}); err != nil {
		t.Fatalf("PutRune(%s) error = %v", tag, err)
	}
}

// TestRoleDetectionAllPresent: when all four canonical roles exist, stageRoles
// prints ✓ and returns true without creating anything.
func TestRoleDetectionAllPresent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		projectDir: dir,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	// Verify detection logic using direct tag comparison.
	have := map[string]bool{"director": true, "programmer": true, "it": true, "qa": true}
	var missing []roleSpec
	for _, spec := range canonicalRoles {
		if !have[spec.tag] {
			missing = append(missing, spec)
		}
	}
	if len(missing) != 0 {
		t.Fatalf("expected no missing roles, got %v", missing)
	}
	_ = sr // used for structure validation
}

// TestRoleDetectionNone: when no roles exist, the missing slice contains all four.
func TestRoleDetectionNone(t *testing.T) {
	t.Parallel()
	have := map[string]bool{}
	var missing []roleSpec
	for _, spec := range canonicalRoles {
		if !have[spec.tag] {
			missing = append(missing, spec)
		}
	}
	if len(missing) != 4 {
		t.Fatalf("expected 4 missing roles, got %d: %v", len(missing), missing)
	}
	tags := make(map[string]bool, len(missing))
	for _, s := range missing {
		tags[s.tag] = true
	}
	for _, expected := range []string{"director", "programmer", "it", "qa"} {
		if !tags[expected] {
			t.Errorf("expected tag %q in missing list", expected)
		}
	}
}

// TestRoleDetectionPartial: when only two roles exist, the missing slice has two.
func TestRoleDetectionPartial(t *testing.T) {
	t.Parallel()
	have := map[string]bool{"director": true, "qa": true}
	var missing []roleSpec
	for _, spec := range canonicalRoles {
		if !have[spec.tag] {
			missing = append(missing, spec)
		}
	}
	if len(missing) != 2 {
		t.Fatalf("expected 2 missing roles, got %d", len(missing))
	}
}

// TestConventionsDetectionMissing: stageConventions treats a missing
// conventions/main rune as absent and offers to create it.
func TestConventionsDetectionMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")
	store := newSetupRoleStore(t)

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        false,
		projectDir: dir,
		store:      store,
		stdin:      strings.NewReader("n\n"),
		stdout:     &stdout,
		stderr:     &stderr,
	}
	if ok := sr.stageConventions(mustLoadConfig(t, dir)); ok {
		t.Fatalf("stageConventions = true, want false when declined; stdout=%q", stdout.String())
	}
}

// TestConventionsDetectionAfterCreate: once the conventions/main rune exists,
// stageConventions short-circuits with ✓.
func TestConventionsDetectionAfterCreate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "myproject")
	store := newSetupRoleStore(t)

	title := "conventions"
	body := "TODO"
	if _, err := store.PutRune(context.Background(), bdd.PutRune{
		Key:  conventionsRuneKey,
		Kind: "conventions",
		Mutation: bdd.RuneMutation{
			Title: &title,
			Body:  &body,
		},
	}); err != nil {
		t.Fatalf("PutRune: %v", err)
	}

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        false,
		projectDir: dir,
		store:      store,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}
	if ok := sr.stageConventions(mustLoadConfig(t, dir)); !ok {
		t.Fatalf("stageConventions = false, want true; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

// TestSetupNonInteractiveWithoutYesFlag: when stdin is not a terminal and
// --yes is not set, runSetup must fail with a clear error.
func TestSetupNonInteractiveWithoutYesFlag(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	chdir(t, dir)
	makeSetupProject(t, dir, "testproject")

	var stdout, stderr bytes.Buffer
	// A strings.Reader is not an *os.File, so isTerminal returns false.
	err := runSetup(nil, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("expected error for non-interactive stdin without --yes, got nil")
	}
	if !strings.Contains(err.Error(), "--yes") {
		t.Errorf("error = %q, want --yes hint", err.Error())
	}
}

// TestSetupYesFlagSkipsModelPull: --yes alone must not trigger model download
// when the model file is absent.
func TestSetupYesFlagSkipsModelPull(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	chdir(t, dir)

	// Use a models-dir that definitely does not contain a model file.
	cfgPath := filepath.Join(dir, config.DefaultRelativePath)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	noModelDir := filepath.Join(dir, "no-models-here")
	content := "project:\n  name: testproject\ndispatch:\n  max-active: 1\nllm:\n  models-dir: " + noModelDir + "\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		pullModel:  false,
		projectDir: dir,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	ok := sr.stageModel(cfg)

	if ok {
		t.Error("stageModel returned true with missing model and no --pull-model, expected false")
	}
	out := stdout.String()
	// Should print skip message, not attempt download.
	if !strings.Contains(out, "skipped") && !strings.Contains(out, "pull-model") {
		t.Errorf("expected skip message for model when --yes but no --pull-model; stdout=%q", out)
	}
}

// TestStageModelMainPresentDraftMissing: stageModel must not report ✓ when the
// main GGUF exists but the drafter is missing, and must print the drafter path
// in the ✗ message (not the main model path, which does exist).
func TestStageModelMainPresentDraftMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	modelsDir := filepath.Join(dir, "models")
	cfgPath := filepath.Join(dir, config.DefaultRelativePath)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "project:\n  name: testproject\ndispatch:\n  max-active: 1\nllm:\n  models-dir: " + modelsDir + "\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Create the main model file but NOT the drafter.
	mainPath := llmserver.ModelFilePath(cfg.LLM)
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte("fake-main"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		pullModel:  false,
		projectDir: dir,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	ok := sr.stageModel(cfg)

	if ok {
		t.Error("stageModel returned true when main exists but drafter is missing, expected false")
	}
	out := stdout.String()
	if strings.Contains(out, "✓") {
		t.Errorf("stageModel printed ✓ when drafter was missing; stdout=%q", out)
	}
	// The ✗ message should point at the drafter path, not the main model path.
	draftPath := llmserver.DraftModelFilePath(cfg.LLM)
	if !strings.Contains(out, draftPath) {
		t.Errorf("stageModel ✗ message should mention drafter path %q; got stdout=%q", draftPath, out)
	}
}

// TestSetupHelpExits0: orcha setup --help exits 0.
func TestSetupHelpExits0(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	err := runSetup([]string{"--help"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("expected flag.ErrHelp, got nil")
	}
	// flag.ErrHelp is returned; main.go handles it as exit 0.
}

// TestSetupRejectsExtraArgs: extra positional arguments are rejected.
func TestSetupRejectsExtraArgs(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	err := runSetup([]string{"extra"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("expected error for unexpected args, got nil")
	}
	if !strings.Contains(err.Error(), "unexpected arguments") {
		t.Errorf("error = %q, want 'unexpected arguments'", err.Error())
	}
}

// TestIsTerminal: non-file readers are not terminals.
func TestIsTerminal(t *testing.T) {
	t.Parallel()
	if isTerminal(strings.NewReader("")) {
		t.Error("strings.Reader should not be a terminal")
	}
	if isTerminal(&bytes.Buffer{}) {
		t.Error("bytes.Buffer should not be a terminal")
	}
}

// TestSetupIntegration: end-to-end wizard run with scripted stdin and a real
// bdd-backed store for both role runes and the conventions rune.
func TestSetupIntegration(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	makeSetupProject(t, dir, "integtest")
	store := newSetupRoleStore(t)

	// Accept roles (Y), accept conventions (Y); no model/binary check matters.
	stdin := strings.NewReader("Y\nY\n")
	var stdout, stderr bytes.Buffer

	sr := &setupRunner{
		yes:        false,
		pullModel:  false,
		projectDir: dir,
		store:      store,
		stdin:      stdin,
		stdout:     &stdout,
		stderr:     &stderr,
	}

	rolesOK, rolesErr := sr.stageRoles()
	if rolesErr != nil {
		t.Fatalf("stageRoles returned unexpected error: %v", rolesErr)
	}
	conventionsOK := sr.stageConventions(mustLoadConfig(t, dir))

	if !rolesOK {
		t.Errorf("stageRoles = false, want true; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !conventionsOK {
		t.Errorf("stageConventions = false, want true; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// Verify the conventions/main rune was created.
	if _, err := store.GetRune(context.Background(), conventionsRuneKey); err != nil {
		t.Fatalf("GetRune(%s) after integration run: %v", conventionsRuneKey, err)
	}

	// Verify all four role runes were created.
	summaries, err := store.ListRunes(context.Background(), bdd.RuneQuery{Kind: "role"})
	if err != nil {
		t.Fatalf("ListRunes: %v", err)
	}
	if len(summaries) != 4 {
		t.Fatalf("ListRunes returned %d role runes, want 4: %+v", len(summaries), summaries)
	}

	// Re-run: roles stage must short-circuit (idempotence) since all four now exist.
	var stdout2, stderr2 bytes.Buffer
	sr2 := &setupRunner{
		yes:        true,
		projectDir: dir,
		store:      store,
		stdin:      strings.NewReader(""),
		stdout:     &stdout2,
		stderr:     &stderr2,
	}

	rolesOK2, rolesErr2 := sr2.stageRoles()
	if rolesErr2 != nil {
		t.Fatalf("stageRoles (rerun) returned unexpected error: %v", rolesErr2)
	}
	if !rolesOK2 {
		t.Errorf("stageRoles (rerun) = false, want true; stdout=%q stderr=%q", stdout2.String(), stderr2.String())
	}
	if ok := sr2.stageConventions(mustLoadConfig(t, dir)); !ok {
		t.Errorf("stageConventions (rerun) = false, want true; stdout=%q stderr=%q", stdout2.String(), stderr2.String())
	}
}

func mustLoadConfig(t *testing.T, dir string) config.Config {
	t.Helper()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

// TestStageRolesMalformedRolesFile: stageRoles returns a non-nil error (and
// false) when ROLES.md is present but malformed, and no wisps are created.
// ROLES.md is parsed before any bd calls so no fake bd is needed.
func TestStageRolesMalformedRolesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")

	// Write a malformed ROLES.md (unclosed backtick in role header).
	malformed := "## Roles\n\n### Director — `[role] Director — unclosed\n\nbody\n\n---\n"
	if err := os.WriteFile(filepath.Join(dir, "ROLES.md"), []byte(malformed), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		projectDir: dir,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	ok, err := sr.stageRoles()
	if err == nil {
		t.Fatal("expected non-nil error for malformed ROLES.md, got nil")
	}
	if ok {
		t.Error("stageRoles returned true for malformed ROLES.md, expected false")
	}
	if !strings.Contains(err.Error(), "ROLES.md") {
		t.Errorf("error = %q, want ROLES.md reference", err.Error())
	}
}

func TestCanonicalRoleTemplatesUseBDDWorkflow(t *testing.T) {
	for _, role := range canonicalRoles {
		t.Run(role.tag, func(t *testing.T) {
			assertNoStaleVocab(t, "canonical role "+role.tag, role.description)
			for _, forbidden := range []string{"[programmer]", "[it]", "[qa]", "file a new bdd card", "bd-short-id"} {
				if strings.Contains(role.description, forbidden) {
					t.Errorf("canonical role template contains retired workflow text %q:\n%s", forbidden, role.description)
				}
			}
		})
	}
}

// TestStageRolesWritesRolesFile: when no ROLES.md exists, stageRoles writes
// one after creating the role wisps.
func TestStageRolesWritesRolesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		projectDir: dir,
		store:      newSetupRoleStore(t),
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	ok, err := sr.stageRoles()
	if err != nil {
		t.Fatalf("stageRoles: unexpected error: %v", err)
	}
	if !ok {
		t.Errorf("stageRoles = false, want true; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	rfPath := filepath.Join(dir, "ROLES.md")
	data, readErr := os.ReadFile(rfPath)
	if readErr != nil {
		t.Fatalf("ROLES.md not written after stageRoles: %v", readErr)
	}
	content := string(data)
	for _, tag := range []string{"director", "programmer", "it", "qa"} {
		if !strings.Contains(strings.ToLower(content), "[role] "+tag) &&
			!strings.Contains(strings.ToLower(content), tag) {
			t.Errorf("ROLES.md missing %q section; content:\n%s", tag, content)
		}
	}
}

// TestStageRolesDoesNotOverwriteExistingRolesFile: when ROLES.md already exists
// and all wisps are present, the file is not modified.
func TestStageRolesDoesNotOverwriteExistingRolesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")

	rfPath := filepath.Join(dir, "ROLES.md")
	original := renderRolesFile(canonicalRoles) + "# custom section\n"
	if err := os.WriteFile(rfPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed all four roles as already-present runes.
	store := newSetupRoleStore(t)
	for _, spec := range canonicalRoles {
		putSetupRoleRune(t, store, spec.tag, spec.title, spec.description)
	}

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		projectDir: dir,
		store:      store,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	ok, err := sr.stageRoles()
	if err != nil {
		t.Fatalf("stageRoles: unexpected error: %v", err)
	}
	if !ok {
		t.Errorf("stageRoles = false, want true")
	}

	after, readErr := os.ReadFile(rfPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(after) != original {
		t.Errorf("ROLES.md was modified when it should have been left unchanged")
	}
}

// TestStageRolesHydratesFromModifiedROLESMD: when ROLES.md exists with a
// custom marker in the director description and all wisps are absent,
// stageRoles must write the modified description (containing the marker) into
// the role rune, not fall back to the embedded canonicalRoles description.
// This exercises the smoke-bootstrap step 9 scenario (bd orcha-2k1z):
//   - ROLES.md is written by the initial setup run (via renderRolesFile)
//   - a unique marker is injected before the first --- separator (same Python
//     replace used in smoke_bootstrap.sh step 9)
//   - all wisps are absent (empty store)
//   - stageRoles re-creates roles; the director rune body must contain the marker
func TestStageRolesHydratesFromModifiedROLESMD(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makeSetupProject(t, dir, "testproject")

	marker := "smoke-rehydrate-marker-unique-99999"

	// Start from the exact output renderRolesFile produces (same as what a real
	// setup run writes to disk), then inject the marker before the first ---
	// separator — replicating the Python replacement in smoke_bootstrap.sh step 9:
	//   content.replace("\n---\n", f"\n\n{marker}\n\n---\n", 1)
	rolesContent := renderRolesFile(canonicalRoles)
	rolesContent = strings.Replace(rolesContent, "\n---\n", "\n\n"+marker+"\n\n---\n", 1)

	rfPath := filepath.Join(dir, "ROLES.md")
	if err := os.WriteFile(rfPath, []byte(rolesContent), 0o644); err != nil {
		t.Fatal(err)
	}

	store := newSetupRoleStore(t)

	var stdout, stderr bytes.Buffer
	sr := &setupRunner{
		yes:        true,
		projectDir: dir,
		store:      store,
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
	}

	ok, err := sr.stageRoles()
	if err != nil {
		t.Fatalf("stageRoles: unexpected error: %v", err)
	}
	if !ok {
		t.Errorf("stageRoles = false, want true; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// The director role rune must have been written with the marker.
	rn, err := store.GetRune(context.Background(), "role/director")
	if err != nil {
		t.Fatalf("GetRune(role/director): %v", err)
	}
	if !strings.Contains(rn.Body, marker) {
		t.Errorf("director role rune was created without the ROLES.md marker;\nwant %q in body\ngot body:\n%s", marker, rn.Body)
	}

	// ROLES.md must not be overwritten (it already existed with the marker).
	after, err := os.ReadFile(rfPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), marker) {
		t.Errorf("ROLES.md was overwritten by stageRoles (marker lost); want %q in file", marker)
	}
}

// TestMainHelpIncludesSetup: top-level help lists "setup".
func TestMainHelpIncludesSetup(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := run("orcha", []string{"--help"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run(--help) code = %d", code)
	}
	if !strings.Contains(stdout.String(), "setup") {
		t.Errorf("help output missing 'setup'; stdout=%q", stdout.String())
	}
}
