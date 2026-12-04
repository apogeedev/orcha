#!/usr/bin/env bash
# Director plan-approval e2e test — dashboard/API route (bdd orcha-6i32dt).
#
# WHY this test exists: a user reported that approving a Director plan can
# leave the post-approval reminder stuck as unsubmitted text in Claude's
# composer, so the Director never creates its bdd cards, while the API
# reports success. Cards orcha-gt6hvj and orcha-lv3xwg fixed this at the unit
# level; this script is the end-to-end signal that the real stack — daemon,
# tmux pane, a live `claude` process, the dashboard API — actually produces a
# submitted reminder. See tests/director_plan_approval_tui_e2e.sh for the
# companion scenario (approval issued directly in the tmux pane).
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with a claude-director agent configured
#      with permission-mode: auto, so a plan-mode session launches the real
#      `claude` binary with --permission-mode plan.
#   2. Create a plan-mode director session with an unambiguous prompt (no
#      AskUserQuestion round-trip needed) asking Claude to plan creating one
#      bdd card.
#   3. Poll until the session reaches windowStatus="attention" (an
#      unresolved ExitPlanMode tool_use observed in the conversation store).
#   4. Approve via POST /api/director/sessions/{id}/approve-plan — the same
#      route the dashboard's Approve button calls.
#   5. Assert (AC2) the Director post-approval reminder
#      (directorPostApproveReminder, internal/directorsess/runtime.go:122)
#      appears as a *new user turn* in the session's real, persisted Claude
#      JSONL transcript, timestamped after the approval — never by scraping
#      pane text.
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
# Requirements: bdd, tmux, git, curl, python3, node (unused here but part of
# the shared bootstrap contract), go (unless ORCHA_BIN is set), and a working
# `claude` CLI login. Missing claude skips the test cleanly.
#
# Expected duration: ~2-4 minutes (dominated by real Claude Code plan
# formulation, plan approval, and post-approval card creation turnaround).
#
# Run: bash tests/director_plan_approval_dashboard_e2e.sh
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
#   ALLOW_REMINDER_RETRY_FALLBACK   set to 1 to allow a run whose initial
#                            approve-plan returned 504 reminder_not_delivered
#                            (needing the retry-post-approval fallback to
#                            deliver the reminder) to pass instead of failing.
#                            Off by default: a 504 requiring the fallback is
#                            exactly the regression bdd orcha-hiz5wy fixes, so
#                            this harness treats it as a failure unless an
#                            operator deliberately opts into the lenient
#                            behaviour (e.g. while debugging something else).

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
ALLOW_REMINDER_RETRY_FALLBACK=${ALLOW_REMINDER_RETRY_FALLBACK:-0}

smoke_init plandash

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
smoke_conventions_rune "Throwaway conventions for the director plan-approval (dashboard) e2e test."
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
CARD_LABEL="e2e-plan-approval-dash-${TS}"
PROMPT="This is an automated end-to-end test with no ambiguity in scope. Do not use AskUserQuestion and do not ask clarifying questions. Produce a one-step plan whose only action is to create exactly one bdd card with these exact fields: title \"${CARD_LABEL}\", type task, priority 4, label role:qa, description \"Created by the plan-approval e2e harness (bdd orcha-6i32dt).\". Call ExitPlanMode as soon as that plan is ready. Do not plan or do anything else."

SESSION_ID=$(pa_create_plan_session "$CARD_LABEL" "$PROMPT")
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "session: $SESSION_ID (label: $CARD_LABEL)"

# ---------------------------------------------------------------------------
step "wait for the plan-approval dialog (windowStatus=attention, up to ${ATTENTION_TIMEOUT}s)"
# ---------------------------------------------------------------------------
if ! pa_wait_attention "$SESSION_ID" "$ATTENTION_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" >&2
  fail "session $SESSION_ID never reached windowStatus=attention"
fi
note "session $SESSION_ID reached windowStatus=attention"

# ---------------------------------------------------------------------------
step "approve via POST /api/director/sessions/{id}/approve-plan"
# ---------------------------------------------------------------------------
# Sub-second precision (see pa_now_epoch's doc comment): a whole-second
# baseline can be satisfied by a pre-approval plan-turn event emitted in the
# same wall-clock second as the approval, false-passing AC2/AC4.
BASELINE_EPOCH=$(pa_now_epoch)
resp_file=$(mktemp)
# -m 60: directorApprovePlanHandler -> AnswerPlan runs the post-approval side
# effects (interrupt, composer-ready wait, up to
# postApprovalReminderMaxAttemptsDefault=3 verified-delivery attempts)
# synchronously before responding, bounded by
# postApprovalSideEffectsTimeoutDefault=45s (internal/directorsess/runtime.go)
# — a short curl timeout here would misreport a slow-but-healthy response as
# a connectivity failure.
approve_status=$(curl -sS -m 60 \
  -X POST \
  -H "Content-Type: application/json" \
  -d '{"decision":"approve"}' \
  -o "$resp_file" \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions/${SESSION_ID}/approve-plan") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" >&2
  fail "curl POST approve-plan failed or timed out"
}
approve_body=$(cat "$resp_file"); rm -f "$resp_file"
RETRY_FALLBACK_USED=0
case "$approve_status" in
  204)
    note "approve-plan accepted (204) — reminder delivered by the initial call, no retry fallback needed"
    ;;
  504)
    # The approval itself is already committed at this point (keystroke sent,
    # plan_approval audit row recorded, plan_mode flipped) — only the
    # synchronous reminder-delivery attempts inside this request were
    # unconfirmed. Mirror what the real dashboard does on this response
    # (writeReminderNotDeliveredResponse, internal/webapi/director.go:1184):
    # call retry-post-approval rather than treating this as a hard failure.
    RETRY_FALLBACK_USED=1
    note "approve-plan returned 504 reminder_not_delivered — retrying via retry-post-approval, as the dashboard would"
    retry_status=$(curl -sS -m 60 -X POST -o /dev/null -w '%{http_code}' \
      "${API_BASE}/api/director/sessions/${SESSION_ID}/retry-post-approval") || fail "curl POST retry-post-approval failed"
    note "retry-post-approval returned HTTP $retry_status"
    ;;
  *)
    printf 'HTTP %s: %s\n' "$approve_status" "$approve_body" >&2
    tail -30 "$DAEMON_LOG" >&2
    pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" claude "" >&2
    fail "POST approve-plan returned HTTP $approve_status, want 204 or 504"
    ;;
esac

# ---------------------------------------------------------------------------
step "check whether the reminder needed the 504 + retry-post-approval fallback"
# ---------------------------------------------------------------------------
# This is the field bug (orcha-hiz5wy): a run that silently falls back to
# retry-post-approval and eventually succeeds is indistinguishable, in a
# lenient harness, from a clean run. Fail by default so this regression
# cannot hide behind the fallback again; ALLOW_REMINDER_RETRY_FALLBACK=1
# restores the previous lenient behaviour for an operator who deliberately
# wants a run to complete despite it.
if [[ "$RETRY_FALLBACK_USED" == "1" ]]; then
  if [[ "$ALLOW_REMINDER_RETRY_FALLBACK" != "1" ]]; then
    tail -30 "$DAEMON_LOG" >&2
    pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" claude "$RETRY_FALLBACK_USED" >&2
    fail "approve-plan required the 504 + retry-post-approval fallback to deliver the reminder — this is the regression bdd orcha-hiz5wy fixes. Set ALLOW_REMINDER_RETRY_FALLBACK=1 to allow this run to pass anyway."
  fi
  note "retry fallback was used but ALLOW_REMINDER_RETRY_FALLBACK=1 — continuing per opt-out"
else
  note "no retry fallback needed"
fi

# ---------------------------------------------------------------------------
step "assert (AC2) the reminder lands as a new user turn in the real Claude JSONL transcript"
# ---------------------------------------------------------------------------
if ! pa_wait_user_turn "$PROJECT_DIR" "$BASELINE_EPOCH" "$NEEDLE" "$REMINDER_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" claude "$RETRY_FALLBACK_USED" >&2
  fail "Director reminder never appeared as a new user turn in the JSONL transcript within ${REMINDER_TIMEOUT}s"
fi
note "reminder confirmed as a new JSONL user turn"

# ---------------------------------------------------------------------------
step "assert the director tmux pane has no leftover unsubmitted or duplicate reminder text"
# ---------------------------------------------------------------------------
# The most visible symptom of the field bug (bdd orcha-hiz5wy): multiple
# unsubmitted copies of the reminder text left sitting in Claude's composer,
# even when the API reports success. Assert against a fresh pane capture
# taken now that the reminder is confirmed delivered as a JSONL user turn.
PANE_AFTER_REMINDER=$(pa_capture_pane "$SESSION_ID")
COMPOSER_TEXT=$(pa_composer_text "$PANE_AFTER_REMINDER")
# Fail on ANY non-empty composer draft at this point, not only one whose ❯-row
# text happens to contain NEEDLE. NEEDLE is the last ~80 bytes of the reminder
# (pa_extract_needle), and for a reminder-length paste that tail lands on a
# wrapped continuation row below the ❯ row, not on the ❯ row itself — so a
# same-line NEEDLE match can miss a genuine stale copy (per review of
# orcha-rivffh, mirroring why ensureComposerClear in
# internal/directorsess/runtime.go treats any non-empty draft as stale rather
# than matching PasteNeedle against the ❯ row). We've already confirmed the
# reminder landed as a real JSONL user turn above, so any leftover composer
# text here — reminder or not — is left-over stray input, never legitimate.
if [[ -n "$COMPOSER_TEXT" ]]; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" claude "$RETRY_FALLBACK_USED" >&2
  fail "Director reminder text is still sitting unsubmitted in the composer: ${COMPOSER_TEXT}"
fi
NEEDLE_COUNT=$(pa_needle_count "$PANE_AFTER_REMINDER" "$NEEDLE")
if (( NEEDLE_COUNT > 1 )); then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" claude "$RETRY_FALLBACK_USED" >&2
  fail "Director reminder appears ${NEEDLE_COUNT} times in the captured pane (want at most 1 — legitimately submitted/echoed history) — duplicate copies left behind"
fi
note "composer clean: no unsubmitted reminder text, needle appears ${NEEDLE_COUNT}x in pane"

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
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" claude "$RETRY_FALLBACK_USED" >&2
  fail "no assistant turn appeared in the JSONL transcript within ${REMINDER_TIMEOUT}s after approval — Director may have been idle"
fi
note "assistant turn confirmed in JSONL transcript after approval (Director actively processed the reminder)"

# ---------------------------------------------------------------------------
step "assert (AC4) the Director went on to create at least one new bdd card"
# ---------------------------------------------------------------------------
NEW_CARD_ID=$(pa_wait_new_card "$BEFORE_CARDS" "$CARD_TIMEOUT") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_reminder_failure "$SESSION_ID" "$PROJECT_DIR" claude "$RETRY_FALLBACK_USED" >&2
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
printf '\nPLAN APPROVAL (DASHBOARD) E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
