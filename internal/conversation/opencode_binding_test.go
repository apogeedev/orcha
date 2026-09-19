package conversation

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubOpencodeDBPathCommand replaces the `opencode db path` exec hook and
// clears the resolution cache for the duration of the test. Cannot be run in
// parallel.
func stubOpencodeDBPathCommand(t *testing.T, fn func(ctx context.Context, environ []string, cwd string) (string, error)) {
	t.Helper()
	prev := opencodeDBPathCommand
	opencodeDBPathCommand = fn
	resetOpencodeDBPathCache()
	t.Cleanup(func() {
		opencodeDBPathCommand = prev
		resetOpencodeDBPathCache()
	})
}

func resetOpencodeDBPathCache() {
	opencodeDBPathCacheMu.Lock()
	opencodeDBPathCache = map[string]string{}
	opencodeDBPathCacheMu.Unlock()
}

func insertSessionTitled(t *testing.T, db *sql.DB, id, directory, title string, createdMs int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO session (id, directory, title, version, time_created, time_updated)
		VALUES (?, ?, ?, '1.18.23', ?, ?)`, id, directory, title, createdMs, createdMs)
	if err != nil {
		t.Fatalf("insert titled session: %v", err)
	}
}

// --- DB path resolution ---

func TestResolveOpencodeDBPathEnvOverrideWins(t *testing.T) {
	// Cannot run in parallel: mutates package-level hooks.

	stubOpencodeDBPathCommand(t, func(_ context.Context, _ []string, _ string) (string, error) {
		t.Fatal("command must not run when the env override is set")
		return "", nil
	})

	got := ResolveOpencodeDBPath(context.Background(), map[string]string{
		OpencodeDBPathEnvVar: "/smoke/opencode.db",
	}, "")
	if got != "/smoke/opencode.db" {
		t.Fatalf("got %q, want /smoke/opencode.db", got)
	}
}

func TestResolveOpencodeDBPathProcessEnvOverride(t *testing.T) {
	// Cannot run in parallel: mutates process env and package-level hooks.

	stubOpencodeDBPathCommand(t, func(_ context.Context, _ []string, _ string) (string, error) {
		t.Fatal("command must not run when the process env override is set")
		return "", nil
	})
	t.Setenv(OpencodeDBPathEnvVar, "/daemon/override.db")

	got := ResolveOpencodeDBPath(context.Background(), nil, "")
	if got != "/daemon/override.db" {
		t.Fatalf("got %q, want /daemon/override.db", got)
	}
}

func TestResolveOpencodeDBPathRunsCommandUnderEffectiveEnvAndCaches(t *testing.T) {
	// Cannot run in parallel: mutates package-level hooks.

	t.Setenv(OpencodeDBPathEnvVar, "")
	calls := 0
	var seenEnviron []string
	stubOpencodeDBPathCommand(t, func(_ context.Context, environ []string, _ string) (string, error) {
		calls++
		seenEnviron = environ
		return "/custom/data/opencode/opencode.db", nil
	})

	env := map[string]string{"XDG_DATA_HOME": "/custom/data"}
	got := ResolveOpencodeDBPath(context.Background(), env, "")
	if got != "/custom/data/opencode/opencode.db" {
		t.Fatalf("got %q", got)
	}
	found := false
	for _, kv := range seenEnviron {
		if kv == "XDG_DATA_HOME=/custom/data" {
			found = true
		}
	}
	if !found {
		t.Fatalf("agent env overlay missing from command environ")
	}

	// Second resolution with the same effective env must hit the cache.
	if again := ResolveOpencodeDBPath(context.Background(), env, ""); again != got {
		t.Fatalf("cached result mismatch: %q vs %q", again, got)
	}
	if calls != 1 {
		t.Fatalf("command ran %d times, want 1 (cached by effective env)", calls)
	}

	// A different effective env is a different cache entry.
	_ = ResolveOpencodeDBPath(context.Background(), map[string]string{"XDG_DATA_HOME": "/other"}, "")
	if calls != 2 {
		t.Fatalf("command ran %d times, want 2 for a distinct env", calls)
	}
}

func TestResolveOpencodeDBPathXDGFallbackWhenCommandFails(t *testing.T) {
	// Cannot run in parallel: mutates package-level hooks.

	t.Setenv(OpencodeDBPathEnvVar, "")
	stubOpencodeDBPathCommand(t, func(_ context.Context, _ []string, _ string) (string, error) {
		return "", errors.New("opencode not installed")
	})

	got := ResolveOpencodeDBPath(context.Background(), map[string]string{"XDG_DATA_HOME": "/agent/xdg"}, "")
	want := filepath.Join("/agent/xdg", "opencode", "opencode.db")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	t.Setenv("XDG_DATA_HOME", "")
	got = ResolveOpencodeDBPath(context.Background(), map[string]string{"HOME": "/agent/home"}, "")
	want = filepath.Join("/agent/home", ".local", "share", "opencode", "opencode.db")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// writeOpencodeStub installs an executable `opencode` shell stub in dir that
// prints reported for `db path`.
func writeOpencodeStub(t *testing.T, dir, reported string) {
	t.Helper()
	script := "#!/bin/sh\necho '" + reported + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatalf("write opencode stub: %v", err)
	}
}

// TestResolveOpencodeDBPathUsesAgentPATHBinary proves the `opencode db path`
// probe execs the binary found on the AGENT's effective PATH, not the one the
// daemon's own PATH resolves — tmux launches the agent's install, so the
// stored DB path must come from that same binary. Uses the real
// opencodeDBPathCommand (no stub hook).
func TestResolveOpencodeDBPathUsesAgentPATHBinary(t *testing.T) {
	// Cannot run in parallel: mutates process env and the resolution cache.

	daemonBin := t.TempDir()
	agentBin := t.TempDir()
	writeOpencodeStub(t, daemonBin, "/daemon/install/opencode.db")
	writeOpencodeStub(t, agentBin, "/agent/install/opencode.db")

	t.Setenv(OpencodeDBPathEnvVar, "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PATH", daemonBin)
	resetOpencodeDBPathCache()
	t.Cleanup(resetOpencodeDBPathCache)

	got := ResolveOpencodeDBPath(context.Background(), map[string]string{"PATH": agentBin}, "")
	if got != "/agent/install/opencode.db" {
		t.Fatalf("got %q, want the agent PATH's binary output /agent/install/opencode.db", got)
	}

	// Without a PATH override the daemon's own PATH applies as the effective
	// environment's PATH.
	if got := ResolveOpencodeDBPath(context.Background(), map[string]string{"XDG_DATA_HOME": "/unused"}, ""); got != "/daemon/install/opencode.db" {
		t.Fatalf("got %q, want /daemon/install/opencode.db when the agent env does not override PATH", got)
	}

	// An explicitly empty agent PATH unsets it: the daemon's binary must NOT
	// run; resolution falls back to the XDG layout under the agent env.
	if got := ResolveOpencodeDBPath(context.Background(), map[string]string{
		"PATH": "",
		"HOME": "/agent/home",
	}, ""); got != filepath.Join("/agent/home", ".local", "share", "opencode", "opencode.db") {
		t.Fatalf("got %q, want the XDG fallback when the agent env unsets PATH", got)
	}
}

// TestResolveOpencodeDBPathRelativePATHResolvesAgainstLaunchCwd proves that a
// relative PATH entry in the agent's launch environment resolves against the
// agent's launch cwd (tmux new-window -c <cwd> starts the agent there), never
// against the daemon's own working directory, and that the resolution cache
// keys such lookups by cwd so two worktrees with the same overlay env do not
// share one entry. Uses the real opencodeDBPathCommand (no stub hook).
func TestResolveOpencodeDBPathRelativePATHResolvesAgainstLaunchCwd(t *testing.T) {
	// Cannot run in parallel: mutates process env, process cwd, and the
	// resolution cache.

	daemonDir := t.TempDir()
	agentA := t.TempDir()
	agentB := t.TempDir()
	for _, d := range []string{daemonDir, agentA, agentB} {
		if err := os.Mkdir(filepath.Join(d, "bin"), 0o755); err != nil {
			t.Fatalf("mkdir bin: %v", err)
		}
	}
	writeOpencodeStub(t, filepath.Join(daemonDir, "bin"), "/daemon/cwd/opencode.db")
	writeOpencodeStub(t, filepath.Join(agentA, "bin"), "/agent-a/opencode.db")
	writeOpencodeStub(t, filepath.Join(agentB, "bin"), "/agent-b/opencode.db")

	t.Setenv(OpencodeDBPathEnvVar, "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Chdir(daemonDir)
	resetOpencodeDBPathCache()
	t.Cleanup(resetOpencodeDBPathCache)

	env := map[string]string{"PATH": "bin"}
	if got := ResolveOpencodeDBPath(context.Background(), env, agentA); got != "/agent-a/opencode.db" {
		t.Fatalf("got %q, want /agent-a/opencode.db (relative PATH must resolve against the launch cwd, not the daemon cwd)", got)
	}
	// Same overlay env, different launch cwd: must re-resolve in the new
	// worktree, not reuse the cached agent-a path.
	if got := ResolveOpencodeDBPath(context.Background(), env, agentB); got != "/agent-b/opencode.db" {
		t.Fatalf("got %q, want /agent-b/opencode.db (cache must key relative-PATH lookups by cwd)", got)
	}
}

func TestResolveOpencodeDBPathExplicitEmptyEnvShadowsDaemon(t *testing.T) {
	// Cannot run in parallel: mutates process env and package-level hooks.
	// tmux passes overlay entries as explicit `-e KEY=` assignments, so an
	// empty value in the overlay means the variable is unset in the agent's
	// effective environment and the daemon's own value must not leak in.

	t.Setenv(OpencodeDBPathEnvVar, "")
	t.Setenv("XDG_DATA_HOME", "/daemon/xdg")
	stubOpencodeDBPathCommand(t, func(_ context.Context, _ []string, _ string) (string, error) {
		return "", errors.New("opencode not installed")
	})

	got := ResolveOpencodeDBPath(context.Background(), map[string]string{
		"XDG_DATA_HOME": "",
		"HOME":          "/agent/home",
	}, "")
	want := filepath.Join("/agent/home", ".local", "share", "opencode", "opencode.db")
	if got != want {
		t.Fatalf("got %q, want %q (daemon XDG_DATA_HOME must not shadow agent's explicit unset)", got, want)
	}

	// An explicitly empty agent HOME must likewise not fall back to the
	// daemon's home directory.
	if got := ResolveOpencodeDBPath(context.Background(), map[string]string{
		"XDG_DATA_HOME": "",
		"HOME":          "",
	}, ""); got != "" {
		t.Fatalf("got %q, want empty when the agent env unsets both XDG_DATA_HOME and HOME", got)
	}
}

func TestResolveOpencodeDBPathExplicitEmptyOverrideShadowsDaemonOverride(t *testing.T) {
	// Cannot run in parallel: mutates process env and package-level hooks.

	t.Setenv(OpencodeDBPathEnvVar, "/daemon/override.db")
	t.Setenv("XDG_DATA_HOME", "")
	stubOpencodeDBPathCommand(t, func(_ context.Context, _ []string, _ string) (string, error) {
		return "", errors.New("opencode not installed")
	})

	got := ResolveOpencodeDBPath(context.Background(), map[string]string{
		OpencodeDBPathEnvVar: "",
		"HOME":               "/agent/home",
	}, "")
	want := filepath.Join("/agent/home", ".local", "share", "opencode", "opencode.db")
	if got != want {
		t.Fatalf("got %q, want %q (daemon %s must not apply when the agent env unsets it)", got, want, OpencodeDBPathEnvVar)
	}
}

// --- Sentinel / resolved format round-trips ---

func TestOpencodeSentinelV2RoundTripWithSeparatorsAndColons(t *testing.T) {
	t.Parallel()

	meta := OpencodeCaptureMeta{
		CorrelationID: "orcha-abc:def",
		Cwd:           "/work/we:ird/dir name",
		RealCwd:       "/private/work/we:ird/dir name",
		DBPath:        "/x:y/data/opencode.db",
		Model:         "llamacoder/qwen3-coder-next",
		BaselineMs:    1234567890123,
	}
	sentinel := OpencodeDBSentinelV2(meta)

	if !IsOpencodeDBPath(sentinel) {
		t.Fatalf("IsOpencodeDBPath(%q) = false", sentinel)
	}
	if !IsOpencodeDBSentinel(sentinel) {
		t.Fatalf("IsOpencodeDBSentinel(%q) = false", sentinel)
	}

	got, ok := ParseOpencodeCaptureMeta(sentinel)
	if !ok {
		t.Fatalf("ParseOpencodeCaptureMeta(%q) ok=false", sentinel)
	}
	meta.Version = 2
	if got != meta {
		t.Fatalf("meta round-trip mismatch:\n got %+v\nwant %+v", got, meta)
	}
}

func TestParseOpencodeCaptureMetaLegacySentinel(t *testing.T) {
	t.Parallel()

	baseline := time.Now()
	sentinel := OpencodeDBSentinel("/work/orcha", baseline)
	meta, ok := ParseOpencodeCaptureMeta(sentinel)
	if !ok {
		t.Fatalf("legacy sentinel not parsed: %q", sentinel)
	}
	if meta.Version != 1 || meta.Cwd != "/work/orcha" || meta.BaselineMs != baseline.UnixMilli() {
		t.Fatalf("legacy meta = %+v", meta)
	}
	if meta.CorrelationID != "" || meta.DBPath != "" {
		t.Fatalf("legacy meta carries fields it cannot know: %+v", meta)
	}
}

func TestOpencodeResolvedSessionPathRoundTrip(t *testing.T) {
	t.Parallel()

	path := OpencodeResolvedSessionPath("ses_v2", "/custom/opencode.db")
	if !IsOpencodeDBPath(path) {
		t.Fatalf("IsOpencodeDBPath(%q) = false", path)
	}
	if IsOpencodeDBSentinel(path) {
		t.Fatalf("resolved path misdetected as sentinel: %q", path)
	}
	id, dbPath, ok := ParseOpencodeResolvedSessionPath(path)
	if !ok || id != "ses_v2" || dbPath != "/custom/opencode.db" {
		t.Fatalf("v2 resolved parse = (%q, %q, %v)", id, dbPath, ok)
	}

	// Legacy resolved form: session ID only, empty DB path.
	id, dbPath, ok = ParseOpencodeResolvedSessionPath(opencodeSessionPrefix + "ses_v1")
	if !ok || id != "ses_v1" || dbPath != "" {
		t.Fatalf("v1 resolved parse = (%q, %q, %v)", id, dbPath, ok)
	}

	if _, _, ok := ParseOpencodeResolvedSessionPath("/some/file.jsonl"); ok {
		t.Fatal("non-opencode path parsed as resolved")
	}
}

// --- Correlation-ID discovery and binding ---

// registerV2Capture registers a capture with a v2 sentinel and returns its row.
func registerV2Capture(t *testing.T, store *Store, windowID, cardID string, meta OpencodeCaptureMeta) Capture {
	t.Helper()
	ctx := context.Background()
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, windowID, cardID, OpencodeDBSentinelV2(meta)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	c, err := store.GetCapture(ctx, windowID)
	if err != nil {
		t.Fatalf("GetCapture: %v", err)
	}
	return c
}

// TestDrainOpencodeDBV2BindsEachCaptureToItsOwnCorrelationID covers two
// concurrent sessions in ONE cwd: each capture binds the session carrying its
// own correlation ID, never the earliest in the directory. The DB path comes
// from the sentinel metadata — no daemon-local override is set.
func TestDrainOpencodeDBV2BindsEachCaptureToItsOwnCorrelationID(t *testing.T) {
	// Cannot run in parallel: depends on opencodeDBOverride being unset.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()

	baseline := time.Now()
	ms := baseline.UnixMilli()
	cwd := "/work/shared"
	// The session for capture B was created FIRST: earliest-in-cwd selection
	// would bind capture A to it.
	insertSessionTitled(t, odb, "ses_b", cwd, "corr-b", ms+10)
	insertSessionTitled(t, odb, "ses_a", cwd, "corr-a", ms+20)

	insertMessage(t, odb, "msg_a", "ses_a", "user", ms+30)
	insertPart(t, odb, "prt_a", "msg_a", "ses_a", `{"type":"text","text":"for capture A"}`, ms+31)
	insertMessage(t, odb, "msg_b", "ses_b", "user", ms+30)
	insertPart(t, odb, "prt_b", "msg_b", "ses_b", `{"type":"text","text":"for capture B"}`, ms+31)

	metaA := OpencodeCaptureMeta{CorrelationID: "corr-a", Cwd: cwd, DBPath: dbPath, BaselineMs: ms}
	metaB := OpencodeCaptureMeta{CorrelationID: "corr-b", Cwd: cwd, DBPath: dbPath, BaselineMs: ms}
	capA := registerV2Capture(t, store, "@corrA", "orcha-corr-a", metaA)
	capB := registerV2Capture(t, store, "@corrB", "orcha-corr-b", metaB)

	ctx := context.Background()
	if err := DrainOpencodeDB(ctx, store, capA); err != nil {
		t.Fatalf("drain A: %v", err)
	}
	if err := DrainOpencodeDB(ctx, store, capB); err != nil {
		t.Fatalf("drain B: %v", err)
	}

	gotA, _ := store.GetCapture(ctx, "@corrA")
	idA, dbA, ok := ParseOpencodeResolvedSessionPath(gotA.LogfilePath)
	if !ok || idA != "ses_a" || dbA != dbPath {
		t.Fatalf("capture A resolved to (%q, %q, %v), want (ses_a, %q)", idA, dbA, ok, dbPath)
	}
	gotB, _ := store.GetCapture(ctx, "@corrB")
	if idB, _, _ := ParseOpencodeResolvedSessionPath(gotB.LogfilePath); idB != "ses_b" {
		t.Fatalf("capture B resolved to %q, want ses_b", idB)
	}

	convA, _ := store.GetConversation(ctx, "orcha-corr-a")
	if !strings.Contains(convA.RawHistory, "for capture A") || strings.Contains(convA.RawHistory, "for capture B") {
		t.Fatalf("capture A ingested wrong session content: %q", convA.RawHistory)
	}
}

func TestDrainOpencodeDBRejectsStaleAndWrongCwdSessionsWithSameTitle(t *testing.T) {
	// Cannot run in parallel: depends on opencodeDBOverride being unset.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()

	ms := time.Now().UnixMilli()
	cwd := "/work/stale"
	// Same correlation title, but created BEFORE the baseline (a leftover from
	// an earlier daemon run) and one in a different cwd.
	insertSessionTitled(t, odb, "ses_stale", cwd, "corr-x", ms-60_000)
	insertSessionTitled(t, odb, "ses_elsewhere", "/work/other", "corr-x", ms+10)

	meta := OpencodeCaptureMeta{CorrelationID: "corr-x", Cwd: cwd, DBPath: dbPath, BaselineMs: ms}
	capX := registerV2Capture(t, store, "@stale", "orcha-stale", meta)

	ctx := context.Background()
	err = DrainOpencodeDB(ctx, store, capX)
	if err == nil {
		t.Fatal("expected validation diagnostic, got nil")
	}
	if !strings.Contains(err.Error(), "corr-x") {
		t.Fatalf("diagnostic should name the correlation ID: %v", err)
	}

	got, _ := store.GetCapture(ctx, "@stale")
	if !IsOpencodeDBSentinel(got.LogfilePath) {
		t.Fatalf("capture resolved despite invalid candidates: %q", got.LogfilePath)
	}
}

func TestDrainOpencodeDBAmbiguousTitleLeavesCaptureUnresolved(t *testing.T) {
	// Cannot run in parallel: depends on opencodeDBOverride being unset.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()

	ms := time.Now().UnixMilli()
	cwd := "/work/ambig"
	insertSessionTitled(t, odb, "ses_one", cwd, "corr-dup", ms+10)
	insertSessionTitled(t, odb, "ses_two", cwd, "corr-dup", ms+20)

	meta := OpencodeCaptureMeta{CorrelationID: "corr-dup", Cwd: cwd, DBPath: dbPath, BaselineMs: ms}
	capD := registerV2Capture(t, store, "@ambig", "orcha-ambig", meta)

	ctx := context.Background()
	err = DrainOpencodeDB(ctx, store, capD)
	if err == nil {
		t.Fatal("expected ambiguity diagnostic, got nil")
	}
	if !strings.Contains(err.Error(), "ses_one") || !strings.Contains(err.Error(), "ses_two") {
		t.Fatalf("diagnostic should name both candidates: %v", err)
	}
	got, _ := store.GetCapture(ctx, "@ambig")
	if !IsOpencodeDBSentinel(got.LogfilePath) {
		t.Fatalf("ambiguous capture was resolved: %q", got.LogfilePath)
	}
}

func TestDrainOpencodeDBDelayedDBCreationKeepsPolling(t *testing.T) {
	// Cannot run in parallel: depends on opencodeDBOverride being unset.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbDir := t.TempDir()
	dbPath := filepath.Join(dbDir, "late", "opencode.db")

	ms := time.Now().UnixMilli()
	cwd := "/work/late"
	meta := OpencodeCaptureMeta{CorrelationID: "corr-late", Cwd: cwd, DBPath: dbPath, BaselineMs: ms}
	capL := registerV2Capture(t, store, "@late", "orcha-late", meta)

	ctx := context.Background()
	// DB file does not exist yet: no error, no resolution.
	if err := DrainOpencodeDB(ctx, store, capL); err != nil {
		t.Fatalf("missing DB must not error: %v", err)
	}
	got, _ := store.GetCapture(ctx, "@late")
	if !IsOpencodeDBSentinel(got.LogfilePath) {
		t.Fatalf("capture resolved without a DB: %q", got.LogfilePath)
	}

	// The DB appears with the titled session; the next tick binds it.
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	odb, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open late db: %v", err)
	}
	defer odb.Close()
	if _, err := odb.Exec(`CREATE TABLE session (
		id TEXT PRIMARY KEY, project_id TEXT NOT NULL DEFAULT '', slug TEXT NOT NULL DEFAULT '',
		directory TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', version TEXT NOT NULL DEFAULT '',
		agent TEXT NOT NULL DEFAULT '', time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT NOT NULL, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);`); err != nil {
		t.Fatalf("late schema: %v", err)
	}
	insertSessionTitled(t, odb, "ses_late", cwd, "corr-late", ms+100)

	capL2, _ := store.GetCapture(ctx, "@late")
	if err := DrainOpencodeDB(ctx, store, capL2); err != nil {
		t.Fatalf("drain after DB creation: %v", err)
	}
	got2, _ := store.GetCapture(ctx, "@late")
	if id, _, _ := ParseOpencodeResolvedSessionPath(got2.LogfilePath); id != "ses_late" {
		t.Fatalf("capture did not bind after DB appeared: %q", got2.LogfilePath)
	}
}

func TestDrainOpencodeDBRestartResumesFromResolvedMetadata(t *testing.T) {
	// Cannot run in parallel: depends on opencodeDBOverride being unset.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()

	ms := time.Now().UnixMilli()
	insertSessionTitled(t, odb, "ses_resume", "/work/resume", "corr-r", ms+10)
	insertMessage(t, odb, "msg_r", "ses_resume", "user", ms+20)
	insertPart(t, odb, "prt_r", "msg_r", "ses_resume", `{"type":"text","text":"after restart"}`, ms+21)

	// Simulate a daemon restart: the capture row already holds a resolved v2
	// path (session + DB path) persisted by the previous process. No global
	// override or env var points at the DB.
	ctx := context.Background()
	cardID := "orcha-resume"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@resume", cardID,
		OpencodeResolvedSessionPath("ses_resume", dbPath)); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	capR, _ := store.GetCapture(ctx, "@resume")
	if err := DrainOpencodeDB(ctx, store, capR); err != nil {
		t.Fatalf("drain resolved-v2 capture: %v", err)
	}
	conv, _ := store.GetConversation(ctx, cardID)
	if !strings.Contains(conv.RawHistory, "USER: after restart") {
		t.Fatalf("resolved-v2 capture did not ingest: %q", conv.RawHistory)
	}
}

func TestDrainOpencodeDBSymlinkedCwdMatchesRealDirectory(t *testing.T) {
	// Cannot run in parallel: depends on opencodeDBOverride being unset.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()

	// The agent is launched via a symlinked worktree path, but opencode
	// records the resolved real path in session.directory.
	base := t.TempDir()
	realDir := filepath.Join(base, "real-worktree")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	linkDir := filepath.Join(base, "link-worktree")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	resolvedReal, err := filepath.EvalSymlinks(linkDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	ms := time.Now().UnixMilli()
	insertSessionTitled(t, odb, "ses_sym", resolvedReal, "corr-sym", ms+10)

	meta := OpencodeCaptureMeta{
		CorrelationID: "corr-sym",
		Cwd:           linkDir,
		RealCwd:       resolvedReal,
		DBPath:        dbPath,
		BaselineMs:    ms,
	}
	capS := registerV2Capture(t, store, "@sym", "orcha-sym", meta)

	ctx := context.Background()
	if err := DrainOpencodeDB(ctx, store, capS); err != nil {
		t.Fatalf("drain: %v", err)
	}
	got, _ := store.GetCapture(ctx, "@sym")
	if id, _, _ := ParseOpencodeResolvedSessionPath(got.LogfilePath); id != "ses_sym" {
		t.Fatalf("symlinked cwd did not bind: %q", got.LogfilePath)
	}
}

// --- Atomic claim ---

func TestClaimOpencodeSessionExactlyOneWinner(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	for _, w := range []string{"@w1", "@w2"} {
		if _, err := store.GetOrCreateConversation(ctx, "card-"+w, "t", "d"); err != nil {
			t.Fatalf("GetOrCreate: %v", err)
		}
		if err := store.RegisterCapture(ctx, w, "card-"+w,
			OpencodeDBSentinelV2(OpencodeCaptureMeta{CorrelationID: "c-" + w, Cwd: "/work", BaselineMs: 1})); err != nil {
			t.Fatalf("RegisterCapture: %v", err)
		}
	}

	resolved := OpencodeResolvedSessionPath("ses_race", "/db/opencode.db")
	claimed, err := store.ClaimOpencodeSession(ctx, "@w1", "ses_race", resolved)
	if err != nil || !claimed {
		t.Fatalf("first claim = (%v, %v), want (true, nil)", claimed, err)
	}
	claimed, err = store.ClaimOpencodeSession(ctx, "@w2", "ses_race", resolved)
	if err != nil {
		t.Fatalf("second claim error: %v", err)
	}
	if claimed {
		t.Fatal("second capture claimed an already-claimed session")
	}

	// The loser's capture row is untouched (still a sentinel).
	c2, _ := store.GetCapture(ctx, "@w2")
	if !IsOpencodeDBSentinel(c2.LogfilePath) {
		t.Fatalf("loser capture mutated: %q", c2.LogfilePath)
	}
}

func TestClaimOpencodeSessionConflictsWithLegacyResolvedFormat(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	// A capture resolved by a pre-upgrade daemon holds the v1 format.
	if _, err := store.GetOrCreateConversation(ctx, "card-old", "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@old", "card-old", opencodeSessionPrefix+"ses_shared"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	if _, err := store.GetOrCreateConversation(ctx, "card-new", "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@new", "card-new",
		OpencodeDBSentinelV2(OpencodeCaptureMeta{CorrelationID: "c", Cwd: "/work", BaselineMs: 1})); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	claimed, err := store.ClaimOpencodeSession(ctx, "@new", "ses_shared",
		OpencodeResolvedSessionPath("ses_shared", "/db/opencode.db"))
	if err != nil {
		t.Fatalf("claim error: %v", err)
	}
	if claimed {
		t.Fatal("v2 claim ignored an existing v1 binding for the same session")
	}
}

func TestDrainOpencodeDBSecondCaptureCannotBindClaimedSession(t *testing.T) {
	// Cannot run in parallel: depends on opencodeDBOverride being unset.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()

	ms := time.Now().UnixMilli()
	cwd := "/work/race"
	insertSessionTitled(t, odb, "ses_one_only", cwd, "corr-race", ms+10)

	// Two captures carry the SAME correlation ID (e.g. a duplicated spawn):
	// both discover the same session; only one may attach.
	meta := OpencodeCaptureMeta{CorrelationID: "corr-race", Cwd: cwd, DBPath: dbPath, BaselineMs: ms}
	capA := registerV2Capture(t, store, "@raceA", "orcha-race-a", meta)
	capB := registerV2Capture(t, store, "@raceB", "orcha-race-b", meta)

	ctx := context.Background()
	if err := DrainOpencodeDB(ctx, store, capA); err != nil {
		t.Fatalf("drain A: %v", err)
	}
	err = DrainOpencodeDB(ctx, store, capB)
	if err == nil {
		t.Fatal("second capture bound an already-claimed session")
	}
	if !strings.Contains(err.Error(), "already claimed") {
		t.Fatalf("unexpected diagnostic: %v", err)
	}
	gotB, _ := store.GetCapture(ctx, "@raceB")
	if !IsOpencodeDBSentinel(gotB.LogfilePath) {
		t.Fatalf("loser capture resolved anyway: %q", gotB.LogfilePath)
	}
}

// TestDrainOpencodeDBLegacyResolvedStillReadable: a capture resolved before
// the upgrade (v1 path, no embedded DB path) keeps draining via the
// daemon-local DB fallback.
func TestDrainOpencodeDBLegacyResolvedStillReadable(t *testing.T) {
	// Cannot run in parallel: mutates opencodeDBOverride.

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dbPath, odb := newOpencodeTestDB(t)
	defer odb.Close()
	withOpencodeDB(t, dbPath)

	ms := time.Now().UnixMilli()
	insertSession(t, odb, "ses_legacy", "/work/legacy", "1.14.48", ms+10)
	insertMessage(t, odb, "msg_l", "ses_legacy", "user", ms+20)
	insertPart(t, odb, "prt_l", "msg_l", "ses_legacy", `{"type":"text","text":"legacy content"}`, ms+21)

	ctx := context.Background()
	cardID := "orcha-legacy"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@legacy", cardID, opencodeSessionPrefix+"ses_legacy"); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	capL, _ := store.GetCapture(ctx, "@legacy")
	if err := DrainOpencodeDB(ctx, store, capL); err != nil {
		t.Fatalf("drain legacy resolved: %v", err)
	}
	conv, _ := store.GetConversation(ctx, cardID)
	if !strings.Contains(conv.RawHistory, "USER: legacy content") {
		t.Fatalf("legacy resolved capture did not ingest: %q", conv.RawHistory)
	}
}

func TestLatestResolvedOpencodeCaptureReturnsDecodedFields(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	cardID := "card-resolved"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	resolved := OpencodeResolvedSessionPathForCapture("ses_1", OpencodeCaptureMeta{
		DBPath:        "/db/opencode.db",
		CorrelationID: "corr-1",
		BaselineMs:    1234,
	})
	if err := store.RegisterCapture(ctx, "@w1", cardID, resolved); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}

	cap, found, err := store.LatestResolvedOpencodeCapture(ctx, cardID)
	if err != nil {
		t.Fatalf("LatestResolvedOpencodeCapture: %v", err)
	}
	if !found {
		t.Fatal("found = false, want true")
	}
	if cap.WindowID != "@w1" || cap.SessionID != "ses_1" || cap.DBPath != "/db/opencode.db" ||
		cap.CorrelationID != "corr-1" || cap.BaselineMs != 1234 {
		t.Fatalf("capture = %+v, unexpected", cap)
	}
}

func TestLatestResolvedOpencodeCaptureNotFoundCases(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	// No capture row at all.
	_, found, err := store.LatestResolvedOpencodeCapture(ctx, "card-none")
	if err != nil {
		t.Fatalf("LatestResolvedOpencodeCapture: %v", err)
	}
	if found {
		t.Fatal("found = true for a card with no capture, want false")
	}

	// Capture still an unresolved sentinel.
	cardID := "card-sentinel"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@w2", cardID,
		OpencodeDBSentinelV2(OpencodeCaptureMeta{CorrelationID: "c", Cwd: "/work", BaselineMs: 1})); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	_, found, err = store.LatestResolvedOpencodeCapture(ctx, cardID)
	if err != nil {
		t.Fatalf("LatestResolvedOpencodeCapture: %v", err)
	}
	if found {
		t.Fatal("found = true for an unresolved sentinel, want false")
	}
}

func TestTransferOpencodeCapturePreservesOffsetAndUpdatesBaseline(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	cardID := "card-transfer"
	if _, err := store.GetOrCreateConversation(ctx, cardID, "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	resolved := OpencodeResolvedSessionPathForCapture("ses_xfer", OpencodeCaptureMeta{
		DBPath:        "/db/opencode.db",
		CorrelationID: "corr-xfer",
		BaselineMs:    1,
	})
	if err := store.RegisterCapture(ctx, "@old", cardID, resolved); err != nil {
		t.Fatalf("RegisterCapture: %v", err)
	}
	if err := store.AdvanceOffset(ctx, "@old", 42); err != nil {
		t.Fatalf("AdvanceOffset: %v", err)
	}

	newBaseline := time.UnixMilli(99999)
	if err := store.TransferOpencodeCapture(ctx, "@old", "@new", newBaseline); err != nil {
		t.Fatalf("TransferOpencodeCapture: %v", err)
	}

	// Old window has no capture row.
	if _, err := store.GetCapture(ctx, "@old"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old capture err = %v, want sql.ErrNoRows", err)
	}

	newCap, err := store.GetCapture(ctx, "@new")
	if err != nil {
		t.Fatalf("GetCapture(@new): %v", err)
	}
	if newCap.ByteOffset != 42 {
		t.Fatalf("ByteOffset = %d, want 42 (preserved)", newCap.ByteOffset)
	}
	ref, ok := parseOpencodeResolvedRef(newCap.LogfilePath)
	if !ok {
		t.Fatalf("new capture logfile_path not a resolved ref: %q", newCap.LogfilePath)
	}
	if ref.SessionID != "ses_xfer" || ref.DBPath != "/db/opencode.db" || ref.CorrelationID != "corr-xfer" {
		t.Fatalf("ref = %+v, session/db/correlation must carry over unchanged", ref)
	}
	if ref.BaselineMs != newBaseline.UnixMilli() {
		t.Fatalf("BaselineMs = %d, want %d", ref.BaselineMs, newBaseline.UnixMilli())
	}

	// A third window trying to claim the same session still sees it held.
	if _, err := store.GetOrCreateConversation(ctx, "card-third", "t", "d"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := store.RegisterCapture(ctx, "@third", "card-third",
		OpencodeDBSentinelV2(OpencodeCaptureMeta{CorrelationID: "c-third", Cwd: "/work", BaselineMs: 1})); err != nil {
		t.Fatalf("RegisterCapture(@third): %v", err)
	}
	claimed, err := store.ClaimOpencodeSession(ctx, "@third", "ses_xfer",
		OpencodeResolvedSessionPath("ses_xfer", "/db/opencode.db"))
	if err != nil {
		t.Fatalf("ClaimOpencodeSession: %v", err)
	}
	if claimed {
		t.Fatal("third window claimed a session already held by the transferred capture")
	}
}
