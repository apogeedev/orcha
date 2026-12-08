#!/usr/bin/env bash
# E2E: Codex request_user_input questions are answerable from the Director
# dashboard with the real Codex CLI (bdd orcha-jawbai).
#
# Codex can change the form layout in any release, and orcha reads and drives
# that form through the tmux pane. A fake pane cannot catch such a change, so
# this test makes real model calls and is opt-in:
#
#   TEST_CODEX_QUESTIONS=1 bash tests/director_codex_questions_e2e.sh
#
# This script boots an isolated instance and runs
# tools/browser-tests/tests/director-codex-questions-live.spec.js, which creates
# the plan-mode Director sessions, answers them and asserts. Teardown then fails
# the run if a Codex or orcha process from the run survives it.
#
# Isolation: project, bdd workspace and logs under /tmp and a private tmux
# server. Codex uses the real ~/.codex (orcha reads rollouts only from there):
# the throwaway trust entry and this run's rollouts are removed on teardown.
#
# Prerequisites: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), an authenticated `codex` CLI, and Playwright in tools/browser-tests.
# Once opted in, a missing prerequisite is a failure, not a skip.
#
# Environment overrides:
#   ORCHA_BIN=path  test a pre-built orcha binary (e.g. from another commit)
#   KEEP=1          skip teardown (debugging)

set -euo pipefail

if [[ "${TEST_CODEX_QUESTIONS:-}" != "1" ]]; then
  echo "SKIP: set TEST_CODEX_QUESTIONS=1 to run the live Codex question test"
  exit 0
fi

# Never let the caller's orcha or Codex session leak into the isolated instance.
# CODEX_HOME goes too: orcha reads rollouts only from ~/.codex/sessions.
unset BDD_WORKSPACE BDD_ACTOR ORCHA_WEB_ADDR
for v in $(compgen -e | grep -E '^CODEX' || true); do unset "$v"; done

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

KEEP=${KEEP:-0}
PLAYWRIGHT_BIN="${REPO_ROOT}/tools/browser-tests/node_modules/.bin/playwright"

smoke_init codexq

# descendants <pid> — echo pid and every process below it.
descendants() {
  local child
  echo "$1"
  for child in $(pgrep -P "$1" || true); do descendants "$child"; done
}

smoke_cleanup_extra() {
  local server pids="" pid left=""
  server=$(tmux -S "$SMOKE_TMUX_SOCKET" display-message -p '#{pid}' 2>/dev/null || true)
  [[ -z "$server" ]] || pids=$(descendants "$server")
  tmux -S "$SMOKE_TMUX_SOCKET" kill-server 2>/dev/null || true
  for _ in $(seq 1 20); do
    left=""
    # The name match catches a process that detached from the tmux server.
    for pid in $pids $(pgrep -f "${PROJECT_NAME}|${LOG_DIR}" || true); do
      if [[ "$pid" != "$$" ]] && kill -0 "$pid" 2>/dev/null; then left+="$pid "; fi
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
  if [[ -n "${RESOLVED_PROJECT_DIR:-}" ]]; then
    pa_codex_untrust_dir "$RESOLVED_PROJECT_DIR"
    # Only rollouts whose recorded cwd is this run's throwaway project.
    python3 - "$(pa_codex_sessions_root)" "$RESOLVED_PROJECT_DIR" <<'PYEOF' || true
import glob, json, os, sys
for path in glob.glob(os.path.join(sys.argv[1], "*", "*", "*", "rollout-*.jsonl")):
    try:
        with open(path, encoding="utf-8", errors="ignore") as f:
            meta = json.loads(f.readline())
    except (OSError, ValueError):
        continue
    if meta.get("type") == "session_meta" and meta.get("payload", {}).get("cwd") == sys.argv[2]:
        os.remove(path)
PYEOF
  fi
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node codex
pa_codex_authenticated || fail "codex is not authenticated: no auth.json under $(pa_codex_home) (run 'codex login')"
[[ -x "$PLAYWRIGHT_BIN" ]] || fail "Playwright not installed; run 'npm install' in tools/browser-tests"
note "codex: $(codex --version)"
smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project and start the daemon"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway test project. Do exactly what the user says and nothing else."
pa_write_config codex
RESOLVED_PROJECT_DIR=$(pa_resolved_dir "$PROJECT_DIR")
pa_codex_trust_dir "$RESOLVED_PROJECT_DIR"
# A concrete port: see pa_free_port.
smoke_start_daemon --web-addr "127.0.0.1:$(pa_free_port)"

# ---------------------------------------------------------------------------
step "ask and answer from the dashboard"
# ---------------------------------------------------------------------------
# One worker: both sessions run in the same project directory.
if ! (cd "${REPO_ROOT}/tools/browser-tests" \
  && ORCHA_WEB_URL="$API_BASE" TEST_CODEX_CWD="$RESOLVED_PROJECT_DIR" \
    TEST_CODEX_SESSIONS="$(pa_codex_sessions_root)" \
    node "$PLAYWRIGHT_BIN" test tests/director-codex-questions-live.spec.js --workers=1); then
  printf '\n--- panes ---\n' >&2
  for w in $(tmux list-windows -t "=$TARGET_SESSION" -F '#{window_id}'); do
    tmux capture-pane -p -t "$w" >&2 || true
  done
  printf '\n--- daemon log ---\n' >&2; tail -30 "$DAEMON_LOG" >&2
  fail "Playwright director-codex-questions-live spec failed"
fi

printf '\nDIRECTOR CODEX QUESTIONS E2E OK\n'
