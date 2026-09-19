#!/usr/bin/env bash
# Director plan-approval e2e test — codex-director, dashboard/API route
# (bdd orcha-2pe76s; parents orcha-cqdjrj, orcha-jwf5ju).
#
# WHY this test exists: tests/director_plan_approval_dashboard_e2e.sh is the
# only end-to-end proof that approving a Director plan actually produces a
# submitted post-approval reminder against the real stack — a user hit a real
# failure where the reminder was left as unsubmitted text in the composer
# while the API reported success. codex-director now has the same
# plan-approval machinery (bdd orcha-cqdjrj) and the same failure mode, with
# none of the coverage. This script is that harness's codex twin. See
# tests/director_plan_approval_tui_codex_e2e.sh for the companion scenario
# (approval issued directly in the tmux pane) and
# tests/director_plan_approval_denial_codex_e2e.sh for the denial/re-plan
# cycle, which has no Claude-side equivalent.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with the built-in codex-director agent
#      (Yolo permissions — bdd orcha-cqdjrj finding F2: codex plan mode has no
#      deterministic launch flag, so permission mode buys no determinism here;
#      Yolo lets the Director run `bdd create` after approval unsandboxed).
#   2. Create a plan-mode director session with an unambiguous prompt asking
#      codex to plan creating one bdd card.
#   3. Poll until the session reaches windowStatus="attention" (an unresolved
#      ExitPlanMode tool_use observed in the conversation store — codex's Plan
#      event_msg item is normalised into this same Claude-shaped row by
#      internal/conversation/codex_jsonl.go, so this wait is runtime-agnostic).
#   4. Approve via POST /api/director/sessions/{id}/approve-plan — the same
#      route the dashboard's Approve button calls.
#   5. Assert the Director post-approval reminder
#      (directorPostApproveReminder, internal/directorsess/runtime.go:122)
#      appears as a *new user turn* in the session's real, persisted codex
#      rollout JSONL transcript, timestamped after the approval — never by
#      scraping pane text. This is the load-bearing assertion the whole card
#      exists to add for codex.
#   6. Assert an assistant turn appears in the persisted rollout JSONL after
#      the approval, and at least one new bdd card exists in the throwaway
#      workspace that did not exist before the approval.
#   7. Tear down: kill daemon, tmux sessions, remove temp state.
#
# On failure, prints a diagnosis distinguishing "approval never registered" /
# "reminder never typed" / "reminder typed but never submitted", plus a pane
# capture and the tail of the relevant rollout JSONL.
#
# Requirements: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), and a working, authenticated `codex` CLI. A missing `codex` binary or
# missing ~/.codex/auth.json (or $CODEX_HOME/auth.json) skips the test
# cleanly rather than letting it time out against an unauthenticated CLI.
#
# Expected duration: ~2-4 minutes (dominated by real codex plan formulation,
# plan approval, and post-approval card creation turnaround).
#
# Run: bash tests/director_plan_approval_dashboard_codex_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN                     path to a pre-built orcha binary
#   LLAMA_URL                     LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL              llm.model for the classifier (default: gemma-4-e4b)
#   KEEP                          set to 1 to skip teardown (useful for debugging)
#   SKIP_PLAN_APPROVAL_E2E        set to 1 to skip every plan-approval scenario
#   SKIP_PLAN_APPROVAL_CODEX_E2E  set to 1 to skip only the codex scenarios
#   ATTENTION_TIMEOUT             seconds to wait for the plan dialog (default 180)
#   REMINDER_TIMEOUT              seconds to wait for the rollout reminder turn (default 90)
#   CARD_TIMEOUT                  seconds to wait for the new bdd card (default 90)

set -euo pipefail

if [[ "${SKIP_PLAN_APPROVAL_E2E:-0}" == "1" || "${SKIP_PLAN_APPROVAL_CODEX_E2E:-0}" == "1" ]]; then
  echo "SKIP: SKIP_PLAN_APPROVAL_E2E or SKIP_PLAN_APPROVAL_CODEX_E2E is set"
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

smoke_init plandashcodex

smoke_cleanup_extra() {
  if tmux has-session -t "$TARGET_SESSION" 2>/dev/null; then
    tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
      | grep -E '^director-' \
      | while read -r win; do
          tmux kill-window -t "${TARGET_SESSION}:${win}" 2>/dev/null || true
        done || true
  fi
  rm -f "${BEFORE_CARDS:-}" 2>/dev/null || true
  [[ -n "${RESOLVED_PROJECT_DIR:-}" ]] && pa_codex_untrust_dir "$RESOLVED_PROJECT_DIR"
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 node

if ! command -v codex >/dev/null 2>&1; then
  skip "codex CLI not found on PATH — install/login codex to run this test"
fi
note "codex found: $(command -v codex)"

if ! pa_codex_authenticated; then
  skip "codex CLI appears unauthenticated — no auth.json found under $(pa_codex_home) (log in with 'codex login')"
fi
note "codex auth.json found under $(pa_codex_home)"

smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the director plan-approval (dashboard, codex) e2e test."
pa_write_config codex

RESOLVED_PROJECT_DIR=$(pa_resolved_dir "$PROJECT_DIR")
pa_codex_trust_dir "$RESOLVED_PROJECT_DIR"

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
step "create plan-mode director session (codex-director)"
# ---------------------------------------------------------------------------
CARD_LABEL="e2e-plan-approval-dash-codex-${TS}"
PROMPT="This is an automated end-to-end test with no ambiguity in scope. Do not ask clarifying questions. Write a plan whose only step is to create exactly one bdd card with these exact fields: title \"${CARD_LABEL}\", type task, priority 4, label role:qa, description \"Created by the plan-approval e2e harness (bdd orcha-2pe76s).\". Do not implement anything or run any state-changing commands — only produce the plan and present it for approval."

SESSION_ID=$(pa_create_plan_session "$CARD_LABEL" "$PROMPT" codex-director)
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "session: $SESSION_ID (label: $CARD_LABEL)"

# ---------------------------------------------------------------------------
step "wait for the plan-approval dialog (windowStatus=attention, up to ${ATTENTION_TIMEOUT}s)"
# ---------------------------------------------------------------------------
if ! pa_wait_attention "$SESSION_ID" "$ATTENTION_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" codex >&2
  fail "session $SESSION_ID never reached windowStatus=attention"
fi
note "session $SESSION_ID reached windowStatus=attention"

# ---------------------------------------------------------------------------
step "approve via POST /api/director/sessions/{id}/approve-plan"
# ---------------------------------------------------------------------------
# Sub-second precision (see pa_now_epoch's doc comment): a whole-second
# baseline can be satisfied by a pre-approval plan-turn event emitted in the
# same wall-clock second as the approval, false-passing the assertions below.
BASELINE_EPOCH=$(pa_now_epoch)
resp_file=$(mktemp)
approve_status=$(curl -sS -m 60 \
  -X POST \
  -H "Content-Type: application/json" \
  -d '{"decision":"approve"}' \
  -o "$resp_file" \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions/${SESSION_ID}/approve-plan") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" codex >&2
  fail "curl POST approve-plan failed or timed out"
}
approve_body=$(cat "$resp_file"); rm -f "$resp_file"
case "$approve_status" in
  204)
    note "approve-plan accepted (204)"
    ;;
  504)
    # The approval itself is already committed at this point (keystroke sent,
    # plan_approval audit row recorded, plan_mode flipped) — only the
    # synchronous reminder-delivery attempts inside this request were
    # unconfirmed. Mirror what the real dashboard does on this response
    # (writeReminderNotDeliveredResponse, internal/webapi/director.go:1184):
    # call retry-post-approval rather than treating this as a hard failure.
    note "approve-plan returned 504 reminder_not_delivered — retrying via retry-post-approval, as the dashboard would"
    retry_status=$(curl -sS -m 60 -X POST -o /dev/null -w '%{http_code}' \
      "${API_BASE}/api/director/sessions/${SESSION_ID}/retry-post-approval") || fail "curl POST retry-post-approval failed"
    note "retry-post-approval returned HTTP $retry_status"
    ;;
  *)
    printf 'HTTP %s: %s\n' "$approve_status" "$approve_body" >&2
    tail -30 "$DAEMON_LOG" >&2
    pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" codex >&2
    fail "POST approve-plan returned HTTP $approve_status, want 204 or 504"
    ;;
esac

# ---------------------------------------------------------------------------
step "assert the reminder lands as a new user turn in the real codex rollout JSONL transcript"
# ---------------------------------------------------------------------------
if ! pa_wait_user_turn "$PROJECT_DIR" "$BASELINE_EPOCH" "$NEEDLE" "$REMINDER_TIMEOUT" codex; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" codex >&2
  fail "Director reminder never appeared as a new user turn in the rollout JSONL within ${REMINDER_TIMEOUT}s"
fi
note "reminder confirmed as a new rollout JSONL user turn"

# ---------------------------------------------------------------------------
step "assert the Director actually processed the reminder (durable rollout signal, not windowStatus)"
# ---------------------------------------------------------------------------
# Non-vacuous per the orcha-wyjuu7 review (the Claude-side rationale this
# harness inherits): a new card alone does not prove the Director wasn't left
# idle. Require an assistant turn actually written to the persisted rollout
# transcript after the approval.
if ! pa_wait_assistant_turn "$PROJECT_DIR" "$BASELINE_EPOCH" "$REMINDER_TIMEOUT" codex; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" codex >&2
  fail "no assistant turn appeared in the rollout JSONL within ${REMINDER_TIMEOUT}s after approval — Director may have been idle"
fi
note "assistant turn confirmed in rollout JSONL after approval (Director actively processed the reminder)"

# ---------------------------------------------------------------------------
step "assert the Director went on to create at least one new bdd card"
# ---------------------------------------------------------------------------
NEW_CARD_ID=$(pa_wait_new_card "$BEFORE_CARDS" "$CARD_TIMEOUT") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" codex >&2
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
printf '\nPLAN APPROVAL (DASHBOARD, CODEX) E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
