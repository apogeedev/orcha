package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Versioned OpenCode capture formats. The v1 formats (opencodeDBSentinelPrefix,
// opencodeSessionPrefix in opencode_sqlite.go) remain readable so captures
// registered before an orcha upgrade keep draining; new registrations always
// write v2.
const (
	opencodeDBSentinelV2Prefix = "opencode-sqlite-v2:"
	opencodeSessionV2Prefix    = "opencode-session-v2:"
)

// OpencodeDBPathEnvVar is the supported override for the OpenCode database
// location. When set (in the agent's launch env or the daemon's own
// environment) it wins over `opencode db path` and the XDG fallback, letting
// hermetic shell smokes redirect the DB without touching unexported state.
const OpencodeDBPathEnvVar = "ORCHA_OPENCODE_DB_PATH"

// OpencodeCaptureMeta is the structured metadata a v2 OpenCode capture
// sentinel carries from spawn time to session resolution. All fields are
// sampled BEFORE tmux new-window so resolution never depends on the daemon's
// own environment at ingest time.
type OpencodeCaptureMeta struct {
	// Version is the sentinel format version (2 for sentinels produced by
	// OpencodeDBSentinelV2, 1 for legacy sentinels re-read as meta).
	Version int `json:"v"`
	// CorrelationID is the opaque ID used as the OpenCode session title; when
	// non-empty it is the primary session-binding key.
	CorrelationID string `json:"correlationID,omitempty"`
	// Cwd is the worktree directory the agent was launched in, as passed to
	// tmux new-window -c.
	Cwd string `json:"cwd"`
	// RealCwd is Cwd with symlinks resolved at spawn time, when it differs.
	RealCwd string `json:"realCwd,omitempty"`
	// DBPath is the OpenCode database resolved under the agent's effective
	// launch environment. Empty means "fall back to the daemon-local default"
	// (legacy sentinels only).
	DBPath string `json:"dbPath,omitempty"`
	// Model records the provider/model identity the agent was launched with,
	// for diagnostics.
	Model string `json:"model,omitempty"`
	// BaselineMs is the pre-spawn baseline in Unix milliseconds; sessions
	// created before it are never candidates.
	BaselineMs int64 `json:"baselineMs"`
}

// OpencodeDBSentinelV2 encodes meta as the versioned capture sentinel stored
// in capture_state.logfile_path until the session is resolved. JSON encoding
// keeps paths containing ':' or separators unambiguous, which the positional
// v1 format could not guarantee.
func OpencodeDBSentinelV2(meta OpencodeCaptureMeta) string {
	meta.Version = 2
	b, _ := json.Marshal(meta)
	return opencodeDBSentinelV2Prefix + string(b)
}

// ParseOpencodeCaptureMeta decodes a v2 sentinel, or lifts a legacy v1
// sentinel into the meta form (cwd + baseline only). Returns ok=false for
// resolved paths and non-OpenCode paths.
func ParseOpencodeCaptureMeta(s string) (OpencodeCaptureMeta, bool) {
	if strings.HasPrefix(s, opencodeDBSentinelV2Prefix) {
		var m OpencodeCaptureMeta
		if err := json.Unmarshal([]byte(strings.TrimPrefix(s, opencodeDBSentinelV2Prefix)), &m); err != nil {
			return OpencodeCaptureMeta{}, false
		}
		if m.Cwd == "" {
			return OpencodeCaptureMeta{}, false
		}
		return m, true
	}
	if cwd, baseline, ok := ParseOpencodeDBSentinel(s); ok {
		return OpencodeCaptureMeta{Version: 1, Cwd: cwd, BaselineMs: baseline.UnixMilli()}, true
	}
	return OpencodeCaptureMeta{}, false
}

// IsOpencodeDBSentinel reports whether path is an UNRESOLVED OpenCode capture
// sentinel (v1 or v2). Cleanup paths use this to delete a capture without
// draining it: draining an unresolved sentinel is the discovery step that
// could claim an unrelated session.
func IsOpencodeDBSentinel(path string) bool {
	return strings.HasPrefix(path, opencodeDBSentinelPrefix) ||
		strings.HasPrefix(path, opencodeDBSentinelV2Prefix)
}

// opencodeResolvedRef is the JSON payload of a v2 resolved capture path. It
// carries the DB path alongside the session ID so ingest ticks never
// rediscover the database from the daemon's home directory.
type opencodeResolvedRef struct {
	Version       int    `json:"v"`
	SessionID     string `json:"sessionID"`
	DBPath        string `json:"dbPath,omitempty"`
	CorrelationID string `json:"correlationID,omitempty"`
	BaselineMs    int64  `json:"baselineMs,omitempty"`
}

// OpencodeResolvedSessionPath encodes a resolved session binding in the v2
// format.
func OpencodeResolvedSessionPath(sessionID, dbPath string) string {
	b, _ := json.Marshal(opencodeResolvedRef{Version: 2, SessionID: sessionID, DBPath: dbPath})
	return opencodeSessionV2Prefix + string(b)
}

// OpencodeResolvedSessionPathForCapture carries the launch metadata needed by
// readiness verification forward when a sentinel is atomically claimed. This
// keeps the verifier pinned to the claimed session instead of rediscovering a
// session by title after the capture has resolved.
func OpencodeResolvedSessionPathForCapture(sessionID string, meta OpencodeCaptureMeta) string {
	b, _ := json.Marshal(opencodeResolvedRef{
		Version:       2,
		SessionID:     sessionID,
		DBPath:        meta.DBPath,
		CorrelationID: meta.CorrelationID,
		BaselineMs:    meta.BaselineMs,
	})
	return opencodeSessionV2Prefix + string(b)
}

// ParseOpencodeResolvedSessionPath decodes a resolved capture path in either
// the v2 or the legacy v1 format. dbPath is empty for v1 paths (callers fall
// back to the daemon-local default).
func ParseOpencodeResolvedSessionPath(s string) (sessionID, dbPath string, ok bool) {
	ref, ok := parseOpencodeResolvedRef(s)
	return ref.SessionID, ref.DBPath, ok
}

// parseOpencodeResolvedRef decodes a resolved capture reference including its
// optional launch metadata. v1 references intentionally have no metadata.
func parseOpencodeResolvedRef(s string) (opencodeResolvedRef, bool) {
	if strings.HasPrefix(s, opencodeSessionV2Prefix) {
		var ref opencodeResolvedRef
		if err := json.Unmarshal([]byte(strings.TrimPrefix(s, opencodeSessionV2Prefix)), &ref); err != nil {
			return opencodeResolvedRef{}, false
		}
		if ref.SessionID == "" {
			return opencodeResolvedRef{}, false
		}
		return ref, true
	}
	if strings.HasPrefix(s, opencodeSessionPrefix) {
		id := strings.TrimPrefix(s, opencodeSessionPrefix)
		if id == "" {
			return opencodeResolvedRef{}, false
		}
		return opencodeResolvedRef{SessionID: id}, true
	}
	return opencodeResolvedRef{}, false
}

// opencodeDBPathCommand runs `opencode db path` under the given environment
// and launch cwd, and returns the reported path. Overridable so tests never
// exec the real binary.
var opencodeDBPathCommand = func(ctx context.Context, environ []string, cwd string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Resolve the binary under the effective PATH, not the daemon's process
	// PATH: an agent launch env that overrides PATH may point at a different
	// OpenCode install than the one the daemon would find, and tmux launches
	// the agent's copy. Relative PATH entries resolve against the agent's
	// launch cwd (tmux new-window -c <cwd>), not the daemon's working
	// directory.
	bin, err := lookPathInEnviron("opencode", environ, cwd)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, bin, "db", "path")
	cmd.Env = environ
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// environValue returns the value of key in an exec-style KEY=VALUE environ.
// Later entries win, matching how the OS resolves duplicate entries produced
// by opencodeEffectiveEnviron's overlay-by-append.
func environValue(environ []string, key string) string {
	val := ""
	prefix := key + "="
	for _, kv := range environ {
		if strings.HasPrefix(kv, prefix) {
			val = kv[len(prefix):]
		}
	}
	return val
}

// lookPathInEnviron finds an executable named file in the PATH carried by
// environ, mirroring exec.LookPath but under the effective environment
// instead of the daemon's own. Empty PATH elements are skipped rather than
// treated as ".", so an overlay that unsets PATH resolves nothing. Relative
// PATH entries are resolved against cwd (the directory the agent process
// starts in), never against the daemon's working directory; the returned
// path is absolute for such entries so the caller can exec it from anywhere.
func lookPathInEnviron(file string, environ []string, cwd string) (string, error) {
	for _, dir := range filepath.SplitList(environValue(environ, "PATH")) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) && cwd != "" {
			dir = filepath.Join(cwd, dir)
		}
		p := filepath.Join(dir, file)
		info, err := os.Stat(p)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			continue
		}
		return p, nil
	}
	return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
}

// opencodePathHasRelativeEntries reports whether the PATH carried by an
// exec-style environ contains any non-empty relative entry (one that resolves
// against the launch cwd).
func opencodePathHasRelativeEntries(environ []string) bool {
	for _, dir := range filepath.SplitList(environValue(environ, "PATH")) {
		if dir != "" && !filepath.IsAbs(dir) {
			return true
		}
	}
	return false
}

var (
	opencodeDBPathCacheMu sync.Mutex
	opencodeDBPathCache   = map[string]string{}
)

// ResolveOpencodeDBPath resolves the OpenCode database path under the
// effective environment an agent is launched with: the daemon's environment
// overlaid with env, in the launch cwd (the directory tmux new-window -c
// starts the agent in). Resolution order:
//
//  1. ORCHA_OPENCODE_DB_PATH in env, then the in-process test override, then
//     the daemon's own ORCHA_OPENCODE_DB_PATH;
//  2. `opencode db path` executed under the effective environment (cached per
//     overlay env so repeated spawns of the same agent config do not re-exec;
//     the cache key includes cwd whenever the effective PATH carries relative
//     entries, since those resolve to a different binary per worktree);
//  3. the XDG computation OpenCode itself uses:
//     ${XDG_DATA_HOME:-$HOME/.local/share}/opencode/opencode.db, with env
//     values winning over the daemon's.
//
// The result is carried in the capture sentinel/resolved metadata, which is
// what ingest ticks consume — they never call this again for a live capture.
func ResolveOpencodeDBPath(ctx context.Context, env map[string]string, cwd string) string {
	// Presence, not non-emptiness: tmux passes overlay entries as explicit
	// `-e KEY=` assignments, so an empty overlay value means "unset in the
	// agent's effective environment" and must shadow the daemon's own value.
	if p, ok := env[OpencodeDBPathEnvVar]; ok {
		if p != "" {
			return p
		}
	} else {
		if opencodeDBOverride != "" {
			return opencodeDBOverride
		}
		if p := os.Getenv(OpencodeDBPathEnvVar); p != "" {
			return p
		}
	}

	environ := opencodeEffectiveEnviron(env)
	key := opencodeEnvCacheKey(env)
	if opencodePathHasRelativeEntries(environ) {
		// A relative PATH entry resolves to a different binary per launch
		// directory, so the same overlay env is not one cache entry across
		// worktrees.
		key += "\x00cwd=" + cwd
	}
	opencodeDBPathCacheMu.Lock()
	cached, ok := opencodeDBPathCache[key]
	opencodeDBPathCacheMu.Unlock()
	if ok {
		return cached
	}

	if p, err := opencodeDBPathCommand(ctx, environ, cwd); err == nil && p != "" {
		opencodeDBPathCacheMu.Lock()
		opencodeDBPathCache[key] = p
		opencodeDBPathCacheMu.Unlock()
		return p
	}
	// Command unavailable or failed: fall back to the documented XDG layout.
	// Not cached, so a transient failure does not stick for the daemon's
	// lifetime.
	return opencodeDBPathFallback(env)
}

// opencodeDBPathFallback computes the default OpenCode DB location from the
// effective environment without executing the CLI.
func opencodeDBPathFallback(env map[string]string) string {
	// An overlay key that is present but empty is an explicit unset (tmux
	// spawns agents with `-e KEY=`), so it must not fall back to the daemon's
	// value for the same variable.
	xdg, ok := env["XDG_DATA_HOME"]
	if !ok {
		xdg = os.Getenv("XDG_DATA_HOME")
	}
	if xdg != "" {
		return filepath.Join(xdg, "opencode", "opencode.db")
	}
	home, ok := env["HOME"]
	if !ok {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

// opencodeEnvCacheKey serialises the overlay env deterministically. The
// daemon's own environment is constant for its lifetime, so the overlay alone
// identifies the effective environment.
func opencodeEnvCacheKey(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(env[k])
		sb.WriteByte('\x00')
	}
	return sb.String()
}

// opencodeEffectiveEnviron overlays env onto the daemon's environment in
// exec-compatible KEY=VALUE form (later entries win).
func opencodeEffectiveEnviron(env map[string]string) []string {
	environ := os.Environ()
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		environ = append(environ, k+"="+env[k])
	}
	return environ
}

// discoverOpencodeSessionFromMeta finds the session a capture sentinel binds
// to. With a correlation ID the exact title match is the selector and
// cwd/creation-time are validators; without one (legacy sentinels) the
// directory+baseline match must be unique. It never picks an arbitrary first
// candidate:
//
//   - zero candidates: ("", nil) — the session does not exist yet, keep polling;
//   - exactly one valid candidate: its ID;
//   - anything else: an error describing the ambiguity, leaving the capture
//     unresolved (the ingester logs the diagnostic and retries next tick).
func discoverOpencodeSessionFromMeta(ctx context.Context, dbPath string, meta OpencodeCaptureMeta) (string, error) {
	db, err := opencodeOpenDB(dbPath)
	if err != nil {
		return "", err
	}
	if db == nil {
		return "", nil // DB file does not exist yet
	}
	defer db.Close()

	type candidate struct {
		id          string
		directory   string
		timeCreated int64
	}
	collect := func(rows *sql.Rows, qErr error) ([]candidate, error) {
		if qErr != nil {
			return nil, fmt.Errorf("conversation/opencode: discover session: %w", qErr)
		}
		defer rows.Close()
		var out []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.id, &c.directory, &c.timeCreated); err != nil {
				return nil, fmt.Errorf("conversation/opencode: discover session scan: %w", err)
			}
			out = append(out, c)
		}
		return out, rows.Err()
	}

	wantDirs := opencodeWantedDirs(meta)

	if meta.CorrelationID != "" {
		candidates, err := collect(db.QueryContext(ctx,
			`SELECT id, directory, time_created FROM session WHERE title = ?`,
			meta.CorrelationID))
		if err != nil {
			return "", err
		}
		if len(candidates) == 0 {
			return "", nil
		}
		var valid, rejected []string
		for _, c := range candidates {
			if c.timeCreated >= meta.BaselineMs && opencodeDirMatches(c.directory, wantDirs) {
				valid = append(valid, c.id)
			} else {
				rejected = append(rejected, c.id)
			}
		}
		switch len(valid) {
		case 1:
			return valid[0], nil
		case 0:
			return "", fmt.Errorf("conversation/opencode: correlation ID %q matched only sessions %v that fail cwd/creation-time validation (cwd=%q baseline=%d); leaving capture unresolved",
				meta.CorrelationID, rejected, meta.Cwd, meta.BaselineMs)
		default:
			return "", fmt.Errorf("conversation/opencode: correlation ID %q ambiguously matches sessions %v; leaving capture unresolved",
				meta.CorrelationID, valid)
		}
	}

	// Legacy sentinel: no correlation ID to select by. The directory+baseline
	// match must be unique; multiple matches are ambiguous rather than
	// first-come-first-bound.
	candidates, err := collect(db.QueryContext(ctx,
		`SELECT id, directory, time_created FROM session WHERE time_created >= ?`,
		meta.BaselineMs))
	if err != nil {
		return "", err
	}
	var valid []string
	for _, c := range candidates {
		if opencodeDirMatches(c.directory, wantDirs) {
			valid = append(valid, c.id)
		}
	}
	switch len(valid) {
	case 0:
		return "", nil
	case 1:
		return valid[0], nil
	default:
		return "", fmt.Errorf("conversation/opencode: %d sessions %v in %q created at or after baseline %d; cannot bind without a correlation ID, leaving capture unresolved",
			len(valid), valid, meta.Cwd, meta.BaselineMs)
	}
}

// opencodeWantedDirs returns the set of acceptable session directories for a
// capture: the launch cwd, its spawn-time symlink resolution, and its
// current symlink resolution (covering legacy sentinels that carry no
// RealCwd).
func opencodeWantedDirs(meta OpencodeCaptureMeta) map[string]bool {
	want := map[string]bool{filepath.Clean(meta.Cwd): true}
	if meta.RealCwd != "" {
		want[filepath.Clean(meta.RealCwd)] = true
	}
	if real, err := filepath.EvalSymlinks(filepath.Clean(meta.Cwd)); err == nil {
		want[filepath.Clean(real)] = true
	}
	return want
}

// opencodeDirMatches reports whether a session's recorded directory refers to
// one of the wanted directories, comparing both the literal and
// symlink-resolved forms.
func opencodeDirMatches(dir string, want map[string]bool) bool {
	cleaned := filepath.Clean(dir)
	if want[cleaned] {
		return true
	}
	if real, err := filepath.EvalSymlinks(cleaned); err == nil && want[filepath.Clean(real)] {
		return true
	}
	return false
}

// OpencodeResolvedCapture is the decoded form of a resolved OpenCode capture
// reference, as returned by LatestResolvedOpencodeCapture.
type OpencodeResolvedCapture struct {
	WindowID      string
	SessionID     string
	DBPath        string
	CorrelationID string
	BaselineMs    int64
}

// LatestResolvedOpencodeCapture returns the most recent capture row for
// cardID whose logfile_path is a RESOLVED OpenCode session reference, decoded
// into its parts. Reports found=false (not an error) when the card has no
// capture row, or its most recent capture is still an unresolved sentinel
// (see IsOpencodeDBSentinel): draining an unresolved sentinel is the
// discovery step that could claim an unrelated session, so callers must not
// treat that as a session to continue.
func (s *Store) LatestResolvedOpencodeCapture(ctx context.Context, cardID string) (OpencodeResolvedCapture, bool, error) {
	var windowID, logfilePath string
	err := s.db.QueryRowContext(ctx,
		`SELECT window_id, logfile_path FROM capture_state
		 WHERE card_id = ? ORDER BY started_at DESC LIMIT 1`, cardID).Scan(&windowID, &logfilePath)
	if errors.Is(err, sql.ErrNoRows) {
		return OpencodeResolvedCapture{}, false, nil
	}
	if err != nil {
		return OpencodeResolvedCapture{}, false, fmt.Errorf("conversation: LatestResolvedOpencodeCapture: %w", err)
	}
	ref, ok := parseOpencodeResolvedRef(logfilePath)
	if !ok {
		return OpencodeResolvedCapture{}, false, nil
	}
	return OpencodeResolvedCapture{
		WindowID:      windowID,
		SessionID:     ref.SessionID,
		DBPath:        ref.DBPath,
		CorrelationID: ref.CorrelationID,
		BaselineMs:    ref.BaselineMs,
	}, true, nil
}

// TransferOpencodeCapture moves a resolved OpenCode capture row from
// oldWindowID to newWindowID in a single transaction, so the ingest cursor
// and the session claim survive as a unit — there is never a moment with
// zero or two captures holding the session. byte_offset is carried over
// unchanged: for OpenCode captures it is the part.rowid ingest cursor, not a
// byte count, and resetting it would re-ingest the whole session. Only
// baselineMs in the resolved reference is rewritten to newBaseline;
// sessionID, dbPath and correlationID are carried over unchanged.
func (s *Store) TransferOpencodeCapture(ctx context.Context, oldWindowID, newWindowID string, newBaseline time.Time) error {
	if oldWindowID == "" {
		return errors.New("conversation: oldWindowID is empty")
	}
	if newWindowID == "" {
		return errors.New("conversation: newWindowID is empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var cardID, logfilePath string
	var byteOffset int64
	err = tx.QueryRowContext(ctx,
		`SELECT card_id, logfile_path, byte_offset FROM capture_state WHERE window_id = ?`,
		oldWindowID).Scan(&cardID, &logfilePath, &byteOffset)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("conversation: TransferOpencodeCapture: no capture for window_id=%q", oldWindowID)
	}
	if err != nil {
		return fmt.Errorf("conversation: TransferOpencodeCapture lookup: %w", err)
	}

	ref, ok := parseOpencodeResolvedRef(logfilePath)
	if !ok {
		return fmt.Errorf("conversation: TransferOpencodeCapture: capture for window_id=%q is not a resolved OpenCode reference", oldWindowID)
	}
	ref.Version = 2
	ref.BaselineMs = newBaseline.UnixMilli()
	b, err := json.Marshal(ref)
	if err != nil {
		return fmt.Errorf("conversation: TransferOpencodeCapture marshal: %w", err)
	}
	newLogfilePath := opencodeSessionV2Prefix + string(b)

	if _, err := tx.ExecContext(ctx, `DELETE FROM capture_state WHERE window_id = ?`, oldWindowID); err != nil {
		return fmt.Errorf("conversation: TransferOpencodeCapture delete old: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO capture_state
		(window_id, card_id, logfile_path, byte_offset, started_at)
		VALUES (?, ?, ?, ?, ?)`,
		newWindowID, cardID, newLogfilePath, byteOffset, time.Now().UTC()); err != nil {
		return fmt.Errorf("conversation: TransferOpencodeCapture insert new: %w", err)
	}

	return tx.Commit()
}

// ClaimOpencodeSession atomically binds a discovered OpenCode session to the
// capture for windowID by writing resolvedPath into capture_state, unless any
// OTHER capture row (v1 or v2 resolved format) already claims the same
// session ID. The claim is a single SQL statement, so two captures racing for
// one session serialize inside SQLite and exactly one wins; being persisted
// in capture_state, it also survives a daemon restart.
//
// Returns claimed=false (with nil error) when another capture already holds
// the session.
func (s *Store) ClaimOpencodeSession(ctx context.Context, windowID, sessionID, resolvedPath string) (bool, error) {
	if windowID == "" {
		return false, errors.New("conversation: windowID is empty")
	}
	if sessionID == "" {
		return false, errors.New("conversation: sessionID is empty")
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE capture_state SET logfile_path = ?, byte_offset = 0
		WHERE window_id = ?
		  AND NOT EXISTS (
		    SELECT 1 FROM capture_state other
		    WHERE other.window_id <> capture_state.window_id
		      AND (other.logfile_path = ?
		           OR (other.logfile_path LIKE ?
		               AND json_extract(substr(other.logfile_path, ?), '$.sessionID') = ?))
		  )`,
		resolvedPath, windowID,
		opencodeSessionPrefix+sessionID,
		opencodeSessionV2Prefix+"%", len(opencodeSessionV2Prefix)+1, sessionID)
	if err != nil {
		return false, fmt.Errorf("conversation: claim opencode session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	// Zero rows: either the capture row is gone or another capture holds the
	// session. Distinguish so callers get a real error for the former.
	if _, err := s.GetCapture(ctx, windowID); errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("conversation: ClaimOpencodeSession: no capture for window_id=%q", windowID)
	} else if err != nil {
		return false, err
	}
	return false, nil
}
