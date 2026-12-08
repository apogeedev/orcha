#!/usr/bin/env bash
# E2E: a four-question AskUserQuestion form is answerable from the Director
# dashboard with the real Claude Code TUI (bdd orcha-tvjsgd).
#
# Claude Code can change the form layout in any release, and orcha reads and
# drives that form through the tmux pane. A fake pane cannot catch such a
# change, so this test makes real model calls and is opt-in:
#
#   TEST_CLAUDE_QUESTIONS=1 bash tests/director_four_questions_e2e.sh
#
# This script boots an isolated instance, creates the Director session, and
# runs tools/browser-tests/tests/director-auq-four-questions.spec.js, which
# does all the answering and asserting. Teardown then fails the run if any
# process started under the private tmux server survives it.
#
# Isolation: project, bdd workspace and logs under /tmp and a private tmux
# server. BDD_WORKSPACE and CLAUDE* variables inherited from the caller are
# unset. Teardown removes this run's transcripts under ~/.claude/projects.
# Claude keeps one folder-trust entry for the throwaway project in
# ~/.claude.json.
#
# Prerequisites: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), an authenticated `claude` CLI, and Playwright in tools/browser-tests.
# Once opted in, a missing prerequisite is a failure, not a skip.
#
# Environment overrides:
#   ORCHA_BIN=path  test a pre-built orcha binary (e.g. from another commit)
#   CLAUDE_MODEL=x  Director model (default: haiku)
#   KEEP=1          skip teardown (debugging)

set -euo pipefail

if [[ "${TEST_CLAUDE_QUESTIONS:-}" != "1" ]]; then
  echo "SKIP: set TEST_CLAUDE_QUESTIONS=1 to run the live four-question Director test"
  exit 0
fi

# Never let the caller's orcha or Claude session leak into the isolated instance.
# CLAUDE_CONFIG_DIR goes too: orcha reads transcripts only from ~/.claude/projects.
unset BDD_WORKSPACE BDD_ACTOR ORCHA_WEB_ADDR
for v in $(compgen -e | grep -E '^CLAUDE' || true); do
  [[ "$v" == CLAUDE_MODEL ]] || unset "$v"
done

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

KEEP=${KEEP:-0}
CLAUDE_MODEL=${CLAUDE_MODEL:-haiku}
PLAYWRIGHT_BIN="${REPO_ROOT}/tools/browser-tests/node_modules/.bin/playwright"

smoke_init fourq

# descendants <pid> — echo pid and every process below it.
descendants() {
  local child
  echo "$1"
  for child in $(pgrep -P "$1" || true); do descendants "$child"; done
}

smoke_cleanup_extra() {
  local server pids="" pid left
  server=$(tmux -S "$SMOKE_TMUX_SOCKET" display-message -p '#{pid}' 2>/dev/null || true)
  [[ -z "$server" ]] || pids=$(descendants "$server")
  tmux -S "$SMOKE_TMUX_SOCKET" kill-server 2>/dev/null || true
  for _ in $(seq 1 20); do
    left=""
    for pid in $pids; do
      if kill -0 "$pid" 2>/dev/null; then left+="$pid "; fi
    done
    [[ -n "$left" ]] || break
    sleep 0.5
  done
  if [[ -n "$left" ]]; then
    printf 'FAIL: processes survived teardown:\n' >&2
    for pid in $left; do ps -o pid=,command= -p "$pid" >&2 || true; done
    # shellcheck disable=SC2086
    kill -9 $left 2>/dev/null || true
    # ec is smoke_cleanup's exit code, visible here through dynamic scoping.
    (( ec != 0 )) || ec=1
  elif [[ -n "$pids" ]]; then
    note "teardown: all $(wc -w <<<"$pids" | tr -d ' ') processes of the private tmux server are gone"
  fi
  # Only this run's own transcript directory, by exact path.
  if [[ -d "${PROJECT_DIR:-}" ]]; then
    rm -rf "$(pa_claude_project_dir "$PROJECT_DIR")" || true
  fi
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node claude
[[ -x "$PLAYWRIGHT_BIN" ]] || fail "Playwright not installed; run 'npm install' in tools/browser-tests"
note "claude: $(claude --version)"
smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project and start the daemon"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway test project. Do exactly what the user says and nothing else."
# max-active 0: this daemon only runs the Director session, never dispatch work.
smoke_write_config 0 "agents:
  - name: claude-director
    model: ${CLAUDE_MODEL}"
pa_claude_accept_trust_dialog "$(pa_resolved_dir "$PROJECT_DIR")"
# A concrete port, not the default 127.0.0.1:0, or the Director's PreToolUse
# hook cannot reach orcha to publish the pending question (see pa_free_port).
smoke_start_daemon --web-addr "127.0.0.1:$(pa_free_port)"

# ---------------------------------------------------------------------------
step "create the Director session"
# ---------------------------------------------------------------------------
LABEL="e2e-four-questions-${TS}"
PROMPT="Call AskUserQuestion now with exactly four single-select questions. Each has options A and B with short descriptions. Wait for my choices."
BODY=$(python3 -c 'import json,sys; print(json.dumps({
  "agent_name": "claude-director", "plan_mode": False, "label": sys.argv[1], "prompt": sys.argv[2]}))' \
  "$LABEL" "$PROMPT")
SESSION_ID=$(curl -fsS -m 60 -X POST -H 'Content-Type: application/json' -d "$BODY" \
  "${API_BASE}/api/director/sessions" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])') \
  || { tail -30 "$DAEMON_LOG" >&2; fail "could not create the Director session"; }
note "session: $SESSION_ID"

# ---------------------------------------------------------------------------
step "answer the form from the dashboard"
# ---------------------------------------------------------------------------
if ! (cd "${REPO_ROOT}/tools/browser-tests" \
  && ORCHA_WEB_URL="$API_BASE" TEST_AUQ_SESSION_ID="$SESSION_ID" TEST_AUQ_LABEL="$LABEL" \
    node "$PLAYWRIGHT_BIN" test tests/director-auq-four-questions.spec.js); then
  printf '\n--- panes ---\n' >&2
  for w in $(tmux list-windows -t "=$TARGET_SESSION" -F '#{window_id}'); do
    tmux capture-pane -p -t "$w" >&2 || true
  done
  printf '\n--- daemon log ---\n' >&2; tail -30 "$DAEMON_LOG" >&2
  fail "Playwright director-auq-four-questions spec failed"
fi

# The question must also have reached orcha through the hook, not only through
# the transcript, which Claude may write late.
grep 'msg=api.director.hook.pretooluse.synthesized' "$DAEMON_LOG" | grep -q 'tool_name=AskUserQuestion' \
  || fail "the PreToolUse hook never published the pending question (see $DAEMON_LOG)"
note "PreToolUse hook published the pending question"

printf '\nDIRECTOR FOUR QUESTIONS E2E OK\n'
