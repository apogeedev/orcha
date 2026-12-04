#!/usr/bin/env bash
# Director plan-approval e2e test — TUI-observed route (bdd orcha-6i32dt).
#
# Companion to tests/director_plan_approval_dashboard_e2e.sh: same load-bearing
# assertion (the Director post-approval reminder must land as a real user turn
# in Claude's persisted JSONL transcript, never merely as pane text), but the
# plan is approved directly in the tmux pane — pressing Enter on the
# ExitPlanMode dialog exactly as a human attached via `orcha attach` would —
# instead of through the dashboard's approve-plan API route. This exercises
# the asynchronous TUI-approval detector
# (internal/directorsess/runtime.go:startTuiApprovalDetector /
# detectAndRecordTuiApproval), which polls the conversation store for a real,
# non-synthetic ExitPlanMode tool_result rather than being told the answer by
# an API call.
#
# Kept as an independently runnable script (not a --scenario flag on the
# dashboard script) so a failure identifies which approval path broke without
# reading harness output.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with a claude-director agent configured
#      with permission-mode: auto.
#   2. Create a plan-mode director session with an unambiguous prompt.
#   3. Poll the tmux pane directly until the plan-approval dialog is visible
#      (not windowStatus="attention" — see step 3 in the script body for why).
#   4. Send `tmux send-keys Enter` directly to the director's tmux window —
#      no API call — approving the ExitPlanMode dialog the same way AnswerPlan
#      itself would send that keystroke, and the same way a human attached to
#      the pane would.
#   5. Assert (AC3) the Director post-approval reminder appears as a new user
#      turn in the real, persisted Claude JSONL transcript, timestamped after
#      the keystroke.
#   6. Assert (AC4) an assistant turn appears in the persisted JSONL
#      transcript after the approval, and at least one new bdd card exists
#      in the throwaway workspace that did not exist before the approval —
#      a new card alone does not prove the Director wasn't left idle, since
#      computeWindowStatus reads "" for an idle session.
#   7. Tear down: kill daemon, tmux sessions, remove temp state.
#
# On failure (AC5), prints a diagnosis distinguishing "approval never
# registered" / "reminder never typed" / "reminder typed but never
# submitted", plus a pane capture and the tail of the relevant JSONL file.
#
# The throwaway project is marked trusted in ~/.claude.json before the session
# starts, and the entry is reverted at teardown (kept when KEEP=1).
#
# Requirements: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), and a working `claude` CLI login. Missing claude skips the test
# cleanly.
#
# Expected duration: ~2-4 minutes (dominated by real Claude Code plan
# formulation, the TUI-approval detector's poll interval, and post-approval
# card creation turnaround).
#
# Run: bash tests/director_plan_approval_tui_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN                path to a pre-built orcha binary
#   LLAMA_URL                LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL         llm.model for the classifier (default: gemma-4-e4b)
#   KEEP                     set to 1 to skip teardown (useful for debugging)
#   SKIP_PLAN_APPROVAL_E2E   set to 1 to skip this test entirely
#   ATTENTION_TIMEOUT        seconds to wait for the plan dialog (default 180)
#   REMINDER_TIMEOUT         seconds to wait for the JSONL reminder turn (default 90)
#   CARD_TIMEOUT              seconds to wait for the new bdd card (default 90)

set -euo pipefail

if [[ "${SKIP_PLAN_APPROVAL_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_PLAN_APPROVAL_E2E=1"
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
ATTENTION_TIMEOUT=${ATTENTION_TIMEOUT:-180}
REMINDER_TIMEOUT=${REMINDER_TIMEOUT:-90}
CARD_TIMEOUT=${CARD_TIMEOUT:-90}

smoke_init plantui

smoke_cleanup_extra() {
  if tmux has-session -t "$TARGET_SESSION" 2>/dev/null; then
    tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
      | grep -E '^director-' \
      | while read -r win; do
          tmux kill-window -t "${TARGET_SESSION}:${win}" 2>/dev/null || true
        done || true
  fi
  rm -f "${BEFORE_CARDS:-}" 2>/dev/null || true
  if [[ -d "$PROJECT_DIR" ]]; then
    # Claude can write ~/.claude.json while shutting down; let it finish
    # before reverting this fixture's trust entry (best effort).
    sleep 1
    pa_claude_untrust_dir "$(pa_resolved_dir "$PROJECT_DIR")"
  fi
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node

if ! command -v claude >/dev/null 2>&1; then
  skip "claude CLI not found on PATH — install/login claude to run this test"
fi
note "claude found: $(command -v claude)"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the director plan-approval (TUI) e2e test."
pa_write_config
# A fresh workspace otherwise stops at Claude's trust dialog (HTTP 409).
# Trust only this throwaway project; cleanup reverts it.
pa_claude_trust_dir "$(pa_resolved_dir "$PROJECT_DIR")"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:<port>' in detached tmux session"
# ---------------------------------------------------------------------------
# A concrete port, not smoke_start_daemon's default 127.0.0.1:0: see
# pa_free_port's doc comment in tests/lib/director_plan_approval.sh for why
# an OS-assigned ephemeral port breaks the Director's PreToolUse hook.
DAEMON_PORT=$(pa_free_port)
smoke_start_daemon --web-addr "127.0.0.1:${DAEMON_PORT}"

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "extract the reminder needle from source"
# ---------------------------------------------------------------------------
pa_extract_needle

# ---------------------------------------------------------------------------
step "snapshot bdd cards before approval"
# ---------------------------------------------------------------------------
BEFORE_CARDS=$(mktemp)
pa_card_ids >"$BEFORE_CARDS"
note "cards before approval: $(wc -l <"$BEFORE_CARDS" | tr -d ' ')"

# ---------------------------------------------------------------------------
step "create plan-mode director session"
# ---------------------------------------------------------------------------
CARD_LABEL="e2e-plan-approval-tui-${TS}"
PROMPT="This is an automated end-to-end test with no ambiguity in scope. Do not use AskUserQuestion and do not ask clarifying questions. Produce a one-step plan whose only action is to create exactly one bdd card with these exact fields: title \"${CARD_LABEL}\", type task, priority 4, label role:qa, description \"Created by the plan-approval e2e harness (bdd orcha-6i32dt).\". Call ExitPlanMode as soon as that plan is ready. Do not plan or do anything else."

SESSION_ID=$(pa_create_plan_session "$CARD_LABEL" "$PROMPT")
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "session: $SESSION_ID (label: $CARD_LABEL)"

# ---------------------------------------------------------------------------
step "wait for the plan-approval dialog to render in the pane (up to ${ATTENTION_TIMEOUT}s)"
# ---------------------------------------------------------------------------
# Deliberately pane-based, not windowStatus-based: this scenario models a
# human directly at the terminal, who sees the dialog the instant Claude
# renders it — they never consult the dashboard's windowStatus field. See
# pa_wait_plan_dialog's doc comment in tests/lib/director_plan_approval.sh
# for why windowStatus is not a reliable gate for this dialog specifically.
if ! pa_wait_plan_dialog "$SESSION_ID" "$ATTENTION_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" >&2
  fail "plan-approval dialog never appeared in session $SESSION_ID's pane"
fi
note "plan-approval dialog visible in session $SESSION_ID's pane"

TMUX_WINDOW=$(pa_session_field "$SESSION_ID" tmuxWindow)
[[ -n "$TMUX_WINDOW" ]] || TMUX_WINDOW="director-${SESSION_ID}"

# ---------------------------------------------------------------------------
step "approve directly in the tmux pane (send Enter, no API call)"
# ---------------------------------------------------------------------------
# Sub-second precision (see pa_now_epoch's doc comment): a whole-second
# baseline can be satisfied by a pre-approval plan-turn event emitted in the
# same wall-clock second as the approval, false-passing AC3/AC4.
BASELINE_EPOCH=$(pa_now_epoch)
tmux send-keys -t "${TARGET_SESSION}:${TMUX_WINDOW}" "Enter" \
  || fail "tmux send-keys Enter to ${TARGET_SESSION}:${TMUX_WINDOW} failed"
note "sent Enter to ${TARGET_SESSION}:${TMUX_WINDOW}"

# ---------------------------------------------------------------------------
step "wait for the TUI-approval detector to observe the real ExitPlanMode result"
# ---------------------------------------------------------------------------
# detectAndRecordTuiApproval polls every ~2s (tuiApprovalPollIntervalDefault)
# for a real ExitPlanMode tool_result and, once seen, flips planMode false.
# This is a distinct wait from the JSONL-reminder assertion below: it confirms
# the detector itself fired before we start timing the reminder delivery.
pa_plan_mode_is_false() { [[ "$(pa_session_field "$1" planMode)" == "False" || "$(pa_session_field "$1" planMode)" == "false" ]]; }
if ! pa_poll 30 1 pa_plan_mode_is_false "$SESSION_ID"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" >&2
  fail "TUI-approval detector never flipped planMode to false — approval never registered"
fi
note "planMode flipped to false: TUI-approval detector fired"

# ---------------------------------------------------------------------------
step "assert (AC3) the reminder lands as a new user turn in the real Claude JSONL transcript"
# ---------------------------------------------------------------------------
if ! pa_wait_user_turn "$PROJECT_DIR" "$BASELINE_EPOCH" "$NEEDLE" "$REMINDER_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" >&2
  fail "Director reminder never appeared as a new user turn in the JSONL transcript within ${REMINDER_TIMEOUT}s"
fi
note "reminder confirmed as a new JSONL user turn"

# ---------------------------------------------------------------------------
step "assert (AC4) the Director actually processed the reminder (durable JSONL signal, not windowStatus)"
# ---------------------------------------------------------------------------
# Non-vacuous per the orcha-wyjuu7 review: a new card alone does not prove
# the Director wasn't left idle — computeWindowStatus can read "" (idle) even
# right after a real burst of work. Require an assistant turn actually
# written to the persisted transcript after the approval, rather than
# windowStatus="running" (see pa_wait_assistant_turn's doc comment for why
# that pane-sampling signal was rejected as flaky).
if ! pa_wait_assistant_turn "$PROJECT_DIR" "$BASELINE_EPOCH" "$REMINDER_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" >&2
  fail "no assistant turn appeared in the JSONL transcript within ${REMINDER_TIMEOUT}s after approval — Director may have been idle"
fi
note "assistant turn confirmed in JSONL transcript after approval (Director actively processed the reminder)"

# ---------------------------------------------------------------------------
step "assert (AC4) the Director went on to create at least one new bdd card"
# ---------------------------------------------------------------------------
NEW_CARD_ID=$(pa_wait_new_card "$BEFORE_CARDS" "$CARD_TIMEOUT") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" >&2
  fail "no new bdd card appeared within ${CARD_TIMEOUT}s after approval"
}
note "new bdd card created: $NEW_CARD_ID"

FINAL_WINDOW_STATUS=$(pa_session_field "$SESSION_ID" windowStatus)
[[ "$FINAL_WINDOW_STATUS" != "attention" ]] \
  || fail "session $SESSION_ID is still windowStatus=attention after approval — Director left stuck"
note "final windowStatus: $FINAL_WINDOW_STATUS (not stuck at attention)"

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nPLAN APPROVAL (TUI) E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
