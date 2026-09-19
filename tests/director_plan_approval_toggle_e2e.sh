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
#   5. Send a follow-up prompt while plan mode is on and confirm the
#      Director proposes a plan (windowStatus reaches attention again, no
#      new bdd card exists yet) rather than acting directly. Then reject
#      that plan (Escape) to leave the pane idle in plan mode again without
#      touching plan_mode.
#   6. Toggle plan mode OFF via POST .../plan-mode {"enabled":false}. Assert
#      204, and within the verification budget assert BOTH the pane footer
#      returns to "bypass permissions on" AND GET reports planMode:false.
#      Anti-regression for bug #2: a pane stuck in plan mode fails the test.
#   7. Tear down: kill daemon, tmux sessions, remove temp state.
#
# Requirements: bdd, tmux, git, curl, python3, node (unused here but part of
# the shared bootstrap contract), go (unless ORCHA_BIN is set), and a working
# `claude` CLI login. Missing claude skips the test cleanly.
#
# Expected duration: ~2-4 minutes (dominated by real Claude Code plan
# formulation and plan approval turnaround).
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
#   TOGGLE_TIMEOUT           seconds to wait for a pane/API transition after a
#                            plan-mode toggle (default 8; the runtime's own
#                            BTab-verification budget is 3s wall-clock, see
#                            internal/directorsess/runtime.go:37-48 — this
#                            adds headroom for the HTTP round-trip)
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
  rm -f "${BEFORE_CARDS:-}" "${BEFORE_CARDS2:-}" 2>/dev/null || true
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
BEFORE_CARDS=$(mktemp)
pa_card_ids >"$BEFORE_CARDS"
note "cards before first plan: $(wc -l <"$BEFORE_CARDS" | tr -d ' ')"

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

# ---------------------------------------------------------------------------
step "toggle plan mode ON via POST .../plan-mode {\"enabled\":true}"
# ---------------------------------------------------------------------------
toggle_on_status=$(pa_set_plan_mode "$SESSION_ID" true)
[[ "$toggle_on_status" == "204" ]] \
  || { tail -30 "$DAEMON_LOG" >&2; pa_diagnose_toggle_failure "$SESSION_ID" "toggle ON returned unexpected status" >&2; fail "POST .../plan-mode {enabled:true} returned HTTP $toggle_on_status, want 204"; }
note "toggle ON accepted (204)"

if ! pa_wait_pane_fragment "$SESSION_ID" "plan mode on" "$TOGGLE_TIMEOUT" 1; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "pane never showed 'plan mode on' after toggle ON" >&2
  fail "director pane never showed 'plan mode on' within ${TOGGLE_TIMEOUT}s of toggling plan mode on"
fi
if ! pa_plan_mode_is "$SESSION_ID" true; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "planMode was not true after toggle ON" >&2
  fail "GET /api/director/sessions/${SESSION_ID} reported planMode=$(pa_session_field "$SESSION_ID" planMode) after toggling plan mode on, want true"
fi
note "toggle ON confirmed: pane shows 'plan mode on', planMode:true"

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

# ---------------------------------------------------------------------------
step "send a follow-up prompt while plan mode is on and confirm planning, not direct execution"
# ---------------------------------------------------------------------------
BEFORE_CARDS2=$(mktemp)
pa_card_ids >"$BEFORE_CARDS2"

FOLLOWUP_LABEL="e2e-plan-toggle-followup-${TS}"
FOLLOWUP_PROMPT="This is an automated end-to-end test with no ambiguity in scope. Do not use AskUserQuestion and do not ask clarifying questions. You are already in plan mode. Produce a one-step plan whose only action is to create exactly one bdd card with these exact fields: title \"${FOLLOWUP_LABEL}\", type task, priority 4, label role:qa, description \"Created by the plan-mode toggle e2e harness follow-up (bdd orcha-ijd4qs).\". Call ExitPlanMode as soon as that plan is ready. Do not plan or do anything else."

pa_send_followup_prompt "$SESSION_ID" "$FOLLOWUP_PROMPT" true

if ! pa_wait_attention "$SESSION_ID" "$ATTENTION_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "session never reached windowStatus=attention for the follow-up prompt" >&2
  fail "session $SESSION_ID never proposed a plan for the follow-up prompt (windowStatus never reached attention) — Director may have acted directly instead of planning"
fi
note "follow-up prompt produced a new plan proposal (windowStatus=attention) — Director planned rather than acted"

if pa_has_new_card "$BEFORE_CARDS2"; then
  new_id=$(comm -13 "$BEFORE_CARDS2" <(pa_card_ids) | head -1)
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "a new bdd card ($new_id) appeared before the follow-up plan was approved" >&2
  fail "bdd card $new_id was created from the follow-up prompt before any approval — Director acted directly instead of planning"
fi
note "no new bdd card exists yet — Director is waiting on plan approval, not acting directly"

# Reject (Escape) rather than approve: dismisses the dialog and returns the
# pane to the idle plan-mode footer without flipping plan_mode, per
# AnswerPlan's doc comment (internal/directorsess/runtime.go:1890) — leaving
# the pane in the non-busy state SetPlanMode's ErrPaneBusy guard requires
# before the OFF toggle below.
reject_status=$(curl -sS -m 30 \
  -X POST \
  -H "Content-Type: application/json" \
  -d '{"decision":"reject"}' \
  -o /dev/null \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions/${SESSION_ID}/approve-plan") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "curl POST approve-plan (reject) failed or timed out" >&2
  fail "curl POST approve-plan (reject) failed or timed out"
}
[[ "$reject_status" == "204" ]] \
  || { tail -30 "$DAEMON_LOG" >&2; pa_diagnose_toggle_failure "$SESSION_ID" "reject returned unexpected status" >&2; fail "POST approve-plan {decision:reject} returned HTTP $reject_status, want 204"; }
if ! pa_plan_mode_is "$SESSION_ID" true; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "planMode changed after rejecting the follow-up plan" >&2
  fail "rejecting the follow-up plan changed planMode to $(pa_session_field "$SESSION_ID" planMode), want it to remain true"
fi
note "follow-up plan rejected; planMode remains true, pane idle in plan mode"

# ---------------------------------------------------------------------------
step "toggle plan mode OFF via POST .../plan-mode {\"enabled\":false} — anti-regression for the stuck-in-plan-mode bug"
# ---------------------------------------------------------------------------
toggle_off_status=$(pa_set_plan_mode "$SESSION_ID" false)
[[ "$toggle_off_status" == "204" ]] \
  || { tail -30 "$DAEMON_LOG" >&2; pa_diagnose_toggle_failure "$SESSION_ID" "toggle OFF returned unexpected status" >&2; fail "POST .../plan-mode {enabled:false} returned HTTP $toggle_off_status, want 204"; }
note "toggle OFF accepted (204)"

if ! pa_wait_pane_fragment "$SESSION_ID" "bypass permissions on" "$TOGGLE_TIMEOUT" 1; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "pane never returned to bypass mode after toggle OFF" >&2
  fail "director pane never showed 'bypass permissions on' within ${TOGGLE_TIMEOUT}s of toggling plan mode off — pane stuck in plan mode"
fi
if ! pa_plan_mode_is "$SESSION_ID" false; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_toggle_failure "$SESSION_ID" "planMode was not false after toggle OFF" >&2
  fail "GET /api/director/sessions/${SESSION_ID} reported planMode=$(pa_session_field "$SESSION_ID" planMode) after toggling plan mode off, want false"
fi
note "toggle OFF confirmed: pane shows 'bypass permissions on', planMode:false"

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nPLAN MODE TOGGLE E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
