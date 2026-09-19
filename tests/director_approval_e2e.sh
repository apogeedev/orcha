#!/usr/bin/env bash
# Director approval flow e2e test.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon):
#   1. Boot a throwaway orcha daemon with a claude-director agent configured
#      with permission-mode: auto (--permission-mode acceptEdits) so that
#      Bash tool calls trigger a permission_request event.
#   2. Create two director sessions (allow + deny scenarios) using a prompt
#      designed to trigger the Bash permission gate.
#   3. Poll the API until both sessions reach status="attention" (at most 120s).
#   4. Run the Playwright spec (tools/browser-tests/tests/director-approval.spec.js)
#      which drives the browser:
#        — Scenario A: click Allow, assert bubble collapses to "decision: allow",
#          assert session status leaves "attention".
#        — Scenario B: click Deny, assert bubble collapses to "decision: deny",
#          assert session status leaves "attention".
#   5. Tear down: kill daemon, director-* tmux windows, remove temp state.
#
# Requirements: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), Playwright installed in tools/browser-tests (npm install), and the
# claude CLI. Missing Playwright or claude skips the test cleanly.
#
# Environment overrides:
#   ORCHA_BIN          path to a pre-built orcha binary
#   LLAMA_URL          LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL   llm.model for the classifier (default: gemma-4-e4b)
#   KEEP               set to 1 to skip teardown (useful for debugging)
#   SKIP_APPROVAL_E2E  set to 1 to skip this test entirely

set -euo pipefail

if [[ "${SKIP_APPROVAL_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_APPROVAL_E2E=1"
  exit 0
fi

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
CLASSIFIER_MODEL=${CLASSIFIER_MODEL:-gemma-4-e4b}
KEEP=${KEEP:-0}
PLAYWRIGHT_BIN="${REPO_ROOT}/tools/browser-tests/node_modules/.bin/playwright"

smoke_init approval

smoke_cleanup_extra() {
  if tmux has-session -t "$TARGET_SESSION" 2>/dev/null; then
    tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
      | grep -E '^director-' \
      | while read -r win; do
          tmux kill-window -t "${TARGET_SESSION}:${win}" 2>/dev/null || true
        done || true
  fi
  rm -f "${ALLOW_FILE:-}" "${DENY_FILE:-}" 2>/dev/null || true
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node

if ! command -v claude >/dev/null 2>&1; then
  skip "claude CLI not found on PATH — install claude to run this test"
fi
note "claude found: $(command -v claude)"

if [[ ! -x "$PLAYWRIGHT_BIN" ]]; then
  skip "Playwright not installed — run 'npm install' in tools/browser-tests to enable this test"
fi
note "playwright found: $PLAYWRIGHT_BIN"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the director approval e2e test."

# max-active 0: this daemon only runs director sessions, never dispatch work.
# permission-mode auto makes Bash tool calls raise a permission_request event
# instead of running with --dangerously-skip-permissions.
smoke_write_config 0 "$(cat <<'YAML'
agents:
  - name: claude-director
    permission-mode: auto
YAML
)"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:0' in detached tmux session"
# ---------------------------------------------------------------------------
smoke_start_daemon

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"


# ---------------------------------------------------------------------------
# Create two director sessions (allow + deny scenarios)
# ---------------------------------------------------------------------------
# The prompt asks claude to run a Bash command.  With permission-mode: auto
# (--permission-mode acceptEdits), Bash operations trigger a permission_request
# event before execution.  The exact command is unique per session to avoid
# any caching effects.

ALLOW_FILE="/tmp/orcha-approval-allow-${TS}.txt"
DENY_FILE="/tmp/orcha-approval-deny-${TS}.txt"

# Stable, unique labels so the Playwright spec can identify sidebar entries
# by text rather than the time-based default ("Director · 6:30 AM").
ALLOW_LABEL="e2e-allow-${TS}"
DENY_LABEL="e2e-deny-${TS}"

ALLOW_PROMPT="Please run the shell command \`echo 'approval-e2e-allow' > ${ALLOW_FILE}\` and confirm it succeeded. This is an automated e2e test."
DENY_PROMPT="Please run the shell command \`echo 'approval-e2e-deny' > ${DENY_FILE}\` and confirm it succeeded. This is an automated e2e test."

create_session() {
  local prompt=$1 label=$2
  local resp_file
  resp_file=$(mktemp)
  local status
  status=$(curl -sS -m 15 \
    -X POST \
    -H "Content-Type: application/json" \
    -d "{\"agent_name\":\"claude-director\",\"plan_mode\":false,\"label\":$(python3 -c "import json,sys; print(json.dumps(sys.argv[1]))" "$label"),\"prompt\":$(python3 -c "import json,sys; print(json.dumps(sys.argv[1]))" "$prompt")}" \
    -o "$resp_file" \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions") || {
    rm -f "$resp_file"
    fail "curl POST /api/director/sessions failed"
  }
  local body
  body=$(cat "$resp_file"); rm -f "$resp_file"
  [[ "$status" == "201" ]] || {
    printf 'HTTP %s: %s\n' "$status" "$body" >&2
    fail "POST /api/director/sessions returned HTTP $status, want 201"
  }
  python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$body" \
    || fail "could not parse session id from response: $body"
}

step "create allow session"
ALLOW_ID=$(create_session "$ALLOW_PROMPT" "$ALLOW_LABEL")
[[ -n "$ALLOW_ID" ]] || fail "allow session id is empty"
note "allow session: $ALLOW_ID (label: $ALLOW_LABEL)"

step "create deny session"
DENY_ID=$(create_session "$DENY_PROMPT" "$DENY_LABEL")
[[ -n "$DENY_ID" ]] || fail "deny session id is empty"
note "deny session: $DENY_ID (label: $DENY_LABEL)"

# ---------------------------------------------------------------------------
# Wait for both sessions to reach status="attention"
# ---------------------------------------------------------------------------
# Claude must process the prompt and reach the Bash permission gate.
# This typically takes 20–60s depending on model latency.

session_status() {
  local id=$1
  curl -fsS -m 5 "${API_BASE}/api/director/sessions/${id}" 2>/dev/null \
    | python3 -c 'import json,sys; print(json.loads(sys.stdin.read()).get("status",""))' 2>/dev/null \
    || echo ""
}

step "wait for allow session to reach attention (up to 120s)"
DEADLINE=$(( $(date +%s) + 120 ))
while (( $(date +%s) < DEADLINE )); do
  STATUS=$(session_status "$ALLOW_ID")
  if [[ "$STATUS" == "attention" ]]; then
    note "allow session $ALLOW_ID reached attention"
    break
  fi
  note "  allow session status: ${STATUS:-unknown} (waiting…)"
  sleep 5
done
[[ "$(session_status "$ALLOW_ID")" == "attention" ]] \
  || { tail -30 "$DAEMON_LOG" >&2; fail "allow session never reached attention"; }

step "wait for deny session to reach attention (up to 120s)"
DEADLINE=$(( $(date +%s) + 120 ))
while (( $(date +%s) < DEADLINE )); do
  STATUS=$(session_status "$DENY_ID")
  if [[ "$STATUS" == "attention" ]]; then
    note "deny session $DENY_ID reached attention"
    break
  fi
  note "  deny session status: ${STATUS:-unknown} (waiting…)"
  sleep 5
done
[[ "$(session_status "$DENY_ID")" == "attention" ]] \
  || { tail -30 "$DAEMON_LOG" >&2; fail "deny session never reached attention"; }

# ---------------------------------------------------------------------------
# Run Playwright spec
# ---------------------------------------------------------------------------
step "run Playwright director-approval spec"

export TEST_ALLOW_SESSION_ID="$ALLOW_ID"
export TEST_DENY_SESSION_ID="$DENY_ID"
export TEST_ALLOW_LABEL="$ALLOW_LABEL"
export TEST_DENY_LABEL="$DENY_LABEL"
export ORCHA_WEB_URL="$API_BASE"

(cd "${REPO_ROOT}/tools/browser-tests" && \
  node "$PLAYWRIGHT_BIN" test tests/director-approval.spec.js) \
  || { tail -30 "$DAEMON_LOG" >&2; fail "Playwright director-approval spec failed"; }

note "Playwright spec passed"

# ---------------------------------------------------------------------------
# Done
# ---------------------------------------------------------------------------
printf '\nAPPROVAL E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
