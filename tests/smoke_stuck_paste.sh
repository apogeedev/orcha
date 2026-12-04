#!/usr/bin/env bash
# Smoke test: stuck-kickoff recovery.
#
# 1.x detected a frozen kickoff paste with a dedicated watchdog
# (dispatch.kickoff_stuck / dispatch.kickoff_unrecoverable). Orcha 2.0 removed
# those special-case timers: a window that never becomes interactive fails the
# bootstrap readiness wait, and the *reconciliation loop* then recovers the
# card from durable state (docs/WORKFLOW.md §8). This test pins that path.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon):
#   1. A fake `claude` that never prints an interactive prompt marker is
#      injected through the agent's envs.PATH, so the real CLI is never run.
#   2. The daemon claims a ready card, spawns the window, and the bootstrap
#      readiness wait times out → `bootstrap.not_ready`.
#   3. The window is killed and the next reconciliation pass sees an
#      in_progress card with no window and no recoverable work in its clean
#      worktree → `card.released`.
#   4. The card is back to `open`, unassigned, with its worktree field cleared
#      and the worktree directory removed — i.e. dispatchable again.
#
# Requirements: bdd, tmux, git, python3, go (unless ORCHA_BIN is set).
# No LLM is required: the card carries explicit role:/runtime: labels, so the
# classifier never runs.
#
# Environment overrides:
#   ORCHA_BIN   path to a pre-built orcha binary
#   KEEP        set to 1 to skip teardown (useful for debugging)

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}

smoke_init stuck
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git python3
smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR with a never-ready fake claude"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_write_fake_claude "${LOG_DIR}/bin" never

smoke_role_rune programmer "[role] Programmer — stuck-kickoff smoke" \
  "Role rune for programmer work in the stuck-kickoff smoke test."
smoke_conventions_rune "Throwaway conventions for the stuck-kickoff smoke test."

smoke_write_config 1 "$(smoke_fake_agent_yaml "${LOG_DIR}/bin")"

# ---------------------------------------------------------------------------
step "start 'orcha daemon' in detached tmux session $DAEMON_SESSION"
# ---------------------------------------------------------------------------
smoke_start_daemon

# ---------------------------------------------------------------------------
step "create a card and wait for it to be claimed and dispatched"
# ---------------------------------------------------------------------------
CARD_ID=$(sbdd_create "Stuck kickoff recovery probe" \
  "Handled by a never-ready fake claude; the daemon must recover this card." 2 \
  role:programmer runtime:claude)
[[ -n "$CARD_ID" ]] || fail "could not create the probe card"
note "probe card: $CARD_ID"

smoke_wait_window "$CARD_ID" 60
WIN_NAME=$(smoke_window_for "$CARD_ID")
note "dispatched window: $WIN_NAME"

# The daemon claims before it spawns, so the card is already in_progress with
# a persisted worktree by the time the window exists.
WORKTREE=$(sbdd_field "$CARD_ID" worktree)
[[ -n "$WORKTREE" ]] || fail "daemon did not persist a worktree path on $CARD_ID"
smoke_assert_worker_cwd "$CARD_ID" "$WORKTREE"
note "claimed; worktree at $WORKTREE"

# ---------------------------------------------------------------------------
step "bootstrap readiness wait times out (bootstrap.not_ready)"
# ---------------------------------------------------------------------------
# Timing: DefaultReadyTimeout is 5s from window creation, so this is prompt.
smoke_wait_log "msg=bootstrap.not_ready.*card=${CARD_ID}" \
  "daemon to log bootstrap.not_ready for $CARD_ID" 60
note "daemon abandoned the launch: bootstrap.not_ready"

smoke_wait_no_window "$WIN_NAME" 30
note "daemon killed the unusable window"

# ---------------------------------------------------------------------------
step "reconciliation releases the abandoned claim (card.released)"
# ---------------------------------------------------------------------------
# The loop runs every DefaultInterval (15s); allow a few passes.
smoke_wait_log "msg=card.released.*card=${CARD_ID}" \
  "daemon to log card.released for $CARD_ID" 90
note "daemon released the abandoned claim"

# ---------------------------------------------------------------------------
step "card is back to open, unassigned, with its worktree reclaimed"
# ---------------------------------------------------------------------------
poll_until 30 2 "card $CARD_ID to be open again" \
  sbdd_status_is "$CARD_ID" open
note "status is open"

ASSIGNEE=$(sbdd_field "$CARD_ID" assignee)
[[ -z "$ASSIGNEE" ]] \
  || fail "released card $CARD_ID still has assignee '$ASSIGNEE'; every open card must be unassigned"
note "assignee cleared"

sbdd_field_empty "$CARD_ID" started_at \
  || fail "released card $CARD_ID still has started_at '$(sbdd_field "$CARD_ID" started_at)'"
note "started_at cleared"

poll_until 30 2 "the worktree field on $CARD_ID to be cleared" \
  sbdd_field_empty "$CARD_ID" worktree
[[ ! -d "$WORKTREE" ]] \
  || fail "clean worktree $WORKTREE was not removed after the release"
note "worktree field cleared and the clean worktree removed"

# ---------------------------------------------------------------------------
printf '\nSMOKE_STUCK OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
