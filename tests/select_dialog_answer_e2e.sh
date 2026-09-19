#!/usr/bin/env bash
# End-to-end verification that an unnumbered, arrow-selected Claude Code
# startup chooser (the "Fable 5 now uses usage credits" model-switch dialog
# and its future siblings) is surfaced and answered correctly through the
# real HTTP API against a real tmux window (bdd orcha-coppzb).
#
# WHY this test exists: card orcha-hb5rmn added detection
# (internal/tuipending/detect.go's DetectClaudeSelectDialog) and answering
# (directorsess.Runtime.AnswerPrompt's Kind=="select" branch, which navigates
# via tuipending.NavigationKeys/tmux.Client.SendKey rather than typing) for
# this dialog family, pinned by unit tests against a committed pane fixture
# and a fake tmux client. That proves the tmux key *sequences* are computed
# correctly; it does not prove they actually dismiss a real dialog in a real
# tmux pane, nor that no option text ever lands in the composer. Timing is
# the whole reason this matters: the incident that prompted orcha-hb5rmn was
# a chooser Claude itself timed out on, silently discarding the director's
# kickoff prompt.
#
# STAND-IN, NOT A REAL CLAUDE CODE DIALOG (see orcha-coppzb Design section
# for why): the real "now uses usage credits" chooser depends on account
# state and the installed Claude Code build and cannot be summoned on
# demand. This harness uses a scripted stand-in binary
# (tests/testdata/fake_claude_select_dialog) built fresh for each run and put
# on PATH ahead of the real `claude` in place of one — it paints a
# structurally identical dialog (unnumbered ❯-cursor option rows + an "Enter
# to confirm" footer — the exact shape DetectClaudeSelectDialog requires)
# into a real tmux pane and answers real Up/Down/Enter keystrokes exactly as
# a real terminal delivers them (confirmed empirically against tmux 3.7c —
# see the stand-in's package doc comment), so every layer except Claude
# Code's own rendering is genuinely exercised: tmux key delivery, the
# detector, the real HTTP API, and answer sequencing.
#
# NON-VACUOUSNESS, the two assertions this harness exists for:
#   - AC3 (pre-check): before any answer is sent, GET .../sessions/{id} must
#     already report windowStatus "attention" and a Kind=="select"
#     pendingPrompt with two options, the first Active. Without this, a
#     harness where the dialog was never actually detected would pass every
#     later assertion vacuously.
#   - AC6 (composer cleanliness): after answering, the pane's composer must
#     be empty — no option label text typed into it. The stand-in
#     deliberately does NOT render a hardcoded clean frame regardless of
#     input: it parses the raw bytes it receives and only renders a clean
#     composer when they were genuine ESC-sequence navigation, exactly
#     mirroring what would happen if the AnswerPrompt "select" branch ever
#     regressed to typing the option label instead of navigating to it (see
#     tests/testdata/fake_claude_select_dialog/main.go's parseAnswer).
#
# What it exercises, against an isolated /tmp instance with its own bdd
# workspace, project directory, and tmux session name (never the live
# daemon, never this repo as the managed workspace):
#   1. Boot a throwaway orcha daemon with a claude-director agent, with the
#      stand-in binary on PATH ahead of any real `claude` (see the PATH
#      manipulation below for why this must happen before the daemon
#      starts, not via agent config: directorsess.Runtime.Spawn — unlike
#      internal/dispatch's worker-agent path — never consults agent.Envs).
#   2. POST /api/director/sessions (plan_mode:false) with a short kickoff —
#      the same route the dashboard uses, which synchronously spawns the
#      tmux window, waits for the TUI-ready banner, and delivers+verifies
#      the kickoff via the real tmux.SendPromptVerified path.
#   3. AC3: GET the session and assert the pre-answer state described above.
#   4. AC4: POST .../answer-prompt with the SECOND option's key (the one
#      requiring cursor movement) and assert 204 + the dialog gone from a
#      fresh pane capture.
#   5. AC5: GET the session again and assert windowStatus is no longer
#      "attention" and pendingPrompt is no longer present.
#   6. AC6: assert the pane's composer is empty and neither option label
#      appears anywhere in the captured pane.
#   7. AC7: POST .../answer-prompt again with the now-stale prompt_id and
#      assert 409, and that the pane is byte-for-byte unchanged by that
#      request (no keystroke was delivered).
#   8. Tear down: kill the daemon, kill the throwaway tmux session, remove
#      temp state (including the JSONL directory the stand-in wrote to under
#      the real ~/.claude/projects — there is no per-instance override for
#      that path, matching tests/director_long_prompt_delivery_e2e.sh's
#      identical acceptance of this for a real claude process).
#
# On failure, prints which numbered assertion failed, the full session JSON,
# and a pane capture, so a reader can tell detection failure from answering
# failure without re-running.
#
# Requirements: bdd, tmux, git, curl, python3, go.
#
# Run: bash tests/select_dialog_answer_e2e.sh
#
# Environment overrides:
#   ORCHA_BIN   path to a pre-built orcha binary
#   LLAMA_URL   llm.base-url (default: http://127.0.0.1:8083)
#   KEEP        set to 1 to skip teardown (useful for debugging)

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"
# shellcheck source=lib/director_plan_approval.sh
source "${REPO_ROOT}/tests/lib/director_plan_approval.sh"

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
KEEP=${KEEP:-0}

smoke_init selectdlg

smoke_cleanup_extra() {
  # Best-effort tidy of the real ~/.claude/projects/<sanitized-PROJECT_DIR>
  # directory the stand-in wrote its kickoff JSONL turn into. Safe to remove
  # outright: PROJECT_DIR carries this run's unique timestamp, so the
  # sanitized name cannot collide with any other project's transcripts.
  if [[ -n "${PROJECT_DIR:-}" ]]; then
    local claude_dir
    claude_dir=$(pa_claude_project_dir "$PROJECT_DIR" 2>/dev/null || true)
    if [[ -n "$claude_dir" && "$claude_dir" == "$HOME/.claude/projects/"* ]]; then
      rm -rf "$claude_dir" 2>/dev/null || true
    fi
  fi
}
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git curl python3 go

smoke_build_orcha

# ---------------------------------------------------------------------------
step "build the select-dialog stand-in (fake claude)"
# ---------------------------------------------------------------------------
FAKE_DIR="${LOG_DIR}/fakebin"
mkdir -p "$FAKE_DIR"
( cd "${REPO_ROOT}/tests/testdata/fake_claude_select_dialog" \
    && go build -o "${FAKE_DIR}/claude" . ) \
  || fail "building the select-dialog stand-in failed"
[[ -x "${FAKE_DIR}/claude" ]] || fail "stand-in binary not found at ${FAKE_DIR}/claude"
note "stand-in built: ${FAKE_DIR}/claude (see its doc comment for exactly what it emulates and why)"

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_conventions_rune "Throwaway conventions for the select-dialog answer e2e test."
smoke_write_config 0 "$(cat <<'YAML'
agents:
  - name: claude-director
YAML
)"

# directorsess.Runtime.Spawn (director sessions) never consults agent.Envs —
# only internal/dispatch's worker-agent path does — so the stand-in must be
# put on PATH ahead of the real `claude` in the orcha DAEMON PROCESS'S OWN
# environment, before it starts. Every tmux command the daemon later issues
# (creating $TARGET_SESSION, then each director window) is exec'd directly
# from that process without a login shell in between (verified empirically
# while building this harness: tmux resolves a new-window/new-session
# command's argv[0] via the *calling* process's PATH, with no shell profile
# sourced), so this one export is sufficient — no ZDOTDIR/BASH_ENV tricks
# needed here, unlike tests/lib/orcha_smoke.sh's dispatch-agent stand-in.
export PATH="${FAKE_DIR}:${PATH}"

smoke_start_daemon

poll_until 15 1 "GET /api/director/configs to return 200" \
  bash -c "curl -fsS -m 3 '${API_BASE}/api/director/configs' >/dev/null"
note "API is up"

# ---------------------------------------------------------------------------
step "create director session (plan_mode:false) — spawns the stand-in and delivers the kickoff"
# ---------------------------------------------------------------------------
KICKOFF="orcha-coppzb select-dialog e2e kickoff ${TS}"
PAYLOAD_FILE=$(mktemp)
python3 -c 'import json,sys; json.dump({"agent_name":"claude-director","plan_mode":False,"label":sys.argv[1],"prompt":sys.argv[2]}, sys.stdout)' \
  "e2e-select-${TS}" "$KICKOFF" >"$PAYLOAD_FILE"

RESP_FILE=$(mktemp)
# -m 30: Spawn synchronously waits for the TUI-ready banner and verifies
# kickoff delivery via the JSONL transcript before responding.
CREATE_STATUS=$(curl -sS -m 30 \
  -X POST \
  -H "Content-Type: application/json" \
  --data @"$PAYLOAD_FILE" \
  -o "$RESP_FILE" \
  -w '%{http_code}' \
  "${API_BASE}/api/director/sessions") || fail "curl POST /api/director/sessions failed"
CREATE_BODY=$(cat "$RESP_FILE")
rm -f "$PAYLOAD_FILE" "$RESP_FILE"
[[ "$CREATE_STATUS" == "201" ]] \
  || { printf 'HTTP %s: %s\n' "$CREATE_STATUS" "$CREATE_BODY" >&2; tail -40 "$DAEMON_LOG" >&2; fail "POST /api/director/sessions returned HTTP $CREATE_STATUS, want 201"; }
SESSION_ID=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read())["id"])' <<<"$CREATE_BODY") \
  || fail "could not parse session id from response: $CREATE_BODY"
[[ -n "$SESSION_ID" ]] || fail "session id is empty"
note "session: $SESSION_ID"

sess_json() {
  curl -fsS -m 5 "${API_BASE}/api/director/sessions/${SESSION_ID}" \
    || fail "GET /api/director/sessions/${SESSION_ID} failed"
}

diagnose() {
  local what=$1
  printf '\n--- diagnosis: %s ---\n' "$what" >&2
  printf '\n--- session JSON ---\n%s\n' "$(sess_json)" >&2
  printf '\n--- current visible pane (%s) ---\n%s\n' "${TARGET_SESSION}:director-${SESSION_ID}" "$(current_pane)" >&2
  printf '\n--- pane scrollback (last 200 lines, for context) ---\n%s\n' "$(pa_capture_pane "$SESSION_ID")" >&2
  tail -30 "$DAEMON_LOG" >&2
}

# current_pane echoes ONLY the currently visible screen content of the
# session's tmux pane (no -S scrollback flag) — the same "current visible
# pane" semantics production detection uses (tuipending's detectors and
# tmux.Client's own send/verify paths all capture with lastN<=0, i.e.
# CURRENT screen only). pa_capture_pane (tests/lib/director_plan_approval.sh)
# defaults to 200 lines of *scrollback*, which is right for a human-readable
# diagnostic dump but wrong for a pass/fail check here: the stand-in clears
# and repaints the screen on every frame transition without ever clearing
# tmux's scrollback history, so a scrollback capture keeps showing every past
# frame (including the already-answered dialog) long after the current
# screen has moved on.
current_pane() {
  tmux capture-pane -p -t "${TARGET_SESSION}:director-${SESSION_ID}" 2>/dev/null \
    || echo "(could not capture pane for ${TARGET_SESSION}:director-${SESSION_ID})"
}

# ---------------------------------------------------------------------------
step "AC3 pre-check: attention + select pendingPrompt with two options, first Active"
# ---------------------------------------------------------------------------
# poll_until rather than an immediate check: the stand-in prints the dialog
# frame a few microseconds after the kickoff line is consumed, but the HTTP
# response for session creation only guarantees the kickoff *reached* the
# JSONL transcript, not that this GET's own capture-pane call lands after the
# stand-in's very next syscalls. Any real detection failure still fails
# loudly once the budget is exhausted.
PRECHECK_JSON=""
precheck_ok() {
  PRECHECK_JSON=$(sess_json)
  python3 -c '
import json, sys
d = json.loads(sys.argv[1])
p = d.get("pendingPrompt")
sys.exit(0 if (
    d.get("windowStatus") == "attention"
    and p is not None
    and p.get("kind") == "select"
    and len(p.get("options", [])) == 2
    and p["options"][0].get("active") is True
) else 1)
' "$PRECHECK_JSON"
}
if ! poll_until 10 1 "pre-answer attention + select pendingPrompt" precheck_ok; then
  diagnose "AC3 pre-check failed — either the dialog was never detected, or windowStatus never reached 'attention' before any answer was sent (this would make every later assertion vacuous, so the run fails here instead of continuing)"
  fail "AC3: pre-answer GET did not report windowStatus=attention with a two-option select pendingPrompt (first option Active)"
fi
note "AC3 OK: $(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print("windowStatus=%s kind=%s options=%s" % (d["windowStatus"], d["pendingPrompt"]["kind"], [o["label"] for o in d["pendingPrompt"]["options"]]))' "$PRECHECK_JSON")"

PROMPT_ID=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["pendingPrompt"]["id"])' "$PRECHECK_JSON")
SECOND_KEY=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["pendingPrompt"]["options"][1]["key"])' "$PRECHECK_JSON")
SECOND_LABEL=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["pendingPrompt"]["options"][1]["label"])' "$PRECHECK_JSON")
FIRST_LABEL=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["pendingPrompt"]["options"][0]["label"])' "$PRECHECK_JSON")
[[ -n "$PROMPT_ID" && -n "$SECOND_KEY" ]] || fail "could not extract prompt_id/second option key from pre-check JSON: $PRECHECK_JSON"
note "answering with the SECOND option (requires cursor movement): key=$SECOND_KEY label=\"$SECOND_LABEL\""

# ---------------------------------------------------------------------------
step "AC4: answer via the real HTTP API with the second option's key"
# ---------------------------------------------------------------------------
answer_prompt() {
  local key=$1 prompt_id=$2
  local resp_file status body
  resp_file=$(mktemp)
  status=$(curl -sS -m 15 \
    -X POST \
    -H "Content-Type: application/json" \
    -d "$(python3 -c 'import json,sys; print(json.dumps({"key": sys.argv[1], "prompt_id": sys.argv[2]}))' "$key" "$prompt_id")" \
    -o "$resp_file" \
    -w '%{http_code}' \
    "${API_BASE}/api/director/sessions/${SESSION_ID}/answer-prompt") \
    || { rm -f "$resp_file"; fail "curl POST .../answer-prompt failed"; }
  body=$(cat "$resp_file"); rm -f "$resp_file"
  printf '%s\n%s' "$status" "$body"
}

ANSWER_RESULT=$(answer_prompt "$SECOND_KEY" "$PROMPT_ID")
ANSWER_STATUS=$(head -1 <<<"$ANSWER_RESULT")
ANSWER_BODY=$(tail -n +2 <<<"$ANSWER_RESULT")
if [[ "$ANSWER_STATUS" != "204" ]]; then
  diagnose "AC4 failed — answer-prompt did not return 204"
  fail "POST .../answer-prompt returned HTTP $ANSWER_STATUS (want 204): $ANSWER_BODY"
fi
note "AC4 OK: answer-prompt returned 204"

dialog_gone() { ! current_pane | grep -qF 'Enter to confirm'; }
if ! pa_poll 8 1 dialog_gone; then
  diagnose "AC4 failed — the select dialog's footer is still visible in the pane after answering"
  fail "AC4: dialog still visible in the pane after a 204 answer-prompt response"
fi
note "AC4 OK: dialog no longer visible in the pane"

# ---------------------------------------------------------------------------
step "AC5: post-answer GET no longer reports attention / a select pendingPrompt"
# ---------------------------------------------------------------------------
postcheck_ok() {
  local j
  j=$(sess_json)
  python3 -c '
import json, sys
d = json.loads(sys.argv[1])
p = d.get("pendingPrompt")
attention_gone = d.get("windowStatus") != "attention"
select_gone = not (p is not None and p.get("kind") == "select")
sys.exit(0 if (attention_gone and select_gone) else 1)
' "$j"
}
if ! poll_until 10 1 "post-answer windowStatus/pendingPrompt to clear" postcheck_ok; then
  diagnose "AC5 failed — session still reports attention or a select pendingPrompt after answering"
  fail "AC5: GET after answering still reports windowStatus=attention or a select pendingPrompt"
fi
note "AC5 OK: $(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print("windowStatus=%r pendingPrompt=%r" % (d.get("windowStatus"), d.get("pendingPrompt")))' "$(sess_json)")"

# ---------------------------------------------------------------------------
step "AC6 COMPOSER CLEANLINESS (the load-bearing assertion — never weaken this)"
# ---------------------------------------------------------------------------
POST_ANSWER_PANE=$(current_pane)
COMPOSER_TEXT=$(pa_composer_text "$POST_ANSWER_PANE")
if [[ -n "$COMPOSER_TEXT" ]]; then
  diagnose "AC6 failed — composer is not empty after answering"
  printf 'composer text found: %q\n' "$COMPOSER_TEXT" >&2
  fail "AC6: pane composer is not empty after answering select-dialog prompt (got: $COMPOSER_TEXT) — this is exactly the regression class (answering by typing instead of navigating) this card exists to catch"
fi
for label in "$FIRST_LABEL" "$SECOND_LABEL"; do
  count=$(pa_needle_count "$POST_ANSWER_PANE" "$label")
  if [[ "$count" != "0" ]]; then
    diagnose "AC6 failed — option label \"$label\" still appears in the pane after answering"
    fail "AC6: option label \"$label\" appears $count time(s) in the pane after answering (composer must be clean and no stray option text left visible)"
  fi
done
note "AC6 OK: composer is empty and neither option label appears anywhere in the pane"

# ---------------------------------------------------------------------------
step "AC7: stale prompt_id is rejected (409), with zero keystrokes delivered"
# ---------------------------------------------------------------------------
PANE_BEFORE_STALE=$(current_pane)
STALE_RESULT=$(answer_prompt "$SECOND_KEY" "$PROMPT_ID")
STALE_STATUS=$(head -1 <<<"$STALE_RESULT")
STALE_BODY=$(tail -n +2 <<<"$STALE_RESULT")
if [[ "$STALE_STATUS" != "409" ]]; then
  diagnose "AC7 failed — re-answering with a stale prompt_id did not return 409"
  fail "POST .../answer-prompt with a stale prompt_id returned HTTP $STALE_STATUS (want 409): $STALE_BODY"
fi
PANE_AFTER_STALE=$(current_pane)
if [[ "$PANE_BEFORE_STALE" != "$PANE_AFTER_STALE" ]]; then
  printf '\n--- pane before stale answer ---\n%s\n' "$PANE_BEFORE_STALE" >&2
  printf '\n--- pane after stale answer ---\n%s\n' "$PANE_AFTER_STALE" >&2
  fail "AC7: pane changed after a 409 stale-prompt-id response — a keystroke was delivered when it must not have been"
fi
note "AC7 OK: stale prompt_id rejected with 409 and the pane is byte-for-byte unchanged"

# ---------------------------------------------------------------------------
step "done"
# ---------------------------------------------------------------------------
printf '\nSELECT-DIALOG ANSWER E2E OK — %d steps passed.\n' "$STEP"
printf 'Used a scripted TUI stand-in (tests/testdata/fake_claude_select_dialog), not a live Claude Code build:\n'
printf 'per orcha-coppzb Design, the real "now uses usage credits" chooser depends on account state and\n'
printf 'version and cannot be summoned on demand in CI or a dev sandbox.\n'
printf 'Daemon log: %s\n' "$DAEMON_LOG"
