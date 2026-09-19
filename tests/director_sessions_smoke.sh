#!/usr/bin/env bash
# Smoke test for the /api/director/sessions HTTP surface.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon):
#   1. Build orcha from source (or use ORCHA_BIN).
#   2. Bootstrap a throwaway project with 'orcha init' (bdd workspace + git).
#   3. Boot 'orcha daemon' in a detached tmux session on an ephemeral port.
#   4. Wait for the web API to be reachable.
#   5. POST /api/director/sessions → capture the session id.
#   6. Poll GET /api/director/sessions/{id}/messages?since=0 every 2s for up to
#      60s; require at least one message of type="user" (the seeded prompt).
#      An "assistant" message is logged if observed but not required.
#   7. DELETE /api/director/sessions/{id} → assert HTTP 204.
#   8. GET /api/director/sessions → confirm the id is no longer listed.
#   9. Tear down: stop daemon, kill tmux sessions, remove temp state.
#
# Requirements: bdd, tmux, git, curl, python3, go (unless ORCHA_BIN is set).
#
# Optional:
#   - claude CLI on PATH; if absent the test skips with exit 0. Director
#     sessions drive the real runtime, so there is no fake-agent shortcut here.
#
# Environment overrides:
#   ORCHA_BIN        path to a pre-built orcha binary
#   LLAMA_URL        LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL llm.model for the classifier (default: gemma-4-e4b)
#   KEEP             set to 1 to skip teardown (useful for debugging)
#   SKIP_DAEMON_E2E  set to 1 to skip this test entirely
#
# Exit code: 0 on pass or skip; non-zero with a message on the first failure.

set -euo pipefail

if [[ "${SKIP_DAEMON_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_DAEMON_E2E=1"
  exit 0
fi

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
CLASSIFIER_MODEL=${CLASSIFIER_MODEL:-gemma-4-e4b}
KEEP=${KEEP:-0}

smoke_init dirsess

# Director windows are named 'director-*' in the project session; they are
# removed with the session itself, but kill them explicitly so a KEEP=0 run
# never leaves a runtime behind if the session teardown races.
smoke_cleanup_extra() {
  if tmux has-session -t "$TARGET_SESSION" 2>/dev/null; then
    tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
      | grep -E '^director-' \
      | while read -r win; do
          tmux kill-window -t "${TARGET_SESSION}:${win}" 2>/dev/null || true
        done || true
  fi
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3

if ! command -v claude >/dev/null 2>&1; then
  skip "claude CLI not found on PATH — install claude to run this test"
fi
note "claude found: $(command -v claude)"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the director sessions smoke test."

# max-active 0: this daemon only runs director sessions, never dispatch work.
smoke_write_config 0

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:0' in detached tmux session"
# ---------------------------------------------------------------------------
smoke_start_daemon

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
# POST /api/director/sessions — create a session
# ---------------------------------------------------------------------------
step "POST /api/director/sessions"

CREATE_BODY='{"agent_name":"claude-director","plan_mode":true,"prompt":"say hi"}'
POST_RESP_FILE=$(mktemp)
CREATE_STATUS=$(curl -sS -m 15 \
  -X POST \
  -H "Content-Type: application/json" \
  -d "$CREATE_BODY" \
  -o "$POST_RESP_FILE" \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions") || {
  rm -f "$POST_RESP_FILE"
  printf 'Daemon log tail:\n' >&2; tail -20 "$DAEMON_LOG" >&2
  fail "curl POST /api/director/sessions failed (network error)"
}
CREATE_JSON=$(cat "$POST_RESP_FILE"); rm -f "$POST_RESP_FILE"

[[ "$CREATE_STATUS" == "201" ]] || {
  printf 'HTTP %s response: %s\n' "$CREATE_STATUS" "$CREATE_JSON" >&2
  tail -20 "$DAEMON_LOG" >&2
  fail "POST /api/director/sessions returned HTTP $CREATE_STATUS, want 201"
}

SESSION_ID=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$CREATE_JSON") \
  || { printf 'response body: %s\n' "$CREATE_JSON" >&2; fail "could not parse session id from response"; }
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "created session: $SESSION_ID"

# ---------------------------------------------------------------------------
# Poll messages — require at least one type="user"
# ---------------------------------------------------------------------------
step "poll GET /api/director/sessions/${SESSION_ID}/messages for user message (up to 60s)"

MSG_URL="${API_BASE}/api/director/sessions/${SESSION_ID}/messages?since=0"
SAW_USER=0
SAW_ASSISTANT=0
LAST_MSGS=""

deadline=$(( $(date +%s) + 60 ))
while (( $(date +%s) < deadline )); do
  LAST_MSGS=$(curl -fsS -m 5 "$MSG_URL" 2>/dev/null || true)
  if [[ -n "$LAST_MSGS" ]]; then
    if python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
msgs = data.get("messages", [])
if any(m.get("type") == "user" for m in msgs):
    sys.exit(0)
sys.exit(1)
' <<<"$LAST_MSGS" 2>/dev/null; then
      SAW_USER=1
    fi
    if python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
msgs = data.get("messages", [])
if any(m.get("type") == "assistant" for m in msgs):
    sys.exit(0)
sys.exit(1)
' <<<"$LAST_MSGS" 2>/dev/null; then
      SAW_ASSISTANT=1
    fi
  fi
  [[ "$SAW_USER" == "1" && "$SAW_ASSISTANT" == "1" ]] && break
  sleep 2
done

if [[ "$SAW_USER" != "1" ]]; then
  printf 'Last message response: %s\n' "$LAST_MSGS" >&2
  tail -20 "$DAEMON_LOG" >&2
  fail "no user message observed within 60s for session $SESSION_ID"
fi
note "user message observed"

if [[ "$SAW_ASSISTANT" == "1" ]]; then
  note "assistant message observed"
else
  note "no assistant message yet (claude may still be processing — not required)"
fi

# ---------------------------------------------------------------------------
# DELETE /api/director/sessions/{id} — assert 204
# ---------------------------------------------------------------------------
step "DELETE /api/director/sessions/${SESSION_ID}"

DELETE_STATUS=$(curl -sS -m 10 \
  -X DELETE \
  -o /dev/null \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions/${SESSION_ID}") \
  || fail "curl DELETE /api/director/sessions/${SESSION_ID} failed (network error)"

[[ "$DELETE_STATUS" == "204" ]] \
  || fail "DELETE /api/director/sessions/${SESSION_ID} returned HTTP $DELETE_STATUS, want 204"
note "session deleted (204)"

# ---------------------------------------------------------------------------
# GET /api/director/sessions — confirm the session is no longer listed
# ---------------------------------------------------------------------------
step "GET /api/director/sessions — confirm ${SESSION_ID} is absent"

LIST_RESP=$(curl -fsS -m 5 "${API_BASE}/api/director/sessions" 2>/dev/null) \
  || fail "curl GET /api/director/sessions failed after delete"

if python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
sessions = data.get("sessions", [])
ids = [s.get("id") for s in sessions]
target = sys.argv[1]
if target in ids:
    print("session still listed:", target, file=sys.stderr)
    sys.exit(1)
sys.exit(0)
' "$SESSION_ID" <<<"$LIST_RESP"; then
  note "session $SESSION_ID no longer listed — OK"
else
  printf 'List response: %s\n' "$LIST_RESP" >&2
  fail "session $SESSION_ID still appears in GET /api/director/sessions after DELETE"
fi

# ---------------------------------------------------------------------------
# Done
# ---------------------------------------------------------------------------
printf '\nSMOKE OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
