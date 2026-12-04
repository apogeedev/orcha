#!/usr/bin/env bash
# End-to-end smoke test for persistent conversation history.
#
# Creates an isolated orcha instance under /tmp (its own bdd workspace, its own
# tmux session — never the live daemon), starts the daemon, dispatches one
# synthetic card to a deterministic fake claude runtime, and verifies that the
# captured transcript lands in .orcha/conversation_history/db.sqlite and
# survives both window teardown and a daemon restart.
#
# Agent windows are captured from the Claude Code JSONL transcript (the
# capture_state row holds a claude-jsonl: sentinel, not a pipe-pane logfile),
# so the reaper deletes the capture row but never the transcript itself.
#
# Requirements: bdd, tmux, git, sqlite3, python3, go (unless ORCHA_BIN is set).
# No LLM is needed: the dispatched card carries explicit role:/runtime: labels,
# so the classifier never runs.
#
# Environment overrides:
#   ORCHA_BIN  path to a pre-built orcha binary
#   KEEP       set to 1 to skip teardown for debugging

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=../tests/lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}

smoke_init conversation
smoke_install_cleanup_trap

FAKE_BIN_DIR="${LOG_DIR}/bin"
SMOKE_LABEL="conversation-history-smoke-${TS}"
MARKER="ORCHA_CONVERSATION_HISTORY_MARKER_${TS//-/_}"
DB_PATH="${PROJECT_DIR}/.orcha/conversation_history/db.sqlite"

sql_scalar() { sqlite3 "$DB_PATH" "$1"; }

conversation_has_marker() {
  [[ "$(sql_scalar "select count(*) from conversations where card_id = '$1' and raw_history like '%${MARKER}%';")" == "1" ]]
}

assert_conversation_has_marker() {
  conversation_has_marker "$1" || fail "conversation marker assertion failed for $1"
}

capture_absent() {
  [[ "$(sql_scalar "select count(*) from capture_state where card_id = '$1';")" == "0" ]]
}

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git python3 sqlite3
smoke_build_orcha

# ---------------------------------------------------------------------------
step "prepare a deterministic fake claude runtime"
# ---------------------------------------------------------------------------
# Agent windows are captured from the Claude Code JSONL transcript, not from
# pane output, so the fake runtime must write one. The shared fake does exactly
# that, and appends an assistant turn carrying ORCHA_SMOKE_MARKER.
smoke_write_fake_claude "$FAKE_BIN_DIR" ready

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init --llama-url "http://127.0.0.1:1"

# Start from a clean history directory so the assertions below cannot pass on
# leftover state; the daemon recreates it at startup.
rm -rf "${PROJECT_DIR}/.orcha/conversation_history"
[[ ! -e "${PROJECT_DIR}/.orcha/conversation_history" ]] \
  || fail "failed to clean the conversation history directory"

smoke_role_rune programmer "[role] Programmer — conversation-history smoke" \
  "Role rune for programmer work in the conversation history smoke test."
smoke_conventions_rune "Throwaway conventions for the conversation history smoke test."

# A tight poll interval keeps the test fast; the label filter keeps the daemon
# from picking up anything but the synthetic card.
cat >"$CONFIG_PATH" <<YAML
project:
  name: ${PROJECT_NAME}
dispatch:
  max-active: 1
  poll-interval: 1s
  ready-timeout: 5s
  ready-poll-interval: 100ms
  status-poll-interval: 1s
  llm-healthcheck-interval: 0s
  issue-labels:
    - ${SMOKE_LABEL}
llm:
  base-url: http://127.0.0.1:1
  model: smoke
  manage-server: false
agents:
  - name: claude
    envs:
      PATH: ${FAKE_BIN_DIR}:${PATH}
      ZDOTDIR: ${FAKE_BIN_DIR}/zdotdir
      BASH_ENV: /dev/null
      ORCHA_SMOKE_KICKOFF_DIR: ${FAKE_BIN_DIR}/kickoffs
      ORCHA_SMOKE_MARKER: ${MARKER}
YAML

# ---------------------------------------------------------------------------
step "boot orcha daemon"
# ---------------------------------------------------------------------------
smoke_start_daemon

# ---------------------------------------------------------------------------
step "dispatch a synthetic card and wait for ingest"
# ---------------------------------------------------------------------------
# The orcha-selftest label lets the card finalize straight from awaiting_review
# with no review round, which is how step 6 gets the daemon to tear the window
# down (and with it, the conversation capture) on its own.
CARD_ID=$(sbdd_create "Conversation history marker" \
  "The smoke runtime records ${MARKER} in its transcript and then idles." 2 \
  role:programmer runtime:claude orcha-selftest "$SMOKE_LABEL")
[[ -n "$CARD_ID" ]] || fail "could not create the synthetic card"
note "synthetic card: $CARD_ID"

smoke_wait_window "$CARD_ID" 45
smoke_assert_worker_cwd "$CARD_ID" "$(sbdd_field "$CARD_ID" worktree)"
wait_for 15 200 "a capture_state row for $CARD_ID" \
  bash -c "sqlite3 '$DB_PATH' \"select count(*) from capture_state where card_id = '${CARD_ID}';\" | grep -q '^1\$'"
WIN_ID=$(sql_scalar "select window_id from capture_state where card_id = '${CARD_ID}' limit 1;")
[[ -n "$WIN_ID" ]] || fail "no capture_state row appeared for ${CARD_ID}"
LOGFILE=$(sql_scalar "select logfile_path from capture_state where card_id = '${CARD_ID}' limit 1;")
[[ -n "$LOGFILE" ]] || fail "no capture source appeared for ${CARD_ID}"
note "capture source: $LOGFILE"

wait_for 60 1000 "the conversation row for $CARD_ID to contain the marker" \
  conversation_has_marker "$CARD_ID"
ROW_COUNT=$(sql_scalar "select count(*) from conversations where card_id = '${CARD_ID}';")
[[ "$ROW_COUNT" == "1" ]] || fail "conversation row count for ${CARD_ID} = ${ROW_COUNT}, want 1"
note "marker ingested into ${DB_PATH}"

# ---------------------------------------------------------------------------
step "daemon tears the window down and capture cleanup preserves history"
# ---------------------------------------------------------------------------
# Only the daemon reaps a capture: conversation.OnWindowClosed runs inside its
# killWindow path. Submitting for review is the 2.0 signal that makes it kill
# the implementer window, so drive that instead of killing the window here.
sbdd update "$CARD_ID" --status awaiting_review >/dev/null \
  || fail "bdd update $CARD_ID --status awaiting_review failed"
smoke_wait_log "msg=awaiting_review.window_killed.*card=${CARD_ID}" \
  "daemon to kill the implementer window for $CARD_ID" 45
wait_for 30 500 "tmux window $WIN_ID to disappear" \
  bash -c "! tmux list-windows -t '$TARGET_SESSION' -F '#{window_id}' 2>/dev/null | grep -qxF '$WIN_ID'"

wait_for 30 500 "capture_state cleanup for $CARD_ID" capture_absent "$CARD_ID"
assert_conversation_has_marker "$CARD_ID"
# The reaper never deletes a Claude transcript — it is Claude Code's file, not
# a pipe-pane logfile orcha owns. Once resolved, it must still be on disk.
note "conversation row persisted; capture_state removed"

# ---------------------------------------------------------------------------
step "restart orcha and verify the conversation row persists"
# ---------------------------------------------------------------------------
tmux kill-session -t "$DAEMON_SESSION" 2>/dev/null || true
smoke_commit "smoke: before daemon restart"
tmux new-session -d -s "$DAEMON_SESSION" -n driver \
  "cd '$PROJECT_DIR' && '$ORCHA_BIN' daemon --web-addr 127.0.0.1:0 >'${DAEMON_LOG}.restart' 2>&1"
wait_for 30 500 "the restarted daemon to log daemon.started" \
  bash -c "grep -q 'daemon.started' '${DAEMON_LOG}.restart'"
assert_conversation_has_marker "$CARD_ID"

# ---------------------------------------------------------------------------
printf '\nCONVERSATION HISTORY SMOKE OK — %d steps passed.\n' "$STEP"
printf 'Inspect with:\n  sqlite3 %q "select card_id, length(raw_history), updated_at from conversations"\n' "$DB_PATH"
