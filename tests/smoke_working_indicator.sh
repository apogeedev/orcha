#!/usr/bin/env bash
# E2E test for checksum-based Working detection.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon):
#   AC1: While a director agent is actively working, the API reports
#        windowStatus=="running" and working.active==true.
#   AC2: After the agent turn ends, working clears within ~10s (4s idle
#        threshold + polling overhead).
#   AC3: A new prompt restarts elapsedSeconds near 0 rather than continuing
#        the prior burst counter.
#   AC4: A pending prompt / Bash-permission gate triggers windowStatus==
#        "attention" and suppresses working.active (pill absent).
#   AC5: A worker agent on a bdd card shows the same working→idle behavior
#        via GET /api/conversation/{cardID}/messages "working" field.
#
# Requirements: bdd, tmux, git, curl, python3, go (unless ORCHA_BIN is set),
# and the claude CLI (the test skips cleanly without it). No LLM is needed:
# the AC5 card has an explicit role, so the classifier never runs.
#
# Environment overrides:
#   ORCHA_BIN         path to a pre-built orcha binary
#   LLAMA_URL         llm.base-url written into the config (default:
#                     http://127.0.0.1:8083; it need not be reachable)
#   CLASSIFIER_MODEL  classifier model name (default: gemma-4-e4b)
#   KEEP              set to 1 to skip teardown (useful for debugging)
#   SKIP_WORKING_E2E  set to 1 to skip this test entirely
#   SKIP_WORKER_AC5   set to 1 to skip the worker-agent (AC5) sub-test
#
# Exit code: 0 on pass or skip; non-zero with a message on the first failure.

set -euo pipefail

if [[ "${SKIP_WORKING_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_WORKING_E2E=1"
  exit 0
fi

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
CLASSIFIER_MODEL=${CLASSIFIER_MODEL:-gemma-4-e4b}
KEEP=${KEEP:-0}

smoke_init working

smoke_cleanup_extra() {
  rm -f "${ATTN_FILE:-}" 2>/dev/null || true
}
smoke_install_cleanup_trap

# api_get <url> — curl GET, exits 0 on HTTP 2xx, prints body to stdout.
# Network failures: curl's own error message goes to stderr (visible in test
# output) and we return 1.  HTTP 4xx/5xx: print the status + body to stderr
# and return 1.  Callers decide whether to retry or propagate hard.
api_get() {
  local url=$1 tmp code body
  tmp=$(mktemp)
  # Do NOT redirect stderr: curl's own error messages (connection refused,
  # timeout, etc.) should appear in test output, not be captured in $code.
  if ! code=$(curl -sS -m 10 -o "$tmp" -w '%{http_code}' "$url"); then
    rm -f "$tmp"
    printf 'api_get: curl failed for %s (see curl error above)\n' "$url" >&2
    return 1
  fi
  body=$(cat "$tmp")
  rm -f "$tmp"
  if [[ "$code" != 2* ]]; then
    printf 'api_get: HTTP %s for %s: %s\n' "$code" "$url" "$body" >&2
    return 1
  fi
  printf '%s' "$body"
}

# session_window_status <api_base> <id> — prints the windowStatus string ("running",
# "attention", or "").  windowStatus is only computed in the list handler, so we
# must use GET /api/director/sessions (not the single-session endpoint).
# Returns non-zero and prints a diagnostic on API error or malformed response.
session_window_status() {
  local base=$1 id=$2 resp
  resp=$(api_get "${base}/api/director/sessions") || return 1
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
if "sessions" not in data:
    print("session_window_status: response missing sessions field: " + repr(data)[:120], file=sys.stderr)
    sys.exit(1)
target = sys.argv[1]
for s in data["sessions"]:
    if s.get("id") == target:
        print(s.get("windowStatus", ""))
        sys.exit(0)
print("")
' "$id" <<<"$resp"
}

# session_working_active <api_base> <id> — prints "true" or "false".
# Calls GET /api/director/sessions/{id}/messages with no query params (the
# director endpoint rejects limit<=0; the "working" field is top-level and
# always present regardless of pagination, so no since/limit params needed).
# Returns non-zero on HTTP error OR on a response that is missing the working
# field — the latter surfaces endpoint regressions rather than silently
# returning "false" and masking the bug.
session_working_active() {
  local base=$1 id=$2 resp
  resp=$(api_get "${base}/api/director/sessions/${id}/messages") || return 1
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
if "working" not in data:
    print("session_working_active: response missing working field: " + repr(data)[:120], file=sys.stderr)
    sys.exit(1)
print(str(data["working"].get("active", False)).lower())
' <<<"$resp"
}

# session_elapsed_seconds <api_base> <id> — prints elapsedSeconds integer.
# Returns non-zero on HTTP error or missing working field.
session_elapsed_seconds() {
  local base=$1 id=$2 resp
  resp=$(api_get "${base}/api/director/sessions/${id}/messages") || return 1
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
if "working" not in data:
    print("session_elapsed_seconds: response missing working field: " + repr(data)[:120], file=sys.stderr)
    sys.exit(1)
print(data["working"].get("elapsedSeconds", 0))
' <<<"$resp"
}

# session_tmux_window <api_base> <id> — prints the tmuxWindow value (e.g. "@3").
# Used to identify which pane to capture for pane-static detection.
session_tmux_window() {
  local base=$1 id=$2 resp
  resp=$(api_get "${base}/api/director/sessions") || return 1
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
if "sessions" not in data:
    print("session_tmux_window: response missing sessions field: " + repr(data)[:120], file=sys.stderr)
    sys.exit(1)
target = sys.argv[1]
for s in data["sessions"]:
    if s.get("id") == target:
        w = s.get("tmuxWindow", "")
        if not w:
            print("session_tmux_window: tmuxWindow empty for session " + target, file=sys.stderr)
            sys.exit(1)
        print(w)
        sys.exit(0)
print("session_tmux_window: session not found: " + target, file=sys.stderr)
sys.exit(1)
' "$id" <<<"$resp"
}

# pane_hash <tmux_session> <window> — captures the last 50 scrollback lines of
# the pane (matching the workmonitor's capture-pane -S -50 call) and prints a
# sha256 checksum.  Window IDs starting with @ are used directly (globally
# unique in tmux); otherwise SESSION:WINDOW targeting is used.
pane_hash() {
  local sess=$1 win=$2 target
  if [[ "$win" == @* ]]; then
    target="$win"
  else
    target="${sess}:${win}"
  fi
  tmux capture-pane -p -S -50 -t "$target" 2>/dev/null | sha256sum | awk '{print $1}'
}

# wait_for_pane_static <sess> <win> <timeout_s> [<stable_s>]
# Polls the pane every 1s until the checksum is unchanged for stable_s
# consecutive seconds (default 4, matching the workmonitor idleThreshold).
# Prints the epoch timestamp when the pane first became static.
# Returns non-zero if the pane is still changing at the timeout.
wait_for_pane_static() {
  local sess=$1 win=$2 timeout_s=$3 need_stable=${4:-4}
  local prev_hash="" hash stable=0 static_at=0
  local deadline
  deadline=$(( $(date +%s) + timeout_s ))
  while (( $(date +%s) < deadline )); do
    hash=$(pane_hash "$sess" "$win") || { sleep 1; continue; }
    if [[ "$hash" == "$prev_hash" && -n "$hash" ]]; then
      stable=$(( stable + 1 ))
      if (( stable == 1 )); then static_at=$(date +%s); fi
      if (( stable >= need_stable )); then
        printf '%s\n' "$static_at"
        return 0
      fi
    else
      stable=0
      prev_hash=$hash
      static_at=0
    fi
    sleep 1
  done
  return 1
}

# conversation_working_active <api_base> <bdID> — prints "true" or "false".
# Returns non-zero on HTTP error or missing working field.
conversation_working_active() {
  local base=$1 bdid=$2 resp
  resp=$(api_get "${base}/api/conversation/${bdid}/messages") || return 1
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
if "working" not in data:
    print("conversation_working_active: response missing working field: " + repr(data)[:120], file=sys.stderr)
    sys.exit(1)
print(str(data["working"].get("active", False)).lower())
' <<<"$resp"
}


# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3

if ! command -v claude >/dev/null 2>&1; then
  skip "claude CLI not found on PATH — install claude to run this test"
fi
note "claude found: $(command -v claude)"

smoke_build_orcha

RUN_WORKER_AC5=1
if [[ "${SKIP_WORKER_AC5:-0}" == "1" ]]; then
  RUN_WORKER_AC5=0
  note "SKIP_WORKER_AC5=1 — worker (AC5) sub-test will be skipped"
fi

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init

# Roles are runes in 2.0. AC5's card is labeled role:programmer explicitly, so
# this rune is only what a realistic project would have.
smoke_role_rune programmer "[role] Programmer — working-indicator e2e" \
  "Follow the test card description. Leave the card in progress and do not use bdd."
smoke_conventions_rune "Throwaway conventions for the working indicator e2e test."

# AC4 needs claude-director with permission_mode: auto so Bash tool calls raise
# permission_request events.
smoke_write_config 1 "$(cat <<'YAML'
agents:
  - name: claude-director
    permission_mode: auto
YAML
)"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:0' in detached tmux session"
# ---------------------------------------------------------------------------
pa_claude_accept_trust_dialog "$(pa_resolved_dir "$PROJECT_DIR")"
smoke_start_daemon

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"
# ---------------------------------------------------------------------------
# AC1 + AC2 + AC3: director Working indicator (running → idle → running resets)
# ---------------------------------------------------------------------------
# Use a long prompt to keep the agent busy long enough to observe "running".
LONG_PROMPT="List the numbers from 1 to 200, one per line (just the numbers, no extra text). This is an automated e2e test."

step "AC1/AC2/AC3: create director session with a long-running prompt"

CREATE_RESP=$(curl -sS -m 15 \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"agent_name\":\"claude-director\",\"plan_mode\":false,\"prompt\":$(python3 -c "import json,sys; print(json.dumps(sys.argv[1]))" "$LONG_PROMPT")}" \
  "${API_BASE}/api/director/sessions") \
  || fail "POST /api/director/sessions failed"

SESSION_ID=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$CREATE_RESP") \
  || { printf 'response: %s\n' "$CREATE_RESP" >&2; fail "could not parse session id"; }
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "created session: $SESSION_ID"

# AC1: poll for windowStatus=="running", working.active==true, AND elapsedSeconds
# increasing.  We collect two elapsedSeconds samples during the same active burst
# and assert the second is strictly greater than the first, proving the counter
# is ticking rather than stuck at a constant value.
# The loop exits only when we have BOTH conditions: SAW_RUNNING=1 AND two samples.
step "AC1: poll for windowStatus=running, working.active=true, and elapsedSeconds ticking (up to 90s)"
SAW_RUNNING=0
ELAPSED_SAMPLE_1=-1
ELAPSED_SAMPLE_2=-1
GOT_TWO_SAMPLES=0
DEADLINE=$(( $(date +%s) + 90 ))
while (( $(date +%s) < DEADLINE )); do
  WS=$(session_window_status "$API_BASE" "$SESSION_ID") \
    || { note "  session_window_status API error (retrying)"; sleep 2; continue; }
  WA=$(session_working_active "$API_BASE" "$SESSION_ID") \
    || { note "  session_working_active API error (retrying)"; sleep 2; continue; }
  note "  windowStatus=${WS:-<empty>}  working.active=${WA}"
  if [[ "$WS" == "running" ]]; then
    SAW_RUNNING=1
  fi
  if [[ "$WA" == "true" ]]; then
    E=$(session_elapsed_seconds "$API_BASE" "$SESSION_ID") \
      || { note "  session_elapsed_seconds API error (retrying)"; sleep 2; continue; }
    note "  working.elapsedSeconds=${E}"
    if (( ELAPSED_SAMPLE_1 < 0 )); then
      ELAPSED_SAMPLE_1=$E
    elif (( E > ELAPSED_SAMPLE_1 )); then
      ELAPSED_SAMPLE_2=$E
      GOT_TWO_SAMPLES=1
    fi
  else
    # Elapsed time restarts after an idle interval. Sample one active burst.
    ELAPSED_SAMPLE_1=-1
  fi
  # Exit only once we have seen windowStatus=running AND collected two elapsed samples.
  if [[ "$SAW_RUNNING" == "1" && "$GOT_TWO_SAMPLES" == "1" ]]; then
    break
  fi
  sleep 1
done

[[ "$SAW_RUNNING" == "1" ]] \
  || { tail -20 "$DAEMON_LOG" >&2; fail "AC1 FAIL: windowStatus never reached 'running' for session $SESSION_ID"; }
(( ELAPSED_SAMPLE_1 >= 0 )) \
  || fail "AC1 FAIL: working.active never became true in session messages for $SESSION_ID"
(( GOT_TWO_SAMPLES == 1 )) \
  || fail "AC1 FAIL: could not collect two elapsedSeconds samples (working burst too short?)"
(( ELAPSED_SAMPLE_2 > ELAPSED_SAMPLE_1 )) \
  || fail "AC1 FAIL: elapsedSeconds not ticking — sample1=${ELAPSED_SAMPLE_1} sample2=${ELAPSED_SAMPLE_2} (counter stuck?)"
note "AC1 PASS: windowStatus=running, working.active=true, elapsedSeconds ${ELAPSED_SAMPLE_1}→${ELAPSED_SAMPLE_2} (ticking)"

# AC2: verify working clears promptly after the agent turn ends.
# Phase 1: detect when the director pane goes static (screen stops changing)
# using the same capture-pane -S -50 call the workmonitor uses.  This gives an
# independent turn-end signal: a stuck working indicator that keeps reporting
# active=true cannot move PANE_STATIC_AT forward.  We require the pane checksum
# to be unchanged for 4 consecutive 1-second polls (matching the workmonitor's
# idleThreshold) before recording PANE_STATIC_AT.
# Phase 2: wait for working.active and windowStatus to go idle and assert the
# gap from PANE_STATIC_AT is ≤15s (idleThreshold=4s + tick=1s + poll=1s + slack=9s).
step "AC2: detect turn-end via pane-static, then verify working clears within 15s"

DIR_WINDOW=$(session_tmux_window "$API_BASE" "$SESSION_ID") \
  || fail "AC2: could not get tmuxWindow for session $SESSION_ID"
note "  director tmux window: $DIR_WINDOW"

note "  waiting for director pane to go static (up to 90s)…"
PANE_STATIC_AT=$(wait_for_pane_static "$TARGET_SESSION" "$DIR_WINDOW" 90 4) \
  || { tail -20 "$DAEMON_LOG" >&2; fail "AC2 FAIL: director pane did not go static within 90s"; }
note "  pane static at epoch ${PANE_STATIC_AT}"

FIRST_IDLE_AT=0
IDLE_COUNT=0
DEADLINE=$(( $(date +%s) + 30 ))
while (( $(date +%s) < DEADLINE )); do
  WS=$(session_window_status "$API_BASE" "$SESSION_ID") \
    || { note "  session_window_status API error (retrying)"; sleep 1; continue; }
  WA=$(session_working_active "$API_BASE" "$SESSION_ID") \
    || { note "  session_working_active API error (retrying)"; sleep 1; continue; }
  note "  windowStatus=${WS:-<empty>}  working.active=${WA}"
  if [[ "$WA" == "false" && "$WS" != "running" && "$WS" != "attention" ]]; then
    if (( FIRST_IDLE_AT == 0 )); then FIRST_IDLE_AT=$(date +%s); fi
    IDLE_COUNT=$(( IDLE_COUNT + 1 ))
    if (( IDLE_COUNT >= 2 )); then break; fi
  else
    IDLE_COUNT=0
    FIRST_IDLE_AT=0
  fi
  sleep 1
done

(( FIRST_IDLE_AT > 0 )) \
  || { tail -20 "$DAEMON_LOG" >&2; fail "AC2 FAIL: working did not clear within 30s of pane-static for session $SESSION_ID"; }
CLEAR_DELAY=$(( FIRST_IDLE_AT - PANE_STATIC_AT ))
note "  idle appeared ${CLEAR_DELAY}s after pane went static"
(( CLEAR_DELAY <= 15 )) \
  || fail "AC2 FAIL: idle took ${CLEAR_DELAY}s after pane-static (want ≤15s; idleThreshold=4s + tick=1s + poll=1s + slack=9s)"
note "AC2 PASS: working cleared ${CLEAR_DELAY}s after pane went static"

# AC3: send a second prompt and verify elapsedSeconds resets near 0.
step "AC3: send a second prompt and verify elapsedSeconds resets near 0"
SECOND_PROMPT="Say 'second prompt received' and list the first 10 letters of the alphabet, one per line. This is a working indicator e2e test."

SEND_STATUS=$(curl -sS -m 15 \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"text\":$(python3 -c "import json,sys; print(json.dumps(sys.argv[1]))" "$SECOND_PROMPT"),\"plan_mode\":false}" \
  -o /dev/null \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions/${SESSION_ID}/messages") \
  || fail "POST /api/director/sessions/${SESSION_ID}/messages failed"
[[ "$SEND_STATUS" == "204" ]] \
  || fail "AC3: POST messages returned HTTP $SEND_STATUS, want 204"
note "second prompt sent"

# Poll for working to become active again; capture elapsedSeconds at that moment.
NEW_ELAPSED=-1
DEADLINE=$(( $(date +%s) + 90 ))
while (( $(date +%s) < DEADLINE )); do
  WA=$(session_working_active "$API_BASE" "$SESSION_ID") \
    || { note "  session_working_active API error (retrying)"; sleep 2; continue; }
  if [[ "$WA" == "true" ]]; then
    NEW_ELAPSED=$(session_elapsed_seconds "$API_BASE" "$SESSION_ID") \
      || { note "  session_elapsed_seconds API error (retrying)"; sleep 2; continue; }
    note "  working active again; elapsedSeconds=${NEW_ELAPSED}"
    break
  fi
  sleep 2
done

if (( NEW_ELAPSED < 0 )); then
  fail "AC3 FAIL: working never became active after second prompt for session $SESSION_ID"
fi
# The burst should have started fresh; allow up to 12s to account for the
# poll interval (2s) and workmonitor tick (1s) plus minor clock drift.
if (( NEW_ELAPSED > 12 )); then
  fail "AC3 FAIL: elapsedSeconds=${NEW_ELAPSED} after second prompt — expected near 0, got continuation of prior burst"
fi
note "AC3 PASS: elapsedSeconds=${NEW_ELAPSED} (reset near 0 at start of new burst)"

# ---------------------------------------------------------------------------
# AC4: pending prompt / AskUserQuestion shows "attention", not "running"
# ---------------------------------------------------------------------------
# A separate session with a Bash command will hit the permission gate
# (permission_mode: auto).  While waiting for user approval the window
# status must be "attention" and working.active must be false.

step "AC4: create session that will trigger Bash permission gate"

ATTN_FILE="/tmp/orcha-working-attn-${TS}.txt"
ATTN_PROMPT="Please run the shell command \`echo 'working-e2e-attn' > ${ATTN_FILE}\` and confirm it succeeded. This is an automated e2e test."

ATTN_RESP=$(curl -sS -m 15 \
  -X POST \
  -H "Content-Type: application/json" \
  -d "{\"agent_name\":\"claude-director\",\"plan_mode\":false,\"prompt\":$(python3 -c "import json,sys; print(json.dumps(sys.argv[1]))" "$ATTN_PROMPT")}" \
  "${API_BASE}/api/director/sessions") \
  || fail "POST /api/director/sessions (attention) failed"

ATTN_ID=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$ATTN_RESP") \
  || { printf 'response: %s\n' "$ATTN_RESP" >&2; fail "could not parse attention session id"; }
[[ -n "$ATTN_ID" ]] || fail "attention session id is empty"
note "attention session: $ATTN_ID"

# Wait for the session to reach status=="attention" (up to 120s).
SAW_ATTENTION=0
DEADLINE=$(( $(date +%s) + 120 ))
while (( $(date +%s) < DEADLINE )); do
  WS=$(session_window_status "$API_BASE" "$ATTN_ID") \
    || { note "  session_window_status API error (retrying)"; sleep 5; continue; }
  note "  windowStatus=${WS:-<empty>}"
  if [[ "$WS" == "attention" ]]; then
    SAW_ATTENTION=1
    break
  fi
  sleep 5
done

[[ "$SAW_ATTENTION" == "1" ]] \
  || { tail -30 "$DAEMON_LOG" >&2; fail "AC4 FAIL: session never reached windowStatus=attention"; }
note "session reached attention state"

# While in attention, working.active must be false.
WA_ATTN=$(session_working_active "$API_BASE" "$ATTN_ID") \
  || fail "AC4: API error querying working status for attention session $ATTN_ID"
note "  working.active while in attention: ${WA_ATTN}"
[[ "$WA_ATTN" == "false" ]] \
  || fail "AC4 FAIL: working.active=${WA_ATTN} while session is in attention (expected false)"
note "AC4 PASS: windowStatus=attention and working.active=false"

# ---------------------------------------------------------------------------
# AC5: worker agent working field via /api/conversation/{bdID}/messages
# ---------------------------------------------------------------------------
if [[ "$RUN_WORKER_AC5" != "1" ]]; then
  note "AC5: SKIPPED (SKIP_WORKER_AC5=1)"
else
  step "AC5: create a worker card and observe the working field in conversation messages"

  # The explicit role bypasses the LLM classifier.
  # Director sessions do NOT consume dispatch slots (only worker windows count
  # against dispatch.max-active), so max-active:1 poses no conflict here.
  WORKER_ID=$(sbdd_create "Count from 1 to 30 slowly" \
    "Print each number from 1 to 30, one per line, taking your time. This is an automated working-indicator e2e test." 2 \
    role:programmer agent:claude)
  [[ -n "$WORKER_ID" ]] || fail "could not create the AC5 worker card"
  note "worker card: $WORKER_ID"

  # Wait for the daemon to dispatch the issue into a tmux window.
  note "waiting for dispatch window to appear (up to 45s)…"
  poll_until 45 1 "dispatch window for $WORKER_ID" \
    bash -c "tmux list-windows -t '$TARGET_SESSION' -F '#{window_name}' 2>/dev/null \
             | grep -qE '${WORKER_ID}'"

  WORKER_NAME=$(smoke_window_for "$WORKER_ID")
  [[ -n "$WORKER_NAME" ]] || fail "no dispatch window resolved for $WORKER_ID"
  WORKER_WIN=$(tmux display-message -p -t "$TARGET_SESSION:=$WORKER_NAME" '#{window_id}')
  note "dispatch window: $WORKER_WIN"

  # Poll GET /api/conversation/{bdID}/messages for working.active==true.
  # The conversation store is populated as the agent emits messages, so we
  # may have to wait for the first message to arrive before the endpoint
  # returns anything meaningful.
  SAW_WORKER_WORKING=0
  DEADLINE=$(( $(date +%s) + 90 ))
  while (( $(date +%s) < DEADLINE )); do
    WA=$(conversation_working_active "$API_BASE" "$WORKER_ID") \
      || { note "  conversation_working_active API error (retrying)"; sleep 2; continue; }
    note "  worker conversation working.active=${WA}"
    if [[ "$WA" == "true" ]]; then
      SAW_WORKER_WORKING=1
      break
    fi
    sleep 2
  done

  [[ "$SAW_WORKER_WORKING" == "1" ]] \
    || { tail -20 "$DAEMON_LOG" >&2; fail "AC5 FAIL: worker conversation working.active never became true for $WORKER_ID"; }
  note "worker conversation shows working.active=true"

  # Wait for four consecutive seconds with an unchanged pane checksum.
  note "  waiting for worker pane to go static (up to 90s)…"
  WORKER_PANE_STATIC_AT=$(wait_for_pane_static "$TARGET_SESSION" "$WORKER_WIN" 90 4) \
    || { tail -20 "$DAEMON_LOG" >&2; fail "AC5 FAIL: worker pane did not go static within 90s"; }
  note "  worker pane static at epoch ${WORKER_PANE_STATIC_AT}"

  WORKER_FIRST_IDLE_AT=0
  WORKER_IDLE_COUNT=0
  DEADLINE=$(( $(date +%s) + 30 ))
  while (( $(date +%s) < DEADLINE )); do
    WA=$(conversation_working_active "$API_BASE" "$WORKER_ID") \
      || { note "  conversation_working_active API error (retrying)"; sleep 1; continue; }
    note "  worker conversation working.active=${WA}"
    if [[ "$WA" == "false" ]]; then
      if (( WORKER_FIRST_IDLE_AT == 0 )); then WORKER_FIRST_IDLE_AT=$(date +%s); fi
      WORKER_IDLE_COUNT=$(( WORKER_IDLE_COUNT + 1 ))
      if (( WORKER_IDLE_COUNT >= 2 )); then break; fi
    else
      WORKER_IDLE_COUNT=0
      WORKER_FIRST_IDLE_AT=0
    fi
    sleep 1
  done

  (( WORKER_FIRST_IDLE_AT > 0 )) \
    || { tail -20 "$DAEMON_LOG" >&2; fail "AC5 FAIL: worker working.active did not clear within 30s of pane-static for $WORKER_ID"; }
  WORKER_CLEAR_DELAY=$(( WORKER_FIRST_IDLE_AT - WORKER_PANE_STATIC_AT ))
  note "  worker idle appeared ${WORKER_CLEAR_DELAY}s after pane went static"
  (( WORKER_CLEAR_DELAY <= 15 )) \
    || fail "AC5 FAIL: worker idle took ${WORKER_CLEAR_DELAY}s after pane-static (want ≤15s)"
  note "AC5 PASS: worker conversation working.active cleared ${WORKER_CLEAR_DELAY}s after pane went static"
fi

# ---------------------------------------------------------------------------
# Done
# ---------------------------------------------------------------------------
printf '\nWORKING INDICATOR E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
