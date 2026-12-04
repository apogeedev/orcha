#!/usr/bin/env bash
# Director Plan Mode toggle e2e test (bdd orcha-ijd4qs).
#
# WHY this test exists: bdd orcha-mbkrqb promoted the dashboard Director
# "Plan Mode" pill from a per-message flag into a session-level mode, driven
# by POST /api/director/sessions/{id}/plan-mode. That card's unit and handler
# tests (internal/directorsess/runtime_test.go,
# internal/webapi/director_test.go) cover the runtime and HTTP layers with
# fakes. This script is the end-to-end signal that the real stack — daemon,
# tmux pane, a live `claude` process — actually flips the pane between
# bypass-permissions and plan mode via the BTab loop, and that the flip
# sticks. See tests/director_plan_approval_dashboard_e2e.sh for the sibling
# scenario this one borrows its bootstrap/approval steps from.
#
# The two regressions this coverage is built to catch:
#   1. The pill flipping itself back off because the dashboard session poll
#      overwrote the user's click (planMode reverts on its own after a
#      successful toggle-on).
#   2. Toggling the pill off leaving the pane stuck in plan mode because no
#      BTab was ever sent in that direction.
#
# Runtime choice: this scenario uses pa_write_config "claude-yolo" (a
# claude-director agent with NO permission-mode override, i.e. the built-in
# Yolo default), not the "claude" runtime (permission-mode: auto) the
# sibling dashboard/tui scenarios use. ClaudePermissionAuto agents are
# launched without any BTab cycling and their footer never shows "bypass
# permissions on" (SetPlanMode's doc comment, internal/directorsess/
# runtime.go:1703) — this scenario's whole point is to observe the BTab loop
# itself, so it needs a runtime where that loop actually runs.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with a claude-director agent (Yolo).
#   2. Create a plan-mode director session, wait for the plan-approval
#      dialog (windowStatus=attention), and approve it via POST
#      .../approve-plan — establishing the baseline: pane back in bypass
#      mode, planMode:false.
#   3. Toggle plan mode ON via POST .../plan-mode {"enabled":true}. Assert
#      204, and within the verification budget assert BOTH the pane footer
#      shows "plan mode on" AND GET .../{id} reports planMode:true —
#      asserting only one of the two would miss exactly the class of bug
#      being tested: the store and the pane disagreeing.
#   4. Hold across several dashboard poll intervals (PANE_REFRESH_MS=2000 in
#      web_ui/dashboard/app.jsx), re-reading planMode on every interval.
#      Anti-regression for bug #1: a revert at any point during the hold
#      fails the test, not just a revert visible at the end.
#   5. Send a follow-up prompt and confirm the Director proposes a plan
#      without creating a card. Assert the OFF request is blocked (409)
#      while the dialog is active and planMode stays true.
#   6. Reject the plan and retry the OFF request while the guard returns
#      409. Assert the request succeeds (204), the visible footer returns
#      to bypass mode, and GET reports planMode:false. Toggle ON again
#      and repeat the rejection and OFF checks.
#   7. Tear down: kill daemon, tmux sessions, remove temp state.
#
# Requirements: bdd, tmux, git, curl, python3, node (unused here but part of
# the shared bootstrap contract), go (unless ORCHA_BIN is set), and a working
# `claude` CLI login. Missing claude skips the test cleanly.
#
# Expected duration is dominated by the three live Claude Code plan proposals.
#
# Run: bash tests/director_plan_approval_toggle_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN                path to a pre-built orcha binary
#   LLAMA_URL                LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL         llm.model for the classifier (default: gemma-4-e4b)
#   KEEP                     set to 1 to skip teardown (useful for debugging)
#   SKIP_PLAN_MODE_TOGGLE_E2E   set to 1 to skip this test entirely
#   ATTENTION_TIMEOUT        seconds to wait for a plan dialog (default 180)
#   TOGGLE_TIMEOUT           seconds to retry a busy OFF request after rejection
#                            or wait for a footer after a toggle (default 8)
#   HOLD_INTERVALS           number of PANE_REFRESH_MS-sized polls to hold
#                            through in step 4 (default 5, i.e. ~10s at the
#                            dashboard's 2000ms poll interval)

set -euo pipefail

if [[ "${SKIP_PLAN_MODE_TOGGLE_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_PLAN_MODE_TOGGLE_E2E=1"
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
TOGGLE_TIMEOUT=${TOGGLE_TIMEOUT:-8}
HOLD_INTERVALS=${HOLD_INTERVALS:-5}
DASHBOARD_POLL_SECONDS=2 # PANE_REFRESH_MS, web_ui/dashboard/app.jsx:10

smoke_init plantoggle

smoke_cleanup_extra() {
  if tmux has-session -t "$TARGET_SESSION" 2>/dev/null; then
    tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
      | grep -E '^director-' \
      | while read -r win; do
          tmux kill-window -t "${TARGET_SESSION}:${win}" 2>/dev/null || true
        done || true
  fi
  if [[ -d "$PROJECT_DIR" ]]; then
    # Best-effort: killing the director-* window above signals the `claude`
    # process, but it writes its own project-stats entry back to
    # ~/.claude.json asynchronously on shutdown, which can otherwise race
    # this delete and leave a harmless (but untrusted-again) orphaned entry
    # for the now-deleted /tmp path. A short pause narrows the window without
    # guaranteeing it shut — timestamp-unique PROJECT_DIRs mean a leftover
    # entry here can never collide with a real project's trust setting.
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
smoke_conventions_rune "Throwaway conventions for the director plan-mode toggle e2e test."
pa_write_config claude-yolo
pa_claude_trust_dir "$(pa_resolved_dir "$PROJECT_DIR")"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:<port>' in detached tmux session"
# ---------------------------------------------------------------------------
DAEMON_PORT=$(pa_free_port)
smoke_start_daemon --web-addr "127.0.0.1:${DAEMON_PORT}"

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "snapshot bdd cards before the first plan"
# ---------------------------------------------------------------------------
note "cards before first plan: $(pa_card_ids | wc -l | tr -d ' ')"

# ---------------------------------------------------------------------------
step "create plan-mode director session and establish the baseline"
# ---------------------------------------------------------------------------
CARD_LABEL="e2e-plan-toggle-${TS}"
PROMPT="This is an automated end-to-end test with no ambiguity in scope. Do not use AskUserQuestion and do not ask clarifying questions. Produce a one-step plan whose only action is to create exactly one bdd card with these exact fields: title \"${CARD_LABEL}\", type task, priority 4, label role:qa, description \"Created by the plan-mode toggle e2e harness (bdd orcha-ijd4qs).\". Call ExitPlanMode as soon as that plan is ready. Do not plan or do anything else."

SESSION_ID=$(pa_create_plan_session "$CARD_LABEL" "$PROMPT")
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "session: $SESSION_ID (label: $CARD_LABEL)"

if ! pa_wait_attention "$SESSION_ID" "$ATTENTION_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "session never reached windowStatus=attention" >&2
  fail "session $SESSION_ID never reached windowStatus=attention"
fi
note "session $SESSION_ID reached windowStatus=attention"

resp_file=$(mktemp)
approve_status=$(curl -sS -m 60 \
  -X POST \
  -H "Content-Type: application/json" \
  -d '{"decision":"approve"}' \
  -o "$resp_file" \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions/${SESSION_ID}/approve-plan") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "curl POST approve-plan failed or timed out" >&2
  fail "curl POST approve-plan failed or timed out"
}
approve_body=$(cat "$resp_file"); rm -f "$resp_file"
case "$approve_status" in
  204)
    note "approve-plan accepted (204)"
    ;;
  504)
    # The approval (keystroke, plan_approval audit row, plan_mode flip) is
    # already committed at this point — only the synchronous post-approval
    # reminder-delivery attempt is unconfirmed. That reminder is orthogonal
    # to this scenario (it belongs to bdd orcha-6i32dt/orcha-hiz5wy), so
    # retry it the way the dashboard would and move on rather than treating
    # it as a failure here.
    note "approve-plan returned 504 reminder_not_delivered — retrying via retry-post-approval, as the dashboard would"
    curl -sS -m 60 -X POST -o /dev/null -w '%{http_code}\n' \
      "${API_BASE}/api/director/sessions/${SESSION_ID}/retry-post-approval" \
      || fail "curl POST retry-post-approval failed"
    ;;
  *)
    printf 'HTTP %s: %s\n' "$approve_status" "$approve_body" >&2
    tail -30 "$DAEMON_LOG" >&2
    pa_diagnose_toggle_failure "$SESSION_ID" "approve-plan returned unexpected status" >&2
    fail "POST approve-plan returned HTTP $approve_status, want 204 or 504"
    ;;
esac

# ---------------------------------------------------------------------------
step "assert baseline: pane shows bypass mode and GET reports planMode:false"
# ---------------------------------------------------------------------------
# The bypass-restore poller (startBypassPoller, internal/directorsess/
# runtime.go) cycles BTab on a ~1.5s interval after approval, so the footer
# does not flip to "bypass permissions on" instantaneously.
if ! pa_wait_pane_fragment "$SESSION_ID" "bypass permissions on" 20 1; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "pane never showed bypass mode after approval" >&2
  fail "director pane never showed 'bypass permissions on' within 20s of approval"
fi
if ! pa_plan_mode_is "$SESSION_ID" false; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "planMode was not false after approval" >&2
  fail "GET /api/director/sessions/${SESSION_ID} reported planMode=$(pa_session_field "$SESSION_ID" planMode) after approval, want false"
fi
note "baseline confirmed: pane shows bypass mode, planMode:false"

toggle_failure() {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "$1" >&2
  fail "$1"
}

visible_pane_has_fragment() {
  local pane
  pane=$(tmux capture-pane -p -t "${TARGET_SESSION}:director-${SESSION_ID}") || return 1
  grep -qF "$1" <<<"$pane"
}

verify_mode() {
  local enabled=$1 footer=$2
  pa_poll "$TOGGLE_TIMEOUT" 1 visible_pane_has_fragment "$footer" \
    || toggle_failure "visible pane never showed '$footer' within ${TOGGLE_TIMEOUT}s"
  pa_plan_mode_is "$SESSION_ID" "$enabled" \
    || toggle_failure "GET planMode=$(pa_session_field "$SESSION_ID" planMode), want $enabled"
  note "confirmed visible footer '$footer' and planMode:$enabled"
}

toggle_on() {
  local status
  status=$(pa_set_plan_mode "$SESSION_ID" true) || toggle_failure "toggle ON request failed"
  [[ "$status" == "204" ]] || toggle_failure "toggle ON returned HTTP $status, want 204"
  verify_mode true "plan mode on"
}

# A successful rejection acknowledges Escape; Claude may still be drawing
# the live dialog. A 409 from this endpoint means SetPlanMode stopped before
# sending BTab. Use that guard as the readiness check for every attempt.
toggle_off_after_rejection() {
  local status deadline=$((SECONDS + TOGGLE_TIMEOUT))
  while ((SECONDS < deadline)); do
    status=$(pa_set_plan_mode "$SESSION_ID" false) || toggle_failure "toggle OFF request failed"
    case "$status" in
      204)
        note "toggle OFF accepted (204)"
        return 0
        ;;
      409)
        pa_plan_mode_is "$SESSION_ID" true \
          || toggle_failure "planMode changed while the OFF request was blocked"
        note "toggle OFF blocked (409) after rejection; waiting for the dialog to clear"
        sleep 0.25
        ;;
      *) toggle_failure "toggle OFF returned HTTP $status, want 204" ;;
    esac
  done
  toggle_failure "pane guard did not clear within ${TOGGLE_TIMEOUT}s after rejection"
}

step "toggle plan mode ON via POST .../plan-mode"
toggle_on

# ---------------------------------------------------------------------------
step "hold across ${HOLD_INTERVALS} dashboard poll intervals (${DASHBOARD_POLL_SECONDS}s each) — anti-regression for the poll-clobber bug"
# ---------------------------------------------------------------------------
# This is the check for the original user-visible symptom: the toggle
# appeared to do nothing because it was reverted moments later by the
# dashboard's own session poll overwriting the click. Re-read on every
# interval, not just at the end, so a revert mid-hold is caught even if the
# value happens to be true again by the time the hold loop finishes.
for ((i = 1; i <= HOLD_INTERVALS; i++)); do
  sleep "$DASHBOARD_POLL_SECONDS"
  if ! pa_plan_mode_is "$SESSION_ID" true; then
    tail -30 "$DAEMON_LOG" >&2
    pa_diagnose_toggle_failure "$SESSION_ID" "planMode reverted during the poll-interval hold (interval $i/$HOLD_INTERVALS)" >&2
    fail "GET /api/director/sessions/${SESSION_ID} reported planMode=$(pa_session_field "$SESSION_ID" planMode) during hold interval $i/$HOLD_INTERVALS (want true throughout) — the toggle was silently reverted"
  fi
done
note "planMode held true across all $HOLD_INTERVALS poll intervals"

PLAN_DIALOG_MARKER=$(pa_plan_dialog_marker)
for cycle in 1 2; do
  step "cycle $cycle: ask for a follow-up plan and wait for the approval dialog"

  BEFORE_FOLLOWUP_CARDS=$(pa_card_ids)
  FOLLOWUP_LABEL="e2e-plan-toggle-followup-${TS}-${cycle}"
  FOLLOWUP_PROMPT="This is an automated end-to-end test with no ambiguity in scope. Do not use AskUserQuestion and do not ask clarifying questions. You are already in plan mode. Produce a one-step plan whose only action is to create exactly one bdd card with these exact fields: title \"${FOLLOWUP_LABEL}\", type task, priority 4, label role:qa, description \"Created by the plan-mode toggle e2e harness follow-up (bdd orcha-ijd4qs).\". Call ExitPlanMode as soon as that plan is ready. Do not plan or do anything else."

  pa_send_followup_prompt "$SESSION_ID" "$FOLLOWUP_PROMPT" true
  pa_wait_attention "$SESSION_ID" "$ATTENTION_TIMEOUT" \
    || toggle_failure "follow-up plan never reached windowStatus=attention"
  pa_poll "$ATTENTION_TIMEOUT" 1 visible_pane_has_fragment "$PLAN_DIALOG_MARKER" \
    || toggle_failure "follow-up plan dialog never appeared in the visible pane"

  [[ "$(pa_card_ids)" == "$BEFORE_FOLLOWUP_CARDS" ]] \
    || toggle_failure "bdd card IDs changed before any follow-up plan approval"

  step "cycle $cycle: verify the active dialog blocks the OFF request"
  blocked_status=$(pa_set_plan_mode "$SESSION_ID" false) || toggle_failure "active-dialog OFF request failed"
  [[ "$blocked_status" == "409" ]] \
    || toggle_failure "toggle OFF during the active dialog returned HTTP $blocked_status, want 409"
  pa_plan_mode_is "$SESSION_ID" true || toggle_failure "the blocked OFF request changed planMode"
  visible_pane_has_fragment "$PLAN_DIALOG_MARKER" \
    || toggle_failure "the approval dialog disappeared after the blocked OFF request"
  note "active dialog blocked toggle OFF (409), planMode still true"

  step "cycle $cycle: reject the plan and toggle OFF once the guard clears"
  reject_status=$(curl -sS -m 30 \
    -X POST \
    -H "Content-Type: application/json" \
    -d '{"decision":"reject"}' \
    -o /dev/null \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions/${SESSION_ID}/approve-plan") \
    || toggle_failure "POST approve-plan (reject) failed or timed out"
  [[ "$reject_status" == "204" ]] \
    || toggle_failure "POST approve-plan (reject) returned HTTP $reject_status, want 204"
  pa_plan_mode_is "$SESSION_ID" true || toggle_failure "rejecting the plan changed planMode"

  toggle_off_after_rejection
  verify_mode false "bypass permissions on"

  if [[ "$cycle" == "1" ]]; then
    step "toggle plan mode back ON for the second rejection cycle"
    toggle_on
  fi
done

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nPLAN MODE TOGGLE E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
