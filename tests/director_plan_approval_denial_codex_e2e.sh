#!/usr/bin/env bash
# Director plan-approval e2e test — codex-director, denial / re-plan cycle
# (bdd orcha-2pe76s; parents orcha-cqdjrj, orcha-jwf5ju).
#
# WHY this test exists: unlike the dashboard/TUI approval scenarios (which
# mirror existing Claude-side coverage), the denial/re-plan cycle has no
# Claude-side equivalent — it is the flow the user explicitly asked to have
# tested end to end. Refusing a codex plan is a different code path from
# Claude's (bdd orcha-cqdjrj finding F5/F6/F7): AnswerPlan(reject) sends the
# literal key "3" ("No, stay in Plan mode"), never Escape; denial writes
# NOTHING to the rollout JSONL, so — unlike the approval scenarios — this
# script cannot assert on the transcript for the refusal itself and instead
# asserts on session state (planMode) and pane text. A revised prompt must
# then produce a second, genuinely different plan while the session never
# left plan mode and no plan_approval audit event was ever recorded.
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace and its own tmux session (never the live daemon, never this repo
# as the managed workspace):
#   1. Boot a throwaway orcha daemon with the built-in codex-director agent.
#   2. Create a plan-mode director session with an unambiguous prompt asking
#      codex to plan creating a bdd card titled CARD_LABEL_1.
#   3. Poll until windowStatus="attention" and capture the first proposed
#      plan (id + text) straight from the rollout JSONL's
#      event_msg/item_completed Plan item (bdd orcha-cqdjrj finding F4).
#   4. Refuse via POST /api/director/sessions/{id}/approve-plan
#      {"decision":"reject"} — the same route the dashboard's Refuse button
#      calls.
#   5. Assert the session is still in plan mode: planMode is still true (API)
#      AND the tmux pane footer still shows the codex plan-mode fragment
#      (codexPlanModeFragment, internal/directorsess/runtime.go) — AND no
#      plan_approval audit event exists in the session's message timeline.
#   6. Send a revised multiline prompt (plan_mode:true) asking for a bdd card
#      titled CARD_LABEL_2 via POST /api/director/sessions/{id}/messages, the
#      same route the dashboard composer uses for a plan-mode follow-up. The
#      script sends no keys from the refusal onward: delivery must not depend
#      on a manual Enter (bdd orcha-emtawk).
#   7. Wait for a second proposed plan and windowStatus="attention". Assert
#      its id AND text differ from the first plan's and that it names
#      CARD_LABEL_2. Then assert the session's rollout holds exactly one user
#      turn carrying the revised prompt, verbatim, in a Plan-mode turn.
#   8. Assert, again, that no plan_approval audit event was ever recorded
#      across the whole sequence, and that planMode is still true.
#   9. Tear down: kill daemon, tmux sessions, remove temp state.
#
# No approval ever happens in this script, so no bdd card is ever created by
# the Director — nothing to snapshot/diff there.
#
# Codex startup notice: when a newer CLI release exists, codex opens an
# "Update available" chooser before its composer, and session creation times
# out on it. While the session is being created, this script skips that chooser
# with Escape (never Enter, whose default choice runs the upgrade).
#
# On failure, prints a pane capture and the tail of the relevant rollout
# JSONL (there is no "reminder" to diagnose here — see WHY above).
#
# Requirements: bdd, tmux, git, curl, python3, node, go (unless ORCHA_BIN is
# set), and a working, authenticated `codex` CLI. A missing `codex` binary or
# missing ~/.codex/auth.json (or $CODEX_HOME/auth.json) skips the test
# cleanly.
#
# Expected duration: ~2-4 minutes (dominated by two rounds of real codex plan
# formulation).
#
# Run: bash tests/director_plan_approval_denial_codex_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN                     path to a pre-built orcha binary
#   LLAMA_URL                     LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL              llm.model for the classifier (default: gemma-4-e4b)
#   KEEP                          set to 1 to skip teardown (useful for debugging)
#   SKIP_PLAN_APPROVAL_E2E        set to 1 to skip every plan-approval scenario
#   SKIP_PLAN_APPROVAL_CODEX_E2E  set to 1 to skip only the codex scenarios
#   ATTENTION_TIMEOUT             seconds to wait for a plan dialog (default 180)
#   PLAN_TIMEOUT                  seconds to wait for a plan item in the rollout JSONL (default 30)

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
PLAN_TIMEOUT=${PLAN_TIMEOUT:-30}

smoke_init plandenycodex

# Codex records the physical cwd in its rollout, while /tmp is a symlink on
# macOS. Use the physical path everywhere so rollout discovery matches.
mkdir -p "$PROJECT_DIR"
PROJECT_DIR=$(pa_resolved_dir "$PROJECT_DIR")
CONFIG_PATH="${PROJECT_DIR}/.orcha/config.yaml"

NOTICE_WATCHER_PID=""

stop_notice_watcher() {
  [[ -n "$NOTICE_WATCHER_PID" ]] || return 0
  kill "$NOTICE_WATCHER_PID" 2>/dev/null || true
  wait "$NOTICE_WATCHER_PID" 2>/dev/null || true
  NOTICE_WATCHER_PID=""
}

# skip_codex_update_notice — poll director windows until one shows codex's
# update chooser, press Escape ("esc skip") once, and exit. Escape skips for
# this launch only and leaves the user's codex settings alone.
skip_codex_update_notice() {
  local win pane
  while true; do
    for win in $(tmux list-windows -t "$TARGET_SESSION" -F '#{window_id}:#{window_name}' 2>/dev/null \
        | awk -F: '$2 ~ /^director-/ {print $1}'); do
      pane=$(tmux capture-pane -p -t "$win" 2>/dev/null) || continue
      if [[ "$pane" == *"Update available"* && "$pane" == *"esc skip"* ]]; then
        tmux send-keys -t "$win" Escape
        note "skipped codex update notice in window $win"
        return 0
      fi
    done
    sleep 0.2
  done
}

smoke_cleanup_extra() {
  stop_notice_watcher
  if tmux has-session -t "$TARGET_SESSION" 2>/dev/null; then
    tmux list-windows -t "$TARGET_SESSION" -F '#{window_name}' 2>/dev/null \
      | grep -E '^director-' \
      | while read -r win; do
          tmux kill-window -t "${TARGET_SESSION}:${win}" 2>/dev/null || true
        done || true
  fi
  [[ -n "${RESOLVED_PROJECT_DIR:-}" ]] && pa_codex_untrust_dir "$RESOLVED_PROJECT_DIR"
}
smoke_install_cleanup_trap

# pa_diagnose_denial <session-id> — pane capture + rollout tail only; there is
# no reminder-delivery classification to run here (see WHY above).
pa_diagnose_denial() {
  local id=$1
  printf '\n--- diagnosis ---\n'
  printf '\n--- pane capture (%s) ---\n%s\n' "${TARGET_SESSION}:director-${id}" "$(pa_capture_pane "$id")"
  pa_jsonl_tail "$PROJECT_DIR" 60 codex
}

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
smoke_conventions_rune "Throwaway conventions for the director plan-approval denial/re-plan (codex) e2e test."
pa_write_config codex

RESOLVED_PROJECT_DIR=$PROJECT_DIR
pa_codex_trust_dir "$RESOLVED_PROJECT_DIR"

# ---------------------------------------------------------------------------
step "start 'orcha daemon --web-addr 127.0.0.1:<port>' in detached tmux session"
# ---------------------------------------------------------------------------
DAEMON_PORT=$(pa_free_port)
smoke_start_daemon --web-addr "127.0.0.1:${DAEMON_PORT}"

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "create plan-mode director session (codex-director)"
# ---------------------------------------------------------------------------
CARD_LABEL_1="e2e-plan-deny-codex-1-${TS}"
PROMPT_1="This is an automated end-to-end test with no ambiguity in scope. Do not ask clarifying questions. Write a plan whose only step is to create exactly one bdd card with these exact fields: title \"${CARD_LABEL_1}\", type task, priority 4, label role:qa, description \"Created by the plan-approval denial e2e harness (bdd orcha-2pe76s), first proposal.\". Do not implement anything or run any state-changing commands — only produce the plan and present it for approval."

BASELINE_0=$(pa_now_epoch)
skip_codex_update_notice &
NOTICE_WATCHER_PID=$!
SESSION_ID=$(pa_create_plan_session "$CARD_LABEL_1" "$PROMPT_1" codex-director)
stop_notice_watcher
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "session: $SESSION_ID (label: $CARD_LABEL_1)"

# ---------------------------------------------------------------------------
step "wait for the first plan (windowStatus=attention, up to ${ATTENTION_TIMEOUT}s)"
# ---------------------------------------------------------------------------
if ! pa_wait_attention "$SESSION_ID" "$ATTENTION_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "session $SESSION_ID never reached windowStatus=attention for the first plan"
fi
note "session $SESSION_ID reached windowStatus=attention (first plan)"

PLAN_1_JSON=$(pa_codex_wait_plan "$PROJECT_DIR" "$BASELINE_0" "$PLAN_TIMEOUT") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "no codex Plan item found in the rollout JSONL within ${PLAN_TIMEOUT}s of reaching attention"
}
note "first plan captured: $PLAN_1_JSON"

# ---------------------------------------------------------------------------
step "refuse via POST /api/director/sessions/{id}/approve-plan {decision: reject}"
# ---------------------------------------------------------------------------
resp_file=$(mktemp)
reject_status=$(curl -sS -m 30 \
  -X POST \
  -H "Content-Type: application/json" \
  -d '{"decision":"reject"}' \
  -o "$resp_file" \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions/${SESSION_ID}/approve-plan") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "curl POST approve-plan (reject) failed or timed out"
}
reject_body=$(cat "$resp_file"); rm -f "$resp_file"
[[ "$reject_status" == "204" ]] || {
  printf 'HTTP %s: %s\n' "$reject_status" "$reject_body" >&2
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "POST approve-plan (reject) returned HTTP $reject_status, want 204"
}
note "plan refused (204)"

# ---------------------------------------------------------------------------
step "assert the session is still in plan mode after refusal"
# ---------------------------------------------------------------------------
PLAN_MODE_AFTER_REJECT=$(pa_session_field "$SESSION_ID" planMode)
[[ "$PLAN_MODE_AFTER_REJECT" == "True" || "$PLAN_MODE_AFTER_REJECT" == "true" ]] || {
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "session $SESSION_ID planMode is '$PLAN_MODE_AFTER_REJECT' after refusal, want true"
}
note "planMode is still true after refusal"

PANE_AFTER_REJECT=$(pa_capture_pane "$SESSION_ID")
PLAN_MODE_FRAGMENT=$(pa_codex_plan_mode_fragment)
printf '%s' "$PANE_AFTER_REJECT" | grep -qF "$PLAN_MODE_FRAGMENT" || {
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "pane footer does not show '$PLAN_MODE_FRAGMENT' after refusal — session may have left plan mode"
}
note "pane footer still shows plan mode ('$PLAN_MODE_FRAGMENT')"

pa_has_plan_approval_message "$SESSION_ID" && {
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "a plan_approval audit event exists after a refusal — denial must never record one"
}
note "no plan_approval audit event recorded (as expected for a refusal)"

# ---------------------------------------------------------------------------
step "send a revised prompt (plan_mode: true) asking for a different plan"
# ---------------------------------------------------------------------------
CARD_LABEL_2="e2e-plan-deny-codex-2-${TS}"
PROMPT_2="Scrap that plan. Instead, write a plan whose only step is to create exactly one bdd card with these exact fields:
- title: \"${CARD_LABEL_2}\"
- type: task
- priority: 3
- label: role:qa
- description: \"Created by the plan-approval denial e2e harness (bdd orcha-2pe76s), revised proposal after refusal.\"

Do not implement anything or run any state-changing commands — only produce the plan and present it for approval."

BASELINE_2=$(pa_now_epoch)
pa_send_followup_prompt "$SESSION_ID" "$PROMPT_2" true
note "revised prompt sent"

# ---------------------------------------------------------------------------
step "wait for the second plan (up to ${ATTENTION_TIMEOUT}s)"
# ---------------------------------------------------------------------------
PLAN_2_JSON=$(pa_codex_wait_plan "$PROJECT_DIR" "$BASELINE_2" "$ATTENTION_TIMEOUT") || {
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "no second codex Plan item found in the rollout JSONL within ${ATTENTION_TIMEOUT}s of the revised prompt"
}
note "second plan captured: $PLAN_2_JSON"

if ! pa_wait_attention "$SESSION_ID" "$PLAN_TIMEOUT"; then
  tail -30 "$DAEMON_LOG" >&2
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "session $SESSION_ID never reached windowStatus=attention for the second plan"
fi
note "session $SESSION_ID reached windowStatus=attention (second plan)"

# ---------------------------------------------------------------------------
step "assert the second plan is distinct from the first (non-vacuous re-plan)"
# ---------------------------------------------------------------------------
python3 - "$PLAN_1_JSON" "$PLAN_2_JSON" "$CARD_LABEL_2" <<'PYEOF' || fail "the second plan is not a distinct revised proposal (want a new id, new text, and the revised card title)"
import json, sys
p1, p2, label = json.loads(sys.argv[1]), json.loads(sys.argv[2]), sys.argv[3]
ok = p1.get("id") != p2.get("id") and p1.get("text") != p2.get("text") and label in p2.get("text", "")
sys.exit(0 if ok else 1)
PYEOF
note "second plan has a new id and text, and names $CARD_LABEL_2"

# ---------------------------------------------------------------------------
step "assert exactly one revised user turn, in Plan mode, in the session rollout"
# ---------------------------------------------------------------------------
# Checked after the second plan completes so a duplicate send has had time to
# land. The isolated project must have exactly one rollout: this session's.
python3 - "$(pa_codex_sessions_root)" "$PROJECT_DIR" "$PROMPT_2" "$CARD_LABEL_2" <<'PYEOF' || {
import glob, json, os, sys
root, cwd, prompt, label = sys.argv[1:]

rollouts = []
for path in glob.glob(os.path.join(root, "*", "*", "*", "rollout-*.jsonl")):
    try:
        with open(path, encoding="utf-8", errors="ignore") as f:
            meta = json.loads(f.readline())
    except (OSError, ValueError):
        continue
    if meta.get("type") == "session_meta" and meta.get("payload", {}).get("cwd") == cwd:
        rollouts.append(path)
if len(rollouts) != 1:
    sys.exit("want exactly one rollout for %s, got %d: %s" % (cwd, len(rollouts), rollouts))

mode, turns = None, []
with open(rollouts[0], encoding="utf-8") as f:
    for raw in f:
        try:
            top = json.loads(raw)
        except ValueError:
            continue
        payload = top.get("payload", {})
        if top.get("type") == "event_msg" and payload.get("type") == "task_started":
            mode = payload.get("collaboration_mode_kind")
        if top.get("type") != "response_item" or payload.get("type") != "message" or payload.get("role") != "user":
            continue
        text = "\n".join(c.get("text", "") for c in payload.get("content", []) if isinstance(c, dict))
        # The label is unique to the revised prompt, so this also catches a
        # split or partially delivered copy.
        if label in text:
            turns.append((text, mode))

if len(turns) != 1:
    sys.exit("want exactly one user turn containing %s, got %d: %r" % (label, len(turns), turns))
text, mode = turns[0]
if text.strip() != prompt.strip():
    sys.exit("revised user turn differs from the sent prompt: %r" % text)
if mode != "plan":
    sys.exit("revised user turn ran in collaboration mode %r, want 'plan'" % mode)
PYEOF
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "revised prompt was not delivered as exactly one Plan-mode user turn"
}
note "rollout holds exactly one verbatim multiline revised turn, in Plan mode"

# ---------------------------------------------------------------------------
step "assert no plan_approval audit event was ever recorded across the whole sequence"
# ---------------------------------------------------------------------------
pa_has_plan_approval_message "$SESSION_ID" && {
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "a plan_approval audit event exists after the denial/re-plan cycle — none should ever be recorded without an approval"
}
note "no plan_approval audit event recorded across the whole denial/re-plan cycle"

PLAN_MODE_FINAL=$(pa_session_field "$SESSION_ID" planMode)
[[ "$PLAN_MODE_FINAL" == "True" || "$PLAN_MODE_FINAL" == "true" ]] || {
  pa_diagnose_denial "$SESSION_ID" >&2
  fail "session $SESSION_ID planMode is '$PLAN_MODE_FINAL' at the end of the cycle, want true"
}
note "planMode is still true at the end of the cycle"

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nPLAN APPROVAL DENIAL / RE-PLAN (CODEX) E2E OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
