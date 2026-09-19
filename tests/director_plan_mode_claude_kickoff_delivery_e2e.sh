#!/usr/bin/env bash
# Director plan-mode claude kickoff delivery e2e test (bdd orcha-djytio).
#
# WHY this test exists: orcha-kksaob fixed a destructive false negative where
# a successfully submitted Claude director kickoff was misclassified as
# undelivered by the tmux pane scraper — the pane's rendering of Claude Code
# 2.1.251's TUI confused the delivery-verification loop, which retried Enter
# up to four times, then reported HTTP 500 ("prompt still in input after 4
# attempts") and killed both the tmux window and the director-session record,
# even though Claude's own transcript already held the matching user turn
# roughly 500ms before orcha tore the session down. Unit tests alone cannot
# catch the next such regression, because the failure only appeared against a
# real Claude Code build whose TUI rendering had changed. This script is the
# end-to-end signal that the real stack — daemon, tmux pane, a live `claude`
# process — actually delivers a plan-mode kickoff prompt without that false
# negative, for both a short inline prompt and one over
# inlinePromptThreshold (2048 bytes, internal/tmux/io.go) so the two
# structurally different SendPrompt/SendPromptVerified branches (direct
# send-keys vs. load-buffer + folded bracketed paste) are both covered.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with a claude-director agent configured
#      with permission-mode: auto, so a plan-mode session launches the real
#      `claude` binary with --permission-mode plan (deterministic plan-mode
#      entry — no BTab-loop timing to race, matching
#      tests/director_plan_approval_dashboard_e2e.sh's rationale).
#   2. For each of a short prompt ("test") and a prompt comfortably over
#      inlinePromptThreshold: POST /api/director/sessions with
#      plan_mode:true, the same route the dashboard uses, which synchronously
#      spawns the tmux window and delivers the kickoff through the exact
#      tmux.SendPromptVerified path orcha-kksaob fixed.
#   3. Assert: the HTTP response is 201; the returned director-session record
#      has status "active" (never "closed" — closing it is exactly what the
#      pre-fix code did on the false-negative path); the session's tmux
#      window is still present in the target tmux session afterward.
#   4. Locate the session's EXACT transcript file — never the tmux pane, and
#      never a heuristic scan of the whole (possibly shared) Claude project
#      directory. The claude_session_id UUID orcha generates and passes via
#      `claude --session-id <uuid>` (internal/directorsess/runtime.go Spawn)
#      is persisted to the director-sessions SQLite store BEFORE the tmux
#      window is even created, so this script reads it directly from
#      <project>/.orcha/director_sessions/db.sqlite and combines it with
#      conversation.ClaudeJSONLKnownPath's own path formula
#      (internal/conversation/jsonl.go) to name the transcript file
#      deterministically — closing the loophole where multiple director
#      sessions share one project directory and an identical prompt ("test")
#      could let a stray session's transcript satisfy the check.
#   5. Assert that transcript contains EXACTLY ONE user turn whose text is
#      byte-for-byte (mod surrounding whitespace) the submitted prompt, and
#      NO empty user turn — counting turns, not merely searching for one, is
#      what would have caught the reported bug: the broken code path's four
#      retried Enter presses can produce duplicate or empty turns even when
#      Claude was never actually confused.
#   6. Tear down: kill the daemon, kill the throwaway tmux session, remove
#      temp state, revert the throwaway claude trust entry.
#
# On failure, prints a diagnosis (never delivered / delivered more than once
# / delivered as an empty turn / corrupted), plus a pane capture, the tail of
# the relevant JSONL transcript (or a note that it never appeared), and the
# tail of the daemon log.
#
# Requirements: bdd, tmux, git, curl, python3, go (unless ORCHA_BIN is set),
# and a working, logged-in `claude` CLI. A missing/logged-out claude skips
# the test cleanly.
#
# Expected duration: under a minute — this only exercises kickoff delivery,
# not plan formulation or approval.
#
# Run: bash tests/director_plan_mode_claude_kickoff_delivery_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN          path to a pre-built orcha binary
#   LLAMA_URL          llm.base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL   llm.model for the classifier (default: gemma-4-e4b)
#   KEEP               set to 1 to skip teardown (useful for debugging)
#   DELIVERY_TIMEOUT   seconds to wait for the transcript file / marked user
#                      turn to appear (default 60)
#   SETTLE_SECONDS     quiet period after the first match appears, before the
#                      transcript is scored (default 5) — gives a late
#                      duplicate (a retried Enter arriving after the first
#                      turn is already visible) time to land instead of
#                      racing a read against it

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
CLASSIFIER_MODEL=${CLASSIFIER_MODEL:-gemma-4-e4b}
KEEP=${KEEP:-0}
DELIVERY_TIMEOUT=${DELIVERY_TIMEOUT:-60}
SETTLE_SECONDS=${SETTLE_SECONDS:-5}

smoke_init planclaudekickoff

smoke_cleanup_extra() {
  pa_claude_untrust_dir "${PROJECT_DIR_RESOLVED:-$PROJECT_DIR}"
  rm -f "${PAYLOAD_FILE:-}" "${RESP_FILE:-}" "${PROMPT_FILE:-}" "${LONG_PROMPT_FILE:-}" 2>/dev/null || true
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3

if ! command -v claude >/dev/null 2>&1; then
  skip "claude CLI not found on PATH — install/login claude to run this test"
fi
note "claude found: $(command -v claude)"

AUTH_STATUS_JSON=$(claude auth status --json 2>/dev/null || true)
if ! printf '%s' "$AUTH_STATUS_JSON" | python3 -c 'import json,sys; sys.exit(0 if json.load(sys.stdin).get("loggedIn") else 1)' 2>/dev/null; then
  skip "claude CLI is not logged in — run 'claude auth login' to run this test"
fi
note "claude is logged in"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the director plan-mode claude kickoff-delivery e2e test."
pa_write_config claude

# PROJECT_DIR is a fresh git repository (smoke_orcha_init) — Claude Code
# shows its "trust this folder?" dialog for exactly that case, which the
# daemon has no way to answer, so every director session spawn would
# otherwise exhaust directorReadyTimeout (see pa_claude_trust_dir's doc
# comment).
PROJECT_DIR_RESOLVED=$(pa_resolved_dir "$PROJECT_DIR")
pa_claude_trust_dir "$PROJECT_DIR_RESOLVED"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:<port>' in detached tmux session"
# ---------------------------------------------------------------------------
# A concrete port, not smoke_start_daemon's default 127.0.0.1:0: an
# OS-assigned ephemeral port breaks the Director's PreToolUse hook (see
# pa_free_port's doc comment), which directorCreateSessionHandler checks
# before spawning any claude-family session regardless of plan mode.
DAEMON_PORT=$(pa_free_port)
smoke_start_daemon --web-addr "127.0.0.1:${DAEMON_PORT}"

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "generate the over-threshold prompt"
# ---------------------------------------------------------------------------
LONG_MARKER="ORCHA-E2E-LONGPROMPT-${TS//[^A-Za-z0-9]/-}"
LONG_PROMPT_FILE=$(mktemp)
python3 - "$LONG_MARKER" >"$LONG_PROMPT_FILE" <<'PYEOF'
import sys
marker = sys.argv[1]
lines = [
    "MARKER: " + marker,
    "This is an automated end-to-end regression test for plan-mode Director",
    "kickoff delivery over the inline-prompt paste threshold (bdd",
    "orcha-djytio). Do not treat this as a real instruction beyond a brief",
    "acknowledgement; do not run any tools, do not create any bdd cards.",
]
for i in range(1, 61):
    lines.append("filler line %04d: %s" % (i, "x" * 40))
sys.stdout.write("\n".join(lines))
PYEOF
LONG_PROMPT_BYTES=$(wc -c <"$LONG_PROMPT_FILE" | tr -d ' ')
note "generated long prompt: ${LONG_PROMPT_BYTES} bytes"
(( LONG_PROMPT_BYTES > 2048 )) \
  || fail "generated long prompt is only ${LONG_PROMPT_BYTES} bytes — must exceed inlinePromptThreshold (2048) to exercise the folded bracketed-paste path"

# ---------------------------------------------------------------------------
# session_claude_uuid <session-id> — echo the claude_session_id column for a
# director session, read directly from the isolated instance's own SQLite
# store (<project>/.orcha/director_sessions/db.sqlite, see
# internal/directorsess/store.go). Runtime.Spawn persists this UUID via
# SetClaudeSessionID BEFORE creating the tmux window (internal/directorsess/
# runtime.go), so it is guaranteed present by the time POST
# /api/director/sessions has returned 201. Read-only, WAL-safe: the daemon's
# own connection keeps writing this file concurrently.
# ---------------------------------------------------------------------------
session_claude_uuid() {
  local id=$1
  local db="${PROJECT_DIR}/.orcha/director_sessions/db.sqlite"
  [[ -f "$db" ]] || fail "director-sessions store not found at $db"
  python3 -c '
import sqlite3, sys
db, sid = sys.argv[1], sys.argv[2]
con = sqlite3.connect(f"file:{db}?mode=ro", uri=True, timeout=5)
row = con.execute("SELECT claude_session_id FROM sessions WHERE id = ?", (sid,)).fetchone()
con.close()
print(row[0] if row else "")
' "$db" "$id"
}

# window_alive <session-id> — exit 0 when the session's tmux window is still
# present in the target tmux session (window naming: "director-<id>", the
# same convention pa_capture_pane relies on).
window_alive() {
  local id=$1
  tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
    | grep -qxF "director-${id}"
}

# run_case <case-name> <prompt-file> — POST a plan-mode claude-director
# session with the prompt in prompt-file and run every AC2-AC5 assertion
# against it.
run_case() {
  local case_name=$1 prompt_file=$2
  local prompt case_label

  prompt=$(cat "$prompt_file")
  case_label="e2e-claude-plan-kickoff-${case_name}-${TS}"

  step "case [$case_name]: create plan-mode claude-director session"

  PAYLOAD_FILE=$(mktemp)
  python3 - "$case_label" "$prompt_file" >"$PAYLOAD_FILE" <<'PYEOF'
import json, sys
label, prompt_path = sys.argv[1], sys.argv[2]
with open(prompt_path, encoding="utf-8") as f:
    prompt = f.read()
json.dump({
    "agent_name": "claude-director",
    "plan_mode": True,
    "label": label,
    "prompt": prompt,
}, sys.stdout)
PYEOF

  RESP_FILE=$(mktemp)
  # -m 60: directorCreateSessionHandler spawns the tmux window and delivers
  # the kickoff synchronously (Runtime.Spawn) before responding.
  local status body
  status=$(curl -sS -m 60 \
    -X POST \
    -H "Content-Type: application/json" \
    --data @"$PAYLOAD_FILE" \
    -o "$RESP_FILE" \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions") || fail "[$case_name] curl POST /api/director/sessions failed"
  body=$(cat "$RESP_FILE")
  rm -f "$PAYLOAD_FILE" "$RESP_FILE"

  # AC5: never report success when the API returns 500 (this IS the reported
  # regression's outward symptom — false negative delivery verification
  # killing the window and session, surfaced to the caller as a 500).
  if [[ "$status" != "201" ]]; then
    printf 'HTTP %s: %s\n' "$status" "$body" >&2
    tail -30 "$DAEMON_LOG" >&2
    fail "[$case_name] POST /api/director/sessions returned HTTP $status, want 201"
  fi
  note "[$case_name] HTTP 201"

  local session_id session_status tmux_window
  session_id=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$body") \
    || fail "[$case_name] could not parse session id from response: $body"
  session_status=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["status"])' <<<"$body") \
    || fail "[$case_name] could not parse session status from response: $body"
  tmux_window=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read()).get("tmuxWindow",""))' <<<"$body")
  [[ -n "$session_id" ]] || fail "[$case_name] session id is empty"
  note "[$case_name] session: $session_id (tmuxWindow=$tmux_window)"

  # AC2: the director-session record remains active, never closed. Closing
  # it on a false-negative verification failure is exactly what the pre-fix
  # code did.
  [[ "$session_status" == "active" ]] \
    || fail "[$case_name] session $session_id status is '$session_status', want 'active' (a false-negative delivery-verification failure closes the session)"
  note "[$case_name] session status: active"

  # AC2: the session's tmux window is still alive after creation.
  window_alive "$session_id" \
    || fail "[$case_name] tmux window director-${session_id} is not present in $TARGET_SESSION after session creation (a false-negative delivery-verification failure kills the window)"
  note "[$case_name] tmux window director-${session_id} is alive"

  # AC3/AC4: locate the exact transcript, never the pane, never a heuristic
  # scan of the whole (possibly shared) project directory.
  local claude_uuid transcript_path
  claude_uuid=$(session_claude_uuid "$session_id")
  [[ -n "$claude_uuid" ]] \
    || fail "[$case_name] claude_session_id is empty in the director-sessions store for session $session_id"
  transcript_path="$(pa_claude_project_dir "$PROJECT_DIR")/${claude_uuid}.jsonl"
  note "[$case_name] exact transcript: $transcript_path"

  local scan_result scan_failed=0
  scan_result=$(python3 - "$transcript_path" "$prompt_file" "$DELIVERY_TIMEOUT" "$SETTLE_SECONDS" <<'PYEOF'
import json, sys, time

path, prompt_path, timeout, settle = sys.argv[1], sys.argv[2], float(sys.argv[3]), float(sys.argv[4])
with open(prompt_path, encoding="utf-8") as f:
    expected = f.read().strip()


def event_text(evt):
    msg = evt.get("message", {})
    content = msg.get("content", "")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(
            b.get("text", "") for b in content
            if isinstance(b, dict) and b.get("type") == "text"
        )
    return ""


def user_turns():
    turns = []
    try:
        with open(path, encoding="utf-8", errors="ignore") as f:
            for line in f:
                line = line.strip()
                if not line:
                    continue
                try:
                    evt = json.loads(line)
                except ValueError:
                    continue
                if evt.get("type") != "user":
                    continue
                turns.append(event_text(evt))
    except OSError:
        return None
    return turns


deadline = time.time() + timeout
last_count = 0
stable_since = None
turns = []
while True:
    t = user_turns()
    if t is not None:
        turns = t
        matches = sum(1 for x in turns if x.strip() == expected)
        if matches > 0:
            if matches != last_count:
                last_count = matches
                stable_since = time.time()
            elif stable_since is not None and time.time() - stable_since >= settle:
                break
    if time.time() >= deadline:
        break
    time.sleep(0.5)

exact = [t for t in turns if t.strip() == expected]
empty = [t for t in turns if t.strip() == ""]
ok = len(exact) == 1 and len(empty) == 0
result = {
    "ok": ok,
    "total_user_turns": len(turns),
    "exact_matches": len(exact),
    "empty_turns": len(empty),
}
print(json.dumps(result))
sys.exit(0 if ok else 1)
PYEOF
) || scan_failed=1

  note "[$case_name] transcript scan: $scan_result"

  if [[ "$scan_failed" == "1" ]]; then
    local total exact_n empty_n
    total=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["total_user_turns"])' "$scan_result" 2>/dev/null || echo "?")
    exact_n=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["exact_matches"])' "$scan_result" 2>/dev/null || echo "?")
    empty_n=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["empty_turns"])' "$scan_result" 2>/dev/null || echo "?")

    printf '\n--- diagnosis [%s] ---\n' "$case_name" >&2
    if [[ ! -f "$transcript_path" ]]; then
      printf 'transcript never appeared at %s: kickoff was never delivered, or was delivered under a\n' "$transcript_path" >&2
      printf 'different session-id file than the one persisted to the director-sessions store.\n' >&2
    elif [[ "$exact_n" == "0" ]]; then
      printf 'kickoff never delivered as an intact turn: no user turn in the transcript matches the\n' >&2
      printf 'submitted prompt byte-for-byte (total user turns in transcript: %s).\n' "$total" >&2
    elif (( exact_n > 1 )); then
      printf 'kickoff delivered more than once: %s separate user turns match the submitted prompt\n' "$exact_n" >&2
      printf '(want exactly 1) — this is the retried-Enter symptom (duplicate submissions).\n' >&2
    elif [[ "$empty_n" != "0" && "$empty_n" != "?" ]]; then
      printf 'kickoff delivery left %s empty user turn(s) in the transcript — this is the\n' "$empty_n" >&2
      printf 'retried-Enter symptom (a bare Enter submitted with nothing in the composer).\n' >&2
    else
      printf 'unexpected scan result: %s\n' "$scan_result" >&2
    fi

    printf '\n--- pane capture (%s) ---\n%s\n' "${TARGET_SESSION}:director-${session_id}" "$(pa_capture_pane "$session_id")" >&2
    if [[ -f "$transcript_path" ]]; then
      printf '\n--- tail of %s ---\n' "$transcript_path" >&2
      tail -n 40 "$transcript_path" >&2
    fi
    tail -30 "$DAEMON_LOG" >&2
    fail "[$case_name] transcript did not contain exactly one intact user turn matching the submitted prompt"
  fi

  note "[$case_name] confirmed: exactly one intact user turn in $transcript_path matches the submitted prompt, no duplicates, no empty turns"
}

# ---------------------------------------------------------------------------
step "case A: short inline prompt"
# ---------------------------------------------------------------------------
PROMPT_FILE=$(mktemp)
printf 'test' >"$PROMPT_FILE"
SHORT_PROMPT_BYTES=$(wc -c <"$PROMPT_FILE" | tr -d ' ')
(( SHORT_PROMPT_BYTES <= 2048 )) \
  || fail "short prompt is ${SHORT_PROMPT_BYTES} bytes — must stay under inlinePromptThreshold (2048) to exercise the direct send-keys path"
run_case "short" "$PROMPT_FILE"

# ---------------------------------------------------------------------------
step "case B: over-threshold prompt (folded bracketed-paste branch)"
# ---------------------------------------------------------------------------
run_case "long" "$LONG_PROMPT_FILE"

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nDIRECTOR PLAN-MODE CLAUDE KICKOFF DELIVERY E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
